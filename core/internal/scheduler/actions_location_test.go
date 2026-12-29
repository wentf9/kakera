package scheduler_test

import (
	"context"
	"errors"
	"io/fs"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

type repoUpdateHook struct {
	ports.TaskRepo
	failUpdate atomic.Bool
	updateErr  error
}

func (r *repoUpdateHook) UpdateTask(ctx context.Context, t *task.Task) error {
	if r.failUpdate.Load() {
		return r.updateErr
	}
	return r.TaskRepo.UpdateTask(ctx, t)
}

type blockingMoveFS struct {
	*moveHookFS
	mu      sync.Mutex
	entered chan struct{}
	release chan struct{}
	armed   bool
	err     error
}

func (f *blockingMoveFS) arm(entered, release chan struct{}, err error) {
	f.mu.Lock()
	f.entered, f.release, f.err, f.armed = entered, release, err, true
	f.mu.Unlock()
}

func (f *blockingMoveFS) blockIfArmed() error {
	f.mu.Lock()
	armed := f.armed
	entered, release, retErr := f.entered, f.release, f.err
	if armed {
		f.armed = false
	}
	f.mu.Unlock()
	if armed && entered != nil {
		close(entered)
		<-release
		if retErr != nil {
			return retErr
		}
	}
	return nil
}

func (f *blockingMoveFS) EnsureRoot(dir pathalg.LocalDir, perm fs.FileMode) error {
	if err := f.blockIfArmed(); err != nil {
		return err
	}
	return f.moveHookFS.EnsureRoot(dir, perm)
}

func (f *blockingMoveFS) WithRoot(dir pathalg.LocalDir, fn func(root ports.RootHandle) error) error {
	if err := f.blockIfArmed(); err != nil {
		return err
	}
	return f.moveHookFS.WithRoot(dir, fn)
}

func TestMoveLocation_CompletedSameVolumeSameDirAndGuards(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		env := newDeleteTestEnv(t, flavor, nil, nil, nil)
		defer env.close(t)

		done := env.seedPersistedTask(t, 1, task.StateCompleted, true, []string{"show/ep1.mkv", "show/ep2.mkv"}, nil)
		removed := env.seedPersistedTask(t, 2, task.StateRemoved, false, []string{"r.bin"}, nil)
		finalizing := env.seedPersistedTask(t, 3, task.StateFinalizing, false, []string{"f.bin"}, nil)
		verifying := env.seedPersistedTask(t, 4, task.StateVerifying, false, []string{"v.bin"}, nil)

		var zeroID task.TaskID
		if _, err := env.sched.MoveLocation(ctx, zeroID, scheduler.MoveLocationRequest{Dir: "/mnt/new"}); !errors.Is(err, scheduler.ErrNotFound) {
			t.Fatalf("zero id err = %v, want ErrNotFound", err)
		}
		if _, err := env.sched.MoveLocation(ctx, done.ID, scheduler.MoveLocationRequest{Dir: "relative/bad"}); !errors.Is(err, scheduler.ErrInvalidPath) {
			t.Fatalf("bad dir err = %v, want ErrInvalidPath", err)
		}
		if _, err := env.sched.MoveLocation(ctx, finalizing.ID, scheduler.MoveLocationRequest{Dir: "/mnt/new"}); !errors.Is(err, scheduler.ErrNotInterruptible) {
			t.Fatalf("finalizing err = %v, want ErrNotInterruptible", err)
		}
		if _, err := env.sched.MoveLocation(ctx, removed.ID, scheduler.MoveLocationRequest{Dir: "/mnt/new"}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("removed err = %v, want ErrIllegalState", err)
		}
		if _, err := env.sched.MoveLocation(ctx, verifying.ID, scheduler.MoveLocationRequest{Dir: "/mnt/new"}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("verifying err = %v, want ErrIllegalState", err)
		}

		// Same-dir idempotent call pins Options.Dir without disk I/O.
		same, err := env.sched.MoveLocation(ctx, done.ID, scheduler.MoveLocationRequest{Dir: env.target.Raw(), MoveFiles: true})
		if err != nil {
			t.Fatalf("same-dir MoveLocation: %v", err)
		}
		if raw, ok := same.Options.Dir.Get(); !ok || raw != env.target.Raw() {
			t.Fatalf("same-dir Options.Dir = (%q, %v), want %q", raw, ok, env.target.Raw())
		}

		// Move finalized multi-file task to a new same-volume directory.
		ep1 := mustDest(t, "show/ep1.mkv", flavor)
		ep2 := mustDest(t, "show/ep2.mkv", flavor)
		writeDurableFile(t, env.fs, env.target, ep1, []byte("e1"))
		writeDurableFile(t, env.fs, env.target, ep2, []byte("e2"))

		dstRaw := "/mnt/library"
		dstDir := mustDir(t, dstRaw, flavor)
		moved, err := env.sched.MoveLocation(ctx, done.ID, scheduler.MoveLocationRequest{Dir: dstRaw, MoveFiles: true})
		if err != nil {
			t.Fatalf("MoveLocation completed: %v", err)
		}
		if !moved.TargetDir.Equal(dstDir) {
			t.Fatalf("TargetDir = %q, want %q", moved.TargetDir.Raw(), dstRaw)
		}
		if raw, ok := moved.Options.Dir.Get(); !ok || raw != dstRaw {
			t.Fatalf("Options.Dir = (%q, %v), want %q", raw, ok, dstRaw)
		}
		assertFileExists(t, env.fs, dstDir, ep1, true)
		assertFileExists(t, env.fs, dstDir, ep2, true)
		assertFileExists(t, env.fs, env.target, ep1, false)
		assertFileExists(t, env.fs, env.target, mustDest(t, "show", flavor), false)
	})
}

func TestMoveLocation_CrossVolumeAndDBFailureRollback(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		dbFault := errors.New("sqlite busy")
		var repoWrap *repoUpdateHook
		var xvol atomic.Bool

		env := newDeleteTestEnv(
			t, flavor,
			func(base *sim.SimTaskRepo) ports.TaskRepo {
				repoWrap = &repoUpdateHook{TaskRepo: base, updateErr: dbFault}
				return repoWrap
			},
			func(base *sim.SimScopedFS) ports.ScopedRootFS {
				return &moveHookFS{
					base: base,
					renameAcrossErr: func(pathalg.LocalDir, pathalg.LocalRootedDest, pathalg.LocalDir, pathalg.LocalRootedDest) error {
						if xvol.Load() {
							return ports.ErrCrossVolume
						}
						return nil
					},
				}
			},
			nil,
		)
		defer env.close(t)

		tk := env.seedPersistedTask(t, 10, task.StateCompleted, true, []string{"sub/movie.mkv"}, nil)
		rel := mustDest(t, "sub/movie.mkv", flavor)
		writeDurableFile(t, env.fs, env.target, rel, []byte("video-bytes"))

		dstA := mustDir(t, "/mnt/vol-a", flavor)
		// 1. Same-volume DB failure -> reverse rename back to env.target.
		repoWrap.failUpdate.Store(true)
		if _, err := env.sched.MoveLocation(ctx, tk.ID, scheduler.MoveLocationRequest{Dir: dstA.Raw(), MoveFiles: true}); !errors.Is(err, dbFault) {
			t.Fatalf("same-vol DB fail err = %v, want dbFault", err)
		}
		assertFileExists(t, env.fs, env.target, rel, true)
		assertFileExists(t, env.fs, dstA, rel, false)

		// 2. Cross-volume DB failure -> delete copied dst file, keep source intact.
		xvol.Store(true)
		if _, err := env.sched.MoveLocation(ctx, tk.ID, scheduler.MoveLocationRequest{Dir: dstA.Raw(), MoveFiles: true}); !errors.Is(err, dbFault) {
			t.Fatalf("cross-vol DB fail err = %v, want dbFault", err)
		}
		assertFileExists(t, env.fs, env.target, rel, true)
		assertFileExists(t, env.fs, dstA, rel, false)
		assertFileExists(t, env.fs, dstA, mustDest(t, "sub", flavor), false)

		// 3. Cross-volume DB success -> copies to dstA, removes source + empty parent dir.
		repoWrap.failUpdate.Store(false)
		moved, err := env.sched.MoveLocation(ctx, tk.ID, scheduler.MoveLocationRequest{Dir: dstA.Raw(), MoveFiles: true})
		if err != nil || !moved.TargetDir.Equal(dstA) {
			t.Fatalf("cross-vol success got=%+v err=%v", moved, err)
		}
		if got := readLocationFileMust(t, env.fs, dstA, rel); got != "video-bytes" {
			t.Fatalf("dst content = %q", got)
		}
		assertFileExists(t, env.fs, env.target, rel, false)
		assertFileExists(t, env.fs, env.target, mustDest(t, "sub", flavor), false)
	})
}

func TestMoveLocation_PartialNoProgressMoveFilesFalseAndTempDir(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		env := newDeleteTestEnv(t, flavor, nil, nil, nil)
		defer env.close(t)

		// 1. Partial task with TempDir=None & progress moves existing .part files.
		partial := env.seedPersistedTask(t, 20, task.StatePaused, false, []string{"dl/part.bin"}, nil)
		partial.TempDir = algebraic.None[pathalg.LocalDir]()
		partial.Progress.TotalLength = 12
		partial.Progress.CompletedLength = 6
		if err := env.repo.UpdateTask(ctx, partial); err != nil {
			t.Fatal(err)
		}
		partDest := mustDest(t, "dl/part.bin.part", flavor)
		writeDurableFile(t, env.fs, env.target, partDest, []byte("half"))
		dst1 := mustDir(t, "/mnt/partial-dst", flavor)
		if _, err := env.sched.MoveLocation(ctx, partial.ID, scheduler.MoveLocationRequest{Dir: dst1.Raw(), MoveFiles: true}); err != nil {
			t.Fatalf("partial move: %v", err)
		}
		assertFileExists(t, env.fs, dst1, partDest, true)
		assertFileExists(t, env.fs, env.target, partDest, false)

		// 2. TempDir=Some partial task leaves .part in TempDir and updates TargetDir only.
		withTemp := env.seedPersistedTask(t, 21, task.StatePaused, false, []string{"temp.bin"}, nil)
		withTemp.Progress.TotalLength = 12
		withTemp.Progress.CompletedLength = 4
		if err := env.repo.UpdateTask(ctx, withTemp); err != nil {
			t.Fatal(err)
		}
		tempPart := mustDest(t, "temp.bin.part", flavor)
		writeDurableFile(t, env.fs, env.work, tempPart, []byte("work"))
		dst2 := mustDir(t, "/mnt/temp-dst", flavor)
		movedTemp, err := env.sched.MoveLocation(ctx, withTemp.ID, scheduler.MoveLocationRequest{Dir: dst2.Raw(), MoveFiles: true})
		if err != nil || !movedTemp.TargetDir.Equal(dst2) {
			t.Fatalf("tempDir move got=%+v err=%v", movedTemp, err)
		}
		assertFileExists(t, env.fs, env.work, tempPart, true)
		assertFileExists(t, env.fs, dst2, tempPart, false)

		// 3. MoveFiles=false repoints metadata even when target already exists in dstDir.
		repoint := env.seedPersistedTask(t, 22, task.StateCompleted, true, []string{"already.bin"}, nil)
		already := mustDest(t, "already.bin", flavor)
		dst3 := mustDir(t, "/mnt/repoint", flavor)
		if err := env.fs.EnsureRoot(dst3, 0o755); err != nil {
			t.Fatal(err)
		}
		writeDurableFile(t, env.fs, env.target, already, []byte("old"))
		writeDurableFile(t, env.fs, dst3, already, []byte("preexisting"))
		if _, err := env.sched.MoveLocation(ctx, repoint.ID, scheduler.MoveLocationRequest{Dir: dst3.Raw(), MoveFiles: false}); err != nil {
			t.Fatalf("MoveFiles=false: %v", err)
		}
		assertFileExists(t, env.fs, env.target, already, true)
		if got := readLocationFileMust(t, env.fs, dst3, already); got != "preexisting" {
			t.Fatalf("dst3 overwritten: %q", got)
		}

		// 4. Zero-progress paused task updates TargetDir without touching files in oldDir.
		noProg := env.seedPersistedTask(t, 23, task.StatePaused, false, []string{"untouched.bin"}, nil)
		noProg.TempDir = algebraic.None[pathalg.LocalDir]()
		noProg.Files[0].CompletedLength = 0
		if err := env.repo.UpdateTask(ctx, noProg); err != nil {
			t.Fatal(err)
		}
		untouchedPart := mustDest(t, "untouched.bin.part", flavor)
		writeDurableFile(t, env.fs, env.target, untouchedPart, []byte("other"))
		dst4 := mustDir(t, "/mnt/noprog", flavor)
		if _, err := env.sched.MoveLocation(ctx, noProg.ID, scheduler.MoveLocationRequest{Dir: dst4.Raw(), MoveFiles: true}); err != nil {
			t.Fatalf("no-progress move: %v", err)
		}
		assertFileExists(t, env.fs, env.target, untouchedPart, true)
		assertFileExists(t, env.fs, dst4, untouchedPart, false)
	})
}

func TestMoveLocation_ActiveSeedingAutoResumeAndPauseAll(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		var stopEntered atomic.Bool
		releaseStop := make(chan struct{})
		eng := &gatedStopEngine{
			proto:       task.ProtocolBitTorrent,
			schemes:     []string{"magnet:"},
			stopEntered: &stopEntered,
			releaseStop: releaseStop,
		}
		env := newDeleteTestEnv(t, flavor, nil, nil, eng)
		defer env.close(t)

		seeding := env.seedPersistedTask(t, 30, task.StateSeeding, true, []string{"seed.mkv"}, nil)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "seed.mkv", flavor), []byte("seed-data"))
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, seeding.ID, task.StateSeeding)
		synctest.Wait()

		// AutoResume=false on active/seeding task fails with ErrIllegalState.
		dst1 := mustDir(t, "/mnt/seed-dst1", flavor)
		if _, err := env.sched.MoveLocation(ctx, seeding.ID, scheduler.MoveLocationRequest{
			Dir: dst1.Raw(), MoveFiles: true, AutoResume: false,
		}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("AutoResume=false err = %v, want ErrIllegalState", err)
		}

		// AutoResume=true pauses, drains, moves finalized file, and resumes seeding in dst1.
		resCh := make(chan error, 1)
		n1 := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.MoveLocation(c, seeding.ID, scheduler.MoveLocationRequest{
				Dir: dst1.Raw(), MoveFiles: true, AutoResume: true,
			})
			resCh <- err
			return nil
		})
		defer func() { _ = n1.Close() }()
		synctest.Wait()
		if !stopEntered.Load() {
			t.Fatal("expected seeding session pause/stop to start")
		}
		close(releaseStop)
		synctest.Wait()
		if err := <-resCh; err != nil {
			t.Fatalf("seeding AutoResume move: %v", err)
		}
		assertFileExists(t, env.fs, dst1, mustDest(t, "seed.mkv", flavor), true)
		assertFileExists(t, env.fs, env.target, mustDest(t, "seed.mkv", flavor), false)
		waitTaskState(t, env.sched, env.clk, seeding.ID, task.StateSeeding)
		synctest.Wait()

		// PauseAll while draining suppresses resumeAfter so task stays Paused after move.
		stopEntered.Store(false)
		releaseStop2 := make(chan struct{})
		eng.releaseStop = releaseStop2
		dst2 := mustDir(t, "/mnt/seed-dst2", flavor)
		resCh2 := make(chan error, 1)
		n2 := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.MoveLocation(c, seeding.ID, scheduler.MoveLocationRequest{
				Dir: dst2.Raw(), MoveFiles: true, AutoResume: true,
			})
			resCh2 <- err
			return nil
		})
		defer func() { _ = n2.Close() }()
		synctest.Wait()
		if err := env.sched.PauseAll(ctx, false); err != nil {
			t.Fatalf("PauseAll: %v", err)
		}
		close(releaseStop2)
		synctest.Wait()
		if err := <-resCh2; err != nil {
			t.Fatalf("move during PauseAll: %v", err)
		}
		got, err := env.sched.GetTask(ctx, seeding.ID)
		if err != nil || got.State != task.StatePaused || !got.TargetDir.Equal(dst2) {
			t.Fatalf("after PauseAll move got state=%v dir=%q err=%v", got.State, got.TargetDir.Raw(), err)
		}
	})
}

func TestMoveLocation_ConflictConcurrentExclusionAndShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		entered := make(chan struct{})
		release := make(chan struct{})
		var gateFS *blockingMoveFS

		env := newDeleteTestEnv(
			t, flavor, nil,
			func(base *sim.SimScopedFS) ports.ScopedRootFS {
				gateFS = &blockingMoveFS{
					moveHookFS: &moveHookFS{base: base},
				}
				return gateFS
			},
			nil,
		)

		dstDir := mustDir(t, "/mnt/shared-dst", flavor)
		owner := env.seedPersistedTask(t, 40, task.StateCompleted, true, []string{"clash.bin"}, nil)
		owner.TargetDir = dstDir
		if err := env.repo.UpdateTask(ctx, owner); err != nil {
			t.Fatal(err)
		}
		mover := env.seedPersistedTask(t, 41, task.StateCompleted, true, []string{"clash.bin"}, nil)
		if _, err := env.sched.MoveLocation(ctx, mover.ID, scheduler.MoveLocationRequest{
			Dir: dstDir.Raw(), MoveFiles: true,
		}); !errors.Is(err, scheduler.ErrFileConflict) {
			t.Fatalf("protected slot conflict err = %v, want ErrFileConflict", err)
		}

		// Start an in-flight move on a paused task and verify all mutators reject with ErrIllegalState.
		catName, _ := task.ParseCategoryName("movies")
		if _, err := env.sched.CreateCategory(ctx, catName, option.CategoryOptions{}); err != nil {
			t.Fatal(err)
		}
		tagName, _ := task.ParseTagName("hd")
		paused := env.seedPersistedTask(t, 42, task.StatePaused, false, []string{"moving.bin"}, nil)
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}

		moveDst := mustDir(t, "/mnt/in-flight-dst", flavor)
		if err := env.fs.EnsureRoot(moveDst, 0o755); err != nil {
			t.Fatal(err)
		}
		gateFS.arm(entered, release, nil)
		moveDone := make(chan error, 1)
		n := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.MoveLocation(c, paused.ID, scheduler.MoveLocationRequest{
				Dir: moveDst.Raw(), MoveFiles: false,
			})
			moveDone <- err
			return nil
		})
		defer func() { _ = n.Close() }()
		<-entered

		assertMutatorsBlockedDuringMove(t, ctx, env.sched, paused.ID, moveDst.Raw(), catName, tagName)

		// ResumeAll skips moving tasks without error.
		if err := env.sched.ResumeAll(ctx); err != nil {
			t.Fatalf("ResumeAll during move: %v", err)
		}

		// Shutdown drains the in-flight move cleanly before closing.
		shutDone := make(chan error, 1)
		nShut := spawnTest(t, func(c context.Context) error {
			shutDone <- env.sched.Shutdown(c)
			return nil
		})
		defer func() { _ = nShut.Close() }()
		synctest.Wait()
		close(release)
		synctest.Wait()

		if err := <-moveDone; err != nil {
			t.Fatalf("in-flight move during shutdown: %v", err)
		}
		if err := <-shutDone; err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		_ = env.repo.Close()
	})
}

func assertMutatorsBlockedDuringMove(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	id task.TaskID,
	dir string,
	cat task.CategoryName,
	tag task.TagName,
) {
	t.Helper()
	if _, err := sched.MoveLocation(ctx, id, scheduler.MoveLocationRequest{Dir: dir}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent MoveLocation err = %v, want ErrIllegalState", err)
	}
	if _, err := sched.RenameTask(ctx, id, "blocked"); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent RenameTask err = %v, want ErrIllegalState", err)
	}
	if err := sched.Resume(ctx, id); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent Resume err = %v, want ErrIllegalState", err)
	}
	if err := sched.PatchOptions(ctx, id, option.TaskOptionsPatch{MaxTries: algebraic.SetPatch(3)}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent PatchOptions err = %v, want ErrIllegalState", err)
	}
	if err := sched.SetFilePriorities(ctx, id, map[int]int{0: 1}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent SetFilePriorities err = %v, want ErrIllegalState", err)
	}
	if err := sched.Recheck(ctx, id); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent Recheck err = %v, want ErrIllegalState", err)
	}
	if _, err := sched.Remove(ctx, id, scheduler.RemoveOptions{}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent Remove err = %v, want ErrIllegalState", err)
	}
	if _, err := sched.Remove(ctx, id, scheduler.RemoveOptions{Force: true}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent Remove(Force) err = %v, want ErrIllegalState", err)
	}
	if _, err := sched.SetTaskCategory(ctx, id, algebraic.Some(cat)); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent SetTaskCategory err = %v, want ErrIllegalState", err)
	}
	if _, err := sched.SetTaskTags(ctx, id, []task.TagName{tag}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent SetTaskTags err = %v, want ErrIllegalState", err)
	}
	if err := sched.UpdateURIs(ctx, id, []string{"https://example.com/new"}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent UpdateURIs err = %v, want ErrIllegalState", err)
	}
}

func TestMoveLocation_QueuedMoveRejectedOnShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		var stopEntered atomic.Bool
		releaseStop := make(chan struct{})
		eng := &gatedStopEngine{
			proto:       task.ProtocolBitTorrent,
			schemes:     []string{"magnet:"},
			stopEntered: &stopEntered,
			releaseStop: releaseStop,
		}
		env := newDeleteTestEnv(t, flavor, nil, nil, eng)

		seeding := env.seedPersistedTask(t, 50, task.StateSeeding, true, []string{"q.mkv"}, nil)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "q.mkv", flavor), []byte("queued"))
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, seeding.ID, task.StateSeeding)
		synctest.Wait()

		moveErrCh := make(chan error, 1)
		nMove := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.MoveLocation(c, seeding.ID, scheduler.MoveLocationRequest{
				Dir: "/mnt/queued-dst", MoveFiles: true, AutoResume: true,
			})
			moveErrCh <- err
			return nil
		})
		defer func() { _ = nMove.Close() }()
		synctest.Wait()
		if !stopEntered.Load() {
			t.Fatal("expected session stop to be in progress")
		}

		// Shutdown while move is still queued waiting on session drain -> rejected immediately with ErrSchedulerClosed.
		shutErrCh := make(chan error, 1)
		nShut := spawnTest(t, func(c context.Context) error {
			shutErrCh <- env.sched.Shutdown(c)
			return nil
		})
		defer func() { _ = nShut.Close() }()
		synctest.Wait()
		if err := <-moveErrCh; !errors.Is(err, scheduler.ErrSchedulerClosed) {
			t.Fatalf("queued move on shutdown err = %v, want ErrSchedulerClosed", err)
		}
		close(releaseStop)
		synctest.Wait()
		if err := <-shutErrCh; err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "q.mkv", flavor), true)
		_ = env.repo.Close()
	})
}

func TestMoveLocation_PendingFailureAndPauseReleasesQueueSlot(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		entered := make(chan struct{})
		release := make(chan struct{})
		moveFault := errors.New("ensure root failed")
		eng := &gatedStopEngine{proto: task.ProtocolHTTP, schemes: []string{"https://"}}
		var gateFS *blockingMoveFS
		env := newDeleteTestEnv(t, flavor, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			gateFS = &blockingMoveFS{
				moveHookFS: &moveHookFS{base: base},
			}
			return gateFS
		}, eng)
		defer env.close(t)

		if err := applyGlobalOptsMutate(t, ctx, env.sched, func(s *scheduler.GlobalRuntimeSnapshot) {
			s.Options.MaxConcurrentDownloads = 1
		}); err != nil {
			t.Fatal(err)
		}
		t1 := env.seedPersistedTask(t, 60, task.StatePending, false, []string{"t1.bin"}, nil)
		t2 := env.seedPersistedTask(t, 61, task.StatePending, false, []string{"t2.bin"}, nil)
		t3 := env.seedPersistedTask(t, 62, task.StatePending, false, []string{"t3.bin"}, nil)
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, t1.ID, task.StateResolving)
		synctest.Wait()

		if err := env.fs.EnsureRoot(mustDir(t, "/mnt/fail-pending", flavor), 0o755); err != nil {
			t.Fatal(err)
		}
		gateFS.arm(entered, release, moveFault)
		// Start a move on pending t2 (blocked mid-worker), then pause t1 so t2 reserves the open slot.
		moveErrCh := make(chan error, 1)
		nMove := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.MoveLocation(c, t2.ID, scheduler.MoveLocationRequest{
				Dir: "/mnt/fail-pending", MoveFiles: false,
			})
			moveErrCh <- err
			return nil
		})
		defer func() { _ = nMove.Close() }()
		<-entered

		if err := env.sched.Pause(ctx, t1.ID, true); err != nil {
			t.Fatalf("Pause t1: %v", err)
		}
		synctest.Wait()
		// t2 holds the reserved slot, so t3 stays Pending until t2 pauses.
		got3, err := env.sched.GetTask(ctx, t3.ID)
		if err != nil || got3.State != task.StatePending {
			t.Fatalf("t3 state = %v (err=%v), want StatePending while t2 reserves slot", got3.State, err)
		}
		// Pausing moving pending t2 must wake queued t3 behind its reserved slot!
		if err := env.sched.Pause(ctx, t2.ID, false); err != nil {
			t.Fatalf("Pause moving pending t2: %v", err)
		}
		waitTaskState(t, env.sched, env.clk, t3.ID, task.StateResolving)
		close(release)
		synctest.Wait()
		if err := <-moveErrCh; !errors.Is(err, moveFault) {
			t.Fatalf("t2 failed move err = %v, want moveFault", err)
		}
		assertFailedPendingMoveWakesQueue(t, ctx, env, gateFS, t3.ID, moveFault)
	})
}

func assertFailedPendingMoveWakesQueue(
	t *testing.T,
	ctx context.Context,
	env *deleteTestEnv,
	gateFS *blockingMoveFS,
	activeID task.TaskID,
	moveFault error,
) {
	t.Helper()
	t4 := env.seedPersistedTask(t, 63, task.StatePending, false, []string{"fail-pend.bin"}, nil)
	if err := env.sched.Bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	if err := env.fs.EnsureRoot(mustDir(t, "/mnt/pend-fail", pathalg.LocalPathFlavorPOSIX), 0o755); err != nil {
		t.Fatal(err)
	}
	entered2, release2 := make(chan struct{}), make(chan struct{})
	gateFS.arm(entered2, release2, moveFault)

	moveErrCh := make(chan error, 1)
	nMove := spawnTest(t, func(c context.Context) error {
		_, err := env.sched.MoveLocation(c, t4.ID, scheduler.MoveLocationRequest{
			Dir: "/mnt/pend-fail", MoveFiles: false,
		})
		moveErrCh <- err
		return nil
	})
	defer func() { _ = nMove.Close() }()
	<-entered2

	// Free slot while t4 is moving -> t4 stays Pending; once its move fails, finishFileMove must wake t4.
	if err := env.sched.Pause(ctx, activeID, true); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	got4, err := env.sched.GetTask(ctx, t4.ID)
	if err != nil || got4.State != task.StatePending {
		t.Fatalf("t4 while moving state=%v err=%v, want StatePending", got4.State, err)
	}
	close(release2)
	synctest.Wait()
	if err := <-moveErrCh; !errors.Is(err, moveFault) {
		t.Fatalf("t4 move err = %v, want moveFault", err)
	}
	waitTaskState(t, env.sched, env.clk, t4.ID, task.StateResolving)
}

func TestMoveLocation_ReservesFinalizerSlotsDuringInFlightMove(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		entered := make(chan struct{})
		release := make(chan struct{})
		env := newDeleteTestEnv(t, flavor, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			return &blockingMoveFS{
				moveHookFS: &moveHookFS{base: base},
				entered:    entered,
				release:    release,
				armed:      true,
			}
		}, nil)
		defer env.close(t)

		dstDir := mustDir(t, "/mnt/fin-race", flavor)
		rel := mustDest(t, "race.mkv", flavor)
		mover := env.seedPersistedTask(t, 70, task.StateCompleted, true, []string{"race.mkv"}, nil)
		writeDurableFile(t, env.fs, env.target, rel, []byte("from-mover"))

		moveDone := make(chan error, 1)
		nMove := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.MoveLocation(c, mover.ID, scheduler.MoveLocationRequest{
				Dir: dstDir.Raw(), MoveFiles: true,
			})
			moveDone <- err
			return nil
		})
		defer func() { _ = nMove.Close() }()
		<-entered

		// While mover is in-flight (dstDir/race.mkv not written yet), Task B downloads & tries to finalize into dstDir/race.mkv.
		added, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"https://example.com/race.mkv"},
			Options: option.TaskOptions{
				Dir:              algebraic.Some(dstDir.Raw()),
				Out:              algebraic.Some("race.mkv"),
				AllowOverwrite:   algebraic.Some(false),
				AutoFileRenaming: algebraic.Some(false),
			},
		})
		if err != nil {
			t.Fatalf("AddURI competitor: %v", err)
		}
		waitTaskState(t, env.sched, env.clk, added.ID, task.StateError)

		gotB, err := env.sched.GetTask(ctx, added.ID)
		if err != nil || gotB.ErrorKind != task.ErrorFileConflict {
			t.Fatalf("competitor finalizer got state=%v kind=%v err=%v, want ErrorFileConflict", gotB.State, gotB.ErrorKind, err)
		}

		close(release)
		synctest.Wait()
		if err := <-moveDone; err != nil {
			t.Fatalf("mover MoveLocation: %v", err)
		}
		if got := readLocationFileMust(t, env.fs, dstDir, rel); got != "from-mover" {
			t.Fatalf("dst content = %q, want from-mover", got)
		}
	})
}

func TestMoveLocation_TerminalTaskReloadsFreshCategoryAfterDeleteCategory(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		entered := make(chan struct{})
		release := make(chan struct{})
		env := newDeleteTestEnv(t, flavor, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			return &blockingMoveFS{
				moveHookFS: &moveHookFS{base: base},
				entered:    entered,
				release:    release,
				armed:      true,
			}
		}, nil)
		defer env.close(t)

		catName, _ := task.ParseCategoryName("shows")
		if _, err := env.sched.CreateCategory(ctx, catName, option.CategoryOptions{}); err != nil {
			t.Fatal(err)
		}
		done := env.seedPersistedTask(t, 80, task.StateCompleted, true, []string{"ep.mkv"}, nil)
		done.Category = algebraic.Some(catName)
		if err := env.repo.UpdateTask(ctx, done); err != nil {
			t.Fatal(err)
		}
		writeDurableFile(t, env.fs, env.target, mustDest(t, "ep.mkv", flavor), []byte("ep"))

		dstDir := mustDir(t, "/mnt/shows-new", flavor)
		type moveRes struct {
			tk  *task.Task
			err error
		}
		resCh := make(chan moveRes, 1)
		nMove := spawnTest(t, func(c context.Context) error {
			tk, err := env.sched.MoveLocation(c, done.ID, scheduler.MoveLocationRequest{
				Dir: dstDir.Raw(), MoveFiles: true,
			})
			resCh <- moveRes{tk: tk, err: err}
			return nil
		})
		defer func() { _ = nMove.Close() }()
		<-entered

		// DeleteCategory clears done.Category in SQLite while the terminal task move is in flight.
		if _, err := env.sched.DeleteCategory(ctx, catName); err != nil {
			t.Fatalf("DeleteCategory: %v", err)
		}
		close(release)
		synctest.Wait()

		res := <-resCh
		if res.err != nil {
			t.Fatalf("MoveLocation after DeleteCategory: %v", res.err)
		}
		if res.tk.Category.IsSome() {
			t.Fatalf("returned task revived deleted category: %v", res.tk.Category)
		}
		reloaded, err := env.sched.GetTask(ctx, done.ID)
		if err != nil || !reloaded.TargetDir.Equal(dstDir) || reloaded.Category.IsSome() {
			t.Fatalf("reloaded terminal task dir=%q cat=%v err=%v", reloaded.TargetDir.Raw(), reloaded.Category, err)
		}
	})
}

func TestMoveLocation_AtomicResumeErrorPausedSameDirAndNoOpStates(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		var stopEntered atomic.Bool
		closedRelease := make(chan struct{})
		close(closedRelease)
		eng := &gatedStopEngine{
			proto:       task.ProtocolBitTorrent,
			schemes:     []string{"magnet:"},
			stopEntered: &stopEntered,
			releaseStop: closedRelease,
		}
		env := newDeleteTestEnv(t, flavor, nil, nil, eng)
		defer env.close(t)

		// 1-2. StateError tasks (new dir + sameDir with Options.Dir unset).
		errMissing := seedErrorTaskWithNotFound(t, ctx, env, 90, "ep01.mkv", "bt: seeding file missing: ep01.mkv")
		errSameDir := seedErrorTaskWithNotFound(t, ctx, env, 91, "same.mkv", "missing")

		// 3-7. Paused, stay-stopped, completed, seeding, and slot-blocked pending tasks.
		pausedNew := env.seedPersistedTask(t, 92, task.StatePaused, true, []string{"p1.mkv"}, nil)
		pausedSame := env.seedPersistedTask(t, 93, task.StatePaused, true, []string{"p2.mkv"}, nil)
		errStay := env.seedPersistedTask(t, 94, task.StateError, true, []string{"stay-err.mkv"}, nil)
		pausedStay := env.seedPersistedTask(t, 95, task.StatePaused, true, []string{"stay-paused.mkv"}, nil)
		completed := env.seedPersistedTask(t, 96, task.StateCompleted, true, []string{"done.mkv"}, nil)
		seeding := env.seedPersistedTask(t, 97, task.StateSeeding, true, []string{"seed.mkv"}, nil)

		if err := applyGlobalOptsMutate(t, ctx, env.sched, func(s *scheduler.GlobalRuntimeSnapshot) {
			s.Options.MaxConcurrentDownloads = 1
		}); err != nil {
			t.Fatal(err)
		}
		blocker := env.seedPersistedTask(t, 98, task.StatePending, false, []string{"blocker.mkv"}, nil)
		pending := env.seedPersistedTask(t, 99, task.StatePending, false, []string{"queued.mkv"}, nil)

		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, seeding.ID, task.StateSeeding)
		waitTaskState(t, env.sched, env.clk, blocker.ID, task.StateResolving)
		synctest.Wait()

		assertAtomicResumeErrorTasks(t, ctx, env, flavor, errMissing.ID, errSameDir.ID)
		assertAtomicResumePausedTasks(t, ctx, env, flavor, pausedNew.ID, pausedSame.ID)
		assertAtomicResumeNoOpAndStayStopped(t, ctx, env, flavor, errStay.ID, pausedStay.ID, completed.ID, pending.ID, seeding.ID)
	})
}

func seedErrorTaskWithNotFound(t *testing.T, ctx context.Context, env *deleteTestEnv, id uint64, relPath, msg string) *task.Task {
	t.Helper()
	tk := env.seedPersistedTask(t, id, task.StateError, true, []string{relPath}, nil)
	tk.ErrorKind = task.ErrorNotFound
	tk.ErrorMessage = msg
	if err := env.repo.UpdateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}
	return tk
}

func assertAtomicResumeErrorTasks(t *testing.T, ctx context.Context, env *deleteTestEnv, flavor pathalg.LocalPathFlavor, errMissingID, errSameDirID task.TaskID) {
	t.Helper()
	// Error -> new dir + Resume=true
	dstErr := mustDir(t, "/mnt/err-resumed", flavor)
	if err := env.fs.EnsureRoot(dstErr, 0o755); err != nil {
		t.Fatal(err)
	}
	gotErr, err := env.sched.MoveLocation(ctx, errMissingID, scheduler.MoveLocationRequest{
		Dir: dstErr.Raw(), MoveFiles: false, AutoResume: true, Resume: true,
	})
	if err != nil {
		t.Fatalf("MoveLocation error+Resume: %v", err)
	}
	if !gotErr.TargetDir.Equal(dstErr) || gotErr.ErrorKind != task.ErrorNone || gotErr.ErrorMessage != "" {
		t.Fatalf("errMissing after atomic resume: dir=%q kind=%v msg=%q", gotErr.TargetDir.Raw(), gotErr.ErrorKind, gotErr.ErrorMessage)
	}
	if gotErr.State != task.StatePending && gotErr.State != task.StateSeeding && gotErr.State != task.StateResolving {
		t.Fatalf("errMissing state = %v, want Pending/Seeding/Resolving", gotErr.State)
	}
	waitTaskState(t, env.sched, env.clk, errMissingID, task.StateSeeding)

	// Error -> sameDir + Resume=true (pins Options.Dir and clears error)
	gotSameErr, err := env.sched.MoveLocation(ctx, errSameDirID, scheduler.MoveLocationRequest{
		Dir: env.target.Raw(), MoveFiles: false, AutoResume: true, Resume: true,
	})
	if err != nil {
		t.Fatalf("MoveLocation sameDir error+Resume: %v", err)
	}
	if raw, ok := gotSameErr.Options.Dir.Get(); !ok || raw != env.target.Raw() {
		t.Fatalf("sameDir err Options.Dir = (%q, %v), want %q", raw, ok, env.target.Raw())
	}
	if gotSameErr.ErrorKind != task.ErrorNone || gotSameErr.ErrorMessage != "" {
		t.Fatalf("sameDir err did not clear error: kind=%v msg=%q", gotSameErr.ErrorKind, gotSameErr.ErrorMessage)
	}
	waitTaskState(t, env.sched, env.clk, errSameDirID, task.StateSeeding)
}

func assertAtomicResumePausedTasks(t *testing.T, ctx context.Context, env *deleteTestEnv, flavor pathalg.LocalPathFlavor, pausedNewID, pausedSameID task.TaskID) {
	t.Helper()
	// Paused -> new dir + Resume=true
	dstPaused := mustDir(t, "/mnt/paused-resumed", flavor)
	if err := env.fs.EnsureRoot(dstPaused, 0o755); err != nil {
		t.Fatal(err)
	}
	gotPaused, err := env.sched.MoveLocation(ctx, pausedNewID, scheduler.MoveLocationRequest{
		Dir: dstPaused.Raw(), MoveFiles: false, AutoResume: true, Resume: true,
	})
	if err != nil || !gotPaused.TargetDir.Equal(dstPaused) {
		t.Fatalf("pausedNew move+Resume got=%+v err=%v", gotPaused, err)
	}
	waitTaskState(t, env.sched, env.clk, pausedNewID, task.StateSeeding)

	// Paused -> sameDir + Resume=true
	gotPausedSame, err := env.sched.MoveLocation(ctx, pausedSameID, scheduler.MoveLocationRequest{
		Dir: env.target.Raw(), MoveFiles: false, AutoResume: true, Resume: true,
	})
	if err != nil {
		t.Fatalf("pausedSame sameDir+Resume: %v", err)
	}
	if raw, ok := gotPausedSame.Options.Dir.Get(); !ok || raw != env.target.Raw() {
		t.Fatalf("pausedSame Options.Dir = (%q, %v), want %q", raw, ok, env.target.Raw())
	}
	waitTaskState(t, env.sched, env.clk, pausedSameID, task.StateSeeding)
}

func assertAtomicResumeNoOpAndStayStopped(
	t *testing.T, ctx context.Context, env *deleteTestEnv, flavor pathalg.LocalPathFlavor,
	errStayID, pausedStayID, completedID, pendingID, seedingID task.TaskID,
) {
	t.Helper()
	for _, tc := range []struct {
		name      string
		id        task.TaskID
		dst       string
		resume    bool
		wantState task.TaskStateKind
	}{
		{"errStay", errStayID, "/mnt/stay-err", false, task.StateError},
		{"pausedStay", pausedStayID, "/mnt/stay-paused", false, task.StatePaused},
		{"completed", completedID, "/mnt/done-moved", true, task.StateCompleted},
		{"pending", pendingID, "/mnt/pending-moved", true, task.StatePending},
	} {
		dst := mustDir(t, tc.dst, flavor)
		if err := env.fs.EnsureRoot(dst, 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := env.sched.MoveLocation(ctx, tc.id, scheduler.MoveLocationRequest{
			Dir: dst.Raw(), MoveFiles: false, AutoResume: true, Resume: tc.resume,
		})
		if err != nil || got.State != tc.wantState || !got.TargetDir.Equal(dst) {
			t.Fatalf("%s got state=%v dir=%q err=%v, want (%v, %q)", tc.name, got.State, got.TargetDir.Raw(), err, tc.wantState, dst.Raw())
		}
	}

	// Seeding + AutoResume=false, Resume=true still rejects cross-dir moves, but allows sameDir no-op.
	if _, err := env.sched.MoveLocation(ctx, seedingID, scheduler.MoveLocationRequest{
		Dir: "/mnt/seeding-rejected", MoveFiles: false, AutoResume: false, Resume: true,
	}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("seeding AutoResume=false Resume=true err = %v, want ErrIllegalState", err)
	}
	gotSeedSame, err := env.sched.MoveLocation(ctx, seedingID, scheduler.MoveLocationRequest{
		Dir: env.target.Raw(), MoveFiles: false, AutoResume: false, Resume: true,
	})
	if err != nil || gotSeedSame.State != task.StateSeeding {
		t.Fatalf("seeding sameDir got state=%v err=%v", gotSeedSame.State, err)
	}
}

func TestMoveLocation_ConcurrentPauseOverridesAtomicResume(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX

		var stopEntered atomic.Bool
		releaseStop := make(chan struct{})
		eng := &gatedStopEngine{
			proto:       task.ProtocolBitTorrent,
			schemes:     []string{"magnet:"},
			stopEntered: &stopEntered,
			releaseStop: releaseStop,
		}
		var gateFS *blockingMoveFS
		env := newDeleteTestEnv(t, flavor, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			gateFS = &blockingMoveFS{moveHookFS: &moveHookFS{base: base}}
			return gateFS
		}, eng)
		defer env.close(t)

		seeding := env.seedPersistedTask(t, 100, task.StateSeeding, true, []string{"s.mkv"}, nil)
		paused := env.seedPersistedTask(t, 101, task.StatePaused, true, []string{"p.mkv"}, nil)
		errored := env.seedPersistedTask(t, 102, task.StateError, true, []string{"e.mkv"}, nil)
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, seeding.ID, task.StateSeeding)
		synctest.Wait()

		// 1. Seeding task moving with AutoResume=true, Resume=true: explicit Pause(id) while draining must keep task Paused.
		dstSeed := mustDir(t, "/mnt/seed-paused", flavor)
		if err := env.fs.EnsureRoot(dstSeed, 0o755); err != nil {
			t.Fatal(err)
		}
		type moveRes struct {
			tk  *task.Task
			err error
		}
		seedCh := make(chan moveRes, 1)
		n1 := spawnTest(t, func(c context.Context) error {
			tk, err := env.sched.MoveLocation(c, seeding.ID, scheduler.MoveLocationRequest{
				Dir: dstSeed.Raw(), MoveFiles: false, AutoResume: true, Resume: true,
			})
			seedCh <- moveRes{tk: tk, err: err}
			return nil
		})
		defer func() { _ = n1.Close() }()
		synctest.Wait()
		if !stopEntered.Load() {
			t.Fatal("expected seeding stop to enter")
		}
		// Task already transitioned to Paused on admission, so Pause returns ErrIllegalState (already paused)
		// after clearing pendingFileMove.resumeAfter.
		if err := env.sched.Pause(ctx, seeding.ID, false); err != nil && !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("Pause seeding during move: %v", err)
		}
		close(releaseStop)
		synctest.Wait()
		r1 := <-seedCh
		if r1.err != nil || r1.tk.State != task.StatePaused || !r1.tk.TargetDir.Equal(dstSeed) {
			t.Fatalf("seeding after concurrent Pause got state=%v dir=%q err=%v", r1.tk.State, r1.tk.TargetDir.Raw(), r1.err)
		}

		// 2. Paused task moving with Resume=true blocked mid-worker: explicit Pause(id) clears resumeAfter.
		dstPaused := mustDir(t, "/mnt/paused-cancelled-resume", flavor)
		if err := env.fs.EnsureRoot(dstPaused, 0o755); err != nil {
			t.Fatal(err)
		}
		entered2, release2 := make(chan struct{}), make(chan struct{})
		gateFS.arm(entered2, release2, nil)
		pausedCh := make(chan moveRes, 1)
		n2 := spawnTest(t, func(c context.Context) error {
			tk, err := env.sched.MoveLocation(c, paused.ID, scheduler.MoveLocationRequest{
				Dir: dstPaused.Raw(), MoveFiles: false, AutoResume: true, Resume: true,
			})
			pausedCh <- moveRes{tk: tk, err: err}
			return nil
		})
		defer func() { _ = n2.Close() }()
		<-entered2
		if err := env.sched.Pause(ctx, paused.ID, false); err != nil && !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("Pause paused-task during move: %v", err)
		}
		close(release2)
		synctest.Wait()
		r2 := <-pausedCh
		if r2.err != nil || r2.tk.State != task.StatePaused || !r2.tk.TargetDir.Equal(dstPaused) {
			t.Fatalf("paused after concurrent Pause got state=%v dir=%q err=%v", r2.tk.State, r2.tk.TargetDir.Raw(), r2.err)
		}

		// 3. Error task moving with MoveFiles=true, Resume=true blocked mid-worker: PauseAll clears resumeAfter -> stays Error with moved file.
		writeDurableFile(t, env.fs, env.target, mustDest(t, "e.mkv", flavor), []byte("err-data"))
		entered3, release3 := make(chan struct{}), make(chan struct{})
		gateFS.arm(entered3, release3, nil)
		dstErr := mustDir(t, "/mnt/err-cancelled-resume", flavor)
		errCh := make(chan moveRes, 1)
		n3 := spawnTest(t, func(c context.Context) error {
			tk, err := env.sched.MoveLocation(c, errored.ID, scheduler.MoveLocationRequest{
				Dir: dstErr.Raw(), MoveFiles: true, AutoResume: true, Resume: true,
			})
			errCh <- moveRes{tk: tk, err: err}
			return nil
		})
		defer func() { _ = n3.Close() }()
		<-entered3
		if err := env.sched.PauseAll(ctx, false); err != nil {
			t.Fatalf("PauseAll during error move: %v", err)
		}
		close(release3)
		synctest.Wait()
		r3 := <-errCh
		if r3.err != nil || r3.tk.State != task.StateError || !r3.tk.TargetDir.Equal(dstErr) {
			t.Fatalf("errored after concurrent PauseAll got state=%v dir=%q err=%v", r3.tk.State, r3.tk.TargetDir.Raw(), r3.err)
		}
		assertFileExists(t, env.fs, dstErr, mustDest(t, "e.mkv", flavor), true)
		assertFileExists(t, env.fs, env.target, mustDest(t, "e.mkv", flavor), false)
	})
}

func TestMoveLocation_MoveFilesFalseMissingDirDoesNotCreate(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		env := newDeleteTestEnv(t, flavor, nil, nil, nil)
		defer env.close(t)

		tk := env.seedPersistedTask(t, 110, task.StateError, true, []string{"ep.mkv"}, nil)
		missingDst := mustDir(t, "/mnt/typo-missing", flavor)
		if _, err := env.sched.MoveLocation(ctx, tk.ID, scheduler.MoveLocationRequest{
			Dir: missingDst.Raw(), MoveFiles: false, Resume: true,
		}); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("MoveLocation missing dir err = %v, want ports.ErrNotFound", err)
		}
		if err := env.fs.WithRoot(missingDst, func(ports.RootHandle) error { return nil }); !errors.Is(err, ports.ErrNotFound) {
			t.Fatalf("MoveFiles=false created missing dir: WithRoot err = %v", err)
		}
		got, err := env.sched.GetTask(ctx, tk.ID)
		if err != nil || !got.TargetDir.Equal(env.target) || got.State != task.StateError {
			t.Fatalf("task mutated after failed move: dir=%q state=%v err=%v", got.TargetDir.Raw(), got.State, err)
		}
	})
}

type repoResumeFaultHook struct {
	ports.TaskRepo
	mu               sync.Mutex
	updateCounts     map[task.TaskID]int
	failUpdateAtCall map[task.TaskID]struct {
		call int
		err  error
	}
	failNextGet map[task.TaskID]struct {
		armed bool
		err   error
	}
}

func newRepoResumeFaultHook(base ports.TaskRepo) *repoResumeFaultHook {
	return &repoResumeFaultHook{
		TaskRepo:     base,
		updateCounts: make(map[task.TaskID]int),
		failUpdateAtCall: make(map[task.TaskID]struct {
			call int
			err  error
		}),
		failNextGet: make(map[task.TaskID]struct {
			armed bool
			err   error
		}),
	}
}

func (r *repoResumeFaultHook) armFailUpdateAtCall(id task.TaskID, call int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updateCounts[id] = 0
	r.failUpdateAtCall[id] = struct {
		call int
		err  error
	}{call: call, err: err}
}

func (r *repoResumeFaultHook) armFailGetAfterNextUpdate(id task.TaskID, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.failNextGet[id] = struct {
		armed bool
		err   error
	}{armed: false, err: err}
}

func (r *repoResumeFaultHook) UpdateTask(ctx context.Context, t *task.Task) error {
	r.mu.Lock()
	if spec, ok := r.failUpdateAtCall[t.ID]; ok {
		r.updateCounts[t.ID]++
		if r.updateCounts[t.ID] == spec.call {
			delete(r.failUpdateAtCall, t.ID)
			r.mu.Unlock()
			return spec.err
		}
	}
	r.mu.Unlock()

	if err := r.TaskRepo.UpdateTask(ctx, t); err != nil {
		return err
	}

	r.mu.Lock()
	if spec, ok := r.failNextGet[t.ID]; ok && !spec.armed {
		spec.armed = true
		r.failNextGet[t.ID] = spec
	}
	r.mu.Unlock()
	return nil
}

func (r *repoResumeFaultHook) GetTask(ctx context.Context, id task.TaskID) (*task.Task, error) {
	r.mu.Lock()
	if spec, ok := r.failNextGet[id]; ok && spec.armed {
		delete(r.failNextGet, id)
		r.mu.Unlock()
		return nil, spec.err
	}
	r.mu.Unlock()
	return r.TaskRepo.GetTask(ctx, id)
}

func TestMoveLocation_ResumeAfterMovePropagatesDBErrorsAndAllowsIdempotentRetry(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		var stopEntered atomic.Bool
		closedRelease := make(chan struct{})
		close(closedRelease)
		eng := &gatedStopEngine{
			proto:       task.ProtocolBitTorrent,
			schemes:     []string{"magnet:"},
			stopEntered: &stopEntered,
			releaseStop: closedRelease,
		}
		var repoHook *repoResumeFaultHook
		env := newDeleteTestEnv(t, flavor, func(base *sim.SimTaskRepo) ports.TaskRepo {
			repoHook = newRepoResumeFaultHook(base)
			return repoHook
		}, nil, eng)
		defer env.close(t)

		if err := applyGlobalOptsMutate(t, ctx, env.sched, func(s *scheduler.GlobalRuntimeSnapshot) {
			s.Options.MaxConcurrentDownloads = 1
		}); err != nil {
			t.Fatal(err)
		}
		queued := env.seedPersistedTask(t, 120, task.StatePending, false, []string{"queued.mkv"}, nil)
		errUpdateTk := seedErrorTaskWithNotFound(t, ctx, env, 121, "err-upd.mkv", "missing")
		pausedUpdateTk := env.seedPersistedTask(t, 122, task.StatePaused, true, []string{"paused-upd.mkv"}, nil)
		errGetTk := seedErrorTaskWithNotFound(t, ctx, env, 123, "err-get.mkv", "missing")

		// Fail queued task's initial bootstrap schedule persist once so it remains Pending until tryScheduleNext runs again.
		repoHook.armFailUpdateAtCall(queued.ID, 1, errors.New("bootstrap schedule busy"))
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if got, err := env.sched.GetTask(ctx, queued.ID); err != nil || got.State != task.StatePending {
			t.Fatalf("queued initial state = %v (err=%v), want StatePending", got.State, err)
		}

		// 1. StateError task: fail 2nd UpdateTask (InputUnpause) after TargetDir commit; verify error propagation,
		// queued task scheduling (tryScheduleNext not starved), and idempotent retry recovery.
		updateFault := errors.New("sqlite busy on unpause")
		dstErr := mustDir(t, "/mnt/err-retry-dst", flavor)
		if err := env.fs.EnsureRoot(dstErr, 0o755); err != nil {
			t.Fatal(err)
		}
		repoHook.armFailUpdateAtCall(errUpdateTk.ID, 2, updateFault)
		assertResumeAfterMoveFaultAndRetry(t, ctx, env, errUpdateTk.ID, dstErr, task.StateError, updateFault)
		waitTaskState(t, env.sched, env.clk, queued.ID, task.StateResolving)

		// 2. StatePaused task: fail 2nd UpdateTask (InputUnpause) after TargetDir commit; verify error + idempotent retry.
		dstPaused := mustDir(t, "/mnt/paused-retry-dst", flavor)
		if err := env.fs.EnsureRoot(dstPaused, 0o755); err != nil {
			t.Fatal(err)
		}
		repoHook.armFailUpdateAtCall(pausedUpdateTk.ID, 2, updateFault)
		assertResumeAfterMoveFaultAndRetry(t, ctx, env, pausedUpdateTk.ID, dstPaused, task.StatePaused, updateFault)

		// 3. StateError task: fail lookupOrLoadEntry (GetTask) right after TargetDir commit; verify error + idempotent retry.
		getFault := errors.New("sqlite busy on lookup")
		dstGet := mustDir(t, "/mnt/err-get-retry-dst", flavor)
		if err := env.fs.EnsureRoot(dstGet, 0o755); err != nil {
			t.Fatal(err)
		}
		repoHook.armFailGetAfterNextUpdate(errGetTk.ID, getFault)
		assertResumeAfterMoveFaultAndRetry(t, ctx, env, errGetTk.ID, dstGet, task.StateError, getFault)
	})
}

func assertResumeAfterMoveFaultAndRetry(
	t *testing.T,
	ctx context.Context,
	env *deleteTestEnv,
	id task.TaskID,
	dstDir pathalg.LocalDir,
	wantStrandedState task.TaskStateKind,
	wantFault error,
) {
	t.Helper()
	req := scheduler.MoveLocationRequest{
		Dir:        dstDir.Raw(),
		MoveFiles:  false,
		AutoResume: true,
		Resume:     true,
	}
	got, err := env.sched.MoveLocation(ctx, id, req)
	if !errors.Is(err, wantFault) {
		t.Fatalf("MoveLocation(%s) err = %v, want %v", id, err, wantFault)
	}
	if got != nil {
		t.Fatalf("MoveLocation(%s) returned non-nil task %+v on error", id, got)
	}

	persisted, getErr := env.sched.GetTask(ctx, id)
	if getErr != nil {
		t.Fatalf("GetTask(%s) after fault: %v", id, getErr)
	}
	if !persisted.TargetDir.Equal(dstDir) || persisted.State != wantStrandedState {
		t.Fatalf("task %s after resume fault = (dir=%q, state=%v), want (%q, %v)",
			id, persisted.TargetDir.Raw(), persisted.State, dstDir.Raw(), wantStrandedState)
	}

	retried, retryErr := env.sched.MoveLocation(ctx, id, req)
	if retryErr != nil {
		t.Fatalf("idempotent retry MoveLocation(%s): %v", id, retryErr)
	}
	if !retried.TargetDir.Equal(dstDir) || retried.ErrorKind != task.ErrorNone || retried.ErrorMessage != "" {
		t.Fatalf("retried task %s = (dir=%q, errKind=%v, errMsg=%q)",
			id, retried.TargetDir.Raw(), retried.ErrorKind, retried.ErrorMessage)
	}
	waitTaskState(t, env.sched, env.clk, id, task.StateSeeding)
}
