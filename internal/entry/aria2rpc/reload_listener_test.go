package aria2rpc

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/secret"
	"go.uber.org/goleak"
)

func httpGetHealthz(scheme, addr string, tlsCfg *tls.Config) (int, error) {
	tr := &http.Transport{
		TLSClientConfig:   tlsCfg,
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	resp, err := client.Get(scheme + "://" + addr + "/healthz")
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func assertAddrRebindable(t *testing.T, addr string) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("expected %s to be released/rebindable, got: %v", addr, err)
	}
	_ = ln.Close()
}

type stubErrListener struct {
	net.Listener
	closeErr error
	closes   int
}

func (l *stubErrListener) Close() error {
	l.closes++
	if l.Listener != nil {
		_ = l.Listener.Close()
	}
	return l.closeErr
}

func TestDynamicTLSListener_CloseIdempotent(t *testing.T) {
	wantErr := errors.New("boom-close")
	raw, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	stub := &stubErrListener{Listener: raw, closeErr: wantErr}
	dyn := newDynamicTLSListener(stub, nil)
	if dyn.isClosed() {
		t.Fatal("new dynamicTLSListener reported closed")
	}
	if err := dyn.Close(); !errors.Is(err, wantErr) {
		t.Fatalf("first Close = %v, want %v", err, wantErr)
	}
	if !dyn.isClosed() {
		t.Fatal("expected isClosed=true after first Close")
	}
	if err := dyn.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
	if stub.closes != 1 {
		t.Fatalf("underlying Close called %d times, want 1", stub.closes)
	}
}

func TestServer_ListenerValidationAndLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	var nilSrv *Server
	var zeroSrv Server
	if _, err := nilSrv.PrepareListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true); !errors.Is(err, ErrServerInvalid) {
		t.Fatalf("nil.PrepareListener = %v, want ErrServerInvalid", err)
	}
	if _, _, err := nilSrv.ReloadListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true); !errors.Is(err, ErrServerInvalid) {
		t.Fatalf("nil.ReloadListener = %v, want ErrServerInvalid", err)
	}
	if _, err := zeroSrv.PrepareListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true); !errors.Is(err, ErrServerInvalid) {
		t.Fatalf("zero.PrepareListener = %v, want ErrServerInvalid", err)
	}
	if _, _, err := zeroSrv.ReloadListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true); !errors.Is(err, ErrServerInvalid) {
		t.Fatalf("zero.ReloadListener = %v, want ErrServerInvalid", err)
	}

	var nilPrep *PreparedListener
	var zeroPrep PreparedListener
	if nilPrep.IsValid() || zeroPrep.IsValid() {
		t.Fatal("nil/zero PreparedListener must report IsValid() == false")
	}
	if _, _, err := nilPrep.Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nilPrep.Commit = %v, want ErrInvalidConfig", err)
	}
	if _, _, err := zeroPrep.Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("zeroPrep.Commit = %v, want ErrInvalidConfig", err)
	}
	nilPrep.Abort()
	zeroPrep.Abort()

	srv, err := newServerWithBackend(Config{ListenAddr: "127.0.0.1:0"}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if _, err := srv.PrepareListener(ctx, "", false, nil, secret.None(), false); !errors.Is(err, ErrServerNotStarted) {
		t.Fatalf("pre-Start PrepareListener = %v, want ErrServerNotStarted", err)
	}
	if _, _, err := srv.ReloadListener(ctx, "", false, nil, secret.None(), false); !errors.Is(err, ErrServerNotStarted) {
		t.Fatalf("pre-Start ReloadListener = %v, want ErrServerNotStarted", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(ctx) }()

	var nilCtx context.Context
	if _, err := srv.PrepareListener(nilCtx, "", false, nil, secret.None(), false); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil ctx PrepareListener = %v, want ErrInvalidConfig", err)
	}
	for _, blank := range []string{"", "   "} {
		if _, err := srv.PrepareListener(ctx, blank, false, nil, secret.None(), true); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("blank rebind addr %q = %v, want ErrInvalidConfig", blank, err)
		}
	}

	assertInvalidTLSPEMRejected(t, srv)
	assertPreparedListenerAbortAndDuplicateCommit(t, srv)

	pending, err := srv.PrepareListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true)
	if err != nil {
		t.Fatalf("PrepareListener(pending): %v", err)
	}
	pendingAddr := pending.ln.Addr().String()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, _, err := pending.Commit(); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("pending.Commit after Shutdown = %v, want ErrServerClosed", err)
	}
	assertAddrRebindable(t, pendingAddr)
	if _, err := srv.PrepareListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("post-Shutdown PrepareListener = %v, want ErrServerClosed", err)
	}
	if _, _, err := srv.ReloadListener(ctx, "", false, nil, secret.None(), false); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("post-Shutdown ReloadListener = %v, want ErrServerClosed", err)
	}
	unstartedClosed, err := newServerWithBackend(Config{ListenAddr: "127.0.0.1:0"}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newServerWithBackend(unstartedClosed): %v", err)
	}
	if err := unstartedClosed.Shutdown(ctx); err != nil {
		t.Fatalf("unstartedClosed.Shutdown: %v", err)
	}
	if _, err := unstartedClosed.PrepareListener(ctx, "", false, nil, secret.None(), false); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("unstartedClosed.PrepareListener = %v, want ErrServerClosed", err)
	}
}

func assertInvalidTLSPEMRejected(t *testing.T, srv *Server) {
	t.Helper()
	cert1, key1, _ := mustSelfSignedTLSPEM(t)
	_, key2, _ := mustSelfSignedTLSPEM(t)
	cases := []struct {
		name string
		cert []byte
		key  secret.Box
	}{
		{"zero_byte_cert_and_valid_empty_key", []byte{}, secret.New("")},
		{"cert_only", cert1, secret.None()},
		{"key_only", nil, key1},
		{"zero_byte_cert_valid_key", []byte{}, key1},
		{"valid_cert_zero_byte_key", cert1, secret.New("")},
		{"mismatched_pair", cert1, key2},
		{"malformed_key", cert1, secret.New("not-a-pem")},
	}
	for _, tc := range cases {
		if _, err := srv.PrepareListener(context.Background(), "", true, tc.cert, tc.key, false); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%s: PrepareListener = %v, want ErrInvalidConfig", tc.name, err)
		}
	}
}

func assertPreparedListenerAbortAndDuplicateCommit(t *testing.T, srv *Server) {
	t.Helper()
	ctx := context.Background()
	origAddr := srv.Addr()

	pAbort, err := srv.PrepareListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true)
	if err != nil {
		t.Fatalf("PrepareListener(abort): %v", err)
	}
	if !pAbort.IsValid() {
		t.Fatal("expected pAbort.IsValid() == true")
	}
	stagedAddr := pAbort.ln.Addr().String()
	pAbort.Abort()
	pAbort.Abort()
	if pAbort.IsValid() {
		t.Fatal("expected pAbort.IsValid() == false after Abort")
	}
	if _, _, err := pAbort.Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Commit after Abort = %v, want ErrInvalidConfig", err)
	}
	if srv.Addr() != origAddr {
		t.Fatalf("Abort changed srv.Addr %s -> %s", origAddr, srv.Addr())
	}
	assertAddrRebindable(t, stagedAddr)

	pCommit, err := srv.PrepareListener(ctx, "", false, nil, secret.None(), false)
	if err != nil {
		t.Fatalf("PrepareListener(noop): %v", err)
	}
	gotAddr, drain, err := pCommit.Commit()
	if err != nil || gotAddr != origAddr || drain != nil {
		t.Fatalf("Commit(noop) = (%q, %v, %v), want (%q, nil, nil)", gotAddr, drain != nil, err, origAddr)
	}
	if pCommit.IsValid() {
		t.Fatal("expected pCommit.IsValid() == false after Commit")
	}
	if _, _, err := pCommit.Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("duplicate Commit = %v, want ErrInvalidConfig", err)
	}
	pCommit.Abort()
}

func TestServer_TLSRotationAndPlaintextSwitchSamePort(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	cert1, key1, cliTLS1 := mustSelfSignedTLSPEM(t)
	cert2, key2, cliTLS2 := mustSelfSignedTLSPEM(t)

	var logBuf syncLogBuffer
	srv, err := newServerWithBackend(Config{
		ListenAddr: "127.0.0.1:0",
		Logger:     slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelError})),
	}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(ctx) }()

	addr := srv.Addr()
	if code, err := httpGetHealthz("http", addr, nil); err != nil || code != http.StatusOK {
		t.Fatalf("initial HTTP = (%d, %v)", code, err)
	}

	gotAddr, drain, err := srv.ReloadListener(ctx, addr, true, cert1, key1, false)
	if err != nil || gotAddr != addr || drain != nil {
		t.Fatalf("HTTP->HTTPS = (%q, %v, %v)", gotAddr, drain != nil, err)
	}
	if code, err := httpGetHealthz("https", addr, cliTLS1); err != nil || code != http.StatusOK {
		t.Fatalf("HTTPS(cert1) = (%d, %v)", code, err)
	}

	if _, _, err := srv.ReloadListener(ctx, addr, false, nil, secret.None(), false); err != nil {
		t.Fatalf("ReloadListener(updateTLS=false): %v", err)
	}
	if _, _, err := srv.ReloadListener(ctx, addr, true, []byte{}, secret.New(""), false); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("ReloadListener(0-byte PEM) = %v, want ErrInvalidConfig", err)
	}
	if code, err := httpGetHealthz("https", addr, cliTLS1); err != nil || code != http.StatusOK {
		t.Fatalf("HTTPS(cert1) after no-op/failed reload = (%d, %v)", code, err)
	}

	if gotAddr, drain, err = srv.ReloadListener(ctx, addr, true, cert2, key2, false); err != nil || gotAddr != addr || drain != nil {
		t.Fatalf("cert1->cert2 = (%q, %v, %v)", gotAddr, drain != nil, err)
	}
	if code, err := httpGetHealthz("https", addr, cliTLS2); err != nil || code != http.StatusOK {
		t.Fatalf("HTTPS(cert2) = (%d, %v)", code, err)
	}
	if _, err := httpGetHealthz("https", addr, cliTLS1); err == nil {
		t.Fatal("expected old CA cliTLS1 to fail after rotating to cert2")
	}

	if gotAddr, drain, err = srv.ReloadListener(ctx, addr, true, nil, secret.None(), false); err != nil || gotAddr != addr || drain != nil {
		t.Fatalf("HTTPS->HTTP = (%q, %v, %v)", gotAddr, drain != nil, err)
	}
	if code, err := httpGetHealthz("http", addr, nil); err != nil || code != http.StatusOK {
		t.Fatalf("HTTP after downgrade = (%d, %v)", code, err)
	}
	if logBuf.String() != "" {
		t.Fatalf("unexpected error logs: %q", logBuf.String())
	}
}

func TestServer_PortOnlyRebindPreservesTLS(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	certPEM, keyBox, pemCliTLS := mustSelfSignedTLSPEM(t)
	srvTLS, cfgCliTLS := mustSelfSignedTLS(t)

	cases := []struct {
		name   string
		cfg    Config
		cliTLS *tls.Config
	}{
		{"PEM", Config{ListenAddr: "127.0.0.1:0", TLSCertPEM: certPEM, TLSKeyPEM: keyBox}, pemCliTLS},
		{"TLSConfig", Config{ListenAddr: "127.0.0.1:0", TLSConfig: srvTLS}, cfgCliTLS},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := newServerWithBackend(tc.cfg, newFakeBackend(t))
			if err != nil {
				t.Fatalf("newServerWithBackend: %v", err)
			}
			if err := srv.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer func() { _ = srv.Shutdown(ctx) }()

			oldAddr := srv.Addr()
			newAddr, drain, err := srv.ReloadListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true)
			if err != nil {
				t.Fatalf("ReloadListener(port-only rebind): %v", err)
			}
			if newAddr == oldAddr || srv.Addr() != newAddr || drain == nil {
				t.Fatalf("rebind = (%q, drain=%v), old=%q srv.Addr=%q", newAddr, drain != nil, oldAddr, srv.Addr())
			}
			if code, err := httpGetHealthz("https", newAddr, tc.cliTLS); err != nil || code != http.StatusOK {
				t.Fatalf("HTTPS on new port %s = (%d, %v)", newAddr, code, err)
			}
			drain()
			drain()
		})
	}
}

func TestServer_RebindRollbackEarlyCloseAndDrain(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	var errLog syncLogBuffer
	entered := make(chan struct{})
	release := make(chan struct{})
	slowAPI := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("slow-ok"))
	})

	srv, err := newServerWithBackend(Config{
		ListenAddr: "127.0.0.1:0",
		NativeAPI:  slowAPI,
		Logger:     slog.New(slog.NewTextHandler(&errLog, &slog.HandlerOptions{Level: slog.LevelError})),
	}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(ctx) }()
	addr0 := srv.Addr()

	occupied, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen occupied: %v", err)
	}
	defer func() { _ = occupied.Close() }()
	if _, _, err := srv.ReloadListener(ctx, occupied.Addr().String(), false, nil, secret.None(), true); err == nil {
		t.Fatal("expected error rebinding to occupied port")
	}
	if srv.Addr() != addr0 {
		t.Fatalf("failed rebind changed addr %s -> %s", addr0, srv.Addr())
	}

	if same, drain, err := srv.ReloadListener(ctx, "127.0.0.1:0", false, nil, secret.None(), false); err != nil || same != addr0 || drain != nil {
		t.Fatalf("rebind=false changed port: (%q, %v, %v), want (%q, nil, nil)", same, drain != nil, err, addr0)
	}

	addr1 := assertInFlightRebindAndEarlyClose(t, srv, addr0, entered, release)

	addr2, _, err := srv.ReloadListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true)
	if err != nil || addr2 == addr1 {
		t.Fatalf("second rebind = (%q, %v)", addr2, err)
	}
	srv.mu.Lock()
	drainingCount := len(srv.drainingServers)
	srv.mu.Unlock()
	if drainingCount == 0 {
		t.Fatal("expected old server tracked in drainingServers before drainOld")
	}
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown with uncalled drainOld: %v", err)
	}
	if strings.Contains(errLog.String(), "aria2rpc http serve error") {
		t.Fatalf("unexpected serve error log on rebind: %q", errLog.String())
	}
}

func assertInFlightRebindAndEarlyClose(t *testing.T, srv *Server, addr0 string, entered <-chan struct{}, release chan struct{}) string {
	t.Helper()
	ctx := context.Background()
	slowStatus := make(chan int, 1)
	slowErr := make(chan error, 1)
	var addr1 string
	if err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			fetchSlowStatus("http://"+addr0+"/api/v2/slow", slowStatus, slowErr)
			return nil
		}); err != nil {
			return err
		}
		<-entered
		defer close(release)
		prep, pErr := srv.PrepareListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true)
		if pErr != nil {
			return pErr
		}
		var drain1 func()
		addr1, drain1, pErr = prep.Commit()
		if pErr != nil {
			return pErr
		}
		dialer := &net.Dialer{Timeout: time.Second}
		if conn, dErr := dialer.DialContext(ctx, "tcp", addr0); dErr == nil {
			_ = conn.Close()
			return fmt.Errorf("old listener %s still accepted new connection after Commit", addr0)
		}
		code, gErr := httpGetHealthz("http", addr1, nil)
		if gErr != nil {
			return fmt.Errorf("new listener %s healthz: %w", addr1, gErr)
		}
		if code != http.StatusOK {
			return fmt.Errorf("new listener %s healthz status = %d, want 200", addr1, code)
		}
		drain1()
		drain1()
		return nil
	}); err != nil {
		t.Fatalf("in-flight rebind check: %v", err)
	}
	select {
	case rErr := <-slowErr:
		t.Fatalf("in-flight slow request failed: %v", rErr)
	case code := <-slowStatus:
		if code != http.StatusOK {
			t.Fatalf("in-flight slow status = %d, want 200", code)
		}
	}
	return addr1
}

func fetchSlowStatus(url string, statusCh chan<- int, errCh chan<- error) {
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	resp, err := c.Get(url)
	if err != nil {
		errCh <- err
		return
	}
	_ = resp.Body.Close()
	statusCh <- resp.StatusCode
}

func TestServer_RebindNonLoopbackWarning(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	var warnBuf syncLogBuffer
	srv, err := newServerWithBackend(Config{
		ListenAddr: "127.0.0.1:0",
		Logger:     slog.New(slog.NewTextHandler(&warnBuf, &slog.HandlerOptions{Level: slog.LevelWarn})),
	}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(ctx) }()

	if warnBuf.String() != "" {
		t.Fatalf("unexpected loopback warn: %q", warnBuf.String())
	}
	_, drain, err := srv.ReloadListener(ctx, "0.0.0.0:0", false, nil, secret.None(), true)
	if err != nil {
		t.Fatalf("ReloadListener(0.0.0.0:0): %v", err)
	}
	if drain != nil {
		drain()
	}
	if !strings.Contains(warnBuf.String(), "non-loopback") {
		t.Fatalf("expected non-loopback warn after rebind, got %q", warnBuf.String())
	}
}

func TestServer_ConcurrentReloadListenerAndShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	certPEM, keyBox, _ := mustSelfSignedTLSPEM(t)

	srv, err := newServerWithBackend(Config{ListenAddr: "127.0.0.1:0"}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		for i := range 4 {
			worker := i
			if err := n.Go(func(context.Context) error {
				return runConcurrentReloadWorker(ctx, srv, worker, certPEM, keyBox)
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("concurrent reloads: %v", err)
	}
	if _, drain, err := srv.ReloadListener(ctx, "", true, nil, secret.None(), false); err != nil || drain != nil {
		t.Fatalf("reset to HTTP: (%v, %v)", drain != nil, err)
	}
	if code, err := httpGetHealthz("http", srv.Addr(), nil); err != nil || code != http.StatusOK {
		t.Fatalf("healthz after concurrent reloads = (%d, %v)", code, err)
	}
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	assertConcurrentReloadAndCanceledShutdown(t, certPEM, keyBox)
}

func runConcurrentReloadWorker(ctx context.Context, srv *Server, worker int, certPEM []byte, keyBox secret.Box) error {
	for i := range 6 {
		rebind := (worker+i)%2 == 0
		updateTLS := (worker+i)%3 == 0
		var cert []byte
		key := secret.None()
		if updateTLS && i%2 == 0 {
			cert, key = certPEM, keyBox
		}
		_, drain, err := srv.ReloadListener(ctx, "127.0.0.1:0", updateTLS, cert, key, rebind)
		if err != nil {
			return err
		}
		if drain != nil {
			drain()
		}
	}
	return nil
}

func assertConcurrentReloadAndCanceledShutdown(t *testing.T, certPEM []byte, keyBox secret.Box) {
	t.Helper()
	ctx := context.Background()

	srv, err := newServerWithBackend(Config{ListenAddr: "127.0.0.1:0"}, newFakeBackend(t))
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, lateDrain, err := srv.ReloadListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true)
	if err != nil {
		t.Fatalf("initial rebind: %v", err)
	}

	if err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			return runReloadUntilClosed(ctx, srv, certPEM, keyBox)
		}); err != nil {
			return err
		}
		return n.Go(func(context.Context) error {
			canceledCtx, cancel := context.WithCancel(ctx)
			cancel()
			_ = srv.Shutdown(canceledCtx)
			return nil
		})
	}); err != nil {
		t.Fatalf("concurrent reload+shutdown: %v", err)
	}
	if lateDrain != nil {
		lateDrain()
	}
}

func runReloadUntilClosed(ctx context.Context, srv *Server, certPEM []byte, keyBox secret.Box) error {
	for range 10 {
		_, drain, rErr := srv.ReloadListener(ctx, "127.0.0.1:0", true, certPEM, keyBox, true)
		if drain != nil {
			drain()
		}
		if errors.Is(rErr, ErrServerClosed) {
			return nil
		}
		if rErr != nil {
			return rErr
		}
	}
	return nil
}
