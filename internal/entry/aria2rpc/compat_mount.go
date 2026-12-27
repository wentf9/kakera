package aria2rpc

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
)

const maxCompatPrefixBytes = 128

type CompatMount struct {
	QBittorrentPrefix  string
	QBittorrent        http.Handler
	TransmissionPrefix string
	Transmission       http.Handler
}

type compatRouteTable struct {
	qbPrefix string
	qb       http.Handler
	trPrefix string
	tr       http.Handler
}

type validatableCompatHandler interface {
	IsValid() bool
}

func normalizeCompatHandler(h http.Handler) http.Handler {
	if h == nil {
		return nil
	}
	if fn, ok := h.(http.HandlerFunc); ok && fn == nil {
		return nil
	}
	if mux, ok := h.(*http.ServeMux); ok && mux == nil {
		return nil
	}
	if vh, ok := h.(validatableCompatHandler); ok && !vh.IsValid() {
		return nil
	}
	return h
}

func buildCompatRouteTable(mount *CompatMount) (*compatRouteTable, error) {
	if mount == nil {
		return nil, nil
	}
	if err := validateCompatMountPrefix("QBittorrentPrefix", mount.QBittorrentPrefix); err != nil {
		return nil, err
	}
	if err := validateCompatMountPrefix("TransmissionPrefix", mount.TransmissionPrefix); err != nil {
		return nil, err
	}
	qb := normalizeCompatHandler(mount.QBittorrent)
	tr := normalizeCompatHandler(mount.Transmission)
	if qb != nil && tr != nil && compatRouteMountsOverlap(mount.QBittorrentPrefix, mount.TransmissionPrefix) {
		return nil, fmt.Errorf("%w: compat qBittorrent and Transmission mount paths collide", ErrInvalidConfig)
	}
	if qb == nil && tr == nil {
		return nil, nil
	}
	return &compatRouteTable{
		qbPrefix: mount.QBittorrentPrefix,
		qb:       qb,
		trPrefix: mount.TransmissionPrefix,
		tr:       tr,
	}, nil
}

func validateCompatMountPrefix(field, prefix string) error {
	if prefix == "" {
		return nil
	}
	if len(prefix) > maxCompatPrefixBytes {
		return fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidConfig, field, maxCompatPrefixBytes)
	}
	for i := range len(prefix) {
		b := prefix[i]
		if b < 0x20 || b == 0x7f {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, field)
		}
	}
	if !strings.HasPrefix(prefix, "/") || strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("%w: %s %q must start with '/' and not end with '/'", ErrInvalidConfig, field, redact.Text(prefix))
	}
	for seg := range strings.SplitSeq(prefix[1:], "/") {
		if !isValidCompatMountSegment(seg) {
			return fmt.Errorf("%w: %s %q contains invalid path segment", ErrInvalidConfig, field, redact.Text(prefix))
		}
	}
	lower := strings.ToLower(prefix)
	for _, reserved := range [5]string{"/jsonrpc", "/healthz", "/metrics", "/debug", "/api"} {
		if lower == reserved || strings.HasPrefix(lower, reserved+"/") {
			return fmt.Errorf("%w: %s %q conflicts with reserved route %q", ErrInvalidConfig, field, redact.Text(prefix), reserved)
		}
	}
	return nil
}

func isValidCompatMountSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	for i := range len(seg) {
		b := seg[i]
		isAlphaNum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !isAlphaNum && b != '-' && b != '_' && b != '.' && b != '~' {
			return false
		}
	}
	return true
}

func compatRouteMountsOverlap(qbPrefix, trPrefix string) bool {
	qbMount := strings.ToLower(qbPrefix) + "/api/v2"
	trMount := strings.ToLower(trPrefix) + "/transmission/rpc"
	return qbMount == trMount || strings.HasPrefix(qbMount, trMount+"/") || strings.HasPrefix(trMount, qbMount+"/")
}

func (s *Server) SetCompat(mount *CompatMount) {
	if !s.IsValid() {
		return
	}
	if mount == nil {
		s.mu.Lock()
		s.compat.Store(nil)
		s.mu.Unlock()
		return
	}
	table, err := buildCompatRouteTable(mount)
	if err != nil {
		s.logger.Warn("aria2rpc ignoring invalid compat mount", slog.String("error", redact.Error(err)))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.compat.Store(table)
}

func (s *Server) handleAPIv2(w http.ResponseWriter, r *http.Request) {
	if tbl := s.compat.Load(); tbl != nil && tbl.qb != nil && tbl.qbPrefix == "" && isQBittorrentAPIPath(r.URL.Path) {
		tbl.qb.ServeHTTP(w, r)
		return
	}
	s.handleNativeAPI(w, r)
}

func (s *Server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if tbl := s.compat.Load(); tbl != nil {
		if tbl.qb != nil && tbl.qbPrefix != "" {
			if stripped, ok := stripCompatPrefix(r, tbl.qbPrefix); ok && isQBittorrentAPIPath(stripped.URL.Path) {
				tbl.qb.ServeHTTP(w, stripped)
				return
			}
		}
		if tbl.tr != nil {
			if stripped, ok := stripCompatPrefix(r, tbl.trPrefix); ok && isTransmissionRPCPath(stripped.URL.Path) {
				tbl.tr.ServeHTTP(w, stripped)
				return
			}
		}
	}
	s.handleWebUI(w, r)
}

func isQBittorrentAPIPath(p string) bool {
	return strings.HasPrefix(p, "/api/v2/auth/") ||
		strings.HasPrefix(p, "/api/v2/app/") ||
		strings.HasPrefix(p, "/api/v2/torrents/") ||
		strings.HasPrefix(p, "/api/v2/transfer/") ||
		strings.HasPrefix(p, "/api/v2/sync/")
}

func isTransmissionRPCPath(p string) bool {
	return p == "/transmission/rpc" || p == "/transmission/rpc/"
}

func stripCompatPrefix(r *http.Request, prefix string) (*http.Request, bool) {
	if prefix == "" {
		return r, true
	}
	p, ok := strings.CutPrefix(r.URL.Path, prefix)
	if !ok || (p != "" && !strings.HasPrefix(p, "/")) {
		return nil, false
	}
	rp := r.URL.RawPath
	if rp != "" {
		var rok bool
		rp, rok = strings.CutPrefix(rp, prefix)
		if !rok || (rp != "" && !strings.HasPrefix(rp, "/")) {
			return nil, false
		}
	}
	r2 := r.Clone(r.Context())
	r2.URL.Path = p
	r2.URL.RawPath = rp
	return r2, true
}
