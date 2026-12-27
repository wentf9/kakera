package http

import (
	"context"
	"errors"
	"fmt"
	"math"
	nethttp "net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

const maxRetryAfterSeconds = math.MaxInt64 / int64(time.Second)

func parseRetryAfter(raw string, now time.Time) time.Duration {
	v := strings.TrimSpace(raw)
	if v == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(v, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs >= maxRetryAfterSeconds {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(secs) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && secs > 0 {
		return time.Duration(math.MaxInt64)
	}
	if ts, err := nethttp.ParseTime(v); err == nil {
		d := ts.Sub(now)
		if d <= 0 {
			return 0
		}
		return d
	}
	return 0
}

func classifyHTTPResponseError(resp *nethttp.Response, now time.Time) error {
	status := resp.StatusCode
	kind := ports.ClassifyHTTPStatus(status)
	if kind == nil {
		kind = ports.ErrFatalRemote
	}
	var retryAfter time.Duration
	if status == nethttp.StatusTooManyRequests || status == nethttp.StatusServiceUnavailable {
		retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), now)
	}
	msg := nethttp.StatusText(status)
	if msg == "" {
		msg = fmt.Sprintf("unexpected HTTP status %d", status)
	}
	if resp.Request != nil && resp.Request.URL != nil {
		msg = fmt.Sprintf("%s %s: %s", resp.Request.Method, redact.URL(resp.Request.URL.String()), msg)
	}
	return &ports.RemoteError{
		Kind:       kind,
		HTTPStatus: status,
		RetryAfter: retryAfter,
		Message:    redact.Text(msg),
	}
}

func classifyTransportError(callerCtx context.Context, op, rawURI string, err error) error {
	if callerCtx != nil && callerCtx.Err() != nil {
		return callerCtx.Err()
	}
	if err == nil {
		return nil
	}
	var remoteErr *ports.RemoteError
	if errors.As(err, &remoteErr) {
		return remoteErr
	}
	if errors.Is(err, ErrFetcherClosed) || errors.Is(err, ErrInvalidFetcher) ||
		errors.Is(err, ErrInvalidProxy) || errors.Is(err, ErrSOCKS5Unsupported) ||
		errors.Is(err, ports.ErrFetcherClosed) || errors.Is(err, ports.ErrInvalidArgument) {
		return sanitizeConfigOrArgError(err)
	}
	return &ports.RemoteError{
		Kind:    ports.ErrTransientRemote,
		Message: redact.Text(fmt.Sprintf("%s %s", op, redact.URL(rawURI))),
		Cause:   sanitizeTransportError(err),
	}
}

type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

func sanitizeConfigOrArgError(err error) error {
	msg := redact.Error(err)
	if msg == err.Error() {
		return err
	}
	return &redactedError{msg: msg, cause: unwrapKnownSentinel(err)}
}

func unwrapKnownSentinel(err error) error {
	switch {
	case errors.Is(err, ErrSOCKS5Unsupported):
		return fmt.Errorf("%w: %w", ErrSOCKS5Unsupported, ports.ErrInvalidArgument)
	case errors.Is(err, ErrInvalidProxy):
		return fmt.Errorf("%w: %w", ErrInvalidProxy, ports.ErrInvalidArgument)
	case errors.Is(err, ErrFetcherClosed):
		return ErrFetcherClosed
	case errors.Is(err, ErrInvalidFetcher):
		return ErrInvalidFetcher
	case errors.Is(err, ports.ErrFetcherClosed):
		return ports.ErrFetcherClosed
	case errors.Is(err, ports.ErrInvalidArgument):
		return ports.ErrInvalidArgument
	default:
		return nil
	}
}

func sanitizeTransportError(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		inner := urlErr.Err
		innerMsg := redact.Error(inner)
		if inner != nil && innerMsg != inner.Error() {
			inner = errors.New(innerMsg)
		}
		return &url.Error{
			Op:  urlErr.Op,
			URL: redact.URL(urlErr.URL),
			Err: inner,
		}
	}
	redacted := redact.Error(err)
	if redacted != err.Error() {
		return errors.New(redacted)
	}
	return err
}
