package scheduler

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
)

type schedReq interface{ isSchedReq() }
type schedCtrl interface{ isSchedCtrl() }

type taskResult struct {
	task *task.Task
	err  error
}

type taskListResult struct {
	tasks []*task.Task
	err   error
}

type globalStatResult struct {
	stat events.GlobalStat
	err  error
}

type searchResult struct {
	res SearchResult
	err error
}

type stateCountsResult struct {
	counts StateCounts
	err    error
}

type globalOptsResult struct {
	eff option.EffectiveGlobalOptions
	dyn option.GlobalOptionLayer
	err error
}

type globalOptsSnapshotResult struct {
	snap GlobalOptionsSnapshot
	err  error
}

type effectiveOptsResult struct {
	opts option.EffectiveTaskOptions
	err  error
}

type peersResult struct {
	peers []ports.PeerInfo
	err   error
}

type serversResult struct {
	servers []FileServers
	err     error
}

type changeURIResult struct {
	deleted int
	added   int
	err     error
}

type intResult struct {
	val int
	err error
}

type int64Result struct {
	val int64
	err error
}

type (
	reqAddURI struct {
		ctx   context.Context
		req   AddURIRequest
		reply chan taskResult
	}
	reqAddTorrent struct {
		ctx   context.Context
		req   AddTorrentRequest
		reply chan taskResult
	}
	reqGetTask struct {
		ctx   context.Context
		gid   task.GID
		reply chan taskResult
	}
	reqTellActive struct {
		ctx   context.Context
		reply chan taskListResult
	}
	reqTellWaiting struct {
		ctx    context.Context
		offset int
		num    int
		reply  chan taskListResult
	}
	reqTellStopped struct {
		ctx    context.Context
		offset int
		num    int
		reply  chan taskListResult
	}
	reqGlobalStat struct {
		ctx   context.Context
		reply chan globalStatResult
	}
	reqGetGlobalOptions struct {
		ctx   context.Context
		reply chan globalOptsResult
	}
	reqGetEffectiveGlobalOptions struct {
		ctx   context.Context
		reply chan globalOptsSnapshotResult
	}
	reqGetEffectiveOptions struct {
		ctx   context.Context
		gid   task.GID
		reply chan effectiveOptsResult
	}
	reqGetPeers struct {
		ctx   context.Context
		gid   task.GID
		reply chan peersResult
	}
	reqGetServers struct {
		ctx   context.Context
		gid   task.GID
		reply chan serversResult
	}
	reqSearchTasks struct {
		ctx    context.Context
		filter TaskFilter
		reply  chan searchResult
	}
	reqStateCounts struct {
		ctx   context.Context
		reply chan stateCountsResult
	}
	reqFlushProgress struct{}
)

func (reqAddURI) isSchedReq()                    {}
func (reqAddTorrent) isSchedReq()                {}
func (reqGetTask) isSchedReq()                   {}
func (reqTellActive) isSchedReq()                {}
func (reqTellWaiting) isSchedReq()               {}
func (reqTellStopped) isSchedReq()               {}
func (reqGlobalStat) isSchedReq()                {}
func (reqGetGlobalOptions) isSchedReq()          {}
func (reqGetEffectiveGlobalOptions) isSchedReq() {}
func (reqGetEffectiveOptions) isSchedReq()       {}
func (reqGetPeers) isSchedReq()                  {}
func (reqGetServers) isSchedReq()                {}
func (reqSearchTasks) isSchedReq()               {}
func (reqStateCounts) isSchedReq()               {}
func (reqFlushProgress) isSchedReq()             {}

type (
	ctrlBootstrap struct {
		ctx   context.Context
		reply chan error
	}
	ctrlPause struct {
		ctx   context.Context
		gid   task.GID
		force bool
		reply chan error
	}
	ctrlPauseAll struct {
		ctx   context.Context
		force bool
		reply chan error
	}
	ctrlUnpause struct {
		ctx   context.Context
		gid   task.GID
		reply chan error
	}
	ctrlUnpauseAll struct {
		ctx   context.Context
		reply chan error
	}
	ctrlCancel struct {
		ctx   context.Context
		gid   task.GID
		reply chan error
	}
	ctrlRemove struct {
		ctx   context.Context
		gid   task.GID
		force bool
		reply chan error
	}
	ctrlRemoveDownloadResult struct {
		ctx   context.Context
		gid   task.GID
		reply chan error
	}
	ctrlPurgeDownloadResult struct {
		ctx   context.Context
		reply chan int64Result
	}
	ctrlChangePosition struct {
		ctx   context.Context
		gid   task.GID
		pos   int
		how   PositionHow
		reply chan intResult
	}
	ctrlChangeOption struct {
		ctx   context.Context
		gid   task.GID
		layer option.TaskOptionLayer
		reply chan error
	}
	ctrlRecheck struct {
		ctx   context.Context
		gid   task.GID
		reply chan error
	}
	ctrlSetFilePriorities struct {
		ctx        context.Context
		gid        task.GID
		priorities map[int]int
		reply      chan error
	}
	ctrlChangeGlobalOption struct {
		ctx   context.Context
		layer option.GlobalOptionLayer
		reply chan error
	}
	ctrlUpdateStaticConfig struct {
		upd   StaticConfigUpdate
		reply chan error
	}
	ctrlUpdateURIs struct {
		ctx   context.Context
		gid   task.GID
		uris  []string
		reply chan error
	}
	ctrlChangeURI struct {
		ctx       context.Context
		gid       task.GID
		fileIndex int
		delURIs   []string
		addURIs   []string
		position  algebraic.Option[int]
		reply     chan changeURIResult
	}
	ctrlBeginShutdown struct {
		ctx   context.Context
		reply chan chan struct{}
	}
	ctrlFinalFlush struct {
		ctx   context.Context
		reply chan error
	}
	ctrlSessionStarted struct {
		id   task.TaskID
		gen  uint64
		sess ports.ProtocolSession
		err  error
	}
	ctrlSessionMetadata struct {
		id    task.TaskID
		gen   uint64
		meta  ports.ResolvedMetadata
		reply chan error
	}
	ctrlSessionProgress struct {
		id     task.TaskID
		gen    uint64
		bridge *sessionBridge
	}
	ctrlSessionStateHint struct {
		id    task.TaskID
		gen   uint64
		state task.TaskStateKind
	}
	ctrlSessionCompleted struct {
		id     task.TaskID
		gen    uint64
		bridge *sessionBridge
	}
	ctrlSessionError struct {
		id     task.TaskID
		gen    uint64
		code   int
		err    error
		bridge *sessionBridge
	}
	ctrlSessionStopped struct {
		id          task.TaskID
		gen         uint64
		hasSnapshot bool
		snap        task.TaskProgress
	}
	ctrlVerifyProgress struct {
		id   task.TaskID
		gen  uint64
		gate *verifyProgressGate
	}
	ctrlVerifyDone struct {
		id     task.TaskID
		gen    uint64
		err    error
		report *recheckReport
	}
	ctrlVerifyExited struct {
		id  task.TaskID
		gen uint64
	}
	ctrlFinalizePhaseSync struct {
		id    task.TaskID
		gen   uint64
		files []task.TaskFile
		phase task.FinalizingPhase
	}
	ctrlFinalizeDone struct {
		id  task.TaskID
		gen uint64
		res FinalizeResult
		err error
	}
	ctrlRetryPendingOps struct {
		gen uint64
	}
)

func (ctrlBootstrap) isSchedCtrl()            {}
func (ctrlPause) isSchedCtrl()                {}
func (ctrlPauseAll) isSchedCtrl()             {}
func (ctrlUnpause) isSchedCtrl()              {}
func (ctrlUnpauseAll) isSchedCtrl()           {}
func (ctrlCancel) isSchedCtrl()               {}
func (ctrlRemove) isSchedCtrl()               {}
func (ctrlRemoveDownloadResult) isSchedCtrl() {}
func (ctrlPurgeDownloadResult) isSchedCtrl()  {}
func (ctrlChangePosition) isSchedCtrl()       {}
func (ctrlChangeOption) isSchedCtrl()         {}
func (ctrlRecheck) isSchedCtrl()              {}
func (ctrlSetFilePriorities) isSchedCtrl()    {}
func (ctrlChangeGlobalOption) isSchedCtrl()   {}
func (ctrlUpdateStaticConfig) isSchedCtrl()   {}
func (ctrlUpdateURIs) isSchedCtrl()           {}
func (ctrlChangeURI) isSchedCtrl()            {}
func (ctrlBeginShutdown) isSchedCtrl()        {}
func (ctrlFinalFlush) isSchedCtrl()           {}
func (ctrlSessionStarted) isSchedCtrl()       {}
func (ctrlSessionMetadata) isSchedCtrl()      {}
func (ctrlSessionProgress) isSchedCtrl()      {}
func (ctrlSessionStateHint) isSchedCtrl()     {}
func (ctrlSessionCompleted) isSchedCtrl()     {}
func (ctrlSessionError) isSchedCtrl()         {}
func (ctrlSessionStopped) isSchedCtrl()       {}
func (ctrlVerifyProgress) isSchedCtrl()       {}
func (ctrlVerifyDone) isSchedCtrl()           {}
func (ctrlVerifyExited) isSchedCtrl()         {}
func (ctrlFinalizePhaseSync) isSchedCtrl()    {}
func (ctrlFinalizeDone) isSchedCtrl()         {}
func (ctrlRetryPendingOps) isSchedCtrl()      {}

type deferredKind uint8

const (
	deferredPause deferredKind = iota + 1
	deferredPauseBestEffort
	deferredCancel
	deferredRemove
)

type deferredControl struct {
	kind          deferredKind
	force         bool
	ctx           context.Context
	reply         chan error
	hasRemoveOpts bool
	removeOpts    RemoveOptions
	removeReply   chan removeResult
}

type persistRetryKind uint8

const (
	persistRetryNone persistRetryKind = iota
	persistRetryStartErr
	persistRetryDownloadFinished
	persistRetrySeedingFinished
	persistRetrySessionError
	persistRetryVerifyOk
	persistRetryVerifyFail
	persistRetryFinalizeOk
	persistRetryFinalizeFail
	persistRetryStagedRecheck
)

type persistRetryState struct {
	kind             persistRetryKind
	code             int
	msg              string
	hasVerifyFlag    bool
	verifyChecksum   bool
	workDir          pathalg.LocalDir
	seed             bool
	finalizeRes      FinalizeResult
	needsStep2Commit bool
	verifyOutcome    fsm.VerifySuccessOutcome
	recheckProgress  *recheckProgressUpdate
	startedAt        time.Time
}

func (r *persistRetryState) isFinalizeRetry() bool {
	return r != nil && (r.kind == persistRetryFinalizeOk || r.kind == persistRetryFinalizeFail)
}

func (r *persistRetryState) survivesShutdown() bool {
	return r.isFinalizeRetry() || (r != nil && r.kind == persistRetryStagedRecheck)
}

type pendingPartCleanup struct {
	workDir pathalg.LocalDir
	parts   []pathalg.LocalRootedDest
}

type taskDrainState struct {
	inFlightStarts    map[uint64]struct{}
	stoppingSessions  map[uint64]struct{}
	inFlightVerifiers map[uint64]struct{}
	lastSessionGen    uint64
	evictedGen        uint64
}

type taskEntry struct {
	task     task.Task
	fsmState fsm.TaskState

	activeSessionGen  uint64
	lastSessionGen    uint64
	evictedGen        uint64
	session           ports.ProtocolSession
	sessionCancel     context.CancelFunc
	sessionBridge     *sessionBridge
	pendingOptsUpdate bool
	pendingURIUpdate  bool
	pendingFinalized  bool

	activeVerifyGen   uint64
	verifyCancel      context.CancelFunc
	recheckMode       recheckKind
	activeFinalizeGen uint64

	dirtyProgress      bool
	needsBootReconcile bool
	deferredControls   []deferredControl
	persistRetry       *persistRetryState
}

func (e *taskEntry) hasLiveWorker() bool {
	return e.session != nil ||
		e.activeSessionGen != 0 ||
		e.activeVerifyGen != 0 ||
		e.activeFinalizeGen != 0 ||
		e.persistRetry != nil
}

type sessionBridge struct {
	sched      *Scheduler
	taskID     task.TaskID
	gen        uint64
	sessionCtx context.Context

	mu          sync.Mutex
	hasProgress bool
	latestProg  task.TaskProgress
	progQueued  bool
}

var _ ports.SessionCallbacks = (*sessionBridge)(nil)

func (b *sessionBridge) OnMetadataResolved(ctx context.Context, meta ports.ResolvedMetadata) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var sessionDone <-chan struct{}
	if b.sessionCtx != nil {
		if err := b.sessionCtx.Err(); err != nil {
			return err
		}
		sessionDone = b.sessionCtx.Done()
	}
	reply := make(chan error, 1)
	if !b.sched.actor.SendControl(ctrlSessionMetadata{
		id:    b.taskID,
		gen:   b.gen,
		meta:  meta.Clone(),
		reply: reply,
	}) {
		return ErrSchedulerClosed
	}
	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-sessionDone:
		return b.sessionCtx.Err()
	case <-b.sched.actor.Done():
		return ErrSchedulerClosed
	}
}

func (b *sessionBridge) OnProgress(snapshot task.TaskProgress) {
	b.mu.Lock()
	b.latestProg = snapshot.Clone()
	b.hasProgress = true
	shouldSend := !b.progQueued
	if shouldSend {
		b.progQueued = true
	}
	b.mu.Unlock()

	if shouldSend {
		b.sched.actor.SendControl(ctrlSessionProgress{
			id:     b.taskID,
			gen:    b.gen,
			bridge: b,
		})
	}
}

func (b *sessionBridge) takeProgress() (task.TaskProgress, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.progQueued = false
	if !b.hasProgress {
		return task.TaskProgress{}, false
	}
	snap := b.latestProg.Clone()
	b.hasProgress = false
	return snap, true
}

func (b *sessionBridge) OnStateHint(state task.TaskStateKind) {
	b.sched.actor.SendControl(ctrlSessionStateHint{
		id:    b.taskID,
		gen:   b.gen,
		state: state,
	})
}

func (b *sessionBridge) OnCompleted() {
	b.sched.actor.SendControl(ctrlSessionCompleted{
		id:     b.taskID,
		gen:    b.gen,
		bridge: b,
	})
}

func (b *sessionBridge) OnError(code int, err error) {
	b.sched.actor.SendControl(ctrlSessionError{
		id:     b.taskID,
		gen:    b.gen,
		code:   code,
		err:    err,
		bridge: b,
	})
}

type verifyProgressGate struct {
	latest  atomic.Int64
	pending atomic.Bool
}

func (g *verifyProgressGate) report(verified int64) bool {
	g.latest.Store(verified)
	return g.pending.CompareAndSwap(false, true)
}

func (g *verifyProgressGate) take() int64 {
	// Store(false) before Load() prevents lost updates: any concurrent report either precedes Load or wins the next CAS.
	g.pending.Store(false)
	return g.latest.Load()
}
