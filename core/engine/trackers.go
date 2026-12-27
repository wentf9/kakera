package engine

import (
	"context"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type TrackerStatus = ports.TrackerStatus

const (
	TrackerStatusInvalid      = ports.TrackerStatusInvalid
	TrackerStatusDisabled     = ports.TrackerStatusDisabled
	TrackerStatusNotContacted = ports.TrackerStatusNotContacted
	TrackerStatusWorking      = ports.TrackerStatusWorking
	TrackerStatusUpdating     = ports.TrackerStatusUpdating
	TrackerStatusNotWorking   = ports.TrackerStatusNotWorking
)

func AllTrackerStatuses() []TrackerStatus {
	return ports.AllTrackerStatuses()
}

type TrackerInfo = ports.TrackerInfo

func (f *TasksFacade) Trackers(ctx context.Context, id task.TaskID) ([]TrackerInfo, error) {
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
	trackers, err := f.engine.sched.GetTrackers(runCtx, id)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	if len(trackers) == 0 {
		return []TrackerInfo{}, nil
	}
	return slices.Clone(trackers), nil
}

func (f *TasksFacade) Reannounce(ctx context.Context, id task.TaskID) error {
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
	if err := f.engine.sched.Reannounce(runCtx, id); err != nil {
		return f.engine.mapOpErr(runCtx, err)
	}
	return nil
}
