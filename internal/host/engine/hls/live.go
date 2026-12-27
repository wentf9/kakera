package hls

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/ports"
)

const (
	minLivePollInterval    = 1 * time.Second
	maxLivePollInterval    = 30 * time.Second
	minUnchangedPollWait   = 500 * time.Millisecond
	maxUnchangedPollWait   = 15 * time.Second
	minStallClampWait      = 50 * time.Millisecond
	defaultLiveTargetDur   = 2 * time.Second
	defaultLiveTailWindow  = 3
	minLiveReorderInFlight = 4
)

var errLiveHotSwapped = errors.New("hls: live session hot-swapped")

type liveSegKey struct {
	disc uint64
	seq  uint64
}

// isNewLiveSegKey 按 RFC 8216 判定候选分片是否为未调度过的新分片：
// 优先比较 MediaSequence（k.seq > last.seq 恒视为新分片，防止推流端不维护 #EXT-X-DISCONTINUITY-SEQUENCE 时
// 标签滚出滑动窗口导致直播停滞）；仅当序号重置且 DiscontinuitySeq 递增时亦判定为新分片。
func isNewLiveSegKey(k, last liveSegKey) bool {
	if k.seq > last.seq {
		return true
	}
	return k.disc > last.disc
}

// advanceLiveSegKey 推进已记录的游标，同时保持 last.disc 单调不回退。
func advanceLiveSegKey(last, k liveSegKey) liveSegKey {
	if k.disc > last.disc {
		return k
	}
	return liveSegKey{disc: last.disc, seq: k.seq}
}

type liveSegJob struct {
	order      uint64
	key        liveSegKey
	duration   time.Duration
	uri        string
	br         *ByteRange
	encKey     KeyInfo
	needMap    bool
	mapKey     string
	mapSection MapSection
	allowCreds bool
	isPrimary  bool
}

type liveSegResult struct {
	job     liveSegJob
	mapData []byte
	payload []byte
	err     error
}

type liveCoordinator struct {
	policy           StreamingPolicy
	totalBytes       atomic.Int64
	lastActivityNano atomic.Int64
}

func (c *liveCoordinator) touchActivity(now time.Time) {
	ns := now.UnixNano()
	for {
		cur := c.lastActivityNano.Load()
		if ns <= cur {
			return
		}
		if c.lastActivityNano.CompareAndSwap(cur, ns) {
			return
		}
	}
}

func (c *liveCoordinator) lastActivityTime() time.Time {
	return time.Unix(0, c.lastActivityNano.Load())
}

// runLiveRecording 并发录制全部选中的直播/Event 轨道，直接顺序追加写入各轨道 .part 并负责收尾交付。
func (s *Session) runLiveRecording(ctx context.Context, plans []resolvedTrackPlan, gen uint64) (bool, error) {
	opts := s.currentOptions()
	s.mu.RLock()
	alreadyInit := s.stagingInitialized
	s.mu.RUnlock()
	allowContinue := opts.Continue || alreadyInit

	if err := prepareLiveStagingDir(s.engine.cfg.FS, s.workDir, s.gidStr, len(plans), allowContinue); err != nil {
		return false, err
	}

	s.mu.Lock()
	s.stagingInitialized = true
	s.mu.Unlock()

	policy := s.engine.currentStreamingPolicy()
	coord := &liveCoordinator{policy: policy}
	coord.touchActivity(s.engine.cfg.Clock.Now())
	recorders, err := s.openLiveRecorders(plans, coord, gen, allowContinue)
	if err != nil {
		return false, err
	}
	defer closeAllLiveRecorders(recorders)

	s.initLiveProgressState(plans, recorders)

	hotSwapped, recErr := s.executeLiveRecorders(ctx, recorders)
	if hotSwapped {
		return true, nil
	}
	if recErr != nil {
		return false, recErr
	}
	if ctx.Err() != nil || s.stopped.Load() {
		return false, nil
	}
	if err := s.finalizeLiveRecording(ctx, plans, recorders); err != nil {
		return false, err
	}
	return false, nil
}

func (s *Session) openLiveRecorders(
	plans []resolvedTrackPlan,
	coord *liveCoordinator,
	gen uint64,
	allowContinue bool,
) ([]*liveTrackRecorder, error) {
	selectedCount := max(countSelectedTracks(plans), 1)
	perTrackWorkers := max(s.computeWorkerCount()/selectedCount, 1)

	recorders := make([]*liveTrackRecorder, 0, selectedCount)
	primaryAssigned := false
	for i, p := range plans {
		if !p.selected || p.playlist == nil {
			continue
		}
		isPrimary := !primaryAssigned
		primaryAssigned = true

		rec, err := s.openSingleLiveRecorder(i, p, coord, gen, perTrackWorkers, isPrimary, allowContinue)
		if err != nil {
			closeAllLiveRecorders(recorders)
			return nil, err
		}
		recorders = append(recorders, rec)
	}
	if len(recorders) == 0 {
		return nil, fmt.Errorf("%w: no selected tracks for live recording", ports.ErrInvalidArgument)
	}
	return recorders, nil
}

func (s *Session) openSingleLiveRecorder(
	trackIdx int,
	plan resolvedTrackPlan,
	coord *liveCoordinator,
	gen uint64,
	workers int,
	isPrimary bool,
	allowContinue bool,
) (*liveTrackRecorder, error) {
	if err := ensureParentDirs(s.engine.cfg.FS, s.workDir, plan.partDest); err != nil {
		return nil, err
	}
	var st liveTrackState
	var hasState bool
	if allowContinue {
		loaded, ok, err := readLiveTrackState(s.engine.cfg.FS, s.workDir, s.gidStr, trackIdx)
		if err != nil {
			return nil, err
		}
		st = loaded
		hasState = ok
	}

	raf, st, err := s.openLivePartFile(plan.partDest, st, allowContinue && hasState)
	if err != nil {
		return nil, err
	}

	var vtt *WebVTTMerger
	if plan.isWebVTT {
		vtt = NewWebVTTMerger()
		if st.vttHeader {
			vtt.SetHeaderWritten(true)
		}
	}

	coord.totalBytes.Add(st.offset)
	rec := &liveTrackRecorder{
		session:         s,
		coord:           coord,
		trackIdx:        trackIdx,
		plan:            plan,
		isPrimary:       isPrimary,
		gen:             gen,
		workers:         workers,
		maxInFly:        max(workers*2, minLiveReorderInFlight),
		raf:             raf,
		vttMerger:       vtt,
		state:           st,
		hasEnqueued:     st.hasLast,
		lastEnqueued:    liveSegKey{disc: st.lastDisc, seq: st.lastSeq},
		lastEnqueuedMap: st.lastMapKey,
		reorderBuf:      make(map[uint64]liveSegResult),
		lastTargetDur:   targetDurationOrDefault(plan.playlist.TargetDuration),
	}
	return rec, nil
}

func (s *Session) openLivePartFile(
	partDest pathalg.LocalRootedDest,
	st liveTrackState,
	canResume bool,
) (ports.RandomAccessFile, liveTrackState, error) {
	// RandomAccessFile 不提供 Truncate，因此非续录或状态不一致时必须先移除旧 .part，防止尾部脏数据残留。
	if !canResume {
		if err := removePartIfPresent(s.engine.cfg.FS, s.workDir, partDest); err != nil {
			return nil, liveTrackState{}, err
		}
		raf, err := s.engine.cfg.FS.OpenRandomAccess(s.workDir, partDest, defaultFilePerm)
		if err != nil {
			return nil, liveTrackState{}, err
		}
		return raf, liveTrackState{}, nil
	}

	raf, err := s.engine.cfg.FS.OpenRandomAccess(s.workDir, partDest, defaultFilePerm)
	if err != nil {
		return nil, liveTrackState{}, err
	}
	size, sErr := raf.Size()
	if sErr != nil {
		_ = raf.Close()
		return nil, liveTrackState{}, sErr
	}
	if size == st.offset {
		return raf, st, nil
	}
	_ = raf.Close()
	if err := removePartIfPresent(s.engine.cfg.FS, s.workDir, partDest); err != nil {
		return nil, liveTrackState{}, err
	}
	raf, err = s.engine.cfg.FS.OpenRandomAccess(s.workDir, partDest, defaultFilePerm)
	if err != nil {
		return nil, liveTrackState{}, err
	}
	return raf, liveTrackState{}, nil
}

func removePartIfPresent(fs ports.ScopedRootFS, workDir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	err := fs.WithRoot(workDir, func(root ports.RootHandle) error {
		if rErr := root.Remove(dest); rErr != nil && !errors.Is(rErr, ports.ErrNotFound) {
			return rErr
		}
		return nil
	})
	if errors.Is(err, ports.ErrNotFound) {
		return nil
	}
	return err
}

func closeAllLiveRecorders(recorders []*liveTrackRecorder) {
	for _, r := range recorders {
		if r != nil && r.raf != nil {
			_ = r.raf.Close()
			r.raf = nil
		}
	}
}

func (s *Session) initLiveProgressState(plans []resolvedTrackPlan, recorders []*liveTrackRecorder) {
	var total int64
	var fileComp []int64
	if len(plans) > 1 {
		fileComp = make([]int64, len(plans))
	}
	for _, r := range recorders {
		total += r.state.offset
		if fileComp != nil {
			fileComp[r.trackIdx] = r.state.offset
		}
	}
	s.mu.Lock()
	s.stagedBytes = total
	s.fileCompleted = fileComp
	s.segDone = nil
	s.completedSegCnt = 0
	s.completedSegByte = 0
	s.mu.Unlock()
	s.refreshSnapshot(true)
}

func (s *Session) executeLiveRecorders(ctx context.Context, recorders []*liveTrackRecorder) (bool, error) {
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	nursery, err := conc.NewNursery(runCtx)
	if err != nil {
		return false, err
	}

	progressDone := make(chan struct{})
	stopProgress := make(chan struct{})
	if err := nursery.Go(func(pCtx context.Context) error {
		defer close(progressDone)
		s.runLiveProgressLoop(pCtx, stopProgress)
		return nil
	}); err != nil {
		runCancel()
		_ = nursery.Close()
		return false, err
	}

	recErrs := make([]error, len(recorders))
	var remaining atomic.Int32
	remaining.Store(int32(len(recorders)))
	allDone := make(chan struct{})

	for i, rec := range recorders {
		idx := i
		target := rec
		spawnErr := nursery.Go(func(tCtx context.Context) error {
			defer func() {
				if remaining.Add(-1) == 0 {
					close(allDone)
				}
			}()
			rErr := target.run(tCtx)
			recErrs[idx] = rErr
			if rErr != nil {
				// 任一轨道发生错误或热切换 URI 时立刻取消同组其他轨道，避免多轨协同死锁。
				runCancel()
			}
			return nil
		})
		if spawnErr != nil {
			runCancel()
			close(stopProgress)
			_ = nursery.Close()
			return false, spawnErr
		}
	}

	<-allDone
	close(stopProgress)
	<-progressDone
	_ = nursery.Close()

	for _, rErr := range recErrs {
		if errors.Is(rErr, errLiveHotSwapped) {
			return true, nil
		}
	}
	for _, rErr := range recErrs {
		if rErr != nil {
			return false, rErr
		}
	}
	return false, nil
}

func (s *Session) runLiveProgressLoop(ctx context.Context, stopCh <-chan struct{}) {
	timer := s.engine.cfg.Clock.NewTimer(s.engine.cfg.ProgressInterval)
	defer timer.Stop()

	for {
		select {
		case <-stopCh:
			s.refreshSnapshot(true)
			return
		case <-ctx.Done():
			return
		case <-s.progressCh:
			s.refreshSnapshot(true)
		case <-timer.C():
			s.refreshSnapshot(true)
			timer.Reset(s.engine.cfg.ProgressInterval)
		}
	}
}

func checkLiveFinalDrainError(recorders []*liveTrackRecorder) error {
	var rawRecordedBytes int64
	var firstDrainErr error
	for _, r := range recorders {
		rawRecordedBytes += r.state.offset
		if firstDrainErr == nil && r.drainErr != nil {
			firstDrainErr = r.drainErr
		}
	}
	if rawRecordedBytes == 0 && firstDrainErr != nil {
		return firstDrainErr
	}
	return nil
}

func (s *Session) finalizeLiveRecording(
	ctx context.Context,
	plans []resolvedTrackPlan,
	recorders []*liveTrackRecorder,
) error {
	if ctx.Err() != nil || s.stopped.Load() {
		return nil
	}
	if err := checkLiveFinalDrainError(recorders); err != nil {
		return err
	}

	fileSizes := make([]int64, len(plans))
	partDests := make([]pathalg.LocalRootedDest, 0, len(recorders))
	var totalBytes int64

	for _, r := range recorders {
		if r.vttMerger != nil {
			if tail := r.vttMerger.Finalize(); len(tail) > 0 {
				if err := writeAtAll(r.raf, r.state.offset, tail); err != nil {
					return err
				}
				r.state.offset += int64(len(tail))
			}
		}
		syncErr := r.raf.Sync()
		closeErr := r.raf.Close()
		r.raf = nil
		if err := errors.Join(syncErr, closeErr); err != nil {
			return err
		}
		fileSizes[r.trackIdx] = r.state.offset
		totalBytes += r.state.offset
		partDests = append(partDests, r.plan.partDest)
	}

	if err := syncPartDirectories(s.engine.cfg.FS, s.workDir, partDests); err != nil {
		return err
	}
	_ = cleanupStagingFull(s.engine.cfg.FS, s.workDir, s.gidStr, 0, 0, len(plans), nil, nil)

	if err := s.emitFinalResolvedMetadata(ctx, plans, fileSizes, totalBytes); err != nil {
		return err
	}

	multiTrack := len(plans) > 1
	s.mu.Lock()
	s.progress.TotalLength = totalBytes
	s.progress.CompletedLength = totalBytes
	s.progress.DownloadSpeed = 0
	s.progress.UploadSpeed = 0
	s.progress.Connections = 0
	s.progress.NumSeeders = 0
	s.progress.PieceLength = 0
	s.progress.NumPieces = 0
	s.progress.Bitfield = nil
	if multiTrack {
		s.progress.FileCompletedLengths = slices.Clone(fileSizes)
	} else {
		s.progress.FileCompletedLengths = nil
	}
	finalSnap := s.progress.Clone()
	s.mu.Unlock()

	s.completed.Store(true)
	if !s.stopped.Load() {
		if finalSnap.Validate() == nil {
			s.cb.OnProgress(finalSnap)
		}
		s.cb.OnCompleted()
	}
	return nil
}

func writeAtAll(w ports.RandomAccessFile, offset int64, data []byte) error {
	for len(data) > 0 {
		n, err := w.WriteAt(data, offset)
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("short WriteAt at offset %d", offset)
		}
		offset += int64(n)
		data = data[n:]
	}
	return nil
}

func isHTTPStatus404Or410(err error) bool {
	if re, ok := errors.AsType[*ports.RemoteError](err); ok {
		return re.HTTPStatus == http.StatusNotFound || re.HTTPStatus == http.StatusGone
	}
	return false
}

func targetDurationOrDefault(sec float64) time.Duration {
	if sec <= 0 {
		return defaultLiveTargetDur
	}
	return secondsToDuration(sec)
}

func secondsToDuration(sec float64) time.Duration {
	if sec <= 0 {
		return 0
	}
	return time.Duration(sec * float64(time.Second))
}

func clampDuration(d, lo, hi time.Duration) time.Duration {
	if d < lo {
		return lo
	}
	if d > hi {
		return hi
	}
	return d
}

func formatMapKey(ms MapSection) string {
	if ms.ByteRange == nil {
		return ms.URI
	}
	return fmt.Sprintf("%s#%d+%d", ms.URI, ms.ByteRange.Offset, ms.ByteRange.Length)
}
