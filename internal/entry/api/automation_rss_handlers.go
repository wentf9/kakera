package api

import (
	"fmt"
	"net/http"

	"github.com/wentf9/kakera/core/domain/redact"
)

func (h *Handler) handleListRSSFeeds(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	feeds, err := h.automationStore.ListRSSFeeds(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	items := make([]RSSFeedDTO, len(feeds))
	for i, f := range feeds {
		items[i] = sanitizeRSSFeedDTO(f)
	}
	writeJSON(w, http.StatusOK, RSSFeedListResponse{Items: items})
}

func (h *Handler) handleCreateRSSFeed(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	var req CreateRSSFeedRequest
	if err := h.readRequiredAutomationJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if err := validateCreateRSSFeedRequest(&req); err != nil {
		writeEngineError(w, err)
		return
	}
	created, err := h.automationStore.CreateRSSFeed(r.Context(), req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, sanitizeRSSFeedDTO(created))
}

func (h *Handler) handleGetRSSFeed(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	id, err := parseAutomationPathID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	feed, err := h.automationStore.GetRSSFeed(r.Context(), id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeRSSFeedDTO(feed))
}

func (h *Handler) handlePatchRSSFeed(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	id, err := parseAutomationPathID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req PatchRSSFeedRequest
	if err := h.readRequiredAutomationJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if err := validatePatchRSSFeedRequest(&req); err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.automationStore.PatchRSSFeed(r.Context(), id, req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeRSSFeedDTO(updated))
}

func (h *Handler) handleDeleteRSSFeed(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	id, err := parseAutomationPathID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.automationStore.DeleteRSSFeed(r.Context(), id); err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}

func (h *Handler) handleRefreshRSSFeed(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	id, err := parseAutomationPathID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var empty struct{}
	if err := h.readOptionalAutomationJSONObject(w, r, &empty); err != nil {
		writeEngineError(w, err)
		return
	}
	summary, err := h.automationStore.RefreshRSSFeed(r.Context(), id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeRSSRefreshSummaryDTO(summary))
}

func (h *Handler) handleRefreshAllRSSFeeds(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	var empty struct{}
	if err := h.readOptionalAutomationJSONObject(w, r, &empty); err != nil {
		writeEngineError(w, err)
		return
	}
	res, err := h.automationStore.RefreshAllRSSFeeds(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeRSSRefreshAllDTO(res))
}

func (h *Handler) handleListRSSRules(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	rules, err := h.automationStore.ListRSSRules(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	items := make([]RSSRuleDTO, len(rules))
	for i, rule := range rules {
		items[i] = sanitizeRSSRuleDTO(rule)
	}
	writeJSON(w, http.StatusOK, RSSRuleListResponse{Items: items})
}

func (h *Handler) handleCreateRSSRule(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	var req CreateRSSRuleRequest
	if err := h.readRequiredAutomationJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if err := validateCreateRSSRuleRequest(&req, true); err != nil {
		writeEngineError(w, err)
		return
	}
	created, err := h.automationStore.CreateRSSRule(r.Context(), req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, sanitizeRSSRuleDTO(created))
}

func (h *Handler) handleGetRSSRule(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	id, err := parseAutomationPathID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	rule, err := h.automationStore.GetRSSRule(r.Context(), id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeRSSRuleDTO(rule))
}

func (h *Handler) handlePatchRSSRule(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	id, err := parseAutomationPathID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req PatchRSSRuleRequest
	if err := h.readRequiredAutomationJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if err := validatePatchRSSRuleRequest(&req); err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.automationStore.PatchRSSRule(r.Context(), id, req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeRSSRuleDTO(updated))
}

func (h *Handler) handleDeleteRSSRule(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	id, err := parseAutomationPathID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.automationStore.DeleteRSSRule(r.Context(), id); err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}

func (h *Handler) handleTestRSSRule(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	var req TestRSSRuleRequest
	if err := h.readRequiredAutomationJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if err := validateTestRSSRuleRequest(&req); err != nil {
		writeEngineError(w, err)
		return
	}
	res, err := h.automationStore.TestRSSRule(r.Context(), req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeTestRSSRuleResponse(res))
}

func (h *Handler) handleResetRSSRuleEpisodes(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	id, err := parseAutomationPathID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	res, err := h.automationStore.ResetRSSRuleEpisodes(r.Context(), id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if res.RuleID == "" {
		res.RuleID = id
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleListRSSItems(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	query, err := parseRSSItemsQuery(r.URL.RawQuery)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	page, err := h.automationStore.ListRSSItems(r.Context(), query)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeRSSItemsPageDTO(page, query))
}

func parseRSSItemsQuery(rawQuery string) (RSSItemsQuery, error) {
	q, err := parseStrictQueryValues(rawQuery, "feed_id", "rule_id", "status", "q", "limit", "offset")
	if err != nil {
		return RSSItemsQuery{}, err
	}
	limit, offset, err := parseAutomationPagination(q)
	if err != nil {
		return RSSItemsQuery{}, err
	}
	feedID := q.Get("feed_id")
	if feedID != "" {
		if err := validateAutomationIdent(feedID, "feed_id"); err != nil {
			return RSSItemsQuery{}, err
		}
	}
	ruleID := q.Get("rule_id")
	if ruleID != "" {
		if err := validateAutomationIdent(ruleID, "rule_id"); err != nil {
			return RSSItemsQuery{}, err
		}
	}
	status := q.Get("status")
	if status != "" && !isValidRSSItemStatus(status) {
		return RSSItemsQuery{}, fmt.Errorf("%w: invalid rss item status", ErrBadRequest)
	}
	search := q.Get("q")
	if hasASCIICtrl(search) {
		return RSSItemsQuery{}, fmt.Errorf("%w: q contains control characters", ErrBadRequest)
	}
	if len(search) > maxAutomationQueryBytes {
		return RSSItemsQuery{}, fmt.Errorf("%w: q exceeds maximum length", ErrBadRequest)
	}
	return RSSItemsQuery{
		FeedID: feedID,
		RuleID: ruleID,
		Status: status,
		Query:  search,
		Limit:  limit,
		Offset: offset,
	}, nil
}

func isValidRSSItemStatus(status string) bool {
	switch status {
	case "seeded", "enqueued", "duplicate", "episode_dup", "filtered", "error":
		return true
	default:
		return false
	}
}

func sanitizeRSSFeedDTO(in RSSFeedDTO) RSSFeedDTO {
	in.URL = redact.URL(in.URL)
	in.LastError = redact.Text(in.LastError)
	in.DefaultTags = nonNilStrings(in.DefaultTags)
	headers := make(map[string]string, len(in.Headers))
	for k, v := range in.Headers {
		headers[k] = redact.HeaderValue(k, v)
	}
	in.Headers = headers
	return in
}

func sanitizeRSSRefreshSummaryDTO(in RSSRefreshSummaryDTO) RSSRefreshSummaryDTO {
	in.TaskGIDs = nonNilStrings(in.TaskGIDs)
	in.Error = redact.Text(in.Error)
	return in
}

func sanitizeRSSRefreshAllDTO(in RSSRefreshAllDTO) RSSRefreshAllDTO {
	results := make([]RSSRefreshSummaryDTO, len(in.Results))
	for i, r := range in.Results {
		results[i] = sanitizeRSSRefreshSummaryDTO(r)
	}
	in.Results = results
	return in
}

func sanitizeRSSRuleDTO(in RSSRuleDTO) RSSRuleDTO {
	in.FeedIDs = nonNilStrings(in.FeedIDs)
	in.MatchFields = nonNilStrings(in.MatchFields)
	in.Tags = nonNilStrings(in.Tags)
	return in
}

func sanitizeTestRSSRuleResponse(in TestRSSRuleResponse) TestRSSRuleResponse {
	items := make([]TestRSSRuleItemDTO, len(in.Items))
	for i, item := range in.Items {
		if item.DownloadURLRedacted != "" {
			item.DownloadURLRedacted = redact.URL(item.DownloadURLRedacted)
		}
		item.Reason = redact.Text(item.Reason)
		item.EpisodeKeys = nonNilStrings(item.EpisodeKeys)
		item.Tags = nonNilStrings(item.Tags)
		items[i] = item
	}
	in.Items = items
	return in
}

func sanitizeRSSItemsPageDTO(in RSSItemsPageDTO, query RSSItemsQuery) RSSItemsPageDTO {
	items := make([]RSSSeenItemDTO, len(in.Items))
	for i, item := range in.Items {
		item.GUID = redact.Text(item.GUID)
		item.ItemKey = redact.Text(item.ItemKey)
		if item.DownloadURLRedacted != "" {
			item.DownloadURLRedacted = redact.URL(item.DownloadURLRedacted)
		}
		item.ErrorMessage = redact.Text(item.ErrorMessage)
		items[i] = item
	}
	in.Items = items
	if in.Limit <= 0 {
		in.Limit = query.Limit
	}
	if in.Offset == 0 && query.Offset > 0 {
		in.Offset = query.Offset
	}
	return in
}
