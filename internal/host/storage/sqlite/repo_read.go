package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	selectTaskJoinCols = `SELECT
		t.id, t.gid, t.protocol, t.state, t.finalizing_phase, t.queue_order,
		t.name, t.uris_json, t.info_hash, t.meta_blob, t.temp_dir, t.target_dir,
		t.options_json, t.category, t.error_code, t.error_message,
		t.created_at, t.updated_at, t.completed_at,
		p.total_length, p.completed_length, p.uploaded_length,
		p.segments_blob, p.bitfield_blob, p.piece_length, p.num_pieces,
		p.etag, p.last_modified, p.accept_ranges, p.updated_at
	FROM tasks t
	JOIN task_progress p ON p.task_id = t.id`

	selectTaskByIDQ       = selectTaskJoinCols + ` WHERE t.id = ?`
	selectTaskByGIDQ      = selectTaskJoinCols + ` WHERE t.gid = ?`
	selectTasksByIHQ      = selectTaskJoinCols + ` WHERE t.info_hash = ? ORDER BY t.id ASC`
	selectTasksByURIQ     = selectTaskJoinCols + ` WHERE EXISTS (SELECT 1 FROM json_each(t.uris_json) WHERE json_each.type = 'text' AND json_each.value = ?) ORDER BY t.id ASC`
	selectTaskFilesByIDQ  = `SELECT file_index, rel_path, length, completed_length, selected, priority FROM task_files WHERE task_id = ? ORDER BY file_index ASC`
	selectCountByStateQ   = `SELECT state, COUNT(*) FROM tasks GROUP BY state`
	selectMaxTaskIDQ      = `SELECT COALESCE(MAX(id), 0) FROM tasks`
	fileBatchQueryChunkSz = 500
)

func (s *Store) GetTask(ctx context.Context, id task.TaskID) (*task.Task, error) {
	if err := s.beginOp(ctx); err != nil {
		return nil, err
	}
	if !id.IsValid() {
		return nil, fmt.Errorf("%w: invalid task id %d", ports.ErrInvalidArgument, id)
	}
	var out *task.Task
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		tk, qErr := querySingleTask(ctx, tx, selectTaskByIDQ, int64(id), s.flavor)
		if qErr != nil {
			return qErr
		}
		out = tk
		return nil
	})
	return out, err
}

func (s *Store) GetTaskByGID(ctx context.Context, gid task.GID) (*task.Task, error) {
	if err := s.beginOp(ctx); err != nil {
		return nil, err
	}
	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: invalid gid", ports.ErrInvalidArgument)
	}
	var out *task.Task
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		tk, qErr := querySingleTask(ctx, tx, selectTaskByGIDQ, gid.String(), s.flavor)
		if qErr != nil {
			return qErr
		}
		out = tk
		return nil
	})
	return out, err
}

func (s *Store) FindByInfoHash(ctx context.Context, ih task.InfoHash) ([]*task.Task, error) {
	if err := s.beginOp(ctx); err != nil {
		return nil, err
	}
	if !ih.IsValid() {
		return nil, fmt.Errorf("%w: invalid info hash", ports.ErrInvalidArgument)
	}
	var out []*task.Task
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		tasks, qErr := queryTaskList(ctx, tx, selectTasksByIHQ, []any{ih.String()}, s.flavor)
		if qErr != nil {
			return qErr
		}
		out = tasks
		return nil
	})
	return out, err
}

func (s *Store) FindByURI(ctx context.Context, uri string) ([]*task.Task, error) {
	if err := s.beginOp(ctx); err != nil {
		return nil, err
	}
	if uri == "" {
		return nil, fmt.Errorf("%w: empty uri", ports.ErrInvalidArgument)
	}
	var out []*task.Task
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		tasks, qErr := queryTaskList(ctx, tx, selectTasksByURIQ, []any{uri}, s.flavor)
		if qErr != nil {
			return qErr
		}
		out = tasks
		return nil
	})
	return out, err
}

func (s *Store) ListTasks(ctx context.Context, query ports.TaskQuery) ([]*task.Task, error) {
	if err := s.beginOp(ctx); err != nil {
		return nil, err
	}
	if err := query.Validate(); err != nil {
		return nil, err
	}
	sqlText, args, err := buildListTasksQuery(query)
	if err != nil {
		return nil, err
	}
	var out []*task.Task
	err = s.withReadTx(ctx, func(tx *sql.Tx) error {
		tasks, qErr := queryTaskList(ctx, tx, sqlText, args, s.flavor)
		if qErr != nil {
			return qErr
		}
		out = tasks
		return nil
	})
	return out, err
}

func (s *Store) CountByState(ctx context.Context) (map[task.TaskStateKind]int, error) {
	counts := make(map[task.TaskStateKind]int)
	err := s.withReader(ctx, func(db *sql.DB) error {
		rows, qErr := db.QueryContext(ctx, selectCountByStateQ)
		if qErr != nil {
			return fmt.Errorf("sqlite: count tasks by state: %w", qErr)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var stateRaw string
			var count int
			if scanErr := rows.Scan(&stateRaw, &count); scanErr != nil {
				return fmt.Errorf("sqlite: scan state count: %w", scanErr)
			}
			st, parseErr := task.ParseTaskStateKind(stateRaw)
			if parseErr != nil {
				return fmt.Errorf("sqlite: decode state %q in CountByState: %w", stateRaw, parseErr)
			}
			counts[st] = count
		}
		if rowErr := rows.Err(); rowErr != nil {
			return fmt.Errorf("sqlite: iterate state counts: %w", rowErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return counts, nil
}

func (s *Store) MaxTaskID(ctx context.Context) (task.TaskID, error) {
	var maxID int64
	err := s.withReader(ctx, func(db *sql.DB) error {
		if qErr := db.QueryRowContext(ctx, selectMaxTaskIDQ).Scan(&maxID); qErr != nil {
			return fmt.Errorf("sqlite: query max task id: %w", qErr)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return task.TaskID(maxID), nil
}

func buildListTasksQuery(q ports.TaskQuery) (string, []any, error) {
	var b strings.Builder
	b.WriteString(selectTaskJoinCols)
	args := make([]any, 0, len(q.States)+len(q.Tags)+3)
	var conds []string

	if len(q.States) > 0 {
		var sb strings.Builder
		sb.WriteString("t.state IN (")
		for i, st := range q.States {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteByte('?')
			args = append(args, st.String())
		}
		sb.WriteByte(')')
		conds = append(conds, sb.String())
	}
	if cat, ok := q.Category.Get(); ok {
		conds = append(conds, "t.category = ?")
		args = append(args, cat.String())
	} else if q.Uncategorized {
		conds = append(conds, "t.category IS NULL")
	}
	for _, tag := range q.Tags {
		conds = append(conds, "EXISTS (SELECT 1 FROM task_tags tt WHERE tt.task_id = t.id AND tt.tag_name = ?)")
		args = append(args, tag.String())
	}
	if q.Untagged {
		conds = append(conds, "NOT EXISTS (SELECT 1 FROM task_tags tt WHERE tt.task_id = t.id)")
	}
	if len(conds) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(conds, " AND "))
	}

	switch q.Order {
	case ports.TaskOrderQueueAsc:
		b.WriteString(" ORDER BY t.queue_order ASC, t.id ASC")
	case ports.TaskOrderCompletedDesc:
		b.WriteString(" ORDER BY COALESCE(t.completed_at, MAX(t.updated_at, p.updated_at)) DESC, (t.completed_at IS NOT NULL) DESC, MAX(t.updated_at, p.updated_at) DESC, t.id DESC")
	default:
		return "", nil, fmt.Errorf("%w: unsupported task order %v", ports.ErrInvalidArgument, q.Order)
	}

	switch {
	case q.Limit > 0 && q.Offset > 0:
		b.WriteString(" LIMIT ? OFFSET ?")
		args = append(args, q.Limit, q.Offset)
	case q.Limit > 0:
		b.WriteString(" LIMIT ?")
		args = append(args, q.Limit)
	case q.Offset > 0:
		b.WriteString(" LIMIT -1 OFFSET ?")
		args = append(args, q.Offset)
	}
	return b.String(), args, nil
}

func querySingleTask(ctx context.Context, tx *sql.Tx, query string, arg any, flavor pathalg.LocalPathFlavor) (*task.Task, error) {
	row, err := scanTaskRow(tx.QueryRowContext(ctx, query, arg))
	if err != nil {
		return nil, mapSQLiteErr(err)
	}
	tk, err := decodeTaskRow(row, flavor)
	if err != nil {
		return nil, err
	}
	files, err := loadTaskFiles(ctx, tx, tk.ID, flavor)
	if err != nil {
		return nil, err
	}
	tk.Files = files
	tags, err := loadTaskTags(ctx, tx, tk.ID)
	if err != nil {
		return nil, err
	}
	tk.Tags = tags
	return tk, nil
}

func queryTaskList(ctx context.Context, tx *sql.Tx, query string, args []any, flavor pathalg.LocalPathFlavor) ([]*task.Task, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("sqlite: query tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	tasks := make([]*task.Task, 0)
	for rows.Next() {
		scanned, scanErr := scanTaskRow(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("sqlite: scan task row: %w", scanErr)
		}
		tk, decErr := decodeTaskRow(scanned, flavor)
		if decErr != nil {
			return nil, decErr
		}
		tasks = append(tasks, tk)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate task rows: %w", err)
	}
	if err := attachTaskFilesBatch(ctx, tx, tasks, flavor); err != nil {
		return nil, err
	}
	if err := attachTaskTagsBatch(ctx, tx, tasks); err != nil {
		return nil, err
	}
	return tasks, nil
}

func loadTaskFiles(ctx context.Context, tx *sql.Tx, taskID task.TaskID, flavor pathalg.LocalPathFlavor) ([]task.TaskFile, error) {
	rows, err := tx.QueryContext(ctx, selectTaskFilesByIDQ, int64(taskID))
	if err != nil {
		return nil, fmt.Errorf("sqlite: query task_files for %d: %w", taskID, err)
	}
	defer func() { _ = rows.Close() }()

	var files []task.TaskFile
	for rows.Next() {
		f, scanErr := scanTaskFile(rows, flavor)
		if scanErr != nil {
			return nil, fmt.Errorf("sqlite: scan task_file for %d: %w", taskID, scanErr)
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: iterate task_files for %d: %w", taskID, err)
	}
	return files, nil
}

func attachTaskFilesBatch(ctx context.Context, tx *sql.Tx, tasks []*task.Task, flavor pathalg.LocalPathFlavor) error {
	if len(tasks) == 0 {
		return nil
	}
	byID := make(map[task.TaskID]*task.Task, len(tasks))
	for _, tk := range tasks {
		byID[tk.ID] = tk
	}
	for start := 0; start < len(tasks); start += fileBatchQueryChunkSz {
		end := min(start+fileBatchQueryChunkSz, len(tasks))
		if err := loadTaskFilesChunk(ctx, tx, tasks[start:end], byID, flavor); err != nil {
			return err
		}
	}
	return nil
}

func loadTaskFilesChunk(
	ctx context.Context,
	tx *sql.Tx,
	chunk []*task.Task,
	byID map[task.TaskID]*task.Task,
	flavor pathalg.LocalPathFlavor,
) error {
	var b strings.Builder
	b.WriteString("SELECT task_id, file_index, rel_path, length, completed_length, selected, priority FROM task_files WHERE task_id IN (")
	args := make([]any, len(chunk))
	for i, tk := range chunk {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('?')
		args[i] = int64(tk.ID)
	}
	b.WriteString(") ORDER BY task_id ASC, file_index ASC")

	rows, err := tx.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return fmt.Errorf("sqlite: batch query task_files: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var rawTaskID int64
		var fileIndex int
		var relPathRaw string
		var length, completedLength int64
		var selectedInt, priority int
		if scanErr := rows.Scan(&rawTaskID, &fileIndex, &relPathRaw, &length, &completedLength, &selectedInt, &priority); scanErr != nil {
			return fmt.Errorf("sqlite: scan batch task_file: %w", scanErr)
		}
		relPath, parseErr := pathalg.ParseLocalRootedDestFor(relPathRaw, flavor)
		if parseErr != nil {
			return fmt.Errorf("sqlite: decode task_file rel_path for task %d: %w", rawTaskID, parseErr)
		}
		if owner := byID[task.TaskID(rawTaskID)]; owner != nil {
			owner.Files = append(owner.Files, task.TaskFile{
				Index:           fileIndex,
				RelPath:         relPath,
				Length:          length,
				CompletedLength: completedLength,
				Selected:        selectedInt != 0,
				Priority:        priority,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sqlite: iterate batch task_files: %w", err)
	}
	return nil
}

func scanTaskFile(rows *sql.Rows, flavor pathalg.LocalPathFlavor) (task.TaskFile, error) {
	var fileIndex int
	var relPathRaw string
	var length, completedLength int64
	var selectedInt, priority int
	if err := rows.Scan(&fileIndex, &relPathRaw, &length, &completedLength, &selectedInt, &priority); err != nil {
		return task.TaskFile{}, err
	}
	relPath, err := pathalg.ParseLocalRootedDestFor(relPathRaw, flavor)
	if err != nil {
		return task.TaskFile{}, err
	}
	return task.TaskFile{
		Index:           fileIndex,
		RelPath:         relPath,
		Length:          length,
		CompletedLength: completedLength,
		Selected:        selectedInt != 0,
		Priority:        priority,
	}, nil
}
