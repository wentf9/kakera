package sqlite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"go.uber.org/goleak"
)

func withLeakCheck(t *testing.T) {
	t.Helper()
	opt := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, opt) })
}

func openTestStore(t *testing.T, dirPath string, dbName string) *Store {
	t.Helper()
	dir, err := osfs.ResolveLocalDir(dirPath)
	if err != nil {
		t.Fatalf("ResolveLocalDir(%q): %v", dirPath, err)
	}
	cfg := Config{
		FS:     osfs.NewScopedFS(),
		Dir:    dir,
		Flavor: osfs.HostLocalPathFlavor(),
	}
	if dbName != "" {
		dest, err := pathalg.ParseLocalRootedDestFor(dbName, osfs.HostLocalPathFlavor())
		if err != nil {
			t.Fatalf("ParseLocalRootedDestFor(%q): %v", dbName, err)
		}
		cfg.DBName = dest
	}
	st, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Open(%q): %v", dirPath, err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Store.Close() cleanup: %v", err)
		}
	})
	return st
}

func makeHostTask(t *testing.T, id task.TaskID, state task.TaskStateKind, order int64) *task.Task {
	t.Helper()
	flavor := osfs.HostLocalPathFlavor()
	rawTarget := "/downloads/target"
	if flavor == pathalg.LocalPathFlavorWindows {
		rawTarget = `C:\downloads\target`
	}
	targetDir, err := pathalg.ParseLocalDirFor(rawTarget, flavor)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	rel, err := pathalg.ParseLocalRootedDestFor(fmt.Sprintf("dir/file-%d.bin", id), flavor)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	now := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC).Add(time.Duration(id) * time.Second)
	return &task.Task{
		ID:         id,
		Protocol:   task.ProtocolHTTP,
		State:      state,
		QueueOrder: order,
		Name:       fmt.Sprintf("file-%d.bin", id),
		URIs:       []string{fmt.Sprintf("https://example.com/file-%d.bin", id)},
		TargetDir:  targetDir,
		Files: []task.TaskFile{
			{Index: 0, RelPath: rel, Length: 1 << 20, CompletedLength: 0, Selected: true, Priority: 1},
		},
		Progress:  task.TaskProgress{TotalLength: 1 << 20},
		CreatedAt: now,
		UpdatedAt: now,
	}
}

func TestPRAGMAsAndReadOnlyPoolIsolation(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "state"), "")

	var journalMode string
	var syncMode, busyTimeout, foreignKeys, tempStore, cacheSize int
	if err := st.writer.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatalf("writer PRAGMA journal_mode: %v", err)
	}
	if err := st.writer.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&syncMode); err != nil {
		t.Fatalf("writer PRAGMA synchronous: %v", err)
	}
	if err := st.writer.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatalf("writer PRAGMA busy_timeout: %v", err)
	}
	if err := st.writer.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatalf("writer PRAGMA foreign_keys: %v", err)
	}
	if err := st.writer.QueryRowContext(ctx, "PRAGMA temp_store").Scan(&tempStore); err != nil {
		t.Fatalf("writer PRAGMA temp_store: %v", err)
	}
	if err := st.writer.QueryRowContext(ctx, "PRAGMA cache_size").Scan(&cacheSize); err != nil {
		t.Fatalf("writer PRAGMA cache_size: %v", err)
	}
	if !strings.EqualFold(journalMode, "wal") || syncMode != sqliteSynchronousFull || busyTimeout != 5000 ||
		foreignKeys != 1 || tempStore != 2 || cacheSize != -16000 {
		t.Fatalf("writer PRAGMAs mismatch: journal=%q sync=%d (want %d/FULL) busy=%d fk=%d temp=%d cache=%d",
			journalMode, syncMode, sqliteSynchronousFull, busyTimeout, foreignKeys, tempStore, cacheSize)
	}

	var rBusy, rQueryOnly, rFK, rTemp, rCache int
	if err := st.reader.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&rBusy); err != nil {
		t.Fatalf("reader PRAGMA busy_timeout: %v", err)
	}
	if err := st.reader.QueryRowContext(ctx, "PRAGMA query_only").Scan(&rQueryOnly); err != nil {
		t.Fatalf("reader PRAGMA query_only: %v", err)
	}
	if err := st.reader.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&rFK); err != nil {
		t.Fatalf("reader PRAGMA foreign_keys: %v", err)
	}
	if err := st.reader.QueryRowContext(ctx, "PRAGMA temp_store").Scan(&rTemp); err != nil {
		t.Fatalf("reader PRAGMA temp_store: %v", err)
	}
	if err := st.reader.QueryRowContext(ctx, "PRAGMA cache_size").Scan(&rCache); err != nil {
		t.Fatalf("reader PRAGMA cache_size: %v", err)
	}
	if rBusy != 5000 || rQueryOnly != 1 || rFK != 1 || rTemp != 2 || rCache != -16000 {
		t.Fatalf("reader PRAGMAs mismatch: busy=%d query_only=%d fk=%d temp=%d cache=%d",
			rBusy, rQueryOnly, rFK, rTemp, rCache)
	}

	if _, err := st.reader.ExecContext(ctx, `DELETE FROM runtime_config`); err == nil {
		t.Fatal("expected reader pool to reject write statement")
	}
	assertCanonicalSchemaObjects(t, ctx, st)
}

func assertCanonicalSchemaObjects(t *testing.T, ctx context.Context, st *Store) {
	t.Helper()
	var legacyGlobalCount int
	if err := st.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='global_options'`).Scan(&legacyGlobalCount); err != nil || legacyGlobalCount != 0 {
		t.Fatalf("legacy global_options table must not exist: count=%d err=%v", legacyGlobalCount, err)
	}
	var userVer int
	if err := st.reader.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&userVer); err != nil || userVer != 100 {
		t.Fatalf("PRAGMA user_version = %d (err=%v), want 100", userVer, err)
	}
	var migVersion int
	if err := st.reader.QueryRowContext(ctx, `SELECT version FROM schema_migrations WHERE version = 1`).Scan(&migVersion); err != nil || migVersion != 1 {
		t.Fatalf("schema_migrations version 1 missing: version=%d err=%v", migVersion, err)
	}
	for _, idx := range []string{"idx_tasks_state_order", "idx_tasks_info_hash", "idx_tasks_completed", "idx_tasks_category"} {
		var name string
		if err := st.reader.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name = ?`, idx).Scan(&name); err != nil || name != idx {
			t.Fatalf("expected index %q to exist: name=%q err=%v", idx, name, err)
		}
	}
}

func TestOwnerOnlyPermissionsUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits verified only on Unix platforms")
	}
	withLeakCheck(t)
	statePath := filepath.Join(t.TempDir(), "private-state")
	if err := os.MkdirAll(statePath, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.Chmod(statePath, 0o755); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	_ = openTestStore(t, statePath, "")

	dirInfo, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("Stat state dir: %v", err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("state dir perm = %04o, want 0700", got)
	}

	dbPath := filepath.Join(statePath, DefaultDBName)
	fileInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("Stat db file: %v", err)
	}
	if got := fileInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("db file perm = %04o, want 0600", got)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		sideInfo, sErr := os.Stat(dbPath + suffix)
		if errors.Is(sErr, os.ErrNotExist) {
			continue
		}
		if sErr != nil {
			t.Fatalf("Stat %s: %v", suffix, sErr)
		}
		if got := sideInfo.Mode().Perm(); got != 0o600 {
			t.Fatalf("%s sidecar perm = %04o, want 0600", suffix, got)
		}
	}
}

func TestPersistenceAcrossCloseReopenAndCheckpointTruncate(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "persist-state")
	dir, err := osfs.ResolveLocalDir(statePath)
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}

	store1, err := Open(ctx, Config{FS: osfs.NewScopedFS(), Dir: dir})
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	tk := makeHostTask(t, 42, task.StateActive, 7)
	segs, err := interval.New(interval.Range{Start: 0, End: 8192}, interval.Range{Start: 16384, End: 32768})
	if err != nil {
		t.Fatalf("interval.New: %v", err)
	}
	tk.Progress.CompletedLength = 24576
	tk.Progress.Segments = segs
	tk.Progress.ETag = `"persist-v1"`
	tk.Progress.AcceptRanges = true
	tk.Options.MaxDownloadLimit = algebraic.Some(option.UnlimitedByteRate())
	if err := store1.CreateTask(ctx, tk); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := store1.CheckpointTruncate(ctx); err != nil {
		t.Fatalf("CheckpointTruncate: %v", err)
	}
	if walInfo, wErr := os.Stat(filepath.Join(statePath, DefaultDBName+"-wal")); wErr == nil && walInfo.Size() != 0 {
		t.Fatalf("expected WAL file truncated to 0 bytes after CheckpointTruncate, got %d bytes", walInfo.Size())
	} else if wErr != nil && !errors.Is(wErr, os.ErrNotExist) {
		t.Fatalf("Stat WAL file: %v", wErr)
	}
	if err := store1.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := store1.Close(); err != nil {
		t.Fatalf("second Close must be idempotent: %v", err)
	}
	if store1.IsValid() {
		t.Fatal("closed store must report IsValid() == false")
	}
	if _, err := store1.GetTask(ctx, 42); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("GetTask on closed store = %v, want ErrStoreClosed", err)
	}
	if err := store1.CheckpointTruncate(ctx); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("CheckpointTruncate on closed store = %v, want ErrStoreClosed", err)
	}

	verifyPersistedStoreAfterReopen(t, ctx, dir, segs)
}

func TestWriterSynchronousFullDurabilityOnOpenAndReopen(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	statePath := filepath.Join(t.TempDir(), "durable-wal-state")
	dir, err := osfs.ResolveLocalDir(statePath)
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}

	assertSyncFull := func(st *Store, label string) {
		t.Helper()
		var journalMode string
		var syncMode int
		if err := st.writer.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
			t.Fatalf("%s PRAGMA journal_mode: %v", label, err)
		}
		if err := st.writer.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&syncMode); err != nil {
			t.Fatalf("%s PRAGMA synchronous: %v", label, err)
		}
		if !strings.EqualFold(journalMode, "wal") || syncMode != sqliteSynchronousFull {
			t.Fatalf("%s durability PRAGMAs = (journal=%q, synchronous=%d), want (wal, %d/FULL)",
				label, journalMode, syncMode, sqliteSynchronousFull)
		}
	}

	st1, err := Open(ctx, Config{FS: osfs.NewScopedFS(), Dir: dir})
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	assertSyncFull(st1, "first open")
	tk := makeHostTask(t, 901, task.StateFinalizing, 1)
	tk.FinalizingPhase = task.FinalizingPhaseCopying
	if err := st1.CreateTask(ctx, tk); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := st1.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}

	st2, err := Open(ctx, Config{FS: osfs.NewScopedFS(), Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() {
		if cErr := st2.Close(); cErr != nil {
			t.Errorf("reopen Close: %v", cErr)
		}
	}()
	assertSyncFull(st2, "reopen")
	got, err := st2.GetTask(ctx, 901)
	if err != nil {
		t.Fatalf("GetTask after reopen: %v", err)
	}
	if got.State != task.StateFinalizing || got.FinalizingPhase != task.FinalizingPhaseCopying {
		t.Fatalf("persisted finalizing state = (%s, %s), want (finalizing, copying)", got.State, got.FinalizingPhase)
	}
}

func verifyPersistedStoreAfterReopen(
	t *testing.T,
	ctx context.Context,
	dir pathalg.LocalDir,
	wantSegs interval.Set,
) {
	t.Helper()
	store2, err := Open(ctx, Config{FS: osfs.NewScopedFS(), Dir: dir})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() {
		if err := store2.Close(); err != nil {
			t.Errorf("reopened Close: %v", err)
		}
	}()

	got, err := store2.GetTask(ctx, 42)
	if err != nil {
		t.Fatalf("GetTask after reopen: %v", err)
	}
	if got.ID != 42 || got.Progress.CompletedLength != 24576 || !got.Progress.Segments.Equal(wantSegs) ||
		got.Progress.ETag != `"persist-v1"` || !got.Progress.AcceptRanges {
		t.Fatalf("persisted task mismatch after reopen: %+v", got)
	}
	if rate, ok := got.Options.MaxDownloadLimit.Get(); !ok || !rate.IsUnlimited() {
		t.Fatalf("MaxDownloadLimit Some(0) lost across reopen: (%v, %v)", rate, ok)
	}
}

func TestOpenValidationAndSpecialFilenames(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()

	var nilCtx context.Context
	if _, err := Open(nilCtx, Config{}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Open(nil ctx) = %v, want ErrInvalidArgument", err)
	}
	if _, err := Open(ctx, Config{}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Open(zero cfg) = %v, want ErrInvalidArgument", err)
	}
	dir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "cfg-check"))
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	if _, err := Open(ctx, Config{FS: osfs.NewScopedFS(), Dir: dir, MaxReadConns: -1}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Open(negative MaxReadConns) = %v, want ErrInvalidArgument", err)
	}
	if _, err := Open(ctx, Config{FS: osfs.NewScopedFS(), Dir: dir, Flavor: pathalg.LocalPathFlavor(99)}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("Open(unknown Flavor) = %v, want ErrInvalidArgument", err)
	}

	var zero Store
	if zero.IsValid() {
		t.Fatal("zero Store must not be valid")
	}
	if _, err := zero.MaxTaskID(ctx); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("zero Store.MaxTaskID = %v, want ErrStoreClosed", err)
	}
	if err := zero.Close(); err != nil {
		t.Fatalf("zero Store.Close = %v, want nil", err)
	}

	if runtime.GOOS != "windows" {
		specialDir := filepath.Join(t.TempDir(), "dir with #hash?query%20")
		st := openTestStore(t, specialDir, "nested/state#1?v=2%.db")
		tk := makeHostTask(t, 77, task.StatePending, 1)
		if err := st.CreateTask(ctx, tk); err != nil {
			t.Fatalf("CreateTask in special path: %v", err)
		}
		got, err := st.GetTask(ctx, 77)
		if err != nil || got.ID != 77 {
			t.Fatalf("GetTask in special path = (%v, %v)", got, err)
		}
	}

	winURI := buildSQLiteFileURI(`C:\Users\me\state#1\kakera.db`, pathalg.LocalPathFlavorWindows, "mode=ro")
	wantWinURI := "file:///C:/Users/me/state%231/kakera.db?mode=ro"
	if winURI != wantWinURI {
		t.Fatalf("buildSQLiteFileURI(windows) = %q, want %q", winURI, wantWinURI)
	}
}

func TestForeignKeyCascadeAndFlavorMismatch(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "fk-state"), "")

	tk := makeHostTask(t, 88, task.StateActive, 1)
	if err := st.CreateTask(ctx, tk); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := st.DeleteTask(ctx, 88); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	var progCount, fileCount int
	if err := st.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_progress WHERE task_id = 88`).Scan(&progCount); err != nil {
		t.Fatalf("count task_progress: %v", err)
	}
	if err := st.reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_files WHERE task_id = 88`).Scan(&fileCount); err != nil {
		t.Fatalf("count task_files: %v", err)
	}
	if progCount != 0 || fileCount != 0 {
		t.Fatalf("ON DELETE CASCADE failed: progress=%d files=%d", progCount, fileCount)
	}

	otherFlavor := pathalg.LocalPathFlavorWindows
	otherTarget := `C:\wrong\flavor`
	if osfs.HostLocalPathFlavor() == pathalg.LocalPathFlavorWindows {
		otherFlavor = pathalg.LocalPathFlavorPOSIX
		otherTarget = "/wrong/flavor"
	}
	badDir, err := pathalg.ParseLocalDirFor(otherTarget, otherFlavor)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	badTask := makeHostTask(t, 89, task.StatePending, 1)
	badTask.TargetDir = badDir
	badTask.Files = nil
	if err := st.CreateTask(ctx, badTask); !errors.Is(err, ports.ErrFlavorMismatch) {
		t.Fatalf("CreateTask(mismatched flavor) = %v, want ErrFlavorMismatch", err)
	}
}

func TestEdgeCasesChunkedFileLoadingPaginationAndURIExactMatch(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "edge-state"), "")

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.GetTask(canceledCtx, 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetTask(canceled) = %v, want context.Canceled", err)
	}
	if err := st.CreateTask(canceledCtx, makeHostTask(t, 1, task.StatePending, 1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("CreateTask(canceled) = %v, want context.Canceled", err)
	}

	tExact := makeHostTask(t, 10, task.StatePending, 1)
	tExact.URIs = []string{"https://example.com/a%b_c'd\"e?k=1"}
	tPrefix := makeHostTask(t, 11, task.StatePending, 2)
	tPrefix.URIs = []string{"https://example.com/a%b_c'd\"e?k=10"}
	tBTNoURI := makeHostTask(t, 12, task.StatePending, 3)
	tBTNoURI.Protocol = task.ProtocolBitTorrent
	tBTNoURI.URIs = nil
	ih, err := task.ParseInfoHash("0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatalf("ParseInfoHash: %v", err)
	}
	tBTNoURI.InfoHash = algebraic.Some(ih)
	for _, tk := range []*task.Task{tExact, tPrefix, tBTNoURI} {
		if err := st.CreateTask(ctx, tk); err != nil {
			t.Fatalf("CreateTask(%d): %v", tk.ID, err)
		}
	}
	matched, err := st.FindByURI(ctx, "https://example.com/a%b_c'd\"e?k=1")
	if err != nil || len(matched) != 1 || matched[0].ID != 10 {
		t.Fatalf("FindByURI exact match = (%v, %v), want [10]", matched, err)
	}

	tail, err := st.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc, Offset: 1, Limit: 0})
	if err != nil || len(tail) != 2 || tail[0].ID != 11 || tail[1].ID != 12 {
		t.Fatalf("ListTasks(offset=1, limit=0) = (%d items, %v), want [11, 12]", len(tail), err)
	}

	const totalTasks = fileBatchQueryChunkSz + 15
	for i := range totalTasks {
		id := task.TaskID(5000 + i)
		if err := st.CreateTask(ctx, makeHostTask(t, id, task.StatePaused, int64(i))); err != nil {
			t.Fatalf("CreateTask(%d): %v", id, err)
		}
	}
	allPaused, err := st.ListTasks(ctx, ports.TaskQuery{
		States: []task.TaskStateKind{task.StatePaused},
		Order:  ports.TaskOrderQueueAsc,
	})
	if err != nil {
		t.Fatalf("ListTasks(chunked): %v", err)
	}
	if len(allPaused) != totalTasks {
		t.Fatalf("ListTasks(chunked) len = %d, want %d", len(allPaused), totalTasks)
	}
	for _, tk := range allPaused {
		if len(tk.Files) != 1 {
			t.Fatalf("task %d missing batch-loaded file: got %d files", tk.ID, len(tk.Files))
		}
	}
}

func TestConcurrentReadersAndBatchWriterZeroBusy(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "stress-state"), "")

	const (
		numTasks      = 50
		numReaders    = 8
		writeBatches  = 60
		chunkSize     = int64(4096)
		fileTotalSize = int64(1 << 20)
	)
	for i := range numTasks {
		tk := makeHostTask(t, task.TaskID(1000+i), task.StateActive, int64(i+1))
		tk.Progress.TotalLength = fileTotalSize
		if err := st.CreateTask(ctx, tk); err != nil {
			t.Fatalf("seed CreateTask(%d): %v", 1000+i, err)
		}
	}

	var writerDone atomic.Bool
	var totalReads atomic.Int64
	var maxBatchLatency atomic.Int64
	baseTime := time.Date(2026, time.June, 15, 13, 0, 0, 0, time.UTC)

	err := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(wctx context.Context) error {
			defer writerDone.Store(true)
			return runStressWriter(wctx, st, numTasks, writeBatches, chunkSize, fileTotalSize, baseTime, &maxBatchLatency)
		}); gErr != nil {
			return gErr
		}
		if gErr := n.Go(func(mctx context.Context) error {
			return runStressColdWriter(mctx, st, baseTime, &writerDone)
		}); gErr != nil {
			return gErr
		}
		for readerIdx := range numReaders {
			idx := readerIdx
			if gErr := n.Go(func(rctx context.Context) error {
				return runStressReader(rctx, st, idx, numTasks, &writerDone, &totalReads)
			}); gErr != nil {
				return gErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent stress failed (expected ZERO SQLITE_BUSY): %v", err)
	}
	if totalReads.Load() < int64(numReaders*20) {
		t.Fatalf("expected substantial concurrent reads, got %d", totalReads.Load())
	}
	finalTask, err := st.GetTask(ctx, 1000)
	if err != nil {
		t.Fatalf("final GetTask(1000): %v", err)
	}
	wantCompleted := int64(writeBatches) * chunkSize
	if finalTask.Progress.CompletedLength != wantCompleted {
		t.Fatalf("final CompletedLength = %d, want %d", finalTask.Progress.CompletedLength, wantCompleted)
	}
	t.Logf("concurrent stress OK: reads=%d writeBatches=%d maxBatchLatency=%v",
		totalReads.Load(), writeBatches, time.Duration(maxBatchLatency.Load()))
}

func runStressWriter(
	ctx context.Context,
	st *Store,
	numTasks, writeBatches int,
	chunkSize, fileTotalSize int64,
	baseTime time.Time,
	maxBatchLatency *atomic.Int64,
) error {
	updates := make([]ports.ProgressUpdate, numTasks)
	for round := range writeBatches {
		end := int64(round+1) * chunkSize
		segs, sErr := interval.New(interval.Range{Start: 0, End: end})
		if sErr != nil {
			return sErr
		}
		ts := baseTime.Add(time.Duration(round+1) * time.Second)
		for i := range numTasks {
			updates[i] = ports.ProgressUpdate{
				ID: task.TaskID(1000 + i),
				Progress: task.TaskProgress{
					TotalLength:     fileTotalSize,
					CompletedLength: end,
					Segments:        segs,
					ETag:            fmt.Sprintf(`"r%d"`, round),
					AcceptRanges:    true,
				},
				UpdatedAt: ts,
			}
		}
		start := time.Now()
		if bErr := st.BatchUpdateProgress(ctx, updates); bErr != nil {
			return fmt.Errorf("writer round %d: %w", round, bErr)
		}
		recordAtomicMax(maxBatchLatency, time.Since(start).Nanoseconds())
	}
	return nil
}

func recordAtomicMax(dst *atomic.Int64, val int64) {
	for {
		prev := dst.Load()
		if val <= prev || dst.CompareAndSwap(prev, val) {
			return
		}
	}
}

func runStressColdWriter(ctx context.Context, st *Store, baseTime time.Time, writerDone *atomic.Bool) error {
	for iter := 0; !writerDone.Load() || iter < 5; iter++ {
		cfg := map[string]string{
			"download.max_concurrent_downloads": fmt.Sprintf("%d", (iter%10)+1),
		}
		if err := st.SaveRuntimeConfig(ctx, cfg, baseTime.Add(time.Duration(iter)*time.Second)); err != nil {
			return fmt.Errorf("cold writer SaveRuntimeConfig iter %d: %w", iter, err)
		}
	}
	return nil
}

func runStressReader(
	ctx context.Context,
	st *Store,
	idx, numTasks int,
	writerDone *atomic.Bool,
	totalReads *atomic.Int64,
) error {
	for iter := 0; !writerDone.Load() || iter < 20; iter++ {
		if err := executeStressReadOp(ctx, st, idx, iter, numTasks); err != nil {
			return err
		}
		totalReads.Add(1)
	}
	return nil
}

func executeStressReadOp(ctx context.Context, st *Store, idx, iter, numTasks int) error {
	switch (iter + idx) % 4 {
	case 0:
		list, err := st.ListTasks(ctx, ports.TaskQuery{
			States: []task.TaskStateKind{task.StateActive},
			Order:  ports.TaskOrderQueueAsc,
			Limit:  25,
		})
		if err != nil {
			return fmt.Errorf("reader %d ListTasks: %w", idx, err)
		}
		if len(list) != 25 {
			return fmt.Errorf("reader %d ListTasks len=%d, want 25", idx, len(list))
		}
	case 1:
		counts, err := st.CountByState(ctx)
		if err != nil {
			return fmt.Errorf("reader %d CountByState: %w", idx, err)
		}
		if counts[task.StateActive] != numTasks {
			return fmt.Errorf("reader %d CountByState[active]=%d, want %d", idx, counts[task.StateActive], numTasks)
		}
	case 2:
		tk, err := st.GetTask(ctx, task.TaskID(1000+(iter%numTasks)))
		if err != nil {
			return fmt.Errorf("reader %d GetTask: %w", idx, err)
		}
		if len(tk.Files) != 1 {
			return fmt.Errorf("reader %d GetTask files len=%d, want 1", idx, len(tk.Files))
		}
	default:
		found, err := st.FindByURI(ctx, fmt.Sprintf("https://example.com/file-%d.bin", 1000+(iter%numTasks)))
		if err != nil {
			return fmt.Errorf("reader %d FindByURI: %w", idx, err)
		}
		if len(found) != 1 {
			return fmt.Errorf("reader %d FindByURI len=%d, want 1", idx, len(found))
		}
	}
	return nil
}

func BenchmarkBatchUpdateProgress50(b *testing.B) {
	ctx := context.Background()
	dir, err := osfs.ResolveLocalDir(filepath.Join(b.TempDir(), "bench-state"))
	if err != nil {
		b.Fatalf("ResolveLocalDir: %v", err)
	}
	st, err := Open(ctx, Config{FS: osfs.NewScopedFS(), Dir: dir})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	defer func() {
		if cErr := st.Close(); cErr != nil {
			b.Errorf("Close: %v", cErr)
		}
	}()

	const numTasks = 50
	flavor := osfs.HostLocalPathFlavor()
	rawTarget := "/downloads/bench"
	if flavor == pathalg.LocalPathFlavorWindows {
		rawTarget = `C:\downloads\bench`
	}
	targetDir, err := pathalg.ParseLocalDirFor(rawTarget, flavor)
	if err != nil {
		b.Fatalf("ParseLocalDirFor: %v", err)
	}
	now := time.Date(2026, time.June, 15, 14, 0, 0, 0, time.UTC)

	updates := make([]ports.ProgressUpdate, numTasks)
	segs, err := interval.New(
		interval.Range{Start: 0, End: 1 << 20},
		interval.Range{Start: 2 << 20, End: 3 << 20},
	)
	if err != nil {
		b.Fatalf("interval.New: %v", err)
	}
	for i := range numTasks {
		id := task.TaskID(2000 + i)
		tk := &task.Task{
			ID:         id,
			Protocol:   task.ProtocolHTTP,
			State:      task.StateActive,
			QueueOrder: int64(i + 1),
			Name:       fmt.Sprintf("bench-%d.bin", i),
			URIs:       []string{fmt.Sprintf("https://bench.example.com/%d.bin", i)},
			TargetDir:  targetDir,
			Progress:   task.TaskProgress{TotalLength: 16 << 20},
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		if cErr := st.CreateTask(ctx, tk); cErr != nil {
			b.Fatalf("CreateTask(%d): %v", id, cErr)
		}
		updates[i] = ports.ProgressUpdate{
			ID: id,
			Progress: task.TaskProgress{
				TotalLength:     16 << 20,
				CompletedLength: 2 << 20,
				Segments:        segs,
				ETag:            `"bench-etag"`,
				AcceptRanges:    true,
			},
			UpdatedAt: now,
		}
	}

	b.ResetTimer()
	for i := range b.N {
		ts := now.Add(time.Duration(i+1) * time.Millisecond)
		for j := range updates {
			updates[j].UpdatedAt = ts
		}
		if err := st.BatchUpdateProgress(ctx, updates); err != nil {
			b.Fatalf("BatchUpdateProgress: %v", err)
		}
	}
}

func TestSQLiteTaskOptionsAndErrorKindRoundTrip(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "contract-state"), "")

	sel, err := option.ParseFileSelection("0,2")
	if err != nil {
		t.Fatalf("ParseFileSelection: %v", err)
	}
	seedDur, err := option.SeedTimeDuration(algebraic.FromStdDuration(15 * time.Minute))
	if err != nil {
		t.Fatalf("SeedTimeDuration: %v", err)
	}
	proxyURL, err := option.ParseProxyOverride("http://127.0.0.1:8080")
	if err != nil {
		t.Fatalf("ParseProxyOverride: %v", err)
	}

	tk := makeHostTask(t, 501, task.StateError, 1)
	tk.ErrorKind = task.ErrorTimeout
	tk.ErrorMessage = "dial timed out"
	tk.Options = option.TaskOptions{
		SelectFile:    algebraic.Some(sel),
		SeedTime:      algebraic.Some(seedDur),
		ProxyOverride: algebraic.Some(option.DirectProxyOverride()),
	}
	if err := st.CreateTask(ctx, tk); err != nil {
		t.Fatalf("CreateTask(501): %v", err)
	}
	got, err := st.GetTask(ctx, 501)
	if err != nil {
		t.Fatalf("GetTask(501): %v", err)
	}
	gotSel, ok := got.Options.SelectFile.Get()
	if !ok || got.ErrorKind != task.ErrorTimeout || !gotSel.Contains(0) || gotSel.Contains(1) || !gotSel.Contains(2) {
		t.Fatalf("task 501 round-trip mismatch: errKind=%s sel=(%v,%v)", got.ErrorKind, gotSel, ok)
	}
	if stOpt, ok := got.Options.SeedTime.Get(); !ok || !stOpt.Equal(seedDur) {
		t.Fatalf("task 501 SeedTime mismatch: (%v, %v)", stOpt, ok)
	}
	if po, ok := got.Options.ProxyOverride.Get(); !ok || !po.IsDirect() {
		t.Fatalf("task 501 ProxyOverride mismatch: (%v, %v)", po, ok)
	}

	tk2 := makeHostTask(t, 502, task.StateActive, 2)
	tk2.Options = option.TaskOptions{
		SeedTime:      algebraic.Some(option.SeedTimeUnlimited()),
		ProxyOverride: algebraic.Some(proxyURL),
	}
	if err := st.CreateTask(ctx, tk2); err != nil {
		t.Fatalf("CreateTask(502): %v", err)
	}
	got2, err := st.GetTask(ctx, 502)
	if err != nil {
		t.Fatalf("GetTask(502): %v", err)
	}
	if stOpt, ok := got2.Options.SeedTime.Get(); !ok || !stOpt.IsUnlimited() {
		t.Fatalf("task 502 SeedTime mismatch: (%v, %v)", stOpt, ok)
	}
	if po, ok := got2.Options.ProxyOverride.Get(); !ok || !po.Equal(proxyURL) {
		t.Fatalf("task 502 ProxyOverride mismatch: (%v, %v)", po, ok)
	}
}

func TestSQLiteTaskFileCheckConstraintsAndCorruptedReadFailClosed(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	st := openTestStore(t, filepath.Join(t.TempDir(), "constraints-state"), "")

	tk1 := makeHostTask(t, 601, task.StateError, 1)
	tk1.ErrorKind = task.ErrorTimeout
	tk2 := makeHostTask(t, 602, task.StateActive, 2)
	for _, tk := range []*task.Task{tk1, tk2} {
		if err := st.CreateTask(ctx, tk); err != nil {
			t.Fatalf("CreateTask(%d): %v", tk.ID, err)
		}
	}

	// CHECK (file_index >= 0) and CHECK (priority >= -1 AND priority <= 2).
	if _, err := st.writer.ExecContext(ctx, insertTaskFileQ, int64(601), -1, "bad.bin", 10, 0, 1, 0); err == nil {
		t.Fatal("expected CHECK (file_index >= 0) to reject file_index=-1")
	}
	for i, prio := range []int{-1, 0, 1, 2} {
		if _, err := st.writer.ExecContext(ctx, insertTaskFileQ, int64(601), i+10, fmt.Sprintf("p%d.bin", i), 10, 0, 1, prio); err != nil {
			t.Fatalf("expected valid priority %d to succeed: %v", prio, err)
		}
	}
	for _, badPrio := range []int{-2, 3} {
		if _, err := st.writer.ExecContext(ctx, insertTaskFileQ, int64(601), 99, "badprio.bin", 10, 0, 1, badPrio); err == nil {
			t.Fatalf("expected CHECK (priority >= -1 AND priority <= 2) to reject priority=%d", badPrio)
		}
	}

	// Corrupted error_kind fails closed on read.
	if _, err := st.writer.ExecContext(ctx, `UPDATE tasks SET error_kind = 'bogus_kind' WHERE id = 601`); err != nil {
		t.Fatalf("corrupt error_kind: %v", err)
	}
	if _, err := st.GetTask(ctx, 601); !errors.Is(err, task.ErrInvalidErrorKind) {
		t.Fatalf("GetTask(corrupted error_kind) = %v, want ErrInvalidErrorKind", err)
	}
	if _, err := st.writer.ExecContext(ctx, `UPDATE tasks SET error_kind = 'timeout' WHERE id = 601`); err != nil {
		t.Fatalf("restore error_kind: %v", err)
	}

	// Corrupted/legacy/cross-scope options_json fails closed with RejectUnknownMembers(true).
	for _, badJSON := range []string{
		`{"max-download-limit":"1M"}`,
		`{"legacy-passthrough":{"k":"v"}}`,
		`{"max_concurrent_downloads":4}`,
		`{"unknown_future_key":true}`,
	} {
		if _, err := st.writer.ExecContext(ctx, `UPDATE tasks SET options_json = ? WHERE id = 602`, badJSON); err != nil {
			t.Fatalf("corrupt options_json %s: %v", badJSON, err)
		}
		if _, err := st.GetTask(ctx, 602); err == nil {
			t.Fatalf("GetTask(options_json=%s) succeeded, want fail-closed error", badJSON)
		}
	}
}
