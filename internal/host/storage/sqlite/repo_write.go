package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var _ ports.TaskStore = (*Store)(nil)

const (
	insertTaskQ = `INSERT INTO tasks (
		id, protocol, state, finalizing_phase, queue_order,
		name, uris_json, info_hash, meta_blob, temp_dir, target_dir,
		options_json, category, error_kind, error_message,
		created_at, updated_at, completed_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	updateTaskQ = `UPDATE tasks SET
		protocol = ?, state = ?, finalizing_phase = ?, queue_order = ?,
		name = ?, uris_json = ?, info_hash = ?, meta_blob = ?, temp_dir = ?, target_dir = ?,
		options_json = ?, category = ?, error_kind = ?, error_message = ?,
		created_at = ?, updated_at = ?, completed_at = ?
	WHERE id = ?`

	insertProgressQ = `INSERT INTO task_progress (
		task_id, total_length, completed_length, uploaded_length,
		segments_blob, bitfield_blob, piece_length, num_pieces,
		etag, last_modified, accept_ranges, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	upsertProgressQ = `INSERT INTO task_progress (
		task_id, total_length, completed_length, uploaded_length,
		segments_blob, bitfield_blob, piece_length, num_pieces,
		etag, last_modified, accept_ranges, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(task_id) DO UPDATE SET
		total_length = excluded.total_length,
		completed_length = excluded.completed_length,
		uploaded_length = excluded.uploaded_length,
		segments_blob = excluded.segments_blob,
		bitfield_blob = excluded.bitfield_blob,
		piece_length = excluded.piece_length,
		num_pieces = excluded.num_pieces,
		etag = excluded.etag,
		last_modified = excluded.last_modified,
		accept_ranges = excluded.accept_ranges,
		updated_at = excluded.updated_at`

	batchUpdateProgressQ = `UPDATE task_progress SET
		total_length = ?,
		completed_length = ?,
		uploaded_length = ?,
		segments_blob = ?,
		bitfield_blob = ?,
		piece_length = ?,
		num_pieces = ?,
		etag = ?,
		last_modified = ?,
		accept_ranges = ?,
		updated_at = COALESCE(?, updated_at)
	WHERE task_id = ?`

	insertTaskFileQ = `INSERT INTO task_files (
		task_id, file_index, rel_path, length, completed_length, selected, priority
	) VALUES (?, ?, ?, ?, ?, ?, ?)`

	deleteTaskFilesQ       = `DELETE FROM task_files WHERE task_id = ?`
	updateFinalizingPhaseQ = `UPDATE tasks SET finalizing_phase = ?, updated_at = COALESCE(?, updated_at) WHERE id = ?`
	updateQueueOrderQ      = `UPDATE tasks SET queue_order = ?, updated_at = COALESCE(?, updated_at) WHERE id = ?`
	deleteTaskQ            = `DELETE FROM tasks WHERE id = ?`
	purgeStoppedTasksQ     = `DELETE FROM tasks WHERE state IN ('completed', 'error', 'removed')`
)

func (s *Store) CreateTask(ctx context.Context, t *task.Task) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	if err := s.validateTaskInput(t); err != nil {
		return err
	}
	urisJSON, optionsJSON, err := encodeTaskJSONFields(t)
	if err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, insertTaskQ,
			int64(t.ID),
			t.Protocol.String(),
			t.State.String(),
			t.FinalizingPhase.String(),
			t.QueueOrder,
			t.Name,
			urisJSON,
			encodeInfoHash(t.InfoHash),
			encodeNullableBlob(t.MetaBlob),
			encodeTempDir(t.TempDir),
			t.TargetDir.Raw(),
			optionsJSON,
			encodeCategory(t.Category),
			t.ErrorKind.String(),
			t.ErrorMessage,
			t.CreatedAt.UnixMilli(),
			t.UpdatedAt.UnixMilli(),
			encodeCompletedAt(t.CompletedAt),
		); err != nil {
			return fmt.Errorf("sqlite: insert task %d: %w", t.ID, mapSQLiteErr(err))
		}
		if err := execProgressRow(ctx, tx, insertProgressQ, t.ID, t.Progress, t.UpdatedAt.UnixMilli()); err != nil {
			return err
		}
		if err := insertTaskFiles(ctx, tx, t.ID, t.Files); err != nil {
			return err
		}
		return syncTaskTagsTx(ctx, tx, t.ID, t.Tags, taskTagCreatedAtMs(t), false)
	})
}

func (s *Store) UpdateTask(ctx context.Context, t *task.Task) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	if err := s.validateTaskInput(t); err != nil {
		return err
	}
	urisJSON, optionsJSON, err := encodeTaskJSONFields(t)
	if err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, updateTaskQ,
			t.Protocol.String(),
			t.State.String(),
			t.FinalizingPhase.String(),
			t.QueueOrder,
			t.Name,
			urisJSON,
			encodeInfoHash(t.InfoHash),
			encodeNullableBlob(t.MetaBlob),
			encodeTempDir(t.TempDir),
			t.TargetDir.Raw(),
			optionsJSON,
			encodeCategory(t.Category),
			t.ErrorKind.String(),
			t.ErrorMessage,
			t.CreatedAt.UnixMilli(),
			t.UpdatedAt.UnixMilli(),
			encodeCompletedAt(t.CompletedAt),
			int64(t.ID),
		)
		if err != nil {
			return fmt.Errorf("sqlite: update task %d: %w", t.ID, mapSQLiteErr(err))
		}
		if err := requireRowAffected(res, t.ID); err != nil {
			return err
		}
		if err := execProgressRow(ctx, tx, upsertProgressQ, t.ID, t.Progress, t.UpdatedAt.UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, deleteTaskFilesQ, int64(t.ID)); err != nil {
			return fmt.Errorf("sqlite: clear task_files for %d: %w", t.ID, err)
		}
		if err := insertTaskFiles(ctx, tx, t.ID, t.Files); err != nil {
			return err
		}
		return syncTaskTagsTx(ctx, tx, t.ID, t.Tags, taskTagCreatedAtMs(t), true)
	})
}

func (s *Store) UpdateFinalizingPhase(ctx context.Context, id task.TaskID, phase task.FinalizingPhase, updatedAt time.Time) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	if !id.IsValid() || !phase.IsValid() {
		return fmt.Errorf("%w: invalid id or finalizing phase", ports.ErrInvalidArgument)
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, updateFinalizingPhaseQ, phase.String(), encodeOptionalTimeMs(updatedAt), int64(id))
		if err != nil {
			return fmt.Errorf("sqlite: update finalizing_phase for %d: %w", id, err)
		}
		return requireRowAffected(res, id)
	})
}

func (s *Store) UpdateQueueOrder(ctx context.Context, updates []ports.QueueOrderUpdate, updatedAt time.Time) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	for i, u := range updates {
		if !u.ID.IsValid() {
			return fmt.Errorf("%w: updates[%d] invalid task id %d", ports.ErrInvalidArgument, i, u.ID)
		}
	}
	if len(updates) == 0 {
		return s.withWriter(ctx, func(*sql.DB) error { return nil })
	}
	updMs := encodeOptionalTimeMs(updatedAt)
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, updateQueueOrderQ)
		if err != nil {
			return fmt.Errorf("sqlite: prepare UpdateQueueOrder: %w", err)
		}
		defer func() { _ = stmt.Close() }()

		for _, u := range updates {
			res, err := stmt.ExecContext(ctx, u.QueueOrder, updMs, int64(u.ID))
			if err != nil {
				return fmt.Errorf("sqlite: update queue_order for %d: %w", u.ID, err)
			}
			if err := requireRowAffected(res, u.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) BatchUpdateProgress(ctx context.Context, updates []ports.ProgressUpdate) error {
	if err := s.beginOp(ctx); err != nil {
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
	if len(updates) == 0 {
		return s.withWriter(ctx, func(*sql.DB) error { return nil })
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, batchUpdateProgressQ)
		if err != nil {
			return fmt.Errorf("sqlite: prepare BatchUpdateProgress: %w", err)
		}
		defer func() { _ = stmt.Close() }()

		for _, u := range updates {
			p := u.Progress
			if _, err := stmt.ExecContext(ctx,
				p.TotalLength,
				p.CompletedLength,
				p.UploadedLength,
				encodeNullableBlob(p.Segments.MarshalBinary()),
				encodeNullableBlob(p.Bitfield),
				p.PieceLength,
				p.NumPieces,
				p.ETag,
				p.LastModified,
				boolToInt(p.AcceptRanges),
				encodeOptionalTimeMs(u.UpdatedAt),
				int64(u.ID),
			); err != nil {
				return fmt.Errorf("sqlite: batch update progress for %d: %w", u.ID, err)
			}
		}
		return nil
	})
}

func (s *Store) DeleteTask(ctx context.Context, id task.TaskID) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	if !id.IsValid() {
		return fmt.Errorf("%w: invalid task id %d", ports.ErrInvalidArgument, id)
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, deleteTaskQ, int64(id))
		if err != nil {
			return fmt.Errorf("sqlite: delete task %d: %w", id, err)
		}
		return requireRowAffected(res, id)
	})
}

func (s *Store) PurgeStopped(ctx context.Context) (int64, error) {
	var removed int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, purgeStoppedTasksQ)
		if err != nil {
			return fmt.Errorf("sqlite: purge stopped tasks: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("sqlite: purge stopped rows affected: %w", err)
		}
		removed = n
		return nil
	})
	return removed, err
}

func (s *Store) validateTaskInput(t *task.Task) error {
	if t == nil {
		return fmt.Errorf("%w: nil task", ports.ErrInvalidArgument)
	}
	if err := t.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	if s != nil && s.flavor.IsValid() && t.TargetDir.Flavor() != s.flavor {
		return fmt.Errorf("%w: task target dir flavor %s does not match store flavor %s",
			ports.ErrFlavorMismatch, t.TargetDir.Flavor(), s.flavor)
	}
	return nil
}

func encodeTaskJSONFields(t *task.Task) (string, string, error) {
	urisJSON, err := marshalURIs(t.URIs)
	if err != nil {
		return "", "", err
	}
	optsBytes, err := marshalTaskOptions(t.Options)
	if err != nil {
		return "", "", err
	}
	return urisJSON, string(optsBytes), nil
}

func execProgressRow(ctx context.Context, tx *sql.Tx, query string, id task.TaskID, p task.TaskProgress, updatedMs int64) error {
	if _, err := tx.ExecContext(ctx, query,
		int64(id),
		p.TotalLength,
		p.CompletedLength,
		p.UploadedLength,
		encodeNullableBlob(p.Segments.MarshalBinary()),
		encodeNullableBlob(p.Bitfield),
		p.PieceLength,
		p.NumPieces,
		p.ETag,
		p.LastModified,
		boolToInt(p.AcceptRanges),
		updatedMs,
	); err != nil {
		return fmt.Errorf("sqlite: write task_progress for %d: %w", id, mapSQLiteErr(err))
	}
	return nil
}

func insertTaskFiles(ctx context.Context, tx *sql.Tx, id task.TaskID, files []task.TaskFile) error {
	if len(files) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, insertTaskFileQ)
	if err != nil {
		return fmt.Errorf("sqlite: prepare insert task_files for %d: %w", id, err)
	}
	defer func() { _ = stmt.Close() }()

	for _, f := range files {
		if _, err := stmt.ExecContext(ctx,
			int64(id),
			f.Index,
			f.RelPath.SlashPath(),
			f.Length,
			f.CompletedLength,
			boolToInt(f.Selected),
			f.Priority,
		); err != nil {
			return fmt.Errorf("sqlite: insert task_file %d for task %d: %w", f.Index, id, err)
		}
	}
	return nil
}

func requireRowAffected(res sql.Result, id task.TaskID) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("sqlite: rows affected for task %d: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: task %s", ports.ErrNotFound, id)
	}
	return nil
}
