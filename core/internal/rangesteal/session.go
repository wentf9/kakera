package rangesteal

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/internal/foundation/actor"
	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/ports"
)

const maxIncompleteFlushes = 3

type sessionPhase uint8

const (
	phaseProbing sessionPhase = iota + 1
	phaseTransferring
	phaseFlushing
	phasePausing
	phaseErrorFlushing
	phaseStopping
)

type terminalOutcome uint8

const (
	outcomeNone terminalOutcome = iota
	outcomeCompleted
	outcomeError
	outcomePaused
	outcomeCanceled
)

type evictReason uint8

const (
	evictNone evictReason = iota
	evictStall
	evictSlow
	evictHotSwap
)

type workerState struct {
	id             int
	slice          *ActiveSlice
	mirrorIdx      int
	mirrorGen      uint64
	cancel         context.CancelFunc
	ewma           *limiter.EWMA
	startedAt      time.Time
	lastProgressAt time.Time
	lastCursor     int64
	evicted        bool
	evictReason    evictReason
}

type actorReq struct {
	workerID int
	reply    chan sliceGrant
}

type sliceGrant struct {
	stop        bool
	rangedMode  bool
	knownTotal  int64
	slice       *ActiveSlice
	uri         string
	mirrorIdx   int
	mirrorGen   uint64
	mirrorEWMA  *limiter.EWMA
	mirrorBytes *atomic.Int64
	fetchOpts   ports.FetchOptions
	sliceCtx    context.Context
	sink        ports.DiskSink
	ewma        *limiter.EWMA
}

type actorCtrl interface {
	sealedActorCtrl()
}

type ctrlStart struct{}

type mirrorProbeOutcome struct {
	index        int
	meta         ports.ResourceMeta
	rtt          time.Duration
	err          error
	stragglerCut bool
}

type ctrlProbeDone struct {
	probeGen      uint64
	mirrorGen     uint64
	meta          ports.ResourceMeta
	primaryIdx    int
	targetDest    pathalg.LocalRootedDest
	partDest      pathalg.LocalRootedDest
	initialSegs   interval.Set
	sink          ports.DiskSink
	probeOutcomes []mirrorProbeOutcome
	partWiped     bool
	err           error
}

type ctrlMirrorProbed struct {
	mirrorIdx int
	mirrorGen uint64
	probeGen  uint64
	meta      ports.ResourceMeta
	rtt       time.Duration
	err       error
}

type ctrlSinkResetDone struct {
	workerID int
	sink     ports.DiskSink
	err      error
}

type ctrlAckFlushed struct {
	offset int64
	length int64
}

type ctrlSliceDone struct {
	workerID   int
	slice      *ActiveSlice
	mirrorIdx  int
	mirrorGen  uint64
	bytesRead  int64
	reachedEOF bool
	diskErr    bool
	err        error
}

type ctrlWorkerExit struct {
	workerID int
}

type ctrlFlushDone struct {
	gen uint64
	err error
}

type ctrlPauseFlushDone struct {
	err error
}

type ctrlWatchdogTick struct{}

type ctrlCheckpointTick struct{}

type ctrlAckDurable struct {
	gen      uint64
	segments interval.Set
	err      error
}

type ctrlRetryWakeup struct {
	gen uint64
}

type ctrlUpdateOptions struct {
	update ports.SessionUpdate
	reply  chan error
}

type ctrlStop struct {
	pause bool
	ctx   context.Context
}

func (*ctrlStart) sealedActorCtrl()          {}
func (*ctrlProbeDone) sealedActorCtrl()      {}
func (*ctrlMirrorProbed) sealedActorCtrl()   {}
func (*ctrlSinkResetDone) sealedActorCtrl()  {}
func (*ctrlAckFlushed) sealedActorCtrl()     {}
func (*ctrlSliceDone) sealedActorCtrl()      {}
func (*ctrlWorkerExit) sealedActorCtrl()     {}
func (*ctrlFlushDone) sealedActorCtrl()      {}
func (*ctrlPauseFlushDone) sealedActorCtrl() {}
func (*ctrlWatchdogTick) sealedActorCtrl()   {}
func (*ctrlCheckpointTick) sealedActorCtrl() {}
func (*ctrlAckDurable) sealedActorCtrl()     {}
func (*ctrlRetryWakeup) sealedActorCtrl()    {}
func (*ctrlUpdateOptions) sealedActorCtrl()  {}
func (*ctrlStop) sealedActorCtrl()           {}

//kakera:opaque
//kakera:failclosed
type Session struct {
	engine           *Engine
	task             task.Task
	workDir          pathalg.LocalDir
	cb               ports.SessionCallbacks
	rootNursery      *conc.Nursery
	actor            *actor.DualActor[actorReq, actorCtrl]
	doneCh           chan struct{}
	progressNotifyCh chan struct{}
	initialized      bool

	stopRequested      atomic.Bool
	metaResolved       atomic.Bool
	priorProgressWiped atomic.Bool
	snapMu             sync.RWMutex
	snapshot           task.TaskProgress
	snapshotMetrics    task.TaskLiveMetrics
	snapshotDone       bool
	serverEntries      []serverEntrySnapshot

	workerNursery *conc.Nursery
	phase         sessionPhase
	outcome       terminalOutcome
	termKind      task.ErrorKind
	termErr       error
	pauseCtx      context.Context

	opts        option.EffectiveTaskOptions
	fetchOpts   ports.FetchOptions
	taskBucket  *limiter.Bucket
	rateChain   *limiter.Chain
	sessionEWMA *limiter.EWMA

	meta        ports.ResourceMeta
	targetDest  pathalg.LocalRootedDest
	partDest    pathalg.LocalRootedDest
	totalLength int64
	rangedMode  bool
	sink        ports.DiskSink

	flushedSegments interval.Set
	durableSegments interval.Set

	mirrors       *mirrorPool
	pendingQueue  []interval.Range
	seqPending    bool
	streamEOF     bool
	streamEOFSize int64

	activeWorkers map[int]*workerState
	liveWorkers   map[int]struct{}
	nextWorkerID  int
	nextSliceID   int
	maxWorkers    int
	minSplitSize  int64

	probeActive          bool
	probeGen             uint64
	probeCancel          context.CancelFunc
	reprobeRequested     bool
	mirrorProbesInFlight int
	mirrorProbeCtx       context.Context
	mirrorProbeCancel    context.CancelFunc

	waitingRetry bool
	retryGen     uint64
	retryCancel  context.CancelFunc

	flushingInFlight       bool
	terminalFlushStarted   bool
	flushGen               uint64
	flushCancel            context.CancelFunc
	pauseFlushBridgeStop   func() bool
	syncInFlight           bool
	syncGen                uint64
	syncCancel             context.CancelFunc
	lastFlushCovered       int64
	incompleteFlushRepeats int
}

func (s *Session) IsValid() bool {
	return s != nil && s.initialized
}

func (s *Session) Pause(ctx context.Context) error {
	if !s.IsValid() || ctx == nil {
		return ports.ErrInvalidArgument
	}
	s.stopRequested.Store(true)
	s.actor.SendControl(&ctrlStop{pause: true, ctx: ctx})
	<-s.doneCh
	_ = s.rootNursery.Wait()
	return nil
}

func (s *Session) Cancel(ctx context.Context) error {
	if !s.IsValid() || ctx == nil {
		return ports.ErrInvalidArgument
	}
	s.stopRequested.Store(true)
	s.actor.SendControl(&ctrlStop{pause: false, ctx: ctx})
	<-s.doneCh
	_ = s.rootNursery.Wait()
	return nil
}

func (s *Session) UpdateOptions(update ports.SessionUpdate) error {
	if !s.IsValid() {
		return ports.ErrInvalidArgument
	}
	if s.stopRequested.Load() {
		return ErrSessionClosed
	}
	cloned, err := validateAndCloneUpdate(update)
	if err != nil {
		return err
	}
	reply := make(chan error, 1)
	if !s.actor.SendControl(&ctrlUpdateOptions{update: cloned, reply: reply}) {
		return ErrSessionClosed
	}
	select {
	case err := <-reply:
		return err
	case <-s.actor.Done():
		return ErrSessionClosed
	}
}

func validateAndCloneUpdate(update ports.SessionUpdate) (ports.SessionUpdate, error) {
	cp := ports.SessionUpdate{
		Options: update.Options.Clone(),
	}
	if uris, ok := update.URIs.Get(); ok {
		if len(uris) == 0 {
			return ports.SessionUpdate{}, fmt.Errorf("%w: hot-swap URIs must not be empty", ports.ErrInvalidArgument)
		}
		for _, u := range uris {
			if !isSupportedHTTPURI(u) {
				return ports.SessionUpdate{}, fmt.Errorf("%w: %w", ports.ErrInvalidArgument, ErrUnsupportedURI)
			}
		}
		cp.URIs = algebraic.Some(cloneMirrorURIs(uris))
	}
	return cp, nil
}

func (s *Session) Snapshot() (task.TaskProgress, task.TaskLiveMetrics) {
	if !s.IsValid() {
		return task.TaskProgress{}, task.TaskLiveMetrics{}
	}
	s.snapMu.RLock()
	snap := s.snapshot.Clone()
	metrics := s.snapshotMetrics.Clone()
	done := s.snapshotDone
	s.snapMu.RUnlock()
	if !done && s.metaResolved.Load() {
		metrics.DownloadSpeed = s.sessionEWMA.Rate()
	}
	return snap, metrics
}

func (s *Session) Peers() []ports.PeerInfo {
	return nil
}

func (s *Session) Servers() []ports.ServerInfo {
	if !s.IsValid() {
		return nil
	}
	s.snapMu.RLock()
	entries := s.serverEntries
	done := s.snapshotDone
	s.snapMu.RUnlock()
	if len(entries) == 0 {
		return nil
	}
	out := make([]ports.ServerInfo, len(entries))
	for i, e := range entries {
		cur := e.currentURI
		if cur == "" {
			cur = e.uri
		}
		var speed int64
		if !done && e.ewma != nil {
			speed = e.ewma.Rate()
		}
		out[i] = ports.ServerInfo{
			URI:           e.uri,
			CurrentURI:    cur,
			DownloadSpeed: speed,
		}
	}
	return out
}

func (s *Session) publishServerEntries() {
	entries := s.mirrors.serverSnapshots()
	s.snapMu.Lock()
	s.serverEntries = entries
	s.snapMu.Unlock()
}

func (s *Session) onAckFlushed(offset, length int64) {
	if offset < 0 || length <= 0 {
		return
	}
	s.actor.SendControl(&ctrlAckFlushed{offset: offset, length: length})
}

func workerEWMAWindow(slowGrace time.Duration) time.Duration {
	if slowGrace <= 0 {
		return defaultSessionEWMAWin
	}
	win := slowGrace / 3
	if win < minWorkerEWMAWin {
		win = minWorkerEWMAWin
	}
	if win > defaultSessionEWMAWin {
		win = defaultSessionEWMAWin
	}
	return win
}

func closeSinkBestEffort(sink ports.DiskSink) {
	if sink != nil {
		_ = sink.Close()
	}
}
