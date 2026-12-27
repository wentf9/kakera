package aria2rpc

import (
	"context"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
)

type rpcBackend interface {
	AddURI(ctx context.Context, req engine.AddURIRequest) (*task.Task, error)
	AddTorrent(ctx context.Context, req engine.AddTorrentRequest) (*task.Task, error)
	AddMetalink(ctx context.Context, req engine.AddMetalinkRequest) ([]*task.Task, error)
	GetTask(ctx context.Context, id task.TaskID) (*task.Task, error)
	Search(ctx context.Context, filter engine.TaskFilter) (engine.SearchResult, error)
	GetPeers(ctx context.Context, id task.TaskID) ([]engine.PeerInfo, error)
	GetServers(ctx context.Context, id task.TaskID) ([]engine.ServerInfo, error)
	Trackers(ctx context.Context, id task.TaskID) ([]engine.TrackerInfo, error)
	UpdateURIs(ctx context.Context, id task.TaskID, uris []string) error
	Pause(ctx context.Context, id task.TaskID, opts engine.PauseOptions) error
	PauseAll(ctx context.Context, opts engine.PauseOptions) error
	Resume(ctx context.Context, id task.TaskID) error
	ResumeAll(ctx context.Context) error
	Remove(ctx context.Context, id task.TaskID, opts engine.RemoveOptions) (engine.RemoveResult, error)
	PurgeStopped(ctx context.Context) (int64, error)
	MovePosition(ctx context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error)
	EffectiveOptions(ctx context.Context, id task.TaskID) (option.EffectiveTaskOptions, error)
	PatchOptions(ctx context.Context, id task.TaskID, patch option.TaskOptionsPatch) error
	GlobalStat(ctx context.Context) (engine.GlobalStat, error)
	SubscribeEvents(ctx context.Context) (*events.SystemSubscription, error)
	EnabledProtocols() []task.Protocol
}

type engineBackend struct {
	eng *engine.Engine
}

var _ rpcBackend = engineBackend{}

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

func (b engineBackend) Search(ctx context.Context, filter engine.TaskFilter) (engine.SearchResult, error) {
	return b.eng.Tasks().Search(ctx, filter)
}

func (b engineBackend) GetPeers(ctx context.Context, id task.TaskID) ([]engine.PeerInfo, error) {
	return b.eng.Tasks().Peers(ctx, id)
}

func (b engineBackend) GetServers(ctx context.Context, id task.TaskID) ([]engine.ServerInfo, error) {
	return b.eng.Tasks().Servers(ctx, id)
}

func (b engineBackend) Trackers(ctx context.Context, id task.TaskID) ([]engine.TrackerInfo, error) {
	return b.eng.Tasks().Trackers(ctx, id)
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

func (b engineBackend) Remove(ctx context.Context, id task.TaskID, opts engine.RemoveOptions) (engine.RemoveResult, error) {
	return b.eng.Tasks().Remove(ctx, id, opts)
}

func (b engineBackend) PurgeStopped(ctx context.Context) (int64, error) {
	return b.eng.Tasks().PurgeStopped(ctx)
}

func (b engineBackend) MovePosition(ctx context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error) {
	return b.eng.Queue().MovePosition(ctx, id, pos, origin)
}

func (b engineBackend) EffectiveOptions(ctx context.Context, id task.TaskID) (option.EffectiveTaskOptions, error) {
	return b.eng.Tasks().EffectiveOptions(ctx, id)
}

func (b engineBackend) PatchOptions(ctx context.Context, id task.TaskID, patch option.TaskOptionsPatch) error {
	return b.eng.Tasks().PatchOptions(ctx, id, patch)
}

func (b engineBackend) GlobalStat(ctx context.Context) (engine.GlobalStat, error) {
	return b.eng.Stats().GlobalStat(ctx)
}

func (b engineBackend) SubscribeEvents(ctx context.Context) (*events.SystemSubscription, error) {
	return b.eng.Events().Subscribe(ctx)
}

func (b engineBackend) EnabledProtocols() []task.Protocol {
	return b.eng.EnabledProtocols()
}
