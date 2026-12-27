package aria2rpc

import (
	"cmp"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/internal/entry/compat"
)

type fakeBackend struct {
	mu                 sync.Mutex
	nextID             int64
	clock              time.Time
	defaultDir         pathalg.LocalDir
	protocols          []task.Protocol
	tasks              map[task.TaskID]*task.Task
	peers              map[task.TaskID][]engine.PeerInfo
	servers            map[task.TaskID][]engine.ServerInfo
	trackers           map[task.TaskID][]engine.TrackerInfo
	waitingOrder       []task.TaskID
	stoppedTotal       int
	globalOpts         option.GlobalOptions
	forceErr           error
	lastPatchOpts      option.TaskOptionsPatch
	lastTorrentReq     engine.AddTorrentRequest
	lastMetalinkReq    engine.AddMetalinkRequest
	pauseAllCalls      int
	forcePauseAllCalls int
	unpauseAllCalls    int
	trackersCalls      int
	updateURICalls     int
	bus                *events.SystemBus
}

var _ rpcBackend = (*fakeBackend)(nil)

func newFakeBackend(t *testing.T) *fakeBackend {
	t.Helper()
	dir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	return &fakeBackend{
		nextID:     1,
		clock:      time.Unix(1700000000, 0).UTC(),
		defaultDir: dir,
		protocols:  []task.Protocol{task.ProtocolHTTP, task.ProtocolBitTorrent},
		tasks:      make(map[task.TaskID]*task.Task),
		peers:      make(map[task.TaskID][]engine.PeerInfo),
		servers:    make(map[task.TaskID][]engine.ServerInfo),
		trackers:   make(map[task.TaskID][]engine.TrackerInfo),
		globalOpts: option.DefaultGlobalOptions(),
	}
}

func (f *fakeBackend) tickLocked() time.Time {
	f.clock = f.clock.Add(time.Second)
	return f.clock
}

func (f *fakeBackend) syncWaitingQueueOrderLocked() {
	for i, id := range f.waitingOrder {
		if tk, ok := f.tasks[id]; ok {
			tk.QueueOrder = int64(i + 1)
		}
	}
}

func (f *fakeBackend) EnabledProtocols() []task.Protocol {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.protocols)
}

func (f *fakeBackend) seedTask(t *testing.T, tk task.Task) task.TaskID {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !tk.ID.IsValid() {
		tk.ID = task.TaskID(f.nextID)
		f.nextID++
	}
	if !tk.TargetDir.IsValid() {
		tk.TargetDir = f.defaultDir
	}
	if !tk.Protocol.IsValid() {
		tk.Protocol = task.ProtocolHTTP
	}
	if !tk.State.IsValid() {
		tk.State = task.StatePending
	}
	if tk.UpdatedAt.IsZero() {
		tk.UpdatedAt = f.tickLocked()
	}
	if tk.State.IsTerminal() && tk.CompletedAt.IsNone() {
		tk.CompletedAt = algebraic.Some(tk.UpdatedAt)
	}
	cp := tk.Clone()
	f.tasks[cp.ID] = &cp
	switch cp.State {
	case task.StatePending, task.StatePaused:
		f.waitingOrder = append(f.waitingOrder, cp.ID)
		f.syncWaitingQueueOrderLocked()
	case task.StateCompleted, task.StateError, task.StateRemoved:
		f.stoppedTotal++
	}
	return cp.ID
}

func (f *fakeBackend) AddURI(_ context.Context, req engine.AddURIRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	if len(req.URIs) == 0 {
		return nil, fmt.Errorf("%w: uris required", engine.ErrInvalidURI)
	}
	if err := req.Options.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	id := task.TaskID(f.nextID)
	f.nextID++
	targetDir := f.defaultDir
	if dirRaw, ok := req.Options.Dir.Get(); ok {
		parsed, err := pathalg.ParseLocalDirFor(dirRaw, pathalg.LocalPathFlavorPOSIX)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", engine.ErrInvalidPath, err)
		}
		targetDir = parsed
	}
	name := req.Name
	if outRaw, ok := req.Options.Out.Get(); ok {
		name = outRaw
	}
	if name == "" {
		name = "download.bin"
	}
	initState := task.StatePending
	if req.Paused {
		initState = task.StatePaused
	}
	now := f.tickLocked()
	tk := task.Task{
		ID:        id,
		Protocol:  task.ProtocolHTTP,
		State:     initState,
		Name:      name,
		URIs:      slices.Clone(req.URIs),
		TargetDir: targetDir,
		Options:   req.Options.Clone(),
		UpdatedAt: now,
	}
	f.tasks[id] = &tk
	if pos, ok := req.Position.Get(); ok {
		idx := min(max(pos, 0), len(f.waitingOrder))
		f.waitingOrder = slices.Insert(f.waitingOrder, idx, id)
	} else {
		f.waitingOrder = append(f.waitingOrder, id)
	}
	f.syncWaitingQueueOrderLocked()
	cp := tk.Clone()
	return &cp, nil
}

func (f *fakeBackend) AddTorrent(_ context.Context, req engine.AddTorrentRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	meta, err := task.ParseTorrentMeta(req.MetaBlob)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	if err := req.Options.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	id := task.TaskID(f.nextID)
	f.nextID++
	targetDir := f.defaultDir
	if dirRaw, ok := req.Options.Dir.Get(); ok {
		parsed, err := pathalg.ParseLocalDirFor(dirRaw, pathalg.LocalPathFlavorPOSIX)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", engine.ErrInvalidPath, err)
		}
		targetDir = parsed
	}
	f.lastTorrentReq = engine.AddTorrentRequest{
		MetaBlob: slices.Clone(req.MetaBlob),
		URIs:     slices.Clone(req.URIs),
		Options:  req.Options.Clone(),
		Position: req.Position,
		Paused:   req.Paused,
	}
	files, err := task.BuildTorrentTaskFiles(meta, req.Options.SelectFile, req.Options.Out, ".kakerapart", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	var numPieces int
	var bitfield []byte
	if meta.TotalLength > 0 && meta.PieceLength > 0 {
		numPieces = int((meta.TotalLength-1)/meta.PieceLength + 1)
		bitfield = make([]byte, (numPieces+7)/8)
	}
	initState := task.StatePending
	if req.Paused {
		initState = task.StatePaused
	}
	now := f.tickLocked()
	tk := task.Task{
		ID:        id,
		Protocol:  task.ProtocolBitTorrent,
		State:     initState,
		Name:      meta.Name,
		URIs:      slices.Clone(req.URIs),
		InfoHash:  algebraic.Some(meta.InfoHash),
		MetaBlob:  slices.Clone(req.MetaBlob),
		TargetDir: targetDir,
		Options:   req.Options.Clone(),
		Files:     files,
		UpdatedAt: now,
		Progress: task.TaskProgress{
			TotalLength: meta.TotalLength,
			PieceLength: meta.PieceLength,
			NumPieces:   numPieces,
			Bitfield:    bitfield,
		},
	}
	f.tasks[id] = &tk
	if pos, ok := req.Position.Get(); ok {
		idx := min(max(pos, 0), len(f.waitingOrder))
		f.waitingOrder = slices.Insert(f.waitingOrder, idx, id)
	} else {
		f.waitingOrder = append(f.waitingOrder, id)
	}
	f.syncWaitingQueueOrderLocked()
	cp := tk.Clone()
	return &cp, nil
}

func (f *fakeBackend) AddMetalink(_ context.Context, req engine.AddMetalinkRequest) ([]*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	files, targetDir, err := f.prepareMetalinkAddLocked(req)
	if err != nil {
		return nil, err
	}
	f.lastMetalinkReq = engine.AddMetalinkRequest{
		MetaBlob: slices.Clone(req.MetaBlob),
		Options:  req.Options.Clone(),
		Position: req.Position,
		Paused:   req.Paused,
	}
	initState := task.StatePending
	if req.Paused {
		initState = task.StatePaused
	}
	basePos, hasPos := req.Position.Get()
	out := make([]*task.Task, 0, len(files))
	for i, mf := range files {
		tk, err := f.enqueueMetalinkFileLocked(mf, req.Options, targetDir, initState, basePos+i, hasPos)
		if err != nil {
			return nil, err
		}
		out = append(out, tk)
	}
	return out, nil
}

func (f *fakeBackend) prepareMetalinkAddLocked(req engine.AddMetalinkRequest) ([]task.MetalinkFile, pathalg.LocalDir, error) {
	var zeroDir pathalg.LocalDir
	if err := req.Options.Validate(); err != nil {
		return nil, zeroDir, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	meta, err := task.ParseMetalinkMeta(req.MetaBlob)
	if err != nil {
		return nil, zeroDir, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	files, err := filterFakeMetalinkFiles(meta.Files, req.Options.SelectFile)
	if err != nil {
		return nil, zeroDir, err
	}
	if len(files) > 1 && (req.Options.Out.IsSome() || req.Options.Checksum.IsSome()) {
		return nil, zeroDir, fmt.Errorf("%w: out/checksum not allowed for multi-file metalink", engine.ErrInvalidOption)
	}
	targetDir := f.defaultDir
	if dirRaw, ok := req.Options.Dir.Get(); ok {
		parsed, parseErr := pathalg.ParseLocalDirFor(dirRaw, pathalg.LocalPathFlavorPOSIX)
		if parseErr != nil {
			return nil, zeroDir, fmt.Errorf("%w: %w", engine.ErrInvalidPath, parseErr)
		}
		targetDir = parsed
	}
	return files, targetDir, nil
}

func filterFakeMetalinkFiles(files []task.MetalinkFile, selOpt algebraic.Option[option.FileSelection]) ([]task.MetalinkFile, error) {
	sel, hasSel := selOpt.Get()
	if !hasSel {
		return files, nil
	}
	if !sel.IsValid() {
		return nil, fmt.Errorf("%w: invalid select-file", engine.ErrInvalidOption)
	}
	var picked []task.MetalinkFile
	for i, mf := range files {
		if sel.Contains(i) {
			picked = append(picked, mf)
		}
	}
	if len(picked) == 0 {
		return nil, fmt.Errorf("%w: selection matched zero files", engine.ErrInvalidOption)
	}
	return picked, nil
}

func (f *fakeBackend) enqueueMetalinkFileLocked(
	mf task.MetalinkFile,
	baseOpts option.TaskOptions,
	targetDir pathalg.LocalDir,
	initState task.TaskStateKind,
	pos int,
	hasPos bool,
) (*task.Task, error) {
	uris := mf.SelectProtocolMirrorURIs()
	if len(uris) == 0 {
		return nil, fmt.Errorf("%w: no usable mirror URIs", engine.ErrInvalidURI)
	}
	id := task.TaskID(f.nextID)
	f.nextID++
	subOpts := baseOpts.Clone()
	subOpts.SelectFile = algebraic.None[option.FileSelection]()
	if subOpts.Out.IsNone() {
		subOpts.Out = algebraic.Some(mf.Name)
	}
	if subOpts.Checksum.IsNone() && mf.Checksum.IsSome() {
		subOpts.Checksum = mf.Checksum
	}
	now := f.tickLocked()
	tk := task.Task{
		ID:        id,
		Protocol:  task.ProtocolHTTP,
		State:     initState,
		Name:      subOpts.Out.OrElse(mf.Name),
		URIs:      slices.Clone(uris),
		TargetDir: targetDir,
		Options:   subOpts,
		UpdatedAt: now,
	}
	f.tasks[id] = &tk
	if hasPos {
		idx := min(max(pos, 0), len(f.waitingOrder))
		f.waitingOrder = slices.Insert(f.waitingOrder, idx, id)
	} else {
		f.waitingOrder = append(f.waitingOrder, id)
	}
	f.syncWaitingQueueOrderLocked()
	cp := tk.Clone()
	return &cp, nil
}

func (f *fakeBackend) GetTask(_ context.Context, id task.TaskID) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	tk, ok := f.tasks[id]
	if !ok {
		return nil, fmt.Errorf("%w: id %s", engine.ErrNotFound, id)
	}
	cp := tk.Clone()
	return &cp, nil
}

func (f *fakeBackend) Search(_ context.Context, filter engine.TaskFilter) (engine.SearchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return engine.SearchResult{}, f.forceErr
	}
	var items []*task.Task
	for _, tk := range f.tasks {
		if len(filter.States) > 0 && !slices.Contains(filter.States, tk.State) {
			continue
		}
		if len(filter.Protocols) > 0 && !slices.Contains(filter.Protocols, tk.Protocol) {
			continue
		}
		cp := tk.Clone()
		items = append(items, &cp)
	}
	slices.SortFunc(items, func(a, b *task.Task) int { return cmp.Compare(a.ID, b.ID) })
	return engine.SearchResult{Items: items, Total: len(items)}, nil
}

func (f *fakeBackend) GetPeers(_ context.Context, id task.TaskID) ([]engine.PeerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	if _, ok := f.tasks[id]; !ok {
		return nil, fmt.Errorf("%w: id %s", engine.ErrNotFound, id)
	}
	return slices.Clone(f.peers[id]), nil
}

func (f *fakeBackend) GetServers(_ context.Context, id task.TaskID) ([]engine.ServerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	tk, ok := f.tasks[id]
	if !ok {
		return nil, fmt.Errorf("%w: id %s", engine.ErrNotFound, id)
	}
	if custom, exists := f.servers[id]; exists {
		return slices.Clone(custom), nil
	}
	if len(tk.URIs) == 0 {
		return []engine.ServerInfo{}, nil
	}
	srvs := make([]engine.ServerInfo, len(tk.URIs))
	for i, u := range tk.URIs {
		srvs[i] = engine.ServerInfo{URI: u, CurrentURI: u}
	}
	return srvs, nil
}

func (f *fakeBackend) Trackers(_ context.Context, id task.TaskID) ([]engine.TrackerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trackersCalls++
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	if _, ok := f.tasks[id]; !ok {
		return nil, fmt.Errorf("%w: id %s", engine.ErrNotFound, id)
	}
	return slices.Clone(f.trackers[id]), nil
}

func (f *fakeBackend) UpdateURIs(_ context.Context, id task.TaskID, uris []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updateURICalls++
	if f.forceErr != nil {
		return f.forceErr
	}
	tk, ok := f.tasks[id]
	if !ok {
		return fmt.Errorf("%w: id %s", engine.ErrNotFound, id)
	}
	for _, u := range uris {
		if err := task.ValidateRawURI(u); err != nil {
			return fmt.Errorf("%w: %w", engine.ErrInvalidURI, err)
		}
		if _, valid := task.ClassifyURIProtocol(u); !valid {
			return fmt.Errorf("%w: unsupported uri scheme", engine.ErrInvalidURI)
		}
	}
	tk.URIs = slices.Clone(uris)
	return nil
}

func (f *fakeBackend) Pause(_ context.Context, id task.TaskID, _ engine.PauseOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	tk, ok := f.tasks[id]
	if !ok {
		return fmt.Errorf("%w: id %s", engine.ErrNotFound, id)
	}
	if tk.State.IsTerminal() {
		return fmt.Errorf("%w: cannot pause terminal task", engine.ErrIllegalState)
	}
	tk.State = task.StatePaused
	if !slices.Contains(f.waitingOrder, id) {
		f.waitingOrder = append(f.waitingOrder, id)
		f.syncWaitingQueueOrderLocked()
	}
	return nil
}

func (f *fakeBackend) PauseAll(_ context.Context, opts engine.PauseOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	if opts.Force {
		f.forcePauseAllCalls++
	} else {
		f.pauseAllCalls++
	}
	for id, tk := range f.tasks {
		if tk.State.IsTerminal() || tk.State == task.StatePaused {
			continue
		}
		tk.State = task.StatePaused
		if !slices.Contains(f.waitingOrder, id) {
			f.waitingOrder = append(f.waitingOrder, id)
		}
	}
	f.syncWaitingQueueOrderLocked()
	return nil
}

func (f *fakeBackend) Resume(_ context.Context, id task.TaskID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	tk, ok := f.tasks[id]
	if !ok {
		return fmt.Errorf("%w: id %s", engine.ErrNotFound, id)
	}
	if tk.State != task.StatePaused && tk.State != task.StateError {
		return fmt.Errorf("%w: cannot resume state %s", engine.ErrIllegalState, tk.State)
	}
	tk.State = task.StatePending
	tk.CompletedAt = algebraic.None[time.Time]()
	if !slices.Contains(f.waitingOrder, id) {
		f.waitingOrder = append(f.waitingOrder, id)
		f.syncWaitingQueueOrderLocked()
	}
	return nil
}

func (f *fakeBackend) ResumeAll(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	f.unpauseAllCalls++
	for id, tk := range f.tasks {
		if tk.State == task.StatePaused {
			tk.State = task.StatePending
			if !slices.Contains(f.waitingOrder, id) {
				f.waitingOrder = append(f.waitingOrder, id)
			}
		}
	}
	f.syncWaitingQueueOrderLocked()
	return nil
}

func (f *fakeBackend) Remove(_ context.Context, id task.TaskID, opts engine.RemoveOptions) (engine.RemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return engine.RemoveResult{}, f.forceErr
	}
	tk, ok := f.tasks[id]
	if !ok {
		return engine.RemoveResult{}, fmt.Errorf("%w: id %s", engine.ErrNotFound, id)
	}
	if opts.OnlyIfStopped {
		if !tk.State.IsTerminal() {
			return engine.RemoveResult{}, fmt.Errorf("%w: task is not stopped", engine.ErrIllegalState)
		}
		if opts.Purge {
			delete(f.tasks, id)
		}
		return engine.RemoveResult{}, nil
	}
	if tk.State == task.StateRemoved {
		return engine.RemoveResult{}, fmt.Errorf("%w: already removed", engine.ErrIllegalState)
	}
	now := f.tickLocked()
	tk.State = task.StateRemoved
	tk.UpdatedAt = now
	tk.CompletedAt = algebraic.Some(now)
	f.waitingOrder = removeTaskID(f.waitingOrder, id)
	f.syncWaitingQueueOrderLocked()
	f.stoppedTotal++
	return engine.RemoveResult{}, nil
}

func (f *fakeBackend) PurgeStopped(_ context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return 0, f.forceErr
	}
	var count int64
	for id, tk := range f.tasks {
		if tk.State.IsTerminal() {
			delete(f.tasks, id)
			count++
		}
	}
	return count, nil
}

func (f *fakeBackend) MovePosition(_ context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return 0, f.forceErr
	}
	cur := slices.Index(f.waitingOrder, id)
	if cur < 0 {
		if _, ok := f.tasks[id]; !ok {
			return 0, fmt.Errorf("%w: id %s", engine.ErrNotFound, id)
		}
		return 0, fmt.Errorf("%w: task is not waiting", engine.ErrIllegalState)
	}
	n := len(f.waitingOrder)
	var target int
	switch origin {
	case engine.QueueStart:
		target = pos
	case engine.QueueCurrent:
		target = cur + pos
	case engine.QueueEnd:
		target = (n - 1) + pos
	default:
		return 0, fmt.Errorf("%w: invalid origin %v", engine.ErrInvalidOption, origin)
	}
	target = min(max(target, 0), n-1)
	f.waitingOrder = slices.Delete(f.waitingOrder, cur, cur+1)
	f.waitingOrder = slices.Insert(f.waitingOrder, target, id)
	f.syncWaitingQueueOrderLocked()
	return target, nil
}

func (f *fakeBackend) EffectiveOptions(_ context.Context, id task.TaskID) (option.EffectiveTaskOptions, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return option.EffectiveTaskOptions{}, f.forceErr
	}
	tk, ok := f.tasks[id]
	if !ok {
		return option.EffectiveTaskOptions{}, fmt.Errorf("%w: id %s", engine.ErrNotFound, id)
	}
	eff, err := option.Resolve(tk.Options, option.CategoryOptions{}, option.DomainOptions{}, f.globalOpts)
	if err != nil {
		return option.EffectiveTaskOptions{}, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	if eff.Dir.IsNone() {
		eff.Dir = algebraic.Some(tk.TargetDir.Raw())
	}
	return eff, nil
}

func (f *fakeBackend) PatchOptions(_ context.Context, id task.TaskID, patch option.TaskOptionsPatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	tk, ok := f.tasks[id]
	if !ok {
		return fmt.Errorf("%w: id %s", engine.ErrNotFound, id)
	}
	if err := patch.Validate(); err != nil {
		return fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	if sel, ok := patch.SelectFile.Get(); ok {
		if tk.State == task.StateSeeding {
			return fmt.Errorf("%w: cannot change select-file while seeding", engine.ErrIllegalState)
		}
		if len(tk.Files) > 0 {
			var metaPtr *task.TorrentMeta
			if len(tk.MetaBlob) > 0 {
				if parsed, parseErr := task.ParseTorrentMeta(tk.MetaBlob); parseErr == nil {
					metaPtr = &parsed
				}
			}
			updated, selErr := task.ApplyTorrentFileSelection(tk.Files, metaPtr, sel)
			if selErr != nil {
				return fmt.Errorf("%w: %w", engine.ErrInvalidOption, selErr)
			}
			tk.Files = updated
		}
	}
	f.lastPatchOpts = patch.Clone()
	tk.Options = tk.Options.ApplyPatch(patch)
	return nil
}

func (f *fakeBackend) GlobalStat(_ context.Context) (engine.GlobalStat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return engine.GlobalStat{}, f.forceErr
	}
	var stat engine.GlobalStat
	for _, tk := range f.tasks {
		switch {
		case isFakeActiveState(tk.State):
			stat.NumActive++
			stat.DownloadSpeed += tk.Metrics.DownloadSpeed
			stat.UploadSpeed += tk.Metrics.UploadSpeed
		case tk.State == task.StatePending || tk.State == task.StatePaused:
			stat.NumWaiting++
		case tk.State.IsTerminal():
			stat.NumStopped++
		}
	}
	stat.NumStoppedTotal = max(f.stoppedTotal, stat.NumStopped)
	return stat, nil
}

func (f *fakeBackend) SubscribeEvents(_ context.Context) (*events.SystemSubscription, error) {
	f.mu.Lock()
	err := f.forceErr
	bus := f.bus
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if bus == nil {
		return nil, nil
	}
	return bus.Subscribe()
}

func isFakeActiveState(s task.TaskStateKind) bool {
	switch s {
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateFinalizing, task.StateSeeding:
		return true
	default:
		return false
	}
}

func removeTaskID(in []task.TaskID, target task.TaskID) []task.TaskID {
	return slices.DeleteFunc(in, func(id task.TaskID) bool { return id == target })
}

type fakeConfigBridge struct {
	mu          sync.Mutex
	snap        compat.GlobalConfigSnapshot
	snapErr     error
	applyErr    error
	applyCalls  int
	lastPatch   compat.GlobalConfigPatch
	lastTemp    bool
	lastAuthed  bool
	lastCtx     context.Context
	applyCustom func(ctx context.Context, patch compat.GlobalConfigPatch, temporary, callerAuthed bool) error
}

var _ compat.GlobalConfigBridge = (*fakeConfigBridge)(nil)

func newFakeConfigBridge() *fakeConfigBridge {
	return &fakeConfigBridge{
		snap: compat.GlobalConfigSnapshot{
			Download: option.DefaultGlobalOptions(),
			Dir:      "/downloads",
			LogLevel: "info",
		},
	}
}

func (b *fakeConfigBridge) Snapshot(_ context.Context) (compat.GlobalConfigSnapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.snapErr != nil {
		return compat.GlobalConfigSnapshot{}, b.snapErr
	}
	return b.snap.Clone(), nil
}

func (b *fakeConfigBridge) ApplyPatch(ctx context.Context, patch compat.GlobalConfigPatch, temporary, callerAuthed bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.applyCalls++
	b.lastPatch = patch.Clone()
	b.lastTemp = temporary
	b.lastAuthed = callerAuthed
	b.lastCtx = ctx
	if b.applyCustom != nil {
		return b.applyCustom(ctx, patch.Clone(), temporary, callerAuthed)
	}
	if b.applyErr != nil {
		return b.applyErr
	}
	b.applyPatchToSnapshotLocked(patch)
	return nil
}

func (b *fakeConfigBridge) applyPatchToSnapshotLocked(patch compat.GlobalConfigPatch) {
	if raw, ok := patch.Get("download.max_overall_download_limit"); ok {
		var br option.ByteRate
		if err := jsonv2.Unmarshal(raw, &br); err == nil {
			b.snap.Download.MaxOverallDownloadLimit = br
		}
	}
	if raw, ok := patch.Get("download.max_concurrent_downloads"); ok {
		var n int
		if err := jsonv2.Unmarshal(raw, &n); err == nil {
			b.snap.Download.MaxConcurrentDownloads = n
		}
	}
	if raw, ok := patch.Get("log.level"); ok {
		var s string
		if err := jsonv2.Unmarshal(raw, &s); err == nil {
			b.snap.LogLevel = s
		}
	}
	if raw, ok := patch.Get("storage.dir"); ok {
		var s string
		if err := jsonv2.Unmarshal(raw, &s); err == nil {
			b.snap.Dir = s
		}
	}
	if raw, ok := patch.Get("proxy.all_proxy"); ok {
		var s string
		if err := jsonv2.Unmarshal(raw, &s); err == nil {
			b.snap.AllProxy = s
		}
	}
	if raw, ok := patch.Get("network.ip_preference"); ok {
		var s string
		if err := jsonv2.Unmarshal(raw, &s); err == nil {
			b.snap.DisableIPv6 = s == "ipv4_only"
		}
	}
}

func mustParseTestTaskID(t *testing.T, raw string) task.TaskID {
	t.Helper()
	id, err := task.ParseTaskID(raw)
	if err != nil {
		t.Fatalf("ParseTaskID(%q): %v", raw, err)
	}
	return id
}

func errTestUnmapped() error {
	return errors.New("completely unmapped failure")
}

func mustValidTorrentBytes(name string) []byte {
	pieces := make([]byte, 20)
	for i := range pieces {
		pieces[i] = byte(i + 1)
	}
	return []byte(fmt.Sprintf("d4:infod6:lengthi1024e4:name%d:%s12:piece lengthi16384e6:pieces20:%see",
		len(name), name, string(pieces)))
}
