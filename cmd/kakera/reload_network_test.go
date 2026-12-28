package main

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/sys"
)

func newLoopbackDoHServer(t *testing.T, ip [4]byte, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		reqWire, err := io.ReadAll(r.Body)
		if err != nil || len(reqWire) < 12 {
			http.Error(w, "bad dns query", http.StatusBadRequest)
			return
		}
		qEnd := 12
		for qEnd < len(reqWire) && reqWire[qEnd] != 0 {
			qEnd += int(reqWire[qEnd]) + 1
		}
		if qEnd+5 > len(reqWire) {
			http.Error(w, "truncated question", http.StatusBadRequest)
			return
		}
		question := reqWire[12 : qEnd+5]
		resp := make([]byte, 0, 12+len(question)+16)
		resp = append(resp, reqWire[0], reqWire[1], 0x81, 0x80, 0, 1, 0, 1, 0, 0, 0, 0)
		resp = append(resp, question...)
		resp = append(resp, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, ip[0], ip[1], ip[2], ip[3])
		w.Header().Set("Content-Type", "application/dns-message")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(resp)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func startDaemonAtPaths(t *testing.T, dlDir, stateDir, cfgFile string) (*wiredDaemon, *shutdownStack) {
	t.Helper()
	flags := &cli.ServeFlags{
		Dir:        algebraic.Some(dlDir),
		StateDir:   algebraic.Some(stateDir),
		ConfigPath: algebraic.Some(cfgFile),
	}
	stack := newShutdownStack(defaultShutdownGrace)
	daemon, err := wireDaemon(context.Background(), flags, staticEnv{}, io.Discard, stack, nil)
	if err != nil {
		_ = stack.Shutdown(context.Background())
		t.Fatalf("wireDaemon: %v", err)
	}
	return daemon, stack
}

func TestNetworkReload_DNSDoHIPPreferenceAndHTTP3(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()

	var dohHits atomic.Int64
	dohSrv := newLoopbackDoHServer(t, [4]byte{198, 51, 100, 7}, &dohHits)

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
compat:
  aria2:
    enabled: true
    secret: asec
network:
  ip_preference: auto
  enable_http3: false
bt:
  enabled: false
`, nil, true)
	r := f.daemon.reloader
	base := "http://" + r.Snapshot().BoundAddr

	rep, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"network.doh_url":       dohSrv.URL,
		"network.ip_preference": "ipv4_only",
		"network.enable_http3":  true,
	}), false, true)
	if err != nil {
		t.Fatalf("ApplyPatch(network): %v", err)
	}
	for _, want := range []string{"network.doh_url", "network.ip_preference", "network.enable_http3"} {
		if !slices.Contains(rep.Applied, want) {
			t.Fatalf("Applied = %v, missing %s", rep.Applied, want)
		}
	}

	r.mu.Lock()
	dnsW := r.dnsWrapper
	r.mu.Unlock()
	addrs, err := dnsW.LookupIPAddr(ctx, "reload.test")
	if err != nil || len(addrs) != 1 || addrs[0].String() != "198.51.100.7" || dohHits.Load() == 0 {
		t.Fatalf("DoH LookupIPAddr = (%v, %v) hits=%d, want [198.51.100.7]", addrs, err, dohHits.Load())
	}
	if _, err := dnsW.LookupIPAddr(ctx, "::1"); !errors.Is(err, sys.ErrNoMatchingIPAddress) {
		t.Fatalf("ipv4_only LookupIPAddr(::1) = %v, want ErrNoMatchingIPAddress", err)
	}
	if slices.Contains(getRPCEnabledFeatures(t, f.client, base, "token:asec"), "IPv6") {
		t.Fatal("expected IPv6 omitted from aria2.getVersion")
	}

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"network.doh_url":       "",
		"network.dns_servers":   []string{"127.0.0.1:5353"},
		"network.ip_preference": "auto",
		"network.enable_http3":  false,
	}), false, true); err != nil {
		t.Fatalf("ApplyPatch(network restore): %v", err)
	}
	if !slices.Contains(getRPCEnabledFeatures(t, f.client, base, "token:asec"), "IPv6") {
		t.Fatal("expected IPv6 restored in aria2.getVersion")
	}
	if _, err := dnsW.LookupIPAddr(ctx, "::1"); err != nil {
		t.Fatalf("auto LookupIPAddr(::1) = %v, want nil", err)
	}
	if r.Snapshot().Config.Network.EnableHTTP3 {
		t.Fatal("expected EnableHTTP3=false in snapshot")
	}
}

func getRPCEnabledFeatures(t *testing.T, client *http.Client, base, token string) []string {
	t.Helper()
	_, ver := callEntryJSONRPC(t, client, base, "aria2.getVersion", token)
	verMap, _ := ver["result"].(map[string]any)
	featsAny, _ := verMap["enabledFeatures"].([]any)
	out := make([]string, 0, len(featsAny))
	for _, item := range featsAny {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestNetworkReload_ProxyRulesRedactedRoundTripPersistenceAndSIGHUP(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatalf("mkdir dlDir: %v", err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir stateDir: %v", err)
	}
	cfgFile := filepath.Join(root, "kakera.yaml")
	yamlV1 := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
bt:
  enabled: false
proxy:
  all_proxy: "http://admin:GlobalSecret@127.0.0.1:8080"
  no_proxy: ["local.test"]
  rules:
    - kind: domain_suffix
      pattern: cn
      action: direct
`
	if err := os.WriteFile(cfgFile, []byte(yamlV1), 0o600); err != nil {
		t.Fatalf("write yamlV1: %v", err)
	}

	d1, s1 := startDaemonAtPaths(t, dlDir, stateDir, cfgFile)
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	base1 := "http://" + d1.reloader.Snapshot().BoundAddr

	st, body := doV1HTTP(t, client, http.MethodGet, base1+"/kakera/api/v1/config", "sec", "")
	if st != http.StatusOK || strings.Contains(body, "GlobalSecret") {
		t.Fatalf("initial GET /kakera/api/v1/config = (%d, %s)", st, body)
	}
	var initSnap api.RuntimeConfigSnapshotDTO
	if err := jsonv2.Unmarshal([]byte(body), &initSnap); err != nil || len(initSnap.Values.Proxy.Rules) != 1 || initSnap.Values.Proxy.Rules[0].Pattern != "cn" {
		t.Fatalf("initial GET proxy.rules = %+v (err=%v), want 1 user rule", initSnap.Values.Proxy.Rules, err)
	}

	patchBody := `{"patch":{"proxy.rules":[{"kind":"domain_suffix","pattern":"cn","action":"direct"},{"kind":"keyword","pattern":"mirror","action":"proxy","proxy_url":"http://alice:RulePass1@127.0.0.1:7890"}]}}`
	st, body = doV1HTTP(t, client, http.MethodPatch, base1+"/kakera/api/v1/config", "sec", patchBody)
	if st != http.StatusOK || strings.Contains(body, "RulePass1") || strings.Contains(body, "GlobalSecret") {
		t.Fatalf("PATCH add rule = (%d, %s)", st, body)
	}
	var afterPatch api.RuntimeConfigMutationDTO
	if err := jsonv2.Unmarshal([]byte(body), &afterPatch); err != nil || len(afterPatch.Snapshot.Values.Proxy.Rules) != 2 {
		t.Fatalf("after PATCH rules = %+v (err=%v), want 2", afterPatch.Snapshot.Values.Proxy.Rules, err)
	}

	reordered, err := jsonv2.Marshal(map[string]any{
		"patch": map[string]any{
			"proxy.rules": []api.ProxyRuleDTO{
				afterPatch.Snapshot.Values.Proxy.Rules[1],
				afterPatch.Snapshot.Values.Proxy.Rules[0],
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal reordered: %v", err)
	}
	st, body = doV1HTTP(t, client, http.MethodPatch, base1+"/kakera/api/v1/config", "sec", string(reordered))
	if st != http.StatusOK || strings.Contains(body, "RulePass1") {
		t.Fatalf("round-trip PATCH = (%d, %s)", st, body)
	}

	yamlV2 := strings.ReplaceAll(yamlV1, "pattern: cn", "pattern: yaml-only")
	if err := os.WriteFile(cfgFile, []byte(yamlV2), 0o600); err != nil {
		t.Fatalf("write yamlV2: %v", err)
	}
	if _, err := d1.reloader.ReloadFromYAML(ctx, false, false, true); err != nil {
		t.Fatalf("ReloadFromYAML: %v", err)
	}
	assertProxyRouterRuleAndFallback(t, d1.reloader.proxyWrapper)

	tr.CloseIdleConnections()
	if err := s1.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown d1: %v", err)
	}

	d2, s2 := startDaemonAtPaths(t, dlDir, stateDir, cfgFile)
	defer func() {
		tr.CloseIdleConnections()
		if err := s2.Shutdown(ctx); err != nil {
			t.Errorf("shutdown d2: %v", err)
		}
	}()
	assertProxyRouterRuleAndFallback(t, d2.reloader.proxyWrapper)

	base2 := "http://" + d2.reloader.Snapshot().BoundAddr
	st, body = doV1HTTP(t, client, http.MethodPatch, base2+"/kakera/api/v1/config", "sec", `{"patch":{"proxy.rules":[]}}`)
	if st != http.StatusOK {
		t.Fatalf("PATCH proxy.rules [] = (%d, %s), want 200", st, body)
	}
	assertRouteKindAddr(t, d2.reloader.proxyWrapper, "https://local.test/file", ports.ProxyKindDirect, "")
	assertRouteKindAddr(t, d2.reloader.proxyWrapper, "https://example.org/file", ports.ProxyKindHTTP, "127.0.0.1:8080")
}

func assertProxyRouterRuleAndFallback(t *testing.T, proxy *swappableProxyRouter) {
	t.Helper()
	ctx := context.Background()
	tgt, err := proxy.Route(ctx, "https://cdn.example/mirror/a")
	if err != nil || tgt.Address != "127.0.0.1:7890" || !tgt.Password.EqualString("RulePass1") {
		t.Fatalf("Route(mirror) = (%+v, %v), want 127.0.0.1:7890 with RulePass1", tgt, err)
	}
	fb, err := proxy.Route(ctx, "https://example.org/a")
	if err != nil || fb.Address != "127.0.0.1:8080" || !fb.Password.EqualString("GlobalSecret") {
		t.Fatalf("Route(fallback) = (%+v, %v), want 127.0.0.1:8080 with GlobalSecret", fb, err)
	}
}

func TestNetworkReload_ProxyStoreDBErrorAndNoProxyPreflight(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()

	f := startEntryDaemon(t, `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: sec
api:
  enabled: true
compat:
  aria2:
    enabled: true
    secret: asec
bt:
  enabled: false
proxy:
  all_proxy: "http://127.0.0.1:8080"
  no_proxy: ["initial.local"]
`, nil, true)
	r := f.daemon.reloader
	base := "http://" + r.Snapshot().BoundAddr

	failing := newStubRuntimeConfigRepo(nil)
	failing.saveErr = []error{errors.New("sqlite: disk I/O error")}
	r.mu.Lock()
	origStore := r.store
	r.store = failing
	r.mu.Unlock()

	st, body := doV1HTTP(t, f.client, http.MethodPatch, base+"/kakera/api/v1/config", "sec", `{"patch":{"proxy.rules":[{"kind":"default","action":"direct"}]}}`)
	r.mu.Lock()
	r.store = origStore
	r.mu.Unlock()
	if st != http.StatusInternalServerError || !strings.Contains(body, `"code":"`+api.CodeInternalError+`"`) {
		t.Fatalf("PATCH with DB error = (%d, %s), want 500 %s", st, body, api.CodeInternalError)
	}
	assertRouteKindAddr(t, r.proxyWrapper, "https://example.org/a", ports.ProxyKindHTTP, "127.0.0.1:8080")

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"proxy.no_proxy": []string{"bad\x00host"}}), false, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("invalid no_proxy err = %v, want ErrInvalidConfig", err)
	}
	_, goptBefore := callEntryJSONRPC(t, f.client, base, "aria2.getGlobalOption", "token:asec")
	beforeMap, _ := goptBefore["result"].(map[string]any)
	if beforeMap["no-proxy"] != "initial.local" {
		t.Fatalf("no-proxy mutated after rejected patch: %+v", beforeMap)
	}

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"proxy.no_proxy": []string{}}), false, true); err != nil {
		t.Fatalf("clear no_proxy: %v", err)
	}
	_, gopt := callEntryJSONRPC(t, f.client, base, "aria2.getGlobalOption", "token:asec")
	afterMap, _ := gopt["result"].(map[string]any)
	if _, exists := afterMap["no-proxy"]; exists {
		t.Fatalf("expected no-proxy removed after clear, got %+v", afterMap)
	}
}

func TestNetworkReload_ProxyAllProxyAndNoProxyHotReload(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()

	storeDir := filepath.Join(t.TempDir(), "dl")
	yamlBody := "storage:\n  dir: " + storeDir + "\nproxy:\n  all_proxy: http://127.0.0.1:8080\n"
	env := staticEnv{config.EnvNoProxy: "localhost"}
	h := newCoreReloaderHarness(t, yamlBody, env, false, true, false, nil)
	snap := h.reloader.Snapshot()
	proxy, err := newSwappableProxyRouter(&snap.Config, nil)
	if err != nil {
		t.Fatalf("newSwappableProxyRouter: %v", err)
	}
	defer func() { _ = proxy.Close() }()
	h.reloader.mu.Lock()
	h.reloader.proxyWrapper = proxy
	h.reloader.mu.Unlock()

	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"proxy.all_proxy": "http://127.0.0.1:9090"}), false, true); err != nil {
		t.Fatalf("set DB proxy.all_proxy: %v", err)
	}
	assertRouteKindAddr(t, proxy, "https://localhost/file", ports.ProxyKindDirect, "")
	assertRouteKindAddr(t, proxy, "https://example.org/file", ports.ProxyKindHTTP, "127.0.0.1:9090")

	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{"proxy.all_proxy": ""}), false, true); err != nil {
		t.Fatalf("clear DB proxy.all_proxy: %v", err)
	}
	assertRouteKindAddr(t, proxy, "https://example.org/file", ports.ProxyKindDirect, "")
	if _, calls := h.lastGlobal(); calls != 0 {
		t.Fatalf("proxy-only reload must not call ApplyGlobalOptions, got %d", calls)
	}
}

func TestNetworkReload_HooksLazyLifecycleAndPrepareAbort(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()
	ev := mustNewTestHookEvent(t, fsm.HookComplete)

	var hits1, hits2 atomic.Int64
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits1.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv1.Close()
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits2.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv2.Close()

	f := startEntryDaemon(t, "server:\n  listen_addr: 127.0.0.1\n  listen_port: 0\n  secret: sec\nbt:\n  enabled: false\n", nil, true)
	r := f.daemon.reloader
	if r.hookWrapper == nil || r.hookWrapper.cur != nil {
		t.Fatalf("expected lazy hookWrapper with cur==nil, got %v", r.hookWrapper)
	}

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"hooks.webhooks": []map[string]any{{"url": srv1.URL, "max_retries": 0}},
	}), false, true); err != nil {
		t.Fatalf("patch hooks 0->N: %v", err)
	}
	if r.hookWrapper.cur == nil {
		t.Fatal("expected hookWrapper lazily initialized")
	}
	mustDispatchAndFlush(t, ctx, r.hookWrapper, ev)
	if hits1.Load() != 1 {
		t.Fatalf("hits1 = %d, want 1", hits1.Load())
	}

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"hooks.webhooks": []map[string]any{{"url": srv2.URL, "max_retries": 0}},
	}), false, true); err != nil {
		t.Fatalf("patch hooks N->N: %v", err)
	}
	mustDispatchAndFlush(t, ctx, r.hookWrapper, ev)
	if hits2.Load() != 1 {
		t.Fatalf("hits2 = %d, want 1", hits2.Load())
	}

	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"hooks.webhooks": []map[string]any{},
	}), false, true); err != nil {
		t.Fatalf("patch hooks N->0: %v", err)
	}
	if r.hookWrapper.cur == nil {
		t.Fatal("expected worker pool retained after N->0")
	}
	mustDispatchAndFlush(t, ctx, r.hookWrapper, ev)
	if hits1.Load() != 1 || hits2.Load() != 1 {
		t.Fatalf("unexpected delivery after N->0: hits1=%d hits2=%d", hits1.Load(), hits2.Load())
	}
}

func TestNetworkReload_PrepareAbortOnDBFailure(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()

	h := newTestReloader(t, nil, nil, nil, nil)
	snap := h.reloader.Snapshot()
	initDNS, err := snap.Config.NewDNSResolver()
	if err != nil {
		t.Fatalf("NewDNSResolver: %v", err)
	}
	dnsW, err := newSwappableDNSResolver(initDNS)
	if err != nil {
		t.Fatalf("newSwappableDNSResolver: %v", err)
	}
	defer func() { _ = dnsW.Close() }()
	proxyW, err := newSwappableProxyRouter(&snap.Config, dnsW)
	if err != nil {
		t.Fatalf("newSwappableProxyRouter: %v", err)
	}
	defer func() { _ = proxyW.Close() }()
	hookW, err := newSwappableHookDispatcher(sys.NewRealClock(), nil, nil)
	if err != nil {
		t.Fatalf("newSwappableHookDispatcher: %v", err)
	}
	defer func() { _ = hookW.Close() }()

	h.reloader.mu.Lock()
	h.reloader.dnsWrapper = dnsW
	h.reloader.proxyWrapper = proxyW
	h.reloader.hookWrapper = hookW
	h.reloader.mu.Unlock()
	h.store.saveErr = []error{errors.New("injected save failure")}

	if _, err := h.reloader.ApplyPatch(ctx, makeSparse(t, map[string]any{
		"network.ip_preference": "ipv4_only",
		"proxy.all_proxy":       "http://127.0.0.1:8080",
		"hooks.webhooks":        []map[string]any{{"url": "http://127.0.0.1:18080/hook", "max_retries": 0}},
	}), false, true); err == nil {
		t.Fatal("expected ApplyPatch to fail on injected DB error")
	}
	if hookW.cur != nil {
		t.Fatal("aborted 0->N prepare must not install hook dispatcher")
	}
	assertRouteKindAddr(t, proxyW, "https://example.org/a", ports.ProxyKindDirect, "")
}
