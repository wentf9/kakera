package bt

import (
	"context"
	"crypto/sha256"
	"errors"
	"io/fs"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/disk"
	"github.com/wentf9/kakera/internal/host/sys"
)

func TestBT_OnFinalizedConcurrentShutdownFailsClosed(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("cancel_races_on_finalized", func(t *testing.T) {
		runOnFinalizedRaceWithStopTest(t, onFinalizedRaceCancel)
	})
	t.Run("pause_races_on_finalized", func(t *testing.T) {
		runOnFinalizedRaceWithStopTest(t, onFinalizedRacePause)
	})
	t.Run("engine_close_races_on_finalized", func(t *testing.T) {
		runOnFinalizedRaceWithStopTest(t, onFinalizedRaceEngineClose)
	})
	t.Run("parent_ctx_cancel_races_on_finalized", func(t *testing.T) {
		runOnFinalizedRaceWithStopTest(t, onFinalizedRaceParentCtx)
	})
}

type onFinalizedRaceMode int

const (
	onFinalizedRaceCancel onFinalizedRaceMode = iota
	onFinalizedRacePause
	onFinalizedRaceEngineClose
	onFinalizedRaceParentCtx
)

func runOnFinalizedRaceWithStopTest(t *testing.T, mode onFinalizedRaceMode) {
	t.Helper()

	eng, sess, st, committed, cancelStart, cleanup := setupFinalizingSessionForRace(t)
	defer cleanup()

	sess.dlEWMA.mu.RLock()
	rlocked := true
	unlockEWMA := func() {
		if rlocked {
			rlocked = false
			sess.dlEWMA.mu.RUnlock()
		}
	}
	defer unlockEWMA()

	onFinErrCh := make(chan error, 1)
	stopErrCh := make(chan error, 1)

	runErr := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(context.Context) error {
			onFinErrCh <- sess.OnFinalized(committed)
			return nil
		}); gErr != nil {
			return gErr
		}

		waitForEWMAWriterParked(t, sess)

		if gErr := n.Go(func(context.Context) error {
			stopErrCh <- invokeOnFinalizedRaceStop(mode, eng, sess, cancelStart)
			return nil
		}); gErr != nil {
			return gErr
		}

		waitForStopInitiatedInRace(t, mode, sess, unlockEWMA)
		unlockEWMA()
		return nil
	})
	if runErr != nil {
		t.Fatalf("conc.RunWait: %v", runErr)
	}

	assertOnFinalizedRaceResult(t, mode, eng, sess, st, <-stopErrCh, <-onFinErrCh)
}

func setupFinalizingSessionForRace(
	t *testing.T,
) (*Engine, *Session, *scopedTorrentStorage, []task.TaskFile, context.CancelFunc, func()) {
	t.Helper()

	rawFS := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	seedDir := mustTestDir(t, t.TempDir())
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(16*1024, 0xD1)
	built := buildTestTorrent(t, rawFS, seedDir, "on-finalized-race.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	_, _, cleanupSeeder := newLoopbackSeeder(t, rawFS, seedDir, built)
	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		cleanupSeeder()
		tracker.Close()
		t.Fatalf("NewEngine: %v", err)
	}
	startCtx, cancelStart := context.WithCancel(context.Background())
	cleanup := func() {
		cancelStart()
		_ = eng.Close()
		cleanupSeeder()
		tracker.Close()
	}

	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	tk := makeTestBTTask(t, targetDir, algebraic.Some(workDir), task.StateResolving, built.metaBlob, nil)
	cb := newRecordingCallbacks(rawFS, workDir, targetDir, false)
	rawSess, err := eng.Start(startCtx, tk, opts, cb)
	if err != nil {
		cleanup()
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)

	cb.waitCompleted(t, 1, 20*time.Second)
	waitForPhase(t, sess, phaseFinalizing, 5*time.Second)

	meta, ok := cb.lastMeta()
	if !ok {
		cleanup()
		t.Fatal("expected resolved metadata")
	}
	committed := cb.commitFiles(meta.Files)

	sess.mu.RLock()
	st := sess.storage
	sess.mu.RUnlock()
	if st == nil {
		cleanup()
		t.Fatal("expected non-nil storage in phaseFinalizing")
	}
	return eng, sess, st, committed, cancelStart, cleanup
}

func waitForEWMAWriterParked(t *testing.T, sess *Session) {
	t.Helper()
	waitCondition(t, 5*time.Second, "OnFinalized parked in dlEWMA.Reset()", func() bool {
		if sess.dlEWMA.mu.TryRLock() {
			sess.dlEWMA.mu.RUnlock()
			return false
		}
		return true
	})
}

func invokeOnFinalizedRaceStop(mode onFinalizedRaceMode, eng *Engine, sess *Session, cancelStart context.CancelFunc) error {
	switch mode {
	case onFinalizedRaceCancel:
		return sess.Cancel(context.Background())
	case onFinalizedRacePause:
		return sess.Pause(context.Background())
	case onFinalizedRaceEngineClose:
		return eng.CloseContext(context.Background())
	case onFinalizedRaceParentCtx:
		cancelStart()
		return nil
	default:
		return nil
	}
}

func waitForStopInitiatedInRace(t *testing.T, mode onFinalizedRaceMode, sess *Session, unlockEWMA func()) {
	t.Helper()
	if mode == onFinalizedRaceParentCtx {
		select {
		case <-sess.nursery.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for parent ctx cancellation to propagate to nursery")
			unlockEWMA()
		}
		return
	}
	select {
	case <-sess.doneCh:
	case <-time.After(5 * time.Second):
		t.Error("timed out waiting for sess.doneCh during shutdown race")
		unlockEWMA()
		return
	}
	if !sess.stopped.Load() || sess.currentPhase() != phaseClosed {
		t.Errorf("after doneCh closed during shutdown: stopped=%v phase=%s, want (true, closed)",
			sess.stopped.Load(), sess.currentPhase())
	}
}

func assertOnFinalizedRaceResult(
	t *testing.T,
	mode onFinalizedRaceMode,
	eng *Engine,
	sess *Session,
	st *scopedTorrentStorage,
	stopErr, onFinErr error,
) {
	t.Helper()
	if stopErr != nil {
		t.Fatalf("stop err = %v, want nil", stopErr)
	}
	if !errors.Is(onFinErr, ErrStorageClosed) {
		t.Fatalf("OnFinalized racing with stop (mode=%d) err = %v, want ErrStorageClosed (must fail closed, never nil)", mode, onFinErr)
	}
	select {
	case <-sess.doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for session run exit")
	}
	select {
	case <-sess.finalizedCh:
		t.Fatal("finalizedCh was closed despite OnFinalized failing closed with ErrStorageClosed")
	default:
	}
	if gotPhase := sess.currentPhase(); gotPhase != phaseClosed {
		t.Fatalf("phase after raced OnFinalized = %s, want closed", gotPhase)
	}
	st.mu.RLock()
	stMode := st.mode
	st.mu.RUnlock()
	if stMode != storageModeClosed {
		t.Fatalf("storage mode after raced OnFinalized = %v, want storageModeClosed", stMode)
	}
	if mode != onFinalizedRaceEngineClose {
		eng.mu.Lock()
		pubCl := eng.publicClient
		eng.mu.Unlock()
		if pubCl != nil && len(pubCl.Torrents()) != 0 {
			t.Fatalf("publicClient leaked %d torrents after raced shutdown", len(pubCl.Torrents()))
		}
	}
}

type inspectingSinkFactory struct {
	inner                ports.DiskSinkFactory
	flushAndSyncCalls    atomic.Int64
	flushCalls           atomic.Int64
	sawCanceledFlushCtx  atomic.Bool
	sawUnboundedFlushCtx atomic.Bool
}

func (f *inspectingSinkFactory) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	s, err := f.inner.OpenSink(ctx, cfg)
	if err != nil {
		return nil, err
	}
	rs, ok := s.(ports.ReadableDiskSink)
	if !ok {
		_ = s.Close()
		return nil, errors.New("expected ReadableDiskSink")
	}
	return &inspectingReadableSink{ReadableDiskSink: rs, factory: f}, nil
}

type inspectingReadableSink struct {
	ports.ReadableDiskSink
	factory *inspectingSinkFactory
}

func (s *inspectingReadableSink) Flush(ctx context.Context) error {
	s.factory.flushCalls.Add(1)
	return s.ReadableDiskSink.Flush(ctx)
}

func (s *inspectingReadableSink) FlushAndSync(ctx context.Context) error {
	s.factory.flushAndSyncCalls.Add(1)
	if ctx == nil || ctx.Err() != nil {
		s.factory.sawCanceledFlushCtx.Store(true)
	}
	if ctx == nil {
		s.factory.sawUnboundedFlushCtx.Store(true)
	} else if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		s.factory.sawUnboundedFlushCtx.Store(true)
	}
	return s.ReadableDiskSink.FlushAndSync(ctx)
}

func TestBT_AbortSetupTorrentPauseSyncsBufferedDiskSink(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("pause_during_metadata_callback_flushes_and_syncs_disk_sink", func(t *testing.T) {
		runAbortSetupSyncTest(t, true)
	})
	t.Run("cancel_during_metadata_callback_skips_fsync", func(t *testing.T) {
		runAbortSetupSyncTest(t, false)
	})
}

type abortSetupHarness struct {
	rawFS      ports.ScopedRootFS
	countingFS *syncCountingScopedFS
	baseSF     *disk.SinkFactory
	inspectSF  *inspectingSinkFactory
	dlDir      pathalg.LocalDir
	eng        *Engine
	sess       *Session
	st         *scopedTorrentStorage
	piece0     []byte
	release    func()
	cleanup    func()
}

func setupAbortMetadataSyncHarness(t *testing.T) *abortSetupHarness {
	t.Helper()

	rawFS := osfs.NewScopedFS()
	countingFS := &syncCountingScopedFS{ScopedRootFS: rawFS, partSuffix: DefaultPartSuffix}
	baseSF, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:           countingFS,
		Clock:        sys.NewRealClock(),
		BlockSize:    512 << 10,
		FlushTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}
	inspectSF := &inspectingSinkFactory{inner: baseSF}

	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	payload := makeDeterministicPayload(32*1024, 0xE2)
	built := buildTestTorrent(t, rawFS, seedDir, "abort-setup-sync.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, "", false)

	cfg := newLoopbackEngineConfig(countingFS, nil)
	cfg.SinkFactory = inspectSF
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	metaEntered := make(chan struct{})
	releaseMeta := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseMeta) }) }
	cleanup := func() {
		release()
		_ = eng.Close()
	}

	cb := &phaseInspectingCallbacks{
		onMeta: func(ports.ResolvedMetadata) error {
			enterOnce.Do(func() { close(metaEntered) })
			<-releaseMeta
			return nil
		},
	}

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	rawSess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		cleanup()
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)

	select {
	case <-metaEntered:
	case <-time.After(5 * time.Second):
		cleanup()
		t.Fatal("timed out waiting for OnMetadataResolved entry")
	}

	sess.mu.RLock()
	st := sess.storage
	sess.mu.RUnlock()
	if st == nil {
		cleanup()
		t.Fatal("expected non-nil s.storage during OnMetadataResolved")
	}
	torImpl, err := st.OpenTorrent(context.Background(), &built.info, built.infoHash)
	if err != nil {
		cleanup()
		t.Fatalf("st.OpenTorrent: %v", err)
	}
	piece0 := payload[:16*1024]
	if nw, wErr := torImpl.Piece(built.info.Piece(0)).WriteAt(piece0, 0); wErr != nil || nw != len(piece0) {
		cleanup()
		t.Fatalf("Piece(0).WriteAt = (%d, %v), want (%d, nil)", nw, wErr, len(piece0))
	}
	if baseSF.ActiveSinkCount() != 1 || baseSF.Budget().InFlight() == 0 {
		cleanup()
		t.Fatalf("expected buffered sink write in flight: active=%d inflight=%d",
			baseSF.ActiveSinkCount(), baseSF.Budget().InFlight())
	}

	return &abortSetupHarness{
		rawFS:      rawFS,
		countingFS: countingFS,
		baseSF:     baseSF,
		inspectSF:  inspectSF,
		dlDir:      dlDir,
		eng:        eng,
		sess:       sess,
		st:         st,
		piece0:     piece0,
		release:    release,
		cleanup:    cleanup,
	}
}

func runAbortSetupSyncTest(t *testing.T, isPause bool) {
	t.Helper()

	h := setupAbortMetadataSyncHarness(t)
	defer h.cleanup()

	stopErrCh := make(chan error, 1)
	runErr := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(context.Context) error {
			if isPause {
				stopErrCh <- h.sess.Pause(context.Background())
			} else {
				stopErrCh <- h.sess.Cancel(context.Background())
			}
			return nil
		}); gErr != nil {
			return gErr
		}

		select {
		case <-h.sess.nursery.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for nursery cancellation during setup abort")
			h.release()
			return nil
		}
		waitCondition(t, 5*time.Second, "stop flags set before releasing metadata callback", func() bool {
			return h.sess.stopped.Load() && (!isPause || h.sess.syncOnStop.Load())
		})
		h.release()
		return nil
	})
	if runErr != nil {
		t.Fatalf("conc.RunWait: %v", runErr)
	}

	if stopErr := <-stopErrCh; stopErr != nil {
		t.Fatalf("stop err = %v, want nil", stopErr)
	}
	<-h.sess.doneCh

	assertAbortSetupSyncResult(t, h, isPause)
}

func assertAbortSetupSyncResult(t *testing.T, h *abortSetupHarness, isPause bool) {
	t.Helper()

	assertStorageModeAndZeroHandles(t, h.st, storageModeClosed)
	if h.baseSF.ActiveSinkCount() != 0 || h.baseSF.Budget().InFlight() != 0 {
		t.Fatalf("sink resources leaked after abortSetupTorrent: active=%d inflight=%d",
			h.baseSF.ActiveSinkCount(), h.baseSF.Budget().InFlight())
	}
	h.eng.mu.Lock()
	pubCl := h.eng.publicClient
	h.eng.mu.Unlock()
	if pubCl != nil && len(pubCl.Torrents()) != 0 {
		t.Fatalf("publicClient leaked %d torrents after abortSetupTorrent", len(pubCl.Torrents()))
	}

	if !isPause {
		if got := h.inspectSF.flushAndSyncCalls.Load(); got != 0 {
			t.Fatalf("Cancel during setup abort must not fsync DiskSink, got %d FlushAndSync calls", got)
		}
		if got := h.countingFS.partSyncCount.Load(); got != 0 {
			t.Fatalf("Cancel during setup abort must not fsync .part file, got %d Sync calls", got)
		}
		return
	}

	if got := h.inspectSF.flushAndSyncCalls.Load(); got == 0 {
		t.Fatal("Pause during setup abort MUST call DiskSink.FlushAndSync before closing storage (got 0 calls)")
	}
	if h.inspectSF.sawCanceledFlushCtx.Load() {
		t.Fatal("abortSetupTorrent passed a canceled ctx to FlushAndSync (must use context.WithoutCancel)")
	}
	if h.inspectSF.sawUnboundedFlushCtx.Load() {
		t.Fatal("abortSetupTorrent passed an unbounded ctx without deadline to FlushAndSync")
	}
	if got := h.countingFS.partSyncCount.Load(); got == 0 {
		t.Fatal("Pause during setup abort MUST fsync .part file (got 0 Sync calls)")
	}
	partDest := mustTestDest(t, h.rawFS.LocalPathFlavor(), "abort-setup-sync.bin"+DefaultPartSuffix)
	gotSum, gotSize := readScopedFileSHA256(t, h.rawFS, h.dlDir, partDest)
	if gotSize != int64(len(h.piece0)) {
		t.Fatalf("durable .part file size = %d, want %d (buffered DiskSink bytes discarded!)", gotSize, len(h.piece0))
	}
	if wantSum := sha256.Sum256(h.piece0); gotSum != wantSum {
		t.Fatalf("durable .part SHA-256 mismatch: got %x, want %x", gotSum, wantSum)
	}
}

type failingSyncScopedFS struct {
	ports.ScopedRootFS
	syncErr error
}

func (f *failingSyncScopedFS) OpenRandomAccess(
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	perm fs.FileMode,
) (ports.RandomAccessFile, error) {
	raf, err := f.ScopedRootFS.OpenRandomAccess(dir, dest, perm)
	if err != nil {
		return nil, err
	}
	return &failingSyncRAF{RandomAccessFile: raf, syncErr: f.syncErr}, nil
}

func (f *failingSyncScopedFS) OpenRandomAccessReadOnly(
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
) (ports.RandomAccessFile, error) {
	raf, err := f.ScopedRootFS.OpenRandomAccessReadOnly(dir, dest)
	if err != nil {
		return nil, err
	}
	return &failingSyncRAF{RandomAccessFile: raf, syncErr: f.syncErr}, nil
}

type failingSyncRAF struct {
	ports.RandomAccessFile
	syncErr error
}

func (r *failingSyncRAF) Sync() error {
	if r.syncErr != nil {
		return r.syncErr
	}
	return r.RandomAccessFile.Sync()
}

func TestBT_FinishDownloadSyncErrorCleansUpBeforeOnError(t *testing.T) {
	defer verifyNoLeaks(t)

	rawFS := osfs.NewScopedFS()
	simSyncErr := errors.New("simulated EIO on finalize fsync")
	failFS := &failingSyncScopedFS{ScopedRootFS: rawFS, syncErr: simSyncErr}

	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	payload := makeDeterministicPayload(16*1024, 0xF3)
	built := buildTestTorrent(t, rawFS, seedDir, "sync-err-order.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(failFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	parsed, err := parseTorrentMetadata(built.metaBlob)
	if err != nil {
		t.Fatalf("parseTorrentMetadata: %v", err)
	}
	cl, pt, err := eng.getClient(false)
	if err != nil {
		t.Fatalf("getClient: %v", err)
	}
	layout, err := buildTorrentLayout(&parsed.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), failFS, dlDir, dlDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	spec, err := torrent.TorrentSpecFromMetaInfoErr(parsed.metaInfo)
	if err != nil {
		t.Fatalf("TorrentSpecFromMetaInfoErr: %v", err)
	}
	spec.Storage = st
	tor, addedNew, err := cl.AddTorrentSpec(spec)
	if err != nil || !addedNew {
		t.Fatalf("AddTorrentSpec: addedNew=%v err=%v", addedNew, err)
	}
	defer tor.Drop()
	<-tor.GotInfo()

	ti, err := st.OpenTorrent(context.Background(), &parsed.info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(parsed.info.Piece(0)).WriteAt(payload, 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	var (
		onErrCalled     atomic.Bool
		phaseAtOnErr    atomic.Int32
		stModeAtOnErr   atomic.Uint32
		liveTorAtOnErr  atomic.Int32
		sessTorNilAtErr atomic.Bool
		sessStNilAtErr  atomic.Bool
		sessRef         atomic.Pointer[Session]
	)
	cb := &phaseInspectingCallbacks{
		onError: func(_ task.ErrorKind, gotErr error) {
			if !errors.Is(gotErr, simSyncErr) {
				t.Errorf("OnError err = %v, want %v", gotErr, simSyncErr)
			}
			s := sessRef.Load()
			phaseAtOnErr.Store(int32(s.currentPhase()))
			st.mu.RLock()
			stModeAtOnErr.Store(uint32(st.mode))
			st.mu.RUnlock()
			liveTorAtOnErr.Store(int32(len(cl.Torrents())))
			s.mu.RLock()
			sessTorNilAtErr.Store(s.tor == nil)
			sessStNilAtErr.Store(s.storage == nil)
			s.mu.RUnlock()
			onErrCalled.Store(true)
		},
	}

	sess := newInitializingTestSession(eng, dlDir, cb, nursery, defaultTestEffectiveOptions())
	if err := sess.attachAndAnnounceMetadata(context.Background(), metadataPublishParams{
		cl:        cl,
		pt:        pt,
		tor:       tor,
		st:        st,
		layout:    layout,
		setupOpts: defaultTestEffectiveOptions(),
		isPrivate: false,
		metaBlob:  built.metaBlob,
	}); err != nil {
		t.Fatalf("attachAndAnnounceMetadata: %v", err)
	}
	sessRef.Store(sess)

	finished, fErr := sess.finishDownloadAndNotify(context.Background(), []bool{true})
	if finished || !errors.Is(fErr, simSyncErr) {
		t.Fatalf("finishDownloadAndNotify = (%v, %v), want (false, %v)", finished, fErr, simSyncErr)
	}
	if !onErrCalled.Load() {
		t.Fatal("expected OnError callback to fire on SyncAndReleaseForFinalize error")
	}
	if got := btSessionPhase(phaseAtOnErr.Load()); got != phaseClosed {
		t.Fatalf("phase during OnError = %s, want closed", got)
	}
	if got := storageMode(stModeAtOnErr.Load()); got != storageModeClosed {
		t.Fatalf("storage mode during OnError = %v, want storageModeClosed (cleanup must precede OnError)", got)
	}
	if got := liveTorAtOnErr.Load(); got != 0 {
		t.Fatalf("live torrents in client during OnError = %d, want 0 (tor.Drop must precede OnError)", got)
	}
	if !sessTorNilAtErr.Load() || !sessStNilAtErr.Load() {
		t.Fatalf("session handles during OnError: torNil=%v storageNil=%v, want (true, true)",
			sessTorNilAtErr.Load(), sessStNilAtErr.Load())
	}
}

func TestBT_ApplySelectionFlushesSinkAndShutdownDrainsUpdateMu(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("apply_selection_flushes_deselected_disk_sink", runApplySelectionFlushesSinkTest)
	t.Run("shutdown_drains_in_flight_update_mu_before_closing_storage", runShutdownDrainsUpdateMuTest)
}

func runApplySelectionFlushesSinkTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	clk := sys.NewRealClock()
	baseSF, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:           rawFS,
		Clock:        clk,
		BlockSize:    512 << 10,
		FlushTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}
	inspectSF := &inspectingSinkFactory{inner: baseSF}

	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	f1Data := makeDeterministicPayload(16*1024, 0x31)
	f2Data := makeDeterministicPayload(16*1024, 0x32)
	built := buildTestTorrent(t, rawFS, seedDir, "deselect-flush", []seedFileSpec{
		{relPath: "f1.bin", data: f1Data},
		{relPath: "f2.bin", data: f2Data},
	}, 16*1024, "", false)

	layout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorageWithSink(context.Background(), rawFS, inspectSF, dlDir, dlDir, layout, false, nil, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), &built.info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if nw, wErr := ti.Piece(built.info.Piece(0)).WriteAt(f1Data, 0); wErr != nil || nw != len(f1Data) {
		t.Fatalf("WriteAt(f1) = (%d, %v)", nw, wErr)
	}
	if baseSF.ActiveSinkCount() != 1 || baseSF.Budget().InFlight() == 0 {
		t.Fatalf("expected buffered sink write for f1: active=%d inflight=%d",
			baseSF.ActiveSinkCount(), baseSF.Budget().InFlight())
	}

	if err := st.ApplySelection([]bool{false, true}); err != nil {
		t.Fatalf("ApplySelection: %v", err)
	}
	if baseSF.ActiveSinkCount() != 0 || baseSF.Budget().InFlight() != 0 {
		t.Fatalf("expected deselected sink closed cleanly: active=%d inflight=%d",
			baseSF.ActiveSinkCount(), baseSF.Budget().InFlight())
	}
	if got := inspectSF.flushCalls.Load(); got == 0 {
		t.Fatal("ApplySelection must flush deselected DiskSink before Close (got 0 Flush calls)")
	}
	if got := snapshotStorageSelection(st); !slices.Equal(got, []bool{false, true}) {
		t.Fatalf("storage selection = %v, want [false true]", got)
	}

	partDest := mustTestDest(t, rawFS.LocalPathFlavor(), "deselect-flush/f1.bin"+DefaultPartSuffix)
	gotSum, gotSize := readScopedFileSHA256(t, rawFS, dlDir, partDest)
	if gotSize != int64(len(f1Data)) {
		t.Fatalf("flushed f1.bin.part size = %d, want %d", gotSize, len(f1Data))
	}
	if wantSum := sha256.Sum256(f1Data); gotSum != wantSum {
		t.Fatalf("flushed f1.bin.part SHA-256 mismatch: got %x, want %x", gotSum, wantSum)
	}
}

func runShutdownDrainsUpdateMuTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "drain-update-mu", []seedFileSpec{
		{relPath: "f1.bin", data: makeDeterministicPayload(16*1024, 0x41)},
		{relPath: "f2.bin", data: makeDeterministicPayload(16*1024, 0x42)},
	}, 16*1024, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	cb := newRecordingCallbacks(rawFS, dlDir, dlDir, false)
	rawSess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)

	select {
	case <-cb.metaCh:
	case errVal := <-cb.errCh:
		t.Fatalf("unexpected OnError: %v", errVal)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnMetadataResolved")
	}
	waitCondition(t, 5*time.Second, "setup emits StateActive and enters download loop", func() bool {
		cb.mu.Lock()
		defer cb.mu.Unlock()
		return slices.Contains(cb.stateHints, task.StateActive)
	})
	waitForPhase(t, sess, phaseDownloading, 5*time.Second)

	sess.mu.RLock()
	st := sess.storage
	sess.mu.RUnlock()
	if st == nil {
		t.Fatal("expected non-nil storage in phaseDownloading")
	}

	sess.updateMu.Lock()
	locked := true
	unlockUpdate := func() {
		if locked {
			locked = false
			sess.updateMu.Unlock()
		}
	}
	defer unlockUpdate()

	cancelErrCh := make(chan error, 1)
	var cancelDone bool
	var cancelErr error
	runErr := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(context.Context) error {
			cancelErrCh <- sess.Cancel(context.Background())
			return nil
		}); gErr != nil {
			return gErr
		}

		select {
		case <-sess.doneCh:
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for sess.doneCh")
			unlockUpdate()
			return nil
		}

		if sErr := sys.NewRealClock().Sleep(ctx, 40*time.Millisecond); sErr != nil {
			unlockUpdate()
			return sErr
		}
		select {
		case cErr := <-cancelErrCh:
			cancelDone = true
			cancelErr = cErr
			t.Errorf("Cancel returned prematurely (%v) while in-flight updateMu was still held", cErr)
		default:
		}
		st.mu.RLock()
		modeWhileHeld := st.mode
		st.mu.RUnlock()
		if modeWhileHeld == storageModeClosed {
			t.Error("storage was closed before in-flight updateMu drained")
		}

		unlockUpdate()
		return nil
	})
	if runErr != nil {
		t.Fatalf("conc.RunWait: %v", runErr)
	}

	if !cancelDone {
		cancelErr = <-cancelErrCh
	}
	if cancelErr != nil {
		t.Fatalf("Cancel err = %v, want nil", cancelErr)
	}
	assertStorageModeAndZeroHandles(t, st, storageModeClosed)

	nextOpts := defaultTestEffectiveOptions()
	nextOpts.SelectFile = algebraic.Some(mustParseSelection(t, "0"))
	if uErr := sess.UpdateOptions(ports.SessionUpdate{Options: nextOpts}); !errors.Is(uErr, ErrIllegalState) || !errors.Is(uErr, fsm.ErrIllegalTransition) {
		t.Fatalf("post-shutdown UpdateOptions(SelectFile) err = %v, want ErrIllegalState + fsm.ErrIllegalTransition", uErr)
	}
}

type blockingFinalizeSinkFactory struct {
	inner     ports.DiskSinkFactory
	enteredCh chan struct{}
	releaseCh chan struct{}
	enterOnce sync.Once
	gotCtx    atomic.Pointer[context.Context]
	returned  atomic.Pointer[error]
}

func (f *blockingFinalizeSinkFactory) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	s, err := f.inner.OpenSink(ctx, cfg)
	if err != nil {
		return nil, err
	}
	rs, ok := s.(ports.ReadableDiskSink)
	if !ok {
		_ = s.Close()
		return nil, errors.New("expected ReadableDiskSink")
	}
	return &blockingFinalizeReadableSink{ReadableDiskSink: rs, factory: f}, nil
}

type blockingFinalizeReadableSink struct {
	ports.ReadableDiskSink
	factory *blockingFinalizeSinkFactory
}

func (s *blockingFinalizeReadableSink) FlushAndSync(ctx context.Context) error {
	c := ctx
	s.factory.gotCtx.Store(&c)
	s.factory.enterOnce.Do(func() { close(s.factory.enteredCh) })
	select {
	case <-ctx.Done():
		err := ctx.Err()
		s.factory.returned.Store(&err)
		return err
	case <-s.factory.releaseCh:
		err := s.ReadableDiskSink.FlushAndSync(ctx)
		s.factory.returned.Store(&err)
		return err
	}
}

func TestBT_FinishDownloadFlushAndSyncUnblocksOnCancelAndPause(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("cancel_unblocks_flush_and_sync", func(t *testing.T) {
		runFinishDownloadBlockingCancelTest(t, false)
	})
	t.Run("pause_unblocks_flush_and_sync", func(t *testing.T) {
		runFinishDownloadBlockingCancelTest(t, true)
	})
}

func runFinishDownloadBlockingCancelTest(t *testing.T, isPause bool) {
	t.Helper()

	rawFS := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()

	seedDir := mustTestDir(t, t.TempDir())
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(16*1024, 0xC4)
	built := buildTestTorrent(t, rawFS, seedDir, "block-finalize-sync.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	_, _, cleanupSeeder := newLoopbackSeeder(t, rawFS, seedDir, built)
	defer cleanupSeeder()

	baseSF, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:           rawFS,
		Clock:        sys.NewRealClock(),
		BlockSize:    512 << 10,
		FlushTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}
	blockSF := &blockingFinalizeSinkFactory{
		inner:     baseSF,
		enteredCh: make(chan struct{}),
		releaseCh: make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(blockSF.releaseCh) }) }
	defer release()

	cfg := newLoopbackEngineConfig(rawFS, nil)
	cfg.SinkFactory = blockSF
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, targetDir, algebraic.Some(workDir), task.StateResolving, built.metaBlob, nil)
	cb := newRecordingCallbacks(rawFS, workDir, targetDir, false)
	rawSess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)

	select {
	case <-blockSF.enteredCh:
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for finishDownloadAndNotify to enter DiskSink.FlushAndSync")
	}

	sess.mu.RLock()
	st := sess.storage
	sess.mu.RUnlock()
	if st == nil {
		t.Fatal("expected non-nil storage while blocked in FlushAndSync")
	}

	stopErrCh := make(chan error, 1)
	if gErr := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		return n.Go(func(context.Context) error {
			if isPause {
				stopErrCh <- sess.Pause(context.Background())
			} else {
				stopErrCh <- sess.Cancel(context.Background())
			}
			return nil
		})
	}); gErr != nil {
		t.Fatalf("conc.RunWait: %v", gErr)
	}
	if stopErr := <-stopErrCh; stopErr != nil {
		t.Fatalf("stop err = %v, want nil", stopErr)
	}
	select {
	case <-sess.doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sess.doneCh after stop")
	}

	gotCtxPtr := blockSF.gotCtx.Load()
	if gotCtxPtr == nil || !errors.Is((*gotCtxPtr).Err(), context.Canceled) {
		t.Fatalf("FlushAndSync did not receive canceled nursery ctx: %v", gotCtxPtr)
	}
	retPtr := blockSF.returned.Load()
	if retPtr == nil || !errors.Is(*retPtr, context.Canceled) {
		t.Fatalf("FlushAndSync returned = %v, want context.Canceled", retPtr)
	}
	cb.mu.Lock()
	gotCompleted := cb.completedCnt
	cb.mu.Unlock()
	if gotCompleted != 0 {
		t.Fatalf("OnCompleted fired %d times after cancel during FlushAndSync", gotCompleted)
	}
	select {
	case errVal := <-cb.errCh:
		t.Fatalf("unexpected OnError after cancel during FlushAndSync: %v", errVal)
	default:
	}
	assertStorageModeAndZeroHandles(t, st, storageModeClosed)
	if baseSF.ActiveSinkCount() != 0 || baseSF.Budget().InFlight() != 0 {
		t.Fatalf("sink resources leaked: active=%d inflight=%d", baseSF.ActiveSinkCount(), baseSF.Budget().InFlight())
	}
	eng.mu.Lock()
	pubCl := eng.publicClient
	eng.mu.Unlock()
	if pubCl != nil && len(pubCl.Torrents()) != 0 {
		t.Fatalf("publicClient leaked %d torrents", len(pubCl.Torrents()))
	}
}

type ctxRecord struct {
	op          string
	done        <-chan struct{}
	err         error
	deadline    time.Time
	hasDeadline bool
}

type ctxRecordingSinkFactory struct {
	inner   ports.DiskSinkFactory
	mu      sync.Mutex
	records []ctxRecord
}

func (f *ctxRecordingSinkFactory) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	s, err := f.inner.OpenSink(ctx, cfg)
	if err != nil {
		return nil, err
	}
	rs, ok := s.(ports.ReadableDiskSink)
	if !ok {
		_ = s.Close()
		return nil, errors.New("expected ReadableDiskSink")
	}
	return &ctxRecordingReadableSink{ReadableDiskSink: rs, factory: f}, nil
}

func (f *ctxRecordingSinkFactory) record(op string, ctx context.Context) {
	rec := ctxRecord{op: op}
	if ctx != nil {
		rec.done = ctx.Done()
		rec.err = ctx.Err()
		rec.deadline, rec.hasDeadline = ctx.Deadline()
	}
	f.mu.Lock()
	f.records = append(f.records, rec)
	f.mu.Unlock()
}

func (f *ctxRecordingSinkFactory) last() ctxRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.records[len(f.records)-1]
}

type ctxRecordingReadableSink struct {
	ports.ReadableDiskSink
	factory *ctxRecordingSinkFactory
}

func (s *ctxRecordingReadableSink) Flush(ctx context.Context) error {
	s.factory.record("Flush", ctx)
	return s.ReadableDiskSink.Flush(ctx)
}

func (s *ctxRecordingReadableSink) FlushAndSync(ctx context.Context) error {
	s.factory.record("FlushAndSync", ctx)
	return s.ReadableDiskSink.FlushAndSync(ctx)
}

func (s *ctxRecordingReadableSink) Size(ctx context.Context) (int64, error) {
	s.factory.record("Size", ctx)
	return s.ReadableDiskSink.Size(ctx)
}

type storageCtxHarness struct {
	rawFS  ports.ScopedRootFS
	baseSF *disk.SinkFactory
	recSF  *ctxRecordingSinkFactory
	layout *torrentLayout
	built  builtTestTorrent
	f1Data []byte
	f2Data []byte
}

func newStorageCtxHarness(t *testing.T) *storageCtxHarness {
	t.Helper()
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
	recSF := &ctxRecordingSinkFactory{inner: baseSF}
	seedDir := mustTestDir(t, t.TempDir())
	f1Data := makeDeterministicPayload(16*1024, 0xA1)
	f2Data := makeDeterministicPayload(16*1024, 0xA2)
	built := buildTestTorrent(t, rawFS, seedDir, "ctx-prop", []seedFileSpec{
		{relPath: "f1.bin", data: f1Data},
		{relPath: "f2.bin", data: f2Data},
	}, 16*1024, "", false)
	layout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	return &storageCtxHarness{
		rawFS:  rawFS,
		baseSF: baseSF,
		recSF:  recSF,
		layout: layout,
		built:  built,
		f1Data: f1Data,
		f2Data: f2Data,
	}
}

func (h *storageCtxHarness) openAndWrite(
	t *testing.T,
	ctx context.Context,
	writeBoth bool,
) (pathalg.LocalDir, *scopedTorrentStorage, *scopedTorrentStoragePieceOp) {
	t.Helper()
	dlDir := mustTestDir(t, t.TempDir())
	st := newScopedTorrentStorageWithSink(ctx, h.rawFS, h.recSF, dlDir, dlDir, h.layout, false, nil, nil)
	ti, err := st.OpenTorrent(ctx, &h.built.info, h.built.infoHash)
	if err != nil {
		_ = st.Close()
		t.Fatalf("OpenTorrent: %v", err)
	}
	p0 := ti.Piece(h.built.info.Piece(0))
	if _, err := p0.WriteAt(h.f1Data, 0); err != nil {
		_ = st.Close()
		t.Fatalf("WriteAt(f1): %v", err)
	}
	if writeBoth {
		if _, err := ti.Piece(h.built.info.Piece(1)).WriteAt(h.f2Data, 0); err != nil {
			_ = st.Close()
			t.Fatalf("WriteAt(f2): %v", err)
		}
	}
	return dlDir, st, &scopedTorrentStoragePieceOp{completionErr: func() error { return p0.Completion().Err }}
}

type scopedTorrentStoragePieceOp struct {
	completionErr func() error
}

func assertDirectCtxOp(t *testing.T, name string, got ctxRecord, wantOp string, wantCtx context.Context, wantCanceled bool) {
	t.Helper()
	if got.op != wantOp || got.done != wantCtx.Done() {
		t.Fatalf("%s: got op=%q doneMatch=%v, want op=%q matching ctx", name, got.op, got.done == wantCtx.Done(), wantOp)
	}
	if wantCanceled && !errors.Is(got.err, context.Canceled) {
		t.Fatalf("%s: ctx.Err() = %v, want context.Canceled", name, got.err)
	}
	if got.hasDeadline {
		t.Fatalf("%s: unexpected deadline %v", name, got.deadline)
	}
}

func assertNoActiveSinks(t *testing.T, sf *disk.SinkFactory, where string) {
	t.Helper()
	if sf.ActiveSinkCount() != 0 || sf.Budget().InFlight() != 0 {
		t.Fatalf("sink leaked after %s: active=%d inflight=%d", where, sf.ActiveSinkCount(), sf.Budget().InFlight())
	}
}

func TestBT_ScopedStorageHonorsSessionCtxAndCloseWithoutCancel(t *testing.T) {
	defer verifyNoLeaks(t)
	h := newStorageCtxHarness(t)

	t.Run("completion_and_close_open_handles", h.testCompletionAndCloseOpenHandles)
	t.Run("sync_and_close_writers", h.testSyncAndCloseWriters)
	t.Run("apply_selection_and_finalize_default_ctx", h.testApplySelectionAndFinalizeDefaultCtx)
	t.Run("finalize_context_nil_and_explicit", h.testFinalizeContextNilAndExplicit)
	t.Run("close_sync_on_close_detaches_cancel_and_deadline", h.testCloseSyncOnCloseWithoutCancel)
}

func (h *storageCtxHarness) testCompletionAndCloseOpenHandles(t *testing.T) {
	sessCtx, cancel := context.WithCancel(context.Background())
	_, st, p0 := h.openAndWrite(t, sessCtx, false)
	defer func() { _ = st.Close() }()
	cancel()

	if err := p0.completionErr(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Completion err = %v, want context.Canceled", err)
	}
	assertDirectCtxOp(t, "statSelectedFileLocked", h.recSF.last(), "Size", sessCtx, true)

	if err := st.CloseOpenHandles(); !errors.Is(err, context.Canceled) {
		t.Fatalf("CloseOpenHandles err = %v, want context.Canceled", err)
	}
	assertDirectCtxOp(t, "CloseOpenHandles", h.recSF.last(), "Flush", sessCtx, true)
	assertStorageModeAndZeroHandles(t, st, storageModeDownloading)
	assertNoActiveSinks(t, h.baseSF, "CloseOpenHandles")
}

func (h *storageCtxHarness) testSyncAndCloseWriters(t *testing.T) {
	sessCtx, cancel := context.WithCancel(context.Background())
	_, st, _ := h.openAndWrite(t, sessCtx, false)
	defer func() { _ = st.Close() }()
	cancel()

	if err := st.SyncAndCloseWriters(); !errors.Is(err, context.Canceled) {
		t.Fatalf("SyncAndCloseWriters err = %v, want context.Canceled", err)
	}
	assertDirectCtxOp(t, "SyncAndCloseWriters", h.recSF.last(), "FlushAndSync", sessCtx, true)
	assertStorageModeAndZeroHandles(t, st, storageModeDownloading)
	assertNoActiveSinks(t, h.baseSF, "SyncAndCloseWriters")
}

func (h *storageCtxHarness) testApplySelectionAndFinalizeDefaultCtx(t *testing.T) {
	shortDeadline := sys.NewRealClock().Now().Add(defaultStopAnnounceCap / 2)
	sessCtx, cancel := context.WithDeadline(context.Background(), shortDeadline)
	_, st, _ := h.openAndWrite(t, sessCtx, true)
	defer func() { _ = st.Close() }()
	cancel()

	if err := st.ApplySelection([]bool{false, true}); err != nil {
		t.Fatalf("ApplySelection err = %v, want nil", err)
	}
	gotApply := h.recSF.last()
	if gotApply.op != "Flush" || !errors.Is(gotApply.err, context.Canceled) || !gotApply.hasDeadline || !gotApply.deadline.Equal(shortDeadline) {
		t.Fatalf("ApplySelection: got (op=%q err=%v hasDeadline=%v deadline=%v), want Flush/Canceled/%v",
			gotApply.op, gotApply.err, gotApply.hasDeadline, gotApply.deadline, shortDeadline)
	}
	if err := st.SyncAndReleaseForFinalize(); !errors.Is(err, context.Canceled) {
		t.Fatalf("SyncAndReleaseForFinalize err = %v, want context.Canceled", err)
	}
	gotFin := h.recSF.last()
	if gotFin.op != "FlushAndSync" || gotFin.done != sessCtx.Done() || !errors.Is(gotFin.err, context.Canceled) {
		t.Fatalf("SyncAndReleaseForFinalize: got op=%q doneMatch=%v err=%v", gotFin.op, gotFin.done == sessCtx.Done(), gotFin.err)
	}
	assertStorageModeAndZeroHandles(t, st, storageModeFinalizing)
	assertNoActiveSinks(t, h.baseSF, "ApplySelection+SyncAndRelease")
}

func (h *storageCtxHarness) testFinalizeContextNilAndExplicit(t *testing.T) {
	sessCtxNil, cancelNil := context.WithCancel(context.Background())
	_, stNil, _ := h.openAndWrite(t, sessCtxNil, false)
	defer func() { _ = stNil.Close() }()
	cancelNil()
	var nilCtx context.Context
	if err := stNil.SyncAndReleaseForFinalizeContext(nilCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("SyncAndReleaseForFinalizeContext(nil) err = %v, want context.Canceled", err)
	}
	assertDirectCtxOp(t, "SyncAndReleaseForFinalizeContext(nil)", h.recSF.last(), "FlushAndSync", sessCtxNil, true)
	assertStorageModeAndZeroHandles(t, stNil, storageModeFinalizing)

	sessCtxExp, cancelExp := context.WithCancel(context.Background())
	defer cancelExp()
	_, stExp, _ := h.openAndWrite(t, sessCtxExp, false)
	defer func() { _ = stExp.Close() }()
	customCtx, cancelCustom := context.WithCancel(context.Background())
	cancelCustom()
	if err := stExp.SyncAndReleaseForFinalizeContext(customCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("SyncAndReleaseForFinalizeContext(custom) err = %v, want context.Canceled", err)
	}
	assertDirectCtxOp(t, "SyncAndReleaseForFinalizeContext(custom)", h.recSF.last(), "FlushAndSync", customCtx, true)
	assertStorageModeAndZeroHandles(t, stExp, storageModeFinalizing)
	assertNoActiveSinks(t, h.baseSF, "SyncAndReleaseForFinalizeContext")
}

func (h *storageCtxHarness) testCloseSyncOnCloseWithoutCancel(t *testing.T) {
	closeShortDeadline := sys.NewRealClock().Now().Add(defaultStopAnnounceCap / 2)
	sessCtx, cancel := context.WithDeadline(context.Background(), closeShortDeadline)
	dlDir, st, _ := h.openAndWrite(t, sessCtx, false)
	cancel()

	st.SetSyncOnClose(true)
	if err := st.Close(); err != nil {
		t.Fatalf("Close(syncOnClose=true) with canceled sessionCtx err = %v, want nil", err)
	}
	gotClose := h.recSF.last()
	if gotClose.op != "FlushAndSync" || gotClose.err != nil || !gotClose.hasDeadline || !gotClose.deadline.After(closeShortDeadline) {
		t.Fatalf("Close(syncOnClose=true): got (op=%q err=%v hasDeadline=%v deadline=%v), want FlushAndSync/nil/deadline after %v",
			gotClose.op, gotClose.err, gotClose.hasDeadline, gotClose.deadline, closeShortDeadline)
	}
	assertStorageModeAndZeroHandles(t, st, storageModeClosed)
	assertNoActiveSinks(t, h.baseSF, "Close")
	partDest := mustTestDest(t, h.rawFS.LocalPathFlavor(), "ctx-prop/f1.bin"+DefaultPartSuffix)
	gotSum, gotSize := readScopedFileSHA256(t, h.rawFS, dlDir, partDest)
	if gotSize != int64(len(h.f1Data)) || gotSum != sha256.Sum256(h.f1Data) {
		t.Fatalf("Close(syncOnClose=true) did not persist buffered bytes: size=%d want=%d", gotSize, len(h.f1Data))
	}
}

func TestBT_SessionPauseAndCancelAbortStalledOnMetadataResolved(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("cancel_unblocks_stalled_metadata_callback", func(t *testing.T) {
		runStalledMetadataAbortTest(t, false)
	})
	t.Run("pause_unblocks_stalled_metadata_callback_and_syncs_sink", func(t *testing.T) {
		runStalledMetadataAbortTest(t, true)
	})
}

func runStalledMetadataAbortTest(t *testing.T, isPause bool) {
	t.Helper()

	rawFS := osfs.NewScopedFS()
	countingFS := &syncCountingScopedFS{ScopedRootFS: rawFS, partSuffix: DefaultPartSuffix}
	baseSF, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:           countingFS,
		Clock:        sys.NewRealClock(),
		BlockSize:    512 << 10,
		FlushTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSinkFactory: %v", err)
	}
	inspectSF := &inspectingSinkFactory{inner: baseSF}

	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	payload := makeDeterministicPayload(32*1024, 0xB5)
	built := buildTestTorrent(t, rawFS, seedDir, "abort-setup-sync.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, "", false)

	cfg := newLoopbackEngineConfig(countingFS, nil)
	cfg.SinkFactory = inspectSF
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	metaEntered := make(chan struct{})
	neverReleased := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(neverReleased) }) }
	defer func() {
		release()
		_ = eng.Close()
	}()

	var (
		gotCtxErr  atomic.Pointer[error]
		activeHint atomic.Int32
		errCount   atomic.Int32
	)
	cb := &phaseInspectingCallbacks{
		onMetaCtx: func(ctx context.Context, _ ports.ResolvedMetadata) error {
			enterOnce.Do(func() { close(metaEntered) })
			select {
			case <-ctx.Done():
				cErr := ctx.Err()
				gotCtxErr.Store(&cErr)
				return cErr
			case <-neverReleased:
				return nil
			}
		},
		onStateHint: func(state task.TaskStateKind) {
			if state == task.StateActive {
				activeHint.Add(1)
			}
		},
		onError: func(task.ErrorKind, error) {
			errCount.Add(1)
		},
	}

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	rawSess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)

	select {
	case <-metaEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnMetadataResolved entry")
	}

	sess.mu.RLock()
	st := sess.storage
	sess.mu.RUnlock()
	if st == nil {
		t.Fatal("expected non-nil s.storage during OnMetadataResolved")
	}
	torImpl, err := st.OpenTorrent(context.Background(), &built.info, built.infoHash)
	if err != nil {
		t.Fatalf("st.OpenTorrent: %v", err)
	}
	piece0 := payload[:16*1024]
	if nw, wErr := torImpl.Piece(built.info.Piece(0)).WriteAt(piece0, 0); wErr != nil || nw != len(piece0) {
		t.Fatalf("Piece(0).WriteAt = (%d, %v), want (%d, nil)", nw, wErr, len(piece0))
	}

	stopErr := func() error {
		if isPause {
			return sess.Pause(context.Background())
		}
		return sess.Cancel(context.Background())
	}()
	if stopErr != nil {
		t.Fatalf("stop err = %v, want nil", stopErr)
	}
	<-sess.doneCh

	errPtr := gotCtxErr.Load()
	if errPtr == nil || !errors.Is(*errPtr, context.Canceled) {
		t.Fatalf("OnMetadataResolved did not observe context.Canceled from nursery.Context(): %v", errPtr)
	}
	if activeHint.Load() != 0 || errCount.Load() != 0 {
		t.Fatalf("unexpected callbacks after abort: activeHint=%d onError=%d", activeHint.Load(), errCount.Load())
	}
	assertAbortSetupSyncResult(t, &abortSetupHarness{
		rawFS:      rawFS,
		countingFS: countingFS,
		baseSF:     baseSF,
		inspectSF:  inspectSF,
		dlDir:      dlDir,
		eng:        eng,
		sess:       sess,
		st:         st,
		piece0:     piece0,
	}, isPause)
}
