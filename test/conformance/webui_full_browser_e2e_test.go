//go:build e2e

package conformance

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/entry/webui"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
	"go.uber.org/goleak"
)

type webuiFullEnvOptions struct {
	secret            string
	initialProxyRules []sys.ProxyRule
}

type webuiFullConfigStore struct {
	mu        sync.Mutex
	eng       *engine.Engine
	router    *sys.RuleProxyRouter
	hasSecret bool
	allProxy  string
	headers   []string
	schema    api.ConfigSchemaDTO
}

var _ api.RuntimeConfigStore = (*webuiFullConfigStore)(nil)

func newWebUIFullConfigStore(eng *engine.Engine, router *sys.RuleProxyRouter, hasSecret bool) *webuiFullConfigStore {
	wantKeys := map[string]bool{
		"download.max_concurrent_downloads":   true,
		"download.max_overall_download_limit": true,
		"download.header":                     true,
		"proxy.all_proxy":                     true,
		"proxy.rules":                         true,
	}
	fields := make([]api.ConfigFieldSchemaDTO, 0, len(wantKeys))
	for _, spec := range config.AllFieldSpecs() {
		if !wantKeys[spec.Key] {
			continue
		}
		secretKind := ""
		if spec.SecretKind != config.SecretNone {
			secretKind = spec.SecretKind.String()
		}
		fields = append(fields, api.ConfigFieldSchemaDTO{
			Key:                  spec.Key,
			Section:              spec.Section(),
			Tier:                 spec.Tier.String(),
			ValueKind:            spec.ValueKind.WireKind(),
			EnvVar:               spec.EnvVar,
			ReadOnly:             spec.ReadOnly,
			StartupOnly:          spec.StartupOnly,
			Privileged:           spec.Privileged,
			DeferredWhenBTActive: spec.DeferredWhenBTActive,
			HasSecret:            spec.HasSecret,
			SecretKind:           secretKind,
			EnumValues:           spec.EnumValues(),
		})
	}
	return &webuiFullConfigStore{
		eng:       eng,
		router:    router,
		hasSecret: hasSecret,
		schema: api.ConfigSchemaDTO{
			Version:  1,
			Sections: []string{"download", "proxy"},
			Fields:   fields,
		},
	}
}

func (s *webuiFullConfigStore) listRules() []api.ProxyRuleDTO {
	specs := s.router.Rules()
	out := make([]api.ProxyRuleDTO, 0, len(specs))
	for _, spec := range specs {
		dto := api.ProxyRuleDTO{
			Kind:    spec.Kind.String(),
			Pattern: spec.Pattern,
		}
		if spec.Target == "direct" {
			dto.Action = "direct"
		} else {
			dto.Action = "proxy"
			dto.ProxyURL = spec.Target
		}
		out = append(out, dto)
	}
	return out
}

func (s *webuiFullConfigStore) snapshotLocked(ctx context.Context) api.RuntimeConfigSnapshotDTO {
	maxConc := 5
	maxDL := "0"
	if engSnap, err := s.eng.RuntimeConfig().GlobalOptions(ctx); err == nil {
		maxConc = engSnap.Options.MaxConcurrentDownloads
		maxDL = fmt.Sprintf("%d", engSnap.Options.MaxOverallDownloadLimit.BytesPerSec())
	}
	hdrs := slices.Clone(s.headers)
	if hdrs == nil {
		hdrs = []string{}
	}
	return api.RuntimeConfigSnapshotDTO{
		Values: api.RuntimeConfigDTO{
			API: api.APIConfigDTO{
				Enabled:       true,
				EnableMetrics: true,
			},
			WebUI: api.WebUIConfigDTO{
				Enabled: true,
			},
			Download: api.DownloadConfigDTO{
				MaxConcurrentDownloads:  maxConc,
				MaxOverallDownloadLimit: maxDL,
				Header:                  hdrs,
			},
			Proxy: api.ProxyConfigDTO{
				AllProxy: s.allProxy,
				Rules:    s.listRules(),
			},
		},
		Sources: map[string]string{
			"download.max_concurrent_downloads":   "default",
			"download.max_overall_download_limit": "default",
			"download.header":                     "default",
			"proxy.all_proxy":                     "default",
			"proxy.rules":                         "default",
		},
		Schema:           s.schema,
		DBOverrides:      []string{},
		RuntimeOverrides: []string{},
		PendingFields:    []string{},
		HasSecret:        s.hasSecret,
	}
}

func (s *webuiFullConfigStore) GetConfig(ctx context.Context) (api.RuntimeConfigSnapshotDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked(ctx), nil
}

func (s *webuiFullConfigStore) PatchConfig(
	ctx context.Context,
	patch map[string]jsontext.Value,
	_ bool,
	_ bool,
) (api.RuntimeConfigMutationDTO, func(), error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	engSnap, err := s.eng.RuntimeConfig().GlobalOptions(ctx)
	if err != nil {
		return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: %w", api.ErrHandlerClosed, err)
	}
	engSnap.Options = engSnap.Options.Clone()
	goptsChanged := false
	applied := make([]string, 0, len(patch))
	for k, raw := range patch {
		switch k {
		case "download.max_concurrent_downloads":
			var v int
			if err := jsonv2.Unmarshal(raw, &v); err != nil || v <= 0 {
				return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: invalid %s", api.ErrBadRequest, k)
			}
			engSnap.Options.MaxConcurrentDownloads = v
			goptsChanged = true
		case "download.max_overall_download_limit":
			rate, err := decodeByteRateJSON(raw)
			if err != nil {
				return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: %w", api.ErrBadRequest, err)
			}
			engSnap.Options.MaxOverallDownloadLimit = rate
			goptsChanged = true
		case "download.header":
			var hdrs []string
			if err := jsonv2.Unmarshal(raw, &hdrs); err != nil {
				return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: decode %s: %w", api.ErrBadRequest, k, err)
			}
			s.headers = hdrs
		case "proxy.all_proxy":
			var u string
			if err := jsonv2.Unmarshal(raw, &u); err != nil {
				return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: decode %s: %w", api.ErrBadRequest, k, err)
			}
			s.allProxy = u
		case "proxy.rules":
			if err := s.applyProxyRulesPatch(raw); err != nil {
				return api.RuntimeConfigMutationDTO{}, nil, err
			}
		default:
			return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: unsupported config key %q", api.ErrBadRequest, k)
		}
		applied = append(applied, k)
	}
	if goptsChanged {
		if err := s.eng.RuntimeConfig().ApplyGlobalOptions(ctx, engSnap); err != nil {
			return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: %w", api.ErrBadRequest, err)
		}
	}
	return api.RuntimeConfigMutationDTO{
		Result: api.ReloadResultDTO{
			Reloaded:          true,
			Applied:           applied,
			DeferredUntilIdle: []string{},
			RequiresRestart:   []string{},
		},
		Snapshot: s.snapshotLocked(ctx),
	}, nil, nil
}

func (s *webuiFullConfigStore) applyProxyRulesPatch(raw jsontext.Value) error {
	var dtos []api.ProxyRuleDTO
	if err := jsonv2.Unmarshal(raw, &dtos); err != nil {
		return fmt.Errorf("%w: decode proxy.rules: %w", api.ErrBadRequest, err)
	}
	err := s.router.UpdateRules(func(current []sys.ProxyRule) ([]sys.ProxyRule, error) {
		return buildHarnessProxyRules(current, dtos)
	})
	if err != nil {
		if errors.Is(err, sys.ErrRouterClosed) {
			return fmt.Errorf("%w: %w", api.ErrHandlerClosed, err)
		}
		return fmt.Errorf("%w: %w", api.ErrBadRequest, err)
	}
	return nil
}

func decodeByteRateJSON(raw jsontext.Value) (rate option.ByteRate, err error) {
	var s string
	if err = jsonv2.Unmarshal(raw, &s); err == nil {
		return option.ParseByteRate(s)
	}
	var n int64
	if err = jsonv2.Unmarshal(raw, &n); err != nil {
		return rate, err
	}
	return option.NewByteRate(n)
}

func (s *webuiFullConfigStore) ResetConfig(
	_ context.Context,
	_ []string,
	_ string,
	_ bool,
) (api.RuntimeConfigMutationDTO, func(), error) {
	return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: reset not configured in full browser harness", api.ErrBadRequest)
}

func (s *webuiFullConfigStore) ReloadConfig(
	_ context.Context,
	_ bool,
	_ bool,
) (api.ReloadResultDTO, func(), error) {
	return api.ReloadResultDTO{Unchanged: true}, nil, nil
}

type webuiFullEnv struct {
	t           *testing.T
	sfs         *osfs.ScopedFS
	stateDir    pathalg.LocalDir
	downloadDir pathalg.LocalDir
	store       *sqlite.Store
	drivers     *v2ProtocolDrivers
	eng         *engine.Engine
	cfgStore    *webuiFullConfigStore
	apiHandler  *api.Handler
	gwSrv       *httpserver.Server
	httpSrv     *httptest.Server
	fileSrv     *fileServerFixture
	transport   *http.Transport
	httpClient  *http.Client
	secret      string
}

func newWebUIFullEnv(t *testing.T, opts webuiFullEnvOptions) *webuiFullEnv {
	t.Helper()
	ctx := context.Background()
	sfs := osfs.NewScopedFS()
	stateDir, downloadDir := prepareEnvDirs(t, sfs)
	clk := sys.NewRealClock()
	ent := sys.NewCryptoEntropy()

	env := &webuiFullEnv{
		t:           t,
		sfs:         sfs,
		stateDir:    stateDir,
		downloadDir: downloadDir,
		secret:      opts.secret,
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

	env.httpSrv = httptest.NewServer(env.gwSrv.Handler())
	t.Cleanup(env.closeHTTPServer)

	env.fileSrv = newFileServerFixture()
	t.Cleanup(env.closeFileServer)

	env.transport = &http.Transport{}
	env.httpClient = &http.Client{Transport: env.transport, Timeout: 10 * time.Second}
	t.Cleanup(env.closeTransport)

	setupOK = true
	return env
}

func startWebUIFullServers(t *testing.T, env *webuiFullEnv, opts webuiFullEnvOptions) {
	t.Helper()
	uiHandler, err := webui.NewHandler(webui.Config{DefaultLocale: "en"})
	if err != nil {
		t.Fatalf("webui.NewHandler: %v", err)
	}

	var apiSec secret.Box
	if opts.secret != "" {
		apiSec = secret.New(opts.secret)
	}
	env.cfgStore = newWebUIFullConfigStore(env.eng, env.drivers.ruleRouter, apiSec.IsValid())
	env.apiHandler, err = api.NewHandler(api.Config{
		Engine:               env.eng,
		Secret:               apiSec,
		RuntimeConfigStore:   env.cfgStore,
		DiskMetricsFunc:      diskMetricsBridge(env.drivers.sinkFactory),
		EnableMetrics:        true,
		MetricsRequireAuth:   apiSec.IsValid(),
		EnablePprof:          false,
		BuildVersion:         testV2BuildVersion,
		Logger:               slog.New(slog.DiscardHandler),
		SSEKeepaliveInterval: algebraic.FromStdDuration(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("api.NewHandler: %v", err)
	}
	t.Cleanup(env.closeAPIHandler)

	// compat.aria2.enabled=false: NO Aria2 compat handler mounted — pure /kakera/api/v1/* + SSE + WebUI!
	env.gwSrv, err = httpserver.NewServer(httpserver.Config{
		NativeAPI:     env.apiHandler,
		WebUI:         uiHandler,
		EnableMetrics: true,
		Logger:        slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("httpserver.NewServer: %v", err)
	}
	t.Cleanup(env.closeGWServer)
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

func (e *webuiFullEnv) closeGWServer() {
	if e == nil || e.gwSrv == nil {
		return
	}
	srv := e.gwSrv
	e.gwSrv = nil
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		e.t.Errorf("gwSrv.Shutdown: %v", err)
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
	e.closeGWServer()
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

func (e *webuiFullEnv) addHTTPURL(rawURL, outName string) api.TaskDTO {
	e.t.Helper()
	body, err := jsonv2.Marshal(map[string]any{
		"uris": []string{rawURL},
		"options": map[string]any{
			"out":                       outName,
			"split":                     1,
			"max_connection_per_server": 1,
		},
	})
	if err != nil {
		e.t.Fatalf("marshal addHTTPURL: %v", err)
	}
	code, _, raw := e.apiRequest(http.MethodPost, "/kakera/api/v1/tasks", body, e.secret)
	if code != http.StatusCreated {
		e.t.Fatalf("POST /kakera/api/v1/tasks = %d: %s", code, string(raw))
	}
	return mustDecodeJSONInto[api.TaskDTO](e.t, raw)
}

func (e *webuiFullEnv) getTask(taskID string) api.TaskDTO {
	e.t.Helper()
	code, _, raw := e.apiRequest(http.MethodGet, "/kakera/api/v1/tasks/"+taskID, nil, e.secret)
	if code != http.StatusOK {
		e.t.Fatalf("GET /kakera/api/v1/tasks/%s = %d: %s", taskID, code, string(raw))
	}
	return mustDecodeJSONInto[api.TaskDTO](e.t, raw)
}

func (e *webuiFullEnv) getTaskOptions(taskID string) api.TaskOptionsResponse {
	e.t.Helper()
	code, _, raw := e.apiRequest(http.MethodGet, "/kakera/api/v1/tasks/"+taskID+"/options", nil, e.secret)
	if code != http.StatusOK {
		e.t.Fatalf("GET /kakera/api/v1/tasks/%s/options = %d: %s", taskID, code, string(raw))
	}
	return mustDecodeJSONInto[api.TaskOptionsResponse](e.t, raw)
}

func (e *webuiFullEnv) patchTaskOptions(taskID string, patch map[string]any) {
	e.t.Helper()
	body, err := jsonv2.Marshal(patch)
	if err != nil {
		e.t.Fatalf("marshal patchTaskOptions: %v", err)
	}
	code, _, raw := e.apiRequest(http.MethodPatch, "/kakera/api/v1/tasks/"+taskID+"/options", body, e.secret)
	if code != http.StatusOK {
		e.t.Fatalf("PATCH /kakera/api/v1/tasks/%s/options = %d: %s", taskID, code, string(raw))
	}
}

func (e *webuiFullEnv) pauseTask(taskID string) {
	e.t.Helper()
	code, _, raw := e.apiRequest(http.MethodPost, "/kakera/api/v1/tasks/"+taskID+"/pause", nil, e.secret)
	if code != http.StatusOK {
		e.t.Fatalf("POST /kakera/api/v1/tasks/%s/pause = %d: %s", taskID, code, string(raw))
	}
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

func installWebUICSPCapture(browser *ariaNgBrowserSession) {
	browser.t.Helper()
	_ = browser.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": `window.__cspViolations = [];
			document.addEventListener('securitypolicyviolation', (ev) => {
				window.__cspViolations.push(ev.violatedDirective + ':' + (ev.blockedURI || 'inline'));
			});`,
	})
}

func assertNoWebUICSPViolations(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()
	raw := browser.evalString(`JSON.stringify(window.__cspViolations || [])`)
	violations := mustDecodeJSONInto[[]string](t, []byte(raw))
	if len(violations) > 0 {
		t.Fatalf("WebUI triggered %d CSP violation(s): %v", len(violations), violations)
	}
}

func TestBuiltInWebUI_FullStackBrowserE2E(t *testing.T) {
	defer goleak.VerifyNone(t)
	chromeBin := findChromeBinary(t)

	env := newWebUIFullEnv(t, webuiFullEnvOptions{
		secret:            testRPCSecret,
		initialProxyRules: mustBuildInitialProxyRules(t),
	})
	defer env.close()

	// Confirm compat.aria2 is NOT mounted: POST falls through to WebUI (405 Method Not Allowed).
	if code, _, _ := env.apiRequest(http.MethodPost, "/jsonrpc", []byte(`{}`), ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("disabled POST /jsonrpc = %d, want 405 (Aria2 compat unmounted)", code)
	}

	browser := startAriaNgBrowser(t, chromeBin)
	defer browser.close()
	browser.enableConsoleErrorCapture()
	installWebUICSPCapture(browser)

	verifyWebUIAuthAndLiveTransports(t, browser, env)
	verifyWebUIDownloadsQueueAndBulk(t, browser, env)
	verifyWebUIHTTPDetailAndHotSwap(t, browser, env)
	verifyWebUIBTUploadFiltersAndDetail(t, browser, env)
	verifyWebUISplitPaneAndScrollPreservation(t, browser, env)
	verifyWebUIDetailDrawerAutoCloseOnNav(t, browser, "detail-http.bin")
	verifyWebUIGlobalSettingsAndPersistence(t, browser, env)
	verifyWebUIStatusDiagnostics(t, browser, env)
	verifyWebUIWrongSecretSessionResetAndRecovery(t, browser, env)

	assertNoWebUICSPViolations(t, browser)
	browser.assertCleanAndOffline()
}

func verifyWebUIAuthAndLiveTransports(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	browser.navigate(env.httpSrv.URL + "/")
	browser.waitFor(browserStepTimeout, "unauthenticated error banner and auth dialog",
		`document.getElementById('alert-banner') && !document.getElementById('alert-banner').classList.contains('hidden') && `+
			`Boolean(document.getElementById('auth-dialog')) && Boolean(document.getElementById('auth-dialog-secret'))`)

	_ = browser.evalAny(fmt.Sprintf(`(() => {
		const inp = document.getElementById('auth-dialog-secret');
		inp.value = %q;
		inp.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('#auth-dialog form.auth-dialog-form').requestSubmit();
	})()`, env.secret))

	browser.waitFor(browserStepTimeout, "authenticated API v1 + SSE transports active",
		fmt.Sprintf(`document.getElementById('version-badge') && `+
			`document.getElementById('version-badge').textContent.trim() === %q && `+
			`window.kakera && window.kakera.state.connected === true && `+
			`window.kakera.state.authRequired === false && `+
			`window.kakera.state.sseState === 'connected' && `+
			`window.kakera.state.capabilities.apiV1 === true && `+
			`window.kakera.state.capabilities.hasMetrics === true && `+
			`window.kakera.state.capabilities.hasTrackers === true && `+
			`!document.getElementById('auth-dialog') && `+
			`document.getElementById('transport-pill').textContent.trim() === 'SSE' && `+
			`document.getElementById('transport-pill').classList.contains('badge-ok')`, testV2BuildVersion))

	assertNoWebUIAlert(t, browser, "authenticated SSE startup")
}

func verifyWebUIDownloadsQueueAndBulk(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	alphaPayload := makeDeterministicPayload(0x11, 64<<10)
	alphaURL := env.fileSrv.addStatic("/webui/alpha-done.bin", alphaPayload, "")
	submitWebUIAddURI(browser, alphaURL, "alpha-done.bin", false)
	browser.waitFor(browserStepTimeout, "alpha-done.bin completed",
		`Array.from(document.querySelectorAll('.task-card')).some(c => c.textContent.includes('alpha-done.bin') && `+
			`c.querySelector('.badge-state') && c.querySelector('.badge-state').textContent.trim().toLowerCase() === 'completed')`)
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
			`Array.from(document.querySelectorAll('.task-card .badge-state')).every(b => b.textContent.trim().toLowerCase() === 'paused')`)
	for _, name := range qNames {
		if recs := env.fileSrv.recordedFor("/webui/" + name); len(recs) != 0 {
			t.Fatalf("Download Later task %s fetched file while paused: %+v", name, recs)
		}
	}

	verifyWebUIQueuePositionControls(t, browser)
	verifyWebUIBatchAndGlobalBulk(t, browser, env)
}

func verifyWebUIQueuePositionControls(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()
	waitVisibleTaskOrder(browser, []string{"queue-a.bin", "queue-b.bin", "queue-c.bin"})

	clickTaskQueueMoveByName(browser, "queue-c.bin", "Move to top")
	waitVisibleTaskOrder(browser, []string{"queue-c.bin", "queue-a.bin", "queue-b.bin"})

	clickTaskQueueMoveByName(browser, "queue-c.bin", "Move down")
	waitVisibleTaskOrder(browser, []string{"queue-a.bin", "queue-c.bin", "queue-b.bin"})

	clickTaskQueueMoveByName(browser, "queue-c.bin", "Move up")
	waitVisibleTaskOrder(browser, []string{"queue-c.bin", "queue-a.bin", "queue-b.bin"})

	clickTaskQueueMoveByName(browser, "queue-c.bin", "Move to bottom")
	waitVisibleTaskOrder(browser, []string{"queue-a.bin", "queue-b.bin", "queue-c.bin"})
	assertNoWebUIAlert(t, browser, "queue position controls")
}

func verifyWebUIBatchAndGlobalBulk(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	toggleTaskCheckboxByName(browser, "queue-a.bin", true)
	toggleTaskCheckboxByName(browser, "queue-b.bin", true)
	browser.waitFor(browserStepTimeout, "2 tasks selected in bulk bar",
		`!document.querySelector('.bulk-selected-actions').classList.contains('hidden') && `+
			`document.querySelector('.bulk-left .badge').textContent.includes('2')`)
	clickBulkSelectedButton(browser, "Resume")

	clickTasksFilterTab(browser, "all")
	browser.waitFor(browserStepTimeout, "batch-resumed queue-a.bin and queue-b.bin completed",
		`['queue-a.bin', 'queue-b.bin'].every(name => Array.from(document.querySelectorAll('.task-card')).some(`+
			`c => c.textContent.includes(name) && c.querySelector('.badge-state').textContent.trim().toLowerCase() === 'completed'))`)

	gatedPayload := makeDeterministicPayload(0x29, 128<<10)
	gatedURL, gate := env.fileSrv.addGated("/webui/bulk-gated.bin", gatedPayload, 32<<10)
	defer gate.release()
	_ = env.addHTTPURL(gatedURL, "bulk-gated.bin")
	gate.waitPrefix(t, browserStepTimeout)
	browser.waitFor(browserStepTimeout, "bulk-gated.bin active in task list",
		`Array.from(document.querySelectorAll('.task-card')).some(c => c.textContent.includes('bulk-gated.bin') && `+
			`c.querySelector('.badge-state').textContent.trim().toLowerCase() === 'active')`)

	clickBulkGlobalButton(browser, "Pause All")
	browser.waitFor(browserStepTimeout, "bulk-gated.bin paused via pause-all",
		`Array.from(document.querySelectorAll('.task-card')).some(c => c.textContent.includes('bulk-gated.bin') && `+
			`c.querySelector('.badge-state').textContent.trim().toLowerCase() === 'paused')`)

	gate.release()
	clickBulkGlobalButton(browser, "Resume All")
	browser.waitFor(browserStepTimeout, "bulk-gated.bin and queue-c.bin completed via resume-all",
		`['bulk-gated.bin', 'queue-c.bin'].every(name => Array.from(document.querySelectorAll('.task-card')).some(`+
			`c => c.textContent.includes(name) && c.querySelector('.badge-state').textContent.trim().toLowerCase() === 'completed'))`)

	_ = browser.evalAny(`document.getElementById('btn-purge-stopped').click()`)
	browser.waitFor(browserStepTimeout, "purge stopped confirm modal open",
		`Boolean(document.querySelector('#confirm-dialog-mount .confirm-dialog')) && `+
			`Boolean(document.querySelector('#confirm-dialog-mount .confirm-actions .btn-danger'))`)
	_ = browser.evalAny(`document.querySelector('#confirm-dialog-mount .confirm-actions .btn-danger').click()`)
	browser.waitFor(browserStepTimeout, "stopped tasks purged via /kakera/api/v1/tasks/purge-stopped",
		`!document.querySelector('#confirm-dialog-mount .confirm-dialog') && `+
			`document.getElementById('stat-stopped').textContent.trim() === '0' && `+
			`document.querySelectorAll('.task-card').length === 0`)
	assertNoWebUIAlert(t, browser, "batch and global bulk actions")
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

	added := env.addHTTPURL(stalledURL, httpName)
	taskID := added.ID
	stalledGate.waitPrefix(t, browserStepTimeout)
	browser.waitFor(browserStepTimeout, "active detail-http.bin card",
		fmt.Sprintf(`Boolean(document.querySelector('.task-card[data-task-id=%q]')) && `+
			`document.querySelector('.task-card[data-task-id=%q] .badge-state').textContent.trim().toLowerCase() === 'active'`, taskID, taskID))

	clickTaskCardDetailsByName(browser, httpName)
	browser.waitFor(browserStepTimeout, "HTTP task detail drawer open",
		fmt.Sprintf(`Boolean(document.querySelector('.detail-drawer')) && `+
			`document.querySelector('.detail-drawer .detail-title').textContent.trim() === %q && `+
			`Boolean(document.querySelector('.detail-body .detail-kv-grid'))`, httpName))

	if browser.evalBool(`Boolean(document.querySelector('[data-detail-tab="peers"]')) || Boolean(document.querySelector('[data-detail-tab="trackers"]'))`) {
		t.Fatalf("HTTP task detail unexpectedly displayed BT Peers/Trackers tabs")
	}
	overviewText := browser.evalString(`document.querySelector('.detail-body').textContent`)
	if !strings.Contains(overviewText, "HTTP") || strings.Contains(overviewText, "NaN") {
		t.Fatalf("HTTP task Overview unexpected: %s", overviewText)
	}

	verifyHTTPDetailServersPiecesAndOptions(t, browser, env, taskID)
	verifyHTTPDetailHotSwap(t, browser, freshURL, headerName+": "+headerValue)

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
	taskID string,
) {
	t.Helper()
	clickDetailTab(browser, "servers")
	browser.waitFor(browserStepTimeout, "active server connection in Servers tab",
		`document.querySelectorAll('.detail-body table tbody tr').length >= 1 && `+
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
			`Boolean(document.getElementById('detail-opt-max_download_limit'))`)

	if !browser.evalBool(`document.getElementById('detail-opt-dir').disabled && document.getElementById('detail-opt-out').disabled`) {
		t.Fatalf("active HTTP task with partial data did not disable immutable dir/out inputs")
	}

	_ = browser.evalAny(`(() => {
		const lim = document.getElementById('detail-opt-max_download_limit');
		lim.value = '2M';
		lim.dispatchEvent(new Event('input', { bubbles: true }));
	})()`)
	browser.waitFor(browserStepTimeout, "task options Save button enabled after input",
		`Boolean(document.querySelector('.detail-options-footer button[type="submit"]:not([disabled])'))`)
	_ = browser.evalAny(`document.querySelector('.detail-options-footer button[type="submit"]').click()`)
	browser.waitFor(browserStepTimeout, "task options saved and Save button disabled again",
		`Boolean(document.querySelector('.detail-options-footer button[type="submit"][disabled]')) && `+
			`!document.getElementById('detail-opt-max_download_limit').disabled && `+
			`Boolean(document.querySelector('[data-task-opt="max_download_limit"] .badge-active'))`)

	optsResp := env.getTaskOptions(taskID)
	if lim, ok := optsResp.Overrides.MaxDownloadLimit.Get(); !ok || lim.BytesPerSec() != 2*1024*1024 {
		t.Fatalf("persisted task options unexpected: %+v", optsResp.Overrides)
	}
}

func verifyHTTPDetailHotSwap(t *testing.T, browser *ariaNgBrowserSession, freshURL, authHeaderLine string) {
	t.Helper()
	clickDetailTab(browser, "uris")
	browser.waitFor(browserStepTimeout, "URIs tab loaded",
		`document.querySelectorAll('.detail-uri-list .detail-uri-text').length >= 1 && `+
			`Boolean(document.getElementById('detail-hotswap-uris'))`)

	_ = browser.evalAny(fmt.Sprintf(`(() => {
		const u = document.getElementById('detail-hotswap-uris');
		u.value = %q;
		u.dispatchEvent(new Event('input', { bubbles: true }));
		const h = document.getElementById('detail-hotswap-headers');
		h.value = %q;
		h.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('.detail-hotswap-form').requestSubmit();
	})()`, freshURL, authHeaderLine))

	browser.waitFor(browserStepTimeout, "hot-swapped task completed with fresh URL and header",
		fmt.Sprintf(`document.querySelector('.detail-header .badge-state') && `+
			`document.querySelector('.detail-header .badge-state').textContent.trim().toLowerCase() === 'completed' && `+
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
			`c.querySelector('.badge-proto') && c.querySelector('.badge-proto').textContent.trim().toUpperCase() === 'BT' && `+
			`c.querySelector('.badge-state').textContent.trim().toLowerCase() === 'paused')`, torrentName))

	btTaskID := browser.evalString(fmt.Sprintf(`(() => {
		const card = Array.from(document.querySelectorAll('.task-card')).find(c => c.textContent.includes(%q));
		return card ? card.getAttribute('data-task-id') : '';
	})()`, torrentName))
	if btTaskID == "" {
		t.Fatalf("failed to resolve task ID for uploaded BT task %q", torrentName)
	}

	verifyWebUIProtocolStateFiltersAndSort(t, browser, torrentName, "detail-http.bin")
	verifyWebUIBTDetailTabsAndSelectiveDownload(t, browser, env, btTaskID, built.meta.InfoHash.String(), torrentName, passkeyVal, trackerPw)

	if _, gotHash := env.readDownloadedFile(torrentName + "/docs/readme.txt"); gotHash != sha256Hex(readmeData) {
		t.Fatalf("readme.txt SHA-256 = %s, want %s", gotHash, sha256Hex(readmeData))
	}
	if _, gotHash := env.readDownloadedFile(torrentName + "/media/keep.bin"); gotHash != sha256Hex(keepData) {
		t.Fatalf("keep.bin SHA-256 = %s, want %s", gotHash, sha256Hex(keepData))
	}
	env.assertFileAbsent(torrentName + "/media/skip.bin")

	env.pauseTask(btTaskID)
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
		const input = document.querySelector('#add-torrent-dropzone input[type="file"]');
		input.files = dt.files;
		input.dispatchEvent(new Event('change', { bubbles: true }));
	})()`, b64, fileName))

	browser.waitFor(browserStepTimeout, "selected .torrent filename shown in dropzone",
		fmt.Sprintf(`document.querySelector('.dropzone-filename') && document.querySelector('.dropzone-filename').textContent.includes(%q)`, fileName))

	_ = browser.evalAny(`(() => {
		const lim = document.getElementById('add-limit');
		lim.value = '8K';
		lim.dispatchEvent(new Event('input', { bubbles: true }));
		const advBtn = document.querySelector('.add-advanced-head button[aria-expanded]');
		if (advBtn && advBtn.getAttribute('aria-expanded') !== 'true') advBtn.click();
		const sr = document.getElementById('add-adv-seed_ratio');
		sr.value = '100';
		sr.dispatchEvent(new Event('input', { bubbles: true }));
		const later = document.getElementById('add-paused');
		later.checked = true;
		later.dispatchEvent(new Event('change', { bubbles: true }));
		document.querySelector('#add-panel form.add-form').requestSubmit();
	})()`)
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
	btTaskID, infoHash, torrentName, forbiddenPasskey, forbiddenPw string,
) {
	t.Helper()
	clickTaskCardDetailsByName(browser, torrentName)
	browser.waitFor(browserStepTimeout, "BT task detail overview with infoHash",
		fmt.Sprintf(`Boolean(document.querySelector('.detail-drawer')) && `+
			`document.querySelector('.detail-body').textContent.includes(%q)`, infoHash))

	btOverviewText := browser.evalString(`document.querySelector('.detail-body').textContent`)
	for _, secretStr := range []string{forbiddenPasskey, forbiddenPw, "NaN"} {
		if strings.Contains(btOverviewText, secretStr) {
			t.Fatalf("BT Overview leaked/rendered %q:\n%s", secretStr, btOverviewText)
		}
	}

	clickDetailTab(browser, "files")
	browser.waitFor(browserStepTimeout, "3 BT file checkboxes rendered",
		`document.querySelectorAll('.detail-files-table tbody tr input[type="checkbox"]').length === 3`)
	_ = browser.evalAny(`(() => {
		const row = Array.from(document.querySelectorAll('.detail-files-table tbody tr'))
			.find(r => r.textContent.includes('skip.bin'));
		const cb = row && row.querySelector('input[type="checkbox"]');
		if (!cb) throw new Error('skip.bin checkbox not found');
		cb.click();
	})()`)
	browser.waitFor(browserStepTimeout, "0-based select_file preview badge shows 0,2",
		`document.querySelector('.detail-files-toolbar .badge') && `+
			`document.querySelector('.detail-files-toolbar .badge').textContent.includes('0,2') && `+
			`!document.querySelector('.detail-files-toolbar .btn-primary').disabled`)
	_ = browser.evalAny(`document.querySelector('.detail-files-toolbar .btn-primary').click()`)
	waitBTFileSelectionV1(t, env, btTaskID)

	_ = browser.evalAny(`document.querySelector('.detail-action-bar .btn-primary').click()`)

	browser.waitFor(browserStepTimeout, "BT Trackers tab visible", `Boolean(document.querySelector('[data-detail-tab="trackers"]'))`)
	clickDetailTab(browser, "trackers")
	browser.waitFor(browserStepTimeout, "BT Trackers table and Reannounce button rendered",
		`Boolean(document.querySelector('[data-detail-reannounce="true"]')) && `+
			`document.querySelectorAll('.detail-trackers-table tbody tr').length >= 1`)
	trackersText := browser.evalString(`document.querySelector('.detail-body').textContent`)
	for _, secretStr := range []string{forbiddenPasskey, forbiddenPw} {
		if strings.Contains(trackersText, secretStr) {
			t.Fatalf("BT Trackers tab leaked %q:\n%s", secretStr, trackersText)
		}
	}

	browser.waitFor(browserStepTimeout, "BT Peers tab visible", `Boolean(document.querySelector('[data-detail-tab="peers"]'))`)
	clickDetailTab(browser, "peers")
	browser.waitFor(browserStepTimeout, "loopback seeder shown in Peers tab",
		`document.querySelectorAll('.detail-body table tbody tr').length >= 1 && `+
			`document.querySelector('.detail-body').textContent.includes('127.0.0.1:')`)

	env.patchTaskOptions(btTaskID, map[string]any{"max_download_limit": "0"})
	waitBTSelectedFilesDoneV1(t, env, btTaskID)

	clickDetailTab(browser, "pieces")
	browser.waitFor(browserStepTimeout, "BT Pieces tab completed cells",
		`document.querySelectorAll('.piece-grid .piece-cell.piece-done').length > 0`)
	closeDetailDrawer(browser)
}

func waitBTFileSelectionV1(t *testing.T, env *webuiFullEnv, taskID string) {
	t.Helper()
	deadline := time.Now().Add(browserStepTimeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	for {
		dto := env.getTask(taskID)
		if len(dto.Files) == 3 && dto.Files[0].Selected && !dto.Files[1].Selected && dto.Files[2].Selected {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for select_file=0,2 on %s: %+v", taskID, dto.Files)
		}
		<-ticker.C
	}
}

func waitBTSelectedFilesDoneV1(t *testing.T, env *webuiFullEnv, taskID string) {
	t.Helper()
	deadline := time.Now().Add(browserStepTimeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	for {
		dto := env.getTask(taskID)
		if dto.State == "error" {
			t.Fatalf("BT task %s entered error state while waiting for selected files completion: %+v", taskID, dto)
		}
		// Wait for finalizing -> seeding/completed so Finalizer has committed and
		// renamed selected .part files to their final paths before disk reads.
		if (dto.State == "seeding" || dto.State == "completed") &&
			len(dto.Files) == 3 &&
			dto.Files[0].CompletedLength == dto.Files[0].Length &&
			dto.Files[2].CompletedLength == dto.Files[2].Length {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for BT selected files completion on %s; state=%s files=%+v", taskID, dto.State, dto.Files)
		}
		<-ticker.C
	}
}

func verifyWebUISplitPaneViewportFit(t *testing.T, browser *ariaNgBrowserSession, activeTaskID string) {
	t.Helper()

	geomJSON := browser.evalString(fmt.Sprintf(`JSON.stringify((() => {
		const ws = document.getElementById('tasks-workspace');
		const tasksPane = document.querySelector('.tasks-pane');
		const detailPane = document.querySelector('.detail-pane');
		const topbar = document.querySelector('.topbar');
		const drawer = document.querySelector('.detail-drawer');
		const body = document.querySelector('.detail-body');
		const card = document.querySelector('.task-card[data-task-id=%q]');
		const tRect = tasksPane.getBoundingClientRect();
		const dRect = detailPane.getBoundingClientRect();
		const tbRect = topbar.getBoundingClientRect();
		const drRect = drawer.getBoundingClientRect();
		return {
			innerWidth: window.innerWidth,
			innerHeight: window.innerHeight,
			hasDetail: ws.classList.contains('has-detail'),
			inspected: Boolean(card && card.classList.contains('task-card--inspected')),
			tasksRight: tRect.right,
			detailLeft: dRect.left,
			tasksWidth: tRect.width,
			detailWidth: dRect.width,
			topbarBottom: tbRect.bottom,
			drawerTop: drRect.top,
			drawerBottom: drRect.bottom,
			drawerHeight: drRect.height,
			bodyScrollHeight: body.scrollHeight,
			bodyClientHeight: body.clientHeight,
		};
	})())`, activeTaskID))
	type splitPaneGeom struct {
		InnerWidth       float64 `json:"innerWidth"`
		InnerHeight      float64 `json:"innerHeight"`
		HasDetail        bool    `json:"hasDetail"`
		Inspected        bool    `json:"inspected"`
		TasksRight       float64 `json:"tasksRight"`
		DetailLeft       float64 `json:"detailLeft"`
		TasksWidth       float64 `json:"tasksWidth"`
		DetailWidth      float64 `json:"detailWidth"`
		TopbarBottom     float64 `json:"topbarBottom"`
		DrawerTop        float64 `json:"drawerTop"`
		DrawerBottom     float64 `json:"drawerBottom"`
		DrawerHeight     float64 `json:"drawerHeight"`
		BodyScrollHeight float64 `json:"bodyScrollHeight"`
		BodyClientHeight float64 `json:"bodyClientHeight"`
	}
	geom := mustDecodeJSONInto[splitPaneGeom](t, []byte(geomJSON))
	if geom.InnerWidth < 1024 || !geom.HasDetail || !geom.Inspected {
		t.Fatalf("split-pane state invalid: %+v", geom)
	}
	if geom.TasksWidth <= 0 || geom.DetailWidth <= 0 || geom.TasksRight > geom.DetailLeft+1 {
		t.Fatalf("expected .tasks-pane left of .detail-pane without overlap: %+v", geom)
	}
	if geom.DrawerTop < geom.TopbarBottom-1 {
		t.Fatalf("expected .detail-drawer top (%.1f) >= .topbar bottom (%.1f)", geom.DrawerTop, geom.TopbarBottom)
	}
	if geom.DrawerBottom > geom.InnerHeight+1 {
		t.Fatalf("expected .detail-drawer bottom (%.1f) <= viewport height (%.1f) at scrollY=0", geom.DrawerBottom, geom.InnerHeight)
	}
	if geom.BodyScrollHeight <= geom.BodyClientHeight+150 {
		t.Fatalf("expected Overview .detail-body to overflow by >150px, got scrollHeight=%.1f clientHeight=%.1f",
			geom.BodyScrollHeight, geom.BodyClientHeight)
	}

	// Verify scrolling .detail-body to its bottom makes the very last Overview card fully visible inside the viewport at scrollY=0.
	bottomCheckJSON := browser.evalString(`JSON.stringify((() => {
		const body = document.querySelector('.detail-body');
		body.scrollTop = body.scrollHeight;
		const cards = body.querySelectorAll('.detail-card');
		const lastCard = cards.length > 0 ? cards[cards.length - 1] : null;
		const bodyRect = body.getBoundingClientRect();
		const lastRect = lastCard ? lastCard.getBoundingClientRect() : null;
		return {
			cardCount: cards.length,
			innerHeight: window.innerHeight,
			bodyBottom: bodyRect.bottom,
			lastBottom: lastRect ? lastRect.bottom : -1,
			lastTop: lastRect ? lastRect.top : -1,
		};
	})())`)
	type bottomCheck struct {
		CardCount   int     `json:"cardCount"`
		InnerHeight float64 `json:"innerHeight"`
		BodyBottom  float64 `json:"bodyBottom"`
		LastBottom  float64 `json:"lastBottom"`
		LastTop     float64 `json:"lastTop"`
	}
	bCheck := mustDecodeJSONInto[bottomCheck](t, []byte(bottomCheckJSON))
	if bCheck.CardCount < 3 || bCheck.LastTop < 0 || bCheck.LastBottom > bCheck.BodyBottom+1 || bCheck.LastBottom > bCheck.InnerHeight+1 {
		t.Fatalf("expected very bottom Overview card fully visible inside .detail-body and viewport at scrollY=0: %+v", bCheck)
	}
	// Verify outer page scroll smoothly expands the sticky detail card while keeping it bounded within [topbar, viewportBottom].
	_ = browser.evalAny(`window.scrollTo(0, 260)`)
	browser.waitFor(browserStepTimeout, "sticky detail card expanded after outer window scroll",
		fmt.Sprintf(`(() => {
			const tb = document.querySelector('.topbar').getBoundingClientRect();
			const dr = document.querySelector('.detail-drawer').getBoundingClientRect();
			return dr.top >= tb.bottom - 1 && dr.bottom <= window.innerHeight + 1 && dr.height > %.1f + 40;
		})()`, geom.DrawerHeight))
	_ = browser.evalAny(`window.scrollTo(0, 0)`)
	browser.waitFor(browserStepTimeout, "detail card refit cleanly at scrollY=0",
		`document.querySelector('.detail-drawer').getBoundingClientRect().bottom <= window.innerHeight + 1`)
}

func verifyWebUISplitPaneAndScrollPreservation(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()

	// Use a desktop >=1024px width with a compact 640px height so both .detail-body
	// (Overview + Options) and the main Tasks page reliably overflow vertically.
	_ = browser.call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             1280,
		"height":            640,
		"deviceScaleFactor": 1,
		"mobile":            false,
	})
	defer func() {
		_ = browser.call("Emulation.clearDeviceMetricsOverride", nil)
	}()

	const activeName = "split-active.bin"
	payload := makeDeterministicPayload(0x73, 2<<20)
	gatedURL, gate := env.fileSrv.addGated("/webui/split-active.bin", payload, 512<<10)
	defer gate.release()

	var cleanupTaskIDs []string
	defer func() {
		gate.release()
		for _, id := range cleanupTaskIDs {
			_, _, _ = env.apiRequest(http.MethodDelete, "/kakera/api/v1/tasks/"+id+"?force=true&purge=true&delete_files=true", nil, env.secret)
		}
		if len(cleanupTaskIDs) > 0 {
			browser.waitFor(browserStepTimeout, "temporary split-pane tasks cleaned up",
				fmt.Sprintf(`!document.querySelector('.task-card[data-task-id=%q]')`, cleanupTaskIDs[0]))
		}
	}()

	activeTask := env.addHTTPURL(gatedURL, activeName)
	activeTaskID := activeTask.ID
	cleanupTaskIDs = append(cleanupTaskIDs, activeTaskID)
	// Add an override so Options tab also exposes Reset/Keep toggling.
	env.patchTaskOptions(activeTaskID, map[string]any{"max_download_limit": "3M"})

	// Add 5 extra paused tasks so the main task list definitely overflows 640px height.
	for i := 0; i < 5; i++ {
		fillerName := fmt.Sprintf("scroll-filler-%d.bin", i)
		fillerURL := env.fileSrv.addStatic("/webui/"+fillerName, makeDeterministicPayload(byte(0x80+i), 16<<10), "")
		body, err := jsonv2.Marshal(map[string]any{
			"uris":   []string{fillerURL},
			"paused": true,
			"options": map[string]any{
				"out":                       fillerName,
				"split":                     1,
				"max_connection_per_server": 1,
			},
		})
		if err != nil {
			t.Fatalf("marshal filler task %d: %v", i, err)
		}
		code, _, raw := env.apiRequest(http.MethodPost, "/kakera/api/v1/tasks", body, env.secret)
		if code != http.StatusCreated {
			t.Fatalf("POST filler task %d = %d: %s", i, code, string(raw))
		}
		dto := mustDecodeJSONInto[api.TaskDTO](t, raw)
		cleanupTaskIDs = append(cleanupTaskIDs, dto.ID)
	}

	gate.waitPrefix(t, browserStepTimeout)
	clickTasksFilterTab(browser, "all")
	browser.waitFor(browserStepTimeout, "active split-active.bin and filler cards visible",
		fmt.Sprintf(`Boolean(document.querySelector('.task-card[data-task-id=%q]')) && `+
			`document.querySelector('.task-card[data-task-id=%q] .badge-state').textContent.trim().toLowerCase() === 'active' && `+
			`document.querySelectorAll('.task-card').length >= 7`, activeTaskID, activeTaskID))

	// 1. Open active task detail and verify Desktop Left-Right Split Pane geometry.
	clickTaskCardDetailsByName(browser, activeName)
	browser.waitFor(browserStepTimeout, "split-pane detail drawer open for active task",
		fmt.Sprintf(`Boolean(document.querySelector('#tasks-workspace.has-detail')) && `+
			`Boolean(document.querySelector('.detail-drawer')) && `+
			`document.querySelector('.detail-drawer .detail-title').textContent.trim() === %q && `+
			`Boolean(document.querySelector('.detail-body .detail-kv-grid'))`, activeName))

	verifyWebUISplitPaneViewportFit(t, browser, activeTaskID)

	// 2. Scroll Overview .detail-body down, survive a real 2s auto-refresh tick + manual Refresh click.
	_ = browser.evalAny(`(() => {
		const body = document.querySelector('.detail-body');
		window.__detailBodyRef = body;
		body.scrollTop = Math.min(220, body.scrollHeight - body.clientHeight);
		window.__overviewScrollTop = body.scrollTop;
	})()`)
	if !browser.evalBool(`window.__overviewScrollTop >= 150`) {
		t.Fatalf("failed to scroll Overview .detail-body >= 150px; got %v", browser.evalAny(`window.__overviewScrollTop`))
	}
	// Let scrollend settle so passive 2s refresh is not deferred, then wait for a real 2s refresh GET.
	time.Sleep(350 * time.Millisecond)
	_ = browser.evalAny(`performance.clearResourceTimings()`)
	tickStart := time.Now()
	browser.waitFor(browserStepTimeout, "real 2s detail auto-refresh GET completed",
		fmt.Sprintf(`performance.getEntriesByType('resource').some(e => e.name.endsWith('/kakera/api/v1/tasks/' + %q))`, activeTaskID))
	// Ensure we also crossed a full >=2.3s window if an earlier timer tick was mid-flight.
	if rem := 2300*time.Millisecond - time.Since(tickStart); rem > 0 {
		time.Sleep(rem)
	}
	if !browser.evalBool(`document.querySelector('.detail-body') === window.__detailBodyRef && Math.abs(document.querySelector('.detail-body').scrollTop - window.__overviewScrollTop) <= 2`) {
		t.Fatalf("Overview scroll/DOM identity lost across 2s auto-refresh: same=%v scrollTop=%v want=%v",
			browser.evalBool(`document.querySelector('.detail-body') === window.__detailBodyRef`),
			browser.evalAny(`document.querySelector('.detail-body').scrollTop`),
			browser.evalAny(`window.__overviewScrollTop`))
	}

	// Click Detail Refresh button and wait for its GET to settle.
	_ = browser.evalAny(`(() => {
		performance.clearResourceTimings();
		const btn = document.querySelector('.detail-header-actions button.btn-secondary');
		if (!btn) throw new Error('Detail Refresh button not found');
		btn.click();
	})()`)
	browser.waitFor(browserStepTimeout, "manual Detail Refresh GET completed",
		fmt.Sprintf(`performance.getEntriesByType('resource').some(e => e.name.endsWith('/kakera/api/v1/tasks/' + %q)) && `+
			`!document.querySelector('.detail-header-actions button.btn-secondary').disabled`, activeTaskID))
	if !browser.evalBool(`document.querySelector('.detail-body') === window.__detailBodyRef && Math.abs(document.querySelector('.detail-body').scrollTop - window.__overviewScrollTop) <= 2`) {
		t.Fatalf("Overview scroll/DOM identity lost across manual Detail Refresh: same=%v scrollTop=%v want=%v",
			browser.evalBool(`document.querySelector('.detail-body') === window.__detailBodyRef`),
			browser.evalAny(`document.querySelector('.detail-body').scrollTop`),
			browser.evalAny(`window.__overviewScrollTop`))
	}

	// 3. Switch to Options tab (resets scrollTop to 0), scroll to bottom, toggle Reset/Keep + Refresh, assert preserved.
	clickDetailTab(browser, "options")
	browser.waitFor(browserStepTimeout, "Options tab rendered inside persistent .detail-body",
		`document.querySelector('.detail-body') === window.__detailBodyRef && `+
			`Boolean(document.getElementById('detail-opt-max_download_limit')) && `+
			`document.querySelector('.detail-body').scrollHeight > document.querySelector('.detail-body').clientHeight + 150`)
	if !browser.evalBool(`document.querySelector('.detail-body').scrollTop === 0`) {
		t.Fatalf("switching to Options tab did not reset .detail-body.scrollTop to 0; got %v",
			browser.evalAny(`document.querySelector('.detail-body').scrollTop`))
	}

	_ = browser.evalAny(`(() => {
		const body = document.querySelector('.detail-body');
		body.scrollTop = body.scrollHeight - body.clientHeight;
		window.__optionsScrollTop = body.scrollTop;
	})()`)
	if !browser.evalBool(`window.__optionsScrollTop >= 150`) {
		t.Fatalf("failed to scroll Options .detail-body >= 150px; got %v", browser.evalAny(`window.__optionsScrollTop`))
	}
	time.Sleep(350 * time.Millisecond)

	// Toggle Reset -> Undo reset on overridden option and click manual Detail Refresh.
	_ = browser.evalAny(`(() => {
		const resetBtn = document.querySelector('[data-task-opt-reset="max_download_limit"]');
		if (!resetBtn) throw new Error('expected Reset button on overridden max_download_limit');
		const beforeLabel = resetBtn.textContent.trim();
		resetBtn.click();
		const afterLabel = resetBtn.textContent.trim();
		if (!afterLabel || afterLabel === beforeLabel) {
			throw new Error('expected Reset button label to toggle, stayed: ' + afterLabel);
		}
		if (!document.getElementById('detail-opt-max_download_limit').disabled) {
			throw new Error('expected max_download_limit input to become disabled after Reset');
		}
		performance.clearResourceTimings();
		document.querySelector('.detail-header-actions button.btn-secondary').click();
	})()`)
	browser.waitFor(browserStepTimeout, "Options tab manual Detail Refresh completed",
		fmt.Sprintf(`performance.getEntriesByType('resource').some(e => e.name.endsWith('/kakera/api/v1/tasks/' + %q)) && `+
			`!document.querySelector('.detail-header-actions button.btn-secondary').disabled`, activeTaskID))
	if !browser.evalBool(`document.querySelector('.detail-body') === window.__detailBodyRef && Math.abs(document.querySelector('.detail-body').scrollTop - window.__optionsScrollTop) <= 4`) {
		t.Fatalf("Options scroll/DOM identity lost across Reset toggle + Detail Refresh: same=%v scrollTop=%v want=%v",
			browser.evalBool(`document.querySelector('.detail-body') === window.__detailBodyRef`),
			browser.evalAny(`document.querySelector('.detail-body').scrollTop`),
			browser.evalAny(`window.__optionsScrollTop`))
	}

	closeDetailDrawer(browser)

	// 4. Main task list: preserve exact .task-card DOM identity and window.scrollY across #btn-refresh and live SSE stat updates.
	browser.waitFor(browserStepTimeout, "main page vertically scrollable",
		`document.documentElement.scrollHeight > window.innerHeight + 120`)
	_ = browser.evalAny(`(() => {
		window.scrollTo(0, 180);
		window.__savedWindowScrollY = window.scrollY;
		window.__taskCardRefs = Array.from(document.querySelectorAll('.task-card'));
		performance.clearResourceTimings();
		document.getElementById('btn-refresh').click();
	})()`)
	if !browser.evalBool(`window.__savedWindowScrollY >= 100 && window.__taskCardRefs.length >= 7`) {
		t.Fatalf("unexpected pre-refresh window state: scrollY=%v cards=%v",
			browser.evalAny(`window.__savedWindowScrollY`), browser.evalAny(`window.__taskCardRefs.length`))
	}
	browser.waitFor(browserStepTimeout, "#btn-refresh tasks GET completed",
		`performance.getEntriesByType('resource').some(e => e.name.includes('/kakera/api/v1/tasks?'))`)
	if !browser.evalBool(`(() => {
		const cur = Array.from(document.querySelectorAll('.task-card'));
		return cur.length === window.__taskCardRefs.length &&
			cur.every((el, i) => el === window.__taskCardRefs[i]) &&
			Math.abs(window.scrollY - window.__savedWindowScrollY) <= 2;
	})()`) {
		t.Fatalf("main task list lost .task-card identity or window.scrollY on #btn-refresh (scrollY=%v want=%v)",
			browser.evalAny(`window.scrollY`), browser.evalAny(`window.__savedWindowScrollY`))
	}

	// Trigger live SSE global_stat_updated via dynamic download limit change & restore.
	dynCap, err := option.NewByteRate(2 << 20)
	if err != nil {
		t.Fatalf("option.NewByteRate: %v", err)
	}
	if err := env.eng.RuntimeConfig().SetDynamicDownloadLimit(context.Background(), algebraic.Some(dynCap)); err != nil {
		t.Fatalf("SetDynamicDownloadLimit(Some): %v", err)
	}
	defer func() {
		_ = env.eng.RuntimeConfig().SetDynamicDownloadLimit(context.Background(), algebraic.None[option.ByteRate]())
	}()
	browser.waitFor(browserStepTimeout, "live SSE global_stat_updated reflected in #stat-dl-limit",
		`document.getElementById('stat-dl-limit').textContent.includes('2.00 MiB/s')`)
	if !browser.evalBool(`(() => {
		const cur = Array.from(document.querySelectorAll('.task-card'));
		return cur.length === window.__taskCardRefs.length &&
			cur.every((el, i) => el === window.__taskCardRefs[i]) &&
			Math.abs(window.scrollY - window.__savedWindowScrollY) <= 2;
	})()`) {
		t.Fatalf("main task list lost .task-card identity or window.scrollY on live SSE global_stat_updated (scrollY=%v want=%v)",
			browser.evalAny(`window.scrollY`), browser.evalAny(`window.__savedWindowScrollY`))
	}
	if err := env.eng.RuntimeConfig().SetDynamicDownloadLimit(context.Background(), algebraic.None[option.ByteRate]()); err != nil {
		t.Fatalf("SetDynamicDownloadLimit(None): %v", err)
	}
	browser.waitFor(browserStepTimeout, "live SSE global_stat_updated restored Unlimited limit",
		`document.getElementById('stat-dl-limit').textContent.includes('Unlimited')`)

	_ = browser.evalAny(`window.scrollTo(0, 0)`)
	assertNoWebUIAlert(t, browser, "split-pane and scroll preservation")
}

func verifyWebUIDetailDrawerAutoCloseOnNav(t *testing.T, browser *ariaNgBrowserSession, taskName string) {
	t.Helper()
	clickTasksFilterTab(browser, "all")
	clickTaskCardDetailsByName(browser, taskName)
	browser.waitFor(browserStepTimeout, "detail drawer open before view nav",
		fmt.Sprintf(`Boolean(document.querySelector('.detail-drawer')) && `+
			`document.querySelector('.detail-drawer .detail-title').textContent.trim() === %q`, taskName))

	clickTopNavView(browser, "settings")
	browser.waitFor(browserStepTimeout, "detail drawer auto-closed on Settings navigation",
		`!document.querySelector('.detail-drawer') && `+
			`!document.getElementById('view-settings').classList.contains('hidden')`)
	assertNoWebUIAlert(t, browser, "detail drawer auto-close on navigation")
}

func verifyWebUIGlobalSettingsAndPersistence(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	clickTopNavView(browser, "settings")
	browser.waitFor(browserStepTimeout, "Settings view with schema-driven cfg-download and cfg-proxy sections",
		`!document.getElementById('view-settings').classList.contains('hidden') && `+
			`Boolean(document.querySelector('[data-settings-section="cfg-download"]')) && `+
			`Boolean(document.querySelector('[data-settings-section="cfg-proxy"]'))`)

	rtOpenSection(browser, "cfg-download")
	rtSetInputValue(browser, `[data-cfg-input="download.max_concurrent_downloads"]`, "7")
	browser.waitFor(browserStepTimeout, "speed quick presets rendered on download.max_overall_download_limit",
		`document.querySelectorAll('[data-cfg-key="download.max_overall_download_limit"] [data-cfg-preset]').length >= 5`)
	rtClickSelector(browser, `[data-cfg-key="download.max_overall_download_limit"] [data-cfg-preset="10M"]`)

	browser.waitFor(browserStepTimeout, "sticky dirty save bar with 2 changes",
		`!document.querySelector('.settings-save-bar-host').classList.contains('hidden') && `+
			`document.querySelector('.settings-dirty-count').textContent.includes('2')`)
	rtClickSave(browser)
	rtWaitSaveBarHidden(browser)

	engSnap, err := env.eng.RuntimeConfig().GlobalOptions(context.Background())
	if err != nil {
		t.Fatalf("RuntimeConfig.GlobalOptions: %v", err)
	}
	conc := engSnap.Options.MaxConcurrentDownloads
	lim := engSnap.Options.MaxOverallDownloadLimit.BytesPerSec()
	if conc != 7 || lim != 10*1024*1024 {
		t.Fatalf("GlobalOptions after UI save unexpected: max_concurrent=%d max_overall_dl=%d", conc, lim)
	}

	verifyWebUIRedactedOptionGuard(t, browser)
	verifyWebUIProxyRulesEditor(t, browser, env)
	verifyWebUISettingsPersistAcrossReload(t, browser)
	assertNoWebUIAlert(t, browser, "global settings page")
}

func verifyWebUIRedactedOptionGuard(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()
	rtOpenSection(browser, "cfg-proxy")
	rtSetInputValue(browser, `[data-cfg-input="proxy.all_proxy"]`, "http://[REDACTED]@127.0.0.1:7890")
	browser.waitFor(browserStepTimeout, "redacted proxy.all_proxy client-side validation error",
		`document.querySelector('[data-cfg-key="proxy.all_proxy"]').classList.contains('is-invalid')`)
	rtClickSelector(browser, `[data-cfg-action="discard"]`)
	rtWaitSaveBarHidden(browser)
}

func verifyWebUIProxyRulesEditor(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	rtOpenSection(browser, "cfg-proxy")
	browser.waitFor(browserStepTimeout, "initial 2 proxy routing rules loaded with locked credentials box",
		`document.querySelectorAll('[data-cfg-proxy-row]').length === 2 && `+
			`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge')) && `+
			`Boolean(document.querySelector('[data-cfg-proxy-replace="1"]'))`)

	if strings.Contains(browser.evalString(`document.getElementById('view-settings').textContent`), "InitSecretPass42") {
		t.Fatalf("Proxy Routing Rules UI leaked initial password InitSecretPass42")
	}

	verifyProxyRulesReplaceAndKeep(t, browser, env)

	rtClickSelector(browser, `[data-cfg-proxy-replace="1"]`)
	browser.waitFor(browserStepTimeout, "replace proxy URL input revealed",
		`Boolean(document.querySelector('[data-cfg-proxy-url="1"]')) && document.querySelector('[data-cfg-proxy-url="1"]').value === ''`)
	rtSetInputValue(browser, `[data-cfg-proxy-url="1"]`, "http://alice:s3cr3t@127.0.0.1:8888")
	rtClickSave(browser)
	rtWaitSaveBarHidden(browser)
	browser.waitFor(browserStepTimeout, "authenticated proxy rule saved and re-locked",
		`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge')) && `+
			`document.querySelector('#view-settings .proxy-locked-url').textContent.trim() === 'http://[REDACTED]@127.0.0.1:8888' && `+
			`!document.getElementById('view-settings').textContent.includes('s3cr3t')`)
	assertBackendProxyRoute(t, env, "https://sub.initial.example/file.bin", "127.0.0.1:8888", "alice", "s3cr3t")

	rtClickSelector(browser, `[data-cfg-proxy-add]`)
	browser.waitFor(browserStepTimeout, "3rd proxy rule row added while Rule 1 stays locked",
		`document.querySelectorAll('[data-cfg-proxy-row]').length === 3 && `+
			`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge'))`)
	rtSetInputValue(browser, `[data-cfg-proxy-kind="2"]`, "keyword")
	rtSetInputValue(browser, `[data-cfg-proxy-pattern="2"]`, "webui-e2e-cdn")
	rtSetInputValue(browser, `[data-cfg-proxy-url="2"]`, "http://127.0.0.1:8899")
	rtClickSave(browser)
	rtWaitSaveBarHidden(browser)

	assertBackendProxyRoute(t, env, "https://sub.initial.example/file.bin", "127.0.0.1:8888", "alice", "s3cr3t")
	assertBackendProxyRoute(t, env, "https://cdn.example/webui-e2e-cdn/asset.bin", "127.0.0.1:8899", "", "")
}

func verifyProxyRulesReplaceAndKeep(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	rtClickSelector(browser, `[data-cfg-proxy-replace="1"]`)
	browser.waitFor(browserStepTimeout, "Replace URL mode shows empty input and Keep existing button",
		`Boolean(document.querySelector('[data-cfg-proxy-url="1"]')) && `+
			`document.querySelector('[data-cfg-proxy-url="1"]').value === '' && `+
			`Boolean(document.querySelector('[data-cfg-proxy-keep="1"]'))`)

	rtSetInputValue(browser, `[data-cfg-proxy-url="1"]`, "http://[REDACTED]@127.0.0.1:7777")
	browser.waitFor(browserStepTimeout, "client-side [REDACTED] proxy rule validation error displayed",
		`document.querySelector('[data-cfg-key="proxy.rules"]').classList.contains('is-invalid')`)
	assertBackendProxyRoute(t, env, "https://sub.initial.example/file.bin", "127.0.0.1:9999", "inituser", "InitSecretPass42")

	rtClickSelector(browser, `[data-cfg-proxy-keep="1"]`)
	browser.waitFor(browserStepTimeout, "Keep existing restored locked credentials box",
		`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge')) && `+
			`!document.querySelector('[data-cfg-proxy-url="1"]') && `+
			`!document.querySelector('[data-cfg-key="proxy.rules"]').classList.contains('is-invalid')`)
	rtWaitSaveBarHidden(browser)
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

func verifyWebUISettingsPersistAcrossReload(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()
	reloadBuiltInWebUI(browser)
	clickTopNavView(browser, "settings")
	rtOpenSection(browser, "cfg-download")
	browser.waitFor(browserStepTimeout, "persisted download settings after true HTTP reload",
		`(document.querySelector('[data-cfg-input="download.max_concurrent_downloads"]') || {}).value === '7' && `+
			`(document.querySelector('[data-cfg-input="download.max_overall_download_limit"]') || {}).value === '10485760'`)

	rtOpenSection(browser, "cfg-proxy")
	browser.waitFor(browserStepTimeout, "persisted proxy routing rules after reload",
		`document.querySelectorAll('[data-cfg-proxy-row]').length === 3 && `+
			`Boolean(document.querySelector('#view-settings .proxy-locked-box .proxy-saved-badge')) && `+
			`document.querySelector('[data-cfg-proxy-pattern="2"]').value === 'webui-e2e-cdn' && `+
			`document.querySelector('[data-cfg-proxy-url="2"]').value === 'http://127.0.0.1:8899'`)
}

func verifyWebUIStatusDiagnostics(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	clickTopNavView(browser, "status")
	browser.waitFor(browserStepTimeout, "Status diagnostics cards loaded",
		`!document.getElementById('view-status').classList.contains('hidden') && `+
			`document.getElementById('view-status').textContent.includes('/healthz OK') && `+
			`document.querySelectorAll('#view-status .state-bar-item').length === 10 && `+
			`document.querySelectorAll('#view-status .metric-group').length === 3`)

	statusText := browser.evalString(`document.getElementById('view-status').textContent`)
	for _, want := range []string{
		testV2BuildVersion, "Disk Write Pipeline", "Go Runtime",
		"Live Goroutines", "Total Disk Writes", "sse", "metrics", "trackers",
	} {
		if !strings.Contains(statusText, want) {
			t.Fatalf("Status page missing %q:\n%s", want, statusText)
		}
	}
	if strings.Contains(statusText, "NaN") {
		t.Fatalf("Status page rendered NaN:\n%s", statusText)
	}
	if browser.evalBool(`Boolean(document.querySelector('#view-status .diag-danger-actions')) || Boolean(document.querySelector('#view-status .diag-chip--method'))`) {
		t.Fatalf("Status page unexpectedly rendered legacy Shutdown/RPC introspection UI")
	}

	protoJSON := browser.evalString(
		`JSON.stringify(Array.from(document.querySelectorAll('#view-status .diag-chip--proto')).map(el => el.textContent.trim()))`)
	protos := mustDecodeJSONInto[[]string](t, []byte(protoJSON))
	enabled := env.eng.EnabledProtocols()
	wantProtos := make([]string, 0, len(enabled))
	for _, p := range enabled {
		wantProtos = append(wantProtos, p.String())
	}
	if len(wantProtos) == 0 || !slices.Equal(protos, wantProtos) || !slices.Equal(protos, []string{"http", "bt"}) {
		t.Fatalf("Status API v1 protocols = %v, want %v (enabled in engine)", protos, wantProtos)
	}

	_ = browser.evalAny(`document.querySelector('#view-status .diag-raw-metrics').open = true`)
	rawMetrics := browser.evalString(`document.querySelector('#view-status .diag-raw-pre').textContent`)
	if !strings.Contains(rawMetrics, "kakera_disk_writes_total") || !strings.Contains(rawMetrics, "kakera_goroutines") {
		t.Fatalf("raw /metrics viewer missing expected series: %s", rawMetrics)
	}
	assertNoWebUIAlert(t, browser, "status diagnostics page")
}

func verifyWebUIWrongSecretSessionResetAndRecovery(t *testing.T, browser *ariaNgBrowserSession, env *webuiFullEnv) {
	t.Helper()
	submitWebUIAPISecret(browser, "wrong-webui-e2e-secret")

	browser.waitFor(browserStepTimeout, "auth failure clears stale state and marks authRequired",
		`window.kakera && `+
			`window.kakera.state.authRequired === true && `+
			`window.kakera.state.connected === false && `+
			`window.kakera.state.sseState !== 'connected' && `+
			`!document.getElementById('transport-pill').classList.contains('badge-ok') && `+
			`!document.getElementById('alert-banner').classList.contains('hidden') && `+
			`window.kakera.state.tasks.length === 0 && `+
			`document.querySelectorAll('.task-card').length === 0 && `+
			`document.querySelectorAll('#view-status .metric-group').length === 0`)

	if !strings.Contains(browser.evalString(`document.getElementById('view-status').textContent`), "Unauthorized") {
		t.Fatalf("Status transport diagnostics did not display Unauthorized after wrong secret")
	}

	submitWebUIAPISecret(browser, env.secret)

	browser.waitFor(browserStepTimeout, "full auth recovery: SSE connected, auth dialog closed, metrics auto-retried",
		`window.kakera && `+
			`window.kakera.state.connected === true && `+
			`window.kakera.state.authRequired === false && `+
			`window.kakera.state.sseState === 'connected' && `+
			`window.kakera.state.capabilities.hasMetrics === true && `+
			`!document.getElementById('auth-dialog') && `+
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
	rtOpenSection(browser, "cfg-download")
	browser.waitFor(browserStepTimeout, "settings reloaded cleanly after auth recovery",
		`(document.querySelector('[data-cfg-input="download.max_concurrent_downloads"]') || {}).value === '7'`)

	assertNoWebUIAlert(t, browser, "wrong secret auth failure and recovery")
}

func submitWebUIAPISecret(browser *ariaNgBrowserSession, sec string) {
	browser.t.Helper()
	_ = browser.evalAny(fmt.Sprintf(`(() => {
		const inp = document.getElementById('api-secret');
		inp.value = %q;
		document.getElementById('btn-save-secret').click();
	})()`, sec))
}

func reloadBuiltInWebUI(browser *ariaNgBrowserSession) {
	browser.t.Helper()
	_ = browser.evalAny(`window.__preReload = true;`)
	if !browser.evalBool(`window.__preReload === true`) {
		browser.t.Fatalf("failed to set __preReload sentinel before reload")
	}
	_ = browser.call("Page.reload", map[string]any{"ignoreCache": true})
	browser.waitFor(browserStepTimeout, "reloaded built-in WebUI connected",
		`window.__preReload === undefined && window.kakera && `+
			`window.kakera.state.connected === true && window.kakera.state.sseState === 'connected'`)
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
		const uris = document.getElementById('add-uris');
		uris.value = %q;
		uris.dispatchEvent(new Event('input', { bubbles: true }));
		const out = document.getElementById('add-out');
		out.value = %q;
		out.dispatchEvent(new Event('input', { bubbles: true }));
		const later = document.getElementById('add-paused');
		later.checked = %t;
		later.dispatchEvent(new Event('change', { bubbles: true }));
		document.querySelector('#add-panel form.add-form').requestSubmit();
	})()`, downloadURL, outName, pauseLater))
	browser.waitFor(browserStepTimeout, "add panel closed for "+outName,
		`document.getElementById('add-panel').classList.contains('hidden')`)
}

func clickTasksFilterTab(browser *ariaNgBrowserSession, filter string) {
	browser.t.Helper()
	_ = browser.evalAny(fmt.Sprintf(`document.querySelector('.filter-tab[data-filter-tab=%q]').click()`, filter))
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
	_ = browser.evalAny(`document.querySelector('.detail-header-actions button.btn-ghost[aria-label]').click()`)
	browser.waitFor(browserStepTimeout, "detail drawer closed", `!document.querySelector('.detail-drawer')`)
}

func clickTaskCardDetailsByName(browser *ariaNgBrowserSession, taskName string) {
	browser.t.Helper()
	ok := browser.evalBool(fmt.Sprintf(`(() => {
		const card = Array.from(document.querySelectorAll('.task-card')).find(c => c.textContent.includes(%q));
		const btn = card && Array.from(card.querySelectorAll('.task-actions-row button')).find(b => b.textContent.trim() === 'Details');
		if (btn) btn.click();
		return Boolean(btn);
	})()`, taskName))
	if !ok {
		browser.t.Fatalf("failed to find Details button for task %q", taskName)
	}
}

func clickTaskQueueMoveByName(browser *ariaNgBrowserSession, taskName, title string) {
	browser.t.Helper()
	ok := browser.evalBool(fmt.Sprintf(`(() => {
		const card = Array.from(document.querySelectorAll('.task-card')).find(c => c.textContent.includes(%q));
		const btn = card && card.querySelector('.task-queue-controls button[title=%q]');
		if (btn) btn.click();
		return Boolean(btn);
	})()`, taskName, title))
	if !ok {
		browser.t.Fatalf("failed to click queue move %q on task %q", title, taskName)
	}
}

func clickBulkSelectedButton(browser *ariaNgBrowserSession, label string) {
	browser.t.Helper()
	ok := browser.evalBool(fmt.Sprintf(`(() => {
		const btn = Array.from(document.querySelectorAll('.bulk-selected-actions button')).find(b => b.textContent.trim() === %q);
		if (btn) btn.click();
		return Boolean(btn);
	})()`, label))
	if !ok {
		browser.t.Fatalf("failed to click bulk selected button %q", label)
	}
}

func clickBulkGlobalButton(browser *ariaNgBrowserSession, label string) {
	browser.t.Helper()
	ok := browser.evalBool(fmt.Sprintf(`(() => {
		const btn = Array.from(document.querySelectorAll('.bulk-right button')).find(b => b.textContent.trim() === %q);
		if (btn) btn.click();
		return Boolean(btn);
	})()`, label))
	if !ok {
		browser.t.Fatalf("failed to click bulk global button %q", label)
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
		fmt.Sprintf(`JSON.stringify(Array.from(document.querySelectorAll('.task-card .task-name-btn')).map(el => el.textContent.trim())) === %q`, string(wantJSON)))
}
