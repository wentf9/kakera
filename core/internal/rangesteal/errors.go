package rangesteal

import (
	"context"
	"errors"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

var (
	ErrInvalidConfig   = errors.New("rangesteal: invalid engine config")
	ErrSessionClosed   = errors.New("rangesteal: session closed")
	ErrUnsupportedURI  = errors.New("rangesteal: unsupported http uri")
	ErrFlushIncomplete = errors.New("rangesteal: disk sink failed to acknowledge flushed ranges")
)

const (
	errorCodeTimeout          = 2
	errorCodeNotFound         = 3
	errorCodeNetworkProblem   = 6
	errorCodeInsufficientDisk = 9
	errorCodeDiskIO           = 16
	errorCodeHTTPProtocol     = 22
	errorCodeHTTPAuth         = 24
	errorCodeInvalidOption    = 28
)

func errorCodeFor(err error) int {
	if err == nil {
		return fsm.ErrorCodeUnknown
	}
	if re, ok := errors.AsType[*ports.RemoteError](err); ok {
		return errorCodeForRemoteError(re)
	}
	return errorCodeForNonRemote(err)
}

func errorCodeForRemoteError(re *ports.RemoteError) int {
	if re.Kind != nil {
		switch {
		case errors.Is(re.Kind, ports.ErrLinkExpired):
			return errorCodeHTTPAuth
		case errors.Is(re.Kind, ports.ErrSourceChanged), errors.Is(re.Kind, ports.ErrUnsupportedRange):
			return errorCodeHTTPProtocol
		case errors.Is(re.Kind, ports.ErrTransientRemote):
			if re.HTTPStatus == 408 {
				return errorCodeTimeout
			}
			return errorCodeNetworkProblem
		case errors.Is(re.Kind, ports.ErrFatalRemote):
			if re.HTTPStatus == 404 || re.HTTPStatus <= 0 {
				return errorCodeNotFound
			}
			return errorCodeHTTPProtocol
		default:
			if code := errorCodeForNonRemote(re.Kind); code != fsm.ErrorCodeUnknown {
				return code
			}
		}
	}
	if code := errorCodeForHTTPStatus(re.HTTPStatus); code > 0 {
		return code
	}
	if re.Cause != nil {
		return errorCodeFor(re.Cause)
	}
	return fsm.ErrorCodeUnknown
}

func errorCodeForNonRemote(err error) int {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errorCodeTimeout
	case errors.Is(err, ports.ErrInsufficientSpace):
		return errorCodeInsufficientDisk
	case errors.Is(err, ports.ErrLinkExpired):
		return errorCodeHTTPAuth
	case errors.Is(err, ports.ErrFatalRemote):
		return errorCodeNotFound
	case errors.Is(err, ports.ErrTransientRemote),
		errors.Is(err, ports.ErrFetcherClosed):
		return errorCodeNetworkProblem
	case errors.Is(err, ports.ErrSourceChanged), errors.Is(err, ports.ErrUnsupportedRange):
		return errorCodeHTTPProtocol
	case errors.Is(err, ports.ErrPathEscape),
		errors.Is(err, ports.ErrReadOnly),
		errors.Is(err, ports.ErrAlreadyExists),
		errors.Is(err, ports.ErrSinkClosed),
		errors.Is(err, ErrFlushIncomplete):
		return errorCodeDiskIO
	case errors.Is(err, ports.ErrInvalidArgument),
		errors.Is(err, ports.ErrFlavorMismatch),
		errors.Is(err, ErrInvalidConfig),
		errors.Is(err, ErrUnsupportedURI),
		isPathAlgError(err):
		return errorCodeInvalidOption
	default:
		return fsm.ErrorCodeUnknown
	}
}

func errorCodeForHTTPStatus(status int) int {
	switch {
	case status == 404:
		return errorCodeNotFound
	case status == 401 || status == 403 || status == 410:
		return errorCodeHTTPAuth
	case status == 408:
		return errorCodeTimeout
	case status == 412 || status == 416:
		return errorCodeHTTPProtocol
	case status == 429 || (status >= 500 && status <= 599):
		return errorCodeNetworkProblem
	case status >= 100 && status <= 599:
		return errorCodeHTTPProtocol
	default:
		return 0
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
