package bt

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type sanitizePathCase struct {
	name     string
	raw      []string
	wantPath string
}

func TestBT_ScopedStoragePathSanitizationAndTraversalBlocked(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("traversal_and_platform_flavors", runSanitizationFlavorTests)
	t.Run("colliding_sanitized_paths_deduplicated_and_confined_in_scoped_fs", runCollidingPathsConfinedTest)
	t.Run("cross_file_boundary_piece_never_creates_unselected_file_and_seeding_is_readonly", runCrossFileBoundaryAndSeedingTest)
	t.Run("boundary_cache_span_sizing_eviction_and_hard_cap", runBoundaryCacheSpanAndEvictionTest)
	t.Run("symlink_escape_rejected_by_scoped_root_fs", runSymlinkEscapeBlockedTest)
}

func runSanitizationFlavorTests(t *testing.T) {
	posixCases := []sanitizePathCase{
		{name: "dotdot_escape_blocked", raw: []string{"../../evil"}, wantPath: "evil"},
		{name: "embedded_dotdot_stripped", raw: []string{"a/b/../c"}, wantPath: "a/b/c"},
		{name: "multi_component_dotdot_stripped", raw: []string{"..", "..", "etc", "passwd"}, wantPath: "etc/passwd"},
		{name: "all_dotdot_falls_back_to_safe_default", raw: []string{"..", ".", ".."}, wantPath: pathalg.DefaultSanitizedFileName},
		{name: "posix_preserves_valid_chars_and_dos_names", raw: []string{"Season:1?", "CON", "ep*1\"<ok>|a\\b.mkv"}, wantPath: "Season:1?/CON/ep*1\"<ok>|a\\b.mkv"},
		{name: "nul_and_control_bytes_stripped", raw: []string{"dir\x00name", "file\x07\x1f.bin"}, wantPath: "dirname/file.bin"},
	}
	runSanitizeCases(t, "posix", pathalg.LocalPathFlavorPOSIX, posixCases)

	winCases := []sanitizePathCase{
		{name: "windows_backslash_traversal_blocked", raw: []string{`..\..\evil`}, wantPath: "evil"},
		{name: "windows_mixed_traversal_blocked", raw: []string{`a/b\..\c`}, wantPath: "a/b/c"},
		{name: "windows_reserved_device_names_prefixed", raw: []string{"CON", "NUL.txt"}, wantPath: "_CON/_NUL.txt"},
		{name: "windows_com_lpt_superscript_and_illegal_chars", raw: []string{"COM1", "LPT¹.log", "ep:1?name*.mkv"}, wantPath: "_COM1/_LPT¹.log/ep_1_name_.mkv"},
		{name: "windows_trailing_dots_and_spaces_trimmed", raw: []string{"dir. ", "report.txt.. "}, wantPath: "dir/report.txt"},
	}
	runSanitizeCases(t, "windows", pathalg.LocalPathFlavorWindows, winCases)

	longName := strings.Repeat("a", 300) + ".iso"
	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		dest, err := SanitizeTorrentFileDest([]string{longName}, DefaultPartSuffix, flavor)
		if err != nil {
			t.Fatalf("SanitizeTorrentFileDest(long, %s): %v", flavor, err)
		}
		partDest, err := dest.WithSuffix(DefaultPartSuffix)
		if err != nil {
			t.Fatalf("WithSuffix(.part) failed for long name (%s): %v", flavor, err)
		}
		if len(partDest.Base()) > pathalg.MaxComponentBytes {
			t.Fatalf("part base exceeds max bytes: %d", len(partDest.Base()))
		}
	}
}

func runSanitizeCases(t *testing.T, prefix string, flavor pathalg.LocalPathFlavor, cases []sanitizePathCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(prefix+"/"+tc.name, func(t *testing.T) {
			dest, err := SanitizeTorrentFileDest(tc.raw, DefaultPartSuffix, flavor)
			if err != nil {
				t.Fatalf("SanitizeTorrentFileDest(%v): %v", tc.raw, err)
			}
			if !dest.IsValid() || dest.Flavor() != flavor {
				t.Fatalf("invalid dest: %+v", dest)
			}
			if dest.SlashPath() != tc.wantPath {
				t.Fatalf("got %q, want %q", dest.SlashPath(), tc.wantPath)
			}
			for _, seg := range dest.Segments() {
				if seg == "." || seg == ".." || seg == "" {
					t.Fatalf("forbidden segment %q in %q", seg, dest.SlashPath())
				}
			}
			if _, err := dest.WithSuffix(DefaultPartSuffix); err != nil {
				t.Fatalf("WithSuffix(.part) failed for %q: %v", dest.SlashPath(), err)
			}
		})
	}
}

func runCollidingPathsConfinedTest(t *testing.T) {
	fs := osfs.NewScopedFS()
	rootRaw := t.TempDir()
	rootDir := mustTestDir(t, rootRaw)
	outsideFile := filepath.Join(filepath.Dir(rootRaw), "evil-outside-target")

	info := &metainfo.Info{
		Name:        "../../escape-root",
		PieceLength: 16384,
		Files: []metainfo.FileInfo{
			{Path: []string{"..", "..", "evil.bin"}, Length: 8192},
			{Path: []string{"evil.bin"}, Length: 8192},
		},
		Pieces: make([]byte, 20),
	}
	layout, err := buildTorrentLayout(info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	if len(layout.taskFiles) != 2 {
		t.Fatalf("got %d files, want 2", len(layout.taskFiles))
	}
	if layout.taskFiles[0].RelPath.Equal(layout.taskFiles[1].RelPath) {
		t.Fatalf("colliding torrent paths were not deduplicated: %s", layout.taskFiles[0].RelPath.SlashPath())
	}

	st := newScopedTorrentStorage(context.Background(), fs, rootDir, rootDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(info.Piece(0)).WriteAt(makeDeterministicPayload(16384, 0x5A), 0); err != nil {
		t.Fatalf("WriteAt: %v", err)
	}
	if err := st.SyncAndReleaseForFinalize(); err != nil {
		t.Fatalf("SyncAndReleaseForFinalize: %v", err)
	}

	for _, tf := range layout.taskFiles {
		partDest, err := tf.RelPath.WithSuffix(DefaultPartSuffix)
		if err != nil {
			t.Fatalf("WithSuffix: %v", err)
		}
		exists, err := fileExistsAt(fs, rootDir, partDest)
		if err != nil || !exists {
			t.Fatalf("expected confined part file %s inside rootDir, exists=%v err=%v", partDest.SlashPath(), exists, err)
		}
	}
	if _, err := os.Stat(outsideFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected file created outside rootDir: %v", err)
	}
}

func runCrossFileBoundaryAndSeedingTest(t *testing.T) {
	fs := osfs.NewScopedFS()
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	file1Data := makeDeterministicPayload(20000, 0x11)
	file2Data := makeDeterministicPayload(20000, 0x22)
	const pieceLen = 16384

	info := &metainfo.Info{
		Name:        "bundle",
		PieceLength: pieceLen,
		Files: []metainfo.FileInfo{
			{Path: []string{"selected", "one.bin"}, Length: int64(len(file1Data))},
			{Path: []string{"unselected", "two.bin"}, Length: int64(len(file2Data))},
		},
		Pieces: make([]byte, 3*20),
	}
	sel, err := option.ParseFileSelection("0")
	if err != nil {
		t.Fatalf("ParseFileSelection: %v", err)
	}
	opts := defaultTestEffectiveOptions()
	opts.SelectFile = algebraic.Some(sel)

	layout, err := buildTorrentLayout(info, opts, nil, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	if !layout.files[0].selected || layout.files[1].selected {
		t.Fatalf("unexpected selection flags: file0=%v file1=%v", layout.files[0].selected, layout.files[1].selected)
	}

	st := newScopedTorrentStorage(context.Background(), fs, workDir, targetDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}

	allBytes := append(append([]byte(nil), file1Data...), file2Data...)
	writeAndRoundtripPieces(t, ti, info, allBytes, pieceLen, 2)
	assertUnselectedFileNeverCreated(t, fs, workDir, targetDir, layout.files[1].relPath)
	commitSelectedFileAndVerifySeeding(t, fs, st, ti, info, workDir, targetDir, layout, file1Data[:pieceLen])
}

func writeAndRoundtripPieces(t *testing.T, ti storage.TorrentImpl, info *metainfo.Info, allBytes []byte, pieceLen int64, count int) {
	t.Helper()
	for pi := range count {
		piece := ti.Piece(info.Piece(pi))
		start := int64(pi) * pieceLen
		end := min(start+pieceLen, int64(len(allBytes)))
		if _, err := piece.WriteAt(allBytes[start:end], 0); err != nil {
			t.Fatalf("piece %d WriteAt: %v", pi, err)
		}
		got := make([]byte, end-start)
		if _, err := piece.ReadAt(got, 0); err != nil {
			t.Fatalf("piece %d ReadAt: %v", pi, err)
		}
		if !bytes.Equal(got, allBytes[start:end]) {
			t.Fatalf("piece %d roundtrip mismatch", pi)
		}
		if err := piece.MarkComplete(); err != nil {
			t.Fatalf("piece %d MarkComplete: %v", pi, err)
		}
	}
}

func commitSelectedFileAndVerifySeeding(
	t *testing.T,
	fs ports.ScopedRootFS,
	st *scopedTorrentStorage,
	ti storage.TorrentImpl,
	info *metainfo.Info,
	workDir, targetDir pathalg.LocalDir,
	layout *torrentLayout,
	wantPiece0 []byte,
) {
	t.Helper()
	if err := st.SyncAndReleaseForFinalize(); err != nil {
		t.Fatalf("SyncAndReleaseForFinalize: %v", err)
	}
	if err := fs.EnsureRoot(targetDir, defaultDirPerm); err != nil {
		t.Fatalf("EnsureRoot(targetDir): %v", err)
	}
	parentDest, err := pathalg.LocalRootedDestFromComponentsFor(fs.LocalPathFlavor(), layout.files[0].relPath.DirSegments()...)
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor: %v", err)
	}
	if err := fs.WithRoot(targetDir, func(root ports.RootHandle) error {
		return root.MkdirAll(parentDest, defaultDirPerm)
	}); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	renamedDest, err := pathalg.LocalRootedDestFromComponentsFor(fs.LocalPathFlavor(), "bundle", "selected", "one (1).bin")
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor(renamed): %v", err)
	}
	if err := fs.RenameAcrossDirs(workDir, layout.files[0].partDest, targetDir, renamedDest); err != nil {
		t.Fatalf("RenameAcrossDirs: %v", err)
	}
	if err := st.ApplyFinalizedAndEnterSeeding([]task.TaskFile{
		{Index: -1, RelPath: renamedDest, Length: layout.files[0].length, Selected: true},
	}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("ApplyFinalizedAndEnterSeeding(Index=-1) err = %v, want ports.ErrInvalidArgument", err)
	}
	finalFiles := []task.TaskFile{
		{Index: 0, RelPath: renamedDest, Length: layout.files[0].length, Selected: true},
		{Index: 1, RelPath: layout.files[1].relPath, Length: layout.files[1].length, Selected: false},
	}
	if err := st.ApplyFinalizedAndEnterSeeding(finalFiles); err != nil {
		t.Fatalf("ApplyFinalizedAndEnterSeeding: %v", err)
	}

	p0 := ti.Piece(info.Piece(0))
	buf := make([]byte, len(wantPiece0))
	if _, err := p0.ReadAt(buf, 0); err != nil {
		t.Fatalf("seeding ReadAt(piece 0): %v", err)
	}
	if !bytes.Equal(buf, wantPiece0) {
		t.Fatal("seeding ReadAt returned corrupted bytes")
	}
	if _, err := p0.WriteAt([]byte("x"), 0); !errors.Is(err, ports.ErrReadOnly) {
		t.Fatalf("seeding WriteAt err = %v, want ports.ErrReadOnly", err)
	}
	if _, err := ti.Piece(info.Piece(2)).ReadAt(make([]byte, 16), 0); !errors.Is(err, io.EOF) {
		t.Fatalf("unselected piece #2 ReadAt err = %v, want io.EOF", err)
	}
}

func runSymlinkEscapeBlockedTest(t *testing.T) {
	fs := osfs.NewScopedFS()
	rootRaw := t.TempDir()
	outsideDir := t.TempDir()
	if err := os.Symlink(outsideDir, filepath.Join(rootRaw, "escape")); err != nil {
		t.Skipf("symlink unavailable on host: %v", err)
	}
	rootDir := mustTestDir(t, rootRaw)
	info := &metainfo.Info{
		Name:        "escape",
		PieceLength: 16384,
		Files: []metainfo.FileInfo{
			{Path: []string{"pwn.bin"}, Length: 16384},
		},
		Pieces: make([]byte, 20),
	}
	layout, err := buildTorrentLayout(info, defaultTestEffectiveOptions(), nil, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), fs, rootDir, rootDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}
	if _, err := ti.Piece(info.Piece(0)).WriteAt(make([]byte, 16), 0); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("WriteAt across symlinked dir err = %v, want ports.ErrPathEscape", err)
	}
}

func runBoundaryCacheSpanAndEvictionTest(t *testing.T) {
	fs := osfs.NewScopedFS()
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	const pieceLen = 16384
	const tailLen = 128
	info := &metainfo.Info{
		Name:        "spans",
		PieceLength: pieceLen,
		Files: []metainfo.FileInfo{
			{Path: []string{"sel1.bin"}, Length: pieceLen - tailLen},
			{Path: []string{"unsel1.bin"}, Length: tailLen},
			{Path: []string{"sel2.bin"}, Length: pieceLen - tailLen},
			{Path: []string{"unsel2.bin"}, Length: tailLen},
			{Path: []string{"sel3.bin"}, Length: pieceLen - tailLen},
			{Path: []string{"unsel3.bin"}, Length: tailLen},
		},
		Pieces: make([]byte, 3*20),
	}
	sel, err := option.ParseFileSelection("0,2,4")
	if err != nil {
		t.Fatalf("ParseFileSelection: %v", err)
	}
	opts := defaultTestEffectiveOptions()
	opts.SelectFile = algebraic.Some(sel)
	layout, err := buildTorrentLayout(info, opts, nil, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}

	st := newScopedTorrentStorage(context.Background(), fs, workDir, targetDir, layout, false, nil)
	defer func() { _ = st.Close() }()
	st.mu.Lock()
	st.maxBoundaryBytes = 2 * tailLen
	st.mu.Unlock()

	ti, err := st.OpenTorrent(context.Background(), info, metainfo.Hash{})
	if err != nil {
		t.Fatalf("OpenTorrent: %v", err)
	}

	p0Data := makeDeterministicPayload(pieceLen, 0x10)
	p1Data := makeDeterministicPayload(pieceLen, 0x20)
	p2Data := makeDeterministicPayload(pieceLen, 0x30)

	p0 := ti.Piece(info.Piece(0))
	if _, err := p0.WriteAt(p0Data, 0); err != nil {
		t.Fatalf("piece 0 WriteAt: %v", err)
	}
	if err := p0.MarkComplete(); err != nil {
		t.Fatalf("piece 0 MarkComplete: %v", err)
	}
	st.mu.RLock()
	usedAfterP0 := st.boundaryBytes
	st.mu.RUnlock()
	if usedAfterP0 != tailLen {
		t.Fatalf("boundaryBytes after piece 0 = %d, want exact unselected span %d", usedAfterP0, tailLen)
	}

	p1 := ti.Piece(info.Piece(1))
	if _, err := p1.WriteAt(p1Data, 0); err != nil {
		t.Fatalf("piece 1 WriteAt: %v", err)
	}

	p2 := ti.Piece(info.Piece(2))
	if _, err := p2.WriteAt(p2Data, 0); err != nil {
		t.Fatalf("piece 2 WriteAt: %v", err)
	}
	if comp := p0.Completion(); comp.Complete {
		t.Fatal("evicted completed boundary piece 0 must have Completion().Complete == false")
	}
	gotP1 := make([]byte, pieceLen)
	if _, err := p1.ReadAt(gotP1, 0); err != nil || !bytes.Equal(gotP1, p1Data) {
		t.Fatalf("incomplete piece 1 should have survived Pass-1 eviction; err=%v", err)
	}

	st.mu.Lock()
	st.maxBoundaryBytes = 64
	st.mu.Unlock()
	if _, err := p0.WriteAt(p0Data, 0); !errors.Is(err, ports.ErrInsufficientSpace) {
		t.Fatalf("WriteAt exceeding hard boundary cap err = %v, want ports.ErrInsufficientSpace", err)
	}
}

func TestBT_SelectedCompletedBytesByFileAndSanitizeErrors(t *testing.T) {
	defer verifyNoLeaks(t)

	if _, err := SanitizeTorrentFileDest([]string{"a.bin"}, DefaultPartSuffix, pathalg.LocalPathFlavorInvalid); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("invalid flavor err = %v, want ports.ErrInvalidArgument", err)
	}
	if _, err := SanitizeTorrentFileDest([]string{"a.bin"}, "", pathalg.LocalPathFlavorPOSIX); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("empty suffix err = %v, want ports.ErrInvalidArgument", err)
	}

	fs := osfs.NewScopedFS()
	workDir := mustTestDir(t, t.TempDir())
	targetDir := mustTestDir(t, t.TempDir())

	const pieceLen = 16384
	info := &metainfo.Info{
		Name:        "multi-progress",
		PieceLength: pieceLen,
		Files: []metainfo.FileInfo{
			{Path: []string{"f1.bin"}, Length: 20000},
			{Path: []string{"f2.bin"}, Length: 12768},
			{Path: []string{".pad", "4096"}, Length: 4096, Attr: "p"},
			{Path: []string{"f4.bin"}, Length: 20000},
			{Path: []string{"empty.bin"}, Length: 0},
		},
		Pieces: make([]byte, 4*20),
	}
	sel, err := option.ParseFileSelection("0,3,4")
	if err != nil {
		t.Fatalf("ParseFileSelection: %v", err)
	}
	opts := defaultTestEffectiveOptions()
	opts.SelectFile = algebraic.Some(sel)
	layout, err := buildTorrentLayout(info, opts, nil, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTorrentLayout: %v", err)
	}
	st := newScopedTorrentStorage(context.Background(), fs, workDir, targetDir, layout, false, nil)
	defer func() { _ = st.Close() }()

	cases := []struct {
		name      string
		complete  []bool
		wantTotal int64
		wantFiles []int64
	}{
		{
			name:      "none_complete",
			complete:  []bool{false, false, false, false},
			wantTotal: 0,
			wantFiles: []int64{0, 0, 0, 0, 0},
		},
		{
			name:      "piece0_only",
			complete:  []bool{true, false, false, false},
			wantTotal: 16384,
			wantFiles: []int64{16384, 0, 0, 0, 0},
		},
		{
			name:      "boundary_piece1_ignores_unselected_file2",
			complete:  []bool{true, true, false, false},
			wantTotal: 20000,
			wantFiles: []int64{20000, 0, 0, 0, 0},
		},
		{
			name:      "piece2_ignores_bep47_padding_file3",
			complete:  []bool{true, true, true, false},
			wantTotal: 32288,
			wantFiles: []int64{20000, 0, 0, 12288, 0},
		},
		{
			name:      "all_pieces_complete",
			complete:  []bool{true, true, true, true},
			wantTotal: 40000,
			wantFiles: []int64{20000, 0, 0, 20000, 0},
		},
		{
			name:      "short_completion_slice",
			complete:  []bool{true},
			wantTotal: 16384,
			wantFiles: []int64{16384, 0, 0, 0, 0},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotTotal, gotFiles := st.SelectedCompletedBytesByFile(tc.complete)
			if gotTotal != tc.wantTotal {
				t.Fatalf("total = %d, want %d", gotTotal, tc.wantTotal)
			}
			if gotLegacy := st.SelectedCompletedBytes(tc.complete); gotLegacy != tc.wantTotal {
				t.Fatalf("SelectedCompletedBytes = %d, want %d", gotLegacy, tc.wantTotal)
			}
			if len(gotFiles) != len(tc.wantFiles) {
				t.Fatalf("len(perFile) = %d, want %d", len(gotFiles), len(tc.wantFiles))
			}
			for i := range tc.wantFiles {
				if gotFiles[i] != tc.wantFiles[i] {
					t.Fatalf("perFile[%d] = %d, want %d (all=%v)", i, gotFiles[i], tc.wantFiles[i], gotFiles)
				}
			}
		})
	}
}

type flavorOverrideFS struct {
	ports.ScopedRootFS
	flavor pathalg.LocalPathFlavor
}

func (f flavorOverrideFS) LocalPathFlavor() pathalg.LocalPathFlavor { return f.flavor }

func TestBT_PartSuffixValidationRejectsUnsafeSuffixes(t *testing.T) {
	defer verifyNoLeaks(t)
	badSuffixes := []string{
		"1.part",
		"n.part",
		"tmp",
		".",
		"." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom),
	}
	baseFS := osfs.NewScopedFS()
	clk := sys.NewRealClock()
	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		fs := flavorOverrideFS{ScopedRootFS: baseFS, flavor: flavor}
		for _, suf := range badSuffixes {
			cfg := DefaultConfig(fs, clk)
			cfg.PartSuffix = suf
			if err := ValidateConfig(cfg); !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, ports.ErrInvalidArgument) {
				t.Fatalf("ValidateConfig(%s, %q) err = %v, want ErrInvalidConfig+ErrInvalidArgument", flavor, suf, err)
			}
			info := &metainfo.Info{Name: "a.bin", Length: 64, PieceLength: 16384, Pieces: make([]byte, 20)}
			if _, err := buildTorrentLayout(info, defaultTestEffectiveOptions(), nil, suf, flavor); !errors.Is(err, ports.ErrInvalidArgument) {
				t.Fatalf("buildTorrentLayout(%s, %q) err = %v, want ErrInvalidArgument", flavor, suf, err)
			}
		}
	}
}
