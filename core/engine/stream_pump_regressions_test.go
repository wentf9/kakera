package engine_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

func registerAndCompleteSmallTasks(
	t *testing.T,
	ctx context.Context,
	eng *engine.Engine,
	h *testHarness,
	count int,
	prefix string,
) []task.TaskID {
	t.Helper()
	payload := []byte("small-payload-for-stream-pump-test")
	ids := make([]task.TaskID, 0, count)
	for i := range count {
		uri := fmt.Sprintf("https://cdn.example.com/%s-%d.bin", prefix, i)
		h.fetcher.RegisterResource(sim.SimResource{
			URIs:         []string{uri},
			Body:         payload,
			AcceptRanges: true,
		})
		added, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs: []string{uri},
			Options: option.TaskOptions{
				Out: algebraic.Some(fmt.Sprintf("%s-%d.bin", prefix, i)),
			},
		})
		if err != nil {
			t.Fatalf("AddURI(%d): %v", i, err)
		}
		waitTaskState(t, eng, h.clk, added.ID, task.StateCompleted)
		ids = append(ids, added.ID)
	}
	return ids
}

func TestEngine_CloseNoConsumerOverflowDoesNotDeadlockOrExhaustDeadline(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("NoConsumerDefaultBuffer256_CloseNil", testCloseNoConsumerDefaultBuffer256)
	t.Run("NoConsumerDeadlineContext_PreservesBudgetAndFlushesHooks", testCloseNoConsumerDeadlineBudget)
	t.Run("AbandonedConsumer_CloseBackgroundDoesNotDeadlock", testCloseAbandonedConsumerBackground)
	t.Run("ActiveConsumer_ExactFIFOAndCleanEOF", testCloseActiveConsumerExactFIFO)
}

func testCloseNoConsumerDefaultBuffer256(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 2001)
		defer func() { _ = h.repo.Close() }()

		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		registerAndCompleteSmallTasks(t, ctx, eng, h, 50, "overflow256")
		synctest.Wait()

		closeStart := h.clk.Now()
		var nilCtx context.Context
		if err := eng.Close(nilCtx); err != nil {
			t.Fatalf("Engine.Close(nil) failed: %v", err)
		}
		if elapsed := h.clk.Since(closeStart); elapsed != 0 {
			t.Fatalf("Engine.Close(nil) with no consumer blocked for %v, want immediate abort", elapsed)
		}
		st := eng.Events().Stream().Stats()
		if !st.Closed || st.Delivered != 0 || st.BufferedStateEvents != engine.DefaultStreamBuffer {
			t.Fatalf("stream stats after Close = %+v, want Closed=true Delivered=0 Buffered=%d",
				st, engine.DefaultStreamBuffer)
		}
	})
}

func testCloseNoConsumerDeadlineBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 2002)
		defer func() { _ = h.repo.Close() }()

		cfg := h.baseConfig()
		cfg.StreamConfig = events.OperationStreamConfig{Buffer: 4}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		const numTasks = 10
		registerAndCompleteSmallTasks(t, ctx, eng, h, numTasks, "deadline")
		synctest.Wait()

		closeStart := h.clk.Now()
		closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := eng.Close(closeCtx); err != nil {
			t.Fatalf("Engine.Close(deadline): %v", err)
		}
		if elapsed := h.clk.Since(closeStart); elapsed >= 100*time.Millisecond {
			t.Fatalf("Engine.Close(deadline) burned %v waiting on full no-consumer stream", elapsed)
		}
		if closeCtx.Err() != nil {
			t.Fatalf("Engine.Close exhausted caller deadline context: %v", closeCtx.Err())
		}
		if got := countDeliveredHooks(h.hooks, fsm.HookComplete); got != numTasks {
			t.Fatalf("delivered HookComplete count = %d, want %d", got, numTasks)
		}
	})
}

func countDeliveredHooks(hooks *sim.SimHookDispatcher, kind fsm.HookKind) int {
	n := 0
	for _, he := range hooks.DeliveredEvents() {
		if he.Hook == kind {
			n++
		}
	}
	return n
}

func testCloseAbandonedConsumerBackground(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 2003)
		defer func() { _ = h.repo.Close() }()

		cfg := h.baseConfig()
		cfg.StreamConfig = events.OperationStreamConfig{Buffer: 4}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}

		registerAndCompleteSmallTasks(t, ctx, eng, h, 2, "abandon-init")
		for range 2 {
			if _, ok, nextErr := eng.Events().Stream().Next(ctx); nextErr != nil || !ok {
				t.Fatalf("Stream.Next = (%v, %v), want event", ok, nextErr)
			}
		}
		registerAndCompleteSmallTasks(t, ctx, eng, h, 10, "abandon-overflow")
		synctest.Wait()

		closeStart := h.clk.Now()
		if err := eng.Close(context.Background()); err != nil {
			t.Fatalf("Engine.Close(Background) with abandoned consumer: %v", err)
		}
		if elapsed := h.clk.Since(closeStart); elapsed != 250*time.Millisecond {
			t.Fatalf("Engine.Close(Background) elapsed = %v, want 250ms stall watchdog", elapsed)
		}
		if !eng.Events().Stream().IsClosed() {
			t.Fatal("OperationStream must be closed after Engine.Close")
		}
	})
}

type consumerSummary struct {
	stateSeqs []uint64
	addedCnt  int
	doneCnt   int
}

func recordStreamEvent(ev events.Event, out *consumerSummary) {
	if ev.Backpressure() == events.BackpressureBlockWithContext {
		out.stateSeqs = append(out.stateSeqs, ev.Meta().Seq())
	}
	switch ev.Kind() {
	case events.EventKindTaskAdded:
		out.addedCnt++
	case events.EventKindTaskCompleted:
		out.doneCnt++
	case events.EventKindTaskStateChanged, events.EventKindTaskProgressUpdated,
		events.EventKindTaskErrored, events.EventKindTaskRemoved,
		events.EventKindGlobalConfigChanged, events.EventKindGlobalStatUpdated,
		events.EventKindInvalid:
	default:
	}
}

func consumeOperationStream(ctx context.Context, stream *events.OperationStream, out *consumerSummary) error {
	for ev, iterErr := range stream.All(ctx) {
		if iterErr != nil {
			return iterErr
		}
		recordStreamEvent(ev, out)
	}
	return nil
}

func testCloseActiveConsumerExactFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 2004)
		defer func() { _ = h.repo.Close() }()

		cfg := h.baseConfig()
		cfg.StreamConfig = events.OperationStreamConfig{Buffer: 2}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}

		const numTasks = 15
		var summary consumerSummary
		stream := eng.Events().Stream()
		runErr := conc.RunWait(ctx, func(nctx context.Context, n *conc.Nursery) error {
			if err := n.Go(func(cctx context.Context) error {
				return consumeOperationStream(cctx, stream, &summary)
			}); err != nil {
				return err
			}
			registerAndCompleteSmallTasks(t, nctx, eng, h, numTasks, "active-fifo")
			return eng.Close(nctx)
		})
		if runErr != nil {
			t.Fatalf("active consumer run failed: %v", runErr)
		}
		if summary.addedCnt != numTasks || summary.doneCnt != numTasks {
			t.Fatalf("active consumer counts = (added=%d, completed=%d), want (%d, %d)",
				summary.addedCnt, summary.doneCnt, numTasks, numTasks)
		}
		for i := 1; i < len(summary.stateSeqs); i++ {
			if summary.stateSeqs[i] <= summary.stateSeqs[i-1] {
				t.Fatalf("state event FIFO violated at index %d: seq %d <= prev %d",
					i, summary.stateSeqs[i], summary.stateSeqs[i-1])
			}
		}
	})
}

func assertStrictFIFOSummary(t *testing.T, summary consumerSummary, wantTasks int) {
	t.Helper()
	if summary.addedCnt != wantTasks || summary.doneCnt != wantTasks {
		t.Fatalf("active consumer counts = (added=%d, completed=%d), want (%d, %d)",
			summary.addedCnt, summary.doneCnt, wantTasks, wantTasks)
	}
	for i := 1; i < len(summary.stateSeqs); i++ {
		if summary.stateSeqs[i] <= summary.stateSeqs[i-1] {
			t.Fatalf("state event FIFO violated at index %d: seq %d <= prev %d",
				i, summary.stateSeqs[i], summary.stateSeqs[i-1])
		}
	}
}

func runSlowConsumerCloseWithDeadline(
	ctx context.Context,
	eng *engine.Engine,
	stream *events.OperationStream,
	clk *sim.SynctestClock,
	pause time.Duration,
	summary *consumerSummary,
) (time.Duration, error) {
	closeStart := clk.Now()
	var closeElapsed time.Duration
	err := conc.RunWait(ctx, func(nctx context.Context, n *conc.Nursery) error {
		if err := n.Go(func(sctx context.Context) error {
			closeCtx, cancel := context.WithTimeout(sctx, 5*time.Second)
			defer cancel()
			if err := eng.Close(closeCtx); err != nil {
				return err
			}
			closeElapsed = clk.Since(closeStart)
			return nil
		}); err != nil {
			return err
		}
		synctest.Wait()
		return n.Go(func(cctx context.Context) error {
			if err := clk.Sleep(cctx, pause); err != nil {
				return err
			}
			return consumeOperationStream(cctx, stream, summary)
		})
	})
	return closeElapsed, err
}

func TestEngine_CloseSlowActiveConsumerRespectsExplicitDeadline(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 2005)
		defer func() { _ = h.repo.Close() }()

		cfg := h.baseConfig()
		cfg.StreamConfig = events.OperationStreamConfig{Buffer: 2}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}

		stream := eng.Events().Stream()
		const numTasks = 12
		registerAndCompleteSmallTasks(t, ctx, eng, h, 1, "slow-active-first")
		var summary consumerSummary
		firstEv, ok, nextErr := stream.Next(ctx)
		if nextErr != nil || !ok {
			t.Fatalf("initial Stream.Next = (%v, %v, %v), want first event", firstEv, ok, nextErr)
		}
		recordStreamEvent(firstEv, &summary)
		if !stream.HasReader() {
			t.Fatal("OperationStream must report HasReader() == true after real Next()")
		}

		registerAndCompleteSmallTasks(t, ctx, eng, h, numTasks-1, "slow-active-deadline")
		synctest.Wait()

		closeElapsed, runErr := runSlowConsumerCloseWithDeadline(ctx, eng, stream, h.clk, 350*time.Millisecond, &summary)
		if runErr != nil {
			t.Fatalf("slow active consumer Close(deadline) failed: %v", runErr)
		}
		if closeElapsed < 350*time.Millisecond || closeElapsed >= 5*time.Second {
			t.Fatalf("Engine.Close elapsed = %v, want in [350ms, 5s)", closeElapsed)
		}
		assertStrictFIFOSummary(t, summary, numTasks)
	})
}

type delayedFlushHooks struct {
	inner         *sim.SimHookDispatcher
	clk           *sim.SynctestClock
	flushDelay    time.Duration
	flushCtxAlive atomic.Bool
}

func (d *delayedFlushHooks) Dispatch(ctx context.Context, ev ports.HookEvent) error {
	return d.inner.Dispatch(ctx, ev)
}

func (d *delayedFlushHooks) Flush(ctx context.Context) error {
	if ctx.Err() == nil {
		d.flushCtxAlive.Store(true)
	}
	if err := d.clk.Sleep(ctx, d.flushDelay); err != nil {
		return err
	}
	return d.inner.Flush(ctx)
}

func (d *delayedFlushHooks) Close() error {
	return d.inner.Close()
}

func TestEngine_ReadOnlyStreamStatsOverflowFastAbortsWithoutStarvingHooks(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 2006)
		defer func() { _ = h.repo.Close() }()

		wrappedHooks := &delayedFlushHooks{
			inner:      h.hooks,
			clk:        h.clk,
			flushDelay: 50 * time.Millisecond,
		}
		cfg := h.baseConfig()
		cfg.Hooks = wrappedHooks
		cfg.StreamConfig = events.OperationStreamConfig{Buffer: 4}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}

		if st := eng.Events().Stream().Stats(); st.NextCalls != 0 || eng.Events().Stream().IsClosed() {
			t.Fatalf("unexpected initial stream stats: %+v", st)
		}
		const numTasks = 10
		registerAndCompleteSmallTasks(t, ctx, eng, h, numTasks, "readonly-stats")
		synctest.Wait()

		stBefore := eng.Events().Stream().Stats()
		if eng.Events().Stream().HasReader() || stBefore.NextCalls != 0 || stBefore.BufferedStateEvents != 4 {
			t.Fatalf("read-only Stats must not activate consumer: hasReader=%v stats=%+v",
				eng.Events().Stream().HasReader(), stBefore)
		}

		const (
			stallWatchdogTimeout       = 250 * time.Millisecond
			hookFlushDelay             = 50 * time.Millisecond
			closeDeadlineBelowWatchdog = 200 * time.Millisecond
		)
		if closeDeadlineBelowWatchdog >= stallWatchdogTimeout {
			t.Fatalf("close deadline %v must stay below watchdog %v", closeDeadlineBelowWatchdog, stallWatchdogTimeout)
		}
		closeStart := h.clk.Now()
		closeCtx, cancel := context.WithTimeout(ctx, closeDeadlineBelowWatchdog)
		defer cancel()
		if err := eng.Close(closeCtx); err != nil {
			t.Fatalf("Engine.Close(200ms) after read-only Stats failed: %v", err)
		}
		if elapsed := h.clk.Since(closeStart); elapsed != hookFlushDelay {
			t.Fatalf("Engine.Close elapsed = %v, want exactly %v hook flush (0ms stream abort)", elapsed, hookFlushDelay)
		}
		if !wrappedHooks.flushCtxAlive.Load() {
			t.Fatal("hooks.Flush received an already-expired context")
		}
		if got := countDeliveredHooks(h.hooks, fsm.HookComplete); got != numTasks {
			t.Fatalf("delivered HookComplete count = %d, want %d", got, numTasks)
		}
	})
}

func TestEngine_CloseAbandonedActiveConsumerDeadlinePropagatesError(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 2007)
		defer func() { _ = h.repo.Close() }()

		cfg := h.baseConfig()
		cfg.StreamConfig = events.OperationStreamConfig{Buffer: 2}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}

		registerAndCompleteSmallTasks(t, ctx, eng, h, 1, "abandon-deadline-init")
		if _, ok, nextErr := eng.Events().Stream().Next(ctx); nextErr != nil || !ok {
			t.Fatalf("Stream.Next = (%v, %v), want event", ok, nextErr)
		}
		registerAndCompleteSmallTasks(t, ctx, eng, h, 8, "abandon-deadline-overflow")
		synctest.Wait()

		closeStart := h.clk.Now()
		closeCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
		defer cancel()
		err = eng.Close(closeCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Engine.Close(400ms) with abandoned active consumer = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := h.clk.Since(closeStart); elapsed != 400*time.Millisecond {
			t.Fatalf("Engine.Close elapsed = %v, want 400ms (explicit deadline honored, no premature 250ms abort)", elapsed)
		}
		if !eng.Events().Stream().IsClosed() {
			t.Fatal("OperationStream must still be closed after deadline timeout")
		}
	})
}

func consumeSlowly(
	ctx context.Context,
	stream *events.OperationStream,
	clk *sim.SynctestClock,
	step time.Duration,
	summary *consumerSummary,
) error {
	for {
		if err := clk.Sleep(ctx, step); err != nil {
			return err
		}
		ev, got, err := stream.Next(ctx)
		if err != nil {
			return err
		}
		if !got {
			return nil
		}
		recordStreamEvent(ev, summary)
	}
}

func TestEngine_CloseSlowConsumerWatchdogResetNoPrematureAbort(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 2008)
		defer func() { _ = h.repo.Close() }()

		cfg := h.baseConfig()
		cfg.StreamConfig = events.OperationStreamConfig{Buffer: 2}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}

		stream := eng.Events().Stream()
		const numTasks = 4
		registerAndCompleteSmallTasks(t, ctx, eng, h, 1, "slow-reset-first")
		var summary consumerSummary
		firstEv, ok, nextErr := stream.Next(ctx)
		if nextErr != nil || !ok {
			t.Fatalf("initial Stream.Next = (%v, %v, %v), want event", firstEv, ok, nextErr)
		}
		recordStreamEvent(firstEv, &summary)
		registerAndCompleteSmallTasks(t, ctx, eng, h, numTasks-1, "slow-reset-drain")
		synctest.Wait()

		closeStart := h.clk.Now()
		var closeElapsed time.Duration
		runErr := conc.RunWait(ctx, func(nctx context.Context, n *conc.Nursery) error {
			if err := n.Go(func(sctx context.Context) error {
				if err := eng.Close(sctx); err != nil {
					return err
				}
				closeElapsed = h.clk.Since(closeStart)
				return nil
			}); err != nil {
				return err
			}
			synctest.Wait()
			return n.Go(func(cctx context.Context) error {
				return consumeSlowly(cctx, stream, h.clk, 150*time.Millisecond, &summary)
			})
		})
		if runErr != nil {
			t.Fatalf("slow advancing consumer Close(Background) failed: %v", runErr)
		}
		if closeElapsed <= 600*time.Millisecond {
			t.Fatalf("Engine.Close elapsed = %v, want > 600ms (spanning multiple 250ms watchdog resets)", closeElapsed)
		}
		assertStrictFIFOSummary(t, summary, numTasks)
	})
}

func TestEngine_CloseAfterZeroDeliveryCanceledNextStillFastAborts(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 2009)
		defer func() { _ = h.repo.Close() }()

		cfg := h.baseConfig()
		cfg.StreamConfig = events.OperationStreamConfig{Buffer: 4}
		eng, err := engine.New(cfg)
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}

		stream := eng.Events().Stream()
		readCtx, cancelRead := context.WithCancel(ctx)
		defer cancelRead()
		readErr := make(chan error, 1)
		if err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
			if goErr := n.Go(func(context.Context) error {
				_, _, err := stream.Next(readCtx)
				readErr <- err
				return nil
			}); goErr != nil {
				return goErr
			}
			synctest.Wait()
			if !stream.HasReader() {
				return errors.New("blocked Next must report HasReader()==true")
			}
			cancelRead()
			if got := <-readErr; !errors.Is(got, context.Canceled) {
				return fmt.Errorf("canceled Next err = %w, want context.Canceled", got)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}

		if st := stream.Stats(); stream.HasReader() || st.NextCalls != 1 || st.Delivered != 0 {
			t.Fatalf("after zero-delivery cancel: hasReader=%v stats=%+v, want (false, NextCalls=1, Delivered=0)",
				stream.HasReader(), st)
		}

		registerAndCompleteSmallTasks(t, ctx, eng, h, 10, "zero-deliv-overflow")
		synctest.Wait()

		closeStart := h.clk.Now()
		var nilCtx context.Context
		if err := eng.Close(nilCtx); err != nil {
			t.Fatalf("Engine.Close(nil) failed: %v", err)
		}
		if elapsed := h.clk.Since(closeStart); elapsed != 0 {
			t.Fatalf("Engine.Close(nil) blocked for %v after zero-delivery canceled Next, want 0ms fast-abort", elapsed)
		}
		st := stream.Stats()
		if !st.Closed || st.NextCalls != 1 || st.Delivered != 0 || st.BufferedStateEvents != 4 {
			t.Fatalf("stream stats after Close = %+v, want Closed=true NextCalls=1 Delivered=0 Buffered=4", st)
		}
	})
}
