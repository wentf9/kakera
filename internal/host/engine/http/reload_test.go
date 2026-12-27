package http_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	nethttp "net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
)

func TestFetcher_ReloadNilZeroClosedNoOp(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilFetcher *hosthttp.Fetcher
	nilFetcher.SetEnableHTTP3(true)
	nilFetcher.SetEnableHTTP3(false)
	nilFetcher.RetireIdleTransports()

	var zeroFetcher hosthttp.Fetcher
	zeroFetcher.SetEnableHTTP3(true)
	zeroFetcher.SetEnableHTTP3(false)
	zeroFetcher.RetireIdleTransports()

	f, err := hosthttp.NewFetcher(hosthttp.Config{EnableHTTP3: true})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	f.SetEnableHTTP3(false)
	f.SetEnableHTTP3(true)
	f.RetireIdleTransports()
}

func TestFetcher_SetEnableHTTP3FalsePreservesActiveStream(t *testing.T) {
	defer goleak.VerifyNone(t)

	firstChunk := []byte("first-http3-chunk-")
	secondChunk := []byte("second-http3-chunk")
	fullLen := len(firstChunk) + len(secondChunk)

	releaseBody := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseBody) }) }
	defer unblock()

	handler := nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(fullLen))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(nethttp.StatusOK)
		if r.Method == nethttp.MethodHead {
			return
		}
		_, _ = w.Write(firstChunk)
		if fl, ok := w.(nethttp.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-releaseBody:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(secondChunk)
	})

	baseURL, _, stopServer := startLoopbackHTTP3Server(t, handler)
	defer stopServer()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		EnableHTTP3:           true,
		DefaultConnectTimeout: 2 * time.Second,
		DefaultRequestTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	ctx := context.Background()
	opts := ports.FetchOptions{SkipVerifyTLS: true}
	targetURL := baseURL + "/stream.bin"

	rc, err := fetcher.FetchRange(ctx, targetURL, 0, task.UnknownLength, opts)
	if err != nil {
		t.Fatalf("FetchRange over HTTP/3: %v", err)
	}

	gotFirst := make([]byte, len(firstChunk))
	if _, err := io.ReadFull(rc, gotFirst); err != nil {
		_ = rc.Close()
		t.Fatalf("ReadFull first chunk: %v", err)
	}
	if !bytes.Equal(gotFirst, firstChunk) {
		_ = rc.Close()
		t.Fatalf("first chunk = %q, want %q", gotFirst, firstChunk)
	}

	fetcher.SetEnableHTTP3(false)
	unblock()

	gotRest, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read/close remainder after SetEnableHTTP3(false): read=%v close=%v", readErr, closeErr)
	}
	if !bytes.Equal(gotRest, secondChunk) {
		t.Fatalf("second chunk = %q, want %q", gotRest, secondChunk)
	}

	if _, err := fetcher.Probe(ctx, []string{targetURL}, opts); err == nil {
		t.Fatal("expected Probe to fail after SetEnableHTTP3(false) against UDP-only HTTP/3 server")
	}

	fetcher.SetEnableHTTP3(true)
	if _, err := fetcher.Probe(ctx, []string{targetURL}, opts); err != nil {
		t.Fatalf("Probe after re-enabling HTTP/3: %v", err)
	}
}

func TestFetcher_RetireIdleTransportsPreservesActiveHTTP3Stream(t *testing.T) {
	defer goleak.VerifyNone(t)

	firstChunk := []byte("h3-part-1:")
	secondChunk := []byte("h3-part-2")
	fullLen := len(firstChunk) + len(secondChunk)

	releaseBody := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseBody) }) }
	defer unblock()

	handler := nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(fullLen))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(nethttp.StatusOK)
		if r.Method == nethttp.MethodHead {
			return
		}
		_, _ = w.Write(firstChunk)
		if fl, ok := w.(nethttp.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-releaseBody:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(secondChunk)
	})

	baseURL, _, stopServer := startLoopbackHTTP3Server(t, handler)
	defer stopServer()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		EnableHTTP3:           true,
		DefaultConnectTimeout: 2 * time.Second,
		DefaultRequestTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	ctx := context.Background()
	opts := ports.FetchOptions{SkipVerifyTLS: true}
	targetURL := baseURL + "/retire.bin"

	rc, err := fetcher.FetchRange(ctx, targetURL, 0, task.UnknownLength, opts)
	if err != nil {
		t.Fatalf("FetchRange: %v", err)
	}
	gotFirst := make([]byte, len(firstChunk))
	if _, err := io.ReadFull(rc, gotFirst); err != nil {
		_ = rc.Close()
		t.Fatalf("ReadFull first chunk: %v", err)
	}

	fetcher.RetireIdleTransports()
	unblock()

	gotRest, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read/close after RetireIdleTransports: read=%v close=%v", readErr, closeErr)
	}
	if !bytes.Equal(gotRest, secondChunk) {
		t.Fatalf("second chunk = %q, want %q", gotRest, secondChunk)
	}

	if _, err := fetcher.Probe(ctx, []string{targetURL}, opts); err != nil {
		t.Fatalf("Probe after RetireIdleTransports: %v", err)
	}
}

func TestFetcher_RetireIdleTransportsScopedTCPClosesAfterBodyClose(t *testing.T) {
	defer goleak.VerifyNone(t)

	firstChunk := []byte("scoped-tcp-1-")
	secondChunk := []byte("scoped-tcp-2")
	fullLen := len(firstChunk) + len(secondChunk)

	releaseBody := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseBody) }) }
	defer unblock()

	connClosed := make(chan struct{}, 1)
	srv := httptest.NewUnstartedServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(fullLen))
		w.WriteHeader(nethttp.StatusOK)
		_, _ = w.Write(firstChunk)
		if fl, ok := w.(nethttp.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-releaseBody:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write(secondChunk)
	}))
	srv.Config.ConnState = func(_ net.Conn, state nethttp.ConnState) {
		if state == nethttp.StateClosed {
			select {
			case connClosed <- struct{}{}:
			default:
			}
		}
	}
	srv.Start()
	defer srv.Close()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		DefaultConnectTimeout: 2 * time.Second,
		DefaultRequestTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	rc, err := fetcher.FetchRange(context.Background(), srv.URL+"/data", 0, task.UnknownLength, ports.FetchOptions{
		SkipVerifyTLS: true,
	})
	if err != nil {
		t.Fatalf("FetchRange: %v", err)
	}

	gotFirst := make([]byte, len(firstChunk))
	if _, err := io.ReadFull(rc, gotFirst); err != nil {
		_ = rc.Close()
		t.Fatalf("ReadFull first chunk: %v", err)
	}
	if !bytes.Equal(gotFirst, firstChunk) {
		_ = rc.Close()
		t.Fatalf("first chunk = %q, want %q", gotFirst, firstChunk)
	}

	fetcher.RetireIdleTransports()
	unblock()

	gotRest, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read/close after RetireIdleTransports: read=%v close=%v", readErr, closeErr)
	}
	if !bytes.Equal(gotRest, secondChunk) {
		t.Fatalf("second chunk = %q, want %q", gotRest, secondChunk)
	}

	select {
	case <-connClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("scoped TCP connection was not closed after retired body closed")
	}
}

func TestFetcher_SetEnableHTTP3AndRetireClearCooldown(t *testing.T) {
	defer goleak.VerifyNone(t)

	srv, udpBlackhole := startTCPOnlyHTTPSWithUDPBlackhole(t, nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		w.Header().Set("Content-Length", "4")
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(nethttp.StatusOK)
		if r.Method != nethttp.MethodHead {
			_, _ = w.Write([]byte("data"))
		}
	}))
	defer srv.Close()
	defer func() { _ = udpBlackhole.Close() }()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		EnableHTTP3:           true,
		HTTP3Cooldown:         5 * time.Minute,
		DefaultConnectTimeout: 200 * time.Millisecond,
		DefaultRequestTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	ctx := context.Background()
	opts := ports.FetchOptions{SkipVerifyTLS: true}
	targetURL := srv.URL + "/item.bin"

	if _, err := fetcher.Probe(ctx, []string{targetURL}, opts); err != nil {
		t.Fatalf("1st Probe: %v", err)
	}
	if pkts := drainUDPPackets(udpBlackhole); pkts == 0 {
		t.Fatal("expected UDP packets on 1st Probe")
	}

	if _, err := fetcher.Probe(ctx, []string{targetURL}, opts); err != nil {
		t.Fatalf("2nd Probe: %v", err)
	}
	if pkts := drainUDPPackets(udpBlackhole); pkts != 0 {
		t.Fatalf("expected 0 UDP packets while in cooldown, got %d", pkts)
	}

	fetcher.SetEnableHTTP3(false)
	fetcher.SetEnableHTTP3(true)
	if _, err := fetcher.Probe(ctx, []string{targetURL}, opts); err != nil {
		t.Fatalf("3rd Probe after toggle: %v", err)
	}
	if pkts := drainUDPPackets(udpBlackhole); pkts == 0 {
		t.Fatal("expected UDP packets after false -> true cleared cooldown")
	}

	fetcher.RetireIdleTransports()
	if _, err := fetcher.Probe(ctx, []string{targetURL}, opts); err != nil {
		t.Fatalf("4th Probe after retire: %v", err)
	}
	if pkts := drainUDPPackets(udpBlackhole); pkts == 0 {
		t.Fatal("expected UDP packets after RetireIdleTransports cleared cooldown")
	}
}

type switchableProxyRouter struct {
	mu     sync.RWMutex
	target ports.ProxyTarget
}

func (r *switchableProxyRouter) Route(_ context.Context, _ string) (ports.ProxyTarget, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.target, nil
}

func (r *switchableProxyRouter) set(target ports.ProxyTarget) {
	r.mu.Lock()
	r.target = target
	r.mu.Unlock()
}

func TestFetcher_SubscriptionHTTPClientRoutesThroughLiveProxyAndRejectsBadRedirect(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilFetcher *hosthttp.Fetcher
	if nilFetcher.SubscriptionHTTPClient(time.Second) != nil {
		t.Fatal("nil Fetcher.SubscriptionHTTPClient must return nil")
	}
	var zeroFetcher hosthttp.Fetcher
	if zeroFetcher.SubscriptionHTTPClient(time.Second) != nil {
		t.Fatal("zero-value Fetcher.SubscriptionHTTPClient must return nil")
	}

	var directHits, proxyHits atomic.Int32
	origin := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.URL.Path == "/bad-redirect" {
			nethttp.Redirect(w, r, "ftp://bad.example/list.txt", nethttp.StatusFound)
			return
		}
		if got := r.Header.Get("Accept-Encoding"); got != "identity" {
			nethttp.Error(w, "unexpected Accept-Encoding: "+got, nethttp.StatusBadRequest)
			return
		}
		directHits.Add(1)
		_, _ = io.WriteString(w, "http://direct-tracker.example/announce\n")
	}))
	defer origin.Close()

	proxySrv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if got := r.Header.Get("Accept-Encoding"); got != "identity" {
			nethttp.Error(w, "unexpected Accept-Encoding: "+got, nethttp.StatusBadRequest)
			return
		}
		proxyHits.Add(1)
		_, _ = io.WriteString(w, "http://proxy-tracker.example/announce\n")
	}))
	defer proxySrv.Close()

	router := &switchableProxyRouter{target: ports.ProxyTarget{Kind: ports.ProxyKindDirect}}
	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		ProxyRouter:           router,
		DefaultConnectTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	client := fetcher.SubscriptionHTTPClient(5 * time.Second)
	if client == nil {
		t.Fatal("SubscriptionHTTPClient returned nil")
	}

	resp, err := client.Get(origin.URL + "/list.txt")
	if err != nil {
		t.Fatalf("direct GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != nethttp.StatusOK || directHits.Load() != 1 || proxyHits.Load() != 0 || !strings.Contains(string(body), "direct-tracker") {
		t.Fatalf("direct fetch mismatch: status=%d direct=%d proxy=%d body=%q", resp.StatusCode, directHits.Load(), proxyHits.Load(), string(body))
	}

	if badResp, badErr := client.Get(origin.URL + "/bad-redirect"); badErr == nil {
		_ = badResp.Body.Close()
		t.Fatal("expected ftp:// redirect to be rejected")
	}

	router.set(ports.ProxyTarget{
		Kind:    ports.ProxyKindHTTP,
		Address: strings.TrimPrefix(proxySrv.URL, "http://"),
	})
	fetcher.RetireIdleTransports()

	resp2, err := client.Get("http://trackers.invalid/best.txt")
	if err != nil {
		t.Fatalf("proxied GET: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != nethttp.StatusOK || proxyHits.Load() != 1 || !strings.Contains(string(body2), "proxy-tracker") {
		t.Fatalf("proxied fetch mismatch: status=%d proxy=%d body=%q", resp2.StatusCode, proxyHits.Load(), string(body2))
	}

	if err := fetcher.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if fetcher.SubscriptionHTTPClient(time.Second) != nil {
		t.Fatal("closed Fetcher.SubscriptionHTTPClient must return nil")
	}
}

func TestFetcher_SubscriptionHTTPClientIdentityEncodingWithoutMutatingRequest(t *testing.T) {
	defer goleak.VerifyNone(t)

	var seenMu sync.Mutex
	var seenEncodings []string
	var seenCustom []string

	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		seenMu.Lock()
		seenEncodings = append(seenEncodings, r.Header.Get("Accept-Encoding"))
		seenCustom = append(seenCustom, r.Header.Get("X-Caller-Header"))
		seenMu.Unlock()
		_, _ = io.WriteString(w, "ok\n")
	}))
	defer srv.Close()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{
		DefaultConnectTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = fetcher.Close() }()

	client := fetcher.SubscriptionHTTPClient(5 * time.Second)
	if client == nil {
		t.Fatal("SubscriptionHTTPClient returned nil")
	}

	req, err := nethttp.NewRequestWithContext(context.Background(), nethttp.MethodGet, srv.URL+"/default", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	req.Header.Set("X-Caller-Header", "keep-me")

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do default: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if _, mutated := req.Header["Accept-Encoding"]; mutated {
		t.Fatalf("caller request Header was mutated: Accept-Encoding=%v", req.Header["Accept-Encoding"])
	}
	if got := req.Header.Get("X-Caller-Header"); got != "keep-me" {
		t.Fatalf("caller X-Caller-Header = %q, want %q", got, "keep-me")
	}

	nilHeaderReq, err := nethttp.NewRequestWithContext(context.Background(), nethttp.MethodGet, srv.URL+"/nil-header", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext nil-header: %v", err)
	}
	nilHeaderReq.Header = nil

	respNilHdr, err := client.Do(nilHeaderReq)
	if err != nil {
		t.Fatalf("client.Do nil-header: %v", err)
	}
	_, _ = io.ReadAll(respNilHdr.Body)
	_ = respNilHdr.Body.Close()

	if nilHeaderReq.Header != nil {
		t.Fatalf("caller nil Header was mutated: %v", nilHeaderReq.Header)
	}

	explicitReq, err := nethttp.NewRequestWithContext(context.Background(), nethttp.MethodGet, srv.URL+"/explicit", nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext explicit: %v", err)
	}
	explicitReq.Header.Set("Accept-Encoding", "gzip")

	respExplicit, err := client.Do(explicitReq)
	if err != nil {
		t.Fatalf("client.Do explicit: %v", err)
	}
	_, _ = io.ReadAll(respExplicit.Body)
	_ = respExplicit.Body.Close()

	if got := explicitReq.Header.Get("Accept-Encoding"); got != "gzip" {
		t.Fatalf("explicit caller Accept-Encoding = %q, want %q", got, "gzip")
	}

	seenMu.Lock()
	gotEncodings := append([]string(nil), seenEncodings...)
	gotCustom := append([]string(nil), seenCustom...)
	seenMu.Unlock()

	wantEncodings := []string{"identity", "identity", "gzip"}
	if len(gotEncodings) != len(wantEncodings) {
		t.Fatalf("seen Accept-Encoding count = %d (%v), want %d (%v)", len(gotEncodings), gotEncodings, len(wantEncodings), wantEncodings)
	}
	for i, want := range wantEncodings {
		if gotEncodings[i] != want {
			t.Fatalf("request %d Accept-Encoding = %q, want %q", i, gotEncodings[i], want)
		}
	}
	if gotCustom[0] != "keep-me" {
		t.Fatalf("request 0 X-Caller-Header = %q, want %q", gotCustom[0], "keep-me")
	}

	if err := fetcher.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if fetcher.SubscriptionHTTPClient(time.Second) != nil {
		t.Fatal("closed Fetcher.SubscriptionHTTPClient must return nil")
	}
	if closedResp, closedErr := client.Get(srv.URL + "/after-close"); closedErr == nil {
		_ = closedResp.Body.Close()
		t.Fatal("expected request on closed Fetcher client to fail")
	} else if !errors.Is(closedErr, hosthttp.ErrFetcherClosed) {
		t.Fatalf("closed Fetcher client error = %v, want ErrFetcherClosed", closedErr)
	}
}
