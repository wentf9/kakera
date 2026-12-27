package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type (
	liveStopSessionResult struct {
		sess ports.LiveStoppableSession
		err  error
	}
	ctrlFinishRecording struct {
		ctx   context.Context
		gid   task.GID
		reply chan liveStopSessionResult
	}
	reqPrecheckAddURIs struct {
		ctx   context.Context
		reqs  []AddURIRequest
		reply chan error
	}
)

func (ctrlFinishRecording) isSchedCtrl() {}
func (reqPrecheckAddURIs) isSchedReq()   {}

// FinishRecording 通知正在录制的直播会话优雅收尾并交付已录数据。
// 仅在 Actor 循环内校验状态并提取会话句柄，实际调用在 Actor 循环外执行以免阻塞调度器。
func (s *Scheduler) FinishRecording(ctx context.Context, gid task.GID) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	if !gid.IsValid() {
		return fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	res, err := sendCtrlVal(ctx, s, func(reply chan liveStopSessionResult) schedCtrl {
		return ctrlFinishRecording{ctx: ctx, gid: gid, reply: reply}
	})
	if err := firstErr(err, res.err); err != nil {
		return err
	}
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	return s.invokeSessionFinishRecording(ctx, res.sess)
}

func (s *Scheduler) invokeSessionFinishRecording(ctx context.Context, sess ports.LiveStoppableSession) error {
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	bridgeDone := make(chan struct{})
	stopBridge := context.AfterFunc(s.timerCtx, func() {
		defer close(bridgeDone)
		cancel()
	})
	defer func() {
		if !stopBridge() {
			<-bridgeDone
		}
	}()

	if err := sess.FinishRecording(callCtx); err != nil {
		if s.closing.Load() && ctx.Err() == nil && errors.Is(err, context.Canceled) {
			return ErrSchedulerClosed
		}
		return err
	}
	return nil
}

func (s *Scheduler) handleResolveFinishRecording(ctx context.Context, gid task.GID) liveStopSessionResult {
	if s.shuttingDown {
		return liveStopSessionResult{err: ErrSchedulerClosed}
	}
	var (
		t     *task.Task
		entry *taskEntry
	)
	if id, ok := s.byGID[gid]; ok {
		if e, exists := s.tasks[id]; exists {
			entry = e
			t = &e.task
		}
	}
	if t == nil {
		loaded, err := s.cfg.repo.GetTaskByGID(ctx, gid)
		if err != nil {
			return liveStopSessionResult{err: mapRepoErr(err)}
		}
		t = loaded
	}
	if entry == nil || entry.session == nil {
		return liveStopSessionResult{
			err: fmt.Errorf("%w: task %s has no active live session", ErrIllegalState, gid),
		}
	}
	switch entry.task.State {
	case task.StateResolving, task.StateActive:
	case task.StatePending, task.StateVerifying, task.StateFinalizing, task.StateSeeding,
		task.StatePaused, task.StateCompleted, task.StateError, task.StateRemoved:
		return liveStopSessionResult{
			err: fmt.Errorf("%w: cannot finish recording task %s in state %s", ErrIllegalState, gid, entry.task.State),
		}
	default:
		return liveStopSessionResult{
			err: fmt.Errorf("%w: cannot finish recording task %s in state %s", ErrIllegalState, gid, entry.task.State),
		}
	}
	liveSess, ok := entry.session.(ports.LiveStoppableSession)
	if !ok {
		return liveStopSessionResult{
			err: fmt.Errorf("%w: task %s (%s) session does not support finish recording", ErrUnsupportedProtocol, gid, t.Protocol),
		}
	}
	return liveStopSessionResult{sess: liveSess}
}

// PrecheckAddURIs 在批量提交（如 Metalink 拆单入队）前对全部子请求执行只读全量预校验，
// 降低部分子任务已创建后才失败的风险。
func (s *Scheduler) PrecheckAddURIs(ctx context.Context, reqs []AddURIRequest) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	cloned := make([]AddURIRequest, len(reqs))
	for i, req := range reqs {
		cloned[i] = cloneAddURIRequest(req)
	}
	resErr, err := sendReqVal(ctx, s, func(reply chan error) schedReq {
		return reqPrecheckAddURIs{ctx: ctx, reqs: cloned, reply: reply}
	})
	return firstErr(err, resErr)
}

type batchPathTracker struct {
	flavor                pathalg.LocalPathFlavor
	filesByDir, dirsByDir map[string]map[string]struct{}
}

func (b *batchPathTracker) record(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) error {
	dirKey := normalizeDirKey(dir, b.flavor)
	files := ensureStringSet(b.filesByDir, dirKey)
	fk := normalizePathKey(dest.SlashPath(), b.flavor)
	if _, dup := files[fk]; dup {
		return fmt.Errorf("%w: %s", ErrFileConflict, dest.SlashPath())
	}
	files[fk] = struct{}{}
	if segs := dest.DirSegments(); len(segs) > 0 {
		dirs := ensureStringSet(b.dirsByDir, dirKey)
		for i := range segs {
			dirs[normalizePathKey(strings.Join(segs[:i+1], "/"), b.flavor)] = struct{}{}
		}
	}
	return nil
}

func (b *batchPathTracker) checkDirConflicts() error {
	for dirKey, files := range b.filesByDir {
		for fk := range files {
			if _, clash := b.dirsByDir[dirKey][fk]; clash {
				return fmt.Errorf("%w: path %s conflicts with directory", ErrFileConflict, fk)
			}
		}
	}
	return nil
}

func ensureStringSet(m map[string]map[string]struct{}, key string) map[string]struct{} {
	if s := m[key]; s != nil {
		return s
	}
	s := make(map[string]struct{})
	m[key] = s
	return s
}

func (s *Scheduler) handlePrecheckAddURIs(ctx context.Context, reqs []AddURIRequest) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	seenBatchURIs := make(map[string]struct{})
	tracker := &batchPathTracker{s.cfg.flavor, make(map[string]map[string]struct{}), make(map[string]map[string]struct{})}
	for i, req := range reqs {
		if err := s.precheckSingleAddURI(ctx, req, seenBatchURIs, tracker); err != nil {
			return fmt.Errorf("batch item %d: %w", i+1, err)
		}
	}
	return tracker.checkDirConflicts()
}

func (s *Scheduler) precheckSingleAddURI(ctx context.Context, req AddURIRequest, seenBatchURIs map[string]struct{}, tracker *batchPathTracker) error {
	if _, err := s.validateURIsAndSelectProtocol(req.URIs); err != nil {
		return err
	}
	if err := req.Options.ValidateTaskScope(); err != nil {
		return mapOptionErr(err)
	}
	if _, err := s.validateAndNormalizeTaskTaxonomy(req.Category, req.Tags); err != nil {
		return err
	}
	if ih, ok := req.InfoHash.Get(); ok && !ih.IsValid() {
		return fmt.Errorf("%w: invalid info hash", ErrInvalidOption)
	}
	eff, err := s.resolveOptionsForTaskLayers(req.Options, req.Category, req.URIs)
	if err != nil {
		return err
	}
	targetDir, tempDir, err := s.resolveTaskDirs(eff)
	if err != nil {
		return err
	}
	if outRaw, ok := eff.Out.Get(); ok {
		outDest, err := pathalg.ParseLocalRootedDestFor(outRaw, s.cfg.flavor)
		if err != nil {
			return mapPathErr(err)
		}
		partDest, err := outDest.WithSuffix(s.cfg.partSuffix)
		if err != nil {
			return mapPathErr(err)
		}
		if err := tracker.record(targetDir, outDest); err != nil {
			return err
		}
		if err := tracker.record(tempDir.OrElse(targetDir), partDest); err != nil {
			return err
		}
	}
	if s.cfg.duplicatePolicy == DuplicateReject {
		for _, u := range req.URIs {
			if _, dup := seenBatchURIs[u]; dup {
				return fmt.Errorf("%w: duplicate mirror URI within metalink batch", ErrDuplicateTask)
			}
			seenBatchURIs[u] = struct{}{}
		}
		if _, err := s.checkDuplicates(ctx, req.URIs, req.InfoHash); err != nil {
			return err
		}
	}
	return nil
}
