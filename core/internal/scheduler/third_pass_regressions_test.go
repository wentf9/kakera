package scheduler_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

func countEngineStartsForGID(eng *controlledEngine, gid task.GID) int {
	eng.mu.Lock()
	defer eng.mu.Unlock()
	n := 0
	for _, g := range eng.startedOrder {
		if g.Equal(gid) {
			n++
		}
	}
	return n
}

func seedBTSeedingTask(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	fs *sim.SimScopedFS,
	now time.Time,
	id task.TaskID,
	order int64,
	targetDir pathalg.LocalDir,
	name string,
	payload []byte,
) task.GID {
	t.Helper()
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		t.Fatalf("GIDFromTaskID(%d): %v", id, err)
	}
	rel := mustDest(t, name, pathalg.LocalPathFlavorPOSIX)
	writeDurableFile(t, fs, targetDir, rel, payload)
	tk := &task.Task{
		ID:          id,
		GID:         gid,
		Protocol:    task.ProtocolBitTorrent,
		State:       task.StateSeeding,
		QueueOrder:  order,
		Name:        name,
		URIs:        []string{"magnet:?xt=urn:btih:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"},
		TargetDir:   targetDir,
		Files:       []task.TaskFile{{Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true}},
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now,
		CompletedAt: algebraic.Some(now.Add(-time.Minute)),
	}
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatalf("CreateTask(%s): %v", name, err)
	}
	return gid
}

func TestScheduler_DirectNewUnreadStreamShutdownDeadlineFastAborts(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		stream, err := events.NewOperationStream(events.OperationStreamConfig{Buffer: 2})
		if err != nil {
			t.Fatalf("NewOperationStream: %v", err)
		}
		defer stream.Close()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(3101),
			Engines:          []ports.ProtocolEngine{eng},
			Stream:           stream,
			DefaultTargetDir: targetDir,
		})

		completeSequentialTasks(t, ctx, sched, clk, 5)
		synctest.Wait()

		if st := stream.Stats(); stream.HasReader() || st.NextCalls != 0 || st.BufferedStateEvents != 2 {
			t.Fatalf("unread direct stream stats = %+v (hasReader=%v), want NextCalls=0 Buffered=2", st, stream.HasReader())
		}

		shutStart := clk.Now()
		shutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := sched.Shutdown(shutCtx); err != nil {
			t.Fatalf("Shutdown(deadline) with unread stream failed: %v", err)
		}
		if elapsed := clk.Since(shutStart); elapsed != 0 {
			t.Fatalf("Shutdown(deadline) burned %v on unread stream, want 0ms fast-abort", elapsed)
		}
		if shutCtx.Err() != nil {
			t.Fatalf("Shutdown exhausted caller deadline context: %v", shutCtx.Err())
		}
	})
}

func TestScheduler_ShutdownDeadlinePropagatesStreamPumpTimeout(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 21, 1, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		stream, err := events.NewOperationStream(events.OperationStreamConfig{Buffer: 2})
		if err != nil {
			t.Fatalf("NewOperationStream: %v", err)
		}
		defer stream.Close()

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(3102),
			Engines:          []ports.ProtocolEngine{eng},
			Stream:           stream,
			DefaultTargetDir: targetDir,
		})

		completeSequentialTasks(t, ctx, sched, clk, 1)
		if _, ok, nextErr := stream.Next(ctx); nextErr != nil || !ok {
			t.Fatalf("stream.Next = (%v, %v), want event", ok, nextErr)
		}
		completeSequentialTasks(t, ctx, sched, clk, 4)
		synctest.Wait()

		shutStart := clk.Now()
		shutCtx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
		defer cancel()
		err = sched.Shutdown(shutCtx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown(350ms) with stalled active consumer = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := clk.Since(shutStart); elapsed != 350*time.Millisecond {
			t.Fatalf("Shutdown elapsed = %v, want 350ms", elapsed)
		}
	})
}

func TestBootstrap_RetryDoesNotClobberLiveTaskAfterPauseUnpause(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 22, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		gid1 := seedActiveHTTPTask(t, ctx, repo, clk.Now(), 9301, 1, targetDir, "live-t1.bin")
		gid2 := seedActiveHTTPTask(t, ctx, repo, clk.Now(), 9302, 2, targetDir, "live-t2.bin")

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		eng.holdStart = true
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(3201),
			Engines:               []ports.ProtocolEngine{eng},
			DefaultTargetDir:      targetDir,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		failUpdateTimesWhen(repo, 1, errors.New("transient sqlite busy on gid2"), func(tk *task.Task) bool {
			return tk.GID.Equal(gid2)
		})
		if err := sched.Bootstrap(ctx); err == nil {
			t.Fatal("Bootstrap #1 unexpectedly succeeded")
		}

		if err := sched.Pause(ctx, gid2, false); err != nil {
			t.Fatalf("Pause(gid2): %v", err)
		}
		if err := sched.Unpause(ctx, gid2); err != nil {
			t.Fatalf("Unpause(gid2): %v", err)
		}
		waitTaskState(t, sched, clk, gid2, task.StateActive)
		synctest.Wait()
		origSess2 := eng.sessionFor(gid2)
		if origSess2 == nil || countEngineStartsForGID(eng, gid2) != 1 {
			t.Fatalf("expected 1 live session for gid2 before retry, got sess=%v starts=%d",
				origSess2, countEngineStartsForGID(eng, gid2))
		}

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap #2 retry failed: %v", err)
		}
		synctest.Wait()
		if got := countEngineStartsForGID(eng, gid2); got != 1 {
			t.Fatalf("Bootstrap #2 launched duplicate session for live gid2: startCount=%d, want 1", got)
		}
		if eng.sessionFor(gid2) != origSess2 {
			t.Fatal("Bootstrap #2 replaced gid2's live session handle")
		}

		origSess2.release()
		waitTaskState(t, sched, clk, gid2, task.StateCompleted)
		if s1 := eng.sessionFor(gid1); s1 != nil {
			s1.release()
		}
		waitTaskState(t, sched, clk, gid1, task.StateCompleted)
	})
}

func installSeedingRetryFaultHook(repo *sim.SimTaskRepo) {
	var failHTTP2 atomic.Bool
	failHTTP2.Store(true)
	var bt1Committed atomic.Bool
	var postCommitUpdates atomic.Int32
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpUpdateFinalizingPhase {
			bt1Committed.Store(true)
			return nil
		}
		if !bt1Committed.Load() && op == sim.RepoOpUpdateTask && failHTTP2.Swap(false) {
			return errors.New("transient db busy on http2 during Bootstrap #1")
		}
		if bt1Committed.Load() && op == sim.RepoOpUpdateTask && postCommitUpdates.Add(1) == 2 {
			return errors.New("transient db busy on bt1 reconcileRecoveredSeeding")
		}
		return nil
	})
}

func TestBootstrap_RetryDoesNotClobberLiveSeedingTaskAfterRetrySessionlessSeeding(t *testing.T) {
	defer goleak.VerifyNone(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 22, 1, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/b2-tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/b2-out", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		rel1 := mustDest(t, "bt1.iso", pathalg.LocalPathFlavorPOSIX)
		partRel1, _ := rel1.WithSuffix(".part")
		bt1GID := seedBTFinalizingCrashFixture(t, ctx, repo, fs, clk.Now(), 9401, tempDir, targetDir, rel1, partRel1, []byte("bt-finalizing-task-1"), btFinalizingRecoveryCase{
			phase:      task.FinalizingPhaseNone,
			writePart:  true,
			autoResume: true,
		})
		http2GID := seedActiveHTTPTask(t, ctx, repo, clk.Now(), 9402, 2, targetDir, "mid-fail.bin")
		bt3GID := seedBTSeedingTask(t, ctx, repo, fs, clk.Now(), 9403, 3, targetDir, "bt3.iso", []byte("bt-seeding-task-3"))

		httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.holdStart = true
		installSeedingRetryFaultHook(repo)

		sched := mustNewScheduler(t, scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(3202),
			Engines:               []ports.ProtocolEngine{httpEng, btEng},
			DefaultTargetDir:      targetDir,
			ProgressFlushInterval: 100 * time.Millisecond,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		if err := sched.Bootstrap(ctx); err == nil {
			t.Fatal("Bootstrap #1 unexpectedly succeeded")
		}
		synctest.Wait()

		if err := clk.Sleep(ctx, 150*time.Millisecond); err != nil {
			t.Fatalf("clk.Sleep: %v", err)
		}
		synctest.Wait()

		origBT3Sess := btEng.sessionFor(bt3GID)
		if origBT3Sess == nil || countEngineStartsForGID(btEng, bt3GID) != 1 || countEngineStartsForGID(btEng, bt1GID) != 1 {
			t.Fatalf("expected 1 live session each for bt1/bt3 before retry, got bt3Sess=%v starts=(%d, %d)",
				origBT3Sess, countEngineStartsForGID(btEng, bt1GID), countEngineStartsForGID(btEng, bt3GID))
		}

		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap #2 retry failed: %v", err)
		}
		synctest.Wait()

		if countEngineStartsForGID(btEng, bt3GID) != 1 || btEng.sessionFor(bt3GID) != origBT3Sess {
			t.Fatalf("Bootstrap #2 clobbered live bt3 session: starts=%d sameHandle=%v",
				countEngineStartsForGID(btEng, bt3GID), btEng.sessionFor(bt3GID) == origBT3Sess)
		}
		if countEngineStartsForGID(btEng, bt1GID) != 1 {
			t.Fatalf("Bootstrap #2 launched duplicate seeding session for bt1: starts=%d, want 1", countEngineStartsForGID(btEng, bt1GID))
		}
		waitTaskState(t, sched, clk, http2GID, task.StateCompleted)
	})
}

func seedFinalizingHTTPTask(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	now time.Time,
	id task.TaskID,
	order int64,
	targetDir pathalg.LocalDir,
	name string,
	phase task.FinalizingPhase,
) (task.GID, pathalg.LocalRootedDest) {
	t.Helper()
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		t.Fatalf("GIDFromTaskID(%d): %v", id, err)
	}
	rel := mustDest(t, name, pathalg.LocalPathFlavorPOSIX)
	tk := &task.Task{
		ID:              id,
		GID:             gid,
		Protocol:        task.ProtocolHTTP,
		State:           task.StateFinalizing,
		FinalizingPhase: phase,
		QueueOrder:      order,
		Name:            name,
		URIs:            []string{"https://example.com/" + name},
		TargetDir:       targetDir,
		Files:           []task.TaskFile{{Index: 1, RelPath: rel, Length: 16, CompletedLength: 16, Selected: true}},
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatalf("CreateTask(%s): %v", name, err)
	}
	return gid, rel
}

func TestBootstrap_DeferredControlsOnUnreconciledFinalizingResolveOnRetry(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("CommittedBT_PauseBeforeRetryResolvesToPaused", testDeferredPauseOnUnreconciledCommittedBT)
	t.Run("SyncExitPaths_PauseAndRemoveResolveWithoutHanging", testDeferredControlsOnSyncFinalizingExits)
	t.Run("PhaseCopyingCommittedBT_PauseResolvesToPaused", testDeferredPauseOnPhaseCopyingCommittedBT)
}

func testDeferredPauseOnUnreconciledCommittedBT(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 23, 0, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		tempDir := mustDir(t, "/ssd/def-bt-tmp", pathalg.LocalPathFlavorPOSIX)
		targetDir := mustDir(t, "/hdd/def-bt-out", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(tempDir, 0o755)
		_ = fs.EnsureRoot(targetDir, 0o755)

		httpGID := seedActiveHTTPTask(t, ctx, repo, clk.Now(), 9501, 1, targetDir, "gate-http.bin")
		payload := []byte("bt-committed-deferred-pause")
		rel := mustDest(t, "def-bt.iso", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		btGID := seedBTFinalizingCrashFixture(t, ctx, repo, fs, clk.Now(), 9502, tempDir, targetDir, rel, partRel, payload, btFinalizingRecoveryCase{
			phase:       task.FinalizingPhaseCommitted,
			crossVolume: true,
			writePart:   true,
			writeTarget: true,
			autoResume:  true,
		})
		btTk, _ := repo.GetTaskByGID(ctx, btGID)
		btTk.QueueOrder = 2
		_ = repo.UpdateTask(ctx, btTk)

		httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.holdStart = true
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(3301),
			Engines:               []ports.ProtocolEngine{httpEng, btEng},
			DefaultTargetDir:      targetDir,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		var failOnce atomic.Bool
		failOnce.Store(true)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask && failOnce.Swap(false) {
				return errors.New("transient busy on http task")
			}
			return nil
		})
		if err := sched.Bootstrap(ctx); err == nil {
			t.Fatal("Bootstrap #1 unexpectedly succeeded")
		}

		pauseErrCh := make(chan error, 1)
		runErr := conc.RunWait(ctx, func(nctx context.Context, n *conc.Nursery) error {
			if err := n.Go(func(pctx context.Context) error {
				pauseErrCh <- sched.Pause(pctx, btGID, false)
				return nil
			}); err != nil {
				return err
			}
			synctest.Wait()
			return sched.Bootstrap(nctx)
		})
		if runErr != nil {
			t.Fatalf("Bootstrap #2 retry failed: %v", runErr)
		}
		if pErr := <-pauseErrCh; pErr != nil {
			t.Fatalf("deferred Pause on committed BT task = %v, want nil", pErr)
		}
		if cur, err := sched.GetTask(ctx, btGID); err != nil || cur.State != task.StatePaused {
			t.Fatalf("bt task after deferred Pause = (%v, %v), want paused", cur, err)
		}
		if countEngineStartsForGID(btEng, btGID) != 0 {
			t.Fatalf("deferred Pause must prevent reconcileRecoveredSeeding from launching BT session")
		}
		assertFileExists(t, fs, tempDir, partRel, false)
		waitTaskState(t, sched, clk, httpGID, task.StateCompleted)
	})
}

func queuePauseRemoveAndRetryBootstrap(
	ctx context.Context,
	sched *scheduler.Scheduler,
	gids []task.GID,
) ([]chan error, []chan error, error) {
	pauseErrs := make([]chan error, len(gids))
	removeErrs := make([]chan error, len(gids))
	for i := range gids {
		pauseErrs[i] = make(chan error, 1)
		removeErrs[i] = make(chan error, 1)
	}
	err := conc.RunWait(ctx, func(nctx context.Context, n *conc.Nursery) error {
		for i, gid := range gids {
			if err := n.Go(func(cctx context.Context) error {
				pauseErrs[i] <- sched.Pause(cctx, gid, false)
				return nil
			}); err != nil {
				return err
			}
		}
		synctest.Wait()
		for i, gid := range gids {
			if err := n.Go(func(cctx context.Context) error {
				removeErrs[i] <- sched.Remove(cctx, gid, false)
				return nil
			}); err != nil {
				return err
			}
		}
		synctest.Wait()
		return sched.Bootstrap(nctx)
	})
	return pauseErrs, removeErrs, err
}

func testDeferredControlsOnSyncFinalizingExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 23, 1, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)

		_ = seedActiveHTTPTask(t, ctx, repo, clk.Now(), 9601, 1, targetDir, "gate.bin")
		gidCommitted, relCommitted := seedFinalizingHTTPTask(t, ctx, repo, clk.Now(), 9602, 2, targetDir, "committed.bin", task.FinalizingPhaseCommitted)
		writeDurableFile(t, fs, targetDir, relCommitted, []byte("0123456789abcdef"))
		gidMissingBoth, _ := seedFinalizingHTTPTask(t, ctx, repo, clk.Now(), 9603, 3, targetDir, "missing-both.bin", task.FinalizingPhaseCopying)
		gidMissingPart, _ := seedFinalizingHTTPTask(t, ctx, repo, clk.Now(), 9604, 4, targetDir, "missing-part.bin", task.FinalizingPhaseNone)

		eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(3302),
			Engines:               []ports.ProtocolEngine{eng},
			DefaultTargetDir:      targetDir,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		var failOnce atomic.Bool
		failOnce.Store(true)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask && failOnce.Swap(false) {
				return errors.New("transient busy on order 1")
			}
			return nil
		})
		if err := sched.Bootstrap(ctx); err == nil {
			t.Fatal("Bootstrap #1 unexpectedly succeeded")
		}

		gids := []task.GID{gidCommitted, gidMissingBoth, gidMissingPart}
		pauseErrs, removeErrs, runErr := queuePauseRemoveAndRetryBootstrap(ctx, sched, gids)
		if runErr != nil {
			t.Fatalf("Bootstrap #2 failed: %v", runErr)
		}
		for i, gid := range gids {
			if pErr := <-pauseErrs[i]; !errors.Is(pErr, scheduler.ErrIllegalState) {
				t.Fatalf("gid[%d]=%s deferred Pause = %v, want ErrIllegalState after terminal sync exit", i, gid, pErr)
			}
			if rErr := <-removeErrs[i]; rErr != nil {
				t.Fatalf("gid[%d]=%s deferred Remove = %v, want nil", i, gid, rErr)
			}
			if cur, err := sched.GetTask(ctx, gid); err != nil || cur.State != task.StateRemoved {
				t.Fatalf("gid[%d]=%s final state = (%v, %v), want removed", i, gid, cur, err)
			}
		}
	})
}

func testDeferredPauseOnPhaseCopyingCommittedBT(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, 9, 23, 2, 0, 0, 0, time.UTC))
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		targetDir := mustDir(t, "/dl/copying-bt", pathalg.LocalPathFlavorPOSIX)
		_ = fs.EnsureRoot(targetDir, 0o755)
		_ = seedActiveHTTPTask(t, ctx, repo, clk.Now(), 9701, 1, targetDir, "gate-copy.bin")

		payload := []byte("bt-copying-samevol-renamed")
		rel := mustDest(t, "copy-bt.iso", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		btGID := seedBTFinalizingCrashFixture(t, ctx, repo, fs, clk.Now(), 9702, targetDir, targetDir, rel, partRel, payload, btFinalizingRecoveryCase{
			phase:       task.FinalizingPhaseCopying,
			writeTarget: true,
			autoResume:  true,
		})
		btTk, _ := repo.GetTaskByGID(ctx, btGID)
		btTk.QueueOrder = 2
		_ = repo.UpdateTask(ctx, btTk)

		httpEng := newControlledEngine(task.ProtocolHTTP, fs, clk)
		btEng := newControlledEngine(task.ProtocolBitTorrent, fs, clk)
		btEng.holdStart = true
		sched := mustNewScheduler(t, scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(3303),
			Engines:               []ports.ProtocolEngine{httpEng, btEng},
			DefaultTargetDir:      targetDir,
			AutoResumeOnBootstrap: algebraic.Some(true),
		})
		defer func() { _ = sched.Shutdown(ctx) }()

		var failOnce atomic.Bool
		failOnce.Store(true)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask && failOnce.Swap(false) {
				return errors.New("transient busy on gate task")
			}
			return nil
		})
		if err := sched.Bootstrap(ctx); err == nil {
			t.Fatal("Bootstrap #1 unexpectedly succeeded")
		}

		pauseErrCh := make(chan error, 1)
		runErr := conc.RunWait(ctx, func(nctx context.Context, n *conc.Nursery) error {
			if err := n.Go(func(pctx context.Context) error {
				pauseErrCh <- sched.Pause(pctx, btGID, false)
				return nil
			}); err != nil {
				return err
			}
			synctest.Wait()
			return sched.Bootstrap(nctx)
		})
		if runErr != nil {
			t.Fatalf("Bootstrap #2 failed: %v", runErr)
		}
		if pErr := <-pauseErrCh; pErr != nil {
			t.Fatalf("deferred Pause on PhaseCopying committed BT = %v, want nil", pErr)
		}
		if cur, err := sched.GetTask(ctx, btGID); err != nil || cur.State != task.StatePaused {
			t.Fatalf("bt task state = (%v, %v), want paused", cur, err)
		}
	})
}

func TestScheduler_FinalizingPreBootstrapAndOfflineImportReturnErrNotInterruptible(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("PreBootstrap_PauseCancelRemove", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSynctestClock(time.Date(2026, 9, 24, 0, 0, 0, 0, time.UTC))
			fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
			repo := sim.NewSimTaskRepo()
			defer func() { _ = repo.Close() }()

			targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
			_ = fs.EnsureRoot(targetDir, 0o755)
			gid, _ := seedFinalizingHTTPTask(t, ctx, repo, clk.Now(), 9801, 1, targetDir, "preboot.bin", task.FinalizingPhaseCommitted)

			eng := newControlledEngine(task.ProtocolHTTP, fs, clk)
			sched := mustNewScheduler(t, scheduler.Config{
				Repo:             repo,
				FS:               fs,
				Clock:            clk,
				Entropy:          sim.NewSeededRand(3401),
				Engines:          []ports.ProtocolEngine{eng},
				DefaultTargetDir: targetDir,
			})
			defer func() { _ = sched.Shutdown(ctx) }()

			if err := sched.Pause(ctx, gid, false); !errors.Is(err, scheduler.ErrNotInterruptible) {
				t.Fatalf("pre-Bootstrap Pause(Finalizing) = %v, want ErrNotInterruptible", err)
			}
			if err := sched.Cancel(ctx, gid); !errors.Is(err, scheduler.ErrNotInterruptible) {
				t.Fatalf("pre-Bootstrap Cancel(Finalizing) = %v, want ErrNotInterruptible", err)
			}
			if err := sched.Remove(ctx, gid, true); !errors.Is(err, scheduler.ErrNotInterruptible) {
				t.Fatalf("pre-Bootstrap Remove(Finalizing) = %v, want ErrNotInterruptible", err)
			}
		})
	})

	t.Run("OfflineImport_PauseCancelRemove", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSynctestClock(time.Date(2026, 9, 24, 1, 0, 0, 0, time.UTC))
			fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
			repo := sim.NewSimTaskRepo()
			defer func() { _ = repo.Close() }()

			targetDir := mustDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
			_ = fs.EnsureRoot(targetDir, 0o755)
			gid, _ := seedFinalizingHTTPTask(t, ctx, repo, clk.Now(), 9802, 1, targetDir, "offline.bin", task.FinalizingPhaseCommitted)

			sched := mustNewScheduler(t, scheduler.Config{
				Repo:             repo,
				FS:               fs,
				Clock:            clk,
				Entropy:          sim.NewSeededRand(3402),
				OfflineImport:    true,
				DefaultTargetDir: targetDir,
			})
			defer func() { _ = sched.Shutdown(ctx) }()

			if err := sched.Bootstrap(ctx); err != nil {
				t.Fatalf("OfflineImport Bootstrap: %v", err)
			}
			if err := sched.Pause(ctx, gid, false); !errors.Is(err, scheduler.ErrNotInterruptible) {
				t.Fatalf("OfflineImport Pause(Finalizing) = %v, want ErrNotInterruptible", err)
			}
			if err := sched.Cancel(ctx, gid); !errors.Is(err, scheduler.ErrNotInterruptible) {
				t.Fatalf("OfflineImport Cancel(Finalizing) = %v, want ErrNotInterruptible", err)
			}
			if err := sched.Remove(ctx, gid, true); !errors.Is(err, scheduler.ErrNotInterruptible) {
				t.Fatalf("OfflineImport Remove(Finalizing) = %v, want ErrNotInterruptible", err)
			}
			if err := sched.PauseAll(ctx, false); err != nil {
				t.Fatalf("OfflineImport PauseAll: %v", err)
			}
		})
	})
}
