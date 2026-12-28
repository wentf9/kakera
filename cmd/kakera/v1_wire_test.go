package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"go.uber.org/goleak"
)

func TestSigIntRouter_TriggerShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero sigIntRouter
	zero.TriggerShutdown(false)
	zero.TriggerShutdown(true)
	if zero.WasRPCShutdown() || zero.WasForceAborted() {
		t.Fatal("zero sigIntRouter must remain fail-closed on TriggerShutdown")
	}

	router, gracefulCtx, abortCtx, err := newSigIntRouter(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("newSigIntRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	router.TriggerShutdown(false)
	if gracefulCtx.Err() == nil || !router.WasRPCShutdown() || router.WasInterrupted() || router.WasForceAborted() || abortCtx.Err() != nil {
		t.Fatalf("TriggerShutdown(false) produced invalid router state")
	}

	router.TriggerShutdown(true)
	if abortCtx.Err() == nil || !router.WasForceAborted() || router.WasInterrupted() {
		t.Fatalf("TriggerShutdown(true) must cancel abortCtx without setting WasInterrupted")
	}
}

func TestImportSession_EndToEndDryRunDuplicateSkipAndServePersistence(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	workDir := t.TempDir()
	t.Chdir(workDir)

	payload := bytes.Repeat([]byte("Kakera-session-import-payload-"), 128)
	wantHash := sha256HexBytes(payload)

	var hdrMu sync.Mutex
	var gotHeaderAlpha, gotHeaderBeta string
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/mirror1/file.bin", "/mirror2/file.bin":
			hdrMu.Lock()
			if v := r.Header.Get("X-Session-Header"); v != "" {
				gotHeaderAlpha = v
			}
			if v := r.Header.Get("X-Trace-ID"); v != "" {
				gotHeaderBeta = v
			}
			hdrMu.Unlock()
			http.ServeContent(w, r, "file.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(payload))
		case "/paused.bin":
			http.ServeContent(w, r, "paused.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader([]byte("paused")))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fileSrv.Close)

	const magnetHash = "0123456789abcdef0123456789abcdef01234567"
	sessionContent := strings.Join([]string{
		"# Legacy aria2.session fixture",
		"",
		fileSrv.URL + "/mirror1/file.bin\t" + fileSrv.URL + "/mirror2/file.bin",
		"  out=mirrored.bin",
		"  header=X-Session-Header: alpha",
		"  header=X-Trace-ID: beta",
		"  split=4",
		"",
		fileSrv.URL + "/paused.bin",
		"  out=paused.bin",
		"  dir=./custom-sub",
		"  pause=true",
		"",
		"magnet:?xt=urn:btih:" + magnetHash + "&dn=sample.iso",
		"  pause=true",
		"",
	}, "\n")

	sessionPath := filepath.Join(workDir, "aria2.session")
	if err := os.WriteFile(sessionPath, []byte(sessionContent), 0o600); err != nil {
		t.Fatalf("write aria2.session: %v", err)
	}
	dlDir := filepath.Join(workDir, "downloads")
	stateDir := filepath.Join(workDir, "state")

	var dryOut, dryErr bytes.Buffer
	code := runProcessWithContext(context.Background(), []string{
		"import-session", "--dry-run", "--dir", dlDir, "--state-dir", stateDir, sessionPath,
	}, strings.NewReader(""), &dryOut, &dryErr, staticEnv{}, nil)
	if code != exitCodeOK {
		t.Fatalf("import-session --dry-run exit=%d, want 0 (stderr=%s)", code, dryErr.String())
	}
	if !strings.Contains(dryOut.String(), "dry-run") || !strings.Contains(dryOut.String(), "3 task(s) (1 queued, 2 paused)") {
		t.Fatalf("unexpected dry-run summary: %q", dryOut.String())
	}
	if _, err := os.Stat(filepath.Join(stateDir, "kakera.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run must not create SQLite database, stat err=%v", err)
	}

	var impOut, impErr bytes.Buffer
	code = runProcessWithContext(context.Background(), []string{
		"import-session", "--dir", dlDir, "--state-dir", stateDir, sessionPath,
	}, strings.NewReader(""), &impOut, &impErr, staticEnv{}, nil)
	if code != exitCodeOK {
		t.Fatalf("import-session exit=%d, want 0 (stderr=%s)", code, impErr.String())
	}
	if !strings.Contains(impOut.String(), "imported 3 task(s) (1 queued, 2 paused, 0 skipped duplicates)") {
		t.Fatalf("unexpected import summary: %q", impOut.String())
	}

	var dupOut, dupErr bytes.Buffer
	code = runProcessWithContext(context.Background(), []string{
		"import-session", "--dir", dlDir, "--state-dir", stateDir, sessionPath,
	}, strings.NewReader(""), &dupOut, &dupErr, staticEnv{}, nil)
	if code != exitCodeOK {
		t.Fatalf("second import-session exit=%d, want 0 (stderr=%s)", code, dupErr.String())
	}
	if !strings.Contains(dupOut.String(), "imported 0 task(s) (0 queued, 0 paused, 3 skipped duplicates)") {
		t.Fatalf("unexpected duplicate import summary: %q", dupOut.String())
	}

	wantCustomDir, err := filepath.Abs("./custom-sub")
	if err != nil {
		t.Fatalf("filepath.Abs(custom-sub): %v", err)
	}
	serveArgs := []string{
		"serve",
		"--dir", dlDir,
		"--state-dir", stateDir,
		"--listen-addr", "127.0.0.1",
		"--listen-port", "0",
	}
	runServeTestSession(t, serveArgs, staticEnv{config.EnvCompatAria2Enabled: "true"}, func(addr string) {
		verifyImportedTasksOnServe(t, addr, dlDir, wantHash, wantCustomDir, magnetHash)
	})

	hdrMu.Lock()
	alpha, beta := gotHeaderAlpha, gotHeaderBeta
	hdrMu.Unlock()
	if alpha != "alpha" || beta != "beta" {
		t.Fatalf("imported session headers not sent: X-Session-Header=%q X-Trace-ID=%q", alpha, beta)
	}
}

func verifyImportedTasksOnServe(t *testing.T, addr, dlDir, wantHash, wantCustomDir, magnetHash string) {
	t.Helper()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

	deadline := time.Now().Add(10 * time.Second)
	var completed map[string]any
	for time.Now().Before(deadline) {
		raw := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"stop","method":"aria2.tellStopped","params":[0,10]}`)
		var env struct {
			Result []map[string]any `json:"result"`
		}
		if err := jsonv2.Unmarshal([]byte(raw), &env); err != nil {
			t.Fatalf("unmarshal tellStopped: %v (raw=%s)", err, raw)
		}
		if len(env.Result) > 0 {
			completed = env.Result[0]
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if completed == nil || completed["status"] != "complete" {
		t.Fatalf("queued imported task did not complete: %+v", completed)
	}

	data, err := os.ReadFile(filepath.Join(dlDir, "mirrored.bin"))
	if err != nil {
		t.Fatalf("read mirrored.bin: %v", err)
	}
	if gotHash := sha256HexBytes(data); gotHash != wantHash {
		t.Fatalf("mirrored.bin sha256 = %s, want %s", gotHash, wantHash)
	}

	waitRaw := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"wait","method":"aria2.tellWaiting","params":[0,10]}`)
	var waitEnv struct {
		Result []map[string]any `json:"result"`
	}
	if err := jsonv2.Unmarshal([]byte(waitRaw), &waitEnv); err != nil {
		t.Fatalf("unmarshal tellWaiting: %v (raw=%s)", err, waitRaw)
	}
	if len(waitEnv.Result) != 2 {
		t.Fatalf("tellWaiting len = %d, want 2 (%+v)", len(waitEnv.Result), waitEnv.Result)
	}
	var foundHTTPPaused, foundMagnetPaused bool
	for _, item := range waitEnv.Result {
		if item["status"] != "paused" {
			t.Errorf("expected paused status, got %+v", item)
		}
		if item["infoHash"] == magnetHash {
			foundMagnetPaused = true
			continue
		}
		if item["dir"] == wantCustomDir {
			foundHTTPPaused = true
		}
	}
	if !foundHTTPPaused || !foundMagnetPaused {
		t.Fatalf("missing expected paused tasks (http=%v magnet=%v): %+v", foundHTTPPaused, foundMagnetPaused, waitEnv.Result)
	}
}

func TestImportSession_HelpAndMissingFile(t *testing.T) {
	defer goleak.VerifyNone(t)

	var out, errBuf bytes.Buffer
	code := runProcess([]string{"import-session", "--help"}, strings.NewReader(""), &out, &errBuf)
	if code != exitCodeOK || !strings.Contains(out.String(), "--dry-run") {
		t.Fatalf("import-session --help = (%d, %q, %q)", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = runProcess([]string{"import-session", filepath.Join(t.TempDir(), "nonexistent.session")}, strings.NewReader(""), &out, &errBuf)
	if code != exitCodeError {
		t.Fatalf("missing session file exit = %d, want %d", code, exitCodeError)
	}
}

func TestRunProcess_WebUIEmbeddedExternalAndDisabled(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("enabled-by-default-and-explicit-disable", testWebUIEnabledByDefaultAndExplicitDisable)
	t.Run("embedded-webui", testWebUIEmbedded)
	t.Run("external-readonly-fs", testWebUIExternalReadOnlyFS)
}

func testWebUIEnabledByDefaultAndExplicitDisable(t *testing.T) {
	root := t.TempDir()
	defaultArgs := []string{
		"serve", "--dir", filepath.Join(root, "dl"), "--state-dir", filepath.Join(root, "state"),
		"--listen-addr", "127.0.0.1", "--listen-port", "0",
	}
	runServeTestSession(t, defaultArgs, staticEnv{}, func(addr string) {
		tr := &http.Transport{}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

		resp, err := client.Get("http://" + addr + "/")
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Kakera") {
			t.Fatalf("GET / status with default WebUI = %d %q, want 200 Kakera", resp.StatusCode, string(body))
		}
	})

	disabledArgs := []string{
		"serve", "--dir", filepath.Join(root, "dl2"), "--state-dir", filepath.Join(root, "state2"),
		"--listen-addr", "127.0.0.1", "--listen-port", "0", "--web-ui=false",
	}
	runServeTestSession(t, disabledArgs, staticEnv{}, func(addr string) {
		tr := &http.Transport{}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

		resp, err := client.Get("http://" + addr + "/")
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET / status with --web-ui=false = %d, want 404", resp.StatusCode)
		}
	})
}

func testWebUIEmbedded(t *testing.T) {
	root := t.TempDir()
	args := []string{
		"serve", "--dir", filepath.Join(root, "dl"), "--state-dir", filepath.Join(root, "state"),
		"--listen-addr", "127.0.0.1", "--listen-port", "0", "--web-ui",
	}
	runServeTestSession(t, args, staticEnv{config.EnvCompatAria2Enabled: "true"}, func(addr string) {
		tr := &http.Transport{}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

		resp, err := client.Get("http://" + addr + "/")
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "Kakera") {
			t.Fatalf("GET / embedded = %d %q", resp.StatusCode, string(body))
		}
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing security header X-Content-Type-Options: %+v", resp.Header)
		}
		assertHealthzAndVersionV1(t, client, addr)
	})
}

func testWebUIExternalReadOnlyFS(t *testing.T) {
	root := t.TempDir()
	uiDir := filepath.Join(root, "ariang")
	if err := os.MkdirAll(uiDir, 0o755); err != nil {
		t.Fatalf("mkdir uiDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(uiDir, "index.html"), []byte("<!doctype html><title>CustomAriaNg</title>"), 0o600); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	if err := os.WriteFile(filepath.Join(uiDir, "app.js"), []byte("console.log('ariang');"), 0o600); err != nil {
		t.Fatalf("write app.js: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "outside.txt"), []byte("top-secret"), 0o600); err != nil {
		t.Fatalf("write outside.txt: %v", err)
	}

	args := []string{
		"serve", "--dir", filepath.Join(root, "dl"), "--state-dir", filepath.Join(root, "state"),
		"--listen-addr", "127.0.0.1", "--listen-port", "0", "--web-ui-dir", uiDir,
	}
	runServeTestSession(t, args, staticEnv{config.EnvCompatAria2Enabled: "true"}, func(addr string) {
		tr := &http.Transport{}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

		assertHTTPGetContains(t, client, "http://"+addr+"/", http.StatusOK, "CustomAriaNg")
		assertHTTPGetContains(t, client, "http://"+addr+"/app.js", http.StatusOK, "ariang")

		escResp, err := client.Get("http://" + addr + "/%2e%2e/outside.txt")
		if err != nil {
			t.Fatalf("GET traversal: %v", err)
		}
		escBody, _ := io.ReadAll(escResp.Body)
		_ = escResp.Body.Close()
		if escResp.StatusCode == http.StatusOK || strings.Contains(string(escBody), "top-secret") {
			t.Fatalf("traversal must be rejected, got %d %q", escResp.StatusCode, string(escBody))
		}
		assertHealthzAndVersionV1(t, client, addr)
	})
}

func assertHTTPGetContains(t *testing.T, client *http.Client, targetURL string, wantStatus int, wantSubstr string) {
	t.Helper()
	resp, err := client.Get(targetURL)
	if err != nil {
		t.Fatalf("GET %s: %v", targetURL, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != wantStatus || !strings.Contains(string(body), wantSubstr) {
		t.Fatalf("GET %s = %d %q, want %d containing %q", targetURL, resp.StatusCode, string(body), wantStatus, wantSubstr)
	}
}

func assertHealthzAndVersionV1(t *testing.T, client *http.Client, addr string) {
	t.Helper()
	hResp, err := client.Get("http://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	hBody, _ := io.ReadAll(hResp.Body)
	_ = hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK || !strings.Contains(string(hBody), `"ok"`) {
		t.Fatalf("GET /healthz = %d %s", hResp.StatusCode, string(hBody))
	}

	verResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"v1","method":"aria2.getVersion","params":[]}`)
	var verEnv struct {
		Result struct {
			EnabledFeatures []string `json:"enabledFeatures"`
		} `json:"result"`
	}
	if err := jsonv2.Unmarshal([]byte(verResp), &verEnv); err != nil {
		t.Fatalf("unmarshal getVersion: %v (%s)", err, verResp)
	}
	if !slices.Contains(verEnv.Result.EnabledFeatures, "BitTorrent") {
		t.Fatalf("enabledFeatures = %v, want BitTorrent", verEnv.Result.EnabledFeatures)
	}
}

func TestRunProcess_RPCShutdownAndForceShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, tc := range []struct {
		name     string
		method   string
		wantLog  string
		wantExit int
	}{
		{"graceful-shutdown", "aria2.shutdown", "kakera stopped", exitCodeOK},
		{"force-shutdown", "aria2.forceShutdown", "kakera force-shutdown completed", exitCodeOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			readyCh := make(chan string, 1)
			var stdout, stderr lockedBuffer
			var exitCode int

			args := []string{
				"serve",
				"--dir", filepath.Join(root, "dl"),
				"--state-dir", filepath.Join(root, "state"),
				"--listen-addr", "127.0.0.1",
				"--listen-port", "0",
			}
			env := staticEnv{
				config.EnvCompatAria2Enabled:       "true",
				config.EnvCompatAria2AllowShutdown: "true",
			}
			err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
				if gErr := n.Go(func(context.Context) error {
					exitCode = runProcessWithContext(context.Background(), args, strings.NewReader(""), &stdout, &stderr, env, &serveHooks{
						onReady: func(addr string) { readyCh <- addr },
					})
					return nil
				}); gErr != nil {
					return gErr
				}
				return n.Go(func(context.Context) error {
					select {
					case addr := <-readyCh:
						tr := &http.Transport{}
						defer tr.CloseIdleConnections()
						client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
						resp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"sd","method":"`+tc.method+`","params":[]}`)
						if !strings.Contains(resp, `"OK"`) {
							t.Errorf("%s response = %s, want OK", tc.method, resp)
						}
					case <-time.After(10 * time.Second):
						t.Errorf("timed out waiting for readiness (stderr=%s)", stderr.String())
					}
					return nil
				})
			})
			if err != nil {
				t.Fatalf("conc.RunWait: %v", err)
			}
			if exitCode != tc.wantExit {
				t.Fatalf("%s exit code = %d, want %d (stderr=%s)", tc.method, exitCode, tc.wantExit, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantLog) {
				t.Fatalf("stderr missing %q: %s", tc.wantLog, stderr.String())
			}
		})
	}
}

func TestRunProcess_WebhookHMACSHA256OnDownloadComplete(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const webhookSecret = "WebhookHMACSecret-99"
	payload := []byte("webhook-complete-download-payload-bytes")
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "hooked.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(payload))
	}))
	t.Cleanup(fileSrv.Close)

	type capturedHook struct {
		hookHeader   string
		sigHeader    string
		customHeader string
		body         []byte
	}
	hookCh := make(chan capturedHook, 4)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		hookCh <- capturedHook{
			hookHeader:   r.Header.Get("X-Kakera-Hook"),
			sigHeader:    r.Header.Get("X-Kakera-Signature-256"),
			customHeader: r.Header.Get("X-Hook-Env"),
			body:         body,
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(hookSrv.Close)

	root := t.TempDir()
	cfgPath := filepath.Join(root, "hooks.yaml")
	yamlDoc := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
compat:
  aria2:
    enabled: true
hooks:
  webhooks:
    - url: %s
      secret: %s
      headers:
        X-Hook-Env: test-v1
      events:
        - on-download-complete
`, strconv.Quote(hookSrv.URL+"/notify"), strconv.Quote(webhookSecret))
	if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
		t.Fatalf("write hooks.yaml: %v", err)
	}

	var stderr lockedBuffer
	var exitCode int
	readyCh := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	args := []string{
		"serve",
		"--config", cfgPath,
		"--dir", filepath.Join(root, "dl"),
		"--state-dir", filepath.Join(root, "state"),
	}
	var gotTaskID string
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(context.Context) error {
			exitCode = runProcessWithContext(ctx, args, strings.NewReader(""), io.Discard, &stderr, staticEnv{}, &serveHooks{
				onReady: func(addr string) { readyCh <- addr },
			})
			return nil
		}); gErr != nil {
			return gErr
		}
		return n.Go(func(context.Context) error {
			defer cancel()
			select {
			case addr := <-readyCh:
				tr := &http.Transport{}
				defer tr.CloseIdleConnections()
				client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
				addResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"1","method":"aria2.addUri","params":[["`+fileSrv.URL+`/hooked.bin"],{"out":"hooked.bin"}]}`)
				var addEnv struct {
					Result string `json:"result"`
				}
				if uErr := jsonv2.Unmarshal([]byte(addResp), &addEnv); uErr != nil || len(addEnv.Result) != 16 {
					t.Errorf("addUri failed: resp=%s err=%v", addResp, uErr)
					return nil
				}
				gotTaskID = addEnv.Result
				waitWireTaskComplete(t, client, addr, gotTaskID)
			case <-time.After(10 * time.Second):
				t.Errorf("timed out waiting for readiness (stderr=%s)", stderr.String())
			}
			return nil
		})
	})
	if err != nil {
		t.Fatalf("conc.RunWait: %v", err)
	}
	if exitCode != exitCodeOK {
		t.Fatalf("serve exit code = %d, want 0 (stderr=%s)", exitCode, stderr.String())
	}

	select {
	case rec := <-hookCh:
		if rec.hookHeader != "on-download-complete" || rec.customHeader != "test-v1" {
			t.Fatalf("unexpected webhook headers: hook=%q custom=%q", rec.hookHeader, rec.customHeader)
		}
		mac := hmac.New(sha256.New, []byte(webhookSecret))
		_, _ = mac.Write(rec.body)
		wantSig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
		if rec.sigHeader != wantSig {
			t.Fatalf("X-Kakera-Signature-256 = %q, want %q", rec.sigHeader, wantSig)
		}
		var bodyObj struct {
			Hook   string `json:"hook"`
			TaskID string `json:"task_id"`
		}
		if err := jsonv2.Unmarshal(rec.body, &bodyObj); err != nil {
			t.Fatalf("unmarshal webhook body: %v (%s)", err, string(rec.body))
		}
		if bodyObj.Hook != "on-download-complete" || bodyObj.TaskID != gotTaskID {
			t.Fatalf("webhook payload = %+v, want hook=on-download-complete task_id=%s", bodyObj, gotTaskID)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for webhook delivery (stderr=%s)", stderr.String())
	}

	if strings.Contains(stderr.String(), webhookSecret) {
		t.Fatalf("daemon stderr leaked webhook secret")
	}
}

func TestRunProcess_CustomDNSAndBitTorrentWired(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	root := t.TempDir()
	cfgPath := filepath.Join(root, "v1-bt-dns.yaml")
	const yamlDoc = `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
compat:
  aria2:
    enabled: true
network:
  ip_preference: ipv4_first
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
`
	if err := os.WriteFile(cfgPath, []byte(yamlDoc), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	payload := []byte("custom-dns-v1-download-payload")
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "dns.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(payload))
	}))
	t.Cleanup(fileSrv.Close)

	const announce = "http://127.0.0.1:1/announce"
	torrentBencode := fmt.Appendf(nil, "d8:announce%d:%s4:infod6:lengthi16384e4:name8:test.bin12:piece lengthi16384e6:pieces20:01234567890123456789ee", len(announce), announce)
	torrentB64 := base64.StdEncoding.EncodeToString(torrentBencode)

	dlDir := filepath.Join(root, "dl")
	args := []string{
		"serve",
		"--config", cfgPath,
		"--dir", dlDir,
		"--state-dir", filepath.Join(root, "state"),
	}
	runServeTestSession(t, args, staticEnv{}, func(addr string) {
		tr := &http.Transport{}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}

		httpAddResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"h1","method":"aria2.addUri","params":[["`+fileSrv.URL+`/dns.bin"],{"out":"dns.bin"}]}`)
		var httpAddEnv struct {
			Result string         `json:"result"`
			Error  map[string]any `json:"error"`
		}
		if err := jsonv2.Unmarshal([]byte(httpAddResp), &httpAddEnv); err != nil || httpAddEnv.Error != nil || len(httpAddEnv.Result) != 16 {
			t.Fatalf("HTTP addUri under custom DNS failed: resp=%s err=%v", httpAddResp, err)
		}
		waitWireTaskComplete(t, client, addr, httpAddEnv.Result)
		gotHTTP, err := os.ReadFile(filepath.Join(dlDir, "dns.bin"))
		if err != nil || !bytes.Equal(gotHTTP, payload) {
			t.Fatalf("custom DNS downloaded file mismatch: err=%v got=%q", err, string(gotHTTP))
		}

		addResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"bt1","method":"aria2.addTorrent","params":["`+torrentB64+`"]}`)
		var addEnv struct {
			Result string         `json:"result"`
			Error  map[string]any `json:"error"`
		}
		if err := jsonv2.Unmarshal([]byte(addResp), &addEnv); err != nil || addEnv.Error != nil || len(addEnv.Result) != 16 {
			t.Fatalf("aria2.addTorrent failed: resp=%s err=%v", addResp, err)
		}
		gid := addEnv.Result

		stResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"bt2","method":"aria2.tellStatus","params":["`+gid+`"]}`)
		var stEnv struct {
			Result map[string]any `json:"result"`
		}
		if err := jsonv2.Unmarshal([]byte(stResp), &stEnv); err != nil {
			t.Fatalf("unmarshal tellStatus: %v (%s)", err, stResp)
		}
		ih, _ := stEnv.Result["infoHash"].(string)
		if len(ih) != 40 {
			t.Fatalf("BT tellStatus infoHash = %q, want 40-char hex", ih)
		}

		peersResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"bt3","method":"aria2.getPeers","params":["`+gid+`"]}`)
		var peersEnv struct {
			Result []any          `json:"result"`
			Error  map[string]any `json:"error"`
		}
		if err := jsonv2.Unmarshal([]byte(peersResp), &peersEnv); err != nil || peersEnv.Error != nil {
			t.Fatalf("aria2.getPeers failed: resp=%s err=%v", peersResp, err)
		}

		rmResp := postWireRPC(t, client, addr, `{"jsonrpc":"2.0","id":"bt4","method":"aria2.forceRemove","params":["`+gid+`"]}`)
		if !strings.Contains(rmResp, `"`+gid+`"`) {
			t.Fatalf("aria2.forceRemove failed: %s", rmResp)
		}
	})
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestImportSession_PreservesPreExistingFinalizingAndActiveTasks(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatalf("mkdir dlDir: %v", err)
	}

	partContent := []byte("in-flight-finalizing-part-payload")
	partPath := filepath.Join(dlDir, "fin.bin.part")
	finalPath := filepath.Join(dlDir, "fin.bin")
	if err := os.WriteFile(partPath, partContent, 0o600); err != nil {
		t.Fatalf("write fin.bin.part: %v", err)
	}

	sfs := osfs.NewScopedFS()
	targetLocalDir, err := osfs.ResolveLocalDir(dlDir)
	if err != nil {
		t.Fatalf("ResolveLocalDir(dlDir): %v", err)
	}
	stateLocalDir, err := osfs.ResolveLocalDir(stateDir)
	if err != nil {
		t.Fatalf("ResolveLocalDir(stateDir): %v", err)
	}
	dbName, err := pathalg.ParseLocalRootedDestFor("kakera.db", sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(dbName): %v", err)
	}
	finRel, err := pathalg.ParseLocalRootedDestFor("fin.bin", sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(fin.bin): %v", err)
	}

	finID := task.TaskID(1001)
	actID := task.TaskID(1002)
	seedPreExistingImportDB(t, sfs, stateLocalDir, dbName, targetLocalDir, finID, actID, finRel, int64(len(partContent)))

	sessionPath := filepath.Join(root, "aria2.session")
	sessionDoc := strings.Join([]string{
		"http://127.0.0.1:1/new-queued.bin",
		"  out=new-queued.bin",
		"",
		"http://127.0.0.1:1/new-paused.bin",
		"  out=new-paused.bin",
		"  pause=true",
		"",
	}, "\n")
	if err := os.WriteFile(sessionPath, []byte(sessionDoc), 0o600); err != nil {
		t.Fatalf("write aria2.session: %v", err)
	}

	var outBuf, errBuf bytes.Buffer
	code := runProcessWithContext(context.Background(), []string{
		"import-session", "--dir", dlDir, "--state-dir", stateDir, sessionPath,
	}, strings.NewReader(""), &outBuf, &errBuf, staticEnv{}, nil)
	if code != exitCodeOK {
		t.Fatalf("import-session exit = %d, want 0 (stderr=%s)", code, errBuf.String())
	}
	if !strings.Contains(outBuf.String(), "imported 2 task(s) (1 queued, 1 paused, 0 skipped duplicates)") {
		t.Fatalf("unexpected import output: %q", outBuf.String())
	}

	gotPart, err := os.ReadFile(partPath)
	if err != nil || !bytes.Equal(gotPart, partContent) {
		t.Fatalf("fin.bin.part altered during offline import: err=%v got=%q", err, string(gotPart))
	}
	if _, err := os.Stat(finalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fin.bin must not be finalized during offline import: stat err=%v", err)
	}

	verifyPostOfflineImportDB(t, sfs, stateLocalDir, dbName, finID, actID)
}

func seedPreExistingImportDB(
	t *testing.T,
	sfs *osfs.ScopedFS,
	stateDir pathalg.LocalDir,
	dbName pathalg.LocalRootedDest,
	targetDir pathalg.LocalDir,
	finID, actID task.TaskID,
	finRel pathalg.LocalRootedDest,
	partLen int64,
) {
	t.Helper()
	store, err := sqlite.Open(context.Background(), sqlite.Config{FS: sfs, Dir: stateDir, DBName: dbName})
	if err != nil {
		t.Fatalf("sqlite.Open(seed): %v", err)
	}
	defer func() { _ = store.Close() }()

	now := time.Unix(1_700_000_000, 0).UTC()
	finTask := &task.Task{
		ID:              finID,
		Protocol:        task.ProtocolHTTP,
		State:           task.StateFinalizing,
		FinalizingPhase: task.FinalizingPhaseCopying,
		QueueOrder:      1,
		Name:            "fin.bin",
		URIs:            []string{"http://127.0.0.1:1/fin.bin"},
		TargetDir:       targetDir,
		Files: []task.TaskFile{{
			Index:           0,
			RelPath:         finRel,
			Length:          partLen,
			CompletedLength: partLen,
			Selected:        true,
		}},
		Progress:  task.TaskProgress{TotalLength: partLen, CompletedLength: partLen},
		CreatedAt: now,
		UpdatedAt: now,
	}
	actTask := &task.Task{
		ID:              actID,
		Protocol:        task.ProtocolHTTP,
		State:           task.StateActive,
		FinalizingPhase: task.FinalizingPhaseNone,
		QueueOrder:      2,
		Name:            "crashed.bin",
		URIs:            []string{"http://127.0.0.1:1/crashed.bin"},
		TargetDir:       targetDir,
		Progress:        task.TaskProgress{TotalLength: 8192, CompletedLength: 4096},
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := store.CreateTask(context.Background(), finTask); err != nil {
		t.Fatalf("CreateTask(finTask): %v", err)
	}
	if err := store.CreateTask(context.Background(), actTask); err != nil {
		t.Fatalf("CreateTask(actTask): %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("store.Close(seed): %v", err)
	}
}

func verifyPostOfflineImportDB(
	t *testing.T,
	sfs *osfs.ScopedFS,
	stateDir pathalg.LocalDir,
	dbName pathalg.LocalRootedDest,
	finID, actID task.TaskID,
) {
	t.Helper()
	store, err := sqlite.Open(context.Background(), sqlite.Config{FS: sfs, Dir: stateDir, DBName: dbName})
	if err != nil {
		t.Fatalf("sqlite.Open(verify): %v", err)
	}
	defer func() { _ = store.Close() }()

	finGot, err := store.GetTask(context.Background(), finID)
	if err != nil {
		t.Fatalf("GetTask(finID): %v", err)
	}
	if finGot.State != task.StateFinalizing || finGot.FinalizingPhase != task.FinalizingPhaseCopying {
		t.Fatalf("pre-existing Finalizing task mutated: state=%s phase=%q", finGot.State, finGot.FinalizingPhase)
	}

	actGot, err := store.GetTask(context.Background(), actID)
	if err != nil {
		t.Fatalf("GetTask(actID): %v", err)
	}
	if actGot.State != task.StateActive || actGot.Progress.CompletedLength != 4096 {
		t.Fatalf("pre-existing Active task mutated: state=%s completed=%d", actGot.State, actGot.Progress.CompletedLength)
	}

	allTasks, err := store.ListTasks(context.Background(), ports.TaskQuery{Order: ports.TaskOrderQueueAsc})
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(allTasks) != 4 {
		t.Fatalf("total persisted tasks = %d, want 4", len(allTasks))
	}
	var sawPending, sawPaused bool
	for _, tk := range allTasks {
		switch tk.Name {
		case "new-queued.bin":
			if tk.State != task.StatePending {
				t.Errorf("new-queued.bin state = %s, want Pending", tk.State)
			}
			sawPending = true
		case "new-paused.bin":
			if tk.State != task.StatePaused {
				t.Errorf("new-paused.bin state = %s, want Paused", tk.State)
			}
			sawPaused = true
		}
	}
	if !sawPending || !sawPaused {
		t.Fatalf("missing newly imported tasks (pending=%v paused=%v)", sawPending, sawPaused)
	}
}

func TestEvaluateForceShutdownExitCode_PreservesNonCancelErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	logger := slog.New(slog.DiscardHandler)
	errSQLiteIO := errors.New("sqlite wal_checkpoint disk I/O error")

	t.Run("rpc-force-shutdown-ignores-only-context-errors", func(t *testing.T) {
		router, _, _, err := newSigIntRouter(context.Background(), nil, nil)
		if err != nil {
			t.Fatalf("newSigIntRouter: %v", err)
		}
		defer func() { _ = router.Close() }()
		router.TriggerShutdown(true)

		cancelOnly := errors.Join(
			fmt.Errorf("shutdown stage entry-servers: %w", context.Canceled),
			fmt.Errorf("shutdown stage core-engine: %w", context.DeadlineExceeded),
		)
		if code := evaluateShutdownExitCode(logger, router, cancelOnly); code != exitCodeOK {
			t.Fatalf("cancel-only forceShutdown exit = %d, want %d", code, exitCodeOK)
		}
		if code := evaluateShutdownExitCode(logger, router, nil); code != exitCodeOK {
			t.Fatalf("nil-error forceShutdown exit = %d, want %d", code, exitCodeOK)
		}
	})

	t.Run("rpc-force-shutdown-preserves-storage-error-joined-with-cancel", func(t *testing.T) {
		router, gracefulCtx, abortCtx, err := newSigIntRouter(context.Background(), nil, nil)
		if err != nil {
			t.Fatalf("newSigIntRouter: %v", err)
		}
		defer func() { _ = router.Close() }()

		stack := newShutdownStack(2 * time.Second)
		stack.Add("sqlite-store", func(context.Context) error {
			return errSQLiteIO
		})
		stack.Add("core-engine", func(shutCtx context.Context) error {
			return errors.Join(shutCtx.Err(), context.DeadlineExceeded)
		})
		stack.Add("entry-servers", func(shutCtx context.Context) error {
			return shutCtx.Err()
		})

		router.TriggerShutdown(true)
		shutErr := stack.ShutdownWithAbort(gracefulCtx, abortCtx)

		nonCancel := filterForceShutdownErrors(shutErr)
		if !errors.Is(nonCancel, errSQLiteIO) {
			t.Fatalf("filterForceShutdownErrors(%v) = %v, want wrapped %v", shutErr, nonCancel, errSQLiteIO)
		}
		if code := evaluateShutdownExitCode(logger, router, shutErr); code != exitCodeError {
			t.Fatalf("forceShutdown with sqlite I/O error exit = %d, want %d", code, exitCodeError)
		}
	})

	t.Run("double-signal-force-abort-still-returns-sigint", func(t *testing.T) {
		sigCh := make(chan os.Signal, 2)
		router, _, abortCtx, err := newSigIntRouter(context.Background(), sigCh, nil)
		if err != nil {
			t.Fatalf("newSigIntRouter: %v", err)
		}
		defer func() { _ = router.Close() }()

		sigCh <- os.Interrupt
		sigCh <- os.Interrupt
		select {
		case <-abortCtx.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for double signal abort")
		}
		if code := evaluateShutdownExitCode(logger, router, errSQLiteIO); code != exitCodeSIGINT {
			t.Fatalf("double-signal force abort exit = %d, want %d", code, exitCodeSIGINT)
		}
	})
}
