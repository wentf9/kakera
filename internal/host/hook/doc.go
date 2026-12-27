package hook

import "errors"

var (
	ErrInvalidConfig         = errors.New("hook: invalid dispatcher config")
	ErrInvalidDispatcher     = errors.New("hook: uninitialized dispatcher")
	ErrDispatcherClosed      = errors.New("hook: dispatcher closed")
	ErrShellHookFailed       = errors.New("hook: shell script failed")
	ErrWebhookDeliveryFailed = errors.New("hook: webhook delivery failed")
)
