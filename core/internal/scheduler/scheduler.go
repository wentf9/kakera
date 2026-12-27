package scheduler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/foundation/actor"
	"github.com/wentf9/kakera/core/internal/foundation/limiter"
	"github.com/wentf9/kakera/core/ports"
)

//kakera:opaque
//kakera:failclosed
type Scheduler struct {
	cfg           normalizedConfig
	finalizer     *Finalizer
	idGen         *task.TaskIDGenerator
	globalLimiter *limiter.Bucket

	actor         *actor.DualActor[schedReq, schedCtrl]
	actorNursery  *conc.Nursery
	workerNursery *conc.Nursery
	runCtx        context.Context
	runCancel     context.CancelFunc
	timerCtx      context.Context
	timerCancel   context.CancelFunc

	streamPump *orderedStreamPump

	initialized  bool
	closing      atomic.Bool
	shutdownOnce sync.Once
	shutdownDone chan struct{}
	shutdownMu   sync.Mutex
	shutdownErr  error

	tasks                map[task.TaskID]*taskEntry
	byGID                map[task.GID]task.TaskID
	taskDrains           map[task.TaskID]*taskDrainState
	categories           map[task.CategoryName]task.Category
	globalDyn            option.GlobalOptionLayer
	effGlobal            option.EffectiveGlobalOptions
	nextQueueOrder       int64
	nextEventSeq         uint64
	nextSessionGen       uint64
	nextOpGen            uint64
	stoppedCount         int
	stoppedTotal         int
	shuttingDown         bool
	inFlightStarts       int
	inFlightStops        int
	inFlightFinalizers   int
	drainWaitCh          chan struct{}
	drainClosed          bool
	bootstrapMode        bool
	suppressSchedule     bool
	scheduleRetryPending bool
	seedingRetryPending  bool
	pendingPartCleanups  map[task.TaskID]pendingPartCleanup
	pendingFileDeletes   map[task.TaskID]*pendingFileDelete
	pendingFileMoves     map[task.TaskID]*pendingFileMove
	retryTimerActive     bool
	retryTimerGen        uint64
	retryTimerCancel     context.CancelFunc
	shutdownHasDeadline  bool
	shutdownStartedAt    time.Time
}

func New(cfg Config) (*Scheduler, error) {
	nc, err := cfg.validateAndNormalize()
	if err != nil {
		return nil, err
	}
	fin, err := NewFinalizer(nc.fs, nc.repo, nc.clock, nc.partSuffix)
	if err != nil {
		return nil, err
	}
	effGlobal, err := option.ResolveEffectiveGlobalOptions(
		option.GlobalOptionLayer{},
		nc.staticLayers.EnvCLI,
		nc.staticLayers.YAML,
	)
	if err != nil {
		return nil, fmt.Errorf("%w: static global options: %w", ErrInvalidConfig, err)
	}
	globalLim := nc.globalLimiter
	if globalLim == nil {
		globalLim, err = limiter.NewBucket(nc.clock, effGlobal.MaxOverallDownloadLimit.BytesPerSec(), 0)
		if err != nil {
			return nil, fmt.Errorf("%w: global limiter: %w", ErrInvalidConfig, err)
		}
	} else {
		if err := globalLim.SetLimit(effGlobal.MaxOverallDownloadLimit.BytesPerSec()); err != nil {
			return nil, fmt.Errorf("%w: configure global limiter: %w", ErrInvalidConfig, err)
		}
	}
	if err := attachGlobalDownloadLimiterToEngines(nc.engines, globalLim); err != nil {
		return nil, fmt.Errorf("%w: configure global download limiter: %w", ErrInvalidConfig, err)
	}
	if err := applyGlobalUploadLimitToEngines(nc.engines, effGlobal.MaxOverallUploadLimit.BytesPerSec()); err != nil {
		return nil, fmt.Errorf("%w: configure global upload limiter: %w", ErrInvalidConfig, err)
	}

	return startScheduler(nc, fin, globalLim, effGlobal)
}

func startScheduler(
	nc normalizedConfig,
	fin *Finalizer,
	globalLim *limiter.Bucket,
	effGlobal option.EffectiveGlobalOptions,
) (*Scheduler, error) {
	runCtx, runCancel := context.WithCancel(context.Background())
	timerCtx, timerCancel := context.WithCancel(runCtx)
	actorNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		timerCancel()
		runCancel()
		return nil, err
	}
	workerNursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = actorNursery.Close()
		timerCancel()
		runCancel()
		return nil, err
	}

	s := &Scheduler{
		cfg:                 nc,
		finalizer:           fin,
		idGen:               task.NewTaskIDGenerator(),
		globalLimiter:       globalLim,
		actorNursery:        actorNursery,
		workerNursery:       workerNursery,
		runCtx:              runCtx,
		runCancel:           runCancel,
		timerCtx:            timerCtx,
		timerCancel:         timerCancel,
		initialized:         true,
		shutdownDone:        make(chan struct{}),
		tasks:               make(map[task.TaskID]*taskEntry),
		byGID:               make(map[task.GID]task.TaskID),
		taskDrains:          make(map[task.TaskID]*taskDrainState),
		categories:          make(map[task.CategoryName]task.Category),
		pendingPartCleanups: make(map[task.TaskID]pendingPartCleanup),
		pendingFileDeletes:  make(map[task.TaskID]*pendingFileDelete),
		pendingFileMoves:    make(map[task.TaskID]*pendingFileMove),
		effGlobal:           effGlobal,
		nextQueueOrder:      1,
	}

	dualActor, err := actor.NewDualActor(actor.DualActorConfig[schedReq, schedCtrl]{
		AcquireBuffer:  nc.acquireBuffer,
		OnRequest:      s.onRequest,
		OnControl:      s.onControl,
		OnDrainRequest: s.onDrainRequest,
	})
	if err != nil {
		s.rollbackStart()
		return nil, err
	}
	s.actor = dualActor

	if nc.stream != nil {
		s.streamPump = newOrderedStreamPump(nc.stream, nc.streamBuffer, nc.streamConsumerActive, nc.clock)
		if err := workerNursery.Go(s.streamPump.run); err != nil {
			s.rollbackStart()
			return nil, err
		}
	}
	if err := actorNursery.Go(func(ctx context.Context) error {
		_ = s.actor.Run(ctx)
		return nil
	}); err != nil {
		s.rollbackStart()
		return nil, err
	}
	if err := workerNursery.Go(s.runFlushTimer); err != nil {
		s.actor.Stop()
		s.rollbackStart()
		return nil, err
	}
	return s, nil
}

func (s *Scheduler) rollbackStart() {
	s.timerCancel()
	s.runCancel()
	if s.streamPump != nil {
		s.streamPump.closeNow()
	}
	if s.actor != nil {
		s.actor.Stop()
	}
	_ = s.actorNursery.Close()
	_ = s.workerNursery.Close()
}

func (s *Scheduler) IsValid() bool {
	return s != nil && s.initialized
}

func (s *Scheduler) EnabledProtocols() []task.Protocol {
	if !s.IsValid() || len(s.cfg.engines) == 0 {
		return nil
	}
	protos := make([]task.Protocol, 0, len(s.cfg.engines))
	for _, eng := range s.cfg.engines {
		if !isEngineEnabled(eng) {
			continue
		}
		p := eng.Protocol()
		if p.IsValid() {
			protos = append(protos, p)
		}
	}
	if len(protos) == 0 {
		return nil
	}
	slices.Sort(protos)
	return slices.Compact(protos)
}

func (s *Scheduler) GlobalLimiter() *limiter.Bucket {
	if !s.IsValid() {
		return nil
	}
	return s.globalLimiter
}

func (s *Scheduler) Shutdown(ctx context.Context) error {
	if !s.IsValid() {
		return ErrSchedulerClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.shutdownOnce.Do(func() {
		defer close(s.shutdownDone)
		err := s.performShutdown(ctx)
		s.shutdownMu.Lock()
		s.shutdownErr = err
		s.shutdownMu.Unlock()
	})
	select {
	case <-s.shutdownDone:
		s.shutdownMu.Lock()
		err := s.shutdownErr
		s.shutdownMu.Unlock()
		return err
	default:
	}
	select {
	case <-s.shutdownDone:
		s.shutdownMu.Lock()
		err := s.shutdownErr
		s.shutdownMu.Unlock()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Scheduler) performShutdown(ctx context.Context) error {
	s.closing.Store(true)
	s.timerCancel()

	var errs []error
	drainCh, err := s.beginShutdownOnActor(ctx)
	if err != nil {
		errs = append(errs, err)
	} else if drainCh != nil {
		select {
		case <-drainCh:
		case <-ctx.Done():
			errs = append(errs, ctx.Err())
			s.runCancel()
		}
	}

	if flushErr := s.finalFlushOnActor(ctx); flushErr != nil {
		errs = append(errs, flushErr)
	}

	s.actor.Stop()
	<-s.actor.Done()
	s.runCancel()

	if s.streamPump != nil {
		if err := s.streamPump.finishAndWait(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	if err := s.actorNursery.Close(); err != nil {
		errs = append(errs, err)
	}
	if err := s.workerNursery.Close(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Scheduler) beginShutdownOnActor(ctx context.Context) (<-chan struct{}, error) {
	reply := make(chan chan struct{}, 1)
	if !s.actor.SendControl(ctrlBeginShutdown{ctx: ctx, reply: reply}) {
		return nil, nil
	}
	select {
	case drainCh := <-reply:
		return drainCh, nil
	case <-s.actor.Done():
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Scheduler) finalFlushOnActor(ctx context.Context) error {
	reply := make(chan error, 1)
	if !s.actor.SendControl(ctrlFinalFlush{ctx: ctx, reply: reply}) {
		return nil
	}
	select {
	case err := <-reply:
		return err
	case <-s.actor.Done():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Scheduler) Pause(ctx context.Context, gid task.GID, force bool) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if !gid.IsValid() {
		return fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlPause{ctx: ctx, gid: gid, force: force, reply: reply}
	})
}

func (s *Scheduler) Unpause(ctx context.Context, gid task.GID) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if !gid.IsValid() {
		return fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlUnpause{ctx: ctx, gid: gid, reply: reply}
	})
}

func (s *Scheduler) Cancel(ctx context.Context, gid task.GID) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if !gid.IsValid() {
		return fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlCancel{ctx: ctx, gid: gid, reply: reply}
	})
}

func (s *Scheduler) Remove(ctx context.Context, gid task.GID, force bool) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if !gid.IsValid() {
		return fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlRemove{ctx: ctx, gid: gid, force: force, reply: reply}
	})
}

func (s *Scheduler) RemoveDownloadResult(ctx context.Context, gid task.GID) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if !gid.IsValid() {
		return fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlRemoveDownloadResult{ctx: ctx, gid: gid, reply: reply}
	})
}

func (s *Scheduler) PurgeDownloadResult(ctx context.Context) (int64, error) {
	if err := s.checkOpen(ctx); err != nil {
		return 0, err
	}
	reply := make(chan int64Result, 1)
	if !s.actor.SendControl(ctrlPurgeDownloadResult{ctx: ctx, reply: reply}) {
		return 0, ErrSchedulerClosed
	}
	select {
	case res := <-reply:
		return res.val, res.err
	case <-s.actor.Done():
		return 0, ErrSchedulerClosed
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (s *Scheduler) ChangePosition(ctx context.Context, gid task.GID, pos int, how PositionHow) (int, error) {
	if err := s.checkOpen(ctx); err != nil {
		return 0, err
	}
	if !gid.IsValid() {
		return 0, fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	if !how.IsValid() {
		return 0, fmt.Errorf("%w: invalid position mode %v", ErrInvalidOption, how)
	}
	reply := make(chan intResult, 1)
	if !s.actor.SendControl(ctrlChangePosition{ctx: ctx, gid: gid, pos: pos, how: how, reply: reply}) {
		return 0, ErrSchedulerClosed
	}
	select {
	case res := <-reply:
		return res.val, res.err
	case <-s.actor.Done():
		return 0, ErrSchedulerClosed
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (s *Scheduler) ChangeOption(ctx context.Context, gid task.GID, layer option.TaskOptionLayer) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if !gid.IsValid() {
		return fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlChangeOption{ctx: ctx, gid: gid, layer: layer.Clone(), reply: reply}
	})
}

func (s *Scheduler) SetFilePriorities(ctx context.Context, gid task.GID, priorities map[int]int) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if !gid.IsValid() {
		return fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlSetFilePriorities{ctx: ctx, gid: gid, priorities: maps.Clone(priorities), reply: reply}
	})
}

func (s *Scheduler) Recheck(ctx context.Context, gid task.GID) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if !gid.IsValid() {
		return fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlRecheck{ctx: ctx, gid: gid, reply: reply}
	})
}

func (s *Scheduler) ChangeGlobalOption(ctx context.Context, layer option.GlobalOptionLayer) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlChangeGlobalOption{ctx: ctx, layer: layer.Clone(), reply: reply}
	})
}

func (s *Scheduler) UpdateURIs(ctx context.Context, gid task.GID, uris []string) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if !gid.IsValid() {
		return fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	copied := make([]string, len(uris))
	copy(copied, uris)
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlUpdateURIs{ctx: ctx, gid: gid, uris: copied, reply: reply}
	})
}

func (s *Scheduler) AddURI(ctx context.Context, req AddURIRequest) (*task.Task, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	reply := make(chan taskResult, 1)
	if err := s.sendAcquire(ctx, reqAddURI{ctx: ctx, req: cloneAddURIRequest(req), reply: reply}); err != nil {
		return nil, err
	}
	select {
	case res := <-reply:
		return res.task, res.err
	case <-s.actor.Done():
		return nil, ErrSchedulerClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Scheduler) GetTask(ctx context.Context, gid task.GID) (*task.Task, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	reply := make(chan taskResult, 1)
	if err := s.sendAcquire(ctx, reqGetTask{ctx: ctx, gid: gid, reply: reply}); err != nil {
		return nil, err
	}
	select {
	case res := <-reply:
		return res.task, res.err
	case <-s.actor.Done():
		return nil, ErrSchedulerClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Scheduler) TellActive(ctx context.Context) ([]*task.Task, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	reply := make(chan taskListResult, 1)
	if err := s.sendAcquire(ctx, reqTellActive{ctx: ctx, reply: reply}); err != nil {
		return nil, err
	}
	select {
	case res := <-reply:
		return res.tasks, res.err
	case <-s.actor.Done():
		return nil, ErrSchedulerClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Scheduler) TellWaiting(ctx context.Context, offset, num int) ([]*task.Task, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	reply := make(chan taskListResult, 1)
	if err := s.sendAcquire(ctx, reqTellWaiting{ctx: ctx, offset: offset, num: num, reply: reply}); err != nil {
		return nil, err
	}
	select {
	case res := <-reply:
		return res.tasks, res.err
	case <-s.actor.Done():
		return nil, ErrSchedulerClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Scheduler) TellStopped(ctx context.Context, offset, num int) ([]*task.Task, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	reply := make(chan taskListResult, 1)
	if err := s.sendAcquire(ctx, reqTellStopped{ctx: ctx, offset: offset, num: num, reply: reply}); err != nil {
		return nil, err
	}
	select {
	case res := <-reply:
		return res.tasks, res.err
	case <-s.actor.Done():
		return nil, ErrSchedulerClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Scheduler) GlobalStat(ctx context.Context) (events.GlobalStat, error) {
	if err := s.checkOpen(ctx); err != nil {
		return events.GlobalStat{}, err
	}
	reply := make(chan globalStatResult, 1)
	if err := s.sendAcquire(ctx, reqGlobalStat{ctx: ctx, reply: reply}); err != nil {
		return events.GlobalStat{}, err
	}
	select {
	case res := <-reply:
		return res.stat, res.err
	case <-s.actor.Done():
		return events.GlobalStat{}, ErrSchedulerClosed
	case <-ctx.Done():
		return events.GlobalStat{}, ctx.Err()
	}
}

func (s *Scheduler) GetGlobalOptions(ctx context.Context) (option.EffectiveGlobalOptions, option.GlobalOptionLayer, error) {
	if err := s.checkOpen(ctx); err != nil {
		return option.EffectiveGlobalOptions{}, option.GlobalOptionLayer{}, err
	}
	reply := make(chan globalOptsResult, 1)
	if err := s.sendAcquire(ctx, reqGetGlobalOptions{ctx: ctx, reply: reply}); err != nil {
		return option.EffectiveGlobalOptions{}, option.GlobalOptionLayer{}, err
	}
	select {
	case res := <-reply:
		return res.eff, res.dyn, res.err
	case <-s.actor.Done():
		return option.EffectiveGlobalOptions{}, option.GlobalOptionLayer{}, ErrSchedulerClosed
	case <-ctx.Done():
		return option.EffectiveGlobalOptions{}, option.GlobalOptionLayer{}, ctx.Err()
	}
}

func (s *Scheduler) GetEffectiveGlobalOptions(ctx context.Context) (GlobalOptionsSnapshot, error) {
	if err := s.checkOpen(ctx); err != nil {
		return GlobalOptionsSnapshot{}, err
	}
	reply := make(chan globalOptsSnapshotResult, 1)
	if err := s.sendAcquire(ctx, reqGetEffectiveGlobalOptions{ctx: ctx, reply: reply}); err != nil {
		return GlobalOptionsSnapshot{}, err
	}
	select {
	case res := <-reply:
		return res.snap, res.err
	case <-s.actor.Done():
		return GlobalOptionsSnapshot{}, ErrSchedulerClosed
	case <-ctx.Done():
		return GlobalOptionsSnapshot{}, ctx.Err()
	}
}

func (s *Scheduler) GetEffectiveOptions(ctx context.Context, gid task.GID) (option.EffectiveTaskOptions, error) {
	if err := s.checkOpen(ctx); err != nil {
		return option.EffectiveTaskOptions{}, err
	}
	if !gid.IsValid() {
		return option.EffectiveTaskOptions{}, fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	reply := make(chan effectiveOptsResult, 1)
	if err := s.sendAcquire(ctx, reqGetEffectiveOptions{ctx: ctx, gid: gid, reply: reply}); err != nil {
		return option.EffectiveTaskOptions{}, err
	}
	select {
	case res := <-reply:
		return res.opts, res.err
	case <-s.actor.Done():
		return option.EffectiveTaskOptions{}, ErrSchedulerClosed
	case <-ctx.Done():
		return option.EffectiveTaskOptions{}, ctx.Err()
	}
}

func (s *Scheduler) GetPeers(ctx context.Context, gid task.GID) ([]ports.PeerInfo, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	reply := make(chan peersResult, 1)
	if err := s.sendAcquire(ctx, reqGetPeers{ctx: ctx, gid: gid, reply: reply}); err != nil {
		return nil, err
	}
	select {
	case res := <-reply:
		return res.peers, res.err
	case <-s.actor.Done():
		return nil, ErrSchedulerClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Scheduler) checkOpen(ctx context.Context) error {
	if !s.IsValid() || s.closing.Load() {
		return ErrSchedulerClosed
	}
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidConfig)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func (s *Scheduler) sendControlErr(ctx context.Context, build func(chan error) schedCtrl) error {
	reply := make(chan error, 1)
	if !s.actor.SendControl(build(reply)) {
		return ErrSchedulerClosed
	}
	select {
	case err := <-reply:
		return err
	case <-s.actor.Done():
		return ErrSchedulerClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Scheduler) sendAcquire(ctx context.Context, req schedReq) error {
	err := s.actor.SendAcquire(ctx, req)
	if errors.Is(err, actor.ErrActorStopped) || errors.Is(err, actor.ErrActorNotInitialized) {
		return ErrSchedulerClosed
	}
	return err
}

func cloneAddURIRequest(req AddURIRequest) AddURIRequest {
	out := req
	if req.URIs != nil {
		out.URIs = make([]string, len(req.URIs))
		copy(out.URIs, req.URIs)
	}
	if req.MetaBlob != nil {
		out.MetaBlob = make([]byte, len(req.MetaBlob))
		copy(out.MetaBlob, req.MetaBlob)
	}
	out.Options = req.Options.Clone()
	out.Tags = slices.Clone(req.Tags)
	return out
}
