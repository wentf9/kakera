package httpserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/secret"
	"go.uber.org/goleak"
)

func assertAddrRebindable(t *testing.T, addr string) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		t.Fatalf("expected %s to be released/rebindable, got: %v", addr, err)
	}
	_ = ln.Close()
}

func assertHTTPSHealthzCN(t *testing.T, addr string, pool *x509.CertPool, wantCN string) {
	t.Helper()
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			RootCAs:    pool,
			ServerName: "localhost",
			MinVersion: tls.VersionTLS12,
		},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	resp, err := client.Get("https://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("HTTPS GET /healthz (%s): %v", wantCN, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTPS /healthz status = %d, want 200", resp.StatusCode)
	}
	if resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 || resp.TLS.PeerCertificates[0].Subject.CommonName != wantCN {
		t.Fatalf("peer CN mismatch: got %+v, want %q", resp.TLS, wantCN)
	}
}

func TestReloadListener_ValidationAndPreparedLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	var nilSrv *Server
	var zeroSrv Server
	for _, srv := range []*Server{nilSrv, &zeroSrv} {
		if _, err := srv.PrepareListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true); !errors.Is(err, ErrServerInvalid) {
			t.Fatalf("invalid PrepareListener = %v, want ErrServerInvalid", err)
		}
		if _, _, err := srv.ReloadListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true); !errors.Is(err, ErrServerInvalid) {
			t.Fatalf("invalid ReloadListener = %v, want ErrServerInvalid", err)
		}
	}

	var nilPrep *PreparedListener
	var zeroPrep PreparedListener
	if nilPrep.IsValid() || zeroPrep.IsValid() {
		t.Fatal("nil/zero PreparedListener must report IsValid()==false")
	}
	if _, _, err := nilPrep.Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nilPrep.Commit = %v, want ErrInvalidConfig", err)
	}
	if _, _, err := zeroPrep.Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("zeroPrep.Commit = %v, want ErrInvalidConfig", err)
	}
	nilPrep.Abort()
	zeroPrep.Abort()

	srv, err := NewServer(Config{ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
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

	var nilCtx context.Context
	if _, err := srv.PrepareListener(nilCtx, "", false, nil, secret.None(), false); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil ctx PrepareListener = %v, want ErrInvalidConfig", err)
	}
	if _, err := srv.PrepareListener(ctx, "   ", false, nil, secret.None(), true); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("blank rebind addr = %v, want ErrInvalidConfig", err)
	}
	if _, err := srv.PrepareListener(ctx, "", true, []byte("bad"), secret.New("bad"), false); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("bad TLS PEM = %v, want ErrInvalidConfig", err)
	}

	// Abort releases prepared listener and renders duplicate Commit fail-closed.
	prep, err := srv.PrepareListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true)
	if err != nil {
		t.Fatalf("PrepareListener(rebind): %v", err)
	}
	if !prep.IsValid() {
		t.Fatal("fresh PreparedListener must report IsValid()==true")
	}
	prepAddr := prep.ln.Addr().String()
	prep.Abort()
	prep.Abort()
	if prep.IsValid() {
		t.Fatal("aborted PreparedListener must report IsValid()==false")
	}
	if _, _, err := prep.Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Commit after Abort = %v, want ErrInvalidConfig", err)
	}
	assertAddrRebindable(t, prepAddr)

	// Commit after Shutdown returns ErrServerClosed and releases prepared listener.
	pending, err := srv.PrepareListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true)
	if err != nil {
		t.Fatalf("PrepareListener(pending): %v", err)
	}
	pendingAddr := pending.ln.Addr().String()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if _, _, err := pending.Commit(); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("Commit after Shutdown = %v, want ErrServerClosed", err)
	}
	assertAddrRebindable(t, pendingAddr)
}

func TestReloadListener_InPlaceTLSRotationAndPlaintextSwitch(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	certA, keyA, poolA := generateTestCertPEM(t, "rot-a.local")
	certB, keyB, poolB := generateTestCertPEM(t, "rot-b.local")

	srv, err := NewServer(Config{ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(ctx) }()
	addr := srv.Addr()

	// 1. Plaintext baseline.
	code, _, _ := doHTTPGet(t, "http://"+addr+"/healthz", nil)
	if code != http.StatusOK {
		t.Fatalf("baseline HTTP /healthz = %d", code)
	}

	// 2. Same-port upgrade to TLS cert A.
	gotAddr, drain, err := srv.ReloadListener(ctx, "", true, certA, keyA, false)
	if err != nil || gotAddr != addr || drain != nil {
		t.Fatalf("ReloadListener(certA) = (%q, %v, %v)", gotAddr, drain != nil, err)
	}
	assertHTTPSHealthzCN(t, addr, poolA, "rot-a.local")

	// 3. Same-port rotation to TLS cert B.
	gotAddr, drain, err = srv.ReloadListener(ctx, "", true, certB, keyB, false)
	if err != nil || gotAddr != addr || drain != nil {
		t.Fatalf("ReloadListener(certB) = (%q, %v, %v)", gotAddr, drain != nil, err)
	}
	assertHTTPSHealthzCN(t, addr, poolB, "rot-b.local")

	// 4. Same-port downgrade back to plaintext.
	gotAddr, drain, err = srv.ReloadListener(ctx, "", true, nil, secret.None(), false)
	if err != nil || gotAddr != addr || drain != nil {
		t.Fatalf("ReloadListener(plain) = (%q, %v, %v)", gotAddr, drain != nil, err)
	}
	code, _, _ = doHTTPGet(t, "http://"+addr+"/healthz", nil)
	if code != http.StatusOK {
		t.Fatalf("post-downgrade HTTP /healthz = %d", code)
	}
}

func TestReloadListener_RebindGracefulDrainOld(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	entered := make(chan struct{})
	release := make(chan struct{})
	slowAPI := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("finished"))
		case <-r.Context().Done():
		}
	})

	srv, err := NewServer(Config{
		ListenAddr: "127.0.0.1:0",
		NativeAPI:  slowAPI,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(ctx) }()
	oldAddr := srv.Addr()

	n, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	slowDone := make(chan string, 1)
	if err := n.Go(func(context.Context) error {
		tr := &http.Transport{DisableKeepAlives: true}
		defer tr.CloseIdleConnections()
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
		resp, rErr := client.Get("http://" + oldAddr + "/kakera/api/v1/slow")
		if rErr != nil {
			slowDone <- "err:" + rErr.Error()
			return nil
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		slowDone <- string(b)
		return nil
	}); err != nil {
		t.Fatalf("spawn slow req: %v", err)
	}

	<-entered

	// Two-phase rebind to a new port while slow request is active on oldAddr.
	prep, err := srv.PrepareListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true)
	if err != nil {
		close(release)
		t.Fatalf("PrepareListener: %v", err)
	}
	newAddr, drainOld, err := prep.Commit()
	if err != nil || newAddr == "" || newAddr == oldAddr || drainOld == nil {
		close(release)
		t.Fatalf("Commit = (%q, %v, %v)", newAddr, drainOld != nil, err)
	}
	if srv.Addr() != newAddr {
		close(release)
		t.Fatalf("srv.Addr() = %q, want %q", srv.Addr(), newAddr)
	}

	// New port immediately serves /healthz while old port is released and draining.
	code, _, _ := doHTTPGet(t, "http://"+newAddr+"/healthz", nil)
	if code != http.StatusOK {
		close(release)
		t.Fatalf("newAddr /healthz = %d", code)
	}
	assertAddrRebindable(t, oldAddr)

	// Trigger graceful drainOld (idempotent) and let in-flight request finish cleanly.
	drainOld()
	drainOld()
	close(release)
	if got := <-slowDone; got != "finished" {
		t.Fatalf("in-flight request on draining server = %q, want \"finished\"", got)
	}
	if err := n.Close(); err != nil {
		t.Fatalf("nursery Close: %v", err)
	}
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestReloadListener_ConcurrentReloadAndShutdownNoDeadlock(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	certA, keyA, _ := generateTestCertPEM(t, "race-a.local")
	certB, keyB, _ := generateTestCertPEM(t, "race-b.local")

	srv, err := NewServer(Config{ListenAddr: "127.0.0.1:0"})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	n, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	for i := range 2 {
		id := i
		if err := n.Go(func(context.Context) error {
			for step := range 10 {
				var drain func()
				var rErr error
				switch (id + step) % 3 {
				case 0:
					_, drain, rErr = srv.ReloadListener(ctx, "127.0.0.1:0", false, nil, secret.None(), true)
				case 1:
					_, drain, rErr = srv.ReloadListener(ctx, "", true, certA, keyA, false)
				default:
					_, drain, rErr = srv.ReloadListener(ctx, "", true, certB, keyB, false)
				}
				if rErr == nil && drain != nil {
					drain()
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("spawn reloader: %v", err)
		}
	}

	// Concurrent Shutdown (and a second canceled-ctx Shutdown) must complete without deadlock.
	if err := n.Go(func(context.Context) error {
		_ = srv.Shutdown(ctx)
		return nil
	}); err != nil {
		t.Fatalf("spawn Shutdown: %v", err)
	}
	if err := n.Go(func(context.Context) error {
		cCtx, cancel := context.WithCancel(ctx)
		cancel()
		_ = srv.Shutdown(cCtx)
		return nil
	}); err != nil {
		t.Fatalf("spawn canceled Shutdown: %v", err)
	}

	if err := n.Close(); err != nil {
		t.Fatalf("nursery Close: %v", err)
	}
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("final Shutdown: %v", err)
	}
}
