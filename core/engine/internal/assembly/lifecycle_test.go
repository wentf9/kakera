package assembly_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/engine/internal/assembly"
	"go.uber.org/goleak"
)

func releaseConcurrently(t *testing.T, ctx context.Context, fn func()) {
	t.Helper()
	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		for range 8 {
			if gErr := n.Go(func(context.Context) error {
				fn()
				return nil
			}); gErr != nil {
				return gErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("conc.RunWait concurrent release: %v", err)
	}
}

func TestOpLifecycle_BeginOpReleaseIdempotent(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		lc := assembly.NewOpLifecycle()
		if !lc.IsValid() || lc.IsClosed() {
			t.Fatalf("new OpLifecycle valid=%v closed=%v, want true/false", lc.IsValid(), lc.IsClosed())
		}
		ctx := context.Background()

		runCtx1, release1, err := lc.BeginOp(ctx)
		if err != nil {
			t.Fatalf("BeginOp #1: %v", err)
		}
		runCtx2, release2, err := lc.BeginOp(ctx)
		if err != nil {
			t.Fatalf("BeginOp #2: %v", err)
		}

		waitCh := lc.BeginClose(nil)
		if waitCh == nil || !lc.IsClosed() {
			t.Fatalf("BeginClose with 2 inflight ops: waitCh=%v closed=%v", waitCh, lc.IsClosed())
		}

		releaseConcurrently(t, ctx, release1)
		release1()

		assertOpReleaseProgress(t, runCtx1, runCtx2, waitCh)

		release2()
		release2()

		drainCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := lc.WaitDrain(drainCtx, waitCh); err != nil {
			t.Fatalf("WaitDrain after all releases: %v", err)
		}
		if _, _, err := lc.BeginOp(ctx); !errors.Is(err, assembly.ErrClosed) {
			t.Fatalf("BeginOp after BeginClose = %v, want ErrClosed", err)
		}
		lc.Cancel(assembly.ErrClosed)
	})
}

func assertOpReleaseProgress(t *testing.T, runCtx1, runCtx2 context.Context, waitCh <-chan struct{}) {
	t.Helper()
	if runCtx1.Err() == nil {
		t.Fatal("runCtx1 must be canceled after release1")
	}
	if runCtx2.Err() != nil {
		t.Fatalf("runCtx2 must remain active while op2 is inflight: %v", runCtx2.Err())
	}
	select {
	case <-waitCh:
		t.Fatal("drainCh closed prematurely after double-release of op1 while op2 is still inflight")
	default:
	}
}

func TestOpLifecycle_ZeroFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero assembly.OpLifecycle
	if zero.IsValid() || !zero.IsClosed() {
		t.Fatalf("zero OpLifecycle valid=%v closed=%v, want false/true", zero.IsValid(), zero.IsClosed())
	}
	if _, _, err := zero.BeginOp(context.Background()); !errors.Is(err, assembly.ErrNotInitialized) {
		t.Fatalf("zero BeginOp = %v, want ErrNotInitialized", err)
	}
	if err := zero.WithLock(func(bool) error { return nil }); !errors.Is(err, assembly.ErrNotInitialized) {
		t.Fatalf("zero WithLock = %v, want ErrNotInitialized", err)
	}
	if waitCh := zero.BeginClose(nil); waitCh != nil {
		t.Fatal("zero BeginClose must return nil")
	}
}

func TestOpLifecycle_CancelBridgeAndWaitDrain(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		var nilCtx context.Context
		lc := assembly.NewOpLifecycle()
		if _, _, err := lc.BeginOp(nilCtx); !errors.Is(err, assembly.ErrNilContext) {
			t.Fatalf("BeginOp(nil) = %v, want ErrNilContext", err)
		}

		canceledCtx, cancelCanceled := context.WithCancel(context.Background())
		cancelCanceled()
		if _, _, err := lc.BeginOp(canceledCtx); !errors.Is(err, context.Canceled) {
			t.Fatalf("BeginOp(canceledCtx) while open = %v, want context.Canceled", err)
		}

		runCtx, release, err := lc.BeginOp(context.Background())
		if err != nil {
			t.Fatalf("BeginOp: %v", err)
		}
		cause := errors.New("shutdown-root")
		waitCh := lc.Close(cause)
		if waitCh == nil {
			t.Fatal("Close with active op must return non-nil drain channel")
		}
		<-runCtx.Done()
		if !errors.Is(context.Cause(runCtx), cause) {
			t.Fatalf("context.Cause(runCtx) = %v, want %v", context.Cause(runCtx), cause)
		}

		assertClosedWaitDrainBehavior(t, lc, waitCh, canceledCtx, release)
	})
}

func assertClosedWaitDrainBehavior(
	t *testing.T,
	lc *assembly.OpLifecycle,
	waitCh <-chan struct{},
	canceledCtx context.Context,
	release func(),
) {
	t.Helper()
	var nilCtx context.Context
	if _, _, err := lc.BeginOp(canceledCtx); !errors.Is(err, assembly.ErrClosed) {
		t.Fatalf("BeginOp(canceledCtx) after Close = %v, want ErrClosed", err)
	}

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer shortCancel()
	if err := lc.WaitDrain(shortCtx, waitCh); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("WaitDrain timeout = %v, want DeadlineExceeded", err)
	}
	if err := lc.WaitDrain(nilCtx, waitCh); !errors.Is(err, assembly.ErrNilContext) {
		t.Fatalf("WaitDrain(nil) = %v, want ErrNilContext", err)
	}

	release()
	release()

	if err := lc.WaitDrain(canceledCtx, waitCh); err != nil {
		t.Fatalf("WaitDrain on already-drained waitCh = %v, want nil", err)
	}
	if err := lc.WaitDrain(context.Background(), nil); err != nil {
		t.Fatalf("WaitDrain(nil waitCh) = %v, want nil", err)
	}
}

func TestOpLifecycle_WithLockAndOnCloseCallback(t *testing.T) {
	defer goleak.VerifyNone(t)

	lc := assembly.NewOpLifecycle()
	seenOpen := false
	if err := lc.WithLock(func(closing bool) error {
		seenOpen = !closing
		return nil
	}); err != nil {
		t.Fatalf("WithLock open: %v", err)
	}
	if !seenOpen {
		t.Fatal("WithLock expected closing=false before BeginClose")
	}

	onCloseCalled := false
	waitCh := lc.BeginClose(func() { onCloseCalled = true })
	if waitCh != nil {
		t.Fatal("BeginClose with zero inflight ops must return nil")
	}
	if !onCloseCalled {
		t.Fatal("BeginClose did not invoke onClose callback")
	}

	seenClosed := false
	if err := lc.WithLock(func(closing bool) error {
		seenClosed = closing
		return nil
	}); err != nil {
		t.Fatalf("WithLock closed: %v", err)
	}
	if !seenClosed {
		t.Fatal("WithLock expected closing=true after BeginClose")
	}
	lc.Cancel(assembly.ErrClosed)
}
