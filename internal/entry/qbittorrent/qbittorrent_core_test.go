package qbittorrent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

func newTestHandler(t *testing.T, cfg Config) *Handler {
	t.Helper()
	fb := &fakeQBBackend{}
	if cfg.PathPrefix == "" {
		cfg.PathPrefix = DefaultPathPrefix
	}
	if cfg.GlobalConfig == nil {
		cfg.GlobalConfig = fb
	}
	h, err := newHandlerWithBackend(cfg, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	return h
}

func doLogin(h http.Handler, remoteAddr, user, pass string) *httptest.ResponseRecorder {
	form := url.Values{"username": {user}, "password": {pass}}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/auth/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = remoteAddr
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func findCookie(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestNewHandler_ValidationAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	if _, err := NewHandler(Config{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewHandler(nil Engine) err = %v, want ErrInvalidConfig", err)
	}
	var zeroEng engine.Engine
	if _, err := NewHandler(Config{Engine: &zeroEng}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewHandler(zero Engine) err = %v, want ErrInvalidConfig", err)
	}
	if _, err := newHandlerWithBackend(Config{}, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil backend err = %v, want ErrInvalidConfig", err)
	}
	if _, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix, MaxBodyBytes: -1}, &fakeQBBackend{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("negative MaxBodyBytes err = %v, want ErrInvalidConfig", err)
	}
	if _, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix, CORSAllowOrigin: "https://a\r\nb"}, &fakeQBBackend{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("control-char CORS err = %v, want ErrInvalidConfig", err)
	}

	var nilH *Handler
	var zeroH Handler
	if nilH.IsValid() || zeroH.IsValid() {
		t.Fatal("nil/zero Handler must not be valid")
	}
	if err := nilH.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("nil UpdateRuntime err = %v, want ErrHandlerInvalid", err)
	}
	if err := zeroH.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("zero UpdateRuntime err = %v, want ErrHandlerInvalid", err)
	}
	if err := nilH.Shutdown(context.Background()); err != nil {
		t.Fatalf("nil Shutdown err = %v", err)
	}
	if err := zeroH.Shutdown(context.Background()); err != nil {
		t.Fatalf("zero Shutdown err = %v", err)
	}
	rec := httptest.NewRecorder()
	zeroH.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/app/version", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("zero ServeHTTP status = %d, want 503", rec.Code)
	}
}

func TestMapEngineError_All20SentinelsPrecedenceAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	if st, msg := MapEngineError(nil); st != 0 || msg != "" {
		t.Fatalf("MapEngineError(nil) = (%d, %q), want (0, \"\")", st, msg)
	}

	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantSubstr string
	}{
		{"ErrEngineClosed", engine.ErrEngineClosed, http.StatusServiceUnavailable, "engine closed"},
		{"ErrInvalidChecksum", engine.ErrInvalidChecksum, http.StatusBadRequest, "invalid checksum"},
		{"ErrInvalidTaskID", engine.ErrInvalidTaskID, http.StatusBadRequest, "invalid task id"},
		{"ErrNotInterruptible", engine.ErrNotInterruptible, http.StatusConflict, "not interruptible"},
		{"ErrInsufficientSpace", engine.ErrInsufficientSpace, http.StatusInsufficientStorage, "insufficient disk space"},
		{"ErrPermissionDenied", engine.ErrPermissionDenied, http.StatusForbidden, "permission denied"},
		{"ErrChecksumMismatch", engine.ErrChecksumMismatch, http.StatusUnprocessableEntity, "checksum mismatch"},
		{"ErrFileConflict", engine.ErrFileConflict, http.StatusConflict, "destination file conflict"},
		{"ErrSourceChanged", engine.ErrSourceChanged, http.StatusPreconditionFailed, "remote source changed"},
		{"ErrLinkExpired", engine.ErrLinkExpired, http.StatusGone, "remote link expired"},
		{"ErrRemoteFatal", engine.ErrRemoteFatal, http.StatusBadGateway, "fatal remote error"},
		{"ErrRemoteTransient", engine.ErrRemoteTransient, http.StatusServiceUnavailable, "transient remote error"},
		{"ErrUnsupportedProtocol", engine.ErrUnsupportedProtocol, http.StatusUnprocessableEntity, "unsupported protocol"},
		{"ErrInvalidURI", engine.ErrInvalidURI, http.StatusBadRequest, "invalid uri"},
		{"ErrInvalidPath", engine.ErrInvalidPath, http.StatusBadRequest, "invalid path"},
		{"ErrDuplicateTask", engine.ErrDuplicateTask, http.StatusConflict, "duplicate task"},
		{"ErrCategoryExists", engine.ErrCategoryExists, http.StatusConflict, "category already exists"},
		{"ErrNotFound", engine.ErrNotFound, http.StatusNotFound, "not found"},
		{"ErrIllegalState", engine.ErrIllegalState, http.StatusConflict, "illegal state"},
		{"ErrInvalidConfig", engine.ErrInvalidConfig, http.StatusBadRequest, "invalid config"},
		{"ErrInvalidOption", engine.ErrInvalidOption, http.StatusBadRequest, "invalid option"},
		{"ErrConfigBridgeClosed", compat.ErrConfigBridgeClosed, http.StatusServiceUnavailable, "config bridge closed"},
		{"ErrConfigForbidden", compat.ErrConfigForbidden, http.StatusForbidden, "forbidden"},
		{"ErrConfigReadOnly", compat.ErrConfigReadOnly, http.StatusForbidden, "read-only"},
		{"ErrConfigLocked", compat.ErrConfigLocked, http.StatusConflict, "config locked"},
		{"ErrConfigInvalid", compat.ErrConfigInvalid, http.StatusBadRequest, "invalid config"},
		{"ErrConfigInvalidPath", compat.ErrConfigInvalidPath, http.StatusBadRequest, "invalid path"},
		{"ErrUnauthorized", ErrUnauthorized, http.StatusUnauthorized, "unauthorized"},
		{"ErrForbidden", ErrForbidden, http.StatusForbidden, "Forbidden"},
		{"ErrBadRequest", ErrBadRequest, http.StatusBadRequest, "bad request"},
		{"ErrHandlerClosed", ErrHandlerClosed, http.StatusServiceUnavailable, "service unavailable"},
		{"ErrHandlerInvalid", ErrHandlerInvalid, http.StatusServiceUnavailable, "service unavailable"},
		{"DeadlineExceeded", context.DeadlineExceeded, http.StatusGatewayTimeout, "timed out"},
		{"Canceled", context.Canceled, http.StatusRequestTimeout, "canceled"},
		{"Unknown", errors.New("boom"), http.StatusInternalServerError, "internal error"},
	}
	for _, tc := range cases {
		st, msg := MapEngineError(tc.err)
		if st != tc.wantStatus || !strings.Contains(msg, tc.wantSubstr) {
			t.Errorf("%s: got (%d, %q), want (%d, contains %q)", tc.name, st, msg, tc.wantStatus, tc.wantSubstr)
		}
	}

	// Precedence: ErrEngineClosed beats context.Canceled and context.DeadlineExceeded.
	if st, _ := MapEngineError(errors.Join(context.Canceled, engine.ErrEngineClosed)); st != http.StatusServiceUnavailable {
		t.Fatalf("ErrEngineClosed + Canceled = %d, want 503", st)
	}
	if st, _ := MapEngineError(errors.Join(context.DeadlineExceeded, engine.ErrEngineClosed)); st != http.StatusServiceUnavailable {
		t.Fatalf("ErrEngineClosed + DeadlineExceeded = %d, want 503", st)
	}
	// Narrow sentinel beats broad sentinel.
	if _, msg := MapEngineError(errors.Join(engine.ErrInvalidOption, engine.ErrInvalidChecksum)); !strings.Contains(msg, "invalid checksum") {
		t.Fatalf("narrow sentinel precedence lost: %q", msg)
	}

	// Redaction strips passkey/token/cookie from error messages.
	const secretPasskey = "deadbeefcafebabe9988776655443322"
	secretErr := fmt.Errorf("%w: https://pt.example/announce?passkey=%s Authorization: Bearer my-secret-tok", engine.ErrRemoteFatal, secretPasskey)
	_, redacted := MapEngineError(secretErr)
	if strings.Contains(redacted, secretPasskey) || strings.Contains(redacted, "my-secret-tok") || !strings.Contains(redacted, redact.Placeholder) {
		t.Fatalf("MapEngineError leaked secrets: %q", redacted)
	}
}

func TestSessionStore_SlidingTTLExpiryAndEviction(t *testing.T) {
	defer goleak.VerifyNone(t)

	now := time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)
	store := newSessionStore(time.Hour, 2, func() time.Time { return now })

	if store.Validate("") {
		t.Fatal("empty SID must not validate")
	}
	sid1, err := store.Issue()
	if err != nil || len(sid1) != 64 {
		t.Fatalf("Issue() = (%q, %v), want 64-char hex", sid1, err)
	}
	now = now.Add(30 * time.Minute)
	if !store.Validate(sid1) {
		t.Fatal("sid1 should be valid before TTL and slide expiry")
	}
	// Sliding TTL extended sid1 to t+90m.
	now = now.Add(45 * time.Minute)
	if !store.Validate(sid1) {
		t.Fatal("sid1 should remain valid after sliding TTL extension")
	}
	// Advance past full TTL without activity -> expires.
	now = now.Add(time.Hour)
	if store.Validate(sid1) {
		t.Fatal("sid1 must expire after idle TTL")
	}

	// Capacity eviction drops oldest expiry.
	sA, _ := store.Issue()
	now = now.Add(time.Minute)
	sB, _ := store.Issue()
	now = now.Add(time.Minute)
	sC, _ := store.Issue()
	if store.Validate(sA) || !store.Validate(sB) || !store.Validate(sC) {
		t.Fatal("capacity eviction must evict oldest session sA and retain sB/sC")
	}
	store.Delete(sB)
	if store.Validate(sB) {
		t.Fatal("Delete must invalidate sB")
	}
	store.ClearAll()
	if store.Validate(sC) {
		t.Fatal("ClearAll must invalidate all sessions")
	}
}

func TestAuthLoginLogoutMiddleware(t *testing.T) {
	defer goleak.VerifyNone(t)

	now := time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)
	h := newTestHandler(t, Config{
		Credentials: compat.Credentials{
			Username: "admin",
			Password: secret.New("qb-secret"),
		},
		PathPrefix:      "/compat/qb",
		CORSAllowOrigin: "https://sonarr.local",
		Clock:           func() time.Time { return now },
	})

	// Unauthenticated protected route -> 403 Forbidden.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/app/version", nil))
	if rec.Code != http.StatusForbidden || rec.Body.String() != "Forbidden" {
		t.Fatalf("unauth protected = (%d, %q), want (403, Forbidden)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "https://sonarr.local" {
		t.Fatalf("missing CORS origin header: %+v", rec.Header())
	}

	// CORS preflight OPTIONS -> 204.
	optRec := httptest.NewRecorder()
	h.ServeHTTP(optRec, httptest.NewRequest(http.MethodOptions, "/api/v2/app/version", nil))
	if optRec.Code != http.StatusNoContent || optRec.Header().Get("Access-Control-Allow-Methods") == "" {
		t.Fatalf("OPTIONS = (%d, %+v)", optRec.Code, optRec.Header())
	}

	// Wrong password -> 200 Fails. without SID cookie.
	badRec := doLogin(h, "192.0.2.10:1234", "admin", "wrong")
	if badRec.Code != http.StatusOK || badRec.Body.String() != "Fails." || findCookie(badRec, "SID") != nil {
		t.Fatalf("bad login = (%d, %q, cookie=%v)", badRec.Code, badRec.Body.String(), findCookie(badRec, "SID"))
	}

	// Valid login -> 200 Ok. + HttpOnly SameSite=Strict Path=/compat/qb/ cookie.
	okRec := doLogin(h, "192.0.2.10:1234", "admin", "qb-secret")
	sidCookie := findCookie(okRec, "SID")
	if okRec.Code != http.StatusOK || okRec.Body.String() != "Ok." || sidCookie == nil {
		t.Fatalf("valid login = (%d, %q, cookie=%v)", okRec.Code, okRec.Body.String(), sidCookie)
	}
	if !sidCookie.HttpOnly || sidCookie.SameSite != http.SameSiteStrictMode || sidCookie.Path != "/compat/qb/" || sidCookie.Secure {
		t.Fatalf("unexpected cookie attributes: %+v", sidCookie)
	}

	// Authenticated request passes middleware and reaches /api/v2/app/version.
	authReq := httptest.NewRequest(http.MethodGet, "/api/v2/app/version", nil)
	authReq.AddCookie(&http.Cookie{Name: "SID", Value: sidCookie.Value})
	authRec := httptest.NewRecorder()
	h.ServeHTTP(authRec, authReq)
	if authRec.Code != http.StatusOK || authRec.Body.String() != QBVersion {
		t.Fatalf("authenticated route = (%d, %q), want (200, %q)", authRec.Code, authRec.Body.String(), QBVersion)
	}

	// Logout clears cookie and invalidates SID.
	logoutReq := httptest.NewRequest(http.MethodPost, "/api/v2/auth/logout", nil)
	logoutReq.AddCookie(&http.Cookie{Name: "SID", Value: sidCookie.Value})
	logoutRec := httptest.NewRecorder()
	h.ServeHTTP(logoutRec, logoutReq)
	cleared := findCookie(logoutRec, "SID")
	if logoutRec.Code != http.StatusOK || cleared == nil || cleared.MaxAge != -1 || cleared.Path != "/compat/qb/" {
		t.Fatalf("logout = (%d, cookie=%+v)", logoutRec.Code, cleared)
	}

	afterLogout := httptest.NewRecorder()
	h.ServeHTTP(afterLogout, authReq)
	if afterLogout.Code != http.StatusForbidden {
		t.Fatalf("post-logout request status = %d, want 403", afterLogout.Code)
	}
}

func TestAuthIPBanAndRotation(t *testing.T) {
	defer goleak.VerifyNone(t)

	now := time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)
	h := newTestHandler(t, Config{
		Credentials:  compat.Credentials{Username: "admin", Password: secret.New("pass1")},
		Clock:        func() time.Time { return now },
		MaxBodyBytes: 128,
	})

	// 5 failures trigger IP ban; 6th attempt gets 403 even with right password.
	for range compat.DefaultMaxAuthFailures {
		rec := doLogin(h, "198.51.100.7:5000", "admin", "bad")
		if rec.Code != http.StatusOK || rec.Body.String() != "Fails." {
			t.Fatalf("failure login = (%d, %q), want (200, Fails.)", rec.Code, rec.Body.String())
		}
	}
	bannedRec := doLogin(h, "198.51.100.7:5000", "admin", "pass1")
	if bannedRec.Code != http.StatusForbidden {
		t.Fatalf("banned login status = %d, want 403", bannedRec.Code)
	}
	// After 5m ban expires, login succeeds.
	now = now.Add(compat.DefaultAuthBanDuration)
	okRec := doLogin(h, "198.51.100.7:5000", "admin", "pass1")
	sid := findCookie(okRec, "SID")
	if okRec.Code != http.StatusOK || sid == nil {
		t.Fatalf("post-expiry login failed: (%d, %q)", okRec.Code, okRec.Body.String())
	}

	// UpdateRuntime with same credentials keeps SID active while updating CORS/cookiePath.
	if err := h.UpdateRuntime(RuntimeUpdate{
		Credentials:     compat.Credentials{Username: "admin", Password: secret.New("pass1")},
		PathPrefix:      "/arr",
		CORSAllowOrigin: "*",
	}); err != nil {
		t.Fatalf("UpdateRuntime(same creds): %v", err)
	}
	checkReq := httptest.NewRequest(http.MethodGet, "/api/v2/app/version", nil)
	checkReq.AddCookie(&http.Cookie{Name: "SID", Value: sid.Value})
	checkRec := httptest.NewRecorder()
	h.ServeHTTP(checkRec, checkReq)
	if checkRec.Code != http.StatusOK || checkRec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("same-cred reload broke SID or CORS: (%d, %+v)", checkRec.Code, checkRec.Header())
	}

	// UpdateRuntime with rotated password invalidates SID immediately.
	if err := h.UpdateRuntime(RuntimeUpdate{
		Credentials: compat.Credentials{Username: "admin", Password: secret.New("pass2")},
		PathPrefix:  DefaultPathPrefix,
	}); err != nil {
		t.Fatalf("UpdateRuntime(rotated creds): %v", err)
	}
	afterRot := httptest.NewRecorder()
	h.ServeHTTP(afterRot, checkReq)
	if afterRot.Code != http.StatusForbidden {
		t.Fatalf("SID survived password rotation: status=%d, want 403", afterRot.Code)
	}

	// Oversized login body rejected with 400 and invalid CORS rejected cleanly.
	bigRec := doLogin(h, "127.0.0.1:1234", "admin", strings.Repeat("x", 256))
	if bigRec.Code != http.StatusBadRequest {
		t.Fatalf("oversized login status = %d, want 400", bigRec.Code)
	}
	if err := h.UpdateRuntime(RuntimeUpdate{PathPrefix: DefaultPathPrefix, CORSAllowOrigin: "bad\norigin"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("bad CORS UpdateRuntime err = %v, want ErrInvalidConfig", err)
	}
}

func TestAuthNoAuthTLSAndShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)

	h := newTestHandler(t, Config{
		Credentials: compat.Credentials{Username: "admin", Password: secret.New("pass1")},
	})

	// Shutdown is idempotent, invalidates handler, and fails closed on resolveCallerAuth.
	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown(1): %v", err)
	}
	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown(2): %v", err)
	}
	if h.IsValid() {
		t.Fatal("post-Shutdown handler must be invalid")
	}
	if authed, err := h.resolveCallerAuth(httptest.NewRequest(http.MethodGet, "/api/v2/app/version", nil)); authed || !errors.Is(err, ErrForbidden) {
		t.Fatalf("post-Shutdown resolveCallerAuth = (%v, %v), want (false, ErrForbidden)", authed, err)
	}
	if err := h.UpdateRuntime(RuntimeUpdate{PathPrefix: DefaultPathPrefix}); !errors.Is(err, ErrHandlerClosed) {
		t.Fatalf("post-Shutdown UpdateRuntime err = %v, want ErrHandlerClosed", err)
	}
	closedRec := httptest.NewRecorder()
	h.ServeHTTP(closedRec, httptest.NewRequest(http.MethodGet, "/api/v2/app/version", nil))
	if closedRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("post-Shutdown ServeHTTP status = %d, want 503", closedRec.Code)
	}

	// No-auth mode: protected routes pass without SID AND login still issues SID + "Ok.".
	noAuthH := newTestHandler(t, Config{Credentials: compat.Credentials{Username: "admin"}})
	noAuthRec := httptest.NewRecorder()
	noAuthH.ServeHTTP(noAuthRec, httptest.NewRequest(http.MethodGet, "/api/v2/app/version", nil))
	if noAuthRec.Code != http.StatusOK || noAuthRec.Body.String() != QBVersion {
		t.Fatalf("no-auth protected = (%d, %q), want (200, %q)", noAuthRec.Code, noAuthRec.Body.String(), QBVersion)
	}
	noAuthLogin := doLogin(noAuthH, "127.0.0.1:9999", "", "")
	if noAuthLogin.Code != http.StatusOK || noAuthLogin.Body.String() != "Ok." || findCookie(noAuthLogin, "SID") == nil {
		t.Fatalf("no-auth login = (%d, %q, cookie=%v)", noAuthLogin.Code, noAuthLogin.Body.String(), findCookie(noAuthLogin, "SID"))
	}

	// TLS login sets Secure attribute on SID cookie (using httptest.NewTLSServer without importing crypto/tls).
	tlsSrv := httptest.NewTLSServer(noAuthH)
	defer func() {
		tlsSrv.Client().CloseIdleConnections()
		tlsSrv.Close()
	}()
	resp, err := tlsSrv.Client().PostForm(tlsSrv.URL+"/api/v2/auth/login", url.Values{"username": {"admin"}, "password": {""}})
	if err != nil {
		t.Fatalf("TLS login request failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	var tlsSID *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "SID" {
			tlsSID = c
		}
	}
	if tlsSID == nil || !tlsSID.Secure || !tlsSID.HttpOnly {
		t.Fatalf("TLS SID cookie missing Secure/HttpOnly: %+v", tlsSID)
	}
}

func TestPathPrefixValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	badPrefixes := []string{
		"/",
		"   ",
		"/qb/",
		"qb",
		"/kakera",
		"/kakera/qb",
		"/healthz",
		"/metrics",
		"/debug/qb",
		"/qb bad",
		"/qb\tbad",
		"/qb\r\nSet-Cookie: a=1",
		"/qb\x00",
		"/qb\x7f",
		"/qb;Secure",
		"/qb?a=1",
		"/qb#frag",
		`/qb\bad`,
		"/qb/../admin",
		"/qb/./a",
		"/qb//a",
		"//",
	}
	h := newTestHandler(t, Config{PathPrefix: DefaultPathPrefix})
	for _, bad := range badPrefixes {
		if _, err := newHandlerWithBackend(Config{PathPrefix: bad}, &fakeQBBackend{}); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("newHandlerWithBackend(PathPrefix=%q) err = %v, want ErrInvalidConfig", bad, err)
		}
		if err := h.UpdateRuntime(RuntimeUpdate{PathPrefix: bad}); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("UpdateRuntime(PathPrefix=%q) err = %v, want ErrInvalidConfig", bad, err)
		}
	}
	for _, good := range []string{"", "/qb", "/arr/qb", "/compat/qbittorrent", DefaultPathPrefix} {
		if err := h.UpdateRuntime(RuntimeUpdate{PathPrefix: good}); err != nil {
			t.Errorf("UpdateRuntime(PathPrefix=%q) unexpected err: %v", good, err)
		}
	}

	// Empty PathPrefix scopes the SID cookie strictly to /api/v2/.
	unprefixed := newTestHandler(t, Config{
		Credentials: compat.Credentials{Username: "admin", Password: secret.New("qb-secret")},
		PathPrefix:  "",
	})
	rec := doLogin(unprefixed, "192.0.2.20:1234", "admin", "qb-secret")
	sid := findCookie(rec, "SID")
	if rec.Code != http.StatusOK || sid == nil || sid.Path != "/api/v2/" {
		t.Fatalf("unprefixed login cookie = (%d, %+v), want Path=/api/v2/", rec.Code, sid)
	}
}

func runConcurrentLogins(t *testing.T, h *Handler, ipPrefix, pass string, raceAction func()) []string {
	t.Helper()
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	var mu sync.Mutex
	var sids []string
	for i := range 8 {
		ip := fmt.Sprintf("%s.%d:5000", ipPrefix, i+1)
		if goErr := nursery.Go(func(context.Context) error {
			for range 40 {
				rec := doLogin(h, ip, "admin", pass)
				if c := findCookie(rec, "SID"); c != nil {
					mu.Lock()
					sids = append(sids, c.Value)
					mu.Unlock()
				}
			}
			return nil
		}); goErr != nil {
			t.Fatalf("nursery.Go: %v", goErr)
		}
	}
	raceAction()
	_ = nursery.Close()
	return sids
}

func TestConcurrentLoginAndCredentialRotation_NoStaleSID(t *testing.T) {
	defer goleak.VerifyNone(t)

	h := newTestHandler(t, Config{
		Credentials: compat.Credentials{Username: "admin", Password: secret.New("old-pass")},
	})
	oldSIDs := runConcurrentLogins(t, h, "198.51.100", "old-pass", func() {
		if err := h.UpdateRuntime(RuntimeUpdate{
			Credentials: compat.Credentials{Username: "admin", Password: secret.New("new-pass")},
			PathPrefix:  DefaultPathPrefix,
		}); err != nil {
			t.Errorf("UpdateRuntime: %v", err)
		}
	})
	for _, sid := range oldSIDs {
		if h.sessions.Validate(sid) {
			t.Fatalf("stale SID from pre-rotation login survived UpdateRuntime")
		}
	}

	shutdownSIDs := runConcurrentLogins(t, h, "203.0.113", "new-pass", func() {
		if err := h.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	})
	for _, sid := range shutdownSIDs {
		if h.sessions.Validate(sid) {
			t.Fatalf("SID issued during concurrent Shutdown survived ClearAll")
		}
	}
}
