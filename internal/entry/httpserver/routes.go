package httpserver

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/routeprefix"
)

// CompatMount binds a compatibility plugin handler to a gateway route.
// Non-empty Prefix strips Prefix before forwarding; empty Prefix "" matches IntrinsicRoute intact.
type CompatMount struct {
	Name           string
	Prefix         string
	IntrinsicRoute string
	Handler        http.Handler
}

// RuntimeUpdate atomically updates hot-reloadable gateway settings.
type RuntimeUpdate struct {
	CORSAllowOrigin string
	EnableMetrics   bool
	EnablePprof     bool
}

type runtimeConfig struct {
	corsAllowOrigin string
	enableMetrics   bool
	enablePprof     bool
}

type compatRouteEntry struct {
	matchPrefix string
	stripPrefix bool
	handler     http.Handler
}

type compatRouteTable struct {
	entries []compatRouteEntry
}

type validatableHandler interface {
	IsValid() bool
}

// gatewayRouter handles lock-free HTTP routing with strict route isolation,
// zero http.ResponseWriter wrapping on WebSocket upgrades and unprefixed routes
// (preserving http.Hijacker), and Unwrap/Flusher-preserving redirect Location
// rewriting for prefix-stripped compatibility mounts.
type gatewayRouter struct {
	runtimeCfg   atomic.Pointer[runtimeConfig]
	nativeAPI    atomic.Pointer[http.Handler]
	webUI        atomic.Pointer[http.Handler]
	compatMounts atomic.Pointer[compatRouteTable]
}

func newGatewayRouter(upd RuntimeUpdate, nativeAPI, webUI http.Handler, mounts []CompatMount) (*gatewayRouter, error) {
	corsOrigin, err := normalizeCORSAllowOrigin(upd.CORSAllowOrigin)
	if err != nil {
		return nil, err
	}
	compatTbl, err := buildCompatRouteTable(mounts)
	if err != nil {
		return nil, err
	}
	g := &gatewayRouter{}
	g.runtimeCfg.Store(&runtimeConfig{
		corsAllowOrigin: corsOrigin,
		enableMetrics:   upd.EnableMetrics,
		enablePprof:     upd.EnablePprof,
	})
	g.setNativeAPI(nativeAPI)
	g.setWebUI(webUI)
	if compatTbl != nil {
		g.compatMounts.Store(compatTbl)
	}
	return g, nil
}

func (g *gatewayRouter) runtimeConfig() runtimeConfig {
	if g == nil {
		return runtimeConfig{}
	}
	if cfg := g.runtimeCfg.Load(); cfg != nil {
		return *cfg
	}
	return runtimeConfig{}
}

func (g *gatewayRouter) updateRuntime(upd RuntimeUpdate) error {
	corsOrigin, err := normalizeCORSAllowOrigin(upd.CORSAllowOrigin)
	if err != nil {
		return err
	}
	g.runtimeCfg.Store(&runtimeConfig{
		corsAllowOrigin: corsOrigin,
		enableMetrics:   upd.EnableMetrics,
		enablePprof:     upd.EnablePprof,
	})
	return nil
}

func (g *gatewayRouter) setNativeAPI(h http.Handler) { storeSubHandler(&g.nativeAPI, h) }
func (g *gatewayRouter) setWebUI(h http.Handler)     { storeSubHandler(&g.webUI, h) }

func (g *gatewayRouter) updateCompatMounts(mounts []CompatMount) error {
	tbl, err := buildCompatRouteTable(mounts)
	if err != nil {
		return err
	}
	g.compatMounts.Store(tbl)
	return nil
}

func (g *gatewayRouter) clearCompatMounts() {
	g.compatMounts.Store(nil)
}

func storeSubHandler(slot *atomic.Pointer[http.Handler], h http.Handler) {
	norm := normalizeSubHandler(h)
	if norm == nil {
		slot.Store(nil)
		return
	}
	slot.Store(&norm)
}

func loadSubHandler(slot *atomic.Pointer[http.Handler]) http.Handler {
	if hp := slot.Load(); hp != nil && *hp != nil {
		return *hp
	}
	return nil
}

func normalizeSubHandler(h http.Handler) http.Handler {
	if h == nil {
		return nil
	}
	if fn, ok := h.(http.HandlerFunc); ok && fn == nil {
		return nil
	}
	if mux, ok := h.(*http.ServeMux); ok && mux == nil {
		return nil
	}
	if vh, ok := h.(validatableHandler); ok && !vh.IsValid() {
		return nil
	}
	return h
}

func buildCompatRouteTable(mounts []CompatMount) (*compatRouteTable, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	prefixes := make([]string, 0, len(mounts))
	entries := make([]compatRouteEntry, 0, len(mounts))
	for _, m := range mounts {
		h := normalizeSubHandler(m.Handler)
		if h == nil {
			return nil, fmt.Errorf("%w: compat mount %q has nil or invalid handler", ErrInvalidConfig, redact.Text(m.Name))
		}
		matchPrefix, stripPrefix, err := resolveCompatMountPrefix(m)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
		}
		prefixes = append(prefixes, matchPrefix)
		entries = append(entries, compatRouteEntry{
			matchPrefix: matchPrefix,
			stripPrefix: stripPrefix,
			handler:     h,
		})
	}
	if err := routeprefix.PrefixesDisjoint(prefixes...); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return &compatRouteTable{entries: entries}, nil
}

func resolveCompatMountPrefix(m CompatMount) (string, bool, error) {
	if m.Prefix == "" {
		if err := routeprefix.ValidateNonEmptyCompatPrefix(m.IntrinsicRoute); err != nil {
			return "", false, err
		}
		return m.IntrinsicRoute, false, nil
	}
	if err := routeprefix.ValidateNonEmptyCompatPrefix(m.Prefix); err != nil {
		return "", false, err
	}
	if m.IntrinsicRoute != "" {
		if err := routeprefix.ValidateNonEmptyCompatPrefix(m.IntrinsicRoute); err != nil {
			return "", false, err
		}
	}
	return m.Prefix, true, nil
}

func (g *gatewayRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if g == nil {
		writeJSONError(w, http.StatusServiceUnavailable, codeServiceUnavailable, ErrServerInvalid.Error())
		return
	}
	if r == nil || r.URL == nil || isUnsafeRequestPath(r.URL.Path, r.URL.RawPath) {
		writeJSONError(w, http.StatusBadRequest, codeBadRequest, "invalid request path")
		return
	}
	rt := g.runtimeConfig()
	reqPath, rawPath := r.URL.Path, r.URL.RawPath
	if g.serveSystemRoute(w, r, rt, reqPath, rawPath) || g.serveCompatRoute(w, r, rt.corsAllowOrigin, reqPath, rawPath) {
		return
	}
	if h := loadSubHandler(&g.webUI); h != nil {
		applyDelegatedCORS(w, r, rt.corsAllowOrigin)
		h.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

func (g *gatewayRouter) delegateNativeAPI(w http.ResponseWriter, r *http.Request, corsOrigin string) bool {
	h := loadSubHandler(&g.nativeAPI)
	if h == nil {
		return false
	}
	applyDelegatedCORS(w, r, corsOrigin)
	h.ServeHTTP(w, r)
	return true
}

func (g *gatewayRouter) serveSystemRoute(w http.ResponseWriter, r *http.Request, rt runtimeConfig, reqPath, rawPath string) bool {
	switch {
	case isCaseInsensitiveSubtree(reqPath, "/healthz"):
		if reqPath == "/healthz" && (rawPath == "" || rawPath == "/healthz") {
			handleHealthz(w, r, rt.corsAllowOrigin)
			return true
		}
		writeJSONError(w, http.StatusNotFound, codeNotFound, "endpoint not found")
		return true
	case isCaseInsensitiveSubtree(reqPath, routeprefix.NativeAPIRootPrefix):
		if matchExactSegmentPrefix(reqPath, rawPath, routeprefix.NativeAPIV1Prefix) && g.delegateNativeAPI(w, r, rt.corsAllowOrigin) {
			return true
		}
		applyDelegatedCORS(w, r, rt.corsAllowOrigin)
		writeJSONError(w, http.StatusNotFound, codeNotFound, "endpoint not found")
		return true
	case isCaseInsensitiveSubtree(reqPath, "/metrics"):
		if rt.enableMetrics && reqPath == "/metrics" && (rawPath == "" || rawPath == "/metrics") && g.delegateNativeAPI(w, r, rt.corsAllowOrigin) {
			return true
		}
		writeJSONError(w, http.StatusNotFound, codeNotFound, "endpoint not found")
		return true
	case isCaseInsensitiveSubtree(reqPath, "/debug"):
		if rt.enablePprof && matchExactSegmentPrefix(reqPath, rawPath, "/debug/pprof") && g.delegateNativeAPI(w, r, rt.corsAllowOrigin) {
			return true
		}
		writeJSONError(w, http.StatusNotFound, codeNotFound, "endpoint not found")
		return true
	default:
		return false
	}
}

func (g *gatewayRouter) serveCompatRoute(w http.ResponseWriter, r *http.Request, corsOrigin, reqPath, rawPath string) bool {
	tbl := g.compatMounts.Load()
	if tbl == nil {
		return false
	}
	for _, entry := range tbl.entries {
		rest, ok := routeprefix.MatchSegmentPrefix(reqPath, entry.matchPrefix)
		if !ok {
			continue
		}
		if !entry.stripPrefix {
			if rawPath != "" {
				if _, rawOK := routeprefix.MatchSegmentPrefix(rawPath, entry.matchPrefix); !rawOK {
					writeJSONError(w, http.StatusNotFound, codeNotFound, "endpoint not found")
					return true
				}
			}
			applyDelegatedCORS(w, r, corsOrigin)
			entry.handler.ServeHTTP(w, r)
			return true
		}
		rawRest := ""
		if rawPath != "" {
			var rawOK bool
			rawRest, rawOK = routeprefix.MatchSegmentPrefix(rawPath, entry.matchPrefix)
			if !rawOK {
				writeJSONError(w, http.StatusNotFound, codeNotFound, "endpoint not found")
				return true
			}
			if rawRest == "" {
				rawRest = "/"
			}
		}
		if rest == "" {
			rest = "/"
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = rest
		r2.URL.RawPath = rawRest
		applyDelegatedCORS(w, r, corsOrigin)
		if isWebSocketUpgrade(r) {
			entry.handler.ServeHTTP(w, r2)
			return true
		}
		entry.handler.ServeHTTP(&prefixRedirectWriter{ResponseWriter: w, prefix: entry.matchPrefix}, r2)
		return true
	}
	return false
}

type prefixRedirectWriter struct {
	http.ResponseWriter
	prefix      string
	wroteHeader bool
}

func (w *prefixRedirectWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		if code >= http.StatusMultipleChoices && code < http.StatusBadRequest {
			if loc := w.Header().Get("Location"); isRootRelativeLocation(loc) {
				w.Header().Set("Location", w.prefix+loc)
			}
		}
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *prefixRedirectWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *prefixRedirectWriter) Flush() {
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (w *prefixRedirectWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func isRootRelativeLocation(loc string) bool {
	return strings.HasPrefix(loc, "/") && !strings.HasPrefix(loc, "//")
}

func applyDelegatedCORS(w http.ResponseWriter, r *http.Request, corsOrigin string) {
	if corsOrigin == "" || isWebSocketUpgrade(r) {
		return
	}
	applyCORSOrigin(w, corsOrigin)
}

func isCaseInsensitiveSubtree(reqPath, prefix string) bool {
	if len(reqPath) < len(prefix) || !strings.EqualFold(reqPath[:len(prefix)], prefix) {
		return false
	}
	return len(reqPath) == len(prefix) || reqPath[len(prefix)] == '/'
}

func matchExactSegmentPrefix(reqPath, rawPath, prefix string) bool {
	if _, ok := routeprefix.MatchSegmentPrefix(reqPath, prefix); !ok {
		return false
	}
	if rawPath != "" {
		if _, ok := routeprefix.MatchSegmentPrefix(rawPath, prefix); !ok {
			return false
		}
	}
	return true
}

func isUnsafeRequestPath(reqPath, rawPath string) bool {
	if !strings.HasPrefix(reqPath, "/") || hasUnsafePathSegments(reqPath, false) {
		return true
	}
	return rawPath != "" && (!strings.HasPrefix(rawPath, "/") || hasUnsafePathSegments(rawPath, true))
}

func hasUnsafePathSegments(p string, decodePercent bool) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if isUnsafeSegment(seg, decodePercent) {
			return true
		}
	}
	return false
}

func isUnsafeSegment(seg string, decodePercent bool) bool {
	dots, allDots := 0, true
	for i := 0; i < len(seg); {
		b := seg[i]
		if decodePercent && b == '%' {
			if i+2 >= len(seg) {
				return true
			}
			hi, okHi := hexNibble(seg[i+1])
			lo, okLo := hexNibble(seg[i+2])
			if !okHi || !okLo {
				return true
			}
			b = (hi << 4) | lo
			i += 3
		} else {
			i++
		}
		if b < 0x20 || b == 0x7f || b == '\\' {
			return true
		}
		if b == '.' {
			dots++
		} else {
			allDots = false
		}
	}
	return allDots && dots == 2
}

func hexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}
