package http

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	nethttp "net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type contentRange struct {
	unsatisfied  bool
	start        int64
	endInclusive int64
	total        int64
}

const (
	headerWaitPending int32 = iota
	headerWaitReceived
	headerWaitTimedOut
)

func (f *Fetcher) Probe(ctx context.Context, uris []string, opts ports.FetchOptions) (ports.ResourceMeta, error) {
	if err := f.checkUsable(); err != nil {
		return ports.ResourceMeta{}, err
	}
	if ctx == nil || len(uris) == 0 {
		return ports.ResourceMeta{}, fmt.Errorf("%w: ctx and at least one URI are required", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return ports.ResourceMeta{}, err
	}
	override, err := resolveOverrideProxy(opts.ProxyOverride)
	if err != nil {
		return ports.ResourceMeta{}, err
	}

	var lastErr error
	for _, rawURI := range uris {
		if err := validateHTTPURI(rawURI); err != nil {
			lastErr = err
			continue
		}
		meta, probeErr := f.probeOne(ctx, rawURI, opts, override)
		if probeErr == nil {
			return meta, nil
		}
		if ctx.Err() != nil {
			return ports.ResourceMeta{}, ctx.Err()
		}
		lastErr = probeErr
	}
	if lastErr == nil {
		return ports.ResourceMeta{}, fmt.Errorf("%w: no valid URIs supplied", ports.ErrInvalidArgument)
	}
	return ports.ResourceMeta{}, lastErr
}

func (f *Fetcher) probeOne(
	ctx context.Context,
	rawURI string,
	opts ports.FetchOptions,
	override ports.ProxyTarget,
) (ports.ResourceMeta, error) {
	reqTimeout := f.effectiveRequestTimeout(opts)
	probeCtx, cancel := context.WithTimeout(ctx, reqTimeout)
	defer cancel()

	var headCredsStripped, headDowngraded atomic.Bool
	headClient := f.newHTTPClientTracked(opts, override, false, &headCredsStripped, &headDowngraded)
	headReq, err := f.buildRequestWithAuth(probeCtx, nethttp.MethodHead, rawURI, opts, initialAuthFull)
	if err != nil {
		return ports.ResourceMeta{}, err
	}
	resp, err := headClient.Do(headReq)
	if err != nil {
		return ports.ResourceMeta{}, classifyTransportError(ctx, "HEAD", rawURI, err)
	}
	drainAndCloseProbeBody(resp)

	if shouldFallbackProbeOnStatus(resp.StatusCode) {
		fallbackClient := f.newHTTPClient(opts, override)
		return f.probeRangeZero(ctx, probeCtx, fallbackClient, rawURI, opts, initialAuthFull, nil)
	}
	if resp.StatusCode >= 400 {
		return ports.ResourceMeta{}, classifyHTTPResponseError(resp, time.Now())
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ports.ResourceMeta{}, classifyHTTPResponseError(resp, time.Now())
	}

	headMeta := extractHeadMeta(resp, rawURI)
	if needsRangeZeroFallback(resp, headMeta) {
		fallbackOpts := opts
		crossOrigin := headCredsStripped.Load() || resp.Request == nil || urlsDifferInOrigin(headReq.URL, resp.Request.URL)
		downgraded := headDowngraded.Load() || (resp.Request != nil && hopDowngradesScheme(headReq.URL, resp.Request.URL))
		if crossOrigin {
			fallbackOpts = stripCrossOriginHeaders(opts)
		}
		authPolicy := initialAuthFull
		switch {
		case downgraded:
			authPolicy = initialAuthDowngraded
		case crossOrigin:
			authPolicy = initialAuthCrossOriginFallback
		}
		fallbackClient := f.newHTTPClientTracked(fallbackOpts, override, downgraded, nil, nil)
		return f.probeRangeZero(ctx, probeCtx, fallbackClient, headMeta.FinalURI, fallbackOpts, authPolicy, &headMeta)
	}
	return headMeta, nil
}

func stripCrossOriginHeaders(opts ports.FetchOptions) ports.FetchOptions {
	cloned := opts.Clone()
	if len(cloned.Headers) == 0 {
		return cloned
	}
	for k := range cloned.Headers {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "authorization", "proxy-authorization", "cookie", "host":
			delete(cloned.Headers, k)
		}
	}
	return cloned
}

func shouldFallbackProbeOnStatus(status int) bool {
	return status == nethttp.StatusMethodNotAllowed ||
		status == nethttp.StatusNotImplemented ||
		status == nethttp.StatusForbidden
}

func needsRangeZeroFallback(resp *nethttp.Response, meta ports.ResourceMeta) bool {
	// RFC 9110: Range: bytes=0-0 is unsatisfiable (416) on a 0-byte resource.
	if meta.ContentLength == 0 {
		return false
	}
	missingLen := meta.ContentLength < 0
	missingAcceptRanges := strings.TrimSpace(resp.Header.Get("Accept-Ranges")) == ""
	return missingLen || missingAcceptRanges
}

func (f *Fetcher) probeRangeZero(
	callerCtx context.Context,
	probeCtx context.Context,
	client *nethttp.Client,
	rawURI string,
	opts ports.FetchOptions,
	authPolicy initialAuthPolicy,
	headFallback *ports.ResourceMeta,
) (ports.ResourceMeta, error) {
	getReq, err := f.buildRequestWithAuth(probeCtx, nethttp.MethodGet, rawURI, opts, authPolicy)
	if err != nil {
		return ports.ResourceMeta{}, err
	}
	getReq.Header.Set("Range", "bytes=0-0")

	resp, err := client.Do(getReq)
	if err != nil {
		if headFallback != nil && callerCtx.Err() == nil {
			return *headFallback, nil
		}
		return ports.ResourceMeta{}, classifyTransportError(callerCtx, "GET", rawURI, err)
	}
	drainAndCloseProbeBody(resp)

	return interpretRangeZeroResponse(resp, rawURI, headFallback)
}

func interpretRangeZeroResponse(
	resp *nethttp.Response,
	rawURI string,
	headFallback *ports.ResourceMeta,
) (ports.ResourceMeta, error) {
	switch resp.StatusCode {
	case nethttp.StatusPartialContent:
		meta := extractBaseMeta(resp, rawURI)
		meta.AcceptRanges = true
		meta.ContentLength = task.UnknownLength
		if cr, err := parseContentRange(resp.Header.Get("Content-Range")); err == nil && !cr.unsatisfied {
			meta.ContentLength = cr.total
		} else if headFallback != nil && headFallback.ContentLength >= 0 {
			meta.ContentLength = headFallback.ContentLength
		}
		return mergeProbeFallback(meta, headFallback), nil
	case nethttp.StatusOK:
		meta := extractHeadMeta(resp, rawURI)
		// 200 OK to Range: bytes=0-0 on non-empty content overrides any lying Accept-Ranges: bytes header.
		if meta.ContentLength != 0 {
			meta.AcceptRanges = false
		}
		return mergeProbeFallback(meta, headFallback), nil
	case nethttp.StatusRequestedRangeNotSatisfiable:
		if cr, err := parseContentRange(resp.Header.Get("Content-Range")); err == nil && cr.unsatisfied && cr.total == 0 {
			meta := extractBaseMeta(resp, rawURI)
			meta.ContentLength = 0
			meta.AcceptRanges = headerAcceptsBytes(resp.Header.Get("Accept-Ranges"))
			return mergeProbeFallback(meta, headFallback), nil
		}
		if headFallback != nil {
			return *headFallback, nil
		}
		return ports.ResourceMeta{}, classifyHTTPResponseError(resp, time.Now())
	default:
		if headFallback != nil && resp.StatusCode >= 400 && resp.StatusCode != nethttp.StatusForbidden && resp.StatusCode != nethttp.StatusUnauthorized {
			return *headFallback, nil
		}
		return ports.ResourceMeta{}, classifyHTTPResponseError(resp, time.Now())
	}
}

func extractBaseMeta(resp *nethttp.Response, fallbackURI string) ports.ResourceMeta {
	finalURI := fallbackURI
	if resp.Request != nil && resp.Request.URL != nil {
		finalURI = resp.Request.URL.String()
	}
	return ports.ResourceMeta{
		FinalURI:          finalURI,
		ContentLength:     task.UnknownLength,
		ETag:              strings.TrimSpace(resp.Header.Get("ETag")),
		LastModified:      strings.TrimSpace(resp.Header.Get("Last-Modified")),
		SuggestedFileName: ParseContentDispositionFilename(resp.Header.Get("Content-Disposition")),
		ContentType:       strings.TrimSpace(resp.Header.Get("Content-Type")),
	}
}

func extractHeadMeta(resp *nethttp.Response, fallbackURI string) ports.ResourceMeta {
	meta := extractBaseMeta(resp, fallbackURI)
	if resp.ContentLength >= 0 {
		meta.ContentLength = resp.ContentLength
	}
	meta.AcceptRanges = headerAcceptsBytes(resp.Header.Get("Accept-Ranges"))
	return meta
}

func mergeProbeFallback(primary ports.ResourceMeta, fallback *ports.ResourceMeta) ports.ResourceMeta {
	if fallback == nil {
		return primary
	}
	if primary.ContentLength < 0 && fallback.ContentLength >= 0 {
		primary.ContentLength = fallback.ContentLength
	}
	if primary.ETag == "" {
		primary.ETag = fallback.ETag
	}
	if primary.LastModified == "" {
		primary.LastModified = fallback.LastModified
	}
	if primary.SuggestedFileName == "" {
		primary.SuggestedFileName = fallback.SuggestedFileName
	}
	if primary.ContentType == "" {
		primary.ContentType = fallback.ContentType
	}
	return primary
}

func drainAndCloseProbeBody(resp *nethttp.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	if resp.ContentLength >= 0 && resp.ContentLength <= maxDrainProbeBodyBytes {
		_, _ = io.CopyN(io.Discard, resp.Body, resp.ContentLength)
	}
	_ = resp.Body.Close()
}

func (f *Fetcher) FetchRange(
	ctx context.Context,
	uri string,
	start, end int64,
	opts ports.FetchOptions,
) (io.ReadCloser, error) {
	if err := f.checkUsable(); err != nil {
		return nil, err
	}
	if ctx == nil || uri == "" {
		return nil, fmt.Errorf("%w: ctx and uri are required", ports.ErrInvalidArgument)
	}
	if start < 0 || (end >= 0 && end <= start) {
		return nil, fmt.Errorf("%w: invalid byte range [%d, %d)", ports.ErrInvalidArgument, start, end)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateHTTPURI(uri); err != nil {
		return nil, err
	}
	override, err := resolveOverrideProxy(opts.ProxyOverride)
	if err != nil {
		return nil, err
	}

	reqCtx, reqCancel := context.WithCancel(ctx)
	req, sentIfRange, err := f.buildFetchRangeRequest(reqCtx, uri, start, end, opts)
	if err != nil {
		reqCancel()
		return nil, err
	}

	resp, err := f.doWithHeaderTimeout(ctx, reqCtx, reqCancel, f.newHTTPClient(opts, override), req, f.effectiveRequestTimeout(opts))
	if err != nil {
		reqCancel()
		return nil, err
	}

	rc, err := validateAndWrapRangeResponse(ctx, reqCancel, resp, start, end, opts, sentIfRange)
	if err != nil {
		_ = resp.Body.Close()
		reqCancel()
		return nil, err
	}
	return rc, nil
}

func (f *Fetcher) doWithHeaderTimeout(
	callerCtx context.Context,
	reqCtx context.Context,
	reqCancel context.CancelFunc,
	client *nethttp.Client,
	req *nethttp.Request,
	headerTimeout time.Duration,
) (*nethttp.Response, error) {
	var headerState atomic.Int32
	timerDone := make(chan struct{})
	var timer *time.Timer
	if headerTimeout > 0 {
		timer = time.AfterFunc(headerTimeout, func() {
			defer close(timerDone)
			if headerState.CompareAndSwap(headerWaitPending, headerWaitTimedOut) {
				reqCancel()
			}
		})
	}

	resp, err := client.Do(req)
	won := headerState.CompareAndSwap(headerWaitPending, headerWaitReceived)
	if timer != nil {
		stopped := timer.Stop()
		if !stopped {
			<-timerDone
		}
	}
	if !won {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if callerCtx.Err() != nil {
			return nil, callerCtx.Err()
		}
		return nil, &ports.RemoteError{
			Kind:    ports.ErrTransientRemote,
			Message: redact.Text(fmt.Sprintf("response header timeout after %s for %s", headerTimeout, redact.URL(req.URL.String()))),
			Cause:   context.DeadlineExceeded,
		}
	}
	if err != nil {
		return nil, classifyTransportError(callerCtx, req.Method, req.URL.String(), err)
	}
	return resp, nil
}

func (f *Fetcher) buildFetchRangeRequest(
	ctx context.Context,
	uri string,
	start, end int64,
	opts ports.FetchOptions,
) (*nethttp.Request, ifRangeSentKind, error) {
	req, err := f.buildRequest(ctx, nethttp.MethodGet, uri, opts)
	if err != nil {
		return nil, ifRangeNone, err
	}
	isBounded := end > start
	isRanged := isBounded || start > 0
	switch {
	case isBounded:
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end-1))
	case start > 0:
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
	default:
		req.Header.Del("Range")
	}

	sentIfRange := ifRangeNone
	if isRanged {
		switch {
		case isStrongETag(opts.ExpectedETag):
			req.Header.Set("If-Range", strings.TrimSpace(opts.ExpectedETag))
			sentIfRange = ifRangeETag
		case strings.TrimSpace(opts.ExpectedLastModified) != "":
			req.Header.Set("If-Range", strings.TrimSpace(opts.ExpectedLastModified))
			sentIfRange = ifRangeLastModified
		}
	}
	return req, sentIfRange, nil
}

type ifRangeSentKind uint8

const (
	ifRangeNone ifRangeSentKind = iota
	ifRangeETag
	ifRangeLastModified
)

func validateAndWrapRangeResponse(
	callerCtx context.Context,
	reqCancel context.CancelFunc,
	resp *nethttp.Response,
	start, end int64,
	opts ports.FetchOptions,
	sentIfRange ifRangeSentKind,
) (io.ReadCloser, error) {
	if resp.StatusCode == nethttp.StatusPreconditionFailed {
		return nil, &ports.RemoteError{
			Kind:       ports.ErrSourceChanged,
			HTTPStatus: nethttp.StatusPreconditionFailed,
			Message:    "remote source failed precondition check",
		}
	}
	if resp.StatusCode == nethttp.StatusRequestedRangeNotSatisfiable && opts.ExpectedTotalLength > 0 {
		if cr, err := parseContentRange(resp.Header.Get("Content-Range")); err == nil && cr.total >= 0 && cr.total != opts.ExpectedTotalLength {
			return nil, &ports.RemoteError{
				Kind:       ports.ErrSourceChanged,
				HTTPStatus: nethttp.StatusRequestedRangeNotSatisfiable,
				Message:    fmt.Sprintf("416 Content-Range total length changed: expected %d, got %d", opts.ExpectedTotalLength, cr.total),
			}
		}
	}
	if resp.StatusCode >= 400 {
		return nil, classifyHTTPResponseError(resp, time.Now())
	}

	if err := checkResponseValidators(resp, opts); err != nil {
		return nil, err
	}

	isBounded := end > start
	isRanged := isBounded || start > 0

	switch resp.StatusCode {
	case nethttp.StatusPartialContent:
		return wrapPartialContentBody(callerCtx, reqCancel, resp, start, end, isRanged, isBounded, opts)
	case nethttp.StatusOK:
		return wrapOKBody(callerCtx, reqCancel, resp, isRanged, sentIfRange, opts)
	default:
		return nil, classifyHTTPResponseError(resp, time.Now())
	}
}

func checkResponseValidators(resp *nethttp.Response, opts ports.FetchOptions) error {
	expectedETag := strings.TrimSpace(opts.ExpectedETag)
	if expectedETag != "" {
		respETag := strings.TrimSpace(resp.Header.Get("ETag"))
		if respETag != "" && respETag != expectedETag {
			return &ports.RemoteError{
				Kind:       ports.ErrSourceChanged,
				HTTPStatus: resp.StatusCode,
				Message:    fmt.Sprintf("ETag changed: expected %q, got %q", expectedETag, respETag),
			}
		}
	}
	expectedLastMod := strings.TrimSpace(opts.ExpectedLastModified)
	if expectedLastMod != "" {
		respLastMod := strings.TrimSpace(resp.Header.Get("Last-Modified"))
		if respLastMod != "" && respLastMod != expectedLastMod {
			return &ports.RemoteError{
				Kind:       ports.ErrSourceChanged,
				HTTPStatus: resp.StatusCode,
				Message:    fmt.Sprintf("Last-Modified changed: expected %q, got %q", expectedLastMod, respLastMod),
			}
		}
	}
	return nil
}

func wrapOKBody(
	callerCtx context.Context,
	reqCancel context.CancelFunc,
	resp *nethttp.Response,
	isRanged bool,
	sentIfRange ifRangeSentKind,
	opts ports.FetchOptions,
) (io.ReadCloser, error) {
	if opts.ExpectedTotalLength > 0 && resp.ContentLength >= 0 && resp.ContentLength != opts.ExpectedTotalLength {
		return nil, &ports.RemoteError{
			Kind:       ports.ErrSourceChanged,
			HTTPStatus: nethttp.StatusOK,
			Message:    fmt.Sprintf("200 OK Content-Length changed: expected %d, got %d", opts.ExpectedTotalLength, resp.ContentLength),
		}
	}
	if isRanged {
		if sentIfRange == ifRangeETag && strings.TrimSpace(resp.Header.Get("ETag")) == "" {
			return nil, &ports.RemoteError{
				Kind:       ports.ErrSourceChanged,
				HTTPStatus: nethttp.StatusOK,
				Message:    "server returned 200 OK to If-Range ETag request without matching validator",
			}
		}
		if sentIfRange == ifRangeLastModified && strings.TrimSpace(resp.Header.Get("Last-Modified")) == "" {
			return nil, &ports.RemoteError{
				Kind:       ports.ErrSourceChanged,
				HTTPStatus: nethttp.StatusOK,
				Message:    "server returned 200 OK to If-Range Last-Modified request without matching validator",
			}
		}
		return nil, &ports.RemoteError{
			Kind:       ports.ErrUnsupportedRange,
			HTTPStatus: nethttp.StatusOK,
			Message:    "remote server ignored Range header and returned 200 OK",
		}
	}
	minExpect := int64(-1)
	if resp.ContentLength >= 0 {
		minExpect = resp.ContentLength
	}
	return &rangeReadCloser{
		body:      resp.Body,
		ctx:       callerCtx,
		cancel:    reqCancel,
		limit:     -1,
		minExpect: minExpect,
	}, nil
}

func wrapPartialContentBody(
	callerCtx context.Context,
	reqCancel context.CancelFunc,
	resp *nethttp.Response,
	start, end int64,
	isRanged, isBounded bool,
	opts ports.FetchOptions,
) (io.ReadCloser, error) {
	cr, err := parseContentRange(resp.Header.Get("Content-Range"))
	if err != nil || cr.unsatisfied {
		return nil, &ports.RemoteError{
			Kind:       ports.ErrUnsupportedRange,
			HTTPStatus: nethttp.StatusPartialContent,
			Message:    "206 Partial Content missing or malformed Content-Range header",
		}
	}
	if err := checkPartialContentTotalLength(cr, opts.ExpectedTotalLength); err != nil {
		return nil, err
	}
	if !isRanged {
		return nil, &ports.RemoteError{
			Kind:       ports.ErrUnsupportedRange,
			HTTPStatus: nethttp.StatusPartialContent,
			Message:    "unexpected 206 Partial Content for non-ranged request",
		}
	}
	if cr.start != start {
		return nil, &ports.RemoteError{
			Kind:       ports.ErrUnsupportedRange,
			HTTPStatus: nethttp.StatusPartialContent,
			Message:    fmt.Sprintf("206 Content-Range start %d does not match requested %d", cr.start, start),
		}
	}

	rangeSpan, ok := contentRangeSpan(cr)
	if !ok {
		return nil, &ports.RemoteError{
			Kind:       ports.ErrUnsupportedRange,
			HTTPStatus: nethttp.StatusPartialContent,
			Message:    "206 Content-Range span overflows int64",
		}
	}
	if !isBounded && cr.total >= 0 && cr.endInclusive+1 != cr.total {
		return nil, &ports.RemoteError{
			Kind:       ports.ErrUnsupportedRange,
			HTTPStatus: nethttp.StatusPartialContent,
			Message:    fmt.Sprintf("206 Content-Range end %d does not reach total %d for open-ended request", cr.endInclusive, cr.total),
		}
	}
	limit := int64(-1)
	minExpect := rangeSpan
	if isBounded {
		requested := end - start
		limit = requested
		if cr.total >= 0 && end > cr.total && cr.endInclusive+1 == cr.total {
			minExpect = min(requested, rangeSpan)
		} else {
			minExpect = requested
		}
	}
	return &rangeReadCloser{
		body:      resp.Body,
		ctx:       callerCtx,
		cancel:    reqCancel,
		limit:     limit,
		minExpect: minExpect,
	}, nil
}

func checkPartialContentTotalLength(cr contentRange, expectedTotal int64) error {
	if expectedTotal <= 0 {
		return nil
	}
	if cr.total >= 0 && cr.total != expectedTotal {
		return &ports.RemoteError{
			Kind:       ports.ErrSourceChanged,
			HTTPStatus: nethttp.StatusPartialContent,
			Message:    fmt.Sprintf("206 Content-Range total length changed: expected %d, got %d", expectedTotal, cr.total),
		}
	}
	if cr.endInclusive >= expectedTotal {
		return &ports.RemoteError{
			Kind:       ports.ErrSourceChanged,
			HTTPStatus: nethttp.StatusPartialContent,
			Message:    fmt.Sprintf("206 Content-Range end %d exceeds expected total length %d", cr.endInclusive, expectedTotal),
		}
	}
	return nil
}

func contentRangeSpan(cr contentRange) (int64, bool) {
	if cr.unsatisfied || cr.start < 0 || cr.endInclusive < cr.start {
		return 0, false
	}
	span := uint64(cr.endInclusive-cr.start) + 1
	if span > math.MaxInt64 {
		return 0, false
	}
	return int64(span), true
}

func (f *Fetcher) buildRequest(
	ctx context.Context,
	method string,
	rawURI string,
	opts ports.FetchOptions,
) (*nethttp.Request, error) {
	return f.buildRequestWithAuth(ctx, method, rawURI, opts, initialAuthFull)
}

func (f *Fetcher) buildRequestWithAuth(
	ctx context.Context,
	method string,
	rawURI string,
	opts ports.FetchOptions,
	authPolicy initialAuthPolicy,
) (*nethttp.Request, error) {
	req, err := nethttp.NewRequestWithContext(ctx, method, rawURI, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: build %s request for %s", ports.ErrInvalidArgument, method, redact.URL(rawURI))
	}
	for k, vals := range opts.Headers {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if strings.EqualFold(key, "host") {
			if len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
				req.Host = strings.TrimSpace(vals[0])
			}
			continue
		}
		for _, v := range vals {
			req.Header.Add(key, v)
		}
	}
	if uaVals := req.Header.Values("User-Agent"); len(uaVals) == 0 {
		if opts.UserAgent != "" {
			req.Header.Set("User-Agent", opts.UserAgent)
		} else {
			req.Header.Set("User-Agent", f.cfg.DefaultUserAgent)
		}
	} else if uaVals[0] == "" {
		// net/http reads only User-Agent[0] and suppresses the header when ""; promote first non-empty value to avoid accidental suppression.
		for _, v := range uaVals[1:] {
			if v != "" {
				req.Header.Set("User-Agent", v)
				break
			}
		}
	}
	if len(req.Header.Values("Referer")) == 0 && opts.Referer != "" {
		req.Header.Set("Referer", opts.Referer)
	}
	f.applyInitialRequestAuth(req, authPolicy)
	req.Header.Set("Accept-Encoding", "identity")
	return req, nil
}

func (f *Fetcher) effectiveRequestTimeout(opts ports.FetchOptions) time.Duration {
	if d := opts.RequestTimeout.Std(); d > 0 {
		return d
	}
	return f.cfg.DefaultRequestTimeout
}

func isStrongETag(etag string) bool {
	trimmed := strings.TrimSpace(etag)
	if trimmed == "" {
		return false
	}
	return !strings.HasPrefix(trimmed, "W/") && !strings.HasPrefix(trimmed, "w/")
}

func headerAcceptsBytes(headerVal string) bool {
	for _, token := range strings.Split(headerVal, ",") {
		if strings.EqualFold(strings.TrimSpace(token), "bytes") {
			return true
		}
	}
	return false
}

func parseContentRange(header string) (contentRange, error) {
	trimmed := strings.TrimSpace(header)
	unit, rest, ok := strings.Cut(trimmed, " ")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return contentRange{}, fmt.Errorf("%w: invalid Content-Range unit", ports.ErrInvalidArgument)
	}
	rangePart, totalPart, ok := strings.Cut(strings.TrimSpace(rest), "/")
	if !ok {
		return contentRange{}, fmt.Errorf("%w: Content-Range missing slash", ports.ErrInvalidArgument)
	}
	rangePart = strings.TrimSpace(rangePart)
	totalPart = strings.TrimSpace(totalPart)

	total := task.UnknownLength
	if totalPart != "*" {
		parsedTotal, err := strconv.ParseInt(totalPart, 10, 64)
		if err != nil || parsedTotal < 0 {
			return contentRange{}, fmt.Errorf("%w: invalid Content-Range total", ports.ErrInvalidArgument)
		}
		total = parsedTotal
	}
	if rangePart == "*" {
		if total < 0 {
			return contentRange{}, fmt.Errorf("%w: invalid Content-Range */*", ports.ErrInvalidArgument)
		}
		return contentRange{unsatisfied: true, total: total}, nil
	}

	startStr, endStr, ok := strings.Cut(rangePart, "-")
	if !ok {
		return contentRange{}, fmt.Errorf("%w: invalid Content-Range span", ports.ErrInvalidArgument)
	}
	start, err := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil || start < 0 {
		return contentRange{}, fmt.Errorf("%w: invalid Content-Range start", ports.ErrInvalidArgument)
	}
	end, err := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
	if err != nil || end < start || end == math.MaxInt64 {
		return contentRange{}, fmt.Errorf("%w: invalid Content-Range end", ports.ErrInvalidArgument)
	}
	if total >= 0 && end >= total {
		return contentRange{}, fmt.Errorf("%w: Content-Range end exceeds total", ports.ErrInvalidArgument)
	}
	return contentRange{start: start, endInclusive: end, total: total}, nil
}

type rangeReadCloser struct {
	body      io.ReadCloser
	ctx       context.Context
	cancel    context.CancelFunc
	limit     int64
	minExpect int64
	read      int64
	closed    atomic.Bool
}

func (r *rangeReadCloser) Read(p []byte) (int, error) {
	if r.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	if r.limit >= 0 {
		rem := r.limit - r.read
		if rem <= 0 {
			return 0, io.EOF
		}
		if int64(len(p)) > rem {
			p = p[:rem]
		}
	}
	n, err := r.body.Read(p)
	r.read += int64(n)
	if err == nil {
		return n, nil
	}
	if errors.Is(err, io.EOF) {
		if r.minExpect >= 0 && r.read < r.minExpect {
			if r.ctx != nil && r.ctx.Err() != nil {
				return n, r.ctx.Err()
			}
			return n, &ports.RemoteError{
				Kind:    ports.ErrTransientRemote,
				Message: fmt.Sprintf("premature EOF after %d of %d expected bytes", r.read, r.minExpect),
				Cause:   io.ErrUnexpectedEOF,
			}
		}
		return n, io.EOF
	}
	if r.ctx != nil && r.ctx.Err() != nil {
		return n, r.ctx.Err()
	}
	return n, &ports.RemoteError{
		Kind:    ports.ErrTransientRemote,
		Message: "stream read failed",
		Cause:   sanitizeTransportError(err),
	}
}

func (r *rangeReadCloser) Close() error {
	if r.closed.Swap(true) {
		return nil
	}
	// Close body before canceling reqCtx so drained HTTP/1.1 connections return to Transport's idle pool.
	err := r.body.Close()
	if r.cancel != nil {
		r.cancel()
	}
	return err
}
