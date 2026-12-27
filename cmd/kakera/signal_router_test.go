package main

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"go.uber.org/goleak"
)

func TestSigIntRouter_FailClosedZeroValue(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero sigIntRouter
	if zero.IsValid() || zero.WasInterrupted() || zero.WasForceAborted() {
		t.Fatal("zero sigIntRouter must be invalid and report false flags")
	}
	ch, release := zero.AcquireInterruptChannel()
	if ch != nil {
		t.Fatal("zero AcquireInterruptChannel must return nil channel")
	}
	release()
	if err := zero.Close(); err != nil {
		t.Fatalf("zero.Close = %v, want nil", err)
	}
}

func TestSigIntRouter_FirstAndSecondSignalAndCleanup(t *testing.T) {
	defer goleak.VerifyNone(t)

	sigCh := make(chan os.Signal, 2)
	var stopped atomic.Bool
	router, gracefulCtx, abortCtx, err := newSigIntRouter(context.Background(), sigCh, func() {
		stopped.Store(true)
	})
	if err != nil {
		t.Fatalf("newSigIntRouter: %v", err)
	}
	defer func() {
		if closeErr := router.Close(); closeErr != nil {
			t.Errorf("router.Close: %v", closeErr)
		}
	}()

	if !router.IsValid() || router.WasInterrupted() || router.WasForceAborted() {
		t.Fatal("fresh router state invalid")
	}

	sigCh <- os.Interrupt
	select {
	case <-gracefulCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first signal to cancel gracefulCtx")
	}
	if !router.WasInterrupted() {
		t.Fatal("expected WasInterrupted() == true after first signal")
	}
	if router.WasForceAborted() || abortCtx.Err() != nil {
		t.Fatal("first signal must not trigger force abort")
	}

	sigCh <- os.Interrupt
	select {
	case <-abortCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second signal to cancel abortCtx")
	}
	if !router.WasForceAborted() {
		t.Fatal("expected WasForceAborted() == true after second signal")
	}

	if err := router.Close(); err != nil {
		t.Fatalf("router.Close: %v", err)
	}
	if err := router.Close(); err != nil {
		t.Fatalf("second router.Close: %v", err)
	}
	if !stopped.Load() {
		t.Fatal("expected stopNotify callback to run on Close")
	}
}

func TestSigIntRouter_InterruptLeaseInterceptsUntilReleased(t *testing.T) {
	defer goleak.VerifyNone(t)

	sigCh := make(chan os.Signal, 2)
	router, gracefulCtx, _, err := newSigIntRouter(context.Background(), sigCh, nil)
	if err != nil {
		t.Fatalf("newSigIntRouter: %v", err)
	}
	defer func() { _ = router.Close() }()

	leaseCh, release := router.AcquireInterruptChannel()
	sigCh <- os.Interrupt

	select {
	case <-leaseCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for leased interrupt")
	}
	if gracefulCtx.Err() != nil || router.WasInterrupted() {
		t.Fatal("leased interrupt must not cancel gracefulCtx")
	}

	release()
	release()

	sigCh <- os.Interrupt
	select {
	case <-gracefulCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for post-release signal to cancel gracefulCtx")
	}
	if !router.WasInterrupted() {
		t.Fatal("expected WasInterrupted() == true after post-release signal")
	}
}

func TestNewProcessSignalRouter_CloseCleansUp(t *testing.T) {
	defer goleak.VerifyNone(t)

	router, gracefulCtx, abortCtx, err := newProcessSignalRouter(context.Background())
	if err != nil {
		t.Fatalf("newProcessSignalRouter: %v", err)
	}
	if err := router.Close(); err != nil {
		t.Fatalf("router.Close: %v", err)
	}
	if gracefulCtx.Err() == nil || abortCtx.Err() == nil {
		t.Fatal("Close must cancel graceful and abort contexts")
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func TestSigIntRouter_ReloadHandlerInvoked(t *testing.T) {
	defer goleak.VerifyNone(t)

	reloadCh := make(chan os.Signal, 1)
	var reloadStopped atomic.Int32
	router, _, _, err := newSigIntRouterWithReload(
		context.Background(),
		nil,
		nil,
		reloadCh,
		func() { reloadStopped.Add(1) },
	)
	if err != nil {
		t.Fatalf("newSigIntRouterWithReload: %v", err)
	}

	called := make(chan struct{})
	var count atomic.Int32
	router.SetReloadHandler(func() {
		if count.Add(1) == 1 {
			close(called)
		}
	})

	reloadCh <- os.Interrupt
	waitClosed(t, called, "reload handler invocation")

	if err := router.Close(); err != nil {
		t.Fatalf("router.Close: %v", err)
	}
	if count.Load() != 1 {
		t.Fatalf("reload count = %d, want 1", count.Load())
	}
	if reloadStopped.Load() != 1 {
		t.Fatalf("reload stop count = %d, want 1", reloadStopped.Load())
	}
}

func TestSigIntRouter_ReloadBurstCoalescing(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("cap1-nonblocking", func(t *testing.T) {
		assertReloadBurstCoalesced(t, 1, true)
	})
	t.Run("cap4-buffered", func(t *testing.T) {
		assertReloadBurstCoalesced(t, 4, false)
	})
}

func assertReloadBurstCoalesced(t *testing.T, bufCap int, nonBlocking bool) {
	t.Helper()

	reloadCh := make(chan os.Signal, bufCap)
	router, _, _, err := newSigIntRouterWithReload(context.Background(), nil, nil, reloadCh, nil)
	if err != nil {
		t.Fatalf("newSigIntRouterWithReload: %v", err)
	}

	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondStarted := make(chan struct{})
	var count atomic.Int32
	router.SetReloadHandler(func() {
		switch count.Add(1) {
		case 1:
			close(firstStarted)
			<-releaseFirst
		case 2:
			close(secondStarted)
		}
	})

	reloadCh <- os.Interrupt
	waitClosed(t, firstStarted, "first reload start")

	for range 4 {
		sendTestSignal(reloadCh, nonBlocking)
	}

	close(releaseFirst)
	waitClosed(t, secondStarted, "coalesced trailing reload")

	if err := router.Close(); err != nil {
		t.Fatalf("router.Close: %v", err)
	}
	if got := count.Load(); got != 2 {
		t.Fatalf("reload count = %d, want 2", got)
	}
}

func sendTestSignal(ch chan<- os.Signal, nonBlocking bool) {
	if !nonBlocking {
		ch <- os.Interrupt
		return
	}
	select {
	case ch <- os.Interrupt:
	default:
	}
}

func TestSigIntRouter_ReloadDoesNotBlockTerminationSignals(t *testing.T) {
	defer goleak.VerifyNone(t)

	sigCh := make(chan os.Signal, 2)
	reloadCh := make(chan os.Signal, 1)
	router, gracefulCtx, abortCtx, err := newSigIntRouterWithReload(context.Background(), sigCh, nil, reloadCh, nil)
	if err != nil {
		t.Fatalf("newSigIntRouterWithReload: %v", err)
	}

	reloadStarted := make(chan struct{})
	releaseReload := make(chan struct{})
	router.SetReloadHandler(func() {
		close(reloadStarted)
		<-releaseReload
	})

	reloadCh <- os.Interrupt
	waitClosed(t, reloadStarted, "reload handler to block")

	sigCh <- os.Interrupt
	waitClosed(t, gracefulCtx.Done(), "gracefulCtx cancellation during blocked reload")
	if !router.WasInterrupted() || router.WasForceAborted() || abortCtx.Err() != nil {
		t.Fatal("first signal during blocked reload produced invalid router state")
	}

	sigCh <- os.Interrupt
	waitClosed(t, abortCtx.Done(), "abortCtx cancellation during blocked reload")
	if !router.WasForceAborted() {
		t.Fatal("expected WasForceAborted() == true after second signal during blocked reload")
	}

	close(releaseReload)
	if err := router.Close(); err != nil {
		t.Fatalf("router.Close: %v", err)
	}
}

func TestSigIntRouter_CloseStopsReloadAndDrainsInFlight(t *testing.T) {
	defer goleak.VerifyNone(t)

	reloadCh := make(chan os.Signal, 1)
	reloadStopped := make(chan struct{})
	var stopOnce sync.Once
	var stopCount atomic.Int32
	router, gracefulCtx, _, err := newSigIntRouterWithReload(
		context.Background(),
		nil,
		nil,
		reloadCh,
		func() {
			stopCount.Add(1)
			stopOnce.Do(func() { close(reloadStopped) })
		},
	)
	if err != nil {
		t.Fatalf("newSigIntRouterWithReload: %v", err)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	router.SetReloadHandler(func() {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
	})

	reloadCh <- os.Interrupt
	waitClosed(t, started, "in-flight reload start")
	reloadCh <- os.Interrupt

	n, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("conc.NewNursery: %v", err)
	}
	closeDone := make(chan error, 1)
	if err := n.Go(func(context.Context) error {
		closeDone <- router.Close()
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go: %v", err)
	}

	waitClosed(t, reloadStopped, "reload stopNotify while handler in flight")
	waitClosed(t, gracefulCtx.Done(), "gracefulCtx cancellation while draining in-flight reload")

	select {
	case closeErr := <-closeDone:
		t.Fatalf("Close returned early while reload handler was in flight: %v", closeErr)
	case <-time.After(20 * time.Millisecond):
	}

	close(release)
	select {
	case closeErr := <-closeDone:
		if closeErr != nil {
			t.Fatalf("router.Close: %v", closeErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Close to finish draining reload handler")
	}
	if err := n.Close(); err != nil {
		t.Fatalf("nursery.Close: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("reload calls = %d, want 1", calls.Load())
	}
	if stopCount.Load() != 1 {
		t.Fatalf("reload stop count = %d, want 1", stopCount.Load())
	}
}

func TestSigIntRouter_ReloadZeroAndUnconfiguredNoop(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero sigIntRouter
	zero.SetReloadHandler(func() { t.Error("unexpected call on zero router") })

	router, _, _, err := newSigIntRouter(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("newSigIntRouter: %v", err)
	}
	router.SetReloadHandler(func() { t.Error("unexpected call without reload channel") })
	if err := router.Close(); err != nil {
		t.Fatalf("router.Close: %v", err)
	}
}

func TestSigIntRouter_ReloadLazySubscribeAndAfterCloseNoop(t *testing.T) {
	defer goleak.VerifyNone(t)

	router, _, _, err := newSigIntRouter(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("newSigIntRouter: %v", err)
	}
	var subCount, stopCount atomic.Int32
	reloadCh := make(chan os.Signal, 1)
	router.subscribeReload = func() (<-chan os.Signal, func()) {
		subCount.Add(1)
		return reloadCh, func() { stopCount.Add(1) }
	}

	router.SetReloadHandler(nil)
	if subCount.Load() != 0 {
		t.Fatalf("subscribe count after nil = %d, want 0", subCount.Load())
	}
	if err := router.Close(); err != nil {
		t.Fatalf("router.Close: %v", err)
	}
	router.SetReloadHandler(func() { t.Error("unexpected call after Close") })
	if subCount.Load() != 0 || stopCount.Load() != 0 {
		t.Fatalf("sub=%d stop=%d, want 0/0 after Close", subCount.Load(), stopCount.Load())
	}
}

func TestSigIntRouter_ReloadEmptyPlatformSignalsNoop(t *testing.T) {
	defer goleak.VerifyNone(t)

	router, _, _, err := newSigIntRouter(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("newSigIntRouter: %v", err)
	}
	var subCount atomic.Int32
	router.subscribeReload = func() (<-chan os.Signal, func()) {
		subCount.Add(1)
		return nil, nil
	}

	router.SetReloadHandler(func() {})
	router.SetReloadHandler(func() {})
	if subCount.Load() != 1 || router.reloadNursery != nil {
		t.Fatalf("subscribe count = %d nursery = %v, want 1 / nil", subCount.Load(), router.reloadNursery)
	}
	if err := router.Close(); err != nil {
		t.Fatalf("router.Close: %v", err)
	}
}

func TestSigIntRouter_ReloadReplaceHandlerWithoutDoubleSubscribe(t *testing.T) {
	defer goleak.VerifyNone(t)

	router, _, _, err := newSigIntRouter(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("newSigIntRouter: %v", err)
	}
	var subCount, stopCount atomic.Int32
	reloadCh := make(chan os.Signal, 1)
	router.subscribeReload = func() (<-chan os.Signal, func()) {
		subCount.Add(1)
		return reloadCh, func() { stopCount.Add(1) }
	}

	firstDone := make(chan struct{})
	secondDone := make(chan struct{})
	var firstCount, secondCount atomic.Int32
	router.SetReloadHandler(func() {
		if firstCount.Add(1) == 1 {
			close(firstDone)
		}
	})
	reloadCh <- os.Interrupt
	waitClosed(t, firstDone, "first handler")

	router.SetReloadHandler(func() {
		if secondCount.Add(1) == 1 {
			close(secondDone)
		}
	})
	if subCount.Load() != 1 || stopCount.Load() != 0 {
		t.Fatalf("sub=%d stop=%d after replace, want 1/0", subCount.Load(), stopCount.Load())
	}
	reloadCh <- os.Interrupt
	waitClosed(t, secondDone, "replacement handler")

	if err := router.Close(); err != nil {
		t.Fatalf("router.Close: %v", err)
	}
	if firstCount.Load() != 1 || secondCount.Load() != 1 {
		t.Fatalf("counts first=%d second=%d, want 1/1", firstCount.Load(), secondCount.Load())
	}
	if subCount.Load() != 1 || stopCount.Load() != 1 {
		t.Fatalf("sub=%d stop=%d after Close, want 1/1", subCount.Load(), stopCount.Load())
	}
}

func TestSigIntRouter_ReloadClearHandlerSuppressesAndDrains(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("suppresses-subsequent-signals", func(t *testing.T) {
		reloadCh := make(chan os.Signal)
		router, _, _, err := newSigIntRouterWithReload(context.Background(), nil, nil, reloadCh, nil)
		if err != nil {
			t.Fatalf("newSigIntRouterWithReload: %v", err)
		}
		var calls atomic.Int32
		router.SetReloadHandler(func() { calls.Add(1) })
		router.SetReloadHandler(nil)

		reloadCh <- os.Interrupt
		reloadCh <- os.Interrupt
		if err := router.Close(); err != nil {
			t.Fatalf("router.Close: %v", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("reload calls after clearing handler = %d, want 0", calls.Load())
		}
	})

	t.Run("drains-queued-signal", func(t *testing.T) {
		reloadCh := make(chan os.Signal, 1)
		router, _, _, err := newSigIntRouterWithReload(context.Background(), nil, nil, reloadCh, nil)
		if err != nil {
			t.Fatalf("newSigIntRouterWithReload: %v", err)
		}
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		router.SetReloadHandler(func() {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
		})

		reloadCh <- os.Interrupt
		waitClosed(t, started, "first reload")
		reloadCh <- os.Interrupt
		router.SetReloadHandler(nil)
		if len(reloadCh) != 0 {
			t.Fatalf("queued reload signals after SetReloadHandler(nil) = %d, want 0", len(reloadCh))
		}
		close(release)
		if err := router.Close(); err != nil {
			t.Fatalf("router.Close: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("reload calls = %d, want 1", calls.Load())
		}
	})
}

func TestSigIntRouter_ProcessRouterReloadLazyAndClean(t *testing.T) {
	defer goleak.VerifyNone(t)

	router, _, _, err := newProcessSignalRouter(context.Background())
	if err != nil {
		t.Fatalf("newProcessSignalRouter: %v", err)
	}
	if router.reloadNursery != nil {
		t.Fatal("process router must not spawn reload watcher before SetReloadHandler")
	}
	router.SetReloadHandler(func() {})
	if err := router.Close(); err != nil {
		t.Fatalf("router.Close: %v", err)
	}
}

func TestSigIntRouter_ReloadPanicIsolatedFromTerminationSignals(t *testing.T) {
	defer goleak.VerifyNone(t)

	sigCh := make(chan os.Signal, 2)
	reloadCh := make(chan os.Signal, 1)
	router, gracefulCtx, abortCtx, err := newSigIntRouterWithReload(context.Background(), sigCh, nil, reloadCh, nil)
	if err != nil {
		t.Fatalf("newSigIntRouterWithReload: %v", err)
	}

	router.SetReloadHandler(func() {
		panic("reload boom")
	})
	reloadCh <- os.Interrupt
	waitClosed(t, router.reloadNursery.Context().Done(), "reload nursery cancellation after panic")

	sigCh <- os.Interrupt
	waitClosed(t, gracefulCtx.Done(), "gracefulCtx after reload panic")
	sigCh <- os.Interrupt
	waitClosed(t, abortCtx.Done(), "abortCtx after reload panic")

	closeErr := router.Close()
	if !errors.Is(closeErr, conc.ErrTaskPanicked) {
		t.Fatalf("router.Close = %v, want wrapped %v", closeErr, conc.ErrTaskPanicked)
	}
}

func TestSigIntRouter_ConcurrentSetReloadHandlerAndClose(t *testing.T) {
	defer goleak.VerifyNone(t)

	for range 20 {
		reloadCh := make(chan os.Signal, 1)
		router, _, _, err := newSigIntRouter(context.Background(), nil, nil)
		if err != nil {
			t.Fatalf("newSigIntRouter: %v", err)
		}
		var subCount, stopCount atomic.Int32
		router.subscribeReload = func() (<-chan os.Signal, func()) {
			subCount.Add(1)
			return reloadCh, func() { stopCount.Add(1) }
		}

		err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
			for i := range 4 {
				idx := i
				if goErr := n.Go(func(context.Context) error {
					if idx%2 == 0 {
						router.SetReloadHandler(func() {})
					} else {
						router.SetReloadHandler(nil)
					}
					return nil
				}); goErr != nil {
					return goErr
				}
			}
			return n.Go(func(context.Context) error {
				return router.Close()
			})
		})
		if err != nil {
			t.Fatalf("concurrent lifecycle: %v", err)
		}
		if subCount.Load() > 1 {
			t.Fatalf("subscribe count = %d, want <= 1", subCount.Load())
		}
		if subCount.Load() != stopCount.Load() {
			t.Fatalf("sub=%d != stop=%d", subCount.Load(), stopCount.Load())
		}
	}
}

func TestSubscribeExplicitSignals_EmptyAndExplicit(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("empty_signals_fail_closed_without_notify", func(t *testing.T) {
		ch, stop := subscribeExplicitSignals(nil, 2)
		if ch != nil || stop != nil {
			if stop != nil {
				stop()
			}
			t.Fatalf("subscribeExplicitSignals(nil, 2) = (%v, %v), want (nil, nil)", ch != nil, stop != nil)
		}
		ch, stop = subscribeExplicitSignals([]os.Signal{}, 0)
		if ch != nil || stop != nil {
			if stop != nil {
				stop()
			}
			t.Fatalf("subscribeExplicitSignals([], 0) = (%v, %v), want (nil, nil)", ch != nil, stop != nil)
		}
	})

	t.Run("explicit_signals_allocate_and_stop_cleanly", func(t *testing.T) {
		ch, stop := subscribeExplicitSignals([]os.Signal{os.Interrupt}, 0)
		if ch == nil || stop == nil {
			t.Fatalf("subscribeExplicitSignals([Interrupt], 0) = (%v, %v), want non-nil", ch != nil, stop != nil)
		}
		if cap(ch) != 1 {
			t.Errorf("cap(ch) = %d, want 1", cap(ch))
		}
		stop()
	})
}
