package main

import (
	"bytes"
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/qbittorrent"
	"github.com/wentf9/kakera/internal/entry/transmission"
	"github.com/wentf9/kakera/internal/host/config"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
)

func basicAuthHeader(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

func qbLogin(t *testing.T, client *http.Client, baseURL, user, pass string) (int, *http.Cookie, string) {
	t.Helper()
	form := url.Values{"username": {user}, "password": {pass}}.Encode()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/api/v2/auth/login", strings.NewReader(form))
	if err != nil {
		t.Fatalf("NewRequest(qbLogin): %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("qbLogin: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	var sid *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "SID" {
			sid = c
		}
	}
	return resp.StatusCode, sid, strings.TrimSpace(buf.String())
}

func trHandshakeAndCall(
	t *testing.T, client *http.Client, rpcURL, user, pass, sessionID, method string, args any,
) (int, string, map[string]any) {
	t.Helper()
	payload, err := jsonv2.Marshal(map[string]any{"method": method, "arguments": args})
	if err != nil {
		t.Fatalf("marshal tr rpc: %v", err)
	}
	headers := map[string]string{"Content-Type": "application/json"}
	if user != "" || pass != "" {
		headers["Authorization"] = basicAuthHeader(user, pass)
	}
	if sessionID != "" {
		headers[transmission.SessionIDHeader] = sessionID
	}
	status, respHdr, body := doEntryHTTP(t, client, http.MethodPost, rpcURL, headers, string(payload))
	gotSID := respHdr.Get(transmission.SessionIDHeader)
	if status != http.StatusOK {
		return status, gotSID, nil
	}
	var out map[string]any
	if err := jsonv2.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal tr response %q: %v", body, err)
	}
	return status, gotSID, out
}

func applyCompatPatch(t *testing.T, r *configReloader, rawPatch map[string]any) ReloadReport {
	t.Helper()
	rep, err := r.ApplyPatch(context.Background(), makeSparse(t, rawPatch), false, true)
	if err != nil {
		t.Fatalf("ApplyPatch(%v): %v", rawPatch, err)
	}
	if rep.AfterResponseFlush != nil {
		rep.AfterResponseFlush()
	}
	return rep
}

func TestCompatWiring_DisabledByDefaultAndStartupEnabled(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	t.Run("disabled-by-default", assertCompatDisabledByDefault)
	t.Run("startup-enabled-independent-credentials-and-free-space", assertCompatStartupEnabled)
}

func assertCompatDisabledByDefault(t *testing.T) {
	yamlCfg := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: default-sec
api:
  enabled: true
webui:
  enabled: false
bt:
  enabled: false
`
	f := startEntryDaemon(t, yamlCfg, nil, true)
	if f.daemon.aria2Enabled || f.daemon.qbEnabled || f.daemon.trEnabled {
		t.Fatalf("default compat flags = (aria2=%v, qb=%v, tr=%v), want all false",
			f.daemon.aria2Enabled, f.daemon.qbEnabled, f.daemon.trEnabled)
	}
	base := "http://" + f.daemon.addr
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodPost, base+"/jsonrpc", nil, `{}`); st != http.StatusNotFound {
		t.Fatalf("disabled aria2 /jsonrpc = %d, want 404", st)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/api/v2/app/version", nil, ""); st != http.StatusNotFound {
		t.Fatalf("disabled qB /api/v2/app/version = %d, want 404", st)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodPost, base+"/transmission/rpc", nil, `{}`); st != http.StatusNotFound {
		t.Fatalf("disabled TR /transmission/rpc = %d, want 404", st)
	}
}

func assertCompatStartupEnabled(t *testing.T) {
	yamlCfg := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: server-secret-42
api:
  enabled: false
webui:
  enabled: false
bt:
  enabled: false
compat:
  aria2:
    enabled: true
    secret: aria2-secret-42
  qbittorrent:
    enabled: true
    username: admin
    password: qb-password-42
  transmission:
    enabled: true
    username: admin
    password: tr-password-42
`
	f := startEntryDaemon(t, yamlCfg, nil, true)
	if !f.daemon.aria2Enabled || !f.daemon.qbEnabled || !f.daemon.trEnabled {
		t.Fatalf("startup compat flags = (aria2=%v, qb=%v, tr=%v), want all true",
			f.daemon.aria2Enabled, f.daemon.qbEnabled, f.daemon.trEnabled)
	}
	base := "http://" + f.daemon.addr
	assertStartupAria2Endpoints(t, f, base)
	assertStartupQBEndpoints(t, f, base)
	assertStartupTREndpoints(t, f, base)
}

func assertStartupAria2Endpoints(t *testing.T, f *entryDaemonFixture, base string) {
	t.Helper()
	if code, out := callEntryJSONRPC(t, f.client, base, "aria2.getVersion"); code != http.StatusBadRequest || out["error"] == nil {
		t.Fatalf("unauth aria2 = (%d, %v), want error", code, out)
	}
	if code, out := callEntryJSONRPC(t, f.client, base, "aria2.getVersion", "token:server-secret-42"); code != http.StatusBadRequest || out["error"] == nil {
		t.Fatalf("aria2 must reject server.secret (no fallback) = (%d, %v)", code, out)
	}
	if code, out := callEntryJSONRPC(t, f.client, base, "aria2.getVersion", "token:aria2-secret-42"); code != http.StatusOK || out["error"] != nil {
		t.Fatalf("authed aria2 = (%d, %v), want 200", code, out)
	}
}

func assertStartupQBEndpoints(t *testing.T, f *entryDaemonFixture, base string) {
	t.Helper()
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/api/v2/app/version", nil, ""); st != http.StatusForbidden {
		t.Fatalf("unauth qB /api/v2/app/version = %d, want 403", st)
	}
	if st, sid, body := qbLogin(t, f.client, base, "admin", "server-secret-42"); st != http.StatusOK || sid != nil || body != "Fails." {
		t.Fatalf("qB must reject server.secret (no fallback) = (%d, %v, %q), want (200, nil, Fails.)", st, sid, body)
	}
	st, sid, body := qbLogin(t, f.client, base, "admin", "qb-password-42")
	if st != http.StatusOK || sid == nil || sid.Value == "" || body != "Ok." || sid.Path != "/api/v2/" {
		t.Fatalf("good qB login = (%d, %+v, %q), want (200, SID Path=/api/v2/, Ok.)", st, sid, body)
	}
	if st, _, ver := doEntryHTTP(t, f.client, http.MethodGet, base+"/api/v2/app/version", map[string]string{"Cookie": "SID=" + sid.Value}, ""); st != http.StatusOK || ver == "" {
		t.Fatalf("authed qB /api/v2/app/version = (%d, %q), want 200", st, ver)
	}
}

func assertStartupTREndpoints(t *testing.T, f *entryDaemonFixture, base string) {
	t.Helper()
	trURL := base + "/transmission/rpc"
	if st, _, _ := trHandshakeAndCall(t, f.client, trURL, "", "", "", "session-get", nil); st != http.StatusUnauthorized {
		t.Fatalf("unauth TR = %d, want 401", st)
	}
	if st, _, _ := trHandshakeAndCall(t, f.client, trURL, "admin", "server-secret-42", "", "session-get", nil); st != http.StatusUnauthorized {
		t.Fatalf("TR must reject server.secret (no fallback) = %d, want 401", st)
	}
	st, trSID, _ := trHandshakeAndCall(t, f.client, trURL, "admin", "tr-password-42", "", "session-get", nil)
	if st != http.StatusConflict || len(trSID) != 48 {
		t.Fatalf("TR handshake = (%d, len=%d), want (409, len=48)", st, len(trSID))
	}
	st, _, resp := trHandshakeAndCall(t, f.client, trURL, "admin", "tr-password-42", trSID, "session-get", nil)
	if st != http.StatusOK || resp["result"] != "success" {
		t.Fatalf("TR session-get = (%d, %v), want 200 success", st, resp)
	}
	args, _ := resp["arguments"].(map[string]any)
	if args["version"] != transmission.DefaultBuildVersion {
		t.Fatalf("TR version = %v, want %q", args["version"], transmission.DefaultBuildVersion)
	}
	dlDir := filepath.Join(f.dir, "downloads")
	st, _, fsResp := trHandshakeAndCall(t, f.client, trURL, "admin", "tr-password-42", trSID, "free-space", map[string]any{"path": dlDir})
	if st != http.StatusOK || fsResp["result"] != "success" {
		t.Fatalf("TR free-space(%s) = (%d, %v), want 200 success", dlDir, st, fsResp)
	}
	fsArgs, _ := fsResp["arguments"].(map[string]any)
	if sz, ok := fsArgs["size-bytes"].(float64); !ok || sz <= 0 {
		t.Fatalf("TR free-space size-bytes = %v, want > 0", fsArgs["size-bytes"])
	}
	missingDir := filepath.Join(f.dir, "does-not-exist-dir")
	st, _, missResp := trHandshakeAndCall(t, f.client, trURL, "admin", "tr-password-42", trSID, "free-space", map[string]any{"path": missingDir})
	if st != http.StatusOK || !strings.HasPrefix(missResp["result"].(string), "not found") {
		t.Fatalf("TR free-space(missing) = (%d, %v), want not found result", st, missResp)
	}
}

func TestCompatHotReload_TogglePrefixPasswordAndIndependentSecrets(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	initialYAML := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: init-sec
api:
  enabled: true
webui:
  enabled: false
bt:
  enabled: false
`
	f := startEntryDaemon(t, initialYAML, nil, true)
	r := f.daemon.reloader
	base := "http://" + f.daemon.addr

	qbSID, trSID := assertCompatHotEnableAndPrefixSwitch(t, f, r, base)
	qbSID2, trSID2 := assertCompatPasswordRotation(t, f, r, base, qbSID, trSID)
	assertCompatIndependentOfServerSecret(t, f, r, base, qbSID2, trSID2)
	assertCompatHotDisableAndDrain(t, f, r, base, trSID2)
}

func assertCompatHotEnableAndPrefixSwitch(t *testing.T, f *entryDaemonFixture, r *configReloader, base string) (*http.Cookie, string) {
	t.Helper()
	applyCompatPatch(t, r, map[string]any{
		"compat.aria2.enabled":            true,
		"compat.aria2.path_prefix":        "/a1",
		"compat.aria2.secret":             "a2pass1",
		"compat.qbittorrent.enabled":      true,
		"compat.qbittorrent.path_prefix":  "/qb",
		"compat.qbittorrent.username":     "qbuser",
		"compat.qbittorrent.password":     "qbpass1",
		"compat.transmission.enabled":     true,
		"compat.transmission.path_prefix": "/tr",
		"compat.transmission.username":    "truser",
		"compat.transmission.password":    "trpass1",
	})
	if code, out := callEntryJSONRPCAt(t, f.client, base+"/a1/jsonrpc", "aria2.getVersion", "token:a2pass1"); code != http.StatusOK || out["error"] != nil {
		t.Fatalf("prefixed aria2 getVersion = (%d, %v)", code, out)
	}
	st, qbSID, body := qbLogin(t, f.client, base+"/qb", "qbuser", "qbpass1")
	if st != http.StatusOK || qbSID == nil || body != "Ok." || qbSID.Path != "/qb/" {
		t.Fatalf("prefixed qB login = (%d, %+v, %q), want (200, Path=/qb/, Ok.)", st, qbSID, body)
	}
	st, trSID, _ := trHandshakeAndCall(t, f.client, base+"/tr/transmission/rpc", "truser", "trpass1", "", "session-get", nil)
	if st != http.StatusConflict || len(trSID) != 48 {
		t.Fatalf("prefixed TR handshake = (%d, len=%d), want (409, 48)", st, len(trSID))
	}
	if st, _, resp := trHandshakeAndCall(t, f.client, base+"/tr/transmission/rpc", "truser", "trpass1", trSID, "session-get", nil); st != http.StatusOK || resp["result"] != "success" {
		t.Fatalf("prefixed TR session-get = (%d, %v)", st, resp)
	}

	applyCompatPatch(t, r, map[string]any{
		"compat.aria2.path_prefix":        "/a2",
		"compat.qbittorrent.path_prefix":  "/qb2",
		"compat.transmission.path_prefix": "/tr2",
	})
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodPost, base+"/a1/jsonrpc", nil, `{}`); st != http.StatusNotFound {
		t.Fatalf("old aria2 prefix = %d, want 404", st)
	}
	if code, out := callEntryJSONRPCAt(t, f.client, base+"/a2/jsonrpc", "aria2.getVersion", "token:a2pass1"); code != http.StatusOK || out["error"] != nil {
		t.Fatalf("new aria2 prefix = (%d, %v)", code, out)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/qb/api/v2/app/version", map[string]string{"Cookie": "SID=" + qbSID.Value}, ""); st != http.StatusNotFound {
		t.Fatalf("old qB prefix = %d, want 404", st)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/qb2/api/v2/app/version", map[string]string{"Cookie": "SID=" + qbSID.Value}, ""); st != http.StatusOK {
		t.Fatalf("new qB prefix with existing SID = %d, want 200", st)
	}
	if st, newPrefixSID, _ := qbLogin(t, f.client, base+"/qb2", "qbuser", "qbpass1"); st != http.StatusOK || newPrefixSID == nil || newPrefixSID.Path != "/qb2/" {
		t.Fatalf("new qB prefix login cookie = (%d, %+v), want Path=/qb2/", st, newPrefixSID)
	}
	if st, _, _ := trHandshakeAndCall(t, f.client, base+"/tr/transmission/rpc", "truser", "trpass1", trSID, "session-get", nil); st != http.StatusNotFound {
		t.Fatalf("old TR prefix = %d, want 404", st)
	}
	if st, _, resp := trHandshakeAndCall(t, f.client, base+"/tr2/transmission/rpc", "truser", "trpass1", trSID, "session-get", nil); st != http.StatusOK || resp["result"] != "success" {
		t.Fatalf("new TR prefix with existing session = (%d, %v), want 200 success", st, resp)
	}
	return qbSID, trSID
}

func assertCompatPasswordRotation(t *testing.T, f *entryDaemonFixture, r *configReloader, base string, qbSID *http.Cookie, trSID string) (*http.Cookie, string) {
	t.Helper()
	applyCompatPatch(t, r, map[string]any{
		"compat.aria2.secret":          "a2pass2",
		"compat.qbittorrent.password":  "qbpass2",
		"compat.transmission.password": "trpass2",
	})
	if code, out := callEntryJSONRPCAt(t, f.client, base+"/a2/jsonrpc", "aria2.getVersion", "token:a2pass1"); code != http.StatusBadRequest || out["error"] == nil {
		t.Fatalf("stale aria2 secret after rotation = (%d, %v), want error", code, out)
	}
	if code, out := callEntryJSONRPCAt(t, f.client, base+"/a2/jsonrpc", "aria2.getVersion", "token:a2pass2"); code != http.StatusOK || out["error"] != nil {
		t.Fatalf("new aria2 secret after rotation = (%d, %v), want 200", code, out)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/qb2/api/v2/app/version", map[string]string{"Cookie": "SID=" + qbSID.Value}, ""); st != http.StatusForbidden {
		t.Fatalf("stale qB SID after password rotation = %d, want 403", st)
	}
	st, qbSID2, _ := qbLogin(t, f.client, base+"/qb2", "qbuser", "qbpass2")
	if st != http.StatusOK || qbSID2 == nil {
		t.Fatalf("qB re-login with qbpass2 = (%d, %v)", st, qbSID2)
	}
	if st, _, _ := trHandshakeAndCall(t, f.client, base+"/tr2/transmission/rpc", "truser", "trpass1", trSID, "session-get", nil); st != http.StatusUnauthorized {
		t.Fatalf("TR old password after rotation = %d, want 401", st)
	}
	st, trSID2, _ := trHandshakeAndCall(t, f.client, base+"/tr2/transmission/rpc", "truser", "trpass2", trSID, "session-get", nil)
	if st != http.StatusConflict || trSID2 == "" || trSID2 == trSID {
		t.Fatalf("TR stale session after password rotation = (%d, %q vs old %q), want 409 rotated", st, trSID2, trSID)
	}
	return qbSID2, trSID2
}

func assertCompatIndependentOfServerSecret(t *testing.T, f *entryDaemonFixture, r *configReloader, base string, qbSID2 *http.Cookie, trSID2 string) {
	t.Helper()
	// Rotating server.secret must not invalidate independent compat credentials or sessions.
	applyCompatPatch(t, r, map[string]any{"server.secret": "rotated-server-sec"})
	if code, out := callEntryJSONRPCAt(t, f.client, base+"/a2/jsonrpc", "aria2.getVersion", "token:a2pass2"); code != http.StatusOK || out["error"] != nil {
		t.Fatalf("aria2 after server.secret rotation = (%d, %v), want 200", code, out)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/qb2/api/v2/app/version", map[string]string{"Cookie": "SID=" + qbSID2.Value}, ""); st != http.StatusOK {
		t.Fatalf("qB SID after server.secret rotation = %d, want 200", st)
	}
	if st, _, resp := trHandshakeAndCall(t, f.client, base+"/tr2/transmission/rpc", "truser", "trpass2", trSID2, "session-get", nil); st != http.StatusOK || resp["result"] != "success" {
		t.Fatalf("TR session after server.secret rotation = (%d, %v), want 200 success", st, resp)
	}

	// Hot-switch all 3 adapters from custom prefixes back to unprefixed "" (root standard paths) and verify zero conflict.
	applyCompatPatch(t, r, map[string]any{
		"compat.aria2.path_prefix":        "",
		"compat.qbittorrent.path_prefix":  "",
		"compat.transmission.path_prefix": "",
	})
	if code, out := callEntryJSONRPCAt(t, f.client, base+"/jsonrpc", "aria2.getVersion", "token:a2pass2"); code != http.StatusOK || out["error"] != nil {
		t.Fatalf("unprefixed aria2 after reset = (%d, %v), want 200", code, out)
	}
	if st, rootSID, _ := qbLogin(t, f.client, base, "qbuser", "qbpass2"); st != http.StatusOK || rootSID == nil || rootSID.Path != "/api/v2/" {
		t.Fatalf("unprefixed qB login after reset = (%d, %+v), want Path=/api/v2/", st, rootSID)
	}
	if st, _, resp := trHandshakeAndCall(t, f.client, base+"/transmission/rpc", "truser", "trpass2", trSID2, "session-get", nil); st != http.StatusOK || resp["result"] != "success" {
		t.Fatalf("unprefixed TR after reset = (%d, %v), want 200 success", st, resp)
	}
	// Restore custom prefixes before hot-disable assertions.
	applyCompatPatch(t, r, map[string]any{
		"compat.aria2.path_prefix":        "/a2",
		"compat.qbittorrent.path_prefix":  "/qb2",
		"compat.transmission.path_prefix": "/tr2",
	})
}

func assertCompatHotDisableAndDrain(t *testing.T, f *entryDaemonFixture, r *configReloader, base, trSID string) {
	t.Helper()
	applyCompatPatch(t, r, map[string]any{
		"compat.aria2.enabled":        false,
		"compat.qbittorrent.enabled":  false,
		"compat.transmission.enabled": false,
	})
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodPost, base+"/a2/jsonrpc", nil, `{}`); st != http.StatusNotFound {
		t.Fatalf("disabled aria2 path = %d, want 404", st)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/qb2/api/v2/app/version", nil, ""); st != http.StatusNotFound {
		t.Fatalf("disabled qB path = %d, want 404", st)
	}
	if st, _, _ := trHandshakeAndCall(t, f.client, base+"/tr2/transmission/rpc", "truser", "trpass2", trSID, "session-get", nil); st != http.StatusNotFound {
		t.Fatalf("disabled TR path = %d, want 404", st)
	}
	waitUntil(t, 2*time.Second, "retired compat handlers drained", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.compat.retired) == 0 &&
			r.compat.deps.aria2Handler == nil &&
			r.compat.deps.qbHandler == nil &&
			r.compat.deps.trHandler == nil
	})
}

func TestCompatFailClosedNonLoopbackAndAuthWeakened(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	prev := config.DefaultConfig()
	prev.Compat.Aria2.Enabled = true
	prev.Compat.Aria2.Secret = secret.New("a-sec")
	prev.Compat.QBittorrent.Enabled = true
	prev.Compat.QBittorrent.Password = secret.New("q-pass")
	prev.Compat.Transmission.Enabled = true
	prev.Compat.Transmission.Password = secret.New("t-pass")

	if compatAuthWeakened(prev, prev) {
		t.Fatal("identical authed compat config must not report auth weakened")
	}
	for _, tc := range []struct {
		name string
		mut  func(*config.Config)
	}{
		{"clear-aria2-secret", func(c *config.Config) { c.Compat.Aria2.Secret = secret.None() }},
		{"clear-qb-password", func(c *config.Config) { c.Compat.QBittorrent.Password = secret.None() }},
		{"clear-tr-password", func(c *config.Config) { c.Compat.Transmission.Password = secret.None() }},
	} {
		next := cloneConfig(prev)
		tc.mut(&next)
		if !compatAuthWeakened(prev, &next) {
			t.Errorf("%s: expected compatAuthWeakened=true", tc.name)
		}
	}

	// Non-loopback hot reload with unauthenticated compat plugin must fail closed even when server.secret is set.
	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: server-sec
api:
  enabled: true
bt:
  enabled: false
`, nil, true)
	r := f.daemon.reloader
	for _, patch := range []map[string]any{
		{"server.listen_addr": "0.0.0.0", "compat.aria2.enabled": true},
		{"server.listen_addr": "0.0.0.0", "compat.qbittorrent.enabled": true},
		{"server.listen_addr": "0.0.0.0", "compat.transmission.enabled": true},
	} {
		if _, err := r.ApplyPatch(context.Background(), makeSparse(t, patch), false, true); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("non-loopback unauthed patch %v err = %v, want ErrInvalidConfig", patch, err)
		}
	}
	if r.Snapshot().Config.Server.ListenAddr != "127.0.0.1" {
		t.Fatalf("ListenAddr mutated after fail-closed rejection: %q", r.Snapshot().Config.Server.ListenAddr)
	}
}

func TestCompatAdapterCallbacks_FetcherDiskSpaceBTInfoAndShutdown(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	var gotCookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok.torrent":
			gotCookie = r.Header.Get("Cookie")
			_, _ = w.Write([]byte("d4:infod4:name4:teste"))
		case "/notfound.torrent":
			w.WriteHeader(http.StatusNotFound)
		case "/busy.torrent":
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	fetchFn := buildCompatTorrentFetcher(fetcher)
	data, err := fetchFn(context.Background(), srv.URL+"/ok.torrent", "uid=123; pass=abc")
	if err != nil || string(data) != "d4:infod4:name4:teste" || gotCookie != "uid=123; pass=abc" {
		t.Fatalf("fetchFn ok = (%q, %v, cookie=%q)", string(data), err, gotCookie)
	}
	if _, err := fetchFn(context.Background(), srv.URL+"/notfound.torrent", ""); !errors.Is(err, engine.ErrRemoteFatal) {
		t.Fatalf("fetchFn 404 err = %v, want ErrRemoteFatal", err)
	}
	if _, err := fetchFn(context.Background(), srv.URL+"/busy.torrent", ""); !errors.Is(err, engine.ErrRemoteTransient) {
		t.Fatalf("fetchFn 503 err = %v, want ErrRemoteTransient", err)
	}
	if _, err := fetchFn(context.Background(), "ftp://example.com/a.torrent", ""); !errors.Is(err, engine.ErrInvalidURI) {
		t.Fatalf("fetchFn ftp err = %v, want ErrInvalidURI", err)
	}
	if err := fetcher.Close(); err != nil {
		t.Fatalf("fetcher.Close: %v", err)
	}
	if _, err := fetchFn(context.Background(), srv.URL+"/ok.torrent", ""); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("fetchFn closed err = %v, want ErrEngineClosed", err)
	}

	sfs := osfs.NewScopedFS()
	diskFn := buildCompatDiskSpaceFunc(sfs)
	if avail, err := diskFn(context.Background(), t.TempDir()); err != nil || avail == 0 {
		t.Fatalf("diskFn(TempDir) = (%d, %v), want >0", avail, err)
	}
	if _, err := diskFn(context.Background(), "relative/path"); !errors.Is(err, engine.ErrInvalidPath) {
		t.Fatalf("diskFn(relative) = %v, want ErrInvalidPath", err)
	}
	if _, err := diskFn(context.Background(), filepath.Join(t.TempDir(), "missing")); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("diskFn(missing) = %v, want ErrNotFound", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := diskFn(canceledCtx, t.TempDir()); !errors.Is(err, context.Canceled) {
		t.Fatalf("diskFn(canceled) = %v, want context.Canceled", err)
	}

	if info := buildCompatBTRuntimeInfoFunc(nil)(); info.ListenPort != 0 || info.EnableDHT || info.EnablePEX || info.EnableLPD {
		t.Fatalf("nil btWrapper info = %+v, want zero", info)
	}
	if err := shutdownTrackedCompatHandlers(context.Background(), &reloaderSlot{}, (*aria2rpc.Handler)(nil), (*qbittorrent.Handler)(nil), (*transmission.Handler)(nil)); err != nil {
		t.Fatalf("shutdownTrackedCompatHandlers(nil) = %v", err)
	}
}

func TestBuildCompatDiskSpaceFunc_ErrorMappings(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	mappings := compatDiskSpaceErrMappings()
	for _, tc := range []struct {
		name string
		in   error
		want error
	}{
		{"path_escape", ports.ErrPathEscape, engine.ErrInvalidPath},
		{"wrapped_path_escape", fmt.Errorf("stat symlink: %w", ports.ErrPathEscape), engine.ErrInvalidPath},
		{"permission_denied", fs.ErrPermission, engine.ErrPermissionDenied},
		{"wrapped_permission_denied", fmt.Errorf("open root: %w", fs.ErrPermission), engine.ErrPermissionDenied},
		{"read_only", ports.ErrReadOnly, engine.ErrPermissionDenied},
		{"wrapped_read_only", fmt.Errorf("ro mount: %w", ports.ErrReadOnly), engine.ErrPermissionDenied},
		{"not_found", ports.ErrNotFound, engine.ErrNotFound},
		{"invalid_arg", ports.ErrInvalidArgument, engine.ErrInvalidPath},
		{"flavor_mismatch", ports.ErrFlavorMismatch, engine.ErrInvalidPath},
		{"insufficient_space", ports.ErrInsufficientSpace, engine.ErrInsufficientSpace},
	} {
		got := mapSentinelError(tc.in, mappings)
		if !errors.Is(got, tc.want) || !errors.Is(got, tc.in) {
			t.Errorf("%s: mapSentinelError(%v) = %v, want errors.Is(_, %v) && errors.Is(_, %v)", tc.name, tc.in, got, tc.want, tc.in)
		}
	}

	assertCompatDiskSpaceOSFS(t, buildCompatDiskSpaceFunc(osfs.NewScopedFS()), t.TempDir())
}

func assertCompatDiskSpaceOSFS(t *testing.T, diskFn func(context.Context, string) (uint64, error), root string) {
	t.Helper()
	filePath := filepath.Join(root, "notadir.bin")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := diskFn(context.Background(), filePath); !errors.Is(err, engine.ErrInvalidPath) {
		t.Fatalf("diskFn(regular file) err = %v, want ErrInvalidPath", err)
	}
	if runtime.GOOS == "windows" {
		return
	}

	targetDir := filepath.Join(root, "real")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(root, "link")
	if err := os.Symlink(targetDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if _, err := diskFn(context.Background(), linkDir); !errors.Is(err, engine.ErrInvalidPath) || !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("diskFn(symlink) err = %v, want ErrInvalidPath + ports.ErrPathEscape", err)
	}
	if os.Geteuid() == 0 {
		return
	}
	noPermDir := filepath.Join(root, "noperm")
	if err := os.MkdirAll(noPermDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(noPermDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(noPermDir, 0o700) })
	if _, err := diskFn(context.Background(), noPermDir); !errors.Is(err, engine.ErrPermissionDenied) || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("diskFn(0000 dir) err = %v, want ErrPermissionDenied + fs.ErrPermission", err)
	}
}
