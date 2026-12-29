package bt

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"golang.org/x/time/rate"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type failingCloseScopedFS struct {
	ports.ScopedRootFS
	closeErr   error
	closeCalls atomic.Int64
}

func (f *failingCloseScopedFS) OpenRandomAccess(
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	perm fs.FileMode,
) (ports.RandomAccessFile, error) {
	raf, err := f.ScopedRootFS.OpenRandomAccess(dir, dest, perm)
	if err != nil {
		return nil, err
	}
	return &failingCloseRAF{RandomAccessFile: raf, closeErr: f.closeErr, closeCalls: &f.closeCalls}, nil
}

func (f *failingCloseScopedFS) OpenRandomAccessReadOnly(
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
) (ports.RandomAccessFile, error) {
	raf, err := f.ScopedRootFS.OpenRandomAccessReadOnly(dir, dest)
	if err != nil {
		return nil, err
	}
	return &failingCloseRAF{RandomAccessFile: raf, closeErr: f.closeErr, closeCalls: &f.closeCalls}, nil
}

type failingCloseRAF struct {
	ports.RandomAccessFile
	closeErr   error
	closeCalls *atomic.Int64
}

func (r *failingCloseRAF) Close() error {
	if r.closeCalls != nil {
		r.closeCalls.Add(1)
	}
	_ = r.RandomAccessFile.Close()
	return r.closeErr
}

func mustParseSelection(t *testing.T, raw string) option.FileSelection {
	t.Helper()
	sel, err := option.ParseFileSelection(raw)
	if err != nil {
		t.Fatalf("ParseFileSelection(%q): %v", raw, err)
	}
	return sel
}

func mustByteRate(t *testing.T, bps int64) option.ByteRate {
	t.Helper()
	br, err := option.NewByteRate(bps)
	if err != nil {
		t.Fatalf("NewByteRate(%d): %v", bps, err)
	}
	return br
}

func waitForPhase(t *testing.T, sess *Session, want btSessionPhase, timeout time.Duration) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for sess.currentPhase() != want {
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for phase %s (got %s)", want, sess.currentPhase())
		default:
			if err := sys.NewRealClock().Sleep(context.Background(), 15*time.Millisecond); err != nil {
				t.Fatalf("sleep: %v", err)
			}
		}
	}
}

func snapshotStorageSelection(st *scopedTorrentStorage) []bool {
	st.mu.RLock()
	defer st.mu.RUnlock()
	out := make([]bool, len(st.files))
	for i, f := range st.files {
		out[i] = f.selected
	}
	return out
}

func TestBT_StorageApplySelectionModeGuardAndAtomicClose(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("rejected_in_finalizing_seeding_and_closed", runStorageApplySelectionModeGuardTest)
	t.Run("atomic_commit_when_raf_close_returns_error", runStorageApplySelectionAtomicOnCloseErrorTest)
}

func runStorageApplySelectionModeGuardTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	info := &metainfo.Info{
		Name:        "mode-guard",
		PieceLength: 16384,
		Files: []metainfo.FileInfo{
			{Path: []string{"one.bin"}, Length: 16384},
			{Path: []string{"two.bin"}, Length: 16384},
		},
		Pieces: make([]byte, 2*20),
	}
	opts := defaultTestEffectiveOptions()
	opts.SelectFile = algebraic.Some(mustParseSelection(t, "0"))
	layout, err := buildTorrentLayout(info, opts, nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}

	st := newScopedTorrentStorage(context.Background(), rawFS, workDir, targetDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	if err := st.ApplySelection([]bool{true}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("length mismatch err = %v, want ports.ErrInvalidArgument", err)
	}
	if err := st.ApplySelection([]bool{false, false}); !errors.Is(err, ErrEmptySelection) || !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("empty selection err = %v, want ErrEmptySelection + ports.ErrInvalidArgument", err)
	}
	if got := snapshotStorageSelection(st); !slices.Equal(got, []bool{true, false}) {
		t.Fatalf("selection mutated on validation failure: %v", got)
	}

	if err := st.SyncAndReleaseForFinalize(); err != nil {
		t.Fatalf("SyncAndReleaseForFinalize: %v", err)
	}
	if err := st.ApplySelection([]bool{false, true}); !errors.Is(err, ports.ErrReadOnly) {
		t.Fatalf("ApplySelection(finalizing) err = %v, want ports.ErrReadOnly", err)
	}
	if got := snapshotStorageSelection(st); !slices.Equal(got, []bool{true, false}) {
		t.Fatalf("selection mutated in finalizing mode: %v", got)
	}

	if err := st.EnterSeedingMode(); err != nil {
		t.Fatalf("EnterSeedingMode: %v", err)
	}
	if err := st.ApplySelection([]bool{false, true}); !errors.Is(err, ports.ErrReadOnly) {
		t.Fatalf("ApplySelection(seeding) err = %v, want ports.ErrReadOnly", err)
	}
	if got := snapshotStorageSelection(st); !slices.Equal(got, []bool{true, false}) {
		t.Fatalf("selection mutated in seeding mode: %v", got)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := st.ApplySelection([]bool{false, true}); !errors.Is(err, ErrStorageClosed) {
		t.Fatalf("ApplySelection(closed) err = %v, want ErrStorageClosed", err)
	}
}

func runStorageApplySelectionAtomicOnCloseErrorTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	failFS := &failingCloseScopedFS{
		ScopedRootFS: rawFS,
		closeErr:     errors.New("simulated close failure"),
	}
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	const pieceLen = 16384
	info := &metainfo.Info{
		Name:        "atomic-close",
		PieceLength: pieceLen,
		Files: []metainfo.FileInfo{
			{Path: []string{"f1.bin"}, Length: 8192},
			{Path: []string{"f2.bin"}, Length: 8192},
			{Path: []string{"f3.bin"}, Length: 16384},
		},
		Pieces: make([]byte, 2*20),
	}
	layout, err := buildTorrentLayout(info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}

	st := newScopedTorrentStorage(context.Background(), failFS, workDir, targetDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(info.Piece(0)).WriteAt(makeDeterministicPayload(pieceLen, 0x33), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}

	if err := st.ApplySelection([]bool{false, false, true}); err != nil {
		t.Fatalf("ApplySelection with failing raf.Close err = %v, want nil", err)
	}
	if got := failFS.closeCalls.Load(); got != 2 {
		t.Fatalf("deselected raf.Close() call count = %d, want 2", got)
	}
	st.mu.RLock()
	gotSelected := []bool{st.files[0].selected, st.files[1].selected, st.files[2].selected}
	openHandles := []bool{st.files[0].raf != nil, st.files[1].raf != nil, st.files[2].raf != nil}
	st.mu.RUnlock()
	if !slices.Equal(gotSelected, []bool{false, false, true}) {
		t.Fatalf("storage selection = %v, want [false false true]", gotSelected)
	}
	if slices.Contains(openHandles, true) {
		t.Fatalf("deselected handles remained open: %v", openHandles)
	}
}

func TestBT_SessionLifecyclePhaseGuardsUpdateOptions(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("monotonic_phase_transition_table", runMonotonicPhaseTransitionTest)
	t.Run("finalizing_seeding_closed_guard_update_options", runFinalizingSeedingClosedUpdateOptionsGuardTest)
	t.Run("initial_seed_never_enters_downloading_and_guards_select_file", runInitialSeedLifecycleGuardTest)
}

func runMonotonicPhaseTransitionTest(t *testing.T) {
	cases := []struct {
		name        string
		initialSeed bool
		from, to    btSessionPhase
		want        bool
	}{
		{name: "dl_init_to_dl", initialSeed: false, from: phaseInitializing, to: phaseDownloading, want: true},
		{name: "dl_init_skip_to_fin", initialSeed: false, from: phaseInitializing, to: phaseFinalizing, want: false},
		{name: "dl_init_skip_to_seed", initialSeed: false, from: phaseInitializing, to: phaseSeeding, want: false},
		{name: "dl_to_fin", initialSeed: false, from: phaseDownloading, to: phaseFinalizing, want: true},
		{name: "dl_skip_to_seed", initialSeed: false, from: phaseDownloading, to: phaseSeeding, want: false},
		{name: "fin_to_seed", initialSeed: false, from: phaseFinalizing, to: phaseSeeding, want: true},
		{name: "seed_to_closed", initialSeed: false, from: phaseSeeding, to: phaseClosed, want: true},
		{name: "fin_backward_to_dl", initialSeed: false, from: phaseFinalizing, to: phaseDownloading, want: false},
		{name: "closed_to_seed", initialSeed: false, from: phaseClosed, to: phaseSeeding, want: false},
		{name: "initseed_init_to_dl_forbidden", initialSeed: true, from: phaseInitializing, to: phaseDownloading, want: false},
		{name: "initseed_init_to_fin_forbidden", initialSeed: true, from: phaseInitializing, to: phaseFinalizing, want: false},
		{name: "initseed_init_to_seed", initialSeed: true, from: phaseInitializing, to: phaseSeeding, want: true},
		{name: "initseed_init_to_closed", initialSeed: true, from: phaseInitializing, to: phaseClosed, want: true},
		{name: "initseed_seed_to_closed", initialSeed: true, from: phaseSeeding, to: phaseClosed, want: true},
	}
	for _, tc := range cases {
		if got := isLegalPhaseTransition(tc.from, tc.to, tc.initialSeed); got != tc.want {
			t.Fatalf("%s: isLegalPhaseTransition(%s->%s, initialSeed=%v) = %v, want %v",
				tc.name, tc.from, tc.to, tc.initialSeed, got, tc.want)
		}
	}
}

func runFinalizingSeedingClosedUpdateOptionsGuardTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "phase-guard", []seedFileSpec{
		{relPath: "f1.bin", data: makeDeterministicPayload(16384, 0x41)},
		{relPath: "f2.bin", data: makeDeterministicPayload(16384, 0x42)},
	}, 16384, tracker.URL(""), false)

	_, _, cleanupSeeder := newLoopbackSeeder(t, rawFS, seedDir, built)
	defer cleanupSeeder()

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	sel1 := mustParseSelection(t, "0")
	sel2 := mustParseSelection(t, "1")
	opts := defaultTestEffectiveOptions()
	opts.SelectFile = algebraic.Some(sel1)
	opts.MaxDownloadLimit = mustByteRate(t, 512<<10)
	opts.MaxUploadLimit = mustByteRate(t, 64<<10)
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	tk := makeTestBTTask(t, targetDir, algebraic.Some(workDir), task.StateResolving, built.metaBlob, nil)
	cb := newRecordingCallbacks(rawFS, workDir, targetDir, false)
	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)
	defer func() { _ = sess.Cancel(context.Background()) }()

	cb.waitCompleted(t, 1, 20*time.Second)
	waitForPhase(t, sess, phaseFinalizing, 5*time.Second)

	assertSelectFileRejectedAndRatesAllowed(t, sess, opts, sel2, 128<<10, 96<<10, 2.5)

	meta, ok := cb.lastMeta()
	if !ok {
		t.Fatal("expected resolved metadata")
	}
	committed := cb.commitFiles(meta.Files)
	if err := sess.OnFinalized(committed); err != nil {
		t.Fatalf("OnFinalized: %v", err)
	}
	waitForPhase(t, sess, phaseSeeding, 5*time.Second)

	curOpts := sess.currentOptions()
	assertSelectFileRejectedAndRatesAllowed(t, sess, curOpts, sel2, 256<<10, 128<<10, 3.0)

	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if sess.currentPhase() != phaseClosed {
		t.Fatalf("phase after Cancel = %s, want closed", sess.currentPhase())
	}
	closedBad := sess.currentOptions()
	closedBad.SelectFile = algebraic.Some(sel2)
	if err := sess.UpdateOptions(ports.SessionUpdate{Options: closedBad}); !errors.Is(err, ErrIllegalState) || !errors.Is(err, fsm.ErrIllegalTransition) {
		t.Fatalf("UpdateOptions(select-file in closed) err = %v, want ErrIllegalState + fsm.ErrIllegalTransition", err)
	}
	if err := sess.UpdateOptions(ports.SessionUpdate{Options: sess.currentOptions()}); err != nil {
		t.Fatalf("UpdateOptions(unchanged in closed) err = %v, want nil", err)
	}
}

func assertSelectFileRejectedAndRatesAllowed(
	t *testing.T,
	sess *Session,
	baseOpts option.EffectiveTaskOptions,
	newSel option.FileSelection,
	nextDLBps, nextULBps int64,
	nextSeedRatio float64,
) {
	t.Helper()
	badOpts := baseOpts.Clone()
	badOpts.SelectFile = algebraic.Some(newSel)
	badOpts.MaxUploadLimit = mustByteRate(t, nextULBps)
	badOpts.MaxDownloadLimit = mustByteRate(t, nextDLBps)
	err := sess.UpdateOptions(ports.SessionUpdate{Options: badOpts})
	if !errors.Is(err, ErrIllegalState) || !errors.Is(err, fsm.ErrIllegalTransition) {
		t.Fatalf("UpdateOptions(select-file in %s) err = %v, want ErrIllegalState + fsm.ErrIllegalTransition", sess.currentPhase(), err)
	}
	if gotUL := sess.ulLimiter.Limit(); gotUL != rate.Limit(baseOpts.MaxUploadLimit.BytesPerSec()) {
		t.Fatalf("rejected UpdateOptions mutated ulLimiter in %s: got %v, want %v",
			sess.currentPhase(), gotUL, rate.Limit(baseOpts.MaxUploadLimit.BytesPerSec()))
	}

	goodOpts := baseOpts.Clone()
	goodOpts.MaxDownloadLimit = mustByteRate(t, nextDLBps)
	goodOpts.MaxUploadLimit = mustByteRate(t, nextULBps)
	goodOpts.SeedRatio = nextSeedRatio
	if err := sess.UpdateOptions(ports.SessionUpdate{Options: goodOpts}); err != nil {
		t.Fatalf("UpdateOptions(rate/seed in %s) err = %v, want nil", sess.currentPhase(), err)
	}
	if gotUL := sess.ulLimiter.Limit(); gotUL != rate.Limit(nextULBps) {
		t.Fatalf("ulLimiter in %s = %v, want %v", sess.currentPhase(), gotUL, rate.Limit(nextULBps))
	}
	sess.dlLimiter.mu.Lock()
	gotDL := sess.dlLimiter.limitBytesPerSec
	sess.dlLimiter.mu.Unlock()
	if gotDL != nextDLBps {
		t.Fatalf("dlLimiter in %s = %d, want %d", sess.currentPhase(), gotDL, nextDLBps)
	}
	if gotRatio := sess.currentOptions().SeedRatio; gotRatio != nextSeedRatio {
		t.Fatalf("SeedRatio in %s = %v, want %v", sess.currentPhase(), gotRatio, nextSeedRatio)
	}
}

func runInitialSeedLifecycleGuardTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "initial-seed-guard", []seedFileSpec{
		{relPath: "a.bin", data: makeDeterministicPayload(16384, 0x51)},
		{relPath: "b.bin", data: makeDeterministicPayload(16384, 0x52)},
	}, 16384, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	sel1 := mustParseSelection(t, "0")
	sel2 := mustParseSelection(t, "1")
	opts := defaultTestEffectiveOptions()
	opts.SelectFile = algebraic.Some(sel1)
	opts.MaxDownloadLimit = mustByteRate(t, 64<<10)
	opts.MaxUploadLimit = mustByteRate(t, 64<<10)
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()

	tk := makeTestBTTask(t, seedDir, algebraic.None[pathalgDirAlias](), task.StateSeeding, built.metaBlob, nil)
	cb := newRecordingCallbacks(rawFS, seedDir, seedDir, false)
	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start(initialSeed): %v", err)
	}
	sess := rawSess.(*Session)
	defer func() { _ = sess.Cancel(context.Background()) }()

	badOpts := opts.Clone()
	badOpts.SelectFile = algebraic.Some(sel2)
	if err := sess.UpdateOptions(ports.SessionUpdate{Options: badOpts}); !errors.Is(err, ErrIllegalState) || !errors.Is(err, fsm.ErrIllegalTransition) {
		t.Fatalf("initialSeed immediate UpdateOptions(select-file) err = %v, want ErrIllegalState + fsm.ErrIllegalTransition", err)
	}

	waitForPhase(t, sess, phaseSeeding, 5*time.Second)
	assertSelectFileRejectedAndRatesAllowed(t, sess, opts, sel2, 128<<10, 128<<10, 4.0)

	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if sess.currentPhase() != phaseClosed {
		t.Fatalf("initialSeed phase after Cancel = %s, want closed", sess.currentPhase())
	}
}

func TestBT_StartupTOCTOUUpdateOptionsBeforeAttachMetadata(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("reconciles_select_file_and_limiters_inside_attach_metadata", runDirectStartupTOCTOUAttachTest)
	t.Run("magnet_startup_update_options_wins_and_downloads_selected_file", runMagnetStartupTOCTOUUpdateOptionsTest)
	t.Run("synchronous_update_options_inside_on_metadata_resolved_converges", runSyncUpdateOptionsInsideMetadataCallbackTest)
}

func runDirectStartupTOCTOUAttachTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	file1 := makeDeterministicPayload(16384, 0x61)
	file2 := makeDeterministicPayload(16384, 0x62)
	built := buildTestTorrent(t, rawFS, seedDir, "startup-toctou", []seedFileSpec{
		{relPath: "f1.bin", data: file1},
		{relPath: "f2.bin", data: file2},
	}, 16384, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	setupOpts := defaultTestEffectiveOptions()
	setupOpts.SelectFile = algebraic.Some(mustParseSelection(t, "0"))
	setupOpts.MaxDownloadLimit = mustByteRate(t, 64<<10)
	setupOpts.MaxUploadLimit = mustByteRate(t, 32<<10)

	runDirectAttachTOCTOUCase(t, eng, rawFS, dlDir, built, setupOpts, mustParseSelection(t, "1"), false)

	runDirectAttachTOCTOUCase(t, eng, rawFS, dlDir, built, setupOpts, mustParseSelection(t, "99"), true)
}

func runDirectAttachTOCTOUCase(
	t *testing.T,
	eng *Engine,
	rawFS ports.ScopedRootFS,
	dlDir pathalg.LocalDir,
	built builtTestTorrent,
	setupOpts option.EffectiveTaskOptions,
	concurrentSel option.FileSelection,
	wantErr bool,
) {
	t.Helper()
	parsed, err := parseTorrentMetadata(built.metaBlob)
	if err != nil {
		t.Fatalf("parseTorrentMetadata: %v", err)
	}
	cl, pt, err := eng.getClient(false)
	if err != nil {
		t.Fatalf("getClient: %v", err)
	}
	layout, err := buildTorrentLayout(&parsed.info, setupOpts, nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), rawFS, dlDir, dlDir, layout, false, newByteRateLimiter(eng.cfg.Clock, 0))
	if !wantErr {
		preWriteCompletedPiece0(t, st, &parsed.info)
	}
	spec, err := torrent.TorrentSpecFromMetaInfoErr(parsed.metaInfo)
	if err != nil {
		_ = st.Close()
		t.Fatalf("TorrentSpecFromMetaInfoErr: %v", err)
	}
	spec.Storage = st
	tor, addedNew, err := cl.AddTorrentSpec(spec)
	if err != nil || !addedNew {
		_ = st.Close()
		t.Fatalf("AddTorrentSpec: addedNew=%v err=%v", addedNew, err)
	}
	defer func() {
		tor.Drop()
		_ = st.Close()
	}()
	<-tor.GotInfo()

	cb := newRecordingCallbacks(rawFS, dlDir, dlDir, false)
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	sess := newInitializingTestSession(eng, dlDir, cb, nursery, setupOpts)
	updatedOpts := setupOpts.Clone()
	updatedOpts.SelectFile = algebraic.Some(concurrentSel)
	updatedOpts.MaxDownloadLimit = mustByteRate(t, 128<<10)
	updatedOpts.MaxUploadLimit = mustByteRate(t, 96<<10)
	if err := sess.UpdateOptions(ports.SessionUpdate{Options: updatedOpts}); err != nil {
		t.Fatalf("startup UpdateOptions: %v", err)
	}

	attachErr := sess.attachAndAnnounceMetadata(context.Background(), metadataPublishParams{
		cl:        cl,
		pt:        pt,
		tor:       tor,
		st:        st,
		layout:    layout,
		setupOpts: setupOpts,
		isPrivate: false,
		trackers:  parsed.taskMeta.Trackers,
		metaBlob:  built.metaBlob,
	})
	if wantErr {
		if !errors.Is(attachErr, ErrEmptySelection) || !errors.Is(attachErr, ports.ErrInvalidArgument) {
			t.Fatalf("attachAndAnnounceMetadata(invalid select-file) err = %v, want ErrEmptySelection + ErrInvalidArgument", attachErr)
		}
		if _, emitted := cb.lastMeta(); emitted {
			t.Fatal("OnMetadataResolved must not be emitted when startup select-file reconciliation fails")
		}
		return
	}
	if attachErr != nil {
		t.Fatalf("attachAndAnnounceMetadata: %v", attachErr)
	}
	assertDirectAttachReconciled(t, sess, st, cb)
}

func preWriteCompletedPiece0(t *testing.T, st *scopedTorrentStorage, info *metainfo.Info) {
	t.Helper()
	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		_ = st.Close()
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(info.Piece(0)).WriteAt(makeDeterministicPayload(16384, 0x61), 0); err != nil {
		_ = st.Close()
		t.Fatalf("pre-write piece 0: %v", err)
	}
	if err := ti.Piece(info.Piece(0)).MarkComplete(); err != nil {
		_ = st.Close()
		t.Fatalf("MarkComplete(0): %v", err)
	}
}

func newInitializingTestSession(
	eng *Engine,
	dlDir pathalg.LocalDir,
	cb ports.SessionCallbacks,
	nursery *conc.Nursery,
	setupOpts option.EffectiveTaskOptions,
) *Session {
	return &Session{
		engine:      eng,
		workDir:     dlDir,
		targetDir:   dlDir,
		cb:          cb,
		dlLimiter:   newByteRateLimiter(eng.cfg.Clock, setupOpts.MaxDownloadLimit.BytesPerSec()),
		ulLimiter:   newUploadRateLimiter(setupOpts.MaxUploadLimit.BytesPerSec()),
		nursery:     nursery,
		doneCh:      make(chan struct{}),
		finalizedCh: make(chan struct{}),
		valid:       true,
		dlEWMA:      newEWMAMeter(eng.cfg.Clock, defaultSpeedWindow),
		ulEWMA:      newEWMAMeter(eng.cfg.Clock, defaultSpeedWindow),
		opts:        setupOpts.Clone(),
	}
}

func assertDirectAttachReconciled(t *testing.T, sess *Session, st *scopedTorrentStorage, cb *recordingCallbacks) {
	t.Helper()
	meta, ok := cb.lastMeta()
	if !ok || len(meta.Files) != 2 {
		t.Fatalf("expected 2 resolved files, got ok=%v len=%d", ok, len(meta.Files))
	}
	if meta.Files[0].Selected || !meta.Files[1].Selected {
		t.Fatalf("OnMetadataResolved emitted stale selection: file0=%v file1=%v, want [false true]",
			meta.Files[0].Selected, meta.Files[1].Selected)
	}
	if gotSel := snapshotStorageSelection(st); !slices.Equal(gotSel, []bool{false, true}) {
		t.Fatalf("storage selection after attach = %v, want [false true]", gotSel)
	}
	if gotUL := sess.ulLimiter.Limit(); gotUL != rate.Limit(96<<10) {
		t.Fatalf("ulLimiter after attach = %v, want %v", gotUL, rate.Limit(96<<10))
	}
	sess.dlLimiter.mu.Lock()
	gotDL := sess.dlLimiter.limitBytesPerSec
	sess.dlLimiter.mu.Unlock()
	if gotDL != 128<<10 {
		t.Fatalf("dlLimiter after attach = %d, want %d", gotDL, 128<<10)
	}
	if sess.currentPhase() != phaseDownloading {
		t.Fatalf("phase after attach = %s, want downloading", sess.currentPhase())
	}
	snap, metrics := sess.Snapshot()
	if snap.CompletedLength != 0 || !slices.Equal(metrics.FileCompletedLengths, []int64{0, 0}) {
		t.Fatalf("reconciled progress = (completed=%d perFile=%v), want (0, [0 0]) after switching away from completed file #0",
			snap.CompletedLength, metrics.FileCompletedLengths)
	}
}

func runMagnetStartupTOCTOUUpdateOptionsTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	file1 := makeDeterministicPayload(16384, 0x71)
	file2 := makeDeterministicPayload(16384, 0x72)
	built := buildTestTorrent(t, rawFS, seedDir, "magnet-toctou", []seedFileSpec{
		{relPath: "sub1/first.bin", data: file1},
		{relPath: "sub2/second.bin", data: file2},
	}, 16384, tracker.URL(""), false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	opts := defaultTestEffectiveOptions()
	opts.SelectFile = algebraic.Some(mustParseSelection(t, "0"))
	opts.SeedTime = mustSeedTimeDuration(t, 100*time.Millisecond)

	tk := makeTestBTTask(t, targetDir, algebraic.Some(workDir), task.StateResolving, nil, []string{built.magnetURI})
	cb := newRecordingCallbacks(rawFS, workDir, targetDir, true)
	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start(magnet): %v", err)
	}
	cb.bindSession(rawSess)
	sess := rawSess.(*Session)
	defer func() { _ = sess.Cancel(context.Background()) }()

	tracker.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.InfoHash == built.infoHash
	})
	if sess.currentPhase() != phaseInitializing {
		t.Fatalf("expected phaseInitializing before metadata resolves, got %s", sess.currentPhase())
	}

	updatedOpts := opts.Clone()
	updatedOpts.SelectFile = algebraic.Some(mustParseSelection(t, "1"))
	if err := sess.UpdateOptions(ports.SessionUpdate{Options: updatedOpts}); err != nil {
		t.Fatalf("UpdateOptions during magnet startup: %v", err)
	}

	_, _, cleanupSeeder := newLoopbackSeeder(t, rawFS, seedDir, built)
	defer cleanupSeeder()

	cb.waitCompleted(t, 1, 20*time.Second)
	meta, ok := cb.lastMeta()
	if !ok || len(meta.Files) != 2 {
		t.Fatalf("expected 2 resolved files, got ok=%v len=%d", ok, len(meta.Files))
	}
	if meta.Files[0].Selected || !meta.Files[1].Selected {
		t.Fatalf("magnet OnMetadataResolved selection = [%v %v], want [false true]",
			meta.Files[0].Selected, meta.Files[1].Selected)
	}
	gotSum, gotSize := readScopedFileSHA256(t, rawFS, targetDir, meta.Files[1].RelPath)
	if gotSize != int64(len(file2)) || gotSum != built.digests["magnet-toctou/sub2/second.bin"] {
		t.Fatalf("file #2 content mismatch: size=%d sum=%x", gotSize, gotSum)
	}
	assertUnselectedFileNeverCreated(t, rawFS, workDir, targetDir, meta.Files[0].RelPath)
}

func runSyncUpdateOptionsInsideMetadataCallbackTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "meta-callback-reentry", []seedFileSpec{
		{relPath: "a.bin", data: makeDeterministicPayload(16384, 0x81)},
		{relPath: "b.bin", data: makeDeterministicPayload(16384, 0x82)},
	}, 16384, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	opts := defaultTestEffectiveOptions()
	opts.SelectFile = algebraic.Some(mustParseSelection(t, "0"))

	var sessPtr atomic.Pointer[Session]
	var hooked atomic.Bool
	var hookErr atomic.Pointer[error]
	cb := newRecordingCallbacks(rawFS, dlDir, dlDir, false)
	cb.onMetaHook = func(ports.ResolvedMetadata) {
		if !hooked.CompareAndSwap(false, true) {
			return
		}
		if s := sessPtr.Load(); s != nil {
			nextOpts := opts.Clone()
			nextOpts.SelectFile = algebraic.Some(mustParseSelection(t, "1"))
			if err := s.UpdateOptions(ports.SessionUpdate{Options: nextOpts}); err != nil {
				hookErr.Store(&err)
			}
		}
	}

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)
	sessPtr.Store(sess)
	defer func() { _ = sess.Cancel(context.Background()) }()

	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		if errPtr := hookErr.Load(); errPtr != nil {
			t.Fatalf("synchronous UpdateOptions inside OnMetadataResolved failed: %v", *errPtr)
		}
		if meta, ok := cb.lastMeta(); ok && len(meta.Files) == 2 && !meta.Files[0].Selected && meta.Files[1].Selected {
			break
		}
		select {
		case <-deadline.C:
			meta, _ := cb.lastMeta()
			t.Fatalf("timed out waiting for reconciled metadata after synchronous UpdateOptions (last=%+v)", meta.Files)
		default:
			if err := sys.NewRealClock().Sleep(context.Background(), 15*time.Millisecond); err != nil {
				t.Fatalf("sleep: %v", err)
			}
		}
	}
}

func TestBT_ConcurrentGlobalUploadLimitAndUpdateOptionsRace(t *testing.T) {
	defer verifyNoLeaks(t)

	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "stress-concurrent", []seedFileSpec{
		{relPath: "f1.bin", data: makeDeterministicPayload(32768, 0x91)},
		{relPath: "f2.bin", data: makeDeterministicPayload(32768, 0x92)},
	}, 16384, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	opts := defaultTestEffectiveOptions()
	opts.SelectFile = algebraic.Some(mustParseSelection(t, "0"))

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	cb := newRecordingCallbacks(rawFS, dlDir, dlDir, false)
	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	sess := rawSess.(*Session)
	defer func() { _ = sess.Cancel(context.Background()) }()

	select {
	case <-cb.metaCh:
	case errVal := <-cb.errCh:
		t.Fatalf("unexpected OnError: %v", errVal)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnMetadataResolved")
	}

	sels := []option.FileSelection{
		mustParseSelection(t, "0"),
		mustParseSelection(t, "1"),
		mustParseSelection(t, "0,1"),
	}
	rates := []int64{0, 1, 16 << 10, 64 << 10, 128 << 10, 256 << 10, 1 << 20}

	if err := runConcurrentLimitAndUpdateStress(t, eng, sess, sels, rates); err != nil {
		t.Fatalf("concurrent stress failed: %v", err)
	}
	verifyPostStressConsistency(t, eng, sess)
}

func runConcurrentLimitAndUpdateStress(
	t *testing.T,
	eng *Engine,
	sess *Session,
	sels []option.FileSelection,
	rates []int64,
) error {
	t.Helper()
	return conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := spawnGlobalUploadLimitWorkers(n, eng, rates); err != nil {
			return err
		}
		if err := spawnUpdateOptionsWorkers(t, n, sess, sels, rates); err != nil {
			return err
		}
		return spawnSnapshotReadWorkers(n, sess)
	})
}

func spawnGlobalUploadLimitWorkers(n *conc.Nursery, eng *Engine, rates []int64) error {
	for w := range 4 {
		worker := w
		if err := n.Go(func(context.Context) error {
			for i := range 200 {
				if err := eng.SetGlobalUploadLimit(rates[(worker+i)%len(rates)]); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func spawnUpdateOptionsWorkers(
	t *testing.T,
	n *conc.Nursery,
	sess *Session,
	sels []option.FileSelection,
	rates []int64,
) error {
	t.Helper()
	for w := range 4 {
		worker := w
		if err := n.Go(func(context.Context) error {
			for i := range 120 {
				next := defaultTestEffectiveOptions()
				next.SelectFile = algebraic.Some(sels[(worker+i)%len(sels)])
				next.SequentialDownload = (worker+i)%2 == 0
				next.MaxDownloadLimit = mustByteRate(t, rates[(worker+i)%len(rates)])
				next.MaxUploadLimit = mustByteRate(t, rates[(worker+i+2)%len(rates)])
				next.SeedRatio = float64((i % 5) + 1)
				if err := sess.UpdateOptions(ports.SessionUpdate{Options: next}); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func spawnSnapshotReadWorkers(n *conc.Nursery, sess *Session) error {
	for range 2 {
		if err := n.Go(func(context.Context) error {
			for range 120 {
				_, _ = sess.Snapshot()
				_ = sess.Peers()
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func verifyPostStressConsistency(t *testing.T, eng *Engine, sess *Session) {
	t.Helper()
	assertGlobalUploadLimiterPair(t, eng, 128<<10, rate.Limit(128<<10), 128<<10)
	assertGlobalUploadLimiterPair(t, eng, 0, rate.Inf, maxUploadPeerRequestBytes)
	if sess.ulLimiter.Burst() < maxUploadPeerRequestBytes {
		t.Fatalf("per-session ulLimiter burst fell below floor: %d", sess.ulLimiter.Burst())
	}

	sess.updateMu.Lock()
	sess.mu.RLock()
	st := sess.storage
	sessSelFiles := slices.Clone(sess.selectedFiles)
	sessSelOpt := sess.opts.SelectFile
	sess.mu.RUnlock()
	stSelFiles := snapshotStorageSelection(st)
	sess.updateMu.Unlock()

	if !slices.Equal(sessSelFiles, stSelFiles) {
		t.Fatalf("session vs storage selection diverged: sess=%v storage=%v", sessSelFiles, stSelFiles)
	}
	selVal, ok := sessSelOpt.Get()
	if !ok {
		t.Fatal("expected non-empty final SelectFile option")
	}
	want := []bool{selVal.Contains(0), selVal.Contains(1)}
	if !slices.Equal(sessSelFiles, want) {
		t.Fatalf("final s.opts.SelectFile (%s) disagrees with selectedFiles (%v)", selVal.String(), sessSelFiles)
	}
}

func assertGlobalUploadLimiterPair(t *testing.T, eng *Engine, bps int64, wantLimit rate.Limit, wantBurst int) {
	t.Helper()
	if err := eng.SetGlobalUploadLimit(bps); err != nil {
		t.Fatalf("SetGlobalUploadLimit(%d): %v", bps, err)
	}
	if eng.globalUploadLimiter.Limit() != wantLimit || eng.globalUploadLimiter.Burst() != wantBurst {
		t.Fatalf("globalUploadLimiter(%d) = (%v, %d), want (%v, %d)",
			bps, eng.globalUploadLimiter.Limit(), eng.globalUploadLimiter.Burst(), wantLimit, wantBurst)
	}
}

func TestBT_LayoutNoNameParityWithTaskBuildTorrentTaskFiles(t *testing.T) {
	defer verifyNoLeaks(t)

	pieces := bytes.Repeat([]byte{0x2A}, 20)
	cases := []struct {
		name      string
		infoDict  map[string]any
		selectRaw string
		outRaw    string
		wantPaths []string
	}{
		{
			name: "single_file_noname_default",
			infoDict: map[string]any{
				"length":       int64(1024),
				"name":         metainfo.NoName,
				"piece length": int64(16384),
				"pieces":       string(pieces),
			},
			wantPaths: []string{"-"},
		},
		{
			name: "single_file_noname_with_out",
			infoDict: map[string]any{
				"length":       int64(1024),
				"name":         metainfo.NoName,
				"piece length": int64(16384),
				"pieces":       string(pieces),
			},
			outRaw:    "custom/renamed.bin",
			wantPaths: []string{"custom/renamed.bin"},
		},
		{
			name: "multi_file_noname_omits_dash_prefix",
			infoDict: map[string]any{
				"files": []map[string]any{
					{"length": int64(512), "path": []string{"sub", "a.bin"}},
					{"length": int64(512), "path": []string{"b.bin"}},
				},
				"name":         metainfo.NoName,
				"piece length": int64(16384),
				"pieces":       string(pieces),
			},
			selectRaw: "1",
			outRaw:    "ignored-for-multi.bin",
			wantPaths: []string{"sub/a.bin", "b.bin"},
		},
		{
			name: "single_entry_multi_file_noname_ignores_out",
			infoDict: map[string]any{
				"files": []map[string]any{
					{"length": int64(1024), "path": []string{"only.bin"}},
				},
				"name":         metainfo.NoName,
				"piece length": int64(16384),
				"pieces":       string(pieces),
			},
			outRaw:    "ignored-for-multi.bin",
			wantPaths: []string{"only.bin"},
		},
		{
			name: "invalid_utf8_name_and_path_match_domain_parser",
			infoDict: map[string]any{
				"files": []map[string]any{
					{"length": int64(1024), "path": []string{"dir\xff", "track\xfe.bin"}},
				},
				"name":         "album\xff",
				"name.utf-8":   "bad\xffutf8",
				"piece length": int64(16384),
				"pieces":       string(pieces),
			},
			wantPaths: []string{"album\uFFFD/dir\uFFFD/track\uFFFD.bin"},
		},
	}

	flavors := []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows}
	for _, flavor := range flavors {
		for _, tc := range cases {
			t.Run(flavor.String()+"/"+tc.name, func(t *testing.T) {
				blob := mustMarshalRawTorrentBlob(t, tc.infoDict)
				assertLayoutParityWithDomain(t, blob, tc.selectRaw, tc.outRaw, tc.wantPaths, flavor)
			})
		}
	}

	// BUG-1D / BUG-4A / BUG-4B byte-for-byte parity between bt.buildTorrentLayout and task.BuildTorrentTaskFiles.
	longDir := strings.Repeat("a", 250)
	longerLeaf := strings.Repeat("a", 260)
	bug1dName := strings.Repeat("a", 246) + " (1)"
	disjointCases := []struct {
		name  string
		files []map[string]any
	}{
		{
			name: "bug1d_250b_conflict",
			files: []map[string]any{
				{"length": int64(64), "path": []string{bug1dName}},
				{"length": int64(64), "path": []string{bug1dName}},
			},
		},
		{
			name: "bug4a_part_target_collision_both_orders",
			files: []map[string]any{
				{"length": int64(64), "path": []string{"data.bin.part"}},
				{"length": int64(64), "path": []string{"data.bin"}},
			},
		},
		{
			name: "bug4a_part_target_collision_target_first",
			files: []map[string]any{
				{"length": int64(64), "path": []string{"data.bin"}},
				{"length": int64(64), "path": []string{"data.bin.part"}},
			},
		},
		{
			name: "bug4b_trailing_dot_dir_collision",
			files: []map[string]any{
				{"length": int64(64), "path": []string{"sub."}},
				{"length": int64(64), "path": []string{"sub", "a.txt"}},
			},
		},
		{
			name: "bug4b_truncated_leaf_dir_collision",
			files: []map[string]any{
				{"length": int64(64), "path": []string{longDir, "a.txt"}},
				{"length": int64(64), "path": []string{longerLeaf}},
			},
		},
	}
	for _, flavor := range flavors {
		for _, tc := range disjointCases {
			t.Run(flavor.String()+"/"+tc.name, func(t *testing.T) {
				infoDict := map[string]any{
					"files":        tc.files,
					"name":         "pkg",
					"piece length": int64(16384),
					"pieces":       string(pieces),
				}
				blob := mustMarshalRawTorrentBlob(t, infoDict)
				assertLayoutParityWithDomain(t, blob, "", "", nil, flavor)
			})
		}
	}
}

func mustMarshalRawTorrentBlob(t *testing.T, infoDict map[string]any) []byte {
	t.Helper()
	root := map[string]any{"info": infoDict}
	var buf bytes.Buffer
	if err := bencode.NewEncoder(&buf).Encode(root); err != nil {
		t.Fatalf("bencode.Encode: %v", err)
	}
	return buf.Bytes()
}

func assertLayoutParityWithDomain(
	t *testing.T,
	blob []byte,
	selectRaw, outRaw string,
	wantPaths []string,
	flavor pathalg.LocalPathFlavor,
) {
	t.Helper()
	opts := defaultTestEffectiveOptions()
	if selectRaw != "" {
		opts.SelectFile = algebraic.Some(mustParseSelection(t, selectRaw))
	}
	if outRaw != "" {
		opts.Out = algebraic.Some(outRaw)
	}

	domainMeta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		t.Fatalf("task.ParseTorrentMeta: %v", err)
	}
	domainFiles, err := task.BuildTorrentTaskFiles(domainMeta, opts.SelectFile, opts.Out, DefaultPartSuffix, flavor)
	if err != nil {
		t.Fatalf("task.BuildTorrentTaskFiles: %v", err)
	}

	parsed, err := parseTorrentMetadata(blob)
	if err != nil {
		t.Fatalf("parseTorrentMetadata: %v", err)
	}
	btLayout, err := buildTorrentLayout(&parsed.info, opts, nil, DefaultPartSuffix, flavor)
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}

	if len(btLayout.taskFiles) != len(domainFiles) || (len(wantPaths) > 0 && len(btLayout.taskFiles) != len(wantPaths)) {
		t.Fatalf("file counts mismatch: bt=%d domain=%d want=%d",
			len(btLayout.taskFiles), len(domainFiles), len(wantPaths))
	}
	for i := range domainFiles {
		bf := btLayout.taskFiles[i]
		df := domainFiles[i]
		if bf.Index != df.Index || bf.Length != df.Length || bf.Selected != df.Selected || !bf.RelPath.Equal(df.RelPath) {
			t.Fatalf("file[%d] divergence:\n  bt:     %+v (%q)\n  domain: %+v (%q)",
				i, bf, bf.RelPath.SlashPath(), df, df.RelPath.SlashPath())
		}
		if len(wantPaths) > 0 && bf.RelPath.SlashPath() != wantPaths[i] {
			t.Fatalf("file[%d] RelPath = %q, want %q", i, bf.RelPath.SlashPath(), wantPaths[i])
		}
	}
	assertBTLayoutDisjoint(t, btLayout, flavor)
}

func assertBTLayoutDisjoint(t *testing.T, layout *torrentLayout, flavor pathalg.LocalPathFlavor) {
	t.Helper()
	norm := func(s string) string {
		if flavor == pathalg.LocalPathFlavorWindows {
			return strings.ToLower(s)
		}
		return s
	}
	dirs := make(map[string]struct{})
	for _, lf := range layout.files {
		segs := lf.relPath.DirSegments()
		for i := range segs {
			dirs[norm(strings.Join(segs[:i+1], "/"))] = struct{}{}
		}
	}
	occupied := make(map[string]struct{}, len(layout.files)*2)
	for _, lf := range layout.files {
		tk := norm(lf.relPath.SlashPath())
		pk := norm(lf.partDest.SlashPath())
		if _, hit := dirs[tk]; hit {
			t.Fatalf("target %q collides with dir prefix", lf.relPath.SlashPath())
		}
		if _, hit := dirs[pk]; hit {
			t.Fatalf("part %q collides with dir prefix", lf.partDest.SlashPath())
		}
		if _, dup := occupied[tk]; dup {
			t.Fatalf("target %q collides with prior target/part", lf.relPath.SlashPath())
		}
		occupied[tk] = struct{}{}
		if _, dup := occupied[pk]; dup {
			t.Fatalf("part %q collides with prior target/part", lf.partDest.SlashPath())
		}
		occupied[pk] = struct{}{}
	}
}
