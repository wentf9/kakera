package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/cli"
)

type directWatchResult struct {
	terminal         bool
	interrupted      bool
	rendererFinished bool
	state            task.TaskStateKind
	errKind          task.ErrorKind
	errMsg           string
}

type directTrackedTask struct {
	id       task.TaskID
	snap     cli.DirectProgressSnapshot
	terminal bool
	state    task.TaskStateKind
	errKind  task.ErrorKind
	errMsg   string
}

type directWatcher struct {
	ctx              context.Context
	eng              *engine.Engine
	clk              ports.Clock
	tasks            []*directTrackedTask
	byID             map[task.TaskID]*directTrackedTask
	startedAt        time.Time
	renderer         *cli.DirectProgressRenderer
	stderr           io.Writer
	renderedOnce     bool
	rendererFinished bool
	liveFinishing    bool
}

func newDirectWatcher(
	ctx context.Context,
	eng *engine.Engine,
	clk ports.Clock,
	initialTasks []*task.Task,
	startedAt time.Time,
	renderer *cli.DirectProgressRenderer,
	stderr io.Writer,
) *directWatcher {
	w := &directWatcher{
		ctx:       ctx,
		eng:       eng,
		clk:       clk,
		tasks:     make([]*directTrackedTask, 0, len(initialTasks)),
		byID:      make(map[task.TaskID]*directTrackedTask, len(initialTasks)),
		startedAt: startedAt,
		renderer:  renderer,
		stderr:    stderr,
	}
	for _, t := range initialTasks {
		if t == nil {
			continue
		}
		item := &directTrackedTask{
			id:       t.ID,
			snap:     taskToProgressSnapshot(t, 0),
			terminal: t.State.IsTerminal(),
			state:    t.State,
			errKind:  t.ErrorKind,
			errMsg:   t.ErrorMessage,
		}
		w.tasks = append(w.tasks, item)
		w.byID[t.ID] = item
	}
	return w
}

func (w *directWatcher) aggregateResult() (directWatchResult, bool) {
	if len(w.tasks) == 0 {
		return directWatchResult{terminal: true, rendererFinished: w.rendererFinished, state: task.StateCompleted}, true
	}
	var firstFailure *directTrackedTask
	for _, item := range w.tasks {
		if !item.terminal {
			return directWatchResult{}, false
		}
		if item.state != task.StateCompleted && firstFailure == nil {
			firstFailure = item
		}
	}
	if firstFailure != nil {
		return directWatchResult{
			terminal:         true,
			rendererFinished: w.rendererFinished,
			state:            firstFailure.state,
			errKind:          firstFailure.errKind,
			errMsg:           firstFailure.errMsg,
		}, true
	}
	return directWatchResult{terminal: true, rendererFinished: w.rendererFinished, state: task.StateCompleted}, true
}

func (w *directWatcher) aggregateSnapshot() cli.DirectProgressSnapshot {
	elapsed := max(w.clk.Now().Sub(w.startedAt), time.Duration(0))
	if len(w.tasks) == 1 {
		snap := w.tasks[0].snap
		snap.Elapsed = elapsed
		return snap
	}
	completedTasks := 0
	var totalLen, doneLen, verifiedLen, upLen, dlSpeed, upSpeed int64
	var conns, seeders int
	state := task.StateCompleted.String()
	for _, item := range w.tasks {
		if item.terminal && item.state == task.StateCompleted {
			completedTasks++
		} else if !item.terminal {
			state = item.snap.State
		}
		if item.snap.TotalLength > 0 {
			totalLen += item.snap.TotalLength
		}
		doneLen += item.snap.CompletedLength
		verifiedLen += item.snap.VerifiedLength
		upLen += item.snap.UploadedLength
		dlSpeed += item.snap.DownloadSpeed
		upSpeed += item.snap.UploadSpeed
		conns += item.snap.Connections
		seeders += item.snap.NumSeeders
	}
	return cli.DirectProgressSnapshot{
		Name:            fmt.Sprintf("metalink (%d/%d completed)", completedTasks, len(w.tasks)),
		Protocol:        "metalink",
		State:           state,
		TotalLength:     totalLen,
		CompletedLength: doneLen,
		VerifiedLength:  verifiedLen,
		UploadedLength:  upLen,
		DownloadSpeed:   dlSpeed,
		UploadSpeed:     upSpeed,
		Connections:     conns,
		NumSeeders:      seeders,
		Elapsed:         elapsed,
	}
}

func (w *directWatcher) emitProgress() {
	if w.renderer == nil {
		return
	}
	_ = w.renderer.Update(w.aggregateSnapshot())
	w.renderedOnce = true
}

func (w *directWatcher) pollOrInterrupt() (directWatchResult, bool, error) {
	for _, item := range w.tasks {
		if item.terminal {
			continue
		}
		res, err := pollDirectTerminalSnapshot(w.ctx, w.eng, item.id, w.clk, w.startedAt, &item.snap)
		if err != nil {
			if w.ctx.Err() != nil {
				return directWatchResult{interrupted: true}, true, nil
			}
			return directWatchResult{}, true, err
		}
		if res.terminal {
			item.terminal = true
			item.state = res.state
			item.errKind = res.errKind
			item.errMsg = res.errMsg
		}
	}
	res, done := w.aggregateResult()
	return res, done, nil
}

func (w *directWatcher) handleEvent(ev events.Event) (directWatchResult, bool, error) {
	if ev == nil || !ev.IsValid() {
		return directWatchResult{}, false, nil
	}
	anyChanged := false
	anyProgress := false
	for _, item := range w.tasks {
		res, stateChanged, progressUpdated := applyDirectEvent(ev, item.id, &item.snap)
		if res.terminal {
			item.terminal = true
			item.state = res.state
			item.errKind = res.errKind
			item.errMsg = res.errMsg
			anyChanged = true
		} else if stateChanged {
			anyChanged = true
		}
		if progressUpdated {
			anyProgress = true
		}
	}
	if res, done := w.aggregateResult(); done {
		return res, true, nil
	}
	if anyChanged {
		if pollRes, done, err := w.pollOrInterrupt(); done {
			return pollRes, true, err
		}
	}
	if !w.renderedOnce && (anyChanged || anyProgress) {
		w.emitProgress()
	}
	return directWatchResult{}, false, nil
}

func (w *directWatcher) handleTick() (directWatchResult, bool, error) {
	if res, done, err := w.pollOrInterrupt(); done {
		return res, true, err
	}
	w.emitProgress()
	return directWatchResult{}, false, nil
}

// handleInterrupt 处理直下模式收到的中断信号：
// 当唯一活跃任务为 HLS 直播流且尚未进入优雅收尾时，先尝试 FinishRecording 优雅交付并停用进度条；
// 否则（非 HLS、普通 VOD 或直播收尾期间第二次 Ctrl+C）先归还中断租约再触发中断/强制中止退出。
// 返回值为 true 表示应立即退出事件循环。
func (w *directWatcher) handleInterrupt(releaseInt func(), triggerInterrupt func(force bool)) (exitNow bool, _ error) {
	if len(w.tasks) == 1 && !w.liveFinishing && !w.tasks[0].terminal {
		item := w.tasks[0]
		if isHLS, _ := w.isHLSProtocol(item); isHLS {
			finishCtx, cancel := context.WithTimeout(context.WithoutCancel(w.ctx), directFinalFetchTimeout)
			err := w.eng.Tasks().FinishRecording(finishCtx, item.id)
			cancel()
			if err == nil {
				w.liveFinishing = true
				if w.renderer != nil {
					_ = w.renderer.Finish()
					w.renderer = nil
					w.rendererFinished = true
				}
				if w.stderr != nil {
					_, _ = fmt.Fprintln(w.stderr, "kakera: stopping live recording gracefully, finalizing output (press Ctrl+C again to force exit)...")
				}
				return false, nil
			}
		}
	}
	force := w.liveFinishing
	// 先归还中断通道租约再触发中断，避免窗口期内后续 SIGINT 落入即将丢弃的 activeCh。
	if releaseInt != nil {
		releaseInt()
	}
	if triggerInterrupt != nil {
		triggerInterrupt(force)
	}
	return true, nil
}

func (w *directWatcher) isHLSProtocol(item *directTrackedTask) (bool, error) {
	if strings.EqualFold(item.snap.Protocol, task.ProtocolHLS.String()) {
		return true, nil
	}
	getCtx, cancel := context.WithTimeout(context.WithoutCancel(w.ctx), directFinalFetchTimeout)
	defer cancel()
	cur, err := w.eng.Tasks().Get(getCtx, item.id)
	if err != nil {
		return false, err
	}
	if cur == nil {
		return false, nil
	}
	return cur.Protocol == task.ProtocolHLS, nil
}

func startDirectEventForwarder(
	nursery *conc.Nursery,
	sub *events.SystemSubscription,
) (<-chan events.Event, error) {
	evCh := make(chan events.Event, directEventChannelBuf)
	err := nursery.Go(func(childCtx context.Context) error {
		defer close(evCh)
		for {
			ev, ok, nextErr := sub.Next(childCtx)
			if nextErr != nil || !ok {
				return nil
			}
			select {
			case evCh <- ev:
			case <-childCtx.Done():
				return nil
			}
		}
	})
	if err != nil {
		return nil, fmt.Errorf("start direct event watcher: %w", err)
	}
	return evCh, nil
}

func watchDirectDownloads(
	gracefulCtx context.Context,
	eng *engine.Engine,
	sub *events.SystemSubscription,
	clk ports.Clock,
	initialTasks []*task.Task,
	startedAt time.Time,
	renderer *cli.DirectProgressRenderer,
	stderr io.Writer,
	isTTY bool,
	intCh <-chan struct{},
	releaseInt func(),
	triggerInterrupt func(force bool),
) (directWatchResult, error) {
	watcher := newDirectWatcher(gracefulCtx, eng, clk, initialTasks, startedAt, renderer, stderr)
	if res, done := watcher.aggregateResult(); done {
		return res, nil
	}

	nursery, err := conc.NewNursery(gracefulCtx)
	if err != nil {
		return directWatchResult{}, fmt.Errorf("create direct watch nursery: %w", err)
	}
	defer func() { _ = nursery.Close() }()

	evCh, err := startDirectEventForwarder(nursery, sub)
	if err != nil {
		return directWatchResult{}, err
	}

	tickInterval := directNonTTYTickInterval
	if isTTY {
		tickInterval = directTTYTickInterval
	}
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	return watcher.runLoop(evCh, intCh, ticker.C, releaseInt, triggerInterrupt)
}

func (w *directWatcher) runLoop(
	evCh <-chan events.Event,
	intCh <-chan struct{},
	tickCh <-chan time.Time,
	releaseInt func(),
	triggerInterrupt func(force bool),
) (directWatchResult, error) {
	for {
		select {
		case <-w.ctx.Done():
			return directWatchResult{interrupted: true, rendererFinished: w.rendererFinished}, nil
		case _, ok := <-intCh:
			if !ok {
				intCh = nil
				continue
			}
			if exitNow, _ := w.handleInterrupt(releaseInt, triggerInterrupt); exitNow {
				return directWatchResult{interrupted: true, rendererFinished: w.rendererFinished}, nil
			}
		case ev, ok := <-evCh:
			if !ok {
				res, done, pollErr := w.pollOrInterrupt()
				if done {
					return res, pollErr
				}
				return directWatchResult{interrupted: w.ctx.Err() != nil, rendererFinished: w.rendererFinished}, nil
			}
			if res, done, evErr := w.handleEvent(ev); done {
				return res, evErr
			}
		case <-tickCh:
			if res, done, tickErr := w.handleTick(); done {
				return res, tickErr
			}
		}
	}
}

func applyDirectEvent(
	ev events.Event,
	id task.TaskID,
	snap *cli.DirectProgressSnapshot,
) (res directWatchResult, stateChanged, progressUpdated bool) {
	if ev == nil || !ev.IsValid() {
		return directWatchResult{}, false, false
	}
	switch e := ev.(type) {
	case *events.TaskAdded:
		return directWatchResult{}, false, false
	case *events.TaskStateChanged:
		if e.TaskID() != id {
			return directWatchResult{}, false, false
		}
		snap.State = e.To().String()
		if e.Protocol().IsValid() {
			snap.Protocol = e.Protocol().String()
		}
		if e.To().IsTerminal() {
			return directWatchResult{terminal: true, state: e.To()}, true, false
		}
		return directWatchResult{}, true, false
	case *events.TaskProgressUpdated:
		if e.TaskID() != id {
			return directWatchResult{}, false, false
		}
		p := e.Progress()
		snap.TotalLength = p.TotalLength
		snap.CompletedLength = p.CompletedLength
		snap.UploadedLength = p.UploadedLength
		snap.DownloadSpeed = p.DownloadSpeed
		snap.UploadSpeed = p.UploadSpeed
		snap.Connections = p.Connections
		snap.NumSeeders = p.NumSeeders
		return directWatchResult{}, false, true
	case *events.TaskCompleted:
		if e.TaskID() != id {
			return directWatchResult{}, false, false
		}
		return directWatchResult{terminal: true, state: task.StateCompleted}, true, false
	case *events.TaskErrored:
		if e.TaskID() != id {
			return directWatchResult{}, false, false
		}
		return directWatchResult{
			terminal: true,
			state:    task.StateError,
			errKind:  e.ErrorKind(),
			errMsg:   e.Message(),
		}, true, false
	case *events.TaskRemoved:
		if e.TaskID() != id {
			return directWatchResult{}, false, false
		}
		return directWatchResult{terminal: true, state: task.StateRemoved}, true, false
	case *events.GlobalConfigChanged:
		return directWatchResult{}, false, false
	case *events.GlobalStatUpdated:
		return directWatchResult{}, false, false
	default:
		return directWatchResult{}, false, false
	}
}

func pollDirectTerminalSnapshot(
	ctx context.Context,
	eng *engine.Engine,
	id task.TaskID,
	clk ports.Clock,
	startedAt time.Time,
	snap *cli.DirectProgressSnapshot,
) (directWatchResult, error) {
	cur, err := eng.Tasks().Get(ctx, id)
	if err != nil {
		return directWatchResult{}, err
	}
	if cur == nil {
		return directWatchResult{}, nil
	}
	*snap = taskToProgressSnapshot(cur, max(clk.Now().Sub(startedAt), time.Duration(0)))
	if cur.State.IsTerminal() {
		return directWatchResult{
			terminal: true,
			state:    cur.State,
			errKind:  cur.ErrorKind,
			errMsg:   cur.ErrorMessage,
		}, nil
	}
	return directWatchResult{}, nil
}

func taskToProgressSnapshot(t *task.Task, elapsed time.Duration) cli.DirectProgressSnapshot {
	if t == nil {
		return cli.DirectProgressSnapshot{Elapsed: elapsed}
	}
	name := strings.TrimSpace(t.Name)
	if name == "" && len(t.URIs) > 0 {
		name = redact.URL(t.URIs[0])
	}
	return cli.DirectProgressSnapshot{
		ID:              t.ID.String(),
		Name:            name,
		Protocol:        t.Protocol.String(),
		State:           t.State.String(),
		TotalLength:     t.Progress.TotalLength,
		CompletedLength: t.Progress.CompletedLength,
		VerifiedLength:  t.Metrics.VerifiedLength,
		UploadedLength:  t.Progress.UploadedLength,
		DownloadSpeed:   t.Metrics.DownloadSpeed,
		UploadSpeed:     t.Metrics.UploadSpeed,
		Connections:     t.Metrics.Connections,
		NumSeeders:      t.Metrics.NumSeeders,
		Elapsed:         elapsed,
	}
}

func toCLITaskDTO(t *task.Task) cli.TaskDTO {
	if t == nil {
		return cli.TaskDTO{Tags: []string{}, URIs: []string{}, Files: []cli.TaskFileDTO{}}
	}
	uris := make([]string, len(t.URIs))
	for i, u := range t.URIs {
		uris[i] = redact.URL(u)
	}
	tags := make([]string, len(t.Tags))
	for i, tg := range t.Tags {
		tags[i] = tg.String()
	}
	files := make([]cli.TaskFileDTO, len(t.Files))
	for i, f := range t.Files {
		filePath, err := osfs.JoinHostPath(t.TargetDir, f.RelPath)
		if err != nil {
			filePath = f.RelPath.SlashPath()
		}
		completed := f.CompletedLength
		if i < len(t.Metrics.FileCompletedLengths) && t.Metrics.FileCompletedLengths[i] > completed {
			completed = t.Metrics.FileCompletedLengths[i]
		}
		files[i] = cli.TaskFileDTO{
			Index:           f.Index,
			Path:            filePath,
			Length:          f.Length,
			CompletedLength: completed,
			Selected:        f.Selected,
			Priority:        f.Priority,
		}
	}
	metrics := cli.TaskMetricsDTO{
		DownloadSpeed: t.Metrics.DownloadSpeed,
		UploadSpeed:   t.Metrics.UploadSpeed,
		Connections:   t.Metrics.Connections,
		NumSeeders:    t.Metrics.NumSeeders,
	}
	if t.State == task.StateVerifying {
		metrics.VerifiedLength = t.Metrics.VerifiedLength
	}
	dto := cli.TaskDTO{
		ID:       t.ID.String(),
		Protocol: t.Protocol.String(),
		State:    t.State.String(),
		Name:     redact.Text(t.Name),
		Tags:     tags,
		URIs:     uris,
		Dir:      t.TargetDir.Raw(),
		Progress: cli.TaskProgressDTO{
			TotalLength:     t.Progress.TotalLength,
			CompletedLength: t.Progress.CompletedLength,
			UploadedLength:  t.Progress.UploadedLength,
		},
		Metrics:      metrics,
		ErrorKind:    t.ErrorKind.String(),
		ErrorMessage: redact.Text(t.ErrorMessage),
		CreatedAt:    formatAPITimestamp(t.CreatedAt),
		UpdatedAt:    formatAPITimestamp(t.UpdatedAt),
		Files:        files,
	}
	if cat, ok := t.Category.Get(); ok && cat.IsValid() {
		dto.Category = cat.String()
	}
	if ih, ok := t.InfoHash.Get(); ok && ih.IsValid() {
		dto.InfoHash = ih.String()
	}
	if completedAt, ok := t.CompletedAt.Get(); ok && !completedAt.IsZero() {
		dto.CompletedAt = formatAPITimestamp(completedAt)
	}
	return dto
}
