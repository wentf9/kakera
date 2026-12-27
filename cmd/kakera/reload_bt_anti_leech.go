package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/wentf9/kakera/internal/host/engine/bt"
)

func (w *toggleableBTEngine) checkAntiLeechOpen() error {
	if w == nil {
		return bt.ErrInvalidEngine
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.valid {
		return bt.ErrInvalidEngine
	}
	if w.closed {
		return bt.ErrEngineClosed
	}
	return nil
}

func (w *toggleableBTEngine) snapshotEnabledBTEngine() (managedBTEngine, error) {
	if w == nil {
		return nil, bt.ErrInvalidEngine
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.valid {
		return nil, bt.ErrInvalidEngine
	}
	if w.closed {
		return nil, bt.ErrEngineClosed
	}
	if !w.enabled.Load() || w.cur == nil {
		return nil, nil
	}
	return w.cur, nil
}

func (w *toggleableBTEngine) translateDetachedBTEngineClosed(err error) error {
	if !errors.Is(err, bt.ErrEngineClosed) {
		return err
	}
	if openErr := w.checkAntiLeechOpen(); openErr != nil {
		return openErr
	}
	return fmt.Errorf("%w: bt engine was disabled", bt.ErrIllegalState)
}

func (w *toggleableBTEngine) AntiLeechBans() (bt.AntiLeechBanSnapshot, bool, error) {
	if w == nil {
		return bt.AntiLeechBanSnapshot{}, false, bt.ErrInvalidEngine
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.valid {
		return bt.AntiLeechBanSnapshot{}, false, bt.ErrInvalidEngine
	}
	if w.closed {
		return bt.AntiLeechBanSnapshot{}, false, bt.ErrEngineClosed
	}
	if !w.enabled.Load() || w.cur == nil {
		return bt.AntiLeechBanSnapshot{}, false, nil
	}
	return w.cur.AntiLeechBans(), true, nil
}

func (w *toggleableBTEngine) ManualBanPeer(req bt.ManualBanRequest) (bt.AntiLeechBanEntry, error) {
	return w.ManualBanPeerContext(context.Background(), req)
}

func (w *toggleableBTEngine) ManualBanPeerContext(ctx context.Context, req bt.ManualBanRequest) (bt.AntiLeechBanEntry, error) {
	cur, err := w.snapshotEnabledBTEngine()
	if err != nil {
		return bt.AntiLeechBanEntry{}, err
	}
	if cur == nil {
		return bt.AntiLeechBanEntry{}, fmt.Errorf("%w: bt engine is disabled", bt.ErrIllegalState)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	entry, err := cur.ManualBanPeerContext(ctx, req)
	if err != nil {
		return bt.AntiLeechBanEntry{}, w.translateDetachedBTEngineClosed(err)
	}
	return entry, nil
}

func (w *toggleableBTEngine) UnbanPeer(raw string) (bool, error) {
	return w.UnbanPeerContext(context.Background(), raw)
}

func (w *toggleableBTEngine) UnbanPeerContext(ctx context.Context, raw string) (bool, error) {
	cur, err := w.snapshotEnabledBTEngine()
	if err != nil {
		return false, err
	}
	if cur == nil {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	removed, err := cur.UnbanPeerContext(ctx, raw)
	if err != nil {
		if errors.Is(err, bt.ErrEngineClosed) {
			if openErr := w.checkAntiLeechOpen(); openErr != nil {
				return false, openErr
			}
			return false, nil
		}
		return false, err
	}
	return removed, nil
}

func (w *toggleableBTEngine) ClearAntiLeechBans() (int, error) {
	return w.ClearAntiLeechBansContext(context.Background())
}

func (w *toggleableBTEngine) ClearAntiLeechBansContext(ctx context.Context) (int, error) {
	cur, err := w.snapshotEnabledBTEngine()
	if err != nil {
		return 0, err
	}
	if cur == nil {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return cur.ClearAntiLeechBansContext(ctx), nil
}

func (w *toggleableBTEngine) RefreshAntiLeechRules(ctx context.Context) (bt.AntiLeechRuleRefreshResult, error) {
	return w.refreshAntiLeechRules(ctx, false)
}

func (w *toggleableBTEngine) PreemptRefreshAntiLeechRules(ctx context.Context) (bt.AntiLeechRuleRefreshResult, error) {
	return w.refreshAntiLeechRules(ctx, true)
}

func (w *toggleableBTEngine) refreshAntiLeechRules(ctx context.Context, preempt bool) (bt.AntiLeechRuleRefreshResult, error) {
	cur, err := w.snapshotEnabledBTEngine()
	if err != nil {
		return bt.AntiLeechRuleRefreshResult{}, err
	}
	if cur == nil {
		return bt.AntiLeechRuleRefreshResult{}, fmt.Errorf("%w: bt engine is disabled", bt.ErrIllegalState)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var res bt.AntiLeechRuleRefreshResult
	if preempt {
		res, err = cur.PreemptRefreshAntiLeechRules(ctx)
	} else {
		res, err = cur.RefreshAntiLeechRules(ctx)
	}
	if err != nil {
		return bt.AntiLeechRuleRefreshResult{}, w.translateDetachedBTEngineClosed(err)
	}
	return res, nil
}

func (w *toggleableBTEngine) AntiLeechMetrics() bt.AntiLeechMetrics {
	if w == nil {
		return bt.AntiLeechMetrics{}
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.valid || w.closed || !w.enabled.Load() || w.cur == nil {
		return bt.AntiLeechMetrics{}
	}
	return w.cur.AntiLeechMetrics()
}

func (w *toggleableBTEngine) StartDeferredSubscribers() error {
	cur, err := w.snapshotEnabledBTEngine()
	if err != nil || cur == nil {
		return err
	}
	if err := cur.StartDeferredSubscribers(); err != nil {
		return w.translateDetachedBTEngineClosed(err)
	}
	return nil
}

func (w *toggleableBTEngine) WaitTrackerSync(ctx context.Context) error {
	cur, err := w.snapshotEnabledBTEngine()
	if err != nil || cur == nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := cur.WaitTrackerSync(ctx); err != nil {
		return w.translateDetachedBTEngineClosed(err)
	}
	return nil
}

func (w *toggleableBTEngine) RefreshTrackers(ctx context.Context) ([]string, error) {
	return w.refreshTrackers(ctx, false)
}

func (w *toggleableBTEngine) PreemptRefreshTrackers(ctx context.Context) ([]string, error) {
	return w.refreshTrackers(ctx, true)
}

func (w *toggleableBTEngine) refreshTrackers(ctx context.Context, preempt bool) ([]string, error) {
	cur, err := w.snapshotEnabledBTEngine()
	if err != nil || cur == nil {
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var trackers []string
	if preempt {
		trackers, err = cur.PreemptRefreshTrackers(ctx)
	} else {
		trackers, err = cur.RefreshTrackers(ctx)
	}
	if err != nil {
		return nil, w.translateDetachedBTEngineClosed(err)
	}
	return trackers, nil
}

func (w *toggleableBTEngine) ActiveSessionTrackers(infoHash string) []string {
	cur, err := w.snapshotEnabledBTEngine()
	if err != nil || cur == nil {
		return nil
	}
	return cur.ActiveSessionTrackers(infoHash)
}
