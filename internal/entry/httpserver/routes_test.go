package httpserver

import (
	"bufio"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"go.uber.org/goleak"
)

type stubValidHandler struct {
	valid bool
	tag   string
}

func (h *stubValidHandler) IsValid() bool { return h != nil && h.valid }

func (h *stubValidHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(h.tag + ":" + r.URL.Path))
}

func assertJSONErrorCode(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d (body=%q)", rec.Code, wantStatus, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q, want application/json; charset=utf-8", ct)
	}
	var body jsonErrorBody
	if err := jsonv2.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal json error: %v (raw=%q)", err, rec.Body.String())
	}
	if body.Code != wantCode {
		t.Fatalf("error code = %q, want %q", body.Code, wantCode)
	}
}

func TestGatewayRouter_PathHygiene(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Nil router fails closed with 503.
	var nilRouter *gatewayRouter
	recNil := httptest.NewRecorder()
	nilRouter.ServeHTTP(recNil, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assertJSONErrorCode(t, recNil, http.StatusServiceUnavailable, codeServiceUnavailable)

	router, err := newGatewayRouter(
		RuntimeUpdate{CORSAllowOrigin: "*"},
		&stubValidHandler{valid: true, tag: "api"},
		&stubValidHandler{valid: true, tag: "ui"},
		[]CompatMount{{Name: "aria2", Prefix: "/compat/aria2", Handler: &stubValidHandler{valid: true, tag: "aria2"}}},
	)
	if err != nil {
		t.Fatalf("newGatewayRouter: %v", err)
	}

	// Nil request and nil URL.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, nil)
	assertJSONErrorCode(t, rec, http.StatusBadRequest, codeBadRequest)

	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, &http.Request{})
	assertJSONErrorCode(t, rec, http.StatusBadRequest, codeBadRequest)

	badPaths := []struct {
		name    string
		path    string
		rawPath string
	}{
		{name: "no_leading_slash", path: "kakera/api/v1/tasks"},
		{name: "empty_path", path: ""},
		{name: "dotdot_segment", path: "/kakera/api/v1/../healthz"},
		{name: "dotdot_trailing", path: "/compat/aria2/.."},
		{name: "backslash_path", path: `/compat\aria2/jsonrpc`},
		{name: "ctrl_nul_path", path: "/kakera/api/v1/\x00"},
		{name: "ctrl_del_path", path: "/kakera/api/v1/\x7f"},
		{name: "raw_no_leading_slash", path: "/kakera/api/v1/tasks", rawPath: "kakera/api/v1/tasks"},
		{name: "raw_encoded_dotdot", path: "/compat/aria2/x", rawPath: "/compat/%2e%2e/kakera"},
		{name: "raw_mixed_dotdot_1", path: "/compat/aria2/x", rawPath: "/compat/%2E./kakera"},
		{name: "raw_mixed_dotdot_2", path: "/compat/aria2/x", rawPath: "/compat/.%2e/kakera"},
		{name: "raw_encoded_nul", path: "/kakera/api/v1/x", rawPath: "/kakera/api/v1/%00"},
		{name: "raw_encoded_del", path: "/kakera/api/v1/x", rawPath: "/kakera/api/v1/%7f"},
		{name: "raw_encoded_backslash_lower", path: "/kakera/api/v1/x", rawPath: "/kakera/api/v1/%5cx"},
		{name: "raw_encoded_backslash_upper", path: "/kakera/api/v1/x", rawPath: "/kakera/api/v1/%5Cx"},
		{name: "raw_truncated_pct", path: "/kakera/api/v1/x", rawPath: "/kakera/api/v1/%2"},
		{name: "raw_invalid_hex", path: "/kakera/api/v1/x", rawPath: "/kakera/api/v1/%ZZ"},
	}
	for _, tc := range badPaths {
		t.Run(tc.name, func(t *testing.T) {
			req := &http.Request{
				Method: http.MethodGet,
				URL:    &url.URL{Path: tc.path, RawPath: tc.rawPath},
				Header: make(http.Header),
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			assertJSONErrorCode(t, w, http.StatusBadRequest, codeBadRequest)
		})
	}

	// Legitimate paths with spaces, dots in filenames, or single dot must pass hygiene.
	for _, tc := range []struct {
		path, rawPath, want string
	}{
		{"/a..b/file.txt", "", "ui:/a..b/file.txt"},
		{"/.../ok", "", "ui:/.../ok"},
		{"/./index.html", "", "ui:/./index.html"},
		{"/kakera/api/v1/tasks/my file", "/kakera/api/v1/tasks/my%20file", "api:/kakera/api/v1/tasks/my file"},
	} {
		req := &http.Request{
			Method: http.MethodGet,
			URL:    &url.URL{Path: tc.path, RawPath: tc.rawPath},
			Header: make(http.Header),
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Body.String() != tc.want {
			t.Fatalf("path (%q,%q) = (%d,%q), want (200,%q)", tc.path, tc.rawPath, w.Code, w.Body.String(), tc.want)
		}
	}
}

func TestGatewayRouter_SystemRoutesIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	apiHandler := &stubValidHandler{valid: true, tag: "api"}
	uiHandler := &stubValidHandler{valid: true, tag: "ui"}
	router, err := newGatewayRouter(RuntimeUpdate{CORSAllowOrigin: "*"}, apiHandler, uiHandler, nil)
	if err != nil {
		t.Fatalf("newGatewayRouter: %v", err)
	}

	// /healthz exact match vs subtree/case/encoding variants (never WebUI).
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != `{"status":"ok"}` {
		t.Fatalf("GET /healthz = (%d,%q)", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, "/healthz", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS /healthz = %d, want 204", rec.Code)
	}
	rec = httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/healthz", nil))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, OPTIONS" {
		t.Fatalf("POST /healthz = (%d,%v)", rec.Code, rec.Header())
	}
	for _, tc := range []struct{ path, raw string }{
		{"/healthz/", ""},
		{"/healthz/deep", ""},
		{"/Healthz", ""},
		{"/HEALTHZ/x", ""},
		{"/healthz", "/%68ealthz"},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, &http.Request{Method: http.MethodGet, URL: &url.URL{Path: tc.path, RawPath: tc.raw}, Header: make(http.Header)})
		assertJSONErrorCode(t, w, http.StatusNotFound, codeNotFound)
	}

	// /kakera/api/v1* delegates to NativeAPI; all other /kakera* ALWAYS JSON 404 (never WebUI).
	for _, p := range []string{"/kakera/api/v1", "/kakera/api/v1/tasks", "/kakera/api/v1/events"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusOK || w.Body.String() != "api:"+p {
			t.Fatalf("GET %s = (%d,%q), want (200,%q)", p, w.Code, w.Body.String(), "api:"+p)
		}
	}
	for _, tc := range []struct{ path, raw string }{
		{"/kakera", ""},
		{"/kakera/", ""},
		{"/kakera/api", ""},
		{"/kakera/api/v2/tasks", ""},
		{"/kakera/api/v10/tasks", ""},
		{"/KAKERA/api/v1/tasks", ""},
		{"/Kakera/api/v2", ""},
		{"/kakera/api/v1/tasks", "/%6bakera/api/v1/tasks"},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, &http.Request{Method: http.MethodGet, URL: &url.URL{Path: tc.path, RawPath: tc.raw}, Header: make(http.Header)})
		assertJSONErrorCode(t, w, http.StatusNotFound, codeNotFound)
	}
	// /api/* is no longer reserved by system routes (released for compat layers like qBittorrent /api/v2/*).
	wReleasedAPI := httptest.NewRecorder()
	router.ServeHTTP(wReleasedAPI, httptest.NewRequest(http.MethodGet, "/api/v2/app/version", nil))
	if wReleasedAPI.Code != http.StatusOK || wReleasedAPI.Body.String() != "ui:/api/v2/app/version" {
		t.Fatalf("unmounted GET /api/v2/app/version = (%d,%q), want WebUI fallback", wReleasedAPI.Code, wReleasedAPI.Body.String())
	}

	// /metrics and /debug/pprof/* fail closed by default (never WebUI).
	for _, p := range []string{"/metrics", "/metrics/x", "/Metrics", "/debug", "/debug/pprof", "/debug/pprof/heap", "/debug/vars", "/DEBUG/pprof"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		assertJSONErrorCode(t, w, http.StatusNotFound, codeNotFound)
	}

	// Enable metrics & pprof dynamically.
	if err := router.updateRuntime(RuntimeUpdate{CORSAllowOrigin: "*", EnableMetrics: true, EnablePprof: true}); err != nil {
		t.Fatalf("updateRuntime: %v", err)
	}
	for _, p := range []string{"/metrics", "/debug/pprof", "/debug/pprof/heap"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusOK || w.Body.String() != "api:"+p {
			t.Fatalf("enabled GET %s = (%d,%q)", p, w.Code, w.Body.String())
		}
	}
	for _, tc := range []struct{ path, raw string }{
		{"/metrics/extra", ""},
		{"/metrics", "/%6detrics"},
		{"/debug/pprof2", ""},
		{"/debug/vars", ""},
		{"/debug/pprof/heap", "/%64ebug/pprof/heap"},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, &http.Request{Method: http.MethodGet, URL: &url.URL{Path: tc.path, RawPath: tc.raw}, Header: make(http.Header)})
		assertJSONErrorCode(t, w, http.StatusNotFound, codeNotFound)
	}

	// Clearing NativeAPI (including typed-nil / invalid handler) returns JSON 404 for /kakera/api/v1, /metrics, /debug/pprof.
	router.setNativeAPI(http.HandlerFunc(nil))
	for _, p := range []string{"/kakera/api/v1/tasks", "/metrics", "/debug/pprof"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		assertJSONErrorCode(t, w, http.StatusNotFound, codeNotFound)
	}
	router.setNativeAPI((*http.ServeMux)(nil))
	router.setNativeAPI(&stubValidHandler{valid: false, tag: "bad"})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/kakera/api/v1/tasks", nil))
	assertJSONErrorCode(t, w, http.StatusNotFound, codeNotFound)

	// Clearing WebUI yields standard 404 on /.
	router.setWebUI(nil)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET / without WebUI = %d, want 404", w.Code)
	}
}

func TestGatewayRouter_CompatMountsAndSwap(t *testing.T) {
	defer goleak.VerifyNone(t)

	aria := &stubValidHandler{valid: true, tag: "aria2"}
	qb := &stubValidHandler{valid: true, tag: "qb"}
	tr := &stubValidHandler{valid: true, tag: "tr"}
	ui := &stubValidHandler{valid: true, tag: "ui"}

	router, err := newGatewayRouter(RuntimeUpdate{CORSAllowOrigin: "*"}, nil, ui, []CompatMount{
		{Name: "aria2", Prefix: "/compat/aria2", Handler: aria},
		{Name: "qbittorrent", Prefix: "/compat/qbittorrent", Handler: qb},
		{Name: "transmission", Prefix: "/compat/transmission", Handler: tr},
	})
	if err != nil {
		t.Fatalf("newGatewayRouter: %v", err)
	}

	// Exact prefix, subpaths, and segment boundary isolation.
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/compat/aria2", "aria2:/"},
		{"/compat/aria2/jsonrpc", "aria2:/jsonrpc"},
		{"/compat/qbittorrent/api/v2/app/version", "qb:/api/v2/app/version"},
		{"/compat/transmission/rpc", "tr:/rpc"},
		{"/compat/aria20/jsonrpc", "ui:/compat/aria20/jsonrpc"},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if w.Code != http.StatusOK || w.Body.String() != tc.want {
			t.Fatalf("GET %s = (%d,%q), want (200,%q)", tc.path, w.Code, w.Body.String(), tc.want)
		}
	}

	// RawPath anti-bypass: encoded compat prefix must return JSON 404 (neither plugin nor WebUI).
	bypassReq := &http.Request{
		Method: http.MethodPost,
		URL:    &url.URL{Path: "/compat/aria2/jsonrpc", RawPath: "/%63ompat/aria2/jsonrpc"},
		Header: make(http.Header),
	}
	wBypass := httptest.NewRecorder()
	router.ServeHTTP(wBypass, bypassReq)
	assertJSONErrorCode(t, wBypass, http.StatusNotFound, codeNotFound)

	// Valid RawPath in remainder after clean compat prefix is preserved.
	var gotRawPath string
	inspectMount := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRawPath = r.URL.RawPath
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(r.URL.Path))
	})
	if err := router.updateCompatMounts([]CompatMount{{Name: "qb", Prefix: "/compat/qb", Handler: inspectMount}}); err != nil {
		t.Fatalf("updateCompatMounts inspect: %v", err)
	}
	wValidRaw := httptest.NewRecorder()
	router.ServeHTTP(wValidRaw, &http.Request{
		Method: http.MethodGet,
		URL:    &url.URL{Path: "/compat/qb/api/v2/my cat", RawPath: "/compat/qb/api/v2/my%20cat"},
		Header: make(http.Header),
	})
	if wValidRaw.Code != http.StatusOK || wValidRaw.Body.String() != "/api/v2/my cat" || gotRawPath != "/api/v2/my%20cat" {
		t.Fatalf("valid RawPath = (%d, %q, raw=%q)", wValidRaw.Code, wValidRaw.Body.String(), gotRawPath)
	}

	// Restore 2 mounts, then test invalid updates leave live table intact.
	if err := router.updateCompatMounts([]CompatMount{
		{Name: "aria2", Prefix: "/compat/aria2", Handler: aria},
		{Name: "tr", Prefix: "/compat/transmission", Handler: tr},
	}); err != nil {
		t.Fatalf("restore mounts: %v", err)
	}
	invalidMountSets := [][]CompatMount{
		{{Name: "empty_without_intrinsic", Prefix: "", Handler: aria}},
		{{Name: "empty_bad_intrinsic", Prefix: "", IntrinsicRoute: "/", Handler: aria}},
		{{Name: "root", Prefix: "/", Handler: aria}},
		{{Name: "trailing", Prefix: "/compat/aria2/", Handler: aria}},
		{{Name: "reserved_kakera", Prefix: "/kakera/compat", Handler: aria}},
		{{Name: "reserved_healthz", Prefix: "/healthz", Handler: aria}},
		{{Name: "nil_handler", Prefix: "/compat/a", Handler: nil}},
		{{Name: "typed_nil_fn", Prefix: "/compat/a", Handler: http.HandlerFunc(nil)}},
		{{Name: "invalid_handler", Prefix: "/compat/a", Handler: &stubValidHandler{valid: false}}},
		{
			{Name: "a", Prefix: "/compat/a", Handler: aria},
			{Name: "b", Prefix: "/compat/A/sub", Handler: tr},
		},
		{
			{Name: "aria2", Prefix: "", IntrinsicRoute: "/jsonrpc", Handler: aria},
			{Name: "qb", Prefix: "/jsonrpc", IntrinsicRoute: "/api/v2", Handler: qb},
		},
		{
			{Name: "aria2", Prefix: "/api", IntrinsicRoute: "/jsonrpc", Handler: aria},
			{Name: "qb", Prefix: "", IntrinsicRoute: "/api/v2", Handler: qb},
		},
		{
			{Name: "aria2", Prefix: "/transmission", IntrinsicRoute: "/jsonrpc", Handler: aria},
			{Name: "tr", Prefix: "", IntrinsicRoute: "/transmission/rpc", Handler: tr},
		},
	}
	for _, bad := range invalidMountSets {
		if err := router.updateCompatMounts(bad); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("updateCompatMounts(%+v) = %v, want ErrInvalidConfig", bad, err)
		}
	}
	// Live table must still route /compat/aria2/jsonrpc.
	wLive := httptest.NewRecorder()
	router.ServeHTTP(wLive, httptest.NewRequest(http.MethodGet, "/compat/aria2/jsonrpc", nil))
	if wLive.Code != http.StatusOK || wLive.Body.String() != "aria2:/jsonrpc" {
		t.Fatalf("live table corrupted after rejected updates: (%d,%q)", wLive.Code, wLive.Body.String())
	}

	// Atomic prefix swap between two plugins succeeds cleanly.
	if err := router.updateCompatMounts([]CompatMount{
		{Name: "aria2", Prefix: "/compat/transmission", Handler: aria},
		{Name: "tr", Prefix: "/compat/aria2", Handler: tr},
	}); err != nil {
		t.Fatalf("atomic swap failed: %v", err)
	}
	wSwap1 := httptest.NewRecorder()
	router.ServeHTTP(wSwap1, httptest.NewRequest(http.MethodGet, "/compat/transmission/jsonrpc", nil))
	wSwap2 := httptest.NewRecorder()
	router.ServeHTTP(wSwap2, httptest.NewRequest(http.MethodGet, "/compat/aria2/rpc", nil))
	if wSwap1.Body.String() != "aria2:/jsonrpc" || wSwap2.Body.String() != "tr:/rpc" {
		t.Fatalf("swap mismatch: %q, %q", wSwap1.Body.String(), wSwap2.Body.String())
	}

	// Clear mounts removes compat routes cleanly.
	router.clearCompatMounts()
	wCleared := httptest.NewRecorder()
	router.ServeHTTP(wCleared, httptest.NewRequest(http.MethodGet, "/compat/aria2/rpc", nil))
	if wCleared.Body.String() != "ui:/compat/aria2/rpc" {
		t.Fatalf("after clear expected WebUI fallback, got %q", wCleared.Body.String())
	}

	// Unprefixed root mounts coexist cleanly with Native API and WebUI without stripping paths.
	if err := router.updateCompatMounts([]CompatMount{
		{Name: "aria2", Prefix: "", IntrinsicRoute: "/jsonrpc", Handler: aria},
		{Name: "qbittorrent", Prefix: "", IntrinsicRoute: "/api/v2", Handler: qb},
		{Name: "transmission", Prefix: "", IntrinsicRoute: "/transmission/rpc", Handler: tr},
	}); err != nil {
		t.Fatalf("updateCompatMounts(all unprefixed): %v", err)
	}
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/jsonrpc", "aria2:/jsonrpc"},
		{"/api/v2/torrents/info", "qb:/api/v2/torrents/info"},
		{"/transmission/rpc", "tr:/transmission/rpc"},
		{"/transmission/rpc/", "tr:/transmission/rpc/"},
		{"/jsonrpc2", "ui:/jsonrpc2"},
		{"/", "ui:/"},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if w.Code != http.StatusOK || w.Body.String() != tc.want {
			t.Fatalf("unprefixed GET %s = (%d,%q), want (200,%q)", tc.path, w.Code, w.Body.String(), tc.want)
		}
	}
	// Anti-bypass encoded rawPath on unprefixed mount returns JSON 404.
	wUnprefixedBypass := httptest.NewRecorder()
	router.ServeHTTP(wUnprefixedBypass, &http.Request{
		Method: http.MethodPost,
		URL:    &url.URL{Path: "/jsonrpc", RawPath: "/%6asonrpc"},
		Header: make(http.Header),
	})
	assertJSONErrorCode(t, wUnprefixedBypass, http.StatusNotFound, codeNotFound)
}

func TestGatewayRouter_CompatPrefixedRedirectRewritingAndFlusher(t *testing.T) {
	defer goleak.VerifyNone(t)

	qbMux := http.NewServeMux()
	qbMux.HandleFunc("GET /api/v2/app/version", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("v4.6.7"))
	})
	qbMux.HandleFunc("POST /api/v2/torrents/add", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("Ok."))
	})
	qbMux.HandleFunc("GET /api/v2/redirect/moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/api/v2/app/version", http.StatusMovedPermanently)
	})
	qbMux.HandleFunc("GET /api/v2/redirect/protocol-relative", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "//evil.example/steal", http.StatusFound)
	})
	qbMux.HandleFunc("GET /api/v2/redirect/absolute", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://other.example/ok", http.StatusFound)
	})
	qbMux.HandleFunc("GET /api/v2/redirect/relative", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "sub/path")
		w.WriteHeader(http.StatusFound)
	})
	qbMux.HandleFunc("GET /api/v2/flush", func(w http.ResponseWriter, _ *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "missing http.Flusher", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("part1:"))
		fl.Flush()
		if err := http.NewResponseController(w).Flush(); err != nil {
			http.Error(w, "ResponseController.Flush failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("part2"))
	})

	router, err := newGatewayRouter(RuntimeUpdate{CORSAllowOrigin: "*"}, nil, nil, []CompatMount{
		{Name: "qbittorrent", Prefix: "/qb", IntrinsicRoute: "/api/v2", Handler: qbMux},
	})
	if err != nil {
		t.Fatalf("newGatewayRouter: %v", err)
	}

	redirectCases := []struct {
		name       string
		method     string
		target     string
		wantStatus int
		wantLoc    string
	}{
		{
			name:       "prefixed_get_double_slash_preserves_prefix",
			method:     http.MethodGet,
			target:     "/qb/api/v2//app/version",
			wantStatus: http.StatusTemporaryRedirect,
			wantLoc:    "/qb/api/v2/app/version",
		},
		{
			name:       "prefixed_get_dot_segment_preserves_prefix_and_query",
			method:     http.MethodGet,
			target:     "/qb/api/v2/./app/version?foo=1",
			wantStatus: http.StatusTemporaryRedirect,
			wantLoc:    "/qb/api/v2/app/version?foo=1",
		},
		{
			name:       "prefixed_get_301_preserves_prefix",
			method:     http.MethodGet,
			target:     "/qb/api/v2/redirect/moved",
			wantStatus: http.StatusMovedPermanently,
			wantLoc:    "/qb/api/v2/app/version",
		},
		{
			name:       "prefixed_post_dot_segment_preserves_prefix_and_query",
			method:     http.MethodPost,
			target:     "/qb/api/v2/./torrents/add?paused=true",
			wantStatus: http.StatusTemporaryRedirect,
			wantLoc:    "/qb/api/v2/torrents/add?paused=true",
		},
		{
			name:       "prefixed_post_double_slash_preserves_prefix",
			method:     http.MethodPost,
			target:     "/qb/api/v2//torrents/add",
			wantStatus: http.StatusTemporaryRedirect,
			wantLoc:    "/qb/api/v2/torrents/add",
		},
		{
			name:       "protocol_relative_location_not_rewritten",
			method:     http.MethodGet,
			target:     "/qb/api/v2/redirect/protocol-relative",
			wantStatus: http.StatusFound,
			wantLoc:    "//evil.example/steal",
		},
		{
			name:       "absolute_url_location_not_rewritten",
			method:     http.MethodGet,
			target:     "/qb/api/v2/redirect/absolute",
			wantStatus: http.StatusFound,
			wantLoc:    "https://other.example/ok",
		},
		{
			name:       "non_root_relative_location_not_rewritten",
			method:     http.MethodGet,
			target:     "/qb/api/v2/redirect/relative",
			wantStatus: http.StatusFound,
			wantLoc:    "sub/path",
		},
	}
	for _, tc := range redirectCases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(tc.method, tc.target, nil))
			if w.Code != tc.wantStatus || w.Header().Get("Location") != tc.wantLoc {
				t.Fatalf("%s %s = (%d, Location=%q), want (%d, Location=%q)",
					tc.method, tc.target, w.Code, w.Header().Get("Location"), tc.wantStatus, tc.wantLoc)
			}
		})
	}

	// Verify Flusher and http.ResponseController.Flush() remain intact on prefixed compat mounts.
	wFlush := httptest.NewRecorder()
	router.ServeHTTP(wFlush, httptest.NewRequest(http.MethodGet, "/qb/api/v2/flush", nil))
	if wFlush.Code != http.StatusOK || wFlush.Body.String() != "part1:part2" || !wFlush.Flushed {
		t.Fatalf("prefixed flush = (%d, %q, flushed=%v), want (200, \"part1:part2\", true)",
			wFlush.Code, wFlush.Body.String(), wFlush.Flushed)
	}

	// Prefix equal to intrinsic route still prepends external prefix cleanly.
	if err := router.updateCompatMounts([]CompatMount{
		{Name: "qbittorrent", Prefix: "/api/v2", IntrinsicRoute: "/api/v2", Handler: qbMux},
	}); err != nil {
		t.Fatalf("updateCompatMounts(/api/v2): %v", err)
	}
	wSamePrefix := httptest.NewRecorder()
	router.ServeHTTP(wSamePrefix, httptest.NewRequest(http.MethodGet, "/api/v2/api/v2//app/version", nil))
	if wSamePrefix.Code != http.StatusTemporaryRedirect || wSamePrefix.Header().Get("Location") != "/api/v2/api/v2/app/version" {
		t.Fatalf("same-as-intrinsic prefix redirect = (%d, Location=%q), want (307, /api/v2/api/v2/app/version)",
			wSamePrefix.Code, wSamePrefix.Header().Get("Location"))
	}

	// Unprefixed mount ("") leaves Location intact without wrapping or double-prefixing.
	if err := router.updateCompatMounts([]CompatMount{
		{Name: "qbittorrent", Prefix: "", IntrinsicRoute: "/api/v2", Handler: qbMux},
	}); err != nil {
		t.Fatalf("updateCompatMounts(unprefixed): %v", err)
	}
	for _, tc := range []struct {
		method     string
		target     string
		wantStatus int
		wantLoc    string
	}{
		{http.MethodGet, "/api/v2//app/version", http.StatusTemporaryRedirect, "/api/v2/app/version"},
		{http.MethodGet, "/api/v2/redirect/moved", http.StatusMovedPermanently, "/api/v2/app/version"},
		{http.MethodPost, "/api/v2/./torrents/add?paused=true", http.StatusTemporaryRedirect, "/api/v2/torrents/add?paused=true"},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(tc.method, tc.target, nil))
		if w.Code != tc.wantStatus || w.Header().Get("Location") != tc.wantLoc {
			t.Fatalf("unprefixed %s %s = (%d, Location=%q), want (%d, Location=%q)",
				tc.method, tc.target, w.Code, w.Header().Get("Location"), tc.wantStatus, tc.wantLoc)
		}
	}
}

func TestGatewayRouter_CORSAndOptionsPassthrough(t *testing.T) {
	defer goleak.VerifyNone(t)

	var trOptionsReached atomic.Bool
	trHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			trOptionsReached.Store(true)
			w.Header().Set("Access-Control-Expose-Headers", "X-Transmission-Session-Id")
			w.Header().Set("Access-Control-Allow-Methods", "POST, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	var apiOptionsReached atomic.Bool
	apiHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			apiOptionsReached.Store(true)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	router, err := newGatewayRouter(
		RuntimeUpdate{CORSAllowOrigin: "https://app.example"},
		apiHandler,
		nil,
		[]CompatMount{{Name: "tr", Prefix: "/compat/transmission", Handler: trHandler}},
	)
	if err != nil {
		t.Fatalf("newGatewayRouter: %v", err)
	}

	wTR := httptest.NewRecorder()
	router.ServeHTTP(wTR, httptest.NewRequest(http.MethodOptions, "/compat/transmission/rpc", nil))
	if !trOptionsReached.Load() || wTR.Code != http.StatusNoContent ||
		wTR.Header().Get("Access-Control-Expose-Headers") != "X-Transmission-Session-Id" ||
		wTR.Header().Get("Access-Control-Allow-Origin") != "https://app.example" ||
		wTR.Header().Get("Vary") != "Origin" {
		t.Fatalf("TR OPTIONS passthrough failed: reached=%v code=%d hdr=%v", trOptionsReached.Load(), wTR.Code, wTR.Header())
	}

	wAPI := httptest.NewRecorder()
	router.ServeHTTP(wAPI, httptest.NewRequest(http.MethodOptions, "/kakera/api/v1/tasks", nil))
	if !apiOptionsReached.Load() || wAPI.Code != http.StatusNoContent ||
		wAPI.Header().Get("Access-Control-Allow-Methods") != "GET, POST, PUT, PATCH, DELETE, OPTIONS" {
		t.Fatalf("API OPTIONS passthrough failed: reached=%v code=%d hdr=%v", apiOptionsReached.Load(), wAPI.Code, wAPI.Header())
	}

	if err := router.updateRuntime(RuntimeUpdate{CORSAllowOrigin: "bad\r\norigin"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid CORS update = %v, want ErrInvalidConfig", err)
	}
	if err := router.updateRuntime(RuntimeUpdate{CORSAllowOrigin: ""}); err != nil {
		t.Fatalf("disable CORS update: %v", err)
	}
	wNoCORS := httptest.NewRecorder()
	router.ServeHTTP(wNoCORS, httptest.NewRequest(http.MethodGet, "/kakera/api/v1/tasks", nil))
	if wNoCORS.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("disabled CORS still set ACAO=%q", wNoCORS.Header().Get("Access-Control-Allow-Origin"))
	}
}

func TestGatewayRouter_RealTCP_WebSocketHijacker(t *testing.T) {
	defer goleak.VerifyNone(t)

	wsHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/jsonrpc" {
			http.NotFound(w, r)
			return
		}
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			http.Error(w, "unexpected CORS header on WS upgrade: "+got, http.StatusInternalServerError)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "ResponseWriter is not http.Hijacker", http.StatusInternalServerError)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		_, _ = rw.WriteString("echo:" + line)
		_ = rw.Flush()
	})

	router, err := newGatewayRouter(
		RuntimeUpdate{CORSAllowOrigin: "https://ui.example"},
		nil,
		nil,
		[]CompatMount{{Name: "aria2", Prefix: "/compat/aria2", Handler: wsHandler}},
	)
	if err != nil {
		t.Fatalf("newGatewayRouter: %v", err)
	}
	srv := httptest.NewServer(router)
	defer srv.Close()

	// Real TCP WebSocket Hijacker check via stdlib net.Dial (zero coder/websocket import).
	rawAddr := strings.TrimPrefix(srv.URL, "http://")
	assertRawWSUpgradeEcho(t, rawAddr, "/compat/aria2/jsonrpc", "ping-ws\n")

	// Verify unprefixed root compat mount ("") also preserves http.Hijacker and skips CORS on WS upgrade.
	if err := router.updateCompatMounts([]CompatMount{
		{Name: "aria2", Prefix: "", IntrinsicRoute: "/jsonrpc", Handler: wsHandler},
	}); err != nil {
		t.Fatalf("updateCompatMounts(unprefixed ws): %v", err)
	}
	assertRawWSUpgradeEcho(t, rawAddr, "/jsonrpc", "ping-root-ws\n")
}

func assertRawWSUpgradeEcho(t *testing.T, rawAddr, reqPath, payload string) {
	t.Helper()
	conn, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(context.Background(), "tcp", rawAddr)
	if err != nil {
		t.Fatalf("dial tcp (%s): %v", reqPath, err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	reqRaw := "GET " + reqPath + " HTTP/1.1\r\nHost: " + rawAddr + "\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"
	if _, err := io.WriteString(conn, reqRaw); err != nil {
		t.Fatalf("write upgrade req (%s): %v", reqPath, err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read upgrade resp (%s): %v", reqPath, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("WS upgrade (%s) status = %d, want 101", reqPath, resp.StatusCode)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("WS upgrade (%s) polluted with CORS header: %v", reqPath, resp.Header)
	}
	if _, err := io.WriteString(conn, payload); err != nil {
		t.Fatalf("write hijacked payload (%s): %v", reqPath, err)
	}
	echoed, err := br.ReadString('\n')
	if err != nil || echoed != "echo:"+payload {
		t.Fatalf("hijacked echo (%s) = (%q, %v), want (%q, nil)", reqPath, echoed, err, "echo:"+payload)
	}
}

func TestGatewayRouter_RealTCP_FlusherSSE(t *testing.T) {
	defer goleak.VerifyNone(t)

	releaseSecond := make(chan struct{})
	sseHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "ResponseWriter is not http.Flusher", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: one\n\n"))
		fl.Flush()
		select {
		case <-releaseSecond:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("data: two\n\n"))
		_ = http.NewResponseController(w).Flush()
	})

	router, err := newGatewayRouter(RuntimeUpdate{CORSAllowOrigin: "https://ui.example"}, sseHandler, nil, nil)
	if err != nil {
		t.Fatalf("newGatewayRouter: %v", err)
	}
	srv := httptest.NewServer(router)
	defer srv.Close()

	client := srv.Client()
	client.Timeout = 3 * time.Second
	sseResp, err := client.Get(srv.URL + "/kakera/api/v1/events")
	if err != nil {
		t.Fatalf("GET /kakera/api/v1/events: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", sseResp.StatusCode)
	}
	sseReader := bufio.NewReader(sseResp.Body)
	firstLine, err := sseReader.ReadString('\n')
	if err != nil || firstLine != "data: one\n" {
		t.Fatalf("first SSE chunk = (%q, %v), want \"data: one\\n\"", firstLine, err)
	}
	close(releaseSecond)
	restBytes, err := io.ReadAll(sseReader)
	if err != nil || !strings.Contains(string(restBytes), "data: two\n") {
		t.Fatalf("second SSE chunk = (%q, %v)", string(restBytes), err)
	}
}

func TestGatewayRouter_ConcurrentRequestsAndUpdates(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	a := &stubValidHandler{valid: true, tag: "a"}
	b := &stubValidHandler{valid: true, tag: "b"}
	router, err := newGatewayRouter(RuntimeUpdate{CORSAllowOrigin: "*"}, a, b, []CompatMount{
		{Name: "a", Prefix: "/compat/a", Handler: a},
		{Name: "b", Prefix: "/compat/b", Handler: b},
	})
	if err != nil {
		t.Fatalf("newGatewayRouter: %v", err)
	}

	n, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	for range 4 {
		if err := n.Go(func(context.Context) error {
			paths := []string{"/healthz", "/kakera/api/v1/tasks", "/kakera/api/v2/x", "/compat/a/rpc", "/compat/b/rpc", "/"}
			for i := range 80 {
				w := httptest.NewRecorder()
				router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, paths[i%len(paths)], nil))
			}
			return nil
		}); err != nil {
			t.Fatalf("nursery reader Go: %v", err)
		}
	}
	if err := n.Go(func(context.Context) error {
		for i := range 40 {
			if i%2 == 0 {
				_ = router.updateCompatMounts([]CompatMount{
					{Name: "a", Prefix: "/compat/b", Handler: a},
					{Name: "b", Prefix: "/compat/a", Handler: b},
				})
				_ = router.updateRuntime(RuntimeUpdate{CORSAllowOrigin: "https://ui.example", EnableMetrics: true})
			} else {
				_ = router.updateCompatMounts([]CompatMount{
					{Name: "a", Prefix: "/compat/a", Handler: a},
					{Name: "b", Prefix: "/compat/b", Handler: b},
				})
				_ = router.updateRuntime(RuntimeUpdate{CORSAllowOrigin: "*", EnablePprof: true})
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("nursery writer Go: %v", err)
	}
	if err := n.Close(); err != nil {
		t.Fatalf("nursery Close: %v", err)
	}
}
