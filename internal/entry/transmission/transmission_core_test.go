package transmission

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
	"go.uber.org/goleak"
)

type stubBackend struct{ valid bool }

func (s stubBackend) IsValid() bool { return s.valid }

func (s stubBackend) Search(context.Context, engine.TaskFilter) (engine.SearchResult, error) {
	return engine.SearchResult{}, nil
}

func (s stubBackend) Get(context.Context, task.TaskID) (*task.Task, error) {
	return nil, engine.ErrNotFound
}

func (s stubBackend) FindByInfoHash(context.Context, task.InfoHash) ([]*task.Task, error) {
	return nil, nil
}

func (s stubBackend) GlobalOptions(context.Context) (engine.GlobalRuntimeSnapshot, error) {
	return engine.GlobalRuntimeSnapshot{}, nil
}

func (s stubBackend) GlobalStat(context.Context) (engine.GlobalStat, error) {
	return engine.GlobalStat{}, nil
}

func (s stubBackend) EffectiveOptions(context.Context, task.TaskID) (option.EffectiveTaskOptions, error) {
	return option.EffectiveTaskOptions{}, nil
}

func (s stubBackend) Trackers(context.Context, task.TaskID) ([]engine.TrackerInfo, error) {
	return nil, nil
}

func (s stubBackend) Peers(context.Context, task.TaskID) ([]engine.PeerInfo, error) {
	return nil, nil
}

func (s stubBackend) AddTorrent(context.Context, engine.AddTorrentRequest) (*task.Task, error) {
	return nil, nil
}

func (s stubBackend) AddURI(context.Context, engine.AddURIRequest) (*task.Task, error) {
	return nil, nil
}

func (s stubBackend) SetFilePriorities(context.Context, task.TaskID, map[int]int) error { return nil }
func (s stubBackend) Pause(context.Context, task.TaskID, engine.PauseOptions) error     { return nil }
func (s stubBackend) Resume(context.Context, task.TaskID) error                         { return nil }
func (s stubBackend) Recheck(context.Context, task.TaskID) error                        { return nil }
func (s stubBackend) Reannounce(context.Context, task.TaskID) error                     { return nil }

func (s stubBackend) Remove(context.Context, task.TaskID, engine.RemoveOptions) (engine.RemoveResult, error) {
	return engine.RemoveResult{}, nil
}

func (s stubBackend) MovePosition(context.Context, task.TaskID, int, engine.QueueMoveOrigin) (int, error) {
	return 0, nil
}

func (s stubBackend) PatchOptions(context.Context, task.TaskID, option.TaskOptionsPatch) error {
	return nil
}

func (s stubBackend) SetTags(context.Context, task.TaskID, []task.TagName) (*task.Task, error) {
	return nil, nil
}

func (s stubBackend) MoveLocation(context.Context, task.TaskID, engine.MoveLocationRequest) (*task.Task, error) {
	return nil, nil
}

func (s stubBackend) RenamePath(context.Context, task.TaskID, engine.RenamePathRequest) (*task.Task, error) {
	return nil, nil
}

func newTestHandler(t *testing.T, cfg Config) *Handler {
	t.Helper()
	h, err := newHandlerWithBackend(cfg, stubBackend{valid: true})
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	return h
}

func doRPC(h http.Handler, method, path, body, user, pass, sid, remoteAddr string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	if user != "" || pass != "" {
		req.SetBasicAuth(user, pass)
	}
	if sid != "" {
		req.Header.Set(SessionIDHeader, sid)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestNewHandler_ValidationAndFailClosedZeroValue(t *testing.T) {
	defer goleak.VerifyNone(t)

	if _, err := NewHandler(Config{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewHandler(nil engine) err = %v, want ErrInvalidConfig", err)
	}
	var zeroEng engine.Engine
	if _, err := NewHandler(Config{Engine: &zeroEng}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewHandler(zero engine) err = %v, want ErrInvalidConfig", err)
	}
	defCfg := DefaultConfig(nil)
	if defCfg.BuildVersion != DefaultBuildVersion || defCfg.MaxBodyBytes != DefaultMaxBodyBytes {
		t.Fatalf("DefaultConfig mismatch: %+v", defCfg)
	}
	if _, err := newHandlerWithBackend(Config{}, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil backend err = %v, want ErrInvalidConfig", err)
	}
	if _, err := newHandlerWithBackend(Config{}, stubBackend{valid: false}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid backend err = %v, want ErrInvalidConfig", err)
	}
	if _, err := newHandlerWithBackend(Config{MaxBodyBytes: -1}, stubBackend{valid: true}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("negative MaxBodyBytes err = %v, want ErrInvalidConfig", err)
	}
	if _, err := newHandlerWithBackend(Config{CORSAllowOrigin: "https://a\r\nX: y"}, stubBackend{valid: true}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("bad CORS err = %v, want ErrInvalidConfig", err)
	}
	for _, badUser := range []string{"a:b", "admin\n", "admin\x00"} {
		cfg := Config{Credentials: compat.Credentials{Username: badUser}}
		if _, err := newHandlerWithBackend(cfg, stubBackend{valid: true}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("bad username %q err = %v, want ErrInvalidConfig", badUser, err)
		}
	}

	var zero Handler
	if zero.IsValid() || zero.BuildVersion() != "" {
		t.Fatalf("zero Handler must be invalid")
	}
	if err := zero.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("zero.UpdateRuntime err = %v, want ErrHandlerInvalid", err)
	}
	if err := zero.Shutdown(context.Background()); err != nil {
		t.Fatalf("zero.Shutdown err = %v, want nil", err)
	}
	rec := doRPC(&zero, http.MethodPost, rpcPath, `{"method":"session-get"}`, "", "", "", "")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(SessionIDHeader) != "" {
		t.Fatalf("zero ServeHTTP = (%d, sid=%q), want (503, empty)", rec.Code, rec.Header().Get(SessionIDHeader))
	}

	var nilH *Handler
	if nilH.IsValid() || nilH.BuildVersion() != "" || nilH.Shutdown(context.Background()) != nil {
		t.Fatalf("nil Handler failed fail-closed checks")
	}
	if err := nilH.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("nil.UpdateRuntime err = %v, want ErrHandlerInvalid", err)
	}

	h := newTestHandler(t, Config{BuildVersion: "4.0.6 (custom)"})
	if !h.IsValid() || h.BuildVersion() != "4.0.6 (custom)" {
		t.Fatalf("valid handler check failed: valid=%v ver=%q", h.IsValid(), h.BuildVersion())
	}
	hDef := newTestHandler(t, Config{})
	if hDef.BuildVersion() != DefaultBuildVersion {
		t.Fatalf("default BuildVersion = %q, want %q", hDef.BuildVersion(), DefaultBuildVersion)
	}
}

func TestMapEngineError_All20Sentinels(t *testing.T) {
	defer goleak.VerifyNone(t)

	if got := MapEngineError(nil); got != "" {
		t.Fatalf("MapEngineError(nil) = %q, want empty", got)
	}
	sentinels := map[string]error{
		"ErrNotFound":            engine.ErrNotFound,
		"ErrDuplicateTask":       engine.ErrDuplicateTask,
		"ErrCategoryExists":      engine.ErrCategoryExists,
		"ErrInvalidURI":          engine.ErrInvalidURI,
		"ErrInvalidPath":         engine.ErrInvalidPath,
		"ErrInvalidOption":       engine.ErrInvalidOption,
		"ErrInvalidTaskID":       engine.ErrInvalidTaskID,
		"ErrInvalidChecksum":     engine.ErrInvalidChecksum,
		"ErrInvalidConfig":       engine.ErrInvalidConfig,
		"ErrIllegalState":        engine.ErrIllegalState,
		"ErrNotInterruptible":    engine.ErrNotInterruptible,
		"ErrInsufficientSpace":   engine.ErrInsufficientSpace,
		"ErrPermissionDenied":    engine.ErrPermissionDenied,
		"ErrChecksumMismatch":    engine.ErrChecksumMismatch,
		"ErrFileConflict":        engine.ErrFileConflict,
		"ErrSourceChanged":       engine.ErrSourceChanged,
		"ErrLinkExpired":         engine.ErrLinkExpired,
		"ErrRemoteFatal":         engine.ErrRemoteFatal,
		"ErrRemoteTransient":     engine.ErrRemoteTransient,
		"ErrUnsupportedProtocol": engine.ErrUnsupportedProtocol,
		"ErrEngineClosed":        engine.ErrEngineClosed,
	}
	if len(sentinels) != 21 {
		t.Fatalf("expected 21 engine sentinels, got %d", len(sentinels))
	}
	seenPrefixes := make(map[string]string, len(sentinels))
	for name, sentinel := range sentinels {
		msg := MapEngineError(sentinel)
		if msg == "" || msg == "success" || strings.HasPrefix(strings.ToLower(msg), "internal error") {
			t.Errorf("MapEngineError(engine.%s) degraded to %q", name, msg)
		}
		prefix, _, _ := strings.Cut(msg, ":")
		if prev, dup := seenPrefixes[prefix]; dup {
			t.Errorf("engine.%s shares prefix %q with engine.%s", name, prefix, prev)
		} else {
			seenPrefixes[prefix] = name
		}
		wrapped := MapEngineError(fmt.Errorf("rpc op: %w", sentinel))
		if !strings.HasPrefix(wrapped, prefix+":") {
			t.Errorf("MapEngineError(wrapped engine.%s) = %q, want prefix %q", name, wrapped, prefix)
		}
	}
}

func TestMapEngineError_PrecedenceAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	// ErrEngineClosed overrides context errors.
	for _, ctxErr := range []error{context.Canceled, context.DeadlineExceeded} {
		joined := fmt.Errorf("wrap: %w", errors.Join(ctxErr, engine.ErrEngineClosed))
		if got := MapEngineError(joined); !strings.HasPrefix(got, "engine closed:") {
			t.Fatalf("MapEngineError(%v+ErrEngineClosed) = %q, want engine closed prefix", ctxErr, got)
		}
	}
	// Narrow sentinels beat broad sentinels.
	if got := MapEngineError(errors.Join(engine.ErrIllegalState, engine.ErrNotInterruptible)); !strings.HasPrefix(got, "operation not interruptible:") {
		t.Fatalf("ErrNotInterruptible precedence failed: %q", got)
	}
	if got := MapEngineError(errors.Join(engine.ErrInvalidOption, engine.ErrInvalidChecksum)); !strings.HasPrefix(got, "invalid checksum:") {
		t.Fatalf("ErrInvalidChecksum precedence failed: %q", got)
	}
	if got := MapEngineError(errors.Join(engine.ErrInvalidOption, engine.ErrInvalidTaskID)); !strings.HasPrefix(got, "invalid task id:") {
		t.Fatalf("ErrInvalidTaskID precedence failed: %q", got)
	}
	// ErrUnauthorized must never leak wrapped details.
	if got := MapEngineError(fmt.Errorf("bad token:SuperSecret999: %w", ErrUnauthorized)); got != "unauthorized" {
		t.Fatalf("MapEngineError(ErrUnauthorized) = %q, want \"unauthorized\"", got)
	}
	if got := MapEngineError(errMethodNotRecognized); got != "method name not recognized" {
		t.Fatalf("MapEngineError(errMethodNotRecognized) = %q", got)
	}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{compat.ErrConfigBridgeClosed, "config bridge closed"},
		{compat.ErrConfigForbidden, "forbidden"},
		{compat.ErrConfigLocked, "config locked"},
		{compat.ErrConfigReadOnly, "config field is read-only"},
		{compat.ErrConfigInvalid, "invalid config"},
		{compat.ErrConfigInvalidPath, "invalid path"},
		{ErrBadRequest, "bad request"},
		{ErrInvalidConfig, "invalid config"},
		{ErrHandlerClosed, "handler closed"},
		{ErrHandlerInvalid, "handler not initialized"},
		{context.DeadlineExceeded, "request timed out"},
		{context.Canceled, "request canceled"},
		{errors.New("unexpected boom"), "internal error"},
	} {
		if got := MapEngineError(tc.err); !strings.HasPrefix(got, tc.want) {
			t.Errorf("MapEngineError(%v) = %q, want prefix %q", tc.err, got, tc.want)
		}
	}

	// Redaction of embedded credentials/passkeys/bearer/token.
	const (
		urlPass   = "SuperSecretURLPass99"
		passkey   = "TRACKERPASSKEY8877"
		bearerTok = "eyJSecretBearerToken123"
		rpcTok    = "TopSecretRPCToken456"
	)
	leaky := fmt.Errorf(
		"%w: fetch https://alice:%s@dl.example.com/file.bin?passkey=%s Authorization: Bearer %s token:%s",
		engine.ErrRemoteTransient, urlPass, passkey, bearerTok, rpcTok,
	)
	got := MapEngineError(leaky)
	if !strings.HasPrefix(got, "transient remote error:") {
		t.Fatalf("redacted err prefix mismatch: %q", got)
	}
	for _, leaked := range []string{urlPass, passkey, bearerTok, rpcTok} {
		if strings.Contains(got, leaked) {
			t.Errorf("MapEngineError leaked %q in %q", leaked, got)
		}
	}
}

func TestHandler_BasicAuthBefore409AndCSRFHandshake(t *testing.T) {
	defer goleak.VerifyNone(t)

	h := newTestHandler(t, Config{
		Credentials: compat.Credentials{
			Username: "arr",
			Password: secret.New("rpc-secret"),
		},
	})

	// Missing Authorization header must return 401 (NEVER 409 or session ID).
	rec := doRPC(h, http.MethodPost, rpcPath, `{"method":"unknown"}`, "", "", "", "192.0.2.10:1234")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") != `Basic realm="Transmission"` {
		t.Fatalf("WWW-Authenticate = %q", rec.Header().Get("WWW-Authenticate"))
	}
	if rec.Header().Get(SessionIDHeader) != "" {
		t.Fatalf("unauthenticated 401 leaked session id: %q", rec.Header().Get(SessionIDHeader))
	}

	// Wrong credentials must return 401 without session ID.
	rec = doRPC(h, http.MethodPost, rpcPath, `{"method":"unknown"}`, "arr", "wrong", "", "192.0.2.10:1234")
	if rec.Code != http.StatusUnauthorized || rec.Header().Get(SessionIDHeader) != "" {
		t.Fatalf("wrong password = (%d, sid=%q), want (401, empty)", rec.Code, rec.Header().Get(SessionIDHeader))
	}

	// Valid Basic Auth without session ID -> 409 Conflict with 48-char random token.
	rec = doRPC(h, http.MethodPost, rpcPath, `{"method":"unknown"}`, "arr", "rpc-secret", "", "192.0.2.10:1234")
	if rec.Code != http.StatusConflict {
		t.Fatalf("missing session id status = %d, want 409", rec.Code)
	}
	sid := rec.Header().Get(SessionIDHeader)
	if len(sid) != 48 {
		t.Fatalf("session id length = %d (%q), want 48", len(sid), sid)
	}
	if !strings.Contains(rec.Body.String(), "409: Conflict") || !strings.Contains(rec.Body.String(), sid) {
		t.Fatalf("409 body missing standard conflict text/token: %q", rec.Body.String())
	}

	// Mismatched session ID -> 409 Conflict.
	rec = doRPC(h, http.MethodPost, rpcPath, `{"method":"unknown"}`, "arr", "rpc-secret", strings.Repeat("0", 48), "192.0.2.10:1234")
	if rec.Code != http.StatusConflict || rec.Header().Get(SessionIDHeader) != sid {
		t.Fatalf("mismatched sid = (%d, %q), want (409, %q)", rec.Code, rec.Header().Get(SessionIDHeader), sid)
	}

	// Retry on both /transmission/rpc and /transmission/rpc/ with valid session ID -> 200 OK.
	for _, p := range []string{rpcPath, rpcPathSlash} {
		rec = doRPC(h, http.MethodPost, p, `{"method":"not-a-method","tag":7}`, "arr", "rpc-secret", sid, "192.0.2.10:1234")
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s status = %d, want 200", p, rec.Code)
		}
		var out map[string]any
		if err := jsonv2.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if out["result"] != "method name not recognized" || out["tag"] != float64(7) {
			t.Fatalf("POST %s response = %v", p, out)
		}
	}

	// No-auth mode skips Basic Auth and still enforces 409 CSRF handshake.
	noAuth := newTestHandler(t, Config{})
	rec = doRPC(noAuth, http.MethodPost, rpcPath, `{"method":"unknown"}`, "", "", "", "192.0.2.11:1234")
	if rec.Code != http.StatusConflict || len(rec.Header().Get(SessionIDHeader)) != 48 {
		t.Fatalf("no-auth missing sid = (%d, %q), want (409, 48-char)", rec.Code, rec.Header().Get(SessionIDHeader))
	}
	rec = doRPC(noAuth, http.MethodPost, rpcPath, `{"method":"unknown"}`, "", "", rec.Header().Get(SessionIDHeader), "192.0.2.11:1234")
	if rec.Code != http.StatusOK {
		t.Fatalf("no-auth retry status = %d, want 200", rec.Code)
	}
}

func TestHandler_IPBanAndClockExpiry(t *testing.T) {
	defer goleak.VerifyNone(t)

	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	h := newTestHandler(t, Config{
		Credentials: compat.Credentials{Username: "admin", Password: secret.New("s3cr3t")},
		Clock:       clock,
	})

	// Missing Authorization challenge probes do not ban an unbanned IP.
	for range compat.DefaultMaxAuthFailures + 2 {
		rec := doRPC(h, http.MethodPost, rpcPath, `{}`, "", "", "", "198.51.100.1:4000")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("probe status = %d, want 401", rec.Code)
		}
	}
	// Still unbanned -> valid credentials succeed with 409 handshake.
	if rec := doRPC(h, http.MethodPost, rpcPath, `{}`, "admin", "s3cr3t", "", "198.51.100.1:4000"); rec.Code != http.StatusConflict {
		t.Fatalf("expected unbanned IP to reach 409, got %d", rec.Code)
	}

	// 5 wrong passwords trigger IP ban.
	for i := range compat.DefaultMaxAuthFailures {
		rec := doRPC(h, http.MethodPost, rpcPath, `{}`, "admin", "badpass", "", "198.51.100.1:4000")
		if rec.Code != http.StatusUnauthorized || rec.Header().Get(SessionIDHeader) != "" {
			t.Fatalf("attempt %d = (%d, sid=%q), want (401, empty)", i+1, rec.Code, rec.Header().Get(SessionIDHeader))
		}
	}
	// Valid credentials from banned IP are still rejected without leaking session ID (both POST and GET).
	rec := doRPC(h, http.MethodPost, rpcPath, `{}`, "admin", "s3cr3t", "", "198.51.100.1:5000")
	if rec.Code != http.StatusUnauthorized || rec.Header().Get(SessionIDHeader) != "" {
		t.Fatalf("banned IP POST with valid creds = (%d, sid=%q), want (401, empty)", rec.Code, rec.Header().Get(SessionIDHeader))
	}
	rec = doRPC(h, http.MethodGet, rpcPath, "", "admin", "s3cr3t", "", "198.51.100.1:5000")
	if rec.Code != http.StatusUnauthorized || rec.Header().Get(SessionIDHeader) != "" {
		t.Fatalf("banned IP GET with valid creds = (%d, sid=%q), want (401, empty)", rec.Code, rec.Header().Get(SessionIDHeader))
	}
	// Different IP is unaffected.
	if rec := doRPC(h, http.MethodPost, rpcPath, `{}`, "admin", "s3cr3t", "", "198.51.100.2:5000"); rec.Code != http.StatusConflict {
		t.Fatalf("other IP status = %d, want 409", rec.Code)
	}

	// Advance fake clock past ban window -> valid credentials work again.
	clockMu.Lock()
	now = now.Add(compat.DefaultAuthBanDuration + time.Second)
	clockMu.Unlock()
	if rec := doRPC(h, http.MethodPost, rpcPath, `{}`, "admin", "s3cr3t", "", "198.51.100.1:5000"); rec.Code != http.StatusConflict {
		t.Fatalf("post-expiry status = %d, want 409", rec.Code)
	}
}

func TestHandler_CORSExposeHeaderPathsAndMethods(t *testing.T) {
	defer goleak.VerifyNone(t)

	h := newTestHandler(t, Config{
		Credentials:     compat.Credentials{Username: "u", Password: secret.New("p")},
		CORSAllowOrigin: "https://sonarr.example",
	})

	// OPTIONS preflight succeeds without auth and exposes X-Transmission-Session-Id.
	for _, p := range []string{rpcPath, rpcPathSlash} {
		rec := doRPC(h, http.MethodOptions, p, "", "", "", "", "")
		if rec.Code != http.StatusNoContent {
			t.Fatalf("OPTIONS %s status = %d, want 204", p, rec.Code)
		}
		if rec.Header().Get("Access-Control-Allow-Origin") != "https://sonarr.example" {
			t.Fatalf("ACAO = %q", rec.Header().Get("Access-Control-Allow-Origin"))
		}
		if rec.Header().Get("Access-Control-Allow-Methods") != corsMethods {
			t.Fatalf("ACAM = %q, want %q", rec.Header().Get("Access-Control-Allow-Methods"), corsMethods)
		}
		if rec.Header().Get("Access-Control-Expose-Headers") != SessionIDHeader {
			t.Fatalf("ACEH = %q, want %q", rec.Header().Get("Access-Control-Expose-Headers"), SessionIDHeader)
		}
		if !strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), SessionIDHeader) {
			t.Fatalf("ACAH missing session id header: %q", rec.Header().Get("Access-Control-Allow-Headers"))
		}
	}

	// 409 response also sets Access-Control-Expose-Headers so browsers can read X-Transmission-Session-Id.
	rec := doRPC(h, http.MethodPost, rpcPath, `{}`, "u", "p", "", "")
	if rec.Code != http.StatusConflict || rec.Header().Get("Access-Control-Expose-Headers") != SessionIDHeader {
		t.Fatalf("409 CORS headers = (%d, %q)", rec.Code, rec.Header().Get("Access-Control-Expose-Headers"))
	}

	// Wrong paths (including unprefixed /rpc) return 404.
	for _, badPath := range []string{"/", "/transmission", "/rpc", "/rpc/", "/transmission/rpc/extra"} {
		if r := doRPC(h, http.MethodPost, badPath, `{}`, "u", "p", "", ""); r.Code != http.StatusNotFound {
			t.Fatalf("POST %s status = %d, want 404", badPath, r.Code)
		}
		if r := doRPC(h, http.MethodOptions, badPath, "", "", "", "", ""); r.Code != http.StatusNotFound {
			t.Fatalf("OPTIONS %s status = %d, want 404", badPath, r.Code)
		}
	}

	// Unsupported methods (PUT/DELETE/HEAD) return 405 without leaking session ID.
	for _, meth := range []string{http.MethodPut, http.MethodDelete, http.MethodHead} {
		rec = doRPC(h, meth, rpcPath, "", "u", "p", "", "")
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != corsMethods || rec.Header().Get(SessionIDHeader) != "" {
			t.Fatalf("%s = (%d, allow=%q, sid=%q)", meth, rec.Code, rec.Header().Get("Allow"), rec.Header().Get(SessionIDHeader))
		}
	}
}

func TestHandler_GETHandshakeAndPostOnlyExecution(t *testing.T) {
	defer goleak.VerifyNone(t)

	h := newTestHandler(t, Config{
		Credentials:     compat.Credentials{Username: "u", Password: secret.New("p")},
		CORSAllowOrigin: "https://sonarr.example",
	})

	// GET participates in the Basic Auth -> 409 X-Transmission-Session-Id handshake (*arr TransmissionProxy.AuthenticateClient),
	// and rejects already-authenticated GET with 405 so RPC method execution stays POST-only.
	for _, p := range []string{rpcPath, rpcPathSlash} {
		assertGETHandshakePath(t, h, p)
	}

	// No-auth mode also serves GET -> 409 handshake and rejects GET with valid sid as 405.
	noAuth := newTestHandler(t, Config{})
	rNoAuth := doRPC(noAuth, http.MethodGet, rpcPath, "", "", "", "", "")
	noAuthSID := rNoAuth.Header().Get(SessionIDHeader)
	if rNoAuth.Code != http.StatusConflict || len(noAuthSID) != 48 {
		t.Fatalf("no-auth GET without sid = (%d, sid=%q), want (409, 48-char)", rNoAuth.Code, noAuthSID)
	}
	r405 := doRPC(noAuth, http.MethodGet, rpcPath, "", "", "", noAuthSID, "")
	if r405.Code != http.StatusMethodNotAllowed || r405.Header().Get("Allow") != rpcPostAllowMethods || r405.Header().Get(SessionIDHeader) != "" {
		t.Fatalf("no-auth GET with valid sid = (%d, allow=%q, sid=%q), want (405, %q, empty)",
			r405.Code, r405.Header().Get("Allow"), r405.Header().Get(SessionIDHeader), rpcPostAllowMethods)
	}
}

func assertGETHandshakePath(t *testing.T, h *Handler, p string) {
	t.Helper()
	if r := doRPC(h, http.MethodGet, p, "", "", "", "", ""); r.Code != http.StatusUnauthorized || r.Header().Get(SessionIDHeader) != "" {
		t.Fatalf("unauth GET %s = (%d, sid=%q), want (401, empty)", p, r.Code, r.Header().Get(SessionIDHeader))
	}
	if r := doRPC(h, http.MethodGet, p, "", "u", "wrong", "", ""); r.Code != http.StatusUnauthorized || r.Header().Get(SessionIDHeader) != "" {
		t.Fatalf("wrong-pass GET %s = (%d, sid=%q), want (401, empty)", p, r.Code, r.Header().Get(SessionIDHeader))
	}
	r409 := doRPC(h, http.MethodGet, p, "", "u", "p", "", "")
	sid := r409.Header().Get(SessionIDHeader)
	if r409.Code != http.StatusConflict || len(sid) != 48 || r409.Header().Get("Access-Control-Expose-Headers") != SessionIDHeader {
		t.Fatalf("auth GET %s without sid = (%d, sid=%q, aceh=%q), want (409, 48-char, %s)",
			p, r409.Code, sid, r409.Header().Get("Access-Control-Expose-Headers"), SessionIDHeader)
	}
	// Unauth GET carrying a valid session ID must still return 401 (no session-ID oracle).
	if r := doRPC(h, http.MethodGet, p, "", "", "", sid, ""); r.Code != http.StatusUnauthorized || r.Header().Get(SessionIDHeader) != "" {
		t.Fatalf("unauth GET %s with valid sid = (%d, sid=%q), want (401, empty)", p, r.Code, r.Header().Get(SessionIDHeader))
	}
	rStale := doRPC(h, http.MethodGet, p, "", "u", "p", strings.Repeat("0", 48), "")
	if rStale.Code != http.StatusConflict || rStale.Header().Get(SessionIDHeader) != sid {
		t.Fatalf("auth GET %s stale sid = (%d, sid=%q), want (409, %q)", p, rStale.Code, rStale.Header().Get(SessionIDHeader), sid)
	}
	r405 := doRPC(h, http.MethodGet, p, "", "u", "p", sid, "")
	if r405.Code != http.StatusMethodNotAllowed || r405.Header().Get("Allow") != rpcPostAllowMethods || r405.Header().Get(SessionIDHeader) != "" {
		t.Fatalf("auth GET %s with valid sid = (%d, allow=%q, sid=%q), want (405, %q, empty)",
			p, r405.Code, r405.Header().Get("Allow"), r405.Header().Get(SessionIDHeader), rpcPostAllowMethods)
	}
	if rPost := doRPC(h, http.MethodPost, p, `{"method":"not-a-method"}`, "u", "p", sid, ""); rPost.Code != http.StatusOK {
		t.Fatalf("POST %s with GET-acquired sid = %d, want 200", p, rPost.Code)
	}
}

func TestHandler_RPCTagEnvelopeAndBodyLimits(t *testing.T) {
	defer goleak.VerifyNone(t)

	h := newTestHandler(t, Config{MaxBodyBytes: 128})
	sid := doRPC(h, http.MethodPost, rpcPath, `{}`, "", "", "", "").Header().Get(SessionIDHeader)

	// Tag omitted -> absent from JSON output.
	rec := doRPC(h, http.MethodPost, rpcPath, `{"method":"bogus"}`, "", "", sid, "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"tag"`) {
		t.Fatalf("omitted tag response = (%d, %s)", rec.Code, rec.Body.String())
	}

	// Tag 0 preserved (not dropped by omitzero).
	rec = doRPC(h, http.MethodPost, rpcPath, `{"method":"bogus","tag":0}`, "", "", sid, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"tag":0`) {
		t.Fatalf("tag 0 response = (%d, %s)", rec.Code, rec.Body.String())
	}

	// Tag null -> omitted.
	rec = doRPC(h, http.MethodPost, rpcPath, `{"method":"bogus","tag":null}`, "", "", sid, "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"tag"`) {
		t.Fatalf("tag null response = (%d, %s)", rec.Code, rec.Body.String())
	}

	// Invalid tags -> 400.
	for _, body := range []string{
		`{"method":"bogus","tag":"str"}`,
		`{"method":"bogus","tag":1.5}`,
		`{"method":"bogus","tag":true}`,
		`{"method":"bogus","tag":{}}`,
	} {
		if r := doRPC(h, http.MethodPost, rpcPath, body, "", "", sid, ""); r.Code != http.StatusBadRequest {
			t.Fatalf("invalid tag %s status = %d, want 400", body, r.Code)
		}
	}

	// Non-object / malformed JSON -> 400.
	for _, body := range []string{"", "null", "[]", `"str"`, "{bad"} {
		if r := doRPC(h, http.MethodPost, rpcPath, body, "", "", sid, ""); r.Code != http.StatusBadRequest {
			t.Fatalf("malformed body %q status = %d, want 400", body, r.Code)
		}
	}

	// Non-object arguments -> 200 with error result and preserved tag.
	rec = doRPC(h, http.MethodPost, rpcPath, `{"method":"bogus","arguments":[1,2],"tag":99}`, "", "", sid, "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"tag":99`) || !strings.Contains(rec.Body.String(), "arguments must be a JSON object") {
		t.Fatalf("non-object arguments response = (%d, %s)", rec.Code, rec.Body.String())
	}

	// Oversized body -> 413.
	big := `{"method":"` + strings.Repeat("a", 256) + `"}`
	if r := doRPC(h, http.MethodPost, rpcPath, big, "", "", sid, ""); r.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", r.Code)
	}
}

func TestHandler_UpdateRuntimeRotationAndShutdownFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	h := newTestHandler(t, Config{
		Credentials:     compat.Credentials{Username: "admin", Password: secret.New("pw1")},
		CORSAllowOrigin: "https://old.example",
	})
	sid1 := doRPC(h, http.MethodPost, rpcPath, `{}`, "admin", "pw1", "", "203.0.113.5:1000").Header().Get(SessionIDHeader)

	// Invalid updates fail closed without mutating state.
	if err := h.UpdateRuntime(RuntimeUpdate{Credentials: compat.Credentials{Username: "bad:user"}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid username update err = %v", err)
	}
	if err := h.UpdateRuntime(RuntimeUpdate{CORSAllowOrigin: "bad\norigin"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid CORS update err = %v", err)
	}

	// CORS-only update keeps credentials and session ID intact.
	if err := h.UpdateRuntime(RuntimeUpdate{
		Credentials:     compat.Credentials{Username: "admin", Password: secret.New("pw1")},
		CORSAllowOrigin: "https://new.example",
	}); err != nil {
		t.Fatalf("CORS-only UpdateRuntime: %v", err)
	}
	rec := doRPC(h, http.MethodPost, rpcPath, `{"method":"x"}`, "admin", "pw1", sid1, "203.0.113.5:1000")
	if rec.Code != http.StatusOK || rec.Header().Get("Access-Control-Allow-Origin") != "https://new.example" {
		t.Fatalf("post CORS-only update = (%d, %q)", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}

	// Trigger IP ban, then rotate password -> ban cleared, session ID rotated, old password rejected.
	for range compat.DefaultMaxAuthFailures {
		_ = doRPC(h, http.MethodPost, rpcPath, `{}`, "admin", "wrong", "", "203.0.113.5:1000")
	}
	if err := h.UpdateRuntime(RuntimeUpdate{
		Credentials: compat.Credentials{Username: "admin", Password: secret.New("pw2")},
	}); err != nil {
		t.Fatalf("password rotation UpdateRuntime: %v", err)
	}
	// Old password fails.
	if r := doRPC(h, http.MethodPost, rpcPath, `{}`, "admin", "pw1", sid1, "203.0.113.5:1000"); r.Code != http.StatusUnauthorized {
		t.Fatalf("old password after rotation = %d, want 401", r.Code)
	}
	// New password with old sid returns 409 with a NEW session ID (and previously banned IP is cleared).
	rec = doRPC(h, http.MethodPost, rpcPath, `{}`, "admin", "pw2", sid1, "203.0.113.5:1000")
	sid2 := rec.Header().Get(SessionIDHeader)
	if rec.Code != http.StatusConflict || len(sid2) != 48 || sid2 == sid1 {
		t.Fatalf("post-rotation 409 = (%d, sid2=%q, sid1=%q)", rec.Code, sid2, sid1)
	}
	if r := doRPC(h, http.MethodPost, rpcPath, `{"method":"x"}`, "admin", "pw2", sid2, "203.0.113.5:1000"); r.Code != http.StatusOK {
		t.Fatalf("post-rotation retry = %d, want 200", r.Code)
	}

	// Shutdown is idempotent, clears secrets + session ID, keeps auth fail-closed.
	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown(1): %v", err)
	}
	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown(2): %v", err)
	}
	if h.IsValid() {
		t.Fatalf("IsValid() after Shutdown = true, want false")
	}
	if err := h.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrHandlerClosed) {
		t.Fatalf("UpdateRuntime after Shutdown = %v, want ErrHandlerClosed", err)
	}
	rec = doRPC(h, http.MethodPost, rpcPath, `{"method":"x"}`, "admin", "pw2", sid2, "203.0.113.5:1000")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get(SessionIDHeader) != "" {
		t.Fatalf("ServeHTTP after Shutdown = (%d, sid=%q), want (503, empty)", rec.Code, rec.Header().Get(SessionIDHeader))
	}
	h.mu.RLock()
	pwValid, authReq, sid := h.creds.Password.IsValid(), h.authRequired, h.sessionID
	_, directAuthErr := h.checkBasicAuthLocked(httptest.NewRequest(http.MethodPost, rpcPath, nil))
	h.mu.RUnlock()
	if pwValid || !authReq || sid != "" || !errors.Is(directAuthErr, ErrUnauthorized) {
		t.Fatalf("post-Shutdown internal state not fail-closed: pw=%v authReq=%v sid=%q directErr=%v",
			pwValid, authReq, sid, directAuthErr)
	}
}

func runConcurrentAuthWorker(h *Handler, id int, stop <-chan struct{}) error {
	ip := fmt.Sprintf("198.51.100.%d:1234", id+10)
	for {
		select {
		case <-stop:
			return nil
		default:
		}
		r := doRPC(h, http.MethodPost, rpcPath, `{"method":"x"}`, "arr", "p0", "", ip)
		if sid := r.Header().Get(SessionIDHeader); sid != "" {
			_ = doRPC(h, http.MethodPost, rpcPath, `{"method":"x"}`, "arr", "p0", sid, ip)
		}
		_ = doRPC(h, http.MethodPost, rpcPath, `{"method":"x"}`, "arr", "bad", "", ip)
	}
}

func TestHandler_ConcurrentAuthRotationAndShutdownRace(t *testing.T) {
	defer goleak.VerifyNone(t)

	h := newTestHandler(t, Config{
		Credentials: compat.Credentials{Username: "arr", Password: secret.New("p0")},
	})
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		stop := make(chan struct{})
		defer close(stop)
		for worker := range 4 {
			id := worker
			if err := n.Go(func(_ context.Context) error { return runConcurrentAuthWorker(h, id, stop) }); err != nil {
				return err
			}
		}
		for i := 1; i <= 20; i++ {
			if err := h.UpdateRuntime(RuntimeUpdate{
				Credentials:     compat.Credentials{Username: "arr", Password: secret.New(fmt.Sprintf("p%d", i%3))},
				CORSAllowOrigin: fmt.Sprintf("https://host-%d.local", i),
			}); err != nil {
				return err
			}
		}
		return h.Shutdown(context.Background())
	}); err != nil {
		t.Fatalf("concurrent race test: %v", err)
	}

	// Ensure response body read error path doesn't leak or panic.
	req := httptest.NewRequest(http.MethodPost, rpcPath, io.NopCloser(bytes.NewReader(nil)))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("post-shutdown status = %d, want 503", rec.Code)
	}
}
