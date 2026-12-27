package automation

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
)

const rssGeneratedIDBytes = 12

// ListFeeds returns all configured RSS feeds with URLs, headers, and errors strictly redacted.
func (c *RSSController) ListFeeds(ctx context.Context) ([]RSSFeed, error) {
	if err := c.checkReady(ctx); err != nil {
		return nil, err
	}
	recs, err := c.store.ListRSSFeeds(ctx)
	if err != nil {
		return nil, mapRSSStoreErr(err)
	}
	c.updateFeedsActiveCount(recs)
	out := make([]RSSFeed, len(recs))
	for i, rec := range recs {
		out[i] = redactRSSFeedRecord(rec)
	}
	return out, nil
}

// GetFeed returns a single RSS feed with all credentials and URLs redacted.
func (c *RSSController) GetFeed(ctx context.Context, id string) (RSSFeed, error) {
	if err := c.checkReady(ctx); err != nil {
		return RSSFeed{}, err
	}
	if err := validateRSSIdent(id, "feed id"); err != nil {
		return RSSFeed{}, err
	}
	rec, err := c.store.GetRSSFeed(ctx, id)
	if err != nil {
		return RSSFeed{}, mapRSSStoreErr(err)
	}
	return redactRSSFeedRecord(rec), nil
}

// CreateFeed validates input, wraps secrets via secret.Box, persists the feed, and returns its redacted view.
func (c *RSSController) CreateFeed(ctx context.Context, req CreateRSSFeedInput) (RSSFeed, error) {
	if err := c.checkReady(ctx); err != nil {
		return RSSFeed{}, err
	}
	rec, err := c.buildNewFeedRecord(req)
	if err != nil {
		return RSSFeed{}, err
	}
	if err := c.store.CreateRSSFeed(ctx, rec); err != nil {
		return RSSFeed{}, mapRSSStoreErr(err)
	}
	c.syncActiveGauges(ctx)
	c.notifyWakeup()
	return redactRSSFeedRecord(rec), nil
}

// PatchFeed updates a feed partially, preserving Cookie and sensitive headers when omitted
// and clearing them only when ClearCookie or ClearHeaders is explicitly set.
func (c *RSSController) PatchFeed(ctx context.Context, id string, req PatchRSSFeedInput) (RSSFeed, error) {
	if err := c.checkReady(ctx); err != nil {
		return RSSFeed{}, err
	}
	if err := validateRSSIdent(id, "feed id"); err != nil {
		return RSSFeed{}, err
	}
	if err := c.validatePatchFeedInput(req); err != nil {
		return RSSFeed{}, err
	}
	lk := c.feedLock(id)
	if err := lk.Lock(ctx); err != nil {
		return RSSFeed{}, err
	}
	defer lk.Unlock()
	if !c.IsValid() {
		return RSSFeed{}, ErrControllerClosed
	}
	existing, err := c.store.GetRSSFeed(ctx, id)
	if err != nil {
		return RSSFeed{}, mapRSSStoreErr(err)
	}
	updated, urlChanged, err := c.applyFeedPatch(existing, req)
	if err != nil {
		return RSSFeed{}, err
	}
	if err := c.store.UpdateRSSFeed(ctx, updated); err != nil {
		return RSSFeed{}, mapRSSStoreErr(err)
	}
	if urlChanged {
		resetState := RSSFeedPollState{
			ID:                  updated.ID,
			Seeded:              updated.Seeded,
			ConsecutiveFailures: 0,
			LastAttemptAt:       updated.LastAttemptAt,
			LastSuccessAt:       updated.LastSuccessAt,
			NextPollAt:          time.Time{},
			LastError:           "",
			LastItemCount:       updated.LastItemCount,
			UpdatedAt:           updated.UpdatedAt,
		}
		if err := c.store.UpdateRSSFeedPollState(ctx, resetState); err != nil {
			return RSSFeed{}, mapRSSStoreErr(err)
		}
		updated.ETag, updated.LastModified = "", ""
		updated.ConsecutiveFailures = 0
		updated.NextPollAt = time.Time{}
		updated.LastError = ""
	}
	c.syncActiveGauges(ctx)
	c.notifyWakeup()
	return redactRSSFeedRecord(updated), nil
}

// DeleteFeed deletes an RSS feed and wakes the scheduler.
func (c *RSSController) DeleteFeed(ctx context.Context, id string) error {
	if err := c.checkReady(ctx); err != nil {
		return err
	}
	if err := validateRSSIdent(id, "feed id"); err != nil {
		return err
	}
	if err := c.store.DeleteRSSFeed(ctx, id); err != nil {
		return mapRSSStoreErr(err)
	}
	c.deleteFeedLock(id)
	c.syncActiveGauges(ctx)
	c.notifyWakeup()
	return nil
}

// RefreshFeed immediately fetches and processes a single RSS feed (serialized per feed and bounded by semaphore).
func (c *RSSController) RefreshFeed(ctx context.Context, id string) (RSSRefreshSummary, error) {
	if err := c.checkReady(ctx); err != nil {
		return RSSRefreshSummary{}, err
	}
	if err := validateRSSIdent(id, "feed id"); err != nil {
		return RSSRefreshSummary{}, err
	}
	sum, err := c.pollFeedByID(ctx, id)
	if err != nil {
		return sum, err
	}
	c.notifyWakeup()
	return sum, nil
}

// RefreshAll immediately refreshes all currently enabled RSS feeds respecting max_concurrent_fetches.
func (c *RSSController) RefreshAll(ctx context.Context) (RSSRefreshAllSummary, error) {
	if err := c.checkReady(ctx); err != nil {
		return RSSRefreshAllSummary{}, err
	}
	feeds, err := c.store.ListRSSFeeds(ctx)
	if err != nil {
		return RSSRefreshAllSummary{}, mapRSSStoreErr(err)
	}
	c.updateFeedsActiveCount(feeds)
	enabled := make([]RSSFeedRecord, 0, len(feeds))
	for _, f := range feeds {
		if f.Enabled {
			enabled = append(enabled, f)
		}
	}
	results := make([]RSSRefreshSummary, len(enabled))
	runErr := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		for i, feed := range enabled {
			idx, feedID, feedName := i, feed.ID, feed.Name
			if goErr := n.Go(func(wCtx context.Context) error {
				res, pollErr := c.pollFeedByID(wCtx, feedID)
				if pollErr != nil {
					if isContextAbort(wCtx.Err(), pollErr) {
						return pollErr
					}
					res = RSSRefreshSummary{
						FeedID:      feedID,
						FeedName:    feedName,
						Error:       redact.Error(pollErr),
						RefreshedAt: c.clock.Now().UTC(),
					}
				}
				results[idx] = res
				return nil
			}); goErr != nil {
				return goErr
			}
		}
		return nil
	})
	if runErr != nil {
		return RSSRefreshAllSummary{}, runErr
	}
	c.notifyWakeup()
	return aggregateRefreshAll(results, c.clock.Now().UTC()), nil
}

// ListItems lists paginated RSS activity records with sensitive fields redacted.
func (c *RSSController) ListItems(ctx context.Context, filter RSSSeenItemFilter) (RSSSeenItemPage, error) {
	if err := c.checkReady(ctx); err != nil {
		return RSSSeenItemPage{}, err
	}
	if err := validateRSSSeenItemFilter(filter); err != nil {
		return RSSSeenItemPage{}, err
	}
	page, err := c.store.ListRSSSeenItems(ctx, filter)
	if err != nil {
		return RSSSeenItemPage{}, mapRSSStoreErr(err)
	}
	items := make([]RSSSeenItemRecord, len(page.Items))
	for i, item := range page.Items {
		item.GUID = sanitizeRSSKeyValue(item.GUID)
		item.ItemKey = sanitizeRSSKeyValue(item.ItemKey)
		if item.DownloadURLRedacted != "" {
			item.DownloadURLRedacted = redact.URL(item.DownloadURLRedacted)
		}
		item.ErrorMessage = redact.Text(item.ErrorMessage)
		items[i] = item
	}
	return RSSSeenItemPage{Items: items, Total: page.Total}, nil
}

// TestRule executes a side-effect-free Dry-Run evaluation of a saved or draft rule
// against either a live feed (by FeedID) or caller-supplied SampleItems.
func (c *RSSController) TestRule(ctx context.Context, req TestRSSRuleInput) (TestRSSRuleResult, error) {
	if err := c.checkReady(ctx); err != nil {
		return TestRSSRuleResult{}, err
	}
	compiled, ruleID, err := c.resolveTestRuleTarget(ctx, req)
	if err != nil {
		return TestRSSRuleResult{}, err
	}
	items, feedMeta, err := c.resolveTestRuleItems(ctx, req)
	if err != nil {
		return TestRSSRuleResult{}, err
	}
	evalOpts := RSSEvalOptions{
		IncludeDisabled: true,
		IgnoreFeedScope: req.FeedID == "",
		CheckHashDuplicate: func(item RSSFeedItem) (bool, error) {
			return c.store.HasRSSSeenByLinkOrInfoHash(ctx, item.LinkHash, item.InfoHash.String())
		},
		CheckEpisodeDup: func(_ *CompiledRSSRule, ep ParsedEpisode) (bool, error) {
			if ruleID == "" {
				return false, nil
			}
			return c.hasPersistedRuleEpisode(ctx, ruleID, ep)
		},
	}
	if req.FeedID != "" {
		evalOpts.CheckItemSeen = func(item RSSFeedItem) (bool, error) {
			return c.store.HasRSSSeenByItemKey(ctx, req.FeedID, item.ItemKey)
		}
	}
	decisions, err := EvaluateFeedItems([]*CompiledRSSRule{compiled}, items, req.FeedID, feedMeta.DefaultCategory, feedMeta.DefaultTags, evalOpts)
	if err != nil {
		return TestRSSRuleResult{}, mapRSSStoreErr(err)
	}
	return buildTestRSSRuleResult(req.FeedID, ruleID, decisions), nil
}

func (c *RSSController) resolveTestRuleTarget(ctx context.Context, req TestRSSRuleInput) (*CompiledRSSRule, string, error) {
	hasRuleID := req.RuleID != ""
	hasDraft := req.Rule != nil
	if hasRuleID == hasDraft {
		return nil, "", fmt.Errorf("%w: provide exactly one of rule_id or rule", ErrInvalidArgument)
	}
	if hasRuleID {
		if err := validateRSSIdent(req.RuleID, "rule_id"); err != nil {
			return nil, "", err
		}
		rule, err := c.store.GetRSSRule(ctx, req.RuleID)
		if err != nil {
			return nil, "", mapRSSStoreErr(err)
		}
		compiled, err := CompileRSSRule(rule)
		if err != nil {
			return nil, "", err
		}
		return compiled, rule.ID, nil
	}
	draft, err := normalizeDraftRuleInput(*req.Rule, false)
	if err != nil {
		return nil, "", err
	}
	compiled, err := CompileRSSRule(draft)
	if err != nil {
		return nil, "", err
	}
	return compiled, "", nil
}

func (c *RSSController) resolveTestRuleItems(ctx context.Context, req TestRSSRuleInput) ([]RSSFeedItem, RSSFeedRecord, error) {
	hasFeedID := req.FeedID != ""
	hasSamples := len(req.SampleItems) > 0
	if hasFeedID == hasSamples {
		return nil, RSSFeedRecord{}, fmt.Errorf("%w: provide exactly one of feed_id or non-empty sample_items", ErrInvalidArgument)
	}
	if hasFeedID {
		if err := validateRSSIdent(req.FeedID, "feed_id"); err != nil {
			return nil, RSSFeedRecord{}, err
		}
		feed, err := c.store.GetRSSFeed(ctx, req.FeedID)
		if err != nil {
			return nil, RSSFeedRecord{}, mapRSSStoreErr(err)
		}
		if err := c.acquireSem(ctx); err != nil {
			return nil, RSSFeedRecord{}, err
		}
		defer c.releaseSem()
		auth := newRSSFeedAuth(feed.Cookie, feed.Headers)
		fetched, err := c.fetchFeedHTTP(ctx, feed, auth, false)
		if err != nil {
			return nil, RSSFeedRecord{}, err
		}
		return fetched.items, feed, nil
	}
	if len(req.SampleItems) > MaxRSSTestSampleItems {
		return nil, RSSFeedRecord{}, fmt.Errorf("%w: sample_items exceeds maximum of %d", ErrInvalidArgument, MaxRSSTestSampleItems)
	}
	items := make([]RSSFeedItem, 0, len(req.SampleItems))
	for i, s := range req.SampleItems {
		item, err := convertTestSampleItem(i, s)
		if err != nil {
			return nil, RSSFeedRecord{}, err
		}
		items = append(items, item)
	}
	return items, RSSFeedRecord{}, nil
}

func convertTestSampleItem(idx int, s TestRSSRuleSampleItem) (RSSFeedItem, error) {
	if strings.IndexByte(s.Title, 0) >= 0 || strings.IndexByte(s.Description, 0) >= 0 {
		return RSSFeedItem{}, fmt.Errorf("%w: sample_items[%d] contains NUL byte", ErrInvalidArgument, idx)
	}
	if hasASCIIControlChar(s.GUID) || hasASCIIControlChar(s.Link) || hasASCIIControlChar(s.DownloadURL) || hasASCIIControlChar(s.InfoHash) {
		return RSSFeedItem{}, fmt.Errorf("%w: sample_items[%d] contains control characters", ErrInvalidArgument, idx)
	}
	if s.SizeBytes < 0 {
		return RSSFeedItem{}, fmt.Errorf("%w: sample_items[%d].size_bytes must be non-negative", ErrInvalidArgument, idx)
	}
	raw := rawFeedItem{
		guid:        strings.TrimSpace(s.GUID),
		title:       strings.TrimSpace(s.Title),
		description: strings.TrimSpace(s.Description),
		link:        strings.TrimSpace(s.Link),
		categories:  appendCleanedStrings(nil, s.Categories),
		sizeBytes:   s.SizeBytes,
		infoHashRaw: strings.TrimSpace(s.InfoHash),
	}
	if dl := strings.TrimSpace(s.DownloadURL); dl != "" {
		if isMagnetURI(dl) {
			raw.magnetCandidate = dl
		} else {
			raw.enclosures = []rawEnclosure{{url: dl, length: s.SizeBytes}}
		}
	}
	item := normalizeRSSFeedItem(raw)
	if !s.PublishedAt.IsZero() {
		item.PublishedAt = s.PublishedAt.UTC()
	}
	return item, nil
}

func buildTestRSSRuleResult(feedID, ruleID string, decisions []RSSEvalDecision) TestRSSRuleResult {
	res := TestRSSRuleResult{
		FeedID:     feedID,
		RuleID:     ruleID,
		TotalItems: len(decisions),
		Items:      make([]TestRSSRuleItemResult, 0, len(decisions)),
	}
	for _, dec := range decisions {
		if dec.Matched {
			res.MatchedItems++
		}
		matchedRuleID := ""
		if dec.MatchedRule != nil {
			matchedRuleID = dec.MatchedRule.Rule.ID
		}
		dlRedacted := ""
		if dec.Item.DownloadURL != "" {
			dlRedacted = redact.URL(dec.Item.DownloadURL)
		}
		res.Items = append(res.Items, TestRSSRuleItemResult{
			Title:               dec.Item.Title,
			DownloadURLRedacted: dlRedacted,
			SizeBytes:           dec.Item.SizeBytes,
			Matched:             dec.Matched,
			MatchedRuleID:       matchedRuleID,
			Reason:              redact.Text(dec.Reason),
			EpisodeKeys:         slices.Clone(dec.Episode.Keys),
			DedupStatus:         dec.DedupStatus,
			Category:            dec.Category,
			Tags:                slices.Clone(dec.Tags),
		})
	}
	return res
}

func (c *RSSController) buildNewFeedRecord(req CreateRSSFeedInput) (RSSFeedRecord, error) {
	if err := validateRequiredRSSName(req.Name, "name"); err != nil {
		return RSSFeedRecord{}, err
	}
	if err := validateRSSFeedURL(req.URL); err != nil {
		return RSSFeedRecord{}, err
	}
	if err := c.validateFeedPollInterval(req.PollInterval); err != nil {
		return RSSFeedRecord{}, err
	}
	if hasASCIIControlChar(req.Cookie) {
		return RSSFeedRecord{}, fmt.Errorf("%w: cookie contains control characters", ErrInvalidArgument)
	}
	if err := validateRSSFeedHeaderMap(req.Headers); err != nil {
		return RSSFeedRecord{}, err
	}
	if hasASCIIControlChar(req.UserAgent) {
		return RSSFeedRecord{}, fmt.Errorf("%w: user_agent contains control characters", ErrInvalidArgument)
	}
	if _, err := parseOptionalRSSCategory(req.DefaultCategory); err != nil {
		return RSSFeedRecord{}, err
	}
	_, normTags, err := normalizeRSSTags(req.DefaultTags)
	if err != nil {
		return RSSFeedRecord{}, err
	}
	id, err := c.generateID("rssf_")
	if err != nil {
		return RSSFeedRecord{}, err
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	auth := newRSSFeedAuth(req.Cookie, req.Headers)
	cookiePlain, headersPlain := auth.toStoreStrings()
	now := c.clock.Now().UTC()
	return RSSFeedRecord{
		ID:              id,
		Name:            req.Name,
		URL:             req.URL,
		Enabled:         enabled,
		PollInterval:    req.PollInterval,
		Cookie:          cookiePlain,
		Headers:         headersPlain,
		UserAgent:       req.UserAgent,
		Backfill:        req.Backfill,
		DefaultCategory: req.DefaultCategory,
		DefaultTags:     normTags,
		CreatedAt:       now,
		UpdatedAt:       now,
	}, nil
}

func (c *RSSController) validatePatchFeedInput(req PatchRSSFeedInput) error {
	if !hasPatchRSSFeedInput(req) {
		return fmt.Errorf("%w: at least one patch field must be provided", ErrInvalidArgument)
	}
	if req.ClearCookie && req.Cookie != nil {
		return fmt.Errorf("%w: cookie and clear_cookie are mutually exclusive", ErrInvalidArgument)
	}
	if req.ClearHeaders && req.Headers != nil {
		return fmt.Errorf("%w: headers and clear_headers are mutually exclusive", ErrInvalidArgument)
	}
	if req.Name != nil {
		if err := validateRequiredRSSName(*req.Name, "name"); err != nil {
			return err
		}
	}
	if req.URL != nil {
		if err := validateRSSFeedURL(*req.URL); err != nil {
			return err
		}
	}
	if req.PollInterval != nil {
		if err := c.validateFeedPollInterval(*req.PollInterval); err != nil {
			return err
		}
	}
	return validatePatchFeedSecretFields(req)
}

func validatePatchFeedSecretFields(req PatchRSSFeedInput) error {
	if req.Cookie != nil {
		if strings.TrimSpace(*req.Cookie) == "" {
			return fmt.Errorf("%w: cookie must not be empty; use clear_cookie to clear", ErrInvalidArgument)
		}
		if hasASCIIControlChar(*req.Cookie) {
			return fmt.Errorf("%w: cookie contains control characters", ErrInvalidArgument)
		}
	}
	if req.Headers != nil {
		if err := validateRSSFeedHeaderMap(*req.Headers); err != nil {
			return err
		}
	}
	if req.UserAgent != nil && hasASCIIControlChar(*req.UserAgent) {
		return fmt.Errorf("%w: user_agent contains control characters", ErrInvalidArgument)
	}
	if req.DefaultCategory != nil {
		if _, err := parseOptionalRSSCategory(*req.DefaultCategory); err != nil {
			return err
		}
	}
	if req.DefaultTags != nil {
		if _, _, err := normalizeRSSTags(*req.DefaultTags); err != nil {
			return err
		}
	}
	return nil
}

func (c *RSSController) applyFeedPatch(existing RSSFeedRecord, req PatchRSSFeedInput) (RSSFeedRecord, bool, error) {
	updated := existing
	urlChanged := false
	if req.Name != nil {
		updated.Name = *req.Name
	}
	if req.URL != nil {
		urlChanged = *req.URL != existing.URL
		updated.URL = *req.URL
	}
	if req.Enabled != nil {
		updated.Enabled = *req.Enabled
	}
	if req.PollInterval != nil {
		updated.PollInterval = *req.PollInterval
	}
	if req.UserAgent != nil {
		updated.UserAgent = *req.UserAgent
	}
	if req.Backfill != nil {
		updated.Backfill = *req.Backfill
	}
	if req.DefaultCategory != nil {
		updated.DefaultCategory = *req.DefaultCategory
	}
	if req.DefaultTags != nil {
		_, normTags, err := normalizeRSSTags(*req.DefaultTags)
		if err != nil {
			return RSSFeedRecord{}, false, err
		}
		updated.DefaultTags = normTags
	}
	auth := newRSSFeedAuth(existing.Cookie, existing.Headers)
	patchedAuth := auth.applyPatch(req.Cookie, req.ClearCookie, req.Headers, req.ClearHeaders)
	updated.Cookie, updated.Headers = patchedAuth.toStoreStrings()
	updated.UpdatedAt = c.clock.Now().UTC()
	return updated, urlChanged, nil
}

func (c *RSSController) validateFeedPollInterval(d algebraic.Duration) error {
	if d.IsNegative() {
		return fmt.Errorf("%w: poll_interval must be non-negative", ErrInvalidArgument)
	}
	if d.IsPositive() && d.Std() < c.minInterval {
		return fmt.Errorf("%w: poll_interval %s must be >= min_interval %s", ErrInvalidArgument, d, c.minInterval)
	}
	return nil
}

func (c *RSSController) generateID(prefix string) (string, error) {
	var raw [rssGeneratedIDBytes]byte
	if _, err := io.ReadFull(c.entropy, raw[:]); err != nil {
		return "", fmt.Errorf("generate id: %w", err)
	}
	return prefix + hex.EncodeToString(raw[:]), nil
}

func redactRSSFeedRecord(rec RSSFeedRecord) RSSFeed {
	auth := newRSSFeedAuth(rec.Cookie, rec.Headers)
	return RSSFeed{
		ID:                  rec.ID,
		Name:                rec.Name,
		URL:                 redact.URL(rec.URL),
		Enabled:             rec.Enabled,
		PollInterval:        rec.PollInterval,
		HasCookie:           auth.hasCookie(),
		Headers:             auth.redactedHeaders(),
		UserAgent:           rec.UserAgent,
		Backfill:            rec.Backfill,
		DefaultCategory:     rec.DefaultCategory,
		DefaultTags:         slices.Clone(rec.DefaultTags),
		ETag:                rec.ETag,
		LastModified:        rec.LastModified,
		Seeded:              rec.Seeded,
		ConsecutiveFailures: rec.ConsecutiveFailures,
		LastAttemptAt:       rec.LastAttemptAt,
		LastSuccessAt:       rec.LastSuccessAt,
		NextPollAt:          rec.NextPollAt,
		LastError:           redact.Text(rec.LastError),
		LastItemCount:       rec.LastItemCount,
		CreatedAt:           rec.CreatedAt,
		UpdatedAt:           rec.UpdatedAt,
	}
}

func aggregateRefreshAll(results []RSSRefreshSummary, now time.Time) RSSRefreshAllSummary {
	out := RSSRefreshAllSummary{FeedsTotal: len(results), Results: results, RefreshedAt: now}
	for _, r := range results {
		out.ItemsEnqueued += r.ItemsEnqueued
		switch {
		case r.Error != "":
			out.FeedsError++
		case r.NotModified:
			out.FeedsNotModified++
		default:
			out.FeedsOK++
		}
	}
	return out
}

func hasPatchRSSFeedInput(req PatchRSSFeedInput) bool {
	return req.Name != nil || req.URL != nil || req.Enabled != nil || req.PollInterval != nil ||
		req.Cookie != nil || req.ClearCookie || req.Headers != nil || req.ClearHeaders ||
		req.UserAgent != nil || req.Backfill != nil || req.DefaultCategory != nil || req.DefaultTags != nil
}

func validateRSSFeedURL(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasASCIIControlChar(raw) {
		return fmt.Errorf("%w: feed url must be non-empty, trimmed, and free of control characters", ErrInvalidArgument)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: invalid feed url", ErrInvalidArgument)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: feed url scheme must be http or https", ErrInvalidArgument)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("%w: feed url must include a host", ErrInvalidArgument)
	}
	return nil
}
