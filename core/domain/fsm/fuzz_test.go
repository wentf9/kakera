package fsm

import (
	"errors"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

func FuzzTransitionTask(f *testing.F) {
	f.Add([]byte{0, 0, 1, 3, 4, 6}, uint8(task.ErrorNetwork), "plain failure")
	f.Add([]byte{0, 0, 1, 9, 11, 0}, uint8(task.ErrorNone), "")
	f.Add([]byte{3, 15, 11, 0, 13}, uint8(task.ErrorAuthFailed), "https://bob:hunter2@example.com/x?token=hunter2")
	f.Add([]byte{4, 16, 18, 9, 14}, uint8(task.ErrorChecksumMismatch), "token:hunter2")
	f.Add([]byte("00"), uint8(255), ":// :hunter2@")
	f.Add([]byte{9, 11, 0, 1, 2, 7, 8}, uint8(task.ErrorUnknown), "x")
	f.Add([]byte{255, 254, 253}, uint8(15), "y")

	kinds := task.AllTaskStateKinds()
	f.Fuzz(func(t *testing.T, data []byte, kindByte uint8, message string) {
		if len(data) == 0 {
			return
		}
		startKind := kinds[int(data[0])%len(kinds)]
		errKind := task.ErrorKind(kindByte)
		state, err := RestoreState(startKind, errKind, message)
		wantRestoreErr := !errKind.IsValid() || (startKind == task.StateError && !errKind.IsError())
		if wantRestoreErr {
			if !errors.Is(err, ErrInvalidState) || state != nil {
				t.Fatalf("RestoreState(%v, %d) = (%v, %v), want ErrInvalidState", startKind, kindByte, state, err)
			}
			fallbackKind := task.ErrorNone
			if startKind == task.StateError {
				fallbackKind = task.ErrorUnknown
			}
			state, err = RestoreState(startKind, fallbackKind, message)
			if err != nil {
				t.Fatalf("fallback RestoreState(%v): %v", startKind, err)
			}
		} else if err != nil {
			t.Fatalf("RestoreState(%v, %d): %v", startKind, kindByte, err)
		}
		assertNoSecretLeak(t, state, message)
		assertRealCredsRedacted(t, errKind, message)
		for _, b := range data[1:] {
			in := fuzzInput(b, errKind, message)
			next, effects, events, stepErr := TransitionTask(state, in)
			assertStepInvariants(t, state, in, next, effects, events, stepErr)
			assertNoSecretLeak(t, next, message)
			state = next
		}
	})
}

func fuzzInput(b byte, errKind task.ErrorKind, message string) TaskInput {
	inputs := allInputs()
	in := inputs[int(b)%len(inputs)]
	switch v := in.(type) {
	case *InputFatalError:
		return &InputFatalError{Kind: errKind, Message: message}
	case *InputVerifyFailed:
		return &InputVerifyFailed{Kind: errKind, Message: message}
	case *InputSchedule, *InputMetadataResolved, *InputDownloadFinished, *InputVerifySucceeded,
		*InputRecheck, *InputFinalizeSucceeded, *InputSeedingFinished, *InputPause, *InputUnpause, *InputRequeue,
		*InputRemove, *InputRecover:
		return v
	default:
		panic("unknown input")
	}
}

func assertNoSecretLeak(t *testing.T, s TaskState, message string) {
	t.Helper()
	es, isErr := s.(*ErrorState)
	if !isErr {
		return
	}
	if !es.ErrorKind().IsError() {
		t.Fatalf("error state with non-error kind %v", es.ErrorKind())
	}
	want := redact.Text(message)
	if got := es.Message(); got != want {
		t.Fatalf("error state message %q != redact.Text(%q) = %q", got, message, want)
	}
}

func assertRealCredsRedacted(t *testing.T, errKind task.ErrorKind, prefix string) {
	t.Helper()
	const probe = "https://user:hunter2@example.com/file token:hunter2"
	msg := prefix + "\n" + probe
	active := &ActiveState{}
	next, effects, events, err := TransitionTask(active, &InputFatalError{Kind: errKind, Message: msg})
	if !errKind.IsError() {
		if !errors.Is(err, ErrInvalidInput) || next != active || effects != nil || events != nil {
			t.Fatalf("Active + FatalError(%v) = (%v, %v, %v, %v), want ErrInvalidInput", errKind, next, effects, events, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("Active + FatalError(%v) failed: %v", errKind, err)
	}
	es := next.(*ErrorState)
	if es.ErrorKind() != errKind {
		t.Fatalf("ErrorState.ErrorKind() = %v, want %v", es.ErrorKind(), errKind)
	}
	if es.Message() != redact.Text(msg) {
		t.Fatalf("probe error message mismatch: got %q", es.Message())
	}
	_, tail, hasTail := strings.Cut(es.Message(), "\n")
	if !hasTail {
		t.Fatalf("missing probe line in %q", es.Message())
	}
	lastLine := tail[strings.LastIndex(tail, "\n")+1:]
	if strings.Contains(lastLine, "hunter2") {
		t.Fatalf("real credentials leaked in error state probe line %q", lastLine)
	}
	ev := events[1].(*EventErrored)
	if ev.Kind != errKind || ev.Message != es.Message() {
		t.Fatalf("EventErrored = (%v, %q), want (%v, %q)", ev.Kind, ev.Message, errKind, es.Message())
	}
}
