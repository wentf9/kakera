package events

import "time"

//kakera:failclosed
type EventKind uint8

const (
	EventKindInvalid EventKind = iota
	EventKindTaskAdded
	EventKindTaskStateChanged
	EventKindTaskProgressUpdated
	EventKindTaskCompleted
	EventKindTaskErrored
	EventKindTaskRemoved
	EventKindGlobalOptionsChanged
	EventKindGlobalStatUpdated
)

func (k EventKind) IsValid() bool {
	return k.Backpressure().IsValid()
}

func (k EventKind) String() string {
	switch k {
	case EventKindTaskAdded:
		return "task_added"
	case EventKindTaskStateChanged:
		return "task_state_changed"
	case EventKindTaskProgressUpdated:
		return "task_progress_updated"
	case EventKindTaskCompleted:
		return "task_completed"
	case EventKindTaskErrored:
		return "task_errored"
	case EventKindTaskRemoved:
		return "task_removed"
	case EventKindGlobalOptionsChanged:
		return "global_options_changed"
	case EventKindGlobalStatUpdated:
		return "global_stat_updated"
	default:
		return "invalid"
	}
}

func (k EventKind) Backpressure() BackpressurePolicy {
	switch k {
	case EventKindTaskProgressUpdated, EventKindGlobalStatUpdated:
		return BackpressureCoalesceLatest
	case EventKindTaskAdded, EventKindTaskStateChanged, EventKindTaskCompleted,
		EventKindTaskErrored, EventKindTaskRemoved, EventKindGlobalOptionsChanged:
		return BackpressureBlockWithContext
	default:
		return BackpressureInvalid
	}
}

//kakera:failclosed
type BackpressurePolicy uint8

const (
	BackpressureInvalid BackpressurePolicy = iota
	BackpressureBlockWithContext
	BackpressureCoalesceLatest
)

func (p BackpressurePolicy) IsValid() bool {
	switch p {
	case BackpressureBlockWithContext, BackpressureCoalesceLatest:
		return true
	default:
		return false
	}
}

func (p BackpressurePolicy) String() string {
	switch p {
	case BackpressureBlockWithContext:
		return "block_with_context"
	case BackpressureCoalesceLatest:
		return "coalesce_latest"
	default:
		return "invalid"
	}
}

//kakera:opaque
//kakera:failclosed
type EventMeta struct {
	seq   uint64
	at    time.Time
	valid bool
}

func NewEventMeta(seq uint64, at time.Time) (EventMeta, error) {
	if seq == 0 || at.IsZero() {
		return EventMeta{}, ErrInvalidEventMeta
	}
	return EventMeta{seq: seq, at: at, valid: true}, nil
}

func (m EventMeta) IsValid() bool {
	return m.valid && m.seq != 0 && !m.at.IsZero()
}

func (m EventMeta) Seq() uint64 {
	if !m.IsValid() {
		return 0
	}
	return m.seq
}

func (m EventMeta) At() time.Time {
	if !m.IsValid() {
		return time.Time{}
	}
	return m.at
}
