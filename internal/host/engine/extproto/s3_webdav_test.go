package extproto

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

const testHTTPTimeStr = "Tue, 21 Oct 2025 07:28:00 GMT"
const testISO8601TimeStr = "2025-10-21T07:28:00.000Z"

func s3davConcurrentRangeOpts(split int, minSplitBytes int64) option.EffectiveTaskOptions {
	opts := defaultTestOpts()
	opts.Split = split
	opts.MaxConnectionPerServer = split
	bs, err := option.NewByteSize(minSplitBytes)
	if err != nil {
		panic(err)
	}
	opts.MinSplitSize = bs
	opts.MaxTries = 5
	opts.RetryWait = algebraic.FromStdDuration(time.Millisecond)
	return opts
}

func s3davSeedNonContiguousPartialFile(
	t *testing.T,
	fs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	relPath string,
	payload []byte,
	ranges []interval.Range,
	etag string,
) (pathalg.LocalRootedDest, task.TaskProgress) {
	t.Helper()
	dest, err := pathalg.ParseLocalRootedDestFor(relPath, fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", relPath, err)
	}
	partDest, err := dest.WithSuffix(DefaultPartSuffix)
	if err != nil {
		t.Fatalf("WithSuffix: %v", err)
	}
	if err := fs.EnsureRoot(dir, defaultDirPerm); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	raf, err := fs.OpenRandomAccess(dir, partDest, 0o644)
	if err != nil {
		t.Fatalf("OpenRandomAccess: %v", err)
	}
	for _, r := range ranges {
		if _, err := raf.WriteAt(payload[r.Start:r.End], r.Start); err != nil {
			_ = raf.Close()
			t.Fatalf("WriteAt[%d:%d]: %v", r.Start, r.End, err)
		}
	}
	if err := errors.Join(raf.Sync(), raf.Close()); err != nil {
		t.Fatalf("Sync/Close: %v", err)
	}
	segs, err := interval.New(ranges...)
	if err != nil {
		t.Fatalf("interval.New: %v", err)
	}
	return dest, task.TaskProgress{
		TotalLength:     int64(len(payload)),
		CompletedLength: segs.TotalCovered(),
		Segments:        segs,
		ETag:            etag,
		AcceptRanges:    true,
	}
}

type s3davDurabilityTracker struct {
	inner      ports.DiskSinkFactory
	mu         sync.Mutex
	durableSum int64
	syncCalls  int64
	flushCalls int64
}

func (f *s3davDurabilityTracker) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	st := &s3davTrackedSinkState{}
	wrappedCfg := cfg
	wrappedCfg.OnAckFlushed = func(offset, length int64) {
		st.mu.Lock()
		st.flushed.addFlushed(offset, length)
		st.mu.Unlock()
		if cfg.OnAckFlushed != nil {
			cfg.OnAckFlushed(offset, length)
		}
	}
	innerSink, err := f.inner.OpenSink(ctx, wrappedCfg)
	if err != nil {
		return nil, err
	}
	return &s3davTrackedMultiSink{DiskSink: innerSink, factory: f, state: st}, nil
}

func (f *s3davDurabilityTracker) totalDurable() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.durableSum
}

func (f *s3davDurabilityTracker) stats() (syncs, flushes int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.syncCalls, f.flushCalls
}

type s3davTrackedSinkState struct {
	mu      sync.Mutex
	flushed ackRangeTracker
	durable ackRangeTracker
}

type s3davTrackedMultiSink struct {
	ports.DiskSink
	factory *s3davDurabilityTracker
	state   *s3davTrackedSinkState
}

func (s *s3davTrackedMultiSink) Sync(ctx context.Context) error {
	s.state.mu.Lock()
	snap := slices.Clone(s.state.flushed.ranges)
	s.state.mu.Unlock()
	if err := s.DiskSink.Sync(ctx); err != nil {
		return err
	}
	s.commit(snap, false)
	return nil
}

func (s *s3davTrackedMultiSink) FlushAndSync(ctx context.Context) error {
	if err := s.DiskSink.FlushAndSync(ctx); err != nil {
		return err
	}
	s.state.mu.Lock()
	snap := slices.Clone(s.state.flushed.ranges)
	s.state.mu.Unlock()
	s.commit(snap, true)
	return nil
}

func (s *s3davTrackedMultiSink) commit(ranges []interval.Range, isFlush bool) {
	s.state.mu.Lock()
	before := s.state.durable.totalCovered()
	s.state.durable.addRanges(ranges)
	after := s.state.durable.totalCovered()
	s.state.mu.Unlock()

	delta := after - before
	s.factory.mu.Lock()
	s.factory.durableSum += delta
	if isFlush {
		s.factory.flushCalls++
	} else {
		s.factory.syncCalls++
	}
	s.factory.mu.Unlock()
}

func serveBoundedHTTPPayload(
	w http.ResponseWriter,
	r *http.Request,
	data []byte,
	etag, lastMod string,
	rejectRange bool,
	useIfRange bool,
	gate *s3davConcurrencyBarrier,
) {
	if gate != nil {
		gate.enter(r.Context())
		defer gate.leave()
	}

	w.Header().Set("ETag", etag)
	w.Header().Set("Last-Modified", lastMod)
	if !rejectRange {
		w.Header().Set("Accept-Ranges", "bytes")
	}

	rangeHdr := r.Header.Get("Range")
	if !rejectRange && strings.HasPrefix(rangeHdr, "bytes=") {
		if useIfRange {
			if ir := strings.TrimSpace(r.Header.Get("If-Range")); ir != "" && ir != etag && ir != lastMod {
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(data)
				return
			}
		}
		start, endInc, rErr := parseTestByteRange(rangeHdr, int64(len(data)))
		if rErr != nil {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		slice := data[start : endInc+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, endInc, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		s3davWriteChunkedForTest(r.Context(), w, slice)
		return
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	s3davWriteChunkedForTest(r.Context(), w, data)
}

func parseTestByteRange(hdr string, total int64) (start, endInc int64, err error) {
	if total <= 0 {
		return 0, 0, fmt.Errorf("empty resource")
	}
	spec := strings.TrimPrefix(hdr, "bytes=")
	startStr, endStr, found := strings.Cut(spec, "-")
	if !found {
		return 0, 0, fmt.Errorf("missing range dash")
	}
	start, err = strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil || start < 0 || start >= total {
		return 0, 0, fmt.Errorf("invalid range start")
	}
	endInc = total - 1
	if strings.TrimSpace(endStr) != "" {
		parsedEnd, pErr := strconv.ParseInt(strings.TrimSpace(endStr), 10, 64)
		if pErr != nil || parsedEnd < start {
			return 0, 0, fmt.Errorf("invalid range end")
		}
		endInc = min(parsedEnd, total-1)
	}
	return start, endInc, nil
}

func s3davWriteChunkedForTest(ctx context.Context, w http.ResponseWriter, data []byte) {
	flusher, _ := w.(http.Flusher)
	const step = 16 * kiB
	for len(data) > 0 {
		if ctx.Err() != nil {
			return
		}
		n := min(len(data), step)
		if _, err := w.Write(data[:n]); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		data = data[n:]
	}
}

type s3davConcurrencyBarrier struct {
	target   int32
	inFlight atomic.Int32
	peak     atomic.Int32
	once     sync.Once
	reached  chan struct{}
}

func newS3DAVConcurrencyBarrier(target int32) *s3davConcurrencyBarrier {
	return &s3davConcurrencyBarrier{
		target:  target,
		reached: make(chan struct{}),
	}
}

func (b *s3davConcurrencyBarrier) enter(ctx context.Context) {
	cur := b.inFlight.Add(1)
	for {
		prev := b.peak.Load()
		if cur <= prev || b.peak.CompareAndSwap(prev, cur) {
			break
		}
	}
	if cur >= b.target {
		b.once.Do(func() { close(b.reached) })
		return
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case <-b.reached:
	case <-timer.C:
	case <-ctx.Done():
	}
}

func (b *s3davConcurrencyBarrier) leave() {
	b.inFlight.Add(-1)
}

func (b *s3davConcurrencyBarrier) peakObserved() int32 {
	return b.peak.Load()
}

func s3davPayloadETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

// --- Extended S3 test server ---

type extS3Server struct {
	srv         *httptest.Server
	accessKeyID string
	secretKey   string
	region      string
	bucket      string
	virtualHost bool

	mu               sync.Mutex
	objects          map[string][]byte // key (without leading slash) -> payload
	etags            map[string]string
	pageSize         int
	rejectRange      bool
	transientSeq     []int
	mutateETagAfter  int
	rawListOverride  func(r *http.Request) (int, string, bool)
	gate             *s3davConcurrencyBarrier
	verifiedCount    int
	headHits         int
	listHits         int
	getHits          int
	getByKey         map[string]int
	seenRangeHeaders []string
	seenListQueries  []string
}

func startExtS3Server(t *testing.T, bucket, accessKey, secretKey, region string, objects map[string][]byte) *extS3Server {
	t.Helper()
	etags := make(map[string]string, len(objects))
	for k, v := range objects {
		etags[k] = s3davPayloadETag(v)
	}
	m := &extS3Server{
		accessKeyID: accessKey,
		secretKey:   secretKey,
		region:      region,
		bucket:      bucket,
		objects:     objects,
		etags:       etags,
		getByKey:    make(map[string]int),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	return m
}

func (m *extS3Server) Close() {
	m.srv.Client().CloseIdleConnections()
	m.srv.Close()
}

func (m *extS3Server) URL() string { return m.srv.URL }

func (m *extS3Server) handle(w http.ResponseWriter, r *http.Request) {
	verifier := &mockS3Server{
		accessKeyID: m.accessKeyID,
		secretKey:   m.secretKey,
		region:      m.region,
	}
	if err := verifier.verifyAWSv4(r); err != nil {
		http.Error(w, "SignatureDoesNotMatch: "+err.Error(), http.StatusForbidden)
		return
	}
	m.mu.Lock()
	m.verifiedCount++
	m.mu.Unlock()

	if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
		m.handleListV2(w, r)
		return
	}

	key, ok := m.extractObjectKey(r)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	m.mu.Lock()
	data, exists := m.objects[key]
	etag := m.etags[key]
	rejectRange := m.rejectRange
	gate := m.gate
	if r.Method == http.MethodHead {
		m.headHits++
	}
	m.mu.Unlock()

	if !exists {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", testHTTPTimeStr)
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		return
	}

	m.mu.Lock()
	m.getHits++
	m.getByKey[key]++
	if rh := r.Header.Get("Range"); rh != "" {
		m.seenRangeHeaders = append(m.seenRangeHeaders, rh)
	}
	var injectedStatus int
	if len(m.transientSeq) > 0 {
		injectedStatus = m.transientSeq[0]
		m.transientSeq = m.transientSeq[1:]
	}
	if m.mutateETagAfter > 0 && m.getHits > m.mutateETagAfter {
		etag = `"mutated-etag-v2"`
		m.etags[key] = etag
	}
	m.mu.Unlock()

	if injectedStatus != 0 {
		if injectedStatus == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "0")
		}
		w.WriteHeader(injectedStatus)
		return
	}
	if im := r.Header.Get("If-Match"); im != "" && im != etag {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	serveBoundedHTTPPayload(w, r, data, etag, testHTTPTimeStr, rejectRange, false, gate)
}

func (m *extS3Server) extractObjectKey(r *http.Request) (string, bool) {
	if m.virtualHost {
		if !strings.HasPrefix(strings.ToLower(r.Host), strings.ToLower(m.bucket)+".") {
			return "", false
		}
		return strings.TrimPrefix(r.URL.Path, "/"), true
	}
	prefix := "/" + m.bucket + "/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		return "", false
	}
	return strings.TrimPrefix(r.URL.Path, prefix), true
}

func (m *extS3Server) handleListV2(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.listHits++
	m.seenListQueries = append(m.seenListQueries, r.URL.RawQuery)
	override := m.rawListOverride
	pageSize := m.pageSize
	m.mu.Unlock()

	if override != nil {
		if status, body, handled := override(r); handled {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}
	}

	if !m.matchesListEndpoint(r) {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	prefix := parseRawAWSQueryParam(r.URL.RawQuery, "prefix")
	token := parseRawAWSQueryParam(r.URL.RawQuery, "continuation-token")
	maxKeys := resolveEffectiveListPageSize(pageSize, parseRawAWSQueryParam(r.URL.RawQuery, "max-keys"))

	m.mu.Lock()
	xmlBody, listErr := m.renderListV2XML(prefix, token, maxKeys)
	m.mu.Unlock()
	if listErr != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, xmlBody)
}

func (m *extS3Server) matchesListEndpoint(r *http.Request) bool {
	if m.virtualHost {
		return strings.HasPrefix(strings.ToLower(r.Host), strings.ToLower(m.bucket)+".") && r.URL.Path == "/"
	}
	return r.URL.Path == "/"+m.bucket || r.URL.Path == "/"+m.bucket+"/"
}

func resolveEffectiveListPageSize(pageSize int, maxKeysStr string) int {
	maxKeys := pageSize
	if maxKeysStr == "" {
		return maxKeys
	}
	if n, err := strconv.Atoi(maxKeysStr); err == nil && n > 0 {
		if maxKeys <= 0 || n < maxKeys {
			return n
		}
	}
	return maxKeys
}

func (m *extS3Server) renderListV2XML(prefix, token string, maxKeys int) (string, error) {
	keys := make([]string, 0, len(m.objects))
	for k := range m.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	startIdx, err := decodeListTestToken(token, len(keys))
	if err != nil {
		return "", err
	}
	endIdx := len(keys)
	truncated := false
	nextToken := ""
	if maxKeys > 0 && startIdx+maxKeys < len(keys) {
		endIdx = startIdx + maxKeys
		truncated = true
		nextToken = base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("tok+/=%d", endIdx)))
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
	b.WriteString("<Name>")
	_ = xml.EscapeText(&b, []byte(m.bucket))
	b.WriteString("</Name><Prefix>")
	_ = xml.EscapeText(&b, []byte(prefix))
	b.WriteString("</Prefix>")
	fmt.Fprintf(&b, "<IsTruncated>%t</IsTruncated>", truncated)
	if nextToken != "" {
		b.WriteString("<NextContinuationToken>")
		_ = xml.EscapeText(&b, []byte(nextToken))
		b.WriteString("</NextContinuationToken>")
	}
	for _, k := range keys[startIdx:endIdx] {
		data := m.objects[k]
		etag := m.etags[k]
		b.WriteString("<Contents><Key>")
		_ = xml.EscapeText(&b, []byte(k))
		b.WriteString("</Key><LastModified>")
		b.WriteString(testISO8601TimeStr)
		b.WriteString("</LastModified><ETag>")
		_ = xml.EscapeText(&b, []byte(etag))
		fmt.Fprintf(&b, "</ETag><Size>%d</Size></Contents>", len(data))
	}
	b.WriteString("</ListBucketResult>")
	return b.String(), nil
}

func decodeListTestToken(token string, keyCount int) (int, error) {
	if token == "" {
		return 0, nil
	}
	rawTok, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		return 0, err
	}
	tokIdxStr := strings.TrimPrefix(string(rawTok), "tok+/=")
	idx, err := strconv.Atoi(tokIdxStr)
	if err != nil || idx < 0 || idx > keyCount {
		return 0, fmt.Errorf("invalid token index")
	}
	return idx, nil
}

func parseRawAWSQueryParam(rawQuery, name string) string {
	for _, pair := range strings.Split(rawQuery, "&") {
		if pair == "" {
			continue
		}
		k, v, _ := strings.Cut(pair, "=")
		dk, err := url.PathUnescape(k)
		if err != nil {
			dk = k
		}
		if dk != name {
			continue
		}
		dv, err := url.PathUnescape(v)
		if err != nil {
			return v
		}
		return dv
	}
	return ""
}

// --- Extended WebDAV test server ---

type extWebDAVServer struct {
	srv  *httptest.Server
	user string
	pass string

	mu               sync.Mutex
	dirs             map[string]struct{} // canonical trailing-slash paths, e.g. "/dav/root/"
	files            map[string][]byte   // canonical decoded path -> payload
	etags            map[string]string
	headMode         string // "normal" | "redirect_dir" | "disallow_dir" | "zero_dir"
	selfNoSlash      bool
	dupChildCol      bool
	injectExtraHrefs map[string][]string // dirPath -> extra raw <D:response> XML snippets
	redirects        map[string]string   // path -> redirect location
	rawPropOverride  func(r *http.Request) (int, string, bool)
	rejectRange      bool
	transientSeq     []int
	mutateETagAfter  int
	gate             *s3davConcurrencyBarrier
	getHits          int
	getByPath        map[string]int
	seenRangeHeaders []string
}

func startExtWebDAVServer(t *testing.T, user, pass string, files map[string][]byte, extraDirs ...string) *extWebDAVServer {
	t.Helper()
	dirs := map[string]struct{}{"/": {}}
	etags := make(map[string]string, len(files))
	for p, data := range files {
		etags[p] = s3davPayloadETag(data)
		parts := strings.Split(strings.Trim(p, "/"), "/")
		var cur strings.Builder
		cur.WriteByte('/')
		for _, seg := range parts[:len(parts)-1] {
			cur.WriteString(seg)
			cur.WriteByte('/')
			dirs[cur.String()] = struct{}{}
		}
	}
	for _, d := range extraDirs {
		if !strings.HasSuffix(d, "/") {
			d += "/"
		}
		dirs[d] = struct{}{}
	}
	m := &extWebDAVServer{
		user:             user,
		pass:             pass,
		dirs:             dirs,
		files:            files,
		etags:            etags,
		headMode:         "normal",
		injectExtraHrefs: make(map[string][]string),
		redirects:        make(map[string]string),
		getByPath:        make(map[string]int),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	return m
}

func (m *extWebDAVServer) Close() {
	m.srv.Client().CloseIdleConnections()
	m.srv.Close()
}

func (m *extWebDAVServer) HostPort() string {
	return strings.TrimPrefix(m.srv.URL, "http://")
}

func (m *extWebDAVServer) handle(w http.ResponseWriter, r *http.Request) {
	if m.user != "" || m.pass != "" {
		u, p, ok := r.BasicAuth()
		if !ok || u != m.user || p != m.pass {
			w.Header().Set("WWW-Authenticate", `Basic realm="ext-webdav"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}

	m.mu.Lock()
	if loc, hasRedir := m.redirects[r.URL.Path]; hasRedir {
		m.mu.Unlock()
		http.Redirect(w, r, loc, http.StatusMovedPermanently)
		return
	}
	m.mu.Unlock()

	switch r.Method {
	case http.MethodHead:
		m.handleHead(w, r)
	case "PROPFIND":
		m.handlePropfind(w, r)
	case http.MethodGet:
		m.handleGet(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (m *extWebDAVServer) handleHead(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	data, isFile := m.files[r.URL.Path]
	etag := m.etags[r.URL.Path]
	dirKey := r.URL.Path
	if !strings.HasSuffix(dirKey, "/") {
		dirKey += "/"
	}
	_, isDir := m.dirs[dirKey]
	mode := m.headMode
	m.mu.Unlock()

	if isFile {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", testHTTPTimeStr)
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		return
	}
	if isDir {
		switch mode {
		case "redirect_dir":
			if !strings.HasSuffix(r.URL.Path, "/") {
				http.Redirect(w, r, encodeDAVPath(dirKey), http.StatusMovedPermanently)
				return
			}
			w.WriteHeader(http.StatusForbidden)
			return
		case "disallow_dir":
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		default:
			w.Header().Set("Content-Length", "0")
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

func (m *extWebDAVServer) handlePropfind(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	override := m.rawPropOverride
	m.mu.Unlock()
	if override != nil {
		if status, body, handled := override(r); handled {
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}
	}

	depth := strings.TrimSpace(r.Header.Get("Depth"))
	m.mu.Lock()
	defer m.mu.Unlock()

	if data, isFile := m.files[r.URL.Path]; isFile {
		etag := m.etags[r.URL.Path]
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`+
			davFileResponseXML(encodeDAVPath(r.URL.Path), len(data), etag)+
			`</D:multistatus>`)
		return
	}

	dirKey := r.URL.Path
	if !strings.HasSuffix(dirKey, "/") {
		dirKey += "/"
	}
	if _, isDir := m.dirs[dirKey]; !isDir {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	body := m.renderDAVDirMultistatusLocked(dirKey, depth)
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, body)
}

func (m *extWebDAVServer) renderDAVDirMultistatusLocked(dirKey, depth string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
	selfHref := encodeDAVPath(dirKey)
	if m.selfNoSlash && dirKey != "/" {
		selfHref = strings.TrimSuffix(selfHref, "/")
	}
	b.WriteString(davDirResponseXML(selfHref))
	if depth == "1" {
		m.appendDAVDirChildrenLocked(&b, dirKey)
	}
	b.WriteString(`</D:multistatus>`)
	return b.String()
}

func (m *extWebDAVServer) appendDAVDirChildrenLocked(b *strings.Builder, dirKey string) {
	childDirs := make([]string, 0)
	for d := range m.dirs {
		if isDirectDAVChildDir(dirKey, d) {
			childDirs = append(childDirs, d)
		}
	}
	slices.Sort(childDirs)
	for _, d := range childDirs {
		b.WriteString(davDirResponseXML(encodeDAVPath(d)))
		if m.dupChildCol {
			b.WriteString(davDirResponseXML(strings.TrimSuffix(encodeDAVPath(d), "/")))
		}
	}
	childFiles := make([]string, 0)
	for fp := range m.files {
		if isDirectDAVChildFile(dirKey, fp) {
			childFiles = append(childFiles, fp)
		}
	}
	slices.Sort(childFiles)
	for _, fp := range childFiles {
		b.WriteString(davFileResponseXML(encodeDAVPath(fp), len(m.files[fp]), m.etags[fp]))
	}
	for _, rawResp := range m.injectExtraHrefs[dirKey] {
		b.WriteString(rawResp)
	}
}

func (m *extWebDAVServer) handleGet(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	data, ok := m.files[r.URL.Path]
	if !ok {
		m.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}
	etag := m.etags[r.URL.Path]
	rejectRange := m.rejectRange
	gate := m.gate
	m.getHits++
	m.getByPath[r.URL.Path]++
	if rh := r.Header.Get("Range"); rh != "" {
		m.seenRangeHeaders = append(m.seenRangeHeaders, rh)
	}
	var injectedStatus int
	if len(m.transientSeq) > 0 {
		injectedStatus = m.transientSeq[0]
		m.transientSeq = m.transientSeq[1:]
	}
	if m.mutateETagAfter > 0 && m.getHits > m.mutateETagAfter {
		etag = `"dav-mutated-v2"`
		m.etags[r.URL.Path] = etag
	}
	m.mu.Unlock()

	if injectedStatus != 0 {
		if injectedStatus == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "0")
		}
		w.WriteHeader(injectedStatus)
		return
	}
	serveBoundedHTTPPayload(w, r, data, etag, testHTTPTimeStr, rejectRange, true, gate)
}

func encodeDAVPath(p string) string {
	u := &url.URL{Path: p}
	return u.EscapedPath()
}

func isDirectDAVChildDir(parent, candidate string) bool {
	if candidate == parent || !strings.HasPrefix(candidate, parent) {
		return false
	}
	rel := strings.TrimSuffix(strings.TrimPrefix(candidate, parent), "/")
	return rel != "" && !strings.Contains(rel, "/")
}

func isDirectDAVChildFile(parent, filePath string) bool {
	if !strings.HasPrefix(filePath, parent) {
		return false
	}
	rel := strings.TrimPrefix(filePath, parent)
	return rel != "" && !strings.Contains(rel, "/")
}

func davDirResponseXML(href string) string {
	return `<D:response><D:href>` + xmlEscapeStr(href) + `</D:href>` +
		`<D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype>` +
		`<D:getlastmodified>` + testHTTPTimeStr + `</D:getlastmodified></D:prop>` +
		`<D:status>HTTP/1.1 200 OK</D:status></D:propstat>` +
		`<D:propstat><D:prop><D:getcontentlength/><D:getetag/></D:prop>` +
		`<D:status>HTTP/1.1 404 Not Found</D:status></D:propstat></D:response>`
}

func davFileResponseXML(href string, size int, etag string) string {
	// Include a decoy 404 propstat claiming <collection/> to verify non-2xx propstats are ignored.
	return `<D:response><D:href>` + xmlEscapeStr(href) + `</D:href>` +
		`<D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype><D:getcontentlength>-999</D:getcontentlength></D:prop>` +
		`<D:status>HTTP/1.1 404 Not Found</D:status></D:propstat>` +
		`<D:propstat><D:prop><D:resourcetype/>` +
		`<D:getcontentlength>` + strconv.Itoa(size) + `</D:getcontentlength>` +
		`<D:getetag>` + xmlEscapeStr(etag) + `</D:getetag>` +
		`<D:getlastmodified>` + testHTTPTimeStr + `</D:getlastmodified></D:prop>` +
		`<D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`
}

func xmlEscapeStr(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

type hostRewriteRoundTripper struct {
	targetURL *url.URL
	inner     http.RoundTripper
}

func (rt *hostRewriteRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.Host = req.URL.Host
	clone.URL.Scheme = rt.targetURL.Scheme
	clone.URL.Host = rt.targetURL.Host
	return rt.inner.RoundTrip(clone)
}

// =========================================================================
// S3 Concurrency, Resume, Retry, Fallback, Durability & Recursion Tests
// =========================================================================

func TestS3_ConcurrentRangeDynamicStealingAndDurability(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(256*kiB+777, 0x41)
	wantSum := sha256.Sum256(payload)
	srv := startExtS3Server(t, "concurrent-bkt", "AKIA1", "SECRET1", "us-east-1", map[string][]byte{
		"big/payload.bin": payload,
	})
	defer srv.Close()
	gate := newS3DAVConcurrencyBarrier(2)
	srv.gate = gate

	base, dir := newTestInfra(t)
	tracker := &s3davDurabilityTracker{inner: base.SinkFactory}
	base.SinkFactory = tracker

	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        srv.URL(),
		Region:          "us-east-1",
		AccessKeyID:     "AKIA1",
		SecretAccessKey: secret.New("SECRET1"),
		UsePathStyle:    true,
		HTTPClient:      srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	var durabilityViolated atomic.Bool
	cb := newTestCallbacks()
	wrappedCB := &durabilityAssertCallbacks{
		testCallbacks: cb,
		onProgress: func(snap task.TaskProgress) {
			if snap.Segments.TotalCovered() > tracker.totalDurable() {
				durabilityViolated.Store(true)
			}
		},
	}

	opts := s3davConcurrentRangeOpts(4, 32*kiB)
	tk := makeExtTask(t, task.ProtocolS3, dir, "s3://concurrent-bkt/big/payload.bin")
	sess, err := eng.Start(context.Background(), tk, opts, wrappedCB)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if durabilityViolated.Load() {
		t.Fatal("S3 durability invariant violated: TaskProgress.Segments exceeded synced durable bytes")
	}
	if _, flushes := tracker.stats(); flushes == 0 {
		t.Fatal("expected FlushAndSync before S3 completion")
	}
	if peak := gate.peakObserved(); peak < 2 {
		t.Fatalf("expected peak concurrent S3 Range fetches >= 2, got %d", peak)
	}
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("S3 concurrent Range mismatch: size=%d (want %d), sum=%x (want %x)", gotSize, len(payload), gotSum, wantSum)
	}
}

func TestS3_NonContiguousResumeRetryETagAndFallback(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("non_contiguous_resume", testS3NonContiguousResume)
	t.Run("live_pause_and_resume", testS3LivePauseAndResume)
	t.Run("transient_503_429_retry", testS3TransientRetry)
	t.Run("etag_change_source_changed", testS3ETagSourceChanged)
	t.Run("http_200_range_fallback", testS3Range200Fallback)
}

func testS3NonContiguousResume(t *testing.T) {
	payload := makeTestPayload(256*kiB, 0x42)
	wantSum := sha256.Sum256(payload)
	srv := startExtS3Server(t, "res-bkt", "AKIA1", "SECRET1", "us-east-1", map[string][]byte{
		"file.bin": payload,
	})
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        srv.URL(),
		Region:          "us-east-1",
		AccessKeyID:     "AKIA1",
		SecretAccessKey: secret.New("SECRET1"),
		UsePathStyle:    true,
		HTTPClient:      srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	priorRanges := []interval.Range{
		{Start: 0, End: 64 * kiB},
		{Start: 128 * kiB, End: 192 * kiB},
	}
	dest, priorProg := s3davSeedNonContiguousPartialFile(t, base.FS, dir, "file.bin", payload, priorRanges, s3davPayloadETag(payload))
	tk := makeExtTask(t, task.ProtocolS3, dir, "s3://res-bkt/file.bin")
	tk.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}
	tk.Progress = priorProg

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), tk, s3davConcurrentRangeOpts(2, 64*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if meta.ResetProgress {
		t.Fatal("expected non-contiguous S3 resume without ResetProgress")
	}
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("S3 non-contiguous resume mismatch: size=%d, sum=%x", gotSize, gotSum)
	}

	srv.mu.Lock()
	ranges := slices.Clone(srv.seenRangeHeaders)
	srv.mu.Unlock()
	s3davAssertRangesOnlyCoverMissing(t, ranges, priorRanges, int64(len(payload)))
}

func s3davAssertRangesOnlyCoverMissing(t *testing.T, headers []string, alreadyCovered []interval.Range, total int64) {
	t.Helper()
	if len(headers) < 2 {
		t.Fatalf("expected >= 2 Range requests for two missing gaps, got %v", headers)
	}
	covSet, err := interval.New(alreadyCovered...)
	if err != nil {
		t.Fatalf("interval.New: %v", err)
	}
	for _, hdr := range headers {
		start, endInc, rErr := parseTestByteRange(hdr, total)
		if rErr != nil {
			t.Fatalf("invalid Range header %q: %v", hdr, rErr)
		}
		for _, c := range covSet.Ranges() {
			if start < c.End && (endInc+1) > c.Start {
				t.Fatalf("Range %q overlapped already-covered interval [%d,%d)", hdr, c.Start, c.End)
			}
		}
	}
}

func testS3LivePauseAndResume(t *testing.T) {
	payload := makeTestPayload(256*kiB, 0x46)
	wantSum := sha256.Sum256(payload)
	srv := startExtS3Server(t, "pause-bkt", "AKIA1", "SECRET1", "us-east-1", map[string][]byte{
		"stream.bin": payload,
	})
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        srv.URL(),
		Region:          "us-east-1",
		AccessKeyID:     "AKIA1",
		SecretAccessKey: secret.New("SECRET1"),
		UsePathStyle:    true,
		HTTPClient:      srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	gate := newGatedGlobalLimiter()
	if err := eng.SetGlobalDownloadLimiter(gate); err != nil {
		t.Fatalf("SetGlobalDownloadLimiter: %v", err)
	}

	opts := s3davConcurrentRangeOpts(2, 64*kiB)
	cb1 := newTestCallbacks()
	sess1, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, dir, "s3://pause-bkt/stream.bin"), opts, cb1)
	if err != nil {
		t.Fatalf("Start(1): %v", err)
	}
	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for S3 transfer to write first chunk")
	}
	if err := sess1.Pause(context.Background()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	pausedSnap, _ := sess1.Snapshot()
	if pausedSnap.CompletedLength <= 0 || pausedSnap.CompletedLength >= int64(len(payload)) {
		t.Fatalf("expected partial durable progress after Pause, got %d/%d", pausedSnap.CompletedLength, len(payload))
	}
	if pausedSnap.Segments.TotalCovered() != pausedSnap.CompletedLength {
		t.Fatalf("paused Segments coverage %d != CompletedLength %d", pausedSnap.Segments.TotalCovered(), pausedSnap.CompletedLength)
	}

	if err := eng.SetGlobalDownloadLimiter(nil); err != nil {
		t.Fatalf("SetGlobalDownloadLimiter(nil): %v", err)
	}
	close(gate.release)

	dest, err := pathalg.LocalRootedDestFromComponentsFor(base.FS.LocalPathFlavor(), "stream.bin")
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor: %v", err)
	}
	tk2 := makeExtTask(t, task.ProtocolS3, dir, "s3://pause-bkt/stream.bin")
	tk2.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}
	tk2.Progress = pausedSnap

	cb2 := newTestCallbacks()
	sess2, err := eng.Start(context.Background(), tk2, opts, cb2)
	if err != nil {
		t.Fatalf("Start(2): %v", err)
	}
	meta2 := cb2.waitDone(t, 10*time.Second)
	_ = sess2.Cancel(context.Background())

	if meta2.ResetProgress {
		t.Fatal("expected live S3 Pause->Resume without ResetProgress")
	}
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta2.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("S3 live Pause->Resume mismatch: size=%d (want %d)", gotSize, len(payload))
	}
}

func testS3TransientRetry(t *testing.T) {
	payload := makeTestPayload(128*kiB, 0x43)
	wantSum := sha256.Sum256(payload)
	srv := startExtS3Server(t, "retry-bkt", "AKIA1", "SECRET1", "us-east-1", map[string][]byte{
		"retry.bin": payload,
	})
	defer srv.Close()
	srv.transientSeq = []int{http.StatusServiceUnavailable, http.StatusTooManyRequests}

	base, dir := newTestInfra(t)
	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        srv.URL(),
		Region:          "us-east-1",
		AccessKeyID:     "AKIA1",
		SecretAccessKey: secret.New("SECRET1"),
		UsePathStyle:    true,
		HTTPClient:      srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, dir, "s3://retry-bkt/retry.bin"), s3davConcurrentRangeOpts(2, 32*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("S3 retry download mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	srv.mu.Lock()
	hits := srv.getHits
	srv.mu.Unlock()
	if hits < 3 {
		t.Fatalf("expected >= 3 GET attempts (2 transient + success), got %d", hits)
	}
}

func testS3ETagSourceChanged(t *testing.T) {
	payload := makeTestPayload(256*kiB, 0x44)
	srv := startExtS3Server(t, "etag-bkt", "AKIA1", "SECRET1", "us-east-1", map[string][]byte{
		"change.bin": payload,
	})
	defer srv.Close()
	srv.mutateETagAfter = 1
	srv.gate = newS3DAVConcurrencyBarrier(2)

	base, dir := newTestInfra(t)
	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        srv.URL(),
		Region:          "us-east-1",
		AccessKeyID:     "AKIA1",
		SecretAccessKey: secret.New("SECRET1"),
		UsePathStyle:    true,
		HTTPClient:      srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, dir, "s3://etag-bkt/change.bin"), s3davConcurrentRangeOpts(2, 32*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, gotErr := cb.waitError(t, 10*time.Second)
	_ = sess.Cancel(context.Background())
	if !errors.Is(gotErr, ports.ErrSourceChanged) {
		t.Fatalf("S3 ETag change err = %v, want ports.ErrSourceChanged", gotErr)
	}
}

func testS3Range200Fallback(t *testing.T) {
	payload := makeTestPayload(128*kiB+111, 0x45)
	wantSum := sha256.Sum256(payload)
	srv := startExtS3Server(t, "fb-bkt", "AKIA1", "SECRET1", "us-east-1", map[string][]byte{
		"norange.bin": payload,
	})
	defer srv.Close()
	srv.rejectRange = true

	base, dir := newTestInfra(t)
	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        srv.URL(),
		Region:          "us-east-1",
		AccessKeyID:     "AKIA1",
		SecretAccessKey: secret.New("SECRET1"),
		UsePathStyle:    true,
		HTTPClient:      srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, dir, "s3://fb-bkt/norange.bin"), s3davConcurrentRangeOpts(4, 32*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if meta.AcceptRanges {
		t.Fatal("expected final metadata AcceptRanges=false after 200 OK Range fallback")
	}
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("S3 200 OK fallback mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
}

func TestS3_RecursivePaginationWholeBucketAutoPrefixAndCaps(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("multi_page_continuation_and_folder_markers", testS3MultiPageAndFolderMarkers)
	t.Run("whole_bucket_virtual_hosted", testS3WholeBucketVirtualHosted)
	t.Run("auto_prefix_fallback_without_trailing_slash", testS3AutoPrefixFallback)
	t.Run("only_folder_markers_not_found", testS3OnlyFolderMarkersNotFound)
	t.Run("malformed_pagination_tokens_fail_closed", testS3MalformedPaginationFailClosed)
	t.Run("depth_files_listing_caps", testS3RecursiveCaps)
	t.Run("pause_resume_select_file_and_out", testS3RecursivePauseResumeSelectOut)
}

func testS3MultiPageAndFolderMarkers(t *testing.T) {
	files := map[string][]byte{
		"releases/v2/":                  {},
		"releases/v2/sub/":              {},
		"releases/v2/a.bin":             makeTestPayload(48*kiB+7, 0x51),
		"releases/v2/empty.txt":         {},
		"releases/v2/sub/b space+1.bin": makeTestPayload(32*kiB+3, 0x52),
		"releases/v2/sub/deep/c.bin":    makeTestPayload(64*kiB+11, 0x53),
		"releases/v2/z.bin":             makeTestPayload(16*kiB+5, 0x54),
		"other/unrelated.bin":           makeTestPayload(4*kiB, 0x55),
	}
	srv := startExtS3Server(t, "rel-bkt", "AKIA-PAGE", "SECRET-PAGE", "eu-west-1", files)
	defer srv.Close()
	srv.pageSize = 2 // forces 4 pages with ContinuationTokens containing '+', '/', '='

	base, dir := newTestInfra(t)
	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        srv.URL(),
		Region:          "eu-west-1",
		AccessKeyID:     "AKIA-PAGE",
		SecretAccessKey: secret.New("SECRET-PAGE"),
		UsePathStyle:    true,
		HTTPClient:      srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	tkMulti := makeExtTask(t, task.ProtocolS3, dir, "s3://rel-bkt/releases/v2/")
	sess, err := eng.Start(context.Background(), tkMulti, s3davConcurrentRangeOpts(4, 32*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	finalSnap, finalMetrics := sess.Snapshot()
	_ = sess.Cancel(context.Background())

	tkValidated := tkMulti.Clone()
	tkValidated.Files = meta.Files
	tkValidated.Progress = finalSnap
	if err := tkValidated.Validate(); err != nil {
		t.Fatalf("recursive S3 Task.Validate() failed: %v (files=%+v)", err, meta.Files)
	}
	if srv.listHits < 4 {
		t.Fatalf("expected >= 4 ListObjectsV2 pages, got %d", srv.listHits)
	}
	if len(meta.Files) != 5 {
		t.Fatalf("expected 5 real files (2 folder markers skipped), got %d: %+v", len(meta.Files), meta.Files)
	}
	if !strings.HasPrefix(meta.ETag, "manifest:sha256:") {
		t.Fatalf("expected manifest ETag, got %q", meta.ETag)
	}
	expectedByRel := map[string][]byte{
		"v2/a.bin":             files["releases/v2/a.bin"],
		"v2/empty.txt":         files["releases/v2/empty.txt"],
		"v2/sub/b space+1.bin": files["releases/v2/sub/b space+1.bin"],
		"v2/sub/deep/c.bin":    files["releases/v2/sub/deep/c.bin"],
		"v2/z.bin":             files["releases/v2/z.bin"],
	}
	for i, tf := range meta.Files {
		want, ok := expectedByRel[tf.RelPath.SlashPath()]
		if !ok {
			t.Fatalf("unexpected file path %q", tf.RelPath.SlashPath())
		}
		gotSum, gotSize := readPartSHA256(t, base.FS, dir, tf.RelPath)
		if gotSize != int64(len(want)) || gotSum != sha256.Sum256(want) {
			t.Fatalf("file %q mismatch: size=%d (want %d)", tf.RelPath.SlashPath(), gotSize, len(want))
		}
		if finalMetrics.FileCompletedLengths[i] != int64(len(want)) {
			t.Fatalf("FileCompletedLengths[%d] = %d, want %d", i, finalMetrics.FileCompletedLengths[i], len(want))
		}
	}
}

func testS3WholeBucketVirtualHosted(t *testing.T) {
	files := map[string][]byte{
		"root.bin":     makeTestPayload(12*kiB, 0x61),
		"dir/leaf.bin": makeTestPayload(20*kiB, 0x62),
	}
	srv := startExtS3Server(t, "whole-bkt", "AKIA-VH", "SECRET-VH", "us-west-2", files)
	defer srv.Close()
	srv.virtualHost = true

	srvURL, err := url.Parse(srv.URL())
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{
		Transport: &hostRewriteRoundTripper{targetURL: srvURL, inner: tr},
	}

	base, dir := newTestInfra(t)
	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        "http://s3.local.test:9000",
		Region:          "us-west-2",
		AccessKeyID:     "AKIA-VH",
		SecretAccessKey: secret.New("SECRET-VH"),
		UsePathStyle:    false,
		HTTPClient:      client,
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if !eng.CanHandle("s3://whole-bkt/") {
		t.Fatal("CanHandle must accept whole-bucket URI s3://whole-bkt/")
	}
	if eng.CanHandle("s3://whole-bkt") {
		t.Fatal("CanHandle must reject bare s3://whole-bkt without slash")
	}

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, dir, "s3://whole-bkt/"), s3davConcurrentRangeOpts(2, 16*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if len(meta.Files) != 2 {
		t.Fatalf("expected 2 files from whole bucket, got %d", len(meta.Files))
	}
	wantByRel := map[string][]byte{
		"whole-bkt/dir/leaf.bin": files["dir/leaf.bin"],
		"whole-bkt/root.bin":     files["root.bin"],
	}
	for _, tf := range meta.Files {
		want, ok := wantByRel[tf.RelPath.SlashPath()]
		if !ok {
			t.Fatalf("unexpected relPath %q", tf.RelPath.SlashPath())
		}
		gotSum, gotSize := readPartSHA256(t, base.FS, dir, tf.RelPath)
		if gotSize != int64(len(want)) || gotSum != sha256.Sum256(want) {
			t.Fatalf("whole-bucket file %q mismatch", tf.RelPath.SlashPath())
		}
	}
}

func testS3AutoPrefixFallback(t *testing.T) {
	files := map[string][]byte{
		"pkg/":        {}, // 0-byte marker first in lexical order (tests maxKeys=1 probe!)
		"pkg/one.bin": makeTestPayload(8*kiB, 0x71),
		"pkg/two.bin": makeTestPayload(10*kiB, 0x72),
	}
	srv := startExtS3Server(t, "auto-bkt", "AKIA-A", "SECRET-A", "us-east-1", files)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        srv.URL(),
		Region:          "us-east-1",
		AccessKeyID:     "AKIA-A",
		SecretAccessKey: secret.New("SECRET-A"),
		UsePathStyle:    true,
		HTTPClient:      srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// Without trailing slash -> HEAD 404 -> probe max-keys=1 -> full prefix recursion.
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, dir, "s3://auto-bkt/pkg"), s3davConcurrentRangeOpts(2, 16*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if len(meta.Files) != 2 {
		t.Fatalf("expected 2 files from auto-prefix fallback, got %d", len(meta.Files))
	}
	for _, tf := range meta.Files {
		key := tf.RelPath.SlashPath()
		want, ok := files[key]
		if !ok {
			t.Fatalf("unexpected path %q", key)
		}
		gotSum, gotSize := readPartSHA256(t, base.FS, dir, tf.RelPath)
		if gotSize != int64(len(want)) || gotSum != sha256.Sum256(want) {
			t.Fatalf("auto-prefix file %q mismatch", key)
		}
	}

	// With rawQuery (?versionId=v1) -> MUST NOT fall back to prefix listing.
	dirQ, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	cbQ := newTestCallbacks()
	sessQ, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, dirQ, "s3://auto-bkt/pkg?versionId=v1"), defaultTestOpts(), cbQ)
	if err != nil {
		t.Fatalf("Start(query): %v", err)
	}
	kind, qErr := cbQ.waitError(t, 10*time.Second)
	_ = sessQ.Cancel(context.Background())
	if kind != task.ErrorNotFound || !errors.Is(qErr, ErrRemoteNotFound) {
		t.Fatalf("expected ErrRemoteNotFound when rawQuery set, got (%v, %v)", kind, qErr)
	}
}

func testS3OnlyFolderMarkersNotFound(t *testing.T) {
	srv := startExtS3Server(t, "empty-bkt", "AKIA", "SECRET", "us-east-1", map[string][]byte{
		"empty/":     {},
		"empty/sub/": {},
	})
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        srv.URL(),
		Region:          "us-east-1",
		AccessKeyID:     "AKIA",
		SecretAccessKey: secret.New("SECRET"),
		UsePathStyle:    true,
		HTTPClient:      srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, dir, "s3://empty-bkt/empty/"), defaultTestOpts(), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	kind, gotErr := cb.waitError(t, 10*time.Second)
	_ = sess.Cancel(context.Background())
	if kind != task.ErrorNotFound || !errors.Is(gotErr, ErrRemoteNotFound) {
		t.Fatalf("expected ErrRemoteNotFound for folder-marker-only prefix, got (%v, %v)", kind, gotErr)
	}
}

func testS3MalformedPaginationFailClosed(t *testing.T) {
	cases := []struct {
		name     string
		override func(*http.Request) (int, string, bool)
	}{
		{
			name: "truncated_empty_token",
			override: func(*http.Request) (int, string, bool) {
				return http.StatusOK, `<ListBucketResult><IsTruncated>true</IsTruncated><Contents><Key>p/a.bin</Key><Size>1</Size></Contents></ListBucketResult>`, true
			},
		},
		{
			name: "truncated_repeated_token",
			override: func(*http.Request) (int, string, bool) {
				xmlResp := `<ListBucketResult><IsTruncated>true</IsTruncated>` +
					`<NextContinuationToken>same-tok</NextContinuationToken>` +
					`<Contents><Key>p/a.bin</Key><Size>1</Size></Contents></ListBucketResult>`
				return http.StatusOK, xmlResp, true
			},
		},
		{
			name: "key_outside_prefix",
			override: func(*http.Request) (int, string, bool) {
				return http.StatusOK, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>escape/secret.bin</Key><Size>1</Size></Contents></ListBucketResult>`, true
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := startExtS3Server(t, "bad-bkt", "AKIA", "SECRET", "us-east-1", map[string][]byte{"p/a.bin": []byte("x")})
			defer srv.Close()
			srv.rawListOverride = tc.override

			base, dir := newTestInfra(t)
			eng, err := NewS3Engine(S3Config{
				BaseConfig:      base,
				Endpoint:        srv.URL(),
				Region:          "us-east-1",
				AccessKeyID:     "AKIA",
				SecretAccessKey: secret.New("SECRET"),
				UsePathStyle:    true,
				HTTPClient:      srv.srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewS3Engine: %v", err)
			}
			defer func() { _ = eng.Close() }()

			cb := newTestCallbacks()
			sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, dir, "s3://bad-bkt/p/"), defaultTestOpts(), cb)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			_, gotErr := cb.waitError(t, 10*time.Second)
			_ = sess.Cancel(context.Background())
			if !errors.Is(gotErr, ErrProtocol) {
				t.Fatalf("case %s err = %v, want ErrProtocol", tc.name, gotErr)
			}
		})
	}
}

func testS3RecursiveCaps(t *testing.T) {
	files := map[string][]byte{
		"cap/a/b/c/deep.bin": []byte("deep"),
		"cap/f1.bin":         []byte("1"),
		"cap/f2.bin":         []byte("2"),
		"cap/f3.bin":         []byte("3"),
	}
	srv := startExtS3Server(t, "cap-bkt", "AKIA", "SECRET", "us-east-1", files)
	defer srv.Close()

	capCases := []struct {
		name   string
		mutate func(*BaseConfig)
	}{
		{"max_depth", func(b *BaseConfig) { b.MaxRecursiveDepth = 2 }},
		{"max_files", func(b *BaseConfig) { b.MaxRecursiveFiles = 3 }},
		{"max_listing_bytes", func(b *BaseConfig) { b.MaxListingBytes = 128 }},
	}

	for _, tc := range capCases {
		t.Run(tc.name, func(t *testing.T) {
			base, dir := newTestInfra(t)
			tc.mutate(&base)
			eng, err := NewS3Engine(S3Config{
				BaseConfig:      base,
				Endpoint:        srv.URL(),
				Region:          "us-east-1",
				AccessKeyID:     "AKIA",
				SecretAccessKey: secret.New("SECRET"),
				UsePathStyle:    true,
				HTTPClient:      srv.srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewS3Engine: %v", err)
			}
			defer func() { _ = eng.Close() }()

			cb := newTestCallbacks()
			sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, dir, "s3://cap-bkt/cap/"), defaultTestOpts(), cb)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			kind, gotErr := cb.waitError(t, 10*time.Second)
			_ = sess.Cancel(context.Background())
			if kind != task.ErrorInvalidInput || !errors.Is(gotErr, ErrRecursiveLimitExceeded) {
				t.Fatalf("case %s = (%v, %v), want (ErrorInvalidInput, ErrRecursiveLimitExceeded)", tc.name, kind, gotErr)
			}
		})
	}
}

func testS3RecursivePauseResumeSelectOut(t *testing.T) {
	files := map[string][]byte{
		"bundle/01.bin": makeTestPayload(32*kiB, 0x81),
		"bundle/02.bin": makeTestPayload(48*kiB, 0x82),
		"bundle/03.bin": makeTestPayload(24*kiB, 0x83),
	}
	srv := startExtS3Server(t, "sel-bkt", "AKIA", "SECRET", "us-east-1", files)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        srv.URL(),
		Region:          "us-east-1",
		AccessKeyID:     "AKIA",
		SecretAccessKey: secret.New("SECRET"),
		UsePathStyle:    true,
		HTTPClient:      srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// 1. select-file (1,3) + custom out directory
	opts := s3davConcurrentRangeOpts(2, 16*kiB)
	sel, err := option.ParseFileSelection("0,2")
	if err != nil {
		t.Fatalf("ParseFileSelection: %v", err)
	}
	opts.SelectFile = algebraic.Some(sel)
	opts.Out = algebraic.Some("my-s3-out")

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, dir, "s3://sel-bkt/bundle/"), opts, cb)
	if err != nil {
		t.Fatalf("Start(select-file): %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if len(meta.Files) != 3 || !meta.Files[0].Selected || meta.Files[1].Selected || !meta.Files[2].Selected {
		t.Fatalf("unexpected selection state: %+v", meta.Files)
	}
	if meta.Files[0].RelPath.SlashPath() != "my-s3-out/01.bin" || meta.Files[2].RelPath.SlashPath() != "my-s3-out/03.bin" {
		t.Fatalf("unexpected out paths: %+v", meta.Files)
	}
	if gotSum, _ := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath); gotSum != sha256.Sum256(files["bundle/01.bin"]) {
		t.Fatal("selected file 1 SHA-256 mismatch")
	}
	if gotSum, _ := readPartSHA256(t, base.FS, dir, meta.Files[2].RelPath); gotSum != sha256.Sum256(files["bundle/03.bin"]) {
		t.Fatal("selected file 3 SHA-256 mismatch")
	}
	srv.mu.Lock()
	if srv.getByKey["bundle/02.bin"] != 0 {
		t.Fatalf("unselected file bundle/02.bin must not be fetched, got %d hits", srv.getByKey["bundle/02.bin"])
	}
	srv.mu.Unlock()

	// 2. Recursive pause/resume: seed file 1 complete + file 2 half complete with matching ManifestETag.
	resDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	allOpts := s3davConcurrentRangeOpts(2, 16*kiB)
	s3Listed := make([]remoteListedEntry, 0, 3)
	for _, name := range []string{"01.bin", "02.bin", "03.bin"} {
		k := "bundle/" + name
		s3Listed = append(s3Listed, remoteListedEntry{
			RelSegments:  []string{name},
			RemoteKey:    k,
			Size:         int64(len(files[k])),
			ETag:         s3davPayloadETag(files[k]),
			LastModified: testHTTPTimeStr,
			AcceptRanges: true,
		})
	}
	spec, err := resolveRecursivePlan(
		s3Listed,
		allOpts, "bundle", "s3://sel-bkt/bundle/", DefaultPartSuffix, base.FS.LocalPathFlavor(),
		DefaultMaxRecursiveDepth, DefaultMaxRecursiveFiles,
	)
	if err != nil {
		t.Fatalf("resolveRecursivePlan: %v", err)
	}
	_, _ = s3davSeedNonContiguousPartialFile(t, base.FS, resDir, "bundle/01.bin", files["bundle/01.bin"], []interval.Range{{Start: 0, End: int64(len(files["bundle/01.bin"]))}}, "")
	_, _ = s3davSeedNonContiguousPartialFile(t, base.FS, resDir, "bundle/02.bin", files["bundle/02.bin"], []interval.Range{{Start: 0, End: 24 * kiB}}, "")

	vSegs, err := interval.New(
		interval.Range{Start: 0, End: int64(len(files["bundle/01.bin"])) + 24*kiB},
	)
	if err != nil {
		t.Fatalf("interval.New: %v", err)
	}
	srv.mu.Lock()
	srv.getByKey = make(map[string]int)
	srv.mu.Unlock()

	resTask := makeExtTask(t, task.ProtocolS3, resDir, "s3://sel-bkt/bundle/")
	resTask.Progress = task.TaskProgress{
		TotalLength:     spec.TotalLength,
		CompletedLength: vSegs.TotalCovered(),
		Segments:        vSegs,
		ETag:            spec.ManifestETag,
		AcceptRanges:    true,
	}

	cbRes := newTestCallbacks()
	resSess, err := eng.Start(context.Background(), resTask, allOpts, cbRes)
	if err != nil {
		t.Fatalf("Start(resume): %v", err)
	}
	resMeta := cbRes.waitDone(t, 10*time.Second)
	_ = resSess.Cancel(context.Background())

	if resMeta.ResetProgress {
		t.Fatal("expected recursive S3 resume without ResetProgress")
	}
	srv.mu.Lock()
	f1Hits := srv.getByKey["bundle/01.bin"]
	f2Hits := srv.getByKey["bundle/02.bin"]
	f3Hits := srv.getByKey["bundle/03.bin"]
	srv.mu.Unlock()
	if f1Hits != 0 || f2Hits == 0 || f3Hits == 0 {
		t.Fatalf("unexpected resume GET counts: f1=%d (want 0), f2=%d (want >0), f3=%d (want >0)", f1Hits, f2Hits, f3Hits)
	}
	for _, tf := range resMeta.Files {
		want := files[tf.RelPath.SlashPath()]
		if gotSum, gotSize := readPartSHA256(t, base.FS, resDir, tf.RelPath); gotSize != int64(len(want)) || gotSum != sha256.Sum256(want) {
			t.Fatalf("resumed file %q mismatch", tf.RelPath.SlashPath())
		}
	}
}

// =========================================================================
// WebDAV Concurrency, Resume, Retry, Fallback, Durability & Recursion Tests
// =========================================================================

func TestWebDAV_ConcurrentRangeDynamicStealingAndDurability(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(256*kiB+555, 0x91)
	wantSum := sha256.Sum256(payload)
	srv := startExtWebDAVServer(t, "dav", "pass#1", map[string][]byte{
		"/files/large.bin": payload,
	})
	defer srv.Close()
	gate := newS3DAVConcurrencyBarrier(2)
	srv.gate = gate

	base, dir := newTestInfra(t)
	tracker := &s3davDurabilityTracker{inner: base.SinkFactory}
	base.SinkFactory = tracker

	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "dav",
		Password:   secret.New("pass#1"),
		HTTPClient: srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	var durabilityViolated atomic.Bool
	cb := newTestCallbacks()
	wrappedCB := &durabilityAssertCallbacks{
		testCallbacks: cb,
		onProgress: func(snap task.TaskProgress) {
			if snap.Segments.TotalCovered() > tracker.totalDurable() {
				durabilityViolated.Store(true)
			}
		},
	}

	tk := makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/files/large.bin")
	sess, err := eng.Start(context.Background(), tk, s3davConcurrentRangeOpts(4, 32*kiB), wrappedCB)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if durabilityViolated.Load() {
		t.Fatal("WebDAV durability invariant violated: TaskProgress.Segments exceeded synced durable bytes")
	}
	if _, flushes := tracker.stats(); flushes == 0 {
		t.Fatal("expected FlushAndSync before WebDAV completion")
	}
	if peak := gate.peakObserved(); peak < 2 {
		t.Fatalf("expected peak concurrent WebDAV Range fetches >= 2, got %d", peak)
	}
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("WebDAV concurrent Range mismatch: size=%d (want %d)", gotSize, len(payload))
	}
}

func TestWebDAV_NonContiguousResumeRetryETagAndFallback(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("non_contiguous_resume", testWebDAVNonContiguousResume)
	t.Run("transient_503_429_retry", testWebDAVTransientRetry)
	t.Run("etag_change_if_range_source_changed", testWebDAVETagSourceChanged)
	t.Run("http_200_range_fallback", testWebDAVRange200Fallback)
}

func testWebDAVNonContiguousResume(t *testing.T) {
	payload := makeTestPayload(256*kiB, 0x92)
	wantSum := sha256.Sum256(payload)
	srv := startExtWebDAVServer(t, "dav", "pw", map[string][]byte{
		"/files/resume.bin": payload,
	})
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "dav",
		Password:   secret.New("pw"),
		HTTPClient: srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	priorRanges := []interval.Range{
		{Start: 0, End: 64 * kiB},
		{Start: 128 * kiB, End: 192 * kiB},
	}
	dest, priorProg := s3davSeedNonContiguousPartialFile(t, base.FS, dir, "resume.bin", payload, priorRanges, s3davPayloadETag(payload))
	tk := makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/files/resume.bin")
	tk.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}
	tk.Progress = priorProg

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), tk, s3davConcurrentRangeOpts(2, 64*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if meta.ResetProgress {
		t.Fatal("expected non-contiguous WebDAV resume without ResetProgress")
	}
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("WebDAV non-contiguous resume mismatch: size=%d", gotSize)
	}
	srv.mu.Lock()
	ranges := slices.Clone(srv.seenRangeHeaders)
	srv.mu.Unlock()
	s3davAssertRangesOnlyCoverMissing(t, ranges, priorRanges, int64(len(payload)))
}

func testWebDAVTransientRetry(t *testing.T) {
	payload := makeTestPayload(128*kiB, 0x93)
	wantSum := sha256.Sum256(payload)
	srv := startExtWebDAVServer(t, "dav", "pw", map[string][]byte{
		"/files/retry.bin": payload,
	})
	defer srv.Close()
	srv.transientSeq = []int{http.StatusServiceUnavailable, http.StatusTooManyRequests}

	base, dir := newTestInfra(t)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "dav",
		Password:   secret.New("pw"),
		HTTPClient: srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/files/retry.bin"), s3davConcurrentRangeOpts(2, 32*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("WebDAV retry mismatch: size=%d", gotSize)
	}
}

func testWebDAVETagSourceChanged(t *testing.T) {
	payload := makeTestPayload(256*kiB, 0x94)
	srv := startExtWebDAVServer(t, "dav", "pw", map[string][]byte{
		"/files/change.bin": payload,
	})
	defer srv.Close()
	srv.mutateETagAfter = 1
	srv.gate = newS3DAVConcurrencyBarrier(2)

	base, dir := newTestInfra(t)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "dav",
		Password:   secret.New("pw"),
		HTTPClient: srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/files/change.bin"), s3davConcurrentRangeOpts(2, 32*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, gotErr := cb.waitError(t, 10*time.Second)
	_ = sess.Cancel(context.Background())
	if !errors.Is(gotErr, ports.ErrSourceChanged) {
		t.Fatalf("WebDAV ETag change err = %v, want ports.ErrSourceChanged", gotErr)
	}
}

func testWebDAVRange200Fallback(t *testing.T) {
	payload := makeTestPayload(128*kiB+99, 0x95)
	wantSum := sha256.Sum256(payload)
	srv := startExtWebDAVServer(t, "dav", "pw", map[string][]byte{
		"/files/norange.bin": payload,
	})
	defer srv.Close()
	srv.rejectRange = true

	base, dir := newTestInfra(t)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "dav",
		Password:   secret.New("pw"),
		HTTPClient: srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/files/norange.bin"), s3davConcurrentRangeOpts(4, 32*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if meta.AcceptRanges {
		t.Fatal("expected final metadata AcceptRanges=false after 200 OK Range fallback")
	}
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("WebDAV 200 OK fallback mismatch: size=%d", gotSize)
	}
}

func TestWebDAV_RecursiveBFSAutoDetectEncodingAndSecurity(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("nested_bfs_encoded_404_propstat_self_and_dup_col", testWebDAVNestedBFS)
	t.Run("root_collection_uri", testWebDAVRootCollection)
	t.Run("auto_detect_collection_without_trailing_slash", testWebDAVAutoDetectCollection)
	t.Run("depth0_propfind_redirects", testWebDAVDepth0PropfindRedirects)
	t.Run("empty_collection_err", testWebDAVEmptyCollection)
	t.Run("security_cross_origin_escape_and_cycle", testWebDAVSecurityRejections)
	t.Run("depth_files_listing_caps", testWebDAVRecursiveCaps)
	t.Run("recursive_200_range_fallback", testWebDAVRecursive200Fallback)
	t.Run("pause_resume_select_file_out_and_checksum", testWebDAVRecursivePauseResumeSelectOut)
}

func testWebDAVNestedBFS(t *testing.T) {
	files := map[string][]byte{
		"/dav/root/top.bin":                       makeTestPayload(16*kiB+3, 0xA1),
		"/dav/root/empty.txt":                     {},
		"/dav/root/sub dir/hello world #1.bin":    makeTestPayload(48*kiB+9, 0xA2),
		"/dav/root/sub dir/deep/中文 file+100%.bin": makeTestPayload(32*kiB+5, 0xA3),
	}
	srv := startExtWebDAVServer(t, "dav", "pw", files)
	defer srv.Close()
	srv.selfNoSlash = true
	srv.dupChildCol = true

	base, dir := newTestInfra(t)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "dav",
		Password:   secret.New("pw"),
		HTTPClient: srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/dav/root/"), s3davConcurrentRangeOpts(4, 32*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_, finalMetrics := sess.Snapshot()
	_ = sess.Cancel(context.Background())

	if len(meta.Files) != 4 {
		t.Fatalf("expected 4 files from nested WebDAV BFS, got %d: %+v", len(meta.Files), meta.Files)
	}
	wantByRel := map[string][]byte{
		"root/empty.txt":                     files["/dav/root/empty.txt"],
		"root/sub dir/deep/中文 file+100%.bin": files["/dav/root/sub dir/deep/中文 file+100%.bin"],
		"root/sub dir/hello world #1.bin":    files["/dav/root/sub dir/hello world #1.bin"],
		"root/top.bin":                       files["/dav/root/top.bin"],
	}
	for i, tf := range meta.Files {
		want, ok := wantByRel[tf.RelPath.SlashPath()]
		if !ok {
			t.Fatalf("unexpected WebDAV relPath %q", tf.RelPath.SlashPath())
		}
		gotSum, gotSize := readPartSHA256(t, base.FS, dir, tf.RelPath)
		if gotSize != int64(len(want)) || gotSum != sha256.Sum256(want) {
			t.Fatalf("WebDAV file %q mismatch: size=%d (want %d)", tf.RelPath.SlashPath(), gotSize, len(want))
		}
		if finalMetrics.FileCompletedLengths[i] != int64(len(want)) {
			t.Fatalf("FileCompletedLengths[%d] = %d, want %d", i, finalMetrics.FileCompletedLengths[i], len(want))
		}
	}
}

func testWebDAVRootCollection(t *testing.T) {
	files := map[string][]byte{
		"/a.bin":     makeTestPayload(8*kiB, 0xB1),
		"/sub/b.bin": makeTestPayload(12*kiB, 0xB2),
	}
	srv := startExtWebDAVServer(t, "dav", "pw", files)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "dav",
		Password:   secret.New("pw"),
		HTTPClient: srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if !eng.CanHandle("webdav://host/") || !eng.CanHandle("webdavs://host/") {
		t.Fatal("WebDAVEngine.CanHandle must allow root collection URIs")
	}

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/"), s3davConcurrentRangeOpts(2, 16*kiB), cb)
	if err != nil {
		t.Fatalf("Start(root): %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if len(meta.Files) != 2 {
		t.Fatalf("expected 2 files from WebDAV root collection, got %d", len(meta.Files))
	}
}

func testWebDAVAutoDetectCollection(t *testing.T) {
	modes := []string{"redirect_dir", "disallow_dir", "zero_dir"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			files := map[string][]byte{
				"/dav/col/one.bin":     makeTestPayload(10*kiB, 0xC1),
				"/dav/col/sub/two.bin": makeTestPayload(14*kiB, 0xC2),
			}
			srv := startExtWebDAVServer(t, "dav", "pw", files)
			defer srv.Close()
			srv.headMode = mode

			base, dir := newTestInfra(t)
			eng, err := NewWebDAVEngine(WebDAVConfig{
				BaseConfig: base,
				Username:   "dav",
				Password:   secret.New("pw"),
				HTTPClient: srv.srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewWebDAVEngine: %v", err)
			}
			defer func() { _ = eng.Close() }()

			cb := newTestCallbacks()
			sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/dav/col"), s3davConcurrentRangeOpts(2, 16*kiB), cb)
			if err != nil {
				t.Fatalf("Start(%s): %v", mode, err)
			}
			meta := cb.waitDone(t, 10*time.Second)
			_ = sess.Cancel(context.Background())

			if len(meta.Files) != 2 {
				t.Fatalf("mode %s: expected 2 files, got %d", mode, len(meta.Files))
			}
		})
	}
}

func testWebDAVDepth0PropfindRedirects(t *testing.T) {
	t.Run("same_origin_308_to_collection", testWebDAVDepth0SameOriginRedirect)
	for _, headStatus := range []int{http.StatusMethodNotAllowed, http.StatusOK} {
		hs := headStatus
		t.Run(fmt.Sprintf("cross_origin_307_head_%d", hs), func(t *testing.T) {
			testWebDAVDepth0CrossOriginRedirect(t, hs)
		})
	}
}

func testWebDAVDepth0SameOriginRedirect(t *testing.T) {
	files := map[string][]byte{
		"/dav/real/col/a.bin":     makeTestPayload(12*kiB, 0xC5),
		"/dav/real/col/sub/b.bin": makeTestPayload(16*kiB, 0xC6),
	}
	srv := startExtWebDAVServer(t, "dav", "pw", files)
	defer srv.Close()

	// /dav/alias: HEAD returns 405, PROPFIND Depth:0 returns 308 -> /dav/real/col/
	// where Depth:0 lists a decoy first and /dav/real/col/ second so selectDepth0Response
	// matches against finalURL and collectionURL becomes /dav/real/col/.
	innerHandler := srv.srv.Config.Handler
	srv.srv.Config.Handler = wrapAliasRedirectHandler(innerHandler)

	base, dir := newTestInfra(t)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "dav",
		Password:   secret.New("pw"),
		HTTPClient: srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(
		context.Background(),
		makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/dav/alias"),
		s3davConcurrentRangeOpts(2, 16*kiB),
		cb,
	)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if len(meta.Files) != 2 {
		t.Fatalf("expected 2 files after same-origin 308 PROPFIND Depth:0 redirect, got %d", len(meta.Files))
	}
	wantByRel := map[string][]byte{
		"alias/a.bin":     files["/dav/real/col/a.bin"],
		"alias/sub/b.bin": files["/dav/real/col/sub/b.bin"],
	}
	for _, tf := range meta.Files {
		want, ok := wantByRel[tf.RelPath.SlashPath()]
		if !ok {
			t.Fatalf("unexpected relPath %q", tf.RelPath.SlashPath())
		}
		gotSum, gotSize := readPartSHA256(t, base.FS, dir, tf.RelPath)
		if gotSize != int64(len(want)) || gotSum != sha256.Sum256(want) {
			t.Fatalf("file %q mismatch", tf.RelPath.SlashPath())
		}
	}
}

func wrapAliasRedirectHandler(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dav/alias" {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if r.Method == "PROPFIND" {
				http.Redirect(w, r, "/dav/real/col/", http.StatusPermanentRedirect)
				return
			}
		}
		if r.Method == "PROPFIND" && r.URL.Path == "/dav/real/col/" && strings.TrimSpace(r.Header.Get("Depth")) == "0" {
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`+
				davFileResponseXML("/dav/other/file.bin", 123, `"decoy"`)+
				davDirResponseXML("/dav/real/col/")+
				`</D:multistatus>`)
			return
		}
		inner.ServeHTTP(w, r)
	})
}

func testWebDAVDepth0CrossOriginRedirect(t *testing.T, headStatus int) {
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`+
			davFileResponseXML("/evil/file.bin", 64, `"evil"`)+
			`</D:multistatus>`)
	}))
	defer evilSrv.Close()

	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			if headStatus == http.StatusOK {
				w.Header().Set("Content-Length", "0")
			}
			w.WriteHeader(headStatus)
		case "PROPFIND":
			http.Redirect(w, r, evilSrv.URL+"/evil/file.bin", http.StatusTemporaryRedirect)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer func() {
		originSrv.Client().CloseIdleConnections()
		originSrv.Close()
	}()

	base, dir := newTestInfra(t)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "dav",
		Password:   secret.New("pw"),
		HTTPClient: originSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	hostPort := strings.TrimPrefix(originSrv.URL, "http://")
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+hostPort+"/dav/target"), defaultTestOpts(), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, gotErr := cb.waitError(t, 10*time.Second)
	_ = sess.Cancel(context.Background())
	if !errors.Is(gotErr, ErrProtocol) {
		t.Fatalf("cross-origin 307 PROPFIND Depth:0 err = %v, want ErrProtocol", gotErr)
	}
}

func testWebDAVEmptyCollection(t *testing.T) {
	srv := startExtWebDAVServer(t, "dav", "pw", map[string][]byte{}, "/dav/empty/", "/dav/empty/sub/")
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "dav",
		Password:   secret.New("pw"),
		HTTPClient: srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/dav/empty/"), defaultTestOpts(), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	kind, gotErr := cb.waitError(t, 10*time.Second)
	_ = sess.Cancel(context.Background())
	if kind != task.ErrorNotFound || !errors.Is(gotErr, ErrEmptyDirectory) {
		t.Fatalf("expected ErrEmptyDirectory, got (%v, %v)", kind, gotErr)
	}
}

func testWebDAVSecurityRejections(t *testing.T) {
	evilHit := atomic.Int32{}
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHit.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	cases := []struct {
		name  string
		setup func(srv *extWebDAVServer)
	}{
		{
			name: "cross_origin_host",
			setup: func(srv *extWebDAVServer) {
				srv.injectExtraHrefs["/dav/root/"] = []string{
					davFileResponseXML(evilSrv.URL+"/dav/root/steal.bin", 16, `"e"`),
				}
			},
		},
		{
			name: "cross_origin_scheme_relative",
			setup: func(srv *extWebDAVServer) {
				srv.injectExtraHrefs["/dav/root/"] = []string{
					davFileResponseXML("//evil.example/dav/root/steal.bin", 16, `"e"`),
				}
			},
		},
		{
			name: "cross_origin_scheme_upgrade",
			setup: func(srv *extWebDAVServer) {
				srv.injectExtraHrefs["/dav/root/"] = []string{
					davFileResponseXML("https://"+srv.HostPort()+"/dav/root/steal.bin", 16, `"e"`),
				}
			},
		},
		{
			name: "parent_dotdot_escape",
			setup: func(srv *extWebDAVServer) {
				srv.injectExtraHrefs["/dav/root/"] = []string{
					davFileResponseXML("/dav/root/../secret.bin", 16, `"e"`),
				}
			},
		},
		{
			name: "encoded_dotdot_escape",
			setup: func(srv *extWebDAVServer) {
				srv.injectExtraHrefs["/dav/root/"] = []string{
					davFileResponseXML("/dav/root/%2e%2e/secret.bin", 16, `"e"`),
				}
			},
		},
		{
			name: "sibling_subtree_escape",
			setup: func(srv *extWebDAVServer) {
				srv.injectExtraHrefs["/dav/root/"] = []string{
					davFileResponseXML("/dav/other/secret.bin", 16, `"e"`),
				}
			},
		},
		{
			name: "encoded_slash_in_segment",
			setup: func(srv *extWebDAVServer) {
				srv.injectExtraHrefs["/dav/root/"] = []string{
					davFileResponseXML("/dav/root/a%2Fb.bin", 16, `"e"`),
				}
			},
		},
		{
			name: "ancestor_cycle_href",
			setup: func(srv *extWebDAVServer) {
				srv.dirs["/dav/root/sub/"] = struct{}{}
				srv.injectExtraHrefs["/dav/root/sub/"] = []string{
					davDirResponseXML("/dav/root/"),
				}
			},
		},
		{
			name: "redirect_cycle_to_ancestor",
			setup: func(srv *extWebDAVServer) {
				srv.dirs["/dav/root/loop/"] = struct{}{}
				srv.redirects["/dav/root/loop/"] = "/dav/root/"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := startExtWebDAVServer(t, "dav", "pw", map[string][]byte{
				"/dav/root/ok.bin": []byte("ok"),
			})
			defer srv.Close()
			tc.setup(srv)

			base, dir := newTestInfra(t)
			eng, err := NewWebDAVEngine(WebDAVConfig{
				BaseConfig: base,
				Username:   "dav",
				Password:   secret.New("pw"),
				HTTPClient: srv.srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewWebDAVEngine: %v", err)
			}
			defer func() { _ = eng.Close() }()

			cb := newTestCallbacks()
			sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/dav/root/"), defaultTestOpts(), cb)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			_, gotErr := cb.waitError(t, 10*time.Second)
			_ = sess.Cancel(context.Background())
			if !errors.Is(gotErr, ErrProtocol) {
				t.Fatalf("case %s err = %v, want ErrProtocol", tc.name, gotErr)
			}
		})
	}
	if evilHit.Load() != 0 {
		t.Fatalf("cross-origin server received %d requests, want 0", evilHit.Load())
	}
}

func testWebDAVRecursiveCaps(t *testing.T) {
	files := map[string][]byte{
		"/dav/cap/a/b/c/deep.bin": []byte("deep"),
		"/dav/cap/f1.bin":         []byte("1"),
		"/dav/cap/f2.bin":         []byte("2"),
		"/dav/cap/f3.bin":         []byte("3"),
	}
	srv := startExtWebDAVServer(t, "dav", "pw", files)
	defer srv.Close()

	capCases := []struct {
		name   string
		mutate func(*BaseConfig)
	}{
		{"max_depth", func(b *BaseConfig) { b.MaxRecursiveDepth = 2 }},
		{"max_files", func(b *BaseConfig) { b.MaxRecursiveFiles = 3 }},
		{"max_listing_bytes", func(b *BaseConfig) { b.MaxListingBytes = 128 }},
	}

	for _, tc := range capCases {
		t.Run(tc.name, func(t *testing.T) {
			base, dir := newTestInfra(t)
			tc.mutate(&base)
			eng, err := NewWebDAVEngine(WebDAVConfig{
				BaseConfig: base,
				Username:   "dav",
				Password:   secret.New("pw"),
				HTTPClient: srv.srv.Client(),
			})
			if err != nil {
				t.Fatalf("NewWebDAVEngine: %v", err)
			}
			defer func() { _ = eng.Close() }()

			cb := newTestCallbacks()
			sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/dav/cap/"), defaultTestOpts(), cb)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			kind, gotErr := cb.waitError(t, 10*time.Second)
			_ = sess.Cancel(context.Background())
			if kind != task.ErrorInvalidInput || !errors.Is(gotErr, ErrRecursiveLimitExceeded) {
				t.Fatalf("case %s = (%v, %v), want (ErrorInvalidInput, ErrRecursiveLimitExceeded)", tc.name, kind, gotErr)
			}
		})
	}
}

func testWebDAVRecursive200Fallback(t *testing.T) {
	files := map[string][]byte{
		"/dav/fb/a.bin": makeTestPayload(48*kiB, 0xE1),
		"/dav/fb/b.bin": makeTestPayload(64*kiB, 0xE2),
	}
	srv := startExtWebDAVServer(t, "dav", "pw", files)
	defer srv.Close()
	srv.rejectRange = true

	base, dir := newTestInfra(t)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "dav",
		Password:   secret.New("pw"),
		HTTPClient: srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/dav/fb/"), s3davConcurrentRangeOpts(2, 16*kiB), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if meta.AcceptRanges {
		t.Fatal("expected recursive AcceptRanges=false after 200 OK fallback")
	}
	for _, tf := range meta.Files {
		want := files["/dav/"+tf.RelPath.SlashPath()]
		if gotSum, gotSize := readPartSHA256(t, base.FS, dir, tf.RelPath); gotSize != int64(len(want)) || gotSum != sha256.Sum256(want) {
			t.Fatalf("recursive fallback file %q mismatch", tf.RelPath.SlashPath())
		}
	}
}

func testWebDAVRecursivePauseResumeSelectOut(t *testing.T) {
	files := map[string][]byte{
		"/dav/pack/01.bin": makeTestPayload(32*kiB, 0xD1),
		"/dav/pack/02.bin": makeTestPayload(48*kiB, 0xD2),
		"/dav/pack/03.bin": makeTestPayload(24*kiB, 0xD3),
	}
	srv := startExtWebDAVServer(t, "dav", "pw", files)
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "dav",
		Password:   secret.New("pw"),
		HTTPClient: srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// 1. select-file (2,3) + out
	opts := s3davConcurrentRangeOpts(2, 16*kiB)
	sel, err := option.ParseFileSelection("1-2")
	if err != nil {
		t.Fatalf("ParseFileSelection: %v", err)
	}
	opts.SelectFile = algebraic.Some(sel)
	opts.Out = algebraic.Some("custom-dav")

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/dav/pack/"), opts, cb)
	if err != nil {
		t.Fatalf("Start(select): %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	_ = sess.Cancel(context.Background())

	if len(meta.Files) != 3 || meta.Files[0].Selected || !meta.Files[1].Selected || !meta.Files[2].Selected {
		t.Fatalf("unexpected selection: %+v", meta.Files)
	}
	if meta.Files[1].RelPath.SlashPath() != "custom-dav/02.bin" || meta.Files[2].RelPath.SlashPath() != "custom-dav/03.bin" {
		t.Fatalf("unexpected custom out paths: %+v", meta.Files)
	}
	srv.mu.Lock()
	if srv.getByPath["/dav/pack/01.bin"] != 0 {
		t.Fatalf("unselected file 01.bin must not be fetched, got %d hits", srv.getByPath["/dav/pack/01.bin"])
	}
	srv.mu.Unlock()

	// 2. Recursive pause/resume: seed file 1 complete + file 2 partial with matching ManifestETag.
	resDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	allOpts := s3davConcurrentRangeOpts(2, 16*kiB)
	baseURL := "http://" + srv.HostPort()
	davListed := make([]remoteListedEntry, 0, 3)
	for _, name := range []string{"01.bin", "02.bin", "03.bin"} {
		p := "/dav/pack/" + name
		davListed = append(davListed, remoteListedEntry{
			RelSegments:  []string{name},
			RemoteKey:    baseURL + p,
			Size:         int64(len(files[p])),
			ETag:         s3davPayloadETag(files[p]),
			LastModified: testHTTPTimeStr,
			AcceptRanges: true,
		})
	}
	spec, err := resolveRecursivePlan(
		davListed,
		allOpts, "pack", "webdav://"+srv.HostPort()+"/dav/pack/", DefaultPartSuffix, base.FS.LocalPathFlavor(),
		DefaultMaxRecursiveDepth, DefaultMaxRecursiveFiles,
	)
	if err != nil {
		t.Fatalf("resolveRecursivePlan: %v", err)
	}
	_, _ = s3davSeedNonContiguousPartialFile(t, base.FS, resDir, "pack/01.bin", files["/dav/pack/01.bin"], []interval.Range{{Start: 0, End: int64(len(files["/dav/pack/01.bin"]))}}, "")
	_, _ = s3davSeedNonContiguousPartialFile(t, base.FS, resDir, "pack/02.bin", files["/dav/pack/02.bin"], []interval.Range{{Start: 0, End: 16 * kiB}}, "")

	vSegs, err := interval.New(interval.Range{Start: 0, End: int64(len(files["/dav/pack/01.bin"])) + 16*kiB})
	if err != nil {
		t.Fatalf("interval.New: %v", err)
	}
	srv.mu.Lock()
	srv.getByPath = make(map[string]int)
	srv.mu.Unlock()

	resTask := makeExtTask(t, task.ProtocolWebDAV, resDir, "webdav://"+srv.HostPort()+"/dav/pack/")
	resTask.Progress = task.TaskProgress{
		TotalLength:     spec.TotalLength,
		CompletedLength: vSegs.TotalCovered(),
		Segments:        vSegs,
		ETag:            spec.ManifestETag,
		AcceptRanges:    true,
	}

	cbRes := newTestCallbacks()
	resSess, err := eng.Start(context.Background(), resTask, allOpts, cbRes)
	if err != nil {
		t.Fatalf("Start(resume): %v", err)
	}
	resMeta := cbRes.waitDone(t, 10*time.Second)
	_ = resSess.Cancel(context.Background())

	if resMeta.ResetProgress {
		t.Fatal("expected recursive WebDAV resume without ResetProgress")
	}
	srv.mu.Lock()
	f1Hits := srv.getByPath["/dav/pack/01.bin"]
	f2Hits := srv.getByPath["/dav/pack/02.bin"]
	f3Hits := srv.getByPath["/dav/pack/03.bin"]
	srv.mu.Unlock()
	if f1Hits != 0 || f2Hits == 0 || f3Hits == 0 {
		t.Fatalf("unexpected WebDAV resume GET counts: f1=%d (want 0), f2=%d (want >0), f3=%d (want >0)", f1Hits, f2Hits, f3Hits)
	}
	for _, tf := range resMeta.Files {
		want := files["/dav/"+tf.RelPath.SlashPath()]
		if gotSum, gotSize := readPartSHA256(t, base.FS, resDir, tf.RelPath); gotSize != int64(len(want)) || gotSum != sha256.Sum256(want) {
			t.Fatalf("resumed WebDAV file %q mismatch", tf.RelPath.SlashPath())
		}
	}

	// 3. Multi-file + checksum must fail-closed with ports.ErrInvalidArgument.
	chkDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir(chk): %v", err)
	}
	chkOpts := defaultTestOpts()
	chk, err := option.ParseChecksum("sha-256=" + strings.Repeat("a", 64))
	if err != nil {
		t.Fatalf("ParseChecksum: %v", err)
	}
	chkOpts.Checksum = algebraic.Some(chk)
	cbChk := newTestCallbacks()
	chkSess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, chkDir, "webdav://"+srv.HostPort()+"/dav/pack/"), chkOpts, cbChk)
	if err != nil {
		t.Fatalf("Start(checksum): %v", err)
	}
	kind, chkErr := cbChk.waitError(t, 10*time.Second)
	_ = chkSess.Cancel(context.Background())
	if kind != task.ErrorInvalidInput || !errors.Is(chkErr, ports.ErrInvalidArgument) {
		t.Fatalf("multi-file checksum = (%v, %v), want (ErrorInvalidInput, ErrInvalidArgument)", kind, chkErr)
	}
}
