package main

import (
	"bufio"
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
)

func reserveFreeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(127.0.0.1:0): %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestPhase5_NonLoopbackUnauthedCompatFailsClosedAtStartupAndReload(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	// 1. Startup fail-closed for each of the 3 compat plugins without credentials on 0.0.0.0,
	// even when server.secret IS set.
	for _, tc := range []struct {
		name string
		yaml string
	}{
		{
			name: "startup_aria2_unauthed",
			yaml: "server:\n  listen_addr: 0.0.0.0\n  listen_port: 0\n  secret: srv-sec\nbt:\n  enabled: false\ncompat:\n  aria2:\n    enabled: true\n",
		},
		{
			name: "startup_qb_unauthed",
			yaml: "server:\n  listen_addr: 0.0.0.0\n  listen_port: 0\n  secret: srv-sec\nbt:\n  enabled: false\ncompat:\n  qbittorrent:\n    enabled: true\n",
		},
		{
			name: "startup_tr_unauthed",
			yaml: "server:\n  listen_addr: 0.0.0.0\n  listen_port: 0\n  secret: srv-sec\nbt:\n  enabled: false\ncompat:\n  transmission:\n    enabled: true\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cfgPath := filepath.Join(root, "kakera.yaml")
			if err := os.WriteFile(cfgPath, []byte(tc.yaml), 0o600); err != nil {
				t.Fatalf("write yaml: %v", err)
			}
			stateDir := filepath.Join(root, "state")
			var stdout, stderr bytes.Buffer
			code := runProcessWithContext(context.Background(), []string{
				"serve",
				"--config", cfgPath,
				"--dir", filepath.Join(root, "dl"),
				"--state-dir", stateDir,
			}, nil, &stdout, &stderr, staticEnv{}, nil)
			if code == exitCodeOK {
				t.Fatalf("%s unexpectedly succeeded", tc.name)
			}
			if _, statErr := os.Stat(filepath.Join(stateDir, config.DefaultDBName)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("%s created sqlite DB despite fail-closed validation: statErr=%v", tc.name, statErr)
			}
		})
	}

	// 2. Hot reload fail-closed with DB verification (zero DB & live mutation).
	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: srv-sec
api:
  enabled: true
bt:
  enabled: false
`, nil, true)
	r := f.daemon.reloader
	applyCompatPatch(t, r, map[string]any{"download.split": 10})
	dbBefore, err := r.store.GetRuntimeConfig(context.Background())
	if err != nil {
		t.Fatalf("GetRuntimeConfig before: %v", err)
	}

	for _, patch := range []map[string]any{
		{"server.listen_addr": "0.0.0.0", "compat.aria2.enabled": true},
		{"server.listen_addr": "0.0.0.0", "compat.qbittorrent.enabled": true},
		{"server.listen_addr": "0.0.0.0", "compat.transmission.enabled": true},
	} {
		if _, err := r.ApplyPatch(context.Background(), makeSparse(t, patch), false, true); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("hot reload patch %v err = %v, want ErrInvalidConfig", patch, err)
		}
	}
	dbAfter, err := r.store.GetRuntimeConfig(context.Background())
	if err != nil {
		t.Fatalf("GetRuntimeConfig after: %v", err)
	}
	if len(dbAfter) != len(dbBefore) || dbAfter["download.split"] != dbBefore["download.split"] {
		t.Fatalf("DB runtime_config mutated on failed hot reload: before=%v after=%v", dbBefore, dbAfter)
	}
	if r.Snapshot().Config.Server.ListenAddr != "127.0.0.1" {
		t.Fatalf("live ListenAddr mutated: %q", r.Snapshot().Config.Server.ListenAddr)
	}
}

func TestPhase5_CompatPrefixCollisionsAndReservedPrefixesRejected(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
api:
  enabled: true
bt:
  enabled: false
compat:
  aria2:
    enabled: true
    path_prefix: /compat/aria2
  qbittorrent:
    enabled: true
    path_prefix: /compat/qbittorrent
`, nil, true)
	r := f.daemon.reloader
	dbBefore, err := r.store.GetRuntimeConfig(context.Background())
	if err != nil {
		t.Fatalf("GetRuntimeConfig before: %v", err)
	}

	invalidPatches := []struct {
		name  string
		patch map[string]any
	}{
		{"identical_prefix", map[string]any{"compat.qbittorrent.path_prefix": "/compat/aria2"}},
		{"nested_prefix", map[string]any{"compat.transmission.enabled": true, "compat.transmission.path_prefix": "/compat/aria2/sub"}},
		{"parent_prefix", map[string]any{"compat.transmission.enabled": true, "compat.transmission.path_prefix": "/compat"}},
		{"collide_unprefixed_transmission", map[string]any{"compat.aria2.path_prefix": "/transmission"}},
		{"collide_unprefixed_aria2", map[string]any{"compat.aria2.path_prefix": "", "compat.qbittorrent.path_prefix": "/jsonrpc"}},
		{"collide_unprefixed_qb", map[string]any{"compat.qbittorrent.path_prefix": "", "compat.aria2.path_prefix": "/api"}},
		{"reserved_kakera", map[string]any{"compat.aria2.path_prefix": "/kakera"}},
		{"reserved_kakera_api_v1", map[string]any{"compat.aria2.path_prefix": "/kakera/api/v1"}},
		{"reserved_metrics", map[string]any{"compat.aria2.path_prefix": "/metrics"}},
		{"reserved_debug", map[string]any{"compat.aria2.path_prefix": "/debug"}},
		{"reserved_root", map[string]any{"compat.aria2.path_prefix": "/"}},
	}
	for _, tc := range invalidPatches {
		if _, err := r.ApplyPatch(context.Background(), makeSparse(t, tc.patch), false, true); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("%s: ApplyPatch err = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	dbAfter, err := r.store.GetRuntimeConfig(context.Background())
	if err != nil {
		t.Fatalf("GetRuntimeConfig after: %v", err)
	}
	if len(dbAfter) != len(dbBefore) {
		t.Fatalf("DB runtime_config mutated on invalid prefix patches: before=%v after=%v", dbBefore, dbAfter)
	}
	snap := r.Snapshot().Config
	if snap.Compat.Aria2.PathPrefix != "/compat/aria2" || snap.Compat.QBittorrent.PathPrefix != "/compat/qbittorrent" {
		t.Fatalf("live prefixes mutated: aria2=%q qb=%q", snap.Compat.Aria2.PathPrefix, snap.Compat.QBittorrent.PathPrefix)
	}
}

func TestPhase5_ClearingAuthRebindOrderingAndPartialCompatRollback(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: srv-old
api:
  enabled: true
bt:
  enabled: false
compat:
  aria2:
    enabled: true
    path_prefix: /compat/aria2
    secret: aria2-old
  qbittorrent:
    enabled: true
    path_prefix: /compat/qbittorrent
    username: admin
    password: qb-old-password
  transmission:
    enabled: true
    path_prefix: /compat/transmission
    username: admin
    password: tr-old-password
`, nil, true)
	r := f.daemon.reloader

	// 1. Failed rebind (occupied port) while clearing independent compat/server auth MUST NOT weaken auth.
	occupiedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy port: %v", err)
	}
	t.Cleanup(func() { _ = occupiedLn.Close() })
	occupiedPort := occupiedLn.Addr().(*net.TCPAddr).Port

	for _, key := range []string{
		"server.secret",
		"compat.aria2.secret",
		"compat.qbittorrent.password",
		"compat.transmission.password",
	} {
		_, patchErr := r.ApplyPatch(context.Background(), makeSparse(t, map[string]any{
			"server.listen_port": occupiedPort,
			key:                  "",
		}), false, true)
		if patchErr == nil {
			t.Fatalf("rebind to occupied port while clearing %s succeeded unexpectedly", key)
		}
	}

	// Verify all auth credentials are still enforced after failed rebinds.
	base := "http://" + r.httpServer.Addr()
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/kakera/api/v1/stats", nil, ""); st != http.StatusUnauthorized {
		t.Fatalf("unauthed /kakera/api/v1/stats after failed rebind = %d, want 401", st)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodPost, base+"/compat/aria2/jsonrpc",
		map[string]string{"Content-Type": "application/json"}, `{"jsonrpc":"2.0","id":"1","method":"aria2.getVersion"}`); st != http.StatusBadRequest {
		t.Fatalf("unauthed aria2 after failed rebind = %d, want 400", st)
	}

	// 2. Successful rebind while clearing an independent compat secret executes clearingAuth rebind-first path.
	freePort := reserveFreeLoopbackPort(t)
	applyCompatPatch(t, r, map[string]any{
		"server.listen_port":  freePort,
		"compat.aria2.secret": "",
	})
	newBase := "http://" + r.httpServer.Addr()
	if st, _, body := doEntryHTTP(t, f.client, http.MethodPost, newBase+"/compat/aria2/jsonrpc",
		map[string]string{"Content-Type": "application/json"}, `{"jsonrpc":"2.0","id":"2","method":"aria2.getVersion"}`); st != http.StatusOK || !strings.Contains(body, `"result"`) {
		t.Fatalf("aria2 after clearing secret + rebind = (%d, %s), want 200 OK", st, body)
	}
	// Restore aria2 secret before testing partial compat UpdateRuntime rollback.
	applyCompatPatch(t, r, map[string]any{"compat.aria2.secret": "aria2-old"})

	// 3. Partial compat UpdateRuntime failure (trHandler closed) rolls back aria2 and qB handlers to prior credentials.
	if err := r.compat.deps.trHandler.Shutdown(context.Background()); err != nil {
		t.Fatalf("trHandler.Shutdown: %v", err)
	}
	_, partialErr := r.ApplyPatch(context.Background(), makeSparse(t, map[string]any{
		"compat.aria2.secret":          "aria2-new",
		"compat.qbittorrent.password":  "qb-new-password",
		"compat.transmission.password": "tr-new-password",
	}), false, true)
	if partialErr == nil {
		t.Fatal("expected partial compat UpdateRuntime error when trHandler is closed")
	}

	// Verify aria2 still accepts aria2-old and rejects aria2-new.
	if st, _, body := doEntryHTTP(t, f.client, http.MethodPost, newBase+"/compat/aria2/jsonrpc",
		map[string]string{"Content-Type": "application/json"},
		`{"jsonrpc":"2.0","id":"old","method":"aria2.getVersion","params":["token:aria2-old"]}`); st != http.StatusOK || !strings.Contains(body, `"result"`) {
		t.Fatalf("aria2 old secret after rollback = (%d, %s), want 200 OK", st, body)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodPost, newBase+"/compat/aria2/jsonrpc",
		map[string]string{"Content-Type": "application/json"},
		`{"jsonrpc":"2.0","id":"new","method":"aria2.getVersion","params":["token:aria2-new"]}`); st != http.StatusBadRequest {
		t.Fatalf("aria2 new secret unexpectedly accepted after rollback: status=%d", st)
	}

	// Verify qB still accepts qb-old-password and rejects qb-new-password.
	if st, _, body := qbLogin(t, f.client, newBase+"/compat/qbittorrent", "admin", "qb-old-password"); st != http.StatusOK || body != "Ok." {
		t.Fatalf("qB old password after rollback = (%d, %q), want (200, Ok.)", st, body)
	}
	if st, _, body := qbLogin(t, f.client, newBase+"/compat/qbittorrent", "admin", "qb-new-password"); st != http.StatusOK || body != "Fails." {
		t.Fatalf("qB new password after rollback = (%d, %q), want (200, Fails.)", st, body)
	}
}

func TestPhase5_ForceReloadAPIPrivilegeGuardVsSIGHUP(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
api:
  enabled: true
  enable_pprof: false
bt:
  enabled: false
`, nil, true)
	r := f.daemon.reloader

	// Stage a temporary runtime override on a privileged key (api.enable_pprof).
	if _, err := r.ApplyPatch(context.Background(), makeSparse(t, map[string]any{
		"api.enable_pprof": true,
	}), true, true); err != nil {
		t.Fatalf("stage temporary privileged override: %v", err)
	}
	if !r.Snapshot().Config.API.EnablePprof {
		t.Fatal("expected EnablePprof=true in temporary runtime layer")
	}

	// Unauthenticated POST /kakera/api/v1/config/reload {"force": true} must return 403 Forbidden
	// and preserve the runtime override.
	base := "http://" + r.httpServer.Addr()
	status, _, body := doEntryHTTP(t, f.client, http.MethodPost, base+"/kakera/api/v1/config/reload",
		map[string]string{"Content-Type": "application/json"}, `{"force":true}`)
	if status != http.StatusForbidden {
		t.Fatalf("unauthed force reload = (%d, %s), want 403", status, body)
	}
	if !r.Snapshot().Config.API.EnablePprof {
		t.Fatal("temporary privileged override cleared despite 403 rejection")
	}

	// SIGHUP reloader path passes callerAuthenticated=true and clears the runtime override.
	rep, err := r.ReloadFromYAML(context.Background(), false, true, true)
	if err != nil {
		t.Fatalf("SIGHUP ReloadFromYAML(forceClearRuntime=true): %v", err)
	}
	if rep.AfterResponseFlush != nil {
		rep.AfterResponseFlush()
	}
	if r.Snapshot().Config.API.EnablePprof {
		t.Fatal("SIGHUP force-clear did not revert api.enable_pprof to false")
	}
}

func TestPhase5_ScheduleHolderAndApplyGlobalOptionsInteraction(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	// Start real daemon with base download.max_overall_download_limit = 500K and active schedule = 100K.
	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
api:
  enabled: true
bt:
  enabled: false
download:
  max_overall_download_limit: "500K"
schedule:
  enabled: true
  default_limit: "100K"
  windows:
    - start: "00:00"
      end: "24:00"
      limit: "100K"
`, nil, true)
	r := f.daemon.reloader
	base := "http://" + r.httpServer.Addr()

	getEffectiveDownloadLimit := func() int64 {
		t.Helper()
		status, body := doV1HTTP(t, f.client, http.MethodGet, base+"/kakera/api/v1/stats", "", "")
		if status != http.StatusOK {
			t.Fatalf("GET /kakera/api/v1/stats = (%d, %s)", status, body)
		}
		var stats api.StatsResponse
		if err := jsonv2.Unmarshal([]byte(body), &stats); err != nil {
			t.Fatalf("unmarshal stats %q: %v", body, err)
		}
		return stats.EffectiveDownloadLimit
	}

	wantDyn := mustByteRate(t, "100K").BytesPerSec()
	wantNewBase := mustByteRate(t, "2M").BytesPerSec()

	// 1. Active schedule applies dynamic limit (100K) over base (500K).
	if got := getEffectiveDownloadLimit(); got != wantDyn {
		t.Fatalf("initial EffectiveDownloadLimit = %d, want %d", got, wantDyn)
	}

	// 2. Hot-reloading base download.max_overall_download_limit -> 2M (ApplyGlobalOptions)
	// MUST preserve active dynamic limit (100K).
	applyCompatPatch(t, r, map[string]any{"download.max_overall_download_limit": "2M"})
	if got := getEffectiveDownloadLimit(); got != wantDyn {
		t.Fatalf("EffectiveDownloadLimit after ApplyGlobalOptions while schedule active = %d, want preserved %d",
			got, wantDyn)
	}

	// 3. Disabling rate schedule emits SetDynamicDownloadLimit(None) and reverts to NEW base limit (2M).
	applyCompatPatch(t, r, map[string]any{"schedule.enabled": false})
	if got := getEffectiveDownloadLimit(); got != wantNewBase {
		t.Fatalf("EffectiveDownloadLimit after disabling schedule = %d, want new base %d", got, wantNewBase)
	}

	// 4. Verify direct scheduleHolder transitions between SourceEnv <-> SourceRuntime toggle schedule cleanly.
	clk := newFakeScheduleClock(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC))
	logger, logBuf := newTestLoggerBuf()
	var events []algebraic.Option[option.ByteRate]
	h, err := newScheduleHolder(context.Background(), clk, func(_ context.Context, lim algebraic.Option[option.ByteRate]) error {
		events = append(events, lim)
		return nil
	}, logger)
	if err != nil {
		t.Fatalf("newScheduleHolder: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	schedCfg := scheduleCfg(true, "500K", config.RateWindowConfig{
		StartMinute: 0, EndMinute: 24 * 60, Limit: mustByteRate(t, "128K"),
	})
	if err := h.Apply(schedCfg, config.SourceEnv); err != nil {
		t.Fatalf("SourceEnv Apply: %v", err)
	}
	if len(events) != 0 || !strings.Contains(logBuf.String(), config.EnvMaxOverallDownloadLimit) {
		t.Fatalf("SourceEnv must skip + warn: events=%v log=%q", events, logBuf.String())
	}
	if err := h.Apply(schedCfg, config.SourceRuntime); err != nil {
		t.Fatalf("SourceEnv -> SourceRuntime Apply: %v", err)
	}
	if len(events) != 1 || events[0] != algebraic.Some(mustByteRate(t, "128K")) {
		t.Fatalf("SourceRuntime transition events = %v, want [Some(128K)]", events)
	}
	if err := h.Apply(schedCfg, config.SourceEnv); err != nil {
		t.Fatalf("SourceRuntime -> SourceEnv Apply: %v", err)
	}
	if len(events) != 2 || events[1].IsSome() {
		t.Fatalf("transition back to SourceEnv must emit None: events=%v", events)
	}
}

func TestPhase5_ImportSession_Mode1DaemonAndFlagConflict(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	// Start a live daemon serving /kakera/api/v1/* with Bearer secret.
	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: import-secret
api:
  enabled: true
bt:
  enabled: false
`, nil, true)

	// Upstream file server for URI validation/storage (tasks created paused or quick download).
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hello-import-session")
	}))
	defer fileSrv.Close()

	sessionPath := filepath.Join(f.dir, "aria2.session")
	sessionContent := strings.Join([]string{
		fileSrv.URL + "/item-active.bin",
		"  out=custom-active.bin",
		"  split=4",
		"  max-connection-per-server=4",
		"  max-download-limit=512K",
		"  user-agent=ImportAgent/1.0",
		"  header=X-Test: mode1",
		"  gid=0123456789abcdef",
		"  file-allocation=none",
		"  enable-mmap=false",
		"  pause=true",
		fileSrv.URL + "/item-paused.bin",
		"  out=custom-paused.bin",
		"  pause=true",
	}, "\n") + "\n"
	if err := os.WriteFile(sessionPath, []byte(sessionContent), 0o600); err != nil {
		t.Fatalf("write session: %v", err)
	}

	apiURL := "http://" + f.daemon.reloader.httpServer.Addr()

	// 1. Combining --api-url with offline flags must fail closed with exit code 2 (usage).
	for _, offlineFlag := range [][]string{
		{"--state-dir", f.stateDir},
		{"--config", f.cfgFile},
		{"--dir", f.dir},
		{"--temp-dir", f.dir},
	} {
		args := append([]string{"import-session", "--api-url", apiURL}, offlineFlag...)
		args = append(args, sessionPath)
		var outBuf, errBuf bytes.Buffer
		code := runProcessWithContext(context.Background(), args, nil, &outBuf, &errBuf, staticEnv{}, nil)
		if code != exitCodeUsage {
			t.Fatalf("import-session %v exit = %d, want %d (stderr=%s)", offlineFlag, code, exitCodeUsage, errBuf.String())
		}
	}

	// 2. First Mode 1 run imports both entries via POST /kakera/api/v1/tasks with Bearer auth.
	var out1, err1 bytes.Buffer
	code := runProcessWithContext(context.Background(), []string{
		"import-session", "--api-url", apiURL, "--token", "import-secret", "--json", sessionPath,
	}, nil, &out1, &err1, staticEnv{}, nil)
	if code != exitCodeOK {
		t.Fatalf("Mode 1 first import exit = %d (stderr=%s)", code, err1.String())
	}
	var sum1 cli.ImportSessionSummaryDTO
	if err := jsonv2.Unmarshal(out1.Bytes(), &sum1); err != nil {
		t.Fatalf("unmarshal sum1 %q: %v", out1.String(), err)
	}
	if sum1.Mode != "daemon" || sum1.DryRun || sum1.TotalEntries != 2 || sum1.Imported != 2 || sum1.SkippedDuplicates != 0 {
		t.Fatalf("sum1 = %+v, want daemon/2 imported/0 skipped", sum1)
	}

	// Verify created tasks via GET /kakera/api/v1/tasks + GET /kakera/api/v1/tasks/{id}/options have preserved TaskOptions & paused state.
	assertMode1ImportedTasks(t, f.client, apiURL, "import-secret")

	// 3. Second Mode 1 run counts HTTP 409 duplicate_task as skipped duplicates.
	var out2, err2 bytes.Buffer
	code = runProcessWithContext(context.Background(), []string{
		"import-session", "--api-url", apiURL, "--token", "import-secret", "--json", sessionPath,
	}, nil, &out2, &err2, staticEnv{}, nil)
	if code != exitCodeOK {
		t.Fatalf("Mode 1 second import exit = %d (stderr=%s)", code, err2.String())
	}
	var sum2 cli.ImportSessionSummaryDTO
	if err := jsonv2.Unmarshal(out2.Bytes(), &sum2); err != nil {
		t.Fatalf("unmarshal sum2 %q: %v", out2.String(), err)
	}
	if sum2.Mode != "daemon" || sum2.Imported != 0 || sum2.SkippedDuplicates != 2 {
		t.Fatalf("sum2 = %+v, want 0 imported / 2 skipped duplicates", sum2)
	}
}

func assertMode1ImportedTasks(t *testing.T, client *http.Client, apiURL, token string) {
	t.Helper()
	st, listBody := doV1HTTP(t, client, http.MethodGet, apiURL+"/kakera/api/v1/tasks", token, "")
	if st != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/tasks = (%d, %s)", st, listBody)
	}
	var listResp api.TaskListResponse
	if err := jsonv2.Unmarshal([]byte(listBody), &listResp); err != nil {
		t.Fatalf("unmarshal task list: %v", err)
	}
	if len(listResp.Items) != 2 {
		t.Fatalf("imported task count = %d, want 2", len(listResp.Items))
	}
	foundCustom := false
	for _, tk := range listResp.Items {
		if tk.State != "paused" {
			t.Errorf("task %s state = %q, want paused", tk.ID, tk.State)
		}
		if strings.HasSuffix(tk.Name, "custom-active.bin") {
			foundCustom = true
			assertMode1CustomTaskOptions(t, client, apiURL, token, tk.ID)
		}
	}
	if !foundCustom {
		t.Fatalf("custom-active.bin task not found in %+v", listResp.Items)
	}
}

func assertMode1CustomTaskOptions(t *testing.T, client *http.Client, apiURL, token, taskID string) {
	t.Helper()
	optSt, optBody := doV1HTTP(t, client, http.MethodGet, apiURL+"/kakera/api/v1/tasks/"+taskID+"/options", token, "")
	if optSt != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/tasks/%s/options = (%d, %s)", taskID, optSt, optBody)
	}
	var optsResp api.TaskOptionsResponse
	if err := jsonv2.Unmarshal([]byte(optBody), &optsResp); err != nil {
		t.Fatalf("unmarshal task options: %v", err)
	}
	split, okSplit := optsResp.Overrides.Split.Get()
	mcps, okMCPS := optsResp.Overrides.MaxConnectionPerServer.Get()
	ua, okUA := optsResp.Overrides.UserAgent.Get()
	if !okSplit || split != 4 || !okMCPS || mcps != 4 || !okUA || ua != "ImportAgent/1.0" {
		t.Errorf("task option overrides not preserved: %+v", optsResp.Overrides)
	}
}

func TestPhase5_ImportSession_Mode2OfflineExclusiveLockRejectsLiveStore(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	root := t.TempDir()
	dlDir := filepath.Join(root, "dl")
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatalf("mkdir dl: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	sessionPath := filepath.Join(root, "offline.session")
	if err := os.WriteFile(sessionPath, []byte("https://example.com/locked-test.bin\n  pause=true\n"), 0o600); err != nil {
		t.Fatalf("write session: %v", err)
	}

	// Open a live sqlite.Store (even completely idle) to simulate a running daemon.
	sfs := osfs.NewScopedFS()
	sd, err := osfs.ResolveLocalDir(stateDir)
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	dbDest, err := pathalg.ParseLocalRootedDestFor(config.DefaultDBName, sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	liveStore, err := sqlite.Open(context.Background(), sqlite.Config{FS: sfs, Dir: sd, DBName: dbDest})
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = liveStore.Close()
		}
	})

	// Offline Mode 2 import-session MUST fail closed while liveStore is open.
	var outLocked, errLocked bytes.Buffer
	code := runProcessWithContext(context.Background(), []string{
		"import-session", "--dir", dlDir, "--state-dir", stateDir, sessionPath,
	}, nil, &outLocked, &errLocked, staticEnv{}, nil)
	if code == exitCodeOK {
		t.Fatal("offline import-session succeeded while live sqlite.Store held DB")
	}
	if !strings.Contains(errLocked.String(), sqlite.ErrDatabaseLocked.Error()) {
		t.Fatalf("stderr = %q, want %q", errLocked.String(), sqlite.ErrDatabaseLocked.Error())
	}

	// Once liveStore closes cleanly, offline Mode 2 import-session succeeds.
	closed = true
	if err := liveStore.Close(); err != nil {
		t.Fatalf("liveStore.Close: %v", err)
	}
	var outOK, errOK bytes.Buffer
	code = runProcessWithContext(context.Background(), []string{
		"import-session", "--dir", dlDir, "--state-dir", stateDir, "--json", sessionPath,
	}, nil, &outOK, &errOK, staticEnv{}, nil)
	if code != exitCodeOK {
		t.Fatalf("offline import-session after store close exit = %d (stderr=%s)", code, errOK.String())
	}
	var sum cli.ImportSessionSummaryDTO
	if err := jsonv2.Unmarshal(outOK.Bytes(), &sum); err != nil {
		t.Fatalf("unmarshal offline summary %q: %v", outOK.String(), err)
	}
	if sum.Mode != "offline" || sum.Imported != 1 {
		t.Fatalf("offline summary = %+v, want offline/1 imported", sum)
	}
}

func TestPhase5_UnifiedGatewayRoutingMetricsPprofAndCompatAria2Shutdown(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	root := t.TempDir()
	cfgPath := filepath.Join(root, "kakera.yaml")
	yamlBody := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: gw-secret
api:
  enabled: true
  enable_metrics: false
  enable_pprof: false
webui:
  enabled: true
bt:
  enabled: false
compat:
  aria2:
    enabled: true
    path_prefix: /compat/aria2
    secret: a-sec
    allow_shutdown: false
  qbittorrent:
    enabled: true
    path_prefix: /compat/qbittorrent
    username: admin
    password: q-password
  transmission:
    enabled: true
    path_prefix: /compat/transmission
    username: admin
    password: t-password
`
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}

	readyCh := make(chan string, 1)
	serveCtx, cancelServe := context.WithCancel(context.Background())
	defer cancelServe()
	var stderr lockedBuffer
	doneCh := make(chan int, 1)

	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			doneCh <- runProcessWithContext(serveCtx, []string{
				"serve", "--config", cfgPath, "--dir", filepath.Join(root, "dl"), "--state-dir", filepath.Join(root, "state"),
			}, nil, nil, &stderr, staticEnv{}, &serveHooks{
				onReady: func(addr string) { readyCh <- addr },
			})
			return nil
		}); err != nil {
			return err
		}
		addr := waitServeReadyAddr(t, readyCh, doneCh, &stderr)
		tr := &http.Transport{DisableKeepAlives: true}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
		base := "http://" + addr

		assertUnifiedGatewayRoutesAndToggles(t, client, base)
		assertUnifiedGatewayCompatMountsAndShutdown(t, client, base, doneCh)
		cancelServe()
		return nil
	})
	if err != nil {
		t.Fatalf("conc.RunWait: %v", err)
	}
}

func waitServeReadyAddr(t *testing.T, readyCh <-chan string, doneCh <-chan int, stderr *lockedBuffer) string {
	t.Helper()
	select {
	case addr := <-readyCh:
		return addr
	case code := <-doneCh:
		t.Fatalf("serve exited early (%d): %s", code, stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for serve ready: %s", stderr.String())
	}
	return ""
}

func assertUnifiedGatewayRoutesAndToggles(t *testing.T, client *http.Client, base string) {
	t.Helper()

	// 1. /kakera/api/v2/* and /kakera/unknown MUST return JSON 404 (never WebUI HTML).
	for _, path := range []string{"/kakera/api/v2/tasks", "/kakera/api/v2/healthz", "/kakera/unknown"} {
		st, hdr, body := doEntryHTTP(t, client, http.MethodGet, base+path, nil, "")
		if st != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, st)
		}
		if !strings.HasPrefix(hdr.Get("Content-Type"), "application/json") || strings.Contains(body, "<html") {
			t.Errorf("GET %s leaked non-JSON body: ct=%q body=%q", path, hdr.Get("Content-Type"), body)
		}
	}

	// 2. Legacy bare /api/v1/* MUST NOT hit the Native API (falls through to WebUI).
	authHdr := map[string]string{"Authorization": "Bearer gw-secret"}
	jsonAuthHdr := map[string]string{"Authorization": "Bearer gw-secret", "Content-Type": "application/json"}
	if st, hdr, body := doEntryHTTP(t, client, http.MethodPost, base+"/api/v1/tasks", jsonAuthHdr, `{}`); st != http.StatusMethodNotAllowed {
		t.Errorf("legacy POST /api/v1/tasks = (%d, ct=%q, body=%q), want 405 (WebUI fallback)", st, hdr.Get("Content-Type"), body)
	}
	if st, hdr, body := doEntryHTTP(t, client, http.MethodGet, base+"/api/v1/health", authHdr, ""); st != http.StatusOK ||
		strings.HasPrefix(hdr.Get("Content-Type"), "application/json") ||
		!strings.HasPrefix(hdr.Get("Content-Type"), "text/html") ||
		strings.Contains(body, `"status":"ok"`) {
		t.Errorf("legacy GET /api/v1/health = (%d, ct=%q, body=%q), want 200 text/html WebUI fallback (not Native API JSON)", st, hdr.Get("Content-Type"), body)
	}

	// 3. /metrics & /debug/pprof/ return 404 while disabled, then 200 (authed) / 401 (unauthed pprof)
	// after hot-toggle, then 404 when disabled again (synced on both httpserver and api.Handler).
	if st, _, _ := doEntryHTTP(t, client, http.MethodGet, base+"/metrics", authHdr, ""); st != http.StatusNotFound {
		t.Fatalf("disabled /metrics = %d, want 404", st)
	}
	if st, _, _ := doEntryHTTP(t, client, http.MethodGet, base+"/debug/pprof/", authHdr, ""); st != http.StatusNotFound {
		t.Fatalf("disabled /debug/pprof/ = %d, want 404", st)
	}

	if st, _, body := doEntryHTTP(t, client, http.MethodPatch, base+"/kakera/api/v1/config", jsonAuthHdr,
		`{"patch":{"api.enable_metrics":true,"api.enable_pprof":true}}`); st != http.StatusOK {
		t.Fatalf("enable metrics/pprof PATCH = (%d, %s), want 200", st, body)
	}
	if st, _, _ := doEntryHTTP(t, client, http.MethodGet, base+"/metrics", authHdr, ""); st != http.StatusOK {
		t.Fatalf("enabled /metrics = %d, want 200", st)
	}
	if st, _, _ := doEntryHTTP(t, client, http.MethodGet, base+"/debug/pprof/", nil, ""); st != http.StatusUnauthorized {
		t.Fatalf("unauthed enabled /debug/pprof/ = %d, want 401", st)
	}
	if st, _, _ := doEntryHTTP(t, client, http.MethodGet, base+"/debug/pprof/", authHdr, ""); st != http.StatusOK {
		t.Fatalf("authed enabled /debug/pprof/ = %d, want 200", st)
	}

	if st, _, body := doEntryHTTP(t, client, http.MethodPatch, base+"/kakera/api/v1/config", jsonAuthHdr,
		`{"patch":{"api.enable_metrics":false,"api.enable_pprof":false}}`); st != http.StatusOK {
		t.Fatalf("disable metrics/pprof PATCH = (%d, %s), want 200", st, body)
	}
	if st, _, _ := doEntryHTTP(t, client, http.MethodGet, base+"/metrics", authHdr, ""); st != http.StatusNotFound {
		t.Fatalf("re-disabled /metrics = %d, want 404", st)
	}
	if st, _, _ := doEntryHTTP(t, client, http.MethodGet, base+"/debug/pprof/", authHdr, ""); st != http.StatusNotFound {
		t.Fatalf("re-disabled /debug/pprof/ = %d, want 404", st)
	}
}

func assertUnifiedGatewayCompatMountsAndShutdown(t *testing.T, client *http.Client, base string, doneCh <-chan int) {
	t.Helper()

	// 1. All 3 compat plugins respond on their mounted prefixes.
	if st, _, body := doEntryHTTP(t, client, http.MethodPost, base+"/compat/aria2/jsonrpc",
		map[string]string{"Content-Type": "application/json"},
		`{"jsonrpc":"2.0","id":"ver","method":"aria2.getVersion","params":["token:a-sec"]}`); st != http.StatusOK || !strings.Contains(body, `"result"`) {
		t.Fatalf("aria2 getVersion = (%d, %s)", st, body)
	}
	stQB, sid, qbBody := qbLogin(t, client, base+"/compat/qbittorrent", "admin", "q-password")
	if stQB != http.StatusOK || qbBody != "Ok." || sid == nil {
		t.Fatalf("qbLogin = (%d, %q, sid=%v)", stQB, qbBody, sid)
	}
	if st, _, ver := doEntryHTTP(t, client, http.MethodGet, base+"/compat/qbittorrent/api/v2/app/version",
		map[string]string{"Cookie": "SID=" + sid.Value}, ""); st != http.StatusOK || ver == "" {
		t.Fatalf("qB app/version = (%d, %q)", st, ver)
	}
	stTR1, trSID, _ := trHandshakeAndCall(t, client, base+"/compat/transmission/transmission/rpc", "admin", "t-password", "", "session-get", map[string]any{})
	if stTR1 != http.StatusConflict || trSID == "" {
		t.Fatalf("TR handshake = (%d, %q), want (409, non-empty)", stTR1, trSID)
	}
	stTR2, _, trResp := trHandshakeAndCall(
		t, client, base+"/compat/transmission/transmission/rpc", "admin", "t-password", trSID, "session-get", map[string]any{},
	)
	if stTR2 != http.StatusOK || trResp["result"] != "success" {
		t.Fatalf("TR session-get = (%d, %v)", stTR2, trResp)
	}

	// 2. aria2.shutdown is rejected when compat.aria2.allow_shutdown == false (daemon stays alive).
	if st, _, body := doEntryHTTP(t, client, http.MethodPost, base+"/compat/aria2/jsonrpc",
		map[string]string{"Content-Type": "application/json"},
		`{"jsonrpc":"2.0","id":"sd-deny","method":"aria2.shutdown","params":["token:a-sec"]}`); st != http.StatusBadRequest || !strings.Contains(body, `"error"`) {
		t.Fatalf("aria2.shutdown while allow_shutdown=false = (%d, %s), want 400 error", st, body)
	}
	select {
	case code := <-doneCh:
		t.Fatalf("daemon exited (%d) despite allow_shutdown=false", code)
	default:
	}

	// 3. Hot-enable compat.aria2.allow_shutdown -> aria2.shutdown cleanly shuts down the daemon.
	patchHeaders := map[string]string{"Authorization": "Bearer gw-secret", "Content-Type": "application/json"}
	if st, _, body := doEntryHTTP(t, client, http.MethodPatch, base+"/kakera/api/v1/config", patchHeaders,
		`{"patch":{"compat.aria2.allow_shutdown":true}}`); st != http.StatusOK {
		t.Fatalf("enable allow_shutdown PATCH = (%d, %s)", st, body)
	}
	if st, _, body := doEntryHTTP(t, client, http.MethodPost, base+"/compat/aria2/jsonrpc",
		map[string]string{"Content-Type": "application/json"},
		`{"jsonrpc":"2.0","id":"sd-ok","method":"aria2.shutdown","params":["token:a-sec"]}`); st != http.StatusOK || !strings.Contains(body, `"result":"OK"`) {
		t.Fatalf("aria2.shutdown while allow_shutdown=true = (%d, %s), want 200 OK", st, body)
	}

	select {
	case code := <-doneCh:
		if code != exitCodeOK {
			t.Fatalf("daemon exit after aria2.shutdown = %d, want 0", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for daemon shutdown after aria2.shutdown")
	}
}

func TestPhase5_GatewayGracefulShutdownDrainsSSEAndWS(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	root := t.TempDir()
	cfgPath := filepath.Join(root, "kakera.yaml")
	yamlBody := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
api:
  enabled: true
bt:
  enabled: false
compat:
  aria2:
    enabled: true
    path_prefix: /compat/aria2
`
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}

	readyCh := make(chan string, 1)
	serveCtx, cancelServe := context.WithCancel(context.Background())
	defer cancelServe()
	var stderr lockedBuffer
	doneCh := make(chan int, 1)

	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			doneCh <- runProcessWithContext(serveCtx, []string{
				"serve", "--config", cfgPath, "--dir", filepath.Join(root, "dl"), "--state-dir", filepath.Join(root, "state"),
			}, nil, nil, &stderr, staticEnv{}, &serveHooks{
				onReady: func(addr string) { readyCh <- addr },
			})
			return nil
		}); err != nil {
			return err
		}
		addr := waitServeReadyAddr(t, readyCh, doneCh, &stderr)
		exerciseSSEAndWSGracefulDrain(t, n, addr, cancelServe, doneCh, &stderr)
		return nil
	})
	if err != nil {
		t.Fatalf("conc.RunWait: %v", err)
	}
}

func exerciseSSEAndWSGracefulDrain(
	t *testing.T,
	n *conc.Nursery,
	addr string,
	cancelServe context.CancelFunc,
	doneCh <-chan int,
	stderr *lockedBuffer,
) {
	t.Helper()

	// 1. Open active SSE stream (/kakera/api/v1/events).
	sseTr := &http.Transport{DisableKeepAlives: true}
	defer sseTr.CloseIdleConnections()
	sseClient := &http.Client{Transport: sseTr}
	sseReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+addr+"/kakera/api/v1/events", nil)
	if err != nil {
		t.Fatalf("new SSE req: %v", err)
	}
	sseResp, err := sseClient.Do(sseReq)
	if err != nil {
		t.Fatalf("connect SSE: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", sseResp.StatusCode)
	}
	sseClosed := make(chan error, 1)
	if err := n.Go(func(context.Context) error {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
		}
		sseClosed <- sc.Err()
		return nil
	}); err != nil {
		t.Fatalf("nursery SSE reader: %v", err)
	}

	// 2. Open active Aria2 WebSocket connection (/compat/aria2/jsonrpc) and exercise one RPC call.
	ws := dialTestWS(t, addr, "/compat/aria2/jsonrpc")
	defer func() { _ = ws.Close() }()
	if err := ws.SendText([]byte(`{"jsonrpc":"2.0","id":"ws-1","method":"aria2.getVersion"}`)); err != nil {
		t.Fatalf("ws.SendText: %v", err)
	}
	wsReply, err := ws.ReadText(5 * time.Second)
	if err != nil || !strings.Contains(string(wsReply), `"result"`) {
		t.Fatalf("ws getVersion = (%q, %v)", string(wsReply), err)
	}

	// 3. Cancel serve context and verify BOTH SSE and WS drain cleanly + server exits 0 with zero goroutine leaks.
	cancelServe()

	select {
	case <-sseClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("SSE stream did not close during graceful shutdown")
	}

	if _, err := ws.ReadText(5 * time.Second); err == nil {
		t.Fatal("WS connection stayed open after graceful shutdown")
	}

	select {
	case code := <-doneCh:
		if code != exitCodeOK {
			t.Fatalf("serve exit code = %d, want 0 (stderr=%s)", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("serve did not shut down cleanly: %s", stderr.String())
	}
}
