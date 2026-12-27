package engine

import (
	"context"
	"fmt"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
)

type MoveLocationRequest struct {
	Dir        string
	MoveFiles  bool
	AutoResume bool
}

type RenamePathRequest struct {
	OldPath    string
	NewPath    string
	AutoResume bool
}

func (f *TasksFacade) Rename(ctx context.Context, gid task.GID, name string) (*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	t, err := f.engine.sched.RenameTask(runCtx, gid, name)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return t, nil
}

func (f *TasksFacade) MoveLocation(ctx context.Context, gid task.GID, req MoveLocationRequest) (*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	t, err := f.engine.sched.MoveLocation(runCtx, gid, scheduler.MoveLocationRequest{
		Dir:        req.Dir,
		MoveFiles:  req.MoveFiles,
		AutoResume: req.AutoResume,
	})
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return t, nil
}

func (f *TasksFacade) RenamePath(ctx context.Context, gid task.GID, req RenamePathRequest) (*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	t, err := f.engine.sched.RenamePath(runCtx, gid, scheduler.RenamePathRequest{
		OldPath:    req.OldPath,
		NewPath:    req.NewPath,
		AutoResume: req.AutoResume,
	})
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return t, nil
}
