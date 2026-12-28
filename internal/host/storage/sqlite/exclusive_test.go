package sqlite

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

func idleStoreModes() []string {
	return []string{
		"fresh_idle",
		"post_rw_idle",
		"post_checkpoint_idle",
		"restarted_existing_db_zero_writes_idle",
		"restarted_existing_db_read_only_idle",
	}
}

func exclusiveTestConfig(t *testing.T, dirPath string) Config {
	t.Helper()
	dir, err := osfs.ResolveLocalDir(dirPath)
	if err != nil {
		t.Fatalf("ResolveLocalDir(%q): %v", dirPath, err)
	}
	return Config{
		FS:     osfs.NewScopedFS(),
		Dir:    dir,
		Flavor: osfs.HostLocalPathFlavor(),
	}
}

func seedExistingClosedDB(t *testing.T, ctx context.Context, dirPath string) {
	t.Helper()
	st, err := Open(ctx, exclusiveTestConfig(t, dirPath))
	if err != nil {
		t.Fatalf("seed Open: %v", err)
	}
	if err := st.CreateTask(ctx, makeHostTask(t, 1, task.StateActive, 1)); err != nil {
		_ = st.Close()
		t.Fatalf("seed CreateTask: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}
}

func prepareIdleStoreState(t *testing.T, ctx context.Context, st *Store, mode string) {
	t.Helper()
	switch mode {
	case "fresh_idle", "restarted_existing_db_zero_writes_idle":
	case "post_rw_idle":
		if err := st.CreateTask(ctx, makeHostTask(t, 2, task.StateActive, 2)); err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		if _, err := st.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc}); err != nil {
			t.Fatalf("ListTasks: %v", err)
		}
	case "post_checkpoint_idle":
		if err := st.CreateTask(ctx, makeHostTask(t, 2, task.StateActive, 2)); err != nil {
			t.Fatalf("CreateTask: %v", err)
		}
		if err := st.CheckpointTruncate(ctx); err != nil {
			t.Fatalf("CheckpointTruncate: %v", err)
		}
	case "restarted_existing_db_read_only_idle":
		if _, err := st.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc}); err != nil {
			t.Fatalf("ListTasks: %v", err)
		}
	default:
		t.Fatalf("unknown idle store mode %q", mode)
	}
}

func assertOpenExclusiveLocked(t *testing.T, ctx context.Context, cfg Config, label string) {
	t.Helper()
	ex, err := OpenExclusive(ctx, cfg)
	if err == nil {
		_ = ex.Close()
		t.Fatalf("OpenExclusive succeeded (%s), want ErrDatabaseLocked", label)
	}
	if !errors.Is(err, ErrDatabaseLocked) {
		t.Fatalf("OpenExclusive(%s) err = %v, want errors.Is(_, ErrDatabaseLocked)", label, err)
	}
	t.Logf("%s blocked as expected: %v", label, err)
}

func TestExclusiveStoreActiveWriterBlocked(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	dirPath := filepath.Join(t.TempDir(), "state")

	st := openTestStore(t, dirPath, "")
	tx, err := st.writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin active writer tx: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })

	assertOpenExclusiveLocked(t, ctx, exclusiveTestConfig(t, dirPath), "active writer")
}

func TestExclusiveStoreIdleOpenStoreSameProcessBlocked(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()

	for _, mode := range idleStoreModes() {
		t.Run(mode, func(t *testing.T) {
			runSameProcessIdleConflict(t, ctx, mode)
		})
	}
}

func runSameProcessIdleConflict(t *testing.T, ctx context.Context, mode string) {
	t.Helper()
	dirPath := filepath.Join(t.TempDir(), "state-"+mode)
	if strings.HasPrefix(mode, "restarted_existing_db_") {
		seedExistingClosedDB(t, ctx, dirPath)
	}
	st := openTestStore(t, dirPath, "")
	prepareIdleStoreState(t, ctx, st, mode)

	assertOpenExclusiveLocked(t, ctx, exclusiveTestConfig(t, dirPath), "same-process idle ("+mode+")")

	// Verify the rejected OpenExclusive call did not disturb the live Store.
	if err := st.CreateTask(ctx, makeHostTask(t, 99, task.StateActive, 99)); err != nil {
		t.Fatalf("live Store CreateTask after rejected OpenExclusive (%s): %v", mode, err)
	}
}

func TestExclusiveStoreIdleOpenStoreSubprocessBlocked(t *testing.T) {
	withLeakCheck(t)
	if os.Getenv("KAKERA_SQLITE_IDLE_HOLDER") == "1" {
		runIdleStoreHolderHelper(t)
		return
	}

	ctx := context.Background()
	for _, mode := range idleStoreModes() {
		t.Run(mode, func(t *testing.T) {
			runSubprocessIdleConflict(t, ctx, mode)
		})
	}
}

func runSubprocessIdleConflict(t *testing.T, ctx context.Context, mode string) {
	t.Helper()
	dirPath := filepath.Join(t.TempDir(), "state-"+mode)
	if strings.HasPrefix(mode, "restarted_existing_db_") {
		seedExistingClosedDB(t, ctx, dirPath)
	}
	cmd, stdin, stderrBuf := startIdleStoreHolderSubprocess(t, ctx, dirPath, mode)

	assertOpenExclusiveLocked(t, ctx, exclusiveTestConfig(t, dirPath), "subprocess idle ("+mode+")")

	_, _ = io.WriteString(stdin, "CLOSE\n")
	_ = stdin.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("holder subprocess failed: %v (stderr=%s)", err, stderrBuf.String())
	}

	// After the subprocess cleanly closes its Store, OpenExclusive must succeed.
	ex, err := OpenExclusive(ctx, exclusiveTestConfig(t, dirPath))
	if err != nil {
		t.Fatalf("OpenExclusive after subprocess close: %v", err)
	}
	if err := ex.Close(); err != nil {
		t.Fatalf("ExclusiveStore.Close: %v", err)
	}
}

func startIdleStoreHolderSubprocess(
	t *testing.T,
	ctx context.Context,
	dirPath string,
	mode string,
) (*exec.Cmd, io.WriteCloser, *strings.Builder) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestExclusiveStoreIdleOpenStoreSubprocessBlocked$")
	cmd.Env = append(os.Environ(),
		"KAKERA_SQLITE_IDLE_HOLDER=1",
		"KAKERA_SQLITE_HOLDER_DIR="+dirPath,
		"KAKERA_SQLITE_HOLDER_MODE="+mode,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("StdoutPipe: %v", err)
	}
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})

	readyLine, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("wait for holder READY: %v (stderr=%s)", err, stderrBuf.String())
	}
	if strings.TrimSpace(readyLine) != "READY" {
		t.Fatalf("unexpected holder line %q (stderr=%s)", readyLine, stderrBuf.String())
	}
	return cmd, stdin, &stderrBuf
}

func runIdleStoreHolderHelper(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	dirPath := os.Getenv("KAKERA_SQLITE_HOLDER_DIR")
	mode := os.Getenv("KAKERA_SQLITE_HOLDER_MODE")
	st, err := Open(ctx, exclusiveTestConfig(t, dirPath))
	if err != nil {
		t.Fatalf("holder Open(%q): %v", dirPath, err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("holder Close: %v", err)
		}
	}()
	prepareIdleStoreState(t, ctx, st, mode)
	fmt.Println("READY")
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
}

func TestExclusiveStoreBlocksSecondExclusiveStore(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()

	for _, existing := range []bool{false, true} {
		name := "fresh_db"
		if existing {
			name = "existing_db_no_writes"
		}
		t.Run(name, func(t *testing.T) {
			runReverseExclusivityCheck(t, ctx, name, existing)
		})
	}
}

func runReverseExclusivityCheck(t *testing.T, ctx context.Context, name string, existing bool) {
	t.Helper()
	dirPath := filepath.Join(t.TempDir(), "state-"+name)
	if existing {
		seedExistingClosedDB(t, ctx, dirPath)
	}
	cfg := exclusiveTestConfig(t, dirPath)

	ex1, err := OpenExclusive(ctx, cfg)
	if err != nil {
		t.Fatalf("first OpenExclusive: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := ex1.Close(); closeErr != nil {
			t.Errorf("cleanup first ExclusiveStore.Close (%s): %v", name, closeErr)
		}
	})

	assertOpenExclusiveLocked(t, ctx, cfg, "second ExclusiveStore ("+name+")")

	dbPath := filepath.Join(dirPath, DefaultDBName)
	rawDB, err := sql.Open(sqliteDriverName, buildSQLiteFileURI(dbPath, osfs.HostLocalPathFlavor(), "mode=rw&_pragma=busy_timeout(0)"))
	if err != nil {
		t.Fatalf("sql.Open external probe: %v", err)
	}
	var ver int
	probeErr := rawDB.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver)
	closeProbeErr := rawDB.Close()
	if !isSQLiteBusyOrLockedErr(probeErr) {
		t.Fatalf("external probe err = %v, want SQLITE_BUSY/SQLITE_LOCKED while ExclusiveStore is open", probeErr)
	}
	if closeProbeErr != nil {
		t.Fatalf("close external probe (%s): %v", name, closeProbeErr)
	}
	if err := ex1.Close(); err != nil {
		t.Fatalf("first ExclusiveStore.Close (%s): %v", name, err)
	}
}

func TestExclusiveStoreInvalidContextFailClosed(t *testing.T) {
	withLeakCheck(t)
	cfg := exclusiveTestConfig(t, filepath.Join(t.TempDir(), "state-ctx"))

	var nilCtx context.Context
	if ex, err := OpenExclusive(nilCtx, cfg); !errors.Is(err, ports.ErrInvalidArgument) {
		if ex != nil {
			_ = ex.Close()
		}
		t.Fatalf("OpenExclusive(nil) = (%v, %v), want ErrInvalidArgument", ex, err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if ex, err := OpenExclusive(canceledCtx, cfg); !errors.Is(err, context.Canceled) {
		if ex != nil {
			_ = ex.Close()
		}
		t.Fatalf("OpenExclusive(canceled) = (%v, %v), want context.Canceled", ex, err)
	}
}

func TestExclusiveStoreZeroAndNilFailClosed(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()

	var zero ExclusiveStore
	if zero.IsValid() {
		t.Fatal("zero ExclusiveStore.IsValid() = true, want false")
	}
	if err := zero.CreateTask(ctx, makeHostTask(t, 1, task.StateActive, 1)); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("zero CreateTask = %v, want ErrStoreClosed", err)
	}
	if _, err := zero.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc}); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("zero ListTasks = %v, want ErrStoreClosed", err)
	}
	if _, err := zero.FindByURI(ctx, "https://example.com/a"); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("zero FindByURI = %v, want ErrStoreClosed", err)
	}
	zeroIH, err := task.ParseInfoHash("0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatalf("ParseInfoHash: %v", err)
	}
	if _, err := zero.FindByInfoHash(ctx, zeroIH); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("zero FindByInfoHash = %v, want ErrStoreClosed", err)
	}
	if _, err := zero.MaxTaskID(ctx); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("zero MaxTaskID = %v, want ErrStoreClosed", err)
	}
	if _, err := zero.GetRuntimeConfig(ctx); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("zero GetRuntimeConfig = %v, want ErrStoreClosed", err)
	}
	if err := zero.Close(); err != nil {
		t.Fatalf("zero Close = %v, want nil", err)
	}

	var nilStore *ExclusiveStore
	if nilStore.IsValid() {
		t.Fatal("nil ExclusiveStore.IsValid() = true, want false")
	}
	if err := nilStore.Close(); err != nil {
		t.Fatalf("nil Close = %v, want nil", err)
	}
}

func TestExclusiveStoreRoundTripAndReopen(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	dirPath := filepath.Join(t.TempDir(), "state-roundtrip")
	cfg := exclusiveTestConfig(t, dirPath)

	seedRuntimeConfigAndClose(t, ctx, cfg)

	ex, err := OpenExclusive(ctx, cfg)
	if err != nil {
		t.Fatalf("OpenExclusive: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := ex.Close(); closeErr != nil {
			t.Errorf("cleanup ExclusiveStore.Close: %v", closeErr)
		}
	})
	if !ex.IsValid() {
		t.Fatal("OpenExclusive returned invalid ExclusiveStore")
	}

	verifyExclusiveForwardingOps(t, ctx, ex)
	verifyExclusiveCloseAndReopen(t, ctx, dirPath, cfg, ex)
}

func seedRuntimeConfigAndClose(t *testing.T, ctx context.Context, cfg Config) {
	t.Helper()
	normal, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("initial Open: %v", err)
	}
	if err := normal.SaveRuntimeConfig(ctx, map[string]string{
		"server.listen_addr": `"127.0.0.1"`,
	}, time.Now().UTC()); err != nil {
		_ = normal.Close()
		t.Fatalf("SaveRuntimeConfig: %v", err)
	}
	if err := normal.Close(); err != nil {
		t.Fatalf("initial Close: %v", err)
	}
}

func verifyExclusiveForwardingOps(t *testing.T, ctx context.Context, ex *ExclusiveStore) {
	t.Helper()
	ih, err := task.ParseInfoHash("0123456789abcdef0123456789abcdef01234567")
	if err != nil {
		t.Fatalf("ParseInfoHash: %v", err)
	}
	tk1 := makeHostTask(t, 10, task.StateActive, 1)
	tk2 := makeHostTask(t, 25, task.StatePaused, 2)
	tk2.Protocol = task.ProtocolBitTorrent
	tk2.InfoHash = algebraic.Some(ih)
	if err := ex.CreateTask(ctx, tk1); err != nil {
		t.Fatalf("ExclusiveStore.CreateTask(10): %v", err)
	}
	if err := ex.CreateTask(ctx, tk2); err != nil {
		t.Fatalf("ExclusiveStore.CreateTask(25): %v", err)
	}

	allTasks, err := ex.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc})
	if err != nil || len(allTasks) != 2 {
		t.Fatalf("ListTasks = (%d, %v), want (2, nil)", len(allTasks), err)
	}
	byURI, err := ex.FindByURI(ctx, tk1.URIs[0])
	if err != nil || len(byURI) != 1 || byURI[0].ID != 10 {
		t.Fatalf("FindByURI = (%v, %v), want [10]", byURI, err)
	}
	byIH, err := ex.FindByInfoHash(ctx, ih)
	if err != nil || len(byIH) != 1 || byIH[0].ID != 25 {
		t.Fatalf("FindByInfoHash = (%v, %v), want [25]", byIH, err)
	}
	maxID, err := ex.MaxTaskID(ctx)
	if err != nil || maxID != 25 {
		t.Fatalf("MaxTaskID = (%d, %v), want (25, nil)", maxID, err)
	}
	rc, err := ex.GetRuntimeConfig(ctx)
	if err != nil || rc["server.listen_addr"] != `"127.0.0.1"` {
		t.Fatalf("GetRuntimeConfig = (%v, %v), want server.listen_addr", rc, err)
	}
}

func verifyExclusiveCloseAndReopen(t *testing.T, ctx context.Context, dirPath string, cfg Config, ex *ExclusiveStore) {
	t.Helper()
	if err := ex.Close(); err != nil {
		t.Fatalf("ExclusiveStore.Close: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(filepath.Join(dirPath, DefaultDBName))
		if statErr != nil {
			t.Fatalf("stat db after Close: %v", statErr)
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("db perm after Close = %04o, want owner-only (no group/other bits)", perm)
		}
	}
	if ex.IsValid() {
		t.Fatal("ExclusiveStore.IsValid() after Close = true, want false")
	}
	if err := ex.Close(); err != nil {
		t.Fatalf("second ExclusiveStore.Close: %v", err)
	}
	if _, err := ex.MaxTaskID(ctx); !errors.Is(err, ErrStoreClosed) {
		t.Fatalf("MaxTaskID after Close = %v, want ErrStoreClosed", err)
	}

	reopened, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("normal Open after ExclusiveStore.Close: %v", err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("reopened Close: %v", err)
		}
	}()
	gotMaxID, err := reopened.MaxTaskID(ctx)
	if err != nil || gotMaxID != 25 {
		t.Fatalf("reopened MaxTaskID = (%d, %v), want (25, nil)", gotMaxID, err)
	}
}

func TestExclusiveStoreFreshDBCreateWriteCloseAndReopenNormal(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()
	dirPath := filepath.Join(t.TempDir(), "fresh-state")
	cfg := exclusiveTestConfig(t, dirPath)

	ex, err := OpenExclusive(ctx, cfg)
	if err != nil {
		t.Fatalf("OpenExclusive on fresh dir: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := ex.Close(); closeErr != nil {
			t.Errorf("cleanup ExclusiveStore.Close: %v", closeErr)
		}
	})
	if !ex.IsValid() {
		t.Fatal("OpenExclusive returned invalid ExclusiveStore")
	}

	created := makeHostTask(t, 42, task.StatePaused, 1)
	if err := ex.CreateTask(ctx, created); err != nil {
		t.Fatalf("ExclusiveStore.CreateTask: %v", err)
	}
	if err := ex.Close(); err != nil {
		t.Fatalf("ExclusiveStore.Close on fresh DB: %v", err)
	}
	if ex.IsValid() {
		t.Fatal("ExclusiveStore.IsValid() after Close = true, want false")
	}

	assertDBFilePerm0600(t, dirPath)

	st, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("normal Open after fresh ExclusiveStore.Close: %v", err)
	}
	defer func() {
		if closeErr := st.Close(); closeErr != nil {
			t.Errorf("reopened Store.Close: %v", closeErr)
		}
	}()

	got, err := st.GetTask(ctx, created.ID)
	if err != nil {
		t.Fatalf("reopened GetTask(%d): %v", created.ID, err)
	}
	if got.ID != created.ID || got.State != created.State || len(got.URIs) != 1 || got.URIs[0] != created.URIs[0] {
		t.Fatalf("reopened task mismatch: got (id=%d state=%v uris=%v), want (id=%d state=%v uris=%v)",
			got.ID, got.State, got.URIs, created.ID, created.State, created.URIs)
	}

	followUp := makeHostTask(t, 43, task.StateActive, 2)
	if err := st.CreateTask(ctx, followUp); err != nil {
		t.Fatalf("reopened Store.CreateTask: %v", err)
	}
	tasks, err := st.ListTasks(ctx, ports.TaskQuery{Order: ports.TaskOrderQueueAsc})
	if err != nil {
		t.Fatalf("reopened ListTasks: %v", err)
	}
	if len(tasks) != 2 || tasks[0].ID != created.ID || tasks[1].ID != followUp.ID {
		t.Fatalf("reopened ListTasks = %d tasks, want IDs [%d, %d]", len(tasks), created.ID, followUp.ID)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("reopened Store.Close: %v", err)
	}
}

func assertDBFilePerm0600(t *testing.T, dirPath string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(filepath.Join(dirPath, DefaultDBName))
	if err != nil {
		t.Fatalf("stat db after Close: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("db perm after Close = %04o, want 0600", perm)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		sidecarInfo, sidecarErr := os.Stat(filepath.Join(dirPath, DefaultDBName+suffix))
		if errors.Is(sidecarErr, os.ErrNotExist) {
			continue
		}
		if sidecarErr != nil {
			t.Fatalf("stat %s sidecar after Close: %v", suffix, sidecarErr)
		}
		if perm := sidecarInfo.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s sidecar perm after Close = %04o, want 0600", suffix, perm)
		}
	}
}

func TestExclusiveStoreIncompatibleSchemaFailClosed(t *testing.T) {
	withLeakCheck(t)
	ctx := context.Background()

	cases := []struct {
		name  string
		setup string
	}{
		{
			name:  "pre_v1_user_version_0_with_schema_migrations",
			setup: `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL); INSERT INTO schema_migrations VALUES (1, 1);`,
		},
		{
			name:  "wrong_user_version_99",
			setup: `PRAGMA user_version = 99; CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL);`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dirPath := filepath.Join(t.TempDir(), tc.name)
			if err := os.MkdirAll(dirPath, 0o700); err != nil {
				t.Fatalf("MkdirAll: %v", err)
			}
			dbPath := filepath.Join(dirPath, DefaultDBName)
			rawDB, err := sql.Open(sqliteDriverName, buildSQLiteFileURI(dbPath, osfs.HostLocalPathFlavor(), "mode=rwc"))
			if err != nil {
				t.Fatalf("sql.Open: %v", err)
			}
			if _, err := rawDB.ExecContext(ctx, tc.setup); err != nil {
				_ = rawDB.Close()
				t.Fatalf("setup SQL: %v", err)
			}
			if err := rawDB.Close(); err != nil {
				t.Fatalf("rawDB.Close: %v", err)
			}

			ex, err := OpenExclusive(ctx, exclusiveTestConfig(t, dirPath))
			if err == nil {
				_ = ex.Close()
				t.Fatalf("OpenExclusive(%s) succeeded, want ErrIncompatibleSchema", tc.name)
			}
			if !errors.Is(err, ErrIncompatibleSchema) {
				t.Fatalf("OpenExclusive(%s) err = %v, want ErrIncompatibleSchema", tc.name, err)
			}
		})
	}
}
