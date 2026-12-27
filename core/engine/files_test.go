package engine_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func seedBTTaskForFacadeTest(t *testing.T, h *testHarness) task.TaskID {
	t.Helper()
	tid := task.TaskID(601)
	now := h.clk.Now()
	tk := &task.Task{
		ID: tid, Protocol: task.ProtocolBitTorrent, State: task.StatePaused,
		FinalizingPhase: task.FinalizingPhaseNone, QueueOrder: 601, Name: "album",
		URIs:      []string{"magnet:?xt=urn:btih:0000000000000000000000000000000000000001"},
		TargetDir: h.targetDir,
		Files: []task.TaskFile{
			{Index: 0, RelPath: mustLocalDest(t, "album/a.bin"), Length: 100, Selected: true, Priority: task.FilePriorityNormal},
			{Index: 1, RelPath: mustLocalDest(t, "album/b.bin"), Length: 200, Selected: true, Priority: task.FilePriorityNormal},
		},
		CreatedAt: now, UpdatedAt: now,
	}
	if err := h.repo.CreateTask(context.Background(), tk); err != nil {
		t.Fatal(err)
	}
	return tid
}

func TestTasksFacade_SetFilePriorities(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var zero engine.TasksFacade
		var badID task.TaskID
		if err := zero.SetFilePriorities(ctx, badID, map[int]int{0: task.FilePriorityHigh}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("zero facade err = %v, want ErrEngineClosed", err)
		}

		h := newTestHarness(t, 4250)
		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		if err := eng.Tasks().SetFilePriorities(ctx, badID, map[int]int{0: task.FilePriorityHigh}); !errors.Is(err, engine.ErrInvalidTaskID) {
			t.Fatalf("invalid id err = %v, want ErrInvalidTaskID", err)
		}

		id := seedBTTaskForFacadeTest(t, h)
		if err := eng.Tasks().SetFilePriorities(ctx, id, map[int]int{0: task.FilePriorityHighest, 1: task.FilePriorityLow}); err != nil {
			t.Fatalf("SetFilePriorities: %v", err)
		}
		got, err := eng.Tasks().Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Files[0].Priority != task.FilePriorityHighest || got.Files[1].Priority != task.FilePriorityLow {
			t.Fatalf("priorities = (%d, %d), want (2, -1)", got.Files[0].Priority, got.Files[1].Priority)
		}
		if got.CompletedAt.IsSome() || got.InfoHash.IsSome() {
			t.Fatalf("unexpected task metadata mutation: %+v", got)
		}

		if err := eng.Tasks().SetFilePriorities(ctx, id, map[int]int{0: 99}); !errors.Is(err, engine.ErrInvalidOption) {
			t.Fatalf("out-of-range priority err = %v, want ErrInvalidOption", err)
		}

		if err := eng.Close(context.Background()); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := eng.Tasks().SetFilePriorities(ctx, id, map[int]int{0: task.FilePriorityHigh}); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed engine err = %v, want ErrEngineClosed", err)
		}
	})
}
