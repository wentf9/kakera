package sqlite

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/ports"
)

const (
	selectRSSFeedCols = `SELECT
		id, name, url, enabled, poll_interval_ms, cookie, headers_json, user_agent, backfill,
		default_category, default_tags_json, etag, last_modified, seeded, consecutive_failures,
		last_attempt_at, last_success_at, next_poll_at, last_error, last_item_count, created_at, updated_at
	FROM rss_feeds`

	listRSSFeedsQ = selectRSSFeedCols + ` ORDER BY name ASC, id ASC`
	getRSSFeedQ   = selectRSSFeedCols + ` WHERE id = ?`

	insertRSSFeedQ = `INSERT INTO rss_feeds (
		id, name, url, enabled, poll_interval_ms, cookie, headers_json, user_agent, backfill,
		default_category, default_tags_json, etag, last_modified, seeded, consecutive_failures,
		last_attempt_at, last_success_at, next_poll_at, last_error, last_item_count, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	updateRSSFeedConfigQ = `UPDATE rss_feeds SET
		name = ?, url = ?, enabled = ?, poll_interval_ms = ?, cookie = ?, headers_json = ?,
		user_agent = ?, backfill = ?, default_category = ?, default_tags_json = ?, updated_at = ?
	WHERE id = ?`

	updateRSSFeedPollStateQ = `UPDATE rss_feeds SET
		etag = ?, last_modified = ?, seeded = ?, consecutive_failures = ?, last_attempt_at = ?,
		last_success_at = ?, next_poll_at = ?, last_error = ?, last_item_count = ?, updated_at = ?
	WHERE id = ?`

	deleteRSSFeedQ = `DELETE FROM rss_feeds WHERE id = ?`

	selectRSSRuleCols = `SELECT
		id, name, enabled, priority, feed_ids_json, include_regex, exclude_regex, case_sensitive,
		match_fields_json, min_size_bytes, max_size_bytes, episode_filter, smart_episode, category,
		auto_create_category, tags_json, save_dir, paused, stop_on_match, max_downloads_per_poll,
		matched_count, last_matched_at, created_at, updated_at
	FROM rss_rules`

	listRSSRulesQ = selectRSSRuleCols + ` ORDER BY priority ASC, id ASC`
	getRSSRuleQ   = selectRSSRuleCols + ` WHERE id = ?`

	insertRSSRuleQ = `INSERT INTO rss_rules (
		id, name, enabled, priority, feed_ids_json, include_regex, exclude_regex, case_sensitive,
		match_fields_json, min_size_bytes, max_size_bytes, episode_filter, smart_episode, category,
		auto_create_category, tags_json, save_dir, paused, stop_on_match, max_downloads_per_poll,
		matched_count, last_matched_at, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	updateRSSRuleConfigQ = `UPDATE rss_rules SET
		name = ?, enabled = ?, priority = ?, feed_ids_json = ?, include_regex = ?, exclude_regex = ?,
		case_sensitive = ?, match_fields_json = ?, min_size_bytes = ?, max_size_bytes = ?,
		episode_filter = ?, smart_episode = ?, category = ?, auto_create_category = ?, tags_json = ?,
		save_dir = ?, paused = ?, stop_on_match = ?, max_downloads_per_poll = ?, updated_at = ?
	WHERE id = ?`

	incrementRSSRuleMatchedQ = `UPDATE rss_rules SET
		matched_count = matched_count + ?,
		last_matched_at = MAX(last_matched_at, ?),
		updated_at = MAX(updated_at, ?)
	WHERE id = ?`

	deleteRSSRuleQ = `DELETE FROM rss_rules WHERE id = ?`
)

type RSSFeedRecord struct {
	ID                  string
	Name                string
	URL                 string
	Enabled             bool
	PollIntervalMs      int64
	Cookie              string
	HeadersJSON         string
	UserAgent           string
	Backfill            bool
	DefaultCategory     string
	DefaultTagsJSON     string
	ETag                string
	LastModified        string
	Seeded              bool
	ConsecutiveFailures int
	LastAttemptAt       time.Time
	LastSuccessAt       time.Time
	NextPollAt          time.Time
	LastError           string
	LastItemCount       int
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type RSSFeedPollState struct {
	ID                  string
	ETag                string
	LastModified        string
	Seeded              bool
	ConsecutiveFailures int
	LastAttemptAt       time.Time
	LastSuccessAt       time.Time
	NextPollAt          time.Time
	LastError           string
	LastItemCount       int
	UpdatedAt           time.Time
}

type RSSRuleRecord struct {
	ID                  string
	Name                string
	Enabled             bool
	Priority            int
	FeedIDsJSON         string
	IncludeRegex        string
	ExcludeRegex        string
	CaseSensitive       bool
	MatchFieldsJSON     string
	MinSizeBytes        int64
	MaxSizeBytes        int64
	EpisodeFilter       string
	SmartEpisode        bool
	Category            string
	AutoCreateCategory  bool
	TagsJSON            string
	SaveDir             string
	Paused              bool
	StopOnMatch         bool
	MaxDownloadsPerPoll int
	MatchedCount        int64
	LastMatchedAt       time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

func (s *Store) checkOpen(ctx context.Context) error {
	if err := s.beginOp(ctx); err != nil {
		return err
	}
	if !s.IsValid() {
		return ErrStoreClosed
	}
	return nil
}

func (s *Store) ListRSSFeeds(ctx context.Context) ([]RSSFeedRecord, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	out := make([]RSSFeedRecord, 0)
	err := s.withReader(ctx, func(db *sql.DB) error {
		rows, qErr := db.QueryContext(ctx, listRSSFeedsQ)
		if qErr != nil {
			return fmt.Errorf("sqlite: list rss_feeds: %w", qErr)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			rec, scanErr := scanRSSFeedRow(rows)
			if scanErr != nil {
				return fmt.Errorf("sqlite: scan rss_feed: %w", scanErr)
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) GetRSSFeed(ctx context.Context, id string) (RSSFeedRecord, error) {
	if err := s.checkOpen(ctx); err != nil {
		return RSSFeedRecord{}, err
	}
	if err := validateRequiredIdent(id, "rss_feeds id"); err != nil {
		return RSSFeedRecord{}, err
	}
	var out RSSFeedRecord
	err := s.withReader(ctx, func(db *sql.DB) error {
		rec, scanErr := scanRSSFeedRow(db.QueryRowContext(ctx, getRSSFeedQ, id))
		if scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: rss_feed %s", ports.ErrNotFound, id)
			}
			return fmt.Errorf("sqlite: get rss_feed %q: %w", id, scanErr)
		}
		out = rec
		return nil
	})
	return out, err
}

func (s *Store) CreateRSSFeed(ctx context.Context, rec RSSFeedRecord) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if err := validateRSSFeedCreate(rec); err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, insertRSSFeedQ,
			rec.ID, rec.Name, rec.URL, boolToInt(rec.Enabled), rec.PollIntervalMs,
			rec.Cookie, rec.HeadersJSON, rec.UserAgent, boolToInt(rec.Backfill),
			rec.DefaultCategory, rec.DefaultTagsJSON, rec.ETag, rec.LastModified,
			boolToInt(rec.Seeded), rec.ConsecutiveFailures, encodeZeroableTimeMs(rec.LastAttemptAt),
			encodeZeroableTimeMs(rec.LastSuccessAt), encodeZeroableTimeMs(rec.NextPollAt),
			rec.LastError, rec.LastItemCount, rec.CreatedAt.UTC().UnixMilli(), rec.UpdatedAt.UTC().UnixMilli(),
		)
		if err != nil {
			if isUniqueConstraintErr(err) {
				return fmt.Errorf("%w: rss_feed %q", ports.ErrAlreadyExists, rec.Name)
			}
			return fmt.Errorf("sqlite: insert rss_feed %q: %w", rec.ID, err)
		}
		return nil
	})
}

// UpdateRSSFeed updates configuration columns only so concurrent background poll state writes are preserved.
func (s *Store) UpdateRSSFeed(ctx context.Context, rec RSSFeedRecord) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if err := validateRSSFeedUpdate(rec); err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, updateRSSFeedConfigQ,
			rec.Name, rec.URL, boolToInt(rec.Enabled), rec.PollIntervalMs,
			rec.Cookie, rec.HeadersJSON, rec.UserAgent, boolToInt(rec.Backfill),
			rec.DefaultCategory, rec.DefaultTagsJSON, rec.UpdatedAt.UTC().UnixMilli(), rec.ID,
		)
		if err != nil {
			if isUniqueConstraintErr(err) {
				return fmt.Errorf("%w: rss_feed %q", ports.ErrAlreadyExists, rec.Name)
			}
			return fmt.Errorf("sqlite: update rss_feed %q: %w", rec.ID, err)
		}
		return requireNamedRowAffected(res, "rss_feed", rec.ID)
	})
}

func (s *Store) DeleteRSSFeed(ctx context.Context, id string) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if err := validateRequiredIdent(id, "rss_feeds id"); err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, deleteRSSFeedQ, id)
		if err != nil {
			return fmt.Errorf("sqlite: delete rss_feed %q: %w", id, err)
		}
		return requireNamedRowAffected(res, "rss_feed", id)
	})
}

func (s *Store) UpdateRSSFeedPollState(ctx context.Context, state RSSFeedPollState) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if err := validateRSSFeedPollState(state); err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, updateRSSFeedPollStateQ,
			state.ETag, state.LastModified, boolToInt(state.Seeded), state.ConsecutiveFailures,
			encodeZeroableTimeMs(state.LastAttemptAt), encodeZeroableTimeMs(state.LastSuccessAt),
			encodeZeroableTimeMs(state.NextPollAt), state.LastError, state.LastItemCount,
			state.UpdatedAt.UTC().UnixMilli(), state.ID,
		)
		if err != nil {
			return fmt.Errorf("sqlite: update rss_feed poll state %q: %w", state.ID, err)
		}
		return requireNamedRowAffected(res, "rss_feed", state.ID)
	})
}

func (s *Store) ListRSSRules(ctx context.Context) ([]RSSRuleRecord, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	out := make([]RSSRuleRecord, 0)
	err := s.withReader(ctx, func(db *sql.DB) error {
		rows, qErr := db.QueryContext(ctx, listRSSRulesQ)
		if qErr != nil {
			return fmt.Errorf("sqlite: list rss_rules: %w", qErr)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			rec, scanErr := scanRSSRuleRow(rows)
			if scanErr != nil {
				return fmt.Errorf("sqlite: scan rss_rule: %w", scanErr)
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) GetRSSRule(ctx context.Context, id string) (RSSRuleRecord, error) {
	if err := s.checkOpen(ctx); err != nil {
		return RSSRuleRecord{}, err
	}
	if err := validateRequiredIdent(id, "rss_rules id"); err != nil {
		return RSSRuleRecord{}, err
	}
	var out RSSRuleRecord
	err := s.withReader(ctx, func(db *sql.DB) error {
		rec, scanErr := scanRSSRuleRow(db.QueryRowContext(ctx, getRSSRuleQ, id))
		if scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: rss_rule %s", ports.ErrNotFound, id)
			}
			return fmt.Errorf("sqlite: get rss_rule %q: %w", id, scanErr)
		}
		out = rec
		return nil
	})
	return out, err
}

func (s *Store) CreateRSSRule(ctx context.Context, rec RSSRuleRecord) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if err := validateRSSRuleCreate(rec); err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, insertRSSRuleQ,
			rec.ID, rec.Name, boolToInt(rec.Enabled), rec.Priority, rec.FeedIDsJSON,
			rec.IncludeRegex, rec.ExcludeRegex, boolToInt(rec.CaseSensitive), rec.MatchFieldsJSON,
			rec.MinSizeBytes, rec.MaxSizeBytes, rec.EpisodeFilter, boolToInt(rec.SmartEpisode),
			rec.Category, boolToInt(rec.AutoCreateCategory), rec.TagsJSON, rec.SaveDir,
			boolToInt(rec.Paused), boolToInt(rec.StopOnMatch), rec.MaxDownloadsPerPoll,
			rec.MatchedCount, encodeZeroableTimeMs(rec.LastMatchedAt),
			rec.CreatedAt.UTC().UnixMilli(), rec.UpdatedAt.UTC().UnixMilli(),
		)
		if err != nil {
			if isUniqueConstraintErr(err) {
				return fmt.Errorf("%w: rss_rule %q", ports.ErrAlreadyExists, rec.Name)
			}
			return fmt.Errorf("sqlite: insert rss_rule %q: %w", rec.ID, err)
		}
		return nil
	})
}

// UpdateRSSRule updates rule configuration columns only so accumulated match counters are preserved.
func (s *Store) UpdateRSSRule(ctx context.Context, rec RSSRuleRecord) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if err := validateRSSRuleUpdate(rec); err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, updateRSSRuleConfigQ,
			rec.Name, boolToInt(rec.Enabled), rec.Priority, rec.FeedIDsJSON,
			rec.IncludeRegex, rec.ExcludeRegex, boolToInt(rec.CaseSensitive), rec.MatchFieldsJSON,
			rec.MinSizeBytes, rec.MaxSizeBytes, rec.EpisodeFilter, boolToInt(rec.SmartEpisode),
			rec.Category, boolToInt(rec.AutoCreateCategory), rec.TagsJSON, rec.SaveDir,
			boolToInt(rec.Paused), boolToInt(rec.StopOnMatch), rec.MaxDownloadsPerPoll,
			rec.UpdatedAt.UTC().UnixMilli(), rec.ID,
		)
		if err != nil {
			if isUniqueConstraintErr(err) {
				return fmt.Errorf("%w: rss_rule %q", ports.ErrAlreadyExists, rec.Name)
			}
			return fmt.Errorf("sqlite: update rss_rule %q: %w", rec.ID, err)
		}
		return requireNamedRowAffected(res, "rss_rule", rec.ID)
	})
}

func (s *Store) DeleteRSSRule(ctx context.Context, id string) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if err := validateRequiredIdent(id, "rss_rules id"); err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, deleteRSSRuleQ, id)
		if err != nil {
			return fmt.Errorf("sqlite: delete rss_rule %q: %w", id, err)
		}
		return requireNamedRowAffected(res, "rss_rule", id)
	})
}

func (s *Store) IncrementRSSRuleMatched(ctx context.Context, id string, delta int64, matchedAt time.Time) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if err := validateRequiredIdent(id, "rss_rules id"); err != nil {
		return err
	}
	if delta <= 0 {
		return fmt.Errorf("%w: rss_rules matched delta %d must be positive", ports.ErrInvalidArgument, delta)
	}
	if err := validatePositiveTime(matchedAt, "rss_rules matched_at"); err != nil {
		return err
	}
	matchedMs := matchedAt.UTC().UnixMilli()
	return s.withWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, incrementRSSRuleMatchedQ, delta, matchedMs, matchedMs, id)
		if err != nil {
			return fmt.Errorf("sqlite: increment rss_rule matched %q: %w", id, err)
		}
		return requireNamedRowAffected(res, "rss_rule", id)
	})
}

func scanRSSFeedRow(scanner rowScanner) (RSSFeedRecord, error) {
	var rec RSSFeedRecord
	var enabledInt, backfillInt, seededInt int
	var lastAttemptMs, lastSuccessMs, nextPollMs, createdMs, updatedMs int64
	if err := scanner.Scan(
		&rec.ID, &rec.Name, &rec.URL, &enabledInt, &rec.PollIntervalMs, &rec.Cookie,
		&rec.HeadersJSON, &rec.UserAgent, &backfillInt, &rec.DefaultCategory, &rec.DefaultTagsJSON,
		&rec.ETag, &rec.LastModified, &seededInt, &rec.ConsecutiveFailures,
		&lastAttemptMs, &lastSuccessMs, &nextPollMs, &rec.LastError, &rec.LastItemCount,
		&createdMs, &updatedMs,
	); err != nil {
		return RSSFeedRecord{}, err
	}
	rec.Enabled = enabledInt != 0
	rec.Backfill = backfillInt != 0
	rec.Seeded = seededInt != 0
	rec.LastAttemptAt = decodeZeroableTimeMs(lastAttemptMs)
	rec.LastSuccessAt = decodeZeroableTimeMs(lastSuccessMs)
	rec.NextPollAt = decodeZeroableTimeMs(nextPollMs)
	rec.CreatedAt = time.UnixMilli(createdMs).UTC()
	rec.UpdatedAt = time.UnixMilli(updatedMs).UTC()
	return rec, nil
}

func scanRSSRuleRow(scanner rowScanner) (RSSRuleRecord, error) {
	var rec RSSRuleRecord
	var enabledInt, caseSensitiveInt, smartEpisodeInt, autoCreateInt, pausedInt, stopOnMatchInt int
	var lastMatchedMs, createdMs, updatedMs int64
	if err := scanner.Scan(
		&rec.ID, &rec.Name, &enabledInt, &rec.Priority, &rec.FeedIDsJSON, &rec.IncludeRegex,
		&rec.ExcludeRegex, &caseSensitiveInt, &rec.MatchFieldsJSON, &rec.MinSizeBytes,
		&rec.MaxSizeBytes, &rec.EpisodeFilter, &smartEpisodeInt, &rec.Category, &autoCreateInt,
		&rec.TagsJSON, &rec.SaveDir, &pausedInt, &stopOnMatchInt, &rec.MaxDownloadsPerPoll,
		&rec.MatchedCount, &lastMatchedMs, &createdMs, &updatedMs,
	); err != nil {
		return RSSRuleRecord{}, err
	}
	rec.Enabled = enabledInt != 0
	rec.CaseSensitive = caseSensitiveInt != 0
	rec.SmartEpisode = smartEpisodeInt != 0
	rec.AutoCreateCategory = autoCreateInt != 0
	rec.Paused = pausedInt != 0
	rec.StopOnMatch = stopOnMatchInt != 0
	rec.LastMatchedAt = decodeZeroableTimeMs(lastMatchedMs)
	rec.CreatedAt = time.UnixMilli(createdMs).UTC()
	rec.UpdatedAt = time.UnixMilli(updatedMs).UTC()
	return rec, nil
}

func validateRSSFeedConfigFields(rec RSSFeedRecord) error {
	if err := firstErr(
		validateRequiredIdent(rec.ID, "rss_feeds id"),
		validateRequiredIdent(rec.Name, "rss_feeds name"),
		validateRequiredIdent(rec.URL, "rss_feeds url"),
		validateOptionalNoControl(rec.Cookie, "rss_feeds cookie"),
		validateJSONObject(rec.HeadersJSON, "rss_feeds headers_json"),
		validateOptionalNoControl(rec.UserAgent, "rss_feeds user_agent"),
		validateOptionalNoControl(rec.DefaultCategory, "rss_feeds default_category"),
		validateJSONArray(rec.DefaultTagsJSON, "rss_feeds default_tags_json"),
	); err != nil {
		return err
	}
	if rec.PollIntervalMs < 0 {
		return fmt.Errorf("%w: rss_feeds poll_interval_ms %d must be non-negative", ports.ErrInvalidArgument, rec.PollIntervalMs)
	}
	return nil
}

func validateRSSFeedCreate(rec RSSFeedRecord) error {
	return firstErr(
		validateRSSFeedConfigFields(rec),
		validateRSSFeedPollFields(rec.ETag, rec.LastModified, rec.ConsecutiveFailures, rec.LastAttemptAt, rec.LastSuccessAt, rec.NextPollAt, rec.LastError, rec.LastItemCount),
		validatePositiveTime(rec.CreatedAt, "rss_feeds created_at"),
		validatePositiveTime(rec.UpdatedAt, "rss_feeds updated_at"),
	)
}

func validateRSSFeedUpdate(rec RSSFeedRecord) error {
	return firstErr(
		validateRSSFeedConfigFields(rec),
		validateOptionalPositiveTime(rec.CreatedAt, "rss_feeds created_at"),
		validatePositiveTime(rec.UpdatedAt, "rss_feeds updated_at"),
	)
}

func validateRSSFeedPollState(state RSSFeedPollState) error {
	return firstErr(
		validateRequiredIdent(state.ID, "rss_feeds id"),
		validateRSSFeedPollFields(state.ETag, state.LastModified, state.ConsecutiveFailures, state.LastAttemptAt, state.LastSuccessAt, state.NextPollAt, state.LastError, state.LastItemCount),
		validatePositiveTime(state.UpdatedAt, "rss_feeds updated_at"),
	)
}

func validateRSSFeedPollFields(
	etag, lastModified string, consecutiveFailures int,
	lastAttemptAt, lastSuccessAt, nextPollAt time.Time,
	lastError string, lastItemCount int,
) error {
	if err := firstErr(
		validateOptionalNoControl(etag, "rss_feeds etag"),
		validateOptionalNoControl(lastModified, "rss_feeds last_modified"),
		validateOptionalPositiveTime(lastAttemptAt, "rss_feeds last_attempt_at"),
		validateOptionalPositiveTime(lastSuccessAt, "rss_feeds last_success_at"),
		validateOptionalPositiveTime(nextPollAt, "rss_feeds next_poll_at"),
		validateFreeTextNoNUL(lastError, "rss_feeds last_error"),
	); err != nil {
		return err
	}
	if consecutiveFailures < 0 || lastItemCount < 0 {
		return fmt.Errorf("%w: rss_feeds poll counters must be non-negative", ports.ErrInvalidArgument)
	}
	return nil
}

func validateRSSRuleConfigFields(rec RSSRuleRecord) error {
	if err := firstErr(
		validateRequiredIdent(rec.ID, "rss_rules id"),
		validateRequiredIdent(rec.Name, "rss_rules name"),
		validateJSONArray(rec.FeedIDsJSON, "rss_rules feed_ids_json"),
		validateFreeTextNoNUL(rec.IncludeRegex, "rss_rules include_regex"),
		validateFreeTextNoNUL(rec.ExcludeRegex, "rss_rules exclude_regex"),
		validateJSONArray(rec.MatchFieldsJSON, "rss_rules match_fields_json"),
		validateFreeTextNoNUL(rec.EpisodeFilter, "rss_rules episode_filter"),
		validateOptionalNoControl(rec.Category, "rss_rules category"),
		validateJSONArray(rec.TagsJSON, "rss_rules tags_json"),
		validateOptionalNoControl(rec.SaveDir, "rss_rules save_dir"),
	); err != nil {
		return err
	}
	if rec.MinSizeBytes < 0 || rec.MaxSizeBytes < 0 {
		return fmt.Errorf("%w: rss_rules size bounds must be non-negative", ports.ErrInvalidArgument)
	}
	if rec.MaxSizeBytes > 0 && rec.MinSizeBytes > rec.MaxSizeBytes {
		return fmt.Errorf("%w: rss_rules min_size_bytes %d exceeds max_size_bytes %d", ports.ErrInvalidArgument, rec.MinSizeBytes, rec.MaxSizeBytes)
	}
	if rec.MaxDownloadsPerPoll < 0 {
		return fmt.Errorf("%w: rss_rules max_downloads_per_poll %d must be non-negative", ports.ErrInvalidArgument, rec.MaxDownloadsPerPoll)
	}
	return nil
}

func validateRSSRuleCreate(rec RSSRuleRecord) error {
	if err := validateRSSRuleConfigFields(rec); err != nil {
		return err
	}
	if rec.MatchedCount < 0 {
		return fmt.Errorf("%w: rss_rules matched_count %d must be non-negative", ports.ErrInvalidArgument, rec.MatchedCount)
	}
	return firstErr(
		validateOptionalPositiveTime(rec.LastMatchedAt, "rss_rules last_matched_at"),
		validatePositiveTime(rec.CreatedAt, "rss_rules created_at"),
		validatePositiveTime(rec.UpdatedAt, "rss_rules updated_at"),
	)
}

func validateRSSRuleUpdate(rec RSSRuleRecord) error {
	return firstErr(
		validateRSSRuleConfigFields(rec),
		validateOptionalPositiveTime(rec.CreatedAt, "rss_rules created_at"),
		validatePositiveTime(rec.UpdatedAt, "rss_rules updated_at"),
	)
}

func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func validateRequiredIdent(val, field string) error {
	if val == "" || strings.TrimSpace(val) != val || hasASCIIControlChars(val) {
		return fmt.Errorf("%w: %s must be non-empty, trimmed, and free of control characters", ports.ErrInvalidArgument, field)
	}
	return nil
}

func validateRequiredPath(val, field string) error {
	if val == "" || hasASCIIControlChars(val) {
		return fmt.Errorf("%w: %s must be non-empty and free of control characters", ports.ErrInvalidArgument, field)
	}
	return nil
}

func validateOptionalNoControl(val, field string) error {
	if hasASCIIControlChars(val) {
		return fmt.Errorf("%w: %s contains control characters", ports.ErrInvalidArgument, field)
	}
	return nil
}

func validateOptionalTrimmedNoControl(val, field string) error {
	if val == "" {
		return nil
	}
	if strings.TrimSpace(val) != val || hasASCIIControlChars(val) {
		return fmt.Errorf("%w: %s must be trimmed and free of control characters", ports.ErrInvalidArgument, field)
	}
	return nil
}

func validateFreeTextNoNUL(val, field string) error {
	if strings.IndexByte(val, 0) >= 0 {
		return fmt.Errorf("%w: %s contains NUL byte", ports.ErrInvalidArgument, field)
	}
	return nil
}

func validateJSONObject(raw, field string) error {
	val := jsontext.Value(raw)
	if !val.IsValid() || val.Kind() != '{' {
		return fmt.Errorf("%w: %s must be a valid JSON object", ports.ErrInvalidArgument, field)
	}
	return nil
}

func validateJSONArray(raw, field string) error {
	val := jsontext.Value(raw)
	if !val.IsValid() || val.Kind() != '[' {
		return fmt.Errorf("%w: %s must be a valid JSON array", ports.ErrInvalidArgument, field)
	}
	return nil
}

func validatePositiveTime(t time.Time, field string) error {
	if t.IsZero() || t.UTC().UnixMilli() <= 0 {
		return fmt.Errorf("%w: %s must be a positive unix millisecond timestamp", ports.ErrInvalidArgument, field)
	}
	return nil
}

func validateOptionalPositiveTime(t time.Time, field string) error {
	if t.IsZero() {
		return nil
	}
	if t.UTC().UnixMilli() <= 0 {
		return fmt.Errorf("%w: %s must be zero or a positive unix millisecond timestamp", ports.ErrInvalidArgument, field)
	}
	return nil
}

func encodeZeroableTimeMs(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().UnixMilli()
}

func decodeZeroableTimeMs(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}
