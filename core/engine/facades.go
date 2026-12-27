package engine

import (
	"context"
	"fmt"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/internal/scheduler"
)

//kakera:opaque
//kakera:failclosed
type TasksFacade struct {
	engine *Engine
}

func (f *TasksFacade) IsValid() bool {
	return f != nil && f.engine.IsValid()
}

func (f *TasksFacade) AddURI(ctx context.Context, req AddURIRequest) (*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if cs, ok := req.Options.Checksum.Get(); ok && !cs.IsValid() {
		return nil, fmt.Errorf("%w: empty or unparsed checksum", ErrInvalidChecksum)
	}
	t, err := f.engine.sched.AddURI(runCtx, scheduler.AddURIRequest{
		URIs:     req.URIs,
		Options:  req.Options,
		Category: req.Category,
		Tags:     slices.Clone(req.Tags),
		Position: req.Position,
		InfoHash: req.InfoHash,
		MetaBlob: req.MetaBlob,
		Name:     req.Name,
		Paused:   req.Paused,
	})
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return t, nil
}

func (f *TasksFacade) AddTorrent(ctx context.Context, req AddTorrentRequest) (*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if cs, ok := req.Options.Checksum.Get(); ok && !cs.IsValid() {
		return nil, fmt.Errorf("%w: empty or unparsed checksum", ErrInvalidChecksum)
	}
	t, err := f.engine.sched.AddTorrent(runCtx, scheduler.AddTorrentRequest{
		MetaBlob: req.MetaBlob,
		URIs:     req.URIs,
		Options:  req.Options,
		Category: req.Category,
		Tags:     slices.Clone(req.Tags),
		Position: req.Position,
		Paused:   req.Paused,
	})
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return t, nil
}

func (f *TasksFacade) Get(ctx context.Context, gid task.GID) (*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	t, err := f.engine.sched.GetTask(runCtx, gid)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return t, nil
}

func (f *TasksFacade) Files(ctx context.Context, gid task.GID) ([]task.TaskFile, error) {
	t, err := f.Get(ctx, gid)
	if err != nil {
		return nil, err
	}
	if len(t.Files) == 0 {
		return []task.TaskFile{}, nil
	}
	return slices.Clone(t.Files), nil
}

func (f *TasksFacade) URIs(ctx context.Context, gid task.GID) ([]string, error) {
	t, err := f.Get(ctx, gid)
	if err != nil {
		return nil, err
	}
	if len(t.URIs) == 0 {
		return []string{}, nil
	}
	return slices.Clone(t.URIs), nil
}

func (f *TasksFacade) Peers(ctx context.Context, gid task.GID) ([]PeerInfo, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	peers, err := f.engine.sched.GetPeers(runCtx, gid)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	if len(peers) == 0 {
		return []PeerInfo{}, nil
	}
	return slices.Clone(peers), nil
}

func (f *TasksFacade) Servers(ctx context.Context, gid task.GID) ([]FileServers, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	raw, err := f.engine.sched.GetServers(runCtx, gid)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	out := make([]FileServers, len(raw))
	for i, fs := range raw {
		srvs := slices.Clone(fs.Servers)
		if srvs == nil {
			srvs = []ServerInfo{}
		}
		out[i] = FileServers{
			Index:   fs.Index,
			Servers: srvs,
		}
	}
	return out, nil
}

func (f *TasksFacade) Pause(ctx context.Context, gid task.GID) error {
	return f.pause(ctx, gid, false)
}

func (f *TasksFacade) ForcePause(ctx context.Context, gid task.GID) error {
	return f.pause(ctx, gid, true)
}

func (f *TasksFacade) pause(ctx context.Context, gid task.GID, force bool) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !gid.IsValid() {
		return fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	return f.engine.mapOpErr(runCtx, f.engine.sched.Pause(runCtx, gid, force))
}

func (f *TasksFacade) Unpause(ctx context.Context, gid task.GID) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !gid.IsValid() {
		return fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	return f.engine.mapOpErr(runCtx, f.engine.sched.Unpause(runCtx, gid))
}

func (f *TasksFacade) PauseAll(ctx context.Context) error {
	return f.pauseAll(ctx, false)
}

func (f *TasksFacade) ForcePauseAll(ctx context.Context) error {
	return f.pauseAll(ctx, true)
}

func (f *TasksFacade) pauseAll(ctx context.Context, force bool) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	return f.engine.mapOpErr(runCtx, f.engine.sched.PauseAll(runCtx, force))
}

func (f *TasksFacade) UnpauseAll(ctx context.Context) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	return f.engine.mapOpErr(runCtx, f.engine.sched.UnpauseAll(runCtx))
}

func (f *TasksFacade) Remove(ctx context.Context, gid task.GID) error {
	return f.remove(ctx, gid, false)
}

func (f *TasksFacade) ForceRemove(ctx context.Context, gid task.GID) error {
	return f.remove(ctx, gid, true)
}

func (f *TasksFacade) remove(ctx context.Context, gid task.GID, force bool) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !gid.IsValid() {
		return fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	return f.engine.mapOpErr(runCtx, f.engine.sched.Remove(runCtx, gid, force))
}

func (f *TasksFacade) RemoveDownloadResult(ctx context.Context, gid task.GID) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !gid.IsValid() {
		return fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	return f.engine.mapOpErr(runCtx, f.engine.sched.RemoveDownloadResult(runCtx, gid))
}

func (f *TasksFacade) PurgeDownloadResult(ctx context.Context) (int64, error) {
	if !f.IsValid() {
		return 0, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return 0, err
	}
	defer release()

	removed, err := f.engine.sched.PurgeDownloadResult(runCtx)
	if err != nil {
		return 0, f.engine.mapOpErr(runCtx, err)
	}
	return removed, nil
}

func (f *TasksFacade) UpdateURIs(ctx context.Context, gid task.GID, uris []string) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !gid.IsValid() {
		return fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	return f.engine.mapOpErr(runCtx, f.engine.sched.UpdateURIs(runCtx, gid, uris))
}

func (f *TasksFacade) ChangeURI(
	ctx context.Context,
	gid task.GID,
	fileIndex int,
	delURIs, addURIs []string,
	position algebraic.Option[int],
) (int, int, error) {
	if !f.IsValid() {
		return 0, 0, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer release()

	if !gid.IsValid() {
		return 0, 0, fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	deleted, added, err := f.engine.sched.ChangeURI(runCtx, gid, fileIndex, delURIs, addURIs, position)
	if err != nil {
		return 0, 0, f.engine.mapOpErr(runCtx, err)
	}
	return deleted, added, nil
}

//kakera:opaque
//kakera:failclosed
type QueueFacade struct {
	engine *Engine
}

func (f *QueueFacade) IsValid() bool {
	return f != nil && f.engine.IsValid()
}

func (f *QueueFacade) TellActive(ctx context.Context) ([]*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	tasks, err := f.engine.sched.TellActive(runCtx)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return tasks, nil
}

func (f *QueueFacade) TellWaiting(ctx context.Context, offset, num int) ([]*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	tasks, err := f.engine.sched.TellWaiting(runCtx, offset, num)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return tasks, nil
}

func (f *QueueFacade) TellStopped(ctx context.Context, offset, num int) ([]*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	tasks, err := f.engine.sched.TellStopped(runCtx, offset, num)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return tasks, nil
}

func (f *QueueFacade) ChangePosition(ctx context.Context, gid task.GID, pos int, how PositionHow) (int, error) {
	if !f.IsValid() {
		return 0, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return 0, err
	}
	defer release()

	if !gid.IsValid() {
		return 0, fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	schedHow, err := toSchedulerPositionHow(how)
	if err != nil {
		return 0, err
	}
	newPos, err := f.engine.sched.ChangePosition(runCtx, gid, pos, schedHow)
	if err != nil {
		return 0, f.engine.mapOpErr(runCtx, err)
	}
	return newPos, nil
}

//kakera:opaque
//kakera:failclosed
type OptionsFacade struct {
	engine *Engine
}

func (f *OptionsFacade) IsValid() bool {
	return f != nil && f.engine.IsValid()
}

func (f *OptionsFacade) GetTaskOption(ctx context.Context, gid task.GID) (option.EffectiveTaskOptions, error) {
	if !f.IsValid() {
		return option.EffectiveTaskOptions{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return option.EffectiveTaskOptions{}, err
	}
	defer release()

	if !gid.IsValid() {
		return option.EffectiveTaskOptions{}, fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	opts, err := f.engine.sched.GetEffectiveOptions(runCtx, gid)
	if err != nil {
		return option.EffectiveTaskOptions{}, f.engine.mapOpErr(runCtx, err)
	}
	return opts, nil
}

func (f *OptionsFacade) GetTaskOptionLayer(ctx context.Context, gid task.GID) (option.TaskOptionLayer, error) {
	if !f.IsValid() {
		return option.TaskOptionLayer{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return option.TaskOptionLayer{}, err
	}
	defer release()

	if !gid.IsValid() {
		return option.TaskOptionLayer{}, fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	t, err := f.engine.sched.GetTask(runCtx, gid)
	if err != nil {
		return option.TaskOptionLayer{}, f.engine.mapOpErr(runCtx, err)
	}
	return t.Options.Clone(), nil
}

func (f *OptionsFacade) ChangeTaskOption(ctx context.Context, gid task.GID, layer option.TaskOptionLayer) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !gid.IsValid() {
		return fmt.Errorf("%w: empty or malformed gid", ErrInvalidGID)
	}
	if cs, ok := layer.Checksum.Get(); ok && !cs.IsValid() {
		return fmt.Errorf("%w: empty or unparsed checksum", ErrInvalidChecksum)
	}
	return f.engine.mapOpErr(runCtx, f.engine.sched.ChangeOption(runCtx, gid, layer))
}

func (f *OptionsFacade) GetGlobalOption(ctx context.Context) (option.EffectiveGlobalOptions, error) {
	if !f.IsValid() {
		return option.EffectiveGlobalOptions{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return option.EffectiveGlobalOptions{}, err
	}
	defer release()

	eff, _, err := f.engine.sched.GetGlobalOptions(runCtx)
	if err != nil {
		return option.EffectiveGlobalOptions{}, f.engine.mapOpErr(runCtx, err)
	}
	return eff, nil
}

func (f *OptionsFacade) GetEffectiveGlobalOptions(ctx context.Context) (GlobalOptionsSnapshot, error) {
	if !f.IsValid() {
		return GlobalOptionsSnapshot{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return GlobalOptionsSnapshot{}, err
	}
	defer release()

	snap, err := f.engine.sched.GetEffectiveGlobalOptions(runCtx)
	if err != nil {
		return GlobalOptionsSnapshot{}, f.engine.mapOpErr(runCtx, err)
	}
	return GlobalOptionsSnapshot{
		Global:   snap.Global,
		Defaults: snap.Defaults.Clone(),
	}, nil
}

func (f *OptionsFacade) GetGlobalOptionLayer(ctx context.Context) (option.GlobalOptionLayer, error) {
	if !f.IsValid() {
		return option.GlobalOptionLayer{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return option.GlobalOptionLayer{}, err
	}
	defer release()

	_, dyn, err := f.engine.sched.GetGlobalOptions(runCtx)
	if err != nil {
		return option.GlobalOptionLayer{}, f.engine.mapOpErr(runCtx, err)
	}
	return dyn, nil
}

func (f *OptionsFacade) ChangeGlobalOption(ctx context.Context, layer option.GlobalOptionLayer) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	return f.engine.mapOpErr(runCtx, f.engine.sched.ChangeGlobalOption(runCtx, layer))
}

func (f *OptionsFacade) ReloadStaticConfig(ctx context.Context, upd StaticConfigUpdate) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !upd.DefaultTargetDir.IsValid() {
		return fmt.Errorf("%w: DefaultTargetDir is required", ErrInvalidConfig)
	}
	dupPolicy, err := toSchedulerDuplicatePolicy(upd.DuplicatePolicy)
	if err != nil {
		return err
	}
	return f.engine.mapOpErr(runCtx, f.engine.sched.UpdateStaticConfig(runCtx, scheduler.StaticConfigUpdate{
		YAMLLayer:        upd.YAMLLayer,
		DefaultTargetDir: upd.DefaultTargetDir,
		DefaultTempDir:   upd.DefaultTempDir,
		DuplicatePolicy:  dupPolicy,
	}))
}

//kakera:opaque
//kakera:failclosed
type StatsFacade struct {
	engine *Engine
}

func (f *StatsFacade) IsValid() bool {
	return f != nil && f.engine.IsValid()
}

func (f *StatsFacade) GlobalStat(ctx context.Context) (GlobalStat, error) {
	if !f.IsValid() {
		return GlobalStat{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return GlobalStat{}, err
	}
	defer release()

	stat, err := f.engine.sched.GlobalStat(runCtx)
	if err != nil {
		return GlobalStat{}, f.engine.mapOpErr(runCtx, err)
	}
	return stat, nil
}

//kakera:opaque
//kakera:failclosed
type EventsFacade struct {
	engine *Engine
}

func (f *EventsFacade) IsValid() bool {
	return f != nil && f.engine.IsValid()
}

func (f *EventsFacade) Subscribe(ctx context.Context) (*events.SystemSubscription, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	sub, err := f.engine.bus.Subscribe()
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return sub, nil
}

func (f *EventsFacade) SubscribeWithBuffer(ctx context.Context, buffer int) (*events.SystemSubscription, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	sub, err := f.engine.bus.SubscribeWithBuffer(buffer)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return sub, nil
}

func (f *EventsFacade) Bus() *events.SystemBus {
	if !f.IsValid() {
		return nil
	}
	return f.engine.bus
}

func (f *EventsFacade) Stream() *events.OperationStream {
	if !f.IsValid() {
		return nil
	}
	return f.engine.stream
}
