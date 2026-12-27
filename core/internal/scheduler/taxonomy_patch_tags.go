package scheduler

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
)

type (
	tagSummaryListResult struct {
		items []task.TagSummary
		err   error
	}
	reqListTags struct {
		ctx   context.Context
		reply chan tagSummaryListResult
	}
	ctrlPatchCategory struct {
		ctx   context.Context
		name  task.CategoryName
		patch option.CategoryOptionsPatch
		reply chan categorySummaryResult
	}
	ctrlCreateTags struct {
		ctx   context.Context
		names []task.TagName
		reply chan tagSummaryListResult
	}
	ctrlDeleteTag struct {
		ctx   context.Context
		name  task.TagName
		reply chan int64Result
	}
)

func (reqListTags) isSchedReq()        {}
func (ctrlPatchCategory) isSchedCtrl() {}
func (ctrlCreateTags) isSchedCtrl()    {}
func (ctrlDeleteTag) isSchedCtrl()     {}

func (s *Scheduler) PatchCategory(ctx context.Context, name task.CategoryName, patch option.CategoryOptionsPatch) (CategorySummary, error) {
	cloned := patch.Clone()
	res, err := sendCtrlVal(ctx, s, func(reply chan categorySummaryResult) schedCtrl {
		return ctrlPatchCategory{ctx: ctx, name: name, patch: cloned, reply: reply}
	})
	return res.summary, firstErr(err, res.err)
}

func (s *Scheduler) CreateTags(ctx context.Context, names []task.TagName) ([]task.TagSummary, error) {
	res, err := sendCtrlVal(ctx, s, func(reply chan tagSummaryListResult) schedCtrl {
		return ctrlCreateTags{ctx: ctx, names: slices.Clone(names), reply: reply}
	})
	return res.items, firstErr(err, res.err)
}

func (s *Scheduler) ListTags(ctx context.Context) ([]task.TagSummary, error) {
	res, err := sendReqVal(ctx, s, func(reply chan tagSummaryListResult) schedReq {
		return reqListTags{ctx: ctx, reply: reply}
	})
	return res.items, firstErr(err, res.err)
}

func (s *Scheduler) DeleteTag(ctx context.Context, name task.TagName) (int64, error) {
	res, err := sendCtrlVal(ctx, s, func(reply chan int64Result) schedCtrl {
		return ctrlDeleteTag{ctx: ctx, name: name, reply: reply}
	})
	return res.val, firstErr(err, res.err)
}

func (s *Scheduler) handlePatchCategory(ctx context.Context, name task.CategoryName, patch option.CategoryOptionsPatch) (CategorySummary, error) {
	if s.shuttingDown {
		return CategorySummary{}, ErrSchedulerClosed
	}
	if !name.IsValid() {
		return CategorySummary{}, fmt.Errorf("%w: invalid category name", ErrInvalidOption)
	}
	if err := patch.Validate(); err != nil {
		return CategorySummary{}, mapOptionErr(err)
	}
	prev, ok := s.categories[name]
	if !ok {
		return CategorySummary{}, fmt.Errorf("%w: category %s", ErrNotFound, name)
	}
	nextOpts := prev.Options.ApplyPatch(patch)
	if err := nextOpts.Validate(); err != nil {
		return CategorySummary{}, mapOptionErr(err)
	}
	if _, err := s.expandCategoryOptionLayer(nextOpts); err != nil {
		return CategorySummary{}, err
	}
	return s.commitCategoryUpdate(ctx, name, nextOpts)
}

func (s *Scheduler) handleCreateTags(ctx context.Context, names []task.TagName) ([]task.TagSummary, error) {
	if s.shuttingDown {
		return nil, ErrSchedulerClosed
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("%w: at least one tag name is required", ErrInvalidOption)
	}
	for i, n := range names {
		if !n.IsValid() {
			return nil, fmt.Errorf("%w: names[%d] invalid tag name", ErrInvalidOption, i)
		}
	}
	uniq := slices.Clone(names)
	slices.SortFunc(uniq, func(a, b task.TagName) int { return cmp.Compare(a.String(), b.String()) })
	uniq = slices.Compact(uniq)
	now := s.cfg.clock.Now()
	if err := s.cfg.repo.EnsureTags(ctx, uniq, now); err != nil {
		return nil, mapRepoErr(err)
	}
	want := make(map[task.TagName]struct{}, len(uniq))
	for _, n := range uniq {
		want[n] = struct{}{}
	}
	all, err := s.cfg.repo.ListTags(s.persistCtx())
	if err != nil {
		out := make([]task.TagSummary, len(uniq))
		for i, n := range uniq {
			out[i] = task.TagSummary{Name: n, CreatedAt: now}
		}
		return out, nil
	}
	out := make([]task.TagSummary, 0, len(uniq))
	for _, item := range all {
		if _, ok := want[item.Name]; ok {
			out = append(out, item)
		}
	}
	return out, nil
}

func (s *Scheduler) handleListTags(ctx context.Context) ([]task.TagSummary, error) {
	tags, err := s.cfg.repo.ListTags(ctx)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	return tags, nil
}

func (s *Scheduler) handleDeleteTag(ctx context.Context, name task.TagName) (int64, error) {
	if s.shuttingDown {
		return 0, ErrSchedulerClosed
	}
	if !name.IsValid() {
		return 0, fmt.Errorf("%w: invalid tag name", ErrInvalidOption)
	}
	affected, err := s.cfg.repo.DeleteTag(ctx, name)
	if err != nil {
		return 0, mapRepoErr(err)
	}
	for _, e := range s.tasks {
		if idx := slices.Index(e.task.Tags, name); idx >= 0 {
			e.task.Tags = slices.Delete(slices.Clone(e.task.Tags), idx, idx+1)
			if len(e.task.Tags) == 0 {
				e.task.Tags = nil
			}
		}
	}
	return affected, nil
}
