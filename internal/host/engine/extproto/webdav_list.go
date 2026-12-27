package extproto

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
)

const propfindListBodyXML = `<?xml version="1.0" encoding="utf-8"?><D:propfind xmlns:D="DAV:"><D:prop><D:resourcetype/><D:getcontentlength/><D:getetag/><D:getlastmodified/></D:prop></D:propfind>`

type davPropResponse struct {
	href             string
	has2xxPropstat   bool
	isCollection     bool
	hasContentLength bool
	contentLength    int64
	etag             string
	lastModified     string
}

type davPropstat struct {
	status               string
	isCollection         bool
	hasContentLength     bool
	invalidContentLength bool
	contentLength        int64
	etag                 string
	lastModified         string
}

func parsePropfindResponses(raw []byte) ([]davPropResponse, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	root, err := nextXMLStartElement(dec)
	if err != nil {
		return nil, wrapRedactedErr(ErrProtocol, "parse WebDAV PROPFIND XML", err)
	}
	if !strings.EqualFold(root.Name.Local, "multistatus") {
		return nil, wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND missing multistatus root", nil)
	}

	var out []davPropResponse
	for {
		tok, tokErr := dec.Token()
		if tokErr != nil {
			return nil, wrapRedactedErr(ErrProtocol, "parse WebDAV PROPFIND XML", tokErr)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if strings.EqualFold(t.Name.Local, "response") {
				item, rErr := decodeDAVResponse(dec)
				if rErr != nil {
					return nil, rErr
				}
				out = append(out, item)
			} else if skipErr := dec.Skip(); skipErr != nil {
				return nil, wrapRedactedErr(ErrProtocol, "skip WebDAV multistatus element", skipErr)
			}
		case xml.EndElement:
			return out, nil
		}
	}
}

func decodeDAVResponse(dec *xml.Decoder) (davPropResponse, error) {
	var item davPropResponse
	for {
		tok, tokErr := dec.Token()
		if tokErr != nil {
			return davPropResponse{}, wrapRedactedErr(ErrProtocol, "parse WebDAV response element", tokErr)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if err := decodeDAVResponseChild(dec, &t, &item); err != nil {
				return davPropResponse{}, err
			}
		case xml.EndElement:
			return item, nil
		}
	}
}

func decodeDAVResponseChild(dec *xml.Decoder, se *xml.StartElement, item *davPropResponse) error {
	switch strings.ToLower(se.Name.Local) {
	case "href":
		var val string
		if err := dec.DecodeElement(&val, se); err != nil {
			return wrapRedactedErr(ErrProtocol, "parse WebDAV href", err)
		}
		if item.href == "" {
			item.href = strings.TrimSpace(val)
		}
		return nil
	case "propstat":
		ps, err := decodeDAVPropstat(dec)
		if err != nil {
			return err
		}
		return mergeDAVPropstat(item, ps)
	default:
		if err := dec.Skip(); err != nil {
			return wrapRedactedErr(ErrProtocol, "skip WebDAV response child", err)
		}
		return nil
	}
}

func mergeDAVPropstat(dst *davPropResponse, ps davPropstat) error {
	if !isHTTPStatus2xx(ps.status) {
		return nil
	}
	if ps.invalidContentLength {
		return wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND returned invalid getcontentlength", nil)
	}
	dst.has2xxPropstat = true
	if ps.isCollection {
		dst.isCollection = true
	}
	if ps.hasContentLength && !dst.hasContentLength {
		dst.hasContentLength = true
		dst.contentLength = ps.contentLength
	}
	if ps.etag != "" && dst.etag == "" {
		dst.etag = ps.etag
	}
	if ps.lastModified != "" && dst.lastModified == "" {
		dst.lastModified = ps.lastModified
	}
	return nil
}

func decodeDAVPropstat(dec *xml.Decoder) (davPropstat, error) {
	var ps davPropstat
	for {
		tok, tokErr := dec.Token()
		if tokErr != nil {
			return davPropstat{}, wrapRedactedErr(ErrProtocol, "parse WebDAV propstat", tokErr)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch strings.ToLower(t.Name.Local) {
			case "status":
				var val string
				if err := dec.DecodeElement(&val, &t); err != nil {
					return davPropstat{}, wrapRedactedErr(ErrProtocol, "parse WebDAV propstat status", err)
				}
				ps.status = strings.TrimSpace(val)
			case "prop":
				if err := decodeDAVProp(dec, &ps); err != nil {
					return davPropstat{}, err
				}
			default:
				if err := dec.Skip(); err != nil {
					return davPropstat{}, wrapRedactedErr(ErrProtocol, "skip WebDAV propstat child", err)
				}
			}
		case xml.EndElement:
			return ps, nil
		}
	}
}

func decodeDAVProp(dec *xml.Decoder, ps *davPropstat) error {
	for {
		tok, tokErr := dec.Token()
		if tokErr != nil {
			return wrapRedactedErr(ErrProtocol, "parse WebDAV prop", tokErr)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if err := decodeDAVPropChild(dec, &t, ps); err != nil {
				return err
			}
		case xml.EndElement:
			return nil
		}
	}
}

func decodeDAVPropChild(dec *xml.Decoder, se *xml.StartElement, ps *davPropstat) error {
	switch strings.ToLower(se.Name.Local) {
	case "resourcetype":
		isCol, err := decodeDAVResourceType(dec)
		if err != nil {
			return err
		}
		if isCol {
			ps.isCollection = true
		}
		return nil
	case "getcontentlength":
		var val string
		if err := dec.DecodeElement(&val, se); err != nil {
			return wrapRedactedErr(ErrProtocol, "parse WebDAV getcontentlength", err)
		}
		trimmed := strings.TrimSpace(val)
		if trimmed != "" {
			n, pErr := strconv.ParseInt(trimmed, 10, 64)
			if pErr != nil || n < 0 {
				ps.invalidContentLength = true
			} else {
				ps.hasContentLength = true
				ps.contentLength = n
			}
		}
		return nil
	case "getetag":
		var val string
		if err := dec.DecodeElement(&val, se); err != nil {
			return wrapRedactedErr(ErrProtocol, "parse WebDAV getetag", err)
		}
		if ps.etag == "" {
			ps.etag = strings.TrimSpace(val)
		}
		return nil
	case "getlastmodified":
		var val string
		if err := dec.DecodeElement(&val, se); err != nil {
			return wrapRedactedErr(ErrProtocol, "parse WebDAV getlastmodified", err)
		}
		if ps.lastModified == "" {
			ps.lastModified = strings.TrimSpace(val)
		}
		return nil
	default:
		if err := dec.Skip(); err != nil {
			return wrapRedactedErr(ErrProtocol, "skip WebDAV prop child", err)
		}
		return nil
	}
}

func decodeDAVResourceType(dec *xml.Decoder) (bool, error) {
	isCol := false
	for {
		tok, tokErr := dec.Token()
		if tokErr != nil {
			return false, wrapRedactedErr(ErrProtocol, "parse WebDAV resourcetype", tokErr)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if strings.EqualFold(t.Name.Local, "collection") {
				isCol = true
			}
			if err := dec.Skip(); err != nil {
				return false, wrapRedactedErr(ErrProtocol, "skip WebDAV resourcetype child", err)
			}
		case xml.EndElement:
			return isCol, nil
		}
	}
}

func isHTTPStatus2xx(status string) bool {
	trimmed := strings.TrimSpace(status)
	if len(trimmed) < 8 || !strings.EqualFold(trimmed[:5], "HTTP/") {
		return false
	}
	spaceIdx := strings.IndexByte(trimmed, ' ')
	if spaceIdx < 0 {
		return false
	}
	rest := strings.TrimLeft(trimmed[spaceIdx+1:], " ")
	if len(rest) < 3 {
		return false
	}
	if rest[0] != '2' || rest[1] < '0' || rest[1] > '9' || rest[2] < '0' || rest[2] > '9' {
		return false
	}
	return len(rest) == 3 || rest[3] == ' '
}

func selectDepth0Response(targetURL *url.URL, responses []davPropResponse) (davPropResponse, error) {
	if len(responses) == 0 {
		return davPropResponse{}, wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND response empty", nil)
	}
	targetSegs, err := decodeDAVPathSegments(targetURL)
	if err == nil {
		for _, r := range responses {
			if r.href == "" {
				continue
			}
			resolved, rErr := resolveAndValidateDAVHref(targetURL, targetURL, r.href)
			if rErr != nil {
				continue
			}
			if segs, sErr := decodeDAVPathSegments(resolved); sErr == nil && slices.Equal(segs, targetSegs) {
				return r, nil
			}
		}
	}
	return responses[0], nil
}

func ensureTrailingSlashURL(u *url.URL) *url.URL {
	if u == nil {
		return nil
	}
	cp := *u
	if !strings.HasSuffix(cp.Path, "/") {
		cp.Path += "/"
		if cp.RawPath != "" {
			cp.RawPath += "/"
		}
	}
	return &cp
}

func isSameWebDAVOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return false
	}
	aHost, aPort := canonicalOriginHostPort(a)
	bHost, bPort := canonicalOriginHostPort(b)
	return aHost != "" && aHost == bHost && aPort == bPort
}

func validateRawDAVHref(rawHref string) error {
	trimmed := strings.TrimSpace(rawHref)
	if trimmed == "" {
		return wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND response missing href", nil)
	}
	if hasControlChars(trimmed) {
		return wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND href contains control characters", nil)
	}
	pathPart := trimmed
	if idx := strings.Index(pathPart, "://"); idx >= 0 {
		rest := pathPart[idx+3:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			pathPart = rest[slash:]
		} else {
			pathPart = ""
		}
	} else if strings.HasPrefix(pathPart, "//") {
		rest := pathPart[2:]
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			pathPart = rest[slash:]
		} else {
			pathPart = ""
		}
	}
	if q := strings.IndexAny(pathPart, "?#"); q >= 0 {
		pathPart = pathPart[:q]
	}
	for _, rawSeg := range strings.Split(pathPart, "/") {
		if rawSeg == "" {
			continue
		}
		dec, err := url.PathUnescape(rawSeg)
		if err != nil {
			return wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND href has invalid percent-encoding", err)
		}
		if dec == "." || dec == ".." || strings.ContainsRune(dec, '/') || strings.IndexByte(dec, 0) >= 0 {
			return wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND href contains unsafe path segment", nil)
		}
	}
	return nil
}

func resolveAndValidateDAVHref(rootURL, curDirURL *url.URL, rawHref string) (*url.URL, error) {
	if err := validateRawDAVHref(rawHref); err != nil {
		return nil, err
	}
	resolved, err := curDirURL.Parse(strings.TrimSpace(rawHref))
	if err != nil {
		return nil, wrapRedactedErr(ErrProtocol, "resolve WebDAV PROPFIND href", err)
	}
	if resolved.User != nil {
		return nil, wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND href contains userinfo", nil)
	}
	if !isSameWebDAVOrigin(rootURL, resolved) {
		return nil, wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND href points outside origin", nil)
	}
	if resolved.Path == "" {
		resolved.Path = "/"
	}
	return resolved, nil
}

func decodeDAVPathSegments(u *url.URL) ([]string, error) {
	if u == nil {
		return nil, wrapRedactedErr(ErrProtocol, "WebDAV URL is nil", nil)
	}
	ep := u.EscapedPath()
	trimmed := strings.Trim(ep, "/")
	if trimmed == "" {
		return nil, nil
	}
	rawSegs := strings.Split(trimmed, "/")
	out := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		if seg == "" {
			return nil, wrapRedactedErr(ErrProtocol, "WebDAV path contains empty segment", nil)
		}
		dec, err := url.PathUnescape(seg)
		if err != nil {
			return nil, wrapRedactedErr(ErrProtocol, "WebDAV path has invalid percent-encoding", err)
		}
		if dec == "" || dec == "." || dec == ".." || strings.ContainsRune(dec, '/') || strings.IndexByte(dec, 0) >= 0 {
			return nil, wrapRedactedErr(ErrProtocol, "WebDAV path contains unsafe segment", nil)
		}
		out = append(out, dec)
	}
	return out, nil
}

func canonicalDAVPathKey(segs []string) string {
	return strings.Join(segs, "\x00")
}

type davBFSDir struct {
	dirURL *url.URL
	segs   []string
}

type davBFSState struct {
	rootURL     *url.URL
	rootSegs    []string
	maxDepth    int
	maxFiles    int
	visitedDirs map[string]struct{}
	seenFiles   map[string]struct{}
	queue       []davBFSDir
	entries     []remoteListedEntry
}

func (e *WebDAVEngine) listWebDAVRecursive(
	ctx context.Context,
	client *http.Client,
	rootURL *url.URL,
	username string,
	passBox secret.Box,
	opts option.EffectiveTaskOptions,
) ([]remoteListedEntry, error) {
	normRoot := ensureTrailingSlashURL(rootURL)
	rootSegs, err := decodeDAVPathSegments(normRoot)
	if err != nil {
		return nil, err
	}

	st := &davBFSState{
		rootURL:     normRoot,
		rootSegs:    rootSegs,
		maxDepth:    e.cfg.MaxRecursiveDepth,
		maxFiles:    e.cfg.MaxRecursiveFiles,
		visitedDirs: map[string]struct{}{canonicalDAVPathKey(rootSegs): {}},
		seenFiles:   make(map[string]struct{}),
		queue:       []davBFSDir{{dirURL: normRoot, segs: rootSegs}},
	}

	var totalBytes int64
	maxListingBytes := e.cfg.MaxListingBytes

	for len(st.queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		cur := st.queue[0]
		st.queue[0] = davBFSDir{}
		st.queue = st.queue[1:]

		remaining := maxListingBytes - totalBytes
		if remaining < 0 {
			return nil, wrapRedactedErr(ErrRecursiveLimitExceeded, "WebDAV PROPFIND exceeded listing byte limit", nil)
		}
		responses, effDir, nBytes, err := e.propfindDepth1(ctx, client, st, cur, username, passBox, opts, remaining)
		if err != nil {
			return nil, err
		}
		totalBytes += nBytes

		if err := st.consumeResponses(effDir, responses); err != nil {
			return nil, err
		}
	}

	if len(st.entries) == 0 {
		return nil, wrapRedactedErr(ErrEmptyDirectory, "WebDAV collection contains no downloadable files", nil)
	}
	return st.entries, nil
}

func (st *davBFSState) consumeResponses(cur davBFSDir, responses []davPropResponse) error {
	for _, r := range responses {
		resolved, err := resolveAndValidateDAVHref(st.rootURL, cur.dirURL, r.href)
		if err != nil {
			return err
		}
		segs, err := decodeDAVPathSegments(resolved)
		if err != nil {
			return err
		}
		if slices.Equal(segs, cur.segs) {
			continue
		}
		if len(segs) <= len(cur.segs) || !slices.Equal(segs[:len(cur.segs)], cur.segs) {
			return wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND href escapes directory subtree", nil)
		}
		if !r.has2xxPropstat {
			continue
		}
		relSegs := slices.Clone(segs[len(st.rootSegs):])
		if r.isCollection {
			if err := st.enqueueDir(resolved, segs, relSegs); err != nil {
				return err
			}
			continue
		}
		if err := st.recordFile(resolved, segs, relSegs, r); err != nil {
			return err
		}
	}
	return nil
}

func (st *davBFSState) enqueueDir(resolved *url.URL, segs, relSegs []string) error {
	key := canonicalDAVPathKey(segs)
	if _, visited := st.visitedDirs[key]; visited {
		return nil
	}
	if st.maxDepth > 0 && len(relSegs) > st.maxDepth {
		return wrapRedactedErr(ErrRecursiveLimitExceeded, fmt.Sprintf("WebDAV collection depth %d exceeds limit %d", len(relSegs), st.maxDepth), nil)
	}
	st.visitedDirs[key] = struct{}{}
	st.queue = append(st.queue, davBFSDir{
		dirURL: ensureTrailingSlashURL(resolved),
		segs:   segs,
	})
	return nil
}

func (st *davBFSState) recordFile(resolved *url.URL, segs, relSegs []string, r davPropResponse) error {
	key := canonicalDAVPathKey(segs)
	if _, dup := st.seenFiles[key]; dup {
		return nil
	}
	if st.maxDepth > 0 && len(relSegs)-1 > st.maxDepth {
		return wrapRedactedErr(ErrRecursiveLimitExceeded, fmt.Sprintf("WebDAV file depth %d exceeds limit %d", len(relSegs)-1, st.maxDepth), nil)
	}
	if st.maxFiles > 0 && len(st.entries) >= st.maxFiles {
		return wrapRedactedErr(ErrRecursiveLimitExceeded, fmt.Sprintf("WebDAV recursive file count exceeds limit %d", st.maxFiles), nil)
	}
	size := task.UnknownLength
	if r.hasContentLength {
		size = r.contentLength
	}
	st.seenFiles[key] = struct{}{}
	st.entries = append(st.entries, remoteListedEntry{
		RelSegments:  relSegs,
		RemoteKey:    resolved.String(),
		Size:         size,
		ETag:         r.etag,
		LastModified: r.lastModified,
		AcceptRanges: size > 0,
	})
	return nil
}

func (e *WebDAVEngine) propfindDepth1(
	ctx context.Context,
	client *http.Client,
	st *davBFSState,
	cur davBFSDir,
	username string,
	passBox secret.Box,
	opts option.EffectiveTaskOptions,
	remaining int64,
) ([]davPropResponse, davBFSDir, int64, error) {
	reqCtx, cancel := withBoundedTimeout(ctx, requestTimeoutFor(opts))
	defer cancel()

	rawURL := cur.dirURL.String()
	req, err := http.NewRequestWithContext(reqCtx, "PROPFIND", rawURL, strings.NewReader(propfindListBodyXML))
	if err != nil {
		return nil, davBFSDir{}, 0, wrapRedactedErr(ErrUnsupportedURI, "build WebDAV PROPFIND Depth:1 request", err)
	}
	req.Header.Set("Depth", "1")
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	applyCustomHTTPHeaders(req, opts)
	applyHTTPBasicAuth(req, username, passBox)

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, davBFSDir{}, 0, ctx.Err()
		}
		return nil, davBFSDir{}, 0, wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND "+redact.URL(rawURL), err)
	}
	effDir, redirErr := validatePropfindFinalDir(st, cur, resp)
	if redirErr != nil {
		drainAndCloseBody(resp.Body)
		return nil, davBFSDir{}, 0, redirErr
	}
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		drainAndCloseBody(resp.Body)
		return nil, davBFSDir{}, 0, classifyHTTPStatusError("WebDAV PROPFIND", rawURL, resp.StatusCode)
	}

	body, err := readLimitedHTTPListingBody(ctx, resp.Body, remaining, "WebDAV PROPFIND")
	if err != nil {
		return nil, davBFSDir{}, 0, err
	}
	responses, err := parsePropfindResponses(body)
	if err != nil {
		return nil, davBFSDir{}, 0, err
	}
	return responses, effDir, int64(len(body)), nil
}

func validatePropfindFinalDir(st *davBFSState, cur davBFSDir, resp *http.Response) (davBFSDir, error) {
	if resp.Request == nil || resp.Request.URL == nil {
		return cur, nil
	}
	finalURL := resp.Request.URL
	if !isSameWebDAVOrigin(st.rootURL, finalURL) {
		return davBFSDir{}, wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND redirected outside origin", nil)
	}
	finalSegs, err := decodeDAVPathSegments(finalURL)
	if err != nil {
		return davBFSDir{}, err
	}
	if slices.Equal(finalSegs, cur.segs) {
		return cur, nil
	}
	if len(finalSegs) < len(st.rootSegs) || !slices.Equal(finalSegs[:len(st.rootSegs)], st.rootSegs) {
		return davBFSDir{}, wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND redirected outside directory subtree", nil)
	}
	if st.maxDepth > 0 && len(finalSegs)-len(st.rootSegs) > st.maxDepth {
		return davBFSDir{}, wrapRedactedErr(ErrRecursiveLimitExceeded, fmt.Sprintf("WebDAV redirect depth %d exceeds limit %d", len(finalSegs)-len(st.rootSegs), st.maxDepth), nil)
	}
	finalKey := canonicalDAVPathKey(finalSegs)
	if _, visited := st.visitedDirs[finalKey]; visited {
		return davBFSDir{}, wrapRedactedErr(ErrProtocol, "WebDAV PROPFIND redirected to already-visited directory", nil)
	}
	st.visitedDirs[finalKey] = struct{}{}
	return davBFSDir{
		dirURL: ensureTrailingSlashURL(finalURL),
		segs:   finalSegs,
	}, nil
}

type webdavSliceWorker struct {
	eng     *WebDAVEngine
	client  *http.Client
	tgt     *webdavTarget
	passBox secret.Box
	sess    *Session
}

func (e *WebDAVEngine) newSliceWorkerFactory(
	client *http.Client,
	tgt *webdavTarget,
	passBox secret.Box,
	sess *Session,
) workerFactory {
	return func(_ context.Context, _ int) (sliceWorker, error) {
		return &webdavSliceWorker{
			eng:     e,
			client:  client,
			tgt:     tgt,
			passBox: passBox,
			sess:    sess,
		}, nil
	}
}

func (w *webdavSliceWorker) FetchSlice(ctx context.Context, file *transferFileItem, sl *rangeSlice, write sliceWriteFunc) error {
	reqStart := max(sl.start, sl.readCursor.Load())
	reqEnd := sl.end.Load()
	if reqStart >= reqEnd {
		return nil
	}
	targetURL := file.RemoteKey
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return wrapRedactedErr(ErrUnsupportedURI, "build WebDAV GET request", err)
	}
	applyCustomHTTPHeaders(req, w.sess.currentOptions())
	applyHTTPBasicAuth(req, w.tgt.username, w.passBox)
	sentRange, sentIfRange := applyHTTPRangeHeaders(req, file, reqStart, reqEnd, false)

	resp, err := w.client.Do(req)
	if err != nil {
		return classifyHTTPDoError(ctx, "WebDAV GET", targetURL, err)
	}
	return streamHTTPBoundedSlice(ctx, resp, file, sl, httpSliceExpect{
		Op:          "WebDAV GET",
		TargetURL:   targetURL,
		ReqStart:    reqStart,
		ReqEnd:      reqEnd,
		SentRange:   sentRange,
		SentIfRange: sentIfRange,
		Clock:       w.eng.cfg.Clock,
	}, write)
}

func (w *webdavSliceWorker) Close() error {
	return nil
}
