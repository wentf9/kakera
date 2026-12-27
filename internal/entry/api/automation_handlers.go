package api

import (
	"bytes"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

const (
	defaultAutomationPageLimit = 50
	maxAutomationPageLimit     = 500
	maxAutomationQueryBytes    = 512
)

func (h *Handler) requireAutomationStore() error {
	if h.automationStore == nil {
		return fmt.Errorf("%w: automation store is not configured", ErrNotConfigured)
	}
	return nil
}

func (h *Handler) handleGetWatchStatus(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	status, err := h.automationStore.GetWatchStatus(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeWatchStatusDTO(status))
}

func (h *Handler) handlePostWatchScan(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	var req WatchScanRequest
	if err := h.readOptionalAutomationJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if req.WatchID != "" {
		if err := validateAutomationIdent(req.WatchID, "watch_id"); err != nil {
			writeEngineError(w, err)
			return
		}
	}
	res, err := h.automationStore.ScanWatch(r.Context(), req.WatchID)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeWatchScanResultDTO(res))
}

func (h *Handler) handleListWatchHistory(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	query, err := parseWatchHistoryQuery(r.URL.RawQuery)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	page, err := h.automationStore.ListWatchHistory(r.Context(), query)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeWatchHistoryPageDTO(page, query))
}

func (h *Handler) readRequiredAutomationJSONObject(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return fmt.Errorf("%w: invalid JSON request body", ErrBadRequest)
	}
	body, err := h.readBoundedBody(w, r)
	if err != nil {
		return err
	}
	return decodeStrictAutomationJSONObject(body, dst)
}

func (h *Handler) readOptionalAutomationJSONObject(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	body, err := h.readBoundedBody(w, r)
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	return decodeStrictAutomationJSONObject(body, dst)
}

func decodeStrictAutomationJSONObject(body []byte, dst any) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("%w: invalid JSON request body", ErrBadRequest)
	}
	if err := jsonv2.Unmarshal(trimmed, dst, jsonv2.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("%w: invalid JSON request body", ErrBadRequest)
	}
	return nil
}

func parseAutomationPathID(r *http.Request) (string, error) {
	id := r.PathValue("id")
	if err := validateAutomationIdent(id, "id"); err != nil {
		return "", err
	}
	return id, nil
}

func validateAutomationIdent(raw, field string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasASCIICtrl(raw) {
		return fmt.Errorf("%w: %s must be non-empty, trimmed, and free of control characters", ErrBadRequest, field)
	}
	if strings.ContainsAny(raw, `/\`) || raw == "." || raw == ".." {
		return fmt.Errorf("%w: %s contains invalid path characters", ErrBadRequest, field)
	}
	return nil
}

func validateRequiredTrimmedName(raw, field string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasASCIICtrl(raw) {
		return fmt.Errorf("%w: %s must be non-empty, trimmed, and free of control characters", ErrBadRequest, field)
	}
	return nil
}

func validateOptionalCategoryName(raw, field string) error {
	if raw == "" {
		return nil
	}
	if _, err := task.ParseCategoryName(raw); err != nil {
		return fmt.Errorf("%w: invalid %s: %s", ErrBadRequest, field, redact.Text(err.Error()))
	}
	return nil
}

func validateTagNameSlice(tags []string, field string) error {
	if len(tags) > task.MaxTagsPerTask {
		return fmt.Errorf("%w: %s exceeds maximum of %d tags", ErrBadRequest, field, task.MaxTagsPerTask)
	}
	for i, raw := range tags {
		if _, err := task.ParseTagName(raw); err != nil {
			return fmt.Errorf("%w: invalid %s[%d]: %s", ErrBadRequest, field, i, redact.Text(err.Error()))
		}
	}
	return nil
}

func validateAutomationIdentSlice(ids []string, field string) error {
	for i, id := range ids {
		if err := validateAutomationIdent(id, fmt.Sprintf("%s[%d]", field, i)); err != nil {
			return err
		}
	}
	return nil
}

func parseWatchHistoryQuery(rawQuery string) (WatchHistoryQuery, error) {
	q, err := parseStrictQueryValues(rawQuery, "watch_id", "status", "limit", "offset")
	if err != nil {
		return WatchHistoryQuery{}, err
	}
	limit, offset, err := parseAutomationPagination(q)
	if err != nil {
		return WatchHistoryQuery{}, err
	}
	watchID := q.Get("watch_id")
	if watchID != "" {
		if err := validateAutomationIdent(watchID, "watch_id"); err != nil {
			return WatchHistoryQuery{}, err
		}
	}
	status := q.Get("status")
	if status != "" && !isValidWatchHistoryStatus(status) {
		return WatchHistoryQuery{}, fmt.Errorf("%w: invalid watch history status", ErrBadRequest)
	}
	return WatchHistoryQuery{
		WatchID: watchID,
		Status:  status,
		Limit:   limit,
		Offset:  offset,
	}, nil
}

func parseStrictQueryValues(rawQuery string, allowed ...string) (url.Values, error) {
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, fmt.Errorf("%w: malformed query string", ErrBadRequest)
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		allowedSet[k] = struct{}{}
	}
	for k, vals := range q {
		if _, ok := allowedSet[k]; !ok {
			return nil, fmt.Errorf("%w: unknown query parameter", ErrBadRequest)
		}
		if len(vals) > 1 {
			return nil, fmt.Errorf("%w: query parameter %s must not be repeated", ErrBadRequest, k)
		}
	}
	return q, nil
}

func parseAutomationPagination(q url.Values) (int, int, error) {
	limit := defaultAutomationPageLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := parseStrictIntParam(raw, "limit")
		if err != nil {
			return 0, 0, err
		}
		if n < 1 || n > maxAutomationPageLimit {
			return 0, 0, fmt.Errorf("%w: limit must be between 1 and %d", ErrBadRequest, maxAutomationPageLimit)
		}
		limit = n
	}
	offset := 0
	if raw := q.Get("offset"); raw != "" {
		n, err := parseStrictIntParam(raw, "offset")
		if err != nil {
			return 0, 0, err
		}
		if n < 0 {
			return 0, 0, fmt.Errorf("%w: offset must be non-negative", ErrBadRequest)
		}
		offset = n
	}
	return limit, offset, nil
}

func parseStrictIntParam(raw, name string) (int, error) {
	if strings.TrimSpace(raw) != raw || hasASCIICtrl(raw) {
		return 0, fmt.Errorf("%w: %s must be an integer", ErrBadRequest, name)
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: %s must be an integer", ErrBadRequest, name)
	}
	return n, nil
}

func isValidWatchHistoryStatus(status string) bool {
	switch status {
	case "enqueued", "duplicate", "partial", "error":
		return true
	default:
		return false
	}
}

func sanitizeWatchStatusDTO(in WatchStatusDTO) WatchStatusDTO {
	dirs := make([]WatchDirStatusDTO, len(in.Dirs))
	for i, d := range in.Dirs {
		d.Tags = nonNilStrings(d.Tags)
		d.Patterns = nonNilStrings(d.Patterns)
		d.LastError = redact.Text(d.LastError)
		dirs[i] = d
	}
	in.Dirs = dirs
	return in
}

func sanitizeWatchScanResultDTO(in WatchScanResultDTO) WatchScanResultDTO {
	in.TaskGIDs = nonNilStrings(in.TaskGIDs)
	errs := make([]string, len(in.Errors))
	for i, e := range in.Errors {
		errs[i] = redact.Text(e)
	}
	in.Errors = errs
	return in
}

func sanitizeWatchHistoryPageDTO(in WatchHistoryPageDTO, query WatchHistoryQuery) WatchHistoryPageDTO {
	items := make([]WatchHistoryItemDTO, len(in.Items))
	for i, item := range in.Items {
		item.TaskGIDs = nonNilStrings(item.TaskGIDs)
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

func nonNilStrings(in []string) []string {
	if in == nil {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}
