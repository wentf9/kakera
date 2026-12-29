package bt

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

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

type hookScopedFS struct {
	ports.ScopedRootFS
	onClose func()
	onSync  func()
}

func (f *hookScopedFS) OpenRandomAccess(
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	perm fs.FileMode,
) (ports.RandomAccessFile, error) {
	raf, err := f.ScopedRootFS.OpenRandomAccess(dir, dest, perm)
	if err != nil {
		return nil, err
	}
	return &hookRAF{RandomAccessFile: raf, onClose: f.onClose, onSync: f.onSync}, nil
}

func (f *hookScopedFS) OpenRandomAccessReadOnly(
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
) (ports.RandomAccessFile, error) {
	raf, err := f.ScopedRootFS.OpenRandomAccessReadOnly(dir, dest)
	if err != nil {
		return nil, err
	}
	return &hookRAF{RandomAccessFile: raf, onClose: f.onClose, onSync: f.onSync}, nil
}

type hookRAF struct {
	ports.RandomAccessFile
	onClose func()
	onSync  func()
}

func (r *hookRAF) Sync() error {
	if r.onSync != nil {
		r.onSync()
	}
	return r.RandomAccessFile.Sync()
}

func (r *hookRAF) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	return r.RandomAccessFile.Close()
}

func TestBT_UpdateOptionsSynchronizedWithShutdownAndClosedPhase(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("close_during_reapply_selection_rejects_and_restores_storage", runUpdateOptionsCloseDuringReapplyTest)
	t.Run("concurrent_update_options_and_cancel_stress", runConcurrentUpdateOptionsAndCancelStressTest)
}

func runUpdateOptionsCloseDuringReapplyTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "race-select", []seedFileSpec{
		{relPath: "f1.bin", data: makeDeterministicPayload(16384, 0x11)},
		{relPath: "f2.bin", data: makeDeterministicPayload(16384, 0x22)},
	}, 16384, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	sel1 := mustParseSelection(t, "0")
	sel2 := mustParseSelection(t, "1")
	initOpts := defaultTestEffectiveOptions()
	initOpts.SelectFile = algebraic.Some(sel1)

	var sessPtr atomic.Pointer[Session]
	var hooked atomic.Bool
	hfs := &hookScopedFS{
		ScopedRootFS: rawFS,
		onClose: func() {
			if !hooked.CompareAndSwap(false, true) {
				return
			}
			if s := sessPtr.Load(); s != nil {
				s.mu.Lock()
				s.stopped.Store(true)
				s.markClosedLocked()
				s.mu.Unlock()
			}
		},
	}

	parsed, err := parseTorrentMetadata(built.metaBlob)
	if err != nil {
		t.Fatalf("parseTorrentMetadata: %v", err)
	}
	cl, pt, err := eng.getClient(false)
	if err != nil {
		t.Fatalf("getClient: %v", err)
	}
	layout, err := buildTorrentLayout(&parsed.info, initOpts, nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), hfs, dlDir, dlDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), &parsed.info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(parsed.info.Piece(0)).WriteAt(makeDeterministicPayload(16384, 0x11), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}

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

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	cb := newRecordingCallbacks(rawFS, dlDir, dlDir, false)
	sess := newInitializingTestSession(eng, dlDir, cb, nursery, initOpts)
	if err := sess.attachAndAnnounceMetadata(context.Background(), metadataPublishParams{
		cl:        cl,
		pt:        pt,
		tor:       tor,
		st:        st,
		layout:    layout,
		setupOpts: initOpts,
		isPrivate: false,
		metaBlob:  built.metaBlob,
	}); err != nil {
		t.Fatalf("attachAndAnnounceMetadata: %v", err)
	}
	sessPtr.Store(sess)

	nextOpts := initOpts.Clone()
	nextOpts.SelectFile = algebraic.Some(sel2)
	err = sess.UpdateOptions(ports.SessionUpdate{Options: nextOpts})
	if !errors.Is(err, ErrIllegalState) || !errors.Is(err, fsm.ErrIllegalTransition) {
		t.Fatalf("UpdateOptions racing with close err = %v, want ErrIllegalState + fsm.ErrIllegalTransition", err)
	}
	if !hooked.Load() {
		t.Fatal("expected close hook inside st.ApplySelection to fire")
	}

	sess.mu.RLock()
	gotOptSel := sess.opts.SelectFile
	gotSelFiles := slices.Clone(sess.selectedFiles)
	gotMask := slices.Clone(sess.selectedMask)
	sess.mu.RUnlock()
	if !fileSelectionEqual(gotOptSel, algebraic.Some(sel1)) {
		t.Fatalf("s.opts.SelectFile mutated after phaseClosed: got %v, want %v", gotOptSel, sel1)
	}
	if !slices.Equal(gotSelFiles, []bool{true, false}) {
		t.Fatalf("s.selectedFiles mutated after phaseClosed: got %v, want [true false]", gotSelFiles)
	}
	if !slices.Equal(gotMask, []bool{true, false}) {
		t.Fatalf("s.selectedMask mutated after phaseClosed: got %v, want [true false]", gotMask)
	}
	if gotStSel := snapshotStorageSelection(st); !slices.Equal(gotStSel, []bool{true, false}) {
		t.Fatalf("storage selection not restored after rejected UpdateOptions: got %v, want [true false]", gotStSel)
	}
}

func runConcurrentUpdateOptionsAndCancelStressTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "race-cancel", []seedFileSpec{
		{relPath: "a.bin", data: makeDeterministicPayload(16384, 0x31)},
		{relPath: "b.bin", data: makeDeterministicPayload(16384, 0x32)},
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

	for round := range 4 {
		runOneUpdateOptionsCancelRound(t, eng, rawFS, dlDir, built.metaBlob, opts, sel1, sel2, round)
	}
}

func runOneUpdateOptionsCancelRound(
	t *testing.T,
	eng *Engine,
	rawFS ports.ScopedRootFS,
	dlDir pathalg.LocalDir,
	metaBlob []byte,
	opts option.EffectiveTaskOptions,
	sel1, sel2 option.FileSelection,
	round int,
) {
	t.Helper()
	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, metaBlob, nil)
	cb := newRecordingCallbacks(rawFS, dlDir, dlDir, false)
	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("round %d Start: %v", round, err)
	}
	sess := rawSess.(*Session)
	select {
	case <-cb.metaCh:
	case errVal := <-cb.errCh:
		t.Fatalf("round %d unexpected OnError: %v", round, errVal)
	case <-time.After(5 * time.Second):
		t.Fatalf("round %d timed out waiting for OnMetadataResolved", round)
	}

	var closedSel atomic.Pointer[algebraic.Option[option.FileSelection]]
	var postCloseAccept atomic.Bool
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if gErr := spawnSelectFileHammerWorkers(n, sess, opts, sel1, sel2, &closedSel, &postCloseAccept); gErr != nil {
			return gErr
		}
		return n.Go(func(context.Context) error {
			cErr := sess.Cancel(context.Background())
			frozen := sess.currentOptions().SelectFile
			closedSel.Store(&frozen)
			return cErr
		})
	})
	if err != nil {
		t.Fatalf("round %d RunWait: %v", round, err)
	}
	if postCloseAccept.Load() {
		t.Fatalf("round %d UpdateOptions accepted select-file change or mutated selection after Cancel", round)
	}
	assertPostCancelSelectFileLocked(t, sess, opts, sel1, sel2, round)
}

func spawnSelectFileHammerWorkers(
	n *conc.Nursery,
	sess *Session,
	baseOpts option.EffectiveTaskOptions,
	sel1, sel2 option.FileSelection,
	closedSel *atomic.Pointer[algebraic.Option[option.FileSelection]],
	postCloseAccept *atomic.Bool,
) error {
	for w := range 3 {
		worker := w
		if err := n.Go(func(context.Context) error {
			runSelectFileHammerWorker(worker, sess, baseOpts, sel1, sel2, closedSel, postCloseAccept)
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func runSelectFileHammerWorker(
	worker int,
	sess *Session,
	baseOpts option.EffectiveTaskOptions,
	sel1, sel2 option.FileSelection,
	closedSel *atomic.Pointer[algebraic.Option[option.FileSelection]],
	postCloseAccept *atomic.Bool,
) {
	for i := range 60 {
		next := baseOpts.Clone()
		if (worker+i)%2 == 0 {
			next.SelectFile = algebraic.Some(sel2)
		} else {
			next.SelectFile = algebraic.Some(sel1)
		}
		frozen := closedSel.Load()
		uErr := sess.UpdateOptions(ports.SessionUpdate{Options: next})
		if frozen != nil && isPostCloseSelectFileViolation(sess, *frozen, next.SelectFile, uErr) {
			postCloseAccept.Store(true)
		}
	}
}

func isPostCloseSelectFileViolation(
	sess *Session,
	frozen, attempted algebraic.Option[option.FileSelection],
	uErr error,
) bool {
	changing := !fileSelectionEqual(frozen, attempted)
	if changing && (!errors.Is(uErr, ErrIllegalState) || !errors.Is(uErr, fsm.ErrIllegalTransition)) {
		return true
	}
	return !fileSelectionEqual(sess.currentOptions().SelectFile, frozen)
}

func assertPostCancelSelectFileLocked(
	t *testing.T,
	sess *Session,
	baseOpts option.EffectiveTaskOptions,
	sel1, sel2 option.FileSelection,
	round int,
) {
	t.Helper()
	before := sess.currentOptions().SelectFile
	other := baseOpts.Clone()
	if fileSelectionEqual(before, algebraic.Some(sel1)) {
		other.SelectFile = algebraic.Some(sel2)
	} else {
		other.SelectFile = algebraic.Some(sel1)
	}
	if uErr := sess.UpdateOptions(ports.SessionUpdate{Options: other}); !errors.Is(uErr, ErrIllegalState) || !errors.Is(uErr, fsm.ErrIllegalTransition) {
		t.Fatalf("round %d post-Cancel UpdateOptions err = %v, want ErrIllegalState + fsm.ErrIllegalTransition", round, uErr)
	}
	if after := sess.currentOptions().SelectFile; !fileSelectionEqual(before, after) {
		t.Fatalf("round %d post-Cancel SelectFile mutated from %v to %v", round, before, after)
	}
}

func TestBT_SetupOpenStorageReconcileAndAbortCoherence(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("open_torrent_and_public_magnet_honor_canceled_ctx", runOpenStorageCanceledCtxTest)
	t.Run("reconcile_rechecks_stopped_under_lock_including_initial_seed", runReconcilePostStopWindowTest)
	t.Run("abort_setup_marks_phase_closed_and_suppresses_graceful_metadata_errors", runAbortSetupAndGracefulMetadataErrorTest)
}

func runOpenStorageCanceledCtxTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	info := &metainfo.Info{
		Name:        "open-ctx",
		PieceLength: 16384,
		Length:      16384,
		Pieces:      make([]byte, 20),
	}
	layout, err := buildTorrentLayout(info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}

	st1 := newScopedTorrentStorage(context.Background(), rawFS, workDir, targetDir, layout, false, nil)
	defer func() { _ = st1.Close() }()
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := st1.OpenTorrent(canceledCtx, info, metainfo.Hash{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenTorrent(canceledCtx) err = %v, want context.Canceled", err)
	}

	st2 := newScopedTorrentStorage(canceledCtx, rawFS, workDir, targetDir, layout, false, nil)
	defer func() { _ = st2.Close() }()
	if _, err := st2.OpenTorrent(context.Background(), info, metainfo.Hash{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenTorrent(canceled sessionCtx) err = %v, want context.Canceled", err)
	}

	seedDir := mustTestDir(t, t.TempDir())
	built := buildTestTorrent(t, rawFS, seedDir, "open-mag.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(16384, 0x44)},
	}, 16384, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	pubCl, pubPeers, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	spec, err := torrent.TorrentSpecFromMetaInfoErr(built.metaInfo)
	if err != nil {
		t.Fatalf("TorrentSpecFromMetaInfoErr: %v", err)
	}
	spec.DeferStorageOpen = true
	spec.DisallowDataDownload = true
	spec.DisallowDataUpload = true
	tor, addedNew, err := pubCl.AddTorrentSpec(spec)
	if err != nil || !addedNew {
		t.Fatalf("AddTorrentSpec: addedNew=%v err=%v", addedNew, err)
	}
	<-tor.GotInfo()

	parsed, err := parseTorrentMetadata(built.metaBlob)
	if err != nil {
		t.Fatalf("parseTorrentMetadata: %v", err)
	}
	magLayout, err := buildTorrentLayout(&parsed.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	magSt := newScopedTorrentStorage(context.Background(), rawFS, workDir, targetDir, magLayout, false, nil)
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()
	cb := newRecordingCallbacks(rawFS, workDir, targetDir, false)
	sess := newInitializingTestSession(eng, workDir, cb, nursery, defaultTestEffectiveOptions())

	err = sess.openAndAttachPublicMagnet(canceledCtx, pubCl, pubPeers, tor, magSt, magLayout, defaultTestEffectiveOptions(), nil, parsed, built.metaBlob)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("openAndAttachPublicMagnet(canceledCtx) err = %v, want context.Canceled", err)
	}
	if sess.currentPhase() != phaseClosed {
		t.Fatalf("phase after aborted OpenStorage = %s, want closed", sess.currentPhase())
	}
	magSt.mu.RLock()
	stMode := magSt.mode
	magSt.mu.RUnlock()
	if stMode != storageModeClosed {
		t.Fatalf("storage mode after aborted OpenStorage = %v, want storageModeClosed", stMode)
	}
	if got := len(pubCl.Torrents()); got != 0 {
		t.Fatalf("publicClient leaked %d torrents after aborted OpenStorage", got)
	}
}

func runReconcilePostStopWindowTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "reconcile-window", []seedFileSpec{
		{relPath: "f1.bin", data: makeDeterministicPayload(16384, 0x51)},
		{relPath: "f2.bin", data: makeDeterministicPayload(16384, 0x52)},
	}, 16384, "", true)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	parsed, err := parseTorrentMetadata(built.metaBlob)
	if err != nil {
		t.Fatalf("parseTorrentMetadata: %v", err)
	}
	privCl, privPeers, err := eng.getPrivateClient()
	if err != nil {
		t.Fatalf("getPrivateClient: %v", err)
	}

	assertInitialSeedStoppedReconcileRejected(t, eng, rawFS, seedDir, privCl, privPeers, built, parsed)
	assertMidReconcileStopRejected(t, eng, rawFS, dlDir, privCl, privPeers, built, parsed)
}

func assertInitialSeedStoppedReconcileRejected(
	t *testing.T,
	eng *Engine,
	rawFS ports.ScopedRootFS,
	seedDir pathalg.LocalDir,
	privCl *torrent.Client,
	privPeers *peerTracker,
	built builtTestTorrent,
	parsed *parsedTorrentMeta,
) {
	t.Helper()
	layoutSeed, err := buildTorrentLayout(&parsed.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	stSeed := newScopedTorrentStorage(context.Background(), rawFS, seedDir, seedDir, layoutSeed, true, nil)
	defer func() { _ = stSeed.Close() }()
	specSeed, err := torrent.TorrentSpecFromMetaInfoErr(parsed.metaInfo)
	if err != nil {
		t.Fatalf("TorrentSpecFromMetaInfoErr: %v", err)
	}
	specSeed.Storage = stSeed
	specSeed.DisallowDataDownload = true
	torSeed, addedNew, err := privCl.AddTorrentSpec(specSeed)
	if err != nil || !addedNew {
		t.Fatalf("AddTorrentSpec: addedNew=%v err=%v", addedNew, err)
	}
	defer torSeed.Drop()
	<-torSeed.GotInfo()

	nurserySeed, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nurserySeed.Close() }()
	cbSeed := newRecordingCallbacks(rawFS, seedDir, seedDir, false)
	sessSeed := newInitializingTestSession(eng, seedDir, cbSeed, nurserySeed, defaultTestEffectiveOptions())
	sessSeed.initialSeed = true
	sessSeed.stopped.Store(true)

	_, _, rErr := sessSeed.reconcileAndPublishMetadata(context.Background(), metadataPublishParams{
		cl:        privCl,
		pt:        privPeers,
		tor:       torSeed,
		st:        stSeed,
		layout:    layoutSeed,
		setupOpts: defaultTestEffectiveOptions(),
		isPrivate: true,
		metaBlob:  built.metaBlob,
	})
	if !errors.Is(rErr, context.Canceled) {
		t.Fatalf("initialSeed reconcileAndPublishMetadata(stopped) err = %v, want context.Canceled", rErr)
	}
	sessSeed.mu.RLock()
	pubTor := sessSeed.tor
	pubSt := sessSeed.storage
	sessSeed.mu.RUnlock()
	if pubTor != nil || pubSt != nil {
		t.Fatalf("stopped initialSeed published tor=%v storage=%v, want (nil, nil)", pubTor, pubSt)
	}
}

func assertMidReconcileStopRejected(
	t *testing.T,
	eng *Engine,
	rawFS ports.ScopedRootFS,
	dlDir pathalg.LocalDir,
	privCl *torrent.Client,
	privPeers *peerTracker,
	built builtTestTorrent,
	parsed *parsedTorrentMeta,
) {
	t.Helper()
	sel1 := mustParseSelection(t, "0")
	sel2 := mustParseSelection(t, "1")
	setupOpts := defaultTestEffectiveOptions()
	setupOpts.SelectFile = algebraic.Some(sel1)

	var sessPtr atomic.Pointer[Session]
	var stopInjected atomic.Bool
	hfs := &hookScopedFS{
		ScopedRootFS: rawFS,
		onClose: func() {
			if !stopInjected.CompareAndSwap(false, true) {
				return
			}
			if s := sessPtr.Load(); s != nil {
				s.mu.Lock()
				s.stopped.Store(true)
				s.markClosedLocked()
				s.mu.Unlock()
			}
		},
	}
	layoutDL, err := buildTorrentLayout(&parsed.info, setupOpts, nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout(dl): %v", err)
	}
	stDL := newScopedTorrentStorage(context.Background(), hfs, dlDir, dlDir, layoutDL, false, nil)
	defer func() { _ = stDL.Close() }()
	tiDL, err := stDL.OpenTorrent(context.Background(), &parsed.info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent(dl): %v", err)
	}
	if _, err := tiDL.Piece(parsed.info.Piece(0)).WriteAt(makeDeterministicPayload(16384, 0x51), 0); err != nil {
		t.Fatalf("WriteAt(dl): %v", err)
	}
	specDL, err := torrent.TorrentSpecFromMetaInfoErr(parsed.metaInfo)
	if err != nil {
		t.Fatalf("TorrentSpecFromMetaInfoErr(dl): %v", err)
	}
	specDL.Storage = stDL
	torDL, addedNew, err := privCl.AddTorrentSpec(specDL)
	if err != nil || !addedNew {
		t.Fatalf("AddTorrentSpec(dl): addedNew=%v err=%v", addedNew, err)
	}
	defer torDL.Drop()
	<-torDL.GotInfo()

	nurseryDL, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery(dl): %v", err)
	}
	defer func() { _ = nurseryDL.Close() }()
	cbDL := newRecordingCallbacks(rawFS, dlDir, dlDir, false)
	sessDL := newInitializingTestSession(eng, dlDir, cbDL, nurseryDL, setupOpts)
	updatedOpts := setupOpts.Clone()
	updatedOpts.SelectFile = algebraic.Some(sel2)
	if err := sessDL.UpdateOptions(ports.SessionUpdate{Options: updatedOpts}); err != nil {
		t.Fatalf("UpdateOptions: %v", err)
	}
	sessPtr.Store(sessDL)

	_, _, rErr := sessDL.reconcileAndPublishMetadata(context.Background(), metadataPublishParams{
		cl:        privCl,
		pt:        privPeers,
		tor:       torDL,
		st:        stDL,
		layout:    layoutDL,
		setupOpts: setupOpts,
		isPrivate: true,
		metaBlob:  built.metaBlob,
	})
	if !stopInjected.Load() {
		t.Fatal("expected mid-reconcile stop hook to fire")
	}
	if !errors.Is(rErr, context.Canceled) {
		t.Fatalf("mid-reconcile stopped err = %v, want context.Canceled", rErr)
	}
	sessDL.mu.RLock()
	gotTor := sessDL.tor
	gotSt := sessDL.storage
	sessDL.mu.RUnlock()
	if gotTor != nil || gotSt != nil {
		t.Fatalf("mid-reconcile stopped published tor=%v storage=%v, want (nil, nil)", gotTor, gotSt)
	}
}

func runAbortSetupAndGracefulMetadataErrorTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "abort-meta.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(32*1024, 0x61)},
	}, 16*1024, tracker.URL(""), false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	assertPhaseClosedAtGenuineMetadataError(t, eng, tk)

	gracefulCases := []struct {
		name      string
		cancelCtx bool
		metaErr   error
	}{
		{name: "parent_ctx_cancel", cancelCtx: true, metaErr: context.Canceled},
		{name: "bt_illegal_state", metaErr: ErrIllegalState},
		{name: "fsm_illegal_transition", metaErr: fsm.ErrIllegalTransition},
		{name: "scheduler_illegal_state", metaErr: errors.New("scheduler: illegal task state")},
		{name: "scheduler_illegal_state_wrapped", metaErr: fmt.Errorf("scheduler: illegal task state: %w", errors.New("stale gen"))},
		{name: "scheduler_illegal_state_outer_wrapped", metaErr: fmt.Errorf("persist metadata: %w", errors.New("scheduler: illegal task state"))},
		{name: "scheduler_closed", metaErr: errors.New("scheduler: closed")},
		{name: "scheduler_closed_wrapped", metaErr: fmt.Errorf("scheduler: closed: %w", errors.New("shutting down"))},
		{name: "scheduler_closed_outer_wrapped", metaErr: fmt.Errorf("persist metadata: %w", errors.New("scheduler: closed"))},
	}
	for _, tc := range gracefulCases {
		t.Run(tc.name, func(t *testing.T) {
			assertGracefulMetadataAbortSuppressesError(t, eng, tk, tc.cancelCtx, tc.metaErr)
		})
	}

	nonGracefulCases := []struct {
		name    string
		metaErr error
	}{
		{name: "unexpected_context_canceled_unstopped", metaErr: context.Canceled},
		{name: "engine_closed_unstopped", metaErr: ErrEngineClosed},
	}
	for _, tc := range nonGracefulCases {
		t.Run(tc.name, func(t *testing.T) {
			assertNonGracefulMetadataErrorEmitsOnError(t, eng, tk, tc.metaErr)
		})
	}
	t.Run("engine_closed_during_close_window_suppresses_error", func(t *testing.T) {
		assertClosedEngineSetupSuppressesError(t, rawFS, dlDir, tk)
	})
}

func assertClosedEngineSetupSuppressesError(t *testing.T, rawFS ports.ScopedRootFS, dlDir pathalg.LocalDir, tk *task.Task) {
	t.Helper()
	closedEng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = closedEng.Close()
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	var errCount atomic.Int32
	cb := &phaseInspectingCallbacks{
		onError: func(task.ErrorKind, error) { errCount.Add(1) },
	}
	sess := newInitializingTestSession(closedEng, dlDir, cb, nursery, defaultTestEffectiveOptions())
	sess.taskSnapshot = tk.Clone()

	if sess.isGracefulSetupAbortErr(ErrEngineClosed) {
		t.Fatal("open engine must not treat ErrEngineClosed as graceful setup abort")
	}
	if err := closedEng.Close(); err != nil {
		t.Fatalf("closedEng.Close: %v", err)
	}
	if !sess.isGracefulSetupAbortErr(ErrEngineClosed) {
		t.Fatal("closed engine must treat ErrEngineClosed as graceful setup abort")
	}
	if err := sess.run(context.Background()); err != nil {
		t.Fatalf("sess.run: %v", err)
	}
	if got := errCount.Load(); got != 0 {
		t.Fatalf("emitted %d spurious OnError callbacks when Engine.Close raced with setupTorrent", got)
	}
	if sess.currentPhase() != phaseClosed {
		t.Fatalf("phase after closed-engine setup abort = %s, want closed", sess.currentPhase())
	}
}

func assertNonGracefulMetadataErrorEmitsOnError(t *testing.T, eng *Engine, tk *task.Task, metaErr error) {
	t.Helper()
	errSeen := make(chan error, 1)
	cb := &phaseInspectingCallbacks{
		onMeta: func(ports.ResolvedMetadata) error {
			return metaErr
		},
		onError: func(_ task.ErrorKind, err error) {
			select {
			case errSeen <- err:
			default:
			}
		},
	}
	rs, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	s := rs.(*Session)
	select {
	case gotErr := <-errSeen:
		if !errors.Is(gotErr, metaErr) {
			t.Fatalf("OnError err = %v, want %v", gotErr, metaErr)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for OnError on non-graceful setup error %v", metaErr)
	}
	<-s.doneCh
	if s.currentPhase() != phaseClosed {
		t.Fatalf("phase after non-graceful error = %s, want closed", s.currentPhase())
	}
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
}

func assertPhaseClosedAtGenuineMetadataError(t *testing.T, eng *Engine, tk *task.Task) {
	t.Helper()
	var phaseAtOnError atomic.Int32
	phaseAtOnError.Store(-1)
	var sessRef atomic.Pointer[Session]
	errSeen := make(chan error, 1)
	cbReal := &phaseInspectingCallbacks{
		onMeta: func(ports.ResolvedMetadata) error {
			return errors.New("simulated repo write failure")
		},
		onError: func(_ task.ErrorKind, err error) {
			if s := sessRef.Load(); s != nil {
				phaseAtOnError.Store(int32(s.currentPhase()))
			}
			select {
			case errSeen <- err:
			default:
			}
		},
	}
	rawSess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cbReal)
	if err != nil {
		t.Fatalf("Start(real meta err): %v", err)
	}
	sess := rawSess.(*Session)
	sessRef.Store(sess)
	select {
	case <-errSeen:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for OnError on genuine metadata failure")
	}
	<-sess.doneCh
	if gotPhase := btSessionPhase(phaseAtOnError.Load()); gotPhase != phaseClosed {
		t.Fatalf("phase during OnError after abortSetupTorrent = %s, want closed (PhaseStorageCoherence)", gotPhase)
	}
	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
}

func assertGracefulMetadataAbortSuppressesError(t *testing.T, eng *Engine, tk *task.Task, cancelCtx bool, metaErr error) {
	t.Helper()
	startCtx, cancelStart := context.WithCancel(context.Background())
	defer cancelStart()

	var errCount atomic.Int32
	cb := &phaseInspectingCallbacks{
		onMeta: func(ports.ResolvedMetadata) error {
			if cancelCtx {
				cancelStart()
			}
			return metaErr
		},
		onError: func(task.ErrorKind, error) {
			errCount.Add(1)
		},
	}
	rs, err := eng.Start(startCtx, tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	s := rs.(*Session)
	select {
	case <-s.doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for session run exit")
	}
	if got := errCount.Load(); got != 0 {
		t.Fatalf("emitted %d spurious OnError callbacks on graceful metadata abort", got)
	}
	if s.currentPhase() != phaseClosed {
		t.Fatalf("phase after abort = %s, want closed", s.currentPhase())
	}
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
}

type phaseInspectingCallbacks struct {
	onMeta      func(ports.ResolvedMetadata) error
	onMetaCtx   func(context.Context, ports.ResolvedMetadata) error
	onStateHint func(task.TaskStateKind)
	onCompleted func()
	onError     func(task.ErrorKind, error)
}

func (c *phaseInspectingCallbacks) OnMetadataResolved(ctx context.Context, meta ports.ResolvedMetadata) error {
	if c.onMetaCtx != nil {
		return c.onMetaCtx(ctx, meta)
	}
	if c.onMeta != nil {
		return c.onMeta(meta)
	}
	return nil
}

func (c *phaseInspectingCallbacks) OnProgress(task.TaskProgress, task.TaskLiveMetrics) {}

func (c *phaseInspectingCallbacks) OnStateHint(state task.TaskStateKind) {
	if c.onStateHint != nil {
		c.onStateHint(state)
	}
}

func (c *phaseInspectingCallbacks) OnCompleted() {
	if c.onCompleted != nil {
		c.onCompleted()
	}
}

func (c *phaseInspectingCallbacks) OnError(kind task.ErrorKind, err error) {
	if c.onError != nil {
		c.onError(kind, err)
	}
}

func TestBT_NoPostStopCallbacksAndEnterSeedingPhaseGuards(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("enter_seeding_phase_guards_stopped_and_canceled_ctx", runEnterSeedingGuardsTest)
	t.Run("no_metadata_or_active_hint_after_stop", runNoMetadataOrActiveHintAfterStopTest)
	t.Run("no_on_completed_when_stopped_during_finalize_sync", runNoOnCompletedAfterStopInFinalizeSyncTest)
}

func runEnterSeedingGuardsTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	dlDir := mustTestDir(t, t.TempDir())
	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	var hints atomic.Int32
	cb := &phaseInspectingCallbacks{
		onStateHint: func(task.TaskStateKind) { hints.Add(1) },
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	sess1 := newInitializingTestSession(eng, dlDir, cb, nursery, defaultTestEffectiveOptions())
	sess1.initialSeed = true
	if err := sess1.enterSeedingPhase(canceledCtx, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("enterSeedingPhase(canceledCtx) err = %v, want context.Canceled", err)
	}
	if sess1.currentPhase() != phaseInitializing {
		t.Fatalf("enterSeedingPhase(canceledCtx) mutated phase to %s, want initializing", sess1.currentPhase())
	}

	sess2 := newInitializingTestSession(eng, dlDir, cb, nursery, defaultTestEffectiveOptions())
	sess2.phase.Store(int32(phaseFinalizing))
	sess2.stopped.Store(true)
	if err := sess2.enterSeedingPhase(context.Background(), true); !errors.Is(err, context.Canceled) {
		t.Fatalf("enterSeedingPhase(stopped) err = %v, want context.Canceled", err)
	}
	if sess2.currentPhase() != phaseFinalizing {
		t.Fatalf("enterSeedingPhase(stopped) mutated phase to %s, want finalizing", sess2.currentPhase())
	}
	if hints.Load() != 0 {
		t.Fatalf("expected 0 StateSeeding hints on aborted enterSeedingPhase, got %d", hints.Load())
	}
}

func runNoMetadataOrActiveHintAfterStopTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "post-stop-meta.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(16384, 0x71)},
	}, 16384, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	var sessRef atomic.Pointer[Session]
	var activeHints atomic.Int32
	var errCount atomic.Int32
	var metaCalls atomic.Int32
	metaHit := make(chan struct{}, 1)
	cb := &phaseInspectingCallbacks{
		onMeta: func(ports.ResolvedMetadata) error {
			metaCalls.Add(1)
			select {
			case metaHit <- struct{}{}:
			default:
			}
			if s := sessRef.Load(); s != nil {
				s.mu.Lock()
				s.stopped.Store(true)
				s.mu.Unlock()
			}
			return nil
		},
		onStateHint: func(state task.TaskStateKind) {
			if state == task.StateActive {
				activeHints.Add(1)
			}
		},
		onError: func(task.ErrorKind, error) {
			errCount.Add(1)
		},
	}

	rawSess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	sess := rawSess.(*Session)
	sessRef.Store(sess)

	select {
	case <-metaHit:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnMetadataResolved")
	}
	_ = sess.Cancel(context.Background())

	parsed, err := parseTorrentMetadata(built.metaBlob)
	if err != nil {
		t.Fatalf("parseTorrentMetadata: %v", err)
	}
	layout, err := buildTorrentLayout(&parsed.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	var directMeta, directActive atomic.Int32
	var directSess *Session
	directCB := &phaseInspectingCallbacks{
		onMeta: func(ports.ResolvedMetadata) error {
			directMeta.Add(1)
			directSess.stopped.Store(true)
			return nil
		},
		onStateHint: func(task.TaskStateKind) {
			directActive.Add(1)
		},
	}
	directSess = newInitializingTestSession(eng, dlDir, directCB, nursery, defaultTestEffectiveOptions())
	directSess.phase.Store(int32(phaseDownloading))

	directSess.stopped.Store(true)
	if err := directSess.emitMetadataWithReconcile(
		context.Background(), layout, built.metaBlob,
		algebraic.None[option.FileSelection](),
		buildResolvedMetadata(layout, []bool{true}, nil, built.metaBlob),
	); !errors.Is(err, context.Canceled) {
		t.Fatalf("emitMetadataWithReconcile(stopped) err = %v, want context.Canceled", err)
	}
	if directMeta.Load() != 0 {
		t.Fatalf("OnMetadataResolved fired %d times while stopped", directMeta.Load())
	}

	directSess.stopped.Store(false)
	if err := directSess.emitMetadataWithReconcile(
		context.Background(), layout, built.metaBlob,
		algebraic.None[option.FileSelection](),
		buildResolvedMetadata(layout, []bool{true}, nil, built.metaBlob),
	); !errors.Is(err, context.Canceled) {
		t.Fatalf("emitMetadataWithReconcile(stopped during cb) err = %v, want context.Canceled", err)
	}
	if directMeta.Load() != 1 || directActive.Load() != 0 || errCount.Load() != 0 {
		t.Fatalf("unexpected callbacks: directMeta=%d directActive=%d errCount=%d",
			directMeta.Load(), directActive.Load(), errCount.Load())
	}
}

func runNoOnCompletedAfterStopInFinalizeSyncTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "stop-during-sync.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(16384, 0x81)},
	}, 16384, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	var sessPtr atomic.Pointer[Session]
	var syncHooked atomic.Bool
	hfs := &hookScopedFS{
		ScopedRootFS: rawFS,
		onSync: func() {
			if !syncHooked.CompareAndSwap(false, true) {
				return
			}
			if s := sessPtr.Load(); s != nil {
				s.mu.Lock()
				s.stopped.Store(true)
				s.markClosedLocked()
				s.mu.Unlock()
			}
		},
	}

	parsed, err := parseTorrentMetadata(built.metaBlob)
	if err != nil {
		t.Fatalf("parseTorrentMetadata: %v", err)
	}
	layout, err := buildTorrentLayout(&parsed.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), hfs, dlDir, dlDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), &parsed.info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(parsed.info.Piece(0)).WriteAt(makeDeterministicPayload(16384, 0x81), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()

	var completedCount atomic.Int32
	cb := &phaseInspectingCallbacks{
		onCompleted: func() { completedCount.Add(1) },
	}
	sess := newInitializingTestSession(eng, dlDir, cb, nursery, defaultTestEffectiveOptions())
	sess.mu.Lock()
	sess.storage = st
	sess.layout = layout
	sess.selectedMask = []bool{true}
	sess.selectedFiles = []bool{true}
	sess.phase.Store(int32(phaseDownloading))
	sess.mu.Unlock()
	sessPtr.Store(sess)

	finished, fErr := sess.finishDownloadAndNotify(context.Background(), []bool{true})
	if !syncHooked.Load() {
		t.Fatal("expected Sync hook inside SyncAndReleaseForFinalize to fire")
	}
	if finished || !errors.Is(fErr, context.Canceled) {
		t.Fatalf("finishDownloadAndNotify(stopped during sync) = (%v, %v), want (false, context.Canceled)", finished, fErr)
	}
	if got := completedCount.Load(); got != 0 {
		t.Fatalf("OnCompleted fired %d times after stop during SyncAndReleaseForFinalize", got)
	}
}

func TestBT_ShutdownMagnetLeakSeedingAnnounceAndOnFinalized(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("expired_ctx_shutdown_never_leaks_magnet_torrent", runShutdownExpiredCtxNoMagnetLeakTest)
	t.Run("shutdown_during_setup_never_emits_spurious_error", runShutdownDuringSetupNoSpuriousErrorTest)
	t.Run("seeding_stop_announce_survives_concurrent_pause", runSeedingStopAnnounceSurvivesPauseTest)
	t.Run("on_finalized_fails_closed_when_stopped_closed_or_illegal_phase", runOnFinalizedFailClosedTest)
}

func runShutdownDuringSetupNoSpuriousErrorTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "shutdown-order.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(16384, 0x99)},
	}, 16384, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	for round := range 8 {
		var errCount atomic.Int32
		cb := &phaseInspectingCallbacks{
			onError: func(task.ErrorKind, error) { errCount.Add(1) },
		}
		sess, sErr := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
		if sErr != nil {
			t.Fatalf("round %d Start: %v", round, sErr)
		}
		if round%2 == 0 {
			if pErr := sess.Pause(context.Background()); pErr != nil {
				t.Fatalf("round %d Pause: %v", round, pErr)
			}
		} else {
			if cErr := sess.Cancel(context.Background()); cErr != nil {
				t.Fatalf("round %d Cancel: %v", round, cErr)
			}
		}
		if got := errCount.Load(); got != 0 {
			t.Fatalf("round %d emitted %d spurious OnError callbacks during graceful shutdown", round, got)
		}
	}
}

func runShutdownExpiredCtxNoMagnetLeakTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "mag-leak.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(16384, 0x91)},
	}, 16384, tracker.URL(""), true)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	pubCl, pubPeers, err := eng.getPublicClient()
	if err != nil {
		t.Fatalf("getPublicClient: %v", err)
	}
	spec, err := torrent.TorrentSpecFromMagnetUri(built.magnetURI)
	if err != nil {
		t.Fatalf("TorrentSpecFromMagnetUri: %v", err)
	}
	spec.DeferStorageOpen = true
	spec.DisallowDataDownload = true
	spec.DisallowDataUpload = true
	tor, addedNew, err := pubCl.AddTorrentSpec(spec)
	if err != nil || !addedNew {
		t.Fatalf("AddTorrentSpec: addedNew=%v err=%v", addedNew, err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		tor.Drop()
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()
	cb := newRecordingCallbacks(rawFS, dlDir, dlDir, false)
	sess := newInitializingTestSession(eng, dlDir, cb, nursery, defaultTestEffectiveOptions())
	sess.stopped.Store(true)
	if err := sess.publishResolvingMagnet(context.Background(), pubCl, pubPeers, tor, flattenTrackers(spec.Trackers)); !errors.Is(err, context.Canceled) {
		t.Fatalf("publishResolvingMagnet(stopped) err = %v, want context.Canceled", err)
	}
	if got := len(pubCl.Torrents()); got != 0 {
		t.Fatalf("publicClient leaked %d torrents after publishResolvingMagnet abort", got)
	}

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, nil, []string{built.magnetURI})
	cb1 := newRecordingCallbacks(rawFS, dlDir, dlDir, false)
	sess1, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb1)
	if err != nil {
		t.Fatalf("Start(magnet 1): %v", err)
	}
	tracker.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.InfoHash == built.infoHash
	})
	expiredCtx, cancelExpired := context.WithCancel(context.Background())
	cancelExpired()
	if err := sess1.Cancel(expiredCtx); err != nil {
		t.Fatalf("Cancel(expiredCtx): %v", err)
	}
	if got := len(pubCl.Torrents()); got != 0 {
		t.Fatalf("publicClient leaked %d torrents after Cancel(expiredCtx)", got)
	}

	cb2 := newRecordingCallbacks(rawFS, dlDir, dlDir, false)
	sess2, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb2)
	if err != nil {
		t.Fatalf("Start(magnet 2): %v", err)
	}
	tracker.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.InfoHash == built.infoHash && len(tracker.Records()) >= 2
	})
	cb2.mu.Lock()
	errVal := cb2.errVal
	cb2.mu.Unlock()
	if errVal != nil {
		t.Fatalf("retry magnet failed with OnError (possible leaked torrent): %v", errVal)
	}
	if err := sess2.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel(magnet 2): %v", err)
	}
}

func runSeedingStopAnnounceSurvivesPauseTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	targetDir := mustTestDir(t, t.TempDir())

	gate := newGatedStoppedTracker(t)
	defer gate.close()

	payload := makeDeterministicPayload(16384, 0xA1)
	built := buildTestTorrent(t, rawFS, targetDir, "seed-pause-race.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16384, gate.srv.URL+"/announce", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, targetDir, algebraic.None[pathalgDirAlias](), task.StateSeeding, built.metaBlob, nil)
	dest, err := pathalg.LocalRootedDestFromComponentsFor(rawFS.LocalPathFlavor(), "seed-pause-race.bin")
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor: %v", err)
	}
	tk.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}

	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0
	opts.SeedTime = mustSeedTimeDuration(t, 20*time.Millisecond)

	var completedAfterStop atomic.Int32
	var paused atomic.Bool
	cb := &phaseInspectingCallbacks{
		onCompleted: func() {
			if paused.Load() {
				completedAfterStop.Add(1)
			}
		},
	}

	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Start(seeding): %v", err)
	}
	sess := rawSess.(*Session)

	select {
	case <-gate.stoppedHit:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for seeding goal event=stopped request")
	}
	waitCondition(t, 5*time.Second, "stoppedSent CAS claimed", func() bool {
		return sess.stoppedSent.Load()
	})

	pauseDone := runConcurrentPauseWhileStoppedInFlight(t, sess, &paused, gate.release)
	if !t.Failed() {
		if pErr := <-pauseDone; pErr != nil {
			t.Fatalf("Pause during seeding stopped announce: %v", pErr)
		}
	}
	if got := gate.aborted.Load(); got != 0 {
		t.Fatalf("event=stopped was aborted %d times by concurrent Pause", got)
	}
	if got := gate.completed.Load(); got < 1 {
		t.Fatalf("event=stopped completed count = %d, want >= 1", got)
	}
	if got := completedAfterStop.Load(); got != 0 {
		t.Fatalf("OnCompleted fired %d times after concurrent Pause during seeding stop", got)
	}
}

type gatedStoppedTracker struct {
	srv         *httptest.Server
	stoppedHit  chan struct{}
	releaseCh   chan struct{}
	releaseOnce sync.Once
	completed   atomic.Int32
	aborted     atomic.Int32
}

func newGatedStoppedTracker(t *testing.T) *gatedStoppedTracker {
	t.Helper()
	g := &gatedStoppedTracker{
		stoppedHit: make(chan struct{}, 1),
		releaseCh:  make(chan struct{}),
	}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("event") == "stopped" {
			select {
			case g.stoppedHit <- struct{}{}:
			default:
			}
			select {
			case <-g.releaseCh:
				g.completed.Add(1)
			case <-r.Context().Done():
				g.aborted.Add(1)
				return
			}
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("d8:intervali60e5:peers0:e"))
	}))
	return g
}

func (g *gatedStoppedTracker) release() {
	g.releaseOnce.Do(func() { close(g.releaseCh) })
}

func (g *gatedStoppedTracker) close() {
	g.release()
	g.srv.Close()
}

func runConcurrentPauseWhileStoppedInFlight(
	t *testing.T,
	sess *Session,
	paused *atomic.Bool,
	release func(),
) chan error {
	t.Helper()
	pauseDone := make(chan error, 1)
	err := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(context.Context) error {
			paused.Store(true)
			pauseDone <- sess.Pause(context.Background())
			return nil
		}); gErr != nil {
			return gErr
		}
		waitCondition(t, 5*time.Second, "Pause sets stopped=true", func() bool {
			return sess.stopped.Load()
		})
		if sErr := sys.NewRealClock().Sleep(ctx, 40*time.Millisecond); sErr != nil {
			return sErr
		}
		select {
		case pErr := <-pauseDone:
			release()
			t.Errorf("Pause returned prematurely (%v) before tracker stopped response was released; sendStoppedAnnounces aborted on nursery cancel", pErr)
		default:
			release()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("RunWait: %v", err)
	}
	return pauseDone
}

func runOnFinalizedFailClosedTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, rawFS, seedDir, "on-finalized-guard.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(16384, 0xB1)},
	}, 16384, tracker.URL(""), false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk1 := makeTestBTTask(t, targetDir, algebraic.Some(workDir), task.StateResolving, built.metaBlob, nil)
	cb1 := newRecordingCallbacks(rawFS, workDir, targetDir, false)
	rawSess1, err := eng.Start(context.Background(), tk1, defaultTestEffectiveOptions(), cb1)
	if err != nil {
		t.Fatalf("Start(downloading): %v", err)
	}
	sess1 := rawSess1.(*Session)
	waitForPhase(t, sess1, phaseDownloading, 5*time.Second)

	if err := sess1.OnFinalized(nil); !errors.Is(err, ErrIllegalState) || !errors.Is(err, fsm.ErrIllegalTransition) {
		t.Fatalf("OnFinalized(phaseDownloading) err = %v, want ErrIllegalState + fsm.ErrIllegalTransition", err)
	}
	sess1.mu.RLock()
	st1 := sess1.storage
	sess1.mu.RUnlock()
	if st1 == nil {
		t.Fatal("expected non-nil storage in phaseDownloading")
	}
	st1.mu.RLock()
	mode1 := st1.mode
	st1.mu.RUnlock()
	if mode1 != storageModeDownloading {
		t.Fatalf("storage mode after rejected OnFinalized = %v, want storageModeDownloading", mode1)
	}
	if err := sess1.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel(sess1): %v", err)
	}

	_, _, cleanupSeeder := newLoopbackSeeder(t, rawFS, seedDir, built)
	defer cleanupSeeder()

	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0
	opts.SeedTime = option.SeedTimeUnlimited()
	cb2 := newRecordingCallbacks(rawFS, workDir, targetDir, false)
	rawSess2, err := eng.Start(context.Background(), tk1, opts, cb2)
	if err != nil {
		t.Fatalf("Start(finalizing): %v", err)
	}
	sess2 := rawSess2.(*Session)
	cb2.waitCompleted(t, 1, 20*time.Second)
	waitForPhase(t, sess2, phaseFinalizing, 5*time.Second)

	meta, ok := cb2.lastMeta()
	if !ok {
		t.Fatal("expected resolved metadata")
	}
	committed := cb2.commitFiles(meta.Files)

	if err := sess2.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel(sess2): %v", err)
	}
	if err := sess2.OnFinalized(committed); !errors.Is(err, ErrStorageClosed) {
		t.Fatalf("OnFinalized(after Cancel) err = %v, want ErrStorageClosed", err)
	}
}

func TestSessionHandshake_UntrustedMagnetSchedulerSubstringEmitsOnError(t *testing.T) {
	defer verifyNoLeaks(t)

	rawFS := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()

	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	built := buildTestTorrent(t, rawFS, seedDir, "untrusted-magnet-meta.bin", []seedFileSpec{
		{relPath: "", data: makeDeterministicPayload(32*1024, 0x73)},
	}, 16*1024, tracker.URL(""), false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	magnetCases := []struct {
		name       string
		uri        string
		wantSubstr string
	}{
		{
			name:       "magnet_scheduler_closed",
			uri:        "magnet:?xt=urn:btih:scheduler:%20closed",
			wantSubstr: "scheduler: closed",
		},
		{
			name:       "magnet_scheduler_illegal_task_state",
			uri:        "magnet:?xt=urn:btih:scheduler:%20illegal%20task%20state",
			wantSubstr: "scheduler: illegal task state",
		},
	}
	for _, tc := range magnetCases {
		t.Run(tc.name, func(t *testing.T) {
			assertUntrustedMagnetEmitsOnError(t, eng, dlDir, tc.uri, tc.wantSubstr)
		})
	}

	t.Run("is_graceful_setup_abort_scoped_to_metadata_callback", func(t *testing.T) {
		assertGracefulSetupAbortScopedToMetadataCallback(t, eng)
	})

	tkMeta := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	callbackGraceful := []struct {
		name    string
		metaErr error
	}{
		{name: "callback_scheduler_closed", metaErr: errors.New("scheduler: closed")},
		{name: "callback_scheduler_closed_wrapped", metaErr: fmt.Errorf("persist metadata: %w", errors.New("scheduler: closed"))},
		{name: "callback_scheduler_illegal_task_state", metaErr: errors.New("scheduler: illegal task state")},
		{name: "callback_scheduler_illegal_task_state_wrapped", metaErr: fmt.Errorf("persist metadata: %w", errors.New("scheduler: illegal task state"))},
	}
	for _, tc := range callbackGraceful {
		t.Run(tc.name, func(t *testing.T) {
			assertGracefulMetadataAbortSuppressesError(t, eng, tkMeta, false, tc.metaErr)
		})
	}
}

func assertUntrustedMagnetEmitsOnError(t *testing.T, eng *Engine, dlDir pathalg.LocalDir, uri, wantSubstr string) {
	t.Helper()
	type emittedErr struct {
		kind task.ErrorKind
		err  error
	}
	errCh := make(chan emittedErr, 1)
	cb := &phaseInspectingCallbacks{
		onError: func(kind task.ErrorKind, err error) {
			select {
			case errCh <- emittedErr{kind: kind, err: err}:
			default:
			}
		},
	}
	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, nil, []string{uri})
	rs, startErr := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if startErr != nil {
		t.Fatalf("Start(%q): %v", uri, startErr)
	}
	s := rs.(*Session)

	select {
	case got := <-errCh:
		if got.kind != task.ErrorInvalidInput {
			t.Fatalf("OnError kind = %v, want ErrorInvalidInput (err=%v)", got.kind, got.err)
		}
		if !errors.Is(got.err, ErrInvalidMagnet) {
			t.Fatalf("OnError err = %v, want ErrInvalidMagnet", got.err)
		}
		if !strings.Contains(got.err.Error(), wantSubstr) {
			t.Fatalf("OnError err = %q, expected untrusted substring %q to be present in parse error", got.err.Error(), wantSubstr)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for OnError on untrusted magnet %q (task wedged in StateResolving)", uri)
	}

	<-s.doneCh
	if s.currentPhase() != phaseClosed {
		t.Fatalf("phase after untrusted magnet error = %s, want closed", s.currentPhase())
	}
	if err := s.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
}

func assertGracefulSetupAbortScopedToMetadataCallback(t *testing.T, eng *Engine) {
	t.Helper()
	sess := &Session{engine: eng}
	nonGraceful := []error{
		fmt.Errorf("%w: scheduler: closed", ErrInvalidMagnet),
		fmt.Errorf("%w: scheduler: illegal task state", ErrInvalidTorrent),
		errors.New("scheduler: closed"),
		errors.New("scheduler: illegal task state"),
		&metadataCallbackError{err: errors.New("simulated repo write failure")},
	}
	for _, errVal := range nonGraceful {
		if sess.isGracefulSetupAbortErr(errVal) {
			t.Fatalf("isGracefulSetupAbortErr(%v) = true, want false", errVal)
		}
	}

	graceful := []error{
		&metadataCallbackError{err: errors.New("scheduler: closed")},
		&metadataCallbackError{err: fmt.Errorf("wrap: %w", errors.New("scheduler: closed"))},
		&metadataCallbackError{err: errors.New("scheduler: illegal task state")},
		&metadataCallbackError{err: fmt.Errorf("wrap: %w", errors.New("scheduler: illegal task state"))},
		fmt.Errorf("outer: %w", &metadataCallbackError{err: errors.New("scheduler: closed")}),
	}
	for _, errVal := range graceful {
		if !sess.isGracefulSetupAbortErr(errVal) {
			t.Fatalf("isGracefulSetupAbortErr(%v) = false, want true", errVal)
		}
	}
}

func TestBT_DetachPublicUpgradeUnclaimedAndExpiredCtxShutdown(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("detach_public_upgrade_unclaimed_aborts_cleanly", runDetachPublicUpgradeUnclaimedTest)
	t.Run("cancel_expired_ctx_while_parked_in_on_metadata_resolved", runCancelExpiredCtxInMetadataCallbackTest)
	t.Run("cancel_expired_ctx_while_downloading", runCancelExpiredCtxWhileDownloadingTest)
}

func runDetachPublicUpgradeUnclaimedTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	tr := newLoopbackTracker(t)
	defer tr.Close()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(16*1024, 0x3b)
	built := buildTestTorrent(t, rawFS, seedDir, "unclaimed-priv.bin", []seedFileSpec{
		{relPath: "", data: payload},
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
	pubTor := mustAddTestTorrent(t, pubCl, built.metaInfo, true)
	layout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, rawFS.LocalPathFlavor())
	if err != nil {
		pubTor.Drop()
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), rawFS, dlDir, dlDir, layout, false, nil)
	ti, err := st.OpenTorrent(context.Background(), &built.info, built.infoHash)
	if err != nil {
		pubTor.Drop()
		_ = st.Close()
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(built.info.Piece(0)).WriteAt(payload, 0); err != nil {
		pubTor.Drop()
		_ = st.Close()
		t.Fatalf("Piece(0).WriteAt: %v", err)
	}
	assertStorageHandlesOpen(t, st, true, false)

	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		pubTor.Drop()
		_ = st.Close()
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

	sess.stopped.Store(true)
	if err := sess.detachPublicUpgradeTorrent(context.Background(), pubCl, pubTor, []string{trURL}); !errors.Is(err, context.Canceled) {
		t.Fatalf("detachPublicUpgradeTorrent(!claimed) err = %v, want context.Canceled", err)
	}
	if got := len(pubCl.Torrents()); got != 1 {
		t.Fatalf("detachPublicUpgradeTorrent(!claimed) dropped torrent early: len=%d, want 1", got)
	}
	if sess.stoppedSent.Load() {
		t.Fatal("detachPublicUpgradeTorrent(!claimed) set stoppedSent=true")
	}

	sess.abortSetupTorrent(context.Background(), pubCl, pubTor, st, []string{trURL})
	if sess.currentPhase() != phaseClosed {
		t.Fatalf("phase after abortSetupTorrent = %s, want closed", sess.currentPhase())
	}
	if got := len(pubCl.Torrents()); got != 0 {
		t.Fatalf("publicClient leaked %d torrents after abortSetupTorrent", got)
	}
	assertStorageModeAndZeroHandles(t, st, storageModeClosed)
	sess.mu.RLock()
	leakedTor, leakedClient, leakedStorage := sess.tor != nil, sess.client != nil, sess.storage != nil
	sess.mu.RUnlock()
	if leakedTor || leakedClient || leakedStorage {
		t.Fatalf("session retained refs after abortSetupTorrent: tor=%v client=%v storage=%v",
			leakedTor, leakedClient, leakedStorage)
	}
	if !sess.stoppedSent.Load() {
		t.Fatal("expected stoppedSent == true after abortSetupTorrent")
	}

	pubTor2 := mustAddTestTorrent(t, pubCl, built.metaInfo, true)
	if err := sess.detachPublicUpgradeTorrent(context.Background(), pubCl, pubTor2, []string{trURL}); !errors.Is(err, context.Canceled) {
		t.Fatalf("detachPublicUpgradeTorrent(s.tor==nil) err = %v, want context.Canceled", err)
	}
	sess.abortSetupTorrent(context.Background(), pubCl, pubTor2, nil, []string{trURL})
	if got := len(pubCl.Torrents()); got != 0 {
		t.Fatalf("publicClient leaked %d torrents after second abortSetupTorrent", got)
	}
	rawPubID := pubCl.PeerID()
	if got := countStoppedRecords(tr.Records(), string(rawPubID[:])); got != 1 {
		t.Fatalf("publicClient event=stopped = %d, want 1", got)
	}
}

func runCancelExpiredCtxInMetadataCallbackTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	payload := makeDeterministicPayload(32*1024, 0x3c)
	built := buildTestTorrent(t, rawFS, seedDir, "expired-meta.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(rawFS, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	metaEntered := make(chan struct{})
	releaseMeta := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseMeta) }) }
	defer release()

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
		t.Fatal("expected non-nil storage during OnMetadataResolved")
	}
	ti, err := st.OpenTorrent(context.Background(), &built.info, built.infoHash)
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(built.info.Piece(0)).WriteAt(payload[:16*1024], 0); err != nil {
		t.Fatalf("Piece(0).WriteAt: %v", err)
	}
	assertStorageHandlesOpen(t, st, true, false)

	expiredCtx, cancelExpired := context.WithCancel(context.Background())
	cancelExpired()
	cancelErrCh := make(chan error, 1)
	if runErr := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		defer release()
		if gErr := n.Go(func(context.Context) error {
			cancelErrCh <- sess.Cancel(expiredCtx)
			return nil
		}); gErr != nil {
			return gErr
		}
		waitCondition(t, 5*time.Second, "shutdown marks stopped and phaseClosed", func() bool {
			return sess.stopped.Load() && sess.currentPhase() == phaseClosed
		})
		return nil
	}); runErr != nil {
		t.Fatalf("conc.RunWait: %v", runErr)
	}
	if err := <-cancelErrCh; err != nil {
		t.Fatalf("Cancel(expiredCtx): %v", err)
	}
	select {
	case <-sess.doneCh:
	default:
		t.Fatal("doneCh not closed after Cancel(expiredCtx)")
	}
	assertStorageModeAndZeroHandles(t, st, storageModeClosed)
	eng.mu.Lock()
	pubCl := eng.publicClient
	eng.mu.Unlock()
	if pubCl != nil && len(pubCl.Torrents()) != 0 {
		t.Fatalf("publicClient leaked %d torrents after Cancel(expiredCtx) in OnMetadataResolved", len(pubCl.Torrents()))
	}

	retrySess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), &phaseInspectingCallbacks{})
	if err != nil {
		t.Fatalf("retry Start after Cancel(expiredCtx): %v", err)
	}
	if err := retrySess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel(retry): %v", err)
	}
}

func runCancelExpiredCtxWhileDownloadingTest(t *testing.T) {
	rawFS := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	payload := makeDeterministicPayload(32*1024, 0x3d)
	built := buildTestTorrent(t, rawFS, seedDir, "expired-dl.bin", []seedFileSpec{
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
	waitCondition(t, 5*time.Second, "session enters phaseDownloading", func() bool {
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

	expiredCtx, cancelExpired := context.WithCancel(context.Background())
	cancelExpired()
	if err := sess.Cancel(expiredCtx); err != nil {
		t.Fatalf("Cancel(expiredCtx): %v", err)
	}
	select {
	case <-sess.doneCh:
	default:
		t.Fatal("doneCh not closed after Cancel(expiredCtx) while downloading")
	}
	assertStorageModeAndZeroHandles(t, st, storageModeClosed)
	eng.mu.Lock()
	pubCl := eng.publicClient
	eng.mu.Unlock()
	if pubCl != nil && len(pubCl.Torrents()) != 0 {
		t.Fatalf("publicClient leaked %d torrents after Cancel(expiredCtx) while downloading", len(pubCl.Torrents()))
	}

	retrySess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), &phaseInspectingCallbacks{})
	if err != nil {
		t.Fatalf("retry Start after Cancel(expiredCtx): %v", err)
	}
	if err := retrySess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel(retry): %v", err)
	}
}
