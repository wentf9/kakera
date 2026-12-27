package scheduler_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/scheduler"
	"github.com/wentf9/kakera/core/internal/sim"
	"github.com/wentf9/kakera/core/ports"
)

func makeFinalizerTask(
	t *testing.T,
	id task.TaskID,
	tempDir algebraic.Option[pathalg.LocalDir],
	targetDir pathalg.LocalDir,
	files ...task.TaskFile,
) *task.Task {
	t.Helper()
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		t.Fatalf("GIDFromTaskID: %v", err)
	}
	now := time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC)
	return &task.Task{
		ID:         id,
		GID:        gid,
		Protocol:   task.ProtocolHTTP,
		State:      task.StateFinalizing,
		QueueOrder: 1,
		Name:       "sample.bin",
		URIs:       []string{"https://example.com/sample.bin"},
		TempDir:    tempDir,
		TargetDir:  targetDir,
		Files:      files,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
}

func defaultEffectiveOpts(t *testing.T) option.EffectiveTaskOptions {
	t.Helper()
	eff, err := option.ResolveEffectiveOptions(
		option.TaskOptionLayer{},
		option.TaskOptionLayer{},
		option.GlobalOptionLayer{},
		option.GlobalOptionLayer{},
		option.GlobalOptionLayer{},
	)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	return eff
}

func TestFinalizer_SameVolumeAtomicRename(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewManualClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	tempDir := mustDir(t, "/data/tmp", pathalg.LocalPathFlavorPOSIX)
	targetDir := mustDir(t, "/data/out", pathalg.LocalPathFlavorPOSIX)
	rel := mustDest(t, "nested/dir/movie.mkv", pathalg.LocalPathFlavorPOSIX)
	partRel, err := rel.WithSuffix(".part")
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("same-volume-movie-bytes-1234567890")
	writeDurableFile(t, fs, tempDir, partRel, payload)

	tk := makeFinalizerTask(t, 100, algebraic.Some(tempDir), targetDir, task.TaskFile{
		Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true,
	})
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}

	fin, err := scheduler.NewFinalizer(fs, repo, clk, ".part")
	if err != nil {
		t.Fatal(err)
	}
	res, err := fin.Finalize(ctx, tk, defaultEffectiveOpts(t))
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}
	if len(res.CleanupParts) != 0 {
		t.Fatalf("same-volume rename should have 0 leftover cleanup parts, got %v", res.CleanupParts)
	}
	if len(res.FinalFiles) != 1 || !res.FinalFiles[0].RelPath.Equal(rel) {
		t.Fatalf("FinalFiles = %+v, want %s", res.FinalFiles, rel)
	}

	stored, err := repo.GetTask(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.FinalizingPhase != task.FinalizingPhaseCommitted {
		t.Fatalf("FinalizingPhase = %q, want committed", stored.FinalizingPhase)
	}
	assertFileExists(t, fs, tempDir, partRel, false)
	got := readFileMust(t, fs, targetDir, rel)
	if !bytes.Equal(got, payload) {
		t.Fatalf("target payload mismatch: got %q", got)
	}
}

func TestFinalizer_CrossVolumeCopySyncRenameAndDeferredPartCleanup(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewManualClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
	targetDir := mustDir(t, "/hdd/media", pathalg.LocalPathFlavorPOSIX)
	fs.SetVolume(tempDir, "ssd")
	fs.SetVolume(targetDir, "hdd")

	rel := mustDest(t, "archive.iso", pathalg.LocalPathFlavorPOSIX)
	partRel, _ := rel.WithSuffix(".part")
	payload := make([]byte, 200*1024)
	sim.FillDeterministic(42, 0, payload)
	writeDurableFile(t, fs, tempDir, partRel, payload)

	tk := makeFinalizerTask(t, 200, algebraic.Some(tempDir), targetDir, task.TaskFile{
		Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true,
	})
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}

	fin, err := scheduler.NewFinalizer(fs, repo, clk, ".part")
	if err != nil {
		t.Fatal(err)
	}
	res, err := fin.Finalize(ctx, tk, defaultEffectiveOpts(t))
	if err != nil {
		t.Fatalf("Finalize cross-volume: %v", err)
	}
	if len(res.CleanupParts) != 1 || !res.CleanupParts[0].Equal(partRel) {
		t.Fatalf("CleanupParts = %v, want [%s]", res.CleanupParts, partRel)
	}

	assertFileExists(t, fs, tempDir, partRel, true)
	fs.CrashAndReopen()
	if got := readFileMust(t, fs, targetDir, rel); !bytes.Equal(got, payload) {
		t.Fatal("cross-volume target file did not survive power loss durably")
	}

	if err := fin.CleanupSourceParts(tempDir, res.CleanupParts); err != nil {
		t.Fatalf("CleanupSourceParts: %v", err)
	}
	assertFileExists(t, fs, tempDir, partRel, false)
}

func TestFinalizer_ConflictPolicies(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewManualClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	targetDir := mustDir(t, "/downloads", pathalg.LocalPathFlavorPOSIX)
	rel := mustDest(t, "report.pdf", pathalg.LocalPathFlavorPOSIX)
	partRel, _ := rel.WithSuffix(".part")

	t.Run("AutoFileRenaming", func(t *testing.T) {
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		writeDurableFile(t, fs, targetDir, rel, []byte("original-0"))
		writeDurableFile(t, fs, targetDir, mustDest(t, "report (1).pdf", pathalg.LocalPathFlavorPOSIX), []byte("original-1"))
		writeDurableFile(t, fs, targetDir, partRel, []byte("new-download"))

		tk := makeFinalizerTask(t, 301, algebraic.None[pathalg.LocalDir](), targetDir, task.TaskFile{
			Index: 1, RelPath: rel, Length: 12, CompletedLength: 12, Selected: true,
		})
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}
		fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
		opts := defaultEffectiveOpts(t)
		opts.AutoFileRenaming = true
		opts.AllowOverwrite = false

		res, err := fin.Finalize(ctx, tk, opts)
		if err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		wantDest := mustDest(t, "report (2).pdf", pathalg.LocalPathFlavorPOSIX)
		if !res.FinalFiles[0].RelPath.Equal(wantDest) {
			t.Fatalf("resolved path = %s, want %s", res.FinalFiles[0].RelPath, wantDest)
		}
		if got := readFileMust(t, fs, targetDir, wantDest); string(got) != "new-download" {
			t.Fatalf("renamed file bytes = %q", got)
		}
		if got := readFileMust(t, fs, targetDir, rel); string(got) != "original-0" {
			t.Fatalf("existing file was overwritten: %q", got)
		}
	})

	t.Run("AllowOverwrite", func(t *testing.T) {
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		writeDurableFile(t, fs, targetDir, rel, []byte("old-content"))
		writeDurableFile(t, fs, targetDir, partRel, []byte("fresh-content"))

		tk := makeFinalizerTask(t, 302, algebraic.None[pathalg.LocalDir](), targetDir, task.TaskFile{
			Index: 1, RelPath: rel, Length: 13, CompletedLength: 13, Selected: true,
		})
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}
		fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
		opts := defaultEffectiveOpts(t)
		opts.AllowOverwrite = true
		opts.AutoFileRenaming = false

		res, err := fin.Finalize(ctx, tk, opts)
		if err != nil {
			t.Fatalf("Finalize: %v", err)
		}
		if !res.FinalFiles[0].RelPath.Equal(rel) {
			t.Fatalf("expected overwrite at %s, got %s", rel, res.FinalFiles[0].RelPath)
		}
		if got := readFileMust(t, fs, targetDir, rel); string(got) != "fresh-content" {
			t.Fatalf("overwritten bytes = %q", got)
		}
	})

	t.Run("ConflictError", func(t *testing.T) {
		fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
		repo := sim.NewSimTaskRepo()
		defer func() { _ = repo.Close() }()

		writeDurableFile(t, fs, targetDir, rel, []byte("keep-me"))
		writeDurableFile(t, fs, targetDir, partRel, []byte("blocked"))

		tk := makeFinalizerTask(t, 303, algebraic.None[pathalg.LocalDir](), targetDir, task.TaskFile{
			Index: 1, RelPath: rel, Length: 7, CompletedLength: 7, Selected: true,
		})
		if err := repo.CreateTask(ctx, tk); err != nil {
			t.Fatal(err)
		}
		fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
		opts := defaultEffectiveOpts(t)
		opts.AllowOverwrite = false
		opts.AutoFileRenaming = false

		_, err := fin.Finalize(ctx, tk, opts)
		if !errors.Is(err, scheduler.ErrFileConflict) {
			t.Fatalf("err = %v, want ErrFileConflict", err)
		}
		assertFileExists(t, fs, targetDir, partRel, true)
		if got := readFileMust(t, fs, targetDir, rel); string(got) != "keep-me" {
			t.Fatalf("existing file mutated: %q", got)
		}
	})
}

func TestFinalizer_ChecksumAlgorithmsAndMismatch(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	fs := sim.NewSimScopedFS(pathalg.LocalPathFlavorPOSIX)
	dir := mustDir(t, "/work", pathalg.LocalPathFlavorPOSIX)
	rel := mustDest(t, "bundle.tar", pathalg.LocalPathFlavorPOSIX)
	partRel, _ := rel.WithSuffix(".part")
	payload := []byte("integrity-check-payload-data-for-md5-sha1-sha256")
	writeDurableFile(t, fs, dir, partRel, payload)

	tk := makeFinalizerTask(t, 400, algebraic.None[pathalg.LocalDir](), dir, task.TaskFile{
		Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true,
	})

	md5Sum := md5.Sum(payload)
	sha1Sum := sha1.Sum(payload)
	sha256Sum := sha256.Sum256(payload)
	validSpecs := []string{
		"md5=" + hex.EncodeToString(md5Sum[:]),
		"sha-1=" + hex.EncodeToString(sha1Sum[:]),
		"sha-256=" + hex.EncodeToString(sha256Sum[:]),
	}
	for _, spec := range validSpecs {
		if err := scheduler.VerifyTaskChecksum(ctx, fs, ".part", tk, mustChecksum(t, spec)); err != nil {
			t.Fatalf("VerifyTaskChecksum(%s): %v", spec, err)
		}
	}

	wrong := mustChecksum(t, "sha-256=0000000000000000000000000000000000000000000000000000000000000000")
	if err := scheduler.VerifyTaskChecksum(ctx, fs, ".part", tk, wrong); !errors.Is(err, scheduler.ErrChecksumMismatch) {
		t.Fatalf("VerifyTaskChecksum(wrong) = %v, want ErrChecksumMismatch", err)
	}

	rel2 := mustDest(t, "second.tar", pathalg.LocalPathFlavorPOSIX)
	multiNonBT := makeFinalizerTask(t, 401, algebraic.None[pathalg.LocalDir](), dir,
		task.TaskFile{Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true},
		task.TaskFile{Index: 2, RelPath: rel2, Length: 16, Selected: false},
	)
	multiNonBT.Protocol = task.ProtocolS3
	if err := scheduler.VerifyTaskChecksum(ctx, fs, ".part", multiNonBT, mustChecksum(t, validSpecs[2])); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("VerifyTaskChecksum(multi-file S3) = %v, want ErrInvalidOption", err)
	}

	multiBT := makeFinalizerTask(t, 402, algebraic.None[pathalg.LocalDir](), dir,
		task.TaskFile{Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true},
		task.TaskFile{Index: 2, RelPath: rel2, Length: 16, CompletedLength: 16, Selected: true},
	)
	multiBT.Protocol = task.ProtocolBitTorrent
	if err := scheduler.VerifyTaskChecksum(ctx, fs, ".part", multiBT, mustChecksum(t, validSpecs[2])); !errors.Is(err, scheduler.ErrInvalidOption) {
		t.Fatalf("VerifyTaskChecksum(multi-selected BT) = %v, want ErrInvalidOption", err)
	}
}

func TestFinalizer_CrossVolumeInsufficientSpaceCleansStaging(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewManualClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
	targetDir := mustDir(t, "/tiny/out", pathalg.LocalPathFlavorPOSIX)
	fs.SetVolume(tempDir, "ssd")
	fs.SetVolume(targetDir, "tiny")
	fs.SetAvailableSpace("tiny", 1024)

	rel := mustDest(t, "large.bin", pathalg.LocalPathFlavorPOSIX)
	partRel, _ := rel.WithSuffix(".part")
	payload := make([]byte, 8192)
	sim.FillDeterministic(7, 0, payload)
	writeDurableFile(t, fs, tempDir, partRel, payload)

	tk := makeFinalizerTask(t, 500, algebraic.Some(tempDir), targetDir, task.TaskFile{
		Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true,
	})
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}

	fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
	_, err := fin.Finalize(ctx, tk, defaultEffectiveOpts(t))
	if !errors.Is(err, ports.ErrInsufficientSpace) {
		t.Fatalf("Finalize(ENOSPC) = %v, want ErrInsufficientSpace", err)
	}
	assertFileExists(t, fs, tempDir, partRel, true)
	assertFileExists(t, fs, targetDir, rel, false)
	stageDest := mustDest(t, ".kakera-stage-"+tk.GID.String()+"-1.tmp", pathalg.LocalPathFlavorPOSIX)
	assertFileExists(t, fs, targetDir, stageDest, false)
}

func TestFinalizer_CrossVolumeCancelCleansStaging(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewManualClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
	targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
	fs.SetVolume(tempDir, "ssd")
	fs.SetVolume(targetDir, "hdd")

	rel := mustDest(t, "cancel.bin", pathalg.LocalPathFlavorPOSIX)
	partRel, _ := rel.WithSuffix(".part")
	payload := make([]byte, 128*1024)
	sim.FillDeterministic(11, 0, payload)
	writeDurableFile(t, fs, tempDir, partRel, payload)

	tk := makeFinalizerTask(t, 501, algebraic.Some(tempDir), targetDir, task.TaskFile{
		Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true,
	})
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}

	finCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	fs.SetFaultHook(func(op sim.FSOp, dir pathalg.LocalDir, _ pathalg.LocalRootedDest) error {
		if op == sim.FSOpWriteAt && dir.Equal(targetDir) {
			cancel()
		}
		return nil
	})

	fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
	if _, err := fin.Finalize(finCtx, tk, defaultEffectiveOpts(t)); !errors.Is(err, context.Canceled) {
		t.Fatalf("Finalize(canceled) = %v, want context.Canceled", err)
	}
	stageDest := mustDest(t, ".kakera-stage-"+tk.GID.String()+"-1.tmp", pathalg.LocalPathFlavorPOSIX)
	assertFileExists(t, fs, tempDir, partRel, true)
	assertFileExists(t, fs, targetDir, rel, false)
	assertFileExists(t, fs, targetDir, stageDest, false)
}

func TestFinalizer_WindowsFlavorMultiFile(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewManualClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorWindows, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	tempDir := mustDir(t, `C:\Temp`, pathalg.LocalPathFlavorWindows)
	targetDir := mustDir(t, `D:\Downloads`, pathalg.LocalPathFlavorWindows)
	fs.SetVolume(tempDir, "volC")
	fs.SetVolume(targetDir, "volD")

	f1 := mustDest(t, `pack\a.txt`, pathalg.LocalPathFlavorWindows)
	f2 := mustDest(t, `pack\skip.txt`, pathalg.LocalPathFlavorWindows)
	f3 := mustDest(t, `pack\b.txt`, pathalg.LocalPathFlavorWindows)
	f1Part, _ := f1.WithSuffix(".part")
	f3Part, _ := f3.WithSuffix(".part")

	writeDurableFile(t, fs, tempDir, f1Part, []byte("file-a"))
	writeDurableFile(t, fs, tempDir, f3Part, []byte("file-b"))

	tk := makeFinalizerTask(t, 600, algebraic.Some(tempDir), targetDir,
		task.TaskFile{Index: 1, RelPath: f1, Length: 6, CompletedLength: 6, Selected: true},
		task.TaskFile{Index: 2, RelPath: f2, Length: 9, CompletedLength: 0, Selected: false},
		task.TaskFile{Index: 3, RelPath: f3, Length: 6, CompletedLength: 6, Selected: true},
	)
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}

	fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
	res, err := fin.Finalize(ctx, tk, defaultEffectiveOpts(t))
	if err != nil {
		t.Fatalf("Finalize Windows multi-file: %v", err)
	}
	if len(res.CleanupParts) != 2 {
		t.Fatalf("CleanupParts len = %d, want 2", len(res.CleanupParts))
	}
	if string(readFileMust(t, fs, targetDir, f1)) != "file-a" || string(readFileMust(t, fs, targetDir, f3)) != "file-b" {
		t.Fatal("Windows multi-file contents mismatch")
	}
	assertFileExists(t, fs, targetDir, f2, false)
}

func TestFinalizer_Step0PersistsResolvedRelPathAndIsIdempotent(t *testing.T) {
	defer goleak.VerifyNone(t)
	t.Run("PersistsResolvedFilesAtStep0Copying", testFinalizerStep0PersistsAtCopying)
	t.Run("IdempotentAfterWorkDirRenameBeforeStep0Persist", testFinalizerStep0IdempotentAfterPartRename)
}

func testFinalizerStep0PersistsAtCopying(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewManualClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
	targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	fs.SetVolume(tempDir, "ssd")
	fs.SetVolume(targetDir, "hdd")
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	rel := mustDest(t, "fin-7.bin", pathalg.LocalPathFlavorPOSIX)
	partRel, _ := rel.WithSuffix(".part")
	writeDurableFile(t, fs, targetDir, rel, []byte("pre-existing"))
	writeDurableFile(t, fs, tempDir, partRel, []byte("downloaded"))

	tk := makeFinalizerTask(t, 701, algebraic.Some(tempDir), targetDir, task.TaskFile{
		Index: 1, RelPath: rel, Length: 10, CompletedLength: 10, Selected: true,
	})
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}

	boom := errors.New("simulated crash before committed")
	repo.SetFaultHook(func(op sim.RepoOp) error {
		if op == sim.RepoOpUpdateFinalizingPhase {
			return boom
		}
		return nil
	})

	fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
	opts := defaultEffectiveOpts(t)
	opts.AutoFileRenaming = true
	opts.AllowOverwrite = false

	res, err := fin.Finalize(ctx, tk, opts)
	if !errors.Is(err, boom) {
		t.Fatalf("Finalize err = %v, want boom", err)
	}
	wantResolved := mustDest(t, "fin-7 (1).bin", pathalg.LocalPathFlavorPOSIX)
	wantStep0Part := mustDest(t, ".kakera-part-"+tk.GID.String()+"-1.part", pathalg.LocalPathFlavorPOSIX)
	if len(res.FinalFiles) != 1 || !res.FinalFiles[0].RelPath.Equal(wantResolved) {
		t.Fatalf("partial res.FinalFiles = %+v, want %s", res.FinalFiles, wantResolved)
	}
	repo.SetFaultHook(nil)
	stored, err := repo.GetTask(ctx, tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.FinalizingPhase != task.FinalizingPhaseCopying {
		t.Fatalf("stored.FinalizingPhase = %q, want copying", stored.FinalizingPhase)
	}
	if len(stored.Files) != 1 || !stored.Files[0].RelPath.Equal(wantResolved) {
		t.Fatalf("stored.Files = %+v, want %s", stored.Files, wantResolved)
	}
	assertFileExists(t, fs, tempDir, partRel, false)
	assertFileExists(t, fs, tempDir, wantStep0Part, true)
	if got := string(readFileMust(t, fs, targetDir, rel)); got != "pre-existing" {
		t.Fatalf("pre-existing file overwritten: %q", got)
	}
	if got := string(readFileMust(t, fs, targetDir, wantResolved)); got != "downloaded" {
		t.Fatalf("resolved file content = %q, want downloaded", got)
	}
}

func testFinalizerStep0IdempotentAfterPartRename(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewManualClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
	targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	fs.SetVolume(tempDir, "ssd")
	fs.SetVolume(targetDir, "hdd")
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	rel := mustDest(t, "fin-7.bin", pathalg.LocalPathFlavorPOSIX)
	wantResolved := mustDest(t, "fin-7 (1).bin", pathalg.LocalPathFlavorPOSIX)
	wantPart, _ := wantResolved.WithSuffix(".part")
	writeDurableFile(t, fs, targetDir, rel, []byte("pre-existing"))
	writeDurableFile(t, fs, tempDir, wantPart, []byte("downloaded"))

	tk := makeFinalizerTask(t, 702, algebraic.Some(tempDir), targetDir, task.TaskFile{
		Index: 1, RelPath: rel, Length: 10, CompletedLength: 10, Selected: true,
	})
	tk.FinalizingPhase = task.FinalizingPhaseNone
	if err := repo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}

	fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
	opts := defaultEffectiveOpts(t)
	opts.AutoFileRenaming = true
	opts.AllowOverwrite = false

	res, err := fin.Finalize(ctx, tk, opts)
	if err != nil {
		t.Fatalf("Finalize idempotent Step 0: %v", err)
	}
	if len(res.FinalFiles) != 1 || !res.FinalFiles[0].RelPath.Equal(wantResolved) {
		t.Fatalf("FinalFiles = %+v, want %s", res.FinalFiles, wantResolved)
	}
	if got := string(readFileMust(t, fs, targetDir, wantResolved)); got != "downloaded" {
		t.Fatalf("resolved file content = %q", got)
	}
	if got := string(readFileMust(t, fs, targetDir, rel)); got != "pre-existing" {
		t.Fatalf("pre-existing file overwritten: %q", got)
	}
}

func TestFinalizer_CopyingPhaseSkipsConflictResolutionOnCrossVolumeRetry(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sim.NewManualClock(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC))
	tempDir := mustDir(t, "/ssd/tmp", pathalg.LocalPathFlavorPOSIX)
	targetDir := mustDir(t, "/hdd/out", pathalg.LocalPathFlavorPOSIX)

	cases := []struct {
		name             string
		autoFileRenaming bool
	}{
		{name: "NoOverwriteNoAutoRename", autoFileRenaming: false},
		{name: "AutoRenameNoDuplicate", autoFileRenaming: true},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
			fs.SetVolume(tempDir, "ssd")
			fs.SetVolume(targetDir, "hdd")
			repo := sim.NewSimTaskRepo()
			defer func() { _ = repo.Close() }()

			rel := mustDest(t, "fin-6.bin", pathalg.LocalPathFlavorPOSIX)
			partRel, _ := rel.WithSuffix(".part")
			dupRel := mustDest(t, "fin-6 (1).bin", pathalg.LocalPathFlavorPOSIX)
			payload := []byte("cross-volume-committed-before-phase-persist")
			writeDurableFile(t, fs, tempDir, partRel, payload)
			writeDurableFile(t, fs, targetDir, rel, payload)

			tk := makeFinalizerTask(t, task.TaskID(710+i), algebraic.Some(tempDir), targetDir, task.TaskFile{
				Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true,
			})
			tk.FinalizingPhase = task.FinalizingPhaseCopying
			if err := repo.CreateTask(ctx, tk); err != nil {
				t.Fatal(err)
			}

			fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
			opts := defaultEffectiveOpts(t)
			opts.AllowOverwrite = false
			opts.AutoFileRenaming = tc.autoFileRenaming

			res, err := fin.Finalize(ctx, tk, opts)
			if err != nil {
				t.Fatalf("Finalize Copying retry failed: %v", err)
			}
			if len(res.FinalFiles) != 1 || !res.FinalFiles[0].RelPath.Equal(rel) {
				t.Fatalf("FinalFiles = %+v, want %s", res.FinalFiles, rel)
			}
			assertFileExists(t, fs, targetDir, dupRel, false)
			if got := readFileMust(t, fs, targetDir, rel); !bytes.Equal(got, payload) {
				t.Fatalf("target bytes mismatch")
			}
			if len(res.CleanupParts) != 1 || !res.CleanupParts[0].Equal(partRel) {
				t.Fatalf("CleanupParts = %v, want [%s]", res.CleanupParts, partRel)
			}
		})
	}
}

type step2ErrTaskRepo struct {
	ports.TaskRepo
	err error
}

func (r *step2ErrTaskRepo) UpdateFinalizingPhase(
	ctx context.Context,
	id task.TaskID,
	phase task.FinalizingPhase,
	now time.Time,
) error {
	if phase == task.FinalizingPhaseCommitted {
		return r.err
	}
	return r.TaskRepo.UpdateFinalizingPhase(ctx, id, phase, now)
}

func TestFinalizer_Step2ErrorOmitsCleanupParts(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := t.Context()
	clk := sim.NewManualClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
	tempDir := mustDir(t, "/tmp/dl", pathalg.LocalPathFlavorPOSIX)
	targetDir := mustDir(t, "/mnt/out", pathalg.LocalPathFlavorPOSIX)

	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	fs.SetVolume(tempDir, "ssd")
	fs.SetVolume(targetDir, "hdd")
	baseRepo := sim.NewSimTaskRepo()
	defer func() { _ = baseRepo.Close() }()
	repo := &step2ErrTaskRepo{TaskRepo: baseRepo, err: errors.New("step2 db error")}

	rel := mustDest(t, "step2-err.bin", pathalg.LocalPathFlavorPOSIX)
	partRel, _ := rel.WithSuffix(".part")
	payload := []byte("cross-volume-payload")
	writeDurableFile(t, fs, tempDir, partRel, payload)

	tk := makeFinalizerTask(t, task.TaskID(720), algebraic.Some(tempDir), targetDir, task.TaskFile{
		Index: 1, RelPath: rel, Length: int64(len(payload)), CompletedLength: int64(len(payload)), Selected: true,
	})
	if err := baseRepo.CreateTask(ctx, tk); err != nil {
		t.Fatal(err)
	}

	fin, _ := scheduler.NewFinalizer(fs, repo, clk, ".part")
	res, err := fin.Finalize(ctx, tk, defaultEffectiveOpts(t))
	if err == nil {
		t.Fatal("expected Step 2 error from Finalize")
	}
	if len(res.CleanupParts) != 0 {
		t.Fatalf("standalone Finalize returned CleanupParts=%v on Step 2 error, want empty", res.CleanupParts)
	}
	assertFileExists(t, fs, tempDir, partRel, true)
}

func TestFinalizer_ClaimedSnapshotsExcludeSelfAndCopy(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := sim.NewManualClock(time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC))
	tempDir := mustDir(t, "/tmp/dl", pathalg.LocalPathFlavorPOSIX)
	targetDir := mustDir(t, "/mnt/out", pathalg.LocalPathFlavorPOSIX)
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	fin, err := scheduler.NewFinalizer(fs, repo, clk, ".part")
	if err != nil {
		t.Fatal(err)
	}
	var nilFin *scheduler.Finalizer
	if got := nilFin.ClaimedTargetsSnapshot(1); got != nil {
		t.Fatalf("nil ClaimedTargetsSnapshot = %v, want nil", got)
	}
	if got := nilFin.ClaimedPartsSnapshot(1); got != nil {
		t.Fatalf("nil ClaimedPartsSnapshot = %v, want nil", got)
	}

	sharedRel := mustDest(t, "shared.bin", pathalg.LocalPathFlavorPOSIX)
	otherRel := mustDest(t, "other.bin", pathalg.LocalPathFlavorPOSIX)
	t1 := makeFinalizerTask(t, task.TaskID(801), algebraic.Some(tempDir), targetDir, task.TaskFile{
		Index: 1, RelPath: sharedRel, Length: 4, Selected: true,
	})
	t2 := makeFinalizerTask(t, task.TaskID(802), algebraic.Some(tempDir), targetDir, task.TaskFile{
		Index: 1, RelPath: sharedRel, Length: 4, Selected: true,
	}, task.TaskFile{
		Index: 2, RelPath: otherRel, Length: 4, Selected: true,
	})

	fin.ReserveTaskSlots(t1)
	if got := fin.ClaimedTargetsSnapshot(t1.ID); len(got) != 0 {
		t.Fatalf("ClaimedTargetsSnapshot(t1) = %v, want empty when only t1 holds slot", got)
	}
	if got := fin.ClaimedPartsSnapshot(t1.ID); len(got) != 0 {
		t.Fatalf("ClaimedPartsSnapshot(t1) = %v, want empty when only t1 holds part", got)
	}
	if got := fin.ClaimedTargetsSnapshot(t2.ID); len(got) != 1 {
		t.Fatalf("ClaimedTargetsSnapshot(t2) len = %d, want 1", len(got))
	}
	if got := fin.ClaimedPartsSnapshot(t2.ID); len(got) != 2 {
		t.Fatalf("ClaimedPartsSnapshot(t2) len = %d, want 2", len(got))
	}

	fin.ReserveTaskSlots(t2)
	snapTargets := fin.ClaimedTargetsSnapshot(t1.ID)
	if len(snapTargets) != 2 {
		t.Fatalf("ClaimedTargetsSnapshot(t1) len = %d, want 2", len(snapTargets))
	}
	clear(snapTargets)
	if got := fin.ClaimedTargetsSnapshot(t1.ID); len(got) != 2 {
		t.Fatalf("mutating snapshot affected Finalizer state: len = %d, want 2", len(got))
	}

	fin.ReleaseTaskSlots(t2.ID)
	if got := fin.ClaimedTargetsSnapshot(t1.ID); len(got) != 0 {
		t.Fatalf("after releasing t2, ClaimedTargetsSnapshot(t1) len = %d, want 0", len(got))
	}
	fin.ReleaseTaskSlots(t1.ID)
	if got := fin.ClaimedPartsSnapshot(t2.ID); len(got) != 0 {
		t.Fatalf("after releasing t1, ClaimedPartsSnapshot(t2) len = %d, want 0", len(got))
	}
}

func TestFinalizer_LegacyConflictRecoveryDoesNotHijackFinalizedVerifyingBTPart(t *testing.T) {
	defer goleak.VerifyNone(t)
	cases := []struct {
		name              string
		separateWorkDir   bool
		seedSiblingLegacy bool
	}{
		{
			name:              "SharedWorkDirRejectsMissingOwnPart",
			separateWorkDir:   true,
			seedSiblingLegacy: false,
		},
		{
			name:              "SharedWorkDirSkipsBTPartAndRecoversOwnLegacyPart",
			separateWorkDir:   true,
			seedSiblingLegacy: true,
		},
		{
			name:              "SameTargetAndWorkDirRejectsMissingOwnPart",
			separateWorkDir:   false,
			seedSiblingLegacy: false,
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runFinalizerVerifyingBTNoHijackCase(t, task.TaskID(900+i*2), tc.separateWorkDir, tc.seedSiblingLegacy)
		})
	}
}

func runFinalizerVerifyingBTNoHijackCase(
	t *testing.T,
	baseID task.TaskID,
	separateWorkDir bool,
	seedSiblingLegacy bool,
) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, time.September, 2, 0, 0, 0, 0, time.UTC)
	doneTime := time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)
	clk := sim.NewManualClock(now)
	fs := sim.NewSimScopedFSWithClock(pathalg.LocalPathFlavorPOSIX, clk)
	repo := sim.NewSimTaskRepo()
	defer func() { _ = repo.Close() }()

	targetDir := mustDir(t, "/shared/out", pathalg.LocalPathFlavorPOSIX)
	workDir := targetDir
	tempOpt := algebraic.None[pathalg.LocalDir]()
	if separateWorkDir {
		workDir = mustDir(t, "/shared/work", pathalg.LocalPathFlavorPOSIX)
		tempOpt = algebraic.Some(workDir)
	}

	origRel := mustDest(t, "foo.bin", pathalg.LocalPathFlavorPOSIX)
	btRel := mustDest(t, "foo (1).bin", pathalg.LocalPathFlavorPOSIX)
	btPartRel := mustDest(t, "foo (1).bin.part", pathalg.LocalPathFlavorPOSIX)
	siblingLegacyRel := mustDest(t, "foo (2).bin", pathalg.LocalPathFlavorPOSIX)
	siblingLegacyPartRel := mustDest(t, "foo (2).bin.part", pathalg.LocalPathFlavorPOSIX)

	btStagedPayload := []byte("bt-repair-staged-part-data")
	siblingLegacyPayload := []byte("sibling-legacy-conflict-data")
	writeDurableFile(t, fs, targetDir, origRel, []byte("pre-existing-foo"))
	writeDurableFile(t, fs, workDir, btPartRel, btStagedPayload)
	if seedSiblingLegacy {
		writeDurableFile(t, fs, workDir, siblingLegacyPartRel, siblingLegacyPayload)
	}

	btTask := makeFinalizerTask(t, baseID, tempOpt, targetDir, task.TaskFile{
		Index: 1, RelPath: btRel, Length: int64(len(btStagedPayload)), CompletedLength: int64(len(btStagedPayload)), Selected: true,
	})
	btTask.Protocol = task.ProtocolBitTorrent
	btTask.State = task.StateVerifying
	btTask.CompletedAt = algebraic.Some(doneTime)
	if err := repo.CreateTask(ctx, btTask); err != nil {
		t.Fatal(err)
	}

	sibling := makeFinalizerTask(t, baseID+1, tempOpt, targetDir, task.TaskFile{
		Index: 1, RelPath: origRel, Length: int64(len(siblingLegacyPayload)), CompletedLength: int64(len(siblingLegacyPayload)), Selected: true,
	})
	sibling.FinalizingPhase = task.FinalizingPhaseNone
	if err := repo.CreateTask(ctx, sibling); err != nil {
		t.Fatal(err)
	}

	fin, err := scheduler.NewFinalizer(fs, repo, clk, ".part")
	if err != nil {
		t.Fatal(err)
	}
	opts := defaultEffectiveOpts(t)
	opts.AutoFileRenaming = true
	opts.AllowOverwrite = false

	res, finErr := fin.Finalize(ctx, sibling, opts)
	assertVerifyingBTNoHijackOutcome(t, fs, targetDir, workDir, origRel, btRel, btPartRel, siblingLegacyRel, btStagedPayload, siblingLegacyPayload, seedSiblingLegacy, res, finErr)
}

func assertVerifyingBTNoHijackOutcome(
	t *testing.T,
	fs *sim.SimScopedFS,
	targetDir, workDir pathalg.LocalDir,
	origRel, btRel, btPartRel, siblingLegacyRel pathalg.LocalRootedDest,
	btStagedPayload, siblingLegacyPayload []byte,
	seedSiblingLegacy bool,
	res scheduler.FinalizeResult,
	finErr error,
) {
	t.Helper()
	if !seedSiblingLegacy {
		if !errors.Is(finErr, ports.ErrNotFound) {
			t.Fatalf("Finalize err = %v, want ErrNotFound (must not hijack finalized StateVerifying BT part)", finErr)
		}
	} else {
		if finErr != nil {
			t.Fatalf("Finalize with own legacy part failed: %v", finErr)
		}
		if len(res.FinalFiles) != 1 || !res.FinalFiles[0].RelPath.Equal(siblingLegacyRel) {
			t.Fatalf("FinalFiles = %+v, want %s", res.FinalFiles, siblingLegacyRel)
		}
		if got := readFileMust(t, fs, targetDir, siblingLegacyRel); !bytes.Equal(got, siblingLegacyPayload) {
			t.Fatalf("sibling target payload = %q, want %q", got, siblingLegacyPayload)
		}
	}

	assertFileExists(t, fs, workDir, btPartRel, true)
	if got := readFileMust(t, fs, workDir, btPartRel); !bytes.Equal(got, btStagedPayload) {
		t.Fatalf("verifying BT staged .part mutated: got %q, want %q", got, btStagedPayload)
	}
	assertFileExists(t, fs, targetDir, btRel, false)
	if got := string(readFileMust(t, fs, targetDir, origRel)); got != "pre-existing-foo" {
		t.Fatalf("pre-existing target mutated: got %q", got)
	}
}
