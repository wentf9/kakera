package api

import (
	"bytes"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

const (
	httpCookieImportModeMerge   = "merge"
	httpCookieImportModeReplace = "replace"
)

func (h *Handler) requireHTTPCookieStore() error {
	if h.httpCookieStore == nil {
		return fmt.Errorf("%w: http cookie store is not configured", ErrNotConfigured)
	}
	return nil
}

// handleGetHTTPCookies 处理 GET /api/v2/http/cookies，返回双层 Cookie 存储的脱敏统计摘要（绝不含明文值）。
func (h *Handler) handleGetHTTPCookies(w http.ResponseWriter, r *http.Request) {
	if err := h.requireHTTPCookieStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	summary, err := h.httpCookieStore.Summary(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sanitizeCookieStoreSummary(summary))
}

// handleImportHTTPCookies 处理 POST /api/v2/http/cookies/import，将 Netscape/JSON Cookie 仅导入运行时内存层。
func (h *Handler) handleImportHTTPCookies(w http.ResponseWriter, r *http.Request) {
	if err := h.requireHTTPCookieStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	body, err := h.readBoundedBody(w, r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req ImportHTTPCookiesRequest
	if err := decodeStrictHTTPCookiesJSONObject(body, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if strings.TrimSpace(req.Content) == "" {
		writeEngineError(w, fmt.Errorf("%w: content must not be empty", ErrBadRequest))
		return
	}
	mode, err := parseHTTPCookieImportMode(req.Mode)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	imported, summary, err := h.httpCookieStore.ImportRuntimeCookies(r.Context(), req.Content, mode)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ImportHTTPCookiesResponse{
		Imported: max(imported, 0),
		Summary:  sanitizeCookieStoreSummary(summary),
	})
}

// handleDeleteHTTPCookies 处理 DELETE /api/v2/http/cookies（可选 ?domain=...），清空全部或指定域名的内存层 Cookie。
func (h *Handler) handleDeleteHTTPCookies(w http.ResponseWriter, r *http.Request) {
	if err := h.requireHTTPCookieStore(); err != nil {
		writeEngineError(w, err)
		return
	}
	domain, err := parseClearHTTPCookiesDomainQuery(r.URL.RawQuery)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	cleared, summary, err := h.httpCookieStore.ClearRuntimeCookies(r.Context(), domain)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, ClearHTTPCookiesResponse{
		Cleared: max(cleared, 0),
		Summary: sanitizeCookieStoreSummary(summary),
	})
}

func decodeStrictHTTPCookiesJSONObject(body []byte, dst any) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("%w: invalid JSON request body", ErrBadRequest)
	}
	if err := jsonv2.Unmarshal(trimmed, dst, jsonv2.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("%w: invalid JSON request body", ErrBadRequest)
	}
	return nil
}

func parseHTTPCookieImportMode(raw string) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		return httpCookieImportModeMerge, nil
	}
	switch mode {
	case httpCookieImportModeMerge, httpCookieImportModeReplace:
		return mode, nil
	default:
		return "", fmt.Errorf("%w: mode must be merge or replace", ErrBadRequest)
	}
}

func parseClearHTTPCookiesDomainQuery(rawQuery string) (string, error) {
	if rawQuery == "" {
		return "", nil
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", fmt.Errorf("%w: malformed query string", ErrBadRequest)
	}
	if len(q) == 0 {
		return "", nil
	}
	for k := range q {
		if k != "domain" {
			return "", fmt.Errorf("%w: unknown query parameter %q", ErrBadRequest, k)
		}
	}
	vals := q["domain"]
	if len(vals) != 1 {
		return "", fmt.Errorf("%w: domain query parameter must appear once", ErrBadRequest)
	}
	domain := strings.TrimSpace(vals[0])
	if domain == "" || hasASCIICtrl(domain) || strings.ContainsAny(domain, " \t") {
		return "", fmt.Errorf("%w: invalid domain query parameter", ErrBadRequest)
	}
	return domain, nil
}

func sanitizeCookieStoreSummary(in CookieStoreSummaryDTO) CookieStoreSummaryDTO {
	out := CookieStoreSummaryDTO{
		FileCount:    max(in.FileCount, 0),
		RuntimeCount: max(in.RuntimeCount, 0),
		TotalCount:   max(in.TotalCount, 0),
		Domains:      make([]CookieDomainSummaryDTO, len(in.Domains)),
	}
	for i, d := range in.Domains {
		sources := slices.Clone(d.Sources)
		if sources == nil {
			sources = []string{}
		}
		names := slices.Clone(d.Names)
		if names == nil {
			names = []string{}
		}
		out.Domains[i] = CookieDomainSummaryDTO{
			Domain:        d.Domain,
			Count:         max(d.Count, 0),
			SecureCount:   max(d.SecureCount, 0),
			HTTPOnlyCount: max(d.HTTPOnlyCount, 0),
			SessionCount:  max(d.SessionCount, 0),
			ExpiredCount:  max(d.ExpiredCount, 0),
			Sources:       sources,
			Names:         names,
		}
	}
	return out
}
