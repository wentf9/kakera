package main

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/sys"
)

type stubMaintFS struct {
	flavor  pathalg.LocalPathFlavor
	mu      sync.Mutex
	avail   uint64
	availBy map[string]uint64
}

func (f *stubMaintFS) LocalPathFlavor() pathalg.LocalPathFlavor { return f.flavor }
func (f *stubMaintFS) EnsureRoot(pathalg.LocalDir, fs.FileMode) error {
	return nil
}
func (f *stubMaintFS) StatSpace(dir pathalg.LocalDir) (ports.DiskSpaceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.availBy[dir.Raw()]; ok {
		return ports.DiskSpaceInfo{AvailableBytes: v}, nil
	}
	return ports.DiskSpaceInfo{AvailableBytes: f.avail}, nil
}
func (f *stubMaintFS) WithRoot(pathalg.LocalDir, func(ports.RootHandle) error) error {
	return ports.ErrNotFound
}
func (f *stubMaintFS) OpenRandomAccess(pathalg.LocalDir, pathalg.LocalRootedDest, fs.FileMode) (ports.RandomAccessFile, error) {
	return nil, ports.ErrNotFound
}
func (f *stubMaintFS) RenameAcrossDirs(pathalg.LocalDir, pathalg.LocalRootedDest, pathalg.LocalDir, pathalg.LocalRootedDest) error {
	return ports.ErrNotFound
}

func TestMaintenanceHolder_HotReloadPreservesCounters(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	clk := sys.NewRealClock()
	flavor := pathalg.LocalPathFlavorPOSIX
	if runtime.GOOS == "windows" {
		flavor = pathalg.LocalPathFlavorWindows
	}
	dir1, err := pathalg.ParseLocalDirFor(filepath.Clean(t.TempDir()), flavor)
	if err != nil {
		t.Fatal(err)
	}
	dir2, err := pathalg.ParseLocalDirFor(filepath.Clean(t.TempDir()), flavor)
	if err != nil {
		t.Fatal(err)
	}
	sfs := &stubMaintFS{
		flavor:  flavor,
		avail:   100,
		availBy: map[string]uint64{dir1.Raw(): 100, dir2.Raw(): 2000},
	}
	gid1, err := task.GIDFromTaskID(1)
	if err != nil {
		t.Fatal(err)
	}
	gid2, err := task.GIDFromTaskID(2)
	if err != nil {
		t.Fatal(err)
	}
	now := clk.Now()

	mh, err := newMaintenanceHolder(ctx, maintenanceDeps{
		clk: clk, fs: sfs,
		listFn: func(context.Context, sys.HistoryCleanupScope) ([]sys.HistoryCandidate, error) {
			return []sys.HistoryCandidate{
				{ID: 1, GID: gid1, State: task.StateCompleted, CompletedAt: algebraic.Some(now.Add(-48 * time.Hour)), UpdatedAt: now},
				{ID: 2, GID: gid2, State: task.StateCompleted, CompletedAt: algebraic.Some(now.Add(-1 * time.Hour)), UpdatedAt: now},
			}, nil
		},
		deleteFn: func(context.Context, task.GID) error { return nil },
		inspectFn: func(context.Context) ([]sys.DiskGuardTask, error) {
			return []sys.DiskGuardTask{{GID: gid2, State: task.StatePending, TargetDir: dir1}}, nil
		},
		pauseFn: func(context.Context, task.GID) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mh.Close() }()

	cfgOff := config.DefaultConfig()
	cfgOff.Storage.Dir = dir1.Raw()
	if err := mh.Apply(cfgOff, dir1, algebraic.None[pathalg.LocalDir]()); err != nil {
		t.Fatal(err)
	}
	if snap := mh.Metrics(); snap.HistoryCleanupDeletedTotal != 0 || snap.DiskGuardPausesTotal != 0 || snap.DiskGuardLowSpace {
		t.Fatalf("disabled metrics = %+v, want zeros", snap)
	}

	cfgOn := config.DefaultConfig()
	cfgOn.Storage.Dir = dir1.Raw()
	cfgOn.Storage.HistoryMaxItems = 1
	cfgOn.Storage.HistoryCleanupInterval = algebraic.FromStdDuration(time.Hour)
	minFree, err := option.NewByteSize(500)
	if err != nil {
		t.Fatal(err)
	}
	cfgOn.Storage.DiskSpaceMinFree = minFree
	cfgOn.Storage.DiskSpaceCheckInterval = algebraic.FromStdDuration(time.Hour)

	staged, err := mh.Prepare(cfgOff, cfgOn, dir1, algebraic.None[pathalg.LocalDir]())
	if err != nil {
		t.Fatalf("Prepare enable: %v", err)
	}
	if err := mh.Commit(staged); err != nil {
		t.Fatalf("Commit enable: %v", err)
	}
	for {
		snap := mh.Metrics()
		if snap.HistoryCleanupDeletedTotal >= 1 && snap.DiskGuardLowSpace && snap.DiskGuardPausesTotal >= 1 {
			break
		}
		runtime.Gosched()
	}

	cfgDir2 := config.DefaultConfig()
	*cfgDir2 = *cfgOn
	cfgDir2.Storage.Dir = dir2.Raw()
	stagedDir, err := mh.Prepare(cfgOn, cfgDir2, dir2, algebraic.None[pathalg.LocalDir]())
	if err != nil {
		t.Fatalf("Prepare dir change: %v", err)
	}
	if stagedDir == nil || stagedDir.disk == nil || stagedDir.hist != nil {
		t.Fatalf("expected disk-only staged reload, got %+v", stagedDir)
	}
	if err := mh.Commit(stagedDir); err != nil {
		t.Fatalf("Commit dir change: %v", err)
	}
	if snap := mh.Metrics(); snap.DiskGuardPausesTotal < 1 || snap.HistoryCleanupDeletedTotal < 1 {
		t.Fatalf("dir change lost counters: %+v", snap)
	}

	prevSnap := mh.Metrics()
	mh.Rollback(cfgOff, dir1, algebraic.None[pathalg.LocalDir]())
	after := mh.Metrics()
	if after.HistoryCleanupDeletedTotal < prevSnap.HistoryCleanupDeletedTotal ||
		after.DiskGuardPausesTotal < prevSnap.DiskGuardPausesTotal ||
		after.DiskGuardLowSpace {
		t.Fatalf("rollback metrics mismatch: before=%+v after=%+v", prevSnap, after)
	}
}

func TestConfigReloader_MaintenanceHotReloadAndRollback(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()
	storeDir := filepath.Clean(t.TempDir())
	initial := "storage:\n  dir: " + storeDir + "\n"
	h := newCoreReloaderHarness(t, initial, nil, true, true, true, nil)
	flavor := pathalg.LocalPathFlavorPOSIX
	if runtime.GOOS == "windows" {
		flavor = pathalg.LocalPathFlavorWindows
	}
	dir, err := pathalg.ParseLocalDirFor(storeDir, flavor)
	if err != nil {
		t.Fatal(err)
	}
	clk := sys.NewRealClock()
	sfs := &stubMaintFS{flavor: flavor, avail: 100}
	gid1, err := task.GIDFromTaskID(1)
	if err != nil {
		t.Fatal(err)
	}
	gid2, err := task.GIDFromTaskID(2)
	if err != nil {
		t.Fatal(err)
	}
	now := clk.Now()
	mh, err := newMaintenanceHolder(ctx, maintenanceDeps{
		clk: clk, fs: sfs,
		listFn: func(context.Context, sys.HistoryCleanupScope) ([]sys.HistoryCandidate, error) {
			return []sys.HistoryCandidate{
				{ID: 1, GID: gid1, State: task.StateCompleted, CompletedAt: algebraic.Some(now.Add(-48 * time.Hour)), UpdatedAt: now},
				{ID: 2, GID: gid2, State: task.StateCompleted, CompletedAt: algebraic.Some(now.Add(-1 * time.Hour)), UpdatedAt: now},
			}, nil
		},
		deleteFn: func(context.Context, task.GID) error { return nil },
		inspectFn: func(context.Context) ([]sys.DiskGuardTask, error) {
			return []sys.DiskGuardTask{{GID: gid2, State: task.StatePending, TargetDir: dir}}, nil
		},
		pauseFn: func(context.Context, task.GID) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mh.Close() })
	if err := mh.Apply(h.reloader.active.Config, dir, algebraic.None[pathalg.LocalDir]()); err != nil {
		t.Fatal(err)
	}
	h.reloader.maintHolder = mh

	errSched := errors.New("injected sched commit failure")
	h.mu.Lock()
	h.schedErr = func(context.Context, option.ByteRate) error { return errSched }
	h.mu.Unlock()
	bothPatch := makeSparse(t, map[string]any{
		"schedule.enabled":                  true,
		"schedule.windows":                  []map[string]any{{"start": "00:00", "end": "24:00", "limit": "1M"}},
		"storage.history_max_items":         1,
		"storage.history_cleanup_interval":  "1h",
		"storage.disk_space_min_free":       "500",
		"storage.disk_space_check_interval": "1h",
	})
	if _, err := h.reloader.ApplyPatch(ctx, bothPatch, false, false); !errors.Is(err, errSched) {
		t.Fatalf("ApplyPatch with sched failure err = %v, want %v", err, errSched)
	}
	if snap := mh.Metrics(); snap.HistoryCleanupDeletedTotal != 0 || snap.DiskGuardLowSpace || snap.DiskGuardPausesTotal != 0 {
		t.Fatalf("aborted stagedMaint leaked into active metrics: %+v", snap)
	}

	h.mu.Lock()
	h.schedErr = nil
	h.mu.Unlock()
	enablePatch := makeSparse(t, map[string]any{
		"storage.history_max_items":         1,
		"storage.history_cleanup_interval":  "1h",
		"storage.disk_space_min_free":       "500",
		"storage.disk_space_check_interval": "1h",
	})
	if _, err := h.reloader.ApplyPatch(ctx, enablePatch, false, false); err != nil {
		t.Fatalf("ApplyPatch enable: %v", err)
	}
	for {
		snap := mh.Metrics()
		if snap.HistoryCleanupDeletedTotal >= 1 && snap.DiskGuardLowSpace && snap.DiskGuardPausesTotal >= 1 {
			break
		}
		runtime.Gosched()
	}

	prevSnap := mh.Metrics()
	h.reloader.mu.Lock()
	nextSnap := h.reloader.active
	nextCfg := cloneConfig(h.reloader.active.Config)
	nextCfg.Storage.HistoryMaxItems = 0
	zeroFree, err := option.NewByteSize(0)
	if err != nil {
		t.Fatal(err)
	}
	nextCfg.Storage.DiskSpaceMinFree = zeroFree
	nextSnap.Config = &nextCfg
	staged, err := h.reloader.prepareCoreReloadLocked(nextSnap, nil)
	if err != nil {
		h.reloader.mu.Unlock()
		t.Fatalf("prepareCoreReloadLocked disable: %v", err)
	}
	if err := h.reloader.commitCoreReloadLocked(ctx, staged); err != nil {
		h.reloader.mu.Unlock()
		t.Fatalf("commitCoreReloadLocked disable: %v", err)
	}
	if snap := mh.Metrics(); snap.DiskGuardLowSpace {
		h.reloader.mu.Unlock()
		t.Fatalf("expected low-space cleared when disabled, got %+v", snap)
	}
	h.reloader.rollbackCoreReloadLocked(ctx, staged)
	h.reloader.mu.Unlock()
	for {
		snap := mh.Metrics()
		if snap.DiskGuardLowSpace && snap.HistoryCleanupDeletedTotal >= prevSnap.HistoryCleanupDeletedTotal && snap.DiskGuardPausesTotal >= prevSnap.DiskGuardPausesTotal {
			break
		}
		runtime.Gosched()
	}
}
