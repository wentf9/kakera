package fsm_test

import (
	"errors"
	"testing"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/task"
)

func describeEffect(e fsm.TaskEffect) (string, error) {
	switch v := e.(type) {
	case *fsm.EffectPersistState:
		return "persist:" + v.State.Kind().String(), nil
	case *fsm.EffectStartSession:
		return "start", nil
	case *fsm.EffectPauseSession:
		return "pause", nil
	case *fsm.EffectCancelSession:
		return "cancel", nil
	case *fsm.EffectVerifyChecksum:
		return "verify", nil
	case *fsm.EffectFinalizeFiles:
		return "finalize", nil
	case *fsm.EffectDispatchHook:
		return "hook:" + v.Hook.String(), nil
	case *fsm.EffectScheduleNext:
		return "schedule", nil
	case *fsm.EffectResetProgress:
		return "reset", nil
	default:
		return "", errors.New("unknown effect")
	}
}

func describeEvent(ev fsm.TaskEvent) (string, error) {
	switch v := ev.(type) {
	case *fsm.EventStateChanged:
		return v.From.String() + "->" + v.To.String(), nil
	case *fsm.EventCompleted:
		return "completed", nil
	case *fsm.EventErrored:
		return "errored:" + v.Kind.String(), nil
	case *fsm.EventRemoved:
		return "removed", nil
	default:
		return "", errors.New("unknown event")
	}
}

func TestExternalConsumerDrivesLifecycle(t *testing.T) {
	state := fsm.NewPendingState()
	steps := []fsm.TaskInput{
		&fsm.InputSchedule{},
		&fsm.InputMetadataResolved{},
		&fsm.InputDownloadFinished{VerifyChecksum: true},
		&fsm.InputVerifySucceeded{},
		&fsm.InputFinalizeSucceeded{Seed: false},
	}
	var trace []string
	var evTrace []string
	for _, in := range steps {
		next, effects, events, err := fsm.TransitionTask(state, in)
		if err != nil {
			t.Fatalf("%s: %v", in.Name(), err)
		}
		for _, e := range effects {
			desc, err := describeEffect(e)
			if err != nil {
				t.Fatal(err)
			}
			trace = append(trace, desc)
		}
		for _, ev := range events {
			desc, err := describeEvent(ev)
			if err != nil {
				t.Fatal(err)
			}
			evTrace = append(evTrace, desc)
		}
		state = next
	}
	if state.Kind() != task.StateCompleted || !state.IsTerminal() {
		t.Fatalf("final state = %v", state.Kind())
	}
	if len(trace) == 0 || trace[0] != "persist:resolving" || trace[len(trace)-1] != "schedule" {
		t.Fatalf("unexpected trace %v", trace)
	}
	if len(evTrace) == 0 || evTrace[len(evTrace)-1] != "completed" {
		t.Fatalf("unexpected event trace %v", evTrace)
	}
	if _, _, _, err := fsm.TransitionTask(state, &fsm.InputPause{}); !errors.Is(err, fsm.ErrTerminalState) {
		t.Fatalf("pause on completed err = %v, want ErrTerminalState", err)
	}
	removed, _, remEvents, err := fsm.TransitionTask(state, &fsm.InputRemove{})
	if err != nil || removed.Kind() != task.StateRemoved || len(remEvents) != 2 {
		t.Fatalf("remove on completed = (%v, %v, %v)", removed, remEvents, err)
	}
	if lastEv, err := describeEvent(remEvents[1]); err != nil || lastEv != "removed" {
		t.Fatalf("last remove event = (%q, %v), want removed", lastEv, err)
	}
}
