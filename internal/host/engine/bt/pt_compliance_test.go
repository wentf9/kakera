package bt

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

func TestPTCompliance_PrivateTorrentZeroLeakAndStoppedAnnounce(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	const secretPasskey = "supersecretptpasskey987654"
	trackerURL := tracker.URL("passkey=" + secretPasskey)

	seedDir := mustTestDir(t, t.TempDir())
	downloadDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(48*1024, 0x33)
	built := buildTestTorrent(t, fs, seedDir, "private-release.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, trackerURL, true)

	_, _, cleanupSeeder := newLoopbackSeeder(t, fs, seedDir, built)
	defer cleanupSeeder()

	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	cfg := Config{
		FS:                      fs,
		Clock:                   sys.NewRealClock(),
		Logger:                  logger,
		ListenHost:              "127.0.0.1",
		ListenPort:              0,
		EnableDHT:               true,
		EnablePEX:               true,
		EnableLPD:               true,
		NoDefaultPortForwarding: false,
		DisableIPv6:             true,
		DisableUTP:              true,
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, downloadDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	cb := newRecordingCallbacks(fs, downloadDir, downloadDir, true)
	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 10.0

	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start(private): %v", err)
	}
	cb.bindSession(sess)

	cb.waitCompleted(t, 1, 20*time.Second)

	privPeerID := assertPrivateClientIsolated(t, eng)

	meta, ok := cb.lastMeta()
	if !ok || len(meta.Files) != 1 {
		t.Fatalf("expected 1 resolved file, got ok=%v files=%v", ok, meta.Files)
	}
	gotSum, gotSize := readScopedFileSHA256(t, fs, downloadDir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) {
		t.Fatalf("downloaded size = %d, want %d", gotSize, len(payload))
	}
	if gotSum != built.digests["private-release.bin"] {
		t.Fatalf("SHA-256 mismatch: got %x, want %x", gotSum, built.digests["private-release.bin"])
	}

	startedRec := tracker.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.Event == "started" && strings.HasPrefix(r.PeerID, DefaultPeerIDPrefix)
	})
	if startedRec.UserAgent != DefaultUserAgent {
		t.Fatalf("tracker User-Agent = %q, want %q", startedRec.UserAgent, DefaultUserAgent)
	}
	pauseCtx, pauseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pauseCancel()
	if err := sess.Pause(pauseCtx); err != nil {
		t.Fatalf("Session.Pause: %v", err)
	}
	stoppedOnPause := tracker.WaitForRecord(t, 2*time.Second, func(r trackerAnnounceRecord) bool {
		return r.Event == "stopped" && r.PeerID == privPeerID
	})
	if stoppedOnPause.Downloaded < int64(len(payload)) || stoppedOnPause.Left != 0 {
		t.Fatalf("stopped announce mismatch: downloaded=%d (want>=%d) left=%d (want=0)", stoppedOnPause.Downloaded, len(payload), stoppedOnPause.Left)
	}

	assertEngineCloseDeliversStopped(t, eng, fs, tracker, downloadDir, built.metaBlob, meta.Files, opts, privPeerID)

	logged := logBuf.String()
	if strings.Contains(logged, secretPasskey) {
		t.Fatal("raw PT tracker passkey leaked into slog output")
	}
	if !strings.Contains(logged, redact.Placeholder) {
		t.Fatalf("expected redacting slog handler to emit %s for tracker passkey logs", redact.Placeholder)
	}
}

func assertPrivateClientIsolated(t *testing.T, eng *Engine) string {
	t.Helper()
	eng.mu.Lock()
	pubCl := eng.publicClient
	privCl := eng.privateClient
	privComp := eng.privateCompliance
	eng.mu.Unlock()

	if pubCl != nil {
		t.Fatal("publicClient must NOT be initialized for a private=1 torrent")
	}
	if privCl == nil {
		t.Fatal("privateClient must be initialized for a private=1 torrent")
	}
	if !privComp.noDHT || !privComp.disablePEX || !privComp.noDefaultPortForwarding || privComp.enableLPD || privComp.dhtExtensionAdvertised {
		t.Fatalf("privateClient compliance flags violated: %+v", privComp)
	}
	if gotDHT := len(privCl.DhtServers()); gotDHT != 0 {
		t.Fatalf("privateClient must have 0 DHT servers, got %d", gotDHT)
	}
	rawPeerID := privCl.PeerID()
	privPeerID := string(rawPeerID[:])
	if !strings.HasPrefix(privPeerID, DefaultPeerIDPrefix) {
		t.Fatalf("privateClient PeerID %q does not start with %q", privPeerID, DefaultPeerIDPrefix)
	}
	return privPeerID
}

func assertEngineCloseDeliversStopped(
	t *testing.T,
	eng *Engine,
	fs ports.ScopedRootFS,
	tracker *loopbackTracker,
	downloadDir pathalg.LocalDir,
	metaBlob []byte,
	files []task.TaskFile,
	opts option.EffectiveTaskOptions,
	privPeerID string,
) {
	t.Helper()
	recordsBeforeClose := len(tracker.Records())
	seedTask := makeTestBTTask(t, downloadDir, algebraic.None[pathalgDirAlias](), task.StateSeeding, metaBlob, nil)
	seedTask.Files = files
	cb2 := newRecordingCallbacks(fs, downloadDir, downloadDir, false)
	if _, err := eng.Start(context.Background(), seedTask, opts, cb2); err != nil {
		t.Fatalf("Engine.Start(seeding): %v", err)
	}

	tracker.WaitForRecord(t, 5*time.Second, func(trackerAnnounceRecord) bool {
		return hasTrackerEventSince(tracker.Records(), recordsBeforeClose, "started", privPeerID)
	})
	if err := eng.Close(); err != nil {
		t.Fatalf("Engine.Close: %v", err)
	}
	if !hasTrackerEventSince(tracker.Records(), recordsBeforeClose, "stopped", privPeerID) {
		t.Fatalf("expected deterministic event=stopped on Engine.Close(), got records=%+v", tracker.Records()[recordsBeforeClose:])
	}
}

func hasTrackerEventSince(recs []trackerAnnounceRecord, since int, event, peerID string) bool {
	if len(recs) <= since {
		return false
	}
	for _, r := range recs[since:] {
		if r.Event == event && r.PeerID == peerID {
			return true
		}
	}
	return false
}

func TestPTCompliance_PrivateMagnetUpgradesFailClosedToPrivateClient(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	trackerURL := tracker.URL("passkey=magnetsecretkey123")

	seedDir := mustTestDir(t, t.TempDir())
	downloadDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(32*1024, 0x77)
	built := buildTestTorrent(t, fs, seedDir, "private-magnet.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, trackerURL, true)

	_, _, cleanupSeeder := newLoopbackSeeder(t, fs, seedDir, built)
	defer cleanupSeeder()

	cfg := newLoopbackEngineConfig(fs, nil)
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, downloadDir, algebraic.None[pathalgDirAlias](), task.StateResolving, nil, []string{built.magnetURI})
	cb := newRecordingCallbacks(fs, downloadDir, downloadDir, true)
	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 10.0

	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start(private magnet): %v", err)
	}
	cb.bindSession(sess)
	cb.waitCompleted(t, 1, 20*time.Second)

	eng.mu.Lock()
	privCl := eng.privateClient
	privComp := eng.privateCompliance
	pubCl := eng.publicClient
	eng.mu.Unlock()

	if privCl == nil {
		t.Fatal("expected private magnet to upgrade into privateClient")
	}
	if !privComp.noDHT || !privComp.disablePEX || len(privCl.DhtServers()) != 0 {
		t.Fatalf("privateClient isolation violated after magnet upgrade: %+v", privComp)
	}
	if pubCl != nil {
		if got := len(pubCl.Torrents()); got != 0 {
			t.Fatalf("publicClient still holds %d torrents after private magnet upgrade (must be 0)", got)
		}
		pubStats := pubCl.ConnStats()
		if got := pubStats.BytesReadUsefulData.Int64(); got != 0 {
			t.Fatalf("publicClient downloaded %d data bytes for a private magnet (must be 0)", got)
		}
		rawPubID := pubCl.PeerID()
		pubPeerID := string(rawPubID[:])
		tracker.WaitForRecord(t, 2*time.Second, func(r trackerAnnounceRecord) bool {
			return r.Event == "stopped" && r.PeerID == pubPeerID
		})
	}

	meta, ok := cb.lastMeta()
	if !ok || len(meta.Files) != 1 || len(meta.MetaBlob) == 0 {
		t.Fatalf("expected resolved MetaBlob and 1 file, got ok=%v files=%d blob=%d", ok, len(meta.Files), len(meta.MetaBlob))
	}
	gotSum, _ := readScopedFileSHA256(t, fs, downloadDir, meta.Files[0].RelPath)
	if gotSum != built.digests["private-magnet.bin"] {
		t.Fatalf("private magnet SHA-256 mismatch: got %x, want %x", gotSum, built.digests["private-magnet.bin"])
	}

	pauseCtx, pauseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pauseCancel()
	if err := sess.Pause(pauseCtx); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	rawPeerID := privCl.PeerID()
	privPeerID := string(rawPeerID[:])
	tracker.WaitForRecord(t, 2*time.Second, func(r trackerAnnounceRecord) bool {
		return r.Event == "stopped" && r.PeerID == privPeerID
	})
}

func TestPTCompliance_SetupFailureEmitsStoppedAnnounce(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	downloadDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(32*1024, 0x91)
	built := buildTestTorrent(t, fs, seedDir, "setup-fail.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL("passkey=setupfailsecret"), true)

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, downloadDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	cb := newRecordingCallbacks(fs, downloadDir, downloadDir, false)
	cb.onMetaErr = errors.New("simulated metadata persistence error")

	sess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}

	select {
	case errVal := <-cb.errCh:
		if errVal == nil {
			t.Fatal("expected non-nil OnError")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for OnError on setup failure")
	}

	eng.mu.Lock()
	privCl := eng.privateClient
	eng.mu.Unlock()
	if privCl == nil {
		t.Fatal("expected privateClient initialized")
	}
	rawPeerID := privCl.PeerID()
	privPeerID := string(rawPeerID[:])
	stoppedRec := tracker.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.Event == "stopped" && r.PeerID == privPeerID
	})
	if stoppedRec.Left != int64(len(payload)) {
		t.Fatalf("setup-failure stopped announce left = %d, want %d", stoppedRec.Left, len(payload))
	}
	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
}

func TestPTCompliance_SubscribedTrackersPublicOnlyNeverPrivate(t *testing.T) {
	defer verifyNoLeaks(t)

	assertTrackerListParserCaps(t)

	fs := osfs.NewScopedFS()
	ptTracker := newLoopbackTracker(t)
	defer ptTracker.Close()
	subTracker1 := newLoopbackTracker(t)
	defer subTracker1.Close()
	subTracker2 := newLoopbackTracker(t)
	defer subTracker2.Close()

	var fetchCount atomic.Int32
	listSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := fetchCount.Add(1)
		var b strings.Builder
		b.WriteString("# Public tracker subscription list\n\n")
		b.WriteString("ftp://invalid-scheme.example/announce\n")
		b.WriteString("udp://tracker.example.invalid:6969/announce\n")
		b.WriteString(subTracker1.URL("") + "\n")
		if n >= 2 {
			b.WriteString(subTracker2.URL("") + "\n")
		}
		_, _ = w.Write([]byte(b.String()))
	}))
	defer listSrv.Close()

	seedDir := mustTestDir(t, t.TempDir())
	pubDir := mustTestDir(t, t.TempDir())
	privDir := mustTestDir(t, t.TempDir())

	pubPayload := makeDeterministicPayload(32*1024, 0x51)
	pubBuilt := buildTestTorrent(t, fs, seedDir, "public-sub.bin", []seedFileSpec{
		{relPath: "", data: pubPayload},
	}, 16*1024, "", false)
	pubSeedBuilt := buildTestTorrent(t, fs, seedDir, "public-sub.bin", []seedFileSpec{
		{relPath: "", data: pubPayload},
	}, 16*1024, subTracker1.URL(""), false)
	_, _, cleanupPubSeeder := newLoopbackSeeder(t, fs, seedDir, pubSeedBuilt)
	defer cleanupPubSeeder()

	privPayload := makeDeterministicPayload(32*1024, 0x52)
	privBuilt := buildTestTorrent(t, fs, seedDir, "private-nosub.bin", []seedFileSpec{
		{relPath: "", data: privPayload},
	}, 16*1024, ptTracker.URL("passkey=ptsecret999"), true)
	_, _, cleanupPrivSeeder := newLoopbackSeeder(t, fs, seedDir, privBuilt)
	defer cleanupPrivSeeder()

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.TrackerSubscribeURLs = []string{listSrv.URL + "/trackers.txt"}
	cfg.TrackerRefreshInterval = 80 * time.Millisecond
	cfg.TrackerHTTPClient = listSrv.Client()
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 10.0

	privTask := makeTestBTTask(t, privDir, algebraic.None[pathalgDirAlias](), task.StateResolving, privBuilt.metaBlob, nil)
	privCB := newRecordingCallbacks(fs, privDir, privDir, true)
	privSess, err := eng.Start(context.Background(), privTask, opts, privCB)
	if err != nil {
		t.Fatalf("Engine.Start(private): %v", err)
	}
	privCB.bindSession(privSess)

	pubTask := makeTestBTTask(t, pubDir, algebraic.None[pathalgDirAlias](), task.StateResolving, pubBuilt.metaBlob, nil)
	pubCB := newRecordingCallbacks(fs, pubDir, pubDir, true)
	pubSess, err := eng.Start(context.Background(), pubTask, opts, pubCB)
	if err != nil {
		t.Fatalf("Engine.Start(public): %v", err)
	}
	pubCB.bindSession(pubSess)

	pubCB.waitCompleted(t, 1, 20*time.Second)
	privCB.waitCompleted(t, 1, 20*time.Second)

	subTracker2.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.InfoHash == pubBuilt.infoHash
	})

	pubMeta, ok := pubCB.lastMeta()
	if !ok || len(pubMeta.Files) != 1 {
		t.Fatalf("expected 1 resolved public file, got ok=%v files=%d", ok, len(pubMeta.Files))
	}
	gotPubSum, _ := readScopedFileSHA256(t, fs, pubDir, pubMeta.Files[0].RelPath)
	if gotPubSum != pubBuilt.digests["public-sub.bin"] {
		t.Fatalf("public SHA-256 mismatch: got %x, want %x", gotPubSum, pubBuilt.digests["public-sub.bin"])
	}

	for name, tr := range map[string]*loopbackTracker{"subTracker1": subTracker1, "subTracker2": subTracker2} {
		for _, rec := range tr.Records() {
			if rec.InfoHash == privBuilt.infoHash {
				t.Fatalf("CRITICAL PT VIOLATION: private=1 torrent announced to subscribed public tracker %s: %+v", name, rec)
			}
		}
	}
	if ps, ok := privSess.(*Session); ok {
		ps.applySubscribedTrackers([]string{subTracker1.URL(""), subTracker2.URL("")})
		ps.mu.RLock()
		injectedCnt := len(ps.injectedSubTrackers)
		ps.mu.RUnlock()
		if injectedCnt != 0 {
			t.Fatalf("private session recorded %d injected subscribed trackers, want 0", injectedCnt)
		}
	}

	pubCl, pubPeers, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	unresBuilt := buildTestTorrent(t, fs, seedDir, "unresolved-nosub.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(16*1024, 0x53)},
	}, 16*1024, "", false)
	unresTor := mustAddTestTorrent(t, pubCl, unresBuilt.metaInfo, true)
	defer unresTor.Drop()
	unresNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery(unresolved): %v", err)
	}
	defer func() { _ = unresNursery.Close() }()
	unresSess := newInitializingTestSession(eng, pubDir, &phaseInspectingCallbacks{}, unresNursery, defaultTestEffectiveOptions())
	unresSess.mu.Lock()
	unresSess.client = pubCl
	unresSess.peerTracker = pubPeers
	unresSess.tor = unresTor
	unresSess.layout = nil
	unresSess.isPrivate = false
	unresSess.mu.Unlock()
	unresSess.applySubscribedTrackers([]string{subTracker1.URL(""), subTracker2.URL("")})
	unresSess.mu.RLock()
	unresInjected := len(unresSess.injectedSubTrackers)
	unresSess.mu.RUnlock()
	if unresInjected != 0 {
		t.Fatalf("unresolved magnet (layout == nil) recorded %d injected subscribed trackers, want 0", unresInjected)
	}

	if err := pubSess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel(public): %v", err)
	}
	if err := privSess.Pause(context.Background()); err != nil {
		t.Fatalf("Pause(private): %v", err)
	}
}

func assertTrackerListParserCaps(t *testing.T) {
	t.Helper()
	sample := strings.Join([]string{
		"# comment line",
		"   ",
		"http://t1.example/announce",
		"https://t2.example/announce",
		"udp://t3.example:6969/announce",
		"http://t1.example/announce",
		"ftp://bad.example/announce",
		"http://bad\x00host/announce",
		"http:///no-host",
		"http://:8080/announce",
		"udp://:6969/announce",
		"not-a-url",
	}, "\r\n")
	got, err := parseTrackerList(strings.NewReader(sample))
	if err != nil {
		t.Fatalf("parseTrackerList(sample): %v", err)
	}
	want := []string{
		"http://t1.example/announce",
		"https://t2.example/announce",
		"udp://t3.example:6969/announce",
	}
	if len(got) != len(want) {
		t.Fatalf("parseTrackerList(sample) = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}

	t.Run("cap_at_max_subscribed_trackers", func(t *testing.T) {
		var many bytes.Buffer
		for i := range 700 {
			fmt.Fprintf(&many, "http://t%d.example/announce\n", i)
		}
		capped, err := parseTrackerList(&many)
		if err != nil {
			t.Fatalf("parseTrackerList(700): %v", err)
		}
		if len(capped) != maxSubscribedTrackers {
			t.Fatalf("parseTrackerList(700) len = %d, want %d", len(capped), maxSubscribedTrackers)
		}
	})

	t.Run("cap_body_ingestion_at_max_tracker_list_body_bytes", func(t *testing.T) {
		var huge bytes.Buffer
		commentLine1KiB := "#" + strings.Repeat("a", 1022) + "\n"
		linesPastCap := (maxTrackerListBodyBytes / len(commentLine1KiB)) + 2
		for range linesPastCap {
			huge.WriteString(commentLine1KiB)
		}
		huge.WriteString("http://past-2mib.example/announce\n")
		pastCap, err := parseTrackerList(&huge)
		if err != nil {
			t.Fatalf("parseTrackerList(huge): %v", err)
		}
		if len(pastCap) != 0 {
			t.Fatalf("parseTrackerList(>2MiB) leaked tracker past body cap: %v", pastCap)
		}
	})
}

func TestPTCompliance_AntiLeechExemptsPrivateClientAndIsolatesStrictTitForTat(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	downloadDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(48*1024, 0x71)
	built := buildTestTorrent(t, fs, seedDir, "private-antileech.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), true)

	_, _, cleanupSeeder := newLoopbackSeederWithIdentity(t, fs, seedDir, built, "-XL0012-", "XunLei 9")
	defer cleanupSeeder()

	alCfg := DefaultAntiLeechConfig()
	alCfg.Enabled = true
	alCfg.IgnorePrivateIPs = false
	alCfg.StrictTitForTat = true
	alCfg.BlockedCIDRs = []string{"127.0.0.1/32"}
	cfg := Config{
		FS:                      fs,
		Clock:                   sys.NewRealClock(),
		ListenHost:              "127.0.0.1",
		NoDefaultPortForwarding: true,
		DisableIPv6:             true,
		DisableUTP:              true,
		AntiLeech:               alCfg,
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if _, err := eng.ManualBanPeer(ManualBanRequest{Prefix: "127.0.0.1", TTL: time.Hour, Reason: "block-loopback"}); err != nil {
		t.Fatalf("ManualBanPeer: %v", err)
	}

	tk := makeTestBTTask(t, downloadDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	cb := newRecordingCallbacks(fs, downloadDir, downloadDir, true)
	sess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Engine.Start(private): %v", err)
	}
	cb.bindSession(sess)
	cb.waitCompleted(t, 1, 20*time.Second)

	_ = assertPrivateClientIsolated(t, eng)
	meta, ok := cb.lastMeta()
	if !ok || len(meta.Files) != 1 {
		t.Fatalf("expected 1 resolved file, got ok=%v files=%v", ok, meta.Files)
	}
	gotSum, gotSize := readScopedFileSHA256(t, fs, downloadDir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != built.digests["private-antileech.bin"] {
		t.Fatalf("private download mismatch: size=%d sum=%x", gotSize, gotSum)
	}

	if _, _, err := eng.getPublicClient(); err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	eng.mu.Lock()
	pubComp := eng.publicCompliance
	privComp := eng.privateCompliance
	eng.mu.Unlock()
	if !pubComp.disableAggressiveUpload {
		t.Fatalf("expected publicClient disableAggressiveUpload=true")
	}
	if privComp.disableAggressiveUpload {
		t.Fatalf("expected privateClient disableAggressiveUpload=false")
	}
	if err := sess.Pause(context.Background()); err != nil {
		t.Fatalf("Pause(private): %v", err)
	}
}
