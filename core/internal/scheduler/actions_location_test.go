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

func (f *blockingMoveFS) EnsureRoot(dir pathalg.LocalDir, perm fs.FileMode) error {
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
	return f.moveHookFS.EnsureRoot(dir, perm)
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

		var zeroGID task.GID
		if _, err := env.sched.MoveLocation(ctx, zeroGID, scheduler.MoveLocationRequest{Dir: "/mnt/new"}); !errors.Is(err, scheduler.ErrNotFound) {
			t.Fatalf("zero gid err = %v, want ErrNotFound", err)
		}
		if _, err := env.sched.MoveLocation(ctx, done.GID, scheduler.MoveLocationRequest{Dir: "relative/bad"}); !errors.Is(err, scheduler.ErrInvalidPath) {
			t.Fatalf("bad dir err = %v, want ErrInvalidPath", err)
		}
		if _, err := env.sched.MoveLocation(ctx, finalizing.GID, scheduler.MoveLocationRequest{Dir: "/mnt/new"}); !errors.Is(err, scheduler.ErrNotInterruptible) {
			t.Fatalf("finalizing err = %v, want ErrNotInterruptible", err)
		}
		if _, err := env.sched.MoveLocation(ctx, removed.GID, scheduler.MoveLocationRequest{Dir: "/mnt/new"}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("removed err = %v, want ErrIllegalState", err)
		}
		if _, err := env.sched.MoveLocation(ctx, verifying.GID, scheduler.MoveLocationRequest{Dir: "/mnt/new"}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("verifying err = %v, want ErrIllegalState", err)
		}

		// Same-dir idempotent call pins Options.Dir without disk I/O.
		same, err := env.sched.MoveLocation(ctx, done.GID, scheduler.MoveLocationRequest{Dir: env.target.Raw(), MoveFiles: true})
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
		moved, err := env.sched.MoveLocation(ctx, done.GID, scheduler.MoveLocationRequest{Dir: dstRaw, MoveFiles: true})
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
		if _, err := env.sched.MoveLocation(ctx, tk.GID, scheduler.MoveLocationRequest{Dir: dstA.Raw(), MoveFiles: true}); !errors.Is(err, dbFault) {
			t.Fatalf("same-vol DB fail err = %v, want dbFault", err)
		}
		assertFileExists(t, env.fs, env.target, rel, true)
		assertFileExists(t, env.fs, dstA, rel, false)

		// 2. Cross-volume DB failure -> delete copied dst file, keep source intact.
		xvol.Store(true)
		if _, err := env.sched.MoveLocation(ctx, tk.GID, scheduler.MoveLocationRequest{Dir: dstA.Raw(), MoveFiles: true}); !errors.Is(err, dbFault) {
			t.Fatalf("cross-vol DB fail err = %v, want dbFault", err)
		}
		assertFileExists(t, env.fs, env.target, rel, true)
		assertFileExists(t, env.fs, dstA, rel, false)
		assertFileExists(t, env.fs, dstA, mustDest(t, "sub", flavor), false)

		// 3. Cross-volume DB success -> copies to dstA, removes source + empty parent dir.
		repoWrap.failUpdate.Store(false)
		moved, err := env.sched.MoveLocation(ctx, tk.GID, scheduler.MoveLocationRequest{Dir: dstA.Raw(), MoveFiles: true})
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
		if _, err := env.sched.MoveLocation(ctx, partial.GID, scheduler.MoveLocationRequest{Dir: dst1.Raw(), MoveFiles: true}); err != nil {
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
		movedTemp, err := env.sched.MoveLocation(ctx, withTemp.GID, scheduler.MoveLocationRequest{Dir: dst2.Raw(), MoveFiles: true})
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
		if _, err := env.sched.MoveLocation(ctx, repoint.GID, scheduler.MoveLocationRequest{Dir: dst3.Raw(), MoveFiles: false}); err != nil {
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
		if _, err := env.sched.MoveLocation(ctx, noProg.GID, scheduler.MoveLocationRequest{Dir: dst4.Raw(), MoveFiles: true}); err != nil {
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
		waitTaskState(t, env.sched, env.clk, seeding.GID, task.StateSeeding)
		synctest.Wait()

		// AutoResume=false on active/seeding task fails with ErrIllegalState.
		dst1 := mustDir(t, "/mnt/seed-dst1", flavor)
		if _, err := env.sched.MoveLocation(ctx, seeding.GID, scheduler.MoveLocationRequest{
			Dir: dst1.Raw(), MoveFiles: true, AutoResume: false,
		}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("AutoResume=false err = %v, want ErrIllegalState", err)
		}

		// AutoResume=true pauses, drains, moves finalized file, and resumes seeding in dst1.
		resCh := make(chan error, 1)
		n1 := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.MoveLocation(c, seeding.GID, scheduler.MoveLocationRequest{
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
		waitTaskState(t, env.sched, env.clk, seeding.GID, task.StateSeeding)
		synctest.Wait()

		// PauseAll while draining suppresses resumeAfter so task stays Paused after move.
		stopEntered.Store(false)
		releaseStop2 := make(chan struct{})
		eng.releaseStop = releaseStop2
		dst2 := mustDir(t, "/mnt/seed-dst2", flavor)
		resCh2 := make(chan error, 1)
		n2 := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.MoveLocation(c, seeding.GID, scheduler.MoveLocationRequest{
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
		got, err := env.sched.GetTask(ctx, seeding.GID)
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
					entered:    entered,
					release:    release,
					armed:      true,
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
		if _, err := env.sched.MoveLocation(ctx, mover.GID, scheduler.MoveLocationRequest{
			Dir: dstDir.Raw(), MoveFiles: true,
		}); !errors.Is(err, scheduler.ErrFileConflict) {
			t.Fatalf("protected slot conflict err = %v, want ErrFileConflict", err)
		}

		// Start an in-flight move on a paused task and verify all mutators reject with ErrIllegalState.
		catName, _ := task.ParseCategoryName("movies")
		if _, err := env.sched.CreateCategory(ctx, catName, option.CategoryOptionLayer{}); err != nil {
			t.Fatal(err)
		}
		tagName, _ := task.ParseTagName("hd")
		paused := env.seedPersistedTask(t, 42, task.StatePaused, false, []string{"moving.bin"}, nil)
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}

		moveDst := mustDir(t, "/mnt/in-flight-dst", flavor)
		moveDone := make(chan error, 1)
		n := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.MoveLocation(c, paused.GID, scheduler.MoveLocationRequest{
				Dir: moveDst.Raw(), MoveFiles: false,
			})
			moveDone <- err
			return nil
		})
		defer func() { _ = n.Close() }()
		<-entered

		assertMutatorsBlockedDuringMove(t, ctx, env.sched, paused.GID, moveDst.Raw(), catName, tagName)

		// UnpauseAll skips moving tasks without error.
		if err := env.sched.UnpauseAll(ctx); err != nil {
			t.Fatalf("UnpauseAll during move: %v", err)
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
	gid task.GID,
	dir string,
	cat task.CategoryName,
	tag task.TagName,
) {
	t.Helper()
	if _, err := sched.MoveLocation(ctx, gid, scheduler.MoveLocationRequest{Dir: dir}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent MoveLocation err = %v, want ErrIllegalState", err)
	}
	if _, err := sched.RenameTask(ctx, gid, "blocked"); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent RenameTask err = %v, want ErrIllegalState", err)
	}
	if err := sched.Unpause(ctx, gid); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent Unpause err = %v, want ErrIllegalState", err)
	}
	if err := sched.ChangeOption(ctx, gid, option.TaskOptionLayer{MaxTries: algebraic.Some(3)}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent ChangeOption err = %v, want ErrIllegalState", err)
	}
	if err := sched.SetFilePriorities(ctx, gid, map[int]int{1: 1}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent SetFilePriorities err = %v, want ErrIllegalState", err)
	}
	if err := sched.Recheck(ctx, gid); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent Recheck err = %v, want ErrIllegalState", err)
	}
	if _, err := sched.RemoveWithOptions(ctx, gid, scheduler.RemoveOptions{}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent RemoveWithOptions err = %v, want ErrIllegalState", err)
	}
	if err := sched.Remove(ctx, gid, false); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent Remove err = %v, want ErrIllegalState", err)
	}
	if err := sched.Cancel(ctx, gid); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent Cancel err = %v, want ErrIllegalState", err)
	}
	if _, err := sched.SetTaskCategory(ctx, gid, algebraic.Some(cat)); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent SetTaskCategory err = %v, want ErrIllegalState", err)
	}
	if _, err := sched.SetTaskTags(ctx, gid, []task.TagName{tag}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent SetTaskTags err = %v, want ErrIllegalState", err)
	}
	if err := sched.UpdateURIs(ctx, gid, []string{"https://example.com/new"}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent UpdateURIs err = %v, want ErrIllegalState", err)
	}
	if _, _, err := sched.ChangeURI(ctx, gid, 1, nil, []string{"https://example.com/add"}, algebraic.None[int]()); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("concurrent ChangeURI err = %v, want ErrIllegalState", err)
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
		waitTaskState(t, env.sched, env.clk, seeding.GID, task.StateSeeding)
		synctest.Wait()

		moveErrCh := make(chan error, 1)
		nMove := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.MoveLocation(c, seeding.GID, scheduler.MoveLocationRequest{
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
				entered:    entered,
				release:    release,
				armed:      true,
				err:        moveFault,
			}
			return gateFS
		}, eng)
		defer env.close(t)

		if err := env.sched.ChangeGlobalOption(ctx, option.GlobalOptionLayer{
			MaxConcurrentDownloads: algebraic.Some(1),
		}); err != nil {
			t.Fatal(err)
		}
		t1 := env.seedPersistedTask(t, 60, task.StatePending, false, []string{"t1.bin"}, nil)
		t2 := env.seedPersistedTask(t, 61, task.StatePending, false, []string{"t2.bin"}, nil)
		t3 := env.seedPersistedTask(t, 62, task.StatePending, false, []string{"t3.bin"}, nil)
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, t1.GID, task.StateResolving)
		synctest.Wait()

		// Start a move on pending t2 (blocked mid-worker), then pause t1 so t2 reserves the open slot.
		moveErrCh := make(chan error, 1)
		nMove := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.MoveLocation(c, t2.GID, scheduler.MoveLocationRequest{
				Dir: "/mnt/fail-pending", MoveFiles: false,
			})
			moveErrCh <- err
			return nil
		})
		defer func() { _ = nMove.Close() }()
		<-entered

		if err := env.sched.Pause(ctx, t1.GID, true); err != nil {
			t.Fatalf("Pause t1: %v", err)
		}
		synctest.Wait()
		// t2 holds the reserved slot, so t3 stays Pending until t2 pauses.
		got3, err := env.sched.GetTask(ctx, t3.GID)
		if err != nil || got3.State != task.StatePending {
			t.Fatalf("t3 state = %v (err=%v), want StatePending while t2 reserves slot", got3.State, err)
		}
		// Pausing moving pending t2 must wake queued t3 behind its reserved slot!
		if err := env.sched.Pause(ctx, t2.GID, false); err != nil {
			t.Fatalf("Pause moving pending t2: %v", err)
		}
		waitTaskState(t, env.sched, env.clk, t3.GID, task.StateResolving)
		close(release)
		synctest.Wait()
		if err := <-moveErrCh; !errors.Is(err, moveFault) {
			t.Fatalf("t2 failed move err = %v, want moveFault", err)
		}
		assertFailedPendingMoveWakesQueue(t, ctx, env, gateFS, t3.GID, moveFault)
	})
}

func assertFailedPendingMoveWakesQueue(
	t *testing.T,
	ctx context.Context,
	env *deleteTestEnv,
	gateFS *blockingMoveFS,
	activeGID task.GID,
	moveFault error,
) {
	t.Helper()
	t4 := env.seedPersistedTask(t, 63, task.StatePending, false, []string{"fail-pend.bin"}, nil)
	if err := env.sched.Bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	entered2, release2 := make(chan struct{}), make(chan struct{})
	gateFS.arm(entered2, release2, moveFault)

	moveErrCh := make(chan error, 1)
	nMove := spawnTest(t, func(c context.Context) error {
		_, err := env.sched.MoveLocation(c, t4.GID, scheduler.MoveLocationRequest{
			Dir: "/mnt/pend-fail", MoveFiles: false,
		})
		moveErrCh <- err
		return nil
	})
	defer func() { _ = nMove.Close() }()
	<-entered2

	// Free slot while t4 is moving -> t4 stays Pending; once its move fails, finishFileMove must wake t4.
	if err := env.sched.Pause(ctx, activeGID, true); err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	got4, err := env.sched.GetTask(ctx, t4.GID)
	if err != nil || got4.State != task.StatePending {
		t.Fatalf("t4 while moving state=%v err=%v, want StatePending", got4.State, err)
	}
	close(release2)
	synctest.Wait()
	if err := <-moveErrCh; !errors.Is(err, moveFault) {
		t.Fatalf("t4 move err = %v, want moveFault", err)
	}
	waitTaskState(t, env.sched, env.clk, t4.GID, task.StateResolving)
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
			_, err := env.sched.MoveLocation(c, mover.GID, scheduler.MoveLocationRequest{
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
			Options: option.TaskOptionLayer{
				Dir:              algebraic.Some(dstDir.Raw()),
				Out:              algebraic.Some("race.mkv"),
				AllowOverwrite:   algebraic.Some(false),
				AutoFileRenaming: algebraic.Some(false),
			},
		})
		if err != nil {
			t.Fatalf("AddURI competitor: %v", err)
		}
		waitTaskState(t, env.sched, env.clk, added.GID, task.StateError)

		gotB, err := env.sched.GetTask(ctx, added.GID)
		if err != nil || gotB.ErrorCode != 13 {
			t.Fatalf("competitor finalizer got state=%v code=%d err=%v, want ErrorCode=13 (ErrFileConflict)", gotB.State, gotB.ErrorCode, err)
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
		if _, err := env.sched.CreateCategory(ctx, catName, option.CategoryOptionLayer{}); err != nil {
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
			tk, err := env.sched.MoveLocation(c, done.GID, scheduler.MoveLocationRequest{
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
		reloaded, err := env.sched.GetTask(ctx, done.GID)
		if err != nil || !reloaded.TargetDir.Equal(dstDir) || reloaded.Category.IsSome() {
			t.Fatalf("reloaded terminal task dir=%q cat=%v err=%v", reloaded.TargetDir.Raw(), reloaded.Category, err)
		}
	})
}
