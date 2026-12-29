package transmission

import (
	"context"
	"errors"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

var (
	ErrInvalidConfig       = errors.New("transmission: invalid config")
	ErrHandlerInvalid      = errors.New("transmission: handler not initialized")
	ErrHandlerClosed       = errors.New("transmission: handler closed")
	ErrUnauthorized        = errors.New("transmission: unauthorized")
	ErrBadRequest          = errors.New("transmission: bad request")
	errMethodNotRecognized = errors.New("method name not recognized")
)

func MapEngineError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrUnauthorized) {
		return "unauthorized"
	}
	if errors.Is(err, errMethodNotRecognized) {
		return errMethodNotRecognized.Error()
	}
	// Precedence: closed > narrow specific > remote > broad task/option > local/context.
	mappings := [...]struct {
		sentinel error
		label    string
	}{
		{engine.ErrEngineClosed, "engine closed"},
		{engine.ErrInvalidChecksum, "invalid checksum"},
		{engine.ErrInvalidTaskID, "invalid task id"},
		{engine.ErrNotInterruptible, "operation not interruptible"},
		{engine.ErrInsufficientSpace, "insufficient disk space"},
		{engine.ErrPermissionDenied, "permission denied"},
		{engine.ErrChecksumMismatch, "checksum mismatch"},
		{engine.ErrFileConflict, "destination file conflict"},
		{engine.ErrSourceChanged, "remote source changed"},
		{engine.ErrLinkExpired, "remote link expired"},
		{engine.ErrRemoteFatal, "fatal remote error"},
		{engine.ErrRemoteTransient, "transient remote error"},
		{engine.ErrUnsupportedProtocol, "unsupported protocol"},
		{engine.ErrInvalidURI, "invalid uri"},
		{engine.ErrInvalidPath, "invalid path"},
		{engine.ErrDuplicateTask, "duplicate task"},
		{engine.ErrCategoryExists, "category already exists"},
		{engine.ErrNotFound, "not found"},
		{engine.ErrIllegalState, "illegal state"},
		{engine.ErrInvalidConfig, "invalid config"},
		{engine.ErrInvalidOption, "invalid option"},
		{compat.ErrConfigBridgeClosed, "config bridge closed"},
		{compat.ErrConfigForbidden, "forbidden"},
		{compat.ErrConfigLocked, "config locked"},
		{compat.ErrConfigReadOnly, "config field is read-only"},
		{compat.ErrConfigInvalid, "invalid config"},
		{compat.ErrConfigInvalidPath, "invalid path"},
		{ErrBadRequest, "bad request"},
		{ErrInvalidConfig, "invalid config"},
		{ErrHandlerClosed, "handler closed"},
		{ErrHandlerInvalid, "handler not initialized"},
		{context.DeadlineExceeded, "request timed out"},
		{context.Canceled, "request canceled"},
	}
	for _, m := range mappings {
		if errors.Is(err, m.sentinel) {
			return formatRedactedErr(m.label, err)
		}
	}
	return formatRedactedErr("internal error", err)
}

func formatRedactedErr(label string, err error) string {
	if detail := strings.TrimSpace(redact.Text(err.Error())); detail != "" {
		return label + ": " + detail
	}
	return label
}
