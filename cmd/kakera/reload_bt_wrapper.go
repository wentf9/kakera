package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
)

const (
	keyBTEnabled          = "bt.enabled"
	btWrapperCloseTimeout = 5 * time.Second
)

type managedBTEngine interface {
	ports.ProtocolEngine
	ports.GlobalDownloadLimiterAwareEngine
	ports.GlobalUploadLimitAwareEngine
	UpdateConfig(upd bt.RuntimeConfigUpdate) (bt.UpdateResult, error)
	StartDeferredSubscribers() error
	StopTrackerSubscriber() error
	StopAntiLeechRuleSubscriber() error
	WaitTrackerSync(ctx context.Context) error
	RefreshTrackers(ctx context.Context) ([]string, error)
	PreemptRefreshTrackers(ctx context.Context) ([]string, error)
	ActiveSessionTrackers(infoHash string) []string
	RetireIfIdle() bool
	ActiveSessionCount() int
	EffectiveClientConfig() bt.ClientRuntimeConfig
	PendingFields() []string
	AntiLeechBans() bt.AntiLeechBanSnapshot
	ManualBanPeer(req bt.ManualBanRequest) (bt.AntiLeechBanEntry, error)
	ManualBanPeerContext(ctx context.Context, req bt.ManualBanRequest) (bt.AntiLeechBanEntry, error)
	UnbanPeer(raw string) (bool, error)
	UnbanPeerContext(ctx context.Context, raw string) (bool, error)
	ClearAntiLeechBans() int
	ClearAntiLeechBansContext(ctx context.Context) int
	RefreshAntiLeechRules(ctx context.Context) (bt.AntiLeechRuleRefreshResult, error)
	PreemptRefreshAntiLeechRules(ctx context.Context) (bt.AntiLeechRuleRefreshResult, error)
	AntiLeechMetrics() bt.AntiLeechMetrics
	CloseContext(ctx context.Context) error
}

type btEngineFactory func(bt.Config) (managedBTEngine, error)

func defaultNewBTEngine(cfg bt.Config) (managedBTEngine, error) {
	eng, err := bt.NewEngine(cfg)
	if err != nil {
		return nil, err
	}
	return eng, nil
}

type stagedBTReload struct {
	consumed             bool
	enabled              bool
	deferSubscriberStart bool
	update               bt.RuntimeConfigUpdate
}

func (s *stagedBTReload) abort() {
	if s == nil {
		return
	}
	s.consumed = true
}

// toggleableBTEngine keeps the scheduler's engine slice immutable across bt.enabled toggles.
// Lock order: configReloader.mu -> toggleableBTEngine.mu -> bt.Engine.configMu -> bt.Engine.mu.
// OnClientActivated/OnIdle may fire under w.mu.RLock (via Start) and must dispatch asynchronously.
//
//kakera:opaque
//kakera:failclosed
type toggleableBTEngine struct {
	base         bt.Config
	newEngine    btEngineFactory
	closeTimeout time.Duration
	valid        bool

	enabled atomic.Bool

	mu              sync.RWMutex
	closed          bool
	cur             managedBTEngine
	draining        bool
	closingDone     chan struct{}
	globalDLLimiter ports.RateLimiter
	globalULBps     int64
}

var (
	_ ports.ProtocolEngine                             = (*toggleableBTEngine)(nil)
	_ ports.OptionalProtocolEngine                     = (*toggleableBTEngine)(nil)
	_ ports.GlobalDownloadLimiterAwareEngine           = (*toggleableBTEngine)(nil)
	_ ports.GlobalUploadLimitAwareEngine               = (*toggleableBTEngine)(nil)
	_ io.Closer                                        = (*toggleableBTEngine)(nil)
	_ interface{ CloseContext(context.Context) error } = (*toggleableBTEngine)(nil)
	_ managedBTEngine                                  = (*bt.Engine)(nil)
)

func newToggleableBTEngine(base bt.Config, cfg *config.Config) (*toggleableBTEngine, error) {
	return newToggleableBTEngineWithFactory(base, cfg, defaultNewBTEngine)
}

func newToggleableBTEngineWithFactory(
	base bt.Config,
	cfg *config.Config,
	factory btEngineFactory,
) (*toggleableBTEngine, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil config", config.ErrInvalidConfig)
	}
	if factory == nil {
		return nil, fmt.Errorf("%w: nil bt engine factory", config.ErrInvalidConfig)
	}

	baseCopy := base
	if baseCopy.PartSuffix == "" {
		baseCopy.PartSuffix = cfg.Storage.PartSuffix
	}
	baseCopy.TrackerSubscribeURLs = nil
	baseCopy.TrackerRefreshInterval = 0
	baseCopy.AntiLeech = bt.AntiLeechConfig{}

	if !cfg.BT.Enabled {
		if err := bt.ValidateConfig(mergeBTConfig(baseCopy, bt.RuntimeConfigUpdate{})); err != nil {
			return nil, fmt.Errorf("%w: validate bt engine config: %w", config.ErrInvalidConfig, err)
		}
		return &toggleableBTEngine{
			base:         baseCopy,
			newEngine:    factory,
			closeTimeout: btWrapperCloseTimeout,
			valid:        true,
		}, nil
	}

	upd, err := btRuntimeUpdateFromConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: validate bt engine config: %w", config.ErrInvalidConfig, err)
	}
	fullCfg := mergeBTConfig(baseCopy, upd)
	if err := bt.ValidateConfig(fullCfg); err != nil {
		return nil, fmt.Errorf("%w: validate bt engine config: %w", config.ErrInvalidConfig, err)
	}
	eng, err := factory(fullCfg)
	if err != nil {
		return nil, fmt.Errorf("init bt engine: %w", err)
	}
	if eng == nil {
		return nil, bt.ErrInvalidEngine
	}
	w := &toggleableBTEngine{
		base:         baseCopy,
		newEngine:    factory,
		closeTimeout: btWrapperCloseTimeout,
		valid:        true,
		cur:          eng,
	}
	w.enabled.Store(true)
	return w, nil
}

func (w *toggleableBTEngine) IsValid() bool {
	if w == nil {
		return false
	}
	w.mu.RLock()
	valid := w.valid && !w.closed
	w.mu.RUnlock()
	return valid
}

func (w *toggleableBTEngine) Protocol() task.Protocol {
	return task.ProtocolBitTorrent
}

func (w *toggleableBTEngine) IsEnabled() bool {
	return w != nil && w.valid && w.enabled.Load()
}

func (w *toggleableBTEngine) CanHandle(rawURI string) bool {
	if w == nil {
		return false
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.valid || w.closed || !w.enabled.Load() || w.cur == nil {
		return false
	}
	return w.cur.CanHandle(rawURI)
}

// Start holds w.mu.RLock across w.cur.Start so concurrent disable cannot observe 0 active sessions and close cur mid-Start.
func (w *toggleableBTEngine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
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
		return nil, engine.ErrUnsupportedProtocol
	}
	return w.cur.Start(ctx, t, opts, cb)
}

func (w *toggleableBTEngine) SetGlobalDownloadLimiter(lim ports.RateLimiter) error {
	if w == nil {
		return bt.ErrInvalidEngine
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.valid {
		return bt.ErrInvalidEngine
	}
	if w.closed {
		return bt.ErrEngineClosed
	}
	if w.cur != nil {
		if err := w.cur.SetGlobalDownloadLimiter(lim); err != nil {
			return err
		}
	}
	w.globalDLLimiter = lim
	return nil
}

func (w *toggleableBTEngine) SetGlobalUploadLimit(bps int64) error {
	if w == nil {
		return bt.ErrInvalidEngine
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.valid {
		return bt.ErrInvalidEngine
	}
	if w.closed {
		return bt.ErrEngineClosed
	}
	if bps < 0 {
		return fmt.Errorf("%w: global upload limit must be >= 0, got %d", ports.ErrInvalidArgument, bps)
	}
	if w.cur != nil {
		if err := w.cur.SetGlobalUploadLimit(bps); err != nil {
			return err
		}
	}
	w.globalULBps = bps
	return nil
}

func (w *toggleableBTEngine) EffectiveClientConfig() (bt.ClientRuntimeConfig, bool) {
	if w == nil {
		return bt.ClientRuntimeConfig{}, false
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.valid || w.closed || !w.enabled.Load() || w.cur == nil {
		return bt.ClientRuntimeConfig{}, false
	}
	return w.cur.EffectiveClientConfig(), true
}

func (w *toggleableBTEngine) PendingFields() []string {
	if w == nil {
		return nil
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.valid || w.closed || w.cur == nil {
		return nil
	}
	if w.draining {
		return []string{keyBTEnabled}
	}
	fields := w.cur.PendingFields()
	if len(fields) == 0 {
		return nil
	}
	out := slices.Clone(fields)
	slices.Sort(out)
	return slices.Compact(out)
}

func (w *toggleableBTEngine) Prepare(cfg *config.Config) (*stagedBTReload, error) {
	return w.PrepareWithDefer(cfg, false)
}

func (w *toggleableBTEngine) PrepareWithDefer(cfg *config.Config, deferSubscriberStart bool) (*stagedBTReload, error) {
	if w == nil {
		return nil, bt.ErrInvalidEngine
	}
	w.mu.RLock()
	valid, closed, hasCur := w.valid, w.closed, w.cur != nil
	w.mu.RUnlock()
	if !valid {
		return nil, bt.ErrInvalidEngine
	}
	if closed {
		return nil, bt.ErrEngineClosed
	}
	if cfg == nil {
		return nil, fmt.Errorf("%w: nil config", config.ErrInvalidConfig)
	}
	upd, err := btRuntimeUpdateFromConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", config.ErrInvalidConfig, err)
	}
	if !cfg.BT.Enabled {
		if err := bt.ValidateRuntimeConfigUpdate(upd); err != nil {
			return nil, fmt.Errorf("%w: %w", config.ErrInvalidConfig, err)
		}
		return &stagedBTReload{enabled: false}, nil
	}
	upd.DeferSubscriberStart = deferSubscriberStart
	if hasCur {
		err = bt.ValidateRuntimeConfigUpdate(upd)
	} else {
		err = bt.ValidateConfig(mergeBTConfig(w.base, upd))
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", config.ErrInvalidConfig, err)
	}
	return &stagedBTReload{
		enabled:              true,
		deferSubscriberStart: deferSubscriberStart,
		update:               upd,
	}, nil
}

func (w *toggleableBTEngine) Commit(ctx context.Context, staged *stagedBTReload) (bt.UpdateResult, error) {
	if w == nil {
		staged.abort()
		return bt.UpdateResult{}, bt.ErrInvalidEngine
	}
	if staged == nil {
		return bt.UpdateResult{}, nil
	}
	w.mu.Lock()
	if !w.valid {
		w.mu.Unlock()
		staged.abort()
		return bt.UpdateResult{}, bt.ErrInvalidEngine
	}
	if w.closed {
		w.mu.Unlock()
		staged.abort()
		return bt.UpdateResult{}, bt.ErrEngineClosed
	}
	if staged.consumed {
		w.mu.Unlock()
		return bt.UpdateResult{}, fmt.Errorf("%w: bt reload already consumed", config.ErrInvalidConfig)
	}
	staged.consumed = true
	w.mu.Unlock()

	if !staged.enabled {
		return w.commitDisable(ctx)
	}
	return w.commitEnable(staged.update)
}

func (w *toggleableBTEngine) Apply(ctx context.Context, cfg *config.Config) (bt.UpdateResult, error) {
	staged, err := w.Prepare(cfg)
	if err != nil {
		return bt.UpdateResult{}, err
	}
	return w.Commit(ctx, staged)
}

func (w *toggleableBTEngine) commitDisable(ctx context.Context) (bt.UpdateResult, error) {
	w.mu.Lock()
	w.waitClosingLocked()
	if w.closed {
		w.mu.Unlock()
		return bt.UpdateResult{}, bt.ErrEngineClosed
	}
	wasEnabled := w.enabled.Swap(false)
	if w.cur == nil {
		w.draining = false
		w.mu.Unlock()
		return bt.UpdateResult{}, nil
	}
	if w.cur.ActiveSessionCount() == 0 {
		cur, ch := w.beginCloseCurrentLocked()
		w.mu.Unlock()
		if err := w.closeDetached(ctx, cur, ch); err != nil {
			return bt.UpdateResult{}, err
		}
		return bt.UpdateResult{}, nil
	}
	w.draining = true
	cur := w.cur
	w.mu.Unlock()

	if !wasEnabled {
		return bt.UpdateResult{}, nil
	}
	res := bt.UpdateResult{DeferredUntilIdle: []string{keyBTEnabled}}
	var stopErrs []error
	if err := cur.StopTrackerSubscriber(); err != nil && !errors.Is(err, bt.ErrEngineClosed) {
		stopErrs = append(stopErrs, err)
	}
	if err := cur.StopAntiLeechRuleSubscriber(); err != nil && !errors.Is(err, bt.ErrEngineClosed) {
		stopErrs = append(stopErrs, err)
	}
	if err := errors.Join(stopErrs...); err != nil {
		return res, err
	}
	return res, nil
}

func (w *toggleableBTEngine) commitEnable(upd bt.RuntimeConfigUpdate) (bt.UpdateResult, error) {
	for {
		w.mu.Lock()
		w.waitClosingLocked()
		if w.closed {
			w.mu.Unlock()
			return bt.UpdateResult{}, bt.ErrEngineClosed
		}
		if w.cur != nil {
			res, err := w.cur.UpdateConfig(upd)
			if err != nil {
				w.mu.Unlock()
				return bt.UpdateResult{}, err
			}
			w.draining = false
			w.enabled.Store(true)
			w.mu.Unlock()
			return res, nil
		}
		fullCfg := mergeBTConfig(w.base, upd)
		ctor := w.newEngine
		w.mu.Unlock()

		nextEng, err := ctor(fullCfg)
		if err != nil {
			return bt.UpdateResult{}, fmt.Errorf("init bt engine: %w", err)
		}
		if nextEng == nil {
			return bt.UpdateResult{}, bt.ErrInvalidEngine
		}

		res, done, err := w.publishConstructedEngine(nextEng)
		if done || err != nil {
			return res, err
		}
	}
}

func (w *toggleableBTEngine) publishConstructedEngine(nextEng managedBTEngine) (bt.UpdateResult, bool, error) {
	w.mu.Lock()
	w.waitClosingLocked()
	if w.closed {
		ch := w.beginCloseBarrierLocked()
		w.mu.Unlock()
		w.closeUnpublished(nextEng, ch)
		return bt.UpdateResult{}, false, bt.ErrEngineClosed
	}
	if w.cur != nil {
		ch := w.beginCloseBarrierLocked()
		w.mu.Unlock()
		w.closeUnpublished(nextEng, ch)
		return bt.UpdateResult{}, false, nil
	}
	if err := replayBTGlobalLimits(nextEng, w.globalDLLimiter, w.globalULBps); err != nil {
		ch := w.beginCloseBarrierLocked()
		w.mu.Unlock()
		w.closeUnpublished(nextEng, ch)
		return bt.UpdateResult{}, false, err
	}
	w.cur = nextEng
	w.draining = false
	w.enabled.Store(true)
	w.mu.Unlock()
	return bt.UpdateResult{}, true, nil
}

// RetireIfIdle runs cur.RetireIfIdle outside w.mu to avoid holding w.mu across Client.Close/OnClientActivated; bt.Engine.CloseContext waits on retiringDone.
func (w *toggleableBTEngine) RetireIfIdle(ctx context.Context) bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	if !w.valid || w.closed {
		w.mu.Unlock()
		return false
	}
	w.waitClosingLocked()
	if w.closed || w.cur == nil {
		w.mu.Unlock()
		return false
	}
	if w.draining && !w.enabled.Load() {
		if w.cur.ActiveSessionCount() != 0 {
			w.mu.Unlock()
			return false
		}
		cur, ch := w.beginCloseCurrentLocked()
		w.mu.Unlock()
		w.closeDetachedLogged(ctx, cur, ch)
		return true
	}
	if !w.draining && w.enabled.Load() {
		cur := w.cur
		w.mu.Unlock()
		return cur.RetireIfIdle()
	}
	w.mu.Unlock()
	return false
}

func (w *toggleableBTEngine) Close() error {
	if w == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), w.effectiveCloseTimeout())
	defer cancel()
	return w.CloseContext(ctx)
}

func (w *toggleableBTEngine) CloseContext(ctx context.Context) error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	if !w.valid {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	w.enabled.Store(false)
	w.draining = false
	w.waitClosingLocked()
	cur, ch := w.beginCloseCurrentLocked()
	w.mu.Unlock()

	if cur == nil {
		return nil
	}
	return w.closeDetached(ctx, cur, ch)
}

func (w *toggleableBTEngine) waitClosingLocked() {
	for w.closingDone != nil {
		ch := w.closingDone
		w.mu.Unlock()
		<-ch
		w.mu.Lock()
	}
}

func (w *toggleableBTEngine) beginCloseCurrentLocked() (managedBTEngine, chan struct{}) {
	cur := w.cur
	w.cur = nil
	w.draining = false
	if cur == nil {
		return nil, nil
	}
	return cur, w.beginCloseBarrierLocked()
}

func (w *toggleableBTEngine) beginCloseBarrierLocked() chan struct{} {
	ch := make(chan struct{})
	w.closingDone = ch
	return ch
}

func (w *toggleableBTEngine) closeDetached(ctx context.Context, eng managedBTEngine, ch chan struct{}) error {
	if eng == nil {
		return nil
	}
	defer func() {
		w.mu.Lock()
		if w.closingDone == ch {
			w.closingDone = nil
		}
		if ch != nil {
			close(ch)
		}
		w.mu.Unlock()
	}()
	closeCtx, cancel := w.detachedCloseContext(ctx)
	defer cancel()
	return eng.CloseContext(closeCtx)
}

func (w *toggleableBTEngine) closeDetachedLogged(ctx context.Context, eng managedBTEngine, ch chan struct{}) {
	if err := w.closeDetached(ctx, eng, ch); err != nil && w.base.Logger != nil {
		w.base.Logger.Warn("close detached bt engine failed", slog.String("error", redact.Error(err)))
	}
}

func (w *toggleableBTEngine) closeUnpublished(eng managedBTEngine, ch chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), w.effectiveCloseTimeout())
	defer cancel()
	w.closeDetachedLogged(ctx, eng, ch)
}

func (w *toggleableBTEngine) effectiveCloseTimeout() time.Duration {
	if w != nil && w.closeTimeout > 0 {
		return w.closeTimeout
	}
	return btWrapperCloseTimeout
}

func (w *toggleableBTEngine) detachedCloseContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := w.effectiveCloseTimeout()
	if ctx == nil {
		return context.WithTimeout(context.Background(), timeout)
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

func replayBTGlobalLimits(eng managedBTEngine, dlLim ports.RateLimiter, ulBps int64) error {
	if err := eng.SetGlobalDownloadLimiter(dlLim); err != nil {
		return err
	}
	return eng.SetGlobalUploadLimit(ulBps)
}

func btRuntimeUpdateFromConfig(cfg *config.Config) (bt.RuntimeConfigUpdate, error) {
	alCfg, err := btAntiLeechConfigFromApp(cfg.BT.AntiLeech)
	if err != nil {
		return bt.RuntimeConfigUpdate{}, err
	}
	return bt.RuntimeConfigUpdate{
		Client: bt.ClientRuntimeConfig{
			ListenPort:              cfg.BT.ListenPort,
			EnableDHT:               cfg.BT.EnableDHT,
			EnablePEX:               cfg.BT.EnablePEX,
			EnableLPD:               cfg.BT.EnableLPD,
			NoDefaultPortForwarding: !cfg.BT.EnablePortForwarding,
			PeerIDPrefix:            cfg.BT.PeerIDPrefix,
			UserAgent:               cfg.BT.UserAgent,
			DisableIPv6:             isIPv6Disabled(cfg),
			DisableAggressiveUpload: cfg.BT.AntiLeech.Enabled && cfg.BT.AntiLeech.StrictTitForTat,
		},
		TrackerSubscribeURLs:   slices.Clone(cfg.BT.TrackerSubscribeURLs),
		TrackerRefreshInterval: cfg.BT.TrackerRefreshInterval.Std(),
		AntiLeech:              alCfg,
	}, nil
}

func mergeBTConfig(base bt.Config, upd bt.RuntimeConfigUpdate) bt.Config {
	out := base
	out.ListenPort = upd.Client.ListenPort
	out.EnableDHT = upd.Client.EnableDHT
	out.EnablePEX = upd.Client.EnablePEX
	out.EnableLPD = upd.Client.EnableLPD
	out.NoDefaultPortForwarding = upd.Client.NoDefaultPortForwarding
	out.PeerIDPrefix = upd.Client.PeerIDPrefix
	out.UserAgent = upd.Client.UserAgent
	out.DisableIPv6 = upd.Client.DisableIPv6
	out.TrackerSubscribeURLs = slices.Clone(upd.TrackerSubscribeURLs)
	out.TrackerRefreshInterval = upd.TrackerRefreshInterval
	out.AntiLeech = cloneBTAntiLeech(upd.AntiLeech)
	out.DeferSubscriberStart = upd.DeferSubscriberStart
	return out
}

func cloneBTAntiLeech(src bt.AntiLeechConfig) bt.AntiLeechConfig {
	out := src
	out.AllowedCIDRs = slices.Clone(src.AllowedCIDRs)
	out.BlockedCIDRs = slices.Clone(src.BlockedCIDRs)
	out.AllowedPeerIDs = slices.Clone(src.AllowedPeerIDs)
	out.BlockedPeerIDs = slices.Clone(src.BlockedPeerIDs)
	out.AllowedClientNames = slices.Clone(src.AllowedClientNames)
	out.BlockedClientNames = slices.Clone(src.BlockedClientNames)
	out.RuleSubscribeURLs = slices.Clone(src.RuleSubscribeURLs)
	return out
}
