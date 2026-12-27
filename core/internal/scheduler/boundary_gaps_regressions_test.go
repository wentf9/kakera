package scheduler_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func TestRegression_SharedWorkDirStep0RecoverySkipsClaimedAndActiveParts(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("SkipsClaimedFinalizingSlotAndRecoversOwnAltPart", testBGFIN01SkipsClaimedAndRecoversOwn)
	t.Run("SkipsClaimedFinalizingSlotWhenOwnPartMissing", testBGFIN01SkipsClaimedWhenOwnMissing)
	t.Run("SkipsUnfinishedPausedTaskPartInSharedWorkDir", testBGFIN01SkipsUnfinishedPausedTask)
	t.Run("SkipsCrossTargetDirClaimedPartInSharedWorkDir", testBGFIN01SkipsCrossTargetDirClaimedPart)
	t.Run("DetectsConcurrentActiveTaskCreatedBeforeAltPartScan", testBGFIN01DetectsConcurrentActiveTask)
}

func makeSharedWorkDirFixture(t *testing.T) (
	clk *sim.SynctestClock,
	fs *sim.SimScopedFS,
	repo *sim.SimTaskRepo,
	tempDir, targetDir pathalg.LocalDir,
) {
	t.Helper()
	clk = sim.NewSynctestClock(time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC))
	fs = sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo = sim.NewSimTaskRepo()
	t.Cleanup(func() { _ = repo.Close() })

	tempDir = mustDir(t, "/shared/tmp", pathalg.LocalPathFlavorPOSIX)
	targetDir = mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
	fs.SetVolume(tempDir, "ssd")
	fs.SetVolume(targetDir, "hdd")
	_ = fs.EnsureRoot(tempDir, 0o755)
	_ = fs.EnsureRoot(targetDir, 0o755)
	return clk, fs, repo, tempDir, targetDir
}

func testBGFIN01SkipsClaimedAndRecoversOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)

		origRel := mustDest(t, "beta.bin", pathalg.LocalPathFlavorPOSIX)
		alt1Rel := mustDest(t, "beta (1).bin", pathalg.LocalPathFlavorPOSIX)
		alt2Rel := mustDest(t, "beta (2).bin", pathalg.LocalPathFlavorPOSIX)
		alt1Part, _ := alt1Rel.WithSuffix(".part")
		alt2Part, _ := alt2Rel.WithSuffix(".part")

		p1 := []byte("task-1-claimed-copying-bytes")
		p2 := []byte("task-2-own-renamed-bytes")
		writeDurableFile(t, fs, targetDir, origRel, []byte("pre-existing"))
		writeDurableFile(t, fs, tempDir, alt1Part, p1)
		writeDurableFile(t, fs, tempDir, alt2Part, p2)

		tk1 := makeFinalizerTask(t, 9701, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: alt1Rel, Length: int64(len(p1)), CompletedLength: int64(len(p1)), Selected: true,
		})
		tk1.QueueOrder = 2
		tk1.FinalizingPhase = task.FinalizingPhaseCopying
		tk1.Options.AllowOverwrite = algebraic.Some(false)
		tk1.Options.AutoFileRenaming = algebraic.Some(true)

		tk2 := makeFinalizerTask(t, 9702, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(p2)), CompletedLength: int64(len(p2)), Selected: true,
		})
		tk2.QueueOrder = 1
		tk2.FinalizingPhase = task.FinalizingPhaseNone
		tk2.Options.AllowOverwrite = algebraic.Some(false)
		tk2.Options.AutoFileRenaming = algebraic.Some(true)

		seedRepoTask(t, ctx, repo, tk1)
		seedRepoTask(t, ctx, repo, tk2)

		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 2, newTLATrackedEngine(task.ProtocolHTTP))
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		got1 := waitTaskState(t, sched, clk, tk1.GID, task.StateCompleted)
		got2 := waitTaskState(t, sched, clk, tk2.GID, task.StateCompleted)
		if !got1.Files[0].RelPath.Equal(alt1Rel) || !got2.Files[0].RelPath.Equal(alt2Rel) {
			t.Fatalf("resolved = (%s, %s), want (%s, %s)", got1.Files[0].RelPath, got2.Files[0].RelPath, alt1Rel, alt2Rel)
		}
		if b1 := readFileMust(t, fs, targetDir, alt1Rel); !bytes.Equal(b1, p1) {
			t.Fatalf("task 1 payload mismatch: got %q, want %q", b1, p1)
		}
		if b2 := readFileMust(t, fs, targetDir, alt2Rel); !bytes.Equal(b2, p2) {
			t.Fatalf("task 2 payload mismatch: got %q, want %q", b2, p2)
		}
	})
}

func testBGFIN01SkipsClaimedWhenOwnMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)

		origRel := mustDest(t, "gamma.bin", pathalg.LocalPathFlavorPOSIX)
		alt1Rel := mustDest(t, "gamma (1).bin", pathalg.LocalPathFlavorPOSIX)
		alt1Part, _ := alt1Rel.WithSuffix(".part")
		alt2Rel := mustDest(t, "gamma (2).bin", pathalg.LocalPathFlavorPOSIX)

		p1 := []byte("task-1-live-payload")
		writeDurableFile(t, fs, tempDir, alt1Part, p1)

		tk1 := makeFinalizerTask(t, 9711, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: alt1Rel, Length: int64(len(p1)), CompletedLength: int64(len(p1)), Selected: true,
		})
		tk1.FinalizingPhase = task.FinalizingPhaseCopying

		tk2 := makeFinalizerTask(t, 9712, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: 32, CompletedLength: 32, Selected: true,
		})
		tk2.FinalizingPhase = task.FinalizingPhaseNone
		seedRepoTask(t, ctx, repo, tk1)
		seedRepoTask(t, ctx, repo, tk2)

		fin, err := scheduler.NewFinalizer(fs, repo, clk, ".part")
		if err != nil {
			t.Fatalf("NewFinalizer: %v", err)
		}
		fin.ReserveTaskSlots(tk1)
		defer fin.ReleaseTaskSlots(tk1.ID)

		opts := defaultEffectiveOpts(t)
		opts.AllowOverwrite = false
		opts.AutoFileRenaming = true
		if _, fErr := fin.Finalize(ctx, tk2, opts); fErr == nil {
			t.Fatal("expected tk2 Finalize to fail with missing part, not steal tk1's claimed altPart")
		}
		assertFileExists(t, fs, tempDir, alt1Part, true)
		assertFileExists(t, fs, targetDir, alt2Rel, false)
		if got := readFileMust(t, fs, tempDir, alt1Part); !bytes.Equal(got, p1) {
			t.Fatalf("tk1 .part modified: got %q", got)
		}
	})
}

func testBGFIN01SkipsUnfinishedPausedTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)

		origRel := mustDest(t, "delta.bin", pathalg.LocalPathFlavorPOSIX)
		alt1Rel := mustDest(t, "delta (1).bin", pathalg.LocalPathFlavorPOSIX)
		alt2Rel := mustDest(t, "delta (2).bin", pathalg.LocalPathFlavorPOSIX)
		alt1Part, _ := alt1Rel.WithSuffix(".part")
		alt2Part, _ := alt2Rel.WithSuffix(".part")

		p1 := []byte("paused-task-unfinished-part")
		p2 := []byte("finalizing-task-own-renamed-part")
		writeDurableFile(t, fs, tempDir, alt1Part, p1)
		writeDurableFile(t, fs, tempDir, alt2Part, p2)

		gid1, _ := task.GIDFromTaskID(9721)
		now := clk.Now()
		paused := &task.Task{
			ID:        9721,
			GID:       gid1,
			Protocol:  task.ProtocolHTTP,
			State:     task.StatePaused,
			Name:      "delta (1).bin",
			URIs:      []string{"https://example.com/delta1.bin"},
			TempDir:   algebraic.Some(tempDir),
			TargetDir: targetDir,
			Files: []task.TaskFile{{
				Index: 1, RelPath: alt1Rel, Length: int64(len(p1)), CompletedLength: 5, Selected: true,
			}},
			Options:   option.TaskOptionLayer{TempDir: algebraic.Some(tempDir.Raw())},
			CreatedAt: now,
			UpdatedAt: now,
		}
		tk2 := makeFinalizerTask(t, 9722, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(p2)), CompletedLength: int64(len(p2)), Selected: true,
		})
		tk2.FinalizingPhase = task.FinalizingPhaseNone
		tk2.Options.AllowOverwrite = algebraic.Some(false)
		tk2.Options.AutoFileRenaming = algebraic.Some(true)

		seedRepoTask(t, ctx, repo, paused)
		seedRepoTask(t, ctx, repo, tk2)

		sched, err := scheduler.New(scheduler.Config{
			Repo:             repo,
			FS:               fs,
			Clock:            clk,
			Entropy:          sim.NewSeededRand(9720),
			Engines:          []ports.ProtocolEngine{newTLATrackedEngine(task.ProtocolHTTP)},
			DefaultTargetDir: targetDir,
			DefaultTempDir:   algebraic.Some(tempDir),
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		got2 := waitTaskState(t, sched, clk, tk2.GID, task.StateCompleted)
		if !got2.Files[0].RelPath.Equal(alt2Rel) {
			t.Fatalf("tk2 resolved = %s, want %s", got2.Files[0].RelPath, alt2Rel)
		}
		if b2 := readFileMust(t, fs, targetDir, alt2Rel); !bytes.Equal(b2, p2) {
			t.Fatalf("tk2 payload mismatch: got %q", b2)
		}
		assertFileExists(t, fs, tempDir, alt1Part, true)
		if b1 := readFileMust(t, fs, tempDir, alt1Part); !bytes.Equal(b1, p1) {
			t.Fatalf("paused task .part was stolen/corrupted: got %q", b1)
		}
	})
}

func testBGFIN01SkipsCrossTargetDirClaimedPart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir1 := makeSharedWorkDirFixture(t)
		targetDir2 := mustDir(t, "/hdd/out2", pathalg.LocalPathFlavorPOSIX)
		fs.SetVolume(targetDir2, "hdd")
		_ = fs.EnsureRoot(targetDir2, 0o755)

		origRel := mustDest(t, "epsilon.bin", pathalg.LocalPathFlavorPOSIX)
		alt1Rel := mustDest(t, "epsilon (1).bin", pathalg.LocalPathFlavorPOSIX)
		alt2Rel := mustDest(t, "epsilon (2).bin", pathalg.LocalPathFlavorPOSIX)
		alt1Part, _ := alt1Rel.WithSuffix(".part")
		alt2Part, _ := alt2Rel.WithSuffix(".part")

		p1 := []byte("out1-claimed-part-bytes")
		p2 := []byte("out2-own-renamed-bytes")
		writeDurableFile(t, fs, tempDir, alt1Part, p1)
		writeDurableFile(t, fs, tempDir, alt2Part, p2)

		tk1 := makeFinalizerTask(t, 9731, algebraic.Some(tempDir), targetDir1, task.TaskFile{
			Index: 1, RelPath: alt1Rel, Length: int64(len(p1)), CompletedLength: int64(len(p1)), Selected: true,
		})
		tk2 := makeFinalizerTask(t, 9732, algebraic.Some(tempDir), targetDir2, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(p2)), CompletedLength: int64(len(p2)), Selected: true,
		})
		tk2.FinalizingPhase = task.FinalizingPhaseNone
		seedRepoTask(t, ctx, repo, tk2)

		fin, err := scheduler.NewFinalizer(fs, repo, clk, ".part")
		if err != nil {
			t.Fatalf("NewFinalizer: %v", err)
		}
		fin.ReserveTaskSlots(tk1)
		defer fin.ReleaseTaskSlots(tk1.ID)

		opts := defaultEffectiveOpts(t)
		opts.AllowOverwrite = false
		opts.AutoFileRenaming = true
		res2, err := fin.Finalize(ctx, tk2, opts)
		if err != nil {
			t.Fatalf("Finalize tk2: %v", err)
		}
		if !res2.FinalFiles[0].RelPath.Equal(alt2Rel) {
			t.Fatalf("tk2 resolved = %s, want %s", res2.FinalFiles[0].RelPath, alt2Rel)
		}
		if got := readFileMust(t, fs, targetDir2, alt2Rel); !bytes.Equal(got, p2) {
			t.Fatalf("tk2 payload mismatch: got %q", got)
		}
		assertFileExists(t, fs, tempDir, alt1Part, true)
		if got := readFileMust(t, fs, tempDir, alt1Part); !bytes.Equal(got, p1) {
			t.Fatalf("tk1 cross-targetDir .part stolen: got %q", got)
		}
	})
}

func testBGFIN01DetectsConcurrentActiveTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)

		origRel := mustDest(t, "zeta.bin", pathalg.LocalPathFlavorPOSIX)
		alt1Rel := mustDest(t, "zeta (1).bin", pathalg.LocalPathFlavorPOSIX)
		alt2Rel := mustDest(t, "zeta (2).bin", pathalg.LocalPathFlavorPOSIX)
		origPart, _ := origRel.WithSuffix(".part")
		alt1Part, _ := alt1Rel.WithSuffix(".part")
		alt2Part, _ := alt2Rel.WithSuffix(".part")

		p1 := []byte("newly-created-active-task-part")
		p2 := []byte("recovering-task-own-part")
		writeDurableFile(t, fs, tempDir, alt2Part, p2)

		tk2 := makeFinalizerTask(t, 9742, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(p2)), CompletedLength: int64(len(p2)), Selected: true,
		})
		tk2.FinalizingPhase = task.FinalizingPhaseNone
		seedRepoTask(t, ctx, repo, tk2)

		var injected atomic.Bool
		var sawOrigMissing atomic.Bool
		fs.SetFaultHook(func(op sim.FSOp, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
			if op == sim.FSOpLstat && dir.Equal(tempDir) && dest.Equal(origPart) {
				sawOrigMissing.Store(true)
			}
			if op == sim.FSOpLstat && dir.Equal(tempDir) && dest.Equal(alt1Part) && sawOrigMissing.Load() && injected.CompareAndSwap(false, true) {
				gid1, _ := task.GIDFromTaskID(9741)
				now := clk.Now()
				active := &task.Task{
					ID:        9741,
					GID:       gid1,
					Protocol:  task.ProtocolHTTP,
					State:     task.StateActive,
					Name:      "zeta (1).bin",
					URIs:      []string{"https://example.com/zeta1.bin"},
					TempDir:   algebraic.Some(tempDir),
					TargetDir: targetDir,
					Files: []task.TaskFile{{
						Index: 1, RelPath: alt1Rel, Length: int64(len(p1)), CompletedLength: 4, Selected: true,
					}},
					CreatedAt: now,
					UpdatedAt: now,
				}
				if err := repo.CreateTask(ctx, active); err != nil {
					t.Errorf("CreateTask active: %v", err)
				}
				writeDurableFile(t, fs, tempDir, alt1Part, p1)
			}
			return nil
		})

		fin, err := scheduler.NewFinalizer(fs, repo, clk, ".part")
		if err != nil {
			t.Fatalf("NewFinalizer: %v", err)
		}
		opts := defaultEffectiveOpts(t)
		opts.AllowOverwrite = false
		opts.AutoFileRenaming = true
		res2, err := fin.Finalize(ctx, tk2, opts)
		if err != nil {
			t.Fatalf("Finalize tk2: %v", err)
		}
		if !injected.Load() {
			t.Fatal("expected concurrent active task injection to fire")
		}
		if !res2.FinalFiles[0].RelPath.Equal(alt2Rel) {
			t.Fatalf("tk2 resolved = %s, want %s", res2.FinalFiles[0].RelPath, alt2Rel)
		}
		if got := readFileMust(t, fs, targetDir, alt2Rel); !bytes.Equal(got, p2) {
			t.Fatalf("tk2 payload mismatch: got %q", got)
		}
		assertFileExists(t, fs, tempDir, alt1Part, true)
		if got := readFileMust(t, fs, tempDir, alt1Part); !bytes.Equal(got, p1) {
			t.Fatalf("concurrent active task .part stolen: got %q", got)
		}
	})
}

func seedEvictedErrorTask(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	now time.Time,
	id task.TaskID,
	tempDir, targetDir pathalg.LocalDir,
	rel pathalg.LocalRootedDest,
	completed bool,
) {
	t.Helper()
	gid, _ := task.GIDFromTaskID(id)
	var comp algebraic.Option[time.Time]
	if completed {
		comp = algebraic.Some(now)
	}
	tk := &task.Task{
		ID:           id,
		GID:          gid,
		Protocol:     task.ProtocolHTTP,
		State:        task.StateError,
		ErrorCode:    3,
		ErrorMessage: "transient error",
		Name:         rel.Base(),
		URIs:         []string{"https://example.com/" + rel.Base()},
		TempDir:      algebraic.Some(tempDir),
		TargetDir:    targetDir,
		Files: []task.TaskFile{{
			Index: 1, RelPath: rel, Length: 64, CompletedLength: 32, Selected: true,
		}},
		Options:     option.TaskOptionLayer{TempDir: algebraic.Some(tempDir.Raw())},
		CreatedAt:   now,
		UpdatedAt:   now,
		CompletedAt: comp,
	}
	seedRepoTask(t, ctx, repo, tk)
}

func TestRegression_RuntimeStep7CleanupProtectsEvictedResumableErrorParts(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("ImmediateCleanupProtectsEvictedStateError", func(t *testing.T) {
		runBGFIN02Case(t, false, false, true)
	})
	t.Run("RetryCleanupProtectsEvictedStateError", func(t *testing.T) {
		runBGFIN02Case(t, true, false, true)
	})
	t.Run("PostFinalizeStateErrorDoesNotBlockCleanup", func(t *testing.T) {
		runBGFIN02Case(t, false, true, false)
	})
	t.Run("TransientListTasksErrorFailsClosedThenCleans", testBGFIN02ListTasksFailClosed)
}

func runBGFIN02Case(t *testing.T, injectInitialRemoveFail, errorTaskCompleted, wantPartKept bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)

		rel := mustDest(t, "shared.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		payload := []byte("shared-tempdir-evicted-error-payload")
		writeDurableFile(t, fs, tempDir, partRel, payload)

		if !injectInitialRemoveFail {
			seedEvictedErrorTask(t, ctx, repo, clk.Now(), 9801, tempDir, targetDir, rel, errorTaskCompleted)
		}

		var failRemoveOnce atomic.Bool
		failRemoveOnce.Store(injectInitialRemoveFail)
		fs.SetFaultHook(func(op sim.FSOp, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
			if op == sim.FSOpRemove && dir.Equal(tempDir) && dest.Equal(partRel) && failRemoveOnce.Swap(false) {
				return errors.New("transient EBUSY")
			}
			return nil
		})

		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		added := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/shared.bin"},
			Options: option.TaskOptionLayer{TempDir: algebraic.Some(tempDir.Raw())},
		})
		sess := eng.waitSession(t, added.GID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))
		sess.cb.OnCompleted()
		waitTaskState(t, sched, clk, added.GID, task.StateCompleted)

		if injectInitialRemoveFail {
			seedEvictedErrorTask(t, ctx, repo, clk.Now(), 9802, tempDir, targetDir, rel, errorTaskCompleted)
		}
		for range 10 {
			_ = clk.Sleep(ctx, 50*time.Millisecond)
			synctest.Wait()
		}
		assertFileExists(t, fs, tempDir, partRel, wantPartKept)
		if b := readFileMust(t, fs, targetDir, rel); !bytes.Equal(b, payload) {
			t.Fatalf("target payload mismatch: got %q", b)
		}
	})
}

func testBGFIN02ListTasksFailClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)

		rel := mustDest(t, "failclosed.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		payload := []byte("list-tasks-failclosed-payload")
		writeDurableFile(t, fs, tempDir, partRel, payload)

		var blockList atomic.Bool
		blockList.Store(true)
		listHit := make(chan struct{}, 1)
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpListTasks && blockList.Load() {
				select {
				case listHit <- struct{}{}:
				default:
				}
				return errors.New("transient sqlite busy on ListTasks")
			}
			return nil
		})

		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		added := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/failclosed.bin"},
			Options: option.TaskOptionLayer{TempDir: algebraic.Some(tempDir.Raw())},
		})
		sess := eng.waitSession(t, added.GID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))
		sess.cb.OnCompleted()
		<-listHit
		waitTaskState(t, sched, clk, added.GID, task.StateCompleted)
		synctest.Wait()

		assertFileExists(t, fs, tempDir, partRel, true)

		blockList.Store(false)
		for range 10 {
			_ = clk.Sleep(ctx, 50*time.Millisecond)
			synctest.Wait()
		}
		assertFileExists(t, fs, tempDir, partRel, false)
	})
}

func TestRegression_ShutdownPersistRetryCapAnchoredAtRetryStart(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("SlowCopyExceeds2sThenTransientStep6Succeeds", testBGSCH02SlowCopyThenTransientSucceeds)
	t.Run("SlowCopyExceeds2sThenPersistentStep6GetsFull2sBudget", testBGSCH02SlowCopyThenPersistentCap)
	t.Run("PreShutdownPersistRetryGetsFull2sBudgetFromShutdown", testBGSCH02PreShutdownRetryGetsBudget)
}

func startGatedCrossVolCopy(
	t *testing.T,
	ctx context.Context,
	fs *sim.SimScopedFS,
	sched *scheduler.Scheduler,
	eng *tlaTrackedEngine,
	tempDir pathalg.LocalDir,
	name string,
	payload []byte,
) (tk *task.Task, rel, partRel pathalg.LocalRootedDest, entered <-chan struct{}, release chan struct{}) {
	t.Helper()
	rel = mustDest(t, name, pathalg.LocalPathFlavorPOSIX)
	partRel, _ = rel.WithSuffix(".part")
	writeDurableFile(t, fs, tempDir, partRel, payload)
	entered, release = installOpenWriteGate(fs)

	tk = mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
		URIs:    []string{"https://example.com/" + name},
		Options: option.TaskOptionLayer{TempDir: algebraic.Some(tempDir.Raw())},
	})
	sess := eng.waitSession(t, tk.GID)
	resolveSingleFileMeta(t, sess, rel, int64(len(payload)))
	sess.cb.OnCompleted()
	<-entered
	synctest.Wait()
	return tk, rel, partRel, entered, release
}

func testBGSCH02SlowCopyThenTransientSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)
		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)

		payload := []byte("slow-copy-then-transient-step6")
		tk, rel, partRel, _, releaseCopy := startGatedCrossVolCopy(t, ctx, fs, sched, eng, tempDir, "slowok.bin", payload)

		shutDone, closeShut := startAsyncControl(t, ctx, func(sctx context.Context) error {
			return sched.Shutdown(sctx)
		})
		defer closeShut()
		assertChannelPending(t, shutDone, "Shutdown during slow cross-volume copy")
		_ = clk.Sleep(ctx, 5*time.Second)
		synctest.Wait()

		attempts, _ := installStep6CountedFaultHook(repo, 3)
		close(releaseCopy)

		if err := <-shutDone; err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		if attempts.Load() < 4 {
			t.Fatalf("Step 6 attempts = %d, want >= 4 (abandoned prematurely after slow copy)", attempts.Load())
		}
		stored, err := repo.GetTask(ctx, tk.ID)
		if err != nil || stored.State != task.StateCompleted || stored.FinalizingPhase != task.FinalizingPhaseNone {
			t.Fatalf("stored = (%v, %v), want (completed, none)", stored, err)
		}
		assertFileExists(t, fs, tempDir, partRel, false)
		if got := readFileMust(t, fs, targetDir, rel); !bytes.Equal(got, payload) {
			t.Fatalf("target payload mismatch: got %q", got)
		}
	})
}

func testBGSCH02SlowCopyThenPersistentCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)
		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)

		payload := []byte("slow-copy-then-persistent-step6")
		tk, _, partRel, _, releaseCopy := startGatedCrossVolCopy(t, ctx, fs, sched, eng, tempDir, "slowfail.bin", payload)

		shutStart := clk.Now()
		shutDone, closeShut := startAsyncControl(t, ctx, func(sctx context.Context) error {
			return sched.Shutdown(sctx)
		})
		defer closeShut()
		assertChannelPending(t, shutDone, "Shutdown during slow copy")
		_ = clk.Sleep(ctx, 5*time.Second)
		synctest.Wait()

		var blockStep6 atomic.Bool
		blockStep6.Store(true)
		_ = installStep6GateHook(repo, &blockStep6)
		close(releaseCopy)

		if err := <-shutDone; err != nil {
			t.Fatalf("Shutdown(Background) err = %v, want nil", err)
		}
		if elapsed := clk.Since(shutStart); elapsed < 7*time.Second {
			t.Fatalf("Shutdown abandoned too early: elapsed=%v, want >= 7s (5s copy + 2s retry cap)", elapsed)
		}
		stored, err := repo.GetTask(ctx, tk.ID)
		if err != nil || stored.State != task.StateFinalizing || stored.FinalizingPhase != task.FinalizingPhaseCommitted {
			t.Fatalf("stored = (%v, %v), want (finalizing, committed)", stored, err)
		}
		assertFileExists(t, fs, tempDir, partRel, true)
	})
}

func testBGSCH02PreShutdownRetryGetsBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)
		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)

		payload := []byte("pre-shutdown-retry-budget")
		rel := mustDest(t, "preretry.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, tempDir, partRel, payload)

		tk := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/preretry.bin"},
			Options: option.TaskOptionLayer{TempDir: algebraic.Some(tempDir.Raw())},
		})
		sess := eng.waitSession(t, tk.GID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))

		var blockStep6 atomic.Bool
		blockStep6.Store(true)
		hit := installStep6GateHook(repo, &blockStep6)
		sess.cb.OnCompleted()
		<-hit
		synctest.Wait()

		_ = clk.Sleep(ctx, 5*time.Second)
		synctest.Wait()

		shutDone, closeShut := startAsyncControl(t, ctx, func(sctx context.Context) error {
			return sched.Shutdown(sctx)
		})
		defer closeShut()
		assertChannelPending(t, shutDone, "Shutdown must not abandon pre-shutdown retry immediately")

		_ = clk.Sleep(ctx, 500*time.Millisecond)
		synctest.Wait()
		blockStep6.Store(false)

		if err := <-shutDone; err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		stored, err := repo.GetTask(ctx, tk.ID)
		if err != nil || stored.State != task.StateCompleted {
			t.Fatalf("stored = (%v, %v), want completed", stored, err)
		}
		assertFileExists(t, fs, tempDir, partRel, false)
	})
}

type selectiveUpdateFailRepo struct {
	ports.TaskRepo
	failTaskID atomic.Int64
	failState  task.TaskStateKind
	failCount  atomic.Int32
}

func (r *selectiveUpdateFailRepo) UpdateTask(ctx context.Context, tk *task.Task) error {
	if int64(tk.ID) == r.failTaskID.Load() && tk.State == r.failState {
		r.failCount.Add(1)
		return errors.New("transient update task failure")
	}
	return r.TaskRepo.UpdateTask(ctx, tk)
}

func newBGSCH04Scheduler(
	t *testing.T,
	repo ports.TaskRepo,
	fs *sim.SimScopedFS,
	clk ports.Clock,
	targetDir pathalg.LocalDir,
	seed uint64,
	maxConcurrent int,
) *scheduler.Scheduler {
	t.Helper()
	sched, err := scheduler.New(scheduler.Config{
		Repo:                  repo,
		FS:                    fs,
		Clock:                 clk,
		Entropy:               sim.NewSeededRand(seed),
		Engines:               []ports.ProtocolEngine{newTLATrackedEngine(task.ProtocolHTTP)},
		DefaultTargetDir:      targetDir,
		ProgressFlushInterval: 200 * time.Millisecond,
		DuplicatePolicy:       scheduler.DuplicateAllow,
		StaticLayers: scheduler.StaticLayers{
			YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(maxConcurrent)},
		},
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	return sched
}

func assertTaskStateNow(t *testing.T, ctx context.Context, sched *scheduler.Scheduler, gid task.GID, want task.TaskStateKind) {
	t.Helper()
	got, err := sched.GetTask(ctx, gid)
	if err != nil || got.State != want {
		t.Fatalf("task %s = (%v, %v), want %s", gid, got, err, want)
	}
}

func TestRegression_TryScheduleNextStopsOnFirstTransientDBFailure(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("StopsSweepAndRetriesInFIFOWhenFirstFails", testBGSCH04StopsSweepAndRetries)
	t.Run("PreservesFIFOAndMaxConcurrentWithSingleSlot", testBGSCH04SingleSlotFIFO)
	t.Run("ResumeSeedingFailureStopsSweep", testBGSCH04ResumeSeedingStopsSweep)
}

func testBGSCH04StopsSweepAndRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, baseRepo, _, targetDir := makeSharedWorkDirFixture(t)
		repo := &selectiveUpdateFailRepo{TaskRepo: baseRepo, failState: task.StateResolving}
		sched := newBGSCH04Scheduler(t, repo, fs, clk, targetDir, 20261217, 2)
		defer func() { _ = sched.Shutdown(ctx) }()

		t1 := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://example.com/a.bin"}, Paused: true})
		t2 := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://example.com/b.bin"}, Paused: true})
		repo.failTaskID.Store(int64(t1.ID))

		if err := sched.UnpauseAll(ctx); err != nil {
			t.Fatalf("UnpauseAll: %v", err)
		}
		synctest.Wait()

		if repo.failCount.Load() == 0 {
			t.Fatal("expected at least one injected UpdateTask failure for t1")
		}
		assertTaskStateNow(t, ctx, sched, t1.GID, task.StatePending)
		assertTaskStateNow(t, ctx, sched, t2.GID, task.StatePending)

		repo.failTaskID.Store(0)
		_ = clk.Sleep(ctx, 250*time.Millisecond)
		waitTaskState(t, sched, clk, t1.GID, task.StateResolving)
		waitTaskState(t, sched, clk, t2.GID, task.StateResolving)
	})
}

func testBGSCH04SingleSlotFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, baseRepo, _, targetDir := makeSharedWorkDirFixture(t)
		repo := &selectiveUpdateFailRepo{TaskRepo: baseRepo, failState: task.StateResolving}
		sched := newBGSCH04Scheduler(t, repo, fs, clk, targetDir, 20261218, 1)
		defer func() { _ = sched.Shutdown(ctx) }()

		t1 := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://example.com/1.bin"}, Paused: true})
		t2 := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://example.com/2.bin"}, Paused: true})
		t3 := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://example.com/3.bin"}, Paused: true})
		repo.failTaskID.Store(int64(t1.ID))

		if err := sched.UnpauseAll(ctx); err != nil {
			t.Fatalf("UnpauseAll: %v", err)
		}
		synctest.Wait()

		assertTaskStateNow(t, ctx, sched, t1.GID, task.StatePending)
		assertTaskStateNow(t, ctx, sched, t2.GID, task.StatePending)
		assertTaskStateNow(t, ctx, sched, t3.GID, task.StatePending)

		repo.failTaskID.Store(0)
		_ = clk.Sleep(ctx, 250*time.Millisecond)
		waitTaskState(t, sched, clk, t1.GID, task.StateResolving)
		assertTaskStateNow(t, ctx, sched, t2.GID, task.StatePending)
		assertTaskStateNow(t, ctx, sched, t3.GID, task.StatePending)
	})
}

func testBGSCH04ResumeSeedingStopsSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, baseRepo, _, targetDir := makeSharedWorkDirFixture(t)
		rel := mustDest(t, "seed.bin", pathalg.LocalPathFlavorPOSIX)
		writeDurableFile(t, fs, targetDir, rel, []byte("done-payload"))
		now := clk.Now()
		seedTask := makePausedCompletedBTTask(t, 9801, targetDir, rel, 12, now)
		if err := baseRepo.CreateTask(ctx, &seedTask); err != nil {
			t.Fatalf("CreateTask(seedTask): %v", err)
		}
		repo := &selectiveUpdateFailRepo{TaskRepo: baseRepo, failState: task.StateSeeding}
		sched, err := scheduler.New(scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(20261219),
			Engines:               []ports.ProtocolEngine{newTLATrackedEngine(task.ProtocolHTTP), newTLATrackedEngine(task.ProtocolBitTorrent)},
			DefaultTargetDir:      targetDir,
			ProgressFlushInterval: 200 * time.Millisecond,
			DuplicatePolicy:       scheduler.DuplicateAllow,
			StaticLayers: scheduler.StaticLayers{
				YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(2)},
			},
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		t2 := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{URIs: []string{"https://example.com/after.bin"}, Paused: true})
		repo.failTaskID.Store(int64(seedTask.ID))

		if err := sched.UnpauseAll(ctx); err != nil {
			t.Fatalf("UnpauseAll: %v", err)
		}
		synctest.Wait()

		assertTaskStateNow(t, ctx, sched, seedTask.GID, task.StatePending)
		assertTaskStateNow(t, ctx, sched, t2.GID, task.StatePending)

		repo.failTaskID.Store(0)
		_ = clk.Sleep(ctx, 250*time.Millisecond)
		waitTaskState(t, sched, clk, seedTask.GID, task.StateSeeding)
		waitTaskState(t, sched, clk, t2.GID, task.StateResolving)
	})
}

func makePausedCompletedBTTask(
	t *testing.T,
	id task.TaskID,
	targetDir pathalg.LocalDir,
	rel pathalg.LocalRootedDest,
	size int64,
	now time.Time,
) task.Task {
	t.Helper()
	gid, err := task.ParseGID("0123456789abcdef")
	if err != nil {
		t.Fatalf("ParseGID: %v", err)
	}
	return task.Task{
		ID:          id,
		GID:         gid,
		Protocol:    task.ProtocolBitTorrent,
		State:       task.StatePaused,
		QueueOrder:  1,
		Name:        rel.Base(),
		URIs:        []string{"magnet:?xt=urn:btih:cccccccccccccccccccccccccccccccccccccccc"},
		TargetDir:   targetDir,
		Files:       []task.TaskFile{{Index: 1, RelPath: rel, Length: size, CompletedLength: size, Selected: true}},
		Progress:    task.TaskProgress{TotalLength: size, CompletedLength: size},
		CreatedAt:   now,
		UpdatedAt:   now,
		CompletedAt: algebraic.Some(now),
	}
}

type nonFinalizedAwareSeedingSession struct {
	cb          ports.SessionCallbacks
	cancelCalls atomic.Int32
}

func (s *nonFinalizedAwareSeedingSession) Pause(_ context.Context) error { return nil }
func (s *nonFinalizedAwareSeedingSession) Cancel(_ context.Context) error {
	s.cancelCalls.Add(1)
	return nil
}
func (s *nonFinalizedAwareSeedingSession) UpdateOptions(_ ports.SessionUpdate) error { return nil }
func (s *nonFinalizedAwareSeedingSession) Snapshot() task.TaskProgress               { return task.TaskProgress{} }
func (s *nonFinalizedAwareSeedingSession) Peers() []ports.PeerInfo                   { return nil }

type plainSeedingEngine struct {
	mu       sync.Mutex
	sessions map[task.GID]*nonFinalizedAwareSeedingSession
}

func newPlainSeedingEngine() *plainSeedingEngine {
	return &plainSeedingEngine{sessions: make(map[task.GID]*nonFinalizedAwareSeedingSession)}
}

func (e *plainSeedingEngine) Protocol() task.Protocol { return task.ProtocolBitTorrent }
func (e *plainSeedingEngine) CanHandle(uri string) bool {
	return strings.HasPrefix(uri, "magnet:")
}

func (e *plainSeedingEngine) Start(
	_ context.Context,
	tk *task.Task,
	_ option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	sess := &nonFinalizedAwareSeedingSession{cb: cb}
	e.mu.Lock()
	e.sessions[tk.GID] = sess
	e.mu.Unlock()
	return sess, nil
}

func (e *plainSeedingEngine) waitSession(t *testing.T, gid task.GID) *nonFinalizedAwareSeedingSession {
	t.Helper()
	synctest.Wait()
	e.mu.Lock()
	sess := e.sessions[gid]
	e.mu.Unlock()
	if sess == nil {
		t.Fatalf("expected nonFinalizedAwareSeedingSession for gid %s", gid)
	}
	if _, ok := any(sess).(ports.FinalizedAwareSession); ok {
		t.Fatal("nonFinalizedAwareSeedingSession must not implement ports.FinalizedAwareSession")
	}
	return sess
}

func TestRegression_SeedingSessionRequiresFinalizedAwareSession(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("FinalizingToSeedingFailsClosedAndCancels", func(t *testing.T) {
		testBGSCH03FinalizingRejectsPlainSession(t, false)
	})
	t.Run("FinalizingToSeedingTransientDBErrRetriesFatalTransition", func(t *testing.T) {
		testBGSCH03FinalizingRejectsPlainSession(t, true)
	})
	t.Run("DirectResumeSeedingFailsClosedAndCancels", testBGSCH03DirectResumeRejectsPlainSession)
}

func testBGSCH03FinalizingRejectsPlainSession(t *testing.T, failErrorPersistOnce bool) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, baseRepo, _, targetDir := makeSharedWorkDirFixture(t)
		repo := &selectiveUpdateFailRepo{TaskRepo: baseRepo, failState: task.StateError}
		eng := newPlainSeedingEngine()
		sched, err := scheduler.New(scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(20261220),
			Engines:               []ports.ProtocolEngine{eng},
			DefaultTargetDir:      targetDir,
			ProgressFlushInterval: 200 * time.Millisecond,
			DuplicatePolicy:       scheduler.DuplicateAllow,
			StaticLayers: scheduler.StaticLayers{
				YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(1)},
			},
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		payload := []byte("plain-seeding-reject")
		rel := mustDest(t, "plain.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		writeDurableFile(t, fs, targetDir, partRel, payload)

		tk := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs: []string{"magnet:?xt=urn:btih:dddddddddddddddddddddddddddddddddddddddd"},
		})
		sess := eng.waitSession(t, tk.GID)
		if err := sess.cb.OnMetadataResolved(ctx, ports.ResolvedMetadata{
			Name:        rel.Base(),
			TotalLength: int64(len(payload)),
			Files:       []task.TaskFile{{Index: 1, RelPath: rel, Length: int64(len(payload)), Selected: true}},
		}); err != nil {
			t.Fatalf("OnMetadataResolved: %v", err)
		}
		if failErrorPersistOnce {
			repo.failTaskID.Store(int64(tk.ID))
		}
		sess.cb.OnCompleted()
		if failErrorPersistOnce {
			synctest.Wait()
			if repo.failCount.Load() == 0 {
				t.Fatal("expected injected UpdateTask failure on StateError transition")
			}
			assertTaskStateNow(t, ctx, sched, tk.GID, task.StateSeeding)
			repo.failTaskID.Store(0)
			_ = clk.Sleep(ctx, 250*time.Millisecond)
		}

		got := waitTaskState(t, sched, clk, tk.GID, task.StateError)
		if got.ErrorCode <= 0 || !strings.Contains(got.ErrorMessage, "FinalizedAwareSession") {
			t.Fatalf("unexpected error state: code=%d msg=%q", got.ErrorCode, got.ErrorMessage)
		}
		synctest.Wait()
		if sess.cancelCalls.Load() != 1 {
			t.Fatalf("cancelCalls = %d, want 1", sess.cancelCalls.Load())
		}
		assertFileExists(t, fs, targetDir, rel, true)
	})
}

func testBGSCH03DirectResumeRejectsPlainSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, _, targetDir := makeSharedWorkDirFixture(t)
		rel := mustDest(t, "resume-plain.bin", pathalg.LocalPathFlavorPOSIX)
		writeDurableFile(t, fs, targetDir, rel, []byte("done"))
		seedTask := makePausedCompletedBTTask(t, 9802, targetDir, rel, 4, clk.Now())
		if err := repo.CreateTask(ctx, &seedTask); err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		eng := newPlainSeedingEngine()
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, eng)
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		if err := sched.Unpause(ctx, seedTask.GID); err != nil {
			t.Fatalf("Unpause: %v", err)
		}
		sess := eng.waitSession(t, seedTask.GID)
		got := waitTaskState(t, sched, clk, seedTask.GID, task.StateError)
		if got.ErrorCode <= 0 || !strings.Contains(got.ErrorMessage, "FinalizedAwareSession") {
			t.Fatalf("unexpected error state: code=%d msg=%q", got.ErrorCode, got.ErrorMessage)
		}
		synctest.Wait()
		if sess.cancelCalls.Load() != 1 {
			t.Fatalf("cancelCalls = %d, want 1", sess.cancelCalls.Load())
		}
	})
}

func TestRegression_ApplyDeferredControlTransientDBFailure(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, baseRepo, tempDir, targetDir := makeSharedWorkDirFixture(t)
		repo := &selectiveUpdateFailRepo{TaskRepo: baseRepo, failState: task.StateRemoved}
		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched, err := scheduler.New(scheduler.Config{
			Repo:                  repo,
			FS:                    fs,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(20261221),
			Engines:               []ports.ProtocolEngine{eng},
			DefaultTargetDir:      targetDir,
			ProgressFlushInterval: 200 * time.Millisecond,
			DuplicatePolicy:       scheduler.DuplicateAllow,
			StaticLayers: scheduler.StaticLayers{
				YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(1)},
			},
		})
		if err != nil {
			t.Fatalf("scheduler.New: %v", err)
		}
		defer func() { _ = sched.Shutdown(ctx) }()

		payload := []byte("deferred-remove-db-fail")
		tk, _, _, _, releaseCopy := startGatedCrossVolCopy(t, ctx, fs, sched, eng, tempDir, "defrem.bin", payload)

		remErrCh, waitRem := startAsyncControl(t, ctx, func(rctx context.Context) error {
			return sched.Remove(rctx, tk.GID, false)
		})
		synctest.Wait()
		repo.failTaskID.Store(int64(tk.ID))
		close(releaseCopy)
		synctest.Wait()

		waitRem()
		if rErr := <-remErrCh; rErr == nil {
			t.Fatal("deferred Remove succeeded despite injected StateRemoved UpdateTask failure")
		}
		if repo.failCount.Load() == 0 {
			t.Fatal("expected injected UpdateTask failure inside applyDeferredControl for StateRemoved")
		}
		assertTaskStateNow(t, ctx, sched, tk.GID, task.StateCompleted)
	})
}

func tkGIDForID(t *testing.T, id task.TaskID) task.GID {
	t.Helper()
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		t.Fatalf("GIDFromTaskID(%d): %v", id, err)
	}
	return gid
}

func TestRegression_BG_FIN_04_SharedTempDirStep0DisambiguationAndProtection(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("DualCrashPreservesGIDScopedStep0PartsWithoutSwap", testBGFIN04DualCrashNoSwap)
	t.Run("Step0UpdateTaskFailureRollbackAndNoOverwrite", testBGFIN04Step0Rollback)
	t.Run("Step0PrefersExistingStep0PartOverForeignOrigPart", testBGFIN04PrefersExistingStep0Part)
	t.Run("Step0MultiFileFailureRollsBackPriorRename", testBGFIN04Step0MultiFileRollback)
	t.Run("BootstrapProtectsStateErrorStep0AndLegacyParts", testBGFIN04StateErrorProtection)
	t.Run("BootstrapProtectsMultipleLegacyPhaseNoneParts", testBGFIN04MultipleLegacyPhaseNoneProtection)
	t.Run("FinishCommittedReleasesSlotsAfterStep7", testBGFIN04FinishCommittedReleasesSlotsAfterStep7)
	t.Run("LongPartSuffixStep0NameStaysWithin255Bytes", testBGFIN04LongPartSuffix)
}

func testBGFIN04DualCrashNoSwap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)

		origRel := mustDest(t, "dual.bin", pathalg.LocalPathFlavorPOSIX)
		origPart, _ := origRel.WithSuffix(".part")
		preExisting := []byte("pre-existing-dual")
		p1 := []byte("task-1-exclusive-payload")
		p2 := []byte("task-2-exclusive-payload")
		writeDurableFile(t, fs, targetDir, origRel, preExisting)

		tk1 := makeFinalizerTask(t, 9901, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(p1)), CompletedLength: int64(len(p1)), Selected: true,
		})
		tk1.QueueOrder = 2
		tk1.FinalizingPhase = task.FinalizingPhaseNone
		tk1.Options.AllowOverwrite = algebraic.Some(false)
		tk1.Options.AutoFileRenaming = algebraic.Some(true)

		tk2 := makeFinalizerTask(t, 9902, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(p2)), CompletedLength: int64(len(p2)), Selected: true,
		})
		tk2.QueueOrder = 1
		tk2.FinalizingPhase = task.FinalizingPhaseNone
		tk2.Options.AllowOverwrite = algebraic.Some(false)
		tk2.Options.AutoFileRenaming = algebraic.Some(true)

		seedRepoTask(t, ctx, repo, tk1)
		seedRepoTask(t, ctx, repo, tk2)

		step0Part1 := mustDest(t, ".kakera-part-"+tk1.GID.String()+"-1.part", pathalg.LocalPathFlavorPOSIX)
		step0Part2 := mustDest(t, ".kakera-part-"+tk2.GID.String()+"-1.part", pathalg.LocalPathFlavorPOSIX)
		writeDurableFile(t, fs, tempDir, step0Part1, p1)
		writeDurableFile(t, fs, tempDir, step0Part2, p2)

		seedRepoTask(t, ctx, repo, &task.Task{
			ID: 9900, GID: tkGIDForID(t, 9900), Protocol: task.ProtocolHTTP,
			State: task.StateCompleted, Name: "dual (1).bin",
			URIs: []string{"https://example.com/dual0.bin"}, TempDir: algebraic.Some(tempDir), TargetDir: targetDir,
			Files:     []task.TaskFile{{Index: 1, RelPath: mustDest(t, "dual (1).bin", pathalg.LocalPathFlavorPOSIX), Length: 4, CompletedLength: 4, Selected: true}},
			CreatedAt: clk.Now(), UpdatedAt: clk.Now(), CompletedAt: algebraic.Some(clk.Now()),
		})

		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 2, newTLATrackedEngine(task.ProtocolHTTP))
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		got1 := waitTaskState(t, sched, clk, tk1.GID, task.StateCompleted)
		got2 := waitTaskState(t, sched, clk, tk2.GID, task.StateCompleted)

		if b1 := readFileMust(t, fs, targetDir, got1.Files[0].RelPath); !bytes.Equal(b1, p1) {
			t.Fatalf("tk1 payload swapped: got %q at %s, want %q", b1, got1.Files[0].RelPath, p1)
		}
		if b2 := readFileMust(t, fs, targetDir, got2.Files[0].RelPath); !bytes.Equal(b2, p2) {
			t.Fatalf("tk2 payload swapped: got %q at %s, want %q", b2, got2.Files[0].RelPath, p2)
		}
		if got1.Files[0].RelPath.Equal(got2.Files[0].RelPath) {
			t.Fatalf("tk1 and tk2 collided on %s", got1.Files[0].RelPath)
		}
		if got := readFileMust(t, fs, targetDir, origRel); !bytes.Equal(got, preExisting) {
			t.Fatalf("pre-existing dual.bin corrupted: got %q", got)
		}
		assertFileExists(t, fs, tempDir, origPart, false)
		assertFileExists(t, fs, tempDir, step0Part1, false)
		assertFileExists(t, fs, tempDir, step0Part2, false)
	})
}

func testBGFIN04Step0Rollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)

		origRel := mustDest(t, "rb.bin", pathalg.LocalPathFlavorPOSIX)
		origPart, _ := origRel.WithSuffix(".part")
		payload := []byte("step0-rollback-payload")
		writeDurableFile(t, fs, targetDir, origRel, []byte("existing"))
		writeDurableFile(t, fs, tempDir, origPart, payload)

		tk := makeFinalizerTask(t, 9911, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true,
		})
		tk.FinalizingPhase = task.FinalizingPhaseNone
		seedRepoTask(t, ctx, repo, tk)
		step0Part := mustDest(t, ".kakera-part-"+tk.GID.String()+"-1.part", pathalg.LocalPathFlavorPOSIX)

		boom := errors.New("step0 update failed")
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask {
				return boom
			}
			return nil
		})
		fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
		opts := defaultEffectiveOpts(t)
		opts.AutoFileRenaming = true
		opts.AllowOverwrite = false
		if _, err := fin.Finalize(ctx, tk, opts); !errors.Is(err, boom) {
			t.Fatalf("Finalize err = %v, want boom", err)
		}
		assertFileExists(t, fs, tempDir, origPart, true)
		assertFileExists(t, fs, tempDir, step0Part, false)
		if got := readFileMust(t, fs, tempDir, origPart); !bytes.Equal(got, payload) {
			t.Fatalf("rolled-back origPart mismatch: got %q", got)
		}

		otherBytes := []byte("new-owner-orig-part")
		repo.SetFaultHook(func(op sim.RepoOp) error {
			if op == sim.RepoOpUpdateTask {
				writeDurableFile(t, fs, tempDir, origPart, otherBytes)
				return boom
			}
			return nil
		})
		if _, err := fin.Finalize(ctx, tk, opts); !errors.Is(err, boom) {
			t.Fatalf("Finalize subcase B err = %v, want boom", err)
		}
		assertFileExists(t, fs, tempDir, origPart, true)
		assertFileExists(t, fs, tempDir, step0Part, true)
		if got := readFileMust(t, fs, tempDir, origPart); !bytes.Equal(got, otherBytes) {
			t.Fatalf("rollback overwrote reappeared origPart: got %q", got)
		}
		if got := readFileMust(t, fs, tempDir, step0Part); !bytes.Equal(got, payload) {
			t.Fatalf("step0Part lost: got %q", got)
		}
	})
}

func testBGFIN04PrefersExistingStep0Part(t *testing.T) {
	cases := []struct {
		name             string
		targetPresent    bool
		origPresent      bool
		autoFileRenaming bool
		allowOverwrite   bool
		wantDest         string
		wantErr          error
	}{
		{name: "ConflictWithForeignOrigPart", targetPresent: true, origPresent: true, autoFileRenaming: true, allowOverwrite: false, wantDest: "pref (1).bin"},
		{name: "TargetRemovedWithForeignOrigPart", targetPresent: false, origPresent: true, autoFileRenaming: true, allowOverwrite: false, wantDest: "pref.bin"},
		{name: "TargetRemovedAutoRenameOffNoOrig", targetPresent: false, origPresent: false, autoFileRenaming: false, allowOverwrite: false, wantDest: "pref.bin"},
		{name: "ConflictAllowOverwriteWithForeignOrigPart", targetPresent: true, origPresent: true, autoFileRenaming: false, allowOverwrite: true, wantDest: "pref.bin"},
		{name: "ConflictAutoRenameOffReturnsFileConflict", targetPresent: true, origPresent: true, autoFileRenaming: false, allowOverwrite: false, wantErr: scheduler.ErrFileConflict},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runBGFIN04PrefersStep0Case(t, task.TaskID(9950+i), tc.targetPresent, tc.origPresent, tc.autoFileRenaming, tc.allowOverwrite, tc.wantDest, tc.wantErr)
		})
	}
}

func runBGFIN04PrefersStep0Case(
	t *testing.T,
	id task.TaskID,
	targetPresent, origPresent, autoFileRenaming, allowOverwrite bool,
	wantDestName string,
	wantErr error,
) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)

		origRel := mustDest(t, "pref.bin", pathalg.LocalPathFlavorPOSIX)
		origPart, _ := origRel.WithSuffix(".part")
		ownBytes := []byte("task-own-step0-bytes")
		foreignBytes := []byte("foreign-task-orig-bytes")
		preExisting := []byte("pre-existing-target-bytes")
		if targetPresent {
			writeDurableFile(t, fs, targetDir, origRel, preExisting)
		}
		if origPresent {
			writeDurableFile(t, fs, tempDir, origPart, foreignBytes)
		}
		tk := makeFinalizerTask(t, id, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(ownBytes)), CompletedLength: int64(len(ownBytes)), Selected: true,
		})
		tk.FinalizingPhase = task.FinalizingPhaseNone
		step0Part := mustDest(t, ".kakera-part-"+tk.GID.String()+"-1.part", pathalg.LocalPathFlavorPOSIX)
		writeDurableFile(t, fs, tempDir, step0Part, ownBytes)
		seedRepoTask(t, ctx, repo, tk)

		fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
		opts := defaultEffectiveOpts(t)
		opts.AutoFileRenaming = autoFileRenaming
		opts.AllowOverwrite = allowOverwrite
		res, err := fin.Finalize(ctx, tk, opts)
		if wantErr != nil {
			if !errors.Is(err, wantErr) {
				t.Fatalf("Finalize err = %v, want %v", err, wantErr)
			}
			assertFileExists(t, fs, tempDir, step0Part, true)
			assertForeignOrigPartUntouched(t, fs, tempDir, origPart, origPresent, foreignBytes)
			return
		}
		if err != nil {
			t.Fatalf("Finalize err = %v, want nil", err)
		}
		wantDest := mustDest(t, wantDestName, pathalg.LocalPathFlavorPOSIX)
		if len(res.FinalFiles) != 1 || !res.FinalFiles[0].RelPath.Equal(wantDest) {
			t.Fatalf("FinalFiles = %+v, want %s", res.FinalFiles, wantDest)
		}
		if got := readFileMust(t, fs, targetDir, wantDest); !bytes.Equal(got, ownBytes) {
			t.Fatalf("delivered payload = %q, want %q", got, ownBytes)
		}
		assertForeignOrigPartUntouched(t, fs, tempDir, origPart, origPresent, foreignBytes)
	})
}

func assertForeignOrigPartUntouched(
	t *testing.T,
	fs *sim.SimScopedFS,
	tempDir pathalg.LocalDir,
	origPart pathalg.LocalRootedDest,
	origPresent bool,
	foreignBytes []byte,
) {
	t.Helper()
	if !origPresent {
		return
	}
	assertFileExists(t, fs, tempDir, origPart, true)
	if got := readFileMust(t, fs, tempDir, origPart); !bytes.Equal(got, foreignBytes) {
		t.Fatalf("foreign origPart overwritten/stolen: got %q", got)
	}
}

func testBGFIN04Step0MultiFileRollback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)

		f1 := mustDest(t, "mf1.bin", pathalg.LocalPathFlavorPOSIX)
		f1Part, _ := f1.WithSuffix(".part")
		f2 := mustDest(t, "mf2.bin", pathalg.LocalPathFlavorPOSIX)
		p1 := []byte("multi-file-1")
		writeDurableFile(t, fs, targetDir, f1, []byte("pre-existing-mf1"))
		writeDurableFile(t, fs, tempDir, f1Part, p1)
		writeDurableFile(t, fs, targetDir, f2, []byte("pre-existing-mf2"))

		tk := makeFinalizerTask(t, 9912, algebraic.Some(tempDir), targetDir,
			task.TaskFile{Index: 1, RelPath: f1, Length: int64(len(p1)), CompletedLength: int64(len(p1)), Selected: true},
			task.TaskFile{Index: 2, RelPath: f2, Length: 8, CompletedLength: 8, Selected: true},
		)
		tk.FinalizingPhase = task.FinalizingPhaseNone
		seedRepoTask(t, ctx, repo, tk)
		step0Part1 := mustDest(t, ".kakera-part-"+tk.GID.String()+"-1.part", pathalg.LocalPathFlavorPOSIX)

		fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
		opts := defaultEffectiveOpts(t)
		opts.AutoFileRenaming = true
		opts.AllowOverwrite = false
		if _, err := fin.Finalize(ctx, tk, opts); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("Finalize multi-file err = %v, want ErrNotFound", err)
		}
		assertFileExists(t, fs, tempDir, f1Part, true)
		assertFileExists(t, fs, tempDir, step0Part1, false)
	})
}

func testBGFIN04StateErrorProtection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)
		now := clk.Now()

		step0Rel := mustDest(t, "errstep0.bin", pathalg.LocalPathFlavorPOSIX)
		errStep0ID := task.TaskID(9921)
		errStep0Part := mustDest(t, ".kakera-part-"+tkGIDForID(t, errStep0ID).String()+"-1.part", pathalg.LocalPathFlavorPOSIX)
		writeDurableFile(t, fs, tempDir, errStep0Part, []byte("err-step0-bytes"))
		seedEvictedErrorTask(t, ctx, repo, now, errStep0ID, tempDir, targetDir, step0Rel, false)
		seedRepoTask(t, ctx, repo, &task.Task{
			ID: 9920, GID: tkGIDForID(t, 9920), Protocol: task.ProtocolHTTP,
			State: task.StateCompleted, Name: "errstep0.bin",
			URIs: []string{"https://example.com/errstep0.bin"}, TempDir: algebraic.Some(tempDir), TargetDir: targetDir,
			Files:     []task.TaskFile{{Index: 1, RelPath: step0Rel, Length: 4, CompletedLength: 4, Selected: true}},
			CreatedAt: now, UpdatedAt: now, CompletedAt: algebraic.Some(now),
		})

		legRel := mustDest(t, "errlegacy.bin", pathalg.LocalPathFlavorPOSIX)
		legAlt1 := mustDest(t, "errlegacy (1).bin", pathalg.LocalPathFlavorPOSIX)
		legAlt1Part, _ := legAlt1.WithSuffix(".part")
		writeDurableFile(t, fs, tempDir, legAlt1Part, []byte("err-legacy-bytes"))
		seedEvictedErrorTask(t, ctx, repo, now, 9923, tempDir, targetDir, legRel, false)
		seedRepoTask(t, ctx, repo, &task.Task{
			ID: 9922, GID: tkGIDForID(t, 9922), Protocol: task.ProtocolHTTP,
			State: task.StateCompleted, Name: "errlegacy (1).bin",
			URIs: []string{"https://example.com/errlegacy1.bin"}, TempDir: algebraic.Some(tempDir), TargetDir: targetDir,
			Files:     []task.TaskFile{{Index: 1, RelPath: legAlt1, Length: 4, CompletedLength: 4, Selected: true}},
			Options:   option.TaskOptionLayer{TempDir: algebraic.Some(tempDir.Raw())},
			CreatedAt: now, UpdatedAt: now, CompletedAt: algebraic.Some(now),
		})

		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 1, newTLATrackedEngine(task.ProtocolHTTP))
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		assertFileExists(t, fs, tempDir, errStep0Part, true)
		assertFileExists(t, fs, tempDir, legAlt1Part, true)
	})
}

func testBGFIN04MultipleLegacyPhaseNoneProtection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)
		now := clk.Now()

		origRel := mustDest(t, "legtwo.bin", pathalg.LocalPathFlavorPOSIX)
		alt1Rel := mustDest(t, "legtwo (1).bin", pathalg.LocalPathFlavorPOSIX)
		alt2Rel := mustDest(t, "legtwo (2).bin", pathalg.LocalPathFlavorPOSIX)
		alt1Part, _ := alt1Rel.WithSuffix(".part")
		alt2Part, _ := alt2Rel.WithSuffix(".part")
		p1 := []byte("legacy-phase-none-1")
		p2 := []byte("legacy-phase-none-2")
		writeDurableFile(t, fs, targetDir, origRel, []byte("pre-existing"))
		writeDurableFile(t, fs, tempDir, alt1Part, p1)
		writeDurableFile(t, fs, tempDir, alt2Part, p2)

		seedCompletedTaskForRel(t, ctx, repo, 9930, tempDir, targetDir, alt1Rel, now)
		seedCompletedTaskForRel(t, ctx, repo, 9931, tempDir, targetDir, alt2Rel, now)

		tk1 := makeFinalizerTask(t, 9932, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(p1)), CompletedLength: int64(len(p1)), Selected: true,
		})
		tk1.FinalizingPhase = task.FinalizingPhaseNone
		tk1.Options.AllowOverwrite = algebraic.Some(false)
		tk1.Options.AutoFileRenaming = algebraic.Some(true)

		tk2 := makeFinalizerTask(t, 9933, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(p2)), CompletedLength: int64(len(p2)), Selected: true,
		})
		tk2.FinalizingPhase = task.FinalizingPhaseNone
		tk2.Options.AllowOverwrite = algebraic.Some(false)
		tk2.Options.AutoFileRenaming = algebraic.Some(true)

		seedRepoTask(t, ctx, repo, tk1)
		seedRepoTask(t, ctx, repo, tk2)

		entered, release, removed := installPartRemovalAndWriteGate(fs, tempDir, targetDir, alt1Part, alt2Part)
		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 2, newTLATrackedEngine(task.ProtocolHTTP))
		defer func() {
			close(release)
			_ = sched.Shutdown(ctx)
		}()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		<-entered
		<-entered
		if removed[0].Load() || removed[1].Load() {
			t.Fatalf("Bootstrap orphan cleanup deleted protected legacy part: alt1=%v alt2=%v", removed[0].Load(), removed[1].Load())
		}
		if got := readFileMust(t, fs, tempDir, alt1Part); !bytes.Equal(got, p1) {
			t.Fatalf("alt1Part corrupted after Bootstrap: got %q, want %q", got, p1)
		}
		if got := readFileMust(t, fs, tempDir, alt2Part); !bytes.Equal(got, p2) {
			t.Fatalf("alt2Part corrupted after Bootstrap: got %q, want %q", got, p2)
		}
	})
}

func seedCompletedTaskForRel(
	t *testing.T,
	ctx context.Context,
	repo *sim.SimTaskRepo,
	id task.TaskID,
	tempDir, targetDir pathalg.LocalDir,
	rel pathalg.LocalRootedDest,
	now time.Time,
) {
	t.Helper()
	seedRepoTask(t, ctx, repo, &task.Task{
		ID: id, GID: tkGIDForID(t, id), Protocol: task.ProtocolHTTP,
		State: task.StateCompleted, Name: rel.Base(),
		URIs: []string{"https://example.com/" + rel.Base()}, TempDir: algebraic.Some(tempDir), TargetDir: targetDir,
		Files:     []task.TaskFile{{Index: 1, RelPath: rel, Length: 4, CompletedLength: 4, Selected: true}},
		Options:   option.TaskOptionLayer{TempDir: algebraic.Some(tempDir.Raw())},
		CreatedAt: now, UpdatedAt: now, CompletedAt: algebraic.Some(now),
	})
}

func installPartRemovalAndWriteGate(
	fs *sim.SimScopedFS,
	tempDir, targetDir pathalg.LocalDir,
	alt1Part, alt2Part pathalg.LocalRootedDest,
) (entered <-chan struct{}, release chan struct{}, removed [2]*atomic.Bool) {
	enteredCh := make(chan struct{}, 2)
	release = make(chan struct{})
	removed[0] = &atomic.Bool{}
	removed[1] = &atomic.Bool{}
	fs.SetFaultHook(func(op sim.FSOp, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
		if op == sim.FSOpRemove && dir.Equal(tempDir) {
			if dest.Equal(alt1Part) {
				removed[0].Store(true)
			}
			if dest.Equal(alt2Part) {
				removed[1].Store(true)
			}
		}
		if op == sim.FSOpOpenWriteNew && dir.Equal(targetDir) {
			enteredCh <- struct{}{}
			<-release
		}
		return nil
	})
	return enteredCh, release, removed
}

func testBGFIN04FinishCommittedReleasesSlotsAfterStep7(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)

		origRel := mustDest(t, "legfin.bin", pathalg.LocalPathFlavorPOSIX)
		alt1Rel := mustDest(t, "legfin (1).bin", pathalg.LocalPathFlavorPOSIX)
		alt2Rel := mustDest(t, "legfin (2).bin", pathalg.LocalPathFlavorPOSIX)
		alt1Part, _ := alt1Rel.WithSuffix(".part")
		alt2Part, _ := alt2Rel.WithSuffix(".part")
		p1 := []byte("committed-task-payload-1")
		p2 := []byte("phase-none-task-payload-2")
		writeDurableFile(t, fs, targetDir, origRel, []byte("pre-existing"))
		writeDurableFile(t, fs, targetDir, alt1Rel, p1)
		writeDurableFile(t, fs, tempDir, alt1Part, p1)
		writeDurableFile(t, fs, tempDir, alt2Part, p2)

		tk1 := makeFinalizerTask(t, 9935, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: alt1Rel, Length: int64(len(p1)), CompletedLength: int64(len(p1)), Selected: true,
		})
		tk1.FinalizingPhase = task.FinalizingPhaseCommitted
		tk1.QueueOrder = 1
		tk2 := makeFinalizerTask(t, 9936, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(p2)), CompletedLength: int64(len(p2)), Selected: true,
		})
		tk2.FinalizingPhase = task.FinalizingPhaseNone
		tk2.QueueOrder = 2
		tk2.Options.AllowOverwrite = algebraic.Some(false)
		tk2.Options.AutoFileRenaming = algebraic.Some(true)
		seedRepoTask(t, ctx, repo, tk1)
		seedRepoTask(t, ctx, repo, tk2)

		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 2, newTLATrackedEngine(task.ProtocolHTTP))
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		got1 := waitTaskState(t, sched, clk, tk1.GID, task.StateCompleted)
		got2 := waitTaskState(t, sched, clk, tk2.GID, task.StateCompleted)
		if !got1.Files[0].RelPath.Equal(alt1Rel) || !got2.Files[0].RelPath.Equal(alt2Rel) {
			t.Fatalf("resolved = (%s, %s), want (%s, %s)", got1.Files[0].RelPath, got2.Files[0].RelPath, alt1Rel, alt2Rel)
		}
		if b1 := readFileMust(t, fs, targetDir, alt1Rel); !bytes.Equal(b1, p1) {
			t.Fatalf("tk1 payload mismatch: got %q, want %q", b1, p1)
		}
		if b2 := readFileMust(t, fs, targetDir, alt2Rel); !bytes.Equal(b2, p2) {
			t.Fatalf("tk2 payload mismatch: got %q, want %q", b2, p2)
		}
		assertFileExists(t, fs, tempDir, alt1Part, false)
		assertFileExists(t, fs, tempDir, alt2Part, false)
	})
}

func testBGFIN04LongPartSuffix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)

		const longValidPartSuffixLen = pathalg.MaxComponentBytes - pathalg.MinPartSuffixHeadroom
		longSuffix := "." + strings.Repeat("p", longValidPartSuffixLen-1)
		rel := mustDest(t, "long.bin", pathalg.LocalPathFlavorPOSIX)
		origPart, err := rel.WithSuffix(longSuffix)
		if err != nil {
			t.Fatalf("WithSuffix(longSuffix): %v", err)
		}
		payload := []byte("long-suffix-step0-payload")
		writeDurableFile(t, fs, targetDir, rel, []byte("pre-existing"))
		writeDurableFile(t, fs, tempDir, origPart, payload)

		tk := makeFinalizerTask(t, 9941, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true,
		})
		tk.FinalizingPhase = task.FinalizingPhaseNone
		seedRepoTask(t, ctx, repo, tk)

		fin, err := scheduler.NewFinalizer(fs, repo, clk, longSuffix)
		if err != nil {
			t.Fatalf("NewFinalizer(longSuffix): %v", err)
		}
		opts := defaultEffectiveOpts(t)
		opts.AutoFileRenaming = true
		opts.AllowOverwrite = false
		res, err := fin.Finalize(ctx, tk, opts)
		if err != nil {
			t.Fatalf("Finalize(longSuffix): %v", err)
		}
		wantResolved := mustDest(t, "long (1).bin", pathalg.LocalPathFlavorPOSIX)
		if len(res.FinalFiles) != 1 || !res.FinalFiles[0].RelPath.Equal(wantResolved) {
			t.Fatalf("FinalFiles = %+v, want %s", res.FinalFiles, wantResolved)
		}
		fallbackStep0 := mustDest(t, ".kakera-part-"+tk.GID.String()+"-1.part", pathalg.LocalPathFlavorPOSIX)
		if len(res.CleanupParts) != 1 || !res.CleanupParts[0].Equal(fallbackStep0) {
			t.Fatalf("CleanupParts = %v, want [%s]", res.CleanupParts, fallbackStep0)
		}
		if got := readFileMust(t, fs, targetDir, wantResolved); !bytes.Equal(got, payload) {
			t.Fatalf("delivered payload mismatch: got %q", got)
		}
	})
}

func TestRegression_BG_FIN_04_ConcurrentLegacyPhaseNoneAfterCallbacksFix(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, repo, tempDir, targetDir := makeSharedWorkDirFixture(t)
		now := clk.Now()

		origRel := mustDest(t, "legconc.bin", pathalg.LocalPathFlavorPOSIX)
		alt1Rel := mustDest(t, "legconc (1).bin", pathalg.LocalPathFlavorPOSIX)
		alt2Rel := mustDest(t, "legconc (2).bin", pathalg.LocalPathFlavorPOSIX)
		alt1Part, _ := alt1Rel.WithSuffix(".part")
		alt2Part, _ := alt2Rel.WithSuffix(".part")
		p1 := []byte("legacy-concurrent-1")
		p2 := []byte("legacy-concurrent-2")
		writeDurableFile(t, fs, targetDir, origRel, []byte("pre-existing"))
		writeDurableFile(t, fs, tempDir, alt1Part, p1)
		writeDurableFile(t, fs, tempDir, alt2Part, p2)

		seedCompletedTaskForRel(t, ctx, repo, 9960, tempDir, targetDir, alt1Rel, now)
		seedCompletedTaskForRel(t, ctx, repo, 9961, tempDir, targetDir, alt2Rel, now)

		tk1 := makeFinalizerTask(t, 9962, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(p1)), CompletedLength: int64(len(p1)), Selected: true,
		})
		tk1.FinalizingPhase = task.FinalizingPhaseNone
		tk1.Options.AllowOverwrite = algebraic.Some(false)
		tk1.Options.AutoFileRenaming = algebraic.Some(true)
		tk2 := makeFinalizerTask(t, 9963, algebraic.Some(tempDir), targetDir, task.TaskFile{
			Index: 1, RelPath: origRel, Length: int64(len(p2)), CompletedLength: int64(len(p2)), Selected: true,
		})
		tk2.FinalizingPhase = task.FinalizingPhaseNone
		tk2.Options.AllowOverwrite = algebraic.Some(false)
		tk2.Options.AutoFileRenaming = algebraic.Some(true)
		seedRepoTask(t, ctx, repo, tk1)
		seedRepoTask(t, ctx, repo, tk2)

		sched := newTLATestScheduler(t, repo, fs, clk, targetDir, 2, newTLATrackedEngine(task.ProtocolHTTP))
		defer func() { _ = sched.Shutdown(ctx) }()
		if err := sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}

		got1 := waitTaskState(t, sched, clk, tk1.GID, task.StateCompleted)
		got2 := waitTaskState(t, sched, clk, tk2.GID, task.StateCompleted)
		if got1.Files[0].RelPath.Equal(got2.Files[0].RelPath) {
			t.Fatalf("both tasks collided on %s", got1.Files[0].RelPath)
		}
		b1 := string(readFileMust(t, fs, targetDir, got1.Files[0].RelPath))
		b2 := string(readFileMust(t, fs, targetDir, got2.Files[0].RelPath))
		pair := map[string]bool{b1: true, b2: true}
		if len(pair) != 2 || !pair[string(p1)] || !pair[string(p2)] {
			t.Fatalf("delivered payloads = {%q, %q}, want {%q, %q}", b1, b2, p1, p2)
		}
		assertFileExists(t, fs, tempDir, alt1Part, false)
		assertFileExists(t, fs, tempDir, alt2Part, false)
	})
}

func TestRegression_BG_FIN_05_Step2RetryPreservesCopyingAndConverges(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("SameVolumeTransientStep2", func(t *testing.T) {
		runBGFIN05TransientStep2(t, false)
	})
	t.Run("CrossVolumeTransientStep2ThenStep6Retry", func(t *testing.T) {
		runBGFIN05TransientStep2(t, true)
	})
	t.Run("DeferredPauseDuringStep2Retry", testBGFIN05DeferredPauseDuringStep2Retry)
	t.Run("ShutdownBackground2sCapThenBootstrapRecoverySameVol", func(t *testing.T) {
		runBGFIN05ShutdownCapThenBootstrap(t, false)
	})
	t.Run("ShutdownBackground2sCapThenBootstrapRecoveryCrossVol", func(t *testing.T) {
		runBGFIN05ShutdownCapThenBootstrap(t, true)
	})
}

type step2CountedFaultRepo struct {
	ports.TaskRepo
	remainingStep2Fails atomic.Int32
	blockStep2          atomic.Bool
	step2Attempts       atomic.Int32
	step2Hit            chan struct{}
	failStep6Once       atomic.Bool
	step6Attempts       atomic.Int32
}

func (r *step2CountedFaultRepo) UpdateFinalizingPhase(
	ctx context.Context,
	id task.TaskID,
	phase task.FinalizingPhase,
	now time.Time,
) error {
	if phase == task.FinalizingPhaseCommitted {
		r.step2Attempts.Add(1)
		select {
		case r.step2Hit <- struct{}{}:
		default:
		}
		if r.blockStep2.Load() {
			return errors.New("persistent step2 db error")
		}
		if r.remainingStep2Fails.Add(-1) >= 0 {
			return errors.New("transient step2 db error")
		}
	}
	return r.TaskRepo.UpdateFinalizingPhase(ctx, id, phase, now)
}

func (r *step2CountedFaultRepo) UpdateTask(ctx context.Context, tk *task.Task) error {
	if tk.State == task.StateCompleted {
		r.step6Attempts.Add(1)
		if r.failStep6Once.CompareAndSwap(true, false) {
			return errors.New("transient step6 db error")
		}
	}
	return r.TaskRepo.UpdateTask(ctx, tk)
}

func makeBGFIN05Fixture(t *testing.T, crossVol bool) (
	clk *sim.SynctestClock,
	fs *sim.SimScopedFS,
	baseRepo *sim.SimTaskRepo,
	repo *step2CountedFaultRepo,
	tempDir, targetDir pathalg.LocalDir,
) {
	t.Helper()
	clk = sim.NewSynctestClock(time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC))
	fs = sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	baseRepo = sim.NewSimTaskRepo()
	t.Cleanup(func() { _ = baseRepo.Close() })
	repo = &step2CountedFaultRepo{
		TaskRepo: baseRepo,
		step2Hit: make(chan struct{}, 1),
	}
	tempDir = mustDir(t, "/shared/tmp", pathalg.LocalPathFlavorPOSIX)
	targetDir = mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
	if crossVol {
		fs.SetVolume(tempDir, "ssd")
		fs.SetVolume(targetDir, "hdd")
	}
	_ = fs.EnsureRoot(tempDir, 0o755)
	_ = fs.EnsureRoot(targetDir, 0o755)
	return clk, fs, baseRepo, repo, tempDir, targetDir
}

func newBGFIN05Scheduler(
	t *testing.T,
	repo ports.TaskRepo,
	fs *sim.SimScopedFS,
	clk ports.Clock,
	targetDir pathalg.LocalDir,
	eng ports.ProtocolEngine,
) *scheduler.Scheduler {
	t.Helper()
	sched, err := scheduler.New(scheduler.Config{
		Repo:                  repo,
		FS:                    fs,
		Clock:                 clk,
		Entropy:               sim.NewSeededRand(20261222),
		Engines:               []ports.ProtocolEngine{eng},
		DefaultTargetDir:      targetDir,
		ProgressFlushInterval: 50 * time.Millisecond,
		DuplicatePolicy:       scheduler.DuplicateAllow,
		StaticLayers: scheduler.StaticLayers{
			YAML: option.GlobalOptionLayer{MaxConcurrentDownloads: algebraic.Some(1)},
		},
	})
	if err != nil {
		t.Fatalf("scheduler.New: %v", err)
	}
	return sched
}

func runBGFIN05TransientStep2(t *testing.T, crossVol bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, baseRepo, repo, tempDir, targetDir := makeBGFIN05Fixture(t, crossVol)
		repo.remainingStep2Fails.Store(2)
		repo.failStep6Once.Store(crossVol)

		rel := mustDest(t, "step2-retry.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		payload := []byte("step2-transient-retry-payload")
		writeDurableFile(t, fs, tempDir, partRel, payload)

		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newBGFIN05Scheduler(t, repo, fs, clk, targetDir, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		tk := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/step2-retry.bin"},
			Options: option.TaskOptionLayer{TempDir: algebraic.Some(tempDir.Raw())},
		})
		sess := eng.waitSession(t, tk.GID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))
		sess.cb.OnCompleted()
		<-repo.step2Hit
		synctest.Wait()

		mid, err := baseRepo.GetTask(ctx, tk.ID)
		if err != nil || mid.State != task.StateFinalizing || mid.FinalizingPhase != task.FinalizingPhaseCopying {
			t.Fatalf("mid state = (%v, %v), want (finalizing, copying)", mid, err)
		}
		if crossVol {
			assertFileExists(t, fs, tempDir, partRel, true)
		}

		for range 10 {
			_ = clk.Sleep(ctx, 50*time.Millisecond)
			synctest.Wait()
		}
		got := waitTaskState(t, sched, clk, tk.GID, task.StateCompleted)
		if got.FinalizingPhase != task.FinalizingPhaseNone {
			t.Fatalf("FinalizingPhase = %q, want none", got.FinalizingPhase)
		}
		if got2 := repo.step2Attempts.Load(); got2 != 3 {
			t.Fatalf("step2Attempts = %d, want 3", got2)
		}
		if crossVol && repo.step6Attempts.Load() < 2 {
			t.Fatalf("expected Step-6 retry after Step-2 succeeded, step6Attempts=%d", repo.step6Attempts.Load())
		}
		if b := readFileMust(t, fs, targetDir, rel); !bytes.Equal(b, payload) {
			t.Fatalf("target payload mismatch: got %q, want %q", b, payload)
		}
		assertFileExists(t, fs, tempDir, partRel, false)
	})
}

func testBGFIN05DeferredPauseDuringStep2Retry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, baseRepo, repo, tempDir, targetDir := makeBGFIN05Fixture(t, true)
		repo.blockStep2.Store(true)

		rel := mustDest(t, "step2-pause.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		payload := []byte("step2-deferred-pause-payload")
		writeDurableFile(t, fs, tempDir, partRel, payload)

		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newBGFIN05Scheduler(t, repo, fs, clk, targetDir, eng)
		defer func() { _ = sched.Shutdown(ctx) }()

		tk := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/step2-pause.bin"},
			Options: option.TaskOptionLayer{TempDir: algebraic.Some(tempDir.Raw())},
		})
		sess := eng.waitSession(t, tk.GID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))
		sess.cb.OnCompleted()
		<-repo.step2Hit
		synctest.Wait()

		pauseDone, closePause := startAsyncControl(t, ctx, func(pctx context.Context) error {
			return sched.Pause(pctx, tk.GID, false)
		})
		defer closePause()
		assertChannelPending(t, pauseDone, "Pause must stay deferred during Step-2 retry")

		mid, err := baseRepo.GetTask(ctx, tk.ID)
		if err != nil || mid.State != task.StateFinalizing || mid.FinalizingPhase != task.FinalizingPhaseCopying {
			t.Fatalf("mid state during Pause = (%v, %v), want (finalizing, copying)", mid, err)
		}

		repo.blockStep2.Store(false)
		_ = clk.Sleep(ctx, 100*time.Millisecond)
		synctest.Wait()

		<-pauseDone
		got := waitTaskState(t, sched, clk, tk.GID, task.StateCompleted)
		if got.FinalizingPhase != task.FinalizingPhaseNone {
			t.Fatalf("FinalizingPhase = %q, want none", got.FinalizingPhase)
		}
		if b := readFileMust(t, fs, targetDir, rel); !bytes.Equal(b, payload) {
			t.Fatalf("target payload mismatch: got %q, want %q", b, payload)
		}
		assertFileExists(t, fs, tempDir, partRel, false)
	})
}

func runBGFIN05ShutdownCapThenBootstrap(t *testing.T, crossVol bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk, fs, baseRepo, repo, tempDir, targetDir := makeBGFIN05Fixture(t, crossVol)
		repo.blockStep2.Store(true)

		rel := mustDest(t, "step2-shutdown.bin", pathalg.LocalPathFlavorPOSIX)
		partRel, _ := rel.WithSuffix(".part")
		payload := []byte("step2-shutdown-cap-payload")
		writeDurableFile(t, fs, tempDir, partRel, payload)

		eng := newTLATrackedEngine(task.ProtocolHTTP)
		sched := newBGFIN05Scheduler(t, repo, fs, clk, targetDir, eng)

		tk := mustAddURI(t, ctx, sched, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/step2-shutdown.bin"},
			Options: option.TaskOptionLayer{TempDir: algebraic.Some(tempDir.Raw())},
		})
		sess := eng.waitSession(t, tk.GID)
		resolveSingleFileMeta(t, sess, rel, int64(len(payload)))
		sess.cb.OnCompleted()
		<-repo.step2Hit
		synctest.Wait()

		shutStart := clk.Now()
		if err := sched.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown(Background) err = %v, want nil", err)
		}
		if elapsed := clk.Since(shutStart); elapsed < 2*time.Second {
			t.Fatalf("Shutdown(Background) abandoned too early: elapsed=%v, want >= 2s", elapsed)
		}

		stored, err := baseRepo.GetTask(ctx, tk.ID)
		if err != nil || stored.State != task.StateFinalizing || stored.FinalizingPhase != task.FinalizingPhaseCopying {
			t.Fatalf("stored after Shutdown = (%v, %v), want (finalizing, copying)", stored, err)
		}
		if crossVol {
			assertFileExists(t, fs, tempDir, partRel, true)
		}
		if b := readFileMust(t, fs, targetDir, rel); !bytes.Equal(b, payload) {
			t.Fatalf("target payload missing after Shutdown: got %q", b)
		}

		repo.blockStep2.Store(false)
		sched2 := newTLATestScheduler(t, baseRepo, fs, clk, targetDir, 1, newTLATrackedEngine(task.ProtocolHTTP))
		defer func() { _ = sched2.Shutdown(ctx) }()
		if err := sched2.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		got := waitTaskState(t, sched2, clk, tk.GID, task.StateCompleted)
		if got.FinalizingPhase != task.FinalizingPhaseNone || !got.Files[0].RelPath.Equal(rel) {
			t.Fatalf("recovered task = (%s, %v), want (none, %s)", got.FinalizingPhase, got.Files, rel)
		}
		assertFileExists(t, fs, targetDir, mustDest(t, "step2-shutdown (1).bin", pathalg.LocalPathFlavorPOSIX), false)
		assertFileExists(t, fs, tempDir, partRel, false)
		if b := readFileMust(t, fs, targetDir, rel); !bytes.Equal(b, payload) {
			t.Fatalf("target payload mismatch after Bootstrap: got %q", b)
		}
	})
}
