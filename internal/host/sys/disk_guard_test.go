package sys_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type fakeSpaceFS struct {
	flavor pathalg.LocalPathFlavor
	mu     sync.Mutex
	spaces map[string]ports.DiskSpaceInfo
	errs   map[string]error
	calls  []string
}

func newFakeSpaceFS(flavor pathalg.LocalPathFlavor) *fakeSpaceFS {
	return &fakeSpaceFS{flavor: flavor, spaces: make(map[string]ports.DiskSpaceInfo), errs: make(map[string]error)}
}

func (f *fakeSpaceFS) LocalPathFlavor() pathalg.LocalPathFlavor { return f.flavor }
func (f *fakeSpaceFS) EnsureRoot(pathalg.LocalDir, fs.FileMode) error {
	return errors.New("unsupported")
}
func (f *fakeSpaceFS) StatSpace(dir pathalg.LocalDir) (ports.DiskSpaceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := dir.Raw()
	f.calls = append(f.calls, key)
	if f.flavor == pathalg.LocalPathFlavorWindows {
		key = strings.ToLower(key)
	}
	if err, ok := f.errs[key]; ok {
		return ports.DiskSpaceInfo{}, err
	}
	if info, ok := f.spaces[key]; ok {
		return info, nil
	}
	return ports.DiskSpaceInfo{}, ports.ErrNotFound
}
func (f *fakeSpaceFS) WithRoot(pathalg.LocalDir, func(ports.RootHandle) error) error {
	return errors.New("unsupported")
}
func (f *fakeSpaceFS) OpenRandomAccess(pathalg.LocalDir, pathalg.LocalRootedDest, fs.FileMode) (ports.RandomAccessFile, error) {
	return nil, errors.New("unsupported")
}
func (f *fakeSpaceFS) OpenRandomAccessReadOnly(pathalg.LocalDir, pathalg.LocalRootedDest) (ports.RandomAccessFile, error) {
	return nil, errors.New("unsupported")
}
func (f *fakeSpaceFS) RenameAcrossDirs(pathalg.LocalDir, pathalg.LocalRootedDest, pathalg.LocalDir, pathalg.LocalRootedDest) error {
	return errors.New("unsupported")
}
func (f *fakeSpaceFS) Close() error { return nil }

func dgDir(t *testing.T, raw string, flavor pathalg.LocalPathFlavor) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, flavor)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDiskGuard_ValidationAndZeroValue(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeScheduleClock(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
	fs := newFakeSpaceFS(pathalg.LocalPathFlavorPOSIX)
	noopInspect := func(context.Context) ([]sys.DiskGuardTask, error) { return nil, nil }
	noopPause := func(context.Context, task.TaskID) error { return nil }

	var zero sys.DiskSpaceGuardController
	if zero.Enabled() || zero.Snapshot().LowSpace {
		t.Fatal("zero DiskSpaceGuardController must be disabled")
	}
	if err := zero.Start(context.Background()); !errors.Is(err, sys.ErrSchedulerClosed) {
		t.Fatalf("zero Start err = %v", err)
	}
	if err := zero.CheckNow(context.Background()); !errors.Is(err, sys.ErrSchedulerClosed) {
		t.Fatalf("zero CheckNow err = %v", err)
	}
	if err := zero.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := sys.NewDiskSpaceGuardController(sys.DiskSpaceGuardConfig{
		Clock: clk, FS: fs, InspectTasks: noopInspect, PauseTask: noopPause,
		Policy: sys.DiskSpaceGuardPolicy{MinFreeBytes: 100, CheckInterval: algebraic.FromStdDuration(500 * time.Millisecond)},
	}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatal("expected interval < 1s rejection")
	}
	if _, err := sys.NewDiskSpaceGuardController(sys.DiskSpaceGuardConfig{
		FS: fs, InspectTasks: noopInspect, PauseTask: noopPause,
	}); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatal("expected nil Clock rejection")
	}
}

func TestDiskGuard_PauseOrderCrossVolumeAndRecovery(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeScheduleClock(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
	fs := newFakeSpaceFS(pathalg.LocalPathFlavorPOSIX)
	dl := dgDir(t, "/dl", pathalg.LocalPathFlavorPOSIX)
	tmpLow := dgDir(t, "/tmp-low", pathalg.LocalPathFlavorPOSIX)
	healthy := dgDir(t, "/healthy", pathalg.LocalPathFlavorPOSIX)
	missing := dgDir(t, "/missing", pathalg.LocalPathFlavorPOSIX)
	fs.spaces["/dl"] = ports.DiskSpaceInfo{AvailableBytes: 2000}
	fs.spaces["/tmp-low"] = ports.DiskSpaceInfo{AvailableBytes: 100}
	fs.spaces["/healthy"] = ports.DiskSpaceInfo{AvailableBytes: 9000}
	fs.errs["/missing"] = ports.ErrNotFound

	tasks := []sys.DiskGuardTask{
		{ID: task.TaskID(1), State: task.StateActive, TargetDir: dl, TempDir: algebraic.Some(tmpLow)},
		{ID: task.TaskID(2), State: task.StatePending, TargetDir: dl, TempDir: algebraic.Some(tmpLow)},
		{ID: task.TaskID(3), State: task.StateResolving, TargetDir: tmpLow},
		{ID: task.TaskID(4), State: task.StateVerifying, TargetDir: tmpLow},
		{ID: task.TaskID(5), State: task.StatePending, TargetDir: tmpLow},
		{ID: task.TaskID(6), State: task.StateSeeding, TargetDir: tmpLow},
		{ID: task.TaskID(7), State: task.StateFinalizing, TargetDir: tmpLow},
		{ID: task.TaskID(8), State: task.StateActive, TargetDir: healthy},
	}

	var paused []task.TaskID
	ctrl, err := sys.NewDiskSpaceGuardController(sys.DiskSpaceGuardConfig{
		Clock: clk, FS: fs,
		Policy:       sys.DiskSpaceGuardPolicy{MinFreeBytes: 500, DefaultDirs: []pathalg.LocalDir{dl, missing}},
		InspectTasks: func(context.Context) ([]sys.DiskGuardTask, error) { return tasks, nil },
		PauseTask:    func(_ context.Context, id task.TaskID) error { paused = append(paused, id); return nil },
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	if err := ctrl.CheckNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []task.TaskID{task.TaskID(2), task.TaskID(5), task.TaskID(1), task.TaskID(3), task.TaskID(4)}
	if !slices.Equal(paused, want) {
		t.Fatalf("paused order = %v, want %v (Pending before Active/Resolving/Verifying; no Seeding/Finalizing/healthy)", paused, want)
	}
	snap := ctrl.Snapshot()
	if !snap.LowSpace || snap.MinAvailableBytes != 100 || snap.PausesTotal != 5 {
		t.Fatalf("unexpected low snapshot: %+v", snap)
	}

	fs.mu.Lock()
	fs.spaces["/tmp-low"] = ports.DiskSpaceInfo{AvailableBytes: 5000}
	fs.mu.Unlock()
	if err := ctrl.CheckNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap2 := ctrl.Snapshot()
	if snap2.LowSpace || snap2.MinAvailableBytes != 2000 || snap2.PausesTotal != 5 {
		t.Fatalf("unexpected recovery snapshot: %+v", snap2)
	}
}

func TestDiskGuard_EventWakeAndWindowsDedup(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeScheduleClock(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
	fs := newFakeSpaceFS(pathalg.LocalPathFlavorWindows)
	dUpper := dgDir(t, `C:\Downloads`, pathalg.LocalPathFlavorWindows)
	dLower := dgDir(t, `c:\downloads`, pathalg.LocalPathFlavorWindows)
	fs.spaces[`c:\downloads`] = ports.DiskSpaceInfo{AvailableBytes: 50}

	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 16})
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	var mu sync.Mutex
	var cur []sys.DiskGuardTask
	pausedCh := make(chan task.TaskID, 4)

	ctrl, err := sys.NewDiskSpaceGuardController(sys.DiskSpaceGuardConfig{
		Clock: clk, FS: fs,
		Policy: sys.DiskSpaceGuardPolicy{
			MinFreeBytes:  500,
			CheckInterval: algebraic.FromStdDuration(time.Hour),
			DefaultDirs:   []pathalg.LocalDir{dUpper, dLower},
		},
		InspectTasks: func(context.Context) ([]sys.DiskGuardTask, error) {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(cur), nil
		},
		PauseTask: func(_ context.Context, id task.TaskID) error {
			pausedCh <- id
			return nil
		},
		SubscribeEvents: func(context.Context) (*events.SystemSubscription, error) { return bus.Subscribe() },
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ctrl.Close() }()

	for !ctrl.Snapshot().LowSpace {
		runtime.Gosched()
	}
	fs.mu.Lock()
	calls := len(fs.calls)
	fs.mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected 1 deduped Windows StatSpace call, got %d (%v)", calls, fs.calls)
	}

	id := task.TaskID(42)
	mu.Lock()
	cur = []sys.DiskGuardTask{{ID: id, State: task.StatePending, TargetDir: dLower}}
	mu.Unlock()
	meta, err := events.NewEventMeta(1, clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	ev, err := events.NewTaskAdded(meta, id, task.ProtocolHTTP)
	if err != nil {
		t.Fatal(err)
	}
	if err := bus.Publish(ev); err != nil {
		t.Fatal(err)
	}

	if got := <-pausedCh; got != id {
		t.Fatalf("event wake paused %s, want %s", got, id)
	}

	id2 := task.TaskID(43)
	mu.Lock()
	cur = []sys.DiskGuardTask{{ID: id2, State: task.StateActive, TargetDir: dLower}}
	mu.Unlock()
	meta2, err := events.NewEventMeta(2, clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	ev2, err := events.NewTaskStateChanged(meta2, id2, task.StatePaused, task.StateActive)
	if err != nil {
		t.Fatal(err)
	}
	if err := bus.Publish(ev2); err != nil {
		t.Fatal(err)
	}

	if got := <-pausedCh; got != id2 {
		t.Fatalf("state-change wake paused %s, want %s", got, id2)
	}
	if err := ctrl.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Close(); err != nil {
		t.Fatalf("idempotent Close: %v", err)
	}
}

func TestDiskGuard_GlobalConfigChangedDoesNotTrigger(t *testing.T) {
	defer goleak.VerifyNone(t)
	synctest.Test(t, func(t *testing.T) {
		clk := newFakeScheduleClock(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
		fs := newFakeSpaceFS(pathalg.LocalPathFlavorPOSIX)
		lowDir := dgDir(t, "/low", pathalg.LocalPathFlavorPOSIX)
		fs.spaces["/low"] = ports.DiskSpaceInfo{AvailableBytes: 50}

		bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 16})
		if err != nil {
			t.Fatal(err)
		}
		defer bus.Close()

		var mu sync.Mutex
		var cur []sys.DiskGuardTask
		var paused []task.TaskID

		ctrl, err := sys.NewDiskSpaceGuardController(sys.DiskSpaceGuardConfig{
			Clock: clk, FS: fs,
			Policy: sys.DiskSpaceGuardPolicy{
				MinFreeBytes:  500,
				CheckInterval: algebraic.FromStdDuration(time.Hour),
				DefaultDirs:   []pathalg.LocalDir{lowDir},
			},
			InspectTasks: func(context.Context) ([]sys.DiskGuardTask, error) {
				mu.Lock()
				defer mu.Unlock()
				return slices.Clone(cur), nil
			},
			PauseTask: func(_ context.Context, id task.TaskID) error {
				mu.Lock()
				paused = append(paused, id)
				mu.Unlock()
				return nil
			},
			SubscribeEvents: func(context.Context) (*events.SystemSubscription, error) { return bus.Subscribe() },
			Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := ctrl.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ctrl.Close() }()

		synctest.Wait()
		fs.mu.Lock()
		initialCalls := len(fs.calls)
		fs.mu.Unlock()
		if initialCalls != 1 {
			t.Fatalf("initial StatSpace calls = %d, want 1", initialCalls)
		}

		id := task.TaskID(99)
		mu.Lock()
		cur = []sys.DiskGuardTask{{ID: id, State: task.StatePending, TargetDir: lowDir}}
		mu.Unlock()

		meta1, err := events.NewEventMeta(1, clk.Now())
		if err != nil {
			t.Fatal(err)
		}
		cfgEv, err := events.NewGlobalConfigChanged(meta1, []string{"download.max_concurrent_downloads"})
		if err != nil {
			t.Fatal(err)
		}
		if err := bus.Publish(cfgEv); err != nil {
			t.Fatal(err)
		}

		synctest.Wait()
		fs.mu.Lock()
		afterCfgCalls := len(fs.calls)
		fs.mu.Unlock()
		mu.Lock()
		pausedAfterCfg := slices.Clone(paused)
		mu.Unlock()
		if afterCfgCalls != initialCalls || len(pausedAfterCfg) != 0 {
			t.Fatalf("GlobalConfigChanged spuriously triggered disk guard: calls=%d paused=%v", afterCfgCalls, pausedAfterCfg)
		}

		meta2, err := events.NewEventMeta(2, clk.Now())
		if err != nil {
			t.Fatal(err)
		}
		addEv, err := events.NewTaskAdded(meta2, id, task.ProtocolHTTP)
		if err != nil {
			t.Fatal(err)
		}
		if err := bus.Publish(addEv); err != nil {
			t.Fatal(err)
		}

		synctest.Wait()
		mu.Lock()
		pausedAfterAdd := slices.Clone(paused)
		mu.Unlock()
		if !slices.Equal(pausedAfterAdd, []task.TaskID{id}) {
			t.Fatalf("TaskAdded paused = %v, want [%s]", pausedAfterAdd, id)
		}
	})
}
