package http_test

import (
	"bytes"
	nethttp "net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/ports/tck"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
)

func TestTCKRangeFetcherLoopback(t *testing.T) {
	tck.RunRangeFetcherSuite(t, tck.RangeFetcherFactory{
		NewCase: newLoopbackTCKCase,
	})
}

func newLoopbackTCKCase(t *testing.T) tck.RangeFetcherCase {
	t.Helper()

	const (
		etag              = `"tck-http-etag-v1"`
		suggestedFileName = "测试下载.bin"
		contentDisp       = `attachment; filename="fallback.bin"; filename*=UTF-8''%E6%B5%8B%E8%AF%95%E4%B8%8B%E8%BD%BD.bin`
	)
	modTime := time.Date(2025, time.October, 21, 7, 28, 0, 0, time.UTC)
	lastMod := modTime.Format(nethttp.TimeFormat)
	payload := tck.DeterministicPayload(42, 64*1024)
	stopSlow := make(chan struct{})

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/valid", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Disposition", contentDisp)
		w.Header().Set("Content-Type", "application/octet-stream")
		nethttp.ServeContent(w, r, "fallback.bin", modTime, bytes.NewReader(payload))
	})
	mux.HandleFunc("/not-found", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		nethttp.Error(w, "missing resource", nethttp.StatusNotFound)
	})
	mux.HandleFunc("/expired", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		nethttp.Error(w, "link expired", nethttp.StatusForbidden)
	})
	mux.HandleFunc("/transient", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		w.Header().Set("Retry-After", "5")
		nethttp.Error(w, "rate limited", nethttp.StatusTooManyRequests)
	})
	mux.HandleFunc("/no-range", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		w.Header().Set("Accept-Ranges", "none")
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(nethttp.StatusOK)
		if r.Method != nethttp.MethodHead {
			_, _ = w.Write(payload)
		}
	})
	mux.HandleFunc("/slow", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(nethttp.StatusOK)
		_, _ = w.Write(payload[:128])
		if fl, ok := w.(nethttp.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-stopSlow:
		}
	})

	srv := httptest.NewServer(mux)
	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		srv.Close()
		t.Fatalf("NewFetcher: %v", err)
	}
	t.Cleanup(func() {
		close(stopSlow)
		_ = fetcher.Close()
		srv.Close()
	})

	return tck.RangeFetcherCase{
		Fetcher:           fetcher,
		Payload:           payload,
		ValidURI:          srv.URL + "/valid",
		ETag:              etag,
		LastModified:      lastMod,
		SuggestedFileName: suggestedFileName,
		NotFoundURI:       srv.URL + "/not-found",
		ExpiredURI:        srv.URL + "/expired",
		TransientURI:      srv.URL + "/transient",
		NoRangeURI:        srv.URL + "/no-range",
		SlowURI:           srv.URL + "/slow",
	}
}
