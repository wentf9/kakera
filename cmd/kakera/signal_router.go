package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/internal/host/sys"
)

const (
	posixSignalExitBase = 128
	posixSIGINTNumber   = 2
	exitCodeSIGINT      = posixSignalExitBase + posixSIGINTNumber
)

//kakera:opaque
//kakera:failclosed
type sigIntRouter struct {
	valid          bool
	cancelGraceful context.CancelFunc
	cancelAbort    context.CancelFunc

	signalCount atomic.Int32
	interrupted atomic.Bool
	rpcShutdown atomic.Bool
	forceAbort  atomic.Bool

	mu              sync.Mutex
	leaseGen        uint64
	activeCh        chan struct{}
	stopFn          func()
	nursery         *conc.Nursery
	subscribeReload func() (<-chan os.Signal, func())
	reloadCh        <-chan os.Signal
	reloadFn        func()
	reloadStopFn    func()
	reloadNursery   *conc.Nursery
	closed          bool
}

func subscribeExplicitSignals(sigs []os.Signal, buf int) (<-chan os.Signal, func()) {
	// os/signal.Notify with empty signals subscribes to all signals; skip when empty.
	if len(sigs) == 0 {
		return nil, nil
	}
	if buf < 1 {
		buf = 1
	}
	ch := make(chan os.Signal, buf)
	signal.Notify(ch, sigs...)
	return ch, func() { signal.Stop(ch) }
}

func newProcessSignalRouter(parent context.Context) (*sigIntRouter, context.Context, context.Context, error) {
	sigCh, stopFn := subscribeExplicitSignals(sys.TerminationSignals(), 2)
	router, gracefulCtx, abortCtx, err := newSigIntRouter(parent, sigCh, stopFn)
	if err != nil {
		if stopFn != nil {
			stopFn()
		}
		return nil, nil, nil, err
	}
	router.subscribeReload = subscribeProcessReloadSignals
	return router, gracefulCtx, abortCtx, nil
}

func subscribeProcessReloadSignals() (<-chan os.Signal, func()) {
	return subscribeExplicitSignals(sys.ReloadSignals(), 1)
}

func newSigIntRouterWithReload(
	parent context.Context,
	sigCh <-chan os.Signal,
	stopNotify func(),
	reloadCh <-chan os.Signal,
	stopReload func(),
) (*sigIntRouter, context.Context, context.Context, error) {
	router, gracefulCtx, abortCtx, err := newSigIntRouter(parent, sigCh, stopNotify)
	if err != nil {
		return nil, nil, nil, err
	}
	if reloadCh != nil {
		router.subscribeReload = func() (<-chan os.Signal, func()) {
			return reloadCh, stopReload
		}
	}
	return router, gracefulCtx, abortCtx, nil
}

func newSigIntRouter(
	parent context.Context,
	sigCh <-chan os.Signal,
	stopNotify func(),
) (*sigIntRouter, context.Context, context.Context, error) {
	if parent == nil {
		parent = context.Background()
	}
	gracefulCtx, cancelGraceful := context.WithCancel(parent)
	abortCtx, cancelAbort := context.WithCancel(context.WithoutCancel(parent))

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		cancelGraceful()
		cancelAbort()
		return nil, nil, nil, fmt.Errorf("create signal watcher nursery: %w", err)
	}

	router := &sigIntRouter{
		valid:          true,
		cancelGraceful: cancelGraceful,
		cancelAbort:    cancelAbort,
		stopFn:         stopNotify,
		nursery:        nursery,
	}
	if sigCh != nil {
		if err := nursery.Go(func(watchCtx context.Context) error {
			router.watchSignals(watchCtx, sigCh)
			return nil
		}); err != nil {
			_ = nursery.Close()
			cancelGraceful()
			cancelAbort()
			return nil, nil, nil, fmt.Errorf("start signal watcher: %w", err)
		}
	}
	return router, gracefulCtx, abortCtx, nil
}

func (r *sigIntRouter) IsValid() bool {
	return r != nil && r.valid
}

func (r *sigIntRouter) AcquireInterruptChannel() (ch <-chan struct{}, release func()) {
	if !r.IsValid() {
		return nil, func() {}
	}
	r.mu.Lock()
	r.leaseGen++
	gen := r.leaseGen
	ownedCh := make(chan struct{}, 1)
	r.activeCh = ownedCh
	r.mu.Unlock()

	var once sync.Once
	return ownedCh, func() {
		once.Do(func() {
			r.mu.Lock()
			if r.leaseGen == gen {
				r.activeCh = nil
			}
			r.mu.Unlock()
		})
	}
}

func (r *sigIntRouter) WasInterrupted() bool {
	return r.IsValid() && r.interrupted.Load()
}

func (r *sigIntRouter) WasRPCShutdown() bool {
	return r.IsValid() && r.rpcShutdown.Load()
}

func (r *sigIntRouter) WasForceAborted() bool {
	return r.IsValid() && r.forceAbort.Load()
}

func (r *sigIntRouter) TriggerShutdown(force bool) {
	if !r.IsValid() {
		return
	}
	r.rpcShutdown.Store(true)
	if r.cancelGraceful != nil {
		r.cancelGraceful()
	}
	if force {
		r.forceAbort.Store(true)
		if r.cancelAbort != nil {
			r.cancelAbort()
		}
	}
}

// TriggerInterrupt 在已租用中断通道的情况下显式触发标准中断路径：
// force=false 时取消 gracefulCtx 并标记已中断（后续信号将升级为强制中止）；
// force=true 时立即设置 forceAbort 并同时取消 gracefulCtx 与 abortCtx。
func (r *sigIntRouter) TriggerInterrupt(force bool) {
	if !r.IsValid() {
		return
	}
	r.interrupted.Store(true)
	if force {
		r.signalCount.Store(2)
		r.forceAbort.Store(true)
		if r.cancelGraceful != nil {
			r.cancelGraceful()
		}
		if r.cancelAbort != nil {
			r.cancelAbort()
		}
		return
	}
	if r.signalCount.Load() == 0 {
		r.signalCount.CompareAndSwap(0, 1)
	}
	if r.cancelGraceful != nil {
		r.cancelGraceful()
	}
}

func (r *sigIntRouter) SetReloadHandler(fn func()) {
	if !r.IsValid() {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	if fn == nil {
		r.reloadFn = nil
		drainPendingSignals(r.reloadCh)
		r.mu.Unlock()
		return
	}
	if r.reloadNursery != nil {
		r.reloadFn = fn
		r.mu.Unlock()
		return
	}
	if r.subscribeReload == nil {
		r.mu.Unlock()
		return
	}
	r.reloadFn = fn
	cleanupStop, cleanupNursery := r.startReloadWatcherLocked()
	r.mu.Unlock()

	if cleanupStop != nil {
		cleanupStop()
	}
	if cleanupNursery != nil {
		_ = cleanupNursery.Close()
	}
}

func (r *sigIntRouter) startReloadWatcherLocked() (func(), *conc.Nursery) {
	subscribe := r.subscribeReload
	r.subscribeReload = nil

	reloadCh, stopReload := subscribe()
	if reloadCh == nil {
		r.reloadFn = nil
		return stopReload, nil
	}
	reloadNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		r.reloadFn = nil
		return stopReload, nil
	}
	if err := reloadNursery.Go(func(watchCtx context.Context) error {
		r.watchReload(watchCtx, reloadCh)
		return nil
	}); err != nil {
		r.reloadFn = nil
		return stopReload, reloadNursery
	}
	r.reloadCh = reloadCh
	r.reloadStopFn = stopReload
	r.reloadNursery = reloadNursery
	return nil, nil
}

func (r *sigIntRouter) Close() error {
	if !r.IsValid() {
		return nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	stopFn := r.stopFn
	nursery := r.nursery
	reloadStopFn := r.reloadStopFn
	reloadNursery := r.reloadNursery
	r.stopFn = nil
	r.reloadStopFn = nil
	r.subscribeReload = nil
	r.reloadFn = nil
	r.reloadCh = nil
	r.activeCh = nil
	r.mu.Unlock()

	if stopFn != nil {
		stopFn()
	}
	if reloadStopFn != nil {
		reloadStopFn()
	}
	var errs []error
	if nursery != nil {
		if err := nursery.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if r.cancelGraceful != nil {
		r.cancelGraceful()
	}
	if r.cancelAbort != nil {
		r.cancelAbort()
	}
	if reloadNursery != nil {
		if err := reloadNursery.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *sigIntRouter) watchSignals(watchCtx context.Context, sigCh <-chan os.Signal) {
	for {
		select {
		case <-watchCtx.Done():
			return
		case _, ok := <-sigCh:
			if !ok {
				return
			}
			r.dispatchSignal()
		}
	}
}

func (r *sigIntRouter) dispatchSignal() {
	if !r.IsValid() {
		return
	}
	r.mu.Lock()
	if r.activeCh != nil {
		select {
		case r.activeCh <- struct{}{}:
		default:
		}
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()

	n := r.signalCount.Add(1)
	if n == 1 {
		r.interrupted.Store(true)
		if r.cancelGraceful != nil {
			r.cancelGraceful()
		}
		return
	}
	r.forceAbort.Store(true)
	if r.cancelAbort != nil {
		r.cancelAbort()
	}
}

func (r *sigIntRouter) watchReload(watchCtx context.Context, reloadCh <-chan os.Signal) {
	for {
		select {
		case <-watchCtx.Done():
			return
		case _, ok := <-reloadCh:
			if !ok {
				return
			}
			chClosed := drainPendingSignals(reloadCh)
			if watchCtx.Err() != nil {
				return
			}
			r.dispatchReload()
			if chClosed {
				return
			}
		}
	}
}

func (r *sigIntRouter) dispatchReload() {
	if !r.IsValid() {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	fn := r.reloadFn
	r.mu.Unlock()

	if fn != nil {
		fn()
	}
}

func drainPendingSignals(ch <-chan os.Signal) bool {
	if ch == nil {
		return false
	}
	for range cap(ch) {
		select {
		case _, ok := <-ch:
			if !ok {
				return true
			}
		default:
			return false
		}
	}
	return false
}
