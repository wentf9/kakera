package scheduler

import (
	"context"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type taskTagMutMode uint8

const (
	taskTagSet taskTagMutMode = iota + 1
	taskTagAdd
	taskTagRemove
)

type (
	ctrlSetTaskCategory struct {
		ctx      context.Context
		gid      task.GID
		category algebraic.Option[task.CategoryName]
		reply    chan taskResult
	}
	ctrlUpdateTaskTags struct {
		ctx   context.Context
		gid   task.GID
		mode  taskTagMutMode
		tags  []task.TagName
		reply chan taskResult
	}
)

func (ctrlSetTaskCategory) isSchedCtrl() {}
func (ctrlUpdateTaskTags) isSchedCtrl()  {}

func (s *Scheduler) SetTaskCategory(ctx context.Context, gid task.GID, category algebraic.Option[task.CategoryName]) (*task.Task, error) {
	if !gid.IsValid() {
		if err := s.checkOpen(ctx); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	res, err := sendCtrlVal(ctx, s, func(reply chan taskResult) schedCtrl {
		return ctrlSetTaskCategory{ctx: ctx, gid: gid, category: category, reply: reply}
	})
	return res.task, firstErr(err, res.err)
}

func (s *Scheduler) SetTaskTags(ctx context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	return s.sendTaskTagsCtrl(ctx, gid, taskTagSet, tags)
}

func (s *Scheduler) AddTaskTags(ctx context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	return s.sendTaskTagsCtrl(ctx, gid, taskTagAdd, tags)
}

func (s *Scheduler) RemoveTaskTags(ctx context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	return s.sendTaskTagsCtrl(ctx, gid, taskTagRemove, tags)
}

func (s *Scheduler) sendTaskTagsCtrl(ctx context.Context, gid task.GID, mode taskTagMutMode, tags []task.TagName) (*task.Task, error) {
	if !gid.IsValid() {
		if err := s.checkOpen(ctx); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	res, err := sendCtrlVal(ctx, s, func(reply chan taskResult) schedCtrl {
		return ctrlUpdateTaskTags{ctx: ctx, gid: gid, mode: mode, tags: slices.Clone(tags), reply: reply}
	})
	return res.task, firstErr(err, res.err)
}

func (s *Scheduler) validateAndNormalizeTaskTaxonomy(
	catOpt algebraic.Option[task.CategoryName],
	tags []task.TagName,
) ([]task.TagName, error) {
	if cat, ok := catOpt.Get(); ok {
		if !cat.IsValid() {
			return nil, fmt.Errorf("%w: invalid category name", ErrInvalidOption)
		}
		if _, exists := s.categories[cat]; !exists {
			return nil, fmt.Errorf("%w: category %s", ErrNotFound, cat)
		}
	}
	normTags, err := task.NormalizeTagNames(tags)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidOption, err)
	}
	return normTags, nil
}

func (s *Scheduler) validateTaskTaxonomyMutationState(entry *taskEntry) error {
	if entry.task.State == task.StateFinalizing {
		return fmt.Errorf("%w: cannot modify task taxonomy while finalizing", ErrNotInterruptible)
	}
	if _, deleting := s.pendingFileDeletes[entry.task.ID]; deleting {
		return fmt.Errorf("%w: task %s is pending file deletion", ErrIllegalState, entry.task.GID)
	}
	if err := s.rejectIfPendingFileMove(entry.task.ID, entry.task.GID); err != nil {
		return err
	}
	return nil
}

func (s *Scheduler) handleSetTaskCategory(
	ctx context.Context,
	gid task.GID,
	category algebraic.Option[task.CategoryName],
) (*task.Task, error) {
	if s.shuttingDown {
		return nil, ErrSchedulerClosed
	}
	if cat, ok := category.Get(); ok {
		if !cat.IsValid() {
			return nil, fmt.Errorf("%w: invalid category name", ErrInvalidOption)
		}
		if _, exists := s.categories[cat]; !exists {
			return nil, fmt.Errorf("%w: category %s", ErrNotFound, cat)
		}
	}
	entry, err := s.lookupOrLoadEntry(ctx, gid)
	if err != nil {
		return nil, err
	}
	if err := s.validateTaskTaxonomyMutationState(entry); err != nil {
		return nil, err
	}

	candidate := entry.task.Clone()
	candidate.Category = category
	candidate.UpdatedAt = s.cfg.clock.Now()

	if entry.task.State.IsTerminal() {
		if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
			return nil, mapRepoErr(err)
		}
		return &candidate, nil
	}

	eff, err := s.resolveOptionsForTaskLayers(candidate.Options, candidate.Category, candidate.URIs)
	if err != nil {
		return nil, err
	}
	if isWaitingReportState(entry.task.State) && entry.task.CompletedAt.IsNone() &&
		!hasAnyTaskProgress(&entry.task) && !entry.hasLiveWorker() && !s.isTaskDraining(entry.task.ID) {
		nextTarget, nextTemp, dirErr := s.resolveTaskDirs(eff)
		if dirErr != nil {
			return nil, dirErr
		}
		if candidate.Options.Dir.IsNone() {
			candidate.TargetDir = nextTarget
		}
		if candidate.Options.TempDir.IsNone() {
			candidate.TempDir = nextTemp
		}
	}

	if err := s.commitTaskCategoryUpdate(ctx, entry, candidate, eff); err != nil {
		return nil, err
	}
	cp := entry.task.Clone()
	return &cp, nil
}

func (s *Scheduler) commitTaskCategoryUpdate(
	ctx context.Context,
	entry *taskEntry,
	candidate task.Task,
	eff option.EffectiveTaskOptions,
) error {
	if entry.session != nil {
		prevEff, prevErr := s.resolveTaskOptions(&entry.task)
		if err := entry.session.UpdateOptions(ports.SessionUpdate{Options: eff}); err != nil {
			return mapSessionUpdateErr(err)
		}
		if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
			if prevErr == nil {
				_ = entry.session.UpdateOptions(ports.SessionUpdate{Options: prevEff})
			}
			return mapRepoErr(err)
		}
		entry.task = candidate
		return nil
	}
	if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
		return mapRepoErr(err)
	}
	entry.task = candidate
	if entry.activeSessionGen != 0 {
		entry.pendingOptsUpdate = true
	}
	return nil
}

func (s *Scheduler) handleUpdateTaskTags(
	ctx context.Context,
	gid task.GID,
	mode taskTagMutMode,
	tags []task.TagName,
) (*task.Task, error) {
	if s.shuttingDown {
		return nil, ErrSchedulerClosed
	}
	if err := validateTaskTagInputs(mode, tags); err != nil {
		return nil, err
	}
	entry, err := s.lookupOrLoadEntry(ctx, gid)
	if err != nil {
		return nil, err
	}
	if err := s.validateTaskTaxonomyMutationState(entry); err != nil {
		return nil, err
	}
	nextTags, err := computeNextTaskTags(entry.task.Tags, mode, tags)
	if err != nil {
		return nil, err
	}
	candidate := entry.task.Clone()
	candidate.Tags = nextTags
	candidate.UpdatedAt = s.cfg.clock.Now()
	if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
		return nil, mapRepoErr(err)
	}
	if !entry.task.State.IsTerminal() {
		entry.task = candidate
	}
	cp := candidate.Clone()
	return &cp, nil
}

func validateTaskTagInputs(mode taskTagMutMode, tags []task.TagName) error {
	if mode != taskTagSet && len(tags) == 0 {
		return fmt.Errorf("%w: at least one tag is required", ErrInvalidOption)
	}
	for i, tg := range tags {
		if !tg.IsValid() {
			return fmt.Errorf("%w: tags[%d] invalid tag name", ErrInvalidOption, i)
		}
	}
	return nil
}

func computeNextTaskTags(existing []task.TagName, mode taskTagMutMode, input []task.TagName) ([]task.TagName, error) {
	switch mode {
	case taskTagSet:
		norm, err := task.NormalizeTagNames(input)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidOption, err)
		}
		return norm, nil
	case taskTagAdd:
		merged := make([]task.TagName, 0, len(existing)+len(input))
		merged = append(merged, existing...)
		merged = append(merged, input...)
		norm, err := task.NormalizeTagNames(merged)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidOption, err)
		}
		return norm, nil
	case taskTagRemove:
		drop := make(map[task.TagName]struct{}, len(input))
		for _, tg := range input {
			drop[tg] = struct{}{}
		}
		var kept []task.TagName
		for _, tg := range existing {
			if _, rm := drop[tg]; !rm {
				kept = append(kept, tg)
			}
		}
		return kept, nil
	default:
		return nil, fmt.Errorf("%w: invalid tag mutation mode", ErrInvalidOption)
	}
}
