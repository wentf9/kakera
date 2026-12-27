package cli

import "errors"

var ErrInvalidArgs = errors.New("cli: invalid arguments")

var ErrUnknownCommand = errors.New("cli: unknown command")

var ErrInvalidFlag = errors.New("cli: invalid flag")

var ErrInvalidLogConfig = errors.New("cli: invalid log configuration")

var ErrLogControllerClosed = errors.New("cli: log controller closed")

var ErrInvalidSession = errors.New("cli: invalid aria2 session")

var ErrSessionTooLarge = errors.New("cli: aria2 session exceeds size limit")

var ErrInvalidAPIConfig = errors.New("cli: invalid API client configuration")

var ErrAPIRequest = errors.New("cli: API request failed")

var ErrAPIStatus = errors.New("cli: API returned error status")

var ErrFileTooLarge = errors.New("cli: file exceeds size limit")

var ErrTaskNotRetryable = errors.New("cli: task is not in error state")
