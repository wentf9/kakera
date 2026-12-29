package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
)

const (
	CodeUnauthorized         = "unauthorized"
	CodeForbidden            = "forbidden"
	CodeConfigLocked         = "config_locked"
	CodeEngineClosed         = "engine_closed"
	CodeServiceUnavailable   = "service_unavailable"
	CodeInvalidChecksum      = "invalid_checksum"
	CodeInvalidTaskID        = "invalid_task_id"
	CodeNotInterruptible     = "not_interruptible"
	CodeInsufficientSpace    = "insufficient_space"
	CodePermissionDenied     = "permission_denied"
	CodeChecksumMismatch     = "checksum_mismatch"
	CodeFileConflict         = "file_conflict"
	CodeSourceChanged        = "source_changed"
	CodeLinkExpired          = "link_expired"
	CodeRemoteFatal          = "remote_fatal"
	CodeRemoteTransient      = "remote_transient"
	CodeUnsupportedProtocol  = "unsupported_protocol"
	CodeInvalidURI           = "invalid_uri"
	CodeInvalidPath          = "invalid_path"
	CodeDuplicateTask        = "duplicate_task"
	CodeCategoryExists       = "category_exists"
	CodeConflict             = "conflict"
	CodeNotFound             = "not_found"
	CodeIllegalState         = "illegal_state"
	CodeInvalidConfig        = "invalid_config"
	CodeInvalidOption        = "invalid_option"
	CodeBadRequest           = "bad_request"
	CodeUnsupportedMediaType = "unsupported_media_type"
	CodeNotConfigured        = "not_configured"
	CodeRequestTimeout       = "request_timeout"
	CodeRequestCanceled      = "request_canceled"
	CodeInternalError        = "internal_error"
)

var (
	ErrConflict             = errors.New("api: conflict")
	ErrNotFound             = errors.New("api: not found")
	ErrUnsupportedMediaType = errors.New("api: unsupported media type")
)

type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func MapEngineError(err error) (httpStatus int, code string, message string) {
	if err == nil {
		return 0, "", ""
	}
	if errors.Is(err, ErrUnauthorized) {
		return http.StatusUnauthorized, CodeUnauthorized, CodeUnauthorized
	}
	if errors.Is(err, engine.ErrEngineClosed) {
		return http.StatusServiceUnavailable, CodeEngineClosed, formatRedactedErr("engine closed", err)
	}
	if status, c, msg, ok := mapSpecificEngineSentinel(err); ok {
		return status, c, msg
	}
	if status, c, msg, ok := mapRemoteEngineSentinel(err); ok {
		return status, c, msg
	}
	if status, c, msg, ok := mapTaskAndOptionEngineSentinel(err); ok {
		return status, c, msg
	}
	if status, c, msg, ok := mapLocalAndContextError(err); ok {
		return status, c, msg
	}
	return http.StatusInternalServerError, CodeInternalError, formatRedactedErr("internal error", err)
}

func mapSpecificEngineSentinel(err error) (int, string, string, bool) {
	switch {
	case errors.Is(err, engine.ErrInvalidChecksum):
		return http.StatusBadRequest, CodeInvalidChecksum, formatRedactedErr("invalid checksum", err), true
	case errors.Is(err, engine.ErrInvalidTaskID):
		return http.StatusBadRequest, CodeInvalidTaskID, formatRedactedErr("invalid task id", err), true
	case errors.Is(err, engine.ErrNotInterruptible):
		return http.StatusConflict, CodeNotInterruptible, formatRedactedErr("operation not interruptible", err), true
	case errors.Is(err, engine.ErrInsufficientSpace):
		return http.StatusInsufficientStorage, CodeInsufficientSpace, formatRedactedErr("insufficient disk space", err), true
	case errors.Is(err, engine.ErrPermissionDenied):
		return http.StatusForbidden, CodePermissionDenied, formatRedactedErr("permission denied", err), true
	case errors.Is(err, engine.ErrChecksumMismatch):
		return http.StatusUnprocessableEntity, CodeChecksumMismatch, formatRedactedErr("checksum mismatch", err), true
	case errors.Is(err, engine.ErrFileConflict):
		return http.StatusConflict, CodeFileConflict, formatRedactedErr("destination file conflict", err), true
	default:
		return 0, "", "", false
	}
}

func mapRemoteEngineSentinel(err error) (int, string, string, bool) {
	switch {
	case errors.Is(err, engine.ErrSourceChanged):
		return http.StatusPreconditionFailed, CodeSourceChanged, formatRedactedErr("remote source changed", err), true
	case errors.Is(err, engine.ErrLinkExpired):
		return http.StatusGone, CodeLinkExpired, formatRedactedErr("remote link expired", err), true
	case errors.Is(err, engine.ErrRemoteFatal):
		return http.StatusBadGateway, CodeRemoteFatal, formatRedactedErr("fatal remote error", err), true
	case errors.Is(err, engine.ErrRemoteTransient):
		return http.StatusServiceUnavailable, CodeRemoteTransient, formatRedactedErr("transient remote error", err), true
	default:
		return 0, "", "", false
	}
}

func mapTaskAndOptionEngineSentinel(err error) (int, string, string, bool) {
	switch {
	case errors.Is(err, engine.ErrUnsupportedProtocol):
		return http.StatusUnprocessableEntity, CodeUnsupportedProtocol, formatRedactedErr("unsupported protocol", err), true
	case errors.Is(err, engine.ErrInvalidURI):
		return http.StatusBadRequest, CodeInvalidURI, formatRedactedErr("invalid uri", err), true
	case errors.Is(err, engine.ErrInvalidPath):
		return http.StatusBadRequest, CodeInvalidPath, formatRedactedErr("invalid path", err), true
	case errors.Is(err, engine.ErrDuplicateTask):
		return http.StatusConflict, CodeDuplicateTask, formatRedactedErr("duplicate task", err), true
	case errors.Is(err, engine.ErrCategoryExists):
		return http.StatusConflict, CodeCategoryExists, formatRedactedErr("category already exists", err), true
	case errors.Is(err, engine.ErrNotFound):
		return http.StatusNotFound, CodeNotFound, formatRedactedErr("not found", err), true
	case errors.Is(err, engine.ErrIllegalState):
		return http.StatusConflict, CodeIllegalState, formatRedactedErr("illegal state", err), true
	case errors.Is(err, engine.ErrInvalidConfig):
		return http.StatusBadRequest, CodeInvalidConfig, formatRedactedErr("invalid config", err), true
	case errors.Is(err, engine.ErrInvalidOption):
		return http.StatusBadRequest, CodeInvalidOption, formatRedactedErr("invalid option", err), true
	default:
		return 0, "", "", false
	}
}

func mapLocalAndContextError(err error) (int, string, string, bool) {
	switch {
	case errors.Is(err, ErrBadRequest):
		return http.StatusBadRequest, CodeBadRequest, formatRedactedErr("bad request", err), true
	case errors.Is(err, ErrUnsupportedMediaType):
		return http.StatusUnsupportedMediaType, CodeUnsupportedMediaType, formatRedactedErr("unsupported media type", err), true
	case errors.Is(err, ErrForbidden):
		return http.StatusForbidden, CodeForbidden, formatRedactedErr("forbidden", err), true
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound, CodeNotFound, formatRedactedErr("not found", err), true
	case errors.Is(err, ErrConflict):
		return http.StatusConflict, CodeConflict, formatRedactedErr("conflict", err), true
	case errors.Is(err, ErrConfigLocked):
		return http.StatusConflict, CodeConfigLocked, formatRedactedErr("config locked", err), true
	case errors.Is(err, ErrNotConfigured):
		return http.StatusNotImplemented, CodeNotConfigured, formatRedactedErr("not configured", err), true
	case errors.Is(err, ErrHandlerClosed), errors.Is(err, ErrHandlerInvalid):
		return http.StatusServiceUnavailable, CodeServiceUnavailable, formatRedactedErr("service unavailable", err), true
	case errors.Is(err, context.DeadlineExceeded):
		return http.StatusGatewayTimeout, CodeRequestTimeout, formatRedactedErr("request timed out", err), true
	case errors.Is(err, context.Canceled):
		return http.StatusRequestTimeout, CodeRequestCanceled, formatRedactedErr("request canceled", err), true
	default:
		return 0, "", "", false
	}
}

func formatRedactedErr(label string, err error) string {
	detail := strings.TrimSpace(redact.Text(err.Error()))
	if detail == "" {
		return label
	}
	return label + ": " + detail
}
