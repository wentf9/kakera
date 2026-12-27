package engine

import (
	"context"
	"fmt"

	"github.com/wentf9/kakera/core/domain/task"
)

func (f *TasksFacade) Recheck(ctx context.Context, id task.TaskID) error {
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
	if err := f.engine.sched.Recheck(runCtx, id); err != nil {
		return f.engine.mapOpErr(runCtx, err)
	}
	return nil
}
