package scheduler_test

import (
	"context"
	"io"
	"io/fs"
	"sync"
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

func TestVerifyDrain_PauseUnpauseReschedulesAfterVerifierExit(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSynctestClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
		baseFS := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		target := mustDir(t, "/mnt/downloads", pathalg.LocalPathFlavorPOSIX)
		work := mustDir(t, "/tmp/work", pathalg.LocalPathFlavorPOSIX)
		if err := baseFS.EnsureRoot(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := baseFS.EnsureRoot(work, 0o755); err != nil {
			t.Fatal(err)
		}

		readEntered := make(chan struct{}, 1)
		releaseRead := make(chan struct{})
		var once sync.Once
		wrappedFS := &verifyBlockingFS{
			ScopedRootFS: baseFS,
			onOpenRead: func() {
				once.Do(func() {
					readEntered <- struct{}{}
					<-releaseRead
				})
			},
		}
		eng := newControlledEngine(task.ProtocolHTTP, baseFS, clk)
		payload := []byte("verify-drain-payload")
		eng.setPayload("https://example.com/vd.bin", payload)

		sched, err := scheduler.New(scheduler.Config{
			Repo:                  repo,
			FS:                    wrappedFS,
			Clock:                 clk,
			Entropy:               sim.NewSeededRand(99),
			Engines:               []ports.ProtocolEngine{eng},
			DefaultTargetDir:      target,
			DefaultTempDir:        algebraic.Some(work),
			ProgressFlushInterval: 50 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Shutdown(context.Background()) }()

		var layer option.TaskOptionLayer
		layer.Out = algebraic.Some("vd.bin")
		layer.Checksum = algebraic.Some(sha256Checksum(t, payload))
		tk, err := sched.AddURI(ctx, scheduler.AddURIRequest{
			URIs:    []string{"https://example.com/vd.bin"},
			Options: layer,
		})
		if err != nil {
			t.Fatal(err)
		}

		waitTaskState(t, sched, clk, tk.GID, task.StateVerifying)
		<-readEntered
		synctest.Wait()

		if err := sched.Pause(ctx, tk.GID, false); err != nil {
			t.Fatalf("Pause: %v", err)
		}
		if err := sched.Unpause(ctx, tk.GID); err != nil {
			t.Fatalf("Unpause: %v", err)
		}
		synctest.Wait()

		got, err := sched.GetTask(ctx, tk.GID)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != task.StatePending {
			t.Fatalf("state while verifier blocked = %s, want pending", got.State)
		}

		close(releaseRead)
		synctest.Wait()
		waitTaskState(t, sched, clk, tk.GID, task.StateCompleted)
	})
}

type verifyBlockingFS struct {
	ports.ScopedRootFS
	onOpenRead func()
}

func (f *verifyBlockingFS) WithRoot(dir pathalg.LocalDir, fn func(ports.RootHandle) error) error {
	return fn(&verifyBlockingHandle{parent: f, dir: dir})
}

type verifyBlockingHandle struct {
	parent *verifyBlockingFS
	dir    pathalg.LocalDir
}

func (h *verifyBlockingHandle) Flavor() pathalg.LocalPathFlavor {
	return h.parent.LocalPathFlavor()
}

func (h *verifyBlockingHandle) Lstat(dest pathalg.LocalRootedDest) (ports.FileInfo, error) {
	var fi ports.FileInfo
	err := h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var lErr error
		fi, lErr = root.Lstat(dest)
		return lErr
	})
	return fi, err
}

func (h *verifyBlockingHandle) ReadFile(dest pathalg.LocalRootedDest) ([]byte, error) {
	var data []byte
	err := h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var rErr error
		data, rErr = root.ReadFile(dest)
		return rErr
	})
	return data, err
}

func (h *verifyBlockingHandle) OpenRead(dest pathalg.LocalRootedDest) (io.ReadCloser, error) {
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

func (h *verifyBlockingHandle) OpenWriteNew(dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.SyncWriteCloser, error) {
	var wc ports.SyncWriteCloser
	err := h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var oErr error
		wc, oErr = root.OpenWriteNew(dest, perm)
		return oErr
	})
	return wc, err
}

func (h *verifyBlockingHandle) MkdirAll(dest pathalg.LocalRootedDest, perm fs.FileMode) error {
	return h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.MkdirAll(dest, perm)
	})
}

func (h *verifyBlockingHandle) AtomicReplace(dest pathalg.LocalRootedDest, data []byte, perm fs.FileMode) error {
	return h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, data, perm)
	})
}

func (h *verifyBlockingHandle) Rename(src, dst pathalg.LocalRootedDest) error {
	return h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.Rename(src, dst)
	})
}

func (h *verifyBlockingHandle) Remove(dest pathalg.LocalRootedDest) error {
	return h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.Remove(dest)
	})
}

func (h *verifyBlockingHandle) SyncDir(dest algebraic.Option[pathalg.LocalRootedDest]) error {
	return h.parent.ScopedRootFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.SyncDir(dest)
	})
}
