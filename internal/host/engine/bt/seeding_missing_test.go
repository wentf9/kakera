package bt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type openHandleTrackingFS struct {
	ports.ScopedRootFS
	openCount atomic.Int64
	totalOpen atomic.Int64
}

func (f *openHandleTrackingFS) OpenRandomAccess(
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	perm fs.FileMode,
) (ports.RandomAccessFile, error) {
	raf, err := f.ScopedRootFS.OpenRandomAccess(dir, dest, perm)
	if err != nil {
		return nil, err
	}
	f.openCount.Add(1)
	f.totalOpen.Add(1)
	return &openHandleTrackingRAF{RandomAccessFile: raf, openCount: &f.openCount}, nil
}

func (f *openHandleTrackingFS) OpenRandomAccessReadOnly(
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
) (ports.RandomAccessFile, error) {
	raf, err := f.ScopedRootFS.OpenRandomAccessReadOnly(dir, dest)
	if err != nil {
		return nil, err
	}
	f.openCount.Add(1)
	f.totalOpen.Add(1)
	return &openHandleTrackingRAF{RandomAccessFile: raf, openCount: &f.openCount}, nil
}

type openHandleTrackingRAF struct {
	ports.RandomAccessFile
	openCount *atomic.Int64
	closed    atomic.Bool
}

func (r *openHandleTrackingRAF) Close() error {
	if r.closed.CompareAndSwap(false, true) {
		r.openCount.Add(-1)
	}
	return r.RandomAccessFile.Close()
}

type errorHookCallbacks struct {
	*recordingCallbacks
	onErrorHook func(kind task.ErrorKind, err error)
}

func (c *errorHookCallbacks) OnError(kind task.ErrorKind, err error) {
	if c.onErrorHook != nil {
		c.onErrorHook(kind, err)
	}
	c.recordingCallbacks.OnError(kind, err)
}

func TestBT_SeedingMissingErrorKindMapping(t *testing.T) {
	t.Parallel()
	for _, err := range []error{
		ErrSeedingFileMissing,
		ports.ErrNotFound,
		seedingMissingErr(mustRootedDest(t, "movie/video.mkv")),
	} {
		if got := errorKindForBT(err); got != task.ErrorNotFound {
			t.Fatalf("errorKindForBT(%v) = %v, want %v", err, got, task.ErrorNotFound)
		}
	}
}

func mustRootedDest(t *testing.T, rel string) pathalg.LocalRootedDest {
	t.Helper()
	dest, err := pathalg.LocalRootedDestFromComponentsFor(osfs.NewScopedFS().LocalPathFlavor(), strings.Split(rel, "/")...)
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor(%q): %v", rel, err)
	}
	return dest
}

func TestBT_SeedingMarkNotCompletePreservesCompletedPiece(t *testing.T) {
	defer verifyNoLeaks(t)

	rawFS := osfs.NewScopedFS()
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	const pieceLen = 16384
	info := &metainfo.Info{
		Name:        "seed-guard.bin",
		Length:      2 * pieceLen,
		PieceLength: pieceLen,
		Pieces:      make([]byte, 2*20),
	}
	layout, err := buildTorrentLayout(info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), rawFS, workDir, targetDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	p0 := ti.Piece(info.Piece(0))
	p1 := ti.Piece(info.Piece(1))

	// In downloading mode, MarkNotComplete downgrades complete -> incomplete.
	if err := p0.MarkComplete(); err != nil {
		t.Fatalf("MarkComplete(downloading): %v", err)
	}
	if err := p0.MarkNotComplete(); err != nil {
		t.Fatalf("MarkNotComplete(downloading): %v", err)
	}
	if c := p0.Completion(); !c.Ok || c.Complete {
		t.Fatalf("downloading MarkNotComplete Completion = %+v, want {Ok:true Complete:false}", c)
	}

	// Mark piece 0 complete, leave piece 1 unknown, then enter seeding mode.
	if err := p0.MarkComplete(); err != nil {
		t.Fatalf("MarkComplete(before seeding): %v", err)
	}
	if err := st.EnterSeedingMode(); err != nil {
		t.Fatalf("EnterSeedingMode: %v", err)
	}

	// In seeding mode, MarkNotComplete must NOT downgrade piece 0.
	if err := p0.MarkNotComplete(); err != nil {
		t.Fatalf("MarkNotComplete(seeding complete): %v", err)
	}
	if c := p0.Completion(); !c.Ok || !c.Complete {
		t.Fatalf("seeding MarkNotComplete downgraded piece 0: %+v, want {Ok:true Complete:true}", c)
	}

	// Unknown piece 1 is not already pieceCompletionComplete and may transition to incomplete.
	if err := p1.MarkNotComplete(); err != nil {
		t.Fatalf("MarkNotComplete(seeding unknown): %v", err)
	}
	if c := p1.Completion(); !c.Ok || c.Complete {
		t.Fatalf("seeding MarkNotComplete on unknown piece 1 = %+v, want {Ok:true Complete:false}", c)
	}
}

func TestBT_SeedingStorageReadMissingAndTruncatedNeverReturnsEOFOrDowngrades(t *testing.T) {
	defer verifyNoLeaks(t)

	rawFS := osfs.NewScopedFS()
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)

	const pieceLen = 16384
	file0Data := makeDeterministicPayload(pieceLen, 0x31)
	file1Data := makeDeterministicPayload(pieceLen, 0x32)
	built := buildTestTorrent(t, rawFS, targetDir, "multi-seed", []seedFileSpec{
		{relPath: "a.bin", data: file0Data},
		{relPath: "b.bin", data: file1Data},
		{relPath: "unselected.bin", data: makeDeterministicPayload(pieceLen, 0x33)},
		{relPath: "empty.bin", data: nil},
	}, pieceLen, "", false)

	sel := mustParseSelection(t, "0,1,3")
	opts := defaultTestEffectiveOptions()
	opts.SelectFile = algebraic.Some(sel)
	layout, err := buildTorrentLayout(&built.info, opts, nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}

	t.Run("deleted_unopened_file_returns_ErrSeedingFileMissing_through_storage_wrapper", func(t *testing.T) {
		runDeletedUnopenedSeedingReadTest(t, rawFS, targetRaw, targetDir, built, layout, file0Data, pieceLen)
	})
	t.Run("truncated_open_file_fast_path_returns_ErrSeedingFileMissing", func(t *testing.T) {
		runTruncatedOpenFastPathSeedingReadTest(t, rawFS, targetRaw, targetDir, built, layout, file1Data, pieceLen)
	})
	t.Run("truncated_open_file_slow_path_across_files_returns_ErrSeedingFileMissing", func(t *testing.T) {
		runTruncatedOpenSlowPathSeedingReadTest(t, rawFS)
	})
	t.Run("verify_detects_truncated_and_deleted_zero_length_file", func(t *testing.T) {
		runVerifyTruncatedAndZeroLengthSeedingFileTest(t, rawFS, targetRaw, targetDir, layout, file0Data, pieceLen)
	})
}

func assertSeedingMissingReadResult(t *testing.T, st *scopedTorrentStorage, p storage.Piece, readErr error) {
	t.Helper()
	if !errors.Is(readErr, ErrSeedingFileMissing) {
		t.Fatalf("ReadAt err = %v, want ErrSeedingFileMissing", readErr)
	}
	if errors.Is(readErr, io.EOF) {
		t.Fatalf("ReadAt must not return io.EOF: %v", readErr)
	}
	if c := p.Completion(); !c.Ok || !c.Complete {
		t.Fatalf("piece completion after missing read = %+v, want Complete=true", c)
	}
	select {
	case <-st.SeedingMissingCh():
	default:
		t.Fatal("expected SeedingMissingCh to be closed immediately after read miss")
	}
	if !errors.Is(st.SeedingMissingErr(), ErrSeedingFileMissing) {
		t.Fatalf("SeedingMissingErr() = %v, want ErrSeedingFileMissing", st.SeedingMissingErr())
	}
}

func runDeletedUnopenedSeedingReadTest(
	t *testing.T,
	rawFS ports.ScopedRootFS,
	targetRaw string,
	targetDir pathalg.LocalDir,
	built builtTestTorrent,
	layout *torrentLayout,
	file0Data []byte,
	pieceLen int64,
) {
	st := newScopedTorrentStorage(context.Background(), rawFS, targetDir, targetDir, layout, true, nil)
	defer func() { _ = st.Close() }()

	// Use anacrolix/torrent's storage.Client wrapper to exercise wrappers.go Piece.ReadAt.
	wrappedTor, err := storage.NewClient(st).OpenTorrent(context.Background(), &built.info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	p0 := wrappedTor.Piece(built.info.Piece(0))
	if err := p0.MarkComplete(); err != nil {
		t.Fatalf("MarkComplete: %v", err)
	}

	// Delete unselected file: VerifySeedingFilesPresent must ignore unselected files.
	if err := os.Remove(filepath.Join(targetRaw, "multi-seed", "unselected.bin")); err != nil {
		t.Fatalf("remove unselected: %v", err)
	}
	defer writeSeedFile(t, rawFS, targetDir, layout.files[2].relPath, makeDeterministicPayload(int(pieceLen), 0x33))
	if err := st.VerifySeedingFilesPresent(); err != nil {
		t.Fatalf("VerifySeedingFilesPresent with deleted unselected file: %v", err)
	}

	// Delete selected a.bin before it has been opened.
	if err := os.Remove(filepath.Join(targetRaw, "multi-seed", "a.bin")); err != nil {
		t.Fatalf("remove a.bin: %v", err)
	}
	defer writeSeedFile(t, rawFS, targetDir, layout.files[0].relPath, file0Data)

	_, readErr := p0.ReadAt(make([]byte, pieceLen/2), 0)
	assertSeedingMissingReadResult(t, st, p0, readErr)
}

func runTruncatedOpenFastPathSeedingReadTest(
	t *testing.T,
	rawFS ports.ScopedRootFS,
	targetRaw string,
	targetDir pathalg.LocalDir,
	built builtTestTorrent,
	layout *torrentLayout,
	file1Data []byte,
	pieceLen int64,
) {
	st := newScopedTorrentStorage(context.Background(), rawFS, targetDir, targetDir, layout, true, nil)
	defer func() { _ = st.Close() }()

	wrappedTor, err := storage.NewClient(st).OpenTorrent(context.Background(), &built.info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	p1 := wrappedTor.Piece(built.info.Piece(1))
	if err := p1.MarkComplete(); err != nil {
		t.Fatalf("MarkComplete: %v", err)
	}
	// Initial read opens f.raf so subsequent reads hit tryReadFastRLocked.
	if _, err := p1.ReadAt(make([]byte, 1024), 0); err != nil {
		t.Fatalf("initial ReadAt(p1): %v", err)
	}
	if err := os.Truncate(filepath.Join(targetRaw, "multi-seed", "b.bin"), 512); err != nil {
		t.Fatalf("Truncate(b.bin): %v", err)
	}
	defer writeSeedFile(t, rawFS, targetDir, layout.files[1].relPath, file1Data)

	_, readErr := p1.ReadAt(make([]byte, pieceLen), 0)
	assertSeedingMissingReadResult(t, st, p1, readErr)
}

func runTruncatedOpenSlowPathSeedingReadTest(t *testing.T, rawFS ports.ScopedRootFS) {
	const crossPieceLen = 16384
	crossRaw := t.TempDir()
	crossDir := mustTestDir(t, crossRaw)
	crossBuilt := buildTestTorrent(t, rawFS, crossDir, "cross-seed", []seedFileSpec{
		{relPath: "first.bin", data: makeDeterministicPayload(8192, 0x41)},
		{relPath: "second.bin", data: makeDeterministicPayload(8192, 0x42)},
	}, crossPieceLen, "", false)
	crossLayout, err := buildTorrentLayout(&crossBuilt.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), rawFS, crossDir, crossDir, crossLayout, true, nil)
	defer func() { _ = st.Close() }()

	wrappedTor, err := storage.NewClient(st).OpenTorrent(context.Background(), &crossBuilt.info, crossBuilt.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	p0 := wrappedTor.Piece(crossBuilt.info.Piece(0))
	if err := p0.MarkComplete(); err != nil {
		t.Fatalf("MarkComplete: %v", err)
	}
	// Read only from first.bin so first.bin has raf != nil while second.bin has raf == nil (forces readAcrossFilesLocked).
	if _, err := p0.ReadAt(make([]byte, 1024), 0); err != nil {
		t.Fatalf("initial ReadAt(first.bin): %v", err)
	}
	if err := os.Truncate(filepath.Join(crossRaw, "cross-seed", "first.bin"), 2048); err != nil {
		t.Fatalf("Truncate(first.bin): %v", err)
	}
	_, readErr := p0.ReadAt(make([]byte, crossPieceLen), 0)
	assertSeedingMissingReadResult(t, st, p0, readErr)
}

func runVerifyTruncatedAndZeroLengthSeedingFileTest(
	t *testing.T,
	rawFS ports.ScopedRootFS,
	targetRaw string,
	targetDir pathalg.LocalDir,
	layout *torrentLayout,
	file0Data []byte,
	pieceLen int64,
) {
	stIntact := newScopedTorrentStorage(context.Background(), rawFS, targetDir, targetDir, layout, true, nil)
	defer func() { _ = stIntact.Close() }()
	if err := stIntact.VerifySeedingFilesPresent(); err != nil {
		t.Fatalf("VerifySeedingFilesPresent(intact): %v", err)
	}

	// Truncating a selected non-empty file must fail VerifySeedingFilesPresent with ErrSeedingFileMissing.
	if err := os.Truncate(filepath.Join(targetRaw, "multi-seed", "a.bin"), pieceLen/2); err != nil {
		t.Fatalf("Truncate(a.bin): %v", err)
	}
	errTrunc := stIntact.VerifySeedingFilesPresent()
	writeSeedFile(t, rawFS, targetDir, layout.files[0].relPath, file0Data)
	if !errors.Is(errTrunc, ErrSeedingFileMissing) {
		t.Fatalf("VerifySeedingFilesPresent(truncated a.bin) = %v, want ErrSeedingFileMissing", errTrunc)
	}

	// Deleting a selected zero-length file must also fail VerifySeedingFilesPresent with ErrSeedingFileMissing.
	stZero := newScopedTorrentStorage(context.Background(), rawFS, targetDir, targetDir, layout, true, nil)
	defer func() { _ = stZero.Close() }()
	if err := os.Remove(filepath.Join(targetRaw, "multi-seed", "empty.bin")); err != nil {
		t.Fatalf("remove empty.bin: %v", err)
	}
	defer writeSeedFile(t, rawFS, targetDir, layout.files[3].relPath, nil)

	if err := stZero.VerifySeedingFilesPresent(); !errors.Is(err, ErrSeedingFileMissing) {
		t.Fatalf("VerifySeedingFilesPresent(deleted zero-length) = %v, want ErrSeedingFileMissing", err)
	}
}

func TestBT_SeedingExternallyDeletedFileImmediateErrorOnPeerReadPreservesProgress(t *testing.T) {
	defer verifyNoLeaks(t)

	rawFS := osfs.NewScopedFS()
	trackFS := &openHandleTrackingFS{ScopedRootFS: rawFS}
	seedDir := mustTestDir(t, t.TempDir())
	workDir := mustTestDir(t, t.TempDir())
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)
	leechDir := mustTestDir(t, t.TempDir())

	tracker := newLoopbackTracker(t)
	defer tracker.Close()

	const pieceLen = 16384
	payload := makeDeterministicPayload(4*pieceLen, 0x77)
	built := buildTestTorrent(t, rawFS, seedDir, "peer-read-missing.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, pieceLen, tracker.URL(""), false)

	_, _, stopSeeder := newLoopbackSeeder(t, rawFS, seedDir, built)
	defer stopSeeder()

	clk := newPersistFakeClock(time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC))
	cfg := newLoopbackEngineConfig(trackFS, nil)
	cfg.Clock = clk
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Download and finalize cleanly so seeding starts with 100% completion and zero open handles.
	tk := makeTestBTTask(t, targetDir, algebraic.Some(workDir), task.StateActive, built.metaBlob, nil)
	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	baseCB := newRecordingCallbacks(rawFS, workDir, targetDir, true)
	var openHandlesAtOnError atomic.Int64
	openHandlesAtOnError.Store(-1)
	cb := &errorHookCallbacks{
		recordingCallbacks: baseCB,
		onErrorHook: func(_ task.ErrorKind, _ error) {
			openHandlesAtOnError.Store(trackFS.openCount.Load())
		},
	}

	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)
	baseCB.bindSession(sess)

	// Drive download ticks until OnCompleted + OnFinalized transitions to seeding.
	waitSeedingWithClockAdvance(t, clk, baseCB)

	waitForPhase(t, sess, phaseSeeding, 5*time.Second)
	// Ensure initial VerifySeedingFilesPresent has completed and runSeedingPhase is parked on select
	// with both tick and health timers armed while the fake clock stays frozen.
	clk.WaitForPendingTimers(t, 2)
	snapBefore, metricsBefore := sess.Snapshot()
	if snapBefore.CompletedLength != int64(len(payload)) {
		t.Fatalf("before deletion CompletedLength = %d, want %d", snapBefore.CompletedLength, len(payload))
	}
	wantBitfield := append([]byte(nil), snapBefore.Bitfield...)
	wantFileCompleted := append([]int64(nil), metricsBefore.FileCompletedLengths...)

	// Stop the initial helper seeder so the leecher MUST request data from our seeding session.
	stopSeeder()

	// Externally delete the finalized seeding file from targetDir while fake clock is FROZEN
	// (so periodic 5s health check cannot fire).
	if err := os.Remove(filepath.Join(targetRaw, "peer-read-missing.bin")); err != nil {
		t.Fatalf("remove finalized seeding file: %v", err)
	}

	// Connect a loopback leecher to trigger a real peer chunk read against the deleted file.
	stopLeecher := startSeedingMissingLeecher(t, rawFS, leechDir, built)
	defer stopLeecher()

	// Without advancing the 5s health timer, peer read miss must immediately wake SeedingMissingCh and emit OnError.
	select {
	case gotErr := <-baseCB.errCh:
		if !errors.Is(gotErr, ErrSeedingFileMissing) {
			t.Fatalf("OnError err = %v, want ErrSeedingFileMissing", gotErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for immediate OnError on peer read of deleted seeding file")
	}

	baseCB.mu.Lock()
	gotKind := baseCB.errKind
	recordedProgress := append([]task.TaskProgress(nil), baseCB.progresses...)
	baseCB.mu.Unlock()
	if gotKind != task.ErrorNotFound {
		t.Fatalf("OnError kind = %v, want %v", gotKind, task.ErrorNotFound)
	}
	if gotOpen := openHandlesAtOnError.Load(); gotOpen != 0 {
		t.Fatalf("open handles when OnError fired = %d, want 0", gotOpen)
	}

	assertProgressPreservedAfterAbort(t, sess, recordedProgress, int64(len(payload)), wantBitfield, wantFileCompleted)
	<-sess.doneCh
}

func waitSeedingWithClockAdvance(t *testing.T, clk *persistFakeClock, baseCB *recordingCallbacks) {
	t.Helper()
	advNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = advNursery.Close() }()
	if err := advNursery.Go(func(ctx context.Context) error {
		tkr := time.NewTicker(10 * time.Millisecond)
		defer tkr.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-tkr.C:
				clk.Advance(defaultTickInterval)
			}
		}
	}); err != nil {
		t.Fatalf("advNursery.Go: %v", err)
	}
	select {
	case <-baseCB.seedingHintCh:
	case err := <-baseCB.errCh:
		t.Fatalf("unexpected error before seeding: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for StateSeeding")
	}
}

func startSeedingMissingLeecher(t *testing.T, rawFS ports.ScopedRootFS, leechDir pathalg.LocalDir, built builtTestTorrent) func() {
	t.Helper()
	leechCC := torrent.NewDefaultClientConfig()
	leechCC.DefaultStorage = disabledStorageClient{}
	leechCC.Slogger = slog.New(slog.DiscardHandler)
	leechCC.ListenHost = func(string) string { return "127.0.0.1" }
	leechCC.ListenPort = 0
	leechCC.NoDHT = true
	leechCC.DisablePEX = true
	leechCC.NoDefaultPortForwarding = true
	leechCC.DisableWebtorrent = true
	leechCC.DisableIPv6 = true
	leechCC.DisableUTP = true
	leechCC.Bep20 = "-LC0100-"
	leecher, err := torrent.NewClient(leechCC)
	if err != nil {
		t.Fatalf("torrent.NewClient(leecher): %v", err)
	}
	leechLayout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		leecher.Close()
		t.Fatalf("buildTorrentLayout(leecher): %v", err)
	}
	leechStorage := newScopedTorrentStorage(context.Background(), rawFS, leechDir, leechDir, leechLayout, false, nil)
	leechSpec := torrent.TorrentSpecFromMetaInfo(built.metaInfo)
	leechSpec.Storage = leechStorage
	leechTor, _, err := leecher.AddTorrentSpec(leechSpec)
	if err != nil {
		_ = leechStorage.Close()
		leecher.Close()
		t.Fatalf("leecher.AddTorrentSpec: %v", err)
	}
	<-leechTor.GotInfo()
	leechTor.DownloadAll()
	return func() {
		leechTor.Drop()
		_ = leechStorage.Close()
		leecher.Close()
	}
}

func assertProgressPreservedAfterAbort(
	t *testing.T,
	sess *Session,
	recordedProgress []task.TaskProgress,
	wantCompleted int64,
	wantBitfield []byte,
	wantFileCompleted []int64,
) {
	t.Helper()
	snapAfter, metricsAfter := sess.Snapshot()
	if snapAfter.CompletedLength != wantCompleted {
		t.Fatalf("after missing-file abort CompletedLength = %d, want %d", snapAfter.CompletedLength, wantCompleted)
	}
	if !bytes.Equal(snapAfter.Bitfield, wantBitfield) {
		t.Fatalf("after missing-file abort Bitfield = %x, want %x", snapAfter.Bitfield, wantBitfield)
	}
	if len(metricsAfter.FileCompletedLengths) != len(wantFileCompleted) || metricsAfter.FileCompletedLengths[0] != wantFileCompleted[0] {
		t.Fatalf("after missing-file abort FileCompletedLengths = %v, want %v", metricsAfter.FileCompletedLengths, wantFileCompleted)
	}
	firstFull := -1
	for i := range recordedProgress {
		if recordedProgress[i].CompletedLength == wantCompleted {
			firstFull = i
			break
		}
	}
	if firstFull < 0 {
		t.Fatalf("OnProgress never reached wantCompleted=%d (recorded=%d)", wantCompleted, len(recordedProgress))
	}
	for j := firstFull; j < len(recordedProgress); j++ {
		if recordedProgress[j].CompletedLength != wantCompleted || !bytes.Equal(recordedProgress[j].Bitfield, wantBitfield) {
			t.Fatalf("OnProgress[%d] downgraded progress: completed=%d bf=%x", j, recordedProgress[j].CompletedLength, recordedProgress[j].Bitfield)
		}
	}
}

func TestBT_SeedingOpenUnlinkedFileCaughtByPeriodicLstatReleasesHandlesBeforeOnError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX unlinked open inode semantics; Windows marks open deleted files DELETE_PENDING -> ERROR_ACCESS_DENIED")
	}
	defer verifyNoLeaks(t)

	rawFS := osfs.NewScopedFS()
	trackFS := &openHandleTrackingFS{ScopedRootFS: rawFS}
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)

	const pieceLen = 16384
	payload := makeDeterministicPayload(2*pieceLen, 0x91)
	built := buildTestTorrent(t, rawFS, targetDir, "fuse-unlinked.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, pieceLen, "", false)

	clk := newPersistFakeClock(time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC))
	cfg := newLoopbackEngineConfig(trackFS, nil)
	cfg.Clock = clk
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, targetDir, algebraic.None[pathalg.LocalDir](), task.StateSeeding, built.metaBlob, nil)
	dest := mustRootedDest(t, "fuse-unlinked.bin")
	tk.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}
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

	baseCB := newRecordingCallbacks(rawFS, targetDir, targetDir, false)
	var openHandlesAtOnError atomic.Int64
	openHandlesAtOnError.Store(-1)
	cb := &errorHookCallbacks{
		recordingCallbacks: baseCB,
		onErrorHook: func(_ task.ErrorKind, _ error) {
			openHandlesAtOnError.Store(trackFS.openCount.Load())
		},
	}

	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start(initialSeed): %v", err)
	}
	sess := rawSess.(*Session)

	waitForPhase(t, sess, phaseSeeding, 5*time.Second)
	// Wait until both the 200ms tick timer and 5s health timer are armed.
	clk.WaitForPendingTimers(t, 2)

	// Force an open read handle on the seeding storage so the backing file is held open (simulating .fuse_hidden).
	sess.mu.RLock()
	st := sess.storage
	sess.mu.RUnlock()
	if st == nil {
		t.Fatal("expected non-nil storage in phaseSeeding")
	}
	ti, err := st.OpenTorrent(context.Background(), &built.info, built.infoHash)
	if err != nil {
		t.Fatalf("st.OpenTorrent: %v", err)
	}
	buf := make([]byte, 1024)
	if _, err := ti.Piece(built.info.Piece(0)).ReadAt(buf, 0); err != nil {
		t.Fatalf("ReadAt to open handle: %v", err)
	}
	if trackFS.openCount.Load() == 0 {
		t.Fatal("expected at least 1 open file handle before unlinking")
	}

	// Unlink the file while the handle remains open (OpenList / FUSE .fuse_hidden behavior).
	if err := os.Remove(filepath.Join(targetRaw, "fuse-unlinked.bin")); err != nil {
		t.Fatalf("os.Remove(open file): %v", err)
	}

	// Reading from the open handle still succeeds on POSIX (unlinked inode), proving Lstat is required.
	if _, err := ti.Piece(built.info.Piece(0)).ReadAt(buf, 0); err != nil {
		t.Fatalf("ReadAt on POSIX unlinked open handle unexpectedly failed: %v", err)
	}

	// Advancing less than seedingHealthInterval must not trigger the periodic health error yet.
	clk.Advance(seedingHealthInterval - time.Second)
	select {
	case err := <-baseCB.errCh:
		t.Fatalf("unexpected OnError before seedingHealthInterval elapsed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	// Advance the remaining 1s to trigger the periodic 5s VerifySeedingFilesPresent health check.
	clk.Advance(time.Second)

	select {
	case gotErr := <-baseCB.errCh:
		if !errors.Is(gotErr, ErrSeedingFileMissing) {
			t.Fatalf("OnError err = %v, want ErrSeedingFileMissing", gotErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for periodic health check OnError on unlinked open file")
	}

	baseCB.mu.Lock()
	gotKind := baseCB.errKind
	baseCB.mu.Unlock()
	if gotKind != task.ErrorNotFound {
		t.Fatalf("OnError kind = %v, want %v", gotKind, task.ErrorNotFound)
	}
	if gotOpen := openHandlesAtOnError.Load(); gotOpen != 0 {
		t.Fatalf("open handles when OnError fired = %d, want 0 (handles must close before OnError)", gotOpen)
	}
	if trackFS.openCount.Load() != 0 {
		t.Fatalf("final open handles = %d, want 0", trackFS.openCount.Load())
	}
	waitForPhase(t, sess, phaseClosed, 5*time.Second)
	<-sess.doneCh
}

func TestBT_InitialSeedMissingFileFailsFastWithoutWipingProgress(t *testing.T) {
	defer verifyNoLeaks(t)

	rawFS := osfs.NewScopedFS()
	trackFS := &openHandleTrackingFS{ScopedRootFS: rawFS}
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)

	const pieceLen = 16384
	payload := makeDeterministicPayload(3*pieceLen, 0x55)
	built := buildTestTorrent(t, rawFS, targetDir, "already-gone.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, pieceLen, "", false)

	// Delete the backing file BEFORE starting the initialSeed session.
	if err := os.Remove(filepath.Join(targetRaw, "already-gone.bin")); err != nil {
		t.Fatalf("remove already-gone.bin: %v", err)
	}

	eng, err := NewEngine(newLoopbackEngineConfig(trackFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, targetDir, algebraic.None[pathalg.LocalDir](), task.StateSeeding, built.metaBlob, nil)
	dest := mustRootedDest(t, "already-gone.bin")
	tk.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}
	wantBitfield := []byte{0xe0}
	tk.Progress = task.TaskProgress{
		TotalLength:     int64(len(payload)),
		CompletedLength: int64(len(payload)),
		UploadedLength:  4096,
		PieceLength:     pieceLen,
		NumPieces:       3,
		Bitfield:        append([]byte(nil), wantBitfield...),
	}

	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	cb := newRecordingCallbacks(rawFS, targetDir, targetDir, false)
	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start(initialSeed missing): %v", err)
	}
	sess := rawSess.(*Session)

	select {
	case gotErr := <-cb.errCh:
		if !errors.Is(gotErr, ErrSeedingFileMissing) {
			t.Fatalf("initialSeed OnError err = %v, want ErrSeedingFileMissing", gotErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initialSeed fail-fast OnError")
	}

	cb.mu.Lock()
	gotKind := cb.errKind
	progCount := len(cb.progresses)
	hints := append([]task.TaskStateKind(nil), cb.stateHints...)
	cb.mu.Unlock()

	if gotKind != task.ErrorNotFound {
		t.Fatalf("initialSeed OnError kind = %v, want %v", gotKind, task.ErrorNotFound)
	}
	if progCount != 0 {
		t.Fatalf("expected 0 OnProgress emissions on initialSeed missing-file abort, got %d", progCount)
	}
	if len(hints) != 0 {
		t.Fatalf("expected 0 StateHint emissions on initialSeed missing-file abort, got %v", hints)
	}

	snap, _ := sess.Snapshot()
	if snap.CompletedLength != int64(len(payload)) {
		t.Fatalf("initialSeed Snapshot CompletedLength = %d, want preserved %d", snap.CompletedLength, len(payload))
	}
	if !bytes.Equal(snap.Bitfield, wantBitfield) {
		t.Fatalf("initialSeed Snapshot Bitfield = %x, want preserved %x", snap.Bitfield, wantBitfield)
	}
	if trackFS.openCount.Load() != 0 {
		t.Fatalf("open handles after initialSeed missing-file abort = %d, want 0", trackFS.openCount.Load())
	}
	<-sess.doneCh
}

func TestBT_RefreshSnapshotPreservesProgressWhenSeedingMissingErrSet(t *testing.T) {
	defer verifyNoLeaks(t)

	rawFS := osfs.NewScopedFS()
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)

	const pieceLen = 16384
	payload := makeDeterministicPayload(2*pieceLen, 0x42)
	built := buildTestTorrent(t, rawFS, targetDir, "snapshot-preserve.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, pieceLen, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cl, pt, err := eng.getClient(false)
	if err != nil {
		t.Fatalf("getClient: %v", err)
	}
	layout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), rawFS, targetDir, targetDir, layout, true, nil)
	defer func() { _ = st.Close() }()

	spec := torrent.TorrentSpecFromMetaInfo(built.metaInfo)
	spec.Storage = st
	spec.DisallowDataDownload = true
	tor, _, err := cl.AddTorrentSpec(spec)
	if err != nil {
		t.Fatalf("AddTorrentSpec: %v", err)
	}
	defer tor.Drop()
	<-tor.GotInfo()

	// Record a missing file error on storage while tor has not marked pieces complete (0% in tor).
	st.recordSeedingMissing(seedingMissingErr(layout.files[0].relPath))

	cb := newRecordingCallbacks(rawFS, targetDir, targetDir, false)
	sess := &Session{
		engine:      eng,
		targetDir:   targetDir,
		workDir:     targetDir,
		initialSeed: true,
		cb:          cb,
		valid:       true,
		dlEWMA:      newEWMAMeter(eng.cfg.Clock, defaultSpeedWindow),
		ulEWMA:      newEWMAMeter(eng.cfg.Clock, defaultSpeedWindow),
		client:      cl,
		peerTracker: pt,
		tor:         tor,
		storage:     st,
		layout:      layout,
		progress: task.TaskProgress{
			TotalLength:     int64(len(payload)),
			CompletedLength: int64(len(payload)),
			PieceLength:     pieceLen,
			NumPieces:       2,
			Bitfield:        []byte{0xc0},
		},
		metrics: task.TaskLiveMetrics{
			FileCompletedLengths: []int64{int64(len(payload))},
		},
	}
	sess.phase.Store(int32(phaseSeeding))

	snap, metrics := sess.refreshSnapshot(true)
	cb.mu.Lock()
	emitted := append([]task.TaskProgress(nil), cb.progresses...)
	cb.mu.Unlock()

	if snap.CompletedLength != int64(len(payload)) {
		t.Fatalf("refreshSnapshot CompletedLength = %d, want preserved %d", snap.CompletedLength, len(payload))
	}
	if !bytes.Equal(snap.Bitfield, []byte{0xc0}) {
		t.Fatalf("refreshSnapshot Bitfield = %x, want preserved c0", snap.Bitfield)
	}
	if len(metrics.FileCompletedLengths) != 1 || metrics.FileCompletedLengths[0] != int64(len(payload)) {
		t.Fatalf("refreshSnapshot FileCompletedLengths = %v, want [%d]", metrics.FileCompletedLengths, len(payload))
	}
	if len(emitted) == 0 || emitted[0].CompletedLength != int64(len(payload)) {
		t.Fatalf("emitted OnProgress = %+v, want preserved CompletedLength", emitted)
	}
}

func TestBT_SeedingMovedAndDeletedFileCaughtByPeriodicLstatReleasesHandlesBeforeOnError(t *testing.T) {
	defer verifyNoLeaks(t)

	for _, tc := range []struct {
		name          string
		openHandle    bool
		renameInstead bool
	}{
		{name: "renamed_away_while_handle_open", openHandle: true, renameInstead: true},
		{name: "deleted_without_open_handle", openHandle: false, renameInstead: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runPeriodicMissingSeedingCheckTest(t, tc.openHandle, tc.renameInstead)
		})
	}
}

func runPeriodicMissingSeedingCheckTest(t *testing.T, openHandle, renameInstead bool) {
	t.Helper()
	rawFS := osfs.NewScopedFS()
	trackFS := &openHandleTrackingFS{ScopedRootFS: rawFS}
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)
	movedRaw := t.TempDir()

	const pieceLen = 16384
	payload := makeDeterministicPayload(2*pieceLen, 0x93)
	built := buildTestTorrent(t, rawFS, targetDir, "periodic-move.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, pieceLen, "", false)

	clk := newPersistFakeClock(time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC))
	cfg := newLoopbackEngineConfig(trackFS, nil)
	cfg.Clock = clk
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	dest := mustRootedDest(t, "periodic-move.bin")
	tk := makeTestBTTask(t, targetDir, algebraic.None[pathalg.LocalDir](), task.StateSeeding, built.metaBlob, nil)
	tk.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true}}
	wantBitfield := []byte{0xc0}
	tk.Progress = task.TaskProgress{
		TotalLength:     int64(len(payload)),
		CompletedLength: int64(len(payload)),
		PieceLength:     pieceLen,
		NumPieces:       2,
		Bitfield:        append([]byte(nil), wantBitfield...),
	}

	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	baseCB := newRecordingCallbacks(rawFS, targetDir, targetDir, false)
	var openHandlesAtOnError atomic.Int64
	openHandlesAtOnError.Store(-1)
	cb := &errorHookCallbacks{
		recordingCallbacks: baseCB,
		onErrorHook: func(_ task.ErrorKind, _ error) {
			openHandlesAtOnError.Store(trackFS.openCount.Load())
		},
	}

	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)

	waitForPhase(t, sess, phaseSeeding, 5*time.Second)
	clk.WaitForPendingTimers(t, 2)

	if openHandle {
		sess.mu.RLock()
		st := sess.storage
		sess.mu.RUnlock()
		ti, oErr := st.OpenTorrent(context.Background(), &built.info, built.infoHash)
		if oErr != nil {
			t.Fatalf("st.OpenTorrent: %v", oErr)
		}
		if _, rErr := ti.Piece(built.info.Piece(0)).ReadAt(make([]byte, 512), 0); rErr != nil {
			t.Fatalf("ReadAt to open handle: %v", rErr)
		}
		if trackFS.openCount.Load() == 0 {
			t.Fatal("expected open handle before rename")
		}
	}

	srcPath := filepath.Join(targetRaw, "periodic-move.bin")
	if renameInstead {
		if err := os.Rename(srcPath, filepath.Join(movedRaw, "periodic-move.bin")); err != nil {
			t.Fatalf("os.Rename: %v", err)
		}
	} else {
		if err := os.Remove(srcPath); err != nil {
			t.Fatalf("os.Remove: %v", err)
		}
	}

	clk.Advance(seedingHealthInterval)
	select {
	case gotErr := <-baseCB.errCh:
		if !errors.Is(gotErr, ErrSeedingFileMissing) {
			t.Fatalf("OnError err = %v, want ErrSeedingFileMissing", gotErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for periodic health OnError")
	}

	baseCB.mu.Lock()
	gotKind := baseCB.errKind
	recordedProgress := append([]task.TaskProgress(nil), baseCB.progresses...)
	baseCB.mu.Unlock()
	if gotKind != task.ErrorNotFound {
		t.Fatalf("OnError kind = %v, want %v", gotKind, task.ErrorNotFound)
	}
	if gotOpen := openHandlesAtOnError.Load(); gotOpen != 0 {
		t.Fatalf("open handles at OnError = %d, want 0", gotOpen)
	}
	if trackFS.openCount.Load() != 0 {
		t.Fatalf("final open handles = %d, want 0", trackFS.openCount.Load())
	}
	assertProgressPreservedAfterAbort(t, sess, recordedProgress, int64(len(payload)), wantBitfield, []int64{int64(len(payload))})
	<-sess.doneCh
}

func TestBT_InitialSeedPreservesProgressDuringHashingAndProbeMissing(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("reconcile_and_refresh_preserve_persisted_progress_while_unhashed", runInitialSeedProgressMonotonicTest)
	t.Run("completion_probe_missing_file_records_seeding_missing", runCompletionProbeMissingSeedingFileTest)
}

func runInitialSeedProgressMonotonicTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)

	const pieceLen = 16384
	file0 := makeDeterministicPayload(pieceLen, 0x61)
	file1 := makeDeterministicPayload(pieceLen, 0x62)
	built := buildTestTorrent(t, rawFS, targetDir, "mono-seed", []seedFileSpec{
		{relPath: "f0.bin", data: file0},
		{relPath: "f1.bin", data: file1},
	}, pieceLen, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cl, pt, err := eng.getClient(false)
	if err != nil {
		t.Fatalf("getClient: %v", err)
	}
	layout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	// Create a storage with all pieces marked incomplete so tor reports 0% completion (simulating unhashed startup).
	st := newScopedTorrentStorage(context.Background(), rawFS, targetDir, targetDir, layout, true, nil)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	for i := range st.completed {
		st.completed[i] = pieceCompletionIncomplete
	}
	st.mu.Unlock()

	spec := torrent.TorrentSpecFromMetaInfo(built.metaInfo)
	spec.Storage = st
	spec.DisallowDataDownload = true
	tor, _, err := cl.AddTorrentSpec(spec)
	if err != nil {
		t.Fatalf("AddTorrentSpec: %v", err)
	}
	defer tor.Drop()
	<-tor.GotInfo()

	cb := newRecordingCallbacks(rawFS, targetDir, targetDir, false)
	total := int64(len(file0) + len(file1))
	wantBF := []byte{0xc0}
	wantPerFile := []int64{int64(len(file0)), int64(len(file1))}
	sess := &Session{
		engine:      eng,
		targetDir:   targetDir,
		workDir:     targetDir,
		initialSeed: true,
		cb:          cb,
		valid:       true,
		dlEWMA:      newEWMAMeter(eng.cfg.Clock, defaultSpeedWindow),
		ulEWMA:      newEWMAMeter(eng.cfg.Clock, defaultSpeedWindow),
		dlLimiter:   newByteRateLimiter(eng.cfg.Clock, 0),
		ulLimiter:   newUploadRateLimiter(0),
		opts:        defaultTestEffectiveOptions(),
		progress: task.TaskProgress{
			TotalLength:     total,
			CompletedLength: total,
			PieceLength:     pieceLen,
			NumPieces:       2,
			Bitfield:        append([]byte(nil), wantBF...),
		},
		metrics: task.TaskLiveMetrics{
			FileCompletedLengths: append([]int64(nil), wantPerFile...),
		},
	}

	if _, _, err := sess.reconcileAndPublishMetadata(context.Background(), metadataPublishParams{
		cl:        cl,
		pt:        pt,
		tor:       tor,
		st:        st,
		layout:    layout,
		setupOpts: defaultTestEffectiveOptions(),
		metaBlob:  built.metaBlob,
	}); err != nil {
		t.Fatalf("reconcileAndPublishMetadata: %v", err)
	}

	// Still in phaseInitializing before enterSeedingPhase: Snapshot/refresh must NOT wipe 100% -> 0%.
	snapInit, metricsInit := sess.refreshSnapshot(true)
	assertSnapshotPreserved(t, "phaseInitializing", snapInit, metricsInit, total, wantBF, wantPerFile)

	// Transition to phaseSeeding and verify refreshSnapshot still preserves 100% while tor reports 0%.
	sess.phase.Store(int32(phaseSeeding))
	snapSeed, metricsSeed := sess.refreshSnapshot(true)
	assertSnapshotPreserved(t, "phaseSeeding", snapSeed, metricsSeed, total, wantBF, wantPerFile)

	cb.mu.Lock()
	emitted := append([]task.TaskProgress(nil), cb.progresses...)
	cb.mu.Unlock()
	if len(emitted) < 2 {
		t.Fatalf("expected >= 2 emitted OnProgress snapshots, got %d", len(emitted))
	}
	for i, p := range emitted {
		if p.CompletedLength != total || !bytes.Equal(p.Bitfield, wantBF) {
			t.Fatalf("emitted[%d] regressed: completed=%d bf=%x", i, p.CompletedLength, p.Bitfield)
		}
	}
}

func assertSnapshotPreserved(
	t *testing.T,
	label string,
	snap task.TaskProgress,
	metrics task.TaskLiveMetrics,
	wantTotal int64,
	wantBF []byte,
	wantPerFile []int64,
) {
	t.Helper()
	if snap.CompletedLength != wantTotal {
		t.Fatalf("%s CompletedLength = %d, want %d", label, snap.CompletedLength, wantTotal)
	}
	if !bytes.Equal(snap.Bitfield, wantBF) {
		t.Fatalf("%s Bitfield = %x, want %x", label, snap.Bitfield, wantBF)
	}
	if len(metrics.FileCompletedLengths) != len(wantPerFile) {
		t.Fatalf("%s FileCompletedLengths = %v, want %v", label, metrics.FileCompletedLengths, wantPerFile)
	}
	for i := range wantPerFile {
		if metrics.FileCompletedLengths[i] != wantPerFile[i] {
			t.Fatalf("%s FileCompletedLengths[%d] = %d, want %d", label, i, metrics.FileCompletedLengths[i], wantPerFile[i])
		}
	}
}

func runCompletionProbeMissingSeedingFileTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)

	const pieceLen = 16384
	built := buildTestTorrent(t, rawFS, targetDir, "probe-miss", []seedFileSpec{
		{relPath: "a.bin", data: makeDeterministicPayload(pieceLen, 0x11)},
		{relPath: "b.bin", data: makeDeterministicPayload(pieceLen, 0x22)},
	}, pieceLen, "", false)
	layout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}

	if err := os.Remove(filepath.Join(targetRaw, "probe-miss", "b.bin")); err != nil {
		t.Fatalf("remove b.bin: %v", err)
	}

	st := newScopedTorrentStorage(context.Background(), rawFS, targetDir, targetDir, layout, true, nil)
	defer func() { _ = st.Close() }()
	ti, err := st.OpenTorrent(context.Background(), &built.info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}

	comp := ti.Piece(built.info.Piece(1)).Completion()
	if !errors.Is(comp.Err, ErrSeedingFileMissing) {
		t.Fatalf("Completion(missing seeding file).Err = %v, want ErrSeedingFileMissing", comp.Err)
	}
	select {
	case <-st.SeedingMissingCh():
	default:
		t.Fatal("expected SeedingMissingCh closed after probeInitialCompletionRLocked miss")
	}
	if !errors.Is(st.SeedingMissingErr(), ErrSeedingFileMissing) {
		t.Fatalf("SeedingMissingErr() = %v, want ErrSeedingFileMissing", st.SeedingMissingErr())
	}
}

func TestBT_InitialSeedMissingFileBeforeAddTorrentZeroTrackersAndHandles(t *testing.T) {
	defer verifyNoLeaks(t)

	rawFS := osfs.NewScopedFS()
	trackFS := &openHandleTrackingFS{ScopedRootFS: rawFS}
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)

	tracker := newLoopbackTracker(t)
	defer tracker.Close()

	const pieceLen = 16384
	file0 := makeDeterministicPayload(pieceLen, 0x31)
	file1 := makeDeterministicPayload(pieceLen, 0x32)
	built := buildTestTorrent(t, rawFS, targetDir, "multi-init-miss", []seedFileSpec{
		{relPath: "present.bin", data: file0},
		{relPath: "missing.bin", data: file1},
	}, pieceLen, tracker.URL(""), true)

	// Remove only file 1 while file 0 stays present on disk.
	if err := os.Remove(filepath.Join(targetRaw, "multi-init-miss", "missing.bin")); err != nil {
		t.Fatalf("remove missing.bin: %v", err)
	}

	eng, err := NewEngine(newLoopbackEngineConfig(trackFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	total := int64(len(file0) + len(file1))
	wantBF := []byte{0xc0}
	tk := makeTestBTTask(t, targetDir, algebraic.None[pathalg.LocalDir](), task.StateSeeding, built.metaBlob, nil)
	tk.Files = []task.TaskFile{
		{Index: 0, RelPath: mustRootedDest(t, "multi-init-miss/present.bin"), Length: int64(len(file0)), CompletedLength: int64(len(file0)), Selected: true},
		{Index: 1, RelPath: mustRootedDest(t, "multi-init-miss/missing.bin"), Length: int64(len(file1)), CompletedLength: int64(len(file1)), Selected: true},
	}
	tk.Progress = task.TaskProgress{
		TotalLength:     total,
		CompletedLength: total,
		PieceLength:     pieceLen,
		NumPieces:       2,
		Bitfield:        append([]byte(nil), wantBF...),
	}

	cb := newRecordingCallbacks(rawFS, targetDir, targetDir, false)
	rawSess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)

	select {
	case gotErr := <-cb.errCh:
		if !errors.Is(gotErr, ErrSeedingFileMissing) {
			t.Fatalf("OnError err = %v, want ErrSeedingFileMissing", gotErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fail-fast OnError")
	}
	<-sess.doneCh

	if recs := tracker.Records(); len(recs) != 0 {
		t.Fatalf("expected 0 tracker announces when initialSeed files are missing pre-AddTorrentSpec, got %d: %+v", len(recs), recs)
	}
	if totalOpens := trackFS.totalOpen.Load(); totalOpens != 0 {
		t.Fatalf("expected 0 OpenRandomAccess calls (present.bin must not be opened), got %d", totalOpens)
	}
	snap, metrics := sess.Snapshot()
	assertSnapshotPreserved(t, "fail-fast initialSeed", snap, metrics, total, wantBF, []int64{int64(len(file0)), int64(len(file1))})
}

func TestBT_SeedingAbortOnErrorConcurrentPauseCancelNoSpuriousErrorOrLeak(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("pause_during_gated_abort_stop_announce", func(t *testing.T) {
		runSeedingAbortConcurrentStopTest(t, true)
	})
	t.Run("cancel_during_gated_abort_stop_announce", func(t *testing.T) {
		runSeedingAbortConcurrentStopTest(t, false)
	})
	t.Run("race_stress_missing_trigger_vs_shutdown", runSeedingAbortRaceStressTest)
}

func runSeedingAbortConcurrentStopTest(t *testing.T, usePause bool) {
	t.Helper()
	rawFS := osfs.NewScopedFS()
	trackFS := &openHandleTrackingFS{ScopedRootFS: rawFS}
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)

	gate := newGatedStoppedTracker(t)
	defer gate.close()

	const pieceLen = 16384
	payload := makeDeterministicPayload(pieceLen, 0xB5)
	built := buildTestTorrent(t, rawFS, targetDir, "abort-stop-race.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, pieceLen, gate.srv.URL+"/announce", false)

	clk := newPersistFakeClock(time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC))
	cfg := newLoopbackEngineConfig(trackFS, nil)
	cfg.Clock = clk
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, targetDir, algebraic.None[pathalg.LocalDir](), task.StateSeeding, built.metaBlob, nil)
	tk.Files = []task.TaskFile{{Index: 0, RelPath: mustRootedDest(t, "abort-stop-race.bin"), Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true}}
	tk.Progress = task.TaskProgress{
		TotalLength:     int64(len(payload)),
		CompletedLength: int64(len(payload)),
		PieceLength:     pieceLen,
		NumPieces:       1,
		Bitfield:        []byte{0x80},
	}

	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	var errCount atomic.Int32
	cb := &phaseInspectingCallbacks{
		onError: func(task.ErrorKind, error) { errCount.Add(1) },
	}
	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)

	waitForPhase(t, sess, phaseSeeding, 5*time.Second)
	clk.WaitForPendingTimers(t, 2)

	if err := os.Remove(filepath.Join(targetRaw, "abort-stop-race.bin")); err != nil {
		t.Fatalf("os.Remove: %v", err)
	}
	clk.Advance(seedingHealthInterval)

	select {
	case <-gate.stoppedHit:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for abortSeedingOnError event=stopped announce")
	}
	waitCondition(t, 5*time.Second, "stoppedSent CAS claimed", func() bool {
		return sess.stoppedSent.Load()
	})

	stopDone := make(chan error, 1)
	err = conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(context.Context) error {
			if usePause {
				stopDone <- sess.Pause(context.Background())
			} else {
				stopDone <- sess.Cancel(context.Background())
			}
			return nil
		}); gErr != nil {
			return gErr
		}
		waitCondition(t, 5*time.Second, "Pause/Cancel sets stopped=true", func() bool {
			return sess.stopped.Load()
		})
		if sErr := sys.NewRealClock().Sleep(ctx, 40*time.Millisecond); sErr != nil {
			return sErr
		}
		select {
		case sErr := <-stopDone:
			gate.release()
			t.Errorf("shutdown returned prematurely (%v) while abortSeedingOnError stop announce was in flight", sErr)
		default:
			gate.release()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	if sErr := <-stopDone; sErr != nil {
		t.Fatalf("Pause/Cancel returned error: %v", sErr)
	}
	<-sess.doneCh

	if got := gate.aborted.Load(); got != 0 {
		t.Fatalf("event=stopped aborted %d times under concurrent shutdown", got)
	}
	if got := gate.completed.Load(); got < 1 {
		t.Fatalf("event=stopped completed count = %d, want >= 1", got)
	}
	if got := errCount.Load(); got != 0 {
		t.Fatalf("emitted %d spurious OnError callbacks after concurrent Pause/Cancel", got)
	}
	if trackFS.openCount.Load() != 0 {
		t.Fatalf("open handles after abort+shutdown = %d, want 0", trackFS.openCount.Load())
	}
	pubCl, _, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	if got := len(pubCl.Torrents()); got != 0 {
		t.Fatalf("leaked %d torrents in publicClient", got)
	}
}

func runSeedingAbortRaceStressTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	trackFS := &openHandleTrackingFS{ScopedRootFS: rawFS}
	targetRaw := t.TempDir()
	targetDir := mustTestDir(t, targetRaw)

	const pieceLen = 16384
	payload := makeDeterministicPayload(pieceLen, 0xC7)
	built := buildTestTorrent(t, rawFS, targetDir, "abort-stress.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, pieceLen, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(trackFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, targetDir, algebraic.None[pathalg.LocalDir](), task.StateSeeding, built.metaBlob, nil)
	dest := mustRootedDest(t, "abort-stress.bin")
	tk.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true}}
	tk.Progress = task.TaskProgress{
		TotalLength:     int64(len(payload)),
		CompletedLength: int64(len(payload)),
		PieceLength:     pieceLen,
		NumPieces:       1,
		Bitfield:        []byte{0x80},
	}
	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	for round := range 12 {
		var shutdownDone atomic.Bool
		var postShutdownErr atomic.Int32
		cb := &phaseInspectingCallbacks{
			onError: func(task.ErrorKind, error) {
				if shutdownDone.Load() {
					postShutdownErr.Add(1)
				}
			},
		}
		rawSess, sErr := eng.Start(context.Background(), tk, opts, cb)
		if sErr != nil {
			t.Fatalf("round %d Start: %v", round, sErr)
		}
		sess := rawSess.(*Session)
		waitForPhase(t, sess, phaseSeeding, 5*time.Second)

		sess.mu.RLock()
		st := sess.storage
		sess.mu.RUnlock()

		var stopErr error
		if rErr := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
			if gErr := n.Go(func(context.Context) error {
				st.recordSeedingMissing(seedingMissingErr(dest))
				return nil
			}); gErr != nil {
				return gErr
			}
			return n.Go(func(context.Context) error {
				if round%2 == 0 {
					stopErr = sess.Pause(context.Background())
				} else {
					stopErr = sess.Cancel(context.Background())
				}
				shutdownDone.Store(true)
				return nil
			})
		}); rErr != nil {
			t.Fatalf("round %d RunWait: %v", round, rErr)
		}
		if stopErr != nil {
			t.Fatalf("round %d Pause/Cancel: %v", round, stopErr)
		}
		<-sess.doneCh
		if got := postShutdownErr.Load(); got != 0 {
			t.Fatalf("round %d emitted %d OnError callbacks after shutdown returned", round, got)
		}
	}
	if trackFS.openCount.Load() != 0 {
		t.Fatalf("open handles after stress = %d, want 0", trackFS.openCount.Load())
	}
}
