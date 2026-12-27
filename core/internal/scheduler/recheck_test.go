package scheduler_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func buildSingleFileTorrent(name string, pieceLen int64, data []byte) []byte {
	var pieces []byte
	for off := int64(0); off < int64(len(data)); off += pieceLen {
		sum := sha1.Sum(data[off:min(off+pieceLen, int64(len(data)))])
		pieces = append(pieces, sum[:]...)
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "d4:infod6:lengthi%de4:name%d:%s12:piece lengthi%de6:pieces%d:",
		len(data), len(name), name, pieceLen, len(pieces))
	b.Write(pieces)
	b.WriteString("ee")
	return b.Bytes()
}

func waitForTaskState(t *testing.T, sched *scheduler.Scheduler, id task.TaskID, want task.TaskStateKind) *task.Task {
	t.Helper()
	for range 20 {
		synctest.Wait()
		tk, err := sched.GetTask(context.Background(), id)
		if err == nil && tk.State == want {
			return tk
		}
	}
	tk, err := sched.GetTask(context.Background(), id)
	t.Fatalf("timed out waiting for %s state %s (got %+v, err=%v)", id, want, tk, err)
	return nil
}

func TestRecheck_CompletedIntactCorruptAndPausedFlows(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, nil)
		env.proto = task.ProtocolBitTorrent
		defer env.close(t)

		data := []byte("0123456789abcdef")
		blob := buildSingleFileTorrent("a.bin", 16, data)
		rel := mustDest(t, "a.bin", pathalg.LocalPathFlavorPOSIX)
		if err := env.fs.WithRoot(env.target, func(root ports.RootHandle) error {
			return root.AtomicReplace(rel, data, 0o644)
		}); err != nil {
			t.Fatal(err)
		}

		t1 := env.seedPersistedTask(t, 1, task.StateCompleted, true, []string{"a.bin"}, []bool{true})
		t1.MetaBlob = blob
		t1.Files[0].Length = int64(len(data))
		t1.Progress.TotalLength = int64(len(data))
		if err := env.repo.UpdateTask(ctx, t1); err != nil {
			t.Fatal(err)
		}
		origDone := t1.CompletedAt
		if err := env.sched.Recheck(ctx, t1.ID); err != nil {
			t.Fatalf("Recheck intact completed: %v", err)
		}
		got1 := waitForTaskState(t, env.sched, t1.ID, task.StateCompleted)
		if got1.CompletedAt != origDone {
			t.Fatalf("CompletedAt changed: got %v, want %v", got1.CompletedAt, origDone)
		}

		if err := env.fs.WithRoot(env.target, func(root ports.RootHandle) error {
			return root.AtomicReplace(rel, []byte("XXXXXXXXXXXXXXXX"), 0o644)
		}); err != nil {
			t.Fatal(err)
		}
		if err := env.sched.Recheck(ctx, t1.ID); err != nil {
			t.Fatalf("Recheck corrupt completed: %v", err)
		}
		gotErr := waitForTaskState(t, env.sched, t1.ID, task.StateError)
		if gotErr.CompletedAt.IsSome() || gotErr.ErrorKind != task.ErrorChecksumMismatch {
			t.Fatalf("expected Error(ChecksumMismatch) with cleared CompletedAt, got %+v", gotErr)
		}
		if err := env.fs.WithRoot(env.work, func(root ports.RootHandle) error {
			_, err := root.Lstat(mustDest(t, "a.bin.part", pathalg.LocalPathFlavorPOSIX))
			return err
		}); err != nil {
			t.Fatalf("expected a.bin.part staged in workDir: %v", err)
		}
	})
}

func TestRecheck_PausedAndGuards(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, nil, nil)
		env.proto = task.ProtocolBitTorrent
		defer env.close(t)

		pData := []byte("hello-world")
		pRel := mustDest(t, "p.bin", pathalg.LocalPathFlavorPOSIX)
		pPart, err := pRel.WithSuffix(".part")
		if err != nil {
			t.Fatal(err)
		}
		if err := env.fs.WithRoot(env.work, func(root ports.RootHandle) error {
			return root.AtomicReplace(pPart, pData[:5], 0o644)
		}); err != nil {
			t.Fatal(err)
		}
		t2 := env.seedPersistedTask(t, 2, task.StatePaused, false, []string{"p.bin"}, []bool{true})
		t2.Protocol = task.ProtocolHTTP
		t2.URIs = []string{"https://example.com/p.bin"}
		t2.Files[0].Length = int64(len(pData))
		t2.Files[0].CompletedLength = 5
		t2.Progress.TotalLength = int64(len(pData))
		t2.Progress.CompletedLength = 5
		if err := env.repo.UpdateTask(ctx, t2); err != nil {
			t.Fatal(err)
		}
		if err := env.sched.Recheck(ctx, t2.ID); err != nil {
			t.Fatalf("Recheck paused HTTP: %v", err)
		}
		waitForTaskState(t, env.sched, t2.ID, task.StatePaused)

		t3 := env.seedPersistedTask(t, 3, task.StateFinalizing, false, []string{"f.bin"}, []bool{true})
		if err := env.sched.Recheck(ctx, t3.ID); !errors.Is(err, scheduler.ErrNotInterruptible) {
			t.Fatalf("finalizing Recheck err = %v, want ErrNotInterruptible", err)
		}
		t4 := env.seedPersistedTask(t, 4, task.StatePaused, false, []string{"nometa.bin"}, []bool{true})
		t4.MetaBlob = nil
		if err := env.repo.UpdateTask(ctx, t4); err != nil {
			t.Fatal(err)
		}
		if err := env.sched.Recheck(ctx, t4.ID); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("missing MetaBlob Recheck err = %v, want ErrIllegalState", err)
		}
	})
}

type oneShotUpdateFailRepo struct {
	ports.TaskRepo
	targetID    task.TaskID
	targetState task.TaskStateKind
	armed       atomic.Bool
	fired       atomic.Int32
}

func (r *oneShotUpdateFailRepo) UpdateTask(ctx context.Context, tk *task.Task) error {
	if r.armed.Load() && tk.ID == r.targetID && tk.State == r.targetState {
		if r.armed.CompareAndSwap(true, false) {
			r.fired.Add(1)
			return errors.New("transient db update failure")
		}
	}
	return r.TaskRepo.UpdateTask(ctx, tk)
}

func sha256Spec(t *testing.T, data []byte) option.Checksum {
	t.Helper()
	sum := sha256.Sum256(data)
	return mustChecksum(t, "sha-256="+hex.EncodeToString(sum[:]))
}

func newRecheckEnv(
	t *testing.T,
	maxConcurrent int,
	repoWrap func(*sim.SimTaskRepo) ports.TaskRepo,
	fsWrap func(*sim.SimScopedFS) ports.ScopedRootFS,
	hooks ports.HookDispatcher,
) (*deleteTestEnv, *controlledEngine) {
	t.Helper()
	clk := sim.NewSynctestClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
	baseFS := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	baseRepo := sim.NewSimTaskRepo()
	target := mustDir(t, "/mnt/downloads", pathalg.LocalPathFlavorPOSIX)
	work := mustDir(t, "/tmp/work", pathalg.LocalPathFlavorPOSIX)
	if err := baseFS.EnsureRoot(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := baseFS.EnsureRoot(work, 0o755); err != nil {
		t.Fatal(err)
	}
	eng := newControlledEngine(task.ProtocolHTTP, baseFS, clk)
	var repo ports.TaskRepo = baseRepo
	if repoWrap != nil {
		repo = repoWrap(baseRepo)
	}
	var fs ports.ScopedRootFS = baseFS
	if fsWrap != nil {
		fs = fsWrap(baseFS)
	}
	var globalOptsOpt algebraic.Option[option.GlobalOptions]
	if maxConcurrent > 0 {
		goOpts := option.DefaultGlobalOptions()
		goOpts.MaxConcurrentDownloads = maxConcurrent
		globalOptsOpt = algebraic.Some(goOpts)
	}
	sched, err := scheduler.New(scheduler.Config{
		Repo: repo, FS: fs, Clock: clk, Entropy: sim.NewSeededRand(99),
		Engines: []ports.ProtocolEngine{eng}, Hooks: hooks,
		DefaultTargetDir: target, DefaultTempDir: algebraic.Some(work),
		ProgressFlushInterval: 50 * time.Millisecond, GlobalOptions: globalOptsOpt,
		DuplicatePolicy: scheduler.DuplicateAllow,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &deleteTestEnv{
		fs: baseFS, repo: baseRepo, clk: clk, eng: eng,
		proto: task.ProtocolHTTP, sched: sched, target: target, work: work,
	}, eng
}

type targetGateFS struct {
	ports.ScopedRootFS
	target  pathalg.LocalDir
	armed   atomic.Bool
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (f *targetGateFS) WithRoot(dir pathalg.LocalDir, fn func(ports.RootHandle) error) error {
	if f.armed.Load() && dir.Raw() == f.target.Raw() {
		f.once.Do(func() { close(f.entered) })
		<-f.release
	}
	return fn(&hookedRootHandle{parent: &hookedFS{ScopedRootFS: f.ScopedRootFS}, dir: dir})
}

func TestRecheck_SlotIsolationThroughFinalizing(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var gate *targetGateFS
		env, eng := newRecheckEnv(t, 1, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			gate = &targetGateFS{
				ScopedRootFS: base,
				target:       mustDir(t, "/mnt/downloads", pathalg.LocalPathFlavorPOSIX),
				entered:      make(chan struct{}),
				release:      make(chan struct{}),
			}
			return gate
		}, nil)
		var releaseOnce sync.Once
		defer func() { releaseOnce.Do(func() { close(gate.release) }) }()
		defer env.close(t)

		eng.holdStart = true
		t1, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/1.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		t2, err := env.sched.AddURI(ctx, scheduler.AddURIRequest{URIs: []string{"https://example.com/2.bin"}})
		if err != nil {
			t.Fatal(err)
		}
		waitForTaskState(t, env.sched, t1.ID, task.StateActive)
		if got2, _ := env.sched.GetTask(ctx, t2.ID); got2.State != task.StatePending {
			t.Fatalf("t2 = %s, want pending", got2.State)
		}

		data := []byte("complete-payload")
		pPart, err := mustDest(t, "c.bin", pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		if err != nil {
			t.Fatal(err)
		}
		if err := env.fs.WithRoot(env.work, func(root ports.RootHandle) error {
			return root.AtomicReplace(pPart, data, 0o644)
		}); err != nil {
			t.Fatal(err)
		}
		t3 := env.seedPersistedTask(t, 10, task.StatePaused, false, []string{"c.bin"}, []bool{true})
		t3.URIs = []string{"https://example.com/c.bin"}
		t3.Files[0].Length = int64(len(data))
		t3.Files[0].CompletedLength = int64(len(data))
		t3.Progress.TotalLength = int64(len(data))
		t3.Progress.CompletedLength = int64(len(data))
		t3.Options.Checksum = algebraic.Some(sha256Spec(t, data))
		if err := env.repo.UpdateTask(ctx, t3); err != nil {
			t.Fatal(err)
		}

		gate.armed.Store(true)
		if err := env.sched.Recheck(ctx, t3.ID); err != nil {
			t.Fatalf("Recheck t3: %v", err)
		}
		<-gate.entered
		gate.armed.Store(false)
		waitForTaskState(t, env.sched, t3.ID, task.StateFinalizing)

		if err := env.sched.Pause(ctx, t1.ID, false); err != nil {
			t.Fatalf("Pause t1: %v", err)
		}
		waitForTaskState(t, env.sched, t1.ID, task.StatePaused)
		waitForTaskState(t, env.sched, t2.ID, task.StateActive)

		releaseOnce.Do(func() { close(gate.release) })
		waitForTaskState(t, env.sched, t3.ID, task.StateCompleted)
	})
}

func mustWriteTarget(t *testing.T, env *deleteTestEnv, name string, data []byte) {
	t.Helper()
	if err := env.fs.WithRoot(env.target, func(root ports.RootHandle) error {
		return root.AtomicReplace(mustDest(t, name, pathalg.LocalPathFlavorPOSIX), data, 0o644)
	}); err != nil {
		t.Fatal(err)
	}
}

func mustWritePart(t *testing.T, env *deleteTestEnv, name string, data []byte) {
	t.Helper()
	pPart, err := mustDest(t, name, pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.fs.WithRoot(env.work, func(root ports.RootHandle) error {
		return root.AtomicReplace(pPart, data, 0o644)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRecheck_HooksAndErrorClear(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
		hooks, err := sim.NewSimHookDispatcher(clk)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = hooks.Close() }()
		env, _ := newRecheckEnv(t, 0, nil, nil, hooks)
		defer env.close(t)

		data := []byte("0123456789abcdef")
		mustWriteTarget(t, env, "a.bin", data)
		mustWritePart(t, env, "p.bin", data[:5])

		t1 := env.seedPersistedTask(t, 1, task.StateCompleted, true, []string{"a.bin"}, []bool{true})
		t1.Protocol = task.ProtocolBitTorrent
		t1.MetaBlob = buildSingleFileTorrent("a.bin", 16, data)
		t1.Files[0].Length = int64(len(data))
		t1.Progress.TotalLength = int64(len(data))
		if err := env.repo.UpdateTask(ctx, t1); err != nil {
			t.Fatal(err)
		}
		if err := env.sched.Recheck(ctx, t1.ID); err != nil {
			t.Fatal(err)
		}
		waitForTaskState(t, env.sched, t1.ID, task.StateCompleted)

		t2 := env.seedPersistedTask(t, 2, task.StatePaused, false, []string{"p.bin"}, []bool{true})
		t2.URIs = []string{"https://example.com/p.bin"}
		t2.Files[0].Length = int64(len(data))
		t2.Files[0].CompletedLength = 5
		t2.Progress.TotalLength = int64(len(data))
		t2.Progress.CompletedLength = 5
		if err := env.repo.UpdateTask(ctx, t2); err != nil {
			t.Fatal(err)
		}
		if err := env.sched.Recheck(ctx, t2.ID); err != nil {
			t.Fatal(err)
		}
		waitForTaskState(t, env.sched, t2.ID, task.StatePaused)

		t3 := env.seedPersistedTask(t, 3, task.StateError, true, []string{"a.bin"}, []bool{true})
		t3.Protocol = task.ProtocolBitTorrent
		t3.MetaBlob = t1.MetaBlob
		t3.ErrorKind = task.ErrorChecksumMismatch
		t3.ErrorMessage = "previous mismatch"
		t3.Files[0].Length = int64(len(data))
		t3.Progress.TotalLength = int64(len(data))
		if err := env.repo.UpdateTask(ctx, t3); err != nil {
			t.Fatal(err)
		}
		if err := env.sched.Recheck(ctx, t3.ID); err != nil {
			t.Fatal(err)
		}
		got3 := waitForTaskState(t, env.sched, t3.ID, task.StateCompleted)
		if got3.ErrorKind != task.ErrorNone || got3.ErrorMessage != "" {
			t.Fatalf("expected cleared error fields, got kind=%v msg=%q", got3.ErrorKind, got3.ErrorMessage)
		}
		if err := hooks.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		assertNoUnexpectedRecheckHooks(t, hooks.DeliveredEvents(), t1.ID, t2.ID)
	})
}

func assertNoUnexpectedRecheckHooks(t *testing.T, delivered []ports.HookEvent, completedID, pausedID task.TaskID) {
	t.Helper()
	for _, ev := range delivered {
		if ev.TaskID == completedID && ev.Hook == fsm.HookComplete {
			t.Fatalf("unexpected HookComplete for intact completed task %s", completedID)
		}
		if ev.TaskID == pausedID && ev.Hook == fsm.HookPause {
			t.Fatalf("unexpected HookPause for paused incomplete task %s", pausedID)
		}
	}
}

func TestRecheck_CompletedPauseUnpauseClearsCompletedAt(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var blockRead atomic.Bool
		releaseRead := make(chan struct{})
		env, eng := newRecheckEnv(t, 0, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			return &hookedFS{
				ScopedRootFS: base,
				onOpenRead: func() {
					if blockRead.Load() {
						<-releaseRead
					}
				},
			}
		}, nil)
		defer env.close(t)

		data := []byte("0123456789abcdef")
		mustWriteTarget(t, env, "a.bin", data)
		t1 := env.seedPersistedTask(t, 1, task.StateCompleted, true, []string{"a.bin"}, []bool{true})
		t1.URIs = []string{"https://example.com/a.bin"}
		t1.Files[0].Length = int64(len(data))
		t1.Progress.TotalLength = int64(len(data))
		t1.Options.Checksum = algebraic.Some(sha256Spec(t, data))
		if err := env.repo.UpdateTask(ctx, t1); err != nil {
			t.Fatal(err)
		}
		blockRead.Store(true)
		eng.holdStart = true
		if err := env.sched.Recheck(ctx, t1.ID); err != nil {
			t.Fatal(err)
		}
		waitForTaskState(t, env.sched, t1.ID, task.StateVerifying)
		if err := env.sched.Pause(ctx, t1.ID, false); err != nil {
			t.Fatal(err)
		}
		waitForTaskState(t, env.sched, t1.ID, task.StatePaused)
		blockRead.Store(false)
		close(releaseRead)
		synctest.Wait()
		if err := env.sched.Resume(ctx, t1.ID); err != nil {
			t.Fatal(err)
		}
		gotRes := waitForTaskState(t, env.sched, t1.ID, task.StateActive)
		if gotRes.CompletedAt.IsSome() {
			t.Fatalf("expected CompletedAt cleared after Resume, got %v", gotRes.CompletedAt)
		}
	})
}

func TestRecheck_GuardsAndPendingDelete(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		rmEntered := make(chan struct{})
		releaseRm := make(chan struct{})
		var rmOnce sync.Once
		env, _ := newRecheckEnv(t, 0, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			return &hookedFS{
				ScopedRootFS: base,
				onRemove: func(dest pathalg.LocalRootedDest) error {
					rmOnce.Do(func() { close(rmEntered) })
					<-releaseRm
					return nil
				},
			}
		}, nil)
		defer env.close(t)

		for i, st := range []task.TaskStateKind{
			task.StatePending, task.StateActive, task.StateVerifying, task.StateSeeding, task.StateRemoved,
		} {
			tk := env.seedPersistedTask(t, uint64(20+i), st, st == task.StateSeeding, []string{"g.bin"}, []bool{true})
			if err := env.sched.Recheck(ctx, tk.ID); !errors.Is(err, scheduler.ErrIllegalState) {
				t.Fatalf("Recheck(%s) err = %v, want ErrIllegalState", st, err)
			}
		}
		empty := env.seedPersistedTask(t, 30, task.StatePaused, false, nil, nil)
		if err := env.sched.Recheck(ctx, empty.ID); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("Recheck(empty files) err = %v, want ErrIllegalState", err)
		}

		mustWriteTarget(t, env, "del.bin", []byte("x"))
		tDel := env.seedPersistedTask(t, 31, task.StateCompleted, true, []string{"del.bin"}, []bool{true})
		rmDone := make(chan error, 1)
		n := spawnTest(t, func(ctx context.Context) error {
			_, err := env.sched.Remove(ctx, tDel.ID, scheduler.RemoveOptions{DeleteFiles: true})
			rmDone <- err
			return nil
		})
		<-rmEntered
		if err := env.sched.Recheck(ctx, tDel.ID); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("Recheck(pendingFileDeletes) err = %v, want ErrIllegalState", err)
		}
		close(releaseRm)
		if err := <-rmDone; err != nil {
			t.Fatal(err)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRecheck_PauseAndRemoveMidRecheckDrain(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		readEntered := make(chan struct{})
		releaseRead := make(chan struct{})
		var readOnce sync.Once
		env, _ := newRecheckEnv(t, 0, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			return &hookedFS{
				ScopedRootFS: base,
				onOpenRead: func() {
					readOnce.Do(func() { close(readEntered) })
					<-releaseRead
				},
			}
		}, nil)
		defer env.close(t)

		mustWritePart(t, env, "mid.bin", []byte("abc"))
		tMid := env.seedPersistedTask(t, 32, task.StatePaused, false, []string{"mid.bin"}, []bool{true})
		tMid.Files[0].Length = 10
		tMid.Files[0].CompletedLength = 3
		tMid.Progress.TotalLength = 10
		tMid.Progress.CompletedLength = 3
		if err := env.repo.UpdateTask(ctx, tMid); err != nil {
			t.Fatal(err)
		}
		if err := env.sched.Recheck(ctx, tMid.ID); err != nil {
			t.Fatal(err)
		}
		<-readEntered
		if err := env.sched.Pause(ctx, tMid.ID, false); err != nil {
			t.Fatal(err)
		}
		waitForTaskState(t, env.sched, tMid.ID, task.StatePaused)
		if err := env.sched.Recheck(ctx, tMid.ID); !errors.Is(err, scheduler.ErrIllegalState) {
			t.Fatalf("Recheck(draining verifier) err = %v, want ErrIllegalState", err)
		}
		if _, err := env.sched.Remove(ctx, tMid.ID, scheduler.RemoveOptions{}); err != nil {
			t.Fatal(err)
		}
		close(releaseRead)
		synctest.Wait()
		waitForTaskState(t, env.sched, tMid.ID, task.StateRemoved)
	})
}

func TestRecheck_PersistRetryPreservesOutcomeAndProgress(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var fault *oneShotUpdateFailRepo
		env, _ := newRecheckEnv(t, 0, func(base *sim.SimTaskRepo) ports.TaskRepo {
			fault = &oneShotUpdateFailRepo{TaskRepo: base}
			return fault
		}, nil, nil)
		defer env.close(t)

		data := []byte("0123456789abcdef")
		blob := buildSingleFileTorrent("r.bin", 16, data)
		rel := mustDest(t, "r.bin", pathalg.LocalPathFlavorPOSIX)
		if err := env.fs.WithRoot(env.target, func(root ports.RootHandle) error {
			return root.AtomicReplace(rel, data, 0o644)
		}); err != nil {
			t.Fatal(err)
		}
		t1 := env.seedPersistedTask(t, 41, task.StateCompleted, true, []string{"r.bin"}, []bool{true})
		t1.Protocol = task.ProtocolBitTorrent
		t1.MetaBlob = blob
		t1.Files[0].Length = int64(len(data))
		t1.Files[0].CompletedLength = 0
		t1.Progress.TotalLength = int64(len(data))
		if err := env.repo.UpdateTask(ctx, t1); err != nil {
			t.Fatal(err)
		}
		origDone := t1.CompletedAt
		fault.targetID = t1.ID
		fault.targetState = task.StateCompleted
		fault.armed.Store(true)
		if err := env.sched.Recheck(ctx, t1.ID); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if fault.fired.Load() != 1 {
			t.Fatalf("expected 1 VerifyOk transient failure, got %d", fault.fired.Load())
		}
		waitRetry := env.clk.NewTimer(100 * time.Millisecond)
		<-waitRetry.C()
		waitRetry.Stop()
		got1 := waitForTaskState(t, env.sched, t1.ID, task.StateCompleted)
		if got1.CompletedAt != origDone || got1.Files[0].CompletedLength != int64(len(data)) {
			t.Fatalf("VerifyOk retry lost state: done=%v want=%v fileDone=%d",
				got1.CompletedAt, origDone, got1.Files[0].CompletedLength)
		}

		if err := env.fs.WithRoot(env.target, func(root ports.RootHandle) error {
			return root.AtomicReplace(rel, []byte("XXXXXXXXXXXXXXXX"), 0o644)
		}); err != nil {
			t.Fatal(err)
		}
		fault.targetState = task.StateError
		fault.armed.Store(true)
		if err := env.sched.Recheck(ctx, t1.ID); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if fault.fired.Load() != 2 {
			t.Fatalf("expected VerifyFail transient failure (total 2), got %d", fault.fired.Load())
		}
		waitRetry2 := env.clk.NewTimer(100 * time.Millisecond)
		<-waitRetry2.C()
		waitRetry2.Stop()
		gotErr := waitForTaskState(t, env.sched, t1.ID, task.StateError)
		if gotErr.CompletedAt.IsSome() || gotErr.ErrorKind != task.ErrorChecksumMismatch {
			t.Fatalf("VerifyFail retry lost state: %+v", gotErr)
		}
	})
}

type postRenameGateFS struct {
	ports.ScopedRootFS
	armed   atomic.Bool
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (f *postRenameGateFS) RenameAcrossDirs(
	srcDir pathalg.LocalDir, srcDest pathalg.LocalRootedDest,
	dstDir pathalg.LocalDir, dstDest pathalg.LocalRootedDest,
) error {
	if err := f.ScopedRootFS.RenameAcrossDirs(srcDir, srcDest, dstDir, dstDest); err != nil {
		return err
	}
	if f.armed.Load() {
		f.once.Do(func() { close(f.entered) })
		<-f.release
	}
	return nil
}

func TestRecheck_BTRepairStagePauseRaceAndPersistRetryClearsCompletedAt(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("PauseDuringVerifyFailPersistRetry", testRecheckPauseDuringVerifyFailPersistRetry)
	t.Run("PauseUnpauseRaceAfterRepairRename", testRecheckPauseUnpauseRaceAfterRepairRename)
}

func seedCorruptCompletedBTRecheckTask(t *testing.T, env *deleteTestEnv, id uint64, fileName string) *task.Task {
	t.Helper()
	good := append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("B"), 16)...)
	corrupt := append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("X"), 16)...)
	blob := buildSingleFileTorrent(fileName, 16, good)
	mustWriteTarget(t, env, fileName, corrupt)

	tk := env.seedPersistedTask(t, id, task.StateCompleted, true, []string{fileName}, []bool{true})
	tk.Protocol = task.ProtocolBitTorrent
	tk.MetaBlob = blob
	tk.Files[0].Length = 32
	tk.Progress.TotalLength = 32
	if err := env.repo.UpdateTask(context.Background(), tk); err != nil {
		t.Fatal(err)
	}
	return tk
}

func testRecheckPauseDuringVerifyFailPersistRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var fault *oneShotUpdateFailRepo
		clk := sim.NewSynctestClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
		baseFS := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		eng := newControlledEngine(task.ProtocolBitTorrent, baseFS, clk)
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, func(base *sim.SimTaskRepo) ports.TaskRepo {
			fault = &oneShotUpdateFailRepo{TaskRepo: base}
			return fault
		}, nil, eng)
		defer env.close(t)

		tk := seedCorruptCompletedBTRecheckTask(t, env, 51, "rep.bin")
		fault.targetID = tk.ID
		fault.targetState = task.StateError
		fault.armed.Store(true)
		if err := env.sched.Recheck(ctx, tk.ID); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if fault.fired.Load() != 1 {
			t.Fatalf("expected 1 VerifyFail transient DB failure, got %d", fault.fired.Load())
		}

		if err := env.sched.Pause(ctx, tk.ID, false); err != nil {
			t.Fatalf("Pause during persistRetryVerifyFail: %v", err)
		}
		paused := waitForTaskState(t, env.sched, tk.ID, task.StatePaused)
		if paused.CompletedAt.IsSome() || paused.Progress.CompletedLength != 16 {
			t.Fatalf("expected Paused with CompletedAt=None and CompletedLength=16, got %+v", paused)
		}

		eng.holdStart = true
		if err := env.sched.Resume(ctx, tk.ID); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		active := waitForTaskState(t, env.sched, tk.ID, task.StateActive)
		if active.CompletedAt.IsSome() {
			t.Fatalf("expected Active download with CompletedAt=None, got %+v", active)
		}
	})
}

func testRecheckPauseUnpauseRaceAfterRepairRename(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var gate *postRenameGateFS
		clk := sim.NewSynctestClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
		baseFS := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		eng := newControlledEngine(task.ProtocolBitTorrent, baseFS, clk)
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			gate = &postRenameGateFS{
				ScopedRootFS: base,
				entered:      make(chan struct{}),
				release:      make(chan struct{}),
			}
			return gate
		}, eng)
		defer env.close(t)
		var releaseOnce sync.Once
		releaseGate := func() { releaseOnce.Do(func() { close(gate.release) }) }
		defer releaseGate()

		tk := seedCorruptCompletedBTRecheckTask(t, env, 52, "race.bin")
		gate.armed.Store(true)
		if err := env.sched.Recheck(ctx, tk.ID); err != nil {
			t.Fatal(err)
		}
		<-gate.entered

		if err := env.sched.Pause(ctx, tk.ID, false); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if err := env.sched.Resume(ctx, tk.ID); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		synctest.Wait()

		eng.holdStart = true
		releaseGate()
		active := waitForTaskState(t, env.sched, tk.ID, task.StateActive)
		if active.CompletedAt.IsSome() {
			t.Fatalf("expected download repair (Active, CompletedAt=None), got %+v", active)
		}
	})
}

func TestRecheck_RemoveWithoutDeleteFilesDuringVerifyFailPersistRetryPreservesPart(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var fault *oneShotUpdateFailRepo
		clk := sim.NewSynctestClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
		baseFS := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		eng := newControlledEngine(task.ProtocolBitTorrent, baseFS, clk)
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, func(base *sim.SimTaskRepo) ports.TaskRepo {
			fault = &oneShotUpdateFailRepo{TaskRepo: base}
			return fault
		}, nil, eng)
		var closeRepoOnce, closeFirstOnce sync.Once
		closeRepo := func() { closeRepoOnce.Do(func() { _ = env.repo.Close() }) }
		closeFirst := func() { closeFirstOnce.Do(func() { _ = env.sched.Shutdown(ctx) }) }
		defer closeRepo()
		defer closeFirst()

		tk := seedCorruptCompletedBTRecheckTask(t, env, 53, "rem.bin")
		partDest, err := mustDest(t, "rem.bin", pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		if err != nil {
			t.Fatal(err)
		}
		wantCorrupt := append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("X"), 16)...)

		fault.targetID = tk.ID
		fault.targetState = task.StateError
		fault.armed.Store(true)
		if err := env.sched.Recheck(ctx, tk.ID); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if fault.fired.Load() != 1 {
			t.Fatalf("expected 1 VerifyFail transient DB failure, got %d", fault.fired.Load())
		}

		if _, err := env.sched.Remove(ctx, tk.ID, scheduler.RemoveOptions{}); err != nil {
			t.Fatalf("Remove during persistRetryVerifyFail: %v", err)
		}
		removed := waitForTaskState(t, env.sched, tk.ID, task.StateRemoved)
		if removed.CompletedAt.IsSome() || removed.Progress.CompletedLength != 16 {
			t.Fatalf("expected Removed with CompletedAt=None and CompletedLength=16, got %+v", removed)
		}
		assertFileExists(t, env.fs, env.work, partDest, true)

		var shutErr error
		closeFirstOnce.Do(func() { shutErr = env.sched.Shutdown(ctx) })
		if shutErr != nil {
			t.Fatalf("Shutdown first scheduler: %v", shutErr)
		}
		sched2, err := scheduler.New(scheduler.Config{
			Repo: env.repo, FS: env.fs, Clock: env.clk, Entropy: sim.NewSeededRand(100),
			Engines:               []ports.ProtocolEngine{newControlledEngine(task.ProtocolBitTorrent, env.fs, env.clk)},
			DefaultTargetDir:      env.target,
			DefaultTempDir:        algebraic.Some(env.work),
			AutoResumeOnBootstrap: algebraic.Some(false),
			ProgressFlushInterval: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("scheduler.New restart: %v", err)
		}
		defer func() { _ = sched2.Shutdown(ctx) }()
		if err := sched2.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap after restart: %v", err)
		}
		assertFileExists(t, env.fs, env.work, partDest, true)
		if got := readFileMust(t, env.fs, env.work, partDest); !bytes.Equal(got, wantCorrupt) {
			t.Fatalf("staged .part lost across restart: got %q, want %q", got, wantCorrupt)
		}
	})
}

func TestRecheck_ShutdownDrainsGatedBTRepairVerifierAndPreservesPart(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("PauseThenShutdown", func(t *testing.T) {
		testRecheckShutdownDrainsGatedBTRepairVerifier(t, false)
	})
	t.Run("PauseUnpauseThenShutdown", func(t *testing.T) {
		testRecheckShutdownDrainsGatedBTRepairVerifier(t, true)
	})
	t.Run("SharedTempDirDeleteProtectsPausedDrainingVerifierPart", testRecheckSharedTempDirDeleteProtectsDrainingVerifier)
}

func testRecheckShutdownDrainsGatedBTRepairVerifier(t *testing.T, unpauseBeforeShutdown bool) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var gate *postRenameGateFS
		clk := sim.NewSynctestClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
		eng := newTLATrackedEngine(task.ProtocolBitTorrent)
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			gate = &postRenameGateFS{
				ScopedRootFS: base,
				entered:      make(chan struct{}),
				release:      make(chan struct{}),
			}
			return gate
		}, eng)
		defer func() { _ = env.repo.Close() }()
		defer func() { _ = env.sched.Shutdown(context.Background()) }()
		var releaseOnce sync.Once
		releaseGate := func() { releaseOnce.Do(func() { close(gate.release) }) }
		defer releaseGate()

		fileName := "drain-pause.bin"
		if unpauseBeforeShutdown {
			fileName = "drain-unpause.bin"
		}
		tk := seedCorruptCompletedBTRecheckTask(t, env, 54, fileName)
		wantCorruptPayload := append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("X"), 16)...)
		partDest, err := mustDest(t, fileName, pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		if err != nil {
			t.Fatal(err)
		}

		gate.armed.Store(true)
		if err := env.sched.Recheck(ctx, tk.ID); err != nil {
			t.Fatalf("Recheck: %v", err)
		}
		<-gate.entered

		if err := env.sched.Pause(ctx, tk.ID, false); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if unpauseBeforeShutdown {
			if err := env.sched.Resume(ctx, tk.ID); err != nil {
				t.Fatalf("Resume: %v", err)
			}
		}
		synctest.Wait()

		shutdownDone := make(chan error, 1)
		n := spawnTest(t, func(ctx context.Context) error {
			shutdownDone <- env.sched.Shutdown(ctx)
			return nil
		})
		synctest.Wait()
		select {
		case sErr := <-shutdownDone:
			t.Fatalf("Shutdown returned prematurely while verifier was still gated: err=%v", sErr)
		default:
		}

		releaseGate()
		if sErr := <-shutdownDone; sErr != nil {
			t.Fatalf("Shutdown: %v", sErr)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}

		assertPostShutdownReconciledAndBootstrapRepair(t, ctx, env, clk, tk.ID, partDest, wantCorruptPayload, unpauseBeforeShutdown)
	})
}

func assertPostShutdownReconciledAndBootstrapRepair(
	t *testing.T,
	ctx context.Context,
	env *deleteTestEnv,
	clk *sim.SynctestClock,
	id task.TaskID,
	partDest pathalg.LocalRootedDest,
	wantPayload []byte,
	unpauseBeforeShutdown bool,
) {
	t.Helper()
	persisted, err := env.repo.GetTask(ctx, id)
	if err != nil {
		t.Fatalf("repo.GetTask: %v", err)
	}
	wantState := task.StatePaused
	if unpauseBeforeShutdown {
		wantState = task.StatePending
	}
	if persisted.State != wantState || persisted.CompletedAt.IsSome() || persisted.Progress.CompletedLength != 16 {
		t.Fatalf("post-Shutdown persisted task = (state=%s completedAt=%v completed=%d), want (%s None 16)",
			persisted.State, persisted.CompletedAt, persisted.Progress.CompletedLength, wantState)
	}

	eng2 := newTLATrackedEngine(task.ProtocolBitTorrent)
	sched2, err := scheduler.New(scheduler.Config{
		Repo:                  env.repo,
		FS:                    env.fs,
		Clock:                 clk,
		Entropy:               sim.NewSeededRand(78),
		Engines:               []ports.ProtocolEngine{eng2},
		DefaultTargetDir:      env.target,
		DefaultTempDir:        algebraic.Some(env.work),
		AutoResumeOnBootstrap: algebraic.Some(false),
		ProgressFlushInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("scheduler.New(sched2): %v", err)
	}
	defer func() { _ = sched2.Shutdown(ctx) }()
	if err := sched2.Bootstrap(ctx); err != nil {
		t.Fatalf("sched2.Bootstrap: %v", err)
	}

	assertFileExists(t, env.fs, env.work, partDest, true)
	if gotBytes := readFileMust(t, env.fs, env.work, partDest); !bytes.Equal(gotBytes, wantPayload) {
		t.Fatalf("staged .part content lost after Bootstrap: got %q, want %q", gotBytes, wantPayload)
	}

	if !unpauseBeforeShutdown {
		gotPaused := waitForTaskState(t, sched2, id, task.StatePaused)
		if gotPaused.CompletedAt.IsSome() {
			t.Fatalf("expected Paused with CompletedAt=None after Bootstrap, got %v", gotPaused.CompletedAt)
		}
		if err := sched2.Resume(ctx, id); err != nil {
			t.Fatalf("sched2.Resume: %v", err)
		}
	}
	gotResolving := waitForTaskState(t, sched2, id, task.StateResolving)
	if gotResolving.CompletedAt.IsSome() {
		t.Fatalf("expected download repair (Resolving, CompletedAt=None), got %+v", gotResolving)
	}
	assertFileExists(t, env.fs, env.work, partDest, true)
}

func testRecheckSharedTempDirDeleteProtectsDrainingVerifier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var gate *postRenameGateFS
		clk := sim.NewSynctestClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
		baseFS := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		eng := newControlledEngine(task.ProtocolBitTorrent, baseFS, clk)
		env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, nil, func(base *sim.SimScopedFS) ports.ScopedRootFS {
			gate = &postRenameGateFS{
				ScopedRootFS: base,
				entered:      make(chan struct{}),
				release:      make(chan struct{}),
			}
			return gate
		}, eng)
		defer env.close(t)
		var releaseOnce sync.Once
		releaseGate := func() { releaseOnce.Do(func() { close(gate.release) }) }
		defer releaseGate()

		t1 := seedCorruptCompletedBTRecheckTask(t, env, 55, "shared-drain.bin")
		wantPayload := append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("X"), 16)...)
		partDest, err := mustDest(t, "shared-drain.bin", pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		if err != nil {
			t.Fatal(err)
		}

		otherTarget := mustDir(t, "/mnt/other-downloads", pathalg.LocalPathFlavorPOSIX)
		if err := env.fs.EnsureRoot(otherTarget, 0o755); err != nil {
			t.Fatal(err)
		}
		t2 := env.seedPersistedTask(t, 56, task.StateCompleted, true, []string{"shared-drain.bin"}, []bool{true})
		t2.TargetDir = otherTarget
		if err := env.repo.UpdateTask(ctx, t2); err != nil {
			t.Fatal(err)
		}
		writeDurableFile(t, env.fs, otherTarget, mustDest(t, "shared-drain.bin", pathalg.LocalPathFlavorPOSIX), []byte("other-target"))

		gate.armed.Store(true)
		if err := env.sched.Recheck(ctx, t1.ID); err != nil {
			t.Fatalf("Recheck t1: %v", err)
		}
		<-gate.entered
		if err := env.sched.Pause(ctx, t1.ID, false); err != nil {
			t.Fatalf("Pause t1: %v", err)
		}
		synctest.Wait()

		if _, err := env.sched.Remove(ctx, t2.ID, scheduler.RemoveOptions{DeleteFiles: true}); err != nil {
			t.Fatalf("Remove(t2): %v", err)
		}
		assertFileExists(t, env.fs, env.work, partDest, true)

		releaseGate()
		synctest.Wait()
		got1 := waitForTaskState(t, env.sched, t1.ID, task.StatePaused)
		if got1.CompletedAt.IsSome() {
			t.Fatalf("expected t1 CompletedAt=None after verifier exit, got %v", got1.CompletedAt)
		}
		if gotBytes := readFileMust(t, env.fs, env.work, partDest); !bytes.Equal(gotBytes, wantPayload) {
			t.Fatalf("t1 staged .part lost: got %q, want %q", gotBytes, wantPayload)
		}
	})
}

type stagedRecheckUpdateFailRepo struct {
	ports.TaskRepo
	mu        sync.Mutex
	match     func(*task.Task) bool
	remaining int
	fired     int
}

func (r *stagedRecheckUpdateFailRepo) setRule(remaining int, match func(*task.Task) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.remaining = remaining
	r.match = match
}

func (r *stagedRecheckUpdateFailRepo) firedCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fired
}

func (r *stagedRecheckUpdateFailRepo) UpdateTask(ctx context.Context, tk *task.Task) error {
	r.mu.Lock()
	shouldFail := r.remaining != 0 && r.match != nil && r.match(tk)
	if shouldFail {
		if r.remaining > 0 {
			r.remaining--
		}
		r.fired++
	}
	r.mu.Unlock()
	if shouldFail {
		return errors.New("transient staged recheck db update failure")
	}
	return r.TaskRepo.UpdateTask(ctx, tk)
}

func newStagedRecheckRetryEnv(
	t *testing.T,
) (*deleteTestEnv, *tlaTrackedEngine, *stagedRecheckUpdateFailRepo, *postRenameGateFS, func()) {
	t.Helper()
	var fault *stagedRecheckUpdateFailRepo
	var gate *postRenameGateFS
	eng := newTLATrackedEngine(task.ProtocolBitTorrent)
	env := newDeleteTestEnv(t, pathalg.LocalPathFlavorPOSIX, func(base *sim.SimTaskRepo) ports.TaskRepo {
		fault = &stagedRecheckUpdateFailRepo{TaskRepo: base}
		return fault
	}, func(base *sim.SimScopedFS) ports.ScopedRootFS {
		gate = &postRenameGateFS{
			ScopedRootFS: base,
			entered:      make(chan struct{}),
			release:      make(chan struct{}),
		}
		return gate
	}, eng)
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(gate.release) }) }
	return env, eng, fault, gate, releaseGate
}

func seedSiblingCompletedSharedWorkDir(t *testing.T, env *deleteTestEnv, id uint64, fileName string) *task.Task {
	t.Helper()
	otherTarget := mustDir(t, "/mnt/other-downloads", pathalg.LocalPathFlavorPOSIX)
	if err := env.fs.EnsureRoot(otherTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	sib := env.seedPersistedTask(t, id, task.StateCompleted, true, []string{fileName}, []bool{true})
	sib.TargetDir = otherTarget
	if err := env.repo.UpdateTask(context.Background(), sib); err != nil {
		t.Fatal(err)
	}
	writeDurableFile(t, env.fs, otherTarget, mustDest(t, fileName, pathalg.LocalPathFlavorPOSIX), []byte("sibling-target"))
	return sib
}

func TestRecheck_StagedRecheckAfterCancelPersistRetry(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("PauseUnpauseTransientDBErrBlocksSeedingProtectsPartAndReschedules", testRecheckStagedCancelRetryPauseUnpause)
	t.Run("PauseTransientDBErrUserUnpauseAtomicallyClearsCompletedAt", testRecheckStagedCancelRetryUserUnpause)
	t.Run("PauseTransientDBErrUserRemovePreservesPartAcrossRestart", testRecheckStagedCancelRetryUserRemove)
	t.Run("PendingBlockedRetryPauseUnblocksSiblingAndClearsCompletedAt", testRecheckStagedCancelRetryPauseUnblocksSibling)
	t.Run("PauseThenShutdownTransientDBErrRetriesBeforeReturn", func(t *testing.T) {
		testRecheckStagedCancelRetryShutdownTransient(t, false)
	})
	t.Run("PauseUnpauseThenShutdownTransientDBErrRetriesBeforeReturn", func(t *testing.T) {
		testRecheckStagedCancelRetryShutdownTransient(t, true)
	})
	t.Run("PauseThenShutdownPersistentDBErrAbandonsAtWatchdogAndRecoversOnBootstrap", testRecheckStagedCancelRetryShutdownWatchdog)
}

func triggerStagedRecheckCancelGate(
	t *testing.T,
	ctx context.Context,
	sched *scheduler.Scheduler,
	gate *postRenameGateFS,
	id task.TaskID,
	unpause bool,
) {
	t.Helper()
	gate.armed.Store(true)
	if err := sched.Recheck(ctx, id); err != nil {
		t.Fatalf("Recheck: %v", err)
	}
	<-gate.entered
	if err := sched.Pause(ctx, id, false); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if unpause {
		if err := sched.Resume(ctx, id); err != nil {
			t.Fatalf("Resume: %v", err)
		}
	}
}

func assertStagedCancelRetryBlocked(
	t *testing.T,
	ctx context.Context,
	env *deleteTestEnv,
	eng *tlaTrackedEngine,
	fault *stagedRecheckUpdateFailRepo,
	t1, t3 *task.Task,
) {
	t.Helper()
	if fault.firedCount() < 1 {
		t.Fatalf("expected reconcileStagedRecheckAfterCancel DB failure, got %d", fault.firedCount())
	}
	got1, err := env.sched.GetTask(ctx, t1.ID)
	if err != nil || got1.State != task.StatePending || got1.CompletedAt.IsNone() {
		t.Fatalf("expected t1 blocked in Pending with CompletedAt=Some while retry armed, got (%+v, %v)", got1, err)
	}
	got3, err := env.sched.GetTask(ctx, t3.ID)
	if err != nil || got3.State != task.StatePending {
		t.Fatalf("expected t3 blocked by t1 reserved download slot, got (%+v, %v)", got3, err)
	}
	eng.mu.Lock()
	startsWhileBlocked := eng.startCount
	eng.mu.Unlock()
	if startsWhileBlocked != 0 {
		t.Fatalf("expected 0 engine starts while persistRetryStagedRecheck armed, got %d", startsWhileBlocked)
	}
	if err := env.sched.Recheck(ctx, t1.ID); !errors.Is(err, scheduler.ErrIllegalState) {
		t.Fatalf("Recheck while persistRetryStagedRecheck armed = %v, want ErrIllegalState", err)
	}
}

func testRecheckStagedCancelRetryPauseUnpause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env, eng, fault, gate, releaseGate := newStagedRecheckRetryEnv(t)
		defer env.close(t)
		defer releaseGate()

		t1 := seedCorruptCompletedBTRecheckTask(t, env, 61, "retry-race.bin")
		t2 := seedSiblingCompletedSharedWorkDir(t, env, 62, "retry-race.bin")
		t3 := env.seedPersistedTask(t, 63, task.StatePaused, false, []string{"lower-prio.bin"}, []bool{true})
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		snap, err := env.sched.GetGlobalRuntimeSnapshot(ctx)
		if err != nil {
			t.Fatalf("GetGlobalRuntimeSnapshot: %v", err)
		}
		snap.Options.MaxConcurrentDownloads = 1
		if err := env.sched.ApplyGlobalOptions(ctx, snap); err != nil {
			t.Fatalf("ApplyGlobalOptions: %v", err)
		}
		wantPayload := append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("X"), 16)...)
		partDest, err := mustDest(t, "retry-race.bin", pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		if err != nil {
			t.Fatal(err)
		}

		triggerStagedRecheckCancelGate(t, ctx, env.sched, gate, t1.ID, true)
		fault.setRule(-1, func(tk *task.Task) bool {
			return tk.ID == t1.ID && tk.State == task.StatePending && tk.CompletedAt.IsNone()
		})

		releaseGate()
		synctest.Wait()

		if err := env.sched.Resume(ctx, t3.ID); err != nil {
			t.Fatalf("Resume t3: %v", err)
		}
		synctest.Wait()

		assertStagedCancelRetryBlocked(t, ctx, env, eng, fault, t1, t3)

		if _, err := env.sched.Remove(ctx, t2.ID, scheduler.RemoveOptions{DeleteFiles: true}); err != nil {
			t.Fatalf("Remove t2: %v", err)
		}
		assertFileExists(t, env.fs, env.work, partDest, true)

		fault.setRule(0, nil)
		_ = env.clk.Sleep(ctx, 100*time.Millisecond)
		synctest.Wait()

		resolving := waitForTaskState(t, env.sched, t1.ID, task.StateResolving)
		if resolving.CompletedAt.IsSome() || resolving.Progress.CompletedLength != 16 {
			t.Fatalf("expected download repair (Resolving, CompletedAt=None, CompletedLength=16), got %+v", resolving)
		}
		if got3After, _ := env.sched.GetTask(ctx, t3.ID); got3After.State != task.StatePending {
			t.Fatalf("expected t3 still Pending while t1 holds slot, got %s", got3After.State)
		}
		if gotBytes := readFileMust(t, env.fs, env.work, partDest); !bytes.Equal(gotBytes, wantPayload) {
			t.Fatalf("staged .part content lost: got %q, want %q", gotBytes, wantPayload)
		}
	})
}

func testRecheckStagedCancelRetryUserUnpause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env, _, fault, gate, releaseGate := newStagedRecheckRetryEnv(t)
		defer env.close(t)
		defer releaseGate()

		t1 := seedCorruptCompletedBTRecheckTask(t, env, 64, "unpause-retry.bin")
		tSib := seedSiblingCompletedSharedWorkDir(t, env, 65, "unpause-retry.bin")
		partDest1, err := mustDest(t, "unpause-retry.bin", pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		if err != nil {
			t.Fatal(err)
		}

		gate.armed.Store(true)
		if err := env.sched.Recheck(ctx, t1.ID); err != nil {
			t.Fatalf("Recheck t1: %v", err)
		}
		<-gate.entered
		if err := env.sched.Pause(ctx, t1.ID, false); err != nil {
			t.Fatalf("Pause t1: %v", err)
		}
		fault.setRule(-1, func(tk *task.Task) bool {
			return tk.ID == t1.ID && tk.CompletedAt.IsNone()
		})
		releaseGate()
		synctest.Wait()
		if fault.firedCount() < 1 {
			t.Fatalf("expected initial reconcileStagedRecheckAfterCancel DB failure")
		}

		if err := env.sched.Resume(ctx, t1.ID); err == nil {
			t.Fatalf("expected Resume error while DB fault active")
		}
		if got1, _ := env.sched.GetTask(ctx, t1.ID); got1.State != task.StatePaused || got1.CompletedAt.IsNone() {
			t.Fatalf("expected rollback to Paused with CompletedAt=Some, got %+v", got1)
		}
		if _, err := env.sched.Remove(ctx, tSib.ID, scheduler.RemoveOptions{DeleteFiles: true}); err != nil {
			t.Fatalf("Remove sibling: %v", err)
		}
		assertFileExists(t, env.fs, env.work, partDest1, true)

		fault.setRule(0, nil)
		if err := env.sched.Resume(ctx, t1.ID); err != nil {
			t.Fatalf("Resume t1: %v", err)
		}
		gotRes := waitForTaskState(t, env.sched, t1.ID, task.StateResolving)
		if gotRes.CompletedAt.IsSome() || gotRes.Progress.CompletedLength != 16 {
			t.Fatalf("expected download repair (Resolving, CompletedAt=None, CompletedLength=16), got %+v", gotRes)
		}
	})
}

func testRecheckStagedCancelRetryUserRemove(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env, _, fault, gate, releaseGate := newStagedRecheckRetryEnv(t)
		var closeRepoOnce, closeFirstOnce sync.Once
		defer func() { closeRepoOnce.Do(func() { _ = env.repo.Close() }) }()
		defer func() { closeFirstOnce.Do(func() { _ = env.sched.Shutdown(ctx) }) }()
		defer releaseGate()

		tk := seedCorruptCompletedBTRecheckTask(t, env, 67, "remove-staged-retry.bin")
		partDest, err := mustDest(t, "remove-staged-retry.bin", pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		if err != nil {
			t.Fatal(err)
		}
		wantPayload := append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("X"), 16)...)

		gate.armed.Store(true)
		if err := env.sched.Recheck(ctx, tk.ID); err != nil {
			t.Fatalf("Recheck: %v", err)
		}
		<-gate.entered
		if err := env.sched.Pause(ctx, tk.ID, false); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		fault.setRule(-1, func(cur *task.Task) bool {
			return cur.ID == tk.ID && cur.State == task.StatePaused && cur.CompletedAt.IsNone()
		})
		releaseGate()
		synctest.Wait()
		if fault.firedCount() < 1 {
			t.Fatalf("expected reconcileStagedRecheckAfterCancel DB failure")
		}

		fault.setRule(0, nil)
		if _, err := env.sched.Remove(ctx, tk.ID, scheduler.RemoveOptions{}); err != nil {
			t.Fatalf("Remove during persistRetryStagedRecheck: %v", err)
		}
		removed := waitForTaskState(t, env.sched, tk.ID, task.StateRemoved)
		if removed.CompletedAt.IsSome() || removed.Progress.CompletedLength != 16 {
			t.Fatalf("expected Removed with CompletedAt=None and CompletedLength=16, got %+v", removed)
		}

		var shutErr error
		closeFirstOnce.Do(func() { shutErr = env.sched.Shutdown(ctx) })
		if shutErr != nil {
			t.Fatalf("Shutdown: %v", shutErr)
		}
		sched2, err := scheduler.New(scheduler.Config{
			Repo: env.repo, FS: env.fs, Clock: env.clk, Entropy: sim.NewSeededRand(167),
			Engines:               []ports.ProtocolEngine{newTLATrackedEngine(task.ProtocolBitTorrent)},
			DefaultTargetDir:      env.target,
			DefaultTempDir:        algebraic.Some(env.work),
			AutoResumeOnBootstrap: algebraic.Some(false),
			ProgressFlushInterval: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("scheduler.New restart: %v", err)
		}
		defer func() { _ = sched2.Shutdown(ctx) }()
		if err := sched2.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap after restart: %v", err)
		}
		assertFileExists(t, env.fs, env.work, partDest, true)
		if got := readFileMust(t, env.fs, env.work, partDest); !bytes.Equal(got, wantPayload) {
			t.Fatalf("staged .part lost across restart: got %q, want %q", got, wantPayload)
		}
	})
}

func testRecheckStagedCancelRetryPauseUnblocksSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env, _, fault, gate, releaseGate := newStagedRecheckRetryEnv(t)
		defer env.close(t)
		defer releaseGate()

		t1 := seedCorruptCompletedBTRecheckTask(t, env, 68, "pause-unblock.bin")
		t2 := env.seedPersistedTask(t, 69, task.StatePaused, false, []string{"lower-prio2.bin"}, []bool{true})
		if err := env.sched.Bootstrap(ctx); err != nil {
			t.Fatalf("Bootstrap: %v", err)
		}
		snap, err := env.sched.GetGlobalRuntimeSnapshot(ctx)
		if err != nil {
			t.Fatalf("GetGlobalRuntimeSnapshot: %v", err)
		}
		snap.Options.MaxConcurrentDownloads = 1
		if err := env.sched.ApplyGlobalOptions(ctx, snap); err != nil {
			t.Fatalf("ApplyGlobalOptions: %v", err)
		}

		triggerStagedRecheckCancelGate(t, ctx, env.sched, gate, t1.ID, true)
		fault.setRule(-1, func(tk *task.Task) bool {
			return tk.ID == t1.ID && tk.State == task.StatePending && tk.CompletedAt.IsNone()
		})
		releaseGate()
		synctest.Wait()
		if fault.firedCount() < 1 {
			t.Fatalf("expected reconcileStagedRecheckAfterCancel DB failure")
		}
		if err := env.sched.Resume(ctx, t2.ID); err != nil {
			t.Fatalf("Resume t2: %v", err)
		}
		synctest.Wait()
		if got2, _ := env.sched.GetTask(ctx, t2.ID); got2.State != task.StatePending {
			t.Fatalf("expected t2 waiting behind t1 reserved slot, got %s", got2.State)
		}

		fault.setRule(0, nil)
		if err := env.sched.Pause(ctx, t1.ID, false); err != nil {
			t.Fatalf("Pause t1: %v", err)
		}
		got1 := waitForTaskState(t, env.sched, t1.ID, task.StatePaused)
		if got1.CompletedAt.IsSome() || got1.Progress.CompletedLength != 16 {
			t.Fatalf("expected t1 Paused with CompletedAt=None and CompletedLength=16, got %+v", got1)
		}
		waitForTaskState(t, env.sched, t2.ID, task.StateResolving)
	})
}

func testRecheckStagedCancelRetryShutdownTransient(t *testing.T, unpauseBeforeShutdown bool) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env, _, fault, gate, releaseGate := newStagedRecheckRetryEnv(t)
		defer func() { _ = env.repo.Close() }()
		defer func() { _ = env.sched.Shutdown(context.Background()) }()
		defer releaseGate()

		fileName := "shutdown-retry-pause.bin"
		id := uint64(70)
		wantState := task.StatePaused
		if unpauseBeforeShutdown {
			fileName = "shutdown-retry-pending.bin"
			id = 71
			wantState = task.StatePending
		}
		tk := seedCorruptCompletedBTRecheckTask(t, env, id, fileName)
		wantPayload := append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("X"), 16)...)
		partDest, err := mustDest(t, fileName, pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		if err != nil {
			t.Fatal(err)
		}

		gate.armed.Store(true)
		if err := env.sched.Recheck(ctx, tk.ID); err != nil {
			t.Fatalf("Recheck: %v", err)
		}
		<-gate.entered
		if err := env.sched.Pause(ctx, tk.ID, false); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if unpauseBeforeShutdown {
			if err := env.sched.Resume(ctx, tk.ID); err != nil {
				t.Fatalf("Resume: %v", err)
			}
		}
		synctest.Wait()

		fault.setRule(2, func(cur *task.Task) bool {
			return cur.ID == tk.ID && cur.State == wantState && cur.CompletedAt.IsNone()
		})

		shutDone := make(chan error, 1)
		n := spawnTest(t, func(sctx context.Context) error {
			shutDone <- env.sched.Shutdown(sctx)
			return nil
		})
		synctest.Wait()
		select {
		case sErr := <-shutDone:
			t.Fatalf("Shutdown returned prematurely while verifier was gated: err=%v", sErr)
		default:
		}

		releaseGate()
		if sErr := <-shutDone; sErr != nil {
			t.Fatalf("Shutdown: %v", sErr)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		if fault.firedCount() != 2 {
			t.Fatalf("expected 2 transient DB failures before Shutdown succeeded, got %d", fault.firedCount())
		}

		assertPostShutdownReconciledAndBootstrapRepair(t, ctx, env, env.clk, tk.ID, partDest, wantPayload, unpauseBeforeShutdown)
	})
}

func assertWatchdogAbandonedBootstrapRepair(
	t *testing.T,
	ctx context.Context,
	env *deleteTestEnv,
	id task.TaskID,
	partDest pathalg.LocalRootedDest,
	wantPayload []byte,
) {
	t.Helper()
	sched2, err := scheduler.New(scheduler.Config{
		Repo: env.repo, FS: env.fs, Clock: env.clk, Entropy: sim.NewSeededRand(172),
		Engines:               []ports.ProtocolEngine{newTLATrackedEngine(task.ProtocolBitTorrent)},
		DefaultTargetDir:      env.target,
		DefaultTempDir:        algebraic.Some(env.work),
		AutoResumeOnBootstrap: algebraic.Some(false),
		ProgressFlushInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("scheduler.New restart: %v", err)
	}
	defer func() { _ = sched2.Shutdown(ctx) }()
	if err := sched2.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	assertFileExists(t, env.fs, env.work, partDest, true)
	if got := readFileMust(t, env.fs, env.work, partDest); !bytes.Equal(got, wantPayload) {
		t.Fatalf("staged .part lost after watchdog Bootstrap: got %q, want %q", got, wantPayload)
	}
	gotPaused := waitForTaskState(t, sched2, id, task.StatePaused)
	if gotPaused.CompletedAt.IsSome() {
		t.Fatalf("expected Bootstrap to clear CompletedAt, got %v", gotPaused.CompletedAt)
	}
	if err := sched2.Resume(ctx, id); err != nil {
		t.Fatalf("Resume after Bootstrap: %v", err)
	}
	gotRes := waitForTaskState(t, sched2, id, task.StateResolving)
	if gotRes.CompletedAt.IsSome() {
		t.Fatalf("expected download repair (Resolving, CompletedAt=None), got %+v", gotRes)
	}
}

func testRecheckStagedCancelRetryShutdownWatchdog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		env, _, fault, gate, releaseGate := newStagedRecheckRetryEnv(t)
		defer func() { _ = env.repo.Close() }()
		defer func() { _ = env.sched.Shutdown(context.Background()) }()
		defer releaseGate()

		tk := seedCorruptCompletedBTRecheckTask(t, env, 72, "shutdown-watchdog.bin")
		wantPayload := append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("X"), 16)...)
		partDest, err := mustDest(t, "shutdown-watchdog.bin", pathalg.LocalPathFlavorPOSIX).WithSuffix(".part")
		if err != nil {
			t.Fatal(err)
		}

		triggerStagedRecheckCancelGate(t, ctx, env.sched, gate, tk.ID, false)
		fault.setRule(-1, func(cur *task.Task) bool {
			return cur.ID == tk.ID && cur.State == task.StatePaused && cur.CompletedAt.IsNone()
		})

		shutStart := env.clk.Now()
		shutDone := make(chan error, 1)
		n := spawnTest(t, func(sctx context.Context) error {
			shutDone <- env.sched.Shutdown(sctx)
			return nil
		})
		synctest.Wait()
		releaseGate()
		if sErr := <-shutDone; sErr != nil {
			t.Fatalf("Shutdown(Background) err = %v, want nil", sErr)
		}
		if err := n.Close(); err != nil {
			t.Fatal(err)
		}
		if elapsed := env.clk.Since(shutStart); elapsed < 2*time.Second {
			t.Fatalf("Shutdown abandoned persistRetryStagedRecheck too early: elapsed=%v, want >= 2s", elapsed)
		}

		persisted, err := env.repo.GetTask(ctx, tk.ID)
		if err != nil || persisted.State != task.StatePaused || persisted.CompletedAt.IsNone() {
			t.Fatalf("expected Paused with CompletedAt=Some after watchdog abandon, got (%+v, %v)", persisted, err)
		}
		fault.setRule(0, nil)
		assertWatchdogAbandonedBootstrapRepair(t, ctx, env, tk.ID, partDest, wantPayload)
	})
}
