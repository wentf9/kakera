package hls

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.ProtocolSession      = (*Session)(nil)
	_ ports.LiveStoppableSession = (*Session)(nil)
)

const (
	maxBitfieldPieces  = 4096
	segmentReadChunkSz = 32 * kiB
	maxBackoffCap      = 30 * time.Second

	sessionModePending int32 = 0
	sessionModeVOD     int32 = 1
	sessionModeLive    int32 = 2
)

// Session 表示单个 HLS 任务正在执行的下载或直播录制会话。
//
//kakera:opaque
//kakera:failclosed
type Session struct {
	engine       *Engine
	taskSnapshot task.Task
	workDir      pathalg.LocalDir
	gidStr       string
	cb           ports.SessionCallbacks
	dlLimiter    *byteRateLimiter
	keys         *keyCache
	nursery      *conc.Nursery
	doneCh       chan struct{}
	hotSwapCh    chan struct{}
	progressCh   chan struct{}

	modeReadyOnce sync.Once
	modeReadyCh   chan struct{}
	liveMode      atomic.Int32

	finishRequested atomic.Bool
	finishOnce      sync.Once
	finishCh        chan struct{}

	limitStopOnce sync.Once
	limitStopCh   chan struct{}

	valid           bool
	stopped         atomic.Bool
	cancelRequested atomic.Bool
	completed       atomic.Bool
	activeConns     atomic.Int32
	readBytes       atomic.Int64

	stopMu sync.Mutex

	mu                 sync.RWMutex
	opts               option.EffectiveTaskOptions
	fetchOpts          ports.FetchOptions
	playlistOrigin     urlOrigin
	uris               []string
	uriGen             uint64
	metadataResolved   bool
	resolvedName       string
	stagingInitialized bool
	multiTrack         bool
	trackCount         int
	targetDests        []pathalg.LocalRootedDest
	partDests          []pathalg.LocalRootedDest
	selectedTracks     []bool
	mapCount           int
	segCount           int
	trackMapCounts     map[int]int
	trackSegCounts     map[int]int
	segDone            []bool
	fileCompleted      []int64
	stagedBytes        int64
	completedSegCnt    int64
	completedSegByte   int64
	progress           task.TaskProgress
	metrics            task.TaskLiveMetrics
	lastSampleAt       time.Time
	lastReadBytes      int64
}

func newSession(
	parentCtx context.Context,
	eng *Engine,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (*Session, error) {
	nursery, err := conc.NewNursery(parentCtx)
	if err != nil {
		return nil, err
	}
	taskCopy := t.Clone()
	optsCopy := opts.Clone()
	workDir := taskCopy.TempDir.OrElse(taskCopy.TargetDir)
	initialProg := taskCopy.Progress.Clone()
	initialProg.TotalLength = task.UnknownLength

	s := &Session{
		engine:         eng,
		taskSnapshot:   taskCopy,
		workDir:        workDir,
		gidStr:         taskCopy.ID.String(),
		cb:             cb,
		dlLimiter:      newByteRateLimiter(eng.cfg.Clock, optsCopy.MaxDownloadLimit.BytesPerSec()),
		keys:           newKeyCache(),
		nursery:        nursery,
		doneCh:         make(chan struct{}),
		hotSwapCh:      make(chan struct{}, 1),
		progressCh:     make(chan struct{}, 1),
		modeReadyCh:    make(chan struct{}),
		finishCh:       make(chan struct{}),
		limitStopCh:    make(chan struct{}),
		valid:          true,
		opts:           optsCopy,
		fetchOpts:      buildFetchOptions(optsCopy),
		uris:           slices.Clone(taskCopy.URIs),
		trackMapCounts: make(map[int]int),
		trackSegCounts: make(map[int]int),
		progress:       initialProg,
		lastSampleAt:   eng.cfg.Clock.Now(),
	}
	if err := eng.registerSession(s); err != nil {
		_ = nursery.Close()
		return nil, err
	}
	if err := nursery.Go(s.run); err != nil {
		eng.unregisterSession(s)
		_ = nursery.Close()
		return nil, err
	}
	return s, nil
}

// IsValid 返回会话句柄是否有效初始化。
func (s *Session) IsValid() bool {
	return s != nil && s.valid
}

// Pause 暂停会话并保留已暂存分片或直播续录状态。
func (s *Session) Pause(ctx context.Context) error {
	if !s.IsValid() {
		return ErrInvalidSession
	}
	return s.shutdown(ctx, false)
}

// Cancel 取消会话并在未完成交付时清理暂存分片与合并临时文件。
func (s *Session) Cancel(ctx context.Context) error {
	if !s.IsValid() {
		return ErrInvalidSession
	}
	return s.shutdown(ctx, true)
}

// FinishRecording 通知直播会话停止拉取新分片、刷盘已录数据并走完交付流程。
// 非直播会话或已终结会话会返回包装了 fsm.ErrIllegalTransition 的 ErrNotLiveSession。
func (s *Session) FinishRecording(ctx context.Context) error {
	if !s.IsValid() {
		return ErrInvalidSession
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.stopped.Load() || s.completed.Load() {
		return fmt.Errorf("%w: %w", ErrNotLiveSession, fsm.ErrIllegalTransition)
	}
	select {
	case <-s.modeReadyCh:
	case <-s.doneCh:
		return fmt.Errorf("%w: %w", ErrNotLiveSession, fsm.ErrIllegalTransition)
	case <-ctx.Done():
		return ctx.Err()
	}
	if s.stopped.Load() || s.completed.Load() || s.liveMode.Load() != sessionModeLive {
		return fmt.Errorf("%w: %w", ErrNotLiveSession, fsm.ErrIllegalTransition)
	}
	s.triggerLiveFinish()
	return nil
}

func (s *Session) setSessionMode(isLive bool) {
	if isLive {
		s.liveMode.Store(sessionModeLive)
	} else {
		s.liveMode.Store(sessionModeVOD)
	}
	s.markModeReady()
}

func (s *Session) markModeReady() {
	s.modeReadyOnce.Do(func() { close(s.modeReadyCh) })
}

func (s *Session) triggerLiveFinish() {
	s.finishRequested.Store(true)
	s.finishOnce.Do(func() { close(s.finishCh) })
}

func (s *Session) triggerLiveLimitStop() {
	s.limitStopOnce.Do(func() { close(s.limitStopCh) })
}

// UpdateOptions 热更新会话选项（限速、请求头、热替换播放列表 URI）。
func (s *Session) UpdateOptions(update ports.SessionUpdate) error {
	if !s.IsValid() {
		return ErrInvalidSession
	}
	if s.stopped.Load() {
		return nil
	}
	newURIs, hasURIs := update.URIs.Get()
	if hasURIs {
		if len(newURIs) == 0 {
			return fmt.Errorf("%w: hot-swap URI list must not be empty", ports.ErrInvalidArgument)
		}
		for _, u := range newURIs {
			if !isHotSwapPlaylistURI(u) {
				return fmt.Errorf("%w: %w: %s", ports.ErrInvalidArgument, ErrUnsupportedURI, redact.URL(u))
			}
		}
	}

	s.dlLimiter.SetLimit(update.Options.MaxDownloadLimit.BytesPerSec())

	s.mu.Lock()
	s.opts = update.Options.Clone()
	s.fetchOpts = buildFetchOptions(s.opts)
	if hasURIs {
		s.uris = slices.Clone(newURIs)
		s.uriGen++
	}
	s.mu.Unlock()

	if hasURIs {
		select {
		case s.hotSwapCh <- struct{}{}:
		default:
		}
	}
	return nil
}

// Snapshot 返回会话当前的瞬时进度快照与实时运行时指标。
func (s *Session) Snapshot() (task.TaskProgress, task.TaskLiveMetrics) {
	if !s.IsValid() {
		return task.TaskProgress{}, task.TaskLiveMetrics{}
	}
	if !s.stopped.Load() && !s.completed.Load() {
		return s.refreshSnapshot(false)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.progress.Clone(), s.metrics.Clone()
}

// Peers 返回对等节点列表（HLS 协议无 P2P 节点，恒返回空切片）。
func (s *Session) Peers() []ports.PeerInfo {
	if !s.IsValid() {
		return []ports.PeerInfo{}
	}
	return []ports.PeerInfo{}
}

func (s *Session) shutdown(ctx context.Context, cleanupFiles bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if cleanupFiles {
		s.cancelRequested.Store(true)
	}
	s.stopped.Store(true)
	s.nursery.Cancel(nil)

	select {
	case <-s.doneCh:
	case <-ctx.Done():
	}

	_ = s.nursery.Close()

	s.stopMu.Lock()
	defer s.stopMu.Unlock()

	s.keys.Clear()
	s.zeroTransientProgress()

	var cleanErr error
	if s.cancelRequested.Load() && !s.completed.Load() {
		s.mu.RLock()
		knownMaps := s.mapCount
		knownSegs := s.segCount
		knownTracks := s.trackCount
		trackMaps := maps.Clone(s.trackMapCounts)
		trackSegs := maps.Clone(s.trackSegCounts)
		partDests := slices.Clone(s.partDests)
		s.mu.RUnlock()
		cleanErr = errors.Join(
			cleanupStagingFull(s.engine.cfg.FS, s.workDir, s.gidStr, knownMaps, knownSegs, knownTracks, trackMaps, trackSegs),
			cleanupAllMergeTemps(s.engine.cfg.FS, s.workDir, s.gidStr, partDests),
		)
	}
	s.engine.unregisterSession(s)
	return cleanErr
}

func (s *Session) recordStagedItemComplete(item downloadItem, size int64) {
	s.mu.Lock()
	s.stagedBytes += size
	if s.multiTrack && item.trackIdx >= 0 && item.trackIdx < len(s.fileCompleted) {
		s.fileCompleted[item.trackIdx] += size
	}
	if !item.isMap && item.globalSegIdx >= 0 && item.globalSegIdx < len(s.segDone) && !s.segDone[item.globalSegIdx] {
		s.segDone[item.globalSegIdx] = true
		s.completedSegCnt++
		s.completedSegByte += size
	}
	s.mu.Unlock()

	select {
	case s.progressCh <- struct{}{}:
	default:
	}
}

func (s *Session) recordLiveTrackWritten(trackIdx int, newOffset int64, deltaBytes int64) {
	s.mu.Lock()
	s.stagedBytes += deltaBytes
	if s.multiTrack && trackIdx >= 0 && trackIdx < len(s.fileCompleted) {
		s.fileCompleted[trackIdx] = newOffset
	}
	s.mu.Unlock()

	select {
	case s.progressCh <- struct{}{}:
	default:
	}
}

func (s *Session) refreshSnapshot(emit bool) (task.TaskProgress, task.TaskLiveMetrics) {
	now := s.engine.cfg.Clock.Now()
	curRead := s.readBytes.Load()
	conns := int(max(s.activeConns.Load(), 0))

	s.mu.Lock()
	elapsed := now.Sub(s.lastSampleAt).Seconds()
	dlSpeed := s.metrics.DownloadSpeed
	if elapsed > 0 {
		delta := curRead - s.lastReadBytes
		if delta > 0 {
			dlSpeed = int64(float64(delta) / elapsed)
		} else {
			dlSpeed = 0
		}
		s.lastSampleAt = now
		s.lastReadBytes = curRead
	}
	bf, numPieces := buildSegmentBitfield(s.segDone)
	var pieceLen int64
	if s.completedSegCnt > 0 {
		pieceLen = max(s.completedSegByte/s.completedSegCnt, 1)
	}
	if !s.completed.Load() {
		s.progress.TotalLength = task.UnknownLength
		s.progress.CompletedLength = max(s.stagedBytes, 0)
		if s.multiTrack && len(s.fileCompleted) > 0 {
			s.metrics.FileCompletedLengths = slices.Clone(s.fileCompleted)
		} else {
			s.metrics.FileCompletedLengths = nil
		}
	}
	s.metrics.DownloadSpeed = max(dlSpeed, 0)
	s.metrics.UploadSpeed = 0
	s.metrics.Connections = conns
	s.metrics.NumSeeders = 0
	s.progress.PieceLength = pieceLen
	s.progress.NumPieces = numPieces
	s.progress.Bitfield = bf
	snap := s.progress.Clone()
	metrics := s.metrics.Clone()
	s.mu.Unlock()

	if emit && !s.stopped.Load() && snap.Validate() == nil {
		s.cb.OnProgress(snap, metrics)
	}
	return snap, metrics
}

func (s *Session) zeroTransientProgress() {
	s.mu.Lock()
	s.metrics.DownloadSpeed = 0
	s.metrics.UploadSpeed = 0
	s.metrics.Connections = 0
	s.metrics.NumSeeders = 0
	s.mu.Unlock()
}

func (s *Session) reportTerminalError(ctx context.Context, err error) {
	if err == nil || ctx.Err() != nil || s.stopped.Load() {
		return
	}
	s.zeroTransientProgress()
	s.cb.OnError(errorKindForHLS(err), err)
}

func (s *Session) computeWorkerCount() int {
	opts := s.currentOptions()
	w := min(opts.Split, opts.MaxConnectionPerServer)
	if w < 1 {
		w = 1
	}
	if capLimit := s.engine.cfg.MaxWorkersCap; capLimit > 0 && w > capLimit {
		w = capLimit
	}
	return w
}

func (s *Session) currentOptions() option.EffectiveTaskOptions {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.opts.Clone()
}

func (s *Session) currentFetchOptions() ports.FetchOptions {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.fetchOpts.Clone()
}

func (s *Session) setPlaylistOrigin(origin urlOrigin) {
	s.mu.Lock()
	s.playlistOrigin = origin
	s.mu.Unlock()
}

func (s *Session) currentPlaylistOrigin() urlOrigin {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.playlistOrigin
}

func (s *Session) fetchOptionsForURI(targetURI string, enforceOrigin, allowCreds bool) ports.FetchOptions {
	opts := s.currentFetchOptions()
	if !enforceOrigin {
		return opts
	}
	if !allowCreds {
		return stripCredentialHeaders(opts)
	}
	origin := s.currentPlaylistOrigin()
	targetOrigin, err := parseURLOrigin(targetURI)
	if err != nil || !origin.allowsCredentials(targetOrigin) {
		return stripCredentialHeaders(opts)
	}
	return opts
}

type urlOrigin struct {
	scheme string
	host   string
	port   string
	valid  bool
}

func parseURLOrigin(rawURI string) (urlOrigin, error) {
	u, err := parseStrictHTTPURL(rawURI)
	if err != nil {
		return urlOrigin{}, err
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return urlOrigin{
		scheme: scheme,
		host:   host,
		port:   port,
		valid:  true,
	}, nil
}

func (o urlOrigin) allowsCredentials(target urlOrigin) bool {
	if !o.valid || !target.valid {
		return false
	}
	if o.scheme == "https" && target.scheme == "http" {
		return false
	}
	return o.host == target.host && o.port == target.port
}

func stripCredentialHeaders(opts ports.FetchOptions) ports.FetchOptions {
	if len(opts.Headers) == 0 {
		return opts
	}
	for k := range opts.Headers {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "authorization", "proxy-authorization", "cookie":
			delete(opts.Headers, k)
		}
	}
	return opts
}

func (s *Session) currentURIsAndGen() ([]string, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.uris), s.uriGen
}

func (s *Session) hasPendingHotSwap(seenGen uint64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.uriGen != seenGen
}

func buildFetchOptions(opts option.EffectiveTaskOptions) ports.FetchOptions {
	var hdrs map[string][]string
	if len(opts.Header) > 0 {
		hdrs = make(map[string][]string, len(opts.Header))
		for _, line := range opts.Header {
			name, val, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			key := textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(name))
			if key == "" {
				continue
			}
			hdrs[key] = append(hdrs[key], strings.TrimSpace(val))
		}
	}
	return ports.FetchOptions{
		Headers:        hdrs,
		UserAgent:      opts.UserAgent,
		Referer:        opts.Referer,
		ProxyOverride:  opts.ProxyOverride,
		ConnectTimeout: opts.ConnectTimeout,
		RequestTimeout: opts.Timeout,
		SkipVerifyTLS:  !opts.CheckCertificate,
	}
}

func buildSegmentBitfield(segDone []bool) ([]byte, int) {
	total := len(segDone)
	if total == 0 {
		return nil, 0
	}
	if total <= maxBitfieldPieces {
		bf := make([]byte, (total+7)/8)
		for i, done := range segDone {
			if done {
				bf[i/8] |= 1 << (7 - uint(i%8))
			}
		}
		return bf, total
	}
	numPieces := maxBitfieldPieces
	bf := make([]byte, (numPieces+7)/8)
	for p := range numPieces {
		start := p * total / numPieces
		end := (p + 1) * total / numPieces
		if end <= start {
			end = min(start+1, total)
		}
		allDone := true
		for i := start; i < end; i++ {
			if !segDone[i] {
				allDone = false
				break
			}
		}
		if allDone {
			bf[p/8] |= 1 << (7 - uint(p%8))
		}
	}
	return bf, numPieces
}
