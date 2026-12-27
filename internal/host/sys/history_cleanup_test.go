package sys_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

func hcCandidate(id uint64, st task.TaskStateKind, doneAt algebraic.Option[time.Time], updAt time.Time) sys.HistoryCandidate {
	return sys.HistoryCandidate{
		ID:          task.TaskID(id),
		State:       st,
		CompletedAt: doneAt,
		UpdatedAt:   updAt,
	}
}

func TestHistoryCleanup_ValidationAndZeroValue(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeScheduleClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	noopList := func(context.Context, sys.HistoryCleanupScope) ([]sys.HistoryCandidate, error) { return nil, nil }
	noopDel := func(context.Context, task.TaskID) error { return nil }

	var zero sys.HistoryCleanupController
	if zero.Enabled() || zero.DeletedTotal() != 0 {
		t.Fatal("zero HistoryCleanupController must report disabled and 0 deleted")
	}
	if err := zero.Start(context.Background()); !errors.Is(err, sys.ErrSchedulerClosed) {
		t.Fatalf("zero Start err = %v, want ErrSchedulerClosed", err)
	}
	if _, err := zero.RunOnce(context.Background()); !errors.Is(err, sys.ErrSchedulerClosed) {
		t.Fatalf("zero RunOnce err = %v, want ErrSchedulerClosed", err)
	}
	if err := zero.Close(); err != nil {
		t.Fatalf("zero Close err = %v", err)
	}

	cases := []sys.HistoryCleanupConfig{
		{ListCandidates: noopList, DeleteRecord: noopDel},
		{Clock: clk, DeleteRecord: noopDel},
		{Clock: clk, ListCandidates: noopList},
		{Clock: clk, ListCandidates: noopList, DeleteRecord: noopDel, Policy: sys.HistoryCleanupPolicy{MaxItems: -1}},
		{Clock: clk, ListCandidates: noopList, DeleteRecord: noopDel, Policy: sys.HistoryCleanupPolicy{MaxAgeDays: -1}},
		{Clock: clk, ListCandidates: noopList, DeleteRecord: noopDel, Policy: sys.HistoryCleanupPolicy{Scope: "bad"}},
		{Clock: clk, ListCandidates: noopList, DeleteRecord: noopDel, Policy: sys.HistoryCleanupPolicy{
			MaxItems: 1, Interval: algebraic.FromStdDuration(500 * time.Millisecond),
		}},
		{Clock: clk, ListCandidates: noopList, DeleteRecord: noopDel, Policy: sys.HistoryCleanupPolicy{
			Interval: algebraic.FromStdDuration(-time.Second),
		}},
	}
	for i, cfg := range cases {
		if _, err := sys.NewHistoryCleanupController(cfg); !errors.Is(err, ports.ErrInvalidArgument) {
			t.Fatalf("case %d err = %v, want ErrInvalidArgument", i, err)
		}
	}
}

func TestHistoryCleanup_CountAgeCombinedAndScope(t *testing.T) {
	defer goleak.VerifyNone(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clk := newFakeScheduleClock(now)

	candidates := []sys.HistoryCandidate{
		hcCandidate(1, task.StateCompleted, algebraic.Some(now.Add(-10*24*time.Hour)), now),
		hcCandidate(2, task.StateCompleted, algebraic.Some(now.Add(-8*24*time.Hour)), now),
		hcCandidate(3, task.StateCompleted, algebraic.Some(now.Add(-2*24*time.Hour)), now),
		hcCandidate(4, task.StateCompleted, algebraic.Some(now.Add(-2*24*time.Hour)), now),
		hcCandidate(5, task.StateError, algebraic.None[time.Time](), now.Add(-9*24*time.Hour)),
		hcCandidate(6, task.StateRemoved, algebraic.None[time.Time](), now.Add(-1*24*time.Hour)),
		hcCandidate(7, task.StateSeeding, algebraic.Some(now.Add(-30*24*time.Hour)), now),
		hcCandidate(8, task.StateActive, algebraic.None[time.Time](), now.Add(-30*24*time.Hour)),
		hcCandidate(9, task.StatePending, algebraic.None[time.Time](), now.Add(-30*24*time.Hour)),
		hcCandidate(10, task.StatePaused, algebraic.None[time.Time](), now.Add(-30*24*time.Hour)),
		hcCandidate(11, task.StateVerifying, algebraic.Some(now.Add(-30*24*time.Hour)), now),
		hcCandidate(12, task.StateFinalizing, algebraic.None[time.Time](), now.Add(-30*24*time.Hour)),
	}

	runCase := func(name string, policy sys.HistoryCleanupPolicy, want []uint64) {
		t.Run(name, func(t *testing.T) {
			var deleted []task.TaskID
			ctrl, err := sys.NewHistoryCleanupController(sys.HistoryCleanupConfig{
				Clock:  clk,
				Policy: policy,
				ListCandidates: func(context.Context, sys.HistoryCleanupScope) ([]sys.HistoryCandidate, error) {
					return candidates, nil
				},
				DeleteRecord: func(_ context.Context, id task.TaskID) error {
					deleted = append(deleted, id)
					return nil
				},
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ctrl.Close() }()
			n, err := ctrl.RunOnce(context.Background())
			if err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			wantIDs := make([]task.TaskID, len(want))
			for i, id := range want {
				wantIDs[i] = task.TaskID(id)
			}
			if n != len(want) || ctrl.DeletedTotal() != uint64(len(want)) || !slices.Equal(deleted, wantIDs) {
				t.Fatalf("deleted=%v (n=%d total=%d), want %v", deleted, n, ctrl.DeletedTotal(), wantIDs)
			}
		})
	}

	runCase("DisabledNoop", sys.HistoryCleanupPolicy{}, nil)
	runCase("CountOnlyCompleted", sys.HistoryCleanupPolicy{MaxItems: 2, Scope: sys.HistoryCleanupScopeCompleted}, []uint64{1, 2})
	runCase("AgeOnlyCompleted", sys.HistoryCleanupPolicy{MaxAgeDays: 7, Scope: sys.HistoryCleanupScopeCompleted}, []uint64{1, 2})
	runCase("CombinedAgeAndCount", sys.HistoryCleanupPolicy{MaxAgeDays: 7, MaxItems: 1, Scope: sys.HistoryCleanupScopeCompleted}, []uint64{1, 2, 3})
	runCase("AllStoppedScope", sys.HistoryCleanupPolicy{MaxAgeDays: 7, MaxItems: 2, Scope: sys.HistoryCleanupScopeAllStopped}, []uint64{1, 5, 2, 3})
}

func TestHistoryCleanup_FailureResilienceAndPeriodicTick(t *testing.T) {
	defer goleak.VerifyNone(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clk := newFakeScheduleClock(now)

	var mu sync.Mutex
	failID := task.TaskID(1)
	sweepDone := make(chan int, 4)
	callCount := 0
	var deleted []task.TaskID

	ctrl, err := sys.NewHistoryCleanupController(sys.HistoryCleanupConfig{
		Clock: clk,
		Policy: sys.HistoryCleanupPolicy{
			MaxItems: 1,
			Scope:    sys.HistoryCleanupScopeCompleted,
			Interval: algebraic.FromStdDuration(time.Minute),
		},
		ListCandidates: func(context.Context, sys.HistoryCleanupScope) ([]sys.HistoryCandidate, error) {
			mu.Lock()
			callCount++
			c := callCount
			mu.Unlock()
			if c == 1 {
				return []sys.HistoryCandidate{
					hcCandidate(1, task.StateCompleted, algebraic.Some(now.Add(-3*time.Hour)), now),
					hcCandidate(2, task.StateCompleted, algebraic.Some(now.Add(-2*time.Hour)), now),
					hcCandidate(3, task.StateCompleted, algebraic.Some(now.Add(-1*time.Hour)), now),
				}, nil
			}
			return []sys.HistoryCandidate{
				hcCandidate(4, task.StateCompleted, algebraic.Some(now.Add(-30*time.Minute)), now),
				hcCandidate(5, task.StateCompleted, algebraic.Some(now.Add(-10*time.Minute)), now),
			}, nil
		},
		DeleteRecord: func(_ context.Context, id task.TaskID) error {
			if id == failID {
				return errors.New("boom https://user:secret@example.com")
			}
			mu.Lock()
			deleted = append(deleted, id)
			n := len(deleted)
			mu.Unlock()
			sweepDone <- n
			return nil
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := <-sweepDone; got != 1 {
		t.Fatalf("after initial sweep deleted=%d, want 1", got)
	}
	for clk.active.Load() < 1 {
		runtime.Gosched()
	}

	clk.Advance(time.Minute)
	if got := <-sweepDone; got != 2 {
		t.Fatalf("after periodic tick deleted=%d, want 2", got)
	}

	if err := ctrl.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Close(); err != nil {
		t.Fatalf("idempotent Close: %v", err)
	}
	if ctrl.DeletedTotal() != 2 {
		t.Fatalf("DeletedTotal = %d, want 2", ctrl.DeletedTotal())
	}
	if !slices.Equal(deleted, []task.TaskID{task.TaskID(2), task.TaskID(4)}) {
		t.Fatalf("deleted = %v, want [2, 4]", deleted)
	}
}

func TestHistoryCleanup_DisabledStartCreatesNoTimers(t *testing.T) {
	defer goleak.VerifyNone(t)
	clk := newFakeScheduleClock(time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC))
	ctrl, err := sys.NewHistoryCleanupController(sys.HistoryCleanupConfig{
		Clock: clk,
		ListCandidates: func(context.Context, sys.HistoryCleanupScope) ([]sys.HistoryCandidate, error) {
			t.Fatal("disabled cleanup must not list candidates")
			return nil, nil
		},
		DeleteRecord: func(context.Context, task.TaskID) error {
			t.Fatal("disabled cleanup must not delete records")
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if ctrl.Enabled() {
		t.Fatal("expected disabled controller")
	}
	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if clk.created.Load() != 0 {
		t.Fatalf("disabled controller created %d timers, want 0", clk.created.Load())
	}
	if err := ctrl.Close(); err != nil {
		t.Fatal(err)
	}
}
