package engine

import (
	"context"
	"fmt"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
)

type RemoveOptions struct {
	Force         bool
	Purge         bool
	DeleteFiles   bool
	OnlyIfStopped bool
}

type RemoveResult struct {
	DeletedFiles []string
	Warnings     []string
}

func (f *TasksFacade) Remove(ctx context.Context, id task.TaskID, opts RemoveOptions) (RemoveResult, error) {
	if !f.IsValid() {
		return RemoveResult{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return RemoveResult{}, err
	}
	defer release()

	if !id.IsValid() {
		return RemoveResult{}, fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	res, err := f.engine.sched.Remove(runCtx, id, scheduler.RemoveOptions{
		Force:         opts.Force,
		Purge:         opts.Purge,
		DeleteFiles:   opts.DeleteFiles,
		OnlyIfStopped: opts.OnlyIfStopped,
	})
	out := RemoveResult{
		DeletedFiles: res.DeletedFiles,
		Warnings:     res.Warnings,
	}
	if err != nil {
		return out, f.engine.mapOpErr(runCtx, err)
	}
	return out, nil
}
