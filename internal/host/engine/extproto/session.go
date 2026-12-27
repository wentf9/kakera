package extproto

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type remoteResource struct {
	SuggestedName string
	TotalLength   int64
	ETag          string
	LastModified  string
	AcceptRanges  bool
}

type fileVirtualLayout struct {
	virtualStart int64
	length       int64
	selected     bool
}

type transferRunner func(ctx context.Context, s *Session) error

//kakera:opaque
//kakera:failclosed
type Session struct {
	base        BaseConfig
	protocol    task.Protocol
	canHandle   func(string) bool
	unregister  func(*Session)
	globalLimit func() ports.RateLimiter
	runner      transferRunner

	taskSnapshot task.Task
	workDir      pathalg.LocalDir
	cb           ports.SessionCallbacks
	dlLimiter    *byteRateLimiter
	nursery      *conc.Nursery
	doneCh       chan struct{}
	valid        bool

	stopped        atomic.Bool
	pauseRequested atomic.Bool

	optsMu sync.RWMutex
	opts   option.EffectiveTaskOptions
	uris   []string

	sinkMu     sync.Mutex
	sink       ports.DiskSink
	sinkPool   *fileSinkPool
	sinkClosed bool
	targetDest pathalg.LocalRootedDest
	partDest   pathalg.LocalRootedDest

	activeConns atomic.Int32

	progMu        sync.Mutex
	flushed       ackRangeTracker
	durable       ackRangeTracker
	fileLayouts   []fileVirtualLayout
	totalLength   int64
	etag          string
	lastModified  string
	acceptRanges  bool
	progress      task.TaskProgress
	metrics       task.TaskLiveMetrics
	lastSampleAt  time.Time
	lastAckBytes  int64
	lastEmitAt    time.Time
	lastSyncAt    time.Time
	emittedOnce   bool
	alreadySynced bool
}

var _ ports.ProtocolSession = (*Session)(nil)

func startSession(
	parentCtx context.Context,
	base BaseConfig,
	proto task.Protocol,
	canHandle func(string) bool,
	life *engineLifecycle,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
	runner transferRunner,
) (*Session, error) {
	if parentCtx == nil || t == nil || cb == nil {
		return nil, fmt.Errorf("%w: ctx, task, and callbacks are required", ports.ErrInvalidArgument)
	}
	if err := parentCtx.Err(); err != nil {
		return nil, err
	}
	if t.Protocol != proto {
		return nil, fmt.Errorf("%w: expected protocol %s, got %s", ports.ErrInvalidArgument, proto, t.Protocol)
	}
	if !t.TargetDir.IsValid() || t.TargetDir.Flavor() != base.FS.LocalPathFlavor() {
		return nil, fmt.Errorf("%w: target directory is invalid or flavor mismatched", ports.ErrInvalidArgument)
	}
	if tmp, ok := t.TempDir.Get(); ok && (!tmp.IsValid() || tmp.Flavor() != base.FS.LocalPathFlavor()) {
		return nil, fmt.Errorf("%w: temp directory is invalid or flavor mismatched", ports.ErrInvalidArgument)
	}
	if len(t.URIs) == 0 || !canHandle(t.URIs[0]) {
		return nil, fmt.Errorf("%w: task has no valid %s URI", ErrUnsupportedURI, proto)
	}

	nursery, err := conc.NewNursery(parentCtx)
	if err != nil {
		return nil, err
	}
	taskCopy := t.Clone()
	optsCopy := opts.Clone()
	workDir := taskCopy.TempDir.OrElse(taskCopy.TargetDir)
	now := base.Clock.Now()

	s := &Session{
		base:         base,
		protocol:     proto,
		canHandle:    canHandle,
		unregister:   life.unregister,
		globalLimit:  life.currentGlobalDownloadLimiter,
		runner:       runner,
		taskSnapshot: taskCopy,
		workDir:      workDir,
		cb:           cb,
		dlLimiter:    newByteRateLimiter(base.Clock, optsCopy.MaxDownloadLimit.BytesPerSec()),
		nursery:      nursery,
		doneCh:       make(chan struct{}),
		valid:        true,
		opts:         optsCopy,
		uris:         slices.Clone(taskCopy.URIs),
		totalLength:  task.UnknownLength,
		progress:     taskCopy.Progress.Clone(),
		lastSampleAt: now,
		lastEmitAt:   now,
	}
	if err := life.register(s); err != nil {
		_ = nursery.Close()
		return nil, err
	}
	if err := nursery.Go(s.run); err != nil {
		life.unregister(s)
		_ = nursery.Close()
		return nil, err
	}
	return s, nil
}

func (s *Session) IsValid() bool {
	return s != nil && s.valid
}

func (s *Session) Pause(ctx context.Context) error {
	if !s.IsValid() {
		return ErrInvalidSession
	}
	return s.stop(ctx, true)
}

func (s *Session) Cancel(ctx context.Context) error {
	if !s.IsValid() {
		return ErrInvalidSession
	}
	return s.stop(ctx, false)
}

func (s *Session) stop(ctx context.Context, pause bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if pause {
		s.pauseRequested.Store(true)
	}
	s.stopped.Store(true)
	s.nursery.Cancel(nil)

	select {
	case <-s.doneCh:
	case <-ctx.Done():
	}

	sinkErr := s.finalizeSink(ctx, pause)
	if pause {
		s.emitProgress(true, true)
	}
	_ = s.nursery.Close()
	if s.unregister != nil {
		s.unregister(s)
	}
	return sinkErr
}

func (s *Session) UpdateOptions(update ports.SessionUpdate) error {
	if !s.IsValid() {
		return ErrInvalidSession
	}
	if uris, ok := update.URIs.Get(); ok {
		if len(uris) == 0 {
			return fmt.Errorf("%w: %w: empty URI list", ports.ErrInvalidArgument, ErrUnsupportedURI)
		}
		for _, u := range uris {
			if !s.canHandle(u) {
				return fmt.Errorf("%w: %w: incompatible URI %s", ports.ErrInvalidArgument, ErrUnsupportedURI, redact.URL(u))
			}
		}
		s.optsMu.Lock()
		s.uris = slices.Clone(uris)
		s.optsMu.Unlock()
	}

	s.dlLimiter.SetLimit(update.Options.MaxDownloadLimit.BytesPerSec())
	s.optsMu.Lock()
	s.opts = update.Options.Clone()
	s.optsMu.Unlock()
	return nil
}

func (s *Session) Snapshot() (task.TaskProgress, task.TaskLiveMetrics) {
	if !s.IsValid() {
		return task.TaskProgress{}, task.TaskLiveMetrics{}
	}
	s.progMu.Lock()
	defer s.progMu.Unlock()
	return s.buildSnapshotLocked(false)
}

func (s *Session) Peers() []ports.PeerInfo {
	return nil
}

func (s *Session) currentOptions() option.EffectiveTaskOptions {
	s.optsMu.RLock()
	defer s.optsMu.RUnlock()
	return s.opts.Clone()
}

func (s *Session) primaryURI() string {
	s.optsMu.RLock()
	defer s.optsMu.RUnlock()
	if len(s.uris) == 0 {
		return ""
	}
	return s.uris[0]
}

func (s *Session) run(ctx context.Context) error {
	defer close(s.doneCh)
	defer func() {
		if s.unregister != nil {
			s.unregister(s)
		}
	}()

	err := s.runner(ctx, s)
	if err != nil {
		if s.stopped.Load() || ctx.Err() != nil {
			if !s.stopped.Load() {
				_ = s.finalizeSink(context.Background(), false)
			}
			return nil
		}
		_ = s.finalizeSink(context.Background(), false)
		cleanErr := redactExternalErr(err)
		s.cb.OnError(errorKindForExtProto(cleanErr), cleanErr)
		return nil
	}

	if s.stopped.Load() || ctx.Err() != nil {
		if !s.stopped.Load() {
			_ = s.finalizeSink(context.Background(), false)
		}
		return nil
	}
	if err := s.finishTransfer(ctx); err != nil {
		if !s.stopped.Load() && ctx.Err() == nil {
			cleanErr := redactExternalErr(err)
			s.cb.OnError(errorKindForExtProto(cleanErr), cleanErr)
		}
		return nil
	}
	return nil
}

func (s *Session) prepareTransfer(ctx context.Context, meta remoteResource) (resumeOffset int64, alreadyComplete bool, err error) {
	opts := s.currentOptions()
	flavor := s.base.FS.LocalPathFlavor()

	targetDest, partDest, err := resolveTargetAndPartDest(
		&s.taskSnapshot, opts, meta.SuggestedName, s.primaryURI(), s.base.PartSuffix, flavor,
	)
	if err != nil {
		return 0, false, err
	}

	resumeOffset, validatorReset := computeInitialResumeOffset(s.taskSnapshot.Progress, meta, opts.Continue)
	resumeOffset, diskReset, err := preparePartFileAndSpace(
		s.base.FS, s.workDir, partDest, meta.TotalLength, resumeOffset,
	)
	if err != nil {
		return 0, false, err
	}
	resetProgress := validatorReset || diskReset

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
	s.flushed.reset(resumeOffset)
	s.durable.reset(resumeOffset)
	s.lastAckBytes = resumeOffset
	now := s.base.Clock.Now()
	s.lastSampleAt = now
	s.lastSyncAt = now
	s.progMu.Unlock()
	s.activeConns.Store(1)

	resolved := ports.ResolvedMetadata{
		Name:          targetDest.Base(),
		TotalLength:   meta.TotalLength,
		ETag:          meta.ETag,
		LastModified:  meta.LastModified,
		AcceptRanges:  meta.AcceptRanges,
		ResetProgress: resetProgress,
		Files: []task.TaskFile{{
			Index:           0,
			RelPath:         targetDest,
			Length:          meta.TotalLength,
			CompletedLength: resumeOffset,
			Selected:        true,
		}},
	}
	if err := s.cb.OnMetadataResolved(ctx, resolved); err != nil {
		return 0, false, err
	}
	s.cb.OnStateHint(task.StateActive)

	if meta.TotalLength >= 0 && resumeOffset == meta.TotalLength {
		if meta.TotalLength == 0 {
			if err := s.openSink(ctx, partDest, 0, false); err != nil {
				return 0, false, err
			}
		} else {
			s.progMu.Lock()
			s.alreadySynced = true
			s.progMu.Unlock()
		}
		return resumeOffset, true, nil
	}

	if err := s.openSink(ctx, partDest, meta.TotalLength, meta.TotalLength > 0 && resumeOffset == 0); err != nil {
		return 0, false, err
	}
	return resumeOffset, false, nil
}

func (s *Session) resetTransferToZero(ctx context.Context, meta remoteResource) error {
	if err := s.finalizeSink(ctx, false); err != nil {
		return err
	}
	s.sinkMu.Lock()
	targetDest := s.targetDest
	partDest := s.partDest
	s.sinkClosed = false
	s.sinkMu.Unlock()

	if err := s.base.FS.WithRoot(s.workDir, func(root ports.RootHandle) error {
		if err := root.Remove(partDest); err != nil && !errors.Is(err, ports.ErrNotFound) {
			return err
		}
		return nil
	}); err != nil {
		return err
	}

	s.progMu.Lock()
	s.totalLength = meta.TotalLength
	s.etag = meta.ETag
	s.lastModified = meta.LastModified
	s.acceptRanges = false
	s.fileLayouts = nil
	s.flushed.reset(0)
	s.durable.reset(0)
	s.lastAckBytes = 0
	now := s.base.Clock.Now()
	s.lastSampleAt = now
	s.lastSyncAt = now
	s.progMu.Unlock()
	s.activeConns.Store(1)

	resolved := ports.ResolvedMetadata{
		Name:          targetDest.Base(),
		TotalLength:   meta.TotalLength,
		ETag:          meta.ETag,
		LastModified:  meta.LastModified,
		AcceptRanges:  false,
		ResetProgress: true,
		Files: []task.TaskFile{{
			Index:    0,
			RelPath:  targetDest,
			Length:   meta.TotalLength,
			Selected: true,
		}},
	}
	if err := s.cb.OnMetadataResolved(ctx, resolved); err != nil {
		return err
	}
	return s.openSink(ctx, partDest, meta.TotalLength, meta.TotalLength > 0)
}

func (s *Session) openSink(ctx context.Context, partDest pathalg.LocalRootedDest, totalLen int64, preallocate bool) error {
	sink, err := s.base.SinkFactory.OpenSink(ctx, ports.DiskSinkConfig{
		Dir:          s.workDir,
		Dest:         partDest,
		TotalLength:  totalLen,
		Preallocate:  preallocate,
		OnAckFlushed: s.onAckFlushed,
	})
	if err != nil {
		return err
	}
	s.sinkMu.Lock()
	s.sink = sink
	s.sinkClosed = false
	s.sinkMu.Unlock()
	return nil
}

func (s *Session) onAckFlushed(offset, length int64) {
	s.recordFlushedVirtual(offset, length)
}

func (s *Session) recordFlushedVirtual(offset, length int64) {
	if offset < 0 || length <= 0 {
		return
	}
	s.progMu.Lock()
	s.flushed.addFlushed(offset, length)
	s.progMu.Unlock()
}

func (s *Session) commitDurableRanges(ranges []interval.Range) {
	if len(ranges) == 0 {
		return
	}
	s.progMu.Lock()
	s.durable.addRanges(ranges)
	s.progMu.Unlock()
}

func (s *Session) lastSyncAtSnapshot() time.Time {
	s.progMu.Lock()
	t := s.lastSyncAt
	s.progMu.Unlock()
	return t
}

func (s *Session) setLastSyncAt(t time.Time) {
	s.progMu.Lock()
	s.lastSyncAt = t
	s.progMu.Unlock()
}

func (s *Session) maybeSyncDurable(ctx context.Context) error {
	now := s.base.Clock.Now()
	s.progMu.Lock()
	if now.Sub(s.lastSyncAt) < defaultCheckpointSyncInterval {
		s.progMu.Unlock()
		return nil
	}
	if s.flushed.totalCovered() <= s.durable.totalCovered() {
		s.lastSyncAt = now
		s.progMu.Unlock()
		return nil
	}
	preSyncFlushed := slices.Clone(s.flushed.ranges)
	s.progMu.Unlock()

	s.sinkMu.Lock()
	sink := s.sink
	closed := s.sinkClosed
	s.sinkMu.Unlock()
	if sink == nil || closed {
		return nil
	}
	if err := sink.Sync(ctx); err != nil {
		if errors.Is(err, ports.ErrSinkClosed) {
			return nil
		}
		return err
	}

	s.progMu.Lock()
	s.durable.addRanges(preSyncFlushed)
	s.lastSyncAt = s.base.Clock.Now()
	s.progMu.Unlock()
	return nil
}

func (s *Session) streamFromReader(ctx context.Context, r io.Reader, startOffset, expectedTotal int64) (int64, error) {
	buf := make([]byte, defaultStreamBufBytes)
	offset := startOffset

	for {
		if err := ctx.Err(); err != nil {
			return offset, err
		}
		n, readErr := r.Read(buf)
		if n > 0 {
			nextOff, err := s.writeStreamChunk(ctx, offset, expectedTotal, buf[:n])
			if err != nil {
				return offset, err
			}
			offset = nextOff
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return offset, readErr
		}
	}

	if expectedTotal >= 0 && offset < expectedTotal {
		return offset, fmt.Errorf("%w: got %d of %d bytes", ErrTruncatedTransfer, offset, expectedTotal)
	}
	if expectedTotal < 0 {
		s.progMu.Lock()
		s.totalLength = offset
		s.progMu.Unlock()
	}
	return offset, nil
}

func (s *Session) writeStreamChunk(ctx context.Context, offset, expectedTotal int64, data []byte) (int64, error) {
	chunkLen := int64(len(data))
	if expectedTotal >= 0 && offset+chunkLen > expectedTotal {
		return offset, wrapRedactedErr(ports.ErrSourceChanged, fmt.Sprintf("remote sent excess bytes past expected length %d", expectedTotal), nil)
	}
	if err := s.submitChunk(ctx, offset, data); err != nil {
		return offset, err
	}
	offset += chunkLen
	if err := s.maybeSyncDurable(ctx); err != nil {
		return offset, err
	}
	s.emitProgress(false, false)
	if err := s.dlLimiter.WaitN(ctx, chunkLen); err != nil {
		return offset, err
	}
	if s.globalLimit != nil {
		if gl := s.globalLimit(); gl != nil {
			if err := gl.WaitN(ctx, chunkLen); err != nil {
				return offset, err
			}
		}
	}
	return offset, nil
}

func (s *Session) submitChunk(ctx context.Context, offset int64, data []byte) error {
	s.sinkMu.Lock()
	sink := s.sink
	closed := s.sinkClosed
	s.sinkMu.Unlock()
	if sink == nil || closed {
		return ports.ErrSinkClosed
	}
	return sink.Submit(ctx, offset, data)
}

func (s *Session) finishTransfer(ctx context.Context) error {
	if err := s.finalizeSink(ctx, true); err != nil {
		return err
	}
	s.progMu.Lock()
	if s.totalLength < 0 {
		s.totalLength = s.durable.totalCovered()
	}
	s.progMu.Unlock()
	s.activeConns.Store(0)

	s.emitProgress(true, true)
	if !s.stopped.Load() && ctx.Err() == nil {
		s.cb.OnCompleted()
	}
	return nil
}

func (s *Session) finalizeSink(ctx context.Context, flush bool) error {
	s.sinkMu.Lock()
	pool := s.sinkPool
	s.sinkPool = nil
	sink := s.sink
	sinkClosed := s.sinkClosed
	s.sinkClosed = true
	s.sink = nil
	s.sinkMu.Unlock()

	var errs []error
	if pool != nil {
		if err := pool.finalizeAll(ctx, flush); err != nil {
			errs = append(errs, err)
		}
	}
	if sink != nil && !sinkClosed {
		if err := s.finalizeSingleSink(ctx, sink, flush); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Session) finalizeSingleSink(ctx context.Context, sink ports.DiskSink, flush bool) error {
	var errs []error
	if flush {
		flushCtx := ctx
		if flushCtx == nil || flushCtx.Err() != nil {
			var cancel context.CancelFunc
			flushCtx, cancel = context.WithTimeout(context.Background(), defaultShutdownTimeout)
			defer cancel()
		}
		if err := sink.FlushAndSync(flushCtx); err != nil {
			if !errors.Is(err, ports.ErrSinkClosed) {
				errs = append(errs, err)
			}
		} else {
			s.progMu.Lock()
			s.durable.addRanges(s.flushed.ranges)
			s.lastSyncAt = s.base.Clock.Now()
			s.progMu.Unlock()
		}
	}
	if err := sink.Close(); err != nil && !errors.Is(err, ports.ErrSinkClosed) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Session) emitProgress(force, final bool) {
	now := s.base.Clock.Now()
	s.progMu.Lock()
	if !force && s.emittedOnce && now.Sub(s.lastEmitAt) < defaultTickInterval {
		s.progMu.Unlock()
		return
	}
	s.lastEmitAt = now
	s.emittedOnce = true
	snap, metrics := s.buildSnapshotLocked(final)
	s.progMu.Unlock()

	if snap.Validate() == nil {
		s.cb.OnProgress(snap, metrics)
	}
}

func (s *Session) buildSnapshotLocked(final bool) (task.TaskProgress, task.TaskLiveMetrics) {
	now := s.base.Clock.Now()
	flushedCovered := s.flushed.totalCovered()
	durableCovered := s.durable.totalCovered()
	total := s.totalLength
	if total >= 0 {
		if flushedCovered > total {
			flushedCovered = total
		}
		if durableCovered > total {
			durableCovered = total
		}
	}

	var dlSpeed int64
	if !final {
		elapsed := now.Sub(s.lastSampleAt).Seconds()
		if elapsed > 0 {
			if delta := flushedCovered - s.lastAckBytes; delta > 0 {
				dlSpeed = int64(float64(delta) / elapsed)
			}
			s.lastSampleAt = now
			s.lastAckBytes = flushedCovered
		} else {
			dlSpeed = s.metrics.DownloadSpeed
		}
	}

	segs := s.durable.intervalSet(total)
	var bitfield []byte
	var pieceLen int64
	var numPieces int
	if total > 0 {
		hexBF, pl, np := interval.ProjectBitfield(total, segs)
		if decoded, err := hex.DecodeString(hexBF); err == nil {
			bitfield = decoded
			pieceLen = pl
			numPieces = np
		}
	}

	conns := max(int(s.activeConns.Load()), 0)
	if final || s.stopped.Load() {
		conns = 0
		dlSpeed = 0
	}

	var fileCompleted []int64
	if len(s.fileLayouts) > 1 {
		fileCompleted = make([]int64, len(s.fileLayouts))
		for i, fl := range s.fileLayouts {
			if !fl.selected || fl.length <= 0 {
				continue
			}
			fileCompleted[i] = s.durable.coveredInRange(fl.virtualStart, fl.virtualStart+fl.length)
		}
	}

	s.progress = task.TaskProgress{
		TotalLength:     total,
		CompletedLength: durableCovered,
		Segments:        segs,
		Bitfield:        bitfield,
		PieceLength:     pieceLen,
		NumPieces:       numPieces,
		ETag:            s.etag,
		LastModified:    s.lastModified,
		AcceptRanges:    s.acceptRanges,
	}
	s.metrics = task.TaskLiveMetrics{
		DownloadSpeed:        max(dlSpeed, 0),
		Connections:          conns,
		FileCompletedLengths: fileCompleted,
	}
	return s.progress.Clone(), s.metrics.Clone()
}
