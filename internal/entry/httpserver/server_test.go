package httpserver

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/secret"
	"go.uber.org/goleak"
)

func doHTTPGet(t *testing.T, url string, tlsCfg *tls.Config) (int, string, http.Header) {
	t.Helper()
	tr := &http.Transport{
		TLSClientConfig:   tlsCfg,
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body %s: %v", url, err)
	}
	return resp.StatusCode, string(body), resp.Header
}

func TestServer_InvalidAndZeroValue(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	var nilSrv *Server
	var zeroSrv Server
	for _, srv := range []*Server{nilSrv, &zeroSrv} {
		if srv.IsValid() {
			t.Fatal("invalid server must report IsValid()==false")
		}
		if srv.Addr() != "" {
			t.Fatalf("invalid server Addr() = %q", srv.Addr())
		}
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		assertJSONErrorCode(t, w, http.StatusServiceUnavailable, codeServiceUnavailable)

		if err := srv.Start(ctx); !errors.Is(err, ErrServerInvalid) {
			t.Fatalf("Start = %v, want ErrServerInvalid", err)
		}
		if err := srv.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrServerInvalid) {
			t.Fatalf("UpdateRuntime = %v, want ErrServerInvalid", err)
		}
		if err := srv.UpdateCompatMounts(nil); !errors.Is(err, ErrServerInvalid) {
			t.Fatalf("UpdateCompatMounts = %v, want ErrServerInvalid", err)
		}
		srv.SetNativeAPI(nil)
		srv.SetWebUI(nil)
		if err := srv.Shutdown(ctx); err != nil {
			t.Fatalf("Shutdown = %v, want nil", err)
		}
		if err := srv.Close(); err != nil {
			t.Fatalf("Close = %v, want nil", err)
		}
	}
}

func TestServer_ConfigValidation(t *testing.T) {
	defer goleak.VerifyNone(t)
	certPEM, keyPEM, _ := generateTestCertPEM(t, "cfg-val.local")

	badConfigs := []Config{
		{ReadHeaderTimeout: -time.Second},
		{IdleTimeout: -time.Second},
		{CORSAllowOrigin: "https://bad\r\n.example"},
		{TLSCertPEM: certPEM},
		{TLSKeyPEM: keyPEM},
		{TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12}, TLSCertPEM: certPEM, TLSKeyPEM: keyPEM},
		{CompatMounts: []CompatMount{{Name: "bad", Prefix: "/kakera/x", Handler: &stubValidHandler{valid: true}}}},
		{CompatMounts: []CompatMount{{Name: "empty_no_intrinsic", Prefix: "", Handler: &stubValidHandler{valid: true}}}},
		{CompatMounts: []CompatMount{{Name: "nil", Prefix: "/compat/x", Handler: nil}}},
	}
	for i, cfg := range badConfigs {
		if _, err := NewServer(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("case %d: NewServer = %v, want ErrInvalidConfig", i, err)
		}
	}
}

func TestServer_LifecycleHTTP(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	srv, err := NewServer(Config{
		ListenAddr:      "127.0.0.1:0",
		CORSAllowOrigin: "https://ui.example",
		NativeAPI:       &stubValidHandler{valid: true, tag: "api"},
		WebUI:           &stubValidHandler{valid: true, tag: "ui"},
		CompatMounts: []CompatMount{
			{Name: "aria2", Prefix: "/compat/aria2", Handler: &stubValidHandler{valid: true, tag: "aria2"}},
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if !srv.IsValid() || srv.Addr() != "" {
		t.Fatalf("fresh server invalid or already bound: valid=%v addr=%q", srv.IsValid(), srv.Addr())
	}
	var nilCtx context.Context
	if err := srv.Start(nilCtx); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Start(nil) = %v, want ErrInvalidConfig", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := srv.Start(ctx); !errors.Is(err, ErrServerAlreadyStarted) {
		t.Fatalf("second Start = %v, want ErrServerAlreadyStarted", err)
	}
	base := "http://" + srv.Addr()

	code, body, hdr := doHTTPGet(t, base+"/healthz", nil)
	if code != http.StatusOK || body != `{"status":"ok"}` || hdr.Get("Vary") != "Origin" {
		t.Fatalf("GET /healthz = (%d,%q,%v)", code, body, hdr)
	}
	code, body, _ = doHTTPGet(t, base+"/kakera/api/v1/tasks", nil)
	if code != http.StatusOK || body != "api:/kakera/api/v1/tasks" {
		t.Fatalf("GET /kakera/api/v1/tasks = (%d,%q)", code, body)
	}
	code, body, _ = doHTTPGet(t, base+"/kakera/api/v2/tasks", nil)
	if code != http.StatusNotFound || !strings.Contains(body, `"code":"not_found"`) {
		t.Fatalf("GET /kakera/api/v2/tasks = (%d,%q)", code, body)
	}
	code, body, _ = doHTTPGet(t, base+"/compat/aria2/jsonrpc", nil)
	if code != http.StatusOK || body != "aria2:/jsonrpc" {
		t.Fatalf("GET /compat/aria2/jsonrpc = (%d,%q)", code, body)
	}
	code, body, _ = doHTTPGet(t, base+"/", nil)
	if code != http.StatusOK || body != "ui:/" {
		t.Fatalf("GET / = (%d,%q)", code, body)
	}

	// Dynamic updates while live.
	if err := srv.UpdateRuntime(RuntimeUpdate{CORSAllowOrigin: "*", EnableMetrics: true, EnablePprof: true}); err != nil {
		t.Fatalf("UpdateRuntime: %v", err)
	}
	code, body, _ = doHTTPGet(t, base+"/metrics", nil)
	if code != http.StatusOK || body != "api:/metrics" {
		t.Fatalf("GET /metrics = (%d,%q)", code, body)
	}
	srv.SetNativeAPI(nil)
	srv.SetWebUI(nil)
	code, _, _ = doHTTPGet(t, base+"/kakera/api/v1/tasks", nil)
	if code != http.StatusNotFound {
		t.Fatalf("cleared NativeAPI status = %d, want 404", code)
	}
	code, _, _ = doHTTPGet(t, base+"/", nil)
	if code != http.StatusNotFound {
		t.Fatalf("cleared WebUI status = %d, want 404", code)
	}

	assertServerPostShutdownClosed(t, srv)
}

func assertServerPostShutdownClosed(t *testing.T, srv *Server) {
	t.Helper()
	ctx := context.Background()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("Close after Shutdown: %v", err)
	}
	if err := srv.Start(ctx); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("Start after Shutdown = %v, want ErrServerClosed", err)
	}
	if err := srv.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("UpdateRuntime after Shutdown = %v, want ErrServerClosed", err)
	}
	if err := srv.UpdateCompatMounts(nil); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("UpdateCompatMounts after Shutdown = %v, want ErrServerClosed", err)
	}
}

func TestServer_LifecycleTLS(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	certPEM, keyPEM, pool := generateTestCertPEM(t, "srv-tls.local")
	tlsSrv, err := NewServer(Config{
		ListenAddr: "127.0.0.1:0",
		TLSCertPEM: certPEM,
		TLSKeyPEM:  keyPEM,
	})
	if err != nil {
		t.Fatalf("NewServer TLS: %v", err)
	}
	if err := tlsSrv.Start(ctx); err != nil {
		t.Fatalf("Start TLS: %v", err)
	}
	defer func() { _ = tlsSrv.Close() }()
	code, body, _ := doHTTPGet(t, "https://"+tlsSrv.Addr()+"/healthz", &tls.Config{
		RootCAs:    pool,
		ServerName: "localhost",
		MinVersion: tls.VersionTLS12,
	})
	if code != http.StatusOK || body != `{"status":"ok"}` {
		t.Fatalf("HTTPS /healthz = (%d,%q)", code, body)
	}
}

func TestServer_CloseUnblocksInFlightShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	entered := make(chan struct{})
	release := make(chan struct{})
	slowAPI := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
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

	n, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	if err := n.Go(func(context.Context) error {
		client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
		resp, reqErr := client.Get("http://" + srv.Addr() + "/kakera/api/v1/slow")
		if reqErr == nil {
			_ = resp.Body.Close()
		}
		return nil
	}); err != nil {
		t.Fatalf("spawn slow client: %v", err)
	}

	<-entered

	shutdownReturned := make(chan struct{})
	if err := n.Go(func(context.Context) error {
		defer close(shutdownReturned)
		slowCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(slowCtx)
		return nil
	}); err != nil {
		t.Fatalf("spawn Shutdown: %v", err)
	}

	// Close() must force-close the active server and unblock Shutdown promptly.
	doneClose := make(chan struct{})
	if err := n.Go(func(context.Context) error {
		defer close(doneClose)
		_ = srv.Close()
		return nil
	}); err != nil {
		t.Fatalf("spawn Close: %v", err)
	}

	select {
	case <-doneClose:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("Close() did not unblock in-flight Shutdown promptly")
	}
	select {
	case <-shutdownReturned:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("Shutdown() did not finish after Close()")
	}
	close(release)
	if err := n.Close(); err != nil {
		t.Fatalf("nursery Close: %v", err)
	}
}

func TestServer_RealTCP_WebSocketHijackEndToEnd(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	wsMount := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/jsonrpc" {
			http.NotFound(w, r)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijacker", http.StatusInternalServerError)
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
		_, _ = rw.WriteString("ok:" + line)
		_ = rw.Flush()
	})

	srv, err := NewServer(Config{
		ListenAddr:      "127.0.0.1:0",
		CORSAllowOrigin: "*",
		CompatMounts:    []CompatMount{{Name: "aria2", Prefix: "/compat/aria2", Handler: wsMount}},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = srv.Shutdown(ctx) }()

	conn, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", srv.Addr())
	if err != nil {
		t.Fatalf("dial tcp: %v", err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	rawReq := "GET /compat/aria2/jsonrpc HTTP/1.1\r\nHost: " + srv.Addr() + "\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n"
	if _, err := io.WriteString(conn, rawReq); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("WS upgrade = (%d, %v)", resp.StatusCode, resp.Header)
	}
	if _, err := io.WriteString(conn, "hello\n"); err != nil {
		t.Fatalf("write ws frame: %v", err)
	}
	got, err := br.ReadString('\n')
	if err != nil || got != "ok:hello\n" {
		t.Fatalf("ws echo = (%q, %v)", got, err)
	}
}

func TestServer_ConcurrentRequestsHotReloadAndShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	a := &stubValidHandler{valid: true, tag: "a"}
	b := &stubValidHandler{valid: true, tag: "b"}
	srv, err := NewServer(Config{
		ListenAddr:      "127.0.0.1:0",
		CORSAllowOrigin: "*",
		NativeAPI:       a,
		WebUI:           b,
		TLSKeyPEM:       secret.None(),
		CompatMounts: []CompatMount{
			{Name: "a", Prefix: "/compat/a", Handler: a},
			{Name: "b", Prefix: "/compat/b", Handler: b},
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	base := "http://" + srv.Addr()

	n, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	for range 3 {
		if err := n.Go(func(context.Context) error {
			tr := &http.Transport{DisableKeepAlives: true}
			defer tr.CloseIdleConnections()
			client := &http.Client{Transport: tr, Timeout: 2 * time.Second}
			paths := []string{"/healthz", "/kakera/api/v1/tasks", "/compat/a/x", "/compat/b/x", "/"}
			for i := range 25 {
				resp, rErr := client.Get(base + paths[i%len(paths)])
				if rErr == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("spawn worker: %v", err)
		}
	}
	if err := n.Go(func(context.Context) error {
		for i := range 20 {
			if i%2 == 0 {
				_ = srv.UpdateCompatMounts([]CompatMount{
					{Name: "a", Prefix: "/compat/b", Handler: a},
					{Name: "b", Prefix: "/compat/a", Handler: b},
				})
				_ = srv.UpdateRuntime(RuntimeUpdate{CORSAllowOrigin: "https://ui.example", EnableMetrics: true})
			} else {
				_ = srv.UpdateCompatMounts([]CompatMount{
					{Name: "a", Prefix: "/compat/a", Handler: a},
					{Name: "b", Prefix: "/compat/b", Handler: b},
				})
				_ = srv.UpdateRuntime(RuntimeUpdate{CORSAllowOrigin: "*", EnablePprof: true})
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("spawn updater: %v", err)
	}
	if err := n.Close(); err != nil {
		t.Fatalf("nursery Close: %v", err)
	}
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}
