package aria2rpc

import (
	"context"
	"errors"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

var (
	ErrInvalidConfig  = errors.New("aria2rpc: invalid config")
	ErrHandlerInvalid = errors.New("aria2rpc: handler not initialized")
	ErrHandlerClosed  = errors.New("aria2rpc: handler closed")
	ErrUnauthorized   = errors.New("aria2rpc: unauthorized")
)

const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

const (
	CodeAria2Unknown           = 1
	CodeAria2Unauthorized      = 1
	CodeAria2Timeout           = 2
	CodeAria2NotFound          = 3
	CodeAria2NetworkProblem    = 6
	CodeAria2EngineClosed      = 7
	CodeAria2SourceChanged     = 8
	CodeAria2InsufficientSpace = 9
	CodeAria2DuplicateTask     = 11
	CodeAria2FileConflict      = 13
	CodeAria2NotInterruptible  = 14
	CodeAria2InvalidPath       = 16
	CodeAria2FileIO            = 17
	CodeAria2RemoteFatal       = 22
	CodeAria2LinkExpired       = 24
	CodeAria2InvalidURI        = 27
	CodeAria2InvalidOption     = 28
	CodeAria2IllegalState      = 31
	CodeAria2ChecksumMismatch  = 32
)

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func aria2CodeForErrorKind(k task.ErrorKind) int {
	switch k {
	case task.ErrorNone:
		return 0
	case task.ErrorUnknown:
		return CodeAria2Unknown
	case task.ErrorTimeout:
		return CodeAria2Timeout
	case task.ErrorNotFound:
		return CodeAria2NotFound
	case task.ErrorNetwork:
		return CodeAria2NetworkProblem
	case task.ErrorSourceChanged:
		return CodeAria2SourceChanged
	case task.ErrorInsufficientSpace:
		return CodeAria2InsufficientSpace
	case task.ErrorFileConflict:
		return CodeAria2FileConflict
	case task.ErrorDiskIO:
		return CodeAria2InvalidPath
	case task.ErrorRemoteFatal:
		return CodeAria2RemoteFatal
	case task.ErrorAuthFailed:
		return CodeAria2LinkExpired
	case task.ErrorProtocol:
		return CodeAria2InvalidURI
	case task.ErrorInvalidInput:
		return CodeAria2InvalidOption
	case task.ErrorChecksumMismatch:
		return CodeAria2ChecksumMismatch
	case task.ErrorCanceled:
		return CodeAria2Unknown
	default:
		return CodeAria2Unknown
	}
}

func MapEngineError(err error) (code int, message string) {
	if err == nil {
		return 0, ""
	}
	if errors.Is(err, ErrUnauthorized) {
		return CodeAria2Unauthorized, "Unauthorized"
	}
	if errors.Is(err, engine.ErrEngineClosed) {
		return CodeAria2EngineClosed, formatRedactedErr("engine closed", err)
	}
	if c, msg, ok := mapSpecificEngineSentinel(err); ok {
		return c, msg
	}
	if c, msg, ok := mapRemoteEngineSentinel(err); ok {
		return c, msg
	}
	if c, msg, ok := mapTaskAndOptionEngineSentinel(err); ok {
		return c, msg
	}
	if c, msg, ok := mapCompatConfigSentinel(err); ok {
		return c, msg
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return CodeAria2Timeout, formatRedactedErr("request timed out", err)
	}
	if errors.Is(err, context.Canceled) {
		return CodeAria2Unknown, formatRedactedErr("request canceled", err)
	}
	return CodeAria2Unknown, formatRedactedErr("unknown error", err)
}

func mapSpecificEngineSentinel(err error) (int, string, bool) {
	switch {
	case errors.Is(err, engine.ErrInvalidChecksum):
		return CodeAria2InvalidOption, formatRedactedErr("invalid checksum", err), true
	case errors.Is(err, engine.ErrInvalidTaskID):
		return CodeAria2InvalidOption, formatRedactedErr("invalid task id", err), true
	case errors.Is(err, engine.ErrNotInterruptible):
		return CodeAria2NotInterruptible, formatRedactedErr("operation not interruptible", err), true
	case errors.Is(err, engine.ErrInsufficientSpace):
		return CodeAria2InsufficientSpace, formatRedactedErr("insufficient disk space", err), true
	case errors.Is(err, engine.ErrPermissionDenied):
		return CodeAria2FileIO, formatRedactedErr("permission denied", err), true
	case errors.Is(err, engine.ErrChecksumMismatch):
		return CodeAria2ChecksumMismatch, formatRedactedErr("checksum mismatch", err), true
	case errors.Is(err, engine.ErrFileConflict):
		return CodeAria2FileConflict, formatRedactedErr("destination file conflict", err), true
	default:
		return 0, "", false
	}
}

func mapRemoteEngineSentinel(err error) (int, string, bool) {
	switch {
	case errors.Is(err, engine.ErrSourceChanged):
		return CodeAria2SourceChanged, formatRedactedErr("remote source changed", err), true
	case errors.Is(err, engine.ErrLinkExpired):
		return CodeAria2LinkExpired, formatRedactedErr("remote link expired", err), true
	case errors.Is(err, engine.ErrRemoteFatal):
		return CodeAria2RemoteFatal, formatRedactedErr("fatal remote error", err), true
	case errors.Is(err, engine.ErrRemoteTransient):
		return CodeAria2NetworkProblem, formatRedactedErr("transient remote error", err), true
	default:
		return 0, "", false
	}
}

func mapTaskAndOptionEngineSentinel(err error) (int, string, bool) {
	switch {
	case errors.Is(err, engine.ErrUnsupportedProtocol):
		return CodeAria2InvalidURI, formatRedactedErr("unsupported protocol", err), true
	case errors.Is(err, engine.ErrInvalidURI):
		return CodeAria2InvalidURI, formatRedactedErr("invalid uri", err), true
	case errors.Is(err, engine.ErrInvalidPath):
		return CodeAria2InvalidPath, formatRedactedErr("invalid path", err), true
	case errors.Is(err, engine.ErrDuplicateTask):
		return CodeAria2DuplicateTask, formatRedactedErr("duplicate task", err), true
	case errors.Is(err, engine.ErrCategoryExists):
		return CodeAria2IllegalState, formatRedactedErr("category already exists", err), true
	case errors.Is(err, engine.ErrNotFound):
		return CodeAria2NotFound, formatRedactedErr("not found", err), true
	case errors.Is(err, engine.ErrIllegalState):
		return CodeAria2IllegalState, formatRedactedErr("illegal state", err), true
	case errors.Is(err, engine.ErrInvalidConfig):
		return CodeAria2InvalidOption, formatRedactedErr("invalid config", err), true
	case errors.Is(err, engine.ErrInvalidOption):
		return CodeAria2InvalidOption, formatRedactedErr("invalid option", err), true
	default:
		return 0, "", false
	}
}

func mapCompatConfigSentinel(err error) (int, string, bool) {
	switch {
	case errors.Is(err, compat.ErrConfigBridgeClosed):
		return CodeAria2EngineClosed, formatRedactedErr("config bridge closed", err), true
	case errors.Is(err, compat.ErrConfigForbidden):
		return CodeAria2Unauthorized, formatRedactedErr("forbidden", err), true
	case errors.Is(err, compat.ErrConfigLocked):
		return CodeAria2IllegalState, formatRedactedErr("config locked", err), true
	case errors.Is(err, compat.ErrConfigReadOnly):
		return CodeAria2InvalidOption, formatRedactedErr("config field is read-only", err), true
	case errors.Is(err, compat.ErrConfigInvalid):
		return CodeAria2InvalidOption, formatRedactedErr("invalid config", err), true
	case errors.Is(err, compat.ErrConfigInvalidPath):
		return CodeAria2InvalidPath, formatRedactedErr("invalid path", err), true
	default:
		return 0, "", false
	}
}

func formatRedactedErr(label string, err error) string {
	detail := strings.TrimSpace(redact.Text(err.Error()))
	if detail == "" {
		return label
	}
	return label + ": " + detail
}

func engineRPCErr(err error) *rpcError {
	code, msg := MapEngineError(err)
	return &rpcError{Code: code, Message: msg}
}

func newRPCErr(code int, msg string) *rpcError {
	return &rpcError{Code: code, Message: redact.Text(msg)}
}
