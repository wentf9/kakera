package bt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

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

type openModeCountingFS struct {
	ports.ScopedRootFS
	rwOpens    atomic.Int64
	roOpens    atomic.Int64
	openCount  atomic.Int64
	onBeforeRO func(dir pathalg.LocalDir, dest pathalg.LocalRootedDest)
}

func (f *openModeCountingFS) OpenRandomAccess(
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	perm fs.FileMode,
) (ports.RandomAccessFile, error) {
	f.rwOpens.Add(1)
	raf, err := f.ScopedRootFS.OpenRandomAccess(dir, dest, perm)
	if err != nil {
		return nil, err
	}
	f.openCount.Add(1)
	return &openHandleTrackingRAF{RandomAccessFile: raf, openCount: &f.openCount}, nil
}

func (f *openModeCountingFS) OpenRandomAccessReadOnly(
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
) (ports.RandomAccessFile, error) {
	f.roOpens.Add(1)
	if f.onBeforeRO != nil {
		f.onBeforeRO(dir, dest)
	}
	raf, err := f.ScopedRootFS.OpenRandomAccessReadOnly(dir, dest)
	if err != nil {
		return nil, err
	}
	f.openCount.Add(1)
	return &openHandleTrackingRAF{RandomAccessFile: raf, openCount: &f.openCount}, nil
}

type gatedCloseScopedFS struct {
	ports.ScopedRootFS
	closeErr    error
	closeHit    chan struct{}
	releaseCh   chan struct{}
	closeHooked atomic.Bool
}

func (f *gatedCloseScopedFS) OpenRandomAccessReadOnly(
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
) (ports.RandomAccessFile, error) {
	raf, err := f.ScopedRootFS.OpenRandomAccessReadOnly(dir, dest)
	if err != nil {
		return nil, err
	}
	return &gatedCloseRAF{RandomAccessFile: raf, parent: f}, nil
}

type gatedCloseRAF struct {
	ports.RandomAccessFile
	parent *gatedCloseScopedFS
}

func (r *gatedCloseRAF) Close() error {
	if r.parent.closeHooked.CompareAndSwap(false, true) {
		close(r.parent.closeHit)
		<-r.parent.releaseCh
		_ = r.RandomAccessFile.Close()
		return r.parent.closeErr
	}
	return r.RandomAccessFile.Close()
}

func TestBT_ReadMissingFileNeverCreatesPhantomFileOrDir(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("downloading_mode_missing_nested_part_creates_zero_phantoms", runDownloadingMissingReadNoPhantomTest)
	t.Run("seeding_mode_vanishing_file_during_move_creates_zero_phantoms", runSeedingVanishedReadNoPhantomTest)
}

func runDownloadingMissingReadNoPhantomTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	countFS := &openModeCountingFS{ScopedRootFS: rawFS}
	workRaw := t.TempDir()
	workDir := mustTestDir(t, workRaw)

	const pieceLen = 16384
	info := &metainfo.Info{
		Name:        "phantom-dl",
		PieceLength: pieceLen,
		Files: []metainfo.FileInfo{
			{Path: []string{"nested", "movie.bin"}, Length: pieceLen},
		},
		Pieces: make([]byte, 20),
	}
	layout, err := buildTorrentLayout(info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), countFS, workDir, workDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(info.Piece(0)).ReadAt(make([]byte, 64), 0); !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt(missing downloading) = %v, want io.EOF", err)
	}
	if countFS.rwOpens.Load() != 0 || countFS.roOpens.Load() != 1 {
		t.Fatalf("opens: rw=%d ro=%d, want rw=0 ro=1", countFS.rwOpens.Load(), countFS.roOpens.Load())
	}
	if _, err := os.Lstat(filepath.Join(workRaw, "phantom-dl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("downloading read created phantom dir/file: %v", err)
	}
}

func runSeedingVanishedReadNoPhantomTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)

	const pieceLen = 16384
	info := &metainfo.Info{
		Name:        "relocated-root",
		PieceLength: pieceLen,
		Files: []metainfo.FileInfo{
			{Path: []string{"season1", "ep01.mkv"}, Length: pieceLen},
		},
		Pieces: make([]byte, 20),
	}
	layout, err := buildTorrentLayout(info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}

	// Simulate the file vanishing right before OpenRandomAccessReadOnly runs (former Lstat->Open TOCTOU).
	filePath := filepath.Join(targetRaw, "relocated-root", "season1", "ep01.mkv")
	if err := os.MkdirAll(filepath.Dir(filePath), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filePath, makeDeterministicPayload(pieceLen, 0x41), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	var vanished atomic.Bool
	countFS := &openModeCountingFS{
		ScopedRootFS: rawFS,
		onBeforeRO: func(pathalg.LocalDir, pathalg.LocalRootedDest) {
			if vanished.CompareAndSwap(false, true) {
				_ = os.RemoveAll(filepath.Join(targetRaw, "relocated-root"))
			}
		},
	}

	st := newScopedTorrentStorage(context.Background(), countFS, targetDir, targetDir, layout, true, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(info.Piece(0)).ReadAt(make([]byte, 64), 0); !errors.Is(err, ErrSeedingFileMissing) {
		t.Fatalf("ReadAt(vanished seeding) = %v, want ErrSeedingFileMissing", err)
	}
	if countFS.rwOpens.Load() != 0 || countFS.roOpens.Load() != 1 {
		t.Fatalf("opens: rw=%d ro=%d, want rw=0 ro=1", countFS.rwOpens.Load(), countFS.roOpens.Load())
	}
	if _, err := os.Lstat(filepath.Join(targetRaw, "relocated-root")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("seeding read recreated phantom dir/file after move: %v", err)
	}
}

func TestBT_ReadOnly0444FileSeedsCleanly(t *testing.T) {
	defer verifyNoLeaks(t)

	rawFS := osfs.NewScopedFS()
	countFS := &openModeCountingFS{ScopedRootFS: rawFS}
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)

	const pieceLen = 16384
	payload := makeDeterministicPayload(2*pieceLen, 0x7E)
	built := buildTestTorrent(t, rawFS, targetDir, "ro-media.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, pieceLen, "", false)

	roFile := filepath.Join(targetRaw, "ro-media.bin")
	if err := os.Chmod(roFile, 0o444); err != nil {
		t.Fatalf("Chmod 0444: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(roFile, 0o600) })

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		if _, err := rawFS.OpenRandomAccess(targetDir, mustRootedDest(t, "ro-media.bin"), 0o600); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("OpenRandomAccess on 0444 = %v, want fs.ErrPermission", err)
		}
	}

	layout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), countFS, targetDir, targetDir, layout, true, nil)
	ti, err := st.OpenTorrent(context.Background(), &built.info, built.infoHash)
	if err != nil {
		_ = st.Close()
		t.Fatalf("OpenTorrent: %v", err)
	}

	for pi := range 2 {
		buf := make([]byte, pieceLen)
		if _, err := ti.Piece(built.info.Piece(pi)).ReadAt(buf, 0); err != nil {
			_ = st.Close()
			t.Fatalf("ReadAt piece %d on 0444 file: %v", pi, err)
		}
		want := payload[pi*pieceLen : (pi+1)*pieceLen]
		if !bytes.Equal(buf, want) {
			_ = st.Close()
			t.Fatalf("piece %d payload mismatch on 0444 file", pi)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("st.Close: %v", err)
	}
	if countFS.rwOpens.Load() != 0 || countFS.roOpens.Load() == 0 {
		t.Fatalf("0444 seeding opens: rw=%d ro=%d, want rw=0 ro>0", countFS.rwOpens.Load(), countFS.roOpens.Load())
	}

	// End-to-end initialSeed session on the 0444 read-only file.
	eng, err := NewEngine(newLoopbackEngineConfig(countFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, targetDir, algebraic.None[pathalg.LocalDir](), task.StateSeeding, built.metaBlob, nil)
	tk.Files = []task.TaskFile{{
		Index:           0,
		RelPath:         mustRootedDest(t, "ro-media.bin"),
		Length:          int64(len(payload)),
		CompletedLength: int64(len(payload)),
		Selected:        true,
	}}
	tk.Progress = task.TaskProgress{
		TotalLength:     int64(len(payload)),
		CompletedLength: int64(len(payload)),
		PieceLength:     pieceLen,
		NumPieces:       2,
		Bitfield:        []byte{0xc0},
	}
	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()
	cb := newRecordingCallbacks(rawFS, targetDir, targetDir, false)

	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start(0444): %v", err)
	}
	sess := rawSess.(*Session)
	waitForPhase(t, sess, phaseSeeding, 5*time.Second)

	if err := sess.Pause(context.Background()); err != nil {
		t.Fatalf("Pause(0444): %v", err)
	}
	<-sess.doneCh

	select {
	case gotErr := <-cb.errCh:
		t.Fatalf("unexpected OnError seeding 0444 file: %v", gotErr)
	default:
	}
	if countFS.rwOpens.Load() != 0 {
		t.Fatalf("expected 0 OpenRandomAccess calls during 0444 seeding, got %d", countFS.rwOpens.Load())
	}
	if countFS.openCount.Load() != 0 {
		t.Fatalf("leaked handles after 0444 seeding pause: %d", countFS.openCount.Load())
	}
}

func TestBT_DownloadModeReadOnlyHandleUpgradesToWriteAndFinalizesCleanly(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("read_then_write_upgrades_ro_raf_and_syncs_on_finalize", func(t *testing.T) {
		runDownloadReadThenWriteUpgradeTest(t, false)
	})
	t.Run("read_then_write_with_disk_sink_closes_ro_raf", func(t *testing.T) {
		runDownloadReadThenWriteUpgradeTest(t, true)
	})
	t.Run("read_only_resumed_part_finalizes_without_err_readonly", runDownloadReadOnlyFinalizeWithoutWriteTest)
}

func runDownloadReadThenWriteUpgradeTest(t *testing.T, withSink bool) {
	t.Helper()
	rawFS := osfs.NewScopedFS()
	countFS := &openModeCountingFS{ScopedRootFS: rawFS}
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	const pieceLen = 16384
	piece0 := makeDeterministicPayload(pieceLen, 0x11)
	piece1 := makeDeterministicPayload(pieceLen, 0x22)
	info := &metainfo.Info{
		Name:        "upgrade.bin",
		Length:      2 * pieceLen,
		PieceLength: pieceLen,
		Pieces:      make([]byte, 2*20),
	}
	layout, err := buildTorrentLayout(info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	writeSeedFile(t, rawFS, workDir, layout.files[0].partDest, piece0)

	var sinkFactory ports.DiskSinkFactory
	if withSink {
		factory, fErr := disk.NewSinkFactory(disk.FactoryConfig{
			FS:           countFS,
			Clock:        sys.NewRealClock(),
			BlockSize:    512 << 10,
			FlushTimeout: 10 * time.Second,
		})
		if fErr != nil {
			t.Fatalf("NewSinkFactory: %v", fErr)
		}
		sinkFactory = factory
	}

	st := newScopedTorrentStorageWithSink(context.Background(), countFS, sinkFactory, workDir, targetDir, layout, false, nil, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}

	got0 := make([]byte, pieceLen)
	if _, err := ti.Piece(info.Piece(0)).ReadAt(got0, 0); err != nil {
		t.Fatalf("ReadAt piece 0: %v", err)
	}
	if !bytes.Equal(got0, piece0) {
		t.Fatal("piece 0 read mismatch")
	}
	st.mu.RLock()
	roAfterRead := st.files[0].raf != nil && st.files[0].rafReadOnly
	st.mu.RUnlock()
	if !roAfterRead {
		t.Fatal("expected cached read-only raf after ReadAt")
	}

	// Write piece 1 to the same file: must upgrade cleanly without ErrReadOnly.
	if _, err := ti.Piece(info.Piece(1)).WriteAt(piece1, 0); err != nil {
		t.Fatalf("WriteAt piece 1 after read-only open: %v", err)
	}

	got1 := make([]byte, pieceLen)
	if _, err := ti.Piece(info.Piece(1)).ReadAt(got1, 0); err != nil {
		t.Fatalf("ReadAt piece 1 after upgrade: %v", err)
	}
	if !bytes.Equal(got1, piece1) {
		t.Fatal("piece 1 read mismatch after upgrade")
	}

	if err := st.SyncAndReleaseForFinalize(); err != nil {
		t.Fatalf("SyncAndReleaseForFinalize: %v", err)
	}
	if countFS.openCount.Load() != 0 {
		t.Fatalf("open handle leak after finalize: %d", countFS.openCount.Load())
	}
}

func runDownloadReadOnlyFinalizeWithoutWriteTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	countFS := &openModeCountingFS{ScopedRootFS: rawFS}
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	const pieceLen = 16384
	payload := makeDeterministicPayload(pieceLen, 0x55)
	info := &metainfo.Info{
		Name:        "resumed-complete.bin",
		Length:      pieceLen,
		PieceLength: pieceLen,
		Pieces:      make([]byte, 20),
	}
	layout, err := buildTorrentLayout(info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	writeSeedFile(t, rawFS, workDir, layout.files[0].partDest, payload)

	st := newScopedTorrentStorage(context.Background(), countFS, workDir, targetDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	buf := make([]byte, pieceLen)
	if _, err := ti.Piece(info.Piece(0)).ReadAt(buf, 0); err != nil {
		t.Fatalf("ReadAt resumed complete part: %v", err)
	}
	if !bytes.Equal(buf, payload) {
		t.Fatal("resumed complete part payload mismatch")
	}

	// Never written in this session: SyncAndReleaseForFinalize must NOT call Sync() on the read-only handle.
	if err := st.SyncAndReleaseForFinalize(); err != nil {
		t.Fatalf("SyncAndReleaseForFinalize on read-only handle: %v", err)
	}
	if countFS.rwOpens.Load() != 0 || countFS.openCount.Load() != 0 {
		t.Fatalf("rwOpens=%d openCount=%d, want 0/0", countFS.rwOpens.Load(), countFS.openCount.Load())
	}
}

func TestBT_EnterSeedingModeNonCancelCloseErrorEmitsOnError(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("emits_on_error_after_teardown_instead_of_stranding", runEnterSeedingCloseErrEmitsOnErrorTest)
	t.Run("concurrent_pause_suppresses_spurious_on_error", func(t *testing.T) {
		runEnterSeedingCloseErrConcurrentStopTest(t, true)
	})
	t.Run("concurrent_cancel_suppresses_spurious_on_error", func(t *testing.T) {
		runEnterSeedingCloseErrConcurrentStopTest(t, false)
	})
	t.Run("pre_canceled_ctx_does_not_emit_on_error", runEnterSeedingPreCanceledCtxTest)
}

type enterSeedingHarness struct {
	eng     *Engine
	cl      *torrent.Client
	st      *scopedTorrentStorage
	sess    *Session
	nursery *conc.Nursery
}

func newEnterSeedingHarness(
	t *testing.T,
	scopedFS ports.ScopedRootFS,
	cb ports.SessionCallbacks,
) *enterSeedingHarness {
	t.Helper()
	rawFS := osfs.NewScopedFS()
	targetDir := mustTestDir(t, t.TempDir())
	payload := makeDeterministicPayload(16*1024, 0x9A)
	built := buildTestTorrent(t, rawFS, targetDir, "enter-seed-err.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(scopedFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })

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
	st := newScopedTorrentStorage(context.Background(), scopedFS, targetDir, targetDir, layout, true, nil)
	t.Cleanup(func() { _ = st.Close() })

	spec, err := torrent.TorrentSpecFromMetaInfoErr(parsed.metaInfo)
	if err != nil {
		t.Fatalf("TorrentSpecFromMetaInfoErr: %v", err)
	}
	spec.Storage = st
	spec.DisallowDataDownload = true
	tor, addedNew, err := cl.AddTorrentSpec(spec)
	if err != nil || !addedNew {
		t.Fatalf("AddTorrentSpec: addedNew=%v err=%v", addedNew, err)
	}
	t.Cleanup(tor.Drop)
	<-tor.GotInfo()

	// Deterministically open the read-only handle so EnterSeedingMode must close it.
	ti, err := st.OpenTorrent(context.Background(), &parsed.info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(parsed.info.Piece(0)).ReadAt(make([]byte, 64), 0); err != nil {
		t.Fatalf("ReadAt open handle: %v", err)
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	t.Cleanup(func() { _ = nursery.Close() })

	sess := newInitializingTestSession(eng, targetDir, cb, nursery, defaultTestEffectiveOptions())
	sess.initialSeed = true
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
	return &enterSeedingHarness{eng: eng, cl: cl, st: st, sess: sess, nursery: nursery}
}

func runEnterSeedingCloseErrEmitsOnErrorTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	simCloseErr := errors.New("simulated EIO on EnterSeedingMode close")
	failFS := &failingCloseScopedFS{ScopedRootFS: rawFS, closeErr: simCloseErr}

	var (
		onErrCalled    atomic.Bool
		phaseAtOnErr   atomic.Int32
		stModeAtOnErr  atomic.Uint32
		liveTorAtOnErr atomic.Int32
		torNilAtOnErr  atomic.Bool
		hRef           atomic.Pointer[enterSeedingHarness]
	)
	cb := &phaseInspectingCallbacks{
		onError: func(_ task.ErrorKind, gotErr error) {
			if !errors.Is(gotErr, simCloseErr) {
				t.Errorf("OnError err = %v, want %v", gotErr, simCloseErr)
			}
			h := hRef.Load()
			phaseAtOnErr.Store(int32(h.sess.currentPhase()))
			h.st.mu.RLock()
			stModeAtOnErr.Store(uint32(h.st.mode))
			h.st.mu.RUnlock()
			liveTorAtOnErr.Store(int32(len(h.cl.Torrents())))
			h.sess.mu.RLock()
			torNilAtOnErr.Store(h.sess.tor == nil)
			h.sess.mu.RUnlock()
			onErrCalled.Store(true)
		},
	}

	h := newEnterSeedingHarness(t, failFS, cb)
	hRef.Store(h)

	h.sess.runSeedingPhase(h.nursery.Context(), false)

	if !onErrCalled.Load() {
		t.Fatal("expected cb.OnError on non-cancel EnterSeedingMode close error")
	}
	if failFS.closeCalls.Load() < 1 {
		t.Fatalf("expected >= 1 failing Close call, got %d", failFS.closeCalls.Load())
	}
	if got := btSessionPhase(phaseAtOnErr.Load()); got != phaseClosed {
		t.Fatalf("phase at OnError = %s, want phaseClosed", got)
	}
	if got := storageMode(stModeAtOnErr.Load()); got != storageModeClosed {
		t.Fatalf("storage mode at OnError = %v, want storageModeClosed", got)
	}
	if got := liveTorAtOnErr.Load(); got != 0 {
		t.Fatalf("live torrents at OnError = %d, want 0", got)
	}
	if !torNilAtOnErr.Load() {
		t.Fatal("expected sess.tor == nil before OnError")
	}
}

func runEnterSeedingCloseErrConcurrentStopTest(t *testing.T, usePause bool) {
	t.Helper()
	rawFS := osfs.NewScopedFS()
	simCloseErr := errors.New("simulated EIO on gated EnterSeedingMode close")
	gateFS := &gatedCloseScopedFS{
		ScopedRootFS: rawFS,
		closeErr:     simCloseErr,
		closeHit:     make(chan struct{}),
		releaseCh:    make(chan struct{}),
	}

	var errCount atomic.Int32
	cb := &phaseInspectingCallbacks{
		onError: func(task.ErrorKind, error) { errCount.Add(1) },
	}
	h := newEnterSeedingHarness(t, gateFS, cb)

	if err := h.nursery.Go(func(ctx context.Context) error {
		defer close(h.sess.doneCh)
		h.sess.runSeedingPhase(ctx, false)
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go: %v", err)
	}

	select {
	case <-gateFS.closeHit:
	case <-time.After(5 * time.Second):
		close(gateFS.releaseCh)
		t.Fatal("timed out waiting for EnterSeedingMode Close")
	}

	stopDone := make(chan error, 1)
	if err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(context.Context) error {
			if usePause {
				stopDone <- h.sess.Pause(context.Background())
			} else {
				stopDone <- h.sess.Cancel(context.Background())
			}
			return nil
		}); gErr != nil {
			return gErr
		}
		waitCondition(t, 5*time.Second, "Pause/Cancel sets stopped=true", func() bool {
			return h.sess.stopped.Load()
		})
		close(gateFS.releaseCh)
		return nil
	}); err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	if err := <-stopDone; err != nil {
		t.Fatalf("Pause/Cancel returned error: %v", err)
	}
	<-h.sess.doneCh

	if got := errCount.Load(); got != 0 {
		t.Fatalf("emitted %d spurious OnError callbacks after concurrent Pause/Cancel", got)
	}
	if h.sess.currentPhase() != phaseClosed {
		t.Fatalf("phase = %s, want phaseClosed", h.sess.currentPhase())
	}
	if got := len(h.cl.Torrents()); got != 0 {
		t.Fatalf("leaked %d torrents in client", got)
	}
}

func runEnterSeedingPreCanceledCtxTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	failFS := &failingCloseScopedFS{ScopedRootFS: rawFS, closeErr: errors.New("should not trigger OnError")}

	var errCount atomic.Int32
	cb := &phaseInspectingCallbacks{
		onError: func(task.ErrorKind, error) { errCount.Add(1) },
	}
	h := newEnterSeedingHarness(t, failFS, cb)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	h.sess.runSeedingPhase(canceledCtx, false)

	if got := errCount.Load(); got != 0 {
		t.Fatalf("pre-canceled ctx emitted %d OnError callbacks, want 0", got)
	}
	if got := len(h.cl.Torrents()); got != 0 {
		t.Fatalf("leaked %d torrents after pre-canceled exit", got)
	}
	h.st.mu.RLock()
	mode := h.st.mode
	h.st.mu.RUnlock()
	if mode != storageModeClosed {
		t.Fatalf("storage mode = %v, want storageModeClosed", mode)
	}
}
