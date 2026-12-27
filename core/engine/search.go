package engine

import (
	"context"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
)

type TaskFilter struct {
	Query         string
	States        []task.TaskStateKind
	Protocols     []task.Protocol
	Category      algebraic.Option[task.CategoryName]
	Uncategorized bool
	Tags          []task.TagName
	Untagged      bool
	Offset        int
	Limit         int
}

type SearchResult struct {
	Items []*task.Task
	Total int
}

type StateCounts struct {
	Pending           int
	Resolving         int
	Active            int
	Paused            int
	Verifying         int
	Finalizing        int
	Seeding           int
	Completed         int
	Error             int
	Removed           int
	ActiveConnections int
	DownloadSpeed     int64
	UploadSpeed       int64
}

func (f *TasksFacade) Search(ctx context.Context, filter TaskFilter) (SearchResult, error) {
	if !f.IsValid() {
		return SearchResult{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return SearchResult{}, err
	}
	defer release()

	res, err := f.engine.sched.SearchTasks(runCtx, scheduler.TaskFilter{
		Query:         filter.Query,
		States:        slices.Clone(filter.States),
		Protocols:     slices.Clone(filter.Protocols),
		Category:      filter.Category,
		Uncategorized: filter.Uncategorized,
		Tags:          slices.Clone(filter.Tags),
		Untagged:      filter.Untagged,
		Offset:        filter.Offset,
		Limit:         filter.Limit,
	})
	if err != nil {
		return SearchResult{}, f.engine.mapOpErr(runCtx, err)
	}
	items := res.Items
	if items == nil {
		items = []*task.Task{}
	}
	return SearchResult{
		Items: items,
		Total: res.Total,
	}, nil
}

func (f *StatsFacade) StateCounts(ctx context.Context) (StateCounts, error) {
	if !f.IsValid() {
		return StateCounts{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return StateCounts{}, err
	}
	defer release()

	counts, err := f.engine.sched.StateCounts(runCtx)
	if err != nil {
		return StateCounts{}, f.engine.mapOpErr(runCtx, err)
	}
	return StateCounts{
		Pending:           counts.Pending,
		Resolving:         counts.Resolving,
		Active:            counts.Active,
		Paused:            counts.Paused,
		Verifying:         counts.Verifying,
		Finalizing:        counts.Finalizing,
		Seeding:           counts.Seeding,
		Completed:         counts.Completed,
		Error:             counts.Error,
		Removed:           counts.Removed,
		ActiveConnections: counts.ActiveConnections,
		DownloadSpeed:     counts.DownloadSpeed,
		UploadSpeed:       counts.UploadSpeed,
	}, nil
}
