package limiter

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"go.uber.org/goleak"
)

func TestBucketAndChainAndEWMAFailClosed(t *testing.T) {
	clk := newFakeClock()
	if _, err := NewBucket(nil, 1000, 1000); !errors.Is(err, ErrNilClock) {
		t.Fatalf("NewBucket(nil) error = %v, want ErrNilClock", err)
	}
	if _, err := NewBucket(clk, -1, 0); !errors.Is(err, ErrInvalidLimit) {
		t.Fatalf("NewBucket(neg limit) error = %v, want ErrInvalidLimit", err)
	}
	if _, err := NewBucket(clk, 1000, -1); !errors.Is(err, ErrInvalidBurst) {
		t.Fatalf("NewBucket(neg burst) error = %v, want ErrInvalidBurst", err)
	}

	var zeroBucket Bucket
	var nilBucket *Bucket
	for _, b := range []*Bucket{&zeroBucket, nilBucket} {
		checkUninitializedBucket(t, b)
	}

	b, err := NewBucket(clk, 1000, 500)
	if err != nil {
		t.Fatalf("NewBucket failed: %v", err)
	}
	var nilCtx context.Context
	if err := b.WaitN(nilCtx, 10); !errors.Is(err, ErrNilContext) {
		t.Fatalf("WaitN(nil ctx) = %v, want ErrNilContext", err)
	}
	if err := b.WaitN(context.Background(), -5); !errors.Is(err, ErrInvalidAmount) {
		t.Fatalf("WaitN(-5) = %v, want ErrInvalidAmount", err)
	}
	if err := b.SetLimit(-1); !errors.Is(err, ErrInvalidLimit) {
		t.Fatalf("SetLimit(-1) = %v, want ErrInvalidLimit", err)
	}
	if err := b.SetBurst(-1); !errors.Is(err, ErrInvalidBurst) {
		t.Fatalf("SetBurst(-1) = %v, want ErrInvalidBurst", err)
	}

	checkChainFailClosed(t, b)
	checkEWMAFailClosed(t, clk)
}

func checkUninitializedBucket(t *testing.T, b *Bucket) {
	t.Helper()
	if b.IsValid() || b.Limit() != 0 || b.Burst() != 0 {
		t.Fatalf("uninitialized bucket reported valid=%v limit=%d burst=%d", b.IsValid(), b.Limit(), b.Burst())
	}
	if err := b.WaitN(context.Background(), 1); !errors.Is(err, ErrBucketNotInitialized) {
		t.Fatalf("WaitN error = %v, want ErrBucketNotInitialized", err)
	}
	if err := b.SetLimit(100); !errors.Is(err, ErrBucketNotInitialized) {
		t.Fatalf("SetLimit error = %v, want ErrBucketNotInitialized", err)
	}
	if err := b.SetBurst(100); !errors.Is(err, ErrBucketNotInitialized) {
		t.Fatalf("SetBurst error = %v, want ErrBucketNotInitialized", err)
	}
}

func checkChainFailClosed(t *testing.T, validBucket *Bucket) {
	t.Helper()
	var zeroBucket Bucket
	if _, err := NewChain(validBucket, nil); !errors.Is(err, ErrNilBucket) {
		t.Fatalf("NewChain(nil) = %v, want ErrNilBucket", err)
	}
	if _, err := NewChain(&zeroBucket); !errors.Is(err, ErrBucketNotInitialized) {
		t.Fatalf("NewChain(zero) = %v, want ErrBucketNotInitialized", err)
	}

	var zeroChain Chain
	var nilChain *Chain
	for _, c := range []*Chain{&zeroChain, nilChain} {
		if c.IsValid() || c.Len() != 0 {
			t.Fatalf("uninitialized chain reported valid=%v len=%d", c.IsValid(), c.Len())
		}
		if err := c.WaitN(context.Background(), 1); !errors.Is(err, ErrChainNotInitialized) {
			t.Fatalf("Chain.WaitN error = %v, want ErrChainNotInitialized", err)
		}
	}

	empty, err := NewChain()
	if err != nil {
		t.Fatalf("NewChain() failed: %v", err)
	}
	if !empty.IsValid() || empty.Len() != 0 {
		t.Fatalf("empty chain valid=%v len=%d", empty.IsValid(), empty.Len())
	}
	var nilCtx context.Context
	if err := empty.WaitN(nilCtx, 1); !errors.Is(err, ErrNilContext) {
		t.Fatalf("empty.WaitN(nil) = %v, want ErrNilContext", err)
	}
	if err := empty.WaitN(context.Background(), -1); !errors.Is(err, ErrInvalidAmount) {
		t.Fatalf("empty.WaitN(-1) = %v, want ErrInvalidAmount", err)
	}
	if err := empty.WaitN(context.Background(), 100); err != nil {
		t.Fatalf("empty.WaitN(100) = %v, want nil", err)
	}
}

func checkEWMAFailClosed(t *testing.T, clk Clock) {
	t.Helper()
	var zeroEWMA EWMA
	var nilEWMA *EWMA
	badNilClk := NewEWMA(nil, time.Second)
	badWindow := NewEWMA(clk, 0)
	badNegWin := NewEWMA(clk, -time.Second)

	for _, e := range []*EWMA{&zeroEWMA, nilEWMA, badNilClk, badWindow, badNegWin} {
		if e.IsValid() {
			t.Fatal("invalid EWMA must report IsValid() == false")
		}
		e.Add(1000)
		if got := e.Rate(); got != 0 {
			t.Fatalf("invalid EWMA Rate() = %d, want 0", got)
		}
		e.Reset()
	}
}

func TestBucketUnlimitedAndCanceledContext(t *testing.T) {
	clk := newFakeClock()
	b, err := NewBucket(clk, 0, 0)
	if err != nil {
		t.Fatalf("NewBucket failed: %v", err)
	}
	if !b.IsValid() || b.Limit() != 0 || b.Burst() != 0 {
		t.Fatalf("unlimited bucket state valid=%v limit=%d burst=%d", b.IsValid(), b.Limit(), b.Burst())
	}

	start := clk.Now()
	if err := b.WaitN(context.Background(), 1<<40); err != nil {
		t.Fatalf("unlimited WaitN failed: %v", err)
	}
	if !clk.Now().Equal(start) {
		t.Fatal("unlimited WaitN must not sleep")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.WaitN(canceled, 100); !errors.Is(err, context.Canceled) {
		t.Fatalf("unlimited WaitN(canceled) = %v, want context.Canceled", err)
	}
	if err := b.WaitN(canceled, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitN(canceled, 0) = %v, want context.Canceled", err)
	}
}

func TestBucketBurstRefillAndLargeChunkWait(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeClock()
	b, err := NewBucket(clk, 1000, 500)
	if err != nil {
		t.Fatalf("NewBucket failed: %v", err)
	}
	if b.Limit() != 1000 || b.Burst() != 500 {
		t.Fatalf("limit=%d burst=%d, want 1000/500", b.Limit(), b.Burst())
	}

	start := clk.Now()
	if err := b.WaitN(context.Background(), 0); err != nil {
		t.Fatalf("WaitN(0) failed: %v", err)
	}
	if err := b.WaitN(context.Background(), 500); err != nil {
		t.Fatalf("initial burst WaitN(500) failed: %v", err)
	}
	if !clk.Now().Equal(start) {
		t.Fatalf("initial burst slept %v, want 0", clk.Now().Sub(start))
	}

	done := make(chan struct{})
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(done)
			return b.WaitN(childCtx, 1250)
		}); goErr != nil {
			return goErr
		}
		driveUntilClosed(t, clk, done)
		return nil
	})
	if err != nil {
		t.Fatalf("WaitN(1250) failed: %v", err)
	}
	if elapsed := clk.Now().Sub(start); elapsed != 1250*time.Millisecond {
		t.Fatalf("elapsed = %v, want 1.25s", elapsed)
	}
}

func TestBucketSetLimitRaiseToUnlimitedWakesImmediately(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeClock()
	b, err := NewBucket(clk, 100, 100)
	if err != nil {
		t.Fatalf("NewBucket failed: %v", err)
	}
	if err := b.WaitN(context.Background(), 100); err != nil {
		t.Fatalf("drain burst failed: %v", err)
	}

	start := clk.Now()
	done := make(chan struct{})
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(done)
			return b.WaitN(childCtx, 100000)
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 1)
		if setErr := b.SetLimit(0); setErr != nil {
			return setErr
		}
		<-done
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait failed: %v", err)
	}
	if elapsed := clk.Now().Sub(start); elapsed != 0 {
		t.Fatalf("SetLimit(0) took %v fake time, want 0", elapsed)
	}
	if b.Limit() != 0 {
		t.Fatalf("Limit() = %d, want 0", b.Limit())
	}
}

func TestBucketSetLimitRaiseRecomputesShorterWait(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeClock()
	b, err := NewBucket(clk, 1000, 0)
	if err != nil {
		t.Fatalf("NewBucket failed: %v", err)
	}
	if err := b.WaitN(context.Background(), 1000); err != nil {
		t.Fatalf("drain burst failed: %v", err)
	}

	start := clk.Now()
	done := make(chan struct{})
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(done)
			return b.WaitN(childCtx, 1000)
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 1)
		clk.Advance(200 * time.Millisecond)
		if setErr := b.SetLimit(8000); setErr != nil {
			return setErr
		}
		driveUntilClosed(t, clk, done)
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait failed: %v", err)
	}
	if elapsed := clk.Now().Sub(start); elapsed != 300*time.Millisecond {
		t.Fatalf("elapsed = %v, want 300ms", elapsed)
	}
}

func TestBucketSetLimitLowerAndUnlimitedToLimitedTransition(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeClock()
	b, err := NewBucket(clk, 0, 0)
	if err != nil {
		t.Fatalf("NewBucket failed: %v", err)
	}
	if err := b.SetLimit(2000); err != nil {
		t.Fatalf("SetLimit(2000) failed: %v", err)
	}
	if b.Burst() != 2000 {
		t.Fatalf("auto burst after 0->2000 = %d, want 2000", b.Burst())
	}
	if err := b.WaitN(context.Background(), 2000); err != nil {
		t.Fatalf("drain burst failed: %v", err)
	}

	start := clk.Now()
	done := make(chan struct{})
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(done)
			return b.WaitN(childCtx, 1000)
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 1)
		clk.Advance(100 * time.Millisecond)
		if setErr := b.SetLimit(400); setErr != nil {
			return setErr
		}
		driveUntilClosed(t, clk, done)
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait failed: %v", err)
	}
	if elapsed := clk.Now().Sub(start); elapsed != 2100*time.Millisecond {
		t.Fatalf("elapsed = %v, want 2.1s", elapsed)
	}
}

func TestBucketSetBurstAndNoopUpdates(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeClock()
	b, err := NewBucket(clk, 1000, 1000)
	if err != nil {
		t.Fatalf("NewBucket failed: %v", err)
	}
	if err := b.SetLimit(1000); err != nil {
		t.Fatalf("no-op SetLimit failed: %v", err)
	}
	if err := b.SetBurst(1000); err != nil {
		t.Fatalf("no-op SetBurst failed: %v", err)
	}
	if err := b.SetBurst(250); err != nil {
		t.Fatalf("SetBurst(250) failed: %v", err)
	}
	if b.Burst() != 250 {
		t.Fatalf("Burst() = %d, want 250", b.Burst())
	}

	start := clk.Now()
	done := make(chan struct{})
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(done)
			return b.WaitN(childCtx, 500)
		}); goErr != nil {
			return goErr
		}
		driveUntilClosed(t, clk, done)
		return nil
	})
	if err != nil {
		t.Fatalf("WaitN(500) failed: %v", err)
	}
	if elapsed := clk.Now().Sub(start); elapsed != 250*time.Millisecond {
		t.Fatalf("elapsed = %v, want 250ms", elapsed)
	}
}

func TestBucketContextCancelPreservesTokensAndWakesSuccessor(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeClock()
	b, err := NewBucket(clk, 1000, 1000)
	if err != nil {
		t.Fatalf("NewBucket failed: %v", err)
	}
	if err := b.WaitN(context.Background(), 1000); err != nil {
		t.Fatalf("drain burst failed: %v", err)
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	errA := make(chan error, 1)
	doneB := make(chan time.Duration, 1)
	start := clk.Now()

	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(context.Context) error {
			errA <- b.WaitN(ctxA, 800)
			return nil
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 1)

		if goErr := n.Go(func(childCtx context.Context) error {
			if waitErr := b.WaitN(childCtx, 200); waitErr != nil {
				return waitErr
			}
			doneB <- clk.Now().Sub(start)
			return nil
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 2)

		clk.Advance(200 * time.Millisecond)
		cancelA()
		if gotErrA := <-errA; !errors.Is(gotErrA, context.Canceled) {
			t.Fatalf("waiter A error = %v, want context.Canceled", gotErrA)
		}
		if elapsedB := <-doneB; elapsedB != 200*time.Millisecond {
			t.Fatalf("waiter B elapsed = %v, want 200ms", elapsedB)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait failed: %v", err)
	}
}

func assertNotDone(t *testing.T, ch <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s completed unexpectedly early", name)
	default:
	}
}

func assertSimultaneousClockJumpHandoff(t *testing.T) {
	t.Helper()
	clk := newFakeClock()
	b, err := NewBucket(clk, 1000, 1000)
	if err != nil {
		t.Fatalf("NewBucket failed: %v", err)
	}
	if err := b.WaitN(context.Background(), 1000); err != nil {
		t.Fatalf("drain burst failed: %v", err)
	}

	start := clk.Now()
	doneA := make(chan struct{})
	doneB := make(chan struct{})
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(doneA)
			return b.WaitN(childCtx, 600)
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 1)

		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(doneB)
			return b.WaitN(childCtx, 200)
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 2)

		clk.Advance(1 * time.Second)
		<-doneA
		<-doneB
		return nil
	})
	if err != nil {
		t.Fatalf("simultaneous clock-jump RunWait failed: %v", err)
	}
	if elapsed := clk.Now().Sub(start); elapsed != time.Second {
		t.Fatalf("simultaneous jump elapsed = %v, want 1s", elapsed)
	}
}

func TestBucketFIFONoStarvationAndClockJumpHandling(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeClock()
	b, err := NewBucket(clk, 1000, 1000)
	if err != nil {
		t.Fatalf("NewBucket failed: %v", err)
	}
	if err := b.WaitN(context.Background(), 1000); err != nil {
		t.Fatalf("drain burst failed: %v", err)
	}

	clk.SetTime(clk.Now().Add(-5 * time.Second))
	clk.SetTime(clk.Now().Add(5 * time.Second))

	var orderMu sync.Mutex
	var order []string
	start := clk.Now()
	largeDone := make(chan struct{})
	smallDone := make(chan struct{})

	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(largeDone)
			if waitErr := b.WaitN(childCtx, 600); waitErr != nil {
				return waitErr
			}
			orderMu.Lock()
			order = append(order, "large")
			orderMu.Unlock()
			return nil
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 1)

		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(smallDone)
			if waitErr := b.WaitN(childCtx, 200); waitErr != nil {
				return waitErr
			}
			orderMu.Lock()
			order = append(order, "small")
			orderMu.Unlock()
			return nil
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 2)

		clk.Advance(300 * time.Millisecond)
		if got := clk.SleeperCount(); got != 2 {
			t.Fatalf("sleepers at 300ms = %d, want 2 (small must not bypass large)", got)
		}
		assertNotDone(t, largeDone, "large at 300ms")
		assertNotDone(t, smallDone, "small at 300ms")

		clk.Advance(300 * time.Millisecond)
		<-largeDone
		if got := clk.SleeperCount(); got != 1 {
			t.Fatalf("sleepers at 600ms = %d, want 1 (small must still be waiting)", got)
		}
		assertNotDone(t, smallDone, "small at 600ms")

		clk.Advance(400 * time.Millisecond)
		<-smallDone
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait failed: %v", err)
	}
	if len(order) != 2 || order[0] != "large" || order[1] != "small" {
		t.Fatalf("completion order = %v, want [large small]", order)
	}
	if elapsed := clk.Now().Sub(start); elapsed != time.Second {
		t.Fatalf("elapsed = %v, want 1s", elapsed)
	}

	assertSimultaneousClockJumpHandoff(t)

	sleepSentinel := errors.New("clock sleep failed")
	failB, err := NewBucket(failingClock{now: start, err: sleepSentinel}, 100, 100)
	if err != nil {
		t.Fatalf("NewBucket(failingClock) failed: %v", err)
	}
	if err := failB.WaitN(context.Background(), 100); err != nil {
		t.Fatalf("drain failed: %v", err)
	}
	if err := failB.WaitN(context.Background(), 50); !errors.Is(err, sleepSentinel) {
		t.Fatalf("WaitN with failing clock = %v, want sleepSentinel", err)
	}
}

func TestBucketMultiChunkCancelRefundsBurstAndWakesSibling(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeClock()
	b, err := NewBucket(clk, 1000, 500)
	if err != nil {
		t.Fatalf("NewBucket failed: %v", err)
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	errA := make(chan error, 1)
	doneB := make(chan time.Duration, 1)
	start := clk.Now()

	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(context.Context) error {
			errA <- b.WaitN(ctxA, 1200)
			return nil
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 1)

		if goErr := n.Go(func(childCtx context.Context) error {
			if waitErr := b.WaitN(childCtx, 500); waitErr != nil {
				return waitErr
			}
			doneB <- clk.Now().Sub(start)
			return nil
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 2)

		cancelA()
		if gotErrA := <-errA; !errors.Is(gotErrA, context.Canceled) {
			t.Fatalf("waiter A error = %v, want context.Canceled", gotErrA)
		}
		if elapsedB := <-doneB; elapsedB != 0 {
			t.Fatalf("sibling B elapsed = %v, want 0 (refunded tokens must unblock B immediately)", elapsedB)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait failed: %v", err)
	}
}
