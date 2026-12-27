package extproto

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

const (
	kiB = 1 << 10
	miB = 1 << 20
)

const (
	DefaultPartSuffix             = ".part"
	DefaultMaxWorkersCap          = 16
	DefaultMaxRecursiveDepth      = 16
	DefaultMaxRecursiveFiles      = 4096
	DefaultMaxListingBytes        = 16 * miB
	defaultMinSplitSize           = 2 * miB
	fsPageAlignBytes              = 4 * kiB
	maxRetryBackoffCap            = 30 * time.Second
	defaultDirPerm                = 0o755
	defaultTickInterval           = 200 * time.Millisecond
	defaultCheckpointSyncInterval = time.Second
	defaultStreamBufBytes         = 32 * kiB
	defaultRateBurstBytes         = 16 * kiB
	defaultConnectTimeout         = 15 * time.Second
	defaultRequestTimeout         = 30 * time.Second
	defaultShutdownTimeout        = 5 * time.Second
)

type BaseConfig struct {
	FS                ports.ScopedRootFS
	SinkFactory       ports.DiskSinkFactory
	Clock             ports.Clock
	Logger            *slog.Logger
	PartSuffix        string
	MaxWorkersCap     int
	MaxRecursiveDepth int
	MaxRecursiveFiles int
	MaxListingBytes   int64
}

func validateBaseConfig(cfg BaseConfig) (BaseConfig, error) {
	if cfg.FS == nil {
		return BaseConfig{}, fmt.Errorf("%w: %w: FS is required", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	flavor := cfg.FS.LocalPathFlavor()
	if !flavor.IsValid() {
		return BaseConfig{}, fmt.Errorf("%w: %w: FS has invalid path flavor %v", ErrInvalidConfig, ports.ErrInvalidArgument, flavor)
	}
	if cfg.SinkFactory == nil {
		return BaseConfig{}, fmt.Errorf("%w: %w: SinkFactory is required", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if cfg.Clock == nil {
		return BaseConfig{}, fmt.Errorf("%w: %w: Clock is required", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	if err := validateBaseLimits(cfg); err != nil {
		return BaseConfig{}, err
	}
	norm := cfg
	if norm.PartSuffix == "" {
		norm.PartSuffix = DefaultPartSuffix
	}
	if err := pathalg.ValidatePartSuffixFor(norm.PartSuffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return BaseConfig{}, fmt.Errorf("%w: %w: invalid PartSuffix %q: %w", ErrInvalidConfig, ports.ErrInvalidArgument, norm.PartSuffix, err)
	}
	if norm.Logger == nil {
		norm.Logger = slog.New(slog.DiscardHandler)
	}
	if norm.MaxWorkersCap == 0 {
		norm.MaxWorkersCap = DefaultMaxWorkersCap
	}
	if norm.MaxRecursiveDepth == 0 {
		norm.MaxRecursiveDepth = DefaultMaxRecursiveDepth
	}
	if norm.MaxRecursiveFiles == 0 {
		norm.MaxRecursiveFiles = DefaultMaxRecursiveFiles
	}
	if norm.MaxListingBytes == 0 {
		norm.MaxListingBytes = DefaultMaxListingBytes
	}
	return norm, nil
}

func validateBaseLimits(cfg BaseConfig) error {
	switch {
	case cfg.MaxWorkersCap < 0:
		return fmt.Errorf("%w: %w: MaxWorkersCap must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.MaxRecursiveDepth < 0:
		return fmt.Errorf("%w: %w: MaxRecursiveDepth must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.MaxRecursiveFiles < 0:
		return fmt.Errorf("%w: %w: MaxRecursiveFiles must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.MaxListingBytes < 0:
		return fmt.Errorf("%w: %w: MaxListingBytes must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	default:
		return nil
	}
}

type engineLifecycle struct {
	mu       sync.Mutex
	sessions map[*Session]struct{}
	closed   atomic.Bool

	dlLimitMu             sync.RWMutex
	globalDownloadLimiter ports.RateLimiter

	credMu sync.RWMutex
}

func (l *engineLifecycle) setGlobalDownloadLimiter(lim ports.RateLimiter) {
	l.dlLimitMu.Lock()
	l.globalDownloadLimiter = lim
	l.dlLimitMu.Unlock()
}

func (l *engineLifecycle) currentGlobalDownloadLimiter() ports.RateLimiter {
	if l == nil {
		return nil
	}
	l.dlLimitMu.RLock()
	lim := l.globalDownloadLimiter
	l.dlLimitMu.RUnlock()
	return lim
}

func newEngineLifecycle() engineLifecycle {
	return engineLifecycle{
		sessions: make(map[*Session]struct{}),
	}
}

func (l *engineLifecycle) register(s *Session) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed.Load() {
		return ErrEngineClosed
	}
	l.sessions[s] = struct{}{}
	return nil
}

func (l *engineLifecycle) unregister(s *Session) {
	l.mu.Lock()
	delete(l.sessions, s)
	l.mu.Unlock()
}

func (l *engineLifecycle) closeAll(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if l.closed.Swap(true) {
		return nil
	}
	l.mu.Lock()
	active := make([]*Session, 0, len(l.sessions))
	for s := range l.sessions {
		active = append(active, s)
	}
	clear(l.sessions)
	l.mu.Unlock()

	if len(active) == 0 {
		return nil
	}
	errs := make([]error, len(active))
	_ = conc.RunWait(ctx, func(runCtx context.Context, n *conc.Nursery) error {
		for i, sess := range active {
			idx := i
			target := sess
			_ = n.Go(func(gCtx context.Context) error {
				errs[idx] = target.Pause(gCtx)
				return nil
			})
		}
		return nil
	})
	return errors.Join(errs...)
}

func resolveTargetAndPartDest(
	t *task.Task,
	opts option.EffectiveTaskOptions,
	suggestedName string,
	rawURI string,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (targetDest, partDest pathalg.LocalRootedDest, err error) {
	var zero pathalg.LocalRootedDest
	if err := pathalg.ValidatePartSuffixFor(partSuffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return zero, zero, err
	}
	maxBaseBytes := pathalg.MaxComponentBytes - len(partSuffix)
	if len(t.Files) > 0 && t.Files[0].RelPath.IsValid() && t.Files[0].RelPath.Flavor() == flavor {
		targetDest = t.Files[0].RelPath
		partDest, err = targetDest.WithSuffix(partSuffix)
		if err != nil {
			return zero, zero, err
		}
		return targetDest, partDest, nil
	}

	if outRaw, ok := opts.Out.Get(); ok && strings.TrimSpace(outRaw) != "" {
		targetDest, err = resolveExplicitOutDest(outRaw, maxBaseBytes, partSuffix, flavor)
		if err != nil {
			return zero, zero, err
		}
	} else {
		rawName := extractUntrustedBase(suggestedName)
		if rawName == "" {
			rawName = extractURLBaseName(rawURI)
		}
		if rawName == "" {
			rawName = pathalg.DefaultSanitizedFileName
		}
		sanitized := pathalg.SanitizeFileNameWithMaxBytesFor(rawName, maxBaseBytes, flavor)
		targetDest, err = pathalg.LocalRootedDestFromComponentsFor(flavor, sanitized)
		if err != nil {
			return zero, zero, err
		}
	}

	partDest, err = targetDest.WithSuffix(partSuffix)
	if err != nil {
		return zero, zero, err
	}
	return targetDest, partDest, nil
}

func resolveExplicitOutDest(
	outRaw string,
	maxBaseBytes int,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (pathalg.LocalRootedDest, error) {
	var zero pathalg.LocalRootedDest
	dest, err := pathalg.ParseLocalRootedDestFor(outRaw, flavor)
	if err == nil {
		if _, sufErr := dest.WithSuffix(partSuffix); sufErr == nil {
			return dest, nil
		}
		sanitizedBase := pathalg.SanitizeFileNameWithMaxBytesFor(dest.Base(), maxBaseBytes, flavor)
		return dest.WithBase(sanitizedBase)
	}
	if errors.Is(err, pathalg.ErrPathTraversal) ||
		errors.Is(err, pathalg.ErrContainsNUL) ||
		errors.Is(err, pathalg.ErrInvalidUTF8) ||
		strings.ContainsAny(outRaw, `/\`) {
		return zero, err
	}
	sanitized := pathalg.SanitizeFileNameWithMaxBytesFor(outRaw, maxBaseBytes, flavor)
	return pathalg.LocalRootedDestFromComponentsFor(flavor, sanitized)
}

func extractUntrustedBase(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if idx := strings.LastIndexAny(trimmed, `/\`); idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	trimmed = strings.TrimSpace(trimmed)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return ""
	}
	return trimmed
}

func extractURLBaseName(rawURI string) string {
	u, err := url.Parse(rawURI)
	if err != nil {
		return ""
	}
	p := strings.TrimRight(u.Path, "/")
	if p == "" {
		return ""
	}
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		p = p[idx+1:]
	}
	if decoded, err := url.PathUnescape(p); err == nil && decoded != "" {
		p = decoded
	}
	return extractUntrustedBase(p)
}

func computeInitialResumeRanges(prior task.TaskProgress, meta remoteResource, allowContinue bool) (covered []interval.Range, reset bool) {
	if prior.Segments.IsEmpty() {
		return nil, false
	}
	if !allowContinue || !meta.AcceptRanges || meta.TotalLength <= 0 {
		return nil, true
	}
	if prior.TotalLength >= 0 && meta.TotalLength != prior.TotalLength {
		return nil, true
	}
	if prior.ETag != "" && meta.ETag != prior.ETag {
		return nil, true
	}
	if prior.LastModified != "" && meta.LastModified != prior.LastModified {
		return nil, true
	}
	ranges := prior.Segments.Ranges()
	if len(ranges) == 0 {
		return nil, true
	}
	for _, r := range ranges {
		if !r.IsValid() || r.End > meta.TotalLength {
			return nil, true
		}
	}
	return ranges, false
}

func computeInitialResumeOffset(prior task.TaskProgress, meta remoteResource, allowContinue bool) (int64, bool) {
	covered, reset := computeInitialResumeRanges(prior, meta, allowContinue)
	if reset {
		return 0, true
	}
	if len(covered) == 0 {
		return 0, false
	}
	if covered[0].Start != 0 {
		return 0, true
	}
	return covered[0].End, false
}

func maxRangeEnd(ranges []interval.Range) int64 {
	var maxEnd int64
	for _, r := range ranges {
		if r.End > maxEnd {
			maxEnd = r.End
		}
	}
	return maxEnd
}

func reconcilePartFileInRoot(
	root ports.RootHandle,
	partDest pathalg.LocalRootedDest,
	fileLen int64,
	covered []interval.Range,
	allowZeroComplete bool,
) (resolvedCovered []interval.Range, existingSize int64, alreadyComplete bool, partReset bool, err error) {
	info, statErr := root.Lstat(partDest)
	if errors.Is(statErr, ports.ErrNotFound) {
		return nil, 0, false, len(covered) > 0, nil
	}
	if statErr != nil {
		return nil, 0, false, false, statErr
	}
	if info.IsDir {
		return nil, 0, false, false, fmt.Errorf("%w: temporary path %s is a directory", ports.ErrInvalidArgument, partDest.SlashPath())
	}
	if info.IsSymlink {
		return nil, 0, false, false, fmt.Errorf("%w: temporary path %s is a symlink", ports.ErrInvalidArgument, partDest.SlashPath())
	}
	if fileLen == 0 {
		if allowZeroComplete && info.Size == 0 {
			return nil, 0, true, false, nil
		}
		if remErr := root.Remove(partDest); remErr != nil && !errors.Is(remErr, ports.ErrNotFound) {
			return nil, 0, false, false, remErr
		}
		return nil, 0, false, len(covered) > 0, nil
	}
	maxEnd := maxRangeEnd(covered)
	if fileLen < 0 || len(covered) == 0 || info.Size < maxEnd {
		if remErr := root.Remove(partDest); remErr != nil && !errors.Is(remErr, ports.ErrNotFound) {
			return nil, 0, false, false, remErr
		}
		return nil, 0, false, len(covered) > 0, nil
	}
	covSet, setErr := interval.New(covered...)
	if setErr != nil {
		if remErr := root.Remove(partDest); remErr != nil && !errors.Is(remErr, ports.ErrNotFound) {
			return nil, 0, false, false, remErr
		}
		return nil, 0, false, true, nil
	}
	complete := covSet.TotalCovered() == fileLen && covSet.ContainsRange(0, fileLen)
	return covSet.Ranges(), info.Size, complete, false, nil
}

func preparePartFileForRanges(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	partDest pathalg.LocalRootedDest,
	totalLen int64,
	covered []interval.Range,
) (resolvedCovered []interval.Range, partReset bool, err error) {
	if err := fs.EnsureRoot(workDir, defaultDirPerm); err != nil {
		return nil, false, err
	}
	var existingSize int64
	err = fs.WithRoot(workDir, func(root ports.RootHandle) error {
		var rErr error
		resolvedCovered, existingSize, _, partReset, rErr = reconcilePartFileInRoot(root, partDest, totalLen, covered, false)
		return rErr
	})
	if err != nil {
		return nil, false, err
	}
	space, err := fs.StatSpace(workDir)
	if err != nil {
		return nil, false, err
	}
	if totalLen > 0 {
		needed := max(totalLen-existingSize, int64(0))
		if uint64(needed) > space.AvailableBytes {
			return nil, false, fmt.Errorf("%w: need %d bytes, available %d bytes", ports.ErrInsufficientSpace, needed, space.AvailableBytes)
		}
	}
	return slices.Clone(resolvedCovered), partReset, nil
}

func preparePartFileAndSpace(
	fs ports.ScopedRootFS,
	workDir pathalg.LocalDir,
	partDest pathalg.LocalRootedDest,
	totalLen int64,
	resumeOffset int64,
) (resolvedOffset int64, partReset bool, err error) {
	var covered []interval.Range
	if resumeOffset > 0 {
		covered = []interval.Range{{Start: 0, End: resumeOffset}}
	}
	resolved, partReset, err := preparePartFileForRanges(fs, workDir, partDest, totalLen, covered)
	if err != nil {
		return 0, false, err
	}
	if len(resolved) == 0 || resolved[0].Start != 0 {
		return 0, partReset, nil
	}
	return resolved[0].End, partReset, nil
}

func computeWorkerCount(opts option.EffectiveTaskOptions, capLimit int) int {
	if capLimit <= 0 {
		capLimit = DefaultMaxWorkersCap
	}
	split := opts.Split
	if split <= 0 {
		split = 1
	}
	maxConn := opts.MaxConnectionPerServer
	if maxConn <= 0 {
		maxConn = 1
	}
	return min(max(min(split, maxConn), 1), capLimit)
}

func effectiveMinSplitSize(opts option.EffectiveTaskOptions) int64 {
	if n := opts.MinSplitSize.Bytes(); n > 0 {
		return max(n, int64(fsPageAlignBytes))
	}
	return defaultMinSplitSize
}

func computeRetryBackoff(base time.Duration, attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter < 0 {
		retryAfter = 0
	}
	if base <= 0 {
		return min(retryAfter, maxRetryBackoffCap)
	}
	if base >= maxRetryBackoffCap {
		return maxRetryBackoffCap
	}
	shift := max(min(attempt-1, 4), 0)
	d := min(base<<uint(shift), maxRetryBackoffCap)
	if retryAfter > d {
		d = min(retryAfter, maxRetryBackoffCap)
	}
	return d
}

// splitAuthorityScheme avoids url.Parse so bool-returning CanHandle satisfies kakeravet/failclosed's no-error-swallowing rule.
func splitAuthorityScheme(raw string, prefixes ...string) (authority, rest string, ok bool) {
	if raw == "" || strings.TrimSpace(raw) != raw || hasControlChars(raw) {
		return "", "", false
	}
	lower := strings.ToLower(raw)
	for _, p := range prefixes {
		if !strings.HasPrefix(lower, p) {
			continue
		}
		after := raw[len(p):]
		if after == "" {
			return "", "", false
		}
		slashIdx := strings.IndexByte(after, '/')
		if slashIdx < 0 {
			return after, "", true
		}
		auth := after[:slashIdx]
		if auth == "" {
			return "", "", false
		}
		return auth, after[slashIdx:], true
	}
	return "", "", false
}

func hasControlChars(s string) bool {
	for i := range len(s) {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func connectTimeoutFor(opts option.EffectiveTaskOptions) time.Duration {
	if d := opts.ConnectTimeout.Std(); d > 0 {
		return d
	}
	return defaultConnectTimeout
}

func requestTimeoutFor(opts option.EffectiveTaskOptions) time.Duration {
	if d := opts.Timeout.Std(); d > 0 {
		return d
	}
	return defaultRequestTimeout
}

func effectiveDeadline(now time.Time, ctx context.Context, timeout time.Duration) time.Time {
	var dl time.Time
	if timeout > 0 {
		dl = now.Add(timeout)
	}
	if ctx != nil {
		if ctxDL, ok := ctx.Deadline(); ok && (dl.IsZero() || ctxDL.Before(dl)) {
			dl = ctxDL
		}
	}
	return dl
}

func applyCustomHTTPHeaders(req *http.Request, opts option.EffectiveTaskOptions) {
	for _, line := range opts.Header {
		name, val, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(name))
		if key == "" || hasControlChars(key) || hasControlChars(val) {
			continue
		}
		req.Header.Add(key, strings.TrimSpace(val))
	}
	if opts.UserAgent != "" && req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", opts.UserAgent)
	}
	if ref, ok := opts.Referer.Get(); ok && ref != "" && req.Header.Get("Referer") == "" {
		req.Header.Set("Referer", ref)
	}
	req.Header.Set("Accept-Encoding", "identity")
}

type byteRateLimiter = sys.ByteRateLimiter

func newByteRateLimiter(clock ports.Clock, bps int64) *byteRateLimiter {
	return sys.NewByteRateLimiter(clock, bps, defaultRateBurstBytes)
}

func ensureEmptyPartFile(ctx context.Context, base BaseConfig, workDir pathalg.LocalDir, partDest pathalg.LocalRootedDest) error {
	sink, err := base.SinkFactory.OpenSink(ctx, ports.DiskSinkConfig{
		Dir:         workDir,
		Dest:        partDest,
		TotalLength: 0,
		Preallocate: false,
	})
	if err != nil {
		return err
	}
	flushErr := sink.FlushAndSync(ctx)
	closeErr := sink.Close()
	if errors.Is(flushErr, ports.ErrSinkClosed) {
		flushErr = nil
	}
	if errors.Is(closeErr, ports.ErrSinkClosed) {
		closeErr = nil
	}
	return errors.Join(flushErr, closeErr)
}

func (s *Session) prepareSingleFilePlan(
	ctx context.Context,
	meta remoteResource,
	remoteKey string,
) (plan *transferPlan, alreadyComplete bool, err error) {
	if meta.TotalLength < 0 {
		return nil, false, fmt.Errorf("%w: prepareSingleFilePlan requires known non-negative TotalLength (got %d)", ports.ErrInvalidArgument, meta.TotalLength)
	}
	opts := s.currentOptions()
	flavor := s.base.FS.LocalPathFlavor()

	targetDest, partDest, err := resolveTargetAndPartDest(
		&s.taskSnapshot, opts, meta.SuggestedName, s.primaryURI(), s.base.PartSuffix, flavor,
	)
	if err != nil {
		return nil, false, err
	}

	covered, validatorReset := computeInitialResumeRanges(s.taskSnapshot.Progress, meta, opts.Continue)
	resolvedCovered, diskReset, err := preparePartFileForRanges(
		s.base.FS, s.workDir, partDest, meta.TotalLength, covered,
	)
	if err != nil {
		return nil, false, err
	}
	resetProgress := validatorReset || diskReset

	var covTotal int64
	var missing []interval.Range
	if meta.TotalLength > 0 {
		covSet, _ := interval.New(resolvedCovered...)
		covTotal = covSet.TotalCovered()
		missing = covSet.Missing(meta.TotalLength)
	}

	s.applySingleFilePlanState(targetDest, partDest, meta, resolvedCovered, covTotal)

	resolved := ports.ResolvedMetadata{
		Name:          targetDest.Base(),
		TotalLength:   meta.TotalLength,
		ETag:          meta.ETag,
		LastModified:  meta.LastModified,
		AcceptRanges:  meta.AcceptRanges,
		ResetProgress: resetProgress,
		Files: []task.TaskFile{{
			Index:           1,
			RelPath:         targetDest,
			Length:          meta.TotalLength,
			CompletedLength: covTotal,
			Selected:        true,
		}},
	}
	if err := s.cb.OnMetadataResolved(ctx, resolved); err != nil {
		return nil, false, err
	}
	s.cb.OnStateHint(task.StateActive)

	fileItem := transferFileItem{
		Index:          1,
		RelPath:        targetDest,
		PartDest:       partDest,
		RemoteKey:      remoteKey,
		Length:         meta.TotalLength,
		ETag:           meta.ETag,
		LastModified:   meta.LastModified,
		AcceptRanges:   meta.AcceptRanges,
		Selected:       true,
		InitialCovered: resolvedCovered,
	}
	plan = &transferPlan{
		Name:          targetDest.Base(),
		TotalLength:   meta.TotalLength,
		ETag:          meta.ETag,
		LastModified:  meta.LastModified,
		AcceptRanges:  meta.AcceptRanges,
		ResetProgress: resetProgress,
		Files:         []transferFileItem{fileItem},
	}

	if meta.TotalLength == 0 {
		if err := ensureEmptyPartFile(ctx, s.base, s.workDir, partDest); err != nil {
			return nil, false, err
		}
		plan.Files[0].AlreadyDone = true
		return plan, true, nil
	}
	if meta.TotalLength > 0 && len(missing) == 0 {
		s.progMu.Lock()
		s.alreadySynced = true
		s.progMu.Unlock()
		plan.Files[0].AlreadyDone = true
		return plan, true, nil
	}
	plan.Pending = make([]filePendingRange, 0, len(missing))
	for _, r := range missing {
		plan.Pending = append(plan.Pending, filePendingRange{fileIdx: 0, r: r})
	}
	return plan, false, nil
}

func (s *Session) applySingleFilePlanState(
	targetDest, partDest pathalg.LocalRootedDest,
	meta remoteResource,
	resolvedCovered []interval.Range,
	covTotal int64,
) {
	s.sinkMu.Lock()
	s.targetDest = targetDest
	s.partDest = partDest
	s.sinkMu.Unlock()

	s.progMu.Lock()
	s.totalLength = meta.TotalLength
	s.etag = meta.ETag
	s.lastModified = meta.LastModified
	s.acceptRanges = meta.AcceptRanges
	s.fileLayouts = nil
	s.flushed.resetRanges(resolvedCovered)
	s.durable.resetRanges(resolvedCovered)
	s.lastAckBytes = covTotal
	now := s.base.Clock.Now()
	s.lastSampleAt = now
	s.lastSyncAt = now
	s.progMu.Unlock()
}
