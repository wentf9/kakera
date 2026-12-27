package scheduler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/foundation/actor"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

func makeFloodEvent(t *testing.T, baseTime time.Time, id task.TaskID, seq uint64, progress bool) events.Event {
	t.Helper()
	meta, err := events.NewEventMeta(seq, baseTime.Add(time.Duration(seq)*time.Millisecond))
	if err != nil {
		t.Fatalf("NewEventMeta: %v", err)
	}
	if progress {
		ev, evErr := events.NewTaskProgressUpdated(meta, id, events.ProgressSnapshot{
			TotalLength:     10000,
			CompletedLength: int64(seq),
		})
		if evErr != nil {
			t.Fatalf("NewTaskProgressUpdated(%d): %v", seq, evErr)
		}
		return ev
	}
	ev, evErr := events.NewTaskAdded(meta, id, task.ProtocolHTTP)
	if evErr != nil {
		t.Fatalf("NewTaskAdded(%d): %v", seq, evErr)
	}
	return ev
}

func TestOrderedStreamPump_BoundedQueueUnderFloodNoLeak(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		baseTime := time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(baseTime)

		stream, err := events.NewOperationStream(events.OperationStreamConfig{Buffer: 4})
		if err != nil {
			t.Fatalf("NewOperationStream: %v", err)
		}
		defer stream.Close()

		pump := newOrderedStreamPump(stream, 4, func() bool { return false }, clk)
		nursery, err := conc.NewNursery(ctx)
		if err != nil {
			t.Fatalf("NewNursery: %v", err)
		}
		if err := nursery.Go(pump.run); err != nil {
			t.Fatalf("nursery.Go: %v", err)
		}

		id := task.TaskID(100)
		for seq := uint64(1); seq <= 5000; seq++ {
			pump.enqueue(makeFloodEvent(t, baseTime, id, seq, seq%2 == 0))
		}
		synctest.Wait()

		pump.mu.Lock()
		queued, ringCap, maxCap := pump.count, len(pump.ring), pump.maxCap
		pump.mu.Unlock()
		if queued > maxCap || ringCap > maxCap {
			t.Fatalf("orderedStreamPump leaked beyond cap: count=%d len(ring)=%d maxCap=%d", queued, ringCap, maxCap)
		}

		finishStart := clk.Now()
		if err := pump.finishAndWait(ctx); err != nil {
			t.Fatalf("finishAndWait: %v", err)
		}
		if elapsed := clk.Since(finishStart); elapsed != 0 {
			t.Fatalf("finishAndWait blocked for %v with full no-consumer stream, want 0", elapsed)
		}
		if err := nursery.Close(); err != nil {
			t.Fatalf("nursery.Close: %v", err)
		}

		pump.mu.Lock()
		finalCount, finalRingNil := pump.count, pump.ring == nil
		pump.mu.Unlock()
		if finalCount != 0 || !finalRingNil {
			t.Fatalf("orderedStreamPump did not clear ring on exit: count=%d ringNil=%v", finalCount, finalRingNil)
		}
	})
}

func drainStreamSeqs(ctx context.Context, stream *events.OperationStream, out *[]uint64) error {
	for ev, iterErr := range stream.All(ctx) {
		if iterErr != nil {
			return iterErr
		}
		*out = append(*out, ev.Meta().Seq())
	}
	return nil
}

func TestOrderedStreamPump_ActiveConsumerExactFIFO(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		baseTime := time.Date(2026, 9, 10, 1, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(baseTime)

		stream, err := events.NewOperationStream(events.OperationStreamConfig{Buffer: 2})
		if err != nil {
			t.Fatalf("NewOperationStream: %v", err)
		}
		pump := newOrderedStreamPump(stream, 2, nil, clk)

		id := task.TaskID(101)
		const total = 60
		var received []uint64

		runErr := conc.RunWait(ctx, func(nctx context.Context, n *conc.Nursery) error {
			if err := n.Go(pump.run); err != nil {
				return err
			}
			if err := n.Go(func(cctx context.Context) error {
				return drainStreamSeqs(cctx, stream, &received)
			}); err != nil {
				return err
			}
			synctest.Wait()
			for seq := uint64(1); seq <= total; seq++ {
				pump.enqueue(makeFloodEvent(t, baseTime, id, seq, false))
			}
			if err := pump.finishAndWait(nctx); err != nil {
				return err
			}
			stream.Close()
			return nil
		})
		if runErr != nil {
			t.Fatalf("RunWait: %v", runErr)
		}
		if len(received) != total {
			t.Fatalf("received %d events, want %d", len(received), total)
		}
		for i, seq := range received {
			if seq != uint64(i+1) {
				t.Fatalf("FIFO mismatch at index %d: got seq %d, want %d", i, seq, i+1)
			}
		}
	})
}

type noopWhiteboxEngine struct{}

func (noopWhiteboxEngine) Protocol() task.Protocol { return task.ProtocolHTTP }
func (noopWhiteboxEngine) CanHandle(_ string) bool { return true }
func (noopWhiteboxEngine) Start(
	_ context.Context,
	_ *task.Task,
	_ option.EffectiveTaskOptions,
	_ ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	return noopWhiteboxSession{}, nil
}

type noopWhiteboxSession struct{}

var _ ports.FinalizedAwareSession = noopWhiteboxSession{}

func (noopWhiteboxSession) Pause(_ context.Context) error             { return nil }
func (noopWhiteboxSession) Cancel(_ context.Context) error            { return nil }
func (noopWhiteboxSession) UpdateOptions(_ ports.SessionUpdate) error { return nil }
func (noopWhiteboxSession) Snapshot() (task.TaskProgress, task.TaskLiveMetrics) {
	return task.TaskProgress{}, task.TaskLiveMetrics{}
}
func (noopWhiteboxSession) Peers() []ports.PeerInfo             { return nil }
func (noopWhiteboxSession) OnFinalized(_ []task.TaskFile) error { return nil }

func newWhiteboxScheduler(t *testing.T, domainResolver func([]string) option.DomainOptions) (*Scheduler, *sim.SimTaskRepo, *sim.SynctestClock) {
	t.Helper()
	clk := sim.NewSynctestClock(time.Date(2026, 9, 11, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	targetDir, err := pathalg.ParseLocalDirFor("/dl", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	_ = fs.EnsureRoot(targetDir, 0o755)
	sched, err := New(Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(701),
		Engines:          []ports.ProtocolEngine{noopWhiteboxEngine{}},
		DefaultTargetDir: targetDir,
		DomainResolver:   domainResolver,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return sched, repo, clk
}

func seedWhiteboxEntry(t *testing.T, s *Scheduler, repo *sim.SimTaskRepo, id task.TaskID, state task.TaskStateKind, completed int64) *taskEntry {
	t.Helper()
	targetDir, _ := pathalg.ParseLocalDirFor("/dl", pathalg.LocalPathFlavorPOSIX)
	tk := task.Task{
		ID:         id,
		Protocol:   task.ProtocolHTTP,
		State:      state,
		QueueOrder: 1,
		Name:       "wb.bin",
		URIs:       []string{"https://example.com/wb.bin"},
		TargetDir:  targetDir,
		Progress:   task.TaskProgress{TotalLength: 1000, CompletedLength: completed},
		CreatedAt:  s.cfg.clock.Now(),
		UpdatedAt:  s.cfg.clock.Now(),
	}
	if state == task.StateError {
		tk.ErrorKind = task.ErrorUnknown
	}
	if err := repo.CreateTask(context.Background(), &tk); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	st, err := fsm.RestoreState(state, tk.ErrorKind, tk.ErrorMessage)
	if err != nil {
		t.Fatalf("RestoreState: %v", err)
	}
	entry := &taskEntry{task: tk, fsmState: st}
	s.tasks[id] = entry
	return entry
}

func TestScheduler_StaleSessionStoppedCannotUnderflowOrOverwriteProgress(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, repo, _ := newWhiteboxScheduler(t, nil)
		defer func() {
			_ = s.Shutdown(ctx)
			_ = repo.Close()
		}()

		unit := &Scheduler{
			cfg:        s.cfg,
			tasks:      make(map[task.TaskID]*taskEntry),
			taskDrains: make(map[task.TaskID]*taskDrainState),
			runCtx:     s.runCtx,
		}
		entry := seedWhiteboxEntry(t, unit, repo, 5501, task.StatePaused, 800)
		entry.lastSessionGen = 2
		entry.activeSessionGen = 0
		unit.inFlightStops = 1
		unit.addStoppingSession(entry.task.ID, 2)

		unit.handleSessionStopped(ctrlSessionStopped{
			id:          entry.task.ID,
			gen:         1,
			hasSnapshot: true,
			snap:        task.TaskProgress{TotalLength: 1000, CompletedLength: 100},
		})
		if unit.inFlightStops != 1 || !unit.isTaskDraining(entry.task.ID) {
			t.Fatalf("stale gen-1 underflowed stop state: inFlightStops=%d draining=%v",
				unit.inFlightStops, unit.isTaskDraining(entry.task.ID))
		}
		if entry.task.Progress.CompletedLength != 800 {
			t.Fatalf("stale gen-1 snapshot overwrote progress: got %d, want 800", entry.task.Progress.CompletedLength)
		}

		unit.handleSessionStopped(ctrlSessionStopped{
			id:          entry.task.ID,
			gen:         2,
			hasSnapshot: true,
			snap:        task.TaskProgress{TotalLength: 1000, CompletedLength: 900},
		})
		if unit.inFlightStops != 0 || unit.isTaskDraining(entry.task.ID) {
			t.Fatalf("gen-2 stopped did not clear drain state: inFlightStops=%d draining=%v",
				unit.inFlightStops, unit.isTaskDraining(entry.task.ID))
		}
		if entry.task.Progress.CompletedLength != 900 {
			t.Fatalf("gen-2 snapshot not applied: got %d, want 900", entry.task.Progress.CompletedLength)
		}
	})
}

func startCaptureSessionErrorActor(t *testing.T, ctx context.Context) (*actor.DualActor[schedReq, schedCtrl], <-chan ctrlSessionError, func()) {
	t.Helper()
	sentCh := make(chan ctrlSessionError, 4)
	captureActor, err := actor.NewDualActor(actor.DualActorConfig[schedReq, schedCtrl]{
		AcquireBuffer: 8,
		OnRequest:     func(schedReq) {},
		OnControl: func(ctrl schedCtrl) {
			if ce, ok := ctrl.(ctrlSessionError); ok {
				sentCh <- ce
			}
		},
		OnDrainRequest: func(schedReq) {},
	})
	if err != nil {
		t.Fatalf("NewDualActor: %v", err)
	}
	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	if err := nursery.Go(func(runCtx context.Context) error {
		_ = captureActor.Run(runCtx)
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go: %v", err)
	}
	cleanup := func() {
		captureActor.Stop()
		<-captureActor.Done()
		_ = nursery.Close()
	}
	return captureActor, sentCh, cleanup
}

func TestScheduler_HandleSessionErrorRejectsZeroGenAndStaleStartupGen(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		failResolve := true
		s, repo, _ := newWhiteboxScheduler(t, func(_ []string) option.DomainOptions {
			if failResolve {
				return option.DomainOptions{Split: algebraic.Some(-1)}
			}
			return option.DomainOptions{}
		})
		defer func() {
			_ = s.Shutdown(ctx)
			_ = repo.Close()
		}()

		captureActor, sentCh, stopCapture := startCaptureSessionErrorActor(t, ctx)
		defer stopCapture()

		unit := &Scheduler{
			cfg:        s.cfg,
			actor:      captureActor,
			tasks:      make(map[task.TaskID]*taskEntry),
			taskDrains: make(map[task.TaskID]*taskDrainState),
			runCtx:     s.runCtx,
		}
		entry := seedWhiteboxEntry(t, unit, repo, 7701, task.StateResolving, 0)

		unit.execStartSession(entry)
		gen1 := entry.activeSessionGen
		sent1 := <-sentCh
		if gen1 == 0 || sent1.gen != gen1 {
			t.Fatalf("resolveTaskOptions failure gen=(entry=%d, sent=%d), want equal non-zero", gen1, sent1.gen)
		}

		failResolve = false
		unit.cfg.engines = nil
		unit.execStartSession(entry)
		gen2 := entry.activeSessionGen
		sent2 := <-sentCh
		if gen2 <= gen1 || sent2.gen != gen2 {
			t.Fatalf("findEngineForTask failure gen=(entry=%d, sent=%d), want equal > %d", gen2, sent2.gen, gen1)
		}

		gen3 := gen2 + 1
		entry.activeSessionGen = gen3
		entry.lastSessionGen = gen3
		staleMsgs := []ctrlSessionError{
			sent1,
			sent2,
			{id: entry.task.ID, gen: 0, kind: task.ErrorUnknown, err: errors.New("zero-gen bypass attempt")},
		}
		for _, stale := range staleMsgs {
			unit.handleSessionError(stale)
			if entry.task.State != task.StateResolving || entry.activeSessionGen != gen3 {
				t.Fatalf("stale/zero error (gen=%d) killed gen3: state=%s activeGen=%d",
					stale.gen, entry.task.State, entry.activeSessionGen)
			}
		}

		unit.handleSessionError(ctrlSessionError{
			id:   entry.task.ID,
			gen:  gen3,
			kind: task.ErrorUnknown,
			err:  errors.New("real gen3 error"),
		})
		if entry.task.State != task.StateError {
			t.Fatalf("matching gen3 error state = %s, want error", entry.task.State)
		}
	})
}

func makeCompletedEvent(t *testing.T, baseTime time.Time, id task.TaskID, seq uint64) events.Event {
	t.Helper()
	meta, err := events.NewEventMeta(seq, baseTime.Add(time.Duration(seq)*time.Millisecond))
	if err != nil {
		t.Fatalf("NewEventMeta: %v", err)
	}
	ev, err := events.NewTaskCompleted(meta, id)
	if err != nil {
		t.Fatalf("NewTaskCompleted(%d): %v", seq, err)
	}
	return ev
}

func enqueueBurstTasks(t *testing.T, pump *orderedStreamPump, baseTime time.Time, numTasks int) []uint64 {
	t.Helper()
	expectedStateSeqs := make([]uint64, 0, numTasks*2)
	var seq uint64
	for i := range numTasks {
		id := task.TaskID(10000 + i)
		seq++
		pump.enqueue(makeFloodEvent(t, baseTime, id, seq, false))
		expectedStateSeqs = append(expectedStateSeqs, seq)

		seq++
		meta1, _ := events.NewEventMeta(seq, baseTime.Add(time.Duration(seq)*time.Millisecond))
		p1, _ := events.NewTaskProgressUpdated(meta1, id, events.ProgressSnapshot{TotalLength: 1000, CompletedLength: 500})
		pump.enqueue(p1)

		seq++
		meta2, _ := events.NewEventMeta(seq, baseTime.Add(time.Duration(seq)*time.Millisecond))
		p2, _ := events.NewTaskProgressUpdated(meta2, id, events.ProgressSnapshot{TotalLength: 1000, CompletedLength: 1000})
		pump.enqueue(p2)

		seq++
		pump.enqueue(makeCompletedEvent(t, baseTime, id, seq))
		expectedStateSeqs = append(expectedStateSeqs, seq)
	}
	return expectedStateSeqs
}

type burstDrainResult struct {
	stateSeqs                []uint64
	terminalWithoutFinalProg int
}

func drainBurstStream(ctx context.Context, stream *events.OperationStream, numTasks int, out *burstDrainResult) error {
	progressBeforeTerminal := make(map[task.TaskID]int64, numTasks)
	for ev, iterErr := range stream.All(ctx) {
		if iterErr != nil {
			return iterErr
		}
		if p, ok := ev.(*events.TaskProgressUpdated); ok {
			progressBeforeTerminal[p.TaskID()] = p.Progress().CompletedLength
			continue
		}
		if ev.Kind() == events.EventKindTaskCompleted && progressBeforeTerminal[ev.TaskID()] != 1000 {
			out.terminalWithoutFinalProg++
		}
		if ev.Backpressure() == events.BackpressureBlockWithContext {
			out.stateSeqs = append(out.stateSeqs, ev.Meta().Seq())
		}
	}
	return nil
}

func assertExactSeqOrder(t *testing.T, got, want []uint64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("received %d state events, want %d (zero loss)", len(got), len(want))
	}
	for i, wantSeq := range want {
		if got[i] != wantSeq {
			t.Fatalf("state FIFO mismatch at %d: got seq %d, want %d", i, got[i], wantSeq)
		}
	}
}

func TestOrderedStreamPump_ActiveConsumerBurstOverMaxCapLosslessFIFO(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		baseTime := time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(baseTime)

		stream, err := events.NewOperationStream(events.OperationStreamConfig{Buffer: 2})
		if err != nil {
			t.Fatalf("NewOperationStream: %v", err)
		}
		pump := newOrderedStreamPump(stream, 2, func() bool { return true }, clk)

		const numTasks = 1200
		var expectedStateSeqs []uint64
		var res burstDrainResult

		runErr := conc.RunWait(ctx, func(nctx context.Context, n *conc.Nursery) error {
			if err := n.Go(pump.run); err != nil {
				return err
			}
			expectedStateSeqs = enqueueBurstTasks(t, pump, baseTime, numTasks)
			synctest.Wait()

			pump.mu.Lock()
			peakCount, maxCap := pump.count, pump.maxCap
			pump.mu.Unlock()
			if peakCount <= maxCap {
				t.Fatalf("expected active-consumer burst to grow beyond maxCap=%d, got count=%d", maxCap, peakCount)
			}

			if err := n.Go(func(cctx context.Context) error {
				return drainBurstStream(cctx, stream, numTasks, &res)
			}); err != nil {
				return err
			}

			if err := pump.finishAndWait(nctx); err != nil {
				return err
			}
			stream.Close()
			return nil
		})
		if runErr != nil {
			t.Fatalf("RunWait: %v", runErr)
		}
		assertExactSeqOrder(t, res.stateSeqs, expectedStateSeqs)
		if res.terminalWithoutFinalProg != 0 {
			t.Fatalf("%d tasks reached terminal without pre-terminal progress=1000", res.terminalWithoutFinalProg)
		}
		pump.mu.Lock()
		finalCount, ringNil := pump.count, pump.ring == nil
		pump.mu.Unlock()
		if finalCount != 0 || !ringNil {
			t.Fatalf("ring did not shrink back to nil when empty: count=%d ringNil=%v", finalCount, ringNil)
		}
	})
}

func TestOrderedStreamPump_EarlyStreamClosePreventsDeadPumpQueueRefill(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("EarlyStreamCloseBlocksSubsequentEnqueue", testEarlyStreamCloseBlocksSubsequentEnqueue)
	t.Run("ClosedStreamFastAbortsWhenStreamCapZero", testClosedStreamFastAbortsWhenStreamCapZero)
	t.Run("IdleEmitCtxCancelSetsAbortAndBlocksRefill", testIdleEmitCtxCancelSetsAbortAndBlocksRefill)
}

func testEarlyStreamCloseBlocksSubsequentEnqueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		baseTime := time.Date(2026, 9, 13, 0, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(baseTime)

		stream, err := events.NewOperationStream(events.OperationStreamConfig{Buffer: 2})
		if err != nil {
			t.Fatalf("NewOperationStream: %v", err)
		}
		pump := newOrderedStreamPump(stream, 2, func() bool { return true }, clk)
		nursery, err := conc.NewNursery(ctx)
		if err != nil {
			t.Fatalf("NewNursery: %v", err)
		}
		if err := nursery.Go(pump.run); err != nil {
			t.Fatalf("nursery.Go: %v", err)
		}

		id := task.TaskID(200)
		for seq := uint64(1); seq <= 5; seq++ {
			pump.enqueue(makeFloodEvent(t, baseTime, id, seq, false))
		}
		synctest.Wait()

		stream.Close()
		<-pump.doneCh

		for seq := uint64(6); seq <= 25; seq++ {
			pump.enqueue(makeFloodEvent(t, baseTime, id, seq, seq%2 == 0))
		}
		pump.mu.Lock()
		aborted, count, ringNil := pump.abort, pump.count, pump.ring == nil
		pump.mu.Unlock()
		if !aborted || count != 0 || !ringNil {
			t.Fatalf("after early stream.Close + enqueue: abort=%v count=%d ringNil=%v, want (true, 0, true)",
				aborted, count, ringNil)
		}

		if err := pump.finishAndWait(ctx); err != nil {
			t.Fatalf("finishAndWait on dead pump: %v", err)
		}
		if err := nursery.Close(); err != nil {
			t.Fatalf("nursery.Close: %v", err)
		}
		pump.mu.Lock()
		count, ringNil = pump.count, pump.ring == nil
		pump.mu.Unlock()
		if count != 0 || !ringNil {
			t.Fatalf("after finishAndWait on dead pump: count=%d ringNil=%v, want (0, true)", count, ringNil)
		}
	})
}

func testClosedStreamFastAbortsWhenStreamCapZero(t *testing.T) {
	stream, err := events.NewOperationStream(events.OperationStreamConfig{Buffer: 1})
	if err != nil {
		t.Fatalf("NewOperationStream: %v", err)
	}
	pump := newOrderedStreamPump(stream, 0, func() bool { return false }, nil)
	pump.mu.Lock()
	before := pump.isFullWithNoConsumerLocked()
	pump.mu.Unlock()
	if before {
		t.Fatal("open stream with streamCap=0 must not report full/closed")
	}
	stream.Close()
	pump.mu.Lock()
	after := pump.isFullWithNoConsumerLocked()
	pump.mu.Unlock()
	if !after {
		t.Fatal("closed stream with streamCap=0 must fast-abort (isFullWithNoConsumerLocked=true)")
	}
}

func testIdleEmitCtxCancelSetsAbortAndBlocksRefill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		baseTime := time.Date(2026, 9, 13, 1, 0, 0, 0, time.UTC)
		clk := sim.NewSynctestClock(baseTime)
		stream, err := events.NewOperationStream(events.OperationStreamConfig{Buffer: 2})
		if err != nil {
			t.Fatalf("NewOperationStream: %v", err)
		}
		defer stream.Close()

		pump := newOrderedStreamPump(stream, 2, func() bool { return true }, clk)
		runCtx, runCancel := context.WithCancel(context.Background())
		nursery, err := conc.NewNursery(runCtx)
		if err != nil {
			t.Fatalf("NewNursery: %v", err)
		}
		if err := nursery.Go(pump.run); err != nil {
			t.Fatalf("nursery.Go: %v", err)
		}
		synctest.Wait()

		runCancel()
		<-pump.doneCh
		if err := nursery.Close(); err != nil {
			t.Fatalf("nursery.Close: %v", err)
		}

		id := task.TaskID(201)
		pump.enqueue(makeFloodEvent(t, baseTime, id, 1, false))
		pump.mu.Lock()
		aborted, count, ringNil := pump.abort, pump.count, pump.ring == nil
		pump.mu.Unlock()
		if !aborted || count != 0 || !ringNil {
			t.Fatalf("after idle cancel + enqueue: abort=%v count=%d ringNil=%v, want (true, 0, true)",
				aborted, count, ringNil)
		}
	})
}

func TestScheduler_ShutdownSessionStoppedDoesNotOverwriteVerifyingOrSeeding(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, repo, _ := newWhiteboxScheduler(t, nil)
		defer func() {
			_ = s.Shutdown(ctx)
			_ = repo.Close()
		}()

		unit := &Scheduler{
			cfg:        s.cfg,
			tasks:      make(map[task.TaskID]*taskEntry),
			taskDrains: make(map[task.TaskID]*taskDrainState),
			runCtx:     s.runCtx,
		}
		entryVerify := seedWhiteboxEntry(t, unit, repo, 5601, task.StateVerifying, 1000)
		entryVerify.lastSessionGen = 1
		entryVerify.activeSessionGen = 0

		entrySeed := seedWhiteboxEntry(t, unit, repo, 5602, task.StateSeeding, 1000)
		entrySeed.lastSessionGen = 2
		entrySeed.activeSessionGen = 0

		entryPaused := seedWhiteboxEntry(t, unit, repo, 5603, task.StatePaused, 500)
		entryPaused.lastSessionGen = 3
		entryPaused.activeSessionGen = 0

		entrySyncFail := seedWhiteboxEntry(t, unit, repo, 5604, task.StateResolving, 0)
		entrySyncFail.activeSessionGen = 4
		entrySyncFail.lastSessionGen = 4

		unit.handleBeginShutdown(ctx)
		if entrySyncFail.activeSessionGen != 0 {
			t.Fatalf("handleBeginShutdown left activeSessionGen=%d on sessionless entry, want 0",
				entrySyncFail.activeSessionGen)
		}

		unit.inFlightStops = 3
		unit.addStoppingSession(entryVerify.task.ID, 1)
		unit.addStoppingSession(entrySeed.task.ID, 2)
		unit.addStoppingSession(entryPaused.task.ID, 3)

		unit.handleSessionStopped(ctrlSessionStopped{
			id:          entryVerify.task.ID,
			gen:         1,
			hasSnapshot: true,
			snap:        task.TaskProgress{TotalLength: 1000, CompletedLength: 111},
		})
		unit.handleSessionStopped(ctrlSessionStopped{
			id:          entrySeed.task.ID,
			gen:         2,
			hasSnapshot: true,
			snap:        task.TaskProgress{TotalLength: 1000, CompletedLength: 222},
		})
		unit.handleSessionStopped(ctrlSessionStopped{
			id:          entryPaused.task.ID,
			gen:         3,
			hasSnapshot: true,
			snap:        task.TaskProgress{TotalLength: 1000, CompletedLength: 777},
		})

		if entryVerify.task.Progress.CompletedLength != 1000 || entryVerify.dirtyProgress {
			t.Fatalf("StateVerifying corrupted by pause snapshot: completed=%d dirty=%v, want (1000, false)",
				entryVerify.task.Progress.CompletedLength, entryVerify.dirtyProgress)
		}
		if entrySeed.task.Progress.CompletedLength != 1000 || entrySeed.dirtyProgress {
			t.Fatalf("StateSeeding corrupted by pause snapshot: completed=%d dirty=%v, want (1000, false)",
				entrySeed.task.Progress.CompletedLength, entrySeed.dirtyProgress)
		}
		if entryPaused.task.Progress.CompletedLength != 777 {
			t.Fatalf("StatePaused did not receive legitimate pause snapshot: completed=%d, want 777",
				entryPaused.task.Progress.CompletedLength)
		}
	})
}

type noopBTEngine struct{}

func (noopBTEngine) Protocol() task.Protocol { return task.ProtocolBitTorrent }
func (noopBTEngine) CanHandle(_ string) bool { return true }
func (noopBTEngine) Start(
	_ context.Context,
	_ *task.Task,
	_ option.EffectiveTaskOptions,
	_ ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	return noopWhiteboxSession{}, nil
}

func TestScheduler_RetrySessionlessSeedingPreservesPendingFlagWhileDraining(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, repo, clk := newWhiteboxScheduler(t, nil)
		defer func() {
			_ = s.Shutdown(ctx)
			_ = repo.Close()
		}()

		captureActor, _, stopCapture := startCaptureSessionErrorActor(t, ctx)
		defer stopCapture()
		workerNursery, err := conc.NewNursery(ctx)
		if err != nil {
			t.Fatalf("NewNursery: %v", err)
		}
		defer func() { _ = workerNursery.Close() }()

		cfg := s.cfg
		cfg.engines = []ports.ProtocolEngine{noopBTEngine{}}
		cfg.autoResumeOnBootstrap = true
		unit := &Scheduler{
			cfg:                 cfg,
			actor:               captureActor,
			workerNursery:       workerNursery,
			tasks:               make(map[task.TaskID]*taskEntry),
			taskDrains:          make(map[task.TaskID]*taskDrainState),
			globalOpts:          s.globalOpts,
			runCtx:              s.runCtx,
			seedingRetryPending: true,
		}

		entry := seedWhiteboxEntry(t, unit, repo, 6201, task.StateSeeding, 1000)
		entry.task.Protocol = task.ProtocolBitTorrent
		entry.task.CompletedAt = algebraic.Some(clk.Now())
		if err := repo.UpdateTask(ctx, &entry.task); err != nil {
			t.Fatalf("UpdateTask: %v", err)
		}
		unit.addStoppingSession(entry.task.ID, 1)

		unit.retryPendingSchedule()
		if !unit.seedingRetryPending {
			t.Fatal("seedingRetryPending was prematurely cleared while sessionless seeding task was draining")
		}
		if entry.task.State != task.StateSeeding || entry.activeSessionGen != 0 {
			t.Fatalf("draining task should not have restarted yet: state=%s activeGen=%d",
				entry.task.State, entry.activeSessionGen)
		}

		unit.removeStoppingSession(entry.task.ID, 1)
		var failOnce atomic.Bool
		failOnce.Store(true)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask && failOnce.Swap(false) {
				return errors.New("transient db busy")
			}
			return nil
		})
		unit.retryPendingSchedule()
		if !unit.seedingRetryPending {
			t.Fatal("seedingRetryPending must stay true after transient reconcile error")
		}

		unit.retryPendingSchedule()
		if unit.seedingRetryPending {
			t.Fatal("seedingRetryPending should clear once all sessionless seeding tasks recover")
		}
		if entry.task.State != task.StateSeeding || entry.activeSessionGen == 0 {
			t.Fatalf("recovered BT seeding task state=%s activeGen=%d, want (seeding, >0)",
				entry.task.State, entry.activeSessionGen)
		}
		synctest.Wait()
	})
}

type blockingCancelWhiteboxSession struct {
	cancelGate chan struct{}
	canceled   atomic.Bool
}

func (s *blockingCancelWhiteboxSession) Pause(_ context.Context) error { return nil }
func (s *blockingCancelWhiteboxSession) Cancel(ctx context.Context) error {
	s.canceled.Store(true)
	select {
	case <-s.cancelGate:
	case <-ctx.Done():
	}
	return nil
}
func (s *blockingCancelWhiteboxSession) UpdateOptions(_ ports.SessionUpdate) error { return nil }
func (s *blockingCancelWhiteboxSession) Snapshot() (task.TaskProgress, task.TaskLiveMetrics) {
	return task.TaskProgress{TotalLength: 1000, CompletedLength: 50}, task.TaskLiveMetrics{}
}
func (s *blockingCancelWhiteboxSession) Peers() []ports.PeerInfo { return nil }

func startCaptureStoppedActor(t *testing.T, ctx context.Context) (*actor.DualActor[schedReq, schedCtrl], <-chan ctrlSessionStopped, func()) {
	t.Helper()
	stoppedCh := make(chan ctrlSessionStopped, 4)
	captureActor, err := actor.NewDualActor(actor.DualActorConfig[schedReq, schedCtrl]{
		AcquireBuffer: 8,
		OnRequest:     func(schedReq) {},
		OnControl: func(ctrl schedCtrl) {
			if cs, ok := ctrl.(ctrlSessionStopped); ok {
				stoppedCh <- cs
			}
		},
		OnDrainRequest: func(schedReq) {},
	})
	if err != nil {
		t.Fatalf("NewDualActor: %v", err)
	}
	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	if err := nursery.Go(func(runCtx context.Context) error {
		_ = captureActor.Run(runCtx)
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go: %v", err)
	}
	cleanup := func() {
		captureActor.Stop()
		<-captureActor.Done()
		_ = nursery.Close()
	}
	return captureActor, stoppedCh, cleanup
}

func TestScheduler_HandleSessionStartedPreservesEvictedGenAcrossStopHandoff(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, repo, _ := newWhiteboxScheduler(t, nil)
		defer func() {
			_ = s.Shutdown(ctx)
			_ = repo.Close()
		}()

		captureActor, stoppedCh, stopCapture := startCaptureStoppedActor(t, ctx)
		defer stopCapture()
		workerNursery, err := conc.NewNursery(ctx)
		if err != nil {
			t.Fatalf("NewNursery: %v", err)
		}
		defer func() { _ = workerNursery.Close() }()

		unit := &Scheduler{
			cfg:           s.cfg,
			actor:         captureActor,
			workerNursery: workerNursery,
			tasks:         make(map[task.TaskID]*taskEntry),
			taskDrains:    make(map[task.TaskID]*taskDrainState),
			runCtx:        s.runCtx,
		}

		evictedEntry := seedWhiteboxEntry(t, unit, repo, 6601, task.StateError, 400)
		delete(unit.tasks, evictedEntry.task.ID)

		unit.inFlightStarts = 1
		unit.addInFlightStart(evictedEntry.task.ID, 1)
		unit.taskDrains[evictedEntry.task.ID].evictedGen = 1

		blockingSess := &blockingCancelWhiteboxSession{cancelGate: make(chan struct{})}
		unit.handleSessionStarted(ctrlSessionStarted{
			id:   evictedEntry.task.ID,
			gen:  1,
			sess: blockingSess,
		})

		d, exists := unit.taskDrains[evictedEntry.task.ID]
		if !exists || d.evictedGen != 1 || !unit.isEvictedGen(evictedEntry.task.ID, 1) {
			t.Fatalf("evictedGen lost across start->stop handoff: exists=%v drain=%+v", exists, d)
		}
		if len(d.inFlightStarts) != 0 || len(d.stoppingSessions) != 1 {
			t.Fatalf("unexpected drain maps after start->stop handoff: inFlight=%d stopping=%d",
				len(d.inFlightStarts), len(d.stoppingSessions))
		}
		reloaded, err := unit.lookupOrLoadEntry(ctx, evictedEntry.task.ID)
		if err != nil {
			t.Fatalf("lookupOrLoadEntry: %v", err)
		}
		if reloaded.evictedGen != 1 || reloaded.lastSessionGen != 1 {
			t.Fatalf("reloaded entry lost evictedGen/lastSessionGen: (%d, %d), want (1, 1)",
				reloaded.evictedGen, reloaded.lastSessionGen)
		}

		close(blockingSess.cancelGate)
		stoppedMsg := <-stoppedCh
		unit.handleSessionStopped(stoppedMsg)
		if !blockingSess.canceled.Load() || unit.inFlightStops != 0 || unit.isTaskDraining(evictedEntry.task.ID) {
			t.Fatalf("stopping session did not drain cleanly: canceled=%v inFlightStops=%d draining=%v",
				blockingSess.canceled.Load(), unit.inFlightStops, unit.isTaskDraining(evictedEntry.task.ID))
		}
	})
}

func TestScheduler_ExecPersistStateClearsVerifiedLengthAndNonErrorErrorKind(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		s, repo, _ := newWhiteboxScheduler(t, nil)
		defer func() {
			_ = s.Shutdown(ctx)
			_ = repo.Close()
		}()

		unit := &Scheduler{
			cfg:        s.cfg,
			tasks:      make(map[task.TaskID]*taskEntry),
			taskDrains: make(map[task.TaskID]*taskDrainState),
			runCtx:     s.runCtx,
		}
		entry := seedWhiteboxEntry(t, unit, repo, 6610, task.StateVerifying, 1000)
		entry.task.Metrics.VerifiedLength = 512
		entry.task.Metrics.DownloadSpeed = 999

		if err := unit.execPersistState(entry, fsm.NewPausedState()); err != nil {
			t.Fatalf("execPersistState(Paused): %v", err)
		}
		if !entry.task.Metrics.IsZero() {
			t.Fatalf("Paused state metrics = %+v, want zero", entry.task.Metrics)
		}

		errSt, err := fsm.RestoreState(task.StateError, task.ErrorNetwork, "network failure")
		if err != nil {
			t.Fatalf("RestoreState(Error): %v", err)
		}
		if err := unit.execPersistState(entry, errSt); err != nil {
			t.Fatalf("execPersistState(Error): %v", err)
		}
		if entry.task.ErrorKind != task.ErrorNetwork || entry.task.ErrorMessage != "network failure" {
			t.Fatalf("Error state = (%v, %q), want (ErrorNetwork, network failure)", entry.task.ErrorKind, entry.task.ErrorMessage)
		}

		if err := unit.execPersistState(entry, fsm.NewPendingState()); err != nil {
			t.Fatalf("execPersistState(Pending): %v", err)
		}
		if entry.task.ErrorKind != task.ErrorNone || entry.task.ErrorMessage != "" {
			t.Fatalf("Pending state error fields = (%v, %q), want (ErrorNone, empty)", entry.task.ErrorKind, entry.task.ErrorMessage)
		}
	})
}
