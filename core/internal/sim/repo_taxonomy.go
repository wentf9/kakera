package sim

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func (r *SimTaskRepo) CreateCategory(ctx context.Context, cat *task.Category) error {
	if err := r.prepareOp(ctx, RepoOpCreateCategory); err != nil {
		return err
	}
	if cat == nil {
		return fmt.Errorf("%w: nil category", ports.ErrInvalidArgument)
	}
	if err := cat.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRepoClosed
	}
	if _, exists := r.categories[cat.Name]; exists {
		return fmt.Errorf("%w: category %s", ports.ErrCategoryExists, cat.Name)
	}
	r.categories[cat.Name] = cat.Clone()
	return nil
}

func (r *SimTaskRepo) GetCategory(ctx context.Context, name task.CategoryName) (*task.Category, error) {
	if err := r.prepareOp(ctx, RepoOpGetCategory); err != nil {
		return nil, err
	}
	if !name.IsValid() {
		return nil, fmt.Errorf("%w: invalid category name", ports.ErrInvalidArgument)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrRepoClosed
	}
	stored, ok := r.categories[name]
	if !ok {
		return nil, fmt.Errorf("%w: category %s", ports.ErrNotFound, name)
	}
	cp := stored.Clone()
	return &cp, nil
}

func (r *SimTaskRepo) ListCategories(ctx context.Context) ([]*task.Category, error) {
	if err := r.prepareOp(ctx, RepoOpListCategories); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrRepoClosed
	}
	out := make([]*task.Category, 0, len(r.categories))
	for _, cat := range r.categories {
		cp := cat.Clone()
		out = append(out, &cp)
	}
	slices.SortFunc(out, func(a, b *task.Category) int {
		return cmp.Compare(a.Name.String(), b.Name.String())
	})
	return out, nil
}

func (r *SimTaskRepo) UpdateCategory(ctx context.Context, cat *task.Category) error {
	if err := r.prepareOp(ctx, RepoOpUpdateCategory); err != nil {
		return err
	}
	if cat == nil {
		return fmt.Errorf("%w: nil category", ports.ErrInvalidArgument)
	}
	if err := cat.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRepoClosed
	}
	prev, ok := r.categories[cat.Name]
	if !ok {
		return fmt.Errorf("%w: category %s", ports.ErrNotFound, cat.Name)
	}
	stored := cat.Clone()
	stored.CreatedAt = prev.CreatedAt
	r.categories[stored.Name] = stored
	return nil
}

func (r *SimTaskRepo) DeleteCategory(ctx context.Context, name task.CategoryName) (int64, error) {
	if err := r.prepareOp(ctx, RepoOpDeleteCategory); err != nil {
		return 0, err
	}
	if !name.IsValid() {
		return 0, fmt.Errorf("%w: invalid category name", ports.ErrInvalidArgument)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, ErrRepoClosed
	}
	if _, ok := r.categories[name]; !ok {
		return 0, fmt.Errorf("%w: category %s", ports.ErrNotFound, name)
	}
	delete(r.categories, name)
	var affected int64
	for id, t := range r.tasks {
		if cat, ok := t.Category.Get(); ok && cat.Equal(name) {
			t.Category = algebraic.None[task.CategoryName]()
			r.tasks[id] = t
			affected++
		}
	}
	return affected, nil
}

func (r *SimTaskRepo) CountTasksByCategory(ctx context.Context) (map[task.CategoryName]int, error) {
	if err := r.prepareOp(ctx, RepoOpCountTasksByCategory); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrRepoClosed
	}
	counts := make(map[task.CategoryName]int)
	for _, t := range r.tasks {
		if cat, ok := t.Category.Get(); ok {
			counts[cat]++
		}
	}
	return counts, nil
}

func (r *SimTaskRepo) EnsureTags(ctx context.Context, names []task.TagName, createdAt time.Time) error {
	if err := r.prepareOp(ctx, RepoOpEnsureTags); err != nil {
		return err
	}
	for i, name := range names {
		if !name.IsValid() {
			return fmt.Errorf("%w: names[%d] invalid tag", ports.ErrInvalidArgument, i)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return ErrRepoClosed
	}
	for _, name := range names {
		if _, exists := r.tags[name]; !exists {
			r.tags[name] = createdAt
		}
	}
	return nil
}

func (r *SimTaskRepo) ListTags(ctx context.Context) ([]task.TagSummary, error) {
	if err := r.prepareOp(ctx, RepoOpListTags); err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, ErrRepoClosed
	}
	counts := make(map[task.TagName]int, len(r.tags))
	for _, t := range r.tasks {
		for _, tag := range t.Tags {
			counts[tag]++
		}
	}
	out := make([]task.TagSummary, 0, len(r.tags))
	for name, createdAt := range r.tags {
		out = append(out, task.TagSummary{Name: name, TaskCount: counts[name], CreatedAt: createdAt})
	}
	slices.SortFunc(out, func(a, b task.TagSummary) int {
		return cmp.Compare(a.Name.String(), b.Name.String())
	})
	return out, nil
}

func (r *SimTaskRepo) DeleteTag(ctx context.Context, name task.TagName) (int64, error) {
	if err := r.prepareOp(ctx, RepoOpDeleteTag); err != nil {
		return 0, err
	}
	if !name.IsValid() {
		return 0, fmt.Errorf("%w: invalid tag name", ports.ErrInvalidArgument)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, ErrRepoClosed
	}
	if _, ok := r.tags[name]; !ok {
		return 0, fmt.Errorf("%w: tag %s", ports.ErrNotFound, name)
	}
	delete(r.tags, name)
	var affected int64
	for id, t := range r.tasks {
		if idx := slices.Index(t.Tags, name); idx >= 0 {
			t.Tags = slices.Delete(slices.Clone(t.Tags), idx, idx+1)
			if len(t.Tags) == 0 {
				t.Tags = nil
			}
			r.tasks[id] = t
			affected++
		}
	}
	return affected, nil
}

func (r *SimTaskRepo) requireTaskCategoryLocked(t *task.Task) error {
	if cat, ok := t.Category.Get(); ok {
		if _, exists := r.categories[cat]; !exists {
			return fmt.Errorf("%w: category %s", ports.ErrNotFound, cat)
		}
	}
	return nil
}

func (r *SimTaskRepo) ensureTaskTagsLocked(t task.Task) {
	if len(t.Tags) == 0 {
		return
	}
	tagTime := t.UpdatedAt
	if tagTime.IsZero() {
		tagTime = t.CreatedAt
	}
	for _, tag := range t.Tags {
		if _, exists := r.tags[tag]; !exists {
			r.tags[tag] = tagTime
		}
	}
}

func matchesTaskQuery(t task.Task, q ports.TaskQuery) bool {
	if len(q.States) > 0 && !slices.Contains(q.States, t.State) {
		return false
	}
	if cat, ok := q.Category.Get(); ok {
		tc, has := t.Category.Get()
		if !has || !tc.Equal(cat) {
			return false
		}
	}
	if q.Uncategorized && t.Category.IsSome() {
		return false
	}
	for _, wantTag := range q.Tags {
		if !slices.Contains(t.Tags, wantTag) {
			return false
		}
	}
	if q.Untagged && len(t.Tags) > 0 {
		return false
	}
	return true
}
