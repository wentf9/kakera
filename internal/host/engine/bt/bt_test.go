package bt

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/types"
	"golang.org/x/time/rate"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type pathalgDirAlias = pathalg.LocalDir

func TestBT_SingleGIDMagnetAndMultiFileSelectFile(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	file1Data := makeDeterministicPayload(20000, 0xA1)
	file2Data := makeDeterministicPayload(20000, 0xB2)
	built := buildTestTorrent(t, fs, seedDir, "multi-release", []seedFileSpec{
		{relPath: "sub1/file1.bin", data: file1Data},
		{relPath: "sub2/file2.bin", data: file2Data},
	}, 16384, tracker.URL(""), false)

	_, _, cleanupSeeder := newLoopbackSeeder(t, fs, seedDir, built)
	defer cleanupSeeder()

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if eng.Protocol() != task.ProtocolBitTorrent {
		t.Fatalf("Protocol() = %v, want BitTorrent", eng.Protocol())
	}
	if !eng.CanHandle(built.magnetURI) || !eng.CanHandle("MAGNET:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567") {
		t.Fatal("CanHandle must match magnet: URIs case-insensitively")
	}

	sel, err := option.ParseFileSelection("0")
	if err != nil {
		t.Fatalf("ParseFileSelection: %v", err)
	}
	opts := defaultTestEffectiveOptions()
	opts.SelectFile = algebraic.Some(sel)
	opts.SeedRatio = 100.0
	opts.SeedTime = mustSeedTimeDuration(t, 200*time.Millisecond)

	tk := makeTestBTTask(t, targetDir, algebraic.Some(workDir), task.StateResolving, nil, []string{built.magnetURI})
	cb := newRecordingCallbacks(fs, workDir, targetDir, true)

	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start(magnet): %v", err)
	}
	cb.bindSession(sess)

	cb.waitCompleted(t, 1, 20*time.Second)

	meta, ok := cb.lastMeta()
	if !ok {
		t.Fatal("expected OnMetadataResolved to be called on the same GID")
	}
	if len(meta.MetaBlob) == 0 {
		t.Fatal("expected resolved canonical MetaBlob")
	}
	if _, err := task.ParseTorrentMeta(meta.MetaBlob); err != nil {
		t.Fatalf("resolved MetaBlob failed domain ParseTorrentMeta: %v", err)
	}
	if len(meta.Files) != 2 {
		t.Fatalf("resolved file count = %d, want 2", len(meta.Files))
	}
	if !meta.Files[0].Selected || meta.Files[1].Selected {
		t.Fatalf("unexpected file selection: file0=%v file1=%v", meta.Files[0].Selected, meta.Files[1].Selected)
	}

	gotSum, gotSize := readScopedFileSHA256(t, fs, targetDir, meta.Files[0].RelPath)
	if gotSize != int64(len(file1Data)) {
		t.Fatalf("file #1 size = %d, want %d", gotSize, len(file1Data))
	}
	wantSum := built.digests["multi-release/sub1/file1.bin"]
	if gotSum != wantSum {
		t.Fatalf("file #1 SHA-256 mismatch: got %x, want %x", gotSum, wantSum)
	}

	assertUnselectedFileNeverCreated(t, fs, workDir, targetDir, meta.Files[1].RelPath)

	assertMagnetSelectFileSnapshot(t, sess, int64(len(file1Data)))

	cb.waitCompleted(t, 2, 10*time.Second)

	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel after seeding complete: %v", err)
	}
}

func assertUnselectedFileNeverCreated(
	t *testing.T,
	fs ports.ScopedRootFS,
	workDir, targetDir pathalg.LocalDir,
	relPath pathalg.LocalRootedDest,
) {
	t.Helper()
	partDest, err := relPath.WithSuffix(DefaultPartSuffix)
	if err != nil {
		t.Fatalf("WithSuffix: %v", err)
	}
	for _, check := range []struct {
		dir  pathalg.LocalDir
		dest pathalg.LocalRootedDest
	}{
		{workDir, partDest},
		{workDir, relPath},
		{targetDir, partDest},
		{targetDir, relPath},
	} {
		exists, err := fileExistsAt(fs, check.dir, check.dest)
		if err != nil {
			t.Fatalf("fileExistsAt(%s): %v", check.dest.SlashPath(), err)
		}
		if exists {
			t.Fatalf("unselected file must NEVER exist on disk: %s in %s", check.dest.SlashPath(), check.dir.Raw())
		}
	}
}

func assertMagnetSelectFileSnapshot(t *testing.T, sess ports.ProtocolSession, wantCompleted int64) {
	t.Helper()
	snap, metrics := sess.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("Snapshot().Validate(): %v", err)
	}
	if snap.PieceLength != 16384 || snap.NumPieces != 3 {
		t.Fatalf("unexpected piece geometry: pieceLen=%d numPieces=%d", snap.PieceLength, snap.NumPieces)
	}
	if snap.CompletedLength != wantCompleted {
		t.Fatalf("CompletedLength = %d, want %d", snap.CompletedLength, wantCompleted)
	}
	if len(metrics.FileCompletedLengths) != 2 || metrics.FileCompletedLengths[0] != wantCompleted || metrics.FileCompletedLengths[1] != 0 {
		t.Fatalf("FileCompletedLengths = %v, want [%d 0]", metrics.FileCompletedLengths, wantCompleted)
	}
	if len(snap.Bitfield) != 1 || snap.Bitfield[0]&0b1100_0000 != 0b1100_0000 {
		t.Fatalf("expected pieces 0 and 1 set in MSB bitfield, got %08b", snap.Bitfield)
	}
	if snap.Bitfield[0]&0b0010_0000 != 0 {
		t.Fatalf("unselected piece 2 should not be downloaded, got bitfield %08b", snap.Bitfield)
	}
}

func TestBT_SeedingRatioAutoStopAndDirectSeedingFromTargetFiles(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	targetDir := mustTestDir(t, t.TempDir())
	leechDir := mustTestDir(t, t.TempDir())

	payload := makeDeterministicPayload(64*1024, 0xC3)
	built := buildTestTorrent(t, fs, targetDir, "seed-target.bin", []seedFileSpec{
		{relPath: "", data: payload},
	}, 16*1024, tracker.URL(""), false)

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tk := makeTestBTTask(t, targetDir, algebraic.None[pathalgDirAlias](), task.StateSeeding, built.metaBlob, nil)
	dest, err := pathalg.LocalRootedDestFromComponentsFor(fs.LocalPathFlavor(), "seed-target.bin")
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor: %v", err)
	}
	tk.Files = []task.TaskFile{{
		Index:    0,
		RelPath:  dest,
		Length:   int64(len(payload)),
		Selected: true,
	}}
	opts := defaultTestEffectiveOptions()
	opts.SeedRatio = 0.5

	cb := newRecordingCallbacks(fs, targetDir, targetDir, false)
	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start(seeding): %v", err)
	}

	tracker.WaitForRecord(t, 5*time.Second, func(r trackerAnnounceRecord) bool {
		return r.Event == "started"
	})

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
	defer leecher.Close()

	leechLayout, err := buildTorrentLayout(&built.info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout(leecher): %v", err)
	}
	leechStorage := newScopedTorrentStorage(context.Background(), fs, leechDir, leechDir, leechLayout, false, nil)
	defer func() { _ = leechStorage.Close() }()

	leechSpec := torrent.TorrentSpecFromMetaInfo(built.metaInfo)
	leechSpec.Storage = leechStorage
	leechTor, _, err := leecher.AddTorrentSpec(leechSpec)
	if err != nil {
		t.Fatalf("leecher.AddTorrentSpec: %v", err)
	}
	defer leechTor.Drop()
	<-leechTor.GotInfo()
	leechTor.DownloadAll()

	cb.waitCompleted(t, 1, 20*time.Second)

	snap, _ := sess.Snapshot()
	if snap.UploadedLength < int64(len(payload))/2 {
		t.Fatalf("UploadedLength = %d, want >= %d", snap.UploadedLength, len(payload)/2)
	}
	stoppedRec := tracker.WaitForRecord(t, 2*time.Second, func(r trackerAnnounceRecord) bool {
		return r.Event == "stopped" && r.Uploaded > 0
	})
	if stoppedRec.Uploaded < int64(len(payload))/2 {
		t.Fatalf("tracker stopped uploaded = %d, want >= %d", stoppedRec.Uploaded, len(payload)/2)
	}

	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}

	zeroOpts := defaultTestEffectiveOptions()
	zeroOpts.SeedRatio = 0
	zeroOpts.SeedTime = option.SeedTimeUnlimited()
	cbZero := newRecordingCallbacks(fs, targetDir, targetDir, false)
	sessZero, err := eng.Start(context.Background(), tk, zeroOpts, cbZero)
	if err != nil {
		t.Fatalf("Engine.Start(seedRatio=0): %v", err)
	}
	if err := sys.NewRealClock().Sleep(context.Background(), 350*time.Millisecond); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	cbZero.mu.Lock()
	prematureCompleted := cbZero.completedCnt
	cbZero.mu.Unlock()
	if prematureCompleted != 0 {
		t.Fatalf("SeedRatio == 0 + SeedTime == Unlimited must keep seeding (got %d premature OnCompleted calls)", prematureCompleted)
	}
	zeroOpts.SeedTime = mustSeedTimeDuration(t, 0)
	if err := sessZero.UpdateOptions(ports.SessionUpdate{Options: zeroOpts}); err != nil {
		t.Fatalf("UpdateOptions(SeedTime=0): %v", err)
	}
	cbZero.waitCompleted(t, 1, 5*time.Second)
	if err := sessZero.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel(seedRatio=0): %v", err)
	}
}

func TestBT_PeersLiveUpdateOptionsAndFailClosedZeroValues(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	assertFailClosedZeroValuesAndInvalidConfigs(t, fs)

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if eng.CanHandle("") || eng.CanHandle("http://example.com") || eng.CanHandle("magnet:") || eng.CanHandle("magnet:?xt=abc\n") {
		t.Fatal("CanHandle accepted invalid URI")
	}

	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())
	file1 := makeDeterministicPayload(128*1024, 0x41)
	file2 := makeDeterministicPayload(128*1024, 0x42)
	built := buildTestTorrent(t, fs, seedDir, "live-update", []seedFileSpec{
		{relPath: "a.bin", data: file1},
		{relPath: "b.bin", data: file2},
	}, 16*1024, tracker.URL(""), false)

	_, _, cleanupSeeder := newLoopbackSeeder(t, fs, seedDir, built)
	defer cleanupSeeder()

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	opts := defaultTestEffectiveOptions()
	rateLimit, err := option.NewByteRate(32 * 1024)
	if err != nil {
		t.Fatalf("NewByteRate: %v", err)
	}
	opts.MaxDownloadLimit = rateLimit
	opts.SeedRatio = 10.0

	cb := newRecordingCallbacks(fs, dlDir, dlDir, true)
	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start: %v", err)
	}
	cb.bindSession(sess)

	waitForLoopbackPeer(t, sess, 10*time.Second)

	opts.MaxDownloadLimit = option.UnlimitedByteRate()
	opts.SeedTime = mustSeedTimeDuration(t, 100*time.Millisecond)
	if err := sess.UpdateOptions(ports.SessionUpdate{Options: opts}); err != nil {
		t.Fatalf("UpdateOptions: %v", err)
	}

	cb.waitCompleted(t, 2, 20*time.Second)

	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
}

func assertFailClosedZeroValuesAndInvalidConfigs(t *testing.T, fs ports.ScopedRootFS) {
	t.Helper()
	var zeroEng Engine
	if zeroEng.IsValid() {
		t.Fatal("zero Engine must not be valid")
	}
	if _, err := zeroEng.Start(context.Background(), &task.Task{}, defaultTestEffectiveOptions(), &recordingCallbacks{}); !errors.Is(err, ErrInvalidEngine) {
		t.Fatalf("zero Engine.Start err = %v, want ErrInvalidEngine", err)
	}
	var zeroSess Session
	if zeroSess.IsValid() {
		t.Fatal("zero Session must not be valid")
	}
	if err := zeroSess.Pause(context.Background()); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("zero Session.Pause err = %v, want ErrInvalidSession", err)
	}
	if err := zeroSess.Cancel(context.Background()); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("zero Session.Cancel err = %v, want ErrInvalidSession", err)
	}
	if err := zeroSess.UpdateOptions(ports.SessionUpdate{}); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("zero Session.UpdateOptions err = %v, want ErrInvalidSession", err)
	}
	if err := zeroSess.OnFinalized(nil); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("zero Session.OnFinalized err = %v, want ErrInvalidSession", err)
	}

	invalidConfigs := []struct {
		name string
		cfg  Config
	}{
		{name: "nil FS", cfg: Config{Clock: sys.NewRealClock()}},
		{name: "nil Clock", cfg: Config{FS: fs}},
		{name: "ListenPort=-1", cfg: Config{FS: fs, Clock: sys.NewRealClock(), ListenPort: -1}},
		{name: "CRLF UserAgent", cfg: Config{FS: fs, Clock: sys.NewRealClock(), UserAgent: "bad\r\nagent"}},
		{name: "negative TrackerRefreshInterval", cfg: Config{FS: fs, Clock: sys.NewRealClock(), TrackerRefreshInterval: -time.Second}},
		{name: "non-HTTP TrackerSubscribeURL", cfg: Config{FS: fs, Clock: sys.NewRealClock(), TrackerSubscribeURLs: []string{"ftp://bad.example/list.txt"}}},
		{name: "CRLF TrackerSubscribeURL", cfg: Config{FS: fs, Clock: sys.NewRealClock(), TrackerSubscribeURLs: []string{"https://ok.example/list\r\n.txt"}}},
		{name: "port-only TrackerSubscribeURL", cfg: Config{FS: fs, Clock: sys.NewRealClock(), TrackerSubscribeURLs: []string{"http://:8080/list.txt"}}},
	}
	for _, tc := range invalidConfigs {
		if _, err := NewEngine(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("NewEngine(%s) err = %v, want ErrInvalidConfig", tc.name, err)
		}
	}
}

func TestBT_SequentialDownloadPrioritiesAndLiveToggle(t *testing.T) {
	defer verifyNoLeaks(t)

	assertSequentialPriorityPlanner(t)

	fs := osfs.NewScopedFS()
	tracker := newLoopbackTracker(t)
	defer tracker.Close()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	const pieceLen = 16 * 1024
	const numPieces = 10
	payload := makeDeterministicPayload(numPieces*pieceLen, 0x6A)
	built := buildTestTorrent(t, fs, seedDir, "video-preview.mp4", []seedFileSpec{
		{relPath: "", data: payload},
	}, pieceLen, tracker.URL(""), false)

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	opts := defaultTestEffectiveOptions()
	opts.SequentialDownload = true
	opts.SeedTime = mustSeedTimeDuration(t, 50*time.Millisecond)

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	cb := newRecordingCallbacks(fs, dlDir, dlDir, true)

	rawSess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Engine.Start(sequential): %v", err)
	}
	cb.bindSession(rawSess)
	sess, ok := rawSess.(*Session)
	if !ok {
		t.Fatalf("unexpected session concrete type %T", rawSess)
	}

	select {
	case <-cb.metaCh:
	case err := <-cb.errCh:
		t.Fatalf("unexpected OnError: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnMetadataResolved")
	}

	waitForPiecePriority(t, sess, numPieces-1, types.PiecePriorityNow, 5*time.Second)
	assertLivePiecePriority(t, sess, 0, types.PiecePriorityNow)
	assertLivePiecePriority(t, sess, 1, types.PiecePriorityNext)
	assertLivePiecePriority(t, sess, 2, types.PiecePriorityNext)
	assertLivePiecePriority(t, sess, 3, types.PiecePriorityReadahead)
	assertLivePiecePriority(t, sess, 6, types.PiecePriorityReadahead)
	assertLivePiecePriority(t, sess, 7, types.PiecePriorityNormal)
	assertLivePiecePriority(t, sess, 8, types.PiecePriorityNormal)
	assertLivePiecePriority(t, sess, 9, types.PiecePriorityNow)

	optsOff := opts.Clone()
	optsOff.SequentialDownload = false
	if err := sess.UpdateOptions(ports.SessionUpdate{Options: optsOff}); err != nil {
		t.Fatalf("UpdateOptions(sequential=false): %v", err)
	}
	for i := range numPieces {
		assertLivePiecePriority(t, sess, i, types.PiecePriorityNormal)
	}

	if err := sess.UpdateOptions(ports.SessionUpdate{Options: opts}); err != nil {
		t.Fatalf("UpdateOptions(sequential=true): %v", err)
	}
	assertLivePiecePriority(t, sess, 0, types.PiecePriorityNow)
	assertLivePiecePriority(t, sess, 1, types.PiecePriorityNext)
	assertLivePiecePriority(t, sess, 9, types.PiecePriorityNow)

	_, _, cleanupSeeder := newLoopbackSeeder(t, fs, seedDir, built)
	defer cleanupSeeder()

	cb.waitCompleted(t, 1, 20*time.Second)
	meta, ok := cb.lastMeta()
	if !ok || len(meta.Files) != 1 {
		t.Fatalf("expected 1 resolved file, got ok=%v files=%d", ok, len(meta.Files))
	}
	gotSum, gotSize := readScopedFileSHA256(t, fs, dlDir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) {
		t.Fatalf("downloaded size = %d, want %d", gotSize, len(payload))
	}
	if gotSum != built.digests["video-preview.mp4"] {
		t.Fatalf("SHA-256 mismatch: got %x, want %x", gotSum, built.digests["video-preview.mp4"])
	}
	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
}

func assertSequentialPriorityPlanner(t *testing.T) {
	t.Helper()
	layout := &torrentLayout{
		pieceLength: 100,
		numPieces:   10,
		totalLength: 1000,
		files: []layoutFile{
			{index: 0, offset: 0, length: 1000, selected: true},
		},
	}
	mask := make([]bool, 10)
	for i := range mask {
		mask[i] = true
	}
	complete := make([]bool, 10)
	selFiles := []bool{true}

	got := computePiecePriorities(layout, mask, selFiles, nil, complete, true)
	wantInitial := []types.PiecePriority{
		types.PiecePriorityNow,
		types.PiecePriorityNext,
		types.PiecePriorityNext,
		types.PiecePriorityReadahead,
		types.PiecePriorityReadahead,
		types.PiecePriorityReadahead,
		types.PiecePriorityReadahead,
		types.PiecePriorityNormal,
		types.PiecePriorityNormal,
		types.PiecePriorityNow,
	}
	for i, w := range wantInitial {
		if got[i] != w {
			t.Fatalf("initial piece %d priority = %v, want %v (all=%v)", i, got[i], w, got)
		}
	}

	complete[0], complete[1] = true, true
	gotAdv := computePiecePriorities(layout, mask, selFiles, nil, complete, true)
	if gotAdv[2] != types.PiecePriorityNow ||
		gotAdv[3] != types.PiecePriorityNext ||
		gotAdv[4] != types.PiecePriorityNext ||
		gotAdv[5] != types.PiecePriorityReadahead ||
		gotAdv[8] != types.PiecePriorityReadahead ||
		gotAdv[9] != types.PiecePriorityNow {
		t.Fatalf("advanced sequential window mismatch: %v", gotAdv)
	}

	multiLayout := &torrentLayout{
		pieceLength: 100,
		numPieces:   12,
		totalLength: 1200,
		files: []layoutFile{
			{index: 0, offset: 0, length: 400, selected: false},
			{index: 1, offset: 400, length: 800, selected: true},
		},
	}
	multiMask := []bool{false, false, false, false, true, true, true, true, true, true, true, true}
	multiGot := computePiecePriorities(multiLayout, multiMask, []bool{false, true}, nil, make([]bool, 12), true)
	for i := range 4 {
		if multiGot[i] != types.PiecePriorityNone {
			t.Fatalf("unselected piece %d priority = %v, want None", i, multiGot[i])
		}
	}
	if multiGot[4] != types.PiecePriorityNow || multiGot[11] != types.PiecePriorityNow {
		t.Fatalf("selected file boundary priorities = (first=%v, last=%v), want (Now, Now)", multiGot[4], multiGot[11])
	}
}

func waitForPiecePriority(t *testing.T, sess *Session, pieceIdx int, want types.PiecePriority, timeout time.Duration) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		sess.mu.RLock()
		tor := sess.tor
		sess.mu.RUnlock()
		if tor != nil && tor.Info() != nil && tor.Piece(pieceIdx).State().Priority == want {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("timed out waiting for piece %d priority %v", pieceIdx, want)
		default:
			if err := sys.NewRealClock().Sleep(context.Background(), 15*time.Millisecond); err != nil {
				t.Fatalf("sleep: %v", err)
			}
		}
	}
}

func assertLivePiecePriority(t *testing.T, sess *Session, pieceIdx int, want types.PiecePriority) {
	t.Helper()
	sess.mu.RLock()
	tor := sess.tor
	sess.mu.RUnlock()
	if tor == nil || tor.Info() == nil {
		t.Fatal("expected initialized torrent")
	}
	if got := tor.Piece(pieceIdx).State().Priority; got != want {
		t.Fatalf("live piece %d priority = %v, want %v", pieceIdx, got, want)
	}
}

func waitForLoopbackPeer(t *testing.T, sess ports.ProtocolSession, timeout time.Duration) {
	t.Helper()
	peerDeadline := time.NewTimer(timeout)
	defer peerDeadline.Stop()
	for {
		for _, p := range sess.Peers() {
			if p.IP != "127.0.0.1" || p.Port <= 0 || p.PeerID == "" {
				continue
			}
			raw, err := decodePercentEncodedPeerID(p.PeerID)
			if err != nil {
				t.Fatalf("PeerID %q is not valid RFC 3986 percent-encoded peer ID: %v", p.PeerID, err)
			}
			if len(raw) != 20 {
				t.Fatalf("decoded PeerID len = %d, want 20 (encoded=%q)", len(raw), p.PeerID)
			}
			if !strings.HasPrefix(string(raw), "-SD0100-") || !strings.HasPrefix(p.PeerID, "-SD0100-") {
				t.Fatalf("PeerID %q (raw=%q) does not preserve seeder prefix -SD0100-", p.PeerID, raw)
			}
			return
		}
		select {
		case <-peerDeadline.C:
			t.Fatal("timed out waiting for Peers() to report connected loopback peer")
		default:
			if err := sys.NewRealClock().Sleep(context.Background(), 20*time.Millisecond); err != nil {
				t.Fatalf("sleep: %v", err)
			}
		}
	}
}

func decodePercentEncodedPeerID(encoded string) ([]byte, error) {
	out := make([]byte, 0, 20)
	for i := 0; i < len(encoded); {
		b := encoded[i]
		if b == '%' {
			if i+2 >= len(encoded) {
				return nil, fmt.Errorf("truncated percent escape at offset %d", i)
			}
			hi, okHi := decodeUpperHexNibble(encoded[i+1])
			lo, okLo := decodeUpperHexNibble(encoded[i+2])
			if !okHi || !okLo {
				return nil, fmt.Errorf("invalid uppercase hex escape %q at offset %d", encoded[i:i+3], i)
			}
			out = append(out, (hi<<4)|lo)
			i += 3
			continue
		}
		if !isUnreservedPeerIDByte(b) {
			return nil, fmt.Errorf("unexpected unescaped byte 0x%02X at offset %d", b, i)
		}
		out = append(out, b)
		i++
	}
	return out, nil
}

func decodeUpperHexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

func TestBT_PercentEncodePeerID(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  [20]byte
		want string
	}{
		{
			name: "all_unreserved_ascii_verbatim",
			raw:  [20]byte{'-', 'K', 'K', '0', '1', '0', '0', '-', 'a', 'z', 'A', 'Z', '0', '9', '-', '.', '_', '~', 'x', 'Y'},
			want: "-KK0100-azAZ09-._~xY",
		},
		{
			name: "client_prefix_with_binary_and_percent_tail",
			raw: [20]byte{
				'-', 'q', 'B', '4', '5', '2', '0', '-',
				0x00, 0x0A, 0x1F, ' ', '%', '+', '/', 0x7F, 0x80, 0xAB, 0xEF, 0xFF,
			},
			want: "-qB4520-%00%0A%1F%20%25%2B%2F%7F%80%AB%EF%FF",
		},
		{
			name: "all_non_unreserved_punctuation_and_percent",
			raw: [20]byte{
				'%', ' ', '!', '"', '#', '$', '&', '\'', '(', ')',
				'*', '+', ',', '/', ':', ';', '<', '=', '>', '?',
			},
			want: "%25%20%21%22%23%24%26%27%28%29%2A%2B%2C%2F%3A%3B%3C%3D%3E%3F",
		},
		{
			name: "all_binary_bytes",
			raw: [20]byte{
				0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09,
				0xF6, 0xF7, 0xF8, 0xF9, 0xFA, 0xFB, 0xFC, 0xFD, 0xFE, 0xFF,
			},
			want: "%00%01%02%03%04%05%06%07%08%09%F6%F7%F8%F9%FA%FB%FC%FD%FE%FF",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := percentEncodePeerID(tc.raw)
			if got != tc.want {
				t.Fatalf("percentEncodePeerID() = %q, want %q", got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("encoded peer ID is not valid UTF-8: %q", got)
			}
			for i := range len(got) {
				if got[i] < 0x21 || got[i] > 0x7E {
					t.Fatalf("encoded peer ID byte %d = 0x%02X outside printable ASCII", i, got[i])
				}
			}
			decoded, err := decodePercentEncodedPeerID(got)
			if err != nil {
				t.Fatalf("decodePercentEncodedPeerID(%q): %v", got, err)
			}
			if !bytes.Equal(decoded, tc.raw[:]) {
				t.Fatalf("roundtrip mismatch: got %x, want %x", decoded, tc.raw[:])
			}
		})
	}
}

func TestBT_UpdateOptionsRejectsInvalidSelectFileAtomically(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	seedDir := mustTestDir(t, t.TempDir())
	dlDir := mustTestDir(t, t.TempDir())

	built := buildTestTorrent(t, fs, seedDir, "atomic-select", []seedFileSpec{
		{relPath: "first.bin", data: makeDeterministicPayload(20*1024, 0x11)},
		{relPath: "second.bin", data: makeDeterministicPayload(20*1024, 0x22)},
	}, 16*1024, "", false)

	eng, err := NewEngine(newLoopbackEngineConfig(fs, nil))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	sel1, err := option.ParseFileSelection("0")
	if err != nil {
		t.Fatalf("ParseFileSelection(0): %v", err)
	}
	dlInit, err := option.NewByteRate(64 << 10)
	if err != nil {
		t.Fatalf("NewByteRate(dl): %v", err)
	}
	ulInit, err := option.NewByteRate(32 << 10)
	if err != nil {
		t.Fatalf("NewByteRate(ul): %v", err)
	}
	initOpts := defaultTestEffectiveOptions()
	initOpts.SelectFile = algebraic.Some(sel1)
	initOpts.MaxDownloadLimit = dlInit
	initOpts.MaxUploadLimit = ulInit
	initOpts.SequentialDownload = false

	tk := makeTestBTTask(t, dlDir, algebraic.None[pathalgDirAlias](), task.StateResolving, built.metaBlob, nil)
	cb := newRecordingCallbacks(fs, dlDir, dlDir, false)
	rawSess, err := eng.Start(context.Background(), tk, initOpts, cb)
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

	selBad, err := option.ParseFileSelection("99")
	if err != nil {
		t.Fatalf("ParseFileSelection(99): %v", err)
	}
	dlBad, _ := option.NewByteRate(128 << 10)
	ulBad, _ := option.NewByteRate(128 << 10)
	badOpts := initOpts.Clone()
	badOpts.SelectFile = algebraic.Some(selBad)
	badOpts.MaxDownloadLimit = dlBad
	badOpts.MaxUploadLimit = ulBad
	badOpts.SequentialDownload = true

	err = sess.UpdateOptions(ports.SessionUpdate{Options: badOpts})
	if !errors.Is(err, ErrEmptySelection) || !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("UpdateOptions(bad select-file) err = %v, want ErrEmptySelection + ErrInvalidArgument", err)
	}

	gotOpts := sess.currentOptions()
	if gotOpts.MaxDownloadLimit.BytesPerSec() != 64<<10 || gotOpts.MaxUploadLimit.BytesPerSec() != 32<<10 || gotOpts.SequentialDownload {
		t.Fatalf("rejected UpdateOptions mutated s.opts: dl=%d ul=%d seq=%v",
			gotOpts.MaxDownloadLimit.BytesPerSec(), gotOpts.MaxUploadLimit.BytesPerSec(), gotOpts.SequentialDownload)
	}
	sess.dlLimiter.mu.Lock()
	gotDLLimit := sess.dlLimiter.limitBytesPerSec
	sess.dlLimiter.mu.Unlock()
	if gotDLLimit != 64<<10 {
		t.Fatalf("rejected UpdateOptions mutated dlLimiter: got %d, want %d", gotDLLimit, 64<<10)
	}
	if gotULLimit := sess.ulLimiter.Limit(); gotULLimit != rate.Limit(32<<10) {
		t.Fatalf("rejected UpdateOptions mutated ulLimiter: got %v, want %v", gotULLimit, rate.Limit(32<<10))
	}
	sess.mu.RLock()
	selFiles := append([]bool(nil), sess.selectedFiles...)
	sess.mu.RUnlock()
	if len(selFiles) != 2 || !selFiles[0] || selFiles[1] {
		t.Fatalf("rejected UpdateOptions mutated selectedFiles: %v, want [true false]", selFiles)
	}

	sel2, err := option.ParseFileSelection("1")
	if err != nil {
		t.Fatalf("ParseFileSelection(1): %v", err)
	}
	goodOpts := initOpts.Clone()
	goodOpts.SelectFile = algebraic.Some(sel2)
	goodOpts.MaxUploadLimit = ulBad
	if err := sess.UpdateOptions(ports.SessionUpdate{Options: goodOpts}); err != nil {
		t.Fatalf("UpdateOptions(valid): %v", err)
	}
	if gotULLimit := sess.ulLimiter.Limit(); gotULLimit != rate.Limit(128<<10) {
		t.Fatalf("valid UpdateOptions ulLimiter = %v, want %v", gotULLimit, rate.Limit(128<<10))
	}
	sess.mu.RLock()
	selFilesAfter := append([]bool(nil), sess.selectedFiles...)
	sess.mu.RUnlock()
	if len(selFilesAfter) != 2 || selFilesAfter[0] || !selFilesAfter[1] {
		t.Fatalf("valid UpdateOptions selectedFiles = %v, want [false true]", selFilesAfter)
	}
}

func TestBT_GeneratePeerID_PrintableASCIIAndPositiveKey(t *testing.T) {
	t.Parallel()

	seen := make(map[string]struct{}, 16)
	for range 16 {
		id := generatePeerID(DefaultPeerIDPrefix)
		if len(id) != maxPeerIDPrefixBytes {
			t.Fatalf("len(generatePeerID) = %d, want %d", len(id), maxPeerIDPrefixBytes)
		}
		if !strings.HasPrefix(id, DefaultPeerIDPrefix) {
			t.Fatalf("generatePeerID = %q, want prefix %q", id, DefaultPeerIDPrefix)
		}
		for i := len(DefaultPeerIDPrefix); i < len(id); i++ {
			if !strings.ContainsRune(peerIDAlphabet, rune(id[i])) {
				t.Fatalf("suffix byte %d (%q) not in printable alphanumeric alphabet", i, id[i])
			}
		}
		if key := int32(binary.BigEndian.Uint32([]byte(id[16:20]))); key < 0 {
			t.Fatalf("derived announce key = %d, want non-negative", key)
		}
		seen[id] = struct{}{}
	}
	if len(seen) < 2 {
		t.Fatalf("expected distinct random suffixes across calls, got %d unique IDs", len(seen))
	}
	exact := strings.Repeat("K", maxPeerIDPrefixBytes)
	if got := generatePeerID(exact); got != exact {
		t.Fatalf("generatePeerID(exact 20) = %q, want %q", got, exact)
	}
}

func TestBT_PortForwardingConfigPublicVsPrivate(t *testing.T) {
	defer verifyNoLeaks(t)

	fs := osfs.NewScopedFS()
	cfg := DefaultConfig(fs, sys.NewRealClock())
	if cfg.NoDefaultPortForwarding {
		t.Fatal("DefaultConfig must enable public port forwarding by default")
	}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	eng.mu.Lock()
	pubCC, pubSnap, pubCompat := eng.buildPublicClientConfig(newPeerTracker(), 26881)
	privCC, privSnap, privCompat := eng.buildPrivateClientConfig(newPeerTracker(), 0)
	eng.mu.Unlock()
	defer pubCompat.Close()
	defer privCompat.Close()

	if pubCC.NoDefaultPortForwarding || pubSnap.noDefaultPortForwarding {
		t.Fatalf("public client should enable UPnP by default: cc=%v snap=%v", pubCC.NoDefaultPortForwarding, pubSnap.noDefaultPortForwarding)
	}
	if pubCC.UpnpID != DefaultUserAgent {
		t.Fatalf("public client UpnpID = %q, want %q", pubCC.UpnpID, DefaultUserAgent)
	}
	if !strings.HasPrefix(pubCC.PeerID, DefaultPeerIDPrefix) || len(pubCC.PeerID) != maxPeerIDPrefixBytes {
		t.Fatalf("public client PeerID = %q, want 20-byte %q prefix", pubCC.PeerID, DefaultPeerIDPrefix)
	}
	if !privCC.NoDefaultPortForwarding || !privSnap.noDefaultPortForwarding || privCC.UpnpID != "" {
		t.Fatalf("private client must always disable UPnP: cc=%v snap=%v upnpID=%q", privCC.NoDefaultPortForwarding, privSnap.noDefaultPortForwarding, privCC.UpnpID)
	}
	if !strings.HasPrefix(privCC.PeerID, DefaultPeerIDPrefix) || len(privCC.PeerID) != maxPeerIDPrefixBytes {
		t.Fatalf("private client PeerID = %q, want 20-byte %q prefix", privCC.PeerID, DefaultPeerIDPrefix)
	}
}
