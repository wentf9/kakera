package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type CategorySummary struct {
	Category  task.Category
	TaskCount int
}

type (
	categorySummaryResult struct {
		summary CategorySummary
		err     error
	}
	categorySummaryListResult struct {
		items []CategorySummary
		err   error
	}
	reqGetCategory struct {
		ctx   context.Context
		name  task.CategoryName
		reply chan categorySummaryResult
	}
	reqListCategories struct {
		ctx   context.Context
		reply chan categorySummaryListResult
	}
	ctrlCategoryWrite struct {
		ctx    context.Context
		name   task.CategoryName
		opts   option.CategoryOptionLayer
		update bool
		reply  chan categorySummaryResult
	}
	ctrlDeleteCategory struct {
		ctx   context.Context
		name  task.CategoryName
		reply chan int64Result
	}
)

func (reqGetCategory) isSchedReq()      {}
func (reqListCategories) isSchedReq()   {}
func (ctrlCategoryWrite) isSchedCtrl()  {}
func (ctrlDeleteCategory) isSchedCtrl() {}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

func sendActorReply[R any](ctx context.Context, s *Scheduler, send func(chan R) error) (R, error) {
	var zero R
	if err := s.checkOpen(ctx); err != nil {
		return zero, err
	}
	reply := make(chan R, 1)
	if err := send(reply); err != nil {
		return zero, err
	}
	select {
	case res := <-reply:
		return res, nil
	case <-s.actor.Done():
		return zero, ErrSchedulerClosed
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

func sendCtrlVal[R any](ctx context.Context, s *Scheduler, build func(chan R) schedCtrl) (R, error) {
	return sendActorReply(ctx, s, func(reply chan R) error {
		if !s.actor.SendControl(build(reply)) {
			return ErrSchedulerClosed
		}
		return nil
	})
}

func sendReqVal[R any](ctx context.Context, s *Scheduler, build func(chan R) schedReq) (R, error) {
	return sendActorReply(ctx, s, func(reply chan R) error { return s.sendAcquire(ctx, build(reply)) })
}

func (s *Scheduler) CreateCategory(ctx context.Context, name task.CategoryName, opts option.CategoryOptionLayer) (CategorySummary, error) {
	res, err := sendCtrlVal(ctx, s, func(reply chan categorySummaryResult) schedCtrl {
		return ctrlCategoryWrite{ctx: ctx, name: name, opts: opts.Clone(), reply: reply}
	})
	return res.summary, firstErr(err, res.err)
}

func (s *Scheduler) GetCategory(ctx context.Context, name task.CategoryName) (CategorySummary, error) {
	res, err := sendReqVal(ctx, s, func(reply chan categorySummaryResult) schedReq {
		return reqGetCategory{ctx: ctx, name: name, reply: reply}
	})
	return res.summary, firstErr(err, res.err)
}

func (s *Scheduler) ListCategories(ctx context.Context) ([]CategorySummary, error) {
	res, err := sendReqVal(ctx, s, func(reply chan categorySummaryListResult) schedReq {
		return reqListCategories{ctx: ctx, reply: reply}
	})
	return res.items, firstErr(err, res.err)
}

func (s *Scheduler) UpdateCategory(ctx context.Context, name task.CategoryName, opts option.CategoryOptionLayer) (CategorySummary, error) {
	res, err := sendCtrlVal(ctx, s, func(reply chan categorySummaryResult) schedCtrl {
		return ctrlCategoryWrite{ctx: ctx, name: name, opts: opts.Clone(), update: true, reply: reply}
	})
	return res.summary, firstErr(err, res.err)
}

func (s *Scheduler) DeleteCategory(ctx context.Context, name task.CategoryName) (int64, error) {
	res, err := sendCtrlVal(ctx, s, func(reply chan int64Result) schedCtrl {
		return ctrlDeleteCategory{ctx: ctx, name: name, reply: reply}
	})
	return res.val, firstErr(err, res.err)
}

func (s *Scheduler) onTaxonomyControl(ctrl schedCtrl) {
	switch c := ctrl.(type) {
	case ctrlCategoryWrite:
		sum, err := s.handleCategoryWrite(c.ctx, c.name, c.opts, c.update)
		c.reply <- categorySummaryResult{summary: sum, err: err}
	case ctrlPatchCategory:
		sum, err := s.handlePatchCategory(c.ctx, c.name, c.patch)
		c.reply <- categorySummaryResult{summary: sum, err: err}
	case ctrlDeleteCategory:
		n, err := s.handleDeleteCategory(c.ctx, c.name)
		c.reply <- int64Result{val: n, err: err}
	case ctrlCreateTags:
		items, err := s.handleCreateTags(c.ctx, c.names)
		c.reply <- tagSummaryListResult{items: items, err: err}
	case ctrlDeleteTag:
		n, err := s.handleDeleteTag(c.ctx, c.name)
		c.reply <- int64Result{val: n, err: err}
	case ctrlSetTaskCategory:
		tk, err := s.handleSetTaskCategory(c.ctx, c.gid, c.category)
		c.reply <- taskResult{task: tk, err: err}
	case ctrlUpdateTaskTags:
		tk, err := s.handleUpdateTaskTags(c.ctx, c.gid, c.mode, c.tags)
		c.reply <- taskResult{task: tk, err: err}
	}
}

func (s *Scheduler) onTaxonomyRequest(req schedReq) {
	switch r := req.(type) {
	case reqGetCategory:
		sum, err := s.handleGetCategory(r.ctx, r.name)
		r.reply <- categorySummaryResult{summary: sum, err: err}
	case reqListCategories:
		items, err := s.handleListCategories(r.ctx)
		r.reply <- categorySummaryListResult{items: items, err: err}
	case reqListTags:
		items, err := s.handleListTags(r.ctx)
		r.reply <- tagSummaryListResult{items: items, err: err}
	}
}

func (s *Scheduler) onTaxonomyDrainRequest(req schedReq) {
	switch r := req.(type) {
	case reqGetCategory:
		r.reply <- categorySummaryResult{err: ErrSchedulerClosed}
	case reqListCategories:
		r.reply <- categorySummaryListResult{err: ErrSchedulerClosed}
	case reqListTags:
		r.reply <- tagSummaryListResult{err: ErrSchedulerClosed}
	}
}

func (s *Scheduler) handleBootstrapWithTaxonomy(ctx context.Context) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	cats, err := s.cfg.repo.ListCategories(ctx)
	if err != nil {
		return mapRepoErr(err)
	}
	loaded := make(map[task.CategoryName]task.Category, len(cats))
	for _, cat := range cats {
		if cat == nil {
			continue
		}
		if err := cat.Validate(); err != nil {
			return mapOptionErr(err)
		}
		loaded[cat.Name] = cat.Clone()
	}
	s.categories = loaded
	return s.handleBootstrap(ctx)
}

func (s *Scheduler) handleCategoryWrite(ctx context.Context, name task.CategoryName, opts option.CategoryOptionLayer, update bool) (CategorySummary, error) {
	if s.shuttingDown {
		return CategorySummary{}, ErrSchedulerClosed
	}
	if !name.IsValid() {
		return CategorySummary{}, fmt.Errorf("%w: invalid category name", ErrInvalidOption)
	}
	if err := opts.ValidateCategoryScope(); err != nil {
		return CategorySummary{}, mapOptionErr(err)
	}
	if _, err := s.expandCategoryOptionLayer(opts); err != nil {
		return CategorySummary{}, err
	}
	if update {
		return s.commitCategoryUpdate(ctx, name, opts.Clone())
	}
	if _, exists := s.categories[name]; exists {
		return CategorySummary{}, fmt.Errorf("%w: category %s", ErrCategoryExists, name)
	}
	now := s.cfg.clock.Now()
	cat := task.Category{Name: name, Options: opts.Clone(), CreatedAt: now, UpdatedAt: now}
	if err := s.cfg.repo.CreateCategory(ctx, &cat); err != nil {
		return CategorySummary{}, mapRepoErr(err)
	}
	s.categories[name] = cat.Clone()
	return CategorySummary{Category: cat.Clone(), TaskCount: 0}, nil
}

func (s *Scheduler) handleGetCategory(ctx context.Context, name task.CategoryName) (CategorySummary, error) {
	if !name.IsValid() {
		return CategorySummary{}, fmt.Errorf("%w: invalid category name", ErrInvalidOption)
	}
	cat, ok := s.categories[name]
	if !ok {
		return CategorySummary{}, fmt.Errorf("%w: category %s", ErrNotFound, name)
	}
	counts, err := s.cfg.repo.CountTasksByCategory(ctx)
	if err != nil {
		return CategorySummary{}, mapRepoErr(err)
	}
	return CategorySummary{Category: cat.Clone(), TaskCount: counts[name]}, nil
}

func (s *Scheduler) handleListCategories(ctx context.Context) ([]CategorySummary, error) {
	counts, err := s.cfg.repo.CountTasksByCategory(ctx)
	if err != nil {
		return nil, mapRepoErr(err)
	}
	out := make([]CategorySummary, 0, len(s.categories))
	for _, cat := range s.categories {
		out = append(out, CategorySummary{Category: cat.Clone(), TaskCount: counts[cat.Name]})
	}
	slices.SortFunc(out, func(a, b CategorySummary) int {
		return cmp.Compare(a.Category.Name.String(), b.Category.Name.String())
	})
	return out, nil
}

func (s *Scheduler) commitCategoryUpdate(ctx context.Context, name task.CategoryName, opts option.CategoryOptionLayer) (CategorySummary, error) {
	prev, ok := s.categories[name]
	if !ok {
		return CategorySummary{}, fmt.Errorf("%w: category %s", ErrNotFound, name)
	}
	candidate := task.Category{Name: name, Options: opts, CreatedAt: prev.CreatedAt, UpdatedAt: s.cfg.clock.Now()}
	if err := s.cfg.repo.UpdateCategory(ctx, &candidate); err != nil {
		return CategorySummary{}, mapRepoErr(err)
	}
	s.categories[name] = candidate.Clone()
	s.propagateCategoryChange(name, false)
	var count int
	if counts, err := s.cfg.repo.CountTasksByCategory(s.persistCtx()); err == nil {
		count = counts[name]
	}
	return CategorySummary{Category: candidate.Clone(), TaskCount: count}, nil
}

func (s *Scheduler) handleDeleteCategory(ctx context.Context, name task.CategoryName) (int64, error) {
	if s.shuttingDown {
		return 0, ErrSchedulerClosed
	}
	if !name.IsValid() {
		return 0, fmt.Errorf("%w: invalid category name", ErrInvalidOption)
	}
	if _, ok := s.categories[name]; !ok {
		return 0, fmt.Errorf("%w: category %s", ErrNotFound, name)
	}
	affected, err := s.cfg.repo.DeleteCategory(ctx, name)
	if err != nil {
		return 0, mapRepoErr(err)
	}
	delete(s.categories, name)
	s.propagateCategoryChange(name, true)
	return affected, nil
}

func (s *Scheduler) effectiveBaseTargetDir() (pathalg.LocalDir, error) {
	var zeroDir pathalg.LocalDir
	for _, layer := range []option.GlobalOptionLayer{s.cfg.staticLayers.EnvCLI, s.globalDyn, s.cfg.staticLayers.YAML} {
		if raw, ok := layer.Dir.Get(); ok {
			d, err := pathalg.ParseLocalDirFor(raw, s.cfg.flavor)
			if err != nil {
				return zeroDir, mapPathErr(err)
			}
			return d, nil
		}
	}
	if s.cfg.defaultTargetDir.IsValid() {
		return s.cfg.defaultTargetDir, nil
	}
	return zeroDir, fmt.Errorf("%w: target directory is not configured", ErrInvalidPath)
}

func (s *Scheduler) effectiveBaseTempDir() algebraic.Option[pathalg.LocalDir] {
	for _, layer := range []option.GlobalOptionLayer{s.cfg.staticLayers.EnvCLI, s.globalDyn, s.cfg.staticLayers.YAML} {
		if raw, ok := layer.TempDir.Get(); ok {
			if d, err := pathalg.ParseLocalDirFor(raw, s.cfg.flavor); err == nil {
				return algebraic.Some(d)
			}
		}
	}
	return s.cfg.defaultTempDir
}

func (s *Scheduler) resolveCategoryDir(raw string, base pathalg.LocalDir) (pathalg.LocalDir, error) {
	var zeroDir pathalg.LocalDir
	d, err := pathalg.ParseLocalDirFor(raw, s.cfg.flavor)
	if err == nil {
		return d, nil
	}
	if !errors.Is(err, pathalg.ErrNotAbsolute) {
		return zeroDir, mapPathErr(err)
	}
	rel, relErr := pathalg.ParseLocalRootedDestFor(raw, s.cfg.flavor)
	if relErr != nil {
		return zeroDir, mapPathErr(relErr)
	}
	if !base.IsValid() {
		return zeroDir, fmt.Errorf("%w: base directory is not configured for relative path %q", ErrInvalidPath, raw)
	}
	joined, joinErr := base.Join(rel)
	if joinErr != nil {
		return zeroDir, mapPathErr(joinErr)
	}
	return joined, nil
}

func (s *Scheduler) expandCategoryOptionLayer(opts option.CategoryOptionLayer) (option.CategoryOptionLayer, error) {
	if opts.Dir.IsNone() && opts.TempDir.IsNone() {
		return opts, nil
	}
	out := opts.Clone()
	if rawDir, ok := out.Dir.Get(); ok {
		base, _ := s.effectiveBaseTargetDir()
		resolved, err := s.resolveCategoryDir(rawDir, base)
		if err != nil {
			return option.CategoryOptionLayer{}, err
		}
		out.Dir = algebraic.Some(resolved.Raw())
	}
	if rawTmp, ok := out.TempDir.Get(); ok {
		base, hasBase := s.effectiveBaseTempDir().Get()
		if !hasBase {
			base, _ = s.effectiveBaseTargetDir()
		}
		resolved, err := s.resolveCategoryDir(rawTmp, base)
		if err != nil {
			return option.CategoryOptionLayer{}, err
		}
		out.TempDir = algebraic.Some(resolved.Raw())
	}
	return out, nil
}

func (s *Scheduler) resolveOptionsForTaskLayers(
	taskLayer option.TaskOptionLayer,
	catOpt algebraic.Option[task.CategoryName],
	uris []string,
) (option.EffectiveTaskOptions, error) {
	var catLayer option.CategoryOptionLayer
	if catName, ok := catOpt.Get(); ok {
		if cat, found := s.categories[catName]; found {
			expanded, err := s.expandCategoryOptionLayer(cat.Options)
			if err != nil {
				return option.EffectiveTaskOptions{}, err
			}
			catLayer = expanded
		}
	}
	var domainLayer option.TaskOptionLayer
	if s.cfg.staticLayers.DomainResolver != nil {
		domainLayer = s.cfg.staticLayers.DomainResolver(slices.Clone(uris))
	}
	eff, err := option.ResolveEffectiveOptionsWithCategory(
		taskLayer, catLayer, domainLayer, s.globalDyn, s.cfg.staticLayers.EnvCLI, s.cfg.staticLayers.YAML,
	)
	if err != nil {
		return option.EffectiveTaskOptions{}, mapOptionErr(err)
	}
	return eff, nil
}

func (s *Scheduler) propagateCategoryChange(name task.CategoryName, deleted bool) {
	var affected []*taskEntry
	for _, e := range s.tasks {
		if c, ok := e.task.Category.Get(); ok && c.Equal(name) {
			affected = append(affected, e)
		}
	}
	slices.SortFunc(affected, func(a, b *taskEntry) int { return cmp.Compare(a.task.ID, b.task.ID) })
	for _, e := range affected {
		if deleted {
			e.task.Category = algebraic.None[task.CategoryName]()
		}
		eff, err := s.resolveTaskOptions(&e.task)
		if err != nil {
			continue
		}
		if e.session != nil {
			_ = e.session.UpdateOptions(ports.SessionUpdate{Options: eff})
		} else if e.activeSessionGen != 0 {
			e.pendingOptsUpdate = true
		}
		s.maybeUpdateIdleTaskDirs(e, eff)
	}
}

func (s *Scheduler) maybeUpdateIdleTaskDirs(e *taskEntry, eff option.EffectiveTaskOptions) {
	if !isWaitingReportState(e.task.State) || e.task.CompletedAt.IsSome() ||
		hasAnyTaskProgress(&e.task) || e.hasLiveWorker() || s.isTaskDraining(e.task.ID) {
		return
	}
	if _, deleting := s.pendingFileDeletes[e.task.ID]; deleting {
		return
	}
	if s.hasPendingFileMove(e.task.ID) {
		return
	}
	nextTarget, nextTemp, err := s.resolveTaskDirs(eff)
	if err != nil {
		return
	}
	if e.task.Options.Dir.IsSome() {
		nextTarget = e.task.TargetDir
	}
	if e.task.Options.TempDir.IsSome() {
		nextTemp = e.task.TempDir
	}
	if nextTarget.Equal(e.task.TargetDir) && equalOptionalLocalDir(nextTemp, e.task.TempDir) {
		return
	}
	candidate := e.task.Clone()
	candidate.TargetDir = nextTarget
	candidate.TempDir = nextTemp
	candidate.UpdatedAt = s.cfg.clock.Now()
	if err := s.cfg.repo.UpdateTask(s.persistCtx(), &candidate); err == nil {
		e.task = candidate
	}
}

func hasAnyTaskProgress(t *task.Task) bool {
	return hasPartialTaskData(t) ||
		slices.ContainsFunc(t.Files, func(f task.TaskFile) bool { return f.CompletedLength > 0 }) ||
		slices.ContainsFunc(t.Progress.Bitfield, func(b byte) bool { return b != 0 })
}
