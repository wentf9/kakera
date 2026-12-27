package engine

import (
	"context"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
)

type CreateCategoryRequest struct {
	Name    task.CategoryName
	Options option.CategoryOptionLayer
}

type CategoryOptionPatch struct {
	Layer     option.CategoryOptionLayer
	ClearKeys []string
}

func (p CategoryOptionPatch) Clone() CategoryOptionPatch {
	return CategoryOptionPatch{
		Layer:     p.Layer.Clone(),
		ClearKeys: slices.Clone(p.ClearKeys),
	}
}

type CategorySummary struct {
	Category  task.Category
	TaskCount int
}

func (s CategorySummary) Clone() CategorySummary {
	return CategorySummary{
		Category:  s.Category.Clone(),
		TaskCount: s.TaskCount,
	}
}

func fromSchedulerCategorySummary(raw scheduler.CategorySummary) CategorySummary {
	return CategorySummary{
		Category:  raw.Category.Clone(),
		TaskCount: raw.TaskCount,
	}
}

//kakera:opaque
//kakera:failclosed
type CategoriesFacade struct {
	engine *Engine
}

func (f *CategoriesFacade) IsValid() bool {
	return f != nil && f.engine.IsValid()
}

func (f *CategoriesFacade) runSummaryOp(
	ctx context.Context,
	fn func(runCtx context.Context) (scheduler.CategorySummary, error),
) (CategorySummary, error) {
	if !f.IsValid() {
		return CategorySummary{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return CategorySummary{}, err
	}
	defer release()

	raw, err := fn(runCtx)
	if err != nil {
		return CategorySummary{}, f.engine.mapOpErr(runCtx, err)
	}
	return fromSchedulerCategorySummary(raw), nil
}

func (f *CategoriesFacade) Create(ctx context.Context, req CreateCategoryRequest) (CategorySummary, error) {
	return f.runSummaryOp(ctx, func(runCtx context.Context) (scheduler.CategorySummary, error) {
		return f.engine.sched.CreateCategory(runCtx, req.Name, req.Options.Clone())
	})
}

func (f *CategoriesFacade) Get(ctx context.Context, name task.CategoryName) (CategorySummary, error) {
	return f.runSummaryOp(ctx, func(runCtx context.Context) (scheduler.CategorySummary, error) {
		return f.engine.sched.GetCategory(runCtx, name)
	})
}

func (f *CategoriesFacade) List(ctx context.Context) ([]CategorySummary, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	raw, err := f.engine.sched.ListCategories(runCtx)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	out := make([]CategorySummary, len(raw))
	for i, item := range raw {
		out[i] = fromSchedulerCategorySummary(item)
	}
	return out, nil
}

func (f *CategoriesFacade) Update(ctx context.Context, name task.CategoryName, opts option.CategoryOptionLayer) (CategorySummary, error) {
	return f.runSummaryOp(ctx, func(runCtx context.Context) (scheduler.CategorySummary, error) {
		return f.engine.sched.UpdateCategory(runCtx, name, opts.Clone())
	})
}

func (f *CategoriesFacade) Patch(ctx context.Context, name task.CategoryName, patch CategoryOptionPatch) (CategorySummary, error) {
	return f.runSummaryOp(ctx, func(runCtx context.Context) (scheduler.CategorySummary, error) {
		return f.engine.sched.PatchCategory(runCtx, name, scheduler.CategoryOptionPatch{
			Layer:     patch.Layer.Clone(),
			ClearKeys: slices.Clone(patch.ClearKeys),
		})
	})
}

func (f *CategoriesFacade) Delete(ctx context.Context, name task.CategoryName) (affectedTasks int64, err error) {
	if !f.IsValid() {
		return 0, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return 0, err
	}
	defer release()

	affectedTasks, err = f.engine.sched.DeleteCategory(runCtx, name)
	if err != nil {
		return 0, f.engine.mapOpErr(runCtx, err)
	}
	return affectedTasks, nil
}

//kakera:opaque
//kakera:failclosed
type TagsFacade struct {
	engine *Engine
}

func (f *TagsFacade) IsValid() bool {
	return f != nil && f.engine.IsValid()
}

func (f *TagsFacade) runTagSummaryListOp(
	ctx context.Context,
	fn func(runCtx context.Context) ([]task.TagSummary, error),
) ([]task.TagSummary, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	items, err := fn(runCtx)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	if items == nil {
		return []task.TagSummary{}, nil
	}
	return items, nil
}

func (f *TagsFacade) Create(ctx context.Context, names []task.TagName) ([]task.TagSummary, error) {
	return f.runTagSummaryListOp(ctx, func(runCtx context.Context) ([]task.TagSummary, error) {
		return f.engine.sched.CreateTags(runCtx, slices.Clone(names))
	})
}

func (f *TagsFacade) List(ctx context.Context) ([]task.TagSummary, error) {
	return f.runTagSummaryListOp(ctx, func(runCtx context.Context) ([]task.TagSummary, error) {
		return f.engine.sched.ListTags(runCtx)
	})
}

func (f *TagsFacade) Delete(ctx context.Context, name task.TagName) (affectedTasks int64, err error) {
	if !f.IsValid() {
		return 0, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return 0, err
	}
	defer release()

	affectedTasks, err = f.engine.sched.DeleteTag(runCtx, name)
	if err != nil {
		return 0, f.engine.mapOpErr(runCtx, err)
	}
	return affectedTasks, nil
}

func (f *TasksFacade) runTaskTaxonomyOp(
	ctx context.Context,
	gid task.GID,
	fn func(runCtx context.Context) (*task.Task, error),
) (*task.Task, error) {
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
	t, err := fn(runCtx)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return t, nil
}

func (f *TasksFacade) SetCategory(ctx context.Context, gid task.GID, category algebraic.Option[task.CategoryName]) (*task.Task, error) {
	return f.runTaskTaxonomyOp(ctx, gid, func(runCtx context.Context) (*task.Task, error) {
		return f.engine.sched.SetTaskCategory(runCtx, gid, category)
	})
}

func (f *TasksFacade) SetTags(ctx context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	return f.runTaskTaxonomyOp(ctx, gid, func(runCtx context.Context) (*task.Task, error) {
		return f.engine.sched.SetTaskTags(runCtx, gid, slices.Clone(tags))
	})
}

func (f *TasksFacade) AddTags(ctx context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	return f.runTaskTaxonomyOp(ctx, gid, func(runCtx context.Context) (*task.Task, error) {
		return f.engine.sched.AddTaskTags(runCtx, gid, slices.Clone(tags))
	})
}

func (f *TasksFacade) RemoveTags(ctx context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	return f.runTaskTaxonomyOp(ctx, gid, func(runCtx context.Context) (*task.Task, error) {
		return f.engine.sched.RemoveTaskTags(runCtx, gid, slices.Clone(tags))
	})
}
