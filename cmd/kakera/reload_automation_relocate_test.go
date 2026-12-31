package main

import (
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/automation"
	"github.com/wentf9/kakera/internal/host/config"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
)

func waitForRelocateInitialPass(t *testing.T, holder *automationHolder, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if holder.RelocateMetrics().RunsTotal >= 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for initial relocate startup pass (metrics=%+v)", holder.RelocateMetrics())
}

func buildRealHashTestTorrent(name string, payload []byte) []byte {
	const announce = "http://tracker.local/announce"
	sum := sha1.Sum(payload)
	var b []byte
	b = fmt.Appendf(b, "d8:announce%d:%s4:infod6:lengthi%de4:name%d:%s12:piece lengthi%de6:pieces20:",
		len(announce), announce, len(payload), len(name), name, len(payload))
	b = append(b, sum[:]...)
	b = append(b, "ee"...)
	return b
}

func newRelocateTestEngineFixture(t *testing.T) (*osfs.ScopedFS, *sqlite.Store, *engine.Engine, pathalg.LocalDir) {
	t.Helper()
	ctx := context.Background()
	sfs := osfs.NewScopedFS()
	root := t.TempDir()
	stateDir, err := osfs.ResolveLocalDir(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	targetDir, err := osfs.ResolveLocalDir(filepath.Join(root, "dl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sfs.EnsureRoot(targetDir, defaultDirPerm); err != nil {
		t.Fatal(err)
	}
	dbName, err := pathalg.ParseLocalRootedDestFor("kakera.db", sfs.LocalPathFlavor())
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(ctx, sqlite.Config{FS: sfs, Dir: stateDir, DBName: dbName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fetcher.Close() })
	sinkFactory, err := buildTestDiskSinkFactory(sfs)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		Repo:             store,
		FS:               sfs,
		Clock:            sys.NewRealClock(),
		Entropy:          sys.NewCryptoEntropy(),
		DefaultTargetDir: targetDir,
		RangeFetcher:     fetcher,
		DiskSinkFactory:  sinkFactory,
		DuplicatePolicy:  engine.DuplicateReject,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close(context.Background()) })
	if err := eng.Bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	return sfs, store, eng, targetDir
}

func TestAutomationRelocateAdapters_FailClosedFSAndErrorMapping(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()

	assertRelocateAdapterZeroAndMapping(t, ctx)
	assertRelocateFSNormalizationAndReadLink(t)
	assertRelocateEngineAdapterRealErrors(t, ctx)
}

func assertRelocateAdapterZeroAndMapping(t *testing.T, ctx context.Context) {
	t.Helper()
	var zeroFS osfsWatchFSAdapter
	var zeroDir pathalg.LocalDir
	var zeroDest pathalg.LocalRootedDest
	if _, err := zeroFS.OpenRandomAccessReadOnly(zeroDir, zeroDest); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero osfsWatchFSAdapter.OpenRandomAccessReadOnly = %v, want ErrControllerClosed", err)
	}

	var zeroEng engineRelocateAdapter
	if zeroEng.IsValid() {
		t.Fatal("zero engineRelocateAdapter must not be valid")
	}
	if _, err := newEngineRelocateAdapter(nil); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("newEngineRelocateAdapter(nil) = %v, want ErrInvalidArgument", err)
	}
	if _, err := zeroEng.SearchTasks(ctx, automation.RelocateTaskFilter{}); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero SearchTasks = %v, want ErrControllerClosed", err)
	}
	if _, err := zeroEng.GetTask(ctx, task.TaskID(1)); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero GetTask = %v, want ErrControllerClosed", err)
	}
	if _, err := zeroEng.MoveLocation(ctx, task.TaskID(1), "/tmp", true, true); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero MoveLocation = %v, want ErrControllerClosed", err)
	}
	if _, err := zeroEng.Subscribe(ctx); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero Subscribe = %v, want ErrControllerClosed", err)
	}

	if mapEngineRelocateErr(nil) != nil {
		t.Fatal("mapEngineRelocateErr(nil) must be nil")
	}
	if got := mapEngineRelocateErr(context.Canceled); !errors.Is(got, context.Canceled) || got.Error() != context.Canceled.Error() {
		t.Fatalf("mapEngineRelocateErr(Canceled) = %v, want verbatim context.Canceled", got)
	}
	if got := mapEngineRelocateErr(context.DeadlineExceeded); !errors.Is(got, context.DeadlineExceeded) || got.Error() != context.DeadlineExceeded.Error() {
		t.Fatalf("mapEngineRelocateErr(DeadlineExceeded) = %v, want verbatim context.DeadlineExceeded", got)
	}
	cases := []struct {
		name string
		in   error
		want error
	}{
		{"closed", engine.ErrEngineClosed, automation.ErrControllerClosed},
		{"not-found", engine.ErrNotFound, automation.ErrNotFound},
		{"illegal-state", engine.ErrIllegalState, automation.ErrIllegalState},
		{"not-interruptible", engine.ErrNotInterruptible, automation.ErrIllegalState},
		{"invalid-path", engine.ErrInvalidPath, automation.ErrInvalidArgument},
		{"invalid-task-id", engine.ErrInvalidTaskID, automation.ErrInvalidArgument},
		{"invalid-option", engine.ErrInvalidOption, automation.ErrInvalidArgument},
	}
	for _, tc := range cases {
		if got := mapEngineRelocateErr(tc.in); !errors.Is(got, tc.want) {
			t.Fatalf("mapEngineRelocateErr(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func assertRelocateFSNormalizationAndReadLink(t *testing.T) {
	t.Helper()
	sfs := osfs.NewScopedFS()
	adapter, err := newOSFSWatchFSAdapter(sfs)
	if err != nil {
		t.Fatalf("newOSFSWatchFSAdapter: %v", err)
	}
	root := t.TempDir()
	realDir := filepath.Join(root, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	regFile := filepath.Join(realDir, "sample.bin")
	if err := os.WriteFile(regFile, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	localReal, err := osfs.ResolveLocalDir(realDir)
	if err != nil {
		t.Fatal(err)
	}
	rofs, closer, err := adapter.OpenReadOnlyFS(localReal)
	if err != nil {
		t.Fatalf("OpenReadOnlyFS(real): %v", err)
	}
	defer func() { _ = closer.Close() }()
	rlfs, ok := rofs.(fs.ReadLinkFS)
	if !ok {
		t.Fatalf("OpenReadOnlyFS returned %T, want fs.ReadLinkFS", rofs)
	}
	fi, err := rlfs.Lstat("sample.bin")
	if err != nil || !fi.Mode().IsRegular() || fi.Size() != 5 {
		t.Fatalf("Lstat(sample.bin) = (%v, %v)", fi, err)
	}

	missingDir, err := osfs.ResolveLocalDir(filepath.Join(root, "missing"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := adapter.OpenReadOnlyFS(missingDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("OpenReadOnlyFS(missing) = %v, want fs.ErrNotExist", err)
	}

	fileAsDir, err := osfs.ResolveLocalDir(regFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := adapter.OpenReadOnlyFS(fileAsDir); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("OpenReadOnlyFS(regFile) = %v, want fs.ErrInvalid", err)
	}

	if runtime.GOOS != "windows" {
		symDir := filepath.Join(root, "sym-dir")
		if err := os.Symlink(realDir, symDir); err != nil {
			t.Fatal(err)
		}
		localSym, err := osfs.ResolveLocalDir(symDir)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := adapter.OpenReadOnlyFS(localSym); !errors.Is(err, fs.ErrInvalid) || !errors.Is(err, ports.ErrPathEscape) {
			t.Fatalf("OpenReadOnlyFS(symlink) = %v, want fs.ErrInvalid + ports.ErrPathEscape", err)
		}
		if err := os.Symlink("sample.bin", filepath.Join(realDir, "link.bin")); err != nil {
			t.Fatal(err)
		}
		lfi, err := rlfs.Lstat("link.bin")
		if err != nil || lfi.Mode()&fs.ModeSymlink == 0 {
			t.Fatalf("Lstat(link.bin) = (%v, %v), want symlink mode", lfi, err)
		}
	}
}

func assertRelocateEngineAdapterRealErrors(t *testing.T, ctx context.Context) {
	t.Helper()
	_, _, eng, _ := newRelocateTestEngineFixture(t)
	adapter, err := newEngineRelocateAdapter(eng)
	if err != nil {
		t.Fatalf("newEngineRelocateAdapter: %v", err)
	}
	sub, err := adapter.Subscribe(ctx)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	sub.Close()

	if _, err := adapter.GetTask(ctx, task.TaskID(999999)); !errors.Is(err, automation.ErrNotFound) {
		t.Fatalf("GetTask(missing) = %v, want automation.ErrNotFound", err)
	}
	if _, err := adapter.GetTask(ctx, 0); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("GetTask(0) = %v, want automation.ErrInvalidArgument", err)
	}

	added, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
		URIs:   []string{"https://example.com/relocate-err.bin"},
		Paused: true,
	})
	if err != nil {
		t.Fatalf("AddURI: %v", err)
	}
	if _, err := adapter.MoveLocation(ctx, added.ID, "relative/bad", true, false); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("MoveLocation(relative) = %v, want automation.ErrInvalidArgument", err)
	}
	if _, err := adapter.MoveLocation(ctx, added.ID, filepath.Join(t.TempDir(), "does-not-exist"), true, false); !errors.Is(err, automation.ErrNotFound) {
		t.Fatalf("MoveLocation(missing dir, MoveFiles=false) = %v, want automation.ErrNotFound", err)
	}
	if _, err := eng.Tasks().Remove(ctx, added.ID, engine.RemoveOptions{}); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := adapter.MoveLocation(ctx, added.ID, t.TempDir(), false, false); !errors.Is(err, automation.ErrIllegalState) {
		t.Fatalf("MoveLocation(removed task) = %v, want automation.ErrIllegalState", err)
	}

	if err := eng.Close(ctx); err != nil {
		t.Fatalf("eng.Close: %v", err)
	}
	if _, err := adapter.SearchTasks(ctx, automation.RelocateTaskFilter{}); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("closed SearchTasks = %v, want automation.ErrControllerClosed", err)
	}
	if _, err := adapter.GetTask(ctx, added.ID); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("closed GetTask = %v, want automation.ErrControllerClosed", err)
	}
	if _, err := adapter.MoveLocation(ctx, added.ID, t.TempDir(), false, false); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("closed MoveLocation = %v, want automation.ErrControllerClosed", err)
	}
	if _, err := adapter.Subscribe(ctx); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("closed Subscribe = %v, want automation.ErrControllerClosed", err)
	}
}

func TestAutomationRelocateAdapters_SearchTasksPaginationOver50(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()
	_, _, eng, _ := newRelocateTestEngineFixture(t)
	adapter, err := newEngineRelocateAdapter(eng)
	if err != nil {
		t.Fatalf("newEngineRelocateAdapter: %v", err)
	}

	const totalTasks = 65
	wantIDs := make(map[task.TaskID]bool, totalTasks)
	for i := range totalTasks {
		tk, err := eng.Tasks().AddURI(ctx, engine.AddURIRequest{
			URIs:   []string{fmt.Sprintf("https://example.com/item-%03d.bin", i)},
			Paused: true,
		})
		if err != nil {
			t.Fatalf("AddURI[%d]: %v", i, err)
		}
		wantIDs[tk.ID] = true
	}

	all, err := adapter.SearchTasks(ctx, automation.RelocateTaskFilter{
		States: []task.TaskStateKind{task.StatePaused},
	})
	if err != nil {
		t.Fatalf("SearchTasks(all): %v", err)
	}
	if len(all) != totalTasks {
		t.Fatalf("SearchTasks(Limit=0) returned %d tasks, want %d (must not silently truncate at 50)", len(all), totalTasks)
	}

	seen := make(map[task.TaskID]bool, totalTasks)
	const pageSize = 25
	for offset := 0; ; offset += pageSize {
		page, err := adapter.SearchTasks(ctx, automation.RelocateTaskFilter{
			States: []task.TaskStateKind{task.StatePaused},
			Offset: offset,
			Limit:  pageSize,
		})
		if err != nil {
			t.Fatalf("SearchTasks(offset=%d): %v", offset, err)
		}
		for _, tk := range page {
			if seen[tk.ID] {
				t.Fatalf("duplicate task %s across pages", tk.ID)
			}
			seen[tk.ID] = true
		}
		if len(page) < pageSize {
			break
		}
	}
	if len(seen) != len(wantIDs) {
		t.Fatalf("paginated SearchTasks collected %d unique tasks, want %d", len(seen), len(wantIDs))
	}
}

func TestAutomationRelocateSQLiteAdapter_RoundTripZeroEnumsAndPrune(t *testing.T) {
	verifyNoGoroutineLeaks(t)
	ctx := context.Background()

	var zeroStore sqliteAutomationStore
	if err := zeroStore.InsertRelocateHistory(ctx, automation.RelocateHistoryRecord{}); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero InsertRelocateHistory = %v, want ErrControllerClosed", err)
	}
	if _, err := zeroStore.ListRelocateHistory(ctx, automation.RelocateHistoryFilter{}); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero ListRelocateHistory = %v, want ErrControllerClosed", err)
	}
	if _, err := zeroStore.PruneRelocateHistory(ctx, time.Now()); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero PruneRelocateHistory = %v, want ErrControllerClosed", err)
	}

	sfs := osfs.NewScopedFS()
	stateDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	dbName, err := pathalg.ParseLocalRootedDestFor("kakera.db", sfs.LocalPathFlavor())
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(ctx, sqlite.Config{FS: sfs, Dir: stateDir, DBName: dbName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	autoStore, err := newSQLiteAutomationStore(store)
	if err != nil {
		t.Fatal(err)
	}

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	assertRelocateSQLiteInvalidAndZeroEnums(t, ctx, store, autoStore, baseTime)
	assertRelocateSQLiteQueryPruneAndClosed(t, ctx, store, autoStore, baseTime)
}

func assertRelocateSQLiteInvalidAndZeroEnums(
	t *testing.T,
	ctx context.Context,
	store *sqlite.Store,
	autoStore *sqliteAutomationStore,
	baseTime time.Time,
) {
	t.Helper()
	invalidCases := []automation.RelocateHistoryRecord{
		{RuleID: "r1", FromDir: "/dl", Action: automation.RelocateActionKindInvalid, ProcessedAt: baseTime},
		{RuleID: "r1", FromDir: "/dl", Action: automation.RelocateActionError, LocatorKind: automation.RelocateLocatorKind(99), ProcessedAt: baseTime},
		{RuleID: "r1", FromDir: "/dl", Action: automation.RelocateActionError, VerifyMode: automation.RelocateVerifyMode(99), ProcessedAt: baseTime},
		{RuleID: "r1", FromDir: "/dl", Action: automation.RelocateActionError, Protocol: task.Protocol(99), ProcessedAt: baseTime},
	}
	for i, bad := range invalidCases {
		if err := autoStore.InsertRelocateHistory(ctx, bad); !errors.Is(err, automation.ErrInvalidArgument) {
			t.Fatalf("invalid insert[%d] = %v, want ErrInvalidArgument", i, err)
		}
	}
	if _, err := autoStore.ListRelocateHistory(ctx, automation.RelocateHistoryFilter{Action: automation.RelocateActionKind(99)}); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("invalid filter action = %v, want ErrInvalidArgument", err)
	}

	// Zero-value LocatorKind, VerifyMode, and Protocol must persist as "" in SQLite and decode back to *Invalid.
	zeroEnumRec := automation.RelocateHistoryRecord{
		RuleID:       "r-err",
		TaskID:       task.TaskID(11),
		TaskName:     "broken-task",
		Protocol:     task.ProtocolInvalid,
		FromDir:      "/dl/src",
		LocatorKind:  automation.RelocateLocatorKindInvalid,
		LocatorIndex: -1,
		VerifyMode:   automation.RelocateVerifyModeInvalid,
		Action:       automation.RelocateActionError,
		Detail:       "source_check: permission denied",
		ProcessedAt:  baseTime.Add(-2 * time.Hour),
	}
	if err := autoStore.InsertRelocateHistory(ctx, zeroEnumRec); err != nil {
		t.Fatalf("InsertRelocateHistory(zero enums): %v", err)
	}
	rawRecs, rawTotal, err := store.ListRelocateHistory(ctx, sqlite.RelocateHistoryFilter{RuleID: "r-err"})
	if err != nil || rawTotal != 1 || len(rawRecs) != 1 {
		t.Fatalf("raw ListRelocateHistory(r-err) = (%+v, %d, %v)", rawRecs, rawTotal, err)
	}
	if rawRecs[0].LocatorKind != "" || rawRecs[0].VerifyMode != "" || rawRecs[0].Protocol != "" {
		t.Fatalf("zero enums must map to empty string in SQLite, got kind=%q verify=%q proto=%q",
			rawRecs[0].LocatorKind, rawRecs[0].VerifyMode, rawRecs[0].Protocol)
	}
}

func assertRelocateSQLiteQueryPruneAndClosed(
	t *testing.T,
	ctx context.Context,
	store *sqlite.Store,
	autoStore *sqliteAutomationStore,
	baseTime time.Time,
) {
	t.Helper()
	dryRec := automation.RelocateHistoryRecord{
		RuleID:       "r-dry",
		TaskID:       task.TaskID(12),
		TaskName:     "movie.mkv",
		Protocol:     task.ProtocolBitTorrent,
		FromDir:      "/dl/src",
		ToDir:        "/data/movies",
		LocatorKind:  automation.RelocateLocatorHTTPJSON,
		LocatorIndex: 0,
		VerifyMode:   automation.RelocateVerifyModeQuickHash,
		Action:       automation.RelocateActionDryRun,
		Detail:       "dry_run",
		ProcessedAt:  baseTime,
	}
	oldRec := automation.RelocateHistoryRecord{
		RuleID:       "r-old",
		TaskID:       task.TaskID(13),
		TaskName:     "old.iso",
		Protocol:     task.ProtocolHTTP,
		FromDir:      "/dl/src",
		ToDir:        "/data/archive",
		LocatorKind:  automation.RelocateLocatorPathRewrite,
		LocatorIndex: 1,
		VerifyMode:   automation.RelocateVerifyModeSize,
		Action:       automation.RelocateActionRelocated,
		ProcessedAt:  baseTime.Add(-48 * time.Hour),
	}
	if err := autoStore.InsertRelocateHistory(ctx, dryRec); err != nil {
		t.Fatalf("InsertRelocateHistory(dry_run): %v", err)
	}
	if err := autoStore.InsertRelocateHistory(ctx, oldRec); err != nil {
		t.Fatalf("InsertRelocateHistory(old): %v", err)
	}

	errPage, err := autoStore.ListRelocateHistory(ctx, automation.RelocateHistoryFilter{RuleID: "r-err"})
	if err != nil || errPage.Total != 1 || len(errPage.Items) != 1 {
		t.Fatalf("ListRelocateHistory(r-err) = (%+v, %v)", errPage, err)
	}
	gotErr := errPage.Items[0]
	if gotErr.LocatorKind != automation.RelocateLocatorKindInvalid ||
		gotErr.VerifyMode != automation.RelocateVerifyModeInvalid ||
		gotErr.Protocol != task.ProtocolInvalid ||
		gotErr.Action != automation.RelocateActionError ||
		gotErr.LocatorIndex != -1 {
		t.Fatalf("decoded zero-enum record mismatch: %+v", gotErr)
	}

	dryPage, err := autoStore.ListRelocateHistory(ctx, automation.RelocateHistoryFilter{Action: automation.RelocateActionDryRun})
	if err != nil || dryPage.Total != 1 || len(dryPage.Items) != 1 {
		t.Fatalf("ListRelocateHistory(dry_run) = (%+v, %v)", dryPage, err)
	}
	if gotDry := dryPage.Items[0]; gotDry.Action != automation.RelocateActionDryRun ||
		gotDry.LocatorKind != automation.RelocateLocatorHTTPJSON ||
		gotDry.VerifyMode != automation.RelocateVerifyModeQuickHash ||
		gotDry.Protocol != task.ProtocolBitTorrent ||
		gotDry.ToDir != "/data/movies" {
		t.Fatalf("decoded dry_run record mismatch: %+v", gotDry)
	}

	pruned, err := autoStore.PruneRelocateHistory(ctx, baseTime.Add(-24*time.Hour))
	if err != nil || pruned != 1 {
		t.Fatalf("PruneRelocateHistory = (%d, %v), want (1, nil)", pruned, err)
	}
	afterPrune, err := autoStore.ListRelocateHistory(ctx, automation.RelocateHistoryFilter{})
	if err != nil || afterPrune.Total != 2 || len(afterPrune.Items) != 2 {
		t.Fatalf("after prune page = (%+v, %v), want total=2", afterPrune, err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
	if err := autoStore.InsertRelocateHistory(ctx, dryRec); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("closed InsertRelocateHistory = %v, want ErrControllerClosed", err)
	}
	if _, err := autoStore.ListRelocateHistory(ctx, automation.RelocateHistoryFilter{}); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("closed ListRelocateHistory = %v, want ErrControllerClosed", err)
	}
	if _, err := autoStore.PruneRelocateHistory(ctx, baseTime); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("closed PruneRelocateHistory = %v, want ErrControllerClosed", err)
	}
}

func TestAutomationRelocateHolder_LifecycleHotReloadRollbackMetricsAndEnvSecret(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	ctx := context.Background()
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "src")
	dstDir := filepath.Join(tmp, "dst")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const (
		secretEnvName = "KAKERA_RELOCATE_SECRET_DEMO"
		secretEnvVal  = "Bearer demo-env-token-9911"
		fileName      = "verified-movie.bin"
	)
	payload := make([]byte, 16384)
	for i := range payload {
		payload[i] = byte((i*31 + 7) & 0xff)
	}
	if err := os.WriteFile(filepath.Join(dstDir, fileName), payload, 0o600); err != nil {
		t.Fatal(err)
	}

	var gotAuth atomic.Value
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"code":200,"data":[{"dest":%q}]}`, dstDir)
	}))
	t.Cleanup(httpSrv.Close)

	cfgPath := filepath.Join(tmp, "kakera.yaml")
	writeYAMLFile(t, cfgPath, fmt.Sprintf(`
server:
  secret: "relocate-holder-sec"
storage:
  state_dir: %q
api:
  enabled: true
webui:
  enabled: false
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
automation:
  enabled: true
  relocate:
    enabled: true
    poll_interval: "1h"
    event_debounce: "0s"
    rules:
      - id: "r-http"
        enabled: true
        match:
          protocols: ["bt"]
          states: ["paused"]
          source_prefixes: [%q]
        source_check: "any_missing"
        verify_mode: "auto"
        locators:
          - type: "http_json"
            scope: "pass"
            method: "GET"
            url: "%s/done"
            header_env:
              Authorization: %q
            extract_spec:
              ok_path: "code"
              ok_equals: 200
              items_path: "data"
              extract:
                - path: "dest"
            allowed_roots: [%q]
        action:
          auto_resume: false
          resume: false
`, filepath.Join(tmp, "state"), srcDir, httpSrv.URL, secretEnvName, dstDir))

	flags := &cli.ServeFlags{
		ConfigPath: algebraic.Some(cfgPath),
		Dir:        algebraic.Some(srcDir),
		ListenAddr: algebraic.Some("127.0.0.1"),
		ListenPort: algebraic.Some(0),
	}
	stack := newShutdownStack(defaultShutdownGrace)
	stderr := &lockedBuffer{}
	env := staticEnv{secretEnvName: secretEnvVal}
	daemon, err := wireDaemon(ctx, flags, env, stderr, stack, func(bool) {})
	if err != nil {
		_ = stack.Shutdown(context.Background())
		t.Fatalf("wireDaemon: %v (stderr=%s)", err, stderr.String())
	}
	t.Cleanup(func() {
		_ = stack.Shutdown(context.Background())
		if daemon.logCloser != nil {
			_ = daemon.logCloser.Close()
		}
	})

	if !daemon.automationEnabled || !daemon.relocateEnabled {
		t.Fatalf("expected relocateEnabled=true at startup, got auto=%v relocate=%v", daemon.automationEnabled, daemon.relocateEnabled)
	}
	holder := daemon.reloader.autoHolder
	if holder == nil || !holder.IsValid() {
		t.Fatal("expected valid autoHolder")
	}
	waitForRelocateInitialPass(t, holder, 5*time.Second)

	// Add a paused BT task pointing to srcDir (file is missing from srcDir and exists with valid SHA-1 in dstDir).
	btTaskID, err := holder.deps.enqueuer.AddTorrent(ctx, automation.EnqueueTorrentRequest{
		MetaBlob: buildRealHashTestTorrent(fileName, payload),
		Paused:   true,
	})
	if err != nil {
		t.Fatalf("AddTorrent: %v", err)
	}

	// 1. TestRelocateRule verifies env secret injection via ports.EnvPort + cryptographic piece verification.
	testRes, err := holder.TestRelocateRule(ctx, automation.RelocateTestRequest{
		RuleID: "r-http",
		TaskID: btTaskID,
	})
	if err != nil {
		t.Fatalf("TestRelocateRule: %v", err)
	}
	if auth, _ := gotAuth.Load().(string); auth != secretEnvVal {
		t.Fatalf("HTTP server Authorization = %q, want %q (injected via ports.EnvPort)", auth, secretEnvVal)
	}
	if len(testRes.Tasks) != 1 || testRes.Tasks[0].Decision != automation.RelocateTestDecisionWouldRelocate ||
		testRes.Tasks[0].VerifyMode != automation.RelocateVerifyModeQuickHash {
		t.Fatalf("unexpected TestRelocateRule result: %+v", testRes)
	}

	// 2. ReconcileRelocate performs real MoveLocation and persists history + updates metrics.
	recRes, err := holder.ReconcileRelocate(ctx, automation.RelocateReconcileRequest{
		RuleID: "r-http",
		TaskID: btTaskID,
	})
	if err != nil {
		t.Fatalf("ReconcileRelocate: %v", err)
	}
	if recRes.Relocated != 1 {
		t.Fatalf("ReconcileRelocate relocated = %d, want 1 (%+v)", recRes.Relocated, recRes)
	}
	histPage, err := holder.ListRelocateHistory(ctx, automation.RelocateHistoryFilter{RuleID: "r-http", TaskID: btTaskID})
	if err != nil || histPage.Total != 1 || len(histPage.Items) != 1 || histPage.Items[0].Action != automation.RelocateActionRelocated {
		t.Fatalf("ListRelocateHistory = (%+v, %v), want 1 relocated item", histPage, err)
	}
	stBefore, gEn, rEn, mBefore, err := holder.RelocateStatus(ctx)
	if err != nil || !gEn || !rEn || !stBefore.Enabled || mBefore.RulesActive != 1 || mBefore.RelocatedTotal < 1 || mBefore.RunsTotal < 1 || stBefore.LastRunAt.IsZero() {
		t.Fatalf("RelocateStatus before reload mismatch: snap=%+v g=%v r=%v m=%+v err=%v", stBefore, gEn, rEn, mBefore, err)
	}

	// 3. Hot-reload: update poll_interval and add a second rule; cumulative metrics & LastRunAt must survive.
	assertRelocateHotReloadAndRollback(t, ctx, daemon, holder, srcDir, dstDir, mBefore, stBefore.LastRunAt)

	// 4. Clean LIFO shutdown closes relocate controller cleanly and fails closed afterward.
	assertRelocateHolderShutdownFailClosed(t, ctx, stack, holder, mBefore)
}

func assertRelocateHolderShutdownFailClosed(
	t *testing.T,
	ctx context.Context,
	stack *shutdownStack,
	holder *automationHolder,
	mBefore automation.RelocateMetricsSnapshot,
) {
	t.Helper()
	if err := stack.Shutdown(ctx); err != nil {
		t.Fatalf("stack.Shutdown: %v", err)
	}
	if holder.IsValid() {
		t.Fatal("holder must be invalid after Shutdown")
	}
	if _, _, _, _, err := holder.RelocateStatus(ctx); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("RelocateStatus after shutdown = %v, want ErrControllerClosed", err)
	}
	if _, err := holder.ReconcileRelocate(ctx, automation.RelocateReconcileRequest{}); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("ReconcileRelocate after shutdown = %v, want ErrControllerClosed", err)
	}
	if _, err := holder.TestRelocateRule(ctx, automation.RelocateTestRequest{RuleID: "r-http"}); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("TestRelocateRule after shutdown = %v, want ErrControllerClosed", err)
	}
	if _, err := holder.ListRelocateHistory(ctx, automation.RelocateHistoryFilter{}); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("ListRelocateHistory after shutdown = %v, want ErrControllerClosed", err)
	}
	if mClosed := holder.RelocateMetrics(); mClosed.RulesActive != 0 || mClosed.RelocatedTotal < mBefore.RelocatedTotal {
		t.Fatalf("RelocateMetrics after shutdown = %+v, want RulesActive=0 and preserved RelocatedTotal>=%d", mClosed, mBefore.RelocatedTotal)
	}
}

func assertRelocateHotReloadAndRollback(
	t *testing.T,
	ctx context.Context,
	daemon *wiredDaemon,
	holder *automationHolder,
	srcDir, dstDir string,
	mBefore automation.RelocateMetricsSnapshot,
	lastRunBefore time.Time,
) {
	t.Helper()
	r := daemon.reloader

	// Patch: add a 2nd rule + change poll_interval.
	patchAdd := makeSparse(t, map[string]any{
		"automation.relocate.poll_interval": "30m",
		"automation.relocate.rules": []map[string]any{
			{
				"id":      "r-rewrite-1",
				"enabled": true,
				"match":   map[string]any{"source_prefixes": []string{srcDir}, "protocols": []string{"bt"}, "states": []string{"paused"}},
				"locators": []map[string]any{
					{"type": "path_rewrite", "from_prefix": srcDir, "to_prefix": dstDir},
				},
			},
			{
				"id":      "r-scan-2",
				"enabled": true,
				"match":   map[string]any{"source_prefixes": []string{srcDir}, "protocols": []string{"bt"}, "states": []string{"paused"}},
				"locators": []map[string]any{
					{"type": "local_scan", "roots": []string{dstDir}, "max_depth": 2},
				},
			},
		},
	})
	if _, err := r.ApplyPatch(ctx, patchAdd, false, true); err != nil {
		t.Fatalf("ApplyPatch(add rules): %v", err)
	}
	stAfterAdd, _, rEn, mAfterAdd, err := holder.RelocateStatus(ctx)
	if err != nil {
		t.Fatalf("RelocateStatus after add: %v", err)
	}
	if !rEn || stAfterAdd.PollInterval.Std() != 30*time.Minute || mAfterAdd.RulesActive != 2 ||
		mAfterAdd.RelocatedTotal < mBefore.RelocatedTotal || mAfterAdd.RunsTotal < mBefore.RunsTotal ||
		stAfterAdd.LastRunAt.Before(lastRunBefore) {
		t.Fatalf("hot-reload add lost state or metrics: snap=%+v m=%+v (before=%+v lastRun=%v)", stAfterAdd, mAfterAdd, mBefore, lastRunBefore)
	}

	// Invalid rule patch must fail closed without disrupting the active 2-rule controller.
	patchBad := makeSparse(t, map[string]any{
		"automation.relocate.rules": []map[string]any{
			{
				"id":       "r-bad",
				"enabled":  true,
				"match":    map[string]any{},
				"locators": []map[string]any{{"type": "local_scan", "roots": []string{dstDir}}},
			},
		},
	})
	if _, err := r.ApplyPatch(ctx, patchBad, false, true); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ApplyPatch(invalid rule) = %v, want config.ErrInvalidConfig", err)
	}
	if mAfterBad := holder.RelocateMetrics(); mAfterBad.RulesActive != 2 {
		t.Fatalf("invalid patch corrupted active relocate controller: %+v", mAfterBad)
	}

	// Disable relocate -> RulesActive drops to 0 while cumulative metrics remain preserved.
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"automation.relocate.enabled": false}), false, true); err != nil {
		t.Fatalf("ApplyPatch(disable): %v", err)
	}
	stDis, gEn, rEn, mDis, err := holder.RelocateStatus(ctx)
	if err != nil || !gEn || rEn || stDis.Enabled || mDis.RulesActive != 0 || mDis.RelocatedTotal < mBefore.RelocatedTotal {
		t.Fatalf("disabled relocate mismatch: snap=%+v g=%v r=%v m=%+v err=%v", stDis, gEn, rEn, mDis, err)
	}

	// Re-enable relocate, then verify commit+rollback restores previous controller and preserves metrics.
	if _, err := r.ApplyPatch(ctx, makeSparse(t, map[string]any{"automation.relocate.enabled": true}), false, true); err != nil {
		t.Fatalf("ApplyPatch(re-enable): %v", err)
	}
	r.mu.Lock()
	nextSnap := r.active
	nextCfg := cloneConfig(r.active.Config)
	nextCfg.Automation.Relocate.Enabled = false
	nextCfg.Automation.Relocate.Rules = nil
	nextSnap.Config = &nextCfg
	staged, err := r.prepareCoreReloadLocked(nextSnap)
	if err != nil {
		r.mu.Unlock()
		t.Fatalf("prepareCoreReloadLocked: %v", err)
	}
	if err := r.commitCoreReloadLocked(ctx, staged); err != nil {
		r.mu.Unlock()
		t.Fatalf("commitCoreReloadLocked: %v", err)
	}
	if m := holder.RelocateMetrics(); m.RulesActive != 0 {
		r.mu.Unlock()
		t.Fatalf("expected RulesActive==0 after commit disable, got %+v", m)
	}
	r.rollbackCoreReloadLocked(ctx, staged)
	r.mu.Unlock()

	if mRestored := holder.RelocateMetrics(); mRestored.RulesActive != 2 || mRestored.RelocatedTotal < mBefore.RelocatedTotal {
		t.Fatalf("rollback failed to restore relocate controller or lost metrics: %+v", mRestored)
	}

	// Canceled context check on RelocateStatus.
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, _, _, err := holder.RelocateStatus(cancelCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RelocateStatus(canceled) = %v, want context.Canceled", err)
	}
}

func TestAutomationRelocateConfigChanged_AllFields(t *testing.T) {
	base := config.DefaultConfig().Automation
	if relocateConfigChanged(base, base) {
		t.Fatal("identical configs must not report relocateConfigChanged")
	}
	sz8M, err := option.ParseByteSize("8M")
	if err != nil {
		t.Fatal(err)
	}
	mutations := []struct {
		name   string
		mutate func(*config.AutomationConfig)
	}{
		{"global.enabled", func(c *config.AutomationConfig) { c.Enabled = !c.Enabled }},
		{"relocate.enabled", func(c *config.AutomationConfig) { c.Relocate.Enabled = !c.Relocate.Enabled }},
		{"poll_interval", func(c *config.AutomationConfig) { c.Relocate.PollInterval = algebraic.FromStdDuration(time.Minute) }},
		{"event_debounce", func(c *config.AutomationConfig) {
			c.Relocate.EventDebounce = algebraic.FromStdDuration(5 * time.Second)
		}},
		{"settle_delay", func(c *config.AutomationConfig) { c.Relocate.SettleDelay = algebraic.FromStdDuration(3 * time.Second) }},
		{"http_timeout", func(c *config.AutomationConfig) { c.Relocate.HTTPTimeout = algebraic.FromStdDuration(30 * time.Second) }},
		{"max_response_bytes", func(c *config.AutomationConfig) { c.Relocate.MaxResponseBytes = sz8M }},
		{"history_retention_days", func(c *config.AutomationConfig) { c.Relocate.HistoryRetentionDays = 30 }},
		{"rules", func(c *config.AutomationConfig) {
			c.Relocate.Rules = []automation.RelocateRuleConfig{{ID: "r1"}}
		}},
	}
	for _, tc := range mutations {
		next := base
		tc.mutate(&next)
		if !relocateConfigChanged(base, next) {
			t.Errorf("relocateConfigChanged missed change to %s", tc.name)
		}
	}
}

func TestAutomationHolder_CommitRelocateFailureRollsBackWatchAndRSS(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()
	sfs, store, eng, _ := newRelocateTestEngineFixture(t)
	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fetcher.Close() }()

	watchFS, err := newOSFSWatchFSAdapter(sfs)
	if err != nil {
		t.Fatal(err)
	}
	enq, err := newEngineTaskEnqueuer(eng)
	if err != nil {
		t.Fatal(err)
	}
	relAdapter, err := newEngineRelocateAdapter(eng)
	if err != nil {
		t.Fatal(err)
	}
	autoStore, err := newSQLiteAutomationStore(store)
	if err != nil {
		t.Fatal(err)
	}
	httpProvider, err := newFetcherHTTPProvider(fetcher)
	if err != nil {
		t.Fatal(err)
	}
	holder, err := newAutomationHolder(ctx, automationDeps{
		clk:            sys.NewRealClock(),
		entropy:        sys.NewCryptoEntropy(),
		watchFS:        watchFS,
		relocateFS:     watchFS,
		enqueuer:       enq,
		relocateTasks:  relAdapter,
		relocateEvents: relAdapter,
		watchStore:     autoStore,
		rssStore:       autoStore,
		relocateStore:  autoStore,
		httpProvider:   httpProvider,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()

	prevCfg := config.DefaultConfig()
	if err := holder.Apply(prevCfg); err != nil {
		t.Fatalf("Apply(prevCfg): %v", err)
	}

	nextCfg := config.DefaultConfig()
	nextCfg.Automation.Enabled = true
	nextCfg.Automation.Watch.Enabled = true
	nextCfg.Automation.RSS.Enabled = true
	nextCfg.Automation.Relocate.Enabled = true

	staged, err := holder.Prepare(prevCfg, nextCfg)
	if err != nil {
		t.Fatalf("Prepare(nextCfg): %v", err)
	}
	// Pre-start the staged relocate controller so Commit fails in commitRelocate (ErrControllerStarted),
	// exercising full rollback of watch, rss, and relocate back to prevCfg.
	if err := staged.relocate.next.Start(ctx); err != nil {
		t.Fatalf("pre-start staged relocate: %v", err)
	}
	if err := holder.Commit(staged); !errors.Is(err, automation.ErrControllerStarted) {
		t.Fatalf("Commit(pre-started relocate) = %v, want ErrControllerStarted", err)
	}

	wSnap, gEn, wEn, _, err := holder.WatchStatus(ctx)
	if err != nil || gEn || wEn || wSnap.Enabled {
		t.Fatalf("watch not rolled back after relocate commit failure: snap=%+v g=%v w=%v err=%v", wSnap, gEn, wEn, err)
	}
	rSnap, rgEn, rEn, _, err := holder.RelocateStatus(ctx)
	if err != nil || rgEn || rEn || rSnap.Enabled {
		t.Fatalf("relocate not rolled back after commit failure: snap=%+v g=%v r=%v err=%v", rSnap, rgEn, rEn, err)
	}
}
