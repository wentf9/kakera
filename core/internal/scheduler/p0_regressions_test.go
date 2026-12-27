package scheduler_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

type ctxGatingPhaseRepo struct {
	*sim.SimTaskRepo
	mu         sync.Mutex
	gateTaskID algebraic.Option[task.TaskID]
	gated      bool
	enteredCh  chan struct{}
	releaseCh  chan struct{}
	releaseErr error
}

func (r *ctxGatingPhaseRepo) UpdateFinalizingPhase(
	ctx context.Context,
	id task.TaskID,
	phase task.FinalizingPhase,
	updatedAt time.Time,
) error {
	r.mu.Lock()
	gateID, hasGateID := r.gateTaskID.Get()
	shouldGate := !r.gated && (!hasGateID || gateID == id)
	if shouldGate {
		r.gated = true
	}
	releaseErr := r.releaseErr
	r.mu.Unlock()
	if shouldGate {
		close(r.enteredCh)
		select {
		case <-r.releaseCh:
			if releaseErr != nil {
				return releaseErr
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return r.SimTaskRepo.UpdateFinalizingPhase(ctx, id, phase, updatedAt)
}

func runDeferredPauseAndTimedOutShutdown(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	gid task.GID,
) (pauseErr, shutErr error) {
	t.Helper()
	pauseErrCh := make(chan error, 1)
	shutErrCh := make(chan error, 1)
	runErr := conc.RunWait(ctx, func(nctx context.Context, n *conc.Nursery) error {
		if err := n.Go(func(pctx context.Context) error {
			pauseErrCh <- sched.Pause(pctx, gid, false)
			return nil
		}); err != nil {
			return err
		}
		synctest.Wait()
		return n.Go(func(sctx context.Context) error {
			shortCtx, cancel := context.WithTimeout(sctx, 20*time.Millisecond)
			defer cancel()
			shutErrCh <- sched.Shutdown(shortCtx)
			return nil
		})
	})
	if runErr != nil {
		t.Fatalf("RunWait: %v", runErr)
	}
	return <-pauseErrCh, <-shutErrCh
}

func TestScheduler_ShutdownTimeoutDuringFinalizingPreservesCrashRecovery(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		baseRepo := sim.NewSimTaskRepo()
		defer func() { _ = baseRepo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		gateRepo := &ctxGatingPhaseRepo{
			SimTaskRepo: baseRepo,
			enteredCh:   make(chan struct{}),
			releaseCh:   make(chan struct{}),
		}
		payload := []byte("bug3-shutdown-timeout-must-preserve-finalizing-recovery")
		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.setPayload("https://example.com/slowfin.bin", payload)

		sched1 := mustNewScheduler(t, scheduler.Config{
			Repo:             gateRepo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(301),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: targetDir,
			DefaultTempDir:   algebraic.Some(tempDir),
		})

		added, err := sched1.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"https://example.com/slowfin.bin"},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		<-gateRepo.enteredCh

		pErr, sErr := runDeferredPauseAndTimedOutShutdown(t, ctx, sched1, added.GID)
		if !errors.Is(pErr, scheduler.ErrSchedulerClosed) {
			t.Fatalf("deferred Pause error = %v, want ErrSchedulerClosed", pErr)
		}
		if !errors.Is(sErr, context.DeadlineExceeded) {
			t.Fatalf("Shutdown(shortCtx) error = %v, want context.DeadlineExceeded", sErr)
		}

		persisted, err := baseRepo.GetTask(ctx, added.ID)
		if err != nil {
			t.Fatalf("GetTask after timed-out Shutdown: %v", err)
		}
		if persisted.State != task.StateFinalizing || persisted.FinalizingPhase != task.FinalizingPhaseCopying {
			t.Fatalf("after Shutdown timeout repo state = (%s, %s), want (finalizing, copying)",
				persisted.State, persisted.FinalizingPhase)
		}

		sched2 := newRecoveryScheduler(t, baseRepo, fs, clk, targetDir, newControlledEngine(task.ProtocolHTTP, fs, clk))
		defer func() { _ = sched2.Shutdown(ctx) }()
		if err := sched2.Bootstrap(ctx); err != nil {
			t.Fatalf("sched2.Bootstrap: %v", err)
		}
		got := waitTaskState(t, sched2, clk, added.GID, task.StateCompleted)
		if got.FinalizingPhase != task.FinalizingPhaseNone {
			t.Fatalf("recovered FinalizingPhase = %q, want none", got.FinalizingPhase)
		}
		rel := mustDest(t, "slowfin.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		if actual := readFileMust(t, fs, targetDir, rel); !bytes.Equal(actual, payload) {
			t.Fatalf("recovered payload mismatch")
		}
		assertFileExists(t, fs, tempDir, partRel, false)
	})
}

type btFinalizingRecoveryCase struct {
	name        string
	phase       task.FinalizingPhase
	crossVolume bool
	writePart   bool
	writeTarget bool
	autoResume  bool
}

func TestBootstrap_BTFinalizingCrashRecoveryStartsSeedingSession(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []btFinalizingRecoveryCase{
		{
			name:       "PhaseNone_WithPart_AutoResumeTrue",
			phase:      task.FinalizingPhaseNone,
			writePart:  true,
			autoResume: true,
		},
		{
			name:        "PhaseCopying_WithPart_CrossVol_AutoResumeTrue",
			phase:       task.FinalizingPhaseCopying,
			crossVolume: true,
			writePart:   true,
			autoResume:  true,
		},
		{
			name:        "PhaseCopying_AlreadyRenamed_NoPart_AutoResumeTrue",
			phase:       task.FinalizingPhaseCopying,
			writeTarget: true,
			autoResume:  true,
		},
		{
			name:        "PhaseCommitted_LeftoverPart_CrossVol_AutoResumeTrue",
			phase:       task.FinalizingPhaseCommitted,
			crossVolume: true,
			writePart:   true,
			writeTarget: true,
			autoResume:  true,
		},
		{
			name:        "PhaseCommitted_LeftoverPart_AutoResumeFalse",
			phase:       task.FinalizingPhaseCommitted,
			crossVolume: true,
			writePart:   true,
			writeTarget: true,
			autoResume:  false,
		},
		{
			name:       "PhaseNone_WithPart_AutoResumeFalse",
			phase:      task.FinalizingPhaseNone,
			writePart:  true,
			autoResume: false,
		},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runBTFinalizingRecoveryCase(t, task.TaskID(4001+i), tc)
		})
	}
}

func seedBTFinalizingCrashFixture(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	fs *sim.SimScopedFS,
	now time.Time,
	id task.TaskID,
	tempDir, targetDir pathalg.LocalDir,
	rel, partRel pathalg.LocalRootedDest,
	payload []byte,
	tc btFinalizingRecoveryCase,
) task.GID {
	t.Helper()
	if tc.crossVolume {
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
	}
	_ = fs.EnsureRoot(tempDir, 0o755)
	_ = fs.EnsureRoot(targetDir, 0o755)
	if tc.writePart {
		writeDurableFile(t, fs, tempDir, partRel, payload)
	}
	if tc.writeTarget {
		writeDurableFile(t, fs, targetDir, rel, payload)
	}
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		t.Fatalf("GIDFromTaskID: %v", err)
	}
	tk := &task.Task{
		ID:              id,
		GID:             gid,
		Protocol:        task.ProtocolBitTorrent,
		State:           task.StateFinalizing,
		FinalizingPhase: tc.phase,
		QueueOrder:      1,
		Name:            "ubuntu.iso",
		URIs:            []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"},
		TempDir:         algebraic.Some(tempDir),
		TargetDir:       targetDir,
		Files: []task.TaskFile{{
			Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true,
		}},
		Progress:  task.TaskProgress{TotalLength: int64(len(payload)), CompletedLength: int64(len(payload))},
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	return gid
}

func verifyRecoveredBTSeedingSession(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	btEng *controlledEngine,
	fs *sim.SimScopedFS,
	clk *sim.SynctestClock,
	gid task.GID,
	tempDir, targetDir pathalg.LocalDir,
	rel, partRel pathalg.LocalRootedDest,
	payload []byte,
) {
	t.Helper()
	seeding := waitTaskState(t, sched, clk, gid, task.StateSeeding)
	if seeding.CompletedAt.IsNone() || seeding.FinalizingPhase != task.FinalizingPhaseNone {
		t.Fatalf("recovered seeding task = (completedAt=%v, phase=%q)", seeding.CompletedAt, seeding.FinalizingPhase)
	}
	synctest.Wait()

	sess := btEng.sessionFor(gid)
	if sess == nil {
		t.Fatal("recovered BT seeding task is a zombie: no ProtocolSession was started")
	}
	if sess.task.State != task.StateSeeding {
		t.Fatalf("started BT session saw state %s, want seeding", sess.task.State)
	}
	if peers, pErr := sched.GetPeers(ctx, gid); pErr != nil || len(peers) != 1 {
		t.Fatalf("GetPeers on recovered BT seeding task = (%v, %v), want 1 live peer", peers, pErr)
	}
	assertFileExists(t, fs, tempDir, partRel, false)
	if actual := readFileMust(t, fs, targetDir, rel); !bytes.Equal(actual, payload) {
		t.Fatalf("finalized BT file content mismatch")
	}

	sess.release()
	waitTaskState(t, sched, clk, gid, task.StateCompleted)
}

func runBTFinalizingRecoveryCase(t *testing.T, id task.TaskID, tc btFinalizingRecoveryCase) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/bt-tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/bt-out", pathalg.LocalPathFlavorPOSIX)
		payload := []byte("bt-finalizing-recovery-seeding-payload-bytes")
		rel := mustDest(t, "ubuntu.iso", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		gid := seedBTFinalizingCrashFixture(t, ctx, repo, fs, clk.Now(), id, tempDir, targetDir, rel, partRel, payload, tc)

		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.holdStart = true
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(401),
			Engines:               []ports.ProtocolEngine{btEng},
			DefaultTargetDir:      targetDir,
			AutoResumeOnBootstrap: algebraic.Some(tc.autoResume),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		if !tc.autoResume {
			paused := waitTaskState(t, sched, clk, gid, task.StatePaused)
			if paused.CompletedAt.IsNone() || paused.FinalizingPhase != task.FinalizingPhaseNone {
				t.Fatalf("AutoResume=false recovered task = (state=%s, completedAt=%v, phase=%q)",
					paused.State, paused.CompletedAt, paused.FinalizingPhase)
			}
			if btEng.sessionFor(gid) != nil {
				t.Fatal("AutoResume=false must not launch BT seeding session during bootstrap")
			}
			if err := sched.Unpause(ctx, gid); err != nil {
				t.Fatalf("Unpause after paused recovery: %v", err)
			}
		}
		verifyRecoveredBTSeedingSession(t, ctx, sched, btEng, fs, clk, gid, tempDir, targetDir, rel, partRel, payload)
	})
}

type gatingErrorEngine struct {
	mu                 sync.Mutex
	openSinks          atomic.Int32
	maxConcurrentSinks atomic.Int32
	startCount         atomic.Int32
	blockFirstStart    bool
	firstStartEntered  chan struct{}
	firstStartRelease  chan struct{}
	firstCancelGate    chan struct{}
	firstSession       *gatingErrorSession
	firstCB            ports.SessionCallbacks
}

func (e *gatingErrorEngine) Protocol() task.Protocol { return task.ProtocolHTTP }
func (e *gatingErrorEngine) CanHandle(_ string) bool { return true }

func (e *gatingErrorEngine) Start(
	ctx context.Context,
	_ *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	n := e.startCount.Add(1)
	if n == 1 {
		e.mu.Lock()
		e.firstCB = cb
		e.mu.Unlock()
		if e.blockFirstStart {
			close(e.firstStartEntered)
			<-e.firstStartRelease
		}
	}

	cur := e.openSinks.Add(1)
	for {
		prev := e.maxConcurrentSinks.Load()
		if cur <= prev || e.maxConcurrentSinks.CompareAndSwap(prev, cur) {
			break
		}
	}

	sess := &gatingErrorSession{
		eng:        e,
		cb:         cb,
		isFirst:    n == 1,
		cancelGate: e.firstCancelGate,
	}
	if n == 1 {
		e.mu.Lock()
		e.firstSession = sess
		e.mu.Unlock()
	}
	if !e.blockFirstStart || n > 1 {
		_ = cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
			Name:         "err-serialize.bin",
			TotalLength:  65536,
			AcceptRanges: true,
		})
	}
	return sess, nil
}

type gatingErrorSession struct {
	eng        *gatingErrorEngine
	cb         ports.SessionCallbacks
	isFirst    bool
	cancelGate chan struct{}
	paused     atomic.Bool
	canceled   atomic.Bool
	closedOnce sync.Once
}

func (s *gatingErrorSession) Pause(_ context.Context) error {
	s.paused.Store(true)
	s.closedOnce.Do(func() { s.eng.openSinks.Add(-1) })
	return nil
}

func (s *gatingErrorSession) Cancel(ctx context.Context) error {
	s.canceled.Store(true)
	if s.isFirst && s.cancelGate != nil {
		select {
		case <-s.cancelGate:
		case <-ctx.Done():
		}
	}
	s.closedOnce.Do(func() { s.eng.openSinks.Add(-1) })
	return nil
}

func (s *gatingErrorSession) UpdateOptions(_ ports.SessionUpdate) error { return nil }
func (s *gatingErrorSession) Snapshot() task.TaskProgress               { return task.TaskProgress{} }
func (s *gatingErrorSession) Peers() []ports.PeerInfo                   { return nil }

func TestScheduler_StateErrorImmediateUnpauseSerializesStoppingSession(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		eng := &gatingErrorEngine{
			firstCancelGate: make(chan struct{}),
		}
		sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/err-serialize.bin"}})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		waitTaskState(t, sched, clk, added.GID, task.StateActive)
		synctest.Wait()

		eng.mu.Lock()
		cb1 := eng.firstCB
		eng.mu.Unlock()
		cb1.OnError(3, errors.New("simulated fatal network error"))
		waitTaskState(t, sched, clk, added.GID, task.StateError)

		if err := sched.Unpause(ctx, added.GID); err != nil {
			t.Fatalf("Unpause from StateError: %v", err)
		}
		synctest.Wait()

		if got := eng.startCount.Load(); got != 1 {
			t.Fatalf("gen 2 started concurrently while gen 1 was still stopping: startCount=%d, want 1", got)
		}
		if maxOpen := eng.maxConcurrentSinks.Load(); maxOpen != 1 {
			t.Fatalf("maxConcurrentSinks = %d, want 1", maxOpen)
		}

		close(eng.firstCancelGate)
		waitTaskState(t, sched, clk, added.GID, task.StateActive)
		synctest.Wait()

		if got := eng.startCount.Load(); got != 2 {
			t.Fatalf("startCount after gen 1 stopped = %d, want 2", got)
		}
		if maxOpen := eng.maxConcurrentSinks.Load(); maxOpen != 1 {
			t.Fatalf("maxConcurrentSinks across StateError+Unpause = %d, want 1", maxOpen)
		}
	})
}

func TestScheduler_StateErrorDuringInFlightStartImmediateUnpauseSerializes(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		eng := &gatingErrorEngine{
			blockFirstStart:   true,
			firstStartEntered: make(chan struct{}),
			firstStartRelease: make(chan struct{}),
			firstCancelGate:   make(chan struct{}),
		}
		sched := newRecoveryScheduler(t, repo, fs, clk, targetDir, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/err-start.bin"}})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		<-eng.firstStartEntered

		eng.mu.Lock()
		cb1 := eng.firstCB
		eng.mu.Unlock()
		cb1.OnError(3, errors.New("early error during Start"))
		waitTaskState(t, sched, clk, added.GID, task.StateError)

		if err := sched.Unpause(ctx, added.GID); err != nil {
			t.Fatalf("Unpause from StateError: %v", err)
		}
		synctest.Wait()

		if got := eng.startCount.Load(); got != 1 {
			t.Fatalf("gen 2 started while gen 1 Start was still in flight: startCount=%d, want 1", got)
		}

		close(eng.firstStartRelease)
		synctest.Wait()
		if got := eng.startCount.Load(); got != 1 {
			t.Fatalf("gen 2 started while orphaned gen 1 was still canceling: startCount=%d, want 1", got)
		}

		close(eng.firstCancelGate)
		waitTaskState(t, sched, clk, added.GID, task.StateActive)
		synctest.Wait()

		eng.mu.Lock()
		sess1 := eng.firstSession
		eng.mu.Unlock()
		if sess1 == nil || !sess1.canceled.Load() || sess1.paused.Load() {
			t.Fatalf("orphaned gen 1 after StateError must be force-canceled (not paused): sess=%v", sess1)
		}
		if got := eng.startCount.Load(); got != 2 || eng.maxConcurrentSinks.Load() != 1 {
			t.Fatalf("startCount=%d maxConcurrentSinks=%d, want (2, 1)", got, eng.maxConcurrentSinks.Load())
		}
	})
}

func resolveManualMeta(t *testing.T, sess *manualCallbackSession, name string) {
	t.Helper()
	err := sess.cb.OnMetadataResolved(context.Background(), ports.ResolvedMetadata{
		Name:         name,
		TotalLength:  3,
		Files:        []task.TaskFile{{Index: 1, RelPath: mustDest(t, name, pathalg.LocalPathFlavorPOSIX), Length: 3, Selected: true}},
		AcceptRanges: true,
	})
	if err != nil {
		t.Fatalf("OnMetadataResolved(%s): %v", name, err)
	}
}

func assertShutdownWaitsForGate(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, releaseGate chan struct{}) {
	t.Helper()
	shutDone := make(chan error, 1)
	runErr := conc.RunWait(ctx, func(nctx context.Context, n *conc.Nursery) error {
		if err := n.Go(func(sctx context.Context) error {
			shutDone <- sched.Shutdown(sctx)
			return nil
		}); err != nil {
			return err
		}
		synctest.Wait()
		select {
		case err := <-shutDone:
			t.Fatalf("Shutdown returned prematurely while Task D finalizer was still running (inFlightFinalizers underflowed!): %v", err)
		default:
		}
		close(releaseGate)
		return nil
	})
	if runErr != nil {
		t.Fatalf("RunWait: %v", runErr)
	}
	if err := <-shutDone; err != nil {
		t.Fatalf("sched.Shutdown: %v", err)
	}
}

func TestScheduler_FinalizeResolveOptionFailureDoesNotUnderflowInFlightFinalizers(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 5, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		baseRepo := sim.NewSimTaskRepo()
		defer func() { _ = baseRepo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		writeDurableFile(t, fs, targetDir, mustDest(t, "taskC.bin.part", pathalg.LocalPathFlavorPOSIX), []byte("ccc"))
		writeDurableFile(t, fs, targetDir, mustDest(t, "taskD.bin.part", pathalg.LocalPathFlavorPOSIX), []byte("ddd"))

		gateRepo := &ctxGatingPhaseRepo{
			SimTaskRepo: baseRepo,
			enteredCh:   make(chan struct{}),
			releaseCh:   make(chan struct{}),
		}
		var taskCResolveCalls atomic.Int32
		eng := newManualCallbackEngine(task.ProtocolHTTP)
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             gateRepo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(602),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: targetDir,
			StaticLayers: scheduler.StaticLayers{
				DomainResolver: func(uris []string) option.TaskOptionLayer {
					if len(uris) > 0 && uris[0] == "https://example.com/taskC.bin" && taskCResolveCalls.Add(1) >= 5 {
						return option.TaskOptionLayer{Split: algebraic.Some(-1)}
					}
					return option.TaskOptionLayer{}
				},
			},
		})

		taskD, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/taskD.bin"}})
		if err != nil {
			t.Fatalf("AddURI D: %v", err)
		}
		gateRepo.mu.Lock()
		gateRepo.gateTaskID = algebraic.Some(taskD.ID)
		gateRepo.mu.Unlock()
		taskC, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/taskC.bin"}})
		if err != nil {
			t.Fatalf("AddURI C: %v", err)
		}

		sessD := eng.waitSession(t, taskD.GID)
		sessC := eng.waitSession(t, taskC.GID)
		resolveManualMeta(t, sessD, "taskD.bin")
		resolveManualMeta(t, sessC, "taskC.bin")

		sessD.cb.OnCompleted()
		<-gateRepo.enteredCh

		sessC.cb.OnCompleted()
		waitTaskState(t, sched, clk, taskC.GID, task.StateError)

		assertShutdownWaitsForGate(t, ctx, sched, gateRepo.releaseCh)
		finalD, err := baseRepo.GetTask(ctx, taskD.ID)
		if err != nil || finalD.State != task.StateCompleted {
			t.Fatalf("Task D after graceful Shutdown = (%v, %v), want completed", finalD, err)
		}
	})
}

func TestScheduler_TryScheduleNextTransientDBErrorRetriesAutomatically(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("PendingHTTPDownloadRecoversViaFlushTimer", testTryScheduleNextRetriesPendingHTTP)
	t.Run("PendingBTResumeSeedingRecoversViaFlushTimer", testTryScheduleNextRetriesPendingBTSeeding)
}

func testTryScheduleNextRetriesPendingHTTP(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 8, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(801),
			Engines:               []ports.ProtocolEngine{eng},
			DefaultTargetDir:      targetDir,
			ProgressFlushInterval: 100 * time.Millisecond,
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		var remainingFails atomic.Int32
		remainingFails.Store(2)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask && remainingFails.Add(-1) >= 0 {
				return errors.New("transient sqlite busy")
			}
			return nil
		})

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"https://example.com/retry-http.bin"},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		if added.State != task.StatePending {
			t.Fatalf("initial state after transient schedule DB failure = %s, want pending", added.State)
		}
		waitTaskState(t, sched, clk, added.GID, task.StateCompleted)
	})
}

func testTryScheduleNextRetriesPendingBTSeeding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 8, 1, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		rel := mustDest(t, "seed-retry.iso", pathalg.LocalPathFlavorPOSIX)
		writeDurableFile(t, fs, targetDir, rel, []byte("seed-retry-data"))

		gid, _ := task.GIDFromTaskID(8801)
		btTask := &task.Task{
			ID:          8801,
			GID:         gid,
			Protocol:    task.ProtocolBitTorrent,
			State:       task.StatePaused,
			QueueOrder:  1,
			Name:        "seed-retry.iso",
			URIs:        []string{"magnet:?xt=urn:btih:dddddddddddddddddddddddddddddddddddddddd"},
			TargetDir:   targetDir,
			Files:       []task.TaskFile{{Index: 1, RelPath: rel, Length: 15, CompletedLength: 15, Selected: true}},
			CreatedAt:   clk.Now().Add(-time.Hour),
			UpdatedAt:   clk.Now(),
			CompletedAt: algebraic.Some(clk.Now().Add(-time.Minute)),
		}
		if err := repo.CreateTask(ctx, btTask); err != nil {
			t.Fatalf("CreateTask: %v", err)
		}

		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.holdStart = true
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(802),
			Engines:               []ports.ProtocolEngine{btEng},
			DefaultTargetDir:      targetDir,
			ProgressFlushInterval: 100 * time.Millisecond,
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		failUpdateTimesWhen(repo, 1, errors.New("transient db error during ResumeSeeding schedule"), func(tk *task.Task) bool {
			return tk.State == task.StateSeeding
		})

		if err := sched.Unpause(ctx, gid); err != nil {
			t.Fatalf("Unpause: %v", err)
		}
		if cur, err := sched.GetTask(ctx, gid); err != nil || cur.State != task.StatePending {
			t.Fatalf("state right after failed ResumeSeeding schedule = (%v, %v), want pending", cur, err)
		}
		waitTaskState(t, sched, clk, gid, task.StateSeeding)
		synctest.Wait()
		if btEng.sessionFor(gid) == nil {
			t.Fatal("expected live BT seeding session after automatic schedule retry")
		}
	})
}

func TestBootstrap_BTFinalizingSeedingRetrySurvivesInterveningTryScheduleNext(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 9, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/bt-retry-tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/bt-retry-out", pathalg.LocalPathFlavorPOSIX)
		payload := []byte("bt-seeding-retry-survives-tryScheduleNext")
		rel := mustDest(t, "retry-seed.iso", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		btGID := seedBTFinalizingCrashFixture(t, ctx, repo, fs, clk.Now(), 8901, tempDir, targetDir, rel, partRel, payload, btFinalizingRecoveryCase{
			phase:      task.FinalizingPhaseNone,
			writePart:  true,
			autoResume: true,
		})

		httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.holdStart = true

		failUpdateTimesWhen(repo, 1, errors.New("transient db error during reconcileRecoveredSeeding"), func(tk *task.Task) bool {
			return tk.GID.Equal(btGID) && tk.State == task.StatePending && tk.CompletedAt.IsSome()
		})

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(891),
			Engines:               []ports.ProtocolEngine{httpEng, btEng},
			DefaultTargetDir:      targetDir,
			ProgressFlushInterval: 100 * time.Millisecond,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		synctest.Wait()

		if cur, err := sched.GetTask(ctx, btGID); err != nil || cur.State != task.StateSeeding {
			t.Fatalf("BT state right after transient reconcileRecoveredSeeding failure = (%v, %v), want seeding", cur, err)
		}
		if btEng.sessionFor(btGID) != nil {
			t.Fatal("expected nil BT session before flush-timer retry fires")
		}

		other, err := sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/intervening.bin"}})
		if err != nil {
			t.Fatalf("AddURI intervening HTTP task: %v", err)
		}
		synctest.Wait()
		if gotOther, oErr := sched.GetTask(ctx, other.GID); oErr != nil || gotOther.State != task.StateCompleted {
			t.Fatalf("intervening HTTP task = (%v, %v), want completed before flush tick", gotOther, oErr)
		}
		if btEng.sessionFor(btGID) != nil {
			t.Fatal("expected BT session to still await flush timer after intervening HTTP task")
		}

		if err := clk.Sleep(ctx, 150*time.Millisecond); err != nil {
			t.Fatalf("clk.Sleep: %v", err)
		}
		synctest.Wait()

		verifyRecoveredBTSeedingSession(t, ctx, sched, btEng, fs, clk, btGID, tempDir, targetDir, rel, partRel, payload)
	})
}

func seedActiveHTTPTask(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	now time.Time,
	id task.TaskID,
	order int64,
	targetDir pathalg.LocalDir,
	name string,
) task.GID {
	t.Helper()
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		t.Fatalf("GIDFromTaskID(%d): %v", id, err)
	}
	tk := &task.Task{
		ID:         id,
		GID:        gid,
		Protocol:   task.ProtocolHTTP,
		State:      task.StateActive,
		QueueOrder: order,
		Name:       name,
		URIs:       []string{"https://example.com/" + name},
		TargetDir:  targetDir,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatalf("CreateTask(%s): %v", name, err)
	}
	return gid
}

func TestBootstrap_RetryAfterTransientDBErrorReconcilesAllRemainingTasks(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("MidLoopReconcileEntryTransientError", testBootstrapRetryMidLoopReconcileEntry)
	t.Run("ReconcileRecoveredSeedingTransientError", testBootstrapRetryReconcileRecoveredSeeding)
}

func testBootstrapRetryMidLoopReconcileEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		gid1 := seedActiveHTTPTask(t, ctx, repo, clk.Now(), 9101, 1, targetDir, "boot1.bin")
		gid2 := seedActiveHTTPTask(t, ctx, repo, clk.Now(), 9102, 2, targetDir, "boot2.bin")
		gid3 := seedActiveHTTPTask(t, ctx, repo, clk.Now(), 9103, 3, targetDir, "boot3.bin")

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(911),
			Engines:               []ports.ProtocolEngine{eng},
			DefaultTargetDir:      targetDir,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		failUpdateTimesWhen(repo, 1, errors.New("transient sqlite busy during bootstrap"), func(tk *task.Task) bool {
			return tk.GID.Equal(gid2)
		})

		if err := sched.Bootstrap(ctx); err == nil {
			t.Fatal("first Bootstrap unexpectedly succeeded despite injected transient DB error")
		}
		if cur2, err := sched.GetTask(ctx, gid2); err != nil || cur2.State != task.StateActive {
			t.Fatalf("gid2 before retry = (%v, %v), want unreconciled active", cur2, err)
		}
		if cur3, err := sched.GetTask(ctx, gid3); err != nil || cur3.State != task.StateActive {
			t.Fatalf("gid3 before retry = (%v, %v), want unreconciled active", cur3, err)
		}

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("second Bootstrap retry failed: %v", err)
		}
		waitTaskState(t, sched, clk, gid1, task.StateCompleted)
		waitTaskState(t, sched, clk, gid2, task.StateCompleted)
		waitTaskState(t, sched, clk, gid3, task.StateCompleted)
	})
}

func testBootstrapRetryReconcileRecoveredSeeding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 14, 1, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/bt-boot-tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/bt-boot-out", pathalg.LocalPathFlavorPOSIX)
		payload := []byte("bt-bootstrap-retry-reconcile-recovered-seeding")
		rel := mustDest(t, "retry-boot.iso", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		btGID := seedBTFinalizingCrashFixture(t, ctx, repo, fs, clk.Now(), 9201, tempDir, targetDir, rel, partRel, payload, btFinalizingRecoveryCase{
			phase:       task.FinalizingPhaseCommitted,
			crossVolume: true,
			writePart:   true,
			writeTarget: true,
			autoResume:  true,
		})
		httpGID := seedActiveHTTPTask(t, ctx, repo, clk.Now(), 9202, 2, targetDir, "after-bt.bin")

		httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.holdStart = true
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(921),
			Engines:               []ports.ProtocolEngine{httpEng, btEng},
			DefaultTargetDir:      targetDir,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		failUpdateTimesWhen(repo, 1, errors.New("transient sqlite busy in reconcileRecoveredSeeding"), func(tk *task.Task) bool {
			return tk.GID.Equal(btGID) && tk.State == task.StatePending
		})

		if err := sched.Bootstrap(ctx); err == nil {
			t.Fatal("first Bootstrap unexpectedly succeeded despite reconcileRecoveredSeeding DB failure")
		}
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("second Bootstrap retry failed: %v", err)
		}
		waitTaskState(t, sched, clk, httpGID, task.StateCompleted)
		verifyRecoveredBTSeedingSession(t, ctx, sched, btEng, fs, clk, btGID, tempDir, targetDir, rel, partRel, payload)
	})
}

func TestScheduler_CleanShutdownRecordsGenuineFinalizerError(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		baseRepo := sim.NewSimTaskRepo()
		defer func() { _ = baseRepo.Close() }()

		tempDir := mustDir(t, "/ssd/tmp2", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/out2", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		enteredCh := make(chan struct{})
		releaseCh := make(chan struct{})
		var gated atomic.Bool
		fs.SetFaultHook(func(op sim.FSOp, dir pathalg.LocalDir, _ pathalg.LocalRootedDest) error {
			if op == sim.FSOpOpenWriteNew && dir.Equal(targetDir) && gated.CompareAndSwap(false, true) {
				close(enteredCh)
				<-releaseCh
				return ports.ErrInsufficientSpace
			}
			return nil
		})
		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.setPayload("https://example.com/enospc.bin", []byte("genuine-finalizer-error-during-clean-shutdown"))

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             baseRepo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(951),
			Engines:          []ports.ProtocolEngine{eng},
			DefaultTargetDir: targetDir,
			DefaultTempDir:   algebraic.Some(tempDir),
		})

		added, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"https://example.com/enospc.bin"},
		})
		if err != nil {
			t.Fatalf("AddURI: %v", err)
		}
		<-enteredCh

		pauseErrCh := make(chan error, 1)
		shutErrCh := make(chan error, 1)
		runErr := conc.RunWait(ctx, func(nctx context.Context, n *conc.Nursery) error {
			if err := n.Go(func(pctx context.Context) error {
				pauseErrCh <- sched.Pause(pctx, added.GID, false)
				return nil
			}); err != nil {
				return err
			}
			synctest.Wait()
			if err := n.Go(func(sctx context.Context) error {
				shutErrCh <- sched.Shutdown(sctx)
				return nil
			}); err != nil {
				return err
			}
			synctest.Wait()
			close(releaseCh)
			return nil
		})
		if runErr != nil {
			t.Fatalf("RunWait: %v", runErr)
		}
		if pErr := <-pauseErrCh; !errors.Is(pErr, scheduler.ErrSchedulerClosed) {
			t.Fatalf("deferred Pause error = %v, want ErrSchedulerClosed", pErr)
		}
		if sErr := <-shutErrCh; sErr != nil {
			t.Fatalf("clean Shutdown returned unexpected error: %v", sErr)
		}

		persisted, err := baseRepo.GetTask(ctx, added.ID)
		if err != nil {
			t.Fatalf("GetTask after clean Shutdown: %v", err)
		}
		if persisted.State != task.StateError || persisted.FinalizingPhase != task.FinalizingPhaseNone {
			t.Fatalf("after genuine finalizer error during clean Shutdown repo state = (%s, %s), want (error, none)",
				persisted.State, persisted.FinalizingPhase)
		}
		if persisted.ErrorCode != 9 {
			t.Fatalf("persisted ErrorCode = %d, want 9 (insufficient space)", persisted.ErrorCode)
		}
	})
}
