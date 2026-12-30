package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
)

const (
	defaultAutomationPageLimit = 50
	maxAutomationPageLimit     = 500
	maxAutomationQueryBytes    = 512
	maxRSSFeedHeaders          = 64
	maxRSSRuleRegexBytes       = 1024
	maxRSSRuleMatchFields      = 16
	maxTestRSSRuleSampleItems  = 2000
)

func (c *APIClient) GetWatchStatus(ctx context.Context) (WatchStatusDTO, error) {
	var out WatchStatusDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/watch/status", nil, nil, &out); err != nil {
		return WatchStatusDTO{}, err
	}
	return c.sanitizeWatchStatus(out), nil
}

func (c *APIClient) ScanWatch(ctx context.Context, watchID string) (WatchScanResultDTO, error) {
	if !c.IsValid() {
		return WatchScanResultDTO{}, ErrInvalidAPIConfig
	}
	var reqBody any
	if watchID != "" {
		if err := validateCLIAutomationIdent(watchID, "watch_id"); err != nil {
			return WatchScanResultDTO{}, err
		}
		reqBody = WatchScanRequest{WatchID: watchID}
	}
	var out WatchScanResultDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/watch/scan", nil, reqBody, &out); err != nil {
		return WatchScanResultDTO{}, err
	}
	return c.sanitizeWatchScanResult(out), nil
}

func (c *APIClient) ListWatchHistory(ctx context.Context, query WatchHistoryQuery) (WatchHistoryPageDTO, error) {
	if !c.IsValid() {
		return WatchHistoryPageDTO{}, ErrInvalidAPIConfig
	}
	q, err := encodeWatchHistoryQuery(query)
	if err != nil {
		return WatchHistoryPageDTO{}, err
	}
	var out WatchHistoryPageDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/watch/history", q, nil, &out); err != nil {
		return WatchHistoryPageDTO{}, err
	}
	return c.sanitizeWatchHistoryPage(out), nil
}

func (c *APIClient) ListRSSFeeds(ctx context.Context) (RSSFeedListResponse, error) {
	var out RSSFeedListResponse
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/rss/feeds", nil, nil, &out); err != nil {
		return RSSFeedListResponse{}, err
	}
	items := make([]RSSFeedDTO, len(out.Items))
	for i, f := range out.Items {
		items[i] = c.sanitizeRSSFeed(f)
	}
	out.Items = items
	return out, nil
}

func (c *APIClient) CreateRSSFeed(ctx context.Context, req CreateRSSFeedRequest) (RSSFeedDTO, error) {
	if !c.IsValid() {
		return RSSFeedDTO{}, ErrInvalidAPIConfig
	}
	if err := validateCLICreateRSSFeedRequest(&req); err != nil {
		return RSSFeedDTO{}, err
	}
	var out RSSFeedDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/rss/feeds", nil, req, &out); err != nil {
		return RSSFeedDTO{}, scrubErrorSecrets(err, req.Cookie, req.Headers)
	}
	return c.sanitizeRSSFeed(out), nil
}

func (c *APIClient) GetRSSFeed(ctx context.Context, id string) (RSSFeedDTO, error) {
	if !c.IsValid() {
		return RSSFeedDTO{}, ErrInvalidAPIConfig
	}
	if err := validateCLIAutomationIdent(id, "id"); err != nil {
		return RSSFeedDTO{}, err
	}
	var out RSSFeedDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/rss/feeds/"+url.PathEscape(id), nil, nil, &out); err != nil {
		return RSSFeedDTO{}, err
	}
	return c.sanitizeRSSFeed(out), nil
}

func (c *APIClient) PatchRSSFeed(ctx context.Context, id string, req PatchRSSFeedRequest) (RSSFeedDTO, error) {
	if !c.IsValid() {
		return RSSFeedDTO{}, ErrInvalidAPIConfig
	}
	if err := validateCLIAutomationIdent(id, "id"); err != nil {
		return RSSFeedDTO{}, err
	}
	if err := validateCLIPatchRSSFeedRequest(&req); err != nil {
		return RSSFeedDTO{}, err
	}
	var out RSSFeedDTO
	if err := c.doJSON(ctx, http.MethodPatch, "/kakera/api/v1/rss/feeds/"+url.PathEscape(id), nil, req, &out); err != nil {
		cookie := ""
		if req.Cookie != nil {
			cookie = *req.Cookie
		}
		var hdrs map[string]string
		if req.Headers != nil {
			hdrs = *req.Headers
		}
		return RSSFeedDTO{}, scrubErrorSecrets(err, cookie, hdrs)
	}
	return c.sanitizeRSSFeed(out), nil
}

func (c *APIClient) DeleteRSSFeed(ctx context.Context, id string) (StatusResponse, error) {
	if !c.IsValid() {
		return StatusResponse{}, ErrInvalidAPIConfig
	}
	if err := validateCLIAutomationIdent(id, "id"); err != nil {
		return StatusResponse{}, err
	}
	return doAPIJSON[StatusResponse](ctx, c, http.MethodDelete, "/kakera/api/v1/rss/feeds/"+url.PathEscape(id), nil)
}

func (c *APIClient) RefreshRSSFeed(ctx context.Context, id string) (RSSRefreshSummaryDTO, error) {
	if !c.IsValid() {
		return RSSRefreshSummaryDTO{}, ErrInvalidAPIConfig
	}
	if err := validateCLIAutomationIdent(id, "id"); err != nil {
		return RSSRefreshSummaryDTO{}, err
	}
	var out RSSRefreshSummaryDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/rss/feeds/"+url.PathEscape(id)+"/refresh", nil, nil, &out); err != nil {
		return RSSRefreshSummaryDTO{}, err
	}
	return c.sanitizeRSSRefreshSummary(out), nil
}

func (c *APIClient) RefreshAllRSSFeeds(ctx context.Context) (RSSRefreshAllDTO, error) {
	var out RSSRefreshAllDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/rss/refresh", nil, nil, &out); err != nil {
		return RSSRefreshAllDTO{}, err
	}
	results := make([]RSSRefreshSummaryDTO, len(out.Results))
	for i, r := range out.Results {
		results[i] = c.sanitizeRSSRefreshSummary(r)
	}
	out.Results = results
	return out, nil
}

func (c *APIClient) ListRSSRules(ctx context.Context) (RSSRuleListResponse, error) {
	var out RSSRuleListResponse
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/rss/rules", nil, nil, &out); err != nil {
		return RSSRuleListResponse{}, err
	}
	items := make([]RSSRuleDTO, len(out.Items))
	for i, rule := range out.Items {
		items[i] = c.sanitizeRSSRule(rule)
	}
	out.Items = items
	return out, nil
}

func (c *APIClient) CreateRSSRule(ctx context.Context, req CreateRSSRuleRequest) (RSSRuleDTO, error) {
	if !c.IsValid() {
		return RSSRuleDTO{}, ErrInvalidAPIConfig
	}
	if err := validateCLICreateRSSRuleRequest(&req, true); err != nil {
		return RSSRuleDTO{}, err
	}
	var out RSSRuleDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/rss/rules", nil, req, &out); err != nil {
		return RSSRuleDTO{}, err
	}
	return c.sanitizeRSSRule(out), nil
}

func (c *APIClient) GetRSSRule(ctx context.Context, id string) (RSSRuleDTO, error) {
	if !c.IsValid() {
		return RSSRuleDTO{}, ErrInvalidAPIConfig
	}
	if err := validateCLIAutomationIdent(id, "id"); err != nil {
		return RSSRuleDTO{}, err
	}
	var out RSSRuleDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/rss/rules/"+url.PathEscape(id), nil, nil, &out); err != nil {
		return RSSRuleDTO{}, err
	}
	return c.sanitizeRSSRule(out), nil
}

func (c *APIClient) PatchRSSRule(ctx context.Context, id string, req PatchRSSRuleRequest) (RSSRuleDTO, error) {
	if !c.IsValid() {
		return RSSRuleDTO{}, ErrInvalidAPIConfig
	}
	if err := validateCLIAutomationIdent(id, "id"); err != nil {
		return RSSRuleDTO{}, err
	}
	if err := validateCLIPatchRSSRuleRequest(&req); err != nil {
		return RSSRuleDTO{}, err
	}
	var out RSSRuleDTO
	if err := c.doJSON(ctx, http.MethodPatch, "/kakera/api/v1/rss/rules/"+url.PathEscape(id), nil, req, &out); err != nil {
		return RSSRuleDTO{}, err
	}
	return c.sanitizeRSSRule(out), nil
}

func (c *APIClient) DeleteRSSRule(ctx context.Context, id string) (StatusResponse, error) {
	if !c.IsValid() {
		return StatusResponse{}, ErrInvalidAPIConfig
	}
	if err := validateCLIAutomationIdent(id, "id"); err != nil {
		return StatusResponse{}, err
	}
	return doAPIJSON[StatusResponse](ctx, c, http.MethodDelete, "/kakera/api/v1/rss/rules/"+url.PathEscape(id), nil)
}

func (c *APIClient) TestRSSRule(ctx context.Context, req TestRSSRuleRequest) (TestRSSRuleResponse, error) {
	if !c.IsValid() {
		return TestRSSRuleResponse{}, ErrInvalidAPIConfig
	}
	if err := validateCLITestRSSRuleRequest(&req); err != nil {
		return TestRSSRuleResponse{}, err
	}
	var out TestRSSRuleResponse
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/rss/rules/test", nil, req, &out); err != nil {
		return TestRSSRuleResponse{}, err
	}
	return c.sanitizeTestRSSRuleResponse(out), nil
}

func (c *APIClient) ResetRSSRuleEpisodes(ctx context.Context, id string) (ResetRSSEpisodesResponse, error) {
	if !c.IsValid() {
		return ResetRSSEpisodesResponse{}, ErrInvalidAPIConfig
	}
	if err := validateCLIAutomationIdent(id, "id"); err != nil {
		return ResetRSSEpisodesResponse{}, err
	}
	return doAPIJSON[ResetRSSEpisodesResponse](ctx, c, http.MethodDelete, "/kakera/api/v1/rss/rules/"+url.PathEscape(id)+"/episodes", nil)
}

func (c *APIClient) ListRSSItems(ctx context.Context, query RSSItemsQuery) (RSSItemsPageDTO, error) {
	if !c.IsValid() {
		return RSSItemsPageDTO{}, ErrInvalidAPIConfig
	}
	q, err := encodeRSSItemsQuery(query)
	if err != nil {
		return RSSItemsPageDTO{}, err
	}
	var out RSSItemsPageDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/rss/items", q, nil, &out); err != nil {
		return RSSItemsPageDTO{}, err
	}
	return c.sanitizeRSSItemsPage(out), nil
}

func encodeWatchHistoryQuery(query WatchHistoryQuery) (url.Values, error) {
	q := url.Values{}
	if query.WatchID != "" {
		if err := validateCLIAutomationIdent(query.WatchID, "watch_id"); err != nil {
			return nil, err
		}
		q.Set("watch_id", query.WatchID)
	}
	if query.Status != "" {
		st, err := validateCLIWatchHistoryStatus(query.Status)
		if err != nil {
			return nil, err
		}
		q.Set("status", st)
	}
	if err := encodeAutomationPaginationQuery(q, query.Limit, query.Offset); err != nil {
		return nil, err
	}
	return q, nil
}

func encodeRSSItemsQuery(query RSSItemsQuery) (url.Values, error) {
	q := url.Values{}
	if query.FeedID != "" {
		if err := validateCLIAutomationIdent(query.FeedID, "feed_id"); err != nil {
			return nil, err
		}
		q.Set("feed_id", query.FeedID)
	}
	if query.RuleID != "" {
		if err := validateCLIAutomationIdent(query.RuleID, "rule_id"); err != nil {
			return nil, err
		}
		q.Set("rule_id", query.RuleID)
	}
	if query.Status != "" {
		st, err := validateCLIRSSItemStatus(query.Status)
		if err != nil {
			return nil, err
		}
		q.Set("status", st)
	}
	if query.Query != "" {
		if hasAutomationASCIICtrl(query.Query) {
			return nil, fmt.Errorf("%w: query contains control characters", ErrInvalidArgs)
		}
		if len(query.Query) > maxAutomationQueryBytes {
			return nil, fmt.Errorf("%w: query exceeds maximum length of %d bytes", ErrInvalidArgs, maxAutomationQueryBytes)
		}
		q.Set("q", query.Query)
	}
	if err := encodeAutomationPaginationQuery(q, query.Limit, query.Offset); err != nil {
		return nil, err
	}
	return q, nil
}

func encodeAutomationPaginationQuery(q url.Values, limit, offset int) error {
	if limit < 0 || limit > maxAutomationPageLimit {
		return fmt.Errorf("%w: limit must be between 1 and %d", ErrInvalidArgs, maxAutomationPageLimit)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if offset < 0 {
		return fmt.Errorf("%w: offset must be non-negative", ErrInvalidArgs)
	}
	if offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	return nil
}

func scrubErrorSecrets(err error, cookie string, headers map[string]string) error {
	if err == nil {
		return nil
	}
	secrets := collectFeedSecretValues(cookie, headers)
	if len(secrets) == 0 {
		return err
	}
	replaceAll := func(s string) string {
		for _, sec := range secrets {
			s = strings.ReplaceAll(s, sec, redact.Placeholder)
		}
		return s
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		copied := *apiErr
		copied.Code = replaceAll(copied.Code)
		copied.Message = replaceAll(copied.Message)
		return &copied
	}
	redacted := replaceAll(err.Error())
	if redacted != err.Error() {
		return fmt.Errorf("%w: %s", ErrAPIRequest, redacted)
	}
	return err
}

func collectFeedSecretValues(cookie string, headers map[string]string) []string {
	var out []string
	appendNonEmpty := func(s string) {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	appendNonEmpty(cookie)
	for k, v := range headers {
		if v == "" || redact.HeaderValue(k, v) == v {
			continue
		}
		appendNonEmpty(v)
		if _, rest, hasSpace := strings.Cut(strings.TrimSpace(v), " "); hasSpace {
			appendNonEmpty(rest)
		}
	}
	return out
}

func (c *APIClient) sanitizeWatchStatus(in WatchStatusDTO) WatchStatusDTO {
	dirs := make([]WatchDirStatusDTO, len(in.Dirs))
	for i, d := range in.Dirs {
		d.Tags = nonNilStringSlice(d.Tags)
		d.Patterns = nonNilStringSlice(d.Patterns)
		d.LastError = c.redactString(d.LastError)
		dirs[i] = d
	}
	in.Dirs = dirs
	return in
}

func (c *APIClient) sanitizeWatchScanResult(in WatchScanResultDTO) WatchScanResultDTO {
	in.TaskIDs = nonNilStringSlice(in.TaskIDs)
	errs := make([]string, len(in.Errors))
	for i, e := range in.Errors {
		errs[i] = c.redactString(e)
	}
	in.Errors = errs
	return in
}

func (c *APIClient) sanitizeWatchHistoryPage(in WatchHistoryPageDTO) WatchHistoryPageDTO {
	items := make([]WatchHistoryItemDTO, len(in.Items))
	for i, item := range in.Items {
		item.TaskIDs = nonNilStringSlice(item.TaskIDs)
		item.ErrorMessage = c.redactString(item.ErrorMessage)
		items[i] = item
	}
	in.Items = items
	return in
}

func (c *APIClient) sanitizeRSSFeed(in RSSFeedDTO) RSSFeedDTO {
	in.URL = c.redactURL(in.URL)
	in.LastError = c.redactString(in.LastError)
	in.DefaultTags = nonNilStringSlice(in.DefaultTags)
	headers := make(map[string]string, len(in.Headers))
	for k, v := range in.Headers {
		headers[k] = c.redactString(redact.HeaderValue(k, v))
	}
	in.Headers = headers
	return in
}

func (c *APIClient) sanitizeRSSRefreshSummary(in RSSRefreshSummaryDTO) RSSRefreshSummaryDTO {
	in.TaskIDs = nonNilStringSlice(in.TaskIDs)
	in.Error = c.redactString(in.Error)
	return in
}

func (c *APIClient) sanitizeRSSRule(in RSSRuleDTO) RSSRuleDTO {
	in.FeedIDs = nonNilStringSlice(in.FeedIDs)
	in.MatchFields = nonNilStringSlice(in.MatchFields)
	in.Tags = nonNilStringSlice(in.Tags)
	return in
}

func (c *APIClient) sanitizeTestRSSRuleResponse(in TestRSSRuleResponse) TestRSSRuleResponse {
	items := make([]TestRSSRuleItemDTO, len(in.Items))
	for i, item := range in.Items {
		if item.DownloadURLRedacted != "" {
			item.DownloadURLRedacted = c.redactURL(item.DownloadURLRedacted)
		}
		item.Reason = c.redactString(item.Reason)
		item.EpisodeKeys = nonNilStringSlice(item.EpisodeKeys)
		item.Tags = nonNilStringSlice(item.Tags)
		items[i] = item
	}
	in.Items = items
	return in
}

func (c *APIClient) sanitizeRSSItemsPage(in RSSItemsPageDTO) RSSItemsPageDTO {
	items := make([]RSSSeenItemDTO, len(in.Items))
	for i, item := range in.Items {
		item.GUID = c.redactString(item.GUID)
		item.ItemKey = c.redactString(item.ItemKey)
		if item.DownloadURLRedacted != "" {
			item.DownloadURLRedacted = c.redactURL(item.DownloadURLRedacted)
		}
		item.ErrorMessage = c.redactString(item.ErrorMessage)
		items[i] = item
	}
	in.Items = items
	return in
}

func nonNilStringSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func (c *APIClient) GetRelocateStatus(ctx context.Context) (RelocateStatusDTO, error) {
	var out RelocateStatusDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/relocate/status", nil, nil, &out); err != nil {
		return RelocateStatusDTO{}, err
	}
	return c.sanitizeRelocateStatus(out), nil
}

func (c *APIClient) ReconcileRelocate(ctx context.Context, req RelocateReconcileRequest) (RelocateReconcileResultDTO, error) {
	if !c.IsValid() {
		return RelocateReconcileResultDTO{}, ErrInvalidAPIConfig
	}
	if err := validateCLIRelocateReconcileRequest(&req); err != nil {
		return RelocateReconcileResultDTO{}, err
	}
	var out RelocateReconcileResultDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/relocate/reconcile", nil, req, &out); err != nil {
		return RelocateReconcileResultDTO{}, err
	}
	return c.sanitizeRelocateReconcileResult(out), nil
}

func (c *APIClient) TestRelocateRule(ctx context.Context, req RelocateTestRequest) (RelocateTestResultDTO, error) {
	if !c.IsValid() {
		return RelocateTestResultDTO{}, ErrInvalidAPIConfig
	}
	if err := validateCLIRelocateTestRequest(&req); err != nil {
		return RelocateTestResultDTO{}, err
	}
	var out RelocateTestResultDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/relocate/test", nil, req, &out); err != nil {
		return RelocateTestResultDTO{}, scrubRelocateRuleErrorSecrets(err, req.Rule)
	}
	return c.sanitizeRelocateTestResult(out), nil
}

func (c *APIClient) ListRelocateHistory(ctx context.Context, query RelocateHistoryQuery) (RelocateHistoryPageDTO, error) {
	if !c.IsValid() {
		return RelocateHistoryPageDTO{}, ErrInvalidAPIConfig
	}
	q, err := encodeRelocateHistoryQuery(query)
	if err != nil {
		return RelocateHistoryPageDTO{}, err
	}
	var out RelocateHistoryPageDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/relocate/history", q, nil, &out); err != nil {
		return RelocateHistoryPageDTO{}, err
	}
	return c.sanitizeRelocateHistoryPage(out), nil
}

func encodeRelocateHistoryQuery(query RelocateHistoryQuery) (url.Values, error) {
	q := url.Values{}
	if query.RuleID != "" {
		if err := validateCLIAutomationIdent(query.RuleID, "rule_id"); err != nil {
			return nil, err
		}
		q.Set("rule_id", query.RuleID)
	}
	if query.TaskID != "" {
		cleanID, err := parseCLIValidTaskID(query.TaskID)
		if err != nil {
			return nil, err
		}
		q.Set("task_id", cleanID)
	}
	if query.Action != "" {
		act, err := validateCLIRelocateHistoryAction(query.Action)
		if err != nil {
			return nil, err
		}
		q.Set("action", act)
	}
	if err := encodeAutomationPaginationQuery(q, query.Limit, query.Offset); err != nil {
		return nil, err
	}
	return q, nil
}

func scrubRelocateRuleErrorSecrets(err error, rule *RelocateRuleConfigDTO) error {
	if err == nil || rule == nil {
		return err
	}
	for i := range rule.Locators {
		if len(rule.Locators[i].Headers) > 0 {
			err = scrubErrorSecrets(err, "", rule.Locators[i].Headers)
		}
	}
	return err
}

func (c *APIClient) sanitizeRelocateStatus(in RelocateStatusDTO) RelocateStatusDTO {
	rules := make([]RelocateRuleStatusDTO, len(in.Rules))
	for i, r := range in.Rules {
		r.LastError = c.redactString(r.LastError)
		rules[i] = r
	}
	in.Rules = rules
	return in
}

func (c *APIClient) sanitizeRelocateReconcileResult(in RelocateReconcileResultDTO) RelocateReconcileResultDTO {
	items := make([]RelocateReconcileItemDTO, len(in.Items))
	for i, it := range in.Items {
		it.TaskName = c.redactString(it.TaskName)
		it.FromDir = c.redactString(it.FromDir)
		it.ToDir = c.redactString(it.ToDir)
		it.Detail = c.redactString(it.Detail)
		items[i] = it
	}
	in.Items = items
	return in
}

func (c *APIClient) sanitizeRelocateTestResult(in RelocateTestResultDTO) RelocateTestResultDTO {
	preflight := make([]RelocateTestPreflightWarningDTO, len(in.PreflightWarnings))
	for i, w := range in.PreflightWarnings {
		w.Code = c.redactString(w.Code)
		w.Detail = c.redactString(w.Detail)
		preflight[i] = w
	}
	in.PreflightWarnings = preflight
	tasks := make([]RelocateTestTaskTraceDTO, len(in.Tasks))
	for i, tr := range in.Tasks {
		tr.TaskName = c.redactString(tr.TaskName)
		tr.FromDir = c.redactString(tr.FromDir)
		tr.MatchReason = c.redactString(tr.MatchReason)
		tr.SelectedDir = c.redactString(tr.SelectedDir)
		tr.Detail = c.redactString(tr.Detail)
		tr.MissingFiles = c.redactStringSlice(tr.MissingFiles)
		locs := make([]RelocateTestLocatorTraceDTO, len(tr.Locators))
		for j, loc := range tr.Locators {
			loc.Extracted = c.redactStringSlice(loc.Extracted)
			loc.Mapped = c.redactStringSlice(loc.Mapped)
			loc.Warnings = c.redactStringSlice(loc.Warnings)
			loc.Error = c.redactString(loc.Error)
			cands := make([]RelocateTestCandidateTraceDTO, len(loc.Candidates))
			for k, cand := range loc.Candidates {
				cand.Dir = c.redactString(cand.Dir)
				cand.Detail = c.redactString(cand.Detail)
				cands[k] = cand
			}
			loc.Candidates = cands
			locs[j] = loc
		}
		tr.Locators = locs
		tasks[i] = tr
	}
	in.Tasks = tasks
	return in
}

func (c *APIClient) sanitizeRelocateHistoryPage(in RelocateHistoryPageDTO) RelocateHistoryPageDTO {
	items := make([]RelocateHistoryItemDTO, len(in.Items))
	for i, item := range in.Items {
		item.TaskName = c.redactString(item.TaskName)
		item.FromDir = c.redactString(item.FromDir)
		item.ToDir = c.redactString(item.ToDir)
		item.Detail = c.redactString(item.Detail)
		items[i] = item
	}
	in.Items = items
	return in
}

func (c *APIClient) redactStringSlice(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = c.redactString(s)
	}
	return out
}
