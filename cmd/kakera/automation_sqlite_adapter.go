package main

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/automation"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
)

//kakera:opaque
//kakera:failclosed
type sqliteAutomationStore struct {
	valid bool
	store *sqlite.Store
}

var (
	_ automation.WatchStore    = (*sqliteAutomationStore)(nil)
	_ automation.RSSStore      = (*sqliteAutomationStore)(nil)
	_ automation.RelocateStore = (*sqliteAutomationStore)(nil)
)

func newSQLiteAutomationStore(store *sqlite.Store) (*sqliteAutomationStore, error) {
	if store == nil || !store.IsValid() {
		return nil, fmt.Errorf("%w: valid SQLite Store is required", automation.ErrInvalidArgument)
	}
	return &sqliteAutomationStore{valid: true, store: store}, nil
}

func (s *sqliteAutomationStore) IsValid() bool {
	return s != nil && s.valid && s.store != nil && s.store.IsValid()
}

func (s *sqliteAutomationStore) HasWatchProcessed(ctx context.Context, watchID, relPath, contentSHA256 string) (bool, error) {
	if !s.IsValid() {
		return false, automation.ErrControllerClosed
	}
	ok, err := s.store.HasWatchProcessed(ctx, watchID, relPath, contentSHA256)
	return ok, mapSQLiteAutomationErr(err)
}

func (s *sqliteAutomationStore) InsertWatchHistory(ctx context.Context, rec automation.WatchHistoryRecord) error {
	if !s.IsValid() {
		return automation.ErrControllerClosed
	}
	ids := make([]string, len(rec.TaskIDs))
	for i, id := range rec.TaskIDs {
		ids[i] = id.String()
	}
	idsJSON, err := marshalJSONStringSlice(ids)
	if err != nil {
		return fmt.Errorf("%w: encode watch task_ids: %w", automation.ErrInvalidArgument, err)
	}
	mtimeMs := int64(0)
	if !rec.FileModTime.IsZero() {
		mtimeMs = max(rec.FileModTime.UTC().UnixMilli(), 0)
	}
	_, err = s.store.InsertWatchHistory(ctx, sqlite.WatchHistoryRecord{
		WatchID:        rec.WatchID,
		RelPath:        rec.RelPath,
		ContentSHA256:  rec.ContentSHA256,
		FileSize:       rec.FileSize,
		FileMtimeMs:    mtimeMs,
		Kind:           enumStringOrEmpty(rec.Kind.IsValid(), rec.Kind.String()),
		Status:         enumStringOrEmpty(rec.Status.IsValid(), rec.Status.String()),
		EnqueuedCount:  rec.EnqueuedCount,
		DuplicateCount: rec.DuplicateCount,
		ErrorCount:     rec.ErrorCount,
		TaskIDsJSON:    idsJSON,
		Category:       rec.Category,
		ErrorMessage:   rec.ErrorMessage,
		ProcessedAt:    rec.ProcessedAt,
	})
	return mapSQLiteAutomationErr(err)
}

func (s *sqliteAutomationStore) ListWatchHistory(ctx context.Context, filter automation.WatchHistoryFilter) (automation.WatchHistoryPage, error) {
	if !s.IsValid() {
		return automation.WatchHistoryPage{}, automation.ErrControllerClosed
	}
	statusStr := ""
	if filter.Status != automation.WatchResultStatusInvalid {
		if !filter.Status.IsValid() {
			return automation.WatchHistoryPage{}, fmt.Errorf("%w: invalid watch history status", automation.ErrInvalidArgument)
		}
		statusStr = filter.Status.String()
	}
	recs, total, err := s.store.ListWatchHistory(ctx, sqlite.WatchHistoryFilter{
		WatchID: filter.WatchID,
		Status:  statusStr,
		Limit:   filter.Limit,
		Offset:  filter.Offset,
	})
	if err != nil {
		return automation.WatchHistoryPage{}, mapSQLiteAutomationErr(err)
	}
	items := make([]automation.WatchHistoryRecord, len(recs))
	for i, rec := range recs {
		conv, convErr := watchHistoryFromSQLite(rec)
		if convErr != nil {
			return automation.WatchHistoryPage{}, convErr
		}
		items[i] = conv
	}
	return automation.WatchHistoryPage{Items: items, Total: total}, nil
}

func (s *sqliteAutomationStore) ListRSSFeeds(ctx context.Context) ([]automation.RSSFeedRecord, error) {
	if !s.IsValid() {
		return nil, automation.ErrControllerClosed
	}
	recs, err := s.store.ListRSSFeeds(ctx)
	if err != nil {
		return nil, mapSQLiteAutomationErr(err)
	}
	out := make([]automation.RSSFeedRecord, len(recs))
	for i, rec := range recs {
		conv, convErr := rssFeedFromSQLite(rec)
		if convErr != nil {
			return nil, convErr
		}
		out[i] = conv
	}
	return out, nil
}

func (s *sqliteAutomationStore) GetRSSFeed(ctx context.Context, id string) (automation.RSSFeedRecord, error) {
	if !s.IsValid() {
		return automation.RSSFeedRecord{}, automation.ErrControllerClosed
	}
	rec, err := s.store.GetRSSFeed(ctx, id)
	if err != nil {
		return automation.RSSFeedRecord{}, mapSQLiteAutomationErr(err)
	}
	return rssFeedFromSQLite(rec)
}

func (s *sqliteAutomationStore) CreateRSSFeed(ctx context.Context, rec automation.RSSFeedRecord) error {
	if !s.IsValid() {
		return automation.ErrControllerClosed
	}
	sqRec, err := rssFeedToSQLite(rec)
	if err != nil {
		return err
	}
	return mapSQLiteAutomationErr(s.store.CreateRSSFeed(ctx, sqRec))
}

func (s *sqliteAutomationStore) UpdateRSSFeed(ctx context.Context, rec automation.RSSFeedRecord) error {
	if !s.IsValid() {
		return automation.ErrControllerClosed
	}
	sqRec, err := rssFeedToSQLite(rec)
	if err != nil {
		return err
	}
	return mapSQLiteAutomationErr(s.store.UpdateRSSFeed(ctx, sqRec))
}

func (s *sqliteAutomationStore) DeleteRSSFeed(ctx context.Context, id string) error {
	if !s.IsValid() {
		return automation.ErrControllerClosed
	}
	return mapSQLiteAutomationErr(s.store.DeleteRSSFeed(ctx, id))
}

func (s *sqliteAutomationStore) UpdateRSSFeedPollState(ctx context.Context, state automation.RSSFeedPollState) error {
	if !s.IsValid() {
		return automation.ErrControllerClosed
	}
	return mapSQLiteAutomationErr(s.store.UpdateRSSFeedPollState(ctx, sqlite.RSSFeedPollState{
		ID:                  state.ID,
		ETag:                state.ETag,
		LastModified:        state.LastModified,
		Seeded:              state.Seeded,
		ConsecutiveFailures: state.ConsecutiveFailures,
		LastAttemptAt:       state.LastAttemptAt,
		LastSuccessAt:       state.LastSuccessAt,
		NextPollAt:          state.NextPollAt,
		LastError:           state.LastError,
		LastItemCount:       state.LastItemCount,
		UpdatedAt:           state.UpdatedAt,
	}))
}

func (s *sqliteAutomationStore) ListRSSRules(ctx context.Context) ([]automation.RSSRule, error) {
	if !s.IsValid() {
		return nil, automation.ErrControllerClosed
	}
	recs, err := s.store.ListRSSRules(ctx)
	if err != nil {
		return nil, mapSQLiteAutomationErr(err)
	}
	out := make([]automation.RSSRule, len(recs))
	for i, rec := range recs {
		conv, convErr := rssRuleFromSQLite(rec)
		if convErr != nil {
			return nil, convErr
		}
		out[i] = conv
	}
	return out, nil
}

func (s *sqliteAutomationStore) GetRSSRule(ctx context.Context, id string) (automation.RSSRule, error) {
	if !s.IsValid() {
		return automation.RSSRule{}, automation.ErrControllerClosed
	}
	rec, err := s.store.GetRSSRule(ctx, id)
	if err != nil {
		return automation.RSSRule{}, mapSQLiteAutomationErr(err)
	}
	return rssRuleFromSQLite(rec)
}

func (s *sqliteAutomationStore) CreateRSSRule(ctx context.Context, rule automation.RSSRule) error {
	if !s.IsValid() {
		return automation.ErrControllerClosed
	}
	sqRec, err := rssRuleToSQLite(rule)
	if err != nil {
		return err
	}
	return mapSQLiteAutomationErr(s.store.CreateRSSRule(ctx, sqRec))
}

func (s *sqliteAutomationStore) UpdateRSSRule(ctx context.Context, rule automation.RSSRule) error {
	if !s.IsValid() {
		return automation.ErrControllerClosed
	}
	sqRec, err := rssRuleToSQLite(rule)
	if err != nil {
		return err
	}
	return mapSQLiteAutomationErr(s.store.UpdateRSSRule(ctx, sqRec))
}

func (s *sqliteAutomationStore) DeleteRSSRule(ctx context.Context, id string) error {
	if !s.IsValid() {
		return automation.ErrControllerClosed
	}
	return mapSQLiteAutomationErr(s.store.DeleteRSSRule(ctx, id))
}

func (s *sqliteAutomationStore) IncrementRSSRuleMatched(ctx context.Context, id string, delta int64, matchedAt time.Time) error {
	if !s.IsValid() {
		return automation.ErrControllerClosed
	}
	return mapSQLiteAutomationErr(s.store.IncrementRSSRuleMatched(ctx, id, delta, matchedAt))
}

func (s *sqliteAutomationStore) HasRSSSeenByItemKey(ctx context.Context, feedID, itemKey string) (bool, error) {
	if !s.IsValid() {
		return false, automation.ErrControllerClosed
	}
	ok, err := s.store.HasRSSSeenByItemKey(ctx, feedID, itemKey)
	return ok, mapSQLiteAutomationErr(err)
}

func (s *sqliteAutomationStore) HasRSSSeenByLinkOrInfoHash(ctx context.Context, linkHash, infoHash string) (bool, error) {
	if !s.IsValid() {
		return false, automation.ErrControllerClosed
	}
	ok, err := s.store.HasRSSSeenByLinkOrInfoHash(ctx, linkHash, infoHash)
	return ok, mapSQLiteAutomationErr(err)
}

func (s *sqliteAutomationStore) InsertRSSSeenItems(ctx context.Context, items []automation.RSSSeenItemRecord) (int64, error) {
	if !s.IsValid() {
		return 0, automation.ErrControllerClosed
	}
	sqItems := make([]sqlite.RSSSeenItemRecord, len(items))
	for i, it := range items {
		sqItems[i] = sqlite.RSSSeenItemRecord{
			FeedID:              it.FeedID,
			ItemKey:             it.ItemKey,
			GUID:                it.GUID,
			LinkHash:            it.LinkHash,
			InfoHash:            it.InfoHash,
			EpisodeKey:          it.EpisodeKey,
			Title:               it.Title,
			DownloadURLRedacted: it.DownloadURLRedacted,
			SizeBytes:           it.SizeBytes,
			PublishedAt:         it.PublishedAt,
			Status:              enumStringOrEmpty(it.Status.IsValid(), it.Status.String()),
			RuleID:              it.RuleID,
			TaskID:              it.TaskID,
			ErrorMessage:        it.ErrorMessage,
			SeenAt:              it.SeenAt,
		}
	}
	n, err := s.store.InsertRSSSeenItems(ctx, sqItems)
	return n, mapSQLiteAutomationErr(err)
}

func (s *sqliteAutomationStore) ListRSSSeenItems(ctx context.Context, filter automation.RSSSeenItemFilter) (automation.RSSSeenItemPage, error) {
	if !s.IsValid() {
		return automation.RSSSeenItemPage{}, automation.ErrControllerClosed
	}
	statusStr := ""
	if filter.Status != automation.RSSItemStatusInvalid {
		if !filter.Status.IsValid() {
			return automation.RSSSeenItemPage{}, fmt.Errorf("%w: invalid rss item status", automation.ErrInvalidArgument)
		}
		statusStr = filter.Status.String()
	}
	recs, total, err := s.store.ListRSSSeenItems(ctx, sqlite.RSSSeenItemFilter{
		FeedID: filter.FeedID,
		RuleID: filter.RuleID,
		Status: statusStr,
		Query:  filter.Query,
		Limit:  filter.Limit,
		Offset: filter.Offset,
	})
	if err != nil {
		return automation.RSSSeenItemPage{}, mapSQLiteAutomationErr(err)
	}
	items := make([]automation.RSSSeenItemRecord, len(recs))
	for i, rec := range recs {
		st, stErr := automation.ParseRSSItemStatus(rec.Status)
		if stErr != nil {
			return automation.RSSSeenItemPage{}, fmt.Errorf("decode rss_seen_item status: %w", stErr)
		}
		items[i] = automation.RSSSeenItemRecord{
			ID:                  rec.ID,
			FeedID:              rec.FeedID,
			ItemKey:             rec.ItemKey,
			GUID:                rec.GUID,
			LinkHash:            rec.LinkHash,
			InfoHash:            rec.InfoHash,
			EpisodeKey:          rec.EpisodeKey,
			Title:               rec.Title,
			DownloadURLRedacted: rec.DownloadURLRedacted,
			SizeBytes:           rec.SizeBytes,
			PublishedAt:         rec.PublishedAt,
			Status:              st,
			RuleID:              rec.RuleID,
			TaskID:              rec.TaskID,
			ErrorMessage:        rec.ErrorMessage,
			SeenAt:              rec.SeenAt,
		}
	}
	return automation.RSSSeenItemPage{Items: items, Total: total}, nil
}

func (s *sqliteAutomationStore) HasRSSRuleEpisode(ctx context.Context, ruleID, episodeKey string) (bool, error) {
	if !s.IsValid() {
		return false, automation.ErrControllerClosed
	}
	ok, err := s.store.HasRSSRuleEpisode(ctx, ruleID, episodeKey)
	return ok, mapSQLiteAutomationErr(err)
}

func (s *sqliteAutomationStore) RecordRSSRuleEpisodes(ctx context.Context, records []automation.RSSRuleEpisodeRecord) (int64, error) {
	if !s.IsValid() {
		return 0, automation.ErrControllerClosed
	}
	sqRecs := make([]sqlite.RSSRuleEpisodeRecord, len(records))
	for i, r := range records {
		sqRecs[i] = sqlite.RSSRuleEpisodeRecord{
			RuleID:     r.RuleID,
			EpisodeKey: r.EpisodeKey,
			Title:      r.Title,
			TaskID:     r.TaskID,
			InfoHash:   r.InfoHash,
			CreatedAt:  r.CreatedAt,
		}
	}
	n, err := s.store.RecordRSSRuleEpisodes(ctx, sqRecs)
	return n, mapSQLiteAutomationErr(err)
}

func (s *sqliteAutomationStore) ResetRSSRuleEpisodes(ctx context.Context, ruleID string) (int64, error) {
	if !s.IsValid() {
		return 0, automation.ErrControllerClosed
	}
	n, err := s.store.ResetRSSRuleEpisodes(ctx, ruleID)
	return n, mapSQLiteAutomationErr(err)
}

func (s *sqliteAutomationStore) PruneAutomationHistory(ctx context.Context, cutoff time.Time) (rssDeleted, watchDeleted int64, err error) {
	if !s.IsValid() {
		return 0, 0, automation.ErrControllerClosed
	}
	rssDel, watchDel, err := s.store.PruneAutomationHistory(ctx, cutoff)
	return rssDel, watchDel, mapSQLiteAutomationErr(err)
}

func (s *sqliteAutomationStore) InsertRelocateHistory(ctx context.Context, rec automation.RelocateHistoryRecord) error {
	if !s.IsValid() {
		return automation.ErrControllerClosed
	}
	if !rec.Action.IsValid() {
		return fmt.Errorf("%w: invalid relocate history action", automation.ErrInvalidArgument)
	}
	protoStr, err := encodeOptionalEnum(rec.Protocol, task.ProtocolInvalid, "relocate history protocol")
	if err != nil {
		return err
	}
	kindStr, err := encodeOptionalEnum(rec.LocatorKind, automation.RelocateLocatorKindInvalid, "relocate history locator_kind")
	if err != nil {
		return err
	}
	verifyStr, err := encodeOptionalEnum(rec.VerifyMode, automation.RelocateVerifyModeInvalid, "relocate history verify_mode")
	if err != nil {
		return err
	}
	return mapSQLiteAutomationErr(s.store.InsertRelocateHistory(ctx, sqlite.RelocateHistoryRecord{
		RuleID: rec.RuleID, TaskID: rec.TaskID, TaskName: rec.TaskName, Protocol: protoStr,
		FromDir: rec.FromDir, ToDir: rec.ToDir, LocatorKind: kindStr, LocatorIndex: rec.LocatorIndex,
		VerifyMode: verifyStr, Action: rec.Action.String(), Detail: rec.Detail, ProcessedAt: rec.ProcessedAt,
	}))
}

func (s *sqliteAutomationStore) ListRelocateHistory(ctx context.Context, filter automation.RelocateHistoryFilter) (automation.RelocateHistoryPage, error) {
	if !s.IsValid() {
		return automation.RelocateHistoryPage{}, automation.ErrControllerClosed
	}
	actionStr, err := encodeOptionalEnum(filter.Action, automation.RelocateActionKindInvalid, "relocate history action")
	if err != nil {
		return automation.RelocateHistoryPage{}, err
	}
	recs, total, err := s.store.ListRelocateHistory(ctx, sqlite.RelocateHistoryFilter{
		RuleID: filter.RuleID, TaskID: filter.TaskID, Action: actionStr, Limit: filter.Limit, Offset: filter.Offset,
	})
	if err != nil {
		return automation.RelocateHistoryPage{}, mapSQLiteAutomationErr(err)
	}
	items := make([]automation.RelocateHistoryRecord, len(recs))
	for i, rec := range recs {
		conv, convErr := relocateHistoryFromSQLite(rec)
		if convErr != nil {
			return automation.RelocateHistoryPage{}, convErr
		}
		items[i] = conv
	}
	return automation.RelocateHistoryPage{Items: items, Total: int64(total)}, nil
}

func (s *sqliteAutomationStore) PruneRelocateHistory(ctx context.Context, cutoff time.Time) (int64, error) {
	if !s.IsValid() {
		return 0, automation.ErrControllerClosed
	}
	n, err := s.store.PruneRelocateHistory(ctx, cutoff)
	return n, mapSQLiteAutomationErr(err)
}

func relocateHistoryFromSQLite(rec sqlite.RelocateHistoryRecord) (automation.RelocateHistoryRecord, error) {
	proto, err := decodeOptionalEnum(rec.Protocol, task.ProtocolInvalid, task.ParseProtocol, "relocate_history protocol")
	if err != nil {
		return automation.RelocateHistoryRecord{}, err
	}
	kind, err := decodeOptionalEnum(rec.LocatorKind, automation.RelocateLocatorKindInvalid, automation.ParseRelocateLocatorKind, "relocate_history locator_kind")
	if err != nil {
		return automation.RelocateHistoryRecord{}, err
	}
	verifyMode, err := decodeOptionalEnum(rec.VerifyMode, automation.RelocateVerifyModeInvalid, automation.ParseRelocateVerifyMode, "relocate_history verify_mode")
	if err != nil {
		return automation.RelocateHistoryRecord{}, err
	}
	action, err := automation.ParseRelocateActionKind(rec.Action)
	if err != nil {
		return automation.RelocateHistoryRecord{}, fmt.Errorf("decode relocate_history action: %w", err)
	}
	return automation.RelocateHistoryRecord{
		ID: rec.ID, RuleID: rec.RuleID, TaskID: rec.TaskID, TaskName: rec.TaskName, Protocol: proto,
		FromDir: rec.FromDir, ToDir: rec.ToDir, LocatorKind: kind, LocatorIndex: rec.LocatorIndex,
		VerifyMode: verifyMode, Action: action, Detail: rec.Detail, ProcessedAt: rec.ProcessedAt,
	}, nil
}

func encodeOptionalEnum[T interface {
	comparable
	IsValid() bool
	String() string
}](val, zero T, label string) (string, error) {
	if val == zero {
		return "", nil
	}
	if !val.IsValid() {
		return "", fmt.Errorf("%w: invalid %s", automation.ErrInvalidArgument, label)
	}
	return val.String(), nil
}

func decodeOptionalEnum[T any](raw string, zero T, parse func(string) (T, error), label string) (T, error) {
	if raw == "" {
		return zero, nil
	}
	val, err := parse(raw)
	if err != nil {
		return zero, fmt.Errorf("decode %s: %w", label, err)
	}
	return val, nil
}

func mapSQLiteAutomationErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, sqlite.ErrStoreClosed):
		return fmt.Errorf("%w: %w", automation.ErrControllerClosed, err)
	case errors.Is(err, ports.ErrNotFound):
		return fmt.Errorf("%w: %w", automation.ErrNotFound, err)
	case errors.Is(err, ports.ErrAlreadyExists):
		return fmt.Errorf("%w: %w", automation.ErrConflict, err)
	case errors.Is(err, ports.ErrInvalidArgument):
		return fmt.Errorf("%w: %w", automation.ErrInvalidArgument, err)
	default:
		return err
	}
}

func watchHistoryFromSQLite(rec sqlite.WatchHistoryRecord) (automation.WatchHistoryRecord, error) {
	kind, err := automation.ParseWatchFileKind(rec.Kind)
	if err != nil {
		return automation.WatchHistoryRecord{}, fmt.Errorf("decode watch_history kind: %w", err)
	}
	status, err := automation.ParseWatchResultStatus(rec.Status)
	if err != nil {
		return automation.WatchHistoryRecord{}, fmt.Errorf("decode watch_history status: %w", err)
	}
	rawIDs, err := unmarshalJSONStringSlice(rec.TaskIDsJSON)
	if err != nil {
		return automation.WatchHistoryRecord{}, fmt.Errorf("decode watch_history task_ids: %w", err)
	}
	ids := make([]task.TaskID, 0, len(rawIDs))
	for _, raw := range rawIDs {
		id, parseErr := task.ParseTaskID(raw)
		if parseErr != nil {
			return automation.WatchHistoryRecord{}, fmt.Errorf("decode watch_history task_id: %w", parseErr)
		}
		ids = append(ids, id)
	}
	var modTime time.Time
	if rec.FileMtimeMs > 0 {
		modTime = time.UnixMilli(rec.FileMtimeMs).UTC()
	}
	return automation.WatchHistoryRecord{
		ID:             rec.ID,
		WatchID:        rec.WatchID,
		RelPath:        rec.RelPath,
		ContentSHA256:  rec.ContentSHA256,
		FileSize:       rec.FileSize,
		FileModTime:    modTime,
		Kind:           kind,
		Status:         status,
		EnqueuedCount:  rec.EnqueuedCount,
		DuplicateCount: rec.DuplicateCount,
		ErrorCount:     rec.ErrorCount,
		TaskIDs:        ids,
		Category:       rec.Category,
		ErrorMessage:   rec.ErrorMessage,
		ProcessedAt:    rec.ProcessedAt,
	}, nil
}

func rssFeedToSQLite(rec automation.RSSFeedRecord) (sqlite.RSSFeedRecord, error) {
	headersJSON, err := marshalJSONStringMap(rec.Headers)
	if err != nil {
		return sqlite.RSSFeedRecord{}, fmt.Errorf("%w: encode rss_feed headers: %w", automation.ErrInvalidArgument, err)
	}
	tagsJSON, err := marshalJSONStringSlice(rec.DefaultTags)
	if err != nil {
		return sqlite.RSSFeedRecord{}, fmt.Errorf("%w: encode rss_feed default_tags: %w", automation.ErrInvalidArgument, err)
	}
	return sqlite.RSSFeedRecord{
		ID:                  rec.ID,
		Name:                rec.Name,
		URL:                 rec.URL,
		Enabled:             rec.Enabled,
		PollIntervalMs:      rec.PollInterval.Std().Milliseconds(),
		Cookie:              rec.Cookie,
		HeadersJSON:         headersJSON,
		UserAgent:           rec.UserAgent,
		Backfill:            rec.Backfill,
		DefaultCategory:     rec.DefaultCategory,
		DefaultTagsJSON:     tagsJSON,
		ETag:                rec.ETag,
		LastModified:        rec.LastModified,
		Seeded:              rec.Seeded,
		ConsecutiveFailures: rec.ConsecutiveFailures,
		LastAttemptAt:       rec.LastAttemptAt,
		LastSuccessAt:       rec.LastSuccessAt,
		NextPollAt:          rec.NextPollAt,
		LastError:           rec.LastError,
		LastItemCount:       rec.LastItemCount,
		CreatedAt:           rec.CreatedAt,
		UpdatedAt:           rec.UpdatedAt,
	}, nil
}

func rssFeedFromSQLite(rec sqlite.RSSFeedRecord) (automation.RSSFeedRecord, error) {
	headers, err := unmarshalJSONStringMap(rec.HeadersJSON)
	if err != nil {
		return automation.RSSFeedRecord{}, fmt.Errorf("decode rss_feed headers: %w", err)
	}
	tags, err := unmarshalJSONStringSlice(rec.DefaultTagsJSON)
	if err != nil {
		return automation.RSSFeedRecord{}, fmt.Errorf("decode rss_feed default_tags: %w", err)
	}
	return automation.RSSFeedRecord{
		ID:                  rec.ID,
		Name:                rec.Name,
		URL:                 rec.URL,
		Enabled:             rec.Enabled,
		PollInterval:        algebraic.FromStdDuration(time.Duration(rec.PollIntervalMs) * time.Millisecond),
		Cookie:              rec.Cookie,
		Headers:             headers,
		UserAgent:           rec.UserAgent,
		Backfill:            rec.Backfill,
		DefaultCategory:     rec.DefaultCategory,
		DefaultTags:         tags,
		ETag:                rec.ETag,
		LastModified:        rec.LastModified,
		Seeded:              rec.Seeded,
		ConsecutiveFailures: rec.ConsecutiveFailures,
		LastAttemptAt:       rec.LastAttemptAt,
		LastSuccessAt:       rec.LastSuccessAt,
		NextPollAt:          rec.NextPollAt,
		LastError:           rec.LastError,
		LastItemCount:       rec.LastItemCount,
		CreatedAt:           rec.CreatedAt,
		UpdatedAt:           rec.UpdatedAt,
	}, nil
}

func rssRuleToSQLite(rule automation.RSSRule) (sqlite.RSSRuleRecord, error) {
	feedIDsJSON, err := marshalJSONStringSlice(rule.FeedIDs)
	if err != nil {
		return sqlite.RSSRuleRecord{}, fmt.Errorf("%w: encode rss_rule feed_ids: %w", automation.ErrInvalidArgument, err)
	}
	fieldStrs := make([]string, len(rule.MatchFields))
	for i, f := range rule.MatchFields {
		fieldStrs[i] = f.String()
	}
	matchFieldsJSON, err := marshalJSONStringSlice(fieldStrs)
	if err != nil {
		return sqlite.RSSRuleRecord{}, fmt.Errorf("%w: encode rss_rule match_fields: %w", automation.ErrInvalidArgument, err)
	}
	tagsJSON, err := marshalJSONStringSlice(rule.Tags)
	if err != nil {
		return sqlite.RSSRuleRecord{}, fmt.Errorf("%w: encode rss_rule tags: %w", automation.ErrInvalidArgument, err)
	}
	return sqlite.RSSRuleRecord{
		ID:                  rule.ID,
		Name:                rule.Name,
		Enabled:             rule.Enabled,
		Priority:            rule.Priority,
		FeedIDsJSON:         feedIDsJSON,
		IncludeRegex:        rule.IncludeRegex,
		ExcludeRegex:        rule.ExcludeRegex,
		CaseSensitive:       rule.CaseSensitive,
		MatchFieldsJSON:     matchFieldsJSON,
		MinSizeBytes:        rule.MinSizeBytes,
		MaxSizeBytes:        rule.MaxSizeBytes,
		EpisodeFilter:       rule.EpisodeFilter,
		SmartEpisode:        rule.SmartEpisode,
		Category:            rule.Category,
		AutoCreateCategory:  rule.AutoCreateCategory,
		TagsJSON:            tagsJSON,
		SaveDir:             rule.SaveDir,
		Paused:              rule.Paused,
		StopOnMatch:         rule.StopOnMatch,
		MaxDownloadsPerPoll: rule.MaxDownloadsPerPoll,
		MatchedCount:        rule.MatchedCount,
		LastMatchedAt:       rule.LastMatchedAt,
		CreatedAt:           rule.CreatedAt,
		UpdatedAt:           rule.UpdatedAt,
	}, nil
}

func rssRuleFromSQLite(rec sqlite.RSSRuleRecord) (automation.RSSRule, error) {
	feedIDs, err := unmarshalJSONStringSlice(rec.FeedIDsJSON)
	if err != nil {
		return automation.RSSRule{}, fmt.Errorf("decode rss_rule feed_ids: %w", err)
	}
	rawFields, err := unmarshalJSONStringSlice(rec.MatchFieldsJSON)
	if err != nil {
		return automation.RSSRule{}, fmt.Errorf("decode rss_rule match_fields: %w", err)
	}
	matchFields := make([]automation.RSSMatchField, len(rawFields))
	for i, raw := range rawFields {
		f, parseErr := automation.ParseRSSMatchFieldInput(raw)
		if parseErr != nil {
			return automation.RSSRule{}, fmt.Errorf("decode rss_rule match_fields[%d]: %w", i, parseErr)
		}
		matchFields[i] = f
	}
	tags, err := unmarshalJSONStringSlice(rec.TagsJSON)
	if err != nil {
		return automation.RSSRule{}, fmt.Errorf("decode rss_rule tags: %w", err)
	}
	return automation.RSSRule{
		ID:                  rec.ID,
		Name:                rec.Name,
		Enabled:             rec.Enabled,
		Priority:            rec.Priority,
		FeedIDs:             feedIDs,
		IncludeRegex:        rec.IncludeRegex,
		ExcludeRegex:        rec.ExcludeRegex,
		CaseSensitive:       rec.CaseSensitive,
		MatchFields:         matchFields,
		MinSizeBytes:        rec.MinSizeBytes,
		MaxSizeBytes:        rec.MaxSizeBytes,
		EpisodeFilter:       rec.EpisodeFilter,
		SmartEpisode:        rec.SmartEpisode,
		Category:            rec.Category,
		AutoCreateCategory:  rec.AutoCreateCategory,
		Tags:                tags,
		SaveDir:             rec.SaveDir,
		Paused:              rec.Paused,
		StopOnMatch:         rec.StopOnMatch,
		MaxDownloadsPerPoll: rec.MaxDownloadsPerPoll,
		MatchedCount:        rec.MatchedCount,
		LastMatchedAt:       rec.LastMatchedAt,
		CreatedAt:           rec.CreatedAt,
		UpdatedAt:           rec.UpdatedAt,
	}, nil
}

func marshalJSONStringSlice(in []string) (string, error) {
	if len(in) == 0 {
		return "[]", nil
	}
	raw, err := jsonv2.Marshal(in)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func unmarshalJSONStringSlice(raw string) ([]string, error) {
	if raw == "" || raw == "[]" {
		return []string{}, nil
	}
	var out []string
	if err := jsonv2.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	if out == nil {
		return []string{}, nil
	}
	return out, nil
}

func marshalJSONStringMap(in map[string]string) (string, error) {
	if len(in) == 0 {
		return "{}", nil
	}
	raw, err := jsonv2.Marshal(in, jsonv2.Deterministic(true))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func unmarshalJSONStringMap(raw string) (map[string]string, error) {
	if raw == "" || raw == "{}" {
		return map[string]string{}, nil
	}
	var out map[string]string
	if err := jsonv2.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	if out == nil {
		return map[string]string{}, nil
	}
	return out, nil
}

func enumStringOrEmpty(valid bool, s string) string {
	if !valid {
		return ""
	}
	return s
}
