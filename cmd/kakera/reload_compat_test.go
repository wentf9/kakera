package main

import (
	"bytes"
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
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
	t.Run("startup-enabled-with-rpc-secret-fallback-and-free-space", assertCompatStartupEnabled)
}

func assertCompatDisabledByDefault(t *testing.T) {
	yamlCfg := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  rpc_secret: default-sec
api:
  enabled: true
webui:
  enabled: false
bt:
  enabled: false
`
	f := startEntryDaemon(t, yamlCfg, nil, true)
	if f.daemon.qbEnabled || f.daemon.trEnabled {
		t.Fatalf("default compat flags = (qb=%v, tr=%v), want (false, false)", f.daemon.qbEnabled, f.daemon.trEnabled)
	}
	base := "http://" + f.daemon.addr
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/api/v2/app/version", nil, ""); st != http.StatusUnauthorized {
		t.Fatalf("disabled qB /api/v2/app/version (unauth falls through to native API) = %d, want 401", st)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/api/v2/app/version", map[string]string{"Authorization": "Bearer default-sec"}, ""); st != http.StatusNotFound {
		t.Fatalf("disabled qB /api/v2/app/version (authed native API) = %d, want 404", st)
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
  rpc_secret: fallback-secret-42
api:
  enabled: false
webui:
  enabled: false
bt:
  enabled: false
compat:
  qbittorrent:
    enabled: true
    username: admin
  transmission:
    enabled: true
    username: admin
`
	f := startEntryDaemon(t, yamlCfg, nil, true)
	if !f.daemon.qbEnabled || !f.daemon.trEnabled {
		t.Fatalf("startup compat flags = (qb=%v, tr=%v), want (true, true)", f.daemon.qbEnabled, f.daemon.trEnabled)
	}
	base := "http://" + f.daemon.addr
	assertStartupQBEndpoints(t, f, base)
	assertStartupTREndpoints(t, f, base)
}

func assertStartupQBEndpoints(t *testing.T, f *entryDaemonFixture, base string) {
	t.Helper()
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/api/v2/app/version", nil, ""); st != http.StatusForbidden {
		t.Fatalf("unauth qB /api/v2/app/version = %d, want 403", st)
	}
	if st, sid, body := qbLogin(t, f.client, base, "admin", "wrong-pass"); st != http.StatusOK || sid != nil || body != "Fails." {
		t.Fatalf("bad qB login = (%d, %v, %q), want (200, nil, Fails.)", st, sid, body)
	}
	st, sid, body := qbLogin(t, f.client, base, "admin", "fallback-secret-42")
	if st != http.StatusOK || sid == nil || sid.Value == "" || body != "Ok." || sid.Path != "/" {
		t.Fatalf("good qB login = (%d, %+v, %q), want (200, SID Path=/, Ok.)", st, sid, body)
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
	st, trSID, _ := trHandshakeAndCall(t, f.client, trURL, "admin", "fallback-secret-42", "", "session-get", nil)
	if st != http.StatusConflict || len(trSID) != 48 {
		t.Fatalf("TR handshake = (%d, len=%d), want (409, len=48)", st, len(trSID))
	}
	st, _, resp := trHandshakeAndCall(t, f.client, trURL, "admin", "fallback-secret-42", trSID, "session-get", nil)
	if st != http.StatusOK || resp["result"] != "success" {
		t.Fatalf("TR session-get = (%d, %v), want 200 success", st, resp)
	}
	args, _ := resp["arguments"].(map[string]any)
	if args["version"] != transmission.DefaultBuildVersion {
		t.Fatalf("TR version = %v, want %q", args["version"], transmission.DefaultBuildVersion)
	}
	dlDir := filepath.Join(f.dir, "downloads")
	st, _, fsResp := trHandshakeAndCall(t, f.client, trURL, "admin", "fallback-secret-42", trSID, "free-space", map[string]any{"path": dlDir})
	if st != http.StatusOK || fsResp["result"] != "success" {
		t.Fatalf("TR free-space(%s) = (%d, %v), want 200 success", dlDir, st, fsResp)
	}
	fsArgs, _ := fsResp["arguments"].(map[string]any)
	if sz, ok := fsArgs["size-bytes"].(float64); !ok || sz <= 0 {
		t.Fatalf("TR free-space size-bytes = %v, want > 0", fsArgs["size-bytes"])
	}
	missingDir := filepath.Join(f.dir, "does-not-exist-dir")
	st, _, missResp := trHandshakeAndCall(t, f.client, trURL, "admin", "fallback-secret-42", trSID, "free-space", map[string]any{"path": missingDir})
	if st != http.StatusOK || !strings.HasPrefix(missResp["result"].(string), "not found") {
		t.Fatalf("TR free-space(missing) = (%d, %v), want not found result", st, missResp)
	}
}

func TestCompatHotReload_TogglePrefixPasswordAndFallbackSecret(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	initialYAML := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  rpc_secret: init-sec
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
	qbSID2 := assertCompatPasswordRotation(t, f, r, base, qbSID, trSID)
	trRotatedSID := assertCompatFallbackSecretRotation(t, f, r, base, qbSID2)
	assertCompatHotDisableAndDrain(t, f, r, base, trRotatedSID)
}

func assertCompatHotEnableAndPrefixSwitch(t *testing.T, f *entryDaemonFixture, r *configReloader, base string) (*http.Cookie, string) {
	t.Helper()
	applyCompatPatch(t, r, map[string]any{
		"compat.qbittorrent.enabled":      true,
		"compat.qbittorrent.path_prefix":  "/qb",
		"compat.qbittorrent.username":     "qbuser",
		"compat.qbittorrent.password":     "qbpass1",
		"compat.transmission.enabled":     true,
		"compat.transmission.path_prefix": "/tr",
		"compat.transmission.username":    "truser",
		"compat.transmission.password":    "trpass1",
	})
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/api/v2/app/version", map[string]string{"Authorization": "Bearer init-sec"}, ""); st != http.StatusNotFound {
		t.Fatalf("unprefixed qB path when prefixed = %d, want 404", st)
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
		"compat.qbittorrent.path_prefix":  "/qb2",
		"compat.transmission.path_prefix": "/tr2",
	})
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

func assertCompatPasswordRotation(t *testing.T, f *entryDaemonFixture, r *configReloader, base string, qbSID *http.Cookie, trSID string) *http.Cookie {
	t.Helper()
	applyCompatPatch(t, r, map[string]any{
		"compat.qbittorrent.password":  "qbpass2",
		"compat.transmission.password": "trpass2",
	})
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
	return qbSID2
}

func assertCompatFallbackSecretRotation(t *testing.T, f *entryDaemonFixture, r *configReloader, base string, qbSID2 *http.Cookie) string {
	t.Helper()
	applyCompatPatch(t, r, map[string]any{
		"compat.qbittorrent.password":  "",
		"compat.transmission.password": "",
	})
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/qb2/api/v2/app/version", map[string]string{"Cookie": "SID=" + qbSID2.Value}, ""); st != http.StatusForbidden {
		t.Fatalf("qB SID after clearing dedicated password = %d, want 403", st)
	}
	st, qbFallbackSID, _ := qbLogin(t, f.client, base+"/qb2", "qbuser", "init-sec")
	if st != http.StatusOK || qbFallbackSID == nil {
		t.Fatalf("qB login with rpc_secret fallback = (%d, %v)", st, qbFallbackSID)
	}
	st, trFallbackSID, _ := trHandshakeAndCall(t, f.client, base+"/tr2/transmission/rpc", "truser", "init-sec", "", "session-get", nil)
	if st != http.StatusConflict || len(trFallbackSID) != 48 {
		t.Fatalf("TR handshake with rpc_secret fallback = (%d, len=%d)", st, len(trFallbackSID))
	}
	applyCompatPatch(t, r, map[string]any{"server.rpc_secret": "rotated-sec"})
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/qb2/api/v2/app/version", map[string]string{"Cookie": "SID=" + qbFallbackSID.Value}, ""); st != http.StatusForbidden {
		t.Fatalf("qB SID after rpc_secret rotation = %d, want 403", st)
	}
	if st, _, body := qbLogin(t, f.client, base+"/qb2", "qbuser", "rotated-sec"); st != http.StatusOK || body != "Ok." {
		t.Fatalf("qB login with rotated rpc_secret = (%d, %q)", st, body)
	}
	st, trRotatedSID, _ := trHandshakeAndCall(t, f.client, base+"/tr2/transmission/rpc", "truser", "rotated-sec", trFallbackSID, "session-get", nil)
	if st != http.StatusConflict || trRotatedSID == "" || trRotatedSID == trFallbackSID {
		t.Fatalf("TR session after rpc_secret rotation = (%d, %q vs %q), want 409 rotated", st, trRotatedSID, trFallbackSID)
	}
	return trRotatedSID
}

func assertCompatHotDisableAndDrain(t *testing.T, f *entryDaemonFixture, r *configReloader, base, trRotatedSID string) {
	t.Helper()
	applyCompatPatch(t, r, map[string]any{
		"compat.qbittorrent.enabled":  false,
		"compat.transmission.enabled": false,
	})
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/qb2/api/v2/app/version", nil, ""); st != http.StatusNotFound {
		t.Fatalf("disabled qB path = %d, want 404", st)
	}
	if st, _, _ := trHandshakeAndCall(t, f.client, base+"/tr2/transmission/rpc", "truser", "rotated-sec", trRotatedSID, "session-get", nil); st != http.StatusNotFound {
		t.Fatalf("disabled TR path = %d, want 404", st)
	}
	waitUntil(t, 2*time.Second, "retired compat handlers drained", func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return len(r.compat.retired) == 0 && r.compat.deps.qbHandler == nil && r.compat.deps.trHandler == nil
	})
}

func TestCompatUnauthNonLoopbackWarning(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	cfgUnauth := &config.Config{
		Compat: config.CompatConfig{
			QBittorrent:  config.CompatProtocolConfig{Enabled: true, PathPrefix: "/qb", Username: "admin"},
			Transmission: config.CompatProtocolConfig{Enabled: true, PathPrefix: "/tr", Username: "admin"},
		},
	}
	for _, loopAddr := range []string{"127.0.0.1:6800", "127.0.0.2:6800", "[::1]:6800", "[::ffff:127.0.0.1]:6800", "localhost:6800", "::1"} {
		if wQB, wTR := unauthCompatNonLoopback(loopAddr, cfgUnauth); wQB || wTR {
			t.Errorf("unauthCompatNonLoopback(%q) = (%v, %v), want (false, false)", loopAddr, wQB, wTR)
		}
	}
	for _, extAddr := range []string{"0.0.0.0:6800", "[::]:6800", ":6800", "192.168.1.10:6800", "nas.local:6800", ""} {
		if wQB, wTR := unauthCompatNonLoopback(extAddr, cfgUnauth); !wQB || !wTR {
			t.Errorf("unauthCompatNonLoopback(%q) = (%v, %v), want (true, true)", extAddr, wQB, wTR)
		}
	}

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	warnUnauthCompatIfNonLoopback(logger, "127.0.0.1:6800", cfgUnauth)
	if buf.Len() != 0 {
		t.Fatalf("unexpected loopback warning: %s", buf.String())
	}

	cfgAuthed := &config.Config{
		Server: config.ServerConfig{RPCSecret: secret.New("s3cr3t")},
		Compat: cfgUnauth.Compat,
	}
	warnUnauthCompatIfNonLoopback(logger, "0.0.0.0:6800", cfgAuthed)
	if buf.Len() != 0 {
		t.Fatalf("unexpected warning when rpc_secret fallback is set: %s", buf.String())
	}

	warnUnauthCompatIfNonLoopback(logger, "0.0.0.0:6800", cfgUnauth)
	out := buf.String()
	if !strings.Contains(out, "protocol=qbittorrent") || !strings.Contains(out, "protocol=transmission") {
		t.Fatalf("expected warnings for both protocols, got: %s", out)
	}

	// Reload warning logic: silent on unrelated reload, warns when rebinding to non-loopback or clearing auth.
	buf.Reset()
	reloader := &configReloader{logger: logger}
	reloader.warnCompatUnauthAfterReloadLocked("0.0.0.0:6800", "0.0.0.0:6800", cfgUnauth, cfgUnauth, &stagedCompatReload{})
	if buf.Len() != 0 {
		t.Fatalf("expected no duplicate warning on unrelated reload, got: %s", buf.String())
	}
	reloader.warnCompatUnauthAfterReloadLocked("127.0.0.1:6800", "0.0.0.0:6800", cfgUnauth, cfgUnauth, &stagedCompatReload{})
	if !strings.Contains(buf.String(), "protocol=qbittorrent") || !strings.Contains(buf.String(), "protocol=transmission") {
		t.Fatalf("expected warning on rebind to non-loopback, got: %s", buf.String())
	}
	buf.Reset()
	reloader.warnCompatUnauthAfterReloadLocked("0.0.0.0:6800", "0.0.0.0:6800", cfgAuthed, cfgUnauth, &stagedCompatReload{})
	if !strings.Contains(buf.String(), "protocol=qbittorrent") || !strings.Contains(buf.String(), "protocol=transmission") {
		t.Fatalf("expected warning when auth cleared on non-loopback, got: %s", buf.String())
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
	if err := shutdownTrackedCompatHandlers(context.Background(), &reloaderSlot{}, (*qbittorrent.Handler)(nil), (*transmission.Handler)(nil)); err != nil {
		t.Fatalf("shutdownTrackedCompatHandlers(nil) = %v", err)
	}
}
