package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
)

type fakeMoveLocationCall struct {
	id  task.TaskID
	req engine.MoveLocationRequest
}

type fakeAPIBackend struct {
	mu                sync.Mutex
	tasks             map[string]*task.Task
	order             []string
	nextSeq           uint64
	globalOpts        option.GlobalOptions
	bus               *events.SystemBus
	stateCounts       engine.StateCounts
	globalStat        engine.GlobalStat
	forcePaused       map[string]bool
	pausedAllCount    int
	pausedAllForce    bool
	resumedAllCnt     int
	forceRemoved      map[string]bool
	purged            map[string]bool
	deletedFiles      map[string]bool
	lastRemoveOp      map[string]engine.RemoveOptions
	removeResult      engine.RemoveResult
	removeErr         error
	recheckErr        error
	rechecked         map[string]bool
	finishErr         error
	finished          map[string]bool
	lastMetalink      engine.AddMetalinkRequest
	peers             map[string][]engine.PeerInfo
	peersErr          error
	servers           map[string][]engine.ServerInfo
	serversErr        error
	trackers          map[string][]engine.TrackerInfo
	trackersErr       error
	reannounced       map[string]bool
	reannounceErr     error
	lastMoveOrigin    engine.QueueMoveOrigin
	lastMovePos       int
	moveLocationCalls []fakeMoveLocationCall
	moveLocationErr   error
	resumeCalls       []task.TaskID
	getTaskCalls      []task.TaskID
	setPrioErr        error
	lastHeaders       map[string][]string
	protocols         []task.Protocol
	categories        map[task.CategoryName]task.Category
	tags              map[task.TagName]time.Time
}

func newFakeAPIBackend(t *testing.T) *fakeAPIBackend {
	t.Helper()
	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 16})
	if err != nil {
		t.Fatalf("NewSystemBus: %v", err)
	}
	t.Cleanup(bus.Close)
	return &fakeAPIBackend{
		tasks:        make(map[string]*task.Task),
		globalOpts:   option.DefaultGlobalOptions(),
		bus:          bus,
		forcePaused:  make(map[string]bool),
		forceRemoved: make(map[string]bool),
		purged:       make(map[string]bool),
		deletedFiles: make(map[string]bool),
		lastRemoveOp: make(map[string]engine.RemoveOptions),
		peers:        make(map[string][]engine.PeerInfo),
		servers:      make(map[string][]engine.ServerInfo),
		trackers:     make(map[string][]engine.TrackerInfo),
		reannounced:  make(map[string]bool),
		lastHeaders:  make(map[string][]string),
		protocols:    task.AllProtocols(),
		categories:   make(map[task.CategoryName]task.Category),
		tags:         make(map[task.TagName]time.Time),
	}
}

func (f *fakeAPIBackend) newTaskID() task.TaskID {
	f.nextSeq++
	return task.TaskID(f.nextSeq)
}

func (f *fakeAPIBackend) AddURI(_ context.Context, req engine.AddURIRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(req.URIs) == 0 {
		return nil, engine.ErrInvalidURI
	}
	dirPath := req.Options.Dir.OrElse("/downloads")
	dir, err := pathalg.ParseLocalDirFor(dirPath, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidPath, err)
	}
	id := f.newTaskID()
	name := req.Options.Out.OrElse("file.bin")
	initState := task.StatePending
	if req.Paused {
		initState = task.StatePaused
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	t := &task.Task{
		ID:        id,
		Protocol:  task.ProtocolHTTP,
		State:     initState,
		Name:      name,
		URIs:      slices.Clone(req.URIs),
		TargetDir: dir,
		Options:   req.Options.Clone(),
		Category:  req.Category,
		Tags:      slices.Clone(req.Tags),
		CreatedAt: now,
		UpdatedAt: now,
	}
	for _, tg := range req.Tags {
		if _, ok := f.tags[tg]; !ok {
			f.tags[tg] = now
		}
	}
	f.tasks[id.String()] = t
	f.order = append(f.order, id.String())
	cp := t.Clone()
	return &cp, nil
}

func (f *fakeAPIBackend) AddTorrent(_ context.Context, req engine.AddTorrentRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(req.MetaBlob) == 0 {
		return nil, engine.ErrInvalidOption
	}
	dirPath := req.Options.Dir.OrElse("/downloads")
	dir, err := pathalg.ParseLocalDirFor(dirPath, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidPath, err)
	}
	id := f.newTaskID()
	ih, _ := task.ParseInfoHash(strings.Repeat("ab", 20))
	initState := task.StatePending
	if req.Paused {
		initState = task.StatePaused
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	t := &task.Task{
		ID:        id,
		Protocol:  task.ProtocolBitTorrent,
		State:     initState,
		Name:      "linux.iso",
		URIs:      slices.Clone(req.URIs),
		InfoHash:  algebraic.Some(ih),
		MetaBlob:  slices.Clone(req.MetaBlob),
		TargetDir: dir,
		Options:   req.Options.Clone(),
		Category:  req.Category,
		Tags:      slices.Clone(req.Tags),
		CreatedAt: now,
		UpdatedAt: now,
	}
	for _, tg := range req.Tags {
		if _, ok := f.tags[tg]; !ok {
			f.tags[tg] = now
		}
	}
	f.tasks[id.String()] = t
	f.order = append(f.order, id.String())
	cp := t.Clone()
	return &cp, nil
}

func (f *fakeAPIBackend) AddMetalink(_ context.Context, req engine.AddMetalinkRequest) ([]*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	files, dir, err := prepareFakeAPIMetalink(req)
	if err != nil {
		return nil, err
	}
	f.lastMetalink = engine.AddMetalinkRequest{
		MetaBlob: slices.Clone(req.MetaBlob),
		Options:  req.Options.Clone(),
		Category: req.Category,
		Tags:     slices.Clone(req.Tags),
		Position: req.Position,
		Paused:   req.Paused,
	}
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	initState := task.StatePending
	if req.Paused {
		initState = task.StatePaused
	}
	out := make([]*task.Task, 0, len(files))
	for _, mf := range files {
		out = append(out, f.appendFakeAPIMetalinkTaskLocked(mf, req, dir, initState, now))
	}
	return out, nil
}

func prepareFakeAPIMetalink(req engine.AddMetalinkRequest) ([]task.MetalinkFile, pathalg.LocalDir, error) {
	var zeroDir pathalg.LocalDir
	if err := req.Options.Validate(); err != nil {
		return nil, zeroDir, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	meta, err := task.ParseMetalinkMeta(req.MetaBlob)
	if err != nil {
		return nil, zeroDir, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	files, err := selectFakeAPIMetalinkFiles(meta.Files, req.Options.SelectFile)
	if err != nil {
		return nil, zeroDir, err
	}
	if len(files) > 1 && (req.Options.Out.IsSome() || req.Options.Checksum.IsSome()) {
		return nil, zeroDir, fmt.Errorf("%w: out/checksum not allowed for multi-file metalink", engine.ErrInvalidOption)
	}
	dirPath := req.Options.Dir.OrElse("/downloads")
	dir, err := pathalg.ParseLocalDirFor(dirPath, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		return nil, zeroDir, fmt.Errorf("%w: %w", engine.ErrInvalidPath, err)
	}
	return files, dir, nil
}

func selectFakeAPIMetalinkFiles(files []task.MetalinkFile, selOpt algebraic.Option[option.FileSelection]) ([]task.MetalinkFile, error) {
	sel, hasSel := selOpt.Get()
	if !hasSel {
		return files, nil
	}
	if !sel.IsValid() {
		return nil, fmt.Errorf("%w: invalid select_file", engine.ErrInvalidOption)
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

func (f *fakeAPIBackend) appendFakeAPIMetalinkTaskLocked(
	mf task.MetalinkFile,
	req engine.AddMetalinkRequest,
	dir pathalg.LocalDir,
	initState task.TaskStateKind,
	now time.Time,
) *task.Task {
	id := f.newTaskID()
	subOpts := req.Options.Clone()
	subOpts.SelectFile = algebraic.None[option.FileSelection]()
	if subOpts.Out.IsNone() {
		subOpts.Out = algebraic.Some(mf.Name)
	}
	if subOpts.Checksum.IsNone() && mf.Checksum.IsSome() {
		subOpts.Checksum = mf.Checksum
	}
	t := &task.Task{
		ID:        id,
		Protocol:  task.ProtocolHTTP,
		State:     initState,
		Name:      subOpts.Out.OrElse(mf.Name),
		URIs:      mf.SelectProtocolMirrorURIs(),
		TargetDir: dir,
		Options:   subOpts,
		Category:  req.Category,
		Tags:      slices.Clone(req.Tags),
		CreatedAt: now,
		UpdatedAt: now,
	}
	for _, tg := range req.Tags {
		if _, ok := f.tags[tg]; !ok {
			f.tags[tg] = now
		}
	}
	f.tasks[id.String()] = t
	f.order = append(f.order, id.String())
	cp := t.Clone()
	return &cp
}

func (f *fakeAPIBackend) GetTask(_ context.Context, id task.TaskID) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getTaskCalls = append(f.getTaskCalls, id)
	t, ok := f.tasks[id.String()]
	if !ok {
		return nil, engine.ErrNotFound
	}
	cp := t.Clone()
	return &cp, nil
}

func (f *fakeAPIBackend) GetPeers(_ context.Context, id task.TaskID) ([]engine.PeerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.peersErr != nil {
		return nil, f.peersErr
	}
	if _, ok := f.tasks[id.String()]; !ok {
		return nil, engine.ErrNotFound
	}
	return slices.Clone(f.peers[id.String()]), nil
}

func (f *fakeAPIBackend) GetServers(_ context.Context, id task.TaskID) ([]engine.ServerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.serversErr != nil {
		return nil, f.serversErr
	}
	if _, ok := f.tasks[id.String()]; !ok {
		return nil, engine.ErrNotFound
	}
	return slices.Clone(f.servers[id.String()]), nil
}

func (f *fakeAPIBackend) GetTrackers(_ context.Context, id task.TaskID) ([]engine.TrackerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.trackersErr != nil {
		return nil, f.trackersErr
	}
	if _, ok := f.tasks[id.String()]; !ok {
		return nil, engine.ErrNotFound
	}
	return slices.Clone(f.trackers[id.String()]), nil
}

func (f *fakeAPIBackend) Reannounce(_ context.Context, id task.TaskID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reannounceErr != nil {
		return f.reannounceErr
	}
	t, ok := f.tasks[id.String()]
	if !ok {
		return engine.ErrNotFound
	}
	if t.Protocol != task.ProtocolBitTorrent {
		return engine.ErrIllegalState
	}
	f.reannounced[id.String()] = true
	return nil
}

func (f *fakeAPIBackend) SearchTasks(_ context.Context, filter engine.TaskFilter) (engine.SearchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var matched []*task.Task
	q := strings.ToLower(strings.TrimSpace(filter.Query))
	for _, key := range f.order {
		t, ok := f.tasks[key]
		if !ok {
			continue
		}
		if len(filter.States) > 0 && !slices.Contains(filter.States, t.State) {
			continue
		}
		if len(filter.Protocols) > 0 && !slices.Contains(filter.Protocols, t.Protocol) {
			continue
		}
		if !fakeTaskMatchesTaxonomy(t, filter) {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(t.Name), q) && !strings.Contains(t.ID.String(), q) {
			continue
		}
		cp := t.Clone()
		matched = append(matched, &cp)
	}
	total := len(matched)
	if filter.Offset >= total {
		return engine.SearchResult{Items: []*task.Task{}, Total: total}, nil
	}
	matched = matched[filter.Offset:]
	if filter.Limit > 0 && len(matched) > filter.Limit {
		matched = matched[:filter.Limit]
	}
	return engine.SearchResult{Items: matched, Total: total}, nil
}

func (f *fakeAPIBackend) UpdateURIs(_ context.Context, id task.TaskID, uris []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[id.String()]
	if !ok {
		return engine.ErrNotFound
	}
	t.URIs = slices.Clone(uris)
	return nil
}

func (f *fakeAPIBackend) Pause(_ context.Context, id task.TaskID, opts engine.PauseOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[id.String()]
	if !ok {
		return engine.ErrNotFound
	}
	t.State = task.StatePaused
	f.forcePaused[id.String()] = opts.Force
	return nil
}

func (f *fakeAPIBackend) PauseAll(_ context.Context, opts engine.PauseOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pausedAllCount++
	f.pausedAllForce = opts.Force
	for _, t := range f.tasks {
		if !t.State.IsTerminal() {
			t.State = task.StatePaused
		}
	}
	return nil
}

func (f *fakeAPIBackend) Resume(_ context.Context, id task.TaskID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumeCalls = append(f.resumeCalls, id)
	t, ok := f.tasks[id.String()]
	if !ok {
		return engine.ErrNotFound
	}
	t.State = task.StatePending
	t.ErrorKind = task.ErrorNone
	t.ErrorMessage = ""
	return nil
}

func (f *fakeAPIBackend) ResumeAll(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumedAllCnt++
	for _, t := range f.tasks {
		if t.State == task.StatePaused {
			t.State = task.StatePending
		}
	}
	return nil
}

func (f *fakeAPIBackend) Recheck(_ context.Context, id task.TaskID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recheckErr != nil {
		return f.recheckErr
	}
	t, ok := f.tasks[id.String()]
	if !ok {
		return engine.ErrNotFound
	}
	if f.rechecked == nil {
		f.rechecked = make(map[string]bool)
	}
	f.rechecked[id.String()] = true
	t.State = task.StateVerifying
	return nil
}

func (f *fakeAPIBackend) FinishRecording(_ context.Context, id task.TaskID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.finishErr != nil {
		return f.finishErr
	}
	t, ok := f.tasks[id.String()]
	if !ok {
		return engine.ErrNotFound
	}
	if t.Protocol != task.ProtocolHLS || t.State != task.StateActive {
		return engine.ErrIllegalState
	}
	if f.finished == nil {
		f.finished = make(map[string]bool)
	}
	f.finished[id.String()] = true
	return nil
}

func (f *fakeAPIBackend) Remove(_ context.Context, id task.TaskID, opts engine.RemoveOptions) (engine.RemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeErr != nil {
		return f.removeResult, f.removeErr
	}
	t, ok := f.tasks[id.String()]
	if !ok {
		return engine.RemoveResult{}, engine.ErrNotFound
	}
	if opts.OnlyIfStopped && !t.State.IsTerminal() {
		return engine.RemoveResult{}, engine.ErrIllegalState
	}
	f.lastRemoveOp[id.String()] = opts
	f.forceRemoved[id.String()] = opts.Force
	f.deletedFiles[id.String()] = opts.DeleteFiles
	if opts.Purge {
		delete(f.tasks, id.String())
		f.purged[id.String()] = true
	} else {
		t.State = task.StateRemoved
	}
	return f.removeResult, nil
}

func (f *fakeAPIBackend) PurgeStopped(_ context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var purged int64
	for key, t := range f.tasks {
		if t.State.IsTerminal() {
			delete(f.tasks, key)
			f.purged[key] = true
			purged++
		}
	}
	return purged, nil
}

func (f *fakeAPIBackend) MovePosition(_ context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.tasks[id.String()]; !ok {
		return 0, engine.ErrNotFound
	}
	f.lastMovePos = pos
	f.lastMoveOrigin = origin
	if pos < 0 {
		return 0, nil
	}
	return pos, nil
}

func (f *fakeAPIBackend) MoveLocation(_ context.Context, id task.TaskID, req engine.MoveLocationRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moveLocationCalls = append(f.moveLocationCalls, fakeMoveLocationCall{id: id, req: req})
	if f.moveLocationErr != nil {
		return nil, f.moveLocationErr
	}
	t, ok := f.tasks[id.String()]
	if !ok {
		return nil, engine.ErrNotFound
	}
	dir, err := pathalg.ParseLocalDirFor(req.Dir, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidPath, err)
	}
	sameDir := t.TargetDir.IsValid() && t.TargetDir.Equal(dir)
	switch t.State {
	case task.StateFinalizing:
		return nil, fmt.Errorf("%w: cannot move location while finalizing", engine.ErrNotInterruptible)
	case task.StateVerifying, task.StateRemoved:
		return nil, fmt.Errorf("%w: cannot move location in state %s", engine.ErrIllegalState, t.State)
	case task.StateActive, task.StateResolving, task.StateSeeding:
		if !sameDir && !req.AutoResume {
			return nil, fmt.Errorf("%w: cannot move active task without auto-resume", engine.ErrIllegalState)
		}
	case task.StatePaused, task.StateError, task.StatePending, task.StateCompleted:
	default:
		return nil, fmt.Errorf("%w: cannot move location in state %s", engine.ErrIllegalState, t.State)
	}
	t.TargetDir = dir
	t.Options.Dir = algebraic.Some(dir.Raw())
	if req.Resume && (t.State == task.StateError || t.State == task.StatePaused) {
		t.State = task.StatePending
		t.ErrorKind = task.ErrorNone
		t.ErrorMessage = ""
	}
	cp := t.Clone()
	return &cp, nil
}

func (f *fakeAPIBackend) GetTaskOptions(_ context.Context, id task.TaskID) (option.TaskOptions, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[id.String()]
	if !ok {
		return option.TaskOptions{}, engine.ErrNotFound
	}
	return t.Options.Clone(), nil
}

func (f *fakeAPIBackend) GetEffectiveTaskOptions(_ context.Context, id task.TaskID) (option.EffectiveTaskOptions, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[id.String()]
	if !ok {
		return option.EffectiveTaskOptions{}, engine.ErrNotFound
	}
	var catOpts option.CategoryOptions
	if catName, has := t.Category.Get(); has {
		if cat, exists := f.categories[catName]; exists {
			catOpts = cat.Options
		}
	}
	return option.Resolve(t.Options, catOpts, option.DomainOptions{}, f.globalOpts)
}

func (f *fakeAPIBackend) PatchTaskOptions(_ context.Context, id task.TaskID, patch option.TaskOptionsPatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.tasks[id.String()]
	if !ok {
		return engine.ErrNotFound
	}
	t.Options = t.Options.ApplyPatch(patch)
	if h, has := patch.Header.Get(); has {
		f.lastHeaders[id.String()] = slices.Clone(h)
	}
	if patch.SelectFile.IsClear() {
		for i := range t.Files {
			t.Files[i].Selected = true
		}
	} else if sel, has := patch.SelectFile.Get(); has {
		for i := range t.Files {
			t.Files[i].Selected = sel.Contains(t.Files[i].Index)
		}
	}
	return nil
}

func (f *fakeAPIBackend) SetFilePriorities(_ context.Context, id task.TaskID, priorities map[int]int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setPrioErr != nil {
		return f.setPrioErr
	}
	t, ok := f.tasks[id.String()]
	if !ok {
		return engine.ErrNotFound
	}
	if t.Protocol != task.ProtocolBitTorrent {
		return engine.ErrInvalidOption
	}
	var metaPtr *task.TorrentMeta
	if len(t.MetaBlob) > 0 {
		if parsed, err := task.ParseTorrentMeta(t.MetaBlob); err == nil {
			metaPtr = &parsed
		}
	}
	updated, err := task.ApplyTaskFilePriorities(t.Files, metaPtr, priorities)
	if err != nil {
		return fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	t.Files = updated
	return nil
}

func (f *fakeAPIBackend) GlobalStat(_ context.Context) (engine.GlobalStat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.globalStat, nil
}

func (f *fakeAPIBackend) StateCounts(_ context.Context) (engine.StateCounts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stateCounts, nil
}

func (f *fakeAPIBackend) SubscribeEvents(_ context.Context) (*events.SystemSubscription, error) {
	return f.bus.Subscribe()
}

func (f *fakeAPIBackend) EnabledProtocols() []task.Protocol {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.protocols)
}

func (f *fakeAPIBackend) setEnabledProtocols(protocols []task.Protocol) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.protocols = slices.Clone(protocols)
}

func TestMapEngineError_AllSentinelsPrecedenceAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	sentinels := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"ErrNotFound", engine.ErrNotFound, http.StatusNotFound, CodeNotFound},
		{"ErrDuplicateTask", engine.ErrDuplicateTask, http.StatusConflict, CodeDuplicateTask},
		{"ErrCategoryExists", engine.ErrCategoryExists, http.StatusConflict, CodeCategoryExists},
		{"ErrInvalidURI", engine.ErrInvalidURI, http.StatusBadRequest, CodeInvalidURI},
		{"ErrInvalidPath", engine.ErrInvalidPath, http.StatusBadRequest, CodeInvalidPath},
		{"ErrInvalidOption", engine.ErrInvalidOption, http.StatusBadRequest, CodeInvalidOption},
		{"ErrInvalidTaskID", engine.ErrInvalidTaskID, http.StatusBadRequest, CodeInvalidTaskID},
		{"ErrInvalidChecksum", engine.ErrInvalidChecksum, http.StatusBadRequest, CodeInvalidChecksum},
		{"ErrInvalidConfig", engine.ErrInvalidConfig, http.StatusBadRequest, CodeInvalidConfig},
		{"ErrIllegalState", engine.ErrIllegalState, http.StatusConflict, CodeIllegalState},
		{"ErrNotInterruptible", engine.ErrNotInterruptible, http.StatusConflict, CodeNotInterruptible},
		{"ErrInsufficientSpace", engine.ErrInsufficientSpace, http.StatusInsufficientStorage, CodeInsufficientSpace},
		{"ErrPermissionDenied", engine.ErrPermissionDenied, http.StatusForbidden, CodePermissionDenied},
		{"ErrChecksumMismatch", engine.ErrChecksumMismatch, http.StatusUnprocessableEntity, CodeChecksumMismatch},
		{"ErrFileConflict", engine.ErrFileConflict, http.StatusConflict, CodeFileConflict},
		{"ErrSourceChanged", engine.ErrSourceChanged, http.StatusPreconditionFailed, CodeSourceChanged},
		{"ErrLinkExpired", engine.ErrLinkExpired, http.StatusGone, CodeLinkExpired},
		{"ErrRemoteFatal", engine.ErrRemoteFatal, http.StatusBadGateway, CodeRemoteFatal},
		{"ErrRemoteTransient", engine.ErrRemoteTransient, http.StatusServiceUnavailable, CodeRemoteTransient},
		{"ErrUnsupportedProtocol", engine.ErrUnsupportedProtocol, http.StatusUnprocessableEntity, CodeUnsupportedProtocol},
		{"ErrEngineClosed", engine.ErrEngineClosed, http.StatusServiceUnavailable, CodeEngineClosed},
	}
	if len(sentinels) != 21 {
		t.Fatalf("expected 21 sentinels, got %d", len(sentinels))
	}

	seenCodes := make(map[string]string, len(sentinels))
	for _, tc := range sentinels {
		st, code, msg := MapEngineError(tc.err)
		if st != tc.wantStatus || code != tc.wantCode {
			t.Errorf("%s: got (%d, %q, %q), want (%d, %q)", tc.name, st, code, msg, tc.wantStatus, tc.wantCode)
		}
		if st == http.StatusInternalServerError || code == CodeInternalError {
			t.Errorf("%s degraded to fallback", tc.name)
		}
		if prev, dup := seenCodes[code]; dup {
			t.Errorf("code collision between %s and %s: %q", prev, tc.name, code)
		}
		seenCodes[code] = tc.name
	}

	if st, code, msg := MapEngineError(fmt.Errorf("bad Bearer SuperSecret99: %w", ErrUnauthorized)); st != http.StatusUnauthorized || code != CodeUnauthorized || msg != CodeUnauthorized {
		t.Fatalf("ErrUnauthorized = (%d, %q, %q)", st, code, msg)
	}
	if st, code, _ := MapEngineError(errors.Join(context.Canceled, engine.ErrEngineClosed)); st != http.StatusServiceUnavailable || code != CodeEngineClosed {
		t.Fatalf("ErrEngineClosed + Canceled = (%d, %q)", st, code)
	}
	if st, code, _ := MapEngineError(errors.Join(context.DeadlineExceeded, engine.ErrEngineClosed)); st != http.StatusServiceUnavailable || code != CodeEngineClosed {
		t.Fatalf("ErrEngineClosed + DeadlineExceeded = (%d, %q)", st, code)
	}
	if _, code, _ := MapEngineError(errors.Join(engine.ErrIllegalState, engine.ErrNotInterruptible)); code != CodeNotInterruptible {
		t.Fatalf("ErrNotInterruptible precedence failed: %q", code)
	}
	if _, code, _ := MapEngineError(errors.Join(engine.ErrInvalidOption, engine.ErrInvalidChecksum)); code != CodeInvalidChecksum {
		t.Fatalf("ErrInvalidChecksum precedence failed: %q", code)
	}

	leaky := fmt.Errorf("%w: https://alice:SecretPass77@cdn.example.com/a.bin?passkey=PTSECRET88 Authorization: Bearer JWTSECRET99", engine.ErrRemoteTransient)
	_, _, msg := MapEngineError(leaky)
	for _, leaked := range []string{"SecretPass77", "PTSECRET88", "JWTSECRET99"} {
		if strings.Contains(msg, leaked) {
			t.Errorf("MapEngineError leaked %q in %q", leaked, msg)
		}
	}
}

func TestHandler_RESTEndpointsLifecycleHotSwapAndQueueOps(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	fb.globalStat = engine.GlobalStat{
		DownloadSpeed: 1024000, UploadSpeed: 512000,
		EffectiveDownloadLimit: 2048000, EffectiveUploadLimit: 1024000,
		NumActive: 2, NumWaiting: 1, NumStopped: 3, NumStoppedTotal: 5,
	}
	fb.stateCounts = engine.StateCounts{
		Pending: 1, Active: 2, Paused: 1, Completed: 2, Error: 1,
		ActiveConnections: 16, DownloadSpeed: 1024000, UploadSpeed: 512000,
	}

	h, err := newHandlerWithBackend(Config{
		EnableMetrics:   true,
		EnablePprof:     false,
		CORSAllowOrigin: "*",
		BuildVersion:    "1.0.0-test",
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	assertHealthVersionStatsAndRemovedRoutes(t, h)

	created := assertTaskCreationAndSearch(t, h)

	assertTaskMutationHotSwapAndQueueOps(t, h, fb, created.ID)
}

func assertHealthVersionStatsAndRemovedRoutes(t *testing.T, h *Handler) {
	t.Helper()
	rec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/health", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok"`) || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("GET /kakera/api/v1/health = (%d, %q)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Vary") != "" {
		t.Fatalf("wildcard CORS must not emit Vary: Origin, got %q", rec.Header().Get("Vary"))
	}
	optRec := doAPIReq(t, h, http.MethodOptions, "/kakera/api/v1/tasks", "", nil)
	if optRec.Code != http.StatusNoContent ||
		!strings.Contains(optRec.Header().Get("Access-Control-Allow-Headers"), "Authorization") ||
		strings.Contains(optRec.Header().Get("Access-Control-Allow-Headers"), "X-Kakera-Token") {
		t.Fatalf("OPTIONS preflight = (%d, %v)", optRec.Code, optRec.Header())
	}
	verRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", nil)
	var ver VersionResponse
	mustDecodeJSON(t, verRec.Body.Bytes(), &ver)
	if ver.Version != "1.0.0-test" ||
		!slices.Contains(ver.Protocols, "s3") ||
		!slices.Contains(ver.Features, "rest-v1") ||
		!slices.Contains(ver.Features, "metrics") ||
		!slices.Contains(ver.Features, "delete-files") ||
		!slices.Contains(ver.Features, "bt-file-priority") ||
		!slices.Contains(ver.Features, "recheck") ||
		!slices.Contains(ver.Features, "servers") ||
		!slices.Contains(ver.Features, "trackers") ||
		slices.Contains(ver.Features, "pprof") ||
		slices.Contains(ver.Features, "proxy-rules") {
		t.Fatalf("GET /kakera/api/v1/version = %+v", ver)
	}
	statsRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/stats", "", nil)
	var stats StatsResponse
	mustDecodeJSON(t, statsRec.Body.Bytes(), &stats)
	if stats.DownloadSpeed != 1024000 || stats.EffectiveDownloadLimit != 2048000 || stats.EffectiveUploadLimit != 1024000 ||
		stats.ActiveConnections != 16 || stats.Counts.Active != 2 || stats.NumStoppedTotal != 5 {
		t.Fatalf("GET /kakera/api/v1/stats = %+v", stats)
	}

	// Verify legacy bare /api/v1/*, /api/v2/* and removed /options, /proxy/rules, /shutdown routes all return 404.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/health"},
		{http.MethodGet, "/api/v1/tasks"},
		{http.MethodGet, "/api/v2/health"},
		{http.MethodGet, "/api/v2/tasks"},
		{http.MethodGet, "/kakera/api/v1/options"},
		{http.MethodPatch, "/kakera/api/v1/options"},
		{http.MethodGet, "/kakera/api/v1/proxy/rules"},
		{http.MethodPut, "/kakera/api/v1/proxy/rules"},
		{http.MethodPost, "/kakera/api/v1/shutdown"},
	} {
		if r := doAPIReq(t, h, tc.method, tc.path, "", nil); r.Code != http.StatusNotFound {
			t.Fatalf("removed route %s %s = %d, want 404", tc.method, tc.path, r.Code)
		}
	}
}

func assertTaskCreationAndSearch(t *testing.T, h *Handler) TaskDTO {
	t.Helper()
	addBody := `{
		"uris": ["https://cdn.example.com/archive.iso"],
		"options": {
			"dir": "/downloads",
			"out": "archive.iso",
			"header": ["X-Test: one"],
			"split": 12,
			"max_download_limit": "10M",
			"check_certificate": false,
			"bt_sequential": true
		}
	}`
	addRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks", addBody, nil)
	if addRec.Code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks = (%d, %q)", addRec.Code, addRec.Body.String())
	}
	var created TaskDTO
	mustDecodeJSON(t, addRec.Body.Bytes(), &created)
	if created.ID == "" || created.Name != "archive.iso" || created.Protocol != "http" || created.State != "pending" {
		t.Fatalf("created TaskDTO = %+v", created)
	}

	// Verify paused:true creates task directly in paused state.
	pausedRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks", `{"uris":["https://cdn.example.com/p.bin"],"paused":true}`, nil)
	if pausedRec.Code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks (paused) = (%d, %q)", pausedRec.Code, pausedRec.Body.String())
	}
	var pausedTask TaskDTO
	mustDecodeJSON(t, pausedRec.Body.Bytes(), &pausedTask)
	if pausedTask.State != "paused" {
		t.Fatalf("paused task state = %q, want paused", pausedTask.State)
	}

	torB64 := base64.StdEncoding.EncodeToString([]byte("d8:announce19:http://t.local/test4:infod4:name4:testee"))
	torRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/torrent",
		fmt.Sprintf(`{"torrent_base64":%q,"options":{"bt_sequential":true}}`, torB64), nil)
	if torRec.Code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks/torrent = (%d, %q)", torRec.Code, torRec.Body.String())
	}
	var torTask TaskDTO
	mustDecodeJSON(t, torRec.Body.Bytes(), &torTask)
	if torTask.Protocol != "bt" || torTask.InfoHash == "" {
		t.Fatalf("created torrent TaskDTO = %+v", torTask)
	}

	listRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks?q=archive&state=pending&protocol=http&offset=0&limit=10", "", nil)
	var listResp TaskListResponse
	mustDecodeJSON(t, listRec.Body.Bytes(), &listResp)
	if listResp.Total != 1 || len(listResp.Items) != 1 || listResp.Items[0].ID != created.ID {
		t.Fatalf("GET /kakera/api/v1/tasks = %+v", listResp)
	}
	getRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+created.ID, "", nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/tasks/{id} = %d", getRec.Code)
	}
	return created
}

func assertTaskMutationHotSwapAndQueueOps(t *testing.T, h *Handler, fb *fakeAPIBackend, id string) {
	t.Helper()
	patchRec := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/tasks/"+id+"/options", `{"split":24,"bt_sequential":false}`, nil)
	if patchRec.Code != http.StatusOK || !strings.Contains(patchRec.Body.String(), `"bt_sequential":false`) {
		t.Fatalf("PATCH task options = (%d, %q)", patchRec.Code, patchRec.Body.String())
	}

	// Hotswap uses "header" (not "headers").
	badHS := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+id+"/hotswap", `{"uris":["https://mirror2.example.com/a"],"headers":["X: 1"]}`, nil)
	assertAPIError(t, badHS, http.StatusBadRequest, CodeBadRequest)

	hsRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+id+"/hotswap",
		`{"uris":["https://mirror2.example.com/archive.iso"],"header":["Authorization: Bearer FreshToken"]}`, nil)
	if hsRec.Code != http.StatusOK {
		t.Fatalf("POST hotswap = (%d, %q)", hsRec.Code, hsRec.Body.String())
	}
	var hsTask TaskDTO
	mustDecodeJSON(t, hsRec.Body.Bytes(), &hsTask)
	if !slices.Equal(hsTask.URIs, []string{"https://mirror2.example.com/archive.iso"}) {
		t.Fatalf("hotswap URIs = %v", hsTask.URIs)
	}
	if !slices.Equal(fb.lastHeaders[id], []string{"Authorization: Bearer FreshToken"}) {
		t.Fatalf("hotswap header not updated via PatchTaskOptions: %v", fb.lastHeaders[id])
	}

	// Move position endpoint.
	for _, tc := range []struct {
		body       string
		wantPos    int
		wantOrigin engine.QueueMoveOrigin
	}{
		{`{"pos":0,"origin":"start"}`, 0, engine.QueueStart},
		{`{"pos":2,"origin":"current"}`, 2, engine.QueueCurrent},
		{`{"pos":1,"origin":"end"}`, 1, engine.QueueEnd},
	} {
		mvRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+id+"/position", tc.body, nil)
		if mvRec.Code != http.StatusOK {
			t.Fatalf("POST position (%s) = (%d, %q)", tc.body, mvRec.Code, mvRec.Body.String())
		}
		var mvResp MoveTaskPositionResponse
		mustDecodeJSON(t, mvRec.Body.Bytes(), &mvResp)
		if mvResp.TaskID != id || mvResp.Position != tc.wantPos || fb.lastMoveOrigin != tc.wantOrigin {
			t.Fatalf("position response = %+v origin=%v", mvResp, fb.lastMoveOrigin)
		}
	}
	assertAPIError(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+id+"/position", `{"origin":"start"}`, nil), http.StatusBadRequest, CodeBadRequest)
	assertAPIError(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+id+"/position", `{"pos":0,"origin":"bogus"}`, nil), http.StatusBadRequest, CodeInvalidOption)

	// Pause, PauseAll, Resume, ResumeAll, PurgeStopped.
	if r := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+id+"/pause?force=true", "", nil); r.Code != http.StatusOK || !fb.forcePaused[id] {
		t.Fatalf("POST pause?force=true = (%d, force=%v)", r.Code, fb.forcePaused[id])
	}
	if r := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/pause-all?force=true", "", nil); r.Code != http.StatusOK || fb.pausedAllCount != 1 || !fb.pausedAllForce {
		t.Fatalf("POST pause-all?force=true = (%d, count=%d, force=%v)", r.Code, fb.pausedAllCount, fb.pausedAllForce)
	}
	if r := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+id+"/resume", "", nil); r.Code != http.StatusOK {
		t.Fatalf("POST resume = %d", r.Code)
	}
	if r := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/resume-all", "", nil); r.Code != http.StatusOK || fb.resumedAllCnt != 1 {
		t.Fatalf("POST resume-all = (%d, count=%d)", r.Code, fb.resumedAllCnt)
	}
	if r := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/tasks/"+id+"?force=true&purge=true", "", nil); r.Code != http.StatusOK || !fb.forceRemoved[id] || !fb.purged[id] {
		t.Fatalf("DELETE ?force=true&purge=true = (%d, force=%v, purged=%v)", r.Code, fb.forceRemoved[id], fb.purged[id])
	}

	// Mark remaining stopped tasks and purge via POST /kakera/api/v1/tasks/purge-stopped.
	stoppedTask := createTestHTTP(t, h, "done.iso")
	fb.mu.Lock()
	fb.tasks[stoppedTask.ID].State = task.StateCompleted
	fb.mu.Unlock()
	purgeRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/purge-stopped", "", nil)
	if purgeRec.Code != http.StatusOK {
		t.Fatalf("POST purge-stopped = (%d, %q)", purgeRec.Code, purgeRec.Body.String())
	}
	var purgeResp PurgeStoppedResponse
	mustDecodeJSON(t, purgeRec.Body.Bytes(), &purgeResp)
	if purgeResp.Status != "ok" || purgeResp.Purged != 1 {
		t.Fatalf("purge-stopped response = %+v, want purged=1", purgeResp)
	}
}

func createTestHTTP(t *testing.T, h *Handler, name string) TaskDTO {
	t.Helper()
	addBody := fmt.Sprintf(`{"uris":["https://cdn.example.com/%s"],"options":{"dir":"/downloads","out":%q}}`, name, name)
	addRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks", addBody, nil)
	if addRec.Code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks = (%d, %q)", addRec.Code, addRec.Body.String())
	}
	var created TaskDTO
	mustDecodeJSON(t, addRec.Body.Bytes(), &created)
	return created
}

func TestHandler_DeleteTaskOptions(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()
	t1 := createTestHTTP(t, h, "one.iso")
	t2 := createTestHTTP(t, h, "two.iso")
	t3 := createTestHTTP(t, h, "three.iso")
	t4 := createTestHTTP(t, h, "four.iso")

	if r := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/tasks/"+t1.ID+"?delete_files=maybe", "", nil); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid delete_files = (%d, %q), want 400", r.Code, r.Body.String())
	}
	if r := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/tasks/"+t1.ID+"?only_if_stopped=maybe", "", nil); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid only_if_stopped = (%d, %q), want 400", r.Code, r.Body.String())
	}

	// only_if_stopped=true on non-terminal task returns 409 Conflict.
	assertAPIError(t, doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/tasks/"+t4.ID+"?only_if_stopped=true&purge=true", "", nil),
		http.StatusConflict, CodeIllegalState)
	fb.mu.Lock()
	fb.tasks[t4.ID].State = task.StateCompleted
	fb.mu.Unlock()
	rOnlyStopped := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/tasks/"+t4.ID+"?only_if_stopped=true&purge=true", "", nil)
	if rOnlyStopped.Code != http.StatusOK || !fb.lastRemoveOp[t4.ID].OnlyIfStopped || !fb.purged[t4.ID] {
		t.Fatalf("only_if_stopped=true on stopped task = (%d, opts=%+v)", rOnlyStopped.Code, fb.lastRemoveOp[t4.ID])
	}

	rFalse := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/tasks/"+t1.ID+"?delete_files=false", "", nil)
	if rFalse.Code != http.StatusOK {
		t.Fatalf("delete_files=false = (%d, %q)", rFalse.Code, rFalse.Body.String())
	}
	if strings.Contains(rFalse.Body.String(), "deleted_files") || strings.Contains(rFalse.Body.String(), "warnings") {
		t.Fatalf("expected omitempty on default delete response, got %q", rFalse.Body.String())
	}
	if got := fb.lastRemoveOp[t1.ID]; got.DeleteFiles || got.Force || got.Purge || got.OnlyIfStopped {
		t.Fatalf("t1 opts = %+v, want all false", got)
	}

	fb.removeResult = engine.RemoveResult{
		DeletedFiles: []string{"/downloads/a.iso"},
		Warnings:     []string{"/downloads/b.iso: permission denied https://u:pw123@example.com/x?token=tok99"},
	}
	rForce := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/tasks/"+t2.ID+"?force=true&delete_files=true", "", nil)
	if rForce.Code != http.StatusOK {
		t.Fatalf("force+delete_files = (%d, %q)", rForce.Code, rForce.Body.String())
	}
	var resp DeleteTaskResponse
	mustDecodeJSON(t, rForce.Body.Bytes(), &resp)
	if resp.Status != "ok" || !slices.Equal(resp.DeletedFiles, []string{"/downloads/a.iso"}) || len(resp.Warnings) != 1 {
		t.Fatalf("unexpected DeleteTaskResponse: %+v", resp)
	}
	if strings.Contains(resp.Warnings[0], "pw123") || strings.Contains(resp.Warnings[0], "tok99") {
		t.Fatalf("expected redacted warning in API response, got %q", resp.Warnings[0])
	}
	if got := fb.lastRemoveOp[t2.ID]; !got.Force || !got.DeleteFiles || got.Purge {
		t.Fatalf("t2 opts = %+v, want force=true delete_files=true purge=false", got)
	}

	rPurge := doAPIReq(t, h, http.MethodDelete, "/kakera/api/v1/tasks/"+t3.ID+"?purge=true&delete_files=true", "", nil)
	if rPurge.Code != http.StatusOK || !fb.purged[t3.ID] || !fb.deletedFiles[t3.ID] {
		t.Fatalf("purge+delete_files = (%d, purged=%v, deleted=%v)", rPurge.Code, fb.purged[t3.ID], fb.deletedFiles[t3.ID])
	}
	if got := fb.lastRemoveOp[t3.ID]; got.Force || !got.Purge || !got.DeleteFiles {
		t.Fatalf("t3 opts = %+v, want force=false purge=true delete_files=true", got)
	}
}

func TestHandler_FailClosedAuthPprofAndMetrics(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	fb.stateCounts = engine.StateCounts{
		Pending: 1, Resolving: 1, Active: 3, Paused: 2, Verifying: 1,
		Finalizing: 1, Seeding: 2, Completed: 4, Error: 1, Removed: 1,
		ActiveConnections: 24, DownloadSpeed: 5000000, UploadSpeed: 1000000,
	}

	sec := secret.New("top-secret-api-token")
	h, err := newHandlerWithBackend(Config{
		Secret:             sec,
		EnableMetrics:      true,
		MetricsRequireAuth: true,
		EnablePprof:        false,
		DiskMetricsFunc: func() DiskMetricsSnapshot {
			return DiskMetricsSnapshot{
				WritesTotal:                12,
				BytesWrittenTotal:          6 << 20,
				WriteErrorsTotal:           1,
				WriteLatencySumSeconds:     0.125,
				LatencyBucketBoundsSeconds: []float64{0.001, 0.01, 0.1},
				LatencyBucketCounts:        []uint64{4, 10, 12},
				BufferInFlightBytes:        1 << 20,
				BufferPeakBytes:            4 << 20,
				BufferLimitBytes:           64 << 20,
				BufferWaiters:              2,
			}
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	assertAuthBoundaries(t, h)
	bearerHdr := map[string]string{"Authorization": "Bearer top-secret-api-token"}

	assertPrometheusMetrics(t, h, bearerHdr)

	assertShutdownClearsSecretAndFailClosed(t, h)

	assertOptInPprofAuth(t, fb)
}

func assertAuthBoundaries(t *testing.T, h *Handler) {
	t.Helper()
	if r := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/health", "", nil); r.Code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/health without auth = %d, want 200", r.Code)
	}
	authPaths := []string{
		"/api/v1/health",
		"/api/v1/tasks",
		"/kakera/api/v1/version",
		"/kakera/api/v1/stats",
		"/kakera/api/v1/tasks",
		"/kakera/api/v1/events",
		"/metrics",
		"/debug/pprof/",
	}
	for _, path := range authPaths {
		if r := doAPIReq(t, h, http.MethodGet, path, "", nil); r.Code != http.StatusUnauthorized {
			t.Fatalf("unauthed GET %s = %d, want 401", path, r.Code)
		}
		if r := doAPIReq(t, h, http.MethodGet, path, "", map[string]string{"Authorization": "Bearer wrong-token"}); r.Code != http.StatusUnauthorized {
			t.Fatalf("wrong Bearer GET %s = %d, want 401", path, r.Code)
		}
		if r := doAPIReq(t, h, http.MethodGet, path, "", map[string]string{"X-Kakera-Token": "top-secret-api-token"}); r.Code != http.StatusUnauthorized {
			t.Fatalf("legacy X-Kakera-Token GET %s = %d, want 401", path, r.Code)
		}
	}
	bearerHdr := map[string]string{"Authorization": "Bearer top-secret-api-token"}
	if r := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", bearerHdr); r.Code != http.StatusOK {
		t.Fatalf("Bearer GET /kakera/api/v1/version = %d, want 200", r.Code)
	}
	for _, p := range []string{"/api/v1/health", "/api/v1/tasks", "/debug/pprof/", "/debug/pprof/cmdline", "/debug/pprof/symbol"} {
		if r := doAPIReq(t, h, http.MethodGet, p, "", bearerHdr); r.Code != http.StatusNotFound {
			t.Fatalf("unavailable route GET %s = %d, want 404", p, r.Code)
		}
	}
}

func assertPrometheusMetrics(t *testing.T, h *Handler, hdr map[string]string) {
	t.Helper()
	mRec := doAPIReq(t, h, http.MethodGet, "/metrics", "", hdr)
	if mRec.Code != http.StatusOK || !strings.HasPrefix(mRec.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("GET /metrics = (%d, %q)", mRec.Code, mRec.Header().Get("Content-Type"))
	}
	body := mRec.Body.String()
	wantLines := []string{
		"kakera_download_speed_bytes_per_second 5000000",
		"kakera_upload_speed_bytes_per_second 1000000",
		"kakera_active_connections 24",
		`kakera_tasks_by_state{state="pending"} 1`,
		`kakera_tasks_by_state{state="active"} 3`,
		`kakera_tasks_by_state{state="completed"} 4`,
		"kakera_disk_buffer_in_flight_bytes 1048576",
		"kakera_disk_buffer_peak_bytes 4194304",
		"kakera_disk_buffer_limit_bytes 67108864",
		"kakera_disk_buffer_waiters 2",
		"kakera_disk_writes_total 12",
		"kakera_disk_bytes_written_total 6291456",
		"kakera_disk_write_errors_total 1",
		`kakera_disk_write_latency_seconds_bucket{le="0.001"} 4`,
		`kakera_disk_write_latency_seconds_bucket{le="0.01"} 10`,
		`kakera_disk_write_latency_seconds_bucket{le="0.1"} 12`,
		`kakera_disk_write_latency_seconds_bucket{le="+Inf"} 12`,
		"kakera_disk_write_latency_seconds_sum 0.125",
		"kakera_disk_write_latency_seconds_count 12",
		"kakera_goroutines ",
		"kakera_memory_alloc_bytes ",
		"kakera_memory_sys_bytes ",
	}
	for _, want := range wantLines {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing %q\nfull body:\n%s", want, body)
		}
	}
}

func assertShutdownClearsSecretAndFailClosed(t *testing.T, h *Handler) {
	t.Helper()
	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	h.secretMu.RLock()
	cleared := !h.secret.IsValid()
	hasSecret := h.hasSecret
	h.secretMu.RUnlock()
	if !cleared || !hasSecret {
		t.Fatalf("Shutdown must clear h.secret while preserving hasSecret=true (cleared=%v hasSecret=%v)", cleared, hasSecret)
	}
	if err := h.verifySecretCandidate("top-secret-api-token"); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("verifySecretCandidate after Shutdown = %v, want ErrUnauthorized", err)
	}
	if r := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/health", "", nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed Handler returned %d, want 503", r.Code)
	}
	var zero Handler
	if zero.IsValid() {
		t.Fatal("zero Handler must report IsValid() == false")
	}
	if r := doAPIReq(t, &zero, http.MethodGet, "/kakera/api/v1/health", "", nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("zero Handler returned %d, want 503", r.Code)
	}
}

func assertOptInPprofAuth(t *testing.T, fb *fakeAPIBackend) {
	t.Helper()
	pprofSec := secret.New("pprof-secret")
	hPprof, err := newHandlerWithBackend(Config{
		Secret:      pprofSec,
		EnablePprof: true,
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend(pprof): %v", err)
	}
	defer func() { _ = hPprof.Shutdown(context.Background()) }()

	if r := doAPIReq(t, hPprof, http.MethodGet, "/debug/pprof/", "", nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthed pprof = %d, want 401", r.Code)
	}
	if r := doAPIReq(t, hPprof, http.MethodGet, "/debug/pprof/", "", map[string]string{"Authorization": "Bearer pprof-secret"}); r.Code != http.StatusOK {
		t.Fatalf("authed pprof index = %d, want 200", r.Code)
	}
	if r := doAPIReq(t, hPprof, http.MethodGet, "/debug/pprof/cmdline", "", map[string]string{"Authorization": "Bearer pprof-secret"}); r.Code != http.StatusOK {
		t.Fatalf("authed pprof cmdline = %d, want 200", r.Code)
	}
}

func TestHandler_SSEStreamingKeepaliveDropAndShutdownDrain(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{
		SSEKeepaliveInterval: algebraic.FromStdDuration(40 * time.Millisecond),
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	ts := httptest.NewServer(h)
	defer ts.Close()

	reqCtx, cancelReq := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelReq()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/kakera/api/v1/events", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("GET /kakera/api/v1/events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("SSE response = (%d, %q)", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != ": connected" {
		t.Fatalf("first SSE line = (%q, %v), want : connected", line, err)
	}
	_, _ = reader.ReadString('\n')

	taskID, _ := task.ParseTaskID("0123456789abcdef")
	assertSSEV1EventFrames(t, fb.bus, reader, taskID)

	keepalive := readSSEFrame(t, reader)
	if !strings.Contains(keepalive, ": keepalive") {
		t.Fatalf("expected keepalive frame, got:\n%s", keepalive)
	}

	for i := uint64(6); i <= 30; i++ {
		m, _ := events.NewEventMeta(i, time.Date(2026, 12, 13, 12, 0, 2, 0, time.UTC))
		ev, _ := events.NewTaskCompleted(m, taskID)
		_ = fb.bus.Publish(ev)
	}
	sawDropped := false
	for range 35 {
		frame := readSSEFrame(t, reader)
		if strings.Contains(frame, "event: dropped") {
			sawDropped = true
			break
		}
	}
	if !sawDropped {
		t.Fatal("expected event: dropped SSE frame after buffer overflow")
	}

	shutDone := make(chan error, 1)
	err = conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		return n.Go(func(context.Context) error {
			shutDone <- h.Shutdown(context.Background())
			return nil
		})
	})
	if err != nil {
		t.Fatalf("conc.RunWait: %v", err)
	}
	if shutErr := <-shutDone; shutErr != nil {
		t.Fatalf("Handler.Shutdown: %v", shutErr)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
}

func assertSSEV1EventFrames(t *testing.T, bus *events.SystemBus, reader *bufio.Reader, taskID task.TaskID) {
	t.Helper()
	baseAt := time.Date(2026, 12, 13, 12, 0, 1, 0, time.UTC)

	meta1, _ := events.NewEventMeta(1, baseAt)
	ev1, _ := events.NewTaskAdded(meta1, taskID, task.ProtocolHTTP)
	if err := bus.Publish(ev1); err != nil {
		t.Fatalf("Publish(ev1): %v", err)
	}
	frame1 := readSSEFrame(t, reader)
	if !strings.Contains(frame1, "event: task_added") || !strings.Contains(frame1, `"task_id":"0123456789abcdef"`) {
		t.Fatalf("unexpected SSE frame1:\n%s", frame1)
	}

	meta2, _ := events.NewEventMeta(2, baseAt.Add(time.Second))
	evProg, _ := events.NewTaskProgressUpdated(meta2, taskID, events.ProgressSnapshot{
		TotalLength: 1000, CompletedLength: 400, UploadedLength: 50,
		DownloadSpeed: 200, UploadSpeed: 25, Connections: 4, NumSeeders: 2,
	})
	_ = bus.Publish(evProg)
	frameProg := readSSEFrame(t, reader)
	if !strings.Contains(frameProg, "event: task_progress_updated") ||
		!strings.Contains(frameProg, `"progress":{"total_length":1000,"completed_length":400,"uploaded_length":50}`) ||
		!strings.Contains(frameProg, `"metrics":{"download_speed":200,"upload_speed":25,"connections":4,"num_seeders":2}`) {
		t.Fatalf("unexpected SSE progress frame:\n%s", frameProg)
	}

	meta3, _ := events.NewEventMeta(3, baseAt.Add(2*time.Second))
	evErr, _ := events.NewTaskErrored(meta3, taskID, task.ErrorRemoteFatal, "HTTP 404")
	_ = bus.Publish(evErr)
	frameErr := readSSEFrame(t, reader)
	if !strings.Contains(frameErr, "event: task_errored") || !strings.Contains(frameErr, `"error_kind":"remote_fatal"`) {
		t.Fatalf("unexpected SSE errored frame:\n%s", frameErr)
	}

	meta4, _ := events.NewEventMeta(4, baseAt.Add(3*time.Second))
	evCfg, _ := events.NewGlobalConfigChanged(meta4, []string{"log.level", "download.split"})
	_ = bus.Publish(evCfg)
	frameCfg := readSSEFrame(t, reader)
	if !strings.Contains(frameCfg, "event: global_config_changed") || !strings.Contains(frameCfg, `"keys":["download.split","log.level"]`) {
		t.Fatalf("unexpected SSE config frame:\n%s", frameCfg)
	}

	meta5, _ := events.NewEventMeta(5, baseAt.Add(4*time.Second))
	evStat, _ := events.NewGlobalStatUpdated(meta5, events.GlobalStat{
		DownloadSpeed: 500, UploadSpeed: 100, EffectiveDownloadLimit: 1000, EffectiveUploadLimit: 250, NumActive: 1,
	})
	_ = bus.Publish(evStat)
	frameStat := readSSEFrame(t, reader)
	if !strings.Contains(frameStat, "event: global_stat_updated") ||
		!strings.Contains(frameStat, `"effective_download_limit":1000`) ||
		!strings.Contains(frameStat, `"effective_upload_limit":250`) {
		t.Fatalf("unexpected SSE stat frame:\n%s", frameStat)
	}
}

type stalledSSEResponseWriter struct {
	header        http.Header
	stallOnWrite  int
	connectedOnce sync.Once
	connectedCh   chan struct{}
	unblockCh     chan struct{}

	mu               sync.Mutex
	status           int
	writes           int
	writeDeadline    time.Time
	nonZeroDeadlines int
	clearedDeadlines int
}

func newStalledSSEResponseWriter(stallOnWrite int) *stalledSSEResponseWriter {
	return &stalledSSEResponseWriter{
		header:       make(http.Header),
		stallOnWrite: stallOnWrite,
		connectedCh:  make(chan struct{}),
		unblockCh:    make(chan struct{}),
	}
}

func (w *stalledSSEResponseWriter) Header() http.Header { return w.header }

func (w *stalledSSEResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	w.status = code
	w.mu.Unlock()
}

func (w *stalledSSEResponseWriter) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	w.writeDeadline = deadline
	if deadline.IsZero() {
		w.clearedDeadlines++
	} else {
		w.nonZeroDeadlines++
	}
	w.mu.Unlock()
	return nil
}

func (w *stalledSSEResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes++
	writeNum := w.writes
	deadline := w.writeDeadline
	w.mu.Unlock()

	if writeNum < w.stallOnWrite {
		return len(p), nil
	}
	if deadline.IsZero() {
		<-w.unblockCh
		return 0, errors.New("stalled writer observed zero write deadline")
	}
	wait := time.Until(deadline)
	if wait <= 0 {
		return 0, context.DeadlineExceeded
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return 0, context.DeadlineExceeded
	case <-w.unblockCh:
		return 0, errors.New("stalled writer unblocked by cleanup")
	}
}

func (w *stalledSSEResponseWriter) Flush() {
	w.mu.Lock()
	writes := w.writes
	w.mu.Unlock()
	if writes == 1 {
		w.connectedOnce.Do(func() { close(w.connectedCh) })
	}
}

func (w *stalledSSEResponseWriter) deadlineCounts() (nonZero, cleared int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.nonZeroDeadlines, w.clearedDeadlines
}

func TestHandler_SSEStalledWriterFailsWithinWriteTimeoutAndReleasesSubscription(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	if _, err := newHandlerWithBackend(Config{
		SSEWriteTimeout: algebraic.FromStdDuration(-time.Millisecond),
	}, fb); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("negative SSEWriteTimeout = %v, want ErrInvalidConfig", err)
	}

	const writeTimeout = 60 * time.Millisecond
	h, err := newHandlerWithBackend(Config{
		SSEKeepaliveInterval: algebraic.FromStdDuration(5 * time.Second),
		SSEWriteTimeout:      algebraic.FromStdDuration(writeTimeout),
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	sw := newStalledSSEResponseWriter(2)
	defer close(sw.unblockCh)

	req := httptest.NewRequest(http.MethodGet, "/kakera/api/v1/events", nil)
	serveDone := make(chan struct{})
	runErr := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			defer close(serveDone)
			h.ServeHTTP(sw, req)
			return nil
		}); err != nil {
			return err
		}
		return driveStalledSSEVerification(t, ctx, fb, h, sw, serveDone)
	})
	if runErr != nil {
		t.Fatalf("conc.RunWait: %v", runErr)
	}
}

func driveStalledSSEVerification(
	t *testing.T,
	ctx context.Context,
	fb *fakeAPIBackend,
	h *Handler,
	sw *stalledSSEResponseWriter,
	serveDone <-chan struct{},
) error {
	t.Helper()
	if err := waitSignalWithin(ctx, sw.connectedCh, 2*time.Second); err != nil {
		return fmt.Errorf("wait initial SSE connect: %w", err)
	}
	if got := fb.bus.Stats().ActiveSubscribers; got != 1 {
		return fmt.Errorf("ActiveSubscribers while connected = %d, want 1", got)
	}

	taskID, _ := task.ParseTaskID("0123456789abcdef")
	meta, _ := events.NewEventMeta(1, time.Date(2026, 12, 13, 12, 0, 1, 0, time.UTC))
	ev, _ := events.NewTaskAdded(meta, taskID, task.ProtocolHTTP)

	start := time.Now()
	if err := fb.bus.Publish(ev); err != nil {
		return fmt.Errorf("Publish: %w", err)
	}
	if err := waitSignalWithin(ctx, serveDone, time.Second); err != nil {
		return fmt.Errorf("stalled SSE handler did not exit within write timeout: %w", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		return fmt.Errorf("stalled SSE handler took %v, expected prompt failure near SSEWriteTimeout", elapsed)
	}
	if got := fb.bus.Stats().ActiveSubscribers; got != 0 {
		return fmt.Errorf("ActiveSubscribers after stalled SSE failure = %d, want 0", got)
	}
	nonZero, cleared := sw.deadlineCounts()
	if nonZero < 2 || cleared < 2 {
		return fmt.Errorf("SetWriteDeadline counts = (nonZero=%d, cleared=%d), want >= 2 each", nonZero, cleared)
	}

	shutCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err := h.Shutdown(shutCtx); err != nil {
		return fmt.Errorf("Shutdown after stalled SSE release: %w", err)
	}
	return nil
}

func waitSignalWithin(ctx context.Context, ch <-chan struct{}, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ch:
		return nil
	case <-timer.C:
		return context.DeadlineExceeded
	case <-ctx.Done():
		return ctx.Err()
	}
}

func readSSEFrame(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	var sb strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("readSSEFrame error: %v (partial=%q)", err, sb.String())
		}
		if line == "\n" || line == "\r\n" {
			if sb.Len() > 0 {
				return sb.String()
			}
			continue
		}
		sb.WriteString(line)
	}
}

func doAPIReq(t *testing.T, h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var bodyReader io.Reader
	if body != "" {
		bodyReader = bytes.NewBufferString(body)
	}
	req := httptest.NewRequest(method, path, bodyReader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func mustDecodeJSON(t *testing.T, raw []byte, dst any) {
	t.Helper()
	if err := jsonv2.Unmarshal(raw, dst); err != nil {
		t.Fatalf("jsonv2.Unmarshal(%s): %v", string(raw), err)
	}
}

func TestHandler_UpdateRuntimeTogglesAndRouteMethods(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{
		EnableMetrics: true,
		EnablePprof:   false,
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	assertMetricsAndPprofStatus := func(wantMetrics, wantPprof int) {
		t.Helper()
		if r := doAPIReq(t, h, http.MethodGet, "/metrics", "", nil); r.Code != wantMetrics {
			t.Fatalf("GET /metrics = %d, want %d", r.Code, wantMetrics)
		}
		if r := doAPIReq(t, h, http.MethodHead, "/metrics", "", nil); r.Code != wantMetrics {
			t.Fatalf("HEAD /metrics = %d, want %d", r.Code, wantMetrics)
		}
		if r := doAPIReq(t, h, http.MethodPost, "/metrics", "", nil); r.Code != http.StatusNotFound {
			t.Fatalf("POST /metrics = %d, want 404 (metrics status=%d)", r.Code, wantMetrics)
		}
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/debug/pprof/"},
			{http.MethodGet, "/debug/pprof"},
			{http.MethodGet, "/debug/pprof/cmdline"},
			{http.MethodGet, "/debug/pprof/symbol"},
			{http.MethodPost, "/debug/pprof/symbol"},
		} {
			if r := doAPIReq(t, h, tc.method, tc.path, "", nil); r.Code != wantPprof {
				t.Fatalf("%s %s = %d, want %d", tc.method, tc.path, r.Code, wantPprof)
			}
		}
		if r := doAPIReq(t, h, http.MethodPost, "/debug/pprof/cmdline", "", nil); r.Code != http.StatusNotFound {
			t.Fatalf("POST /debug/pprof/cmdline = %d, want 404", r.Code)
		}
		if wantPprof == http.StatusNotFound {
			for _, path := range []string{"/debug/pprof/profile", "/debug/pprof/trace"} {
				if r := doAPIReq(t, h, http.MethodGet, path, "", nil); r.Code != http.StatusNotFound {
					t.Fatalf("disabled GET %s = %d, want 404", path, r.Code)
				}
			}
		}
	}

	assertMetricsAndPprofStatus(http.StatusOK, http.StatusNotFound)

	if err := h.UpdateRuntime(RuntimeUpdate{EnableMetrics: false, EnablePprof: true}); err != nil {
		t.Fatalf("UpdateRuntime(metrics=off, pprof=on): %v", err)
	}
	assertMetricsAndPprofStatus(http.StatusNotFound, http.StatusOK)

	if err := h.UpdateRuntime(RuntimeUpdate{EnableMetrics: true, EnablePprof: false}); err != nil {
		t.Fatalf("UpdateRuntime(metrics=on, pprof=off): %v", err)
	}
	assertMetricsAndPprofStatus(http.StatusOK, http.StatusNotFound)
}

func TestHandler_UpdateRuntimeCORSAndSecretRotation(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{EnableMetrics: true}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	assertCORSState(t, h, "")
	if r := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", nil); r.Code != http.StatusOK {
		t.Fatalf("initial unauthed GET /kakera/api/v1/version = %d, want 200", r.Code)
	}

	if err := h.UpdateRuntime(RuntimeUpdate{
		CORSAllowOrigin: "  https://ui.example.com  ",
		EnableMetrics:   true,
		Secret:          secret.New("secret-1"),
	}); err != nil {
		t.Fatalf("UpdateRuntime(secret-1): %v", err)
	}
	assertCORSState(t, h, "https://ui.example.com")
	if r := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", nil); r.Code != http.StatusUnauthorized {
		t.Fatalf("unauthed with secret-1 = %d, want 401", r.Code)
	}
	if r := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", map[string]string{"Authorization": "Bearer secret-1"}); r.Code != http.StatusOK {
		t.Fatalf("Bearer secret-1 = %d, want 200", r.Code)
	}
	if r := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", map[string]string{"X-Kakera-Token": "secret-1"}); r.Code != http.StatusUnauthorized {
		t.Fatalf("legacy X-Kakera-Token secret-1 = %d, want 401", r.Code)
	}

	if err := h.UpdateRuntime(RuntimeUpdate{
		CORSAllowOrigin: "*",
		EnableMetrics:   true,
		Secret:          secret.New("secret-2"),
	}); err != nil {
		t.Fatalf("UpdateRuntime(secret-2): %v", err)
	}
	assertCORSState(t, h, "*")
	if r := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", map[string]string{"Authorization": "Bearer secret-1"}); r.Code != http.StatusUnauthorized {
		t.Fatalf("stale secret-1 after rotation = %d, want 401", r.Code)
	}
	if r := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", map[string]string{"Authorization": "Bearer secret-2"}); r.Code != http.StatusOK {
		t.Fatalf("Bearer secret-2 after rotation = %d, want 200", r.Code)
	}

	if err := h.UpdateRuntime(RuntimeUpdate{
		CORSAllowOrigin: "   ",
		EnableMetrics:   true,
		Secret:          secret.None(),
	}); err != nil {
		t.Fatalf("UpdateRuntime(clear): %v", err)
	}
	assertCORSState(t, h, "")
	if r := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", nil); r.Code != http.StatusOK {
		t.Fatalf("unauthed after clearing secret = %d, want 200", r.Code)
	}
}

func assertCORSState(t *testing.T, h *Handler, wantOrigin string) {
	t.Helper()
	getRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/health", "", nil)
	if got := getRec.Header().Get("Access-Control-Allow-Origin"); got != wantOrigin {
		t.Fatalf("GET Access-Control-Allow-Origin = %q, want %q", got, wantOrigin)
	}
	wantVary := wantOrigin != "" && wantOrigin != "*"
	if gotVary := getRec.Header().Get("Vary") == "Origin"; gotVary != wantVary {
		t.Fatalf("GET Vary = %q, want Origin=%v for origin %q", getRec.Header().Get("Vary"), wantVary, wantOrigin)
	}
	optRec := doAPIReq(t, h, http.MethodOptions, "/kakera/api/v1/tasks", "", nil)
	if optRec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS status = %d, want 204", optRec.Code)
	}
	if got := optRec.Header().Get("Access-Control-Allow-Origin"); got != wantOrigin {
		t.Fatalf("OPTIONS Access-Control-Allow-Origin = %q, want %q", got, wantOrigin)
	}
	hasMethods := optRec.Header().Get("Access-Control-Allow-Methods") != ""
	hasHeaders := optRec.Header().Get("Access-Control-Allow-Headers") != ""
	wantPreflight := wantOrigin != ""
	if hasMethods != wantPreflight || hasHeaders != wantPreflight {
		t.Fatalf("OPTIONS preflight headers mismatch: origin=%q methods=%v headers=%v", wantOrigin, hasMethods, hasHeaders)
	}
	if strings.Contains(optRec.Header().Get("Access-Control-Allow-Headers"), "X-Kakera-Token") {
		t.Fatalf("OPTIONS Access-Control-Allow-Headers unexpectedly allows legacy header: %q", optRec.Header().Get("Access-Control-Allow-Headers"))
	}
}

func TestHandler_UpdateRuntimeValidationAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilH *Handler
	if err := nilH.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("nil.UpdateRuntime = %v, want ErrHandlerInvalid", err)
	}
	var zeroH Handler
	if err := zeroH.UpdateRuntime(RuntimeUpdate{}); !errors.Is(err, ErrHandlerInvalid) {
		t.Fatalf("zero.UpdateRuntime = %v, want ErrHandlerInvalid", err)
	}

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{
		Secret:             secret.New("orig-secret"),
		CORSAllowOrigin:    "https://orig.example",
		EnableMetrics:      true,
		MetricsRequireAuth: true,
		EnablePprof:        false,
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	assertUnchanged := func(label string, wantSecret string) {
		t.Helper()
		assertCORSState(t, h, "https://orig.example")
		if r := doAPIReq(t, h, http.MethodGet, "/metrics", "", map[string]string{"Authorization": "Bearer " + wantSecret}); r.Code != http.StatusOK {
			t.Fatalf("%s: GET /metrics = %d, want 200", label, r.Code)
		}
		if r := doAPIReq(t, h, http.MethodGet, "/debug/pprof/", "", map[string]string{"Authorization": "Bearer " + wantSecret}); r.Code != http.StatusNotFound {
			t.Fatalf("%s: GET /debug/pprof/ = %d, want 404", label, r.Code)
		}
		if r := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", map[string]string{"Authorization": "Bearer new-secret"}); r.Code != http.StatusUnauthorized && wantSecret != "new-secret" {
			t.Fatalf("%s: rejected secret became active", label)
		}
	}

	for _, bad := range []string{
		"https://a.example\rb",
		"https://a.example\nb",
		"https://a.example\r\nX-Inject: 1",
		"https://a.example\x00",
	} {
		err := h.UpdateRuntime(RuntimeUpdate{
			CORSAllowOrigin: bad,
			EnableMetrics:   false,
			EnablePprof:     true,
			Secret:          secret.New("new-secret"),
		})
		if !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("UpdateRuntime(bad CORS %q) = %v, want ErrInvalidConfig", bad, err)
		}
		assertUnchanged("bad CORS", "orig-secret")
	}

	if err := h.UpdateRuntime(RuntimeUpdate{
		CORSAllowOrigin: "https://changed.example",
		EnableMetrics:   false,
		EnablePprof:     true,
		Secret:          secret.None(),
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("UpdateRuntime(secret.None with MetricsRequireAuth) = %v, want ErrInvalidConfig", err)
	}
	assertUnchanged("MetricsRequireAuth", "orig-secret")

	if err := h.UpdateRuntime(RuntimeUpdate{
		CORSAllowOrigin: "https://orig.example",
		EnableMetrics:   true,
		EnablePprof:     false,
		Secret:          secret.New("new-secret"),
	}); err != nil {
		t.Fatalf("UpdateRuntime(valid rotation with MetricsRequireAuth): %v", err)
	}
	assertUnchanged("rotated", "new-secret")

	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := h.UpdateRuntime(RuntimeUpdate{
		CORSAllowOrigin: "https://after-shutdown.example",
		EnableMetrics:   false,
		EnablePprof:     true,
		Secret:          secret.New("resurrected"),
	}); !errors.Is(err, ErrHandlerClosed) {
		t.Fatalf("post-Shutdown UpdateRuntime = %v, want ErrHandlerClosed", err)
	}
	h.secretMu.RLock()
	secretValid := h.secret.IsValid()
	hasSecret := h.hasSecret
	h.secretMu.RUnlock()
	if secretValid || !hasSecret {
		t.Fatalf("post-Shutdown secret state: valid=%v hasSecret=%v, want false/true", secretValid, hasSecret)
	}
	if got := h.corsOrigin(); got != "https://orig.example" {
		t.Fatalf("post-Shutdown corsAllowOrigin mutated to %q", got)
	}
	if !h.enableMetrics.Load() || h.enablePprof.Load() {
		t.Fatalf("post-Shutdown toggles mutated: metrics=%v pprof=%v", h.enableMetrics.Load(), h.enablePprof.Load())
	}
	if _, err := h.authenticateRequest(httptest.NewRequest(http.MethodGet, "/kakera/api/v1/version", nil)); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("post-Shutdown authenticateRequest = %v, want ErrUnauthorized", err)
	}
}

func TestHandler_VersionDynamicFeaturesAndProtocols(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{
		EnableMetrics: false,
		EnablePprof:   false,
		BuildVersion:  "1.0.0-test",
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	checkVersion := func(wantProtocols []string, wantMetrics, wantPprof bool, wantEmptyJSON bool) {
		t.Helper()
		rec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /kakera/api/v1/version = %d, want 200", rec.Code)
		}
		if wantEmptyJSON && !strings.Contains(rec.Body.String(), `"protocols":[]`) {
			t.Fatalf("expected empty protocols JSON array [], got %s", rec.Body.String())
		}
		var ver VersionResponse
		mustDecodeJSON(t, rec.Body.Bytes(), &ver)
		if !slices.Equal(ver.Protocols, wantProtocols) {
			t.Fatalf("protocols = %v, want %v", ver.Protocols, wantProtocols)
		}
		if slices.Contains(ver.Features, "metrics") != wantMetrics {
			t.Fatalf("features %v metrics present = %v, want %v", ver.Features, !wantMetrics, wantMetrics)
		}
		if slices.Contains(ver.Features, "pprof") != wantPprof {
			t.Fatalf("features %v pprof present = %v, want %v", ver.Features, !wantPprof, wantPprof)
		}
		for _, wantFeat := range []string{"rest-v1", "servers", "trackers", "metalink", "netrc", "hls-live", "hls-multitrack", "dash"} {
			if !slices.Contains(ver.Features, wantFeat) {
				t.Fatalf("features %v missing %q", ver.Features, wantFeat)
			}
		}
		if slices.Contains(ver.Features, "http-cookies") {
			t.Fatalf("features %v unexpectedly contains http-cookies when store is nil", ver.Features)
		}
	}

	checkVersion([]string{"http", "bt", "hls", "ftp", "sftp", "webdav", "s3", "dash"}, false, false, false)

	fb.setEnabledProtocols([]task.Protocol{task.ProtocolHTTP, task.ProtocolInvalid, task.ProtocolBitTorrent, task.Protocol(255)})
	if err := h.UpdateRuntime(RuntimeUpdate{EnableMetrics: true, EnablePprof: true}); err != nil {
		t.Fatalf("UpdateRuntime: %v", err)
	}
	checkVersion([]string{"http", "bt"}, true, true, false)

	for _, list := range [][]task.Protocol{nil, {}, {task.ProtocolInvalid}} {
		fb.setEnabledProtocols(list)
		if err := h.UpdateRuntime(RuntimeUpdate{EnableMetrics: false, EnablePprof: true}); err != nil {
			t.Fatalf("UpdateRuntime: %v", err)
		}
		checkVersion([]string{}, false, true, true)
	}
}

func TestHandler_UpdateRuntimeConcurrentRace(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{
		EnableMetrics: true,
		Secret:        secret.New("tok-a"),
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	const iterations = 150
	runErr := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			return runConcurrentAPIUpdates(h, fb, iterations)
		}); err != nil {
			return err
		}
		for worker := range 4 {
			if err := n.Go(func(context.Context) error {
				return runConcurrentAPIReads(h, worker, iterations)
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if runErr != nil {
		t.Fatalf("concurrent UpdateRuntime + ServeHTTP: %v", runErr)
	}
}

func runConcurrentAPIUpdates(h *Handler, fb *fakeAPIBackend, iterations int) error {
	for i := range iterations {
		sec := secret.New("tok-a")
		origin := "https://a.example"
		switch i % 3 {
		case 1:
			sec = secret.New("tok-b")
			origin = ""
		case 2:
			sec = secret.None()
			origin = "*"
		}
		if err := h.UpdateRuntime(RuntimeUpdate{
			CORSAllowOrigin: origin,
			EnableMetrics:   i%2 == 0,
			EnablePprof:     i%2 == 1,
			Secret:          sec,
		}); err != nil {
			return err
		}
		if i%10 == 0 {
			_ = h.UpdateRuntime(RuntimeUpdate{CORSAllowOrigin: "bad\norigin"})
		}
		if i%2 == 0 {
			fb.setEnabledProtocols([]task.Protocol{task.ProtocolHTTP})
		} else {
			fb.setEnabledProtocols(nil)
		}
	}
	return nil
}

func runConcurrentAPIReads(h *Handler, worker, iterations int) error {
	for i := range iterations {
		req := httptest.NewRequest(http.MethodOptions, "/kakera/api/v1/tasks", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		hasOrigin := rec.Header().Get("Access-Control-Allow-Origin") != ""
		hasMethods := rec.Header().Get("Access-Control-Allow-Methods") != ""
		if hasOrigin != hasMethods {
			return fmt.Errorf("inconsistent CORS preflight snapshot: origin=%v methods=%v", hasOrigin, hasMethods)
		}

		hdr := "Bearer tok-a"
		if (i+worker)%2 == 1 {
			hdr = "Bearer tok-b"
		}
		for _, tc := range []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/metrics"},
			{http.MethodHead, "/metrics"},
			{http.MethodPost, "/metrics"},
			{http.MethodGet, "/debug/pprof/symbol"},
			{http.MethodGet, "/kakera/api/v1/version"},
		} {
			r := httptest.NewRequest(tc.method, tc.path, nil)
			r.Header.Set("Authorization", hdr)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if tc.method == http.MethodPost && w.Code != http.StatusNotFound && w.Code != http.StatusUnauthorized {
				return fmt.Errorf("POST /metrics = %d, want 404 or 401", w.Code)
			}
		}
	}
	return nil
}

func TestHandler_UpdateRuntimeConcurrentShutdown(t *testing.T) {
	defer goleak.VerifyNone(t)

	for range 20 {
		runOnceConcurrentUpdateShutdown(t)
	}
}

func runOnceConcurrentUpdateShutdown(t *testing.T) {
	t.Helper()
	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{
		Secret: secret.New("tok-1"),
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	runErr := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			return rotateSecretUntilClosed(h, 20)
		}); err != nil {
			return err
		}
		return n.Go(func(context.Context) error {
			return h.Shutdown(ctx)
		})
	})
	if runErr != nil {
		t.Fatalf("concurrent UpdateRuntime + Shutdown: %v", runErr)
	}
	h.secretMu.RLock()
	valid := h.secret.IsValid()
	hasSecret := h.hasSecret
	h.secretMu.RUnlock()
	if valid || !hasSecret {
		t.Fatalf("after concurrent Shutdown: secret.IsValid()=%v hasSecret=%v, want false/true", valid, hasSecret)
	}
}

func rotateSecretUntilClosed(h *Handler, rounds int) error {
	for i := range rounds {
		sec := secret.New("tok-1")
		if i%2 == 1 {
			sec = secret.New("tok-2")
		}
		err := h.UpdateRuntime(RuntimeUpdate{Secret: sec, EnableMetrics: true})
		if err == nil {
			continue
		}
		if errors.Is(err, ErrHandlerClosed) {
			return nil
		}
		return err
	}
	return nil
}

func TestHandler_MaintenanceMetrics(t *testing.T) {
	defer goleak.VerifyNone(t)

	hNil, err := newHandlerWithBackend(Config{EnableMetrics: true}, newFakeAPIBackend(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hNil.Shutdown(context.Background()) }()
	nilBody := doAPIReq(t, hNil, http.MethodGet, "/metrics", "", nil).Body.String()
	if strings.Contains(nilBody, "kakera_history_cleanup_deleted_total") ||
		strings.Contains(nilBody, "kakera_disk_guard_low_space") {
		t.Fatalf("nil MaintenanceMetricsFunc unexpectedly emitted maintenance metrics:\n%s", nilBody)
	}

	h, err := newHandlerWithBackend(Config{
		EnableMetrics: true,
		MaintenanceMetricsFunc: func() MaintenanceMetricsSnapshot {
			return MaintenanceMetricsSnapshot{
				HistoryCleanupDeletedTotal: 12,
				DiskGuardLowSpace:          true,
				DiskGuardMinAvailableBytes: 4096,
				DiskGuardPausesTotal:       3,
			}
		},
	}, newFakeAPIBackend(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()
	body := doAPIReq(t, h, http.MethodGet, "/metrics", "", nil).Body.String()
	for _, want := range []string{
		"kakera_history_cleanup_deleted_total 12",
		"kakera_disk_guard_low_space 1",
		"kakera_disk_guard_min_available_bytes 4096",
		"kakera_disk_guard_pauses_total 3",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics missing %q:\n%s", want, body)
		}
	}
}

func sendRawContentTypeReq(h http.Handler, method, path, body string, contentTypes ...string) *httptest.ResponseRecorder {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	for _, ct := range contentTypes {
		req.Header.Add("Content-Type", ct)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertUnsupportedMediaTypeResp(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415 (body=%s)", rec.Code, rec.Body.String())
	}
	var ae APIError
	mustDecodeJSON(t, rec.Body.Bytes(), &ae)
	if ae.Code != CodeUnsupportedMediaType {
		t.Fatalf("code = %q, want %q (body=%s)", ae.Code, CodeUnsupportedMediaType, rec.Body.String())
	}
}

func assertRequiredJSONContentTypeCases(t *testing.T, h http.Handler, id string) {
	t.Helper()
	badRequiredCTs := []struct {
		name string
		cts  []string
	}{
		{"missing", nil},
		{"blank", []string{"   "}},
		{"text_plain", []string{"text/plain"}},
		{"text_plain_utf8", []string{"text/plain; charset=UTF-8"}},
		{"form_urlencoded", []string{"application/x-www-form-urlencoded"}},
		{"multipart", []string{"multipart/form-data; boundary=abc"}},
		{"malformed", []string{"application/json; =bad"}},
		{"non_utf8_charset", []string{"application/json; charset=iso-8859-1"}},
		{"duplicate_headers", []string{"application/json", "text/plain"}},
	}
	requiredRoutes := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"add_task", http.MethodPost, "/kakera/api/v1/tasks", `{"uris":["https://example.com/a.bin"]}`},
		{"move_location", http.MethodPost, "/kakera/api/v1/tasks/" + id + "/location", `{"dir":"/data/new"}`},
		{"patch_config", http.MethodPatch, "/kakera/api/v1/config", `{"patch":{"log.level":"debug"}}`},
		{"delete_tags_body", http.MethodDelete, "/kakera/api/v1/tasks/" + id + "/tags", `{"tags":["alpha"]}`},
	}
	for _, rt := range requiredRoutes {
		for _, ctCase := range badRequiredCTs {
			t.Run("required/"+rt.name+"/"+ctCase.name, func(t *testing.T) {
				assertUnsupportedMediaTypeResp(t, sendRawContentTypeReq(h, rt.method, rt.path, rt.body, ctCase.cts...))
			})
		}
	}
	for _, validCT := range []string{"application/json", "application/json; charset=utf-8", "Application/JSON; Charset=UTF-8"} {
		rec := sendRawContentTypeReq(h, http.MethodPost, "/kakera/api/v1/tasks/"+id+"/location", `{"dir":"/data/ok"}`, validCT)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST location with Content-Type=%q = (%d, %s), want 200", validCT, rec.Code, rec.Body.String())
		}
	}
}

func assertOptionalAndBodylessContentTypeCases(t *testing.T, h http.Handler, id string) {
	t.Helper()
	for _, optPath := range []string{"/kakera/api/v1/config/reload", "/kakera/api/v1/watch/scan", "/kakera/api/v1/rss/refresh"} {
		if rec := sendRawContentTypeReq(h, http.MethodPost, optPath, ""); rec.Code != http.StatusOK {
			t.Fatalf("POST %s empty no CT = (%d, %s), want 200", optPath, rec.Code, rec.Body.String())
		}
		if rec := sendRawContentTypeReq(h, http.MethodPost, optPath, "", "application/json"); rec.Code != http.StatusOK {
			t.Fatalf("POST %s empty json CT = (%d, %s), want 200", optPath, rec.Code, rec.Body.String())
		}
		assertUnsupportedMediaTypeResp(t, sendRawContentTypeReq(h, http.MethodPost, optPath, "", "text/plain"))
		assertUnsupportedMediaTypeResp(t, sendRawContentTypeReq(h, http.MethodPost, optPath, "", "application/x-www-form-urlencoded"))
		assertUnsupportedMediaTypeResp(t, sendRawContentTypeReq(h, http.MethodPost, optPath, `{}`))
		if rec := sendRawContentTypeReq(h, http.MethodPost, optPath, `{}`, "application/json; charset=utf-8"); rec.Code != http.StatusOK {
			t.Fatalf("POST %s json body with CT = (%d, %s), want 200", optPath, rec.Code, rec.Body.String())
		}
	}
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/kakera/api/v1/tasks/" + id + "/pause"},
		{http.MethodPost, "/kakera/api/v1/tasks/" + id + "/resume"},
		{http.MethodPost, "/kakera/api/v1/tasks/purge-stopped"},
		{http.MethodDelete, "/kakera/api/v1/tasks/" + id},
	} {
		assertUnsupportedMediaTypeResp(t, sendRawContentTypeReq(h, tc.method, tc.path, "", "application/x-www-form-urlencoded"))
		assertUnsupportedMediaTypeResp(t, sendRawContentTypeReq(h, tc.method, tc.path, "", "text/plain"))
		assertUnsupportedMediaTypeResp(t, sendRawContentTypeReq(h, tc.method, tc.path, "", "multipart/form-data; boundary=x"))
	}
	if rec := sendRawContentTypeReq(h, http.MethodPost, "/kakera/api/v1/tasks/"+id+"/pause", ""); rec.Code != http.StatusOK {
		t.Fatalf("POST pause without CT = (%d, %s), want 200", rec.Code, rec.Body.String())
	}
	if rec := sendRawContentTypeReq(h, http.MethodPost, "/kakera/api/v1/tasks/"+id+"/resume", "", "application/json"); rec.Code != http.StatusOK {
		t.Fatalf("POST resume with json CT = (%d, %s), want 200", rec.Code, rec.Body.String())
	}
}

func TestHandler_MutationContentTypeGuard(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{
		RuntimeConfigStore: &stubRuntimeConfigStore{},
		AutomationStore:    &fakeAutomationStore{},
		EnablePprof:        true,
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	tk, err := fb.AddURI(context.Background(), engine.AddURIRequest{
		URIs: []string{"https://example.com/file.bin"},
	})
	if err != nil {
		t.Fatalf("AddURI: %v", err)
	}
	id := tk.ID.String()

	assertRequiredJSONContentTypeCases(t, h, id)
	assertOptionalAndBodylessContentTypeCases(t, h, id)

	pprofRec := sendRawContentTypeReq(h, http.MethodPost, "/debug/pprof/symbol", "0x0", "text/plain")
	if pprofRec.Code == http.StatusUnsupportedMediaType {
		t.Fatalf("POST /debug/pprof/symbol unexpectedly returned 415: %s", pprofRec.Body.String())
	}

	authedH, err := newHandlerWithBackend(Config{Secret: secret.New("guard-secret")}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend(secret): %v", err)
	}
	defer func() { _ = authedH.Shutdown(context.Background()) }()
	unauthRec := sendRawContentTypeReq(authedH, http.MethodPost, "/kakera/api/v1/tasks", `{"uris":["https://example.com/a"]}`, "text/plain")
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated non-JSON POST = (%d, %s), want 401", unauthRec.Code, unauthRec.Body.String())
	}
}
