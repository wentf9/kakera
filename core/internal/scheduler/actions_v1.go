package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
)

func (s *Scheduler) AddTorrent(ctx context.Context, req AddTorrentRequest) (*task.Task, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	reply := make(chan taskResult, 1)
	if err := s.sendAcquire(ctx, reqAddTorrent{ctx: ctx, req: cloneAddTorrentRequest(req), reply: reply}); err != nil {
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

func (s *Scheduler) PauseAll(ctx context.Context, force bool) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlPauseAll{ctx: ctx, force: force, reply: reply}
	})
}

func (s *Scheduler) ResumeAll(ctx context.Context) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlResumeAll{ctx: ctx, reply: reply}
	})
}

func (s *Scheduler) GetServers(ctx context.Context, id task.TaskID) ([]ports.ServerInfo, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	if !id.IsValid() {
		return nil, fmt.Errorf("%w: invalid task id", ErrNotFound)
	}
	reply := make(chan serversResult, 1)
	if err := s.sendAcquire(ctx, reqGetServers{ctx: ctx, id: id, reply: reply}); err != nil {
		return nil, err
	}
	select {
	case res := <-reply:
		return res.servers, res.err
	case <-s.actor.Done():
		return nil, ErrSchedulerClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Scheduler) handleAddTorrent(ctx context.Context, req AddTorrentRequest) (*task.Task, error) {
	if s.shuttingDown {
		return nil, ErrSchedulerClosed
	}
	meta, err := task.ParseTorrentMeta(req.MetaBlob)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidOption, err)
	}
	for i, u := range req.URIs {
		if err := validateHTTPWebSeedURI(u); err != nil {
			return nil, fmt.Errorf("%w: webseed uris[%d]: %w", ErrInvalidURI, i, err)
		}
	}
	if err := req.Options.Validate(); err != nil {
		return nil, mapOptionErr(err)
	}
	normTags, err := s.validateAndNormalizeTaskTaxonomy(req.Category, req.Tags)
	if err != nil {
		return nil, err
	}
	req.Tags = normTags
	if s.findEngineByProtocol(task.ProtocolBitTorrent) == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedProtocol, task.ProtocolBitTorrent)
	}

	eff, err := s.resolveOptionsForTaskLayers(req.Options, req.Category, req.URIs)
	if err != nil {
		return nil, err
	}
	targetDir, tempDir, err := s.resolveTaskDirs(eff)
	if err != nil {
		return nil, err
	}
	if outRaw, ok := eff.Out.Get(); ok {
		if err := s.validateOutputPath(outRaw); err != nil {
			return nil, err
		}
	}

	ihOpt := algebraic.Some(meta.InfoHash)
	dupTask, err := s.checkDuplicates(ctx, nil, ihOpt)
	if err != nil {
		return nil, err
	}
	if dupTask != nil {
		return dupTask, nil
	}

	return s.createAndScheduleTorrentTask(ctx, req, meta, eff, targetDir, tempDir)
}

func initialTaskState(paused bool) (task.TaskStateKind, fsm.TaskState) {
	if paused {
		return task.StatePaused, fsm.NewPausedState()
	}
	return task.StatePending, fsm.NewPendingState()
}

func (s *Scheduler) createAndScheduleTorrentTask(
	ctx context.Context,
	req AddTorrentRequest,
	meta task.TorrentMeta,
	eff option.EffectiveTaskOptions,
	targetDir pathalg.LocalDir,
	tempDir algebraic.Option[pathalg.LocalDir],
) (*task.Task, error) {
	files, err := task.BuildTorrentTaskFiles(meta, eff.SelectFile, eff.Out, s.cfg.partSuffix, s.cfg.flavor)
	if err != nil {
		if errors.Is(err, option.ErrInvalidFileSelection) || errors.Is(err, task.ErrInvalidTorrent) {
			return nil, mapOptionErr(err)
		}
		return nil, mapPathErr(err)
	}

	now := s.cfg.clock.Now()
	id, err := s.idGen.Next(now, s.cfg.entropy)
	if err != nil {
		return nil, fmt.Errorf("scheduler: generate task id: %w", err)
	}

	qOrder := s.nextQueueOrder
	s.nextQueueOrder++
	initKind, initFSM := initialTaskState(req.Paused)
	numPieces := computeNumPieces(meta.TotalLength, meta.PieceLength)
	var bitfield []byte
	if numPieces > 0 {
		bitfield = make([]byte, (numPieces+7)/8)
	}

	newTask := task.Task{
		ID:              id,
		Protocol:        task.ProtocolBitTorrent,
		State:           initKind,
		FinalizingPhase: task.FinalizingPhaseNone,
		QueueOrder:      qOrder,
		Name:            meta.Name,
		URIs:            slices.Clone(req.URIs),
		InfoHash:        algebraic.Some(meta.InfoHash),
		MetaBlob:        slices.Clone(req.MetaBlob),
		TempDir:         tempDir,
		TargetDir:       targetDir,
		Options:         req.Options.Clone(),
		Category:        req.Category,
		Tags:            slices.Clone(req.Tags),
		Files:           files,
		Progress: task.TaskProgress{
			TotalLength: meta.TotalLength,
			Bitfield:    bitfield,
			PieceLength: meta.PieceLength,
			NumPieces:   numPieces,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err := s.cfg.repo.CreateTask(ctx, &newTask); err != nil {
		return nil, mapRepoErr(err)
	}

	entry := &taskEntry{
		task:     newTask,
		fsmState: initFSM,
	}
	s.tasks[id] = entry

	if pos, hasPos := req.Position.Get(); hasPos {
		_, _ = s.handleMovePosition(ctx, id, pos, QueueStart)
	}

	if ev, evErr := events.NewTaskAdded(s.nextMeta(), id, task.ProtocolBitTorrent); evErr == nil {
		s.publishEvent(ev)
	}

	if !req.Paused {
		s.tryScheduleNext()
	}

	cp := entry.task.Clone()
	return &cp, nil
}

func (s *Scheduler) handlePauseAll(c ctrlPauseAll) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	s.clearAllPendingFileMoveAutoResume()
	s.suppressSchedule = true
	defer func() { s.suppressSchedule = false }()

	var pending []*taskEntry
	var active []*taskEntry
	for _, e := range s.tasks {
		switch e.task.State {
		case task.StatePending:
			pending = append(pending, e)
		case task.StateResolving, task.StateActive, task.StateVerifying, task.StateSeeding:
			active = append(active, e)
		case task.StateFinalizing:
			if s.canDeferFinalizingControl(e) {
				e.deferredControls = append(e.deferredControls, deferredControl{
					kind:  deferredPauseBestEffort,
					force: c.force,
				})
			}
		case task.StatePaused, task.StateCompleted, task.StateError, task.StateRemoved:
		}
	}
	sortByTaskID := func(a, b *taskEntry) int { return cmp.Compare(a.task.ID, b.task.ID) }
	slices.SortFunc(pending, sortByTaskID)
	slices.SortFunc(active, sortByTaskID)

	var errs []error
	hasRemainingPending := false
	for _, e := range pending {
		if err := s.applyTransition(e, &fsm.InputPause{Force: c.force}); err != nil {
			errs = append(errs, err)
			if e.task.State == task.StatePending {
				hasRemainingPending = true
			}
		}
	}
	for _, e := range active {
		if err := s.applyTransition(e, &fsm.InputPause{Force: c.force}); err != nil {
			errs = append(errs, err)
		}
	}
	s.suppressSchedule = false
	if hasRemainingPending && !s.bootstrapMode && !s.shuttingDown {
		s.tryScheduleNext()
	}
	return errors.Join(errs...)
}

func (s *Scheduler) handleResumeAll() error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	var paused []*taskEntry
	for _, e := range s.tasks {
		if e.task.State == task.StatePaused && !s.hasPendingFileMove(e.task.ID) {
			paused = append(paused, e)
		}
	}
	if len(paused) == 0 {
		return nil
	}
	slices.SortFunc(paused, compareEntryQueueAsc)

	s.suppressSchedule = true
	var errs []error
	for _, e := range paused {
		if err := s.applyTransition(e, &fsm.InputUnpause{}); err != nil {
			errs = append(errs, err)
		}
	}
	s.suppressSchedule = false

	if !s.bootstrapMode && !s.shuttingDown {
		s.tryScheduleNext()
	}
	return errors.Join(errs...)
}

func (s *Scheduler) handleGetServers(ctx context.Context, id task.TaskID) ([]ports.ServerInfo, error) {
	var (
		t     *task.Task
		entry *taskEntry
	)
	if e, exists := s.tasks[id]; exists {
		entry = e
		cp := e.task.Clone()
		t = &cp
	}
	if t == nil {
		loaded, err := s.cfg.repo.GetTask(ctx, id)
		if err != nil {
			return nil, mapRepoErr(err)
		}
		t = loaded
	}

	return resolveTaskServers(entry, t), nil
}

func computeNumPieces(totalLen, pieceLen int64) int {
	if totalLen <= 0 || pieceLen <= 0 {
		return 0
	}
	n := (totalLen-1)/pieceLen + 1
	if n > math.MaxInt {
		return 0
	}
	return int(n)
}

func (s *Scheduler) findEngineByProtocol(proto task.Protocol) ports.ProtocolEngine {
	for _, eng := range s.cfg.engines {
		if isEngineEnabled(eng) && eng.Protocol() == proto {
			return eng
		}
	}
	return nil
}

func validateHTTPWebSeedURI(raw string) error {
	if err := task.ValidateRawURI(raw); err != nil {
		return err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Host == "" {
		return errors.New("webseed URI must use http or https with non-empty host")
	}
	return nil
}

func cloneAddTorrentRequest(req AddTorrentRequest) AddTorrentRequest {
	return AddTorrentRequest{
		MetaBlob: slices.Clone(req.MetaBlob),
		URIs:     slices.Clone(req.URIs),
		Options:  req.Options.Clone(),
		Category: req.Category,
		Tags:     slices.Clone(req.Tags),
		Position: req.Position,
		Paused:   req.Paused,
	}
}

func resolveTaskServers(entry *taskEntry, t *task.Task) []ports.ServerInfo {
	if entry != nil && entry.session != nil {
		if sp, ok := entry.session.(ports.ServerStatsProvider); ok {
			if live := sp.Servers(); len(live) > 0 {
				return slices.Clone(live)
			}
		}
	}
	if len(t.URIs) == 0 {
		return []ports.ServerInfo{}
	}
	out := make([]ports.ServerInfo, len(t.URIs))
	for i, u := range t.URIs {
		out[i] = ports.ServerInfo{
			URI:           u,
			CurrentURI:    u,
			DownloadSpeed: 0,
		}
	}
	return out
}
