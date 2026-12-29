package rangesteal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/foundation/actor"
	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

func TestRegression_TerminalActorStopSetsPhaseStoppingAgainstQueuedStop(t *testing.T) {
	tests := []struct {
		name  string
		setup func(s *Session)
		ctrl  actorCtrl
	}{
		{
			name: "HandlePauseFlushDone",
			setup: func(s *Session) {
				s.flushingInFlight = true
			},
			ctrl: &ctrlPauseFlushDone{err: nil},
		},
		{
			name: "HandleFlushDoneTerminal",
			setup: func(s *Session) {
				s.flushingInFlight = true
			},
			ctrl: &ctrlFlushDone{gen: 1, err: nil},
		},
		{
			name: "MaybeStartTerminalFlushNoSink",
			setup: func(s *Session) {
				s.liveWorkers = map[int]struct{}{1: {}}
				s.sink = nil
			},
			ctrl: &ctrlWorkerExit{workerID: 1},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defer goleak.VerifyNone(t)
			runQueuedStopAfterTerminalActorStopCase(t, tc.setup, tc.ctrl)
		})
	}
}

func runQueuedStopAfterTerminalActorStopCase(t *testing.T, setup func(*Session), terminalCtrl actorCtrl) {
	t.Helper()
	gateEntered := make(chan struct{})
	releaseGate := make(chan struct{})

	s := &Session{
		phase:         phaseErrorFlushing,
		outcome:       outcomeError,
		termKind:      errorKindFor(ports.ErrLinkExpired),
		termErr:       ports.ErrLinkExpired,
		activeWorkers: make(map[int]*workerState),
		liveWorkers:   make(map[int]struct{}),
		initialized:   true,
	}
	setup(s)

	act, err := actor.NewDualActor(actor.DualActorConfig[actorReq, actorCtrl]{
		AcquireBuffer: 4,
		OnRequest: func(req actorReq) {
			close(gateEntered)
			<-releaseGate
			s.handleDrainRequest(req)
		},
		OnControl:      s.handleControl,
		OnDrainRequest: s.handleDrainRequest,
	})
	if err != nil {
		t.Fatalf("NewDualActor: %v", err)
	}
	s.actor = act

	runErr := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(runCtx context.Context) error {
			return s.actor.Run(runCtx)
		}); goErr != nil {
			return goErr
		}
		reply := make(chan sliceGrant, 1)
		if sendErr := s.actor.SendAcquire(ctx, actorReq{workerID: 99, reply: reply}); sendErr != nil {
			return sendErr
		}
		<-gateEntered

		if !s.actor.SendControl(terminalCtrl) {
			t.Fatal("SendControl(terminalCtrl) returned false")
		}
		if !s.actor.SendControl(&ctrlStop{pause: true, ctx: ctx}) {
			t.Fatal("SendControl(ctrlStop) returned false")
		}
		close(releaseGate)
		<-s.actor.Done()
		return nil
	})
	if runErr != nil {
		t.Fatalf("RunWait: %v", runErr)
	}
	if s.phase != phaseStopping {
		t.Fatalf("phase = %v, want phaseStopping (%v)", s.phase, phaseStopping)
	}
	if s.outcome != outcomeError || !errors.Is(s.termErr, ports.ErrLinkExpired) {
		t.Fatalf("outcome = (%v, %v), want (outcomeError, ErrLinkExpired)", s.outcome, s.termErr)
	}
}

func mustIntervalSet(t *testing.T, ranges ...interval.Range) interval.Set {
	t.Helper()
	set, err := interval.New(ranges...)
	if err != nil {
		t.Fatalf("interval.New(%v): %v", ranges, err)
	}
	return set
}

func runQueuedControlsThroughDualActor(t *testing.T, s *Session, ctrls ...actorCtrl) {
	t.Helper()
	gateEntered := make(chan struct{})
	releaseGate := make(chan struct{})

	act, err := actor.NewDualActor(actor.DualActorConfig[actorReq, actorCtrl]{
		AcquireBuffer: 4,
		OnRequest: func(req actorReq) {
			close(gateEntered)
			<-releaseGate
			s.handleDrainRequest(req)
		},
		OnControl:      s.handleControl,
		OnDrainRequest: s.handleDrainRequest,
	})
	if err != nil {
		t.Fatalf("NewDualActor: %v", err)
	}
	s.actor = act

	runErr := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if goErr := n.Go(func(runCtx context.Context) error {
			return s.actor.Run(runCtx)
		}); goErr != nil {
			return goErr
		}
		reply := make(chan sliceGrant, 1)
		if sendErr := s.actor.SendAcquire(ctx, actorReq{workerID: 99, reply: reply}); sendErr != nil {
			return sendErr
		}
		<-gateEntered

		for i, c := range ctrls {
			if !s.actor.SendControl(c) {
				t.Fatalf("SendControl(ctrls[%d]) returned false", i)
			}
		}
		close(releaseGate)
		<-s.actor.Done()
		return nil
	})
	if runErr != nil {
		t.Fatalf("RunWait: %v", runErr)
	}
}

func TestRegression_PhaseStoppingIgnoresLateAckFlushedAndAckDurable(t *testing.T) {
	t.Run("LateAckFlushedAfterPauseFlushDonePreservesFlushedLEQDurable", testLateAckFlushedAfterPauseFlushDone)
	t.Run("LateAckFlushedAndAckDurableAfterCancelIgnoredWithSyncCleanup", testLateAckFlushedAndAckDurableAfterCancel)
	t.Run("LateAckFlushedAndAckDurableAfterCompletionFlush", testLateAckFlushedAndAckDurableAfterCompletionFlush)
}

func testLateAckFlushedAfterPauseFlushDone(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := sim.NewManualClock(time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC))
	want50 := mustIntervalSet(t, interval.Range{Start: 0, End: 50})
	want100 := mustIntervalSet(t, interval.Range{Start: 0, End: 100})
	mirrors := newMirrorPool([]string{"https://a.test/f"}, clk)
	mirrors.consecutiveTransient = 3

	s := &Session{
		phase:            phasePausing,
		outcome:          outcomePaused,
		totalLength:      1000,
		rangedMode:       true,
		flushedSegments:  want100,
		durableSegments:  want50,
		flushingInFlight: true,
		mirrors:          mirrors,
		activeWorkers:    make(map[int]*workerState),
		liveWorkers:      make(map[int]struct{}),
		progressNotifyCh: make(chan struct{}, 1),
		initialized:      true,
	}

	runQueuedControlsThroughDualActor(t, s,
		&ctrlPauseFlushDone{err: nil},
		&ctrlAckFlushed{offset: 100, length: 50},
	)

	if s.phase != phaseStopping {
		t.Fatalf("phase = %v, want phaseStopping", s.phase)
	}
	if !s.flushedSegments.Equal(want100) || !s.durableSegments.Equal(want100) {
		t.Fatalf("late ctrlAckFlushed mutated stopping state: flushed=%v durable=%v, want both=%v",
			s.flushedSegments.Ranges(), s.durableSegments.Ranges(), want100.Ranges())
	}
	if s.flushedSegments.TotalCovered() > s.durableSegments.TotalCovered() {
		t.Fatalf("violated flushedSegments <= durableSegments: flushed=%d durable=%d",
			s.flushedSegments.TotalCovered(), s.durableSegments.TotalCovered())
	}
	if s.mirrors.consecutiveTransient != 3 {
		t.Fatalf("late ctrlAckFlushed reset mirror consecutiveTransient=%d, want 3", s.mirrors.consecutiveTransient)
	}
	if snap, metrics := s.Snapshot(); snap.CompletedLength != 100 || !snap.Segments.Equal(want100) || !metrics.IsZero() {
		t.Fatalf("terminal snapshot mutated: %+v metrics=%+v", snap, metrics)
	}
}

func testLateAckFlushedAndAckDurableAfterCancel(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := sim.NewManualClock(time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC))
	want50 := mustIntervalSet(t, interval.Range{Start: 0, End: 50})
	want100 := mustIntervalSet(t, interval.Range{Start: 0, End: 100})
	syncCtx, syncCancel := context.WithCancel(context.Background())
	defer syncCancel()

	s := &Session{
		phase:            phaseTransferring,
		totalLength:      1000,
		rangedMode:       true,
		flushedSegments:  want100,
		durableSegments:  want50,
		syncInFlight:     true,
		syncGen:          7,
		syncCancel:       syncCancel,
		mirrors:          newMirrorPool([]string{"https://a.test/f"}, clk),
		activeWorkers:    make(map[int]*workerState),
		liveWorkers:      make(map[int]struct{}),
		progressNotifyCh: make(chan struct{}, 1),
		initialized:      true,
	}

	runQueuedControlsThroughDualActor(t, s,
		&ctrlStop{pause: false, ctx: context.Background()},
		&ctrlAckFlushed{offset: 100, length: 50},
		&ctrlAckDurable{gen: 7, segments: want100, err: nil},
	)

	if syncCtx.Err() == nil {
		t.Fatal("cancel did not cancel in-flight sync context")
	}
	if s.phase != phaseStopping || s.outcome != outcomeCanceled {
		t.Fatalf("phase/outcome = (%v, %v), want (phaseStopping, outcomeCanceled)", s.phase, s.outcome)
	}
	if s.syncInFlight || s.syncCancel != nil {
		t.Fatalf("handleAckDurable did not clean up syncInFlight=%v syncCancel=%v", s.syncInFlight, s.syncCancel != nil)
	}
	if !s.flushedSegments.Equal(want100) {
		t.Fatalf("late ctrlAckFlushed mutated flushedSegments=%v, want %v", s.flushedSegments.Ranges(), want100.Ranges())
	}
	if !s.durableSegments.Equal(want50) {
		t.Fatalf("late ctrlAckDurable mutated durableSegments=%v, want %v", s.durableSegments.Ranges(), want50.Ranges())
	}
	if snap, metrics := s.Snapshot(); snap.CompletedLength != 50 || !snap.Segments.Equal(want50) || !metrics.IsZero() {
		t.Fatalf("terminal snapshot mutated: completed=%d segs=%v metrics=%+v, want (50, %v, zero)",
			snap.CompletedLength, snap.Segments.Ranges(), metrics, want50.Ranges())
	}
	if len(s.progressNotifyCh) != 0 {
		t.Fatal("late ctrlAckDurable emitted progressNotifyCh notification in phaseStopping")
	}
}

func testLateAckFlushedAndAckDurableAfterCompletionFlush(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := sim.NewManualClock(time.Date(2026, 9, 25, 0, 0, 0, 0, time.UTC))
	want50 := mustIntervalSet(t, interval.Range{Start: 0, End: 50})
	want100 := mustIntervalSet(t, interval.Range{Start: 0, End: 100})
	want150 := mustIntervalSet(t, interval.Range{Start: 0, End: 150})

	s := &Session{
		phase:            phaseFlushing,
		totalLength:      task.UnknownLength,
		streamEOF:        true,
		streamEOFSize:    100,
		flushedSegments:  want100,
		durableSegments:  want50,
		flushingInFlight: true,
		flushGen:         1,
		syncInFlight:     true,
		syncGen:          2,
		mirrors:          newMirrorPool([]string{"https://a.test/f"}, clk),
		activeWorkers:    make(map[int]*workerState),
		liveWorkers:      make(map[int]struct{}),
		progressNotifyCh: make(chan struct{}, 1),
		initialized:      true,
	}

	runQueuedControlsThroughDualActor(t, s,
		&ctrlFlushDone{gen: 1, err: nil},
		&ctrlAckFlushed{offset: 100, length: 50},
		&ctrlAckDurable{gen: 2, segments: want150, err: nil},
	)

	if s.phase != phaseStopping || s.outcome != outcomeCompleted {
		t.Fatalf("phase/outcome = (%v, %v), want (phaseStopping, outcomeCompleted)", s.phase, s.outcome)
	}
	if s.syncInFlight {
		t.Fatal("handleAckDurable did not clear syncInFlight in phaseStopping")
	}
	if !s.flushedSegments.Equal(want100) || !s.durableSegments.Equal(want100) {
		t.Fatalf("post-completion late acks mutated segments: flushed=%v durable=%v, want %v",
			s.flushedSegments.Ranges(), s.durableSegments.Ranges(), want100.Ranges())
	}
	if len(s.progressNotifyCh) != 0 {
		t.Fatal("late ctrlAckDurable emitted progressNotifyCh notification after completion")
	}
}

func TestRegression_MaybeSpawnWorkersLaunchesProbeWhenProbingWithZeroInFlight(t *testing.T) {
	defer goleak.VerifyNone(t)
	now := time.Date(2026, 9, 25, 1, 0, 0, 0, time.UTC)
	clk := sim.NewManualClock(now)
	rng := sim.NewSeededRand(17)
	fetcher := sim.NewSimRangeFetcher(clk, rng)
	const uri = "https://mirror-unprobed.test/defensive.bin"
	fetcher.RegisterResource(sim.SimResource{
		URIs:         []string{uri},
		TotalLength:  1024,
		Body:         make([]byte, 1024),
		AcceptRanges: true,
	})

	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	fetcher.SetFaultHook(func(ctx context.Context, call sim.SimFetchCall) sim.SimFetchFault {
		if call.Op == sim.FetchOpProbe && call.URI == uri {
			close(probeStarted)
			select {
			case <-releaseProbe:
			case <-ctx.Done():
				return sim.SimFetchFault{Err: ctx.Err()}
			}
		}
		return sim.SimFetchFault{}
	})

	act, err := actor.NewDualActor(actor.DualActorConfig[actorReq, actorCtrl]{
		AcquireBuffer: 2,
		OnRequest:     func(actorReq) {},
		OnControl:     func(actorCtrl) {},
	})
	if err != nil {
		t.Fatalf("NewDualActor: %v", err)
	}
	defer act.Stop()

	wn, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() {
		close(releaseProbe)
		_ = wn.Close()
	}()

	s := &Session{
		engine:        &Engine{clock: clk, fetcher: fetcher},
		actor:         act,
		workerNursery: wn,
		phase:         phaseTransferring,
		rangedMode:    true,
		totalLength:   1024,
		pendingQueue:  []interval.Range{{Start: 0, End: 1024}},
		mirrors:       newMirrorPool([]string{uri}, clk),
		activeWorkers: make(map[int]*workerState),
		liveWorkers:   make(map[int]struct{}),
		initialized:   true,
	}

	s.maybeSpawnWorkers(now)
	if s.mirrorProbesInFlight != 1 {
		t.Fatalf("mirrorProbesInFlight = %d, want 1", s.mirrorProbesInFlight)
	}
	<-probeStarted
}

type gatedDiskSink struct {
	startOnce     sync.Once
	flushStarted  chan struct{}
	releaseOnce   sync.Once
	releaseFlush  chan struct{}
	cancelOnce    sync.Once
	flushCanceled chan struct{}
	flushCalls    atomic.Int32
	closeCalls    atomic.Int32
}

func newGatedDiskSink() *gatedDiskSink {
	return &gatedDiskSink{
		flushStarted:  make(chan struct{}),
		releaseFlush:  make(chan struct{}),
		flushCanceled: make(chan struct{}),
	}
}

func (g *gatedDiskSink) Submit(context.Context, int64, []byte) error { return nil }
func (g *gatedDiskSink) Sync(context.Context) error                  { return nil }

func (g *gatedDiskSink) FlushAndSync(ctx context.Context) error {
	g.flushCalls.Add(1)
	g.startOnce.Do(func() { close(g.flushStarted) })
	select {
	case <-g.releaseFlush:
		return nil
	case <-ctx.Done():
		g.cancelOnce.Do(func() { close(g.flushCanceled) })
		return ctx.Err()
	}
}

func (g *gatedDiskSink) release() {
	g.releaseOnce.Do(func() { close(g.releaseFlush) })
}

func (g *gatedDiskSink) Close() error {
	g.closeCalls.Add(1)
	return nil
}

type recordingSessionCallbacks struct {
	mu         sync.Mutex
	progress   []task.TaskProgress
	metrics    []task.TaskLiveMetrics
	completed  int
	errorKinds []task.ErrorKind
	errors     []error
}

func (r *recordingSessionCallbacks) OnMetadataResolved(context.Context, ports.ResolvedMetadata) error {
	return nil
}
func (r *recordingSessionCallbacks) OnStateHint(task.TaskStateKind) {}

func (r *recordingSessionCallbacks) OnProgress(snap task.TaskProgress, metrics task.TaskLiveMetrics) {
	r.mu.Lock()
	r.progress = append(r.progress, snap.Clone())
	r.metrics = append(r.metrics, metrics.Clone())
	r.mu.Unlock()
}

func (r *recordingSessionCallbacks) OnCompleted() {
	r.mu.Lock()
	r.completed++
	r.mu.Unlock()
}

func (r *recordingSessionCallbacks) OnError(kind task.ErrorKind, err error) {
	r.mu.Lock()
	r.errorKinds = append(r.errorKinds, kind)
	r.errors = append(r.errors, err)
	r.mu.Unlock()
}

func (r *recordingSessionCallbacks) snapshot() (progress []task.TaskProgress, completed int, kinds []task.ErrorKind, errs []error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	progress = make([]task.TaskProgress, len(r.progress))
	for i := range r.progress {
		progress[i] = r.progress[i].Clone()
	}
	kinds = append([]task.ErrorKind(nil), r.errorKinds...)
	errs = append([]error(nil), r.errors...)
	return progress, r.completed, kinds, errs
}

type pauseErrLinkRaceHarness struct {
	s           *Session
	sink        *gatedDiskSink
	cb          *recordingSessionCallbacks
	slice       *ActiveSlice
	mirrorGen   uint64
	sliceCancel context.CancelFunc
	rootN       *conc.Nursery
	wn          *conc.Nursery
	actorErrCh  chan error
	want50      interval.Set
	want100     interval.Set
	finished    bool
}

func newPauseErrLinkRaceHarness(t *testing.T) *pauseErrLinkRaceHarness {
	t.Helper()
	now := time.Date(2026, 9, 25, 2, 0, 0, 0, time.UTC)
	clk := sim.NewManualClock(now)
	want50 := mustIntervalSet(t, interval.Range{Start: 0, End: 50})
	want100 := mustIntervalSet(t, interval.Range{Start: 0, End: 100})

	mirrors := newMirrorPool([]string{"https://expired.test/file.bin"}, clk)
	mirrors.entries[0].probed = true
	mirrors.entries[0].etag = `"v1"`
	mirrors.entries[0].inFlight = 1
	mirrorGen := mirrors.gen

	rootN, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery(root): %v", err)
	}
	wn, err := conc.NewNursery(rootN.Context())
	if err != nil {
		_ = rootN.Close()
		t.Fatalf("NewNursery(worker): %v", err)
	}

	sink := newGatedDiskSink()
	cb := &recordingSessionCallbacks{}
	sl := newActiveSlice(1, 100, 1000)
	_, sliceCancel := context.WithCancel(wn.Context())

	s := &Session{
		engine:           &Engine{clock: clk},
		cb:               cb,
		workerNursery:    wn,
		phase:            phaseTransferring,
		rangedMode:       true,
		totalLength:      1000,
		meta:             ports.ResourceMeta{ContentLength: 1000, AcceptRanges: true, ETag: `"v1"`},
		sink:             sink,
		flushedSegments:  want100,
		durableSegments:  want50,
		sessionEWMA:      limiter.NewEWMA(clk, defaultSessionEWMAWin),
		mirrors:          mirrors,
		liveWorkers:      map[int]struct{}{1: {}},
		progressNotifyCh: make(chan struct{}, 1),
		initialized:      true,
	}
	s.metaResolved.Store(true)
	s.activeWorkers = map[int]*workerState{
		1: {
			id:        1,
			slice:     sl,
			mirrorIdx: 0,
			mirrorGen: mirrorGen,
			cancel:    sliceCancel,
		},
	}

	act, err := actor.NewDualActor(actor.DualActorConfig[actorReq, actorCtrl]{
		AcquireBuffer:  4,
		OnRequest:      s.handleRequest,
		OnControl:      s.handleControl,
		OnDrainRequest: s.handleDrainRequest,
	})
	if err != nil {
		sliceCancel()
		_ = wn.Close()
		_ = rootN.Close()
		t.Fatalf("NewDualActor: %v", err)
	}
	s.actor = act

	actorErrCh := make(chan error, 1)
	if err := rootN.Go(func(_ context.Context) error {
		actorErrCh <- s.actor.Run(wn.Context())
		return nil
	}); err != nil {
		sliceCancel()
		s.actor.Stop()
		_ = wn.Close()
		_ = rootN.Close()
		t.Fatalf("rootN.Go: %v", err)
	}

	return &pauseErrLinkRaceHarness{
		s:           s,
		sink:        sink,
		cb:          cb,
		slice:       sl,
		mirrorGen:   mirrorGen,
		sliceCancel: sliceCancel,
		rootN:       rootN,
		wn:          wn,
		actorErrCh:  actorErrCh,
		want50:      want50,
		want100:     want100,
	}
}

func (h *pauseErrLinkRaceHarness) triggerErrLinkExpiredAfterStopRequested(t *testing.T) {
	t.Helper()
	h.s.stopRequested.Store(true)
	if !h.s.actor.SendControl(&ctrlSliceDone{
		workerID:  1,
		slice:     h.slice,
		mirrorIdx: 0,
		mirrorGen: h.mirrorGen,
		err:       ports.ErrLinkExpired,
	}) {
		t.Fatal("SendControl(ctrlSliceDone) returned false")
	}
	if !h.s.actor.SendControl(&ctrlWorkerExit{workerID: 1}) {
		t.Fatal("SendControl(ctrlWorkerExit) returned false")
	}

	select {
	case <-h.sink.flushStarted:
	case <-h.s.actor.Done():
		t.Fatalf("actor stopped before terminal FlushAndSync started (phase=%v outcome=%v durable=%v)",
			h.s.phase, h.s.outcome, h.s.durableSegments.Ranges())
	}
}

func (h *pauseErrLinkRaceHarness) finish(t *testing.T) {
	t.Helper()
	<-h.s.actor.Done()
	actorErr := <-h.actorErrCh
	h.s.stopPauseFlushBridge()
	workerErr := h.wn.Close()
	sinkErr := h.s.closeSinkFinal()
	h.s.finalizeOutcome(h.rootN.Context(), actorErr, workerErr, sinkErr)
	h.s.publishSnapshot(true)
	h.s.emitTerminalCallbacks()
	if err := h.rootN.Close(); err != nil {
		t.Fatalf("rootN.Close: %v", err)
	}
	h.finished = true
}

func (h *pauseErrLinkRaceHarness) close() {
	h.sliceCancel()
	if h.finished {
		return
	}
	h.sink.release()
	h.s.actor.Stop()
	_ = h.wn.Close()
	_ = h.rootN.Close()
}

func TestRegression_PauseStopRequestedRaceWithErrLinkExpired(t *testing.T) {
	t.Run("PauseTakesOverErrorFlushingAndSyncsFlushedSegments", testPauseTakesOverErrorFlushing)
	t.Run("TerminalFlushCompletesBeforeHandleStopPreservesFlushed", testTerminalFlushCompletesBeforeHandleStop)
	t.Run("CancelPreemptsErrorFlushingCleanly", testCancelPreemptsErrorFlushing)
	t.Run("PauseCtxCancelsBridgedErrorFlushCleanly", testPauseCtxCancelsBridgedErrorFlush)
}

func testPauseTakesOverErrorFlushing(t *testing.T) {
	defer goleak.VerifyNone(t)
	h := newPauseErrLinkRaceHarness(t)
	defer h.close()

	h.triggerErrLinkExpiredAfterStopRequested(t)

	if !h.s.actor.SendControl(&ctrlStop{pause: true, ctx: context.Background()}) {
		t.Fatal("SendControl(ctrlStop pause) returned false")
	}
	h.sink.release()
	h.finish(t)

	if got := h.sink.flushCalls.Load(); got != 1 {
		t.Fatalf("FlushAndSync calls = %d, want 1", got)
	}
	if h.s.phase != phaseStopping || h.s.outcome != outcomePaused {
		t.Fatalf("phase/outcome = (%v, %v), want (phaseStopping, outcomePaused)", h.s.phase, h.s.outcome)
	}
	if h.s.termKind != task.ErrorNone || h.s.termErr != nil {
		t.Fatalf("termKind/termErr = (%v, %v), want (ErrorNone, nil)", h.s.termKind, h.s.termErr)
	}
	if !h.s.durableSegments.Equal(h.want100) || !h.s.flushedSegments.Equal(h.want100) {
		t.Fatalf("segments after pause takeover: flushed=%v durable=%v, want both=%v",
			h.s.flushedSegments.Ranges(), h.s.durableSegments.Ranges(), h.want100.Ranges())
	}
	if snap, metrics := h.s.Snapshot(); snap.CompletedLength != 100 || !snap.Segments.Equal(h.want100) || !metrics.IsZero() {
		t.Fatalf("final snapshot = (completed=%d, segs=%v, metrics=%+v), want (100, %v, zero)",
			snap.CompletedLength, snap.Segments.Ranges(), metrics, h.want100.Ranges())
	}
	_, completed, kinds, errs := h.cb.snapshot()
	if completed != 0 || len(kinds) != 0 || len(errs) != 0 {
		t.Fatalf("unexpected callbacks on paused takeover: completed=%d kinds=%v errs=%v",
			completed, kinds, errs)
	}
}

func testTerminalFlushCompletesBeforeHandleStop(t *testing.T) {
	defer goleak.VerifyNone(t)
	h := newPauseErrLinkRaceHarness(t)
	defer h.close()

	h.triggerErrLinkExpiredAfterStopRequested(t)
	h.sink.release()
	h.finish(t)

	if h.s.actor.SendControl(&ctrlStop{pause: true, ctx: context.Background()}) {
		t.Fatal("late SendControl(ctrlStop) succeeded after actor stopped")
	}
	if got := h.sink.flushCalls.Load(); got != 1 {
		t.Fatalf("FlushAndSync calls = %d, want 1", got)
	}
	if h.s.phase != phaseStopping || h.s.outcome != outcomeError {
		t.Fatalf("phase/outcome = (%v, %v), want (phaseStopping, outcomeError)", h.s.phase, h.s.outcome)
	}
	wantKind := errorKindFor(ports.ErrLinkExpired)
	if h.s.termKind != wantKind || !errors.Is(h.s.termErr, ports.ErrLinkExpired) {
		t.Fatalf("termKind/termErr = (%v, %v), want (%v, ErrLinkExpired)", h.s.termKind, h.s.termErr, wantKind)
	}
	if !h.s.durableSegments.Equal(h.want100) || !h.s.flushedSegments.Equal(h.want100) {
		t.Fatalf("ErrLinkExpiredPreservesFlushed violated: flushed=%v durable=%v, want both=%v",
			h.s.flushedSegments.Ranges(), h.s.durableSegments.Ranges(), h.want100.Ranges())
	}
	if snap, metrics := h.s.Snapshot(); snap.CompletedLength != 100 || !snap.Segments.Equal(h.want100) || !metrics.IsZero() {
		t.Fatalf("final snapshot = (completed=%d, segs=%v, metrics=%+v), want (100, %v, zero)",
			snap.CompletedLength, snap.Segments.Ranges(), metrics, h.want100.Ranges())
	}
	progress, completed, kinds, errs := h.cb.snapshot()
	if completed != 0 || len(kinds) != 1 || kinds[0] != wantKind || len(errs) != 1 || !errors.Is(errs[0], ports.ErrLinkExpired) {
		t.Fatalf("callbacks = (completed=%d kinds=%v errs=%v), want (0, [%v], [ErrLinkExpired])",
			completed, kinds, errs, wantKind)
	}
	if len(progress) != 1 || progress[0].CompletedLength != 100 || !progress[0].Segments.Equal(h.want100) {
		t.Fatalf("terminal progress callbacks = %+v, want 1 callback covering %v", progress, h.want100.Ranges())
	}
}

func testCancelPreemptsErrorFlushing(t *testing.T) {
	defer goleak.VerifyNone(t)
	h := newPauseErrLinkRaceHarness(t)
	defer h.close()

	h.triggerErrLinkExpiredAfterStopRequested(t)

	if !h.s.actor.SendControl(&ctrlStop{pause: false, ctx: context.Background()}) {
		t.Fatal("SendControl(ctrlStop cancel) returned false")
	}
	<-h.sink.flushCanceled
	h.finish(t)

	if got := h.sink.flushCalls.Load(); got != 1 {
		t.Fatalf("FlushAndSync calls = %d, want 1", got)
	}
	if h.s.phase != phaseStopping || h.s.outcome != outcomeCanceled {
		t.Fatalf("phase/outcome = (%v, %v), want (phaseStopping, outcomeCanceled)", h.s.phase, h.s.outcome)
	}
	if h.s.termKind != task.ErrorNone || h.s.termErr != nil {
		t.Fatalf("termKind/termErr = (%v, %v), want (ErrorNone, nil)", h.s.termKind, h.s.termErr)
	}
	if !h.s.durableSegments.Equal(h.want50) {
		t.Fatalf("durableSegments = %v, want previously durable %v", h.s.durableSegments.Ranges(), h.want50.Ranges())
	}
	if snap, metrics := h.s.Snapshot(); snap.CompletedLength != 50 || !snap.Segments.Equal(h.want50) || !metrics.IsZero() {
		t.Fatalf("final snapshot = (completed=%d, segs=%v, metrics=%+v), want (50, %v, zero)",
			snap.CompletedLength, snap.Segments.Ranges(), metrics, h.want50.Ranges())
	}
	_, completed, kinds, errs := h.cb.snapshot()
	if completed != 0 || len(kinds) != 0 || len(errs) != 0 {
		t.Fatalf("unexpected callbacks on cancel preemption: completed=%d kinds=%v errs=%v",
			completed, kinds, errs)
	}
}

func testPauseCtxCancelsBridgedErrorFlush(t *testing.T) {
	defer goleak.VerifyNone(t)
	h := newPauseErrLinkRaceHarness(t)
	defer h.close()

	h.triggerErrLinkExpiredAfterStopRequested(t)

	pauseCtx, cancelPause := context.WithCancel(context.Background())
	defer cancelPause()
	if !h.s.actor.SendControl(&ctrlStop{pause: true, ctx: pauseCtx}) {
		t.Fatal("SendControl(ctrlStop pause) returned false")
	}
	cancelPause()
	<-h.sink.flushCanceled
	h.finish(t)

	if got := h.sink.flushCalls.Load(); got != 1 {
		t.Fatalf("FlushAndSync calls = %d, want 1", got)
	}
	if h.s.phase != phaseStopping || h.s.outcome != outcomePaused {
		t.Fatalf("phase/outcome = (%v, %v), want (phaseStopping, outcomePaused)", h.s.phase, h.s.outcome)
	}
	if h.s.termKind != task.ErrorNone || h.s.termErr != nil {
		t.Fatalf("termKind/termErr = (%v, %v), want (ErrorNone, nil)", h.s.termKind, h.s.termErr)
	}
	if !h.s.durableSegments.Equal(h.want50) {
		t.Fatalf("durableSegments = %v, want previously durable %v", h.s.durableSegments.Ranges(), h.want50.Ranges())
	}
	if snap, metrics := h.s.Snapshot(); snap.CompletedLength != 50 || !snap.Segments.Equal(h.want50) || !metrics.IsZero() {
		t.Fatalf("final snapshot = (completed=%d, segs=%v, metrics=%+v), want (50, %v, zero)",
			snap.CompletedLength, snap.Segments.Ranges(), metrics, h.want50.Ranges())
	}
	_, completed, kinds, errs := h.cb.snapshot()
	if completed != 0 || len(kinds) != 0 || len(errs) != 0 {
		t.Fatalf("unexpected callbacks on pause timeout: completed=%d kinds=%v errs=%v",
			completed, kinds, errs)
	}
}

func TestRegression_HandleProbeDoneRejectsStaleProbeGen(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("WhileProbingSuccessAndPartWipedIgnored", testStaleProbeDoneWhileProbing)
	t.Run("WhileTransferringSuccessAndErrorIgnored", testStaleProbeDoneWhileTransferring)
}

func testStaleProbeDoneWhileProbing(t *testing.T) {
	clk := sim.NewManualClock(time.Date(2026, 12, 6, 1, 0, 0, 0, time.UTC))
	mirrors := newMirrorPool([]string{"https://example.test/file.bin"}, clk)
	_, probeCancel := context.WithCancel(context.Background())
	defer probeCancel()

	want25 := mustIntervalSet(t, interval.Range{Start: 0, End: 25})
	s := &Session{
		engine:          &Engine{clock: clk},
		phase:           phaseProbing,
		probeActive:     true,
		probeGen:        3,
		probeCancel:     probeCancel,
		totalLength:     task.UnknownLength,
		flushedSegments: want25,
		durableSegments: want25,
		mirrors:         mirrors,
		activeWorkers:   make(map[int]*workerState),
		liveWorkers:     make(map[int]struct{}),
		initialized:     true,
	}

	staleSink := newGatedDiskSink()
	s.handleProbeDone(&ctrlProbeDone{
		probeGen:    2,
		mirrorGen:   mirrors.gen,
		meta:        ports.ResourceMeta{ContentLength: 4096, AcceptRanges: true, ETag: `"stale-v2"`},
		initialSegs: interval.Empty(),
		sink:        staleSink,
		partWiped:   true,
		err:         nil,
	})

	if got := staleSink.closeCalls.Load(); got != 1 {
		t.Fatalf("stale sink closeCalls = %d, want 1", got)
	}
	if s.phase != phaseProbing || !s.probeActive || s.probeCancel == nil {
		t.Fatalf("stale probe altered probe state: phase=%v active=%v cancelNil=%v", s.phase, s.probeActive, s.probeCancel == nil)
	}
	if s.sink != nil || s.totalLength != task.UnknownLength || s.meta.ETag != "" {
		t.Fatalf("stale probe mutated metadata/sink: sink=%v len=%d etag=%q", s.sink, s.totalLength, s.meta.ETag)
	}
	if s.metaResolved.Load() || s.priorProgressWiped.Load() {
		t.Fatalf("stale probe flipped flags: metaResolved=%v priorProgressWiped=%v",
			s.metaResolved.Load(), s.priorProgressWiped.Load())
	}
	if !s.flushedSegments.Equal(want25) || !s.durableSegments.Equal(want25) {
		t.Fatalf("stale probe wiped segments: flushed=%v durable=%v", s.flushedSegments.Ranges(), s.durableSegments.Ranges())
	}
}

func testStaleProbeDoneWhileTransferring(t *testing.T) {
	clk := sim.NewManualClock(time.Date(2026, 12, 6, 2, 0, 0, 0, time.UTC))
	mirrors := newMirrorPool([]string{"https://example.test/file.bin"}, clk)
	liveSink := newGatedDiskSink()
	s := &Session{
		engine:        &Engine{clock: clk},
		phase:         phaseTransferring,
		probeActive:   false,
		probeGen:      4,
		totalLength:   2048,
		rangedMode:    true,
		meta:          ports.ResourceMeta{ContentLength: 2048, AcceptRanges: true, ETag: `"live-v4"`},
		sink:          liveSink,
		mirrors:       mirrors,
		activeWorkers: make(map[int]*workerState),
		liveWorkers:   make(map[int]struct{}),
		initialized:   true,
	}
	s.metaResolved.Store(true)

	staleOKSink := newGatedDiskSink()
	s.handleProbeDone(&ctrlProbeDone{
		probeGen:  3,
		mirrorGen: mirrors.gen,
		meta:      ports.ResourceMeta{ContentLength: 9999, AcceptRanges: true, ETag: `"stale-v3"`},
		sink:      staleOKSink,
	})
	staleErrSink := newGatedDiskSink()
	s.handleProbeDone(&ctrlProbeDone{
		probeGen:  3,
		mirrorGen: mirrors.gen,
		sink:      staleErrSink,
		err:       ports.ErrFatalRemote,
	})

	if staleOKSink.closeCalls.Load() != 1 || staleErrSink.closeCalls.Load() != 1 {
		t.Fatalf("stale sink closes = (%d, %d), want (1, 1)", staleOKSink.closeCalls.Load(), staleErrSink.closeCalls.Load())
	}
	if liveSink.closeCalls.Load() != 0 || s.sink != liveSink {
		t.Fatalf("live sink disturbed: closeCalls=%d same=%v", liveSink.closeCalls.Load(), s.sink == liveSink)
	}
	if s.phase != phaseTransferring || s.outcome != outcomeNone || s.termErr != nil {
		t.Fatalf("stale probe disrupted transfer: phase=%v outcome=%v err=%v", s.phase, s.outcome, s.termErr)
	}
	if s.totalLength != 2048 || s.meta.ETag != `"live-v4"` {
		t.Fatalf("stale probe overwrote live meta: len=%d etag=%q", s.totalLength, s.meta.ETag)
	}
}

func TestResolveTargetAndPartDest_PartSuffixGuardAndClosure(t *testing.T) {
	badSuffixes := []string{
		"",
		"1.part",
		"n.part",
		"1",
		"tmp",
		".",
		"." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom),
	}
	validSuffixes := []string{
		".part",
		".1.part",
		".n.part",
		"." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom-1),
	}

	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		assertResolveRejectsBadSuffixes(t, badSuffixes, flavor)
		assertResolveClosureValidSuffixes(t, validSuffixes, flavor)
	}
}

func assertResolveRejectsBadSuffixes(t *testing.T, badSuffixes []string, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	tObj := &task.Task{URIs: []string{"https://example.test/file.bin"}}
	opts := option.EffectiveTaskOptions{}
	meta := ports.ResourceMeta{SuggestedFileName: "co"}
	for _, suf := range badSuffixes {
		if _, _, err := resolveTargetAndPartDest(tObj, tObj.URIs, opts, meta, suf, flavor); !errors.Is(err, pathalg.ErrInvalidSuffix) {
			t.Fatalf("resolveTargetAndPartDest(%s, %q) err = %v, want ErrInvalidSuffix", flavor, suf, err)
		}
	}
}

func assertResolveClosureValidSuffixes(t *testing.T, validSuffixes []string, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	tObj := &task.Task{URIs: []string{"https://example.test/COM"}}
	for _, suf := range validSuffixes {
		assertResolveAutoAndExplicitOut(t, tObj, suf, flavor)
		assertResolveSubCOM(t, tObj, suf, flavor)
	}
}

func assertResolveAutoAndExplicitOut(t *testing.T, tObj *task.Task, suf string, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	for _, suggested := range []string{"COM", "CON", "co", "lpt"} {
		target, part, err := resolveTargetAndPartDest(tObj, tObj.URIs, option.EffectiveTaskOptions{}, ports.ResourceMeta{SuggestedFileName: suggested}, suf, flavor)
		if err != nil {
			t.Fatalf("auto resolve(%s, raw=%q, suf=%q) err = %v", flavor, suggested, suf, err)
		}
		if !target.IsValid() || !part.IsValid() || len(part.Base()) > pathalg.MaxComponentBytes {
			t.Fatalf("auto resolve(%s, raw=%q, suf=%q) invalid result: target=%q part=%q", flavor, suggested, suf, target.SlashPath(), part.SlashPath())
		}
	}
	for _, explicitOut := range []string{"COM", "sub/COM", "sub/co"} {
		opts := option.EffectiveTaskOptions{Out: algebraic.Some(explicitOut)}
		target, part, err := resolveTargetAndPartDest(tObj, tObj.URIs, opts, ports.ResourceMeta{}, suf, flavor)
		if err != nil {
			t.Fatalf("explicit out resolve(%s, out=%q, suf=%q) err = %v", flavor, explicitOut, suf, err)
		}
		if !target.IsValid() || !part.IsValid() || len(part.Base()) > pathalg.MaxComponentBytes {
			t.Fatalf("explicit out resolve(%s, out=%q, suf=%q) invalid result: target=%q part=%q", flavor, explicitOut, suf, target.SlashPath(), part.SlashPath())
		}
	}
}

func assertResolveSubCOM(t *testing.T, tObj *task.Task, suf string, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	optsSubCON := option.EffectiveTaskOptions{Out: algebraic.Some("sub/CON")}
	_, partSubCON, err := resolveTargetAndPartDest(tObj, tObj.URIs, optsSubCON, ports.ResourceMeta{}, suf, flavor)
	if flavor == pathalg.LocalPathFlavorPOSIX {
		if err != nil || !partSubCON.IsValid() {
			t.Fatalf("explicit out sub/CON POSIX suf=%q failed: part=%q err=%v", suf, partSubCON.SlashPath(), err)
		}
		return
	}
	if !errors.Is(err, pathalg.ErrReservedName) {
		t.Fatalf("explicit out sub/CON Windows suf=%q err = %v, want ErrReservedName", suf, err)
	}
}

func TestRegression_G4_EvictedDiskErrAndSourceChangedTerminalDead(t *testing.T) {
	t.Run("ConfirmedDiskErrNotSuppressedByEvictionRace", func(t *testing.T) {
		clk := sim.NewManualClock(time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
		s, _ := newContractTestSession(t, clk, []string{"https://a.test/f"})
		s.phase = phaseTransferring
		_, cancel := context.WithCancel(context.Background())
		defer cancel()
		s.activeWorkers[1] = &workerState{
			id: 1, slice: newActiveSlice(1, 0, 4096), mirrorIdx: 0, mirrorGen: s.mirrors.gen,
			cancel: cancel, evicted: true, evictReason: evictStall,
		}
		diskErr := errors.New("disk EIO")
		s.handleSliceDone(&ctrlSliceDone{
			workerID: 1, slice: newActiveSlice(1, 0, 4096), mirrorIdx: 0, mirrorGen: s.mirrors.gen,
			diskErr: true, err: diskErr,
		})
		if s.phase != phaseStopping || s.outcome != outcomeError || !errors.Is(s.termErr, diskErr) {
			t.Fatalf("state = (phase=%v outcome=%v err=%v), want (phaseStopping, outcomeError, disk EIO)", s.phase, s.outcome, s.termErr)
		}
	})

	t.Run("SourceChangedWithPriorExpiredUsesTerminalDeadError", func(t *testing.T) {
		clk := sim.NewManualClock(time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC))
		s, sink := newContractTestSession(t, clk, []string{"https://m0.test/f", "https://m1.test/f"})
		s.phase = phaseTransferring
		s.flushedSegments = mustIntervalSet(t, interval.Range{Start: 0, End: 4096})
		s.mirrors.entries[0].expired = true
		s.mirrors.entries[0].lastErr = ports.ErrLinkExpired
		s.mirrors.entries[1].probed = true
		_, cancel := context.WithCancel(context.Background())
		defer cancel()
		s.activeWorkers[1] = &workerState{
			id: 1, slice: newActiveSlice(1, 4096, 8192), mirrorIdx: 1, mirrorGen: s.mirrors.gen, cancel: cancel,
		}
		s.handleSliceDone(&ctrlSliceDone{
			workerID: 1, slice: newActiveSlice(1, 4096, 8192), mirrorIdx: 1, mirrorGen: s.mirrors.gen,
			err: ports.ErrSourceChanged,
		})
		if s.phase != phaseErrorFlushing || s.outcome != outcomeError || !errors.Is(s.termErr, ports.ErrLinkExpired) {
			t.Fatalf("state = (phase=%v outcome=%v err=%v), want (phaseErrorFlushing, outcomeError, ErrLinkExpired)", s.phase, s.outcome, s.termErr)
		}
		<-sink.flushStarted
	})
}

func TestRegression_G5_HandleAckFlushedMaxInt64OverflowSafe(t *testing.T) {
	clk := sim.NewManualClock(time.Date(2026, 12, 26, 0, 1, 0, 0, time.UTC))
	s, _ := newContractTestSession(t, clk, nil)
	s.phase = phaseTransferring
	s.totalLength = math.MaxInt64
	s.flushedSegments = interval.Empty()

	s.handleAckFlushed(&ctrlAckFlushed{offset: math.MaxInt64 - 100, length: 200})
	if !s.flushedSegments.ContainsRange(math.MaxInt64-100, math.MaxInt64) {
		t.Fatalf("flushedSegments = %v, want [%d, %d)", s.flushedSegments.Ranges(), int64(math.MaxInt64-100), int64(math.MaxInt64))
	}
}

func TestRegression_RS02_VerifyCompletionRejectsNonEmptyFlushedOnZeroEOF(t *testing.T) {
	clk := sim.NewManualClock(time.Date(2026, 12, 26, 0, 2, 0, 0, time.UTC))
	s, _ := newContractTestSession(t, clk, nil)
	s.phase = phaseFlushing
	s.rangedMode = false
	s.totalLength = task.UnknownLength
	s.streamEOF = true
	s.streamEOFSize = 0
	s.flushedSegments = mustIntervalSet(t, interval.Range{Start: 0, End: 400})
	s.durableSegments = interval.Empty()

	s.verifyCompletionAfterFlush()
	if s.phase != phaseStopping || s.outcome != outcomeError || !errors.Is(s.termErr, ErrFlushIncomplete) {
		t.Fatalf("state = (phase=%v outcome=%v err=%v), want (phaseStopping, outcomeError, ErrFlushIncomplete)", s.phase, s.outcome, s.termErr)
	}
	if !s.durableSegments.IsEmpty() {
		t.Fatalf("durableSegments = %v, want empty on rejected zero EOF", s.durableSegments.Ranges())
	}
}

func TestRegression_G7_ResolveInitialSegmentsZeroTotalAndInvalidContentLength(t *testing.T) {
	prior := task.TaskProgress{
		TotalLength: 0,
		Segments:    mustIntervalSet(t, interval.Range{Start: 0, End: 100}),
	}
	segs, reset := resolveInitialSegments(prior, ports.ResourceMeta{ContentLength: 4096, AcceptRanges: true}, true)
	if !segs.IsEmpty() || !reset {
		t.Fatalf("resolveInitialSegments(prior.TotalLength=0) = (%v, %v), want (empty, true)", segs.Ranges(), reset)
	}

	clk := sim.NewManualClock(time.Date(2026, 12, 26, 0, 3, 0, 0, time.UTC))
	s, _ := newContractTestSession(t, clk, nil)
	s.engine.fetcher = &customProbeFetcher{
		meta: ports.ResourceMeta{ContentLength: -2, AcceptRanges: true},
	}
	out := s.probeSingleMirror(context.Background(), 0, "https://bad-len.test/f", ports.FetchOptions{})
	if !errors.Is(out.err, ports.ErrFatalRemote) {
		t.Fatalf("probeSingleMirror(ContentLength=-2) err = %v, want ErrFatalRemote", out.err)
	}
}

type customProbeFetcher struct {
	meta ports.ResourceMeta
	err  error
}

func (f *customProbeFetcher) Probe(context.Context, []string, ports.FetchOptions) (ports.ResourceMeta, error) {
	return f.meta, f.err
}

func (f *customProbeFetcher) FetchRange(context.Context, string, int64, int64, ports.FetchOptions) (io.ReadCloser, error) {
	return nil, ports.ErrFatalRemote
}

func TestRegression_RS06_HandleAckFlushedUnblocksExhaustedHealthyMirror(t *testing.T) {
	now := time.Date(2026, 12, 26, 1, 0, 0, 0, time.UTC)
	clk := sim.NewManualClock(now)
	s, _ := newContractTestSession(t, clk, []string{"https://m0.test/f", "https://m1.test/f"})
	s.phase = phaseTransferring
	s.rangedMode = true
	s.totalLength = 16384
	s.maxWorkers = 1
	s.opts.MaxTries = 1
	s.pendingQueue = []interval.Range{{Start: 4096, End: 16384}}
	s.mirrors.consecutiveTransient = 1
	s.mirrors.entries[0].probed = true
	s.mirrors.entries[0].consecutiveErrs = 1
	s.mirrors.entries[1].probing = true
	s.mirrorProbesInFlight = 1

	s.handleAckFlushed(&ctrlAckFlushed{offset: 0, length: 4096})
	if s.mirrors.consecutiveTransient != 0 {
		t.Fatalf("consecutiveTransient = %d, want 0", s.mirrors.consecutiveTransient)
	}
	if len(s.liveWorkers) != 1 {
		t.Fatalf("liveWorkers = %d, want 1 (handleAckFlushed must reschedule newly-unexhausted healthy mirror)", len(s.liveWorkers))
	}
}

func TestRegression_RS09_ComputeBackoffBoundsAndOverflowSafety(t *testing.T) {
	hugeBase := time.Duration((int64(1) << 60) + 1)
	if got := computeBackoff(hugeBase, 5, nil); got != maxRetryAfterCap {
		t.Fatalf("computeBackoff(hugeBase, 5) = %v, want %v", got, maxRetryAfterCap)
	}
	if got := computeBackoff(5*time.Second, math.MinInt, nil); got != 5*time.Second {
		t.Fatalf("computeBackoff(5s, MinInt) = %v, want 5s", got)
	}
	reHuge := &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 503, RetryAfter: time.Duration(math.MaxInt64)}
	if got := computeBackoff(5*time.Second, 1, reHuge); got != maxRetryAfterCap {
		t.Fatalf("computeBackoff(5s, 1, MaxInt64) = %v, want %v", got, maxRetryAfterCap)
	}
	reLegit := &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 429, RetryAfter: 60 * time.Second}
	if got := computeBackoff(100*time.Millisecond, 1, reLegit); got != 60*time.Second {
		t.Fatalf("computeBackoff(100ms, 1, 60s) = %v, want 60s", got)
	}
}

func TestRegression_G6_MirrorHealthScoreNoBlackholeInversion(t *testing.T) {
	now := time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC)
	clk := sim.NewManualClock(now)

	blackhole := &mirrorEntry{
		uri: "https://blackhole.test/f", probed: true, probeRTT: time.Millisecond,
		inFlight: 1, ewma: limiter.NewEWMA(clk, defaultMirrorEWMA),
	}
	decayedActive := &mirrorEntry{
		uri: "https://decayed.test/f", probed: true, probeRTT: 50 * time.Millisecond,
		inFlight: 1, ewma: limiter.NewEWMA(clk, defaultMirrorEWMA),
	}
	decayedActive.bytesObserved.Store(1 << 20)

	streaming := &mirrorEntry{
		uri: "https://fast.test/f", probed: true, probeRTT: 50 * time.Millisecond,
		inFlight: 1, ewma: limiter.NewEWMA(clk, defaultMirrorEWMA),
	}
	streaming.ewma.Add(5 << 20)
	streaming.bytesObserved.Store(5 << 20)

	idle := &mirrorEntry{
		uri: "https://idle.test/f", probed: true, probeRTT: 50 * time.Millisecond,
		inFlight: 0, ewma: limiter.NewEWMA(clk, defaultMirrorEWMA),
	}

	if mirrorHealthScore(blackhole) >= mirrorHealthScore(streaming) {
		t.Fatalf("blackhole score (%v) >= active 5MB/s score (%v)", mirrorHealthScore(blackhole), mirrorHealthScore(streaming))
	}
	if mirrorHealthScore(blackhole) >= mirrorHealthScore(decayedActive) {
		t.Fatalf("blackhole score (%v) >= decayed active score (%v)", mirrorHealthScore(blackhole), mirrorHealthScore(decayedActive))
	}
	if mirrorHealthScore(blackhole) >= mirrorHealthScore(idle) {
		t.Fatalf("blackhole score (%v) >= idle probed score (%v)", mirrorHealthScore(blackhole), mirrorHealthScore(idle))
	}
}

func TestRegression_G6_PreferEarlierTransientAndSingleProbeTimeout(t *testing.T) {
	slow := &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 503, RetryAfter: 300 * time.Second}
	fast := &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 503}
	medium := &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 429, RetryAfter: 5 * time.Second}

	if got := preferEarlierTransient(slow, fast); !errors.Is(got, fast) || retryAfterOf(got) != 0 {
		t.Fatalf("preferEarlierTransient(300s, 0) = %v, want 0", got)
	}
	if got := preferEarlierTransient(slow, medium); retryAfterOf(got) != 5*time.Second {
		t.Fatalf("preferEarlierTransient(300s, 5s) = %v, want 5s", got)
	}

	now := time.Date(2026, 12, 26, 2, 5, 0, 0, time.UTC)
	clk := sim.NewManualClock(now)
	s, _ := newContractTestSession(t, clk, []string{"https://hang.test/f"})
	s.engine.fetcher = &blockingProbeFetcher{}
	in := probeInput{
		uris: []string{"https://hang.test/f"},
		opts: option.EffectiveTaskOptions{ConnectTimeout: algebraic.FromStdDuration(200 * time.Millisecond)},
	}

	done := make(chan mirrorProbeOutcome, 1)
	if err := s.workerNursery.Go(func(ctx context.Context) error {
		_, _, outcomes, _, _, _, _ := s.probeOneRound(ctx, in, []bool{false}, make(map[int]mirrorProbeOutcome))
		if len(outcomes) == 1 {
			done <- outcomes[0]
		}
		return nil
	}); err != nil {
		t.Fatalf("workerNursery.Go: %v", err)
	}
	for {
		clk.Advance(50 * time.Millisecond)
		select {
		case out := <-done:
			if !errors.Is(out.err, context.DeadlineExceeded) {
				t.Fatalf("single-mirror bounded probe err = %v, want DeadlineExceeded", out.err)
			}
			return
		default:
		}
	}
}

type blockingProbeFetcher struct{}

func (*blockingProbeFetcher) Probe(ctx context.Context, _ []string, _ ports.FetchOptions) (ports.ResourceMeta, error) {
	<-ctx.Done()
	return ports.ResourceMeta{}, ctx.Err()
}

func (*blockingProbeFetcher) FetchRange(context.Context, string, int64, int64, ports.FetchOptions) (io.ReadCloser, error) {
	return nil, ports.ErrFatalRemote
}

func TestRegression_G6_ErrorKindPrecedenceAndMapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want task.ErrorKind
	}{
		{"Nil", nil, task.ErrorUnknown},
		{"DeadlineExceeded", context.DeadlineExceeded, task.ErrorTimeout},
		{"InsufficientSpace", ports.ErrInsufficientSpace, task.ErrorInsufficientSpace},
		{"KindOverHTTPStatus_SourceChanged403", &ports.RemoteError{Kind: ports.ErrSourceChanged, HTTPStatus: 403}, task.ErrorSourceChanged},
		{"KindOverHTTPStatus_FatalRemote403", &ports.RemoteError{Kind: ports.ErrFatalRemote, HTTPStatus: 403}, task.ErrorRemoteFatal},
		{"HTTP410_WithKind", &ports.RemoteError{Kind: ports.ErrLinkExpired, HTTPStatus: 410}, task.ErrorAuthFailed},
		{"HTTP410_StatusOnly", &ports.RemoteError{HTTPStatus: 410}, task.ErrorAuthFailed},
		{"HTTP401_StatusOnly", &ports.RemoteError{HTTPStatus: 401}, task.ErrorAuthFailed},
		{"HTTP412_StatusOnly", &ports.RemoteError{HTTPStatus: 412}, task.ErrorSourceChanged},
		{"HTTP416_StatusOnly", &ports.RemoteError{HTTPStatus: 416}, task.ErrorProtocol},
		{"HTTP416_UnsupportedRange", &ports.RemoteError{Kind: ports.ErrUnsupportedRange, HTTPStatus: 416}, task.ErrorProtocol},
		{"HTTP204_FatalRemote", &ports.RemoteError{Kind: ports.ErrFatalRemote, HTTPStatus: 204}, task.ErrorProtocol},
		{"HTTP302_FatalRemote", &ports.RemoteError{Kind: ports.ErrFatalRemote, HTTPStatus: 302}, task.ErrorProtocol},
		{"HTTP404_FatalRemote", &ports.RemoteError{Kind: ports.ErrFatalRemote, HTTPStatus: 404}, task.ErrorNotFound},
		{"HTTP404_StatusOnly", &ports.RemoteError{HTTPStatus: 404}, task.ErrorNotFound},
		{"HTTP451_StatusOnly", &ports.RemoteError{HTTPStatus: 451}, task.ErrorRemoteFatal},
		{"BareFatalRemote", ports.ErrFatalRemote, task.ErrorNotFound},
		{"HTTP408_Transient", &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 408}, task.ErrorTimeout},
		{"HTTP408_StatusOnly", &ports.RemoteError{HTTPStatus: 408}, task.ErrorTimeout},
		{"HTTP429_StatusOnly", &ports.RemoteError{HTTPStatus: 429}, task.ErrorNetwork},
		{"HTTP503_Transient", &ports.RemoteError{Kind: ports.ErrTransientRemote, HTTPStatus: 503}, task.ErrorNetwork},
		{"ErrFetcherClosed", ports.ErrFetcherClosed, task.ErrorNetwork},
		{"DiskIO_SinkClosed", ports.ErrSinkClosed, task.ErrorDiskIO},
		{"DiskIO_FlushIncomplete", ErrFlushIncomplete, task.ErrorDiskIO},
		{"DiskIO_ReadOnly", ports.ErrReadOnly, task.ErrorDiskIO},
		{"DiskIO_Permission", fs.ErrPermission, task.ErrorDiskIO},
		{"DiskIO_PermissionWrapped", fmt.Errorf("open part: %w", &os.PathError{Op: "open", Path: "/dl/a.part", Err: fs.ErrPermission}), task.ErrorDiskIO},
		{"Precedence_InsufficientSpaceOverPermission", errors.Join(ports.ErrInsufficientSpace, fs.ErrPermission), task.ErrorInsufficientSpace},
		{"Precedence_LinkExpiredOverPermission", errors.Join(ports.ErrLinkExpired, fs.ErrPermission), task.ErrorAuthFailed},
		{"Precedence_Remote403OverPermissionCause", &ports.RemoteError{HTTPStatus: 403, Cause: fs.ErrPermission}, task.ErrorAuthFailed},
		{"ErrFlavorMismatch", ports.ErrFlavorMismatch, task.ErrorInvalidInput},
		{"PathAlgError", pathalg.ErrPathTraversal, task.ErrorInvalidInput},
		{"Unknown", errors.New("opaque failure"), task.ErrorUnknown},
	}
	for _, tc := range cases {
		if got := errorKindFor(tc.err); got != tc.want {
			t.Errorf("%s: errorKindFor(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

func TestRegression_G7_ResolveTargetUsesHotSwappedURIs(t *testing.T) {
	tk := &task.Task{URIs: []string{"https://old.test/stale.bin"}}
	hotURIs := []string{"https://new.test/fresh.bin"}
	target, _, err := resolveTargetAndPartDest(tk, hotURIs, option.EffectiveTaskOptions{}, ports.ResourceMeta{}, ".part", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("resolveTargetAndPartDest: %v", err)
	}
	if target.Base() != "fresh.bin" {
		t.Fatalf("resolved base = %q, want %q", target.Base(), "fresh.bin")
	}
}
