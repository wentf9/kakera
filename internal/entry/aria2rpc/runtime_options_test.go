package aria2rpc

import (
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
	"go.uber.org/goleak"
)

func TestGlobalOptions_SnapshotMapsAll44KeysAndRedacts(t *testing.T) {
	diskBudget, err := option.NewByteSize(64 << 20)
	if err != nil {
		t.Fatalf("NewByteSize: %v", err)
	}
	seedTime, err := option.SeedTimeDuration(algebraic.FromStdDuration(90 * time.Minute))
	if err != nil {
		t.Fatalf("SeedTimeDuration: %v", err)
	}
	dl := option.DefaultGlobalOptions()
	dl.Header = []string{"Authorization: Bearer topsecret", "X-Safe: ok"}
	dl.Referer = "https://user:refpass@example.com/ref?token=tok1"
	dl.SeedTime = seedTime

	snap := compat.GlobalConfigSnapshot{
		Download:             dl,
		Dir:                  "/downloads",
		TempDir:              "/tmp/kakera",
		DiskBufferBudget:     diskBudget,
		AllProxy:             "http://alice:proxypass@proxy.example.com:8080",
		NoProxy:              []string{"localhost", "127.0.0.1"},
		LogLevel:             "warn",
		LogFile:              "/var/log/kakera.log",
		DNSServers:           []string{"1.1.1.1", "8.8.8.8"},
		DisableIPv6:          true,
		BTListenPort:         6881,
		BTEnableDHT:          true,
		BTEnablePEX:          true,
		BTEnableLPD:          false,
		BTPeerIDPrefix:       "-KK0100-",
		BTUserAgent:          "Kakera/1.0",
		OnDownloadStart:      "/hooks/start.sh",
		OnDownloadPause:      "/hooks/pause.sh",
		OnDownloadStop:       "/hooks/stop.sh",
		OnDownloadComplete:   "/hooks/done.sh",
		OnDownloadError:      "/hooks/err.sh",
		OnBTDownloadComplete: "/hooks/bt.sh",
	}

	got := MapGlobalConfigSnapshotToAria2(snap)
	if len(got) != 44 {
		t.Fatalf("MapGlobalConfigSnapshotToAria2 key count = %d, want 44: %v", len(got), got)
	}
	for _, secretVal := range []string{"proxypass", "topsecret", "refpass", "tok1"} {
		for k, v := range got {
			if strings.Contains(v, secretVal) {
				t.Fatalf("key %q leaked secret %q in %q", k, secretVal, v)
			}
		}
	}
	if got["all-proxy"] != "http://[REDACTED]@proxy.example.com:8080" {
		t.Fatalf("all-proxy = %q", got["all-proxy"])
	}
	if got["disk-cache"] != "67108864" || got["no-proxy"] != "localhost,127.0.0.1" ||
		got["async-dns-server"] != "1.1.1.1,8.8.8.8" || got["disable-ipv6"] != "true" ||
		got["seed-time"] != "90" || got["listen-port"] != "6881" {
		t.Fatalf("unexpected projected values: %+v", got)
	}

	snap.Download.SeedTime = option.SeedTimeUnlimited()
	gotUnlim := MapGlobalConfigSnapshotToAria2(snap)
	if _, hasSeedTime := gotUnlim["seed-time"]; hasSeedTime {
		t.Fatalf("SeedTimeUnlimited must omit seed-time, got %q", gotUnlim["seed-time"])
	}
}

func TestGlobalOptions_BuildPatchAll44Keys(t *testing.T) {
	all44 := map[string]any{
		"max-overall-download-limit": "2M",
		"max-overall-upload-limit":   "512K",
		"max-concurrent-downloads":   "8",
		"max-connection-per-server":  "16",
		"split":                      "12",
		"min-split-size":             "4M",
		"max-download-limit":         "1M",
		"max-upload-limit":           "256K",
		"header":                     "X-One: 1\nX-Two: 2",
		"user-agent":                 "Kakera/2.0",
		"referer":                    "https://example.com/",
		"seed-ratio":                 "1.5",
		"seed-time":                  "90",
		"max-tries":                  "3",
		"retry-wait":                 "10",
		"timeout":                    "45",
		"connect-timeout":            "15",
		"lowest-speed-limit":         "64K",
		"auto-file-renaming":         "false",
		"allow-overwrite":            "true",
		"continue":                   "true",
		"check-certificate":          "false",
		"bt-sequential":              "true",
		"dir":                        "/downloads",
		"temp-dir":                   "/tmp/kakera",
		"disk-cache":                 "64M",
		"all-proxy":                  "http://proxy.local:8080",
		"no-proxy":                   " localhost , , 127.0.0.1 ",
		"log-level":                  "  NOTICE  ",
		"log":                        " /tmp/kakera.log ",
		"async-dns-server":           " 1.1.1.1 , 8.8.8.8:53 ",
		"disable-ipv6":               "true",
		"listen-port":                "6881",
		"enable-dht":                 true,
		"enable-peer-exchange":       "false",
		"bt-enable-lpd":              false,
		"peer-id-prefix":             "-KK0100-",
		"peer-agent":                 "Kakera/1.0",
		"on-download-start":          " /h/start.sh ",
		"on-download-pause":          "",
		"on-download-stop":           "/h/stop.sh",
		"on-download-complete":       "/h/done.sh",
		"on-download-error":          "/h/err.sh",
		"on-bt-download-complete":    "/h/bt.sh",
	}
	patch, err := BuildGlobalConfigPatchFromAria2(all44)
	if err != nil {
		t.Fatalf("BuildGlobalConfigPatchFromAria2(all44): %v", err)
	}
	if patch.Len() != 44 {
		t.Fatalf("patch.Len() = %d, want 44 (keys=%v)", patch.Len(), patch.Keys())
	}

	assertPatchJSON(t, patch, "log.level", `"info"`)
	assertPatchJSON(t, patch, "log.file", `" /tmp/kakera.log "`)
	assertPatchJSON(t, patch, "network.ip_preference", `"ipv4_only"`)
	assertPatchJSON(t, patch, "network.dns_servers", `["1.1.1.1","8.8.8.8:53"]`)
	assertPatchJSON(t, patch, "proxy.no_proxy", `["localhost","127.0.0.1"]`)
	assertPatchJSON(t, patch, "proxy.all_proxy", `"http://proxy.local:8080"`)
	assertPatchJSON(t, patch, "storage.dir", `"/downloads"`)
	assertPatchJSON(t, patch, "storage.temp_dir", `"/tmp/kakera"`)
	assertPatchJSON(t, patch, "bt.listen_port", `6881`)
	assertPatchJSON(t, patch, "bt.enable_dht", `true`)
	assertPatchJSON(t, patch, "bt.enable_pex", `false`)
	assertPatchJSON(t, patch, "bt.enable_lpd", `false`)
	assertPatchJSON(t, patch, "bt.peer_id_prefix", `"-KK0100-"`)
	assertPatchJSON(t, patch, "bt.user_agent", `"Kakera/1.0"`)
	assertPatchJSON(t, patch, "hooks.on_download_start", `"/h/start.sh"`)
	assertPatchJSON(t, patch, "hooks.on_download_pause", `""`)
	assertPatchJSON(t, patch, "download.bt_sequential", `true`)

	autoIPv6, err := BuildGlobalConfigPatchFromAria2(map[string]any{"disable-ipv6": false})
	if err != nil {
		t.Fatalf("disable-ipv6=false: %v", err)
	}
	assertPatchJSON(t, autoIPv6, "network.ip_preference", `"auto"`)
}

func assertPatchJSON(t *testing.T, p compat.GlobalConfigPatch, key, wantRaw string) {
	t.Helper()
	raw, ok := p.Get(key)
	if !ok {
		t.Fatalf("patch missing key %q", key)
	}
	if string(raw) != wantRaw {
		t.Fatalf("patch[%q] = %s, want %s", key, string(raw), wantRaw)
	}
}

func TestGlobalOptions_InvalidValuesNeverLeakSecrets(t *testing.T) {
	over4096 := strings.Repeat("a", maxGlobalOptionValueLen+1)
	sentinel := "SECRET_SENTINEL_VALUE_999"

	cases := []struct {
		name string
		key  string
		in   any
	}{
		{"log_level_nil", "log-level", nil},
		{"log_level_unknown", "log-level", sentinel},
		{"log_level_ctrl_lf", "log-level", "info\n"},
		{"log_spaces_only", "log", "   "},
		{"log_ctrl_nul", "log", "/tmp/a\x00" + sentinel},
		{"no_proxy_ctrl_lf", "no-proxy", "localhost\n" + sentinel},
		{"no_proxy_too_long", "no-proxy", over4096},
		{"disk_cache_zero", "disk-cache", "0"},
		{"disk_cache_neg", "disk-cache", "-1M"},
		{"disk_cache_bad_unit", "disk-cache", "64MiB"},
		{"dns_double_comma", "async-dns-server", "1.1.1.1,,8.8.8.8"},
		{"dns_too_long", "async-dns-server", over4096},
		{"disable_ipv6_upper", "disable-ipv6", "TRUE"},
		{"listen_port_range", "listen-port", "6881-6999"},
		{"listen_port_over", "listen-port", 65536},
		{"peer_id_empty", "peer-id-prefix", ""},
		{"peer_id_21_bytes", "peer-id-prefix", strings.Repeat("p", 21)},
		{"peer_agent_257_bytes", "peer-agent", strings.Repeat("u", 257)},
		{"peer_agent_ctrl", "peer-agent", "Kakera\x00" + sentinel},
		{"hook_spaces", "on-download-stop", "   "},
		{"hook_ctrl_lf", "on-download-complete", "/bin/a.sh\n" + sentinel},
		{"dir_empty", "dir", "   "},
		{"dir_ctrl", "dir", "/tmp\n" + sentinel},
		{"all_proxy_direct_rejected", "all-proxy", "direct"},
		{"all_proxy_invalid", "all-proxy", "not-a-proxy://" + sentinel},
		{"split_zero", "split", "0"},
		{"min_split_too_small", "min-split-size", "1"},
		{"seed_ratio_neg", "seed-ratio", "-1"},
		{"seed_ratio_nan", "seed-ratio", math.NaN()},
		{"timeout_zero", "timeout", "0"},
		{"header_ctrl", "header", "X-Bad: 1\r\n" + sentinel},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := BuildGlobalConfigPatchFromAria2(map[string]any{tc.key: tc.in})
			if !errors.Is(err, engine.ErrInvalidOption) {
				t.Fatalf("BuildGlobalConfigPatchFromAria2(%q, %#v) err = %v, want engine.ErrInvalidOption", tc.key, tc.in, err)
			}
			if strings.Contains(err.Error(), sentinel) {
				t.Fatalf("BuildGlobalConfigPatchFromAria2(%q) error leaked raw value: %q", tc.key, err.Error())
			}
		})
	}
}

func TestGlobalOptions_HarmlessAriaNgUIKeysIgnoredAndUnknownRejected(t *testing.T) {
	defer goleak.VerifyNone(t)

	harmlessKeys := []string{
		"file-allocation", "enable-mmap", "no-file-allocation-limit", "force-save",
		"auto-save-interval", "save-session-interval", "allow-piece-length-change",
		"always-resume", "max-resume-failure-tries", "max-file-not-found",
		"realtime-chunk-checksum", "remove-control-file", "dry-run",
		"enable-http-keep-alive", "enable-http-pipelining", "reuse-uri",
		"remote-time", "conditional-get", "content-disposition-default-utf8",
		"parameterized-uri", "http-accept-gzip", "http-no-cache", "use-head",
		"follow-torrent", "follow-metalink", "metalink-enable-unique-protocol",
		"metalink-preferred-protocol", "metalink-language", "metalink-location",
		"metalink-os", "metalink-version", "pause-metadata", "bt-save-metadata",
		"bt-hash-check-seed", "bt-seed-unverified", "bt-detach-seed-only",
		"bt-remove-unselected-file", "bt-max-open-files", "bt-max-peers",
		"bt-request-peer-speed-limit", "bt-tracker-connect-timeout",
		"bt-tracker-interval", "bt-tracker-timeout", "bt-stop-timeout",
		"bt-require-crypto", "bt-min-crypto-level", "bt-force-encryption",
		"bt-enable-hook-after-hash-check", "bt-load-saved-metadata",
		"bt-metadata-only", "enable-dht6", "dht-listen-port", "summary-interval",
		"console-log-level", "enable-color", "human-readable",
		"show-console-readout", "truncate-console-readout", "stop-with-process",
	}
	if len(harmlessKeys) != 59 {
		t.Fatalf("expected 59 harmless AriaNg keys, got %d", len(harmlessKeys))
	}

	rawHarmless := make(map[string]any, len(harmlessKeys))
	for i, k := range harmlessKeys {
		switch i % 4 {
		case 0:
			rawHarmless[k] = "none"
		case 1:
			rawHarmless[k] = true
		case 2:
			rawHarmless[k] = 30
		default:
			rawHarmless[k] = 1.5
		}
	}
	patch, err := BuildGlobalConfigPatchFromAria2(rawHarmless)
	if err != nil {
		t.Fatalf("BuildGlobalConfigPatchFromAria2(all 59 harmless): %v", err)
	}
	if !patch.IsEmpty() {
		t.Fatalf("harmless AriaNg UI keys must not enter GlobalConfigPatch, got %v", patch.Keys())
	}

	for _, badVal := range []any{nil, map[string]any{"x": 1}, []any{"a"}, "bad\nline", math.NaN()} {
		if _, err := BuildGlobalConfigPatchFromAria2(map[string]any{"file-allocation": badVal}); !errors.Is(err, engine.ErrInvalidOption) {
			t.Fatalf("harmless key bad scalar %#v err = %v, want ErrInvalidOption", badVal, err)
		}
	}

	fb := newFakeBackend(t)
	bridge := newFakeConfigBridge()
	h, err := newHandlerWithBackend(Config{GlobalConfig: bridge}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	if got := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", `[{"file-allocation":"none","enable-mmap":"false"}]`); got != "OK" {
		t.Fatalf("harmless-only changeGlobalOption = %q", got)
	}
	if bridge.applyCalls != 0 {
		t.Fatalf("harmless-only patch invoked bridge %d times, want 0", bridge.applyCalls)
	}
	gopts := mustCallRPCOK[map[string]string](t, h, "aria2.getGlobalOption", `[]`)
	if _, echoed := gopts["file-allocation"]; echoed {
		t.Fatalf("harmless key echoed in getGlobalOption: %v", gopts)
	}

	if got := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", `[{"file-allocation":"none","split":"8"}]`); got != "OK" {
		t.Fatalf("mixed harmless+real changeGlobalOption = %q", got)
	}
	if bridge.applyCalls != 1 || !slices.Equal(bridge.lastPatch.Keys(), []string{"download.split"}) {
		t.Fatalf("mixed patch calls=%d keys=%v, want 1 [download.split]", bridge.applyCalls, bridge.lastPatch.Keys())
	}

	for _, rejectedKey := range []string{"unknown-option", "out", "select-file", "rpc-secret", "rpc-passwd", "all-proxy-passwd", "my-token", "rpc-listen-port"} {
		body := fmt.Sprintf(`{"jsonrpc":"2.0","id":"rej","method":"aria2.changeGlobalOption","params":[{%q:"val"}]}`, rejectedKey)
		assertRPCBadRequestCode(t, h, body, CodeAria2InvalidOption, "rejected "+rejectedKey)
	}
	if bridge.applyCalls != 1 {
		t.Fatalf("rejected keys invoked bridge: applyCalls=%d, want 1", bridge.applyCalls)
	}
}

func TestGlobalOptions_SingleTxCallerAuthedLoopbackDummyTokenAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	bridge := newFakeConfigBridge()
	h, err := newHandlerWithBackend(Config{
		Credentials:  compat.Credentials{Password: secret.New("top-sec")},
		GlobalConfig: bridge,
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	if got := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", `["token:top-sec",{"log-level":"debug","split":"10"}]`); got != "OK" {
		t.Fatalf("authed changeGlobalOption = %q", got)
	}
	if bridge.applyCalls != 1 || bridge.lastTemp || !bridge.lastAuthed {
		t.Fatalf("authed bridge state = (calls=%d, temp=%v, authed=%v), want (1, false, true)", bridge.applyCalls, bridge.lastTemp, bridge.lastAuthed)
	}
	if !slices.Equal(bridge.lastPatch.Keys(), []string{"download.split", "log.level"}) {
		t.Fatalf("single-tx patch keys = %v, want [download.split log.level]", bridge.lastPatch.Keys())
	}

	if err := h.UpdateCredentials(compat.Credentials{}); err != nil {
		t.Fatalf("UpdateCredentials(empty): %v", err)
	}
	if got := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", `[{"log-level":"warn"}]`); got != "OK" {
		t.Fatalf("unauthed changeGlobalOption = %q", got)
	}
	if bridge.lastAuthed {
		t.Fatal("callerAuthed = true on unauthenticated call")
	}

	if got := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption", `["token:dummy-foo",{"log-level":"error"}]`); got != "OK" {
		t.Fatalf("dummy-token no-auth changeGlobalOption = %q", got)
	}
	if bridge.lastAuthed {
		t.Fatal("dummy token:foo on no-auth loopback must propagate callerAuthed=false")
	}

	mcDummy := `{"jsonrpc":"2.0","id":"mc-dummy","method":"system.multicall",` +
		`"params":["token:dummy-bar",[{"methodName":"aria2.changeGlobalOption","params":[{"log-level":"debug"}]}]]}`
	mcRec := postJSONRPC(t, h, mcDummy)
	if mcRec.Code != http.StatusOK || !strings.Contains(mcRec.Body.String(), `[["OK"]]`) {
		t.Fatalf("multicall dummy-token = (%d, %s)", mcRec.Code, mcRec.Body.String())
	}
	if bridge.lastAuthed {
		t.Fatal("multicall dummy token on no-auth loopback must propagate callerAuthed=false")
	}

	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
	}{
		{"forbidden", compat.ErrConfigForbidden, CodeAria2Unauthorized},
		{"locked", compat.ErrConfigLocked, CodeAria2IllegalState},
		{"readonly", compat.ErrConfigReadOnly, CodeAria2InvalidOption},
		{"invalid", compat.ErrConfigInvalid, CodeAria2InvalidOption},
		{"invalid_path", compat.ErrConfigInvalidPath, CodeAria2InvalidPath},
		{"closed", compat.ErrConfigBridgeClosed, CodeAria2EngineClosed},
	} {
		bridge.applyErr = fmt.Errorf("%w: detail", tc.err)
		assertRPCBadRequestCode(t, h, `{"jsonrpc":"2.0","id":"be","method":"aria2.changeGlobalOption","params":[{"log-level":"info"}]}`, tc.wantCode, tc.name)
	}
	bridge.applyErr = nil

	nilBridgeHandler, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend(nil bridge): %v", err)
	}
	defer func() { _ = nilBridgeHandler.Shutdown(context.Background()) }()
	assertRPCBadRequestCode(t, nilBridgeHandler, `{"jsonrpc":"2.0","id":"nb1","method":"aria2.getGlobalOption"}`, CodeAria2EngineClosed, "nil bridge get")
	assertRPCBadRequestCode(t, nilBridgeHandler, `{"jsonrpc":"2.0","id":"nb2","method":"aria2.changeGlobalOption","params":[{"log-level":"info"}]}`, CodeAria2EngineClosed, "nil bridge change")
}

func TestGlobalOptions_TaskRPCsRejectGlobalAndHarmlessKeys(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	bridge := newFakeConfigBridge()
	h, err := newHandlerWithBackend(Config{GlobalConfig: bridge}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	gid := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/base.bin"]]`)
	torB64 := base64.StdEncoding.EncodeToString(mustValidMultiFileTorrentBytes("Suite", nil, 0, ""))

	for _, key := range []string{"log-level", "disk-cache", "listen-port", "on-download-complete", "file-allocation", "max-concurrent-downloads", "rpc-secret"} {
		payloads := []struct {
			op   string
			body string
		}{
			{"addUri", fmt.Sprintf(`{"jsonrpc":"2.0","id":"au","method":"aria2.addUri","params":[["https://example.com/x.bin"],{"pause":"true",%q:"val"}]}`, key)},
			{"addTorrent", fmt.Sprintf(`{"jsonrpc":"2.0","id":"at","method":"aria2.addTorrent","params":[%q,[],{"split":"4",%q:"val"}]}`, torB64, key)},
			{"changeOption", fmt.Sprintf(`{"jsonrpc":"2.0","id":"co","method":"aria2.changeOption","params":[%q,{"split":"4",%q:"val"}]}`, gid, key)},
		}
		for _, p := range payloads {
			assertRPCBadRequestCode(t, h, p.body, CodeAria2InvalidOption, p.op+"("+key+")")
		}
	}
	if bridge.applyCalls != 0 {
		t.Fatalf("task RPCs invoked bridge %d times, want 0", bridge.applyCalls)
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
