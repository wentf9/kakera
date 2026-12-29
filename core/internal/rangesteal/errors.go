package rangesteal

import (
	"context"
	"errors"
	"io/fs"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	ErrInvalidConfig   = errors.New("rangesteal: invalid engine config")
	ErrSessionClosed   = errors.New("rangesteal: session closed")
	ErrUnsupportedURI  = errors.New("rangesteal: unsupported http uri")
	ErrFlushIncomplete = errors.New("rangesteal: disk sink failed to acknowledge flushed ranges")
)

func errorKindFor(err error) task.ErrorKind {
	if err == nil {
		return task.ErrorUnknown
	}
	if re, ok := errors.AsType[*ports.RemoteError](err); ok {
		return errorKindForRemoteError(re)
	}
	return errorKindForNonRemote(err)
}

func errorKindForRemoteError(re *ports.RemoteError) task.ErrorKind {
	if re.Kind != nil {
		switch {
		case errors.Is(re.Kind, ports.ErrLinkExpired):
			return task.ErrorAuthFailed
		case errors.Is(re.Kind, ports.ErrSourceChanged):
			return task.ErrorSourceChanged
		case errors.Is(re.Kind, ports.ErrUnsupportedRange):
			return task.ErrorProtocol
		case errors.Is(re.Kind, ports.ErrTransientRemote):
			if re.HTTPStatus == 408 {
				return task.ErrorTimeout
			}
			return task.ErrorNetwork
		case errors.Is(re.Kind, ports.ErrFatalRemote):
			if re.HTTPStatus == 404 || re.HTTPStatus <= 0 {
				return task.ErrorNotFound
			}
			if re.HTTPStatus >= 400 && re.HTTPStatus <= 499 {
				return task.ErrorRemoteFatal
			}
			return task.ErrorProtocol
		default:
			if kind := errorKindForNonRemote(re.Kind); kind != task.ErrorUnknown {
				return kind
			}
		}
	}
	if kind := errorKindForHTTPStatus(re.HTTPStatus); kind.IsError() {
		return kind
	}
	if re.Cause != nil {
		return errorKindFor(re.Cause)
	}
	return task.ErrorUnknown
}

func errorKindForNonRemote(err error) task.ErrorKind {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return task.ErrorTimeout
	case errors.Is(err, ports.ErrInsufficientSpace):
		return task.ErrorInsufficientSpace
	case errors.Is(err, ports.ErrLinkExpired):
		return task.ErrorAuthFailed
	case errors.Is(err, ports.ErrSourceChanged):
		return task.ErrorSourceChanged
	case errors.Is(err, ports.ErrUnsupportedRange):
		return task.ErrorProtocol
	case errors.Is(err, ports.ErrFatalRemote):
		return task.ErrorNotFound
	case errors.Is(err, ports.ErrTransientRemote),
		errors.Is(err, ports.ErrFetcherClosed):
		return task.ErrorNetwork
	case errors.Is(err, ports.ErrPathEscape),
		errors.Is(err, ports.ErrReadOnly),
		errors.Is(err, fs.ErrPermission),
		errors.Is(err, ports.ErrAlreadyExists),
		errors.Is(err, ports.ErrSinkClosed),
		errors.Is(err, ErrFlushIncomplete):
		return task.ErrorDiskIO
	case errors.Is(err, ports.ErrInvalidArgument),
		errors.Is(err, ports.ErrFlavorMismatch),
		errors.Is(err, ErrInvalidConfig),
		errors.Is(err, ErrUnsupportedURI),
		isPathAlgError(err):
		return task.ErrorInvalidInput
	default:
		return task.ErrorUnknown
	}
}

func errorKindForHTTPStatus(status int) task.ErrorKind {
	switch {
	case status == 404:
		return task.ErrorNotFound
	case status == 401 || status == 403 || status == 410:
		return task.ErrorAuthFailed
	case status == 408:
		return task.ErrorTimeout
	case status == 412:
		return task.ErrorSourceChanged
	case status == 416:
		return task.ErrorProtocol
	case status == 429 || (status >= 500 && status <= 599):
		return task.ErrorNetwork
	case status >= 400 && status <= 499:
		return task.ErrorRemoteFatal
	case status >= 100 && status <= 599:
		return task.ErrorProtocol
	default:
		return task.ErrorNone
	}
}

func isPathAlgError(err error) bool {
	return errors.Is(err, pathalg.ErrInvalidFlavor) ||
		errors.Is(err, pathalg.ErrEmptyPath) ||
		errors.Is(err, pathalg.ErrInvalidUTF8) ||
		errors.Is(err, pathalg.ErrContainsNUL) ||
		errors.Is(err, pathalg.ErrNotAbsolute) ||
		errors.Is(err, pathalg.ErrInvalidDir) ||
		errors.Is(err, pathalg.ErrPathTraversal) ||
		errors.Is(err, pathalg.ErrInvalidComponent) ||
		errors.Is(err, pathalg.ErrReservedName) ||
		errors.Is(err, pathalg.ErrComponentTooLong) ||
		errors.Is(err, pathalg.ErrInvalidSuffix)
}
