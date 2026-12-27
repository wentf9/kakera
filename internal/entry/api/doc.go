package api

import "errors"

var (
	ErrInvalidConfig  = errors.New("api: invalid config")
	ErrHandlerInvalid = errors.New("api: handler not initialized")
	ErrHandlerClosed  = errors.New("api: handler closed")
	ErrUnauthorized   = errors.New("api: unauthorized")
	ErrBadRequest     = errors.New("api: bad request")
	ErrForbidden      = errors.New("api: forbidden")
	ErrConfigLocked   = errors.New("api: config locked")
	ErrNotConfigured  = errors.New("api: subsystem not configured")
)
