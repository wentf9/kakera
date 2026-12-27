package bt

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/disk"
	"github.com/wentf9/kakera/internal/host/sys"
)

type shutdownSilencedCallbacks struct {
	enteredOnce sync.Once
	enteredCh   chan struct{}
	releaseOnce sync.Once
	releaseCh   chan struct{}
	metaErr     error

	shutdownReturned atomic.Bool
	inFlight         atomic.Int32
	postReturn       atomic.Int32
	activeHints      atomic.Int32
	completedCnt     atomic.Int32
	errCnt           atomic.Int32
}

func newShutdownSilencedCallbacks(metaErr error) *shutdownSilencedCallbacks {
	return &shutdownSilencedCallbacks{
		enteredCh: make(chan struct{}),
		releaseCh: make(chan struct{}),
		metaErr:   metaErr,
	}
}

func (c *shutdownSilencedCallbacks) release() {
	c.releaseOnce.Do(func() { close(c.releaseCh) })
}

func (c *shutdownSilencedCallbacks) checkPostReturn() {
	if c.shutdownReturned.Load() {
		c.postReturn.Add(1)
	}
}

func (c *shutdownSilencedCallbacks) OnMetadataResolved(context.Context, ports.ResolvedMetadata) error {
	c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	c.checkPostReturn()
	c.enteredOnce.Do(func() { close(c.enteredCh) })
	<-c.releaseCh
	c.checkPostReturn()
	return c.metaErr
}

func (c *shutdownSilencedCallbacks) OnProgress(task.TaskProgress, task.TaskLiveMetrics) {
	c.checkPostReturn()
}

func (c *shutdownSilencedCallbacks) OnStateHint(state task.TaskStateKind) {
	c.checkPostReturn()
	if state == task.StateActive {
		c.activeHints.Add(1)
	}
}

func (c *shutdownSilencedCallbacks) OnCompleted() {
	c.checkPostReturn()
	c.completedCnt.Add(1)
}

func (c *shutdownSilencedCallbacks) OnError(task.ErrorKind, error) {
	c.checkPostReturn()
	c.errCnt.Add(1)
}

func TestBT_ShutdownWaitsForInFlightCallbackAndSilencesAfterReturn(t *testing.T) {
	defer verifyNoLeaks(t)

	cases := []struct {
		name     string
		usePause bool
		metaErr  error
	}{
		{name: "pause_waits_for_on_metadata_resolved", usePause: true},
		{name: "cancel_waits_for_on_metadata_resolved", usePause: false},
		{name: "pause_waits_for_on_metadata_error", usePause: true, metaErr: errors.New("simulated meta failure")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runShutdownWaitsForCallbackCase(t, tc.usePause, tc.metaErr)
		})
	}
}

func runShutdownWaitsForCallbackCase(t *testing.T, usePause bool, metaErr error) {
	t.Helper()

	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	built := buildTestTorrent(t, rawFS, seedDir, "cb-barrier.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(16*1024, 0x67)},
	}, 16*1024, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newShutdownSilencedCallbacks(metaErr)
	defer cb.release()

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	rawSess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)

	select {
	case <-cb.enteredCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnMetadataResolved entry")
	}

	sess.mu.RLock()
	st := sess.storage
	sess.mu.RUnlock()

	stopErrCh := make(chan error, 1)
	var stopReturnedEarly bool
	runErr := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		defer cb.release()
		if gErr := n.Go(func(context.Context) error {
			var sErr error
			if usePause {
				sErr = sess.Pause(context.Background())
			} else {
				sErr = sess.Cancel(context.Background())
			}
			cb.shutdownReturned.Store(true)
			stopErrCh <- sErr
			return nil
		}); gErr != nil {
			return gErr
		}

		waitCondition(t, 5*time.Second, "shutdown sets stopped and phaseClosed", func() bool {
			return sess.stopped.Load() && sess.currentPhase() == phaseClosed
		})
		if sErr := sys.NewRealClock().Sleep(ctx, 40*time.Millisecond); sErr != nil {
			cb.release()
			return sErr
		}
		select {
		case <-stopErrCh:
			stopReturnedEarly = true
		default:
		}
		cb.release()
		return nil
	})
	if runErr != nil {
		t.Fatalf("conc.RunWait: %v", runErr)
	}
	if stopReturnedEarly {
		t.Fatal("shutdown returned before in-flight OnMetadataResolved callback completed")
	}
	if sErr := <-stopErrCh; sErr != nil {
		t.Fatalf("shutdown err = %v, want nil", sErr)
	}
	if got := cb.inFlight.Load(); got != 0 {
		t.Fatalf("in-flight callbacks after shutdown returned = %d, want 0", got)
	}
	select {
	case <-sess.doneCh:
	default:
		t.Fatal("session doneCh was not closed when shutdown returned")
	}
	if cb.postReturn.Load() != 0 || cb.activeHints.Load() != 0 || cb.completedCnt.Load() != 0 || cb.errCnt.Load() != 0 {
		t.Fatalf("unexpected callbacks after stop: postReturn=%d active=%d completed=%d err=%d",
			cb.postReturn.Load(), cb.activeHints.Load(), cb.completedCnt.Load(), cb.errCnt.Load())
	}
	if st != nil {
		assertStorageModeAndZeroHandles(t, st, storageModeClosed)
	}
}

func TestBT_StoppedAnnounceAtMostOncePerClient(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("concurrent_teardown_and_repeated_abort_emit_exact_one", runAtMostOnceConcurrentTeardownTest)
	t.Run("private_upgrade_once_per_client_and_unattached_zero", runAtMostOncePrivateUpgradeTest)
}

func runAtMostOnceConcurrentTeardownTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	tr := newLoopbackTracker(t)
	defer tr.Close()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "at-most-once.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(16*1024, 0x22)},
	}, 16*1024, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	pubCl, pubPeers, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	tor := mustAddTestTorrent(t, pubCl, built.metaInfo, false)
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		tor.Drop()
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	trURL := tr.URL("")
	sess := newInitializingTestSession(eng, dlDir, &phaseInspectingCallbacks{}, nursery, defaultTestEffectiveOptions())
	sess.mu.Lock()
	sess.client = pubCl
	sess.peerTracker = pubPeers
	sess.tor = tor
	sess.knownTrackers = []string{trURL}
	sess.mu.Unlock()

	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for _, fn := range []func(){
			func() { _ = sess.Pause(context.Background()) },
			func() { _ = sess.Cancel(context.Background()) },
			func() { _ = sess.stopTorrentAndAnnounce(context.Background(), false) },
			func() { sess.abortSetupTorrent(context.Background(), pubCl, tor, nil, []string{trURL}) },
		} {
			call := fn
			if gErr := n.Go(func(context.Context) error { call(); return nil }); gErr != nil {
				return gErr
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("conc.RunWait: %v", err)
	}
	sess.abortSetupTorrent(context.Background(), pubCl, tor, nil, []string{trURL})
	_ = sess.Cancel(context.Background())

	rawPubID := pubCl.PeerID()
	pubPeerID := string(rawPubID[:])
	recs := tr.Records()
	if got := countStoppedRecords(recs, pubPeerID); got != 1 {
		t.Fatalf("publicClient event=stopped count = %d, want exactly 1 (records=%+v)", got, recs)
	}
	if total := countStoppedRecords(recs, ""); total != 1 {
		t.Fatalf("total event=stopped count = %d, want 1", total)
	}
	if !sess.stoppedSent.Load() {
		t.Fatal("expected stoppedSent == true after teardown")
	}
}

func runAtMostOncePrivateUpgradeTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	tr := newLoopbackTracker(t)
	defer tr.Close()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "at-most-once-priv.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(16*1024, 0x23)},
	}, 16*1024, "", true)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	pubCl, pubPeers, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	privCl, privPeers, err := eng.getPrivateClient()
	if err != nil {
		t.Fatalf("getPrivateClient: %v", err)
	}
	pubTor := mustAddTestTorrent(t, pubCl, built.metaInfo, true)
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		pubTor.Drop()
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	trURL := tr.URL("")
	sess := newInitializingTestSession(eng, dlDir, &phaseInspectingCallbacks{}, nursery, defaultTestEffectiveOptions())
	sess.mu.Lock()
	sess.client = pubCl
	sess.peerTracker = pubPeers
	sess.tor = pubTor
	sess.knownTrackers = []string{trURL}
	sess.mu.Unlock()

	if err := sess.detachPublicUpgradeTorrent(context.Background(), pubCl, pubTor, []string{trURL}); err != nil {
		t.Fatalf("detachPublicUpgradeTorrent: %v", err)
	}
	if sess.stoppedSent.Load() {
		t.Fatal("detachPublicUpgradeTorrent must leave stoppedSent=false for privateClient")
	}
	if got := len(pubCl.Torrents()); got != 0 {
		t.Fatalf("publicClient leaked %d torrents after upgrade detach", got)
	}

	privTor := mustAddTestTorrent(t, privCl, built.metaInfo, false)
	sess.mu.Lock()
	sess.client = privCl
	sess.peerTracker = privPeers
	sess.tor = privTor
	sess.isPrivate = true
	sess.mu.Unlock()

	if err := sess.Pause(context.Background()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	sess.abortSetupTorrent(context.Background(), privCl, privTor, nil, []string{trURL})

	unattNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery(unattached): %v", err)
	}
	defer func() { _ = unattNursery.Close() }()
	unatt := newInitializingTestSession(eng, dlDir, &phaseInspectingCallbacks{}, unattNursery, defaultTestEffectiveOptions())
	unatt.mu.Lock()
	unatt.knownTrackers = []string{trURL}
	unatt.mu.Unlock()
	if err := unatt.Pause(context.Background()); err != nil {
		t.Fatalf("Pause(unattached): %v", err)
	}

	rawPubID, rawPrivID := pubCl.PeerID(), privCl.PeerID()
	recs := tr.Records()
	if got := countStoppedRecords(recs, string(rawPubID[:])); got != 1 {
		t.Fatalf("publicClient event=stopped = %d, want 1", got)
	}
	if got := countStoppedRecords(recs, string(rawPrivID[:])); got != 1 {
		t.Fatalf("privateClient event=stopped = %d, want 1", got)
	}
	if total := countStoppedRecords(recs, ""); total != 2 {
		t.Fatalf("total event=stopped = %d, want 2 (1 public + 1 private, 0 unattached)", total)
	}
}

func mustAddTestTorrent(t *testing.T, cl *torrent.Client, mi *metainfo.MetaInfo, deferOpen bool) *torrent.Torrent {
	t.Helper()
	spec, err := torrent.TorrentSpecFromMetaInfoErr(mi)
	if err != nil {
		t.Fatalf("TorrentSpecFromMetaInfoErr: %v", err)
	}
	spec.Trackers = nil
	spec.DeferStorageOpen = deferOpen
	spec.DisallowDataDownload = true
	spec.DisallowDataUpload = true
	if !deferOpen {
		rawFS := osfs.NewScopedFS()
		dir := mustTestDir(t, t.TempDir())
		info, iErr := mi.UnmarshalInfo()
		if iErr != nil {
			t.Fatalf("UnmarshalInfo: %v", iErr)
		}
		layout, lErr := buildTorrentLayout(&info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
		if lErr != nil {
			t.Fatalf("buildTorrentLayout: %v", lErr)
		}
		spec.Storage = newScopedTorrentStorage(context.Background(), rawFS, dir, dir, layout, false, nil)
	}
	tor, addedNew, err := cl.AddTorrentSpec(spec)
	if err != nil || !addedNew {
		t.Fatalf("AddTorrentSpec: addedNew=%v err=%v", addedNew, err)
	}
	<-tor.GotInfo()
	return tor
}

func countStoppedRecords(recs []trackerAnnounceRecord, peerID string) int {
	n := 0
	for _, r := range recs {
		if r.Event != "stopped" {
			continue
		}
		if peerID == "" || r.PeerID == peerID {
			n++
		}
	}
	return n
}

func TestBT_FinalizerHandleExclusivityAcrossModes(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("raf_handles_closed_and_finalizing_blocks_io", runFinalizerExclusivityRAFTest)
	t.Run("disk_sink_handles_closed_on_sync_and_release", runFinalizerExclusivitySinkTest)
}

func runFinalizerExclusivityRAFTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	var syncCalls, closeCalls atomic.Int32
	hfs := &hookScopedFS{
		ScopedRootFS: rawFS,
		onSync:       func() { syncCalls.Add(1) },
		onClose:      func() { closeCalls.Add(1) },
	}
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	const pieceLen = 16384
	info := &metainfo.Info{
		Name:        "exclusivity",
		PieceLength: pieceLen,
		Files: []metainfo.FileInfo{
			{Path: []string{"f1.bin"}, Length: pieceLen},
			{Path: []string{"f2.bin"}, Length: pieceLen},
		},
		Pieces: make([]byte, 2*20),
	}
	layout, err := buildTorrentLayout(info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), hfs, workDir, targetDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	for i := range 2 {
		if _, wErr := ti.Piece(info.Piece(i)).WriteAt(makeDeterministicPayload(pieceLen, byte(0x40+i)), 0); wErr != nil {
			t.Fatalf("WriteAt(piece %d): %v", i, wErr)
		}
	}
	assertStorageHandlesOpen(t, st, true, false)

	if err := st.SyncAndReleaseForFinalize(); err != nil {
		t.Fatalf("SyncAndReleaseForFinalize: %v", err)
	}
	if syncCalls.Load() != 2 || closeCalls.Load() != 2 {
		t.Fatalf("Sync/Close calls = (%d, %d), want (2, 2)", syncCalls.Load(), closeCalls.Load())
	}
	assertStorageModeAndZeroHandles(t, st, storageModeFinalizing)

	if _, wErr := ti.Piece(info.Piece(0)).WriteAt([]byte("x"), 0); !errors.Is(wErr, ports.ErrReadOnly) {
		t.Fatalf("WriteAt(finalizing) err = %v, want ports.ErrReadOnly", wErr)
	}
	buf := make([]byte, 16)
	if _, rErr := ti.Piece(info.Piece(0)).ReadAt(buf, 0); !errors.Is(rErr, io.EOF) {
		t.Fatalf("ReadAt(finalizing) err = %v, want io.EOF", rErr)
	}
	assertStorageModeAndZeroHandles(t, st, storageModeFinalizing)

	rel1 := mustTestDest(t, rawFS.LocalPathFlavor(), "exclusivity/f1 (1).bin")
	rel2 := mustTestDest(t, rawFS.LocalPathFlavor(), "exclusivity/f2 (1).bin")
	if err := st.ApplyFinalizedAndEnterSeeding([]task.TaskFile{
		{Index: 0, RelPath: rel1, Length: pieceLen, Selected: true},
		{Index: 1, RelPath: rel2, Length: pieceLen, Selected: true},
	}); err != nil {
		t.Fatalf("ApplyFinalizedAndEnterSeeding: %v", err)
	}
	assertStorageModeAndZeroHandles(t, st, storageModeSeeding)
	st.mu.RLock()
	gotRel1, gotRel2 := st.files[0].relPath, st.files[1].relPath
	st.mu.RUnlock()
	if !gotRel1.Equal(rel1) || !gotRel2.Equal(rel2) {
		t.Fatalf("rebound paths = (%s, %s), want (%s, %s)", gotRel1, gotRel2, rel1, rel2)
	}
	if _, wErr := ti.Piece(info.Piece(0)).WriteAt([]byte("x"), 0); !errors.Is(wErr, ports.ErrReadOnly) {
		t.Fatalf("WriteAt(seeding) err = %v, want ports.ErrReadOnly", wErr)
	}
	assertStorageModeAndZeroHandles(t, st, storageModeSeeding)
}

func runFinalizerExclusivitySinkTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	baseSF, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:           rawFS,
		Clock:        sys.NewRealClock(),
		BlockSize:    512 << 10,
		FlushTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}
	inspectSF := &inspectingSinkFactory{inner: baseSF}
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	const pieceLen = 16384
	info := &metainfo.Info{
		Name:        "exclusivity-sink.bin",
		PieceLength: pieceLen,
		Length:      pieceLen,
		Pieces:      make([]byte, 20),
	}
	layout, err := buildTorrentLayout(info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorageWithSink(context.Background(), rawFS, inspectSF, workDir, targetDir, layout, false, nil, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, wErr := ti.Piece(info.Piece(0)).WriteAt(makeDeterministicPayload(pieceLen, 0x55), 0); wErr != nil {
		t.Fatalf("WriteAt: %v", wErr)
	}
	assertStorageHandlesOpen(t, st, false, true)
	if baseSF.ActiveSinkCount() != 1 {
		t.Fatalf("ActiveSinkCount before finalize = %d, want 1", baseSF.ActiveSinkCount())
	}

	if err := st.SyncAndReleaseForFinalize(); err != nil {
		t.Fatalf("SyncAndReleaseForFinalize: %v", err)
	}
	assertStorageModeAndZeroHandles(t, st, storageModeFinalizing)
	if baseSF.ActiveSinkCount() != 0 || baseSF.Budget().InFlight() != 0 {
		t.Fatalf("sink still active after SyncAndReleaseForFinalize: active=%d inflight=%d",
			baseSF.ActiveSinkCount(), baseSF.Budget().InFlight())
	}
	if inspectSF.flushAndSyncCalls.Load() < 1 {
		t.Fatalf("flushAndSyncCalls = %d, want >= 1", inspectSF.flushAndSyncCalls.Load())
	}
	if _, wErr := ti.Piece(info.Piece(0)).WriteAt([]byte("x"), 0); !errors.Is(wErr, ports.ErrReadOnly) {
		t.Fatalf("WriteAt(finalizing sink) err = %v, want ports.ErrReadOnly", wErr)
	}
	buf := make([]byte, 16)
	if _, rErr := ti.Piece(info.Piece(0)).ReadAt(buf, 0); !errors.Is(rErr, io.EOF) {
		t.Fatalf("ReadAt(finalizing sink) err = %v, want io.EOF", rErr)
	}
	if baseSF.ActiveSinkCount() != 0 {
		t.Fatalf("ActiveSinkCount reopened in finalizing: %d", baseSF.ActiveSinkCount())
	}
}

func assertStorageHandlesOpen(t *testing.T, st *scopedTorrentStorage, wantRAF, wantSink bool) {
	t.Helper()
	st.mu.RLock()
	defer st.mu.RUnlock()
	for i, f := range st.files {
		if (f.raf != nil) != wantRAF || (f.sink != nil) != wantSink {
			t.Fatalf("file[%d] handles = (raf=%v, sink=%v), want (%v, %v)",
				i, f.raf != nil, f.sink != nil, wantRAF, wantSink)
		}
	}
}

func assertStorageModeAndZeroHandles(t *testing.T, st *scopedTorrentStorage, wantMode storageMode) {
	t.Helper()
	st.mu.RLock()
	defer st.mu.RUnlock()
	if st.mode != wantMode {
		t.Fatalf("storage mode = %v, want %v", st.mode, wantMode)
	}
	for i, f := range st.files {
		if f.raf != nil || f.sink != nil {
			t.Fatalf("file[%d] leaked handle in mode %v: raf=%v sink=%v", i, wantMode, f.raf != nil, f.sink != nil)
		}
	}
}

func TestBT_ShutdownMarksStoppedAndCancelsBeforePhaseClosed(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("pause_order_stopped_then_cancel_then_phase_closed", func(t *testing.T) {
		assertShutdownStopsAndCancelsBeforeMarkClosed(t, true)
	})
	t.Run("cancel_order_stopped_then_cancel_then_phase_closed", func(t *testing.T) {
		assertShutdownStopsAndCancelsBeforeMarkClosed(t, false)
	})
	t.Run("phase_closed_without_stopped_emits_error_while_stopped_suppresses", runShutdownOrderCausalOnErrorTest)
}

func assertShutdownStopsAndCancelsBeforeMarkClosed(t *testing.T, syncFiles bool) {
	t.Helper()

	rawFS := osfs.NewScopedFS()
	dlDir := mustTestDir(t, t.TempDir())
	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	for round := range 200 {
		hit, oErr := observeShutdownBetweenMuLocks(t, eng, dlDir, syncFiles, round)
		if oErr != nil {
			t.Fatalf("round %d: %v", round, oErr)
		}
		if hit {
			return
		}
	}
	t.Fatal("never observed observer RLock between shutdown()'s first and second s.mu.Lock()")
}

func observeShutdownBetweenMuLocks(t *testing.T, eng *Engine, dlDir pathalg.LocalDir, syncFiles bool, round int) (bool, error) {
	t.Helper()

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		return false, err
	}
	defer func() { _ = nursery.Close() }()

	sess := newInitializingTestSession(eng, dlDir, &phaseInspectingCallbacks{}, nursery, defaultTestEffectiveOptions())
	sess.mu.RLock()
	var mainUnlockOnce sync.Once
	unlockMain := func() { mainUnlockOnce.Do(sess.mu.RUnlock) }
	defer unlockMain()

	var observed atomic.Bool
	obsStarting := make(chan struct{})
	clk := sys.NewRealClock()

	runErr := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(context.Context) error {
			return sess.shutdown(context.Background(), syncFiles)
		}); gErr != nil {
			return gErr
		}
		waitCondition(t, 2*time.Second, "shutdown queued on first s.mu.Lock", func() bool {
			if sess.mu.TryRLock() {
				sess.mu.RUnlock()
				return false
			}
			return true
		})
		if gErr := n.Go(func(context.Context) error {
			close(obsStarting)
			return checkShutdownObserverWindow(sess, nursery, clk, &observed)
		}); gErr != nil {
			return gErr
		}
		<-obsStarting
		if sErr := clk.Sleep(ctx, time.Duration(min(round+1, 20))*200*time.Microsecond); sErr != nil {
			unlockMain()
			return sErr
		}
		unlockMain()
		return nil
	})
	if runErr != nil {
		return false, runErr
	}
	if sess.currentPhase() != phaseClosed || !sess.stopped.Load() {
		return false, errors.New("post-shutdown state must be (closed, stopped=true)")
	}
	return observed.Load(), nil
}

func checkShutdownObserverWindow(sess *Session, nursery *conc.Nursery, clk ports.Clock, observed *atomic.Bool) error {
	sess.mu.RLock()
	defer sess.mu.RUnlock()

	stoppedNow := sess.stopped.Load()
	phaseNow := sess.currentPhase()
	if phaseNow == phaseClosed && !stoppedNow {
		return errors.New("shutdown called markClosed() before stopped.Store(true)")
	}
	if phaseNow == phaseClosed {
		return nil
	}
	if !stoppedNow {
		return errors.New("observer woke before phaseClosed with stopped == false")
	}
	timer := clk.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-nursery.Context().Done():
	case <-timer.C():
		return errors.New("shutdown reached markClosed() before canceling nursery")
	}
	if sess.currentPhase() == phaseClosed {
		return errors.New("phase transitioned to phaseClosed while observer held s.mu.RLock")
	}
	observed.Store(true)
	return nil
}

func runShutdownOrderCausalOnErrorTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	built := buildTestTorrent(t, rawFS, seedDir, "tla08-causal.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(16*1024, 0x88)},
	}, 16*1024, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)

	if got := runSetupWithInitialFlags(t, eng, dlDir, tk, true, false); got != 1 {
		t.Fatalf("OnError count for phaseClosed && !stopped = %d, want 1", got)
	}
	eng.mu.Lock()
	pubCl := eng.publicClient
	eng.mu.Unlock()
	if pubCl != nil && len(pubCl.Torrents()) != 0 {
		t.Fatalf("publicClient leaked %d torrents after phaseClosed setup abort", len(pubCl.Torrents()))
	}

	for _, markClosed := range []bool{false, true} {
		if got := runSetupWithInitialFlags(t, eng, dlDir, tk, markClosed, true); got != 0 {
			t.Fatalf("OnError count for markClosed=%v stopped=true = %d, want 0", markClosed, got)
		}
	}
}

func runSetupWithInitialFlags(
	t *testing.T,
	eng *Engine,
	dlDir pathalg.LocalDir,
	tk *task.Task,
	markClosed, stopped bool,
) int32 {
	t.Helper()
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	var errCnt atomic.Int32
	cb := &phaseInspectingCallbacks{onError: func(task.ErrorKind, error) { errCnt.Add(1) }}
	sess := newInitializingTestSession(eng, dlDir, cb, nursery, defaultTestEffectiveOptions())
	sess.taskSnapshot = tk.Clone()
	if stopped {
		sess.stopped.Store(true)
	}
	if markClosed {
		sess.markClosed()
	}
	if err := sess.run(context.Background()); err != nil {
		t.Fatalf("sess.run: %v", err)
	}
	return errCnt.Load()
}

func TestBT_PauseAndCancelCloseOpenRAFHandles(t *testing.T) {
	defer verifyNoLeaks(t)

	for _, tc := range []struct {
		name     string
		usePause bool
	}{
		{name: "pause_closes_open_raf", usePause: true},
		{name: "cancel_closes_open_raf", usePause: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runPauseOrCancelClosesOpenRAFTest(t, tc.usePause)
		})
	}
}

func runPauseOrCancelClosesOpenRAFTest(t *testing.T, usePause bool) {
	t.Helper()
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	payload := makeDeterministicPayload(32*1024, 0x73)
	built := buildTestTorrent(t, rawFS, seedDir, "raf-close.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	rawSess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), &phaseInspectingCallbacks{})
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)
	waitCondition(t, 5*time.Second, "session reaches phaseDownloading", func() bool {
		return sess.currentPhase() == phaseDownloading
	})

	sess.mu.RLock()
	st := sess.storage
	sess.mu.RUnlock()
	if st == nil {
		t.Fatal("expected non-nil storage in phaseDownloading")
	}
	ti, err := st.OpenTorrent(context.Background(), &built.info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(built.info.Piece(0)).WriteAt(payload[:16*1024], 0); err != nil {
		t.Fatalf("Piece(0).WriteAt: %v", err)
	}
	assertStorageHandlesOpen(t, st, true, false)

	stopFn := sess.Cancel
	if usePause {
		stopFn = sess.Pause
	}
	if err := stopFn(context.Background()); err != nil {
		t.Fatalf("shutdown (pause=%v): %v", usePause, err)
	}
	assertStorageModeAndZeroHandles(t, st, storageModeClosed)
	eng.mu.Lock()
	pubCl := eng.publicClient
	eng.mu.Unlock()
	if pubCl != nil && len(pubCl.Torrents()) != 0 {
		t.Fatalf("publicClient leaked %d torrents after shutdown", len(pubCl.Torrents()))
	}
}
