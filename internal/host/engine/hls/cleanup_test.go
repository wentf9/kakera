package hls

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

func TestHLS_CleanupTaskArtifacts(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroEng Engine
	if err := zeroEng.CleanupTaskArtifacts(context.Background(), &task.Task{}); !errors.Is(err, ErrInvalidEngine) {
		t.Fatalf("zero engine CleanupTaskArtifacts err = %v, want ErrInvalidEngine", err)
	}

	fs := osfs.NewScopedFS()
	eng := mustNewEngine(t, DefaultConfig(fs, &stubRangeFetcher{}, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	if _, ok := any(eng).(ports.TaskArtifactCleaner); !ok {
		t.Fatal("*hls.Engine must implement ports.TaskArtifactCleaner")
	}

	targetRaw := t.TempDir()
	workRaw := t.TempDir()
	targetDir := mustLocalDir(t, targetRaw)
	workDir := mustLocalDir(t, workRaw)

	gidStr := "0000000000000042"
	tk := makeHLSTask(t, gidStr, targetDir, algebraic.Some(workDir), []string{"https://example.com/live/stream.m3u8"})
	rel, err := pathalg.ParseLocalRootedDestFor("videos/ep01.mp4", fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	tk.Files = []task.TaskFile{{Index: 1, RelPath: rel, Length: task.UnknownLength, Selected: true}}

	populateTestHLSArtifacts(t, fs, workDir, gidStr, rel)
	otherFile, targetFile := createSiblingAndTargetFiles(t, workRaw, targetRaw)

	if err := eng.CleanupTaskArtifacts(context.Background(), tk); err != nil {
		t.Fatalf("CleanupTaskArtifacts: %v", err)
	}
	if err := eng.CleanupTaskArtifacts(context.Background(), tk); err != nil {
		t.Fatalf("second CleanupTaskArtifacts: %v", err)
	}

	for _, absent := range []string{
		filepath.Join(workRaw, stageDirName(gidStr)),
		filepath.Join(workRaw, "videos", ".kakera-hls-merge-"+gidStr+".tmp"),
	} {
		if _, err := os.Lstat(absent); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s to be removed, lstat err = %v", absent, err)
		}
	}
	for _, present := range []string{otherFile, targetFile} {
		if _, err := os.Lstat(present); err != nil {
			t.Fatalf("expected %s to remain, lstat err = %v", present, err)
		}
	}

	assertCleanupValidationErrors(t, eng, tk)
}

func populateTestHLSArtifacts(t *testing.T, fs ports.ScopedRootFS, workDir pathalg.LocalDir, gidStr string, rel pathalg.LocalRootedDest) {
	t.Helper()
	pl := &Playlist{
		Maps:     []MapSection{{URI: "https://example.com/init.mp4"}},
		Segments: []MediaSegment{{Index: 0, URI: "https://example.com/s0.ts"}, {Index: 1, URI: "https://example.com/s1.ts"}},
	}
	if _, err := prepareStagingDir(fs, workDir, gidStr, pl, true); err != nil {
		t.Fatalf("prepareStagingDir: %v", err)
	}
	mapDest, _ := stageMapDest(gidStr, 0, fs.LocalPathFlavor())
	seg0Dest, _ := stageSegDest(gidStr, 0, fs.LocalPathFlavor())
	seg1Dest, _ := stageSegDest(gidStr, 1, fs.LocalPathFlavor())
	for _, d := range []pathalg.LocalRootedDest{mapDest, seg0Dest, seg1Dest} {
		if err := writeStagedItemAtomic(fs, workDir, d, []byte("chunk")); err != nil {
			t.Fatalf("writeStagedItemAtomic(%s): %v", d.SlashPath(), err)
		}
	}
	mergeTmp, err := mergeTempDest(rel, gidStr)
	if err != nil {
		t.Fatalf("mergeTempDest: %v", err)
	}
	if err := fs.WithRoot(workDir, func(root ports.RootHandle) error {
		if err := root.MkdirAll(mustParentDest(t, rel), defaultDirPerm); err != nil {
			return err
		}
		return root.AtomicReplace(mergeTmp, []byte("partial-merge"), defaultFilePerm)
	}); err != nil {
		t.Fatalf("create merge temp: %v", err)
	}
}

func createSiblingAndTargetFiles(t *testing.T, workRaw, targetRaw string) (otherFile, targetFile string) {
	t.Helper()
	otherStage := filepath.Join(workRaw, ".kakera-hls-0000000000000099")
	if err := os.MkdirAll(otherStage, 0o755); err != nil {
		t.Fatal(err)
	}
	otherFile = filepath.Join(otherStage, "index.txt")
	if err := os.WriteFile(otherFile, []byte("maps=0\nsegments=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	targetFile = filepath.Join(targetRaw, "videos", "ep01.mp4")
	if err := os.MkdirAll(filepath.Dir(targetFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(targetFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	return otherFile, targetFile
}

func assertCleanupValidationErrors(t *testing.T, eng *Engine, tk *task.Task) {
	t.Helper()
	var nilCtx context.Context
	if err := eng.CleanupTaskArtifacts(nilCtx, tk); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("nil ctx err = %v, want ErrInvalidArgument", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := eng.CleanupTaskArtifacts(canceledCtx, tk); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}
	badProto := tk.Clone()
	badProto.Protocol = task.ProtocolHTTP
	if err := eng.CleanupTaskArtifacts(context.Background(), &badProto); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("wrong protocol err = %v, want ErrInvalidArgument", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	if err := eng.CleanupTaskArtifacts(context.Background(), tk); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("closed engine err = %v, want ErrEngineClosed", err)
	}
}

func TestHLS_CleanupTaskArtifacts_RejectsSymlinkEscape(t *testing.T) {
	defer goleak.VerifyNone(t)

	fs := osfs.NewScopedFS()
	eng := mustNewEngine(t, DefaultConfig(fs, &stubRangeFetcher{}, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	outsideRaw := t.TempDir()
	outsideFile := filepath.Join(outsideRaw, "victim.txt")
	if err := os.WriteFile(outsideFile, []byte("do-not-delete"), 0o644); err != nil {
		t.Fatal(err)
	}
	workRaw := t.TempDir()
	gidStr := "0000000000000077"
	linkPath := filepath.Join(workRaw, stageDirName(gidStr))
	if err := os.Symlink(outsideRaw, linkPath); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	workDir := mustLocalDir(t, workRaw)
	tk := makeHLSTask(t, gidStr, workDir, algebraic.None[pathalg.LocalDir](), []string{"https://example.com/a.m3u8"})
	if err := eng.CleanupTaskArtifacts(context.Background(), tk); !errors.Is(err, ports.ErrPathEscape) {
		t.Fatalf("symlink staging dir err = %v, want ErrPathEscape", err)
	}
	if _, err := os.Lstat(outsideFile); err != nil {
		t.Fatalf("outside victim file was affected: %v", err)
	}
}

type stubRangeFetcher struct{}

func (stubRangeFetcher) Probe(context.Context, []string, ports.FetchOptions) (ports.ResourceMeta, error) {
	return ports.ResourceMeta{}, ports.ErrFatalRemote
}

func (stubRangeFetcher) FetchRange(context.Context, string, int64, int64, ports.FetchOptions) (io.ReadCloser, error) {
	return nil, ports.ErrFatalRemote
}

func mustParentDest(t *testing.T, rel pathalg.LocalRootedDest) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.LocalRootedDestFromComponentsFor(rel.Flavor(), rel.DirSegments()...)
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor: %v", err)
	}
	return d
}
