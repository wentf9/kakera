package httpserver

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	jsonv2 "encoding/json/v2"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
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

func generateTestCertPEM(t *testing.T, commonName string) (certPEM []byte, keyPEM secret.Box, pool *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ecdsa key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		t.Fatalf("generate serial: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: commonName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyRaw := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	keyPEM = secret.New(string(keyRaw))
	clear(keyRaw)

	pool = x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("append generated cert to pool failed")
	}
	return certPEM, keyPEM, pool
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
	defer goleak.VerifyNone(t)
	wantErr := errors.New("close-boom")
	raw, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	stub := &stubErrListener{Listener: raw, closeErr: wantErr}
	dyn := newDynamicTLSListener(stub, nil)
	if dyn.isClosed() {
		t.Fatal("fresh dynamicTLSListener reported closed")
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
		t.Fatalf("underlying Close count = %d, want 1", stub.closes)
	}
}

func TestDynamicTLSListener_HotSwapPlaintextAndTLS(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	certA, keyA, poolA := generateTestCertPEM(t, "cert-a.local")
	certB, keyB, poolB := generateTestCertPEM(t, "cert-b.local")
	tlsA, err := parseTLSPEM(certA, keyA)
	if err != nil {
		t.Fatalf("parseTLSPEM A: %v", err)
	}
	tlsB, err := parseTLSPEM(certB, keyB)
	if err != nil {
		t.Fatalf("parseTLSPEM B: %v", err)
	}

	rawLn, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	dyn := newDynamicTLSListener(rawLn, nil)
	defer func() { _ = dyn.Close() }()

	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	if err := nursery.Go(func(context.Context) error {
		for {
			conn, aErr := dyn.Accept()
			if aErr != nil {
				return nil
			}
			_, _ = conn.Write([]byte("pong"))
			_ = conn.Close()
		}
	}); err != nil {
		t.Fatalf("nursery.Go: %v", err)
	}

	addr := dyn.Addr().String()

	// 1. Plaintext mode.
	plainConn, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		t.Fatalf("dial plaintext: %v", err)
	}
	got, err := io.ReadAll(plainConn)
	_ = plainConn.Close()
	if err != nil || string(got) != "pong" {
		t.Fatalf("plaintext read = (%q, %v), want (\"pong\", nil)", string(got), err)
	}

	// 2. Switch to TLS cert A.
	dyn.setTLSConfig(tlsA)
	assertTLSPeerCN(t, addr, poolA, "cert-a.local")

	// 3. Hot-swap to TLS cert B.
	dyn.setTLSConfig(tlsB)
	assertTLSPeerCN(t, addr, poolB, "cert-b.local")

	// 4. Switch back to plaintext.
	dyn.setTLSConfig(nil)
	plainConn2, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		t.Fatalf("dial plaintext 2: %v", err)
	}
	got2, err := io.ReadAll(plainConn2)
	_ = plainConn2.Close()
	if err != nil || string(got2) != "pong" {
		t.Fatalf("plaintext read 2 = (%q, %v), want (\"pong\", nil)", string(got2), err)
	}

	_ = dyn.Close()
	if err := nursery.Close(); err != nil {
		t.Fatalf("nursery.Close: %v", err)
	}
}

func assertTLSPeerCN(t *testing.T, addr string, pool *x509.CertPool, wantCN string) {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 2 * time.Second}, "tcp", addr, &tls.Config{
		RootCAs:    pool,
		ServerName: "localhost",
		MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("tls dial (%s): %v", wantCN, err)
	}
	defer func() { _ = conn.Close() }()
	state := conn.ConnectionState()
	if len(state.PeerCertificates) == 0 || state.PeerCertificates[0].Subject.CommonName != wantCN {
		t.Fatalf("peer CN mismatch: got %+v, want %q", state.PeerCertificates, wantCN)
	}
	got, err := io.ReadAll(conn)
	if err != nil || string(got) != "pong" {
		t.Fatalf("tls read = (%q, %v), want (\"pong\", nil)", string(got), err)
	}
}

func TestParseTLSPEM_And_ResolveTLSConfig(t *testing.T) {
	defer goleak.VerifyNone(t)
	certPEM, keyPEM, _ := generateTestCertPEM(t, "parse-test.local")

	if cfg, err := parseTLSPEM(nil, secret.None()); err != nil || cfg != nil {
		t.Fatalf("empty parseTLSPEM = (%v, %v), want (nil, nil)", cfg, err)
	}
	if _, err := parseTLSPEM(certPEM, secret.None()); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("cert-only parseTLSPEM = %v, want ErrInvalidConfig", err)
	}
	if _, err := parseTLSPEM(nil, keyPEM); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("key-only parseTLSPEM = %v, want ErrInvalidConfig", err)
	}
	if _, err := parseTLSPEM([]byte("not-a-cert"), secret.New("not-a-key")); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("bad PEM parseTLSPEM = %v, want ErrInvalidConfig", err)
	}

	parsed, err := parseTLSPEM(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("valid parseTLSPEM: %v", err)
	}
	if parsed == nil || len(parsed.Certificates) != 1 || parsed.MinVersion != tls.VersionTLS12 {
		t.Fatalf("unexpected parsed TLS config: %+v", parsed)
	}

	// Mutual exclusion in resolveTLSConfig.
	callerCfg := &tls.Config{Certificates: parsed.Certificates}
	if _, err := resolveTLSConfig(callerCfg, certPEM, secret.None()); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("TLSConfig+cert = %v, want ErrInvalidConfig", err)
	}
	if _, err := resolveTLSConfig(callerCfg, nil, keyPEM); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("TLSConfig+key = %v, want ErrInvalidConfig", err)
	}
	if _, err := resolveTLSConfig(callerCfg, certPEM, keyPEM); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("TLSConfig+both = %v, want ErrInvalidConfig", err)
	}

	// Cloning and default MinVersion.
	resolved, err := resolveTLSConfig(callerCfg, nil, secret.None())
	if err != nil {
		t.Fatalf("resolveTLSConfig(TLSConfig): %v", err)
	}
	if resolved == callerCfg || resolved.MinVersion != tls.VersionTLS12 {
		t.Fatalf("expected cloned TLS config with MinVersion TLS1.2, got same=%v min=%#x", resolved == callerCfg, resolved.MinVersion)
	}
	callerCfg.MinVersion = tls.VersionTLS13
	resolved13, err := resolveTLSConfig(callerCfg, nil, secret.None())
	if err != nil || resolved13.MinVersion != tls.VersionTLS13 {
		t.Fatalf("explicit MinVersion TLS1.3 not preserved: err=%v min=%#x", err, resolved13.MinVersion)
	}

	// Fallback to PEM resolution.
	resolvedPEM, err := resolveTLSConfig(nil, certPEM, keyPEM)
	if err != nil || resolvedPEM == nil || len(resolvedPEM.Certificates) != 1 {
		t.Fatalf("resolveTLSConfig(PEM) = (%v, %v)", resolvedPEM, err)
	}
}

func TestNormalizeCORSAllowOrigin(t *testing.T) {
	defer goleak.VerifyNone(t)
	valid := []struct {
		in   string
		want string
	}{
		{in: "", want: ""},
		{in: "   ", want: ""},
		{in: DefaultCORSAllowOrigin, want: "*"},
		{in: "  *  ", want: "*"},
		{in: "  https://ui.example.com  ", want: "https://ui.example.com"},
		{in: "\thttps://ui.example.com\t", want: "https://ui.example.com"},
	}
	for _, tc := range valid {
		got, err := normalizeCORSAllowOrigin(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("normalizeCORSAllowOrigin(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
	}

	invalid := []string{
		"https://bad\r\n.example",
		"https://bad\n.example",
		"https://bad\x00.example",
		"https://bad.example\r\n",
		"\nhttps://bad.example",
		"https://bad\x7f.example",
		"https://bad\x1f.example",
		"https://bad\t.example",
	}
	for _, bad := range invalid {
		if got, err := normalizeCORSAllowOrigin(bad); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("normalizeCORSAllowOrigin(%q) = (%q, %v), want ErrInvalidConfig", bad, got, err)
		}
	}
}

func TestApplyCORSOrigin(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Empty disables CORS completely.
	recEmpty := httptest.NewRecorder()
	applyCORSOrigin(recEmpty, "")
	if got := recEmpty.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("empty origin set ACAO=%q", got)
	}
	if got := recEmpty.Header().Values("Vary"); len(got) != 0 {
		t.Fatalf("empty origin set Vary=%v", got)
	}

	// Wildcard "*" sets ACAO without Vary: Origin.
	recStar := httptest.NewRecorder()
	applyCORSOrigin(recStar, "*")
	if got := recStar.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("wildcard ACAO=%q, want *", got)
	}
	if got := recStar.Header().Values("Vary"); len(got) != 0 {
		t.Fatalf("wildcard should not add Vary, got %v", got)
	}

	// Explicit origin sets ACAO + Vary: Origin without duplicating or clobbering existing Vary.
	recExplicit := httptest.NewRecorder()
	recExplicit.Header().Set("Vary", "Accept-Encoding")
	applyCORSOrigin(recExplicit, "https://ui.example.com")
	applyCORSOrigin(recExplicit, "https://ui.example.com")
	if got := recExplicit.Header().Get("Access-Control-Allow-Origin"); got != "https://ui.example.com" {
		t.Fatalf("explicit ACAO=%q", got)
	}
	varyJoined := strings.Join(recExplicit.Header().Values("Vary"), ", ")
	if !strings.Contains(varyJoined, "Accept-Encoding") || strings.Count(strings.ToLower(varyJoined), "origin") != 1 {
		t.Fatalf("unexpected Vary headers: %v", recExplicit.Header().Values("Vary"))
	}
}

func TestIsWebSocketUpgrade(t *testing.T) {
	defer goleak.VerifyNone(t)
	if isWebSocketUpgrade(nil) {
		t.Fatal("nil request must not match WebSocket upgrade")
	}

	cases := []struct {
		name string
		hdrs map[string][]string
		want bool
	}{
		{name: "plain_get", hdrs: nil, want: false},
		{name: "upgrade_only", hdrs: map[string][]string{"Upgrade": {"websocket"}}, want: false},
		{name: "connection_only", hdrs: map[string][]string{"Connection": {"Upgrade"}}, want: false},
		{name: "wrong_upgrade", hdrs: map[string][]string{"Connection": {"Upgrade"}, "Upgrade": {"h2c"}}, want: false},
		{
			name: "standard_ws",
			hdrs: map[string][]string{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}},
			want: true,
		},
		{
			name: "multi_token_mixed_case",
			hdrs: map[string][]string{"Connection": {"keep-alive, UPGRADE"}, "Upgrade": {"foo, WebSocket"}},
			want: true,
		},
		{
			name: "multi_header_lines",
			hdrs: map[string][]string{"Connection": {"keep-alive", "upgrade"}, "Upgrade": {"websocket"}},
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/compat/aria2/jsonrpc", nil)
			for k, vals := range tc.hdrs {
				for _, v := range vals {
					req.Header.Add(k, v)
				}
			}
			if got := isWebSocketUpgrade(req); got != tc.want {
				t.Fatalf("isWebSocketUpgrade = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWriteJSONError_And_HandleHealthz(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, tc := range []struct {
		status int
		code   string
		msg    string
	}{
		{http.StatusBadRequest, codeBadRequest, "bad path https://user:supersecret@example.com/a"},
		{http.StatusNotFound, codeNotFound, "endpoint not found"},
		{http.StatusServiceUnavailable, codeServiceUnavailable, ErrServerInvalid.Error()},
	} {
		rec := httptest.NewRecorder()
		writeJSONError(rec, tc.status, tc.code, tc.msg)
		if rec.Code != tc.status {
			t.Fatalf("status=%d, want %d", rec.Code, tc.status)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Fatalf("Content-Type=%q", ct)
		}
		var body jsonErrorBody
		if err := jsonv2.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal error body: %v (raw=%s)", err, rec.Body.String())
		}
		if body.Code != tc.code {
			t.Fatalf("body.Code=%q, want %q", body.Code, tc.code)
		}
		if strings.Contains(body.Message, "supersecret") {
			t.Fatalf("error message leaked secret: %q", body.Message)
		}
	}

	// Nil request to handleHealthz fails closed with 400 JSON error.
	recNil := httptest.NewRecorder()
	handleHealthz(recNil, nil, "*")
	if recNil.Code != http.StatusBadRequest {
		t.Fatalf("nil req healthz status=%d, want 400", recNil.Code)
	}

	// GET with explicit origin.
	recGet := httptest.NewRecorder()
	handleHealthz(recGet, httptest.NewRequest(http.MethodGet, "/healthz", nil), "https://ui.example")
	if recGet.Code != http.StatusOK || recGet.Body.String() != `{"status":"ok"}` {
		t.Fatalf("GET /healthz = (%d, %q)", recGet.Code, recGet.Body.String())
	}
	if recGet.Header().Get("Access-Control-Allow-Origin") != "https://ui.example" ||
		recGet.Header().Get("Vary") != "Origin" {
		t.Fatalf("GET /healthz headers = %v", recGet.Header())
	}

	// OPTIONS with CORS enabled vs disabled.
	recOpt := httptest.NewRecorder()
	handleHealthz(recOpt, httptest.NewRequest(http.MethodOptions, "/healthz", nil), "*")
	if recOpt.Code != http.StatusNoContent ||
		recOpt.Header().Get("Access-Control-Allow-Origin") != "*" ||
		recOpt.Header().Get("Access-Control-Allow-Methods") != "GET, OPTIONS" {
		t.Fatalf("OPTIONS /healthz (*) = (%d, %v)", recOpt.Code, recOpt.Header())
	}
	recOptDisabled := httptest.NewRecorder()
	handleHealthz(recOptDisabled, httptest.NewRequest(http.MethodOptions, "/healthz", nil), "")
	if recOptDisabled.Code != http.StatusNoContent ||
		recOptDisabled.Header().Get("Access-Control-Allow-Origin") != "" ||
		recOptDisabled.Header().Get("Access-Control-Allow-Methods") != "" {
		t.Fatalf("OPTIONS /healthz ('') = (%d, %v)", recOptDisabled.Code, recOptDisabled.Header())
	}

	// POST -> 405 Method Not Allowed.
	recPost := httptest.NewRecorder()
	handleHealthz(recPost, httptest.NewRequest(http.MethodPost, "/healthz", nil), "*")
	if recPost.Code != http.StatusMethodNotAllowed || recPost.Header().Get("Allow") != "GET, OPTIONS" {
		t.Fatalf("POST /healthz = (%d, %v)", recPost.Code, recPost.Header())
	}
}
