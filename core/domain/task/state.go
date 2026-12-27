package task

import (
	"encoding"
	"fmt"
)

var (
	_ encoding.TextAppender    = StateInvalid
	_ encoding.TextMarshaler   = StateInvalid
	_ encoding.TextUnmarshaler = (*TaskStateKind)(nil)
)

//kakera:failclosed
type TaskStateKind uint8

// TaskStateKind string values are persisted verbatim in SQLite tasks.state; do not rename.
const (
	StateInvalid TaskStateKind = iota
	StatePending
	StateResolving
	StateActive
	StateVerifying
	StateFinalizing
	StateSeeding
	StatePaused
	StateCompleted
	StateError
	StateRemoved
)

func AllTaskStateKinds() []TaskStateKind {
	return []TaskStateKind{
		StatePending, StateResolving, StateActive, StateVerifying, StateFinalizing,
		StateSeeding, StatePaused, StateCompleted, StateError, StateRemoved,
	}
}

func (k TaskStateKind) IsValid() bool {
	return k >= StatePending && k <= StateRemoved
}

func (k TaskStateKind) IsTerminal() bool {
	switch k {
	case StateCompleted, StateError, StateRemoved:
		return true
	case StatePending, StateResolving, StateActive, StateVerifying, StateFinalizing, StateSeeding, StatePaused:
		return false
	default:
		return false
	}
}

func (k TaskStateKind) String() string {
	switch k {
	case StatePending:
		return "pending"
	case StateResolving:
		return "resolving"
	case StateActive:
		return "active"
	case StateVerifying:
		return "verifying"
	case StateFinalizing:
		return "finalizing"
	case StateSeeding:
		return "seeding"
	case StatePaused:
		return "paused"
	case StateCompleted:
		return "completed"
	case StateError:
		return "error"
	case StateRemoved:
		return "removed"
	default:
		return "invalid"
	}
}

func ParseTaskStateKind(raw string) (TaskStateKind, error) {
	for _, k := range AllTaskStateKinds() {
		if k.String() == raw {
			return k, nil
		}
	}
	return StateInvalid, fmt.Errorf("%w: %q", ErrInvalidTaskState, raw)
}

func (k TaskStateKind) AppendText(b []byte) ([]byte, error) {
	if !k.IsValid() {
		return b, fmt.Errorf("%w: %d", ErrInvalidTaskState, uint8(k))
	}
	return append(b, k.String()...), nil
}

func (k TaskStateKind) MarshalText() ([]byte, error) {
	return k.AppendText(nil)
}

func (k *TaskStateKind) UnmarshalText(text []byte) error {
	if k == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseTaskStateKind(string(text))
	*k = parsed
	return err
}
