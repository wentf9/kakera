package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/automation"
)

func buildAutoRelocateSingleFileTorrent(name string, pieceLen int, content []byte) []byte {
	var pieces bytes.Buffer
	for off := 0; off < len(content); off += pieceLen {
		end := min(off+pieceLen, len(content))
		sum := sha1.Sum(content[off:end])
		pieces.Write(sum[:])
	}
	info := fmt.Sprintf("d6:lengthi%de4:name%d:%s12:piece lengthi%de6:pieces%d:%se",
		len(content), len(name), name, pieceLen, pieces.Len(), pieces.String())
	return []byte("d4:info" + info + "e")
}

func waitForAutoRelocateTask(
	t *testing.T,
	client *http.Client,
	baseURL, secret, id string,
	timeout time.Duration,
	pred func(api.TaskDTO) bool,
) api.TaskDTO {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last api.TaskDTO
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/kakera/api/v1/tasks/"+id, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := client.Do(req)
		if err == nil {
			var dto api.TaskDTO
			decErr := jsonv2.UnmarshalRead(resp.Body, &dto)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && decErr == nil {
				last = dto
				if pred(dto) {
					return dto
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %s; last state=%q error_kind=%q dir=%q completed=%d/%d",
		id, last.State, last.ErrorKind, last.Dir, last.Progress.CompletedLength, last.Progress.TotalLength)
	return last
}

func addSeedingBTTaskForAutoRelocate(
	t *testing.T,
	client *http.Client,
	baseURL, secret, taskDir, fileName string,
	payload []byte,
) api.TaskDTO {
	t.Helper()
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", taskDir, err)
	}
	torrentBytes := buildAutoRelocateSingleFileTorrent(fileName, 16384, payload)
	if err := os.WriteFile(filepath.Join(taskDir, fileName+".part"), payload, 0o644); err != nil {
		t.Fatalf("write part file: %v", err)
	}
	addBody, err := jsonv2.Marshal(map[string]any{
		"torrent_base64": base64.StdEncoding.EncodeToString(torrentBytes),
		"options":        map[string]any{"dir": taskDir},
	})
	if err != nil {
		t.Fatalf("marshal add-torrent: %v", err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/kakera/api/v1/tasks/torrent", bytes.NewReader(addBody))
	if err != nil {
		t.Fatalf("new add-torrent req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /tasks/torrent: %v", err)
	}
	var added api.TaskDTO
	decErr := jsonv2.UnmarshalRead(resp.Body, &added)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || decErr != nil {
		t.Fatalf("POST /tasks/torrent = %d decErr=%v", resp.StatusCode, decErr)
	}
	return waitForAutoRelocateTask(t, client, baseURL, secret, added.ID, 10*time.Second, func(d api.TaskDTO) bool {
		return d.State == "seeding" && d.Progress.CompletedLength == int64(len(payload))
	})
}

func seedAutoRelocateSymlinkDistractors(t *testing.T, scanRoot, relRealTarget, fileName string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	for _, dir := range []string{"AAA_loop", "AAA_symlink"} {
		if err := os.MkdirAll(filepath.Join(scanRoot, dir), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.Symlink(fileName, filepath.Join(scanRoot, "AAA_loop", fileName)); err != nil {
		t.Fatalf("symlink loop: %v", err)
	}
	if err := os.Symlink(relRealTarget, filepath.Join(scanRoot, "AAA_symlink", fileName)); err != nil {
		t.Fatalf("intra-root file symlink: %v", err)
	}
}

func runCLIForAutoRelocateTest(t *testing.T, args ...string) (string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runProcessWithContext(context.Background(), args, strings.NewReader(""), &stdout, &stderr, staticEnv{}, nil)
	if code != exitCodeOK {
		t.Fatalf("kakera %v exit=%d stderr=%q stdout=%q", args, code, stderr.String(), stdout.String())
	}
	return stdout.String(), stderr.String()
}

func waitForAutoRelocateHistory(
	t *testing.T,
	baseURL, secret, ruleID, taskID, action string,
	timeout time.Duration,
	pred func(cli.RelocateHistoryPageDTO) bool,
) cli.RelocateHistoryPageDTO {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last cli.RelocateHistoryPageDTO
	for {
		histOut, _ := runCLIForAutoRelocateTest(t,
			"relocate", "history",
			"--api-url", baseURL, "--token", secret,
			"--rule", ruleID, "--task", taskID, "--action", action, "--json",
		)
		var page cli.RelocateHistoryPageDTO
		if err := jsonv2.Unmarshal([]byte(histOut), &page); err != nil {
			t.Fatalf("unmarshal history: %v (out=%s)", err, histOut)
		}
		last = page
		if pred(page) {
			return page
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("timed out waiting for relocate history row; last=%+v", last)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func waitForAutoRelocateStatus(
	t *testing.T,
	baseURL, secret string,
	timeout time.Duration,
	pred func(cli.RelocateStatusDTO) bool,
) cli.RelocateStatusDTO {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last cli.RelocateStatusDTO
	for {
		stOut, _ := runCLIForAutoRelocateTest(t, "relocate", "status", "--api-url", baseURL, "--token", secret, "--json")
		var dto cli.RelocateStatusDTO
		if err := jsonv2.Unmarshal([]byte(stOut), &dto); err != nil {
			t.Fatalf("unmarshal status: %v (out=%s)", err, stOut)
		}
		last = dto
		if pred(dto) {
			return dto
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("timed out waiting for relocate status; last=%+v", last)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestAutoRelocate_EventDrivenQuickHashRejectsZeroDecoyAndSymlinks(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	const secret = "auto-reloc-event-sec"
	root := t.TempDir()
	tempPrefix := filepath.Join(root, "temp", "staging")
	taskTempDir := filepath.Join(tempPrefix, "job-01")
	scanRoot := filepath.Join(root, "library")
	decoyDir := filepath.Join(scanRoot, "AAA_decoy")
	realDir := filepath.Join(scanRoot, "shows", "season1")
	for _, d := range []string{taskTempDir, decoyDir, realDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	// Long poll_interval (10m) with short event_debounce (200ms) guarantees relocation is event-driven.
	yamlCfg := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: %q
api:
  enabled: true
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
download:
  seed_ratio: 2.0
  seed_time: unlimited
automation:
  enabled: true
  relocate:
    enabled: true
    poll_interval: "10m"
    event_debounce: "200ms"
    settle_delay: "0s"
    rules:
      - id: "event-quick-hash"
        enabled: true
        match:
          protocols: ["bt"]
          states: ["seeding", "error:not_found"]
          source_prefixes: [%q]
        source_check: "any_missing"
        verify_mode: "quick_hash"
        locators:
          - type: "local_scan"
            roots: [%q]
            max_depth: 6
        action:
          auto_resume: true
          resume: true
`, secret, tempPrefix, scanRoot)

	f := startEntryDaemon(t, yamlCfg, nil, true)
	waitForRelocateInitialPass(t, f.daemon.reloader.autoHolder, 5*time.Second)
	baseURL := "http://" + f.daemon.addr

	const fileName = "episode01.mkv"
	payload := bytes.Repeat([]byte("KakeraAutoRelocateHashData012345"), 1024) // 32 KiB = 2 pieces
	seeding := addSeedingBTTaskForAutoRelocate(t, f.client, baseURL, secret, taskTempDir, fileName, payload)
	if seeding.Progress.TotalLength != int64(len(payload)) {
		t.Fatalf("unexpected total length %d, want %d", seeding.Progress.TotalLength, len(payload))
	}

	// Place a same-size all-zeros preallocated decoy file + intra-root symlink distractors before moving the real file.
	if err := os.WriteFile(filepath.Join(decoyDir, fileName), make([]byte, len(payload)), 0o644); err != nil {
		t.Fatalf("write zero decoy: %v", err)
	}
	if err := os.Rename(filepath.Join(taskTempDir, fileName), filepath.Join(realDir, fileName)); err != nil {
		t.Fatalf("move real file: %v", err)
	}
	if err := os.Remove(taskTempDir); err != nil {
		t.Fatalf("remove temp dir: %v", err)
	}
	seedAutoRelocateSymlinkDistractors(t, scanRoot, filepath.Join("..", "shows", "season1", fileName), fileName)

	// Wait for BT seeding health check -> task_errored(not_found) -> event-driven debounced quick_hash relocation.
	resumed := waitForAutoRelocateTask(t, f.client, baseURL, secret, seeding.ID, 12*time.Second, func(d api.TaskDTO) bool {
		return d.State == "seeding" && automation.SameRelocateLocalDir(d.Dir, realDir)
	})
	if resumed.Progress.CompletedLength != int64(len(payload)) {
		t.Fatalf("resumed completed=%d, want %d", resumed.Progress.CompletedLength, len(payload))
	}

	// Verify durable relocate_history row via CLI (poll because MoveLocation completes before async InsertRelocateHistory commits).
	histPage := waitForAutoRelocateHistory(t, baseURL, secret, "event-quick-hash", seeding.ID, "relocated", 5*time.Second,
		func(p cli.RelocateHistoryPageDTO) bool {
			return p.Total == 1 && len(p.Items) == 1
		})
	row := histPage.Items[0]
	if row.RuleID != "event-quick-hash" || row.TaskID != seeding.ID || row.Action != "relocated" ||
		row.VerifyMode != "quick_hash" || row.LocatorKind != "local_scan" || !automation.SameRelocateLocalDir(row.ToDir, realDir) {
		t.Fatalf("unexpected history row: %+v", row)
	}

	// Verify status counters via CLI (poll because commitRuleDeltas runs right after InsertRelocateHistory).
	_ = waitForAutoRelocateStatus(t, baseURL, secret, 5*time.Second, func(stDTO cli.RelocateStatusDTO) bool {
		return stDTO.Enabled && stDTO.RelocateEnabled && stDTO.Running && stDTO.RulesActive == 1 && stDTO.RelocatedTotal >= 1
	})
}

type autoRelocateMultiFixture struct {
	daemon       *entryDaemonFixture
	baseURL      string
	secret       string
	root         string
	tempHTTP     string
	tempNDJSON   string
	tempHint     string
	scanRoot     string
	httpDest1    string
	httpDest2    string
	fallbackDest string
	ndjsonDest   string
	hintDest     string
	manualDest   string
	httpHits     *atomic.Int32
	failUpstream *atomic.Bool
	authMismatch *atomic.Bool
}

func setupAutoRelocateMultiLocatorFixture(t *testing.T) *autoRelocateMultiFixture {
	t.Helper()
	const (
		secret        = "auto-reloc-full-sec"
		extSecretEnv  = "KAKERA_RELOCATE_SECRET_EXTERNAL"
		extAuthHeader = "Bearer ext-transfer-token-99"
	)

	root := t.TempDir()
	mf := &autoRelocateMultiFixture{
		secret:       secret,
		root:         root,
		tempHTTP:     filepath.Join(root, "temp-http"),
		tempNDJSON:   filepath.Join(root, "temp-ndjson"),
		tempHint:     filepath.Join(root, "temp-hint"),
		scanRoot:     filepath.Join(root, "data"),
		httpHits:     &atomic.Int32{},
		failUpstream: &atomic.Bool{},
		authMismatch: &atomic.Bool{},
	}
	mf.httpDest1 = filepath.Join(mf.scanRoot, "http-dest-1")
	mf.httpDest2 = filepath.Join(mf.scanRoot, "http-dest-2")
	mf.fallbackDest = filepath.Join(mf.scanRoot, "fallback-scan")
	mf.ndjsonDest = filepath.Join(mf.scanRoot, "ndjson-dest")
	mf.hintDest = filepath.Join(mf.scanRoot, "hint-dest")
	mf.manualDest = filepath.Join(mf.scanRoot, "manual-moved")
	unusedStatic := filepath.Join(mf.scanRoot, "unused-static")
	for _, d := range []string{mf.tempHTTP, mf.tempNDJSON, mf.tempHint, mf.httpDest1, mf.httpDest2, mf.fallbackDest, mf.ndjsonDest, mf.hintDest, mf.manualDest, unusedStatic} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	ndjsonPath := filepath.Join(root, "transfers.jsonl")
	writeNDJSONLines(t, ndjsonPath, []map[string]string{
		{"target": filepath.Join(mf.scanRoot, "nonexistent")},
		{"target": mf.ndjsonDest},
	})

	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mf.httpHits.Add(1)
		if r.Header.Get("Authorization") != extAuthHeader {
			mf.authMismatch.Store(true)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if mf.failUpstream.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = jsonv2.MarshalWrite(w, map[string]any{
			"code": 200,
			"data": []map[string]any{
				{"dest": "/virtual/http-dest-1", "error": ""},
				{"dest": "/virtual/http-dest-2", "error": ""},
				{"dest": "/virtual/errored", "error": "failed"},
			},
		})
	}))
	t.Cleanup(extSrv.Close)

	yamlCfg := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: %q
api:
  enabled: true
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
download:
  seed_ratio: 2.0
  seed_time: unlimited
automation:
  enabled: true
  relocate:
    enabled: true
    poll_interval: "10m"
    event_debounce: "5m"
    settle_delay: "0s"
    rules:
      - id: "http-with-fallback"
        enabled: true
        match:
          protocols: ["bt"]
          states: ["seeding", "error:not_found"]
          source_prefixes: [%q]
        source_check: "any_missing"
        verify_mode: "auto"
        locators:
          - type: "http_json"
            scope: "pass"
            method: "GET"
            url: %q
            header_env:
              Authorization: %q
            extract_spec:
              ok_path: "code"
              ok_equals: 200
              items_path: "data"
              skip_if_non_empty: ["error"]
              extract:
                - path: "dest"
            path_maps:
              - from: "/virtual"
                to: %q
            strip_file_suffixes: true
          - type: "local_scan"
            roots: [%q]
            max_depth: 4
        action:
          auto_resume: true
          resume: true
      - id: "ndjson-manifest"
        enabled: true
        match:
          protocols: ["bt"]
          states: ["seeding", "error:not_found"]
          source_prefixes: [%q]
        source_check: "any_missing"
        verify_mode: "auto"
        locators:
          - type: "file_json"
            path: %q
            format: "ndjson"
            extract_spec:
              extract:
                - path: "target"
            allowed_roots: [%q]
            strip_file_suffixes: true
        action:
          auto_resume: true
          resume: true
      - id: "hint-only"
        enabled: true
        match:
          protocols: ["bt"]
          states: ["seeding", "error:not_found"]
          source_prefixes: [%q]
        source_check: "any_missing"
        verify_mode: "auto"
        locators:
          - type: "path_rewrite"
            dirs: [%q]
            allowed_roots: [%q]
        action:
          auto_resume: true
          resume: true
`, secret, mf.tempHTTP, extSrv.URL+"/done", extSecretEnv, mf.scanRoot, mf.scanRoot, mf.tempNDJSON, ndjsonPath, mf.scanRoot, mf.tempHint, unusedStatic, mf.scanRoot)

	mf.daemon = startEntryDaemon(t, yamlCfg, staticEnv{extSecretEnv: extAuthHeader}, true)
	waitForRelocateInitialPass(t, mf.daemon.daemon.reloader.autoHolder, 5*time.Second)
	mf.baseURL = "http://" + mf.daemon.daemon.addr
	return mf
}

func writeNDJSONLines(t *testing.T, path string, rows []map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	for _, row := range rows {
		raw, err := jsonv2.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(raw)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatalf("write ndjson %s: %v", path, err)
	}
}

func mustUnmarshalCLI[T any](t *testing.T, raw string) T {
	t.Helper()
	var out T
	if err := jsonv2.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("unmarshal CLI JSON: %v (raw=%s)", err, raw)
	}
	return out
}

func TestAutoRelocate_HTTPJSONFallbackNDJSONHintsAndManualCLI(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	mf := setupAutoRelocateMultiLocatorFixture(t)

	statusText, _ := runCLIForAutoRelocateTest(t, "relocate", "status", "--api-url", mf.baseURL, "--token", mf.secret, "--color", "never")
	for _, want := range []string{"http-with-fallback", "ndjson-manifest", "hint-only", "active rules 3"} {
		if !strings.Contains(statusText, want) {
			t.Fatalf("status text missing %q:\n%s", want, statusText)
		}
	}

	verifyAutoRelocateHTTPPassScopedAndFallback(t, mf)
	verifyAutoRelocateNDJSON(t, mf)
	verifyAutoRelocateDraftTestHintsHistoryAndManual(t, mf)
}

func verifyAutoRelocateHTTPPassScopedAndFallback(t *testing.T, mf *autoRelocateMultiFixture) {
	t.Helper()
	t1Dir := filepath.Join(mf.tempHTTP, "t1")
	t2Dir := filepath.Join(mf.tempHTTP, "t2")
	tk1 := addSeedingBTTaskForAutoRelocate(t, mf.daemon.client, mf.baseURL, mf.secret, t1Dir, "alpha.mkv", bytes.Repeat([]byte("PassScopedPayloadAlpha0123456789"), 1024))
	tk2 := addSeedingBTTaskForAutoRelocate(t, mf.daemon.client, mf.baseURL, mf.secret, t2Dir, "bravo.mkv", bytes.Repeat([]byte("PassScopedPayloadBravo9876543210"), 1024))
	if err := os.Rename(filepath.Join(t1Dir, "alpha.mkv"), filepath.Join(mf.httpDest1, "alpha.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(t2Dir, "bravo.mkv"), filepath.Join(mf.httpDest2, "bravo.mkv")); err != nil {
		t.Fatal(err)
	}

	dryOut, _ := runCLIForAutoRelocateTest(t, "relocate", "run", "--api-url", mf.baseURL, "--token", mf.secret, "--rule", "http-with-fallback", "--dry-run", "--json")
	dryRes := mustUnmarshalCLI[cli.RelocateReconcileResultDTO](t, dryOut)
	if dryRes.DryRun != 2 || dryRes.Relocated != 0 || mf.httpHits.Load() != 1 || mf.authMismatch.Load() {
		t.Fatalf("unexpected pass-scoped dry-run: res=%+v httpHits=%d authMismatch=%v", dryRes, mf.httpHits.Load(), mf.authMismatch.Load())
	}

	liveOut, _ := runCLIForAutoRelocateTest(t, "relocate", "run", "--api-url", mf.baseURL, "--token", mf.secret, "--rule", "http-with-fallback", "--json")
	liveRes := mustUnmarshalCLI[cli.RelocateReconcileResultDTO](t, liveOut)
	if liveRes.Relocated != 2 || mf.httpHits.Load() != 2 {
		t.Fatalf("unexpected pass-scoped live run: res=%+v httpHits=%d", liveRes, mf.httpHits.Load())
	}
	for _, it := range liveRes.Items {
		if it.LocatorKind != "http_json" || it.Action != "relocated" {
			t.Fatalf("expected http_json relocated item, got %+v", it)
		}
	}
	waitForAutoRelocateTask(t, mf.daemon.client, mf.baseURL, mf.secret, tk1.ID, 10*time.Second, func(d api.TaskDTO) bool {
		return d.State == "seeding" && automation.SameRelocateLocalDir(d.Dir, mf.httpDest1)
	})
	waitForAutoRelocateTask(t, mf.daemon.client, mf.baseURL, mf.secret, tk2.ID, 10*time.Second, func(d api.TaskDTO) bool {
		return d.State == "seeding" && automation.SameRelocateLocalDir(d.Dir, mf.httpDest2)
	})

	// Upstream HTTP 500 -> fallback to local_scan.
	t3Dir := filepath.Join(mf.tempHTTP, "t3")
	tk3 := addSeedingBTTaskForAutoRelocate(t, mf.daemon.client, mf.baseURL, mf.secret, t3Dir, "fallback.mkv", bytes.Repeat([]byte("FallbackScanPayload0123456789abc"), 1024))
	if err := os.Rename(filepath.Join(t3Dir, "fallback.mkv"), filepath.Join(mf.fallbackDest, "fallback.mkv")); err != nil {
		t.Fatal(err)
	}
	mf.failUpstream.Store(true)
	fbOut, _ := runCLIForAutoRelocateTest(t, "relocate", "run", "--api-url", mf.baseURL, "--token", mf.secret, "--rule", "http-with-fallback", "--task", tk3.ID, "--json")
	fbRes := mustUnmarshalCLI[cli.RelocateReconcileResultDTO](t, fbOut)
	if fbRes.Relocated != 1 || len(fbRes.Items) != 1 || fbRes.Items[0].LocatorKind != "local_scan" || !automation.SameRelocateLocalDir(fbRes.Items[0].ToDir, mf.fallbackDest) {
		t.Fatalf("unexpected fallback result: %+v", fbRes)
	}
	waitForAutoRelocateTask(t, mf.daemon.client, mf.baseURL, mf.secret, tk3.ID, 10*time.Second, func(d api.TaskDTO) bool {
		return d.State == "seeding" && automation.SameRelocateLocalDir(d.Dir, mf.fallbackDest)
	})
}

func verifyAutoRelocateNDJSON(t *testing.T, mf *autoRelocateMultiFixture) {
	t.Helper()
	t4Dir := filepath.Join(mf.tempNDJSON, "t4")
	tk4 := addSeedingBTTaskForAutoRelocate(t, mf.daemon.client, mf.baseURL, mf.secret, t4Dir, "ndjson.mkv", bytes.Repeat([]byte("NDJSONManifestPayload0123456789!"), 1024))
	if err := os.Rename(filepath.Join(t4Dir, "ndjson.mkv"), filepath.Join(mf.ndjsonDest, "ndjson.mkv")); err != nil {
		t.Fatal(err)
	}
	ndOut, _ := runCLIForAutoRelocateTest(t, "relocate", "run", "--api-url", mf.baseURL, "--token", mf.secret, "--rule", "ndjson-manifest", "--json")
	ndRes := mustUnmarshalCLI[cli.RelocateReconcileResultDTO](t, ndOut)
	if ndRes.Relocated != 1 || len(ndRes.Items) != 1 || ndRes.Items[0].LocatorKind != "file_json" || !automation.SameRelocateLocalDir(ndRes.Items[0].ToDir, mf.ndjsonDest) {
		t.Fatalf("unexpected ndjson result: %+v", ndRes)
	}
	waitForAutoRelocateTask(t, mf.daemon.client, mf.baseURL, mf.secret, tk4.ID, 10*time.Second, func(d api.TaskDTO) bool {
		return d.State == "seeding" && automation.SameRelocateLocalDir(d.Dir, mf.ndjsonDest)
	})
}

func verifyAutoRelocateDraftTestHintsHistoryAndManual(t *testing.T, mf *autoRelocateMultiFixture) {
	t.Helper()
	t5Dir := filepath.Join(mf.tempHint, "t5")
	tk5 := addSeedingBTTaskForAutoRelocate(t, mf.daemon.client, mf.baseURL, mf.secret, t5Dir, "hinted.mkv", bytes.Repeat([]byte("HintAndManualPayload0123456789XY"), 1024))
	if err := os.Rename(filepath.Join(t5Dir, "hinted.mkv"), filepath.Join(mf.hintDest, "hinted.mkv")); err != nil {
		t.Fatal(err)
	}

	draftRulePath := filepath.Join(mf.root, "draft-rule.json")
	draftRuleBytes, err := jsonv2.Marshal(cli.RelocateRuleConfigDTO{
		ID:          "draft-offline",
		Match:       cli.RelocateMatchConfigDTO{SourcePrefixes: []string{mf.tempHint}, Protocols: []string{"bt"}, States: []string{"seeding", "error:not_found"}},
		SourceCheck: "any_missing",
		VerifyMode:  "quick_hash",
		Locators: []cli.RelocateLocatorConfigDTO{{
			Type:         "file_json",
			Path:         filepath.Join(mf.root, "offline-unused.jsonl"),
			Format:       "ndjson",
			ExtractSpec:  &cli.RelocateJSONExtractSpecDTO{Extract: []cli.RelocateJSONExtractEntryDTO{{Path: "dir"}}},
			AllowedRoots: []string{mf.scanRoot},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(draftRulePath, draftRuleBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	samplePath := filepath.Join(mf.root, "sample.ndjson")
	writeNDJSONLines(t, samplePath, []map[string]string{
		{"dir": filepath.Join(mf.scanRoot, "miss")},
		{"dir": mf.hintDest},
	})

	testOut, _ := runCLIForAutoRelocateTest(t,
		"relocate", "test",
		"--api-url", mf.baseURL, "--token", mf.secret,
		"--rule-file", draftRulePath, "--sample-file", samplePath, "--task", tk5.ID, "--json",
	)
	testRes := mustUnmarshalCLI[cli.RelocateTestResultDTO](t, testOut)
	if testRes.RuleID != "draft-offline" || len(testRes.Tasks) != 1 ||
		testRes.Tasks[0].Decision != "would_relocate" || !automation.SameRelocateLocalDir(testRes.Tasks[0].SelectedDir, mf.hintDest) {
		t.Fatalf("unexpected draft test result: %+v", testRes)
	}
	if !slices.ContainsFunc(testRes.PreflightWarnings, func(w cli.RelocateTestPreflightWarningDTO) bool {
		return w.Code == "path_not_found" && w.LocatorIndex == 0
	}) {
		t.Fatalf("expected path_not_found preflight warning for offline-unused.jsonl, got %+v", testRes.PreflightWarnings)
	}

	// End-to-end preflight propagation (overlap + missing dir + unset env + size/0s settle).
	pfRulePath := filepath.Join(mf.root, "preflight-rule.json")
	pfRuleBytes, err := jsonv2.Marshal(cli.RelocateRuleConfigDTO{
		ID:         "draft-preflight",
		Match:      cli.RelocateMatchConfigDTO{SourcePrefixes: []string{mf.root}, Protocols: []string{"bt"}, States: []string{"seeding"}},
		VerifyMode: "size",
		Locators: []cli.RelocateLocatorConfigDTO{{
			Type:         "http_json",
			URL:          "http://127.0.0.1:9/api",
			HeaderEnv:    map[string]string{"Authorization": "KAKERA_RELOCATE_SECRET_UNSET_E2E"},
			ExtractSpec:  &cli.RelocateJSONExtractSpecDTO{Extract: []cli.RelocateJSONExtractEntryDTO{{Path: "dest"}}},
			AllowedRoots: []string{filepath.Join(mf.root, "nested-missing")},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pfRulePath, pfRuleBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	pfOut, _ := runCLIForAutoRelocateTest(t,
		"relocate", "test",
		"--api-url", mf.baseURL, "--token", mf.secret,
		"--rule-file", pfRulePath, "--sample-file", samplePath, "--json",
	)
	pfRes := mustUnmarshalCLI[cli.RelocateTestResultDTO](t, pfOut)
	for _, wantCode := range []string{"source_target_overlap", "path_not_found", "env_var_unset", "size_verify_zero_settle"} {
		if !slices.ContainsFunc(pfRes.PreflightWarnings, func(w cli.RelocateTestPreflightWarningDTO) bool {
			return w.Code == wantCode
		}) {
			t.Fatalf("missing end-to-end preflight code %q in %+v", wantCode, pfRes.PreflightWarnings)
		}
	}

	hintOut, _ := runCLIForAutoRelocateTest(t,
		"relocate", "run",
		"--api-url", mf.baseURL, "--token", mf.secret,
		"--rule", "hint-only", "--task", tk5.ID, "--hint", mf.hintDest, "--json",
	)
	hintRes := mustUnmarshalCLI[cli.RelocateReconcileResultDTO](t, hintOut)
	if hintRes.Relocated != 1 || len(hintRes.Items) != 1 || hintRes.Items[0].LocatorKind != "hints" || !automation.SameRelocateLocalDir(hintRes.Items[0].ToDir, mf.hintDest) {
		t.Fatalf("unexpected hint run result: %+v", hintRes)
	}
	waitForAutoRelocateTask(t, mf.daemon.client, mf.baseURL, mf.secret, tk5.ID, 10*time.Second, func(d api.TaskDTO) bool {
		return d.State == "seeding" && automation.SameRelocateLocalDir(d.Dir, mf.hintDest)
	})

	histOut, _ := runCLIForAutoRelocateTest(t, "relocate", "history", "--api-url", mf.baseURL, "--token", mf.secret, "--action", "relocated", "--limit", "20", "--json")
	histPage := mustUnmarshalCLI[cli.RelocateHistoryPageDTO](t, histOut)
	if histPage.Total != 5 || len(histPage.Items) != 5 {
		t.Fatalf("expected 5 relocated history rows, got total=%d len=%d", histPage.Total, len(histPage.Items))
	}

	manualOut, _ := runCLIForAutoRelocateTest(t,
		"relocate",
		"--api-url", mf.baseURL, "--token", mf.secret,
		"--dir", mf.manualDest, "--move-files", "--json", tk5.ID,
	)
	movedTask := mustUnmarshalCLI[cli.TaskDTO](t, manualOut)
	if movedTask.ID != tk5.ID || !automation.SameRelocateLocalDir(movedTask.Dir, mf.manualDest) {
		t.Fatalf("unexpected manual relocate output: %+v", movedTask)
	}
	waitForAutoRelocateTask(t, mf.daemon.client, mf.baseURL, mf.secret, tk5.ID, 10*time.Second, func(d api.TaskDTO) bool {
		return d.State == "seeding" && automation.SameRelocateLocalDir(d.Dir, mf.manualDest)
	})
	if _, err := os.Stat(filepath.Join(mf.manualDest, "hinted.mkv")); err != nil {
		t.Fatalf("expected moved file in %s: %v", mf.manualDest, err)
	}
	if _, err := os.Stat(filepath.Join(mf.hintDest, "hinted.mkv")); !os.IsNotExist(err) {
		t.Fatalf("expected source file removed from %s, stat err=%v", mf.hintDest, err)
	}
}
