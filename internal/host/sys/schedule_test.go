package sys_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "time/tzdata"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type fakeScheduleClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*fakeScheduleTimer
	created atomic.Int64
	active  atomic.Int64
}

type fakeScheduleTimer struct {
	clk      *fakeScheduleClock
	deadline time.Time
	ch       chan time.Time
	armed    bool
}

func newFakeScheduleClock(start time.Time) *fakeScheduleClock {
	return &fakeScheduleClock{now: start}
}

func (c *fakeScheduleClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeScheduleClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

func (c *fakeScheduleClock) NewTimer(d time.Duration) ports.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	tm := &fakeScheduleTimer{
		clk:      c,
		deadline: c.now.Add(d),
		ch:       make(chan time.Time, 1),
		armed:    true,
	}
	c.created.Add(1)
	c.active.Add(1)
	if !tm.deadline.After(c.now) {
		tm.armed = false
		c.active.Add(-1)
		tm.ch <- c.now
	}
	c.timers = append(c.timers, tm)
	return tm
}

func (c *fakeScheduleClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	tm := c.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *fakeScheduleClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for _, tm := range c.timers {
		if tm.armed && !tm.deadline.After(c.now) {
			tm.armed = false
			c.active.Add(-1)
			select {
			case tm.ch <- c.now:
			default:
			}
		}
	}
}

func (t *fakeScheduleTimer) C() <-chan time.Time { return t.ch }

func (t *fakeScheduleTimer) Stop() bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	if !t.armed {
		return false
	}
	t.armed = false
	t.clk.active.Add(-1)
	return true
}

func (t *fakeScheduleTimer) Reset(d time.Duration) bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	wasArmed := t.armed
	select {
	case <-t.ch:
	default:
	}
	t.deadline = t.clk.now.Add(d)
	if !t.deadline.After(t.clk.now) {
		if wasArmed {
			t.armed = false
			t.clk.active.Add(-1)
		}
		t.ch <- t.clk.now
		return wasArmed
	}
	if !wasArmed {
		t.armed = true
		t.clk.active.Add(1)
	}
	return wasArmed
}

func mustRate(t *testing.T, raw string) option.ByteRate {
	t.Helper()
	r, err := option.ParseByteRate(raw)
	if err != nil {
		t.Fatalf("ParseByteRate(%q): %v", raw, err)
	}
	return r
}

func waitRateEvent(t *testing.T, ch <-chan option.ByteRate) option.ByteRate {
	t.Helper()
	tm := time.NewTimer(2 * time.Second)
	defer tm.Stop()
	select {
	case v := <-ch:
		return v
	case <-tm.C:
		t.Fatal("timed out waiting for scheduled rate change")
		return option.UnlimitedByteRate()
	}
}

func TestRateScheduleController_DaytimeThrottleToOvernightUnlimitedWrap(t *testing.T) {
	defer goleak.VerifyNone(t)

	start := time.Date(2026, time.June, 1, 10, 0, 0, 0, time.UTC)
	clk := newFakeScheduleClock(start)

	dayRate := mustRate(t, "5M")
	defaultRate := mustRate(t, "10M")
	unlimited := option.UnlimitedByteRate()

	changes := make(chan option.ByteRate, 16)
	ctrl, err := sys.NewRateScheduleController(sys.RateScheduleConfig{
		Clock: clk,
		Windows: []sys.RateScheduleWindow{
			{
				StartMinute: 9 * 60,
				EndMinute:   18 * 60,
				Limit:       dayRate,
			},
			{
				StartMinute: 23 * 60,
				EndMinute:   7 * 60,
				Limit:       unlimited,
			},
		},
		DefaultLimit: defaultRate,
		OnChange: func(_ context.Context, limit option.ByteRate) error {
			changes <- limit
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewRateScheduleController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	ctx := context.Background()
	if err := ctrl.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if got := waitRateEvent(t, changes); !got.Equal(dayRate) {
		t.Fatalf("initial limit at 10:00 = %v, want %v", got, dayRate)
	}
	if cur, ok := ctrl.CurrentLimit(); !ok || !cur.Equal(dayRate) {
		t.Fatalf("CurrentLimit = (%v, %v), want (%v, true)", cur, ok, dayRate)
	}

	clk.Advance(7*time.Hour + 59*time.Minute)
	select {
	case unexpected := <-changes:
		t.Fatalf("unexpected transition at 17:59: %v", unexpected)
	default:
	}

	clk.Advance(1 * time.Minute)
	if got := waitRateEvent(t, changes); !got.Equal(defaultRate) {
		t.Fatalf("limit at 18:00 = %v, want %v", got, defaultRate)
	}

	clk.Advance(5 * time.Hour)
	if got := waitRateEvent(t, changes); !got.IsUnlimited() {
		t.Fatalf("limit at 23:00 = %v, want unlimited (0)", got)
	}

	clk.Advance(3 * time.Hour)
	if got := ctrl.Evaluate(clk.Now()); !got.IsUnlimited() {
		t.Fatalf("Evaluate at Tue 02:00 = %v, want unlimited", got)
	}

	clk.Advance(5 * time.Hour)
	if got := waitRateEvent(t, changes); !got.Equal(defaultRate) {
		t.Fatalf("limit at Tue 07:00 = %v, want %v", got, defaultRate)
	}

	clk.Advance(2 * time.Hour)
	if got := waitRateEvent(t, changes); !got.Equal(dayRate) {
		t.Fatalf("limit at Tue 09:00 = %v, want %v", got, dayRate)
	}

	if created := clk.created.Load(); created != 1 {
		t.Errorf("timer creations = %d, want 1 (single Reset-reused timer)", created)
	}

	if err := ctrl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if active := clk.active.Load(); active != 0 {
		t.Errorf("active timers after Close = %d, want 0", active)
	}
}

func TestRateScheduleController_WeekdayFilterAndOvernightWeekdayCarryover(t *testing.T) {
	defer goleak.VerifyNone(t)

	start := time.Date(2026, time.June, 5, 22, 0, 0, 0, time.UTC)
	clk := newFakeScheduleClock(start)

	friNightRate := mustRate(t, "50M")
	weekdayThrottle := mustRate(t, "2M")
	defaultRate := mustRate(t, "10M")

	changes := make(chan option.ByteRate, 16)
	ctrl, err := sys.NewRateScheduleController(sys.RateScheduleConfig{
		Clock: clk,
		Windows: []sys.RateScheduleWindow{
			{
				Days:        []time.Weekday{time.Friday},
				StartMinute: 23 * 60,
				EndMinute:   6 * 60,
				Limit:       friNightRate,
			},
			{
				Days:        []time.Weekday{time.Monday},
				StartMinute: 9 * 60,
				EndMinute:   17 * 60,
				Limit:       weekdayThrottle,
			},
		},
		DefaultLimit: defaultRate,
		OnChange: func(_ context.Context, limit option.ByteRate) error {
			changes <- limit
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewRateScheduleController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got := waitRateEvent(t, changes); !got.Equal(defaultRate) {
		t.Fatalf("Fri 22:00 = %v, want %v", got, defaultRate)
	}

	clk.Advance(1 * time.Hour)
	if got := waitRateEvent(t, changes); !got.Equal(friNightRate) {
		t.Fatalf("Fri 23:00 = %v, want %v", got, friNightRate)
	}

	if got := ctrl.Evaluate(time.Date(2026, time.June, 6, 5, 59, 0, 0, time.UTC)); !got.Equal(friNightRate) {
		t.Fatalf("Sat 05:59 = %v, want %v", got, friNightRate)
	}
	if got := ctrl.Evaluate(time.Date(2026, time.June, 6, 23, 30, 0, 0, time.UTC)); !got.Equal(defaultRate) {
		t.Fatalf("Sat 23:30 = %v, want %v", got, defaultRate)
	}

	clk.Advance(7 * time.Hour)
	if got := waitRateEvent(t, changes); !got.Equal(defaultRate) {
		t.Fatalf("Sat 06:00 = %v, want %v", got, defaultRate)
	}

	clk.Advance(51 * time.Hour)
	if got := waitRateEvent(t, changes); !got.Equal(weekdayThrottle) {
		t.Fatalf("Mon 09:00 = %v, want %v", got, weekdayThrottle)
	}
}

func TestRateScheduleController_ImmediateStartCloseAndCallbackErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	clk := newFakeScheduleClock(time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC))
	slow := mustRate(t, "1M")
	fast := mustRate(t, "20M")

	var emptyApplied atomic.Int64
	emptyCtrl, err := sys.NewRateScheduleController(sys.RateScheduleConfig{
		Clock:        clk,
		DefaultLimit: fast,
		OnChange: func(_ context.Context, limit option.ByteRate) error {
			emptyApplied.Store(limit.BytesPerSec())
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewRateScheduleController(empty): %v", err)
	}
	if err := emptyCtrl.Start(context.Background()); err != nil {
		t.Fatalf("emptyCtrl.Start: %v", err)
	}
	if emptyApplied.Load() != fast.BytesPerSec() {
		t.Fatalf("emptyApplied = %d, want %d", emptyApplied.Load(), fast.BytesPerSec())
	}
	if clk.created.Load() != 0 {
		t.Errorf("empty schedule created %d timers, want 0", clk.created.Load())
	}
	if err := emptyCtrl.Start(context.Background()); !errors.Is(err, sys.ErrSchedulerStarted) {
		t.Errorf("double Start err = %v, want ErrSchedulerStarted", err)
	}
	if err := emptyCtrl.Close(); err != nil {
		t.Fatalf("emptyCtrl.Close: %v", err)
	}
	if err := emptyCtrl.Close(); err != nil {
		t.Fatalf("second emptyCtrl.Close: %v", err)
	}

	var calls atomic.Int32
	doneCh := make(chan option.ByteRate, 4)
	errCtrl, err := sys.NewRateScheduleController(sys.RateScheduleConfig{
		Clock: clk,
		Windows: []sys.RateScheduleWindow{
			{StartMinute: 12 * 60, EndMinute: 13 * 60, Limit: slow},
			{StartMinute: 13 * 60, EndMinute: 14 * 60, Limit: fast},
		},
		DefaultLimit: option.UnlimitedByteRate(),
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnChange: func(_ context.Context, limit option.ByteRate) error {
			n := calls.Add(1)
			doneCh <- limit
			if n == 2 {
				return errors.New("transient limiter update failure")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewRateScheduleController(errCtrl): %v", err)
	}
	defer func() { _ = errCtrl.Close() }()

	if err := errCtrl.Start(context.Background()); err != nil {
		t.Fatalf("errCtrl.Start: %v", err)
	}
	_ = waitRateEvent(t, doneCh)
	clk.Advance(1 * time.Hour)
	if got := waitRateEvent(t, doneCh); !got.Equal(fast) {
		t.Fatalf("13:00 = %v, want %v", got, fast)
	}
	clk.Advance(1 * time.Hour)
	if got := waitRateEvent(t, doneCh); !got.IsUnlimited() {
		t.Fatalf("14:00 = %v, want unlimited", got)
	}
}

func TestRateScheduleController_FailClosedValidationAndZeroValue(t *testing.T) {
	defer goleak.VerifyNone(t)

	clk := newFakeScheduleClock(time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC))
	noop := func(context.Context, option.ByteRate) error { return nil }

	if _, err := sys.NewRateScheduleController(sys.RateScheduleConfig{OnChange: noop}); !errors.Is(err, sys.ErrInvalidSchedule) {
		t.Errorf("nil Clock err = %v, want ErrInvalidSchedule", err)
	}
	if _, err := sys.NewRateScheduleController(sys.RateScheduleConfig{Clock: clk}); !errors.Is(err, sys.ErrInvalidSchedule) {
		t.Errorf("nil OnChange err = %v, want ErrInvalidSchedule", err)
	}

	badWindows := []sys.RateScheduleWindow{
		{StartMinute: -1, EndMinute: 60},
		{StartMinute: 1440, EndMinute: 60},
		{StartMinute: 0, EndMinute: -1},
		{StartMinute: 0, EndMinute: 1441},
		{StartMinute: 600, EndMinute: 600},
		{Days: []time.Weekday{time.Weekday(7)}, StartMinute: 0, EndMinute: 60},
		{Days: []time.Weekday{time.Weekday(-1)}, StartMinute: 0, EndMinute: 60},
	}
	for _, w := range badWindows {
		if err := w.Validate(); !errors.Is(err, sys.ErrInvalidSchedule) {
			t.Errorf("Validate(%+v) err = %v, want ErrInvalidSchedule", w, err)
		}
		if w.Matches(clk.Now()) {
			t.Errorf("invalid window %+v matched", w)
		}
		if _, err := sys.NewRateScheduleController(sys.RateScheduleConfig{
			Clock:    clk,
			Windows:  []sys.RateScheduleWindow{w},
			OnChange: noop,
		}); !errors.Is(err, sys.ErrInvalidSchedule) {
			t.Errorf("NewRateScheduleController(%+v) err = %v, want ErrInvalidSchedule", w, err)
		}
	}

	var zeroCtrl sys.RateScheduleController
	if zeroCtrl.IsValid() {
		t.Error("zero RateScheduleController.IsValid() = true")
	}
	if _, ok := zeroCtrl.CurrentLimit(); ok {
		t.Error("zero RateScheduleController.CurrentLimit() ok = true")
	}
	if err := zeroCtrl.Start(context.Background()); !errors.Is(err, sys.ErrSchedulerClosed) {
		t.Errorf("zero Start err = %v, want ErrSchedulerClosed", err)
	}
	if err := zeroCtrl.Close(); err != nil {
		t.Errorf("zero Close err = %v", err)
	}

	boom := errors.New("initial boom")
	failCtrl, err := sys.NewRateScheduleController(sys.RateScheduleConfig{
		Clock: clk,
		OnChange: func(context.Context, option.ByteRate) error {
			return boom
		},
	})
	if err != nil {
		t.Fatalf("NewRateScheduleController(failCtrl): %v", err)
	}
	if err := failCtrl.Start(context.Background()); !errors.Is(err, boom) {
		t.Errorf("Start with failing OnChange err = %v, want boom", err)
	}
	if err := failCtrl.Close(); err != nil {
		t.Errorf("failCtrl.Close: %v", err)
	}
}

type timedRateEvent struct {
	at    time.Time
	limit option.ByteRate
}

func waitTimedRateEvent(t *testing.T, ch <-chan timedRateEvent) timedRateEvent {
	t.Helper()
	tm := time.NewTimer(2 * time.Second)
	defer tm.Stop()
	select {
	case ev := <-ch:
		return ev
	case <-tm.C:
		t.Fatal("timed out waiting for scheduled timed rate change")
		return timedRateEvent{}
	}
}

func TestRateScheduleController_DSTSpringForwardGapAndFallBackRepeatedHour(t *testing.T) {
	defer goleak.VerifyNone(t)

	nyLoc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation(America/New_York): %v", err)
	}

	t.Run("spring-forward-gap-entry-at-0300-jump", func(t *testing.T) {
		assertDSTSpringForwardGapEntry(t, nyLoc)
	})
	t.Run("spring-forward-gap-end-and-skipped-window", func(t *testing.T) {
		assertDSTSpringForwardGapEndAndSkippedWindow(t, nyLoc)
	})
	t.Run("fall-back-repeated-hour-reversion-and-second-exit", func(t *testing.T) {
		assertDSTFallBackRepeatedHourReversion(t, nyLoc)
	})
}

func assertDSTSpringForwardGapEntry(t *testing.T, nyLoc *time.Location) {
	t.Helper()
	slow := mustRate(t, "2M")
	fast := mustRate(t, "20M")

	clk := newFakeScheduleClock(time.Date(2026, time.March, 8, 1, 0, 0, 0, nyLoc))
	events := make(chan timedRateEvent, 8)
	ctrl, err := sys.NewRateScheduleController(sys.RateScheduleConfig{
		Clock: clk,
		Windows: []sys.RateScheduleWindow{
			{StartMinute: 2*60 + 30, EndMinute: 6 * 60, Limit: slow},
		},
		DefaultLimit: fast,
		OnChange: func(_ context.Context, limit option.ByteRate) error {
			events <- timedRateEvent{at: clk.Now(), limit: limit}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewRateScheduleController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if ev := waitTimedRateEvent(t, events); !ev.limit.Equal(fast) {
		t.Fatalf("initial at 01:00 EST = %v, want %v", ev.limit, fast)
	}

	clk.Advance(59*time.Minute + 59*time.Second)
	select {
	case unexpected := <-events:
		t.Fatalf("unexpected transition before DST jump: %+v", unexpected)
	default:
	}

	clk.Advance(1 * time.Second)
	ev := waitTimedRateEvent(t, events)
	if !ev.limit.Equal(slow) || ev.at.Hour() != 3 || ev.at.Minute() != 0 {
		t.Fatalf("spring-forward activation = (%v at %v), want (%v at 03:00 EDT)", ev.limit, ev.at, slow)
	}

	clk.Advance(3 * time.Hour)
	ev = waitTimedRateEvent(t, events)
	if !ev.limit.Equal(fast) || ev.at.Hour() != 6 || ev.at.Minute() != 0 {
		t.Fatalf("spring-forward end = (%v at %v), want (%v at 06:00 EDT)", ev.limit, ev.at, fast)
	}
}

func assertDSTSpringForwardGapEndAndSkippedWindow(t *testing.T, nyLoc *time.Location) {
	t.Helper()
	slow := mustRate(t, "2M")
	fast := mustRate(t, "20M")

	clk := newFakeScheduleClock(time.Date(2026, time.March, 8, 1, 0, 0, 0, nyLoc))
	changes := make(chan option.ByteRate, 8)
	ctrl, err := sys.NewRateScheduleController(sys.RateScheduleConfig{
		Clock: clk,
		Windows: []sys.RateScheduleWindow{
			{StartMinute: 1 * 60, EndMinute: 2*60 + 30, Limit: slow},
			{StartMinute: 2*60 + 15, EndMinute: 2*60 + 45, Limit: mustRate(t, "5M")},
		},
		DefaultLimit: fast,
		OnChange: func(_ context.Context, limit option.ByteRate) error {
			changes <- limit
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewRateScheduleController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got := waitRateEvent(t, changes); !got.Equal(slow) {
		t.Fatalf("01:00 EST = %v, want %v", got, slow)
	}
	clk.Advance(1 * time.Hour)
	if got := waitRateEvent(t, changes); !got.Equal(fast) {
		t.Fatalf("03:00 EDT = %v, want %v", got, fast)
	}
}

func assertDSTFallBackRepeatedHourReversion(t *testing.T, nyLoc *time.Location) {
	t.Helper()
	slow := mustRate(t, "2M")
	fast := mustRate(t, "20M")

	clk := newFakeScheduleClock(time.Date(2026, time.November, 1, 0, 0, 0, 0, nyLoc))
	events := make(chan timedRateEvent, 16)
	ctrl, err := sys.NewRateScheduleController(sys.RateScheduleConfig{
		Clock: clk,
		Windows: []sys.RateScheduleWindow{
			{StartMinute: 30, EndMinute: 90, Limit: slow},
		},
		DefaultLimit: fast,
		OnChange: func(_ context.Context, limit option.ByteRate) error {
			events <- timedRateEvent{at: clk.Now(), limit: limit}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewRateScheduleController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if ev := waitTimedRateEvent(t, events); !ev.limit.Equal(fast) {
		t.Fatalf("00:00 EDT = %v, want %v", ev.limit, fast)
	}

	steps := []struct {
		label    string
		advance  time.Duration
		wantRate option.ByteRate
		wantHour int
		wantMin  int
		wantZone string
	}{
		{"00:30 EDT enter", 30 * time.Minute, slow, 0, 30, "EDT"},
		{"01:30 EDT first exit", 1 * time.Hour, fast, 1, 30, "EDT"},
		{"01:00 EST fall-back reversion", 30 * time.Minute, slow, 1, 0, "EST"},
		{"01:30 EST second exit", 30 * time.Minute, fast, 1, 30, "EST"},
	}
	for _, st := range steps {
		clk.Advance(st.advance)
		ev := waitTimedRateEvent(t, events)
		zoneName, _ := ev.at.Zone()
		if !ev.limit.Equal(st.wantRate) || ev.at.Hour() != st.wantHour || ev.at.Minute() != st.wantMin || zoneName != st.wantZone {
			t.Fatalf("%s = (%v at %v %s), want (%v at %02d:%02d %s)",
				st.label, ev.limit, ev.at, zoneName, st.wantRate, st.wantHour, st.wantMin, st.wantZone)
		}
	}
}

type retryAttemptEvent struct {
	limit      option.ByteRate
	prevCurBps int64
	errReturn  bool
}

func waitRetryAttempt(t *testing.T, ch <-chan retryAttemptEvent) retryAttemptEvent {
	t.Helper()
	tm := time.NewTimer(2 * time.Second)
	defer tm.Stop()
	select {
	case ev := <-ch:
		return ev
	case <-tm.C:
		t.Fatal("timed out waiting for scheduled retry attempt")
		return retryAttemptEvent{}
	}
}

func TestRateScheduleController_OnChangeErrorDoesNotCommitStateAndRetries(t *testing.T) {
	defer goleak.VerifyNone(t)

	clk := newFakeScheduleClock(time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC))
	slow := mustRate(t, "1M")
	fast := mustRate(t, "20M")
	unlimited := option.UnlimitedByteRate()

	attempts := make(chan retryAttemptEvent, 8)
	var callNum atomic.Int32
	var ctrl *sys.RateScheduleController
	var err error
	ctrl, err = sys.NewRateScheduleController(sys.RateScheduleConfig{
		Clock: clk,
		Windows: []sys.RateScheduleWindow{
			{StartMinute: 12 * 60, EndMinute: 13 * 60, Limit: slow},
			{StartMinute: 13 * 60, EndMinute: 14 * 60, Limit: fast},
			{StartMinute: 14 * 60, EndMinute: 15 * 60, Limit: fast},
		},
		DefaultLimit: unlimited,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		OnChange: func(_ context.Context, limit option.ByteRate) error {
			n := callNum.Add(1)
			var prevBps int64 = -1
			if ctrl != nil {
				if cur, ok := ctrl.CurrentLimit(); ok {
					prevBps = cur.BytesPerSec()
				}
			}
			fail := n == 2
			attempts <- retryAttemptEvent{limit: limit, prevCurBps: prevBps, errReturn: fail}
			if fail {
				return errors.New("transient limiter update failure")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewRateScheduleController: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if ev := waitRetryAttempt(t, attempts); !ev.limit.Equal(slow) || ev.errReturn {
		t.Fatalf("initial attempt = %+v, want slow success", ev)
	}

	clk.Advance(1 * time.Hour)
	if ev := waitRetryAttempt(t, attempts); !ev.limit.Equal(fast) || !ev.errReturn {
		t.Fatalf("13:00 attempt = %+v, want fast error", ev)
	}

	clk.Advance(1 * time.Hour)
	ev14 := waitRetryAttempt(t, attempts)
	if !ev14.limit.Equal(fast) || ev14.errReturn || ev14.prevCurBps != slow.BytesPerSec() {
		t.Fatalf("14:00 retry = %+v, want (fast success, prevCurBps=%d)", ev14, slow.BytesPerSec())
	}

	clk.Advance(1 * time.Hour)
	ev15 := waitRetryAttempt(t, attempts)
	if !ev15.limit.IsUnlimited() || ev15.errReturn || ev15.prevCurBps != fast.BytesPerSec() {
		t.Fatalf("15:00 transition = %+v, want (unlimited success, prevCurBps=%d)", ev15, fast.BytesPerSec())
	}

	if err := ctrl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if cur, ok := ctrl.CurrentLimit(); !ok || !cur.IsUnlimited() {
		t.Fatalf("CurrentLimit after Close = (%v, %v), want (unlimited, true)", cur, ok)
	}
}
