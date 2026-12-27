package extproto

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	maxExtProtoRedirects     = 10
	defaultHTTPMaxIdleConns  = 64
	defaultHTTPMaxIdlePerDst = 32
)

type httpIfRangeKind uint8

const (
	httpIfRangeNone httpIfRangeKind = iota
	httpIfRangeETag
	httpIfRangeLastModified
)

type httpSliceExpect struct {
	Op          string
	TargetURL   string
	ReqStart    int64
	ReqEnd      int64
	SentRange   bool
	SentIfRange httpIfRangeKind
	Clock       ports.Clock
}

func newDefaultHTTPClient(baseTLS *tls.Config, skipVerify bool) *http.Client {
	var tlsCfg *tls.Config
	if baseTLS != nil {
		tlsCfg = baseTLS.Clone()
	} else {
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if skipVerify {
		tlsCfg.InsecureSkipVerify = true
	}
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSClientConfig:     tlsCfg,
		DisableCompression:  true,
		MaxIdleConns:        defaultHTTPMaxIdleConns,
		MaxIdleConnsPerHost: defaultHTTPMaxIdlePerDst,
		IdleConnTimeout:     30 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &http.Client{
		Transport:     tr,
		CheckRedirect: extProtoCheckRedirect,
	}
}

func wrapHTTPClientWithSafeRedirect(base *http.Client) *http.Client {
	if base == nil || base.CheckRedirect != nil {
		return base
	}
	cp := *base
	cp.CheckRedirect = extProtoCheckRedirect
	return &cp
}

func extProtoCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxExtProtoRedirects {
		return wrapRedactedErr(ErrProtocol, fmt.Sprintf("stopped after %d redirects", maxExtProtoRedirects), nil)
	}
	if req == nil || req.URL == nil {
		return wrapRedactedErr(ErrProtocol, "redirect missing target URL", nil)
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return wrapRedactedErr(ErrProtocol, fmt.Sprintf("unsupported redirect scheme %q", req.URL.Scheme), nil)
	}
	if redirectChainMustStripCredentials(req.URL, via) {
		req.Header.Del("Authorization")
		req.Header.Del("Proxy-Authorization")
		req.Header.Del("Cookie")
	}
	req.Header.Set("Accept-Encoding", "identity")
	return nil
}

func redirectChainMustStripCredentials(next *url.URL, via []*http.Request) bool {
	if len(via) == 0 || next == nil {
		return false
	}
	prev := via[0].URL
	for i := 1; i < len(via); i++ {
		cur := via[i].URL
		if hopChangesOriginOrDowngrades(prev, cur) {
			return true
		}
		prev = cur
	}
	return hopChangesOriginOrDowngrades(prev, next) || hopChangesOriginOrDowngrades(via[0].URL, next)
}

func hopChangesOriginOrDowngrades(from, to *url.URL) bool {
	if from == nil || to == nil {
		return true
	}
	if strings.EqualFold(from.Scheme, "https") && strings.EqualFold(to.Scheme, "http") {
		return true
	}
	fromHost, fromPort := canonicalOriginHostPort(from)
	toHost, toPort := canonicalOriginHostPort(to)
	return fromHost != toHost || fromPort != toPort
}

func canonicalOriginHostPort(u *url.URL) (host, port string) {
	host = strings.ToLower(u.Hostname())
	port = u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return host, port
}

func withBoundedTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

func drainAndCloseBody(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 4<<10))
	_ = body.Close()
}

func classifyHTTPStatusError(op, rawURL string, status int) error {
	cleanURL := redact.URL(rawURL)
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return wrapRedactedErr(ErrAuthFailed, fmt.Sprintf("%s %s returned HTTP %d", op, cleanURL, status), nil)
	case http.StatusNotFound:
		return wrapRedactedErr(ErrRemoteNotFound, fmt.Sprintf("%s %s returned HTTP 404", op, cleanURL), nil)
	case http.StatusPreconditionFailed, http.StatusRequestedRangeNotSatisfiable:
		return wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s returned HTTP %d", op, cleanURL, status), nil)
	default:
		return wrapRedactedErr(ErrProtocol, fmt.Sprintf("%s %s returned HTTP %d", op, cleanURL, status), nil)
	}
}

func classifyHTTPDoError(ctx context.Context, op, rawURL string, err error) error {
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if _, ok := errors.AsType[*redactedError](err); ok {
		return err
	}
	if isFatalTLSError(err) {
		return wrapRedactedErr(ErrProtocol, op+" "+redact.URL(rawURL), err)
	}
	return newTransientTransferErr(op+" "+redact.URL(rawURL), err, 0)
}

func isFatalTLSError(err error) bool {
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return true
	}
	return false
}

func resolveHTTPGetResponse(
	ctx context.Context,
	s *Session,
	resp *http.Response,
	meta remoteResource,
	resumeOffset int64,
	op string,
	targetURL string,
) (startOffset, expectedTotal int64, err error) {
	switch resp.StatusCode {
	case http.StatusPartialContent:
		return resolveHTTPPartialResponse(resp, meta, resumeOffset, op, targetURL)
	case http.StatusOK:
		return resolveHTTPOKResponse(ctx, s, resp, meta, resumeOffset, op, targetURL)
	default:
		return 0, 0, classifyHTTPStatusError(op, targetURL, resp.StatusCode)
	}
}

func resolveHTTPPartialResponse(
	resp *http.Response,
	meta remoteResource,
	resumeOffset int64,
	op string,
	targetURL string,
) (startOffset, expectedTotal int64, err error) {
	if resumeOffset <= 0 {
		return 0, meta.TotalLength, nil
	}
	crStart, crTotal, crErr := parseContentRange(resp.Header.Get("Content-Range"))
	if crErr != nil || crStart != resumeOffset {
		return 0, 0, wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s invalid Content-Range", op, redact.URL(targetURL)), crErr)
	}
	expected := meta.TotalLength
	if crTotal >= 0 {
		if expected >= 0 && crTotal != expected {
			return 0, 0, wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s remote size changed", op, redact.URL(targetURL)), nil)
		}
		expected = crTotal
	}
	return resumeOffset, expected, nil
}

func resolveHTTPOKResponse(
	ctx context.Context,
	s *Session,
	resp *http.Response,
	meta remoteResource,
	resumeOffset int64,
	op string,
	targetURL string,
) (startOffset, expectedTotal int64, err error) {
	expected := meta.TotalLength
	if resp.ContentLength >= 0 {
		if resumeOffset == 0 && expected >= 0 && resp.ContentLength != expected {
			return 0, 0, wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s remote size changed (%d -> %d)", op, redact.URL(targetURL), expected, resp.ContentLength), nil)
		}
		expected = resp.ContentLength
	}
	if resumeOffset > 0 {
		updated := meta
		updated.TotalLength = expected
		updated.AcceptRanges = false
		if et := strings.TrimSpace(resp.Header.Get("ETag")); et != "" {
			updated.ETag = et
		}
		if lm := strings.TrimSpace(resp.Header.Get("Last-Modified")); lm != "" {
			updated.LastModified = lm
		}
		if err := s.resetTransferToZero(ctx, updated); err != nil {
			return 0, 0, err
		}
	}
	return 0, expected, nil
}

func parseContentRange(raw string) (start, total int64, err error) {
	start, _, total, err = parseStrictContentRange(raw)
	return start, total, err
}

func parseStrictContentRange(raw string) (start, endInclusive, total int64, err error) {
	trimmed := strings.TrimSpace(raw)
	unit, rest, ok := strings.Cut(trimmed, " ")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return 0, 0, task.UnknownLength, fmt.Errorf("missing bytes prefix")
	}
	rangePart, totalPart, ok := strings.Cut(strings.TrimSpace(rest), "/")
	if !ok {
		return 0, 0, task.UnknownLength, fmt.Errorf("missing total separator")
	}
	rangePart = strings.TrimSpace(rangePart)
	totalPart = strings.TrimSpace(totalPart)
	if rangePart == "" || rangePart == "*" {
		return 0, 0, task.UnknownLength, fmt.Errorf("unsatisfied byte range")
	}
	startStr, endStr, ok := strings.Cut(rangePart, "-")
	if !ok {
		return 0, 0, task.UnknownLength, fmt.Errorf("missing range dash")
	}
	start, err = strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil || start < 0 {
		return 0, 0, task.UnknownLength, fmt.Errorf("invalid start offset")
	}
	endInclusive, err = strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	if err != nil || endInclusive < start {
		return 0, 0, task.UnknownLength, fmt.Errorf("invalid end offset")
	}
	total = task.UnknownLength
	if totalPart != "*" {
		total, err = strconv.ParseInt(totalPart, 10, 64)
		if err != nil || total < 0 || endInclusive >= total {
			return 0, 0, task.UnknownLength, fmt.Errorf("invalid total length")
		}
	}
	return start, endInclusive, total, nil
}

func parseRetryAfter(raw string, now time.Time) time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs >= int64(maxRetryBackoffCap/time.Second) {
			return maxRetryBackoffCap
		}
		return time.Duration(secs) * time.Second
	}
	if ts, err := http.ParseTime(trimmed); err == nil {
		if !ts.After(now) {
			return 0
		}
		return min(ts.Sub(now), maxRetryBackoffCap)
	}
	return 0
}

func isStrongHTTPETag(etag string) bool {
	trimmed := strings.TrimSpace(etag)
	if trimmed == "" {
		return false
	}
	return !strings.HasPrefix(trimmed, "W/") && !strings.HasPrefix(trimmed, "w/")
}

func applyHTTPRangeHeaders(
	req *http.Request,
	file *transferFileItem,
	reqStart, reqEnd int64,
	useIfMatch bool,
) (sentRange bool, sentIfRange httpIfRangeKind) {
	if req == nil || file == nil || !file.AcceptRanges || reqEnd <= reqStart {
		return false, httpIfRangeNone
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", reqStart, reqEnd-1))
	if useIfMatch {
		if et := strings.TrimSpace(file.ETag); et != "" {
			req.Header.Set("If-Match", et)
		}
		return true, httpIfRangeNone
	}
	switch {
	case isStrongHTTPETag(file.ETag):
		req.Header.Set("If-Range", strings.TrimSpace(file.ETag))
		return true, httpIfRangeETag
	case strings.TrimSpace(file.LastModified) != "":
		req.Header.Set("If-Range", strings.TrimSpace(file.LastModified))
		return true, httpIfRangeLastModified
	default:
		return true, httpIfRangeNone
	}
}

func streamHTTPBoundedSlice(
	ctx context.Context,
	resp *http.Response,
	file *transferFileItem,
	sl *rangeSlice,
	exp httpSliceExpect,
	write sliceWriteFunc,
) error {
	if resp == nil || file == nil || sl == nil || write == nil {
		return fmt.Errorf("%w: invalid HTTP slice stream arguments", ports.ErrInvalidArgument)
	}
	closeFull := true
	defer func() {
		if resp.Body == nil {
			return
		}
		if closeFull {
			drainAndCloseBody(resp.Body)
			return
		}
		_ = resp.Body.Close()
	}()

	switch resp.StatusCode {
	case http.StatusPartialContent:
		return streamHTTP206Slice(ctx, resp, file, sl, exp, write, &closeFull)
	case http.StatusOK:
		return streamHTTP200Slice(ctx, resp, file, sl, exp, write, &closeFull)
	case http.StatusRequestTimeout, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return classifyHTTPTransientStatus(resp, exp)
	default:
		return classifyHTTPStatusError(exp.Op, exp.TargetURL, resp.StatusCode)
	}
}

func classifyHTTPTransientStatus(resp *http.Response, exp httpSliceExpect) error {
	var now time.Time
	if exp.Clock != nil {
		now = exp.Clock.Now()
	}
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), now)
	return newTransientTransferErr(
		fmt.Sprintf("%s %s returned HTTP %d", exp.Op, redact.URL(exp.TargetURL), resp.StatusCode),
		nil,
		retryAfter,
	)
}

func checkHTTPValidators(resp *http.Response, file *transferFileItem, exp httpSliceExpect) error {
	if expected := strings.TrimSpace(file.ETag); expected != "" {
		if got := strings.TrimSpace(resp.Header.Get("ETag")); got != "" && got != expected {
			return wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s ETag changed", exp.Op, redact.URL(exp.TargetURL)), nil)
		}
	}
	if expected := strings.TrimSpace(file.LastModified); expected != "" {
		if got := strings.TrimSpace(resp.Header.Get("Last-Modified")); got != "" && got != expected {
			return wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s Last-Modified changed", exp.Op, redact.URL(exp.TargetURL)), nil)
		}
	}
	return nil
}

func streamHTTP206Slice(
	ctx context.Context,
	resp *http.Response,
	file *transferFileItem,
	sl *rangeSlice,
	exp httpSliceExpect,
	write sliceWriteFunc,
	closeFull *bool,
) error {
	if err := checkHTTPValidators(resp, file, exp); err != nil {
		return err
	}
	crStart, crEnd, crTotal, crErr := parseStrictContentRange(resp.Header.Get("Content-Range"))
	if crErr != nil || crStart != exp.ReqStart {
		return wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s invalid Content-Range", exp.Op, redact.URL(exp.TargetURL)), crErr)
	}
	if crTotal >= 0 && file.Length >= 0 && crTotal != file.Length {
		return wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s remote size changed (%d -> %d)", exp.Op, redact.URL(exp.TargetURL), file.Length, crTotal), nil)
	}
	if crTotal < 0 && file.Length >= 0 && crEnd >= file.Length {
		return wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s Content-Range end %d exceeds expected length %d", exp.Op, redact.URL(exp.TargetURL), crEnd, file.Length), nil)
	}
	serverBound := crEnd + 1
	return copyHTTPBodyBounded(ctx, resp.Body, sl, exp, serverBound, false, write, closeFull)
}

func streamHTTP200Slice(
	ctx context.Context,
	resp *http.Response,
	file *transferFileItem,
	sl *rangeSlice,
	exp httpSliceExpect,
	write sliceWriteFunc,
	closeFull *bool,
) error {
	if err := checkHTTPValidators(resp, file, exp); err != nil {
		return err
	}
	if exp.SentRange {
		if exp.SentIfRange == httpIfRangeETag && strings.TrimSpace(resp.Header.Get("ETag")) == "" {
			return wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s returned 200 OK to If-Range ETag without validator", exp.Op, redact.URL(exp.TargetURL)), nil)
		}
		if exp.SentIfRange == httpIfRangeLastModified && strings.TrimSpace(resp.Header.Get("Last-Modified")) == "" {
			return wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s returned 200 OK to If-Range Last-Modified without validator", exp.Op, redact.URL(exp.TargetURL)), nil)
		}
		if resp.ContentLength >= 0 && file.Length >= 0 && resp.ContentLength != file.Length {
			return wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s remote size changed (%d -> %d)", exp.Op, redact.URL(exp.TargetURL), file.Length, resp.ContentLength), nil)
		}
		*closeFull = false
		return errRangeNotSupported
	}
	if exp.ReqStart != 0 {
		*closeFull = false
		return errRangeNotSupported
	}
	if resp.ContentLength >= 0 && file.Length >= 0 && resp.ContentLength != file.Length {
		return wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("%s %s remote size changed (%d -> %d)", exp.Op, redact.URL(exp.TargetURL), file.Length, resp.ContentLength), nil)
	}
	return copyHTTPBodyBounded(ctx, resp.Body, sl, exp, file.Length, true, write, closeFull)
}

func copyHTTPBodyBounded(
	ctx context.Context,
	body io.Reader,
	sl *rangeSlice,
	exp httpSliceExpect,
	serverBound int64,
	detectOversend bool,
	write sliceWriteFunc,
	closeFull *bool,
) error {
	buf := make([]byte, defaultStreamBufBytes)
	offset := exp.ReqStart

	for {
		if err := ctx.Err(); err != nil {
			*closeFull = false
			return err
		}
		readSlice, done, boundErr := prepareBoundedReadBuf(buf, offset, sl.end.Load(), serverBound, exp, detectOversend, closeFull)
		if boundErr != nil || done {
			return boundErr
		}
		n, readErr := body.Read(readSlice)
		if n > 0 {
			nextOff, stoppedEarly, wErr := writeBoundedChunk(offset, buf[:n], sl, detectOversend, write)
			if wErr != nil {
				*closeFull = false
				return wErr
			}
			offset = nextOff
			if stoppedEarly {
				if offset < exp.ReqEnd {
					*closeFull = false
				}
				return nil
			}
		}
		if readErr != nil {
			return handleHTTPReadError(ctx, readErr, offset, sl.end.Load(), serverBound, exp, closeFull)
		}
	}
}

func prepareBoundedReadBuf(
	buf []byte,
	offset, curEnd, serverBound int64,
	exp httpSliceExpect,
	detectOversend bool,
	closeFull *bool,
) (readSlice []byte, done bool, err error) {
	if detectOversend {
		return buf, false, nil
	}
	if offset >= curEnd {
		if curEnd < exp.ReqEnd {
			*closeFull = false
		}
		return nil, true, nil
	}
	rem := curEnd - offset
	if serverBound >= 0 && serverBound-offset < rem {
		rem = serverBound - offset
	}
	if rem <= 0 {
		if serverBound >= 0 && offset == serverBound && offset > exp.ReqStart {
			return nil, true, nil
		}
		return nil, true, newTransientTransferErr(
			fmt.Sprintf("%s %s partial response ended at %d before slice end %d", exp.Op, redact.URL(exp.TargetURL), offset, curEnd),
			io.ErrUnexpectedEOF,
			0,
		)
	}
	if int64(len(buf)) > rem {
		return buf[:rem], false, nil
	}
	return buf, false, nil
}

func writeBoundedChunk(
	offset int64,
	data []byte,
	sl *rangeSlice,
	detectOversend bool,
	write sliceWriteFunc,
) (nextOff int64, stoppedEarly bool, err error) {
	if !detectOversend {
		allowed, reachedEnd := sl.claimWriteSpan(offset, int64(len(data)))
		if allowed <= 0 {
			return offset, true, nil
		}
		data = data[:allowed]
		stoppedEarly = reachedEnd
	}
	if err := write(offset, data); err != nil {
		return offset, false, err
	}
	nextOff = offset + int64(len(data))
	return nextOff, stoppedEarly, nil
}

func handleHTTPReadError(
	ctx context.Context,
	readErr error,
	offset, curEnd, serverBound int64,
	exp httpSliceExpect,
	closeFull *bool,
) error {
	if errors.Is(readErr, io.EOF) {
		if offset >= curEnd {
			return nil
		}
		if serverBound >= 0 && offset == serverBound && offset > exp.ReqStart {
			return nil
		}
		*closeFull = false
		return newTransientTransferErr(
			fmt.Sprintf("%s %s premature EOF at %d/%d", exp.Op, redact.URL(exp.TargetURL), offset, curEnd),
			io.ErrUnexpectedEOF,
			0,
		)
	}
	*closeFull = false
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return newTransientTransferErr(fmt.Sprintf("%s %s stream read failed", exp.Op, redact.URL(exp.TargetURL)), readErr, 0)
}
