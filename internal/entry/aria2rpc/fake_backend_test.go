package aria2rpc

import (
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
)

type fakeBackend struct {
	mu                 sync.Mutex
	nextID             int64
	defaultDir         pathalg.LocalDir
	protocols          []task.Protocol
	tasks              map[task.GID]*task.Task
	peers              map[task.GID][]engine.PeerInfo
	servers            map[task.GID][]engine.FileServers
	waitingOrder       []task.GID
	stoppedOrder       []task.GID
	stoppedTotal       int
	globalDyn          option.GlobalOptionLayer
	staticYAML         option.GlobalOptionLayer
	forceErr           error
	lastChangeOpts     option.TaskOptionLayer
	lastGlobalOpts     option.GlobalOptionLayer
	lastTorrentReq     engine.AddTorrentRequest
	lastMetalinkReq    engine.AddMetalinkRequest
	pauseAllCalls      int
	forcePauseAllCalls int
	unpauseAllCalls    int
	bus                *events.SystemBus
}

func newFakeBackend(t *testing.T) *fakeBackend {
	t.Helper()
	dir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	return &fakeBackend{
		nextID:     1,
		defaultDir: dir,
		protocols:  []task.Protocol{task.ProtocolHTTP, task.ProtocolBitTorrent},
		tasks:      make(map[task.GID]*task.Task),
		peers:      make(map[task.GID][]engine.PeerInfo),
		servers:    make(map[task.GID][]engine.FileServers),
	}
}

func (f *fakeBackend) EnabledProtocols() []task.Protocol {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.protocols)
}

func (f *fakeBackend) seedTask(t *testing.T, tk task.Task) task.GID {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !tk.ID.IsValid() {
		tk.ID = task.TaskID(f.nextID)
		f.nextID++
	}
	if !tk.GID.IsValid() {
		gid, err := task.GIDFromTaskID(tk.ID)
		if err != nil {
			t.Fatalf("GIDFromTaskID: %v", err)
		}
		tk.GID = gid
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
	cp := tk.Clone()
	f.tasks[cp.GID] = &cp
	switch cp.State {
	case task.StatePending, task.StatePaused:
		f.waitingOrder = append(f.waitingOrder, cp.GID)
	case task.StateCompleted, task.StateError, task.StateRemoved:
		f.stoppedOrder = append(f.stoppedOrder, cp.GID)
		f.stoppedTotal++
	}
	return cp.GID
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
	if err := req.Options.ValidateTaskScope(); err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	id := task.TaskID(f.nextID)
	f.nextID++
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		return nil, err
	}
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
	tk := task.Task{
		ID:        id,
		GID:       gid,
		Protocol:  task.ProtocolHTTP,
		State:     initState,
		Name:      name,
		URIs:      slices.Clone(req.URIs),
		TargetDir: targetDir,
		Options:   req.Options.Clone(),
	}
	f.tasks[gid] = &tk
	if pos, ok := req.Position.Get(); ok {
		idx := min(max(pos, 0), len(f.waitingOrder))
		f.waitingOrder = slices.Insert(f.waitingOrder, idx, gid)
	} else {
		f.waitingOrder = append(f.waitingOrder, gid)
	}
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
	if err := req.Options.ValidateTaskScope(); err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	id := task.TaskID(f.nextID)
	f.nextID++
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		return nil, err
	}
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
	tk := task.Task{
		ID:        id,
		GID:       gid,
		Protocol:  task.ProtocolBitTorrent,
		State:     initState,
		Name:      meta.Name,
		URIs:      slices.Clone(req.URIs),
		InfoHash:  algebraic.Some(meta.InfoHash),
		MetaBlob:  slices.Clone(req.MetaBlob),
		TargetDir: targetDir,
		Options:   req.Options.Clone(),
		Files:     files,
		Progress: task.TaskProgress{
			TotalLength: meta.TotalLength,
			PieceLength: meta.PieceLength,
			NumPieces:   numPieces,
			Bitfield:    bitfield,
		},
	}
	f.tasks[gid] = &tk
	if pos, ok := req.Position.Get(); ok {
		idx := min(max(pos, 0), len(f.waitingOrder))
		f.waitingOrder = slices.Insert(f.waitingOrder, idx, gid)
	} else {
		f.waitingOrder = append(f.waitingOrder, gid)
	}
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
	if err := req.Options.ValidateTaskScope(); err != nil {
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
		if sel.Contains(i + 1) {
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
	baseOpts option.TaskOptionLayer,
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
	gid, err := task.GIDFromTaskID(id)
	if err != nil {
		return nil, err
	}
	subOpts := baseOpts.Clone()
	subOpts.SelectFile = algebraic.None[option.FileSelection]()
	if subOpts.Out.IsNone() {
		subOpts.Out = algebraic.Some(mf.Name)
	}
	if subOpts.Checksum.IsNone() && mf.Checksum.IsSome() {
		subOpts.Checksum = mf.Checksum
	}
	tk := task.Task{
		ID:        id,
		GID:       gid,
		Protocol:  task.ProtocolHTTP,
		State:     initState,
		Name:      subOpts.Out.OrElse(mf.Name),
		URIs:      slices.Clone(uris),
		TargetDir: targetDir,
		Options:   subOpts,
	}
	f.tasks[gid] = &tk
	if hasPos {
		idx := min(max(pos, 0), len(f.waitingOrder))
		f.waitingOrder = slices.Insert(f.waitingOrder, idx, gid)
	} else {
		f.waitingOrder = append(f.waitingOrder, gid)
	}
	cp := tk.Clone()
	return &cp, nil
}

func (f *fakeBackend) GetPeers(_ context.Context, gid task.GID) ([]engine.PeerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	if _, ok := f.tasks[gid]; !ok {
		return nil, fmt.Errorf("%w: gid %s", engine.ErrNotFound, gid)
	}
	return slices.Clone(f.peers[gid]), nil
}

func (f *fakeBackend) GetServers(_ context.Context, gid task.GID) ([]engine.FileServers, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	tk, ok := f.tasks[gid]
	if !ok {
		return nil, fmt.Errorf("%w: gid %s", engine.ErrNotFound, gid)
	}
	if custom, exists := f.servers[gid]; exists {
		out := make([]engine.FileServers, len(custom))
		for i, fs := range custom {
			out[i] = engine.FileServers{
				Index:   fs.Index,
				Servers: slices.Clone(fs.Servers),
			}
		}
		return out, nil
	}
	if len(tk.URIs) == 0 {
		return []engine.FileServers{}, nil
	}
	srvs := make([]engine.ServerInfo, len(tk.URIs))
	for i, u := range tk.URIs {
		srvs[i] = engine.ServerInfo{URI: u, CurrentURI: u}
	}
	return []engine.FileServers{{Index: 1, Servers: srvs}}, nil
}

func (f *fakeBackend) ChangeURI(
	_ context.Context,
	gid task.GID,
	fileIndex int,
	delURIs, addURIs []string,
	position algebraic.Option[int],
) (int, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return 0, 0, f.forceErr
	}
	tk, ok := f.tasks[gid]
	if !ok {
		return 0, 0, fmt.Errorf("%w: gid %s", engine.ErrNotFound, gid)
	}
	if fileIndex < 1 || (len(tk.Files) > 0 && fileIndex > len(tk.Files)) || (len(tk.Files) == 0 && fileIndex != 1) {
		return 0, 0, fmt.Errorf("%w: fileIndex %d out of range", engine.ErrInvalidOption, fileIndex)
	}
	remaining := slices.Clone(tk.URIs)
	deleted := 0
	for _, target := range delURIs {
		if idx := slices.Index(remaining, target); idx >= 0 {
			remaining = slices.Delete(remaining, idx, idx+1)
			deleted++
		}
	}
	added := len(addURIs)
	if added > 0 {
		insertAt := len(remaining)
		if pos, ok := position.Get(); ok && pos < insertAt {
			insertAt = pos
		}
		next := make([]string, 0, len(remaining)+added)
		next = append(next, remaining[:insertAt]...)
		next = append(next, addURIs...)
		next = append(next, remaining[insertAt:]...)
		remaining = next
	}
	if len(remaining) == 0 && tk.Protocol != task.ProtocolBitTorrent {
		return 0, 0, fmt.Errorf("%w: task must retain at least one URI", engine.ErrInvalidURI)
	}
	tk.URIs = remaining
	return deleted, added, nil
}

func (f *fakeBackend) PauseAll(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	f.pauseAllCalls++
	f.pauseAllLocked()
	return nil
}

func (f *fakeBackend) ForcePauseAll(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	f.forcePauseAllCalls++
	f.pauseAllLocked()
	return nil
}

func (f *fakeBackend) pauseAllLocked() {
	for gid, tk := range f.tasks {
		if tk.State.IsTerminal() || tk.State == task.StatePaused {
			continue
		}
		tk.State = task.StatePaused
		if !slices.Contains(f.waitingOrder, gid) {
			f.waitingOrder = append(f.waitingOrder, gid)
		}
	}
}

func (f *fakeBackend) UnpauseAll(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	f.unpauseAllCalls++
	for gid, tk := range f.tasks {
		if tk.State == task.StatePaused {
			tk.State = task.StatePending
			if !slices.Contains(f.waitingOrder, gid) {
				f.waitingOrder = append(f.waitingOrder, gid)
			}
		}
	}
	return nil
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

func (f *fakeBackend) GetTask(_ context.Context, gid task.GID) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	tk, ok := f.tasks[gid]
	if !ok {
		return nil, fmt.Errorf("%w: gid %s", engine.ErrNotFound, gid)
	}
	cp := tk.Clone()
	return &cp, nil
}

func (f *fakeBackend) Pause(_ context.Context, gid task.GID) error {
	return f.pauseTask(gid)
}

func (f *fakeBackend) ForcePause(_ context.Context, gid task.GID) error {
	return f.pauseTask(gid)
}

func (f *fakeBackend) pauseTask(gid task.GID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	tk, ok := f.tasks[gid]
	if !ok {
		return fmt.Errorf("%w: gid %s", engine.ErrNotFound, gid)
	}
	if tk.State.IsTerminal() {
		return fmt.Errorf("%w: cannot pause terminal task", engine.ErrIllegalState)
	}
	tk.State = task.StatePaused
	if !slices.Contains(f.waitingOrder, gid) {
		f.waitingOrder = append(f.waitingOrder, gid)
	}
	return nil
}

func (f *fakeBackend) Unpause(_ context.Context, gid task.GID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	tk, ok := f.tasks[gid]
	if !ok {
		return fmt.Errorf("%w: gid %s", engine.ErrNotFound, gid)
	}
	if tk.State != task.StatePaused && tk.State != task.StateError {
		return fmt.Errorf("%w: cannot unpause state %s", engine.ErrIllegalState, tk.State)
	}
	tk.State = task.StatePending
	f.stoppedOrder = removeGID(f.stoppedOrder, gid)
	if !slices.Contains(f.waitingOrder, gid) {
		f.waitingOrder = append(f.waitingOrder, gid)
	}
	return nil
}

func (f *fakeBackend) Remove(_ context.Context, gid task.GID) error {
	return f.removeTask(gid)
}

func (f *fakeBackend) ForceRemove(_ context.Context, gid task.GID) error {
	return f.removeTask(gid)
}

func (f *fakeBackend) removeTask(gid task.GID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	tk, ok := f.tasks[gid]
	if !ok {
		return fmt.Errorf("%w: gid %s", engine.ErrNotFound, gid)
	}
	if tk.State == task.StateRemoved {
		return fmt.Errorf("%w: already removed", engine.ErrIllegalState)
	}
	tk.State = task.StateRemoved
	f.waitingOrder = removeGID(f.waitingOrder, gid)
	if !slices.Contains(f.stoppedOrder, gid) {
		f.stoppedOrder = append(f.stoppedOrder, gid)
		f.stoppedTotal++
	}
	return nil
}

func (f *fakeBackend) RemoveDownloadResult(_ context.Context, gid task.GID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	tk, ok := f.tasks[gid]
	if !ok {
		return fmt.Errorf("%w: gid %s", engine.ErrNotFound, gid)
	}
	if !tk.State.IsTerminal() {
		return fmt.Errorf("%w: task is not stopped", engine.ErrIllegalState)
	}
	delete(f.tasks, gid)
	f.stoppedOrder = removeGID(f.stoppedOrder, gid)
	return nil
}

func (f *fakeBackend) PurgeDownloadResult(_ context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return 0, f.forceErr
	}
	var count int64
	for gid, tk := range f.tasks {
		if tk.State.IsTerminal() {
			delete(f.tasks, gid)
			count++
		}
	}
	f.stoppedOrder = nil
	return count, nil
}

func (f *fakeBackend) TellActive(_ context.Context) ([]*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	var out []*task.Task
	for _, tk := range f.tasks {
		if isFakeActiveState(tk.State) {
			cp := tk.Clone()
			out = append(out, &cp)
		}
	}
	slices.SortFunc(out, func(a, b *task.Task) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

func (f *fakeBackend) TellWaiting(_ context.Context, offset, num int) ([]*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	items := make([]*task.Task, 0, len(f.waitingOrder))
	for _, gid := range f.waitingOrder {
		if tk, ok := f.tasks[gid]; ok && (tk.State == task.StatePending || tk.State == task.StatePaused) {
			cp := tk.Clone()
			items = append(items, &cp)
		}
	}
	return paginateAria2Test(items, offset, num), nil
}

func (f *fakeBackend) TellStopped(_ context.Context, offset, num int) ([]*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return nil, f.forceErr
	}
	items := make([]*task.Task, 0, len(f.stoppedOrder))
	for _, gid := range f.stoppedOrder {
		if tk, ok := f.tasks[gid]; ok && tk.State.IsTerminal() {
			cp := tk.Clone()
			items = append(items, &cp)
		}
	}
	return paginateAria2Test(items, offset, num), nil
}

func (f *fakeBackend) ChangePosition(_ context.Context, gid task.GID, pos int, how engine.PositionHow) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return 0, f.forceErr
	}
	cur := slices.Index(f.waitingOrder, gid)
	if cur < 0 {
		if _, ok := f.tasks[gid]; !ok {
			return 0, fmt.Errorf("%w: gid %s", engine.ErrNotFound, gid)
		}
		return 0, fmt.Errorf("%w: task is not waiting", engine.ErrIllegalState)
	}
	n := len(f.waitingOrder)
	var target int
	switch how {
	case engine.PositionSet:
		target = pos
	case engine.PositionCur:
		target = cur + pos
	case engine.PositionEnd:
		target = (n - 1) + pos
	default:
		return 0, fmt.Errorf("%w: invalid how %v", engine.ErrInvalidOption, how)
	}
	target = min(max(target, 0), n-1)
	f.waitingOrder = slices.Delete(f.waitingOrder, cur, cur+1)
	f.waitingOrder = slices.Insert(f.waitingOrder, target, gid)
	return target, nil
}

func (f *fakeBackend) GetTaskOption(_ context.Context, gid task.GID) (option.EffectiveTaskOptions, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return option.EffectiveTaskOptions{}, f.forceErr
	}
	tk, ok := f.tasks[gid]
	if !ok {
		return option.EffectiveTaskOptions{}, fmt.Errorf("%w: gid %s", engine.ErrNotFound, gid)
	}
	eff, err := option.ResolveEffectiveOptions(tk.Options, option.TaskOptionLayer{}, f.globalDyn, option.GlobalOptionLayer{}, f.staticYAML)
	if err != nil {
		return option.EffectiveTaskOptions{}, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	if eff.Dir.IsNone() {
		eff.Dir = algebraic.Some(tk.TargetDir.Raw())
	}
	return eff, nil
}

func (f *fakeBackend) ChangeTaskOption(_ context.Context, gid task.GID, layer option.TaskOptionLayer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	tk, ok := f.tasks[gid]
	if !ok {
		return fmt.Errorf("%w: gid %s", engine.ErrNotFound, gid)
	}
	if err := layer.ValidateTaskScope(); err != nil {
		return fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	if sel, ok := layer.SelectFile.Get(); ok {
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
	f.lastChangeOpts = layer.Clone()
	tk.Options = mergeFakeLayer(tk.Options, layer)
	return nil
}

func (f *fakeBackend) GetEffectiveGlobalOptions(_ context.Context) (engine.GlobalOptionsSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return engine.GlobalOptionsSnapshot{}, f.forceErr
	}
	g, err := option.ResolveEffectiveGlobalOptions(f.globalDyn, option.GlobalOptionLayer{}, f.staticYAML)
	if err != nil {
		return engine.GlobalOptionsSnapshot{}, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	d, err := option.ResolveEffectiveOptions(option.TaskOptionLayer{}, option.TaskOptionLayer{}, f.globalDyn, option.GlobalOptionLayer{}, f.staticYAML)
	if err != nil {
		return engine.GlobalOptionsSnapshot{}, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	if d.Dir.IsNone() {
		d.Dir = algebraic.Some(f.defaultDir.Raw())
	}
	return engine.GlobalOptionsSnapshot{Global: g, Defaults: d}, nil
}

func (f *fakeBackend) ChangeGlobalOption(_ context.Context, layer option.GlobalOptionLayer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.forceErr != nil {
		return f.forceErr
	}
	if err := layer.ValidateGlobalScope(); err != nil {
		return fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	f.lastGlobalOpts = layer.Clone()
	f.globalDyn = mergeFakeLayer(f.globalDyn, layer)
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
			stat.DownloadSpeed += tk.Progress.DownloadSpeed
			stat.UploadSpeed += tk.Progress.UploadSpeed
		case tk.State == task.StatePending || tk.State == task.StatePaused:
			stat.NumWaiting++
		case tk.State.IsTerminal():
			stat.NumStopped++
		}
	}
	stat.NumStoppedTotal = max(f.stoppedTotal, stat.NumStopped)
	return stat, nil
}

func isFakeActiveState(s task.TaskStateKind) bool {
	switch s {
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateFinalizing, task.StateSeeding:
		return true
	default:
		return false
	}
}

func removeGID(in []task.GID, target task.GID) []task.GID {
	return slices.DeleteFunc(in, func(g task.GID) bool { return g == target })
}

func paginateAria2Test[T any](items []T, offset, num int) []T {
	n := len(items)
	if n == 0 || num <= 0 {
		return []T{}
	}
	if offset >= 0 {
		if offset >= n {
			return []T{}
		}
		count := min(num, n-offset)
		return slices.Clone(items[offset : offset+count])
	}
	start := n + offset
	if start < 0 {
		return []T{}
	}
	count := min(num, start+1)
	out := make([]T, count)
	for i := range count {
		out[i] = items[start-i]
	}
	return out
}

func mergeFakeLayer(base, overlay option.OptionLayer) option.OptionLayer {
	out := base.Clone()
	out.Dir = overlay.Dir.Or(out.Dir)
	out.Out = overlay.Out.Or(out.Out)
	out.TempDir = overlay.TempDir.Or(out.TempDir)
	out.MaxConnectionPerServer = overlay.MaxConnectionPerServer.Or(out.MaxConnectionPerServer)
	out.Split = overlay.Split.Or(out.Split)
	out.MinSplitSize = overlay.MinSplitSize.Or(out.MinSplitSize)
	out.MaxDownloadLimit = overlay.MaxDownloadLimit.Or(out.MaxDownloadLimit)
	out.MaxOverallDownloadLimit = overlay.MaxOverallDownloadLimit.Or(out.MaxOverallDownloadLimit)
	out.MaxUploadLimit = overlay.MaxUploadLimit.Or(out.MaxUploadLimit)
	out.MaxOverallUploadLimit = overlay.MaxOverallUploadLimit.Or(out.MaxOverallUploadLimit)
	out.MaxConcurrentDownloads = overlay.MaxConcurrentDownloads.Or(out.MaxConcurrentDownloads)
	out.Header = overlay.Header.Or(out.Header)
	out.AllProxy = overlay.AllProxy.Or(out.AllProxy)
	out.UserAgent = overlay.UserAgent.Or(out.UserAgent)
	out.Referer = overlay.Referer.Or(out.Referer)
	out.Checksum = overlay.Checksum.Or(out.Checksum)
	out.SelectFile = overlay.SelectFile.Or(out.SelectFile)
	out.SeedRatio = overlay.SeedRatio.Or(out.SeedRatio)
	out.SeedTime = overlay.SeedTime.Or(out.SeedTime)
	out.MaxTries = overlay.MaxTries.Or(out.MaxTries)
	out.RetryWait = overlay.RetryWait.Or(out.RetryWait)
	out.Timeout = overlay.Timeout.Or(out.Timeout)
	out.ConnectTimeout = overlay.ConnectTimeout.Or(out.ConnectTimeout)
	out.LowestSpeedLimit = overlay.LowestSpeedLimit.Or(out.LowestSpeedLimit)
	out.AutoFileRenaming = overlay.AutoFileRenaming.Or(out.AutoFileRenaming)
	out.AllowOverwrite = overlay.AllowOverwrite.Or(out.AllowOverwrite)
	out.Continue = overlay.Continue.Or(out.Continue)
	out.CheckCertificate = overlay.CheckCertificate.Or(out.CheckCertificate)
	out.SequentialDownload = overlay.SequentialDownload.Or(out.SequentialDownload)
	if len(overlay.LegacyPassthrough) > 0 {
		if out.LegacyPassthrough == nil {
			out.LegacyPassthrough = make(map[string]string)
		}
		for k, v := range overlay.LegacyPassthrough {
			out.LegacyPassthrough[k] = v
		}
	}
	return out
}

func mustSelfSignedTLS(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	srvTLS := &tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{der},
			PrivateKey:  priv,
		}},
	}
	cliTLS := &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
	}
	return srvTLS, cliTLS
}

func mustSelfSignedTLSPEM(t *testing.T) ([]byte, secret.Box, *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("ParseCertificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	cliTLS := &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
	}
	return certPEM, secret.New(string(keyPEM)), cliTLS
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
