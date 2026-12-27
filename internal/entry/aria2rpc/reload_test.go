package aria2rpc

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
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
	"go.uber.org/goleak"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func postRPCStatus(h http.Handler, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/jsonrpc", strings.NewReader(body))
	h.ServeHTTP(rec, req)
	return rec
}

func TestServer_UpdateRuntime(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilSrv *Server
	var zeroSrv Server
	if err := nilSrv.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrServerInvalid) {
		t.Fatalf("nil.UpdateRuntime = %v, want ErrServerInvalid", err)
	}
	if err := zeroSrv.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrServerInvalid) {
		t.Fatalf("zero.UpdateRuntime = %v, want ErrServerInvalid", err)
	}

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	assertUpdateRuntimeFieldsAndValidation(t, srv)
	assertUpdateRuntimeCORSConsistency(t, srv)

	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := srv.UpdateRuntime(RuntimeUpdate{CORSAllowOrigin: "*"}); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("closed.UpdateRuntime = %v, want ErrServerClosed", err)
	}
}

func assertUpdateRuntimeFieldsAndValidation(t *testing.T, srv *Server) {
	t.Helper()

	ro := map[string]string{"log-level": "debug"}
	if err := srv.UpdateRuntime(RuntimeUpdate{
		CORSAllowOrigin:       "  https://ui.example  ",
		DisableIPv6:           true,
		ReadOnlyGlobalOptions: ro,
	}); err != nil {
		t.Fatalf("UpdateRuntime valid: %v", err)
	}
	ro["log-level"] = "error"

	for _, tc := range []struct {
		method string
		path   string
		wantM  string
	}{
		{http.MethodOptions, "/jsonrpc", "POST, GET, OPTIONS"},
		{http.MethodOptions, "/healthz", "GET, OPTIONS"},
		{http.MethodGet, "/healthz", ""},
		{http.MethodDelete, "/jsonrpc", ""},
	} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://ui.example" {
			t.Fatalf("%s %s ACAO = %q, want https://ui.example", tc.method, tc.path, got)
		}
		if tc.wantM != "" && rec.Header().Get("Access-Control-Allow-Methods") != tc.wantM {
			t.Fatalf("%s %s ACAM = %q, want %q", tc.method, tc.path, rec.Header().Get("Access-Control-Allow-Methods"), tc.wantM)
		}
	}

	wsReq := httptest.NewRequest(http.MethodGet, "https://rpc.example/jsonrpc", nil)
	wsReq.Header.Set("Origin", "https://ui.example")
	if _, err := srv.wsAcceptOptionsForRequest(wsReq); err != nil {
		t.Fatalf("wsAcceptOptionsForRequest allowed origin: %v", err)
	}

	ver := mustCallRPCOK[VersionDTO](t, srv.Handler(), "aria2.getVersion", `[]`)
	if slices.Contains(ver.EnabledFeatures, "IPv6") {
		t.Fatalf("expected IPv6 omitted when DisableIPv6=true, got %v", ver.EnabledFeatures)
	}
	gopts := mustCallRPCOK[map[string]string](t, srv.Handler(), "aria2.getGlobalOption", `[]`)
	if gopts["log-level"] != "debug" {
		t.Fatalf("log-level = %q, want debug", gopts["log-level"])
	}

	for _, bad := range []RuntimeUpdate{
		{CORSAllowOrigin: "https://bad\r\n.example"},
		{CORSAllowOrigin: "https://bad\n.example"},
		{CORSAllowOrigin: "https://bad\x00.example"},
		{CORSAllowOrigin: "*", ReadOnlyGlobalOptions: map[string]string{"not-allowlisted": "1"}},
	} {
		if err := srv.UpdateRuntime(bad); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("UpdateRuntime(%+v) = %v, want ErrInvalidConfig", bad, err)
		}
	}
	if srv.corsOrigin() != "https://ui.example" || !srv.runtimeConfig().disableIPv6 {
		t.Fatalf("invalid UpdateRuntime mutated state: %+v", srv.runtimeConfig())
	}

	if err := srv.UpdateRuntime(RuntimeUpdate{}); err != nil {
		t.Fatalf("UpdateRuntime reset: %v", err)
	}
	ver2 := mustCallRPCOK[VersionDTO](t, srv.Handler(), "aria2.getVersion", `[]`)
	if !slices.Contains(ver2.EnabledFeatures, "IPv6") {
		t.Fatalf("expected IPv6 restored, got %v", ver2.EnabledFeatures)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, "/jsonrpc", nil))
	if rec.Header().Get("Access-Control-Allow-Origin") != "" || rec.Header().Get("Access-Control-Allow-Methods") != "" {
		t.Fatalf("expected empty CORS headers, got %v", rec.Header())
	}
}

func assertUpdateRuntimeCORSConsistency(t *testing.T, srv *Server) {
	t.Helper()

	var stop atomic.Bool
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			defer stop.Store(true)
			return flipCORSOrigins(srv, 200)
		}); err != nil {
			return err
		}
		for _, path := range []string{"/jsonrpc", "/healthz"} {
			p := path
			if err := n.Go(func(context.Context) error {
				return checkCORSPreflightConsistent(srv, p, &stop)
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("CORS consistency check failed: %v", err)
	}
}

func flipCORSOrigins(srv *Server, count int) error {
	for i := range count {
		origin := ""
		if i%2 == 0 {
			origin = "https://flip.example"
		}
		if err := srv.UpdateRuntime(RuntimeUpdate{CORSAllowOrigin: origin}); err != nil {
			return err
		}
	}
	return nil
}

func checkCORSPreflightConsistent(srv *Server, path string, stop *atomic.Bool) error {
	for !stop.Load() {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, path, nil))
		hasOrigin := rec.Header().Get("Access-Control-Allow-Origin") != ""
		hasMethods := rec.Header().Get("Access-Control-Allow-Methods") != ""
		if hasOrigin != hasMethods {
			return errors.New("inconsistent CORS preflight headers")
		}
	}
	return nil
}

func TestServer_UpdateSecretAndShutdownFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilSrv *Server
	var zeroSrv Server
	if err := nilSrv.UpdateSecret(secret.None()); !errors.Is(err, ErrServerInvalid) {
		t.Fatalf("nil.UpdateSecret = %v, want ErrServerInvalid", err)
	}
	if err := zeroSrv.UpdateSecret(secret.None()); !errors.Is(err, ErrServerInvalid) {
		t.Fatalf("zero.UpdateSecret = %v, want ErrServerInvalid", err)
	}

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{Secret: secret.New("sec-1")}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	wsStay := newWSClient(nil, false)
	if !srv.registerWSConn(wsStay) {
		t.Fatal("registerWSConn failed")
	}
	wsStay.markAuthed()
	if err := srv.UpdateSecret(secret.New("sec-1")); err != nil {
		t.Fatalf("UpdateSecret(same): %v", err)
	}
	if !wsStay.authed.Load() {
		t.Fatal("equal UpdateSecret unexpectedly cleared existing WS authed state")
	}
	srv.unregisterWSConn(wsStay)

	if err := srv.UpdateSecret(secret.New("sec-2")); err != nil {
		t.Fatalf("UpdateSecret(sec-2): %v", err)
	}
	oldReq := `{"jsonrpc":"2.0","id":1,"method":"aria2.getVersion","params":["token:sec-1"]}`
	if rec := postRPCStatus(srv.Handler(), oldReq); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Unauthorized") {
		t.Fatalf("old token after rotate = (%d, %q), want Unauthorized", rec.Code, rec.Body.String())
	}
	oldMC := `{"jsonrpc":"2.0","id":2,"method":"system.multicall","params":["token:sec-1",[{"methodName":"aria2.getVersion"}]]}`
	if rec := postRPCStatus(srv.Handler(), oldMC); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Unauthorized") {
		t.Fatalf("old multicall token = (%d, %q), want Unauthorized", rec.Code, rec.Body.String())
	}
	newReq := `{"jsonrpc":"2.0","id":3,"method":"aria2.getVersion","params":["token:sec-2"]}`
	if rec := postRPCStatus(srv.Handler(), newReq); rec.Code != http.StatusOK {
		t.Fatalf("new token = (%d, %q), want 200", rec.Code, rec.Body.String())
	}
	newMC := `{"jsonrpc":"2.0","id":4,"method":"system.multicall","params":["token:sec-2",[{"methodName":"aria2.getVersion"}]]}`
	if rec := postRPCStatus(srv.Handler(), newMC); rec.Code != http.StatusOK {
		t.Fatalf("new multicall token = (%d, %q), want 200", rec.Code, rec.Body.String())
	}

	if err := srv.UpdateSecret(secret.None()); err != nil {
		t.Fatalf("UpdateSecret(None): %v", err)
	}
	noTok := `{"jsonrpc":"2.0","id":5,"method":"aria2.getVersion"}`
	if rec := postRPCStatus(srv.Handler(), noTok); rec.Code != http.StatusOK {
		t.Fatalf("unauthed after clear = (%d, %q), want 200", rec.Code, rec.Body.String())
	}

	if err := srv.UpdateSecret(secret.New("sec-3")); err != nil {
		t.Fatalf("UpdateSecret(sec-3): %v", err)
	}
	if rec := postRPCStatus(srv.Handler(), noTok); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Unauthorized") {
		t.Fatalf("unauthed after re-enable = (%d, %q), want Unauthorized", rec.Code, rec.Body.String())
	}

	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := srv.UpdateSecret(secret.None()); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("post-shutdown UpdateSecret(None) = %v, want ErrServerClosed", err)
	}
	if err := srv.UpdateSecret(secret.New("sec-4")); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("post-shutdown UpdateSecret(sec-4) = %v, want ErrServerClosed", err)
	}
	hasSecret, box := srv.currentSecret()
	if !hasSecret || box.IsValid() {
		t.Fatalf("post-shutdown secret state = (hasSecret=%v, valid=%v), want (true, false)", hasSecret, box.IsValid())
	}
}

func TestServer_UpdateSecretNonLoopbackWarning(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nonLoopBuf syncLogBuffer
	srv, err := newServerWithBackend(Config{
		ListenAddr: "0.0.0.0:0",
		Secret:     secret.New("init-sec"),
		Logger:     slog.New(slog.NewTextHandler(&nonLoopBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	if nonLoopBuf.String() != "" {
		t.Fatalf("unexpected warn with initial secret: %q", nonLoopBuf.String())
	}
	if err := srv.UpdateSecret(secret.New("next-sec")); err != nil {
		t.Fatalf("UpdateSecret(next): %v", err)
	}
	if nonLoopBuf.String() != "" {
		t.Fatalf("unexpected warn when rotating to valid secret: %q", nonLoopBuf.String())
	}
	if err := srv.UpdateSecret(secret.None()); err != nil {
		t.Fatalf("UpdateSecret(None): %v", err)
	}
	if !strings.Contains(nonLoopBuf.String(), "non-loopback") {
		t.Fatalf("expected non-loopback warn after clearing secret, got %q", nonLoopBuf.String())
	}
	firstCount := strings.Count(nonLoopBuf.String(), "non-loopback")
	if err := srv.UpdateSecret(secret.None()); err != nil {
		t.Fatalf("UpdateSecret(None again): %v", err)
	}
	if strings.Count(nonLoopBuf.String(), "non-loopback") != firstCount {
		t.Fatalf("expected no duplicate warn on no-op UpdateSecret(None), got %q", nonLoopBuf.String())
	}

	var loopBuf syncLogBuffer
	loopSrv, err := newServerWithBackend(Config{
		ListenAddr: "127.0.0.1:0",
		Secret:     secret.New("init-sec"),
		Logger:     slog.New(slog.NewTextHandler(&loopBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newServerWithBackend(loopback): %v", err)
	}
	if err := loopSrv.Start(context.Background()); err != nil {
		t.Fatalf("Start(loopback): %v", err)
	}
	defer func() { _ = loopSrv.Shutdown(context.Background()) }()
	if err := loopSrv.UpdateSecret(secret.None()); err != nil {
		t.Fatalf("loopback UpdateSecret(None): %v", err)
	}
	if loopBuf.String() != "" {
		t.Fatalf("unexpected warn on loopback clear: %q", loopBuf.String())
	}
}

func TestServer_UpdateSecretWebSocketGateAndRaces(t *testing.T) {
	defer goleak.VerifyNone(t)

	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 64})
	if err != nil {
		t.Fatalf("NewSystemBus: %v", err)
	}
	defer bus.Close()

	fb := newFakeBackend(t)
	fb.bus = bus
	srv, err := newServerWithBackend(Config{
		ListenAddr:      "127.0.0.1:0",
		Secret:          secret.New("ws-s1"),
		CORSAllowOrigin: DefaultCORSAllowOrigin,
	}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := "ws://" + srv.Addr() + "/jsonrpc"

	ws1 := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = ws1.CloseNow() }()
	ws2 := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = ws2.CloseNow() }()
	canary := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = canary.CloseNow() }()

	wsCallExpectID(t, ctx, ws1, "a1", `{"jsonrpc":"2.0","id":"a1","method":"aria2.getVersion","params":["token:ws-s1"]}`)
	syncWSConnected(t, ctx, ws2)

	if err := srv.UpdateSecret(secret.New("ws-s2")); err != nil {
		t.Fatalf("UpdateSecret(ws-s2): %v", err)
	}
	wsCallExpectID(t, ctx, canary, "c-a2", `{"jsonrpc":"2.0","id":"c-a2","method":"aria2.getVersion","params":["token:ws-s2"]}`)

	gid1, _ := task.ParseGID("aaaaaaaaaaaaaaaa")
	ev1, _ := events.NewTaskStateChanged(mustTestEventMeta(t, 1), gid1, task.StatePending, task.StateResolving)
	_ = bus.Publish(ev1)
	if m, g := readWSNotification(t, ctx, canary); m != notifyDownloadStart || g != gid1.String() {
		t.Fatalf("canary ev1 = (%q, %q)", m, g)
	}

	wsCallExpectID(t, ctx, ws1, "ws1-reauth", `{"jsonrpc":"2.0","id":"ws1-reauth","method":"aria2.getVersion","params":["token:ws-s2"]}`)

	gid2, _ := task.ParseGID("bbbbbbbbbbbbbbbb")
	ev2, _ := events.NewTaskStateChanged(mustTestEventMeta(t, 2), gid2, task.StatePending, task.StateResolving)
	_ = bus.Publish(ev2)
	if m, g := readWSNotification(t, ctx, ws1); m != notifyDownloadStart || g != gid2.String() {
		t.Fatalf("ws1 ev2 after reauth = (%q, %q)", m, g)
	}
	if m, g := readWSNotification(t, ctx, canary); m != notifyDownloadStart || g != gid2.String() {
		t.Fatalf("canary ev2 = (%q, %q)", m, g)
	}

	if err := srv.UpdateSecret(secret.None()); err != nil {
		t.Fatalf("UpdateSecret(None): %v", err)
	}
	gid3, _ := task.ParseGID("cccccccccccccccc")
	ev3, _ := events.NewTaskStateChanged(mustTestEventMeta(t, 3), gid3, task.StatePending, task.StateResolving)
	_ = bus.Publish(ev3)
	if m, g := readWSNotification(t, ctx, ws2); m != notifyDownloadStart || g != gid3.String() {
		t.Fatalf("ws2 ev3 after clear = (%q, %q)", m, g)
	}
}

func TestServer_UpdateSecretAuthHookQueuedDropAndConcurrency(t *testing.T) {
	defer goleak.VerifyNone(t)

	srv, err := newServerWithBackend(Config{Secret: secret.New("s1")}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	c := newWSClient(nil, false)
	if !srv.registerWSConn(c) {
		t.Fatal("registerWSConn failed")
	}
	defer srv.unregisterWSConn(c)
	if err := srv.UpdateSecret(secret.New("s2")); err != nil {
		t.Fatalf("UpdateSecret(s2): %v", err)
	}
	if hasSec, matched := srv.verifySecretWithHook("s1", c.markAuthed); !hasSec || matched || c.authed.Load() {
		t.Fatalf("stale s1 verify = (%v, %v, authed=%v), want (true, false, false)", hasSec, matched, c.authed.Load())
	}
	if hasSec, matched := srv.verifySecretWithHook("s2", c.markAuthed); !hasSec || !matched || !c.authed.Load() {
		t.Fatalf("current s2 verify = (%v, %v, authed=%v), want (true, true, true)", hasSec, matched, c.authed.Load())
	}
	assertAuthHookAtomicAgainstUpdateSecret(t, srv, c)

	assertQueuedNotificationDroppedWhenUnauthed(t, srv)

	assertWSRegisterAndAuthRaceFree(t, srv)
}

func assertAuthHookAtomicAgainstUpdateSecret(t *testing.T, srv *Server, c *wsClient) {
	t.Helper()

	inHook := make(chan struct{})
	updateDone := make(chan error, 1)
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			<-inHook
			updateDone <- srv.UpdateSecret(secret.New("s2-next"))
			return nil
		}); err != nil {
			return err
		}
		if hasSec, matched := srv.verifySecretWithHook("s2", func() {
			close(inHook)
			select {
			case err := <-updateDone:
				t.Errorf("UpdateSecret finished while verifySecretWithHook held RLock: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			c.markAuthed()
		}); !hasSec || !matched {
			t.Errorf("s2 verify during barrier = (%v, %v), want (true, true)", hasSec, matched)
		}
		return nil
	}); err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	if err := <-updateDone; err != nil {
		t.Fatalf("UpdateSecret(s2-next): %v", err)
	}
	if c.authed.Load() {
		t.Fatal("stale hook promotion survived concurrent UpdateSecret(s2-next)")
	}
}

func assertQueuedNotificationDroppedWhenUnauthed(t *testing.T, srv *Server) {
	t.Helper()

	qc := newWSClient(nil, false)
	if !srv.registerWSConn(qc) {
		t.Fatal("registerWSConn failed")
	}
	defer srv.unregisterWSConn(qc)
	qc.markAuthed()

	if !qc.tryEnqueueNotification([]byte(`{"jsonrpc":"2.0","method":"aria2.onDownloadStart"}`)) {
		t.Fatal("tryEnqueueNotification failed")
	}
	if err := srv.UpdateSecret(secret.New("s3")); err != nil {
		t.Fatalf("UpdateSecret(s3): %v", err)
	}
	if qc.authed.Load() {
		t.Fatal("expected qc.authed=false after UpdateSecret")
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
	if err := srv.wsNursery.Go(func(context.Context) error {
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

func assertWSRegisterAndAuthRaceFree(t *testing.T, srv *Server) {
	t.Helper()

	authClient := newWSClient(nil, false)
	if !srv.registerWSConn(authClient) {
		t.Fatal("registerWSConn(authClient) failed")
	}
	defer srv.unregisterWSConn(authClient)

	var keptMu sync.Mutex
	var kept []*wsClient
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error { return rotateSecretsToFinal(srv, 200) }); err != nil {
			return err
		}
		if err := n.Go(func(context.Context) error { return hammerWSAuth(srv, authClient, 200) }); err != nil {
			return err
		}
		return n.Go(func(context.Context) error { return churnWSRegistrations(srv, 100, &keptMu, &kept) })
	}); err != nil {
		t.Fatalf("concurrent WS/UpdateSecret failed: %v", err)
	}
	if authClient.authed.Load() {
		t.Fatal("stale race-sec auth survived UpdateSecret(final-sec)")
	}
	for i, c := range kept {
		if c.authed.Load() {
			t.Fatalf("kept client %d left authed=true after UpdateSecret(final-sec)", i)
		}
		srv.unregisterWSConn(c)
	}
}

func rotateSecretsToFinal(srv *Server, count int) error {
	for i := range count {
		next := secret.None()
		if i%2 == 0 {
			next = secret.New("race-sec")
		}
		if err := srv.UpdateSecret(next); err != nil {
			return err
		}
	}
	return srv.UpdateSecret(secret.New("final-sec"))
}

func hammerWSAuth(srv *Server, c *wsClient, count int) error {
	for range count {
		srv.verifySecretWithHook("race-sec", c.markAuthed)
	}
	return nil
}

func churnWSRegistrations(srv *Server, count int, mu *sync.Mutex, kept *[]*wsClient) error {
	for i := range count {
		c := newWSClient(nil, false)
		if !srv.registerWSConn(c) {
			continue
		}
		if i%3 == 0 {
			mu.Lock()
			*kept = append(*kept, c)
			mu.Unlock()
		} else {
			srv.unregisterWSConn(c)
		}
	}
	return nil
}

func TestServer_DynamicSubHandlers(t *testing.T) {
	defer goleak.VerifyNone(t)

	h1 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("native1:" + r.URL.Path))
	})
	h2 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("native2:" + r.URL.Path))
	})
	u1 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("webui1:" + r.URL.Path))
	})
	u2 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("webui2:" + r.URL.Path))
	})

	var nilSrv *Server
	var zeroSrv Server
	nilSrv.SetNativeAPI(h1)
	nilSrv.SetWebUI(u1)
	zeroSrv.SetNativeAPI(h1)
	zeroSrv.SetWebUI(u1)

	srv, err := newServerWithBackend(Config{}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	nativePaths := []string{"/api/v2/health", "/metrics", "/debug/pprof/", "/debug/pprof"}
	for _, p := range append(slices.Clone(nativePaths), "/", "/app") {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("initial GET %s = %d, want 404", p, rec.Code)
		}
	}

	srv.SetNativeAPI(h1)
	srv.SetWebUI(u1)
	for _, p := range nativePaths {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK || rec.Body.String() != "native1:"+p {
			t.Fatalf("mounted GET %s = (%d, %q)", p, rec.Code, rec.Body.String())
		}
	}
	uiRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiRec, httptest.NewRequest(http.MethodGet, "/app", nil))
	if uiRec.Code != http.StatusOK || uiRec.Body.String() != "webui1:/app" {
		t.Fatalf("mounted GET /app = (%d, %q)", uiRec.Code, uiRec.Body.String())
	}

	srv.SetNativeAPI(nil)
	for _, p := range nativePaths {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Header().Get("Content-Type"), "text/html") {
			t.Fatalf("unmounted GET %s = (%d, ct=%q, body=%q), want 404 non-HTML", p, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
	}

	srv.SetNativeAPI(h1)
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	srv.SetNativeAPI(h2)
	srv.SetWebUI(u2)
	recAfter := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recAfter, httptest.NewRequest(http.MethodGet, "/api/v2/health", nil))
	if recAfter.Code != http.StatusOK || recAfter.Body.String() != "native1:/api/v2/health" {
		t.Fatalf("SetNativeAPI(h2) after Shutdown = (%d, %q), want native1 preserved", recAfter.Code, recAfter.Body.String())
	}
	uiAfter := httptest.NewRecorder()
	srv.Handler().ServeHTTP(uiAfter, httptest.NewRequest(http.MethodGet, "/app", nil))
	if uiAfter.Code != http.StatusOK || uiAfter.Body.String() != "webui1:/app" {
		t.Fatalf("SetWebUI(u2) after Shutdown = (%d, %q), want webui1 preserved", uiAfter.Code, uiAfter.Body.String())
	}
	srv.SetNativeAPI(nil)
	srv.SetWebUI(nil)
	for _, p := range []string{"/api/v2/health", "/"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("post-shutdown cleared GET %s = %d, want 404", p, rec.Code)
		}
	}
	srv.SetNativeAPI(h2)
	srv.SetWebUI(u2)
	for _, p := range []string{"/api/v2/health", "/"} {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("post-shutdown remount GET %s = %d, want 404", p, rec.Code)
		}
	}
}
