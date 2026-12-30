package api

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

const maxRelocateAPIHints = 64

func (h *Handler) handleGetRelocateStatus(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	status, err := h.automationStore.GetRelocateStatus(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeRelocateStatusDTO(status))
}

func (h *Handler) handlePostRelocateReconcile(w http.ResponseWriter, r *http.Request, callerAuthenticated bool) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	var req RelocateReconcileRequest
	if err := h.readOptionalAutomationJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if len(req.Hints) > 0 && !callerAuthenticated {
		writeEngineError(w, fmt.Errorf("%w: relocate hints require authenticated caller", ErrForbidden))
		return
	}
	if err := validateRelocateReconcileRequest(req); err != nil {
		writeEngineError(w, err)
		return
	}
	res, err := h.automationStore.ReconcileRelocate(r.Context(), req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeRelocateReconcileResultDTO(res))
}

func (h *Handler) handlePostRelocateTest(w http.ResponseWriter, r *http.Request, callerAuthenticated bool) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	if !callerAuthenticated {
		writeEngineError(w, fmt.Errorf("%w: relocate rule testing requires authenticated caller", ErrForbidden))
		return
	}
	var req RelocateTestRequest
	if err := h.readRequiredAutomationJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if err := validateRelocateTestRequest(req); err != nil {
		writeEngineError(w, err)
		return
	}
	res, err := h.automationStore.TestRelocateRule(r.Context(), req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeRelocateTestResultDTO(res))
}

func (h *Handler) handleListRelocateHistory(w http.ResponseWriter, r *http.Request) {
	if err := h.requireAutomationStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	query, err := parseRelocateHistoryQuery(r.URL.RawQuery)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	page, err := h.automationStore.ListRelocateHistory(r.Context(), query)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeRelocateHistoryPageDTO(page, query))
}

func validateRelocateReconcileRequest(req RelocateReconcileRequest) error {
	if req.RuleID != "" {
		if err := validateAutomationIdent(req.RuleID, "rule_id"); err != nil {
			return err
		}
	}
	if err := validateOptionalTaskIDParam(req.TaskID, "task_id"); err != nil {
		return err
	}
	return validateRelocateHints(req.Hints)
}

func validateRelocateTestRequest(req RelocateTestRequest) error {
	hasRuleID := req.RuleID != ""
	hasRule := req.Rule != nil
	if hasRuleID == hasRule {
		return fmt.Errorf("%w: specify exactly one of rule_id or rule", ErrBadRequest)
	}
	if hasRuleID {
		if err := validateAutomationIdent(req.RuleID, "rule_id"); err != nil {
			return err
		}
	} else {
		if err := validateAutomationIdent(req.Rule.ID, "rule.id"); err != nil {
			return err
		}
		if len(req.Rule.Locators) == 0 {
			return fmt.Errorf("%w: rule.locators must not be empty", ErrBadRequest)
		}
	}
	if err := validateOptionalTaskIDParam(req.TaskID, "task_id"); err != nil {
		return err
	}
	if err := validateRelocateHints(req.Hints); err != nil {
		return err
	}
	var sampleBytes []byte
	if len(req.SampleResponse) > 0 {
		var err error
		sampleBytes, err = DecodeRelocateSampleResponse(req.SampleResponse)
		if err != nil {
			return err
		}
	}
	if hasRule && len(sampleBytes) == 0 {
		if err := validateLiveDraftRelocateHeaders(req.Rule); err != nil {
			return err
		}
	}
	return nil
}

func validateLiveDraftRelocateHeaders(rule *RelocateRuleConfigDTO) error {
	if rule == nil {
		return nil
	}
	for i := range rule.Locators {
		loc := &rule.Locators[i]
		if !strings.EqualFold(strings.TrimSpace(loc.Type), "http_json") {
			continue
		}
		for _, k := range slices.Sorted(maps.Keys(loc.Headers)) {
			if redact.IsSensitiveHeader(k) && strings.TrimSpace(loc.Headers[k]) == redact.Placeholder {
				return fmt.Errorf(
					"%w: rule.locators[%d].headers[%q] contains redacted placeholder; "+
						"test saved credentials via rule_id, provide an explicit header value, use header_env, or supply sample_response for offline testing",
					ErrBadRequest, i, redact.Text(k),
				)
			}
		}
	}
	return nil
}

// DecodeRelocateSampleResponse validates and extracts raw JSON or NDJSON payload bytes from sample_response.
func DecodeRelocateSampleResponse(raw jsontext.Value) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if !raw.IsValid() {
		return nil, fmt.Errorf("%w: invalid sample_response JSON", ErrBadRequest)
	}
	if trimmed[0] == '"' {
		var text string
		if err := jsonv2.Unmarshal(trimmed, &text); err != nil {
			return nil, fmt.Errorf("%w: invalid sample_response string", ErrBadRequest)
		}
		if strings.IndexByte(text, 0) >= 0 {
			return nil, fmt.Errorf("%w: sample_response must not contain NUL bytes", ErrBadRequest)
		}
		trimmedText := bytes.TrimSpace([]byte(text))
		if len(trimmedText) == 0 {
			return nil, fmt.Errorf("%w: sample_response must not be empty", ErrBadRequest)
		}
		if trimmedText[0] == '{' || trimmedText[0] == '[' || strings.ContainsRune(text, '\n') {
			return []byte(text), nil
		}
		return bytes.Clone(trimmed), nil
	}
	return bytes.Clone(trimmed), nil
}

func validateRelocateHints(hints []string) error {
	if len(hints) > maxRelocateAPIHints {
		return fmt.Errorf("%w: hints exceeds maximum of %d entries", ErrBadRequest, maxRelocateAPIHints)
	}
	for i, hint := range hints {
		if hint == "" || strings.TrimSpace(hint) != hint || hasASCIICtrl(hint) {
			return fmt.Errorf("%w: hints[%d] must be non-empty, trimmed, and free of control characters", ErrBadRequest, i)
		}
	}
	return nil
}

func validateOptionalTaskIDParam(raw, field string) error {
	if raw == "" {
		return nil
	}
	if strings.TrimSpace(raw) != raw || hasASCIICtrl(raw) {
		return fmt.Errorf("%w: invalid %s", ErrBadRequest, field)
	}
	if _, err := task.ParseTaskID(raw); err != nil {
		return fmt.Errorf("%w: invalid %s: %s", ErrBadRequest, field, redact.Text(err.Error()))
	}
	return nil
}

func parseRelocateHistoryQuery(rawQuery string) (RelocateHistoryQuery, error) {
	q, err := parseStrictQueryValues(rawQuery, "rule_id", "task_id", "action", "limit", "offset")
	if err != nil {
		return RelocateHistoryQuery{}, err
	}
	limit, offset, err := parseAutomationPagination(q)
	if err != nil {
		return RelocateHistoryQuery{}, err
	}
	ruleID := q.Get("rule_id")
	if ruleID != "" {
		if err := validateAutomationIdent(ruleID, "rule_id"); err != nil {
			return RelocateHistoryQuery{}, err
		}
	}
	taskID := q.Get("task_id")
	if err := validateOptionalTaskIDParam(taskID, "task_id"); err != nil {
		return RelocateHistoryQuery{}, err
	}
	action := q.Get("action")
	if action != "" && !isValidRelocateHistoryAction(action) {
		return RelocateHistoryQuery{}, fmt.Errorf("%w: invalid relocate history action", ErrBadRequest)
	}
	return RelocateHistoryQuery{
		RuleID: ruleID,
		TaskID: taskID,
		Action: action,
		Limit:  limit,
		Offset: offset,
	}, nil
}

func isValidRelocateHistoryAction(action string) bool {
	switch action {
	case "relocated", "dry_run", "ambiguous", "settling", "error":
		return true
	default:
		return false
	}
}

func sanitizeRelocateStatusDTO(in RelocateStatusDTO) RelocateStatusDTO {
	rules := make([]RelocateRuleStatusDTO, len(in.Rules))
	for i, r := range in.Rules {
		r.LastError = redact.Text(r.LastError)
		rules[i] = r
	}
	in.Rules = rules
	return in
}

func sanitizeRelocateReconcileResultDTO(in RelocateReconcileResultDTO) RelocateReconcileResultDTO {
	items := make([]RelocateReconcileItemDTO, len(in.Items))
	for i, it := range in.Items {
		it.TaskName = redact.Text(it.TaskName)
		it.FromDir = redact.Text(it.FromDir)
		it.ToDir = redact.Text(it.ToDir)
		it.Detail = redact.Text(it.Detail)
		items[i] = it
	}
	in.Items = items
	return in
}

func sanitizeRelocateTestResultDTO(in RelocateTestResultDTO) RelocateTestResultDTO {
	preflight := make([]RelocateTestPreflightWarningDTO, len(in.PreflightWarnings))
	for i, w := range in.PreflightWarnings {
		w.Code = redact.Text(w.Code)
		w.Detail = redact.Text(w.Detail)
		preflight[i] = w
	}
	in.PreflightWarnings = preflight
	tasks := make([]RelocateTestTaskTraceDTO, len(in.Tasks))
	for i, tr := range in.Tasks {
		tr.TaskName = redact.Text(tr.TaskName)
		tr.FromDir = redact.Text(tr.FromDir)
		tr.MatchReason = redact.Text(tr.MatchReason)
		tr.SelectedDir = redact.Text(tr.SelectedDir)
		tr.Detail = redact.Text(tr.Detail)
		tr.MissingFiles = redactStrings(tr.MissingFiles)
		locs := make([]RelocateTestLocatorTraceDTO, len(tr.Locators))
		for j, loc := range tr.Locators {
			loc.Extracted = redactStrings(loc.Extracted)
			loc.Mapped = redactStrings(loc.Mapped)
			loc.Warnings = redactStrings(loc.Warnings)
			loc.Error = redact.Text(loc.Error)
			cands := make([]RelocateTestCandidateTraceDTO, len(loc.Candidates))
			for k, c := range loc.Candidates {
				c.Dir = redact.Text(c.Dir)
				c.Detail = redact.Text(c.Detail)
				cands[k] = c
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

func sanitizeRelocateHistoryPageDTO(in RelocateHistoryPageDTO, query RelocateHistoryQuery) RelocateHistoryPageDTO {
	items := make([]RelocateHistoryItemDTO, len(in.Items))
	for i, item := range in.Items {
		item.TaskName = redact.Text(item.TaskName)
		item.FromDir = redact.Text(item.FromDir)
		item.ToDir = redact.Text(item.ToDir)
		item.Detail = redact.Text(item.Detail)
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

func redactStrings(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = redact.Text(s)
	}
	return out
}
