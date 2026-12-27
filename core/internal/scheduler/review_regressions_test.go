package scheduler_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

type manualCallbackEngine struct {
	proto    task.Protocol
	mu       sync.Mutex
	sessions map[task.GID]*manualCallbackSession
}

func newManualCallbackEngine(proto task.Protocol) *manualCallbackEngine {
	return &manualCallbackEngine{
		proto:    proto,
		sessions: make(map[task.GID]*manualCallbackSession),
	}
}

func (e *manualCallbackEngine) Protocol() task.Protocol { return e.proto }
func (e *manualCallbackEngine) CanHandle(_ string) bool { return true }

func (e *manualCallbackEngine) Start(
	_ context.Context,
	t *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	sess := &manualCallbackSession{cb: cb}
	e.mu.Lock()
	e.sessions[t.GID] = sess
	e.mu.Unlock()
	return sess, nil
}

func (e *manualCallbackEngine) waitSession(t *testing.T, gid task.GID) *manualCallbackSession {
	t.Helper()
	synctest.Wait()
	e.mu.Lock()
	sess := e.sessions[gid]
	e.mu.Unlock()
	if sess == nil {
		t.Fatalf("expected manual session for gid %s to start", gid)
	}
	return sess
}

type manualCallbackSession struct {
	cb ports.SessionCallbacks
}

var _ ports.FinalizedAwareSession = (*manualCallbackSession)(nil)

func (s *manualCallbackSession) Pause(_ context.Context) error             { return nil }
func (s *manualCallbackSession) Cancel(_ context.Context) error            { return nil }
func (s *manualCallbackSession) UpdateOptions(_ ports.SessionUpdate) error { return nil }
func (s *manualCallbackSession) Snapshot() task.TaskProgress               { return task.TaskProgress{} }
func (s *manualCallbackSession) Peers() []ports.PeerInfo                   { return nil }
func (s *manualCallbackSession) OnFinalized(_ []task.TaskFile) error       { return nil }

func TestScheduler_MetadataResetOnETagChangeAndShrink(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("ETagChangeClearsSegmentsAtomically", testMetadataResetETagChange)
	t.Run("ExplicitResetProgressClearsSegments", testMetadataExplicitResetFlag)
	t.Run("RemoteShrinkWithSparseSegmentSucceeds", testMetadataRemoteShrinkSparse)
}

func testMetadataResetETagChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		rel := mustDest(t, "etag.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, make([]byte, 65536))

		segs, _ := interval.New(interval.Range{Start: 0, End: 65536})
		tk := seedPausedResumeTask(t, ctx, repo, clk.Now(), 9001, targetDir, rel, 131072, 65536, segs, `"v1"`)

		eng := newManualCallbackEngine(task.ProtocolHTTP)
		sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, eng)
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		if err := sched.Unpause(ctx, tk.GID); err != nil {
			t.Fatalf("Unpause: %v", err)
		}
		sess := eng.waitSession(t, tk.GID)

		err := sess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
			Name:         "etag.bin",
			TotalLength:  131072,
			ETag:         `"v2"`,
			AcceptRanges: true,
		})
		if err != nil {
			t.Fatalf("OnMetadataResolved: %v", err)
		}

		stored, err := repo.GetTask(ctx, tk.ID)
		if err != nil {
			t.Fatalf("repo.GetTask: %v", err)
		}
		if stored.State != task.StateActive {
			t.Fatalf("state = %s, want active", stored.State)
		}
		if stored.Progress.ETag != `"v2"` {
			t.Fatalf("ETag = %q, want \"v2\"", stored.Progress.ETag)
		}
		if !stored.Progress.Segments.IsEmpty() || stored.Progress.CompletedLength != 0 {
			t.Fatalf("stale segments survived ETag change: segs=%v completed=%d",
				stored.Progress.Segments.Ranges(), stored.Progress.CompletedLength)
		}
		if stored.Files[0].CompletedLength != 0 {
			t.Fatalf("Files[0].CompletedLength = %d, want 0", stored.Files[0].CompletedLength)
		}
	})
}

func testMetadataExplicitResetFlag(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		rel := mustDest(t, "reset.bin", pathalg.LocalPathFlavorPOSIX)
		segs, _ := interval.New(interval.Range{Start: 0, End: 4096})
		tk := seedPausedResumeTask(t, ctx, repo, clk.Now(), 9002, targetDir, rel, 65536, 4096, segs, `"same"`)

		eng := newManualCallbackEngine(task.ProtocolHTTP)
		sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, eng)
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		if err := sched.Unpause(ctx, tk.GID); err != nil {
			t.Fatalf("Unpause: %v", err)
		}
		sess := eng.waitSession(t, tk.GID)

		err := sess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
			Name:          "reset.bin",
			TotalLength:   65536,
			ETag:          `"same"`,
			AcceptRanges:  true,
			ResetProgress: true,
		})
		if err != nil {
			t.Fatalf("OnMetadataResolved: %v", err)
		}
		stored, err := repo.GetTask(ctx, tk.ID)
		if err != nil {
			t.Fatalf("repo.GetTask: %v", err)
		}
		if !stored.Progress.Segments.IsEmpty() || stored.Progress.CompletedLength != 0 {
			t.Fatalf("ResetProgress=true did not clear progress: segs=%v completed=%d",
				stored.Progress.Segments.Ranges(), stored.Progress.CompletedLength)
		}
	})
}

func testMetadataRemoteShrinkSparse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		rel := mustDest(t, "shrink.bin", pathalg.LocalPathFlavorPOSIX)
		const (
			newTotal = 49152
			segStart = newTotal + 16384
			segEnd   = segStart + 32768
		)
		segs, _ := interval.New(interval.Range{Start: segStart, End: segEnd})
		tk := seedPausedResumeTask(t, ctx, repo, clk.Now(), 9003, targetDir, rel, 131072, segEnd-segStart, segs, "")

		eng := newManualCallbackEngine(task.ProtocolHTTP)
		sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, eng)
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		if err := sched.Unpause(ctx, tk.GID); err != nil {
			t.Fatalf("Unpause: %v", err)
		}
		sess := eng.waitSession(t, tk.GID)

		err := sess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
			Name:         "shrink.bin",
			TotalLength:  newTotal,
			AcceptRanges: true,
		})
		if err != nil {
			t.Fatalf("OnMetadataResolved on remote shrink failed: %v", err)
		}
		stored, err := repo.GetTask(ctx, tk.ID)
		if err != nil {
			t.Fatalf("repo.GetTask: %v", err)
		}
		if stored.State != task.StateActive || stored.Progress.TotalLength != 49152 {
			t.Fatalf("unexpected task after shrink: state=%s total=%d", stored.State, stored.Progress.TotalLength)
		}
		if !stored.Progress.Segments.IsEmpty() || stored.Progress.CompletedLength != 0 {
			t.Fatalf("expected cleared segments on shrink, got segs=%v completed=%d",
				stored.Progress.Segments.Ranges(), stored.Progress.CompletedLength)
		}
	})
}

func seedPausedResumeTask(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	now time.Time,
	id task.TaskID,
	targetDir pathalg.LocalDir,
	rel pathalg.LocalRootedDest,
	total, completed int64,
	segs interval.Set,
	etag string,
) *task.Task {
	t.Helper()
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		t.Fatalf("GIDFromTaskID: %v", err)
	}
	tk := &task.Task{
		ID:         id,
		GID:        gid,
		Protocol:   task.ProtocolHTTP,
		State:      task.StatePaused,
		QueueOrder: 1,
		Name:       rel.Base(),
		URIs:       []string{"https://example.com/" + rel.Base()},
		TargetDir:  targetDir,
		Files:      []task.TaskFile{{Index: 1, RelPath: rel, Length: total, CompletedLength: completed, Selected: true}},
		Progress: task.TaskProgress{
			TotalLength:     total,
			CompletedLength: completed,
			Segments:        segs,
			ETag:            etag,
			AcceptRanges:    true,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	return tk
}

type gatingSinkEngine struct {
	mu                 sync.Mutex
	openSinks          atomic.Int32
	maxConcurrentSinks atomic.Int32
	startCount         atomic.Int32
	pauseGate          chan struct{}
	pauseGates         []chan struct{}
	pausedSnapshot     task.TaskProgress
	observedStarts     []task.TaskProgress
}

func (e *gatingSinkEngine) Protocol() task.Protocol { return task.ProtocolHTTP }
func (e *gatingSinkEngine) CanHandle(_ string) bool { return true }

func (e *gatingSinkEngine) Start(
	ctx context.Context,
	t *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	cur := e.openSinks.Add(1)
	for {
		prev := e.maxConcurrentSinks.Load()
		if cur <= prev || e.maxConcurrentSinks.CompareAndSwap(prev, cur) {
			break
		}
	}
	n := e.startCount.Add(1)
	e.mu.Lock()
	e.observedStarts = append(e.observedStarts, t.Progress.Clone())
	e.mu.Unlock()

	_ = cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
		Name:         "dual.bin",
		TotalLength:  131072,
		AcceptRanges: true,
	})
	releaseCh := e.pauseGate
	gatePause := n == 1
	if int(n-1) < len(e.pauseGates) && e.pauseGates[n-1] != nil {
		releaseCh = e.pauseGates[n-1]
		gatePause = true
	}
	return &gatingSinkSession{
		eng:        e,
		releaseCh:  releaseCh,
		isFirst:    gatePause,
		pausedSnap: e.pausedSnapshot.Clone(),
	}, nil
}

type gatingSinkSession struct {
	eng        *gatingSinkEngine
	releaseCh  chan struct{}
	isFirst    bool
	pausedSnap task.TaskProgress
	closedOnce sync.Once
}

func (s *gatingSinkSession) Pause(ctx context.Context) error {
	if s.isFirst && s.releaseCh != nil {
		select {
		case <-s.releaseCh:
		case <-ctx.Done():
		}
	}
	s.closedOnce.Do(func() { s.eng.openSinks.Add(-1) })
	return nil
}

func (s *gatingSinkSession) Cancel(_ context.Context) error {
	s.closedOnce.Do(func() { s.eng.openSinks.Add(-1) })
	return nil
}

func (s *gatingSinkSession) UpdateOptions(_ ports.SessionUpdate) error { return nil }
func (s *gatingSinkSession) Snapshot() task.TaskProgress               { return s.pausedSnap.Clone() }
func (s *gatingSinkSession) Peers() []ports.PeerInfo                   { return nil }

func TestScheduler_PauseImmediateUnpauseSerializesSessionsAndFlushes(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		segs, _ := interval.New(interval.Range{Start: 0, End: 65536})
		eng := &gatingSinkEngine{
			pauseGate: make(chan struct{}),
			pausedSnapshot: task.TaskProgress{
				TotalLength:     131072,
				CompletedLength: 65536,
				Segments:        segs,
				AcceptRanges:    true,
			},
		}

		sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/dual.bin"}})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		waitTaskState(t, sched, clk, added.GID, task.StateActive)
		synctest.Wait()

		if err := sched.Pause(ctx, added.GID, false); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if err := sched.Unpause(ctx, added.GID); err != nil {
			t.Fatalf("Unpause: %v", err)
		}
		synctest.Wait()

		if got := eng.startCount.Load(); got != 1 {
			t.Fatalf("startCount while old session still stopping = %d, want 1", got)
		}
		if maxOpen := eng.maxConcurrentSinks.Load(); maxOpen != 1 {
			t.Fatalf("maxConcurrentOpenSinks = %d, want 1", maxOpen)
		}

		close(eng.pauseGate)
		waitTaskState(t, sched, clk, added.GID, task.StateActive)
		synctest.Wait()

		if got := eng.startCount.Load(); got != 2 {
			t.Fatalf("startCount after old session stopped = %d, want 2", got)
		}
		if maxOpen := eng.maxConcurrentSinks.Load(); maxOpen != 1 {
			t.Fatalf("maxConcurrentOpenSinks across Pause+Unpause = %d, want 1", maxOpen)
		}

		eng.mu.Lock()
		secondStartProg := eng.observedStarts[1]
		eng.mu.Unlock()
		if secondStartProg.CompletedLength != 65536 || !secondStartProg.Segments.Equal(segs) {
			t.Fatalf("second session did not receive flushed paused snapshot: completed=%d segs=%v",
				secondStartProg.CompletedLength, secondStartProg.Segments.Ranges())
		}

		if err := sched.Pause(ctx, added.GID, false); err != nil {
			t.Fatalf("second Pause: %v", err)
		}
		synctest.Wait()
		stored, err := repo.GetTask(ctx, added.ID)
		if err != nil {
			t.Fatalf("repo.GetTask: %v", err)
		}
		if stored.Progress.CompletedLength != 65536 || !stored.Progress.Segments.Equal(segs) {
			t.Fatalf("Repo did not immediately persist paused snapshot: completed=%d segs=%v",
				stored.Progress.CompletedLength, stored.Progress.Segments.Ranges())
		}
	})
}

type blockingStartEngine struct {
	startEntered chan struct{}
	releaseStart chan struct{}
	sess         *trackableSession
}

func (e *blockingStartEngine) Protocol() task.Protocol { return task.ProtocolHTTP }
func (e *blockingStartEngine) CanHandle(_ string) bool { return true }

func (e *blockingStartEngine) Start(
	_ context.Context,
	_ *task.Task,
	_ option.EffectiveTaskOptions,
	_ ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	close(e.startEntered)
	<-e.releaseStart
	return e.sess, nil
}

type trackableSession struct {
	paused   atomic.Bool
	canceled atomic.Bool
}

func (s *trackableSession) Pause(_ context.Context) error             { s.paused.Store(true); return nil }
func (s *trackableSession) Cancel(_ context.Context) error            { s.canceled.Store(true); return nil }
func (s *trackableSession) UpdateOptions(_ ports.SessionUpdate) error { return nil }
func (s *trackableSession) Snapshot() task.TaskProgress               { return task.TaskProgress{} }
func (s *trackableSession) Peers() []ports.PeerInfo                   { return nil }

func TestScheduler_ShutdownDuringInFlightStartCancelsOrphanSession(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("GracefulDrainWaitsAndCancels", func(t *testing.T) {
		runShutdownInFlightStartCase(t, false)
	})
	t.Run("TimedOutShutdownFallbackCancels", func(t *testing.T) {
		runShutdownInFlightStartCase(t, true)
	})
}

func runShutdownInFlightStartCase(t *testing.T, shortShutdownCtx bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 3, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		sess := &trackableSession{}
		eng := &blockingStartEngine{
			startEntered: make(chan struct{}),
			releaseStart: make(chan struct{}),
			sess:         sess,
		}
		sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, eng)

		if _, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/slowstart.bin"}}); err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		<-eng.startEntered

		shutDone := make(chan error, 1)
		err := conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
			if err := n.Go(func(_ context.Context) error {
				shutCtx := runCtx
				var cancel context.CancelFunc
				if shortShutdownCtx {
					shutCtx, cancel = context.WithTimeout(runCtx, 5*time.Millisecond)
					defer cancel()
				}
				shutDone <- sched.Shutdown(shutCtx)
				return nil
			}); err != nil {
				return err
			}
			synctest.Wait()
			if shortShutdownCtx {
				clk.Advance(10 * time.Millisecond)
				synctest.Wait()
			} else {
				select {
				case err := <-shutDone:
					t.Fatalf("Shutdown returned prematurely while eng.Start was in flight: %v", err)
				default:
				}
			}
			close(eng.releaseStart)
			return nil
		})
		if err != nil {
			t.Fatalf("RunWait: %v", err)
		}
		<-shutDone
		if !sess.canceled.Load() {
			t.Fatalf("expected orphaned session from in-flight Start to be canceled (paused=%v canceled=%v)",
				sess.paused.Load(), sess.canceled.Load())
		}
	})
}

func TestScheduler_UnknownLengthUpdatesFileLengthOnCompletion(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		eng := newManualCallbackEngine(task.ProtocolHTTP)
		sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/stream.bin"}})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		sess := eng.waitSession(t, added.GID)

		if err := sess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
			Name:         "stream.bin",
			TotalLength:  task.UnknownLength,
			AcceptRanges: false,
		}); err != nil {
			t.Fatalf("OnMetadataResolved: %v", err)
		}

		payload := make([]byte, 32768)
		sim.FillDeterministic(55, 0, payload)
		partRel := mustDest(t, "stream.bin.part", pathalg.LocalPathFlavorPOSIX)
		writeDurableFile(t, fs, targetDir, partRel, payload)

		segs, _ := interval.New(interval.Range{Start: 0, End: int64(len(payload))})
		sess.cb.OnProgress(task.TaskProgress{
			TotalLength:     int64(len(payload)),
			CompletedLength: int64(len(payload)),
			Segments:        segs,
		})
		sess.cb.OnCompleted()

		got := waitTaskState(t, sched, clk, added.GID, task.StateCompleted)
		if got.Progress.TotalLength != 32768 {
			t.Fatalf("Progress.TotalLength = %d, want 32768", got.Progress.TotalLength)
		}
		if len(got.Files) != 1 || got.Files[0].Length != 32768 || got.Files[0].CompletedLength != 32768 {
			t.Fatalf("Files[0] = %+v, want Length=32768 CompletedLength=32768", got.Files)
		}
		stored, err := repo.GetTask(ctx, added.ID)
		if err != nil {
			t.Fatalf("repo.GetTask: %v", err)
		}
		if stored.Files[0].Length != 32768 || stored.Files[0].CompletedLength != 32768 {
			t.Fatalf("persisted Files[0] = %+v, want Length=32768 CompletedLength=32768", stored.Files)
		}
	})
}

func TestScheduler_GetEffectiveGlobalOptions(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 5, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		defaultTarget := mustDir(t, "/default/out", pathalg.LocalPathFlavorPOSIX)
		defaultTemp := mustDir(t, "/default/tmp", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(defaultTarget, 0o755)
		_ = fs.EnsureRoot(defaultTemp, 0o755)

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(6),
			Engines:          []ports.ProtocolEngine{newControlledEngine(task.ProtocolHTTP, fs, clk)},
			DefaultTargetDir: defaultTarget,
			DefaultTempDir:   algebraic.Some(defaultTemp),
			StaticLayers: scheduler.StaticLayers{
				YAML: option.GlobalOptionLayer{
					Split:             algebraic.Some(4),
					UserAgent:         algebraic.Some("yaml-agent"),
					LegacyPassthrough: map[string]string{"enable-mmap": "false", "file-allocation": "none"},
				},
				EnvCLI: option.GlobalOptionLayer{
					MaxConnectionPerServer: algebraic.Some(8),
					LegacyPassthrough:      map[string]string{"disk-cache": "32M", "file-allocation": "falloc"},
				},
			},
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		snap, err := sched.GetEffectiveGlobalOptions(ctx)
		if err != nil {
			t.Fatalf("GetEffectiveGlobalOptions: %v", err)
		}
		assertInitialGlobalSnapshot(t, snap, defaultTarget, defaultTemp)

		snap.Defaults.LegacyPassthrough["mutated"] = "bad"

		if err := sched.ChangeGlobalOption(ctx, option.GlobalOptionLayer{
			MaxConcurrentDownloads: algebraic.Some(12),
			MaxConnectionPerServer: algebraic.Some(16),
			Split:                  algebraic.Some(10),
			Dir:                    algebraic.Some("/override/out"),
			LegacyPassthrough:      map[string]string{"bt-save-metadata": "true", "enable-mmap": "true", "file-allocation": "prealloc"},
		}); err != nil {
			t.Fatalf("ChangeGlobalOption: %v", err)
		}
		snap2, err := sched.GetEffectiveGlobalOptions(ctx)
		if err != nil {
			t.Fatalf("GetEffectiveGlobalOptions after update: %v", err)
		}
		assertUpdatedGlobalSnapshot(t, snap2, defaultTemp)
	})
}

func assertInitialGlobalSnapshot(
	t *testing.T,
	snap scheduler.GlobalOptionsSnapshot,
	defaultTarget, defaultTemp pathalg.LocalDir,
) {
	t.Helper()
	if snap.Global.MaxConcurrentDownloads != option.DefaultMaxConcurrentDownloads {
		t.Fatalf("MaxConcurrentDownloads = %d, want %d", snap.Global.MaxConcurrentDownloads, option.DefaultMaxConcurrentDownloads)
	}
	if snap.Defaults.Split != 4 || snap.Defaults.MaxConnectionPerServer != 8 || snap.Defaults.UserAgent != "yaml-agent" {
		t.Fatalf("unexpected static defaults: split=%d maxConn=%d ua=%q",
			snap.Defaults.Split, snap.Defaults.MaxConnectionPerServer, snap.Defaults.UserAgent)
	}
	if dir, ok := snap.Defaults.Dir.Get(); !ok || dir != defaultTarget.Raw() {
		t.Fatalf("Defaults.Dir = %v, want %s", snap.Defaults.Dir, defaultTarget.Raw())
	}
	if td, ok := snap.Defaults.TempDir.Get(); !ok || td != defaultTemp.Raw() {
		t.Fatalf("Defaults.TempDir = %v, want %s", snap.Defaults.TempDir, defaultTemp.Raw())
	}
	lp := snap.Defaults.LegacyPassthrough
	if lp["enable-mmap"] != "false" || lp["disk-cache"] != "32M" || lp["file-allocation"] != "falloc" {
		t.Fatalf("unexpected LegacyPassthrough: %v", lp)
	}
}

func assertUpdatedGlobalSnapshot(t *testing.T, snap scheduler.GlobalOptionsSnapshot, defaultTemp pathalg.LocalDir) {
	t.Helper()
	if snap.Global.MaxConcurrentDownloads != 12 {
		t.Fatalf("MaxConcurrentDownloads = %d, want 12", snap.Global.MaxConcurrentDownloads)
	}
	if dir, ok := snap.Defaults.Dir.Get(); !ok || dir != "/override/out" {
		t.Fatalf("Defaults.Dir = %v, want /override/out", snap.Defaults.Dir)
	}
	if td, ok := snap.Defaults.TempDir.Get(); !ok || td != defaultTemp.Raw() {
		t.Fatalf("Defaults.TempDir = %v, want %s", snap.Defaults.TempDir, defaultTemp.Raw())
	}
	if snap.Defaults.MaxConnectionPerServer != 8 || snap.Defaults.Split != 10 {
		t.Fatalf("precedence mismatch (EnvCLI > globalDyn > YAML): maxConn=%d split=%d",
			snap.Defaults.MaxConnectionPerServer, snap.Defaults.Split)
	}
	lp := snap.Defaults.LegacyPassthrough
	if lp["enable-mmap"] != "true" || lp["disk-cache"] != "32M" || lp["bt-save-metadata"] != "true" || lp["file-allocation"] != "falloc" {
		t.Fatalf("unexpected updated LegacyPassthrough: %v", lp)
	}
	if _, leaked := lp["mutated"]; leaked {
		t.Fatal("mutating prior snapshot leaked into scheduler state")
	}
}

func TestFinalizer_ZeroValueFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)
	var zeroFin scheduler.Finalizer
	ctx := context.Background()
	dir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
	rel := mustDest(t, "a.bin", pathalg.LocalPathFlavorPOSIX)
	tk := makeFinalizerTask(t, 9100, algebraic.None[pathalg.LocalDir](), dir, task.TaskFile{
		Index: 1, RelPath: rel, Length: 1, CompletedLength: 1, Selected: true,
	})
	if _, err := zeroFin.Finalize(ctx, tk, defaultEffectiveOpts(t)); !errors.Is(err, scheduler.ErrInvalidConfig) {
		t.Fatalf("zero Finalizer.Finalize err = %v, want ErrInvalidConfig", err)
	}
	if err := zeroFin.CleanupSourceParts(dir, []pathalg.LocalRootedDest{rel}); err != nil {
		t.Fatalf("zero Finalizer.CleanupSourceParts err = %v, want nil", err)
	}
	if err := zeroFin.CleanupStagingFiles(tk); err != nil {
		t.Fatalf("zero Finalizer.CleanupStagingFiles err = %v, want nil", err)
	}
}

func TestScheduler_FinalizingIgnoresConcurrentBTSessionError(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 6, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		btEng := newManualCallbackEngine(task.ProtocolBitTorrent)

		finEntered := make(chan struct{})
		releaseFin := make(chan struct{})
		var gated atomic.Bool
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateFinalizingPhase && gated.CompareAndSwap(false, true) {
				close(finEntered)
				<-releaseFin
			}
			return nil
		})

		sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, btEng)
		defer func() { _ = sched.Shutdown(ctx) }()

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		sess := btEng.waitSession(t, added.GID)
		payload := []byte("bt-finalizing-guard-payload")
		rel := mustDest(t, "iso.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, payload)

		if err := sess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
			Name:        "iso.bin",
			TotalLength: int64(len(payload)),
			Files: []task.TaskFile{{
				Index: 1, RelPath: rel, Length: int64(len(payload)), Selected: true,
			}},
		}); err != nil {
			t.Fatalf("OnMetadataResolved: %v", err)
		}
		sess.cb.OnCompleted()
		<-finEntered

		sess.cb.OnError(1, errors.New("transient peer error during finalizing"))
		synctest.Wait()

		close(releaseFin)
		got := waitTaskState(t, sched, clk, added.GID, task.StateSeeding)
		if got.ErrorCode != 0 {
			t.Fatalf("unexpected ErrorCode=%d after finalizing", got.ErrorCode)
		}
	})
}

type slotReservationHarness struct {
	sched       *scheduler.Scheduler
	clk         *sim.SynctestClock
	eng         *gatingSinkEngine
	g1          task.GID
	g2          task.GID
	releaseGate func()
	cleanup     func()
}

func setupGatingSlotReservationHarness(t *testing.T, ctx context.Context) slotReservationHarness {
	t.Helper()
	clk := sim.NewSynctestClock(time.Date(2026, 7, 7, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
	_ = fs.EnsureRoot(targetDir, 0o755)
	eng := &gatingSinkEngine{
		pauseGate: make(chan struct{}),
		pausedSnapshot: task.TaskProgress{
			TotalLength:  131072,
			AcceptRanges: true,
		},
	}
	sched, err := scheduler.New(scheduler.Config{
		Repo:             repo,
		FS:               fs,
		Clock:            clk,
		Entropy:          sim.NewSeededRand(79),
		Engines:          []ports.ProtocolEngine{eng},
		DefaultTargetDir: targetDir,
		StaticLayers: scheduler.StaticLayers{
			YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(1)},
		},
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(eng.pauseGate) }) }
	cleanup := func() {
		releaseGate()
		_ = sched.Shutdown(ctx)
		_ = repo.Close()
	}
	t1 := mustAddTestURI(t, ctx, sched, "https://example.com/one.bin")
	t2 := mustAddTestURI(t, ctx, sched, "https://example.com/two.bin")
	waitTaskState(t, sched, clk, t1.GID, task.StateActive)
	synctest.Wait()

	if err := sched.PauseAll(ctx, false); err != nil {
		cleanup()
		t.Fatalf("PauseAll: %v", err)
	}
	if err := sched.UnpauseAll(ctx); err != nil {
		cleanup()
		t.Fatalf("UnpauseAll: %v", err)
	}
	synctest.Wait()

	if got := eng.startCount.Load(); got != 1 {
		cleanup()
		t.Fatalf("t2 stole slot while t1 was draining: startCount=%d, want 1", got)
	}
	return slotReservationHarness{
		sched:       sched,
		clk:         clk,
		eng:         eng,
		g1:          t1.GID,
		g2:          t2.GID,
		releaseGate: releaseGate,
		cleanup:     cleanup,
	}
}

func TestScheduler_SlotReservationOnPauseAllUnpauseAllAndSlowPause(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("PreservesFIFOOrderWhileSessionDrains", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			h := setupGatingSlotReservationHarness(t, ctx)
			defer h.cleanup()

			h.releaseGate()
			waitTaskState(t, h.sched, h.clk, h.g1, task.StateActive)
			if got, err := h.sched.GetTask(ctx, h.g2); err != nil || got.State != task.StatePending {
				t.Fatalf("t2 state = (%v, %v), want Pending", got, err)
			}
			if got := h.eng.startCount.Load(); got != 2 {
				t.Fatalf("startCount after drain = %d, want 2", got)
			}
		})
	})
	t.Run("RepausingDrainingPendingUnblocksNextImmediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			h := setupGatingSlotReservationHarness(t, ctx)
			defer h.cleanup()

			if err := h.sched.Pause(ctx, h.g1, false); err != nil {
				t.Fatalf("Pause(g1): %v", err)
			}
			waitTaskState(t, h.sched, h.clk, h.g2, task.StateActive)
		})
	})
	t.Run("ChangePositionAheadOfDrainingUnblocksNextImmediately", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			h := setupGatingSlotReservationHarness(t, ctx)
			defer h.cleanup()

			if _, err := h.sched.ChangePosition(ctx, h.g2, 0, scheduler.PositionSet); err != nil {
				t.Fatalf("ChangePosition(g2, 0): %v", err)
			}
			waitTaskState(t, h.sched, h.clk, h.g2, task.StateActive)
		})
	})
	t.Run("ClampsReservedSlotsAcrossMultipleDrainingTasks", testSlotReservationClampsMultipleDraining)
}

func testSlotReservationClampsMultipleDraining(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)

		gate1 := make(chan struct{})
		gate2 := make(chan struct{})
		var rel1Once, rel2Once sync.Once
		rel1 := func() { rel1Once.Do(func() { close(gate1) }) }
		rel2 := func() { rel2Once.Do(func() { close(gate2) }) }
		eng := &gatingSinkEngine{
			pauseGates: []chan struct{}{gate1, gate2},
			pausedSnapshot: task.TaskProgress{
				TotalLength:  131072,
				AcceptRanges: true,
			},
		}
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)
		defer func() {
			rel1()
			rel2()
			_ = sched.Shutdown(ctx)
			_ = repo.Close()
		}()

		t1 := mustAddTestURI(t, ctx, sched, "https://example.com/c1.bin")
		waitTaskState(t, sched, clk, t1.GID, task.StateActive)
		mustPauseTask(t, ctx, sched, t1.GID)
		t2 := mustAddTestURI(t, ctx, sched, "https://example.com/c2.bin")
		waitTaskState(t, sched, clk, t2.GID, task.StateActive)
		mustPauseTask(t, ctx, sched, t2.GID)
		t3 := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://example.com/c3.bin"}, Paused: true})

		if err := sched.UnpauseAll(ctx); err != nil {
			t.Fatalf("UnpauseAll: %v", err)
		}
		synctest.Wait()
		if got := eng.startCount.Load(); got != 2 {
			t.Fatalf("startCount with two draining tasks = %d, want 2", got)
		}

		rel2()
		synctest.Wait()
		if got := eng.startCount.Load(); got != 2 {
			t.Fatalf("t2 or t3 stole slot while t1 still draining: startCount=%d, want 2", got)
		}

		mustPauseTask(t, ctx, sched, t1.GID)
		waitTaskState(t, sched, clk, t2.GID, task.StateActive)
		assertTaskStateNow(t, ctx, sched, t3.GID, task.StatePending)
		if got := eng.startCount.Load(); got != 3 {
			t.Fatalf("startCount after repausing t1 = %d, want 3", got)
		}
	})
}

func mustPauseTask(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, gid task.GID) {
	t.Helper()
	if err := sched.Pause(ctx, gid, false); err != nil {
		t.Fatalf("Pause(%s): %v", gid, err)
	}
}
