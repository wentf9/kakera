package engine

import (
	"context"
	"fmt"

	"github.com/wentf9/kakera/core/domain/task"
)

func (f *TasksFacade) SetFilePriorities(ctx context.Context, gid task.GID, priorities map[int]int) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !gid.IsValid() {
		return fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	if err := f.engine.sched.SetFilePriorities(runCtx, gid, priorities); err != nil {
		return f.engine.mapOpErr(runCtx, err)
	}
	return nil
}
