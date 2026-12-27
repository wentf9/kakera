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
	"github.com/wentf9/kakera/core/domain/redact"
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

func (s *Scheduler) UnpauseAll(ctx context.Context) error {
	if err := s.checkOpen(ctx); err != nil {
		return err
	}
	return s.sendControlErr(ctx, func(reply chan error) schedCtrl {
		return ctrlUnpauseAll{ctx: ctx, reply: reply}
	})
}

func (s *Scheduler) ChangeURI(
	ctx context.Context,
	gid task.GID,
	fileIndex int,
	delURIs, addURIs []string,
	position algebraic.Option[int],
) (int, int, error) {
	if err := s.checkOpen(ctx); err != nil {
		return 0, 0, err
	}
	if !gid.IsValid() {
		return 0, 0, fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	if fileIndex < 1 {
		return 0, 0, fmt.Errorf("%w: fileIndex must be >= 1, got %d", ErrInvalidOption, fileIndex)
	}
	reply := make(chan changeURIResult, 1)
	if !s.actor.SendControl(ctrlChangeURI{
		ctx:       ctx,
		gid:       gid,
		fileIndex: fileIndex,
		delURIs:   slices.Clone(delURIs),
		addURIs:   slices.Clone(addURIs),
		position:  position,
		reply:     reply,
	}) {
		return 0, 0, ErrSchedulerClosed
	}
	select {
	case res := <-reply:
		return res.deleted, res.added, res.err
	case <-s.actor.Done():
		return 0, 0, ErrSchedulerClosed
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	}
}

func (s *Scheduler) GetServers(ctx context.Context, gid task.GID) ([]FileServers, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	reply := make(chan serversResult, 1)
	if err := s.sendAcquire(ctx, reqGetServers{ctx: ctx, gid: gid, reply: reply}); err != nil {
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
	if err := req.Options.ValidateTaskScope(); err != nil {
		return nil, mapOptionErr(err)
	}
	normTags, err := s.validateAndNormalizeTaskTaxonomy(req.Category, req.Tags)
	if err != nil {
		return nil, err
	}
	req.Tags = normTags
	if s.findEngineByProtocol(task.ProtocolBitTorrent) == nil && !s.useOfflineProtocolFallback() {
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
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		return nil, fmt.Errorf("scheduler: derive gid: %w", err)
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
		GID:             gid,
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
	s.byGID[gid] = id

	if pos, hasPos := req.Position.Get(); hasPos {
		_, _ = s.handleChangePosition(ctx, gid, pos, PositionSet)
	}

	if ev, evErr := events.NewTaskAdded(s.nextMeta(), gid, task.ProtocolBitTorrent); evErr == nil {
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

func (s *Scheduler) handleUnpauseAll() error {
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

func (s *Scheduler) handleChangeURI(
	ctx context.Context,
	gid task.GID,
	fileIndex int,
	delURIs, addURIs []string,
	position algebraic.Option[int],
) (int, int, error) {
	if s.shuttingDown {
		return 0, 0, ErrSchedulerClosed
	}
	entry, err := s.lookupOrLoadEntry(ctx, gid)
	if err != nil {
		return 0, 0, err
	}
	if _, deleting := s.pendingFileDeletes[entry.task.ID]; deleting {
		return 0, 0, fmt.Errorf("%w: task %s is pending file deletion", ErrIllegalState, entry.task.GID)
	}
	if err := s.rejectIfPendingFileMove(entry.task.ID, entry.task.GID); err != nil {
		return 0, 0, err
	}
	if err := validateChangeURITarget(entry, fileIndex); err != nil {
		return 0, 0, err
	}
	if pos, ok := position.Get(); ok && pos < 0 {
		return 0, 0, fmt.Errorf("%w: negative position %d", ErrInvalidOption, pos)
	}
	eng := s.findEngineForTask(&entry.task)
	if eng == nil && !s.useOfflineProtocolFallback() {
		return 0, 0, fmt.Errorf("%w: protocol %s", ErrUnsupportedProtocol, entry.task.Protocol)
	}
	if err := validateChangeURIInputs(entry.task.Protocol, eng, delURIs, addURIs); err != nil {
		return 0, 0, err
	}

	nextURIs, deleted, added := applyURIMutation(entry.task.URIs, delURIs, addURIs, position)
	if len(nextURIs) == 0 && !canTaskHaveEmptyURIs(&entry.task) {
		return 0, 0, fmt.Errorf("%w: task must retain at least one URI", ErrInvalidURI)
	}
	if deleted == 0 && added == 0 {
		return 0, 0, nil
	}

	eff, err := s.resolveOptionsForTaskLayers(entry.task.Options, entry.task.Category, nextURIs)
	if err != nil {
		return 0, 0, err
	}
	candidate := entry.task.Clone()
	candidate.URIs = nextURIs
	candidate.UpdatedAt = s.cfg.clock.Now()
	if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
		return 0, 0, mapRepoErr(err)
	}
	entry.task = candidate

	if entry.session != nil {
		_ = entry.session.UpdateOptions(ports.SessionUpdate{
			Options: eff,
			URIs:    algebraic.Some(slices.Clone(nextURIs)),
		})
	} else if entry.activeSessionGen != 0 {
		entry.pendingOptsUpdate = true
		entry.pendingURIUpdate = true
	}
	return deleted, added, nil
}

func (s *Scheduler) handleGetServers(ctx context.Context, gid task.GID) ([]FileServers, error) {
	var (
		t     *task.Task
		entry *taskEntry
	)
	if id, ok := s.byGID[gid]; ok {
		if e, exists := s.tasks[id]; exists {
			entry = e
			cp := e.task.Clone()
			t = &cp
		}
	}
	if t == nil {
		loaded, err := s.cfg.repo.GetTaskByGID(ctx, gid)
		if err != nil {
			return nil, mapRepoErr(err)
		}
		t = loaded
	}

	servers := resolveTaskServers(entry, t)
	return buildFileServers(t.Files, servers), nil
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
	if err := validateRawURI(raw); err != nil {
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

func validateChangeURITarget(entry *taskEntry, fileIndex int) error {
	if entry.task.State == task.StateFinalizing {
		return fmt.Errorf("%w: cannot change URIs while finalizing", ErrNotInterruptible)
	}
	if entry.task.State == task.StateCompleted || entry.task.State == task.StateRemoved {
		return fmt.Errorf("%w: cannot change URIs in state %s", ErrIllegalState, entry.task.State)
	}
	if len(entry.task.Files) > 0 {
		if fileIndex < 1 || fileIndex > len(entry.task.Files) {
			return fmt.Errorf("%w: fileIndex %d out of range [1, %d]", ErrInvalidOption, fileIndex, len(entry.task.Files))
		}
	} else if fileIndex != 1 {
		return fmt.Errorf("%w: fileIndex %d out of range [1, 1]", ErrInvalidOption, fileIndex)
	}
	return nil
}

func validateChangeURIInputs(proto task.Protocol, eng ports.ProtocolEngine, delURIs, addURIs []string) error {
	canHandle := func(u string) bool {
		if eng != nil {
			return eng.CanHandle(u)
		}
		return offlineProtocolCanHandle(proto, u)
	}
	for i, u := range delURIs {
		if err := validateRawURI(u); err != nil {
			return fmt.Errorf("%w: delURIs[%d]: %w", ErrInvalidURI, i, err)
		}
	}
	for i, u := range addURIs {
		if err := validateRawURI(u); err != nil {
			return fmt.Errorf("%w: addURIs[%d]: %w", ErrInvalidURI, i, err)
		}
		if proto == task.ProtocolBitTorrent {
			if validateHTTPWebSeedURI(u) != nil && !canHandle(u) {
				return fmt.Errorf("%w: addURIs[%d] is incompatible with protocol %s", ErrInvalidURI, i, proto)
			}
			continue
		}
		if !canHandle(u) {
			return fmt.Errorf("%w: addURIs[%d] is incompatible with protocol %s", ErrInvalidURI, i, proto)
		}
	}
	return nil
}

func (s *Scheduler) useOfflineProtocolFallback() bool {
	return s.cfg.offlineImport && len(s.cfg.engines) == 0
}

func selectOfflineProtocolForURIs(uris []string) (task.Protocol, error) {
	proto, ok := inferOfflineProtocol(uris[0])
	if !ok {
		return task.ProtocolInvalid, fmt.Errorf("%w: %s", ErrUnsupportedProtocol, redact.URL(uris[0]))
	}
	for i := 1; i < len(uris); i++ {
		if !offlineProtocolCanHandle(proto, uris[i]) {
			return task.ProtocolInvalid, fmt.Errorf("%w: uris[%d] is incompatible with protocol %s", ErrInvalidURI, i, proto)
		}
	}
	return proto, nil
}

func inferOfflineProtocol(uri string) (task.Protocol, bool) {
	switch {
	case isOfflineHLSURI(uri):
		return task.ProtocolHLS, true
	case isOfflineDASHURI(uri):
		return task.ProtocolDASH, true
	case isOfflineHTTPURI(uri):
		return task.ProtocolHTTP, true
	case isOfflineMagnetURI(uri):
		return task.ProtocolBitTorrent, true
	case isOfflineFTPURI(uri):
		return task.ProtocolFTP, true
	case isOfflineSFTPURI(uri):
		return task.ProtocolSFTP, true
	case isOfflineWebDAVURI(uri):
		return task.ProtocolWebDAV, true
	case isOfflineS3URI(uri):
		return task.ProtocolS3, true
	default:
		return task.ProtocolInvalid, false
	}
}

func offlineProtocolCanHandle(proto task.Protocol, uri string) bool {
	switch proto {
	case task.ProtocolHTTP:
		return isOfflineHTTPURI(uri) && !isOfflineHLSURI(uri) && !isOfflineDASHURI(uri)
	case task.ProtocolBitTorrent:
		return isOfflineMagnetURI(uri)
	case task.ProtocolHLS:
		return isOfflineHLSURI(uri)
	case task.ProtocolFTP:
		return isOfflineFTPURI(uri)
	case task.ProtocolSFTP:
		return isOfflineSFTPURI(uri)
	case task.ProtocolWebDAV:
		return isOfflineWebDAVURI(uri)
	case task.ProtocolS3:
		return isOfflineS3URI(uri)
	case task.ProtocolDASH:
		return isOfflineDASHURI(uri)
	default:
		return false
	}
}

func isOfflineHTTPURI(raw string) bool {
	_, ok := splitOfflineAuthorityURI(raw, "http://", "https://")
	return ok
}

func isOfflineHLSURI(raw string) bool {
	if _, ok := splitOfflineAuthorityURI(raw, "hls+http://", "hls+https://"); ok {
		return true
	}
	pathPart, ok := splitOfflineAuthorityURI(raw, "http://", "https://")
	return ok && strings.HasSuffix(strings.ToLower(pathPart), ".m3u8")
}

// isOfflineDASHURI 识别离线导入场景中的 DASH 显式协议前缀与 .mpd 路径。
func isOfflineDASHURI(raw string) bool {
	if _, ok := splitOfflineAuthorityURI(raw, "dash+http://", "dash+https://"); ok {
		return true
	}
	pathPart, ok := splitOfflineAuthorityURI(raw, "http://", "https://")
	return ok && strings.HasSuffix(strings.ToLower(pathPart), ".mpd")
}

func isOfflineFTPURI(raw string) bool {
	_, ok := splitOfflineAuthorityURI(raw, "ftp://", "ftps://")
	return ok
}

func isOfflineSFTPURI(raw string) bool {
	_, ok := splitOfflineAuthorityURI(raw, "sftp://")
	return ok
}

func isOfflineWebDAVURI(raw string) bool {
	_, ok := splitOfflineAuthorityURI(raw, "webdav://", "webdavs://")
	return ok
}

func isOfflineS3URI(raw string) bool {
	_, ok := splitOfflineAuthorityURI(raw, "s3://")
	return ok
}

func splitOfflineAuthorityURI(raw string, schemes ...string) (string, bool) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return "", false
	}
	for i := range len(raw) {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return "", false
		}
	}
	var rest string
	matched := false
	for _, scheme := range schemes {
		if len(raw) > len(scheme) && strings.EqualFold(raw[:len(scheme)], scheme) {
			rest = raw[len(scheme):]
			matched = true
			break
		}
	}
	if !matched {
		return "", false
	}
	authority, pathPart := splitAuthorityAndPath(rest)
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	if authority == "" {
		return "", false
	}
	if authority[0] == '[' {
		return pathPart, strings.IndexByte(authority, ']') > 1
	}
	host, _, _ := strings.Cut(authority, ":")
	return pathPart, host != ""
}

func splitAuthorityAndPath(rest string) (authority, pathPart string) {
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		return rest, ""
	}
	authority = rest[:end]
	if rest[end] == '/' {
		tail := rest[end:]
		if q := strings.IndexAny(tail, "?#"); q >= 0 {
			pathPart = tail[:q]
		} else {
			pathPart = tail
		}
	}
	return authority, pathPart
}

func isOfflineMagnetURI(raw string) bool {
	const prefix = "magnet:"
	if len(raw) <= len(prefix) || strings.ContainsAny(raw, "\x00\r\n") {
		return false
	}
	return strings.EqualFold(raw[:len(prefix)], prefix)
}

func applyURIMutation(
	existing []string,
	delURIs, addURIs []string,
	position algebraic.Option[int],
) (next []string, deleted, added int) {
	remaining := slices.Clone(existing)
	for _, target := range delURIs {
		if idx := slices.Index(remaining, target); idx >= 0 {
			remaining = slices.Delete(remaining, idx, idx+1)
			deleted++
		}
	}
	if len(addURIs) == 0 {
		return remaining, deleted, 0
	}
	insertAt := len(remaining)
	if pos, ok := position.Get(); ok && pos < insertAt {
		insertAt = pos
	}
	next = make([]string, 0, len(remaining)+len(addURIs))
	next = append(next, remaining[:insertAt]...)
	next = append(next, addURIs...)
	next = append(next, remaining[insertAt:]...)
	return next, deleted, len(addURIs)
}

func canTaskHaveEmptyURIs(t *task.Task) bool {
	return t.Protocol == task.ProtocolBitTorrent && (t.InfoHash.IsSome() || len(t.MetaBlob) > 0)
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

func buildFileServers(files []task.TaskFile, servers []ports.ServerInfo) []FileServers {
	if len(files) > 0 {
		out := make([]FileServers, 0, len(files))
		for _, f := range files {
			if !f.Selected {
				continue
			}
			out = append(out, FileServers{
				Index:   f.Index,
				Servers: slices.Clone(servers),
			})
		}
		return out
	}
	if len(servers) == 0 {
		return []FileServers{}
	}
	return []FileServers{{
		Index:   1,
		Servers: slices.Clone(servers),
	}}
}
