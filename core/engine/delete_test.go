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

func TestTasksFacade_Remove(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var zero engine.TasksFacade
		var badID task.TaskID
		if _, err := zero.Remove(ctx, badID, engine.RemoveOptions{}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("zero facade err = %v, want ErrEngineClosed", err)
		}

		h := newTestHarness(t, 4242)
		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		if _, err := eng.Tasks().Remove(ctx, badID, engine.RemoveOptions{}); !errors.Is(err, engine.ErrInvalidTaskID) {
			t.Fatalf("invalid id err = %v, want ErrInvalidTaskID", err)
		}
		unknownID := task.TaskID(0xffff)
		if _, err := eng.Tasks().Remove(ctx, unknownID, engine.RemoveOptions{DeleteFiles: true}); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("unknown id err = %v, want ErrNotFound", err)
		}

		if err := h.fs.EnsureRoot(h.targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		rel := mustLocalDest(t, "facade-del.bin")
		writeTestFile(t, h, h.targetDir, rel, []byte("payload"))
		completedID := seedTestTask(t, h, 501, task.StateCompleted, rel, 7, true)
		pausedID := seedTestTask(t, h, 503, task.StatePaused, mustLocalDest(t, "facade-paused.bin"), 7, false)

		if _, err := eng.Tasks().Remove(ctx, pausedID, engine.RemoveOptions{Purge: true, OnlyIfStopped: true}); !errors.Is(err, engine.ErrIllegalState) {
			t.Fatalf("Remove(OnlyIfStopped on paused) err = %v, want ErrIllegalState", err)
		}

		res, err := eng.Tasks().Remove(ctx, completedID, engine.RemoveOptions{DeleteFiles: true, Purge: true, OnlyIfStopped: true})
		if err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if len(res.DeletedFiles) != 1 || len(res.Warnings) != 0 {
			t.Fatalf("res = %+v, want 1 deleted and 0 warnings", res)
		}
		assertTestFileExists(t, h, h.targetDir, rel, false)
		if _, err := eng.Tasks().Get(ctx, completedID); !errors.Is(err, engine.ErrNotFound) {
			t.Fatalf("expected purged task ErrNotFound, got %v", err)
		}

		if err := eng.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := eng.Tasks().Remove(ctx, completedID, engine.RemoveOptions{}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed engine err = %v, want ErrEngineClosed", err)
		}
	})
}

func TestTasksFacade_Remove_PausedKeepsTarget(t *testing.T) {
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
		pausedID := seedTestTask(t, h, 502, task.StatePaused, pausedRel, 4, false)
		writeTestFile(t, h, h.targetDir, pausedPart, []byte("part"))
		writeTestFile(t, h, h.targetDir, pausedRel, []byte("keep"))
		if _, err := eng.Tasks().Remove(ctx, pausedID, engine.RemoveOptions{DeleteFiles: true}); err != nil {
			t.Fatalf("Remove paused: %v", err)
		}
		assertTestFileExists(t, h, h.targetDir, pausedPart, false)
		assertTestFileExists(t, h, h.targetDir, pausedRel, true)
	})
}

func seedTestTask(t *testing.T, h *testHarness, id int64, state task.TaskStateKind, rel pathalg.LocalRootedDest, length int64, completed bool) task.TaskID {
	t.Helper()
	tid := task.TaskID(id)
	now := h.clk.Now()
	tk := &task.Task{
		ID: tid, Protocol: task.ProtocolHTTP, State: state,
		FinalizingPhase: task.FinalizingPhaseNone, QueueOrder: id, Name: rel.Base(),
		URIs: []string{"https://example.com/" + rel.Base()}, TargetDir: h.targetDir,
		Files:     []task.TaskFile{{Index: 0, RelPath: rel, Length: length, CompletedLength: length, Selected: true}},
		CreatedAt: now, UpdatedAt: now,
	}
	if completed {
		tk.CompletedAt = algebraic.Some(now)
	}
	if err := h.repo.CreateTask(context.Background(), tk); err != nil {
		t.Fatal(err)
	}
	return tid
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
