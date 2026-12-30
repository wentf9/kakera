package bt

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/types"
	"golang.org/x/time/rate"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

var (
	_ ports.ProtocolSession       = (*Session)(nil)
	_ ports.FinalizedAwareSession = (*Session)(nil)
)

const seedingHealthInterval = 5 * time.Second

//kakera:opaque
//kakera:failclosed
type Session struct {
	engine        *Engine
	taskSnapshot  task.Task
	workDir       pathalg.LocalDir
	targetDir     pathalg.LocalDir
	initialSeed   bool
	cb            ports.SessionCallbacks
	dlLimiter     *byteRateLimiter
	ulLimiter     *rate.Limiter
	nursery       *conc.Nursery
	doneCh        chan struct{}
	finalizedCh   chan struct{}
	finalizedOnce sync.Once
	baseUploaded  int64
	valid         bool
	stopped       atomic.Bool
	syncOnStop    atomic.Bool
	stoppedSent   atomic.Bool
	phase         atomic.Int32
	updateMu      sync.Mutex
	stopMu        sync.Mutex
	prioMu        sync.Mutex
	lastPiecePrio []types.PiecePriority

	dlEWMA              *ewmaMeter
	ulEWMA              *ewmaMeter
	mu                  sync.RWMutex
	opts                option.EffectiveTaskOptions
	client              *torrent.Client
	peerTracker         *peerTracker
	tor                 *torrent.Torrent
	storage             *scopedTorrentStorage
	layout              *torrentLayout
	selectedMask        []bool
	selectedFiles       []bool
	filePriorities      []int
	knownTrackers       []string
	injectedSubTrackers map[string]struct{}
	isPrivate           bool
	progress            task.TaskProgress
	metrics             task.TaskLiveMetrics
	lastReadBytes       int64
	lastSentBytes       int64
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
	initialSeed := taskCopy.State == task.StateSeeding || taskCopy.CompletedAt.IsSome()
	initMetrics := initialSeedMetrics(initialSeed, taskCopy.Files)

	s := &Session{
		engine:       eng,
		taskSnapshot: taskCopy,
		workDir:      workDir,
		targetDir:    taskCopy.TargetDir,
		initialSeed:  initialSeed,
		cb:           cb,
		dlLimiter:    newByteRateLimiter(eng.cfg.Clock, optsCopy.MaxDownloadLimit.BytesPerSec()),
		ulLimiter:    newUploadRateLimiter(optsCopy.MaxUploadLimit.BytesPerSec()),
		nursery:      nursery,
		doneCh:       make(chan struct{}),
		finalizedCh:  make(chan struct{}),
		baseUploaded: max(taskCopy.Progress.UploadedLength, 0),
		valid:        true,
		dlEWMA:       newEWMAMeter(eng.cfg.Clock, defaultSpeedWindow),
		ulEWMA:       newEWMAMeter(eng.cfg.Clock, defaultSpeedWindow),
		opts:         optsCopy,
		progress:     taskCopy.Progress.Clone(),
		metrics:      initMetrics,
	}
	if err := eng.registerSession(parentCtx, s); err != nil {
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

func (s *Session) IsValid() bool {
	return s != nil && s.valid
}

func (s *Session) Pause(ctx context.Context) error {
	if !s.IsValid() {
		return ErrInvalidSession
	}
	return s.shutdown(ctx, true)
}

func (s *Session) Cancel(ctx context.Context) error {
	if !s.IsValid() {
		return ErrInvalidSession
	}
	return s.shutdown(ctx, false)
}

func (s *Session) Snapshot() (task.TaskProgress, task.TaskLiveMetrics) {
	if !s.IsValid() {
		return task.TaskProgress{}, task.TaskLiveMetrics{}
	}
	if !s.stopped.Load() && s.currentPhase() != phaseClosed {
		s.refreshSnapshot(false)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.progress.Clone(), s.metrics.Clone()
}

func (s *Session) Peers() []ports.PeerInfo {
	if !s.IsValid() || s.stopped.Load() || s.currentPhase() == phaseClosed {
		return []ports.PeerInfo{}
	}
	s.mu.RLock()
	tor := s.tor
	pt := s.peerTracker
	s.mu.RUnlock()
	var now time.Time
	if s.engine != nil && s.engine.cfg.Clock != nil {
		now = s.engine.cfg.Clock.Now()
	}
	return collectPeers(tor, pt, now, s.currentPhase() < phaseFinalizing)
}

func (s *Session) OnFinalized(finalFiles []task.TaskFile) error {
	if !s.IsValid() {
		return ErrInvalidSession
	}
	s.mu.RLock()
	stopped := s.stopped.Load()
	phase := s.currentPhase()
	st := s.storage
	tor := s.tor
	s.mu.RUnlock()

	if stopped || phase == phaseClosed || s.nurseryErr() != nil {
		return ErrStorageClosed
	}
	if phase != phaseFinalizing && phase != phaseSeeding {
		return fmt.Errorf("%w: %w: cannot finalize in phase %s", ErrIllegalState, fsm.ErrIllegalTransition, phase)
	}
	if st == nil {
		return ErrStorageClosed
	}
	if err := st.ApplyFinalizedAndEnterSeeding(finalFiles); err != nil {
		return err
	}
	if s.stopped.Load() || s.currentPhase() == phaseClosed || s.nurseryErr() != nil {
		return ErrStorageClosed
	}

	// Enable upload outside s.mu/st.mu (Client._mu lock order) before the s.mu phaseSeeding commit so OnFinalized cannot succeed with upload disabled or after shutdown raced.
	if tor != nil {
		tor.DisallowDataDownload()
		tor.AllowDataUpload()
	}
	s.dlEWMA.Reset()

	s.mu.Lock()
	if s.stopped.Load() || s.nurseryErr() != nil || s.storage != st || !s.transitionPhaseLocked(phaseSeeding) {
		curPhase := s.currentPhase()
		stoppedNow := s.stopped.Load() || s.nurseryErr() != nil || s.storage != st
		s.mu.Unlock()
		if tor != nil {
			tor.DisallowDataUpload()
		}
		if stoppedNow || curPhase == phaseClosed {
			return ErrStorageClosed
		}
		return fmt.Errorf("%w: %w: cannot finalize in phase %s", ErrIllegalState, fsm.ErrIllegalTransition, curPhase)
	}
	s.metrics.DownloadSpeed = 0
	s.finalizedOnce.Do(func() {
		close(s.finalizedCh)
	})
	s.mu.Unlock()
	return nil
}

func (s *Session) nurseryErr() error {
	if s.nursery == nil {
		return nil
	}
	return s.nursery.Context().Err()
}

func (s *Session) run(ctx context.Context) error {
	defer close(s.doneCh)
	defer func() {
		if !s.stopped.Load() {
			s.engine.unregisterSession(s)
		}
	}()
	defer s.markClosed()

	if err := s.setupTorrent(ctx); err != nil {
		s.markClosed()
		if ctx.Err() == nil && !s.stopped.Load() && !s.isGracefulSetupAbortErr(err) {
			s.cb.OnError(errorKindForBT(err), err)
		}
		if !s.stopped.Load() {
			s.cleanupOnExit(ctx)
		}
		return nil
	}

	if s.initialSeed {
		s.runSeedingPhase(ctx, false)
		return nil
	}
	if err := s.runDownloadPhase(ctx); err != nil {
		if !s.stopped.Load() {
			s.cleanupOnExit(ctx)
		}
		return nil
	}
	if err := s.waitForFinalized(ctx); err != nil {
		if !s.stopped.Load() {
			s.cleanupOnExit(ctx)
		}
		return nil
	}
	s.runSeedingPhase(ctx, true)
	return nil
}

func (s *Session) runDownloadPhase(ctx context.Context) error {
	uploadPausedByAntiLeech := false
	var stallInfoHash [20]byte
	hasStallInfoHash := false
	defer func() {
		if hasStallInfoHash {
			s.engine.forgetTorrentStall(stallInfoHash)
		}
	}()

	timer := s.engine.cfg.Clock.NewTimer(defaultTickInterval)
	defer timer.Stop()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.stopped.Load() {
			return context.Canceled
		}
		_, _, complete := s.refreshSnapshotWithCompletion(true)
		if s.allSelectedPiecesCompleteFromMask(complete) {
			finished, err := s.finishDownloadAndNotify(ctx, complete)
			if err != nil {
				return err
			}
			if finished {
				return nil
			}
		}
		s.syncDownloadStallUpload(ctx, &uploadPausedByAntiLeech, &stallInfoHash, &hasStallInfoHash)
		if s.currentOptions().SequentialDownload {
			s.syncPiecePrioritiesWithCompletion(complete)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C():
			timer.Reset(defaultTickInterval)
		}
	}
}

func (s *Session) finishDownloadAndNotify(ctx context.Context, complete []bool) (bool, error) {
	s.updateMu.Lock()
	s.mu.Lock()
	if ctx.Err() != nil || s.stopped.Load() || s.currentPhase() != phaseDownloading {
		s.mu.Unlock()
		s.updateMu.Unlock()
		return false, context.Canceled
	}
	if !s.allSelectedPiecesCompleteLocked(complete) {
		s.mu.Unlock()
		s.updateMu.Unlock()
		return false, nil
	}
	if !s.transitionPhaseLocked(phaseFinalizing) {
		s.mu.Unlock()
		s.updateMu.Unlock()
		return false, context.Canceled
	}
	tor := s.tor
	st := s.storage
	s.mu.Unlock()
	s.updateMu.Unlock()

	if tor != nil {
		tor.DisallowDataDownload()
		tor.DisallowDataUpload()
	}
	s.dlEWMA.Reset()
	s.ulEWMA.Reset()
	s.refreshSnapshot(true)
	if st != nil {
		if err := st.SyncAndReleaseForFinalizeContext(ctx); err != nil {
			s.markClosed()
			if !s.stopped.Load() {
				s.cleanupOnExit(ctx)
			}
			if ctx.Err() == nil && !s.stopped.Load() {
				s.cb.OnError(errorKindForBT(err), err)
			}
			return false, err
		}
	}
	s.refreshSnapshot(true)
	if ctx.Err() != nil || s.stopped.Load() || s.currentPhase() != phaseFinalizing {
		return false, context.Canceled
	}
	s.cb.OnCompleted()
	return true, nil
}

func (s *Session) waitForFinalized(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.stopped.Load() {
		return context.Canceled
	}
	select {
	case <-s.finalizedCh:
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.stopped.Load() {
			return context.Canceled
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Session) runSeedingPhase(ctx context.Context, transitionedFromDownload bool) {
	if err := s.enterSeedingPhase(ctx, transitionedFromDownload); err != nil {
		s.handleEnterSeedingError(ctx, err)
		return
	}
	s.mu.RLock()
	st := s.storage
	s.mu.RUnlock()
	if err := st.VerifySeedingFilesPresent(); err != nil {
		s.abortSeedingOnError(ctx, err)
		return
	}

	seedingStarted := s.engine.cfg.Clock.Now()
	timer := s.engine.cfg.Clock.NewTimer(defaultTickInterval)
	defer timer.Stop()
	healthTimer := s.engine.cfg.Clock.NewTimer(seedingHealthInterval)
	defer healthTimer.Stop()
	missingCh := st.SeedingMissingCh()

	for {
		if ctx.Err() != nil || s.stopped.Load() {
			s.cleanupIfUnstopped(ctx)
			return
		}
		if err := st.SeedingMissingErr(); err != nil {
			s.abortSeedingOnError(ctx, err)
			return
		}
		snap, _ := s.refreshSnapshot(true)
		if s.seedingGoalReached(snap.UploadedLength, seedingStarted) {
			stopCtx := context.WithoutCancel(ctx)
			boundedCtx, cancel := context.WithTimeout(stopCtx, defaultStopAnnounceCap)
			_ = s.stopTorrentAndAnnounce(boundedCtx, false)
			cancel()
			if ctx.Err() == nil && !s.stopped.Load() {
				s.cb.OnCompleted()
			}
			return
		}
		select {
		case <-ctx.Done():
			s.cleanupIfUnstopped(ctx)
			return
		case <-missingCh:
		case <-healthTimer.C():
			if ctx.Err() != nil || s.stopped.Load() {
				s.cleanupIfUnstopped(ctx)
				return
			}
			if err := st.VerifySeedingFilesPresent(); err != nil {
				s.abortSeedingOnError(ctx, err)
				return
			}
			healthTimer.Reset(seedingHealthInterval)
		case <-timer.C():
			timer.Reset(defaultTickInterval)
		}
	}
}

func (s *Session) handleEnterSeedingError(ctx context.Context, err error) {
	if !errors.Is(err, context.Canceled) && ctx.Err() == nil && !s.stopped.Load() {
		s.abortSeedingOnError(ctx, err)
		return
	}
	s.cleanupIfUnstopped(ctx)
}

func (s *Session) abortSeedingOnError(ctx context.Context, err error) {
	s.markClosed()
	if !s.stopped.Load() {
		s.cleanupOnExit(ctx)
	}
	if ctx.Err() == nil && !s.stopped.Load() {
		s.cb.OnError(errorKindForBT(err), err)
	}
}

func (s *Session) enterSeedingPhase(ctx context.Context, transitionedFromDownload bool) error {
	if ctx.Err() != nil || s.stopped.Load() {
		return context.Canceled
	}
	s.mu.RLock()
	if ctx.Err() != nil || s.stopped.Load() || s.currentPhase() == phaseClosed {
		s.mu.RUnlock()
		return context.Canceled
	}
	st := s.storage
	s.mu.RUnlock()

	if !transitionedFromDownload && st != nil {
		if err := st.EnterSeedingMode(); err != nil {
			return err
		}
	}

	s.mu.Lock()
	if ctx.Err() != nil || s.stopped.Load() || !s.transitionPhaseLocked(phaseSeeding) {
		s.mu.Unlock()
		return context.Canceled
	}
	s.metrics.DownloadSpeed = 0
	tor := s.tor
	s.mu.Unlock()

	s.dlEWMA.Reset()
	if tor != nil && ctx.Err() == nil && !s.stopped.Load() {
		tor.DisallowDataDownload()
		tor.AllowDataUpload()
	}
	if transitionedFromDownload && ctx.Err() == nil && !s.stopped.Load() {
		s.cb.OnStateHint(task.StateSeeding)
	}
	return nil
}

func (s *Session) cleanupIfUnstopped(ctx context.Context) {
	if !s.stopped.Load() {
		s.cleanupOnExit(ctx)
	}
}

func (s *Session) seedingGoalReached(uploaded int64, seedingStarted time.Time) bool {
	opts := s.currentOptions()
	if seedDur, ok := opts.SeedTime.Duration(); ok {
		d := seedDur.Std()
		if d <= 0 || s.engine.cfg.Clock.Since(seedingStarted) >= d {
			return true
		}
	}
	if opts.SeedRatio > 0 {
		s.mu.RLock()
		st := s.storage
		s.mu.RUnlock()
		totalSelected := int64(0)
		if st != nil {
			totalSelected = st.TotalSelectedBytes()
		}
		target := math.Ceil(float64(totalSelected) * opts.SeedRatio)
		if float64(uploaded) >= target {
			return true
		}
	}
	return false
}

func (s *Session) allSelectedPiecesCompleteFromMask(complete []bool) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.allSelectedPiecesCompleteLocked(complete)
}

func (s *Session) allSelectedPiecesCompleteLocked(complete []bool) bool {
	mask := s.selectedMask
	if len(mask) == 0 || len(complete) < len(mask) {
		return false
	}
	for i, wanted := range mask {
		if wanted && !complete[i] {
			return false
		}
	}
	return true
}

func (s *Session) refreshSnapshot(emit bool) (task.TaskProgress, task.TaskLiveMetrics) {
	snap, metrics, _ := s.refreshSnapshotWithCompletion(emit)
	return snap, metrics
}

func (s *Session) refreshSnapshotWithCompletion(emit bool) (task.TaskProgress, task.TaskLiveMetrics, []bool) {
	s.mu.RLock()
	if s.stopped.Load() || s.currentPhase() == phaseClosed {
		snap := s.progress.Clone()
		metrics := s.metrics.Clone()
		s.mu.RUnlock()
		return snap, metrics, nil
	}
	tor := s.tor
	st := s.storage
	layout := s.layout
	pt := s.peerTracker
	s.mu.RUnlock()

	// Read anacrolix/torrent state outside s.mu and st.mu to prevent ABBA deadlock with Client._mu during tor.Drop().
	var (
		hasSample bool
		stats     torrent.TorrentStats
		complete  []bool
		bf        []byte
		completed int64
		perFile   []int64
		numPieces int
		totalLen  int64
		pieceLen  int64
		sampleAt  time.Time
	)
	phaseBeforeSample := s.currentPhase()
	downloadActiveBeforeSample := phaseBeforeSample == phaseInitializing || phaseBeforeSample == phaseDownloading
	if tor != nil && tor.Info() != nil && layout != nil {
		hasSample = true
		stats = tor.Stats()
		sampleAt = s.engine.cfg.Clock.Now()
		numPieces = layout.numPieces
		totalLen = layout.totalLength
		pieceLen = layout.pieceLength
		complete = snapshotPieceCompletion(tor, numPieces)
		bf = buildBitfieldFromMask(complete)
		if st != nil {
			completed, perFile = st.SelectedCompletedBytesByFile(complete)
		} else {
			completed = tor.BytesCompleted()
		}
		completed = clampInt64(completed, 0, totalLen)
		if emit && pt != nil {
			peerDownloading := downloadActiveBeforeSample && !s.allSelectedPiecesCompleteFromMask(complete)
			pt.sampleTorrentPeers(tor, sampleAt, peerDownloading)
		}
	}

	seedingMissing := st != nil && st.SeedingMissingErr() != nil

	s.mu.Lock()
	curPhase := s.currentPhase()
	if hasSample && !s.stopped.Load() && curPhase != phaseClosed {
		uploaded := s.baseUploaded + max(stats.BytesWrittenData.Int64(), 0)
		readBytes := max(stats.BytesReadUsefulData.Int64(), 0)

		downloadActive := (curPhase == phaseInitializing || curPhase == phaseDownloading) &&
			!s.allSelectedPiecesCompleteLocked(complete)
		uploadActive := curPhase == phaseInitializing || curPhase == phaseDownloading || curPhase == phaseSeeding
		dlSpeed := s.updateDownloadMeterLocked(downloadActive, sampleAt, readBytes)
		ulSpeed := s.updateUploadMeterLocked(uploadActive, sampleAt, uploaded)

		s.progress.TotalLength = totalLen
		s.progress.UploadedLength = uploaded
		s.progress.PieceLength = pieceLen
		s.progress.NumPieces = numPieces
		s.applyCompletionProgressLocked(curPhase, seedingMissing, completed, bf, perFile)
		s.metrics.DownloadSpeed = dlSpeed
		s.metrics.UploadSpeed = ulSpeed
		s.metrics.Connections = max(stats.ActivePeers, 0)
		s.metrics.NumSeeders = max(stats.ConnectedSeeders, 0)
	}
	snap := s.progress.Clone()
	metrics := s.metrics.Clone()
	s.mu.Unlock()

	if emit && !s.stopped.Load() && s.currentPhase() != phaseClosed && snap.Validate() == nil {
		s.cb.OnProgress(snap, metrics)
	}
	return snap, metrics, complete
}

func (s *Session) updateDownloadMeterLocked(active bool, sampleAt time.Time, readBytes int64) int64 {
	if !active {
		s.lastReadBytes = readBytes
		s.dlEWMA.Reset()
		return 0
	}
	if delta := readBytes - s.lastReadBytes; delta > 0 {
		s.dlEWMA.AddAt(sampleAt, delta)
		s.lastReadBytes = readBytes
	}
	return max(s.dlEWMA.RateAt(sampleAt), 0)
}

func (s *Session) updateUploadMeterLocked(active bool, sampleAt time.Time, uploaded int64) int64 {
	if !active {
		s.lastSentBytes = uploaded
		s.ulEWMA.Reset()
		return 0
	}
	if delta := uploaded - s.lastSentBytes; delta > 0 {
		s.ulEWMA.AddAt(sampleAt, delta)
		s.lastSentBytes = uploaded
	}
	return max(s.ulEWMA.RateAt(sampleAt), 0)
}

func snapshotPieceCompletion(tor *torrent.Torrent, numPieces int) []bool {
	if tor == nil || numPieces <= 0 {
		return nil
	}
	// PieceStateRuns takes Client._mu RLock once in O(runs), avoiding O(numPieces) lock acquisitions against peer writes.
	runs := tor.PieceStateRuns()
	complete := make([]bool, numPieces)
	idx := 0
	for _, run := range runs {
		if run.Length <= 0 {
			continue
		}
		end := min(idx+run.Length, numPieces)
		if run.Complete {
			for i := idx; i < end; i++ {
				complete[i] = true
			}
		}
		idx = end
		if idx >= numPieces {
			break
		}
	}
	return complete
}

func liveCompletedAndTotal(tor *torrent.Torrent, st *scopedTorrentStorage) (completed, total int64) {
	if tor == nil || tor.Info() == nil {
		return 0, 0
	}
	if st != nil {
		complete := snapshotPieceCompletion(tor, tor.NumPieces())
		total = st.TotalSelectedBytes()
		completed = clampInt64(st.SelectedCompletedBytes(complete), 0, total)
		return completed, total
	}
	total = tor.Info().TotalLength()
	completed = clampInt64(tor.BytesCompleted(), 0, total)
	return completed, total
}

func (s *Session) applySubscribedTrackers(trackers []string) {
	if len(trackers) == 0 || s.stopped.Load() || s.currentPhase() == phaseClosed {
		return
	}
	s.mu.Lock()
	if s.stopped.Load() || s.currentPhase() == phaseClosed || s.isPrivate || s.tor == nil || s.layout == nil || s.client == nil {
		s.mu.Unlock()
		return
	}
	if s.injectedSubTrackers == nil {
		s.injectedSubTrackers = make(map[string]struct{}, len(trackers))
	}
	var toAdd []string
	for _, tr := range trackers {
		if _, exists := s.injectedSubTrackers[tr]; exists {
			continue
		}
		s.injectedSubTrackers[tr] = struct{}{}
		toAdd = append(toAdd, tr)
	}
	tor := s.tor
	cl := s.client
	s.mu.Unlock()

	if len(toAdd) == 0 {
		return
	}
	if s.engine.isPrivateClient(cl) {
		return
	}
	info := tor.Info()
	if info == nil || (info.Private != nil && *info.Private) {
		return
	}
	tiers := make([][]string, len(toAdd))
	for i, tr := range toAdd {
		tiers[i] = []string{tr}
	}
	tor.AddTrackers(tiers)
}

func (s *Session) shutdown(ctx context.Context, syncFiles bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if syncFiles {
		s.syncOnStop.Store(true)
	}
	s.mu.Lock()
	s.stopped.Store(true)
	s.mu.Unlock()
	s.nursery.Cancel(nil)
	s.markClosed()

	_ = s.nursery.Close()
	// Drain in-flight UpdateOptions after s.run() exits and before stopTorrentAndAnnounce drops tor and closes storage.
	s.drainUpdateOptionsAndMarkClosed()

	err := s.stopTorrentAndAnnounce(ctx, s.syncOnStop.Load())
	s.engine.unregisterSession(s)
	return err
}

func (s *Session) cleanupOnExit(ctx context.Context) {
	s.drainUpdateOptionsAndMarkClosed()

	stopCtx := context.WithoutCancel(ctx)
	boundedCtx, cancel := context.WithTimeout(stopCtx, defaultStopAnnounceCap)
	defer cancel()
	_ = s.stopTorrentAndAnnounce(boundedCtx, s.syncOnStop.Load())
}

func (s *Session) drainUpdateOptionsAndMarkClosed() {
	s.markClosed()
	s.updateMu.Lock()
	s.markClosed()
	s.updateMu.Unlock()
}

func (s *Session) stopTorrentAndAnnounce(ctx context.Context, syncFiles bool) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()

	s.dlEWMA.Reset()
	s.ulEWMA.Reset()

	s.mu.Lock()
	s.markClosedLocked()
	cl := s.client
	tor := s.tor
	st := s.storage
	trackers := slices.Clone(s.knownTrackers)
	skipVerify := !s.opts.CheckCertificate
	s.tor = nil
	s.storage = nil
	s.metrics.DownloadSpeed = 0
	s.metrics.UploadSpeed = 0
	s.metrics.Connections = 0
	s.metrics.NumSeeders = 0
	s.mu.Unlock()

	var stopSnap stoppedAnnounceSnapshot
	shouldAnnounce := tor != nil && cl != nil && s.stoppedSent.CompareAndSwap(false, true)
	if shouldAnnounce {
		completed, total := liveCompletedAndTotal(tor, st)
		stopSnap = captureStoppedSnapshot(
			cl, tor, s.fallbackStopInfoHash(), trackers, completed, total,
			s.engine.activeUserAgent(), skipVerify,
		)
	}

	stopErr := s.syncDropAndCloseStorage(ctx, tor, st, syncFiles)
	if shouldAnnounce {
		sendStoppedAnnounces(ctx, stopSnap, s.engine.logger)
	}
	return stopErr
}

func (s *Session) syncDropAndCloseStorage(
	ctx context.Context,
	tor *torrent.Torrent,
	st *scopedTorrentStorage,
	syncFiles bool,
) error {
	var errs []error
	if syncFiles && st != nil {
		st.SetSyncOnClose(true)
	}
	if tor != nil {
		tor.DisallowDataDownload()
	}
	if syncFiles && st != nil {
		syncCtx, cancel := boundedStopSyncContext(ctx)
		if err := st.SyncAndCloseWritersContext(syncCtx); err != nil {
			errs = append(errs, err)
		}
		cancel()
	}
	if tor != nil {
		tor.Drop()
	}
	if st != nil {
		errs = append(errs, st.Close())
	}
	return errors.Join(errs...)
}

func boundedStopSyncContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(ctx), defaultStopAnnounceCap)
}

func (s *Session) currentOptions() option.EffectiveTaskOptions {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.opts.Clone()
}
