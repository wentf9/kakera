package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	insertCategoryQ        = `INSERT INTO categories (name, options_json, created_at, updated_at) VALUES (?, ?, ?, ?)`
	selectCategoryQ        = `SELECT name, options_json, created_at, updated_at FROM categories WHERE name = ?`
	listCategoriesQ        = `SELECT name, options_json, created_at, updated_at FROM categories ORDER BY name ASC`
	updateCategoryQ        = `UPDATE categories SET options_json = ?, updated_at = ? WHERE name = ?`
	countTasksForCategoryQ = `SELECT COUNT(*) FROM tasks WHERE category = ?`
	deleteCategoryQ        = `DELETE FROM categories WHERE name = ?`
	countTasksByCategoryQ  = `SELECT category, COUNT(*) FROM tasks WHERE category IS NOT NULL GROUP BY category`
	insertTagIgnoreQ       = `INSERT OR IGNORE INTO tags (name, created_at) VALUES (?, ?)`
	listTagsQ              = `SELECT tg.name, COUNT(tt.task_id), tg.created_at FROM tags tg LEFT JOIN task_tags tt ON tt.tag_name = tg.name GROUP BY tg.name, tg.created_at ORDER BY tg.name ASC`
	countTasksForTagQ      = `SELECT COUNT(*) FROM task_tags WHERE tag_name = ?`
	deleteTagQ             = `DELETE FROM tags WHERE name = ?`
	selectTaskTagsByIDQ    = `SELECT tag_name FROM task_tags WHERE task_id = ? ORDER BY tag_name ASC`
	deleteTaskTagsQ        = `DELETE FROM task_tags WHERE task_id = ?`
	insertTaskTagQ         = `INSERT INTO task_tags (task_id, tag_name) VALUES (?, ?)`
)

func (s *Store) CreateCategory(ctx context.Context, cat *task.Category) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	if cat == nil {
		return fmt.Errorf("%w: nil category", ports.ErrInvalidArgument)
	}
	if err := cat.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	optsBytes, err := marshalOptionLayer(cat.Options)
	if err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, insertCategoryQ, cat.Name.String(), string(optsBytes), cat.CreatedAt.UTC().UnixMilli(), cat.UpdatedAt.UTC().UnixMilli()); err != nil {
			if isUniqueConstraintErr(err) {
				return fmt.Errorf("%w: category %s", ports.ErrCategoryExists, cat.Name)
			}
			return fmt.Errorf("sqlite: insert category %q: %w", cat.Name, err)
		}
		return nil
	})
}

func (s *Store) GetCategory(ctx context.Context, name task.CategoryName) (*task.Category, error) {
	if err := s.beginOp(ctx); err != nil {
		return nil, err
	}
	if !name.IsValid() {
		return nil, fmt.Errorf("%w: invalid category name", ports.ErrInvalidArgument)
	}
	var out *task.Category
	err := s.withReader(ctx, func(db *sql.DB) error {
		cat, err := scanCategoryRow(db.QueryRowContext(ctx, selectCategoryQ, name.String()))
		if err != nil {
			return mapSQLiteErr(err)
		}
		out = cat
		return nil
	})
	return out, err
}

func (s *Store) ListCategories(ctx context.Context) ([]*task.Category, error) {
	out := make([]*task.Category, 0)
	err := s.withReader(ctx, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, listCategoriesQ)
		if err != nil {
			return fmt.Errorf("sqlite: list categories: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			cat, err := scanCategoryRow(rows)
			if err != nil {
				return fmt.Errorf("sqlite: scan category: %w", err)
			}
			out = append(out, cat)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) UpdateCategory(ctx context.Context, cat *task.Category) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	if cat == nil {
		return fmt.Errorf("%w: nil category", ports.ErrInvalidArgument)
	}
	if err := cat.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	optsBytes, err := marshalOptionLayer(cat.Options)
	if err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, updateCategoryQ, string(optsBytes), cat.UpdatedAt.UTC().UnixMilli(), cat.Name.String())
		if err != nil {
			return fmt.Errorf("sqlite: update category %q: %w", cat.Name, err)
		}
		return requireNamedRowAffected(res, "category", cat.Name.String())
	})
}

func (s *Store) DeleteCategory(ctx context.Context, name task.CategoryName) (int64, error) {
	if err := s.beginOp(ctx); err != nil {
		return 0, err
	}
	if !name.IsValid() {
		return 0, fmt.Errorf("%w: invalid category name", ports.ErrInvalidArgument)
	}
	var affected int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, countTasksForCategoryQ, name.String()).Scan(&affected); err != nil {
			return fmt.Errorf("sqlite: count tasks for category %q: %w", name, err)
		}
		res, err := tx.ExecContext(ctx, deleteCategoryQ, name.String())
		if err != nil {
			return fmt.Errorf("sqlite: delete category %q: %w", name, err)
		}
		return requireNamedRowAffected(res, "category", name.String())
	})
	if err != nil {
		return 0, err
	}
	return affected, nil
}

func (s *Store) CountTasksByCategory(ctx context.Context) (map[task.CategoryName]int, error) {
	counts := make(map[task.CategoryName]int)
	err := s.withReader(ctx, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, countTasksByCategoryQ)
		if err != nil {
			return fmt.Errorf("sqlite: count tasks by category: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var raw string
			var count int
			if err := rows.Scan(&raw, &count); err != nil {
				return fmt.Errorf("sqlite: scan category count: %w", err)
			}
			name, err := task.ParseCategoryName(raw)
			if err != nil {
				return fmt.Errorf("sqlite: decode category %q in CountTasksByCategory: %w", raw, err)
			}
			counts[name] = count
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return counts, nil
}

func (s *Store) EnsureTags(ctx context.Context, names []task.TagName, createdAt time.Time) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	for i, name := range names {
		if !name.IsValid() {
			return fmt.Errorf("%w: names[%d] invalid tag", ports.ErrInvalidArgument, i)
		}
	}
	if len(names) == 0 {
		return s.withWriter(ctx, func(*sql.DB) error { return nil })
	}
	createdMs := createdAt.UTC().UnixMilli()
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, insertTagIgnoreQ)
		if err != nil {
			return fmt.Errorf("sqlite: prepare EnsureTags: %w", err)
		}
		defer func() { _ = stmt.Close() }()
		for _, name := range names {
			if _, err := stmt.ExecContext(ctx, name.String(), createdMs); err != nil {
				return fmt.Errorf("sqlite: ensure tag %q: %w", name, err)
			}
		}
		return nil
	})
}

func (s *Store) ListTags(ctx context.Context) ([]task.TagSummary, error) {
	out := make([]task.TagSummary, 0)
	err := s.withReader(ctx, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, listTagsQ)
		if err != nil {
			return fmt.Errorf("sqlite: list tags: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var raw string
			var count int
			var createdMs int64
			if err := rows.Scan(&raw, &count, &createdMs); err != nil {
				return fmt.Errorf("sqlite: scan tag summary: %w", err)
			}
			name, err := task.ParseTagName(raw)
			if err != nil {
				return fmt.Errorf("sqlite: decode tag %q: %w", raw, err)
			}
			out = append(out, task.TagSummary{Name: name, TaskCount: count, CreatedAt: time.UnixMilli(createdMs).UTC()})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) DeleteTag(ctx context.Context, name task.TagName) (int64, error) {
	if err := s.beginOp(ctx); err != nil {
		return 0, err
	}
	if !name.IsValid() {
		return 0, fmt.Errorf("%w: invalid tag name", ports.ErrInvalidArgument)
	}
	var affected int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, countTasksForTagQ, name.String()).Scan(&affected); err != nil {
			return fmt.Errorf("sqlite: count tasks for tag %q: %w", name, err)
		}
		res, err := tx.ExecContext(ctx, deleteTagQ, name.String())
		if err != nil {
			return fmt.Errorf("sqlite: delete tag %q: %w", name, err)
		}
		return requireNamedRowAffected(res, "tag", name.String())
	})
	if err != nil {
		return 0, err
	}
	return affected, nil
}

func scanCategoryRow(scanner rowScanner) (*task.Category, error) {
	var rawName, optsJSON string
	var createdMs, updatedMs int64
	if err := scanner.Scan(&rawName, &optsJSON, &createdMs, &updatedMs); err != nil {
		return nil, err
	}
	name, err := task.ParseCategoryName(rawName)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode category name %q: %w", rawName, err)
	}
	opts, err := unmarshalTaskOptions(optsJSON)
	if err != nil {
		return nil, fmt.Errorf("sqlite: decode category %q options: %w", rawName, err)
	}
	if err := opts.ValidateCategoryScope(); err != nil {
		return nil, fmt.Errorf("sqlite: validate category %q options: %w", rawName, err)
	}
	return &task.Category{
		Name:      name,
		Options:   opts,
		CreatedAt: time.UnixMilli(createdMs).UTC(),
		UpdatedAt: time.UnixMilli(updatedMs).UTC(),
	}, nil
}

func requireNamedRowAffected(res sql.Result, kind, name string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: rows affected for %s %q: %w", kind, name, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s %s", ports.ErrNotFound, kind, name)
	}
	return nil
}

func taskTagCreatedAtMs(t *task.Task) int64 {
	if !t.UpdatedAt.IsZero() {
		return t.UpdatedAt.UTC().UnixMilli()
	}
	return t.CreatedAt.UTC().UnixMilli()
}

func syncTaskTagsTx(ctx context.Context, tx *sql.Tx, id task.TaskID, tags []task.TagName, createdMs int64, replace bool) error {
	if replace {
		if _, err := tx.ExecContext(ctx, deleteTaskTagsQ, int64(id)); err != nil {
			return fmt.Errorf("sqlite: clear task_tags for %d: %w", id, err)
		}
	}
	if len(tags) == 0 {
		return nil
	}
	tagStmt, err := tx.PrepareContext(ctx, insertTagIgnoreQ)
	if err != nil {
		return fmt.Errorf("sqlite: prepare insert tags for %d: %w", id, err)
	}
	defer func() { _ = tagStmt.Close() }()
	joinStmt, err := tx.PrepareContext(ctx, insertTaskTagQ)
	if err != nil {
		return fmt.Errorf("sqlite: prepare insert task_tags for %d: %w", id, err)
	}
	defer func() { _ = joinStmt.Close() }()
	for _, tg := range tags {
		if _, err := tagStmt.ExecContext(ctx, tg.String(), createdMs); err != nil {
			return fmt.Errorf("sqlite: auto-ensure tag %q for task %d: %w", tg, id, err)
		}
		if _, err := joinStmt.ExecContext(ctx, int64(id), tg.String()); err != nil {
			return fmt.Errorf("sqlite: insert task_tag %q for task %d: %w", tg, id, err)
		}
	}
	return nil
}

func loadTaskTags(ctx context.Context, tx *sql.Tx, id task.TaskID) ([]task.TagName, error) {
	rows, err := tx.QueryContext(ctx, selectTaskTagsByIDQ, int64(id))
	if err != nil {
		return nil, fmt.Errorf("sqlite: query task_tags for %d: %w", id, err)
	}
	defer func() { _ = rows.Close() }()
	var tags []task.TagName
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("sqlite: scan task_tag for %d: %w", id, err)
		}
		tg, err := task.ParseTagName(raw)
		if err != nil {
			return nil, fmt.Errorf("sqlite: decode task_tag %q for %d: %w", raw, id, err)
		}
		tags = append(tags, tg)
	}
	return tags, rows.Err()
}

func attachTaskTagsBatch(ctx context.Context, tx *sql.Tx, tasks []*task.Task) error {
	if len(tasks) == 0 {
		return nil
	}
	byID := make(map[task.TaskID]*task.Task, len(tasks))
	for _, tk := range tasks {
		byID[tk.ID] = tk
	}
	for start := 0; start < len(tasks); start += fileBatchQueryChunkSz {
		end := min(start+fileBatchQueryChunkSz, len(tasks))
		if err := loadTaskTagsChunk(ctx, tx, tasks[start:end], byID); err != nil {
			return err
		}
	}
	return nil
}

func loadTaskTagsChunk(ctx context.Context, tx *sql.Tx, chunk []*task.Task, byID map[task.TaskID]*task.Task) error {
	var b strings.Builder
	b.WriteString("SELECT task_id, tag_name FROM task_tags WHERE task_id IN (")
	args := make([]any, len(chunk))
	for i, tk := range chunk {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('?')
		args[i] = int64(tk.ID)
	}
	b.WriteString(") ORDER BY task_id ASC, tag_name ASC")
	rows, err := tx.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return fmt.Errorf("sqlite: batch query task_tags: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rawID int64
		var rawTag string
		if err := rows.Scan(&rawID, &rawTag); err != nil {
			return fmt.Errorf("sqlite: scan batch task_tag: %w", err)
		}
		tg, err := task.ParseTagName(rawTag)
		if err != nil {
			return fmt.Errorf("sqlite: decode batch task_tag %q for %d: %w", rawTag, rawID, err)
		}
		if owner := byID[task.TaskID(rawID)]; owner != nil {
			owner.Tags = append(owner.Tags, tg)
		}
	}
	return rows.Err()
}
