package http

import (
	"context"
	"fmt"
	"io"
	nethttp "net/http"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func (f *Fetcher) FetchTorrentMeta(
	ctx context.Context,
	rawURL string,
	cookie string,
	maxBytes int64,
	timeout time.Duration,
) ([]byte, error) {
	if err := f.checkUsable(); err != nil {
		return nil, err
	}
	if ctx == nil {
		return nil, fmt.Errorf("%w: ctx is required", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateTorrentMetaURL(rawURL); err != nil {
		return nil, err
	}
	if hasASCIIControlChar(cookie) {
		return nil, fmt.Errorf("%w: cookie contains control characters", ports.ErrInvalidArgument)
	}

	effectiveMax := normalizeTorrentMetaMaxBytes(maxBytes)
	effectiveTimeout := timeout
	if effectiveTimeout <= 0 {
		effectiveTimeout = f.cfg.DefaultRequestTimeout
	}

	client := f.SubscriptionHTTPClient(effectiveTimeout)
	if client == nil {
		if err := f.checkUsable(); err != nil {
			return nil, err
		}
		return nil, ErrInvalidFetcher
	}

	req, err := nethttp.NewRequestWithContext(ctx, nethttp.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: build GET request for %s", ports.ErrInvalidArgument, redact.URL(rawURL))
	}
	if f.cfg.DefaultUserAgent != "" {
		req.Header.Set("User-Agent", f.cfg.DefaultUserAgent)
	}
	if trimmedCookie := strings.TrimSpace(cookie); trimmedCookie != "" {
		req.Header.Set("Cookie", trimmedCookie)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, classifyTransportError(ctx, nethttp.MethodGet, rawURL, err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < nethttp.StatusOK || resp.StatusCode >= nethttp.StatusMultipleChoices {
		if resp.ContentLength >= 0 && resp.ContentLength <= maxDrainProbeBodyBytes {
			_, _ = io.CopyN(io.Discard, resp.Body, resp.ContentLength)
		}
		return nil, classifyHTTPResponseError(resp, time.Now())
	}

	finalURL := rawURL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	if resp.ContentLength > effectiveMax {
		return nil, torrentMetaTooLargeError(resp.StatusCode, finalURL, effectiveMax)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, effectiveMax+1))
	if err != nil {
		return nil, classifyTransportError(ctx, nethttp.MethodGet, finalURL, err)
	}
	if int64(len(data)) > effectiveMax {
		return nil, torrentMetaTooLargeError(resp.StatusCode, finalURL, effectiveMax)
	}
	return data, nil
}

func validateTorrentMetaURL(rawURL string) error {
	if rawURL == "" || strings.TrimSpace(rawURL) != rawURL || hasASCIIControlChar(rawURL) {
		return fmt.Errorf("%w: invalid torrent URL", ports.ErrInvalidArgument)
	}
	return validateHTTPURI(rawURL)
}

func normalizeTorrentMetaMaxBytes(maxBytes int64) int64 {
	if maxBytes <= 0 || maxBytes > task.MaxTorrentMetaBytes {
		return task.MaxTorrentMetaBytes
	}
	return maxBytes
}

func torrentMetaTooLargeError(status int, finalURL string, limit int64) error {
	return &ports.RemoteError{
		Kind:       ports.ErrFatalRemote,
		HTTPStatus: status,
		Message:    redact.Text(fmt.Sprintf("GET %s: torrent metadata exceeds %d-byte limit", redact.URL(finalURL), limit)),
	}
}

func hasASCIIControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
