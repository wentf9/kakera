package bt

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/anacrolix/torrent"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type antiLeechTestTimer struct {
	ch chan time.Time
}

func (t *antiLeechTestTimer) C() <-chan time.Time      { return t.ch }
func (t *antiLeechTestTimer) Stop() bool               { return true }
func (t *antiLeechTestTimer) Reset(time.Duration) bool { return true }

type antiLeechClockWithTimer struct {
	*manualClock
}

func (c antiLeechClockWithTimer) NewTimer(time.Duration) ports.Timer {
	return &antiLeechTestTimer{ch: make(chan time.Time)}
}

func newLoopbackSeederWithIdentity(
	t *testing.T,
	fs ports.ScopedRootFS,
	seedDir pathalgDirAlias,
	built builtTestTorrent,
	peerIDPrefix string,
	clientVersion string,
) (*torrent.Client, *torrent.Torrent, func()) {
	t.Helper()
	return newLoopbackPeerWithIdentity(t, fs, seedDir, built, peerIDPrefix, clientVersion, true)
}

func newLoopbackPeerWithIdentity(
	t *testing.T,
	fs ports.ScopedRootFS,
	seedDir pathalgDirAlias,
	built builtTestTorrent,
	peerIDPrefix string,
	clientVersion string,
	allowUpload bool,
) (*torrent.Client, *torrent.Torrent, func()) {
	t.Helper()
	cc := torrent.NewDefaultClientConfig()
	cc.DefaultStorage = disabledStorageClient{}
	cc.Slogger = slog.New(slog.DiscardHandler)
	cc.ListenHost = func(string) string { return "127.0.0.1" }
	cc.ListenPort = 0
	cc.NoDHT = true
	cc.DisablePEX = true
	cc.NoDefaultPortForwarding = true
	cc.DisableWebtorrent = true
	cc.DisableIPv6 = true
	cc.DisableUTP = true
	cc.Seed = true
	cc.AlwaysWantConns = !allowUpload
	cc.Bep20 = peerIDPrefix
	cc.ExtendedHandshakeClientVersion = clientVersion

	cl, err := torrent.NewClient(cc)
	if err != nil {
		t.Fatalf("torrent.NewClient(seeder): %v", err)
	}
	opts := defaultTestEffectiveOptions()
	layout, err := buildTorrentLayout(&built.info, opts, nil, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		cl.Close()
		t.Fatalf("buildTorrentLayout(seeder): %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), fs, seedDir, seedDir, layout, true, nil)
	spec := torrent.TorrentSpecFromMetaInfo(built.metaInfo)
	spec.Storage = st
	spec.DisallowDataDownload = true
	spec.DisallowDataUpload = !allowUpload
	tor, _, err := cl.AddTorrentSpec(spec)
	if err != nil {
		_ = st.Close()
		cl.Close()
		t.Fatalf("seeder.AddTorrentSpec: %v", err)
	}
	<-tor.GotInfo()
	verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer verifyCancel()
	if err := tor.VerifyDataContext(verifyCtx); err != nil {
		tor.Drop()
		_ = st.Close()
		cl.Close()
		t.Fatalf("seeder.VerifyDataContext: %v", err)
	}
	cleanup := func() {
		tor.Drop()
		_ = st.Close()
		cl.Close()
	}
	return cl, tor, cleanup
}

func TestAntiLeechLoopbackPeerIDAndClientNameBan(t *testing.T) {
	defer verifyNoLeaks(t)
	runCase := func(t *testing.T, peerIDPrefix, clientVersion string, wantReason BanReason) {
		fs := osfs.NewScopedFS()
		tracker := newLoopbackTracker(t)
		defer tracker.Close()
		seedDir := mustTestDir(t, t.TempDir())
		dlDir := mustTestDir(t, t.TempDir())
		built := buildTestTorrent(t, fs, seedDir, "public-leech.bin", []seedFileSpec{
			{relPath: "", data: makeDeterministicPayload(32*1024, 0x41)},
		}, 16*1024, tracker.URL(""), false)
		seederCl, _, cleanupSeeder := newLoopbackPeerWithIdentity(t, fs, seedDir, built, peerIDPrefix, clientVersion, false)
		defer cleanupSeeder()

		alCfg := DefaultAntiLeechConfig()
		alCfg.Enabled = true
		alCfg.IgnorePrivateIPs = false
		alCfg.StrictTitForTat = true
		eng, err := NewEngine(Config{
			FS:                      fs,
			Clock:                   sys.NewRealClock(),
			ListenHost:              "127.0.0.1",
			NoDefaultPortForwarding: true,
			DisableIPv6:             true,
			DisableUTP:              true,
			AntiLeech:               alCfg,
		})
		if err != nil {
			t.Fatalf("NewEngine: %v", err)
		}
		defer func() { _ = eng.Close() }()

		tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
		cb := newRecordingCallbacks(fs, dlDir, dlDir, true)
		sess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
		if err != nil {
			t.Fatalf("Engine.Start: %v", err)
		}
		defer func() { _ = sess.Cancel(context.Background()) }()
		waitCondition(t, 5*time.Second, "public torrent registered", func() bool {
			eng.mu.Lock()
			cl := eng.publicClient
			eng.mu.Unlock()
			if cl == nil {
				return false
			}
			tor, ok := cl.Torrent(built.infoHash)
			if !ok {
				return false
			}
			tor.AddPeers([]torrent.PeerInfo{{Addr: stubRemoteAddr("127.0.0.1:" + strconv.Itoa(seederCl.LocalPort()))}})
			return true
		})

		waitCondition(t, 10*time.Second, "ban recorded for "+string(wantReason), func() bool {
			m := eng.AntiLeechMetrics()
			if wantReason == BanReasonPeerID {
				return m.BansPeerID >= 1
			}
			return m.BansClientName >= 1
		})

		snap := eng.AntiLeechBans()
		if len(snap.Bans) != 1 || snap.Bans[0].Prefix != "127.0.0.1/32" || snap.Bans[0].Reason != wantReason {
			t.Fatalf("unexpected ban snapshot: %+v", snap)
		}
		if wantReason == BanReasonClientName && snap.Bans[0].ClientName != clientVersion {
			t.Fatalf("ClientName = %q, want %q", snap.Bans[0].ClientName, clientVersion)
		}
		if _, blocked := eng.antiLeech.Lookup(net.ParseIP("127.0.0.1")); !blocked {
			t.Fatalf("expected 127.0.0.1 blocked by IPBlocklist")
		}
		eng.mu.Lock()
		pubComp := eng.publicCompliance
		pubCl := eng.publicClient
		eng.mu.Unlock()
		if !pubComp.disableAggressiveUpload {
			t.Fatalf("expected publicClient disableAggressiveUpload=true")
		}
		beforeBlocked := eng.AntiLeechMetrics().BlockedConnectionsTotal
		if tor, ok := pubCl.Torrent(built.infoHash); ok {
			tor.AddPeers([]torrent.PeerInfo{{Addr: stubRemoteAddr("127.0.0.1:" + strconv.Itoa(seederCl.LocalPort()))}})
		}
		waitCondition(t, 5*time.Second, "blocked reconnect counter", func() bool {
			return eng.AntiLeechMetrics().BlockedConnectionsTotal > beforeBlocked
		})
	}
	t.Run("peer_id", func(t *testing.T) { runCase(t, "-XL0012-", "NormalClient/1.0", BanReasonPeerID) })
	t.Run("client_name", func(t *testing.T) { runCase(t, "-UT3550-", "XunLei 9", BanReasonClientName) })
}

func assertInvalidEngineAntiLeech(t *testing.T, e *Engine) {
	t.Helper()
	if snap := e.AntiLeechBans(); snap.Enabled || len(snap.Bans) != 0 {
		t.Fatalf("invalid engine AntiLeechBans = %+v", snap)
	}
	if _, err := e.ManualBanPeer(ManualBanRequest{Prefix: "203.0.113.1"}); !errors.Is(err, ErrInvalidEngine) {
		t.Fatalf("invalid engine ManualBanPeer err = %v", err)
	}
	if _, err := e.UnbanPeer("203.0.113.1"); !errors.Is(err, ErrInvalidEngine) {
		t.Fatalf("invalid engine UnbanPeer err = %v", err)
	}
	if e.ClearAntiLeechBans() != 0 || e.AntiLeechMetrics().ActiveBans != 0 {
		t.Fatalf("invalid engine clear/metrics must be zero")
	}
}

func TestAntiLeechHotReloadLifecycleAndConcurrency(t *testing.T) {
	defer verifyNoLeaks(t)
	var zeroEng Engine
	var nilEng *Engine
	assertInvalidEngineAntiLeech(t, &zeroEng)
	assertInvalidEngineAntiLeech(t, nilEng)

	fs := osfs.NewScopedFS()
	clk := antiLeechClockWithTimer{manualClock: newManualClock(time.Unix(10_000, 0))}
	eng, err := NewEngine(Config{FS: fs, Clock: clk, ListenHost: "127.0.0.1", NoDefaultPortForwarding: true, DisableIPv6: true, DisableUTP: true})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	initialGuard := eng.antiLeech

	upd := RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: DefaultAntiLeechConfig()}
	upd.AntiLeech.Enabled = true
	upd.AntiLeech.StrictTitForTat = true
	res, err := eng.UpdateConfig(upd)
	if err != nil {
		t.Fatalf("UpdateConfig enable idle: %v", err)
	}
	if !slices.Contains(res.Applied, keyBTAntiLeechEnabled) || len(res.DeferredUntilIdle) != 0 {
		t.Fatalf("unexpected idle enable result: %+v", res)
	}
	if _, err := eng.ManualBanPeer(ManualBanRequest{Prefix: "203.0.113.77", TTL: time.Minute}); err != nil {
		t.Fatalf("ManualBanPeer before publicClient: %v", err)
	}
	clk.Advance(time.Minute)
	if len(eng.AntiLeechBans().Bans) != 0 {
		t.Fatalf("expected lazy expiry before publicClient")
	}

	upd.AntiLeech.Enabled = false
	if _, err := eng.UpdateConfig(upd); err != nil {
		t.Fatalf("disable: %v", err)
	}
	assertActiveAntiLeechReload(t, eng, initialGuard, upd)
	assertAllowlistDisableAndCloseRace(t, eng, upd)
}

func assertActiveAntiLeechReload(t *testing.T, eng *Engine, initialGuard *antiLeechGuard, upd RuntimeConfigUpdate) {
	t.Helper()
	fakeSess := &Session{}
	if err := eng.registerSession(context.Background(), fakeSess); err != nil {
		t.Fatalf("registerSession: %v", err)
	}
	upd.AntiLeech.StrictTitForTat = false
	res, err := eng.UpdateConfig(upd)
	if err != nil || !slices.Contains(res.Applied, keyBTAntiLeechStrictTitForTat) || len(res.DeferredUntilIdle) != 0 {
		t.Fatalf("disabled strict_tit_for_tat toggle = (%+v, %v)", res, err)
	}
	upd.AntiLeech.Enabled = true
	upd.AntiLeech.StrictTitForTat = true
	res, err = eng.UpdateConfig(upd)
	if err != nil {
		t.Fatalf("active enable: %v", err)
	}
	assertDisjointKeys(t, res)
	if !slices.Contains(res.Applied, keyBTAntiLeechEnabled) || !slices.Contains(res.DeferredUntilIdle, keyBTAntiLeechStrictTitForTat) {
		t.Fatalf("unexpected active enable result: %+v", res)
	}
	if pf := eng.PendingFields(); !slices.Equal(pf, []string{keyBTAntiLeechStrictTitForTat}) {
		t.Fatalf("PendingFields = %v, want [strict_tit_for_tat]", pf)
	}
	if _, err := eng.ManualBanPeer(ManualBanRequest{Prefix: "203.0.113.88", TTL: time.Hour}); err != nil {
		t.Fatalf("ManualBanPeer active: %v", err)
	}
	upd.AntiLeech.StrictTitForTat = false
	res, err = eng.UpdateConfig(upd)
	if err != nil || len(res.DeferredUntilIdle) != 0 || countKey(res.Applied, keyBTAntiLeechStrictTitForTat) != 1 || eng.PendingFields() != nil {
		t.Fatalf("revert strict_tit_for_tat = (%+v, %v) pending=%v", res, err, eng.PendingFields())
	}
	upd.AntiLeech.StrictTitForTat = true
	if _, err := eng.UpdateConfig(upd); err != nil {
		t.Fatalf("re-defer: %v", err)
	}
	eng.unregisterSession(fakeSess)
	if !eng.RetireIfIdle() {
		t.Fatalf("expected RetireIfIdle=true")
	}
	if eng.antiLeech != initialGuard || len(eng.AntiLeechBans().Bans) != 1 {
		t.Fatalf("RetireIfIdle must preserve guard and active bans")
	}
	upd.AntiLeech.StrictTitForTat = false
	res, err = eng.UpdateConfig(upd)
	if err != nil || countKey(res.Applied, keyBTAntiLeechStrictTitForTat) != 1 {
		t.Fatalf("idle strict_tit_for_tat result = (%+v, %v)", res, err)
	}
}

func assertAllowlistDisableAndCloseRace(t *testing.T, eng *Engine, upd RuntimeConfigUpdate) {
	t.Helper()
	upd.AntiLeech.Enabled = true
	upd.AntiLeech.StrictTitForTat = false
	upd.AntiLeech.AllowedCIDRs = []string{"203.0.113.88/32"}
	if _, err := eng.UpdateConfig(upd); err != nil {
		t.Fatalf("widen allowlist: %v", err)
	}
	if len(eng.AntiLeechBans().Bans) != 0 {
		t.Fatalf("allowlist widening must prune matching ban")
	}
	if _, err := eng.ManualBanPeer(ManualBanRequest{Prefix: "203.0.113.99", TTL: time.Hour}); err != nil {
		t.Fatalf("ban 99: %v", err)
	}
	upd.AntiLeech.Enabled = false
	if _, err := eng.UpdateConfig(upd); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if _, blocked := eng.antiLeech.Lookup(net.ParseIP("203.0.113.99")); blocked {
		t.Fatalf("Lookup must return false when disabled")
	}

	closeCtx, closeCancel := context.WithCancel(context.Background())
	defer closeCancel()
	_ = conc.RunWait(closeCtx, func(runCtx context.Context, n *conc.Nursery) error {
		_ = n.Go(func(context.Context) error {
			for i := range 20 {
				u := upd
				u.AntiLeech.Enabled = i%2 == 0
				_, _ = eng.UpdateConfig(u)
			}
			return nil
		})
		if err := eng.CloseContext(runCtx); err != nil {
			t.Fatalf("CloseContext: %v", err)
		}
		return nil
	})
	if _, err := eng.ManualBanPeer(ManualBanRequest{Prefix: "203.0.113.1"}); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("closed ManualBanPeer err = %v", err)
	}
	if _, err := eng.UnbanPeer("203.0.113.1"); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("closed UnbanPeer err = %v", err)
	}
	if eng.ClearAntiLeechBans() != 0 || eng.AntiLeechMetrics().ActiveBans != 0 || len(eng.AntiLeechBans().Bans) != 0 {
		t.Fatalf("closed engine must return zero snapshot/metrics/clear")
	}
}

func TestAntiLeechLogOnlyToBanLiveSweep(t *testing.T) {
	defer verifyNoLeaks(t)
	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	built := buildTestTorrent(t, fs, seedDir, "sweep-leech.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(32*1024, 0x52)},
	}, 16*1024, tracker.URL(""), false)
	seederCl, _, cleanupSeeder := newLoopbackPeerWithIdentity(t, fs, seedDir, built, "-XL0012-", "Normal/1.0", false)
	defer cleanupSeeder()

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.Mode = AntiLeechModeLogOnly
	alCfg.IgnorePrivateIPs = false
	eng, err := NewEngine(Config{
		FS:                      fs,
		Clock:                   sys.NewRealClock(),
		ListenHost:              "127.0.0.1",
		NoDefaultPortForwarding: true,
		DisableIPv6:             true,
		DisableUTP:              true,
		AntiLeech:               alCfg,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()
	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	cb := newRecordingCallbacks(fs, dlDir, dlDir, true)
	sess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	defer func() { _ = sess.Cancel(context.Background()) }()
	waitCondition(t, 5*time.Second, "public torrent registered", func() bool {
		eng.mu.Lock()
		cl := eng.publicClient
		eng.mu.Unlock()
		if cl == nil {
			return false
		}
		tor, ok := cl.Torrent(built.infoHash)
		if !ok {
			return false
		}
		tor.AddPeers([]torrent.PeerInfo{{Addr: stubRemoteAddr("127.0.0.1:" + strconv.Itoa(seederCl.LocalPort()))}})
		return true
	})

	waitCondition(t, 10*time.Second, "log_only observed peer_id", func() bool {
		return eng.AntiLeechMetrics().ObservedPeerID >= 1
	})
	if len(eng.AntiLeechBans().Bans) != 0 {
		t.Fatalf("log_only must not insert bans")
	}
	if len(sess.Peers()) == 0 {
		t.Fatalf("expected active peer connection before log_only->ban sweep")
	}
	upd := RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg}
	upd.AntiLeech.Mode = AntiLeechModeBan
	if _, err := eng.UpdateConfig(upd); err != nil {
		t.Fatalf("UpdateConfig log_only->ban: %v", err)
	}
	waitCondition(t, 10*time.Second, "live sweep ban after log_only->ban", func() bool {
		return eng.AntiLeechMetrics().BansPeerID >= 1 && len(eng.AntiLeechBans().Bans) == 1 && len(sess.Peers()) == 0
	})
}

func TestAntiLeechRunDownloadPhaseStallPause(t *testing.T) {
	defer verifyNoLeaks(t)
	fs := osfs.NewScopedFS()
	clk := antiLeechClockWithTimer{manualClock: newManualClock(time.Unix(20_000, 0))}
	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	eng, err := NewEngine(Config{FS: fs, Clock: clk, ListenHost: "127.0.0.1", NoDefaultPortForwarding: true, DisableIPv6: true, DisableUTP: true, AntiLeech: alCfg})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	seedDir := mustTestDir(t, t.TempDir())
	pubBuilt := buildTestTorrent(t, fs, seedDir, "stall-pub.bin", []seedFileSpec{{relPath: "", data: makeDeterministicPayload(16*1024, 0x11)}}, 16*1024, "", false)
	pubCl, _, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	pubTor := mustAddTestTorrent(t, pubCl, pubBuilt.metaInfo, true)
	defer pubTor.Drop()
	privBuilt := buildTestTorrent(t, fs, seedDir, "stall-priv.bin", []seedFileSpec{{relPath: "", data: makeDeterministicPayload(16*1024, 0x22)}}, 16*1024, "", true)
	privCl, _, err := eng.getPrivateClient()
	if err != nil {
		t.Fatalf("getPrivateClient: %v", err)
	}
	privTor := mustAddTestTorrent(t, privCl, privBuilt.metaInfo, true)
	defer privTor.Drop()

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()
	sess := newInitializingTestSession(eng, seedDir, &phaseInspectingCallbacks{}, nursery, defaultTestEffectiveOptions())
	sess.mu.Lock()
	sess.tor = pubTor
	sess.isPrivate = false
	sess.lastReadBytes = 50 << 20
	sess.lastSentBytes = 500 << 20
	sess.mu.Unlock()

	var paused bool
	var stallIH [20]byte
	var hasIH bool
	ctx := context.Background()
	sess.syncDownloadStallUpload(ctx, &paused, &stallIH, &hasIH)
	if paused || eng.AntiLeechMetrics().StallPausesTotal != 0 {
		t.Fatalf("baseline sample must not pause upload")
	}

	clk.Advance(10 * time.Minute)
	sess.mu.Lock()
	sess.lastSentBytes = 564 << 20
	sess.mu.Unlock()
	sess.syncDownloadStallUpload(ctx, &paused, &stallIH, &hasIH)
	if !paused || eng.AntiLeechBans().StallPausedCount != 1 || eng.AntiLeechMetrics().StallPausesTotal != 1 {
		t.Fatalf("expected stall pause active: paused=%v snap=%+v metrics=%+v", paused, eng.AntiLeechBans(), eng.AntiLeechMetrics())
	}

	sess.mu.Lock()
	sess.lastReadBytes = 51 << 20
	sess.mu.Unlock()
	sess.syncDownloadStallUpload(ctx, &paused, &stallIH, &hasIH)
	if paused || eng.AntiLeechBans().StallPausedCount != 0 {
		t.Fatalf("useful download must resume upload")
	}

	for _, mode := range []string{"log_only", "stall_off", "disabled"} {
		clk.Advance(10 * time.Minute)
		sess.mu.Lock()
		sess.lastSentBytes += 64 << 20
		sess.mu.Unlock()
		sess.syncDownloadStallUpload(ctx, &paused, &stallIH, &hasIH)
		if !paused {
			t.Fatalf("expected re-stall before %s", mode)
		}
		upd := RuntimeConfigUpdate{Client: eng.EffectiveClientConfig(), AntiLeech: alCfg}
		switch mode {
		case "log_only":
			upd.AntiLeech.Mode = AntiLeechModeLogOnly
		case "stall_off":
			upd.AntiLeech.StallUploadPauseEnabled = false
		case "disabled":
			upd.AntiLeech.Enabled = false
		}
		if _, err := eng.UpdateConfig(upd); err != nil {
			t.Fatalf("UpdateConfig(%s): %v", mode, err)
		}
		sess.syncDownloadStallUpload(ctx, &paused, &stallIH, &hasIH)
		if paused {
			t.Fatalf("%s must resume upload", mode)
		}
		upd.AntiLeech = alCfg
		if _, err := eng.UpdateConfig(upd); err != nil {
			t.Fatalf("restore after %s: %v", mode, err)
		}
	}

	sess.mu.Lock()
	sess.tor = privTor
	sess.isPrivate = true
	sess.mu.Unlock()
	var privPaused bool
	var privIH [20]byte
	var privHasIH bool
	sess.syncDownloadStallUpload(ctx, &privPaused, &privIH, &privHasIH)
	if privPaused || privHasIH {
		t.Fatalf("private session must not track stall state")
	}

	sess.mu.Lock()
	sess.tor = pubTor
	sess.isPrivate = false
	sess.mu.Unlock()
	runCtx, runCancel := context.WithCancel(context.Background())
	_ = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		_ = n.Go(func(context.Context) error {
			waitCondition(t, 5*time.Second, "runDownloadPhase stall baseline", func() bool {
				eng.antiLeech.mu.Lock()
				_, tracked := eng.antiLeech.stalls[[20]byte(pubTor.InfoHash())]
				eng.antiLeech.mu.Unlock()
				return tracked
			})
			runCancel()
			return nil
		})
		_ = sess.runDownloadPhase(runCtx)
		return nil
	})
	eng.antiLeech.mu.Lock()
	_, stillTracked := eng.antiLeech.stalls[[20]byte(pubTor.InfoHash())]
	eng.antiLeech.mu.Unlock()
	if stillTracked {
		t.Fatalf("expected runDownloadPhase defer to clean up stall state")
	}
}

func assertDisjointKeys(t *testing.T, res UpdateResult) {
	t.Helper()
	for _, k := range res.Applied {
		if slices.Contains(res.DeferredUntilIdle, k) {
			t.Fatalf("Applied and DeferredUntilIdle overlap on %q: %+v", k, res)
		}
	}
}

func countKey(keys []string, target string) int {
	n := 0
	for _, k := range keys {
		if k == target {
			n++
		}
	}
	return n
}
