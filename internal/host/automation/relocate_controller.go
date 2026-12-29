package automation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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

type relocateRuleState struct {
	compiled       *CompiledRelocateRule
	lastRunAt      time.Time
	lastError      string
	relocatedTotal uint64
	ambiguousTotal uint64
	settlingTotal  uint64
	errorsTotal    uint64
}

type relocateSettleKey struct {
	ruleID  string
	taskID  task.TaskID
	candKey string
}

type relocateSettleEntry struct {
	snapshots   []RelocateFileSnapshot
	firstSeenAt time.Time
}

type relocateTaskRuleKey struct {
	ruleID string
	taskID task.TaskID
}

type relocateOutcomeSig struct {
	action RelocateActionKind
	toDir  string
	detail string
}

// RelocateController automates fail-closed task relocation using event-driven debounced
// wakeups, periodic polling, ordered multi-locator evaluation, BT piece SHA-1 verification,
// settle-delay stability tracking, and durable deduplicated audit history.
//
//kakera:opaque
//kakera:failclosed
type RelocateController struct {
	mu          sync.Mutex
	reconcileMu *conc.CtxMutex
	valid       bool
	starting    bool
	started     bool
	closed      bool
	enabled     bool

	pollInterval         time.Duration
	eventDebounce        time.Duration
	settleDelay          time.Duration
	httpTimeout          time.Duration
	maxResponseBytes     int64
	historyRetentionDays int

	clock  ports.Clock
	env    ports.EnvPort
	fs     RelocateFS
	http   HTTPClientProvider
	tasks  RelocateTaskBackend
	events RelocateEventSubscriber
	store  RelocateStore
	logger *slog.Logger

	rules    []*relocateRuleState
	ruleByID map[string]*relocateRuleState

	nursery   *conc.Nursery
	wakeCh    chan struct{}
	lastRunAt time.Time

	// Protected by reconcileMu.
	settle           map[relocateSettleKey]relocateSettleEntry
	lastNonRelocated map[relocateTaskRuleKey]relocateOutcomeSig

	runsTotal      atomic.Uint64
	relocatedTotal atomic.Uint64
	ambiguousTotal atomic.Uint64
	settlingTotal  atomic.Uint64
	errorsTotal    atomic.Uint64
}

type normalizedRelocateConfig struct {
	pollInterval         time.Duration
	eventDebounce        time.Duration
	settleDelay          time.Duration
	httpTimeout          time.Duration
	maxResponseBytes     int64
	historyRetentionDays int
}

// NewRelocateController validates cfg and constructs a fail-closed RelocateController.
func NewRelocateController(cfg RelocateControllerConfig) (*RelocateController, error) {
	if cfg.Clock == nil || cfg.FS == nil || cfg.Tasks == nil || cfg.Store == nil || cfg.HTTP == nil {
		return nil, fmt.Errorf("%w: Clock, FS, Tasks, Store, and HTTP are required", ErrInvalidArgument)
	}
	flavor := cfg.FS.LocalPathFlavor()
	if !flavor.IsValid() {
		return nil, fmt.Errorf("%w: FS reported invalid path flavor %v", ErrInvalidArgument, flavor)
	}
	norm, err := normalizeRelocateControllerConfig(cfg)
	if err != nil {
		return nil, err
	}
	rules, ruleByID, err := compileRelocateRules(cfg.Rules, flavor, cfg.Env)
	if err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &RelocateController{
		reconcileMu:          conc.NewCtxMutex(),
		valid:                true,
		enabled:              cfg.Enabled,
		pollInterval:         norm.pollInterval,
		eventDebounce:        norm.eventDebounce,
		settleDelay:          norm.settleDelay,
		httpTimeout:          norm.httpTimeout,
		maxResponseBytes:     norm.maxResponseBytes,
		historyRetentionDays: norm.historyRetentionDays,
		clock:                cfg.Clock,
		env:                  cfg.Env,
		fs:                   cfg.FS,
		http:                 cfg.HTTP,
		tasks:                cfg.Tasks,
		events:               cfg.Events,
		store:                cfg.Store,
		logger:               logger,
		rules:                rules,
		ruleByID:             ruleByID,
		wakeCh:               make(chan struct{}, 1),
		settle:               make(map[relocateSettleKey]relocateSettleEntry),
		lastNonRelocated:     make(map[relocateTaskRuleKey]relocateOutcomeSig),
	}, nil
}

func normalizeRelocateControllerConfig(cfg RelocateControllerConfig) (normalizedRelocateConfig, error) {
	poll, debounce, settle, httpTO, err := normalizeRelocateDurations(cfg)
	if err != nil {
		return normalizedRelocateConfig{}, err
	}
	maxResp := cfg.MaxResponseBytes.Bytes()
	if maxResp < 0 {
		return normalizedRelocateConfig{}, fmt.Errorf("%w: MaxResponseBytes must be non-negative", ErrInvalidArgument)
	}
	if maxResp == 0 {
		maxResp = DefaultRelocateMaxResponseBytes
	}
	if maxResp > MaxRelocateResponseBytes {
		return normalizedRelocateConfig{}, fmt.Errorf("%w: MaxResponseBytes exceeds maximum %d bytes", ErrInvalidArgument, MaxRelocateResponseBytes)
	}
	retDays := cfg.HistoryRetentionDays
	if retDays == 0 {
		retDays = DefaultRelocateHistoryRetentionDays
	}
	if retDays < MinRelocateHistoryRetentionDays || retDays > MaxRelocateHistoryRetentionDays {
		return normalizedRelocateConfig{}, fmt.Errorf(
			"%w: HistoryRetentionDays must be in [%d, %d]",
			ErrInvalidArgument, MinRelocateHistoryRetentionDays, MaxRelocateHistoryRetentionDays,
		)
	}
	return normalizedRelocateConfig{
		pollInterval:         poll,
		eventDebounce:        debounce,
		settleDelay:          settle,
		httpTimeout:          httpTO,
		maxResponseBytes:     maxResp,
		historyRetentionDays: retDays,
	}, nil
}

func normalizeRelocateDurations(cfg RelocateControllerConfig) (poll, debounce, settle, httpTO time.Duration, err error) {
	if cfg.PollInterval.IsNegative() || cfg.EventDebounce.IsNegative() || cfg.SettleDelay.IsNegative() || cfg.HTTPTimeout.IsNegative() {
		return 0, 0, 0, 0, fmt.Errorf("%w: relocate durations must be non-negative", ErrInvalidArgument)
	}
	poll = DefaultRelocatePollInterval
	if cfg.PollInterval.IsPositive() {
		poll = cfg.PollInterval.Std()
		if poll < MinRelocatePollInterval || poll > MaxRelocatePollInterval {
			return 0, 0, 0, 0, fmt.Errorf("%w: PollInterval out of range [%s, %s]", ErrInvalidArgument, MinRelocatePollInterval, MaxRelocatePollInterval)
		}
	}
	debounce = cfg.EventDebounce.Std()
	if debounce > MaxRelocateEventDebounce {
		return 0, 0, 0, 0, fmt.Errorf("%w: EventDebounce exceeds maximum %s", ErrInvalidArgument, MaxRelocateEventDebounce)
	}
	settle = cfg.SettleDelay.Std()
	if settle > MaxRelocateSettleDelay {
		return 0, 0, 0, 0, fmt.Errorf("%w: SettleDelay exceeds maximum %s", ErrInvalidArgument, MaxRelocateSettleDelay)
	}
	httpTO = DefaultRelocateHTTPTimeout
	if cfg.HTTPTimeout.IsPositive() {
		httpTO = cfg.HTTPTimeout.Std()
		if httpTO < MinRelocateHTTPTimeout || httpTO > MaxRelocateHTTPTimeout {
			return 0, 0, 0, 0, fmt.Errorf("%w: HTTPTimeout out of range [%s, %s]", ErrInvalidArgument, MinRelocateHTTPTimeout, MaxRelocateHTTPTimeout)
		}
	}
	return poll, debounce, settle, httpTO, nil
}

func compileRelocateRules(
	raw []RelocateRuleConfig,
	flavor pathalg.LocalPathFlavor,
	env ports.EnvPort,
) ([]*relocateRuleState, map[string]*relocateRuleState, error) {
	if len(raw) > MaxRelocateRules {
		return nil, nil, fmt.Errorf("%w: relocate rules count %d exceeds maximum %d", ErrInvalidArgument, len(raw), MaxRelocateRules)
	}
	out := make([]*relocateRuleState, 0, len(raw))
	byID := make(map[string]*relocateRuleState, len(raw))
	for _, r := range raw {
		compiled, err := CompileRelocateRule(r, flavor, env)
		if err != nil {
			return nil, nil, err
		}
		if _, dup := byID[compiled.ID]; dup {
			return nil, nil, fmt.Errorf("%w: duplicate relocate rule id %q", ErrConflict, compiled.ID)
		}
		st := &relocateRuleState{compiled: compiled}
		byID[compiled.ID] = st
		out = append(out, st)
	}
	return out, byID, nil
}

// IsValid reports whether the controller is initialized and not closed.
func (c *RelocateController) IsValid() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.valid && !c.closed
}

// Enabled reports whether the controller is valid and globally enabled.
func (c *RelocateController) Enabled() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.valid && !c.closed && c.enabled
}

// Start begins background event listening, debounced/periodic reconciliation, and history pruning.
func (c *RelocateController) Start(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if c == nil {
		return ErrControllerClosed
	}
	if err := c.beginStart(); err != nil {
		return err
	}
	if !c.hasActiveRules() {
		return c.commitStart(nil, nil, false)
	}
	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		c.abortStart()
		return err
	}
	var sub *events.SystemSubscription
	if c.events != nil {
		s, subErr := c.events.Subscribe(ctx)
		if subErr != nil {
			if ctx.Err() != nil {
				c.abortStart()
				return errors.Join(subErr, nursery.Close())
			}
			c.logger.Warn("relocate event subscribe failed; falling back to periodic polling",
				slog.String("error", redact.Error(subErr)),
			)
		} else {
			sub = s
		}
	}
	if err := c.commitStart(nursery, sub, true); err != nil {
		return errors.Join(err, nursery.Close())
	}
	return nil
}

// Close stops background goroutines and closes any active event subscription. Close is idempotent.
func (c *RelocateController) Close() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	if c.closed {
		nursery := c.nursery
		c.mu.Unlock()
		if nursery != nil {
			return nursery.Close()
		}
		return nil
	}
	c.closed, c.valid = true, false
	nursery := c.nursery
	c.mu.Unlock()
	if nursery != nil {
		return nursery.Close()
	}
	return nil
}

// Status returns an immutable, secret-free snapshot of relocate runtime state and per-rule stats.
func (c *RelocateController) Status() RelocateStatusSnapshot {
	if c == nil {
		return RelocateStatusSnapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid && !c.closed {
		return RelocateStatusSnapshot{}
	}
	rules := make([]RelocateRuleStatus, len(c.rules))
	for i, rs := range c.rules {
		rules[i] = RelocateRuleStatus{
			ID:             rs.compiled.ID,
			Enabled:        rs.compiled.Enabled,
			SourceCheck:    rs.compiled.SourceCheck,
			VerifyMode:     rs.compiled.VerifyMode,
			DryRun:         rs.compiled.DryRun,
			LocatorCount:   len(rs.compiled.Locators),
			LastRunAt:      rs.lastRunAt,
			LastError:      rs.lastError,
			RelocatedTotal: rs.relocatedTotal,
			AmbiguousTotal: rs.ambiguousTotal,
			SettlingTotal:  rs.settlingTotal,
			ErrorsTotal:    rs.errorsTotal,
		}
	}
	return RelocateStatusSnapshot{
		Enabled:              c.enabled,
		Running:              c.started && !c.closed && c.nursery != nil,
		PollInterval:         algebraic.FromStdDuration(c.pollInterval),
		EventDebounce:        algebraic.FromStdDuration(c.eventDebounce),
		SettleDelay:          algebraic.FromStdDuration(c.settleDelay),
		HTTPTimeout:          algebraic.FromStdDuration(c.httpTimeout),
		MaxResponseBytes:     c.maxResponseBytes,
		HistoryRetentionDays: c.historyRetentionDays,
		LastRunAt:            c.lastRunAt,
		Rules:                rules,
	}
}

// Metrics returns atomic point-in-time counters and active rule count for Prometheus reporting.
func (c *RelocateController) Metrics() RelocateMetricsSnapshot {
	if c == nil {
		return RelocateMetricsSnapshot{}
	}
	c.mu.Lock()
	active := 0
	if c.valid && !c.closed && c.enabled {
		for _, rs := range c.rules {
			if rs.compiled.Enabled {
				active++
			}
		}
	}
	c.mu.Unlock()
	return RelocateMetricsSnapshot{
		RulesActive:    active,
		RunsTotal:      c.runsTotal.Load(),
		RelocatedTotal: c.relocatedTotal.Load(),
		AmbiguousTotal: c.ambiguousTotal.Load(),
		SettlingTotal:  c.settlingTotal.Load(),
		ErrorsTotal:    c.errorsTotal.Load(),
	}
}

// ListHistory queries durable relocate audit history using filter.
func (c *RelocateController) ListHistory(ctx context.Context, filter RelocateHistoryFilter) (RelocateHistoryPage, error) {
	if ctx == nil {
		return RelocateHistoryPage{}, fmt.Errorf("%w: nil context", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return RelocateHistoryPage{}, err
	}
	if c == nil || !c.IsValid() {
		return RelocateHistoryPage{}, ErrControllerClosed
	}
	if err := validateRelocateHistoryFilter(filter); err != nil {
		return RelocateHistoryPage{}, err
	}
	page, err := c.store.ListRelocateHistory(ctx, filter)
	if err != nil {
		return RelocateHistoryPage{}, mapRelocateStoreErr(err)
	}
	return page, nil
}

func validateRelocateHistoryFilter(filter RelocateHistoryFilter) error {
	if filter.RuleID != "" {
		if err := ValidateRelocateRuleID(filter.RuleID); err != nil {
			return err
		}
	}
	if filter.TaskID < 0 {
		return fmt.Errorf("%w: task_id must be non-negative", ErrInvalidArgument)
	}
	if filter.Action != RelocateActionKindInvalid && !filter.Action.IsValid() {
		return fmt.Errorf("%w: invalid relocate history action", ErrInvalidArgument)
	}
	if filter.Limit < 0 || filter.Offset < 0 {
		return fmt.Errorf("%w: limit and offset must be non-negative", ErrInvalidArgument)
	}
	return nil
}

func (c *RelocateController) beginStart() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.closed {
		return ErrControllerClosed
	}
	if c.started || c.starting {
		return ErrControllerStarted
	}
	c.starting = true
	return nil
}

func (c *RelocateController) abortStart() {
	c.mu.Lock()
	c.starting = false
	c.mu.Unlock()
}

func (c *RelocateController) commitStart(nursery *conc.Nursery, sub *events.SystemSubscription, spawn bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.closed {
		c.starting = false
		if sub != nil {
			sub.Close()
		}
		return ErrControllerClosed
	}
	c.nursery, c.started, c.starting = nursery, true, false
	if !spawn {
		return nil
	}
	if err := nursery.Go(func(runCtx context.Context) error { c.runReconcileLoop(runCtx); return nil }); err != nil {
		c.started, c.nursery = false, nil
		if sub != nil {
			sub.Close()
		}
		return err
	}
	if sub != nil {
		if err := nursery.Go(func(runCtx context.Context) error { c.runEventListener(runCtx, sub); return nil }); err != nil {
			c.started, c.nursery = false, nil
			sub.Close()
			return err
		}
	}
	return nil
}

func (c *RelocateController) hasActiveRules() bool {
	if !c.enabled {
		return false
	}
	for _, rs := range c.rules {
		if rs.compiled.Enabled {
			return true
		}
	}
	return false
}

func (c *RelocateController) runEventListener(runCtx context.Context, sub *events.SystemSubscription) {
	defer sub.Close()
	for {
		ev, ok, err := sub.Next(runCtx)
		if err != nil || !ok {
			return
		}
		if sub.DrainDroppedDelta() > 0 || isRelevantRelocateEvent(ev) {
			select {
			case c.wakeCh <- struct{}{}:
			default:
			}
		}
	}
}

func isRelevantRelocateEvent(ev events.Event) bool {
	if ev == nil || !ev.IsValid() {
		return false
	}
	switch e := ev.(type) {
	case *events.TaskErrored:
		return e.ErrorKind() == task.ErrorNotFound
	case *events.TaskStateChanged:
		switch e.To() {
		case task.StateSeeding, task.StateCompleted, task.StatePaused:
			return true
		case task.StateInvalid, task.StatePending, task.StateResolving, task.StateActive,
			task.StateVerifying, task.StateFinalizing, task.StateError, task.StateRemoved:
			return false
		default:
			return false
		}
	case *events.TaskCompleted:
		return true
	case *events.TaskAdded, *events.TaskProgressUpdated, *events.TaskRemoved,
		*events.GlobalConfigChanged, *events.GlobalStatUpdated:
		return false
	default:
		return false
	}
}

func (c *RelocateController) runReconcileLoop(runCtx context.Context) {
	c.runPrune(runCtx, c.clock.Now())
	if runCtx.Err() != nil {
		return
	}
	c.runBackgroundReconcile(runCtx)
	if runCtx.Err() != nil {
		return
	}

	nextPruneAt := c.clock.Now().Add(RelocatePruneInterval)
	pollTimer := c.clock.NewTimer(c.pollInterval)
	defer pollTimer.Stop()

	var debounceTimer ports.Timer
	var debounceCh <-chan time.Time
	clearDebounce := func() {
		if debounceTimer != nil {
			debounceTimer.Stop()
			debounceTimer = nil
			debounceCh = nil
		}
	}
	defer clearDebounce()

	for {
		select {
		case <-runCtx.Done():
			return
		case <-c.wakeCh:
			if c.eventDebounce == 0 {
				c.drainWakeSignal()
				c.runBackgroundReconcile(runCtx)
				nextPruneAt = c.maybePrune(runCtx, nextPruneAt)
				continue
			}
			// Arm once per burst without resetting on continuous events to prevent starvation.
			if debounceTimer == nil {
				debounceTimer = c.clock.NewTimer(c.eventDebounce)
				debounceCh = debounceTimer.C()
			}
		case <-debounceCh:
			clearDebounce()
			c.drainWakeSignal()
			c.runBackgroundReconcile(runCtx)
			nextPruneAt = c.maybePrune(runCtx, nextPruneAt)
		case <-pollTimer.C():
			clearDebounce()
			c.drainWakeSignal()
			c.runBackgroundReconcile(runCtx)
			nextPruneAt = c.maybePrune(runCtx, nextPruneAt)
			if runCtx.Err() != nil {
				return
			}
			pollTimer.Reset(c.pollInterval)
		}
	}
}

func (c *RelocateController) drainWakeSignal() {
	select {
	case <-c.wakeCh:
	default:
	}
}

func (c *RelocateController) runBackgroundReconcile(runCtx context.Context) {
	if _, err := c.runReconcile(runCtx, RelocateReconcileRequest{}); err != nil && runCtx.Err() == nil && !errors.Is(err, ErrControllerClosed) {
		c.logger.Warn("relocate background reconcile failed", slog.String("error", redact.Error(err)))
	}
}

func (c *RelocateController) maybePrune(ctx context.Context, nextPruneAt time.Time) time.Time {
	if ctx.Err() != nil {
		return nextPruneAt
	}
	now := c.clock.Now()
	if !now.Before(nextPruneAt) {
		c.runPrune(ctx, now)
		return c.clock.Now().Add(RelocatePruneInterval)
	}
	return nextPruneAt
}

func (c *RelocateController) runPrune(ctx context.Context, now time.Time) {
	retention := time.Duration(c.historyRetentionDays) * 24 * time.Hour
	cutoff := now.Add(-retention)
	if cutoff.UTC().UnixMilli() <= 0 {
		return
	}
	deleted, err := c.store.PruneRelocateHistory(ctx, cutoff)
	if err != nil {
		if ctx.Err() == nil {
			c.logger.Warn("relocate history prune failed", slog.String("error", redact.Error(err)))
		}
		return
	}
	if deleted > 0 {
		c.logger.Info("relocate history pruned", slog.Int64("deleted", deleted))
	}
}

func mapRelocateStoreErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) || errors.Is(err, ErrInvalidArgument) ||
		errors.Is(err, ErrIllegalState) || errors.Is(err, ErrControllerClosed) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	switch {
	case errors.Is(err, ports.ErrNotFound):
		return fmt.Errorf("%w: %s", ErrNotFound, redact.Error(err))
	case errors.Is(err, ports.ErrAlreadyExists):
		return fmt.Errorf("%w: %s", ErrConflict, redact.Error(err))
	case errors.Is(err, ports.ErrInvalidArgument):
		return fmt.Errorf("%w: %s", ErrInvalidArgument, redact.Error(err))
	default:
		return err
	}
}
