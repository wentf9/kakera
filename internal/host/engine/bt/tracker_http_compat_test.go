package bt

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/tracker"
	trHttp "github.com/anacrolix/torrent/tracker/http"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

func TestNormalizeHTTPTrackerResponse_EmptyPeersAndPeers6(t *testing.T) {
	cases := []struct {
		name           string
		raw            []byte
		wantInterval   int32
		wantComplete   int32
		wantIncomplete int32
	}{
		{
			name:         "empty_peers_dict",
			raw:          []byte("d8:intervali1800e5:peersdee"),
			wantInterval: 1800,
		},
		{
			name:           "empty_peers6_list",
			raw:            []byte("d8:completei1e10:incompletei0e8:intervali600e5:peers0:6:peers6lee"),
			wantInterval:   600,
			wantComplete:   1,
			wantIncomplete: 0,
		},
		{
			name:           "empty_peers6_dict",
			raw:            []byte("d8:completei2e10:incompletei3e8:intervali900e5:peers0:6:peers6dee"),
			wantInterval:   900,
			wantComplete:   2,
			wantIncomplete: 3,
		},
		{
			name:           "both_nonstandard_with_trailing_bytes",
			raw:            []byte("d8:completei4e10:incompletei1e8:intervali1200e5:peersde6:peers6lee\n"),
			wantInterval:   1200,
			wantComplete:   4,
			wantIncomplete: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Pre-fix baseline: raw payload must fail native anacrolix HttpResponse decode.
			var rawResp trHttp.HttpResponse
			if err := bencode.Unmarshal(tc.raw, &rawResp); err == nil {
				t.Fatalf("expected raw payload %q to fail native decode", string(tc.raw))
			}

			norm := normalizeHTTPTrackerResponse(tc.raw)
			var decoded trHttp.HttpResponse
			if err := bencode.Unmarshal(norm, &decoded); err != nil {
				t.Fatalf("bencode.Unmarshal(normalized) error = %v (norm=%q)", err, string(norm))
			}
			if decoded.Interval != tc.wantInterval || decoded.Complete != tc.wantComplete || decoded.Incomplete != tc.wantIncomplete {
				t.Fatalf("decoded counts mismatch: got=%+v", decoded)
			}
			if len(decoded.Peers.List) != 0 || len(decoded.Peers6) != 0 || decoded.FailureReason != "" {
				t.Fatalf("unexpected peers/failure in decoded response: %+v", decoded)
			}
		})
	}
}

func TestNormalizeHTTPTrackerResponse_PreservesBinaryPeersAndFailClosed(t *testing.T) {
	var compact [12]byte
	copy(compact[0:4], net.IPv4(198, 51, 100, 10).To4())
	binary.BigEndian.PutUint16(compact[4:6], 51413)
	copy(compact[6:10], net.IPv4(203, 0, 113, 20).To4())
	binary.BigEndian.PutUint16(compact[10:12], 6881)

	var raw bytes.Buffer
	raw.WriteString("d8:completei5e10:incompletei2e8:intervali1800e5:peers12:")
	raw.Write(compact[:])
	raw.WriteString("6:peers6lee")

	norm := normalizeHTTPTrackerResponse(raw.Bytes())
	var decoded trHttp.HttpResponse
	if err := bencode.Unmarshal(norm, &decoded); err != nil {
		t.Fatalf("bencode.Unmarshal(normalized) error = %v", err)
	}
	if decoded.Complete != 5 || decoded.Incomplete != 2 || len(decoded.Peers.List) != 2 || len(decoded.Peers6) != 0 {
		t.Fatalf("unexpected decoded peers: %+v", decoded)
	}
	if !decoded.Peers.List[0].IP.Equal(net.IPv4(198, 51, 100, 10)) || decoded.Peers.List[0].Port != 51413 {
		t.Fatalf("peer[0] = %+v, want 198.51.100.10:51413", decoded.Peers.List[0])
	}
	if !decoded.Peers.List[1].IP.Equal(net.IPv4(203, 0, 113, 20)) || decoded.Peers.List[1].Port != 6881 {
		t.Fatalf("peer[1] = %+v, want 203.0.113.20:6881", decoded.Peers.List[1])
	}

	untouched := [][]byte{
		[]byte("d8:intervali1800e5:peers0:e"),
		[]byte("d8:intervali1800e5:peerslee"),
		[]byte("d8:intervali1800e5:peersd1:ai1eee"),
		[]byte("d8:intervali1800e5:peers0:6:peers6li1eee"),
		[]byte("<html>403 Forbidden</html>"),
		[]byte("d8:intervali1800"),
		nil,
	}
	for _, in := range untouched {
		if got := normalizeHTTPTrackerResponse(in); !bytes.Equal(got, in) {
			t.Errorf("normalizeHTTPTrackerResponse(%q) = %q, want untouched", string(in), string(got))
		}
	}
}

func newStaticBodyTrackerServer(t *testing.T, body []byte, regularHits, stoppedHits *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("event") == "stopped" {
			stoppedHits.Add(1)
		} else {
			regularHits.Add(1)
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(body)
	}))
}

func newEOFTrackerServer(t *testing.T, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		hj, ok := w.(http.Hijacker)
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
}

func assertTrackerCompatLiveResults(t *testing.T, list []ports.TrackerInfo, nyaaURL, peers6URL, eofURL string) {
	t.Helper()
	for _, item := range list {
		switch {
		case strings.HasPrefix(item.URL, nyaaURL):
			if !item.AnnounceSuccess || item.Message != "" || item.NumPeers != 0 {
				t.Errorf("nyaa tracker unexpected state: %+v", item)
			}
		case strings.HasPrefix(item.URL, peers6URL):
			if !item.AnnounceSuccess || item.Message != "" || item.NumSeeds != 3 || item.NumLeeches != 1 {
				t.Errorf("peers6 tracker unexpected state: %+v", item)
			}
		case strings.HasPrefix(item.URL, eofURL):
			if strings.Contains(item.Message, trackerCompatHostSuffix) || strings.Contains(item.Message, "error modifying HTTP request") {
				t.Errorf("EOF error leaked internal compat wrapper: %q", item.Message)
			}
			if strings.Contains(item.Message, "topsecret999") {
				t.Errorf("EOF error leaked passkey: %q", item.Message)
			}
			if !strings.Contains(item.Message, eofURL) || !strings.Contains(item.Message, "EOF") {
				t.Errorf("EOF error missing real tracker URL or EOF cause: %q", item.Message)
			}
		}
	}
}

func TestTrackerHTTPCompat_LiveAnnounceNonStandardBencodeAndErrorPreservation(t *testing.T) {
	defer verifyNoLeaks(t)

	var nyaaHits, peers6Hits, eofHits, stoppedHits atomic.Int32
	nyaaSrv := newStaticBodyTrackerServer(t, []byte("d8:intervali1800e5:peersdee"), &nyaaHits, &stoppedHits)
	defer nyaaSrv.Close()
	peers6Srv := newStaticBodyTrackerServer(t, []byte("d8:completei3e10:incompletei1e8:intervali600e5:peers0:6:peers6lee"), &peers6Hits, &stoppedHits)
	defer peers6Srv.Close()
	eofSrv := newEOFTrackerServer(t, &eofHits)
	defer eofSrv.Close()

	sfs := osfs.NewScopedFS()
	seedDir, err := pathalg.ParseLocalDirFor(t.TempDir(), sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	built := buildTestTorrent(t, sfs, seedDir, "compat.bin", []seedFileSpec{{data: bytes.Repeat([]byte("a"), 4096)}}, 16384, nyaaSrv.URL+"/announce", false)

	eng, err := NewEngine(newLoopbackEngineConfig(sfs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	sess, _ := startTestBTSession(t, eng, sfs, built)
	waitTrackerMatch(t, sess, 5*time.Second, func(items []ports.TrackerInfo) bool {
		return len(items) == 1 && items[0].Status == ports.TrackerStatusWorking
	})
	sess.applySubscribedTrackers([]string{
		peers6Srv.URL + "/announce",
		eofSrv.URL + "/announce?passkey=topsecret999",
	})

	list := waitTrackerMatch(t, sess, 5*time.Second, func(items []ports.TrackerInfo) bool {
		return hasCompatTrackerStates(items, nyaaSrv.URL, peers6Srv.URL, eofSrv.URL)
	})
	assertTrackerCompatLiveResults(t, list, nyaaSrv.URL, peers6Srv.URL, eofSrv.URL)

	if err := sess.Pause(context.Background()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if nyaaHits.Load() < 1 || peers6Hits.Load() < 1 || eofHits.Load() < 1 || stoppedHits.Load() < 2 {
		t.Fatalf("unexpected hit counts: nyaa=%d peers6=%d eof=%d stopped=%d", nyaaHits.Load(), peers6Hits.Load(), eofHits.Load(), stoppedHits.Load())
	}
}

func hasCompatTrackerStates(items []ports.TrackerInfo, nyaaURL, peers6URL, eofURL string) bool {
	if len(items) < 3 {
		return false
	}
	var gotNyaa, gotPeers6, gotEOF bool
	for _, item := range items {
		switch {
		case strings.HasPrefix(item.URL, nyaaURL):
			gotNyaa = item.Status == ports.TrackerStatusWorking
		case strings.HasPrefix(item.URL, peers6URL):
			gotPeers6 = item.Status == ports.TrackerStatusWorking
		case strings.HasPrefix(item.URL, eofURL):
			gotEOF = item.Status == ports.TrackerStatusNotWorking && item.Message != ""
		}
	}
	return gotNyaa && gotPeers6 && gotEOF
}

func TestTrackerHTTPCompat_TLSNonStandardAndCanceledContextCleanup(t *testing.T) {
	defer verifyNoLeaks(t)

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("d8:completei7e10:incompletei2e8:intervali600e5:peers0:6:peers6lee"))
	}))
	defer tlsSrv.Close()

	bridge := newTrackerHTTPCompatBridge(true)
	defer bridge.Close()

	parsed, err := url.Parse(tlsSrv.URL + "/announce")
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	tc, err := tracker.NewClient(parsed.String(), tracker.NewClientOpts{
		Http: trHttp.NewClientOpts{
			Proxy:              bridge.Proxy,
			DialContext:        bridge.DialContext,
			ServerName:         parsed.Hostname(),
			InsecureSkipVerify: true,
		},
	})
	if err != nil {
		t.Fatalf("tracker.NewClient: %v", err)
	}
	defer func() { _ = tc.Close() }()

	resp, err := tc.Announce(context.Background(), tracker.AnnounceRequest{Port: 26881}, tracker.AnnounceOpt{
		HttpRequestDirector: bridge.DirectRequest,
	})
	if err != nil {
		t.Fatalf("HTTPS non-standard Announce failed: %v", err)
	}
	if resp.Interval != 600 || resp.Seeders != 7 || resp.Leechers != 2 || len(resp.Peers) != 0 {
		t.Fatalf("unexpected HTTPS AnnounceResponse: %+v", resp)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = tc.Announce(canceledCtx, tracker.AnnounceRequest{Port: 26881}, tracker.AnnounceOpt{
		HttpRequestDirector: bridge.DirectRequest,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Announce err = %v, want context.Canceled", err)
	}

	bridge.mu.Lock()
	remaining := len(bridge.pending)
	bridge.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("bridge leaked pending state: pending=%d", remaining)
	}
}

type cancelAfterErrCheckContext struct {
	context.Context
	cancel    context.CancelFunc
	arm       atomic.Bool
	triggered atomic.Bool
}

func (c *cancelAfterErrCheckContext) Err() error {
	err := c.Context.Err()
	if err == nil && c.arm.Load() && c.triggered.CompareAndSwap(false, true) {
		c.cancel()
	}
	return err
}

type onCloseReadCloser struct {
	io.Reader
	onClose func()
}

func (r *onCloseReadCloser) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	return nil
}

func TestTrackerHTTPCompat_CancelBeforeStashDoesNotLeakPending(t *testing.T) {
	defer verifyNoLeaks(t)

	const origURL = "http://tracker.example/announce?info_hash=abc"

	t.Run("direct_request_cancel_between_precheck_and_stash", func(t *testing.T) {
		assertDirectRequestCancelBeforeStash(t, origURL)
	})
	t.Run("stash_error_cancel_between_precheck_and_stash", func(t *testing.T) {
		assertStashErrorCancelBeforeStash(t, origURL)
	})
	t.Run("direct_request_cancel_right_after_upstream_read", func(t *testing.T) {
		assertDirectRequestCancelAfterRead(t, origURL)
	})
	t.Run("stash_direct_canceled_and_closed_fail_closed", func(t *testing.T) {
		assertTrackerCompatStashFailClosed(t, origURL)
	})
	t.Run("concurrent_direct_request_cancel_and_close_race", func(t *testing.T) {
		assertTrackerCompatConcurrentRace(t, origURL)
	})
}

func assertDirectRequestCancelBeforeStash(t *testing.T, origURL string) {
	t.Helper()
	bridge := newTrackerHTTPCompatBridge(false)
	defer bridge.Close()

	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	raceCtx := &cancelAfterErrCheckContext{Context: baseCtx, cancel: cancel}

	bridge.client.Transport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     make(http.Header),
			Body: &onCloseReadCloser{
				Reader: bytes.NewReader([]byte("d8:intervali1800e5:peersdee")),
				onClose: func() {
					raceCtx.arm.Store(true)
				},
			},
		}, nil
	})

	req, err := http.NewRequestWithContext(raceCtx, http.MethodGet, origURL, nil)
	if err != nil {
		t.Fatalf("http.NewRequestWithContext: %v", err)
	}
	if err := bridge.DirectRequest(req); err != nil {
		t.Fatalf("DirectRequest: %v", err)
	}
	if !raceCtx.triggered.Load() {
		t.Fatal("test setup error: cancelAfterErrCheckContext did not trigger")
	}
	if req.URL.String() != origURL {
		t.Fatalf("DirectRequest rewrote URL on canceled ctx: got %q, want %q", req.URL.String(), origURL)
	}
	if got := req.Header.Get(trackerCompatErrIDHeader); got != trackerCompatErrIDCtxMarker {
		t.Fatalf("err marker header = %q, want %q", got, trackerCompatErrIDCtxMarker)
	}
	assertBridgePendingCount(t, bridge, 0, "cancel before stash")
	if _, err := bridge.Proxy(req); !errors.Is(err, context.Canceled) {
		t.Fatalf("Proxy err = %v, want context.Canceled", err)
	}
}

func assertStashErrorCancelBeforeStash(t *testing.T, origURL string) {
	t.Helper()
	bridge := newTrackerHTTPCompatBridge(false)
	defer bridge.Close()

	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	raceCtx := &cancelAfterErrCheckContext{Context: baseCtx, cancel: cancel}

	bridge.client.Transport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		raceCtx.arm.Store(true)
		return nil, io.EOF
	})

	req, err := http.NewRequestWithContext(raceCtx, http.MethodGet, origURL, nil)
	if err != nil {
		t.Fatalf("http.NewRequestWithContext: %v", err)
	}
	if err := bridge.DirectRequest(req); err != nil {
		t.Fatalf("DirectRequest: %v", err)
	}
	if !raceCtx.triggered.Load() {
		t.Fatal("test setup error: cancelAfterErrCheckContext did not trigger in stashError")
	}
	if req.URL.String() != origURL {
		t.Fatalf("DirectRequest rewrote URL on stashError cancel: got %q, want %q", req.URL.String(), origURL)
	}
	if got := req.Header.Get(trackerCompatErrIDHeader); got != trackerCompatErrIDCtxMarker {
		t.Fatalf("err marker header = %q, want %q", got, trackerCompatErrIDCtxMarker)
	}
	assertBridgePendingCount(t, bridge, 0, "stashError cancel before stash")
}

func assertDirectRequestCancelAfterRead(t *testing.T, origURL string) {
	t.Helper()
	bridge := newTrackerHTTPCompatBridge(false)
	defer bridge.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	bridge.client.Transport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     make(http.Header),
			Body: &onCloseReadCloser{
				Reader:  bytes.NewReader([]byte("d8:intervali1800e5:peersdee")),
				onClose: cancel,
			},
		}, nil
	})

	tc, err := tracker.NewClient(origURL, tracker.NewClientOpts{
		Http: trHttp.NewClientOpts{
			Proxy:       bridge.Proxy,
			DialContext: bridge.DialContext,
		},
	})
	if err != nil {
		t.Fatalf("tracker.NewClient: %v", err)
	}
	defer func() { _ = tc.Close() }()

	_, err = tc.Announce(ctx, tracker.AnnounceRequest{Port: 26881}, tracker.AnnounceOpt{
		HttpRequestDirector: bridge.DirectRequest,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Announce err = %v, want context.Canceled", err)
	}
	if strings.Contains(err.Error(), trackerCompatHostSuffix) {
		t.Fatalf("Announce error leaked synthetic compat host: %v", err)
	}
	assertBridgePendingCount(t, bridge, 0, "after upstream read cancel")
}

func assertTrackerCompatStashFailClosed(t *testing.T, origURL string) {
	t.Helper()
	bridge := newTrackerHTTPCompatBridge(false)
	var upstreamHits atomic.Int32
	bridge.client.Transport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		upstreamHits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader([]byte("d8:intervali600e5:peers0:e"))),
		}, nil
	})

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if id, err := bridge.stash(canceledCtx, pendingTrackerOutcome{raw: []byte("HTTP/1.1 200 OK\r\n\r\n")}); !errors.Is(err, context.Canceled) || id != 0 {
		t.Fatalf("stash(canceled) = (%d, %v), want (0, context.Canceled)", id, err)
	}
	assertBridgePendingCount(t, bridge, 0, "after canceled stash")

	bridge.Close()
	if id, err := bridge.stash(context.Background(), pendingTrackerOutcome{raw: []byte("HTTP/1.1 200 OK\r\n\r\n")}); !errors.Is(err, errTrackerCompatStaleRequest) || id != 0 {
		t.Fatalf("stash(closed) = (%d, %v), want (0, errTrackerCompatStaleRequest)", id, err)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, origURL, nil)
	if err != nil {
		t.Fatalf("http.NewRequestWithContext: %v", err)
	}
	if err := bridge.DirectRequest(req); err != nil {
		t.Fatalf("DirectRequest(closed): %v", err)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("closed bridge dialed upstream %d times, want 0", upstreamHits.Load())
	}
	if req.URL.String() != origURL {
		t.Fatalf("closed bridge rewrote URL to %q, want %q", req.URL.String(), origURL)
	}
	if got := req.Header.Get(trackerCompatErrIDHeader); got != trackerCompatErrIDCtxMarker {
		t.Fatalf("closed bridge err marker = %q, want %q", got, trackerCompatErrIDCtxMarker)
	}
	if _, err := bridge.Proxy(req); !errors.Is(err, context.Canceled) {
		t.Fatalf("closed bridge Proxy err = %v, want context.Canceled", err)
	}
	assertBridgePendingCount(t, bridge, 0, "after closed bridge DirectRequest")
}

func assertTrackerCompatConcurrentRace(t *testing.T, origURL string) {
	t.Helper()
	bridge := newTrackerHTTPCompatBridge(false)
	bridge.client.Transport = roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     make(http.Header),
			Body:       io.NopCloser(bytes.NewReader([]byte("d8:intervali600e5:peersdee"))),
		}, nil
	})

	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for i := range 24 {
			idx := i
			ctx, cancel := context.WithCancel(context.Background())
			if idx%2 == 0 {
				if err := n.Go(func(context.Context) error {
					cancel()
					return nil
				}); err != nil {
					cancel()
					return err
				}
			}
			if err := n.Go(func(context.Context) error {
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, origURL, nil)
				if err != nil {
					return err
				}
				_ = bridge.DirectRequest(req)
				if idx%3 == 0 {
					_, _ = bridge.Proxy(req)
				}
				if idx == 12 {
					bridge.Close()
				}
				return nil
			}); err != nil {
				cancel()
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("conc.RunWait: %v", err)
	}
	bridge.Close()
	assertBridgePendingCount(t, bridge, 0, "after concurrent cancel+close")
}

func assertBridgePendingCount(t *testing.T, bridge *trackerHTTPCompatBridge, want int, label string) {
	t.Helper()
	bridge.mu.Lock()
	got := len(bridge.pending)
	bridge.mu.Unlock()
	if got != want {
		t.Fatalf("%s: bridge pending = %d, want %d", label, got, want)
	}
}

func initEngineCompatBridgesWithPending(t *testing.T, eng *Engine) (pubCompat, privCompat *trackerHTTPCompatBridge, cancel context.CancelFunc) {
	t.Helper()
	if _, _, err := eng.getPublicClient(); err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	if _, _, err := eng.getPrivateClient(); err != nil {
		t.Fatalf("getPrivateClient: %v", err)
	}
	eng.mu.Lock()
	pubCompat = eng.publicTrackerCompat
	privCompat = eng.privateTrackerCompat
	eng.mu.Unlock()
	if pubCompat == nil || privCompat == nil {
		t.Fatalf("expected non-nil compat bridges on Engine (pub=%v priv=%v)", pubCompat != nil, privCompat != nil)
	}

	ctx, cancel := context.WithCancel(context.Background())
	if _, err := pubCompat.stash(ctx, pendingTrackerOutcome{raw: []byte("HTTP/1.1 200 OK\r\n\r\n")}); err != nil {
		cancel()
		t.Fatalf("failed to stash pending entry on pubCompat: %v", err)
	}
	if _, err := privCompat.stash(ctx, pendingTrackerOutcome{raw: []byte("HTTP/1.1 200 OK\r\n\r\n")}); err != nil {
		cancel()
		t.Fatalf("failed to stash pending entry on privCompat: %v", err)
	}
	assertBridgePendingCount(t, pubCompat, 1, "pubCompat seeded")
	assertBridgePendingCount(t, privCompat, 1, "privCompat seeded")
	return pubCompat, privCompat, cancel
}

func assertCompatBridgesClosedAndCleared(t *testing.T, eng *Engine, pubCompat, privCompat *trackerHTTPCompatBridge, label string) {
	t.Helper()
	eng.mu.Lock()
	gotPub := eng.publicTrackerCompat
	gotPriv := eng.privateTrackerCompat
	eng.mu.Unlock()
	if gotPub != nil || gotPriv != nil {
		t.Fatalf("%s: Engine still holds compat bridge refs (pub=%v priv=%v)", label, gotPub != nil, gotPriv != nil)
	}
	if !pubCompat.isClosed() || !privCompat.isClosed() {
		t.Fatalf("%s: compat bridges not closed (pubClosed=%v privClosed=%v)", label, pubCompat.isClosed(), privCompat.isClosed())
	}
	assertBridgePendingCount(t, pubCompat, 0, label+" pubCompat")
	assertBridgePendingCount(t, privCompat, 0, label+" privCompat")
}

func TestTrackerHTTPCompat_EngineLifecycleClosesAndDrainsBridges(t *testing.T) {
	defer verifyNoLeaks(t)
	fs := osfs.NewScopedFS()

	t.Run("engine_close_drains_and_closes_bridges", func(t *testing.T) {
		assertEngineCloseClosesCompatBridges(t, fs, false)
	})
	t.Run("engine_close_context_drains_and_closes_bridges", func(t *testing.T) {
		assertEngineCloseClosesCompatBridges(t, fs, true)
	})
	t.Run("retire_if_idle_drains_and_closes_bridges_and_rebuilds", func(t *testing.T) {
		assertRetireIfIdleClosesCompatBridges(t, fs)
	})
	t.Run("idle_update_config_and_register_promotion_close_bridges", func(t *testing.T) {
		assertReloadAndPromotionCloseCompatBridges(t, fs)
	})
	t.Run("client_init_error_rollback_leaves_no_bridge_and_unlocks", func(t *testing.T) {
		assertClientInitRollbackCleansCompatBridges(t, fs)
	})
}

func assertEngineCloseClosesCompatBridges(t *testing.T, fs *osfs.ScopedFS, useContext bool) {
	t.Helper()
	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	pubCompat, privCompat, cancel := initEngineCompatBridgesWithPending(t, eng)
	defer cancel()

	if useContext {
		if err := eng.CloseContext(context.Background()); err != nil {
			t.Fatalf("CloseContext: %v", err)
		}
		assertCompatBridgesClosedAndCleared(t, eng, pubCompat, privCompat, "CloseContext")
		return
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertCompatBridgesClosedAndCleared(t, eng, pubCompat, privCompat, "Close")
}

func assertRetireIfIdleClosesCompatBridges(t *testing.T, fs *osfs.ScopedFS) {
	t.Helper()
	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	pubCompat, privCompat, cancel := initEngineCompatBridgesWithPending(t, eng)
	defer cancel()

	next := defaultLoopbackRuntimeConfig()
	next.UserAgent = "CompatRetiredUA/1"
	queueDeferredClientConfig(t, eng, next)

	if !eng.RetireIfIdle() {
		t.Fatal("RetireIfIdle = false, want true")
	}
	assertCompatBridgesClosedAndCleared(t, eng, pubCompat, privCompat, "RetireIfIdle")

	newPubCompat, newPrivCompat, cancel2 := initEngineCompatBridgesWithPending(t, eng)
	defer cancel2()
	if newPubCompat == pubCompat || newPrivCompat == privCompat {
		t.Fatal("expected fresh compat bridges after RetireIfIdle rebuild")
	}
	if newPubCompat.isClosed() || newPrivCompat.isClosed() {
		t.Fatal("rebuilt compat bridges unexpectedly closed")
	}
}

func assertReloadAndPromotionCloseCompatBridges(t *testing.T, fs *osfs.ScopedFS) {
	t.Helper()
	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	pubCompat1, privCompat1, cancel1 := initEngineCompatBridgesWithPending(t, eng)
	defer cancel1()

	next := defaultLoopbackRuntimeConfig()
	next.UserAgent = "CompatIdleReload/1"
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: next}); err != nil {
		t.Fatalf("UpdateConfig(idle): %v", err)
	}
	assertCompatBridgesClosedAndCleared(t, eng, pubCompat1, privCompat1, "UpdateConfig(idle)")

	pubCompat2, privCompat2, cancel2 := initEngineCompatBridgesWithPending(t, eng)
	defer cancel2()

	next.UserAgent = "CompatPromoteOnRegister/2"
	queueDeferredClientConfig(t, eng, next)

	s := &Session{}
	if err := eng.registerSession(context.Background(), s); err != nil {
		t.Fatalf("registerSession: %v", err)
	}
	eng.unregisterSession(s)
	assertCompatBridgesClosedAndCleared(t, eng, pubCompat2, privCompat2, "registerSession promotion")
}

func assertClientInitRollbackCleansCompatBridges(t *testing.T, fs *osfs.ScopedFS) {
	t.Helper()
	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.ListenHost = "[::1"
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, _, err := eng.getPublicClient(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("getPublicClient(bad ListenHost) err = %v, want ErrInvalidConfig", err)
	}
	assertLocksFree(t, eng, "after getPublicClient error")

	if _, _, err := eng.getPrivateClient(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("getPrivateClient(bad ListenHost) err = %v, want ErrInvalidConfig", err)
	}
	assertLocksFree(t, eng, "after getPrivateClient error")

	eng.mu.Lock()
	leaked := eng.publicClient != nil || eng.privateClient != nil || eng.publicTrackerCompat != nil || eng.privateTrackerCompat != nil
	eng.mu.Unlock()
	if leaked {
		t.Fatal("client init error rollback left non-nil client or compat bridge on Engine")
	}
}
