package bt

import (
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"golang.org/x/time/rate"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

const uploadLimitTrackerWaitTimeout = 15 * time.Second

func TestBT_UploadRateLimiterConfigAndBurstInvariant(t *testing.T) {
	defer verifyNoLeaks(t)

	assertUploadRateLimiterBurstCases(t)
	assertEngineGlobalUploadLimitConfig(t)
}

func TestUploadRateBurstBytesForAndClamp(t *testing.T) {
	defer verifyNoLeaks(t)

	clampCases := []struct {
		name string
		in   int
		want int
	}{
		{name: "negative", in: -1, want: maxUploadPeerRequestBytes},
		{name: "zero", in: 0, want: maxUploadPeerRequestBytes},
		{name: "below_floor", in: 16 << 10, want: maxUploadPeerRequestBytes},
		{name: "exact_floor", in: maxUploadPeerRequestBytes, want: maxUploadPeerRequestBytes},
		{name: "mid_range", in: 128 << 10, want: 128 << 10},
		{name: "exact_cap", in: maxUploadBurstBytes, want: maxUploadBurstBytes},
		{name: "above_cap", in: 1 << 20, want: maxUploadBurstBytes},
		{name: "max_int", in: math.MaxInt, want: maxUploadBurstBytes},
	}
	for _, tc := range clampCases {
		t.Run("clamp_"+tc.name, func(t *testing.T) {
			if got := clampUploadBurstBytes(tc.in); got != tc.want {
				t.Fatalf("clampUploadBurstBytes(%d) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}

	now := time.Now()
	burstForCases := []struct {
		name      string
		bps       int64
		requested int
		want      int
	}{
		{name: "unlimited_zero_default", bps: 0, requested: 0, want: maxUploadPeerRequestBytes},
		{name: "unlimited_zero_custom_ignored", bps: 0, requested: 192 << 10, want: maxUploadPeerRequestBytes},
		{name: "negative_rate", bps: -4096, requested: 192 << 10, want: maxUploadPeerRequestBytes},
		{name: "positive_low_default", bps: 16 << 10, requested: 0, want: maxUploadPeerRequestBytes},
		{name: "positive_low_custom_below_floor", bps: 16 << 10, requested: 32 << 10, want: maxUploadPeerRequestBytes},
		{name: "positive_low_custom_mid", bps: 16 << 10, requested: 128 << 10, want: 128 << 10},
		{name: "positive_low_custom_above_cap", bps: 16 << 10, requested: 512 << 10, want: maxUploadBurstBytes},
		{name: "positive_mid_default", bps: 192 << 10, requested: 0, want: 192 << 10},
		{name: "positive_mid_negative_custom_uses_bps", bps: 192 << 10, requested: -10, want: 192 << 10},
		{name: "positive_high_default_capped", bps: 4 << 20, requested: 0, want: maxUploadBurstBytes},
		{name: "positive_max_int64_no_overflow", bps: math.MaxInt64, requested: 0, want: maxUploadBurstBytes},
		{name: "positive_max_int64_custom_mid", bps: math.MaxInt64, requested: 96 << 10, want: 96 << 10},
		{name: "positive_max_int64_custom_max_int", bps: math.MaxInt64, requested: math.MaxInt, want: maxUploadBurstBytes},
	}
	for _, tc := range burstForCases {
		t.Run("burstFor_"+tc.name, func(t *testing.T) {
			got := uploadRateBurstBytesFor(tc.bps, tc.requested)
			if got != tc.want {
				t.Fatalf("uploadRateBurstBytesFor(%d, %d) = %d, want %d", tc.bps, tc.requested, got, tc.want)
			}
			if got < maxUploadPeerRequestBytes || got > maxUploadBurstBytes {
				t.Fatalf("burst %d outside [%d, %d]", got, maxUploadPeerRequestBytes, maxUploadBurstBytes)
			}
			lim := rate.NewLimiter(rate.Inf, got)
			if tc.bps > 0 {
				lim.SetLimit(rate.Limit(tc.bps))
			}
			res := lim.ReserveN(now, maxUploadPeerRequestBytes)
			if !res.OK() {
				t.Fatalf("ReserveN(%d) returned !OK() for bps=%d burst=%d", maxUploadPeerRequestBytes, tc.bps, got)
			}
			res.CancelAt(now)
		})
	}
}

func assertUploadRateLimiterBurstCases(t *testing.T) {
	t.Helper()
	now := time.Now()
	cases := []struct {
		name      string
		bps       int64
		wantLimit rate.Limit
		wantBurst int
	}{
		{name: "unlimited_zero", bps: 0, wantLimit: rate.Inf, wantBurst: maxUploadPeerRequestBytes},
		{name: "negative_clamped_unlimited", bps: -1024, wantLimit: rate.Inf, wantBurst: maxUploadPeerRequestBytes},
		{name: "tiny_1bps_burst_floor", bps: 1, wantLimit: rate.Limit(1), wantBurst: maxUploadPeerRequestBytes},
		{name: "low_16kib_burst_floor", bps: 16 << 10, wantLimit: rate.Limit(16 << 10), wantBurst: maxUploadPeerRequestBytes},
		{name: "exact_64kib_floor", bps: 64 << 10, wantLimit: rate.Limit(64 << 10), wantBurst: maxUploadPeerRequestBytes},
		{name: "mid_128kib_passthrough", bps: 128 << 10, wantLimit: rate.Limit(128 << 10), wantBurst: 128 << 10},
		{name: "exact_256kib_cap", bps: 256 << 10, wantLimit: rate.Limit(256 << 10), wantBurst: maxUploadBurstBytes},
		{name: "high_1mib_capped", bps: 1 << 20, wantLimit: rate.Limit(1 << 20), wantBurst: maxUploadBurstBytes},
		{name: "max_int64_no_overflow", bps: math.MaxInt64, wantLimit: rate.Limit(math.MaxInt64), wantBurst: maxUploadBurstBytes},
	}

	lim := newUploadRateLimiter(0)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertLimiterMatchesAndReserves(t, newUploadRateLimiter(tc.bps), now, tc.bps, tc.wantLimit, tc.wantBurst)
			setUploadRateLimiter(lim, tc.bps)
			assertLimiterMatchesAndReserves(t, lim, now, tc.bps, tc.wantLimit, tc.wantBurst)
		})
	}
}

func assertLimiterMatchesAndReserves(t *testing.T, lim *rate.Limiter, now time.Time, bps int64, wantLimit rate.Limit, wantBurst int) {
	t.Helper()
	if lim.Limit() != wantLimit || lim.Burst() != wantBurst {
		t.Fatalf("upload limiter(%d) = (limit=%v, burst=%d), want (limit=%v, burst=%d)",
			bps, lim.Limit(), lim.Burst(), wantLimit, wantBurst)
	}
	res := lim.ReserveN(now, maxUploadPeerRequestBytes)
	if !res.OK() {
		t.Fatalf("upload limiter(%d).ReserveN(%d) returned !OK()", bps, maxUploadPeerRequestBytes)
	}
	res.CancelAt(now)
}

func assertEngineGlobalUploadLimitConfig(t *testing.T) {
	t.Helper()
	var zeroEng Engine
	if err := zeroEng.SetGlobalUploadLimit(32 << 10); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("zero Engine.SetGlobalUploadLimit err = %v, want ErrEngineClosed", err)
	}

	fs := osfs.NewScopedFS()
	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	if err := eng.SetGlobalUploadLimit(-1); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("SetGlobalUploadLimit(-1) err = %v, want ports.ErrInvalidArgument", err)
	}
	if err := eng.SetGlobalUploadLimit(16 << 10); err != nil {
		t.Fatalf("SetGlobalUploadLimit(16 KiB): %v", err)
	}
	if eng.globalUploadLimiter.Limit() != rate.Limit(16<<10) || eng.globalUploadLimiter.Burst() != maxUploadPeerRequestBytes {
		t.Fatalf("globalUploadLimiter = (%v, %d), want (%v, %d)",
			eng.globalUploadLimiter.Limit(), eng.globalUploadLimiter.Burst(), rate.Limit(16<<10), maxUploadPeerRequestBytes)
	}

	pubCC, _, pubCompat := eng.buildPublicClientConfig(newPeerTracker(), 0)
	defer pubCompat.Close()
	privCC, privSnap, privCompat := eng.buildPrivateClientConfig(newPeerTracker(), 0)
	defer privCompat.Close()
	if pubCC.UploadRateLimiter != eng.globalUploadLimiter || privCC.UploadRateLimiter != eng.globalUploadLimiter {
		t.Fatal("public and private ClientConfigs must share the exact same Engine.globalUploadLimiter pointer")
	}
	if pubCC.MaxAllocPeerRequestDataPerConn != maxUploadPeerRequestBytes || privCC.MaxAllocPeerRequestDataPerConn != maxUploadPeerRequestBytes {
		t.Fatalf("MaxAllocPeerRequestDataPerConn = (pub=%d, priv=%d), want %d for both",
			pubCC.MaxAllocPeerRequestDataPerConn, privCC.MaxAllocPeerRequestDataPerConn, maxUploadPeerRequestBytes)
	}
	if !privSnap.noDHT || !privSnap.disablePEX || !privSnap.noDefaultPortForwarding || privSnap.enableLPD || privSnap.dhtExtensionAdvertised {
		t.Fatalf("privateClient BEP-27 isolation flags violated: %+v", privSnap)
	}

	if err := eng.SetGlobalUploadLimit(0); err != nil {
		t.Fatalf("SetGlobalUploadLimit(0): %v", err)
	}
	if eng.globalUploadLimiter.Limit() != rate.Inf || eng.globalUploadLimiter.Burst() != maxUploadPeerRequestBytes {
		t.Fatalf("reset globalUploadLimiter = (%v, %d), want (Inf, %d)",
			eng.globalUploadLimiter.Limit(), eng.globalUploadLimiter.Burst(), maxUploadPeerRequestBytes)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := eng.SetGlobalUploadLimit(32 << 10); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("closed Engine.SetGlobalUploadLimit err = %v, want ErrEngineClosed", err)
	}
}

func TestBT_PerTaskUploadLimitThrottlingAndHotUpdate(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	leechDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(384*1024, 0xD1)
	built := buildTestTorrent(t, fs, seedDir, "task-ul-limit.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	ulLow, err := option.NewByteRate(16 << 10)
	if err != nil {
		t.Fatalf("NewByteRate(16 KiB): %v", err)
	}
	opts := defaultTestEffectiveOptions()
	opts.MaxUploadLimit = ulLow
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	sess := startDirectSeedingSession(t, eng, fs, seedDir, "task-ul-limit.bin", built, opts)
	defer func() { _ = sess.Cancel(context.Background()) }()
	tracker.WaitForRecord(t, uploadLimitTrackerWaitTimeout, func(r trackerAnnounceRecord) bool {
		return r.Event == "started" && r.InfoHash == built.infoHash
	})

	leech := startLoopbackLeecher(t, fs, leechDir, built, "-LT0100-")
	defer leech.Close()

	leech.waitBytesAtLeast(t, 16<<10, 10*time.Second)

	if err := sys.NewRealClock().Sleep(context.Background(), 600*time.Millisecond); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	throttledBytes := leech.tor.BytesCompleted()
	if throttledBytes >= int64(len(payload)) || throttledBytes > 224<<10 {
		t.Fatalf("per-task 16 KiB/s upload cap did not throttle: leecher got %d / %d bytes", throttledBytes, len(payload))
	}

	optsUnlim := opts.Clone()
	optsUnlim.MaxUploadLimit = option.UnlimitedByteRate()
	if err := sess.UpdateOptions(ports.SessionUpdate{Options: optsUnlim}); err != nil {
		t.Fatalf("UpdateOptions(unlimited upload): %v", err)
	}

	gotSum := leech.waitCompleteAndSHA256(t, 15*time.Second)
	if wantSum := sha256.Sum256(payload); gotSum != wantSum {
		t.Fatalf("SHA-256 mismatch after unthrottling: got %x, want %x", gotSum, wantSum)
	}
}

func TestBT_GlobalUploadLimitThrottlingAndHotUpdate(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	leechDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(384*1024, 0xD2)
	built := buildTestTorrent(t, fs, seedDir, "global-ul-limit.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if err := eng.SetGlobalUploadLimit(32 << 10); err != nil {
		t.Fatalf("SetGlobalUploadLimit(32 KiB): %v", err)
	}

	opts := defaultTestEffectiveOptions()
	opts.MaxUploadLimit = option.UnlimitedByteRate()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	sess := startDirectSeedingSession(t, eng, fs, seedDir, "global-ul-limit.bin", built, opts)
	defer func() { _ = sess.Cancel(context.Background()) }()
	tracker.WaitForRecord(t, uploadLimitTrackerWaitTimeout, func(r trackerAnnounceRecord) bool {
		return r.Event == "started" && r.InfoHash == built.infoHash
	})

	leech := startLoopbackLeecher(t, fs, leechDir, built, "-LG0100-")
	defer leech.Close()

	leech.waitBytesAtLeast(t, 16<<10, 10*time.Second)

	if err := eng.SetGlobalUploadLimit(16 << 10); err != nil {
		t.Fatalf("SetGlobalUploadLimit(16 KiB): %v", err)
	}
	if err := sys.NewRealClock().Sleep(context.Background(), 600*time.Millisecond); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	throttledBytes := leech.tor.BytesCompleted()
	if throttledBytes >= int64(len(payload)) || throttledBytes > 256<<10 {
		t.Fatalf("global upload cap did not throttle: leecher got %d / %d bytes", throttledBytes, len(payload))
	}

	if err := eng.SetGlobalUploadLimit(0); err != nil {
		t.Fatalf("SetGlobalUploadLimit(0): %v", err)
	}
	gotSum := leech.waitCompleteAndSHA256(t, 15*time.Second)
	if wantSum := sha256.Sum256(payload); gotSum != wantSum {
		t.Fatalf("SHA-256 mismatch after global unthrottle: got %x, want %x", gotSum, wantSum)
	}
}

func TestBT_SharedGlobalUploadLimitAcrossPublicAndPrivateClients(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	pubTracker := newLoopbackTracker(t)
	defer pubTracker.Close()
	privTracker := newLoopbackTracker(t)
	defer privTracker.Close()

	pubSeedDir := mustTestDir(t, t.TempDir())
	privSeedDir := mustTestDir(t, t.TempDir())
	pubLeechDir := mustTestDir(t, t.TempDir())
	privLeechDir := mustTestDir(t, t.TempDir())

	pubPayload := makeDeterministicPayload(384*1024, 0xE1)
	privPayload := makeDeterministicPayload(384*1024, 0xE2)
	pubBuilt := buildTestTorrent(t, fs, pubSeedDir, "shared-pub.bin", []seedFileSpec{
		{relPath: "", data: pubPayload},
	}, 16*1024, pubTracker.URL(""), false)
	privBuilt := buildTestTorrent(t, fs, privSeedDir, "shared-priv.bin", []seedFileSpec{
		{relPath: "", data: privPayload},
	}, 16*1024, privTracker.URL("passkey=sharedprivsecret"), true)

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if err := eng.SetGlobalUploadLimit(32 << 10); err != nil {
		t.Fatalf("SetGlobalUploadLimit(32 KiB): %v", err)
	}

	opts := defaultTestEffectiveOptions()
	opts.MaxUploadLimit = option.UnlimitedByteRate()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	pubSess := startDirectSeedingSession(t, eng, fs, pubSeedDir, "shared-pub.bin", pubBuilt, opts)
	defer func() { _ = pubSess.Cancel(context.Background()) }()
	privSess := startDirectSeedingSession(t, eng, fs, privSeedDir, "shared-priv.bin", privBuilt, opts)
	defer func() { _ = privSess.Cancel(context.Background()) }()

	pubTracker.WaitForRecord(t, uploadLimitTrackerWaitTimeout, func(r trackerAnnounceRecord) bool {
		return r.Event == "started" && r.InfoHash == pubBuilt.infoHash
	})
	privTracker.WaitForRecord(t, uploadLimitTrackerWaitTimeout, func(r trackerAnnounceRecord) bool {
		return r.Event == "started" && r.InfoHash == privBuilt.infoHash
	})

	eng.mu.Lock()
	pubCl := eng.publicClient
	privCl := eng.privateClient
	privComp := eng.privateCompliance
	eng.mu.Unlock()
	if pubCl == nil || privCl == nil || pubCl == privCl {
		t.Fatalf("expected distinct initialized publicClient & privateClient (pub=%v priv=%v)", pubCl != nil, privCl != nil)
	}
	if !privComp.noDHT || !privComp.disablePEX || !privComp.noDefaultPortForwarding || privComp.enableLPD || len(privCl.DhtServers()) != 0 {
		t.Fatalf("privateClient isolation violated while sharing globalUploadLimiter: %+v", privComp)
	}

	pubLeech := startLoopbackLeecher(t, fs, pubLeechDir, pubBuilt, "-LP0100-")
	defer pubLeech.Close()
	privLeech := startLoopbackLeecher(t, fs, privLeechDir, privBuilt, "-LR0100-")
	defer privLeech.Close()

	pubLeech.waitBytesAtLeast(t, 16<<10, 10*time.Second)
	privLeech.waitBytesAtLeast(t, 16<<10, 10*time.Second)

	if err := sys.NewRealClock().Sleep(context.Background(), 500*time.Millisecond); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	pubDone := pubLeech.tor.BytesCompleted()
	privDone := privLeech.tor.BytesCompleted()
	combined := pubDone + privDone
	if pubDone >= int64(len(pubPayload)) || privDone >= int64(len(privPayload)) || combined >= int64(len(pubPayload)) {
		t.Fatalf("shared global upload cap violated across public+private clients: pub=%d priv=%d combined=%d (single payload=%d)",
			pubDone, privDone, combined, len(pubPayload))
	}

	if err := eng.SetGlobalUploadLimit(0); err != nil {
		t.Fatalf("SetGlobalUploadLimit(0): %v", err)
	}
	gotPub := pubLeech.waitCompleteAndSHA256(t, 15*time.Second)
	gotPriv := privLeech.waitCompleteAndSHA256(t, 15*time.Second)
	if want := sha256.Sum256(pubPayload); gotPub != want {
		t.Fatalf("public SHA-256 mismatch: got %x, want %x", gotPub, want)
	}
	if want := sha256.Sum256(privPayload); gotPriv != want {
		t.Fatalf("private SHA-256 mismatch: got %x, want %x", gotPriv, want)
	}
}

func startDirectSeedingSession(
	t *testing.T,
	eng *Engine,
	fs ports.ScopedRootFS,
	seedDir pathalg.LocalDir,
	fileName string,
	built builtTestTorrent,
	opts option.EffectiveTaskOptions,
) ports.ProtocolSession {
	t.Helper()
	tk := makeTestBTTask(t, seedDir, algebraic.None[pathalgDirAlias](), task.StateSeeding, built.metaBlob, nil)
	dest, err := pathalg.LocalRootedDestFromComponentsFor(fs.LocalPathFlavor(), fileName)
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor(%s): %v", fileName, err)
	}
	tk.Files = []task.TaskFile{{
		Index:    0,
		RelPath:  dest,
		Length:   built.info.TotalLength(),
		Selected: true,
	}}
	cb := newRecordingCallbacks(fs, seedDir, seedDir, false)
	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start(seeding %s): %v", fileName, err)
	}
	return sess
}

type loopbackLeecherHandle struct {
	fs       ports.ScopedRootFS
	leechDir pathalg.LocalDir
	cl       *torrent.Client
	st       *scopedTorrentStorage
	tor      *torrent.Torrent
	layout   *torrentLayout
}

func startLoopbackLeecher(
	t *testing.T,
	fs ports.ScopedRootFS,
	leechDir pathalg.LocalDir,
	built builtTestTorrent,
	peerPrefix string,
) *loopbackLeecherHandle {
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
	cc.Bep20 = peerPrefix

	cl, err := torrent.NewClient(cc)
	if err != nil {
		t.Fatalf("torrent.NewClient(leecher): %v", err)
	}
	layout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		cl.Close()
		t.Fatalf("buildTorrentLayout(leecher): %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), fs, leechDir, leechDir, layout, false, nil)
	spec := torrent.TorrentSpecFromMetaInfo(built.metaInfo)
	spec.Storage = st
	tor, _, err := cl.AddTorrentSpec(spec)
	if err != nil {
		_ = st.Close()
		cl.Close()
		t.Fatalf("leecher.AddTorrentSpec: %v", err)
	}
	<-tor.GotInfo()
	tor.DownloadAll()
	return &loopbackLeecherHandle{
		fs:       fs,
		leechDir: leechDir,
		cl:       cl,
		st:       st,
		tor:      tor,
		layout:   layout,
	}
}

func (h *loopbackLeecherHandle) Close() {
	if h == nil {
		return
	}
	if h.tor != nil {
		h.tor.Drop()
	}
	if h.st != nil {
		_ = h.st.Close()
	}
	if h.cl != nil {
		h.cl.Close()
	}
}

func (h *loopbackLeecherHandle) waitBytesAtLeast(t *testing.T, want int64, timeout time.Duration) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for h.tor.BytesCompleted() < want {
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for leecher bytes >= %d (got %d)", want, h.tor.BytesCompleted())
		default:
			if err := sys.NewRealClock().Sleep(context.Background(), 20*time.Millisecond); err != nil {
				t.Fatalf("sleep: %v", err)
			}
		}
	}
}

func (h *loopbackLeecherHandle) waitCompleteAndSHA256(t *testing.T, timeout time.Duration) [32]byte {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	select {
	case <-h.tor.Complete().On():
	case <-deadline.C:
		t.Fatalf("timed out waiting for leecher completion (missing=%d)", h.tor.BytesMissing())
	}
	if err := h.st.SyncAndReleaseForFinalize(); err != nil {
		t.Fatalf("SyncAndReleaseForFinalize: %v", err)
	}
	partDest, err := h.layout.taskFiles[0].RelPath.WithSuffix(DefaultPartSuffix)
	if err != nil {
		t.Fatalf("WithSuffix: %v", err)
	}
	gotSum, _ := readScopedFileSHA256(t, h.fs, h.leechDir, partDest)
	return gotSum
}
