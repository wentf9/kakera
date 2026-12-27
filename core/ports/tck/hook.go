package tck

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type HookDispatcherCase struct {
	Dispatcher      ports.HookDispatcher
	DeliveredEvents func() []ports.HookEvent
	SlowDispatcher  func(t *testing.T) ports.HookDispatcher
	Flavor          pathalg.LocalPathFlavor
	Pacer           Pacer
}

type HookDispatcherFactory struct {
	NewCase func(t *testing.T) HookDispatcherCase
	Bubble  Bubble
}

func RunHookDispatcherSuite(t *testing.T, factory HookDispatcherFactory) {
	t.Helper()
	if factory.NewCase == nil {
		t.Fatal("tck: HookDispatcherFactory.NewCase is required")
	}
	cases := []struct {
		name string
		fn   func(*testing.T, HookDispatcherFactory)
	}{
		{"DispatchAndFlushDelivery", hookDispatchAndFlush},
		{"InvalidEventAndContextCancellation", hookInvalidAndCancel},
		{"FlushHonorsContextExpiry", hookFlushExpiry},
		{"CloseIdempotentAndPostCloseReject", hookCloseSemantics},
	}
	for _, c := range cases {
		runCase(t, factory.Bubble, c.name, func(t *testing.T) { c.fn(t, factory) })
	}
}

func makeHookCase(t *testing.T, f HookDispatcherFactory) HookDispatcherCase {
	t.Helper()
	c := f.NewCase(t)
	if c.Dispatcher == nil {
		t.Fatal("tck: HookDispatcherCase.Dispatcher is required")
	}
	if !c.Flavor.IsValid() {
		c.Flavor = HostLocalPathFlavor()
	}
	return c
}

func sampleHookEvent(t *testing.T, flavor pathalg.LocalPathFlavor, errMsg string) ports.HookEvent {
	t.Helper()
	rawDir := "/tck/hooks"
	if flavor == pathalg.LocalPathFlavorWindows {
		rawDir = `C:\tck\hooks`
	}
	dir := mustDir(t, rawDir, flavor)
	dest := mustDest(t, "archive.bin", flavor)
	gid, err := task.GIDFromTaskID(701)
	if err != nil {
		t.Fatalf("tck: GIDFromTaskID: %v", err)
	}
	return ports.HookEvent{
		Hook:         fsm.HookError,
		TaskID:       701,
		GID:          gid,
		Name:         "archive.bin",
		TargetDir:    dir,
		Files:        []task.TaskFile{{Index: 1, RelPath: dest, Length: 128, CompletedLength: 64, Selected: true}},
		ErrorCode:    3,
		ErrorMessage: errMsg,
		OccurredAt:   time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC),
	}
}

func hookDispatchAndFlush(t *testing.T, f HookDispatcherFactory) {
	c := makeHookCase(t, f)
	defer func() { _ = c.Dispatcher.Close() }()

	ctx := context.Background()
	ev := sampleHookEvent(t, c.Flavor, "failed https://alice:secretpw@cdn.example/f?token=tok999")
	if err := c.Dispatcher.Dispatch(ctx, ev); err != nil {
		t.Fatalf("tck: HookDispatcher.Dispatch: %v", err)
	}
	if err := c.Dispatcher.Flush(ctx); err != nil {
		t.Fatalf("tck: HookDispatcher.Flush: %v", err)
	}
	if c.DeliveredEvents != nil {
		got := c.DeliveredEvents()
		if len(got) != 1 {
			t.Fatalf("tck: delivered hook count = %d, want 1", len(got))
		}
		if strings.Contains(got[0].ErrorMessage, "secretpw") || strings.Contains(got[0].ErrorMessage, "tok999") {
			t.Errorf("tck: delivered HookEvent leaked credentials: %q", got[0].ErrorMessage)
		}
	}
	if err := c.Dispatcher.Close(); err != nil {
		t.Fatalf("tck: HookDispatcher.Close: %v", err)
	}
}

func hookInvalidAndCancel(t *testing.T, f HookDispatcherFactory) {
	c := makeHookCase(t, f)
	defer func() { _ = c.Dispatcher.Close() }()

	ctx := context.Background()
	if err := c.Dispatcher.Dispatch(ctx, ports.HookEvent{}); err == nil {
		t.Error("tck: Dispatch(invalid HookEvent) must fail")
	}
	var nilCtx context.Context
	ev := sampleHookEvent(t, c.Flavor, "ok")
	if err := c.Dispatcher.Dispatch(nilCtx, ev); err == nil {
		t.Error("tck: Dispatch(nil ctx) must fail")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := c.Dispatcher.Dispatch(canceled, ev); !errorsIsCanceled(err) {
		t.Errorf("tck: Dispatch(canceled) = %v, want context cancellation", err)
	}
}

func hookFlushExpiry(t *testing.T, f HookDispatcherFactory) {
	c := makeHookCase(t, f)
	defer func() { _ = c.Dispatcher.Close() }()

	if c.SlowDispatcher == nil {
		canceled, cancel := context.WithCancel(context.Background())
		cancel()
		if err := c.Dispatcher.Flush(canceled); !errorsIsCanceled(err) {
			t.Errorf("tck: Flush(canceled) = %v, want context cancellation", err)
		}
		return
	}
	slow := c.SlowDispatcher(t)
	defer func() { _ = slow.Close() }()

	ev := sampleHookEvent(t, c.Flavor, "slow")
	if err := slow.Dispatch(context.Background(), ev); err != nil {
		t.Fatalf("tck: slow Dispatch: %v", err)
	}
	flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	if err := slow.Flush(flushCtx); !errorsIsCanceled(err) {
		t.Errorf("tck: slow Flush(5ms timeout) = %v, want context cancellation/deadline", err)
	}
}

func hookCloseSemantics(t *testing.T, f HookDispatcherFactory) {
	c := makeHookCase(t, f)
	if err := c.Dispatcher.Close(); err != nil {
		t.Fatalf("tck: first Close: %v", err)
	}
	if err := c.Dispatcher.Close(); err != nil {
		t.Errorf("tck: second Close must be idempotent: %v", err)
	}
	ev := sampleHookEvent(t, c.Flavor, "after-close")
	if err := c.Dispatcher.Dispatch(context.Background(), ev); err == nil {
		t.Error("tck: Dispatch after Close must fail")
	}
}
