//go:build e2e

package conformance

import (
	"bytes"
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/webui"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
	"go.uber.org/goleak"
)

type webuiFullEnvOptions struct {
	secret                string
	enableAPIV2           bool
	initialProxyRules     []sys.ProxyRule
	readOnlyGlobalOptions map[string]string
}

type webuiFullEnv struct {
	t             *testing.T
	sfs           *osfs.ScopedFS
	stateDir      pathalg.LocalDir
	downloadDir   pathalg.LocalDir
	store         *sqlite.Store
	drivers       *v2ProtocolDrivers
	eng           *engine.Engine
	apiHandler    *api.Handler
	rpcSrv        *aria2rpc.Server
	httpSrv       *httptest.Server
	fileSrv       *fileServerFixture
	transport     *http.Transport
	httpClient    *http.Client
	secret        string
	shutdownCount *atomic.Int32
}

func defaultWebUIReadOnlyOptions() map[string]string {
	return map[string]string{
		"listen-port":          "26881",
		"enable-dht":           "true",
		"enable-peer-exchange": "true",
		"bt-enable-lpd":        "false",
		"peer-id-prefix":       "-KK0100-",
		"peer-agent":           "Kakera/0.1.0",
		"no-proxy":             "localhost,127.0.0.1",
		"log-level":            "info",
	}
}

func newWebUIFullEnv(t *testing.T, opts webuiFullEnvOptions) *webuiFullEnv {
	t.Helper()
	ctx := context.Background()
	sfs := osfs.NewScopedFS()
	stateDir, downloadDir := prepareEnvDirs(t, sfs)
	clk := sys.NewRealClock()
	ent := sys.NewCryptoEntropy()

	env := &webuiFullEnv{
		t:             t,
		sfs:           sfs,
		stateDir:      stateDir,
		downloadDir:   downloadDir,
		secret:        opts.secret,
		shutdownCount: &atomic.Int32{},
	}
	setupOK := false
	defer func() {
		if !setupOK {
			env.close()
		}
	}()

	env.store = openEnvStore(t, ctx, sfs, stateDir)
	t.Cleanup(env.closeStore)

	env.drivers = buildV2Drivers(t, sfs, clk, v2EnvOptions{
		secret:            opts.secret,
		initialProxyRules: opts.initialProxyRules,
	})
	t.Cleanup(env.closeDrivers)

	env.eng = startV2Engine(t, ctx, sfs, env.store, clk, ent, downloadDir, env.drivers)
	t.Cleanup(env.closeEngine)

	startWebUIFullServers(t, env, opts)

	env.httpSrv = httptest.NewServer(env.rpcSrv.Handler())
	t.Cleanup(env.closeHTTPServer)

	env.fileSrv = newFileServerFixture()
	t.Cleanup(env.closeFileServer)

	env.transport = &http.Transport{}
	env.httpClient = &http.Client{Transport: env.transport, Timeout: 10 * time.Second}
	t.Cleanup(env.closeTransport)

	setupOK = true
	return env
}

func startWebUIFullServers(
	t *testing.T,
	env *webuiFullEnv,
	opts webuiFullEnvOptions,
) {
	t.Helper()
	uiHandler, err := webui.NewHandler(webui.Config{DefaultLocale: "en"})
	if err != nil {
		t.Fatalf("webui.NewHandler: %v", err)
	}

	var nativeAPI http.Handler
	if opts.enableAPIV2 {
		env.apiHandler = buildWebUIAPIHandler(t, env.eng, env.drivers, opts.secret)
		t.Cleanup(env.closeAPIHandler)
		nativeAPI = env.apiHandler
	}

	var rpcSec secret.Box
	if opts.secret != "" {
		rpcSec = secret.New(opts.secret)
	}
	rpcSrv, err := aria2rpc.NewServer(aria2rpc.Config{
		Engine:                env.eng,
		Secret:                rpcSec,
		CORSAllowOrigin:       aria2rpc.DefaultCORSAllowOrigin,
		BuildVersion:          testBuildVersion,
		Logger:                slog.New(slog.DiscardHandler),
		NativeAPI:             nativeAPI,
		WebUI:                 uiHandler,
		ReadOnlyGlobalOptions: opts.readOnlyGlobalOptions,
		OnShutdown: func(bool) {
			env.shutdownCount.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("aria2rpc.NewServer: %v", err)
	}
	env.rpcSrv = rpcSrv
	t.Cleanup(env.closeRPCServer)
}

func buildWebUIAPIHandler(
	t *testing.T,
	eng *engine.Engine,
	drivers *v2ProtocolDrivers,
	secretStr string,
) *api.Handler {
	t.Helper()
	var apiSec secret.Box
	if secretStr != "" {
		apiSec = secret.New(secretStr)
	}
	h, err := api.NewHandler(api.Config{
		Engine:               eng,
		Secret:               apiSec,
		ProxyRuleStore:       &ruleProxyStoreAdapter{router: drivers.ruleRouter},
		DiskMetricsFunc:      diskMetricsBridge(drivers.sinkFactory),
		EnableMetrics:        true,
		MetricsRequireAuth:   apiSec.IsValid(),
		EnablePprof:          false,
		CORSAllowOrigin:      aria2rpc.DefaultCORSAllowOrigin,
		BuildVersion:         testV2BuildVersion,
		Logger:               slog.New(slog.DiscardHandler),
		SSEKeepaliveInterval: algebraic.FromStdDuration(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("api.NewHandler: %v", err)
	}
	return h
}

func (e *webuiFullEnv) closeTransport() {
	if e == nil || e.transport == nil {
		return
	}
	tr := e.transport
	e.transport = nil
	tr.CloseIdleConnections()
}

func (e *webuiFullEnv) closeAPIHandler() {
	if e == nil || e.apiHandler == nil {
		return
	}
	h := e.apiHandler
	e.apiHandler = nil
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Shutdown(ctx); err != nil {
		e.t.Errorf("apiHandler.Shutdown: %v", err)
	}
}

func (e *webuiFullEnv) closeRPCServer() {
	if e == nil || e.rpcSrv == nil {
		return
	}
	srv := e.rpcSrv
	e.rpcSrv = nil
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		e.t.Errorf("rpcSrv.Shutdown: %v", err)
	}
}

func (e *webuiFullEnv) closeHTTPServer() {
	if e == nil || e.httpSrv == nil {
		return
	}
	srv := e.httpSrv
	e.httpSrv = nil
	srv.Close()
}

func (e *webuiFullEnv) closeEngine() {
	if e == nil || e.eng == nil {
		return
	}
	eng := e.eng
	e.eng = nil
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := eng.Close(ctx); err != nil {
		e.t.Errorf("eng.Close: %v", err)
	}
}

func (e *webuiFullEnv) closeDrivers() {
	if e == nil || e.drivers == nil {
		return
	}
	d := e.drivers
	e.drivers = nil
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d.closeAll(e.t, ctx)
}

func (e *webuiFullEnv) closeStore() {
	if e == nil || e.store == nil {
		return
	}
	s := e.store
	e.store = nil
	if err := s.Close(); err != nil {
		e.t.Errorf("store.Close: %v", err)
	}
}

func (e *webuiFullEnv) closeFileServer() {
	if e == nil || e.fileSrv == nil {
		return
	}
	fs := e.fileSrv
	e.fileSrv = nil
	fs.releaseAll()
	fs.close()
}

func (e *webuiFullEnv) close() {
	if e == nil {
		return
	}
	if e.fileSrv != nil {
		e.fileSrv.releaseAll()
	}
	e.closeTransport()
	e.closeAPIHandler()
	e.closeRPCServer()
	e.closeHTTPServer()
	e.closeEngine()
	e.closeDrivers()
	e.closeStore()
	e.closeFileServer()
}

func (e *webuiFullEnv) apiRequest(method, path string, body []byte, token string) (int, http.Header, []byte) {
	e.t.Helper()
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, e.httpSrv.URL+path, reader)
	if err != nil {
		e.t.Fatalf("NewRequest(%s %s): %v", method, path, err)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := e.httpClient.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatalf("ReadAll(%s %s): %v", method, path, err)
	}
	return resp.StatusCode, resp.Header.Clone(), raw
}

func callWebUIFullRPC[T any](e *webuiFullEnv, id any, method string, params ...any) T {
	e.t.Helper()
	allParams := make([]any, 0, len(params)+1)
	if e.secret != "" && strings.HasPrefix(method, "aria2.") {
		allParams = append(allParams, "token:"+e.secret)
	}
	allParams = append(allParams, params...)
	rawReq, err := jsonv2.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  allParams,
	})
	if err != nil {
		e.t.Fatalf("marshal RPC %s: %v", method, err)
	}
	code, _, body := e.apiRequest(http.MethodPost, "/jsonrpc", rawReq, "")
	if code != http.StatusOK {
		e.t.Fatalf("%s HTTP status = %d, body=%s", method, code, string(body))
	}
	env := mustDecodeJSONInto[rpcEnvelope](e.t, body)
	if env.Error != nil {
		e.t.Fatalf("%s RPC error: %+v", method, env.Error)
	}
	return mustDecodeJSONInto[T](e.t, env.Result)
}

func (e *webuiFullEnv) readDownloadedFile(rel string) ([]byte, string) {
	e.t.Helper()
	dest, err := pathalg.ParseLocalRootedDestFor(rel, osfs.HostLocalPathFlavor())
	if err != nil {
		e.t.Fatalf("ParseLocalRootedDestFor(%q): %v", rel, err)
	}
	var data []byte
	if err := e.sfs.WithRoot(e.downloadDir, func(root ports.RootHandle) error {
		var rErr error
		data, rErr = root.ReadFile(dest)
		return rErr
	}); err != nil {
		e.t.Fatalf("read downloaded file %q: %v", rel, err)
	}
	return data, sha256Hex(data)
}

func (e *webuiFullEnv) assertFileAbsent(rel string) {
	e.t.Helper()
	dest, err := pathalg.ParseLocalRootedDestFor(rel, osfs.HostLocalPathFlavor())
	if err != nil {
		e.t.Fatalf("ParseLocalRootedDestFor(%q): %v", rel, err)
	}
	err = e.sfs.WithRoot(e.downloadDir, func(root ports.RootHandle) error {
		_, rErr := root.ReadFile(dest)
		return rErr
	})
	if err == nil {
		e.t.Fatalf("expected unselected file %q to be absent on disk, but read succeeded", rel)
	}
}

func TestBuiltInWebUI_FullStackBrowserE2E(t *testing.T) {
	defer goleak.VerifyNone(t)
	chromeBin := findChromeBinary(t)

	env := newWebUIFullEnv(t, webuiFullEnvOptions{
		secret:                testRPCSecret,
		enableAPIV2:           true,
		initialProxyRules:     mustBuildInitialProxyRules(t),
		readOnlyGlobalOptions: defaultWebUIReadOnlyOptions(),
	})
	defer env.close()

	browser := startAriaNgBrowser(t, chromeBin)
	defer browser.close()

	verifyWebUIAuthAndLiveTransports(t, browser, env)
	verifyWebUIDownloadsQueueAndBulk(t, browser, env)
	verifyWebUIHTTPDetailAndHotSwap(t, browser, env)
	verifyWebUIBTUploadFiltersAndDetail(t, browser, env)
	verifyWebUIDetailDrawerAutoCloseOnNav(t, browser, "detail-http.bin")
	verifyWebUIGlobalSettingsAndPersistence(t, browser, env)
	verifyWebUIStatusDiagnosticsAndShutdownCancel(t, browser, env)
	verifyWebUIWrongSecretSessionResetAndRecovery(t, browser, env)

	browser.assertCleanAndOffline()
}

func TestBuiltInWebUI_GracefulDegradationNoAPIV2E2E(t *testing.T) {
	defer goleak.VerifyNone(t)
	chromeBin := findChromeBinary(t)

	env := newWebUIFullEnv(t, webuiFullEnvOptions{
		secret:                testRPCSecret,
		enableAPIV2:           false,
		readOnlyGlobalOptions: defaultWebUIReadOnlyOptions(),
	})
	defer env.close()

	for _, path := range []string{"/api/v2/health", "/api/v2/version", "/metrics"} {
		code, hdr, body := env.apiRequest(http.MethodGet, path, nil, env.secret)
		if code != http.StatusNotFound {
			t.Fatalf("disabled %s = %d (ct=%q body=%q), want 404", path, code, hdr.Get("Content-Type"), string(body))
		}
		if strings.Contains(strings.ToLower(hdr.Get("Content-Type")), "text/html") {
			t.Fatalf("disabled %s unexpectedly returned HTML fallback: %q", path, hdr.Get("Content-Type"))
		}
	}

	browser := startAriaNgBrowser(t, chromeBin)
	defer browser.close()

	_ = browser.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": fmt.Sprintf(`sessionStorage.setItem('kakera_rpc_secret', %q);`, testRPCSecret),
	})
	browser.navigate(env.httpSrv.URL + "/")

	browser.waitFor(browserStepTimeout, "RPC-only WebUI connected via authenticated WebSocket",
		`document.getElementById('version-badge') && `+
			`document.getElementById('version-badge').textContent.includes('1.37.0-Kakera') && `+
			`window.kakera && window.kakera.state.capabilities.apiV2 === false && `+
			`window.kakera.state.wsState === 'authed' && `+
			`document.getElementById('transport-pill').textContent.trim() === 'WS'`)

	assertNoWebUIAlert(t, browser, "RPC-only initial connect")
	if !browser.evalBool(`document.getElementById('task-state-filter').classList.contains('hidden')`) {
		t.Fatalf("#task-state-filter should stay hidden when API v2 is disabled")
	}

	verifyDegradedDownloadAndPages(t, browser, env)
	browser.assertCleanAndOffline()
}

func verifyDegradedDownloadAndPages(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	payload := makeDeterministicPayload(0x41, 32<<10)
	dlURL := env.fileSrv.addStatic("/degraded/rpc-only.bin", payload, "")
	submitWebUIAddURI(browser, dlURL, "rpc-only.bin", false)

	browser.waitFor(browserStepTimeout, "rpc-only.bin completed",
		`Array.from(document.querySelectorAll('.task-card')).some(c => c.textContent.includes('rpc-only.bin') && `+
			`c.querySelector('.badge') && c.querySelector('.badge').textContent.trim().toLowerCase() === 'complete')`)
	if _, gotHash := env.readDownloadedFile("rpc-only.bin"); gotHash != sha256Hex(payload) {
		t.Fatalf("rpc-only.bin SHA-256 = %s, want %s", gotHash, sha256Hex(payload))
	}

	clickTaskCardDetailsByName(browser, "rpc-only.bin")
	browser.waitFor(browserStepTimeout, "degraded detail drawer open",
		`Boolean(document.querySelector('.detail-root.detail-open')) && `+
			`document.getElementById('detail-drawer-title').textContent.includes('rpc-only.bin')`)
	clickDetailTab(browser, "uris")
	browser.waitFor(browserStepTimeout, "Hot-Swap unavailable notice when API v2 disabled",
		`Boolean(document.querySelector('.hotswap-unavailable'))`)
	closeDetailDrawer(browser)

	clickTopNavView(browser, "settings")
	browser.waitFor(browserStepTimeout, "settings nav ready", `Boolean(document.querySelector('[data-settings-section="proxy-rules"]'))`)
	clickSettingsSection(browser, "proxy-rules")
	browser.waitFor(browserStepTimeout, "proxy rules disabled notice",
		`Boolean(document.querySelector('#view-settings .settings-notice')) && !document.querySelector('#view-settings .proxy-row')`)

	clickSettingsSection(browser, "readonly")
	browser.waitFor(browserStepTimeout, "8 Plane-2 read-only keys rendered without API v2",
		`document.querySelectorAll('.settings-readonly-list .settings-readonly-item').length === 8 && `+
			`!document.querySelector('[data-rt-readonly-guide]') && `+
			`!document.querySelector('.settings-readonly-list input, .settings-readonly-list select, .settings-readonly-list textarea')`)

	clickSettingsSection(browser, "rt-log")
	browser.waitFor(browserStepTimeout, "rt-log disabled notice without API v2",
		`Boolean(document.querySelector('#view-settings .rt-section .settings-notice')) && !document.querySelector('#view-settings .rt-field')`)

	clickTopNavView(browser, "status")
	browser.waitFor(browserStepTimeout, "degraded status page rendered",
		`document.getElementById('view-status').textContent.includes('/healthz OK') && `+
			`document.querySelectorAll('#view-status .state-bar-item').length === 3 && `+
			`document.querySelectorAll('#view-status .diag-notice').length >= 2`)
	assertNoWebUIAlert(t, browser, "RPC-only degraded navigation")
}

func verifyWebUIAuthAndLiveTransports(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	browser.navigate(env.httpSrv.URL + "/")
	browser.waitFor(browserStepTimeout, "unauthenticated error banner",
		`document.getElementById('alert-banner') && !document.getElementById('alert-banner').classList.contains('hidden')`)

	_ = browser.evalAny(fmt.Sprintf(`(() => {
		const inp = document.getElementById('rpc-secret');
		inp.value = %q;
		document.getElementById('btn-save-secret').click();
	})()`, env.secret))

	browser.waitFor(browserStepTimeout, "authenticated WS + SSE transports active",
		`document.getElementById('version-badge') && `+
			`document.getElementById('version-badge').textContent.includes('1.37.0-Kakera') && `+
			`window.kakera && window.kakera.state.wsState === 'authed' && `+
			`window.kakera.state.sseState === 'open' && `+
			`window.kakera.state.capabilities.apiV2 === true && `+
			`window.kakera.state.capabilities.hasSSE === true && `+
			`window.kakera.state.capabilities.hasHotswap === true && `+
			`window.kakera.state.capabilities.hasProxyRules === true && `+
			`window.kakera.state.capabilities.hasMetrics === true && `+
			`document.getElementById('transport-pill').textContent.trim() === 'SSE' && `+
			`document.getElementById('transport-pill').classList.contains('badge-ok')`)

	assertNoWebUIAlert(t, browser, "authenticated SSE/WS startup")
}

func verifyWebUIDownloadsQueueAndBulk(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	alphaPayload := makeDeterministicPayload(0x11, 64<<10)
	alphaURL := env.fileSrv.addStatic("/webui/alpha-done.bin", alphaPayload, "")
	submitWebUIAddURI(browser, alphaURL, "alpha-done.bin", false)
	browser.waitFor(browserStepTimeout, "alpha-done.bin completed",
		`Array.from(document.querySelectorAll('.task-card')).some(c => c.textContent.includes('alpha-done.bin') && `+
			`c.querySelector('.badge') && c.querySelector('.badge').textContent.trim().toLowerCase() === 'complete')`)
	if _, gotHash := env.readDownloadedFile("alpha-done.bin"); gotHash != sha256Hex(alphaPayload) {
		t.Fatalf("alpha-done.bin SHA-256 = %s, want %s", gotHash, sha256Hex(alphaPayload))
	}

	qNames := []string{"queue-a.bin", "queue-b.bin", "queue-c.bin"}
	for i, name := range qNames {
		p := makeDeterministicPayload(byte(0x21+i), 32<<10)
		u := env.fileSrv.addStatic("/webui/"+name, p, "")
		submitWebUIAddURI(browser, u, name, true)
	}
	clickTasksFilterTab(browser, "waiting")
	browser.waitFor(browserStepTimeout, "3 paused tasks in waiting tab",
		`document.querySelectorAll('.task-card').length === 3 && `+
			`Array.from(document.querySelectorAll('.task-card .badge')).every(b => b.textContent.trim().toLowerCase() === 'paused')`)
	for _, name := range qNames {
		if recs := env.fileSrv.recordedFor("/webui/" + name); len(recs) != 0 {
			t.Fatalf("Download Later task %s fetched file while paused: %+v", name, recs)
		}
	}

	verifyWebUIQueuePositionControls(t, browser)
	verifyWebUIBatchMulticallAndGlobalBulk(t, browser, env)
}

func verifyWebUIQueuePositionControls(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()
	waitVisibleTaskOrder(browser, []string{"queue-a.bin", "queue-b.bin", "queue-c.bin"})

	clickTaskCardActionByName(browser, "queue-c.bin", "queue-top")
	waitVisibleTaskOrder(browser, []string{"queue-c.bin", "queue-a.bin", "queue-b.bin"})

	clickTaskCardActionByName(browser, "queue-c.bin", "queue-down")
	waitVisibleTaskOrder(browser, []string{"queue-a.bin", "queue-c.bin", "queue-b.bin"})

	clickTaskCardActionByName(browser, "queue-c.bin", "queue-up")
	waitVisibleTaskOrder(browser, []string{"queue-c.bin", "queue-a.bin", "queue-b.bin"})

	clickTaskCardActionByName(browser, "queue-c.bin", "queue-bottom")
	waitVisibleTaskOrder(browser, []string{"queue-a.bin", "queue-b.bin", "queue-c.bin"})
	assertNoWebUIAlert(t, browser, "queue position controls")
}

func verifyWebUIBatchMulticallAndGlobalBulk(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	toggleTaskCheckboxByName(browser, "queue-a.bin", true)
	toggleTaskCheckboxByName(browser, "queue-b.bin", true)
	browser.waitFor(browserStepTimeout, "2 tasks selected in bulk bar",
		`!document.querySelector('.bulk-selected-actions').classList.contains('hidden') && `+
			`document.querySelector('.bulk-selected-count').textContent.includes('2')`)
	_ = browser.evalAny(`document.getElementById('btn-bulk-resume').click()`)

	clickTasksFilterTab(browser, "all")
	browser.waitFor(browserStepTimeout, "batch-resumed queue-a.bin and queue-b.bin completed",
		`['queue-a.bin', 'queue-b.bin'].every(name => Array.from(document.querySelectorAll('.task-card')).some(`+
			`c => c.textContent.includes(name) && c.querySelector('.badge').textContent.trim().toLowerCase() === 'complete'))`)

	gatedPayload := makeDeterministicPayload(0x29, 128<<10)
	gatedURL, gate := env.fileSrv.addGated("/webui/bulk-gated.bin", gatedPayload, 32<<10)
	defer gate.release()
	_ = callWebUIFullRPC[string](env, "bulk-add", "aria2.addUri", []string{gatedURL}, map[string]any{
		"out":                       "bulk-gated.bin",
		"split":                     "1",
		"max-connection-per-server": "1",
	})
	gate.waitPrefix(t, browserStepTimeout)
	browser.waitFor(browserStepTimeout, "bulk-gated.bin active in task list",
		`Array.from(document.querySelectorAll('.task-card')).some(c => c.textContent.includes('bulk-gated.bin') && `+
			`c.querySelector('.badge').textContent.trim().toLowerCase() === 'active')`)

	_ = browser.evalAny(`document.getElementById('btn-pause-all').click()`)
	browser.waitFor(browserStepTimeout, "bulk-gated.bin paused via pauseAll",
		`Array.from(document.querySelectorAll('.task-card')).some(c => c.textContent.includes('bulk-gated.bin') && `+
			`c.querySelector('.badge').textContent.trim().toLowerCase() === 'paused')`)

	gate.release()
	_ = browser.evalAny(`document.getElementById('btn-resume-all').click()`)
	browser.waitFor(browserStepTimeout, "bulk-gated.bin and queue-c.bin completed via unpauseAll",
		`['bulk-gated.bin', 'queue-c.bin'].every(name => Array.from(document.querySelectorAll('.task-card')).some(`+
			`c => c.textContent.includes(name) && c.querySelector('.badge').textContent.trim().toLowerCase() === 'complete'))`)

	_ = browser.evalAny(`document.getElementById('btn-purge').click()`)
	browser.waitFor(browserStepTimeout, "purge stopped danger confirm modal open",
		`Boolean(document.querySelector('#confirm-dialog-mount .modal-dialog')) && `+
			`Boolean(document.querySelector('#confirm-dialog-mount .modal-footer .btn-danger-solid'))`)
	_ = browser.evalAny(`document.querySelector('#confirm-dialog-mount .modal-footer .btn-danger-solid').click()`)
	browser.waitFor(browserStepTimeout, "stopped tasks purged via purgeDownloadResult",
		`!document.querySelector('#confirm-dialog-mount .modal-dialog') && `+
			`document.getElementById('tab-count-stopped').textContent.trim() === '0' && `+
			`document.querySelectorAll('.task-card').length === 0`)
	assertNoWebUIAlert(t, browser, "batch multicall and global bulk actions")
}

func verifyWebUIHTTPDetailAndHotSwap(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	const (
		httpName    = "detail-http.bin"
		headerName  = "X-HotSwap-Auth"
		headerValue = "webui-e2e-fresh-token"
		freshPath   = "/webui/hotswap-fresh.bin"
	)
	payload := makeDeterministicPayload(0x31, 2<<20)
	stalledURL, stalledGate := env.fileSrv.addGated("/webui/detail-http-stalled.bin", payload, (1<<20)+(64<<10))
	defer stalledGate.release()

	freshSrv := newAuthSwapServerFixture(freshPath, headerName, headerValue, payload)
	defer freshSrv.close()
	freshURL := freshSrv.url(freshPath)

	gid := callWebUIFullRPC[string](env, "detail-http-add", "aria2.addUri", []string{stalledURL}, map[string]any{
		"out":                       httpName,
		"split":                     "1",
		"max-connection-per-server": "1",
	})
	stalledGate.waitPrefix(t, browserStepTimeout)
	browser.waitFor(browserStepTimeout, "active detail-http.bin card",
		fmt.Sprintf(`Boolean(document.querySelector('.task-card[data-gid=%q]')) && `+
			`document.querySelector('.task-card[data-gid=%q] .badge').textContent.trim().toLowerCase() === 'active'`, gid, gid))

	clickTaskCardDetailsByName(browser, httpName)
	browser.waitFor(browserStepTimeout, "HTTP task detail drawer open",
		fmt.Sprintf(`Boolean(document.querySelector('.detail-root.detail-open')) && `+
			`document.getElementById('detail-drawer-title').textContent.trim() === %q && `+
			`Boolean(document.querySelector('.detail-body .detail-kv-grid'))`, httpName))

	if browser.evalBool(`Boolean(document.querySelector('[data-detail-tab="peers"]'))`) {
		t.Fatalf("HTTP task detail unexpectedly displayed BT Peers tab")
	}
	if browser.evalBool(`Boolean(document.querySelector('[data-bt-meta="true"]'))`) {
		t.Fatalf("HTTP task detail unexpectedly displayed BT metadata card")
	}
	overviewText := browser.evalString(`document.querySelector('.detail-body').textContent`)
	if !strings.Contains(overviewText, "HTTP") || strings.Contains(overviewText, "NaN") {
		t.Fatalf("HTTP task Overview unexpected: %s", overviewText)
	}

	verifyHTTPDetailServersPiecesAndOptions(t, browser, env, gid)
	verifyHTTPDetailChangeURIAndHotSwap(t, browser, env, gid, freshURL, headerName+": "+headerValue)

	if freshSrv.authedHits.Load() < 1 || freshSrv.unauthHits.Load() != 0 {
		t.Fatalf("hot-swap server hits: authed=%d unauth=%d, want >=1 and 0",
			freshSrv.authedHits.Load(), freshSrv.unauthHits.Load())
	}
	if _, gotHash := env.readDownloadedFile(httpName); gotHash != sha256Hex(payload) {
		t.Fatalf("%s SHA-256 = %s, want %s", httpName, gotHash, sha256Hex(payload))
	}
	closeDetailDrawer(browser)
	assertNoWebUIAlert(t, browser, "HTTP detail drawer and hot-swap")
}

func verifyHTTPDetailServersPiecesAndOptions(
	t *testing.T,
	browser *ariaNgBrowserSession,
	env *webuiFullEnv,
	gid string,
) {
	t.Helper()
	clickDetailTab(browser, "servers")
	browser.waitFor(browserStepTimeout, "active server connection in Servers tab",
		`document.querySelectorAll('.detail-body .detail-table tbody tr').length >= 1 && `+
			`document.querySelector('.detail-body').textContent.includes('detail-http-stalled.bin')`)

	clickDetailTab(browser, "pieces")
	browser.waitFor(browserStepTimeout, "HTTP piece grid cells",
		`document.querySelectorAll('.piece-grid .piece-cell').length >= 2 && `+
			`document.querySelectorAll('.piece-grid .piece-cell.piece-done').length >= 1`)
	if strings.Contains(browser.evalString(`document.querySelector('.detail-body').textContent`), "NaN") {
		t.Fatalf("Pieces tab rendered NaN")
	}

	clickDetailTab(browser, "options")
	browser.waitFor(browserStepTimeout, "Task Options fields rendered",
		`Boolean(document.getElementById('detail-opt-dir')) && `+
			`Boolean(document.getElementById('detail-opt-out')) && `+
			`Boolean(document.getElementById('detail-opt-max-download-limit'))`)

	if !browser.evalBool(`document.getElementById('detail-opt-dir').disabled && document.getElementById('detail-opt-out').disabled`) {
		t.Fatalf("active HTTP task with partial data did not disable immutable dir/out inputs")
	}

	_ = browser.evalAny(`(() => {
		const keyInp = document.querySelector('.detail-custom-add input[aria-label="Custom option key"]');
		const valInp = document.querySelector('.detail-custom-add input[aria-label="Custom option value"]');
		keyInp.value = 'rpc-secret';
		keyInp.dispatchEvent(new Event('input', { bubbles: true }));
		valInp.value = 'blocked';
		valInp.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('.detail-custom-add button').click();
	})()`)
	browser.waitFor(browserStepTimeout, "forbidden task custom key error",
		`Boolean(document.querySelector('.detail-inline-error')) && `+
			`document.querySelector('.detail-inline-error').textContent.includes('rpc-secret')`)

	_ = browser.evalAny(`(() => {
		const lim = document.getElementById('detail-opt-max-download-limit');
		lim.value = '2M';
		lim.dispatchEvent(new Event('input', { bubbles: true }));
		const keyInp = document.querySelector('.detail-custom-add input[aria-label="Custom option key"]');
		const valInp = document.querySelector('.detail-custom-add input[aria-label="Custom option value"]');
		keyInp.value = 'webui-task-tag';
		keyInp.dispatchEvent(new Event('input', { bubbles: true }));
		valInp.value = 'e2e-http';
		valInp.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('.detail-custom-add button').click();
	})()`)
	browser.waitFor(browserStepTimeout, "task options dirty bar visible",
		`Boolean(document.querySelector('.detail-dirty-bar')) && `+
			`Boolean(document.querySelector('.detail-custom-row[data-opt-key="webui-task-tag"]'))`)
	_ = browser.evalAny(`document.querySelector('.detail-dirty-bar .btn-primary').click()`)
	browser.waitFor(browserStepTimeout, "task options saved and dirty bar cleared",
		`!document.querySelector('.detail-dirty-bar')`)

	taskOpts := callWebUIFullRPC[map[string]string](env, "detail-get-opt", "aria2.getOption", gid)
	if taskOpts["max-download-limit"] != "2097152" || taskOpts["webui-task-tag"] != "e2e-http" {
		t.Fatalf("persisted task options unexpected: %+v", taskOpts)
	}
}

func verifyHTTPDetailChangeURIAndHotSwap(
	t *testing.T,
	browser *ariaNgBrowserSession,
	env *webuiFullEnv,
	gid, freshURL, authHeaderLine string,
) {
	t.Helper()
	clickDetailTab(browser, "uris")
	browser.waitFor(browserStepTimeout, "URIs tab loaded",
		`document.querySelectorAll('.detail-uri-list .detail-uri-text').length >= 1 && `+
			`Boolean(document.getElementById('detail-hotswap-uris'))`)

	extraMirror := env.fileSrv.url("/webui/extra-mirror.bin")
	_ = browser.evalAny(fmt.Sprintf(`(() => {
		const ta = document.getElementById('detail-uri-add');
		ta.value = %q;
		ta.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('.detail-uri-form').requestSubmit();
	})()`, extraMirror))
	browser.waitFor(browserStepTimeout, "added mirror visible via aria2.changeUri",
		fmt.Sprintf(`Array.from(document.querySelectorAll('.detail-uri-list .detail-uri-text')).some(el => el.textContent.trim() === %q)`, extraMirror))

	_ = browser.evalAny(fmt.Sprintf(`(() => {
		const u = document.getElementById('detail-hotswap-uris');
		u.value = %q;
		u.dispatchEvent(new Event('input', { bubbles: true }));
		const h = document.getElementById('detail-hotswap-headers');
		h.value = %q;
		h.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('.hotswap-form').requestSubmit();
	})()`, freshURL, authHeaderLine))

	browser.waitFor(browserStepTimeout, "hot-swapped task completed with fresh URL and header",
		fmt.Sprintf(`document.querySelector('.detail-header .badge') && `+
			`document.querySelector('.detail-header .badge').textContent.trim().toLowerCase() === 'complete' && `+
			`Array.from(document.querySelectorAll('.detail-uri-list .detail-uri-text')).some(el => el.textContent.trim() === %q)`, freshURL))
}

func verifyWebUIBTUploadFiltersAndDetail(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	tracker := newBTLoopbackTracker(t)
	defer tracker.close()

	const (
		torrentName  = "webui-bt-pack"
		seederPrefix = "-qB4520-"
		creationUnix = int64(1736899200)
		passkeyVal   = "webui-secret-passkey-789"
		trackerPw    = "webui-secret-pw-321"
	)
	readmeData := makeDeterministicPayload(0x61, 48<<10)
	skipData := makeDeterministicPayload(0x62, 64<<10)
	keepData := makeDeterministicPayload(0x63, 192<<10)

	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "webui-bt-seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(webui-bt-seed): %v", err)
	}
	primaryTracker := tracker.url() + "?passkey=" + passkeyVal
	secondaryTracker := "http://truser:" + trackerPw + "@127.0.0.1:1/announce"
	built := buildRichMultiFileTorrent(t, env.sfs, seedDir, richTorrentOptions{
		name:         torrentName,
		pieceLen:     16384,
		announce:     primaryTracker,
		announceList: [][]string{{primaryTracker}, {secondaryTracker}},
		creationDate: creationUnix,
		comment:      "WebUI full E2E multi-file torrent",
		files: []richBTFileSpec{
			{path: []string{"docs", "readme.txt"}, data: readmeData},
			{path: []string{"media", "skip.bin"}, data: skipData},
			{path: []string{"media", "keep.bin"}, data: keepData},
		},
	})

	stopSeeder := startLoopbackBTSeederWithPrefix(t, env.sfs, seedDir, built, tracker, seederPrefix)
	defer stopSeeder()

	uploadTorrentViaAddPanel(browser, built.metaBlob, torrentName+".torrent")
	browser.waitFor(browserStepTimeout, "uploaded BT torrent appears paused in task list",
		fmt.Sprintf(`Array.from(document.querySelectorAll('.task-card')).some(c => c.textContent.includes(%q) && `+
			`Boolean(c.querySelector('.task-proto-bt')) && c.querySelector('.badge').textContent.trim().toLowerCase() === 'paused')`, torrentName))

	btGID := browser.evalString(fmt.Sprintf(`(() => {
		const card = Array.from(document.querySelectorAll('.task-card')).find(c => c.textContent.includes(%q));
		return card ? card.getAttribute('data-gid') : '';
	})()`, torrentName))
	if btGID == "" {
		t.Fatalf("failed to resolve GID for uploaded BT task %q", torrentName)
	}

	verifyWebUIProtocolStateFiltersAndSort(t, browser, torrentName, "detail-http.bin")
	verifyWebUIBTDetailTabsAndSelectiveDownload(t, browser, env, btGID, built.meta.InfoHash.String(), torrentName, passkeyVal, trackerPw)

	if _, gotHash := env.readDownloadedFile(torrentName + "/docs/readme.txt"); gotHash != sha256Hex(readmeData) {
		t.Fatalf("readme.txt SHA-256 = %s, want %s", gotHash, sha256Hex(readmeData))
	}
	if _, gotHash := env.readDownloadedFile(torrentName + "/media/keep.bin"); gotHash != sha256Hex(keepData) {
		t.Fatalf("keep.bin SHA-256 = %s, want %s", gotHash, sha256Hex(keepData))
	}
	env.assertFileAbsent(torrentName + "/media/skip.bin")

	_ = callWebUIFullRPC[string](env, "bt-pause-clean", "aria2.pause", btGID)
	assertNoWebUIAlert(t, browser, "BT upload, filters, and detail tabs")
}

func uploadTorrentViaAddPanel(browser *ariaNgBrowserSession, torrentBytes []byte, fileName string) {
	browser.t.Helper()
	b64 := base64.StdEncoding.EncodeToString(torrentBytes)
	_ = browser.evalAny(fmt.Sprintf(`(() => {
		document.getElementById('btn-add-open').click();
		document.querySelector('[data-add-tab="torrent"]').click();
		const bin = atob(%q);
		const arr = new Uint8Array(bin.length);
		for (let i = 0; i < bin.length; i++) arr[i] = bin.charCodeAt(i);
		const file = new File([arr], %q, { type: 'application/x-bittorrent' });
		const dt = new DataTransfer();
		dt.items.add(file);
		const input = document.getElementById('add-torrent-file');
		input.files = dt.files;
		input.dispatchEvent(new Event('change', { bubbles: true }));
		document.getElementById('add-limit').value = '8K';
		const advBtn = document.getElementById('add-advanced-toggle');
		if (advBtn.getAttribute('aria-expanded') !== 'true') advBtn.click();
		const sr = document.getElementById('add-opt-seed-ratio');
		sr.value = '100';
		sr.dispatchEvent(new Event('input', { bubbles: true }));
		const later = document.getElementById('add-pause-later');
		later.checked = true;
		later.dispatchEvent(new Event('change', { bubbles: true }));
	})()`, b64, fileName))

	browser.waitFor(browserStepTimeout, "selected .torrent filename shown in dropzone",
		fmt.Sprintf(`document.querySelector('.dropzone-file-name').textContent.includes(%q)`, fileName))
	_ = browser.evalAny(`document.getElementById('add-form').requestSubmit()`)
	browser.waitFor(browserStepTimeout, "add panel closed after .torrent upload",
		`document.getElementById('add-panel').classList.contains('hidden')`)
}

func verifyWebUIProtocolStateFiltersAndSort(t *testing.T, browser *ariaNgBrowserSession, btName, httpName string) {
	t.Helper()
	clickTasksFilterTab(browser, "all")

	setSelectValue(browser, "#task-protocol-filter", "bt")
	waitVisibleTaskOrder(browser, []string{btName})
	setSelectValue(browser, "#task-protocol-filter", "http")
	waitVisibleTaskOrder(browser, []string{httpName})
	setSelectValue(browser, "#task-protocol-filter", "all")

	setSelectValue(browser, "#task-state-filter", "paused")
	waitVisibleTaskOrder(browser, []string{btName})
	setSelectValue(browser, "#task-state-filter", "completed")
	waitVisibleTaskOrder(browser, []string{httpName})
	setSelectValue(browser, "#task-state-filter", "all")

	setSelectValue(browser, "#task-sort", "name")
	waitVisibleTaskOrder(browser, []string{httpName, btName})
	setSelectValue(browser, "#task-sort", "queue")
}

func verifyWebUIBTDetailTabsAndSelectiveDownload(
	t *testing.T,
	browser *ariaNgBrowserSession,
	env *webuiFullEnv,
	btGID, infoHash, torrentName, forbiddenPasskey, forbiddenPw string,
) {
	t.Helper()
	clickTaskCardDetailsByName(browser, torrentName)
	browser.waitFor(browserStepTimeout, "BT task detail overview with metadata card",
		fmt.Sprintf(`Boolean(document.querySelector('.detail-root.detail-open')) && `+
			`Boolean(document.querySelector('[data-bt-meta="true"]')) && `+
			`document.querySelector('[data-bt-meta="true"]').textContent.includes(%q)`, infoHash))

	btMetaText := browser.evalString(`document.querySelector('[data-bt-meta="true"]').textContent`)
	for _, wantSub := range []string{infoHash, "Multi-file", "2025", "WebUI full E2E multi-file torrent", "[REDACTED]"} {
		if !strings.Contains(btMetaText, wantSub) {
			t.Fatalf("BT metadata card missing %q:\n%s", wantSub, btMetaText)
		}
	}
	for _, secretStr := range []string{forbiddenPasskey, forbiddenPw, "NaN"} {
		if strings.Contains(btMetaText, secretStr) {
			t.Fatalf("BT metadata card leaked/rendered %q:\n%s", secretStr, btMetaText)
		}
	}

	clickDetailTab(browser, "files")
	browser.waitFor(browserStepTimeout, "3 BT file checkboxes rendered",
		`document.querySelectorAll('.detail-body .detail-table tbody tr input[type="checkbox"]').length === 3`)
	_ = browser.evalAny(`(() => {
		const row = Array.from(document.querySelectorAll('.detail-body .detail-table tbody tr'))
			.find(r => r.textContent.includes('skip.bin'));
		const cb = row && row.querySelector('input[type="checkbox"]');
		if (!cb) throw new Error('skip.bin checkbox not found');
		cb.click();
	})()`)
	browser.waitFor(browserStepTimeout, "select-file preview chip shows 1,3",
		`document.querySelector('.file-expr-chip') && document.querySelector('.file-expr-chip').textContent.includes('1,3') && `+
			`!document.querySelector('.file-toolbar-actions .btn-primary').disabled`)
	_ = browser.evalAny(`document.querySelector('.file-toolbar-actions .btn-primary').click()`)
	waitBTFileSelection(t, env, btGID)

	_ = browser.evalAny(`document.querySelector('.detail-actions .btn-primary').click()`)
	browser.waitFor(browserStepTimeout, "BT Peers tab visible", `Boolean(document.querySelector('[data-detail-tab="peers"]'))`)
	clickDetailTab(browser, "peers")
	browser.waitFor(browserStepTimeout, "qBittorrent seeder shown in Peers tab",
		`Array.from(document.querySelectorAll('.peer-table .peer-client')).some(el => el.textContent.includes('qBittorrent (qB4520)')) && `+
			`Array.from(document.querySelectorAll('.peer-table .peer-addr')).some(el => el.textContent.startsWith('127.0.0.1:'))`)

	if ok := callWebUIFullRPC[string](env, "bt-unlim", "aria2.changeOption", btGID, map[string]any{"max-download-limit": "0"}); ok != "OK" {
		t.Fatalf("changeOption(max-download-limit=0) = %q, want OK", ok)
	}
	waitBTSelectedFilesDone(t, env, btGID)

	clickDetailTab(browser, "pieces")
	browser.waitFor(browserStepTimeout, "BT Pieces tab completed cells",
		`document.querySelectorAll('.piece-grid .piece-cell.piece-done').length > 0`)
	closeDetailDrawer(browser)
}

func waitBTFileSelection(t *testing.T, env *webuiFullEnv, gid string) {
	t.Helper()
	deadline := time.Now().Add(browserStepTimeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	for {
		files := callWebUIFullRPC[[]aria2rpc.FileDTO](env, "bt-files-sel", "aria2.getFiles", gid)
		if len(files) == 3 && files[0].Selected == "true" && files[1].Selected == "false" && files[2].Selected == "true" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for select-file=1,3 on %s: %+v", gid, files)
		}
		<-ticker.C
	}
}

func waitBTSelectedFilesDone(t *testing.T, env *webuiFullEnv, gid string) {
	t.Helper()
	deadline := time.Now().Add(browserStepTimeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	for {
		st := callWebUIFullRPC[map[string]any](env, "bt-done-st", "aria2.tellStatus", gid)
		if st["seeder"] == "true" || st["status"] == "complete" {
			return
		}
		files := callWebUIFullRPC[[]aria2rpc.FileDTO](env, "bt-done-files", "aria2.getFiles", gid)
		if len(files) == 3 && files[0].CompletedLength == files[0].Length && files[2].CompletedLength == files[2].Length {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for BT selected files completion on %s; status=%+v files=%+v", gid, st, files)
		}
		<-ticker.C
	}
}

func verifyWebUIDetailDrawerAutoCloseOnNav(t *testing.T, browser *ariaNgBrowserSession, taskName string) {
	t.Helper()
	clickTasksFilterTab(browser, "all")
	clickTaskCardDetailsByName(browser, taskName)
	browser.waitFor(browserStepTimeout, "detail drawer open before view nav",
		fmt.Sprintf(`Boolean(document.querySelector('.detail-root.detail-open')) && `+
			`document.getElementById('detail-drawer-title').textContent.trim() === %q`, taskName))

	_ = browser.evalAny(`location.hash = '#settings';`)
	browser.waitFor(browserStepTimeout, "detail drawer auto-closed on #settings navigation",
		`!document.querySelector('.detail-root.detail-open') && `+
			`!document.getElementById('view-settings').classList.contains('hidden')`)
	assertNoWebUIAlert(t, browser, "detail drawer auto-close on navigation")
}

func verifyWebUIGlobalSettingsAndPersistence(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	clickTopNavView(browser, "settings")
	browser.waitFor(browserStepTimeout, "Settings view with all 6 Plane-1 categories",
		`!document.getElementById('view-settings').classList.contains('hidden') && `+
			`['files','connections','speed','network','retries','bt'].every(id => Boolean(document.querySelector('[data-settings-section="' + id + '"]')))`)

	clickSettingsSection(browser, "connections")
	browser.waitFor(browserStepTimeout, "max-concurrent-downloads input",
		`Boolean(document.getElementById('settings-opt-max-concurrent-downloads'))`)
	_ = browser.evalAny(`(() => {
		const inp = document.getElementById('settings-opt-max-concurrent-downloads');
		inp.value = '7';
		inp.dispatchEvent(new Event('input', { bubbles: true }));
	})()`)

	clickSettingsSection(browser, "speed")
	browser.waitFor(browserStepTimeout, "speed quick presets rendered",
		`document.querySelectorAll('[data-option-key="max-overall-download-limit"] .opt-preset-btn').length >= 5`)
	_ = browser.evalAny(`(() => {
		const btns = Array.from(document.querySelectorAll('[data-option-key="max-overall-download-limit"] .opt-preset-btn'));
		const target = btns.find(b => b.textContent.trim() === '10M');
		if (target) target.click();
	})()`)

	browser.waitFor(browserStepTimeout, "sticky dirty save bar with 2 changes",
		`!document.querySelector('.settings-dirty-bar').classList.contains('hidden') && `+
			`document.querySelector('.settings-dirty-count').textContent.includes('2')`)
	_ = browser.evalAny(`document.querySelector('.settings-dirty-actions .btn-primary').click()`)
	browser.waitFor(browserStepTimeout, "settings saved and dirty bar hidden",
		`document.querySelector('.settings-dirty-bar').classList.contains('hidden')`)

	gopts := callWebUIFullRPC[map[string]string](env, "gopt-check", "aria2.getGlobalOption")
	if gopts["max-concurrent-downloads"] != "7" || gopts["max-overall-download-limit"] != "10485760" {
		t.Fatalf("getGlobalOption after UI save unexpected: max-concurrent=%q max-overall-dl=%q",
			gopts["max-concurrent-downloads"], gopts["max-overall-download-limit"])
	}

	verifyWebUIRedactedOptionGuard(t, browser, env)
	verifyWebUIProxyRulesEditor(t, browser, env)
	verifyWebUIReadOnlyCustomAndStartupSections(t, browser)
	verifyWebUISettingsPersistAcrossReload(t, browser)
	assertNoWebUIAlert(t, browser, "global settings page")
}

func verifyWebUIRedactedOptionGuard(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	clickSettingsSection(browser, "network")
	browser.waitFor(browserStepTimeout, "network redacted option inputs rendered",
		`Boolean(document.getElementById('settings-opt-all-proxy')) && Boolean(document.getElementById('settings-opt-header'))`)

	_ = browser.evalAny(`(() => {
		const proxyInp = document.getElementById('settings-opt-all-proxy');
		proxyInp.value = 'http://[REDACTED]@127.0.0.1:7890';
		proxyInp.dispatchEvent(new Event('input', { bubbles: true }));
		const hdrInp = document.getElementById('settings-opt-header');
		hdrInp.value = 'Authorization: Bearer [REDACTED]';
		hdrInp.dispatchEvent(new Event('input', { bubbles: true }));
	})()`)

	browser.waitFor(browserStepTimeout, "redacted option client-side validation errors",
		`document.querySelector('.opt-card[data-option-key="all-proxy"]').classList.contains('is-invalid') && `+
			`!document.querySelector('.opt-card[data-option-key="all-proxy"] .field-error').classList.contains('hidden') && `+
			`document.querySelector('.opt-card[data-option-key="header"]').classList.contains('is-invalid') && `+
			`!document.querySelector('.opt-card[data-option-key="header"] .field-error').classList.contains('hidden') && `+
			`!document.querySelector('.settings-dirty-bar').classList.contains('hidden')`)

	_ = browser.evalAny(`(() => {
		window.__origFetchForRedactedGuard = window.fetch;
		window.__redactedGuardRpcHits = 0;
		window.fetch = function(input, init) {
			const body = init && typeof init.body === 'string' ? init.body : '';
			if (body.includes('changeGlobalOption')) {
				window.__redactedGuardRpcHits++;
			}
			return window.__origFetchForRedactedGuard.apply(this, arguments);
		};
		document.querySelector('.settings-dirty-actions .btn-primary').click();
	})()`)

	browser.waitFor(browserStepTimeout, "validation blocked error toast shown",
		`Boolean(document.querySelector('#toast-container .toast.toast-err')) && `+
			`!document.querySelector('.settings-dirty-bar').classList.contains('hidden')`)

	rpcHits := browser.evalBool(`(() => {
		const hits = window.__redactedGuardRpcHits;
		if (window.__origFetchForRedactedGuard) {
			window.fetch = window.__origFetchForRedactedGuard;
			delete window.__origFetchForRedactedGuard;
		}
		return hits === 0;
	})()`)
	if !rpcHits {
		t.Fatalf("redacted option guard failed to block aria2.changeGlobalOption before RPC")
	}

	gopts := callWebUIFullRPC[map[string]string](env, "gopt-redacted-guard", "aria2.getGlobalOption")
	if strings.Contains(gopts["all-proxy"], "[REDACTED]") || strings.Contains(gopts["header"], "[REDACTED]") {
		t.Fatalf("redacted placeholder unexpectedly saved to global options: all-proxy=%q header=%q",
			gopts["all-proxy"], gopts["header"])
	}

	_ = browser.evalAny(`document.querySelector('.settings-dirty-actions .btn-secondary').click()`)
	browser.waitFor(browserStepTimeout, "redacted option drafts discarded cleanly",
		`document.querySelector('.settings-dirty-bar').classList.contains('hidden')`)
}

func verifyWebUIProxyRulesEditor(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	clickSettingsSection(browser, "proxy-rules")
	browser.waitFor(browserStepTimeout, "initial 2 proxy routing rules loaded with locked credentials box",
		`document.querySelectorAll('#view-settings .proxy-row').length === 2 && `+
			`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge')) && `+
			`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-replace-btn'))`)

	if strings.Contains(browser.evalString(`document.getElementById('view-settings').textContent`), "InitSecretPass42") {
		t.Fatalf("Proxy Routing Rules UI leaked initial password InitSecretPass42")
	}
	if got := browser.evalString(`document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge').textContent.trim()`); got != "Credentials saved" {
		t.Fatalf("locked proxy rule badge = %q, want %q", got, "Credentials saved")
	}

	verifyProxyRulesReplaceAndKeep(t, browser, env)

	_ = browser.evalAny(`document.querySelector('#view-settings .proxy-locked-box .proxy-replace-btn').click()`)
	browser.waitFor(browserStepTimeout, "replace proxy URL input revealed",
		`Boolean(document.getElementById('proxy-url-1')) && document.getElementById('proxy-url-1').value === ''`)
	_ = browser.evalAny(`(() => {
		const url1 = document.getElementById('proxy-url-1');
		url1.value = 'http://alice:s3cr3t@127.0.0.1:8888';
		url1.dispatchEvent(new Event('input', { bubbles: true }));
	})()`)
	browser.waitFor(browserStepTimeout, "Save Rules enabled after entering new authenticated proxy URL",
		`document.querySelector('.proxy-footer .btn-primary').disabled === false`)
	_ = browser.evalAny(`document.querySelector('.proxy-footer .btn-primary').click()`)
	browser.waitFor(browserStepTimeout, "authenticated proxy rule saved and re-locked",
		`document.querySelector('.proxy-footer .btn-primary').disabled === true && `+
			`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge')) && `+
			`document.querySelector('#view-settings .proxy-locked-url').textContent.trim() === 'http://[REDACTED]@127.0.0.1:8888' && `+
			`!document.getElementById('view-settings').textContent.includes('s3cr3t')`)
	assertBackendProxyRoute(t, env, "https://sub.initial.example/file.bin", "127.0.0.1:8888", "alice", "s3cr3t")

	reloadAtHash(browser, "/#settings/proxy-rules")
	browser.waitFor(browserStepTimeout, "locked proxy rule rendered after true reload",
		`window.__preReload === undefined && `+
			`document.querySelectorAll('#view-settings .proxy-row').length === 2 && `+
			`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge')) && `+
			`document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge').textContent.trim() === 'Credentials saved' && `+
			`document.querySelector('#view-settings .proxy-locked-url').textContent.trim() === 'http://[REDACTED]@127.0.0.1:8888'`)

	clickProxyAddRuleButton(browser)
	browser.waitFor(browserStepTimeout, "3rd proxy rule row added while Rule 1 stays locked",
		`document.querySelectorAll('#view-settings .proxy-row').length === 3 && `+
			`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge'))`)

	_ = browser.evalAny(`(() => {
		const kind2 = document.getElementById('proxy-kind-2');
		kind2.value = 'keyword';
		kind2.dispatchEvent(new Event('change', { bubbles: true }));
		const pat2 = document.getElementById('proxy-pattern-2');
		pat2.value = 'webui-e2e-cdn';
		pat2.dispatchEvent(new Event('input', { bubbles: true }));
		const url2 = document.getElementById('proxy-url-2');
		url2.value = 'http://127.0.0.1:8899';
		url2.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('.proxy-footer .btn-primary').click();
	})()`)
	browser.waitFor(browserStepTimeout, "proxy rules saved cleanly without touching Rule 1",
		`document.querySelector('.proxy-footer .btn-primary').disabled === true && `+
			`document.querySelectorAll('#view-settings .proxy-row').length === 3 && `+
			`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge')) && `+
			`!document.getElementById('view-settings').textContent.includes('s3cr3t')`)

	reloadAtHash(browser, "/#settings/proxy-rules")
	browser.waitFor(browserStepTimeout, "both proxy rules persisted after true reload",
		`window.__preReload === undefined && `+
			`document.querySelectorAll('#view-settings .proxy-row').length === 3 && `+
			`document.querySelector('#view-settings .proxy-locked-url').textContent.trim() === 'http://[REDACTED]@127.0.0.1:8888' && `+
			`document.getElementById('proxy-pattern-2').value === 'webui-e2e-cdn' && `+
			`document.getElementById('proxy-url-2').value === 'http://127.0.0.1:8899'`)

	code, _, raw := env.apiRequest(http.MethodGet, "/api/v2/proxy/rules", nil, env.secret)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v2/proxy/rules = %d: %s", code, string(raw))
	}
	if strings.Contains(string(raw), "s3cr3t") {
		t.Fatalf("GET /api/v2/proxy/rules leaked proxy secret: %s", string(raw))
	}
	got := mustDecodeJSONInto[api.ProxyRulesResponse](t, raw)
	if len(got.Rules) != 3 ||
		got.Rules[1].ProxyURL != "http://[REDACTED]@127.0.0.1:8888" ||
		got.Rules[2].Kind != "keyword" ||
		got.Rules[2].Pattern != "webui-e2e-cdn" ||
		got.Rules[2].ProxyURL != "http://127.0.0.1:8899" {
		t.Fatalf("persisted proxy rules unexpected: %+v", got.Rules)
	}
	assertBackendProxyRoute(t, env, "https://sub.initial.example/file.bin", "127.0.0.1:8888", "alice", "s3cr3t")
	assertBackendProxyRoute(t, env, "https://cdn.example/webui-e2e-cdn/asset.bin", "127.0.0.1:8899", "", "")
}

func verifyProxyRulesReplaceAndKeep(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	_ = browser.evalAny(`document.querySelector('#view-settings .proxy-locked-box .proxy-replace-btn').click()`)
	browser.waitFor(browserStepTimeout, "Replace URL mode shows empty input and Keep existing button",
		`Boolean(document.getElementById('proxy-url-1')) && `+
			`document.getElementById('proxy-url-1').value === '' && `+
			`Boolean(document.querySelector('#view-settings .proxy-keep-btn'))`)

	_ = browser.evalAny(`(() => {
		const url1 = document.getElementById('proxy-url-1');
		url1.value = 'http://[REDACTED]@127.0.0.1:9999';
		url1.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('.proxy-footer .btn-primary').click();
	})()`)
	browser.waitFor(browserStepTimeout, "client-side [REDACTED] proxy URL error displayed",
		`Boolean(document.querySelector('#view-settings .proxy-row.is-invalid')) && `+
			`!document.querySelector('#view-settings .proxy-row.is-invalid .proxy-row-error').classList.contains('hidden')`)
	assertBackendProxyRoute(t, env, "https://sub.initial.example/file.bin", "127.0.0.1:9999", "inituser", "InitSecretPass42")

	_ = browser.evalAny(`document.querySelector('#view-settings .proxy-keep-btn').click()`)
	browser.waitFor(browserStepTimeout, "Keep existing restored locked credentials box",
		`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge')) && `+
			`!document.getElementById('proxy-url-1') && `+
			`!document.querySelector('#view-settings .proxy-row.is-invalid') && `+
			`document.querySelector('.proxy-footer .btn-primary').disabled === true`)
}

func assertBackendProxyRoute(t *testing.T, env *webuiFullEnv, targetURL, wantAddr, wantUser, wantPass string) {
	t.Helper()
	target, err := env.drivers.ruleRouter.Route(context.Background(), targetURL)
	if err != nil {
		t.Fatalf("ruleRouter.Route(%q): %v", targetURL, err)
	}
	if target.Kind != ports.ProxyKindHTTP || target.Address != wantAddr || target.Username != wantUser {
		t.Fatalf("ruleRouter.Route(%q) = {kind:%v addr:%q user:%q}, want {http %q %q}",
			targetURL, target.Kind, target.Address, target.Username, wantAddr, wantUser)
	}
	if wantPass == "" {
		if target.Password.IsValid() {
			t.Fatalf("ruleRouter.Route(%q) unexpectedly attached Password secret.Box", targetURL)
		}
		return
	}
	if !target.Password.EqualString(wantPass) {
		t.Fatalf("ruleRouter.Route(%q) Password secret.Box missing or mismatched", targetURL)
	}
}

func verifyWebUIReadOnlyCustomAndStartupSections(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()
	clickSettingsSection(browser, "readonly")
	browser.waitFor(browserStepTimeout, "8 Plane-2 read-only keys rendered",
		`document.querySelectorAll('.settings-readonly-list .settings-readonly-item').length === 8`)
	if browser.evalBool(`Boolean(document.querySelector('.settings-readonly-list input, .settings-readonly-list select, .settings-readonly-list textarea'))`) {
		t.Fatalf("Plane-2 Read-Only section unexpectedly rendered editable form controls")
	}
	roText := browser.evalString(`document.querySelector('.settings-readonly-list').textContent`)
	for _, want := range []string{"listen-port", "26881", "peer-id-prefix", "-KK0100-", "peer-agent", "Kakera/0.1.0", "no-proxy", "localhost,127.0.0.1", "log-level", "info"} {
		if !strings.Contains(roText, want) {
			t.Fatalf("Read-Only Runtime Keys missing %q:\n%s", want, roText)
		}
	}

	clickSettingsSection(browser, "custom")
	browser.waitFor(browserStepTimeout, "Custom Passthrough form rendered",
		`Boolean(document.getElementById('settings-custom-new-key'))`)
	_ = browser.evalAny(`(() => {
		const k = document.getElementById('settings-custom-new-key');
		const v = document.getElementById('settings-custom-new-val');
		k.value = 'rpc-secret';
		k.dispatchEvent(new Event('input', { bubbles: true }));
		v.value = 'forbidden-val';
		v.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('.settings-custom-add').requestSubmit();
	})()`)
	browser.waitFor(browserStepTimeout, "forbidden rpc-secret rejected in Custom Passthrough",
		`!document.querySelector('.settings-custom-add .opt-error').classList.contains('hidden') && `+
			`document.querySelector('.settings-dirty-bar').classList.contains('hidden')`)

	_ = browser.evalAny(`(() => {
		const k = document.getElementById('settings-custom-new-key');
		const v = document.getElementById('settings-custom-new-val');
		k.value = 'webui-global-flag';
		k.dispatchEvent(new Event('input', { bubbles: true }));
		v.value = 'enabled-1';
		v.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('.settings-custom-add').requestSubmit();
	})()`)
	browser.waitFor(browserStepTimeout, "safe custom key staged and dirty bar visible",
		`document.querySelector('.settings-custom-list').textContent.includes('webui-global-flag') && `+
			`!document.querySelector('.settings-dirty-bar').classList.contains('hidden')`)
	_ = browser.evalAny(`document.querySelector('.settings-dirty-actions .btn-primary').click()`)
	browser.waitFor(browserStepTimeout, "safe custom key saved",
		`document.querySelector('.settings-dirty-bar').classList.contains('hidden')`)

	clickSettingsSection(browser, "startup")
	browser.waitFor(browserStepTimeout, "Startup-Only reference group with 4 items rendered",
		`document.querySelectorAll('.settings-startup-group').length === 1 && `+
			`document.querySelectorAll('.settings-startup-item').length === 4`)
	_ = browser.evalAny(`(() => {
		const s = document.querySelector('.settings-startup-search');
		s.value = 'db_name';
		s.dispatchEvent(new Event('input', { bubbles: true }));
	})()`)
	browser.waitFor(browserStepTimeout, "Startup-Only search filtered to storage.db_name",
		`document.querySelectorAll('.settings-startup-group').length === 1 && `+
			`document.querySelectorAll('.settings-startup-item').length === 1 && `+
			`document.querySelector('.settings-startup-groups').textContent.includes('storage.db_name') && `+
			`document.querySelector('.settings-startup-groups').textContent.includes('kakera.db')`)

	clickSettingsSection(browser, "rt-log")
	browser.waitFor(browserStepTimeout, "rt-log not-configured notice rendered",
		`Boolean(document.querySelector('#view-settings .rt-section .settings-notice')) && !document.querySelector('#view-settings .rt-field')`)
}

func verifyWebUISettingsPersistAcrossReload(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()
	reloadAtHash(browser, "/#settings/connections")
	browser.waitFor(browserStepTimeout, "persisted max-concurrent-downloads after true HTTP reload",
		`window.__preReload === undefined && `+
			`document.getElementById('version-badge') && `+
			`document.getElementById('version-badge').textContent.includes('1.37.0-Kakera') && `+
			`document.getElementById('settings-opt-max-concurrent-downloads') && `+
			`document.getElementById('settings-opt-max-concurrent-downloads').value === '7'`)

	clickSettingsSection(browser, "speed")
	browser.waitFor(browserStepTimeout, "persisted max-overall-download-limit after reload",
		`document.getElementById('settings-opt-max-overall-download-limit') && `+
			`document.getElementById('settings-opt-max-overall-download-limit').value === '10485760'`)

	clickSettingsSection(browser, "custom")
	browser.waitFor(browserStepTimeout, "persisted custom passthrough key after reload",
		`document.querySelector('.settings-custom-list') && `+
			`document.querySelector('.settings-custom-list').textContent.includes('webui-global-flag') && `+
			`Array.from(document.querySelectorAll('.settings-custom-list input')).some(i => i.value === 'enabled-1')`)

	clickSettingsSection(browser, "proxy-rules")
	browser.waitFor(browserStepTimeout, "persisted proxy routing rules after reload",
		`document.querySelectorAll('#view-settings .proxy-row').length === 3 && `+
			`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge')) && `+
			`document.getElementById('proxy-pattern-2').value === 'webui-e2e-cdn' && `+
			`document.getElementById('proxy-url-2').value === 'http://127.0.0.1:8899'`)
}

func verifyWebUIStatusDiagnosticsAndShutdownCancel(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	clickTopNavView(browser, "status")
	browser.waitFor(browserStepTimeout, "Status diagnostics cards loaded",
		`!document.getElementById('view-status').classList.contains('hidden') && `+
			`document.getElementById('view-status').textContent.includes('/healthz OK') && `+
			`document.querySelectorAll('#view-status .state-bar-item').length === 10 && `+
			`document.querySelectorAll('#view-status .metric-group').length === 3`)

	statusText := browser.evalString(`document.getElementById('view-status').textContent`)
	for _, want := range []string{
		"1.37.0-Kakera", testV2BuildVersion, "Disk Write Pipeline", "Go Runtime",
		"Live Goroutines", "Total Disk Writes", "rest-v2", "sse", "hotswap", "proxy-rules", "metrics",
	} {
		if !strings.Contains(statusText, want) {
			t.Fatalf("Status page missing %q:\n%s", want, statusText)
		}
	}
	if strings.Contains(statusText, "NaN") {
		t.Fatalf("Status page rendered NaN:\n%s", statusText)
	}

	featJSON := browser.evalString(`JSON.stringify(Array.from(document.querySelectorAll('#view-status .diag-chip--feature')).map(el => el.textContent.trim()))`)
	features := mustDecodeJSONInto[[]string](t, []byte(featJSON))
	if slices.Contains(features, "GZip") {
		t.Fatalf("Status enabledFeatures unexpectedly displayed GZip: %v", features)
	}
	for _, wantFeat := range []string{"Async DNS", "BitTorrent", "HTTPS", "IPv6", "Message Digest"} {
		if !slices.Contains(features, wantFeat) {
			t.Fatalf("Status enabledFeatures missing %q: %v", wantFeat, features)
		}
	}

	protoJSON := browser.evalString(`JSON.stringify(Array.from(document.querySelectorAll('#view-status .diag-chip--proto')).map(el => el.textContent.trim()))`)
	protos := mustDecodeJSONInto[[]string](t, []byte(protoJSON))
	enabled := env.eng.EnabledProtocols()
	wantProtos := make([]string, 0, len(enabled))
	for _, p := range enabled {
		wantProtos = append(wantProtos, p.String())
	}
	if len(wantProtos) == 0 || !slices.Equal(protos, wantProtos) || !slices.Equal(protos, []string{"http", "bt"}) {
		t.Fatalf("Status API v2 protocols = %v, want %v (enabled in engine)", protos, wantProtos)
	}

	_ = browser.evalAny(`document.querySelector('#view-status .diag-raw-metrics').open = true`)
	rawMetrics := browser.evalString(`document.querySelector('#view-status .diag-raw-pre').textContent`)
	if !strings.Contains(rawMetrics, "kakera_disk_writes_total") || !strings.Contains(rawMetrics, "kakera_goroutines") {
		t.Fatalf("raw /metrics viewer missing expected series: %s", rawMetrics)
	}

	verifyStatusRPCIntrospectionAndShutdownCancel(t, browser, env)
	assertNoWebUIAlert(t, browser, "status diagnostics page")
}

func verifyStatusRPCIntrospectionAndShutdownCancel(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	clickStatusLoadRPCMethodsButton(browser)
	browser.waitFor(browserStepTimeout, "on-demand RPC methods and notifications loaded",
		`document.querySelectorAll('#view-status .diag-chip--method').length >= 20 && `+
			`document.querySelectorAll('#view-status .diag-chip--notif').length === 6`)

	methodsJSON := browser.evalString(`JSON.stringify(Array.from(document.querySelectorAll('#view-status .diag-chip--method')).map(el => el.textContent.trim()))`)
	methods := mustDecodeJSONInto[[]string](t, []byte(methodsJSON))
	for _, want := range []string{"aria2.addMetalink", "aria2.addUri", "aria2.addTorrent", "system.multicall"} {
		if !slices.Contains(methods, want) {
			t.Fatalf("RPC inspector missing %q: %v", want, methods)
		}
	}
	for _, absent := range []string{"aria2.saveSession", "aria2.getSessionInfo"} {
		if slices.Contains(methods, absent) {
			t.Fatalf("RPC inspector unexpectedly listed Tier-C method %q", absent)
		}
	}

	notifsJSON := browser.evalString(`JSON.stringify(Array.from(document.querySelectorAll('#view-status .diag-chip--notif')).map(el => el.textContent.trim()))`)
	notifs := mustDecodeJSONInto[[]string](t, []byte(notifsJSON))
	for _, want := range []string{"aria2.onDownloadComplete", "aria2.onBtDownloadComplete"} {
		if !slices.Contains(notifs, want) {
			t.Fatalf("RPC inspector notifications missing %q: %v", want, notifs)
		}
	}

	_ = browser.evalAny(`(() => {
		const s = document.querySelector('#view-status .diag-rpc-search');
		s.value = 'multicall';
		s.dispatchEvent(new Event('input', { bubbles: true }));
	})()`)
	browser.waitFor(browserStepTimeout, "filtered RPC methods to system.multicall",
		`document.querySelectorAll('#view-status .diag-chip--method').length === 1 && `+
			`document.querySelector('#view-status .diag-chip--method').textContent.trim() === 'system.multicall'`)

	_ = browser.evalAny(`document.querySelector('#view-status .diag-danger-actions button.btn-danger').click()`)
	browser.waitFor(browserStepTimeout, "shutdown confirm dialog open",
		`Boolean(document.querySelector('#confirm-dialog-mount .modal-dialog'))`)
	_ = browser.evalAny(`document.querySelector('#confirm-dialog-mount .modal-footer .btn-secondary').click()`)
	browser.waitFor(browserStepTimeout, "shutdown confirm dialog cancelled",
		`!document.querySelector('#confirm-dialog-mount .modal-dialog')`)
	if got := env.shutdownCount.Load(); got != 0 {
		t.Fatalf("cancelled shutdown dialog unexpectedly invoked OnShutdown %d time(s)", got)
	}
}

func verifyWebUIWrongSecretSessionResetAndRecovery(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	submitWebUIRPCSecret(browser, "wrong-webui-e2e-secret")

	browser.waitFor(browserStepTimeout, "auth failure clears stale state and rejects WS",
		`window.kakera && `+
			`window.kakera.state.wsState === 'unauthorized' && `+
			`window.kakera.state.sseState !== 'open' && `+
			`window.kakera.state.connectionState === 'disconnected' && `+
			`document.getElementById('transport-pill').textContent.trim() !== 'WS' && `+
			`!document.getElementById('transport-pill').classList.contains('badge-ok') && `+
			`!document.getElementById('alert-banner').classList.contains('hidden') && `+
			`window.kakera.state.tasks.active.length === 0 && `+
			`window.kakera.state.tasks.waiting.length === 0 && `+
			`window.kakera.state.tasks.stopped.length === 0 && `+
			`document.querySelectorAll('.task-card').length === 0 && `+
			`document.querySelectorAll('#view-status .metric-group').length === 0 && `+
			`document.querySelectorAll('#view-status .diag-chip--method').length === 0`)

	if !strings.Contains(browser.evalString(`document.getElementById('view-status').textContent`), "Unauthorized") {
		t.Fatalf("Status transport diagnostics did not display Unauthorized for rejected WS")
	}

	clickTopNavView(browser, "settings")
	clickSettingsSection(browser, "connections")
	browser.waitFor(browserStepTimeout, "unauthorized settings shows error without stale values",
		`!document.getElementById('settings-opt-max-concurrent-downloads') && `+
			`Boolean(document.querySelector('#view-settings .settings-notice--warn'))`)
	clickSettingsSection(browser, "proxy-rules")
	browser.waitFor(browserStepTimeout, "unauthorized proxy rules cleared",
		`document.querySelectorAll('#view-settings .proxy-row').length === 0`)

	clickTopNavView(browser, "status")
	submitWebUIRPCSecret(browser, env.secret)

	browser.waitFor(browserStepTimeout, "full auth recovery: SSE open, WS authed, metrics auto-retried",
		`window.kakera && `+
			`window.kakera.state.wsState === 'authed' && `+
			`window.kakera.state.sseState === 'open' && `+
			`window.kakera.state.capabilities.hasMetrics === true && `+
			`document.getElementById('transport-pill').textContent.trim() === 'SSE' && `+
			`document.getElementById('transport-pill').classList.contains('badge-ok') && `+
			`document.querySelectorAll('#view-status .metric-group').length === 3 && `+
			`document.getElementById('alert-banner').classList.contains('hidden')`)

	clickTopNavView(browser, "tasks")
	clickTasksFilterTab(browser, "all")
	browser.waitFor(browserStepTimeout, "tasks reloaded cleanly after auth recovery",
		`['detail-http.bin', 'webui-bt-pack'].every(name => `+
			`Array.from(document.querySelectorAll('.task-card')).some(c => c.textContent.includes(name)))`)

	clickTopNavView(browser, "settings")
	clickSettingsSection(browser, "connections")
	browser.waitFor(browserStepTimeout, "settings reloaded cleanly after auth recovery",
		`document.getElementById('settings-opt-max-concurrent-downloads') && `+
			`document.getElementById('settings-opt-max-concurrent-downloads').value === '7'`)

	assertNoWebUIAlert(t, browser, "wrong secret auth failure and recovery")
}

func submitWebUIRPCSecret(browser *ariaNgBrowserSession, sec string) {
	browser.t.Helper()
	_ = browser.evalAny(fmt.Sprintf(`(() => {
		const inp = document.getElementById('rpc-secret');
		inp.value = %q;
		document.getElementById('btn-save-secret').click();
	})()`, sec))
}

func reloadAtHash(browser *ariaNgBrowserSession, hashPath string) {
	browser.t.Helper()
	_ = browser.evalAny(fmt.Sprintf(`(() => {
		window.__preReload = true;
		history.replaceState(null, '', %q);
	})()`, hashPath))
	if !browser.evalBool(`window.__preReload === true`) {
		browser.t.Fatalf("failed to set __preReload sentinel before reload at %s", hashPath)
	}
	_ = browser.call("Page.reload", map[string]any{"ignoreCache": true})
}

func clickProxyAddRuleButton(browser *ariaNgBrowserSession) {
	browser.t.Helper()
	ok := browser.evalBool(`(() => {
		const btn = Array.from(document.querySelectorAll('.proxy-footer button.btn-secondary'))
			.find(b => !b.classList.contains('hidden') && b.textContent.includes('Add Rule'));
		if (btn) btn.click();
		return Boolean(btn);
	})()`)
	if !ok {
		browser.t.Fatalf("failed to find Proxy Routing Rules '+ Add Rule' button")
	}
}

func clickStatusLoadRPCMethodsButton(browser *ariaNgBrowserSession) {
	browser.t.Helper()
	ok := browser.evalBool(`(() => {
		const btn = Array.from(document.querySelectorAll('#view-status .diag-card-actions button'))
			.find(b => b.textContent.includes('Load RPC Methods') || b.textContent.includes('Reload Methods'));
		if (btn) btn.click();
		return Boolean(btn);
	})()`)
	if !ok {
		browser.t.Fatalf("failed to find Status JSON-RPC Introspection load button")
	}
}

func assertNoWebUIAlert(t *testing.T, browser *ariaNgBrowserSession, phase string) {
	t.Helper()
	if !browser.evalBool(`document.getElementById('alert-banner').classList.contains('hidden')`) {
		t.Fatalf("unexpected alert banner during %s: %q", phase, browser.evalString(`document.getElementById('alert-banner').textContent`))
	}
}

func submitWebUIAddURI(browser *ariaNgBrowserSession, downloadURL, outName string, pauseLater bool) {
	browser.t.Helper()
	_ = browser.evalAny(fmt.Sprintf(`(() => {
		document.getElementById('btn-add-open').click();
		document.querySelector('[data-add-tab="uri"]').click();
		document.getElementById('add-uris').value = %q;
		document.getElementById('add-out').value = %q;
		const later = document.getElementById('add-pause-later');
		later.checked = %t;
		later.dispatchEvent(new Event('change', { bubbles: true }));
		document.getElementById('add-form').requestSubmit();
	})()`, downloadURL, outName, pauseLater))
	browser.waitFor(browserStepTimeout, "add panel closed for "+outName,
		`document.getElementById('add-panel').classList.contains('hidden')`)
}

func clickTasksFilterTab(browser *ariaNgBrowserSession, filter string) {
	browser.t.Helper()
	_ = browser.evalAny(fmt.Sprintf(`document.querySelector('.tab[data-filter=%q]').click()`, filter))
}

func clickTopNavView(browser *ariaNgBrowserSession, view string) {
	browser.t.Helper()
	_ = browser.evalAny(fmt.Sprintf(`document.querySelector('.nav-tab[data-view=%q]').click()`, view))
}

func clickSettingsSection(browser *ariaNgBrowserSession, section string) {
	browser.t.Helper()
	_ = browser.evalAny(fmt.Sprintf(`document.querySelector('[data-settings-section=%q]').click()`, section))
}

func clickDetailTab(browser *ariaNgBrowserSession, tab string) {
	browser.t.Helper()
	_ = browser.evalAny(fmt.Sprintf(`document.querySelector('[data-detail-tab=%q]').click()`, tab))
}

func closeDetailDrawer(browser *ariaNgBrowserSession) {
	browser.t.Helper()
	_ = browser.evalAny(`document.querySelector('.detail-header-controls button.btn-ghost[aria-label]').click()`)
	browser.waitFor(browserStepTimeout, "detail drawer closed", `!document.querySelector('.detail-root.detail-open')`)
}

func clickTaskCardDetailsByName(browser *ariaNgBrowserSession, taskName string) {
	browser.t.Helper()
	ok := browser.evalBool(fmt.Sprintf(`(() => {
		const card = Array.from(document.querySelectorAll('.task-card')).find(c => c.textContent.includes(%q));
		const btn = card && card.querySelector('[data-action="details"]');
		if (btn) btn.click();
		return Boolean(btn);
	})()`, taskName))
	if !ok {
		browser.t.Fatalf("failed to find details button for task %q", taskName)
	}
}

func clickTaskCardActionByName(browser *ariaNgBrowserSession, taskName, action string) {
	browser.t.Helper()
	ok := browser.evalBool(fmt.Sprintf(`(() => {
		const card = Array.from(document.querySelectorAll('.task-card')).find(c => c.textContent.includes(%q));
		const btn = card && card.querySelector('[data-action=%q]');
		if (btn) btn.click();
		return Boolean(btn);
	})()`, taskName, action))
	if !ok {
		browser.t.Fatalf("failed to click action %q on task %q", action, taskName)
	}
}

func toggleTaskCheckboxByName(browser *ariaNgBrowserSession, taskName string, checked bool) {
	browser.t.Helper()
	ok := browser.evalBool(fmt.Sprintf(`(() => {
		const card = Array.from(document.querySelectorAll('.task-card')).find(c => c.textContent.includes(%q));
		const cb = card && card.querySelector('.task-checkbox');
		if (!cb) return false;
		cb.checked = %t;
		cb.dispatchEvent(new Event('change', { bubbles: true }));
		return true;
	})()`, taskName, checked))
	if !ok {
		browser.t.Fatalf("failed to toggle checkbox on task %q", taskName)
	}
}

func setSelectValue(browser *ariaNgBrowserSession, selector, value string) {
	browser.t.Helper()
	_ = browser.evalAny(fmt.Sprintf(`(() => {
		const sel = document.querySelector(%q);
		sel.value = %q;
		sel.dispatchEvent(new Event('change', { bubbles: true }));
	})()`, selector, value))
}

func waitVisibleTaskOrder(browser *ariaNgBrowserSession, want []string) {
	browser.t.Helper()
	wantJSON, err := jsonv2.Marshal(want)
	if err != nil {
		browser.t.Fatalf("marshal expected order %v: %v", want, err)
	}
	browser.waitFor(browserStepTimeout, "task order "+string(wantJSON),
		fmt.Sprintf(`JSON.stringify(Array.from(document.querySelectorAll('.task-card .task-name')).map(el => el.textContent.trim())) === %q`, string(wantJSON)))
}
