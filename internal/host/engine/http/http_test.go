package http_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	nethttp "net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"go.uber.org/goleak"
)

func TestFetcherConfigValidationZeroValueAndClose(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero hosthttp.Fetcher
	if zero.IsValid() {
		t.Fatal("zero-value Fetcher.IsValid() = true, want false")
	}
	if _, err := zero.Probe(context.Background(), []string{"http://127.0.0.1/a"}, ports.FetchOptions{}); !errors.Is(err, hosthttp.ErrInvalidFetcher) || !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("zero Probe err = %v, want ErrInvalidFetcher + ports.ErrInvalidArgument", err)
	}
	if rc, err := zero.FetchRange(context.Background(), "http://127.0.0.1/a", 0, 10, ports.FetchOptions{}); !errors.Is(err, hosthttp.ErrInvalidFetcher) || !errors.Is(err, ports.ErrInvalidArgument) {
		closeIfNonNil(rc)
		t.Fatalf("zero FetchRange err = %v, want ErrInvalidFetcher + ports.ErrInvalidArgument", err)
	}

	badConfigs := []hosthttp.Config{
		{MaxConnsPerHost: -1},
		{MaxIdleConnsPerHost: -1},
		{MaxIdleConns: -1},
		{ReadBufferSize: -1},
		{WriteBufferSize: -1},
		{DefaultConnectTimeout: -time.Second},
		{DefaultRequestTimeout: -time.Second},
		{DefaultUserAgent: "bad\r\nagent"},
	}
	for i, cfg := range badConfigs {
		if _, err := hosthttp.NewFetcher(cfg); !errors.Is(err, hosthttp.ErrInvalidConfig) {
			t.Errorf("badConfigs[%d]: err = %v, want ErrInvalidConfig", i, err)
		}
	}

	f := mustNewFetcher(t, hosthttp.Config{})
	if !f.IsValid() {
		t.Fatal("NewFetcher.IsValid() = false, want true")
	}
	if err := f.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("second Close must be idempotent: %v", err)
	}
	if f.IsValid() {
		t.Fatal("closed Fetcher.IsValid() = true, want false")
	}
	if _, err := f.Probe(context.Background(), []string{"http://127.0.0.1/a"}, ports.FetchOptions{}); !errors.Is(err, hosthttp.ErrFetcherClosed) || !errors.Is(err, ports.ErrFetcherClosed) {
		t.Fatalf("closed Probe err = %v, want ErrFetcherClosed + ports.ErrFetcherClosed", err)
	}
	if rc, err := f.FetchRange(context.Background(), "http://127.0.0.1/a", 0, 10, ports.FetchOptions{}); !errors.Is(err, hosthttp.ErrFetcherClosed) || !errors.Is(err, ports.ErrFetcherClosed) {
		closeIfNonNil(rc)
		t.Fatalf("closed FetchRange err = %v, want ErrFetcherClosed + ports.ErrFetcherClosed", err)
	}
}

func TestProbeHeadToGetRangeZeroFallbacksAndFailover(t *testing.T) {
	defer goleak.VerifyNone(t)

	srv := newProbeFallbackServer(t, tck.DeterministicPayload(7, 8192))
	defer srv.Close()

	f := mustNewFetcher(t, hosthttp.Config{})
	ctx := context.Background()

	cases := []struct {
		name         string
		uris         []string
		wantLen      int64
		wantRanges   bool
		wantETag     string
		wantFileName string
		wantFinalURI string
	}{
		{
			name:         "head 405 falls back to GET 0-0 206",
			uris:         []string{srv.URL + "/head-405"},
			wantLen:      8192,
			wantRanges:   true,
			wantETag:     `"e405"`,
			wantFileName: "文件.dat",
		},
		{
			name:       "head 501 falls back to GET 0-0 unknown total",
			uris:       []string{srv.URL + "/head-501-unknown-total"},
			wantLen:    task.UnknownLength,
			wantRanges: true,
		},
		{
			name:       "head 403 presigned falls back to GET 0-0",
			uris:       []string{srv.URL + "/head-403-presigned"},
			wantLen:    8192,
			wantRanges: true,
		},
		{
			name:       "head omits headers fallback 200 no range",
			uris:       []string{srv.URL + "/head-omits-headers-200"},
			wantLen:    8192,
			wantRanges: false,
		},
		{
			name:       "head omits accept-ranges fallback 206",
			uris:       []string{srv.URL + "/head-omits-accept-ranges"},
			wantLen:    8192,
			wantRanges: true,
		},
		{
			name:       "zero-byte resource handled via 416 bytes */0",
			uris:       []string{srv.URL + "/empty-416"},
			wantLen:    0,
			wantRanges: false,
		},
		{
			name:         "multi-URI failover skips 404 to second mirror",
			uris:         []string{srv.URL + "/missing", srv.URL + "/head-405"},
			wantLen:      8192,
			wantRanges:   true,
			wantFinalURI: srv.URL + "/head-405",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta, err := f.Probe(ctx, tc.uris, ports.FetchOptions{})
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			if meta.ContentLength != tc.wantLen || meta.AcceptRanges != tc.wantRanges {
				t.Fatalf("meta = %+v, want len=%d ranges=%v", meta, tc.wantLen, tc.wantRanges)
			}
			if tc.wantETag != "" && meta.ETag != tc.wantETag {
				t.Fatalf("ETag = %q, want %q", meta.ETag, tc.wantETag)
			}
			if tc.wantFileName != "" && meta.SuggestedFileName != tc.wantFileName {
				t.Fatalf("SuggestedFileName = %q, want %q", meta.SuggestedFileName, tc.wantFileName)
			}
			if tc.wantFinalURI != "" && meta.FinalURI != tc.wantFinalURI {
				t.Fatalf("FinalURI = %q, want %q", meta.FinalURI, tc.wantFinalURI)
			}
		})
	}
}

func newProbeFallbackServer(t *testing.T, payload []byte) *httptest.Server {
	t.Helper()
	mux := nethttp.NewServeMux()
	mux.HandleFunc("/head-405", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Method == nethttp.MethodHead {
			w.WriteHeader(nethttp.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("/head-405 fallback Range = %q, want bytes=0-0", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 0-0/8192")
		w.Header().Set("ETag", `"e405"`)
		w.Header().Set("Content-Disposition", `attachment; filename*=UTF-8''%E6%96%87%E4%BB%B6.dat`)
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(payload[:1])
	})
	mux.HandleFunc("/head-501-unknown-total", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Method == nethttp.MethodHead {
			w.WriteHeader(nethttp.StatusNotImplemented)
			return
		}
		w.Header().Set("Content-Range", "bytes 0-0/*")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(payload[:1])
	})
	mux.HandleFunc("/head-403-presigned", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Method == nethttp.MethodHead {
			w.WriteHeader(nethttp.StatusForbidden)
			return
		}
		w.Header().Set("Content-Range", "bytes 0-0/8192")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(payload[:1])
	})
	mux.HandleFunc("/head-omits-headers-200", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Method == nethttp.MethodHead {
			w.WriteHeader(nethttp.StatusOK)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(nethttp.StatusOK)
		_, _ = w.Write(payload)
	})
	mux.HandleFunc("/head-omits-accept-ranges", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Method == nethttp.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(nethttp.StatusOK)
			return
		}
		w.Header().Set("Content-Range", "bytes 0-0/8192")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(payload[:1])
	})
	mux.HandleFunc("/empty-416", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Method == nethttp.MethodHead {
			w.WriteHeader(nethttp.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Range", "bytes */0")
		w.WriteHeader(nethttp.StatusRequestedRangeNotSatisfiable)
	})
	mux.HandleFunc("/missing", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.WriteHeader(nethttp.StatusNotFound)
	})
	return httptest.NewServer(mux)
}

func TestAcceptEncodingIdentityAndCustomHeaders(t *testing.T) {
	defer goleak.VerifyNone(t)

	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write([]byte("raw uncompressed text that must not be transparently gunzipped"))
	if err := gzw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	rawGzip := gzBuf.Bytes()

	var (
		mu             sync.Mutex
		seenAcceptEnc  string
		seenUserAgent  string
		seenReferer    string
		seenHostHeader string
		seenCustom     []string
	)
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		mu.Lock()
		seenAcceptEnc = r.Header.Get("Accept-Encoding")
		seenUserAgent = r.Header.Get("User-Agent")
		seenReferer = r.Header.Get("Referer")
		seenHostHeader = r.Host
		seenCustom = append([]string(nil), r.Header.Values("X-Custom")...)
		mu.Unlock()

		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(rawGzip)))
		w.WriteHeader(nethttp.StatusOK)
		if r.Method != nethttp.MethodHead {
			_, _ = w.Write(rawGzip)
		}
	}))
	defer srv.Close()

	f := mustNewFetcher(t, hosthttp.Config{})
	opts := ports.FetchOptions{
		UserAgent: "Kakera-test/1.0",
		Referer:   "https://ref.example/page",
		Headers: map[string][]string{
			"Accept-Encoding": {"gzip, br"},
			"Host":            {"override.cdn.example"},
			"X-Custom":        {"one", "two"},
		},
	}

	meta, err := f.Probe(context.Background(), []string{srv.URL + "/file.gz"}, opts)
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if meta.ContentLength != int64(len(rawGzip)) {
		t.Fatalf("Probe ContentLength = %d, want %d", meta.ContentLength, len(rawGzip))
	}

	mu.Lock()
	if seenAcceptEnc != "identity" || seenUserAgent != "Kakera-test/1.0" ||
		seenReferer != "https://ref.example/page" || seenHostHeader != "override.cdn.example" ||
		len(seenCustom) != 2 {
		mu.Unlock()
		t.Fatalf("unexpected headers: enc=%q ua=%q ref=%q host=%q custom=%v",
			seenAcceptEnc, seenUserAgent, seenReferer, seenHostHeader, seenCustom)
	}
	mu.Unlock()

	rc, err := f.FetchRange(context.Background(), srv.URL+"/file.gz", 0, -1, opts)
	if err != nil {
		t.Fatalf("FetchRange: %v", err)
	}
	got, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read=%v close=%v", readErr, closeErr)
	}
	if !bytes.Equal(got, rawGzip) {
		t.Fatalf("FetchRange decompressed body unexpectedly: got %d bytes, want raw gzip %d bytes", len(got), len(rawGzip))
	}
}

type headerPrecedenceRec struct {
	method string
	uas    []string
	refs   []string
}

func TestCustomHeaderUserAgentAndRefererPrecedence(t *testing.T) {
	defer goleak.VerifyNone(t)

	var (
		mu   sync.Mutex
		reqs []headerPrecedenceRec
	)
	const body = "hello"
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		mu.Lock()
		reqs = append(reqs, headerPrecedenceRec{
			method: r.Method,
			uas:    append([]string(nil), r.Header.Values("User-Agent")...),
			refs:   append([]string(nil), r.Header.Values("Referer")...),
		})
		mu.Unlock()
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(nethttp.StatusOK)
		if r.Method != nethttp.MethodHead {
			_, _ = w.Write([]byte(body))
		}
	}))
	defer srv.Close()

	f := mustNewFetcher(t, hosthttp.Config{})
	cases := []struct {
		name     string
		opts     ports.FetchOptions
		wantUAs  []string
		wantRefs []string
	}{
		{
			name: "explicit Headers win over opts.UserAgent and opts.Referer",
			opts: ports.FetchOptions{
				UserAgent: "Kakera",
				Referer:   "https://fallback.example/ref",
				Headers: map[string][]string{
					"User-Agent": {"Mozilla/5.0"},
					"Referer":    {"https://custom.example/page"},
				},
			},
			wantUAs:  []string{"Mozilla/5.0"},
			wantRefs: []string{"https://custom.example/page"},
		},
		{
			name: "case-insensitive Headers win over opts",
			opts: ports.FetchOptions{
				UserAgent: "Kakera",
				Referer:   "https://fallback.example/ref",
				Headers: map[string][]string{
					"user-agent": {"CustomUA/2.0"},
					"referer":    {"https://lower.example/page"},
				},
			},
			wantUAs:  []string{"CustomUA/2.0"},
			wantRefs: []string{"https://lower.example/page"},
		},
		{
			name: "leading empty value in Headers is preserved without default clobber",
			opts: ports.FetchOptions{
				UserAgent: "Kakera",
				Referer:   "https://fallback.example/ref",
				Headers: map[string][]string{
					"User-Agent": {"", "CustomUA/3.0"},
					"Referer":    {"", "https://custom.example/second"},
				},
			},
			wantUAs:  []string{"CustomUA/3.0"},
			wantRefs: []string{"", "https://custom.example/second"},
		},
		{
			name: "explicit empty User-Agent and Referer headers are not overwritten by defaults",
			opts: ports.FetchOptions{
				UserAgent: "Kakera",
				Referer:   "https://fallback.example/ref",
				Headers: map[string][]string{
					"User-Agent": {""},
					"Referer":    {""},
				},
			},
			wantUAs:  nil,
			wantRefs: []string{""},
		},
		{
			name: "opts apply when omitted from Headers",
			opts: ports.FetchOptions{
				UserAgent: "Kakera-opt/1.0",
				Referer:   "https://opt.example/ref",
			},
			wantUAs:  []string{"Kakera-opt/1.0"},
			wantRefs: []string{"https://opt.example/ref"},
		},
		{
			name:     "fetcher DefaultUserAgent applies when both Headers and opts omit UserAgent",
			opts:     ports.FetchOptions{},
			wantUAs:  []string{hosthttp.DefaultUserAgent},
			wantRefs: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			reqs = nil
			mu.Unlock()

			probeAndFetchOnce(t, f, srv.URL+"/file.bin", tc.opts)

			mu.Lock()
			gotReqs := append([]headerPrecedenceRec(nil), reqs...)
			mu.Unlock()
			assertHeaderPrecedenceReqs(t, gotReqs, tc.wantUAs, tc.wantRefs)
		})
	}
}

func probeAndFetchOnce(t *testing.T, f *hosthttp.Fetcher, rawURI string, opts ports.FetchOptions) {
	t.Helper()
	if _, err := f.Probe(context.Background(), []string{rawURI}, opts); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	rc, err := f.FetchRange(context.Background(), rawURI, 0, -1, opts)
	if err != nil {
		t.Fatalf("FetchRange: %v", err)
	}
	_, _ = io.Copy(io.Discard, rc)
	if closeErr := rc.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
}

func assertHeaderPrecedenceReqs(t *testing.T, recs []headerPrecedenceRec, wantUAs, wantRefs []string) {
	t.Helper()
	if len(recs) != 2 {
		t.Fatalf("got %d requests, want 2 (HEAD + GET)", len(recs))
	}
	for _, rec := range recs {
		if !slicesEqual(rec.uas, wantUAs) {
			t.Errorf("%s User-Agent = %#v, want %#v", rec.method, rec.uas, wantUAs)
		}
		if !slicesEqual(rec.refs, wantRefs) {
			t.Errorf("%s Referer = %#v, want %#v", rec.method, rec.refs, wantRefs)
		}
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestRedirectTrackingLimitsAndCredentialStripping(t *testing.T) {
	defer goleak.VerifyNone(t)

	rec := &redirectRecorder{}
	srvB := newRedirectTargetServer(rec)
	defer srvB.Close()

	srvA := newRedirectOriginServer(srvB.URL, rec)
	defer srvA.Close()

	srvTLS := httptest.NewTLSServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		nethttp.Redirect(w, r, srvB.URL+"/downgrade-target", nethttp.StatusFound)
	}))
	defer srvTLS.Close()

	f := mustNewFetcher(t, hosthttp.Config{
		TLSConfig: srvTLS.Client().Transport.(*nethttp.Transport).TLSClientConfig,
	})
	credOpts := ports.FetchOptions{
		Headers: map[string][]string{
			"Authorization":       {"Bearer secret-token"},
			"Proxy-Authorization": {"Basic c2VjcmV0"},
			"Cookie":              {"sid=topsecret"},
		},
	}

	meta, err := f.Probe(context.Background(), []string{srvA.URL + "/same-redir"}, credOpts)
	if err != nil || meta.FinalURI != srvA.URL+"/same-final" {
		t.Fatalf("same-host Probe = (%+v, %v)", meta, err)
	}
	rec.assertSameHostCreds(t, "Bearer secret-token", "sid=topsecret")

	meta, err = f.Probe(context.Background(), []string{srvA.URL + "/cross-redir"}, credOpts)
	if err != nil || meta.FinalURI != srvB.URL+"/cross-target" {
		t.Fatalf("cross-host Probe = (%+v, %v)", meta, err)
	}
	rec.assertCrossHostStripped(t)

	if _, err := f.Probe(context.Background(), []string{srvTLS.URL + "/downgrade"}, credOpts); err != nil {
		t.Fatalf("downgrade Probe: %v", err)
	}
	rec.assertDowngradeStripped(t)

	if _, err := f.Probe(context.Background(), []string{srvA.URL + "/loop"}, ports.FetchOptions{MaxRedirects: 2}); !errors.Is(err, ports.ErrFatalRemote) {
		t.Fatalf("Probe(loop, MaxRedirects=2) err = %v, want ErrFatalRemote", err)
	}
	if _, err := f.Probe(context.Background(), []string{srvA.URL + "/same-redir"}, ports.FetchOptions{MaxRedirects: -1}); !errors.Is(err, ports.ErrFatalRemote) {
		t.Fatalf("Probe(same-redir, MaxRedirects=-1) err = %v, want ErrFatalRemote", err)
	}
}

type probeHeaderCapture struct {
	mu      sync.Mutex
	records []capturedHeaders
}

type capturedHeaders struct {
	method    string
	auth      string
	proxyAuth string
	cookie    string
	host      string
}

func (c *probeHeaderCapture) record(r *nethttp.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.records = append(c.records, capturedHeaders{
		method:    r.Method,
		auth:      r.Header.Get("Authorization"),
		proxyAuth: r.Header.Get("Proxy-Authorization"),
		cookie:    r.Header.Get("Cookie"),
		host:      r.Host,
	})
}

func (c *probeHeaderCapture) snapshot() []capturedHeaders {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]capturedHeaders, len(c.records))
	copy(out, c.records)
	return out
}

func TestProbeHeadRedirectFallbackStripsCrossOriginAndDowngradeCredentials(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := tck.DeterministicPayload(132, 4096)
	crossCap := &probeHeaderCapture{}
	downgradeCap := &probeHeaderCapture{}

	foreignSrv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		switch r.URL.Path {
		case "/cross-final":
			crossCap.record(r)
		case "/downgrade-final":
			downgradeCap.record(r)
		}
		if r.Method == nethttp.MethodHead {
			w.WriteHeader(nethttp.StatusOK)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", len(payload)))
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(payload[:1])
	}))
	defer foreignSrv.Close()

	originHTTP := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		nethttp.Redirect(w, r, foreignSrv.URL+"/cross-final", nethttp.StatusFound)
	}))
	defer originHTTP.Close()

	originTLS := httptest.NewTLSServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		nethttp.Redirect(w, r, foreignSrv.URL+"/downgrade-final", nethttp.StatusFound)
	}))
	defer originTLS.Close()

	f := mustNewFetcher(t, hosthttp.Config{
		TLSConfig: originTLS.Client().Transport.(*nethttp.Transport).TLSClientConfig,
	})
	credOpts := ports.FetchOptions{
		Headers: map[string][]string{
			"Authorization":       {"Bearer SUPER_SECRET_TOKEN"},
			"Proxy-Authorization": {"Basic c2VjcmV0"},
			"Cookie":              {"session=TOP_SECRET_COOKIE"},
			"Host":                {"origin-private.example"},
		},
	}

	assertStripped := func(label string, cap *probeHeaderCapture) {
		t.Helper()
		recs := cap.snapshot()
		if len(recs) != 2 || recs[0].method != nethttp.MethodHead || recs[1].method != nethttp.MethodGet {
			t.Fatalf("%s: expected [HEAD, GET] fallback sequence, got %+v", label, recs)
		}
		for _, rec := range recs {
			if rec.auth != "" || rec.proxyAuth != "" || rec.cookie != "" || rec.host == "origin-private.example" {
				t.Fatalf("%s (%s): leaked sensitive header/host: %+v", label, rec.method, rec)
			}
		}
	}

	meta, err := f.Probe(context.Background(), []string{originHTTP.URL + "/start"}, credOpts)
	if err != nil || meta.ContentLength != int64(len(payload)) || !meta.AcceptRanges {
		t.Fatalf("cross-host Probe = (%+v, %v)", meta, err)
	}
	assertStripped("cross-host", crossCap)

	meta, err = f.Probe(context.Background(), []string{originTLS.URL + "/start"}, credOpts)
	if err != nil || meta.ContentLength != int64(len(payload)) || !meta.AcceptRanges {
		t.Fatalf("https->http downgrade Probe = (%+v, %v)", meta, err)
	}
	assertStripped("https->http downgrade", downgradeCap)
}

func TestProbeRangeZero200OKRejectsAcceptRangesLie(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := tck.DeterministicPayload(8, 2048)
	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Method == nethttp.MethodHead {
			w.WriteHeader(nethttp.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(nethttp.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	f := mustNewFetcher(t, hosthttp.Config{})
	meta, err := f.Probe(context.Background(), []string{srv.URL + "/lie"}, ports.FetchOptions{})
	if err != nil {
		t.Fatalf("Probe(lie): %v", err)
	}
	if meta.ContentLength != int64(len(payload)) {
		t.Fatalf("Probe(lie) ContentLength = %d, want %d", meta.ContentLength, len(payload))
	}
	if meta.AcceptRanges {
		t.Fatal("Probe(lie) AcceptRanges = true, want false when server returned 200 OK to Range: bytes=0-0")
	}
}

type redirectRecorder struct {
	mu             sync.Mutex
	sameHostAuth   string
	sameHostCookie string
	crossHostAuth  string
	crossHostProxy string
	crossHostCook  string
	downgradeAuth  string
	downgradeCook  string
}

func (r *redirectRecorder) assertSameHostCreds(t *testing.T, wantAuth, wantCookie string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sameHostAuth != wantAuth || r.sameHostCookie != wantCookie {
		t.Fatalf("same-host redirect stripped creds: auth=%q cookie=%q", r.sameHostAuth, r.sameHostCookie)
	}
}

func (r *redirectRecorder) assertCrossHostStripped(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.crossHostAuth != "" || r.crossHostProxy != "" || r.crossHostCook != "" {
		t.Fatalf("cross-host redirect leaked creds: auth=%q proxy=%q cookie=%q", r.crossHostAuth, r.crossHostProxy, r.crossHostCook)
	}
}

func (r *redirectRecorder) assertDowngradeStripped(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.downgradeAuth != "" || r.downgradeCook != "" {
		t.Fatalf("https->http downgrade leaked creds: auth=%q cookie=%q", r.downgradeAuth, r.downgradeCook)
	}
}

func newRedirectTargetServer(rec *redirectRecorder) *httptest.Server {
	return httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		rec.mu.Lock()
		switch r.URL.Path {
		case "/cross-target":
			rec.crossHostAuth = r.Header.Get("Authorization")
			rec.crossHostProxy = r.Header.Get("Proxy-Authorization")
			rec.crossHostCook = r.Header.Get("Cookie")
		case "/downgrade-target":
			rec.downgradeAuth = r.Header.Get("Authorization")
			rec.downgradeCook = r.Header.Get("Cookie")
		}
		rec.mu.Unlock()
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", "4")
		w.WriteHeader(nethttp.StatusOK)
		if r.Method != nethttp.MethodHead {
			_, _ = w.Write([]byte("abcd"))
		}
	}))
}

func newRedirectOriginServer(targetBase string, rec *redirectRecorder) *httptest.Server {
	return httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		switch r.URL.Path {
		case "/same-redir":
			nethttp.Redirect(w, r, "/same-final", nethttp.StatusFound)
		case "/same-final":
			rec.mu.Lock()
			rec.sameHostAuth = r.Header.Get("Authorization")
			rec.sameHostCookie = r.Header.Get("Cookie")
			rec.mu.Unlock()
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", "4")
			w.WriteHeader(nethttp.StatusOK)
			if r.Method != nethttp.MethodHead {
				_, _ = w.Write([]byte("same"))
			}
		case "/cross-redir":
			nethttp.Redirect(w, r, targetBase+"/cross-target", nethttp.StatusFound)
		case "/loop":
			nethttp.Redirect(w, r, "/loop", nethttp.StatusFound)
		default:
			w.WriteHeader(nethttp.StatusNotFound)
		}
	}))
}

func TestConditionalValidatorsWeakETagAnd412(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := tck.DeterministicPayload(99, 4096)
	var seenWeakIfRange atomic.Value
	seenWeakIfRange.Store("")

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/weak-etag", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		seenWeakIfRange.Store(r.Header.Get("If-Range"))
		w.Header().Set("ETag", `W/"weak-v2"`)
		w.Header().Set("Content-Range", "bytes 0-511/4096")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(payload[:512])
	})
	mux.HandleFunc("/status-412", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.WriteHeader(nethttp.StatusPreconditionFailed)
	})
	mux.HandleFunc("/if-range-200-no-etag", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.WriteHeader(nethttp.StatusOK)
		_, _ = w.Write(payload)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	f := mustNewFetcher(t, hosthttp.Config{})
	ctx := context.Background()

	rc, err := f.FetchRange(ctx, srv.URL+"/weak-etag", 0, 512, ports.FetchOptions{
		ExpectedETag: `W/"weak-v2"`,
	})
	if err != nil {
		t.Fatalf("FetchRange(weak-etag match): %v", err)
	}
	got, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil || closeErr != nil || !bytes.Equal(got, payload[:512]) {
		t.Fatalf("weak-etag match failed: readErr=%v closeErr=%v len=%d", readErr, closeErr, len(got))
	}
	if ifRange, _ := seenWeakIfRange.Load().(string); ifRange != "" {
		t.Fatalf("weak ETag must not be sent in If-Range, got %q", ifRange)
	}

	mismatchCases := []struct {
		name string
		path string
		opts ports.FetchOptions
	}{
		{"weak-etag mismatch", "/weak-etag", ports.FetchOptions{ExpectedETag: `W/"weak-v1"`}},
		{"412 precondition failed", "/status-412", ports.FetchOptions{ExpectedETag: `"v1"`}},
		{"200 fallback after If-Range without echoed ETag", "/if-range-200-no-etag", ports.FetchOptions{ExpectedETag: `"v1"`}},
	}
	for _, tc := range mismatchCases {
		rc, err = f.FetchRange(ctx, srv.URL+tc.path, 0, 512, tc.opts)
		closeIfNonNil(rc)
		if !errors.Is(err, ports.ErrSourceChanged) {
			t.Errorf("%s: err = %v, want ErrSourceChanged", tc.name, err)
		}
	}
}

func TestPartialContentOffsetTrailingBytesShortEOFAndHeaderTimeout(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := tck.DeterministicPayload(101, 4096)
	stopHang := make(chan struct{})

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/broken-206-offset", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 0-99/4096")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(payload[:100])
	})
	mux.HandleFunc("/extra-trailing", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 0-99/4096")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(payload[:256])
	})
	mux.HandleFunc("/short-eof", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 0-511/4096")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(payload[:64])
	})
	mux.HandleFunc("/hang-headers", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
		select {
		case <-r.Context().Done():
		case <-stopHang:
		}
	})

	srv := httptest.NewServer(mux)
	defer func() {
		close(stopHang)
		srv.Close()
	}()

	f := mustNewFetcher(t, hosthttp.Config{})
	ctx := context.Background()

	rc, err := f.FetchRange(ctx, srv.URL+"/broken-206-offset", 100, 200, ports.FetchOptions{})
	closeIfNonNil(rc)
	if !errors.Is(err, ports.ErrUnsupportedRange) {
		t.Fatalf("broken-206-offset err = %v, want ErrUnsupportedRange", err)
	}

	rc, err = f.FetchRange(ctx, srv.URL+"/extra-trailing", 0, 100, ports.FetchOptions{})
	if err != nil {
		t.Fatalf("extra-trailing: %v", err)
	}
	got, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil || len(got) != 100 || !bytes.Equal(got, payload[:100]) {
		t.Fatalf("extra-trailing: readErr=%v len=%d, want 100 exact bytes", readErr, len(got))
	}

	rc, err = f.FetchRange(ctx, srv.URL+"/short-eof", 0, 512, ports.FetchOptions{})
	if err != nil {
		t.Fatalf("short-eof: %v", err)
	}
	_, readErr = io.ReadAll(rc)
	_ = rc.Close()
	if !errors.Is(readErr, ports.ErrTransientRemote) || !errors.Is(readErr, io.ErrUnexpectedEOF) {
		t.Fatalf("short-eof readErr = %v, want ErrTransientRemote+ErrUnexpectedEOF", readErr)
	}

	rc, err = f.FetchRange(ctx, srv.URL+"/hang-headers", 0, 512, ports.FetchOptions{
		RequestTimeout: algebraic.FromStdDuration(80 * time.Millisecond),
	})
	closeIfNonNil(rc)
	if !errors.Is(err, ports.ErrTransientRemote) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("hang-headers err = %v, want ErrTransientRemote+DeadlineExceeded", err)
	}
}

func TestFetchRangeContentRangeOverflowAndUnexpected206(t *testing.T) {
	defer goleak.VerifyNone(t)

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/overflow-zero", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 0-9223372036854775807/*")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write([]byte("hello"))
	})
	mux.HandleFunc("/overflow-offset", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 1-9223372036854775807/*")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write([]byte("hello"))
	})
	mux.HandleFunc("/near-max-eof", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 1-9223372036854775806/*")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write([]byte("hello"))
	})
	mux.HandleFunc("/unexpected-206-prefix", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 0-99/1000")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(bytes.Repeat([]byte("a"), 100))
	})
	mux.HandleFunc("/unexpected-206-nonzero-start", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 10-99/100")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(bytes.Repeat([]byte("b"), 90))
	})
	mux.HandleFunc("/open-ended-truncated", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 100-199/1000")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(bytes.Repeat([]byte("c"), 100))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	f := mustNewFetcher(t, hosthttp.Config{})
	ctx := context.Background()

	rejectCases := []struct {
		name       string
		path       string
		start, end int64
	}{
		{"overflow 0-MaxInt64/*", "/overflow-zero", 0, -1},
		{"overflow 1-MaxInt64/*", "/overflow-offset", 1, -1},
		{"unexpected 206 on non-ranged GET", "/unexpected-206-prefix", 0, -1},
		{"unexpected 206 nonzero start on non-ranged GET", "/unexpected-206-nonzero-start", 0, -1},
		{"open-ended ranged truncated before total", "/open-ended-truncated", 100, -1},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			rc, err := f.FetchRange(ctx, srv.URL+tc.path, tc.start, tc.end, ports.FetchOptions{})
			closeIfNonNil(rc)
			if !errors.Is(err, ports.ErrUnsupportedRange) {
				t.Fatalf("%s: err = %v, want ErrUnsupportedRange", tc.name, err)
			}
			if rc != nil {
				t.Fatalf("%s: returned non-nil body on error", tc.name)
			}
		})
	}

	t.Run("near-max valid span still detects premature EOF", func(t *testing.T) {
		rc, err := f.FetchRange(ctx, srv.URL+"/near-max-eof", 1, -1, ports.FetchOptions{})
		if err != nil {
			t.Fatalf("FetchRange(/near-max-eof): %v", err)
		}
		_, readErr := io.ReadAll(rc)
		_ = rc.Close()
		if !errors.Is(readErr, ports.ErrTransientRemote) || !errors.Is(readErr, io.ErrUnexpectedEOF) {
			t.Fatalf("near-max-eof readErr = %v, want ErrTransientRemote+ErrUnexpectedEOF", readErr)
		}
	})
}

func TestFetchRangeExpectedTotalLengthConsistency(t *testing.T) {
	defer goleak.VerifyNone(t)

	v2Bytes := bytes.Repeat([]byte{0xBB}, 2000)
	v1Bytes := bytes.Repeat([]byte{0xAA}, 1000)

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/206-grow", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 500-999/2000")
		w.Header().Set("Content-Length", "500")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(v2Bytes[500:1000])
	})
	mux.HandleFunc("/206-shrink", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 500-799/800")
		w.Header().Set("Content-Length", "300")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(v2Bytes[500:800])
	})
	mux.HandleFunc("/206-match", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 500-999/1000")
		w.Header().Set("Content-Length", "500")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(v1Bytes[500:1000])
	})
	mux.HandleFunc("/206-star-beyond", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 500-1000/*")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(v2Bytes[500:1001])
	})
	mux.HandleFunc("/206-star-within", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 500-999/*")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(v1Bytes[500:1000])
	})
	mux.HandleFunc("/206-nonranged-drift", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes 0-799/800")
		w.WriteHeader(nethttp.StatusPartialContent)
		_, _ = w.Write(v2Bytes[:800])
	})
	mux.HandleFunc("/416-shrink", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes */500")
		w.WriteHeader(nethttp.StatusRequestedRangeNotSatisfiable)
	})
	mux.HandleFunc("/416-same", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Range", "bytes */1000")
		w.WriteHeader(nethttp.StatusRequestedRangeNotSatisfiable)
	})
	mux.HandleFunc("/200-grow", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Length", "2000")
		w.WriteHeader(nethttp.StatusOK)
		_, _ = w.Write(v2Bytes)
	})
	mux.HandleFunc("/200-shrink", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Length", "800")
		w.WriteHeader(nethttp.StatusOK)
		_, _ = w.Write(v2Bytes[:800])
	})
	mux.HandleFunc("/200-empty", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(nethttp.StatusOK)
	})
	mux.HandleFunc("/200-match", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(nethttp.StatusOK)
		_, _ = w.Write(v1Bytes)
	})
	mux.HandleFunc("/200-chunked", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.WriteHeader(nethttp.StatusOK)
		if fl, ok := w.(nethttp.Flusher); ok {
			fl.Flush()
		}
		_, _ = w.Write(v1Bytes)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	f := mustNewFetcher(t, hosthttp.Config{})
	ctx := context.Background()
	expect1000 := ports.FetchOptions{ExpectedTotalLength: 1000}

	driftCases := []struct {
		name       string
		path       string
		start, end int64
		wantStatus int
	}{
		{"206 growth 1000->2000", "/206-grow", 500, 1000, nethttp.StatusPartialContent},
		{"206 shrink 1000->800", "/206-shrink", 500, 1000, nethttp.StatusPartialContent},
		{"206 unknown total end>=expected", "/206-star-beyond", 500, 1000, nethttp.StatusPartialContent},
		{"206 non-ranged drift returns SourceChanged first", "/206-nonranged-drift", 0, -1, nethttp.StatusPartialContent},
		{"416 shrink 1000->500", "/416-shrink", 800, 1000, nethttp.StatusRequestedRangeNotSatisfiable},
		{"200 non-ranged growth 1000->2000", "/200-grow", 0, -1, nethttp.StatusOK},
		{"200 non-ranged shrink 1000->800", "/200-shrink", 0, -1, nethttp.StatusOK},
		{"200 non-ranged shrink 1000->0", "/200-empty", 0, -1, nethttp.StatusOK},
		{"200 ranged fallback drift returns SourceChanged first", "/200-grow", 500, 1000, nethttp.StatusOK},
	}
	for _, tc := range driftCases {
		t.Run(tc.name, func(t *testing.T) {
			rc, err := f.FetchRange(ctx, srv.URL+tc.path, tc.start, tc.end, expect1000)
			closeIfNonNil(rc)
			if rc != nil {
				t.Fatalf("%s: expected nil body (zero v2 bytes leaked)", tc.name)
			}
			if !errors.Is(err, ports.ErrSourceChanged) {
				t.Fatalf("%s: err = %v, want ErrSourceChanged", tc.name, err)
			}
			var re *ports.RemoteError
			if !errors.As(err, &re) || re.HTTPStatus != tc.wantStatus {
				t.Fatalf("%s: RemoteError = %+v, want HTTPStatus=%d", tc.name, re, tc.wantStatus)
			}
		})
	}

	t.Run("416 matching total still returns ErrUnsupportedRange", func(t *testing.T) {
		rc, err := f.FetchRange(ctx, srv.URL+"/416-same", 1000, 1100, expect1000)
		closeIfNonNil(rc)
		if !errors.Is(err, ports.ErrUnsupportedRange) || errors.Is(err, ports.ErrSourceChanged) {
			t.Fatalf("416-same err = %v, want ErrUnsupportedRange (not ErrSourceChanged)", err)
		}
	})

	okCases := []struct {
		name       string
		path       string
		start, end int64
		opts       ports.FetchOptions
		want       []byte
	}{
		{"206 matching total", "/206-match", 500, 1000, expect1000, v1Bytes[500:1000]},
		{"206 unknown total within bounds", "/206-star-within", 500, 1000, expect1000, v1Bytes[500:1000]},
		{"200 matching total", "/200-match", 0, -1, expect1000, v1Bytes},
		{"200 chunked unknown length", "/200-chunked", 0, -1, expect1000, v1Bytes},
		{"disabled ExpectedTotalLength=0 allows 206 shrink tail", "/206-shrink", 500, 1000, ports.FetchOptions{}, v2Bytes[500:800]},
		{"disabled ExpectedTotalLength=-1 allows 206 growth", "/206-grow", 500, 1000, ports.FetchOptions{ExpectedTotalLength: task.UnknownLength}, v2Bytes[500:1000]},
		{"disabled ExpectedTotalLength=0 allows 200 growth", "/200-grow", 0, -1, ports.FetchOptions{}, v2Bytes},
	}
	for _, tc := range okCases {
		t.Run(tc.name, func(t *testing.T) {
			rc, err := f.FetchRange(ctx, srv.URL+tc.path, tc.start, tc.end, tc.opts)
			if err != nil {
				t.Fatalf("%s: FetchRange: %v", tc.name, err)
			}
			got, readErr := io.ReadAll(rc)
			closeErr := rc.Close()
			if readErr != nil || closeErr != nil || !bytes.Equal(got, tc.want) {
				t.Fatalf("%s: readErr=%v closeErr=%v len=%d want=%d", tc.name, readErr, closeErr, len(got), len(tc.want))
			}
		})
	}
}

func TestRetryAfterParsingSecondsAndHTTPDate(t *testing.T) {
	defer goleak.VerifyNone(t)

	futureDate := time.Now().UTC().Add(45 * time.Second).Format(nethttp.TimeFormat)
	mux := nethttp.NewServeMux()
	mux.HandleFunc("/429-seconds", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(nethttp.StatusTooManyRequests)
	})
	mux.HandleFunc("/503-date", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Retry-After", futureDate)
		w.WriteHeader(nethttp.StatusServiceUnavailable)
	})
	mux.HandleFunc("/429-overflow", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Retry-After", "9223372036854775807")
		w.WriteHeader(nethttp.StatusTooManyRequests)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	f := mustNewFetcher(t, hosthttp.Config{})

	_, err := f.Probe(context.Background(), []string{srv.URL + "/429-seconds"}, ports.FetchOptions{})
	var remErr *ports.RemoteError
	if !errors.As(err, &remErr) || !errors.Is(err, ports.ErrTransientRemote) {
		t.Fatalf("429-seconds err = %v, want *ports.RemoteError(ErrTransientRemote)", err)
	}
	if remErr.HTTPStatus != 429 || remErr.RetryAfter != 17*time.Second {
		t.Fatalf("429-seconds RemoteError = %+v, want status=429 RetryAfter=17s", remErr)
	}

	_, err = f.Probe(context.Background(), []string{srv.URL + "/503-date"}, ports.FetchOptions{})
	remErr = nil
	if !errors.As(err, &remErr) || !errors.Is(err, ports.ErrTransientRemote) {
		t.Fatalf("503-date err = %v, want *ports.RemoteError(ErrTransientRemote)", err)
	}
	if remErr.HTTPStatus != 503 || remErr.RetryAfter < 30*time.Second || remErr.RetryAfter > 50*time.Second {
		t.Fatalf("503-date RemoteError RetryAfter = %v, want ~45s", remErr.RetryAfter)
	}

	_, err = f.Probe(context.Background(), []string{srv.URL + "/429-overflow"}, ports.FetchOptions{})
	remErr = nil
	if !errors.As(err, &remErr) || !errors.Is(err, ports.ErrTransientRemote) {
		t.Fatalf("429-overflow err = %v, want *ports.RemoteError(ErrTransientRemote)", err)
	}
	if remErr.RetryAfter != time.Duration(math.MaxInt64) {
		t.Fatalf("429-overflow RetryAfter = %v, want math.MaxInt64 (no negative overflow)", remErr.RetryAfter)
	}
}

func TestHTTP2LoopbackAndSkipVerifyTLS(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := tck.DeterministicPayload(202, 16*1024)
	var seenProtoMajor atomic.Int32

	srv := httptest.NewUnstartedServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		seenProtoMajor.Store(int32(r.ProtoMajor))
		w.Header().Set("ETag", `"h2-etag"`)
		nethttp.ServeContent(w, r, "h2.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(payload))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	certPool := x509.NewCertPool()
	certPool.AddCert(srv.Certificate())
	tlsCfg := srv.Client().Transport.(*nethttp.Transport).TLSClientConfig.Clone()
	tlsCfg.RootCAs = certPool

	f := mustNewFetcher(t, hosthttp.Config{TLSConfig: tlsCfg})
	meta, err := f.Probe(context.Background(), []string{srv.URL + "/h2.bin"}, ports.FetchOptions{})
	if err != nil || meta.ContentLength != int64(len(payload)) || !meta.AcceptRanges {
		t.Fatalf("Probe(H2) = (%+v, %v)", meta, err)
	}
	if gotProto := seenProtoMajor.Load(); gotProto != 2 {
		t.Fatalf("HTTP/2 loopback negotiated HTTP/%d, want HTTP/2", gotProto)
	}

	rc, err := f.FetchRange(context.Background(), srv.URL+"/h2.bin", 1024, 4096, ports.FetchOptions{ExpectedETag: `"h2-etag"`})
	if err != nil {
		t.Fatalf("FetchRange(H2): %v", err)
	}
	got, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil || !bytes.Equal(got, payload[1024:4096]) {
		t.Fatalf("FetchRange(H2) mismatch: readErr=%v len=%d", readErr, len(got))
	}

	strictFetcher := mustNewFetcher(t, hosthttp.Config{})
	if _, err := strictFetcher.Probe(context.Background(), []string{srv.URL + "/h2.bin"}, ports.FetchOptions{}); !errors.Is(err, ports.ErrTransientRemote) {
		t.Fatalf("strict Probe(self-signed) err = %v, want ErrTransientRemote", err)
	}
	if _, err := strictFetcher.Probe(context.Background(), []string{srv.URL + "/h2.bin"}, ports.FetchOptions{SkipVerifyTLS: true}); err != nil {
		t.Fatalf("SkipVerifyTLS Probe(self-signed): %v", err)
	}
	if _, err := strictFetcher.Probe(context.Background(), []string{srv.URL + "/h2.bin"}, ports.FetchOptions{}); err == nil {
		t.Fatal("default transport lost TLS verification after SkipVerifyTLS call")
	}
}

type stubDNSResolver struct {
	addrs []netip.Addr
	calls atomic.Int32
}

func (s *stubDNSResolver) LookupIPAddr(_ context.Context, _ string) ([]netip.Addr, error) {
	s.calls.Add(1)
	return s.addrs, nil
}

type stubProxyRouter struct {
	target ports.ProxyTarget
	err    error
	calls  atomic.Int32
}

func (s *stubProxyRouter) Route(_ context.Context, _ string) (ports.ProxyTarget, error) {
	s.calls.Add(1)
	if s.err != nil {
		return ports.ProxyTarget{}, s.err
	}
	return s.target, nil
}

func TestProxyRouterErrorWrapsInvalidProxyAndInvalidArgument(t *testing.T) {
	defer goleak.VerifyNone(t)

	router := &stubProxyRouter{
		err: errors.New("proxy rule failed for http://user:routersecret@proxy.example:8080"),
	}
	f := mustNewFetcher(t, hosthttp.Config{ProxyRouter: router})

	_, probeErr := f.Probe(context.Background(), []string{"http://target.example/file.bin"}, ports.FetchOptions{})
	if !errors.Is(probeErr, hosthttp.ErrInvalidProxy) || !errors.Is(probeErr, ports.ErrInvalidArgument) {
		t.Fatalf("Probe(router err) = %v, want ErrInvalidProxy + ports.ErrInvalidArgument", probeErr)
	}
	if strings.Contains(probeErr.Error(), "routersecret") {
		t.Fatalf("Probe(router err) leaked proxy secret: %q", probeErr.Error())
	}

	rc, fetchErr := f.FetchRange(context.Background(), "http://target.example/file.bin", 0, 10, ports.FetchOptions{})
	closeIfNonNil(rc)
	if !errors.Is(fetchErr, hosthttp.ErrInvalidProxy) || !errors.Is(fetchErr, ports.ErrInvalidArgument) {
		t.Fatalf("FetchRange(router err) = %v, want ErrInvalidProxy + ports.ErrInvalidArgument", fetchErr)
	}
	if strings.Contains(fetchErr.Error(), "routersecret") {
		t.Fatalf("FetchRange(router err) leaked proxy secret: %q", fetchErr.Error())
	}
}

func TestCustomDNSResolverRouting(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := []byte("resolved-via-custom-dns")
	origin := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		nethttp.ServeContent(w, r, "data.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(payload))
	}))
	defer origin.Close()

	_, originPort, err := net.SplitHostPort(strings.TrimPrefix(origin.URL, "http://"))
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	dnsStub := &stubDNSResolver{addrs: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}
	f := mustNewFetcher(t, hosthttp.Config{DNS: dnsStub})

	meta, err := f.Probe(context.Background(), []string{"http://synthetic.kakera.test:" + originPort + "/data.bin"}, ports.FetchOptions{})
	if err != nil {
		t.Fatalf("Probe(custom DNS): %v", err)
	}
	if meta.ContentLength != int64(len(payload)) || dnsStub.calls.Load() == 0 {
		t.Fatalf("custom DNS failed: meta=%+v calls=%d", meta, dnsStub.calls.Load())
	}
}

func TestHTTPProxyAndSOCKS5DialerRouting(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := []byte("proxied-and-resolved-payload")
	origin := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		nethttp.ServeContent(w, r, "data.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(payload))
	}))
	defer origin.Close()

	var (
		proxyMu     sync.Mutex
		proxyAuth   string
		proxyHitURL string
	)
	httpProxy := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		proxyMu.Lock()
		proxyAuth = r.Header.Get("Proxy-Authorization")
		proxyHitURL = r.RequestURI
		proxyMu.Unlock()
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(nethttp.StatusOK)
		if r.Method != nethttp.MethodHead {
			_, _ = w.Write(payload)
		}
	}))
	defer httpProxy.Close()

	passBox := secret.New("proxy-secret-pw")
	router := &stubProxyRouter{
		target: ports.ProxyTarget{
			Kind:     ports.ProxyKindHTTP,
			Address:  strings.TrimPrefix(httpProxy.URL, "http://"),
			Username: "alice",
			Password: passBox,
		},
	}

	var (
		socksMu     sync.Mutex
		socksTarget ports.ProxyTarget
		socksCalls  int
	)
	socksDialer := func(ctx context.Context, proxy ports.ProxyTarget, network, addr string) (net.Conn, error) {
		socksMu.Lock()
		socksTarget = proxy
		socksCalls++
		socksMu.Unlock()
		var d net.Dialer
		return d.DialContext(ctx, network, strings.TrimPrefix(origin.URL, "http://"))
	}

	f := mustNewFetcher(t, hosthttp.Config{
		ProxyRouter:  router,
		SOCKS5Dialer: socksDialer,
	})

	if _, err := f.Probe(context.Background(), []string{"http://target.example/file.bin"}, ports.FetchOptions{}); err != nil {
		t.Fatalf("Probe(HTTP proxy router): %v", err)
	}
	wantBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:proxy-secret-pw"))
	proxyMu.Lock()
	gotAuth, gotHit := proxyAuth, proxyHitURL
	proxyMu.Unlock()
	if gotAuth != wantBasic || !strings.Contains(gotHit, "target.example/file.bin") {
		t.Fatalf("HTTP proxy received auth=%q hit=%q, want auth=%q", gotAuth, gotHit, wantBasic)
	}

	beforeRouterCalls := router.calls.Load()
	rc, err := f.FetchRange(context.Background(), "http://remote.invalid/data.bin", 0, 7, ports.FetchOptions{
		ProxyOverride: algebraic.Some(mustParseProxyOverride(t, "socks5h://bob:s5pass@127.0.0.1:1080")),
	})
	if err != nil {
		t.Fatalf("FetchRange(per-request SOCKS5 override): %v", err)
	}
	got, readErr := io.ReadAll(rc)
	_ = rc.Close()
	if readErr != nil || string(got) != "proxied" {
		t.Fatalf("SOCKS5 override body = (%q, %v), want %q", string(got), readErr, "proxied")
	}
	if router.calls.Load() != beforeRouterCalls {
		t.Fatal("per-request ProxyOverride must bypass global ProxyRouter")
	}
	socksMu.Lock()
	if socksCalls != 1 || socksTarget.Kind != ports.ProxyKindSOCKS5 || socksTarget.Address != "127.0.0.1:1080" || socksTarget.Username != "bob" || !socksTarget.Password.IsValid() {
		socksMu.Unlock()
		t.Fatalf("SOCKS5Dialer received unexpected args: calls=%d target=%+v", socksCalls, socksTarget)
	}
	socksMu.Unlock()

	s5Router := &stubProxyRouter{
		target: ports.ProxyTarget{
			Kind:    ports.ProxyKindSOCKS5,
			Address: "127.0.0.1:1081",
		},
	}
	s5Fetcher := mustNewFetcher(t, hosthttp.Config{
		ProxyRouter:  s5Router,
		SOCKS5Dialer: socksDialer,
	})
	if _, err := s5Fetcher.Probe(context.Background(), []string{"http://remote.invalid/data.bin"}, ports.FetchOptions{}); err != nil {
		t.Fatalf("Probe(router SOCKS5): %v", err)
	}

	noSocks := mustNewFetcher(t, hosthttp.Config{})
	_, err = noSocks.Probe(context.Background(), []string{origin.URL + "/data.bin"}, ports.FetchOptions{
		ProxyOverride: algebraic.Some(mustParseProxyOverride(t, "socks5://user:topsecret@127.0.0.1:1080")),
	})
	if !errors.Is(err, hosthttp.ErrSOCKS5Unsupported) || strings.Contains(err.Error(), "topsecret") {
		t.Fatalf("SOCKS5 without dialer err = %v, want redacted ErrSOCKS5Unsupported", err)
	}
}

func TestProxyOverrideDirectBypassesRouterAndInvalidFailsClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	payload := []byte("direct-bypass-origin-body")
	origin := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		nethttp.ServeContent(w, r, "direct.bin", time.Unix(1_700_000_000, 0).UTC(), bytes.NewReader(payload))
	}))
	defer origin.Close()

	router := &stubProxyRouter{
		err: errors.New("global router must not be consulted"),
	}
	f := mustNewFetcher(t, hosthttp.Config{ProxyRouter: router})

	directOpts := ports.FetchOptions{
		ProxyOverride: algebraic.Some(option.DirectProxyOverride()),
	}
	meta, err := f.Probe(context.Background(), []string{origin.URL + "/direct.bin"}, directOpts)
	if err != nil {
		t.Fatalf("Probe(DirectProxyOverride): %v", err)
	}
	if meta.ContentLength != int64(len(payload)) {
		t.Fatalf("Probe(DirectProxyOverride) ContentLength = %d, want %d", meta.ContentLength, len(payload))
	}

	rc, err := f.FetchRange(context.Background(), origin.URL+"/direct.bin", 0, 13, directOpts)
	if err != nil {
		t.Fatalf("FetchRange(DirectProxyOverride): %v", err)
	}
	got, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil || closeErr != nil || string(got) != "direct-bypass" {
		t.Fatalf("FetchRange(DirectProxyOverride) = (%q, read=%v, close=%v)", string(got), readErr, closeErr)
	}
	if calls := router.calls.Load(); calls != 0 {
		t.Fatalf("ProxyRouter.Route called %d times, want 0 for DirectProxyOverride", calls)
	}

	var invalidProxy option.ProxyOverride
	invalidOpts := ports.FetchOptions{
		ProxyOverride: algebraic.Some(invalidProxy),
	}
	if _, err := f.Probe(context.Background(), []string{origin.URL + "/direct.bin"}, invalidOpts); !errors.Is(err, hosthttp.ErrInvalidProxy) || !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Probe(invalid ProxyOverride) err = %v, want ErrInvalidProxy + ports.ErrInvalidArgument", err)
	}
	rcBad, err := f.FetchRange(context.Background(), origin.URL+"/direct.bin", 0, 5, invalidOpts)
	closeIfNonNil(rcBad)
	if !errors.Is(err, hosthttp.ErrInvalidProxy) || !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("FetchRange(invalid ProxyOverride) err = %v, want ErrInvalidProxy + ports.ErrInvalidArgument", err)
	}
	if calls := router.calls.Load(); calls != 0 {
		t.Fatalf("ProxyRouter.Route called %d times on invalid override, want 0", calls)
	}
}

func mustParseProxyOverride(t *testing.T, raw string) option.ProxyOverride {
	t.Helper()
	po, err := option.ParseProxyOverride(raw)
	if err != nil {
		t.Fatalf("ParseProxyOverride(%q): %v", raw, err)
	}
	return po
}

func TestTransportPoolBoundedEvictionAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	srv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.URL.Path == "/notfound" {
			w.WriteHeader(nethttp.StatusNotFound)
			return
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", "2")
		w.WriteHeader(nethttp.StatusOK)
		if r.Method != nethttp.MethodHead {
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer srv.Close()

	f := mustNewFetcher(t, hosthttp.Config{
		DefaultConnectTimeout: 200 * time.Millisecond,
		DefaultRequestTimeout: 200 * time.Millisecond,
	})

	for i := 1; i <= 36; i++ {
		opts := ports.FetchOptions{
			ConnectTimeout: algebraic.FromStdDuration(time.Duration(200+i) * time.Millisecond),
		}
		if _, err := f.Probe(context.Background(), []string{srv.URL + "/ok"}, opts); err != nil {
			t.Fatalf("Probe(scoped %d): %v", i, err)
		}
	}

	hostPort := strings.TrimPrefix(srv.URL, "http://")
	secretURL := "http://alice:hunter2@" + hostPort + "/notfound?passkey=ptsecret99&token=jwt42"
	_, err := f.Probe(context.Background(), []string{secretURL}, ports.FetchOptions{})
	if !errors.Is(err, ports.ErrFatalRemote) {
		t.Fatalf("Probe(404) err = %v, want ErrFatalRemote", err)
	}
	if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), "ptsecret99") || strings.Contains(err.Error(), "jwt42") {
		t.Fatalf("HTTP error leaked URL secrets: %q", err.Error())
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	deadURL := "http://bob:dialsecret@" + closedAddr + "/dl?sig=mysig123"
	rc, err := f.FetchRange(context.Background(), deadURL, 0, 1024, ports.FetchOptions{
		ConnectTimeout: algebraic.FromStdDuration(200 * time.Millisecond),
	})
	closeIfNonNil(rc)
	if !errors.Is(err, ports.ErrTransientRemote) {
		t.Fatalf("FetchRange(refused) err = %v, want ErrTransientRemote", err)
	}
	if strings.Contains(err.Error(), "dialsecret") || strings.Contains(err.Error(), "mysig123") {
		t.Fatalf("transport error leaked URL secrets: %q", err.Error())
	}
}

func TestLoopback64ConnsParallelTransfer(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		conns     = 64
		chunkSize = 512 << 10
		totalSize = conns * chunkSize
	)
	payload := make([]byte, totalSize)
	for i := range payload {
		payload[i] = byte(i)
	}

	srv := newFastRangeServer(payload)
	defer srv.Close()

	f := mustNewFetcher(t, hosthttp.Config{
		MaxConnsPerHost:     128,
		MaxIdleConnsPerHost: 128,
		MaxIdleConns:        256,
	})

	if err := fetchParallel64(context.Background(), f, srv.URL+"/blob", conns, chunkSize); err != nil {
		t.Fatalf("warmup fetchParallel64: %v", err)
	}

	const rounds = 4
	start := time.Now()
	for range rounds {
		if err := fetchParallel64(context.Background(), f, srv.URL+"/blob", conns, chunkSize); err != nil {
			t.Fatalf("fetchParallel64: %v", err)
		}
	}
	elapsed := time.Since(start)
	totalBytes := float64(rounds * totalSize)
	mbps := (totalBytes / (1024 * 1024)) / elapsed.Seconds()
	t.Logf("loopback 64-conn throughput: %.1f MiB/s (%d MiB in %v)", mbps, (rounds*totalSize)/(1024*1024), elapsed)
}

func BenchmarkHTTPFetcherLoopback64Conns(b *testing.B) {
	const (
		conns     = 64
		chunkSize = 512 << 10
		totalSize = conns * chunkSize
	)
	payload := make([]byte, totalSize)
	for i := range payload {
		payload[i] = byte(i)
	}

	srv := newFastRangeServer(payload)
	defer srv.Close()

	f, err := hosthttp.NewFetcher(hosthttp.Config{
		MaxConnsPerHost:     128,
		MaxIdleConnsPerHost: 128,
		MaxIdleConns:        256,
	})
	if err != nil {
		b.Fatalf("NewFetcher: %v", err)
	}
	defer func() { _ = f.Close() }()

	if err := fetchParallel64(context.Background(), f, srv.URL+"/blob", conns, chunkSize); err != nil {
		b.Fatalf("warmup: %v", err)
	}

	b.SetBytes(totalSize)
	b.ResetTimer()
	for range b.N {
		if err := fetchParallel64(context.Background(), f, srv.URL+"/blob", conns, chunkSize); err != nil {
			b.Fatalf("fetchParallel64: %v", err)
		}
	}
	b.StopTimer()
}

func mustNewFetcher(t *testing.T, cfg hosthttp.Config) *hosthttp.Fetcher {
	t.Helper()
	f, err := hosthttp.NewFetcher(cfg)
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func closeIfNonNil(rc io.ReadCloser) {
	if rc != nil {
		_ = rc.Close()
	}
}

func newFastRangeServer(payload []byte) *httptest.Server {
	totalStr := strconv.Itoa(len(payload))
	return httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		rng := r.Header.Get("Range")
		if rest, ok := strings.CutPrefix(rng, "bytes="); ok {
			startStr, endStr, hasDash := strings.Cut(rest, "-")
			if hasDash {
				start, err1 := strconv.Atoi(startStr)
				end, err2 := strconv.Atoi(endStr)
				if err1 == nil && err2 == nil && start >= 0 && end >= start && end < len(payload) {
					slice := payload[start : end+1]
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", start, end, totalStr))
					w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
					w.WriteHeader(nethttp.StatusPartialContent)
					_, _ = w.Write(slice)
					return
				}
			}
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", totalStr)
		w.WriteHeader(nethttp.StatusOK)
		_, _ = w.Write(payload)
	}))
}

func fetchParallel64(ctx context.Context, f *hosthttp.Fetcher, uri string, conns int, chunkSize int64) error {
	return conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		for i := range conns {
			start := int64(i) * chunkSize
			end := start + chunkSize
			if err := n.Go(func(workerCtx context.Context) error {
				rc, err := f.FetchRange(workerCtx, uri, start, end, ports.FetchOptions{})
				if err != nil {
					return err
				}
				buf := make([]byte, 64<<10)
				_, copyErr := io.CopyBuffer(io.Discard, rc, buf)
				closeErr := rc.Close()
				if copyErr != nil {
					return copyErr
				}
				return closeErr
			}); err != nil {
				return err
			}
		}
		return nil
	})
}
