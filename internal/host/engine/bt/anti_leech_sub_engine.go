package bt

import (
	"context"
	"errors"
	"slices"
)

func (r *compiledSubscribedRules) counts() (cidrs, peerIDs, clientNames int) {
	if r == nil {
		return 0, 0, 0
	}
	return r.cidrCount, len(r.blockedPeerIDs), len(r.blockedClientNames)
}

func (g *antiLeechGuard) matchBlockedPeerIDLocked(rawPeerID [20]byte) (bool, string) {
	if matched, rule := g.rules.matchPeerID(rawPeerID); matched {
		return true, rule
	}
	return g.subscribedRules.matchPeerID(rawPeerID)
}

func (g *antiLeechGuard) matchBlockedClientNameLocked(clientName string) (bool, string) {
	if matched, rule := g.rules.matchClientName(clientName); matched {
		return true, rule
	}
	return g.subscribedRules.matchClientName(clientName)
}

func (g *antiLeechGuard) applySubscribedRules(compiled *compiledSubscribedRules, okDelta, errDelta uint64) {
	if !g.IsValid() {
		return
	}
	g.mu.Lock()
	g.ruleRefreshesOK += okDelta
	g.ruleRefreshesError += errDelta
	shouldSweep := false
	if g.enabled {
		g.subscribedRules = compiled
		shouldSweep = true
	}
	g.mu.Unlock()
	if shouldSweep {
		g.signalSweep()
	}
}

func (g *antiLeechGuard) clearSubscribedRules() {
	if !g.IsValid() {
		return
	}
	g.mu.Lock()
	g.subscribedRules = nil
	g.mu.Unlock()
}

func (g *antiLeechGuard) subscribedCounts() (cidrs, peerIDs, clientNames int) {
	if !g.IsValid() {
		return 0, 0, 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.enabled {
		return 0, 0, 0
	}
	return g.subscribedRules.counts()
}

func (e *Engine) applySubscribedAntiLeechRules(compiled *compiledSubscribedRules, okDelta, errDelta uint64) {
	if e == nil || e.closed.Load() || !e.antiLeech.IsValid() {
		return
	}
	e.antiLeech.applySubscribedRules(compiled, okDelta, errDelta)
}

func (e *Engine) initAntiLeechRuleSubscriber(deferStart bool) error {
	if !e.cfg.AntiLeech.Enabled || len(e.cfg.AntiLeech.RuleSubscribeURLs) == 0 {
		return nil
	}
	var (
		sub *antiLeechRuleSubscriber
		err error
	)
	if deferStart {
		sub, err = newAntiLeechRuleSubscriberPaused(
			e.cfg, e.cfg.AntiLeech.RuleSubscribeURLs, e.cfg.AntiLeech.RuleRefreshInterval,
			e.cfg.UserAgent, e.logger, nil, e.applySubscribedAntiLeechRules,
		)
	} else {
		sub, err = newAntiLeechRuleSubscriber(
			e.cfg, e.cfg.AntiLeech.RuleSubscribeURLs, e.cfg.AntiLeech.RuleRefreshInterval,
			e.cfg.UserAgent, e.logger, nil, e.applySubscribedAntiLeechRules,
		)
	}
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.ruleSub = sub
	e.mu.Unlock()
	return nil
}

func (e *Engine) closeRemainingRuleSub() error {
	e.mu.Lock()
	sub := e.ruleSub
	e.ruleSub = nil
	e.mu.Unlock()
	if sub != nil {
		return sub.Close()
	}
	return nil
}

func (e *Engine) antiLeechRuleSubStatus() []AntiLeechRuleSubscriptionStatus {
	e.mu.Lock()
	sub := e.ruleSub
	e.mu.Unlock()
	if sub == nil {
		return []AntiLeechRuleSubscriptionStatus{}
	}
	return sub.Status()
}

func ruleSubDiffers(curSub *antiLeechRuleSubscriber, norm RuntimeConfigUpdate) bool {
	if curSub == nil {
		return false
	}
	return !slices.Equal(curSub.urls, norm.AntiLeech.RuleSubscribeURLs) ||
		curSub.interval != norm.AntiLeech.RuleRefreshInterval ||
		curSub.userAgent != norm.Client.UserAgent
}

func (e *Engine) storeRuleSubDesiredLocked(norm RuntimeConfigUpdate) {
	e.ruleSubURLs = slices.Clone(norm.AntiLeech.RuleSubscribeURLs)
	e.ruleSubInterval = norm.AntiLeech.RuleRefreshInterval
	e.ruleSubUA = norm.Client.UserAgent
}

func (e *Engine) prepareAntiLeechRuleSubIfNeeded(needStart bool, norm RuntimeConfigUpdate, seed map[string]ruleSubFeedState) (*antiLeechRuleSubscriber, error) {
	if !needStart {
		return nil, nil
	}
	if e.closed.Load() {
		return nil, ErrEngineClosed
	}
	return newAntiLeechRuleSubscriberPaused(
		e.cfg, norm.AntiLeech.RuleSubscribeURLs, norm.AntiLeech.RuleRefreshInterval,
		norm.Client.UserAgent, e.logger, seed, e.applySubscribedAntiLeechRules,
	)
}

func (e *Engine) clearRuleSubIfMatch(target *antiLeechRuleSubscriber) {
	e.mu.Lock()
	if e.ruleSub == target {
		e.ruleSub = nil
	}
	e.mu.Unlock()
}

func (e *Engine) startRuleSub(sub *antiLeechRuleSubscriber) error {
	if sub == nil {
		return nil
	}
	if err := sub.start(); err != nil {
		e.clearRuleSubIfMatch(sub)
		_ = sub.Close()
		if e.closed.Load() {
			return ErrEngineClosed
		}
		return err
	}
	return nil
}

type ruleSubReconcilePlan struct {
	urlsChanged bool
	needStop    bool
	needStart   bool
	switching   bool
	oldSub      *antiLeechRuleSubscriber
}

func (e *Engine) planRuleSubReconcileLocked(norm RuntimeConfigUpdate, wantSub bool) ruleSubReconcilePlan {
	urlsChanged := !slices.Equal(e.ruleSubURLs, norm.AntiLeech.RuleSubscribeURLs)
	curSub := e.ruleSub
	subChanged := ruleSubDiffers(curSub, norm)
	needStop := curSub != nil && (!wantSub || subChanged)
	needStart := wantSub && (curSub == nil || subChanged)
	plan := ruleSubReconcilePlan{
		urlsChanged: urlsChanged,
		needStop:    needStop,
		needStart:   needStart,
		switching:   needStop && needStart,
	}
	if !needStop && !needStart {
		e.storeRuleSubDesiredLocked(norm)
		return plan
	}
	if needStop {
		plan.oldSub = curSub
		e.ruleSub = nil
	}
	if plan.switching {
		e.ruleSubSwitching = true
	}
	return plan
}

func (e *Engine) clearRuleSubSwitching() {
	e.mu.Lock()
	e.ruleSubSwitching = false
	e.mu.Unlock()
}

func (e *Engine) closeOldRuleSubForSeed(oldSub *antiLeechRuleSubscriber, needStart bool) map[string]ruleSubFeedState {
	if oldSub == nil {
		return nil
	}
	_ = oldSub.Close()
	if !needStart {
		return nil
	}
	return oldSub.seedSnapshot()
}

func (e *Engine) reconcileAntiLeechRuleSub(norm RuntimeConfigUpdate) error {
	wantSub := norm.AntiLeech.Enabled && len(norm.AntiLeech.RuleSubscribeURLs) > 0

	e.mu.Lock()
	if e.closed.Load() {
		e.mu.Unlock()
		return ErrEngineClosed
	}
	plan := e.planRuleSubReconcileLocked(norm, wantSub)
	e.mu.Unlock()

	if !plan.needStop && !plan.needStart {
		if !wantSub {
			e.antiLeech.clearSubscribedRules()
		}
		return nil
	}
	switching := plan.switching
	if switching {
		defer func() {
			if switching {
				e.clearRuleSubSwitching()
			}
		}()
	}

	seed := e.closeOldRuleSubForSeed(plan.oldSub, plan.needStart)
	if !wantSub || (plan.urlsChanged && len(seed) == 0) {
		e.antiLeech.clearSubscribedRules()
	}
	nextSub, err := e.prepareAntiLeechRuleSubIfNeeded(plan.needStart, norm, seed)
	if err != nil {
		return err
	}
	e.mu.Lock()
	if e.closed.Load() {
		e.ruleSubSwitching = false
		switching = false
		e.mu.Unlock()
		if nextSub != nil {
			_ = nextSub.Close()
		}
		return ErrEngineClosed
	}
	if plan.needStart {
		e.ruleSub = nextSub
	}
	e.ruleSubSwitching = false
	switching = false
	e.storeRuleSubDesiredLocked(norm)
	e.mu.Unlock()

	if !norm.DeferSubscriberStart {
		return e.startRuleSub(nextSub)
	}
	return nil
}

func (e *Engine) currentRuleSubForRefresh() (*antiLeechRuleSubscriber, bool, error) {
	if e.closed.Load() {
		return nil, false, ErrEngineClosed
	}
	if !e.antiLeech.isEnabled() {
		return nil, false, ErrIllegalState
	}
	e.mu.Lock()
	if e.closed.Load() {
		e.mu.Unlock()
		return nil, false, ErrEngineClosed
	}
	sub := e.ruleSub
	switching := e.ruleSubSwitching
	e.mu.Unlock()
	return sub, switching, nil
}

func (e *Engine) buildRuleRefreshResult(statuses []AntiLeechRuleSubscriptionStatus) AntiLeechRuleRefreshResult {
	cidrs, peerIDs, clients := e.antiLeech.subscribedCounts()
	return AntiLeechRuleRefreshResult{
		SubscribedCIDRCount:       cidrs,
		SubscribedPeerIDCount:     peerIDs,
		SubscribedClientNameCount: clients,
		RuleSubscriptions:         statuses,
	}
}

func (e *Engine) currentRuleSubAfterSwap() (*antiLeechRuleSubscriber, bool, error) {
	e.configMu.Lock()
	defer e.configMu.Unlock()
	return e.currentRuleSubForRefresh()
}

func (e *Engine) nextRuleSubAfterSwap(ctx context.Context) (*antiLeechRuleSubscriber, bool, error) {
	if e.closed.Load() {
		return nil, false, ErrEngineClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	return e.currentRuleSubAfterSwap()
}

func (e *Engine) RefreshAntiLeechRules(ctx context.Context) (AntiLeechRuleRefreshResult, error) {
	return e.refreshAntiLeechRules(ctx, false)
}

func (e *Engine) PreemptRefreshAntiLeechRules(ctx context.Context) (AntiLeechRuleRefreshResult, error) {
	return e.refreshAntiLeechRules(ctx, true)
}

func (e *Engine) invokeRuleSubRefresh(
	sub *antiLeechRuleSubscriber,
	ctx context.Context,
	preempt bool,
) ([]AntiLeechRuleSubscriptionStatus, error) {
	if preempt {
		return sub.RefreshNowPreempt(ctx)
	}
	return sub.RefreshNow(ctx)
}

func (e *Engine) validateRuleRefreshCall(ctx context.Context) (context.Context, error) {
	if err := e.checkUsable(); err != nil {
		return nil, err
	}
	if !e.antiLeech.IsValid() {
		return nil, ErrInvalidEngine
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ctx, nil
}

func (e *Engine) refreshAntiLeechRules(ctx context.Context, preempt bool) (AntiLeechRuleRefreshResult, error) {
	ctx, err := e.validateRuleRefreshCall(ctx)
	if err != nil {
		return AntiLeechRuleRefreshResult{}, err
	}
	sub, switching, err := e.currentRuleSubForRefresh()
	if err != nil {
		return AntiLeechRuleRefreshResult{}, err
	}
	var prevSub *antiLeechRuleSubscriber
	for range maxRuleRefreshRetries {
		if sub == nil && !switching {
			return AntiLeechRuleRefreshResult{RuleSubscriptions: []AntiLeechRuleSubscriptionStatus{}}, nil
		}
		if sub == nil {
			sub, switching, err = e.nextRuleSubAfterSwap(ctx)
			if err != nil {
				return AntiLeechRuleRefreshResult{}, err
			}
			continue
		}
		if sub == prevSub {
			return AntiLeechRuleRefreshResult{}, ErrIllegalState
		}
		prevSub = sub
		statuses, refreshErr := e.invokeRuleSubRefresh(sub, ctx, preempt)
		if refreshErr == nil {
			return e.buildRuleRefreshResult(statuses), nil
		}
		if !errors.Is(refreshErr, errRuleSubStopped) {
			return AntiLeechRuleRefreshResult{}, refreshErr
		}
		sub, switching, err = e.nextRuleSubAfterSwap(ctx)
		if err != nil {
			return AntiLeechRuleRefreshResult{}, err
		}
	}
	if e.closed.Load() {
		return AntiLeechRuleRefreshResult{}, ErrEngineClosed
	}
	return AntiLeechRuleRefreshResult{}, ErrIllegalState
}

func (e *Engine) StopAntiLeechRuleSubscriber() error {
	if e == nil || !e.valid {
		return ErrInvalidEngine
	}
	e.configMu.Lock()
	defer e.configMu.Unlock()

	if err := e.checkUsable(); err != nil {
		return err
	}
	e.mu.Lock()
	if e.closed.Load() {
		e.mu.Unlock()
		return ErrEngineClosed
	}
	oldSub := e.ruleSub
	e.ruleSub = nil
	e.mu.Unlock()

	if oldSub != nil {
		return oldSub.Close()
	}
	return nil
}
