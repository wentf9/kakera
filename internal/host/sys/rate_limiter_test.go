package sys_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type fakeRateClock struct {
	mu      sync.Mutex
	now     time.Time
	waiters []*fakeRateSleep
}

type fakeRateSleep struct {
	ch       chan struct{}
	duration time.Duration
}

func newFakeRateClock() *fakeRateClock {
	return &fakeRateClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *fakeRateClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeRateClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

func (c *fakeRateClock) NewTimer(d time.Duration) ports.Timer {
	return sys.NewRealClock().NewTimer(d)
}

func (c *fakeRateClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	w := &fakeRateSleep{ch: make(chan struct{}), duration: d}
	c.mu.Lock()
	c.waiters = append(c.waiters, w)
	c.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.ch:
		return nil
	}
}

func (c *fakeRateClock) waitForWaiter(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		c.mu.Lock()
		n := len(c.waiters)
		c.mu.Unlock()
		if n >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d clock sleep waiter(s), have %d", want, n)
		}
		tm := time.NewTimer(time.Millisecond)
		<-tm.C
	}
}

func (c *fakeRateClock) advanceAndWake(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	ws := c.waiters
	c.waiters = nil
	c.mu.Unlock()
	for _, w := range ws {
		close(w.ch)
	}
}

func TestByteRateLimiter_PacingAndDynamicSetLimit(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("unlimited_and_nil_noop", testByteRateLimiterUnlimitedAndNil)
	t.Run("increase_and_zero_wake_waiters_decrease_keeps_blocked", testByteRateLimiterSetLimitWakeSemantics)
	t.Run("context_cancel_unblocks_waiter", testByteRateLimiterContextCancel)
}

func testByteRateLimiterUnlimitedAndNil(t *testing.T) {
	var nilLim *sys.ByteRateLimiter
	nilLim.SetLimit(1024)
	if err := nilLim.WaitN(context.Background(), 1024); err != nil {
		t.Fatalf("nil WaitN: %v", err)
	}
	clk := newFakeRateClock()
	lim := sys.NewByteRateLimiter(clk, 0, 16<<10)
	if err := lim.WaitN(context.Background(), 1<<20); err != nil {
		t.Fatalf("unlimited WaitN: %v", err)
	}
}

func testByteRateLimiterSetLimitWakeSemantics(t *testing.T) {
	clk := newFakeRateClock()
	lim := sys.NewByteRateLimiter(clk, 1000, 1000)

	if err := lim.WaitN(context.Background(), 1000); err != nil {
		t.Fatalf("initial burst WaitN: %v", err)
	}

	waitDone := make(chan error, 1)
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(gCtx context.Context) error {
			waitDone <- lim.WaitN(gCtx, 1000)
			return nil
		}); err != nil {
			return err
		}
		clk.waitForWaiter(t, 1)
		lim.SetLimit(500)
		select {
		case got := <-waitDone:
			t.Fatalf("lowering limit unexpectedly woke waiter: %v", got)
		default:
		}
		lim.SetLimit(0)
		if got := <-waitDone; got != nil {
			t.Fatalf("SetLimit(0) WaitN = %v, want nil", got)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait: %v", err)
	}
}

func testByteRateLimiterContextCancel(t *testing.T) {
	clk := newFakeRateClock()
	lim := sys.NewByteRateLimiter(clk, 1000, 1000)
	if err := lim.WaitN(context.Background(), 1000); err != nil {
		t.Fatalf("burst WaitN: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	waitDone := make(chan error, 1)
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			waitDone <- lim.WaitN(ctx, 500)
			return nil
		}); err != nil {
			return err
		}
		clk.waitForWaiter(t, 1)
		cancel()
		if got := <-waitDone; !errors.Is(got, context.Canceled) {
			t.Fatalf("canceled WaitN = %v, want context.Canceled", got)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	clk.advanceAndWake(time.Second)
}
