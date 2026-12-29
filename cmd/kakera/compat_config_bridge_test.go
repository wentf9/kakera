package main

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/entry/qbittorrent"
	"github.com/wentf9/kakera/internal/entry/transmission"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
)

func TestCompatConfigBridge_FailClosedAndZeroValues(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	if got := newCompatGlobalConfigBridge(nil, nil); got != nil {
		t.Fatalf("newCompatGlobalConfigBridge(nil, nil) = %v, want nil", got)
	}

	var nilBridge *compatGlobalConfigBridge
	var zeroBridge compatGlobalConfigBridge
	emptySlotBridge := newCompatGlobalConfigBridge(&reloaderSlot{}, nil)

	if nilBridge.IsValid() || zeroBridge.IsValid() {
		t.Fatal("nil and zero compatGlobalConfigBridge must report IsValid() == false")
	}

	for _, tc := range []struct {
		name   string
		bridge compat.GlobalConfigBridge
	}{
		{"nil", nilBridge},
		{"zero", &zeroBridge},
		{"empty_slot", emptySlotBridge},
	} {
		if _, err := tc.bridge.Snapshot(context.Background()); !errors.Is(err, compat.ErrConfigBridgeClosed) {
			t.Errorf("%s Snapshot err = %v, want ErrConfigBridgeClosed", tc.name, err)
		}
		patch := compat.NewGlobalConfigPatch()
		if err := patch.SetInt("download.split", 8); err != nil {
			t.Fatalf("SetInt: %v", err)
		}
		if err := tc.bridge.ApplyPatch(context.Background(), patch, false, true); !errors.Is(err, compat.ErrConfigBridgeClosed) {
			t.Errorf("%s ApplyPatch err = %v, want ErrConfigBridgeClosed", tc.name, err)
		}
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := emptySlotBridge.Snapshot(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Snapshot err = %v, want context.Canceled", err)
	}
	if err := emptySlotBridge.ApplyPatch(canceledCtx, compat.NewGlobalConfigPatch(), false, true); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ApplyPatch err = %v, want context.Canceled", err)
	}
}

func TestCompatConfigBridge_SnapshotRedactionNoProxyAndBTFallback(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
api:
  enabled: false
download:
  split: 12
  header:
    - "Authorization: Bearer super-secret-header-token"
    - "Cookie: session=top-secret-cookie"
    - "X-Custom: safe-value"
proxy:
  all_proxy: "http://proxyuser:proxypass@proxy.internal:8080"
  no_proxy:
    - " localhost , 127.0.0.1 "
    - ".corp.internal"
network:
  dns_servers:
    - "1.1.1.1:53"
  ip_preference: ipv4_only
log:
  level: debug
bt:
  enabled: false
  listen_port: 6889
  enable_dht: true
  enable_pex: false
  enable_lpd: true
  peer_id_prefix: "-KA9999-"
  user_agent: "KakeraTest/1.0"
hooks:
  on_download_start: "/bin/echo start"
  on_download_pause: "/bin/echo pause"
  on_download_stop: "/bin/echo stop"
  on_download_complete: "/bin/echo complete"
  on_download_error: "/bin/echo error"
  on_bt_download_complete: "/bin/echo bt_complete"
`, nil, true)

	slot := &reloaderSlot{}
	slot.store(f.daemon.reloader)

	// 1. With real btWrapper (bt.enabled=false): BTEnabled must be false, secrets redacted, no_proxy normalized.
	bridgeWithWrapper := newCompatGlobalConfigBridge(slot, f.daemon.reloader.btWrapper)
	snap, err := bridgeWithWrapper.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot(with wrapper): %v", err)
	}
	assertCompatSnapshotCommonFields(t, snap)
	if snap.BTEnabled {
		t.Fatal("expected BTEnabled=false when bt.enabled=false")
	}

	// 2. Empty patch is a no-op even when unauthenticated.
	if err := bridgeWithWrapper.ApplyPatch(context.Background(), compat.NewGlobalConfigPatch(), false, false); err != nil {
		t.Fatalf("ApplyPatch(empty) = %v, want nil", err)
	}

	// 3. Fallback when btWrapper == nil and cfg.BT.Enabled == true uses cfg.BT fields directly.
	applyCompatPatch(t, f.daemon.reloader, map[string]any{
		"bt.enabled":     true,
		"bt.listen_port": 0,
	})
	bridgeNilWrapper := newCompatGlobalConfigBridge(slot, nil)
	snapNilWrap, err := bridgeNilWrapper.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot(nil wrapper): %v", err)
	}
	if !snapNilWrap.BTEnabled || !snapNilWrap.BTEnableDHT || snapNilWrap.BTEnablePEX || !snapNilWrap.BTEnableLPD ||
		snapNilWrap.BTPeerIDPrefix != "-KA9999-" || snapNilWrap.BTUserAgent != "KakeraTest/1.0" {
		t.Fatalf("nil-wrapper BT fallback mismatch: %+v", snapNilWrap)
	}

	// 4. With real btWrapper enabled: Snapshot reflects live BT client config.
	snapEnabledWrap, err := bridgeWithWrapper.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot(enabled wrapper): %v", err)
	}
	if !snapEnabledWrap.BTEnabled ||
		snapEnabledWrap.BTPeerIDPrefix != "-KA9999-" ||
		snapEnabledWrap.BTUserAgent != "KakeraTest/1.0" {
		t.Fatalf("enabled-wrapper BT snapshot mismatch: enabled=%v prefix=%q ua=%q",
			snapEnabledWrap.BTEnabled, snapEnabledWrap.BTPeerIDPrefix, snapEnabledWrap.BTUserAgent)
	}

	// 5. populateCompatSnapshotBT applies bt.DefaultPeerIDPrefix/DefaultUserAgent when wrapper leaves them empty.
	emptyMetaBT := &toggleableBTEngine{
		valid: true,
		cur:   &fakeManagedBTEngine{effectiveCfg: bt.ClientRuntimeConfig{ListenPort: 6881, EnableDHT: true}},
	}
	emptyMetaBT.enabled.Store(true)
	var fallbackSnap compat.GlobalConfigSnapshot
	populateCompatSnapshotBT(&fallbackSnap, config.DefaultConfig(), emptyMetaBT)
	if !fallbackSnap.BTEnabled || fallbackSnap.BTPeerIDPrefix != bt.DefaultPeerIDPrefix || fallbackSnap.BTUserAgent != bt.DefaultUserAgent {
		t.Fatalf("btWrapper empty metadata fallback mismatch: %+v", fallbackSnap)
	}
}

func assertCompatSnapshotCommonFields(t *testing.T, snap compat.GlobalConfigSnapshot) {
	t.Helper()
	if snap.Download.Split != 12 {
		t.Fatalf("Download.Split = %d, want 12", snap.Download.Split)
	}
	joinedHeaders := strings.Join(snap.Download.Header, "\n")
	if strings.Contains(joinedHeaders, "super-secret-header-token") || strings.Contains(joinedHeaders, "top-secret-cookie") {
		t.Fatalf("sensitive download headers leaked in snapshot: %v", snap.Download.Header)
	}
	if !strings.Contains(joinedHeaders, "X-Custom: safe-value") {
		t.Fatalf("benign download header missing: %v", snap.Download.Header)
	}
	if strings.Contains(snap.AllProxy, "proxyuser") || strings.Contains(snap.AllProxy, "proxypass") {
		t.Fatalf("proxy credentials leaked in AllProxy: %q", snap.AllProxy)
	}
	if !strings.Contains(snap.AllProxy, redact.Placeholder) || !strings.Contains(snap.AllProxy, "proxy.internal:8080") {
		t.Fatalf("AllProxy = %q, want redacted host URL", snap.AllProxy)
	}
	wantNoProxy := []string{"localhost", "127.0.0.1", ".corp.internal"}
	if !slices.Equal(snap.NoProxy, wantNoProxy) {
		t.Fatalf("NoProxy = %v, want %v", snap.NoProxy, wantNoProxy)
	}
	if !snap.DisableIPv6 || !slices.Equal(snap.DNSServers, []string{"1.1.1.1:53"}) || snap.LogLevel != "debug" {
		t.Fatalf("network/log snapshot mismatch: ipv6Disabled=%v dns=%v log=%q", snap.DisableIPv6, snap.DNSServers, snap.LogLevel)
	}
	if snap.OnDownloadStart != "/bin/echo start" ||
		snap.OnDownloadPause != "/bin/echo pause" ||
		snap.OnDownloadStop != "/bin/echo stop" ||
		snap.OnDownloadComplete != "/bin/echo complete" ||
		snap.OnDownloadError != "/bin/echo error" ||
		snap.OnBTDownloadComplete != "/bin/echo bt_complete" {
		t.Fatalf("hook scripts mismatch: start=%q complete=%q bt=%q",
			snap.OnDownloadStart, snap.OnDownloadComplete, snap.OnBTDownloadComplete)
	}
	_ = fsm.HookStart
}

func TestCompatConfigBridge_ApplyPatchErrorSentinelMapping(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	for _, tc := range []struct {
		name string
		in   error
		want error
	}{
		{"canceled", context.Canceled, context.Canceled},
		{"deadline", context.DeadlineExceeded, context.DeadlineExceeded},
		{"reloader_closed", errReloaderClosed, compat.ErrConfigBridgeClosed},
		{"engine_closed", engine.ErrEngineClosed, compat.ErrConfigBridgeClosed},
		{"forbidden", errConfigForbidden, compat.ErrConfigForbidden},
		{"locked", errConfigLocked, compat.ErrConfigLocked},
		{"readonly_cfg", config.ErrReadOnlyField, compat.ErrConfigReadOnly},
		{"readonly_local", errConfigReadOnly, compat.ErrConfigReadOnly},
		{"engine_permission_denied", engine.ErrPermissionDenied, engine.ErrPermissionDenied},
		{"ports_read_only", ports.ErrReadOnly, engine.ErrPermissionDenied},
		{"fs_permission", fs.ErrPermission, engine.ErrPermissionDenied},
		{"invalid_path_engine", engine.ErrInvalidPath, compat.ErrConfigInvalidPath},
		{"invalid_path_traversal", pathalg.ErrPathTraversal, compat.ErrConfigInvalidPath},
		{"invalid_path_not_abs", pathalg.ErrNotAbsolute, compat.ErrConfigInvalidPath},
		{"invalid_cfg", config.ErrInvalidConfig, compat.ErrConfigInvalid},
		{"invalid_opt", engine.ErrInvalidOption, compat.ErrConfigInvalid},
	} {
		got := mapCompatConfigError(fmt.Errorf("wrap: %w", tc.in))
		if !errors.Is(got, tc.want) {
			t.Errorf("mapCompatConfigError(%s) = %v, want errors.Is(_, %v)", tc.name, got, tc.want)
		}
	}

	for _, permErr := range []error{engine.ErrPermissionDenied, ports.ErrReadOnly, fs.ErrPermission} {
		mapped := mapCompatConfigError(fmt.Errorf("persist https://u:SecretPass99@host/cfg: %w", permErr))
		if !errors.Is(mapped, engine.ErrPermissionDenied) {
			t.Fatalf("mapCompatConfigError(%v) = %v, want engine.ErrPermissionDenied", permErr, mapped)
		}
		if strings.Contains(mapped.Error(), "SecretPass99") {
			t.Fatalf("mapCompatConfigError(%v) leaked credential: %q", permErr, mapped.Error())
		}
		if code, msg := aria2rpc.MapEngineError(mapped); code != aria2rpc.CodeAria2FileIO || strings.Contains(msg, "SecretPass99") {
			t.Fatalf("aria2rpc.MapEngineError(%v) = (%d, %q), want CodeAria2FileIO", permErr, code, msg)
		}
		if st, msg := qbittorrent.MapEngineError(mapped); st != http.StatusForbidden || strings.Contains(msg, "SecretPass99") {
			t.Fatalf("qbittorrent.MapEngineError(%v) = (%d, %q), want 403", permErr, st, msg)
		}
		if msg := transmission.MapEngineError(mapped); !strings.HasPrefix(msg, "permission denied") || strings.Contains(msg, "SecretPass99") {
			t.Fatalf("transmission.MapEngineError(%v) = %q, want permission denied prefix", permErr, msg)
		}
	}

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
api:
  enabled: false
bt:
  enabled: false
`, staticEnv{config.EnvLogLevel: "warn"}, true)

	slot := &reloaderSlot{}
	slot.store(f.daemon.reloader)
	bridge := newCompatGlobalConfigBridge(slot, f.daemon.reloader.btWrapper)

	assertBridgePatchErr := func(name string, mutate func(*compat.GlobalConfigPatch), authed bool, want error) {
		t.Helper()
		patch := compat.NewGlobalConfigPatch()
		mutate(&patch)
		err := bridge.ApplyPatch(context.Background(), patch, false, authed)
		if !errors.Is(err, want) {
			t.Fatalf("%s: ApplyPatch err = %v, want %v", name, err, want)
		}
	}

	assertBridgePatchErr("forbidden_unauthed_privileged", func(p *compat.GlobalConfigPatch) {
		_ = p.SetString("log.file", filepath.Join(f.dir, "forbidden.log"))
	}, false, compat.ErrConfigForbidden)

	assertBridgePatchErr("locked_by_env", func(p *compat.GlobalConfigPatch) {
		_ = p.SetString("log.level", "debug")
	}, true, compat.ErrConfigLocked)

	assertBridgePatchErr("readonly_state_dir", func(p *compat.GlobalConfigPatch) {
		_ = p.SetString("storage.state_dir", filepath.Join(f.dir, "other-state"))
	}, true, compat.ErrConfigReadOnly)

	assertBridgePatchErr("invalid_key", func(p *compat.GlobalConfigPatch) {
		_ = p.SetString("unknown.field", "x")
	}, true, compat.ErrConfigInvalid)

	origApply := f.daemon.reloader.applyGlobal
	f.daemon.reloader.applyGlobal = func(context.Context, engine.GlobalRuntimeSnapshot) error {
		return fmt.Errorf("injected invalid path: %w", engine.ErrInvalidPath)
	}
	assertBridgePatchErr("invalid_path_engine", func(p *compat.GlobalConfigPatch) {
		_ = p.SetString("storage.temp_dir", filepath.Join(f.dir, "temp-invalid"))
	}, true, compat.ErrConfigInvalidPath)
	f.daemon.reloader.applyGlobal = origApply

	// Closing reloader transitions bridge into ErrConfigBridgeClosed.
	f.daemon.reloader.Close()
	if _, err := bridge.Snapshot(context.Background()); !errors.Is(err, compat.ErrConfigBridgeClosed) {
		t.Fatalf("Snapshot after Close err = %v, want ErrConfigBridgeClosed", err)
	}
	assertBridgePatchErr("closed_reloader", func(p *compat.GlobalConfigPatch) {
		_ = p.SetInt("download.split", 4)
	}, true, compat.ErrConfigBridgeClosed)
}

func TestCompatConfigBridge_CallerAuthenticatedPassThroughAndEndToEnd(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	// Case A: server.secret is EMPTY, compat.aria2.secret is SET -> authed aria2.changeGlobalOption
	// MUST be allowed to mutate a privileged field (log.file).
	fA := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
api:
  enabled: false
bt:
  enabled: false
compat:
  aria2:
    enabled: true
    path_prefix: /compat/aria2
    secret: aria2-only-secret
`, nil, true)

	logPathA := filepath.Join(fA.dir, "aria2-authed.log")
	rpcURLA := "http://" + fA.daemon.reloader.httpServer.Addr() + "/compat/aria2/jsonrpc"
	bodyA, err := jsonv2.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "priv-ok",
		"method":  "aria2.changeGlobalOption",
		"params": []any{
			"token:aria2-only-secret",
			map[string]string{"log": logPathA, "split": "10"},
		},
	})
	if err != nil {
		t.Fatalf("marshal rpc A: %v", err)
	}
	statusA, _, respA := doEntryHTTP(t, fA.client, http.MethodPost, rpcURLA, map[string]string{"Content-Type": "application/json"}, string(bodyA))
	if statusA != http.StatusOK || !strings.Contains(respA, `"result":"OK"`) {
		t.Fatalf("authed compat.aria2 privileged changeGlobalOption = (%d, %s), want 200 OK", statusA, respA)
	}
	if got := fA.daemon.reloader.Snapshot().Config.Log.File; got != logPathA {
		t.Fatalf("Log.File after authed compat.aria2 patch = %q, want %q", got, logPathA)
	}

	// Case B: server.secret is SET, compat.aria2.secret is EMPTY (unauthenticated loopback) ->
	// privileged field (log.file) MUST be rejected with forbidden error even though server.secret is set,
	// while non-privileged field (split) still succeeds.
	fB := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: server-secret-does-not-auth-compat
api:
  enabled: false
bt:
  enabled: false
compat:
  aria2:
    enabled: true
    path_prefix: /compat/aria2
`, nil, true)

	logPathB := filepath.Join(fB.dir, "aria2-unauthed.log")
	rpcURLB := "http://" + fB.daemon.reloader.httpServer.Addr() + "/compat/aria2/jsonrpc"
	bodyBPriv, err := jsonv2.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "priv-deny",
		"method":  "aria2.changeGlobalOption",
		"params":  []any{map[string]string{"log": logPathB}},
	})
	if err != nil {
		t.Fatalf("marshal rpc B priv: %v", err)
	}
	statusB, _, respB := doEntryHTTP(t, fB.client, http.MethodPost, rpcURLB, map[string]string{"Content-Type": "application/json"}, string(bodyBPriv))
	if statusB != http.StatusBadRequest || !strings.Contains(respB, `"error"`) {
		t.Fatalf("unauthed loopback compat.aria2 privileged changeGlobalOption = (%d, %s), want 400 JSON-RPC error", statusB, respB)
	}
	if got := fB.daemon.reloader.Snapshot().Config.Log.File; got != "" {
		t.Fatalf("Log.File mutated despite unauthed rejection: %q", got)
	}

	statusBOk, _, respBOk := doEntryHTTP(t, fB.client, http.MethodPost, rpcURLB, map[string]string{"Content-Type": "application/json"},
		`{"jsonrpc":"2.0","id":"nonpriv-ok","method":"aria2.changeGlobalOption","params":[{"split":"6"}]}`)
	if statusBOk != http.StatusOK || !strings.Contains(respBOk, `"result":"OK"`) {
		t.Fatalf("unauthed loopback compat.aria2 non-privileged changeGlobalOption = (%d, %s), want 200 OK", statusBOk, respBOk)
	}
	if got := fB.daemon.reloader.Snapshot().Config.Download.Split; got != 6 {
		t.Fatalf("Download.Split = %d, want 6", got)
	}
}
