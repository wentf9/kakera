package sqlite

import (
	"context"
	"database/sql"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	hasRSSSeenByItemKeyQ = `SELECT 1 FROM rss_seen_items WHERE feed_id = ? AND item_key = ? LIMIT 1`

	// Explicit != '' predicates allow SQLite to satisfy queries with partial indexes idx_rss_seen_{link,info}_hash.
	hasRSSSeenByLinkHashQ = `SELECT 1 FROM rss_seen_items
	WHERE link_hash = ? AND link_hash != '' AND status IN ('enqueued', 'duplicate') LIMIT 1`

	hasRSSSeenByInfoHashQ = `SELECT 1 FROM rss_seen_items
	WHERE info_hash = ? AND info_hash != '' AND status IN ('enqueued', 'duplicate') LIMIT 1`

	hasRSSSeenByLinkOrInfoHashQ = `SELECT 1 FROM rss_seen_items
	WHERE link_hash = ? AND link_hash != '' AND status IN ('enqueued', 'duplicate')
	UNION ALL
	SELECT 1 FROM rss_seen_items
	WHERE info_hash = ? AND info_hash != '' AND status IN ('enqueued', 'duplicate') LIMIT 1`

	insertRSSSeenItemQ = `INSERT INTO rss_seen_items (
		feed_id, item_key, guid, link_hash, info_hash, episode_key, title, download_url_redacted,
		size_bytes, published_at, status, rule_id, task_id, error_message, seen_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(feed_id, item_key) DO NOTHING`

	selectRSSSeenCols = `SELECT
		id, feed_id, item_key, guid, link_hash, info_hash, episode_key, title, download_url_redacted,
		size_bytes, published_at, status, rule_id, task_id, error_message, seen_at
	FROM rss_seen_items`

	hasRSSRuleEpisodeQ = `SELECT 1 FROM rss_rule_episodes WHERE rule_id = ? AND episode_key = ? LIMIT 1`

	listRSSRuleEpisodesQ = `SELECT rule_id, episode_key, title, task_id, info_hash, created_at
	FROM rss_rule_episodes WHERE rule_id = ? ORDER BY created_at DESC, episode_key ASC`

	insertRSSRuleEpisodeQ = `INSERT INTO rss_rule_episodes (
		rule_id, episode_key, title, task_id, info_hash, created_at
	) VALUES (?, ?, ?, ?, ?, ?)
	ON CONFLICT(rule_id, episode_key) DO NOTHING`

	existsRSSRuleQ        = `SELECT 1 FROM rss_rules WHERE id = ? LIMIT 1`
	resetRSSRuleEpisodesQ = `DELETE FROM rss_rule_episodes WHERE rule_id = ?`

	hasWatchProcessedQ = `SELECT 1 FROM watch_history
	WHERE watch_id = ? AND rel_path = ? AND content_sha256 = ? AND status IN ('enqueued', 'duplicate') LIMIT 1`

	insertWatchHistoryQ = `INSERT INTO watch_history (
		watch_id, rel_path, content_sha256, file_size, file_mtime_ms, kind, status,
		enqueued_count, duplicate_count, error_count, task_ids_json, category, error_message, processed_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	selectWatchHistoryCols = `SELECT
		id, watch_id, rel_path, content_sha256, file_size, file_mtime_ms, kind, status,
		enqueued_count, duplicate_count, error_count, task_ids_json, category, error_message, processed_at
	FROM watch_history`

	pruneRSSSeenItemsQ = `DELETE FROM rss_seen_items WHERE seen_at < ?`
	pruneWatchHistoryQ = `DELETE FROM watch_history WHERE processed_at < ?`
)

type RSSSeenItemRecord struct {
	ID                  int64
	FeedID              string
	ItemKey             string
	GUID                string
	LinkHash            string
	InfoHash            string
	EpisodeKey          string
	Title               string
	DownloadURLRedacted string
	SizeBytes           int64
	PublishedAt         time.Time
	Status              string
	RuleID              string
	TaskID              task.TaskID
	ErrorMessage        string
	SeenAt              time.Time
}

type RSSSeenItemFilter struct {
	FeedID string
	RuleID string
	Status string
	Query  string
	Limit  int
	Offset int
}

type RSSRuleEpisodeRecord struct {
	RuleID     string
	EpisodeKey string
	Title      string
	TaskID     task.TaskID
	InfoHash   string
	CreatedAt  time.Time
}

type WatchHistoryRecord struct {
	ID             int64
	WatchID        string
	RelPath        string
	ContentSHA256  string
	FileSize       int64
	FileMtimeMs    int64
	Kind           string
	Status         string
	EnqueuedCount  int
	DuplicateCount int
	ErrorCount     int
	TaskIDsJSON    string
	Category       string
	ErrorMessage   string
	ProcessedAt    time.Time
}

type WatchHistoryFilter struct {
	WatchID string
	Status  string
	Limit   int
	Offset  int
}

func (s *Store) queryExists(ctx context.Context, label, query string, args ...any) (bool, error) {
	var found bool
	err := s.withReader(ctx, func(db *sql.DB) error {
		var marker int
		qErr := db.QueryRowContext(ctx, query, args...).Scan(&marker)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil
		}
		if qErr != nil {
			return fmt.Errorf("sqlite: %s: %w", label, qErr)
		}
		found = true
		return nil
	})
	return found, err
}

func (s *Store) HasRSSSeenByItemKey(ctx context.Context, feedID, itemKey string) (bool, error) {
	if err := s.checkOpen(ctx); err != nil {
		return false, err
	}
	if err := firstErr(
		validateRequiredIdent(feedID, "rss_seen_items feed_id"),
		validateRequiredIdent(itemKey, "rss_seen_items item_key"),
	); err != nil {
		return false, err
	}
	return s.queryExists(ctx, "query rss_seen_items by item_key", hasRSSSeenByItemKeyQ, feedID, itemKey)
}

func (s *Store) HasRSSSeenByLinkOrInfoHash(ctx context.Context, linkHash, infoHash string) (bool, error) {
	if err := s.checkOpen(ctx); err != nil {
		return false, err
	}
	if err := firstErr(
		validateOptionalTrimmedNoControl(linkHash, "rss_seen_items link_hash"),
		validateOptionalTrimmedNoControl(infoHash, "rss_seen_items info_hash"),
	); err != nil {
		return false, err
	}
	switch {
	case linkHash == "" && infoHash == "":
		if err := s.withReader(ctx, func(*sql.DB) error { return nil }); err != nil {
			return false, err
		}
		return false, nil
	case linkHash != "" && infoHash != "":
		return s.queryExists(ctx, "query rss_seen_items by link/info hash", hasRSSSeenByLinkOrInfoHashQ, linkHash, infoHash)
	case linkHash != "":
		return s.queryExists(ctx, "query rss_seen_items by link_hash", hasRSSSeenByLinkHashQ, linkHash)
	default:
		return s.queryExists(ctx, "query rss_seen_items by info_hash", hasRSSSeenByInfoHashQ, infoHash)
	}
}

func (s *Store) InsertRSSSeenItems(ctx context.Context, items []RSSSeenItemRecord) (int64, error) {
	if err := s.checkOpen(ctx); err != nil {
		return 0, err
	}
	for i, item := range items {
		if err := validateRSSSeenItemRecord(item); err != nil {
			return 0, fmt.Errorf("items[%d]: %w", i, err)
		}
	}
	if len(items) == 0 {
		if err := s.withWriter(ctx, func(*sql.DB) error { return nil }); err != nil {
			return 0, err
		}
		return 0, nil
	}
	var inserted int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, insertRSSSeenItemQ)
		if err != nil {
			return fmt.Errorf("sqlite: prepare insert rss_seen_items: %w", err)
		}
		defer func() { _ = stmt.Close() }()
		for i, item := range items {
			res, execErr := stmt.ExecContext(ctx,
				item.FeedID, item.ItemKey, item.GUID, item.LinkHash, item.InfoHash, item.EpisodeKey,
				item.Title, item.DownloadURLRedacted, item.SizeBytes, encodeZeroableTimeMs(item.PublishedAt),
				item.Status, item.RuleID, int64(item.TaskID), item.ErrorMessage, item.SeenAt.UTC().UnixMilli(),
			)
			if execErr != nil {
				if isForeignKeyConstraintErr(execErr) {
					return fmt.Errorf("%w: rss_feed %s", ports.ErrNotFound, item.FeedID)
				}
				return fmt.Errorf("sqlite: insert rss_seen_items[%d]: %w", i, execErr)
			}
			n, raErr := res.RowsAffected()
			if raErr != nil {
				return fmt.Errorf("sqlite: rss_seen_items[%d] rows affected: %w", i, raErr)
			}
			inserted += n
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return inserted, nil
}

func (s *Store) ListRSSSeenItems(ctx context.Context, filter RSSSeenItemFilter) ([]RSSSeenItemRecord, int64, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, 0, err
	}
	if err := validateRSSSeenItemFilter(filter); err != nil {
		return nil, 0, err
	}
	whereClause, baseArgs := buildRSSSeenWhereClause(filter)
	countSQL := "SELECT COUNT(*) FROM rss_seen_items" + whereClause
	listSQL, listArgs := buildPaginatedListQuery(selectRSSSeenCols+whereClause, " ORDER BY seen_at DESC, id DESC", baseArgs, filter.Limit, filter.Offset)

	out := make([]RSSSeenItemRecord, 0)
	var total int64
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, countSQL, baseArgs...).Scan(&total); err != nil {
			return fmt.Errorf("sqlite: count rss_seen_items: %w", err)
		}
		rows, err := tx.QueryContext(ctx, listSQL, listArgs...)
		if err != nil {
			return fmt.Errorf("sqlite: list rss_seen_items: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			rec, scanErr := scanRSSSeenItemRow(rows)
			if scanErr != nil {
				return fmt.Errorf("sqlite: scan rss_seen_item: %w", scanErr)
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

func (s *Store) HasRSSRuleEpisode(ctx context.Context, ruleID, episodeKey string) (bool, error) {
	if err := s.checkOpen(ctx); err != nil {
		return false, err
	}
	if err := firstErr(
		validateRequiredIdent(ruleID, "rss_rule_episodes rule_id"),
		validateRequiredIdent(episodeKey, "rss_rule_episodes episode_key"),
	); err != nil {
		return false, err
	}
	return s.queryExists(ctx, "query rss_rule_episodes", hasRSSRuleEpisodeQ, ruleID, episodeKey)
}

func (s *Store) ListRSSRuleEpisodes(ctx context.Context, ruleID string) ([]RSSRuleEpisodeRecord, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	if err := validateRequiredIdent(ruleID, "rss_rule_episodes rule_id"); err != nil {
		return nil, err
	}
	out := make([]RSSRuleEpisodeRecord, 0)
	err := s.withReader(ctx, func(db *sql.DB) error {
		rows, qErr := db.QueryContext(ctx, listRSSRuleEpisodesQ, ruleID)
		if qErr != nil {
			return fmt.Errorf("sqlite: list rss_rule_episodes: %w", qErr)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var rec RSSRuleEpisodeRecord
			var rawTaskID, createdMs int64
			if scanErr := rows.Scan(&rec.RuleID, &rec.EpisodeKey, &rec.Title, &rawTaskID, &rec.InfoHash, &createdMs); scanErr != nil {
				return fmt.Errorf("sqlite: scan rss_rule_episode: %w", scanErr)
			}
			if rawTaskID < 0 {
				return fmt.Errorf("sqlite: invalid rss_rule_episodes task_id %d", rawTaskID)
			}
			rec.TaskID = task.TaskID(rawTaskID)
			rec.CreatedAt = time.UnixMilli(createdMs).UTC()
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) RecordRSSRuleEpisodes(ctx context.Context, records []RSSRuleEpisodeRecord) (int64, error) {
	if err := s.checkOpen(ctx); err != nil {
		return 0, err
	}
	for i, rec := range records {
		if err := validateRSSRuleEpisodeRecord(rec); err != nil {
			return 0, fmt.Errorf("records[%d]: %w", i, err)
		}
	}
	if len(records) == 0 {
		if err := s.withWriter(ctx, func(*sql.DB) error { return nil }); err != nil {
			return 0, err
		}
		return 0, nil
	}
	var inserted int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, insertRSSRuleEpisodeQ)
		if err != nil {
			return fmt.Errorf("sqlite: prepare insert rss_rule_episodes: %w", err)
		}
		defer func() { _ = stmt.Close() }()
		for i, rec := range records {
			res, execErr := stmt.ExecContext(ctx, rec.RuleID, rec.EpisodeKey, rec.Title, int64(rec.TaskID), rec.InfoHash, rec.CreatedAt.UTC().UnixMilli())
			if execErr != nil {
				if isForeignKeyConstraintErr(execErr) {
					return fmt.Errorf("%w: rss_rule %s", ports.ErrNotFound, rec.RuleID)
				}
				return fmt.Errorf("sqlite: insert rss_rule_episodes[%d]: %w", i, execErr)
			}
			n, raErr := res.RowsAffected()
			if raErr != nil {
				return fmt.Errorf("sqlite: rss_rule_episodes[%d] rows affected: %w", i, raErr)
			}
			inserted += n
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return inserted, nil
}

func (s *Store) ResetRSSRuleEpisodes(ctx context.Context, ruleID string) (int64, error) {
	if err := s.checkOpen(ctx); err != nil {
		return 0, err
	}
	if err := validateRequiredIdent(ruleID, "rss_rule_episodes rule_id"); err != nil {
		return 0, err
	}
	var deleted int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		var marker int
		if qErr := tx.QueryRowContext(ctx, existsRSSRuleQ, ruleID).Scan(&marker); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: rss_rule %s", ports.ErrNotFound, ruleID)
			}
			return fmt.Errorf("sqlite: check rss_rule %q: %w", ruleID, qErr)
		}
		res, delErr := tx.ExecContext(ctx, resetRSSRuleEpisodesQ, ruleID)
		if delErr != nil {
			return fmt.Errorf("sqlite: reset rss_rule_episodes for %q: %w", ruleID, delErr)
		}
		n, raErr := res.RowsAffected()
		if raErr != nil {
			return fmt.Errorf("sqlite: reset rss_rule_episodes rows affected: %w", raErr)
		}
		deleted = n
		return nil
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

func (s *Store) HasWatchProcessed(ctx context.Context, watchID, relPath, contentSHA256 string) (bool, error) {
	if err := s.checkOpen(ctx); err != nil {
		return false, err
	}
	if err := firstErr(
		validateRequiredIdent(watchID, "watch_history watch_id"),
		validateRequiredPath(relPath, "watch_history rel_path"),
		validateRequiredIdent(contentSHA256, "watch_history content_sha256"),
	); err != nil {
		return false, err
	}
	return s.queryExists(ctx, "query watch_history processed", hasWatchProcessedQ, watchID, relPath, contentSHA256)
}

func (s *Store) InsertWatchHistory(ctx context.Context, rec WatchHistoryRecord) (int64, error) {
	if err := s.checkOpen(ctx); err != nil {
		return 0, err
	}
	if err := validateWatchHistoryRecord(rec); err != nil {
		return 0, err
	}
	var id int64
	err := s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx, insertWatchHistoryQ,
			rec.WatchID, rec.RelPath, rec.ContentSHA256, rec.FileSize, rec.FileMtimeMs, rec.Kind,
			rec.Status, rec.EnqueuedCount, rec.DuplicateCount, rec.ErrorCount, rec.TaskIDsJSON,
			rec.Category, rec.ErrorMessage, rec.ProcessedAt.UTC().UnixMilli(),
		)
		if execErr != nil {
			return fmt.Errorf("sqlite: insert watch_history: %w", execErr)
		}
		lastID, idErr := res.LastInsertId()
		if idErr != nil {
			return fmt.Errorf("sqlite: watch_history last insert id: %w", idErr)
		}
		id = lastID
		return nil
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

func (s *Store) ListWatchHistory(ctx context.Context, filter WatchHistoryFilter) ([]WatchHistoryRecord, int64, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, 0, err
	}
	if err := validateWatchHistoryFilter(filter); err != nil {
		return nil, 0, err
	}
	whereClause, baseArgs := buildWatchHistoryWhereClause(filter)
	countSQL := "SELECT COUNT(*) FROM watch_history" + whereClause
	listSQL, listArgs := buildPaginatedListQuery(selectWatchHistoryCols+whereClause, " ORDER BY processed_at DESC, id DESC", baseArgs, filter.Limit, filter.Offset)

	out := make([]WatchHistoryRecord, 0)
	var total int64
	err := s.withReadTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, countSQL, baseArgs...).Scan(&total); err != nil {
			return fmt.Errorf("sqlite: count watch_history: %w", err)
		}
		rows, err := tx.QueryContext(ctx, listSQL, listArgs...)
		if err != nil {
			return fmt.Errorf("sqlite: list watch_history: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			rec, scanErr := scanWatchHistoryRow(rows)
			if scanErr != nil {
				return fmt.Errorf("sqlite: scan watch_history: %w", scanErr)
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

// PruneAutomationHistory deletes rss_seen_items and watch_history strictly older than cutoff
// while keeping rss_rule_episodes intact until a rule is deleted or explicitly reset.
func (s *Store) PruneAutomationHistory(ctx context.Context, cutoff time.Time) (rssDeleted, watchDeleted int64, err error) {
	if err := s.checkOpen(ctx); err != nil {
		return 0, 0, err
	}
	if err := validatePositiveTime(cutoff, "prune cutoff"); err != nil {
		return 0, 0, err
	}
	cutoffMs := cutoff.UTC().UnixMilli()
	err = s.withWriteTx(ctx, func(tx *sql.Tx) error {
		nRSS, execErr := execRowsAffected(ctx, tx, "prune rss_seen_items", pruneRSSSeenItemsQ, cutoffMs)
		if execErr != nil {
			return execErr
		}
		nWatch, execErr := execRowsAffected(ctx, tx, "prune watch_history", pruneWatchHistoryQ, cutoffMs)
		if execErr != nil {
			return execErr
		}
		rssDeleted = nRSS
		watchDeleted = nWatch
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return rssDeleted, watchDeleted, nil
}

func execRowsAffected(ctx context.Context, tx *sql.Tx, label, query string, args ...any) (int64, error) {
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("sqlite: %s: %w", label, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sqlite: %s rows affected: %w", label, err)
	}
	return n, nil
}

func scanRSSSeenItemRow(scanner rowScanner) (RSSSeenItemRecord, error) {
	var rec RSSSeenItemRecord
	var publishedMs, rawTaskID, seenMs int64
	if err := scanner.Scan(
		&rec.ID, &rec.FeedID, &rec.ItemKey, &rec.GUID, &rec.LinkHash, &rec.InfoHash, &rec.EpisodeKey,
		&rec.Title, &rec.DownloadURLRedacted, &rec.SizeBytes, &publishedMs,
		&rec.Status, &rec.RuleID, &rawTaskID, &rec.ErrorMessage, &seenMs,
	); err != nil {
		return RSSSeenItemRecord{}, err
	}
	if rawTaskID < 0 {
		return RSSSeenItemRecord{}, fmt.Errorf("invalid rss_seen_items task_id %d", rawTaskID)
	}
	rec.TaskID = task.TaskID(rawTaskID)
	rec.PublishedAt = decodeZeroableTimeMs(publishedMs)
	rec.SeenAt = time.UnixMilli(seenMs).UTC()
	return rec, nil
}

func scanWatchHistoryRow(scanner rowScanner) (WatchHistoryRecord, error) {
	var rec WatchHistoryRecord
	var processedMs int64
	if err := scanner.Scan(
		&rec.ID, &rec.WatchID, &rec.RelPath, &rec.ContentSHA256, &rec.FileSize, &rec.FileMtimeMs,
		&rec.Kind, &rec.Status, &rec.EnqueuedCount, &rec.DuplicateCount, &rec.ErrorCount,
		&rec.TaskIDsJSON, &rec.Category, &rec.ErrorMessage, &processedMs,
	); err != nil {
		return WatchHistoryRecord{}, err
	}
	if err := validateTaskIDsJSON(rec.TaskIDsJSON, "watch_history task_ids_json"); err != nil {
		return WatchHistoryRecord{}, err
	}
	rec.ProcessedAt = time.UnixMilli(processedMs).UTC()
	return rec, nil
}

func buildRSSSeenWhereClause(filter RSSSeenItemFilter) (string, []any) {
	var conds []string
	args := make([]any, 0, 7)
	if filter.FeedID != "" {
		conds = append(conds, "feed_id = ?")
		args = append(args, filter.FeedID)
	}
	if filter.RuleID != "" {
		conds = append(conds, "rule_id = ?")
		args = append(args, filter.RuleID)
	}
	if filter.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, filter.Status)
	}
	if q := strings.TrimSpace(filter.Query); q != "" {
		pat := escapeLikePattern(q)
		conds = append(conds, `(LOWER(title) LIKE ? ESCAPE '\' OR LOWER(episode_key) LIKE ? ESCAPE '\' OR LOWER(guid) LIKE ? ESCAPE '\' OR LOWER(error_message) LIKE ? ESCAPE '\')`)
		args = append(args, pat, pat, pat, pat)
	}
	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func buildWatchHistoryWhereClause(filter WatchHistoryFilter) (string, []any) {
	var conds []string
	args := make([]any, 0, 2)
	if filter.WatchID != "" {
		conds = append(conds, "watch_id = ?")
		args = append(args, filter.WatchID)
	}
	if filter.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, filter.Status)
	}
	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

func buildPaginatedListQuery(baseSelect, orderClause string, baseArgs []any, limit, offset int) (string, []any) {
	var b strings.Builder
	b.WriteString(baseSelect)
	b.WriteString(orderClause)
	args := make([]any, len(baseArgs), len(baseArgs)+2)
	copy(args, baseArgs)
	switch {
	case limit > 0 && offset > 0:
		b.WriteString(" LIMIT ? OFFSET ?")
		args = append(args, limit, offset)
	case limit > 0:
		b.WriteString(" LIMIT ?")
		args = append(args, limit)
	case offset > 0:
		b.WriteString(" LIMIT -1 OFFSET ?")
		args = append(args, offset)
	}
	return b.String(), args
}

func escapeLikePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(strings.ToLower(q)) + "%"
}

func validateRSSSeenItemRecord(rec RSSSeenItemRecord) error {
	if err := firstErr(
		validateRequiredIdent(rec.FeedID, "rss_seen_items feed_id"),
		validateRequiredIdent(rec.ItemKey, "rss_seen_items item_key"),
		validateOptionalNoControl(rec.GUID, "rss_seen_items guid"),
		validateOptionalTrimmedNoControl(rec.LinkHash, "rss_seen_items link_hash"),
		validateOptionalTrimmedNoControl(rec.InfoHash, "rss_seen_items info_hash"),
		validateOptionalTrimmedNoControl(rec.EpisodeKey, "rss_seen_items episode_key"),
		validateFreeTextNoNUL(rec.Title, "rss_seen_items title"),
		validateOptionalNoControl(rec.DownloadURLRedacted, "rss_seen_items download_url_redacted"),
		validateOptionalNonNegativeTime(rec.PublishedAt, "rss_seen_items published_at"),
		validateOptionalTrimmedNoControl(rec.RuleID, "rss_seen_items rule_id"),
		validateOptionalTaskID(rec.TaskID, "rss_seen_items task_id"),
		validateFreeTextNoNUL(rec.ErrorMessage, "rss_seen_items error_message"),
		validatePositiveTime(rec.SeenAt, "rss_seen_items seen_at"),
	); err != nil {
		return err
	}
	if rec.SizeBytes < 0 {
		return fmt.Errorf("%w: rss_seen_items size_bytes %d must be non-negative", ports.ErrInvalidArgument, rec.SizeBytes)
	}
	if !isValidRSSSeenStatus(rec.Status) {
		return fmt.Errorf("%w: rss_seen_items invalid status", ports.ErrInvalidArgument)
	}
	return nil
}

func validateRSSSeenItemFilter(filter RSSSeenItemFilter) error {
	if err := firstErr(
		validateOptionalTrimmedNoControl(filter.FeedID, "rss_seen_items filter feed_id"),
		validateOptionalTrimmedNoControl(filter.RuleID, "rss_seen_items filter rule_id"),
		validateOptionalNoControl(filter.Query, "rss_seen_items filter query"),
	); err != nil {
		return err
	}
	if filter.Status != "" && !isValidRSSSeenStatus(filter.Status) {
		return fmt.Errorf("%w: rss_seen_items filter invalid status", ports.ErrInvalidArgument)
	}
	if filter.Limit < 0 || filter.Offset < 0 {
		return fmt.Errorf("%w: rss_seen_items filter limit and offset must be non-negative", ports.ErrInvalidArgument)
	}
	return nil
}

func validateRSSRuleEpisodeRecord(rec RSSRuleEpisodeRecord) error {
	return firstErr(
		validateRequiredIdent(rec.RuleID, "rss_rule_episodes rule_id"),
		validateRequiredIdent(rec.EpisodeKey, "rss_rule_episodes episode_key"),
		validateFreeTextNoNUL(rec.Title, "rss_rule_episodes title"),
		validateOptionalTaskID(rec.TaskID, "rss_rule_episodes task_id"),
		validateOptionalTrimmedNoControl(rec.InfoHash, "rss_rule_episodes info_hash"),
		validatePositiveTime(rec.CreatedAt, "rss_rule_episodes created_at"),
	)
}

func validateWatchHistoryRecord(rec WatchHistoryRecord) error {
	if err := firstErr(
		validateRequiredIdent(rec.WatchID, "watch_history watch_id"),
		validateRequiredPath(rec.RelPath, "watch_history rel_path"),
		validateTaskIDsJSON(rec.TaskIDsJSON, "watch_history task_ids_json"),
		validateOptionalNoControl(rec.Category, "watch_history category"),
		validateFreeTextNoNUL(rec.ErrorMessage, "watch_history error_message"),
		validatePositiveTime(rec.ProcessedAt, "watch_history processed_at"),
	); err != nil {
		return err
	}
	if !isValidWatchFileKind(rec.Kind) {
		return fmt.Errorf("%w: watch_history invalid kind", ports.ErrInvalidArgument)
	}
	if !isValidWatchHistoryStatus(rec.Status) {
		return fmt.Errorf("%w: watch_history invalid status", ports.ErrInvalidArgument)
	}
	if rec.Status == "enqueued" || rec.Status == "duplicate" {
		if err := validateRequiredIdent(rec.ContentSHA256, "watch_history content_sha256"); err != nil {
			return err
		}
	} else if err := validateOptionalTrimmedNoControl(rec.ContentSHA256, "watch_history content_sha256"); err != nil {
		return err
	}
	if rec.FileSize < 0 || rec.FileMtimeMs < 0 || rec.EnqueuedCount < 0 || rec.DuplicateCount < 0 || rec.ErrorCount < 0 {
		return fmt.Errorf("%w: watch_history sizes and counts must be non-negative", ports.ErrInvalidArgument)
	}
	return nil
}

func validateWatchHistoryFilter(filter WatchHistoryFilter) error {
	if err := validateOptionalTrimmedNoControl(filter.WatchID, "watch_history filter watch_id"); err != nil {
		return err
	}
	if filter.Status != "" && !isValidWatchHistoryStatus(filter.Status) {
		return fmt.Errorf("%w: watch_history filter invalid status", ports.ErrInvalidArgument)
	}
	if filter.Limit < 0 || filter.Offset < 0 {
		return fmt.Errorf("%w: watch_history filter limit and offset must be non-negative", ports.ErrInvalidArgument)
	}
	return nil
}

func isValidRSSSeenStatus(status string) bool {
	switch status {
	case "seeded", "enqueued", "duplicate", "episode_dup", "filtered", "error":
		return true
	default:
		return false
	}
}

func isValidWatchFileKind(kind string) bool {
	switch kind {
	case "torrent", "magnet", "urls":
		return true
	default:
		return false
	}
}

func isValidWatchHistoryStatus(status string) bool {
	switch status {
	case "enqueued", "duplicate", "partial", "error":
		return true
	default:
		return false
	}
}

func validateOptionalNonNegativeTime(t time.Time, field string) error {
	if t.IsZero() {
		return nil
	}
	if t.UTC().UnixMilli() < 0 {
		return fmt.Errorf("%w: %s must be zero or a non-negative unix millisecond timestamp", ports.ErrInvalidArgument, field)
	}
	return nil
}

func validateOptionalTaskID(id task.TaskID, field string) error {
	if id < 0 {
		return fmt.Errorf("%w: %s must be non-negative", ports.ErrInvalidArgument, field)
	}
	return nil
}

func validateTaskIDsJSON(raw, field string) error {
	if err := validateJSONArray(raw, field); err != nil {
		return err
	}
	var ids []string
	if err := jsonv2.Unmarshal([]byte(raw), &ids); err != nil {
		return fmt.Errorf("%w: %s must be a JSON array of task IDs", ports.ErrInvalidArgument, field)
	}
	for i, id := range ids {
		if _, err := task.ParseTaskID(id); err != nil {
			return fmt.Errorf("%w: %s[%d]: %w", ports.ErrInvalidArgument, field, i, err)
		}
	}
	return nil
}
