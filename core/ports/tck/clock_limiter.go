package tck

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/ports"
)

var _ limiter.Clock = (ports.Clock)(nil)

type ClockFactory struct {
	NewClock func(t *testing.T) (clk ports.Clock, advance func(d time.Duration))
	Bubble   Bubble
}

func RunClockAndLimiterSuite(t *testing.T, factory ClockFactory) {
	t.Helper()
	if factory.NewClock == nil {
		t.Fatal("tck: ClockFactory.NewClock is required")
	}
	cases := []struct {
		name string
		fn   func(*testing.T, ClockFactory)
	}{
		{"NowAndSince", clockNowAndSince},
		{"SleepCompletesAndCancels", clockSleep},
		{"TimerFireStopReset", clockTimer},
		{"BucketHotSetLimit", clockBucketHotSetLimit},
		{"ChainCancelPreservesUpstream", clockChainCancelPreservesUpstream},
		{"EWMARateAndDecay", clockEWMARateAndDecay},
	}
	for _, c := range cases {
		runCase(t, factory.Bubble, c.name, func(t *testing.T) { c.fn(t, factory) })
	}
}

func makeClock(t *testing.T, f ClockFactory) (ports.Clock, func(time.Duration)) {
	t.Helper()
	clk, advance := f.NewClock(t)
	if clk == nil {
		t.Fatal("tck: ClockFactory.NewClock returned nil clock")
	}
	return clk, advance
}

func clockPacer(advance func(time.Duration), step time.Duration) Pacer {
	if advance == nil {
		return Pacer{Budget: 5 * time.Second}
	}
	return Pacer{
		Tick:   func() { advance(step) },
		Budget: 5 * time.Second,
	}
}

func clockNowAndSince(t *testing.T, f ClockFactory) {
	clk, advance := makeClock(t, f)
	t0 := clk.Now()
	if t0.IsZero() {
		t.Error("tck: Clock.Now() must not return zero time")
	}
	if d := clk.Since(t0); d < 0 {
		t.Errorf("tck: Clock.Since(t0) = %v, want >= 0", d)
	}
	if advance != nil {
		advance(40 * time.Millisecond)
		t1 := clk.Now()
		if t1.Before(t0) {
			t.Errorf("tck: Clock.Now() regressed after advance: %v < %v", t1, t0)
		}
		if got := clk.Since(t0); got < 40*time.Millisecond {
			t.Errorf("tck: Clock.Since(t0) = %v after 40ms advance, want >= 40ms", got)
		}
		return
	}
	if err := clk.Sleep(context.Background(), 10*time.Millisecond); err != nil {
		t.Fatalf("tck: Clock.Sleep(10ms): %v", err)
	}
	t1 := clk.Now()
	if t1.Before(t0) || clk.Since(t0) < 0 {
		t.Errorf("tck: Clock.Now()/Since() regressed: t0=%v t1=%v since=%v", t0, t1, clk.Since(t0))
	}
}

func clockSleep(t *testing.T, f ClockFactory) {
	clk, advance := makeClock(t, f)

	for _, d := range []time.Duration{0, -10 * time.Millisecond} {
		if err := clk.Sleep(context.Background(), d); err != nil {
			t.Errorf("tck: Clock.Sleep(%v) = %v, want nil", d, err)
		}
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := clk.Sleep(canceled, 10*time.Second); !errors.Is(err, context.Canceled) {
		t.Errorf("tck: Clock.Sleep(pre-canceled) = %v, want context.Canceled", err)
	}

	dur := 12 * time.Millisecond
	if advance != nil {
		dur = 60 * time.Millisecond
	}
	start := clk.Now()
	done := make(chan struct{})
	err := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(done)
			return clk.Sleep(childCtx, dur)
		}); goErr != nil {
			return goErr
		}
		await(t, clockPacer(advance, 5*time.Millisecond), done, "Clock.Sleep completion")
		return nil
	})
	if err != nil {
		t.Fatalf("tck: Clock.Sleep(%v) failed: %v", dur, err)
	}
	if advance != nil && clk.Since(start) < dur {
		t.Errorf("tck: Clock.Sleep(%v) woke early after %v", dur, clk.Since(start))
	}

	midCtx, midCancel := context.WithCancel(context.Background())
	defer midCancel()
	entered := make(chan struct{})
	midDone := make(chan struct{})
	var midErr error
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(_ context.Context) error {
			defer close(midDone)
			close(entered)
			midErr = clk.Sleep(midCtx, 30*time.Second)
			return nil
		}); goErr != nil {
			return goErr
		}
		<-entered
		yieldToSleeper(clk, advance)
		midCancel()
		await(t, Pacer{Budget: 5 * time.Second}, midDone, "Clock.Sleep mid-sleep cancel")
		return nil
	})
	if err != nil {
		t.Fatalf("tck: mid-sleep cancel nursery: %v", err)
	}
	if !errors.Is(midErr, context.Canceled) {
		t.Errorf("tck: Clock.Sleep mid-sleep cancel = %v, want context.Canceled", midErr)
	}
}

func clockTimer(t *testing.T, f ClockFactory) {
	clk, advance := makeClock(t, f)
	shortDur := 12 * time.Millisecond
	if advance != nil {
		shortDur = 40 * time.Millisecond
	}

	start := clk.Now()
	tm := clk.NewTimer(shortDur)
	if tm == nil {
		t.Fatal("tck: Clock.NewTimer returned nil")
	}
	defer tm.Stop()
	firedAt := waitTimerFire(t, tm, advance, 5*time.Millisecond, "initial timer fire")
	if firedAt.Before(start) {
		t.Errorf("tck: Timer fired at %v before start %v", firedAt, start)
	}
	if tm.Stop() {
		t.Error("tck: Timer.Stop() after firing must return false")
	}

	stopDur := 25 * time.Millisecond
	if advance != nil {
		stopDur = 50 * time.Millisecond
	}
	tmStop := clk.NewTimer(stopDur)
	if !tmStop.Stop() {
		t.Error("tck: Timer.Stop() on unfired timer must return true")
	}
	if tmStop.Stop() {
		t.Error("tck: second Timer.Stop() must return false")
	}
	if advance != nil {
		advance(3 * stopDur)
	} else {
		if err := clk.Sleep(context.Background(), stopDur+15*time.Millisecond); err != nil {
			t.Fatalf("tck: Clock.Sleep after Stop: %v", err)
		}
	}
	select {
	case ts := <-tmStop.C():
		t.Errorf("tck: stopped timer unexpectedly fired at %v", ts)
	default:
	}

	tmStop.Reset(shortDur)
	waitTimerFire(t, tmStop, advance, 5*time.Millisecond, "reset stopped timer")

	tmActive := clk.NewTimer(30 * time.Second)
	defer tmActive.Stop()
	if !tmActive.Reset(shortDur) {
		t.Error("tck: Reset on active unfired timer must return true")
	}
	waitTimerFire(t, tmActive, advance, 5*time.Millisecond, "reset active timer")
}

func waitTimerFire(t *testing.T, tm ports.Timer, advance func(time.Duration), step time.Duration, what string) time.Time {
	t.Helper()
	var fired time.Time
	done := make(chan struct{})
	err := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(done)
			select {
			case ts := <-tm.C():
				fired = ts
				return nil
			case <-childCtx.Done():
				return childCtx.Err()
			}
		}); goErr != nil {
			return goErr
		}
		await(t, clockPacer(advance, step), done, what)
		return nil
	})
	if err != nil {
		t.Fatalf("tck: waiting for %s: %v", what, err)
	}
	return fired
}

func clockBucketHotSetLimit(t *testing.T, f ClockFactory) {
	clk, advance := makeClock(t, f)

	bucket, err := limiter.NewBucket(clk, 100, 100)
	if err != nil {
		t.Fatalf("tck: limiter.NewBucket: %v", err)
	}
	if err := bucket.WaitN(context.Background(), 100); err != nil {
		t.Fatalf("tck: initial burst WaitN(100): %v", err)
	}

	entered := make(chan struct{})
	doneUnlimited := make(chan struct{})
	err = conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(doneUnlimited)
			close(entered)
			return bucket.WaitN(childCtx, 100)
		}); goErr != nil {
			return goErr
		}
		<-entered
		yieldToSleeper(clk, advance)
		if setErr := bucket.SetLimit(0); setErr != nil {
			return setErr
		}
		await(t, Pacer{Budget: 5 * time.Second}, doneUnlimited, "Bucket.SetLimit(0) wakeup")
		return nil
	})
	if err != nil {
		t.Fatalf("tck: Bucket hot SetLimit(0) failed: %v", err)
	}

	if err := bucket.SetLimit(100); err != nil {
		t.Fatalf("tck: SetLimit(100): %v", err)
	}
	if err := bucket.WaitN(context.Background(), 100); err != nil {
		t.Fatalf("tck: drain burst after SetLimit(100): %v", err)
	}
	enteredFast := make(chan struct{})
	doneFast := make(chan struct{})
	err = conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(childCtx context.Context) error {
			defer close(doneFast)
			close(enteredFast)
			return bucket.WaitN(childCtx, 100)
		}); goErr != nil {
			return goErr
		}
		<-enteredFast
		yieldToSleeper(clk, advance)
		if setErr := bucket.SetLimit(100_000); setErr != nil {
			return setErr
		}
		await(t, clockPacer(advance, time.Millisecond), doneFast, "Bucket.SetLimit(fast) wakeup")
		return nil
	})
	if err != nil {
		t.Fatalf("tck: Bucket hot SetLimit(fast) failed: %v", err)
	}
}

func clockChainCancelPreservesUpstream(t *testing.T, f ClockFactory) {
	clk, advance := makeClock(t, f)

	upstream, err := limiter.NewBucket(clk, 100, 1000)
	if err != nil {
		t.Fatalf("tck: NewBucket(upstream): %v", err)
	}
	downstream, err := limiter.NewBucket(clk, 10, 100)
	if err != nil {
		t.Fatalf("tck: NewBucket(downstream): %v", err)
	}
	if err := downstream.WaitN(context.Background(), 100); err != nil {
		t.Fatalf("tck: drain downstream burst: %v", err)
	}
	chain, err := limiter.NewChain(upstream, downstream)
	if err != nil {
		t.Fatalf("tck: NewChain: %v", err)
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	done := make(chan struct{})
	var waitErr error
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(_ context.Context) error {
			defer close(done)
			close(entered)
			waitErr = chain.WaitN(cancelCtx, 100)
			return nil
		}); goErr != nil {
			return goErr
		}
		<-entered
		yieldToSleeper(clk, advance)
		cancel()
		await(t, Pacer{Budget: 5 * time.Second}, done, "Chain.WaitN cancel")
		return nil
	})
	if err != nil {
		t.Fatalf("tck: Chain.WaitN cancel nursery: %v", err)
	}
	if !errors.Is(waitErr, context.Canceled) {
		t.Fatalf("tck: Chain.WaitN canceled = %v, want context.Canceled", waitErr)
	}

	checkCtx, checkCancel := context.WithCancel(context.Background())
	defer checkCancel()
	upDone := make(chan struct{})
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(_ context.Context) error {
			defer close(upDone)
			return upstream.WaitN(checkCtx, 1000)
		}); goErr != nil {
			return goErr
		}
		await(t, Pacer{Budget: 250 * time.Millisecond}, upDone, "upstream preserved 1000B burst")
		return nil
	})
	if err != nil {
		t.Fatalf("tck: upstream tokens were not preserved after Chain.WaitN cancel: %v", err)
	}
}

func clockEWMARateAndDecay(t *testing.T, f ClockFactory) {
	clk, advance := makeClock(t, f)
	window := 25 * time.Millisecond
	if advance != nil {
		window = time.Second
	}
	ewma := limiter.NewEWMA(clk, window)
	if !ewma.IsValid() {
		t.Fatal("tck: limiter.NewEWMA returned invalid EWMA")
	}
	if r := ewma.Rate(); r != 0 {
		t.Errorf("tck: initial EWMA.Rate() = %d, want 0", r)
	}

	ewma.Add(10_000)
	r1 := ewma.Rate()
	if r1 <= 0 {
		t.Fatalf("tck: EWMA.Rate() after Add(10000) = %d, want > 0", r1)
	}
	if advance != nil {
		if r2 := ewma.Rate(); r2 != r1 {
			t.Errorf("tck: EWMA.Rate() observer effect: %d then %d", r1, r2)
		}
		advance(window)
	} else {
		if err := clk.Sleep(context.Background(), window); err != nil {
			t.Fatalf("tck: Clock.Sleep(window): %v", err)
		}
	}

	rDecayed := ewma.Rate()
	if rDecayed >= r1 {
		t.Errorf("tck: EWMA.Rate() did not decay after 1 window: before=%d after=%d", r1, rDecayed)
	}
	if advance != nil {
		advance(100 * window)
		if rZero := ewma.Rate(); rZero != 0 {
			t.Errorf("tck: EWMA.Rate() after 100 idle windows = %d, want 0", rZero)
		}
	}

	ewma.Add(5_000)
	ewma.Reset()
	if r := ewma.Rate(); r != 0 {
		t.Errorf("tck: EWMA.Rate() after Reset() = %d, want 0", r)
	}
}

// yieldToSleeper avoids time.Sleep (forbidden in production packages by kakeravet/codebudget) while letting a sibling park in clk.Sleep.
func yieldToSleeper(clk ports.Clock, advance func(time.Duration)) {
	if advance != nil {
		for range 32 {
			runtime.Gosched()
		}
		advance(time.Millisecond)
		for range 32 {
			runtime.Gosched()
		}
		return
	}
	_ = clk.Sleep(context.Background(), 5*time.Millisecond)
}
