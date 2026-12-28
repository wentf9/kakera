package main

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/sys"
	"go.uber.org/goleak"
)

type fakeScheduleTimer struct {
	clk      *fakeScheduleClock
	ch       chan time.Time
	deadline time.Time
	active   bool
}

func (t *fakeScheduleTimer) C() <-chan time.Time { return t.ch }

func (t *fakeScheduleTimer) Stop() bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	was := t.active
	t.active = false
	return was
}

func (t *fakeScheduleTimer) Reset(d time.Duration) bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	was := t.active
	t.deadline = t.clk.now.Add(d)
	t.active = true
	t.clk.fireDueLocked()
	return was
}

type fakeScheduleClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeScheduleTimer
}

var _ ports.Clock = (*fakeScheduleClock)(nil)

func newFakeScheduleClock(initial time.Time) *fakeScheduleClock {
	return &fakeScheduleClock{now: initial}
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
		ch:       make(chan time.Time, 1),
		deadline: c.now.Add(d),
		active:   true,
	}
	c.timers = append(c.timers, tm)
	c.fireDueLocked()
	return tm
}

func (c *fakeScheduleClock) Sleep(ctx context.Context, d time.Duration) error {
	tm := c.NewTimer(d)
	defer tm.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-tm.C():
		return nil
	}
}

func (c *fakeScheduleClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	c.fireDueLocked()
}

func (c *fakeScheduleClock) fireDueLocked() {
	for _, tm := range c.timers {
		if tm.active && !tm.deadline.After(c.now) {
			tm.active = false
			select {
			case tm.ch <- c.now:
			default:
			}
		}
	}
}

func mustByteRate(t *testing.T, raw string) option.ByteRate {
	t.Helper()
	r, err := option.ParseByteRate(raw)
	if err != nil {
		t.Fatalf("ParseByteRate(%q): %v", raw, err)
	}
	return r
}

func newTestLoggerBuf() (*slog.Logger, *lockedBuffer) {
	buf := &lockedBuffer{}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

func scheduleCfg(enabled bool, def string, windows ...config.RateWindowConfig) *config.Config {
	cfg := config.DefaultConfig()
	cfg.Schedule.Enabled = enabled
	if def != "" {
		r, err := option.ParseByteRate(def)
		if err != nil {
			panic(err)
		}
		cfg.Schedule.DefaultLimit = r
	}
	cfg.Schedule.Windows = windows
	return cfg
}

func holderHasCtrl(h *scheduleHolder) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ctrl != nil
}

func TestScheduleHolder_FailClosedAndValidation(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	var zero scheduleHolder
	var nilHolder *scheduleHolder
	for _, h := range []*scheduleHolder{&zero, nilHolder} {
		if h.IsValid() {
			t.Fatal("expected IsValid() == false for zero/nil holder")
		}
		if _, err := h.Prepare(config.DefaultConfig(), config.SourceDefault); !errors.Is(err, sys.ErrSchedulerClosed) {
			t.Fatalf("Prepare err = %v, want ErrSchedulerClosed", err)
		}
		if err := h.Commit(&stagedScheduleReload{}); !errors.Is(err, sys.ErrSchedulerClosed) {
			t.Fatalf("Commit err = %v, want ErrSchedulerClosed", err)
		}
		if err := h.Apply(config.DefaultConfig(), config.SourceDefault); !errors.Is(err, sys.ErrSchedulerClosed) {
			t.Fatalf("Apply err = %v, want ErrSchedulerClosed", err)
		}
		if err := h.Close(); err != nil {
			t.Fatalf("Close err = %v", err)
		}
	}

	clk := newFakeScheduleClock(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	noop := func(context.Context, algebraic.Option[option.ByteRate]) error { return nil }
	var nilCtx context.Context
	if _, err := newScheduleHolder(nilCtx, clk, noop, nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil ctx err = %v", err)
	}
	if _, err := newScheduleHolder(context.Background(), nil, noop, nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil clk err = %v", err)
	}
	if _, err := newScheduleHolder(context.Background(), clk, nil, nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil onChange err = %v", err)
	}

	h, err := newScheduleHolder(context.Background(), clk, noop, nil)
	if err != nil {
		t.Fatalf("newScheduleHolder: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if !h.IsValid() {
		t.Fatal("expected valid holder")
	}
	if _, err := h.Prepare(nil, config.SourceDefault); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Prepare(nil) err = %v", err)
	}
	if err := h.Commit(nil); err != nil {
		t.Fatalf("Commit(nil) err = %v", err)
	}

	staged, err := h.Prepare(scheduleCfg(true, "1M", config.RateWindowConfig{
		StartMinute: 0, EndMinute: 24 * 60, Limit: mustByteRate(t, "2M"),
	}), config.SourceDefault)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if err := h.Commit(staged); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := h.Commit(staged); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("second Commit err = %v, want ErrInvalidConfig", err)
	}
	staged2, err := h.Prepare(scheduleCfg(false, "1M"), config.SourceDefault)
	if err != nil {
		t.Fatalf("Prepare2: %v", err)
	}
	staged2.abort()
	staged2.abort()
	if err := h.Commit(staged2); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Commit after abort err = %v, want ErrInvalidConfig", err)
	}
}

func expectRateChange(t *testing.T, ch <-chan algebraic.Option[option.ByteRate], want algebraic.Option[option.ByteRate], label string) {
	t.Helper()
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("%s limit = %v, want %v", label, got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s callback", label)
	}
}

func TestScheduleHolder_TransitionsOrderDisableCleanupAndEnvCLIPrecedence(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	clk := newFakeScheduleClock(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	logger, buf := newTestLoggerBuf()
	var (
		mu      sync.Mutex
		applied []algebraic.Option[option.ByteRate]
		changed = make(chan algebraic.Option[option.ByteRate], 16)
	)
	onChange := func(_ context.Context, limit algebraic.Option[option.ByteRate]) error {
		mu.Lock()
		applied = append(applied, limit)
		mu.Unlock()
		changed <- limit
		return nil
	}
	drainApplied := func() []algebraic.Option[option.ByteRate] {
		mu.Lock()
		defer mu.Unlock()
		out := slices.Clone(applied)
		applied = nil
		return out
	}
	drainChan := func() {
		for {
			select {
			case <-changed:
			default:
				return
			}
		}
	}

	h, err := newScheduleHolder(context.Background(), clk, onChange, logger)
	if err != nil {
		t.Fatalf("newScheduleHolder: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	if err := h.Apply(scheduleCfg(false, "5M", config.RateWindowConfig{
		StartMinute: 0, EndMinute: 24 * 60, Limit: mustByteRate(t, "1M"),
	}), config.SourceDefault); err != nil {
		t.Fatalf("false->false: %v", err)
	}
	if err := h.Apply(scheduleCfg(true, "5M"), config.SourceDefault); err != nil {
		t.Fatalf("false->true(empty): %v", err)
	}
	if got := drainApplied(); len(got) != 0 || holderHasCtrl(h) || strings.Contains(buf.String(), config.EnvMaxOverallDownloadLimit) {
		t.Fatalf("expected inactive no-op: applied=%v hasCtrl=%v log=%q", got, holderHasCtrl(h), buf.String())
	}

	w2 := config.RateWindowConfig{StartMinute: 9 * 60, EndMinute: 12 * 60, Limit: mustByteRate(t, "2M")}
	w3 := config.RateWindowConfig{StartMinute: 8 * 60, EndMinute: 14 * 60, Limit: mustByteRate(t, "3M")}

	// Env/CLI pinned download.max_overall_download_limit must skip starting the controller and warn.
	if err := h.Apply(scheduleCfg(true, "5M", w2, w3), config.SourceEnv); err != nil {
		t.Fatalf("env-pinned schedule: %v", err)
	}
	if got := drainApplied(); len(got) != 0 || holderHasCtrl(h) {
		t.Fatalf("env-pinned schedule must skip controller: applied=%v hasCtrl=%v", got, holderHasCtrl(h))
	}
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), config.EnvMaxOverallDownloadLimit) {
		t.Fatalf("expected WARN with %s, got %q", config.EnvMaxOverallDownloadLimit, buf.String())
	}

	// Normal (non-Env/CLI) activates controller and applies initial window rate.
	if err := h.Apply(scheduleCfg(true, "5M", w2, w3), config.SourceDefault); err != nil {
		t.Fatalf("false->true: %v", err)
	}
	if got := drainApplied(); !slices.Equal(got, []algebraic.Option[option.ByteRate]{algebraic.Some(mustByteRate(t, "2M"))}) {
		t.Fatalf("false->true applied = %v, want [Some(2M)]", got)
	}
	drainChan()

	if err := h.Apply(scheduleCfg(true, "5M", w3, w2), config.SourceDefault); err != nil {
		t.Fatalf("true->true reorder: %v", err)
	}
	if got := drainApplied(); !slices.Equal(got, []algebraic.Option[option.ByteRate]{algebraic.Some(mustByteRate(t, "3M"))}) {
		t.Fatalf("reorder applied = %v, want [Some(3M)]", got)
	}
	drainChan()

	if err := h.Apply(scheduleCfg(true, "4M", config.RateWindowConfig{
		StartMinute: 20 * 60, EndMinute: 22 * 60, Limit: mustByteRate(t, "1M"),
	}), config.SourceDefault); err != nil {
		t.Fatalf("true->true default_limit: %v", err)
	}
	if got := drainApplied(); !slices.Equal(got, []algebraic.Option[option.ByteRate]{algebraic.Some(mustByteRate(t, "4M"))}) {
		t.Fatalf("default_limit applied = %v, want [Some(4M)]", got)
	}
	drainChan()

	clk.Advance(10 * time.Hour)
	expectRateChange(t, changed, algebraic.Some(mustByteRate(t, "1M")), "boundary")
	_ = drainApplied()

	bad := scheduleCfg(true, "4M", config.RateWindowConfig{StartMinute: 100, EndMinute: 100})
	if _, err := h.Prepare(bad, config.SourceDefault); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("invalid Prepare err = %v", err)
	}
	if !holderHasCtrl(h) {
		t.Fatal("invalid Prepare closed existing controller")
	}
	clk.Advance(2 * time.Hour)
	expectRateChange(t, changed, algebraic.Some(mustByteRate(t, "4M")), "post-invalid-prepare boundary")
	_ = drainApplied()

	// Disabling via empty windows must stop controller AND clear dynamic override with None.
	assertScheduleDisableAndCloseCleanup(t, h, drainApplied, drainChan)
}

func assertScheduleDisableAndCloseCleanup(
	t *testing.T,
	h *scheduleHolder,
	drainApplied func() []algebraic.Option[option.ByteRate],
	drainChan func(),
) {
	t.Helper()
	if err := h.Apply(scheduleCfg(true, "4M"), config.SourceDefault); err != nil {
		t.Fatalf("true->true(empty): %v", err)
	}
	if got := drainApplied(); !slices.Equal(got, []algebraic.Option[option.ByteRate]{algebraic.None[option.ByteRate]()}) || holderHasCtrl(h) {
		t.Fatalf("true->true(empty) must stop and clear with None: applied=%v hasCtrl=%v", got, holderHasCtrl(h))
	}
	drainChan()

	w6 := config.RateWindowConfig{StartMinute: 0, EndMinute: 24 * 60, Limit: mustByteRate(t, "6M")}
	if err := h.Apply(scheduleCfg(true, "4M", w6), config.SourceDefault); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	_ = drainApplied()
	drainChan()

	if err := h.Apply(scheduleCfg(true, "4M", w6), config.SourceCLI); err != nil {
		t.Fatalf("active->cli-pinned: %v", err)
	}
	if got := drainApplied(); !slices.Equal(got, []algebraic.Option[option.ByteRate]{algebraic.None[option.ByteRate]()}) || holderHasCtrl(h) {
		t.Fatalf("active->cli-pinned must stop and clear with None: applied=%v hasCtrl=%v", got, holderHasCtrl(h))
	}
	drainChan()

	if err := h.Apply(scheduleCfg(true, "4M", w6), config.SourceDB); err != nil {
		t.Fatalf("re-enable DB: %v", err)
	}
	_ = drainApplied()
	drainChan()
	if err := h.Apply(scheduleCfg(false, "4M"), config.SourceDB); err != nil {
		t.Fatalf("true->false: %v", err)
	}
	if got := drainApplied(); !slices.Equal(got, []algebraic.Option[option.ByteRate]{algebraic.None[option.ByteRate]()}) || holderHasCtrl(h) {
		t.Fatalf("true->false must stop and clear with None: applied=%v hasCtrl=%v", got, holderHasCtrl(h))
	}
	drainChan()

	if err := h.Apply(scheduleCfg(true, "4M", config.RateWindowConfig{
		StartMinute: 0, EndMinute: 24 * 60, Limit: mustByteRate(t, "7M"),
	}), config.SourceDefault); err != nil {
		t.Fatalf("re-enable before Close: %v", err)
	}
	_ = drainApplied()
	drainChan()
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := drainApplied(); !slices.Equal(got, []algebraic.Option[option.ByteRate]{algebraic.None[option.ByteRate]()}) {
		t.Fatalf("Close while active must clear with None: applied=%v", got)
	}
}

func TestScheduleHolder_NoWarnWithoutEnvLimit(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	clk := newFakeScheduleClock(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	logger, buf := newTestLoggerBuf()
	h, err := newScheduleHolder(context.Background(), clk, func(context.Context, algebraic.Option[option.ByteRate]) error { return nil }, logger)
	if err != nil {
		t.Fatalf("newScheduleHolder: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })
	if err := h.Apply(scheduleCfg(true, "1M", config.RateWindowConfig{
		StartMinute: 0, EndMinute: 24 * 60, Limit: mustByteRate(t, "2M"),
	}), config.SourceDefault); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if strings.Contains(buf.String(), config.EnvMaxOverallDownloadLimit) {
		t.Fatalf("unexpected env override WARN: %q", buf.String())
	}
}

func TestScheduleHolder_StartFailureRestoreAndDoubleFailure(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	clk := newFakeScheduleClock(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	logger, buf := newTestLoggerBuf()
	var (
		mu       sync.Mutex
		nextErrs []error
		calls    []algebraic.Option[option.ByteRate]
	)
	onChange := func(_ context.Context, limit algebraic.Option[option.ByteRate]) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, limit)
		if len(nextErrs) > 0 {
			err := nextErrs[0]
			nextErrs = nextErrs[1:]
			return err
		}
		return nil
	}
	setErrs := func(errs ...error) {
		mu.Lock()
		nextErrs = errs
		calls = nil
		mu.Unlock()
	}

	h, err := newScheduleHolder(context.Background(), clk, onChange, logger)
	if err != nil {
		t.Fatalf("newScheduleHolder: %v", err)
	}
	t.Cleanup(func() { _ = h.Close() })

	cfg1 := scheduleCfg(true, "1M", config.RateWindowConfig{StartMinute: 0, EndMinute: 24 * 60, Limit: mustByteRate(t, "1M")})
	cfg2 := scheduleCfg(true, "2M", config.RateWindowConfig{StartMinute: 0, EndMinute: 24 * 60, Limit: mustByteRate(t, "2M")})

	errInit := errors.New("init boom")
	setErrs(errInit)
	if err := h.Apply(cfg1, config.SourceDefault); !errors.Is(err, errInit) {
		t.Fatalf("initial Apply err = %v, want %v", err, errInit)
	}
	if holderHasCtrl(h) {
		t.Fatal("expected ctrl == nil after initial failure")
	}

	setErrs()
	if err := h.Apply(cfg1, config.SourceDefault); err != nil {
		t.Fatalf("activate cfg1: %v", err)
	}

	errSwap := errors.New("swap boom")
	setErrs(errSwap, nil)
	if err := h.Apply(cfg2, config.SourceDefault); !errors.Is(err, errSwap) {
		t.Fatalf("swap Apply err = %v, want %v", err, errSwap)
	}
	mu.Lock()
	gotCalls := slices.Clone(calls)
	mu.Unlock()
	wantRestore := []algebraic.Option[option.ByteRate]{
		algebraic.Some(mustByteRate(t, "2M")),
		algebraic.Some(mustByteRate(t, "1M")),
	}
	if !slices.Equal(gotCalls, wantRestore) || !holderHasCtrl(h) {
		t.Fatalf("expected restore to 1M: calls=%v hasCtrl=%v", gotCalls, holderHasCtrl(h))
	}

	errRestore := errors.New("restore boom")
	setErrs(errSwap, errRestore, nil)
	err = h.Apply(cfg2, config.SourceDefault)
	if !errors.Is(err, errSwap) || !errors.Is(err, errRestore) {
		t.Fatalf("double failure err = %v, want both swap and restore errors", err)
	}
	if holderHasCtrl(h) {
		t.Fatal("expected ctrl == nil after double failure")
	}
	mu.Lock()
	gotDouble := slices.Clone(calls)
	mu.Unlock()
	if len(gotDouble) == 0 || gotDouble[len(gotDouble)-1].IsSome() {
		t.Fatalf("expected trailing None clear after double failure, got calls=%v", gotDouble)
	}
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "restore previous rate schedule") {
		t.Fatalf("expected restore failure WARN, got %q", buf.String())
	}

	setErrs()
	if err := h.Apply(cfg1, config.SourceDefault); err != nil || !holderHasCtrl(h) {
		t.Fatalf("retry cfg1 after double failure: err=%v hasCtrl=%v", err, holderHasCtrl(h))
	}
}

func TestScheduleHolder_LifecycleCancelAndConcurrentClose(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	clk := newFakeScheduleClock(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))
	h, err := newScheduleHolder(lifeCtx, clk, func(context.Context, algebraic.Option[option.ByteRate]) error { return nil }, nil)
	if err != nil {
		t.Fatalf("newScheduleHolder: %v", err)
	}
	cfg := scheduleCfg(true, "1M", config.RateWindowConfig{StartMinute: 0, EndMinute: 12 * 60, Limit: mustByteRate(t, "1M")})
	staged, err := h.Prepare(cfg, config.SourceDefault)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	lifeCancel()
	if _, err := h.Prepare(cfg, config.SourceDefault); !errors.Is(err, context.Canceled) {
		t.Fatalf("Prepare after lifeCtx cancel err = %v", err)
	}
	if err := h.Commit(staged); !errors.Is(err, context.Canceled) {
		t.Fatalf("Commit after lifeCtx cancel err = %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	entered := make(chan struct{})
	var enteredOnce sync.Once
	h2, err := newScheduleHolder(context.Background(), clk, func(cbCtx context.Context, limit algebraic.Option[option.ByteRate]) error {
		if limit.IsNone() {
			return nil
		}
		enteredOnce.Do(func() { close(entered) })
		<-cbCtx.Done()
		return cbCtx.Err()
	}, nil)
	if err != nil {
		t.Fatalf("newScheduleHolder2: %v", err)
	}
	stagedBeforeClose, err := h2.Prepare(cfg, config.SourceDefault)
	if err != nil {
		t.Fatalf("Prepare before close: %v", err)
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	applyDone := make(chan error, 1)
	if err := nursery.Go(func(context.Context) error {
		applyDone <- h2.Apply(cfg, config.SourceDefault)
		return nil
	}); err != nil {
		_ = nursery.Close()
		t.Fatalf("nursery.Go: %v", err)
	}
	<-entered
	if err := h2.Close(); err != nil {
		t.Fatalf("h2.Close: %v", err)
	}
	if err := h2.Close(); err != nil {
		t.Fatalf("h2.Close second: %v", err)
	}
	applyErr := <-applyDone
	if !errors.Is(applyErr, context.Canceled) && !errors.Is(applyErr, sys.ErrSchedulerClosed) {
		t.Fatalf("blocked Apply err = %v, want Canceled or ErrSchedulerClosed", applyErr)
	}
	if err := nursery.Close(); err != nil {
		t.Fatalf("nursery.Close: %v", err)
	}
	if h2.IsValid() || holderHasCtrl(h2) {
		t.Fatal("expected h2 closed with nil ctrl")
	}
	if err := h2.Commit(stagedBeforeClose); !errors.Is(err, sys.ErrSchedulerClosed) {
		t.Fatalf("Commit after Close err = %v, want ErrSchedulerClosed", err)
	}
}

func TestWireDaemon_UnconditionalRateScheduleStageAndEnvWarn(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	ctx := context.Background()
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "kakera.yaml")
	writeYAMLFile(t, cfgPath, "storage:\n  state_dir: "+filepath.Join(tmp, "state")+"\nschedule:\n  enabled: false\n")

	flags := &cli.ServeFlags{
		ConfigPath: algebraic.Some(cfgPath),
		Dir:        algebraic.Some(filepath.Join(tmp, "dl")),
		ListenAddr: algebraic.Some("127.0.0.1"),
		ListenPort: algebraic.Some(0),
	}
	stack := newShutdownStack(defaultShutdownGrace)
	var stages []string
	stack.SetOnStage(func(stage string) { stages = append(stages, stage) })
	stderr := &lockedBuffer{}
	daemon, err := wireDaemon(ctx, flags, staticEnv{}, stderr, stack, func(bool) {})
	if err != nil {
		t.Fatalf("wireDaemon disabled schedule: %v", err)
	}
	if err := stack.Shutdown(ctx); err != nil {
		t.Fatalf("stack.Shutdown: %v", err)
	}
	if daemon.logCloser != nil {
		_ = daemon.logCloser.Close()
	}

	wantOrder := []string{
		"config-reloader",
		"entry-servers",
		"automation-controllers",
		"maintenance-guards",
		"rate-schedule",
		"core-engine",
		"events-and-hooks",
		"disk-pipeline",
		"sqlite-store",
	}
	if !slices.Equal(stages, wantOrder) {
		t.Fatalf("LIFO shutdown stages = %v, want %v", stages, wantOrder)
	}

	cfgPath2 := filepath.Join(tmp, "sched-warn.yaml")
	writeYAMLFile(t, cfgPath2, strings.Join([]string{
		"storage:",
		"  state_dir: " + filepath.Join(tmp, "state2"),
		"schedule:",
		"  enabled: true",
		"  windows:",
		`    - start: "00:00"`,
		`      end: "24:00"`,
		`      limit: "2M"`,
		"",
	}, "\n"))
	flags2 := &cli.ServeFlags{
		ConfigPath: algebraic.Some(cfgPath2),
		Dir:        algebraic.Some(filepath.Join(tmp, "dl2")),
		ListenAddr: algebraic.Some("127.0.0.1"),
		ListenPort: algebraic.Some(0),
	}
	stack2 := newShutdownStack(defaultShutdownGrace)
	stderr2 := &lockedBuffer{}
	env := staticEnv{config.EnvMaxOverallDownloadLimit: "10M"}
	daemon2, err := wireDaemon(ctx, flags2, env, stderr2, stack2, func(bool) {})
	if err != nil {
		t.Fatalf("wireDaemon enabled schedule with env override: %v", err)
	}
	if holderHasCtrl(daemon2.reloader.schedHolder) {
		t.Fatal("expected scheduleHolder skipped when download.max_overall_download_limit is pinned by env")
	}
	if err := stack2.Shutdown(ctx); err != nil {
		t.Fatalf("stack2.Shutdown: %v", err)
	}
	if daemon2.logCloser != nil {
		_ = daemon2.logCloser.Close()
	}
	if !strings.Contains(stderr2.String(), "level=WARN") || !strings.Contains(stderr2.String(), config.EnvMaxOverallDownloadLimit) {
		t.Fatalf("expected startup env override WARN, got %q", stderr2.String())
	}
}
