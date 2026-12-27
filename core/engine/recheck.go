package engine

import (
	"context"
	"fmt"

	"github.com/wentf9/kakera/core/domain/task"
)

func (f *TasksFacade) Recheck(ctx context.Context, gid task.GID) error {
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
	if err := f.engine.sched.Recheck(runCtx, gid); err != nil {
		return f.engine.mapOpErr(runCtx, err)
	}
	return nil
}
