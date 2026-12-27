package rangesteal

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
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

func newContractTestSession(t *testing.T, clk ports.Clock, uris []string) (*Session, *gatedDiskSink) {
	t.Helper()
	before := goleak.IgnoreCurrent()
	t.Cleanup(func() {
		goleak.VerifyNone(t, before)
	})
	if len(uris) == 0 {
		uris = []string{"https://example.test/file.bin"}
	}
	wn, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	act, err := actor.NewDualActor(actor.DualActorConfig[actorReq, actorCtrl]{
		AcquireBuffer: 4,
		OnRequest:     func(actorReq) {},
		OnControl:     func(actorCtrl) {},
	})
	if err != nil {
		_ = wn.Close()
		t.Fatalf("NewDualActor: %v", err)
	}
	sink := newGatedDiskSink()
	rng := sim.NewSeededRand(99)
	s := &Session{
		engine:           &Engine{clock: clk, fetcher: sim.NewSimRangeFetcher(clk, rng)},
		cb:               &recordingSessionCallbacks{},
		actor:            act,
		workerNursery:    wn,
		mirrors:          newMirrorPool(uris, clk),
		sessionEWMA:      limiter.NewEWMA(clk, defaultSessionEWMAWin),
		sink:             sink,
		rangedMode:       true,
		totalLength:      16384,
		meta:             ports.ResourceMeta{ContentLength: 16384, AcceptRanges: true, ETag: `"v1"`},
		activeWorkers:    make(map[int]*workerState),
		liveWorkers:      make(map[int]struct{}),
		progressNotifyCh: make(chan struct{}, 1),
		initialized:      true,
	}
	t.Cleanup(func() {
		sink.release()
		act.Stop()
		_ = wn.Close()
	})
	return s, sink
}

func TestContract_HandleProbeDoneRejectsStaleMirrorGenOrReprobeOnSuccess(t *testing.T) {
	cases := []struct {
		name             string
		bumpMirrorGen    bool
		reprobeRequested bool
	}{
		{name: "StaleMirrorGenOnly", bumpMirrorGen: true},
		{name: "ReprobeRequestedOnly", reprobeRequested: true},
		{name: "BothStaleMirrorGenAndReprobe", bumpMirrorGen: true, reprobeRequested: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := sim.NewManualClock(time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC))
			s, _ := newContractTestSession(t, clk, []string{"https://a.test/f"})

			s.phase = phaseProbing
			s.sink = nil
			s.probeActive = true
			s.probeGen = 1
			s.totalLength = task.UnknownLength
			s.meta = ports.ResourceMeta{}
			s.reprobeRequested = tc.reprobeRequested
			staleMirrorGen := s.mirrors.gen
			if tc.bumpMirrorGen {
				s.mirrors.replace([]string{"https://b.test/f"})
			}

			staleSink := newGatedDiskSink()
			s.handleProbeDone(&ctrlProbeDone{
				probeGen:    1,
				mirrorGen:   staleMirrorGen,
				meta:        ports.ResourceMeta{ContentLength: 8192, AcceptRanges: true, ETag: `"stale-v1"`},
				initialSegs: interval.Empty(),
				sink:        staleSink,
				err:         nil,
			})

			if got := staleSink.closeCalls.Load(); got != 1 {
				t.Fatalf("stale sink closeCalls = %d, want 1", got)
			}
			if s.phase != phaseProbing {
				t.Fatalf("phase = %v, want phaseProbing", s.phase)
			}
			if s.reprobeRequested {
				t.Fatal("reprobeRequested was not cleared after relaunching probe")
			}
			if !s.probeActive || s.probeGen != 2 {
				t.Fatalf("probe state = (active=%v, gen=%d), want (true, 2)", s.probeActive, s.probeGen)
			}
			if s.sink != nil || s.metaResolved.Load() || s.meta.ETag != "" {
				t.Fatalf("stale probe leaked state: sink=%v resolved=%v etag=%q",
					s.sink != nil, s.metaResolved.Load(), s.meta.ETag)
			}
		})
	}
}

func TestContract_SliceStealDisjointnessAndOverlapRecycle(t *testing.T) {
	clk := sim.NewManualClock(time.Date(2026, 12, 17, 0, 1, 0, 0, time.UTC))
	s, _ := newContractTestSession(t, clk, nil)

	s.minSplitSize = 8192
	w1 := newActiveSlice(1, 0, 32768)
	w1.ReadCursor.Store(4096)
	active := map[int]*workerState{
		1: {id: 1, slice: w1},
	}

	stolen, ok := stealFromActive(active, s.minSplitSize)
	if !ok {
		t.Fatal("expected stealFromActive to split [0, 32768)")
	}
	if stolen.Start%fsPageAlignBytes != 0 || stolen.Start != w1.End.Load() || stolen.End != 32768 {
		t.Fatalf("unexpected steal split: w1=[%d,%d) stolen=[%d,%d)",
			w1.Start, w1.End.Load(), stolen.Start, stolen.End)
	}
	if w1.Start > w1.End.Load() || w1.End.Load() <= w1.ReadCursor.Load() {
		t.Fatalf("invalid victim bounds after steal: start=%d cursor=%d end=%d",
			w1.Start, w1.ReadCursor.Load(), w1.End.Load())
	}

	w1.ReadCursor.Store(w1.End.Load() + 4096)
	s.recycleSliceRemainder(w1)
	if len(s.pendingQueue) != 0 {
		t.Fatalf("overlapped victim recycled unexpected pending ranges: %v", s.pendingQueue)
	}

	w2 := newActiveSlice(2, stolen.Start, stolen.End)
	active[2] = &workerState{id: 2, slice: w2, evicted: true}
	if _, ok := stealFromActive(active, s.minSplitSize); ok {
		t.Fatal("stealFromActive must skip evicted workers")
	}

	s.recycleSliceRemainder(newActiveSlice(3, 24576, 32768))
	s.recycleSliceRemainder(newActiveSlice(4, 16384, 24576))
	if len(s.pendingQueue) != 1 || s.pendingQueue[0] != (interval.Range{Start: 16384, End: 32768}) {
		t.Fatalf("pendingQueue = %v, want single coalesced [16384, 32768)", s.pendingQueue)
	}
}

func TestContract_SyncAndFlushMutualExclusion(t *testing.T) {
	clk := sim.NewManualClock(time.Date(2026, 12, 17, 0, 2, 0, 0, time.UTC))
	s, sink := newContractTestSession(t, clk, nil)

	wantAll := mustIntervalSet(t, interval.Range{Start: 0, End: 16384})
	wantHalf := mustIntervalSet(t, interval.Range{Start: 0, End: 8192})
	syncCtx, syncCancel := context.WithCancel(context.Background())
	defer syncCancel()

	s.phase = phaseTransferring
	s.flushedSegments = wantAll
	s.durableSegments = wantHalf
	s.syncInFlight = true
	s.syncGen = 5
	s.syncCancel = syncCancel

	s.scheduleNext()
	if syncCtx.Err() == nil {
		t.Fatal("scheduleNext did not cancel in-flight checkpoint sync")
	}
	if s.flushingInFlight || s.phase != phaseTransferring || sink.flushCalls.Load() != 0 {
		t.Fatalf("flush started while sync was still in flight: flushing=%v phase=%v calls=%d",
			s.flushingInFlight, s.phase, sink.flushCalls.Load())
	}

	s.handleCheckpointTick()
	if !s.syncInFlight || s.syncGen != 5 {
		t.Fatalf("handleCheckpointTick during syncInFlight changed state: syncInFlight=%v syncGen=%d, want (true, 5)",
			s.syncInFlight, s.syncGen)
	}

	s.syncInFlight = false
	for _, ph := range []sessionPhase{phaseProbing, phaseFlushing, phasePausing, phaseErrorFlushing, phaseStopping} {
		s.phase = ph
		s.handleCheckpointTick()
		if s.syncInFlight || s.syncGen != 5 {
			t.Fatalf("handleCheckpointTick started sync in phase %v: syncInFlight=%v syncGen=%d",
				ph, s.syncInFlight, s.syncGen)
		}
	}

	s.phase = phaseTransferring
	s.syncInFlight = true
	s.handleAckDurable(&ctrlAckDurable{gen: 5, err: context.Canceled})
	if s.syncInFlight || !s.flushingInFlight || s.phase != phaseFlushing {
		t.Fatalf("post-sync handoff state = (sync=%v flush=%v phase=%v), want (false, true, phaseFlushing)",
			s.syncInFlight, s.flushingInFlight, s.phase)
	}
	<-sink.flushStarted
}

func TestContract_TerminalFlushFiveWayBarrier(t *testing.T) {
	blockers := []struct {
		name  string
		apply func(*Session)
	}{
		{name: "ProbeActive", apply: func(s *Session) { s.probeActive = true }},
		{name: "MirrorProbesInFlight", apply: func(s *Session) { s.mirrorProbesInFlight = 1 }},
		{name: "LiveWorkers", apply: func(s *Session) { s.liveWorkers[1] = struct{}{} }},
		{name: "FlushingInFlight", apply: func(s *Session) { s.flushingInFlight = true }},
		{name: "SyncInFlight", apply: func(s *Session) { s.syncInFlight = true }},
	}

	phases := []struct {
		name  string
		phase sessionPhase
	}{
		{name: "Pausing", phase: phasePausing},
		{name: "ErrorFlushing", phase: phaseErrorFlushing},
	}
	for _, ph := range phases {
		for _, b := range blockers {
			t.Run(ph.name+"_"+b.name, func(t *testing.T) {
				clk := sim.NewManualClock(time.Date(2026, 12, 17, 0, 3, 0, 0, time.UTC))
				s, sink := newContractTestSession(t, clk, nil)

				s.phase = ph.phase
				b.apply(s)
				s.maybeStartTerminalFlush()
				if s.terminalFlushStarted || sink.flushCalls.Load() != 0 {
					t.Fatalf("terminal flush started despite %s in phase %v", b.name, ph.phase)
				}
			})
		}
	}

	t.Run("AllFiveClearStartsFlush", func(t *testing.T) {
		clk := sim.NewManualClock(time.Date(2026, 12, 17, 0, 3, 0, 0, time.UTC))
		s, sink := newContractTestSession(t, clk, nil)

		s.phase = phaseErrorFlushing
		s.maybeStartTerminalFlush()
		if !s.terminalFlushStarted || !s.flushingInFlight {
			t.Fatalf("expected terminal flush to start: started=%v inFlight=%v",
				s.terminalFlushStarted, s.flushingInFlight)
		}
		<-sink.flushStarted
	})
}

func TestContract_RepeatedIncompleteFlushAbortsWithErrFlushIncomplete(t *testing.T) {
	clk := sim.NewManualClock(time.Date(2026, 12, 17, 0, 4, 0, 0, time.UTC))
	s, _ := newContractTestSession(t, clk, nil)

	s.workerNursery = nil
	s.totalLength = 16384
	s.flushedSegments = mustIntervalSet(t, interval.Range{Start: 0, End: 4096})

	s.phase = phaseFlushing
	s.verifyCompletionAfterFlush()
	if s.phase != phaseTransferring || s.lastFlushCovered != 4096 || s.incompleteFlushRepeats != 0 {
		t.Fatalf("after 1st incomplete flush: phase=%v lastCov=%d repeats=%d",
			s.phase, s.lastFlushCovered, s.incompleteFlushRepeats)
	}

	if len(s.pendingQueue) != 1 || s.pendingQueue[0] != (interval.Range{Start: 4096, End: 16384}) {
		t.Fatalf("pendingQueue after 1st incomplete flush = %v, want [4096, 16384)", s.pendingQueue)
	}

	for i := 1; i < maxIncompleteFlushes; i++ {
		s.phase = phaseFlushing
		s.verifyCompletionAfterFlush()
		if s.phase != phaseTransferring || s.incompleteFlushRepeats != i {
			t.Fatalf("after stall flush %d: phase=%v repeats=%d", i, s.phase, s.incompleteFlushRepeats)
		}
	}

	s.handleAckFlushed(&ctrlAckFlushed{offset: 4096, length: 4096})
	if s.incompleteFlushRepeats != 0 {
		t.Fatalf("incompleteFlushRepeats = %d after forward ack, want 0", s.incompleteFlushRepeats)
	}

	for i := range maxIncompleteFlushes + 1 {
		s.phase = phaseFlushing
		s.verifyCompletionAfterFlush()
		if i < maxIncompleteFlushes {
			if s.phase != phaseTransferring || s.lastFlushCovered != 8192 || s.incompleteFlushRepeats != i {
				t.Fatalf("pre-abort flush %d: phase=%v lastCov=%d repeats=%d, want (phaseTransferring, 8192, %d)",
					i, s.phase, s.lastFlushCovered, s.incompleteFlushRepeats, i)
			}
		}
	}
	if s.phase != phaseStopping || s.outcome != outcomeError || !errors.Is(s.termErr, ErrFlushIncomplete) {
		t.Fatalf("terminal state = (phase=%v outcome=%v err=%v), want (phaseStopping, outcomeError, ErrFlushIncomplete)",
			s.phase, s.outcome, s.termErr)
	}
}

type syncGatedDiskSink struct {
	*gatedDiskSink
	syncStarted chan struct{}
	releaseSync chan struct{}
}

func (g *syncGatedDiskSink) Sync(ctx context.Context) error {
	close(g.syncStarted)
	select {
	case <-g.releaseSync:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestContract_CheckpointSyncPromotesOnlyPreSyncSnapshot(t *testing.T) {
	clk := sim.NewManualClock(time.Date(2026, 12, 17, 0, 5, 0, 0, time.UTC))
	s, baseSink := newContractTestSession(t, clk, nil)

	ackCh := make(chan *ctrlAckDurable, 1)
	act, err := actor.NewDualActor(actor.DualActorConfig[actorReq, actorCtrl]{
		AcquireBuffer: 4,
		OnRequest:     func(actorReq) {},
		OnControl: func(ctrl actorCtrl) {
			if ack, ok := ctrl.(*ctrlAckDurable); ok {
				ackCh <- ack
			}
		},
	})
	if err != nil {
		t.Fatalf("NewDualActor: %v", err)
	}
	s.actor.Stop()
	s.actor = act

	runNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() {
		act.Stop()
		_ = runNursery.Close()
	}()
	if err := runNursery.Go(func(ctx context.Context) error {
		return act.Run(ctx)
	}); err != nil {
		t.Fatalf("runNursery.Go: %v", err)
	}

	sink := &syncGatedDiskSink{
		gatedDiskSink: baseSink,
		syncStarted:   make(chan struct{}),
		releaseSync:   make(chan struct{}),
	}
	s.sink = sink
	s.phase = phaseTransferring
	s.flushedSegments = mustIntervalSet(t, interval.Range{Start: 0, End: 4096})
	s.durableSegments = interval.Empty()
	s.pendingQueue = []interval.Range{{Start: 8192, End: 16384}}
	s.mirrors.entries[0].probing = true

	s.startCheckpointSync()
	if !s.syncInFlight || s.syncGen != 1 {
		t.Fatalf("after startCheckpointSync: syncInFlight=%v syncGen=%d, want (true, 1)", s.syncInFlight, s.syncGen)
	}
	<-sink.syncStarted

	s.handleAckFlushed(&ctrlAckFlushed{offset: 4096, length: 4096})
	wantFlushed := mustIntervalSet(t, interval.Range{Start: 0, End: 8192})
	wantCand := mustIntervalSet(t, interval.Range{Start: 0, End: 4096})
	if !s.flushedSegments.Equal(wantFlushed) {
		t.Fatalf("flushedSegments = %v, want %v", s.flushedSegments, wantFlushed)
	}

	close(sink.releaseSync)
	ack := <-ackCh
	if ack.err != nil || ack.gen != 1 || !ack.segments.Equal(wantCand) {
		t.Fatalf("ctrlAckDurable = (gen=%d err=%v segs=%v), want (1, nil, %v)",
			ack.gen, ack.err, ack.segments, wantCand)
	}

	s.handleAckDurable(ack)
	if s.syncInFlight {
		t.Fatal("syncInFlight remained true after handleAckDurable")
	}
	if !s.durableSegments.Equal(wantCand) {
		t.Fatalf("durableSegments = %v, want pre-sync snapshot %v", s.durableSegments, wantCand)
	}
	if !s.flushedSegments.Equal(wantFlushed) {
		t.Fatalf("flushedSegments = %v, want %v", s.flushedSegments, wantFlushed)
	}
	if snap := s.Snapshot(); !snap.Segments.Equal(wantCand) {
		t.Fatalf("snapshot.Segments = %v, want %v", snap.Segments, wantCand)
	}

	s.handleAckDurable(&ctrlAckDurable{gen: 99, segments: wantFlushed})
	if !s.durableSegments.Equal(wantCand) {
		t.Fatalf("stale ctrlAckDurable overwrote durableSegments: %v, want %v", s.durableSegments, wantCand)
	}
}

func TestContract_MirrorFailureAccountingAllClasses(t *testing.T) {
	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name        string
		err         error
		wantFatal   bool
		wantExpired bool
		wantDead    bool
	}{
		{name: "link_expired", err: ports.ErrLinkExpired, wantExpired: true, wantDead: true},
		{name: "fatal_remote", err: ports.ErrFatalRemote, wantFatal: true, wantDead: true},
		{name: "source_changed_412", err: ports.ErrSourceChanged, wantFatal: true, wantDead: true},
		{name: "unsupported_range", err: ports.ErrUnsupportedRange, wantFatal: true, wantDead: true},
		{name: "transient_remote", err: ports.ErrTransientRemote, wantDead: false},
	}

	for _, tc := range cases {
		t.Run("recordFailure_"+tc.name, func(t *testing.T) {
			clk := sim.NewManualClock(base)
			p := newMirrorPool([]string{"https://m0.test/f"}, clk)
			dead := p.recordFailure(0, p.gen, tc.err, base, time.Second, true)
			if dead != tc.wantDead {
				t.Fatalf("recordFailure dead = %v, want %v", dead, tc.wantDead)
			}
			m := p.entries[0]
			assertMirrorFailureCounters(t, m, tc.err, tc.wantFatal, tc.wantExpired)
			if !tc.wantDead && !m.penalizedUntil.After(base) {
				t.Fatalf("transient penalizedUntil = %v, want > %v", m.penalizedUntil, base)
			}
		})

		t.Run("applyDynamicProbeOutcome_"+tc.name, func(t *testing.T) {
			clk := sim.NewManualClock(base)
			p := newMirrorPool([]string{"https://m0.test/f"}, clk)
			p.entries[0].probing = true
			dead := p.applyDynamicProbeOutcome(0, p.gen, ports.ResourceMeta{}, 5*time.Millisecond, tc.err, base, time.Second, false)
			if dead != tc.wantDead {
				t.Fatalf("applyDynamicProbeOutcome dead = %v, want %v", dead, tc.wantDead)
			}
			assertMirrorFailureCounters(t, p.entries[0], tc.err, tc.wantFatal, tc.wantExpired)
		})

		t.Run("applyProbeOutcomes_"+tc.name, func(t *testing.T) {
			clk := sim.NewManualClock(base)
			p := newMirrorPool([]string{"https://m0.test/f"}, clk)
			p.applyProbeOutcomes([]mirrorProbeOutcome{
				{index: 0, rtt: 10 * time.Millisecond, err: tc.err},
			}, -1, base, time.Second, p.gen)
			assertMirrorFailureCounters(t, p.entries[0], tc.err, tc.wantFatal, tc.wantExpired)
		})
	}
}

func assertMirrorFailureCounters(t *testing.T, m *mirrorEntry, wantErr error, wantFatal, wantExpired bool) {
	t.Helper()
	if m.fatal != wantFatal || m.expired != wantExpired {
		t.Fatalf("mirror flags = (fatal=%v expired=%v), want (%v, %v)", m.fatal, m.expired, wantFatal, wantExpired)
	}
	if !errors.Is(m.lastErr, wantErr) {
		t.Fatalf("mirror lastErr = %v, want %v", m.lastErr, wantErr)
	}
	if m.totalErrs != 1 || m.consecutiveErrs != 1 {
		t.Fatalf("mirror error counts = (total=%d consecutive=%d), want (1, 1)", m.totalErrs, m.consecutiveErrs)
	}
	if (m.fatal || m.expired) && m.totalErrs <= 0 {
		t.Fatalf("dead mirror violated totalErrs > 0 invariant: totalErrs=%d", m.totalErrs)
	}
}

func TestMirrorPool_ActorConfinementNoMutex(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	fset := token.NewFileSet()
	structs := make(map[string]parsedStructDef)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, name, nil, 0)
		if parseErr != nil {
			t.Fatalf("ParseFile(%s): %v", name, parseErr)
		}
		syncAliases := collectSyncImportAliases(file)
		if name == "mirror.go" && len(syncAliases) > 0 {
			t.Fatalf("mirror.go must not import \"sync\" (found aliases %v)", syncAliases)
		}
		collectStructDefs(file, syncAliases, structs)
	}

	roots := []string{"mirrorPool", "mirrorEntry", "mirrorSelection", "serverEntrySnapshot", "unprobedMirror"}
	for _, root := range roots {
		if _, ok := structs[root]; !ok {
			t.Fatalf("expected struct %s in rangesteal package", root)
		}
		if path, found := findForbiddenMutexInASTStruct(root, structs, root, make(map[string]bool)); found {
			t.Fatalf("DualActor-confined type %s must not embed or hold sync.Mutex/sync.RWMutex/sync.Locker (found at %s)",
				root, path)
		}
	}

	assertASTMutexWalkerDetectsViolations(t)
}

type parsedStructDef struct {
	st          *ast.StructType
	syncAliases map[string]bool
}

func collectSyncImportAliases(file *ast.File) map[string]bool {
	aliases := make(map[string]bool)
	for _, imp := range file.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil || path != "sync" {
			continue
		}
		if imp.Name != nil && imp.Name.Name != "_" && imp.Name.Name != "." {
			aliases[imp.Name.Name] = true
		} else {
			aliases["sync"] = true
		}
	}
	return aliases
}

func collectStructDefs(file *ast.File, syncAliases map[string]bool, dst map[string]parsedStructDef) {
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			if st, ok := ts.Type.(*ast.StructType); ok {
				dst[ts.Name.Name] = parsedStructDef{st: st, syncAliases: syncAliases}
			}
		}
	}
}

func findForbiddenMutexInASTStruct(name string, structs map[string]parsedStructDef, path string, visited map[string]bool) (string, bool) {
	if visited[name] {
		return "", false
	}
	def, ok := structs[name]
	if !ok || def.st == nil {
		return "", false
	}
	visited[name] = true
	return inspectStructFieldsForMutex(def.st, def.syncAliases, structs, path, visited)
}

func inspectStructFieldsForMutex(
	st *ast.StructType,
	syncAliases map[string]bool,
	structs map[string]parsedStructDef,
	path string,
	visited map[string]bool,
) (string, bool) {
	if st == nil || st.Fields == nil {
		return "", false
	}
	for _, field := range st.Fields.List {
		label := "<embedded>"
		if len(field.Names) > 0 {
			label = field.Names[0].Name
		}
		if hit, found := inspectTypeExprForMutex(field.Type, syncAliases, structs, path+"."+label, visited); found {
			return hit, true
		}
	}
	return "", false
}

func inspectTypeExprForMutex(
	expr ast.Expr,
	syncAliases map[string]bool,
	structs map[string]parsedStructDef,
	path string,
	visited map[string]bool,
) (string, bool) {
	switch e := ast.Unparen(expr).(type) {
	case *ast.StarExpr:
		return inspectTypeExprForMutex(e.X, syncAliases, structs, path, visited)
	case *ast.ArrayType:
		return inspectTypeExprForMutex(e.Elt, syncAliases, structs, path, visited)
	case *ast.MapType:
		if hit, ok := inspectTypeExprForMutex(e.Key, syncAliases, structs, path+"[key]", visited); ok {
			return hit, true
		}
		return inspectTypeExprForMutex(e.Value, syncAliases, structs, path+"[val]", visited)
	case *ast.SelectorExpr:
		if pkg, ok := ast.Unparen(e.X).(*ast.Ident); ok && syncAliases[pkg.Name] {
			switch e.Sel.Name {
			case "Mutex", "RWMutex", "Locker":
				return path, true
			}
		}
		return "", false
	case *ast.Ident:
		return findForbiddenMutexInASTStruct(e.Name, structs, path, visited)
	case *ast.StructType:
		return inspectStructFieldsForMutex(e, syncAliases, structs, path, visited)
	default:
		return "", false
	}
}

func assertASTMutexWalkerDetectsViolations(t *testing.T) {
	t.Helper()
	const sample = `package sample
import s "sync"
type helper struct { lock *s.Mutex }
type badDirect struct { mu s.RWMutex }
type badNested struct { inner struct { s.Mutex } }
type badHelper struct { items []helper }
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", sample, 0)
	if err != nil {
		t.Fatalf("ParseFile(sample): %v", err)
	}
	structs := make(map[string]parsedStructDef)
	collectStructDefs(file, collectSyncImportAliases(file), structs)
	for _, name := range []string{"badDirect", "badNested", "badHelper"} {
		if _, found := findForbiddenMutexInASTStruct(name, structs, name, make(map[string]bool)); !found {
			t.Fatalf("AST mutex walker failed to detect forbidden lock in %s", name)
		}
	}
}

type failingProbeFetcher struct {
	errByURI map[string]error
}

func (f *failingProbeFetcher) Probe(_ context.Context, uris []string, _ ports.FetchOptions) (ports.ResourceMeta, error) {
	if len(uris) > 0 {
		if err, ok := f.errByURI[uris[0]]; ok {
			return ports.ResourceMeta{}, err
		}
	}
	return ports.ResourceMeta{}, ports.ErrFatalRemote
}

func (f *failingProbeFetcher) FetchRange(_ context.Context, _ string, _, _ int64, _ ports.FetchOptions) (io.ReadCloser, error) {
	return nil, ports.ErrFatalRemote
}

func TestContract_HandleProbeDoneAppliesOutcomesOnInitialFailure(t *testing.T) {
	t.Run("unit_handleProbeDone_applies_outcomes_before_abort", func(t *testing.T) {
		clk := sim.NewManualClock(time.Date(2026, 12, 24, 12, 5, 0, 0, time.UTC))
		uris := []string{"https://expired.test/f", "https://fatal.test/f", "https://transient.test/f"}
		s, _ := newContractTestSession(t, clk, uris)
		s.phase = phaseProbing
		s.sink = nil
		s.probeActive = true
		s.probeGen = 1

		s.handleProbeDone(&ctrlProbeDone{
			probeGen:  1,
			mirrorGen: s.mirrors.gen,
			probeOutcomes: []mirrorProbeOutcome{
				{index: 0, rtt: 5 * time.Millisecond, err: ports.ErrLinkExpired},
				{index: 1, rtt: 8 * time.Millisecond, err: ports.ErrFatalRemote},
				{index: 2, rtt: 12 * time.Millisecond, err: ports.ErrTransientRemote},
			},
			err: ports.ErrLinkExpired,
		})

		if s.phase != phaseStopping || s.outcome != outcomeError || !errors.Is(s.termErr, ports.ErrLinkExpired) {
			t.Fatalf("terminal state = (phase=%v outcome=%v err=%v), want (phaseStopping, outcomeError, ErrLinkExpired)",
				s.phase, s.outcome, s.termErr)
		}
		assertMirrorFailureCounters(t, s.mirrors.entries[0], ports.ErrLinkExpired, false, true)
		assertMirrorFailureCounters(t, s.mirrors.entries[1], ports.ErrFatalRemote, true, false)
		assertMirrorFailureCounters(t, s.mirrors.entries[2], ports.ErrTransientRemote, false, false)
	})

	t.Run("synctest_all_initial_probes_fail_propagates_to_mirror_pool", func(t *testing.T) {
		uris := []string{"https://m0.test/file.bin", "https://m1.test/file.bin"}
		errByURI := map[string]error{
			uris[0]: ports.ErrLinkExpired,
			uris[1]: ports.ErrFatalRemote,
		}
		runInitialProbeFailureSynctest(t, 1, uris, errByURI, func(t *testing.T, sess *Session) {
			if sess.mirrors.hasViableMirror() {
				t.Fatal("expected all mirrors dead after all initial probes failed permanently")
			}
			assertMirrorFailureCounters(t, sess.mirrors.entries[0], ports.ErrLinkExpired, false, true)
			assertMirrorFailureCounters(t, sess.mirrors.entries[1], ports.ErrFatalRemote, true, false)
		})
	})

	t.Run("synctest_transient_probe_exhaustion_propagates_to_mirror_pool", func(t *testing.T) {
		uris := []string{"https://t0.test/file.bin", "https://t1.test/file.bin"}
		errByURI := map[string]error{
			uris[0]: ports.ErrTransientRemote,
			uris[1]: ports.ErrFatalRemote,
		}
		runInitialProbeFailureSynctest(t, 2, uris, errByURI, func(t *testing.T, sess *Session) {
			assertMirrorFailureCounters(t, sess.mirrors.entries[0], ports.ErrTransientRemote, false, false)
			assertMirrorFailureCounters(t, sess.mirrors.entries[1], ports.ErrFatalRemote, true, false)
		})
	})
}

func runInitialProbeFailureSynctest(
	t *testing.T,
	taskNum int64,
	uris []string,
	errByURI map[string]error,
	verify func(t *testing.T, sess *Session),
) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		before := goleak.IgnoreCurrent()
		defer goleak.VerifyNone(t, before)

		clk := sim.NewSynctestClock(time.Date(2026, 12, 24, 12, 10, 0, 0, time.UTC))
		sfs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		sinkFactory := sim.NewSimDiskSinkFactory(sfs, sim.SimDiskSinkOptions{
			Clock:  clk,
			Budget: sim.NewSimBufferBudget(4 << 20),
		})
		eng, err := New(Config{
			FS:          sfs,
			SinkFactory: sinkFactory,
			Clock:       clk,
			Fetcher:     &failingProbeFetcher{errByURI: errByURI},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		dir, err := pathalg.ParseLocalDirFor("/dl", pathalg.LocalPathFlavorPOSIX)
		if err != nil {
			t.Fatalf("ParseLocalDirFor: %v", err)
		}
		gid, err := task.GIDFromTaskID(task.TaskID(taskNum))
		if err != nil {
			t.Fatalf("GIDFromTaskID: %v", err)
		}
		tk := &task.Task{
			ID:        task.TaskID(taskNum),
			GID:       gid,
			Protocol:  task.ProtocolHTTP,
			State:     task.StateResolving,
			URIs:      uris,
			TargetDir: dir,
		}
		opts, err := option.ResolveEffectiveOptions(
			option.TaskOptionLayer{MaxTries: algebraic.Some(1)},
			option.TaskOptionLayer{},
			option.GlobalOptionLayer{},
			option.GlobalOptionLayer{},
			option.GlobalOptionLayer{},
		)
		if err != nil {
			t.Fatalf("ResolveEffectiveOptions: %v", err)
		}

		cb := &recordingSessionCallbacks{}
		ps, err := eng.Start(context.Background(), tk, opts, cb)
		if err != nil {
			t.Fatalf("eng.Start: %v", err)
		}
		sess := ps.(*Session)
		<-sess.doneCh
		synctest.Wait()
		verify(t, sess)
	})
}
