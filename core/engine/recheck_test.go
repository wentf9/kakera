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

func TestTasksFacade_Recheck(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		var zero engine.TasksFacade
		var badGID task.GID
		if err := zero.Recheck(ctx, badGID); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("zero facade err = %v, want ErrEngineClosed", err)
		}

		h := newTestHarness(t, 4260)
		eng, err := engine.New(h.baseConfig())
		if err != nil {
			t.Fatalf("engine.New: %v", err)
		}
		defer func() { _ = eng.Close(context.Background()) }()

		if err := eng.Tasks().Recheck(ctx, badGID); !errors.Is(err, engine.ErrInvalidGID) {
			t.Fatalf("invalid gid err = %v, want ErrInvalidGID", err)
		}
		if err := h.fs.EnsureRoot(h.targetDir, 0o755); err != nil {
			t.Fatal(err)
		}
		rel := mustLocalDest(t, "recheck-ok.bin")
		writeTestFile(t, h, h.targetDir, rel, []byte("payload"))
		gid := seedTestTask(t, h, 701, task.StateCompleted, rel, 7, true)

		if err := eng.Tasks().Recheck(ctx, gid); err != nil {
			t.Fatalf("Recheck: %v", err)
		}
		synctest.Wait()
		got, err := eng.Tasks().Get(ctx, gid)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != task.StateCompleted || got.CompletedAt.IsNone() {
			t.Fatalf("expected Completed with CompletedAt preserved, got %+v", got)
		}
		if err := eng.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := eng.Tasks().Recheck(ctx, gid); !errors.Is(err, engine.ErrEngineClosed) {
			t.Fatalf("closed engine err = %v, want ErrEngineClosed", err)
		}
	})
}
