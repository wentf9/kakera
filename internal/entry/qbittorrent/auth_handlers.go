package qbittorrent

import (
	"net/http"

	"github.com/wentf9/kakera/internal/entry/compat"
)

const ipBannedMessage = "Your IP address has been banned after too many failed authentication attempts."

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if err := h.parseForm(w, r); err != nil {
		writeEngineError(w, err)
		return
	}
	ip := compat.ClientIP(r.RemoteAddr)
	status, body, sid, cookiePath, newlyBanned, err := h.authenticateLogin(ip, r.PostFormValue("username"), r.PostFormValue("password"))
	if err != nil {
		writeText(w, http.StatusInternalServerError, "session error")
		return
	}
	if newlyBanned {
		h.logger.Warn("qbittorrent auth client IP banned", "ip", ip)
	}
	if sid != "" {
		http.SetCookie(w, &http.Cookie{
			Name: "SID", Value: sid, Path: cookiePath,
			HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil,
		})
	}
	writeText(w, status, body)
}

func (h *Handler) authenticateLogin(ip, user, pass string) (status int, body, sid, cookiePath string, newlyBanned bool, err error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.closed {
		return http.StatusServiceUnavailable, ErrHandlerClosed.Error(), "", "", false, nil
	}
	h.credMu.RLock()
	creds, authReq := h.creds, h.authRequired
	h.credMu.RUnlock()
	if authReq {
		if h.bans.IsBanned(ip) {
			return http.StatusForbidden, ipBannedMessage, "", "", false, nil
		}
		if !creds.AuthRequired() || !creds.Verify(user, pass) {
			return http.StatusOK, "Fails.", "", "", h.bans.RecordFailure(ip), nil
		}
		h.bans.RecordSuccess(ip)
	}
	issued, err := h.sessions.Issue()
	if err != nil {
		return 0, "", "", "", false, err
	}
	return http.StatusOK, "Ok.", issued, h.cookiePath, false, nil
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie("SID"); err == nil {
		h.sessions.Delete(c.Value)
	}
	h.mu.RLock()
	cookiePath := h.cookiePath
	h.mu.RUnlock()
	http.SetCookie(w, &http.Cookie{
		Name: "SID", Value: "", Path: cookiePath, MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil,
	})
	w.WriteHeader(http.StatusOK)
}
