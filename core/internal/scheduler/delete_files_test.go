package scheduler_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

type deleteTestEnv struct {
	fs     *sim.SimScopedFS
	repo   *sim.SimTaskRepo
	clk    *sim.SynctestClock
	eng    *controlledEngine
	proto  task.Protocol
	sched  *scheduler.Scheduler
	target pathalg.LocalDir
	work   pathalg.LocalDir
}

func spawnTest(t *testing.T, fn func(context.Context) error) *conc.Nursery {
	t.Helper()
	n, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Go(fn); err != nil {
		_ = n.Close()
		t.Fatal(err)
	}
	return n
}

func newDeleteTestEnv(
	t *testing.T,
	flavor pathalg.LocalPathFlavor,
	repoWrap func(*sim.SimTaskRepo) ports.TaskRepo,
	fsWrap func(*sim.SimScopedFS) ports.ScopedRootFS,
	eng ports.ProtocolEngine,
) *deleteTestEnv {
	t.Helper()
	clk := sim.NewSynctestClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
	baseFS := sim.NewSimScopedFSWithClock(flavor, clk)
	baseRepo := sim.NewSimTaskRepo()
	targetRaw, workRaw := "/mnt/downloads", "/tmp/work"
	if flavor == pathalg.LocalPathFlavorWindows {
		targetRaw, workRaw = `C:\Downloads`, `C:\Work`
	}
	target := mustDir(t, targetRaw, flavor)
	work := mustDir(t, workRaw, flavor)
	if err := baseFS.EnsureRoot(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := baseFS.EnsureRoot(work, 0o755); err != nil {
		t.Fatal(err)
	}
	var ctrl *controlledEngine
	if eng == nil {
		ctrl = newControlledEngine(task.ProtocolHTTP, baseFS, clk)
		eng = ctrl
	}
	var repo ports.TaskRepo = baseRepo
	if repoWrap != nil {
		repo = repoWrap(baseRepo)
	}
	var fs ports.ScopedRootFS = baseFS
	if fsWrap != nil {
		fs = fsWrap(baseFS)
	}
	sched, err := scheduler.New(scheduler.Config{
		Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(77),
		Engines: []ports.ProtocolEngine{eng}, DefaultTargetDir: target,
		DefaultTempDir: algebraic.Some(work), ProgressFlushInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &deleteTestEnv{fs: baseFS, repo: baseRepo, clk: clk, eng: ctrl, proto: eng.Protocol(), sched: sched, target: target, work: work}
}

func (e *deleteTestEnv) close(t *testing.T) {
	t.Helper()
	if err := e.sched.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	_ = e.repo.Close()
}

func (e *deleteTestEnv) seedPersistedTask(t *testing.T, id uint64, state task.TaskStateKind, completed bool, relPaths []string, selected []bool) *task.Task {
	t.Helper()
	tid := task.TaskID(id)
	flavor := e.fs.LocalPathFlavor()
	files := make([]task.TaskFile, len(relPaths))
	for i, rp := range relPaths {
		sel := true
		if i < len(selected) {
			sel = selected[i]
		}
		files[i] = task.TaskFile{Index: i, RelPath: mustDest(t, rp, flavor), Length: 12, CompletedLength: 12, Selected: sel}
	}
	now := e.clk.Now()
	idStr := tid.String()
	uri := "https://example.com/file-" + idStr
	if e.proto == task.ProtocolBitTorrent {
		uri = "magnet:?xt=urn:btih:00000000000000000000000000000000000000" + idStr[len(idStr)-2:]
	}
	tk := &task.Task{
		ID: tid, Protocol: e.proto, State: state,
		FinalizingPhase: task.FinalizingPhaseNone, QueueOrder: int64(id), Name: "task",
		URIs: []string{uri}, TargetDir: e.target, TempDir: algebraic.Some(e.work),
		Files: files, CreatedAt: now, UpdatedAt: now,
	}
	if completed || state == task.StateCompleted || state == task.StateSeeding {
		tk.CompletedAt = algebraic.Some(now)
	}
	if state == task.StateError {
		tk.ErrorKind, tk.ErrorMessage = task.ErrorDiskIO, "boom"
	}
	if err := e.repo.CreateTask(context.Background(), tk); err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestRemoveWithOptions_AllStatesAndPreFinalizeSafety(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, nil)
		defer env.close(t)
		ctx := context.Background()

		paused := env.seedPersistedTask(t, 1, task.StatePaused, false, []string{"paused.bin"}, nil)
		writeDurableFile(t, env.fs, env.work, mustDest(t, "paused.bin.part", pathalg.LocalPathFlavorPOSIX), []byte("p"))
		writeDurableFile(t, env.fs, env.target, mustDest(t, ".kakera-stage-"+paused.ID.String()+"-0.tmp", pathalg.LocalPathFlavorPOSIX), []byte("s"))
		writeDurableFile(t, env.fs, env.target, mustDest(t, "paused.bin", pathalg.LocalPathFlavorPOSIX), []byte("keep"))
		res, err := env.sched.Remove(ctx, paused.ID, scheduler.RemoveOptions{DeleteFiles: true})
		if err != nil || len(res.DeletedFiles) != 2 || len(res.Warnings) != 0 {
			t.Fatalf("paused res=%+v err=%v", res, err)
		}
		assertFileExists(t, env.fs, env.work, mustDest(t, "paused.bin.part", pathalg.LocalPathFlavorPOSIX), false)
		assertFileExists(t, env.fs, env.target, mustDest(t, ".kakera-stage-"+paused.ID.String()+"-0.tmp", pathalg.LocalPathFlavorPOSIX), false)
		assertFileExists(t, env.fs, env.target, mustDest(t, "paused.bin", pathalg.LocalPathFlavorPOSIX), true)

		errPre := env.seedPersistedTask(t, 2, task.StateError, false, []string{"errpre.bin"}, nil)
		writeDurableFile(t, env.fs, env.work, mustDest(t, "errpre.bin.part", pathalg.LocalPathFlavorPOSIX), []byte("p"))
		writeDurableFile(t, env.fs, env.target, mustDest(t, "errpre.bin", pathalg.LocalPathFlavorPOSIX), []byte("keep"))
		if _, err := env.sched.Remove(ctx, errPre.ID, scheduler.RemoveOptions{DeleteFiles: true}); err != nil {
			t.Fatal(err)
		}
		assertFileExists(t, env.fs, env.work, mustDest(t, "errpre.bin.part", pathalg.LocalPathFlavorPOSIX), false)
		assertFileExists(t, env.fs, env.target, mustDest(t, "errpre.bin", pathalg.LocalPathFlavorPOSIX), true)

		errPost := env.seedPersistedTask(t, 3, task.StateError, true, []string{"errpost.bin"}, nil)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "errpost.bin", pathalg.LocalPathFlavorPOSIX), []byte("del"))
		if _, err := env.sched.Remove(ctx, errPost.ID, scheduler.RemoveOptions{DeleteFiles: true}); err != nil {
			t.Fatal(err)
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "errpost.bin", pathalg.LocalPathFlavorPOSIX), false)

		done := env.seedPersistedTask(t, 4, task.StateCompleted, true, []string{"done.bin"}, nil)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "done.bin", pathalg.LocalPathFlavorPOSIX), []byte("del"))
		writeDurableFile(t, env.fs, env.work, mustDest(t, "done.bin.part", pathalg.LocalPathFlavorPOSIX), []byte("p"))
		if _, err := env.sched.Remove(ctx, done.ID, scheduler.RemoveOptions{DeleteFiles: true}); err != nil {
			t.Fatal(err)
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "done.bin", pathalg.LocalPathFlavorPOSIX), false)
		assertFileExists(t, env.fs, env.work, mustDest(t, "done.bin.part", pathalg.LocalPathFlavorPOSIX), false)

		rem := env.seedPersistedTask(t, 5, task.StateRemoved, true, []string{"rem.bin"}, nil)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "rem.bin", pathalg.LocalPathFlavorPOSIX), []byte("del"))
		if _, err := env.sched.Remove(ctx, rem.ID, scheduler.RemoveOptions{}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("Remove removed without DeleteFiles/Purge err = %v, want ErrIllegalState", err)
		}
		if _, err := env.sched.Remove(ctx, rem.ID, scheduler.RemoveOptions{DeleteFiles: true}); err != nil {
			t.Fatal(err)
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "rem.bin", pathalg.LocalPathFlavorPOSIX), false)
		if _, err := env.sched.GetTask(ctx, rem.ID); err != nil {
			t.Fatalf("expected removed row kept when Purge=false: %v", err)
		}
		res, err = env.sched.Remove(ctx, rem.ID, scheduler.RemoveOptions{DeleteFiles: true, Purge: true})
		if err != nil || len(res.DeletedFiles) != 0 || len(res.Warnings) != 0 {
			t.Fatalf("idempotent purge res=%+v err=%v", res, err)
		}
		if _, err := env.sched.GetTask(ctx, rem.ID); !errors.Is(err, scheduler.ErrNotFound) {
			t.Fatalf("expected purged task ErrNotFound, got %v", err)
		}
	})
}

func TestRemoveWithOptions_ActiveAndSeedingDrainBeforeDelete(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var stopEntered atomic.Bool
		releaseStop := make(chan struct{})
		eng := &gatedStopEngine{proto: task.ProtocolBitTorrent, schemes: []string{"magnet:"}, stopEntered: &stopEntered, releaseStop: releaseStop}
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, eng)
		defer env.close(t)

		active := env.seedPersistedTask(t, 10, task.StatePending, false, []string{"act.bin"}, nil)
		writeDurableFile(t, env.fs, env.work, mustDest(t, "act.bin.part", pathalg.LocalPathFlavorPOSIX), []byte("p"))
		writeDurableFile(t, env.fs, env.target, mustDest(t, "act.bin", pathalg.LocalPathFlavorPOSIX), []byte("keep"))
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, active.ID, task.StateResolving)
		synctest.Wait()

		doneCh := make(chan error, 1)
		n1 := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.Remove(c, active.ID, scheduler.RemoveOptions{DeleteFiles: true})
			doneCh <- err
			return nil
		})
		defer func() { _ = n1.Close() }()
		synctest.Wait()
		if !stopEntered.Load() {
			t.Fatal("expected session Cancel to have started")
		}
		assertFileExists(t, env.fs, env.work, mustDest(t, "act.bin.part", pathalg.LocalPathFlavorPOSIX), true)
		close(releaseStop)
		synctest.Wait()
		if err := <-doneCh; err != nil {
			t.Fatalf("Remove active: %v", err)
		}
		assertFileExists(t, env.fs, env.work, mustDest(t, "act.bin.part", pathalg.LocalPathFlavorPOSIX), false)
		assertFileExists(t, env.fs, env.target, mustDest(t, "act.bin", pathalg.LocalPathFlavorPOSIX), true)

		releaseSeedStop := make(chan struct{})
		eng.releaseStop = releaseSeedStop
		stopEntered.Store(false)
		seeder := env.seedPersistedTask(t, 11, task.StateSeeding, true, []string{"seed.bin"}, nil)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "seed.bin", pathalg.LocalPathFlavorPOSIX), []byte("seeded"))
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, seeder.ID, task.StateSeeding)
		synctest.Wait()

		seedDone := make(chan error, 1)
		n2 := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.Remove(c, seeder.ID, scheduler.RemoveOptions{DeleteFiles: true})
			seedDone <- err
			return nil
		})
		defer func() { _ = n2.Close() }()
		synctest.Wait()
		assertFileExists(t, env.fs, env.target, mustDest(t, "seed.bin", pathalg.LocalPathFlavorPOSIX), true)
		close(releaseSeedStop)
		synctest.Wait()
		if err := <-seedDone; err != nil {
			t.Fatalf("Remove seeding: %v", err)
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "seed.bin", pathalg.LocalPathFlavorPOSIX), false)
	})
}

func TestRemoveWithOptions_VerifyingWaitsForVerifierExit(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		readEntered := make(chan struct{}, 1)
		releaseRead := make(chan struct{})
		var once sync.Once
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			return &hookedFS{
				ScopedRootFS: base,
				onOpenRead: func() {
					once.Do(func() {
						readEntered <- struct{}{}
						<-releaseRead
					})
				},
			}
		}, nil)
		defer env.close(t)

		payload := []byte("verify-me")
		env.eng.setPayload("https://example.com/v.bin", payload)
		var opts option.TaskOptions
		opts.Out = algebraic.Some("v.bin")
		opts.Checksum = algebraic.Some(sha256Checksum(t, payload))
		tk, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/v.bin"}, Options: opts})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, tk.ID, task.StateVerifying)
		<-readEntered
		synctest.Wait()

		doneCh := make(chan error, 1)
		n := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.Remove(c, tk.ID, scheduler.RemoveOptions{DeleteFiles: true})
			doneCh <- err
			return nil
		})
		defer func() { _ = n.Close() }()
		synctest.Wait()
		assertFileExists(t, env.fs, env.work, mustDest(t, "v.bin.part", pathalg.LocalPathFlavorPOSIX), true)
		close(releaseRead)
		synctest.Wait()
		if err := <-doneCh; err != nil {
			t.Fatalf("Remove verifying: %v", err)
		}
		assertFileExists(t, env.fs, env.work, mustDest(t, "v.bin.part", pathalg.LocalPathFlavorPOSIX), false)
	})
}

func TestRemoveWithOptions_FinalizingDeferralUsesStep0Rename(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		copyEntered := make(chan struct{}, 1)
		releaseCopy := make(chan struct{})
		var once sync.Once
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			base.SetVolume(mustDir(t, "/tmp/work", pathalg.LocalPathFlavorPOSIX), "ssd")
			base.SetVolume(mustDir(t, "/mnt/downloads", pathalg.LocalPathFlavorPOSIX), "hdd")
			return &hookedFS{
				ScopedRootFS: base,
				onOpenRead: func() {
					once.Do(func() {
						copyEntered <- struct{}{}
						<-releaseCopy
					})
				},
			}
		}, nil)
		defer env.close(t)

		writeDurableFile(t, env.fs, env.target, mustDest(t, "conflict.bin", pathalg.LocalPathFlavorPOSIX), []byte("existing"))
		env.eng.setPayload("https://example.com/c.bin", []byte("ours"))
		var opts option.TaskOptions
		opts.Out = algebraic.Some("conflict.bin")
		opts.AllowOverwrite = algebraic.Some(false)
		opts.AutoFileRenaming = algebraic.Some(true)
		tk, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/c.bin"}, Options: opts})
		if err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, tk.ID, task.StateFinalizing)
		<-copyEntered
		synctest.Wait()

		if _, err := env.sched.Remove(ctx, tk.ID, scheduler.RemoveOptions{Purge: true, OnlyIfStopped: true}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("Remove(OnlyIfStopped=true) while finalizing err = %v, want ErrIllegalState", err)
		}

		errCh := make(chan error, 1)
		n := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.Remove(c, tk.ID, scheduler.RemoveOptions{DeleteFiles: true, Purge: true})
			errCh <- err
			return nil
		})
		defer func() { _ = n.Close() }()
		synctest.Wait()
		close(releaseCopy)
		synctest.Wait()
		if err := <-errCh; err != nil {
			t.Fatalf("deferred Remove finalizing: %v", err)
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "conflict.bin", pathalg.LocalPathFlavorPOSIX), true)
		assertFileExists(t, env.fs, env.target, mustDest(t, "conflict (1).bin", pathalg.LocalPathFlavorPOSIX), false)
		if _, err := env.sched.GetTask(ctx, tk.ID); !errors.Is(err, scheduler.ErrNotFound) {
			t.Fatalf("expected purged task ErrNotFound, got %v", err)
		}
	})
}

func TestRemoveWithOptions_SharedProtectionWindowsCaseInsensitive(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorWindows, nil, nil, nil)
		defer env.close(t)
		ctx := context.Background()

		owner := env.seedPersistedTask(t, 20, task.StateCompleted, true, []string{"Shared.BIN"}, nil)
		victim := env.seedPersistedTask(t, 21, task.StateCompleted, true, []string{"shared.bin"}, nil)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "shared.bin", pathalg.LocalPathFlavorWindows), []byte("keep"))
		res, err := env.sched.Remove(ctx, victim.ID, scheduler.RemoveOptions{DeleteFiles: true})
		if err != nil || len(res.DeletedFiles) != 0 {
			t.Fatalf("shared target res=%+v err=%v, want protected", res, err)
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "shared.bin", pathalg.LocalPathFlavorWindows), true)

		if _, err := env.sched.Remove(ctx, owner.ID, scheduler.RemoveOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := env.sched.Remove(ctx, victim.ID, scheduler.RemoveOptions{DeleteFiles: true}); err != nil {
			t.Fatal(err)
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "shared.bin", pathalg.LocalPathFlavorWindows), false)

		env.seedPersistedTask(t, 22, task.StatePaused, false, []string{"Resume.BIN"}, nil)
		errTask := env.seedPersistedTask(t, 23, task.StateError, false, []string{"resume.bin"}, nil)
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		writeDurableFile(t, env.fs, env.work, mustDest(t, "resume.bin.part", pathalg.LocalPathFlavorWindows), []byte("keep-part"))
		if _, err := env.sched.Remove(ctx, errTask.ID, scheduler.RemoveOptions{DeleteFiles: true}); err != nil {
			t.Fatal(err)
		}
		assertFileExists(t, env.fs, env.work, mustDest(t, "resume.bin.part", pathalg.LocalPathFlavorWindows), true)
	})
}

func TestRemoveWithOptions_MultiFileSubdirPruningAndSelectedOnly(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, nil)
		defer env.close(t)
		ctx := context.Background()

		tk := env.seedPersistedTask(t, 30, task.StateCompleted, true,
			[]string{"album/disc1/a.flac", "album/disc2/b.flac", "album/disc1/cover.jpg"},
			[]bool{true, true, false},
		)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "album/disc1/a.flac", pathalg.LocalPathFlavorPOSIX), []byte("a"))
		writeDurableFile(t, env.fs, env.target, mustDest(t, "album/disc2/b.flac", pathalg.LocalPathFlavorPOSIX), []byte("b"))
		writeDurableFile(t, env.fs, env.target, mustDest(t, "album/disc1/cover.jpg", pathalg.LocalPathFlavorPOSIX), []byte("keep"))

		res, err := env.sched.Remove(ctx, tk.ID, scheduler.RemoveOptions{DeleteFiles: true})
		if err != nil || len(res.DeletedFiles) != 2 {
			t.Fatalf("multi-file res=%+v err=%v, want 2 deleted", res, err)
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "album/disc1/cover.jpg", pathalg.LocalPathFlavorPOSIX), true)
		assertFileExists(t, env.fs, env.target, mustDest(t, "album/disc2/b.flac", pathalg.LocalPathFlavorPOSIX), false)
		assertFileExists(t, env.fs, env.target, mustDest(t, "album/disc2", pathalg.LocalPathFlavorPOSIX), false)
		assertFileExists(t, env.fs, env.target, mustDest(t, "album/disc1", pathalg.LocalPathFlavorPOSIX), true)
		assertFileExists(t, env.fs, env.target, mustDest(t, "album", pathalg.LocalPathFlavorPOSIX), true)
	})
}

func TestRemoveWithOptions_WarningsRedactedCleanerAndFailClosedPurge(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		var listErr atomic.Bool
		var cleanerCalls atomic.Int32
		cleaner := &spyCleanerEngine{
			proto: task.ProtocolHTTP,
			cleanFn: func(context.Context, *task.Task) error {
				cleanerCalls.Add(1)
				return errors.New("failed https://user:supersecret@cdn.example.com/a?token=tok123")
			},
		}
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX,
			func(base *sim.SimTaskRepo) ports.TaskRepo { return &failListRepo{TaskRepo: base, fail: &listErr} },
			func(base *sim.SimScopedFS) ports.ScopedRootFS {
				return &hookedFS{
					ScopedRootFS: base,
					onRemove: func(dest pathalg.LocalRootedDest) error {
						if dest.Base() == "denied.bin" {
							return errors.New("permission denied token=secret456")
						}
						return nil
					},
				}
			},
			cleaner,
		)
		defer env.close(t)
		ctx := context.Background()

		tk := env.seedPersistedTask(t, 40, task.StateCompleted, true, []string{"denied.bin", "ok.bin"}, nil)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "denied.bin", pathalg.LocalPathFlavorPOSIX), []byte("d"))
		writeDurableFile(t, env.fs, env.target, mustDest(t, "ok.bin", pathalg.LocalPathFlavorPOSIX), []byte("o"))

		listErr.Store(true)
		if _, err := env.sched.Remove(ctx, tk.ID, scheduler.RemoveOptions{DeleteFiles: true, Purge: true}); err == nil {
			t.Fatal("expected fail-closed error when ListTasks fails")
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "ok.bin", pathalg.LocalPathFlavorPOSIX), true)
		if _, err := env.sched.GetTask(ctx, tk.ID); err != nil {
			t.Fatalf("expected DB record retained on fail-closed error: %v", err)
		}

		listErr.Store(false)
		res, err := env.sched.Remove(ctx, tk.ID, scheduler.RemoveOptions{DeleteFiles: true, Purge: true})
		if err != nil {
			t.Fatalf("best-effort remove err = %v", err)
		}
		if cleanerCalls.Load() != 1 || len(res.DeletedFiles) != 1 || len(res.Warnings) != 2 {
			t.Fatalf("res=%+v cleanerCalls=%d, want 1 deleted, 2 warnings, 1 cleaner call", res, cleanerCalls.Load())
		}
		for _, w := range res.Warnings {
			if strings.Contains(w, "supersecret") || strings.Contains(w, "tok123") || strings.Contains(w, "secret456") {
				t.Fatalf("unredacted secret in warning: %q", w)
			}
		}
		if _, err := env.sched.GetTask(ctx, tk.ID); !errors.Is(err, scheduler.ErrNotFound) {
			t.Fatalf("expected purged task ErrNotFound, got %v", err)
		}
	})
}

func TestRemoveWithOptions_SymlinkWarningAndShutdownPendingDelete(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var stopEntered atomic.Bool
		releaseStop := make(chan struct{})
		eng := &gatedStopEngine{proto: task.ProtocolHTTP, schemes: []string{"http://", "https://"}, stopEntered: &stopEntered, releaseStop: releaseStop}
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, eng)
		closed := false
		defer func() {
			if !closed {
				env.close(t)
			}
		}()

		sym := env.seedPersistedTask(t, 50, task.StateCompleted, true, []string{"linkdir/victim.bin"}, nil)
		if err := env.fs.InjectSymlink(env.target, mustDest(t, "linkdir", pathalg.LocalPathFlavorPOSIX), "../outside"); err != nil {
			t.Fatal(err)
		}
		res, err := env.sched.Remove(ctx, sym.ID, scheduler.RemoveOptions{DeleteFiles: true})
		if err != nil || len(res.Warnings) == 0 {
			t.Fatalf("symlink remove res=%+v err=%v, want warning", res, err)
		}
		if !strings.Contains(strings.ToLower(strings.Join(res.Warnings, " ")), "escapes") {
			t.Fatalf("expected symlink escape warning, got %v", res.Warnings)
		}

		active := env.seedPersistedTask(t, 51, task.StatePending, false, []string{"drain.bin"}, nil)
		writeDurableFile(t, env.fs, env.work, mustDest(t, "drain.bin.part", pathalg.LocalPathFlavorPOSIX), []byte("keep"))
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}
		waitTaskState(t, env.sched, env.clk, active.ID, task.StateResolving)
		synctest.Wait()

		errCh := make(chan error, 1)
		n1 := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.Remove(c, active.ID, scheduler.RemoveOptions{DeleteFiles: true})
			errCh <- err
			return nil
		})
		synctest.Wait()

		shutCh := make(chan error, 1)
		n2 := spawnTest(t, func(c context.Context) error {
			shutCh <- env.sched.Shutdown(c)
			return nil
		})
		synctest.Wait()
		close(releaseStop)
		synctest.Wait()
		_ = n1.Close()
		_ = n2.Close()

		if err := <-errCh; !errors.Is(err, scheduler.ErrSchedulerClosed) {
			t.Fatalf("pending delete during shutdown err = %v, want ErrSchedulerClosed", err)
		}
		if err := <-shutCh; err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		closed = true
		assertFileExists(t, env.fs, env.work, mustDest(t, "drain.bin.part", pathalg.LocalPathFlavorPOSIX), true)
		_ = env.repo.Close()
	})
}

func TestRemoveWithOptions_ConcurrentPurgeIgnoresNotFound(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		remEntered := make(chan struct{}, 1)
		releaseRem := make(chan struct{})
		var once sync.Once
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			return &hookedFS{
				ScopedRootFS: base,
				onRemove: func(dest pathalg.LocalRootedDest) error {
					if dest.Base() == "race.bin" {
						once.Do(func() {
							remEntered <- struct{}{}
							<-releaseRem
						})
					}
					return nil
				},
			}
		}, nil)
		defer env.close(t)

		tk := env.seedPersistedTask(t, 60, task.StateCompleted, true, []string{"race.bin"}, nil)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "race.bin", pathalg.LocalPathFlavorPOSIX), []byte("r"))
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}

		errCh := make(chan error, 1)
		n := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.Remove(c, tk.ID, scheduler.RemoveOptions{DeleteFiles: true, Purge: true})
			errCh <- err
			return nil
		})
		defer func() { _ = n.Close() }()
		<-remEntered
		synctest.Wait()
		if _, err := env.sched.PurgeStopped(ctx); err != nil {
			t.Fatal(err)
		}
		close(releaseRem)
		synctest.Wait()
		if err := <-errCh; err != nil {
			t.Fatalf("concurrent purge Remove err = %v, want nil", err)
		}
		stat, err := env.sched.GlobalStat(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if stat.NumStopped != 0 {
			t.Fatalf("NumStopped = %d, want 0 (no double decrement)", stat.NumStopped)
		}
	})
}

func TestRemoveWithOptions_InFlightGuardsAndCoalescing(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		remEntered := make(chan struct{}, 1)
		releaseRem := make(chan struct{})
		var once sync.Once
		var cleanerCalls atomic.Int32
		cleaner := &spyCleanerEngine{
			proto: task.ProtocolHTTP,
			cleanFn: func(context.Context, *task.Task) error {
				cleanerCalls.Add(1)
				once.Do(func() {
					remEntered <- struct{}{}
					<-releaseRem
				})
				return nil
			},
		}
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, cleaner)
		defer env.close(t)

		tk := env.seedPersistedTask(t, 70, task.StateError, false, []string{"inflight.bin"}, nil)
		writeDurableFile(t, env.fs, env.work, mustDest(t, "inflight.bin.part", pathalg.LocalPathFlavorPOSIX), []byte("p"))

		err1 := make(chan error, 1)
		err2 := make(chan error, 1)
		n1 := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.Remove(c, tk.ID, scheduler.RemoveOptions{DeleteFiles: true, Purge: true})
			err1 <- err
			return nil
		})
		<-remEntered
		synctest.Wait()

		if err := env.sched.Resume(ctx, tk.ID); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("Resume during in-flight delete err = %v, want ErrIllegalState", err)
		}
		var patch option.TaskOptionsPatch
		patch.MaxTries = algebraic.SetPatch(5)
		if err := env.sched.PatchOptions(ctx, tk.ID, patch); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("PatchOptions during in-flight delete err = %v, want ErrIllegalState", err)
		}
		if err := env.sched.UpdateURIs(ctx, tk.ID, []string{"https://example.com/new.bin"}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("UpdateURIs during in-flight delete err = %v, want ErrIllegalState", err)
		}

		n2 := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.Remove(c, tk.ID, scheduler.RemoveOptions{DeleteFiles: true, Purge: true})
			err2 <- err
			return nil
		})
		synctest.Wait()
		close(releaseRem)
		synctest.Wait()
		_ = n1.Close()
		_ = n2.Close()

		if err := <-err1; err != nil {
			t.Fatalf("first remove err = %v", err)
		}
		if err := <-err2; err != nil {
			t.Fatalf("coalesced remove err = %v", err)
		}
		if cleanerCalls.Load() != 1 {
			t.Fatalf("cleanerCalls = %d, want 1 (no duplicate worker)", cleanerCalls.Load())
		}
		if _, err := env.sched.GetTask(ctx, tk.ID); !errors.Is(err, scheduler.ErrNotFound) {
			t.Fatalf("expected purged task ErrNotFound, got %v", err)
		}
	})
}

func TestRemoveWithOptions_ConcurrentSharedCompletedDelete(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		cleanEntered := make(chan struct{}, 1)
		releaseClean := make(chan struct{})
		var blocked atomic.Bool
		cleaner := &spyCleanerEngine{
			proto: task.ProtocolHTTP,
			cleanFn: func(context.Context, *task.Task) error {
				if blocked.CompareAndSwap(false, true) {
					cleanEntered <- struct{}{}
					<-releaseClean
				}
				return nil
			},
		}
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, cleaner)
		defer env.close(t)

		t1 := env.seedPersistedTask(t, 80, task.StateCompleted, true, []string{"both.bin"}, nil)
		t2 := env.seedPersistedTask(t, 81, task.StateCompleted, true, []string{"both.bin"}, nil)
		writeDurableFile(t, env.fs, env.target, mustDest(t, "both.bin", pathalg.LocalPathFlavorPOSIX), []byte("shared"))

		err1 := make(chan error, 1)
		err2 := make(chan error, 1)
		n1 := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.Remove(c, t1.ID, scheduler.RemoveOptions{DeleteFiles: true, Purge: true})
			err1 <- err
			return nil
		})
		<-cleanEntered
		synctest.Wait()

		n2 := spawnTest(t, func(c context.Context) error {
			_, err := env.sched.Remove(c, t2.ID, scheduler.RemoveOptions{DeleteFiles: true, Purge: true})
			err2 <- err
			return nil
		})
		synctest.Wait()
		close(releaseClean)
		synctest.Wait()
		_ = n1.Close()
		_ = n2.Close()

		if err := <-err1; err != nil {
			t.Fatalf("t1 remove err = %v", err)
		}
		if err := <-err2; err != nil {
			t.Fatalf("t2 remove err = %v", err)
		}
		assertFileExists(t, env.fs, env.target, mustDest(t, "both.bin", pathalg.LocalPathFlavorPOSIX), false)
	})
}

func TestRemoveWithOptions_CleanerBeforePruneAndWindowsSameDir(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var cleanerEnv *deleteTestEnv
		cleaner := &spyCleanerEngine{
			proto: task.ProtocolHTTP,
			cleanFn: func(_ context.Context, tk *task.Task) error {
				tmp := mustDest(t, "videos/.kakera-hls-merge-"+tk.ID.String()+".tmp", pathalg.LocalPathFlavorPOSIX)
				return cleanerEnv.fs.WithRoot(cleanerEnv.work, func(root ports.RootHandle) error {
					return root.Remove(tmp)
				})
			},
		}
		cleanerEnv = newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, cleaner)
		defer cleanerEnv.close(t)

		tk := cleanerEnv.seedPersistedTask(t, 90, task.StatePaused, false, []string{"videos/ep01.mp4"}, nil)
		tmp := mustDest(t, "videos/.kakera-hls-merge-"+tk.ID.String()+".tmp", pathalg.LocalPathFlavorPOSIX)
		writeDurableFile(t, cleanerEnv.fs, cleanerEnv.work, tmp, []byte("partial"))
		if _, err := cleanerEnv.sched.Remove(ctx, tk.ID, scheduler.RemoveOptions{DeleteFiles: true}); err != nil {
			t.Fatal(err)
		}
		assertFileExists(t, cleanerEnv.fs, cleanerEnv.work, tmp, false)
		assertFileExists(t, cleanerEnv.fs, cleanerEnv.work, mustDest(t, "videos", pathalg.LocalPathFlavorPOSIX), false)

		var withRootCalls atomic.Int32
		winEnv := newDeleteTestEnv(t, pathalg.LocalPathFlavorWindows, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			return &hookedFS{ScopedRootFS: base, onWithRoot: func() { withRootCalls.Add(1) }}
		}, nil)
		defer winEnv.close(t)
		lowerTarget := mustDir(t, `c:\downloads`, pathalg.LocalPathFlavorWindows)
		upperWork := mustDir(t, `C:\Downloads`, pathalg.LocalPathFlavorWindows)
		if err := winEnv.fs.EnsureRoot(upperWork, 0o755); err != nil {
			t.Fatal(err)
		}
		wt := &task.Task{
			ID: 91, Protocol: task.ProtocolHTTP, State: task.StateCompleted,
			FinalizingPhase: task.FinalizingPhaseNone, QueueOrder: 91, Name: "win",
			URIs: []string{"https://example.com/win"}, TargetDir: lowerTarget, TempDir: algebraic.Some(upperWork),
			Files:     []task.TaskFile{{Index: 0, RelPath: mustDest(t, "sub/f.bin", pathalg.LocalPathFlavorWindows), Length: 4, Selected: true}},
			CreatedAt: winEnv.clk.Now(), UpdatedAt: winEnv.clk.Now(), CompletedAt: algebraic.Some(winEnv.clk.Now()),
		}
		if err := winEnv.repo.CreateTask(ctx, wt); err != nil {
			t.Fatal(err)
		}
		writeDurableFile(t, winEnv.fs, upperWork, mustDest(t, "sub/f.bin", pathalg.LocalPathFlavorWindows), []byte("data"))
		res, err := winEnv.sched.Remove(ctx, wt.ID, scheduler.RemoveOptions{DeleteFiles: true})
		if err != nil || len(res.Warnings) != 0 {
			t.Fatalf("win sameDir res=%+v err=%v", res, err)
		}
		if withRootCalls.Load() != 1 {
			t.Fatalf("withRootCalls = %d, want 1 (Windows case-insensitive sameDir merge)", withRootCalls.Load())
		}
		assertFileExists(t, winEnv.fs, upperWork, mustDest(t, "sub/f.bin", pathalg.LocalPathFlavorWindows), false)
		assertFileExists(t, winEnv.fs, upperWork, mustDest(t, "sub", pathalg.LocalPathFlavorWindows), false)
	})
}

func TestRemove_OnlyIfStoppedFailClosedAndDecrementsStoppedCount(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, nil)
		defer env.close(t)

		paused := env.seedPersistedTask(t, 95, task.StatePaused, false, []string{"p.bin"}, nil)
		done := env.seedPersistedTask(t, 96, task.StateCompleted, true, []string{"d.bin"}, nil)
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatal(err)
		}

		if _, err := env.sched.Remove(ctx, paused.ID, scheduler.RemoveOptions{Purge: true, OnlyIfStopped: true}); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("Remove(OnlyIfStopped) on paused err = %v, want ErrIllegalState", err)
		}
		if _, err := env.sched.Remove(ctx, done.ID, scheduler.RemoveOptions{Purge: true, OnlyIfStopped: true}); err != nil {
			t.Fatalf("Remove(OnlyIfStopped) on completed err = %v", err)
		}
		if _, err := env.sched.GetTask(ctx, done.ID); !errors.Is(err, scheduler.ErrNotFound) {
			t.Fatalf("GetTask(purged) err = %v, want ErrNotFound", err)
		}
		stat, err := env.sched.GlobalStat(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if stat.NumStopped != 0 {
			t.Fatalf("NumStopped = %d, want 0", stat.NumStopped)
		}
	})
}

type gatedStopEngine struct {
	proto       task.Protocol
	schemes     []string
	stopEntered *atomic.Bool
	releaseStop chan struct{}
}

func (e *gatedStopEngine) Protocol() task.Protocol { return e.proto }
func (e *gatedStopEngine) CanHandle(uri string) bool {
	return slices.ContainsFunc(e.schemes, func(s string) bool { return strings.HasPrefix(strings.ToLower(uri), s) })
}
func (e *gatedStopEngine) Start(ctx context.Context, _ *task.Task, _ option.EffectiveTaskOptions, _ ports.SessionCallbacks) (ports.ProtocolSession, error) {
	n, err := conc.NewNursery(ctx)
	if err != nil {
		return nil, err
	}
	return &gatedStopSession{n: n, stopEntered: e.stopEntered, releaseStop: e.releaseStop}, nil
}

type gatedStopSession struct {
	n           *conc.Nursery
	stopEntered *atomic.Bool
	releaseStop chan struct{}
	once        sync.Once
}

func (s *gatedStopSession) Pause(context.Context) error  { return s.blockStop() }
func (s *gatedStopSession) Cancel(context.Context) error { return s.blockStop() }
func (s *gatedStopSession) blockStop() error {
	s.once.Do(func() {
		s.stopEntered.Store(true)
		<-s.releaseStop
	})
	return s.n.Close()
}
func (s *gatedStopSession) UpdateOptions(ports.SessionUpdate) error { return nil }
func (s *gatedStopSession) Snapshot() (task.TaskProgress, task.TaskLiveMetrics) {
	return task.TaskProgress{}, task.TaskLiveMetrics{}
}
func (s *gatedStopSession) Peers() []ports.PeerInfo           { return nil }
func (s *gatedStopSession) OnFinalized([]task.TaskFile) error { return nil }

type spyCleanerEngine struct {
	proto   task.Protocol
	cleanFn func(context.Context, *task.Task) error
}

func (e *spyCleanerEngine) Protocol() task.Protocol { return e.proto }
func (e *spyCleanerEngine) CanHandle(string) bool   { return true }
func (e *spyCleanerEngine) Start(context.Context, *task.Task, option.EffectiveTaskOptions, ports.SessionCallbacks) (ports.ProtocolSession, error) {
	return nil, errors.New("unused")
}
func (e *spyCleanerEngine) CleanupTaskArtifacts(ctx context.Context, t *task.Task) error {
	return e.cleanFn(ctx, t)
}

type failListRepo struct {
	ports.TaskRepo
	fail *atomic.Bool
}

func (r *failListRepo) ListTasks(ctx context.Context, q ports.TaskQuery) ([]*task.Task, error) {
	if r.fail.Load() {
		return nil, errors.New("transient db list failure")
	}
	return r.TaskRepo.ListTasks(ctx, q)
}

type hookedFS struct {
	ports.ScopedRootFS
	onWithRoot func()
	onOpenRead func()
	onRemove   func(pathalg.LocalRootedDest) error
}

func (f *hookedFS) WithRoot(dir pathalg.LocalDir, fn func(ports.RootHandle) error) error {
	if f.onWithRoot != nil {
		f.onWithRoot()
	}
	return fn(&hookedRootHandle{parent: f, dir: dir})
}

type hookedRootHandle struct {
	parent *hookedFS
	dir    pathalg.LocalDir
}

func (h *hookedRootHandle) Flavor() pathalg.LocalPathFlavor {
	return h.parent.LocalPathFlavor()
}

func (h *hookedRootHandle) Lstat(dest pathalg.LocalRootedDest) (ports.FileInfo, error) {
	var fi ports.FileInfo
	err := h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var lErr error
		fi, lErr = root.Lstat(dest)
		return lErr
	})
	return fi, err
}

func (h *hookedRootHandle) ReadFile(dest pathalg.LocalRootedDest) ([]byte, error) {
	var data []byte
	err := h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var rErr error
		data, rErr = root.ReadFile(dest)
		return rErr
	})
	return data, err
}

func (h *hookedRootHandle) OpenRead(dest pathalg.LocalRootedDest) (io.ReadCloser, error) {
	if h.parent.onOpenRead != nil {
		h.parent.onOpenRead()
	}
	var rc io.ReadCloser
	err := h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var oErr error
		rc, oErr = root.OpenRead(dest)
		return oErr
	})
	return rc, err
}

func (h *hookedRootHandle) OpenWriteNew(dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.SyncWriteCloser, error) {
	var wc ports.SyncWriteCloser
	err := h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var oErr error
		wc, oErr = root.OpenWriteNew(dest, perm)
		return oErr
	})
	return wc, err
}

func (h *hookedRootHandle) MkdirAll(dest pathalg.LocalRootedDest, perm fs.FileMode) error {
	return h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.MkdirAll(dest, perm)
	})
}

func (h *hookedRootHandle) AtomicReplace(dest pathalg.LocalRootedDest, data []byte, perm fs.FileMode) error {
	return h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, data, perm)
	})
}

func (h *hookedRootHandle) Rename(src, dst pathalg.LocalRootedDest) error {
	return h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.Rename(src, dst)
	})
}

func (h *hookedRootHandle) Remove(dest pathalg.LocalRootedDest) error {
	if h.parent.onRemove != nil {
		if err := h.parent.onRemove(dest); err != nil {
			return err
		}
	}
	return h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.Remove(dest)
	})
}

func (h *hookedRootHandle) SyncDir(dest algebraic.Option[pathalg.LocalRootedDest]) error {
	return h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.SyncDir(dest)
	})
}
