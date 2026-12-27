package engine

import (
	"context"
	"fmt"
	"slices"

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

func (f *TasksFacade) Get(ctx context.Context, id task.TaskID) (*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !id.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	t, err := f.engine.sched.GetTask(runCtx, id)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	return t, nil
}

func (f *TasksFacade) FindByInfoHash(ctx context.Context, ih task.InfoHash) ([]*task.Task, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !ih.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed info hash", ErrInvalidOption)
	}
	tasks, err := f.engine.sched.FindByInfoHash(runCtx, ih)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	if len(tasks) == 0 {
		return []*task.Task{}, nil
	}
	return tasks, nil
}

func (f *TasksFacade) Files(ctx context.Context, id task.TaskID) ([]task.TaskFile, error) {
	t, err := f.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(t.Files) == 0 {
		return []task.TaskFile{}, nil
	}
	return slices.Clone(t.Files), nil
}

func (f *TasksFacade) URIs(ctx context.Context, id task.TaskID) ([]string, error) {
	t, err := f.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(t.URIs) == 0 {
		return []string{}, nil
	}
	return slices.Clone(t.URIs), nil
}

func (f *TasksFacade) Peers(ctx context.Context, id task.TaskID) ([]PeerInfo, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !id.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	peers, err := f.engine.sched.GetPeers(runCtx, id)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	if len(peers) == 0 {
		return []PeerInfo{}, nil
	}
	return slices.Clone(peers), nil
}

func (f *TasksFacade) Servers(ctx context.Context, id task.TaskID) ([]ServerInfo, error) {
	if !f.IsValid() {
		return nil, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	if !id.IsValid() {
		return nil, fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	raw, err := f.engine.sched.GetServers(runCtx, id)
	if err != nil {
		return nil, f.engine.mapOpErr(runCtx, err)
	}
	if len(raw) == 0 {
		return []ServerInfo{}, nil
	}
	return slices.Clone(raw), nil
}

func (f *TasksFacade) Options(ctx context.Context, id task.TaskID) (option.TaskOptions, error) {
	if !f.IsValid() {
		return option.TaskOptions{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return option.TaskOptions{}, err
	}
	defer release()

	if !id.IsValid() {
		return option.TaskOptions{}, fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	t, err := f.engine.sched.GetTask(runCtx, id)
	if err != nil {
		return option.TaskOptions{}, f.engine.mapOpErr(runCtx, err)
	}
	return t.Options.Clone(), nil
}

func (f *TasksFacade) EffectiveOptions(ctx context.Context, id task.TaskID) (option.EffectiveTaskOptions, error) {
	if !f.IsValid() {
		return option.EffectiveTaskOptions{}, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return option.EffectiveTaskOptions{}, err
	}
	defer release()

	if !id.IsValid() {
		return option.EffectiveTaskOptions{}, fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	opts, err := f.engine.sched.GetEffectiveOptions(runCtx, id)
	if err != nil {
		return option.EffectiveTaskOptions{}, f.engine.mapOpErr(runCtx, err)
	}
	return opts, nil
}

func (f *TasksFacade) PatchOptions(ctx context.Context, id task.TaskID, patch option.TaskOptionsPatch) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !id.IsValid() {
		return fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	if cs, ok := patch.Checksum.Get(); ok && !cs.IsValid() {
		return fmt.Errorf("%w: empty or unparsed checksum", ErrInvalidChecksum)
	}
	return f.engine.mapOpErr(runCtx, f.engine.sched.PatchOptions(runCtx, id, patch))
}

func (f *TasksFacade) Pause(ctx context.Context, id task.TaskID, opts PauseOptions) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !id.IsValid() {
		return fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	return f.engine.mapOpErr(runCtx, f.engine.sched.Pause(runCtx, id, opts.Force))
}

func (f *TasksFacade) Resume(ctx context.Context, id task.TaskID) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !id.IsValid() {
		return fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	return f.engine.mapOpErr(runCtx, f.engine.sched.Resume(runCtx, id))
}

func (f *TasksFacade) PauseAll(ctx context.Context, opts PauseOptions) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	return f.engine.mapOpErr(runCtx, f.engine.sched.PauseAll(runCtx, opts.Force))
}

func (f *TasksFacade) ResumeAll(ctx context.Context) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	return f.engine.mapOpErr(runCtx, f.engine.sched.ResumeAll(runCtx))
}

func (f *TasksFacade) PurgeStopped(ctx context.Context) (int64, error) {
	if !f.IsValid() {
		return 0, ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return 0, err
	}
	defer release()

	removed, err := f.engine.sched.PurgeStopped(runCtx)
	if err != nil {
		return 0, f.engine.mapOpErr(runCtx, err)
	}
	return removed, nil
}

func (f *TasksFacade) UpdateURIs(ctx context.Context, id task.TaskID, uris []string) error {
	if !f.IsValid() {
		return ErrEngineClosed
	}
	runCtx, release, err := f.engine.beginOp(ctx)
	if err != nil {
		return err
	}
	defer release()

	if !id.IsValid() {
		return fmt.Errorf("%w: empty or malformed task id", ErrInvalidTaskID)
	}
	return f.engine.mapOpErr(runCtx, f.engine.sched.UpdateURIs(runCtx, id, uris))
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
