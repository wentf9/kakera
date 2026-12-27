package task

import "errors"

var ErrInvalidTaskID = errors.New("task: invalid task id")

var ErrInvalidTaskState = errors.New("task: invalid task state")

var ErrInvalidFinalizingPhase = errors.New("task: invalid finalizing phase")

var ErrInvalidProtocol = errors.New("task: invalid protocol")

var ErrInvalidErrorKind = errors.New("task: invalid error kind")

var ErrNilReceiver = errors.New("task: unmarshal receiver must not be nil")
