package sim

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.RangeFetcher = (*SimRangeFetcher)(nil)
	_ io.ReadCloser      = (*simRangeStream)(nil)
)

const (
	defaultMaxRedirects   = 10
	defaultReadChunkBytes = 32 * 1024
)

type FetchOp uint8

const (
	FetchOpProbe FetchOp = iota + 1
	FetchOpRange
)

type SimResource struct {
	URIs               []string
	FinalURI           string
	TotalLength        int64
	UnknownLengthBytes int64
	ContentSeed        uint64
	Body               []byte
	AcceptRanges       bool
	ETag               string
	LastModified       string
	SuggestedFileName  string
	ContentType        string
	explicitFinalURI   bool
}

func (r SimResource) clone() *SimResource {
	cp := r
	cp.URIs = slices.Clone(r.URIs)
	if r.Body != nil {
		cp.Body = bytes.Clone(r.Body)
	}
	return &cp
}

func (r *SimResource) snapshot() *SimResource {
	cp := *r
	cp.URIs = nil
	return &cp
}

func (r *SimResource) payloadLength() int64 {
	if r.Body != nil {
		return int64(len(r.Body))
	}
	if r.TotalLength == task.UnknownLength {
		return max(r.UnknownLengthBytes, 0)
	}
	return max(r.TotalLength, 0)
}

type SimFetchCall struct {
	Op        FetchOp
	URI       string
	Start     int64
	End       int64
	CallIndex int64
	Options   ports.FetchOptions
}

type SimFetchFault struct {
	Latency           time.Duration
	HTTPStatus        int
	RetryAfter        time.Duration
	Err               error
	ForceRejectRanges bool
	BytesPerSecond    int64
	ReadChunkSize     int
	HasStallAfter     bool
	StallAfterBytes   int64
	StallDuration     time.Duration
	StallForever      bool
	HasResetAfter     bool
	ResetAfterBytes   int64
}

type SimFetchFaultPolicy struct {
	MinLatency             time.Duration
	MaxLatency             time.Duration
	HTTPStatus             int
	RetryAfter             time.Duration
	Err                    error
	ForceRejectRanges      bool
	BytesPerSecond         int64
	ReadChunkSize          int
	TransientRate          float64
	LinkExpiredRate        float64
	FatalRate              float64
	MidStreamResetRate     float64
	StallRate              float64
	StallDuration          time.Duration
	StallForever           bool
	ThrottleRate           float64
	ThrottleBytesPerSecond int64
}

type FetchFaultHook func(ctx context.Context, call SimFetchCall) SimFetchFault

type SimRangeFetcher struct {
	clock ports.Clock
	rng   *SeededRand

	mu          sync.Mutex
	resources   map[string]*SimResource
	redirects   map[string]string
	policies    map[string]SimFetchFaultPolicy
	faultHook   FetchFaultHook
	lastOpts    map[string]ports.FetchOptions
	callSeq     int64
	probeCount  int64
	fetchCount  int64
	openStreams atomic.Int64
}

func NewSimRangeFetcher(clk ports.Clock, rng *SeededRand) *SimRangeFetcher {
	return &SimRangeFetcher{
		clock:     clk,
		rng:       rng,
		resources: make(map[string]*SimResource),
		redirects: make(map[string]string),
		policies:  make(map[string]SimFetchFaultPolicy),
		lastOpts:  make(map[string]ports.FetchOptions),
	}
}

func (f *SimRangeFetcher) RegisterResource(res SimResource) {
	if f == nil {
		return
	}
	cp := res.clone()
	if cp.Body != nil && cp.TotalLength == 0 {
		cp.TotalLength = int64(len(cp.Body))
	}
	cp.explicitFinalURI = cp.FinalURI != ""
	f.mu.Lock()
	for _, u := range cp.URIs {
		if u != "" {
			f.resources[u] = cp
		}
	}
	f.mu.Unlock()
}

func (f *SimRangeFetcher) RegisterRedirect(fromURI, toURI string) {
	if f == nil || fromURI == "" || toURI == "" {
		return
	}
	f.mu.Lock()
	f.redirects[fromURI] = toURI
	f.mu.Unlock()
}

func (f *SimRangeFetcher) RegisterAlias(newURI, existingURI string) bool {
	if f == nil || newURI == "" || existingURI == "" {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	res, ok := f.resources[existingURI]
	if !ok {
		return false
	}
	f.resources[newURI] = res
	if !slices.Contains(res.URIs, newURI) {
		res.URIs = append(res.URIs, newURI)
	}
	return true
}

func (f *SimRangeFetcher) UnregisterURI(uri string) {
	if f == nil || uri == "" {
		return
	}
	f.mu.Lock()
	delete(f.resources, uri)
	delete(f.redirects, uri)
	f.mu.Unlock()
}

func (f *SimRangeFetcher) MutateETag(uri, newETag string) bool {
	return f.MutateResource(uri, func(r *SimResource) {
		r.ETag = newETag
	})
}

func (f *SimRangeFetcher) MutateLastModified(uri, newLastMod string) bool {
	return f.MutateResource(uri, func(r *SimResource) {
		r.LastModified = newLastMod
	})
}

func (f *SimRangeFetcher) MutateResource(uri string, fn func(*SimResource)) bool {
	if f == nil || uri == "" || fn == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	res, ok := f.resources[uri]
	if !ok {
		return false
	}
	if res.Body != nil {
		res.Body = bytes.Clone(res.Body)
	}
	fn(res)
	return true
}

func (f *SimRangeFetcher) SetFaultPolicy(uri string, policy SimFetchFaultPolicy) {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.policies[uri] = policy
	f.mu.Unlock()
}

func (f *SimRangeFetcher) ClearFaultPolicy(uri string) {
	if f == nil {
		return
	}
	f.mu.Lock()
	delete(f.policies, uri)
	f.mu.Unlock()
}

func (f *SimRangeFetcher) SetFaultHook(fn FetchFaultHook) {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.faultHook = fn
	f.mu.Unlock()
}

func (f *SimRangeFetcher) OpenStreamCount() int {
	if f == nil {
		return 0
	}
	return int(f.openStreams.Load())
}

func (f *SimRangeFetcher) ProbeCount() int64 {
	if f == nil {
		return 0
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.probeCount
}

func (f *SimRangeFetcher) FetchCount() int64 {
	if f == nil {
		return 0
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetchCount
}

func (f *SimRangeFetcher) LastFetchOptions(uri string) (ports.FetchOptions, bool) {
	if f == nil {
		return ports.FetchOptions{}, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	opts, ok := f.lastOpts[uri]
	if !ok {
		return ports.FetchOptions{}, false
	}
	return opts.Clone(), true
}

func (f *SimRangeFetcher) Probe(ctx context.Context, uris []string, opts ports.FetchOptions) (ports.ResourceMeta, error) {
	if f == nil || ctx == nil || len(uris) == 0 {
		return ports.ResourceMeta{}, ports.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return ports.ResourceMeta{}, err
	}
	var lastErr error
	for _, rawURI := range uris {
		if rawURI == "" {
			lastErr = ports.ErrInvalidArgument
			continue
		}
		meta, err := f.probeOne(ctx, rawURI, opts)
		if err == nil {
			return meta, nil
		}
		if ctx.Err() != nil {
			return ports.ResourceMeta{}, ctx.Err()
		}
		lastErr = err
	}
	if lastErr == nil {
		return ports.ResourceMeta{}, ports.ErrInvalidArgument
	}
	return ports.ResourceMeta{}, lastErr
}

func (f *SimRangeFetcher) probeOne(ctx context.Context, rawURI string, opts ports.FetchOptions) (ports.ResourceMeta, error) {
	resolvedURI, res, fault, err := f.prepareCall(ctx, FetchOpProbe, rawURI, 0, task.UnknownLength, opts)
	if err != nil {
		return ports.ResourceMeta{}, err
	}
	if err := f.applyLatencyAndError(ctx, fault); err != nil {
		return ports.ResourceMeta{}, err
	}
	if res == nil {
		return ports.ResourceMeta{}, &ports.RemoteError{HTTPStatus: 404, Message: "simulated resource not found"}
	}
	finalURI := resolvedURI
	if res.explicitFinalURI {
		finalURI = res.FinalURI
	}
	return ports.ResourceMeta{
		FinalURI:          finalURI,
		ContentLength:     res.TotalLength,
		AcceptRanges:      res.AcceptRanges,
		ETag:              res.ETag,
		LastModified:      res.LastModified,
		SuggestedFileName: res.SuggestedFileName,
		ContentType:       res.ContentType,
	}, nil
}

func (f *SimRangeFetcher) FetchRange(ctx context.Context, uri string, start, end int64, opts ports.FetchOptions) (io.ReadCloser, error) {
	if f == nil || ctx == nil || uri == "" {
		return nil, ports.ErrInvalidArgument
	}
	if start < 0 || (end >= 0 && end <= start) {
		return nil, fmt.Errorf("%w: invalid byte range [%d, %d)", ports.ErrInvalidArgument, start, end)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	_, res, fault, err := f.prepareCall(ctx, FetchOpRange, uri, start, end, opts)
	if err != nil {
		return nil, err
	}
	if err := f.applyLatencyAndError(ctx, fault); err != nil {
		return nil, err
	}
	if res == nil {
		return nil, &ports.RemoteError{HTTPStatus: 404, Message: "simulated resource not found"}
	}
	if err := validateExpectedValidators(res, opts); err != nil {
		return nil, err
	}
	limit, err := validateAndClampRange(res, start, end, fault.ForceRejectRanges)
	if err != nil {
		return nil, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	f.openStreams.Add(1)
	return &simRangeStream{
		fetcher:       f,
		res:           res,
		clock:         f.clock,
		ctx:           streamCtx,
		cancel:        cancel,
		pos:           start,
		limit:         limit,
		fault:         fault,
		readChunkSize: normalizeReadChunkSize(fault.ReadChunkSize),
	}, nil
}

func validateExpectedValidators(res *SimResource, opts ports.FetchOptions) error {
	if opts.ExpectedETag != "" && res.ETag != opts.ExpectedETag {
		return &ports.RemoteError{
			Kind:       ports.ErrSourceChanged,
			HTTPStatus: 412,
			Message:    fmt.Sprintf("ETag mismatch: expected %q, current %q", opts.ExpectedETag, res.ETag),
		}
	}
	if opts.ExpectedLastModified != "" && res.LastModified != opts.ExpectedLastModified {
		return &ports.RemoteError{
			Kind:       ports.ErrSourceChanged,
			HTTPStatus: 412,
			Message:    fmt.Sprintf("Last-Modified mismatch: expected %q, current %q", opts.ExpectedLastModified, res.LastModified),
		}
	}
	return nil
}

func validateAndClampRange(res *SimResource, start, end int64, forceReject bool) (int64, error) {
	isRanged := start > 0 || end >= 0
	if isRanged && (!res.AcceptRanges || forceReject) {
		return 0, ports.ErrUnsupportedRange
	}
	total := res.payloadLength()
	if isRanged && res.TotalLength >= 0 && start >= total {
		return 0, &ports.RemoteError{HTTPStatus: 416, Message: "requested range not satisfiable"}
	}
	limit := total
	if end > 0 && end < limit {
		limit = end
	}
	if start > limit {
		return start, nil
	}
	return limit, nil
}

func (f *SimRangeFetcher) prepareCall(
	ctx context.Context,
	op FetchOp,
	rawURI string,
	start, end int64,
	opts ports.FetchOptions,
) (string, *SimResource, SimFetchFault, error) {
	f.mu.Lock()
	f.callSeq++
	callIdx := f.callSeq
	if op == FetchOpProbe {
		f.probeCount++
	} else {
		f.fetchCount++
	}
	f.lastOpts[rawURI] = opts.Clone()
	resolvedURI, redirErr := f.resolveRedirectsLocked(rawURI, opts.MaxRedirects)
	var resSnap *SimResource
	if redirErr == nil {
		if r, ok := f.resources[resolvedURI]; ok {
			resSnap = r.snapshot()
		}
	}
	policy, hasPolicy := f.lookupPolicyLocked(rawURI, resolvedURI)
	hook := f.faultHook
	f.mu.Unlock()

	if redirErr != nil {
		return "", nil, SimFetchFault{}, redirErr
	}
	var fault SimFetchFault
	if hasPolicy {
		fault = f.evaluatePolicy(op, policy, resSnap, start, end)
	}
	if hook != nil {
		fault = hook(ctx, SimFetchCall{
			Op:        op,
			URI:       rawURI,
			Start:     start,
			End:       end,
			CallIndex: callIdx,
			Options:   opts.Clone(),
		})
	}
	return resolvedURI, resSnap, fault, nil
}

func (f *SimRangeFetcher) resolveRedirectsLocked(rawURI string, maxRedirects int) (string, error) {
	limit := maxRedirects
	if limit == 0 {
		limit = defaultMaxRedirects
	} else if limit < 0 {
		limit = 0
	}
	cur := rawURI
	for hops := 0; ; hops++ {
		next, ok := f.redirects[cur]
		if !ok {
			return cur, nil
		}
		if hops >= limit {
			return "", &ports.RemoteError{Kind: ports.ErrFatalRemote, Message: "too many redirects"}
		}
		cur = next
	}
}

func (f *SimRangeFetcher) lookupPolicyLocked(rawURI, resolvedURI string) (SimFetchFaultPolicy, bool) {
	if p, ok := f.policies[rawURI]; ok {
		return p, true
	}
	if resolvedURI != rawURI {
		if p, ok := f.policies[resolvedURI]; ok {
			return p, true
		}
	}
	if p, ok := f.policies[""]; ok {
		return p, true
	}
	return SimFetchFaultPolicy{}, false
}

func (f *SimRangeFetcher) evaluatePolicy(op FetchOp, p SimFetchFaultPolicy, res *SimResource, start, end int64) SimFetchFault {
	fault := SimFetchFault{
		Latency:           p.MinLatency,
		HTTPStatus:        p.HTTPStatus,
		RetryAfter:        p.RetryAfter,
		Err:               p.Err,
		ForceRejectRanges: p.ForceRejectRanges,
		BytesPerSecond:    p.BytesPerSecond,
		ReadChunkSize:     p.ReadChunkSize,
	}
	if f.rng == nil {
		return fault
	}
	if p.MaxLatency > p.MinLatency {
		fault.Latency = f.rng.DurationRange(p.MinLatency, p.MaxLatency)
	}
	if fault.Err == nil && fault.HTTPStatus == 0 {
		fault.HTTPStatus = pickProbabilisticStatus(f.rng, p)
	}
	if op != FetchOpRange || fault.Err != nil || fault.HTTPStatus != 0 || res == nil {
		return fault
	}
	applyStreamPolicyFaults(f.rng, p, res, start, end, &fault)
	return fault
}

func pickProbabilisticStatus(rng *SeededRand, p SimFetchFaultPolicy) int {
	switch {
	case p.FatalRate > 0 && rng.Chance(p.FatalRate):
		return 404
	case p.LinkExpiredRate > 0 && rng.Chance(p.LinkExpiredRate):
		codes := [3]int{401, 403, 410}
		return codes[rng.IntN(len(codes))]
	case p.TransientRate > 0 && rng.Chance(p.TransientRate):
		if rng.Bool() {
			return 429
		}
		return 503
	default:
		return 0
	}
}

func applyStreamPolicyFaults(rng *SeededRand, p SimFetchFaultPolicy, res *SimResource, start, end int64, fault *SimFetchFault) {
	span := computeExpectedSpan(res, start, end)
	if p.ThrottleRate > 0 && p.ThrottleBytesPerSecond > 0 && rng.Chance(p.ThrottleRate) {
		fault.BytesPerSecond = p.ThrottleBytesPerSecond
	}
	if p.StallRate > 0 && (p.StallDuration > 0 || p.StallForever) && rng.Chance(p.StallRate) {
		fault.HasStallAfter = true
		fault.StallAfterBytes = rng.Int64N(max(span, 1))
		fault.StallDuration = p.StallDuration
		fault.StallForever = p.StallForever
	}
	if p.MidStreamResetRate > 0 && span > 0 && rng.Chance(p.MidStreamResetRate) {
		fault.HasResetAfter = true
		fault.ResetAfterBytes = rng.Int64N(span)
	}
}

func computeExpectedSpan(res *SimResource, start, end int64) int64 {
	total := res.payloadLength()
	limit := total
	if end > 0 && end < limit {
		limit = end
	}
	if limit <= start {
		return 0
	}
	return limit - start
}

func (f *SimRangeFetcher) applyLatencyAndError(ctx context.Context, fault SimFetchFault) error {
	if fault.Latency > 0 && f.clock != nil {
		if err := f.clock.Sleep(ctx, fault.Latency); err != nil {
			return err
		}
	}
	if fault.Err != nil {
		return fault.Err
	}
	if fault.HTTPStatus >= 400 {
		return &ports.RemoteError{
			HTTPStatus: fault.HTTPStatus,
			RetryAfter: fault.RetryAfter,
			Message:    fmt.Sprintf("simulated HTTP %d", fault.HTTPStatus),
		}
	}
	return nil
}

type simRangeStream struct {
	fetcher       *SimRangeFetcher
	res           *SimResource
	clock         ports.Clock
	ctx           context.Context
	cancel        context.CancelFunc
	mu            sync.Mutex
	pos           int64
	limit         int64
	bytesRead     int64
	elapsedThrot  time.Duration
	stalledOnce   bool
	fault         SimFetchFault
	readChunkSize int
	closed        atomic.Bool
}

func (s *simRangeStream) Read(p []byte) (int, error) {
	if s.closed.Load() {
		return 0, fs.ErrClosed
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed.Load() {
		return 0, fs.ErrClosed
	}
	if err := s.maybeStallLocked(); err != nil {
		return 0, err
	}
	if s.fault.HasResetAfter && s.bytesRead >= s.fault.ResetAfterBytes {
		return 0, &ports.RemoteError{
			Kind:    ports.ErrTransientRemote,
			Message: "simulated TCP RST",
			Cause:   io.ErrUnexpectedEOF,
		}
	}
	if s.pos >= s.limit {
		return 0, io.EOF
	}
	n := s.nextReadSizeLocked(len(p))
	if err := s.applyThrottleLocked(n); err != nil {
		return 0, err
	}
	if s.closed.Load() {
		return 0, fs.ErrClosed
	}
	if s.res.Body != nil {
		copy(p[:n], s.res.Body[s.pos:s.pos+n])
	} else {
		FillDeterministic(s.res.ContentSeed, s.pos, p[:n])
	}
	s.pos += n
	s.bytesRead += n
	return int(n), nil
}

func (s *simRangeStream) maybeStallLocked() error {
	if !s.fault.HasStallAfter || s.stalledOnce || s.bytesRead < s.fault.StallAfterBytes {
		return nil
	}
	s.stalledOnce = true
	if s.fault.StallForever {
		<-s.ctx.Done()
		if s.closed.Load() {
			return fs.ErrClosed
		}
		return s.ctx.Err()
	}
	if s.fault.StallDuration > 0 && s.clock != nil {
		if err := s.clock.Sleep(s.ctx, s.fault.StallDuration); err != nil {
			if s.closed.Load() {
				return fs.ErrClosed
			}
			return err
		}
	}
	return nil
}

func (s *simRangeStream) nextReadSizeLocked(bufLen int) int64 {
	n := min(int64(bufLen), s.limit-s.pos)
	if s.readChunkSize > 0 && n > int64(s.readChunkSize) {
		n = int64(s.readChunkSize)
	}
	if s.fault.HasStallAfter && !s.stalledOnce && s.bytesRead < s.fault.StallAfterBytes {
		if remToStall := s.fault.StallAfterBytes - s.bytesRead; n > remToStall {
			n = remToStall
		}
	}
	if s.fault.HasResetAfter && s.bytesRead < s.fault.ResetAfterBytes {
		if remToReset := s.fault.ResetAfterBytes - s.bytesRead; n > remToReset {
			n = remToReset
		}
	}
	return max(n, 1)
}

func (s *simRangeStream) applyThrottleLocked(n int64) error {
	if s.fault.BytesPerSecond <= 0 || s.clock == nil || n <= 0 {
		return nil
	}
	targetElapsed := durationForBytesAtRate(s.bytesRead+n, s.fault.BytesPerSecond)
	delay := targetElapsed - s.elapsedThrot
	if delay <= 0 {
		return nil
	}
	if err := s.clock.Sleep(s.ctx, delay); err != nil {
		if s.closed.Load() {
			return fs.ErrClosed
		}
		return err
	}
	s.elapsedThrot = targetElapsed
	return nil
}

func durationForBytesAtRate(totalBytes, bytesPerSecond int64) time.Duration {
	if totalBytes <= 0 || bytesPerSecond <= 0 {
		return 0
	}
	wholeSecs := totalBytes / bytesPerSecond
	remBytes := totalBytes % bytesPerSecond
	fracDur := time.Duration(float64(remBytes) / float64(bytesPerSecond) * float64(time.Second))
	return time.Duration(wholeSecs)*time.Second + fracDur
}

func (s *simRangeStream) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	s.cancel()
	s.fetcher.openStreams.Add(-1)
	return nil
}

func normalizeReadChunkSize(sz int) int {
	if sz <= 0 {
		return defaultReadChunkBytes
	}
	return sz
}
