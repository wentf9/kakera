package fsm

import "errors"

const ErrorCodeUnknown = 1

var (
	ErrInvalidState = errors.New("fsm: invalid task state")

	ErrInvalidInput = errors.New("fsm: invalid task input")

	ErrIllegalTransition = errors.New("fsm: illegal task transition")

	ErrAlreadyPaused = errors.New("fsm: task already paused")

	ErrTerminalState = errors.New("fsm: task is in a terminal state")

	ErrNotInterruptible = errors.New("fsm: task finalization is not interruptible")
)
