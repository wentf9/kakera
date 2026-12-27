package aria2rpc

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"go.uber.org/goleak"
)

func TestRPC_DynamicEnabledFeatures(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name        string
		protocols   []task.Protocol
		disableIPv6 bool
		want        []string
	}{
		{
			name:        "default_http_bt_ipv6",
			protocols:   []task.Protocol{task.ProtocolHTTP, task.ProtocolBitTorrent},
			disableIPv6: false,
			want:        []string{"Async DNS", "BitTorrent", "HTTPS", "IPv6", "Message Digest", "Metalink"},
		},
		{
			name:        "full_http_bt_sftp_ipv6",
			protocols:   []task.Protocol{task.ProtocolSFTP, task.ProtocolBitTorrent, task.ProtocolHTTP},
			disableIPv6: false,
			want:        []string{"Async DNS", "BitTorrent", "HTTPS", "IPv6", "Message Digest", "Metalink", "SFTP"},
		},
		{
			name:        "http_only_ipv4_only",
			protocols:   []task.Protocol{task.ProtocolHTTP},
			disableIPv6: true,
			want:        []string{"Async DNS", "HTTPS", "Message Digest", "Metalink"},
		},
		{
			name:        "http_only_ipv6",
			protocols:   []task.Protocol{task.ProtocolHTTP},
			disableIPv6: false,
			want:        []string{"Async DNS", "HTTPS", "IPv6", "Message Digest", "Metalink"},
		},
		{
			name:        "http_sftp_ipv4_only",
			protocols:   []task.Protocol{task.ProtocolHTTP, task.ProtocolSFTP},
			disableIPv6: true,
			want:        []string{"Async DNS", "HTTPS", "Message Digest", "Metalink", "SFTP"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fb := newFakeBackend(t)
			fb.protocols = tc.protocols
			srv, err := newServerWithBackend(Config{
				BuildVersion: "1.37.0-dyn",
				DisableIPv6:  tc.disableIPv6,
			}, fb)
			if err != nil {
				t.Fatalf("newServerWithBackend: %v", err)
			}
			defer func() { _ = srv.Shutdown(context.Background()) }()

			ver := mustCallRPCOK[VersionDTO](t, srv.Handler(), "aria2.getVersion", `[]`)
			if !slices.IsSorted(ver.EnabledFeatures) {
				t.Fatalf("enabledFeatures must be sorted: %v", ver.EnabledFeatures)
			}
			if slices.Contains(ver.EnabledFeatures, "GZip") {
				t.Fatalf("enabledFeatures must never advertise GZip: %v", ver.EnabledFeatures)
			}
			if !slices.Equal(ver.EnabledFeatures, tc.want) {
				t.Fatalf("enabledFeatures = %v, want %v", ver.EnabledFeatures, tc.want)
			}
		})
	}
}

func TestRPC_UploadLimitOptionsAndTorrentSelectFile(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	gopts := mustCallRPCOK[map[string]string](t, h, "aria2.getGlobalOption", `[]`)
	if gopts[option.KeyMaxOverallUploadLimit] != "0" || gopts[option.KeyMaxUploadLimit] != "0" {
		t.Fatalf("default global upload limits unexpected: overall=%q per-task=%q",
			gopts[option.KeyMaxOverallUploadLimit], gopts[option.KeyMaxUploadLimit])
	}

	if ok := mustCallRPCOK[string](t, h, "aria2.changeGlobalOption",
		`[{"max-overall-upload-limit":"512K","max-upload-limit":"128K"}]`); ok != "OK" {
		t.Fatalf("changeGlobalOption = %q", ok)
	}
	gopts = mustCallRPCOK[map[string]string](t, h, "aria2.getGlobalOption", `[]`)
	if gopts[option.KeyMaxOverallUploadLimit] != "524288" || gopts[option.KeyMaxUploadLimit] != "131072" {
		t.Fatalf("updated global upload limits unexpected: %+v", gopts)
	}

	multiBlob := mustValidMultiFileTorrentBytes("Suite", nil, 0, "")
	torB64 := base64.StdEncoding.EncodeToString(multiBlob)
	btGID := mustCallRPCOK[string](t, h, "aria2.addTorrent", `["`+torB64+`",[],{"pause":"true"}]`)

	topts := mustCallRPCOK[map[string]string](t, h, "aria2.getOption", `["`+btGID+`"]`)
	if topts[option.KeyMaxUploadLimit] != "131072" {
		t.Fatalf("task inherited max-upload-limit = %q, want 131072", topts[option.KeyMaxUploadLimit])
	}
	if _, leaked := topts[option.KeyMaxOverallUploadLimit]; leaked {
		t.Fatalf("getOption leaked global-only max-overall-upload-limit: %+v", topts)
	}

	if ok := mustCallRPCOK[string](t, h, "aria2.changeOption", `["`+btGID+`",{"max-upload-limit":"64K"}]`); ok != "OK" {
		t.Fatalf("changeOption(max-upload-limit) = %q", ok)
	}
	if topts = mustCallRPCOK[map[string]string](t, h, "aria2.getOption", `["`+btGID+`"]`); topts[option.KeyMaxUploadLimit] != "65536" {
		t.Fatalf("task overridden max-upload-limit = %q, want 65536", topts[option.KeyMaxUploadLimit])
	}

	rec := postJSONRPC(t, h, `{"jsonrpc":"2.0","id":"bad-ul","method":"aria2.changeOption","params":["`+btGID+`",{"max-overall-upload-limit":"1M"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("task-scoped max-overall-upload-limit HTTP status = %d, want 400", rec.Code)
	}
	if _, rpcErr := decodeRPCError(t, rec.Body.Bytes()); rpcErr.Code != CodeAria2InvalidOption {
		t.Fatalf("task-scoped max-overall-upload-limit error code = %d, want %d", rpcErr.Code, CodeAria2InvalidOption)
	}

	files := mustCallRPCOK[[]FileDTO](t, h, "aria2.getFiles", `["`+btGID+`"]`)
	if len(files) != 2 || files[0].Selected != "true" || files[1].Selected != "true" {
		t.Fatalf("initial torrent files = %+v", files)
	}
	if ok := mustCallRPCOK[string](t, h, "aria2.changeOption", `["`+btGID+`",{"select-file":"2"}]`); ok != "OK" {
		t.Fatalf("changeOption(select-file) = %q", ok)
	}
	filesAfter := mustCallRPCOK[[]FileDTO](t, h, "aria2.getFiles", `["`+btGID+`"]`)
	if len(filesAfter) != 2 || filesAfter[0].Selected != "false" || filesAfter[1].Selected != "true" {
		t.Fatalf("files after select-file=2 = %+v", filesAfter)
	}
}

func TestServer_ReadOnlyGlobalOptions(t *testing.T) {
	defer goleak.VerifyNone(t)

	assertReadOnlyGlobalOptionsValidAndIsolated(t)
	assertReadOnlyGlobalOptionsStaleDBDefense(t)
	assertReadOnlyGlobalOptionsFailClosedRejections(t)
}

func assertReadOnlyGlobalOptionsValidAndIsolated(t *testing.T) {
	t.Helper()
	fb := newFakeBackend(t)
	allEight := map[string]string{
		"listen-port":          "6881",
		"enable-dht":           "true",
		"enable-peer-exchange": "true",
		"bt-enable-lpd":        "false",
		"peer-id-prefix":       "-KK0100-",
		"peer-agent":           "Kakera/1.0",
		"no-proxy":             "localhost,127.0.0.1",
		"log-level":            "info",
	}
	srv, err := newServerWithBackend(Config{ReadOnlyGlobalOptions: allEight}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend(all 8 read-only keys): %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	allEight["log-level"] = "mutated"
	allEight["listen-port"] = "9999"

	gopts := mustCallRPCOK[map[string]string](t, h, "aria2.getGlobalOption", `[]`)
	wantEight := map[string]string{
		"listen-port":          "6881",
		"enable-dht":           "true",
		"enable-peer-exchange": "true",
		"bt-enable-lpd":        "false",
		"peer-id-prefix":       "-KK0100-",
		"peer-agent":           "Kakera/1.0",
		"no-proxy":             "localhost,127.0.0.1",
		"log-level":            "info",
	}
	for k, wantV := range wantEight {
		if gotV, ok := gopts[k]; !ok || gotV != wantV {
			t.Fatalf("getGlobalOption[%q] = (%q, %v), want (%q, true)", k, gotV, ok, wantV)
		}
	}

	gid := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/item.bin"]]`)
	topts := mustCallRPCOK[map[string]string](t, h, "aria2.getOption", `["`+gid+`"]`)
	for k := range wantEight {
		if v, leaked := topts[k]; leaked {
			t.Fatalf("getOption leaked read-only global option %q=%q", k, v)
		}
	}

	multiBlob := mustValidMultiFileTorrentBytes("Suite", nil, 0, "")
	torB64 := base64.StdEncoding.EncodeToString(multiBlob)
	for _, key := range option.ReadOnlyRuntimeKeys() {
		assertReadOnlyKeyMutationRejected(t, h, gid, torB64, key)
	}

	recMixed := postJSONRPC(t, h, `{"jsonrpc":"2.0","id":"ro-mixed","method":"aria2.changeGlobalOption","params":[{"max-download-limit":"64K","log-level":"debug"}]}`)
	if recMixed.Code != http.StatusBadRequest {
		t.Fatalf("mixed changeGlobalOption HTTP status = %d, want 400", recMixed.Code)
	}
	if _, rpcErr := decodeRPCError(t, recMixed.Body.Bytes()); rpcErr.Code != CodeAria2InvalidOption {
		t.Fatalf("mixed changeGlobalOption code = %d, want %d", rpcErr.Code, CodeAria2InvalidOption)
	}

	toptsAfter := mustCallRPCOK[map[string]string](t, h, "aria2.getOption", `["`+gid+`"]`)
	for _, k := range option.ReadOnlyRuntimeKeys() {
		if v, leaked := toptsAfter[k]; leaked {
			t.Fatalf("getOption leaked read-only key %q=%q after rejected mutations", k, v)
		}
	}
	goptsAfter := mustCallRPCOK[map[string]string](t, h, "aria2.getGlobalOption", `[]`)
	for k, wantV := range wantEight {
		if gotV := goptsAfter[k]; gotV != wantV {
			t.Fatalf("getGlobalOption[%q] after rejected mutations = %q, want %q", k, gotV, wantV)
		}
	}
	if goptsAfter[option.KeyMaxDownloadLimit] != "0" {
		t.Fatalf("atomic rejection failed: max-download-limit mutated to %q", goptsAfter[option.KeyMaxDownloadLimit])
	}
}

func assertReadOnlyKeyMutationRejected(t *testing.T, h http.Handler, gid, torB64, key string) {
	t.Helper()
	payloads := []struct {
		op   string
		body string
	}{
		{
			op:   "changeGlobalOption",
			body: fmt.Sprintf(`{"jsonrpc":"2.0","id":"ro-cg","method":"aria2.changeGlobalOption","params":[{%q:"override"}]}`, key),
		},
		{
			op:   "changeOption",
			body: fmt.Sprintf(`{"jsonrpc":"2.0","id":"ro-co","method":"aria2.changeOption","params":[%q,{%q:"override"}]}`, gid, key),
		},
		{
			op:   "addUri",
			body: fmt.Sprintf(`{"jsonrpc":"2.0","id":"ro-au","method":"aria2.addUri","params":[["https://example.com/ro.bin"],{%q:"override"}]}`, key),
		},
		{
			op:   "addTorrent",
			body: fmt.Sprintf(`{"jsonrpc":"2.0","id":"ro-at","method":"aria2.addTorrent","params":[%q,[],{%q:"override"}]}`, torB64, key),
		},
		{
			op:   "addMetalink",
			body: fmt.Sprintf(`{"jsonrpc":"2.0","id":"ro-am","method":"aria2.addMetalink","params":[%q,{%q:"override"}]}`, base64.StdEncoding.EncodeToString([]byte(sampleMetalinkV4Single)), key),
		},
	}
	for _, p := range payloads {
		rec := postJSONRPC(t, h, p.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s(%s): HTTP status = %d, want 400 (body=%s)", p.op, key, rec.Code, rec.Body.String())
		}
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != CodeAria2InvalidOption {
			t.Fatalf("%s(%s): RPC error code = %d, want %d (msg=%q)", p.op, key, rpcErr.Code, CodeAria2InvalidOption, rpcErr.Message)
		}
	}
}

type staleLegacyPassthroughBackend struct {
	*fakeBackend
	stale map[string]string
}

func (b *staleLegacyPassthroughBackend) GetEffectiveGlobalOptions(ctx context.Context) (engine.GlobalOptionsSnapshot, error) {
	snap, err := b.fakeBackend.GetEffectiveGlobalOptions(ctx)
	if err != nil {
		return snap, err
	}
	if snap.Defaults.LegacyPassthrough == nil {
		snap.Defaults.LegacyPassthrough = make(map[string]string, len(b.stale))
	}
	for k, v := range b.stale {
		snap.Defaults.LegacyPassthrough[k] = v
	}
	return snap, nil
}

func (b *staleLegacyPassthroughBackend) GetTaskOption(ctx context.Context, gid task.GID) (option.EffectiveTaskOptions, error) {
	eff, err := b.fakeBackend.GetTaskOption(ctx, gid)
	if err != nil {
		return eff, err
	}
	if eff.LegacyPassthrough == nil {
		eff.LegacyPassthrough = make(map[string]string, len(b.stale))
	}
	for k, v := range b.stale {
		eff.LegacyPassthrough[k] = v
	}
	return eff, nil
}

func assertReadOnlyGlobalOptionsStaleDBDefense(t *testing.T) {
	t.Helper()
	fb := &staleLegacyPassthroughBackend{
		fakeBackend: newFakeBackend(t),
		stale: map[string]string{
			"log-level":       "stale-debug",
			"no-proxy":        "stale.internal",
			"enable-dht":      "false",
			"file-allocation": "none",
		},
	}
	srv, err := newServerWithBackend(Config{
		ReadOnlyGlobalOptions: map[string]string{
			"log-level":  "info",
			"enable-dht": "true",
		},
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend(stale DB defense): %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	gopts := mustCallRPCOK[map[string]string](t, h, "aria2.getGlobalOption", `[]`)
	if gopts["log-level"] != "info" || gopts["enable-dht"] != "true" {
		t.Fatalf("stale DB shadowed ReadOnlyGlobalOptions: log-level=%q enable-dht=%q", gopts["log-level"], gopts["enable-dht"])
	}
	if v, leaked := gopts["no-proxy"]; leaked {
		t.Fatalf("stale DB no-proxy=%q leaked into getGlobalOption when absent from YAML", v)
	}
	if gopts["file-allocation"] != "none" {
		t.Fatalf("legitimate passthrough key lost: %+v", gopts)
	}

	merged := map[string]string{"log-level": "stale-debug", "other": "keep"}
	mergeReadOnlyGlobalOptions(merged, map[string]string{"log-level": "warn", "listen-port": "6881"})
	if merged["log-level"] != "warn" || merged["listen-port"] != "6881" || merged["other"] != "keep" {
		t.Fatalf("mergeReadOnlyGlobalOptions failed to override stale key: %+v", merged)
	}

	gid := mustCallRPCOK[string](t, h, "aria2.addUri", `[["https://example.com/stale-db.bin"]]`)
	topts := mustCallRPCOK[map[string]string](t, h, "aria2.getOption", `["`+gid+`"]`)
	for _, k := range option.ReadOnlyRuntimeKeys() {
		if v, leaked := topts[k]; leaked {
			t.Fatalf("getOption leaked stale DB read-only key %q=%q", k, v)
		}
	}
	if topts["file-allocation"] != "none" {
		t.Fatalf("getOption lost legitimate passthrough key: %+v", topts)
	}
}

func assertReadOnlyGlobalOptionsFailClosedRejections(t *testing.T) {
	t.Helper()
	fb := newFakeBackend(t)

	badConfigs := []struct {
		name string
		opts map[string]string
	}{
		{"unknown_key", map[string]string{"metalink-language": "en"}},
		{"uppercase_key", map[string]string{"LOG-LEVEL": "info"}},
		{"padded_key", map[string]string{" listen-port ": "6881"}},
		{"credential_rpc_secret", map[string]string{"rpc-secret": "topsecret"}},
		{"credential_passwd", map[string]string{"all-proxy-passwd": "pw"}},
		{"credential_token", map[string]string{"auth-token": "tok"}},
		{"credential_key", map[string]string{"api-key": "k"}},
		{"first_class_dir", map[string]string{"dir": "/downloads"}},
		{"first_class_split", map[string]string{"split": "16"}},
		{"first_class_upload_limit", map[string]string{"max-upload-limit": "0"}},
		{"first_class_overall_upload", map[string]string{"max-overall-upload-limit": "0"}},
		{"control_nul_value", map[string]string{"log-level": "info\x00evil"}},
		{"control_cr_value", map[string]string{"peer-agent": "Kakera\r1.0"}},
		{"control_lf_value", map[string]string{"no-proxy": "localhost\nevil"}},
		{"control_lf_key", map[string]string{"log-level\n": "info"}},
		{"control_esc_value", map[string]string{"peer-agent": "Kakera\x1b[31m"}},
		{"control_bel_value", map[string]string{"log-level": "info\x07"}},
		{"control_tab_value", map[string]string{"no-proxy": "localhost\t127.0.0.1"}},
		{"control_del_value", map[string]string{"peer-id-prefix": "-KK01\x7f-"}},
		{"control_us_value", map[string]string{"peer-agent": "Kakera\x1f1.0"}},
		{"control_esc_key", map[string]string{"log-level\x1b": "info"}},
		{"control_tab_key", map[string]string{"\tlog-level": "info"}},
		{"control_del_key", map[string]string{"log-level\x7f": "info"}},
		{"value_exceeds_4096", map[string]string{"no-proxy": strings.Repeat("a", MaxReadOnlyGlobalOptionValueLen+1)}},
	}
	for _, tc := range badConfigs {
		if _, err := newServerWithBackend(Config{ReadOnlyGlobalOptions: tc.opts}, fb); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%s: newServerWithBackend = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	exactSrv, err := newServerWithBackend(Config{
		ReadOnlyGlobalOptions: map[string]string{"no-proxy": strings.Repeat("a", MaxReadOnlyGlobalOptionValueLen)},
	}, fb)
	if err != nil {
		t.Fatalf("exact %d-byte ReadOnlyGlobalOptions value rejected: %v", MaxReadOnlyGlobalOptionValueLen, err)
	}
	_ = exactSrv.Shutdown(context.Background())

	certPEM, keyBox, _ := mustSelfSignedTLSPEM(t)
	if _, err := newServerWithBackend(Config{
		TLSCertPEM:            certPEM,
		TLSKeyPEM:             keyBox,
		ReadOnlyGlobalOptions: map[string]string{"rpc-secret": "nope"},
	}, fb); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("failed ReadOnlyGlobalOptions with TLSKeyPEM = %v, want ErrInvalidConfig", err)
	}
}
