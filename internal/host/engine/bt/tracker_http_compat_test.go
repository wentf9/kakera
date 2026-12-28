package bt

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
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
