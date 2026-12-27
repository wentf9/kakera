package aria2rpc

import (
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
	"go.uber.org/goleak"
)

type fakeRuntimeOptionsStore struct {
	mu            sync.Mutex
	values        map[string]string
	applyCalls    int
	lastPatch     RuntimeOptionPatch
	lastHasSecret bool
	lastCtx       context.Context
	applyErr      error
	nilRollback   bool
	rollbackCalls int
	rollbackCtx   context.Context
}

func (f *fakeRuntimeOptionsStore) GetRuntimeOptions() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.values
}

func (f *fakeRuntimeOptionsStore) ValidateAndApplyRuntimeOptions(
	ctx context.Context,
	patch RuntimeOptionPatch,
	hasSecret bool,
) (func(context.Context), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applyCalls++
	f.lastPatch = patch
	f.lastHasSecret = hasSecret
	f.lastCtx = ctx
	if f.applyErr != nil {
		return nil, f.applyErr
	}
	prev := maps.Clone(f.values)
	formatted := patch.FormatMap()
	if f.values == nil {
		f.values = make(map[string]string, len(formatted))
	}
	maps.Copy(f.values, formatted)
	if f.nilRollback {
		return nil, nil
	}
	return func(rbCtx context.Context) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.rollbackCalls++
		f.rollbackCtx = rbCtx
		f.values = prev
	}, nil
}

type countingGlobalBackend struct {
	*fakeBackend
	mu             sync.Mutex
	changeCalls    int
	changeGlobalFn func(ctx context.Context, layer option.GlobalOptionLayer) error
}

func (b *countingGlobalBackend) ChangeGlobalOption(ctx context.Context, layer option.GlobalOptionLayer) error {
	b.mu.Lock()
	b.changeCalls++
	fn := b.changeGlobalFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx, layer)
	}
	return b.fakeBackend.ChangeGlobalOption(ctx, layer)
}

func (b *countingGlobalBackend) globalChangeCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.changeCalls
}

func TestRuntimeOptionKeys_Invariants(t *testing.T) {
	keys := runtimeOptionKeys()
	if len(keys) != 18 {
		t.Fatalf("len(runtimeOptionKeys()) = %d, want 18", len(keys))
	}
	if !slices.IsSorted(keys[:]) {
		t.Fatalf("runtimeOptionKeys must be sorted: %v", keys)
	}
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if _, dup := seen[k]; dup {
			t.Fatalf("duplicate runtime option key %q", k)
		}
		seen[k] = struct{}{}
		if !isRuntimeOptionKey(k) {
			t.Fatalf("isRuntimeOptionKey(%q) = false, want true", k)
		}
		if option.IsFirstClassKey(k) {
			t.Fatalf("runtime option key %q overlaps with first-class option", k)
		}
		if isForbiddenCredentialKey(k) {
			t.Fatalf("runtime option key %q overlaps with forbidden credential key", k)
		}
	}
	for _, ro := range option.ReadOnlyRuntimeKeys() {
		if _, ok := seen[ro]; !ok {
			t.Fatalf("option.ReadOnlyRuntimeKeys() entry %q missing from runtimeOptionKeys", ro)
		}
	}
	for _, nonKey := range []string{"", "dir", "split", "rpc-secret", "LOG-LEVEL", " log-level ", "bt-tracker"} {
		if isRuntimeOptionKey(nonKey) {
			t.Fatalf("isRuntimeOptionKey(%q) = true, want false", nonKey)
		}
	}
}

func TestParseRuntimeOptionValue_Valid(t *testing.T) {
	exact4096 := strings.Repeat("a", MaxReadOnlyGlobalOptionValueLen)
	padded4096 := "  " + strings.Repeat("a", 2000) + " , , " + strings.Repeat("b", MaxReadOnlyGlobalOptionValueLen-2001) + "  "
	wantPadded4096 := strings.Repeat("a", 2000) + "," + strings.Repeat("b", MaxReadOnlyGlobalOptionValueLen-2001)

	cases := []struct {
		name string
		key  string
		in   any
		want any
	}{
		{"log_level_debug", "log-level", "debug", "debug"},
		{"log_level_notice_to_info", "log-level", "notice", "info"},
		{"log_level_trim_upper", "log-level", "  NOTICE  ", "info"},
		{"log_level_warn", "log-level", "WaRn", "warn"},
		{"log_level_error", "log-level", "ERROR", "error"},
		{"log_empty", "log", "", ""},
		{"log_path_untrimmed", "log", " /var/log/Kakera.log ", " /var/log/Kakera.log "},
		{"no_proxy_empty", "no-proxy", "", ""},
		{"no_proxy_trim_drop_empty", "no-proxy", ", localhost , , 127.0.0.1, ", "localhost,127.0.0.1"},
		{"no_proxy_only_commas_spaces", "no-proxy", "  ,  ,  ", ""},
		{"no_proxy_exact_max", "no-proxy", exact4096, exact4096},
		{"no_proxy_joined_exact_max", "no-proxy", padded4096, wantPadded4096},
		{"disk_cache_megs", "disk-cache", "64M", "67108864"},
		{"disk_cache_kibs_lower", "disk-cache", "512k", "524288"},
		{"disk_cache_gigs", "disk-cache", "1G", "1073741824"},
		{"disk_cache_decimal_str", "disk-cache", "1048576", "1048576"},
		{"disk_cache_int", "disk-cache", 4096, "4096"},
		{"disk_cache_int64", "disk-cache", int64(8192), "8192"},
		{"disk_cache_float64_exact", "disk-cache", float64(16384), "16384"},
		{"dns_empty", "async-dns-server", "", ""},
		{"dns_single", "async-dns-server", "1.1.1.1", "1.1.1.1"},
		{"dns_multi_trimmed", "async-dns-server", " 1.1.1.1 , 8.8.8.8:53 , [2606:4700:4700::1111] ", "1.1.1.1,8.8.8.8:53,[2606:4700:4700::1111]"},
		{"dns_exact_max", "async-dns-server", exact4096, exact4096},
		{"disable_ipv6_str_true", "disable-ipv6", "true", true},
		{"disable_ipv6_str_false", "disable-ipv6", "false", false},
		{"disable_ipv6_bool", "disable-ipv6", true, true},
		{"enable_dht_bool", "enable-dht", false, false},
		{"enable_pex_str", "enable-peer-exchange", "true", true},
		{"bt_lpd_str", "bt-enable-lpd", "false", false},
		{"listen_port_zero_str", "listen-port", "0", 0},
		{"listen_port_max_str", "listen-port", "65535", 65535},
		{"listen_port_int", "listen-port", 6881, 6881},
		{"listen_port_float64", "listen-port", float64(51413), 51413},
		{"peer_id_prefix_valid", "peer-id-prefix", "-KK0100-", "-KK0100-"},
		{"peer_id_prefix_untrimmed", "peer-id-prefix", " -KK01- ", " -KK01- "},
		{"peer_id_prefix_exact_20", "peer-id-prefix", strings.Repeat("p", 20), strings.Repeat("p", 20)},
		{"peer_agent_valid", "peer-agent", "Kakera/1.0", "Kakera/1.0"},
		{"peer_agent_untrimmed", "peer-agent", " Kakera/1.0 ", " Kakera/1.0 "},
		{"peer_agent_exact_256", "peer-agent", strings.Repeat("u", 256), strings.Repeat("u", 256)},
		{"hook_start_empty", "on-download-start", "", ""},
		{"hook_start_trimmed", "on-download-start", "  /usr/local/bin/start.sh  ", "/usr/local/bin/start.sh"},
		{"hook_pause", "on-download-pause", "/bin/pause.sh", "/bin/pause.sh"},
		{"hook_stop", "on-download-stop", "/bin/stop.sh", "/bin/stop.sh"},
		{"hook_complete", "on-download-complete", "/bin/done.sh", "/bin/done.sh"},
		{"hook_error", "on-download-error", "/bin/err.sh", "/bin/err.sh"},
		{"hook_bt_complete", "on-bt-download-complete", " /bin/bt.sh ", "/bin/bt.sh"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			patch, err := parseRuntimeOptions(map[string]any{tc.key: tc.in})
			if err != nil {
				t.Fatalf("parseRuntimeOptions(%q, %#v) unexpected err: %v", tc.key, tc.in, err)
			}
			formatted := patch.FormatMap()
			if len(formatted) != 1 || formatted[tc.key] != fmt.Sprint(tc.want) {
				t.Fatalf("parseRuntimeOptions(%q, %#v).FormatMap() = %#v, want {%q: %q}", tc.key, tc.in, formatted, tc.key, fmt.Sprint(tc.want))
			}
		})
	}
}

func TestParseRuntimeOptionValue_Invalid(t *testing.T) {
	over4096 := strings.Repeat("a", MaxReadOnlyGlobalOptionValueLen+1)
	sentinel := "SECRET_SENTINEL_VALUE_999"

	cases := []struct {
		name string
		key  string
		in   any
	}{
		{"log_level_nil", "log-level", nil},
		{"log_level_int", "log-level", 1},
		{"log_level_unknown", "log-level", sentinel},
		{"log_level_empty", "log-level", ""},
		{"log_level_ctrl_lf", "log-level", "info\n"},
		{"log_level_ctrl_tab", "log-level", "\tinfo"},
		{"log_nil", "log", nil},
		{"log_bool", "log", true},
		{"log_spaces_only", "log", "   "},
		{"log_ctrl_nul", "log", "/tmp/a\x00" + sentinel},
		{"log_ctrl_del", "log", "/tmp/a\x7fb"},
		{"no_proxy_nil", "no-proxy", nil},
		{"no_proxy_slice", "no-proxy", []string{"localhost"}},
		{"no_proxy_ctrl_lf", "no-proxy", "localhost\n" + sentinel},
		{"no_proxy_ctrl_tab", "no-proxy", "localhost\t127.0.0.1"},
		{"no_proxy_too_long", "no-proxy", over4096},
		{"disk_cache_nil", "disk-cache", nil},
		{"disk_cache_bool", "disk-cache", true},
		{"disk_cache_zero_str", "disk-cache", "0"},
		{"disk_cache_zero_int", "disk-cache", 0},
		{"disk_cache_zero_float", "disk-cache", float64(0)},
		{"disk_cache_neg", "disk-cache", "-1M"},
		{"disk_cache_bad_unit", "disk-cache", "64MiB"},
		{"disk_cache_empty", "disk-cache", ""},
		{"disk_cache_whitespace", "disk-cache", " 64M "},
		{"disk_cache_frac_float", "disk-cache", 12.5},
		{"dns_nil", "async-dns-server", nil},
		{"dns_spaces_only", "async-dns-server", "   "},
		{"dns_single_comma", "async-dns-server", ","},
		{"dns_double_comma", "async-dns-server", "1.1.1.1,,8.8.8.8"},
		{"dns_space_token", "async-dns-server", "1.1.1.1, ,8.8.8.8"},
		{"dns_leading_comma", "async-dns-server", ",1.1.1.1"},
		{"dns_trailing_comma", "async-dns-server", "1.1.1.1,"},
		{"dns_ctrl_cr", "async-dns-server", "1.1.1.1\r8.8.8.8"},
		{"dns_too_long", "async-dns-server", over4096},
		{"disable_ipv6_nil", "disable-ipv6", nil},
		{"disable_ipv6_upper", "disable-ipv6", "TRUE"},
		{"disable_ipv6_one", "disable-ipv6", "1"},
		{"disable_ipv6_int", "disable-ipv6", 1},
		{"enable_dht_bad", "enable-dht", "yes"},
		{"enable_pex_nil", "enable-peer-exchange", nil},
		{"bt_lpd_obj", "bt-enable-lpd", map[string]any{}},
		{"listen_port_nil", "listen-port", nil},
		{"listen_port_range", "listen-port", "6881-6999"},
		{"listen_port_neg", "listen-port", -1},
		{"listen_port_neg_str", "listen-port", "-1"},
		{"listen_port_over", "listen-port", 65536},
		{"listen_port_over_str", "listen-port", "65536"},
		{"listen_port_frac", "listen-port", 6881.5},
		{"listen_port_bool", "listen-port", true},
		{"peer_id_nil", "peer-id-prefix", nil},
		{"peer_id_empty", "peer-id-prefix", ""},
		{"peer_id_spaces", "peer-id-prefix", "   "},
		{"peer_id_21_bytes", "peer-id-prefix", strings.Repeat("p", 21)},
		{"peer_id_ctrl_esc", "peer-id-prefix", "-KK\x1b01-"},
		{"peer_agent_nil", "peer-agent", nil},
		{"peer_agent_empty", "peer-agent", ""},
		{"peer_agent_spaces", "peer-agent", "   "},
		{"peer_agent_257_bytes", "peer-agent", strings.Repeat("u", 257)},
		{"peer_agent_ctrl_nul", "peer-agent", "Kakera\x00" + sentinel},
		{"hook_nil", "on-download-start", nil},
		{"hook_int", "on-download-pause", 42},
		{"hook_spaces", "on-download-stop", "   "},
		{"hook_ctrl_lf", "on-download-complete", "/bin/a.sh\n" + sentinel},
		{"hook_ctrl_tab", "on-download-error", "/bin/a.sh\t"},
		{"hook_ctrl_del", "on-bt-download-complete", "/bin/a.sh\x7f"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseRuntimeOptions(map[string]any{tc.key: tc.in})
			if !errors.Is(err, engine.ErrInvalidOption) {
				t.Fatalf("parseRuntimeOptions(%q, %#v) err = %v, want engine.ErrInvalidOption", tc.key, tc.in, err)
			}
			if strings.Contains(err.Error(), sentinel) {
				t.Fatalf("parseRuntimeOptions(%q) error leaked raw value: %q", tc.key, err.Error())
			}
		})
	}
}

func TestServer_RuntimeOptions_ReadAndIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	stale := map[string]string{
		"file-allocation": "none",
	}
	for _, k := range runtimeOptionKeys() {
		stale[k] = "stale-" + k
	}
	fb := &staleLegacyPassthroughBackend{
		fakeBackend: newFakeBackend(t),
		stale:       stale,
	}
	storeMap := map[string]string{
		"log-level":   "warn",
		"disk-cache":  "67108864",
		"dir":         "/evil/override",
		"rpc-secret":  "must-not-appear",
		"unknown-key": "ignored",
	}
	storeSnapshot := maps.Clone(storeMap)
	store := &fakeRuntimeOptionsStore{values: storeMap}

	srv, err := newServerWithBackend(Config{
		ReadOnlyGlobalOptions: map[string]string{
			"log-level":   "info",
			"listen-port": "6881",
		},
		RuntimeOptionsStore: store,
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	gopts := mustCallRPCOK[map[string]string](t, h, "aria2.getGlobalOption", `[]`)
	if gopts["log-level"] != "warn" || gopts["disk-cache"] != "67108864" {
		t.Fatalf("getGlobalOption missing store values: log-level=%q disk-cache=%q", gopts["log-level"], gopts["disk-cache"])
	}
	if gopts["dir"] != "/downloads" {
		t.Fatalf("buggy store clobbered dir: %q", gopts["dir"])
	}
	if _, ok := gopts["rpc-secret"]; ok {
		t.Fatalf("buggy store injected rpc-secret")
	}
	if _, ok := gopts["unknown-key"]; ok {
		t.Fatalf("buggy store injected unknown-key")
	}
	if gopts["file-allocation"] != "none" {
		t.Fatalf("unrelated passthrough lost: %q", gopts["file-allocation"])
	}
	for _, k := range runtimeOptionKeys() {
		if k == "log-level" || k == "disk-cache" {
			continue
		}
		if v, leaked := gopts[k]; leaked {
			t.Fatalf("getGlobalOption leaked stale/read-only key %q=%q", k, v)
		}
	}
	if !maps.Equal(storeMap, storeSnapshot) {
		t.Fatalf("Server mutated map returned by GetRuntimeOptions: got %+v want %+v", storeMap, storeSnapshot)
	}

	gid := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/file.bin"]]`)
	topts := mustCallRPCOK[map[string]string](t, h, "aria2.getOption", `["`+gid+`"]`)
	for _, k := range runtimeOptionKeys() {
		if v, leaked := topts[k]; leaked {
			t.Fatalf("getOption leaked stale key %q=%q", k, v)
		}
	}
	if topts["file-allocation"] != "none" {
		t.Fatalf("getOption lost unrelated passthrough: %q", topts["file-allocation"])
	}

	store.mu.Lock()
	store.values = nil
	store.mu.Unlock()
	goptsNil := mustCallRPCOK[map[string]string](t, h, "aria2.getGlobalOption", `[]`)
	for _, k := range runtimeOptionKeys() {
		if v, leaked := goptsNil[k]; leaked {
			t.Fatalf("getGlobalOption(nil store map) leaked %q=%q", k, v)
		}
	}
}

func TestServer_RuntimeOptions_ChangeGlobalAndRollback(t *testing.T) {
	defer goleak.VerifyNone(t)

	cb := &countingGlobalBackend{fakeBackend: newFakeBackend(t)}
	store := &fakeRuntimeOptionsStore{
		values: map[string]string{"log-level": "info"},
	}
	srv, err := newServerWithBackend(Config{RuntimeOptionsStore: store}, cb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	all18 := `[{
		"log-level":"Notice",
		"log":" /tmp/kakera.log ",
		"no-proxy":" localhost , , 127.0.0.1 ",
		"disk-cache":"64M",
		"async-dns-server":" 1.1.1.1 , 8.8.8.8 ",
		"disable-ipv6":"true",
		"listen-port":"6881",
		"enable-dht":true,
		"enable-peer-exchange":"false",
		"bt-enable-lpd":false,
		"peer-id-prefix":"-KK0100-",
		"peer-agent":"Kakera/1.0",
		"on-download-start":" /h/start.sh ",
		"on-download-pause":"",
		"on-download-stop":"/h/stop.sh",
		"on-download-complete":"/h/done.sh",
		"on-download-error":"/h/err.sh",
		"on-bt-download-complete":"/h/bt.sh"
	}]`
	if got := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", all18); got != "OK" {
		t.Fatalf("changeGlobalOption(all18) = %q", got)
	}
	if cb.globalChangeCount() != 0 {
		t.Fatalf("runtime-only patch called backend ChangeGlobalOption %d times, want 0", cb.globalChangeCount())
	}
	wantPatch := RuntimeOptionPatch{
		LogLevel:             algebraic.Some("info"),
		Log:                  algebraic.Some(" /tmp/kakera.log "),
		NoProxy:              algebraic.Some("localhost,127.0.0.1"),
		DiskCache:            algebraic.Some("67108864"),
		AsyncDNSServer:       algebraic.Some("1.1.1.1,8.8.8.8"),
		DisableIPv6:          algebraic.Some(true),
		ListenPort:           algebraic.Some(6881),
		EnableDHT:            algebraic.Some(true),
		EnablePeerExchange:   algebraic.Some(false),
		BTEnableLPD:          algebraic.Some(false),
		PeerIDPrefix:         algebraic.Some("-KK0100-"),
		PeerAgent:            algebraic.Some("Kakera/1.0"),
		OnDownloadStart:      algebraic.Some("/h/start.sh"),
		OnDownloadPause:      algebraic.Some(""),
		OnDownloadStop:       algebraic.Some("/h/stop.sh"),
		OnDownloadComplete:   algebraic.Some("/h/done.sh"),
		OnDownloadError:      algebraic.Some("/h/err.sh"),
		OnBTDownloadComplete: algebraic.Some("/h/bt.sh"),
	}
	if store.lastPatch != wantPatch {
		t.Fatalf("normalized patch mismatch:\ngot:  %#v\nwant: %#v", store.lastPatch, wantPatch)
	}
	if store.lastHasSecret {
		t.Fatalf("hasSecret = true without configured secret")
	}

	if got := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", `[{"split":"8"}]`); got != "OK" {
		t.Fatalf("layer-only changeGlobalOption = %q", got)
	}
	if got := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", `[{}]`); got != "OK" {
		t.Fatalf("empty changeGlobalOption = %q", got)
	}
	if store.applyCalls != 1 {
		t.Fatalf("layer-only/empty patch invoked store %d times, want 1", store.applyCalls)
	}
	if cb.globalChangeCount() != 2 {
		t.Fatalf("backend changeCalls = %d, want 2", cb.globalChangeCount())
	}

	if got := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", `[{"split":"12","log-level":"debug"}]`); got != "OK" {
		t.Fatalf("mixed changeGlobalOption = %q", got)
	}
	if store.applyCalls != 2 || cb.globalChangeCount() != 3 {
		t.Fatalf("mixed patch counts: store=%d backend=%d, want 2,3", store.applyCalls, cb.globalChangeCount())
	}

	assertChangeGlobalErrorsAndRollback(t, h, cb, store)
}

func assertChangeGlobalErrorsAndRollback(t *testing.T, h http.Handler, cb *countingGlobalBackend, store *fakeRuntimeOptionsStore) {
	t.Helper()

	failFastPayloads := []string{
		`{"split":"bad","log-level":"error"}`,
		`{"rpc-secret":"x","log-level":"error"}`,
		`{"out":"task-only.bin","log-level":"error"}`,
		`{"split":"4","log-level":"bogus"}`,
		`{"split":"4","disk-cache":"0"}`,
	}
	for _, p := range failFastPayloads {
		assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"ff","method":"aria2.changeGlobalOption","params":[`+p+`]}`, CodeAria2InvalidOption, "payload "+p)
	}
	if store.applyCalls != 2 || cb.globalChangeCount() != 3 {
		t.Fatalf("fail-fast mutated counts: store=%d backend=%d, want 2,3", store.applyCalls, cb.globalChangeCount())
	}

	store.applyErr = fmt.Errorf("%w: locked by env", engine.ErrInvalidOption)
	assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"se","method":"aria2.changeGlobalOption","params":[{"split":"4","log-level":"error"}]}`, CodeAria2InvalidOption, "store error")
	if cb.globalChangeCount() != 3 || store.rollbackCalls != 0 {
		t.Fatalf("store error side effects: backend=%d rollback=%d, want 3,0", cb.globalChangeCount(), store.rollbackCalls)
	}
	store.applyErr = nil

	cb.changeGlobalFn = func(context.Context, option.GlobalOptionLayer) error {
		return fmt.Errorf("%w: dir must be absolute", engine.ErrInvalidPath)
	}
	assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"be","method":"aria2.changeGlobalOption","params":[{"dir":"relative","log-level":"error"}]}`, CodeAria2InvalidPath, "backend error")
	if store.rollbackCalls != 1 || store.rollbackCtx != store.lastCtx || store.values["log-level"] != "debug" {
		t.Fatalf("rollback failed: calls=%d sameCtx=%v log-level=%q", store.rollbackCalls, store.rollbackCtx == store.lastCtx, store.values["log-level"])
	}

	store.nilRollback = true
	assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"nrb","method":"aria2.changeGlobalOption","params":[{"dir":"relative","log-level":"warn"}]}`, CodeAria2InvalidPath, "nil rollback")
}

func assertRPCBadRequestCode(t *testing.T, h http.Handler, body string, wantCode int, label string) {
	t.Helper()
	rec := postJSONRPC(t, h, body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("%s HTTP status = %d, want 400 (body=%s)", label, rec.Code, rec.Body.String())
	}
	if _, rpcErr := decodeRPCError(t, rec.Body.Bytes()); rpcErr.Code != wantCode {
		t.Fatalf("%s code = %d, want %d", label, rpcErr.Code, wantCode)
	}
}

func TestServer_RuntimeOptions_HasSecretPropagation(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	store := &fakeRuntimeOptionsStore{}
	srv, err := newServerWithBackend(Config{
		Secret:              secret.New("top-sec"),
		RuntimeOptionsStore: store,
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	if got := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", `["token:top-sec",{"log-level":"debug"}]`); got != "OK" {
		t.Fatalf("authed changeGlobalOption = %q", got)
	}
	if !store.lastHasSecret {
		t.Fatalf("hasSecret = false when secret is configured")
	}

	if err := srv.UpdateSecret(secret.None()); err != nil {
		t.Fatalf("UpdateSecret(None): %v", err)
	}
	if got := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", `[{"log-level":"warn"}]`); got != "OK" {
		t.Fatalf("unauthed changeGlobalOption = %q", got)
	}
	if store.lastHasSecret {
		t.Fatalf("hasSecret = true after UpdateSecret(None)")
	}
}

func TestServer_RuntimeOptions_TaskRPCsRejectedAndBatchMulticall(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	store := &fakeRuntimeOptionsStore{}
	srv, err := newServerWithBackend(Config{RuntimeOptionsStore: store}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	gid := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/base.bin"]]`)
	torB64 := base64.StdEncoding.EncodeToString(mustValidMultiFileTorrentBytes("Suite", nil, 0, ""))

	for _, key := range runtimeOptionKeys() {
		payloads := []struct {
			op   string
			body string
		}{
			{"addUri", fmt.Sprintf(`{"jsonrpc":"2.0","id":"au","method":"aria2.addUri","params":[["https://example.com/x.bin"],{"pause":"true",%q:"val"}]}`, key)},
			{"addTorrent", fmt.Sprintf(`{"jsonrpc":"2.0","id":"at","method":"aria2.addTorrent","params":[%q,[],{"split":"4",%q:"val"}]}`, torB64, key)},
			{"changeOption", fmt.Sprintf(`{"jsonrpc":"2.0","id":"co","method":"aria2.changeOption","params":[%q,{"split":"4",%q:"val"}]}`, gid, key)},
		}
		for _, p := range payloads {
			rec := postJSONRPC(t, h, p.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s(%s): HTTP status = %d, want 400", p.op, key, rec.Code)
			}
			if _, rpcErr := decodeRPCError(t, rec.Body.Bytes()); rpcErr.Code != CodeAria2InvalidOption {
				t.Fatalf("%s(%s): code = %d, want %d", p.op, key, rpcErr.Code, CodeAria2InvalidOption)
			}
		}
	}
	if store.applyCalls != 0 {
		t.Fatalf("task RPCs invoked store %d times, want 0", store.applyCalls)
	}
	if len(fb.tasks) != 1 {
		t.Fatalf("rejected addUri/addTorrent created tasks: got %d, want 1", len(fb.tasks))
	}

	recMC := postJSONRPC(t, h, `{"jsonrpc":"2.0","id":"mc","method":"system.multicall","params":[[{"methodName":"aria2.addUri","params":[["https://example.com/m.bin"],{"disk-cache":"16M"}]}]]}`)
	if recMC.Code != http.StatusOK {
		t.Fatalf("multicall HTTP status = %d, want 200", recMC.Code)
	}
	var mcResp struct {
		Result []rpcError `json:"result"`
	}
	if err := jsonv2.Unmarshal(recMC.Body.Bytes(), &mcResp); err != nil || len(mcResp.Result) != 1 || mcResp.Result[0].Code != CodeAria2InvalidOption {
		t.Fatalf("multicall response = %s, want inner code %d", recMC.Body.String(), CodeAria2InvalidOption)
	}
	recBatch := postJSONRPC(t, h, `[{"jsonrpc":"2.0","id":"b1","method":"aria2.changeGlobalOption","params":[{"disk-cache":"0"}]}]`)
	if recBatch.Code != http.StatusOK {
		t.Fatalf("batch HTTP status = %d, want 200", recBatch.Code)
	}
	var batchResp []rpcErrorResponse
	if err := jsonv2.Unmarshal(recBatch.Body.Bytes(), &batchResp); err != nil || len(batchResp) != 1 || batchResp[0].Error.Code != CodeAria2InvalidOption {
		t.Fatalf("batch response = %s, want inner code %d", recBatch.Body.String(), CodeAria2InvalidOption)
	}
}

func TestServer_NilRuntimeOptionsStore_UnchangedBehavior(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{
		ReadOnlyGlobalOptions: map[string]string{"log-level": "info"},
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	if got := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", `[{"disk-cache":"0"}]`); got != "OK" {
		t.Fatalf("nil-store changeGlobalOption(disk-cache) = %q, want OK", got)
	}
	gopts := mustCallRPCOK[map[string]string](t, h, "aria2.getGlobalOption", `[]`)
	if gopts["disk-cache"] != "0" || gopts["log-level"] != "info" {
		t.Fatalf("nil-store getGlobalOption = disk-cache:%q log-level:%q", gopts["disk-cache"], gopts["log-level"])
	}
	gid := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/nil.bin"],{"on-download-complete":"/bin/ok.sh"}]`)
	topts := mustCallRPCOK[map[string]string](t, h, "aria2.getOption", `["`+gid+`"]`)
	if topts["on-download-complete"] != "/bin/ok.sh" {
		t.Fatalf("nil-store getOption lost passthrough key: %+v", topts)
	}
	rec := postJSONRPC(t, h, `{"jsonrpc":"2.0","id":"ro","method":"aria2.changeGlobalOption","params":[{"log-level":"debug"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("nil-store read-only key HTTP status = %d, want 400", rec.Code)
	}
	if _, rpcErr := decodeRPCError(t, rec.Body.Bytes()); rpcErr.Code != CodeAria2InvalidOption {
		t.Fatalf("nil-store read-only key code = %d, want %d", rpcErr.Code, CodeAria2InvalidOption)
	}
}
