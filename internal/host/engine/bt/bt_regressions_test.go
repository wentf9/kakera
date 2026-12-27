package bt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/disk"
	"github.com/wentf9/kakera/internal/host/sys"
)

func TestBT_GlobalDownloadLimitThrottlingAndHotUncap(t *testing.T) {
	defer verifyNoLeaks(t)

	var zeroEng Engine
	if err := zeroEng.SetGlobalDownloadLimiter(nil); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("zero Engine.SetGlobalDownloadLimiter err = %v, want ErrEngineClosed", err)
	}

	fs := osfs.NewScopedFS()
	clk := sys.NewRealClock()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()

	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(384*1024, 0xA4)
	built := buildTestTorrent(t, fs, seedDir, "global-dl-limit.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	_, _, stopSeeder := newLoopbackSeeder(t, fs, seedDir, built)
	defer stopSeeder()

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	globalLim := newByteRateLimiter(clk, 32<<10)
	if err := eng.SetGlobalDownloadLimiter(globalLim); err != nil {
		t.Fatalf("SetGlobalDownloadLimiter: %v", err)
	}

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	opts := defaultTestEffectiveOptions()
	opts.MaxDownloadLimit = option.UnlimitedByteRate()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	cb := newRecordingCallbacks(fs, dlDir, dlDir, true)
	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	cb.bindSession(sess)
	defer func() { _ = sess.Cancel(context.Background()) }()

	waitCondition(t, 10*time.Second, "first piece downloaded", func() bool {
		snap, _ := sess.Snapshot()
		return snap.CompletedLength >= 16<<10
	})

	if err := clk.Sleep(context.Background(), 500*time.Millisecond); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	snap, _ := sess.Snapshot()
	if snap.CompletedLength >= int64(len(payload)) || snap.CompletedLength > 224<<10 {
		t.Fatalf("global 32 KiB/s download cap did not throttle BT: completed=%d / %d",
			snap.CompletedLength, len(payload))
	}

	globalLim.SetLimit(0)
	cb.waitCompleted(t, 1, 15*time.Second)

	gotSum, _ := readScopedFileSHA256(t, fs, dlDir, mustTestDest(t, fs.LocalPathFlavor(), "global-dl-limit.bin"))
	if wantSum := sha256.Sum256(payload); gotSum != wantSum {
		t.Fatalf("SHA-256 mismatch after global download uncap: got %x, want %x", gotSum, wantSum)
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := eng.SetGlobalDownloadLimiter(globalLim); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("closed Engine.SetGlobalDownloadLimiter err = %v, want ErrEngineClosed", err)
	}
}

func TestByteRateLimiter_SetLimitWakesBlockedWaitersImmediately(t *testing.T) {
	defer verifyNoLeaks(t)

	clk := sys.NewRealClock()
	lim := newByteRateLimiter(clk, 1024)

	if err := lim.WaitN(context.Background(), defaultRateBurstBytes); err != nil {
		t.Fatalf("initial burst WaitN: %v", err)
	}

	started := time.Now()
	waitErrCh := make(chan error, 1)
	err := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(gCtx context.Context) error {
			waitErrCh <- lim.WaitN(gCtx, defaultRateBurstBytes)
			return nil
		}); gErr != nil {
			return gErr
		}
		if sErr := clk.Sleep(ctx, 30*time.Millisecond); sErr != nil {
			return sErr
		}
		lim.SetLimit(0)
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	if wErr := <-waitErrCh; wErr != nil {
		t.Fatalf("WaitN returned unexpected error after SetLimit(0): %v", wErr)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("WaitN did not wake promptly on SetLimit(0): elapsed=%v", elapsed)
	}

	lim2 := newByteRateLimiter(clk, 32<<10)
	if err := lim2.WaitN(context.Background(), 32<<10); err != nil {
		t.Fatalf("drain lim2 burst: %v", err)
	}
	lowerDone := make(chan time.Duration, 1)
	err = conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(gCtx context.Context) error {
			t0 := time.Now()
			if wErr := lim2.WaitN(gCtx, 16<<10); wErr != nil {
				return wErr
			}
			lowerDone <- time.Since(t0)
			return nil
		}); gErr != nil {
			return gErr
		}
		if sErr := clk.Sleep(ctx, 40*time.Millisecond); sErr != nil {
			return sErr
		}
		lim2.SetLimit(16 << 10)
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait(lower): %v", err)
	}
	if waited := <-lowerDone; waited < 350*time.Millisecond {
		t.Fatalf("lowering SetLimit prematurely woke sleeping waiter: waited=%v, want >= 350ms", waited)
	}
}

func TestScopedStorage_CloseOpenHandlesFlushesPendingSinkWrites(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	clk := sys.NewRealClock()
	sf, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:           fs,
		Clock:        clk,
		BlockSize:    512 << 10,
		FlushTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}

	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	payload := makeDeterministicPayload(32*1024, 0x5E)
	built := buildTestTorrent(t, fs, seedDir, "close-writers-flush.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, "", false)

	layout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorageWithSink(context.Background(), fs, sf, dlDir, dlDir, layout, false, nil, nil)
	defer func() { _ = st.Close() }()

	torImpl, err := st.OpenTorrent(context.Background(), &built.info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if nw, wErr := torImpl.Piece(built.info.Piece(0)).WriteAt(payload[:16*1024], 0); wErr != nil || nw != 16*1024 {
		t.Fatalf("WriteAt = (%d, %v)", nw, wErr)
	}

	if err := st.CloseOpenHandles(); err != nil {
		t.Fatalf("CloseOpenHandles: %v", err)
	}
	if sf.ActiveSinkCount() != 0 {
		t.Fatalf("ActiveSinkCount after CloseOpenHandles = %d, want 0", sf.ActiveSinkCount())
	}

	got := make([]byte, 16*1024)
	if nr, rErr := torImpl.Piece(built.info.Piece(0)).ReadAt(got, 0); rErr != nil || nr != len(got) {
		t.Fatalf("ReadAt after CloseOpenHandles = (%d, %v)", nr, rErr)
	}
	if sha256.Sum256(got) != sha256.Sum256(payload[:16*1024]) {
		t.Fatal("data lost across CloseOpenHandles with ReadableDiskSink")
	}
}

func TestBT_DiskSinkFactoryTelemetryAndResumeUpgrade(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	clk := sys.NewRealClock()
	sf, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:        fs,
		Clock:     clk,
		BlockSize: 64 << 10,
	})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}

	tracker := newLoopbackTracker(t)
	defer tracker.Close()

	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(256*1024, 0xB7)
	built := buildTestTorrent(t, fs, seedDir, "sink-metrics.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	partDest := mustTestDest(t, fs.LocalPathFlavor(), "sink-metrics.bin"+DefaultPartSuffix)
	if err := fs.EnsureRoot(dlDir, 0o755); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	raf, err := fs.OpenRandomAccess(dlDir, partDest, 0o644)
	if err != nil {
		t.Fatalf("OpenRandomAccess(resume seed): %v", err)
	}
	if _, err := raf.WriteAt(payload[:32*1024], 0); err != nil {
		_ = raf.Close()
		t.Fatalf("WriteAt(resume seed): %v", err)
	}
	if err := raf.Close(); err != nil {
		t.Fatalf("Close(resume seed): %v", err)
	}

	_, _, stopSeeder := newLoopbackSeeder(t, fs, seedDir, built)
	defer stopSeeder()

	cfg := newLoopbackEngineConfig(fs, nil)
	cfg.SinkFactory = sf
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	cb := newRecordingCallbacks(fs, dlDir, dlDir, true)
	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	cb.bindSession(sess)

	cb.waitCompleted(t, 1, 15*time.Second)

	gotSum, _ := readScopedFileSHA256(t, fs, dlDir, mustTestDest(t, fs.LocalPathFlavor(), "sink-metrics.bin"))
	if wantSum := sha256.Sum256(payload); gotSum != wantSum {
		t.Fatalf("SHA-256 mismatch with DiskSinkFactory: got %x, want %x", gotSum, wantSum)
	}

	m := sf.MetricsSnapshot()
	remainingBytes := uint64(len(payload) - 32*1024)
	if m.WritesTotal == 0 {
		t.Fatalf("expected DiskMetricsSnapshot.WritesTotal > 0 during BT download, got 0")
	}
	if m.BytesWrittenTotal < remainingBytes {
		t.Fatalf("DiskMetricsSnapshot.BytesWrittenTotal = %d, want >= %d", m.BytesWrittenTotal, remainingBytes)
	}
	if m.BufferPeakBytes <= 0 {
		t.Fatalf("expected DiskMetricsSnapshot.BufferPeakBytes > 0, got %d", m.BufferPeakBytes)
	}
	if m.WriteErrorsTotal != 0 {
		t.Fatalf("DiskMetricsSnapshot.WriteErrorsTotal = %d, want 0", m.WriteErrorsTotal)
	}

	if sf.ActiveSinkCount() != 0 || sf.Budget().InFlight() != 0 {
		t.Fatalf("after BT finalize: ActiveSinkCount=%d InFlight=%d, want (0, 0)",
			sf.ActiveSinkCount(), sf.Budget().InFlight())
	}

	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("sess.Cancel: %v", err)
	}
}

func TestBT_DownloadSpeedZerosImmediatelyAt100PercentAndSeeding(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	clk := sys.NewRealClock()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()

	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(512*1024, 0xC9)
	built := buildTestTorrent(t, fs, seedDir, "zero-speed-at-100.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	_, _, stopSeeder := newLoopbackSeeder(t, fs, seedDir, built)
	defer stopSeeder()

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	cb := newRecordingCallbacks(fs, dlDir, dlDir, true)
	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	cb.bindSession(sess)
	defer func() { _ = sess.Cancel(context.Background()) }()

	cb.waitCompleted(t, 1, 15*time.Second)

	waitCondition(t, 5*time.Second, "seeding phase ticks", func() bool {
		cb.mu.Lock()
		defer cb.mu.Unlock()
		return len(cb.stateHints) >= 2 && cb.stateHints[len(cb.stateHints)-1] == task.StateSeeding
	})
	if err := clk.Sleep(context.Background(), 450*time.Millisecond); err != nil {
		t.Fatalf("sleep: %v", err)
	}

	if _, metrics := sess.Snapshot(); metrics.DownloadSpeed != 0 {
		t.Fatalf("seeding Snapshot() metrics.DownloadSpeed = %d, want 0", metrics.DownloadSpeed)
	}
	for _, p := range sess.Peers() {
		if p.DownloadSpeed != 0 {
			t.Fatalf("seeding PeerInfo.DownloadSpeed = %d, want 0", p.DownloadSpeed)
		}
	}

	cb.mu.Lock()
	progs := append([]task.TaskProgress(nil), cb.progresses...)
	mets := append([]task.TaskLiveMetrics(nil), cb.metrics...)
	cb.mu.Unlock()
	if len(progs) != len(mets) {
		t.Fatalf("progress/metrics callback count mismatch: %d vs %d", len(progs), len(mets))
	}
	seen100 := false
	for i, pr := range progs {
		if pr.TotalLength > 0 && pr.CompletedLength >= pr.TotalLength {
			seen100 = true
			if mets[i].DownloadSpeed != 0 {
				t.Fatalf("progress[%d] at 100%% (%d/%d) reported non-zero DownloadSpeed=%d (expected immediate 0)",
					i, pr.CompletedLength, pr.TotalLength, mets[i].DownloadSpeed)
			}
		}
	}
	if !seen100 {
		t.Fatal("expected at least one 100% TaskProgress snapshot")
	}
}

func TestEWMAMeter_ResetAndIdleCutoff(t *testing.T) {
	defer verifyNoLeaks(t)

	clk := newManualClock(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	m := newEWMAMeter(clk, defaultSpeedWindow)

	now := clk.Advance(time.Second)
	m.AddAt(now, 50<<20)
	if r := m.RateAt(now); r <= 0 {
		t.Fatalf("RateAt after burst = %d, want > 0", r)
	}

	m.Reset()
	if r := m.RateAt(now); r != 0 {
		t.Fatalf("RateAt immediately after Reset = %d, want 0", r)
	}

	now = clk.Advance(time.Second)
	m.AddAt(now, 20<<20)
	if r := m.RateAt(now); r <= 0 {
		t.Fatalf("RateAt after post-reset AddAt = %d, want > 0", r)
	}

	idleAt := clk.Advance(defaultSpeedWindow * idleZeroWindowFactor)
	if r := m.RateAt(idleAt); r != 0 {
		t.Fatalf("RateAt after %v idle = %d, want 0", defaultSpeedWindow*idleZeroWindowFactor, r)
	}
}

func waitCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		if err := sys.NewRealClock().Sleep(context.Background(), 20*time.Millisecond); err != nil {
			t.Fatalf("sleep: %v", err)
		}
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func mustTestDest(t *testing.T, flavor pathalg.LocalPathFlavor, raw string) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, flavor)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", raw, err)
	}
	return d
}

func TestByteRateLimiter_SetLimitDecouplesClampAndWakeup(t *testing.T) {
	defer verifyNoLeaks(t)

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	t.Run("lower_clamps_tokens_without_waking_waiter", func(t *testing.T) {
		runLimiterLowerClampNoWakeTest(t, base)
	})
	t.Run("raise_wakes_waiter_even_when_tokens_exceed_new_burst", func(t *testing.T) {
		runLimiterRaiseOverBurstWakeTest(t, base)
	})
	t.Run("disable_wakes_waiter_immediately", func(t *testing.T) {
		runLimiterDisableWakeTest(t, base)
	})
}

func runLimiterLowerClampNoWakeTest(t *testing.T, base time.Time) {
	t.Helper()
	clk := newPersistFakeClock(base)
	lim := newByteRateLimiter(clk, 64<<10)
	lim.SetLimit(32 << 10)
	lim.mu.Lock()
	gotBurst, gotTokens := lim.burst, lim.tokens
	lim.mu.Unlock()
	if gotBurst != float64(32<<10) || gotTokens != float64(32<<10) {
		t.Fatalf("after lower SetLimit(32 KiB): burst=%v tokens=%v, want (32768, 32768)", gotBurst, gotTokens)
	}

	if err := lim.WaitN(context.Background(), 32<<10); err != nil {
		t.Fatalf("drain burst: %v", err)
	}
	doneCh := make(chan error, 1)
	n, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = n.Close() }()
	if err := n.Go(func(ctx context.Context) error {
		doneCh <- lim.WaitN(ctx, 16<<10)
		return nil
	}); err != nil {
		t.Fatalf("n.Go: %v", err)
	}
	clk.WaitForPendingTimers(t, 1)
	clk.Advance(50 * time.Millisecond)
	lim.SetLimit(16 << 10)
	select {
	case wErr := <-doneCh:
		t.Fatalf("lowering positive limit woke blocked waiter early: %v", wErr)
	default:
	}
	lim.mu.Lock()
	clampedBurst, clampedTokens := lim.burst, lim.tokens
	lim.mu.Unlock()
	if clampedBurst != float64(16<<10) || clampedTokens > clampedBurst {
		t.Fatalf("lower limit state invalid: burst=%v tokens=%v", clampedBurst, clampedTokens)
	}
	clk.Advance(450 * time.Millisecond)
	if wErr := <-doneCh; wErr != nil {
		t.Fatalf("WaitN after full sleep: %v", wErr)
	}
}

func runLimiterRaiseOverBurstWakeTest(t *testing.T, base time.Time) {
	t.Helper()
	clk := newPersistFakeClock(base)
	lim := newByteRateLimiter(clk, 16<<10)
	if err := lim.WaitN(context.Background(), 16<<10); err != nil {
		t.Fatalf("drain burst: %v", err)
	}
	doneCh := make(chan error, 1)
	n, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = n.Close() }()
	if err := n.Go(func(ctx context.Context) error {
		doneCh <- lim.WaitN(ctx, 16<<10)
		return nil
	}); err != nil {
		t.Fatalf("n.Go: %v", err)
	}
	clk.WaitForPendingTimers(t, 1)

	lim.mu.Lock()
	lim.tokens = float64(64 << 10)
	lim.mu.Unlock()

	lim.SetLimit(32 << 10)
	select {
	case wErr := <-doneCh:
		if wErr != nil {
			t.Fatalf("WaitN after raise SetLimit: %v", wErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("raising positive limit failed to wake blocked waiter when tokens > burst")
	}
	lim.mu.Lock()
	gotBurst, gotTokens := lim.burst, lim.tokens
	lim.mu.Unlock()
	if gotBurst != float64(32<<10) || gotTokens > gotBurst {
		t.Fatalf("after raise SetLimit(32 KiB): burst=%v tokens=%v, want tokens <= burst", gotBurst, gotTokens)
	}
}

func runLimiterDisableWakeTest(t *testing.T, base time.Time) {
	t.Helper()
	clk := newPersistFakeClock(base)
	lim := newByteRateLimiter(clk, 16<<10)
	if err := lim.WaitN(context.Background(), 16<<10); err != nil {
		t.Fatalf("drain burst: %v", err)
	}
	doneCh := make(chan error, 1)
	n, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = n.Close() }()
	if err := n.Go(func(ctx context.Context) error {
		doneCh <- lim.WaitN(ctx, 16<<10)
		return nil
	}); err != nil {
		t.Fatalf("n.Go: %v", err)
	}
	clk.WaitForPendingTimers(t, 1)
	lim.SetLimit(0)
	select {
	case wErr := <-doneCh:
		if wErr != nil {
			t.Fatalf("WaitN after SetLimit(0): %v", wErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SetLimit(0) failed to wake blocked waiter immediately")
	}
	lim.mu.Lock()
	gotLimit, gotBurst, gotTokens := lim.limitBytesPerSec, lim.burst, lim.tokens
	lim.mu.Unlock()
	if gotLimit != 0 || gotBurst != 0 || gotTokens != 0 {
		t.Fatalf("after SetLimit(0): limit=%d burst=%v tokens=%v, want (0, 0, 0)", gotLimit, gotBurst, gotTokens)
	}
}

func TestResolvedTorrentInfoHash(t *testing.T) {
	defer verifyNoLeaks(t)

	if ih, ok := resolvedTorrentInfoHash(nil); ok || ih != "" {
		t.Fatalf("resolvedTorrentInfoHash(nil) = (%q, %v), want (\"\", false)", ih, ok)
	}
	if ihBytes, ok := resolvedTorrentInfoHashBytes(nil); ok || ihBytes != ([20]byte{}) {
		t.Fatalf("resolvedTorrentInfoHashBytes(nil) = (%x, %v), want (zero, false)", ihBytes, ok)
	}

	fs := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	built := buildTestTorrent(t, fs, seedDir, "resolved-ih.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(16*1024, 0x77)},
	}, 16*1024, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	pubCl, _, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}

	magSpec, err := torrent.TorrentSpecFromMagnetUri(built.magnetURI)
	if err != nil {
		t.Fatalf("TorrentSpecFromMagnetUri: %v", err)
	}
	magSpec.DeferStorageOpen = true
	magSpec.DisallowDataDownload = true
	magSpec.DisallowDataUpload = true
	unresTor, addedNew, err := pubCl.AddTorrentSpec(magSpec)
	if err != nil || !addedNew {
		t.Fatalf("AddTorrentSpec(magnet): addedNew=%v err=%v", addedNew, err)
	}
	if ih, ok := resolvedTorrentInfoHash(unresTor); ok || ih != "" {
		unresTor.Drop()
		t.Fatalf("resolvedTorrentInfoHash(unresolved magnet) = (%q, %v), want (\"\", false)", ih, ok)
	}
	if ihBytes, ok := resolvedTorrentInfoHashBytes(unresTor); ok || ihBytes != ([20]byte{}) {
		unresTor.Drop()
		t.Fatalf("resolvedTorrentInfoHashBytes(unresolved magnet) = (%x, %v), want (zero, false)", ihBytes, ok)
	}
	unresTor.Drop()

	resTor := mustAddTestTorrent(t, pubCl, built.metaInfo, true)
	defer resTor.Drop()
	<-resTor.GotInfo()

	wantHex := strings.ToLower(built.infoHash.HexString())
	gotHex, ok := resolvedTorrentInfoHash(resTor)
	if !ok || gotHex != wantHex {
		t.Fatalf("resolvedTorrentInfoHash(resolved) = (%q, %v), want (%q, true)", gotHex, ok, wantHex)
	}
	gotBytes, ok := resolvedTorrentInfoHashBytes(resTor)
	if !ok || gotBytes != [20]byte(built.infoHash) {
		t.Fatalf("resolvedTorrentInfoHashBytes(resolved) = (%x, %v), want (%x, true)", gotBytes, ok, built.infoHash)
	}
}

func TestBT_PhaseClosedSnapshotInvariants(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	built := buildTestTorrent(t, fs, seedDir, "phase-closed-snap.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(32*1024, 0x33)},
	}, 16*1024, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	pubCl, pubPeers, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	tor := mustAddTestTorrent(t, pubCl, built.metaInfo, true)
	<-tor.GotInfo()

	layout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		tor.Drop()
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		tor.Drop()
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	cb := newRecordingCallbacks(fs, dlDir, dlDir, false)
	initOpts := defaultTestEffectiveOptions()
	sess := newInitializingTestSession(eng, dlDir, cb, nursery, initOpts)
	wantBitfield := []byte{0xc0}
	sess.mu.Lock()
	sess.client = pubCl
	sess.peerTracker = pubPeers
	sess.tor = tor
	sess.layout = layout
	sess.selectedMask = []bool{true, true}
	sess.selectedFiles = []bool{true}
	sess.filePriorities = []int{1}
	sess.progress = task.TaskProgress{
		TotalLength:     32 * 1024,
		CompletedLength: 32 * 1024,
		UploadedLength:  4096,
		PieceLength:     16 * 1024,
		NumPieces:       2,
		Bitfield:        bytes.Clone(wantBitfield),
	}
	sess.metrics = task.TaskLiveMetrics{
		FileCompletedLengths: []int64{32 * 1024},
		DownloadSpeed:        128 << 10,
		UploadSpeed:          64 << 10,
		Connections:          7,
		NumSeeders:           3,
	}
	sess.mu.Unlock()

	sess.markClosed()
	tor.Drop()

	wantFileCompleted := []int64{32 * 1024}
	snap, metrics := sess.Snapshot()
	assertClosedProgressSnapshot(t, snap, metrics, 32*1024, 4096, 16*1024, 2, wantBitfield, wantFileCompleted)

	snap.Bitfield[0] = 0x00
	metrics.FileCompletedLengths[0] = 0
	snap2, metrics2, comp := sess.refreshSnapshotWithCompletion(true)
	if comp != nil {
		t.Fatalf("refreshSnapshotWithCompletion in phaseClosed returned non-nil completion: %v", comp)
	}
	assertClosedProgressSnapshot(t, snap2, metrics2, 32*1024, 4096, 16*1024, 2, wantBitfield, wantFileCompleted)

	cb.mu.Lock()
	emitted := len(cb.progresses)
	cb.mu.Unlock()
	if emitted != 0 {
		t.Fatalf("phaseClosed emitted %d OnProgress callbacks, want 0", emitted)
	}
	if peers := sess.Peers(); len(peers) != 0 {
		t.Fatalf("phaseClosed Peers() len = %d, want 0", len(peers))
	}

	updOpts := initOpts.Clone()
	dlCap, err := option.NewByteRate(16 << 10)
	if err != nil {
		t.Fatalf("NewByteRate: %v", err)
	}
	updOpts.MaxDownloadLimit = dlCap
	updOpts.MaxUploadLimit = dlCap
	if err := sess.UpdateOptions(ports.SessionUpdate{Options: updOpts}); err != nil {
		t.Fatalf("UpdateOptions(rate limit) in phaseClosed err = %v, want nil", err)
	}
	if got := sess.currentOptions().MaxDownloadLimit.BytesPerSec(); got != initOpts.MaxDownloadLimit.BytesPerSec() {
		t.Fatalf("phaseClosed leaked updated MaxDownloadLimit = %d, want %d", got, initOpts.MaxDownloadLimit.BytesPerSec())
	}
	if got := sess.ulLimiter.Limit(); got != newUploadRateLimiter(initOpts.MaxUploadLimit.BytesPerSec()).Limit() {
		t.Fatalf("phaseClosed leaked updated ulLimiter limit = %v", got)
	}
	if err := sess.UpdateOptions(ports.SessionUpdate{
		Options:        initOpts,
		FilePriorities: algebraic.Some([]int{2}),
	}); !errors.Is(err, ErrIllegalState) {
		t.Fatalf("UpdateOptions(FilePriorities) in phaseClosed err = %v, want ErrIllegalState", err)
	}
}

func assertClosedProgressSnapshot(
	t *testing.T,
	snap task.TaskProgress,
	metrics task.TaskLiveMetrics,
	wantTotal, wantUploaded, wantPieceLen int64,
	wantNumPieces int,
	wantBitfield []byte,
	wantFileCompleted []int64,
) {
	t.Helper()
	if metrics.DownloadSpeed != 0 || metrics.UploadSpeed != 0 || metrics.Connections != 0 || metrics.NumSeeders != 0 {
		t.Fatalf("phaseClosed leaked live stats: dl=%d ul=%d conns=%d seeders=%d",
			metrics.DownloadSpeed, metrics.UploadSpeed, metrics.Connections, metrics.NumSeeders)
	}
	if !slices.Equal(metrics.FileCompletedLengths, wantFileCompleted) {
		t.Fatalf("phaseClosed FileCompletedLengths = %v, want %v", metrics.FileCompletedLengths, wantFileCompleted)
	}
	if snap.TotalLength != wantTotal || snap.CompletedLength != wantTotal || snap.UploadedLength != wantUploaded {
		t.Fatalf("phaseClosed totals = (%d/%d, ul=%d), want (%d/%d, ul=%d)",
			snap.CompletedLength, snap.TotalLength, snap.UploadedLength, wantTotal, wantTotal, wantUploaded)
	}
	if snap.PieceLength != wantPieceLen || snap.NumPieces != wantNumPieces || !bytes.Equal(snap.Bitfield, wantBitfield) {
		t.Fatalf("phaseClosed piece metadata = (pieceLen=%d numPieces=%d bf=%x), want (%d, %d, %x)",
			snap.PieceLength, snap.NumPieces, snap.Bitfield, wantPieceLen, wantNumPieces, wantBitfield)
	}
}

func TestBT_ErrorKindMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want task.ErrorKind
	}{
		{name: "nil_fails_closed_to_unknown", err: nil, want: task.ErrorUnknown},
		{name: "invalid_torrent", err: ErrInvalidTorrent, want: task.ErrorInvalidInput},
		{name: "invalid_magnet", err: ErrInvalidMagnet, want: task.ErrorInvalidInput},
		{name: "empty_selection", err: ErrEmptySelection, want: task.ErrorInvalidInput},
		{name: "invalid_argument", err: ports.ErrInvalidArgument, want: task.ErrorInvalidInput},
		{name: "flavor_mismatch", err: ports.ErrFlavorMismatch, want: task.ErrorInvalidInput},
		{name: "insufficient_space", err: ports.ErrInsufficientSpace, want: task.ErrorInsufficientSpace},
		{name: "deadline_exceeded", err: context.DeadlineExceeded, want: task.ErrorTimeout},
		{name: "path_escape", err: ports.ErrPathEscape, want: task.ErrorDiskIO},
		{name: "read_only", err: ports.ErrReadOnly, want: task.ErrorDiskIO},
		{name: "already_exists", err: ports.ErrAlreadyExists, want: task.ErrorDiskIO},
		{name: "sink_closed", err: ports.ErrSinkClosed, want: task.ErrorDiskIO},
		{name: "storage_closed", err: ErrStorageClosed, want: task.ErrorDiskIO},
		{name: "unclassified", err: errors.New("boom"), want: task.ErrorUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := errorKindForBT(tc.err)
			if got != tc.want {
				t.Fatalf("errorKindForBT(%v) = %v, want %v", tc.err, got, tc.want)
			}
			if !got.IsError() {
				t.Fatalf("errorKindForBT(%v) = %v must satisfy IsError()", tc.err, got)
			}
		})
	}
}
