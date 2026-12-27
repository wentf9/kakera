package qbittorrent

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

type fakeQBBackend struct {
	mu           sync.Mutex
	nextID       int64
	tasks        []*task.Task
	trackers     map[task.GID][]engine.TrackerInfo
	peers        map[task.GID][]engine.PeerInfo
	categories   []engine.CategorySummary
	tags         []task.TagSummary
	globalDyn    option.GlobalOptionLayer
	globalStat   engine.GlobalStat
	searchErr    error
	getOptErr    error
	setOptErr    error
	statErr      error
	trackersErr  error
	peersErr     error
	catsErr      error
	tagsErr      error
	addURIErr    error
	addTorErr    error
	renameErr    error
	lastChanged  option.GlobalOptionLayer
	addedURIs    []engine.AddURIRequest
	addedTors    []engine.AddTorrentRequest
	renamedTasks map[task.GID]string

	pauseErr      map[task.GID]error
	unpauseErr    map[task.GID]error
	removeErr     error
	recheckErr    map[task.GID]error
	reannounceErr map[task.GID]error
	changeOptErr  error
	filePrioErr   error
	changePosErr  map[task.GID]error
	moveLocErr    error
	renamePathErr error

	pausedGIDs     []task.GID
	unpausedGIDs   []task.GID
	removedCalls   []fakeRemoveCall
	recheckedGIDs  []task.GID
	reannounced    []task.GID
	taskOptCalls   []fakeTaskOptCall
	filePrioCalls  []fakeFilePrioCall
	queuePosCalls  []fakeQueuePosCall
	moveLocCalls   []fakeMoveLocCall
	renamePathCall []fakeRenamePathCall
}

type (
	fakeRemoveCall struct {
		gid  task.GID
		opts engine.RemoveOptions
	}
	fakeTaskOptCall struct {
		gid   task.GID
		layer option.TaskOptionLayer
	}
	fakeFilePrioCall struct {
		gid   task.GID
		prios map[int]int
	}
	fakeQueuePosCall struct {
		gid task.GID
		pos int
		how engine.PositionHow
	}
	fakeMoveLocCall struct {
		gid task.GID
		req engine.MoveLocationRequest
	}
	fakeRenamePathCall struct {
		gid task.GID
		req engine.RenamePathRequest
	}
)

func (f *fakeQBBackend) nextGIDLocked() (task.TaskID, task.GID) {
	f.nextID++
	id := task.TaskID(1000 + f.nextID)
	gid, _ := task.GIDFromTaskID(id)
	return id, gid
}

func (f *fakeQBBackend) AddURI(_ context.Context, req engine.AddURIRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addURIErr != nil {
		return nil, f.addURIErr
	}
	f.addedURIs = append(f.addedURIs, req)
	id, gid := f.nextGIDLocked()
	dir, _ := pathalg.ParseLocalDirFor(req.Options.Dir.OrElse("/downloads"), pathalg.LocalPathFlavorPOSIX)
	state := task.StateActive
	if req.Paused {
		state = task.StatePaused
	}
	t := &task.Task{
		ID: id, GID: gid, Protocol: task.ProtocolBitTorrent, State: state,
		Name: "magnet-task", URIs: slices.Clone(req.URIs), TargetDir: dir,
		Options: req.Options.Clone(), Category: req.Category, Tags: slices.Clone(req.Tags),
	}
	f.tasks = append(f.tasks, t)
	cp := t.Clone()
	return &cp, nil
}

func (f *fakeQBBackend) AddTorrent(_ context.Context, req engine.AddTorrentRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addTorErr != nil {
		return nil, f.addTorErr
	}
	meta, err := task.ParseTorrentMeta(req.MetaBlob)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	for _, existing := range f.tasks {
		if ih, ok := existing.InfoHash.Get(); ok && ih.Equal(meta.InfoHash) {
			return nil, engine.ErrDuplicateTask
		}
	}
	f.addedTors = append(f.addedTors, req)
	id, gid := f.nextGIDLocked()
	dir, _ := pathalg.ParseLocalDirFor(req.Options.Dir.OrElse("/downloads"), pathalg.LocalPathFlavorPOSIX)
	state := task.StateActive
	if req.Paused {
		state = task.StatePaused
	}
	t := &task.Task{
		ID: id, GID: gid, Protocol: task.ProtocolBitTorrent, State: state,
		Name: meta.Name, InfoHash: algebraic.Some(meta.InfoHash), MetaBlob: slices.Clone(req.MetaBlob),
		TargetDir: dir, Options: req.Options.Clone(), Category: req.Category, Tags: slices.Clone(req.Tags),
	}
	f.tasks = append(f.tasks, t)
	cp := t.Clone()
	return &cp, nil
}

func (f *fakeQBBackend) RenameTask(_ context.Context, gid task.GID, name string) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.renameErr != nil {
		return nil, f.renameErr
	}
	if strings.TrimSpace(name) == "" {
		return nil, engine.ErrInvalidOption
	}
	if f.renamedTasks == nil {
		f.renamedTasks = make(map[task.GID]string)
	}
	for _, t := range f.tasks {
		if t.GID == gid {
			t.Name = strings.TrimSpace(name)
			f.renamedTasks[gid] = t.Name
			cp := t.Clone()
			return &cp, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeQBBackend) Trackers(_ context.Context, gid task.GID) ([]engine.TrackerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.trackersErr != nil {
		return nil, f.trackersErr
	}
	return f.trackers[gid], nil
}

func (f *fakeQBBackend) Peers(_ context.Context, gid task.GID) ([]engine.PeerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.peersErr != nil {
		return nil, f.peersErr
	}
	return f.peers[gid], nil
}

func (f *fakeQBBackend) ListCategories(_ context.Context) ([]engine.CategorySummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.catsErr != nil {
		return nil, f.catsErr
	}
	return f.categories, nil
}

func (f *fakeQBBackend) GetCategory(_ context.Context, name task.CategoryName) (engine.CategorySummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.catsErr != nil {
		return engine.CategorySummary{}, f.catsErr
	}
	for _, c := range f.categories {
		if c.Category.Name == name {
			return c.Clone(), nil
		}
	}
	return engine.CategorySummary{}, engine.ErrNotFound
}

func (f *fakeQBBackend) CreateCategory(_ context.Context, req engine.CreateCategoryRequest) (engine.CategorySummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.catsErr != nil {
		return engine.CategorySummary{}, f.catsErr
	}
	for _, c := range f.categories {
		if c.Category.Name == req.Name {
			return engine.CategorySummary{}, engine.ErrCategoryExists
		}
	}
	sum := engine.CategorySummary{Category: task.Category{Name: req.Name, Options: req.Options.Clone()}}
	f.categories = append(f.categories, sum)
	return sum, nil
}

func (f *fakeQBBackend) PatchCategory(_ context.Context, name task.CategoryName, patch engine.CategoryOptionPatch) (engine.CategorySummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.catsErr != nil {
		return engine.CategorySummary{}, f.catsErr
	}
	for i := range f.categories {
		if f.categories[i].Category.Name == name {
			if slices.Contains(patch.ClearKeys, option.KeyDir) {
				f.categories[i].Category.Options.Dir = algebraic.None[string]()
			}
			if d, ok := patch.Layer.Dir.Get(); ok {
				f.categories[i].Category.Options.Dir = algebraic.Some(d)
			}
			return f.categories[i].Clone(), nil
		}
	}
	return engine.CategorySummary{}, engine.ErrNotFound
}

func (f *fakeQBBackend) DeleteCategory(_ context.Context, name task.CategoryName) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.catsErr != nil {
		return 0, f.catsErr
	}
	for i, c := range f.categories {
		if c.Category.Name == name {
			f.categories = slices.Delete(f.categories, i, i+1)
			return 0, nil
		}
	}
	return 0, engine.ErrNotFound
}

func (f *fakeQBBackend) SetTaskCategory(_ context.Context, gid task.GID, category algebraic.Option[task.CategoryName]) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.catsErr != nil {
		return nil, f.catsErr
	}
	for _, t := range f.tasks {
		if t.GID == gid {
			t.Category = category
			cp := t.Clone()
			return &cp, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeQBBackend) ListTags(_ context.Context) ([]task.TagSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tagsErr != nil {
		return nil, f.tagsErr
	}
	return f.tags, nil
}

func (f *fakeQBBackend) CreateTags(_ context.Context, names []task.TagName) ([]task.TagSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tagsErr != nil {
		return nil, f.tagsErr
	}
	for _, n := range names {
		if !slices.ContainsFunc(f.tags, func(ts task.TagSummary) bool { return ts.Name == n }) {
			f.tags = append(f.tags, task.TagSummary{Name: n})
		}
	}
	return f.tags, nil
}

func (f *fakeQBBackend) DeleteTag(_ context.Context, name task.TagName) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tagsErr != nil {
		return 0, f.tagsErr
	}
	for i, ts := range f.tags {
		if ts.Name == name {
			f.tags = slices.Delete(f.tags, i, i+1)
			return 0, nil
		}
	}
	return 0, engine.ErrNotFound
}

func (f *fakeQBBackend) SetTaskTags(_ context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tagsErr != nil {
		return nil, f.tagsErr
	}
	for _, t := range f.tasks {
		if t.GID == gid {
			t.Tags = slices.Clone(tags)
			cp := t.Clone()
			return &cp, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeQBBackend) AddTaskTags(_ context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tagsErr != nil {
		return nil, f.tagsErr
	}
	for _, t := range f.tasks {
		if t.GID == gid {
			for _, tg := range tags {
				if !slices.Contains(t.Tags, tg) {
					t.Tags = append(t.Tags, tg)
				}
			}
			cp := t.Clone()
			return &cp, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeQBBackend) RemoveTaskTags(_ context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tagsErr != nil {
		return nil, f.tagsErr
	}
	for _, t := range f.tasks {
		if t.GID == gid {
			t.Tags = slices.DeleteFunc(t.Tags, func(tg task.TagName) bool { return slices.Contains(tags, tg) })
			cp := t.Clone()
			return &cp, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeQBBackend) Search(_ context.Context, _ engine.TaskFilter) (engine.SearchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.searchErr != nil {
		return engine.SearchResult{}, f.searchErr
	}
	return engine.SearchResult{Items: f.tasks, Total: len(f.tasks)}, nil
}

func (f *fakeQBBackend) GetEffectiveGlobalOptions(_ context.Context) (engine.GlobalOptionsSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getOptErr != nil {
		return engine.GlobalOptionsSnapshot{}, f.getOptErr
	}
	gl, err := option.ResolveEffectiveGlobalOptions(f.globalDyn, option.GlobalOptionLayer{}, option.GlobalOptionLayer{})
	if err != nil {
		return engine.GlobalOptionsSnapshot{}, err
	}
	def, err := option.ResolveEffectiveOptions(option.TaskOptionLayer{}, option.OptionLayer{}, f.globalDyn, option.OptionLayer{}, option.OptionLayer{})
	if err != nil {
		return engine.GlobalOptionsSnapshot{}, err
	}
	return engine.GlobalOptionsSnapshot{Global: gl, Defaults: def}, nil
}

func (f *fakeQBBackend) ChangeGlobalOption(_ context.Context, layer option.GlobalOptionLayer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setOptErr != nil {
		return f.setOptErr
	}
	if err := layer.ValidateGlobalScope(); err != nil {
		return fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	f.lastChanged = layer.Clone()
	if v, ok := layer.Dir.Get(); ok {
		f.globalDyn.Dir = algebraic.Some(v)
	}
	if v, ok := layer.TempDir.Get(); ok {
		f.globalDyn.TempDir = algebraic.Some(v)
	}
	if v, ok := layer.MaxOverallDownloadLimit.Get(); ok {
		f.globalDyn.MaxOverallDownloadLimit = algebraic.Some(v)
	}
	if v, ok := layer.MaxOverallUploadLimit.Get(); ok {
		f.globalDyn.MaxOverallUploadLimit = algebraic.Some(v)
	}
	if v, ok := layer.MaxConcurrentDownloads.Get(); ok {
		f.globalDyn.MaxConcurrentDownloads = algebraic.Some(v)
	}
	if v, ok := layer.SeedRatio.Get(); ok {
		f.globalDyn.SeedRatio = algebraic.Some(v)
	}
	if v, ok := layer.SeedTime.Get(); ok {
		f.globalDyn.SeedTime = algebraic.Some(v)
	}
	return nil
}

func (f *fakeQBBackend) GlobalStat(_ context.Context) (engine.GlobalStat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statErr != nil {
		return engine.GlobalStat{}, f.statErr
	}
	return f.globalStat, nil
}

func (f *fakeQBBackend) Pause(_ context.Context, gid task.GID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.pauseErr[gid]; err != nil {
		return err
	}
	f.pausedGIDs = append(f.pausedGIDs, gid)
	return nil
}

func (f *fakeQBBackend) Unpause(_ context.Context, gid task.GID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.unpauseErr[gid]; err != nil {
		return err
	}
	f.unpausedGIDs = append(f.unpausedGIDs, gid)
	return nil
}

func (f *fakeQBBackend) RemoveWithOptions(_ context.Context, gid task.GID, opts engine.RemoveOptions) (engine.RemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeErr != nil {
		return engine.RemoveResult{}, f.removeErr
	}
	f.removedCalls = append(f.removedCalls, fakeRemoveCall{gid: gid, opts: opts})
	f.tasks = slices.DeleteFunc(f.tasks, func(t *task.Task) bool { return t.GID == gid })
	return engine.RemoveResult{}, nil
}

func (f *fakeQBBackend) Recheck(_ context.Context, gid task.GID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recheckErr[gid]; err != nil {
		return err
	}
	f.recheckedGIDs = append(f.recheckedGIDs, gid)
	return nil
}

func (f *fakeQBBackend) Reannounce(_ context.Context, gid task.GID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.reannounceErr[gid]; err != nil {
		return err
	}
	f.reannounced = append(f.reannounced, gid)
	return nil
}

func (f *fakeQBBackend) ChangeTaskOption(_ context.Context, gid task.GID, layer option.TaskOptionLayer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.changeOptErr != nil {
		return f.changeOptErr
	}
	f.taskOptCalls = append(f.taskOptCalls, fakeTaskOptCall{gid: gid, layer: layer.Clone()})
	for _, t := range f.tasks {
		if t.GID != gid {
			continue
		}
		if v, ok := layer.SequentialDownload.Get(); ok {
			t.Options.SequentialDownload = algebraic.Some(v)
		}
		if sel, ok := layer.SelectFile.Get(); ok {
			for i := range t.Files {
				idx := t.Files[i].Index
				if idx <= 0 {
					idx = i + 1
				}
				t.Files[i].Selected = sel.Contains(idx)
			}
		}
	}
	return nil
}

func (f *fakeQBBackend) SetFilePriorities(_ context.Context, gid task.GID, priorities map[int]int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.filePrioErr != nil {
		return f.filePrioErr
	}
	f.filePrioCalls = append(f.filePrioCalls, fakeFilePrioCall{gid: gid, prios: maps.Clone(priorities)})
	return nil
}

func (f *fakeQBBackend) ChangePosition(_ context.Context, gid task.GID, pos int, how engine.PositionHow) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.changePosErr[gid]; err != nil {
		return 0, err
	}
	f.queuePosCalls = append(f.queuePosCalls, fakeQueuePosCall{gid: gid, pos: pos, how: how})
	return pos, nil
}

func (f *fakeQBBackend) MoveLocation(_ context.Context, gid task.GID, req engine.MoveLocationRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.moveLocErr != nil {
		return nil, f.moveLocErr
	}
	f.moveLocCalls = append(f.moveLocCalls, fakeMoveLocCall{gid: gid, req: req})
	for _, t := range f.tasks {
		if t.GID == gid {
			cp := t.Clone()
			return &cp, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeQBBackend) RenamePath(_ context.Context, gid task.GID, req engine.RenamePathRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.renamePathErr != nil {
		return nil, f.renamePathErr
	}
	f.renamePathCall = append(f.renamePathCall, fakeRenamePathCall{gid: gid, req: req})
	for _, t := range f.tasks {
		if t.GID == gid {
			cp := t.Clone()
			return &cp, nil
		}
	}
	return nil, engine.ErrNotFound
}
