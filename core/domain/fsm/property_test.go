package fsm

import (
	"errors"
	"testing"

	"github.com/wentf9/kakera/core/domain/task"
)

func assertStepInvariants(t testing.TB, before TaskState, in TaskInput, next TaskState, effects []TaskEffect, events []TaskEvent, err error) {
	t.Helper()
	if err != nil {
		assertRejection(t, before, next, effects, events, err)
		return
	}
	if !IsValidState(next) {
		t.Fatalf("%s on %v produced invalid next state %T", in.Name(), before.Kind(), next)
	}
	assertTerminalAbsorption(t, before, in, next)
	assertEffectsWellFormed(t, before, next, effects)
	assertEventsWellFormed(t, before, next, events)
}

func assertRejection(t testing.TB, before, next TaskState, effects []TaskEffect, events []TaskEvent, err error) {
	t.Helper()
	if next != before {
		t.Fatalf("rejected transition changed state: %v -> %v (%v)", kindOf(before), kindOf(next), err)
	}
	if effects != nil || events != nil {
		t.Fatalf("rejected transition emitted effects=%v events=%v (%v)", effects, events, err)
	}
	if !errors.Is(err, ErrIllegalTransition) && !errors.Is(err, ErrInvalidState) && !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("rejection error %v does not match a typed sentinel", err)
	}
}

func kindOf(s TaskState) task.TaskStateKind {
	if s == nil {
		return task.StateInvalid
	}
	return s.Kind()
}

func assertTerminalAbsorption(t testing.TB, before TaskState, in TaskInput, next TaskState) {
	t.Helper()
	switch before.Kind() {
	case task.StateRemoved:
		t.Fatalf("Removed accepted %s -> %v", in.Name(), next.Kind())
	case task.StateCompleted:
		_, isRecheck := in.(*InputRecheck)
		if next.Kind() != task.StateRemoved && (!isRecheck || next.Kind() != task.StateVerifying) {
			t.Fatalf("Completed escaped terminal set via %s -> %v", in.Name(), next.Kind())
		}
	case task.StateError:
		_, isUnpause := in.(*InputUnpause)
		_, isRecheck := in.(*InputRecheck)
		if !next.IsTerminal() && (!isUnpause || next.Kind() != task.StatePending) && (!isRecheck || next.Kind() != task.StateVerifying) {
			t.Fatalf("Error escaped via %s -> %v", in.Name(), next.Kind())
		}
	case task.StatePending, task.StateResolving, task.StateActive, task.StateVerifying,
		task.StateFinalizing, task.StateSeeding, task.StatePaused:
		return
	default:
		t.Fatalf("unexpected before kind %v", before.Kind())
	}
}

func assertEffectsWellFormed(t testing.TB, before, next TaskState, effects []TaskEffect) {
	t.Helper()
	changed := before.Kind() != next.Kind()
	persists, schedules := 0, 0
	persistIdx := -1
	var teardownIdxs []int
	for i, e := range effects {
		if e == nil {
			t.Fatal("nil effect emitted")
		}
		switch v := e.(type) {
		case *EffectPersistState:
			persists++
			persistIdx = i
			if v.State != next {
				t.Fatalf("persisted state %v != next %v", kindOf(v.State), next.Kind())
			}
		case *EffectDispatchHook:
			if !v.Hook.IsValid() {
				t.Fatalf("invalid hook dispatched: %v", v.Hook)
			}
		case *EffectScheduleNext:
			schedules++
		case *EffectStartSession:
			if next.Kind() != task.StateResolving && next.Kind() != task.StateSeeding {
				t.Fatalf("start-session outside Resolving/Seeding entry: %v", next.Kind())
			}
		case *EffectPauseSession, *EffectCancelSession:
			teardownIdxs = append(teardownIdxs, i)
		case *EffectVerifyChecksum, *EffectFinalizeFiles, *EffectResetProgress:
		default:
			t.Fatalf("unknown effect %T", e)
		}
	}
	if changed != (persists == 1) || persists > 1 {
		t.Fatalf("kind changed=%v but persist count=%d", changed, persists)
	}
	for _, idx := range teardownIdxs {
		if persistIdx < 0 || idx <= persistIdx {
			t.Fatalf("%v -> %v session teardown effect at %d must appear strictly after persist-state at %d",
				before.Kind(), next.Kind(), idx, persistIdx)
		}
	}
	wantSchedule := changed && ((occupiesSlot(before.Kind()) && !occupiesSlot(next.Kind())) || next.Kind() == task.StatePending)
	if (schedules == 1) != wantSchedule || schedules > 1 {
		t.Fatalf("%v -> %v schedule-next count=%d want=%v", before.Kind(), next.Kind(), schedules, wantSchedule)
	}
}

func assertEventsWellFormed(t testing.TB, before, next TaskState, events []TaskEvent) {
	t.Helper()
	changed := before.Kind() != next.Kind()
	stateChanges, completed, errored, removed := 0, 0, 0, 0
	for _, ev := range events {
		switch v := ev.(type) {
		case *EventStateChanged:
			stateChanges++
			if v.From != before.Kind() || v.To != next.Kind() {
				t.Fatalf("state-changed %v->%v, want %v->%v", v.From, v.To, before.Kind(), next.Kind())
			}
		case *EventCompleted:
			completed++
		case *EventErrored:
			errored++
			if !v.Kind.IsError() {
				t.Fatalf("errored event with non-error kind %v", v.Kind)
			}
		case *EventRemoved:
			removed++
		default:
			t.Fatalf("unknown event %T", ev)
		}
	}
	if changed != (stateChanges == 1) || stateChanges > 1 {
		t.Fatalf("kind changed=%v but state-changed count=%d", changed, stateChanges)
	}
	if (completed == 1) != (changed && next.Kind() == task.StateCompleted) || completed > 1 {
		t.Fatalf("completed event count=%d for %v -> %v", completed, before.Kind(), next.Kind())
	}
	if (errored == 1) != (changed && next.Kind() == task.StateError) || errored > 1 {
		t.Fatalf("errored event count=%d for %v -> %v", errored, before.Kind(), next.Kind())
	}
	if (removed == 1) != (changed && next.Kind() == task.StateRemoved) || removed > 1 {
		t.Fatalf("removed event count=%d for %v -> %v", removed, before.Kind(), next.Kind())
	}
}

func TestPropertyReachabilityFromPending(t *testing.T) {
	seen := map[task.TaskStateKind]bool{task.StatePending: true}
	queue := []TaskState{NewPendingState()}
	for len(queue) > 0 {
		state := queue[0]
		queue = queue[1:]
		for _, in := range allInputs() {
			next, effects, events, err := TransitionTask(state, in)
			assertStepInvariants(t, state, in, next, effects, events, err)
			if err == nil && !seen[next.Kind()] {
				seen[next.Kind()] = true
				queue = append(queue, next)
			}
		}
	}
	for _, kind := range task.AllTaskStateKinds() {
		if !seen[kind] {
			t.Fatalf("state %v is unreachable from Pending", kind)
		}
	}
}

func TestPropertyPurity(t *testing.T) {
	for _, kind := range task.AllTaskStateKinds() {
		for _, in := range allInputs() {
			state := mustState(t, kind)
			n1, e1, v1, err1 := TransitionTask(state, in)
			n2, e2, v2, err2 := TransitionTask(state, in)
			if (err1 == nil) != (err2 == nil) || kindOf(n1) != kindOf(n2) ||
				len(e1) != len(e2) || len(v1) != len(v2) {
				t.Fatalf("non-deterministic transition %v/%s", kind, inputLabel(in))
			}
			for i := range e1 {
				if e1[i].Name() != e2[i].Name() {
					t.Fatalf("non-deterministic effect order %v/%s", kind, inputLabel(in))
				}
			}
			if state.Kind() != kind {
				t.Fatalf("input state mutated: %v -> %v", kind, state.Kind())
			}
		}
	}
}
