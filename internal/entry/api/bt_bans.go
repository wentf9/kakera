package api

import (
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

func (h *Handler) handleGetBTBans(w http.ResponseWriter, r *http.Request) {
	if h.btAntiLeechStore == nil {
		writeEngineError(w, fmt.Errorf("%w: bt anti-leech store is not configured", ErrNotConfigured))
		return
	}
	resp, err := h.btAntiLeechStore.GetBans(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if resp.Bans == nil {
		resp.Bans = []BTBanEntryDTO{}
	}
	if resp.RuleSubscriptions == nil {
		resp.RuleSubscriptions = []BTAntiLeechRuleSubscriptionDTO{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handlePostBTRulesRefresh(w http.ResponseWriter, r *http.Request) {
	if h.btAntiLeechStore == nil {
		writeEngineError(w, fmt.Errorf("%w: bt anti-leech store is not configured", ErrNotConfigured))
		return
	}
	resp, err := h.btAntiLeechStore.RefreshRules(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if resp.RuleSubscriptions == nil {
		resp.RuleSubscriptions = []BTAntiLeechRuleSubscriptionDTO{}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handlePostBTBan(w http.ResponseWriter, r *http.Request) {
	if h.btAntiLeechStore == nil {
		writeEngineError(w, fmt.Errorf("%w: bt anti-leech store is not configured", ErrNotConfigured))
		return
	}
	body, err := h.readConfigBody(w, r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req ManualBTBanRequest
	if err := decodeStrictConfigJSONObject(body, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if strings.TrimSpace(req.Prefix) == "" {
		writeEngineError(w, fmt.Errorf("%w: prefix is required", ErrBadRequest))
		return
	}
	if err := validateManualBTBanTTL(req.TTL); err != nil {
		writeEngineError(w, err)
		return
	}
	entry, err := h.btAntiLeechStore.ManualBan(r.Context(), req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (h *Handler) handleDeleteBTBans(w http.ResponseWriter, r *http.Request) {
	if h.btAntiLeechStore == nil {
		writeEngineError(w, fmt.Errorf("%w: bt anti-leech store is not configured", ErrNotConfigured))
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeEngineError(w, fmt.Errorf("%w: malformed query string", ErrBadRequest))
		return
	}
	if len(q) != 1 {
		writeEngineError(w, fmt.Errorf("%w: provide exactly one of prefix or all=true", ErrBadRequest))
		return
	}
	if vals, ok := q["prefix"]; ok {
		if len(vals) != 1 {
			writeEngineError(w, fmt.Errorf("%w: prefix query parameter must appear once", ErrBadRequest))
			return
		}
		prefix := vals[0]
		if err := validateManualBTBanPrefix(prefix); err != nil {
			writeEngineError(w, err)
			return
		}
		removed, err := h.btAntiLeechStore.Unban(r.Context(), prefix)
		if err != nil {
			writeEngineError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, UnbanBTResponse{Removed: removed})
		return
	}
	if vals, ok := q["all"]; ok {
		if len(vals) != 1 || vals[0] != "true" {
			writeEngineError(w, fmt.Errorf("%w: all query parameter must be exactly true", ErrBadRequest))
			return
		}
		cleared, err := h.btAntiLeechStore.ClearBans(r.Context())
		if err != nil {
			writeEngineError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, ClearBTBansResponse{Cleared: cleared})
		return
	}
	writeEngineError(w, fmt.Errorf("%w: provide exactly one of prefix or all=true", ErrBadRequest))
}

func validateManualBTBanTTL(raw string) error {
	if raw == "" {
		return nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("%w: invalid ttl duration", ErrBadRequest)
	}
	if d <= 0 {
		return fmt.Errorf("%w: ttl must be positive", ErrBadRequest)
	}
	return nil
}

func validateManualBTBanPrefix(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || hasASCIICtrl(raw) {
		return fmt.Errorf("%w: prefix is empty, padded, or contains control characters", ErrBadRequest)
	}
	if strings.ContainsRune(raw, '%') {
		return fmt.Errorf("%w: IPv6 zone identifier is not allowed", ErrBadRequest)
	}
	if !strings.ContainsRune(raw, '/') {
		addr, err := netip.ParseAddr(raw)
		if err != nil || !addr.IsValid() || addr.Zone() != "" {
			return fmt.Errorf("%w: invalid IP address", ErrBadRequest)
		}
		return nil
	}
	p, err := netip.ParsePrefix(raw)
	if err != nil || !p.IsValid() {
		return fmt.Errorf("%w: invalid CIDR prefix", ErrBadRequest)
	}
	addr := p.Addr()
	if addr.Is4In6() {
		if p.Bits() < 96 || p.Bits()-96 != 32 {
			return fmt.Errorf("%w: manual ban only supports IPv4 /32 or IPv6 /64-/128", ErrBadRequest)
		}
		return nil
	}
	if addr.Is4() {
		if p.Bits() != 32 {
			return fmt.Errorf("%w: manual ban only supports IPv4 /32 or IPv6 /64-/128", ErrBadRequest)
		}
		return nil
	}
	if p.Bits() < 64 {
		return fmt.Errorf("%w: manual ban only supports IPv4 /32 or IPv6 /64-/128", ErrBadRequest)
	}
	return nil
}

func hasASCIICtrl(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}
