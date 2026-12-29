package bt

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/tracker"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

type controllableTracker struct {
	srv         *httptest.Server
	peerLn      []net.Listener
	peerNursery *conc.Nursery
	mu          sync.Mutex
	interval    int32
	complete    int32
	incomp      int32
	peers       []byte
	failMsg     string
	hits        int
	hitCh       chan int
}

func newControllableTracker(t *testing.T) *controllableTracker {
	t.Helper()
	// Bind two ephemeral accept-and-close listeners on 127.0.0.1 instead of
	// hardcoding 127.0.0.2/127.0.0.3: macOS lo0 only configures 127.0.0.1 by
	// default (causing TCP connects to hang until dial timeout) and Windows
	// delays SYN retries on closed ports, both of which leave torrent dialPool
	// goroutines alive past Client.Close().
	peerNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	ct := &controllableTracker{
		peerNursery: peerNursery,
		interval:    1800,
		complete:    7,
		incomp:      3,
		hitCh:       make(chan int, 32),
	}
	var compact [12]byte
	for i := range 2 {
		ln, lErr := (&net.ListenConfig{}).Listen(context.Background(), "tcp4", "127.0.0.1:0")
		if lErr != nil {
			ct.Close()
			t.Fatalf("listen peer stub %d: %v", i, lErr)
		}
		tcpAddr, ok := ln.Addr().(*net.TCPAddr)
		if !ok || tcpAddr.Port <= 0 || tcpAddr.Port > 65535 {
			_ = ln.Close()
			ct.Close()
			t.Fatalf("unexpected peer stub addr %v", ln.Addr())
		}
		ct.peerLn = append(ct.peerLn, ln)
		off := i * 6
		copy(compact[off:off+4], net.IPv4(127, 0, 0, 1).To4())
		binary.BigEndian.PutUint16(compact[off+4:off+6], uint16(tcpAddr.Port))
		if gErr := ct.peerNursery.Go(func(context.Context) error {
			for {
				conn, aErr := ln.Accept()
				if aErr != nil {
					return nil
				}
				_ = conn.Close()
			}
		}); gErr != nil {
			ct.Close()
			t.Fatalf("spawn peer stub %d: %v", i, gErr)
		}
	}
	ct.peers = compact[:]
	ct.srv = httptest.NewServer(http.HandlerFunc(ct.serve))
	return ct
}

func (ct *controllableTracker) Close() {
	if ct == nil {
		return
	}
	for _, ln := range ct.peerLn {
		_ = ln.Close()
	}
	if ct.peerNursery != nil {
		_ = ct.peerNursery.Close()
	}
	if ct.srv != nil {
		ct.srv.Close()
	}
}

func (ct *controllableTracker) setResponse(interval, complete, incomp int32, failMsg string) {
	ct.mu.Lock()
	ct.interval = interval
	ct.complete = complete
	ct.incomp = incomp
	ct.failMsg = failMsg
	ct.mu.Unlock()
}

func (ct *controllableTracker) serve(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("event") == "stopped" {
		w.WriteHeader(http.StatusOK)
		return
	}
	ct.mu.Lock()
	ct.hits++
	hit := ct.hits
	interval, complete, incomp := ct.interval, ct.complete, ct.incomp
	peers := append([]byte(nil), ct.peers...)
	failMsg := ct.failMsg
	ct.mu.Unlock()

	select {
	case ct.hitCh <- hit:
	default:
	}

	var resp map[string]any
	if failMsg != "" {
		resp = map[string]any{"failure reason": failMsg}
	} else {
		resp = map[string]any{
			"interval":   interval,
			"complete":   complete,
			"incomplete": incomp,
			"peers":      peers,
		}
	}
	var buf bytes.Buffer
	_ = bencode.NewEncoder(&buf).Encode(resp)
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write(buf.Bytes())
}

func (ct *controllableTracker) waitHits(t *testing.T, want int, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		ct.mu.Lock()
		got := ct.hits
		ct.mu.Unlock()
		if got >= want {
			return
		}
		select {
		case <-ct.hitCh:
		case <-timer.C:
			t.Fatalf("timed out waiting for %d tracker hits (got %d)", want, got)
		}
	}
}

func waitTrackerMatch(t *testing.T, sess *Session, timeout time.Duration, pred func([]ports.TrackerInfo) bool) []ports.TrackerInfo {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	tick := time.NewTicker(15 * time.Millisecond)
	defer tick.Stop()
	for {
		got := sess.Trackers()
		if pred(got) {
			return got
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("timed out waiting for tracker state; last=%+v", got)
		}
	}
}

func startTestBTSession(t *testing.T, eng *Engine, sfs ports.ScopedRootFS, built builtTestTorrent) (*Session, *recordingCallbacks) {
	t.Helper()
	dlDir, err := pathalg.ParseLocalDirFor(t.TempDir(), sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	ih, err := task.ParseInfoHash(built.infoHash.HexString())
	if err != nil {
		t.Fatalf("ParseInfoHash: %v", err)
	}
	tk := &task.Task{
		ID:        1,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateActive,
		Name:      built.info.Name,
		InfoHash:  algebraic.Some(ih),
		MetaBlob:  built.metaBlob,
		TargetDir: dlDir,
	}
	cb := newRecordingCallbacks(sfs, dlDir, dlDir, false)
	rawSess, err := eng.Start(context.Background(), tk, option.EffectiveTaskOptions{}, cb)
	if err != nil {
		t.Fatalf("eng.Start: %v", err)
	}
	sess, ok := rawSess.(*Session)
	if !ok {
		t.Fatalf("unexpected session type %T", rawSess)
	}
	cb.bindSession(sess)
	return sess, cb
}

func TestTrackerStatus_LiveAnnounceReannounceErrorAndEviction(t *testing.T) {
	defer verifyNoLeaks(t)

	sfs := osfs.NewScopedFS()
	ct := newControllableTracker(t)
	defer ct.Close()

	const pathPasskey = "0123456789abcdef0123456789abcdef"
	const queryPasskey = "querysecret456"
	rawTrackerURL := ct.srv.URL + "/" + pathPasskey + "/announce?passkey=" + queryPasskey

	seedDir, err := pathalg.ParseLocalDirFor(t.TempDir(), sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	built := buildTestTorrent(t, sfs, seedDir, "live.bin", []seedFileSpec{{data: bytes.Repeat([]byte("z"), 4096)}}, 16384, rawTrackerURL, false)

	var logBuf syncBuffer
	infoLogger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	eng, err := NewEngine(newLoopbackEngineConfig(sfs, infoLogger))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	sess, _ := startTestBTSession(t, eng, sfs, built)
	ct.waitHits(t, 1, 5*time.Second)

	working := waitTrackerMatch(t, sess, 5*time.Second, func(list []ports.TrackerInfo) bool {
		return len(list) == 1 && list[0].Status == ports.TrackerStatusWorking
	})
	assertWorkingTrackerStats(t, working[0], pathPasskey, queryPasskey, 2, 7, 3, 1800*time.Second)

	// Reannounce must trigger a second announce despite 1800s interval and update counts.
	ct.setResponse(1800, 11, 4, "")
	if err := sess.Reannounce(context.Background()); err != nil {
		t.Fatalf("Reannounce #1: %v", err)
	}
	ct.waitHits(t, 2, 5*time.Second)
	updated := waitTrackerMatch(t, sess, 5*time.Second, func(list []ports.TrackerInfo) bool {
		return len(list) == 1 && list[0].Status == ports.TrackerStatusWorking && list[0].NumSeeds == 11 && list[0].NumLeeches == 4
	})
	assertWorkingTrackerStats(t, updated[0], pathPasskey, queryPasskey, 2, 11, 4, 1800*time.Second)

	// Tracker failure reason with embedded secret must transition to NotWorking and redact secret.
	ct.setResponse(1800, 0, 0, "denied passkey=errsecret789")
	if err := sess.Reannounce(context.Background()); err != nil {
		t.Fatalf("Reannounce #2: %v", err)
	}
	ct.waitHits(t, 3, 5*time.Second)
	failed := waitTrackerMatch(t, sess, 5*time.Second, func(list []ports.TrackerInfo) bool {
		return len(list) == 1 && list[0].Status == ports.TrackerStatusNotWorking
	})
	if failed[0].AnnounceSuccess || failed[0].Message == "" || strings.Contains(failed[0].Message, "errsecret789") {
		t.Fatalf("unexpected failed tracker info: %+v", failed[0])
	}

	// Debug announce logs must not leak into Info-level downstream log buffer.
	if logOut := logBuf.String(); strings.Contains(logOut, "msg=announcing") || strings.Contains(logOut, queryPasskey) {
		t.Fatalf("downstream Info log leaked debug or passkey: %q", logOut)
	}

	// Closing session clears Trackers(), rejects Reannounce, and evicts infoHash from store.
	if err := sess.Pause(context.Background()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if got := sess.Trackers(); len(got) != 0 {
		t.Fatalf("closed session Trackers = %+v, want empty", got)
	}
	if err := sess.Reannounce(context.Background()); !errors.Is(err, ErrIllegalState) || !errors.Is(err, fsm.ErrIllegalTransition) {
		t.Fatalf("closed session Reannounce err = %v, want ErrIllegalState+fsm.ErrIllegalTransition", err)
	}
	ihHex := strings.ToLower(built.infoHash.HexString())
	if snap := eng.trackerStoreFor(nil, false).Snapshot(ihHex); len(snap) != 0 {
		t.Fatalf("expected evicted tracker store snapshot for %s, got %+v", ihHex, snap)
	}
}

func assertWorkingTrackerStats(
	t *testing.T,
	info ports.TrackerInfo,
	pathSecret, querySecret string,
	wantPeers, wantSeeds, wantLeeches int,
	wantInterval time.Duration,
) {
	t.Helper()
	if !info.AnnounceSuccess || info.NumPeers != wantPeers || info.NumSeeds != wantSeeds || info.NumLeeches != wantLeeches || info.NumDownloaded != -1 {
		t.Fatalf("unexpected working tracker stats: %+v", info)
	}
	if info.LastAnnounceAt.IsZero() || info.NextAnnounceAt.Sub(info.LastAnnounceAt) != wantInterval {
		t.Fatalf("unexpected announce timestamps: last=%v next=%v", info.LastAnnounceAt, info.NextAnnounceAt)
	}
	if strings.Contains(info.URL, pathSecret) || strings.Contains(info.URL, querySecret) {
		t.Fatalf("tracker URL leaked passkey: %q", info.URL)
	}
}

func TestTrackerStatus_PublicPrivateIsolation(t *testing.T) {
	defer verifyNoLeaks(t)

	sfs := osfs.NewScopedFS()
	pubTr := newControllableTracker(t)
	defer pubTr.Close()
	privTr := newControllableTracker(t)
	defer privTr.Close()
	privTr.setResponse(1200, 19, 2, "")

	seedDir, err := pathalg.ParseLocalDirFor(t.TempDir(), sfs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	pubBuilt := buildTestTorrent(t, sfs, seedDir, "pub.bin", []seedFileSpec{{data: []byte("public-data-1234")}}, 16384, pubTr.srv.URL+"/announce", false)
	privBuilt := buildTestTorrent(t, sfs, seedDir, "priv.bin", []seedFileSpec{{data: []byte("private-data-5678")}}, 16384, privTr.srv.URL+"/announce?passkey=ptsecret999", true)

	eng, err := NewEngine(newLoopbackEngineConfig(sfs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	pubSess, _ := startTestBTSession(t, eng, sfs, pubBuilt)
	privSess, _ := startTestBTSession(t, eng, sfs, privBuilt)
	pubTr.waitHits(t, 1, 5*time.Second)
	privTr.waitHits(t, 1, 5*time.Second)

	pubList := waitTrackerMatch(t, pubSess, 5*time.Second, func(list []ports.TrackerInfo) bool {
		return len(list) == 1 && list[0].Status == ports.TrackerStatusWorking
	})
	privList := waitTrackerMatch(t, privSess, 5*time.Second, func(list []ports.TrackerInfo) bool {
		return len(list) == 1 && list[0].Status == ports.TrackerStatusWorking && list[0].NumSeeds == 19
	})
	if len(pubList) != 1 || strings.Contains(privList[0].URL, "ptsecret999") {
		t.Fatalf("unexpected isolation/redaction result: pub=%+v priv=%+v", pubList, privList)
	}

	pubIH := strings.ToLower(pubBuilt.infoHash.HexString())
	privIH := strings.ToLower(privBuilt.infoHash.HexString())
	if len(eng.trackerStoreFor(nil, false).Snapshot(privIH)) != 0 {
		t.Fatalf("private infoHash %s leaked into public tracker store", privIH)
	}
	if len(eng.trackerStoreFor(nil, true).Snapshot(pubIH)) != 0 {
		t.Fatalf("public infoHash %s leaked into private tracker store", pubIH)
	}

	_ = pubSess.Pause(context.Background())
	_ = privSess.Pause(context.Background())
}

type fakeTrackerClock struct{ now time.Time }

func (c *fakeTrackerClock) Now() time.Time                             { return c.now }
func (c *fakeTrackerClock) Since(t time.Time) time.Duration            { return c.now.Sub(t) }
func (c *fakeTrackerClock) NewTimer(time.Duration) ports.Timer         { return nil }
func (c *fakeTrackerClock) Sleep(context.Context, time.Duration) error { return nil }

func TestTrackerStatus_ObserverUDPMergeAndFailClosed(t *testing.T) {
	defer verifyNoLeaks(t)

	clk := &fakeTrackerClock{now: time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)}
	store := &trackerStatusStore{clock: clk}
	var errBuf syncBuffer
	base := newRedactedLogger(slog.New(slog.NewTextHandler(&errBuf, &slog.HandlerOptions{Level: slog.LevelError})))
	obs := newTrackerObservingLogger(base, store)

	ih := metainfo.NewHashFromHex("1234567890abcdef1234567890abcdef12345678")
	const udp4URL = "udp4://tracker.example.org:6969/announce"
	const udp6URL = "udp6://tracker.example.org:6969/announce"

	l4 := obs.With("short infohash", ih, "url", udp4URL)
	l4.Debug("announcing")
	if got, ok := lookupLiveTracker(store.Snapshot(ih.HexString()), "udp://tracker.example.org:6969/announce"); !ok || got.Status != ports.TrackerStatusUpdating {
		t.Fatalf("expected Updating after announcing, got (%+v, %v)", got, ok)
	}
	l4.Debug("announced", "resp", tracker.AnnounceResponse{Interval: 600, Seeders: 12, Leechers: 5}, "err", nil)

	l6 := obs.With("short infohash", ih, "url", udp6URL)
	l6.Error("announced", "resp", tracker.AnnounceResponse{}, "err", errors.New("connect udp6 failed: passkey=udpsecret"))

	merged, ok := lookupLiveTracker(store.Snapshot(ih.HexString()), "udp://tracker.example.org:6969/announce")
	if !ok || merged.Status != ports.TrackerStatusWorking || merged.NumSeeds != 12 || merged.NumLeeches != 5 {
		t.Fatalf("udp4 Working must beat udp6 NotWorking, got (%+v, %v)", merged, ok)
	}
	if merged.NextAnnounceAt != clk.now.Add(600*time.Second) {
		t.Fatalf("NextAnnounceAt = %v, want %v", merged.NextAnnounceAt, clk.now.Add(600*time.Second))
	}
	if strings.Contains(errBuf.String(), "msg=announcing") || strings.Contains(errBuf.String(), "udpsecret") {
		t.Fatalf("downstream Error logger got debug or leaked secret: %q", errBuf.String())
	}

	// WithGroup must not capture nested attributes as top-level tracker keys.
	obs.WithGroup("nested").With("short infohash", ih, "url", "http://nested.example/announce").Debug("announcing")
	if _, ok := lookupLiveTracker(store.Snapshot(ih.HexString()), "http://nested.example/announce"); ok {
		t.Fatalf("grouped slog handler should not record nested tracker attrs")
	}

	// Fail-closed Session.Reannounce checks.
	var zeroSess *Session
	if err := zeroSess.Reannounce(context.Background()); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("nil session Reannounce err = %v, want ErrInvalidSession", err)
	}
	validSess := &Session{valid: true}
	var nilCtx context.Context
	if err := validSess.Reannounce(nilCtx); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("nil ctx Reannounce err = %v, want ErrInvalidArgument", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := validSess.Reannounce(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx Reannounce err = %v, want context.Canceled", err)
	}
	if err := validSess.Reannounce(context.Background()); !errors.Is(err, ErrIllegalState) || !errors.Is(err, fsm.ErrIllegalTransition) {
		t.Fatalf("tor-less session Reannounce err = %v, want ErrIllegalState+fsm.ErrIllegalTransition", err)
	}

	// Detached/stale *torrent.Client must not resolve to or evict the current client's tracker store.
	staleCl := new(torrent.Client)
	curPubCl := new(torrent.Client)
	curPrivCl := new(torrent.Client)
	pubStore := &trackerStatusStore{clock: clk}
	privStore := &trackerStatusStore{clock: clk}
	pubStore.RecordAnnounced(ih.HexString(), "http://pub.example/announce", tracker.AnnounceResponse{Interval: 60}, true, nil)
	privStore.RecordAnnounced(ih.HexString(), "http://priv.example/announce", tracker.AnnounceResponse{Interval: 60}, true, nil)
	eng := &Engine{
		publicClient:    curPubCl,
		publicTrackers:  pubStore,
		privateClient:   curPrivCl,
		privateTrackers: privStore,
		sessions:        make(map[*Session]struct{}),
		valid:           true,
	}
	if got := eng.trackerStoreFor(staleCl, false); got != nil {
		t.Fatalf("trackerStoreFor(staleCl, false) = %v, want nil", got)
	}
	if got := eng.trackerStoreFor(staleCl, true); got != nil {
		t.Fatalf("trackerStoreFor(staleCl, true) = %v, want nil", got)
	}
	if got := eng.trackerStoreFor(curPubCl, true); got != pubStore {
		t.Fatalf("trackerStoreFor(curPubCl) = %v, want pubStore", got)
	}
	if got := eng.trackerStoreFor(nil, true); got != privStore {
		t.Fatalf("trackerStoreFor(nil, true) = %v, want privStore", got)
	}
	parsedIH, _ := task.ParseInfoHash(ih.HexString())
	staleSess := &Session{valid: true, client: staleCl, isPrivate: false, taskSnapshot: task.Task{InfoHash: algebraic.Some(parsedIH)}}
	eng.sessions[staleSess] = struct{}{}
	eng.unregisterSession(staleSess)
	if len(pubStore.Snapshot(ih.HexString())) == 0 {
		t.Fatalf("stale detached client unregisterSession must not evict new client's pubStore")
	}

	store.Clear()
	if len(store.Snapshot(ih.HexString())) != 0 {
		t.Fatalf("expected empty store after Clear")
	}
}
