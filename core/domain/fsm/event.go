package fsm

import "github.com/wentf9/kakera/core/domain/task"

//kakera:failclosed
type TaskEvent interface {
	sealedTaskEvent()
	Name() string
}

type EventStateChanged struct {
	From task.TaskStateKind
	To   task.TaskStateKind
}

type EventCompleted struct{}

type EventErrored struct {
	Kind    task.ErrorKind
	Message string
}

type EventRemoved struct{}

func (*EventStateChanged) sealedTaskEvent() {}
func (*EventCompleted) sealedTaskEvent()    {}
func (*EventErrored) sealedTaskEvent()      {}
func (*EventRemoved) sealedTaskEvent()      {}

func (*EventStateChanged) Name() string { return "state-changed" }

func (*EventCompleted) Name() string { return "completed" }

func (*EventErrored) Name() string { return "errored" }

func (*EventRemoved) Name() string { return "removed" }
