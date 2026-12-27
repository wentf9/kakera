package aria2rpc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/internal/entry/compat"
	"go.uber.org/goleak"
)

func postRPCStatus(h http.Handler, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/jsonrpc", strings.NewReader(body))
	h.ServeHTTP(rec, req)
	return rec
}

func TestHandler_UpdateRuntime(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilH *Handler
	var zeroH Handler
	if err := nilH.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("nil.UpdateRuntime = %v, want ErrHandlerInvalid", err)
	}
	if err := zeroH.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("zero.UpdateRuntime = %v, want ErrHandlerInvalid", err)
	}

	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	assertUpdateRuntimeFieldsAndValidation(t, h)
	assertUpdateRuntimeCORSConsistency(t, h)

	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := h.UpdateRuntime(RuntimeUpdate{CORSAllowOrigin: "*"}); !errors.Is(err, ErrHandlerClosed) {
		t.Fatalf("closed.UpdateRuntime = %v, want ErrHandlerClosed", err)
	}
}

func assertUpdateRuntimeFieldsAndValidation(t *testing.T, h *Handler) {
	t.Helper()

	if err := h.UpdateRuntime(RuntimeUpdate{
		CORSAllowOrigin: "  https://ui.example  ",
		DisableIPv6:     true,
	}); err != nil {
		t.Fatalf("UpdateRuntime valid: %v", err)
	}

	for _, tc := range []struct {
		method string
		wantM  string
	}{
		{http.MethodOptions, "POST, GET, OPTIONS"},
		{http.MethodDelete, ""},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, "/jsonrpc", nil))
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://ui.example" {
			t.Fatalf("%s /jsonrpc ACAO = %q, want https://ui.example", tc.method, got)
		}
		if tc.wantM != "" && rec.Header().Get("Access-Control-Allow-Methods") != tc.wantM {
			t.Fatalf("%s /jsonrpc ACAM = %q, want %q", tc.method, rec.Header().Get("Access-Control-Allow-Methods"), tc.wantM)
		}
	}

	wsReq := httptest.NewRequest(http.MethodGet, "https://rpc.example/jsonrpc", nil)
	wsReq.Header.Set("Origin", "https://ui.example")
	if _, err := h.wsAcceptOptionsForRequest(wsReq); err != nil {
		t.Fatalf("wsAcceptOptionsForRequest allowed origin: %v", err)
	}

	ver := mustCallRPCOK[VersionDTO](t, h, "aria2.getVersion", `[]`)
	if slices.Contains(ver.EnabledFeatures, "IPv6") {
		t.Fatalf("expected IPv6 omitted when DisableIPv6=true, got %v", ver.EnabledFeatures)
	}

	for _, bad := range []RuntimeUpdate{
		{CORSAllowOrigin: "https://bad\r\n.example"},
		{CORSAllowOrigin: "https://bad\n.example"},
		{CORSAllowOrigin: "https://bad\x00.example"},
	} {
		if err := h.UpdateRuntime(bad); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("UpdateRuntime(%+v) = %v, want ErrInvalidConfig", bad, err)
		}
	}
	if h.corsOrigin() != "https://ui.example" || !h.runtimeConfig().disableIPv6 {
		t.Fatalf("invalid UpdateRuntime mutated state: %+v", h.runtimeConfig())
	}

	if err := h.UpdateRuntime(RuntimeUpdate{}); err != nil {
		t.Fatalf("UpdateRuntime reset: %v", err)
	}
	ver2 := mustCallRPCOK[VersionDTO](t, h, "aria2.getVersion", `[]`)
	if !slices.Contains(ver2.EnabledFeatures, "IPv6") {
		t.Fatalf("expected IPv6 restored, got %v", ver2.EnabledFeatures)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, "/jsonrpc", nil))
	if rec.Header().Get("Access-Control-Allow-Origin") != "" || rec.Header().Get("Access-Control-Allow-Methods") != "" {
		t.Fatalf("expected empty CORS headers, got %v", rec.Header())
	}
}

func assertUpdateRuntimeCORSConsistency(t *testing.T, h *Handler) {
	t.Helper()

	var stop atomic.Bool
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			defer stop.Store(true)
			return flipCORSOrigins(h, 200)
		}); err != nil {
			return err
		}
		return n.Go(func(context.Context) error {
			return checkCORSPreflightConsistent(h, "/jsonrpc", &stop)
		})
	}); err != nil {
		t.Fatalf("CORS consistency check failed: %v", err)
	}
}

func flipCORSOrigins(h *Handler, count int) error {
	for i := range count {
		origin := ""
		if i%2 == 0 {
			origin = "https://flip.example"
		}
		if err := h.UpdateRuntime(RuntimeUpdate{CORSAllowOrigin: origin}); err != nil {
			return err
		}
	}
	return nil
}

func checkCORSPreflightConsistent(h *Handler, path string, stop *atomic.Bool) error {
	for !stop.Load() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, path, nil))
		hasOrigin := rec.Header().Get("Access-Control-Allow-Origin") != ""
		hasMethods := rec.Header().Get("Access-Control-Allow-Methods") != ""
		if hasOrigin != hasMethods {
			return errors.New("inconsistent CORS preflight headers")
		}
	}
	return nil
}

func TestHandler_UpdateAllowShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilH *Handler
	var zeroH Handler
	if err := nilH.UpdateAllowShutdown(true); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("nil.UpdateAllowShutdown = %v, want ErrHandlerInvalid", err)
	}
	if err := zeroH.UpdateAllowShutdown(true); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("zero.UpdateAllowShutdown = %v, want ErrHandlerInvalid", err)
	}

	shutdownCh := make(chan bool, 4)
	h, err := newHandlerWithBackend(Config{
		OnShutdown: func(force bool) {
			shutdownCh <- force
		},
	}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	for _, method := range []string{"aria2.shutdown", "aria2.forceShutdown"} {
		rec := postRPCStatus(h, `{"jsonrpc":"2.0","id":"sd","method":"`+method+`"}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("default %s HTTP = %d, want 400", method, rec.Code)
		}
		_, rpcErr := decodeRPCError(t, rec.Body.Bytes())
		if rpcErr.Code != CodeAria2Unauthorized || rpcErr.Message != "Unauthorized" {
			t.Fatalf("default %s err = %+v, want Unauthorized", method, rpcErr)
		}
	}
	if len(shutdownCh) != 0 {
		t.Fatal("OnShutdown fired while AllowShutdown=false")
	}

	if err := h.UpdateAllowShutdown(true); err != nil {
		t.Fatalf("UpdateAllowShutdown(true): %v", err)
	}
	if got := mustCallRPCOK[string](t, h, "aria2.shutdown", `[]`); got != "OK" {
		t.Fatalf("shutdown after enable = %q, want OK", got)
	}
	if forced := waitBoolChan(t, shutdownCh); forced {
		t.Fatal("aria2.shutdown fired force=true, want false")
	}

	if err := h.UpdateAllowShutdown(false); err != nil {
		t.Fatalf("UpdateAllowShutdown(false): %v", err)
	}
	denyRec := postRPCStatus(h, `{"jsonrpc":"2.0","id":"fsd","method":"aria2.forceShutdown"}`)
	if denyRec.Code != http.StatusBadRequest {
		t.Fatalf("forceShutdown after disable HTTP = %d, want 400", denyRec.Code)
	}
	if _, rpcErr := decodeRPCError(t, denyRec.Body.Bytes()); rpcErr.Code != CodeAria2Unauthorized {
		t.Fatalf("forceShutdown after disable err = %+v, want Unauthorized", rpcErr)
	}

	if err := h.UpdateAllowShutdown(true); err != nil {
		t.Fatalf("UpdateAllowShutdown(true) second: %v", err)
	}
	if got := mustCallRPCOK[string](t, h, "aria2.forceShutdown", `[]`); got != "OK" {
		t.Fatalf("forceShutdown after re-enable = %q, want OK", got)
	}
	if forced := waitBoolChan(t, shutdownCh); !forced {
		t.Fatal("aria2.forceShutdown fired force=false, want true")
	}

	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := h.UpdateAllowShutdown(false); !errors.Is(err, ErrHandlerClosed) {
		t.Fatalf("closed.UpdateAllowShutdown = %v, want ErrHandlerClosed", err)
	}
}

func TestHandler_UpdateCredentialsAndShutdownFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilH *Handler
	var zeroH Handler
	if err := nilH.UpdateCredentials(compat.Credentials{}); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("nil.UpdateCredentials = %v, want ErrHandlerInvalid", err)
	}
	if err := zeroH.UpdateCredentials(compat.Credentials{}); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("zero.UpdateCredentials = %v, want ErrHandlerInvalid", err)
	}

	fb := newFakeBackend(t)
	h, err := newHandlerWithBackend(Config{
		Credentials: compat.Credentials{Password: secret.New("sec-1")},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	wsStay := newWSClient(nil, false)
	if !h.registerWSConn(wsStay) {
		t.Fatal("registerWSConn failed")
	}
	wsStay.markAuthed()
	if err := h.UpdateCredentials(compat.Credentials{Password: secret.New("sec-1")}); err != nil {
		t.Fatalf("UpdateCredentials(same): %v", err)
	}
	if !wsStay.authed.Load() {
		t.Fatal("equal UpdateCredentials unexpectedly cleared existing WS authed state")
	}
	h.unregisterWSConn(wsStay)

	if err := h.UpdateCredentials(compat.Credentials{Password: secret.New("sec-2")}); err != nil {
		t.Fatalf("UpdateCredentials(sec-2): %v", err)
	}
	oldReq := `{"jsonrpc":"2.0","id":1,"method":"aria2.getVersion","params":["token:sec-1"]}`
	if rec := postRPCStatus(h, oldReq); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Unauthorized") {
		t.Fatalf("old token after rotate = (%d, %q), want Unauthorized", rec.Code, rec.Body.String())
	}
	oldMC := `{"jsonrpc":"2.0","id":2,"method":"system.multicall","params":["token:sec-1",[{"methodName":"aria2.getVersion"}]]}`
	if rec := postRPCStatus(h, oldMC); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Unauthorized") {
		t.Fatalf("old multicall token = (%d, %q), want Unauthorized", rec.Code, rec.Body.String())
	}
	newReq := `{"jsonrpc":"2.0","id":3,"method":"aria2.getVersion","params":["token:sec-2"]}`
	if rec := postRPCStatus(h, newReq); rec.Code != http.StatusOK {
		t.Fatalf("new token = (%d, %q), want 200", rec.Code, rec.Body.String())
	}
	newMC := `{"jsonrpc":"2.0","id":4,"method":"system.multicall","params":["token:sec-2",[{"methodName":"aria2.getVersion"}]]}`
	if rec := postRPCStatus(h, newMC); rec.Code != http.StatusOK {
		t.Fatalf("new multicall token = (%d, %q), want 200", rec.Code, rec.Body.String())
	}

	if err := h.UpdateCredentials(compat.Credentials{}); err != nil {
		t.Fatalf("UpdateCredentials(empty): %v", err)
	}
	noTok := `{"jsonrpc":"2.0","id":5,"method":"aria2.getVersion"}`
	if rec := postRPCStatus(h, noTok); rec.Code != http.StatusOK {
		t.Fatalf("unauthed after clear = (%d, %q), want 200", rec.Code, rec.Body.String())
	}

	if err := h.UpdateCredentials(compat.Credentials{Password: secret.New("sec-3")}); err != nil {
		t.Fatalf("UpdateCredentials(sec-3): %v", err)
	}
	if rec := postRPCStatus(h, noTok); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Unauthorized") {
		t.Fatalf("unauthed after re-enable = (%d, %q), want Unauthorized", rec.Code, rec.Body.String())
	}

	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := h.UpdateCredentials(compat.Credentials{}); !errors.Is(err, ErrHandlerClosed) {
		t.Fatalf("post-shutdown UpdateCredentials(empty) = %v, want ErrHandlerClosed", err)
	}
	if err := h.UpdateCredentials(compat.Credentials{Password: secret.New("sec-4")}); !errors.Is(err, ErrHandlerClosed) {
		t.Fatalf("post-shutdown UpdateCredentials(sec-4) = %v, want ErrHandlerClosed", err)
	}
	authReq, creds := h.currentCreds()
	if !authReq || creds.AuthRequired() {
		t.Fatalf("post-shutdown creds state = (authReq=%v, credsReq=%v), want (true, false)", authReq, creds.AuthRequired())
	}
}

func TestHandler_UpdateCredentialsWebSocketGateAndRaces(t *testing.T) {
	defer goleak.VerifyNone(t)

	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 64})
	if err != nil {
		t.Fatalf("NewSystemBus: %v", err)
	}
	defer bus.Close()

	fb := newFakeBackend(t)
	fb.bus = bus
	h, err := newHandlerWithBackend(Config{
		Credentials:     compat.Credentials{Password: secret.New("ws-s1")},
		CORSAllowOrigin: DefaultCORSAllowOrigin,
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	wsURL, _, cleanup := startTestWSServer(t, h)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ws1 := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = ws1.CloseNow() }()
	ws2 := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = ws2.CloseNow() }()
	canary := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = canary.CloseNow() }()

	wsCallExpectID(t, ctx, ws1, "a1", `{"jsonrpc":"2.0","id":"a1","method":"aria2.getVersion","params":["token:ws-s1"]}`)
	syncWSConnected(t, ctx, ws2)

	if err := h.UpdateCredentials(compat.Credentials{Password: secret.New("ws-s2")}); err != nil {
		t.Fatalf("UpdateCredentials(ws-s2): %v", err)
	}
	wsCallExpectID(t, ctx, canary, "c-a2", `{"jsonrpc":"2.0","id":"c-a2","method":"aria2.getVersion","params":["token:ws-s2"]}`)

	id1 := mustParseTestTaskID(t, "1aaaaaaaaaaaaaaa")
	ev1, _ := events.NewTaskStateChanged(mustTestEventMeta(t, 1), id1, task.StatePending, task.StateResolving)
	_ = bus.Publish(ev1)
	if m, g := readWSNotification(t, ctx, canary); m != notifyDownloadStart || g != id1.String() {
		t.Fatalf("canary ev1 = (%q, %q)", m, g)
	}

	wsCallExpectID(t, ctx, ws1, "ws1-reauth", `{"jsonrpc":"2.0","id":"ws1-reauth","method":"aria2.getVersion","params":["token:ws-s2"]}`)

	id2 := mustParseTestTaskID(t, "2bbbbbbbbbbbbbbb")
	ev2, _ := events.NewTaskStateChanged(mustTestEventMeta(t, 2), id2, task.StatePending, task.StateResolving)
	_ = bus.Publish(ev2)
	if m, g := readWSNotification(t, ctx, ws1); m != notifyDownloadStart || g != id2.String() {
		t.Fatalf("ws1 ev2 after reauth = (%q, %q)", m, g)
	}
	if m, g := readWSNotification(t, ctx, canary); m != notifyDownloadStart || g != id2.String() {
		t.Fatalf("canary ev2 = (%q, %q)", m, g)
	}

	if err := h.UpdateCredentials(compat.Credentials{}); err != nil {
		t.Fatalf("UpdateCredentials(empty): %v", err)
	}
	id3 := mustParseTestTaskID(t, "3ccccccccccccccc")
	ev3, _ := events.NewTaskStateChanged(mustTestEventMeta(t, 3), id3, task.StatePending, task.StateResolving)
	_ = bus.Publish(ev3)
	if m, g := readWSNotification(t, ctx, ws2); m != notifyDownloadStart || g != id3.String() {
		t.Fatalf("ws2 ev3 after clear = (%q, %q)", m, g)
	}
}

func TestHandler_UpdateCredentialsAuthHookQueuedDropAndConcurrency(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := newHandlerWithBackend(Config{
		Credentials: compat.Credentials{Password: secret.New("s1")},
	}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	c := newWSClient(nil, false)
	if !h.registerWSConn(c) {
		t.Fatal("registerWSConn failed")
	}
	defer h.unregisterWSConn(c)
	if err := h.UpdateCredentials(compat.Credentials{Password: secret.New("s2")}); err != nil {
		t.Fatalf("UpdateCredentials(s2): %v", err)
	}
	if authReq, matched := h.verifySecretWithHook("s1", c.markAuthed); !authReq || matched || c.authed.Load() {
		t.Fatalf("stale s1 verify = (%v, %v, authed=%v), want (true, false, false)", authReq, matched, c.authed.Load())
	}
	if authReq, matched := h.verifySecretWithHook("s2", c.markAuthed); !authReq || !matched || !c.authed.Load() {
		t.Fatalf("current s2 verify = (%v, %v, authed=%v), want (true, true, true)", authReq, matched, c.authed.Load())
	}
	assertAuthHookAtomicAgainstUpdateCredentials(t, h, c)
	assertQueuedNotificationDroppedWhenUnauthed(t, h)
	assertWSRegisterAndAuthRaceFree(t, h)
}

func assertAuthHookAtomicAgainstUpdateCredentials(t *testing.T, h *Handler, c *wsClient) {
	t.Helper()

	inHook := make(chan struct{})
	updateDone := make(chan error, 1)
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			<-inHook
			updateDone <- h.UpdateCredentials(compat.Credentials{Password: secret.New("s2-next")})
			return nil
		}); err != nil {
			return err
		}
		if authReq, matched := h.verifySecretWithHook("s2", func() {
			close(inHook)
			select {
			case err := <-updateDone:
				t.Errorf("UpdateCredentials finished while verifySecretWithHook held RLock: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			c.markAuthed()
		}); !authReq || !matched {
			t.Errorf("s2 verify during barrier = (%v, %v), want (true, true)", authReq, matched)
		}
		return nil
	}); err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	if err := <-updateDone; err != nil {
		t.Fatalf("UpdateCredentials(s2-next): %v", err)
	}
	if c.authed.Load() {
		t.Fatal("stale hook promotion survived concurrent UpdateCredentials(s2-next)")
	}
}

func assertQueuedNotificationDroppedWhenUnauthed(t *testing.T, h *Handler) {
	t.Helper()

	qc := newWSClient(nil, false)
	if !h.registerWSConn(qc) {
		t.Fatal("registerWSConn failed")
	}
	defer h.unregisterWSConn(qc)
	qc.markAuthed()

	if !qc.tryEnqueueNotification([]byte(`{"jsonrpc":"2.0","method":"aria2.onDownloadStart"}`)) {
		t.Fatal("tryEnqueueNotification failed")
	}
	if err := h.UpdateCredentials(compat.Credentials{Password: secret.New("s3")}); err != nil {
		t.Fatalf("UpdateCredentials(s3): %v", err)
	}
	if qc.authed.Load() {
		t.Fatal("expected qc.authed=false after UpdateCredentials")
	}

	var mu sync.Mutex
	var written []string
	qc.writeFn = func(_ context.Context, payload []byte) error {
		mu.Lock()
		written = append(written, string(payload))
		mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	if err := h.wsNursery.Go(func(context.Context) error {
		defer close(done)
		qc.runWriter(ctx)
		return nil
	}); err != nil {
		t.Fatalf("wsNursery.Go: %v", err)
	}
	if err := qc.sendResponse(ctx, []byte(`{"id":"ok"}`)); err != nil {
		t.Fatalf("sendResponse: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(qc.notifyCh) > 0 && time.Now().Before(deadline) {
		if err := qc.sendResponse(ctx, []byte(`{"id":"sync"}`)); err != nil {
			t.Fatalf("sendResponse sync: %v", err)
		}
	}
	if len(qc.notifyCh) != 0 {
		t.Fatalf("queued notification was not drained by runWriter")
	}
	qc.stop()
	<-done

	mu.Lock()
	defer mu.Unlock()
	for _, msg := range written {
		if strings.Contains(msg, "onDownloadStart") {
			t.Fatalf("queued notification leaked after authed cleared: %v", written)
		}
	}
}

func assertWSRegisterAndAuthRaceFree(t *testing.T, h *Handler) {
	t.Helper()

	authClient := newWSClient(nil, false)
	if !h.registerWSConn(authClient) {
		t.Fatal("registerWSConn(authClient) failed")
	}
	defer h.unregisterWSConn(authClient)

	var keptMu sync.Mutex
	var kept []*wsClient
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error { return rotateCredsToFinal(h, 200) }); err != nil {
			return err
		}
		if err := n.Go(func(context.Context) error { return hammerWSAuth(h, authClient, 200) }); err != nil {
			return err
		}
		return n.Go(func(context.Context) error { return churnWSRegistrations(h, 100, &keptMu, &kept) })
	}); err != nil {
		t.Fatalf("concurrent WS/UpdateCredentials failed: %v", err)
	}
	if authClient.authed.Load() {
		t.Fatal("stale race-sec auth survived UpdateCredentials(final-sec)")
	}
	for i, c := range kept {
		if c.authed.Load() {
			t.Fatalf("kept client %d left authed=true after UpdateCredentials(final-sec)", i)
		}
		h.unregisterWSConn(c)
	}
}

func rotateCredsToFinal(h *Handler, count int) error {
	for i := range count {
		next := compat.Credentials{}
		if i%2 == 0 {
			next = compat.Credentials{Password: secret.New("race-sec")}
		}
		if err := h.UpdateCredentials(next); err != nil {
			return err
		}
	}
	return h.UpdateCredentials(compat.Credentials{Password: secret.New("final-sec")})
}

func hammerWSAuth(h *Handler, c *wsClient, count int) error {
	for range count {
		h.verifySecretWithHook("race-sec", c.markAuthed)
	}
	return nil
}

func churnWSRegistrations(h *Handler, count int, mu *sync.Mutex, kept *[]*wsClient) error {
	for i := range count {
		c := newWSClient(nil, false)
		if !h.registerWSConn(c) {
			continue
		}
		if i%3 == 0 {
			mu.Lock()
			*kept = append(*kept, c)
			mu.Unlock()
		} else {
			h.unregisterWSConn(c)
		}
	}
	return nil
}
