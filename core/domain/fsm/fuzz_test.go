package fsm

import (
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

func FuzzTransitionTask(f *testing.F) {
	f.Add([]byte{0, 0, 1, 3, 4, 6}, 7, "plain failure")
	f.Add([]byte{0, 0, 1, 9, 11, 0}, 0, "")
	f.Add([]byte{3, 15, 11, 0, 13}, -4, "https://bob:hunter2@example.com/x?token=hunter2")
	f.Add([]byte{4, 16, 18, 9, 14}, 32, "token:hunter2")
	f.Add([]byte("00"), -4, ":// :hunter2@")
	f.Add([]byte{9, 11, 0, 1, 2, 7, 8}, 1, "x")
	f.Add([]byte{255, 254, 253}, 1<<30, "y")

	kinds := task.AllTaskStateKinds()
	f.Fuzz(func(t *testing.T, data []byte, code int, message string) {
		if len(data) == 0 {
			return
		}
		state, err := RestoreState(kinds[int(data[0])%len(kinds)], code, message)
		if err != nil {
			t.Fatalf("RestoreState: %v", err)
		}
		assertNoSecretLeak(t, state, message)
		assertRealCredsRedacted(t, code, message)
		for _, b := range data[1:] {
			in := fuzzInput(b, code, message)
			next, effects, events, stepErr := TransitionTask(state, in)
			assertStepInvariants(t, state, in, next, effects, events, stepErr)
			assertNoSecretLeak(t, next, message)
			state = next
		}
	})
}

func fuzzInput(b byte, code int, message string) TaskInput {
	inputs := allInputs()
	in := inputs[int(b)%len(inputs)]
	switch v := in.(type) {
	case *InputFatalError:
		return &InputFatalError{Code: code, Message: message}
	case *InputVerifyFailed:
		return &InputVerifyFailed{Code: code, Message: message}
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
	if es.Code() <= 0 {
		t.Fatalf("error state with non-positive code %d", es.Code())
	}
	want := redact.Text(message)
	if got := es.Message(); got != want {
		t.Fatalf("error state message %q != redact.Text(%q) = %q", got, message, want)
	}
}

func assertRealCredsRedacted(t *testing.T, code int, prefix string) {
	t.Helper()
	const probe = "https://user:hunter2@example.com/file token:hunter2"
	msg := prefix + "\n" + probe
	next, _, events, err := TransitionTask(&ActiveState{}, &InputFatalError{Code: code, Message: msg})
	if err != nil {
		t.Fatalf("Active + FatalError failed: %v", err)
	}
	es := next.(*ErrorState)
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
	if ev.Message != es.Message() {
		t.Fatalf("EventErrored message %q != ErrorState message %q", ev.Message, es.Message())
	}
}
