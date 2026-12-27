package sys

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/core/ports"
)

const (
	defaultDiskCheckInterval = 30 * time.Second
	minDiskCheckInterval     = time.Second
)

type DiskGuardTask struct {
	ID        task.TaskID
	State     task.TaskStateKind
	TargetDir pathalg.LocalDir
	TempDir   algebraic.Option[pathalg.LocalDir]
}

type DiskSpaceGuardPolicy struct {
	MinFreeBytes  uint64
	CheckInterval algebraic.Duration
	DefaultDirs   []pathalg.LocalDir
}

type DiskSpaceGuardSnapshot struct {
	LowSpace          bool
	MinAvailableBytes uint64
	PausesTotal       uint64
}

type DiskSpaceGuardConfig struct {
	Clock           ports.Clock
	FS              ports.ScopedRootFS
	Policy          DiskSpaceGuardPolicy
	InspectTasks    func(ctx context.Context) ([]DiskGuardTask, error)
	PauseTask       func(ctx context.Context, id task.TaskID) error
	SubscribeEvents func(ctx context.Context) (*events.SystemSubscription, error)
	Logger          *slog.Logger
}

//kakera:opaque
//kakera:failclosed
type DiskSpaceGuardController struct {
	mu                sync.Mutex
	checkMu           sync.Mutex
	valid             bool
	starting          bool
	started           bool
	closed            bool
	clock             ports.Clock
	fs                ports.ScopedRootFS
	policy            DiskSpaceGuardPolicy
	interval          time.Duration
	inspectTasks      func(ctx context.Context) ([]DiskGuardTask, error)
	pauseTask         func(ctx context.Context, id task.TaskID) error
	subscribeEvents   func(ctx context.Context) (*events.SystemSubscription, error)
	logger            *slog.Logger
	nursery           *conc.Nursery
	triggerCh         chan struct{}
	lowSpace          bool
	minAvailableBytes uint64
	pausesTotal       atomic.Uint64
}

func NewDiskSpaceGuardController(cfg DiskSpaceGuardConfig) (*DiskSpaceGuardController, error) {
	if cfg.Clock == nil || cfg.FS == nil || cfg.InspectTasks == nil || cfg.PauseTask == nil {
		return nil, fmt.Errorf("%w: Clock, FS, InspectTasks, and PauseTask are required", ports.ErrInvalidArgument)
	}
	if cfg.Policy.CheckInterval.IsNegative() {
		return nil, fmt.Errorf("%w: CheckInterval must be >= 0", ports.ErrInvalidArgument)
	}
	interval := defaultDiskCheckInterval
	if cfg.Policy.CheckInterval.IsPositive() {
		interval = cfg.Policy.CheckInterval.Std()
		if cfg.Policy.MinFreeBytes > 0 && interval < minDiskCheckInterval {
			return nil, fmt.Errorf("%w: CheckInterval must be >= %s", ports.ErrInvalidArgument, minDiskCheckInterval)
		}
	}
	policy := cfg.Policy
	policy.DefaultDirs = slices.Clone(cfg.Policy.DefaultDirs)
	return &DiskSpaceGuardController{
		valid: true, clock: cfg.Clock, fs: cfg.FS, policy: policy, interval: interval,
		inspectTasks: cfg.InspectTasks, pauseTask: cfg.PauseTask, subscribeEvents: cfg.SubscribeEvents,
		logger: cfg.Logger, triggerCh: make(chan struct{}, 1),
	}, nil
}

func (c *DiskSpaceGuardController) Enabled() bool {
	return c != nil && c.policy.MinFreeBytes > 0
}

func (c *DiskSpaceGuardController) Snapshot() DiskSpaceGuardSnapshot {
	if c == nil {
		return DiskSpaceGuardSnapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return DiskSpaceGuardSnapshot{
		LowSpace: c.lowSpace, MinAvailableBytes: c.minAvailableBytes, PausesTotal: c.pausesTotal.Load(),
	}
}

func (c *DiskSpaceGuardController) Start(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil {
		return ErrSchedulerClosed
	}
	if err := c.beginStart(); err != nil {
		return err
	}
	if !c.Enabled() {
		return c.commitStart(nil, nil, false)
	}
	var sub *events.SystemSubscription
	if c.subscribeEvents != nil {
		s, err := c.subscribeEvents(ctx)
		if err != nil {
			if c.logger != nil {
				c.logger.Warn("disk guard event subscription failed; using timer only", slog.String("error", redact.Error(err)))
			}
		} else {
			sub = s
		}
	}
	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		if sub != nil {
			sub.Close()
		}
		c.abortStart()
		return err
	}
	if err := c.commitStart(nursery, sub, true); err != nil {
		if sub != nil {
			sub.Close()
		}
		_ = nursery.Close()
		return err
	}
	return nil
}

func (c *DiskSpaceGuardController) CheckNow(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if c == nil {
		return ErrSchedulerClosed
	}
	c.mu.Lock()
	valid := c.valid && !c.closed
	c.mu.Unlock()
	if !valid {
		return ErrSchedulerClosed
	}
	if !c.Enabled() {
		return nil
	}
	return c.runCheck(ctx)
}

func (c *DiskSpaceGuardController) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		nursery := c.nursery
		c.mu.Unlock()
		if nursery != nil {
			_ = nursery.Close()
		}
		return nil
	}
	c.closed, c.valid = true, false
	nursery := c.nursery
	c.mu.Unlock()
	if nursery != nil {
		_ = nursery.Close()
	}
	return nil
}

func (c *DiskSpaceGuardController) beginStart() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.closed {
		return ErrSchedulerClosed
	}
	if c.started || c.starting {
		return ErrSchedulerStarted
	}
	c.starting = true
	return nil
}

func (c *DiskSpaceGuardController) abortStart() {
	c.mu.Lock()
	c.starting = false
	c.mu.Unlock()
}

func (c *DiskSpaceGuardController) commitStart(nursery *conc.Nursery, sub *events.SystemSubscription, spawn bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.closed {
		c.starting = false
		return ErrSchedulerClosed
	}
	c.nursery, c.started, c.starting = nursery, true, false
	if !spawn {
		return nil
	}
	if err := nursery.Go(func(runCtx context.Context) error { c.runLoop(runCtx); return nil }); err != nil {
		c.started, c.nursery = false, nil
		return err
	}
	if sub != nil {
		if err := nursery.Go(func(runCtx context.Context) error { c.runEventLoop(runCtx, sub); return nil }); err != nil {
			sub.Close()
			c.started, c.nursery = false, nil
			return err
		}
	}
	return nil
}

func (c *DiskSpaceGuardController) runEventLoop(runCtx context.Context, sub *events.SystemSubscription) {
	defer sub.Close()
	for {
		ev, ok, err := sub.Next(runCtx)
		if !ok || err != nil {
			return
		}
		if shouldTriggerDiskGuard(ev) {
			select {
			case c.triggerCh <- struct{}{}:
			default:
			}
		}
	}
}

func shouldTriggerDiskGuard(ev events.Event) bool {
	switch e := ev.(type) {
	case *events.TaskAdded:
		return e != nil && e.IsValid()
	case *events.TaskStateChanged:
		return e != nil && e.IsValid() && isDiskGuardWatchedState(e.To())
	case *events.TaskProgressUpdated, *events.TaskCompleted, *events.TaskErrored,
		*events.TaskRemoved, *events.GlobalStatUpdated, *events.GlobalConfigChanged:
		return false
	default:
		return false
	}
}

func isDiskGuardWatchedState(s task.TaskStateKind) bool {
	switch s {
	case task.StatePending, task.StateResolving, task.StateActive, task.StateVerifying:
		return true
	case task.StatePaused, task.StateFinalizing, task.StateSeeding,
		task.StateCompleted, task.StateError, task.StateRemoved, task.StateInvalid:
		return false
	default:
		return false
	}
}

func (c *DiskSpaceGuardController) runLoop(runCtx context.Context) {
	if err := c.runCheck(runCtx); err != nil && runCtx.Err() == nil && c.logger != nil {
		c.logger.Warn("disk guard check failed", slog.String("error", redact.Error(err)))
	}
	timer := c.clock.NewTimer(c.interval)
	defer timer.Stop()
	for {
		select {
		case <-runCtx.Done():
			return
		case <-timer.C():
		case <-c.triggerCh:
		}
		if err := c.runCheck(runCtx); err != nil && runCtx.Err() == nil && c.logger != nil {
			c.logger.Warn("disk guard check failed", slog.String("error", redact.Error(err)))
		}
		if runCtx.Err() != nil {
			return
		}
		timer.Reset(c.interval)
	}
}

func (c *DiskSpaceGuardController) runCheck(ctx context.Context) error {
	c.checkMu.Lock()
	defer c.checkMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	tasks, err := c.inspectTasks(ctx)
	if err != nil {
		return err
	}
	flavor := c.fs.LocalPathFlavor()
	watched := collectGuardDirs(c.policy.DefaultDirs, tasks, flavor)
	probe := c.probeGuardDirs(watched)
	lowNow := len(probe.lowDirKeys) > 0
	c.recordSpaceTransition(lowNow, probe.minAvail, probe.probed)
	if !lowNow {
		return nil
	}
	pending, active := collectGuardPauseTargets(tasks, probe.lowDirKeys, flavor)
	c.pauseGuardTargets(ctx, pending)
	c.pauseGuardTargets(ctx, active)
	return nil
}

type probeGuardResult struct {
	lowDirKeys map[string]struct{}
	minAvail   uint64
	probed     bool
}

func (c *DiskSpaceGuardController) probeGuardDirs(watched map[string]pathalg.LocalDir) probeGuardResult {
	keys := make([]string, 0, len(watched))
	for k := range watched {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var res probeGuardResult
	for _, k := range keys {
		info, err := c.fs.StatSpace(watched[k])
		if err != nil {
			if !errors.Is(err, ports.ErrNotFound) && c.logger != nil {
				c.logger.Warn("disk guard stat failed", slog.String("dir", redact.Text(watched[k].Raw())), slog.String("error", redact.Error(err)))
			}
			continue
		}
		if !res.probed || info.AvailableBytes < res.minAvail {
			res.minAvail, res.probed = info.AvailableBytes, true
		}
		if info.AvailableBytes < c.policy.MinFreeBytes {
			if res.lowDirKeys == nil {
				res.lowDirKeys = make(map[string]struct{})
			}
			res.lowDirKeys[k] = struct{}{}
		}
	}
	return res
}

func (c *DiskSpaceGuardController) recordSpaceTransition(lowNow bool, minAvail uint64, probed bool) {
	c.mu.Lock()
	wasLow := c.lowSpace
	c.lowSpace = lowNow
	if probed {
		c.minAvailableBytes = minAvail
	} else if !lowNow {
		c.minAvailableBytes = 0
	}
	c.mu.Unlock()
	if c.logger == nil {
		return
	}
	if !wasLow && lowNow {
		c.logger.Warn("low disk space detected; pausing queued and active downloads",
			slog.Uint64("min_available_bytes", minAvail), slog.Uint64("threshold_bytes", c.policy.MinFreeBytes))
	} else if wasLow && !lowNow {
		c.logger.Info("disk space recovered above threshold; paused tasks remain paused",
			slog.Uint64("min_available_bytes", minAvail), slog.Uint64("threshold_bytes", c.policy.MinFreeBytes))
	}
}

func (c *DiskSpaceGuardController) pauseGuardTargets(ctx context.Context, ids []task.TaskID) {
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if err := c.pauseTask(ctx, id); err != nil {
			if !errors.Is(err, ports.ErrNotFound) && c.logger != nil {
				c.logger.Debug("disk guard pause skipped", slog.String("task_id", id.String()), slog.String("error", redact.Error(err)))
			}
			continue
		}
		c.pausesTotal.Add(1)
	}
}

func normalizeGuardDir(dir pathalg.LocalDir, flavor pathalg.LocalPathFlavor) string {
	raw := dir.Raw()
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.ToLower(raw)
	}
	return raw
}

func collectGuardDirs(defaults []pathalg.LocalDir, tasks []DiskGuardTask, flavor pathalg.LocalPathFlavor) map[string]pathalg.LocalDir {
	out := make(map[string]pathalg.LocalDir, len(defaults))
	add := func(d pathalg.LocalDir) {
		if !d.IsValid() {
			return
		}
		k := normalizeGuardDir(d, flavor)
		if _, exists := out[k]; !exists {
			out[k] = d
		}
	}
	for _, d := range defaults {
		add(d)
	}
	for _, t := range tasks {
		if !isDiskGuardWatchedState(t.State) {
			continue
		}
		add(t.TargetDir)
		if td, ok := t.TempDir.Get(); ok {
			add(td)
		}
	}
	return out
}

func collectGuardPauseTargets(tasks []DiskGuardTask, lowDirKeys map[string]struct{}, flavor pathalg.LocalPathFlavor) (pending, active []task.TaskID) {
	for _, t := range tasks {
		if !isDiskGuardWatchedState(t.State) {
			continue
		}
		_, targetLow := lowDirKeys[normalizeGuardDir(t.TargetDir, flavor)]
		_, workLow := lowDirKeys[normalizeGuardDir(t.TempDir.OrElse(t.TargetDir), flavor)]
		if !targetLow && !workLow {
			continue
		}
		if t.State == task.StatePending {
			pending = append(pending, t.ID)
		} else {
			active = append(active, t.ID)
		}
	}
	return pending, active
}
