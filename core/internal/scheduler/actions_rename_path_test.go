package scheduler_test

import (
	"context"
	"errors"
	"strings"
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

type renameHookFS struct {
	*moveHookFS
	mu        sync.Mutex
	renameErr func(dir pathalg.LocalDir, src, dst pathalg.LocalRootedDest) error
	entered   chan struct{}
	release   chan struct{}
	armed     bool
}

func (f *renameHookFS) WithRoot(dir pathalg.LocalDir, fn func(root ports.RootHandle) error) error {
	return f.base.WithRoot(dir, func(_ ports.RootHandle) error {
		return fn(&renameHookRoot{
			moveHookRoot: moveHookRoot{fs: f.moveHookFS, dir: dir},
			hookFS:       f,
		})
	})
}

type renameHookRoot struct {
	moveHookRoot
	hookFS *renameHookFS
}

func (r *renameHookRoot) Rename(src, dst pathalg.LocalRootedDest) error {
	r.hookFS.mu.Lock()
	armed, entered, release, fn := r.hookFS.armed, r.hookFS.entered, r.hookFS.release, r.hookFS.renameErr
	if armed {
		r.hookFS.armed = false
	}
	r.hookFS.mu.Unlock()
	if armed && entered != nil {
		close(entered)
		<-release
	}
	if fn != nil {
		if err := fn(r.dir, src, dst); err != nil {
			return err
		}
	}
	return r.moveHookRoot.Rename(src, dst)
}

func TestRenamePath_ValidationSingleFileAndFolderPrefix(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		env := newDeleteTestEnv(t, flavor, nil, nil, nil)
		defer env.close(t)

		single := env.seedPersistedTask(t, 100, task.StateCompleted, true, []string{"old/file.mkv"}, nil)
		single.Options.Out = algebraic.Some("old/file.mkv")
		if err := env.repo.UpdateTask(ctx, single); err != nil {
			t.Fatal(err)
		}
		writeDurableFile(t, env.fs, env.target, mustDest(t, "old/file.mkv", flavor), []byte("movie"))

		assertRenamePathGuards(t, ctx, env, single.GID)

		// Single-file rename updates disk, Files[0].RelPath, Options.Out, and prunes empty old parent dir.
		got, err := env.sched.RenamePath(ctx, single.GID, scheduler.RenamePathRequest{
			OldPath: "old/file.mkv", NewPath: "renamed/movie.mkv",
		})
		if err != nil {
			t.Fatalf("single RenamePath: %v", err)
		}
		if got.Files[0].RelPath.SlashPath() != "renamed/movie.mkv" {
			t.Fatalf("RelPath = %q, want renamed/movie.mkv", got.Files[0].RelPath.SlashPath())
		}
		if out, ok := got.Options.Out.Get(); !ok || out != "renamed/movie.mkv" {
			t.Fatalf("Options.Out = (%q, %v), want renamed/movie.mkv", out, ok)
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "renamed/movie.mkv", flavor), true)
		assertFileExists(t, env.fs, env.target, mustDest(t, "old/file.mkv", flavor), false)
		assertFileExists(t, env.fs, env.target, mustDest(t, "old", flavor), false)

		// Same path is idempotent.
		same, err := env.sched.RenamePath(ctx, single.GID, scheduler.RenamePathRequest{
			OldPath: "renamed/movie.mkv", NewPath: "renamed/movie.mkv",
		})
		if err != nil || same.Files[0].RelPath.SlashPath() != "renamed/movie.mkv" {
			t.Fatalf("idempotent RenamePath got=%+v err=%v", same, err)
		}

		assertFolderPrefixAndChainRenames(t, ctx, env, flavor)
	})
}

func assertRenamePathGuards(t *testing.T, ctx context.Context, env *deleteTestEnv, validGID task.GID) {
	t.Helper()
	var zeroGID task.GID
	if _, err := env.sched.RenamePath(ctx, zeroGID, scheduler.RenamePathRequest{OldPath: "a", NewPath: "b"}); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("zero gid err = %v, want ErrNotFound", err)
	}
	for _, bad := range []string{"", "../escape.mkv", "/abs/path.mkv", "a/./b", strings.Repeat("x", 252) + ".mkv"} {
		if _, err := env.sched.RenamePath(ctx, validGID, scheduler.RenamePathRequest{OldPath: "old/file.mkv", NewPath: bad}); !errors.Is(err, scheduler.ErrInvalidPath) {
			t.Fatalf("bad NewPath(%q) err = %v, want ErrInvalidPath", bad, err)
		}
	}
	if _, err := env.sched.RenamePath(ctx, validGID, scheduler.RenamePathRequest{OldPath: "missing.mkv", NewPath: "new.mkv"}); !errors.Is(err, scheduler.ErrNotFound) {
		t.Fatalf("missing old path err = %v, want ErrNotFound", err)
	}
	fin := env.seedPersistedTask(t, 101, task.StateFinalizing, false, []string{"f.bin"}, nil)
	if _, err := env.sched.RenamePath(ctx, fin.GID, scheduler.RenamePathRequest{OldPath: "f.bin", NewPath: "g.bin"}); !errors.Is(err, scheduler.ErrNotInterruptible) {
		t.Fatalf("finalizing err = %v, want ErrNotInterruptible", err)
	}
	rem := env.seedPersistedTask(t, 102, task.StateRemoved, false, []string{"r.bin"}, nil)
	if _, err := env.sched.RenamePath(ctx, rem.GID, scheduler.RenamePathRequest{OldPath: "r.bin", NewPath: "g.bin"}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("removed err = %v, want ErrIllegalState", err)
	}
	ver := env.seedPersistedTask(t, 103, task.StateVerifying, false, []string{"v.bin"}, nil)
	if _, err := env.sched.RenamePath(ctx, ver.GID, scheduler.RenamePathRequest{OldPath: "v.bin", NewPath: "g.bin"}); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("verifying err = %v, want ErrIllegalState", err)
	}
}

func assertFolderPrefixAndChainRenames(t *testing.T, ctx context.Context, env *deleteTestEnv, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	multi := env.seedPersistedTask(t, 104, task.StateCompleted, true, []string{
		"show/s1/ep1.mkv",
		"show/s1/ep2.mkv",
		"show/s1/skip.nfo",
		"show/s10/ep1.mkv",
	}, []bool{true, true, false, true})
	writeDurableFile(t, env.fs, env.target, mustDest(t, "show/s1/ep1.mkv", flavor), []byte("1"))
	writeDurableFile(t, env.fs, env.target, mustDest(t, "show/s1/ep2.mkv", flavor), []byte("2"))
	writeDurableFile(t, env.fs, env.target, mustDest(t, "show/s10/ep1.mkv", flavor), []byte("10"))

	got, err := env.sched.RenamePath(ctx, multi.GID, scheduler.RenamePathRequest{
		OldPath: "show/s1", NewPath: "series/season1",
	})
	if err != nil {
		t.Fatalf("folder RenamePath: %v", err)
	}
	wantPaths := []string{"series/season1/ep1.mkv", "series/season1/ep2.mkv", "series/season1/skip.nfo", "show/s10/ep1.mkv"}
	for i, w := range wantPaths {
		if got.Files[i].RelPath.SlashPath() != w {
			t.Fatalf("Files[%d] = %q, want %q", i, got.Files[i].RelPath.SlashPath(), w)
		}
	}
	assertFileExists(t, env.fs, env.target, mustDest(t, "series/season1/ep1.mkv", flavor), true)
	assertFileExists(t, env.fs, env.target, mustDest(t, "series/season1/ep2.mkv", flavor), true)
	assertFileExists(t, env.fs, env.target, mustDest(t, "show/s10/ep1.mkv", flavor), true)
	assertFileExists(t, env.fs, env.target, mustDest(t, "show/s1", flavor), false)

	// Folder chain shortening (a/b -> a) and lengthening (a -> a/b) with overlapping src/dst paths.
	chain := env.seedPersistedTask(t, 105, task.StateCompleted, true, []string{"a/b/x.bin", "a/b/b/x.bin"}, nil)
	writeDurableFile(t, env.fs, env.target, mustDest(t, "a/b/x.bin", flavor), []byte("shallow"))
	writeDurableFile(t, env.fs, env.target, mustDest(t, "a/b/b/x.bin", flavor), []byte("deep"))
	if _, err := env.sched.RenamePath(ctx, chain.GID, scheduler.RenamePathRequest{OldPath: "a/b", NewPath: "a"}); err != nil {
		t.Fatalf("chain shorten RenamePath: %v", err)
	}
	if got := readLocationFileMust(t, env.fs, env.target, mustDest(t, "a/x.bin", flavor)); got != "shallow" {
		t.Fatalf("a/x.bin = %q", got)
	}
	if got := readLocationFileMust(t, env.fs, env.target, mustDest(t, "a/b/x.bin", flavor)); got != "deep" {
		t.Fatalf("a/b/x.bin = %q", got)
	}
	if _, err := env.sched.RenamePath(ctx, chain.GID, scheduler.RenamePathRequest{OldPath: "a", NewPath: "a/b"}); err != nil {
		t.Fatalf("chain lengthen RenamePath: %v", err)
	}
	if got := readLocationFileMust(t, env.fs, env.target, mustDest(t, "a/b/x.bin", flavor)); got != "shallow" {
		t.Fatalf("restored a/b/x.bin = %q", got)
	}
	if got := readLocationFileMust(t, env.fs, env.target, mustDest(t, "a/b/b/x.bin", flavor)); got != "deep" {
		t.Fatalf("restored a/b/b/x.bin = %q", got)
	}
}

func TestRenamePath_PartialPartsAndNoDiskData(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		env := newDeleteTestEnv(t, flavor, nil, nil, nil)
		defer env.close(t)

		// 1. Partial task with TempDir=Some renames .part and step0Part in workDir, skips missing .part.
		partial := env.seedPersistedTask(t, 110, task.StatePaused, false, []string{"pkg/one.bin", "pkg/two.bin", "pkg/three.bin"}, nil)
		partial.Progress.TotalLength = 36
		partial.Progress.CompletedLength = 12
		if err := env.repo.UpdateTask(ctx, partial); err != nil {
			t.Fatal(err)
		}
		part1 := mustDest(t, "pkg/one.bin.part", flavor)
		step0Part2 := mustDest(t, "pkg/.kakera-part-"+partial.GID.String()+"-2.part", flavor)
		writeDurableFile(t, env.fs, env.work, part1, []byte("p1"))
		writeDurableFile(t, env.fs, env.work, step0Part2, []byte("p2"))

		got, err := env.sched.RenamePath(ctx, partial.GID, scheduler.RenamePathRequest{
			OldPath: "pkg", NewPath: "renamed_pkg",
		})
		if err != nil {
			t.Fatalf("partial RenamePath: %v", err)
		}
		if got.Files[0].RelPath.SlashPath() != "renamed_pkg/one.bin" || got.Files[1].RelPath.SlashPath() != "renamed_pkg/two.bin" {
			t.Fatalf("partial files = %+v", got.Files)
		}
		assertFileExists(t, env.fs, env.work, mustDest(t, "renamed_pkg/one.bin.part", flavor), true)
		assertFileExists(t, env.fs, env.work, mustDest(t, "renamed_pkg/.kakera-part-"+partial.GID.String()+"-2.part", flavor), true)
		assertFileExists(t, env.fs, env.work, part1, false)
		assertFileExists(t, env.fs, env.work, mustDest(t, "pkg", flavor), false)

		// 2. Zero-progress paused task updates metadata only without touching disk.
		noData := env.seedPersistedTask(t, 111, task.StatePaused, false, []string{"fresh.bin"}, nil)
		noData.Files[0].CompletedLength = 0
		noData.Options.Out = algebraic.Some("fresh.bin")
		if err := env.repo.UpdateTask(ctx, noData); err != nil {
			t.Fatal(err)
		}
		gotNoData, err := env.sched.RenamePath(ctx, noData.GID, scheduler.RenamePathRequest{
			OldPath: "fresh.bin", NewPath: "planned/fresh2.bin",
		})
		if err != nil || gotNoData.Files[0].RelPath.SlashPath() != "planned/fresh2.bin" {
			t.Fatalf("no-data RenamePath got=%+v err=%v", gotNoData, err)
		}
		if out, ok := gotNoData.Options.Out.Get(); !ok || out != "planned/fresh2.bin" {
			t.Fatalf("no-data Options.Out = (%q, %v)", out, ok)
		}
	})
}

func TestRenamePath_ConflictsRollbackAndTerminalReload(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		dbFault := errors.New("sqlite rename fault")
		ioFault := errors.New("rename io fault")
		var repoWrap *repoUpdateHook
		var hookFS *renameHookFS

		env := newDeleteTestEnv(
			t, flavor,
			func(base *sim.SimTaskRepo) ports.TaskRepo {
				repoWrap = &repoUpdateHook{TaskRepo: base, updateErr: dbFault}
				return repoWrap
			},
			func(base *sim.SimScopedFS) ports.ScopedRootFS {
				hookFS = &renameHookFS{moveHookFS: &moveHookFS{base: base}}
				return hookFS
			},
			nil,
		)
		defer env.close(t)

		tk := env.seedPersistedTask(t, 120, task.StateCompleted, true, []string{"dir/a.bin", "dir/b.bin", "c.bin"}, nil)
		a, b := mustDest(t, "dir/a.bin", flavor), mustDest(t, "dir/b.bin", flavor)
		writeDurableFile(t, env.fs, env.target, a, []byte("A"))
		writeDurableFile(t, env.fs, env.target, b, []byte("B"))

		// Intra-task file duplicate & file-vs-dir collisions -> ErrFileConflict.
		if _, err := env.sched.RenamePath(ctx, tk.GID, scheduler.RenamePathRequest{OldPath: "dir/a.bin", NewPath: "dir/b.bin"}); !errors.Is(err, scheduler.ErrFileConflict) {
			t.Fatalf("intra-task dup err = %v, want ErrFileConflict", err)
		}
		if _, err := env.sched.RenamePath(ctx, tk.GID, scheduler.RenamePathRequest{OldPath: "c.bin", NewPath: "dir"}); !errors.Is(err, scheduler.ErrFileConflict) {
			t.Fatalf("file-vs-dir err = %v, want ErrFileConflict", err)
		}

		// On-disk conflict rejects before moving earlier files.
		writeDurableFile(t, env.fs, env.target, mustDest(t, "newdir/b.bin", flavor), []byte("occupant"))
		if _, err := env.sched.RenamePath(ctx, tk.GID, scheduler.RenamePathRequest{OldPath: "dir", NewPath: "newdir"}); !errors.Is(err, scheduler.ErrFileConflict) {
			t.Fatalf("on-disk conflict err = %v, want ErrFileConflict", err)
		}
		assertFileExists(t, env.fs, env.target, a, true)
		_ = env.fs.WithRoot(env.target, func(root ports.RootHandle) error { return root.Remove(mustDest(t, "newdir/b.bin", flavor)) })

		// Mid-batch rename I/O failure on b.bin rolls back a.bin and prunes empty dest parent dir.
		hookFS.mu.Lock()
		hookFS.renameErr = func(_ pathalg.LocalDir, src, _ pathalg.LocalRootedDest) error {
			if src == b {
				return ioFault
			}
			return nil
		}
		hookFS.mu.Unlock()
		if _, err := env.sched.RenamePath(ctx, tk.GID, scheduler.RenamePathRequest{OldPath: "dir", NewPath: "rolled"}); !errors.Is(err, ioFault) {
			t.Fatalf("mid-batch io fault err = %v, want ioFault", err)
		}
		assertFileExists(t, env.fs, env.target, a, true)
		assertFileExists(t, env.fs, env.target, b, true)
		assertFileExists(t, env.fs, env.target, mustDest(t, "rolled", flavor), false)

		// DB UpdateTask failure rolls back both renamed files on disk.
		hookFS.mu.Lock()
		hookFS.renameErr = nil
		hookFS.mu.Unlock()
		repoWrap.failUpdate.Store(true)
		if _, err := env.sched.RenamePath(ctx, tk.GID, scheduler.RenamePathRequest{OldPath: "dir", NewPath: "dbrolled"}); !errors.Is(err, dbFault) {
			t.Fatalf("DB fault err = %v, want dbFault", err)
		}
		assertFileExists(t, env.fs, env.target, a, true)
		assertFileExists(t, env.fs, env.target, b, true)
		assertFileExists(t, env.fs, env.target, mustDest(t, "dbrolled", flavor), false)

		// Terminal task concurrent DeleteCategory during in-flight RenamePath reloads fresh row.
		repoWrap.failUpdate.Store(false)
		assertRenamePathTerminalDeleteCategory(t, ctx, env, hookFS, flavor)
	})
}

func assertRenamePathTerminalDeleteCategory(
	t *testing.T, ctx context.Context, env *deleteTestEnv, hookFS *renameHookFS, flavor pathalg.LocalPathFlavor,
) {
	t.Helper()
	cat, _ := task.ParseCategoryName("anime")
	if _, err := env.sched.CreateCategory(ctx, cat, option.CategoryOptionLayer{}); err != nil {
		t.Fatal(err)
	}
	done := env.seedPersistedTask(t, 121, task.StateCompleted, true, []string{"orig.mkv"}, nil)
	done.Category = algebraic.Some(cat)
	if err := env.repo.UpdateTask(ctx, done); err != nil {
		t.Fatal(err)
	}
	writeDurableFile(t, env.fs, env.target, mustDest(t, "orig.mkv", flavor), []byte("data"))

	entered, release := make(chan struct{}), make(chan struct{})
	hookFS.mu.Lock()
	hookFS.entered, hookFS.release, hookFS.armed = entered, release, true
	hookFS.mu.Unlock()

	type resT struct {
		tk  *task.Task
		err error
	}
	ch := make(chan resT, 1)
	n := spawnTest(t, func(c context.Context) error {
		tk, err := env.sched.RenamePath(c, done.GID, scheduler.RenamePathRequest{OldPath: "orig.mkv", NewPath: "fresh.mkv"})
		ch <- resT{tk: tk, err: err}
		return nil
	})
	defer func() { _ = n.Close() }()
	<-entered
	if _, err := env.sched.DeleteCategory(ctx, cat); err != nil {
		t.Fatal(err)
	}
	close(release)
	synctest.Wait()
	r := <-ch
	if r.err != nil || r.tk.Category.IsSome() || r.tk.Files[0].RelPath.SlashPath() != "fresh.mkv" {
		t.Fatalf("terminal RenamePath after DeleteCategory got=%+v err=%v", r.tk, r.err)
	}
}

func TestRenamePath_SeedingAutoResumeFinalizerSlotAndShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		var stopEntered atomic.Bool
		releaseStop := make(chan struct{})
		eng := &gatedStopEngine{
			proto: task.ProtocolBitTorrent, schemes: []string{"magnet:"},
			stopEntered: &stopEntered, releaseStop: releaseStop,
		}
		env := newDeleteTestEnv(t, flavor, nil, nil, eng)

		seeding := env.seedPersistedTask(t, 130, task.StateSeeding, true, []string{"seed_old.mkv"}, nil)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "seed_old.mkv", flavor), []byte("seed"))
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, seeding.GID, task.StateSeeding)
		synctest.Wait()

		// AutoResume=false rejected on active/seeding task.
		if _, err := env.sched.RenamePath(ctx, seeding.GID, scheduler.RenamePathRequest{
			OldPath: "seed_old.mkv", NewPath: "seed_new.mkv", AutoResume: false,
		}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("AutoResume=false err = %v, want ErrIllegalState", err)
		}

		// AutoResume=true pauses, drains, renames, and resumes seeding.
		errCh := make(chan error, 1)
		n := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.RenamePath(c, seeding.GID, scheduler.RenamePathRequest{
				OldPath: "seed_old.mkv", NewPath: "seed_new.mkv", AutoResume: true,
			})
			errCh <- err
			return nil
		})
		defer func() { _ = n.Close() }()
		synctest.Wait()
		if !stopEntered.Load() {
			t.Fatal("expected seeding session pause to start")
		}
		// Replace releaseStop before closing releaseStop so the resumed seeding session captures releaseStop2.
		releaseStop2 := make(chan struct{})
		eng.releaseStop = releaseStop2
		close(releaseStop)
		synctest.Wait()
		if err := <-errCh; err != nil {
			t.Fatalf("seeding AutoResume RenamePath: %v", err)
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "seed_new.mkv", flavor), true)
		waitTaskState(t, env.sched, env.clk, seeding.GID, task.StateSeeding)
		synctest.Wait()

		// Shutdown while queued waiting for session drain rejects with ErrSchedulerClosed.
		stopEntered.Store(false)
		qErr := make(chan error, 1)
		nQ := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.RenamePath(c, seeding.GID, scheduler.RenamePathRequest{
				OldPath: "seed_new.mkv", NewPath: "seed_shut.mkv", AutoResume: true,
			})
			qErr <- err
			return nil
		})
		defer func() { _ = nQ.Close() }()
		synctest.Wait()
		shutErr := make(chan error, 1)
		nShut := spawnTest(t, func(c context.Context) error {
			shutErr <- env.sched.Shutdown(c)
			return nil
		})
		defer func() { _ = nShut.Close() }()
		synctest.Wait()
		if err := <-qErr; !errors.Is(err, scheduler.ErrSchedulerClosed) {
			t.Fatalf("queued RenamePath on shutdown err = %v, want ErrSchedulerClosed", err)
		}
		close(releaseStop2)
		synctest.Wait()
		if err := <-shutErr; err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		_ = env.repo.Close()
	})
}

func TestRenamePath_ReservesFinalizerSlotDuringInFlightRename(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		flavor := pathalg.LocalPathFlavorPOSIX
		entered, release := make(chan struct{}), make(chan struct{})
		var hookFS *renameHookFS
		env := newDeleteTestEnv(t, flavor, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			hookFS = &renameHookFS{
				moveHookFS: &moveHookFS{base: base},
				entered:    entered,
				release:    release,
				armed:      true,
			}
			return hookFS
		}, nil)
		defer env.close(t)

		done := env.seedPersistedTask(t, 140, task.StateCompleted, true, []string{"src.mkv"}, nil)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "src.mkv", flavor), []byte("from-rename"))

		renErr := make(chan error, 1)
		n := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.RenamePath(c, done.GID, scheduler.RenamePathRequest{
				OldPath: "src.mkv", NewPath: "claimed.mkv",
			})
			renErr <- err
			return nil
		})
		defer func() { _ = n.Close() }()
		<-entered

		// Concurrent Finalizer targeting claimed.mkv must hit ErrFileConflict (ErrorCode=13).
		added, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs: []string{"https://example.com/claimed.mkv"},
			Options: option.TaskOptionLayer{
				Dir:              algebraic.Some(env.target.Raw()),
				Out:              algebraic.Some("claimed.mkv"),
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
			t.Fatalf("competitor got state=%v code=%d err=%v, want ErrorCode=13", gotB.State, gotB.ErrorCode, err)
		}

		close(release)
		synctest.Wait()
		if err := <-renErr; err != nil {
			t.Fatalf("RenamePath: %v", err)
		}
		if got := readLocationFileMust(t, env.fs, env.target, mustDest(t, "claimed.mkv", flavor)); got != "from-rename" {
			t.Fatalf("claimed.mkv = %q, want from-rename", got)
		}
	})
}
