package fsm

import (
	"fmt"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

//kakera:failclosed
type TaskState interface {
	sealedTaskState()
	Kind() task.TaskStateKind
	IsValid() bool
	IsTerminal() bool
}

//kakera:opaque
type PendingState struct{}

//kakera:opaque
type ResolvingState struct{}

//kakera:opaque
type ActiveState struct{}

//kakera:opaque
type VerifyingState struct{}

//kakera:opaque
type FinalizingState struct{}

//kakera:opaque
type SeedingState struct{}

//kakera:opaque
type PausedState struct{}

//kakera:opaque
type CompletedState struct{}

//kakera:opaque
type ErrorState struct {
	errKind task.ErrorKind
	message string
}

//kakera:opaque
type RemovedState struct{}

func (*PendingState) sealedTaskState()    {}
func (*ResolvingState) sealedTaskState()  {}
func (*ActiveState) sealedTaskState()     {}
func (*VerifyingState) sealedTaskState()  {}
func (*FinalizingState) sealedTaskState() {}
func (*SeedingState) sealedTaskState()    {}
func (*PausedState) sealedTaskState()     {}
func (*CompletedState) sealedTaskState()  {}
func (*ErrorState) sealedTaskState()      {}
func (*RemovedState) sealedTaskState()    {}

func (s *PendingState) Kind() task.TaskStateKind { return kindOr(s != nil, task.StatePending) }

func (s *ResolvingState) Kind() task.TaskStateKind { return kindOr(s != nil, task.StateResolving) }

func (s *ActiveState) Kind() task.TaskStateKind { return kindOr(s != nil, task.StateActive) }

func (s *VerifyingState) Kind() task.TaskStateKind { return kindOr(s != nil, task.StateVerifying) }

func (s *FinalizingState) Kind() task.TaskStateKind { return kindOr(s != nil, task.StateFinalizing) }

func (s *SeedingState) Kind() task.TaskStateKind { return kindOr(s != nil, task.StateSeeding) }

func (s *PausedState) Kind() task.TaskStateKind { return kindOr(s != nil, task.StatePaused) }

func (s *CompletedState) Kind() task.TaskStateKind { return kindOr(s != nil, task.StateCompleted) }

func (s *ErrorState) Kind() task.TaskStateKind { return kindOr(s != nil, task.StateError) }

func (s *RemovedState) Kind() task.TaskStateKind { return kindOr(s != nil, task.StateRemoved) }

func (s *PendingState) IsValid() bool { return s != nil }

func (s *ResolvingState) IsValid() bool { return s != nil }

func (s *ActiveState) IsValid() bool { return s != nil }

func (s *VerifyingState) IsValid() bool { return s != nil }

func (s *FinalizingState) IsValid() bool { return s != nil }

func (s *SeedingState) IsValid() bool { return s != nil }

func (s *PausedState) IsValid() bool { return s != nil }

func (s *CompletedState) IsValid() bool { return s != nil }

func (s *ErrorState) IsValid() bool { return s != nil && s.errKind.IsError() }

func (s *RemovedState) IsValid() bool { return s != nil }

func (s *PendingState) IsTerminal() bool { return false }

func (s *ResolvingState) IsTerminal() bool { return false }

func (s *ActiveState) IsTerminal() bool { return false }

func (s *VerifyingState) IsTerminal() bool { return false }

func (s *FinalizingState) IsTerminal() bool { return false }

func (s *SeedingState) IsTerminal() bool { return false }

func (s *PausedState) IsTerminal() bool { return false }

func (s *CompletedState) IsTerminal() bool { return s.IsValid() }

func (s *ErrorState) IsTerminal() bool { return s.IsValid() }

func (s *RemovedState) IsTerminal() bool { return s.IsValid() }

func (s *ErrorState) ErrorKind() task.ErrorKind {
	if s == nil {
		return task.ErrorNone
	}
	return s.errKind
}

func (s *ErrorState) Message() string {
	if s == nil {
		return ""
	}
	return s.message
}

func kindOr(ok bool, k task.TaskStateKind) task.TaskStateKind {
	if !ok {
		return task.StateInvalid
	}
	return k
}

func IsValidState(s TaskState) bool {
	return s != nil && s.IsValid()
}

func NewPendingState() TaskState {
	return &PendingState{}
}

func NewPausedState() TaskState {
	return &PausedState{}
}

func newErrorState(kind task.ErrorKind, message string) (*ErrorState, error) {
	if !kind.IsError() {
		return nil, fmt.Errorf("%w: error state requires concrete error kind", ErrInvalidState)
	}
	return &ErrorState{errKind: kind, message: redact.Text(message)}, nil
}

func RestoreState(kind task.TaskStateKind, errKind task.ErrorKind, errMessage string) (TaskState, error) {
	if !errKind.IsValid() {
		return nil, fmt.Errorf("%w: invalid error kind %d", ErrInvalidState, uint8(errKind))
	}
	switch kind {
	case task.StatePending:
		return &PendingState{}, nil
	case task.StateResolving:
		return &ResolvingState{}, nil
	case task.StateActive:
		return &ActiveState{}, nil
	case task.StateVerifying:
		return &VerifyingState{}, nil
	case task.StateFinalizing:
		return &FinalizingState{}, nil
	case task.StateSeeding:
		return &SeedingState{}, nil
	case task.StatePaused:
		return &PausedState{}, nil
	case task.StateCompleted:
		return &CompletedState{}, nil
	case task.StateError:
		es, err := newErrorState(errKind, errMessage)
		if err != nil {
			return nil, err
		}
		return es, nil
	case task.StateRemoved:
		return &RemovedState{}, nil
	default:
		return nil, fmt.Errorf("%w: kind %d", ErrInvalidState, uint8(kind))
	}
}

func NeedsRecovery(s TaskState) bool {
	if !IsValidState(s) {
		return false
	}
	switch s.Kind() {
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateFinalizing, task.StateSeeding:
		return true
	case task.StatePending, task.StatePaused, task.StateCompleted, task.StateError, task.StateRemoved:
		return false
	default:
		return false
	}
}

func occupiesSlot(kind task.TaskStateKind) bool {
	switch kind {
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateFinalizing:
		return true
	case task.StatePending, task.StateSeeding, task.StatePaused, task.StateCompleted, task.StateError, task.StateRemoved:
		return false
	default:
		return false
	}
}
