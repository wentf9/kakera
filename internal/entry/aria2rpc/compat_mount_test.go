package aria2rpc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
)

type fakeValidatableHandler struct {
	valid bool
	tag   string
}

func (h *fakeValidatableHandler) IsValid() bool {
	return h != nil && h.valid
}

func (h *fakeValidatableHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Handler", h.tag)
	w.Header().Set("X-Path", r.URL.Path)
	w.Header().Set("X-RawPath", r.URL.RawPath)
	w.Header().Set("X-Query", r.URL.RawQuery)
	w.WriteHeader(http.StatusOK)
}

func tagHandler(tag string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Handler", tag)
		w.Header().Set("X-Path", r.URL.Path)
		w.Header().Set("X-RawPath", r.URL.RawPath)
		w.Header().Set("X-Query", r.URL.RawQuery)
		w.WriteHeader(http.StatusOK)
	})
}

func doReq(t *testing.T, h http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestCompatMount_ValidationAndTypedNilGuards(t *testing.T) {
	defer goleak.VerifyNone(t)
	fb := newFakeBackend(t)

	badPrefixes := []string{
		"qb",
		"/qb/",
		"/qb//sub",
		"/qb/../x",
		"/qb/.",
		"/qb bad",
		"/qb;x",
		"/qb?x",
		"/qb\n",
		"/jsonrpc",
		"/jsonrpc/sub",
		"/healthz",
		"/metrics",
		"/debug",
		"/debug/pprof",
		"/api",
		"/api/v2",
		"/API/sub",
		"/" + string(make([]byte, 129)),
	}
	for _, bad := range badPrefixes {
		if _, err := newServerWithBackend(Config{
			Compat: &CompatMount{QBittorrentPrefix: bad, QBittorrent: tagHandler("qb")},
		}, fb); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("bad QBittorrentPrefix %q err = %v, want ErrInvalidConfig", bad, err)
		}
		if _, err := newServerWithBackend(Config{
			Compat: &CompatMount{TransmissionPrefix: bad, Transmission: tagHandler("tr")},
		}, fb); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("bad TransmissionPrefix %q err = %v, want ErrInvalidConfig", bad, err)
		}
	}

	// Colliding mount paths: qbPrefix="/transmission/rpc" -> /transmission/rpc/api/v2 under trPrefix="" -> /transmission/rpc!
	if _, err := newServerWithBackend(Config{
		Compat: &CompatMount{
			QBittorrentPrefix:  "/transmission/rpc",
			QBittorrent:        tagHandler("qb"),
			TransmissionPrefix: "",
			Transmission:       tagHandler("tr"),
		},
	}, fb); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("overlapping mounts err = %v, want ErrInvalidConfig", err)
	}

	// Typed-nil and invalid IsValid() handlers must be safely ignored (treated as nil, zero panic).
	var typedNilFunc http.HandlerFunc
	var typedNilMux *http.ServeMux
	var typedNilValidatable *fakeValidatableHandler
	invalidValidatable := &fakeValidatableHandler{valid: false, tag: "bad"}

	srv, err := newServerWithBackend(Config{
		WebUI: tagHandler("webui"),
		Compat: &CompatMount{
			QBittorrent:  typedNilFunc,
			Transmission: typedNilMux,
		},
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend typed-nil: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	if rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v2/app/version"); rec.Code != http.StatusNotFound {
		t.Fatalf("typed-nil qB status = %d, want 404", rec.Code)
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/transmission/rpc"); rec.Header().Get("X-Handler") != "webui" {
		t.Fatalf("typed-nil tr fell through to %q, want webui", rec.Header().Get("X-Handler"))
	}

	srv.SetCompat(&CompatMount{QBittorrent: typedNilValidatable, Transmission: invalidValidatable})
	if rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v2/app/version"); rec.Code != http.StatusNotFound {
		t.Fatalf("typed-nil validatable qB status = %d, want 404", rec.Code)
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/transmission/rpc"); rec.Header().Get("X-Handler") != "webui" {
		t.Fatalf("invalid validatable tr fell through to %q, want webui", rec.Header().Get("X-Handler"))
	}
}

func TestCompatMount_DefaultPrefixesWithAndWithoutNativeAPI(t *testing.T) {
	defer goleak.VerifyNone(t)
	fb := newFakeBackend(t)

	// Without NativeAPI: qB endpoints under /api/v2/{auth,app,torrents,transfer,sync}/ must still work!
	srvNoNative, err := newServerWithBackend(Config{
		WebUI: tagHandler("webui"),
		Compat: &CompatMount{
			QBittorrent:  tagHandler("qb"),
			Transmission: tagHandler("tr"),
		},
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srvNoNative.Shutdown(context.Background()) }()

	for _, p := range []string{
		"/api/v2/auth/login",
		"/api/v2/app/version",
		"/api/v2/torrents/info?filter=all",
		"/api/v2/transfer/info",
		"/api/v2/sync/maindata?rid=1",
	} {
		rec := doReq(t, srvNoNative.Handler(), http.MethodGet, p)
		if rec.Code != http.StatusOK || rec.Header().Get("X-Handler") != "qb" {
			t.Fatalf("default qB %s without NativeAPI: code=%d handler=%q", p, rec.Code, rec.Header().Get("X-Handler"))
		}
	}
	if rec := doReq(t, srvNoNative.Handler(), http.MethodGet, "/api/v2/tasks"); rec.Code != http.StatusNotFound {
		t.Fatalf("native path without NativeAPI code=%d, want 404", rec.Code)
	}

	// With NativeAPI: native /api/v2/* routes stay on NativeAPI while qB sub-routes go to qB.
	srvNoNative.SetNativeAPI(tagHandler("native"))
	for _, p := range []string{"/api/v2/tasks", "/api/v2/config", "/api/v2/events", "/metrics", "/debug/pprof/"} {
		rec := doReq(t, srvNoNative.Handler(), http.MethodGet, p)
		if rec.Code != http.StatusOK || rec.Header().Get("X-Handler") != "native" {
			t.Fatalf("native route %s: code=%d handler=%q", p, rec.Code, rec.Header().Get("X-Handler"))
		}
	}
	if rec := doReq(t, srvNoNative.Handler(), http.MethodGet, "/healthz"); rec.Code != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", rec.Code)
	}

	// Transmission default prefix matches /transmission/rpc and /transmission/rpc/, non-matching goes to WebUI.
	for _, p := range []string{"/transmission/rpc", "/transmission/rpc/"} {
		rec := doReq(t, srvNoNative.Handler(), http.MethodPost, p)
		if rec.Code != http.StatusOK || rec.Header().Get("X-Handler") != "tr" || rec.Header().Get("X-Path") != p {
			t.Fatalf("default tr %s: code=%d handler=%q path=%q", p, rec.Code, rec.Header().Get("X-Handler"), rec.Header().Get("X-Path"))
		}
	}
	for _, p := range []string{"/", "/index.html", "/transmission/rpc/extra", "/transmission"} {
		rec := doReq(t, srvNoNative.Handler(), http.MethodGet, p)
		if rec.Header().Get("X-Handler") != "webui" {
			t.Fatalf("non-tr path %s routed to %q, want webui", p, rec.Header().Get("X-Handler"))
		}
	}
}

func TestCompatMount_CustomPrefixesAndStripPrefix(t *testing.T) {
	defer goleak.VerifyNone(t)
	fb := newFakeBackend(t)

	srv, err := newServerWithBackend(Config{
		WebUI:     tagHandler("webui"),
		NativeAPI: tagHandler("native"),
		Compat: &CompatMount{
			QBittorrentPrefix:  "/qb",
			QBittorrent:        tagHandler("qb"),
			TransmissionPrefix: "/tr/v1",
			Transmission:       tagHandler("tr"),
		},
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	// Custom qB prefix strips /qb and forwards query + sub-path.
	rec := doReq(t, srv.Handler(), http.MethodGet, "/qb/api/v2/torrents/info?filter=seeding")
	if rec.Header().Get("X-Handler") != "qb" || rec.Header().Get("X-Path") != "/api/v2/torrents/info" || rec.Header().Get("X-Query") != "filter=seeding" {
		t.Fatalf("prefixed qB: handler=%q path=%q query=%q", rec.Header().Get("X-Handler"), rec.Header().Get("X-Path"), rec.Header().Get("X-Query"))
	}
	// Unprefixed /api/v2/torrents/info falls through to NativeAPI when qB has a custom prefix.
	if rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v2/torrents/info"); rec.Header().Get("X-Handler") != "native" {
		t.Fatalf("unprefixed qB path with custom prefix routed to %q, want native", rec.Header().Get("X-Handler"))
	}
	// Prefix boundary check (/qb2 must NOT match /qb) and non-qB sub-path (/qb/api/v2/tasks) fall through to WebUI.
	for _, p := range []string{"/qb2/api/v2/app/version", "/qb/api/v2/tasks"} {
		if rec := doReq(t, srv.Handler(), http.MethodGet, p); rec.Header().Get("X-Handler") != "webui" {
			t.Fatalf("non-matching %s routed to %q, want webui", p, rec.Header().Get("X-Handler"))
		}
	}

	// Custom TR prefix strips /tr/v1 on both /transmission/rpc and /transmission/rpc/.
	for _, p := range []string{"/tr/v1/transmission/rpc", "/tr/v1/transmission/rpc/"} {
		want := p[len("/tr/v1"):]
		rec := doReq(t, srv.Handler(), http.MethodPost, p)
		if rec.Header().Get("X-Handler") != "tr" || rec.Header().Get("X-Path") != want {
			t.Fatalf("prefixed tr %s: handler=%q path=%q want=%q", p, rec.Header().Get("X-Handler"), rec.Header().Get("X-Path"), want)
		}
	}
	// Unprefixed /transmission/rpc falls through to WebUI when TR has custom prefix.
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/transmission/rpc"); rec.Header().Get("X-Handler") != "webui" {
		t.Fatalf("unprefixed tr with custom prefix routed to %q, want webui", rec.Header().Get("X-Handler"))
	}

	// Encoded RawPath mismatch (/%71b/...) must fail closed (not match /qb).
	req := httptest.NewRequest(http.MethodGet, "/qb/api/v2/app/version", nil)
	req.URL.RawPath = "/%71b/api/v2/app/version"
	encRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(encRec, req)
	if encRec.Header().Get("X-Handler") != "webui" {
		t.Fatalf("encoded prefix mismatch routed to %q, want webui", encRec.Header().Get("X-Handler"))
	}
}

func TestCompatMount_HotSwapConcurrencyAndPostShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)
	fb := newFakeBackend(t)

	srv, err := newServerWithBackend(Config{
		WebUI:     tagHandler("webui"),
		NativeAPI: tagHandler("native"),
		Compat: &CompatMount{
			QBittorrent:  tagHandler("qb-v1"),
			Transmission: tagHandler("tr-v1"),
		},
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}

	// Invalid SetCompat is ignored without clobbering active table.
	srv.SetCompat(&CompatMount{QBittorrentPrefix: "/api/bad", QBittorrent: tagHandler("bad")})
	if rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v2/app/version"); rec.Header().Get("X-Handler") != "qb-v1" {
		t.Fatalf("invalid SetCompat clobbered active handler: got %q", rec.Header().Get("X-Handler"))
	}

	// Concurrent -race hot-swap reads and writes via conc.RunWait.
	runConcurrentCompatSwap(t, srv)

	// SetCompat(nil) disables both compat mounts.
	srv.SetCompat(nil)
	if rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v2/app/version"); rec.Header().Get("X-Handler") != "native" {
		t.Fatalf("after SetCompat(nil) qB routed to %q, want native", rec.Header().Get("X-Handler"))
	}
	if rec := doReq(t, srv.Handler(), http.MethodPost, "/transmission/rpc"); rec.Header().Get("X-Handler") != "webui" {
		t.Fatalf("after SetCompat(nil) tr routed to %q, want webui", rec.Header().Get("X-Handler"))
	}

	// Re-mount, shut down, verify compat is cleared and subsequent SetCompat is ignored.
	srv.SetCompat(&CompatMount{QBittorrent: tagHandler("qb-final"), Transmission: tagHandler("tr-final")})
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v2/app/version"); rec.Header().Get("X-Handler") != "native" {
		t.Fatalf("post-Shutdown qB routed to %q, want native", rec.Header().Get("X-Handler"))
	}
	srv.SetCompat(&CompatMount{QBittorrent: tagHandler("qb-after-close")})
	if rec := doReq(t, srv.Handler(), http.MethodGet, "/api/v2/app/version"); rec.Header().Get("X-Handler") != "native" {
		t.Fatalf("post-Shutdown SetCompat took effect: got %q", rec.Header().Get("X-Handler"))
	}

	// Zero-value Server.SetCompat is a safe no-op.
	var zero Server
	zero.SetCompat(&CompatMount{QBittorrent: tagHandler("noop")})
}

func runConcurrentCompatSwap(t *testing.T, srv *Server) {
	t.Helper()
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for range 4 {
			if err := n.Go(func(context.Context) error {
				for range 50 {
					_ = doReq(t, srv.Handler(), http.MethodGet, "/api/v2/app/version")
					_ = doReq(t, srv.Handler(), http.MethodGet, "/qb/api/v2/app/version")
					_ = doReq(t, srv.Handler(), http.MethodPost, "/transmission/rpc")
					_ = doReq(t, srv.Handler(), http.MethodPost, "/tr/transmission/rpc")
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return n.Go(func(context.Context) error {
			for i := range 50 {
				switch i % 3 {
				case 0:
					srv.SetCompat(nil)
				case 1:
					srv.SetCompat(&CompatMount{
						QBittorrentPrefix:  "/qb",
						QBittorrent:        tagHandler("qb-v2"),
						TransmissionPrefix: "/tr",
						Transmission:       tagHandler("tr-v2"),
					})
				default:
					srv.SetCompat(&CompatMount{
						QBittorrent:  tagHandler("qb-v3"),
						Transmission: tagHandler("tr-v3"),
					})
				}
			}
			return nil
		})
	}); err != nil {
		t.Fatalf("conc.RunWait: %v", err)
	}
}
