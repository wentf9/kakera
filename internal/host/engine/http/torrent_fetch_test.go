package http_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	nethttp "net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/ports"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"go.uber.org/goleak"
)

func TestFetchTorrentMeta_SuccessHeadersExactBoundaryAndHTTPS(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := []byte("d8:announce24:http://tracker.test/ann4:infod4:name4:demoee")

	var gotUA, gotAcceptEncoding, gotCookie string
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		gotCookie = r.Header.Get("Cookie")
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		DefaultUserAgent:      "Kakera-test/1.0",
		DefaultConnectTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	// Exact boundary (len == maxBytes) and whitespace-only cookie must omit Cookie header.
	got, err := fetcher.FetchTorrentMeta(context.Background(), srv.URL+"/demo.torrent", "   ", int64(len(payload)), 5*time.Second)
	if err != nil {
		t.Fatalf("FetchTorrentMeta(exact): %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch: got %q, want %q", got, payload)
	}
	if gotUA != "Kakera-test/1.0" {
		t.Fatalf("User-Agent = %q, want %q", gotUA, "Kakera-test/1.0")
	}
	if gotAcceptEncoding != "identity" {
		t.Fatalf("Accept-Encoding = %q, want identity", gotAcceptEncoding)
	}
	if gotCookie != "" {
		t.Fatalf("Cookie = %q, want empty", gotCookie)
	}

	// Default maxBytes (<= 0) and timeout (<= 0) plus oversized maxBytes clamping (MaxInt64).
	for _, maxB := range []int64{0, -1, math.MaxInt64} {
		got2, err := fetcher.FetchTorrentMeta(context.Background(), srv.URL+"/demo.torrent", "", maxB, 0)
		if err != nil {
			t.Fatalf("FetchTorrentMeta(maxBytes=%d): %v", maxB, err)
		}
		if !bytes.Equal(got2, payload) {
			t.Fatalf("payload mismatch for maxBytes=%d", maxB)
		}
	}

	// HTTPS server with trusted root pool.
	tlsSrv := httptest.NewTLSServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		_, _ = w.Write(payload)
	}))
	defer tlsSrv.Close()

	rootPool := x509.NewCertPool()
	rootPool.AddCert(tlsSrv.Certificate())
	tlsFetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    rootPool,
		},
	})
	if err != nil {
		t.Fatalf("NewFetcher(TLS): %v", err)
	}
	defer func() { _ = tlsFetcher.Close() }()

	gotTLS, err := tlsFetcher.FetchTorrentMeta(context.Background(), tlsSrv.URL+"/secure.torrent", "", 0, 5*time.Second)
	if err != nil {
		t.Fatalf("FetchTorrentMeta(HTTPS): %v", err)
	}
	if !bytes.Equal(gotTLS, payload) {
		t.Fatalf("HTTPS payload mismatch: got %q, want %q", gotTLS, payload)
	}
}

func TestFetchTorrentMeta_CookieSameOriginAndCrossOriginRedirect(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretCookie = "sid=topsecret-cookie-value; uid=42"
	payload := []byte("d4:infod4:name4:testee")

	var mu sync.Mutex
	seen := make(map[string]string)
	record := func(key string, r *nethttp.Request) {
		mu.Lock()
		seen[key] = r.Header.Get("Cookie")
		mu.Unlock()
	}
	getSeen := func(key string) string {
		mu.Lock()
		defer mu.Unlock()
		return seen[key]
	}

	var originURL, originPort string
	targetSrv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		switch r.URL.Path {
		case "/cross-final":
			record("cross-final", r)
			_, _ = w.Write(payload)
		case "/bounce-mid":
			record("bounce-mid", r)
			nethttp.Redirect(w, r, originURL+"/bounce-final", nethttp.StatusFound)
		default:
			nethttp.NotFound(w, r)
		}
	}))
	defer targetSrv.Close()

	originSrv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		switch r.URL.Path {
		case "/same-start":
			record("same-start", r)
			// Response Set-Cookie must not be stored by SubscriptionHTTPClient (Jar == nil).
			w.Header().Set("Set-Cookie", "server_set=should_not_persist")
			nethttp.Redirect(w, r, "/same-final", nethttp.StatusFound)
		case "/same-final":
			record("same-final", r)
			_, _ = w.Write(payload)
		case "/cross-start":
			record("cross-start", r)
			nethttp.Redirect(w, r, targetSrv.URL+"/cross-final", nethttp.StatusFound)
		case "/subdomain-start":
			record("subdomain-start", r)
			nethttp.Redirect(w, r, fmt.Sprintf("http://sub.tracker.invalid:%s/subdomain-final", originPort), nethttp.StatusFound)
		case "/subdomain-final":
			record("subdomain-final", r)
			_, _ = w.Write(payload)
		case "/bounce-start":
			record("bounce-start", r)
			nethttp.Redirect(w, r, targetSrv.URL+"/bounce-mid", nethttp.StatusFound)
		case "/bounce-final":
			record("bounce-final", r)
			_, _ = w.Write(payload)
		case "/bad-scheme":
			nethttp.Redirect(w, r, "ftp://bad.example/file.torrent", nethttp.StatusFound)
		case "/loop":
			nethttp.Redirect(w, r, "/loop", nethttp.StatusFound)
		default:
			nethttp.NotFound(w, r)
		}
	}))
	defer originSrv.Close()
	originURL = originSrv.URL
	_, originPort, err := net.SplitHostPort(strings.TrimPrefix(originSrv.URL, "http://"))
	if err != nil {
		t.Fatalf("SplitHostPort(originSrv): %v", err)
	}

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		DNS:                   &stubDNSResolver{addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}},
		DefaultConnectTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	// 1. Same-origin redirect preserves caller Cookie and ignores server Set-Cookie.
	got, err := fetcher.FetchTorrentMeta(context.Background(), originSrv.URL+"/same-start", " "+secretCookie+" ", 0, 5*time.Second)
	if err != nil {
		t.Fatalf("same-origin redirect: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("same-origin payload mismatch")
	}
	if gotC := getSeen("same-start"); gotC != secretCookie {
		t.Fatalf("same-start Cookie = %q, want %q", gotC, secretCookie)
	}
	if gotC := getSeen("same-final"); gotC != secretCookie {
		t.Fatalf("same-final Cookie = %q, want %q", gotC, secretCookie)
	}

	// 2. Cross-origin redirect (different port on 127.0.0.1) strips Cookie on hop 2.
	got, err = fetcher.FetchTorrentMeta(context.Background(), originSrv.URL+"/cross-start", secretCookie, 0, 5*time.Second)
	if err != nil {
		t.Fatalf("cross-origin redirect: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("cross-origin payload mismatch")
	}
	if gotC := getSeen("cross-start"); gotC != secretCookie {
		t.Fatalf("cross-start Cookie = %q, want %q", gotC, secretCookie)
	}
	if gotC := getSeen("cross-final"); gotC != "" {
		t.Fatalf("cross-final leaked Cookie = %q, want empty", gotC)
	}

	// 2b. Parent-domain -> subdomain redirect on the same port must strip Cookie.
	subStartURL := fmt.Sprintf("http://tracker.invalid:%s/subdomain-start", originPort)
	got, err = fetcher.FetchTorrentMeta(context.Background(), subStartURL, secretCookie, 0, 5*time.Second)
	if err != nil {
		t.Fatalf("subdomain redirect: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("subdomain payload mismatch")
	}
	if gotC := getSeen("subdomain-start"); gotC != secretCookie {
		t.Fatalf("subdomain-start Cookie = %q, want %q", gotC, secretCookie)
	}
	if gotC := getSeen("subdomain-final"); gotC != "" {
		t.Fatalf("subdomain-final leaked Cookie = %q, want empty", gotC)
	}

	// 3. Bounce-back redirect (origin -> target -> origin) strips Cookie on both hops.
	got, err = fetcher.FetchTorrentMeta(context.Background(), originSrv.URL+"/bounce-start", secretCookie, 0, 5*time.Second)
	if err != nil {
		t.Fatalf("bounce-back redirect: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("bounce-back payload mismatch")
	}
	if gotC := getSeen("bounce-start"); gotC != secretCookie {
		t.Fatalf("bounce-start Cookie = %q, want %q", gotC, secretCookie)
	}
	if gotC := getSeen("bounce-mid"); gotC != "" {
		t.Fatalf("bounce-mid leaked Cookie = %q, want empty", gotC)
	}
	if gotC := getSeen("bounce-final"); gotC != "" {
		t.Fatalf("bounce-final leaked Cookie = %q, want empty", gotC)
	}

	// 4. Disallowed redirect scheme and redirect loop fail closed with ErrFatalRemote.
	if _, err := fetcher.FetchTorrentMeta(context.Background(), originSrv.URL+"/bad-scheme", secretCookie, 0, 5*time.Second); !errors.Is(err, ports.ErrFatalRemote) {
		t.Fatalf("bad-scheme redirect err = %v, want ErrFatalRemote", err)
	}
	if _, err := fetcher.FetchTorrentMeta(context.Background(), originSrv.URL+"/loop", secretCookie, 0, 5*time.Second); !errors.Is(err, ports.ErrFatalRemote) {
		t.Fatalf("redirect loop err = %v, want ErrFatalRemote", err)
	}
}

func TestFetchTorrentMeta_SizeLimitExceeded(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		limit        = 64
		secretPass   = "SUPERSECRETPASSKEY123"
		secretCookie = "sid=SUPERSECRETCOOKIE456"
	)

	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		switch r.URL.Path {
		case "/known-oversize":
			body := bytes.Repeat([]byte("A"), limit+10)
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
			_, _ = w.Write(body)
		case "/chunked-oversize":
			flusher, _ := w.(nethttp.Flusher)
			w.WriteHeader(nethttp.StatusOK)
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = w.Write(bytes.Repeat([]byte("B"), limit+1))
			if flusher != nil {
				flusher.Flush()
			}
		case "/chunked-exact":
			flusher, _ := w.(nethttp.Flusher)
			w.WriteHeader(nethttp.StatusOK)
			if flusher != nil {
				flusher.Flush()
			}
			_, _ = w.Write(bytes.Repeat([]byte("C"), limit))
			if flusher != nil {
				flusher.Flush()
			}
		default:
			nethttp.NotFound(w, r)
		}
	}))
	defer srv.Close()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	for _, path := range []string{"/known-oversize", "/chunked-oversize"} {
		rawURL := srv.URL + path + "?passkey=" + secretPass
		_, err := fetcher.FetchTorrentMeta(context.Background(), rawURL, secretCookie, limit, 5*time.Second)
		if !errors.Is(err, ports.ErrFatalRemote) {
			t.Fatalf("%s err = %v, want ErrFatalRemote", path, err)
		}
		if strings.Contains(err.Error(), secretPass) || strings.Contains(err.Error(), secretCookie) {
			t.Fatalf("%s error leaked secret: %q", path, err.Error())
		}
	}

	got, err := fetcher.FetchTorrentMeta(context.Background(), srv.URL+"/chunked-exact", "", limit, 5*time.Second)
	if err != nil {
		t.Fatalf("chunked-exact: %v", err)
	}
	if len(got) != limit {
		t.Fatalf("chunked-exact len = %d, want %d", len(got), limit)
	}
}

func TestFetchTorrentMeta_Non2xxAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		secretPass   = "PT_PASSKEY_CANARY_999"
		secretToken  = "TOKEN_CANARY_888"
		secretUserPw = "USER_PASS_CANARY_777"
		secretCookie = "sid=COOKIE_CANARY_666"
		bodyCanary   = "RESPONSE_BODY_SECRET_555"
	)

	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		switch r.URL.Path {
		case "/401":
			w.WriteHeader(nethttp.StatusUnauthorized)
		case "/403":
			w.WriteHeader(nethttp.StatusForbidden)
		case "/404":
			w.WriteHeader(nethttp.StatusNotFound)
		case "/503":
			w.Header().Set("Retry-After", "12")
			w.WriteHeader(nethttp.StatusServiceUnavailable)
		case "/304":
			w.WriteHeader(nethttp.StatusNotModified)
			return
		default:
			w.WriteHeader(nethttp.StatusInternalServerError)
		}
		_, _ = io.WriteString(w, bodyCanary)
	}))
	defer srv.Close()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	hostPort := strings.TrimPrefix(srv.URL, "http://")
	cases := []struct {
		path       string
		wantErr    error
		wantStatus int
	}{
		{"/401", ports.ErrLinkExpired, nethttp.StatusUnauthorized},
		{"/403", ports.ErrLinkExpired, nethttp.StatusForbidden},
		{"/404", ports.ErrFatalRemote, nethttp.StatusNotFound},
		{"/503", ports.ErrTransientRemote, nethttp.StatusServiceUnavailable},
		{"/304", ports.ErrFatalRemote, nethttp.StatusNotModified},
	}

	for _, tc := range cases {
		rawURL := fmt.Sprintf("http://alice:%s@%s%s?passkey=%s&token=%s", secretUserPw, hostPort, tc.path, secretPass, secretToken)
		_, err := fetcher.FetchTorrentMeta(context.Background(), rawURL, secretCookie, 0, 5*time.Second)
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("path %s: err = %v, want %v", tc.path, err, tc.wantErr)
		}
		var remoteErr *ports.RemoteError
		if !errors.As(err, &remoteErr) || remoteErr.HTTPStatus != tc.wantStatus {
			t.Fatalf("path %s: remoteErr = %+v, want HTTPStatus %d", tc.path, remoteErr, tc.wantStatus)
		}
		msg := err.Error()
		for _, canary := range []string{secretPass, secretToken, secretUserPw, secretCookie, bodyCanary} {
			if strings.Contains(msg, canary) {
				t.Fatalf("path %s: error leaked %q in %q", tc.path, canary, msg)
			}
		}
	}
}

func TestFetchTorrentMeta_ValidationBadSchemeControlCharsAndContext(t *testing.T) {
	defer goleak.VerifyNone(t)

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	const (
		urlCanary    = "SECRET_URL_PASSKEY_111"
		cookieCanary = "SECRET_COOKIE_222"
	)

	badURLs := []string{
		"",
		"   ",
		" http://example.com/a.torrent",
		"http://example.com/a.torrent ",
		"ftp://user:" + urlCanary + "@example.com/a.torrent?passkey=" + urlCanary,
		"file:///etc/passwd",
		"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		"javascript:alert(1)",
		"http://",
		"http:///missing-host.torrent",
		"http://example.com/a\x00.torrent?passkey=" + urlCanary,
		"http://example.com/a\r\n.torrent?passkey=" + urlCanary,
		"http://example.com/a\t.torrent?passkey=" + urlCanary,
		"http://example.com/a\x1f.torrent?passkey=" + urlCanary,
		"http://example.com/a\x7f.torrent?passkey=" + urlCanary,
	}
	for _, raw := range badURLs {
		_, err := fetcher.FetchTorrentMeta(context.Background(), raw, "", 0, time.Second)
		if !errors.Is(err, ports.ErrInvalidArgument) {
			t.Errorf("rawURL=%q: err = %v, want ErrInvalidArgument", raw, err)
			continue
		}
		if strings.Contains(err.Error(), urlCanary) {
			t.Errorf("rawURL=%q: error leaked secret canary: %q", raw, err.Error())
		}
	}

	badCookies := []string{
		"sid=" + cookieCanary + "\r\nX-Injected: 1",
		"sid=" + cookieCanary + "\n",
		"sid=" + cookieCanary + "\x00",
		"sid=" + cookieCanary + "\t",
		"sid=" + cookieCanary + "\x1f",
		"sid=" + cookieCanary + "\x7f",
	}
	for _, badCookie := range badCookies {
		_, err := fetcher.FetchTorrentMeta(context.Background(), "http://127.0.0.1/a.torrent", badCookie, 0, time.Second)
		if !errors.Is(err, ports.ErrInvalidArgument) {
			t.Errorf("cookie=%q: err = %v, want ErrInvalidArgument", badCookie, err)
			continue
		}
		if strings.Contains(err.Error(), cookieCanary) {
			t.Errorf("cookie=%q: error leaked cookie canary: %q", badCookie, err.Error())
		}
	}

	// Nil context and already-canceled context.
	var nilCtx context.Context
	if _, err := fetcher.FetchTorrentMeta(nilCtx, "http://127.0.0.1/a.torrent", "", 0, time.Second); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("nil ctx err = %v, want ErrInvalidArgument", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fetcher.FetchTorrentMeta(canceledCtx, "http://127.0.0.1/a.torrent", "", 0, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}
}

func TestFetchTorrentMeta_NilZeroAndClosedFetcher(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilFetcher *hosthttp.Fetcher
	if _, err := nilFetcher.FetchTorrentMeta(context.Background(), "http://127.0.0.1/a.torrent", "", 0, time.Second); !errors.Is(err, hosthttp.ErrInvalidFetcher) {
		t.Fatalf("nil fetcher err = %v, want ErrInvalidFetcher", err)
	}

	var zeroFetcher hosthttp.Fetcher
	if _, err := zeroFetcher.FetchTorrentMeta(context.Background(), "http://127.0.0.1/a.torrent", "", 0, time.Second); !errors.Is(err, hosthttp.ErrInvalidFetcher) {
		t.Fatalf("zero fetcher err = %v, want ErrInvalidFetcher", err)
	}

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	if err := fetcher.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := fetcher.FetchTorrentMeta(context.Background(), "http://127.0.0.1/a.torrent", "", 0, time.Second); !errors.Is(err, hosthttp.ErrFetcherClosed) {
		t.Fatalf("closed fetcher err = %v, want ErrFetcherClosed", err)
	}
}

func TestFetchTorrentMeta_ProxyDNSAndTimeoutRouting(t *testing.T) {
	defer goleak.VerifyNone(t)

	directPayload := []byte("direct-torrent-bytes")
	proxyPayload := []byte("proxy-torrent-bytes")
	socksPayload := []byte("socks-torrent-bytes")

	var directHits, proxyHits, socksDialCalls atomic.Int32
	unblockSlow := make(chan struct{})
	defer close(unblockSlow)

	origin := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.URL.Path == "/slow" {
			select {
			case <-unblockSlow:
			case <-r.Context().Done():
			}
			return
		}
		directHits.Add(1)
		if r.Header.Get("X-Via-SOCKS") != "" || r.Host == "socks-target.invalid" {
			_, _ = w.Write(socksPayload)
			return
		}
		_, _ = w.Write(directPayload)
	}))
	defer origin.Close()

	proxySrv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		proxyHits.Add(1)
		_, _ = w.Write(proxyPayload)
	}))
	defer proxySrv.Close()

	originAddr := strings.TrimPrefix(origin.URL, "http://")
	_, originPort, err := net.SplitHostPort(originAddr)
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}

	dns := &stubDNSResolver{addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}
	router := &switchableProxyRouter{target: ports.ProxyTarget{Kind: ports.ProxyKindDirect}}
	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		DNS:         dns,
		ProxyRouter: router,
		SOCKS5Dialer: func(ctx context.Context, proxy ports.ProxyTarget, network, _ string) (net.Conn, error) {
			socksDialCalls.Add(1)
			if proxy.Kind != ports.ProxyKindSOCKS5 {
				return nil, fmt.Errorf("unexpected proxy kind %v", proxy.Kind)
			}
			var d net.Dialer
			return d.DialContext(ctx, network, originAddr)
		},
		DefaultConnectTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	// 1. Direct via custom DNS resolver.
	got, err := fetcher.FetchTorrentMeta(context.Background(), fmt.Sprintf("http://custom-dns.invalid:%s/a.torrent", originPort), "", 0, 5*time.Second)
	if err != nil {
		t.Fatalf("direct custom DNS fetch: %v", err)
	}
	if !bytes.Equal(got, directPayload) || dns.calls.Load() == 0 || directHits.Load() != 1 {
		t.Fatalf("direct DNS mismatch: got=%q dnsCalls=%d directHits=%d", got, dns.calls.Load(), directHits.Load())
	}

	// 2. Live switch to HTTP proxy via ProxyRouter.
	router.set(ports.ProxyTarget{
		Kind:    ports.ProxyKindHTTP,
		Address: strings.TrimPrefix(proxySrv.URL, "http://"),
	})
	fetcher.RetireIdleTransports()

	got, err = fetcher.FetchTorrentMeta(context.Background(), "http://proxied-tracker.invalid/b.torrent", "", 0, 5*time.Second)
	if err != nil {
		t.Fatalf("HTTP proxy fetch: %v", err)
	}
	if !bytes.Equal(got, proxyPayload) || proxyHits.Load() != 1 {
		t.Fatalf("HTTP proxy mismatch: got=%q proxyHits=%d", got, proxyHits.Load())
	}

	// 3. Live switch to SOCKS5 proxy via ProxyRouter + SOCKS5Dialer.
	router.set(ports.ProxyTarget{
		Kind:    ports.ProxyKindSOCKS5,
		Address: "127.0.0.1:1080",
	})
	fetcher.RetireIdleTransports()

	got, err = fetcher.FetchTorrentMeta(context.Background(), "http://socks-target.invalid/c.torrent", "", 0, 5*time.Second)
	if err != nil {
		t.Fatalf("SOCKS5 fetch: %v", err)
	}
	if !bytes.Equal(got, socksPayload) || socksDialCalls.Load() != 1 {
		t.Fatalf("SOCKS5 mismatch: got=%q socksDialCalls=%d", got, socksDialCalls.Load())
	}

	// 4. Per-call timeout enforcement returns redacted ErrTransientRemote.
	router.set(ports.ProxyTarget{Kind: ports.ProxyKindDirect})
	fetcher.RetireIdleTransports()

	const timeoutSecret = "TIMEOUT_PASSKEY_333"
	_, err = fetcher.FetchTorrentMeta(context.Background(), origin.URL+"/slow?passkey="+timeoutSecret, "", 0, 80*time.Millisecond)
	if !errors.Is(err, ports.ErrTransientRemote) {
		t.Fatalf("timeout err = %v, want ErrTransientRemote", err)
	}
	if strings.Contains(err.Error(), timeoutSecret) {
		t.Fatalf("timeout error leaked secret: %q", err.Error())
	}
}
