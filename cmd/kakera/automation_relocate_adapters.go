package main

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/internal/host/automation"
)

//kakera:opaque
//kakera:failclosed
type engineRelocateAdapter struct {
	valid bool
	eng   *engine.Engine
}

var (
	_ automation.RelocateTaskBackend     = (*engineRelocateAdapter)(nil)
	_ automation.RelocateEventSubscriber = (*engineRelocateAdapter)(nil)
)

func newEngineRelocateAdapter(eng *engine.Engine) (*engineRelocateAdapter, error) {
	if eng == nil || !eng.IsValid() {
		return nil, fmt.Errorf("%w: valid Engine is required", automation.ErrInvalidArgument)
	}
	return &engineRelocateAdapter{valid: true, eng: eng}, nil
}

func (a *engineRelocateAdapter) IsValid() bool {
	return a != nil && a.valid && a.eng != nil && a.eng.IsValid()
}

func (a *engineRelocateAdapter) SearchTasks(ctx context.Context, filter automation.RelocateTaskFilter) ([]*task.Task, error) {
	if !a.IsValid() {
		return nil, automation.ErrControllerClosed
	}
	res, err := a.eng.Tasks().Search(ctx, engine.TaskFilter{
		States:    slices.Clone(filter.States),
		Protocols: slices.Clone(filter.Protocols),
		Category:  filter.Category,
		Tags:      slices.Clone(filter.Tags),
		Offset:    filter.Offset,
		Limit:     filter.Limit,
	})
	if err != nil {
		return nil, mapEngineRelocateErr(err)
	}
	return res.Items, nil
}

func (a *engineRelocateAdapter) GetTask(ctx context.Context, id task.TaskID) (*task.Task, error) {
	if !a.IsValid() {
		return nil, automation.ErrControllerClosed
	}
	t, err := a.eng.Tasks().Get(ctx, id)
	if err != nil {
		return nil, mapEngineRelocateErr(err)
	}
	return t, nil
}

func (a *engineRelocateAdapter) MoveLocation(
	ctx context.Context,
	id task.TaskID,
	dir string,
	autoResume, resume bool,
) (*task.Task, error) {
	if !a.IsValid() {
		return nil, automation.ErrControllerClosed
	}
	t, err := a.eng.Tasks().MoveLocation(ctx, id, engine.MoveLocationRequest{
		Dir:        dir,
		MoveFiles:  false,
		AutoResume: autoResume,
		Resume:     resume,
	})
	if err != nil {
		return nil, mapEngineRelocateErr(err)
	}
	return t, nil
}

func (a *engineRelocateAdapter) Subscribe(ctx context.Context) (*events.SystemSubscription, error) {
	if !a.IsValid() {
		return nil, automation.ErrControllerClosed
	}
	sub, err := a.eng.Events().Subscribe(ctx)
	if err != nil {
		return nil, mapEngineRelocateErr(err)
	}
	return sub, nil
}

func mapEngineRelocateErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, engine.ErrEngineClosed):
		return fmt.Errorf("%w: %w", automation.ErrControllerClosed, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, engine.ErrNotFound):
		return fmt.Errorf("%w: %w", automation.ErrNotFound, err)
	case errors.Is(err, engine.ErrIllegalState), errors.Is(err, engine.ErrNotInterruptible):
		return fmt.Errorf("%w: %w", automation.ErrIllegalState, err)
	case errors.Is(err, engine.ErrInvalidPath), errors.Is(err, engine.ErrInvalidTaskID), errors.Is(err, engine.ErrInvalidOption):
		return fmt.Errorf("%w: %w", automation.ErrInvalidArgument, err)
	default:
		return err
	}
}
