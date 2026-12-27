package ports

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

type HookEvent struct {
	Hook         fsm.HookKind
	TaskID       task.TaskID
	Name         string
	Category     algebraic.Option[task.CategoryName]
	Tags         []task.TagName
	TargetDir    pathalg.LocalDir
	Files        []task.TaskFile
	ErrorKind    task.ErrorKind
	ErrorMessage string
	OccurredAt   time.Time
}

func (e HookEvent) Validate() error {
	switch {
	case !e.Hook.IsValid():
		return fmt.Errorf("%w: invalid hook kind %v", ErrInvalidArgument, e.Hook)
	case !e.TaskID.IsValid():
		return fmt.Errorf("%w: invalid task id %d", ErrInvalidArgument, e.TaskID)
	case !e.TargetDir.IsValid():
		return fmt.Errorf("%w: invalid target dir", ErrInvalidArgument)
	case !e.ErrorKind.IsValid():
		return fmt.Errorf("%w: invalid error kind %d", ErrInvalidArgument, uint8(e.ErrorKind))
	case e.Hook == fsm.HookError && !e.ErrorKind.IsError():
		return fmt.Errorf("%w: error hook requires concrete error kind", ErrInvalidArgument)
	case e.Hook != fsm.HookError && e.ErrorKind != task.ErrorNone:
		return fmt.Errorf("%w: non-error hook %s must not carry error kind %s", ErrInvalidArgument, e.Hook, e.ErrorKind)
	case e.OccurredAt.IsZero():
		return fmt.Errorf("%w: zero occurred_at timestamp", ErrInvalidArgument)
	}
	if cat, ok := e.Category.Get(); ok && !cat.IsValid() {
		return fmt.Errorf("%w: invalid category name", ErrInvalidArgument)
	}
	if err := validateHookEventTags(e.Tags); err != nil {
		return err
	}
	for _, f := range e.Files {
		if err := f.Validate(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidArgument, err)
		}
		if f.RelPath.Flavor() != e.TargetDir.Flavor() {
			return fmt.Errorf("%w: file %d flavor mismatch", ErrFlavorMismatch, f.Index)
		}
	}
	return nil
}

func validateHookEventTags(tags []task.TagName) error {
	if len(tags) == 0 {
		return nil
	}
	if len(tags) > task.MaxTagsPerTask {
		return fmt.Errorf("%w: %w", ErrInvalidArgument, task.ErrTooManyTags)
	}
	seen := make(map[task.TagName]struct{}, len(tags))
	for i, tg := range tags {
		if !tg.IsValid() {
			return fmt.Errorf("%w: invalid tag at index %d", ErrInvalidArgument, i)
		}
		if _, dup := seen[tg]; dup {
			return fmt.Errorf("%w: duplicate tag %q", ErrInvalidArgument, tg)
		}
		seen[tg] = struct{}{}
	}
	return nil
}

func (e HookEvent) Clone() HookEvent {
	out := e
	if e.Tags != nil {
		out.Tags = slices.Clone(e.Tags)
	}
	if e.Files != nil {
		out.Files = slices.Clone(e.Files)
	}
	return out
}

func (e HookEvent) Redacted() HookEvent {
	out := e.Clone()
	if out.ErrorMessage != "" {
		out.ErrorMessage = redact.Text(out.ErrorMessage)
	}
	return out
}

type HookDispatcher interface {
	Dispatch(ctx context.Context, ev HookEvent) error
	Flush(ctx context.Context) error
	Close() error
}
