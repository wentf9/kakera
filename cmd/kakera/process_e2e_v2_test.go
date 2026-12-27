//go:build e2e

package main

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/termstyle"
	"go.uber.org/goleak"
)

func TestE2E_V2_CompiledBinaryCLIClientSSEMetricsAndHotSwap(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const (
		payloadSize int64 = 4 * e2eMiB
		apiSecret         = "e2e-v2-secret-77"
		swapHdrVal        = "v2-e2e-hotswap-ok"
	)

	binPath, _ := e2eBinaryPath(t)
	slowSpec := newE2EFileSpec(707, payloadSize, `"e2e-v2-swap"`, "")
	slowSpec.throttleBps.Store(128 << 10)
	fastSpec := newE2EFileSpec(707, payloadSize, `"e2e-v2-swap"`, "")
	wantHash := fastSpec.sha256Hex()

	seg0 := bytes.Repeat([]byte("E2E-HLS-SEG0-"), 256)
	seg1 := bytes.Repeat([]byte("E2E-HLS-SEG1-"), 256)
	wantHLS := append(append([]byte(nil), seg0...), seg1...)

	var gotSwapHeader atomic.Value
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow.bin":
			serveE2EFile(w, r, slowSpec)
		case "/fast.bin":
			gotSwapHeader.Store(r.Header.Get("X-E2E-Swap"))
			serveE2EFile(w, r, fastSpec)
		case "/stream/index.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nseg0.ts\n#EXTINF:4.0,\nseg1.ts\n#EXT-X-ENDLIST\n")
		case "/stream/seg0.ts":
			http.ServeContent(w, r, "seg0.ts", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(seg0))
		case "/stream/seg1.ts":
			http.ServeContent(w, r, "seg1.ts", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(seg1))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(httpSrv.Close)

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	daemon := startE2EDaemon(t, dlDir, stateDir, apiSecret)

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	if st, _ := doV2HTTP(t, client, http.MethodGet, "http://"+daemon.addr+"/api/v2/events", "", ""); st != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /api/v2/events = %d, want 401", st)
	}
	if st, _ := doV2HTTP(t, client, http.MethodGet, "http://"+daemon.addr+"/debug/pprof/", apiSecret, ""); st != http.StatusNotFound {
		t.Fatalf("default GET /debug/pprof/ = %d, want 404", st)
	}

	sseCtx, cancelSSE := context.WithCancel(context.Background())
	defer cancelSSE()
	sseReady := make(chan struct{})
	sseEvents := make(chan string, 128)
	sseErrCh := make(chan error, 1)

	sseNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery(e2e-sse): %v", err)
	}
	defer func() {
		cancelSSE()
		_ = sseNursery.Close()
	}()
	if err := sseNursery.Go(func(context.Context) error {
		sseErrCh <- readV2SSEStream(sseCtx, daemon.addr, apiSecret, sseReady, sseEvents)
		return nil
	}); err != nil {
		t.Fatalf("launch e2e SSE reader: %v", err)
	}
	select {
	case <-sseReady:
	case sseErr := <-sseErrCh:
		t.Fatalf("SSE failed before ready: %v", sseErr)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for e2e SSE ready")
	}

	cliEnv := append(os.Environ(),
		"KAKERA_API_URL=http://"+daemon.addr,
		"KAKERA_RPC_SECRET="+apiSecret,
	)

	verifyE2ECompiledCLISubcommands(t, binPath, cliEnv, client, daemon.addr, apiSecret, httpSrv.URL, swapHdrVal)

	hlsAddOut := mustExecE2ECLI(t, binPath, cliEnv, "add", "--json", "--out", "e2e-v2-hls.ts", httpSrv.URL+"/stream/index.m3u8")
	var hlsTask api.TaskDTO
	if err := jsonv2.Unmarshal([]byte(hlsAddOut), &hlsTask); err != nil || hlsTask.Protocol != "hls" {
		t.Fatalf("compiled kakera add m3u8 = (%+v, %v), want protocol=hls (out=%s)", hlsTask, err, hlsAddOut)
	}
	waitV2TaskState(t, client, daemon.addr, apiSecret, hlsTask.GID, "completed")

	waitV2SSEEvents(t, sseEvents, map[string]bool{
		"task_added":         true,
		"task_state_changed": true,
		"task_completed":     true,
	})
	cancelSSE()
	_ = sseNursery.Close()

	verifyE2EPrometheusMetrics(t, client, daemon.addr, apiSecret)

	if gotHdr, _ := gotSwapHeader.Load().(string); gotHdr != swapHdrVal {
		t.Fatalf("hotswap X-E2E-Swap header = %q, want %q", gotHdr, swapHdrVal)
	}
	gotHash, gotLen := sha256FileHex(t, filepath.Join(dlDir, "e2e-v2-swap.bin"))
	if gotLen != payloadSize || gotHash != wantHash {
		t.Fatalf("e2e-v2-swap.bin mismatch: len=%d (want %d) sha256=%s (want %s)", gotLen, payloadSize, gotHash, wantHash)
	}
	gotHLS, readErr := os.ReadFile(filepath.Join(dlDir, "e2e-v2-hls.ts"))
	if readErr != nil || !bytes.Equal(gotHLS, wantHLS) {
		t.Fatalf("e2e-v2-hls.ts mismatch: len=%d err=%v, want %d bytes", len(gotHLS), readErr, len(wantHLS))
	}

	daemon.StopGracefully(t, 10*time.Second)
	if strings.Contains(daemon.Stderr(), apiSecret) {
		t.Fatal("daemon stderr leaked API secret")
	}
}

func verifyE2ECompiledCLISubcommands(
	t *testing.T,
	binPath string,
	cliEnv []string,
	client *http.Client,
	addr, apiSecret, srvURL, swapHdrVal string,
) {
	t.Helper()

	addOut := mustExecE2ECLI(t, binPath, cliEnv, "add", "--json", "--out", "e2e-v2-swap.bin", "--split", "2", srvURL+"/slow.bin")
	var added api.TaskDTO
	if err := jsonv2.Unmarshal([]byte(addOut), &added); err != nil || len(added.GID) != 16 {
		t.Fatalf("compiled kakera add --json failed: err=%v out=%s", err, addOut)
	}

	lsOut := mustExecE2ECLI(t, binPath, cliEnv, "ls", "--json", "--q", "e2e-v2-swap")
	var listResp api.TaskListResponse
	if err := jsonv2.Unmarshal([]byte(lsOut), &listResp); err != nil {
		t.Fatalf("compiled kakera ls --json unmarshal: %v (out=%s)", err, lsOut)
	}
	if listResp.Total != 1 || len(listResp.Items) != 1 || listResp.Items[0].GID != added.GID {
		t.Fatalf("compiled kakera ls --json mismatch: %+v", listResp)
	}

	statusOut := mustExecE2ECLI(t, binPath, cliEnv, "status", "--color=never", added.GID)
	if !strings.Contains(statusOut, added.GID) || !strings.Contains(statusOut, "e2e-v2-swap.bin") || termstyle.StripANSI(statusOut) != statusOut {
		t.Fatalf("compiled kakera status output unexpected: %q", statusOut)
	}

	pauseOut := mustExecE2ECLI(t, binPath, cliEnv, "pause", "--color=never", added.GID)
	if !strings.Contains(pauseOut, added.GID) {
		t.Fatalf("compiled kakera pause output unexpected: %q", pauseOut)
	}
	waitV2TaskState(t, client, addr, apiSecret, added.GID, "paused")

	swapOut := mustExecE2ECLI(t, binPath, cliEnv, "hotswap", "--json", added.GID, srvURL+"/fast.bin", "--header", "X-E2E-Swap: "+swapHdrVal)
	var swapped api.TaskDTO
	if err := jsonv2.Unmarshal([]byte(swapOut), &swapped); err != nil || swapped.GID != added.GID {
		t.Fatalf("compiled kakera hotswap --json failed: err=%v out=%s", err, swapOut)
	}

	resumeOut := mustExecE2ECLI(t, binPath, cliEnv, "resume", "--color=never", added.GID)
	if !strings.Contains(resumeOut, added.GID) {
		t.Fatalf("compiled kakera resume output unexpected: %q", resumeOut)
	}
	waitV2TaskState(t, client, addr, apiSecret, added.GID, "completed")
}

func verifyE2EPrometheusMetrics(t *testing.T, client *http.Client, addr, apiSecret string) {
	t.Helper()
	st, body := doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/metrics", apiSecret, "")
	if st != http.StatusOK {
		t.Fatalf("GET /metrics = %d %s, want 200", st, body)
	}
	for _, want := range []string{
		"kakera_download_speed_bytes_per_second",
		`kakera_tasks_by_state{state="completed"} 2`,
		"kakera_disk_writes_total",
		"kakera_disk_bytes_written_total",
		"kakera_disk_write_latency_seconds_bucket",
		"kakera_disk_buffer_in_flight_bytes",
		"kakera_goroutines",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /metrics missing %q:\n%s", want, body)
		}
	}
}

func execE2ECLI(t *testing.T, binPath string, env []string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Env = env
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func mustExecE2ECLI(t *testing.T, binPath string, env []string, args ...string) string {
	t.Helper()
	stdout, _ := mustExecE2ECLIWithStderr(t, binPath, env, args...)
	return stdout
}

func mustExecE2ECLIWithStderr(t *testing.T, binPath string, env []string, args ...string) (string, string) {
	t.Helper()
	stdout, stderr, err := execE2ECLI(t, binPath, env, args...)
	if err != nil {
		t.Fatalf("compiled kakera %v failed: %v\nstdout:\n%s\nstderr:\n%s", args, err, stdout, stderr)
	}
	return stdout, stderr
}

func mustFailE2ECLI(t *testing.T, binPath string, env []string, args ...string) (string, string) {
	t.Helper()
	stdout, stderr, err := execE2ECLI(t, binPath, env, args...)
	if err == nil {
		t.Fatalf("compiled kakera %v succeeded unexpectedly\nstdout:\n%s\nstderr:\n%s", args, stdout, stderr)
	}
	return stdout, stderr
}

func TestE2E_V2_CompiledBinaryCLI23SubcommandsAndDirectMode(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const apiSecret = "e2e-cli23-secret-91"

	binPath, _ := e2eBinaryPath(t)
	pauseSpec := newE2EFileSpec(801, 4<<20, `"e2e-cli23-pause"`, "")
	pauseSpec.throttleBps.Store(64 << 10)
	retrySpec := newE2EFileSpec(802, 128<<10, `"e2e-cli23-retry"`, "")
	directSpec := newE2EFileSpec(803, 256<<10, `"e2e-cli23-direct"`, "")

	var retry1OK, retryAllOK atomic.Bool
	httpSrv := startCLI23E2EHTTPServer(t, pauseSpec, retrySpec, directSpec, &retry1OK, &retryAllOK)

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	cfgPath := filepath.Join(root, "kakera.yaml")
	writeCLI23E2EYAML(t, cfgPath, 100)

	daemon := startE2EDaemon(t, dlDir, stateDir, apiSecret, "--config", cfgPath)

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	cliEnv := buildCLI23E2EEnv(false,
		"KAKERA_API_URL=http://"+daemon.addr,
		"KAKERA_RPC_SECRET="+apiSecret,
	)

	verifyE2ECLI23Config(t, binPath, cliEnv, cfgPath)
	verifyE2ECLI23ConfigOptions(t, binPath, cliEnv)
	verifyE2ECLI23BTBans(t, binPath, cliEnv)
	verifyE2ECLI23AddTorrentAndRM(t, binPath, cliEnv, client, daemon.addr, apiSecret, root)
	verifyE2ECLI23Retry(t, binPath, cliEnv, client, daemon.addr, apiSecret, dlDir, httpSrv.URL, retrySpec, &retry1OK, &retryAllOK)

	daemon.StopGracefully(t, 10*time.Second)
	if strings.Contains(daemon.Stderr(), apiSecret) {
		t.Fatal("daemon stderr leaked API secret")
	}

	verifyE2ECLI23DirectDownload(t, binPath, root, httpSrv.URL+"/direct.bin", directSpec)
}

func startCLI23E2EHTTPServer(
	t *testing.T,
	pauseSpec, retrySpec, directSpec e2eFileSpec,
	retry1OK, retryAllOK *atomic.Bool,
) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow-pause.bin":
			serveE2EFile(w, r, pauseSpec)
		case "/retry-one.bin":
			if !retry1OK.Load() {
				http.NotFound(w, r)
				return
			}
			serveE2EFile(w, r, retrySpec)
		case "/retry-all.bin":
			if !retryAllOK.Load() {
				http.NotFound(w, r)
				return
			}
			serveE2EFile(w, r, retrySpec)
		case "/direct.bin":
			serveE2EFile(w, r, directSpec)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writeCLI23E2EYAML(t *testing.T, cfgPath string, historyMaxItems int) {
	t.Helper()
	content := fmt.Sprintf(`log:
  level: info
storage:
  history_max_items: %d
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_lpd: false
  enable_port_forwarding: false
  enable_pex: false
  anti_leech:
    enabled: true
`, historyMaxItems)
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", cfgPath, err)
	}
}

func buildCLI23E2EEnv(stripTMPDIR bool, overrides ...string) []string {
	base := os.Environ()
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if strings.HasPrefix(kv, "KAKERA_") {
			continue
		}
		if stripTMPDIR && strings.HasPrefix(kv, "TMPDIR=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, overrides...)
}

func verifyE2ECLI23Config(t *testing.T, binPath string, cliEnv []string, cfgPath string) {
	t.Helper()

	wantCfgPath := cfgPath
	if resolved, err := filepath.EvalSymlinks(cfgPath); err == nil {
		wantCfgPath = resolved
	}

	snap := mustGetE2EConfigSnapshot(t, binPath, cliEnv)
	if filepath.Clean(snap.ConfigFile) != filepath.Clean(wantCfgPath) || !snap.HasRPCSecret {
		t.Fatalf("config get snapshot metadata unexpected: config_file=%q (want %q) has_rpc_secret=%v",
			snap.ConfigFile, wantCfgPath, snap.HasRPCSecret)
	}
	assertConfigSectionLeaf(t, snap.Config, "log", "level", "info")
	assertConfigSectionLeaf(t, snap.Config, "storage", "history_max_items", float64(100))

	setTempOut := mustExecE2ECLI(t, binPath, cliEnv, "config", "set", "--temporary", "--color=never", "log.level=debug")
	if !strings.Contains(setTempOut, "Updated") {
		t.Fatalf("config set --temporary unexpected output: %q", setTempOut)
	}
	snap = mustGetE2EConfigSnapshot(t, binPath, cliEnv)
	assertConfigSectionLeaf(t, snap.Config, "log", "level", "debug")
	if !slices.Contains(snap.RuntimeOverrides, "log.level") {
		t.Fatalf("expected log.level in runtime_overrides, got %v", snap.RuntimeOverrides)
	}

	setDBOut := mustExecE2ECLI(t, binPath, cliEnv, "config", "set", "--color=never", "storage.history_max_items=50")
	if !strings.Contains(setDBOut, "Updated") {
		t.Fatalf("config set storage.history_max_items unexpected output: %q", setDBOut)
	}
	snap = mustGetE2EConfigSnapshot(t, binPath, cliEnv)
	assertConfigSectionLeaf(t, snap.Config, "storage", "history_max_items", float64(50))
	if !slices.Contains(snap.DBOverrides, "storage.history_max_items") {
		t.Fatalf("expected storage.history_max_items in db_overrides, got %v", snap.DBOverrides)
	}

	resetOut := mustExecE2ECLI(t, binPath, cliEnv, "config", "reset", "--scope", "all", "--color=never", "log.level", "storage.history_max_items")
	if !strings.Contains(resetOut, "Reset") {
		t.Fatalf("config reset unexpected output: %q", resetOut)
	}
	snap = mustGetE2EConfigSnapshot(t, binPath, cliEnv)
	assertConfigSectionLeaf(t, snap.Config, "log", "level", "info")
	assertConfigSectionLeaf(t, snap.Config, "storage", "history_max_items", float64(100))
	if slices.Contains(snap.RuntimeOverrides, "log.level") || slices.Contains(snap.DBOverrides, "storage.history_max_items") {
		t.Fatalf("overrides not cleared after reset: runtime=%v db=%v", snap.RuntimeOverrides, snap.DBOverrides)
	}

	writeCLI23E2EYAML(t, cfgPath, 75)
	reloadOut := mustExecE2ECLI(t, binPath, cliEnv, "config", "reload", "--json")
	var reloadRes cli.ReloadResultDTO
	if err := jsonv2.Unmarshal([]byte(reloadOut), &reloadRes); err != nil {
		t.Fatalf("unmarshal config reload --json: %v (out=%s)", err, reloadOut)
	}
	if !reloadRes.Reloaded || reloadRes.Unchanged || !slices.Contains(reloadRes.Applied, "storage.history_max_items") {
		t.Fatalf("unexpected config reload result: %+v", reloadRes)
	}
	snap = mustGetE2EConfigSnapshot(t, binPath, cliEnv)
	assertConfigSectionLeaf(t, snap.Config, "storage", "history_max_items", float64(75))
}

func verifyE2ECLI23ConfigOptions(t *testing.T, binPath string, cliEnv []string) {
	t.Helper()
	optsBefore := mustGetE2EGlobalOptions(t, binPath, cliEnv)
	if _, ok := optsBefore["max-overall-download-limit"]; !ok {
		t.Fatalf("config options get missing max-overall-download-limit: %+v", optsBefore)
	}

	setOut := mustExecE2ECLI(t, binPath, cliEnv, "config", "options", "set", "--color=never", "max-overall-download-limit=10M")
	if !strings.Contains(setOut, "max-overall-download-limit") {
		t.Fatalf("config options set unexpected output: %q", setOut)
	}

	optsAfter := mustGetE2EGlobalOptions(t, binPath, cliEnv)
	const wantRate = "10485760"
	if got := optsAfter["max-overall-download-limit"]; got != wantRate {
		t.Fatalf("config options get max-overall-download-limit = %v (%T), want %q", got, got, wantRate)
	}
}

func mustGetE2EConfigSnapshot(t *testing.T, binPath string, cliEnv []string) cli.RuntimeConfigSnapshotDTO {
	t.Helper()
	out := mustExecE2ECLI(t, binPath, cliEnv, "config", "get", "--json")
	var snap cli.RuntimeConfigSnapshotDTO
	if err := jsonv2.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatalf("unmarshal config get --json: %v (out=%s)", err, out)
	}
	return snap
}

func mustGetE2EGlobalOptions(t *testing.T, binPath string, cliEnv []string) map[string]any {
	t.Helper()
	out := mustExecE2ECLI(t, binPath, cliEnv, "config", "options", "get", "--json")
	var opts map[string]any
	if err := jsonv2.Unmarshal([]byte(out), &opts); err != nil {
		t.Fatalf("unmarshal config options get --json: %v (out=%s)", err, out)
	}
	return opts
}

func assertConfigSectionLeaf(t *testing.T, cfg map[string]any, section, key string, want any) {
	t.Helper()
	secMap, ok := cfg[section].(map[string]any)
	if !ok {
		t.Fatalf("config[%q] = %T (%v), want map[string]any", section, cfg[section], cfg[section])
	}
	if got := secMap[key]; got != want {
		t.Fatalf("config.%s.%s = %v (%T), want %v (%T)", section, key, got, got, want, want)
	}
}

func verifyE2ECLI23BTBans(t *testing.T, binPath string, cliEnv []string) {
	t.Helper()

	ls0 := mustGetE2EBTBans(t, binPath, cliEnv)
	if !ls0.BTEnabled || !ls0.AntiLeechEnabled || len(ls0.Bans) != 0 {
		t.Fatalf("initial bt-bans ls unexpected: %+v", ls0)
	}

	addOut := mustExecE2ECLI(t, binPath, cliEnv, "bt-bans", "add", "203.0.113.42", "--ttl", "10m", "--reason", "e2e-test", "--json")
	var entry cli.BTBanEntryDTO
	if err := jsonv2.Unmarshal([]byte(addOut), &entry); err != nil {
		t.Fatalf("unmarshal bt-bans add --json: %v (out=%s)", err, addOut)
	}
	if entry.Prefix != "203.0.113.42/32" || entry.Source != "manual" || entry.Rule != "e2e-test" {
		t.Fatalf("unexpected bt-bans add entry: %+v", entry)
	}

	ls1 := mustGetE2EBTBans(t, binPath, cliEnv)
	if len(ls1.Bans) != 1 || ls1.Bans[0].Prefix != "203.0.113.42/32" {
		t.Fatalf("bt-bans ls --json after add unexpected: %+v", ls1.Bans)
	}
	lsText := mustExecE2ECLI(t, binPath, cliEnv, "bt-bans", "ls", "--color=never")
	if !strings.Contains(lsText, "203.0.113.42/32") || !strings.Contains(lsText, "e2e-test") {
		t.Fatalf("bt-bans ls text missing added ban: %q", lsText)
	}

	rmOut := mustExecE2ECLI(t, binPath, cliEnv, "bt-bans", "rm", "203.0.113.42", "--json")
	var rmResp cli.UnbanBTResponse
	if err := jsonv2.Unmarshal([]byte(rmOut), &rmResp); err != nil || !rmResp.Removed {
		t.Fatalf("bt-bans rm --json = (%+v, %v), want removed=true (out=%s)", rmResp, err, rmOut)
	}

	mustExecE2ECLI(t, binPath, cliEnv, "bt-bans", "add", "203.0.113.99", "--ttl", "10m", "--reason", "e2e-clear", "--json")
	clearOut := mustExecE2ECLI(t, binPath, cliEnv, "bt-bans", "clear", "--json")
	var clearResp cli.ClearBTBansResponse
	if err := jsonv2.Unmarshal([]byte(clearOut), &clearResp); err != nil || clearResp.Cleared != 1 {
		t.Fatalf("bt-bans clear --json = (%+v, %v), want cleared=1 (out=%s)", clearResp, err, clearOut)
	}

	ls2 := mustGetE2EBTBans(t, binPath, cliEnv)
	if len(ls2.Bans) != 0 {
		t.Fatalf("bt-bans ls after clear still has bans: %+v", ls2.Bans)
	}
}

func mustGetE2EBTBans(t *testing.T, binPath string, cliEnv []string) cli.BTAntiLeechBansDTO {
	t.Helper()
	out := mustExecE2ECLI(t, binPath, cliEnv, "bt-bans", "ls", "--json")
	var resp cli.BTAntiLeechBansDTO
	if err := jsonv2.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("unmarshal bt-bans ls --json: %v (out=%s)", err, out)
	}
	return resp
}

func verifyE2ECLI23AddTorrentAndRM(
	t *testing.T,
	binPath string,
	cliEnv []string,
	client *http.Client,
	addr, apiSecret, root string,
) {
	t.Helper()

	const minimalTorrent = "d4:infod6:lengthi4e4:name5:a.txt12:piece lengthi16384e6:pieces20:01234567890123456789ee"
	torrentPath := filepath.Join(root, "e2e-sample.torrent")
	if err := os.WriteFile(torrentPath, []byte(minimalTorrent), 0o600); err != nil {
		t.Fatalf("write %s: %v", torrentPath, err)
	}

	addOut := mustExecE2ECLI(t, binPath, cliEnv, "add-torrent", "--json", torrentPath)
	var added cli.TaskDTO
	if err := jsonv2.Unmarshal([]byte(addOut), &added); err != nil {
		t.Fatalf("unmarshal add-torrent --json: %v (out=%s)", err, addOut)
	}
	if added.Protocol != "bt" || len(added.GID) != 16 {
		t.Fatalf("add-torrent unexpected TaskDTO: protocol=%q gid=%q", added.Protocol, added.GID)
	}
	if _, err := task.ParseGID(added.GID); err != nil {
		t.Fatalf("add-torrent returned invalid GID %q: %v", added.GID, err)
	}

	rmOut := mustExecE2ECLI(t, binPath, cliEnv, "rm", "--force", "--purge", "--delete-files", "--json", added.GID)
	var rmResp cli.DeleteTaskResponse
	if err := jsonv2.Unmarshal([]byte(rmOut), &rmResp); err != nil || rmResp.Status != "ok" {
		t.Fatalf("rm --force --purge --delete-files --json = (%+v, %v), want status=ok (out=%s)", rmResp, err, rmOut)
	}

	if st, body := doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/api/v2/tasks/"+added.GID, apiSecret, ""); st != http.StatusNotFound {
		t.Fatalf("GET purged torrent task %s = %d %s, want 404", added.GID, st, body)
	}
}

func verifyE2ECLI23Retry(
	t *testing.T,
	binPath string,
	cliEnv []string,
	client *http.Client,
	addr, apiSecret, dlDir, srvURL string,
	retrySpec e2eFileSpec,
	retry1OK, retryAllOK *atomic.Bool,
) {
	t.Helper()
	wantRetryHash := retrySpec.sha256Hex()

	pausedTask := mustAddE2ETaskJSON(t, binPath, cliEnv, "--out", "pause-check.bin", "--split", "1", srvURL+"/slow-pause.bin")
	mustExecE2ECLI(t, binPath, cliEnv, "pause", "--color=never", pausedTask.GID)
	waitV2TaskState(t, client, addr, apiSecret, pausedTask.GID, "paused")

	_, pausedErr := mustFailE2ECLI(t, binPath, cliEnv, "retry", "--color=never", pausedTask.GID)
	if !strings.Contains(pausedErr, "kakera resume") {
		t.Fatalf("retry on paused task stderr = %q, want mention of \"kakera resume\"", pausedErr)
	}
	assertV2TaskStateNow(t, client, addr, apiSecret, pausedTask.GID, "paused")

	err1 := mustAddE2ETaskJSON(t, binPath, cliEnv, "--out", "retry-one.bin", srvURL+"/retry-one.bin")
	waitV2TaskState(t, client, addr, apiSecret, err1.GID, "error")
	retry1OK.Store(true)

	retryOut := mustExecE2ECLI(t, binPath, cliEnv, "retry", "--color=never", err1.GID)
	if !strings.Contains(retryOut, err1.GID) {
		t.Fatalf("retry <errored-gid> output unexpected: %q", retryOut)
	}
	waitV2TaskState(t, client, addr, apiSecret, err1.GID, "completed")
	assertE2EFileHash(t, filepath.Join(dlDir, "retry-one.bin"), retrySpec.size, wantRetryHash)

	err2 := mustAddE2ETaskJSON(t, binPath, cliEnv, "--out", "retry-all.bin", srvURL+"/retry-all.bin")
	waitV2TaskState(t, client, addr, apiSecret, err2.GID, "error")
	retryAllOK.Store(true)

	allOut := mustExecE2ECLI(t, binPath, cliEnv, "retry", "--all", "--json")
	var allRes cli.RetryAllResultDTO
	if err := jsonv2.Unmarshal([]byte(allOut), &allRes); err != nil {
		t.Fatalf("unmarshal retry --all --json: %v (out=%s)", err, allOut)
	}
	if !slices.Contains(allRes.Retried, err2.GID) || slices.Contains(allRes.Retried, pausedTask.GID) || len(allRes.Failed) != 0 {
		t.Fatalf("unexpected retry --all result: %+v (want retried=[%s], not paused=%s)", allRes, err2.GID, pausedTask.GID)
	}
	waitV2TaskState(t, client, addr, apiSecret, err2.GID, "completed")
	assertE2EFileHash(t, filepath.Join(dlDir, "retry-all.bin"), retrySpec.size, wantRetryHash)

	assertV2TaskStateNow(t, client, addr, apiSecret, pausedTask.GID, "paused")
	mustExecE2ECLI(t, binPath, cliEnv, "rm", "--force", "--purge", "--delete-files", pausedTask.GID)
}

func mustAddE2ETaskJSON(t *testing.T, binPath string, cliEnv []string, extraArgs ...string) cli.TaskDTO {
	t.Helper()
	args := append([]string{"add", "--json"}, extraArgs...)
	out := mustExecE2ECLI(t, binPath, cliEnv, args...)
	var dto cli.TaskDTO
	if err := jsonv2.Unmarshal([]byte(out), &dto); err != nil || len(dto.GID) != 16 {
		t.Fatalf("compiled kakera %v failed: err=%v out=%s", args, err, out)
	}
	return dto
}

func assertV2TaskStateNow(t *testing.T, client *http.Client, addr, token, gid, wantState string) {
	t.Helper()
	st, body := doV2HTTP(t, client, http.MethodGet, "http://"+addr+"/api/v2/tasks/"+gid, token, "")
	if st != http.StatusOK {
		t.Fatalf("GET task %s = %d %s, want 200", gid, st, body)
	}
	var dto api.TaskDTO
	if err := jsonv2.Unmarshal([]byte(body), &dto); err != nil {
		t.Fatalf("unmarshal task %s: %v (%s)", gid, err, body)
	}
	if dto.State != wantState {
		t.Fatalf("task %s state = %q, want %q", gid, dto.State, wantState)
	}
}

func assertE2EFileHash(t *testing.T, path string, wantSize int64, wantHash string) {
	t.Helper()
	gotHash, gotLen := sha256FileHex(t, path)
	if gotLen != wantSize || gotHash != wantHash {
		t.Fatalf("%s mismatch: len=%d (want %d) sha256=%s (want %s)", path, gotLen, wantSize, gotHash, wantHash)
	}
}

func verifyE2ECLI23DirectDownload(t *testing.T, binPath, root, downloadURL string, spec e2eFileSpec) {
	t.Helper()
	wantHash := spec.sha256Hex()

	isolatedTmp := filepath.Join(root, "direct-tmp")
	directDir := filepath.Join(root, "direct-downloads")
	if err := os.MkdirAll(isolatedTmp, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", isolatedTmp, err)
	}
	if err := os.MkdirAll(directDir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", directDir, err)
	}

	directEnv := buildCLI23E2EEnv(true, "KAKERA_API_URL=", "TMPDIR="+isolatedTmp)

	stdout, stderr := mustExecE2ECLIWithStderr(t, binPath, directEnv, downloadURL, "-d", directDir, "-o", "direct.bin")
	if stderr == "" {
		t.Fatal("standalone direct mode emitted empty stderr; expected progress output")
	}
	if strings.Contains(stderr, "\r") || strings.Contains(stderr, "\x1b[") {
		t.Fatalf("non-TTY direct stderr must not contain CR or ANSI escapes: %q", stderr)
	}
	if !strings.Contains(stdout, "Completed") || !strings.Contains(stdout, "direct.bin") {
		t.Fatalf("standalone direct stdout missing Completed summary: %q", stdout)
	}
	assertE2EFileHash(t, filepath.Join(directDir, "direct.bin"), spec.size, wantHash)

	jsonOut, jsonErr := mustExecE2ECLIWithStderr(t, binPath, directEnv, "get", "--json", "-d", directDir, "-o", "direct-json.bin", downloadURL)
	if jsonErr != "" {
		t.Fatalf("kakera get --json must suppress stderr progress, got: %q", jsonErr)
	}
	var dto cli.TaskDTO
	if err := jsonv2.Unmarshal([]byte(jsonOut), &dto); err != nil {
		t.Fatalf("kakera get --json stdout is not valid cli.TaskDTO: %v\nraw:\n%s", err, jsonOut)
	}
	if dto.State != "completed" || dto.TotalLength != spec.size || dto.CompletedLength != spec.size {
		t.Fatalf("unexpected direct get --json TaskDTO: %+v", dto)
	}
	assertE2EFileHash(t, filepath.Join(directDir, "direct-json.bin"), spec.size, wantHash)

	assertNoDirectTempDirsRemain(t, isolatedTmp)
}

func TestE2E_V2_TaxonomyCLI(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const apiSecret = "e2e-taxonomy-secret-91"
	binPath, _ := e2eBinaryPath(t)
	movieSpec := newE2EFileSpec(901, 64<<10, `"e2e-tax-movie"`, "")
	plainSpec := newE2EFileSpec(902, 16<<10, `"e2e-tax-plain"`, "")

	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/movie.bin":
			serveE2EFile(w, r, movieSpec)
		case "/plain.bin":
			serveE2EFile(w, r, plainSpec)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(httpSrv.Close)

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	daemon := startE2EDaemon(t, dlDir, stateDir, apiSecret)

	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}
	cliEnv := append(os.Environ(), "KAKERA_API_URL=http://"+daemon.addr, "KAKERA_RPC_SECRET="+apiSecret)

	catOut := mustExecE2ECLI(t, binPath, cliEnv,
		"category", "add", "movies/4k", "--dir", "movies/4k",
		"--max-download-limit", "5M", "--seed-ratio", "0", "--bt-sequential=false", "--json")
	var catDTO cli.CategoryDTO
	if err := jsonv2.Unmarshal([]byte(catOut), &catDTO); err != nil || catDTO.Name != "movies/4k" {
		t.Fatalf("category add --json = (%+v, %v)\n%s", catDTO, err, catOut)
	}
	if lsCatOut := mustExecE2ECLI(t, binPath, cliEnv, "category", "ls", "--color", "never"); !strings.Contains(lsCatOut, "movies/4k") {
		t.Fatalf("category ls missing movies/4k:\n%s", lsCatOut)
	}
	if tagOut := mustExecE2ECLI(t, binPath, cliEnv, "tag", "create", "4k", "hdr", "--color", "never"); !strings.Contains(tagOut, "hdr") {
		t.Fatalf("tag create missing hdr:\n%s", tagOut)
	}

	movieTask := mustAddE2ETaskJSON(t, binPath, cliEnv, "--category", "movies/4k", "--tag", "pt,4k", "-o", "e2e-movie.bin", httpSrv.URL+"/movie.bin")
	plainTask := mustAddE2ETaskJSON(t, binPath, cliEnv, "-o", "e2e-plain.bin", httpSrv.URL+"/plain.bin")
	waitV2TaskState(t, client, daemon.addr, apiSecret, movieTask.GID, "completed")
	waitV2TaskState(t, client, daemon.addr, apiSecret, plainTask.GID, "completed")
	assertE2EFileHash(t, filepath.Join(dlDir, "movies", "4k", "e2e-movie.bin"), movieSpec.size, movieSpec.sha256Hex())
	assertE2EFileHash(t, filepath.Join(dlDir, "e2e-plain.bin"), plainSpec.size, plainSpec.sha256Hex())

	verifyE2ETaxonomyCLIMutationsAndFilters(t, binPath, cliEnv, movieTask.GID, plainTask.GID)
}

func verifyE2ETaxonomyCLIMutationsAndFilters(t *testing.T, binPath string, cliEnv []string, movieGID, plainGID string) {
	t.Helper()
	mustExecE2ECLI(t, binPath, cliEnv, "tag", "add", movieGID, "hdr")
	mustExecE2ECLI(t, binPath, cliEnv, "tag", "del", movieGID, "pt")

	statusOut := mustExecE2ECLI(t, binPath, cliEnv, "status", "--color", "never", movieGID)
	if !strings.Contains(statusOut, "Category:") || !strings.Contains(statusOut, "movies/4k") ||
		!strings.Contains(statusOut, "Tags:") || !strings.Contains(statusOut, "4k, hdr") {
		t.Fatalf("status missing category/tags:\n%s", statusOut)
	}

	lsMovieOut := mustExecE2ECLI(t, binPath, cliEnv, "ls", "--category", "movies/4k", "--tag", "4k,hdr", "--json")
	var lsMovie cli.TaskListDTO
	if err := jsonv2.Unmarshal([]byte(lsMovieOut), &lsMovie); err != nil || lsMovie.Total != 1 || lsMovie.Items[0].GID != movieGID {
		t.Fatalf("ls filtered movies/4k+4k,hdr = (%+v, %v)", lsMovie, err)
	}
	lsPlainOut := mustExecE2ECLI(t, binPath, cliEnv, "ls", "--uncategorized", "--untagged", "--json")
	var lsPlain cli.TaskListDTO
	if err := jsonv2.Unmarshal([]byte(lsPlainOut), &lsPlain); err != nil || lsPlain.Total != 1 || lsPlain.Items[0].GID != plainGID {
		t.Fatalf("ls filtered uncategorized+untagged = (%+v, %v)", lsPlain, err)
	}

	patchOut := mustExecE2ECLI(t, binPath, cliEnv, "category", "set", "movies/4k", "--max-download-limit", "0", "--clear", "seed-ratio", "--json")
	var patched cli.CategoryDTO
	if err := jsonv2.Unmarshal([]byte(patchOut), &patched); err != nil || patched.MaxDownloadLimit == nil || *patched.MaxDownloadLimit != "0" || patched.SeedRatio != nil {
		t.Fatalf("category set --json = (%+v, %v)\n%s", patched, err, patchOut)
	}
	rmTagOut := mustExecE2ECLI(t, binPath, cliEnv, "tag", "rm", "hdr", "--json")
	var rmTag cli.DeleteTaxonomyResponse
	if err := jsonv2.Unmarshal([]byte(rmTagOut), &rmTag); err != nil || rmTag.AffectedTasks != 1 {
		t.Fatalf("tag rm hdr = (%+v, %v)\n%s", rmTag, err, rmTagOut)
	}
	rmCatOut := mustExecE2ECLI(t, binPath, cliEnv, "category", "rm", "movies/4k", "--json")
	var rmCat cli.DeleteTaxonomyResponse
	if err := jsonv2.Unmarshal([]byte(rmCatOut), &rmCat); err != nil || rmCat.AffectedTasks != 1 {
		t.Fatalf("category rm movies/4k = (%+v, %v)\n%s", rmCat, err, rmCatOut)
	}

	clrOut := mustExecE2ECLI(t, binPath, cliEnv, "tag", "set", movieGID, "--clear", "--json")
	var cleared cli.TaskDTO
	if err := jsonv2.Unmarshal([]byte(clrOut), &cleared); err != nil || cleared.Category != "" || len(cleared.Tags) != 0 {
		t.Fatalf("tag set --clear = (%+v, %v)\n%s", cleared, err, clrOut)
	}
}
