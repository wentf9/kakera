package extproto

import (
	"bytes"
	"cmp"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

type s3ParsedURI struct {
	bucket         string
	key            string
	rawQuery       string
	explicitPrefix bool
}

func parseS3URI(rawURI string) (s3ParsedURI, error) {
	u, err := url.Parse(rawURI)
	if err != nil || !strings.EqualFold(u.Scheme, "s3") || u.Host == "" || u.User != nil {
		return s3ParsedURI{}, wrapRedactedErr(ErrUnsupportedURI, "invalid s3 URI", err)
	}
	if !strings.HasPrefix(u.Path, "/") {
		return s3ParsedURI{}, wrapRedactedErr(ErrUnsupportedURI, "s3 URI missing path separator", nil)
	}
	bucket := u.Host
	if !isValidS3BucketName(bucket) {
		return s3ParsedURI{}, wrapRedactedErr(ErrUnsupportedURI, "invalid s3 bucket name", nil)
	}
	key := strings.TrimPrefix(u.Path, "/")
	return s3ParsedURI{
		bucket:         bucket,
		key:            key,
		rawQuery:       u.RawQuery,
		explicitPrefix: key == "" || strings.HasSuffix(key, "/"),
	}, nil
}

func buildS3ObjectURLFromKey(snap *s3ConfigSnapshot, bucket, key, rawQuery string) (string, error) {
	if snap == nil || snap.endpointURL == nil {
		return "", ErrEngineClosed
	}
	target := *snap.endpointURL
	basePath := strings.TrimRight(target.Path, "/")
	if snap.usePathStyle {
		target.Path = basePath + "/" + bucket + "/" + key
	} else {
		target.Host = bucket + "." + target.Host
		target.Path = basePath + "/" + key
	}
	target.RawPath = ""
	target.RawQuery = normalizeAWSQuery(rawQuery)
	return target.String(), nil
}

func buildListObjectsURL(snap *s3ConfigSnapshot, bucket, prefix, continuationToken string, maxKeys int) (string, error) {
	if snap == nil || snap.endpointURL == nil {
		return "", ErrEngineClosed
	}
	if !isValidS3BucketName(bucket) {
		return "", wrapRedactedErr(ErrUnsupportedURI, "invalid s3 bucket name", nil)
	}
	target := *snap.endpointURL
	basePath := strings.TrimRight(target.Path, "/")
	if snap.usePathStyle {
		target.Path = basePath + "/" + bucket
	} else {
		target.Host = bucket + "." + target.Host
		target.Path = basePath + "/"
	}
	target.RawPath = ""

	type kv struct {
		k string
		v string
	}
	params := []kv{
		{k: "list-type", v: "2"},
	}
	if continuationToken != "" {
		params = append(params, kv{k: "continuation-token", v: continuationToken})
	}
	if maxKeys > 0 {
		params = append(params, kv{k: "max-keys", v: strconv.Itoa(maxKeys)})
	}
	if prefix != "" {
		params = append(params, kv{k: "prefix", v: prefix})
	}
	encoded := make([]kv, len(params))
	for i, p := range params {
		encoded[i] = kv{
			k: awsURIEncode(p.k, true),
			v: awsURIEncode(p.v, true),
		}
	}
	slices.SortFunc(encoded, func(a, b kv) int {
		if c := cmp.Compare(a.k, b.k); c != 0 {
			return c
		}
		return cmp.Compare(a.v, b.v)
	})
	parts := make([]string, len(encoded))
	for i, p := range encoded {
		parts[i] = p.k + "=" + p.v
	}
	target.RawQuery = strings.Join(parts, "&")
	return target.String(), nil
}

func s3SuggestedRoot(bucket, prefix string) string {
	trimmed := strings.Trim(prefix, "/")
	if trimmed != "" {
		if idx := strings.LastIndexByte(trimmed, '/'); idx >= 0 {
			trimmed = trimmed[idx+1:]
		}
		if base := extractUntrustedBase(trimmed); base != "" {
			return base
		}
	}
	return bucket
}

func (e *S3Engine) runPrefixTransfer(
	ctx context.Context,
	snap *s3ConfigSnapshot,
	s *Session,
	client *http.Client,
	bucket, prefix string,
	opts option.EffectiveTaskOptions,
) error {
	entries, err := e.listObjectsV2All(ctx, snap, client, bucket, prefix, opts)
	if err != nil {
		return err
	}
	suggestedRoot := s3SuggestedRoot(bucket, prefix)
	return s.runRecursivePlan(ctx, suggestedRoot, entries, e.newSliceWorkerFactory(snap, client, s, bucket, ""))
}

type s3ListedObject struct {
	key          string
	size         int64
	etag         string
	lastModified string
}

type s3ListPage struct {
	isTruncated bool
	nextToken   string
	objects     []s3ListedObject
	bytesRead   int64
}

func (e *S3Engine) probePrefixExists(
	ctx context.Context,
	snap *s3ConfigSnapshot,
	client *http.Client,
	bucket, prefix string,
	opts option.EffectiveTaskOptions,
) (bool, error) {
	page, err := e.listObjectsV2Page(ctx, snap, client, bucket, prefix, "", 1, opts, e.base.MaxListingBytes)
	if err != nil {
		return false, err
	}
	return len(page.objects) > 0 || page.isTruncated, nil
}

func (e *S3Engine) listObjectsV2All(
	ctx context.Context,
	snap *s3ConfigSnapshot,
	client *http.Client,
	bucket, prefix string,
	opts option.EffectiveTaskOptions,
) ([]remoteListedEntry, error) {
	maxListingBytes := e.base.MaxListingBytes
	maxDepth := e.base.MaxRecursiveDepth
	maxFiles := e.base.MaxRecursiveFiles

	var (
		entries    []remoteListedEntry
		totalBytes int64
		token      string
	)
	seenTokens := make(map[string]struct{})
	seenKeys := make(map[string]struct{})

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remaining := maxListingBytes - totalBytes
		if remaining < 0 {
			return nil, wrapRedactedErr(ErrRecursiveLimitExceeded, "S3 ListObjectsV2 exceeded listing byte limit", nil)
		}
		page, err := e.listObjectsV2Page(ctx, snap, client, bucket, prefix, token, 0, opts, remaining)
		if err != nil {
			return nil, err
		}
		totalBytes += page.bytesRead

		entries, err = appendS3ListedEntries(entries, page.objects, prefix, maxDepth, maxFiles, seenKeys)
		if err != nil {
			return nil, err
		}

		if !page.isTruncated {
			break
		}
		if page.nextToken == "" {
			return nil, wrapRedactedErr(ErrProtocol, "S3 ListObjectsV2 truncated response missing NextContinuationToken", nil)
		}
		if _, dup := seenTokens[page.nextToken]; dup {
			return nil, wrapRedactedErr(ErrProtocol, "S3 ListObjectsV2 repeated NextContinuationToken", nil)
		}
		seenTokens[page.nextToken] = struct{}{}
		token = page.nextToken
	}

	if len(entries) == 0 {
		return nil, wrapRedactedErr(ErrRemoteNotFound, fmt.Sprintf("S3 prefix %s/%s contains no objects", bucket, prefix), nil)
	}
	return entries, nil
}

func appendS3ListedEntries(
	entries []remoteListedEntry,
	objects []s3ListedObject,
	prefix string,
	maxDepth, maxFiles int,
	seenKeys map[string]struct{},
) ([]remoteListedEntry, error) {
	for _, obj := range objects {
		if strings.HasSuffix(obj.key, "/") && obj.size == 0 {
			continue
		}
		if !strings.HasPrefix(obj.key, prefix) {
			return nil, wrapRedactedErr(ErrProtocol, "S3 ListObjectsV2 returned key outside requested prefix", nil)
		}
		if _, dup := seenKeys[obj.key]; dup {
			continue
		}
		rel := strings.TrimPrefix(obj.key, prefix)
		if rel == "" {
			if obj.size == 0 {
				continue
			}
			return nil, wrapRedactedErr(ErrProtocol, "S3 ListObjectsV2 returned empty relative key", nil)
		}
		relSegs := strings.Split(rel, "/")
		if maxDepth > 0 && len(relSegs)-1 > maxDepth {
			return nil, wrapRedactedErr(ErrRecursiveLimitExceeded, fmt.Sprintf("S3 prefix depth %d exceeds limit %d", len(relSegs)-1, maxDepth), nil)
		}
		if maxFiles > 0 && len(entries) >= maxFiles {
			return nil, wrapRedactedErr(ErrRecursiveLimitExceeded, fmt.Sprintf("S3 prefix object count exceeds limit %d", maxFiles), nil)
		}
		seenKeys[obj.key] = struct{}{}
		entries = append(entries, remoteListedEntry{
			RelSegments:  relSegs,
			RemoteKey:    obj.key,
			Size:         obj.size,
			ETag:         obj.etag,
			LastModified: obj.lastModified,
			AcceptRanges: obj.size > 0,
		})
	}
	return entries, nil
}

func (e *S3Engine) listObjectsV2Page(
	ctx context.Context,
	snap *s3ConfigSnapshot,
	client *http.Client,
	bucket, prefix, continuationToken string,
	maxKeys int,
	opts option.EffectiveTaskOptions,
	maxBytes int64,
) (s3ListPage, error) {
	listURL, err := buildListObjectsURL(snap, bucket, prefix, continuationToken, maxKeys)
	if err != nil {
		return s3ListPage{}, err
	}
	pageCtx, cancel := withBoundedTimeout(ctx, requestTimeoutFor(opts))
	defer cancel()

	req, err := http.NewRequestWithContext(pageCtx, http.MethodGet, listURL, nil)
	if err != nil {
		return s3ListPage{}, wrapRedactedErr(ErrUnsupportedURI, "build S3 ListObjectsV2 request", err)
	}
	applyCustomHTTPHeaders(req, opts)
	if err := e.signRequest(snap, req); err != nil {
		return s3ListPage{}, err
	}

	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return s3ListPage{}, ctx.Err()
		}
		return s3ListPage{}, wrapRedactedErr(ErrProtocol, "S3 ListObjectsV2 "+redact.URL(listURL), err)
	}
	if resp.StatusCode != http.StatusOK {
		drainAndCloseBody(resp.Body)
		return s3ListPage{}, classifyHTTPStatusError("S3 ListObjectsV2", listURL, resp.StatusCode)
	}

	raw, err := readLimitedHTTPListingBody(ctx, resp.Body, maxBytes, "S3 ListObjectsV2")
	if err != nil {
		return s3ListPage{}, err
	}
	page, err := parseListObjectsV2XML(raw)
	if err != nil {
		return s3ListPage{}, err
	}
	page.bytesRead = int64(len(raw))
	return page, nil
}

type s3XMLContents struct {
	Key          string `xml:"Key"`
	Size         string `xml:"Size"`
	ETag         string `xml:"ETag"`
	LastModified string `xml:"LastModified"`
}

func parseListObjectsV2XML(raw []byte) (s3ListPage, error) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	root, err := nextXMLStartElement(dec)
	if err != nil {
		return s3ListPage{}, wrapRedactedErr(ErrProtocol, "parse S3 ListObjectsV2 XML", err)
	}
	if !strings.EqualFold(root.Name.Local, "ListBucketResult") {
		return s3ListPage{}, wrapRedactedErr(ErrProtocol, "unexpected S3 ListObjectsV2 root element", nil)
	}

	var page s3ListPage
	for {
		tok, tokErr := dec.Token()
		if tokErr != nil {
			return s3ListPage{}, wrapRedactedErr(ErrProtocol, "parse S3 ListObjectsV2 XML", tokErr)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if err := decodeS3ListElement(dec, &t, &page); err != nil {
				return s3ListPage{}, err
			}
		case xml.EndElement:
			return page, nil
		}
	}
}

func decodeS3ListElement(dec *xml.Decoder, se *xml.StartElement, page *s3ListPage) error {
	switch strings.ToLower(se.Name.Local) {
	case "istruncated":
		var val string
		if err := dec.DecodeElement(&val, se); err != nil {
			return wrapRedactedErr(ErrProtocol, "parse S3 IsTruncated", err)
		}
		switch strings.ToLower(strings.TrimSpace(val)) {
		case "true":
			page.isTruncated = true
		case "false", "":
			page.isTruncated = false
		default:
			return wrapRedactedErr(ErrProtocol, "invalid S3 IsTruncated value", nil)
		}
		return nil
	case "nextcontinuationtoken":
		var val string
		if err := dec.DecodeElement(&val, se); err != nil {
			return wrapRedactedErr(ErrProtocol, "parse S3 NextContinuationToken", err)
		}
		page.nextToken = strings.TrimSpace(val)
		return nil
	case "contents":
		var item s3XMLContents
		if err := dec.DecodeElement(&item, se); err != nil {
			return wrapRedactedErr(ErrProtocol, "parse S3 Contents element", err)
		}
		size, pErr := strconv.ParseInt(strings.TrimSpace(item.Size), 10, 64)
		if pErr != nil || size < 0 {
			return wrapRedactedErr(ErrProtocol, "invalid S3 object Size in listing", pErr)
		}
		page.objects = append(page.objects, s3ListedObject{
			key:          item.Key,
			size:         size,
			etag:         strings.TrimSpace(item.ETag),
			lastModified: normalizeS3LastModified(item.LastModified),
		})
		return nil
	default:
		if err := dec.Skip(); err != nil {
			return wrapRedactedErr(ErrProtocol, "skip S3 ListObjectsV2 element", err)
		}
		return nil
	}
}

func nextXMLStartElement(dec *xml.Decoder) (xml.StartElement, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			return xml.StartElement{}, err
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se, nil
		}
	}
}

func normalizeS3LastModified(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if ts, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return ts.UTC().Format(http.TimeFormat)
	}
	if ts, err := http.ParseTime(trimmed); err == nil {
		return ts.UTC().Format(http.TimeFormat)
	}
	return ""
}

func readLimitedHTTPListingBody(ctx context.Context, body io.ReadCloser, remaining int64, op string) ([]byte, error) {
	defer func() { _ = body.Close() }()
	if remaining < 0 {
		return nil, wrapRedactedErr(ErrRecursiveLimitExceeded, op+" exceeded listing byte limit", nil)
	}
	limit := remaining + 1
	if remaining == math.MaxInt64 {
		limit = math.MaxInt64
	}
	data, err := io.ReadAll(io.LimitReader(body, limit))
	if err != nil {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, wrapRedactedErr(ErrProtocol, op+" read listing body", err)
	}
	if int64(len(data)) > remaining {
		return nil, wrapRedactedErr(ErrRecursiveLimitExceeded, op+" exceeded listing byte limit", nil)
	}
	return data, nil
}

func shouldUseHTTPRangePlan(
	prior task.TaskProgress,
	meta remoteResource,
	opts option.EffectiveTaskOptions,
	maxWorkersCap int,
) bool {
	if !meta.AcceptRanges || meta.TotalLength <= 0 {
		return false
	}
	covered, reset := computeInitialResumeRanges(prior, meta, opts.Continue)
	if !reset && len(covered) > 0 {
		if len(covered) > 1 || covered[0].Start != 0 {
			return true
		}
		remaining := meta.TotalLength - covered[0].End
		return computeWorkerCount(opts, maxWorkersCap) > 1 && remaining >= effectiveMinSplitSize(opts)
	}
	return computeWorkerCount(opts, maxWorkersCap) > 1 && meta.TotalLength >= effectiveMinSplitSize(opts)
}

type s3SliceWorker struct {
	eng      *S3Engine
	snap     *s3ConfigSnapshot
	client   *http.Client
	sess     *Session
	bucket   string
	rawQuery string
}

func (e *S3Engine) newSliceWorkerFactory(
	snap *s3ConfigSnapshot,
	client *http.Client,
	sess *Session,
	bucket, rawQuery string,
) workerFactory {
	return func(_ context.Context, _ int) (sliceWorker, error) {
		return &s3SliceWorker{
			eng:      e,
			snap:     snap,
			client:   client,
			sess:     sess,
			bucket:   bucket,
			rawQuery: rawQuery,
		}, nil
	}
}

func (w *s3SliceWorker) FetchSlice(ctx context.Context, file *transferFileItem, sl *rangeSlice, write sliceWriteFunc) error {
	reqStart := max(sl.start, sl.readCursor.Load())
	reqEnd := sl.end.Load()
	if reqStart >= reqEnd {
		return nil
	}
	objectURL, err := buildS3ObjectURLFromKey(w.snap, w.bucket, file.RemoteKey, w.rawQuery)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, objectURL, nil)
	if err != nil {
		return wrapRedactedErr(ErrUnsupportedURI, "build S3 GET request", err)
	}
	applyCustomHTTPHeaders(req, w.sess.currentOptions())
	sentRange, sentIfRange := applyHTTPRangeHeaders(req, file, reqStart, reqEnd, true)
	if err := w.eng.signRequest(w.snap, req); err != nil {
		return err
	}

	resp, err := w.client.Do(req)
	if err != nil {
		return classifyHTTPDoError(ctx, "S3 GET", objectURL, err)
	}
	return streamHTTPBoundedSlice(ctx, resp, file, sl, httpSliceExpect{
		Op:          "S3 GET",
		TargetURL:   objectURL,
		ReqStart:    reqStart,
		ReqEnd:      reqEnd,
		SentRange:   sentRange,
		SentIfRange: sentIfRange,
		Clock:       w.eng.base.Clock,
	}, write)
}

func (w *s3SliceWorker) Close() error {
	return nil
}
