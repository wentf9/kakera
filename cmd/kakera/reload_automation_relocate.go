package main

import (
	"context"
	"fmt"
	"time"

	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/automation"
	"github.com/wentf9/kakera/internal/host/config"
)

type relocateCumulativeTotals struct {
	runsTotal      uint64
	relocatedTotal uint64
	ambiguousTotal uint64
	settlingTotal  uint64
	errorsTotal    uint64
	lastRunAt      time.Time
}

func (t *relocateCumulativeTotals) add(m automation.RelocateMetricsSnapshot, lastRunAt time.Time) {
	t.runsTotal += m.RunsTotal
	t.relocatedTotal += m.RelocatedTotal
	t.ambiguousTotal += m.AmbiguousTotal
	t.settlingTotal += m.SettlingTotal
	t.errorsTotal += m.ErrorsTotal
	if lastRunAt.After(t.lastRunAt) {
		t.lastRunAt = lastRunAt
	}
}

type stagedRelocateCtrl struct {
	consumed        bool
	next            *automation.RelocateController
	globalEnabled   bool
	relocateEnabled bool
}

func (s *stagedRelocateCtrl) abort() {
	if s == nil || s.consumed {
		return
	}
	s.consumed = true
	if s.next != nil {
		_ = s.next.Close()
		s.next = nil
	}
}

func (d automationDeps) hasRelocateDeps() bool {
	return d.relocateFS != nil && d.relocateTasks != nil && d.relocateEvents != nil && d.relocateStore != nil
}

func (h *automationHolder) isRelocateOpen() bool {
	h.relocateMu.Lock()
	ok := h.relocateValid && !h.relocateClosed
	h.relocateMu.Unlock()
	return ok
}

func (h *automationHolder) prepareRelocate(cfg *config.Config) (*stagedRelocateCtrl, error) {
	if h == nil || cfg == nil {
		return nil, automation.ErrControllerClosed
	}
	if err := h.checkOpen(); err != nil {
		return nil, err
	}
	ctrl, err := automation.NewRelocateController(buildRelocateControllerConfig(cfg.Automation, h.deps))
	if err != nil {
		return nil, wrapAutomationPreflightErr(err)
	}
	return &stagedRelocateCtrl{next: ctrl, globalEnabled: cfg.Automation.Enabled, relocateEnabled: cfg.Automation.Relocate.Enabled}, nil
}

func buildRelocateControllerConfig(autoCfg config.AutomationConfig, deps automationDeps) automation.RelocateControllerConfig {
	return automation.RelocateControllerConfig{
		Enabled:              autoCfg.Enabled && autoCfg.Relocate.Enabled,
		PollInterval:         autoCfg.Relocate.PollInterval,
		EventDebounce:        autoCfg.Relocate.EventDebounce,
		SettleDelay:          autoCfg.Relocate.SettleDelay,
		HTTPTimeout:          autoCfg.Relocate.HTTPTimeout,
		MaxResponseBytes:     autoCfg.Relocate.MaxResponseBytes,
		HistoryRetentionDays: autoCfg.Relocate.HistoryRetentionDays,
		Rules:                config.CloneRelocateRules(autoCfg.Relocate.Rules),
		Clock:                deps.clk,
		Env:                  deps.env,
		FS:                   deps.relocateFS,
		HTTP:                 deps.httpProvider,
		Tasks:                deps.relocateTasks,
		Events:               deps.relocateEvents,
		Store:                deps.relocateStore,
		Logger:               deps.logger,
	}
}

func (h *automationHolder) commitRelocate(st *stagedRelocateCtrl) error {
	if st == nil || st.consumed || st.next == nil {
		return fmt.Errorf("%w: invalid staged relocate reload", config.ErrInvalidConfig)
	}
	h.relocateMu.Lock()
	defer h.relocateMu.Unlock()
	if !h.relocateValid || h.relocateClosed {
		st.abort()
		return automation.ErrControllerClosed
	}
	if err := h.runCtx.Err(); err != nil {
		st.abort()
		return err
	}
	st.consumed = true
	nextCtrl := st.next
	st.next = nil
	if h.relocateCtrl != nil {
		_ = h.relocateCtrl.Close()
		h.relocatePrev.add(h.relocateCtrl.Metrics(), h.relocateCtrl.Status().LastRunAt)
		h.relocateCtrl = nil
	}
	if err := nextCtrl.Start(h.runCtx); err != nil {
		_ = nextCtrl.Close()
		return err
	}
	h.relocateCtrl = nextCtrl
	h.relocateGlobalEnabled = st.globalEnabled
	h.relocateEnabled = st.relocateEnabled
	return nil
}

func (h *automationHolder) commitStagedRelocate(st *stagedAutomationReload, watchCommitted, rssCommitted bool) error {
	if st.relocate == nil {
		return nil
	}
	rels := st.relocate
	st.relocate = nil
	if err := h.commitRelocate(rels); err != nil {
		h.restoreRelocate(st.prevCfg)
		if rssCommitted {
			h.restoreRSS(st.prevCfg)
		}
		if watchCommitted {
			h.restoreWatch(st.prevCfg)
		}
		return err
	}
	return nil
}

func (h *automationHolder) restoreRelocate(prevCfg *config.Config) {
	if h == nil || prevCfg == nil || h.runCtx.Err() != nil {
		return
	}
	if rels, err := h.prepareRelocate(prevCfg); err == nil {
		_ = h.commitRelocate(rels)
	}
}

func (h *automationHolder) closeRelocate() error {
	var relocateErr error
	h.relocateMu.Lock()
	if !h.relocateClosed {
		h.relocateClosed = true
		h.relocateValid = false
		if h.relocateCtrl != nil {
			ctrl := h.relocateCtrl
			h.relocateCtrl = nil
			relocateErr = ctrl.Close()
			h.relocatePrev.add(ctrl.Metrics(), ctrl.Status().LastRunAt)
		}
	}
	h.relocateMu.Unlock()
	return relocateErr
}

func (h *automationHolder) activeRelocateCtrl() (*automation.RelocateController, bool, bool, time.Time, error) {
	if h == nil {
		return nil, false, false, time.Time{}, automation.ErrControllerClosed
	}
	h.relocateMu.Lock()
	defer h.relocateMu.Unlock()
	if !h.relocateValid || h.relocateClosed || h.relocateCtrl == nil {
		return nil, false, false, time.Time{}, automation.ErrControllerClosed
	}
	return h.relocateCtrl, h.relocateGlobalEnabled, h.relocateEnabled, h.relocatePrev.lastRunAt, nil
}

func (h *automationHolder) RelocateMetrics() automation.RelocateMetricsSnapshot {
	if h == nil {
		return automation.RelocateMetricsSnapshot{}
	}
	h.relocateMu.Lock()
	totals := h.relocatePrev
	active := 0
	if h.relocateCtrl != nil {
		rm := h.relocateCtrl.Metrics()
		active = rm.RulesActive
		totals.add(rm, time.Time{})
	}
	h.relocateMu.Unlock()
	return automation.RelocateMetricsSnapshot{
		RulesActive:    active,
		RunsTotal:      totals.runsTotal,
		RelocatedTotal: totals.relocatedTotal,
		AmbiguousTotal: totals.ambiguousTotal,
		SettlingTotal:  totals.settlingTotal,
		ErrorsTotal:    totals.errorsTotal,
	}
}

func (h *automationHolder) populateRelocateMetrics(out *api.AutomationMetricsSnapshot) {
	rm := h.RelocateMetrics()
	out.RelocateRulesActive = rm.RulesActive
	out.RelocateRunsTotal = rm.RunsTotal
	out.RelocateRelocatedTotal = rm.RelocatedTotal
	out.RelocateAmbiguousTotal = rm.AmbiguousTotal
	out.RelocateSettlingTotal = rm.SettlingTotal
	out.RelocateErrorsTotal = rm.ErrorsTotal
}

func (h *automationHolder) RelocateStatus(ctx context.Context) (automation.RelocateStatusSnapshot, bool, bool, automation.RelocateMetricsSnapshot, error) {
	if ctx != nil && ctx.Err() != nil {
		return automation.RelocateStatusSnapshot{}, false, false, automation.RelocateMetricsSnapshot{}, ctx.Err()
	}
	ctrl, globalEnabled, relocateEnabled, prevLastRunAt, err := h.activeRelocateCtrl()
	if err != nil {
		return automation.RelocateStatusSnapshot{}, false, false, automation.RelocateMetricsSnapshot{}, err
	}
	snap := ctrl.Status()
	if snap.LastRunAt.IsZero() && !prevLastRunAt.IsZero() {
		snap.LastRunAt = prevLastRunAt
	}
	return snap, globalEnabled, relocateEnabled, h.RelocateMetrics(), nil
}

func (h *automationHolder) ReconcileRelocate(ctx context.Context, req automation.RelocateReconcileRequest) (automation.RelocateReconcileResult, error) {
	ctrl, _, _, _, err := h.activeRelocateCtrl()
	if err != nil {
		return automation.RelocateReconcileResult{}, err
	}
	return ctrl.ReconcileNow(ctx, req)
}

func (h *automationHolder) TestRelocateRule(ctx context.Context, req automation.RelocateTestRequest) (automation.RelocateTestResult, error) {
	ctrl, _, _, _, err := h.activeRelocateCtrl()
	if err != nil {
		return automation.RelocateTestResult{}, err
	}
	return ctrl.TestRule(ctx, req)
}

func (h *automationHolder) ListRelocateHistory(ctx context.Context, filter automation.RelocateHistoryFilter) (automation.RelocateHistoryPage, error) {
	ctrl, _, _, _, err := h.activeRelocateCtrl()
	if err != nil {
		return automation.RelocateHistoryPage{}, err
	}
	return ctrl.ListHistory(ctx, filter)
}

func relocateConfigChanged(prev, next config.AutomationConfig) bool {
	return prev.Enabled != next.Enabled ||
		prev.Relocate.Enabled != next.Relocate.Enabled ||
		!prev.Relocate.PollInterval.Equal(next.Relocate.PollInterval) ||
		!prev.Relocate.EventDebounce.Equal(next.Relocate.EventDebounce) ||
		!prev.Relocate.SettleDelay.Equal(next.Relocate.SettleDelay) ||
		!prev.Relocate.HTTPTimeout.Equal(next.Relocate.HTTPTimeout) ||
		prev.Relocate.MaxResponseBytes != next.Relocate.MaxResponseBytes ||
		prev.Relocate.HistoryRetentionDays != next.Relocate.HistoryRetentionDays ||
		!config.RelocateRulesEqual(prev.Relocate.Rules, next.Relocate.Rules)
}
