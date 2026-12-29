package bt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	pp "github.com/anacrolix/torrent/peer_protocol"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newReloadTestFS(t *testing.T) (*osfs.ScopedFS, pathalg.LocalDir) {
	t.Helper()
	return osfs.NewScopedFS(), mustTestDir(t, t.TempDir())
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !pred() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		}
		timer := time.NewTimer(5 * time.Millisecond)
		<-timer.C
	}
}

func assertClosedClient(t *testing.T, label string, ch <-chan struct{}, wantClosed bool) {
	t.Helper()
	select {
	case <-ch:
		if !wantClosed {
			t.Fatalf("%s unexpectedly closed", label)
		}
	default:
		if wantClosed {
			t.Fatalf("%s expected closed, still open", label)
		}
	}
}

func assertReloadResult(t *testing.T, label string, got UpdateResult, wantApplied, wantDeferred []string) {
	t.Helper()
	if !slices.Equal(got.Applied, wantApplied) {
		t.Fatalf("%s Applied = %v, want %v", label, got.Applied, wantApplied)
	}
	if !slices.Equal(got.DeferredUntilIdle, wantDeferred) {
		t.Fatalf("%s DeferredUntilIdle = %v, want %v", label, got.DeferredUntilIdle, wantDeferred)
	}
}

func mustUpdateConfig(t *testing.T, label string, eng *Engine, upd RuntimeConfigUpdate, wantApplied, wantDeferred []string) {
	t.Helper()
	res, err := eng.UpdateConfig(upd)
	if err != nil {
		t.Fatalf("%s UpdateConfig: %v", label, err)
	}
	assertReloadResult(t, label, res, wantApplied, wantDeferred)
}

func currentTrackerSub(eng *Engine) *trackerSubscriber {
	eng.mu.Lock()
	defer eng.mu.Unlock()
	return eng.trackerSub
}

func waitMeta(t *testing.T, label string, cb *recordingCallbacks) {
	t.Helper()
	select {
	case <-cb.metaCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timeout waiting for %s metadata", label)
	}
}

func assertInvalidConfigsAndUpdates(t *testing.T, cfg Config, srvURL string) {
	t.Helper()
	invalidCfgs := []Config{
		func() Config { c := cfg; c.FS = nil; return c }(),
		func() Config { c := cfg; c.Clock = nil; return c }(),
		func() Config { c := cfg; c.ListenHost = "127.0.0.1\n"; return c }(),
		func() Config { c := cfg; c.ListenPort = -1; return c }(),
		func() Config { c := cfg; c.ListenPort = 65536; return c }(),
		func() Config { c := cfg; c.PeerIDPrefix = "123456789012345678901"; return c }(),
		func() Config { c := cfg; c.PeerIDPrefix = "-KK\x00-"; return c }(),
		func() Config { c := cfg; c.UserAgent = "bad\r\nua"; return c }(),
		func() Config { c := cfg; c.TrackerRefreshInterval = -time.Second; return c }(),
		func() Config { c := cfg; c.TrackerSubscribeURLs = []string{" " + srvURL + "/list.txt"}; return c }(),
		func() Config { c := cfg; c.TrackerSubscribeURLs = []string{"ftp://bad.example/list.txt"}; return c }(),
		func() Config { c := cfg; c.TrackerSubscribeURLs = []string{srvURL + "/\x7f"}; return c }(),
	}
	for i, bad := range invalidCfgs {
		err := ValidateConfig(bad)
		if !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("invalidCfgs[%d] err = %v, want ErrInvalidConfig+ErrInvalidArgument", i, err)
		}
	}

	invalidUpds := []RuntimeConfigUpdate{
		{Client: ClientRuntimeConfig{ListenPort: -1}},
		{Client: ClientRuntimeConfig{ListenPort: 70000}},
		{Client: ClientRuntimeConfig{PeerIDPrefix: "123456789012345678901"}},
		{Client: ClientRuntimeConfig{UserAgent: "ua\x00"}},
		{TrackerRefreshInterval: -time.Millisecond},
		{TrackerSubscribeURLs: []string{""}},
		{TrackerSubscribeURLs: []string{"http://ok.example/list "}},
		{TrackerSubscribeURLs: []string{"http://ok.example/\x01"}},
		{TrackerSubscribeURLs: []string{"http://:8080/list"}},
	}
	for i, bad := range invalidUpds {
		err := ValidateRuntimeConfigUpdate(bad)
		if !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("invalidUpds[%d] err = %v, want ErrInvalidConfig+ErrInvalidArgument", i, err)
		}
	}
	if err := ValidateRuntimeConfigUpdate(RuntimeConfigUpdate{
		Client:                 ClientRuntimeConfig{ListenPort: 6881},
		TrackerSubscribeURLs:   []string{srvURL + "/a", srvURL + "/a"},
		TrackerRefreshInterval: 0,
	}); err != nil {
		t.Fatalf("ValidateRuntimeConfigUpdate(valid): %v", err)
	}
}

func queueDeferredClientConfig(t *testing.T, eng *Engine, next ClientRuntimeConfig) {
	t.Helper()
	s := &Session{}
	if err := eng.registerSession(context.Background(), s); err != nil {
		t.Fatalf("registerSession: %v", err)
	}
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: next}); err != nil {
		eng.unregisterSession(s)
		t.Fatalf("UpdateConfig: %v", err)
	}
	eng.unregisterSession(s)
}

func assertLocksFree(t *testing.T, eng *Engine, label string) {
	t.Helper()
	if !eng.configMu.TryLock() {
		t.Errorf("%s invoked while configMu held", label)
		return
	}
	if !eng.mu.TryLock() {
		eng.configMu.Unlock()
		t.Errorf("%s invoked while mu held", label)
		return
	}
	_ = eng.activeClientCfg
	eng.mu.Unlock()
	eng.configMu.Unlock()
}

func defaultLoopbackRuntimeConfig() ClientRuntimeConfig {
	return ClientRuntimeConfig{
		ListenPort:              0,
		EnableDHT:               false,
		EnablePEX:               false,
		EnableLPD:               false,
		NoDefaultPortForwarding: true,
		PeerIDPrefix:            DefaultPeerIDPrefix,
		UserAgent:               DefaultUserAgent,
		DisableIPv6:             true,
	}
}

func TestBT_ReloadNilInvalidClosedFailClosed(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	closedEng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := closedEng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	cases := []struct {
		name    string
		eng     *Engine
		wantErr error
	}{
		{name: "nil", eng: nil, wantErr: ErrInvalidEngine},
		{name: "zero", eng: &Engine{}, wantErr: ErrInvalidEngine},
		{name: "closed", eng: closedEng, wantErr: ErrEngineClosed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.eng.UpdateConfig(RuntimeConfigUpdate{}); !errors.Is(err, tc.wantErr) {
				t.Fatalf("UpdateConfig err = %v, want %v", err, tc.wantErr)
			}
			if err := tc.eng.StopTrackerSubscriber(); !errors.Is(err, tc.wantErr) {
				t.Fatalf("StopTrackerSubscriber err = %v, want %v", err, tc.wantErr)
			}
			if tc.eng.RetireIfIdle() {
				t.Fatal("RetireIfIdle = true, want false")
			}
			if got := tc.eng.ActiveSessionCount(); got != 0 {
				t.Fatalf("ActiveSessionCount = %d, want 0", got)
			}
			if got := tc.eng.EffectiveClientConfig(); got != (ClientRuntimeConfig{}) {
				t.Fatalf("EffectiveClientConfig = %+v, want zero", got)
			}
			if got := tc.eng.PendingFields(); got != nil {
				t.Fatalf("PendingFields = %v, want nil", got)
			}
		})
	}
}

func TestBT_ReloadValidateAndNormalize(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, "http://tracker.example/announce\n")
	}))
	defer srv.Client().CloseIdleConnections()
	defer srv.Close()

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.TrackerSubscribeURLs = []string{srv.URL + "/list.txt"}
	cfg.TrackerHTTPClient = srv.Client()
	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("ValidateConfig(valid): %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("ValidateConfig issued %d HTTP requests, want 0", hits.Load())
	}

	assertInvalidConfigsAndUpdates(t, cfg, srv.URL)

	engCfg := newLoopbackEngineConfig(fs, nil)
	engCfg.TrackerHTTPClient = srv.Client()
	eng, err := NewEngine(engCfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	pubCl, _, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	if pubCl.LocalPort() <= 0 {
		t.Fatalf("expected ephemeral LocalPort > 0, got %d", pubCl.LocalPort())
	}
	if got := eng.EffectiveClientConfig().ListenPort; got != 0 {
		t.Fatalf("EffectiveClientConfig().ListenPort = %d, want 0 (configured)", got)
	}

	mustUpdateConfig(t, "normalized no-op", eng, RuntimeConfigUpdate{
		Client: ClientRuntimeConfig{
			ListenPort:              0,
			NoDefaultPortForwarding: true,
			DisableIPv6:             true,
			PeerIDPrefix:            "",
			UserAgent:               "",
		},
		TrackerSubscribeURLs:   []string{},
		TrackerRefreshInterval: 0,
	}, nil, nil)
	assertClosedClient(t, "pubCl", pubCl.Closed(), false)

	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{
		Client:               ClientRuntimeConfig{ListenPort: 70000},
		TrackerSubscribeURLs: []string{srv.URL + "/should-not-start"},
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid UpdateConfig err = %v, want ErrInvalidConfig", err)
	}
	eng.mu.Lock()
	if eng.trackerSub != nil || eng.trackerURLs != nil || eng.publicClient != pubCl {
		eng.mu.Unlock()
		t.Fatal("invalid UpdateConfig mutated engine state")
	}
	eng.mu.Unlock()

	urlA := srv.URL + "/a"
	urlB := srv.URL + "/b"
	input := []string{urlA, urlB}
	base := defaultLoopbackRuntimeConfig()
	mustUpdateConfig(t, "[a,b]", eng, RuntimeConfigUpdate{Client: base, TrackerSubscribeURLs: input}, []string{keyBTTrackerSubscribeURLs}, nil)
	input[0] = "https://mutated.invalid/x"

	mustUpdateConfig(t, "[a,b] same after caller mutation", eng, RuntimeConfigUpdate{Client: base, TrackerSubscribeURLs: []string{urlA, urlB}}, nil, nil)
	mustUpdateConfig(t, "[b,a] reordered", eng, RuntimeConfigUpdate{Client: base, TrackerSubscribeURLs: []string{urlB, urlA}}, []string{keyBTTrackerSubscribeURLs}, nil)
	mustUpdateConfig(t, "[a,a] duplicate", eng, RuntimeConfigUpdate{Client: base, TrackerSubscribeURLs: []string{urlA, urlA}}, []string{keyBTTrackerSubscribeURLs}, nil)

	prevSub := currentTrackerSub(eng)
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{
		Client:               ClientRuntimeConfig{UserAgent: "NewUA/2", DisableIPv6: true},
		TrackerSubscribeURLs: []string{"ftp://bad.example/x"},
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("invalid URL update err = %v, want ErrInvalidConfig", err)
	}
	if currentTrackerSub(eng) != prevSub || eng.EffectiveClientConfig().UserAgent != DefaultUserAgent {
		t.Fatal("invalid update replaced trackerSub or mutated activeClientCfg")
	}

	if eng.cfg.UserAgent != DefaultUserAgent || eng.cfg.TrackerSubscribeURLs != nil {
		t.Fatalf("eng.cfg mutated: ua=%q urls=%v", eng.cfg.UserAgent, eng.cfg.TrackerSubscribeURLs)
	}
}

func TestBT_ReloadTrackerSubscriberLifecycle(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	trA := newLoopbackTracker(t)
	defer trA.Close()
	trB := newLoopbackTracker(t)
	defer trB.Close()

	var (
		mu       sync.Mutex
		requests []string
	)
	listSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.Path)
		mu.Unlock()
		switch r.URL.Path {
		case "/a":
			_, _ = io.WriteString(w, trA.URL("")+"\n")
		case "/b":
			_, _ = io.WriteString(w, trB.URL("")+"\n")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer listSrv.Client().CloseIdleConnections()
	defer listSrv.Close()

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.TrackerHTTPClient = listSrv.Client()
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	base := defaultLoopbackRuntimeConfig()

	mustUpdateConfig(t, "interval only", eng, RuntimeConfigUpdate{Client: base, TrackerRefreshInterval: 10 * time.Minute}, []string{keyBTTrackerRefreshInterval}, nil)
	if currentTrackerSub(eng) != nil {
		t.Fatal("expected nil trackerSub when URLs empty")
	}

	seedDir := mustTestDir(t, t.TempDir())
	pubBuilt := buildTestTorrent(t, fs, seedDir, "pub.bin", []seedFileSpec{{data: makeDeterministicPayload(16<<10, 1)}}, 16<<10, "", false)
	privBuilt := buildTestTorrent(t, fs, seedDir, "priv.bin", []seedFileSpec{{data: makeDeterministicPayload(16<<10, 2)}}, 16<<10, "", true)
	pubDir := mustTestDir(t, t.TempDir())
	privDir := mustTestDir(t, t.TempDir())

	pubCB := newRecordingCallbacks(fs, pubDir, pubDir, false)
	privCB := newRecordingCallbacks(fs, privDir, privDir, false)
	pubSess, err := eng.Start(context.Background(), makeTestBTTask(t, pubDir, algebraic.None[pathalgDirAlias](), task.StateResolving, pubBuilt.metaBlob, nil), defaultTestEffectiveOptions(), pubCB)
	if err != nil {
		t.Fatalf("Start(pub): %v", err)
	}
	defer func() { _ = pubSess.Cancel(context.Background()) }()
	privSess, err := eng.Start(context.Background(), makeTestBTTask(t, privDir, algebraic.None[pathalgDirAlias](), task.StateResolving, privBuilt.metaBlob, nil), defaultTestEffectiveOptions(), privCB)
	if err != nil {
		t.Fatalf("Start(priv): %v", err)
	}
	defer func() { _ = privSess.Cancel(context.Background()) }()

	waitMeta(t, "pub", pubCB)
	waitMeta(t, "priv", privCB)

	mustUpdateConfig(t, "add /a", eng, RuntimeConfigUpdate{
		Client:                 base,
		TrackerSubscribeURLs:   []string{listSrv.URL + "/a"},
		TrackerRefreshInterval: 10 * time.Minute,
	}, []string{keyBTTrackerSubscribeURLs}, nil)
	waitUntil(t, 5*time.Second, "trA cached", func() bool {
		return slices.Contains(eng.subscribedTrackers(), trA.URL(""))
	})
	trA.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool { return r.InfoHash == pubBuilt.infoHash })

	subA := currentTrackerSub(eng)
	mustUpdateConfig(t, "same /a", eng, RuntimeConfigUpdate{
		Client:                 base,
		TrackerSubscribeURLs:   []string{listSrv.URL + "/a"},
		TrackerRefreshInterval: 10 * time.Minute,
	}, nil, nil)
	if currentTrackerSub(eng) != subA {
		t.Fatal("no-op UpdateConfig rebuilt trackerSub")
	}

	mustUpdateConfig(t, "interval 20m", eng, RuntimeConfigUpdate{
		Client:                 base,
		TrackerSubscribeURLs:   []string{listSrv.URL + "/a"},
		TrackerRefreshInterval: 20 * time.Minute,
	}, []string{keyBTTrackerRefreshInterval}, nil)
	if sub20 := currentTrackerSub(eng); sub20 == nil || sub20 == subA || sub20.interval != 20*time.Minute {
		t.Fatal("interval change did not rebuild trackerSub with 20m")
	}

	mustUpdateConfig(t, "switch /b", eng, RuntimeConfigUpdate{
		Client:                 base,
		TrackerSubscribeURLs:   []string{listSrv.URL + "/b"},
		TrackerRefreshInterval: 20 * time.Minute,
	}, []string{keyBTTrackerSubscribeURLs}, nil)
	waitUntil(t, 5*time.Second, "trB cached", func() bool {
		return slices.Contains(eng.subscribedTrackers(), trB.URL(""))
	})
	trB.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool { return r.InfoHash == pubBuilt.infoHash })

	assertPublicAppendOnlyAndPrivateIsolated(t, pubSess.(*Session), privSess.(*Session), trA, trB, privBuilt.infoHash)

	if err := eng.StopTrackerSubscriber(); err != nil {
		t.Fatalf("StopTrackerSubscriber: %v", err)
	}
	if err := eng.StopTrackerSubscriber(); err != nil {
		t.Fatalf("StopTrackerSubscriber(idempotent): %v", err)
	}
	eng.mu.Lock()
	if eng.trackerSub != nil || !slices.Equal(eng.trackerURLs, []string{listSrv.URL + "/b"}) || eng.trackerRefreshInterval != 20*time.Minute {
		eng.mu.Unlock()
		t.Fatal("StopTrackerSubscriber did not stop sub or modified stored settings")
	}
	eng.mu.Unlock()

	mu.Lock()
	reqBefore := len(requests)
	mu.Unlock()

	mustUpdateConfig(t, "re-enable /b", eng, RuntimeConfigUpdate{
		Client:                 base,
		TrackerSubscribeURLs:   []string{listSrv.URL + "/b"},
		TrackerRefreshInterval: 20 * time.Minute,
	}, nil, nil)
	waitUntil(t, 5*time.Second, "re-enabled fetch", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(requests) > reqBefore
	})

	mustUpdateConfig(t, "clear", eng, RuntimeConfigUpdate{
		Client:                 base,
		TrackerSubscribeURLs:   nil,
		TrackerRefreshInterval: 20 * time.Minute,
	}, []string{keyBTTrackerSubscribeURLs}, nil)
	if got := eng.subscribedTrackers(); got != nil {
		t.Fatalf("subscribedTrackers after clear = %v, want nil", got)
	}
}

func assertPublicAppendOnlyAndPrivateIsolated(t *testing.T, pubSess, privSess *Session, trA, trB *loopbackTracker, privIH [20]byte) {
	t.Helper()
	pubSess.mu.RLock()
	_, hasA := pubSess.injectedSubTrackers[trA.URL("")]
	_, hasB := pubSess.injectedSubTrackers[trB.URL("")]
	pubSess.mu.RUnlock()
	if !hasA || !hasB {
		t.Fatalf("expected append-only injectedSubTrackers hasA=%v hasB=%v", hasA, hasB)
	}
	privSess.mu.RLock()
	privInjected := len(privSess.injectedSubTrackers)
	privSess.mu.RUnlock()
	if privInjected != 0 {
		t.Fatalf("private session received %d subscribed trackers, want 0", privInjected)
	}
	for _, rec := range append(trA.Records(), trB.Records()...) {
		if rec.InfoHash == privIH {
			t.Fatalf("private torrent announced to subscribed tracker: %+v", rec)
		}
	}
}

func TestBT_ReloadTrackerUAWhileActive(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	uaCh := make(chan string, 8)
	listSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case uaCh <- r.UserAgent():
		default:
		}
		_, _ = io.WriteString(w, "http://tracker.example/announce\n")
	}))
	defer listSrv.Client().CloseIdleConnections()
	defer listSrv.Close()

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.TrackerSubscribeURLs = []string{listSrv.URL + "/list"}
	cfg.TrackerHTTPClient = listSrv.Client()
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if got := <-uaCh; got != DefaultUserAgent {
		t.Fatalf("initial tracker UA = %q, want %q", got, DefaultUserAgent)
	}

	dummy := &Session{}
	if err := eng.registerSession(context.Background(), dummy); err != nil {
		t.Fatalf("registerSession: %v", err)
	}
	defer eng.unregisterSession(dummy)

	nextClient := defaultLoopbackRuntimeConfig()
	nextClient.UserAgent = "DesiredUA/2.5"
	res, err := eng.UpdateConfig(RuntimeConfigUpdate{
		Client:               nextClient,
		TrackerSubscribeURLs: []string{listSrv.URL + "/list"},
	})
	if err != nil {
		t.Fatalf("UpdateConfig(UA): %v", err)
	}
	assertReloadResult(t, "active UA", res, nil, []string{keyBTUserAgent})

	waitUntil(t, 5*time.Second, "trackerSub restarted with desired UA", func() bool {
		select {
		case ua := <-uaCh:
			return ua == "DesiredUA/2.5"
		default:
			return false
		}
	})
	if got := eng.EffectiveClientConfig().UserAgent; got != DefaultUserAgent {
		t.Fatalf("EffectiveClientConfig().UserAgent = %q, want %q", got, DefaultUserAgent)
	}
	if got := eng.activeUserAgent(); got != DefaultUserAgent {
		t.Fatalf("activeUserAgent() = %q, want %q", got, DefaultUserAgent)
	}
	if got := eng.PendingFields(); !slices.Equal(got, []string{keyBTUserAgent}) {
		t.Fatalf("PendingFields = %v, want [%s]", got, keyBTUserAgent)
	}
}

func TestBT_ReloadIdleAllFieldsAndBEP27Isolation(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	var activated atomic.Int32
	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.OnClientActivated = func() { activated.Add(1) }
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	oldPub, _, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	oldPriv, _, err := eng.getPrivateClient()
	if err != nil {
		t.Fatalf("getPrivateClient: %v", err)
	}

	next := ClientRuntimeConfig{
		ListenPort:   51413,
		EnableDHT:    true,
		EnablePEX:    true,
		EnableLPD:    true,
		PeerIDPrefix: "-KK0200-",
		UserAgent:    "Kakera/2.0",
		DisableIPv6:  false,
	}
	res, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: next})
	if err != nil {
		t.Fatalf("UpdateConfig(all 7): %v", err)
	}
	wantApplied := []string{
		keyBTEnableDHT,
		keyBTEnableLPD,
		keyBTEnablePEX,
		keyBTEnablePortForwarding,
		keyBTListenPort,
		keyBTPeerIDPrefix,
		keyBTUserAgent,
		keyNetworkIPPreference,
	}
	assertReloadResult(t, "all 7 idle", res, wantApplied, nil)
	if activated.Load() != 0 {
		t.Fatalf("OnClientActivated fired %d times inside UpdateConfig, want 0", activated.Load())
	}
	assertClosedClient(t, "oldPub", oldPub.Closed(), true)
	assertClosedClient(t, "oldPriv", oldPriv.Closed(), true)

	eng.mu.Lock()
	if eng.publicClient != nil || eng.privateClient != nil ||
		eng.publicPeers != nil || eng.privatePeers != nil ||
		eng.publicTrackerCompat != nil || eng.privateTrackerCompat != nil ||
		eng.publicCompliance != (clientComplianceSnapshot{}) ||
		eng.privateCompliance != (clientComplianceSnapshot{}) {
		eng.mu.Unlock()
		t.Fatal("detachClientsLocked did not clear clients, peers, compat bridges, and compliance snapshots")
	}
	pubCC, pubSnap, pubCompat := eng.buildPublicClientConfig(newPeerTracker(), next.ListenPort)
	privCC, privSnap, privCompat := eng.buildPrivateClientConfig(newPeerTracker(), 0)
	eng.mu.Unlock()
	defer pubCompat.Close()
	defer privCompat.Close()

	if pubCC.ListenPort != 51413 || pubCC.NoDHT || pubCC.DisablePEX || pubCC.LocalServiceDiscovery == nil ||
		!pubCC.LocalServiceDiscovery.Ip6 || pubCC.DisableIPv6 || pubCC.Bep20 != "-KK0200-" ||
		pubCC.HTTPUserAgent != "Kakera/2.0" || pubCC.ExtendedHandshakeClientVersion != "Kakera/2.0" ||
		pubSnap.noDHT || pubSnap.disablePEX || !pubSnap.enableLPD {
		t.Fatalf("public client config did not reflect all reloaded fields: cc=%+v snap=%+v", pubCC, pubSnap)
	}
	if !privCC.NoDHT || !privCC.DisablePEX || !privCC.NoDefaultPortForwarding ||
		privCC.LocalServiceDiscovery != nil || privCC.Extensions.GetBit(pp.ExtensionBitDht) ||
		!privSnap.noDHT || !privSnap.disablePEX || !privSnap.noDefaultPortForwarding ||
		privSnap.enableLPD || privSnap.dhtExtensionAdvertised {
		t.Fatalf("private client BEP-27 isolation violated after reload: cc=%+v snap=%+v", privCC, privSnap)
	}
	if privCC.Bep20 != "-KK0200-" || privCC.HTTPUserAgent != "Kakera/2.0" || privCC.DisableIPv6 {
		t.Fatalf("private client missed non-discovery reloaded fields: %+v", privCC)
	}

	next.ListenPort = 0
	next.DisableIPv6 = true
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: next}); err != nil {
		t.Fatalf("UpdateConfig(ephemeral): %v", err)
	}
	newPriv, _, err := eng.getPrivateClient()
	if err != nil {
		t.Fatalf("getPrivateClient(reloaded): %v", err)
	}
	if len(newPriv.DhtServers()) != 0 {
		t.Fatalf("reloaded privateClient has %d DHT servers, want 0", len(newPriv.DhtServers()))
	}
	pid := newPriv.PeerID()
	if got := string(pid[:8]); got != "-KK0200-" {
		t.Fatalf("reloaded privateClient PeerID prefix = %q, want -KK0200-", got)
	}
}

func TestBT_ReloadDiffMatrixAndOnIdle(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	var (
		idleCalls      atomic.Int32
		activatedCalls atomic.Int32
		eng            *Engine
	)
	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.OnIdle = func() {
		idleCalls.Add(1)
		assertLocksFree(t, eng, "OnIdle")
		if eng.ActiveSessionCount() != 0 {
			t.Errorf("OnIdle saw ActiveSessionCount != 0")
		}
		_ = eng.PendingFields()
		_ = eng.EffectiveClientConfig()
	}
	cfg.OnClientActivated = func() {
		activatedCalls.Add(1)
		assertLocksFree(t, eng, "OnClientActivated")
		_ = eng.EffectiveClientConfig()
		_ = eng.PendingFields()
	}
	var err error
	eng, err = NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	base := defaultLoopbackRuntimeConfig()

	t.Run("noop_when_next_equals_active_and_not_stale", func(t *testing.T) {
		assertUpdateReloadResult(t, eng, "(a)", base, nil, nil)
	})

	idleNil := base
	idleNil.EnablePEX = true
	t.Run("idle_nil_clients_apply_immediately", func(t *testing.T) {
		assertUpdateReloadResult(t, eng, "(e) idle nil", idleNil, []string{keyBTEnablePEX}, nil)
	})
	base = idleNil

	pubCl, _, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	s1 := &Session{isPrivate: true}
	s2 := &Session{isPrivate: true}
	mustRegisterReloadSession(t, eng, s1, "s1")
	mustRegisterReloadSession(t, eng, s2, "s2")

	stepD := base
	stepD.EnableDHT = true
	t.Run("private_session_defers_public_key", func(t *testing.T) {
		assertUpdateReloadResult(t, eng, "(d)/(e)", stepD, nil, []string{keyBTEnableDHT})
		assertPendingFieldsEqual(t, eng, "(d)/(e)", []string{keyBTEnableDHT})
	})

	stepF1 := stepD
	stepF1.PeerIDPrefix = "-KK0200-"
	t.Run("second_deferred_change_does_not_repeat_existing_pending", func(t *testing.T) {
		assertUpdateReloadResult(t, eng, "(f1)", stepF1, nil, []string{keyBTPeerIDPrefix})
		assertPendingFieldsEqual(t, eng, "(f1)", []string{keyBTEnableDHT, keyBTPeerIDPrefix})
	})

	stepF2 := stepF1
	stepF2.EnableDHT = false
	stepF2.UserAgent = "UA/2"
	t.Run("revert_one_pending_key_while_adding_another", func(t *testing.T) {
		assertUpdateReloadResult(t, eng, "(f2)", stepF2, []string{keyBTEnableDHT}, []string{keyBTUserAgent})
	})

	stepF3 := stepF2
	stepF3.UserAgent = "UA/3"
	t.Run("mutate_already_pending_key_reports_deferred", func(t *testing.T) {
		assertUpdateReloadResult(t, eng, "(f3)", stepF3, nil, []string{keyBTUserAgent})
	})

	t.Run("revert_all_pending_clears_without_closing_client", func(t *testing.T) {
		assertUpdateReloadResult(t, eng, "(b)", base, []string{keyBTPeerIDPrefix, keyBTUserAgent}, nil)
		assertPendingFieldsEqual(t, eng, "(b)", nil)
		assertClosedClient(t, "pubCl after (b)", pubCl.Closed(), false)
	})

	queued := base
	queued.PeerIDPrefix = "-KK0300-"
	queued.DisableIPv6 = false
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: queued}); err != nil {
		t.Fatalf("re-queue: %v", err)
	}
	if eng.RetireIfIdle() {
		t.Fatal("RetireIfIdle = true while 2 sessions active")
	}

	t.Run("on_idle_fires_once_on_one_to_zero_edge", func(t *testing.T) {
		assertOnIdleEdgeBehavior(t, eng, s1, s2, &idleCalls)
	})

	t.Run("idle_update_matching_pending_promotes_and_retires_client", func(t *testing.T) {
		assertIdleUpdatePromotesQueued(t, eng, queued, pubCl.Closed(), &activatedCalls)
	})
}

func assertUpdateReloadResult(t *testing.T, eng *Engine, label string, cfg ClientRuntimeConfig, wantApplied, wantDeferred []string) {
	t.Helper()
	res, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: cfg})
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	assertReloadResult(t, label, res, wantApplied, wantDeferred)
}

func assertPendingFieldsEqual(t *testing.T, eng *Engine, label string, want []string) {
	t.Helper()
	got := eng.PendingFields()
	if !slices.Equal(got, want) {
		t.Fatalf("PendingFields(%s) = %v, want %v", label, got, want)
	}
}

func mustRegisterReloadSession(t *testing.T, eng *Engine, s *Session, label string) {
	t.Helper()
	if err := eng.registerSession(context.Background(), s); err != nil {
		t.Fatalf("registerSession(%s): %v", label, err)
	}
}

func assertOnIdleEdgeBehavior(t *testing.T, eng *Engine, s1, s2 *Session, idleCalls *atomic.Int32) {
	t.Helper()
	eng.unregisterSession(s2)
	if idleCalls.Load() != 0 {
		t.Fatalf("OnIdle fired on 2->1 transition")
	}
	eng.unregisterSession(s1)
	eng.unregisterSession(s1)
	if idleCalls.Load() != 1 {
		t.Fatalf("OnIdle count = %d, want 1", idleCalls.Load())
	}
}

func assertIdleUpdatePromotesQueued(t *testing.T, eng *Engine, queued ClientRuntimeConfig, closedCh <-chan struct{}, activatedCalls *atomic.Int32) {
	t.Helper()
	assertUpdateReloadResult(t, eng, "(c) next==oldPending", queued, nil, nil)
	assertClosedClient(t, "pubCl after (c)", closedCh, true)
	if eng.EffectiveClientConfig() != queued || eng.PendingFields() != nil {
		t.Fatalf("(c) did not promote queued config: eff=%+v pending=%v", eng.EffectiveClientConfig(), eng.PendingFields())
	}
	if activatedCalls.Load() != 0 {
		t.Fatalf("OnClientActivated fired %d times during UpdateConfig", activatedCalls.Load())
	}
}

func TestBT_ReloadRetireIfIdleAndRegisterSessionPromotion(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	var (
		activated atomic.Int32
		eng       *Engine
	)
	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.OnClientActivated = func() {
		activated.Add(1)
		assertLocksFree(t, eng, "OnClientActivated")
	}
	var err error
	eng, err = NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if eng.RetireIfIdle() {
		t.Fatal("RetireIfIdle = true when not stale")
	}

	pubCl, _, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	next := defaultLoopbackRuntimeConfig()
	next.UserAgent = "RetiredUA/1"
	queueDeferredClientConfig(t, eng, next)

	if !eng.RetireIfIdle() || eng.RetireIfIdle() {
		t.Fatal("RetireIfIdle did not transition true -> false")
	}
	assertClosedClient(t, "pubCl", pubCl.Closed(), true)
	if eng.EffectiveClientConfig().UserAgent != "RetiredUA/1" || activated.Load() != 1 {
		t.Fatalf("after RetireIfIdle: ua=%q activated=%d", eng.EffectiveClientConfig().UserAgent, activated.Load())
	}

	next.UserAgent = "RetiredUA/2"
	queueDeferredClientConfig(t, eng, next)
	if !eng.RetireIfIdle() || activated.Load() != 2 || eng.EffectiveClientConfig().UserAgent != "RetiredUA/2" {
		t.Fatalf("RetireIfIdle(nil clients) failed: ua=%q activated=%d", eng.EffectiveClientConfig().UserAgent, activated.Load())
	}

	pubCl2, _, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	next.UserAgent = "PromotedOnStart/3"
	queueDeferredClientConfig(t, eng, next)

	s2 := &Session{}
	if err := eng.registerSession(context.Background(), s2); err != nil {
		t.Fatalf("registerSession(s2): %v", err)
	}
	defer eng.unregisterSession(s2)
	assertClosedClient(t, "pubCl2", pubCl2.Closed(), true)
	if eng.EffectiveClientConfig().UserAgent != "PromotedOnStart/3" || activated.Load() != 3 {
		t.Fatalf("after registerSession promotion: ua=%q activated=%d", eng.EffectiveClientConfig().UserAgent, activated.Load())
	}
	pubCl3, _, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient(new): %v", err)
	}
	if pubCl3 == pubCl2 {
		t.Fatal("expected new publicClient after deferred promotion")
	}

	block := make(chan struct{})
	eng.mu.Lock()
	eng.retiringDone = block
	eng.mu.Unlock()
	waitCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := eng.registerSession(waitCtx, &Session{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("registerSession(canceled during retire) err = %v, want context.Canceled", err)
	}
	eng.mu.Lock()
	eng.retiringDone = nil
	close(block)
	eng.mu.Unlock()
}

func TestBT_ReloadShutdownOrderingAndStoppedUA(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	tr := newLoopbackTracker(t)
	defer tr.Close()

	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	built := buildTestTorrent(t, fs, seedDir, "ua-check.bin", []seedFileSpec{{data: makeDeterministicPayload(16<<10, 7)}}, 16<<10, tr.URL(""), false)

	var idleCount atomic.Int32
	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.UserAgent = "InitUA/1.0"
	cfg.OnIdle = func() { idleCount.Add(1) }
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	c2 := defaultLoopbackRuntimeConfig()
	c2.UserAgent = "ActiveUA/2.0"
	if _, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: c2}); err != nil {
		t.Fatalf("UpdateConfig(UA2): %v", err)
	}

	cb := newRecordingCallbacks(fs, dlDir, dlDir, false)
	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	rawSess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	sess := rawSess.(*Session)

	started := tr.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.InfoHash == built.infoHash && r.Event != "stopped"
	})
	if started.UserAgent != "ActiveUA/2.0" {
		t.Fatalf("started announce UA = %q, want ActiveUA/2.0", started.UserAgent)
	}

	eng.mu.Lock()
	activeCl := eng.publicClient
	eng.mu.Unlock()

	sess.updateMu.Lock()
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		sess.updateMu.Unlock()
		t.Fatalf("NewNursery: %v", err)
	}
	pauseDone := make(chan error, 1)
	if err := nursery.Go(func(ctx context.Context) error {
		pauseDone <- sess.Pause(ctx)
		return nil
	}); err != nil {
		sess.updateMu.Unlock()
		t.Fatalf("nursery.Go: %v", err)
	}

	select {
	case <-sess.doneCh:
	case <-time.After(5 * time.Second):
		sess.updateMu.Unlock()
		t.Fatal("timeout waiting for s.run to exit")
	}

	if got := eng.ActiveSessionCount(); got != 1 {
		sess.updateMu.Unlock()
		t.Fatalf("ActiveSessionCount after s.run exit during shutdown = %d, want 1", got)
	}

	c3 := c2
	c3.UserAgent = "PendingUA/3.0"
	res, err := eng.UpdateConfig(RuntimeConfigUpdate{Client: c3})
	if err != nil {
		sess.updateMu.Unlock()
		t.Fatalf("UpdateConfig(UA3): %v", err)
	}
	assertReloadResult(t, "during shutdown", res, nil, []string{keyBTUserAgent})
	assertClosedClient(t, "activeCl during shutdown", activeCl.Closed(), false)

	sess.updateMu.Unlock()
	if err := <-pauseDone; err != nil {
		t.Fatalf("Pause: %v", err)
	}
	_ = nursery.Close()

	if eng.ActiveSessionCount() != 0 || idleCount.Load() != 1 {
		t.Fatalf("post-shutdown: active=%d idleCount=%d", eng.ActiveSessionCount(), idleCount.Load())
	}
	stopped := tr.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.InfoHash == built.infoHash && r.Event == "stopped"
	})
	if stopped.UserAgent != "ActiveUA/2.0" {
		t.Fatalf("stopped announce UA = %q, want ActiveUA/2.0 (cfg=%q pending=%q)", stopped.UserAgent, eng.cfg.UserAgent, c3.UserAgent)
	}

	tr2 := newLoopbackTracker(t)
	defer tr2.Close()
	built2 := buildTestTorrent(t, fs, seedDir, "ua-abort.bin", []seedFileSpec{{data: makeDeterministicPayload(16<<10, 8)}}, 16<<10, tr2.URL(""), false)
	magSess := newInitializingTestSession(eng, dlDir, &phaseInspectingCallbacks{}, nursery, defaultTestEffectiveOptions())
	pubCl, _, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	abortSpec := torrent.TorrentSpecFromMetaInfo(built2.metaInfo)
	abortSpec.DeferStorageOpen = true
	abortSpec.DisallowDataDownload = true
	abortSpec.DisallowDataUpload = true
	tor, _, err := pubCl.AddTorrentSpec(abortSpec)
	if err != nil {
		t.Fatalf("AddTorrentSpec: %v", err)
	}
	magSess.dropTorrentWithStoppedAnnounce(context.Background(), pubCl, tor, nil, []string{tr2.URL("")}, false)
	abortRec := tr2.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.InfoHash == built2.infoHash && r.Event == "stopped"
	})
	if abortRec.UserAgent != "ActiveUA/2.0" {
		t.Fatalf("dropTorrentWithStoppedAnnounce UA = %q, want ActiveUA/2.0", abortRec.UserAgent)
	}

	if !eng.RetireIfIdle() || eng.EffectiveClientConfig().UserAgent != "PendingUA/3.0" {
		t.Fatalf("RetireIfIdle failed: ua=%q", eng.EffectiveClientConfig().UserAgent)
	}
	assertClosedClient(t, "activeCl after RetireIfIdle", activeCl.Closed(), true)
}

func TestBT_ReloadCloseContextSynchronization(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	fetchStarted := make(chan struct{}, 4)
	releaseFetch := make(chan struct{})
	var fetchFinished atomic.Bool
	httpClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			select {
			case fetchStarted <- struct{}{}:
			default:
			}
			<-releaseFetch
			fetchFinished.Store(true)
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString("http://tracker.example/announce\n")),
				Header:     make(http.Header),
			}, nil
		}),
	}

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.TrackerSubscribeURLs = []string{"http://sub.example/a"}
	cfg.TrackerHTTPClient = httpClient
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	<-fetchStarted

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		close(releaseFetch)
		_ = eng.Close()
		t.Fatalf("NewNursery: %v", err)
	}
	updErrCh := make(chan error, 1)
	if err := nursery.Go(func(context.Context) error {
		_, err := eng.UpdateConfig(RuntimeConfigUpdate{
			Client:               defaultLoopbackRuntimeConfig(),
			TrackerSubscribeURLs: []string{"http://sub.example/b"},
		})
		updErrCh <- err
		return nil
	}); err != nil {
		close(releaseFetch)
		t.Fatalf("nursery.Go(upd): %v", err)
	}

	waitUntil(t, 5*time.Second, "UpdateConfig detaches oldSub", func() bool {
		eng.mu.Lock()
		defer eng.mu.Unlock()
		return eng.trackerSub == nil
	})

	closeDone := make(chan error, 1)
	if err := nursery.Go(func(ctx context.Context) error {
		closeDone <- eng.CloseContext(ctx)
		return nil
	}); err != nil {
		close(releaseFetch)
		t.Fatalf("nursery.Go(close): %v", err)
	}

	timer := time.NewTimer(30 * time.Millisecond)
	select {
	case err := <-closeDone:
		timer.Stop()
		close(releaseFetch)
		t.Fatalf("CloseContext returned early (%v) before oldSub.Close finished", err)
	case <-timer.C:
	}

	close(releaseFetch)
	if err := <-closeDone; err != nil {
		t.Fatalf("CloseContext: %v", err)
	}
	if !fetchFinished.Load() {
		t.Fatal("CloseContext returned before in-flight trackerSub fetch finished")
	}
	if err := <-updErrCh; !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("UpdateConfig err = %v, want ErrEngineClosed", err)
	}
	_ = nursery.Close()

	eng2, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine(2): %v", err)
	}
	barrier := make(chan struct{})
	eng2.mu.Lock()
	eng2.retiringDone = barrier
	eng2.mu.Unlock()

	nursery2, err := conc.NewNursery(context.Background())
	if err != nil {
		close(barrier)
		t.Fatalf("NewNursery(2): %v", err)
	}
	upd2Ch := make(chan error, 1)
	if err := nursery2.Go(func(context.Context) error {
		c := defaultLoopbackRuntimeConfig()
		c.UserAgent = "ShouldNotApply/9"
		_, err := eng2.UpdateConfig(RuntimeConfigUpdate{Client: c})
		upd2Ch <- err
		return nil
	}); err != nil {
		close(barrier)
		t.Fatalf("nursery2.Go(upd): %v", err)
	}
	waitUntil(t, 5*time.Second, "UpdateConfig acquires configMu", func() bool {
		if eng2.configMu.TryLock() {
			eng2.configMu.Unlock()
			return false
		}
		return true
	})

	close2Ch := make(chan error, 1)
	if err := nursery2.Go(func(ctx context.Context) error {
		close2Ch <- eng2.CloseContext(ctx)
		return nil
	}); err != nil {
		close(barrier)
		t.Fatalf("nursery2.Go(close): %v", err)
	}
	waitUntil(t, 5*time.Second, "CloseContext sets closed", func() bool { return eng2.closed.Load() })

	eng2.mu.Lock()
	eng2.retiringDone = nil
	close(barrier)
	eng2.mu.Unlock()

	if err := <-close2Ch; err != nil {
		t.Fatalf("CloseContext(2): %v", err)
	}
	if err := <-upd2Ch; !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("UpdateConfig(2) err = %v, want ErrEngineClosed", err)
	}
	eng2.mu.Lock()
	if eng2.activeClientCfg.UserAgent == "ShouldNotApply/9" || eng2.pendingClientCfg != nil || eng2.clientStale || eng2.retiringDone != nil {
		eng2.mu.Unlock()
		t.Fatal("UpdateConfig mutated state or installed retiringDone after CloseContext")
	}
	eng2.mu.Unlock()
	_ = nursery2.Close()
}

func TestBT_ReloadConcurrentStress(t *testing.T) {
	defer verifyNoLeaks(t)
	fs, _ := newReloadTestFS(t)

	listSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "http://127.0.0.1:1/announce\n")
	}))
	defer listSrv.Client().CloseIdleConnections()
	defer listSrv.Close()

	var engRef atomic.Pointer[Engine]
	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.TrackerHTTPClient = listSrv.Client()
	cfg.OnIdle = func() {
		if e := engRef.Load(); e != nil {
			_ = e.ActiveSessionCount()
		}
	}
	cfg.OnClientActivated = func() {
		if e := engRef.Load(); e != nil {
			_ = e.EffectiveClientConfig()
		}
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	engRef.Store(eng)

	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	built := buildTestTorrent(t, fs, seedDir, "stress.bin", []seedFileSpec{{data: makeDeterministicPayload(16<<10, 9)}}, 16<<10, "", false)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	err = conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		_ = n.Go(func(gCtx context.Context) error { return runReloadStressUpdates(gCtx, eng, listSrv.URL+"/list") })
		_ = n.Go(func(context.Context) error { return runReloadStressStopRetire(eng) })
		_ = n.Go(func(context.Context) error { return runReloadStressReaders(eng) })
		_ = n.Go(func(gCtx context.Context) error {
			return runReloadStressSessions(gCtx, t, eng, fs, dlDir, built.metaBlob)
		})
		_ = n.Go(func(gCtx context.Context) error {
			tm := time.NewTimer(15 * time.Millisecond)
			defer tm.Stop()
			select {
			case <-tm.C:
			case <-gCtx.Done():
			}
			return eng.CloseContext(gCtx)
		})
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent stress error: %v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("idempotent Close: %v", err)
	}
}

func runReloadStressUpdates(ctx context.Context, eng *Engine, listURL string) error {
	for i := range 20 {
		if ctx.Err() != nil {
			return nil
		}
		c := defaultLoopbackRuntimeConfig()
		c.UserAgent = "StressA/1"
		c.PeerIDPrefix = "-SA0100-"
		if i%2 == 1 {
			c.UserAgent = "StressB/2"
			c.PeerIDPrefix = "-SB0100-"
		}
		var urls []string
		if i%3 != 0 {
			urls = []string{listURL}
		}
		_, err := eng.UpdateConfig(RuntimeConfigUpdate{
			Client:                 c,
			TrackerSubscribeURLs:   urls,
			TrackerRefreshInterval: time.Duration(i+1) * time.Minute,
		})
		if err != nil && !errors.Is(err, ErrEngineClosed) {
			return err
		}
	}
	return nil
}

func runReloadStressStopRetire(eng *Engine) error {
	for range 20 {
		if err := eng.StopTrackerSubscriber(); err != nil && !errors.Is(err, ErrEngineClosed) {
			return err
		}
		_ = eng.RetireIfIdle()
	}
	return nil
}

func runReloadStressReaders(eng *Engine) error {
	for range 40 {
		_ = eng.subscribedTrackers()
		_ = eng.ActiveSessionCount()
		_ = eng.EffectiveClientConfig()
		_ = eng.PendingFields()
	}
	return nil
}

func runReloadStressSessions(ctx context.Context, t *testing.T, eng *Engine, fs ports.ScopedRootFS, dlDir pathalg.LocalDir, metaBlob []byte) error {
	for range 12 {
		if ctx.Err() != nil {
			return nil
		}
		tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, metaBlob, nil)
		sess, err := eng.Start(ctx, tk, defaultTestEffectiveOptions(), newRecordingCallbacks(fs, dlDir, dlDir, false))
		if err != nil {
			if errors.Is(err, ErrEngineClosed) || errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
		_ = sess.Cancel(ctx)
	}
	return nil
}
