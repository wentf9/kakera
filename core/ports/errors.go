package ports

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
)

var _ error = (*RemoteError)(nil)

var (
	ErrNotFound          = errors.New("ports: not found")
	ErrAlreadyExists     = errors.New("ports: already exists")
	ErrDuplicateTask     = errors.New("ports: duplicate task")
	ErrCategoryExists    = errors.New("ports: category already exists")
	ErrHandleExpired     = errors.New("ports: root handle expired")
	ErrFlavorMismatch    = errors.New("ports: path flavor mismatch")
	ErrPathEscape        = errors.New("ports: path escapes root")
	ErrInsufficientSpace = errors.New("ports: insufficient disk space")
	ErrUnsupportedRange  = errors.New("ports: unsupported byte range")
	ErrSourceChanged     = errors.New("ports: remote source changed")
	ErrLinkExpired       = errors.New("ports: remote link expired")
	ErrFatalRemote       = errors.New("ports: fatal remote error")
	ErrTransientRemote   = errors.New("ports: transient remote error")
	ErrSinkClosed        = errors.New("ports: disk sink closed")
	ErrFetcherClosed     = errors.New("ports: range fetcher closed")
	ErrInvalidArgument   = errors.New("ports: invalid argument")
	ErrReadOnly          = errors.New("ports: read-only")
	ErrCrossVolume       = errors.New("ports: cross-volume rename")
	ErrChecksumMismatch  = errors.New("ports: checksum mismatch")
)

func ClassifyHTTPStatus(status int) error {
	switch {
	case status == 408 || status == 429 || (status >= 500 && status <= 599):
		return ErrTransientRemote
	case status == 401 || status == 403 || status == 410:
		return ErrLinkExpired
	case status == 412:
		return ErrSourceChanged
	case status == 416:
		return ErrUnsupportedRange
	case status >= 400 && status <= 499:
		return ErrFatalRemote
	default:
		return nil
	}
}

type RemoteError struct {
	Kind       error
	HTTPStatus int
	RetryAfter time.Duration
	Message    string
	Cause      error
}

func (e *RemoteError) Category() error {
	if e == nil {
		return nil
	}
	if e.Kind != nil {
		return e.Kind
	}
	return ClassifyHTTPStatus(e.HTTPStatus)
}

func (e *RemoteError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *RemoteError) Is(target error) bool {
	if e == nil || target == nil {
		return false
	}
	if e.Kind != nil {
		return errors.Is(e.Kind, target)
	}
	switch {
	case e.HTTPStatus == 408 || e.HTTPStatus == 429 || (e.HTTPStatus >= 500 && e.HTTPStatus <= 599):
		return errors.Is(ErrTransientRemote, target)
	case e.HTTPStatus == 401 || e.HTTPStatus == 403 || e.HTTPStatus == 410:
		return errors.Is(ErrLinkExpired, target)
	case e.HTTPStatus == 412:
		return errors.Is(ErrSourceChanged, target)
	case e.HTTPStatus == 416:
		return errors.Is(ErrUnsupportedRange, target)
	case e.HTTPStatus >= 400 && e.HTTPStatus <= 499:
		return errors.Is(ErrFatalRemote, target)
	default:
		return false
	}
}

func (e *RemoteError) Error() string {
	if e == nil {
		return "ports: remote error"
	}
	base := "ports: remote error"
	if cat := e.Category(); cat != nil {
		base = redact.Error(cat)
	}
	var b strings.Builder
	b.WriteString(base)
	writeRemoteErrorMeta(&b, e.HTTPStatus, e.RetryAfter)
	if msg := redact.Text(e.Message); msg != "" {
		b.WriteString(": ")
		b.WriteString(msg)
	}
	if causeMsg := redact.Error(e.Cause); causeMsg != "" && causeMsg != base {
		b.WriteString(": ")
		b.WriteString(causeMsg)
	}
	return b.String()
}

func writeRemoteErrorMeta(b *strings.Builder, status int, retryAfter time.Duration) {
	if status <= 0 && retryAfter <= 0 {
		return
	}
	b.WriteString(" (")
	wrote := false
	if status > 0 {
		fmt.Fprintf(b, "http %d", status)
		wrote = true
	}
	if retryAfter > 0 {
		if wrote {
			b.WriteString(", ")
		}
		b.WriteString("retry-after ")
		b.WriteString(retryAfter.String())
	}
	b.WriteByte(')')
}
