package main

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/engine/extproto"
	"github.com/wentf9/kakera/internal/host/hook"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
)

func TestApplyPatchWithRollback_FourPriorStatesAndIdempotency(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()

	initialDB := map[string]string{
		"proxy.no_proxy":    `["orig.local"]`,
		"bt.peer_id_prefix": `"-DB0001-"`,
	}
	h := newTestReloader(t, nil, nil, nil, initialDB)
	r := h.reloader
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"bt.user_agent":     "RT-Only/1.0",
		"bt.peer_id_prefix": "-RT0001-",
	}), true, false); err != nil {
		t.Fatalf("seed runtime layer: %v", err)
	}

	_, rb, err := r.ApplyPatchWithRollback(ctx, makeSparse(t, map[string]any{
		"log.level":         "debug",
		"proxy.no_proxy":    []string{"new.local"},
		"bt.user_agent":     "New/2.0",
		"bt.peer_id_prefix": "-NW0002-",
	}), false, false)
	if err != nil || rb == nil {
		t.Fatalf("ApplyPatchWithRollback = (rb=%v, err=%v), want non-nil rollback and nil err", rb != nil, err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	rb(canceledCtx)

	assertLayerEntry(t, r, true, "log.level", false, "")
	assertLayerEntry(t, r, false, "log.level", false, "")
	assertLayerEntry(t, r, true, "proxy.no_proxy", true, `["orig.local"]`)
	assertLayerEntry(t, r, false, "proxy.no_proxy", false, "")
	assertLayerEntry(t, r, true, "bt.user_agent", false, "")
	assertLayerEntry(t, r, false, "bt.user_agent", true, `"RT-Only/1.0"`)
	assertLayerEntry(t, r, true, "bt.peer_id_prefix", true, `"-DB0001-"`)
	assertLayerEntry(t, r, false, "bt.peer_id_prefix", true, `"-RT0001-"`)

	_, savesBefore := h.store.snapshot()
	rb(ctx)
	if _, savesAfter := h.store.snapshot(); savesAfter != savesBefore {
		t.Fatalf("second rollback call saved %d times, want 0", savesAfter-savesBefore)
	}

	rep, nilRB, err := r.ApplyPatchWithRollback(ctx, makeSparse(t, map[string]any{
		"proxy.no_proxy": []string{"orig.local"},
	}), false, false)
	if err != nil || nilRB != nil || !rep.Unchanged {
		t.Fatalf("no-op ApplyPatchWithRollback = (rep=%+v, rb=%v, err=%v)", rep, nilRB != nil, err)
	}

	_, rbNilCtx, err := r.ApplyPatchWithRollback(ctx, makeSparse(t, map[string]any{"log.level": "warn"}), false, false)
	if err != nil || rbNilCtx == nil {
		t.Fatalf("ApplyPatchWithRollback(warn) = (%v, %v)", rbNilCtx != nil, err)
	}
	var nilCtx context.Context
	rbNilCtx(nilCtx)
	assertLayerEntry(t, r, true, "log.level", false, "")

	_, rbClosed, err := r.ApplyPatchWithRollback(ctx, makeSparse(t, map[string]any{"log.level": "warn"}), false, false)
	if err != nil || rbClosed == nil {
		t.Fatalf("ApplyPatchWithRollback(warn) = (%v, %v)", rbClosed != nil, err)
	}
	r.Close()
	rbClosed(context.Background())
	if !strings.Contains(h.stderr.String(), "reloader is closed") {
		t.Fatalf("expected warn log on closed rollback, got: %s", h.stderr.String())
	}
}

func TestApplyPatchWithRollback_PrivilegedAfterSecretClearAndSaveError(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()

	yaml := "server:\n  rpc_secret: init-sec\n"
	h := newTestReloader(t, &yaml, nil, nil, nil)
	r := h.reloader

	logPath := filepath.Join(t.TempDir(), "test.log")
	_, rb, err := r.ApplyPatchWithRollback(ctx, makeSparse(t, map[string]any{
		"log.file": logPath,
	}), false, true)
	if err != nil || rb == nil {
		t.Fatalf("ApplyPatchWithRollback(log.file): %v", err)
	}

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"server.rpc_secret": ""}), true, false); err != nil {
		t.Fatalf("clear rpc_secret: %v", err)
	}
	rb(ctx)
	if got := r.Snapshot().Config.Log.File; got != "" {
		t.Fatalf("log.file after rollback = %q, want empty", got)
	}

	_, rbFail, err := r.ApplyPatchWithRollback(ctx, makeSparse(t, map[string]any{"log.level": "debug"}), false, false)
	if err != nil || rbFail == nil {
		t.Fatalf("ApplyPatchWithRollback(debug): %v", err)
	}
	h.store.mu.Lock()
	h.store.saveErr = []error{errors.New("disk full")}
	h.store.mu.Unlock()
	rbFail(ctx)
	if !strings.Contains(h.stderr.String(), "rollback config patch failed") {
		t.Fatalf("expected error log on failed rollback, got: %s", h.stderr.String())
	}
}

func TestApplyPatchWithRollback_PerKeyCAS(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()

	h := newTestReloader(t, nil, nil, nil, map[string]string{
		"log.level":      `"info"`,
		"proxy.no_proxy": `["a.local"]`,
	})
	r := h.reloader

	_, rb1, err := r.ApplyPatchWithRollback(ctx, makeSparse(t, map[string]any{
		"log.level":      "warn",
		"proxy.no_proxy": []string{"b.local"},
	}), false, false)
	if err != nil || rb1 == nil {
		t.Fatalf("ApplyPatchWithRollback 1: %v", err)
	}
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "error"}), false, false); err != nil {
		t.Fatalf("concurrent db patch: %v", err)
	}
	rb1(ctx)
	assertLayerEntry(t, r, true, "log.level", true, `"error"`)
	assertLayerEntry(t, r, true, "proxy.no_proxy", true, `["a.local"]`)

	_, rb2, err := r.ApplyPatchWithRollback(ctx, makeSparse(t, map[string]any{
		"log.level":      "debug",
		"proxy.no_proxy": []string{"c.local"},
	}), false, false)
	if err != nil || rb2 == nil {
		t.Fatalf("ApplyPatchWithRollback 2: %v", err)
	}
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "warn"}), true, false); err != nil {
		t.Fatalf("concurrent runtime patch: %v", err)
	}
	rb2(ctx)
	assertLayerEntry(t, r, true, "log.level", true, `"debug"`)
	assertLayerEntry(t, r, false, "log.level", true, `"warn"`)
	assertLayerEntry(t, r, true, "proxy.no_proxy", true, `["a.local"]`)

	_, rb3, err := r.ApplyPatchWithRollback(ctx, makeSparse(t, map[string]any{"proxy.no_proxy": []string{"d.local"}}), false, false)
	if err != nil || rb3 == nil {
		t.Fatalf("ApplyPatchWithRollback 3: %v", err)
	}
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"proxy.no_proxy": []string{"e.local"}}), false, false); err != nil {
		t.Fatalf("concurrent db patch 3: %v", err)
	}
	_, savesBefore := h.store.snapshot()
	rb3(ctx)
	if _, savesAfter := h.store.snapshot(); savesAfter != savesBefore {
		t.Fatalf("unmatched CAS rollback wrote DB %d times, want 0", savesAfter-savesBefore)
	}
	assertLayerEntry(t, r, true, "proxy.no_proxy", true, `["e.local"]`)
}

func TestRuntimeOptionsStore_All18KeysAndSQLitePersistence(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()
	const tok = "rpc-sec-18"
	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  rpc_secret: rpc-sec-18
network:
  ip_preference: ipv6_only
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
`, nil, true)
	r := f.daemon.reloader
	baseURL := "http://" + r.Snapshot().BoundAddr
	logPath := filepath.Join(f.dir, "daemon.log")

	patch18 := map[string]any{
		"log-level":               "notice",
		"log":                     logPath,
		"no-proxy":                " localhost , 127.0.0.1 , ",
		"disk-cache":              "16M",
		"async-dns-server":        " 1.1.1.1 , 8.8.8.8 ",
		"disable-ipv6":            "true",
		"listen-port":             "0",
		"enable-dht":              "true",
		"enable-peer-exchange":    "true",
		"bt-enable-lpd":           "true",
		"peer-id-prefix":          "-KK9999-",
		"peer-agent":              "Kakera-RPC/2.0",
		"on-download-start":       " /bin/start.sh ",
		"on-download-pause":       "/bin/pause.sh",
		"on-download-stop":        "/bin/stop.sh",
		"on-download-complete":    "/bin/done.sh",
		"on-download-error":       "/bin/err.sh",
		"on-bt-download-complete": "/bin/bt.sh",
	}
	assertRPCChangeGlobalOK(t, f.client, baseURL, tok, patch18)

	want := map[string]string{
		"log-level":               "info",
		"log":                     logPath,
		"no-proxy":                "localhost,127.0.0.1",
		"disk-cache":              "16777216",
		"async-dns-server":        "1.1.1.1,8.8.8.8",
		"disable-ipv6":            "true",
		"listen-port":             "0",
		"enable-dht":              "true",
		"enable-peer-exchange":    "true",
		"bt-enable-lpd":           "true",
		"peer-id-prefix":          "-KK9999-",
		"peer-agent":              "Kakera-RPC/2.0",
		"on-download-start":       "/bin/start.sh",
		"on-download-pause":       "/bin/pause.sh",
		"on-download-stop":        "/bin/stop.sh",
		"on-download-complete":    "/bin/done.sh",
		"on-download-error":       "/bin/err.sh",
		"on-bt-download-complete": "/bin/bt.sh",
	}
	got := getAria2GlobalOptions(t, f.client, baseURL, tok)
	for k, w := range want {
		if got[k] != w {
			t.Errorf("getGlobalOption[%q] = %q, want %q", k, got[k], w)
		}
	}
	if slices.Contains(getAria2EnabledFeatures(t, f.client, baseURL, tok), "IPv6") {
		t.Fatal("IPv6 still present in getVersion.enabledFeatures after disable-ipv6=true")
	}

	st, ok := r.store.(*sqlite.Store)
	if !ok {
		t.Fatalf("expected *sqlite.Store, got %T", r.store)
	}
	rtRows, err := st.GetRuntimeConfig(ctx)
	if err != nil {
		t.Fatalf("GetRuntimeConfig: %v", err)
	}
	if rtRows["storage.disk_buffer_budget"] != `"16777216"` || rtRows["log.level"] != `"info"` || rtRows["network.ip_preference"] != `"ipv4_only"` {
		t.Fatalf("unexpected runtime_config rows: %v", rtRows)
	}
	gLayer, err := st.GetGlobalOptions(ctx)
	if err != nil {
		t.Fatalf("GetGlobalOptions: %v", err)
	}
	if !gLayer.IsEmpty() {
		t.Fatalf("global_options unexpectedly populated: %+v", gLayer)
	}

	assertRPCChangeGlobalOK(t, f.client, baseURL, tok, map[string]any{
		"disable-ipv6":      "false",
		"log":               "",
		"no-proxy":          "",
		"async-dns-server":  "",
		"on-download-start": "",
	})
	if r.Snapshot().Config.Network.IPPreference != sys.IPPreferenceAuto {
		t.Fatalf("ip_preference = %v, want auto", r.Snapshot().Config.Network.IPPreference)
	}
	if !slices.Contains(getAria2EnabledFeatures(t, f.client, baseURL, tok), "IPv6") {
		t.Fatal("IPv6 missing from getVersion.enabledFeatures after disable-ipv6=false")
	}
	gotCleared := getAria2GlobalOptions(t, f.client, baseURL, tok)
	for _, omitted := range []string{"log", "no-proxy", "async-dns-server", "on-download-start"} {
		if v, exists := gotCleared[omitted]; exists {
			t.Errorf("cleared key %q still present: %q", omitted, v)
		}
	}

	code, resp := callEntryJSONRPC(t, f.client, baseURL, "aria2.changeGlobalOption", "token:"+tok, map[string]any{
		"dir":       "relative/path",
		"log-level": "error",
	})
	assertEntryRPCErrCode(t, code, resp, aria2rpc.CodeAria2InvalidPath, "relative dir mixed patch")
	if gotAfter := getAria2GlobalOptions(t, f.client, baseURL, tok); gotAfter["log-level"] != "info" {
		t.Fatalf("log-level = %q after mixed rollback, want info", gotAfter["log-level"])
	}
	rtRowsAfter, err := st.GetRuntimeConfig(ctx)
	if err != nil {
		t.Fatalf("GetRuntimeConfig after rollback: %v", err)
	}
	if rtRowsAfter["log.level"] != `"info"` {
		t.Fatalf("runtime_config log.level = %q after rollback, want \"info\"", rtRowsAfter["log.level"])
	}
}

func TestRuntimeOptionsStore_ValidationS1EnvLockAndDiskCache(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()

	tmp := t.TempDir()
	sinkDirPath := filepath.Join(tmp, "dl")
	if err := os.MkdirAll(sinkDirPath, 0o755); err != nil {
		t.Fatalf("mkdir dl: %v", err)
	}
	sinkDir, err := osfs.ResolveLocalDir(sinkDirPath)
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	initial := "server:\n  rpc_secret: sec\nstorage:\n  dir: " + sinkDirPath + "\n  disk_buffer_budget: 64K\n  disk_block_size: 16K\n"
	h := newCoreReloaderHarness(t, initial, nil, true, true, false, nil)
	adapter := newTestRuntimeAdapter(h.reloader, nil)

	dest, err := pathalg.ParseLocalRootedDestFor("active.bin", h.sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	sink, err := h.sinkFactory.OpenSink(ctx, ports.DiskSinkConfig{Dir: sinkDir, Dest: dest, TotalLength: task.UnknownLength})
	if err != nil {
		t.Fatalf("OpenSink: %v", err)
	}
	defer func() { _ = sink.Close() }()
	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"storage.disk_block_size": "8K"}), false, true); err != nil {
		t.Fatalf("lower disk_block_size: %v", err)
	}
	_, savesBefore := h.store.snapshot()
	for _, bad := range []string{"0", "4096", "12288"} {
		if _, err := adapter.ValidateAndApplyRuntimeOptions(ctx, aria2rpc.RuntimeOptionPatch{DiskCache: algebraic.Some(bad)}, true); !errors.Is(err, engine.ErrInvalidOption) {
			t.Fatalf("disk-cache=%q err = %v, want engine.ErrInvalidOption", bad, err)
		}
	}
	if _, savesAfter := h.store.snapshot(); savesAfter != savesBefore {
		t.Fatalf("rejected disk-cache wrote store %d times", savesAfter-savesBefore)
	}

	logFile := filepath.Join(tmp, "priv.log")
	if _, err := adapter.ValidateAndApplyRuntimeOptions(ctx, aria2rpc.RuntimeOptionPatch{Log: algebraic.Some(logFile)}, false); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("S1 dir1 (hasSecret=false, reloader has secret): err = %v, want ErrInvalidOption", err)
	}
	if _, err := adapter.ValidateAndApplyRuntimeOptions(ctx, aria2rpc.RuntimeOptionPatch{LogLevel: algebraic.Some("debug")}, false); err != nil {
		t.Fatalf("non-privileged with hasSecret=false failed: %v", err)
	}

	hNoSec := newTestReloader(t, nil, nil, nil, nil)
	adapterNoSec := newTestRuntimeAdapter(hNoSec.reloader, nil)
	if _, err := adapterNoSec.ValidateAndApplyRuntimeOptions(ctx, aria2rpc.RuntimeOptionPatch{Log: algebraic.Some(logFile)}, true); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("S1 dir2 (hasSecret=true, reloader lacks secret): err = %v, want ErrInvalidOption", err)
	}

	assertRuntimeOptionsEnvCLILockAndDirectValidation(t, ctx, adapter)
}

func assertRuntimeOptionsEnvCLILockAndDirectValidation(t *testing.T, ctx context.Context, adapter *runtimeOptionsStoreAdapter) {
	t.Helper()
	hEnv := newTestReloader(t, nil, staticEnv{"KAKERA_LOG_LEVEL": "warn"}, nil, nil)
	if _, err := hEnv.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "debug"}), true, false); err != nil {
		t.Fatalf("shadow env with runtime: %v", err)
	}
	adapterEnv := newTestRuntimeAdapter(hEnv.reloader, nil)
	if _, err := adapterEnv.ValidateAndApplyRuntimeOptions(ctx, aria2rpc.RuntimeOptionPatch{LogLevel: algebraic.Some("info")}, false); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("env-locked (shadowed by runtime) err = %v, want ErrInvalidOption", err)
	}

	hCLI := newTestReloader(t, nil, nil, &cli.ServeFlags{LogLevel: algebraic.Some("error")}, nil)
	adapterCLI := newTestRuntimeAdapter(hCLI.reloader, nil)
	if _, err := adapterCLI.ValidateAndApplyRuntimeOptions(ctx, aria2rpc.RuntimeOptionPatch{LogLevel: algebraic.Some("info")}, false); !errors.Is(err, engine.ErrInvalidOption) {
		t.Fatalf("cli-locked err = %v, want ErrInvalidOption", err)
	}

	if rb, err := adapter.ValidateAndApplyRuntimeOptions(ctx, aria2rpc.RuntimeOptionPatch{}, true); rb != nil || err != nil {
		t.Fatalf("empty patch = (%v, %v), want (nil, nil)", rb != nil, err)
	}
	badDirect := []aria2rpc.RuntimeOptionPatch{
		{LogLevel: algebraic.Some("bogus")},
		{LogLevel: algebraic.Some("info\n")},
		{Log: algebraic.Some("   ")},
		{Log: algebraic.Some("/tmp/a\x00")},
		{NoProxy: algebraic.Some("a\nb")},
		{NoProxy: algebraic.Some(strings.Repeat("a", aria2rpc.MaxReadOnlyGlobalOptionValueLen+1))},
		{DiskCache: algebraic.Some("-1M")},
		{AsyncDNSServer: algebraic.Some("1.1.1.1,,8.8.8.8")},
		{AsyncDNSServer: algebraic.Some("   ")},
		{AsyncDNSServer: algebraic.Some(strings.Repeat("a", aria2rpc.MaxReadOnlyGlobalOptionValueLen+1))},
		{ListenPort: algebraic.Some(70000)},
		{ListenPort: algebraic.Some(-1)},
		{PeerIDPrefix: algebraic.Some("")},
		{PeerIDPrefix: algebraic.Some("   ")},
		{PeerIDPrefix: algebraic.Some(strings.Repeat("p", 21))},
		{PeerAgent: algebraic.Some("")},
		{PeerAgent: algebraic.Some("   ")},
		{PeerAgent: algebraic.Some(strings.Repeat("u", 257))},
		{OnDownloadStart: algebraic.Some("   ")},
		{OnDownloadStart: algebraic.Some("/bin/a\n")},
	}
	for _, p := range badDirect {
		if _, err := adapter.ValidateAndApplyRuntimeOptions(ctx, p, true); !errors.Is(err, engine.ErrInvalidOption) {
			t.Fatalf("direct bad patch %+v: err = %v, want ErrInvalidOption", p, err)
		}
	}
}

func TestRuntimeOptionsStore_BTDisabledAndActiveDeferredRollback(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()
	const tok = "bt-sec"
	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  rpc_secret: bt-sec
bt:
  enabled: false
`, nil, true)
	r := f.daemon.reloader
	baseURL := "http://" + r.Snapshot().BoundAddr

	assertNoBTGlobalOptions(t, getAria2GlobalOptions(t, f.client, baseURL, tok))
	assertRPCChangeGlobalOK(t, f.client, baseURL, tok, map[string]any{
		"listen-port":    "0",
		"enable-dht":     "false",
		"peer-agent":     "PersistedBT/1.0",
		"peer-id-prefix": "-PB0100-",
	})
	assertNoBTGlobalOptions(t, getAria2GlobalOptions(t, f.client, baseURL, tok))

	mustApplyReloaderPatch(t, ctx, r, map[string]any{"bt.enabled": true, "bt.enable_pex": false, "bt.enable_lpd": false, "bt.enable_port_forwarding": false}, "enable bt")
	opts := getAria2GlobalOptions(t, f.client, baseURL, tok)
	if opts["peer-agent"] != "PersistedBT/1.0" || opts["peer-id-prefix"] != "-PB0100-" || opts["listen-port"] != "0" {
		t.Fatalf("persisted BT opts not echoed after enable: %v", opts)
	}

	tk, eff := mustNewTestBTMagnetTask(t, 88)
	sess, err := r.btWrapper.Start(ctx, tk, eff, nopBTSessionCallbacks{})
	if err != nil {
		t.Fatalf("Start bt session: %v", err)
	}
	defer func() { _ = sess.Cancel(context.Background()) }()

	adapter := newTestRuntimeAdapter(r, r.btWrapper)
	rb, err := adapter.ValidateAndApplyRuntimeOptions(ctx, aria2rpc.RuntimeOptionPatch{
		ListenPort: algebraic.Some(18881),
		PeerAgent:  algebraic.Some("DeferredBT/2.0"),
	}, true)
	if err != nil || rb == nil {
		t.Fatalf("deferred BT update = (%v, %v)", rb != nil, err)
	}
	if pf := r.Snapshot().PendingFields; !slices.Equal(pf, []string{"bt.listen_port", "bt.user_agent"}) {
		t.Fatalf("PendingFields = %v, want [bt.listen_port bt.user_agent]", pf)
	}
	activeOpts := adapter.GetRuntimeOptions()
	if activeOpts["listen-port"] != "0" || activeOpts["peer-agent"] != "PersistedBT/1.0" {
		t.Fatalf("active deferred echo = %v, want active config", activeOpts)
	}

	rb(ctx)
	if pf := r.Snapshot().PendingFields; len(pf) != 0 {
		t.Fatalf("PendingFields after rollback = %v, want empty", pf)
	}
	if snap := r.Snapshot().Config.BT; snap.ListenPort != 0 || snap.UserAgent != "PersistedBT/1.0" {
		t.Fatalf("BT config after rollback = %+v", snap)
	}
}

func TestRuntimeOptionsStore_LifecycleAndErrorMapping(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()

	var zero runtimeOptionsStoreAdapter
	if zero.IsValid() || zero.GetRuntimeOptions() != nil {
		t.Fatalf("zero-value adapter not fail-closed")
	}
	if _, err := zero.ValidateAndApplyRuntimeOptions(ctx, aria2rpc.RuntimeOptionPatch{LogLevel: algebraic.Some("debug")}, false); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("zero-value write err = %v, want ErrEngineClosed", err)
	}
	if newRuntimeOptionsStoreAdapter(nil, nil, nil) != nil {
		t.Fatalf("newRuntimeOptionsStoreAdapter(nil slot) != nil")
	}

	h := newTestReloader(t, nil, nil, nil, nil)
	slot := &reloaderSlot{}
	initSnap := h.reloader.Snapshot()
	adapter := newRuntimeOptionsStoreAdapter(&initSnap.Config, nil, slot)

	got1 := adapter.GetRuntimeOptions()
	if got1["disk-cache"] == "" || got1["disable-ipv6"] != "false" {
		t.Fatalf("startup fallback missing keys: %v", got1)
	}
	origCopy := maps.Clone(got1)
	got1["log-level"] = "mutated"
	got2 := adapter.GetRuntimeOptions()
	if !maps.Equal(got2, origCopy) {
		t.Fatalf("mutating startup fallback affected adapter: %v vs %v", got2, origCopy)
	}
	if _, err := adapter.ValidateAndApplyRuntimeOptions(ctx, aria2rpc.RuntimeOptionPatch{LogLevel: algebraic.Some("debug")}, false); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("startup write err = %v, want ErrEngineClosed", err)
	}

	slot.store(h.reloader)
	h.reloader.Close()
	if gotClosed := adapter.GetRuntimeOptions(); gotClosed != nil {
		t.Fatalf("closed GetRuntimeOptions = %v, want nil", gotClosed)
	}
	if _, err := adapter.ValidateAndApplyRuntimeOptions(ctx, aria2rpc.RuntimeOptionPatch{LogLevel: algebraic.Some("debug")}, false); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("closed write err = %v, want ErrEngineClosed", err)
	}

	cases := []struct {
		err      error
		wantCode int
	}{
		{config.ErrInvalidConfig, aria2rpc.CodeAria2InvalidOption},
		{config.ErrConfigTooLarge, aria2rpc.CodeAria2InvalidOption},
		{errConfigForbidden, aria2rpc.CodeAria2InvalidOption},
		{errConfigLocked, aria2rpc.CodeAria2InvalidOption},
		{errConfigReadOnly, aria2rpc.CodeAria2InvalidOption},
		{errReloaderClosed, aria2rpc.CodeAria2EngineClosed},
		{engine.ErrEngineClosed, aria2rpc.CodeAria2EngineClosed},
		{aria2rpc.ErrServerClosed, aria2rpc.CodeAria2EngineClosed},
		{aria2rpc.ErrServerInvalid, aria2rpc.CodeAria2EngineClosed},
		{sys.ErrSchedulerClosed, aria2rpc.CodeAria2EngineClosed},
		{sys.ErrRouterClosed, aria2rpc.CodeAria2EngineClosed},
		{sys.ErrInvalidDNSResolver, aria2rpc.CodeAria2EngineClosed},
		{bt.ErrEngineClosed, aria2rpc.CodeAria2EngineClosed},
		{bt.ErrInvalidEngine, aria2rpc.CodeAria2EngineClosed},
		{extproto.ErrEngineClosed, aria2rpc.CodeAria2EngineClosed},
		{extproto.ErrInvalidEngine, aria2rpc.CodeAria2EngineClosed},
		{hook.ErrDispatcherClosed, aria2rpc.CodeAria2EngineClosed},
		{hook.ErrInvalidDispatcher, aria2rpc.CodeAria2EngineClosed},
		{context.DeadlineExceeded, aria2rpc.CodeAria2Timeout},
		{context.Canceled, aria2rpc.CodeAria2Unknown},
		{errors.New("io failure"), aria2rpc.CodeAria2Unknown},
	}
	for _, tc := range cases {
		mapped := mapRuntimeOptionPatchError(tc.err)
		if code, _ := aria2rpc.MapEngineError(mapped); code != tc.wantCode {
			t.Errorf("MapEngineError(map(%v)) = %d, want %d", tc.err, code, tc.wantCode)
		}
	}
}

func newTestRuntimeAdapter(r *configReloader, btWrap *toggleableBTEngine) *runtimeOptionsStoreAdapter {
	slot := &reloaderSlot{}
	slot.store(r)
	snap := r.Snapshot()
	return newRuntimeOptionsStoreAdapter(&snap.Config, btWrap, slot)
}

func assertLayerEntry(t *testing.T, r *configReloader, isDB bool, key string, wantPresent bool, wantJSON string) {
	t.Helper()
	r.mu.Lock()
	var val jsontext.Value
	var ok bool
	if isDB {
		val, ok = r.dbLayer.Get(key)
	} else {
		val, ok = r.runtimeLayer.Get(key)
	}
	r.mu.Unlock()
	if ok != wantPresent {
		t.Fatalf("layer(db=%v)[%q] present=%v, want %v (val=%s)", isDB, key, ok, wantPresent, string(val))
	}
	if !wantPresent {
		return
	}
	eq, err := canonicalJSONEqual(key, slices.Clone(val), jsontext.Value(wantJSON))
	if err != nil || !eq {
		t.Fatalf("layer(db=%v)[%q] = %s, want %s (err=%v)", isDB, key, string(val), wantJSON, err)
	}
}

func assertRPCChangeGlobalOK(t *testing.T, client *http.Client, baseURL, tok string, patch map[string]any) {
	t.Helper()
	code, resp := callEntryJSONRPC(t, client, baseURL, "aria2.changeGlobalOption", "token:"+tok, patch)
	if code != http.StatusOK || resp["error"] != nil || resp["result"] != "OK" {
		t.Fatalf("aria2.changeGlobalOption failed: code=%d resp=%v", code, resp)
	}
}

func assertEntryRPCErrCode(t *testing.T, httpCode int, resp map[string]any, wantCode int, label string) {
	t.Helper()
	if httpCode != http.StatusBadRequest {
		t.Fatalf("%s HTTP status = %d, want 400 (resp=%v)", label, httpCode, resp)
	}
	errObj, ok := resp["error"].(map[string]any)
	if !ok {
		t.Fatalf("%s missing error object: %v", label, resp)
	}
	if got, _ := errObj["code"].(float64); int(got) != wantCode {
		t.Fatalf("%s RPC code = %v, want %d", label, errObj["code"], wantCode)
	}
}
