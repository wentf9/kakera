package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/hook"
	"github.com/wentf9/kakera/internal/host/sys"
)

//kakera:opaque
//kakera:failclosed
type swappableDNSResolver struct {
	valid  bool
	closed atomic.Bool
	cur    atomic.Pointer[sys.CustomDNSResolver]
	mu     sync.Mutex
}

var (
	_ ports.DNSResolver = (*swappableDNSResolver)(nil)
	_ io.Closer         = (*swappableDNSResolver)(nil)
)

func newSwappableDNSResolver(initial *sys.CustomDNSResolver) (*swappableDNSResolver, error) {
	if initial == nil || !initial.IsValid() {
		return nil, fmt.Errorf("%w: valid initial DNS resolver is required", config.ErrInvalidConfig)
	}
	r := &swappableDNSResolver{valid: true}
	r.cur.Store(initial)
	return r, nil
}

func (r *swappableDNSResolver) IsValid() bool {
	return r != nil && r.valid && !r.closed.Load()
}

func (r *swappableDNSResolver) LookupIPAddr(ctx context.Context, host string) ([]netip.Addr, error) {
	if !r.IsValid() {
		return nil, sys.ErrInvalidDNSResolver
	}
	cur := r.cur.Load()
	if cur == nil {
		return nil, sys.ErrInvalidDNSResolver
	}
	return cur.LookupIPAddr(ctx, host)
}

func (r *swappableDNSResolver) Swap(next *sys.CustomDNSResolver) error {
	if r == nil {
		if next != nil {
			_ = next.Close()
		}
		return sys.ErrInvalidDNSResolver
	}
	r.mu.Lock()
	if !r.valid || r.closed.Load() {
		r.mu.Unlock()
		if next != nil {
			_ = next.Close()
		}
		return sys.ErrInvalidDNSResolver
	}
	if next == nil || !next.IsValid() {
		r.mu.Unlock()
		if next != nil {
			_ = next.Close()
		}
		return fmt.Errorf("%w: valid replacement DNS resolver is required", config.ErrInvalidConfig)
	}
	old := r.cur.Swap(next)
	r.mu.Unlock()

	if old != nil && old != next {
		_ = old.Close()
	}
	return nil
}

func (r *swappableDNSResolver) Close() error {
	if r == nil || !r.valid {
		return nil
	}
	r.mu.Lock()
	if r.closed.Swap(true) {
		r.mu.Unlock()
		return nil
	}
	old := r.cur.Swap(nil)
	r.mu.Unlock()

	if old != nil {
		return old.Close()
	}
	return nil
}

type stagedProxyReload struct {
	consumed       bool
	target         ports.ProxyTarget
	noProxy        []string
	rebuildRules   bool
	useRules       bool
	effectiveRules []sys.ProxyRule
	hasFallback    bool
	nextStatic     *sys.StaticProxyRouter
	nextRules      *sys.RuleProxyRouter
}

func (s *stagedProxyReload) abort() {
	if s == nil {
		return
	}
	s.consumed = true
	if s.nextStatic != nil {
		_ = s.nextStatic.Close()
		s.nextStatic = nil
	}
	if s.nextRules != nil {
		_ = s.nextRules.Close()
		s.nextRules = nil
	}
}

//kakera:opaque
//kakera:failclosed
type swappableProxyRouter struct {
	valid  bool
	closed atomic.Bool
	dns    ports.DNSResolver

	mu                   sync.RWMutex
	useRules             bool
	hasSyntheticFallback bool
	static               *sys.StaticProxyRouter
	rules                *sys.RuleProxyRouter
}

var _ config.ClosableProxyRouter = (*swappableProxyRouter)(nil)

func newSwappableProxyRouter(cfg *config.Config, dns ports.DNSResolver) (*swappableProxyRouter, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil config", config.ErrInvalidConfig)
	}
	staticRouter, err := sys.NewStaticProxyRouterFromTarget(cfg.Proxy.Target, cfg.Proxy.NoProxy)
	if err != nil {
		return nil, fmt.Errorf("%w: build static proxy router: %w", config.ErrInvalidConfig, err)
	}
	if len(cfg.Proxy.Rules) == 0 {
		return &swappableProxyRouter{
			valid:  true,
			dns:    dns,
			static: staticRouter,
		}, nil
	}
	effectiveRules, hasFallback, err := cfg.BuildEffectiveProxyRules()
	if err != nil {
		_ = staticRouter.Close()
		return nil, err
	}
	ruleRouter, err := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{
		Rules:    effectiveRules,
		Resolver: dns,
	})
	_ = staticRouter.Close()
	if err != nil {
		return nil, fmt.Errorf("%w: build rule proxy router: %w", config.ErrInvalidConfig, err)
	}
	return &swappableProxyRouter{
		valid:                true,
		dns:                  dns,
		useRules:             true,
		hasSyntheticFallback: hasFallback,
		rules:                ruleRouter,
	}, nil
}

func (r *swappableProxyRouter) IsValid() bool {
	return r != nil && r.valid && !r.closed.Load()
}

func (r *swappableProxyRouter) Route(ctx context.Context, targetURL string) (ports.ProxyTarget, error) {
	if r == nil {
		return ports.ProxyTarget{}, sys.ErrRouterClosed
	}
	r.mu.RLock()
	if !r.valid || r.closed.Load() {
		r.mu.RUnlock()
		return ports.ProxyTarget{}, sys.ErrRouterClosed
	}
	var target ports.ProxyRouter
	if r.useRules && r.rules != nil {
		target = r.rules
	} else if !r.useRules && r.static != nil {
		target = r.static
	}
	r.mu.RUnlock()
	if target == nil {
		return ports.ProxyTarget{}, sys.ErrRouterClosed
	}
	return target.Route(ctx, targetURL)
}

func (r *swappableProxyRouter) Prepare(cfg *config.Config, rebuildRules bool) (*stagedProxyReload, error) {
	if !r.IsValid() {
		return nil, sys.ErrRouterClosed
	}
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil config", config.ErrInvalidConfig)
	}
	nextStatic, err := sys.NewStaticProxyRouterFromTarget(cfg.Proxy.Target, cfg.Proxy.NoProxy)
	if err != nil {
		return nil, fmt.Errorf("%w: validate static proxy: %w", config.ErrInvalidConfig, err)
	}

	staged := &stagedProxyReload{
		target:       cfg.Proxy.Target,
		noProxy:      slices.Clone(cfg.Proxy.NoProxy),
		rebuildRules: rebuildRules,
		nextStatic:   nextStatic,
	}
	if !rebuildRules {
		return staged, nil
	}
	effectiveRules, hasFallback, rulesErr := cfg.BuildEffectiveProxyRules()
	if rulesErr != nil {
		staged.abort()
		return nil, rulesErr
	}
	staged.useRules = len(cfg.Proxy.Rules) > 0
	staged.effectiveRules = effectiveRules
	staged.hasFallback = hasFallback
	if staged.useRules {
		nextRules, nrErr := sys.NewRuleProxyRouter(sys.RuleProxyRouterConfig{
			Rules:    effectiveRules,
			Resolver: r.dns,
		})
		if nrErr != nil {
			staged.abort()
			return nil, fmt.Errorf("%w: build rule proxy router: %w", config.ErrInvalidConfig, nrErr)
		}
		staged.nextRules = nextRules
	}
	return staged, nil
}

func (r *swappableProxyRouter) Commit(staged *stagedProxyReload) error {
	if r == nil {
		staged.abort()
		return sys.ErrRouterClosed
	}
	if staged == nil {
		return nil
	}
	r.mu.Lock()
	if !r.valid || r.closed.Load() {
		r.mu.Unlock()
		staged.abort()
		return sys.ErrRouterClosed
	}
	if staged.consumed {
		r.mu.Unlock()
		return fmt.Errorf("%w: proxy reload already consumed", config.ErrInvalidConfig)
	}
	staged.consumed = true

	err := r.commitLocked(staged)
	unusedStatic, unusedRules := staged.nextStatic, staged.nextRules
	staged.nextStatic, staged.nextRules = nil, nil
	r.mu.Unlock()

	if unusedStatic != nil {
		_ = unusedStatic.Close()
	}
	if unusedRules != nil {
		_ = unusedRules.Close()
	}
	return err
}

func (r *swappableProxyRouter) commitLocked(staged *stagedProxyReload) error {
	if !staged.rebuildRules {
		if !r.useRules && r.static != nil {
			return r.static.Update(staged.target, staged.noProxy)
		}
		return nil
	}
	switch {
	case r.useRules && !staged.useRules:
		if staged.nextStatic == nil {
			return fmt.Errorf("%w: missing staged static proxy router", config.ErrInvalidConfig)
		}
		r.static = staged.nextStatic
		staged.nextStatic = nil
		r.rules = nil
		r.useRules = false
		r.hasSyntheticFallback = false
		return nil
	case !r.useRules && staged.useRules:
		if staged.nextRules == nil {
			return fmt.Errorf("%w: missing staged rule proxy router", config.ErrInvalidConfig)
		}
		r.rules = staged.nextRules
		staged.nextRules = nil
		r.static = nil
		r.useRules = true
		r.hasSyntheticFallback = staged.hasFallback
		return nil
	case r.useRules && staged.useRules:
		if err := r.rules.ReplaceRules(staged.effectiveRules); err != nil {
			return err
		}
		r.hasSyntheticFallback = staged.hasFallback
		return nil
	default:
		return r.static.Update(staged.target, staged.noProxy)
	}
}

func (r *swappableProxyRouter) Apply(cfg *config.Config) error {
	staged, err := r.Prepare(cfg, true)
	if err != nil {
		return err
	}
	return r.Commit(staged)
}

func (r *swappableProxyRouter) ConfiguredRules() []sys.RedactedProxyRuleSpec {
	if r == nil || !r.valid {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed.Load() || !r.useRules || r.rules == nil {
		return nil
	}
	specs := r.rules.Rules()
	if r.hasSyntheticFallback && len(specs) > 0 {
		specs = specs[:len(specs)-1]
	}
	return specs
}

func (r *swappableProxyRouter) Close() error {
	if r == nil || !r.valid {
		return nil
	}
	r.mu.Lock()
	if r.closed.Swap(true) {
		r.mu.Unlock()
		return nil
	}
	rules, static := r.rules, r.static
	r.rules, r.static = nil, nil
	r.hasSyntheticFallback = false
	r.mu.Unlock()

	return errors.Join(rules.Close(), static.Close())
}

type stagedHookReload struct {
	consumed       bool
	clearTargets   bool
	cfg            hook.Config
	nextDispatcher *hook.Dispatcher
}

func (s *stagedHookReload) abort() {
	if s == nil {
		return
	}
	s.consumed = true
	if s.nextDispatcher != nil {
		_ = s.nextDispatcher.Close()
		s.nextDispatcher = nil
	}
}

//kakera:opaque
//kakera:failclosed
type swappableHookDispatcher struct {
	clk    ports.Clock
	env    ports.EnvPort
	logger *slog.Logger

	mu     sync.RWMutex
	valid  bool
	closed bool
	cur    *hook.Dispatcher
}

var _ ports.HookDispatcher = (*swappableHookDispatcher)(nil)

func newSwappableHookDispatcher(
	clk ports.Clock,
	env ports.EnvPort,
	logger *slog.Logger,
) (*swappableHookDispatcher, error) {
	if clk == nil {
		return nil, fmt.Errorf("%w: hook dispatcher clock is required", config.ErrInvalidConfig)
	}
	return &swappableHookDispatcher{
		clk:    clk,
		env:    env,
		logger: logger,
		valid:  true,
	}, nil
}

func (h *swappableHookDispatcher) IsValid() bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.valid && !h.closed
}

func (h *swappableHookDispatcher) snapshotCurrent() (*hook.Dispatcher, error) {
	if h == nil {
		return nil, hook.ErrInvalidDispatcher
	}
	h.mu.RLock()
	valid, closed, cur := h.valid, h.closed, h.cur
	h.mu.RUnlock()
	if closed {
		return nil, hook.ErrDispatcherClosed
	}
	if !valid {
		return nil, hook.ErrInvalidDispatcher
	}
	return cur, nil
}

func (h *swappableHookDispatcher) Dispatch(ctx context.Context, ev ports.HookEvent) error {
	cur, err := h.snapshotCurrent()
	if err != nil || cur == nil {
		return err
	}
	return cur.Dispatch(ctx, ev)
}

func (h *swappableHookDispatcher) Flush(ctx context.Context) error {
	cur, err := h.snapshotCurrent()
	if err != nil || cur == nil {
		return err
	}
	return cur.Flush(ctx)
}

func (h *swappableHookDispatcher) Prepare(cfg *config.Config) (*stagedHookReload, error) {
	cur, err := h.snapshotCurrent()
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil config", config.ErrInvalidConfig)
	}
	if !cfg.Hooks.HasTargets() {
		return &stagedHookReload{clearTargets: true}, nil
	}
	hookCfg, err := cfg.BuildHookConfig()
	if err != nil {
		return nil, err
	}
	hookCfg.Clock = h.clk
	hookCfg.Env = h.env
	hookCfg.Logger = h.logger

	staged := &stagedHookReload{cfg: hookCfg}
	if cur == nil {
		d, newErr := hook.NewDispatcher(hookCfg)
		if newErr != nil {
			return nil, fmt.Errorf("%w: init hook dispatcher: %w", config.ErrInvalidConfig, newErr)
		}
		staged.nextDispatcher = d
	}
	return staged, nil
}

// Commit enforces lock order h.mu -> d.mu and closes unused staged dispatchers outside h.mu.
func (h *swappableHookDispatcher) Commit(staged *stagedHookReload) error {
	if h == nil {
		staged.abort()
		return hook.ErrInvalidDispatcher
	}
	if staged == nil {
		return nil
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		staged.abort()
		return hook.ErrDispatcherClosed
	}
	if !h.valid {
		h.mu.Unlock()
		staged.abort()
		return hook.ErrInvalidDispatcher
	}
	if staged.consumed {
		h.mu.Unlock()
		return fmt.Errorf("%w: hook reload already consumed", config.ErrInvalidConfig)
	}
	staged.consumed = true

	if staged.clearTargets {
		var err error
		if h.cur != nil {
			err = h.cur.UpdateTargets(nil, config.DefaultHookShellTimeout, nil)
		}
		h.mu.Unlock()
		return err
	}
	if h.cur == nil {
		if staged.nextDispatcher == nil {
			h.mu.Unlock()
			return fmt.Errorf("%w: missing staged hook dispatcher", config.ErrInvalidConfig)
		}
		h.cur = staged.nextDispatcher
		staged.nextDispatcher = nil
		h.mu.Unlock()
		return nil
	}
	extra := staged.nextDispatcher
	staged.nextDispatcher = nil
	err := h.cur.UpdateTargets(staged.cfg.Scripts, staged.cfg.ShellTimeout, staged.cfg.Webhooks)
	h.mu.Unlock()

	if extra != nil {
		_ = extra.Close()
	}
	return err
}

func (h *swappableHookDispatcher) Apply(cfg *config.Config) error {
	staged, err := h.Prepare(cfg)
	if err != nil {
		return err
	}
	return h.Commit(staged)
}

func (h *swappableHookDispatcher) Close() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	if !h.valid || h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	cur := h.cur
	h.cur = nil
	h.mu.Unlock()

	if cur != nil {
		return cur.Close()
	}
	return nil
}
