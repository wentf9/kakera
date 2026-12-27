package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/hook"
	"github.com/wentf9/kakera/internal/host/sys"
)

type stubWrapperDNS struct {
	addr netip.Addr
}

func (s stubWrapperDNS) LookupIPAddr(_ context.Context, _ string) ([]netip.Addr, error) {
	return []netip.Addr{s.addr}, nil
}

func mustLoadWrapperConfig(t *testing.T, yamlDoc string) *config.Config {
	t.Helper()
	cfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}
	return cfg
}

func mustNewTestDNSResolver(t *testing.T, ip string) *sys.CustomDNSResolver {
	t.Helper()
	r, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
		Fallback: stubWrapperDNS{addr: netip.MustParseAddr(ip)},
	})
	if err != nil {
		t.Fatalf("NewCustomDNSResolver: %v", err)
	}
	return r
}

func mustNewTestHookEvent(t *testing.T, kind fsm.HookKind) ports.HookEvent {
	t.Helper()
	gid, err := task.ParseGID("0123456789abcdef")
	if err != nil {
		t.Fatalf("ParseGID: %v", err)
	}
	dir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	return ports.HookEvent{
		Hook:       kind,
		TaskID:     task.TaskID(42),
		GID:        gid,
		Name:       "sample.bin",
		TargetDir:  dir,
		OccurredAt: time.Unix(1_700_000_000, 0).UTC(),
	}
}

func TestSwappableDNSResolver_FailClosedAndSwap(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	assertSwappableDNSFailClosed(t, ctx)

	var uninitInner sys.CustomDNSResolver
	w, err := newSwappableDNSResolver(mustNewTestDNSResolver(t, "10.0.0.1"))
	if err != nil {
		t.Fatalf("newSwappableDNSResolver: %v", err)
	}
	defer func() { _ = w.Close() }()

	if !w.IsValid() {
		t.Fatal("initialized swappableDNSResolver must be valid")
	}
	if err := w.Swap(nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Swap(nil) = %v, want ErrInvalidConfig", err)
	}
	if err := w.Swap(&uninitInner); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Swap(uninit) = %v, want ErrInvalidConfig", err)
	}
	assertLookupSingleIP(t, w, "10.0.0.1")

	if err := w.Swap(mustNewTestDNSResolver(t, "10.0.0.2")); err != nil {
		t.Fatalf("Swap(10.0.0.2): %v", err)
	}
	assertLookupSingleIP(t, w, "10.0.0.2")
}

func assertSwappableDNSFailClosed(t *testing.T, ctx context.Context) {
	t.Helper()
	var nilDNS *swappableDNSResolver
	var zeroDNS swappableDNSResolver
	var uninitInner sys.CustomDNSResolver

	if nilDNS.IsValid() || zeroDNS.IsValid() {
		t.Fatal("nil and zero swappableDNSResolver must be invalid")
	}
	if _, err := nilDNS.LookupIPAddr(ctx, "example.com"); !errors.Is(err, sys.ErrInvalidDNSResolver) {
		t.Fatalf("nil LookupIPAddr = %v, want ErrInvalidDNSResolver", err)
	}
	if _, err := zeroDNS.LookupIPAddr(ctx, "example.com"); !errors.Is(err, sys.ErrInvalidDNSResolver) {
		t.Fatalf("zero LookupIPAddr = %v, want ErrInvalidDNSResolver", err)
	}
	if err := nilDNS.Swap(mustNewTestDNSResolver(t, "10.0.0.1")); !errors.Is(err, sys.ErrInvalidDNSResolver) {
		t.Fatalf("nil Swap = %v, want ErrInvalidDNSResolver", err)
	}
	if err := zeroDNS.Swap(mustNewTestDNSResolver(t, "10.0.0.1")); !errors.Is(err, sys.ErrInvalidDNSResolver) {
		t.Fatalf("zero Swap = %v, want ErrInvalidDNSResolver", err)
	}
	if err := nilDNS.Close(); err != nil {
		t.Fatalf("nil Close = %v, want nil", err)
	}
	if err := zeroDNS.Close(); err != nil {
		t.Fatalf("zero Close = %v, want nil", err)
	}
	if _, err := newSwappableDNSResolver(nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("new(nil) = %v, want ErrInvalidConfig", err)
	}
	if _, err := newSwappableDNSResolver(&uninitInner); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("new(uninit) = %v, want ErrInvalidConfig", err)
	}
}

func assertLookupSingleIP(t *testing.T, r ports.DNSResolver, want string) {
	t.Helper()
	addrs, err := r.LookupIPAddr(context.Background(), "example.com")
	if err != nil || len(addrs) != 1 || addrs[0].String() != want {
		t.Fatalf("LookupIPAddr = (%v, %v), want [%s]", addrs, err, want)
	}
}

func runDNSLookupWorker(ctx context.Context, w *swappableDNSResolver) error {
	for range 64 {
		got, err := w.LookupIPAddr(ctx, "example.com")
		if errors.Is(err, sys.ErrInvalidDNSResolver) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(got) != 1 {
			return errors.New("unexpected empty DNS result")
		}
	}
	return nil
}

func runDNSSwapWorker(w *swappableDNSResolver) error {
	ips := []string{"10.0.0.2", "10.0.0.3"}
	for i := range 32 {
		next, err := sys.NewCustomDNSResolver(sys.CustomDNSConfig{
			Fallback: stubWrapperDNS{addr: netip.MustParseAddr(ips[i%len(ips)])},
		})
		if err != nil {
			return err
		}
		if err := w.Swap(next); err != nil && !errors.Is(err, sys.ErrInvalidDNSResolver) {
			return err
		}
	}
	return nil
}

func TestSwappableDNSResolver_ConcurrentSwapAndClose(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	w, err := newSwappableDNSResolver(mustNewTestDNSResolver(t, "10.0.0.1"))
	if err != nil {
		t.Fatalf("newSwappableDNSResolver: %v", err)
	}
	if err := conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		for range 4 {
			if goErr := n.Go(func(context.Context) error { return runDNSLookupWorker(runCtx, w) }); goErr != nil {
				return goErr
			}
		}
		if goErr := n.Go(func(context.Context) error { return runDNSSwapWorker(w) }); goErr != nil {
			return goErr
		}
		return n.Go(func(context.Context) error { return w.Close() })
	}); err != nil {
		t.Fatalf("concurrent DNS test: %v", err)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
	if w.IsValid() || w.cur.Load() != nil {
		t.Fatalf("closed DNS wrapper invalid=%v cur=%v", !w.IsValid(), w.cur.Load())
	}
	if err := w.Swap(mustNewTestDNSResolver(t, "10.0.0.4")); !errors.Is(err, sys.ErrInvalidDNSResolver) {
		t.Fatalf("Swap after Close = %v, want ErrInvalidDNSResolver", err)
	}
	if _, err := w.LookupIPAddr(ctx, "example.com"); !errors.Is(err, sys.ErrInvalidDNSResolver) {
		t.Fatalf("LookupIPAddr after Close = %v, want ErrInvalidDNSResolver", err)
	}
}

func TestSwappableProxyRouter_FailClosedTransitionsAndConfiguredRules(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	assertSwappableProxyFailClosed(t, ctx)

	initialCfg := mustLoadWrapperConfig(t, `
proxy:
  all_proxy: "http://u:InitPass@127.0.0.1:8080"
  no_proxy: ["internal.local"]
`)
	r, err := newSwappableProxyRouter(initialCfg, nil)
	if err != nil {
		t.Fatalf("newSwappableProxyRouter: %v", err)
	}
	defer func() { _ = r.Close() }()

	if got := r.ConfiguredRules(); len(got) != 0 {
		t.Fatalf("initial ConfiguredRules = %+v, want empty", got)
	}
	assertRouteKindAddr(t, r, "https://example.com/a", ports.ProxyKindHTTP, "127.0.0.1:8080")
	assertRouteKindAddr(t, r, "https://internal.local/a", ports.ProxyKindDirect, "")

	noProxyStatic := mustLoadWrapperConfig(t, `
proxy:
  all_proxy: "http://u:InitPass@127.0.0.1:8080"
  no_proxy: ["bypass.example"]
`)
	stagedNP, err := r.Prepare(noProxyStatic, false)
	if err != nil {
		t.Fatalf("Prepare(noProxyStatic): %v", err)
	}
	noProxyStatic.Proxy.NoProxy[0] = "mutated.example"
	if err := r.Commit(stagedNP); err != nil {
		t.Fatalf("Commit(noProxyStatic): %v", err)
	}
	assertRouteKindAddr(t, r, "https://bypass.example/a", ports.ProxyKindDirect, "")
	assertRouteKindAddr(t, r, "https://mutated.example/a", ports.ProxyKindHTTP, "127.0.0.1:8080")

	abortedProxy, err := r.Prepare(initialCfg, true)
	if err != nil {
		t.Fatalf("Prepare(abortedProxy): %v", err)
	}
	abortedProxy.abort()

	badCfg := config.DefaultConfig()
	badCfg.Proxy.NoProxy = []string{"bad\x00host"}
	if _, err := r.Prepare(badCfg, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Prepare(bad no_proxy) = %v, want ErrInvalidConfig", err)
	}
	if err := r.Commit(nil); err != nil {
		t.Fatalf("Commit(nil) = %v, want nil", err)
	}

	assertSwappableProxyRuleTransitions(t, r)

	pending, err := r.Prepare(initialCfg, true)
	if err != nil {
		t.Fatalf("Prepare(pending): %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if err := r.Commit(pending); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("Commit after Close = %v, want ErrRouterClosed", err)
	}
	if _, err := r.Route(ctx, "https://other.example/x"); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("Route after Close = %v, want ErrRouterClosed", err)
	}
}

func assertSwappableProxyRuleTransitions(t *testing.T, r *swappableProxyRouter) {
	t.Helper()
	rulesNoDefault := mustLoadWrapperConfig(t, `
proxy:
  all_proxy: "http://u:InitPass@127.0.0.1:8080"
  no_proxy: ["internal.local"]
  rules:
    - kind: domain_suffix
      pattern: direct.example
      action: direct
`)
	staged, err := r.Prepare(rulesNoDefault, true)
	if err != nil {
		t.Fatalf("Prepare(rulesNoDefault): %v", err)
	}
	if err := r.Commit(staged); err != nil {
		t.Fatalf("Commit(rulesNoDefault): %v", err)
	}
	if err := r.Commit(staged); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("second Commit = %v, want ErrInvalidConfig", err)
	}
	assertRouteKindAddr(t, r, "https://a.direct.example/x", ports.ProxyKindDirect, "")
	assertRouteKindAddr(t, r, "https://other.example/x", ports.ProxyKindHTTP, "127.0.0.1:8080")
	if got := r.ConfiguredRules(); len(got) != 1 || got[0].Pattern != "direct.example" {
		t.Fatalf("ConfiguredRules = %+v, want 1 user rule without synthetic default", got)
	}

	noProxyOnly := mustLoadWrapperConfig(t, `
proxy:
  all_proxy: "http://u:InitPass@127.0.0.1:8080"
  no_proxy: ["ignored.example"]
`)
	stagedNP, err := r.Prepare(noProxyOnly, false)
	if err != nil {
		t.Fatalf("Prepare(noProxyOnly): %v", err)
	}
	if err := r.Commit(stagedNP); err != nil {
		t.Fatalf("Commit(noProxyOnly): %v", err)
	}
	assertRouteKindAddr(t, r, "https://other.example/x", ports.ProxyKindHTTP, "127.0.0.1:8080")

	rulesUpdatedFallback := mustLoadWrapperConfig(t, `
proxy:
  all_proxy: "socks5://127.0.0.1:1080"
  no_proxy: ["bypass.example"]
  rules:
    - kind: domain_suffix
      pattern: direct.example
      action: direct
`)
	if err := r.Apply(rulesUpdatedFallback); err != nil {
		t.Fatalf("Apply(rulesUpdatedFallback): %v", err)
	}
	assertRouteKindAddr(t, r, "https://other.example/x", ports.ProxyKindSOCKS5, "127.0.0.1:1080")
	if got := r.ConfiguredRules(); len(got) != 1 {
		t.Fatalf("ConfiguredRules len = %d, want 1", len(got))
	}

	rulesExplicitDefault := mustLoadWrapperConfig(t, `
proxy:
  all_proxy: "socks5://127.0.0.1:1080"
  rules:
    - kind: domain_suffix
      pattern: corp.example
      action: proxy
      proxy_url: "http://127.0.0.1:7890"
    - kind: default
      action: direct
`)
	if err := r.Apply(rulesExplicitDefault); err != nil {
		t.Fatalf("Apply(rulesExplicitDefault): %v", err)
	}
	if got := r.ConfiguredRules(); len(got) != 2 || got[1].Kind != sys.ProxyRuleKindDefault {
		t.Fatalf("ConfiguredRules(explicit) = %+v, want 2 rules including default", got)
	}
	assertRouteKindAddr(t, r, "https://other.example/x", ports.ProxyKindDirect, "")

	staticCfg := mustLoadWrapperConfig(t, `
proxy:
  all_proxy: "http://127.0.0.1:9090"
  no_proxy: ["bypass.example"]
`)
	if err := r.Apply(staticCfg); err != nil {
		t.Fatalf("Apply(staticCfg): %v", err)
	}
	if got := r.ConfiguredRules(); len(got) != 0 {
		t.Fatalf("ConfiguredRules(static) = %+v, want empty", got)
	}
	assertRouteKindAddr(t, r, "https://bypass.example/x", ports.ProxyKindDirect, "")
	assertRouteKindAddr(t, r, "https://other.example/x", ports.ProxyKindHTTP, "127.0.0.1:9090")
}

func assertSwappableProxyFailClosed(t *testing.T, ctx context.Context) {
	t.Helper()
	var nilProxy *swappableProxyRouter
	var zeroProxy swappableProxyRouter
	if nilProxy.IsValid() || zeroProxy.IsValid() {
		t.Fatal("nil and zero swappableProxyRouter must be invalid")
	}
	if _, err := nilProxy.Route(ctx, "https://example.com"); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("nil Route = %v, want ErrRouterClosed", err)
	}
	if _, err := zeroProxy.Route(ctx, "https://example.com"); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("zero Route = %v, want ErrRouterClosed", err)
	}
	if _, err := zeroProxy.Prepare(config.DefaultConfig(), true); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("zero Prepare = %v, want ErrRouterClosed", err)
	}
	if err := zeroProxy.Commit(&stagedProxyReload{}); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("zero Commit = %v, want ErrRouterClosed", err)
	}
	if err := nilProxy.Commit(&stagedProxyReload{}); !errors.Is(err, sys.ErrRouterClosed) {
		t.Fatalf("nil Commit = %v, want ErrRouterClosed", err)
	}
	if len(nilProxy.ConfiguredRules()) != 0 || len(zeroProxy.ConfiguredRules()) != 0 {
		t.Fatal("nil/zero ConfiguredRules must be empty")
	}
	if err := nilProxy.Close(); err != nil {
		t.Fatalf("nil Close = %v, want nil", err)
	}
	if err := zeroProxy.Close(); err != nil {
		t.Fatalf("zero Close = %v, want nil", err)
	}
	if _, err := newSwappableProxyRouter(nil, nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("new(nil) = %v, want ErrInvalidConfig", err)
	}
}

func assertRouteKindAddr(t *testing.T, r config.ClosableProxyRouter, rawURL string, kind ports.ProxyKind, addr string) {
	t.Helper()
	got, err := r.Route(context.Background(), rawURL)
	if err != nil || got.Kind != kind || got.Address != addr {
		t.Fatalf("Route(%s) = (%+v, %v), want (%v, %q)", rawURL, got, err, kind, addr)
	}
}

func runProxyRouteWorker(ctx context.Context, r *swappableProxyRouter, stop *atomic.Bool) error {
	for !stop.Load() {
		got, err := r.Route(ctx, "https://example.com/file")
		if err != nil {
			return err
		}
		if got.Kind != ports.ProxyKindHTTP || (got.Address != "127.0.0.1:8081" && got.Address != "127.0.0.1:8082") {
			return fmt.Errorf("observed transient non-proxy route: %s", got.String())
		}
		_ = r.ConfiguredRules()
	}
	return nil
}

func TestSwappableProxyRouter_ConcurrentModeSwitchNoEmptyWindow(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	cfgs := []*config.Config{
		mustLoadWrapperConfig(t, "proxy:\n  all_proxy: \"http://127.0.0.1:8081\"\n"),
		mustLoadWrapperConfig(t, "proxy:\n  rules:\n    - kind: default\n      action: proxy\n      proxy_url: \"http://127.0.0.1:8082\"\n"),
	}
	r, err := newSwappableProxyRouter(cfgs[0], nil)
	if err != nil {
		t.Fatalf("newSwappableProxyRouter: %v", err)
	}
	defer func() { _ = r.Close() }()

	oldStatic := r.static
	if oldStatic == nil || r.rules != nil {
		t.Fatalf("expected mutually exclusive static router, got static=%v rules=%v", r.static, r.rules)
	}
	if err := r.Apply(cfgs[1]); err != nil {
		t.Fatalf("Apply(rules): %v", err)
	}
	oldRules := r.rules
	if r.static != nil || oldRules == nil {
		t.Fatalf("expected mutually exclusive rule router, got static=%v rules=%v", r.static, r.rules)
	}
	assertRouteKindAddr(t, oldStatic, "https://example.com/file", ports.ProxyKindHTTP, "127.0.0.1:8081")
	if err := r.Apply(cfgs[0]); err != nil {
		t.Fatalf("Apply(static): %v", err)
	}
	if r.static == oldStatic {
		t.Fatal("expected fresh StaticProxyRouter instance after cross-mode switch")
	}
	assertRouteKindAddr(t, oldRules, "https://example.com/file", ports.ProxyKindHTTP, "127.0.0.1:8082")

	if err := conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		var stop atomic.Bool
		for range 4 {
			if goErr := n.Go(func(context.Context) error { return runProxyRouteWorker(runCtx, r, &stop) }); goErr != nil {
				return goErr
			}
		}
		return n.Go(func(context.Context) error {
			defer stop.Store(true)
			for i := range 200 {
				if aErr := r.Apply(cfgs[(i+1)%2]); aErr != nil {
					return aErr
				}
			}
			return nil
		})
	}); err != nil {
		t.Fatalf("concurrent mode switch: %v", err)
	}
}

func TestSwappableHookDispatcher_FailClosedLazyLifecycleAndAbort(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	ev := mustNewTestHookEvent(t, fsm.HookComplete)

	assertSwappableHookFailClosed(t, ctx, ev)

	h, err := newSwappableHookDispatcher(sys.NewRealClock(), nil, nil)
	if err != nil {
		t.Fatalf("newSwappableHookDispatcher: %v", err)
	}
	defer func() { _ = h.Close() }()

	if !h.IsValid() || h.cur != nil {
		t.Fatalf("initial hook wrapper valid=%v cur=%v", h.IsValid(), h.cur)
	}
	if err := h.Dispatch(ctx, ev); err != nil {
		t.Fatalf("empty Dispatch = %v, want nil", err)
	}
	if err := h.Flush(ctx); err != nil {
		t.Fatalf("empty Flush = %v, want nil", err)
	}
	if _, err := h.Prepare(nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Prepare(nil) = %v, want ErrInvalidConfig", err)
	}
	if err := h.Commit(nil); err != nil {
		t.Fatalf("Commit(nil) = %v, want nil", err)
	}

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

	cfg1 := mustLoadWrapperConfig(t, "hooks:\n  webhooks:\n    - url: "+srv1.URL+"\n      max_retries: 0\n")
	cfg2 := mustLoadWrapperConfig(t, "hooks:\n  webhooks:\n    - url: "+srv2.URL+"\n      max_retries: 0\n")

	aborted, err := h.Prepare(cfg1)
	if err != nil {
		t.Fatalf("Prepare(abort): %v", err)
	}
	aborted.abort()
	if h.cur != nil {
		t.Fatal("abort must not install dispatcher")
	}

	s1, err := h.Prepare(cfg1)
	if err != nil {
		t.Fatalf("Prepare(s1): %v", err)
	}
	s2, err := h.Prepare(cfg2)
	if err != nil {
		s1.abort()
		t.Fatalf("Prepare(s2): %v", err)
	}
	defer s2.abort()

	if err := h.Commit(s1); err != nil {
		t.Fatalf("Commit(s1): %v", err)
	}
	if err := h.Commit(s1); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("second Commit(s1) = %v, want ErrInvalidConfig", err)
	}
	mustDispatchAndFlush(t, ctx, h, ev)
	if hits1.Load() != 1 {
		t.Fatalf("hits1 = %d, want 1", hits1.Load())
	}

	if err := h.Commit(s2); err != nil {
		t.Fatalf("Commit(s2): %v", err)
	}
	mustDispatchAndFlush(t, ctx, h, ev)
	if hits2.Load() != 1 {
		t.Fatalf("hits2 = %d, want 1", hits2.Load())
	}

	if err := h.Apply(config.DefaultConfig()); err != nil {
		t.Fatalf("Apply(empty): %v", err)
	}
	if h.cur == nil {
		t.Fatal("expected worker pool retained after N -> 0")
	}
	mustDispatchAndFlush(t, ctx, h, ev)
	if hits1.Load() != 1 || hits2.Load() != 1 {
		t.Fatalf("unexpected delivery after clear: hits1=%d hits2=%d", hits1.Load(), hits2.Load())
	}
}

func TestSwappableHookDispatcher_FlushCloseNoDeadlock(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	ev := mustNewTestHookEvent(t, fsm.HookComplete)

	started := make(chan struct{})
	release := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer func() {
		close(release)
		slowSrv.Close()
	}()

	h, err := newSwappableHookDispatcher(sys.NewRealClock(), nil, nil)
	if err != nil {
		t.Fatalf("newSwappableHookDispatcher: %v", err)
	}
	slowCfg := config.DefaultConfig()
	slowCfg.Hooks.Webhooks = []config.WebhookConfig{{
		URL:           slowSrv.URL,
		Timeout:       algebraic.FromStdDuration(5 * time.Second),
		MaxRetries:    algebraic.Some(0),
		RetryBaseWait: algebraic.FromStdDuration(time.Millisecond),
	}}
	if err := h.Apply(slowCfg); err != nil {
		_ = h.Close()
		t.Fatalf("Apply(slowCfg): %v", err)
	}
	pendingClose, err := h.Prepare(config.DefaultConfig())
	if err != nil {
		_ = h.Close()
		t.Fatalf("Prepare(pendingClose): %v", err)
	}
	defer pendingClose.abort()

	if err := h.Dispatch(ctx, ev); err != nil {
		_ = h.Close()
		t.Fatalf("Dispatch(slow): %v", err)
	}
	<-started

	flushErrCh := make(chan error, 1)
	n, err := conc.NewNursery(ctx)
	if err != nil {
		_ = h.Close()
		t.Fatalf("NewNursery: %v", err)
	}
	if err := n.Go(func(nCtx context.Context) error {
		flushErrCh <- h.Flush(nCtx)
		return nil
	}); err != nil {
		_ = h.Close()
		_ = n.Close()
		t.Fatalf("Nursery.Go: %v", err)
	}

	if err := h.Close(); err != nil {
		_ = n.Close()
		t.Fatalf("Close while Flush blocked: %v", err)
	}
	if err := n.Close(); err != nil {
		t.Fatalf("Nursery.Close: %v", err)
	}
	if fErr := <-flushErrCh; fErr != nil && !errors.Is(fErr, hook.ErrDispatcherClosed) {
		t.Fatalf("Flush during Close = %v, want nil or ErrDispatcherClosed", fErr)
	}
	if err := h.Commit(pendingClose); !errors.Is(err, hook.ErrDispatcherClosed) {
		t.Fatalf("Commit after Close = %v, want ErrDispatcherClosed", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
	if h.IsValid() {
		t.Fatal("closed swappableHookDispatcher must be invalid")
	}
	if err := h.Dispatch(ctx, ev); !errors.Is(err, hook.ErrDispatcherClosed) {
		t.Fatalf("Dispatch after Close = %v, want ErrDispatcherClosed", err)
	}
	if err := h.Flush(ctx); !errors.Is(err, hook.ErrDispatcherClosed) {
		t.Fatalf("Flush after Close = %v, want ErrDispatcherClosed", err)
	}
}

func mustDispatchAndFlush(t *testing.T, ctx context.Context, h *swappableHookDispatcher, ev ports.HookEvent) {
	t.Helper()
	if err := h.Dispatch(ctx, ev); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if err := h.Flush(ctx); err != nil {
		t.Fatalf("Flush: %v", err)
	}
}

func assertSwappableHookFailClosed(t *testing.T, ctx context.Context, ev ports.HookEvent) {
	t.Helper()
	var nilHook *swappableHookDispatcher
	var zeroHook swappableHookDispatcher
	if nilHook.IsValid() || zeroHook.IsValid() {
		t.Fatal("nil and zero swappableHookDispatcher must be invalid")
	}
	if err := nilHook.Dispatch(ctx, ev); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("nil Dispatch = %v, want ErrInvalidDispatcher", err)
	}
	if err := zeroHook.Dispatch(ctx, ev); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("zero Dispatch = %v, want ErrInvalidDispatcher", err)
	}
	if err := nilHook.Flush(ctx); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("nil Flush = %v, want ErrInvalidDispatcher", err)
	}
	if err := zeroHook.Flush(ctx); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("zero Flush = %v, want ErrInvalidDispatcher", err)
	}
	if _, err := zeroHook.Prepare(config.DefaultConfig()); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("zero Prepare = %v, want ErrInvalidDispatcher", err)
	}
	if err := nilHook.Commit(&stagedHookReload{}); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("nil Commit = %v, want ErrInvalidDispatcher", err)
	}
	if err := zeroHook.Commit(&stagedHookReload{}); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("zero Commit = %v, want ErrInvalidDispatcher", err)
	}
	if err := nilHook.Close(); err != nil {
		t.Fatalf("nil Close = %v, want nil", err)
	}
	if err := zeroHook.Close(); err != nil {
		t.Fatalf("zero Close = %v, want nil", err)
	}
	if err := zeroHook.Dispatch(ctx, ev); !errors.Is(err, hook.ErrInvalidDispatcher) {
		t.Fatalf("zero Dispatch after Close = %v, want ErrInvalidDispatcher", err)
	}
	if _, err := newSwappableHookDispatcher(nil, nil, nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("new(nil clock) = %v, want ErrInvalidConfig", err)
	}

	fresh, err := newSwappableHookDispatcher(sys.NewRealClock(), nil, nil)
	if err != nil {
		t.Fatalf("newSwappableHookDispatcher(fresh): %v", err)
	}
	cfg := mustLoadWrapperConfig(t, "hooks:\n  on_download_complete: /bin/true\n")
	staged, err := fresh.Prepare(cfg)
	if err != nil {
		_ = fresh.Close()
		t.Fatalf("fresh.Prepare: %v", err)
	}
	if err := fresh.Close(); err != nil {
		staged.abort()
		t.Fatalf("fresh.Close: %v", err)
	}
	if err := fresh.Commit(staged); !errors.Is(err, hook.ErrDispatcherClosed) {
		t.Fatalf("fresh.Commit after Close = %v, want ErrDispatcherClosed", err)
	}
}
