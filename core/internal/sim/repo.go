package sim

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var _ ports.TaskRepo = (*SimTaskRepo)(nil)

var ErrRepoClosed = errors.New("sim: task repo closed")

type RepoOp uint8

const (
	RepoOpCreateTask RepoOp = iota + 1
	RepoOpGetTask
	RepoOpGetTaskByGID
	RepoOpFindByInfoHash
	RepoOpFindByURI
	RepoOpListTasks
	RepoOpCountByState
	RepoOpUpdateTask
	RepoOpUpdateFinalizingPhase
	RepoOpUpdateQueueOrder
	RepoOpBatchUpdateProgress
	RepoOpDeleteTask
	RepoOpPurgeStopped
	RepoOpGetGlobalOptions
	RepoOpSaveGlobalOptions
	RepoOpMaxTaskID
	RepoOpCreateCategory
	RepoOpGetCategory
	RepoOpListCategories
	RepoOpUpdateCategory
	RepoOpDeleteCategory
	RepoOpCountTasksByCategory
	RepoOpEnsureTags
	RepoOpListTags
	RepoOpDeleteTag
)

type RepoFaultHook func(op RepoOp) error

type RepoSnapshot struct {
	tasks               map[task.TaskID]task.Task
	categories          map[task.CategoryName]task.Category
	tags                map[task.TagName]time.Time
	globalOpts          option.GlobalOptionLayer
	globalOptsUpdatedAt time.Time
}

type SimTaskRepo struct {
	mu                  sync.Mutex
	tasks               map[task.TaskID]task.Task
	byGID               map[task.GID]task.TaskID
	categories          map[task.CategoryName]task.Category
	tags                map[task.TagName]time.Time
	globalOpts          option.GlobalOptionLayer
	globalOptsUpdatedAt time.Time
	faultHook           RepoFaultHook
	updateTaskHook      func(*task.Task) error
	closed              bool
}

func NewSimTaskRepo() *SimTaskRepo {
	return &SimTaskRepo{
		tasks:      make(map[task.TaskID]task.Task),
		byGID:      make(map[task.GID]task.TaskID),
		categories: make(map[task.CategoryName]task.Category),
		tags:       make(map[task.TagName]time.Time),
	}
}

func (r *SimTaskRepo) SetFaultHook(fn RepoFaultHook) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.faultHook = fn
	r.mu.Unlock()
}

func (r *SimTaskRepo) SetUpdateTaskHook(fn func(*task.Task) error) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.updateTaskHook = fn
	r.mu.Unlock()
}

func (r *SimTaskRepo) CrashSnapshot() *RepoSnapshot {
	if r == nil {
		return &RepoSnapshot{
			tasks:      make(map[task.TaskID]task.Task),
			categories: make(map[task.CategoryName]task.Category),
			tags:       make(map[task.TagName]time.Time),
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	copied := make(map[task.TaskID]task.Task, len(r.tasks))
	for id, t := range r.tasks {
		copied[id] = t.Clone()
	}
	copiedCats := make(map[task.CategoryName]task.Category, len(r.categories))
	for name, c := range r.categories {
		copiedCats[name] = c.Clone()
	}
	return &RepoSnapshot{
		tasks:               copied,
		categories:          copiedCats,
		tags:                maps.Clone(r.tags),
		globalOpts:          r.globalOpts.Clone(),
		globalOptsUpdatedAt: r.globalOptsUpdatedAt,
	}
}

func (r *SimTaskRepo) RestoreFromCrash(snap *RepoSnapshot) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = false
	r.tasks = make(map[task.TaskID]task.Task)
	r.byGID = make(map[task.GID]task.TaskID)
	r.categories = make(map[task.CategoryName]task.Category)
	r.tags = make(map[task.TagName]time.Time)
	if snap == nil {
		r.globalOpts = option.GlobalOptionLayer{}
		r.globalOptsUpdatedAt = time.Time{}
		return
	}
	for id, t := range snap.tasks {
		cp := t.Clone()
		r.tasks[id] = cp
		r.byGID[cp.GID] = id
	}
	for name, c := range snap.categories {
		r.categories[name] = c.Clone()
	}
	if snap.tags != nil {
		r.tags = maps.Clone(snap.tags)
	}
	r.globalOpts = snap.globalOpts.Clone()
	r.globalOptsUpdatedAt = snap.globalOptsUpdatedAt
}

func (r *SimTaskRepo) Reopen() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.closed = false
	r.mu.Unlock()
}

func (r *SimTaskRepo) CreateTask(ctx context.Context, t *task.Task) error {
	if err := r.prepareOp(ctx, RepoOpCreateTask); err != nil {
		return err
	}
	if t == nil {
		return fmt.Errorf("%w: nil task", ports.ErrInvalidArgument)
	}
	if err := t.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	r.mu.Lock()
	updateHook := r.updateTaskHook
	r.mu.Unlock()
	if updateHook != nil {
		cp := t.Clone()
		if err := updateHook(&cp); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRepoClosed
	}
	if _, exists := r.tasks[t.ID]; exists {
		return fmt.Errorf("%w: task id %s already exists", ports.ErrDuplicateTask, t.ID)
	}
	if _, exists := r.byGID[t.GID]; exists {
		return fmt.Errorf("%w: gid %s already exists", ports.ErrDuplicateTask, t.GID)
	}
	if err := r.requireTaskCategoryLocked(t); err != nil {
		return err
	}
	stored := prepareStoredTask(t)
	r.ensureTaskTagsLocked(stored)
	r.tasks[stored.ID] = stored
	r.byGID[stored.GID] = stored.ID
	return nil
}

func (r *SimTaskRepo) GetTask(ctx context.Context, id task.TaskID) (*task.Task, error) {
	if err := r.prepareOp(ctx, RepoOpGetTask); err != nil {
		return nil, err
	}
	if !id.IsValid() {
		return nil, fmt.Errorf("%w: invalid task id %d", ports.ErrInvalidArgument, id)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrRepoClosed
	}
	stored, ok := r.tasks[id]
	if !ok {
		return nil, fmt.Errorf("%w: task %s", ports.ErrNotFound, id)
	}
	cp := stored.Clone()
	return &cp, nil
}

func (r *SimTaskRepo) GetTaskByGID(ctx context.Context, gid task.GID) (*task.Task, error) {
	if err := r.prepareOp(ctx, RepoOpGetTaskByGID); err != nil {
		return nil, err
	}
	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: invalid gid", ports.ErrInvalidArgument)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrRepoClosed
	}
	id, ok := r.byGID[gid]
	if !ok {
		return nil, fmt.Errorf("%w: gid %s", ports.ErrNotFound, gid)
	}
	cp := r.tasks[id].Clone()
	return &cp, nil
}

func (r *SimTaskRepo) FindByInfoHash(ctx context.Context, ih task.InfoHash) ([]*task.Task, error) {
	if err := r.prepareOp(ctx, RepoOpFindByInfoHash); err != nil {
		return nil, err
	}
	if !ih.IsValid() {
		return nil, fmt.Errorf("%w: invalid info hash", ports.ErrInvalidArgument)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrRepoClosed
	}
	var out []*task.Task
	for _, t := range r.tasks {
		if h, ok := t.InfoHash.Get(); ok && h.Equal(ih) {
			cp := t.Clone()
			out = append(out, &cp)
		}
	}
	sortTasksByIDAsc(out)
	return out, nil
}

func (r *SimTaskRepo) FindByURI(ctx context.Context, uri string) ([]*task.Task, error) {
	if err := r.prepareOp(ctx, RepoOpFindByURI); err != nil {
		return nil, err
	}
	if uri == "" {
		return nil, fmt.Errorf("%w: empty uri", ports.ErrInvalidArgument)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrRepoClosed
	}
	var out []*task.Task
	for _, t := range r.tasks {
		if slices.Contains(t.URIs, uri) {
			cp := t.Clone()
			out = append(out, &cp)
		}
	}
	sortTasksByIDAsc(out)
	return out, nil
}

func (r *SimTaskRepo) ListTasks(ctx context.Context, query ports.TaskQuery) ([]*task.Task, error) {
	if err := r.prepareOp(ctx, RepoOpListTasks); err != nil {
		return nil, err
	}
	if err := query.Validate(); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrRepoClosed
	}
	matched := make([]*task.Task, 0, len(r.tasks))
	for _, t := range r.tasks {
		if !matchesTaskQuery(t, query) {
			continue
		}
		cp := t.Clone()
		matched = append(matched, &cp)
	}
	sortTasksByOrder(matched, query.Order)
	if query.Offset >= len(matched) {
		return []*task.Task{}, nil
	}
	matched = matched[query.Offset:]
	if query.Limit > 0 && len(matched) > query.Limit {
		matched = matched[:query.Limit]
	}
	return matched, nil
}

func (r *SimTaskRepo) CountByState(ctx context.Context) (map[task.TaskStateKind]int, error) {
	if err := r.prepareOp(ctx, RepoOpCountByState); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrRepoClosed
	}
	counts := make(map[task.TaskStateKind]int)
	for _, t := range r.tasks {
		counts[t.State]++
	}
	return counts, nil
}

func (r *SimTaskRepo) UpdateTask(ctx context.Context, t *task.Task) error {
	if err := r.prepareOp(ctx, RepoOpUpdateTask); err != nil {
		return err
	}
	if t == nil {
		return fmt.Errorf("%w: nil task", ports.ErrInvalidArgument)
	}
	if err := t.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	r.mu.Lock()
	updateHook := r.updateTaskHook
	r.mu.Unlock()
	if updateHook != nil {
		cp := t.Clone()
		if err := updateHook(&cp); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRepoClosed
	}
	prev, exists := r.tasks[t.ID]
	if !exists {
		return fmt.Errorf("%w: task %s", ports.ErrNotFound, t.ID)
	}
	if ownerID, taken := r.byGID[t.GID]; taken && ownerID != t.ID {
		return fmt.Errorf("%w: gid %s belongs to task %s", ports.ErrDuplicateTask, t.GID, ownerID)
	}
	if err := r.requireTaskCategoryLocked(t); err != nil {
		return err
	}
	stored := prepareStoredTask(t)
	r.ensureTaskTagsLocked(stored)
	if !prev.GID.Equal(stored.GID) {
		delete(r.byGID, prev.GID)
		r.byGID[stored.GID] = stored.ID
	}
	r.tasks[stored.ID] = stored
	return nil
}

func (r *SimTaskRepo) UpdateFinalizingPhase(ctx context.Context, id task.TaskID, phase task.FinalizingPhase, updatedAt time.Time) error {
	if err := r.prepareOp(ctx, RepoOpUpdateFinalizingPhase); err != nil {
		return err
	}
	if !id.IsValid() || !phase.IsValid() {
		return fmt.Errorf("%w: invalid id or finalizing phase", ports.ErrInvalidArgument)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRepoClosed
	}
	stored, exists := r.tasks[id]
	if !exists {
		return fmt.Errorf("%w: task %s", ports.ErrNotFound, id)
	}
	stored.FinalizingPhase = phase
	if !updatedAt.IsZero() {
		stored.UpdatedAt = updatedAt
	}
	r.tasks[id] = stored
	return nil
}

func (r *SimTaskRepo) UpdateQueueOrder(ctx context.Context, updates []ports.QueueOrderUpdate, updatedAt time.Time) error {
	if err := r.prepareOp(ctx, RepoOpUpdateQueueOrder); err != nil {
		return err
	}
	for i, u := range updates {
		if !u.ID.IsValid() {
			return fmt.Errorf("%w: updates[%d] invalid task id %d", ports.ErrInvalidArgument, i, u.ID)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRepoClosed
	}
	for _, u := range updates {
		if _, exists := r.tasks[u.ID]; !exists {
			return fmt.Errorf("%w: task %s", ports.ErrNotFound, u.ID)
		}
	}
	for _, u := range updates {
		stored := r.tasks[u.ID]
		stored.QueueOrder = u.QueueOrder
		if !updatedAt.IsZero() {
			stored.UpdatedAt = updatedAt
		}
		r.tasks[u.ID] = stored
	}
	return nil
}

func (r *SimTaskRepo) BatchUpdateProgress(ctx context.Context, updates []ports.ProgressUpdate) error {
	if err := r.prepareOp(ctx, RepoOpBatchUpdateProgress); err != nil {
		return err
	}
	for i, u := range updates {
		if !u.ID.IsValid() {
			return fmt.Errorf("%w: updates[%d] invalid task id %d", ports.ErrInvalidArgument, i, u.ID)
		}
		if err := u.Progress.Validate(); err != nil {
			return fmt.Errorf("%w: updates[%d]: %w", ports.ErrInvalidArgument, i, err)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRepoClosed
	}
	for _, u := range updates {
		stored, exists := r.tasks[u.ID]
		if !exists {
			continue
		}
		stored.Progress = stripTransientProgress(u.Progress.Clone())
		if !u.UpdatedAt.IsZero() {
			stored.UpdatedAt = u.UpdatedAt
		}
		r.tasks[u.ID] = stored
	}
	return nil
}

func (r *SimTaskRepo) DeleteTask(ctx context.Context, id task.TaskID) error {
	if err := r.prepareOp(ctx, RepoOpDeleteTask); err != nil {
		return err
	}
	if !id.IsValid() {
		return fmt.Errorf("%w: invalid task id %d", ports.ErrInvalidArgument, id)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRepoClosed
	}
	stored, exists := r.tasks[id]
	if !exists {
		return fmt.Errorf("%w: task %s", ports.ErrNotFound, id)
	}
	delete(r.tasks, id)
	delete(r.byGID, stored.GID)
	return nil
}

func (r *SimTaskRepo) PurgeStopped(ctx context.Context) (int64, error) {
	if err := r.prepareOp(ctx, RepoOpPurgeStopped); err != nil {
		return 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, ErrRepoClosed
	}
	var removed int64
	for id, t := range r.tasks {
		if t.State.IsTerminal() {
			delete(r.tasks, id)
			delete(r.byGID, t.GID)
			removed++
		}
	}
	return removed, nil
}

func (r *SimTaskRepo) GetGlobalOptions(ctx context.Context) (option.GlobalOptionLayer, error) {
	if err := r.prepareOp(ctx, RepoOpGetGlobalOptions); err != nil {
		return option.GlobalOptionLayer{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return option.GlobalOptionLayer{}, ErrRepoClosed
	}
	return r.globalOpts.Clone(), nil
}

func (r *SimTaskRepo) SaveGlobalOptions(ctx context.Context, opts option.GlobalOptionLayer, updatedAt time.Time) error {
	if err := r.prepareOp(ctx, RepoOpSaveGlobalOptions); err != nil {
		return err
	}
	if err := opts.ValidateGlobalScope(); err != nil {
		return fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRepoClosed
	}
	r.globalOpts = opts.Clone()
	r.globalOptsUpdatedAt = updatedAt
	return nil
}

func (r *SimTaskRepo) MaxTaskID(ctx context.Context) (task.TaskID, error) {
	if err := r.prepareOp(ctx, RepoOpMaxTaskID); err != nil {
		return 0, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, ErrRepoClosed
	}
	var maxID task.TaskID
	for id := range r.tasks {
		if id > maxID {
			maxID = id
		}
	}
	return maxID, nil
}

func (r *SimTaskRepo) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	return nil
}

func (r *SimTaskRepo) prepareOp(ctx context.Context, op RepoOp) error {
	if r == nil || ctx == nil {
		return ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	closed := r.closed
	hook := r.faultHook
	r.mu.Unlock()
	if closed {
		return ErrRepoClosed
	}
	if hook != nil {
		return hook(op)
	}
	return nil
}

func prepareStoredTask(t *task.Task) task.Task {
	cp := t.Clone()
	cp.Progress = stripTransientProgress(cp.Progress)
	if len(cp.Tags) == 0 {
		cp.Tags = nil
	} else {
		slices.SortFunc(cp.Tags, func(a, b task.TagName) int {
			return cmp.Compare(a.String(), b.String())
		})
	}
	return cp
}

func stripTransientProgress(p task.TaskProgress) task.TaskProgress {
	p.DownloadSpeed = 0
	p.UploadSpeed = 0
	p.Connections = 0
	p.NumSeeders = 0
	return p
}

func sortTasksByIDAsc(tasks []*task.Task) {
	slices.SortFunc(tasks, func(a, b *task.Task) int {
		return cmp.Compare(a.ID, b.ID)
	})
}

func sortTasksByOrder(tasks []*task.Task, order ports.TaskOrder) {
	switch order {
	case ports.TaskOrderQueueAsc:
		slices.SortFunc(tasks, func(a, b *task.Task) int {
			if c := cmp.Compare(a.QueueOrder, b.QueueOrder); c != 0 {
				return c
			}
			return cmp.Compare(a.ID, b.ID)
		})
	case ports.TaskOrderCompletedDesc:
		slices.SortFunc(tasks, compareCompletedDesc)
	}
}

func compareCompletedDesc(a, b *task.Task) int {
	aTime := a.CompletedAt.OrElse(a.UpdatedAt)
	bTime := b.CompletedAt.OrElse(b.UpdatedAt)
	if c := bTime.Compare(aTime); c != 0 {
		return c
	}
	if a.CompletedAt.IsSome() != b.CompletedAt.IsSome() {
		if a.CompletedAt.IsSome() {
			return -1
		}
		return 1
	}
	if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
		return c
	}
	return cmp.Compare(b.ID, a.ID)
}
