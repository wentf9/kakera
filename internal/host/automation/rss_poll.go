package automation

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type rssEnqueueResult struct {
	status       RSSItemStatus
	taskID       task.TaskID
	infoHash     string
	errorMessage string
}

func (c *RSSController) pollFeedByID(ctx context.Context, feedID string) (RSSRefreshSummary, error) {
	lk := c.feedLock(feedID)
	if err := lk.Lock(ctx); err != nil {
		return RSSRefreshSummary{}, err
	}
	defer lk.Unlock()
	if err := c.acquireSem(ctx); err != nil {
		return RSSRefreshSummary{}, err
	}
	defer c.releaseSem()
	if !c.IsValid() {
		return RSSRefreshSummary{}, ErrControllerClosed
	}

	feed, err := c.store.GetRSSFeed(ctx, feedID)
	if err != nil {
		return RSSRefreshSummary{}, mapRSSStoreErr(err)
	}
	return c.executeFeedPoll(ctx, feed)
}

func (c *RSSController) executeFeedPoll(ctx context.Context, feed RSSFeedRecord) (RSSRefreshSummary, error) {
	now := c.clock.Now().UTC()
	auth := newRSSFeedAuth(feed.Cookie, feed.Headers)
	summary := RSSRefreshSummary{FeedID: feed.ID, FeedName: feed.Name, RefreshedAt: now}

	fetched, err := c.fetchFeedHTTP(ctx, feed, auth, true)
	if err != nil {
		if isContextAbort(ctx.Err(), err) {
			return summary, err
		}
		return c.recordFeedPollFailure(ctx, feed, summary, now, err)
	}
	if fetched.notModified {
		return c.recordFeedPollNotModified(ctx, feed, summary, now, fetched)
	}
	summary.ItemsFetched = len(fetched.items)
	if !feed.Backfill && !feed.Seeded {
		return c.seedFeedItems(ctx, feed, summary, now, fetched)
	}
	return c.processFeedItems(ctx, feed, auth, summary, now, fetched)
}

func (c *RSSController) recordFeedPollFailure(
	ctx context.Context,
	feed RSSFeedRecord,
	summary RSSRefreshSummary,
	now time.Time,
	pollErr error,
) (RSSRefreshSummary, error) {
	errMsg := stripNULBytes(redact.Error(pollErr))
	failures := feed.ConsecutiveFailures + 1
	backoff := computeRSSBackoff(c.effectivePollInterval(feed.PollInterval.Std()), failures)
	state := RSSFeedPollState{
		ID:                  feed.ID,
		ETag:                feed.ETag,
		LastModified:        feed.LastModified,
		Seeded:              feed.Seeded,
		ConsecutiveFailures: failures,
		LastAttemptAt:       now,
		LastSuccessAt:       feed.LastSuccessAt,
		NextPollAt:          now.Add(backoff),
		LastError:           errMsg,
		LastItemCount:       feed.LastItemCount,
		UpdatedAt:           now,
	}
	if updErr := c.store.UpdateRSSFeedPollState(ctx, state); updErr != nil && ctx.Err() == nil {
		c.logger.Warn("rss failed to persist error poll state",
			slog.String("feed_id", feed.ID),
			slog.String("error", redact.Error(updErr)),
		)
	}
	c.pollsErrorTotal.Add(1)
	summary.Error = errMsg
	return summary, nil
}

func (c *RSSController) recordFeedPollNotModified(
	ctx context.Context,
	feed RSSFeedRecord,
	summary RSSRefreshSummary,
	now time.Time,
	fetched rssHTTPFetchResult,
) (RSSRefreshSummary, error) {
	state := RSSFeedPollState{
		ID:                  feed.ID,
		ETag:                fetched.etag,
		LastModified:        fetched.lastModified,
		Seeded:              feed.Seeded,
		ConsecutiveFailures: 0,
		LastAttemptAt:       now,
		LastSuccessAt:       now,
		NextPollAt:          now.Add(c.effectivePollInterval(feed.PollInterval.Std())),
		LastError:           "",
		LastItemCount:       feed.LastItemCount,
		UpdatedAt:           now,
	}
	if err := c.store.UpdateRSSFeedPollState(ctx, state); err != nil {
		return summary, mapRSSStoreErr(err)
	}
	c.pollsNotModifiedTotal.Add(1)
	summary.NotModified = true
	return summary, nil
}

func (c *RSSController) seedFeedItems(
	ctx context.Context,
	feed RSSFeedRecord,
	summary RSSRefreshSummary,
	now time.Time,
	fetched rssHTTPFetchResult,
) (RSSRefreshSummary, error) {
	seenRecords := make([]RSSSeenItemRecord, 0, len(fetched.items))
	for _, item := range fetched.items {
		ep := ParseEpisode(item.Title)
		seenRecords = append(seenRecords, buildRSSSeenItemRecord(feed.ID, item, ep.PrimaryKey(), RSSItemStatusSeeded, "", 0, "", now))
	}
	if len(seenRecords) > 0 {
		if _, err := c.store.InsertRSSSeenItems(ctx, seenRecords); err != nil {
			return summary, mapRSSStoreErr(err)
		}
	}
	state := RSSFeedPollState{
		ID:                  feed.ID,
		ETag:                fetched.etag,
		LastModified:        fetched.lastModified,
		Seeded:              true,
		ConsecutiveFailures: 0,
		LastAttemptAt:       now,
		LastSuccessAt:       now,
		NextPollAt:          now.Add(c.effectivePollInterval(feed.PollInterval.Std())),
		LastError:           "",
		LastItemCount:       len(fetched.items),
		UpdatedAt:           now,
	}
	if err := c.store.UpdateRSSFeedPollState(ctx, state); err != nil {
		return summary, mapRSSStoreErr(err)
	}
	c.pollsOKTotal.Add(1)
	c.itemsSeededTotal.Add(uint64(len(seenRecords)))
	summary.Seeded = true
	summary.ItemsSeeded = len(seenRecords)
	return summary, nil
}

func (c *RSSController) processFeedItems(
	ctx context.Context,
	feed RSSFeedRecord,
	auth rssFeedAuth,
	summary RSSRefreshSummary,
	now time.Time,
	fetched rssHTTPFetchResult,
) (RSSRefreshSummary, error) {
	compiledRules, err := c.loadCompiledRules(ctx)
	if err != nil {
		return summary, err
	}
	evalState := newRSSEvalState(compiledRules)
	evalOpts := RSSEvalOptions{
		CheckHashDuplicate: func(item RSSFeedItem) (bool, error) {
			return c.store.HasRSSSeenByLinkOrInfoHash(ctx, item.LinkHash, item.InfoHash.String())
		},
		CheckEpisodeDup: func(rule *CompiledRSSRule, ep ParsedEpisode) (bool, error) {
			return c.hasPersistedRuleEpisode(ctx, rule.Rule.ID, ep)
		},
	}

	var seenBatch []RSSSeenItemRecord
	seenItemKeys := make(map[string]struct{}, len(fetched.items))

	for _, item := range fetched.items {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		if _, dupInFeed := seenItemKeys[item.ItemKey]; dupInFeed {
			continue
		}
		seenItemKeys[item.ItemKey] = struct{}{}
		seenBefore, err := c.store.HasRSSSeenByItemKey(ctx, feed.ID, item.ItemKey)
		if err != nil {
			return summary, mapRSSStoreErr(err)
		}
		if seenBefore {
			continue
		}
		if err := c.processSingleFeedItem(
			ctx, feed, auth, item, evalState, evalOpts, now,
			&summary, &seenBatch,
		); err != nil {
			return summary, err
		}
	}
	return c.finalizeFeedPoll(ctx, feed, summary, now, fetched, seenBatch)
}

func (c *RSSController) processSingleFeedItem(
	ctx context.Context,
	feed RSSFeedRecord,
	auth rssFeedAuth,
	item RSSFeedItem,
	evalState *rssEvalState,
	evalOpts RSSEvalOptions,
	now time.Time,
	summary *RSSRefreshSummary,
	seenBatch *[]RSSSeenItemRecord,
) error {
	dec, err := evalState.evaluateItem(item, feed.ID, feed.DefaultCategory, feed.DefaultTags, evalOpts)
	if err != nil {
		return mapRSSStoreErr(err)
	}
	if !dec.Matched {
		c.recordUnmatchedItem(feed.ID, item, dec, now, summary, seenBatch)
		return nil
	}
	enqRes, err := c.enqueueMatchedItem(ctx, feed.URL, auth, item, dec, evalState)
	if err != nil {
		return err
	}
	return c.applyEnqueueResult(ctx, feed.ID, item, dec, enqRes, evalState, now, summary, seenBatch)
}

func (c *RSSController) recordUnmatchedItem(
	feedID string,
	item RSSFeedItem,
	dec RSSEvalDecision,
	now time.Time,
	summary *RSSRefreshSummary,
	seenBatch *[]RSSSeenItemRecord,
) {
	if dec.QuotaExceeded && dec.DedupStatus == "" {
		return
	}
	ruleID := ""
	if dec.MatchedRule != nil {
		ruleID = dec.MatchedRule.Rule.ID
	}
	status := RSSItemStatusFiltered
	switch dec.DedupStatus {
	case RSSItemStatusDuplicate.String():
		status = RSSItemStatusDuplicate
		summary.ItemsDuplicate++
		c.itemsDuplicateTotal.Add(1)
	case RSSItemStatusEpisodeDup.String():
		status = RSSItemStatusEpisodeDup
		summary.ItemsEpisodeDup++
		c.itemsEpisodeDupTotal.Add(1)
	default:
		summary.ItemsFiltered++
		c.itemsFilteredTotal.Add(1)
	}
	*seenBatch = append(*seenBatch, buildRSSSeenItemRecord(feedID, item, dec.Episode.PrimaryKey(), status, ruleID, 0, "", now))
}

func (c *RSSController) enqueueMatchedItem(
	ctx context.Context,
	feedURL string,
	auth rssFeedAuth,
	item RSSFeedItem,
	dec RSSEvalDecision,
	evalState *rssEvalState,
) (rssEnqueueResult, error) {
	if item.DownloadURL == "" {
		return rssEnqueueResult{status: RSSItemStatusError, errorMessage: "item has no downloadable URL"}, nil
	}
	catOpt, err := parseOptionalRSSCategory(dec.Category)
	if err != nil {
		return rssEnqueueResult{status: RSSItemStatusError, errorMessage: redact.Error(err)}, nil
	}
	tags, _, err := normalizeRSSTags(dec.Tags)
	if err != nil {
		return rssEnqueueResult{status: RSSItemStatusError, errorMessage: redact.Error(err)}, nil
	}
	rule := dec.MatchedRule.Rule
	if isMagnetURI(item.DownloadURL) {
		return c.enqueueRSSURI(ctx, item, rule, catOpt, tags, item.InfoHash)
	}
	if item.IsTorrentHint {
		return c.enqueueRSSTorrent(ctx, feedURL, auth, item, rule, catOpt, tags, evalState)
	}
	var zeroHash task.InfoHash
	return c.enqueueRSSURI(ctx, item, rule, catOpt, tags, zeroHash)
}

func (c *RSSController) enqueueRSSTorrent(
	ctx context.Context,
	feedURL string,
	auth rssFeedAuth,
	item RSSFeedItem,
	rule RSSRule,
	catOpt algebraic.Option[task.CategoryName],
	tags []task.TagName,
	evalState *rssEvalState,
) (rssEnqueueResult, error) {
	cookie := torrentCookieForSameOrigin(feedURL, item.DownloadURL, auth)
	blob, err := c.http.FetchTorrentMeta(ctx, item.DownloadURL, cookie, task.MaxTorrentMetaBytes, c.fetchTimeout)
	if err != nil {
		if isContextAbort(ctx.Err(), err) {
			return rssEnqueueResult{}, err
		}
		return rssEnqueueResult{status: RSSItemStatusError, errorMessage: redact.Error(err)}, nil
	}
	meta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		return rssEnqueueResult{status: RSSItemStatusError, errorMessage: redact.Error(err)}, nil
	}
	ihStr := meta.InfoHash.String()
	if evalState.hasBatchHash(ihStr, "") {
		return rssEnqueueResult{status: RSSItemStatusDuplicate, infoHash: ihStr}, nil
	}
	dup, err := c.store.HasRSSSeenByLinkOrInfoHash(ctx, "", ihStr)
	if err != nil {
		return rssEnqueueResult{}, mapRSSStoreErr(err)
	}
	if dup {
		return rssEnqueueResult{status: RSSItemStatusDuplicate, infoHash: ihStr}, nil
	}
	if ensureRes, aborted, err := c.maybeEnsureRSSCategory(ctx, catOpt, rule.AutoCreateCategory); aborted {
		return rssEnqueueResult{}, err
	} else if ensureRes.status == RSSItemStatusError {
		ensureRes.infoHash = ihStr
		return ensureRes, nil
	}
	taskID, err := c.enqueuer.AddTorrent(ctx, EnqueueTorrentRequest{
		MetaBlob: blob,
		Category: catOpt,
		Tags:     tags,
		SaveDir:  rule.SaveDir,
		Paused:   rule.Paused,
	})
	return classifyRSSEnqueueCall(ctx, taskID, ihStr, err)
}

func (c *RSSController) enqueueRSSURI(
	ctx context.Context,
	item RSSFeedItem,
	rule RSSRule,
	catOpt algebraic.Option[task.CategoryName],
	tags []task.TagName,
	ih task.InfoHash,
) (rssEnqueueResult, error) {
	if ensureRes, aborted, err := c.maybeEnsureRSSCategory(ctx, catOpt, rule.AutoCreateCategory); aborted {
		return rssEnqueueResult{}, err
	} else if ensureRes.status == RSSItemStatusError {
		ensureRes.infoHash = ih.String()
		return ensureRes, nil
	}
	req := EnqueueURIRequest{
		URIs:     []string{item.DownloadURL},
		Category: catOpt,
		Tags:     tags,
		SaveDir:  rule.SaveDir,
		Paused:   rule.Paused,
		Name:     item.Title,
	}
	if ih.IsValid() {
		req.InfoHash = algebraic.Some(ih)
	}
	taskID, err := c.enqueuer.AddURI(ctx, req)
	return classifyRSSEnqueueCall(ctx, taskID, ih.String(), err)
}

func (c *RSSController) maybeEnsureRSSCategory(
	ctx context.Context,
	catOpt algebraic.Option[task.CategoryName],
	autoCreate bool,
) (rssEnqueueResult, bool, error) {
	cat, hasCat := catOpt.Get()
	if !hasCat || !autoCreate {
		return rssEnqueueResult{}, false, nil
	}
	if err := c.enqueuer.EnsureCategory(ctx, cat); err != nil {
		if isContextAbort(ctx.Err(), err) {
			return rssEnqueueResult{}, true, err
		}
		return rssEnqueueResult{status: RSSItemStatusError, errorMessage: redact.Error(err)}, false, nil
	}
	return rssEnqueueResult{}, false, nil
}

func classifyRSSEnqueueCall(ctx context.Context, taskID task.TaskID, ihStr string, err error) (rssEnqueueResult, error) {
	if err == nil {
		if !taskID.IsValid() {
			return rssEnqueueResult{status: RSSItemStatusError, infoHash: ihStr, errorMessage: "enqueuer returned invalid task id"}, nil
		}
		return rssEnqueueResult{status: RSSItemStatusEnqueued, taskID: taskID, infoHash: ihStr}, nil
	}
	if errors.Is(err, ErrDuplicateTask) || errors.Is(err, ports.ErrDuplicateTask) {
		return rssEnqueueResult{status: RSSItemStatusDuplicate, infoHash: ihStr}, nil
	}
	if isContextAbort(ctx.Err(), err) {
		return rssEnqueueResult{}, err
	}
	return rssEnqueueResult{status: RSSItemStatusError, infoHash: ihStr, errorMessage: redact.Error(err)}, nil
}

func (c *RSSController) applyEnqueueResult(
	ctx context.Context,
	feedID string,
	item RSSFeedItem,
	dec RSSEvalDecision,
	res rssEnqueueResult,
	evalState *rssEvalState,
	now time.Time,
	summary *RSSRefreshSummary,
	seenBatch *[]RSSSeenItemRecord,
) error {
	rule := dec.MatchedRule.Rule
	itemCopy := item
	if res.infoHash != "" {
		if parsed, err := task.ParseInfoHash(res.infoHash); err == nil {
			itemCopy.InfoHash = parsed
		}
	}
	rec := buildRSSSeenItemRecord(feedID, itemCopy, dec.Episode.PrimaryKey(), res.status, rule.ID, res.taskID, res.errorMessage, now)

	switch res.status {
	case RSSItemStatusEnqueued:
		evalState.commitEnqueued(dec.MatchedRule, dec.Episode, rec.InfoHash, rec.LinkHash)
		summary.ItemsEnqueued++
		summary.TaskIDs = append(summary.TaskIDs, res.taskID)
		c.itemsEnqueuedTotal.Add(1)
		return c.persistEnqueuedItem(ctx, rule, item, dec.Episode, rec, now)
	case RSSItemStatusDuplicate:
		evalState.recordBatchHashes(rec.InfoHash, rec.LinkHash)
		*seenBatch = append(*seenBatch, rec)
		summary.ItemsDuplicate++
		c.itemsDuplicateTotal.Add(1)
	case RSSItemStatusError, RSSItemStatusInvalid, RSSItemStatusSeeded, RSSItemStatusEpisodeDup, RSSItemStatusFiltered:
		*seenBatch = append(*seenBatch, rec)
		summary.ItemsError++
		c.itemsErrorTotal.Add(1)
	default:
		*seenBatch = append(*seenBatch, rec)
		summary.ItemsError++
		c.itemsErrorTotal.Add(1)
	}
	return nil
}

func (c *RSSController) persistEnqueuedItem(
	ctx context.Context,
	rule RSSRule,
	item RSSFeedItem,
	ep ParsedEpisode,
	rec RSSSeenItemRecord,
	now time.Time,
) error {
	if _, err := c.store.InsertRSSSeenItems(ctx, []RSSSeenItemRecord{rec}); err != nil {
		return mapRSSStoreErr(err)
	}
	if rule.SmartEpisode && ep.HasEpisode() {
		epRecs := make([]RSSRuleEpisodeRecord, 0, len(ep.Keys))
		for _, epKey := range ep.Keys {
			epRecs = append(epRecs, RSSRuleEpisodeRecord{
				RuleID:     rule.ID,
				EpisodeKey: epKey,
				Title:      stripNULBytes(item.Title),
				TaskID:     rec.TaskID,
				InfoHash:   rec.InfoHash,
				CreatedAt:  now,
			})
		}
		if _, err := c.store.RecordRSSRuleEpisodes(ctx, epRecs); err != nil {
			return mapRSSStoreErr(err)
		}
	}
	if err := c.store.IncrementRSSRuleMatched(ctx, rule.ID, 1, now); err != nil && ctx.Err() == nil {
		c.logger.Warn("rss failed to increment rule matched count",
			slog.String("rule_id", rule.ID),
			slog.String("error", redact.Error(err)),
		)
	}
	return nil
}

func (c *RSSController) finalizeFeedPoll(
	ctx context.Context,
	feed RSSFeedRecord,
	summary RSSRefreshSummary,
	now time.Time,
	fetched rssHTTPFetchResult,
	seenBatch []RSSSeenItemRecord,
) (RSSRefreshSummary, error) {
	if len(seenBatch) > 0 {
		if _, err := c.store.InsertRSSSeenItems(ctx, seenBatch); err != nil {
			return summary, mapRSSStoreErr(err)
		}
	}
	state := RSSFeedPollState{
		ID:                  feed.ID,
		ETag:                fetched.etag,
		LastModified:        fetched.lastModified,
		Seeded:              true,
		ConsecutiveFailures: 0,
		LastAttemptAt:       now,
		LastSuccessAt:       now,
		NextPollAt:          now.Add(c.effectivePollInterval(feed.PollInterval.Std())),
		LastError:           "",
		LastItemCount:       len(fetched.items),
		UpdatedAt:           now,
	}
	if err := c.store.UpdateRSSFeedPollState(ctx, state); err != nil {
		return summary, mapRSSStoreErr(err)
	}
	c.pollsOKTotal.Add(1)
	return summary, nil
}

func (c *RSSController) effectivePollInterval(configured time.Duration) time.Duration {
	if configured <= 0 {
		return c.defaultInterval
	}
	if configured < c.minInterval {
		return c.minInterval
	}
	return configured
}

func computeRSSBackoff(interval time.Duration, failures int) time.Duration {
	if failures <= 1 {
		return interval
	}
	capDur := max(MaxRSSBackoff, interval)
	delay := interval
	for range failures - 1 {
		if delay >= capDur/2 {
			return capDur
		}
		delay *= 2
	}
	if delay > capDur {
		return capDur
	}
	return delay
}

func (c *RSSController) loadCompiledRules(ctx context.Context) ([]*CompiledRSSRule, error) {
	rules, err := c.store.ListRSSRules(ctx)
	if err != nil {
		return nil, mapRSSStoreErr(err)
	}
	c.updateRulesActiveCount(rules)
	compiled := make([]*CompiledRSSRule, 0, len(rules))
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		cr, compErr := CompileRSSRule(r)
		if compErr != nil {
			c.logger.Warn("rss skipped invalid stored rule",
				slog.String("rule_id", r.ID),
				slog.String("error", redact.Error(compErr)),
			)
			continue
		}
		compiled = append(compiled, cr)
	}
	SortCompiledRSSRules(compiled)
	return compiled, nil
}

func (c *RSSController) hasPersistedRuleEpisode(ctx context.Context, ruleID string, ep ParsedEpisode) (bool, error) {
	if ruleID == "" || !ep.HasEpisode() {
		return false, nil
	}
	for _, key := range ep.Keys {
		exists, err := c.store.HasRSSRuleEpisode(ctx, ruleID, key)
		if err != nil {
			return false, err
		}
		if exists {
			return true, nil
		}
	}
	return false, nil
}

func buildRSSSeenItemRecord(
	feedID string,
	item RSSFeedItem,
	episodeKey string,
	status RSSItemStatus,
	ruleID string,
	taskID task.TaskID,
	errMsg string,
	seenAt time.Time,
) RSSSeenItemRecord {
	redactedDL := ""
	if item.DownloadURL != "" {
		redactedDL = strings.TrimSpace(stripASCIIControlChars(redact.URL(item.DownloadURL)))
	}
	pubAt := item.PublishedAt
	if !pubAt.IsZero() && pubAt.UTC().UnixMilli() < 0 {
		pubAt = time.Time{}
	}
	if !taskID.IsValid() {
		taskID = 0
	}
	return RSSSeenItemRecord{
		FeedID:              feedID,
		ItemKey:             sanitizeRSSKeyValue(item.ItemKey),
		GUID:                sanitizeRSSKeyValue(item.GUID),
		LinkHash:            strings.TrimSpace(stripASCIIControlChars(item.LinkHash)),
		InfoHash:            strings.TrimSpace(stripASCIIControlChars(item.InfoHash.String())),
		EpisodeKey:          strings.TrimSpace(stripASCIIControlChars(episodeKey)),
		Title:               stripNULBytes(item.Title),
		DownloadURLRedacted: redactedDL,
		SizeBytes:           max(item.SizeBytes, 0),
		PublishedAt:         pubAt,
		Status:              status,
		RuleID:              strings.TrimSpace(stripASCIIControlChars(ruleID)),
		TaskID:              taskID,
		ErrorMessage:        stripNULBytes(redact.Text(errMsg)),
		SeenAt:              seenAt.UTC(),
	}
}
