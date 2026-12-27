package task_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
)

func mustSel(t *testing.T, raw string) option.FileSelection {
	t.Helper()
	sel, err := option.ParseFileSelection(raw)
	if err != nil {
		t.Fatalf("ParseFileSelection(%q): %v", raw, err)
	}
	return sel
}

func TestSanitizeTorrentFileDest_POSIXAndWindows(t *testing.T) {
	destPOSIX, err := task.SanitizeTorrentFileDest(
		[]string{"..", ".", "album", `sub\file:1.flac`},
		".part",
		pathalg.LocalPathFlavorPOSIX,
	)
	if err != nil {
		t.Fatalf("SanitizeTorrentFileDest(POSIX): %v", err)
	}
	if destPOSIX.SlashPath() != `album/sub\file:1.flac` {
		t.Fatalf("POSIX SlashPath = %q, want %q", destPOSIX.SlashPath(), `album/sub\file:1.flac`)
	}

	destWin, err := task.SanitizeTorrentFileDest(
		[]string{"..", `dir\CON`, "track:01?.mp3"},
		".part",
		pathalg.LocalPathFlavorWindows,
	)
	if err != nil {
		t.Fatalf("SanitizeTorrentFileDest(Windows): %v", err)
	}
	if !destWin.IsValid() || destWin.Flavor() != pathalg.LocalPathFlavorWindows {
		t.Fatalf("Windows dest invalid: %+v", destWin)
	}
	if strings.ContainsAny(destWin.Base(), ":?") {
		t.Fatalf("Windows base retained illegal chars: %q", destWin.Base())
	}
	if _, err := destWin.WithSuffix(".part"); err != nil {
		t.Fatalf("Windows dest.WithSuffix(.part): %v", err)
	}

	longName := strings.Repeat("a", 300) + ".iso"
	destLong, err := task.SanitizeTorrentFileDest([]string{longName}, ".kakera-part", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("SanitizeTorrentFileDest(long): %v", err)
	}
	if _, err := destLong.WithSuffix(".kakera-part"); err != nil {
		t.Fatalf("long dest must fit suffix: %v", err)
	}

	destFallback, err := task.SanitizeTorrentFileDest([]string{"..", ".", ""}, ".part", pathalg.LocalPathFlavorPOSIX)
	if err != nil || !destFallback.IsValid() {
		t.Fatalf("fallback dest = (%v, %v)", destFallback, err)
	}

	if _, err := task.SanitizeTorrentFileDest([]string{"a.bin"}, ".part", pathalg.LocalPathFlavorInvalid); !errors.Is(err, pathalg.ErrInvalidFlavor) {
		t.Fatalf("invalid flavor err = %v", err)
	}
	if _, err := task.SanitizeTorrentFileDest([]string{"a.bin"}, "", pathalg.LocalPathFlavorPOSIX); !errors.Is(err, pathalg.ErrInvalidSuffix) {
		t.Fatalf("empty suffix err = %v", err)
	}
	if _, err := task.SanitizeTorrentFileDest([]string{"a.bin"}, strings.Repeat("x", pathalg.MaxComponentBytes), pathalg.LocalPathFlavorPOSIX); !errors.Is(err, pathalg.ErrInvalidSuffix) {
		t.Fatalf("oversized suffix err = %v", err)
	}
}

func TestBuildTorrentTaskFiles_SingleMultiPaddingDedupAndSelection(t *testing.T) {
	singleMeta := task.TorrentMeta{
		Name:        "orig.iso",
		Mode:        "single",
		PieceLength: 16384,
		TotalLength: 1024,
		Files:       []task.TorrentFileMeta{{Path: []string{"orig.iso"}, Length: 1024}},
	}
	singleFiles, err := task.BuildTorrentTaskFiles(
		singleMeta,
		algebraic.None[option.FileSelection](),
		algebraic.Some("custom/renamed.iso"),
		".part",
		pathalg.LocalPathFlavorPOSIX,
	)
	if err != nil {
		t.Fatalf("BuildTorrentTaskFiles(single+out): %v", err)
	}
	if len(singleFiles) != 1 || singleFiles[0].Index != 0 || singleFiles[0].RelPath.SlashPath() != "custom/renamed.iso" || !singleFiles[0].Selected {
		t.Fatalf("unexpected singleFiles: %+v", singleFiles)
	}

	multiMeta := task.TorrentMeta{
		Name:        "album",
		Mode:        "multi",
		PieceLength: 16384,
		TotalLength: 364,
		Files: []task.TorrentFileMeta{
			{Path: []string{"album", "Track.flac"}, Length: 100},
			{Path: []string{"album", ".pad", "64"}, Length: 64, Padding: true},
			{Path: []string{"album", "track.flac"}, Length: 200},
		},
	}
	winFiles, err := task.BuildTorrentTaskFiles(
		multiMeta,
		algebraic.Some(mustSel(t, "1-2")),
		algebraic.Some("ignored-for-multi.bin"),
		".part",
		pathalg.LocalPathFlavorWindows,
	)
	if err != nil {
		t.Fatalf("BuildTorrentTaskFiles(multi+win): %v", err)
	}
	if len(winFiles) != 3 {
		t.Fatalf("len(winFiles) = %d, want 3", len(winFiles))
	}
	if winFiles[0].Index != 0 || winFiles[1].Index != 1 || winFiles[2].Index != 2 {
		t.Fatalf("expected 0-based indices [0,1,2], got %+v", winFiles)
	}
	if winFiles[0].Selected || winFiles[1].Selected || !winFiles[2].Selected {
		t.Fatalf("selection mismatch (padding must stay false): %+v", winFiles)
	}
	if strings.EqualFold(winFiles[0].RelPath.SlashPath(), winFiles[2].RelPath.SlashPath()) {
		t.Fatalf("Windows case-colliding paths were not deduplicated: %q vs %q", winFiles[0].RelPath.SlashPath(), winFiles[2].RelPath.SlashPath())
	}

	padOnly := algebraic.Some(mustSel(t, "1"))
	if _, err := task.BuildTorrentTaskFiles(multiMeta, padOnly, algebraic.None[string](), ".part", pathalg.LocalPathFlavorPOSIX); !errors.Is(err, option.ErrInvalidFileSelection) {
		t.Fatalf("padding-only selection err = %v, want ErrInvalidFileSelection", err)
	}
	outOfRange := algebraic.Some(mustSel(t, "99"))
	if _, err := task.BuildTorrentTaskFiles(multiMeta, outOfRange, algebraic.None[string](), ".part", pathalg.LocalPathFlavorPOSIX); !errors.Is(err, option.ErrInvalidFileSelection) {
		t.Fatalf("out-of-range selection err = %v, want ErrInvalidFileSelection", err)
	}
}

func TestApplyTorrentFileSelection(t *testing.T) {
	meta := &task.TorrentMeta{
		Mode: "multi",
		Files: []task.TorrentFileMeta{
			{Path: []string{"a", "1.bin"}, Length: 100},
			{Path: []string{"a", ".pad", "16"}, Length: 16, Padding: true},
			{Path: []string{"a", "2.bin"}, Length: 200},
		},
	}
	orig, err := task.BuildTorrentTaskFiles(*meta, algebraic.None[option.FileSelection](), algebraic.None[string](), ".part", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("BuildTorrentTaskFiles: %v", err)
	}

	updated, err := task.ApplyTorrentFileSelection(orig, meta, mustSel(t, "1,2"))
	if err != nil {
		t.Fatalf("ApplyTorrentFileSelection(1,2): %v", err)
	}
	if updated[0].Selected || updated[1].Selected || !updated[2].Selected {
		t.Fatalf("updated selection mismatch: %+v", updated)
	}
	if !orig[0].Selected {
		t.Fatal("ApplyTorrentFileSelection must not mutate original slice")
	}

	if _, err := task.ApplyTorrentFileSelection(orig, meta, mustSel(t, "1")); !errors.Is(err, option.ErrInvalidFileSelection) {
		t.Fatalf("padding-only err = %v, want ErrInvalidFileSelection", err)
	}
	if _, err := task.ApplyTorrentFileSelection(orig, meta, mustSel(t, "99")); !errors.Is(err, option.ErrInvalidFileSelection) {
		t.Fatalf("out-of-range err = %v, want ErrInvalidFileSelection", err)
	}
	if _, err := task.ApplyTorrentFileSelection(orig, meta, algebraic.Zero[option.FileSelection]()); !errors.Is(err, option.ErrInvalidFileSelection) {
		t.Fatalf("zero selection err = %v, want ErrInvalidFileSelection", err)
	}
	if _, err := task.ApplyTorrentFileSelection(nil, meta, mustSel(t, "0")); !errors.Is(err, option.ErrInvalidFileSelection) {
		t.Fatalf("empty files err = %v, want ErrInvalidFileSelection", err)
	}
}

func TestBuildTorrentTaskFiles_NoNameMatchesBTLayout(t *testing.T) {
	pieces := bytes.Repeat([]byte{0x11}, 20)
	multiBlob := bDict(bStr("info"), bDict(
		bStr("files"), bList(
			bDict(bStr("length"), bInt(100), bStr("path"), bList(bStr("sub"), bStr("a.bin"))),
			bDict(bStr("length"), bInt(200), bStr("path"), bList(bStr("b.bin"))),
		),
		bStr("name"), bStr("-"),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(pieces),
	))
	meta, err := task.ParseTorrentMeta(multiBlob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	files, err := task.BuildTorrentTaskFiles(
		meta,
		algebraic.None[option.FileSelection](),
		algebraic.None[string](),
		".part",
		pathalg.LocalPathFlavorPOSIX,
	)
	if err != nil {
		t.Fatalf("BuildTorrentTaskFiles(NoName multi): %v", err)
	}
	if len(files) != 2 || files[0].RelPath.SlashPath() != "sub/a.bin" || files[1].RelPath.SlashPath() != "b.bin" {
		t.Fatalf("NoName multi RelPaths = [%q, %q], want [sub/a.bin, b.bin]", files[0].RelPath.SlashPath(), files[1].RelPath.SlashPath())
	}
}

func TestTorrentFiles_PartSuffixValidationRejectsInvalid(t *testing.T) {
	badSuffixes := []string{
		"",
		"1.part",
		"n.part",
		"tmp",
		".",
		"." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom),
	}
	meta := task.TorrentMeta{
		Name:        "a.bin",
		Mode:        "single",
		PieceLength: 16384,
		TotalLength: 16,
		Files:       []task.TorrentFileMeta{{Path: []string{"a.bin"}, Length: 16}},
	}
	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		for _, suf := range badSuffixes {
			if _, err := task.SanitizeTorrentFileDest([]string{"a.bin"}, suf, flavor); !errors.Is(err, pathalg.ErrInvalidSuffix) {
				t.Fatalf("SanitizeTorrentFileDest(%s, %q) err = %v, want ErrInvalidSuffix", flavor, suf, err)
			}
			if _, err := task.BuildTorrentTaskFiles(meta, algebraic.None[option.FileSelection](), algebraic.None[string](), suf, flavor); !errors.Is(err, pathalg.ErrInvalidSuffix) {
				t.Fatalf("BuildTorrentTaskFiles(%s, %q) err = %v, want ErrInvalidSuffix", flavor, suf, err)
			}
		}
	}
}

func TestBuildTorrentTaskFiles_DisjointTargetPartAndDirPrefixes(t *testing.T) {
	longDir := strings.Repeat("a", 250)
	longerLeaf := strings.Repeat("a", 260)
	bug1dName := strings.Repeat("a", 246) + " (1)"

	cases := []struct {
		name    string
		flavors []pathalg.LocalPathFlavor
		paths   [][]string
	}{
		{
			name:    "bug1d_250b_conflict_no_self_collision",
			flavors: []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows},
			paths: [][]string{
				{"pkg", bug1dName},
				{"pkg", bug1dName},
			},
		},
		{
			name:    "bug4a_part_target_collision_part_first",
			flavors: []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows},
			paths: [][]string{
				{"pkg", "data.bin.part"},
				{"pkg", "data.bin"},
			},
		},
		{
			name:    "bug4a_part_target_collision_target_first",
			flavors: []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows},
			paths: [][]string{
				{"pkg", "data.bin"},
				{"pkg", "data.bin.part"},
			},
		},
		{
			name:    "bug4a_three_file_chain",
			flavors: []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows},
			paths: [][]string{
				{"pkg", "f.part.part"},
				{"pkg", "f.part"},
				{"pkg", "f"},
			},
		},
		{
			name:    "bug4b_windows_trailing_dot_dir_collision",
			flavors: []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorWindows},
			paths: [][]string{
				{"pkg", "sub", "a.txt"},
				{"pkg", "sub."},
			},
		},
		{
			name:    "bug4b_windows_trailing_dot_dir_collision_reversed",
			flavors: []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorWindows},
			paths: [][]string{
				{"pkg", "sub."},
				{"pkg", "sub", "a.txt"},
			},
		},
		{
			name:    "bug4b_truncated_leaf_collides_with_dir",
			flavors: []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows},
			paths: [][]string{
				{"pkg", longDir, "a.txt"},
				{"pkg", longerLeaf},
			},
		},
		{
			name:    "bug4b_truncated_leaf_collides_with_dir_reversed",
			flavors: []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows},
			paths: [][]string{
				{"pkg", longerLeaf},
				{"pkg", longDir, "a.txt"},
			},
		},
	}

	for _, tc := range cases {
		for _, flavor := range tc.flavors {
			t.Run(tc.name+"/"+flavor.String(), func(t *testing.T) {
				assertTorrentLayoutDisjoint(t, tc.paths, ".part", flavor)
			})
		}
	}
}

func assertTorrentLayoutDisjoint(
	t *testing.T,
	rawPaths [][]string,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) {
	t.Helper()
	meta := task.TorrentMeta{
		Name:        "pkg",
		Mode:        "multi",
		PieceLength: 16384,
		Files:       make([]task.TorrentFileMeta, len(rawPaths)),
	}
	for i, p := range rawPaths {
		meta.Files[i] = task.TorrentFileMeta{Path: p, Length: 64}
		meta.TotalLength += 64
	}
	files, err := task.BuildTorrentTaskFiles(
		meta,
		algebraic.None[option.FileSelection](),
		algebraic.None[string](),
		partSuffix,
		flavor,
	)
	if err != nil {
		t.Fatalf("BuildTorrentTaskFiles: %v", err)
	}
	if len(files) != len(rawPaths) {
		t.Fatalf("len(files) = %d, want %d", len(files), len(rawPaths))
	}

	norm := func(s string) string {
		if flavor == pathalg.LocalPathFlavorWindows {
			return strings.ToLower(s)
		}
		return s
	}

	dirs := make(map[string]struct{})
	for _, tf := range files {
		segs := tf.RelPath.DirSegments()
		for i := range segs {
			dirs[norm(strings.Join(segs[:i+1], "/"))] = struct{}{}
		}
	}
	targets := make(map[string]int, len(files))
	parts := make(map[string]int, len(files))
	for _, tf := range files {
		tKey := norm(tf.RelPath.SlashPath())
		partDest, err := tf.RelPath.WithSuffix(partSuffix)
		if err != nil {
			t.Fatalf("file %d WithSuffix(%q): %v", tf.Index, partSuffix, err)
		}
		pKey := norm(partDest.SlashPath())
		if prev, dup := targets[tKey]; dup {
			t.Fatalf("duplicate target %q between file %d and %d", tf.RelPath.SlashPath(), prev, tf.Index)
		}
		if prev, dup := parts[pKey]; dup {
			t.Fatalf("duplicate part %q between file %d and %d", partDest.SlashPath(), prev, tf.Index)
		}
		if _, hit := dirs[tKey]; hit {
			t.Fatalf("target %q collides with directory prefix", tf.RelPath.SlashPath())
		}
		if _, hit := dirs[pKey]; hit {
			t.Fatalf("part %q collides with directory prefix", partDest.SlashPath())
		}
		targets[tKey] = tf.Index
		parts[pKey] = tf.Index
	}
	for tKey, ti := range targets {
		if pi, hit := parts[tKey]; hit {
			t.Fatalf("cross-set collision: target of file %d == part of file %d (%q)", ti, pi, tKey)
		}
	}
}
