package aria2rpc

import (
	"context"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
)

type rpcBackend interface {
	AddURI(ctx context.Context, req engine.AddURIRequest) (*task.Task, error)
	AddTorrent(ctx context.Context, req engine.AddTorrentRequest) (*task.Task, error)
	AddMetalink(ctx context.Context, req engine.AddMetalinkRequest) ([]*task.Task, error)
	GetTask(ctx context.Context, gid task.GID) (*task.Task, error)
	GetPeers(ctx context.Context, gid task.GID) ([]engine.PeerInfo, error)
	GetServers(ctx context.Context, gid task.GID) ([]engine.FileServers, error)
	ChangeURI(ctx context.Context, gid task.GID, fileIndex int, delURIs, addURIs []string, position algebraic.Option[int]) (int, int, error)
	Pause(ctx context.Context, gid task.GID) error
	ForcePause(ctx context.Context, gid task.GID) error
	PauseAll(ctx context.Context) error
	ForcePauseAll(ctx context.Context) error
	Unpause(ctx context.Context, gid task.GID) error
	UnpauseAll(ctx context.Context) error
	Remove(ctx context.Context, gid task.GID) error
	ForceRemove(ctx context.Context, gid task.GID) error
	RemoveDownloadResult(ctx context.Context, gid task.GID) error
	PurgeDownloadResult(ctx context.Context) (int64, error)
	TellActive(ctx context.Context) ([]*task.Task, error)
	TellWaiting(ctx context.Context, offset, num int) ([]*task.Task, error)
	TellStopped(ctx context.Context, offset, num int) ([]*task.Task, error)
	ChangePosition(ctx context.Context, gid task.GID, pos int, how engine.PositionHow) (int, error)
	GetTaskOption(ctx context.Context, gid task.GID) (option.EffectiveTaskOptions, error)
	ChangeTaskOption(ctx context.Context, gid task.GID, layer option.TaskOptionLayer) error
	GetEffectiveGlobalOptions(ctx context.Context) (engine.GlobalOptionsSnapshot, error)
	ChangeGlobalOption(ctx context.Context, layer option.GlobalOptionLayer) error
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

func (b engineBackend) GetTask(ctx context.Context, gid task.GID) (*task.Task, error) {
	return b.eng.Tasks().Get(ctx, gid)
}

func (b engineBackend) GetPeers(ctx context.Context, gid task.GID) ([]engine.PeerInfo, error) {
	return b.eng.Tasks().Peers(ctx, gid)
}

func (b engineBackend) GetServers(ctx context.Context, gid task.GID) ([]engine.FileServers, error) {
	return b.eng.Tasks().Servers(ctx, gid)
}

func (b engineBackend) ChangeURI(
	ctx context.Context,
	gid task.GID,
	fileIndex int,
	delURIs, addURIs []string,
	position algebraic.Option[int],
) (int, int, error) {
	return b.eng.Tasks().ChangeURI(ctx, gid, fileIndex, delURIs, addURIs, position)
}

func (b engineBackend) Pause(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().Pause(ctx, gid)
}

func (b engineBackend) ForcePause(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().ForcePause(ctx, gid)
}

func (b engineBackend) PauseAll(ctx context.Context) error {
	return b.eng.Tasks().PauseAll(ctx)
}

func (b engineBackend) ForcePauseAll(ctx context.Context) error {
	return b.eng.Tasks().ForcePauseAll(ctx)
}

func (b engineBackend) Unpause(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().Unpause(ctx, gid)
}

func (b engineBackend) UnpauseAll(ctx context.Context) error {
	return b.eng.Tasks().UnpauseAll(ctx)
}

func (b engineBackend) Remove(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().Remove(ctx, gid)
}

func (b engineBackend) ForceRemove(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().ForceRemove(ctx, gid)
}

func (b engineBackend) RemoveDownloadResult(ctx context.Context, gid task.GID) error {
	return b.eng.Tasks().RemoveDownloadResult(ctx, gid)
}

func (b engineBackend) PurgeDownloadResult(ctx context.Context) (int64, error) {
	return b.eng.Tasks().PurgeDownloadResult(ctx)
}

func (b engineBackend) TellActive(ctx context.Context) ([]*task.Task, error) {
	return b.eng.Queue().TellActive(ctx)
}

func (b engineBackend) TellWaiting(ctx context.Context, offset, num int) ([]*task.Task, error) {
	return b.eng.Queue().TellWaiting(ctx, offset, num)
}

func (b engineBackend) TellStopped(ctx context.Context, offset, num int) ([]*task.Task, error) {
	return b.eng.Queue().TellStopped(ctx, offset, num)
}

func (b engineBackend) ChangePosition(ctx context.Context, gid task.GID, pos int, how engine.PositionHow) (int, error) {
	return b.eng.Queue().ChangePosition(ctx, gid, pos, how)
}

func (b engineBackend) GetTaskOption(ctx context.Context, gid task.GID) (option.EffectiveTaskOptions, error) {
	return b.eng.Options().GetTaskOption(ctx, gid)
}

func (b engineBackend) ChangeTaskOption(ctx context.Context, gid task.GID, layer option.TaskOptionLayer) error {
	return b.eng.Options().ChangeTaskOption(ctx, gid, layer)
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

func (b engineBackend) SubscribeEvents(ctx context.Context) (*events.SystemSubscription, error) {
	return b.eng.Events().Subscribe(ctx)
}

func (b engineBackend) EnabledProtocols() []task.Protocol {
	return b.eng.EnabledProtocols()
}
