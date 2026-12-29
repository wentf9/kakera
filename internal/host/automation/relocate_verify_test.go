package automation_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/automation"
)

type realRelocateFS struct {
	*osfs.ScopedFS
}

func newRealRelocateFS() *realRelocateFS {
	return &realRelocateFS{ScopedFS: osfs.NewScopedFS()}
}

func (a *realRelocateFS) OpenReadOnlyFS(dir pathalg.LocalDir) (fs.FS, io.Closer, error) {
	return osfs.OpenReadOnlyFS(dir)
}

type testTorrentFileSpec struct {
	Path    []string
	Data    []byte
	Padding bool
}

func buildTestTorrentMeta(t *testing.T, name string, pieceLen int64, files []testTorrentFileSpec) ([]byte, task.TorrentMeta) {
	t.Helper()
	var stream bytes.Buffer
	for _, f := range files {
		if f.Padding {
			stream.Write(make([]byte, len(f.Data)))
		} else {
			stream.Write(f.Data)
		}
	}
	raw := stream.Bytes()
	var pieces bytes.Buffer
	for off := int64(0); off < int64(len(raw)); off += pieceLen {
		end := min(off+pieceLen, int64(len(raw)))
		sum := sha1.Sum(raw[off:end])
		pieces.Write(sum[:])
	}

	var info bytes.Buffer
	info.WriteByte('d')
	if len(files) == 1 && !files[0].Padding && len(files[0].Path) == 1 {
		fmt.Fprintf(&info, "6:lengthi%de", len(files[0].Data))
	} else {
		info.WriteString("5:filesl")
		for _, f := range files {
			info.WriteByte('d')
			if f.Padding {
				info.WriteString("4:attr1:p")
			}
			fmt.Fprintf(&info, "6:lengthi%de", len(f.Data))
			info.WriteString("4:pathl")
			for _, seg := range f.Path {
				fmt.Fprintf(&info, "%d:%s", len(seg), seg)
			}
			info.WriteString("ee")
		}
		info.WriteByte('e')
	}
	fmt.Fprintf(&info, "4:name%d:%s", len(name), name)
	fmt.Fprintf(&info, "12:piece lengthi%de", pieceLen)
	fmt.Fprintf(&info, "6:pieces%d:", pieces.Len())
	info.Write(pieces.Bytes())
	info.WriteByte('e')

	var root bytes.Buffer
	root.WriteString("d4:info")
	root.Write(info.Bytes())
	root.WriteByte('e')

	meta, err := task.ParseTorrentMeta(root.Bytes())
	if err != nil {
		t.Fatalf("ParseTorrentMeta failed: %v", err)
	}
	return root.Bytes(), meta
}

func mustRelocateLocalDir(t *testing.T, raw string) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalDirFor(%q): %v", raw, err)
	}
	return d
}

func mustRelocateRootedDest(t *testing.T, raw string) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", raw, err)
	}
	return d
}

func mustWriteFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", path, err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", path, err)
	}
}

func makePatternBytes(size int, seed byte) []byte {
	out := make([]byte, size)
	for i := range out {
		out[i] = byte((i*31 + int(seed)*17 + 13) & 0xff)
	}
	return out
}

func makeBTTaskFromSpecs(t *testing.T, id int64, srcDir, name string, pieceLen int64, specs []testTorrentFileSpec, selectedMask []bool) *task.Task {
	t.Helper()
	blob, meta := buildTestTorrentMeta(t, name, pieceLen, specs)
	files := make([]task.TaskFile, len(meta.Files))
	for i, fm := range meta.Files {
		rel := strings.Join(fm.Path, "/")
		files[i] = task.TaskFile{
			Index:    i,
			RelPath:  mustRelocateRootedDest(t, rel),
			Length:   fm.Length,
			Selected: selectedMask[i],
		}
	}
	tid, err := task.TaskIDFromInt64(id)
	if err != nil {
		t.Fatal(err)
	}
	return &task.Task{
		ID:        tid,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateSeeding,
		Name:      name,
		TargetDir: mustRelocateLocalDir(t, srcDir),
		MetaBlob:  blob,
		Files:     files,
	}
}

func TestVerifyRelocateCandidate_QuickHashCatchesPreallocatedZerosAndMiddleCorruption(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "downloads")
	destDir := filepath.Join(base, "data", "movie")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}

	const pieceLen = 16 << 10
	realData := makePatternBytes(40<<10, 7) // 3 pieces: [0..16K), [16K..32K), [32K..40K)
	tk := makeBTTaskFromSpecs(t, 1, srcDir, "movie.mkv", pieceLen, []testTorrentFileSpec{{Path: []string{"movie.mkv"}, Data: realData}}, []bool{true})

	// All-zero file of exact byte size (simulating fallocate preallocation).
	mustWriteFile(t, filepath.Join(destDir, "movie.mkv"), make([]byte, len(realData)))

	resSize := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, destDir, automation.RelocateVerifyModeSize, []string{srcDir}, []string{filepath.Join(base, "data")})
	if !resSize.Matched || resSize.EffectiveVerifyMode != automation.RelocateVerifyModeSize {
		t.Fatalf("size mode should match zero-filled file of exact size, got %+v", resSize)
	}
	for _, mode := range []automation.RelocateVerifyMode{automation.RelocateVerifyModeAuto, automation.RelocateVerifyModeQuickHash, automation.RelocateVerifyModeFullHash} {
		res := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, destDir, mode, []string{srcDir}, []string{filepath.Join(base, "data")})
		if res.Matched || !strings.HasPrefix(res.FailureReason, "piece_hash_mismatch:") || res.FailedFile != "movie.mkv" {
			t.Fatalf("mode %s must reject all-zero preallocated file, got %+v", mode, res)
		}
	}

	// Corrupt ONLY middle piece (piece 1): quick_hash checks first(0) & last(2) -> passes; full_hash catches piece 1!
	midCorrupt := slices.Clone(realData)
	midCorrupt[pieceLen+10] ^= 0xff
	mustWriteFile(t, filepath.Join(destDir, "movie.mkv"), midCorrupt)
	resQuick := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, destDir, automation.RelocateVerifyModeQuickHash, []string{srcDir}, []string{filepath.Join(base, "data")})
	if !resQuick.Matched || resQuick.EffectiveVerifyMode != automation.RelocateVerifyModeQuickHash {
		t.Fatalf("quick_hash expected match when first/last pieces authentic, got %+v", resQuick)
	}
	resFull := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, destDir, automation.RelocateVerifyModeFullHash, []string{srcDir}, []string{filepath.Join(base, "data")})
	if resFull.Matched || resFull.FailureReason != "piece_hash_mismatch:1" {
		t.Fatalf("full_hash must catch corrupt middle piece 1, got %+v", resFull)
	}

	// Genuine bytes pass auto (effective quick_hash), quick_hash, and full_hash with FileSnapshots.
	mustWriteFile(t, filepath.Join(destDir, "movie.mkv"), realData)
	for _, mode := range []automation.RelocateVerifyMode{automation.RelocateVerifyModeAuto, automation.RelocateVerifyModeFullHash} {
		res := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, destDir, mode, []string{srcDir}, []string{filepath.Join(base, "data")})
		if !res.Matched || len(res.FileSnapshots) != 1 || res.FileSnapshots[0].Size != int64(len(realData)) {
			t.Fatalf("mode %s expected authentic match with snapshot, got %+v", mode, res)
		}
		if mode == automation.RelocateVerifyModeAuto && res.EffectiveVerifyMode != automation.RelocateVerifyModeQuickHash {
			t.Fatalf("auto mode expected effective quick_hash, got %v", res.EffectiveVerifyMode)
		}
	}
}

func TestVerifyRelocateCandidate_QuickHashBreaksFalseAmbiguity(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	candCorrupt := filepath.Join(base, "media", "copyA")
	candReal := filepath.Join(base, "media", "copyB")

	realData := makePatternBytes(20<<10, 3)
	corruptData := slices.Clone(realData)
	corruptData[0] ^= 0x55
	mustWriteFile(t, filepath.Join(candCorrupt, "ep1.mkv"), corruptData)
	mustWriteFile(t, filepath.Join(candReal, "ep1.mkv"), realData)

	tk := makeBTTaskFromSpecs(t, 2, srcDir, "ep1.mkv", 16<<10, []testTorrentFileSpec{{Path: []string{"ep1.mkv"}, Data: realData}}, []bool{true})
	res := automation.EvaluateHints(context.Background(), rfs, tk, []string{candCorrupt, candReal}, automation.RelocateVerifyModeAuto, []string{srcDir}, []string{filepath.Join(base, "media")})
	if res.Err != nil {
		t.Fatalf("EvaluateHints err: %v", res.Err)
	}
	if len(res.VerifiedDirs) != 1 || !automation.SameRelocateLocalDir(res.VerifiedDirs[0], candReal) {
		t.Fatalf("expected quick_hash to select unique real copy %q, got %v (traces=%+v)", candReal, res.VerifiedDirs, res.VerifiedTraces)
	}
}

func TestVerifyRelocateCandidate_PartialSelectionAndBEP47Padding(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	destDir := filepath.Join(base, "media")

	const pieceLen = 16 << 10
	// Piece 0: File0 (unselected, 10K) + Pad1 (6K) -> NOT verifiable
	// Piece 1: File2[0..16K) (selected) -> VERIFIABLE
	// Piece 2: File2[16K..20K) (selected) + Pad3 (12K zeros) -> VERIFIABLE via BEP-47 zero padding
	// Piece 3: File4 (selected, 4K) + File5 (unselected, 12K) -> NOT verifiable
	f0 := makePatternBytes(10<<10, 1)
	pad1 := make([]byte, 6<<10)
	f2 := makePatternBytes(20<<10, 2)
	pad3 := make([]byte, 12<<10)
	f4 := makePatternBytes(4<<10, 4)
	f5 := makePatternBytes(12<<10, 5)

	specs := []testTorrentFileSpec{
		{Path: []string{"skip0.bin"}, Data: f0},
		{Path: []string{".pad", "6144"}, Data: pad1, Padding: true},
		{Path: []string{"keep2.mkv"}, Data: f2},
		{Path: []string{".pad", "12288"}, Data: pad3, Padding: true},
		{Path: []string{"keep4.srt"}, Data: f4},
		{Path: []string{"skip5.bin"}, Data: f5},
	}
	mask := []bool{false, false, true, false, true, false}
	tk := makeBTTaskFromSpecs(t, 3, srcDir, "pack", pieceLen, specs, mask)

	// Write ONLY selected files (keep2.mkv and keep4.srt); unselected and padding files do not exist on disk!
	mustWriteFile(t, filepath.Join(destDir, "pack", "keep2.mkv"), f2)
	mustWriteFile(t, filepath.Join(destDir, "pack", "keep4.srt"), f4)

	for _, mode := range []automation.RelocateVerifyMode{automation.RelocateVerifyModeQuickHash, automation.RelocateVerifyModeFullHash} {
		res := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, destDir, mode, []string{srcDir}, []string{destDir})
		if !res.Matched {
			t.Fatalf("mode %s should verify selected+BEP-47 padding pieces, got %+v", mode, res)
		}
	}

	// Corrupt tail of keep2.mkv (inside piece 2 shared with BEP-47 padding) -> must fail piece 2!
	badF2 := slices.Clone(f2)
	badF2[len(badF2)-1] ^= 0x01
	mustWriteFile(t, filepath.Join(destDir, "pack", "keep2.mkv"), badF2)
	res := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, destDir, automation.RelocateVerifyModeQuickHash, []string{srcDir}, []string{destDir})
	if res.Matched || res.FailureReason != "piece_hash_mismatch:2" {
		t.Fatalf("expected piece_hash_mismatch:2 on padding-shared piece, got %+v", res)
	}
}

func TestVerifyRelocateCandidate_AutoFallbackVsFailClosedNoPieces(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	destDir := filepath.Join(base, "media")
	mustWriteFile(t, filepath.Join(destDir, "file.bin"), []byte("hello"))

	tid, err := task.TaskIDFromInt64(4)
	if err != nil {
		t.Fatal(err)
	}
	httpTask := &task.Task{
		ID:        tid,
		Protocol:  task.ProtocolHTTP,
		State:     task.StateCompleted,
		TargetDir: mustRelocateLocalDir(t, srcDir),
		Files:     []task.TaskFile{{Index: 0, RelPath: mustRelocateRootedDest(t, "file.bin"), Length: 5, Selected: true}},
	}
	resAuto := automation.VerifyRelocateCandidate(context.Background(), rfs, httpTask, destDir, automation.RelocateVerifyModeAuto, []string{srcDir}, []string{destDir})
	if !resAuto.Matched || resAuto.EffectiveVerifyMode != automation.RelocateVerifyModeSize {
		t.Fatalf("auto on non-BT must fall back to size, got %+v", resAuto)
	}
	for _, mode := range []automation.RelocateVerifyMode{automation.RelocateVerifyModeQuickHash, automation.RelocateVerifyModeFullHash} {
		res := automation.VerifyRelocateCandidate(context.Background(), rfs, httpTask, destDir, mode, []string{srcDir}, []string{destDir})
		if res.Matched || res.FailureReason != "no_verifiable_bt_pieces" {
			t.Fatalf("mode %s on non-BT must fail closed, got %+v", mode, res)
		}
	}

	// Sub-piece BT selection sharing its only piece with unselected file -> 0 verifiable pieces.
	tkSub := makeBTTaskFromSpecs(t, 5, srcDir, "sub", 16<<10, []testTorrentFileSpec{
		{Path: []string{"a.bin"}, Data: makePatternBytes(100, 1)},
		{Path: []string{"b.bin"}, Data: makePatternBytes(100, 2)},
	}, []bool{true, false})
	mustWriteFile(t, filepath.Join(destDir, "sub", "a.bin"), makePatternBytes(100, 1))
	resAuto = automation.VerifyRelocateCandidate(context.Background(), rfs, tkSub, destDir, automation.RelocateVerifyModeAuto, []string{srcDir}, []string{destDir})
	if !resAuto.Matched || resAuto.EffectiveVerifyMode != automation.RelocateVerifyModeSize {
		t.Fatalf("auto on unverifiable sub-piece must fall back to size, got %+v", resAuto)
	}
	resQuick := automation.VerifyRelocateCandidate(context.Background(), rfs, tkSub, destDir, automation.RelocateVerifyModeQuickHash, []string{srcDir}, []string{destDir})
	if resQuick.Matched || resQuick.FailureReason != "no_verifiable_bt_pieces" {
		t.Fatalf("quick_hash on unverifiable sub-piece must fail closed, got %+v", resQuick)
	}
}

func TestCheckRelocateSourceReady_ModesAndHalfMoved(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	mustWriteFile(t, filepath.Join(srcDir, "show", "ep1.mkv"), []byte("111"))
	mustWriteFile(t, filepath.Join(srcDir, "show", "ep2.mkv"), []byte("222"))

	tid, err := task.TaskIDFromInt64(6)
	if err != nil {
		t.Fatal(err)
	}
	tk := &task.Task{
		ID:        tid,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateSeeding,
		TargetDir: mustRelocateLocalDir(t, srcDir),
		Files: []task.TaskFile{
			{Index: 0, RelPath: mustRelocateRootedDest(t, "show/ep1.mkv"), Length: 3, Selected: true},
			{Index: 1, RelPath: mustRelocateRootedDest(t, "show/ep2.mkv"), Length: 3, Selected: true},
		},
	}

	// Both present: any_missing=false, all_missing=false, always=true.
	if r, err := automation.CheckRelocateSourceReady(context.Background(), rfs, tk, automation.RelocateSourceCheckAnyMissing); err != nil || r.Ready {
		t.Fatalf("both present any_missing = %+v, %v", r, err)
	}
	if r, err := automation.CheckRelocateSourceReady(context.Background(), rfs, tk, automation.RelocateSourceCheckAllMissing); err != nil || r.Ready {
		t.Fatalf("both present all_missing = %+v, %v", r, err)
	}
	if r, err := automation.CheckRelocateSourceReady(context.Background(), rfs, tk, automation.RelocateSourceCheckAlways); err != nil || !r.Ready {
		t.Fatalf("always = %+v, %v", r, err)
	}

	// Half-moved: ep1 removed, ep2 still present!
	if err := os.Remove(filepath.Join(srcDir, "show", "ep1.mkv")); err != nil {
		t.Fatal(err)
	}
	rAny, err := automation.CheckRelocateSourceReady(context.Background(), rfs, tk, automation.RelocateSourceCheckAnyMissing)
	if err != nil || !rAny.Ready || !slices.Equal(rAny.MissingFiles, []string{"show/ep1.mkv"}) {
		t.Fatalf("half-moved any_missing = %+v, %v", rAny, err)
	}
	rAll, err := automation.CheckRelocateSourceReady(context.Background(), rfs, tk, automation.RelocateSourceCheckAllMissing)
	if err != nil || rAll.Ready || !slices.Equal(rAll.MissingFiles, []string{"show/ep1.mkv"}) {
		t.Fatalf("half-moved all_missing must NOT be ready yet: %+v, %v", rAll, err)
	}

	// Replace ep2 with a symlink -> treated as non-regular/missing so all_missing becomes ready.
	if err := os.Remove(filepath.Join(srcDir, "show", "ep2.mkv")); err != nil {
		t.Fatal(err)
	}
	realTarget := filepath.Join(base, "elsewhere.mkv")
	mustWriteFile(t, realTarget, []byte("222"))
	if err := os.Symlink(realTarget, filepath.Join(srcDir, "show", "ep2.mkv")); err != nil {
		t.Fatal(err)
	}
	rAll, err = automation.CheckRelocateSourceReady(context.Background(), rfs, tk, automation.RelocateSourceCheckAllMissing)
	if err != nil || !rAll.Ready || len(rAll.MissingFiles) != 2 {
		t.Fatalf("all_missing with symlink source should be ready: %+v, %v", rAll, err)
	}

	// StateError + ErrorNotFound -> ready immediately even if files exist.
	tkErr := tk.Clone()
	tkErr.State = task.StateError
	tkErr.ErrorKind = task.ErrorNotFound
	if r, err := automation.CheckRelocateSourceReady(context.Background(), rfs, &tkErr, automation.RelocateSourceCheckAllMissing); err != nil || !r.Ready {
		t.Fatalf("error:not_found should be ready: %+v, %v", r, err)
	}
}

func TestVerifyRelocateCandidate_BoundariesAndUnreadableSource(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	root := filepath.Join(base, "data")
	outside := filepath.Join(base, "outside")
	mustWriteFile(t, filepath.Join(outside, "Show", "video.mkv"), []byte("12345"))

	tid, err := task.TaskIDFromInt64(7)
	if err != nil {
		t.Fatal(err)
	}
	tk := &task.Task{
		ID:        tid,
		Protocol:  task.ProtocolHTTP,
		State:     task.StateCompleted,
		TargetDir: mustRelocateLocalDir(t, srcDir),
		Files:     []task.TaskFile{{Index: 0, RelPath: mustRelocateRootedDest(t, "Show/video.mkv"), Length: 5, Selected: true}},
	}

	res := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, srcDir, automation.RelocateVerifyModeSize, []string{srcDir}, []string{base})
	if res.Matched || res.FailureReason != "same_as_task_dir" {
		t.Fatalf("same_as_task_dir expected, got %+v", res)
	}
	res = automation.VerifyRelocateCandidate(context.Background(), rfs, tk, filepath.Join(srcDir, "sub"), automation.RelocateVerifyModeSize, []string{srcDir}, []string{base})
	if res.Matched || res.FailureReason != "within_source_prefixes" {
		t.Fatalf("within_source_prefixes expected, got %+v", res)
	}
	res = automation.VerifyRelocateCandidate(context.Background(), rfs, tk, outside, automation.RelocateVerifyModeSize, []string{srcDir}, []string{root})
	if res.Matched || res.FailureReason != "outside_allowed_roots" {
		t.Fatalf("outside_allowed_roots expected, got %+v", res)
	}

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	res = automation.VerifyRelocateCandidate(cctx, rfs, tk, outside, automation.RelocateVerifyModeSize, []string{srcDir}, []string{base})
	if !errors.Is(res.FatalErr, context.Canceled) {
		t.Fatalf("expected context.Canceled FatalErr, got %+v", res)
	}

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		unreadableSrc := filepath.Join(base, "locked_src")
		mustWriteFile(t, filepath.Join(unreadableSrc, "Show", "video.mkv"), []byte("12345"))
		if err := os.Chmod(unreadableSrc, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(unreadableSrc, 0o755) }()
		lockedTask := tk.Clone()
		lockedTask.TargetDir = mustRelocateLocalDir(t, unreadableSrc)
		if _, err := automation.CheckRelocateSourceReady(context.Background(), rfs, &lockedTask, automation.RelocateSourceCheckAnyMissing); !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("expected fs.ErrPermission on unreadable source dir, got %v", err)
		}
	}
}

func TestVerifyRelocateCandidate_SymlinksLoopsAndENOTDIR(t *testing.T) {
	defer goleak.VerifyNone(t)
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test")
	}
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	root := filepath.Join(base, "data")
	outside := filepath.Join(base, "outside")
	mustWriteFile(t, filepath.Join(outside, "video.mkv"), []byte("12345"))

	tid, err := task.TaskIDFromInt64(17)
	if err != nil {
		t.Fatal(err)
	}
	tk := &task.Task{
		ID:        tid,
		Protocol:  task.ProtocolHTTP,
		State:     task.StateCompleted,
		TargetDir: mustRelocateLocalDir(t, srcDir),
		Files:     []task.TaskFile{{Index: 0, RelPath: mustRelocateRootedDest(t, "Show/video.mkv"), Length: 5, Selected: true}},
	}

	// 1. Symlink leaf file.
	symLeafDir := filepath.Join(root, "sym_leaf")
	if err := os.MkdirAll(filepath.Join(symLeafDir, "Show"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "video.mkv"), filepath.Join(symLeafDir, "Show", "video.mkv")); err != nil {
		t.Fatal(err)
	}
	if res := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, symLeafDir, automation.RelocateVerifyModeSize, []string{srcDir}, []string{root}); res.Matched || res.FatalErr != nil {
		t.Fatalf("symlink leaf must be rejected non-fatally, got %+v", res)
	}

	// 2. Intra-root symlink parent directory distractor.
	symParentDir := filepath.Join(root, "sym_parent")
	mustWriteFile(t, filepath.Join(symParentDir, "RealShow", "video.mkv"), []byte("12345"))
	if err := os.Symlink(filepath.Join(symParentDir, "RealShow"), filepath.Join(symParentDir, "Show")); err != nil {
		t.Fatal(err)
	}
	if res := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, symParentDir, automation.RelocateVerifyModeSize, []string{srcDir}, []string{root}); res.Matched || res.FatalErr != nil {
		t.Fatalf("intra-root symlink parent must be rejected non-fatally, got %+v", res)
	}

	// 3. Symlink loop (Show -> loopB, loopB -> Show).
	loopDir := filepath.Join(root, "sym_loop")
	if err := os.MkdirAll(loopDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(loopDir, "loopB"), filepath.Join(loopDir, "Show")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(loopDir, "Show"), filepath.Join(loopDir, "loopB")); err != nil {
		t.Fatal(err)
	}
	if res := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, loopDir, automation.RelocateVerifyModeSize, []string{srcDir}, []string{root}); res.Matched || res.FatalErr != nil {
		t.Fatalf("symlink loop must be rejected non-fatally, got %+v", res)
	}

	// 4. ENOTDIR regular-file collision where Show is a regular file.
	enotdirDir := filepath.Join(root, "enotdir")
	mustWriteFile(t, filepath.Join(enotdirDir, "Show"), []byte("not a dir"))
	res := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, enotdirDir, automation.RelocateVerifyModeSize, []string{srcDir}, []string{root})
	if res.Matched || res.FatalErr != nil || res.FailureReason != "not_a_directory" {
		t.Fatalf("ENOTDIR collision must fail non-fatally as not_a_directory, got %+v", res)
	}
}

func TestVerifyRelocateCandidate_LargeMultiChunkPieceAndPadding(t *testing.T) {
	defer goleak.VerifyNone(t)
	rfs := newRealRelocateFS()
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	destDir := filepath.Join(base, "data")

	// Piece size 192 KiB (> 64 KiB read/zero buffers) with 96 KiB selected file + 96 KiB BEP-47 padding!
	const pieceLen = 192 << 10
	fileData := makePatternBytes(96<<10, 42)
	padData := make([]byte, 96<<10)
	tk := makeBTTaskFromSpecs(t, 8, srcDir, "large", pieceLen, []testTorrentFileSpec{
		{Path: []string{"big.bin"}, Data: fileData},
		{Path: []string{".pad", "98304"}, Data: padData, Padding: true},
	}, []bool{true, false})
	mustWriteFile(t, filepath.Join(destDir, "large", "big.bin"), fileData)

	res := automation.VerifyRelocateCandidate(context.Background(), rfs, tk, destDir, automation.RelocateVerifyModeFullHash, []string{srcDir}, []string{destDir})
	if !res.Matched || res.EffectiveVerifyMode != automation.RelocateVerifyModeFullHash {
		t.Fatalf("large multi-chunk piece+padding verification failed: %+v", res)
	}
}

type nonLstatFS struct{ fs.FS }

type nonLstatRelocateFS struct{ *realRelocateFS }

func (n *nonLstatRelocateFS) OpenReadOnlyFS(dir pathalg.LocalDir) (fs.FS, io.Closer, error) {
	rofs, closer, err := osfs.OpenReadOnlyFS(dir)
	if err != nil {
		return nil, nil, err
	}
	return nonLstatFS{FS: rofs}, closer, nil
}

func TestVerifyRelocateCandidate_NonLstatFSFailsLoudly(t *testing.T) {
	defer goleak.VerifyNone(t)
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	destDir := filepath.Join(base, "data")
	mustWriteFile(t, filepath.Join(destDir, "f.bin"), []byte("abc"))
	tid, err := task.TaskIDFromInt64(9)
	if err != nil {
		t.Fatal(err)
	}
	tk := &task.Task{
		ID:        tid,
		Protocol:  task.ProtocolHTTP,
		State:     task.StateCompleted,
		TargetDir: mustRelocateLocalDir(t, srcDir),
		Files:     []task.TaskFile{{Index: 0, RelPath: mustRelocateRootedDest(t, "f.bin"), Length: 3, Selected: true}},
	}
	badFS := &nonLstatRelocateFS{realRelocateFS: newRealRelocateFS()}
	res := automation.VerifyRelocateCandidate(context.Background(), badFS, tk, destDir, automation.RelocateVerifyModeSize, []string{srcDir}, []string{destDir})
	if res.Matched || !errors.Is(res.FatalErr, automation.ErrUnsupportedFile) {
		t.Fatalf("expected loud ErrUnsupportedFile FatalErr for non-Lstat FS, got %+v", res)
	}
}

type trackingOpenRAFRelocateFS struct {
	*realRelocateFS
	opened []string
}

func (f *trackingOpenRAFRelocateFS) OpenRandomAccessReadOnly(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) (ports.RandomAccessFile, error) {
	f.opened = append(f.opened, dest.SlashPath())
	return f.realRelocateFS.OpenRandomAccessReadOnly(dir, dest)
}

type zeroNilRAF struct{}

func (zeroNilRAF) ReadAt([]byte, int64) (int, error)  { return 0, nil }
func (zeroNilRAF) WriteAt([]byte, int64) (int, error) { return 0, ports.ErrReadOnly }
func (zeroNilRAF) Preallocate(int64) error            { return ports.ErrReadOnly }
func (zeroNilRAF) Sync() error                        { return ports.ErrReadOnly }
func (zeroNilRAF) Size() (int64, error)               { return 0, nil }
func (zeroNilRAF) Close() error                       { return nil }

type zeroNilReadRelocateFS struct{ *realRelocateFS }

func (z *zeroNilReadRelocateFS) OpenRandomAccessReadOnly(pathalg.LocalDir, pathalg.LocalRootedDest) (ports.RandomAccessFile, error) {
	return zeroNilRAF{}, nil
}

func TestVerifyRelocateCandidate_ZeroByteMidPieceAndReadAtZeroNil(t *testing.T) {
	defer goleak.VerifyNone(t)
	base := t.TempDir()
	srcDir := filepath.Join(base, "dl")
	destDir := filepath.Join(base, "media")

	const pieceLen = 16 << 10
	f0 := makePatternBytes(8<<10, 1)
	f3 := makePatternBytes(12<<10, 3)
	specs := []testTorrentFileSpec{
		{Path: []string{"part0.bin"}, Data: f0},
		{Path: []string{"empty_skip.nfo"}, Data: nil},
		{Path: []string{"empty_keep.txt"}, Data: nil},
		{Path: []string{"part3.bin"}, Data: f3},
	}
	mask := []bool{true, false, true, true}
	tk := makeBTTaskFromSpecs(t, 18, srcDir, "mix", pieceLen, specs, mask)

	// Only selected files exist on disk (empty_skip.nfo does NOT exist).
	mustWriteFile(t, filepath.Join(destDir, "mix", "part0.bin"), f0)
	mustWriteFile(t, filepath.Join(destDir, "mix", "empty_keep.txt"), nil)
	mustWriteFile(t, filepath.Join(destDir, "mix", "part3.bin"), f3)

	tfs := &trackingOpenRAFRelocateFS{realRelocateFS: newRealRelocateFS()}
	for _, mode := range []automation.RelocateVerifyMode{automation.RelocateVerifyModeQuickHash, automation.RelocateVerifyModeFullHash} {
		tfs.opened = nil
		res := automation.VerifyRelocateCandidate(context.Background(), tfs, tk, destDir, mode, []string{srcDir}, []string{destDir})
		if !res.Matched {
			t.Fatalf("mode %s should verify pieces across 0-byte mid-piece files, got %+v", mode, res)
		}
		if slices.Contains(tfs.opened, "mix/empty_keep.txt") {
			t.Fatalf("0-byte selected file must not be opened for ReadAt, opened=%v", tfs.opened)
		}
	}

	// ReadAt returning (0, nil) must terminate immediately with piece_short_read (no infinite loop).
	zfs := &zeroNilReadRelocateFS{realRelocateFS: newRealRelocateFS()}
	res := automation.VerifyRelocateCandidate(context.Background(), zfs, tk, destDir, automation.RelocateVerifyModeQuickHash, []string{srcDir}, []string{destDir})
	if res.Matched || res.FailureReason != "piece_short_read" {
		t.Fatalf("expected piece_short_read on (0, nil) ReadAt, got %+v", res)
	}
}
