package engine

import (
	"context"
	"fmt"

	"github.com/wentf9/kakera/core/domain/task"
)

// FinishRecording 通知正在录制的直播任务停止拉取新分片并优雅交付已录制文件。
func (f *TasksFacade) FinishRecording(ctx context.Context, id task.TaskID) error {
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
	if err := f.engine.sched.FinishRecording(runCtx, id); err != nil {
		return f.engine.mapOpErr(runCtx, err)
	}
	return nil
}
