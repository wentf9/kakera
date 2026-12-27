package engine

import (
	"context"
	"fmt"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
)

type RemoveOptions struct {
	Force       bool
	Purge       bool
	DeleteFiles bool
}

type RemoveResult struct {
	DeletedFiles []string
	Warnings     []string
}

func (f *TasksFacade) RemoveWithOptions(ctx context.Context, gid task.GID, opts RemoveOptions) (RemoveResult, error) {
	if !f.IsValid() {
		return RemoveResult{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return RemoveResult{}, err
	}
	defer release()

	if !gid.IsValid() {
		return RemoveResult{}, fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	res, err := f.engine.sched.RemoveWithOptions(runCtx, gid, scheduler.RemoveOptions{
		Force:       opts.Force,
		Purge:       opts.Purge,
		DeleteFiles: opts.DeleteFiles,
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
