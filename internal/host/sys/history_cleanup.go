package sys

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	historyCleanupMaxPerSweep     = 500
	defaultHistoryCleanupInterval = time.Hour
	minHistoryCleanupInterval     = time.Second
)

type HistoryCleanupScope string

const (
	HistoryCleanupScopeCompleted  HistoryCleanupScope = "completed"
	HistoryCleanupScopeAllStopped HistoryCleanupScope = "all_stopped"
)

func (s HistoryCleanupScope) IsValid() bool {
	switch s {
	case HistoryCleanupScopeCompleted, HistoryCleanupScopeAllStopped:
		return true
	default:
		return false
	}
}

type HistoryCleanupPolicy struct {
	MaxItems   int
	MaxAgeDays int
	Scope      HistoryCleanupScope
	Interval   algebraic.Duration
}

func (p HistoryCleanupPolicy) Enabled() bool {
	return p.MaxItems > 0 || p.MaxAgeDays > 0
}

type HistoryCandidate struct {
	ID          task.TaskID
	GID         task.GID
	State       task.TaskStateKind
	CompletedAt algebraic.Option[time.Time]
	UpdatedAt   time.Time
}

type HistoryCleanupConfig struct {
	Clock          ports.Clock
	Policy         HistoryCleanupPolicy
	ListCandidates func(ctx context.Context, scope HistoryCleanupScope) ([]HistoryCandidate, error)
	DeleteRecord   func(ctx context.Context, gid task.GID) error
	Logger         *slog.Logger
}

//kakera:opaque
//kakera:failclosed
type HistoryCleanupController struct {
	mu             sync.Mutex
	sweepMu        sync.Mutex
	valid          bool
	starting       bool
	started        bool
	closed         bool
	clock          ports.Clock
	policy         HistoryCleanupPolicy
	interval       time.Duration
	listCandidates func(ctx context.Context, scope HistoryCleanupScope) ([]HistoryCandidate, error)
	deleteRecord   func(ctx context.Context, gid task.GID) error
	logger         *slog.Logger
	nursery        *conc.Nursery
	deletedTotal   atomic.Uint64
}

func NewHistoryCleanupController(cfg HistoryCleanupConfig) (*HistoryCleanupController, error) {
	if cfg.Clock == nil {
		return nil, fmt.Errorf("%w: Clock is required", ports.ErrInvalidArgument)
	}
	if cfg.ListCandidates == nil {
		return nil, fmt.Errorf("%w: ListCandidates callback is required", ports.ErrInvalidArgument)
	}
	if cfg.DeleteRecord == nil {
		return nil, fmt.Errorf("%w: DeleteRecord callback is required", ports.ErrInvalidArgument)
	}
	policy := cfg.Policy
	if policy.MaxItems < 0 {
		return nil, fmt.Errorf("%w: MaxItems must be >= 0", ports.ErrInvalidArgument)
	}
	if policy.MaxAgeDays < 0 {
		return nil, fmt.Errorf("%w: MaxAgeDays must be >= 0", ports.ErrInvalidArgument)
	}
	if policy.Scope == "" {
		policy.Scope = HistoryCleanupScopeCompleted
	}
	if !policy.Scope.IsValid() {
		return nil, fmt.Errorf("%w: invalid cleanup scope %q", ports.ErrInvalidArgument, policy.Scope)
	}
	interval := defaultHistoryCleanupInterval
	if policy.Interval.IsNegative() {
		return nil, fmt.Errorf("%w: Interval must be >= 0", ports.ErrInvalidArgument)
	}
	if policy.Interval.IsPositive() {
		interval = policy.Interval.Std()
		if policy.Enabled() && interval < minHistoryCleanupInterval {
			return nil, fmt.Errorf("%w: Interval must be >= %s", ports.ErrInvalidArgument, minHistoryCleanupInterval)
		}
	}
	return &HistoryCleanupController{
		valid:          true,
		clock:          cfg.Clock,
		policy:         policy,
		interval:       interval,
		listCandidates: cfg.ListCandidates,
		deleteRecord:   cfg.DeleteRecord,
		logger:         cfg.Logger,
	}, nil
}

func (c *HistoryCleanupController) Enabled() bool {
	if c == nil {
		return false
	}
	return c.policy.Enabled()
}

func (c *HistoryCleanupController) DeletedTotal() uint64 {
	if c == nil {
		return 0
	}
	return c.deletedTotal.Load()
}

func (c *HistoryCleanupController) Start(ctx context.Context) error {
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
	if !c.policy.Enabled() {
		return c.commitStart(nil, false)
	}
	nursery, err := conc.NewNursery(ctx)
	if err != nil {
		c.abortStart()
		return err
	}
	if err := c.commitStart(nursery, true); err != nil {
		_ = nursery.Close()
		return err
	}
	return nil
}

func (c *HistoryCleanupController) RunOnce(ctx context.Context) (int, error) {
	if ctx == nil {
		return 0, fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if c == nil {
		return 0, ErrSchedulerClosed
	}
	c.mu.Lock()
	valid := c.valid && !c.closed
	c.mu.Unlock()
	if !valid {
		return 0, ErrSchedulerClosed
	}
	if !c.policy.Enabled() {
		return 0, nil
	}
	return c.runSweep(ctx)
}

func (c *HistoryCleanupController) Close() error {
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
	c.closed = true
	c.valid = false
	nursery := c.nursery
	c.mu.Unlock()
	if nursery != nil {
		_ = nursery.Close()
	}
	return nil
}

func (c *HistoryCleanupController) beginStart() error {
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

func (c *HistoryCleanupController) abortStart() {
	c.mu.Lock()
	c.starting = false
	c.mu.Unlock()
}

func (c *HistoryCleanupController) commitStart(nursery *conc.Nursery, spawn bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.valid || c.closed {
		c.starting = false
		return ErrSchedulerClosed
	}
	c.nursery = nursery
	c.started = true
	c.starting = false
	if !spawn {
		return nil
	}
	if err := nursery.Go(func(runCtx context.Context) error {
		c.runLoop(runCtx)
		return nil
	}); err != nil {
		c.started = false
		c.nursery = nil
		return err
	}
	return nil
}

func (c *HistoryCleanupController) runLoop(runCtx context.Context) {
	if _, err := c.runSweep(runCtx); err != nil && runCtx.Err() == nil && c.logger != nil {
		c.logger.Warn("history cleanup sweep failed", slog.String("error", redact.Error(err)))
	}
	timer := c.clock.NewTimer(c.interval)
	defer timer.Stop()
	for {
		select {
		case <-runCtx.Done():
			return
		case <-timer.C():
		}
		if _, err := c.runSweep(runCtx); err != nil && runCtx.Err() == nil && c.logger != nil {
			c.logger.Warn("history cleanup sweep failed", slog.String("error", redact.Error(err)))
		}
		if runCtx.Err() != nil {
			return
		}
		timer.Reset(c.interval)
	}
}

func (c *HistoryCleanupController) runSweep(ctx context.Context) (int, error) {
	c.sweepMu.Lock()
	defer c.sweepMu.Unlock()

	if err := ctx.Err(); err != nil {
		return 0, err
	}
	candidates, err := c.listCandidates(ctx, c.policy.Scope)
	if err != nil {
		return 0, err
	}
	targets := selectHistoryCleanupTargets(candidates, c.clock.Now(), c.policy)
	deleted := 0
	var firstErr error
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return deleted, err
		}
		if err := c.deleteRecord(ctx, target.GID); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			if c.logger != nil {
				c.logger.Warn("history cleanup delete failed",
					slog.String("gid", target.GID.String()),
					slog.String("error", redact.Error(err)),
				)
			}
			continue
		}
		deleted++
		c.deletedTotal.Add(1)
	}
	if deleted > 0 && c.logger != nil {
		c.logger.Info("history cleanup pruned records",
			slog.Int("deleted", deleted),
			slog.String("scope", string(c.policy.Scope)),
		)
	}
	return deleted, firstErr
}

func isHistoryCandidateEligible(c HistoryCandidate, scope HistoryCleanupScope) bool {
	if !c.State.IsTerminal() {
		return false
	}
	if scope == HistoryCleanupScopeCompleted {
		return c.State == task.StateCompleted
	}
	return c.State == task.StateCompleted || c.State == task.StateError || c.State == task.StateRemoved
}

func markHistoryCleanupTargets(eligible []HistoryCandidate, now time.Time, policy HistoryCleanupPolicy) []bool {
	marked := make([]bool, len(eligible))
	if policy.MaxAgeDays > 0 {
		cutoff := now.UTC().AddDate(0, 0, -policy.MaxAgeDays)
		for i, c := range eligible {
			if c.CompletedAt.OrElse(c.UpdatedAt).UTC().Before(cutoff) {
				marked[i] = true
			}
		}
	}
	if policy.MaxItems > 0 {
		kept := 0
		for i := range eligible {
			if marked[i] {
				continue
			}
			if kept < policy.MaxItems {
				kept++
				continue
			}
			marked[i] = true
		}
	}
	return marked
}

func selectHistoryCleanupTargets(
	candidates []HistoryCandidate,
	now time.Time,
	policy HistoryCleanupPolicy,
) []HistoryCandidate {
	if !policy.Enabled() || len(candidates) == 0 {
		return nil
	}
	eligible := make([]HistoryCandidate, 0, len(candidates))
	for _, c := range candidates {
		if isHistoryCandidateEligible(c, policy.Scope) {
			eligible = append(eligible, c)
		}
	}
	if len(eligible) == 0 {
		return nil
	}

	slices.SortFunc(eligible, func(a, b HistoryCandidate) int {
		at := a.CompletedAt.OrElse(a.UpdatedAt).UTC()
		bt := b.CompletedAt.OrElse(b.UpdatedAt).UTC()
		if cmpT := bt.Compare(at); cmpT != 0 {
			return cmpT
		}
		return cmp.Compare(b.ID, a.ID)
	})

	marked := markHistoryCleanupTargets(eligible, now, policy)
	var targets []HistoryCandidate
	for i := len(eligible) - 1; i >= 0; i-- {
		if !marked[i] {
			continue
		}
		targets = append(targets, eligible[i])
		if len(targets) >= historyCleanupMaxPerSweep {
			break
		}
	}
	return targets
}
