package conformance

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/host/disk"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/engine/extproto"
	"github.com/wentf9/kakera/internal/host/engine/hls"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
	"github.com/wentf9/kakera/internal/routeprefix"
)

const testV2BuildVersion = "v0.1.0"

type v2WebDAVSetup struct {
	username string
	password string
}

type v2S3Setup struct {
	endpoint     string
	region       string
	accessKeyID  string
	secretKey    string
	usePathStyle bool
}

type v2EnvOptions struct {
	secret            string
	enablePprof       bool
	enableHLS         bool
	initialProxyRules []sys.ProxyRule
	webdav            *v2WebDAVSetup
	s3                *v2S3Setup
}

type v2RuntimeConfigStoreAdapter struct {
	router    *sys.RuleProxyRouter
	hasSecret bool
}

var _ api.RuntimeConfigStore = (*v2RuntimeConfigStoreAdapter)(nil)

func (a *v2RuntimeConfigStoreAdapter) listRules() []api.ProxyRuleDTO {
	specs := a.router.Rules()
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

func (a *v2RuntimeConfigStoreAdapter) snapshot() api.RuntimeConfigSnapshotDTO {
	return api.RuntimeConfigSnapshotDTO{
		Values: api.RuntimeConfigDTO{
			Proxy: api.ProxyConfigDTO{
				Rules: a.listRules(),
			},
		},
		Sources:          map[string]string{"proxy.rules": "default"},
		DBOverrides:      []string{},
		RuntimeOverrides: []string{},
		PendingFields:    []string{},
		HasSecret:        a.hasSecret,
	}
}

func (a *v2RuntimeConfigStoreAdapter) GetConfig(_ context.Context) (api.RuntimeConfigSnapshotDTO, error) {
	return a.snapshot(), nil
}

func (a *v2RuntimeConfigStoreAdapter) PatchConfig(
	_ context.Context,
	patch map[string]jsontext.Value,
	_ bool,
	_ bool,
) (api.RuntimeConfigMutationDTO, func(), error) {
	applied := make([]string, 0, len(patch))
	for k, raw := range patch {
		if k != "proxy.rules" {
			return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: unsupported config key %q", api.ErrBadRequest, k)
		}
		var dtos []api.ProxyRuleDTO
		if err := jsonv2.Unmarshal(raw, &dtos); err != nil {
			return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: decode proxy.rules: %w", api.ErrBadRequest, err)
		}
		err := a.router.UpdateRules(func(current []sys.ProxyRule) ([]sys.ProxyRule, error) {
			return buildHarnessProxyRules(current, dtos)
		})
		if err != nil {
			if errors.Is(err, sys.ErrRouterClosed) {
				return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: %w", api.ErrHandlerClosed, err)
			}
			return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: %w", api.ErrBadRequest, err)
		}
		applied = append(applied, k)
	}
	return api.RuntimeConfigMutationDTO{
		Result: api.ReloadResultDTO{
			Reloaded:          true,
			Applied:           applied,
			DeferredUntilIdle: []string{},
			RequiresRestart:   []string{},
		},
		Snapshot: a.snapshot(),
	}, nil, nil
}

func (a *v2RuntimeConfigStoreAdapter) ResetConfig(
	_ context.Context,
	_ []string,
	_ string,
	_ bool,
) (api.RuntimeConfigMutationDTO, func(), error) {
	return api.RuntimeConfigMutationDTO{}, nil, fmt.Errorf("%w: reset not configured in conformance harness", api.ErrBadRequest)
}

func (a *v2RuntimeConfigStoreAdapter) ReloadConfig(
	_ context.Context,
	_ bool,
	_ bool,
) (api.ReloadResultDTO, func(), error) {
	return api.ReloadResultDTO{Unchanged: true}, nil, nil
}

func buildHarnessProxyRules(current []sys.ProxyRule, dtos []api.ProxyRuleDTO) ([]sys.ProxyRule, error) {
	rules := make([]sys.ProxyRule, 0, len(dtos))
	for _, dto := range dtos {
		kind, err := sys.ParseProxyRuleKind(dto.Kind)
		if err != nil {
			return nil, err
		}
		act, err := buildProxyActionFromDTO(current, kind, dto)
		if err != nil {
			return nil, err
		}
		rule, err := buildProxyRuleFromDTO(kind, dto.Pattern, act)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

func buildProxyActionFromDTO(
	current []sys.ProxyRule,
	kind sys.ProxyRuleKind,
	dto api.ProxyRuleDTO,
) (sys.ProxyRuleAction, error) {
	var zero sys.ProxyRuleAction
	switch strings.ToLower(strings.TrimSpace(dto.Action)) {
	case "direct":
		if strings.TrimSpace(dto.ProxyURL) != "" {
			return zero, fmt.Errorf("%w: proxy_url must be empty when action is direct", sys.ErrInvalidProxyRule)
		}
		return sys.NewDirectProxyRuleAction(), nil
	case "proxy":
		if strings.TrimSpace(dto.ProxyURL) == "" {
			return zero, fmt.Errorf("%w: proxy_url is required when action is proxy", sys.ErrInvalidProxyRule)
		}
		if reusedAct, matched, err := sys.ResolveRedactedProxyAction(current, kind, dto.Pattern, dto.ProxyURL); err != nil {
			return zero, err
		} else if matched {
			return reusedAct, nil
		}
		act, err := sys.ParseProxyRuleAction(dto.ProxyURL)
		if err != nil {
			return zero, err
		}
		if act.Kind() == ports.ProxyKindDirect {
			return zero, fmt.Errorf("%w: proxy_url must specify a proxy endpoint", sys.ErrInvalidProxyRule)
		}
		return act, nil
	default:
		return zero, fmt.Errorf("%w: unsupported action %q", sys.ErrInvalidProxyRule, dto.Action)
	}
}

func buildProxyRuleFromDTO(kind sys.ProxyRuleKind, pattern string, act sys.ProxyRuleAction) (sys.ProxyRule, error) {
	switch kind {
	case sys.ProxyRuleKindDomainSuffix:
		return sys.NewDomainSuffixRule(pattern, act)
	case sys.ProxyRuleKindKeyword:
		return sys.NewKeywordRule(pattern, act)
	case sys.ProxyRuleKindCIDR:
		return sys.ParseCIDRRule(pattern, act)
	case sys.ProxyRuleKindDefault:
		if strings.TrimSpace(pattern) != "" {
			return nil, fmt.Errorf("%w: default rule pattern must be empty", sys.ErrInvalidProxyRule)
		}
		return sys.NewDefaultRule(act)
	default:
		return nil, fmt.Errorf("%w: unsupported rule kind %v", sys.ErrInvalidProxyRule, kind)
	}
}

func diskMetricsBridge(sf *disk.SinkFactory) func() api.DiskMetricsSnapshot {
	return func() api.DiskMetricsSnapshot {
		snap := sf.MetricsSnapshot()
		return api.DiskMetricsSnapshot{
			WritesTotal:                snap.WritesTotal,
			BytesWrittenTotal:          snap.BytesWrittenTotal,
			WriteErrorsTotal:           snap.WriteErrorsTotal,
			WriteLatencySumSeconds:     snap.WriteLatencySumSeconds,
			LatencyBucketBoundsSeconds: snap.LatencyBucketBoundsSeconds,
			LatencyBucketCounts:        snap.LatencyBucketCounts,
			BufferInFlightBytes:        snap.BufferInFlightBytes,
			BufferPeakBytes:            snap.BufferPeakBytes,
			BufferLimitBytes:           snap.BufferLimitBytes,
			BufferWaiters:              snap.BufferWaiters,
		}
	}
}

type v2ProtocolDrivers struct {
	sinkFactory *disk.SinkFactory
	ruleRouter  *sys.RuleProxyRouter
	fetcher     *hosthttp.Fetcher
	btEng       *bt.Engine
	hlsEng      *hls.Engine
	webdavEng   *extproto.WebDAVEngine
	s3Eng       *extproto.S3Engine
	extras      []ports.ProtocolEngine
	closed      bool
}

func (d *v2ProtocolDrivers) closeAll(t *testing.T, ctx context.Context) {
	t.Helper()
	if d == nil || d.closed {
		return
	}
	d.closed = true
	if d.btEng != nil {
		if err := d.btEng.CloseContext(ctx); err != nil {
			t.Errorf("btEng.CloseContext: %v", err)
		}
	}
	if d.hlsEng != nil {
		if err := d.hlsEng.CloseContext(ctx); err != nil {
			t.Errorf("hlsEng.CloseContext: %v", err)
		}
	}
	if d.webdavEng != nil {
		if err := d.webdavEng.CloseContext(ctx); err != nil {
			t.Errorf("webdavEng.CloseContext: %v", err)
		}
	}
	if d.s3Eng != nil {
		if err := d.s3Eng.CloseContext(ctx); err != nil {
			t.Errorf("s3Eng.CloseContext: %v", err)
		}
	}
	if d.fetcher != nil {
		if err := d.fetcher.Close(); err != nil {
			t.Errorf("fetcher.Close: %v", err)
		}
	}
	if d.ruleRouter != nil {
		if err := d.ruleRouter.Close(); err != nil {
			t.Errorf("ruleRouter.Close: %v", err)
		}
	}
}

type v2ConformanceEnv struct {
	t           *testing.T
	sfs         *osfs.ScopedFS
	stateDir    pathalg.LocalDir
	downloadDir pathalg.LocalDir
	store       *sqlite.Store
	drivers     *v2ProtocolDrivers
	eng         *engine.Engine
	cfgBridge   *testGlobalConfigBridge
	apiHandler  *api.Handler
	rpcHandler  *aria2rpc.Handler
	gwSrv       *httpserver.Server
	httpSrv     *httptest.Server
	fileSrv     *fileServerFixture
	transport   *http.Transport
	httpClient  *http.Client
	secret      string
	closed      bool
}

func newV2ConformanceEnv(t *testing.T, opts v2EnvOptions) *v2ConformanceEnv {
	t.Helper()
	ctx := context.Background()
	sfs := osfs.NewScopedFS()
	stateDir, downloadDir := prepareEnvDirs(t, sfs)
	store := openEnvStore(t, ctx, sfs, stateDir)
	clk := sys.NewRealClock()
	ent := sys.NewCryptoEntropy()

	drivers := buildV2Drivers(t, sfs, clk, opts)
	eng := startV2Engine(t, ctx, sfs, store, clk, ent, downloadDir, drivers)
	cfgBridge := newTestGlobalConfigBridge(t, eng, sfs, compat.GlobalConfigSnapshot{
		Dir:       downloadDir.Raw(),
		BTEnabled: true,
	}, nil, nil)
	apiHandler, rpcHandler, gwSrv := startV2Servers(t, eng, cfgBridge, drivers, opts)

	httpSrv := httptest.NewServer(gwSrv.Handler())
	fileSrv := newFileServerFixture()
	tr := &http.Transport{}
	return &v2ConformanceEnv{
		t:           t,
		sfs:         sfs,
		stateDir:    stateDir,
		downloadDir: downloadDir,
		store:       store,
		drivers:     drivers,
		eng:         eng,
		cfgBridge:   cfgBridge,
		apiHandler:  apiHandler,
		rpcHandler:  rpcHandler,
		gwSrv:       gwSrv,
		httpSrv:     httpSrv,
		fileSrv:     fileSrv,
		transport:   tr,
		httpClient:  &http.Client{Transport: tr, Timeout: 10 * time.Second},
		secret:      opts.secret,
	}
}

func buildV2Drivers(t *testing.T, sfs *osfs.ScopedFS, clk ports.Clock, opts v2EnvOptions) *v2ProtocolDrivers {
	t.Helper()
	budget, err := disk.NewGlobalBufferBudget(16 << 20)
	if err != nil {
		t.Fatalf("NewGlobalBufferBudget: %v", err)
	}
	sinkFactory, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:           sfs,
		Clock:        clk,
		Budget:       budget,
		FlushTimeout: 25 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("disk.NewSinkFactory: %v", err)
	}
	ruleRouter, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{
		Rules: opts.initialProxyRules,
	})
	if err != nil {
		t.Fatalf("NewRuleProxyRouter: %v", err)
	}
	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		ProxyRouter:  ruleRouter,
		SOCKS5Dialer: sys.DialSOCKS5,
	})
	if err != nil {
		_ = ruleRouter.Close()
		t.Fatalf("hosthttp.NewFetcher: %v", err)
	}
	btEng, err := bt.NewEngine(bt.Config{
		FS:                      sfs,
		SinkFactory:             sinkFactory,
		Clock:                   clk,
		ListenHost:              "127.0.0.1",
		ListenPort:              0,
		EnableDHT:               false,
		EnablePEX:               false,
		EnableLPD:               false,
		NoDefaultPortForwarding: true,
		DisableIPv6:             true,
		DisableUTP:              true,
	})
	if err != nil {
		_ = fetcher.Close()
		_ = ruleRouter.Close()
		t.Fatalf("bt.NewEngine: %v", err)
	}

	d := &v2ProtocolDrivers{
		sinkFactory: sinkFactory,
		ruleRouter:  ruleRouter,
		fetcher:     fetcher,
		btEng:       btEng,
		extras:      []ports.ProtocolEngine{btEng},
	}
	attachOptionalV2Engines(t, d, sfs, clk, opts)
	return d
}

func attachOptionalV2Engines(
	t *testing.T,
	d *v2ProtocolDrivers,
	sfs *osfs.ScopedFS,
	clk ports.Clock,
	opts v2EnvOptions,
) {
	t.Helper()
	if opts.enableHLS {
		hlsCfg := hls.DefaultConfig(sfs, d.fetcher, clk)
		hlsCfg.ProgressInterval = 25 * time.Millisecond
		hlsEng, err := hls.NewEngine(hlsCfg)
		if err != nil {
			d.closeAll(t, context.Background())
			t.Fatalf("hls.NewEngine: %v", err)
		}
		d.hlsEng = hlsEng
		d.extras = append(d.extras, hlsEng)
	}
	if opts.webdav != nil {
		var pwBox secret.Box
		if opts.webdav.password != "" {
			pwBox = secret.New(opts.webdav.password)
		}
		wdEng, err := extproto.NewWebDAVEngine(extproto.WebDAVConfig{
			BaseConfig: extproto.BaseConfig{
				FS:          sfs,
				SinkFactory: d.sinkFactory,
				Clock:       clk,
			},
			Username: opts.webdav.username,
			Password: pwBox,
		})
		if err != nil {
			d.closeAll(t, context.Background())
			t.Fatalf("extproto.NewWebDAVEngine: %v", err)
		}
		d.webdavEng = wdEng
		d.extras = append(d.extras, wdEng)
	}
	if opts.s3 != nil {
		var secBox secret.Box
		if opts.s3.secretKey != "" {
			secBox = secret.New(opts.s3.secretKey)
		}
		s3Eng, err := extproto.NewS3Engine(extproto.S3Config{
			BaseConfig: extproto.BaseConfig{
				FS:          sfs,
				SinkFactory: d.sinkFactory,
				Clock:       clk,
			},
			Endpoint:        opts.s3.endpoint,
			Region:          opts.s3.region,
			AccessKeyID:     opts.s3.accessKeyID,
			SecretAccessKey: secBox,
			UsePathStyle:    opts.s3.usePathStyle,
		})
		if err != nil {
			d.closeAll(t, context.Background())
			t.Fatalf("extproto.NewS3Engine: %v", err)
		}
		d.s3Eng = s3Eng
		d.extras = append(d.extras, s3Eng)
	}
}

func startV2Engine(
	t *testing.T,
	ctx context.Context,
	sfs *osfs.ScopedFS,
	store *sqlite.Store,
	clk ports.Clock,
	ent ports.Entropy,
	downloadDir pathalg.LocalDir,
	drivers *v2ProtocolDrivers,
) *engine.Engine {
	t.Helper()
	eng, err := engine.New(engine.Config{
		Repo:                  store,
		FS:                    sfs,
		Clock:                 clk,
		Entropy:               ent,
		DefaultTargetDir:      downloadDir,
		RangeFetcher:          drivers.fetcher,
		DiskSinkFactory:       drivers.sinkFactory,
		ExtraEngines:          drivers.extras,
		ProgressFlushInterval: 50 * time.Millisecond,
		RangeStealConfig: engine.RangeStealConfig{
			ProgressInterval: 25 * time.Millisecond,
		},
	})
	if err != nil {
		drivers.closeAll(t, ctx)
		_ = store.Close()
		t.Fatalf("engine.New: %v", err)
	}
	if err := eng.Bootstrap(ctx); err != nil {
		_ = eng.Close(ctx)
		drivers.closeAll(t, ctx)
		_ = store.Close()
		t.Fatalf("engine.Bootstrap: %v", err)
	}
	return eng
}

func startV2Servers(
	t *testing.T,
	eng *engine.Engine,
	cfgBridge compat.GlobalConfigBridge,
	drivers *v2ProtocolDrivers,
	opts v2EnvOptions,
) (*api.Handler, *aria2rpc.Handler, *httpserver.Server) {
	t.Helper()
	var apiSec, rpcSec secret.Box
	if opts.secret != "" {
		apiSec = secret.New(opts.secret)
		rpcSec = secret.New(opts.secret)
	}
	logger := slog.New(slog.DiscardHandler)
	apiHandler, err := api.NewHandler(api.Config{
		Engine:               eng,
		Secret:               apiSec,
		RuntimeConfigStore:   &v2RuntimeConfigStoreAdapter{router: drivers.ruleRouter, hasSecret: apiSec.IsValid()},
		DiskMetricsFunc:      diskMetricsBridge(drivers.sinkFactory),
		EnableMetrics:        true,
		MetricsRequireAuth:   apiSec.IsValid(),
		EnablePprof:          opts.enablePprof,
		CORSAllowOrigin:      aria2rpc.DefaultCORSAllowOrigin,
		BuildVersion:         testV2BuildVersion,
		Logger:               logger,
		SSEKeepaliveInterval: algebraic.FromStdDuration(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("api.NewHandler: %v", err)
	}

	rpcHandler, err := aria2rpc.NewHandler(aria2rpc.Config{
		Engine:          eng,
		GlobalConfig:    cfgBridge,
		Credentials:     compat.Credentials{Password: rpcSec},
		CORSAllowOrigin: aria2rpc.DefaultCORSAllowOrigin,
		BuildVersion:    testBuildVersion,
		Logger:          logger,
	})
	if err != nil {
		_ = apiHandler.Shutdown(context.Background())
		t.Fatalf("aria2rpc.NewHandler: %v", err)
	}

	gwSrv, err := httpserver.NewServer(httpserver.Config{
		CORSAllowOrigin: aria2rpc.DefaultCORSAllowOrigin,
		NativeAPI:       apiHandler,
		EnableMetrics:   true,
		EnablePprof:     opts.enablePprof,
		Logger:          logger,
		CompatMounts: []httpserver.CompatMount{{
			Name:           "aria2",
			Prefix:         aria2rpc.DefaultPathPrefix,
			IntrinsicRoute: routeprefix.Aria2IntrinsicRoute,
			Handler:        rpcHandler,
		}},
	})
	if err != nil {
		_ = rpcHandler.Shutdown(context.Background())
		_ = apiHandler.Shutdown(context.Background())
		t.Fatalf("httpserver.NewServer: %v", err)
	}
	return apiHandler, rpcHandler, gwSrv
}

func (e *v2ConformanceEnv) close() {
	if e == nil || e.closed {
		return
	}
	e.closed = true
	e.fileSrv.releaseAll()
	e.transport.CloseIdleConnections()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := e.apiHandler.Shutdown(ctx); err != nil {
		e.t.Errorf("apiHandler.Shutdown: %v", err)
	}
	if err := e.rpcHandler.Shutdown(ctx); err != nil {
		e.t.Errorf("rpcHandler.Shutdown: %v", err)
	}
	if err := e.gwSrv.Shutdown(ctx); err != nil {
		e.t.Errorf("gwSrv.Shutdown: %v", err)
	}
	e.httpSrv.Close()
	if err := e.eng.Close(ctx); err != nil {
		e.t.Errorf("eng.Close: %v", err)
	}
	e.drivers.closeAll(e.t, ctx)
	if err := e.store.Close(); err != nil {
		e.t.Errorf("store.Close: %v", err)
	}
	e.fileSrv.close()
}

func (e *v2ConformanceEnv) apiRequest(method, path string, body []byte, token string) (int, http.Header, []byte) {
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

func (e *v2ConformanceEnv) apiJSON(method, path string, payload any, token string) (int, http.Header, []byte) {
	e.t.Helper()
	var body []byte
	if payload != nil {
		var err error
		body, err = jsonv2.Marshal(payload)
		if err != nil {
			e.t.Fatalf("marshal %s %s payload: %v", method, path, err)
		}
	}
	return e.apiRequest(method, path, body, token)
}

func (e *v2ConformanceEnv) rpcPostRaw(body string) (int, http.Header, []byte) {
	e.t.Helper()
	return e.apiRequest(http.MethodPost, aria2rpc.DefaultPathPrefix+"/jsonrpc", []byte(body), "")
}

func (e *v2ConformanceEnv) rpcPostJSON(payload any) (int, http.Header, []byte) {
	e.t.Helper()
	return e.apiJSON(http.MethodPost, aria2rpc.DefaultPathPrefix+"/jsonrpc", payload, "")
}

func (e *v2ConformanceEnv) waitV2TaskState(taskID, wantState string, timeout time.Duration) api.TaskDTO {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	var last api.TaskDTO
	for {
		code, _, raw := e.apiRequest(http.MethodGet, "/kakera/api/v1/tasks/"+taskID, nil, e.secret)
		if code != http.StatusOK {
			e.t.Fatalf("GET /kakera/api/v1/tasks/%s = %d: %s", taskID, code, string(raw))
		}
		if err := jsonv2.Unmarshal(raw, &last); err != nil {
			e.t.Fatalf("unmarshal TaskDTO: %v (raw=%s)", err, string(raw))
		}
		if last.State == wantState {
			return last
		}
		if last.State == "error" && wantState != "error" {
			e.t.Fatalf("task %s entered error state while waiting for %q: kind=%s msg=%q", taskID, wantState, last.ErrorKind, last.ErrorMessage)
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for task %s state=%q; last=%+v", taskID, wantState, last)
		}
		<-ticker.C
	}
}

func (e *v2ConformanceEnv) readDownloadedFile(rel string) ([]byte, string) {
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

func mustBuildInitialProxyRules(t *testing.T) []sys.ProxyRule {
	t.Helper()
	directRule, err := sys.ParseCIDRRule("127.0.0.0/8", sys.NewDirectProxyRuleAction())
	if err != nil {
		t.Fatalf("ParseCIDRRule: %v", err)
	}
	proxyAct, err := sys.ParseProxyRuleAction("http://inituser:InitSecretPass42@127.0.0.1:9999")
	if err != nil {
		t.Fatalf("ParseProxyRuleAction: %v", err)
	}
	domRule, err := sys.NewDomainSuffixRule("initial.example", proxyAct)
	if err != nil {
		t.Fatalf("NewDomainSuffixRule: %v", err)
	}
	return []sys.ProxyRule{directRule, domRule}
}

func mustDecodeJSONInto[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var out T
	if err := jsonv2.Unmarshal(raw, &out); err != nil {
		t.Fatalf("jsonv2.Unmarshal: %v (raw=%s)", err, string(raw))
	}
	return out
}

func slicePtr(s []string) *[]string { return &s }
