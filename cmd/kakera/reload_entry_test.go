package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"go.uber.org/goleak"
)

func verifyNoGoroutineLeaks(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { goleak.VerifyNone(t) })
}

type entryDaemonFixture struct {
	daemon   *wiredDaemon
	stack    *shutdownStack
	stderr   *lockedBuffer
	dir      string
	stateDir string
	cfgFile  string
	client   *http.Client
}

func startEntryDaemon(t *testing.T, yamlBody string, env staticEnv, withConfigFile bool) *entryDaemonFixture {
	t.Helper()
	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatalf("mkdir downloads: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}

	flags := &cli.ServeFlags{
		Dir:      algebraic.Some(dlDir),
		StateDir: algebraic.Some(stateDir),
	}
	var cfgFile string
	if withConfigFile {
		cfgFile = filepath.Join(root, "kakera.yaml")
		if err := os.WriteFile(cfgFile, []byte(yamlBody), 0o600); err != nil {
			t.Fatalf("write yaml: %v", err)
		}
		flags.ConfigPath = algebraic.Some(cfgFile)
	} else {
		sfs := osfs.NewScopedFS()
		sd, err := osfs.ResolveLocalDir(stateDir)
		if err != nil {
			t.Fatalf("resolve stateDir: %v", err)
		}
		dbDest, err := pathalg.ParseLocalRootedDestFor(config.DefaultDBName, sfs.LocalPathFlavor())
		if err != nil {
			t.Fatalf("parse dbName: %v", err)
		}
		st, err := sqlite.Open(context.Background(), sqlite.Config{FS: sfs, Dir: sd, DBName: dbDest})
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		if err := st.SaveRuntimeConfig(context.Background(), map[string]string{"bt.enabled": "false"}, time.Now()); err != nil {
			_ = st.Close()
			t.Fatalf("seed runtime_config: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Fatalf("close sqlite: %v", err)
		}
	}

	stderr := &lockedBuffer{}
	stack := newShutdownStack(defaultShutdownGrace)
	daemon, err := wireDaemon(context.Background(), flags, env, stderr, stack, nil)
	if err != nil {
		_ = stack.Shutdown(context.Background())
		t.Fatalf("wireDaemon: %v (stderr=%s)", err, stderr.String())
	}

	tr := &http.Transport{DisableKeepAlives: true}
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		_ = stack.Shutdown(context.Background())
		if daemon.logCloser != nil {
			_ = daemon.logCloser.Close()
		}
	})
	return &entryDaemonFixture{
		daemon:   daemon,
		stack:    stack,
		stderr:   stderr,
		dir:      root,
		stateDir: stateDir,
		cfgFile:  cfgFile,
		client:   client,
	}
}

func newTLSClient(pool *x509.CertPool) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig: &tls.Config{
				RootCAs:    pool,
				MinVersion: tls.VersionTLS12,
			},
		},
	}
}

func doEntryHTTP(t *testing.T, client *http.Client, method, rawURL string, headers map[string]string, body string) (int, http.Header, string) {
	t.Helper()
	var r io.Reader = http.NoBody
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, rawURL, r)
	if err != nil {
		t.Fatalf("NewRequest(%s %s): %v", method, rawURL, err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, rawURL, err)
	}
	return resp.StatusCode, resp.Header, string(data)
}

func callEntryJSONRPC(t *testing.T, client *http.Client, baseURL, method string, params ...any) (int, map[string]any) {
	t.Helper()
	return callEntryJSONRPCAt(t, client, baseURL+"/jsonrpc", method, params...)
}

func callEntryJSONRPCAt(t *testing.T, client *http.Client, rpcURL, method string, params ...any) (int, map[string]any) {
	t.Helper()
	if params == nil {
		params = []any{}
	}
	payload, err := jsonv2.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      "1",
		"method":  method,
		"params":  params,
	})
	if err != nil {
		t.Fatalf("marshal rpc: %v", err)
	}
	code, _, body := doEntryHTTP(t, client, http.MethodPost, rpcURL, map[string]string{
		"Content-Type": "application/json",
	}, string(payload))
	var out map[string]any
	if err := jsonv2.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal rpc response %q: %v", body, err)
	}
	return code, out
}

func reserveEphemeralPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", desc)
		case <-ticker.C:
			if cond() {
				return
			}
		}
	}
}

func TestEntryReload_Tier1FieldsAndZeroSQLitePersistence(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()

	initialYAML := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: init-sec
  cors_allow_origin: "*"
webui:
  enabled: false
api:
  enabled: false
  enable_metrics: true
  enable_pprof: false
compat:
  aria2:
    enabled: true
    secret: aria2-init-sec
log:
  level: info
bt:
  enabled: false
`
	f := startEntryDaemon(t, initialYAML, nil, true)
	r := f.daemon.reloader

	if f.daemon.webUIEnabled || f.daemon.apiEnabled || !f.daemon.authEnabled || f.daemon.tlsEnabled {
		t.Fatalf("unexpected initial flags: %+v", f.daemon)
	}
	base := "http://" + f.daemon.addr

	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/kakera/api/v1/version", nil, ""); st != http.StatusNotFound {
		t.Fatalf("initial /kakera/api/v1/version = %d, want 404", st)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/", nil, ""); st != http.StatusNotFound {
		t.Fatalf("initial / = %d, want 404", st)
	}
	rep, err := r.ReloadFromYAML(ctx, false, false, true)
	if err != nil || !rep.Unchanged || rep.Reloaded {
		t.Fatalf("initial noop reload = %+v, err=%v", rep, err)
	}

	assertEntryReloadAPIToggles(t, ctx, f, base)
	assertEntryReloadWebUIToggles(t, ctx, f, base)
	assertEntryReloadCORSToggles(t, ctx, f, base)
	assertEntryReloadTLSAndRebind(t, ctx, f, base)
	assertEntryReloadYAMLAndRestart(t, ctx, f)
}

func assertEntryReloadAPIToggles(t *testing.T, ctx context.Context, f *entryDaemonFixture, base string) {
	t.Helper()
	r := f.daemon.reloader
	rep, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"api.enabled": true}), false, true)
	if err != nil || !rep.Reloaded {
		t.Fatalf("enable api: %+v err=%v", rep, err)
	}
	if st, _ := doV1HTTP(t, f.client, http.MethodGet, base+"/kakera/api/v1/version", "init-sec", ""); st != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/version after enable = %d, want 200", st)
	}
	if st, _ := doV1HTTP(t, f.client, http.MethodGet, base+"/metrics", "init-sec", ""); st != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", st)
	}
	if st, _ := doV1HTTP(t, f.client, http.MethodPost, base+"/metrics", "init-sec", ""); st != http.StatusNotFound {
		t.Fatalf("POST /metrics enabled = %d, want 404", st)
	}
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"api.enable_metrics": false, "api.enable_pprof": true}), false, true); err != nil {
		t.Fatalf("toggle metrics/pprof: %v", err)
	}
	if st, _ := doV1HTTP(t, f.client, http.MethodGet, base+"/metrics", "init-sec", ""); st != http.StatusNotFound {
		t.Fatalf("GET /metrics disabled = %d, want 404", st)
	}
	if st, _ := doV1HTTP(t, f.client, http.MethodGet, base+"/debug/pprof/", "init-sec", ""); st != http.StatusOK {
		t.Fatalf("GET /debug/pprof/ enabled = %d, want 200", st)
	}
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"api.enable_pprof": false}), false, true); err != nil {
		t.Fatalf("disable pprof: %v", err)
	}
	if st, _ := doV1HTTP(t, f.client, http.MethodGet, base+"/debug/pprof/", "init-sec", ""); st != http.StatusNotFound {
		t.Fatalf("GET /debug/pprof/ disabled = %d, want 404", st)
	}
}

func assertEntryReloadWebUIToggles(t *testing.T, ctx context.Context, f *entryDaemonFixture, base string) {
	t.Helper()
	r := f.daemon.reloader
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"webui.enabled": false, "webui.dir": filepath.Join(f.dir, "missing-ui")}), false, true); err != nil {
		t.Fatalf("webui disabled dir change should not open fs: %v", err)
	}
	uiDir1 := writeTestWebUIDir(t, filepath.Join(f.dir, "ui1"), "webui-marker-v1")
	uiDir2 := writeTestWebUIDir(t, filepath.Join(f.dir, "ui2"), "webui-marker-v2")
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"webui.enabled": true, "webui.dir": ""}), false, true); err != nil {
		t.Fatalf("enable embedded webui: %v", err)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/", nil, ""); st != http.StatusOK {
		t.Fatalf("embedded webui = %d, want 200", st)
	}
	assertWebUIDirServes(t, ctx, f, base, uiDir1, "webui-marker-v1")
	assertWebUIDirServes(t, ctx, f, base, uiDir2, "webui-marker-v2")
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"webui.enabled": false}), false, true); err != nil {
		t.Fatalf("disable webui: %v", err)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/", nil, ""); st != http.StatusNotFound {
		t.Fatalf("disabled webui = %d, want 404", st)
	}
}

func writeTestWebUIDir(t *testing.T, dir, marker string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("<html>"+marker+"</html>"), 0o600); err != nil {
		t.Fatalf("write index.html: %v", err)
	}
	return dir
}

func assertWebUIDirServes(t *testing.T, ctx context.Context, f *entryDaemonFixture, base, dir, marker string) {
	t.Helper()
	if _, err := f.daemon.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"webui.dir": dir}), false, true); err != nil {
		t.Fatalf("switch webui dir %s: %v", dir, err)
	}
	if st, _, body := doEntryHTTP(t, f.client, http.MethodGet, base+"/", nil, ""); st != http.StatusOK || !strings.Contains(body, marker) {
		t.Fatalf("webui dir %s = %d %q", dir, st, body)
	}
}

func assertEntryReloadCORSToggles(t *testing.T, ctx context.Context, f *entryDaemonFixture, base string) {
	t.Helper()
	r := f.daemon.reloader
	corsSteps := []struct {
		patch map[string]any
		want  string
	}{
		{map[string]any{"server.cors_allow_origin": "*"}, "*"},
		{map[string]any{"server.cors_allow_origin": "https://a.example"}, "https://a.example"},
		{map[string]any{"server.cors_allow_origin": ""}, ""},
		{map[string]any{"server.cors_allow_origin": "https://b.example"}, "https://b.example"},
	}
	for i, step := range corsSteps {
		if _, err := r.ApplyPatch(ctx, makeSparse(t, step.patch), false, true); err != nil {
			t.Fatalf("cors step %d (%v): %v", i, step.patch, err)
		}
		_, hdr, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/healthz", nil, "")
		if got := hdr.Get("Access-Control-Allow-Origin"); got != step.want {
			t.Fatalf("cors step %d header = %q, want %q", i, got, step.want)
		}
	}
}

func assertEntryReloadTLSAndRebind(t *testing.T, ctx context.Context, f *entryDaemonFixture, base string) {
	t.Helper()
	r := f.daemon.reloader
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"server.secret":       "new-sec",
		"compat.aria2.secret": "aria2-new-sec",
	}), false, true); err != nil {
		t.Fatalf("rotate secrets: %v", err)
	}
	if st, _ := doV1HTTP(t, f.client, http.MethodGet, base+"/kakera/api/v1/version", "init-sec", ""); st != http.StatusUnauthorized {
		t.Fatalf("old secret = %d, want 401", st)
	}
	if st, _ := doV1HTTP(t, f.client, http.MethodGet, base+"/kakera/api/v1/version", "new-sec", ""); st != http.StatusOK {
		t.Fatalf("new secret = %d, want 200", st)
	}
	if code, _ := callEntryJSONRPC(t, f.client, base, "aria2.getVersion", "token:aria2-new-sec"); code != http.StatusOK {
		t.Fatalf("rpc new secret = %d, want 200", code)
	}

	certDir := filepath.Join(f.dir, "tls")
	if err := os.MkdirAll(certDir, 0o700); err != nil {
		t.Fatalf("mkdir tls: %v", err)
	}
	certPath, keyPath, pool := writeTestSelfSignedTLSFiles(t, certDir)
	tlsClient := newTLSClient(pool)
	defer tlsClient.CloseIdleConnections()

	rep, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"server.tls_cert": certPath,
		"server.tls_key":  keyPath,
	}), false, true)
	if err != nil || !rep.Reloaded || rep.AfterResponseFlush != nil {
		t.Fatalf("enable TLS: %+v err=%v", rep, err)
	}
	if st, _, _ := doEntryHTTP(t, tlsClient, http.MethodGet, "https://"+r.Snapshot().BoundAddr+"/healthz", nil, ""); st != http.StatusOK {
		t.Fatalf("https healthz = %d, want 200", st)
	}

	newPort := reserveEphemeralPort(t)
	rep, err = r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"server.listen_addr": "127.0.0.1",
		"server.listen_port": newPort,
	}), false, true)
	if err != nil || !rep.Reloaded || rep.AfterResponseFlush == nil {
		t.Fatalf("rebind port: %+v err=%v", rep, err)
	}
	wantAddr := fmt.Sprintf("127.0.0.1:%d", newPort)
	if got := r.Snapshot().BoundAddr; got != wantAddr {
		t.Fatalf("Snapshot().BoundAddr = %q, want %q", got, wantAddr)
	}
	rep.AfterResponseFlush()
	rep.AfterResponseFlush()
	if st, _, _ := doEntryHTTP(t, tlsClient, http.MethodGet, "https://"+wantAddr+"/healthz", nil, ""); st != http.StatusOK {
		t.Fatalf("https healthz after port-only rebind = %d, want 200", st)
	}

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"server.tls_cert": "",
		"server.tls_key":  "",
		"log.level":       "debug",
	}), false, true); err != nil {
		t.Fatalf("clear TLS: %v", err)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, "http://"+wantAddr+"/healthz", nil, ""); st != http.StatusOK {
		t.Fatalf("http healthz after clearing TLS = %d, want 200", st)
	}
}

func assertEntryReloadYAMLAndRestart(t *testing.T, ctx context.Context, f *entryDaemonFixture) {
	t.Helper()
	r := f.daemon.reloader
	nextPort := reserveEphemeralPort(t)
	updatedYAML := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: %d
  secret: yaml-sec
webui:
  enabled: true
api:
  enabled: true
  enable_metrics: false
  enable_pprof: false
bt:
  enabled: false
`, nextPort)
	if err := os.WriteFile(f.cfgFile, []byte(updatedYAML), 0o600); err != nil {
		t.Fatalf("rewrite yaml: %v", err)
	}
	rep, err := r.ReloadFromYAML(ctx, false, true, true)
	if err != nil || !rep.Reloaded || rep.AfterResponseFlush == nil {
		t.Fatalf("ReloadFromYAML: %+v err=%v", rep, err)
	}
	rep.AfterResponseFlush()
	nextAddr := fmt.Sprintf("127.0.0.1:%d", nextPort)
	if st, _ := doV1HTTP(t, f.client, http.MethodGet, "http://"+nextAddr+"/kakera/api/v1/version", "yaml-sec", ""); st != http.StatusOK {
		t.Fatalf("yaml reload api = %d, want 200", st)
	}

	entries, err := r.store.GetRuntimeConfig(ctx)
	if err != nil || entries["log.level"] != `"debug"` {
		t.Fatalf("GetRuntimeConfig = %v err=%v, want log.level=debug", entries, err)
	}
	assertOnlyTier2Keys(t, entries)

	if err := f.stack.Shutdown(ctx); err != nil {
		t.Fatalf("stack.Shutdown: %v", err)
	}
	persisted := readPersistedRuntimeConfig(t, f.stateDir)
	if len(persisted) != 1 || persisted["log.level"] != `"debug"` {
		t.Fatalf("persisted runtime_config after restart = %v, want only log.level=debug", persisted)
	}
}

func assertOnlyTier2Keys(t *testing.T, entries map[string]string) {
	t.Helper()
	for key := range entries {
		spec, ok := config.LookupFieldSpec(key)
		if !ok || spec.Tier != config.FieldTier2App {
			t.Fatalf("unexpected non-Tier-2 key %q persisted in runtime_config", key)
		}
	}
}

func readPersistedRuntimeConfig(t *testing.T, stateDir string) map[string]string {
	t.Helper()
	sfs := osfs.NewScopedFS()
	sd, err := osfs.ResolveLocalDir(stateDir)
	if err != nil {
		t.Fatalf("resolve stateDir: %v", err)
	}
	dbDest, err := pathalg.ParseLocalRootedDestFor(config.DefaultDBName, sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("parse dbName: %v", err)
	}
	reopened, err := sqlite.Open(context.Background(), sqlite.Config{FS: sfs, Dir: sd, DBName: dbDest})
	if err != nil {
		t.Fatalf("reopen sqlite: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	persisted, err := reopened.GetRuntimeConfig(context.Background())
	if err != nil {
		t.Fatalf("reopened GetRuntimeConfig: %v", err)
	}
	return persisted
}

func TestEntryReload_TLSNoConfigRenewalInitialDigestAndProbeScope(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()

	tlsDir := t.TempDir()
	certPath, keyPath, pool1 := writeTestSelfSignedTLSFiles(t, tlsDir)
	env := staticEnv{
		config.EnvListenAddr: "127.0.0.1",
		config.EnvListenPort: "0",
		config.EnvTLSCert:    certPath,
		config.EnvTLSKey:     keyPath,
	}
	f := startEntryDaemon(t, "", env, false)
	r := f.daemon.reloader
	addr := r.Snapshot().BoundAddr

	rep, err := r.ReloadFromYAML(ctx, false, false, true)
	if err != nil || !rep.Unchanged || rep.Reloaded {
		t.Fatalf("initial TLS noop reload = %+v err=%v", rep, err)
	}

	origCert, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatalf("read orig cert: %v", err)
	}
	if err := os.WriteFile(certPath, []byte("not-a-valid-pem"), 0o600); err != nil {
		t.Fatalf("corrupt cert: %v", err)
	}
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "debug"}), false, true); err != nil {
		t.Fatalf("unrelated ApplyPatch failed on corrupt TLS file: %v", err)
	}

	if _, err := r.ReloadFromYAML(ctx, true, false, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ReloadFromYAML with corrupt TLS err = %v, want ErrInvalidConfig", err)
	}
	c1 := newTLSClient(pool1)
	defer c1.CloseIdleConnections()
	if st, _, _ := doEntryHTTP(t, c1, http.MethodGet, "https://"+addr+"/healthz", nil, ""); st != http.StatusOK {
		t.Fatalf("old TLS cert broken after failed reload: %d", st)
	}

	tlsDir2 := t.TempDir()
	cert2Path, key2Path, pool2 := writeTestSelfSignedTLSFiles(t, tlsDir2)
	cert2, _ := os.ReadFile(cert2Path)
	key2, _ := os.ReadFile(key2Path)
	if err := os.WriteFile(certPath, cert2, 0o600); err != nil {
		t.Fatalf("write cert2: %v", err)
	}
	if err := os.WriteFile(keyPath, key2, 0o600); err != nil {
		t.Fatalf("write key2: %v", err)
	}
	rep, err = r.ReloadFromYAML(ctx, true, false, true)
	if err != nil || !rep.Reloaded || rep.Unchanged {
		t.Fatalf("same-path TLS renewal (no config) = %+v err=%v", rep, err)
	}
	c2 := newTLSClient(pool2)
	defer c2.CloseIdleConnections()
	if st, _, _ := doEntryHTTP(t, c2, http.MethodGet, "https://"+addr+"/healthz", nil, ""); st != http.StatusOK {
		t.Fatalf("new TLS cert healthz = %d, want 200", st)
	}
	if _, err := c1.Get("https://" + addr + "/healthz"); err == nil {
		t.Fatal("old TLS trust pool unexpectedly accepted renewed cert")
	}

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"server.tls_cert": certPath,
		"server.tls_key":  keyPath,
	}), false, true); err != nil {
		t.Fatalf("stage same TLS path in runtime: %v", err)
	}
	rep, err = r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"server.tls_cert": certPath,
		"server.tls_key":  keyPath,
	}), false, true)
	if err != nil || !rep.Unchanged || rep.Reloaded {
		t.Fatalf("second same-path ApplyPatch (unchanged file) = %+v err=%v", rep, err)
	}

	if err := os.WriteFile(certPath, origCert, 0o600); err != nil {
		t.Fatalf("restore origCert: %v", err)
	}
	if _, err := r.ResetKeys(ctx, []string{"server.tls_cert", "server.tls_key"}, ResetScopeRuntime, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResetKeys mismatched TLS err = %v, want ErrInvalidConfig", err)
	}
	if err := os.WriteFile(certPath, cert2, 0o600); err != nil {
		t.Fatalf("restore cert2: %v", err)
	}
	if _, err := r.ResetKeys(ctx, []string{"server.tls_cert", "server.tls_key"}, ResetScopeRuntime, true); err != nil {
		t.Fatalf("ResetKeys valid TLS: %v", err)
	}
}

func TestEntryReload_PortZeroNoRebindAndPreflightRollback(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()

	tlsDir := t.TempDir()
	certPath, keyPath, _ := writeTestSelfSignedTLSFiles(t, tlsDir)
	yamlBody := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec1
webui:
  enabled: true
api:
  enabled: true
log:
  level: info
bt:
  enabled: false
`
	f := startEntryDaemon(t, yamlBody, nil, true)
	r := f.daemon.reloader
	origAddr := r.Snapshot().BoundAddr
	base := "http://" + origAddr

	rep, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"log.level": "debug"}), false, true)
	if err != nil || !rep.Reloaded || rep.AfterResponseFlush != nil {
		t.Fatalf("log.level reload: %+v err=%v", rep, err)
	}
	if got := r.Snapshot().BoundAddr; got != origAddr {
		t.Fatalf("port 0 rebound on unrelated patch: %q -> %q", origAddr, got)
	}

	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen blocker: %v", err)
	}
	defer func() { _ = blocker.Close() }()
	occupiedPort := blocker.Addr().(*net.TCPAddr).Port

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"server.listen_port": occupiedPort,
		"server.secret":      "sec2",
		"api.enabled":        false,
		"log.level":          "error",
	}), false, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("occupied port err = %v, want ErrInvalidConfig", err)
	}
	if got := r.Snapshot().BoundAddr; got != origAddr {
		t.Fatalf("BoundAddr changed on failed rebind: %q", got)
	}
	if st, _ := doV1HTTP(t, f.client, http.MethodGet, base+"/kakera/api/v1/version", "sec1", ""); st != http.StatusOK {
		t.Fatalf("old secret/API broken after failed rebind: %d", st)
	}
	entries, err := r.store.GetRuntimeConfig(ctx)
	if err != nil || entries["log.level"] != `"debug"` {
		t.Fatalf("SQLite log.level leaked on failed rebind: %v err=%v", entries, err)
	}

	badCert := filepath.Join(tlsDir, "bad.pem")
	if err := os.WriteFile(badCert, []byte("garbage"), 0o600); err != nil {
		t.Fatalf("write badCert: %v", err)
	}
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"server.tls_cert": badCert,
		"server.tls_key":  keyPath,
		"server.secret":   "sec3",
	}), false, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("bad TLS PEM err = %v, want ErrInvalidConfig", err)
	}
	if st, _ := doV1HTTP(t, f.client, http.MethodGet, base+"/kakera/api/v1/version", "sec1", ""); st != http.StatusOK {
		t.Fatalf("API broken after bad TLS PEM: %d", st)
	}

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"webui.dir": filepath.Join(f.dir, "does-not-exist"),
	}), false, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("bad webui.dir err = %v, want ErrInvalidConfig", err)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/", nil, ""); st != http.StatusOK {
		t.Fatalf("webui broken after bad dir: %d", st)
	}

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"server.tls_cert": certPath,
		"server.tls_key":  keyPath,
	}), false, true); err != nil {
		t.Fatalf("enable TLS: %v", err)
	}
	if err := os.Remove(certPath); err != nil {
		t.Fatalf("remove cert: %v", err)
	}
	if err := os.WriteFile(f.cfgFile, []byte(strings.ReplaceAll(yamlBody, "secret: sec1", "secret: sec-yaml")), 0o600); err != nil {
		t.Fatalf("rewrite yaml: %v", err)
	}
	if _, err := r.ReloadFromYAML(ctx, true, false, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ReloadFromYAML unreadable TLS err = %v, want ErrInvalidConfig", err)
	}
	if !r.Snapshot().Config.Server.Secret.EqualString("sec1") {
		t.Fatal("secret mutated despite failed ReloadFromYAML")
	}
}

func TestEntryReload_APIDrainSIGHUPReadOnlyOptsAndShutdown(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()

	yamlBody := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: s1
api:
  enabled: true
compat:
  aria2:
    enabled: true
    secret: a1
log:
  level: info
network:
  ip_preference: auto
proxy:
  no_proxy:
    - localhost
bt:
  enabled: false
`
	f := startEntryDaemon(t, yamlBody, nil, true)
	r := f.daemon.reloader
	addr := r.Snapshot().BoundAddr
	base := "http://" + addr

	assertReadOnlyOptionsSync(t, ctx, f, base)
	assertAPIDisableDrain(t, ctx, f, base)
	assertSIGHUPPostWriteAndClearSecret(t, ctx, f)
	assertDroppedPostWriteAndNilReloaderShutdown(t, ctx, f)
}

func currentAPIHandler(r *configReloader) *api.Handler {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.apiHandler
}

func assertReadOnlyOptionsSync(t *testing.T, ctx context.Context, f *entryDaemonFixture, base string) {
	t.Helper()
	if _, err := f.daemon.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"log.level":             "warn",
		"network.ip_preference": "ipv4_only",
		"proxy.no_proxy":        []string{"example.com"},
	}), false, true); err != nil {
		t.Fatalf("patch log/network/proxy: %v", err)
	}
	_, gopt := callEntryJSONRPC(t, f.client, base, "aria2.getGlobalOption", "token:a1")
	resMap, _ := gopt["result"].(map[string]any)
	if resMap["log-level"] != "warn" {
		t.Fatalf("getGlobalOption log-level = %v, want warn", resMap["log-level"])
	}
	if resMap["no-proxy"] != "example.com" {
		t.Fatalf("getGlobalOption no-proxy = %v, want example.com", resMap["no-proxy"])
	}
	_, ver := callEntryJSONRPC(t, f.client, base, "aria2.getVersion", "token:a1")
	verMap, _ := ver["result"].(map[string]any)
	featsAny, _ := verMap["enabledFeatures"].([]any)
	var feats []string
	for _, item := range featsAny {
		if s, ok := item.(string); ok {
			feats = append(feats, s)
		}
	}
	if slices.Contains(feats, "IPv6") {
		t.Fatalf("enabledFeatures = %v, want IPv6 omitted under ipv4_only", feats)
	}
}

func assertAPIDisableDrain(t *testing.T, ctx context.Context, f *entryDaemonFixture, base string) {
	t.Helper()
	r := f.daemon.reloader
	oldAPI := currentAPIHandler(r)
	if oldAPI == nil || !oldAPI.IsValid() {
		t.Fatal("expected active apiHandler")
	}
	rep, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"api.enabled": false}), false, true)
	if err != nil || rep.AfterResponseFlush == nil {
		t.Fatalf("disable api: %+v err=%v", rep, err)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/kakera/api/v1/version", nil, ""); st != http.StatusNotFound {
		t.Fatalf("disabled api = %d, want 404", st)
	}
	rep.AfterResponseFlush()
	waitUntil(t, 2*time.Second, "oldAPI drained", func() bool { return !oldAPI.IsValid() })
}

func assertSIGHUPPostWriteAndClearSecret(t *testing.T, ctx context.Context, f *entryDaemonFixture) {
	t.Helper()
	r := f.daemon.reloader
	if _, err := r.ResetKeys(ctx, []string{"api.enabled"}, ResetScopeRuntime, true); err != nil {
		t.Fatalf("re-enable api via reset: %v", err)
	}
	oldAPI := currentAPIHandler(r)
	oldAddr := r.Snapshot().BoundAddr
	newPort := reserveEphemeralPort(t)
	newYAML := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: %d
  secret: ""
api:
  enabled: false
compat:
  aria2:
    enabled: true
    secret: ""
log:
  level: info
bt:
  enabled: false
`, newPort)
	if err := os.WriteFile(f.cfgFile, []byte(newYAML), 0o600); err != nil {
		t.Fatalf("write newYAML: %v", err)
	}
	var errBuf bytes.Buffer
	makeSIGHUPHandler(r, f.daemon.logger, &errBuf, ctx)()
	if errBuf.Len() > 0 {
		t.Fatalf("unexpected SIGHUP stderr: %s", errBuf.String())
	}
	waitUntil(t, 2*time.Second, "oldAPI drained by SIGHUP PostWrite", func() bool { return !oldAPI.IsValid() })
	newAddr := fmt.Sprintf("127.0.0.1:%d", newPort)
	if got := r.Snapshot().BoundAddr; got != newAddr {
		t.Fatalf("BoundAddr after SIGHUP = %q, want %q", got, newAddr)
	}
	if conn, dialErr := net.DialTimeout("tcp", oldAddr, 200*time.Millisecond); dialErr == nil {
		_ = conn.Close()
		t.Fatalf("old listener %s still accepted new connection after SIGHUP rebind", oldAddr)
	}
	if code, _ := callEntryJSONRPC(t, f.client, "http://"+newAddr, "aria2.getVersion"); code != http.StatusOK {
		t.Fatalf("new unauthenticated listener RPC = %d, want 200", code)
	}
}

func assertDroppedPostWriteAndNilReloaderShutdown(t *testing.T, ctx context.Context, f *entryDaemonFixture) {
	t.Helper()
	r := f.daemon.reloader
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"api.enabled": true}), false, true); err != nil {
		t.Fatalf("re-enable api: %v", err)
	}
	droppedAPI := currentAPIHandler(r)
	rep, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"api.enabled": false}), false, true)
	if err != nil || rep.AfterResponseFlush == nil {
		t.Fatalf("disable api (dropped PostWrite): %+v err=%v", rep, err)
	}
	standaloneCfg := config.DefaultConfig()
	standaloneCfg.API.Enabled = true
	standaloneAPI, err := r.buildAPI(standaloneCfg)
	if err != nil || !standaloneAPI.IsValid() {
		t.Fatalf("buildAPI standalone: valid=%v err=%v", standaloneAPI != nil && standaloneAPI.IsValid(), err)
	}
	if err := f.stack.Shutdown(ctx); err != nil {
		t.Fatalf("stack.Shutdown: %v", err)
	}
	if droppedAPI.IsValid() {
		t.Fatal("retired API handler with dropped PostWrite was not shut down during entry-servers teardown")
	}
	rep.AfterResponseFlush()
	if err := shutdownTrackedAPIHandlers(ctx, &reloaderSlot{}, standaloneAPI); err != nil || standaloneAPI.IsValid() {
		t.Fatalf("nil-reloader fallback: valid=%v err=%v", standaloneAPI.IsValid(), err)
	}
	if err := shutdownTrackedAPIHandlers(ctx, &reloaderSlot{}, (*api.Handler)(nil)); err != nil {
		t.Fatalf("shutdownTrackedAPIHandlers nil initial: %v", err)
	}
}

func TestEntryReload_ListenerCommitFailureRollsBackEntryState(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	t.Run("disable-api-aria2-enable-qb-update-tr-and-webui", assertListenerCommitFailureRollbackDisableToEnable)
	t.Run("enable-api-aria2-tr-disable-qb-and-enable-webui", assertListenerCommitFailureRollbackEnableToDisable)
}

func assertListenerCommitFailureRollbackDisableToEnable(t *testing.T) {
	ctx := context.Background()
	uiDir1 := writeTestWebUIDir(t, filepath.Join(t.TempDir(), "ui-prev"), "webui-rollback-prev")
	uiDir2 := writeTestWebUIDir(t, filepath.Join(t.TempDir(), "ui-next"), "webui-rollback-next")
	yamlBody := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec-prev
  cors_allow_origin: "*"
webui:
  enabled: true
  dir: %q
api:
  enabled: true
  enable_metrics: true
  enable_pprof: false
compat:
  aria2:
    enabled: true
    secret: aria2-prev
  qbittorrent:
    enabled: false
    username: admin
    password: qb-prev
  transmission:
    enabled: true
    username: admin
    password: tr-prev
bt:
  enabled: false
`, uiDir1)
	f := startEntryDaemon(t, yamlBody, nil, true)
	r := f.daemon.reloader
	base := "http://" + r.Snapshot().BoundAddr

	r.mu.Lock()
	origAPI := r.apiHandler
	origAria2 := r.compat.deps.aria2Handler
	origTR := r.compat.deps.trHandler
	nextCfg := cloneConfig(r.active.Config)
	nextCfg.Server.ListenPort = reserveEphemeralPort(t)
	nextCfg.Server.CORSAllowOrigin = "https://rollback-next.example"
	nextCfg.API.Enabled = false
	nextCfg.WebUI.Dir = uiDir2
	nextCfg.Compat.Aria2.Enabled = false
	nextCfg.Compat.QBittorrent.Enabled = true
	nextCfg.Compat.Transmission.PathPrefix = "/tr-next"
	staged, err := r.prepareEntryReloadLocked(ctx, &nextCfg, false)
	if err != nil {
		r.mu.Unlock()
		t.Fatalf("prepareEntryReloadLocked: %v", err)
	}
	if staged == nil || staged.prepared == nil {
		r.mu.Unlock()
		t.Fatalf("expected non-nil staged.prepared")
	}
	// Deterministically fail commitPreparedListener(!clearingAuth) while the live server stays running.
	staged.prepared.Abort()
	postWrite, tlsReloaded, commitErr := r.commitEntryReloadLocked(staged, &nextCfg)
	gotAPI := r.apiHandler
	gotAria2 := r.compat.deps.aria2Handler
	gotQB := r.compat.deps.qbHandler
	gotTR := r.compat.deps.trHandler
	retiredAPIs := len(r.retiredAPIs)
	retiredCompat := len(r.compat.retired)
	r.mu.Unlock()

	if commitErr == nil || postWrite != nil || tlsReloaded {
		t.Fatalf("commitEntryReloadLocked = (postWrite=%v, tls=%v, err=%v), want (nil, false, non-nil err)",
			postWrite != nil, tlsReloaded, commitErr)
	}
	if gotAPI != origAPI || gotAria2 != origAria2 || gotQB != nil || gotTR != origTR {
		t.Fatalf("live handlers not rolled back: api=%v aria2=%v qb=%v tr=%v",
			gotAPI == origAPI, gotAria2 == origAria2, gotQB == nil, gotTR == origTR)
	}
	if retiredAPIs != 0 || retiredCompat != 0 {
		t.Fatalf("retired queues polluted after rollback: api=%d compat=%d", retiredAPIs, retiredCompat)
	}

	if st, _ := doV1HTTP(t, f.client, http.MethodGet, base+"/kakera/api/v1/version", "sec-prev", ""); st != http.StatusOK {
		t.Fatalf("native API broken after rollback: status=%d, want 200", st)
	}
	if st, _, body := doEntryHTTP(t, f.client, http.MethodGet, base+"/", nil, ""); st != http.StatusOK || !strings.Contains(body, "webui-rollback-prev") {
		t.Fatalf("WebUI not preserved after rollback: (%d, %q)", st, body)
	}
	if code, out := callEntryJSONRPC(t, f.client, base, "aria2.getVersion", "token:aria2-prev"); code != http.StatusOK || out["error"] != nil {
		t.Fatalf("aria2 broken after rollback: (%d, %v)", code, out)
	}
	if st, _, body := doEntryHTTP(t, f.client, http.MethodPost, base+"/api/v2/auth/login", nil, ""); st == http.StatusOK || strings.TrimSpace(body) == "Ok." {
		t.Fatalf("qBittorrent leaked onto gateway after rollback: (%d, %q)", st, body)
	}
	if st, _, _ := trHandshakeAndCall(t, f.client, base+"/transmission/rpc", "admin", "tr-prev", "", "session-get", nil); st != http.StatusConflict {
		t.Fatalf("transmission old mount broken after rollback: status=%d, want 409", st)
	}
	if st, _, _ := trHandshakeAndCall(t, f.client, base+"/tr-next/transmission/rpc", "admin", "tr-prev", "", "session-get", nil); st == http.StatusConflict || st == http.StatusOK {
		t.Fatalf("transmission next mount leaked after rollback: status=%d", st)
	}
	if _, hdr, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/healthz", nil, ""); hdr.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("CORS not rolled back: ACAO=%q, want *", hdr.Get("Access-Control-Allow-Origin"))
	}
}

func assertListenerCommitFailureRollbackEnableToDisable(t *testing.T) {
	ctx := context.Background()
	uiDirNext := writeTestWebUIDir(t, filepath.Join(t.TempDir(), "ui-next"), "webui-rollback-enabled")
	yamlBody := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec-prev
  cors_allow_origin: "*"
webui:
  enabled: false
api:
  enabled: false
compat:
  aria2:
    enabled: false
    secret: aria2-next
  qbittorrent:
    enabled: true
    username: admin
    password: qb-prev
  transmission:
    enabled: false
    username: admin
    password: tr-next
bt:
  enabled: false
`
	f := startEntryDaemon(t, yamlBody, nil, true)
	r := f.daemon.reloader
	base := "http://" + r.Snapshot().BoundAddr

	r.mu.Lock()
	origQB := r.compat.deps.qbHandler
	nextCfg := cloneConfig(r.active.Config)
	nextCfg.Server.ListenPort = reserveEphemeralPort(t)
	nextCfg.API.Enabled = true
	nextCfg.WebUI.Enabled = true
	nextCfg.WebUI.Dir = uiDirNext
	nextCfg.Compat.Aria2.Enabled = true
	nextCfg.Compat.QBittorrent.Enabled = false
	nextCfg.Compat.Transmission.Enabled = true
	staged, err := r.prepareEntryReloadLocked(ctx, &nextCfg, false)
	if err != nil {
		r.mu.Unlock()
		t.Fatalf("prepareEntryReloadLocked: %v", err)
	}
	staged.prepared.Abort()
	postWrite, tlsReloaded, commitErr := r.commitEntryReloadLocked(staged, &nextCfg)
	gotAPI := r.apiHandler
	gotAria2 := r.compat.deps.aria2Handler
	gotQB := r.compat.deps.qbHandler
	gotTR := r.compat.deps.trHandler
	retiredAPIs := len(r.retiredAPIs)
	retiredCompat := len(r.compat.retired)
	r.mu.Unlock()

	if commitErr == nil || postWrite != nil || tlsReloaded {
		t.Fatalf("commitEntryReloadLocked = (postWrite=%v, tls=%v, err=%v), want (nil, false, non-nil err)",
			postWrite != nil, tlsReloaded, commitErr)
	}
	if gotAPI != nil || gotAria2 != nil || gotQB != origQB || gotTR != nil {
		t.Fatalf("live handlers not rolled back: api=%v aria2=%v qb=%v tr=%v",
			gotAPI == nil, gotAria2 == nil, gotQB == origQB, gotTR == nil)
	}
	if retiredAPIs != 0 || retiredCompat != 0 {
		t.Fatalf("retired queues polluted after rollback: api=%d compat=%d", retiredAPIs, retiredCompat)
	}

	if st, _ := doV1HTTP(t, f.client, http.MethodGet, base+"/kakera/api/v1/version", "sec-prev", ""); st != http.StatusNotFound {
		t.Fatalf("native API leaked after rollback: status=%d, want 404", st)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/", nil, ""); st != http.StatusNotFound {
		t.Fatalf("WebUI leaked after rollback: status=%d, want 404", st)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodPost, base+"/jsonrpc", nil, `{}`); st != http.StatusNotFound {
		t.Fatalf("aria2 leaked after rollback: status=%d, want 404", st)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodPost, base+"/transmission/rpc", nil, `{}`); st != http.StatusNotFound {
		t.Fatalf("transmission leaked after rollback: status=%d, want 404", st)
	}
	if st, _, _ := doEntryHTTP(t, f.client, http.MethodGet, base+"/api/v2/app/version", nil, ""); st != http.StatusForbidden {
		t.Fatalf("qBittorrent broken after rollback: status=%d, want 403", st)
	}
}
