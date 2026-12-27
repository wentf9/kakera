package limiter

import (
	"context"
	"errors"
	"math"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"go.uber.org/goleak"
)

func TestChainEqualTiersNoDoubleStarvation(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeClock()
	globalB, err := NewBucket(clk, 1000, 500)
	if err != nil {
		t.Fatalf("NewBucket global failed: %v", err)
	}
	taskB, err := NewBucket(clk, 1000, 500)
	if err != nil {
		t.Fatalf("NewBucket task failed: %v", err)
	}
	domainB, err := NewBucket(clk, 2000, 500)
	if err != nil {
		t.Fatalf("NewBucket domain failed: %v", err)
	}

	chain, err := NewChain(globalB, taskB, domainB, globalB)
	if err != nil {
		t.Fatalf("NewChain failed: %v", err)
	}
	if chain.Len() != 3 {
		t.Fatalf("chain.Len() = %d, want 3", chain.Len())
	}

	start := clk.Now()
	done := make(chan struct{})
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(done)
			return chain.WaitN(childCtx, 5000)
		}); goErr != nil {
			return goErr
		}
		driveUntilClosed(t, clk, done)
		return nil
	})
	if err != nil {
		t.Fatalf("chain.WaitN(5000) failed: %v", err)
	}
	if elapsed := clk.Now().Sub(start); elapsed != 4500*time.Millisecond {
		t.Fatalf("chain elapsed = %v, want 4.5s", elapsed)
	}
}

func TestChainSlowTaskDoesNotStarveSiblingAndHotUncap(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeClock()
	globalB, err := NewBucket(clk, 10000, 10000)
	if err != nil {
		t.Fatalf("NewBucket global failed: %v", err)
	}
	slowTaskB, err := NewBucket(clk, 1000, 1000)
	if err != nil {
		t.Fatalf("NewBucket slowTask failed: %v", err)
	}
	fastTaskB, err := NewBucket(clk, 0, 0)
	if err != nil {
		t.Fatalf("NewBucket fastTask failed: %v", err)
	}

	slowChain, err := NewChain(globalB, slowTaskB)
	if err != nil {
		t.Fatalf("NewChain slow failed: %v", err)
	}
	fastChain, err := NewChain(globalB, fastTaskB)
	if err != nil {
		t.Fatalf("NewChain fast failed: %v", err)
	}

	start := clk.Now()
	slowDone := make(chan struct{})
	var fastElapsed time.Duration

	err = conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(slowDone)
			return slowChain.WaitN(childCtx, 3000)
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 1)

		if waitErr := fastChain.WaitN(ctx, 5000); waitErr != nil {
			return waitErr
		}
		fastElapsed = clk.Now().Sub(start)

		if setErr := slowTaskB.SetLimit(0); setErr != nil {
			return setErr
		}
		<-slowDone
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait failed: %v", err)
	}
	if fastElapsed != 0 {
		t.Fatalf("fast task elapsed = %v, want 0 (must not be starved by slow task)", fastElapsed)
	}
}

func TestChainCancelMidWait(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeClock()
	globalB, err := NewBucket(clk, 1000, 1000)
	if err != nil {
		t.Fatalf("NewBucket global failed: %v", err)
	}
	taskB, err := NewBucket(clk, 100, 1000)
	if err != nil {
		t.Fatalf("NewBucket task failed: %v", err)
	}
	if err := taskB.WaitN(context.Background(), 1000); err != nil {
		t.Fatalf("drain taskB failed: %v", err)
	}
	chain, err := NewChain(globalB, taskB)
	if err != nil {
		t.Fatalf("NewChain failed: %v", err)
	}

	start := clk.Now()
	waitCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	siblingDone := make(chan time.Duration, 1)

	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(context.Context) error {
			errCh <- chain.WaitN(waitCtx, 1000)
			return nil
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 1)

		if goErr := n.Go(func(childCtx context.Context) error {
			if waitErr := globalB.WaitN(childCtx, 1000); waitErr != nil {
				return waitErr
			}
			siblingDone <- clk.Now().Sub(start)
			return nil
		}); goErr != nil {
			return goErr
		}
		clk.WaitForSleepers(t, 2)

		cancel()
		if got := <-errCh; !errors.Is(got, context.Canceled) {
			t.Fatalf("chain.WaitN cancel error = %v, want context.Canceled", got)
		}
		if elapsed := <-siblingDone; elapsed != 0 {
			t.Fatalf("sibling on globalB elapsed = %v, want 0 (upstream tokens must be refunded)", elapsed)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait failed: %v", err)
	}
}

func TestEWMASteadyStateRampUpStallDecayAndReset(t *testing.T) {
	clk := newFakeClock()
	e := NewEWMA(clk, 2*time.Second)
	if !e.IsValid() {
		t.Fatal("EWMA must report IsValid() == true")
	}
	if got := e.Rate(); got != 0 {
		t.Fatalf("initial Rate() = %d, want 0", got)
	}

	prev := int64(0)
	for range 100 {
		clk.Advance(100 * time.Millisecond)
		e.Add(50)
		e.Add(50)
		cur := e.Rate()
		if cur < prev {
			t.Fatalf("rate dropped during initial ramp-up: prev=%d cur=%d", prev, cur)
		}
		prev = cur
	}
	const (
		stepInterval = 100 * time.Millisecond
		ewmaWindow   = 2 * time.Second
	)
	var firstRead int64
	t.Run("SteadyStateAndIdempotentRead", func(t *testing.T) {
		ratio := stepInterval.Seconds() / ewmaWindow.Seconds()
		expectedSteady := 1000.0 * ratio / (1 - math.Exp(-ratio))
		got := e.Rate()
		if math.Abs(float64(got)-expectedSteady) > 50 {
			t.Fatalf("steady Rate() = %d, want within 50 of %.1f", got, expectedSteady)
		}
		firstRead = got
		if secondRead := e.Rate(); secondRead != firstRead {
			t.Fatalf("second steady Rate() = %d, want %d", secondRead, firstRead)
		}
	})

	t.Run("StepRampUp", func(t *testing.T) {
		prev := firstRead
		for range 60 {
			clk.Advance(stepInterval)
			e.Add(500)
			cur := e.Rate()
			if cur < prev {
				t.Fatalf("rate dropped during step ramp-up: prev=%d cur=%d", prev, cur)
			}
			prev = cur
		}
		if prev < 4700 || prev > 5150 {
			t.Fatalf("ramped Rate() = %d, want in [4700, 5150]", prev)
		}
	})

	t.Run("StallDecay", func(t *testing.T) {
		beforeStall := e.Rate()
		clk.Advance(ewmaWindow)
		afterOneTau := e.Rate()
		wantOneTau := float64(beforeStall) * math.Exp(-1)
		if math.Abs(float64(afterOneTau)-wantOneTau) > 2 {
			t.Fatalf("after 1*window stall Rate() = %d, want ~%.1f", afterOneTau, wantOneTau)
		}

		clk.Advance(30 * time.Second)
		if got := e.Rate(); got != 0 {
			t.Fatalf("after long stall Rate() = %d, want 0", got)
		}
	})

	t.Run("Reset", func(t *testing.T) {
		e.Reset()
		if got := e.Rate(); got != 0 {
			t.Fatalf("after Reset Rate() = %d, want 0", got)
		}
		e.Add(0)
		e.Add(-50)
		if got := e.Rate(); got != 0 {
			t.Fatalf("after non-positive Adds Rate() = %d, want 0", got)
		}
	})
}

func TestEWMAPureObserverStallAfterSameTimestampAndClockRegression(t *testing.T) {
	clkWithRead := newFakeClock()
	eWithRead := NewEWMA(clkWithRead, time.Second)
	clkNoRead := newFakeClock()
	eNoRead := NewEWMA(clkNoRead, time.Second)

	clkWithRead.Advance(time.Second)
	clkNoRead.Advance(time.Second)

	if got := eWithRead.Rate(); got != 0 {
		t.Fatalf("pre-add Rate() = %d, want 0", got)
	}
	eWithRead.Add(500_000)
	eWithRead.Add(500_000)
	eNoRead.Add(500_000)
	eNoRead.Add(500_000)

	clkWithRead.Advance(10 * time.Second)
	clkNoRead.Advance(10 * time.Second)
	rWith := eWithRead.Rate()
	rNo := eNoRead.Rate()
	if rWith != rNo {
		t.Fatalf("read-observer effect detected: with-read=%d vs no-read=%d", rWith, rNo)
	}
	want10s := math.Round(1_000_000 * math.Exp(-10))
	if math.Abs(float64(rWith)-want10s) > 1 {
		t.Fatalf("rate after 10s stall = %d, want %.0f", rWith, want10s)
	}

	clkWithRead.Advance(90 * time.Second)
	if got := eWithRead.Rate(); got != 0 {
		t.Fatalf("rate after 100x window stall = %d, want 0", got)
	}

	clkBack := newFakeClock()
	eBack := NewEWMA(clkBack, time.Second)
	clkBack.Advance(10 * time.Second)
	eBack.Add(1000)
	baseTime := clkBack.Now()
	clkBack.SetTime(baseTime.Add(-5 * time.Second))
	eBack.Add(1_000_000)
	if got := eBack.Rate(); got != 1_001_000 {
		t.Fatalf("backward-clock Rate() = %d, want 1001000", got)
	}
	clkBack.SetTime(baseTime.Add(100 * time.Second))
	if got := eBack.Rate(); got != 0 {
		t.Fatalf("post-regression 100s stall Rate() = %d, want 0", got)
	}
}

func TestLimiterConcurrentRaceStressNoLeak(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeClock()
	globalB, err := NewBucket(clk, 5000, 1000)
	if err != nil {
		t.Fatalf("NewBucket global failed: %v", err)
	}
	taskB, err := NewBucket(clk, 2000, 500)
	if err != nil {
		t.Fatalf("NewBucket task failed: %v", err)
	}
	chain, err := NewChain(globalB, taskB)
	if err != nil {
		t.Fatalf("NewChain failed: %v", err)
	}
	meter := NewEWMA(clk, time.Second)

	const workers = 8
	const iters = 15
	var completed atomic.Int64
	workersDone := make(chan struct{})

	err = conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(driverCtx context.Context) error {
			return runStressClockAndHotUpdates(driverCtx, clk, globalB, taskB, meter, workersDone)
		}); goErr != nil {
			return goErr
		}
		return runStressWorkers(ctx, chain, meter, workers, iters, &completed, workersDone)
	})
	if err != nil {
		t.Fatalf("concurrent stress failed: %v", err)
	}
	if got := completed.Load(); got != workers*iters {
		t.Fatalf("completed = %d, want %d", got, workers*iters)
	}
}

func runStressWorkers(
	ctx context.Context,
	chain *Chain,
	meter *EWMA,
	workers, iters int,
	completed *atomic.Int64,
	workersDone chan<- struct{},
) error {
	defer close(workersDone)
	return conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		for i := range workers {
			amount := int64(250 + (i%4)*250)
			if goErr := n.Go(func(childCtx context.Context) error {
				for range iters {
					if err := chain.WaitN(childCtx, amount); err != nil {
						return err
					}
					meter.Add(amount)
					_ = meter.Rate()
					completed.Add(1)
				}
				return nil
			}); goErr != nil {
				return goErr
			}
		}
		return nil
	})
}

func runStressClockAndHotUpdates(
	ctx context.Context,
	clk *fakeClock,
	globalB, taskB *Bucket,
	meter *EWMA,
	workersDone <-chan struct{},
) error {
	limits := []int64{2000, 10000, 0, 4000, 1500}
	for step := 0; ; step++ {
		select {
		case <-workersDone:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if _, advanced := clk.AdvanceNext(); !advanced {
			clk.Advance(10 * time.Millisecond)
			runtime.Gosched()
		}
		if step%7 == 0 {
			if err := taskB.SetLimit(limits[(step/7)%len(limits)]); err != nil {
				return err
			}
			if err := globalB.SetBurst(500 + int64((step%3)*250)); err != nil {
				return err
			}
			_ = meter.Rate()
		}
		if step%29 == 0 {
			meter.Reset()
		}
	}
}
