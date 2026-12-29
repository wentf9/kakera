package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/automation"
)

//kakera:opaque
//kakera:failclosed
type apiAutomationStoreAdapter struct {
	valid  bool
	holder *automationHolder
}

var _ api.AutomationStore = (*apiAutomationStoreAdapter)(nil)

func newAPIAutomationStoreAdapter(holder *automationHolder) api.AutomationStore {
	if holder == nil || !holder.IsValid() {
		return nil
	}
	return &apiAutomationStoreAdapter{valid: true, holder: holder}
}

func (a *apiAutomationStoreAdapter) IsValid() bool {
	return a != nil && a.valid && a.holder != nil && a.holder.IsValid()
}

func (a *apiAutomationStoreAdapter) GetWatchStatus(ctx context.Context) (api.WatchStatusDTO, error) {
	if !a.IsValid() {
		return api.WatchStatusDTO{}, api.ErrHandlerClosed
	}
	snap, globalEnabled, watchEnabled, metrics, err := a.holder.WatchStatus(ctx)
	if err != nil {
		return api.WatchStatusDTO{}, mapAutomationAPIError(err)
	}
	dirs := make([]api.WatchDirStatusDTO, len(snap.Dirs))
	for i, d := range snap.Dirs {
		dirs[i] = api.WatchDirStatusDTO{
			ID:                   d.ID,
			Path:                 d.Path,
			Enabled:              d.Enabled,
			Recursive:            d.Recursive,
			MapSubdirsToCategory: d.MapSubdirsToCategory,
			AutoCreateCategory:   d.AutoCreateCategory,
			Category:             d.Category,
			Tags:                 nonNilConfigStrings(d.Tags),
			SaveDir:              d.SaveDir,
			Paused:               d.Paused,
			OnSuccess:            d.OnSuccess.String(),
			OnError:              d.OnError.String(),
			Patterns:             nonNilConfigStrings(d.Patterns),
			PendingFiles:         d.PendingSettleCount,
			EnqueuedTotal:        d.EnqueuedTotal,
			DuplicateTotal:       d.DuplicateTotal,
			ErrorTotal:           d.ErrorTotal + d.PartialTotal,
			LastScanAt:           formatAPITimestamp(d.LastScanAt),
			LastError:            d.LastError,
		}
	}
	return api.WatchStatusDTO{
		Enabled:          globalEnabled,
		WatchEnabled:     watchEnabled,
		PollInterval:     snap.PollInterval.String(),
		SettleDelay:      snap.SettleDelay.String(),
		MaxFileSizeBytes: snap.MaxFileSize,
		ActiveDirs:       metrics.WatchDirsActive,
		ScansTotal:       metrics.WatchScansTotal,
		EnqueuedTotal:    metrics.WatchFilesEnqueuedTotal,
		DuplicateTotal:   metrics.WatchFilesDuplicateTotal,
		ErrorTotal:       metrics.WatchFilesErrorTotal,
		LastScanAt:       formatAPITimestamp(snap.LastScanAt),
		Dirs:             dirs,
	}, nil
}

func (a *apiAutomationStoreAdapter) ScanWatch(ctx context.Context, watchID string) (api.WatchScanResultDTO, error) {
	if !a.IsValid() {
		return api.WatchScanResultDTO{}, api.ErrHandlerClosed
	}
	sum, err := a.holder.ScanWatch(ctx, watchID)
	if err != nil {
		return api.WatchScanResultDTO{}, mapAutomationAPIError(err)
	}
	ids := make([]string, len(sum.TaskIDs))
	for i, id := range sum.TaskIDs {
		ids[i] = id.String()
	}
	errs := make([]string, 0)
	for _, d := range sum.Dirs {
		if d.ErrorMessage == "" {
			continue
		}
		if d.WatchID != "" {
			errs = append(errs, d.WatchID+": "+d.ErrorMessage)
		} else {
			errs = append(errs, d.ErrorMessage)
		}
	}
	return api.WatchScanResultDTO{
		WatchID:        watchID,
		DirsScanned:    sum.DirsScanned,
		FilesSeen:      sum.ScannedFiles,
		FilesPending:   sum.PendingSettle,
		FilesEnqueued:  sum.EnqueuedFiles,
		FilesDuplicate: sum.DuplicateFiles,
		FilesPartial:   sum.PartialFiles,
		FilesError:     sum.ErrorFiles,
		TasksEnqueued:  sum.EnqueuedTasks,
		TaskIDs:        ids,
		Errors:         errs,
		ScannedAt:      formatAPITimestamp(sum.FinishedAt),
	}, nil
}

func (a *apiAutomationStoreAdapter) ListWatchHistory(ctx context.Context, query api.WatchHistoryQuery) (api.WatchHistoryPageDTO, error) {
	if !a.IsValid() {
		return api.WatchHistoryPageDTO{}, api.ErrHandlerClosed
	}
	var st automation.WatchResultStatus
	if query.Status != "" {
		parsed, err := automation.ParseWatchResultStatus(query.Status)
		if err != nil {
			return api.WatchHistoryPageDTO{}, mapAutomationAPIError(err)
		}
		st = parsed
	}
	page, err := a.holder.ListWatchHistory(ctx, automation.WatchHistoryFilter{
		WatchID: query.WatchID,
		Status:  st,
		Limit:   query.Limit,
		Offset:  query.Offset,
	})
	if err != nil {
		return api.WatchHistoryPageDTO{}, mapAutomationAPIError(err)
	}
	items := make([]api.WatchHistoryItemDTO, len(page.Items))
	for i, rec := range page.Items {
		ids := make([]string, len(rec.TaskIDs))
		for j, id := range rec.TaskIDs {
			ids[j] = id.String()
		}
		mtimeMs := int64(0)
		if !rec.FileModTime.IsZero() {
			mtimeMs = max(rec.FileModTime.UTC().UnixMilli(), 0)
		}
		items[i] = api.WatchHistoryItemDTO{
			ID:             rec.ID,
			WatchID:        rec.WatchID,
			RelPath:        rec.RelPath,
			ContentSHA256:  rec.ContentSHA256,
			FileSize:       rec.FileSize,
			FileMtimeMs:    mtimeMs,
			Kind:           rec.Kind.String(),
			Status:         rec.Status.String(),
			EnqueuedCount:  rec.EnqueuedCount,
			DuplicateCount: rec.DuplicateCount,
			ErrorCount:     rec.ErrorCount,
			TaskIDs:        ids,
			Category:       rec.Category,
			ErrorMessage:   rec.ErrorMessage,
			ProcessedAt:    formatAPITimestamp(rec.ProcessedAt),
		}
	}
	return api.WatchHistoryPageDTO{
		Total:  page.Total,
		Limit:  query.Limit,
		Offset: query.Offset,
		Items:  items,
	}, nil
}

func (a *apiAutomationStoreAdapter) ListRSSFeeds(ctx context.Context) ([]api.RSSFeedDTO, error) {
	if !a.IsValid() {
		return nil, api.ErrHandlerClosed
	}
	feeds, err := a.holder.ListRSSFeeds(ctx)
	if err != nil {
		return nil, mapAutomationAPIError(err)
	}
	out := make([]api.RSSFeedDTO, len(feeds))
	for i, f := range feeds {
		out[i] = rssFeedToDTO(f)
	}
	return out, nil
}

func (a *apiAutomationStoreAdapter) CreateRSSFeed(ctx context.Context, req api.CreateRSSFeedRequest) (api.RSSFeedDTO, error) {
	if !a.IsValid() {
		return api.RSSFeedDTO{}, api.ErrHandlerClosed
	}
	var pollInterval algebraic.Duration
	if req.PollInterval != "" {
		d, err := algebraic.ParseDuration(req.PollInterval)
		if err != nil {
			return api.RSSFeedDTO{}, fmt.Errorf("%w: invalid poll_interval duration", api.ErrBadRequest)
		}
		pollInterval = d
	}
	created, err := a.holder.CreateRSSFeed(ctx, automation.CreateRSSFeedInput{
		Name:            req.Name,
		URL:             req.URL,
		Enabled:         req.Enabled,
		PollInterval:    pollInterval,
		Cookie:          req.Cookie,
		Headers:         req.Headers,
		UserAgent:       req.UserAgent,
		Backfill:        req.Backfill,
		DefaultCategory: req.DefaultCategory,
		DefaultTags:     req.DefaultTags,
	})
	if err != nil {
		return api.RSSFeedDTO{}, mapAutomationAPIError(err)
	}
	return rssFeedToDTO(created), nil
}

func (a *apiAutomationStoreAdapter) GetRSSFeed(ctx context.Context, id string) (api.RSSFeedDTO, error) {
	if !a.IsValid() {
		return api.RSSFeedDTO{}, api.ErrHandlerClosed
	}
	feed, err := a.holder.GetRSSFeed(ctx, id)
	if err != nil {
		return api.RSSFeedDTO{}, mapAutomationAPIError(err)
	}
	return rssFeedToDTO(feed), nil
}

func (a *apiAutomationStoreAdapter) PatchRSSFeed(ctx context.Context, id string, req api.PatchRSSFeedRequest) (api.RSSFeedDTO, error) {
	if !a.IsValid() {
		return api.RSSFeedDTO{}, api.ErrHandlerClosed
	}
	var pollPtr *algebraic.Duration
	if req.PollInterval != nil {
		var d algebraic.Duration
		if *req.PollInterval != "" {
			parsed, err := algebraic.ParseDuration(*req.PollInterval)
			if err != nil {
				return api.RSSFeedDTO{}, fmt.Errorf("%w: invalid poll_interval duration", api.ErrBadRequest)
			}
			d = parsed
		}
		pollPtr = &d
	}
	updated, err := a.holder.PatchRSSFeed(ctx, id, automation.PatchRSSFeedInput{
		Name:            req.Name,
		URL:             req.URL,
		Enabled:         req.Enabled,
		PollInterval:    pollPtr,
		Cookie:          req.Cookie,
		ClearCookie:     req.ClearCookie,
		Headers:         req.Headers,
		ClearHeaders:    req.ClearHeaders,
		UserAgent:       req.UserAgent,
		Backfill:        req.Backfill,
		DefaultCategory: req.DefaultCategory,
		DefaultTags:     req.DefaultTags,
	})
	if err != nil {
		return api.RSSFeedDTO{}, mapAutomationAPIError(err)
	}
	return rssFeedToDTO(updated), nil
}

func (a *apiAutomationStoreAdapter) DeleteRSSFeed(ctx context.Context, id string) error {
	if !a.IsValid() {
		return api.ErrHandlerClosed
	}
	return mapAutomationAPIError(a.holder.DeleteRSSFeed(ctx, id))
}

func (a *apiAutomationStoreAdapter) RefreshRSSFeed(ctx context.Context, id string) (api.RSSRefreshSummaryDTO, error) {
	if !a.IsValid() {
		return api.RSSRefreshSummaryDTO{}, api.ErrHandlerClosed
	}
	sum, err := a.holder.RefreshRSSFeed(ctx, id)
	if err != nil {
		return api.RSSRefreshSummaryDTO{}, mapAutomationAPIError(err)
	}
	return rssRefreshSummaryToDTO(sum), nil
}

func (a *apiAutomationStoreAdapter) RefreshAllRSSFeeds(ctx context.Context) (api.RSSRefreshAllDTO, error) {
	if !a.IsValid() {
		return api.RSSRefreshAllDTO{}, api.ErrHandlerClosed
	}
	res, err := a.holder.RefreshAllRSSFeeds(ctx)
	if err != nil {
		return api.RSSRefreshAllDTO{}, mapAutomationAPIError(err)
	}
	results := make([]api.RSSRefreshSummaryDTO, len(res.Results))
	for i, r := range res.Results {
		results[i] = rssRefreshSummaryToDTO(r)
	}
	return api.RSSRefreshAllDTO{
		FeedsTotal:       res.FeedsTotal,
		FeedsOK:          res.FeedsOK,
		FeedsNotModified: res.FeedsNotModified,
		FeedsError:       res.FeedsError,
		ItemsEnqueued:    res.ItemsEnqueued,
		Results:          results,
		RefreshedAt:      formatAPITimestamp(res.RefreshedAt),
	}, nil
}

func (a *apiAutomationStoreAdapter) ListRSSRules(ctx context.Context) ([]api.RSSRuleDTO, error) {
	if !a.IsValid() {
		return nil, api.ErrHandlerClosed
	}
	rules, err := a.holder.ListRSSRules(ctx)
	if err != nil {
		return nil, mapAutomationAPIError(err)
	}
	out := make([]api.RSSRuleDTO, len(rules))
	for i, r := range rules {
		out[i] = rssRuleToDTO(r)
	}
	return out, nil
}

func (a *apiAutomationStoreAdapter) CreateRSSRule(ctx context.Context, req api.CreateRSSRuleRequest) (api.RSSRuleDTO, error) {
	if !a.IsValid() {
		return api.RSSRuleDTO{}, api.ErrHandlerClosed
	}
	in, err := createRSSRuleRequestToInput(req)
	if err != nil {
		return api.RSSRuleDTO{}, err
	}
	created, err := a.holder.CreateRSSRule(ctx, in)
	if err != nil {
		return api.RSSRuleDTO{}, mapAutomationAPIError(err)
	}
	return rssRuleToDTO(created), nil
}

func (a *apiAutomationStoreAdapter) GetRSSRule(ctx context.Context, id string) (api.RSSRuleDTO, error) {
	if !a.IsValid() {
		return api.RSSRuleDTO{}, api.ErrHandlerClosed
	}
	rule, err := a.holder.GetRSSRule(ctx, id)
	if err != nil {
		return api.RSSRuleDTO{}, mapAutomationAPIError(err)
	}
	return rssRuleToDTO(rule), nil
}

func (a *apiAutomationStoreAdapter) PatchRSSRule(ctx context.Context, id string, req api.PatchRSSRuleRequest) (api.RSSRuleDTO, error) {
	if !a.IsValid() {
		return api.RSSRuleDTO{}, api.ErrHandlerClosed
	}
	var fieldsPtr *[]automation.RSSMatchField
	if req.MatchFields != nil {
		parsed, err := parseRSSMatchFieldSlice(*req.MatchFields)
		if err != nil {
			return api.RSSRuleDTO{}, err
		}
		fieldsPtr = &parsed
	}
	updated, err := a.holder.PatchRSSRule(ctx, id, automation.PatchRSSRuleInput{
		Name:                req.Name,
		Enabled:             req.Enabled,
		Priority:            req.Priority,
		FeedIDs:             req.FeedIDs,
		IncludeRegex:        req.IncludeRegex,
		ExcludeRegex:        req.ExcludeRegex,
		CaseSensitive:       req.CaseSensitive,
		MatchFields:         fieldsPtr,
		MinSizeBytes:        req.MinSizeBytes,
		MaxSizeBytes:        req.MaxSizeBytes,
		EpisodeFilter:       req.EpisodeFilter,
		SmartEpisode:        req.SmartEpisode,
		Category:            req.Category,
		AutoCreateCategory:  req.AutoCreateCategory,
		Tags:                req.Tags,
		SaveDir:             req.SaveDir,
		Paused:              req.Paused,
		StopOnMatch:         req.StopOnMatch,
		MaxDownloadsPerPoll: req.MaxDownloadsPerPoll,
	})
	if err != nil {
		return api.RSSRuleDTO{}, mapAutomationAPIError(err)
	}
	return rssRuleToDTO(updated), nil
}

func (a *apiAutomationStoreAdapter) DeleteRSSRule(ctx context.Context, id string) error {
	if !a.IsValid() {
		return api.ErrHandlerClosed
	}
	return mapAutomationAPIError(a.holder.DeleteRSSRule(ctx, id))
}

func (a *apiAutomationStoreAdapter) TestRSSRule(ctx context.Context, req api.TestRSSRuleRequest) (api.TestRSSRuleResponse, error) {
	if !a.IsValid() {
		return api.TestRSSRuleResponse{}, api.ErrHandlerClosed
	}
	var draftPtr *automation.CreateRSSRuleInput
	if req.Rule != nil {
		in, err := createRSSRuleRequestToInput(*req.Rule)
		if err != nil {
			return api.TestRSSRuleResponse{}, err
		}
		draftPtr = &in
	}
	samples := make([]automation.TestRSSRuleSampleItem, len(req.SampleItems))
	for i, s := range req.SampleItems {
		pubAt, err := parseOptionalSamplePublishedAt(i, s.PublishedAt)
		if err != nil {
			return api.TestRSSRuleResponse{}, err
		}
		samples[i] = automation.TestRSSRuleSampleItem{
			GUID:        s.GUID,
			Title:       s.Title,
			Description: s.Description,
			Link:        s.Link,
			DownloadURL: s.DownloadURL,
			Categories:  s.Categories,
			SizeBytes:   s.SizeBytes,
			InfoHash:    s.InfoHash,
			PublishedAt: pubAt,
		}
	}
	res, err := a.holder.TestRSSRule(ctx, automation.TestRSSRuleInput{
		RuleID:      req.RuleID,
		Rule:        draftPtr,
		FeedID:      req.FeedID,
		SampleItems: samples,
	})
	if err != nil {
		return api.TestRSSRuleResponse{}, mapAutomationAPIError(err)
	}
	items := make([]api.TestRSSRuleItemDTO, len(res.Items))
	for i, it := range res.Items {
		items[i] = api.TestRSSRuleItemDTO{
			Title:               it.Title,
			DownloadURLRedacted: it.DownloadURLRedacted,
			SizeBytes:           it.SizeBytes,
			Matched:             it.Matched,
			MatchedRuleID:       it.MatchedRuleID,
			Reason:              it.Reason,
			EpisodeKeys:         nonNilConfigStrings(it.EpisodeKeys),
			DedupStatus:         it.DedupStatus,
			Category:            it.Category,
			Tags:                nonNilConfigStrings(it.Tags),
		}
	}
	return api.TestRSSRuleResponse{
		FeedID:       res.FeedID,
		RuleID:       res.RuleID,
		TotalItems:   res.TotalItems,
		MatchedItems: res.MatchedItems,
		Items:        items,
	}, nil
}

func (a *apiAutomationStoreAdapter) ResetRSSRuleEpisodes(ctx context.Context, id string) (api.ResetRSSEpisodesResponse, error) {
	if !a.IsValid() {
		return api.ResetRSSEpisodesResponse{}, api.ErrHandlerClosed
	}
	deleted, err := a.holder.ResetRSSRuleEpisodes(ctx, id)
	if err != nil {
		return api.ResetRSSEpisodesResponse{}, mapAutomationAPIError(err)
	}
	return api.ResetRSSEpisodesResponse{RuleID: id, Deleted: deleted}, nil
}

func (a *apiAutomationStoreAdapter) ListRSSItems(ctx context.Context, query api.RSSItemsQuery) (api.RSSItemsPageDTO, error) {
	if !a.IsValid() {
		return api.RSSItemsPageDTO{}, api.ErrHandlerClosed
	}
	var st automation.RSSItemStatus
	if query.Status != "" {
		parsed, err := automation.ParseRSSItemStatus(query.Status)
		if err != nil {
			return api.RSSItemsPageDTO{}, mapAutomationAPIError(err)
		}
		st = parsed
	}
	page, err := a.holder.ListRSSItems(ctx, automation.RSSSeenItemFilter{
		FeedID: query.FeedID,
		RuleID: query.RuleID,
		Status: st,
		Query:  query.Query,
		Limit:  query.Limit,
		Offset: query.Offset,
	})
	if err != nil {
		return api.RSSItemsPageDTO{}, mapAutomationAPIError(err)
	}
	items := make([]api.RSSSeenItemDTO, len(page.Items))
	for i, it := range page.Items {
		taskIDStr := ""
		if it.TaskID.IsValid() {
			taskIDStr = it.TaskID.String()
		}
		items[i] = api.RSSSeenItemDTO{
			ID:                  it.ID,
			FeedID:              it.FeedID,
			ItemKey:             it.ItemKey,
			GUID:                it.GUID,
			LinkHash:            it.LinkHash,
			InfoHash:            it.InfoHash,
			EpisodeKey:          it.EpisodeKey,
			Title:               it.Title,
			DownloadURLRedacted: it.DownloadURLRedacted,
			SizeBytes:           it.SizeBytes,
			PublishedAt:         formatAPITimestamp(it.PublishedAt),
			Status:              it.Status.String(),
			RuleID:              it.RuleID,
			TaskID:              taskIDStr,
			ErrorMessage:        it.ErrorMessage,
			SeenAt:              formatAPITimestamp(it.SeenAt),
		}
	}
	return api.RSSItemsPageDTO{
		Total:  page.Total,
		Limit:  query.Limit,
		Offset: query.Offset,
		Items:  items,
	}, nil
}

func createRSSRuleRequestToInput(req api.CreateRSSRuleRequest) (automation.CreateRSSRuleInput, error) {
	fields, err := parseRSSMatchFieldSlice(req.MatchFields)
	if err != nil {
		return automation.CreateRSSRuleInput{}, err
	}
	return automation.CreateRSSRuleInput{
		Name:                req.Name,
		Enabled:             req.Enabled,
		Priority:            req.Priority,
		FeedIDs:             req.FeedIDs,
		IncludeRegex:        req.IncludeRegex,
		ExcludeRegex:        req.ExcludeRegex,
		CaseSensitive:       req.CaseSensitive,
		MatchFields:         fields,
		MinSizeBytes:        req.MinSizeBytes,
		MaxSizeBytes:        req.MaxSizeBytes,
		EpisodeFilter:       req.EpisodeFilter,
		SmartEpisode:        req.SmartEpisode,
		Category:            req.Category,
		AutoCreateCategory:  req.AutoCreateCategory,
		Tags:                req.Tags,
		SaveDir:             req.SaveDir,
		Paused:              req.Paused,
		StopOnMatch:         req.StopOnMatch,
		MaxDownloadsPerPoll: req.MaxDownloadsPerPoll,
	}, nil
}

func parseRSSMatchFieldSlice(raw []string) ([]automation.RSSMatchField, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]automation.RSSMatchField, len(raw))
	for i, s := range raw {
		f, err := automation.ParseRSSMatchFieldInput(s)
		if err != nil {
			return nil, mapAutomationAPIError(err)
		}
		out[i] = f
	}
	return out, nil
}

func parseOptionalSamplePublishedAt(idx int, raw string) (time.Time, error) {
	if raw == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC1123Z, time.RFC1123} {
		if ts, err := time.Parse(layout, raw); err == nil {
			return ts.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("%w: sample_items[%d].published_at must be a valid RFC3339 timestamp", api.ErrBadRequest, idx)
}

func rssFeedToDTO(f automation.RSSFeed) api.RSSFeedDTO {
	pollStr := ""
	if f.PollInterval.IsPositive() {
		pollStr = f.PollInterval.String()
	}
	headers := make(map[string]string, len(f.Headers))
	maps.Copy(headers, f.Headers)
	return api.RSSFeedDTO{
		ID:                  f.ID,
		Name:                f.Name,
		URL:                 f.URL,
		Enabled:             f.Enabled,
		PollInterval:        pollStr,
		HasCookie:           f.HasCookie,
		Headers:             headers,
		UserAgent:           f.UserAgent,
		Backfill:            f.Backfill,
		DefaultCategory:     f.DefaultCategory,
		DefaultTags:         nonNilConfigStrings(f.DefaultTags),
		ETag:                f.ETag,
		LastModified:        f.LastModified,
		Seeded:              f.Seeded,
		ConsecutiveFailures: f.ConsecutiveFailures,
		LastAttemptAt:       formatAPITimestamp(f.LastAttemptAt),
		LastSuccessAt:       formatAPITimestamp(f.LastSuccessAt),
		NextPollAt:          formatAPITimestamp(f.NextPollAt),
		LastError:           f.LastError,
		LastItemCount:       f.LastItemCount,
		CreatedAt:           formatAPITimestamp(f.CreatedAt),
		UpdatedAt:           formatAPITimestamp(f.UpdatedAt),
	}
}

func rssRefreshSummaryToDTO(s automation.RSSRefreshSummary) api.RSSRefreshSummaryDTO {
	ids := make([]string, len(s.TaskIDs))
	for i, id := range s.TaskIDs {
		ids[i] = id.String()
	}
	return api.RSSRefreshSummaryDTO{
		FeedID:          s.FeedID,
		FeedName:        s.FeedName,
		NotModified:     s.NotModified,
		Seeded:          s.Seeded,
		ItemsFetched:    s.ItemsFetched,
		ItemsSeeded:     s.ItemsSeeded,
		ItemsEnqueued:   s.ItemsEnqueued,
		ItemsDuplicate:  s.ItemsDuplicate,
		ItemsEpisodeDup: s.ItemsEpisodeDup,
		ItemsFiltered:   s.ItemsFiltered,
		ItemsError:      s.ItemsError,
		TaskIDs:         ids,
		Error:           s.Error,
		RefreshedAt:     formatAPITimestamp(s.RefreshedAt),
	}
}

func rssRuleToDTO(r automation.RSSRule) api.RSSRuleDTO {
	fields := make([]string, len(r.MatchFields))
	for i, f := range r.MatchFields {
		fields[i] = f.String()
	}
	return api.RSSRuleDTO{
		ID:                  r.ID,
		Name:                r.Name,
		Enabled:             r.Enabled,
		Priority:            r.Priority,
		FeedIDs:             nonNilConfigStrings(r.FeedIDs),
		IncludeRegex:        r.IncludeRegex,
		ExcludeRegex:        r.ExcludeRegex,
		CaseSensitive:       r.CaseSensitive,
		MatchFields:         fields,
		MinSizeBytes:        r.MinSizeBytes,
		MaxSizeBytes:        r.MaxSizeBytes,
		EpisodeFilter:       r.EpisodeFilter,
		SmartEpisode:        r.SmartEpisode,
		Category:            r.Category,
		AutoCreateCategory:  r.AutoCreateCategory,
		Tags:                nonNilConfigStrings(r.Tags),
		SaveDir:             r.SaveDir,
		Paused:              r.Paused,
		StopOnMatch:         r.StopOnMatch,
		MaxDownloadsPerPoll: r.MaxDownloadsPerPoll,
		MatchedCount:        r.MatchedCount,
		LastMatchedAt:       formatAPITimestamp(r.LastMatchedAt),
		CreatedAt:           formatAPITimestamp(r.CreatedAt),
		UpdatedAt:           formatAPITimestamp(r.UpdatedAt),
	}
}

func mapAutomationAPIError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, engine.ErrEngineClosed):
		return err
	case errors.Is(err, automation.ErrControllerClosed):
		return fmt.Errorf("%w: %s", api.ErrHandlerClosed, redact.Error(err))
	case errors.Is(err, automation.ErrNotFound):
		return fmt.Errorf("%w: %s", api.ErrNotFound, redact.Error(err))
	case errors.Is(err, automation.ErrConflict), errors.Is(err, automation.ErrIllegalState):
		return fmt.Errorf("%w: %s", api.ErrConflict, redact.Error(err))
	case errors.Is(err, engine.ErrPermissionDenied),
		errors.Is(err, ports.ErrReadOnly),
		errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("%w: %s", engine.ErrPermissionDenied, redact.Error(err))
	case errors.Is(err, automation.ErrInvalidArgument),
		errors.Is(err, automation.ErrFileTooLarge),
		errors.Is(err, automation.ErrUnsupportedFile):
		return fmt.Errorf("%w: %s", api.ErrBadRequest, redact.Error(err))
	default:
		return errors.New(redact.Error(err))
	}
}
