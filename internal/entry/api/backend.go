package api

import (
	"context"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
)

type apiBackend interface {
	AddURI(ctx context.Context, req engine.AddURIRequest) (*task.Task, error)
	AddTorrent(ctx context.Context, req engine.AddTorrentRequest) (*task.Task, error)
	AddMetalink(ctx context.Context, req engine.AddMetalinkRequest) ([]*task.Task, error)
	GetTask(ctx context.Context, id task.TaskID) (*task.Task, error)
	GetPeers(ctx context.Context, id task.TaskID) ([]engine.PeerInfo, error)
	GetServers(ctx context.Context, id task.TaskID) ([]engine.ServerInfo, error)
	GetTrackers(ctx context.Context, id task.TaskID) ([]engine.TrackerInfo, error)
	Reannounce(ctx context.Context, id task.TaskID) error
	SearchTasks(ctx context.Context, filter engine.TaskFilter) (engine.SearchResult, error)
	UpdateURIs(ctx context.Context, id task.TaskID, uris []string) error
	Pause(ctx context.Context, id task.TaskID, opts engine.PauseOptions) error
	PauseAll(ctx context.Context, opts engine.PauseOptions) error
	Resume(ctx context.Context, id task.TaskID) error
	ResumeAll(ctx context.Context) error
	Recheck(ctx context.Context, id task.TaskID) error
	FinishRecording(ctx context.Context, id task.TaskID) error
	Remove(ctx context.Context, id task.TaskID, opts engine.RemoveOptions) (engine.RemoveResult, error)
	PurgeStopped(ctx context.Context) (int64, error)
	MovePosition(ctx context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error)
	MoveLocation(ctx context.Context, id task.TaskID, req engine.MoveLocationRequest) (*task.Task, error)
	GetTaskOptions(ctx context.Context, id task.TaskID) (option.TaskOptions, error)
	GetEffectiveTaskOptions(ctx context.Context, id task.TaskID) (option.EffectiveTaskOptions, error)
	PatchTaskOptions(ctx context.Context, id task.TaskID, patch option.TaskOptionsPatch) error
	SetFilePriorities(ctx context.Context, id task.TaskID, priorities map[int]int) error
	GlobalStat(ctx context.Context) (engine.GlobalStat, error)
	StateCounts(ctx context.Context) (engine.StateCounts, error)
	SubscribeEvents(ctx context.Context) (*events.SystemSubscription, error)
	EnabledProtocols() []task.Protocol
	CreateCategory(ctx context.Context, req engine.CreateCategoryRequest) (engine.CategorySummary, error)
	GetCategory(ctx context.Context, name task.CategoryName) (engine.CategorySummary, error)
	ListCategories(ctx context.Context) ([]engine.CategorySummary, error)
	UpdateCategory(ctx context.Context, name task.CategoryName, opts option.CategoryOptions) (engine.CategorySummary, error)
	PatchCategory(ctx context.Context, name task.CategoryName, patch option.CategoryOptionsPatch) (engine.CategorySummary, error)
	DeleteCategory(ctx context.Context, name task.CategoryName) (int64, error)
	CreateTags(ctx context.Context, names []task.TagName) ([]task.TagSummary, error)
	ListTags(ctx context.Context) ([]task.TagSummary, error)
	DeleteTag(ctx context.Context, name task.TagName) (int64, error)
	SetTaskCategory(ctx context.Context, id task.TaskID, category algebraic.Option[task.CategoryName]) (*task.Task, error)
	SetTaskTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error)
	AddTaskTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error)
	RemoveTaskTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error)
}

type engineBackend struct {
	eng *engine.Engine
}

var _ apiBackend = engineBackend{}

func (b engineBackend) AddURI(ctx context.Context, req engine.AddURIRequest) (*task.Task, error) {
	return b.eng.Tasks().AddURI(ctx, req)
}

func (b engineBackend) AddTorrent(ctx context.Context, req engine.AddTorrentRequest) (*task.Task, error) {
	return b.eng.Tasks().AddTorrent(ctx, req)
}

func (b engineBackend) AddMetalink(ctx context.Context, req engine.AddMetalinkRequest) ([]*task.Task, error) {
	return b.eng.Tasks().AddMetalink(ctx, req)
}

func (b engineBackend) GetTask(ctx context.Context, id task.TaskID) (*task.Task, error) {
	return b.eng.Tasks().Get(ctx, id)
}

func (b engineBackend) GetPeers(ctx context.Context, id task.TaskID) ([]engine.PeerInfo, error) {
	return b.eng.Tasks().Peers(ctx, id)
}

func (b engineBackend) GetServers(ctx context.Context, id task.TaskID) ([]engine.ServerInfo, error) {
	return b.eng.Tasks().Servers(ctx, id)
}

func (b engineBackend) GetTrackers(ctx context.Context, id task.TaskID) ([]engine.TrackerInfo, error) {
	return b.eng.Tasks().Trackers(ctx, id)
}

func (b engineBackend) Reannounce(ctx context.Context, id task.TaskID) error {
	return b.eng.Tasks().Reannounce(ctx, id)
}

func (b engineBackend) SearchTasks(ctx context.Context, filter engine.TaskFilter) (engine.SearchResult, error) {
	return b.eng.Tasks().Search(ctx, filter)
}

func (b engineBackend) UpdateURIs(ctx context.Context, id task.TaskID, uris []string) error {
	return b.eng.Tasks().UpdateURIs(ctx, id, uris)
}

func (b engineBackend) Pause(ctx context.Context, id task.TaskID, opts engine.PauseOptions) error {
	return b.eng.Tasks().Pause(ctx, id, opts)
}

func (b engineBackend) PauseAll(ctx context.Context, opts engine.PauseOptions) error {
	return b.eng.Tasks().PauseAll(ctx, opts)
}

func (b engineBackend) Resume(ctx context.Context, id task.TaskID) error {
	return b.eng.Tasks().Resume(ctx, id)
}

func (b engineBackend) ResumeAll(ctx context.Context) error {
	return b.eng.Tasks().ResumeAll(ctx)
}

func (b engineBackend) Recheck(ctx context.Context, id task.TaskID) error {
	return b.eng.Tasks().Recheck(ctx, id)
}

func (b engineBackend) FinishRecording(ctx context.Context, id task.TaskID) error {
	return b.eng.Tasks().FinishRecording(ctx, id)
}

func (b engineBackend) Remove(ctx context.Context, id task.TaskID, opts engine.RemoveOptions) (engine.RemoveResult, error) {
	return b.eng.Tasks().Remove(ctx, id, opts)
}

func (b engineBackend) PurgeStopped(ctx context.Context) (int64, error) {
	return b.eng.Tasks().PurgeStopped(ctx)
}

func (b engineBackend) MovePosition(ctx context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error) {
	return b.eng.Queue().MovePosition(ctx, id, pos, origin)
}

func (b engineBackend) MoveLocation(ctx context.Context, id task.TaskID, req engine.MoveLocationRequest) (*task.Task, error) {
	return b.eng.Tasks().MoveLocation(ctx, id, req)
}

func (b engineBackend) GetTaskOptions(ctx context.Context, id task.TaskID) (option.TaskOptions, error) {
	return b.eng.Tasks().Options(ctx, id)
}

func (b engineBackend) GetEffectiveTaskOptions(ctx context.Context, id task.TaskID) (option.EffectiveTaskOptions, error) {
	return b.eng.Tasks().EffectiveOptions(ctx, id)
}

func (b engineBackend) PatchTaskOptions(ctx context.Context, id task.TaskID, patch option.TaskOptionsPatch) error {
	return b.eng.Tasks().PatchOptions(ctx, id, patch)
}

func (b engineBackend) SetFilePriorities(ctx context.Context, id task.TaskID, priorities map[int]int) error {
	return b.eng.Tasks().SetFilePriorities(ctx, id, priorities)
}

func (b engineBackend) GlobalStat(ctx context.Context) (engine.GlobalStat, error) {
	return b.eng.Stats().GlobalStat(ctx)
}

func (b engineBackend) StateCounts(ctx context.Context) (engine.StateCounts, error) {
	return b.eng.Stats().StateCounts(ctx)
}

func (b engineBackend) SubscribeEvents(ctx context.Context) (*events.SystemSubscription, error) {
	return b.eng.Events().Subscribe(ctx)
}

func (b engineBackend) EnabledProtocols() []task.Protocol {
	return b.eng.EnabledProtocols()
}

func (b engineBackend) CreateCategory(ctx context.Context, req engine.CreateCategoryRequest) (engine.CategorySummary, error) {
	return b.eng.Categories().Create(ctx, req)
}

func (b engineBackend) GetCategory(ctx context.Context, name task.CategoryName) (engine.CategorySummary, error) {
	return b.eng.Categories().Get(ctx, name)
}

func (b engineBackend) ListCategories(ctx context.Context) ([]engine.CategorySummary, error) {
	return b.eng.Categories().List(ctx)
}

func (b engineBackend) UpdateCategory(ctx context.Context, name task.CategoryName, opts option.CategoryOptions) (engine.CategorySummary, error) {
	return b.eng.Categories().Update(ctx, name, opts)
}

func (b engineBackend) PatchCategory(ctx context.Context, name task.CategoryName, patch option.CategoryOptionsPatch) (engine.CategorySummary, error) {
	return b.eng.Categories().Patch(ctx, name, patch)
}

func (b engineBackend) DeleteCategory(ctx context.Context, name task.CategoryName) (int64, error) {
	return b.eng.Categories().Delete(ctx, name)
}

func (b engineBackend) CreateTags(ctx context.Context, names []task.TagName) ([]task.TagSummary, error) {
	return b.eng.Tags().Create(ctx, names)
}

func (b engineBackend) ListTags(ctx context.Context) ([]task.TagSummary, error) {
	return b.eng.Tags().List(ctx)
}

func (b engineBackend) DeleteTag(ctx context.Context, name task.TagName) (int64, error) {
	return b.eng.Tags().Delete(ctx, name)
}

func (b engineBackend) SetTaskCategory(ctx context.Context, id task.TaskID, category algebraic.Option[task.CategoryName]) (*task.Task, error) {
	return b.eng.Tasks().SetCategory(ctx, id, category)
}

func (b engineBackend) SetTaskTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error) {
	return b.eng.Tasks().SetTags(ctx, id, tags)
}

func (b engineBackend) AddTaskTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error) {
	return b.eng.Tasks().AddTags(ctx, id, tags)
}

func (b engineBackend) RemoveTaskTags(ctx context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error) {
	return b.eng.Tasks().RemoveTags(ctx, id, tags)
}
