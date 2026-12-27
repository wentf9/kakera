package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/sys"
)

const testBTMagnetURI = "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"

type stubBTRateLimiter struct {
	id string
}

func (s *stubBTRateLimiter) WaitN(context.Context, int64) error { return nil }

type nopBTSessionCallbacks struct{}

func (nopBTSessionCallbacks) OnMetadataResolved(context.Context, ports.ResolvedMetadata) error {
	return nil
}
func (nopBTSessionCallbacks) OnProgress(task.TaskProgress)   {}
func (nopBTSessionCallbacks) OnStateHint(task.TaskStateKind) {}
func (nopBTSessionCallbacks) OnCompleted()                   {}
func (nopBTSessionCallbacks) OnError(int, error)             {}

type errRecordingBTSessionCallbacks struct {
	nopBTSessionCallbacks
	errCh chan error
}

func (c errRecordingBTSessionCallbacks) OnError(_ int, err error) {
	select {
	case c.errCh <- err:
	default:
	}
}

type stubBTProtocolSession struct {
	onStop func()
}

func (s *stubBTProtocolSession) Pause(context.Context) error {
	if s.onStop != nil {
		s.onStop()
	}
	return nil
}

func (s *stubBTProtocolSession) Cancel(context.Context) error {
	if s.onStop != nil {
		s.onStop()
	}
	return nil
}

func (*stubBTProtocolSession) UpdateOptions(ports.SessionUpdate) error { return nil }
func (*stubBTProtocolSession) Snapshot() task.TaskProgress             { return task.TaskProgress{} }
func (*stubBTProtocolSession) Peers() []ports.PeerInfo                 { return nil }

type fakeManagedBTEngine struct {
	mu                 sync.Mutex
	closed             bool
	activeSessions     int
	effectiveCfg       bt.ClientRuntimeConfig
	pendingFields      []string
	dlLim              ports.RateLimiter
	ulBps              int64
	updateCalls        []bt.RuntimeConfigUpdate
	updateResult       bt.UpdateResult
	updateErr          error
	retireResult       bool
	retireCalls        int
	stopSubErr         error
	stopSubCalls       int
	stopRuleSubErr     error
	stopRuleSubCalls   int
	startDeferredErr   error
	startDeferredCalls int
	closeErr           error
	closeCalls         int
	setDLErr           error
	setULErr           error

	onStart                  func(context.Context, *task.Task, option.EffectiveTaskOptions, ports.SessionCallbacks) (ports.ProtocolSession, error)
	onSetDL                  func(ports.RateLimiter) error
	onSetUL                  func(int64) error
	onStartDeferred          func() error
	onStopSub                func() error
	onStopRuleSub            func() error
	onWaitTrackerSync        func(context.Context) error
	onRefreshTrackers        func(context.Context) ([]string, error)
	onPreemptRefreshTrackers func(context.Context) ([]string, error)
	onActiveSessionTrackers  func(string) []string
	onRetire                 func() bool
	onClose                  func(context.Context) error
	onUpdate                 func(bt.RuntimeConfigUpdate) (bt.UpdateResult, error)
	onManualBan              func(context.Context, bt.ManualBanRequest) (bt.AntiLeechBanEntry, error)
	onUnban                  func(context.Context, string) (bool, error)
	onRefreshRules           func(context.Context) (bt.AntiLeechRuleRefreshResult, error)
	onPreemptRefreshRules    func(context.Context) (bt.AntiLeechRuleRefreshResult, error)
	antiLeechBans            bt.AntiLeechBanSnapshot
	antiLeechMetrics         bt.AntiLeechMetrics
	manualBanEntry           bt.AntiLeechBanEntry
	manualBanErr             error
	unbanRemoved             bool
	unbanErr                 error
	clearBansCount           int
	refreshRulesRes          bt.AntiLeechRuleRefreshResult
	refreshRulesErr          error
	waitTrackerSyncErr       error
	refreshTrackersRes       []string
	refreshTrackersErr       error
	activeSessionTrackers    map[string][]string
}

func newFakeManagedBTEngine(cfg bt.Config) *fakeManagedBTEngine {
	return &fakeManagedBTEngine{
		effectiveCfg: bt.ClientRuntimeConfig{
			ListenPort:   cfg.ListenPort,
			EnableDHT:    cfg.EnableDHT,
			EnablePEX:    cfg.EnablePEX,
			EnableLPD:    cfg.EnableLPD,
			PeerIDPrefix: cfg.PeerIDPrefix,
			UserAgent:    cfg.UserAgent,
			DisableIPv6:  cfg.DisableIPv6,
		},
	}
}

func (*fakeManagedBTEngine) Protocol() task.Protocol { return task.ProtocolBitTorrent }

func (*fakeManagedBTEngine) CanHandle(uri string) bool {
	return strings.HasPrefix(strings.ToLower(uri), "magnet:") && len(uri) > len("magnet:")
}

func (f *fakeManagedBTEngine) Start(
	ctx context.Context,
	t *task.Task,
	opts option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	f.mu.Lock()
	hook := f.onStart
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, t, opts, cb)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, bt.ErrEngineClosed
	}
	f.activeSessions++
	var once sync.Once
	return &stubBTProtocolSession{
		onStop: func() {
			once.Do(func() {
				f.mu.Lock()
				if f.activeSessions > 0 {
					f.activeSessions--
				}
				f.mu.Unlock()
			})
		},
	}, nil
}

func (f *fakeManagedBTEngine) SetGlobalDownloadLimiter(lim ports.RateLimiter) error {
	f.mu.Lock()
	hook := f.onSetDL
	f.mu.Unlock()
	if hook != nil {
		if err := hook(lim); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return bt.ErrEngineClosed
	}
	if f.setDLErr != nil {
		return f.setDLErr
	}
	f.dlLim = lim
	return nil
}

func (f *fakeManagedBTEngine) SetGlobalUploadLimit(bps int64) error {
	f.mu.Lock()
	hook := f.onSetUL
	f.mu.Unlock()
	if hook != nil {
		if err := hook(bps); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return bt.ErrEngineClosed
	}
	if bps < 0 {
		return ports.ErrInvalidArgument
	}
	if f.setULErr != nil {
		return f.setULErr
	}
	f.ulBps = bps
	return nil
}

func (f *fakeManagedBTEngine) UpdateConfig(upd bt.RuntimeConfigUpdate) (bt.UpdateResult, error) {
	f.mu.Lock()
	hook := f.onUpdate
	f.mu.Unlock()
	if hook != nil {
		return hook(upd)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return bt.UpdateResult{}, bt.ErrEngineClosed
	}
	f.updateCalls = append(f.updateCalls, upd)
	if f.updateErr != nil {
		return bt.UpdateResult{}, f.updateErr
	}
	f.effectiveCfg = upd.Client
	return f.updateResult, nil
}

func (f *fakeManagedBTEngine) StartDeferredSubscribers() error {
	f.mu.Lock()
	f.startDeferredCalls++
	hook := f.onStartDeferred
	f.mu.Unlock()
	if hook != nil {
		return hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return bt.ErrEngineClosed
	}
	return f.startDeferredErr
}

func (f *fakeManagedBTEngine) StopTrackerSubscriber() error {
	f.mu.Lock()
	f.stopSubCalls++
	hook := f.onStopSub
	err := f.stopSubErr
	f.mu.Unlock()
	if hook != nil {
		return hook()
	}
	return err
}

func (f *fakeManagedBTEngine) StopAntiLeechRuleSubscriber() error {
	f.mu.Lock()
	f.stopRuleSubCalls++
	hook := f.onStopRuleSub
	err := f.stopRuleSubErr
	f.mu.Unlock()
	if hook != nil {
		return hook()
	}
	return err
}

func (f *fakeManagedBTEngine) RetireIfIdle() bool {
	f.mu.Lock()
	f.retireCalls++
	hook := f.onRetire
	res := f.retireResult
	f.mu.Unlock()
	if hook != nil {
		return hook()
	}
	return res
}

func (f *fakeManagedBTEngine) ActiveSessionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0
	}
	return f.activeSessions
}

func (f *fakeManagedBTEngine) EffectiveClientConfig() bt.ClientRuntimeConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return bt.ClientRuntimeConfig{}
	}
	return f.effectiveCfg
}

func (f *fakeManagedBTEngine) PendingFields() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	return slices.Clone(f.pendingFields)
}

func (f *fakeManagedBTEngine) AntiLeechBans() bt.AntiLeechBanSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return bt.AntiLeechBanSnapshot{}
	}
	snap := f.antiLeechBans
	snap.Bans = slices.Clone(snap.Bans)
	snap.RuleSubscriptions = slices.Clone(snap.RuleSubscriptions)
	return snap
}

func (f *fakeManagedBTEngine) ManualBanPeer(req bt.ManualBanRequest) (bt.AntiLeechBanEntry, error) {
	return f.ManualBanPeerContext(context.Background(), req)
}

func (f *fakeManagedBTEngine) ManualBanPeerContext(ctx context.Context, req bt.ManualBanRequest) (bt.AntiLeechBanEntry, error) {
	f.mu.Lock()
	hook := f.onManualBan
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return bt.AntiLeechBanEntry{}, bt.ErrEngineClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return bt.AntiLeechBanEntry{}, ctx.Err()
	}
	if f.manualBanErr != nil {
		return bt.AntiLeechBanEntry{}, f.manualBanErr
	}
	if f.manualBanEntry.Prefix != "" {
		return f.manualBanEntry, nil
	}
	return bt.AntiLeechBanEntry{
		Prefix: req.Prefix,
		Source: bt.BanSourceManual,
		Reason: bt.BanReasonManual,
		Rule:   req.Reason,
	}, nil
}

func (f *fakeManagedBTEngine) UnbanPeer(raw string) (bool, error) {
	return f.UnbanPeerContext(context.Background(), raw)
}

func (f *fakeManagedBTEngine) UnbanPeerContext(ctx context.Context, raw string) (bool, error) {
	f.mu.Lock()
	hook := f.onUnban
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, raw)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return false, bt.ErrEngineClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	if f.unbanErr != nil {
		return false, f.unbanErr
	}
	return f.unbanRemoved, nil
}

func (f *fakeManagedBTEngine) ClearAntiLeechBans() int {
	return f.ClearAntiLeechBansContext(context.Background())
}

func (f *fakeManagedBTEngine) ClearAntiLeechBansContext(_ context.Context) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0
	}
	n := f.clearBansCount
	f.clearBansCount = 0
	return n
}

func (f *fakeManagedBTEngine) RefreshAntiLeechRules(ctx context.Context) (bt.AntiLeechRuleRefreshResult, error) {
	return f.runRefreshAntiLeechRules(ctx, false)
}

func (f *fakeManagedBTEngine) PreemptRefreshAntiLeechRules(ctx context.Context) (bt.AntiLeechRuleRefreshResult, error) {
	return f.runRefreshAntiLeechRules(ctx, true)
}

func (f *fakeManagedBTEngine) runRefreshAntiLeechRules(ctx context.Context, preempt bool) (bt.AntiLeechRuleRefreshResult, error) {
	f.mu.Lock()
	hook := f.onRefreshRules
	if preempt {
		hook = f.onPreemptRefreshRules
	}
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return bt.AntiLeechRuleRefreshResult{}, bt.ErrEngineClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return bt.AntiLeechRuleRefreshResult{}, ctx.Err()
	}
	if f.refreshRulesErr != nil {
		return bt.AntiLeechRuleRefreshResult{}, f.refreshRulesErr
	}
	res := f.refreshRulesRes
	res.RuleSubscriptions = slices.Clone(res.RuleSubscriptions)
	return res, nil
}

func (f *fakeManagedBTEngine) AntiLeechMetrics() bt.AntiLeechMetrics {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return bt.AntiLeechMetrics{}
	}
	return f.antiLeechMetrics
}

func (f *fakeManagedBTEngine) WaitTrackerSync(ctx context.Context) error {
	f.mu.Lock()
	hook := f.onWaitTrackerSync
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return bt.ErrEngineClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return f.waitTrackerSyncErr
}

func (f *fakeManagedBTEngine) RefreshTrackers(ctx context.Context) ([]string, error) {
	return f.runRefreshTrackers(ctx, false)
}

func (f *fakeManagedBTEngine) PreemptRefreshTrackers(ctx context.Context) ([]string, error) {
	return f.runRefreshTrackers(ctx, true)
}

func (f *fakeManagedBTEngine) runRefreshTrackers(ctx context.Context, preempt bool) ([]string, error) {
	f.mu.Lock()
	hook := f.onRefreshTrackers
	if preempt {
		hook = f.onPreemptRefreshTrackers
	}
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil, bt.ErrEngineClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if f.refreshTrackersErr != nil {
		return nil, f.refreshTrackersErr
	}
	return slices.Clone(f.refreshTrackersRes), nil
}

func (f *fakeManagedBTEngine) ActiveSessionTrackers(infoHash string) []string {
	f.mu.Lock()
	hook := f.onActiveSessionTrackers
	f.mu.Unlock()
	if hook != nil {
		return hook(infoHash)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	return slices.Clone(f.activeSessionTrackers[infoHash])
}

func (f *fakeManagedBTEngine) CloseContext(ctx context.Context) error {
	f.mu.Lock()
	f.closeCalls++
	f.closed = true
	hook := f.onClose
	err := f.closeErr
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx)
	}
	return err
}

func (f *fakeManagedBTEngine) getCloseCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closeCalls
}

func (f *fakeManagedBTEngine) getStopSubCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopSubCalls
}

func (f *fakeManagedBTEngine) getStartDeferredCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.startDeferredCalls
}

func (f *fakeManagedBTEngine) getStopRuleSubCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopRuleSubCalls
}

func (f *fakeManagedBTEngine) getRetireCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.retireCalls
}

func (f *fakeManagedBTEngine) getLimits() (ports.RateLimiter, int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dlLim, f.ulBps
}

func (f *fakeManagedBTEngine) setActiveSessions(n int) {
	f.mu.Lock()
	f.activeSessions = n
	f.mu.Unlock()
}

func newTestBTBaseConfig(onActivated, onIdle func(), httpClient *http.Client) bt.Config {
	return bt.Config{
		FS:                      osfs.NewScopedFS(),
		Clock:                   sys.NewRealClock(),
		PartSuffix:              ".part",
		ListenHost:              "127.0.0.1",
		NoDefaultPortForwarding: true,
		DisableUTP:              true,
		TrackerHTTPClient:       httpClient,
		OnClientActivated:       onActivated,
		OnIdle:                  onIdle,
	}
}

func newTestBTAppConfig(enabled bool) *config.Config {
	cfg := config.DefaultConfig()
	cfg.BT.Enabled = enabled
	cfg.BT.ListenPort = 0
	cfg.BT.EnableDHT = false
	cfg.BT.EnablePEX = false
	cfg.BT.EnableLPD = false
	cfg.BT.EnablePortForwarding = false
	cfg.BT.PeerIDPrefix = config.DefaultBTPeerIDPrefix
	cfg.BT.UserAgent = ""
	cfg.BT.TrackerSubscribeURLs = nil
	cfg.BT.TrackerRefreshInterval = algebraic.FromStdDuration(time.Hour)
	cfg.Network.IPPreference = sys.IPPreferenceAuto
	return cfg
}

func mustNewTestBTMagnetTask(t *testing.T, id uint64) (*task.Task, option.EffectiveTaskOptions) {
	t.Helper()
	tid := task.TaskID(id)
	gid, err := task.GIDFromTaskID(tid)
	if err != nil {
		t.Fatalf("GIDFromTaskID: %v", err)
	}
	dir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	ih, ok := task.ParseMagnetInfoHash(testBTMagnetURI)
	if !ok {
		t.Fatal("ParseMagnetInfoHash failed")
	}
	eff, err := option.ResolveEffectiveOptions(
		option.TaskOptionLayer{},
		option.TaskOptionLayer{},
		option.GlobalOptionLayer{},
		option.GlobalOptionLayer{},
		option.GlobalOptionLayer{},
	)
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	now := time.Now().UTC()
	return &task.Task{
		ID:              tid,
		GID:             gid,
		Protocol:        task.ProtocolBitTorrent,
		State:           task.StateActive,
		FinalizingPhase: task.FinalizingPhaseNone,
		URIs:            []string{testBTMagnetURI},
		InfoHash:        algebraic.Some(ih),
		TargetDir:       dir,
		CreatedAt:       now,
		UpdatedAt:       now,
	}, eff
}

func TestToggleableBTEngine_FailClosedAndConstructors(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	tk, eff := mustNewTestBTMagnetTask(t, 1)
	cb := nopBTSessionCallbacks{}
	lim := &stubBTRateLimiter{id: "dl"}

	base := newTestBTBaseConfig(nil, nil, nil)
	if _, err := newToggleableBTEngine(base, nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil cfg err = %v, want ErrInvalidConfig", err)
	}
	if _, err := newToggleableBTEngineWithFactory(base, newTestBTAppConfig(false), nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil factory err = %v, want ErrInvalidConfig", err)
	}
	noFS := base
	noFS.FS = nil
	if _, err := newToggleableBTEngine(noFS, newTestBTAppConfig(false)); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil FS err = %v, want ErrInvalidConfig", err)
	}
	noClk := base
	noClk.Clock = nil
	if _, err := newToggleableBTEngine(noClk, newTestBTAppConfig(false)); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil Clock err = %v, want ErrInvalidConfig", err)
	}
	badPortCfg := newTestBTAppConfig(true)
	badPortCfg.BT.ListenPort = 70000
	var badFactoryCalls atomic.Int32
	if _, err := newToggleableBTEngineWithFactory(base, badPortCfg, func(bt.Config) (managedBTEngine, error) {
		badFactoryCalls.Add(1)
		return nil, nil
	}); !errors.Is(err, config.ErrInvalidConfig) || !errors.Is(err, bt.ErrInvalidConfig) {
		t.Fatalf("bad port err = %v, want config+bt ErrInvalidConfig", err)
	}
	if badFactoryCalls.Load() != 0 {
		t.Fatalf("factory called %d times on invalid config, want 0", badFactoryCalls.Load())
	}
	boom := errors.New("boom")
	if _, err := newToggleableBTEngineWithFactory(base, newTestBTAppConfig(true), func(bt.Config) (managedBTEngine, error) {
		return nil, boom
	}); !errors.Is(err, boom) {
		t.Fatalf("factory error = %v, want boom", err)
	}
	if _, err := newToggleableBTEngineWithFactory(base, newTestBTAppConfig(true), func(bt.Config) (managedBTEngine, error) {
		return nil, nil
	}); !errors.Is(err, bt.ErrInvalidEngine) {
		t.Fatalf("nil engine factory result = %v, want ErrInvalidEngine", err)
	}

	var nilW *toggleableBTEngine
	var zeroW toggleableBTEngine
	for _, tc := range []struct {
		name string
		w    *toggleableBTEngine
	}{
		{name: "nil", w: nilW},
		{name: "zero", w: &zeroW},
	} {
		assertBTWrapperFailClosed(t, ctx, tc.name, tc.w, tk, eff, cb, lim, bt.ErrInvalidEngine)
		if err := tc.w.Close(); err != nil {
			t.Fatalf("%s Close = %v, want nil", tc.name, err)
		}
		var nilCtx context.Context
		if err := tc.w.CloseContext(nilCtx); err != nil {
			t.Fatalf("%s CloseContext(nil) = %v, want nil", tc.name, err)
		}
		if _, err := tc.w.Start(ctx, tk, eff, cb); !errors.Is(err, bt.ErrInvalidEngine) {
			t.Fatalf("%s Start after Close = %v, want ErrInvalidEngine", tc.name, err)
		}
	}

	w, err := newToggleableBTEngine(base, newTestBTAppConfig(true))
	if err != nil {
		t.Fatalf("newToggleableBTEngine: %v", err)
	}
	stagedBeforeClose, err := w.Prepare(newTestBTAppConfig(true))
	if err != nil {
		_ = w.Close()
		t.Fatalf("Prepare before close: %v", err)
	}
	if _, err := w.Prepare(nil); !errors.Is(err, config.ErrInvalidConfig) {
		_ = w.Close()
		t.Fatalf("Prepare(nil) = %v, want ErrInvalidConfig", err)
	}
	if _, err := w.Commit(ctx, nil); err != nil {
		_ = w.Close()
		t.Fatalf("Commit(nil) = %v, want nil", err)
	}
	if err := w.CloseContext(ctx); err != nil {
		t.Fatalf("CloseContext: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
	assertBTWrapperFailClosed(t, ctx, "closed", w, tk, eff, cb, lim, bt.ErrEngineClosed)
	if _, err := w.Commit(ctx, stagedBeforeClose); !errors.Is(err, bt.ErrEngineClosed) {
		t.Fatalf("Commit(stagedBeforeClose) = %v, want ErrEngineClosed", err)
	}

	var nilStaged *stagedBTReload
	nilStaged.abort()
}

func assertBTWrapperFailClosed(
	t *testing.T,
	ctx context.Context,
	name string,
	w *toggleableBTEngine,
	tk *task.Task,
	eff option.EffectiveTaskOptions,
	cb ports.SessionCallbacks,
	lim ports.RateLimiter,
	wantErr error,
) {
	t.Helper()
	if w.IsValid() {
		t.Fatalf("%s IsValid = true, want false", name)
	}
	if w.IsEnabled() {
		t.Fatalf("%s IsEnabled = true, want false", name)
	}
	if got := w.Protocol(); got != task.ProtocolBitTorrent {
		t.Fatalf("%s Protocol = %v, want BitTorrent", name, got)
	}
	if w.CanHandle(testBTMagnetURI) {
		t.Fatalf("%s CanHandle = true, want false", name)
	}
	if _, err := w.Start(ctx, tk, eff, cb); !errors.Is(err, wantErr) {
		t.Fatalf("%s Start = %v, want %v", name, err, wantErr)
	}
	if err := w.SetGlobalDownloadLimiter(lim); !errors.Is(err, wantErr) {
		t.Fatalf("%s SetGlobalDownloadLimiter = %v, want %v", name, err, wantErr)
	}
	if err := w.SetGlobalUploadLimit(1024); !errors.Is(err, wantErr) {
		t.Fatalf("%s SetGlobalUploadLimit = %v, want %v", name, err, wantErr)
	}
	if _, err := w.Prepare(newTestBTAppConfig(true)); !errors.Is(err, wantErr) {
		t.Fatalf("%s Prepare = %v, want %v", name, err, wantErr)
	}
	if _, err := w.Commit(ctx, &stagedBTReload{enabled: true}); !errors.Is(err, wantErr) {
		t.Fatalf("%s Commit = %v, want %v", name, err, wantErr)
	}
	if _, err := w.Apply(ctx, newTestBTAppConfig(false)); !errors.Is(err, wantErr) {
		t.Fatalf("%s Apply = %v, want %v", name, err, wantErr)
	}
	if w.RetireIfIdle(ctx) {
		t.Fatalf("%s RetireIfIdle = true, want false", name)
	}
	if cfg, ok := w.EffectiveClientConfig(); ok || cfg != (bt.ClientRuntimeConfig{}) {
		t.Fatalf("%s EffectiveClientConfig = (%+v, %v), want (zero, false)", name, cfg, ok)
	}
	if pf := w.PendingFields(); pf != nil {
		t.Fatalf("%s PendingFields = %v, want nil", name, pf)
	}
}

type replayBTTracker struct {
	mu       sync.Mutex
	order    []string
	created  []*fakeManagedBTEngine
	nextFail bool
	wrapper  *toggleableBTEngine
}

func newReplayBTTracker(t *testing.T) *replayBTTracker {
	t.Helper()
	tr := &replayBTTracker{}
	w, err := newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(false), tr.create)
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}
	tr.wrapper = w
	return tr
}

func (tr *replayBTTracker) create(cfg bt.Config) (managedBTEngine, error) {
	eng := newFakeManagedBTEngine(cfg)
	eng.onSetDL = func(ports.RateLimiter) error {
		tr.mu.Lock()
		defer tr.mu.Unlock()
		if tr.wrapper.IsEnabled() {
			return errors.New("wrapper already enabled during SetGlobalDownloadLimiter replay")
		}
		tr.order = append(tr.order, "setDL")
		return nil
	}
	eng.onSetUL = func(int64) error {
		tr.mu.Lock()
		defer tr.mu.Unlock()
		if tr.wrapper.IsEnabled() {
			return errors.New("wrapper already enabled during SetGlobalUploadLimit replay")
		}
		tr.order = append(tr.order, "setUL")
		if tr.nextFail {
			tr.nextFail = false
			return errors.New("ul replay failed")
		}
		return nil
	}
	tr.mu.Lock()
	tr.created = append(tr.created, eng)
	tr.mu.Unlock()
	return eng, nil
}

func (tr *replayBTTracker) setNextFail(fail bool) {
	tr.mu.Lock()
	tr.nextFail = fail
	tr.mu.Unlock()
}

func (tr *replayBTTracker) takeOrder() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	out := slices.Clone(tr.order)
	tr.order = nil
	return out
}

func mustApplyBT(t *testing.T, ctx context.Context, w *toggleableBTEngine, cfg *config.Config, desc string) bt.UpdateResult {
	t.Helper()
	res, err := w.Apply(ctx, cfg)
	if err != nil {
		t.Fatalf("Apply(%s): %v", desc, err)
	}
	return res
}

func TestToggleableBTEngine_LimitCachingAndReplayBeforePublish(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	tr := newReplayBTTracker(t)
	w := tr.wrapper
	defer func() { _ = w.CloseContext(ctx) }()

	if err := w.SetGlobalUploadLimit(-1); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("SetGlobalUploadLimit(-1) = %v, want ErrInvalidArgument", err)
	}
	if err := w.SetGlobalUploadLimit(0); err != nil {
		t.Fatalf("SetGlobalUploadLimit(0) = %v, want nil", err)
	}
	lim1 := &stubBTRateLimiter{id: "lim1"}
	if err := w.SetGlobalDownloadLimiter(lim1); err != nil {
		t.Fatalf("SetGlobalDownloadLimiter(lim1) = %v, want nil", err)
	}
	if err := w.SetGlobalUploadLimit(128 << 10); err != nil {
		t.Fatalf("SetGlobalUploadLimit(128KiB) = %v, want nil", err)
	}
	if err := w.SetGlobalUploadLimit(-42); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("SetGlobalUploadLimit(-42) = %v, want ErrInvalidArgument", err)
	}

	tr.setNextFail(true)
	if _, err := w.Apply(ctx, newTestBTAppConfig(true)); err == nil {
		t.Fatal("expected Apply to fail on replay error")
	}
	if w.IsEnabled() || tr.created[0].getCloseCalls() != 1 {
		t.Fatalf("after replay failure: enabled=%v closeCalls=%d", w.IsEnabled(), tr.created[0].getCloseCalls())
	}

	_ = tr.takeOrder()
	mustApplyBT(t, ctx, w, newTestBTAppConfig(true), "enable")
	if got := tr.takeOrder(); !slices.Equal(got, []string{"setDL", "setUL"}) {
		t.Fatalf("replay order = %v, want [setDL setUL]", got)
	}
	if gotLim, gotUL := tr.created[1].getLimits(); gotLim != lim1 || gotUL != 128<<10 || !w.IsEnabled() {
		t.Fatalf("replayed limits = (%v, %d) enabled=%v", gotLim, gotUL, w.IsEnabled())
	}
}

func TestToggleableBTEngine_DrainingLimitsAndFallbackCleanup(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	tr := newReplayBTTracker(t)
	w := tr.wrapper
	defer func() { _ = w.CloseContext(ctx) }()

	mustApplyBT(t, ctx, w, newTestBTAppConfig(true), "enable")
	first := tr.created[0]
	first.mu.Lock()
	first.onSetDL = nil
	first.onSetUL = nil
	first.pendingFields = []string{"bt.user_agent", "bt.listen_port", "bt.user_agent"}
	first.mu.Unlock()

	if pf := w.PendingFields(); !slices.Equal(pf, []string{"bt.listen_port", "bt.user_agent"}) {
		t.Fatalf("PendingFields = %v, want sorted/deduped", pf)
	}

	limErr := errors.New("limit rejected")
	first.mu.Lock()
	first.setDLErr = limErr
	first.setULErr = limErr
	first.mu.Unlock()
	if err := w.SetGlobalDownloadLimiter(&stubBTRateLimiter{id: "bad"}); !errors.Is(err, limErr) {
		t.Fatalf("SetGlobalDownloadLimiter err = %v, want %v", err, limErr)
	}
	if err := w.SetGlobalUploadLimit(999); !errors.Is(err, limErr) {
		t.Fatalf("SetGlobalUploadLimit err = %v, want %v", err, limErr)
	}
	first.mu.Lock()
	first.setDLErr = nil
	first.setULErr = nil
	first.activeSessions = 1
	first.mu.Unlock()

	res := mustApplyBT(t, ctx, w, newTestBTAppConfig(false), "disable active")
	if !slices.Equal(res.DeferredUntilIdle, []string{keyBTEnabled}) {
		t.Fatalf("DeferredUntilIdle = %v, want [bt.enabled]", res.DeferredUntilIdle)
	}
	lim2 := &stubBTRateLimiter{id: "lim2"}
	if err := w.SetGlobalDownloadLimiter(lim2); err != nil {
		t.Fatalf("SetGlobalDownloadLimiter(draining): %v", err)
	}
	if err := w.SetGlobalUploadLimit(256 << 10); err != nil {
		t.Fatalf("SetGlobalUploadLimit(draining): %v", err)
	}
	if gotLim, gotUL := first.getLimits(); gotLim != lim2 || gotUL != 256<<10 {
		t.Fatalf("draining forwarded limits = (%v, %d), want (%v, %d)", gotLim, gotUL, lim2, 256<<10)
	}

	first.setActiveSessions(0)
	mustApplyBT(t, ctx, w, newTestBTAppConfig(false), "false -> false cleanup")
	if first.getCloseCalls() != 1 {
		t.Fatalf("first closeCalls = %d, want 1", first.getCloseCalls())
	}
	mustApplyBT(t, ctx, w, newTestBTAppConfig(true), "re-enable")
	if gotLim, gotUL := tr.created[1].getLimits(); gotLim != lim2 || gotUL != 256<<10 {
		t.Fatalf("re-enabled replayed limits = (%v, %d), want (%v, %d)", gotLim, gotUL, lim2, 256<<10)
	}
}

func newTestTrackerServer(t *testing.T) (*httptest.Server, *http.Client, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("http://127.0.0.1:9/announce\n"))
	}))
	tr := &http.Transport{DisableKeepAlives: true}
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		srv.Close()
	})
	return srv, &http.Client{Transport: tr, Timeout: 2 * time.Second}, &hits
}

func newRealTestBTWrapper(t *testing.T, enabled bool, httpClient *http.Client) (*toggleableBTEngine, chan struct{}, chan struct{}) {
	t.Helper()
	activatedCh := make(chan struct{}, 8)
	idleCh := make(chan struct{}, 8)
	signalNonBlock := func(ch chan struct{}) func() {
		return func() {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}
	base := newTestBTBaseConfig(signalNonBlock(activatedCh), signalNonBlock(idleCh), httpClient)
	w, err := newToggleableBTEngine(base, newTestBTAppConfig(enabled))
	if err != nil {
		t.Fatalf("newToggleableBTEngine(%v): %v", enabled, err)
	}
	t.Cleanup(func() { _ = w.CloseContext(context.Background()) })
	return w, activatedCh, idleCh
}

func TestToggleableBTEngine_RealPreflightAndIdleUpdates(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()
	srv, httpClient, trackerHits := newTestTrackerServer(t)
	w, _, _ := newRealTestBTWrapper(t, false, httpClient)
	tk, eff := mustNewTestBTMagnetTask(t, 10)
	cb := nopBTSessionCallbacks{}

	if !w.IsValid() || w.IsEnabled() || w.Protocol() != task.ProtocolBitTorrent || w.CanHandle(testBTMagnetURI) {
		t.Fatalf("unexpected initial state: valid=%v enabled=%v", w.IsValid(), w.IsEnabled())
	}
	if _, err := w.Start(ctx, tk, eff, cb); !errors.Is(err, engine.ErrUnsupportedProtocol) {
		t.Fatalf("Start while disabled = %v, want core engine.ErrUnsupportedProtocol", err)
	}
	if _, ok := w.EffectiveClientConfig(); ok {
		t.Fatal("EffectiveClientConfig ok = true while disabled")
	}

	badCfg := newTestBTAppConfig(true)
	badCfg.BT.TrackerSubscribeURLs = []string{"  http://127.0.0.1/list  "}
	if _, err := w.Prepare(badCfg); !errors.Is(err, config.ErrInvalidConfig) || !errors.Is(err, bt.ErrInvalidConfig) {
		t.Fatalf("Prepare(untrimmed URL) = %v, want config+bt ErrInvalidConfig", err)
	}

	enableCfg := newTestBTAppConfig(true)
	enableCfg.BT.TrackerSubscribeURLs = []string{srv.URL}
	staged, err := w.Prepare(enableCfg)
	if err != nil {
		t.Fatalf("Prepare(enableCfg): %v", err)
	}
	enableCfg.BT.TrackerSubscribeURLs[0] = "not-a-url"
	time.Sleep(25 * time.Millisecond)
	if trackerHits.Load() != 0 || w.IsEnabled() {
		t.Fatalf("Prepare triggered side effects: trackerHits=%d enabled=%v", trackerHits.Load(), w.IsEnabled())
	}
	staged.abort()
	if _, err := w.Commit(ctx, staged); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Commit(aborted) = %v, want ErrInvalidConfig", err)
	}

	enableCfg.BT.TrackerSubscribeURLs = []string{srv.URL}
	staged, err = w.Prepare(enableCfg)
	if err != nil {
		t.Fatalf("Prepare(enableCfg 2): %v", err)
	}
	if _, err := w.Commit(ctx, staged); err != nil {
		t.Fatalf("Commit(enableCfg): %v", err)
	}
	if _, err := w.Commit(ctx, staged); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("double Commit = %v, want ErrInvalidConfig", err)
	}
	waitUntil(t, 2*time.Second, "tracker subscriber initial fetch", func() bool {
		return trackerHits.Load() >= 1
	})
	effCfg, ok := w.EffectiveClientConfig()
	if !ok || !w.CanHandle(testBTMagnetURI) || w.CanHandle("https://example.com") || effCfg.UserAgent != bt.DefaultUserAgent || effCfg.DisableIPv6 {
		t.Fatalf("post-enable state cfg=(%+v, %v)", effCfg, ok)
	}

	badPort := newTestBTAppConfig(true)
	badPort.BT.ListenPort = -5
	if _, err := w.Prepare(badPort); !errors.Is(err, config.ErrInvalidConfig) || !errors.Is(err, bt.ErrInvalidConfig) {
		t.Fatalf("Prepare(cur!=nil bad port) = %v, want config+bt ErrInvalidConfig", err)
	}
	updCfg := newTestBTAppConfig(true)
	updCfg.BT.TrackerSubscribeURLs = []string{srv.URL}
	updCfg.BT.EnablePEX = true
	updCfg.Network.IPPreference = sys.IPPreferenceIPv4Only
	res := mustApplyBT(t, ctx, w, updCfg, "true -> true idle")
	if !slices.Equal(res.Applied, []string{"bt.enable_pex", "network.ip_preference"}) || len(res.DeferredUntilIdle) != 0 {
		t.Fatalf("true -> true idle res = %+v", res)
	}

	res = mustApplyBT(t, ctx, w, newTestBTAppConfig(false), "true -> false idle")
	if len(res.DeferredUntilIdle) != 0 || w.IsEnabled() {
		t.Fatalf("idle disable res=%+v enabled=%v", res, w.IsEnabled())
	}
	if _, ok := w.EffectiveClientConfig(); ok {
		t.Fatal("EffectiveClientConfig must return false after idle disable")
	}
}

func TestToggleableBTEngine_RealActiveDrainAndRetire(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })
	ctx := context.Background()
	srv, httpClient, trackerHits := newTestTrackerServer(t)
	w, activatedCh, idleCh := newRealTestBTWrapper(t, false, httpClient)
	tk, eff := mustNewTestBTMagnetTask(t, 10)
	cb := nopBTSessionCallbacks{}

	startCfg := newTestBTAppConfig(true)
	startCfg.BT.TrackerSubscribeURLs = []string{srv.URL}
	startCfg.BT.EnablePEX = true
	startCfg.Network.IPPreference = sys.IPPreferenceIPv4Only
	mustApplyBT(t, ctx, w, startCfg, "enable")
	waitUntil(t, 2*time.Second, "tracker subscriber fetch", func() bool { return trackerHits.Load() >= 1 })

	sess, err := w.Start(ctx, tk, eff, cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = sess.Cancel(context.Background()) })

	activeUpd := newTestBTAppConfig(true)
	activeUpd.BT.TrackerSubscribeURLs = []string{srv.URL}
	activeUpd.BT.EnablePEX = true
	activeUpd.BT.ListenPort = 16881
	activeUpd.Network.IPPreference = sys.IPPreferenceAuto
	res := mustApplyBT(t, ctx, w, activeUpd, "true -> true active")
	if !slices.Equal(res.DeferredUntilIdle, []string{"bt.listen_port", "network.ip_preference"}) ||
		!slices.Equal(w.PendingFields(), []string{"bt.listen_port", "network.ip_preference"}) {
		t.Fatalf("active update deferred=%v pending=%v", res.DeferredUntilIdle, w.PendingFields())
	}

	res = mustApplyBT(t, ctx, w, newTestBTAppConfig(false), "true -> false active")
	if !slices.Equal(res.DeferredUntilIdle, []string{keyBTEnabled}) ||
		!slices.Equal(w.PendingFields(), []string{keyBTEnabled}) ||
		w.IsEnabled() || w.CanHandle(testBTMagnetURI) || w.RetireIfIdle(ctx) {
		t.Fatalf("unexpected draining state: res=%+v pending=%v enabled=%v", res, w.PendingFields(), w.IsEnabled())
	}
	if _, err := w.Start(ctx, tk, eff, cb); !errors.Is(err, engine.ErrUnsupportedProtocol) {
		t.Fatalf("Start while draining = %v, want ErrUnsupportedProtocol", err)
	}
	if res2 := mustApplyBT(t, ctx, w, newTestBTAppConfig(false), "false -> false active"); len(res2.DeferredUntilIdle) != 0 {
		t.Fatalf("false -> false while active deferred = %v, want empty", res2.DeferredUntilIdle)
	}

	hitsBefore := trackerHits.Load()
	reenableCfg := newTestBTAppConfig(true)
	reenableCfg.BT.TrackerSubscribeURLs = []string{srv.URL}
	reenableCfg.BT.EnablePEX = true
	reenableCfg.BT.ListenPort = 16882
	reenableCfg.Network.IPPreference = sys.IPPreferenceIPv4Only
	res = mustApplyBT(t, ctx, w, reenableCfg, "false -> true draining")
	if !slices.Equal(res.Applied, []string{"network.ip_preference"}) ||
		!slices.Equal(res.DeferredUntilIdle, []string{"bt.listen_port"}) || !w.IsEnabled() {
		t.Fatalf("false -> true draining res=%+v enabled=%v", res, w.IsEnabled())
	}
	waitUntil(t, 2*time.Second, "tracker subscriber restart", func() bool { return trackerHits.Load() > hitsBefore })

	if err := sess.Cancel(ctx); err != nil {
		t.Fatalf("sess.Cancel: %v", err)
	}
	waitSignal(t, idleCh, 3*time.Second, "OnIdle after cancel")
	if !w.RetireIfIdle(ctx) {
		t.Fatal("RetireIfIdle = false, want true")
	}
	waitSignal(t, activatedCh, 3*time.Second, "OnClientActivated after RetireIfIdle")
	if effCfg, ok := w.EffectiveClientConfig(); !ok || effCfg.ListenPort != 16882 || w.PendingFields() != nil {
		t.Fatalf("post-RetireIfIdle cfg=(%+v, %v) pending=%v", effCfg, ok, w.PendingFields())
	}

	tk2, eff2 := mustNewTestBTMagnetTask(t, 11)
	sess2, err := w.Start(ctx, tk2, eff2, cb)
	if err != nil {
		t.Fatalf("Start(2): %v", err)
	}
	mustApplyBT(t, ctx, w, newTestBTAppConfig(false), "disable active 2")
	if err := sess2.Cancel(ctx); err != nil {
		t.Fatalf("sess2.Cancel: %v", err)
	}
	waitSignal(t, idleCh, 3*time.Second, "OnIdle(2)")
	if !w.RetireIfIdle(ctx) || w.RetireIfIdle(ctx) {
		t.Fatal("expected RetireIfIdle to return true once then false")
	}
}

func mustGoBTTest(t *testing.T, n *conc.Nursery, fn func(context.Context) error) {
	t.Helper()
	if err := n.Go(fn); err != nil {
		_ = n.Close()
		t.Fatalf("Nursery.Go: %v", err)
	}
}

func mustNewBTTestNursery(t *testing.T, ctx context.Context) *conc.Nursery {
	t.Helper()
	n, err := conc.NewNursery(ctx)
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	return n
}

func TestToggleableBTEngine_StartVsDisableTOCTOU(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	tk, eff := mustNewTestBTMagnetTask(t, 20)
	cb := nopBTSessionCallbacks{}

	startEntered := make(chan struct{})
	releaseStart := make(chan struct{})
	var stopSubUnlocked atomic.Bool
	var w *toggleableBTEngine
	var fake *fakeManagedBTEngine

	var err error
	w, err = newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(true), func(cfg bt.Config) (managedBTEngine, error) {
		fake = newFakeManagedBTEngine(cfg)
		fake.onStart = func(context.Context, *task.Task, option.EffectiveTaskOptions, ports.SessionCallbacks) (ports.ProtocolSession, error) {
			close(startEntered)
			<-releaseStart
			fake.setActiveSessions(1)
			return &stubBTProtocolSession{}, nil
		}
		fake.onStopSub = func() error {
			if w.mu.TryLock() {
				stopSubUnlocked.Store(true)
				w.mu.Unlock()
			}
			return bt.ErrEngineClosed
		}
		return fake, nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}
	defer func() { _ = w.CloseContext(ctx) }()

	startErrCh := make(chan error, 1)
	applyResCh := make(chan bt.UpdateResult, 1)
	applyErrCh := make(chan error, 1)
	n := mustNewBTTestNursery(t, ctx)

	mustGoBTTest(t, n, func(gCtx context.Context) error {
		_, sErr := w.Start(gCtx, tk, eff, cb)
		startErrCh <- sErr
		return nil
	})
	waitSignal(t, startEntered, 2*time.Second, "Start entered")

	mustGoBTTest(t, n, func(gCtx context.Context) error {
		res, aErr := w.Apply(gCtx, newTestBTAppConfig(false))
		applyErrCh <- aErr
		applyResCh <- res
		return nil
	})

	select {
	case <-applyResCh:
		close(releaseStart)
		t.Fatal("Apply(disable) returned before Start completed")
	case <-time.After(30 * time.Millisecond):
	}
	if fake.getCloseCalls() != 0 {
		close(releaseStart)
		t.Fatal("fake closed while Start was in flight")
	}

	close(releaseStart)
	if err := n.Close(); err != nil {
		t.Fatalf("n.Close: %v", err)
	}
	if sErr, aErr := <-startErrCh, <-applyErrCh; sErr != nil || aErr != nil {
		t.Fatalf("startErr=%v applyErr=%v, want nil/nil", sErr, aErr)
	}
	if res := <-applyResCh; !slices.Equal(res.DeferredUntilIdle, []string{keyBTEnabled}) || fake.getCloseCalls() != 0 {
		t.Fatalf("res=%+v closeCalls=%d, want draining without close", res, fake.getCloseCalls())
	}
	if fake.getStopSubCalls() != 1 || fake.getStopRuleSubCalls() != 1 || !stopSubUnlocked.Load() {
		t.Fatalf("stopSubCalls=%d stopRuleSubCalls=%d unlocked=%v, want 1, 1 and true", fake.getStopSubCalls(), fake.getStopRuleSubCalls(), stopSubUnlocked.Load())
	}
}

func TestToggleableBTEngine_StopTrackerSubscriberErrorReturned(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	subErr := errors.New("stop sub failed")
	ruleSubErr := errors.New("stop rule sub failed")
	var fake *fakeManagedBTEngine
	w, err := newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(true), func(cfg bt.Config) (managedBTEngine, error) {
		fake = newFakeManagedBTEngine(cfg)
		fake.activeSessions = 1
		fake.stopSubErr = subErr
		fake.stopRuleSubErr = ruleSubErr
		return fake, nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}
	defer func() { _ = w.CloseContext(ctx) }()

	res, err := w.Apply(ctx, newTestBTAppConfig(false))
	if !errors.Is(err, subErr) || !errors.Is(err, ruleSubErr) || !slices.Equal(res.DeferredUntilIdle, []string{keyBTEnabled}) {
		t.Fatalf("Apply = (%+v, %v), want deferred [bt.enabled] + joined (%v, %v)", res, err, subErr, ruleSubErr)
	}
	if fake.getStopSubCalls() != 1 || fake.getStopRuleSubCalls() != 1 {
		t.Fatalf("stop calls = (%d, %d), want (1, 1)", fake.getStopSubCalls(), fake.getStopRuleSubCalls())
	}
}

func TestToggleableBTEngine_ClosingDoneBlocksCloseContext(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	closeEntered := make(chan struct{})
	releaseClose := make(chan struct{})
	var closeFinished, closeHadDeadline, closeUnlocked atomic.Bool
	var w *toggleableBTEngine
	var fake *fakeManagedBTEngine

	var err error
	w, err = newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(true), func(cfg bt.Config) (managedBTEngine, error) {
		fake = newFakeManagedBTEngine(cfg)
		fake.onClose = func(cCtx context.Context) error {
			_, hasDeadline := cCtx.Deadline()
			closeHadDeadline.Store(hasDeadline)
			if w.mu.TryLock() {
				closeUnlocked.Store(true)
				w.mu.Unlock()
			}
			close(closeEntered)
			<-releaseClose
			closeFinished.Store(true)
			return nil
		}
		return fake, nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}

	n := mustNewBTTestNursery(t, ctx)
	closeDone := make(chan error, 1)
	mustGoBTTest(t, n, func(gCtx context.Context) error {
		_, _ = w.Apply(gCtx, newTestBTAppConfig(false))
		return nil
	})
	waitSignal(t, closeEntered, 2*time.Second, "detached close entered")

	mustGoBTTest(t, n, func(gCtx context.Context) error {
		cErr := w.CloseContext(gCtx)
		if !closeFinished.Load() {
			closeDone <- errors.New("CloseContext returned before detached close finished")
			return nil
		}
		closeDone <- cErr
		return nil
	})

	select {
	case cErr := <-closeDone:
		close(releaseClose)
		t.Fatalf("CloseContext returned early: %v", cErr)
	case <-time.After(30 * time.Millisecond):
	}

	close(releaseClose)
	if err := n.Close(); err != nil {
		t.Fatalf("n.Close: %v", err)
	}
	if cErr := <-closeDone; cErr != nil || !closeHadDeadline.Load() || !closeUnlocked.Load() || fake.getCloseCalls() != 1 {
		t.Fatalf("err=%v deadline=%v unlocked=%v closeCalls=%d", cErr, closeHadDeadline.Load(), closeUnlocked.Load(), fake.getCloseCalls())
	}
}

func TestToggleableBTEngine_ClosingDoneBlocksReenable(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	closeEntered := make(chan struct{})
	releaseClose := make(chan struct{})
	var firstClosed, secondBeforeClose atomic.Bool
	var ctorCount atomic.Int32

	w, err := newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(true), func(cfg bt.Config) (managedBTEngine, error) {
		idx := ctorCount.Add(1)
		fake := newFakeManagedBTEngine(cfg)
		if idx == 1 {
			fake.onClose = func(context.Context) error {
				close(closeEntered)
				<-releaseClose
				firstClosed.Store(true)
				return nil
			}
		} else if !firstClosed.Load() {
			secondBeforeClose.Store(true)
		}
		return fake, nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}
	defer func() { _ = w.CloseContext(ctx) }()

	n := mustNewBTTestNursery(t, ctx)
	mustGoBTTest(t, n, func(gCtx context.Context) error {
		_, _ = w.Apply(gCtx, newTestBTAppConfig(false))
		return nil
	})
	waitSignal(t, closeEntered, 2*time.Second, "first close entered")

	enableErrCh := make(chan error, 1)
	mustGoBTTest(t, n, func(gCtx context.Context) error {
		_, aErr := w.Apply(gCtx, newTestBTAppConfig(true))
		enableErrCh <- aErr
		return nil
	})

	time.Sleep(30 * time.Millisecond)
	if ctorCount.Load() != 1 {
		close(releaseClose)
		t.Fatalf("ctorCount = %d while first engine still closing, want 1", ctorCount.Load())
	}

	close(releaseClose)
	if err := n.Close(); err != nil {
		t.Fatalf("n.Close: %v", err)
	}
	if aErr := <-enableErrCh; aErr != nil || secondBeforeClose.Load() || ctorCount.Load() != 2 || !w.IsEnabled() {
		t.Fatalf("err=%v secondBeforeClose=%v ctorCount=%d enabled=%v", aErr, secondBeforeClose.Load(), ctorCount.Load(), w.IsEnabled())
	}
}

func TestToggleableBTEngine_CloseWhileConstructingClosesNewEngine(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	ctorEntered := make(chan struct{})
	releaseCtor := make(chan struct{})
	var created *fakeManagedBTEngine
	var closeUnlocked, closeHadDeadline atomic.Bool
	var w *toggleableBTEngine

	var err error
	w, err = newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(false), func(cfg bt.Config) (managedBTEngine, error) {
		close(ctorEntered)
		<-releaseCtor
		created = newFakeManagedBTEngine(cfg)
		created.onClose = func(cCtx context.Context) error {
			_, hasDeadline := cCtx.Deadline()
			closeHadDeadline.Store(hasDeadline)
			if w.mu.TryLock() {
				closeUnlocked.Store(true)
				w.mu.Unlock()
			}
			return nil
		}
		return created, nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}

	n := mustNewBTTestNursery(t, ctx)
	applyErrCh := make(chan error, 1)
	mustGoBTTest(t, n, func(gCtx context.Context) error {
		_, aErr := w.Apply(gCtx, newTestBTAppConfig(true))
		applyErrCh <- aErr
		return nil
	})
	waitSignal(t, ctorEntered, 2*time.Second, "ctor entered")

	if err := w.CloseContext(ctx); err != nil {
		close(releaseCtor)
		t.Fatalf("CloseContext: %v", err)
	}
	close(releaseCtor)
	if err := n.Close(); err != nil {
		t.Fatalf("n.Close: %v", err)
	}
	if aErr := <-applyErrCh; !errors.Is(aErr, bt.ErrEngineClosed) {
		t.Fatalf("Apply err = %v, want ErrEngineClosed", aErr)
	}
	if created == nil || created.getCloseCalls() != 1 || !closeUnlocked.Load() || !closeHadDeadline.Load() {
		t.Fatalf("constructed engine cleanup failed: created=%v unlocked=%v deadline=%v",
			created != nil, closeUnlocked.Load(), closeHadDeadline.Load())
	}
}

func TestToggleableBTEngine_RetireIfIdleRunsOutsideLock(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	var retireUnlocked atomic.Bool
	var w *toggleableBTEngine
	var fake *fakeManagedBTEngine

	var err error
	w, err = newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(true), func(cfg bt.Config) (managedBTEngine, error) {
		fake = newFakeManagedBTEngine(cfg)
		fake.onRetire = func() bool {
			if w.mu.TryLock() {
				retireUnlocked.Store(true)
				w.mu.Unlock()
			}
			return true
		}
		return fake, nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}
	defer func() { _ = w.CloseContext(ctx) }()

	if !w.RetireIfIdle(ctx) || fake.getRetireCalls() != 1 || !retireUnlocked.Load() {
		t.Fatalf("retireCalls=%d unlocked=%v, want 1 and true", fake.getRetireCalls(), retireUnlocked.Load())
	}
}

func TestToggleableBTEngine_RaceStress(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	tk, eff := mustNewTestBTMagnetTask(t, 30)
	cb := nopBTSessionCallbacks{}
	lim := &stubBTRateLimiter{id: "stress"}

	w, err := newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(false), func(cfg bt.Config) (managedBTEngine, error) {
		return newFakeManagedBTEngine(cfg), nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}

	stop := make(chan struct{})
	n := mustNewBTTestNursery(t, ctx)

	for range 3 {
		mustGoBTTest(t, n, func(gCtx context.Context) error {
			for {
				select {
				case <-stop:
					return nil
				default:
				}
				if sess, sErr := w.Start(gCtx, tk, eff, cb); sErr == nil && sess != nil {
					_ = sess.Cancel(gCtx)
				}
				_ = w.IsEnabled()
				_ = w.CanHandle(testBTMagnetURI)
				_, _ = w.EffectiveClientConfig()
				_ = w.PendingFields()
			}
		})
	}
	mustGoBTTest(t, n, func(gCtx context.Context) error {
		for i := range 80 {
			cfg := newTestBTAppConfig(i%2 == 0)
			cfg.BT.ListenPort = 17000 + i
			_, _ = w.Apply(gCtx, cfg)
			_ = w.SetGlobalUploadLimit(int64(i * 1024))
			_ = w.SetGlobalDownloadLimiter(lim)
		}
		return nil
	})
	mustGoBTTest(t, n, func(gCtx context.Context) error {
		for {
			select {
			case <-stop:
				return nil
			default:
			}
			_ = w.RetireIfIdle(gCtx)
		}
	})

	time.Sleep(40 * time.Millisecond)
	closeErr := w.CloseContext(ctx)
	close(stop)
	nErr := n.Close()
	if closeErr != nil || nErr != nil || w.IsValid() || w.IsEnabled() {
		t.Fatalf("closeErr=%v nErr=%v valid=%v enabled=%v", closeErr, nErr, w.IsValid(), w.IsEnabled())
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, timeout time.Duration, desc string) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("timed out waiting for %s after %s", desc, timeout)
	}
}

func TestToggleableBTEngine_AntiLeechLifecycleAndActiveDeferral(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	wDisabled, err := newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(false), func(cfg bt.Config) (managedBTEngine, error) {
		return newFakeManagedBTEngine(cfg), nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory(disabled): %v", err)
	}
	defer func() { _ = wDisabled.CloseContext(ctx) }()
	for _, tc := range []struct {
		name   string
		mutate func(*config.BitTorrentAntiLeechConfig)
	}{
		{"empty_mode", func(c *config.BitTorrentAntiLeechConfig) { c.Mode = "" }},
		{"bad_mode", func(c *config.BitTorrentAntiLeechConfig) { c.Mode = "warn" }},
		{"bad_cidr", func(c *config.BitTorrentAntiLeechConfig) { c.BlockedCIDRs = []string{"fe80::1%eth0"} }},
		{"bad_ttl", func(c *config.BitTorrentAntiLeechConfig) { c.BanTTL = algebraic.FromStdDuration(721 * time.Hour) }},
		{"bad_rule_refresh", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleRefreshInterval = algebraic.FromStdDuration(59 * time.Second)
		}},
		{"bad_rule_url", func(c *config.BitTorrentAntiLeechConfig) {
			c.RuleSubscribeURLs = []string{"ftp://rules.example/bad.txt"}
		}},
	} {
		bad := newTestBTAppConfig(false)
		tc.mutate(&bad.BT.AntiLeech)
		if _, err := wDisabled.Prepare(bad); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("disabled Prepare(%s) err = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	var capturedCfg bt.Config
	wFactory, err := newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(false), func(cfg bt.Config) (managedBTEngine, error) {
		capturedCfg = cfg
		return newFakeManagedBTEngine(cfg), nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory(capture): %v", err)
	}
	defer func() { _ = wFactory.CloseContext(ctx) }()
	disCfg := newTestBTAppConfig(false)
	disCfg.BT.AntiLeech.Enabled = true
	disCfg.BT.AntiLeech.StrictTitForTat = true
	disCfg.BT.AntiLeech.Mode = "log_only"
	disCfg.BT.AntiLeech.PersistBans = false
	disCfg.BT.AntiLeech.RuleSubscribeURLs = []string{"https://rules.example/list.txt"}
	disCfg.BT.AntiLeech.RuleRefreshInterval = algebraic.FromStdDuration(2 * time.Hour)
	if res, err := wFactory.Apply(ctx, disCfg); err != nil || len(res.DeferredUntilIdle) != 0 {
		t.Fatalf("disabled Apply(anti_leech) = (%+v, %v)", res, err)
	}
	enCfg := *disCfg
	enCfg.BT.Enabled = true
	if _, err := wFactory.Apply(ctx, &enCfg); err != nil {
		t.Fatalf("Apply(enable): %v", err)
	}
	if !capturedCfg.AntiLeech.Enabled || capturedCfg.AntiLeech.Mode != bt.AntiLeechModeLogOnly ||
		!capturedCfg.AntiLeech.StrictTitForTat || capturedCfg.AntiLeech.PersistBans ||
		capturedCfg.AntiLeech.RuleRefreshInterval != 2*time.Hour ||
		!slices.Equal(capturedCfg.AntiLeech.RuleSubscribeURLs, []string{"https://rules.example/list.txt"}) {
		t.Fatalf("enabled factory did not receive latest AntiLeech: %+v", capturedCfg.AntiLeech)
	}
	clonedBT := cloneBTAntiLeech(capturedCfg.AntiLeech)
	clonedBT.RuleSubscribeURLs[0] = "https://mutated.example/other.txt"
	if capturedCfg.AntiLeech.RuleSubscribeURLs[0] != "https://rules.example/list.txt" {
		t.Fatalf("cloneBTAntiLeech failed to isolate RuleSubscribeURLs: %v", capturedCfg.AntiLeech.RuleSubscribeURLs)
	}
	realDisCfg := *disCfg
	realDisCfg.BT.AntiLeech.RuleSubscribeURLs = nil
	realEnCfg := enCfg
	realEnCfg.BT.AntiLeech.RuleSubscribeURLs = nil
	realW, err := newToggleableBTEngine(newTestBTBaseConfig(nil, nil, nil), &realDisCfg)
	if err != nil {
		t.Fatalf("newToggleableBTEngine(disabled): %v", err)
	}
	defer func() { _ = realW.CloseContext(ctx) }()
	if _, err := realW.Apply(ctx, &realEnCfg); err != nil {
		t.Fatalf("realW.Apply(enable): %v", err)
	}
	if eff, ok := realW.EffectiveClientConfig(); !ok || !eff.DisableAggressiveUpload {
		t.Fatalf("expected DisableAggressiveUpload=true on lazy engine creation, got (%+v, %v)", eff, ok)
	}

	assertRealBTEngineAntiLeechActiveReload(t)
}

func assertNoBTSessionErrOrIdle(t *testing.T, errCh <-chan error, idleCh <-chan struct{}) {
	t.Helper()
	select {
	case err := <-errCh:
		t.Fatalf("unexpected bt session OnError: %v", err)
	default:
	}
	if idleCh == nil {
		return
	}
	select {
	case <-idleCh:
		t.Fatal("bt engine unexpectedly went idle while session should still be active")
	default:
	}
}

func assertRealBTEngineAntiLeechActiveReload(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	idleCh := make(chan struct{}, 2)
	base := newTestBTBaseConfig(nil, func() {
		select {
		case idleCh <- struct{}{}:
		default:
		}
	}, nil)
	initCfg := newTestBTAppConfig(true)
	initCfg.BT.EnableDHT = false
	initCfg.BT.EnablePEX = false
	initCfg.BT.EnableLPD = false
	initCfg.Network.IPPreference = sys.IPPreferenceIPv4Only
	w, err := newToggleableBTEngine(base, initCfg)
	if err != nil {
		t.Fatalf("newToggleableBTEngine: %v", err)
	}
	defer func() { _ = w.CloseContext(ctx) }()
	tk, eff := mustNewTestBTMagnetTask(t, 99)
	cb := errRecordingBTSessionCallbacks{errCh: make(chan error, 1)}
	sess, err := w.Start(ctx, tk, eff, cb)
	if err != nil {
		t.Fatalf("w.Start: %v", err)
	}
	defer func() { _ = sess.Cancel(ctx) }()

	next := newTestBTAppConfig(true)
	next.BT.EnableDHT = false
	next.BT.EnablePEX = false
	next.BT.EnableLPD = false
	next.Network.IPPreference = sys.IPPreferenceIPv4Only
	next.BT.AntiLeech.Mode = "log_only"
	next.BT.AntiLeech.BanTTL = algebraic.FromStdDuration(2 * time.Hour)
	next.BT.AntiLeech.PersistBans = false
	next.BT.AntiLeech.UseBuiltinRules = false
	next.BT.AntiLeech.IgnorePrivateIPs = false
	next.BT.AntiLeech.StrictTitForTat = false
	next.BT.AntiLeech.StallUploadPauseEnabled = false
	next.BT.AntiLeech.StallUploadTimeout = algebraic.FromStdDuration(3 * time.Minute)
	next.BT.AntiLeech.StallUploadMinBytes, _ = option.NewByteSize(32 << 20)
	next.BT.AntiLeech.ProgressCheatEnabled = false
	next.BT.AntiLeech.MinTorrentSize, _ = option.NewByteSize(16 << 20)
	next.BT.AntiLeech.MinUploadBytes, _ = option.NewByteSize(16 << 20)
	next.BT.AntiLeech.MaxUnreportedBytes, _ = option.NewByteSize(16 << 20)
	next.BT.AntiLeech.MaxProgressDiff = 0.25
	next.BT.AntiLeech.MaxRewindDiff = 0.20
	next.BT.AntiLeech.MaxUploadRatio = 2.5
	next.BT.AntiLeech.AllowedCIDRs = []string{"198.51.100.1/32"}
	next.BT.AntiLeech.BlockedCIDRs = []string{"203.0.113.0/24"}
	next.BT.AntiLeech.AllowedPeerIDs = []string{"-UT"}
	next.BT.AntiLeech.BlockedPeerIDs = []string{"-XL"}
	next.BT.AntiLeech.AllowedClientNames = []string{"aria2"}
	next.BT.AntiLeech.BlockedClientNames = []string{"BadClient"}
	next.BT.AntiLeech.RuleSubscribeURLs = []string{"http://127.0.0.1:1/rules.txt"}
	next.BT.AntiLeech.RuleRefreshInterval = algebraic.FromStdDuration(2 * time.Hour)
	res, err := w.Apply(ctx, next)
	if err != nil {
		t.Fatalf("Apply(24 immediate keys): %v", err)
	}
	if len(res.Applied) != 24 || len(res.DeferredUntilIdle) != 0 {
		t.Fatalf("24 immediate keys = (%+v), want 24 applied and 0 deferred", res)
	}

	next.BT.AntiLeech.RuleSubscribeURLs = nil
	next.BT.AntiLeech.Enabled = true
	next.BT.AntiLeech.StrictTitForTat = true
	res, err = w.Apply(ctx, next)
	if err != nil {
		t.Fatalf("Apply(active enable): %v", err)
	}
	if !slices.Contains(res.Applied, "bt.anti_leech.enabled") ||
		!slices.Equal(res.DeferredUntilIdle, []string{"bt.anti_leech.strict_tit_for_tat"}) ||
		slices.Contains(res.Applied, "bt.anti_leech.strict_tit_for_tat") {
		t.Fatalf("active enable result = %+v, want disjoint enabled/strict_tit_for_tat", res)
	}
	if pf := w.PendingFields(); !slices.Equal(pf, []string{"bt.anti_leech.strict_tit_for_tat"}) {
		t.Fatalf("PendingFields = %v, want [bt.anti_leech.strict_tit_for_tat]", pf)
	}
	assertNoBTSessionErrOrIdle(t, cb.errCh, idleCh)

	if err := sess.Cancel(ctx); err != nil {
		t.Fatalf("sess.Cancel: %v", err)
	}
	waitSignal(t, idleCh, 3*time.Second, "OnIdle after cancel")
	assertNoBTSessionErrOrIdle(t, cb.errCh, nil)
}

func assertTrackerAndDeferredMethodsError(t *testing.T, label string, w *toggleableBTEngine, wantErr error) {
	t.Helper()
	ctx := context.Background()
	if err := w.StartDeferredSubscribers(); !errors.Is(err, wantErr) {
		t.Fatalf("%s StartDeferredSubscribers = %v, want %v", label, err, wantErr)
	}
	if err := w.WaitTrackerSync(ctx); !errors.Is(err, wantErr) {
		t.Fatalf("%s WaitTrackerSync = %v, want %v", label, err, wantErr)
	}
	if tr, err := w.RefreshTrackers(ctx); tr != nil || !errors.Is(err, wantErr) {
		t.Fatalf("%s RefreshTrackers = (%v, %v), want (nil, %v)", label, tr, err, wantErr)
	}
	if tr, err := w.PreemptRefreshTrackers(ctx); tr != nil || !errors.Is(err, wantErr) {
		t.Fatalf("%s PreemptRefreshTrackers = (%v, %v), want (nil, %v)", label, tr, err, wantErr)
	}
	if res, err := w.PreemptRefreshAntiLeechRules(ctx); res.SubscribedCIDRCount != 0 || len(res.RuleSubscriptions) != 0 || !errors.Is(err, wantErr) {
		t.Fatalf("%s PreemptRefreshAntiLeechRules = (%+v, %v), want (zero, %v)", label, res, err, wantErr)
	}
	if tr := w.ActiveSessionTrackers("deadbeef"); tr != nil {
		t.Fatalf("%s ActiveSessionTrackers = %v, want nil", label, tr)
	}
}

func assertTrackerAndDeferredMethodsNoop(t *testing.T, label string, w *toggleableBTEngine) {
	t.Helper()
	ctx := context.Background()
	if err := w.StartDeferredSubscribers(); err != nil {
		t.Fatalf("%s StartDeferredSubscribers = %v, want nil", label, err)
	}
	if err := w.WaitTrackerSync(ctx); err != nil {
		t.Fatalf("%s WaitTrackerSync = %v, want nil", label, err)
	}
	if tr, err := w.RefreshTrackers(ctx); tr != nil || err != nil {
		t.Fatalf("%s RefreshTrackers = (%v, %v), want (nil, nil)", label, tr, err)
	}
	if tr, err := w.PreemptRefreshTrackers(ctx); tr != nil || err != nil {
		t.Fatalf("%s PreemptRefreshTrackers = (%v, %v), want (nil, nil)", label, tr, err)
	}
	if res, err := w.PreemptRefreshAntiLeechRules(ctx); res.SubscribedCIDRCount != 0 || len(res.RuleSubscriptions) != 0 || !errors.Is(err, bt.ErrIllegalState) {
		t.Fatalf("%s PreemptRefreshAntiLeechRules = (%+v, %v), want (zero, ErrIllegalState)", label, res, err)
	}
	if tr := w.ActiveSessionTrackers("deadbeef"); tr != nil {
		t.Fatalf("%s ActiveSessionTrackers = %v, want nil", label, tr)
	}
}

func TestToggleableBTEngine_TrackerAndDeferredSubscriberMethods(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()

	var nilW *toggleableBTEngine
	var zeroW toggleableBTEngine
	assertTrackerAndDeferredMethodsError(t, "nil", nilW, bt.ErrInvalidEngine)
	assertTrackerAndDeferredMethodsError(t, "zero", &zeroW, bt.ErrInvalidEngine)

	var capturedCfg bt.Config
	var fake *fakeManagedBTEngine
	var w *toggleableBTEngine
	var err error
	w, err = newToggleableBTEngineWithFactory(newTestBTBaseConfig(nil, nil, nil), newTestBTAppConfig(false), func(cfg bt.Config) (managedBTEngine, error) {
		capturedCfg = cfg
		fake = newFakeManagedBTEngine(cfg)
		return fake, nil
	})
	if err != nil {
		t.Fatalf("newToggleableBTEngineWithFactory: %v", err)
	}
	defer func() { _ = w.CloseContext(ctx) }()

	assertTrackerAndDeferredMethodsNoop(t, "disabled", w)

	stagedDef, err := w.PrepareWithDefer(newTestBTAppConfig(true), true)
	if err != nil || !stagedDef.deferSubscriberStart || !stagedDef.update.DeferSubscriberStart {
		t.Fatalf("PrepareWithDefer(true) = (%+v, %v), want deferSubscriberStart=true", stagedDef, err)
	}
	if _, err := w.Commit(ctx, stagedDef); err != nil {
		t.Fatalf("Commit(lazy deferred): %v", err)
	}
	if !capturedCfg.DeferSubscriberStart {
		t.Fatal("mergeBTConfig did not forward DeferSubscriberStart=true to factory")
	}

	stagedDefault, err := w.Prepare(newTestBTAppConfig(true))
	if err != nil || stagedDefault.deferSubscriberStart || stagedDefault.update.DeferSubscriberStart {
		t.Fatalf("Prepare(default) = (%+v, %v), want deferSubscriberStart=false", stagedDefault, err)
	}
	if _, err := w.Commit(ctx, stagedDefault); err != nil {
		t.Fatalf("Commit(default): %v", err)
	}
	stagedUpdateDef, err := w.PrepareWithDefer(newTestBTAppConfig(true), true)
	if err != nil {
		t.Fatalf("PrepareWithDefer(update): %v", err)
	}
	if _, err := w.Commit(ctx, stagedUpdateDef); err != nil {
		t.Fatalf("Commit(update deferred): %v", err)
	}
	fake.mu.Lock()
	if len(fake.updateCalls) != 2 || fake.updateCalls[0].DeferSubscriberStart || !fake.updateCalls[1].DeferSubscriberStart {
		t.Fatalf("unexpected UpdateConfig DeferSubscriberStart history: %+v", fake.updateCalls)
	}
	fake.activeSessionTrackers = map[string][]string{"ih1": {"http://tr.example/announce"}}
	fake.refreshTrackersRes = []string{"http://tr.example/announce"}
	fake.mu.Unlock()

	assertEnabledTrackerAndDeferredMethods(t, w, fake)

	var drainingPreemptTrackersCalls, drainingPreemptRulesCalls atomic.Int32
	fake.mu.Lock()
	fake.onPreemptRefreshTrackers = func(context.Context) ([]string, error) {
		drainingPreemptTrackersCalls.Add(1)
		return nil, nil
	}
	fake.onPreemptRefreshRules = func(context.Context) (bt.AntiLeechRuleRefreshResult, error) {
		drainingPreemptRulesCalls.Add(1)
		return bt.AntiLeechRuleRefreshResult{}, nil
	}
	fake.mu.Unlock()
	fake.setActiveSessions(1)
	if _, err := w.Apply(ctx, newTestBTAppConfig(false)); err != nil {
		t.Fatalf("Apply(disable while active): %v", err)
	}
	assertTrackerAndDeferredMethodsNoop(t, "draining", w)
	if fake.getStartDeferredCalls() != 1 || drainingPreemptTrackersCalls.Load() != 0 || drainingPreemptRulesCalls.Load() != 0 {
		t.Fatalf("draining wrapper unexpectedly invoked engine (startDeferred=%d preemptTrackers=%d preemptRules=%d)",
			fake.getStartDeferredCalls(), drainingPreemptTrackersCalls.Load(), drainingPreemptRulesCalls.Load())
	}

	fake.setActiveSessions(0)
	if _, err := w.Apply(ctx, newTestBTAppConfig(true)); err != nil {
		t.Fatalf("Apply(re-enable): %v", err)
	}
	assertConcurrentDisableTranslatesErrIllegalState(t, ctx, w, fake)

	if err := w.CloseContext(ctx); err != nil {
		t.Fatalf("CloseContext: %v", err)
	}
	assertTrackerAndDeferredMethodsError(t, "closed", w, bt.ErrEngineClosed)
}

func assertEnabledTrackerAndDeferredMethods(t *testing.T, w *toggleableBTEngine, fake *fakeManagedBTEngine) {
	t.Helper()
	var startUnlocked, waitUnlocked, refreshUnlocked atomic.Bool
	fake.mu.Lock()
	fake.onStartDeferred = func() error {
		recordWrapperUnlocked(w, &startUnlocked)
		return nil
	}
	fake.onWaitTrackerSync = func(inCtx context.Context) error {
		if inCtx == nil {
			return errors.New("nil ctx passed to engine WaitTrackerSync")
		}
		recordWrapperUnlocked(w, &waitUnlocked)
		return nil
	}
	fake.onRefreshTrackers = func(inCtx context.Context) ([]string, error) {
		if inCtx == nil {
			return nil, errors.New("nil ctx passed to engine RefreshTrackers")
		}
		recordWrapperUnlocked(w, &refreshUnlocked)
		return []string{"http://tr.example/announce"}, nil
	}
	fake.mu.Unlock()

	if err := w.StartDeferredSubscribers(); err != nil || !startUnlocked.Load() || fake.getStartDeferredCalls() != 1 {
		t.Fatalf("StartDeferredSubscribers: err=%v unlocked=%v calls=%d", err, startUnlocked.Load(), fake.getStartDeferredCalls())
	}
	var nilCtx context.Context
	if err := w.WaitTrackerSync(nilCtx); err != nil || !waitUnlocked.Load() {
		t.Fatalf("WaitTrackerSync(nil): err=%v unlocked=%v", err, waitUnlocked.Load())
	}
	if tr, err := w.RefreshTrackers(nilCtx); err != nil || !refreshUnlocked.Load() || !slices.Equal(tr, []string{"http://tr.example/announce"}) {
		t.Fatalf("RefreshTrackers(nil): tr=%v err=%v unlocked=%v", tr, err, refreshUnlocked.Load())
	}
	assertEnabledPreemptRefreshMethods(t, w, fake)
	if tr := w.ActiveSessionTrackers("ih1"); !slices.Equal(tr, []string{"http://tr.example/announce"}) {
		t.Fatalf("ActiveSessionTrackers = %v, want [http://tr.example/announce]", tr)
	}
}

func assertEnabledPreemptRefreshMethods(t *testing.T, w *toggleableBTEngine, fake *fakeManagedBTEngine) {
	t.Helper()
	var preemptTrackersUnlocked, preemptRulesUnlocked atomic.Bool
	fake.mu.Lock()
	fake.onPreemptRefreshTrackers = func(inCtx context.Context) ([]string, error) {
		if inCtx == nil {
			return nil, errors.New("nil ctx passed to engine PreemptRefreshTrackers")
		}
		recordWrapperUnlocked(w, &preemptTrackersUnlocked)
		return []string{"http://tr-preempt.example/announce"}, nil
	}
	fake.onPreemptRefreshRules = func(inCtx context.Context) (bt.AntiLeechRuleRefreshResult, error) {
		if inCtx == nil {
			return bt.AntiLeechRuleRefreshResult{}, errors.New("nil ctx passed to engine PreemptRefreshAntiLeechRules")
		}
		recordWrapperUnlocked(w, &preemptRulesUnlocked)
		return bt.AntiLeechRuleRefreshResult{SubscribedCIDRCount: 3}, nil
	}
	fake.mu.Unlock()

	var nilCtx context.Context
	if tr, err := w.PreemptRefreshTrackers(nilCtx); err != nil || !preemptTrackersUnlocked.Load() || !slices.Equal(tr, []string{"http://tr-preempt.example/announce"}) {
		t.Fatalf("PreemptRefreshTrackers(nil): tr=%v err=%v unlocked=%v", tr, err, preemptTrackersUnlocked.Load())
	}
	if res, err := w.PreemptRefreshAntiLeechRules(nilCtx); err != nil || !preemptRulesUnlocked.Load() || res.SubscribedCIDRCount != 3 {
		t.Fatalf("PreemptRefreshAntiLeechRules(nil): res=%+v err=%v unlocked=%v", res, err, preemptRulesUnlocked.Load())
	}
}

func recordWrapperUnlocked(w *toggleableBTEngine, flag *atomic.Bool) {
	if w.mu.TryLock() {
		flag.Store(true)
		w.mu.Unlock()
	}
}

func assertConcurrentDisableTranslatesErrIllegalState(
	t *testing.T,
	ctx context.Context,
	w *toggleableBTEngine,
	fake *fakeManagedBTEngine,
) {
	t.Helper()
	fake.mu.Lock()
	fake.onStartDeferred = func() error {
		if _, err := w.Apply(ctx, newTestBTAppConfig(false)); err != nil {
			return err
		}
		return bt.ErrEngineClosed
	}
	fake.mu.Unlock()
	if err := w.StartDeferredSubscribers(); !errors.Is(err, bt.ErrIllegalState) {
		t.Fatalf("StartDeferredSubscribers on concurrent disable = %v, want ErrIllegalState", err)
	}

	if _, err := w.Apply(ctx, newTestBTAppConfig(true)); err != nil {
		t.Fatalf("re-enable for WaitTrackerSync: %v", err)
	}
	w.mu.RLock()
	cur2 := w.cur.(*fakeManagedBTEngine)
	w.mu.RUnlock()
	cur2.mu.Lock()
	cur2.onWaitTrackerSync = func(context.Context) error {
		if _, err := w.Apply(ctx, newTestBTAppConfig(false)); err != nil {
			return err
		}
		return bt.ErrEngineClosed
	}
	cur2.mu.Unlock()
	if err := w.WaitTrackerSync(ctx); !errors.Is(err, bt.ErrIllegalState) {
		t.Fatalf("WaitTrackerSync on concurrent disable = %v, want ErrIllegalState", err)
	}

	if _, err := w.Apply(ctx, newTestBTAppConfig(true)); err != nil {
		t.Fatalf("re-enable for RefreshTrackers: %v", err)
	}
	w.mu.RLock()
	cur3 := w.cur.(*fakeManagedBTEngine)
	w.mu.RUnlock()
	cur3.mu.Lock()
	cur3.onRefreshTrackers = func(context.Context) ([]string, error) {
		if _, err := w.Apply(ctx, newTestBTAppConfig(false)); err != nil {
			return nil, err
		}
		return nil, bt.ErrEngineClosed
	}
	cur3.mu.Unlock()
	if _, err := w.RefreshTrackers(ctx); !errors.Is(err, bt.ErrIllegalState) {
		t.Fatalf("RefreshTrackers on concurrent disable = %v, want ErrIllegalState", err)
	}

	if _, err := w.Apply(ctx, newTestBTAppConfig(true)); err != nil {
		t.Fatalf("re-enable for PreemptRefreshTrackers: %v", err)
	}
	w.mu.RLock()
	cur4 := w.cur.(*fakeManagedBTEngine)
	w.mu.RUnlock()
	cur4.mu.Lock()
	cur4.onPreemptRefreshTrackers = func(context.Context) ([]string, error) {
		if _, err := w.Apply(ctx, newTestBTAppConfig(false)); err != nil {
			return nil, err
		}
		return nil, bt.ErrEngineClosed
	}
	cur4.mu.Unlock()
	if _, err := w.PreemptRefreshTrackers(ctx); !errors.Is(err, bt.ErrIllegalState) {
		t.Fatalf("PreemptRefreshTrackers on concurrent disable = %v, want ErrIllegalState", err)
	}

	if _, err := w.Apply(ctx, newTestBTAppConfig(true)); err != nil {
		t.Fatalf("re-enable for PreemptRefreshAntiLeechRules: %v", err)
	}
	w.mu.RLock()
	cur5 := w.cur.(*fakeManagedBTEngine)
	w.mu.RUnlock()
	cur5.mu.Lock()
	cur5.onPreemptRefreshRules = func(context.Context) (bt.AntiLeechRuleRefreshResult, error) {
		if _, err := w.Apply(ctx, newTestBTAppConfig(false)); err != nil {
			return bt.AntiLeechRuleRefreshResult{}, err
		}
		return bt.AntiLeechRuleRefreshResult{}, bt.ErrEngineClosed
	}
	cur5.mu.Unlock()
	if _, err := w.PreemptRefreshAntiLeechRules(ctx); !errors.Is(err, bt.ErrIllegalState) {
		t.Fatalf("PreemptRefreshAntiLeechRules on concurrent disable = %v, want ErrIllegalState", err)
	}
}
