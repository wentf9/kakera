package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/automation"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/sys"
)

type (
	rateScheduleChangeFunc func(ctx context.Context, limit option.ByteRate) error
	staticConfigReloader   func(ctx context.Context, upd engine.StaticConfigUpdate) error
)

type stagedScheduleReload struct {
	noop         bool
	consumed     bool
	nextActive   bool
	envLimitWarn bool
	nextCfg      config.ScheduleConfig
	nextCtrl     *sys.RateScheduleController
}

func (s *stagedScheduleReload) abort() {
	if s == nil {
		return
	}
	s.consumed = true
	if s.nextCtrl != nil {
		_ = s.nextCtrl.Close()
		s.nextCtrl = nil
	}
}

//kakera:opaque
//kakera:failclosed
type scheduleHolder struct {
	runCtx      context.Context
	cancel      context.CancelFunc
	clk         ports.Clock
	onChange    rateScheduleChangeFunc
	logger      *slog.Logger
	envLimitSet bool

	mu        sync.Mutex
	valid     bool
	closed    bool
	ctrl      *sys.RateScheduleController
	activeCfg config.ScheduleConfig
}

func newScheduleHolder(
	lifeCtx context.Context,
	clk ports.Clock,
	onChange rateScheduleChangeFunc,
	logger *slog.Logger,
	envLimitSet bool,
) (*scheduleHolder, error) {
	if lifeCtx == nil || clk == nil || onChange == nil {
		return nil, fmt.Errorf("%w: incomplete scheduleHolder dependencies", config.ErrInvalidConfig)
	}
	runCtx, cancel := context.WithCancel(lifeCtx)
	return &scheduleHolder{
		runCtx:      runCtx,
		cancel:      cancel,
		clk:         clk,
		onChange:    onChange,
		logger:      logger,
		envLimitSet: envLimitSet,
		valid:       true,
	}, nil
}

func (h *scheduleHolder) IsValid() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.valid && !h.closed
}

func (h *scheduleHolder) Prepare(cfg *config.Config) (*stagedScheduleReload, error) {
	if h == nil {
		return nil, sys.ErrSchedulerClosed
	}
	h.mu.Lock()
	if !h.valid || h.closed {
		h.mu.Unlock()
		return nil, sys.ErrSchedulerClosed
	}
	if err := h.runCtx.Err(); err != nil {
		h.mu.Unlock()
		return nil, err
	}
	prevActive := h.ctrl != nil || scheduleConfigActive(h.activeCfg)
	h.mu.Unlock()

	if cfg == nil {
		return nil, fmt.Errorf("%w: nil config", config.ErrInvalidConfig)
	}
	nextCfg := cloneScheduleConfig(cfg.Schedule)
	nextActive := scheduleConfigActive(nextCfg)
	if !prevActive && !nextActive {
		return &stagedScheduleReload{
			noop:    true,
			nextCfg: nextCfg,
		}, nil
	}
	if !nextActive {
		return &stagedScheduleReload{
			nextCfg: nextCfg,
		}, nil
	}
	ctrl, err := h.buildController(nextCfg)
	if err != nil {
		return nil, err
	}
	return &stagedScheduleReload{
		nextActive:   true,
		envLimitWarn: h.envLimitSet,
		nextCfg:      nextCfg,
		nextCtrl:     ctrl,
	}, nil
}

func (h *scheduleHolder) Commit(staged *stagedScheduleReload) error {
	if h == nil {
		staged.abort()
		return sys.ErrSchedulerClosed
	}
	if staged == nil {
		return nil
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.valid || h.closed {
		staged.abort()
		return sys.ErrSchedulerClosed
	}
	if staged.consumed {
		return fmt.Errorf("%w: schedule reload already consumed", config.ErrInvalidConfig)
	}
	if staged.nextActive && staged.nextCtrl == nil {
		staged.abort()
		return fmt.Errorf("%w: missing staged rate schedule controller", config.ErrInvalidConfig)
	}
	if staged.noop && h.ctrl == nil && !staged.nextActive {
		staged.consumed = true
		h.activeCfg = cloneScheduleConfig(staged.nextCfg)
		return nil
	}
	if staged.nextActive {
		if err := h.runCtx.Err(); err != nil {
			staged.abort()
			return err
		}
	}

	staged.consumed = true
	return h.swapLocked(staged)
}

func (h *scheduleHolder) swapLocked(staged *stagedScheduleReload) error {
	prevCtrl := h.ctrl
	prevCfg := cloneScheduleConfig(h.activeCfg)
	prevActive := prevCtrl != nil && scheduleConfigActive(prevCfg)

	h.ctrl = nil
	if prevCtrl != nil {
		_ = prevCtrl.Close()
	}

	if !staged.nextActive {
		h.activeCfg = cloneScheduleConfig(staged.nextCfg)
		return nil
	}

	nextCtrl := staged.nextCtrl
	staged.nextCtrl = nil
	if err := nextCtrl.Start(h.runCtx); err != nil {
		_ = nextCtrl.Close()
		startErr := fmt.Errorf("start rate schedule controller: %w", err)
		return h.recoverAfterStartFailureLocked(startErr, prevCfg, prevActive)
	}
	if ctxErr := h.runCtx.Err(); ctxErr != nil {
		_ = nextCtrl.Close()
		h.activeCfg = config.ScheduleConfig{}
		return ctxErr
	}

	h.ctrl = nextCtrl
	h.activeCfg = cloneScheduleConfig(staged.nextCfg)
	if staged.envLimitWarn {
		h.warnEnvOverride()
	}
	return nil
}

func (h *scheduleHolder) recoverAfterStartFailureLocked(
	startErr error,
	prevCfg config.ScheduleConfig,
	prevActive bool,
) error {
	if !prevActive || h.runCtx.Err() != nil {
		if prevActive {
			h.activeCfg = config.ScheduleConfig{}
		}
		return startErr
	}
	restored, buildErr := h.buildController(prevCfg)
	if buildErr != nil {
		h.activeCfg = config.ScheduleConfig{}
		h.warnRestoreFailed(buildErr)
		return errors.Join(startErr, fmt.Errorf("restore previous rate schedule: %w", buildErr))
	}
	if restartErr := restored.Start(h.runCtx); restartErr != nil {
		_ = restored.Close()
		h.activeCfg = config.ScheduleConfig{}
		h.warnRestoreFailed(restartErr)
		return errors.Join(startErr, fmt.Errorf("restore previous rate schedule: %w", restartErr))
	}
	h.ctrl = restored
	h.activeCfg = prevCfg
	return startErr
}

func (h *scheduleHolder) Apply(cfg *config.Config) error {
	staged, err := h.Prepare(cfg)
	if err != nil {
		return err
	}
	return h.Commit(staged)
}

func (h *scheduleHolder) Close() error {
	if h == nil {
		return nil
	}
	if h.cancel != nil {
		h.cancel()
	}
	h.mu.Lock()
	if !h.valid || h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	ctrl := h.ctrl
	h.ctrl = nil
	h.mu.Unlock()
	if ctrl != nil {
		return ctrl.Close()
	}
	return nil
}

func (h *scheduleHolder) buildController(sched config.ScheduleConfig) (*sys.RateScheduleController, error) {
	tmpCfg := config.Config{Schedule: sched}
	windows, err := tmpCfg.BuildRateScheduleWindows()
	if err != nil {
		return nil, fmt.Errorf("build rate schedule windows: %w", err)
	}
	ctrl, err := sys.NewRateScheduleController(sys.RateScheduleConfig{
		Clock:        h.clk,
		Windows:      windows,
		DefaultLimit: sched.DefaultLimit,
		Logger:       h.logger,
		OnChange:     h.onChange,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: init rate schedule controller: %w", config.ErrInvalidConfig, err)
	}
	return ctrl, nil
}

func (h *scheduleHolder) warnEnvOverride() {
	if h.logger == nil {
		return
	}
	h.logger.Warn(
		"rate schedule active while environment download limit is set; environment variable takes precedence",
		slog.String("env", config.EnvMaxOverallDownloadLimit),
	)
}

func (h *scheduleHolder) warnRestoreFailed(err error) {
	if h.logger == nil {
		return
	}
	h.logger.Warn(
		"failed to restore previous rate schedule controller after reload error",
		slog.String("error", redact.Error(err)),
	)
}

func scheduleConfigActive(sched config.ScheduleConfig) bool {
	return sched.Enabled && len(sched.Windows) > 0
}

func cloneScheduleConfig(src config.ScheduleConfig) config.ScheduleConfig {
	cp := src
	if src.Windows != nil {
		windows := make([]config.RateWindowConfig, len(src.Windows))
		for i, w := range src.Windows {
			w.Days = slices.Clone(w.Days)
			windows[i] = w
		}
		cp.Windows = windows
	}
	return cp
}

type stagedCoreReload struct {
	diskDirty       bool
	prevBudgetBytes int64
	prevBlockSize   int
	nextBudgetBytes int64
	nextBlockSize   int
	diskCommitted   bool

	engineDirty        bool
	hasNormalizedYAML  bool
	nextNormalizedYAML option.GlobalOptionLayer
	hasDirs            bool
	nextTargetDir      pathalg.LocalDir
	nextTempDir        algebraic.Option[pathalg.LocalDir]
	prevStatic         engine.StaticConfigUpdate
	nextStatic         engine.StaticConfigUpdate
	engineCommitted    bool

	stagedSched    *stagedScheduleReload
	prevSchedCfg   *config.Config
	schedCommitted bool

	stagedMaint     *stagedMaintenanceReload
	prevMaintCfg    *config.Config
	prevMaintTarget pathalg.LocalDir
	prevMaintTemp   algebraic.Option[pathalg.LocalDir]
	maintCommitted  bool

	stagedAuto    *stagedAutomationReload
	prevAutoCfg   *config.Config
	autoCommitted bool
}

func (s *stagedCoreReload) abort() {
	if s == nil {
		return
	}
	if s.stagedAuto != nil {
		s.stagedAuto.abort()
		s.stagedAuto = nil
	}
	if s.stagedMaint != nil {
		s.stagedMaint.abort()
		s.stagedMaint = nil
	}
	if s.stagedSched != nil {
		s.stagedSched.abort()
		s.stagedSched = nil
	}
}

func wrapCorePreflightErr(err error) error {
	if err == nil ||
		errors.Is(err, config.ErrInvalidConfig) ||
		errors.Is(err, sys.ErrSchedulerClosed) ||
		errors.Is(err, automation.ErrControllerClosed) ||
		errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", config.ErrInvalidConfig, err)
}

func wrapCoreCommitErr(err error) error {
	if err == nil ||
		errors.Is(err, config.ErrInvalidConfig) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, engine.ErrEngineClosed) ||
		errors.Is(err, automation.ErrControllerClosed) ||
		errors.Is(err, sys.ErrSchedulerClosed) {
		return err
	}
	if errors.Is(err, ports.ErrInvalidArgument) ||
		errors.Is(err, engine.ErrInvalidConfig) ||
		errors.Is(err, engine.ErrInvalidOption) ||
		errors.Is(err, engine.ErrInvalidPath) {
		return fmt.Errorf("%w: %w", config.ErrInvalidConfig, err)
	}
	return err
}

func blockSizeToInt(sz option.ByteSize) (int, error) {
	b := sz.Bytes()
	if b > int64(math.MaxInt) {
		return 0, fmt.Errorf("%w: storage.disk_block_size (%d) exceeds maximum int (%d)", config.ErrInvalidConfig, b, math.MaxInt)
	}
	return int(b), nil
}

func schedulerYAMLLayer(normalizedYAML, envCLILayer option.GlobalOptionLayer) option.GlobalOptionLayer {
	out := normalizedYAML.Clone()
	if p, ok := envCLILayer.AllProxy.Get(); ok && p == "" {
		out.AllProxy = algebraic.None[string]()
	}
	return out
}

func (r *configReloader) prepareCoreReloadLocked(
	candidate config.ResolvedConfig,
	yamlChanged []string,
) (_ *stagedCoreReload, retErr error) {
	prev := r.active.Config
	next := candidate.Config
	staged := &stagedCoreReload{}
	defer func() {
		if retErr != nil {
			staged.abort()
		}
	}()

	prevDup, nextDup, err := r.validateCoreReloadInMemoryLocked(staged, prev, next)
	if err != nil {
		return nil, err
	}
	if err := r.resolveAndEnsureCoreDirsLocked(staged, prev, next, candidate, yamlChanged, prevDup, nextDup); err != nil {
		return nil, err
	}
	return staged, nil
}

func (r *configReloader) validateCoreReloadInMemoryLocked(
	staged *stagedCoreReload,
	prev, next *config.Config,
) (engine.DuplicatePolicy, engine.DuplicatePolicy, error) {
	if err := r.stageDiskReloadLocked(staged, prev.Storage, next.Storage); err != nil {
		return engine.DuplicatePolicyInvalid, engine.DuplicatePolicyInvalid, err
	}
	prevDup, nextDup, err := parseDuplicatePolicyPair(prev.Storage.DuplicatePolicy, next.Storage.DuplicatePolicy)
	if err != nil {
		return engine.DuplicatePolicyInvalid, engine.DuplicatePolicyInvalid, err
	}
	if r.schedHolder != nil && !scheduleConfigEqual(prev.Schedule, next.Schedule) {
		ss, prepErr := r.schedHolder.Prepare(next)
		if prepErr != nil {
			return engine.DuplicatePolicyInvalid, engine.DuplicatePolicyInvalid, wrapCorePreflightErr(prepErr)
		}
		prevCopy := cloneConfig(prev)
		staged.stagedSched = ss
		staged.prevSchedCfg = &prevCopy
	}
	if r.autoHolder != nil {
		sa, prepErr := r.autoHolder.Prepare(prev, next)
		if prepErr != nil {
			return engine.DuplicatePolicyInvalid, engine.DuplicatePolicyInvalid, wrapCorePreflightErr(prepErr)
		}
		if sa != nil {
			prevCopy := cloneConfig(prev)
			staged.stagedAuto = sa
			staged.prevAutoCfg = &prevCopy
		}
	}
	return prevDup, nextDup, nil
}

func (r *configReloader) resolveAndEnsureCoreDirsLocked(
	staged *stagedCoreReload,
	prev, next *config.Config,
	candidate config.ResolvedConfig,
	yamlChanged []string,
	prevDup, nextDup engine.DuplicatePolicy,
) error {
	if err := r.stageEngineReloadLocked(staged, candidate, yamlChanged, prevDup, nextDup); err != nil {
		return err
	}
	if r.maintHolder != nil {
		nextTarget, nextTemp := r.currentTargetDir, r.currentTempDir
		if staged.hasDirs {
			nextTarget, nextTemp = staged.nextTargetDir, staged.nextTempDir
		}
		sm, prepErr := r.maintHolder.Prepare(prev, next, nextTarget, nextTemp)
		if prepErr != nil {
			return wrapCorePreflightErr(prepErr)
		}
		if sm != nil {
			prevCopy := cloneConfig(prev)
			staged.stagedMaint = sm
			staged.prevMaintCfg = &prevCopy
			staged.prevMaintTarget = r.currentTargetDir
			staged.prevMaintTemp = r.currentTempDir
		}
	}
	return nil
}

func (r *configReloader) stageDiskReloadLocked(staged *stagedCoreReload, prev, next config.StorageConfig) error {
	if r.sinkFactory == nil {
		return nil
	}
	prevBudget := prev.DiskBufferBudget.Bytes()
	prevBlock := prev.DiskBlockSize.Bytes()
	nextBudget := next.DiskBufferBudget.Bytes()
	nextBlock := next.DiskBlockSize.Bytes()
	if nextBudget == prevBudget && nextBlock == prevBlock {
		return nil
	}
	nextBlockInt, err := blockSizeToInt(next.DiskBlockSize)
	if err != nil {
		return err
	}
	if maxActive := int64(r.sinkFactory.MaxActiveBlockSize()); nextBudget < maxActive {
		return fmt.Errorf(
			"%w: storage.disk_buffer_budget (%d) is below active disk sink block size (%d)",
			config.ErrInvalidConfig, nextBudget, maxActive,
		)
	}
	curBudget := prevBudget
	if b := r.sinkFactory.Budget(); b != nil {
		curBudget = b.Limit()
	}
	staged.diskDirty = true
	staged.prevBudgetBytes = curBudget
	staged.prevBlockSize = r.sinkFactory.BlockSize()
	staged.nextBudgetBytes = nextBudget
	staged.nextBlockSize = nextBlockInt
	return nil
}

func parseDuplicatePolicyPair(prevRaw, nextRaw string) (engine.DuplicatePolicy, engine.DuplicatePolicy, error) {
	prevDup, err := parseDuplicatePolicy(prevRaw)
	if err != nil {
		return engine.DuplicatePolicyInvalid, engine.DuplicatePolicyInvalid, wrapCorePreflightErr(err)
	}
	nextDup, err := parseDuplicatePolicy(nextRaw)
	if err != nil {
		return engine.DuplicatePolicyInvalid, engine.DuplicatePolicyInvalid, wrapCorePreflightErr(err)
	}
	return prevDup, nextDup, nil
}

func (r *configReloader) stageEngineReloadLocked(
	staged *stagedCoreReload,
	candidate config.ResolvedConfig,
	yamlChanged []string,
	prevDup, nextDup engine.DuplicatePolicy,
) error {
	if r.reloadStatic == nil {
		return nil
	}
	prev := r.active.Config
	next := candidate.Config
	dirChanged := prev.Storage.Dir != next.Storage.Dir
	tempDirChanged := prev.Storage.TempDir != next.Storage.TempDir
	dupChanged := prevDup != nextDup
	yamlDirChanged := !optEqual(r.active.YAMLDownload.Dir, candidate.YAMLDownload.Dir)
	yamlTempDirChanged := !optEqual(r.active.YAMLDownload.TempDir, candidate.YAMLDownload.TempDir)

	var ensureList []pathalg.LocalDir
	nextTargetDir := r.currentTargetDir
	if dirChanged {
		resolved, err := resolveLocalTargetDir(next.Storage.Dir)
		if err != nil {
			return wrapCorePreflightErr(err)
		}
		nextTargetDir = resolved
		ensureList = append(ensureList, resolved)
	}
	nextTempDir := r.currentTempDir
	if tempDirChanged {
		resolved, err := resolveLocalTempDir(next.Storage.TempDir)
		if err != nil {
			return wrapCorePreflightErr(err)
		}
		nextTempDir = resolved
		if td, ok := resolved.Get(); ok {
			ensureList = append(ensureList, td)
		}
	}

	var err error
	nextNormYAML := candidate.Config.YAMLLayer.Clone()
	nextNormYAML.Dir, ensureList, err = prepareYAMLLayerDir(
		yamlDirChanged, candidate.YAMLDownload.Dir, prev.YAMLLayer.Dir, "dir", ensureList,
	)
	if err != nil {
		return wrapCorePreflightErr(err)
	}
	nextNormYAML.TempDir, ensureList, err = prepareYAMLLayerDir(
		yamlTempDirChanged, candidate.YAMLDownload.TempDir, prev.YAMLLayer.TempDir, "temp-dir", ensureList,
	)
	if err != nil {
		return wrapCorePreflightErr(err)
	}

	for _, dir := range ensureList {
		if ensureErr := r.sfs.EnsureRoot(dir, defaultDirPerm); ensureErr != nil {
			return wrapCorePreflightErr(fmt.Errorf("ensure directory: %w", ensureErr))
		}
	}

	staged.hasNormalizedYAML = true
	staged.nextNormalizedYAML = nextNormYAML
	staged.hasDirs = true
	staged.nextTargetDir = nextTargetDir
	staged.nextTempDir = nextTempDir

	envAllProxyChanged := !optEqual(prev.EnvCLILayer.AllProxy, next.EnvCLILayer.AllProxy)
	if len(yamlChanged) == 0 && !dirChanged && !tempDirChanged && !dupChanged && !envAllProxyChanged {
		return nil
	}
	staged.engineDirty = true
	staged.prevStatic = engine.StaticConfigUpdate{
		YAMLLayer:        schedulerYAMLLayer(prev.YAMLLayer, prev.EnvCLILayer),
		DefaultTargetDir: r.currentTargetDir,
		DefaultTempDir:   r.currentTempDir,
		DuplicatePolicy:  prevDup,
	}
	staged.nextStatic = engine.StaticConfigUpdate{
		YAMLLayer:        schedulerYAMLLayer(nextNormYAML, next.EnvCLILayer),
		DefaultTargetDir: nextTargetDir,
		DefaultTempDir:   nextTempDir,
		DuplicatePolicy:  nextDup,
	}
	return nil
}

func prepareYAMLLayerDir(
	changed bool,
	candRaw, prevNorm algebraic.Option[string],
	label string,
	ensureList []pathalg.LocalDir,
) (algebraic.Option[string], []pathalg.LocalDir, error) {
	if !changed {
		if candRaw.IsSome() {
			if prev, ok := prevNorm.Get(); ok {
				return algebraic.Some(prev), ensureList, nil
			}
		}
		return candRaw, ensureList, nil
	}
	raw, ok := candRaw.Get()
	if !ok {
		return algebraic.None[string](), ensureList, nil
	}
	resolved, err := osfs.ResolveLocalDir(raw)
	if err != nil {
		return algebraic.None[string](), nil, fmt.Errorf("resolve option %s: %w", label, err)
	}
	return algebraic.Some(resolved.Raw()), append(ensureList, resolved), nil
}

func (r *configReloader) commitCoreReloadLocked(ctx context.Context, staged *stagedCoreReload) error {
	if staged == nil {
		return nil
	}
	if staged.diskDirty && r.sinkFactory != nil {
		if err := r.sinkFactory.Reconfigure(staged.nextBudgetBytes, staged.nextBlockSize); err != nil {
			staged.abort()
			return wrapCoreCommitErr(err)
		}
		staged.diskCommitted = true
	}
	if staged.engineDirty && r.reloadStatic != nil {
		if err := r.reloadStatic(ctx, staged.nextStatic); err != nil {
			staged.abort()
			r.rollbackCoreReloadLocked(ctx, staged)
			return wrapCoreCommitErr(err)
		}
		staged.engineCommitted = true
	}
	if staged.stagedSched != nil && r.schedHolder != nil {
		ss := staged.stagedSched
		staged.stagedSched = nil
		if err := r.schedHolder.Commit(ss); err != nil {
			staged.abort()
			r.rollbackCoreReloadLocked(ctx, staged)
			return wrapCoreCommitErr(err)
		}
		staged.schedCommitted = true
	}
	if staged.stagedMaint != nil && r.maintHolder != nil {
		sm := staged.stagedMaint
		staged.stagedMaint = nil
		if err := r.maintHolder.Commit(sm); err != nil {
			staged.abort()
			r.rollbackCoreReloadLocked(ctx, staged)
			return wrapCoreCommitErr(err)
		}
		staged.maintCommitted = true
	}
	if staged.stagedAuto != nil && r.autoHolder != nil {
		sa := staged.stagedAuto
		staged.stagedAuto = nil
		if err := r.autoHolder.Commit(sa); err != nil {
			r.rollbackCoreReloadLocked(ctx, staged)
			return wrapCoreCommitErr(err)
		}
		staged.autoCommitted = true
	}
	return nil
}

func (r *configReloader) rollbackCoreReloadLocked(ctx context.Context, staged *stagedCoreReload) {
	if staged == nil {
		return
	}
	if staged.autoCommitted && r.autoHolder != nil && staged.prevAutoCfg != nil {
		r.autoHolder.Rollback(staged.prevAutoCfg)
		staged.autoCommitted = false
	}
	if staged.maintCommitted && r.maintHolder != nil && staged.prevMaintCfg != nil {
		r.maintHolder.Rollback(staged.prevMaintCfg, staged.prevMaintTarget, staged.prevMaintTemp)
		staged.maintCommitted = false
	}
	if staged.schedCommitted && r.schedHolder != nil && staged.prevSchedCfg != nil {
		_ = r.schedHolder.Apply(staged.prevSchedCfg)
		staged.schedCommitted = false
	}
	if staged.engineCommitted && r.reloadStatic != nil {
		rbCtx, rbCancel := context.WithTimeout(context.WithoutCancel(ctx), dbRollbackTimeout)
		_ = r.reloadStatic(rbCtx, staged.prevStatic)
		rbCancel()
		staged.engineCommitted = false
	}
	if staged.diskCommitted && r.sinkFactory != nil {
		_ = r.sinkFactory.Reconfigure(staged.prevBudgetBytes, staged.prevBlockSize)
		staged.diskCommitted = false
	}
}

func (r *configReloader) applyCommittedCoreStateLocked(staged *stagedCoreReload, candidate *config.ResolvedConfig) {
	if staged == nil {
		return
	}
	if staged.hasNormalizedYAML && candidate != nil && candidate.Config != nil {
		candidate.Config.YAMLLayer = staged.nextNormalizedYAML.Clone()
	}
	if staged.hasDirs {
		r.currentTargetDir = staged.nextTargetDir
		r.currentTempDir = staged.nextTempDir
	}
}

func resolveLocalTargetDir(raw string) (pathalg.LocalDir, error) {
	var zero pathalg.LocalDir
	dirRaw := strings.TrimSpace(raw)
	if dirRaw == "" {
		dirRaw = defaultDirPath
	}
	targetDir, err := osfs.ResolveLocalDir(dirRaw)
	if err != nil {
		return zero, fmt.Errorf("resolve download dir: %w", err)
	}
	return targetDir, nil
}

func resolveLocalTempDir(raw string) (algebraic.Option[pathalg.LocalDir], error) {
	tdRaw := strings.TrimSpace(raw)
	if tdRaw == "" {
		return algebraic.None[pathalg.LocalDir](), nil
	}
	tempDir, err := osfs.ResolveLocalDir(tdRaw)
	if err != nil {
		return algebraic.None[pathalg.LocalDir](), fmt.Errorf("resolve temp dir: %w", err)
	}
	return algebraic.Some(tempDir), nil
}

func resolveStoragePaths(sfs *osfs.ScopedFS, st config.StorageConfig) (storagePaths, error) {
	targetDir, err := resolveLocalTargetDir(st.Dir)
	if err != nil {
		return storagePaths{}, err
	}
	if err := sfs.EnsureRoot(targetDir, defaultDirPerm); err != nil {
		return storagePaths{}, fmt.Errorf("ensure download dir: %w", err)
	}

	tempOpt, err := resolveLocalTempDir(st.TempDir)
	if err != nil {
		return storagePaths{}, err
	}
	if tempDir, ok := tempOpt.Get(); ok {
		if err := sfs.EnsureRoot(tempDir, defaultDirPerm); err != nil {
			return storagePaths{}, fmt.Errorf("ensure temp dir: %w", err)
		}
	}

	stateRaw := strings.TrimSpace(st.StateDir)
	if stateRaw == "" {
		stateRaw = defaultStateDirPath
	}
	stateDir, err := osfs.ResolveLocalDir(stateRaw)
	if err != nil {
		return storagePaths{}, fmt.Errorf("resolve state dir: %w", err)
	}

	dbName, err := pathalg.ParseLocalRootedDestFor(st.DBName, sfs.LocalPathFlavor())
	if err != nil {
		return storagePaths{}, fmt.Errorf("parse db_name: %w", err)
	}
	return storagePaths{
		targetDir: targetDir,
		tempDir:   tempOpt,
		stateDir:  stateDir,
		dbName:    dbName,
	}, nil
}

func parseDuplicatePolicy(raw string) (engine.DuplicatePolicy, error) {
	switch raw {
	case "reject":
		return engine.DuplicateReject, nil
	case "skip":
		return engine.DuplicateSkip, nil
	case "allow":
		return engine.DuplicateAllow, nil
	default:
		return engine.DuplicatePolicyInvalid, fmt.Errorf("unsupported duplicate policy %q", raw)
	}
}
