package hls

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
)

// liveTrackRecorder 负责单条直播轨道的动态轮询、有界并发抓取、有序重组缓冲与直接顺序追加落盘。
type liveTrackRecorder struct {
	session   *Session
	coord     *liveCoordinator
	trackIdx  int
	plan      resolvedTrackPlan
	isPrimary bool
	gen       uint64
	workers   int
	maxInFly  int
	raf       ports.RandomAccessFile
	vttMerger *WebVTTMerger
	state     liveTrackState

	hasEnqueued     bool
	lastEnqueued    liveSegKey
	lastEnqueuedMap string
	nextOrder       uint64
	nextCommitOrder uint64
	pendingQueue    []liveSegJob
	reorderBuf      map[uint64]liveSegResult
	inFlight        int
	endListSeen     bool
	draining        bool
	limitHit        bool
	drainErr        error
	lastTargetDur   time.Duration
}

func (r *liveTrackRecorder) run(ctx context.Context) error {
	workerCtx, workerCancel := context.WithCancel(ctx)
	workerNursery, err := conc.NewNursery(workerCtx)
	if err != nil {
		workerCancel()
		return err
	}
	defer func() {
		workerCancel()
		_ = workerNursery.Close()
	}()

	jobCh := make(chan liveSegJob, r.maxInFly)
	resCh := make(chan liveSegResult, r.maxInFly)
	for range r.workers {
		if err := workerNursery.Go(func(wCtx context.Context) error {
			return r.runFetchWorker(wCtx, jobCh, resCh)
		}); err != nil {
			return err
		}
	}

	r.enqueueInitialPlaylist()
	pollTimer := r.session.engine.cfg.Clock.NewTimer(r.computePollInterval(true))
	defer pollTimer.Stop()
	pollArmed := !r.draining
	if !pollArmed {
		pollTimer.Stop()
	}

	return r.eventLoop(ctx, workerCancel, jobCh, resCh, pollTimer, pollArmed)
}

func (r *liveTrackRecorder) eventLoop(
	ctx context.Context,
	workerCancel context.CancelFunc,
	jobCh chan liveSegJob,
	resCh <-chan liveSegResult,
	pollTimer ports.Timer,
	pollArmed bool,
) error {
	for {
		r.dispatchPendingJobs(jobCh)
		if r.isFinished() {
			return r.finishLoopResult()
		}

		pollCh, finishCh, limitCh := r.activeLoopChannels(pollTimer, pollArmed)

		select {
		case res := <-resCh:
			if err := r.handleSegmentResult(res, workerCancel, pollTimer, &pollArmed); err != nil {
				return err
			}
		case <-pollCh:
			pollArmed = false
			if err := r.handlePollTick(ctx, pollTimer, &pollArmed); err != nil {
				return err
			}
		case <-finishCh:
			r.enterGracefulDrain(pollTimer, &pollArmed, false)
		case <-limitCh:
			r.enterGracefulDrain(pollTimer, &pollArmed, true)
			workerCancel()
			r.inFlight = 0
		case <-r.session.hotSwapCh:
			if r.session.hasPendingHotSwap(r.gen) {
				workerCancel()
				if err := r.persistPauseState(true); err != nil {
					return err
				}
				return errLiveHotSwapped
			}
		case <-ctx.Done():
			workerCancel()
			if !r.session.cancelRequested.Load() {
				_ = r.persistPauseState(true)
			}
			return nil
		}
	}
}

func (r *liveTrackRecorder) finishLoopResult() error {
	if r.drainErr != nil && r.state.offset == 0 && r.coord.totalBytes.Load() == 0 {
		return r.drainErr
	}
	return r.persistPauseState(false)
}

func (r *liveTrackRecorder) activeLoopChannels(
	pollTimer ports.Timer,
	pollArmed bool,
) (pollCh <-chan time.Time, finishCh, limitCh <-chan struct{}) {
	if pollArmed {
		pollCh = pollTimer.C()
	}
	if !r.draining {
		finishCh = r.session.finishCh
		limitCh = r.session.limitStopCh
	}
	return pollCh, finishCh, limitCh
}

func (r *liveTrackRecorder) enqueueInitialPlaylist() {
	pl := r.plan.playlist
	if pl == nil {
		return
	}
	if !r.hasEnqueued && !r.coord.policy.LiveFromStart && len(pl.Segments) > defaultLiveTailWindow {
		startIdx := len(pl.Segments) - defaultLiveTailWindow
		r.enqueueSegmentsFrom(pl, pl.Segments[startIdx:])
	} else {
		r.enqueueSegmentsFrom(pl, pl.Segments)
	}
	if pl.EndList {
		r.endListSeen = true
		r.draining = true
	}
}

func (r *liveTrackRecorder) enqueueSegmentsFrom(pl *Playlist, segs []MediaSegment) int {
	added := 0
	for _, seg := range segs {
		k := liveSegKey{disc: seg.DiscontinuitySeq, seq: seg.Sequence}
		if r.hasEnqueued && !isNewLiveSegKey(k, r.lastEnqueued) {
			continue
		}
		job := liveSegJob{
			order:      r.nextOrder,
			key:        k,
			duration:   secondsToDuration(seg.Duration),
			uri:        seg.URI,
			br:         seg.ByteRange,
			encKey:     seg.Key,
			allowCreds: r.plan.allowCreds,
			isPrimary:  r.isPrimary,
		}
		if seg.MapIndex != NoMapIndex && seg.MapIndex >= 0 && seg.MapIndex < len(pl.Maps) {
			ms := pl.Maps[seg.MapIndex]
			mk := formatMapKey(ms)
			if mk != r.lastEnqueuedMap {
				job.needMap = true
				job.mapKey = mk
				job.mapSection = ms
				r.lastEnqueuedMap = mk
			}
		}
		r.nextOrder++
		r.pendingQueue = append(r.pendingQueue, job)
		if r.hasEnqueued {
			r.lastEnqueued = advanceLiveSegKey(r.lastEnqueued, k)
		} else {
			r.lastEnqueued = k
			r.hasEnqueued = true
		}
		added++
	}
	return added
}

func (r *liveTrackRecorder) dispatchPendingJobs(jobCh chan liveSegJob) {
	for !r.limitHit && r.inFlight < r.maxInFly && len(r.pendingQueue) > 0 {
		job := r.pendingQueue[0]
		select {
		case jobCh <- job:
			r.pendingQueue = r.pendingQueue[1:]
			r.inFlight++
		default:
			return
		}
	}
}

func (r *liveTrackRecorder) isFinished() bool {
	if !r.draining {
		return false
	}
	if r.limitHit {
		return true
	}
	if r.endListSeen && len(r.pendingQueue) > 0 {
		return false
	}
	return r.inFlight == 0
}

func (r *liveTrackRecorder) enterGracefulDrain(pollTimer ports.Timer, pollArmed *bool, byLimit bool) {
	r.draining = true
	if *pollArmed {
		pollTimer.Stop()
		*pollArmed = false
	}
	r.pendingQueue = nil
	if byLimit {
		r.limitHit = true
	}
}

func (r *liveTrackRecorder) handleSegmentResult(
	res liveSegResult,
	workerCancel context.CancelFunc,
	pollTimer ports.Timer,
	pollArmed *bool,
) error {
	if r.inFlight > 0 {
		r.inFlight--
	}
	if res.err != nil {
		if r.limitHit || errors.Is(res.err, context.Canceled) {
			return nil
		}
		return res.err
	}
	r.reorderBuf[res.job.order] = res
	return r.flushOrderedBuffer(workerCancel, pollTimer, pollArmed)
}

func (r *liveTrackRecorder) flushOrderedBuffer(
	workerCancel context.CancelFunc,
	pollTimer ports.Timer,
	pollArmed *bool,
) error {
	for {
		item, ok := r.reorderBuf[r.nextCommitOrder]
		if !ok {
			return nil
		}
		delete(r.reorderBuf, r.nextCommitOrder)
		r.nextCommitOrder++

		if err := r.commitLiveSegment(item); err != nil {
			return err
		}
		if r.checkLimitsReached() {
			r.enterGracefulDrain(pollTimer, pollArmed, true)
			r.session.triggerLiveLimitStop()
			workerCancel()
			r.inFlight = 0
			return nil
		}
	}
}

func (r *liveTrackRecorder) commitLiveSegment(res liveSegResult) error {
	var written int64
	if len(res.mapData) > 0 && res.job.mapKey != r.state.lastMapKey {
		if err := writeAtAll(r.raf, r.state.offset, res.mapData); err != nil {
			return err
		}
		r.state.offset += int64(len(res.mapData))
		r.state.lastMapKey = res.job.mapKey
		written += int64(len(res.mapData))
	}

	chunk := res.payload
	if r.vttMerger != nil {
		chunk = r.vttMerger.MergeSegment(res.payload)
		r.state.vttHeader = r.vttMerger.HeaderWritten()
	}
	if len(chunk) > 0 {
		if err := writeAtAll(r.raf, r.state.offset, chunk); err != nil {
			return err
		}
		r.state.offset += int64(len(chunk))
		written += int64(len(chunk))
	}

	if r.state.hasLast {
		next := advanceLiveSegKey(liveSegKey{disc: r.state.lastDisc, seq: r.state.lastSeq}, res.job.key)
		r.state.lastDisc = next.disc
		r.state.lastSeq = next.seq
	} else {
		r.state.hasLast = true
		r.state.lastDisc = res.job.key.disc
		r.state.lastSeq = res.job.key.seq
	}
	r.state.recordedSeg++
	r.state.durationMS += res.job.duration.Milliseconds()

	if written > 0 {
		r.coord.totalBytes.Add(written)
		r.session.recordLiveTrackWritten(r.trackIdx, r.state.offset, written)
	}
	if err := r.raf.Sync(); err != nil {
		return err
	}
	return writeLiveTrackState(r.session.engine.cfg.FS, r.session.workDir, r.session.gidStr, r.trackIdx, r.state)
}

func (r *liveTrackRecorder) checkLimitsReached() bool {
	if maxBytes := r.coord.policy.LiveMaxBytes; maxBytes > 0 && r.coord.totalBytes.Load() >= maxBytes {
		return true
	}
	if maxDur := r.coord.policy.LiveMaxDuration; maxDur > 0 && r.isPrimary {
		if time.Duration(r.state.durationMS)*time.Millisecond >= maxDur {
			return true
		}
	}
	return false
}

func (r *liveTrackRecorder) handlePollTick(
	ctx context.Context,
	pollTimer ports.Timer,
	pollArmed *bool,
) error {
	if r.draining {
		return nil
	}
	body, err := r.session.fetchBoundedBytesWithRetry(
		ctx, r.plan.playlistURI, nil, r.session.engine.cfg.MaxPlaylistBytes, ErrPlaylistTooLarge, false, true, r.plan.allowCreds,
	)
	if err != nil {
		return r.handlePollError(ctx, err, pollTimer, pollArmed)
	}
	pl, err := parsePlaylistBounded(
		r.plan.playlistURI, body, r.session.engine.cfg.MaxPlaylistBytes, r.session.engine.cfg.MaxSegments, DefaultMaxVariants,
	)
	if err != nil {
		return err
	}
	if pl.Kind != PlaylistKindMedia {
		return fmt.Errorf("%w: polled live playlist must be a media playlist", ErrInvalidPlaylist)
	}
	r.lastTargetDur = targetDurationOrDefault(pl.TargetDuration)

	added := r.enqueueSegmentsFrom(pl, pl.Segments)
	if added > 0 {
		r.coord.touchActivity(r.session.engine.cfg.Clock.Now())
	}
	if pl.EndList {
		r.endListSeen = true
		r.draining = true
		return nil
	}
	if added == 0 && r.isStallTimedOut() {
		return r.handleStallTimeout(pollTimer, pollArmed)
	}
	r.armPollTimer(pollTimer, pollArmed, added > 0)
	return nil
}

func (r *liveTrackRecorder) handlePollError(
	ctx context.Context,
	err error,
	pollTimer ports.Timer,
	pollArmed *bool,
) error {
	if ctx.Err() != nil {
		return nil
	}
	if isHTTPStatus404Or410(err) {
		if r.state.recordedSeg > 0 || r.inFlight > 0 {
			r.drainErr = err
			r.enterGracefulDrain(pollTimer, pollArmed, false)
			return nil
		}
		return err
	}
	if shouldRetryError(err) {
		if r.isStallTimedOut() {
			return r.handleStallTimeout(pollTimer, pollArmed)
		}
		r.armPollTimer(pollTimer, pollArmed, false)
		return nil
	}
	return err
}

func (r *liveTrackRecorder) isStallTimedOut() bool {
	timeout := r.coord.policy.LiveStallTimeout
	if timeout <= 0 {
		timeout = DefaultLiveStallTimeout
	}
	return r.session.engine.cfg.Clock.Since(r.coord.lastActivityTime()) >= timeout
}

func (r *liveTrackRecorder) handleStallTimeout(pollTimer ports.Timer, pollArmed *bool) error {
	stallErr := fmt.Errorf("%w: no new segments for %s", ErrLiveStallTimeout, r.coord.policy.LiveStallTimeout)
	if r.state.offset > 0 || r.coord.totalBytes.Load() > 0 || r.inFlight > 0 {
		r.drainErr = stallErr
		r.enterGracefulDrain(pollTimer, pollArmed, false)
		return nil
	}
	return stallErr
}

func (r *liveTrackRecorder) armPollTimer(pollTimer ports.Timer, pollArmed *bool, hadNewSegments bool) {
	pollTimer.Reset(r.computePollInterval(hadNewSegments))
	*pollArmed = true
}

func (r *liveTrackRecorder) computePollInterval(hadNewSegments bool) time.Duration {
	target := r.lastTargetDur
	if target <= 0 {
		target = defaultLiveTargetDur
	}
	var wait time.Duration
	if hadNewSegments {
		wait = clampDuration(target, minLivePollInterval, maxLivePollInterval)
	} else {
		wait = clampDuration(target/2, minUnchangedPollWait, maxUnchangedPollWait)
	}
	timeout := r.coord.policy.LiveStallTimeout
	if timeout <= 0 {
		timeout = DefaultLiveStallTimeout
	}
	elapsed := r.session.engine.cfg.Clock.Since(r.coord.lastActivityTime())
	remaining := timeout - elapsed
	if remaining <= 0 {
		return minStallClampWait
	}
	if remaining < wait {
		return max(remaining, minStallClampWait)
	}
	return wait
}

func (r *liveTrackRecorder) runFetchWorker(
	ctx context.Context,
	jobCh <-chan liveSegJob,
	resCh chan<- liveSegResult,
) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case job := <-jobCh:
			res := r.fetchLiveSegment(ctx, job)
			select {
			case resCh <- res:
			case <-ctx.Done():
				return nil
			}
		}
	}
}

func (r *liveTrackRecorder) fetchLiveSegment(ctx context.Context, job liveSegJob) liveSegResult {
	res := liveSegResult{job: job}
	if job.needMap {
		rawMap, err := r.session.fetchBoundedBytesWithRetry(
			ctx, job.mapSection.URI, job.mapSection.ByteRange, r.session.engine.cfg.MaxSegmentBytes, ErrSegmentTooLarge, true, true, job.allowCreds,
		)
		if err != nil {
			res.err = err
			return res
		}
		if job.mapSection.Key.Method == KeyMethodAES128 {
			decMap, dErr := r.session.decryptPayload(ctx, job.mapSection.Key, 0, job.allowCreds, rawMap)
			if dErr != nil {
				res.err = dErr
				return res
			}
			rawMap = decMap
		}
		res.mapData = rawMap
	}

	rawSeg, err := r.session.fetchBoundedBytesWithRetry(
		ctx, job.uri, job.br, r.session.engine.cfg.MaxSegmentBytes, ErrSegmentTooLarge, true, true, job.allowCreds,
	)
	if err != nil {
		res.err = err
		return res
	}
	if job.encKey.Method == KeyMethodAES128 {
		decSeg, dErr := r.session.decryptPayload(ctx, job.encKey, job.key.seq, job.allowCreds, rawSeg)
		if dErr != nil {
			res.err = dErr
			return res
		}
		rawSeg = decSeg
	}
	res.payload = rawSeg
	return res
}

func (r *liveTrackRecorder) persistPauseState(syncAndWrite bool) error {
	if !syncAndWrite || r.raf == nil {
		return nil
	}
	if err := r.raf.Sync(); err != nil {
		return err
	}
	return writeLiveTrackState(r.session.engine.cfg.FS, r.session.workDir, r.session.gidStr, r.trackIdx, r.state)
}
