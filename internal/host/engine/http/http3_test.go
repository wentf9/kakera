package http_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	nethttp "net/http"
	"net/http/httptest"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go/http3"
	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/ports"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
)

func generateEphemeralLoopbackCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("x509.ParseCertificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        leaf,
	}, pool
}

func startLoopbackHTTP3Server(
	t *testing.T,
	handler nethttp.Handler,
) (baseURL string, certPool *x509.CertPool, stop func()) {
	t.Helper()

	cert, pool := generateEphemeralLoopbackCert(t)
	udpConn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.ListenPacket udp4: %v", err)
	}

	serverTLS := http3.ConfigureTLSConfig(&tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
	})
	srv := &http3.Server{
		TLSConfig: serverTLS,
		Handler:   handler,
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = udpConn.Close()
		t.Fatalf("conc.NewNursery: %v", err)
	}
	if err := nursery.Go(func(_ context.Context) error {
		serveErr := srv.Serve(udpConn)
		if serveErr != nil && !errors.Is(serveErr, nethttp.ErrServerClosed) && !errors.Is(serveErr, net.ErrClosed) {
			return serveErr
		}
		return nil
	}); err != nil {
		_ = udpConn.Close()
		_ = nursery.Close()
		t.Fatalf("nursery.Go(http3.Serve): %v", err)
	}

	stop = func() {
		_ = srv.Close()
		_ = udpConn.Close()
		_ = nursery.Close()
	}
	return fmt.Sprintf("https://%s", udpConn.LocalAddr().String()), pool, stop
}

type staticHTTP3DNS struct {
	addr netip.Addr
}

func (d staticHTTP3DNS) LookupIPAddr(_ context.Context, _ string) ([]netip.Addr, error) {
	return []netip.Addr{d.addr}, nil
}

func TestHTTP3_RealLoopbackProbeAndFetchRange(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := bytes.Repeat([]byte("Kakera-HTTP3-QUIC-payload-0123456789!"), 2048)
	modTime := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)

	var headProto atomic.Int32
	var getProto atomic.Int32
	handler := nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		switch r.Method {
		case nethttp.MethodHead:
			headProto.Store(int32(r.ProtoMajor))
		case nethttp.MethodGet:
			getProto.Store(int32(r.ProtoMajor))
		}
		w.Header().Set("ETag", `"h3-etag-v1"`)
		nethttp.ServeContent(w, r, "release.bin", modTime, bytes.NewReader(payload))
	})

	baseURL, certPool, stopServer := startLoopbackHTTP3Server(t, handler)
	defer stopServer()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		EnableHTTP3:           true,
		DefaultConnectTimeout: 2 * time.Second,
		DefaultRequestTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() {
		if closeErr := fetcher.Close(); closeErr != nil {
			t.Errorf("fetcher.Close: %v", closeErr)
		}
	}()

	ctx := context.Background()
	targetURL := baseURL + "/release.bin"
	opts := ports.FetchOptions{
		SkipVerifyTLS: true,
	}

	meta, err := fetcher.Probe(ctx, []string{targetURL}, opts)
	if err != nil {
		t.Fatalf("Probe over HTTP/3: %v", err)
	}
	if got := headProto.Load(); got != 3 {
		t.Fatalf("server observed HEAD ProtoMajor = %d, want 3 (HTTP/3)", got)
	}
	if meta.ContentLength != int64(len(payload)) || !meta.AcceptRanges || meta.ETag != `"h3-etag-v1"` {
		t.Fatalf("unexpected Probe meta over HTTP/3: %+v", meta)
	}

	const rangeStart, rangeEnd int64 = 1024, 9216
	opts.ExpectedETag = meta.ETag
	rc, err := fetcher.FetchRange(ctx, targetURL, rangeStart, rangeEnd, opts)
	if err != nil {
		t.Fatalf("FetchRange over HTTP/3: %v", err)
	}
	gotBytes, err := io.ReadAll(rc)
	closeErr := rc.Close()
	if err != nil {
		t.Fatalf("ReadAll over HTTP/3: %v", err)
	}
	if closeErr != nil {
		t.Fatalf("Close range body over HTTP/3: %v", closeErr)
	}
	if got := getProto.Load(); got != 3 {
		t.Fatalf("server observed GET ProtoMajor = %d, want 3 (HTTP/3)", got)
	}
	if !bytes.Equal(gotBytes, payload[rangeStart:rangeEnd]) {
		t.Fatalf("HTTP/3 range bytes mismatch: len=%d, want %d", len(gotBytes), rangeEnd-rangeStart)
	}

	dnsFetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		EnableHTTP3:           true,
		DNS:                   staticHTTP3DNS{addr: netip.MustParseAddr("127.0.0.1")},
		TLSConfig:             &tls.Config{RootCAs: certPool, MinVersion: tls.VersionTLS12},
		DefaultConnectTimeout: 2 * time.Second,
		DefaultRequestTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher(dnsFetcher): %v", err)
	}
	defer func() { _ = dnsFetcher.Close() }()

	_, port, err := net.SplitHostPort(baseURL[len("https://"):])
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	dnsMeta, err := dnsFetcher.Probe(ctx, []string{"https://localhost:" + port + "/release.bin"}, ports.FetchOptions{})
	if err != nil {
		t.Fatalf("Probe with custom DNS + RootCAs over HTTP/3: %v", err)
	}
	if dnsMeta.ContentLength != int64(len(payload)) {
		t.Fatalf("dnsMeta.ContentLength = %d, want %d", dnsMeta.ContentLength, len(payload))
	}
}

func TestHTTP3_FallbackToTCPHTTPSWhenNoUDPListener(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := []byte("fallback-over-tcp-https-h1-or-h2-payload")
	modTime := time.Date(2026, time.May, 2, 8, 0, 0, 0, time.UTC)

	var seenProto atomic.Int32
	srv := httptest.NewUnstartedServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		seenProto.Store(int32(r.ProtoMajor))
		w.Header().Set("ETag", `"tcp-fallback-v1"`)
		nethttp.ServeContent(w, r, "fallback.bin", modTime, bytes.NewReader(payload))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		EnableHTTP3:           true,
		DefaultConnectTimeout: 300 * time.Millisecond,
		DefaultRequestTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() {
		if closeErr := fetcher.Close(); closeErr != nil {
			t.Errorf("fetcher.Close: %v", closeErr)
		}
	}()

	ctx := context.Background()
	opts := ports.FetchOptions{SkipVerifyTLS: true}

	meta, err := fetcher.Probe(ctx, []string{srv.URL + "/fallback.bin"}, opts)
	if err != nil {
		t.Fatalf("Probe with HTTP/3->TCP fallback: %v", err)
	}
	if meta.ContentLength != int64(len(payload)) || !meta.AcceptRanges {
		t.Fatalf("unexpected fallback Probe meta: %+v", meta)
	}

	rc, err := fetcher.FetchRange(ctx, srv.URL+"/fallback.bin", 9, 24, opts)
	if err != nil {
		t.Fatalf("FetchRange with HTTP/3->TCP fallback: %v", err)
	}
	data, err := io.ReadAll(rc)
	closeErr := rc.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("read/close fallback body: read=%v close=%v", err, closeErr)
	}
	if !bytes.Equal(data, payload[9:24]) {
		t.Fatalf("fallback range data = %q, want %q", data, payload[9:24])
	}
	if proto := seenProto.Load(); proto != 1 && proto != 2 {
		t.Fatalf("expected TCP fallback ProtoMajor 1 or 2, got %d", proto)
	}
}

func TestHTTP3_UntrustedCertFailsClosedAndProxyBypassesHTTP3(t *testing.T) {
	defer goleak.VerifyNone(t)

	handler := nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		nethttp.ServeContent(w, r, "secure.bin", time.Now(), bytes.NewReader([]byte("secret-bytes")))
	})
	baseURL, _, stopServer := startLoopbackHTTP3Server(t, handler)
	defer stopServer()

	strictFetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		EnableHTTP3:           true,
		DefaultConnectTimeout: 300 * time.Millisecond,
		DefaultRequestTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher(strict): %v", err)
	}
	defer func() { _ = strictFetcher.Close() }()

	if _, err := strictFetcher.Probe(context.Background(), []string{baseURL + "/secure.bin"}, ports.FetchOptions{}); err == nil {
		t.Fatal("expected TLS verification error against self-signed HTTP/3 server when SkipVerifyTLS == false")
	}

	var proxyHit atomic.Bool
	proxySrv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		proxyHit.Store(true)
		w.Header().Set("Content-Length", "4")
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(nethttp.StatusOK)
		if r.Method != nethttp.MethodHead {
			_, _ = w.Write([]byte("prox"))
		}
	}))
	defer proxySrv.Close()

	proxiedFetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		EnableHTTP3:           true,
		DefaultConnectTimeout: 500 * time.Millisecond,
		DefaultRequestTimeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher(proxied): %v", err)
	}
	defer func() { _ = proxiedFetcher.Close() }()

	proxyOverride, err := option.ParseProxyOverride(proxySrv.URL)
	if err != nil {
		t.Fatalf("ParseProxyOverride(%q): %v", proxySrv.URL, err)
	}
	meta, err := proxiedFetcher.Probe(context.Background(), []string{"http://example.invalid/file.bin"}, ports.FetchOptions{
		ProxyOverride: algebraic.Some(proxyOverride),
	})
	if err != nil {
		t.Fatalf("proxied Probe: %v", err)
	}
	if !proxyHit.Load() || meta.ContentLength != 4 {
		t.Fatalf("proxy not used or unexpected meta: hit=%v meta=%+v", proxyHit.Load(), meta)
	}
}

func TestHTTP3_DirectProxyOverrideBypassesProxyRouterAndKeepsHTTP3(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := []byte("direct-override-over-http3-payload")
	modTime := time.Date(2026, time.May, 4, 10, 0, 0, 0, time.UTC)

	var headProto, getProto atomic.Int32
	handler := nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		switch r.Method {
		case nethttp.MethodHead:
			headProto.Store(int32(r.ProtoMajor))
		case nethttp.MethodGet:
			getProto.Store(int32(r.ProtoMajor))
		}
		nethttp.ServeContent(w, r, "direct.bin", modTime, bytes.NewReader(payload))
	})
	baseURL, _, stopServer := startLoopbackHTTP3Server(t, handler)
	defer stopServer()

	router := &stubProxyRouter{
		err: errors.New("global proxy router must not be consulted for DirectProxyOverride"),
	}
	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		EnableHTTP3:           true,
		ProxyRouter:           router,
		DefaultConnectTimeout: 2 * time.Second,
		DefaultRequestTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	opts := ports.FetchOptions{
		SkipVerifyTLS: true,
		ProxyOverride: algebraic.Some(option.DirectProxyOverride()),
	}
	targetURL := baseURL + "/direct.bin"

	meta, err := fetcher.Probe(context.Background(), []string{targetURL}, opts)
	if err != nil {
		t.Fatalf("Probe(DirectProxyOverride over HTTP/3): %v", err)
	}
	if meta.ContentLength != int64(len(payload)) || headProto.Load() != 3 {
		t.Fatalf("Probe meta=%+v headProto=%d, want len=%d proto=3", meta, headProto.Load(), len(payload))
	}

	rc, err := fetcher.FetchRange(context.Background(), targetURL, 0, 15, opts)
	if err != nil {
		t.Fatalf("FetchRange(DirectProxyOverride over HTTP/3): %v", err)
	}
	got, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil || closeErr != nil || string(got) != "direct-override" {
		t.Fatalf("FetchRange read=%v close=%v got=%q", readErr, closeErr, string(got))
	}
	if getProto.Load() != 3 {
		t.Fatalf("GET ProtoMajor = %d, want 3 (HTTP/3)", getProto.Load())
	}
	if calls := router.calls.Load(); calls != 0 {
		t.Fatalf("ProxyRouter.Route called %d times, want 0 for DirectProxyOverride", calls)
	}
}

func startTCPOnlyHTTPSWithUDPBlackhole(
	t *testing.T,
	handler nethttp.Handler,
) (srv *httptest.Server, udpBlackhole net.PacketConn) {
	t.Helper()
	for range 16 {
		cand := httptest.NewUnstartedServer(handler)
		cand.EnableHTTP2 = true
		cand.StartTLS()
		pc, err := net.ListenPacket("udp4", cand.Listener.Addr().String())
		if err == nil {
			return cand, pc
		}
		cand.Close()
	}
	t.Fatal("failed to bind co-located UDP blackhole on TCP HTTPS server port")
	return nil, nil
}

func drainUDPPackets(pc net.PacketConn) int {
	var buf [2048]byte
	count := 0
	_ = pc.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
	for {
		_, _, err := pc.ReadFrom(buf[:])
		if err != nil {
			break
		}
		count++
		_ = pc.SetReadDeadline(time.Now().Add(5 * time.Millisecond))
	}
	return count
}

func TestHTTP3_NegativeCooldownSkipsQUICOnSubsequentRequests(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := bytes.Repeat([]byte("tcp-only-h2-cooldown-fastpath!"), 128)
	modTime := time.Date(2026, time.May, 3, 9, 0, 0, 0, time.UTC)

	var seenProto atomic.Int32
	srv, udpBlackhole := startTCPOnlyHTTPSWithUDPBlackhole(t, nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		seenProto.Store(int32(r.ProtoMajor))
		w.Header().Set("ETag", `"tcp-cooldown-v1"`)
		nethttp.ServeContent(w, r, "asset.bin", modTime, bytes.NewReader(payload))
	}))
	defer srv.Close()
	defer func() { _ = udpBlackhole.Close() }()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		EnableHTTP3:           true,
		HTTP3Cooldown:         5 * time.Minute,
		DefaultConnectTimeout: 400 * time.Millisecond,
		DefaultRequestTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() {
		if closeErr := fetcher.Close(); closeErr != nil {
			t.Errorf("fetcher.Close: %v", closeErr)
		}
	}()

	ctx := context.Background()
	opts := ports.FetchOptions{SkipVerifyTLS: true}
	targetURL := srv.URL + "/asset.bin"

	meta, err := fetcher.Probe(ctx, []string{targetURL}, opts)
	if err != nil {
		t.Fatalf("1st Probe with UDP blackhole: %v", err)
	}
	if meta.ContentLength != int64(len(payload)) || !meta.AcceptRanges {
		t.Fatalf("unexpected 1st Probe meta: %+v", meta)
	}
	if pkts := drainUDPPackets(udpBlackhole); pkts == 0 {
		t.Fatalf("expected >= 1 QUIC Initial UDP packet on 1st request, got %d", pkts)
	}
	if proto := seenProto.Load(); proto != 2 {
		t.Fatalf("expected HTTP/2 fallback ProtoMajor = 2, got %d", proto)
	}

	start := time.Now()
	rc, err := fetcher.FetchRange(ctx, targetURL, 64, 512, opts)
	if err != nil {
		t.Fatalf("2nd FetchRange on cooled-down authority: %v", err)
	}
	got, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	elapsed := time.Since(start)
	if readErr != nil || closeErr != nil {
		t.Fatalf("read/close 2nd FetchRange: read=%v close=%v", readErr, closeErr)
	}
	if !bytes.Equal(got, payload[64:512]) {
		t.Fatalf("2nd FetchRange byte mismatch")
	}
	if elapsed >= 100*time.Millisecond {
		t.Fatalf("2nd FetchRange took %v, want fast path < 100ms (cooldown should skip QUIC)", elapsed)
	}
	if pkts := drainUDPPackets(udpBlackhole); pkts != 0 {
		t.Fatalf("expected 0 UDP packets on cooled-down 2nd request, got %d", pkts)
	}
}
