package qbittorrent

import (
	"context"
	jsonv2 "encoding/json/v2"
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
	"github.com/wentf9/kakera/internal/entry/compat"
)

type fakeQBBackend struct {
	mu           sync.Mutex
	nextID       int64
	tasks        []*task.Task
	trackers     map[task.TaskID][]engine.TrackerInfo
	peers        map[task.TaskID][]engine.PeerInfo
	categories   []engine.CategorySummary
	tags         []task.TagSummary
	globalSnap   engine.GlobalRuntimeSnapshot
	globalInit   bool
	globalStat   engine.GlobalStat
	pinEffLimits bool

	searchCalls       int
	findInfoHashCalls int
	getCalls          int
	applyPatchCalls   int
	lastPatch         compat.GlobalConfigPatch
	lastPatchTemp     bool
	lastPatchAuthed   bool

	searchErr     error
	getOptErr     error
	applyPatchErr error
	statErr       error
	trackersErr   error
	peersErr      error
	catsErr       error
	tagsErr       error
	addURIErr     error
	addTorErr     error
	renameErr     error

	addedURIs    []engine.AddURIRequest
	addedTors    []engine.AddTorrentRequest
	renamedTasks map[task.TaskID]string

	pauseErr      map[task.TaskID]error
	resumeErr     map[task.TaskID]error
	removeErr     error
	recheckErr    map[task.TaskID]error
	reannounceErr map[task.TaskID]error
	patchOptErr   error
	filePrioErr   error
	movePosErr    map[task.TaskID]error
	moveLocErr    error
	renamePathErr error

	pausedIDs      []task.TaskID
	resumedIDs     []task.TaskID
	removedCalls   []fakeRemoveCall
	recheckedIDs   []task.TaskID
	reannounced    []task.TaskID
	taskPatchCalls []fakeTaskPatchCall
	filePrioCalls  []fakeFilePrioCall
	queuePosCalls  []fakeQueuePosCall
	moveLocCalls   []fakeMoveLocCall
	renamePathCall []fakeRenamePathCall
}

type (
	fakeRemoveCall struct {
		id   task.TaskID
		opts engine.RemoveOptions
	}
	fakeTaskPatchCall struct {
		id    task.TaskID
		patch option.TaskOptionsPatch
	}
	fakeFilePrioCall struct {
		id    task.TaskID
		prios map[int]int
	}
	fakeQueuePosCall struct {
		id     task.TaskID
		pos    int
		origin engine.QueueMoveOrigin
	}
	fakeMoveLocCall struct {
		id  task.TaskID
		req engine.MoveLocationRequest
	}
	fakeRenamePathCall struct {
		id  task.TaskID
		req engine.RenamePathRequest
	}
)

var (
	_ qbBackend                 = (*fakeQBBackend)(nil)
	_ compat.GlobalConfigBridge = (*fakeQBBackend)(nil)
)

func (f *fakeQBBackend) ensureGlobalInitLocked() {
	if f.globalInit {
		return
	}
	f.globalInit = true
	if !f.globalSnap.Options.SeedTime.IsValid() {
		def := option.DefaultGlobalOptions()
		if f.globalSnap.Options.MaxConcurrentDownloads > 0 {
			def.MaxConcurrentDownloads = f.globalSnap.Options.MaxConcurrentDownloads
		}
		if f.globalSnap.Options.MaxOverallDownloadLimit.BytesPerSec() > 0 {
			def.MaxOverallDownloadLimit = f.globalSnap.Options.MaxOverallDownloadLimit
		}
		if f.globalSnap.Options.MaxOverallUploadLimit.BytesPerSec() > 0 {
			def.MaxOverallUploadLimit = f.globalSnap.Options.MaxOverallUploadLimit
		}
		if f.globalSnap.Options.SeedRatio > 0 {
			def.SeedRatio = f.globalSnap.Options.SeedRatio
		}
		f.globalSnap.Options = def
	}
	if !f.globalSnap.DefaultTargetDir.IsValid() {
		d, _ := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
		f.globalSnap.DefaultTargetDir = d
	}
}

func (f *fakeQBBackend) nextIDLocked() task.TaskID {
	f.nextID++
	return task.TaskID(1000 + f.nextID)
}

func (f *fakeQBBackend) Snapshot(_ context.Context) (compat.GlobalConfigSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getOptErr != nil {
		return compat.GlobalConfigSnapshot{}, f.getOptErr
	}
	f.ensureGlobalInitLocked()
	tempDir := ""
	if td, ok := f.globalSnap.DefaultTempDir.Get(); ok {
		tempDir = td.Raw()
	}
	return compat.GlobalConfigSnapshot{
		Download: f.globalSnap.Options.Clone(),
		Dir:      f.globalSnap.DefaultTargetDir.Raw(),
		TempDir:  tempDir,
	}, nil
}

func (f *fakeQBBackend) ApplyPatch(_ context.Context, patch compat.GlobalConfigPatch, temporary, callerAuthenticated bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applyPatchCalls++
	f.lastPatch = patch.Clone()
	f.lastPatchTemp = temporary
	f.lastPatchAuthed = callerAuthenticated
	if f.applyPatchErr != nil {
		return f.applyPatchErr
	}
	f.ensureGlobalInitLocked()
	for _, k := range patch.Keys() {
		raw, _ := patch.Get(k)
		if err := f.applySinglePatchKeyLocked(k, raw); err != nil {
			return err
		}
	}
	return nil
}

func decodeFakeJSON[T any](raw []byte, dst *T) error {
	if err := jsonv2.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("%w: %w", compat.ErrConfigInvalid, err)
	}
	return nil
}

func (f *fakeQBBackend) applyStoragePatchKeyLocked(key string, raw []byte) error {
	var dir string
	if err := decodeFakeJSON(raw, &dir); err != nil {
		return err
	}
	if key == "storage.temp_dir" && dir == "" {
		f.globalSnap.DefaultTempDir = algebraic.None[pathalg.LocalDir]()
		return nil
	}
	d, err := pathalg.ParseLocalDirFor(dir, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		return fmt.Errorf("%w: %w", compat.ErrConfigInvalidPath, err)
	}
	if key == "storage.dir" {
		f.globalSnap.DefaultTargetDir = d
	} else {
		f.globalSnap.DefaultTempDir = algebraic.Some(d)
	}
	return nil
}

func (f *fakeQBBackend) applySinglePatchKeyLocked(key string, raw []byte) error {
	switch key {
	case "storage.dir", "storage.temp_dir":
		return f.applyStoragePatchKeyLocked(key, raw)
	case "download.max_overall_download_limit":
		var r option.ByteRate
		if err := decodeFakeJSON(raw, &r); err != nil {
			return err
		}
		f.globalSnap.Options.MaxOverallDownloadLimit = r
		if !f.pinEffLimits {
			f.globalStat.EffectiveDownloadLimit = r.BytesPerSec()
		}
	case "download.max_overall_upload_limit":
		var r option.ByteRate
		if err := decodeFakeJSON(raw, &r); err != nil {
			return err
		}
		f.globalSnap.Options.MaxOverallUploadLimit = r
		if !f.pinEffLimits {
			f.globalStat.EffectiveUploadLimit = r.BytesPerSec()
		}
	case "download.max_concurrent_downloads":
		return decodeFakeJSON(raw, &f.globalSnap.Options.MaxConcurrentDownloads)
	case "download.seed_ratio":
		return decodeFakeJSON(raw, &f.globalSnap.Options.SeedRatio)
	case "download.seed_time":
		return decodeFakeJSON(raw, &f.globalSnap.Options.SeedTime)
	}
	return nil
}

func (f *fakeQBBackend) Search(_ context.Context, _ engine.TaskFilter) (engine.SearchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searchCalls++
	if f.searchErr != nil {
		return engine.SearchResult{}, f.searchErr
	}
	return engine.SearchResult{Items: f.tasks, Total: len(f.tasks)}, nil
}

func (f *fakeQBBackend) Get(_ context.Context, id task.TaskID) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	for _, t := range f.tasks {
		if t != nil && t.ID == id {
			return t, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeQBBackend) FindByInfoHash(_ context.Context, ih task.InfoHash) ([]*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findInfoHashCalls++
	if f.searchErr != nil {
		return nil, f.searchErr
	}
	var out []*task.Task
	for _, t := range f.tasks {
		if t == nil {
			continue
		}
		if cur, ok := t.InfoHash.Get(); ok && cur.Equal(ih) {
			out = append(out, t)
		}
	}
	return out, nil
}

func (f *fakeQBBackend) AddURI(_ context.Context, req engine.AddURIRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.addURIErr != nil {
		return nil, f.addURIErr
	}
	f.addedURIs = append(f.addedURIs, req)
	id := f.nextIDLocked()
	dir, _ := pathalg.ParseLocalDirFor(req.Options.Dir.OrElse("/downloads"), pathalg.LocalPathFlavorPOSIX)
	state := task.StateActive
	if req.Paused {
		state = task.StatePaused
	}
	t := &task.Task{
		ID: id, Protocol: task.ProtocolBitTorrent, State: state,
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
	id := f.nextIDLocked()
	dir, _ := pathalg.ParseLocalDirFor(req.Options.Dir.OrElse("/downloads"), pathalg.LocalPathFlavorPOSIX)
	state := task.StateActive
	if req.Paused {
		state = task.StatePaused
	}
	t := &task.Task{
		ID: id, Protocol: task.ProtocolBitTorrent, State: state,
		Name: meta.Name, InfoHash: algebraic.Some(meta.InfoHash), MetaBlob: slices.Clone(req.MetaBlob),
		TargetDir: dir, Options: req.Options.Clone(), Category: req.Category, Tags: slices.Clone(req.Tags),
	}
	f.tasks = append(f.tasks, t)
	cp := t.Clone()
	return &cp, nil
}

func (f *fakeQBBackend) RenameTask(_ context.Context, id task.TaskID, name string) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.renameErr != nil {
		return nil, f.renameErr
	}
	if strings.TrimSpace(name) == "" {
		return nil, engine.ErrInvalidOption
	}
	if f.renamedTasks == nil {
		f.renamedTasks = make(map[task.TaskID]string)
	}
	for _, t := range f.tasks {
		if t.ID == id {
			t.Name = strings.TrimSpace(name)
			f.renamedTasks[id] = t.Name
			cp := t.Clone()
			return &cp, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeQBBackend) Trackers(_ context.Context, id task.TaskID) ([]engine.TrackerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.trackersErr != nil {
		return nil, f.trackersErr
	}
	return f.trackers[id], nil
}

func (f *fakeQBBackend) Peers(_ context.Context, id task.TaskID) ([]engine.PeerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.peersErr != nil {
		return nil, f.peersErr
	}
	return f.peers[id], nil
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

func (f *fakeQBBackend) PatchCategory(_ context.Context, name task.CategoryName, patch option.CategoryOptionsPatch) (engine.CategorySummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.catsErr != nil {
		return engine.CategorySummary{}, f.catsErr
	}
	for i := range f.categories {
		if f.categories[i].Category.Name == name {
			f.categories[i].Category.Options = f.categories[i].Category.Options.ApplyPatch(patch)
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

func (f *fakeQBBackend) SetTaskCategory(_ context.Context, id task.TaskID, category algebraic.Option[task.CategoryName]) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.catsErr != nil {
		return nil, f.catsErr
	}
	for _, t := range f.tasks {
		if t.ID == id {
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

func (f *fakeQBBackend) SetTaskTags(_ context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tagsErr != nil {
		return nil, f.tagsErr
	}
	for _, t := range f.tasks {
		if t.ID == id {
			t.Tags = slices.Clone(tags)
			cp := t.Clone()
			return &cp, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeQBBackend) AddTaskTags(_ context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tagsErr != nil {
		return nil, f.tagsErr
	}
	for _, t := range f.tasks {
		if t.ID == id {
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

func (f *fakeQBBackend) RemoveTaskTags(_ context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tagsErr != nil {
		return nil, f.tagsErr
	}
	for _, t := range f.tasks {
		if t.ID == id {
			t.Tags = slices.DeleteFunc(t.Tags, func(tg task.TagName) bool { return slices.Contains(tags, tg) })
			cp := t.Clone()
			return &cp, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeQBBackend) GlobalOptions(_ context.Context) (engine.GlobalRuntimeSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getOptErr != nil {
		return engine.GlobalRuntimeSnapshot{}, f.getOptErr
	}
	f.ensureGlobalInitLocked()
	return f.globalSnap.Clone(), nil
}

func (f *fakeQBBackend) GlobalStat(_ context.Context) (engine.GlobalStat, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statErr != nil {
		return engine.GlobalStat{}, f.statErr
	}
	return f.globalStat, nil
}

func (f *fakeQBBackend) Pause(_ context.Context, id task.TaskID, _ engine.PauseOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.pauseErr[id]; err != nil {
		return err
	}
	f.pausedIDs = append(f.pausedIDs, id)
	return nil
}

func (f *fakeQBBackend) Resume(_ context.Context, id task.TaskID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.resumeErr[id]; err != nil {
		return err
	}
	f.resumedIDs = append(f.resumedIDs, id)
	return nil
}

func (f *fakeQBBackend) Remove(_ context.Context, id task.TaskID, opts engine.RemoveOptions) (engine.RemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.removeErr != nil {
		return engine.RemoveResult{}, f.removeErr
	}
	f.removedCalls = append(f.removedCalls, fakeRemoveCall{id: id, opts: opts})
	f.tasks = slices.DeleteFunc(f.tasks, func(t *task.Task) bool { return t.ID == id })
	return engine.RemoveResult{}, nil
}

func (f *fakeQBBackend) Recheck(_ context.Context, id task.TaskID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.recheckErr[id]; err != nil {
		return err
	}
	f.recheckedIDs = append(f.recheckedIDs, id)
	return nil
}

func (f *fakeQBBackend) Reannounce(_ context.Context, id task.TaskID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.reannounceErr[id]; err != nil {
		return err
	}
	f.reannounced = append(f.reannounced, id)
	return nil
}

func (f *fakeQBBackend) PatchOptions(_ context.Context, id task.TaskID, patch option.TaskOptionsPatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.patchOptErr != nil {
		return f.patchOptErr
	}
	f.taskPatchCalls = append(f.taskPatchCalls, fakeTaskPatchCall{id: id, patch: patch.Clone()})
	for _, t := range f.tasks {
		if t.ID != id {
			continue
		}
		t.Options = t.Options.ApplyPatch(patch)
		if sel, ok := patch.SelectFile.Get(); ok {
			for i := range t.Files {
				idx := t.Files[i].Index
				if idx < 0 {
					idx = i
				}
				t.Files[i].Selected = sel.Contains(idx)
			}
		}
	}
	return nil
}

func (f *fakeQBBackend) SetFilePriorities(_ context.Context, id task.TaskID, priorities map[int]int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.filePrioErr != nil {
		return f.filePrioErr
	}
	f.filePrioCalls = append(f.filePrioCalls, fakeFilePrioCall{id: id, prios: maps.Clone(priorities)})
	return nil
}

func (f *fakeQBBackend) MovePosition(_ context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.movePosErr[id]; err != nil {
		return 0, err
	}
	f.queuePosCalls = append(f.queuePosCalls, fakeQueuePosCall{id: id, pos: pos, origin: origin})
	return pos, nil
}

func (f *fakeQBBackend) MoveLocation(_ context.Context, id task.TaskID, req engine.MoveLocationRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.moveLocErr != nil {
		return nil, f.moveLocErr
	}
	f.moveLocCalls = append(f.moveLocCalls, fakeMoveLocCall{id: id, req: req})
	for _, t := range f.tasks {
		if t.ID == id {
			cp := t.Clone()
			return &cp, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeQBBackend) RenamePath(_ context.Context, id task.TaskID, req engine.RenamePathRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.renamePathErr != nil {
		return nil, f.renamePathErr
	}
	f.renamePathCall = append(f.renamePathCall, fakeRenamePathCall{id: id, req: req})
	for _, t := range f.tasks {
		if t.ID == id {
			cp := t.Clone()
			return &cp, nil
		}
	}
	return nil, engine.ErrNotFound
}
