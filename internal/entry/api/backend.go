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
	GetTask(ctx context.Context, gid task.GID) (*task.Task, error)
	GetPeers(ctx context.Context, gid task.GID) ([]engine.PeerInfo, error)
	SearchTasks(ctx context.Context, filter engine.TaskFilter) (engine.SearchResult, error)
	UpdateURIs(ctx context.Context, gid task.GID, uris []string) error
	Pause(ctx context.Context, gid task.GID) error
	ForcePause(ctx context.Context, gid task.GID) error
	Unpause(ctx context.Context, gid task.GID) error
	Recheck(ctx context.Context, gid task.GID) error
	FinishRecording(ctx context.Context, gid task.GID) error
	Remove(ctx context.Context, gid task.GID) error
	ForceRemove(ctx context.Context, gid task.GID) error
	RemoveWithOptions(ctx context.Context, gid task.GID, opts engine.RemoveOptions) (engine.RemoveResult, error)
	RemoveDownloadResult(ctx context.Context, gid task.GID) error
	GetTaskOption(ctx context.Context, gid task.GID) (option.EffectiveTaskOptions, error)
	ChangeTaskOption(ctx context.Context, gid task.GID, layer option.TaskOptionLayer) error
	SetFilePriorities(ctx context.Context, gid task.GID, priorities map[int]int) error
	GetEffectiveGlobalOptions(ctx context.Context) (engine.GlobalOptionsSnapshot, error)
	ChangeGlobalOption(ctx context.Context, layer option.GlobalOptionLayer) error
	GlobalStat(ctx context.Context) (engine.GlobalStat, error)
	StateCounts(ctx context.Context) (engine.StateCounts, error)
	SubscribeEvents(ctx context.Context) (*events.SystemSubscription, error)
	EnabledProtocols() []task.Protocol
	CreateCategory(ctx context.Context, req engine.CreateCategoryRequest) (engine.CategorySummary, error)
	GetCategory(ctx context.Context, name task.CategoryName) (engine.CategorySummary, error)
	ListCategories(ctx context.Context) ([]engine.CategorySummary, error)
	UpdateCategory(ctx context.Context, name task.CategoryName, opts option.CategoryOptionLayer) (engine.CategorySummary, error)
	PatchCategory(ctx context.Context, name task.CategoryName, patch engine.CategoryOptionPatch) (engine.CategorySummary, error)
	DeleteCategory(ctx context.Context, name task.CategoryName) (int64, error)
	CreateTags(ctx context.Context, names []task.TagName) ([]task.TagSummary, error)
	ListTags(ctx context.Context) ([]task.TagSummary, error)
	DeleteTag(ctx context.Context, name task.TagName) (int64, error)
	SetTaskCategory(ctx context.Context, gid task.GID, category algebraic.Option[task.CategoryName]) (*task.Task, error)
	SetTaskTags(ctx context.Context, gid task.GID, tags []task.TagName) (*task.Task, error)
	AddTaskTags(ctx context.Context, gid task.GID, tags []task.TagName) (*task.Task, error)
	RemoveTaskTags(ctx context.Context, gid task.GID, tags []task.TagName) (*task.Task, error)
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

func (b engineBackend) GetTask(ctx context.Context, gid task.GID) (*task.Task, error) {
	return b.eng.Tasks().Get(ctx, gid)
}

func (b engineBackend) GetPeers(ctx context.Context, gid task.GID) ([]engine.PeerInfo, error) {
	return b.eng.Tasks().Peers(ctx, gid)
}

func (b engineBackend) SearchTasks(ctx context.Context, filter engine.TaskFilter) (engine.SearchResult, error) {
	return b.eng.Tasks().Search(ctx, filter)
}

func (b engineBackend) UpdateURIs(ctx context.Context, gid task.GID, uris []string) error {
	return b.eng.Tasks().UpdateURIs(ctx, gid, uris)
}

func (b engineBackend) Pause(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().Pause(ctx, gid)
}

func (b engineBackend) ForcePause(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().ForcePause(ctx, gid)
}

func (b engineBackend) Unpause(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().Unpause(ctx, gid)
}

func (b engineBackend) Recheck(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().Recheck(ctx, gid)
}

func (b engineBackend) FinishRecording(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().FinishRecording(ctx, gid)
}

func (b engineBackend) Remove(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().Remove(ctx, gid)
}

func (b engineBackend) ForceRemove(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().ForceRemove(ctx, gid)
}

func (b engineBackend) RemoveWithOptions(ctx context.Context, gid task.GID, opts engine.RemoveOptions) (engine.RemoveResult, error) {
	return b.eng.Tasks().RemoveWithOptions(ctx, gid, opts)
}

func (b engineBackend) RemoveDownloadResult(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().RemoveDownloadResult(ctx, gid)
}

func (b engineBackend) GetTaskOption(ctx context.Context, gid task.GID) (option.EffectiveTaskOptions, error) {
	return b.eng.Options().GetTaskOption(ctx, gid)
}

func (b engineBackend) ChangeTaskOption(ctx context.Context, gid task.GID, layer option.TaskOptionLayer) error {
	return b.eng.Options().ChangeTaskOption(ctx, gid, layer)
}

func (b engineBackend) SetFilePriorities(ctx context.Context, gid task.GID, priorities map[int]int) error {
	return b.eng.Tasks().SetFilePriorities(ctx, gid, priorities)
}

func (b engineBackend) GetEffectiveGlobalOptions(ctx context.Context) (engine.GlobalOptionsSnapshot, error) {
	return b.eng.Options().GetEffectiveGlobalOptions(ctx)
}

func (b engineBackend) ChangeGlobalOption(ctx context.Context, layer option.GlobalOptionLayer) error {
	return b.eng.Options().ChangeGlobalOption(ctx, layer)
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

func (b engineBackend) UpdateCategory(ctx context.Context, name task.CategoryName, opts option.CategoryOptionLayer) (engine.CategorySummary, error) {
	return b.eng.Categories().Update(ctx, name, opts)
}

func (b engineBackend) PatchCategory(ctx context.Context, name task.CategoryName, patch engine.CategoryOptionPatch) (engine.CategorySummary, error) {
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

func (b engineBackend) SetTaskCategory(ctx context.Context, gid task.GID, category algebraic.Option[task.CategoryName]) (*task.Task, error) {
	return b.eng.Tasks().SetCategory(ctx, gid, category)
}

func (b engineBackend) SetTaskTags(ctx context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	return b.eng.Tasks().SetTags(ctx, gid, tags)
}

func (b engineBackend) AddTaskTags(ctx context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	return b.eng.Tasks().AddTags(ctx, gid, tags)
}

func (b engineBackend) RemoveTaskTags(ctx context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	return b.eng.Tasks().RemoveTags(ctx, gid, tags)
}
