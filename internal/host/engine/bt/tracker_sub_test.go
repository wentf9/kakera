package bt

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type controllableTrackerTimer struct {
	mu       sync.Mutex
	ch       chan time.Time
	resetLog []time.Duration
}

func (t *controllableTrackerTimer) C() <-chan time.Time { return t.ch }
func (t *controllableTrackerTimer) Stop() bool          { return true }
func (t *controllableTrackerTimer) Reset(d time.Duration) bool {
	t.mu.Lock()
	t.resetLog = append(t.resetLog, d)
	t.mu.Unlock()
	return true
}

func (t *controllableTrackerTimer) resets() []time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.resetLog)
}

type controllableTrackerClock struct {
	*manualClock
	mu        sync.Mutex
	timers    []*controllableTrackerTimer
	createdCh chan *controllableTrackerTimer
	initDurs  []time.Duration
}

func newControllableTrackerClock() *controllableTrackerClock {
	return &controllableTrackerClock{
		manualClock: newManualClock(time.Unix(1_700_000_000, 0)),
		createdCh:   make(chan *controllableTrackerTimer, 8),
	}
}

func (c *controllableTrackerClock) NewTimer(d time.Duration) ports.Timer {
	tm := &controllableTrackerTimer{ch: make(chan time.Time, 4)}
	c.mu.Lock()
	c.timers = append(c.timers, tm)
	c.initDurs = append(c.initDurs, d)
	c.mu.Unlock()
	select {
	case c.createdCh <- tm:
	default:
	}
	return tm
}

func TestBT_TrackerSubImmediateFetchBeforeNewTaskUsesNewTrackersNotOld(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	trOld := newLoopbackTracker(t)
	defer trOld.Close()
	trNew := newLoopbackTracker(t)
	defer trNew.Close()

	listSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old":
			_, _ = io.WriteString(w, trOld.URL("")+"\n")
		case "/new":
			time.Sleep(80 * time.Millisecond)
			_, _ = io.WriteString(w, "\xef\xbb\xbf"+trNew.URL("")+"\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer listSrv.Client().CloseIdleConnections()
	defer listSrv.Close()

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.TrackerSubscribeURLs = []string{listSrv.URL + "/old"}
	cfg.TrackerHTTPClient = listSrv.Client()
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if err := eng.WaitTrackerSync(context.Background()); err != nil {
		t.Fatalf("WaitTrackerSync(old): %v", err)
	}
	if got := eng.subscribedTrackers(); !slices.Equal(got, []string{trOld.URL("")}) {
		t.Fatalf("initial subscribedTrackers = %v, want [%s]", got, trOld.URL(""))
	}

	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{
		Client:               defaultLoopbackRuntimeConfig(),
		TrackerSubscribeURLs: []string{listSrv.URL + "/new"},
	}); err != nil {
		t.Fatalf("UpdateConfig(/new): %v", err)
	}

	seedDir := mustTestDir(t, t.TempDir())
	pubBuilt := buildTestTorrent(t, fs, seedDir, "pub-immediate.bin", []seedFileSpec{{data: makeDeterministicPayload(16<<10, 0x31)}}, 16<<10, "", false)
	privBuilt := buildTestTorrent(t, fs, seedDir, "priv-immediate.bin", []seedFileSpec{{data: makeDeterministicPayload(16<<10, 0x32)}}, 16<<10, "", true)
	pubDir := mustTestDir(t, t.TempDir())
	privDir := mustTestDir(t, t.TempDir())

	pubCB := newRecordingCallbacks(fs, pubDir, pubDir, false)
	pubSess, err := eng.Start(context.Background(), makeTestBTTask(t, pubDir, algebraic.None[pathalgDirAlias](), task.StateResolving, pubBuilt.metaBlob, nil), defaultTestEffectiveOptions(), pubCB)
	if err != nil {
		t.Fatalf("Start(pub): %v", err)
	}
	defer func() { _ = pubSess.Cancel(context.Background()) }()

	privCB := newRecordingCallbacks(fs, privDir, privDir, false)
	privSess, err := eng.Start(context.Background(), makeTestBTTask(t, privDir, algebraic.None[pathalgDirAlias](), task.StateResolving, privBuilt.metaBlob, nil), defaultTestEffectiveOptions(), privCB)
	if err != nil {
		t.Fatalf("Start(priv): %v", err)
	}
	defer func() { _ = privSess.Cancel(context.Background()) }()

	waitMeta(t, "pub", pubCB)
	waitMeta(t, "priv", privCB)

	trNew.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.InfoHash == pubBuilt.infoHash
	})

	for _, rec := range trOld.Records() {
		if rec.InfoHash == pubBuilt.infoHash || rec.InfoHash == privBuilt.infoHash {
			t.Fatalf("newly created task unexpectedly announced to OLD tracker: %+v", rec)
		}
	}
	for _, rec := range trNew.Records() {
		if rec.InfoHash == privBuilt.infoHash {
			t.Fatalf("CRITICAL PT VIOLATION: private task announced to subscribed tracker: %+v", rec)
		}
	}

	pubIH := hex.EncodeToString(pubBuilt.infoHash[:])
	privIH := hex.EncodeToString(privBuilt.infoHash[:])
	if got := eng.ActiveSessionTrackers(pubIH); !slices.Equal(got, []string{trNew.URL("")}) {
		t.Fatalf("ActiveSessionTrackers(pub) = %v, want [%s]", got, trNew.URL(""))
	}
	if got := eng.ActiveSessionTrackers(privIH); got != nil {
		t.Fatalf("ActiveSessionTrackers(priv) = %v, want nil", got)
	}
}

func TestBT_TrackerSubWaitSyncRefreshRetryBackoffAndBOM(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	bomList, err := parseTrackerList(strings.NewReader("\xef\xbb\xbfhttp://bom.example/announce\r\nudp://u.example:6969/announce\n"))
	if err != nil {
		t.Fatalf("parseTrackerList(BOM): %v", err)
	}
	if !slices.Equal(bomList, []string{"http://bom.example/announce", "udp://u.example:6969/announce"}) {
		t.Fatalf("parseTrackerList(BOM) = %v", bomList)
	}

	var (
		failInitial atomic.Bool
		serveV2     atomic.Bool
		hits        atomic.Int32
	)
	failInitial.Store(true)

	listSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if failInitial.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if serveV2.Load() {
			_, _ = io.WriteString(w, "http://tr-v2.example/announce\n")
			return
		}
		_, _ = io.WriteString(w, "http://tr-v1.example/announce\n")
	}))
	defer listSrv.Client().CloseIdleConnections()
	defer listSrv.Close()

	clk := newControllableTrackerClock()
	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.Clock = clk
	cfg.TrackerSubscribeURLs = []string{listSrv.URL + "/list"}
	cfg.TrackerRefreshInterval = 24 * time.Hour
	cfg.TrackerHTTPClient = listSrv.Client()
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if err := eng.WaitTrackerSync(context.Background()); err != nil {
		t.Fatalf("WaitTrackerSync(failed initial): %v", err)
	}
	var tm *controllableTrackerTimer
	select {
	case tm = <-clk.createdCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tracker retry timer creation")
	}
	clk.mu.Lock()
	initDur := clk.initDurs[0]
	clk.mu.Unlock()
	if initDur != defaultTrackerInitialRetryWait {
		t.Fatalf("failed initial retry timer = %v, want %v", initDur, defaultTrackerInitialRetryWait)
	}
	if got := eng.subscribedTrackers(); len(got) != 0 {
		t.Fatalf("expected empty trackers after 503, got %v", got)
	}

	failInitial.Store(false)
	tm.ch <- clk.Now()
	waitUntil(t, 5*time.Second, "backoff retry recovers v1", func() bool {
		return slices.Equal(eng.subscribedTrackers(), []string{"http://tr-v1.example/announce"})
	})
	waitUntil(t, 5*time.Second, "timer reset to full interval", func() bool {
		resets := tm.resets()
		return len(resets) > 0 && resets[len(resets)-1] == 24*time.Hour
	})

	serveV2.Store(true)
	got, err := eng.RefreshTrackers(context.Background())
	if err != nil {
		t.Fatalf("RefreshTrackers: %v", err)
	}
	if !slices.Equal(got, []string{"http://tr-v2.example/announce"}) {
		t.Fatalf("RefreshTrackers = %v, want [http://tr-v2.example/announce]", got)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := eng.RefreshTrackers(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RefreshTrackers(canceled) = %v, want context.Canceled", err)
	}
}

func fireTrackerTimerAndExpectReset(t *testing.T, tm *controllableTrackerTimer, clk *controllableTrackerClock, wantCount int, wantDur time.Duration) {
	t.Helper()
	tm.ch <- clk.Now()
	waitUntil(t, 5*time.Second, "tracker timer reset", func() bool {
		return len(tm.resets()) >= wantCount
	})
	resets := tm.resets()
	if got := resets[wantCount-1]; got != wantDur {
		t.Fatalf("reset[%d] = %v, want %v (all=%v)", wantCount-1, got, wantDur, resets)
	}
}

func TestBT_TrackerSubRetryBackoffSequenceAfterInitialSuccess(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	var shouldFail atomic.Bool
	listSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if shouldFail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "http://tr-ok.example/announce\n")
	}))
	defer listSrv.Client().CloseIdleConnections()
	defer listSrv.Close()

	clk := newControllableTrackerClock()
	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.Clock = clk
	cfg.TrackerSubscribeURLs = []string{listSrv.URL + "/list"}
	cfg.TrackerRefreshInterval = 24 * time.Hour
	cfg.TrackerHTTPClient = listSrv.Client()

	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if err := eng.WaitTrackerSync(context.Background()); err != nil {
		t.Fatalf("WaitTrackerSync: %v", err)
	}
	var tm *controllableTrackerTimer
	select {
	case tm = <-clk.createdCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tracker timer creation")
	}
	clk.mu.Lock()
	initDur := clk.initDurs[0]
	clk.mu.Unlock()
	if initDur != 24*time.Hour {
		t.Fatalf("initial timer duration after success = %v, want 24h", initDur)
	}

	shouldFail.Store(true)
	wantBackoffs := []time.Duration{
		30 * time.Second,
		60 * time.Second,
		2 * time.Minute,
		4 * time.Minute,
		8 * time.Minute,
		15 * time.Minute,
		15 * time.Minute,
	}
	for i, want := range wantBackoffs {
		fireTrackerTimerAndExpectReset(t, tm, clk, i+1, want)
	}

	shouldFail.Store(false)
	fireTrackerTimerAndExpectReset(t, tm, clk, len(wantBackoffs)+1, 24*time.Hour)

	shouldFail.Store(true)
	fireTrackerTimerAndExpectReset(t, tm, clk, len(wantBackoffs)+2, 30*time.Second)
}

func TestBT_TrackerSubMetaBlobWaitsAtMostOnceWhenHanging(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	fetchStarted := make(chan struct{}, 2)
	hangingClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			select {
			case fetchStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		}),
	}

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.TrackerSubscribeURLs = []string{"http://hanging-sub.example/list"}
	cfg.TrackerHTTPClient = hangingClient
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	select {
	case <-fetchStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for hanging tracker subscription request")
	}

	seedDir := mustTestDir(t, t.TempDir())
	pubBuilt := buildTestTorrent(t, fs, seedDir, "pub-single-wait.bin", []seedFileSpec{
		{data: makeDeterministicPayload(16<<10, 0x44)},
	}, 16<<10, "", false)
	dlDir := mustTestDir(t, t.TempDir())
	cb := newRecordingCallbacks(fs, dlDir, dlDir, false)

	startTime := time.Now()
	sess, err := eng.Start(
		context.Background(),
		makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, pubBuilt.metaBlob, nil),
		defaultTestEffectiveOptions(),
		cb,
	)
	if err != nil {
		t.Fatalf("Start(pub): %v", err)
	}
	defer func() { _ = sess.Cancel(context.Background()) }()

	waitMeta(t, "pub-single-wait", cb)
	elapsed := time.Since(startTime)
	if elapsed < defaultTrackerStartWaitCap-250*time.Millisecond {
		t.Fatalf("setupFromMetaBlob completed too early (%v), expected single wait cap ~%v", elapsed, defaultTrackerStartWaitCap)
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("setupFromMetaBlob waited %v (>= 5s), indicating double waitSubscribedTrackers", elapsed)
	}
}

func TestBT_TrackerSubSwitchingBlocksWaitAndRefreshUntilNextSubInstalled(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	oldStarted := make(chan struct{}, 2)
	releaseOld := make(chan struct{})
	newStarted := make(chan struct{}, 4)
	releaseNew := make(chan struct{})
	const newTracker = "http://tr-switched.example/announce"

	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/old":
				select {
				case oldStarted <- struct{}{}:
				default:
				}
				<-releaseOld
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewBufferString("http://tr-old.example/announce\n")),
					Header:     make(http.Header),
				}, nil
			case "/new":
				select {
				case newStarted <- struct{}{}:
				default:
				}
				<-releaseNew
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewBufferString(newTracker + "\n")),
					Header:     make(http.Header),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader("")),
					Header:     make(http.Header),
				}, nil
			}
		}),
	}

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.TrackerSubscribeURLs = []string{"http://sub.example/old"}
	cfg.TrackerHTTPClient = httpClient
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	<-oldStarted

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		close(releaseOld)
		close(releaseNew)
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	updErrCh := make(chan error, 1)
	if err := nursery.Go(func(context.Context) error {
		_, updErr := eng.UpdateConfig(RuntimeConfigUpdate{
			Client:               defaultLoopbackRuntimeConfig(),
			TrackerSubscribeURLs: []string{"http://sub.example/new"},
		})
		updErrCh <- updErr
		return nil
	}); err != nil {
		close(releaseOld)
		close(releaseNew)
		t.Fatalf("nursery.Go(upd): %v", err)
	}

	waitUntil(t, 5*time.Second, "UpdateConfig detaches oldSub with trackerSubSwitching=true", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.trackerSub == nil && eng.trackerSubSwitching
	})

	waitErrCh := make(chan error, 1)
	if err := nursery.Go(func(ctx context.Context) error {
		waitErrCh <- eng.WaitTrackerSync(ctx)
		return nil
	}); err != nil {
		close(releaseOld)
		close(releaseNew)
		t.Fatalf("nursery.Go(wait): %v", err)
	}

	type refreshRes struct {
		trackers []string
		err      error
	}
	refreshCh := make(chan refreshRes, 1)
	if err := nursery.Go(func(ctx context.Context) error {
		trs, rErr := eng.RefreshTrackers(ctx)
		refreshCh <- refreshRes{trackers: trs, err: rErr}
		return nil
	}); err != nil {
		close(releaseOld)
		close(releaseNew)
		t.Fatalf("nursery.Go(refresh): %v", err)
	}

	select {
	case wErr := <-waitErrCh:
		close(releaseOld)
		close(releaseNew)
		t.Fatalf("WaitTrackerSync returned early (%v) during trackerSubSwitching window", wErr)
	case rRes := <-refreshCh:
		close(releaseOld)
		close(releaseNew)
		t.Fatalf("RefreshTrackers returned early (%v, %v) during trackerSubSwitching window", rRes.trackers, rRes.err)
	case <-time.After(40 * time.Millisecond):
	}

	close(releaseOld)
	if updErr := <-updErrCh; updErr != nil {
		close(releaseNew)
		t.Fatalf("UpdateConfig: %v", updErr)
	}
	eng.mu.Lock()
	stillSwitching := eng.trackerSubSwitching
	eng.mu.Unlock()
	if stillSwitching {
		close(releaseNew)
		t.Fatal("trackerSubSwitching remained true after UpdateConfig completed")
	}

	<-newStarted
	select {
	case wErr := <-waitErrCh:
		close(releaseNew)
		t.Fatalf("WaitTrackerSync returned early (%v) before nextSub initial fetch completed", wErr)
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseNew)
	if wErr := <-waitErrCh; wErr != nil {
		t.Fatalf("WaitTrackerSync: %v", wErr)
	}
	if got := eng.subscribedTrackers(); !slices.Equal(got, []string{newTracker}) {
		t.Fatalf("subscribedTrackers after WaitTrackerSync = %v, want [%s]", got, newTracker)
	}
	rRes := <-refreshCh
	if rRes.err != nil {
		t.Fatalf("RefreshTrackers: %v", rRes.err)
	}
	if !slices.Equal(rRes.trackers, []string{newTracker}) {
		t.Fatalf("RefreshTrackers = %v, want [%s]", rRes.trackers, newTracker)
	}
}

func newDeferTestServers(t *testing.T) (
	srv *httptest.Server,
	trackerHitsA, trackerHitsB, ruleHitsA, ruleHitsB *atomic.Int32,
) {
	t.Helper()
	trackerHitsA = &atomic.Int32{}
	trackerHitsB = &atomic.Int32{}
	ruleHitsA = &atomic.Int32{}
	ruleHitsB = &atomic.Int32{}
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tr-a":
			trackerHitsA.Add(1)
			_, _ = io.WriteString(w, "http://tr-a.example/announce\n")
		case "/tr-b":
			trackerHitsB.Add(1)
			_, _ = io.WriteString(w, "http://tr-b.example/announce\n")
		case "/rules-a":
			ruleHitsA.Add(1)
			_, _ = io.WriteString(w, "203.0.113.0/24\n")
		case "/rules-b":
			ruleHitsB.Add(1)
			_, _ = io.WriteString(w, "198.51.100.0/24\n192.0.2.0/24\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return srv, trackerHitsA, trackerHitsB, ruleHitsA, ruleHitsB
}

func TestBT_DeferSubscriberStartAndStartDeferredSubscribers(t *testing.T) {
	t.Run("NewEngine_Start_Idempotent_And_Future_UpdateConfig", testDeferNewEngineStartAndUpdateConfig)
	t.Run("UpdateConfig_DeferSubscriberStart", testDeferUpdateConfigStart)
	t.Run("Close_Unstarted_Deferred_Subscribers_NoLeaks", testDeferCloseUnstartedNoLeaks)
	t.Run("Direct_Start_On_Closed_Paused_Subscribers", testDeferDirectStartOnClosedPaused)
}

func testDeferNewEngineStartAndUpdateConfig(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)
	srv, trHitsA, trHitsB, ruleHitsA, ruleHitsB := newDeferTestServers(t)
	defer srv.Client().CloseIdleConnections()
	defer srv.Close()

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{srv.URL + "/rules-a"}

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.DeferSubscriberStart = true
	cfg.TrackerSubscribeURLs = []string{srv.URL + "/tr-a"}
	cfg.TrackerHTTPClient = srv.Client()
	cfg.AntiLeech = alCfg
	cfg.AntiLeechHTTPClient = srv.Client()

	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if eng.cfg.DeferSubscriberStart {
		t.Fatal("Engine.cfg.DeferSubscriberStart must be cleared to false after NewEngine")
	}

	time.Sleep(40 * time.Millisecond)
	if trHitsA.Load() != 0 || ruleHitsA.Load() != 0 {
		t.Fatalf("deferred NewEngine fired HTTP requests early: tracker=%d rule=%d", trHitsA.Load(), ruleHitsA.Load())
	}

	if err := eng.StartDeferredSubscribers(); err != nil {
		t.Fatalf("StartDeferredSubscribers(1): %v", err)
	}
	waitUntil(t, 5*time.Second, "deferred tracker and rule subscribers start", func() bool {
		cidrs, _, _ := eng.antiLeech.subscribedCounts()
		return slices.Equal(eng.subscribedTrackers(), []string{"http://tr-a.example/announce"}) && cidrs == 1
	})

	if err := eng.StartDeferredSubscribers(); err != nil {
		t.Fatalf("StartDeferredSubscribers(2): %v", err)
	}

	alNext := alCfg
	alNext.RuleSubscribeURLs = []string{srv.URL + "/rules-b"}
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{
		Client:               defaultLoopbackRuntimeConfig(),
		TrackerSubscribeURLs: []string{srv.URL + "/tr-b"},
		AntiLeech:            alNext,
	}); err != nil {
		t.Fatalf("UpdateConfig(immediate): %v", err)
	}
	waitUntil(t, 5*time.Second, "subsequent UpdateConfig starts subscribers immediately", func() bool {
		cidrs, _, _ := eng.antiLeech.subscribedCounts()
		return trHitsB.Load() >= 1 && ruleHitsB.Load() >= 1 &&
			slices.Equal(eng.subscribedTrackers(), []string{"http://tr-b.example/announce"}) && cidrs == 2
	})
}

func testDeferUpdateConfigStart(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)
	srv, trHitsA, _, ruleHitsA, _ := newDeferTestServers(t)
	defer srv.Client().CloseIdleConnections()
	defer srv.Close()

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.TrackerHTTPClient = srv.Client()
	cfg.AntiLeechHTTPClient = srv.Client()
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{srv.URL + "/rules-a"}
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{
		Client:               defaultLoopbackRuntimeConfig(),
		TrackerSubscribeURLs: []string{srv.URL + "/tr-a"},
		AntiLeech:            alCfg,
		DeferSubscriberStart: true,
	}); err != nil {
		t.Fatalf("UpdateConfig(deferred): %v", err)
	}

	time.Sleep(40 * time.Millisecond)
	if trHitsA.Load() != 0 || ruleHitsA.Load() != 0 {
		t.Fatalf("deferred UpdateConfig fired HTTP requests early: tracker=%d rule=%d", trHitsA.Load(), ruleHitsA.Load())
	}

	if err := eng.StartDeferredSubscribers(); err != nil {
		t.Fatalf("StartDeferredSubscribers(1): %v", err)
	}
	if err := eng.StartDeferredSubscribers(); err != nil {
		t.Fatalf("StartDeferredSubscribers(2): %v", err)
	}
	waitUntil(t, 5*time.Second, "deferred UpdateConfig subscribers fetch", func() bool {
		cidrs, _, _ := eng.antiLeech.subscribedCounts()
		return slices.Equal(eng.subscribedTrackers(), []string{"http://tr-a.example/announce"}) && cidrs == 1
	})
}

func testDeferCloseUnstartedNoLeaks(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)
	srv, trHitsA, _, ruleHitsA, _ := newDeferTestServers(t)
	defer srv.Client().CloseIdleConnections()
	defer srv.Close()

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{srv.URL + "/rules-a"}

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.DeferSubscriberStart = true
	cfg.TrackerSubscribeURLs = []string{srv.URL + "/tr-a"}
	cfg.TrackerHTTPClient = srv.Client()
	cfg.AntiLeech = alCfg
	cfg.AntiLeechHTTPClient = srv.Client()

	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("Close(unstarted deferred): %v", err)
	}
	if trHitsA.Load() != 0 || ruleHitsA.Load() != 0 {
		t.Fatalf("closed unstarted deferred engine fired requests: tracker=%d rule=%d", trHitsA.Load(), ruleHitsA.Load())
	}
	if err := eng.StartDeferredSubscribers(); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("StartDeferredSubscribers after Close = %v, want ErrEngineClosed", err)
	}
}

func testDeferDirectStartOnClosedPaused(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)
	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.TrackerSubscribeURLs = []string{"http://unused.example/tr"}
	cfg.TrackerRefreshInterval = time.Hour

	trSub, err := newTrackerSubscriberPaused(cfg, nil, nil)
	if err != nil {
		t.Fatalf("newTrackerSubscriberPaused: %v", err)
	}
	if err := trSub.Close(); err != nil {
		t.Fatalf("trSub.Close: %v", err)
	}
	if err := trSub.start(); !errors.Is(err, errTrackerSubStopped) {
		t.Fatalf("closed trSub.start() = %v, want errTrackerSubStopped", err)
	}

	ruleSub, err := newAntiLeechRuleSubscriberPaused(cfg, []string{"http://unused.example/rules"}, time.Hour, DefaultUserAgent, nil, nil, nil)
	if err != nil {
		t.Fatalf("newAntiLeechRuleSubscriberPaused: %v", err)
	}
	if err := ruleSub.Close(); err != nil {
		t.Fatalf("ruleSub.Close: %v", err)
	}
	if err := ruleSub.start(); !errors.Is(err, errRuleSubStopped) {
		t.Fatalf("closed ruleSub.start() = %v, want errRuleSubStopped", err)
	}
}

func TestBT_TrackerSubFailClosedOnNilZeroAndClosedEngine(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	closedEng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := closedEng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	var nilEng *Engine
	var zeroEng Engine
	const sampleIH = "0123456789abcdef0123456789abcdef01234567"

	cases := []struct {
		name    string
		eng     *Engine
		wantErr error
	}{
		{name: "nil", eng: nilEng, wantErr: ErrInvalidEngine},
		{name: "zero", eng: &zeroEng, wantErr: ErrInvalidEngine},
		{name: "closed", eng: closedEng, wantErr: ErrEngineClosed},
	}

	for _, tc := range cases {
		if err := tc.eng.WaitTrackerSync(context.Background()); !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s WaitTrackerSync = %v, want %v", tc.name, err, tc.wantErr)
		}
		if trs, err := tc.eng.RefreshTrackers(context.Background()); !errors.Is(err, tc.wantErr) || trs != nil {
			t.Fatalf("%s RefreshTrackers = (%v, %v), want (nil, %v)", tc.name, trs, err, tc.wantErr)
		}
		if trs, err := tc.eng.PreemptRefreshTrackers(context.Background()); !errors.Is(err, tc.wantErr) || trs != nil {
			t.Fatalf("%s PreemptRefreshTrackers = (%v, %v), want (nil, %v)", tc.name, trs, err, tc.wantErr)
		}
		if _, err := tc.eng.PreemptRefreshAntiLeechRules(context.Background()); !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s PreemptRefreshAntiLeechRules = %v, want %v", tc.name, err, tc.wantErr)
		}
		if got := tc.eng.ActiveSessionTrackers(sampleIH); got != nil {
			t.Fatalf("%s ActiveSessionTrackers = %v, want nil", tc.name, got)
		}
		if err := tc.eng.StartDeferredSubscribers(); !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s StartDeferredSubscribers = %v, want %v", tc.name, err, tc.wantErr)
		}
	}

	liveEng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine(live): %v", err)
	}
	defer func() { _ = liveEng.Close() }()
	if got := liveEng.ActiveSessionTrackers(""); got != nil {
		t.Fatalf("ActiveSessionTrackers(\"\") = %v, want nil", got)
	}
	if got := liveEng.ActiveSessionTrackers("   "); got != nil {
		t.Fatalf("ActiveSessionTrackers(whitespace) = %v, want nil", got)
	}
}

func TestBT_TrackerSubActiveSessionTrackersPublicMagnetAndFallback(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	trBase := newLoopbackTracker(t)
	defer trBase.Close()
	trSub := newLoopbackTracker(t)
	defer trSub.Close()

	listSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, trSub.URL("")+"\n")
	}))
	defer listSrv.Client().CloseIdleConnections()
	defer listSrv.Close()

	seedDir := mustTestDir(t, t.TempDir())
	built := buildTestTorrent(t, fs, seedDir, "pub-magnet-sub.bin", []seedFileSpec{
		{data: makeDeterministicPayload(16<<10, 0x67)},
	}, 16<<10, trBase.URL(""), false)
	ihHex := hex.EncodeToString(built.infoHash[:])

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.TrackerSubscribeURLs = []string{listSrv.URL + "/list"}
	cfg.TrackerHTTPClient = listSrv.Client()
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if err := eng.WaitTrackerSync(context.Background()); err != nil {
		t.Fatalf("WaitTrackerSync: %v", err)
	}

	dlDir := mustTestDir(t, t.TempDir())
	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, nil, []string{built.magnetURI})
	tk.InfoHash = algebraic.None[task.InfoHash]()

	cb := newRecordingCallbacks(fs, dlDir, dlDir, false)
	sess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Start(magnet): %v", err)
	}
	defer func() { _ = sess.Cancel(context.Background()) }()

	trBase.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.InfoHash == built.infoHash
	})
	if got := eng.ActiveSessionTrackers(ihHex); got != nil {
		t.Fatalf("ActiveSessionTrackers while unresolved = %v, want nil", got)
	}
	for _, rec := range trSub.Records() {
		if rec.InfoHash == built.infoHash {
			t.Fatalf("unresolved magnet unexpectedly announced to subscribed tracker: %+v", rec)
		}
	}

	_, _, cleanupSeeder := newLoopbackSeeder(t, fs, seedDir, built)
	defer cleanupSeeder()

	waitMeta(t, "pub-magnet", cb)
	waitUntil(t, 5*time.Second, "ActiveSessionTrackers returns subscribed tracker via tor.InfoHash fallback", func() bool {
		return slices.Equal(eng.ActiveSessionTrackers(strings.ToUpper(ihHex)), []string{trSub.URL("")})
	})
	trSub.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.InfoHash == built.infoHash
	})

	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel(magnet): %v", err)
	}
	if got := eng.ActiveSessionTrackers(ihHex); got != nil {
		t.Fatalf("ActiveSessionTrackers after Cancel = %v, want nil", got)
	}
}

type countingWarnHandler struct {
	warns atomic.Int32
}

func (h *countingWarnHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *countingWarnHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		h.warns.Add(1)
	}
	return nil
}
func (h *countingWarnHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *countingWarnHandler) WithGroup(_ string) slog.Handler      { return h }

type deferredRefreshOutcomes struct {
	trRes          chan []string
	trErr          chan error
	trPreemptRes   chan []string
	trPreemptErr   chan error
	ruleRes        chan AntiLeechRuleRefreshResult
	ruleErr        chan error
	rulePreemptRes chan AntiLeechRuleRefreshResult
	rulePreemptErr chan error
}

func launchAllDeferredRefreshes(t *testing.T, n *conc.Nursery, eng *Engine) deferredRefreshOutcomes {
	t.Helper()
	out := deferredRefreshOutcomes{
		trRes:          make(chan []string, 1),
		trErr:          make(chan error, 1),
		trPreemptRes:   make(chan []string, 1),
		trPreemptErr:   make(chan error, 1),
		ruleRes:        make(chan AntiLeechRuleRefreshResult, 1),
		ruleErr:        make(chan error, 1),
		rulePreemptRes: make(chan AntiLeechRuleRefreshResult, 1),
		rulePreemptErr: make(chan error, 1),
	}
	mustGo := func(fn func(context.Context) error) {
		if err := n.Go(fn); err != nil {
			t.Fatalf("nursery.Go: %v", err)
		}
	}
	mustGo(func(ctx context.Context) error {
		got, err := eng.RefreshTrackers(ctx)
		out.trRes <- got
		out.trErr <- err
		return nil
	})
	mustGo(func(ctx context.Context) error {
		got, err := eng.PreemptRefreshTrackers(ctx)
		out.trPreemptRes <- got
		out.trPreemptErr <- err
		return nil
	})
	mustGo(func(ctx context.Context) error {
		got, err := eng.RefreshAntiLeechRules(ctx)
		out.ruleRes <- got
		out.ruleErr <- err
		return nil
	})
	mustGo(func(ctx context.Context) error {
		got, err := eng.PreemptRefreshAntiLeechRules(ctx)
		out.rulePreemptRes <- got
		out.rulePreemptErr <- err
		return nil
	})
	return out
}

func assertNoDeferredRefreshCompleted(t *testing.T, out deferredRefreshOutcomes, trHits, ruleHits *atomic.Int32) {
	t.Helper()
	select {
	case err := <-out.trErr:
		t.Fatalf("RefreshTrackers returned early while deferred: %v", err)
	case err := <-out.trPreemptErr:
		t.Fatalf("PreemptRefreshTrackers returned early while deferred: %v", err)
	case err := <-out.ruleErr:
		t.Fatalf("RefreshAntiLeechRules returned early while deferred: %v", err)
	case err := <-out.rulePreemptErr:
		t.Fatalf("PreemptRefreshAntiLeechRules returned early while deferred: %v", err)
	case <-time.After(40 * time.Millisecond):
	}
	if trHits.Load() != 0 || ruleHits.Load() != 0 {
		t.Fatalf("deferred refresh issued HTTP requests early: tracker=%d rule=%d", trHits.Load(), ruleHits.Load())
	}
}

func TestBT_DeferredSubscriberRefreshGatedOnStartedCh(t *testing.T) {
	t.Run("BlocksUntilStartDeferredSubscribersThenSucceeds", testDeferRefreshBlocksUntilStart)
	t.Run("UnblocksWithErrEngineClosedOnCloseWhileDeferred", testDeferRefreshUnblocksOnClose)
}

func testDeferRefreshBlocksUntilStart(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)
	srv, trHitsA, _, ruleHitsA, _ := newDeferTestServers(t)
	defer srv.Client().CloseIdleConnections()
	defer srv.Close()

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{srv.URL + "/rules-a"}

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.DeferSubscriberStart = true
	cfg.TrackerSubscribeURLs = []string{srv.URL + "/tr-a"}
	cfg.TrackerHTTPClient = srv.Client()
	cfg.AntiLeech = alCfg
	cfg.AntiLeechHTTPClient = srv.Client()

	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	out := launchAllDeferredRefreshes(t, nursery, eng)
	assertNoDeferredRefreshCompleted(t, out, trHitsA, ruleHitsA)

	shortCtx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	if _, err := eng.RefreshTrackers(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RefreshTrackers(deferred timeout) = %v, want DeadlineExceeded", err)
	}
	if _, err := eng.PreemptRefreshAntiLeechRules(shortCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PreemptRefreshAntiLeechRules(deferred timeout) = %v, want DeadlineExceeded", err)
	}
	if trHitsA.Load() != 0 || ruleHitsA.Load() != 0 {
		t.Fatalf("timed-out deferred refresh fired HTTP requests: tracker=%d rule=%d", trHitsA.Load(), ruleHitsA.Load())
	}

	if err := eng.StartDeferredSubscribers(); err != nil {
		t.Fatalf("StartDeferredSubscribers: %v", err)
	}

	wantTr := []string{"http://tr-a.example/announce"}
	if err := <-out.trErr; err != nil {
		t.Fatalf("RefreshTrackers after start: %v", err)
	}
	if got := <-out.trRes; !slices.Equal(got, wantTr) {
		t.Fatalf("RefreshTrackers = %v, want %v", got, wantTr)
	}
	if err := <-out.trPreemptErr; err != nil {
		t.Fatalf("PreemptRefreshTrackers after start: %v", err)
	}
	if got := <-out.trPreemptRes; !slices.Equal(got, wantTr) {
		t.Fatalf("PreemptRefreshTrackers = %v, want %v", got, wantTr)
	}
	if err := <-out.ruleErr; err != nil {
		t.Fatalf("RefreshAntiLeechRules after start: %v", err)
	}
	if res := <-out.ruleRes; res.SubscribedCIDRCount != 1 {
		t.Fatalf("RefreshAntiLeechRules CIDRs = %d, want 1", res.SubscribedCIDRCount)
	}
	if err := <-out.rulePreemptErr; err != nil {
		t.Fatalf("PreemptRefreshAntiLeechRules after start: %v", err)
	}
	if res := <-out.rulePreemptRes; res.SubscribedCIDRCount != 1 {
		t.Fatalf("PreemptRefreshAntiLeechRules CIDRs = %d, want 1", res.SubscribedCIDRCount)
	}
}

func testDeferRefreshUnblocksOnClose(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)
	srv, trHitsA, _, ruleHitsA, _ := newDeferTestServers(t)
	defer srv.Client().CloseIdleConnections()
	defer srv.Close()

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{srv.URL + "/rules-a"}

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.DeferSubscriberStart = true
	cfg.TrackerSubscribeURLs = []string{srv.URL + "/tr-a"}
	cfg.TrackerHTTPClient = srv.Client()
	cfg.AntiLeech = alCfg
	cfg.AntiLeechHTTPClient = srv.Client()

	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = eng.Close()
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	out := launchAllDeferredRefreshes(t, nursery, eng)
	assertNoDeferredRefreshCompleted(t, out, trHitsA, ruleHitsA)

	if err := eng.Close(); err != nil {
		t.Fatalf("Close(deferred): %v", err)
	}

	for name, ch := range map[string]<-chan error{
		"RefreshTrackers":              out.trErr,
		"PreemptRefreshTrackers":       out.trPreemptErr,
		"RefreshAntiLeechRules":        out.ruleErr,
		"PreemptRefreshAntiLeechRules": out.rulePreemptErr,
	} {
		select {
		case gotErr := <-ch:
			if !errors.Is(gotErr, ErrEngineClosed) {
				t.Fatalf("%s on Close while deferred = %v, want ErrEngineClosed", name, gotErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s did not unblock after Close while deferred", name)
		}
	}
	if trHitsA.Load() != 0 || ruleHitsA.Load() != 0 {
		t.Fatalf("closed deferred engine issued HTTP requests: tracker=%d rule=%d", trHitsA.Load(), ruleHitsA.Load())
	}
}

func TestBT_PreemptRefreshCancelsHangingBackgroundFetch(t *testing.T) {
	t.Run("TrackerSubscriber", testPreemptRefreshTrackersCancelsHangingBg)
	t.Run("AntiLeechRuleSubscriber", testPreemptRefreshAntiLeechCancelsHangingBg)
}

func testPreemptRefreshTrackersCancelsHangingBg(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	var (
		attempt        atomic.Int32
		bgCanceled     atomic.Bool
		failSubsequent atomic.Bool
	)
	bgEntered := make(chan struct{}, 2)
	const wantTracker = "http://tr-preempt-ok.example/announce"

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			n := attempt.Add(1)
			if n == 1 {
				select {
				case bgEntered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				bgCanceled.Store(true)
				return nil, r.Context().Err()
			}
			if failSubsequent.Load() {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Body:       io.NopCloser(strings.NewReader("")),
					Header:     make(http.Header),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(wantTracker + "\n")),
				Header:     make(http.Header),
			}, nil
		}),
	}

	warnHandler := &countingWarnHandler{}
	clk := newControllableTrackerClock()
	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.Clock = clk
	cfg.Logger = slog.New(warnHandler)
	cfg.TrackerSubscribeURLs = []string{"http://hang-tr.example/list"}
	cfg.TrackerRefreshInterval = 24 * time.Hour
	cfg.TrackerHTTPClient = client

	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	select {
	case <-bgEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for hanging background tracker fetch")
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	waitSyncErr := make(chan error, 1)
	if err := nursery.Go(func(ctx context.Context) error {
		waitSyncErr <- eng.WaitTrackerSync(ctx)
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(WaitTrackerSync): %v", err)
	}

	start := time.Now()
	got, err := eng.PreemptRefreshTrackers(context.Background())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("PreemptRefreshTrackers: %v", err)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("PreemptRefreshTrackers took %v, want < 500ms", elapsed)
	}
	if !bgCanceled.Load() {
		t.Fatal("expected hanging background tracker RoundTrip to be canceled")
	}
	if !slices.Equal(got, []string{wantTracker}) {
		t.Fatalf("PreemptRefreshTrackers = %v, want [%s]", got, wantTracker)
	}
	select {
	case wErr := <-waitSyncErr:
		if wErr != nil {
			t.Fatalf("WaitTrackerSync: %v", wErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WaitTrackerSync did not complete after PreemptRefreshTrackers")
	}
	if cur := eng.subscribedTrackers(); !slices.Equal(cur, []string{wantTracker}) {
		t.Fatalf("subscribedTrackers = %v, want [%s]", cur, wantTracker)
	}

	var tm *controllableTrackerTimer
	select {
	case tm = <-clk.createdCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tracker run timer after preemption")
	}
	clk.mu.Lock()
	initDur := clk.initDurs[0]
	clk.mu.Unlock()
	if initDur != defaultTrackerInitialRetryWait {
		t.Fatalf("post-preemption initial timer = %v, want %v", initDur, defaultTrackerInitialRetryWait)
	}
	if warns := warnHandler.warns.Load(); warns != 0 {
		t.Fatalf("preempted background tracker fetch logged %d warnings, want 0", warns)
	}

	failSubsequent.Store(true)
	fireTrackerTimerAndExpectReset(t, tm, clk, 1, defaultTrackerInitialRetryWait)
}

func newHangingRulePreemptClient(
	bgEntered, periodicEntered chan struct{},
	bgCanceled, periodicCanceled *atomic.Bool,
) *http.Client {
	var attempt atomic.Int32
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch attempt.Add(1) {
			case 1:
				select {
				case bgEntered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				bgCanceled.Store(true)
				return nil, r.Context().Err()
			case 2:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("203.0.113.0/24\n")),
					Header:     make(http.Header),
				}, nil
			case 3:
				select {
				case periodicEntered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				periodicCanceled.Store(true)
				return nil, r.Context().Err()
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("203.0.113.0/24\n198.51.100.0/24\n")),
					Header:     make(http.Header),
				}, nil
			}
		}),
	}
}

func runPreemptRuleRefreshStep(
	t *testing.T,
	label string,
	eng *Engine,
	entered <-chan struct{},
	canceled *atomic.Bool,
	wantCIDRs int,
) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for hanging %s anti-leech rule fetch", label)
	}

	start := time.Now()
	res, err := eng.PreemptRefreshAntiLeechRules(context.Background())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("PreemptRefreshAntiLeechRules(%s): %v", label, err)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("PreemptRefreshAntiLeechRules(%s) took %v, want < 500ms", label, elapsed)
	}
	if !canceled.Load() {
		t.Fatalf("expected hanging %s anti-leech RoundTrip to be canceled", label)
	}
	if res.SubscribedCIDRCount != wantCIDRs || len(res.RuleSubscriptions) != 1 || res.RuleSubscriptions[0].LastError != "" {
		t.Fatalf("unexpected PreemptRefreshAntiLeechRules(%s) result: %+v", label, res)
	}
}

func testPreemptRefreshAntiLeechCancelsHangingBg(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	var (
		bgCanceled       atomic.Bool
		periodicCanceled atomic.Bool
	)
	bgEntered := make(chan struct{}, 2)
	periodicEntered := make(chan struct{}, 2)

	warnHandler := &countingWarnHandler{}
	clk := newControllableTrackerClock()
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.RuleSubscribeURLs = []string{"http://hang-rules.example/list"}
	alCfg.RuleRefreshInterval = 6 * time.Hour

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.Clock = clk
	cfg.Logger = slog.New(warnHandler)
	cfg.AntiLeech = alCfg
	cfg.AntiLeechHTTPClient = newHangingRulePreemptClient(bgEntered, periodicEntered, &bgCanceled, &periodicCanceled)

	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	runPreemptRuleRefreshStep(t, "initial", eng, bgEntered, &bgCanceled, 1)

	var tm *controllableTrackerTimer
	select {
	case tm = <-clk.createdCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for anti-leech rule run timer after preemption")
	}
	if m := eng.AntiLeechMetrics(); m.RuleRefreshesError != 0 || m.RuleRefreshesOK != 1 {
		t.Fatalf("AntiLeechMetrics after initial preempt = (ok=%d err=%d), want (1, 0)", m.RuleRefreshesOK, m.RuleRefreshesError)
	}
	if warns := warnHandler.warns.Load(); warns != 0 {
		t.Fatalf("preempted background anti-leech fetch logged %d warnings, want 0", warns)
	}

	tm.ch <- clk.Now()
	runPreemptRuleRefreshStep(t, "periodic", eng, periodicEntered, &periodicCanceled, 2)
	waitUntil(t, 3*time.Second, "periodic anti-leech run loop unwinds after preemption", func() bool {
		return len(tm.resets()) >= 1
	})
	if m := eng.AntiLeechMetrics(); m.RuleRefreshesError != 0 || m.RuleRefreshesOK != 2 {
		t.Fatalf("AntiLeechMetrics after periodic preempt = (ok=%d err=%d), want (2, 0)", m.RuleRefreshesOK, m.RuleRefreshesError)
	}
	if warns := warnHandler.warns.Load(); warns != 0 {
		t.Fatalf("preempted periodic anti-leech fetch logged %d warnings, want 0", warns)
	}
}

func newPreemptChainTrackerClient(
	bgEntered, firstEntered, secondEntered chan struct{},
	releaseSecond <-chan struct{},
	bgCanceled, firstCanceled *atomic.Bool,
	wantTracker string,
) *http.Client {
	var attempt atomic.Int32
	return &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch attempt.Add(1) {
			case 1:
				select {
				case bgEntered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				bgCanceled.Store(true)
				return nil, r.Context().Err()
			case 2:
				select {
				case firstEntered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				firstCanceled.Store(true)
				return nil, r.Context().Err()
			default:
				select {
				case secondEntered <- struct{}{}:
				default:
				}
				select {
				case <-releaseSecond:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewBufferString(wantTracker + "\n")),
					Header:     make(http.Header),
				}, nil
			}
		}),
	}
}

func waitChanSignal(t *testing.T, label string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
	}
}

type trackerRefreshOutcome struct {
	trackers []string
	err      error
}

func launchTrackerRefresh(
	t *testing.T,
	n *conc.Nursery,
	fn func(context.Context) ([]string, error),
) <-chan trackerRefreshOutcome {
	t.Helper()
	ch := make(chan trackerRefreshOutcome, 1)
	if err := n.Go(func(ctx context.Context) error {
		trs, err := fn(ctx)
		ch <- trackerRefreshOutcome{trackers: trs, err: err}
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(tracker refresh): %v", err)
	}
	return ch
}

func awaitTrackerRefresh(t *testing.T, label string, ch <-chan trackerRefreshOutcome) trackerRefreshOutcome {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", label)
		return trackerRefreshOutcome{}
	}
}

func assertInitialDonePending(t *testing.T, eng *Engine) {
	t.Helper()
	eng.mu.Lock()
	sub := eng.trackerSub
	eng.mu.Unlock()
	select {
	case <-sub.initialDone:
		t.Fatal("preempted first PreemptRefreshTrackers marked initialDone early")
	default:
	}
}

func assertPostPreemptTimerAndSync(
	t *testing.T,
	eng *Engine,
	clk *controllableTrackerClock,
	warnHandler *countingWarnHandler,
	waitSyncErr <-chan error,
	wantTracker string,
) {
	t.Helper()
	select {
	case wErr := <-waitSyncErr:
		if wErr != nil {
			t.Fatalf("WaitTrackerSync: %v", wErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WaitTrackerSync did not complete after second PreemptRefreshTrackers")
	}
	if cur := eng.subscribedTrackers(); !slices.Equal(cur, []string{wantTracker}) {
		t.Fatalf("subscribedTrackers = %v, want [%s]", cur, wantTracker)
	}
	if warns := warnHandler.warns.Load(); warns != 0 {
		t.Fatalf("preempted tracker refreshes logged %d warnings, want 0", warns)
	}

	select {
	case <-clk.createdCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tracker run timer after preemption")
	}
	clk.mu.Lock()
	initDur := clk.initDurs[0]
	clk.mu.Unlock()
	if initDur != defaultTrackerInitialRetryWait {
		t.Fatalf("post-preemption initial timer = %v, want %v", initDur, defaultTrackerInitialRetryWait)
	}
}

func TestBT_PreemptRefreshTrackersCancelsEarlierPreemptRefresh(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	var (
		bgCanceled    atomic.Bool
		firstCanceled atomic.Bool
	)
	bgEntered := make(chan struct{}, 2)
	firstEntered := make(chan struct{}, 2)
	secondEntered := make(chan struct{}, 2)
	releaseSecond := make(chan struct{})
	var releaseOnce sync.Once
	releaseSecondFn := func() { releaseOnce.Do(func() { close(releaseSecond) }) }

	const wantTracker = "http://tr-preempt-second-ok.example/announce"
	warnHandler := &countingWarnHandler{}
	clk := newControllableTrackerClock()
	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.Clock = clk
	cfg.Logger = slog.New(warnHandler)
	cfg.TrackerSubscribeURLs = []string{"http://hang-preempt-chain.example/list"}
	cfg.TrackerRefreshInterval = 24 * time.Hour
	cfg.TrackerHTTPClient = newPreemptChainTrackerClient(
		bgEntered, firstEntered, secondEntered, releaseSecond, &bgCanceled, &firstCanceled, wantTracker,
	)

	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()
	defer releaseSecondFn()

	waitChanSignal(t, "hanging background tracker fetch", bgEntered)

	waitSyncErr := make(chan error, 1)
	if err := nursery.Go(func(ctx context.Context) error {
		waitSyncErr <- eng.WaitTrackerSync(ctx)
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go(WaitTrackerSync): %v", err)
	}

	firstCh := launchTrackerRefresh(t, nursery, eng.PreemptRefreshTrackers)
	waitChanSignal(t, "hanging first PreemptRefreshTrackers fetch", firstEntered)
	if !bgCanceled.Load() {
		t.Fatal("expected first PreemptRefreshTrackers to cancel hanging background fetch")
	}

	start := time.Now()
	secondCh := launchTrackerRefresh(t, nursery, eng.PreemptRefreshTrackers)

	res1 := awaitTrackerRefresh(t, "first PreemptRefreshTrackers cancellation", firstCh)
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Fatalf("canceling first PreemptRefreshTrackers took %v, want < 500ms", elapsed)
	}
	if !errors.Is(res1.err, context.Canceled) {
		t.Fatalf("first PreemptRefreshTrackers err = %v, want context.Canceled", res1.err)
	}
	if res1.trackers != nil {
		t.Fatalf("first PreemptRefreshTrackers trackers = %v, want nil", res1.trackers)
	}
	if !firstCanceled.Load() {
		t.Fatal("expected hanging first PreemptRefreshTrackers RoundTrip to be canceled")
	}

	waitChanSignal(t, "second PreemptRefreshTrackers fetch", secondEntered)
	assertInitialDonePending(t, eng)

	releaseSecondFn()
	res2 := awaitTrackerRefresh(t, "second PreemptRefreshTrackers completion", secondCh)
	if res2.err != nil {
		t.Fatalf("second PreemptRefreshTrackers: %v", res2.err)
	}
	if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
		t.Fatalf("second PreemptRefreshTrackers took %v, want < 500ms", elapsed)
	}
	if !slices.Equal(res2.trackers, []string{wantTracker}) {
		t.Fatalf("second PreemptRefreshTrackers = %v, want [%s]", res2.trackers, wantTracker)
	}

	assertPostPreemptTimerAndSync(t, eng, clk, warnHandler, waitSyncErr, wantTracker)
}

func TestBT_PreemptRefreshTrackersDoesNotCancelSyncRefresh(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	var (
		attempt      atomic.Int32
		syncCanceled atomic.Bool
	)
	syncEntered := make(chan struct{}, 2)
	releaseSync := make(chan struct{})
	var releaseOnce sync.Once
	releaseSyncFn := func() { releaseOnce.Do(func() { close(releaseSync) }) }

	const (
		initTracker    = "http://tr-sync-init.example/announce"
		syncTracker    = "http://tr-sync-call.example/announce"
		preemptTracker = "http://tr-sync-preempt.example/announce"
	)

	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch attempt.Add(1) {
			case 1:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewBufferString(initTracker + "\n")),
					Header:     make(http.Header),
				}, nil
			case 2:
				select {
				case syncEntered <- struct{}{}:
				default:
				}
				select {
				case <-releaseSync:
				case <-r.Context().Done():
					syncCanceled.Store(true)
					return nil, r.Context().Err()
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewBufferString(syncTracker + "\n")),
					Header:     make(http.Header),
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(bytes.NewBufferString(preemptTracker + "\n")),
					Header:     make(http.Header),
				}, nil
			}
		}),
	}

	warnHandler := &countingWarnHandler{}
	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.Logger = slog.New(warnHandler)
	cfg.TrackerSubscribeURLs = []string{"http://sync-nonpreempt.example/list"}
	cfg.TrackerRefreshInterval = 24 * time.Hour
	cfg.TrackerHTTPClient = client

	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if err := eng.WaitTrackerSync(context.Background()); err != nil {
		t.Fatalf("WaitTrackerSync: %v", err)
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()
	defer releaseSyncFn()

	syncCh := launchTrackerRefresh(t, nursery, eng.RefreshTrackers)
	waitChanSignal(t, "synchronous RefreshTrackers fetch", syncEntered)

	preemptCh := launchTrackerRefresh(t, nursery, eng.PreemptRefreshTrackers)

	eng.mu.Lock()
	sub := eng.trackerSub
	eng.mu.Unlock()
	waitUntil(t, 3*time.Second, "PreemptRefreshTrackers queued behind sync RefreshTrackers", func() bool {
		sub.inFlightMu.Lock()
		defer sub.inFlightMu.Unlock()
		return sub.preemptWaiters == 1
	})
	if syncCanceled.Load() {
		t.Fatal("PreemptRefreshTrackers unexpectedly canceled non-preemptible RefreshTrackers")
	}

	releaseSyncFn()
	syncRes := awaitTrackerRefresh(t, "synchronous RefreshTrackers", syncCh)
	if syncRes.err != nil {
		t.Fatalf("RefreshTrackers: %v", syncRes.err)
	}
	if !slices.Equal(syncRes.trackers, []string{syncTracker}) {
		t.Fatalf("RefreshTrackers = %v, want [%s]", syncRes.trackers, syncTracker)
	}
	preemptRes := awaitTrackerRefresh(t, "PreemptRefreshTrackers", preemptCh)
	if preemptRes.err != nil {
		t.Fatalf("PreemptRefreshTrackers: %v", preemptRes.err)
	}
	if !slices.Equal(preemptRes.trackers, []string{preemptTracker}) {
		t.Fatalf("PreemptRefreshTrackers = %v, want [%s]", preemptRes.trackers, preemptTracker)
	}
	if warns := warnHandler.warns.Load(); warns != 0 {
		t.Fatalf("concurrent sync + preempt refresh logged %d warnings, want 0", warns)
	}
}

func appendCommentPadding(buf *bytes.Buffer, n int) {
	commentLine := "#" + strings.Repeat("x", 1022) + "\n"
	for n >= len(commentLine) {
		buf.WriteString(commentLine)
		n -= len(commentLine)
	}
	switch {
	case n == 1:
		buf.WriteByte('\n')
	case n >= 2:
		buf.WriteByte('#')
		buf.WriteString(strings.Repeat("x", n-2))
		buf.WriteByte('\n')
	}
}

func TestBT_TrackerSubParseTrackerListBOMTruncation(t *testing.T) {
	const (
		bom             = "\xef\xbb\xbf"
		firstTracker    = "http://bom-first.example/announce"
		secondTracker   = "udp://second.example:6969/announce"
		lastValid       = "https://last-valid.example/announce"
		keptTruncPrefix = "http://truncated.example/ann"
		fullTruncLine   = keptTruncPrefix + "ounce\n"
	)
	if err := validateSubscribedTrackerURL(keptTruncPrefix); err != nil {
		t.Fatalf("test invariant violated: truncated prefix must look like valid URL: %v", err)
	}

	var oversized bytes.Buffer
	oversized.Grow(maxTrackerListBodyBytes + len(fullTruncLine))
	oversized.WriteString(bom + firstTracker + "\n")
	oversized.WriteString(secondTracker + "\n")
	lastValidLine := lastValid + "\n"
	targetBeforeLastValid := maxTrackerListBodyBytes - len(keptTruncPrefix) - len(lastValidLine)
	appendCommentPadding(&oversized, targetBeforeLastValid-oversized.Len())
	oversized.WriteString(lastValidLine)
	oversized.WriteString(fullTruncLine)

	if oversized.Len() <= maxTrackerListBodyBytes {
		t.Fatalf("test invariant violated: oversized len=%d <= %d", oversized.Len(), maxTrackerListBodyBytes)
	}
	got, err := parseTrackerList(bytes.NewReader(oversized.Bytes()))
	if err != nil {
		t.Fatalf("parseTrackerList(oversized BOM): %v", err)
	}
	want := []string{firstTracker, secondTracker, lastValid}
	if !slices.Equal(got, want) {
		t.Fatalf("parseTrackerList(oversized BOM) = %v, want %v", got, want)
	}

	singleLine := bom + "http://single-giant.example/" + strings.Repeat("a", maxTrackerListBodyBytes)
	gotSingle, err := parseTrackerList(strings.NewReader(singleLine))
	if err != nil {
		t.Fatalf("parseTrackerList(oversized BOM single line): %v", err)
	}
	if len(gotSingle) != 0 {
		t.Fatalf("parseTrackerList(oversized BOM single line) = %v, want empty", gotSingle)
	}

	const exactFinal = "http://exact-boundary.example/announce"
	var exact bytes.Buffer
	exact.Grow(maxTrackerListBodyBytes)
	exact.WriteString(bom + firstTracker + "\n")
	appendCommentPadding(&exact, maxTrackerListBodyBytes-len(exactFinal)-exact.Len())
	exact.WriteString(exactFinal)
	if exact.Len() != maxTrackerListBodyBytes {
		t.Fatalf("test invariant violated: exact len=%d != %d", exact.Len(), maxTrackerListBodyBytes)
	}
	gotExact, err := parseTrackerList(bytes.NewReader(exact.Bytes()))
	if err != nil {
		t.Fatalf("parseTrackerList(exact cap BOM): %v", err)
	}
	if !slices.Equal(gotExact, []string{firstTracker, exactFinal}) {
		t.Fatalf("parseTrackerList(exact cap BOM) = %v, want [%s %s]", gotExact, firstTracker, exactFinal)
	}
}
