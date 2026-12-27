package engine_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/ports"
)

func TestTasksFacade_RemoveWithOptions(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var zero engine.TasksFacade
		var badGID task.GID
		if _, err := zero.RemoveWithOptions(ctx, badGID, engine.RemoveOptions{}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("zero facade err = %v, want ErrEngineClosed", err)
		}

		h := newTestHarness(t, 4242)
		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		if _, err := eng.Tasks().RemoveWithOptions(ctx, badGID, engine.RemoveOptions{}); !errors.Is(err, engine.ErrInvalidGID) {
			t.Fatalf("invalid gid err = %v, want ErrInvalidGID", err)
		}
		unknownGID, err := task.ParseGID("000000000000ffff")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Tasks().RemoveWithOptions(ctx, unknownGID, engine.RemoveOptions{DeleteFiles: true}); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("unknown gid err = %v, want ErrNotFound", err)
		}

		if err := h.fs.EnsureRoot(h.targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		rel := mustLocalDest(t, "facade-del.bin")
		writeTestFile(t, h, h.targetDir, rel, []byte("payload"))
		completedGID := seedTestTask(t, h, 501, task.StateCompleted, rel, 7, true)

		res, err := eng.Tasks().RemoveWithOptions(ctx, completedGID, engine.RemoveOptions{DeleteFiles: true, Purge: true})
		if err != nil {
			t.Fatalf("RemoveWithOptions: %v", err)
		}
		if len(res.DeletedFiles) != 1 || len(res.Warnings) != 0 {
			t.Fatalf("res = %+v, want 1 deleted and 0 warnings", res)
		}
		assertTestFileExists(t, h, h.targetDir, rel, false)
		if _, err := eng.Tasks().Get(ctx, completedGID); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("expected purged task ErrNotFound, got %v", err)
		}

		if err := eng.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := eng.Tasks().RemoveWithOptions(ctx, completedGID, engine.RemoveOptions{}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed engine err = %v, want ErrEngineClosed", err)
		}
	})
}

func TestTasksFacade_RemoveWithOptions_PausedKeepsTarget(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		h := newTestHarness(t, 4243)
		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()
		if err := h.fs.EnsureRoot(h.targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		pausedRel := mustLocalDest(t, "paused-del.bin")
		pausedPart, err := pausedRel.WithSuffix(".part")
		if err != nil {
			t.Fatal(err)
		}
		pausedGID := seedTestTask(t, h, 502, task.StatePaused, pausedRel, 4, false)
		writeTestFile(t, h, h.targetDir, pausedPart, []byte("part"))
		writeTestFile(t, h, h.targetDir, pausedRel, []byte("keep"))
		if _, err := eng.Tasks().RemoveWithOptions(ctx, pausedGID, engine.RemoveOptions{DeleteFiles: true}); err != nil {
			t.Fatalf("RemoveWithOptions paused: %v", err)
		}
		assertTestFileExists(t, h, h.targetDir, pausedPart, false)
		assertTestFileExists(t, h, h.targetDir, pausedRel, true)
	})
}

func seedTestTask(t *testing.T, h *testHarness, id uint64, state task.TaskStateKind, rel pathalg.LocalRootedDest, length int64, completed bool) task.GID {
	t.Helper()
	tid := task.TaskID(id)
	gid, err := task.GIDFromTaskID(tid)
	if err != nil {
		t.Fatal(err)
	}
	now := h.clk.Now()
	tk := &task.Task{
		ID: tid, GID: gid, Protocol: task.ProtocolHTTP, State: state,
		FinalizingPhase: task.FinalizingPhaseNone, QueueOrder: int64(id), Name: rel.Base(),
		URIs: []string{"https://example.com/" + rel.Base()}, TargetDir: h.targetDir,
		Files:     []task.TaskFile{{Index: 1, RelPath: rel, Length: length, CompletedLength: length, Selected: true}},
		CreatedAt: now, UpdatedAt: now,
	}
	if completed {
		tk.CompletedAt = algebraic.Some(now)
	}
	if err := h.repo.CreateTask(context.Background(), tk); err != nil {
		t.Fatal(err)
	}
	return gid
}

func writeTestFile(t *testing.T, h *testHarness, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, data []byte) {
	t.Helper()
	if err := h.fs.WithRoot(dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, data, 0o644)
	}); err != nil {
		t.Fatalf("AtomicReplace(%s): %v", dest, err)
	}
}

func assertTestFileExists(t *testing.T, h *testHarness, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, want bool) {
	t.Helper()
	exists := false
	err := h.fs.WithRoot(dir, func(root ports.RootHandle) error {
		_, lErr := root.Lstat(dest)
		if lErr == nil {
			exists = true
			return nil
		}
		if errors.Is(lErr, ports.ErrNotFound) {
			return nil
		}
		return lErr
	})
	if err != nil {
		t.Fatalf("Lstat(%s): %v", dest, err)
	}
	if exists != want {
		t.Fatalf("file %s exists = %v, want %v", dest, exists, want)
	}
}
