package fsm

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/task"
)

func mustState(t testing.TB, kind task.TaskStateKind) TaskState {
	t.Helper()
	errKind := task.ErrorNone
	if kind == task.StateError {
		errKind = task.ErrorUnknown
	}
	s, err := RestoreState(kind, errKind, "boom")
	if err != nil {
		t.Fatalf("RestoreState(%v): %v", kind, err)
	}
	return s
}

func allInputs() []TaskInput {
	return []TaskInput{
		&InputSchedule{},
		&InputSchedule{ResumeSeeding: true},
		&InputMetadataResolved{},
		&InputDownloadFinished{VerifyChecksum: false},
		&InputDownloadFinished{VerifyChecksum: true},
		&InputVerifySucceeded{Outcome: VerifySuccessFinalize},
		&InputVerifySucceeded{Outcome: VerifySuccessCompleted},
		&InputVerifySucceeded{Outcome: VerifySuccessPaused},
		&InputRecheck{},
		&InputVerifyFailed{Kind: task.ErrorChecksumMismatch, Message: "checksum mismatch"},
		&InputFinalizeSucceeded{Seed: false},
		&InputFinalizeSucceeded{Seed: true},
		&InputSeedingFinished{},
		&InputPause{Force: false},
		&InputPause{Force: true},
		&InputUnpause{},
		&InputRequeue{},
		&InputRemove{Force: false},
		&InputRemove{Force: true},
		&InputFatalError{Kind: task.ErrorNotFound, Message: "resource not found"},
		&InputRecover{Resume: true, PartMissing: false},
		&InputRecover{Resume: false, PartMissing: false},
		&InputRecover{Resume: true, PartMissing: true},
		&InputRecover{Resume: false, PartMissing: true},
		&InputRecover{RestoreComplete: true},
	}
}

func inputLabel(in TaskInput) string {
	switch v := in.(type) {
	case *InputSchedule:
		return fmt.Sprintf("%s(resume-seeding=%v)", v.Name(), v.ResumeSeeding)
	case *InputDownloadFinished:
		return fmt.Sprintf("%s(verify=%v)", v.Name(), v.VerifyChecksum)
	case *InputVerifySucceeded:
		return fmt.Sprintf("%s(outcome=%d)", v.Name(), v.Outcome)
	case *InputFinalizeSucceeded:
		return fmt.Sprintf("%s(seed=%v)", v.Name(), v.Seed)
	case *InputPause:
		return fmt.Sprintf("%s(force=%v)", v.Name(), v.Force)
	case *InputRemove:
		return fmt.Sprintf("%s(force=%v)", v.Name(), v.Force)
	case *InputRecover:
		return fmt.Sprintf("%s(resume=%v,part-missing=%v,restore-complete=%v)", v.Name(), v.Resume, v.PartMissing, v.RestoreComplete)
	case *InputMetadataResolved, *InputRecheck, *InputVerifyFailed,
		*InputSeedingFinished, *InputUnpause, *InputRequeue, *InputFatalError:
		return v.Name()
	default:
		panic(fmt.Sprintf("unknown input %T", in))
	}
}

func effectNames(effects []TaskEffect) []string {
	names := make([]string, 0, len(effects))
	for _, e := range effects {
		names = append(names, e.Name())
	}
	return names
}

func eventNames(events []TaskEvent) []string {
	names := make([]string, 0, len(events))
	for _, e := range events {
		names = append(names, e.Name())
	}
	return names
}

type expectation struct {
	next task.TaskStateKind
	err  error
}

func ok(k task.TaskStateKind) expectation { return expectation{next: k} }

func acceptedTransitions() map[string]map[task.TaskStateKind]task.TaskStateKind {
	inFlightTo := func(to task.TaskStateKind) map[task.TaskStateKind]task.TaskStateKind {
		return map[task.TaskStateKind]task.TaskStateKind{
			task.StateResolving: to, task.StateActive: to, task.StateVerifying: to,
			task.StateSeeding: to, task.StateFinalizing: task.StateFinalizing,
		}
	}
	pauseable := map[task.TaskStateKind]task.TaskStateKind{
		task.StatePending: task.StatePaused, task.StateResolving: task.StatePaused, task.StateActive: task.StatePaused,
		task.StateVerifying: task.StatePaused, task.StateSeeding: task.StatePaused,
	}
	removable := map[task.TaskStateKind]task.TaskStateKind{
		task.StatePending: task.StateRemoved, task.StateResolving: task.StateRemoved, task.StateActive: task.StateRemoved,
		task.StateVerifying: task.StateRemoved, task.StateSeeding: task.StateRemoved, task.StatePaused: task.StateRemoved,
		task.StateCompleted: task.StateRemoved, task.StateError: task.StateRemoved,
	}
	return map[string]map[task.TaskStateKind]task.TaskStateKind{
		"schedule(resume-seeding=false)":  {task.StatePending: task.StateResolving},
		"schedule(resume-seeding=true)":   {task.StatePending: task.StateSeeding},
		"metadata-resolved":               {task.StateResolving: task.StateActive},
		"download-finished(verify=false)": {task.StateActive: task.StateFinalizing},
		"download-finished(verify=true)":  {task.StateActive: task.StateVerifying},
		"verify-succeeded(outcome=0)":     {task.StateVerifying: task.StateFinalizing},
		"verify-succeeded(outcome=1)":     {task.StateVerifying: task.StateCompleted},
		"verify-succeeded(outcome=2)":     {task.StateVerifying: task.StatePaused},
		"recheck":                         {task.StateCompleted: task.StateVerifying, task.StateError: task.StateVerifying, task.StatePaused: task.StateVerifying},
		"verify-failed":                   {task.StateVerifying: task.StateError},
		"finalize-succeeded(seed=false)":  {task.StateFinalizing: task.StateCompleted},
		"finalize-succeeded(seed=true)":   {task.StateFinalizing: task.StateSeeding},
		"seeding-finished":                {task.StateSeeding: task.StateCompleted},
		"pause(force=false)":              pauseable,
		"pause(force=true)":               pauseable,
		"unpause":                         {task.StatePaused: task.StatePending, task.StateError: task.StatePending},
		"requeue":                         {task.StateResolving: task.StatePending, task.StateActive: task.StatePending, task.StateVerifying: task.StatePending},
		"remove(force=false)":             removable,
		"remove(force=true)":              removable,
		"fatal-error": {
			task.StateResolving: task.StateError, task.StateActive: task.StateError, task.StateVerifying: task.StateError,
			task.StateFinalizing: task.StateError, task.StateSeeding: task.StateError,
		},
		"recover(resume=true,part-missing=false,restore-complete=false)":  inFlightTo(task.StatePending),
		"recover(resume=false,part-missing=false,restore-complete=false)": inFlightTo(task.StatePaused),
		"recover(resume=true,part-missing=true,restore-complete=false)":   inFlightTo(task.StatePending),
		"recover(resume=false,part-missing=true,restore-complete=false)":  inFlightTo(task.StatePaused),
		"recover(resume=false,part-missing=false,restore-complete=true)": {
			task.StateResolving: task.StatePaused, task.StateActive: task.StatePaused,
			task.StateVerifying: task.StateCompleted, task.StateSeeding: task.StatePaused,
			task.StateFinalizing: task.StateFinalizing,
		},
	}
}

func expectedOutcome(table map[string]map[task.TaskStateKind]task.TaskStateKind, kind task.TaskStateKind, in TaskInput) expectation {
	if next, found := table[inputLabel(in)][kind]; found {
		return ok(next)
	}
	_, isPause := in.(*InputPause)
	_, isRemove := in.(*InputRemove)
	switch {
	case kind == task.StateFinalizing && (isPause || isRemove):
		return expectation{err: ErrNotInterruptible}
	case kind == task.StatePaused && isPause:
		return expectation{err: ErrAlreadyPaused}
	case kind.IsTerminal():
		return expectation{err: ErrTerminalState}
	default:
		return expectation{err: ErrIllegalTransition}
	}
}

func TestTransitionTableExhaustive(t *testing.T) {
	table := acceptedTransitions()
	inputs := allInputs()
	if len(table) != len(inputs) {
		t.Fatalf("table has %d input labels, allInputs has %d", len(table), len(inputs))
	}
	accepted := 0
	for _, kind := range task.AllTaskStateKinds() {
		for _, in := range inputs {
			name := kind.String() + "/" + inputLabel(in)
			t.Run(name, func(t *testing.T) {
				state := mustState(t, kind)
				want := expectedOutcome(table, kind, in)
				next, effects, events, err := TransitionTask(state, in)
				assertStepInvariants(t, state, in, next, effects, events, err)
				if want.err != nil {
					if !errors.Is(err, want.err) || !errors.Is(err, ErrIllegalTransition) {
						t.Fatalf("err = %v, want %v (wrapping ErrIllegalTransition)", err, want.err)
					}
					return
				}
				if err != nil || next.Kind() != want.next {
					t.Fatalf("got (%v, %v), want next %v", next.Kind(), err, want.next)
				}
			})
			if _, found := table[inputLabel(in)][kind]; found {
				accepted++
			}
		}
	}
	if accepted != 76 {
		t.Fatalf("accepted transition count = %d, want 76 (update table deliberately)", accepted)
	}
}

func TestGoldenEffectSequences(t *testing.T) {
	cases := []struct {
		from    task.TaskStateKind
		in      TaskInput
		effects []string
		events  []string
		hook    HookKind
	}{
		{task.StatePending, &InputSchedule{}, []string{"persist-state", "start-session", "dispatch-hook"}, []string{"state-changed"}, HookStart},
		{task.StatePending, &InputSchedule{ResumeSeeding: true}, []string{"persist-state", "start-session", "dispatch-hook"}, []string{"state-changed"}, HookStart},
		{task.StateResolving, &InputMetadataResolved{}, []string{"persist-state"}, []string{"state-changed"}, HookInvalid},
		{task.StateActive, &InputDownloadFinished{VerifyChecksum: true}, []string{"persist-state", "verify-checksum"}, []string{"state-changed"}, HookInvalid},
		{task.StateActive, &InputDownloadFinished{}, []string{"persist-state", "finalize-files"}, []string{"state-changed"}, HookInvalid},
		{task.StateVerifying, &InputVerifySucceeded{}, []string{"persist-state", "finalize-files"}, []string{"state-changed"}, HookInvalid},
		{task.StateVerifying, &InputVerifySucceeded{Outcome: VerifySuccessCompleted}, []string{"persist-state", "schedule-next"}, []string{"state-changed", "completed"}, HookInvalid},
		{task.StateVerifying, &InputVerifySucceeded{Outcome: VerifySuccessPaused}, []string{"persist-state", "schedule-next"}, []string{"state-changed"}, HookInvalid},
		{task.StateCompleted, &InputRecheck{}, []string{"persist-state", "verify-checksum"}, []string{"state-changed"}, HookInvalid},
		{task.StatePaused, &InputRecheck{}, []string{"persist-state", "verify-checksum"}, []string{"state-changed"}, HookInvalid},
		{task.StateError, &InputRecheck{}, []string{"persist-state", "verify-checksum"}, []string{"state-changed"}, HookInvalid},
		{task.StateVerifying, &InputRecover{RestoreComplete: true}, []string{"persist-state", "schedule-next"}, []string{"state-changed", "completed"}, HookInvalid},
		{
			task.StateVerifying,
			&InputVerifyFailed{Kind: task.ErrorChecksumMismatch},
			[]string{"persist-state", "cancel-session", "dispatch-hook", "schedule-next"},
			[]string{"state-changed", "errored"},
			HookError,
		},
		{task.StateFinalizing, &InputFinalizeSucceeded{}, []string{"persist-state", "dispatch-hook", "schedule-next"}, []string{"state-changed", "completed"}, HookComplete},
		{task.StateFinalizing, &InputFinalizeSucceeded{Seed: true}, []string{"persist-state", "dispatch-hook", "schedule-next"}, []string{"state-changed"}, HookBtComplete},
		{task.StateSeeding, &InputSeedingFinished{}, []string{"persist-state", "cancel-session", "dispatch-hook"}, []string{"state-changed", "completed"}, HookComplete},
		{task.StatePending, &InputPause{}, []string{"persist-state", "dispatch-hook"}, []string{"state-changed"}, HookPause},
		{task.StateActive, &InputPause{Force: true}, []string{"persist-state", "pause-session", "dispatch-hook", "schedule-next"}, []string{"state-changed"}, HookPause},
		{task.StateSeeding, &InputPause{}, []string{"persist-state", "pause-session", "dispatch-hook"}, []string{"state-changed"}, HookPause},
		{task.StatePaused, &InputUnpause{}, []string{"persist-state", "schedule-next"}, []string{"state-changed"}, HookInvalid},
		{task.StateError, &InputUnpause{}, []string{"persist-state", "schedule-next"}, []string{"state-changed"}, HookInvalid},
		{task.StateActive, &InputRequeue{}, []string{"persist-state", "cancel-session", "schedule-next"}, []string{"state-changed"}, HookInvalid},
		{task.StatePaused, &InputRemove{}, []string{"persist-state", "dispatch-hook"}, []string{"state-changed", "removed"}, HookStop},
		{task.StateActive, &InputRemove{Force: true}, []string{"persist-state", "cancel-session", "dispatch-hook", "schedule-next"}, []string{"state-changed", "removed"}, HookStop},
		{task.StateCompleted, &InputRemove{}, []string{"persist-state"}, []string{"state-changed", "removed"}, HookInvalid},
		{task.StateFinalizing, &InputFatalError{Kind: task.ErrorInsufficientSpace}, []string{"persist-state", "dispatch-hook", "schedule-next"}, []string{"state-changed", "errored"}, HookError},
		{
			task.StateResolving,
			&InputFatalError{Kind: task.ErrorNotFound},
			[]string{"persist-state", "cancel-session", "dispatch-hook", "schedule-next"},
			[]string{"state-changed", "errored"},
			HookError,
		},
		{task.StateActive, &InputRecover{Resume: true, PartMissing: true}, []string{"reset-progress", "persist-state", "schedule-next"}, []string{"state-changed"}, HookInvalid},
		{task.StateSeeding, &InputRecover{Resume: false}, []string{"persist-state"}, []string{"state-changed"}, HookInvalid},
		{task.StateFinalizing, &InputRecover{Resume: true}, []string{"finalize-files"}, []string{}, HookInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.from.String()+"/"+inputLabel(tc.in), func(t *testing.T) {
			from := mustState(t, tc.from)
			next, effects, events, err := TransitionTask(from, tc.in)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			assertStepInvariants(t, from, tc.in, next, effects, events, err)
			if got := effectNames(effects); !slices.Equal(got, tc.effects) {
				t.Fatalf("effects = %v, want %v", got, tc.effects)
			}
			if got := eventNames(events); !slices.Equal(got, tc.events) {
				t.Fatalf("events = %v, want %v", got, tc.events)
			}
			if got := findHook(effects); got != tc.hook {
				t.Fatalf("hook = %v, want %v", got, tc.hook)
			}
		})
	}
}

func findHook(effects []TaskEffect) HookKind {
	for _, e := range effects {
		if h, isHook := e.(*EffectDispatchHook); isHook {
			return h.Hook
		}
	}
	return HookInvalid
}

func TestSessionEffectForceFlags(t *testing.T) {
	_, effects, _, err := TransitionTask(mustState(t, task.StateActive), &InputPause{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, isPersist := effects[0].(*EffectPersistState); !isPersist {
		t.Fatalf("force pause effects[0] = %#v, want *EffectPersistState", effects[0])
	}
	if p, isPause := effects[1].(*EffectPauseSession); !isPause || !p.Force {
		t.Fatalf("force pause effect = %#v", effects[1])
	}
	_, effects, _, err = TransitionTask(mustState(t, task.StateActive), &InputRemove{Force: false})
	if err != nil {
		t.Fatal(err)
	}
	if _, isPersist := effects[0].(*EffectPersistState); !isPersist {
		t.Fatalf("graceful remove effects[0] = %#v, want *EffectPersistState", effects[0])
	}
	if c, isCancel := effects[1].(*EffectCancelSession); !isCancel || c.Force {
		t.Fatalf("graceful remove effect = %#v", effects[1])
	}
	_, effects, _, err = TransitionTask(mustState(t, task.StateActive), &InputFatalError{Kind: task.ErrorUnknown})
	if err != nil {
		t.Fatal(err)
	}
	if _, isPersist := effects[0].(*EffectPersistState); !isPersist {
		t.Fatalf("fatal error effects[0] = %#v, want *EffectPersistState", effects[0])
	}
	if c, isCancel := effects[1].(*EffectCancelSession); !isCancel || !c.Force {
		t.Fatalf("fatal error effect = %#v", effects[1])
	}
}

func TestInvalidStateAndInputRejected(t *testing.T) {
	invalidStates := []TaskState{
		nil,
		(*PendingState)(nil), (*ResolvingState)(nil), (*ActiveState)(nil), (*VerifyingState)(nil),
		(*FinalizingState)(nil), (*SeedingState)(nil), (*PausedState)(nil), (*CompletedState)(nil),
		(*ErrorState)(nil), (*RemovedState)(nil), &ErrorState{},
	}
	for _, s := range invalidStates {
		if IsValidState(s) || NeedsRecovery(s) {
			t.Fatalf("%T must be invalid and need no recovery", s)
		}
		if s != nil && (s.Kind() != task.StateInvalid && s.IsValid()) {
			t.Fatalf("%T invalid state reports valid kind", s)
		}
		next, effects, events, err := TransitionTask(s, &InputSchedule{})
		if !errors.Is(err, ErrInvalidState) || next != s || effects != nil || events != nil {
			t.Fatalf("TransitionTask(%T) = (%v, %v, %v, %v)", s, next, effects, events, err)
		}
	}

	invalidInputs := []TaskInput{
		nil,
		(*InputSchedule)(nil), (*InputMetadataResolved)(nil), (*InputDownloadFinished)(nil),
		(*InputVerifySucceeded)(nil), (*InputRecheck)(nil), (*InputVerifyFailed)(nil), (*InputFinalizeSucceeded)(nil),
		(*InputSeedingFinished)(nil), (*InputPause)(nil), (*InputUnpause)(nil), (*InputRequeue)(nil),
		(*InputRemove)(nil), (*InputFatalError)(nil), (*InputRecover)(nil),
	}
	pending := NewPendingState()
	for _, in := range invalidInputs {
		next, effects, events, err := TransitionTask(pending, in)
		if !errors.Is(err, ErrInvalidInput) || next != pending || effects != nil || events != nil {
			t.Fatalf("TransitionTask(pending, %T) = (%v, %v, %v, %v)", in, next, effects, events, err)
		}
	}
	verifying := &VerifyingState{}
	badOutcome := &InputVerifySucceeded{Outcome: VerifySuccessOutcome(99)}
	if next, effects, events, err := TransitionTask(verifying, badOutcome); !errors.Is(err, ErrInvalidInput) || next != verifying || effects != nil || events != nil {
		t.Fatalf("TransitionTask(verifying, Outcome=99) = (%v, %v, %v, %v)", next, effects, events, err)
	}
	assertInvalidErrorKindRejected(t)
}

func assertInvalidErrorKindRejected(t *testing.T) {
	t.Helper()
	badKinds := []task.ErrorKind{task.ErrorNone, task.ErrorKind(255)}
	verifying := &VerifyingState{}
	for _, bk := range badKinds {
		if next, effects, events, err := TransitionTask(verifying, &InputVerifyFailed{Kind: bk, Message: "bad"}); !errors.Is(err, ErrInvalidInput) ||
			next != verifying || effects != nil || events != nil {
			t.Fatalf("InputVerifyFailed(%v) in Verifying = (%v, %v, %v, %v), want ErrInvalidInput", bk, next, effects, events, err)
		}
	}
	fatalEligible := []task.TaskStateKind{
		task.StateResolving, task.StateActive, task.StateVerifying, task.StateSeeding, task.StateFinalizing,
	}
	for _, stKind := range fatalEligible {
		st := mustState(t, stKind)
		for _, bk := range badKinds {
			if next, effects, events, err := TransitionTask(st, &InputFatalError{Kind: bk, Message: "bad"}); !errors.Is(err, ErrInvalidInput) ||
				next != st || effects != nil || events != nil {
				t.Fatalf("InputFatalError(%v) in %s = (%v, %v, %v, %v), want ErrInvalidInput", bk, stKind, next, effects, events, err)
			}
		}
	}
	removed := &RemovedState{}
	for _, bk := range badKinds {
		for _, in := range []TaskInput{&InputVerifyFailed{Kind: bk}, &InputFatalError{Kind: bk}} {
			if next, effects, events, err := TransitionTask(removed, in); !errors.Is(err, ErrTerminalState) ||
				!errors.Is(err, ErrIllegalTransition) || next != removed || effects != nil || events != nil {
				t.Fatalf("%s(%v) in Removed = (%v, %v, %v, %v), want ErrTerminalState", in.Name(), bk, next, effects, events, err)
			}
		}
	}
}

func TestNilReceiverAccessorsAreFailClosed(t *testing.T) {
	var es *ErrorState
	if es.ErrorKind() != task.ErrorNone || es.Message() != "" || es.IsValid() || es.IsTerminal() || es.Kind() != task.StateInvalid {
		t.Fatal("nil ErrorState accessors must be fail-closed")
	}
	zeroES := &ErrorState{}
	if zeroES.ErrorKind() != task.ErrorNone || zeroES.IsValid() || zeroES.IsTerminal() || zeroES.Kind() != task.StateError {
		t.Fatal("zero ErrorState must fail IsValid/IsTerminal and report ErrorNone")
	}
	var cs *CompletedState
	var rs *RemovedState
	if cs.IsTerminal() || rs.IsTerminal() {
		t.Fatal("nil terminal states must not report terminal")
	}
}

func TestRestoreStateRoundTrip(t *testing.T) {
	for _, kind := range task.AllTaskStateKinds() {
		errKind := task.ErrorNone
		if kind == task.StateError {
			errKind = task.ErrorNetwork
		}
		s, err := RestoreState(kind, errKind, "")
		if err != nil || !IsValidState(s) || s.Kind() != kind || s.IsTerminal() != kind.IsTerminal() {
			t.Fatalf("RestoreState(%v) = (%v, %v)", kind, s, err)
		}
	}
	if s, err := RestoreState(task.StateRemoved, task.ErrorNotFound, "hist"); err != nil || !IsValidState(s) || s.Kind() != task.StateRemoved {
		t.Fatalf("RestoreState(StateRemoved, historical error) = (%v, %v)", s, err)
	}
	for _, tc := range []struct {
		name    string
		kind    task.TaskStateKind
		errKind task.ErrorKind
	}{
		{"invalid state", task.StateInvalid, task.ErrorNone},
		{"unknown state 200", task.TaskStateKind(200), task.ErrorNone},
		{"error state with ErrorNone", task.StateError, task.ErrorNone},
		{"error state with invalid kind 255", task.StateError, task.ErrorKind(255)},
		{"active state with invalid kind 255", task.StateActive, task.ErrorKind(255)},
	} {
		if s, err := RestoreState(tc.kind, tc.errKind, "x"); !errors.Is(err, ErrInvalidState) || s != nil {
			t.Fatalf("RestoreState(%s) = (%v, %v), want ErrInvalidState", tc.name, s, err)
		}
	}
}

func TestNeedsRecovery(t *testing.T) {
	want := map[task.TaskStateKind]bool{
		task.StateResolving: true, task.StateActive: true, task.StateVerifying: true,
		task.StateFinalizing: true, task.StateSeeding: true,
	}
	for _, kind := range task.AllTaskStateKinds() {
		if got := NeedsRecovery(mustState(t, kind)); got != want[kind] {
			t.Fatalf("NeedsRecovery(%v) = %v, want %v", kind, got, want[kind])
		}
		_, _, _, err := TransitionTask(mustState(t, kind), &InputRecover{Resume: true})
		if (err == nil) != want[kind] {
			t.Fatalf("Recover on %v err = %v, needsRecovery = %v", kind, err, want[kind])
		}
	}
}

func TestErrorMessagesAreRedacted(t *testing.T) {
	const secret = "s3cr3tPassw0rd"
	msg := "GET https://alice:" + secret + "@tracker.example/announce?passkey=" + secret + " failed"
	cases := []struct {
		in   TaskInput
		want task.ErrorKind
	}{
		{&InputFatalError{Kind: task.ErrorNetwork, Message: msg}, task.ErrorNetwork},
		{&InputVerifyFailed{Kind: task.ErrorChecksumMismatch, Message: msg}, task.ErrorChecksumMismatch},
	}
	for _, tc := range cases {
		next, _, events, err := TransitionTask(mustState(t, task.StateVerifying), tc.in)
		if err != nil {
			t.Fatal(err)
		}
		es := next.(*ErrorState)
		if strings.Contains(es.Message(), secret) || es.ErrorKind() != tc.want {
			t.Fatalf("error state leaked secret or wrong kind: %q (%v)", es.Message(), es.ErrorKind())
		}
		ev := events[1].(*EventErrored)
		if strings.Contains(ev.Message, secret) || ev.Kind != tc.want {
			t.Fatalf("errored event leaked secret or wrong kind: %q (%v)", ev.Message, ev.Kind)
		}
	}
	restored, err := RestoreState(task.StateError, task.ErrorTimeout, msg)
	if err != nil || strings.Contains(restored.(*ErrorState).Message(), secret) || restored.(*ErrorState).ErrorKind() != task.ErrorTimeout {
		t.Fatalf("RestoreState leaked secret or wrong kind: (%v, %v)", restored, err)
	}
}

func TestHookKind(t *testing.T) {
	if HookInvalid.IsValid() || HookInvalid.String() != "invalid" || HookKind(99).IsValid() || HookKind(99).String() != "invalid" {
		t.Fatal("HookInvalid/unknown must be fail-closed")
	}
	want := map[HookKind]string{
		HookStart: "on-download-start", HookPause: "on-download-pause", HookStop: "on-download-stop",
		HookComplete: "on-download-complete", HookError: "on-download-error", HookBtComplete: "on-bt-download-complete",
	}
	for h, name := range want {
		if !h.IsValid() || h.String() != name {
			t.Fatalf("hook %d = (%v, %q), want %q", h, h.IsValid(), h.String(), name)
		}
	}
}

func TestHappyPathsEndToEnd(t *testing.T) {
	paths := []struct {
		name  string
		steps []TaskInput
		final task.TaskStateKind
	}{
		{"http-no-verify", []TaskInput{&InputSchedule{}, &InputMetadataResolved{}, &InputDownloadFinished{}, &InputFinalizeSucceeded{}}, task.StateCompleted},
		{"http-verify", []TaskInput{&InputSchedule{}, &InputMetadataResolved{}, &InputDownloadFinished{VerifyChecksum: true}, &InputVerifySucceeded{}, &InputFinalizeSucceeded{}}, task.StateCompleted},
		{"bt-seed", []TaskInput{
			&InputSchedule{}, &InputMetadataResolved{}, &InputDownloadFinished{VerifyChecksum: true},
			&InputVerifySucceeded{}, &InputFinalizeSucceeded{Seed: true}, &InputSeedingFinished{},
		}, task.StateCompleted},
		{"bt-post-finalize-resume", []TaskInput{
			&InputSchedule{}, &InputMetadataResolved{}, &InputDownloadFinished{},
			&InputFinalizeSucceeded{Seed: true}, &InputPause{}, &InputUnpause{},
			&InputSchedule{ResumeSeeding: true}, &InputSeedingFinished{},
		}, task.StateCompleted},
		{"pause-resume", []TaskInput{&InputSchedule{}, &InputMetadataResolved{}, &InputPause{}, &InputUnpause{}, &InputSchedule{}}, task.StateResolving},
		{"error-retry", []TaskInput{&InputSchedule{}, &InputFatalError{Kind: task.ErrorTimeout}, &InputUnpause{}, &InputSchedule{}}, task.StateResolving},
		{"verify-fail-remove", []TaskInput{
			&InputSchedule{}, &InputMetadataResolved{},
			&InputDownloadFinished{VerifyChecksum: true},
			&InputVerifyFailed{Kind: task.ErrorChecksumMismatch}, &InputRemove{},
		}, task.StateRemoved},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			state := NewPendingState()
			for _, in := range p.steps {
				next, effects, events, err := TransitionTask(state, in)
				assertStepInvariants(t, state, in, next, effects, events, err)
				if err != nil {
					t.Fatalf("%s on %v: %v", in.Name(), state.Kind(), err)
				}
				state = next
			}
			if state.Kind() != p.final {
				t.Fatalf("final = %v, want %v", state.Kind(), p.final)
			}
		})
	}
}
