package fsm

import (
	"fmt"

	"github.com/wentf9/kakera/core/domain/task"
)

func TransitionTask(state TaskState, input TaskInput) (TaskState, []TaskEffect, []TaskEvent, error) {
	if !IsValidState(state) {
		return state, nil, nil, fmt.Errorf("%w: %T", ErrInvalidState, state)
	}
	if input == nil || !input.present() {
		return state, nil, nil, fmt.Errorf("%w: %T", ErrInvalidInput, input)
	}
	switch in := input.(type) {
	case *InputSchedule:
		return onSchedule(state, in)
	case *InputMetadataResolved:
		return onMetadataResolved(state, in)
	case *InputDownloadFinished:
		return onDownloadFinished(state, in)
	case *InputVerifySucceeded:
		return onVerifySucceeded(state, in)
	case *InputRecheck:
		return onRecheck(state, in)
	case *InputVerifyFailed:
		return onVerifyFailed(state, in)
	case *InputFinalizeSucceeded:
		return onFinalizeSucceeded(state, in)
	case *InputSeedingFinished:
		return onSeedingFinished(state, in)
	case *InputPause:
		return onPause(state, in)
	case *InputUnpause:
		return onUnpause(state, in)
	case *InputRequeue:
		return onRequeue(state, in)
	case *InputRemove:
		return onRemove(state, in)
	case *InputFatalError:
		return onFatalError(state, in)
	case *InputRecover:
		return onRecover(state, in)
	default:
		return state, nil, nil, fmt.Errorf("%w: unknown input %T", ErrInvalidInput, input)
	}
}

type persistPlan struct {
	beforePersist []TaskEffect
	afterPersist  []TaskEffect
	postHook      HookKind
}

func commit(from, to TaskState, p persistPlan) (TaskState, []TaskEffect, []TaskEvent, error) {
	fk, tk := from.Kind(), to.Kind()
	effects := make([]TaskEffect, 0, len(p.beforePersist)+len(p.afterPersist)+3)
	effects = append(effects, p.beforePersist...)
	effects = append(effects, &EffectPersistState{State: to})
	effects = append(effects, p.afterPersist...)
	if p.postHook.IsValid() {
		effects = append(effects, &EffectDispatchHook{Hook: p.postHook})
	}
	if (occupiesSlot(fk) && !occupiesSlot(tk)) || (tk == task.StatePending && fk != task.StatePending) {
		effects = append(effects, &EffectScheduleNext{})
	}
	events := []TaskEvent{&EventStateChanged{From: fk, To: tk}}
	if tk == task.StateCompleted {
		events = append(events, &EventCompleted{})
	}
	if es, ok := to.(*ErrorState); ok {
		events = append(events, &EventErrored{Kind: es.ErrorKind(), Message: es.Message()})
	}
	if tk == task.StateRemoved {
		events = append(events, &EventRemoved{})
	}
	return to, effects, events, nil
}

func illegal(state TaskState, in TaskInput) (TaskState, []TaskEffect, []TaskEvent, error) {
	if state.IsTerminal() {
		return rejectWith(state, in, ErrTerminalState)
	}
	return state, nil, nil, fmt.Errorf("%w: %s in state %s", ErrIllegalTransition, in.Name(), state.Kind())
}

func rejectWith(state TaskState, in TaskInput, reason error) (TaskState, []TaskEffect, []TaskEvent, error) {
	return state, nil, nil, fmt.Errorf("%w: %w: %s in state %s", ErrIllegalTransition, reason, in.Name(), state.Kind())
}

func onSchedule(state TaskState, in *InputSchedule) (TaskState, []TaskEffect, []TaskEvent, error) {
	if state.Kind() != task.StatePending {
		return illegal(state, in)
	}
	if in.ResumeSeeding {
		return commit(state, &SeedingState{}, persistPlan{afterPersist: []TaskEffect{&EffectStartSession{}}, postHook: HookStart})
	}
	return commit(state, &ResolvingState{}, persistPlan{afterPersist: []TaskEffect{&EffectStartSession{}}, postHook: HookStart})
}

func onMetadataResolved(state TaskState, in *InputMetadataResolved) (TaskState, []TaskEffect, []TaskEvent, error) {
	if state.Kind() != task.StateResolving {
		return illegal(state, in)
	}
	return commit(state, &ActiveState{}, persistPlan{})
}

func onDownloadFinished(state TaskState, in *InputDownloadFinished) (TaskState, []TaskEffect, []TaskEvent, error) {
	if state.Kind() != task.StateActive {
		return illegal(state, in)
	}
	if in.VerifyChecksum {
		return commit(state, &VerifyingState{}, persistPlan{afterPersist: []TaskEffect{&EffectVerifyChecksum{}}})
	}
	return commit(state, &FinalizingState{}, persistPlan{afterPersist: []TaskEffect{&EffectFinalizeFiles{}}})
}

func onVerifySucceeded(state TaskState, in *InputVerifySucceeded) (TaskState, []TaskEffect, []TaskEvent, error) {
	if state.Kind() != task.StateVerifying {
		return illegal(state, in)
	}
	switch in.Outcome {
	case VerifySuccessFinalize:
		return commit(state, &FinalizingState{}, persistPlan{afterPersist: []TaskEffect{&EffectFinalizeFiles{}}})
	case VerifySuccessCompleted:
		return commit(state, &CompletedState{}, persistPlan{})
	case VerifySuccessPaused:
		return commit(state, &PausedState{}, persistPlan{})
	default:
		return state, nil, nil, fmt.Errorf("%w: unknown verify outcome %d", ErrInvalidInput, in.Outcome)
	}
}

func onRecheck(state TaskState, in *InputRecheck) (TaskState, []TaskEffect, []TaskEvent, error) {
	switch state.Kind() {
	case task.StateCompleted, task.StateError, task.StatePaused:
		return commit(state, &VerifyingState{}, persistPlan{afterPersist: []TaskEffect{&EffectVerifyChecksum{}}})
	default:
		return illegal(state, in)
	}
}

func onVerifyFailed(state TaskState, in *InputVerifyFailed) (TaskState, []TaskEffect, []TaskEvent, error) {
	if state.Kind() != task.StateVerifying {
		return illegal(state, in)
	}
	if !in.Kind.IsError() {
		return state, nil, nil, fmt.Errorf("%w: verify-failed requires valid error kind, got %v", ErrInvalidInput, in.Kind)
	}
	es, err := newErrorState(in.Kind, in.Message)
	if err != nil {
		return state, nil, nil, fmt.Errorf("%w: %w", ErrInvalidInput, err)
	}
	return commit(state, es, persistPlan{
		afterPersist: []TaskEffect{&EffectCancelSession{Force: true}},
		postHook:     HookError,
	})
}

func onFinalizeSucceeded(state TaskState, in *InputFinalizeSucceeded) (TaskState, []TaskEffect, []TaskEvent, error) {
	if state.Kind() != task.StateFinalizing {
		return illegal(state, in)
	}
	if in.Seed {
		return commit(state, &SeedingState{}, persistPlan{postHook: HookBtComplete})
	}
	return commit(state, &CompletedState{}, persistPlan{postHook: HookComplete})
}

func onSeedingFinished(state TaskState, in *InputSeedingFinished) (TaskState, []TaskEffect, []TaskEvent, error) {
	if state.Kind() != task.StateSeeding {
		return illegal(state, in)
	}
	return commit(state, &CompletedState{}, persistPlan{
		afterPersist: []TaskEffect{&EffectCancelSession{Force: false}},
		postHook:     HookComplete,
	})
}

func onPause(state TaskState, in *InputPause) (TaskState, []TaskEffect, []TaskEvent, error) {
	switch state.Kind() {
	case task.StatePending:
		return commit(state, &PausedState{}, persistPlan{postHook: HookPause})
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateSeeding:
		return commit(state, &PausedState{}, persistPlan{
			afterPersist: []TaskEffect{&EffectPauseSession{Force: in.Force}},
			postHook:     HookPause,
		})
	case task.StateFinalizing:
		return rejectWith(state, in, ErrNotInterruptible)
	case task.StatePaused:
		return rejectWith(state, in, ErrAlreadyPaused)
	default:
		return illegal(state, in)
	}
}

func onUnpause(state TaskState, in *InputUnpause) (TaskState, []TaskEffect, []TaskEvent, error) {
	switch state.Kind() {
	case task.StatePaused, task.StateError:
		return commit(state, &PendingState{}, persistPlan{})
	default:
		return illegal(state, in)
	}
}

func onRequeue(state TaskState, in *InputRequeue) (TaskState, []TaskEffect, []TaskEvent, error) {
	switch state.Kind() {
	case task.StateResolving, task.StateActive, task.StateVerifying:
		return commit(state, &PendingState{}, persistPlan{afterPersist: []TaskEffect{&EffectCancelSession{Force: false}}})
	default:
		return illegal(state, in)
	}
}

func onRemove(state TaskState, in *InputRemove) (TaskState, []TaskEffect, []TaskEvent, error) {
	switch state.Kind() {
	case task.StatePending, task.StatePaused:
		return commit(state, &RemovedState{}, persistPlan{postHook: HookStop})
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateSeeding:
		return commit(state, &RemovedState{}, persistPlan{
			afterPersist: []TaskEffect{&EffectCancelSession{Force: in.Force}},
			postHook:     HookStop,
		})
	case task.StateCompleted, task.StateError:
		return commit(state, &RemovedState{}, persistPlan{})
	case task.StateFinalizing:
		return rejectWith(state, in, ErrNotInterruptible)
	default:
		return illegal(state, in)
	}
}

func onFatalError(state TaskState, in *InputFatalError) (TaskState, []TaskEffect, []TaskEvent, error) {
	switch state.Kind() {
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateSeeding:
		if !in.Kind.IsError() {
			return state, nil, nil, fmt.Errorf("%w: fatal-error requires valid error kind, got %v", ErrInvalidInput, in.Kind)
		}
		es, err := newErrorState(in.Kind, in.Message)
		if err != nil {
			return state, nil, nil, fmt.Errorf("%w: %w", ErrInvalidInput, err)
		}
		return commit(state, es, persistPlan{
			afterPersist: []TaskEffect{&EffectCancelSession{Force: true}},
			postHook:     HookError,
		})
	case task.StateFinalizing:
		if !in.Kind.IsError() {
			return state, nil, nil, fmt.Errorf("%w: fatal-error requires valid error kind, got %v", ErrInvalidInput, in.Kind)
		}
		es, err := newErrorState(in.Kind, in.Message)
		if err != nil {
			return state, nil, nil, fmt.Errorf("%w: %w", ErrInvalidInput, err)
		}
		return commit(state, es, persistPlan{postHook: HookError})
	default:
		return illegal(state, in)
	}
}

func onRecover(state TaskState, in *InputRecover) (TaskState, []TaskEffect, []TaskEvent, error) {
	switch state.Kind() {
	case task.StateVerifying:
		if in.RestoreComplete {
			return commit(state, &CompletedState{}, persistPlan{})
		}
		var before []TaskEffect
		if in.PartMissing {
			before = []TaskEffect{&EffectResetProgress{}}
		}
		if in.Resume {
			return commit(state, &PendingState{}, persistPlan{beforePersist: before})
		}
		return commit(state, &PausedState{}, persistPlan{beforePersist: before})
	case task.StateResolving, task.StateActive, task.StateSeeding:
		var before []TaskEffect
		if in.PartMissing {
			before = []TaskEffect{&EffectResetProgress{}}
		}
		if in.Resume {
			return commit(state, &PendingState{}, persistPlan{beforePersist: before})
		}
		return commit(state, &PausedState{}, persistPlan{beforePersist: before})
	case task.StateFinalizing:
		return state, []TaskEffect{&EffectFinalizeFiles{}}, nil, nil
	default:
		return illegal(state, in)
	}
}
