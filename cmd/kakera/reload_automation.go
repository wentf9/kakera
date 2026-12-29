package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/automation"
	"github.com/wentf9/kakera/internal/host/config"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
)

type watchCumulativeTotals struct {
	scansTotal          uint64
	filesEnqueuedTotal  uint64
	filesDuplicateTotal uint64
	filesPartialTotal   uint64
	filesErrorTotal     uint64
	lastScanAt          time.Time
}

func (t *watchCumulativeTotals) add(m automation.WatchMetricsSnapshot, lastScanAt time.Time) {
	t.scansTotal += m.ScansTotal
	t.filesEnqueuedTotal += m.FilesEnqueuedTotal
	t.filesDuplicateTotal += m.FilesDuplicateTotal
	t.filesPartialTotal += m.FilesPartialTotal
	t.filesErrorTotal += m.FilesErrorTotal
	if lastScanAt.After(t.lastScanAt) {
		t.lastScanAt = lastScanAt
	}
}

type rssCumulativeTotals struct {
	pollsOKTotal          uint64
	pollsNotModifiedTotal uint64
	pollsErrorTotal       uint64
	itemsSeededTotal      uint64
	itemsEnqueuedTotal    uint64
	itemsDuplicateTotal   uint64
	itemsEpisodeDupTotal  uint64
	itemsFilteredTotal    uint64
	itemsErrorTotal       uint64
}

func (t *rssCumulativeTotals) add(m automation.RSSMetricsSnapshot) {
	t.pollsOKTotal += m.PollsOKTotal
	t.pollsNotModifiedTotal += m.PollsNotModifiedTotal
	t.pollsErrorTotal += m.PollsErrorTotal
	t.itemsSeededTotal += m.ItemsSeededTotal
	t.itemsEnqueuedTotal += m.ItemsEnqueuedTotal
	t.itemsDuplicateTotal += m.ItemsDuplicateTotal
	t.itemsEpisodeDupTotal += m.ItemsEpisodeDupTotal
	t.itemsFilteredTotal += m.ItemsFilteredTotal
	t.itemsErrorTotal += m.ItemsErrorTotal
}

type stagedWatchCtrl struct {
	consumed      bool
	next          *automation.WatchController
	globalEnabled bool
	watchEnabled  bool
}

func (s *stagedWatchCtrl) abort() {
	if s == nil || s.consumed {
		return
	}
	s.consumed = true
	if s.next != nil {
		_ = s.next.Close()
		s.next = nil
	}
}

type stagedRSSCtrl struct {
	consumed bool
	next     *automation.RSSController
}

func (s *stagedRSSCtrl) abort() {
	if s == nil || s.consumed {
		return
	}
	s.consumed = true
	if s.next != nil {
		_ = s.next.Close()
		s.next = nil
	}
}

type stagedAutomationReload struct {
	watch    *stagedWatchCtrl
	rss      *stagedRSSCtrl
	relocate *stagedRelocateCtrl
	prevCfg  *config.Config
}

func (s *stagedAutomationReload) abort() {
	if s == nil {
		return
	}
	s.watch.abort()
	s.rss.abort()
	s.relocate.abort()
	s.watch, s.rss, s.relocate = nil, nil, nil
}

type automationDeps struct {
	clk            ports.Clock
	entropy        ports.Entropy
	env            ports.EnvPort
	watchFS        automation.WatchFS
	relocateFS     automation.RelocateFS
	enqueuer       automation.TaskEnqueuer
	relocateTasks  automation.RelocateTaskBackend
	relocateEvents automation.RelocateEventSubscriber
	watchStore     automation.WatchStore
	rssStore       automation.RSSStore
	relocateStore  automation.RelocateStore
	httpProvider   automation.HTTPClientProvider
	logger         *slog.Logger
}

//kakera:opaque
//kakera:failclosed
type automationHolder struct {
	runCtx context.Context
	cancel context.CancelFunc
	deps   automationDeps

	watchMu       sync.Mutex
	watchValid    bool
	watchClosed   bool
	watchCtrl     *automation.WatchController
	globalEnabled bool
	watchEnabled  bool
	watchPrev     watchCumulativeTotals

	rssMu     sync.Mutex
	rssValid  bool
	rssClosed bool
	rssCtrl   *automation.RSSController
	rssPrev   rssCumulativeTotals

	relocateMu            sync.Mutex
	relocateValid         bool
	relocateClosed        bool
	relocateCtrl          *automation.RelocateController
	relocateGlobalEnabled bool
	relocateEnabled       bool
	relocatePrev          relocateCumulativeTotals
}

func newAutomationHolder(lifeCtx context.Context, deps automationDeps) (*automationHolder, error) {
	if lifeCtx == nil || deps.clk == nil || deps.watchFS == nil || deps.enqueuer == nil ||
		deps.watchStore == nil || deps.rssStore == nil || deps.httpProvider == nil || !deps.hasRelocateDeps() {
		return nil, fmt.Errorf("%w: incomplete automationHolder dependencies", config.ErrInvalidConfig)
	}
	runCtx, cancel := context.WithCancel(lifeCtx)
	return &automationHolder{
		runCtx:        runCtx,
		cancel:        cancel,
		deps:          deps,
		watchValid:    true,
		rssValid:      true,
		relocateValid: true,
	}, nil
}

func (h *automationHolder) IsValid() bool {
	if h == nil {
		return false
	}
	h.watchMu.Lock()
	wOK := h.watchValid && !h.watchClosed
	h.watchMu.Unlock()
	h.rssMu.Lock()
	rOK := h.rssValid && !h.rssClosed
	h.rssMu.Unlock()
	return wOK && rOK && h.isRelocateOpen()
}

func (h *automationHolder) checkOpen() error {
	if h == nil {
		return automation.ErrControllerClosed
	}
	h.watchMu.Lock()
	wOpen := h.watchValid && !h.watchClosed
	h.watchMu.Unlock()
	h.rssMu.Lock()
	rOpen := h.rssValid && !h.rssClosed
	h.rssMu.Unlock()
	if !wOpen || !rOpen || !h.isRelocateOpen() {
		return automation.ErrControllerClosed
	}
	return h.runCtx.Err()
}

func (h *automationHolder) prepareWatch(cfg *config.Config) (*stagedWatchCtrl, error) {
	if h == nil || cfg == nil {
		return nil, automation.ErrControllerClosed
	}
	if err := h.checkOpen(); err != nil {
		return nil, err
	}
	watchCfg, err := buildWatchControllerConfig(cfg, h.deps)
	if err != nil {
		return nil, err
	}
	ctrl, err := automation.NewWatchController(watchCfg)
	if err != nil {
		return nil, wrapAutomationPreflightErr(err)
	}
	return &stagedWatchCtrl{
		next:          ctrl,
		globalEnabled: cfg.Automation.Enabled,
		watchEnabled:  cfg.Automation.Watch.Enabled,
	}, nil
}

func (h *automationHolder) prepareRSS(cfg *config.Config) (*stagedRSSCtrl, error) {
	if h == nil || cfg == nil {
		return nil, automation.ErrControllerClosed
	}
	if err := h.checkOpen(); err != nil {
		return nil, err
	}
	rssCfg := automation.RSSControllerConfig{
		Enabled:              cfg.Automation.Enabled && cfg.Automation.RSS.Enabled,
		DefaultInterval:      cfg.Automation.RSS.DefaultInterval,
		MinInterval:          cfg.Automation.RSS.MinInterval,
		FetchTimeout:         cfg.Automation.RSS.FetchTimeout,
		MaxFeedBytes:         cfg.Automation.RSS.MaxFeedBytes,
		MaxConcurrentFetches: cfg.Automation.RSS.MaxConcurrentFetches,
		MaxItemsPerFeed:      cfg.Automation.RSS.MaxItemsPerFeed,
		SeenRetentionDays:    cfg.Automation.RSS.SeenRetentionDays,
		Clock:                h.deps.clk,
		Entropy:              h.deps.entropy,
		HTTP:                 h.deps.httpProvider,
		Enqueuer:             h.deps.enqueuer,
		Store:                h.deps.rssStore,
		Logger:               h.deps.logger,
	}
	ctrl, err := automation.NewRSSController(rssCfg)
	if err != nil {
		return nil, wrapAutomationPreflightErr(err)
	}
	return &stagedRSSCtrl{next: ctrl}, nil
}

func (h *automationHolder) Apply(cfg *config.Config) error {
	ws, err := h.prepareWatch(cfg)
	if err != nil {
		return err
	}
	rs, err := h.prepareRSS(cfg)
	if err != nil {
		ws.abort()
		return err
	}
	rels, err := h.prepareRelocate(cfg)
	if err != nil {
		rs.abort()
		ws.abort()
		return err
	}
	return h.Commit(&stagedAutomationReload{watch: ws, rss: rs, relocate: rels})
}

func (h *automationHolder) Prepare(prevCfg, nextCfg *config.Config) (*stagedAutomationReload, error) {
	if h == nil {
		return nil, nil
	}
	if prevCfg == nil || nextCfg == nil {
		return nil, automation.ErrControllerClosed
	}
	watchDirty := watchConfigChanged(prevCfg.Automation, nextCfg.Automation)
	rssDirty := rssConfigChanged(prevCfg.Automation, nextCfg.Automation)
	relocateDirty := relocateConfigChanged(prevCfg.Automation, nextCfg.Automation)
	if !watchDirty && !rssDirty && !relocateDirty {
		return nil, nil
	}
	if err := h.checkOpen(); err != nil {
		return nil, err
	}
	prevCopy := cloneConfig(prevCfg)
	out := &stagedAutomationReload{prevCfg: &prevCopy}
	if watchDirty {
		ws, err := h.prepareWatch(nextCfg)
		if err != nil {
			return nil, err
		}
		out.watch = ws
	}
	if rssDirty {
		rs, err := h.prepareRSS(nextCfg)
		if err != nil {
			out.abort()
			return nil, err
		}
		out.rss = rs
	}
	if relocateDirty {
		rels, err := h.prepareRelocate(nextCfg)
		if err != nil {
			out.abort()
			return nil, err
		}
		out.relocate = rels
	}
	return out, nil
}

func (h *automationHolder) Commit(st *stagedAutomationReload) error {
	if h == nil || st == nil {
		return nil
	}
	watchCommitted := false
	rssCommitted := false
	if st.watch != nil {
		ws := st.watch
		st.watch = nil
		if err := h.commitWatch(ws); err != nil {
			st.abort()
			h.restoreWatch(st.prevCfg)
			return err
		}
		watchCommitted = true
	}
	if st.rss != nil {
		rs := st.rss
		st.rss = nil
		if err := h.commitRSS(rs); err != nil {
			st.abort()
			h.restoreRSS(st.prevCfg)
			if watchCommitted {
				h.restoreWatch(st.prevCfg)
			}
			return err
		}
		rssCommitted = true
	}
	return h.commitStagedRelocate(st, watchCommitted, rssCommitted)
}

func (h *automationHolder) commitWatch(st *stagedWatchCtrl) error {
	if st == nil || st.consumed || st.next == nil {
		return fmt.Errorf("%w: invalid staged watch reload", config.ErrInvalidConfig)
	}
	h.watchMu.Lock()
	defer h.watchMu.Unlock()
	if !h.watchValid || h.watchClosed {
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
	if h.watchCtrl != nil {
		_ = h.watchCtrl.Close()
		h.watchPrev.add(h.watchCtrl.Metrics(), h.watchCtrl.Status().LastScanAt)
		h.watchCtrl = nil
	}
	if err := nextCtrl.Start(h.runCtx); err != nil {
		_ = nextCtrl.Close()
		return err
	}
	h.watchCtrl = nextCtrl
	h.globalEnabled = st.globalEnabled
	h.watchEnabled = st.watchEnabled
	return nil
}

func (h *automationHolder) commitRSS(st *stagedRSSCtrl) error {
	if st == nil || st.consumed || st.next == nil {
		return fmt.Errorf("%w: invalid staged rss reload", config.ErrInvalidConfig)
	}
	h.rssMu.Lock()
	defer h.rssMu.Unlock()
	if !h.rssValid || h.rssClosed {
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
	if h.rssCtrl != nil {
		_ = h.rssCtrl.Close()
		h.rssPrev.add(h.rssCtrl.Metrics())
		h.rssCtrl = nil
	}
	if err := nextCtrl.Start(h.runCtx); err != nil {
		_ = nextCtrl.Close()
		return err
	}
	h.rssCtrl = nextCtrl
	return nil
}

func (h *automationHolder) restoreWatch(prevCfg *config.Config) {
	if h == nil || prevCfg == nil || h.runCtx.Err() != nil {
		return
	}
	if ws, err := h.prepareWatch(prevCfg); err == nil {
		_ = h.commitWatch(ws)
	}
}

func (h *automationHolder) restoreRSS(prevCfg *config.Config) {
	if h == nil || prevCfg == nil || h.runCtx.Err() != nil {
		return
	}
	if rs, err := h.prepareRSS(prevCfg); err == nil {
		_ = h.commitRSS(rs)
	}
}

func (h *automationHolder) Rollback(prevCfg *config.Config) {
	if h == nil || prevCfg == nil || !h.IsValid() {
		return
	}
	h.restoreWatch(prevCfg)
	h.restoreRSS(prevCfg)
	h.restoreRelocate(prevCfg)
}

func (h *automationHolder) Close() error {
	if h == nil {
		return nil
	}
	h.cancel()

	var watchErr error
	h.watchMu.Lock()
	if !h.watchClosed {
		h.watchClosed = true
		h.watchValid = false
		if h.watchCtrl != nil {
			ctrl := h.watchCtrl
			h.watchCtrl = nil
			watchErr = ctrl.Close()
			h.watchPrev.add(ctrl.Metrics(), ctrl.Status().LastScanAt)
		}
	}
	h.watchMu.Unlock()

	var rssErr error
	h.rssMu.Lock()
	if !h.rssClosed {
		h.rssClosed = true
		h.rssValid = false
		if h.rssCtrl != nil {
			ctrl := h.rssCtrl
			h.rssCtrl = nil
			rssErr = ctrl.Close()
			h.rssPrev.add(ctrl.Metrics())
		}
	}
	h.rssMu.Unlock()

	return errors.Join(watchErr, rssErr, h.closeRelocate())
}

func (h *automationHolder) Metrics() api.AutomationMetricsSnapshot {
	if h == nil {
		return api.AutomationMetricsSnapshot{}
	}
	var out api.AutomationMetricsSnapshot

	h.watchMu.Lock()
	wTotals := h.watchPrev
	if h.watchCtrl != nil {
		wm := h.watchCtrl.Metrics()
		out.WatchDirsActive = wm.ActiveDirs
		wTotals.add(wm, time.Time{})
	}
	h.watchMu.Unlock()
	out.WatchScansTotal = wTotals.scansTotal
	out.WatchFilesEnqueuedTotal = wTotals.filesEnqueuedTotal
	out.WatchFilesDuplicateTotal = wTotals.filesDuplicateTotal
	out.WatchFilesErrorTotal = wTotals.filesErrorTotal + wTotals.filesPartialTotal

	h.rssMu.Lock()
	rTotals := h.rssPrev
	if h.rssCtrl != nil {
		rm := h.rssCtrl.Metrics()
		out.RSSFeedsActive = rm.FeedsActive
		out.RSSRulesActive = rm.RulesActive
		rTotals.add(rm)
	}
	h.rssMu.Unlock()
	out.RSSPollsOKTotal = rTotals.pollsOKTotal
	out.RSSPollsNotModifiedTotal = rTotals.pollsNotModifiedTotal
	out.RSSPollsErrorTotal = rTotals.pollsErrorTotal
	out.RSSItemsSeededTotal = rTotals.itemsSeededTotal
	out.RSSItemsEnqueuedTotal = rTotals.itemsEnqueuedTotal
	out.RSSItemsDuplicateTotal = rTotals.itemsDuplicateTotal
	out.RSSItemsEpisodeDupTotal = rTotals.itemsEpisodeDupTotal
	out.RSSItemsFilteredTotal = rTotals.itemsFilteredTotal
	out.RSSItemsErrorTotal = rTotals.itemsErrorTotal

	h.populateRelocateMetrics(&out)

	return out
}

func (h *automationHolder) activeWatchCtrl() (*automation.WatchController, bool, bool, time.Time, error) {
	if h == nil {
		return nil, false, false, time.Time{}, automation.ErrControllerClosed
	}
	h.watchMu.Lock()
	defer h.watchMu.Unlock()
	if !h.watchValid || h.watchClosed || h.watchCtrl == nil {
		return nil, false, false, time.Time{}, automation.ErrControllerClosed
	}
	return h.watchCtrl, h.globalEnabled, h.watchEnabled, h.watchPrev.lastScanAt, nil
}

func (h *automationHolder) activeRSSCtrl() (*automation.RSSController, error) {
	if h == nil {
		return nil, automation.ErrControllerClosed
	}
	h.rssMu.Lock()
	defer h.rssMu.Unlock()
	if !h.rssValid || h.rssClosed || h.rssCtrl == nil {
		return nil, automation.ErrControllerClosed
	}
	return h.rssCtrl, nil
}

func (h *automationHolder) WatchStatus(ctx context.Context) (automation.WatchStatusSnapshot, bool, bool, api.AutomationMetricsSnapshot, error) {
	if ctx != nil && ctx.Err() != nil {
		return automation.WatchStatusSnapshot{}, false, false, api.AutomationMetricsSnapshot{}, ctx.Err()
	}
	ctrl, globalEnabled, watchEnabled, prevLastScanAt, err := h.activeWatchCtrl()
	if err != nil {
		return automation.WatchStatusSnapshot{}, false, false, api.AutomationMetricsSnapshot{}, err
	}
	snap := ctrl.Status()
	if snap.LastScanAt.IsZero() && !prevLastScanAt.IsZero() {
		snap.LastScanAt = prevLastScanAt
	}
	return snap, globalEnabled, watchEnabled, h.Metrics(), nil
}

func (h *automationHolder) ScanWatch(ctx context.Context, watchID string) (automation.WatchScanSummary, error) {
	ctrl, _, _, _, err := h.activeWatchCtrl()
	if err != nil {
		return automation.WatchScanSummary{}, err
	}
	return ctrl.ScanNow(ctx, watchID)
}

func (h *automationHolder) ListWatchHistory(ctx context.Context, filter automation.WatchHistoryFilter) (automation.WatchHistoryPage, error) {
	if ctx != nil && ctx.Err() != nil {
		return automation.WatchHistoryPage{}, ctx.Err()
	}
	if _, _, _, _, err := h.activeWatchCtrl(); err != nil {
		return automation.WatchHistoryPage{}, err
	}
	return h.deps.watchStore.ListWatchHistory(ctx, filter)
}

func (h *automationHolder) ListRSSFeeds(ctx context.Context) ([]automation.RSSFeed, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return nil, err
	}
	return ctrl.ListFeeds(ctx)
}

func (h *automationHolder) CreateRSSFeed(ctx context.Context, req automation.CreateRSSFeedInput) (automation.RSSFeed, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return automation.RSSFeed{}, err
	}
	return ctrl.CreateFeed(ctx, req)
}

func (h *automationHolder) GetRSSFeed(ctx context.Context, id string) (automation.RSSFeed, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return automation.RSSFeed{}, err
	}
	return ctrl.GetFeed(ctx, id)
}

func (h *automationHolder) PatchRSSFeed(ctx context.Context, id string, req automation.PatchRSSFeedInput) (automation.RSSFeed, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return automation.RSSFeed{}, err
	}
	return ctrl.PatchFeed(ctx, id, req)
}

func (h *automationHolder) DeleteRSSFeed(ctx context.Context, id string) error {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return err
	}
	return ctrl.DeleteFeed(ctx, id)
}

func (h *automationHolder) RefreshRSSFeed(ctx context.Context, id string) (automation.RSSRefreshSummary, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return automation.RSSRefreshSummary{}, err
	}
	return ctrl.RefreshFeed(ctx, id)
}

func (h *automationHolder) RefreshAllRSSFeeds(ctx context.Context) (automation.RSSRefreshAllSummary, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return automation.RSSRefreshAllSummary{}, err
	}
	return ctrl.RefreshAll(ctx)
}

func (h *automationHolder) ListRSSRules(ctx context.Context) ([]automation.RSSRule, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return nil, err
	}
	return ctrl.ListRules(ctx)
}

func (h *automationHolder) CreateRSSRule(ctx context.Context, req automation.CreateRSSRuleInput) (automation.RSSRule, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return automation.RSSRule{}, err
	}
	return ctrl.CreateRule(ctx, req)
}

func (h *automationHolder) GetRSSRule(ctx context.Context, id string) (automation.RSSRule, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return automation.RSSRule{}, err
	}
	return ctrl.GetRule(ctx, id)
}

func (h *automationHolder) PatchRSSRule(ctx context.Context, id string, req automation.PatchRSSRuleInput) (automation.RSSRule, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return automation.RSSRule{}, err
	}
	return ctrl.PatchRule(ctx, id, req)
}

func (h *automationHolder) DeleteRSSRule(ctx context.Context, id string) error {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return err
	}
	return ctrl.DeleteRule(ctx, id)
}

func (h *automationHolder) TestRSSRule(ctx context.Context, req automation.TestRSSRuleInput) (automation.TestRSSRuleResult, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return automation.TestRSSRuleResult{}, err
	}
	return ctrl.TestRule(ctx, req)
}

func (h *automationHolder) ResetRSSRuleEpisodes(ctx context.Context, id string) (int64, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return 0, err
	}
	return ctrl.ResetRuleEpisodes(ctx, id)
}

func (h *automationHolder) ListRSSItems(ctx context.Context, filter automation.RSSSeenItemFilter) (automation.RSSSeenItemPage, error) {
	ctrl, err := h.activeRSSCtrl()
	if err != nil {
		return automation.RSSSeenItemPage{}, err
	}
	return ctrl.ListItems(ctx, filter)
}

func buildWatchControllerConfig(cfg *config.Config, deps automationDeps) (automation.WatchControllerConfig, error) {
	dirs := make([]automation.WatchDirConfig, 0, len(cfg.Automation.Watch.Dirs))
	for i := range cfg.Automation.Watch.Dirs {
		d := &cfg.Automation.Watch.Dirs[i]
		resolvedDir, err := osfs.ResolveLocalDir(d.Path)
		if err != nil {
			return automation.WatchControllerConfig{}, fmt.Errorf("%w: automation.watch.dirs[%d].path: %w", config.ErrInvalidConfig, i, err)
		}
		saveDir := ""
		if d.SaveDir != "" {
			resolvedSave, err := osfs.ResolveLocalDir(d.SaveDir)
			if err != nil {
				return automation.WatchControllerConfig{}, fmt.Errorf("%w: automation.watch.dirs[%d].save_dir: %w", config.ErrInvalidConfig, i, err)
			}
			saveDir = resolvedSave.Raw()
		}
		var catOpt algebraic.Option[task.CategoryName]
		if d.Category != "" {
			cat, err := task.ParseCategoryName(d.Category)
			if err != nil {
				return automation.WatchControllerConfig{}, fmt.Errorf("%w: automation.watch.dirs[%d].category: %w", config.ErrInvalidConfig, i, err)
			}
			catOpt = algebraic.Some(cat)
		}
		tags := make([]task.TagName, 0, len(d.Tags))
		for j, rawTag := range d.Tags {
			tg, err := task.ParseTagName(rawTag)
			if err != nil {
				return automation.WatchControllerConfig{}, fmt.Errorf("%w: automation.watch.dirs[%d].tags[%d]: %w", config.ErrInvalidConfig, i, j, err)
			}
			tags = append(tags, tg)
		}
		onSuccess, err := automation.ParseWatchOnSuccess(d.OnSuccess)
		if err != nil {
			return automation.WatchControllerConfig{}, fmt.Errorf("%w: automation.watch.dirs[%d].on_success: %w", config.ErrInvalidConfig, i, err)
		}
		onError, err := automation.ParseWatchOnError(d.OnError)
		if err != nil {
			return automation.WatchControllerConfig{}, fmt.Errorf("%w: automation.watch.dirs[%d].on_error: %w", config.ErrInvalidConfig, i, err)
		}
		dirs = append(dirs, automation.WatchDirConfig{
			ID:                   d.ID,
			Dir:                  resolvedDir,
			Enabled:              d.Enabled,
			Recursive:            d.Recursive,
			MapSubdirsToCategory: d.MapSubdirsToCategory,
			AutoCreateCategory:   d.AutoCreateCategory,
			Category:             catOpt,
			Tags:                 tags,
			SaveDir:              saveDir,
			Paused:               d.Paused,
			OnSuccess:            onSuccess,
			OnError:              onError,
			Patterns:             slices.Clone(d.Patterns),
		})
	}
	return automation.WatchControllerConfig{
		Enabled:      cfg.Automation.Enabled && cfg.Automation.Watch.Enabled,
		PollInterval: cfg.Automation.Watch.PollInterval,
		SettleDelay:  cfg.Automation.Watch.SettleDelay,
		MaxFileSize:  cfg.Automation.Watch.MaxFileSize,
		Dirs:         dirs,
		Clock:        deps.clk,
		FS:           deps.watchFS,
		Enqueuer:     deps.enqueuer,
		Store:        deps.watchStore,
		Logger:       deps.logger,
	}, nil
}

func watchConfigChanged(prev, next config.AutomationConfig) bool {
	return prev.Enabled != next.Enabled ||
		prev.Watch.Enabled != next.Watch.Enabled ||
		!prev.Watch.PollInterval.Equal(next.Watch.PollInterval) ||
		!prev.Watch.SettleDelay.Equal(next.Watch.SettleDelay) ||
		prev.Watch.MaxFileSize != next.Watch.MaxFileSize ||
		!slices.EqualFunc(prev.Watch.Dirs, next.Watch.Dirs, watchDirConfigEqual)
}

func rssConfigChanged(prev, next config.AutomationConfig) bool {
	return prev.Enabled != next.Enabled ||
		prev.RSS.Enabled != next.RSS.Enabled ||
		!prev.RSS.DefaultInterval.Equal(next.RSS.DefaultInterval) ||
		!prev.RSS.MinInterval.Equal(next.RSS.MinInterval) ||
		!prev.RSS.FetchTimeout.Equal(next.RSS.FetchTimeout) ||
		prev.RSS.MaxFeedBytes != next.RSS.MaxFeedBytes ||
		prev.RSS.MaxConcurrentFetches != next.RSS.MaxConcurrentFetches ||
		prev.RSS.MaxItemsPerFeed != next.RSS.MaxItemsPerFeed ||
		prev.RSS.SeenRetentionDays != next.RSS.SeenRetentionDays
}

func wrapAutomationPreflightErr(err error) error {
	if err == nil ||
		errors.Is(err, config.ErrInvalidConfig) ||
		errors.Is(err, automation.ErrControllerClosed) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", config.ErrInvalidConfig, err)
}

func wireAutomation(
	ctx context.Context,
	cfg *config.Config,
	clk ports.Clock,
	entropy ports.Entropy,
	env ports.EnvPort,
	sfs *osfs.ScopedFS,
	store *sqlite.Store,
	fetcher *hosthttp.Fetcher,
	eng *engine.Engine,
	logger *slog.Logger,
	stack *shutdownStack,
) (*automationHolder, error) {
	watchFS, err := newOSFSWatchFSAdapter(sfs)
	if err != nil {
		return nil, fmt.Errorf("init automation watch fs: %w", err)
	}
	enqueuer, err := newEngineTaskEnqueuer(eng)
	if err != nil {
		return nil, fmt.Errorf("init automation task enqueuer: %w", err)
	}
	relocateAdapter, err := newEngineRelocateAdapter(eng)
	if err != nil {
		return nil, fmt.Errorf("init automation relocate adapter: %w", err)
	}
	autoStore, err := newSQLiteAutomationStore(store)
	if err != nil {
		return nil, fmt.Errorf("init automation sqlite store: %w", err)
	}
	httpProvider, err := newFetcherHTTPProvider(fetcher)
	if err != nil {
		return nil, fmt.Errorf("init automation http provider: %w", err)
	}
	holder, err := newAutomationHolder(ctx, automationDeps{
		clk: clk, entropy: entropy, env: env,
		watchFS: watchFS, relocateFS: watchFS,
		enqueuer: enqueuer, relocateTasks: relocateAdapter, relocateEvents: relocateAdapter,
		watchStore: autoStore, rssStore: autoStore, relocateStore: autoStore,
		httpProvider: httpProvider, logger: logger,
	})
	if err != nil {
		return nil, fmt.Errorf("init automation holder: %w", err)
	}
	stack.Add("automation-controllers", func(context.Context) error {
		return holder.Close()
	})
	if err := holder.Apply(cfg); err != nil {
		return nil, err
	}
	return holder, nil
}
