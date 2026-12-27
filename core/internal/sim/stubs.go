package sim

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.EnvPort        = (*SimEnv)(nil)
	_ ports.DNSResolver    = (*SimDNSResolver)(nil)
	_ ports.ProxyRouter    = (*SimProxyRouter)(nil)
	_ ports.HookDispatcher = (*SimHookDispatcher)(nil)
)

var ErrHookDispatcherClosed = errors.New("sim: hook dispatcher closed")

type SimEnv struct {
	mu   sync.Mutex
	vars map[string]string
}

func NewSimEnv(vars map[string]string) *SimEnv {
	cp := make(map[string]string, len(vars))
	maps.Copy(cp, vars)
	return &SimEnv{vars: cp}
}

func (e *SimEnv) Set(key, val string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.vars[key] = val
	e.mu.Unlock()
}

func (e *SimEnv) Unset(key string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	delete(e.vars, key)
	e.mu.Unlock()
}

func (e *SimEnv) LookupEnv(key string) (string, bool) {
	if e == nil {
		return "", false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	v, ok := e.vars[key]
	return v, ok
}

func (e *SimEnv) Environ() []string {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	keys := slices.Sorted(maps.Keys(e.vars))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+e.vars[k])
	}
	return out
}

type SimDNSResolver struct {
	clock     ports.Clock
	mu        sync.Mutex
	records   map[string][]netip.Addr
	latency   time.Duration
	faultHook func(ctx context.Context, host string) error
}

func NewSimDNSResolver(clk ports.Clock) *SimDNSResolver {
	return &SimDNSResolver{
		clock:   clk,
		records: make(map[string][]netip.Addr),
	}
}

func (d *SimDNSResolver) SetHost(host string, addrs []netip.Addr) {
	if d == nil || host == "" {
		return
	}
	d.mu.Lock()
	d.records[strings.ToLower(host)] = slices.Clone(addrs)
	d.mu.Unlock()
}

func (d *SimDNSResolver) SetLatency(delay time.Duration) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.latency = delay
	d.mu.Unlock()
}

func (d *SimDNSResolver) SetFaultHook(fn func(ctx context.Context, host string) error) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.faultHook = fn
	d.mu.Unlock()
}

func (d *SimDNSResolver) LookupIPAddr(ctx context.Context, host string) ([]netip.Addr, error) {
	if d == nil || ctx == nil || host == "" {
		return nil, ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	latency := d.latency
	hook := d.faultHook
	addrs, ok := d.records[strings.ToLower(host)]
	cp := slices.Clone(addrs)
	d.mu.Unlock()

	if latency > 0 && d.clock != nil {
		if err := d.clock.Sleep(ctx, latency); err != nil {
			return nil, err
		}
	}
	if hook != nil {
		if err := hook(ctx, host); err != nil {
			return nil, err
		}
	}
	if !ok || len(cp) == 0 {
		return nil, fmt.Errorf("%w: host %q", ports.ErrNotFound, host)
	}
	return cp, nil
}

type SimProxyRouter struct {
	mu            sync.Mutex
	defaultTarget ports.ProxyTarget
	hostRoutes    map[string]ports.ProxyTarget
	faultHook     func(ctx context.Context, targetURL string) error
}

func NewSimProxyRouter(defaultTarget ports.ProxyTarget) *SimProxyRouter {
	if !defaultTarget.IsValid() {
		defaultTarget = ports.ProxyTarget{Kind: ports.ProxyKindDirect}
	}
	return &SimProxyRouter{
		defaultTarget: defaultTarget,
		hostRoutes:    make(map[string]ports.ProxyTarget),
	}
}

func (p *SimProxyRouter) SetHostRoute(host string, target ports.ProxyTarget) error {
	if p == nil || host == "" || !target.IsValid() {
		return ports.ErrInvalidArgument
	}
	p.mu.Lock()
	p.hostRoutes[strings.ToLower(host)] = target
	p.mu.Unlock()
	return nil
}

func (p *SimProxyRouter) SetFaultHook(fn func(ctx context.Context, targetURL string) error) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.faultHook = fn
	p.mu.Unlock()
}

func (p *SimProxyRouter) Route(ctx context.Context, targetURL string) (ports.ProxyTarget, error) {
	if p == nil || ctx == nil || targetURL == "" {
		return ports.ProxyTarget{}, ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return ports.ProxyTarget{}, err
	}
	parsed, err := url.Parse(targetURL)
	if err != nil || parsed.Hostname() == "" {
		return ports.ProxyTarget{}, fmt.Errorf("%w: invalid target URL", ports.ErrInvalidArgument)
	}
	p.mu.Lock()
	hook := p.faultHook
	target, matched := p.hostRoutes[strings.ToLower(parsed.Hostname())]
	if !matched {
		target = p.defaultTarget
	}
	p.mu.Unlock()

	if hook != nil {
		if err := hook(ctx, targetURL); err != nil {
			return ports.ProxyTarget{}, err
		}
	}
	return target, nil
}

type SimHookDispatcher struct {
	clock   ports.Clock
	nursery *conc.Nursery
	wakeCh  chan struct{}
	doneCh  chan struct{}

	mu           sync.Mutex
	latency      time.Duration
	dispatchHook func(ev ports.HookEvent) error
	queue        []ports.HookEvent
	delivered    []ports.HookEvent
	delivering   bool
	closed       bool
	drainCh      chan struct{}
}

func NewSimHookDispatcher(clk ports.Clock) (*SimHookDispatcher, error) {
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		return nil, err
	}
	d := &SimHookDispatcher{
		clock:   clk,
		nursery: nursery,
		wakeCh:  make(chan struct{}, 1),
		doneCh:  make(chan struct{}),
		drainCh: make(chan struct{}),
	}
	if err := nursery.Go(d.workerLoop); err != nil {
		_ = nursery.Close()
		return nil, err
	}
	return d, nil
}

func (d *SimHookDispatcher) SetDeliveryLatency(delay time.Duration) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.latency = delay
	d.mu.Unlock()
}

func (d *SimHookDispatcher) SetDispatchHook(fn func(ev ports.HookEvent) error) {
	if d == nil {
		return
	}
	d.mu.Lock()
	d.dispatchHook = fn
	d.mu.Unlock()
}

func (d *SimHookDispatcher) Dispatch(ctx context.Context, ev ports.HookEvent) error {
	if d == nil || ctx == nil {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ev.Validate(); err != nil {
		return err
	}
	safeEv := ev.Redacted()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrHookDispatcherClosed
	}
	hook := d.dispatchHook
	d.mu.Unlock()

	if hook != nil {
		if err := hook(safeEv.Clone()); err != nil {
			return err
		}
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return ErrHookDispatcherClosed
	}
	d.queue = append(d.queue, safeEv)
	d.mu.Unlock()

	select {
	case d.wakeCh <- struct{}{}:
	default:
	}
	return nil
}

func (d *SimHookDispatcher) Flush(ctx context.Context) error {
	if d == nil || ctx == nil {
		return ports.ErrInvalidArgument
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		d.mu.Lock()
		if len(d.queue) == 0 && !d.delivering {
			d.mu.Unlock()
			return nil
		}
		if d.closed {
			d.mu.Unlock()
			return ErrHookDispatcherClosed
		}
		ch := d.drainCh
		d.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		case <-d.doneCh:
			return ErrHookDispatcherClosed
		}
	}
}

func (d *SimHookDispatcher) Close() error {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.queue = nil
	close(d.doneCh)
	d.broadcastDrainLocked()
	d.mu.Unlock()
	return d.nursery.Close()
}

func (d *SimHookDispatcher) DeliveredEvents() []ports.HookEvent {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]ports.HookEvent, len(d.delivered))
	for i, ev := range d.delivered {
		out[i] = ev.Clone()
	}
	return out
}

func (d *SimHookDispatcher) broadcastDrainLocked() {
	close(d.drainCh)
	d.drainCh = make(chan struct{})
}

func (d *SimHookDispatcher) workerLoop(runCtx context.Context) error {
	for {
		ev, delay, err := d.popNext(runCtx)
		if err != nil {
			return nil
		}
		if delay > 0 && d.clock != nil {
			if err := d.clock.Sleep(runCtx, delay); err != nil {
				d.finishDeliver(ev, false)
				return nil
			}
		}
		d.finishDeliver(ev, true)
	}
}

func (d *SimHookDispatcher) popNext(runCtx context.Context) (ports.HookEvent, time.Duration, error) {
	for {
		d.mu.Lock()
		if d.closed {
			d.delivering = false
			d.broadcastDrainLocked()
			d.mu.Unlock()
			return ports.HookEvent{}, 0, ErrHookDispatcherClosed
		}
		if err := runCtx.Err(); err != nil {
			d.delivering = false
			d.broadcastDrainLocked()
			d.mu.Unlock()
			return ports.HookEvent{}, 0, err
		}
		if len(d.queue) > 0 {
			ev := d.queue[0]
			copy(d.queue, d.queue[1:])
			d.queue[len(d.queue)-1] = ports.HookEvent{}
			d.queue = d.queue[:len(d.queue)-1]
			d.delivering = true
			delay := d.latency
			d.mu.Unlock()
			return ev, delay, nil
		}
		d.delivering = false
		d.broadcastDrainLocked()
		d.mu.Unlock()

		select {
		case <-d.wakeCh:
		case <-runCtx.Done():
			return ports.HookEvent{}, 0, runCtx.Err()
		case <-d.doneCh:
			return ports.HookEvent{}, 0, ErrHookDispatcherClosed
		}
	}
}

func (d *SimHookDispatcher) finishDeliver(ev ports.HookEvent, record bool) {
	d.mu.Lock()
	if record && !d.closed {
		d.delivered = append(d.delivered, ev)
	}
	d.delivering = false
	if len(d.queue) == 0 {
		d.broadcastDrainLocked()
	}
	d.mu.Unlock()
}
