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
	Resume     bool
}

type RenamePathRequest struct {
	OldPath    string
	NewPath    string
	AutoResume bool
}

func (f *TasksFacade) Rename(ctx context.Context, id task.TaskID, name string) (*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !id.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	t, err := f.engine.sched.RenameTask(runCtx, id, name)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return t, nil
}

func (f *TasksFacade) MoveLocation(ctx context.Context, id task.TaskID, req MoveLocationRequest) (*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !id.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	t, err := f.engine.sched.MoveLocation(runCtx, id, scheduler.MoveLocationRequest{
		Dir:        req.Dir,
		MoveFiles:  req.MoveFiles,
		AutoResume: req.AutoResume,
		Resume:     req.Resume,
	})
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return t, nil
}

func (f *TasksFacade) RenamePath(ctx context.Context, id task.TaskID, req RenamePathRequest) (*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !id.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	t, err := f.engine.sched.RenamePath(runCtx, id, scheduler.RenamePathRequest{
		OldPath:    req.OldPath,
		NewPath:    req.NewPath,
		AutoResume: req.AutoResume,
	})
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return t, nil
}
