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
	insertRelocateHistoryQ = `INSERT INTO relocate_history (
		rule_id, task_id, task_name, protocol, from_dir, to_dir,
		locator_kind, locator_index, verify_mode, action, detail, processed_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	selectRelocateHistoryCols = `SELECT
		id, rule_id, task_id, task_name, protocol, from_dir, to_dir,
		locator_kind, locator_index, verify_mode, action, detail, processed_at
	FROM relocate_history`

	pruneRelocateHistoryQ = `DELETE FROM relocate_history WHERE processed_at < ?`
)

type RelocateHistoryRecord struct {
	ID           int64
	RuleID       string
	TaskID       task.TaskID
	TaskName     string
	Protocol     string
	FromDir      string
	ToDir        string
	LocatorKind  string
	LocatorIndex int
	VerifyMode   string
	Action       string
	Detail       string
	ProcessedAt  time.Time
}

type RelocateHistoryFilter struct {
	RuleID string
	TaskID task.TaskID
	Action string
	Limit  int
	Offset int
}

func (s *Store) InsertRelocateHistory(ctx context.Context, rec RelocateHistoryRecord) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if err := validateRelocateHistoryRecord(rec); err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, insertRelocateHistoryQ,
			rec.RuleID, int64(rec.TaskID), rec.TaskName, rec.Protocol, rec.FromDir, rec.ToDir,
			rec.LocatorKind, rec.LocatorIndex, rec.VerifyMode, rec.Action, rec.Detail,
			rec.ProcessedAt.UTC().UnixMilli(),
		); execErr != nil {
			return fmt.Errorf("sqlite: insert relocate_history: %w", execErr)
		}
		return nil
	})
}

func (s *Store) ListRelocateHistory(ctx context.Context, filter RelocateHistoryFilter) ([]RelocateHistoryRecord, int, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, 0, err
	}
	if err := validateRelocateHistoryFilter(filter); err != nil {
		return nil, 0, err
	}
	whereClause, baseArgs := buildRelocateHistoryWhereClause(filter)
	countSQL := "SELECT COUNT(*) FROM relocate_history" + whereClause
	listSQL, listArgs := buildPaginatedListQuery(
		selectRelocateHistoryCols+whereClause,
		" ORDER BY processed_at DESC, id DESC",
		baseArgs,
		filter.Limit,
		filter.Offset,
	)

	out := make([]RelocateHistoryRecord, 0)
	var total int
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, countSQL, baseArgs...).Scan(&total); err != nil {
			return fmt.Errorf("sqlite: count relocate_history: %w", err)
		}
		rows, err := tx.QueryContext(ctx, listSQL, listArgs...)
		if err != nil {
			return fmt.Errorf("sqlite: list relocate_history: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			rec, scanErr := scanRelocateHistoryRow(rows)
			if scanErr != nil {
				return fmt.Errorf("sqlite: scan relocate_history: %w", scanErr)
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// PruneRelocateHistory deletes relocate_history rows strictly older than cutoff.
func (s *Store) PruneRelocateHistory(ctx context.Context, cutoff time.Time) (int64, error) {
	if err := s.checkOpen(ctx); err != nil {
		return 0, err
	}
	if err := validatePositiveTime(cutoff, "relocate_history prune cutoff"); err != nil {
		return 0, err
	}
	cutoffMs := cutoff.UTC().UnixMilli()
	var deleted int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		n, execErr := execRowsAffected(ctx, tx, "prune relocate_history", pruneRelocateHistoryQ, cutoffMs)
		if execErr != nil {
			return execErr
		}
		deleted = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

func scanRelocateHistoryRow(scanner rowScanner) (RelocateHistoryRecord, error) {
	var rec RelocateHistoryRecord
	var rawTaskID, processedMs int64
	if err := scanner.Scan(
		&rec.ID, &rec.RuleID, &rawTaskID, &rec.TaskName, &rec.Protocol, &rec.FromDir, &rec.ToDir,
		&rec.LocatorKind, &rec.LocatorIndex, &rec.VerifyMode, &rec.Action, &rec.Detail, &processedMs,
	); err != nil {
		return RelocateHistoryRecord{}, err
	}
	if rawTaskID < 0 {
		return RelocateHistoryRecord{}, fmt.Errorf("invalid relocate_history task_id %d", rawTaskID)
	}
	if rec.LocatorIndex < -1 {
		return RelocateHistoryRecord{}, fmt.Errorf("invalid relocate_history locator_index %d", rec.LocatorIndex)
	}
	if !isValidRelocateLocatorKind(rec.LocatorKind) {
		return RelocateHistoryRecord{}, fmt.Errorf("invalid relocate_history locator_kind")
	}
	if !isValidRelocateVerifyMode(rec.VerifyMode) {
		return RelocateHistoryRecord{}, fmt.Errorf("invalid relocate_history verify_mode")
	}
	if !isValidRelocateHistoryAction(rec.Action) {
		return RelocateHistoryRecord{}, fmt.Errorf("invalid relocate_history action")
	}
	if processedMs <= 0 {
		return RelocateHistoryRecord{}, fmt.Errorf("invalid relocate_history processed_at %d", processedMs)
	}
	rec.TaskID = task.TaskID(rawTaskID)
	rec.ProcessedAt = time.UnixMilli(processedMs).UTC()
	return rec, nil
}

func buildRelocateHistoryWhereClause(filter RelocateHistoryFilter) (string, []any) {
	var conds []string
	args := make([]any, 0, 3)
	if filter.RuleID != "" {
		conds = append(conds, "rule_id = ?")
		args = append(args, filter.RuleID)
	}
	if filter.TaskID > 0 {
		conds = append(conds, "task_id = ?")
		args = append(args, int64(filter.TaskID))
	}
	if filter.Action != "" {
		conds = append(conds, "action = ?")
		args = append(args, filter.Action)
	}
	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func validateRelocateHistoryRecord(rec RelocateHistoryRecord) error {
	if err := firstErr(
		validateRequiredIdent(rec.RuleID, "relocate_history rule_id"),
		validateOptionalTaskID(rec.TaskID, "relocate_history task_id"),
		validateFreeTextNoNUL(rec.TaskName, "relocate_history task_name"),
		validateOptionalTrimmedNoControl(rec.Protocol, "relocate_history protocol"),
		validateRequiredPath(rec.FromDir, "relocate_history from_dir"),
		validateOptionalPath(rec.ToDir, "relocate_history to_dir"),
		validateFreeTextNoNUL(rec.Detail, "relocate_history detail"),
		validatePositiveTime(rec.ProcessedAt, "relocate_history processed_at"),
	); err != nil {
		return err
	}
	if !isValidRelocateLocatorKind(rec.LocatorKind) {
		return fmt.Errorf("%w: relocate_history invalid locator_kind", ports.ErrInvalidArgument)
	}
	if rec.LocatorIndex < -1 {
		return fmt.Errorf("%w: relocate_history locator_index %d must be >= -1", ports.ErrInvalidArgument, rec.LocatorIndex)
	}
	if !isValidRelocateVerifyMode(rec.VerifyMode) {
		return fmt.Errorf("%w: relocate_history invalid verify_mode", ports.ErrInvalidArgument)
	}
	if !isValidRelocateHistoryAction(rec.Action) {
		return fmt.Errorf("%w: relocate_history invalid action", ports.ErrInvalidArgument)
	}
	return nil
}

func validateRelocateHistoryFilter(filter RelocateHistoryFilter) error {
	if err := firstErr(
		validateOptionalTrimmedNoControl(filter.RuleID, "relocate_history filter rule_id"),
		validateOptionalTaskID(filter.TaskID, "relocate_history filter task_id"),
	); err != nil {
		return err
	}
	if filter.Action != "" && !isValidRelocateHistoryAction(filter.Action) {
		return fmt.Errorf("%w: relocate_history filter invalid action", ports.ErrInvalidArgument)
	}
	if filter.Limit < 0 || filter.Offset < 0 {
		return fmt.Errorf("%w: relocate_history filter limit and offset must be non-negative", ports.ErrInvalidArgument)
	}
	return nil
}

func validateOptionalPath(val, field string) error {
	if val == "" {
		return nil
	}
	return validateRequiredPath(val, field)
}

func isValidRelocateLocatorKind(kind string) bool {
	switch kind {
	case "", "hints", "path_rewrite", "http_json", "file_json", "local_scan":
		return true
	default:
		return false
	}
}

func isValidRelocateVerifyMode(mode string) bool {
	switch mode {
	case "", "auto", "quick_hash", "full_hash", "size":
		return true
	default:
		return false
	}
}

func isValidRelocateHistoryAction(action string) bool {
	switch action {
	case "relocated", "dry_run", "ambiguous", "settling", "error":
		return true
	default:
		return false
	}
}
