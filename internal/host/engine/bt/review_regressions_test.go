package bt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"log/slog"
	"sync/atomic"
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
	"github.com/wentf9/kakera/internal/host/sys"
)

func TestBT_ConcurrentSnapshotPauseDropNoDeadlock(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(128*1024, 0x55)
	built := buildTestTorrent(t, fs, seedDir, "stress-abba.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	_, _, cleanupSeeder := newLoopbackSeeder(t, fs, seedDir, built)
	defer cleanupSeeder()

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	opts := defaultTestEffectiveOptions()
	rateLimit, err := option.NewByteRate(32 * 1024)
	if err != nil {
		t.Fatalf("NewByteRate: %v", err)
	}
	opts.MaxDownloadLimit = rateLimit
	opts.SeedRatio = 10.0

	for round := range 4 {
		runConcurrentSnapshotPauseRound(t, eng, fs, dlDir, built.metaBlob, opts, round)
	}
}

func runConcurrentSnapshotPauseRound(
	t *testing.T,
	eng *Engine,
	fs ports.ScopedRootFS,
	dlDir pathalg.LocalDir,
	metaBlob []byte,
	opts option.EffectiveTaskOptions,
	round int,
) {
	t.Helper()
	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, metaBlob, nil)
	cb := newRecordingCallbacks(fs, dlDir, dlDir, true)
	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("round %d Engine.Start: %v", round, err)
	}
	cb.bindSession(sess)

	hammerCtx, stopHammer := context.WithCancel(context.Background())
	nursery, err := conc.NewNursery(hammerCtx)
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	var snapshots atomic.Int64
	for range 4 {
		if err := nursery.Go(func(ctx context.Context) error {
			for ctx.Err() == nil {
				_, _ = sess.Snapshot()
				_ = sess.Peers()
				snapshots.Add(1)
			}
			return nil
		}); err != nil {
			t.Fatalf("nursery.Go: %v", err)
		}
	}

	if err := sys.NewRealClock().Sleep(context.Background(), 40*time.Millisecond); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	pauseCtx, pauseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pauseCancel()
	if err := sess.Pause(pauseCtx); err != nil {
		t.Fatalf("round %d Pause deadlocked or failed: %v", round, err)
	}
	stopHammer()
	_ = nursery.Close()
	if snapshots.Load() == 0 {
		t.Fatalf("round %d expected concurrent Snapshot() calls during Pause", round)
	}
}

func TestBT_OnFinalizedAutoFileRenamingSeedsRenamedTarget(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())
	leechDir := mustTestDir(t, t.TempDir())

	realPayload := makeDeterministicPayload(48*1024, 0x42)
	decoyPayload := bytes.Repeat([]byte{0xDE}, len(realPayload))

	built := buildTestTorrent(t, fs, seedDir, "movie.bin", []seedFileSpec{
		{relPath: "", data: realPayload},
	}, 16*1024, tracker.URL(""), false)

	origDest, err := pathalg.LocalRootedDestFromComponentsFor(fs.LocalPathFlavor(), "movie.bin")
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor(orig): %v", err)
	}
	renamedDest, err := pathalg.LocalRootedDestFromComponentsFor(fs.LocalPathFlavor(), "movie (1).bin")
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor(renamed): %v", err)
	}
	writeScopedBytes(t, fs, targetDir, origDest, decoyPayload)

	_, _, cleanupSeeder := newLoopbackSeeder(t, fs, seedDir, built)
	defer cleanupSeeder()

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, targetDir, algebraic.Some(workDir), task.StateResolving, built.metaBlob, nil)
	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0.5

	cb := newRecordingCallbacks(fs, workDir, targetDir, true)
	cb.renameDest = func(pathalg.LocalRootedDest) pathalg.LocalRootedDest {
		return renamedDest
	}

	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	cb.bindSession(sess)

	cb.waitCompleted(t, 1, 20*time.Second)
	select {
	case <-cb.seedingHintCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for StateSeeding after OnFinalized")
	}

	cleanupSeeder()

	gotSum := downloadViaLoopbackLeecher(t, fs, leechDir, built)
	wantSum := sha256.Sum256(realPayload)
	if gotSum != wantSum {
		t.Fatalf("leecher received wrong seeded content: got %x, want %x (decoy=%x)", gotSum, wantSum, sha256.Sum256(decoyPayload))
	}

	origSum, _ := readScopedFileSHA256(t, fs, targetDir, origDest)
	if origSum != sha256.Sum256(decoyPayload) {
		t.Fatal("pre-existing colliding targetDir/movie.bin was unexpectedly modified")
	}

	cb.waitCompleted(t, 2, 15*time.Second)
	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
}

func writeScopedBytes(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, data []byte) {
	t.Helper()
	if err := fs.EnsureRoot(dir, defaultDirPerm); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	raf, err := fs.OpenRandomAccess(dir, dest, defaultFilePerm)
	if err != nil {
		t.Fatalf("OpenRandomAccess: %v", err)
	}
	if _, err := raf.WriteAt(data, 0); err != nil {
		_ = raf.Close()
		t.Fatalf("WriteAt: %v", err)
	}
	if err := raf.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func downloadViaLoopbackLeecher(t *testing.T, fs ports.ScopedRootFS, leechDir pathalg.LocalDir, built builtTestTorrent) [32]byte {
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
	cc.Bep20 = "-RN0100-"

	cl, err := torrent.NewClient(cc)
	if err != nil {
		t.Fatalf("torrent.NewClient(leecher): %v", err)
	}
	defer cl.Close()

	layout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout(leecher): %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), fs, leechDir, leechDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	spec := torrent.TorrentSpecFromMetaInfo(built.metaInfo)
	spec.Storage = st
	tor, _, err := cl.AddTorrentSpec(spec)
	if err != nil {
		t.Fatalf("leecher AddTorrentSpec: %v", err)
	}
	defer tor.Drop()
	<-tor.GotInfo()
	tor.DownloadAll()

	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	select {
	case <-tor.Complete().On():
	case <-deadline.C:
		t.Fatalf("timed out waiting for leecher to download from renamed seed (missing=%d)", tor.BytesMissing())
	}
	if err := st.SyncAndReleaseForFinalize(); err != nil {
		t.Fatalf("leecher SyncAndReleaseForFinalize: %v", err)
	}
	partDest, err := layout.taskFiles[0].RelPath.WithSuffix(DefaultPartSuffix)
	if err != nil {
		t.Fatalf("WithSuffix: %v", err)
	}
	gotSum, _ := readScopedFileSHA256(t, fs, leechDir, partDest)
	return gotSum
}

func TestBT_PauseSyncsPartFilesBeforeDropAndReportsLiveLeft(t *testing.T) {
	defer verifyNoLeaks(t)

	rawFS := osfs.NewScopedFS()
	countingFS := &syncCountingScopedFS{ScopedRootFS: rawFS, partSuffix: DefaultPartSuffix}
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(256*1024, 0x7E)
	built := buildTestTorrent(t, rawFS, seedDir, "pause-sync.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	_, _, cleanupSeeder := newLoopbackSeeder(t, rawFS, seedDir, built)
	defer cleanupSeeder()

	eng, err := NewEngine(newLoopbackEngineConfig(countingFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	opts := defaultTestEffectiveOptions()
	rateLimit, err := option.NewByteRate(32 * 1024)
	if err != nil {
		t.Fatalf("NewByteRate: %v", err)
	}
	opts.MaxDownloadLimit = rateLimit
	opts.SeedRatio = 10.0

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	cb := newRecordingCallbacks(countingFS, dlDir, dlDir, true)
	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	cb.bindSession(sess)

	waitUntilPartialProgress(t, sess, int64(len(payload)), 10*time.Second)

	pauseCtx, pauseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pauseCancel()
	if err := sess.Pause(pauseCtx); err != nil {
		t.Fatalf("Session.Pause: %v", err)
	}

	pauseSnap, pauseMetrics := sess.Snapshot()
	if pauseMetrics.DownloadSpeed != 0 || pauseMetrics.UploadSpeed != 0 || pauseMetrics.Connections != 0 || pauseMetrics.NumSeeders != 0 {
		t.Fatalf("Pause() leaked live metrics: %+v", pauseMetrics)
	}
	if len(pauseMetrics.FileCompletedLengths) != 1 || pauseMetrics.FileCompletedLengths[0] != pauseSnap.CompletedLength || pauseMetrics.FileCompletedLengths[0] <= 0 {
		t.Fatalf("Pause() did not preserve FileCompletedLengths: metrics=%v completed=%d",
			pauseMetrics.FileCompletedLengths, pauseSnap.CompletedLength)
	}

	if gotSyncs := countingFS.partSyncCount.Load(); gotSyncs == 0 {
		t.Fatal("Pause(ctx) MUST fsync open .part files before tor.Drop() closes handles (got 0 Sync calls)")
	}

	eng.mu.Lock()
	pubCl := eng.publicClient
	eng.mu.Unlock()
	rawPeerID := pubCl.PeerID()
	pubPeerID := string(rawPeerID[:])
	stoppedRec := tracker.WaitForRecord(t, 2*time.Second, func(r trackerAnnounceRecord) bool {
		return r.Event == "stopped" && r.PeerID == pubPeerID
	})
	if stoppedRec.Left <= 0 || stoppedRec.Left >= int64(len(payload)) {
		t.Fatalf("mid-download stopped announce left = %d, want strictly between 0 and %d", stoppedRec.Left, len(payload))
	}
}

func waitUntilPartialProgress(t *testing.T, sess ports.ProtocolSession, total int64, timeout time.Duration) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		snap, _ := sess.Snapshot()
		if snap.CompletedLength > 0 && snap.CompletedLength < total {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for partial progress (completed=%d total=%d)", snap.CompletedLength, total)
		default:
			if err := sys.NewRealClock().Sleep(context.Background(), 20*time.Millisecond); err != nil {
				t.Fatalf("sleep: %v", err)
			}
		}
	}
}
