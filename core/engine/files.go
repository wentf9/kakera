package engine

import (
	"context"
	"fmt"

	"github.com/wentf9/kakera/core/domain/task"
)

func (f *TasksFacade) SetFilePriorities(ctx context.Context, id task.TaskID, priorities map[int]int) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !id.IsValid() {
		return fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	if err := f.engine.sched.SetFilePriorities(runCtx, id, priorities); err != nil {
		return f.engine.mapOpErr(runCtx, err)
	}
	return nil
}
