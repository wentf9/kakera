package qbittorrent

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

// MapEngineError maps all 21 exported engine.Err* sentinels and local/context errors to HTTP status and redacted text.
func MapEngineError(err error) (int, string) {
	if err == nil {
		return 0, ""
	}
	if errors.Is(err, ErrUnauthorized) {
		return http.StatusUnauthorized, "unauthorized"
	}
	if errors.Is(err, ErrForbidden) {
		return http.StatusForbidden, "Forbidden"
	}
	for _, m := range [...]struct {
		target error
		status int
		label  string
	}{
		{engine.ErrEngineClosed, http.StatusServiceUnavailable, "engine closed"},
		{engine.ErrInvalidChecksum, http.StatusBadRequest, "invalid checksum"},
		{engine.ErrInvalidTaskID, http.StatusBadRequest, "invalid task id"},
		{engine.ErrNotInterruptible, http.StatusConflict, "operation not interruptible"},
		{engine.ErrInsufficientSpace, http.StatusInsufficientStorage, "insufficient disk space"},
		{engine.ErrPermissionDenied, http.StatusForbidden, "permission denied"},
		{engine.ErrChecksumMismatch, http.StatusUnprocessableEntity, "checksum mismatch"},
		{engine.ErrFileConflict, http.StatusConflict, "destination file conflict"},
		{engine.ErrSourceChanged, http.StatusPreconditionFailed, "remote source changed"},
		{engine.ErrLinkExpired, http.StatusGone, "remote link expired"},
		{engine.ErrRemoteFatal, http.StatusBadGateway, "fatal remote error"},
		{engine.ErrRemoteTransient, http.StatusServiceUnavailable, "transient remote error"},
		{engine.ErrUnsupportedProtocol, http.StatusUnprocessableEntity, "unsupported protocol"},
		{engine.ErrInvalidURI, http.StatusBadRequest, "invalid uri"},
		{engine.ErrInvalidPath, http.StatusBadRequest, "invalid path"},
		{engine.ErrDuplicateTask, http.StatusConflict, "duplicate task"},
		{engine.ErrCategoryExists, http.StatusConflict, "category already exists"},
		{engine.ErrNotFound, http.StatusNotFound, "not found"},
		{engine.ErrIllegalState, http.StatusConflict, "illegal state"},
		{engine.ErrInvalidConfig, http.StatusBadRequest, "invalid config"},
		{engine.ErrInvalidOption, http.StatusBadRequest, "invalid option"},
		{compat.ErrConfigBridgeClosed, http.StatusServiceUnavailable, "config bridge closed"},
		{compat.ErrConfigForbidden, http.StatusForbidden, "forbidden"},
		{compat.ErrConfigReadOnly, http.StatusForbidden, "config field is read-only"},
		{compat.ErrConfigLocked, http.StatusConflict, "config locked"},
		{compat.ErrConfigInvalid, http.StatusBadRequest, "invalid config"},
		{compat.ErrConfigInvalidPath, http.StatusBadRequest, "invalid path"},
		{ErrBadRequest, http.StatusBadRequest, "bad request"},
		{ErrHandlerClosed, http.StatusServiceUnavailable, "service unavailable"},
		{ErrHandlerInvalid, http.StatusServiceUnavailable, "service unavailable"},
		{context.DeadlineExceeded, http.StatusGatewayTimeout, "request timed out"},
		{context.Canceled, http.StatusRequestTimeout, "request canceled"},
	} {
		if errors.Is(err, m.target) {
			return m.status, formatRedactedErr(m.label, err)
		}
	}
	return http.StatusInternalServerError, formatRedactedErr("internal error", err)
}

func formatRedactedErr(label string, err error) string {
	if detail := strings.TrimSpace(redact.Text(err.Error())); detail != "" {
		return label + ": " + detail
	}
	return label
}
