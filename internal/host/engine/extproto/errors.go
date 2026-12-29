package extproto

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	ErrInvalidConfig          = errors.New("extproto: invalid engine config")
	ErrInvalidEngine          = errors.New("extproto: uninitialized engine")
	ErrEngineClosed           = errors.New("extproto: engine closed")
	ErrInvalidSession         = errors.New("extproto: uninitialized session")
	ErrUnsupportedURI         = errors.New("extproto: unsupported URI")
	ErrAuthFailed             = errors.New("extproto: authentication failed")
	ErrHostKeyRequired        = errors.New("extproto: SFTP HostKeyCallback is required")
	ErrHostKeyRejected        = errors.New("extproto: SSH host key verification failed")
	ErrRemoteNotFound         = errors.New("extproto: remote resource not found")
	ErrProtocol               = errors.New("extproto: protocol error")
	ErrTruncatedTransfer      = errors.New("extproto: transfer truncated before expected length")
	ErrRecursiveLimitExceeded = errors.New("extproto: recursive listing limit exceeded")
	ErrEmptyDirectory         = errors.New("extproto: remote directory is empty")

	errRangeNotSupported = errors.New("extproto: remote does not support byte ranges")
	errConnLimitReached  = errors.New("extproto: remote connection limit reached")
	errTransientTransfer = errors.New("extproto: transient transfer error")
)

type transientTransferError struct {
	msg        string
	cause      error
	retryAfter time.Duration
}

func (e *transientTransferError) Error() string { return e.msg }

func (e *transientTransferError) Unwrap() error {
	if e.cause != nil {
		return e.cause
	}
	return errTransientTransfer
}

func (e *transientTransferError) Is(target error) bool {
	return target == errTransientTransfer || target == ports.ErrTransientRemote
}

func newTransientTransferErr(contextMsg string, cause error, retryAfter time.Duration) error {
	cleanCtx := redact.Text(contextMsg)
	if retryAfter < 0 {
		retryAfter = 0
	}
	msg := fmt.Sprintf("%s: %s", errTransientTransfer.Error(), cleanCtx)
	if cause != nil {
		msg = fmt.Sprintf("%s: %s: %s", errTransientTransfer.Error(), cleanCtx, redact.Error(cause))
	}
	return &transientTransferError{
		msg:        msg,
		cause:      cause,
		retryAfter: retryAfter,
	}
}

func isTransientTransferErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, errTransientTransfer) || errors.Is(err, ports.ErrTransientRemote)
}

func transientRetryAfter(err error) time.Duration {
	if te, ok := errors.AsType[*transientTransferError](err); ok && te.retryAfter > 0 {
		return te.retryAfter
	}
	if re, ok := errors.AsType[*ports.RemoteError](err); ok && re.RetryAfter > 0 {
		return re.RetryAfter
	}
	return 0
}

type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

func wrapRedactedErr(sentinel error, contextMsg string, err error) error {
	cleanCtx := redact.Text(contextMsg)
	if err == nil {
		return &redactedError{
			msg:   fmt.Sprintf("%s: %s", sentinel.Error(), cleanCtx),
			cause: sentinel,
		}
	}
	cleanCause := redact.Error(err)
	return &redactedError{
		msg:   fmt.Sprintf("%s: %s: %s", sentinel.Error(), cleanCtx, cleanCause),
		cause: sentinel,
	}
}

func redactExternalErr(err error) error {
	if err == nil {
		return nil
	}
	msg := redact.Error(err)
	if msg == err.Error() {
		return err
	}
	return &redactedError{msg: msg, cause: classifySentinel(err)}
}

func classifySentinel(err error) error {
	switch {
	case errors.Is(err, ErrAuthFailed):
		return ErrAuthFailed
	case errors.Is(err, ErrHostKeyRejected):
		return ErrHostKeyRejected
	case errors.Is(err, ErrRemoteNotFound):
		return ErrRemoteNotFound
	case errors.Is(err, ErrEmptyDirectory):
		return ErrEmptyDirectory
	case errors.Is(err, ErrRecursiveLimitExceeded):
		return ErrRecursiveLimitExceeded
	case errors.Is(err, ErrUnsupportedURI):
		return ErrUnsupportedURI
	case errors.Is(err, ErrInvalidConfig):
		return ErrInvalidConfig
	case errors.Is(err, ports.ErrSourceChanged):
		return ports.ErrSourceChanged
	case errors.Is(err, ports.ErrInsufficientSpace):
		return ports.ErrInsufficientSpace
	case errors.Is(err, ports.ErrPathEscape):
		return ports.ErrPathEscape
	case errors.Is(err, ports.ErrReadOnly):
		return ports.ErrReadOnly
	case errors.Is(err, fs.ErrPermission):
		return fs.ErrPermission
	case errors.Is(err, ports.ErrAlreadyExists):
		return ports.ErrAlreadyExists
	case errors.Is(err, ports.ErrSinkClosed):
		return ports.ErrSinkClosed
	case errors.Is(err, ports.ErrInvalidArgument):
		return ports.ErrInvalidArgument
	case errors.Is(err, ports.ErrUnsupportedRange):
		return ports.ErrUnsupportedRange
	case errors.Is(err, errTransientTransfer), errors.Is(err, ports.ErrTransientRemote):
		return ports.ErrTransientRemote
	case errors.Is(err, ErrTruncatedTransfer):
		return ErrTruncatedTransfer
	default:
		return ErrProtocol
	}
}

func errorKindForExtProto(err error) task.ErrorKind {
	switch {
	case err == nil:
		return task.ErrorUnknown
	case errors.Is(err, ErrRemoteNotFound), errors.Is(err, ErrEmptyDirectory):
		return task.ErrorNotFound
	case errors.Is(err, ports.ErrInsufficientSpace):
		return task.ErrorInsufficientSpace
	case errors.Is(err, ErrAuthFailed), errors.Is(err, ports.ErrLinkExpired), errors.Is(err, ErrHostKeyRejected):
		return task.ErrorAuthFailed
	case errors.Is(err, ErrUnsupportedURI), errors.Is(err, ports.ErrInvalidArgument),
		errors.Is(err, ErrRecursiveLimitExceeded), errors.Is(err, ErrInvalidConfig):
		return task.ErrorInvalidInput
	case errors.Is(err, ports.ErrSourceChanged):
		return task.ErrorSourceChanged
	case errors.Is(err, ports.ErrUnsupportedRange), errors.Is(err, ErrProtocol), errors.Is(err, ErrTruncatedTransfer):
		return task.ErrorProtocol
	case errors.Is(err, context.DeadlineExceeded):
		return task.ErrorTimeout
	case isTransientTransferErr(err):
		return task.ErrorNetwork
	case errors.Is(err, ports.ErrPathEscape), errors.Is(err, ports.ErrReadOnly),
		errors.Is(err, fs.ErrPermission),
		errors.Is(err, ports.ErrAlreadyExists), errors.Is(err, ports.ErrSinkClosed):
		return task.ErrorDiskIO
	default:
		return task.ErrorUnknown
	}
}
