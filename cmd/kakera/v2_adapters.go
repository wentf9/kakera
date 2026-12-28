package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/disk"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/engine/dash"
	"github.com/wentf9/kakera/internal/host/engine/extproto"
	"github.com/wentf9/kakera/internal/host/engine/hls"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/httpauth"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
)

func wireProxyRouter(
	cfg *config.Config,
	dnsResolver ports.DNSResolver,
) (*swappableProxyRouter, error) {
	return newSwappableProxyRouter(cfg, dnsResolver)
}

func diskMetricsAdapter(sf *disk.SinkFactory) func() api.DiskMetricsSnapshot {
	if sf == nil || !sf.IsValid() {
		return nil
	}
	return func() api.DiskMetricsSnapshot {
		snap := sf.MetricsSnapshot()
		return api.DiskMetricsSnapshot{
			WritesTotal:                snap.WritesTotal,
			BytesWrittenTotal:          snap.BytesWrittenTotal,
			WriteErrorsTotal:           snap.WriteErrorsTotal,
			WriteLatencySumSeconds:     snap.WriteLatencySumSeconds,
			LatencyBucketBoundsSeconds: snap.LatencyBucketBoundsSeconds,
			LatencyBucketCounts:        snap.LatencyBucketCounts,
			BufferInFlightBytes:        snap.BufferInFlightBytes,
			BufferPeakBytes:            snap.BufferPeakBytes,
			BufferLimitBytes:           snap.BufferLimitBytes,
			BufferWaiters:              snap.BufferWaiters,
		}
	}
}

//kakera:opaque
//kakera:failclosed
type btAntiLeechStoreAdapter struct {
	valid bool
	bt    *toggleableBTEngine
}

var _ api.BTAntiLeechStore = (*btAntiLeechStoreAdapter)(nil)

func newBTAntiLeechStoreAdapter(btWrap *toggleableBTEngine) api.BTAntiLeechStore {
	if btWrap == nil || !btWrap.IsValid() {
		return nil
	}
	return &btAntiLeechStoreAdapter{
		valid: true,
		bt:    btWrap,
	}
}

func (a *btAntiLeechStoreAdapter) IsValid() bool {
	return a != nil && a.valid && a.bt != nil && a.bt.IsValid()
}

func (a *btAntiLeechStoreAdapter) GetBans(ctx context.Context) (api.BTAntiLeechBansResponse, error) {
	if a == nil || !a.valid || a.bt == nil {
		return api.BTAntiLeechBansResponse{}, api.ErrHandlerClosed
	}
	snap, btEnabled, err := a.bt.AntiLeechBans()
	if err != nil {
		return api.BTAntiLeechBansResponse{}, mapBTAntiLeechError(err)
	}
	if ctx != nil && ctx.Err() != nil {
		return api.BTAntiLeechBansResponse{}, ctx.Err()
	}
	if !btEnabled {
		return api.BTAntiLeechBansResponse{
			Bans:              []api.BTBanEntryDTO{},
			RuleSubscriptions: []api.BTAntiLeechRuleSubscriptionDTO{},
		}, nil
	}
	mode := ""
	if snap.Mode.IsValid() {
		mode = snap.Mode.String()
	}
	bans := make([]api.BTBanEntryDTO, len(snap.Bans))
	for i, entry := range snap.Bans {
		bans[i] = btBanEntryToDTO(entry)
	}
	return api.BTAntiLeechBansResponse{
		BTEnabled:                 true,
		AntiLeechEnabled:          snap.Enabled,
		Mode:                      mode,
		StaticBlockedCount:        snap.StaticBlockedCount,
		SubscribedCIDRCount:       snap.SubscribedCIDRCount,
		SubscribedPeerIDCount:     snap.SubscribedPeerIDCount,
		SubscribedClientNameCount: snap.SubscribedClientNameCount,
		StallPausedCount:          snap.StallPausedCount,
		Bans:                      bans,
		RuleSubscriptions:         btRuleSubscriptionsToDTO(snap.RuleSubscriptions),
	}, nil
}

func (a *btAntiLeechStoreAdapter) ManualBan(ctx context.Context, req api.ManualBTBanRequest) (api.BTBanEntryDTO, error) {
	if a == nil || !a.valid || a.bt == nil {
		return api.BTBanEntryDTO{}, api.ErrHandlerClosed
	}
	if err := a.bt.checkAntiLeechOpen(); err != nil {
		return api.BTBanEntryDTO{}, mapBTAntiLeechError(err)
	}
	if ctx != nil && ctx.Err() != nil {
		return api.BTBanEntryDTO{}, ctx.Err()
	}
	ttl, err := parseManualBanTTLDuration(req.TTL)
	if err != nil {
		return api.BTBanEntryDTO{}, err
	}
	entry, err := a.bt.ManualBanPeerContext(ctx, bt.ManualBanRequest{
		Prefix: req.Prefix,
		TTL:    ttl,
		Reason: req.Reason,
	})
	if err != nil {
		return api.BTBanEntryDTO{}, mapBTAntiLeechError(err)
	}
	return btBanEntryToDTO(entry), nil
}

func (a *btAntiLeechStoreAdapter) Unban(ctx context.Context, prefix string) (bool, error) {
	if a == nil || !a.valid || a.bt == nil {
		return false, api.ErrHandlerClosed
	}
	if err := a.bt.checkAntiLeechOpen(); err != nil {
		return false, mapBTAntiLeechError(err)
	}
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	removed, err := a.bt.UnbanPeerContext(ctx, prefix)
	if err != nil {
		return false, mapBTAntiLeechError(err)
	}
	return removed, nil
}

func (a *btAntiLeechStoreAdapter) ClearBans(ctx context.Context) (int, error) {
	if a == nil || !a.valid || a.bt == nil {
		return 0, api.ErrHandlerClosed
	}
	if err := a.bt.checkAntiLeechOpen(); err != nil {
		return 0, mapBTAntiLeechError(err)
	}
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	cleared, err := a.bt.ClearAntiLeechBansContext(ctx)
	if err != nil {
		return 0, mapBTAntiLeechError(err)
	}
	return cleared, nil
}

func (a *btAntiLeechStoreAdapter) RefreshRules(ctx context.Context) (api.RefreshBTRulesResponse, error) {
	if a == nil || !a.valid || a.bt == nil {
		return api.RefreshBTRulesResponse{}, api.ErrHandlerClosed
	}
	if err := a.bt.checkAntiLeechOpen(); err != nil {
		return api.RefreshBTRulesResponse{}, mapBTAntiLeechError(err)
	}
	if ctx != nil && ctx.Err() != nil {
		return api.RefreshBTRulesResponse{}, ctx.Err()
	}
	res, err := a.bt.RefreshAntiLeechRules(ctx)
	if err != nil {
		return api.RefreshBTRulesResponse{}, mapBTAntiLeechError(err)
	}
	return api.RefreshBTRulesResponse{
		SubscribedCIDRCount:       res.SubscribedCIDRCount,
		SubscribedPeerIDCount:     res.SubscribedPeerIDCount,
		SubscribedClientNameCount: res.SubscribedClientNameCount,
		RuleSubscriptions:         btRuleSubscriptionsToDTO(res.RuleSubscriptions),
	}, nil
}

func parseManualBanTTLDuration(raw string) (time.Duration, error) {
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid ttl duration", api.ErrBadRequest)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%w: ttl must be positive", api.ErrBadRequest)
	}
	return d, nil
}

func btBanEntryToDTO(entry bt.AntiLeechBanEntry) api.BTBanEntryDTO {
	return api.BTBanEntryDTO{
		Prefix:        entry.Prefix,
		Source:        string(entry.Source),
		Reason:        string(entry.Reason),
		Rule:          redact.Text(entry.Rule),
		PeerID:        redact.Text(entry.PeerID),
		ClientName:    redact.Text(entry.ClientName),
		InfoHash:      entry.InfoHash,
		UploadedBytes: entry.UploadedBytes,
		BannedAt:      formatAPITimestamp(entry.BannedAt),
		ExpiresAt:     formatAPITimestamp(entry.ExpiresAt),
	}
}

func formatAPITimestamp(ts time.Time) string {
	if ts.IsZero() {
		return ""
	}
	return ts.UTC().Format(time.RFC3339Nano)
}

func mapBTAntiLeechError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, bt.ErrEngineClosed):
		return fmt.Errorf("%w: %w", engine.ErrEngineClosed, err)
	case errors.Is(err, bt.ErrInvalidEngine):
		return fmt.Errorf("%w: %w", api.ErrHandlerClosed, err)
	case errors.Is(err, bt.ErrIllegalState):
		return fmt.Errorf("%w: %w", engine.ErrIllegalState, err)
	case errors.Is(err, bt.ErrInvalidConfig), errors.Is(err, ports.ErrInvalidArgument):
		return fmt.Errorf("%w: %w", api.ErrBadRequest, err)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return err
	default:
		return errors.New(redact.Error(err))
	}
}

func btAntiLeechMetricsAdapter(btWrap *toggleableBTEngine) func() api.BTAntiLeechMetricsSnapshot {
	if btWrap == nil || !btWrap.IsValid() {
		return nil
	}
	return func() api.BTAntiLeechMetricsSnapshot {
		m := btWrap.AntiLeechMetrics()
		return api.BTAntiLeechMetricsSnapshot{
			ActiveBans:              m.ActiveBans,
			StaticBlockedCIDRs:      m.StaticBlockedCIDRs,
			SubscribedCIDRs:         m.SubscribedCIDRs,
			SubscribedPatterns:      m.SubscribedPatterns,
			TrackedPeers:            m.TrackedPeers,
			StallPausedTorrents:     m.StallPausedTorrents,
			BlockedConnectionsTotal: m.BlockedConnectionsTotal,
			StallPausesTotal:        m.StallPausesTotal,
			BansPeerID:              m.BansPeerID,
			BansClientName:          m.BansClientName,
			BansProgressRewind:      m.BansProgressRewind,
			BansProgressStall:       m.BansProgressStall,
			BansExcessiveUpload:     m.BansExcessiveUpload,
			BansManual:              m.BansManual,
			ObservedPeerID:          m.ObservedPeerID,
			ObservedClientName:      m.ObservedClientName,
			ObservedProgressRewind:  m.ObservedProgressRewind,
			ObservedProgressStall:   m.ObservedProgressStall,
			ObservedExcessiveUpload: m.ObservedExcessiveUpload,
			ObservedStallPause:      m.ObservedStallPause,
			RuleRefreshesOK:         m.RuleRefreshesOK,
			RuleRefreshesError:      m.RuleRefreshesError,
			PersistErrorsTotal:      m.PersistErrorsTotal,
		}
	}
}

type protocolEnginesBundle struct {
	hlsEngine    *hls.Engine
	dashEngine   *dash.Engine
	btWrapper    *toggleableBTEngine
	ftpEngine    *extproto.FTPEngine
	webdavEngine *extproto.WebDAVEngine
	s3Engine     *extproto.S3Engine
	sftpEngine   *extproto.SFTPEngine
	sftpDigests  map[string][32]byte
}

func (b *protocolEnginesBundle) closeAll(ctx context.Context) error {
	if b == nil {
		return nil
	}
	var errs []error
	if b.sftpEngine != nil {
		errs = append(errs, b.sftpEngine.CloseContext(ctx))
	}
	if b.s3Engine != nil {
		errs = append(errs, b.s3Engine.CloseContext(ctx))
	}
	if b.webdavEngine != nil {
		errs = append(errs, b.webdavEngine.CloseContext(ctx))
	}
	if b.ftpEngine != nil {
		errs = append(errs, b.ftpEngine.CloseContext(ctx))
	}
	if b.btWrapper != nil {
		errs = append(errs, b.btWrapper.CloseContext(ctx))
	}
	if b.dashEngine != nil {
		errs = append(errs, b.dashEngine.CloseContext(ctx))
	}
	if b.hlsEngine != nil {
		errs = append(errs, b.hlsEngine.CloseContext(ctx))
	}
	return errors.Join(errs...)
}

func (b *protocolEnginesBundle) extraEngines() []ports.ProtocolEngine {
	if b == nil {
		return nil
	}
	engines := make([]ports.ProtocolEngine, 0, 7)
	if b.hlsEngine != nil {
		engines = append(engines, b.hlsEngine)
	}
	if b.dashEngine != nil {
		engines = append(engines, b.dashEngine)
	}
	if b.btWrapper != nil {
		engines = append(engines, b.btWrapper)
	}
	if b.ftpEngine != nil {
		engines = append(engines, b.ftpEngine)
	}
	if b.webdavEngine != nil {
		engines = append(engines, b.webdavEngine)
	}
	if b.s3Engine != nil {
		engines = append(engines, b.s3Engine)
	}
	if b.sftpEngine != nil {
		engines = append(engines, b.sftpEngine)
	}
	return engines
}

func wireProtocolEngines(
	sfs *osfs.ScopedFS,
	store *sqlite.Store,
	clk ports.Clock,
	cfg *config.Config,
	sinkFactory *disk.SinkFactory,
	fetcher *hosthttp.Fetcher,
	netrcStore *httpauth.NetrcStore,
	reloaderRef *reloaderSlot,
	logger *slog.Logger,
) (protocolEnginesBundle, error) {
	var bundle protocolEnginesBundle
	committed := false
	defer func() {
		if !committed {
			_ = bundle.closeAll(context.Background())
		}
	}()

	hlsPolicy, err := hlsStreamingPolicyFromConfig(cfg.Streaming)
	if err != nil {
		return protocolEnginesBundle{}, fmt.Errorf("init hls policy: %w", err)
	}
	hlsEng, err := hls.NewEngine(hls.Config{
		FS:              sfs,
		Fetcher:         fetcher,
		Clock:           clk,
		Logger:          logger,
		PartSuffix:      cfg.Storage.PartSuffix,
		StreamingPolicy: hlsPolicy,
	})
	if err != nil {
		return protocolEnginesBundle{}, fmt.Errorf("init hls engine: %w", err)
	}
	bundle.hlsEngine = hlsEng

	dashPolicy, err := dashStreamingPolicyFromConfig(cfg.Streaming)
	if err != nil {
		return protocolEnginesBundle{}, fmt.Errorf("init dash policy: %w", err)
	}
	dashEng, err := dash.NewEngine(dash.Config{
		FS:              sfs,
		Fetcher:         fetcher,
		Clock:           clk,
		Logger:          logger,
		PartSuffix:      cfg.Storage.PartSuffix,
		Enabled:         cfg.Streaming.DASHEnabled,
		StreamingPolicy: dashPolicy,
	})
	if err != nil {
		return protocolEnginesBundle{}, fmt.Errorf("init dash engine: %w", err)
	}
	bundle.dashEngine = dashEng

	btWrap, btErr := buildBTWrapper(sfs, store, sinkFactory, fetcher, clk, cfg, reloaderRef, logger)
	if btErr != nil {
		return protocolEnginesBundle{}, btErr
	}
	bundle.btWrapper = btWrap

	extBase := extproto.BaseConfig{
		FS:          sfs,
		SinkFactory: sinkFactory,
		Clock:       clk,
		Logger:      logger,
		PartSuffix:  cfg.Storage.PartSuffix,
	}
	ftpEng, err := extproto.NewFTPEngine(extproto.FTPConfig{
		BaseConfig: extBase,
		Netrc:      netrcStore,
	})
	if err != nil {
		return protocolEnginesBundle{}, fmt.Errorf("init ftp engine: %w", err)
	}
	bundle.ftpEngine = ftpEng

	webdavEng, err := extproto.NewWebDAVEngine(extproto.WebDAVConfig{
		BaseConfig: extBase,
		Netrc:      netrcStore,
	})
	if err != nil {
		return protocolEnginesBundle{}, fmt.Errorf("init webdav engine: %w", err)
	}
	bundle.webdavEngine = webdavEng

	s3Eng, err := buildS3Engine(extBase, cfg)
	if err != nil {
		return protocolEnginesBundle{}, err
	}
	bundle.s3Engine = s3Eng

	sftpEng, sftpDigests, err := buildSFTPEngine(extBase, sfs, cfg)
	if err != nil {
		return protocolEnginesBundle{}, err
	}
	bundle.sftpEngine = sftpEng
	bundle.sftpDigests = sftpDigests

	committed = true
	return bundle, nil
}

func buildBTWrapper(
	sfs *osfs.ScopedFS,
	store *sqlite.Store,
	sinkFactory *disk.SinkFactory,
	fetcher *hosthttp.Fetcher,
	clk ports.Clock,
	cfg *config.Config,
	reloaderRef *reloaderSlot,
	logger *slog.Logger,
) (*toggleableBTEngine, error) {
	btBase := bt.Config{
		FS:                sfs,
		SinkFactory:       sinkFactory,
		Clock:             clk,
		Logger:            logger,
		PartSuffix:        cfg.Storage.PartSuffix,
		AntiLeechBanStore: newBTAntiLeechBanStoreAdapter(store),
		OnIdle: func() {
			if r := reloaderRef.load(); r != nil {
				r.scheduleBTIdleRetire()
			}
		},
	}
	if fetcher != nil {
		subClient := fetcher.SubscriptionHTTPClient(bt.DefaultTrackerFetchTimeout)
		btBase.TrackerHTTPClient = subClient
		btBase.AntiLeechHTTPClient = subClient
	}
	wrap, err := newToggleableBTEngine(btBase, cfg)
	if err != nil {
		return nil, fmt.Errorf("init bt engine: %w", err)
	}
	return wrap, nil
}

func buildS3Engine(base extproto.BaseConfig, cfg *config.Config) (*extproto.S3Engine, error) {
	s3Eng, err := extproto.NewS3Engine(s3ConfigFromApp(base, cfg.ExtProto.S3))
	if err != nil {
		return nil, fmt.Errorf("init s3 engine: %w", err)
	}
	return s3Eng, nil
}

func buildSFTPEngine(base extproto.BaseConfig, sfs *osfs.ScopedFS, cfg *config.Config) (*extproto.SFTPEngine, map[string][32]byte, error) {
	sftpCfg, digests, err := loadSFTPConfigWithDigests(base, sfs, cfg.ExtProto.SFTP)
	if err != nil {
		return nil, nil, err
	}
	sftpEng, err := extproto.NewSFTPEngine(sftpCfg)
	if err != nil {
		return nil, nil, fmt.Errorf("init sftp engine: %w", err)
	}
	return sftpEng, digests, nil
}

func wireRateSchedule(
	ctx context.Context,
	cfg *config.Config,
	clk ports.Clock,
	eng *engine.Engine,
	logger *slog.Logger,
	limitSrc config.LayerSource,
	stack *shutdownStack,
) (*scheduleHolder, error) {
	holder, err := newScheduleHolder(ctx, clk, eng.RuntimeConfig().SetDynamicDownloadLimit, logger)
	if err != nil {
		return nil, fmt.Errorf("init rate schedule holder: %w", err)
	}
	stack.Add("rate-schedule", func(context.Context) error {
		return holder.Close()
	})
	if err := holder.Apply(cfg, limitSrc); err != nil {
		return nil, err
	}
	return holder, nil
}

func buildNativeAPIHandler(
	cfg *config.Config,
	eng *engine.Engine,
	drivers outboundDrivers,
	runtimeConfigStore api.RuntimeConfigStore,
	maintMetricsFunc func() api.MaintenanceMetricsSnapshot,
	logger *slog.Logger,
) (*api.Handler, error) {
	return buildNativeAPIHandlerWithAutomation(cfg, eng, drivers, runtimeConfigStore, maintMetricsFunc, nil, nil, logger)
}

func buildNativeAPIHandlerWithAutomation(
	cfg *config.Config,
	eng *engine.Engine,
	drivers outboundDrivers,
	runtimeConfigStore api.RuntimeConfigStore,
	maintMetricsFunc func() api.MaintenanceMetricsSnapshot,
	automationStore api.AutomationStore,
	automationMetricsFunc func() api.AutomationMetricsSnapshot,
	logger *slog.Logger,
) (*api.Handler, error) {
	if !cfg.API.Enabled {
		return nil, nil
	}
	apiHandler, err := api.NewHandler(api.Config{
		Engine:                 eng,
		Secret:                 cfg.Server.Secret,
		RuntimeConfigStore:     runtimeConfigStore,
		BTAntiLeechStore:       newBTAntiLeechStoreAdapter(drivers.protocols.btWrapper),
		AutomationStore:        automationStore,
		HTTPCookieStore:        newHTTPCookieStoreAdapter(drivers.cookieStore),
		DiskMetricsFunc:        diskMetricsAdapter(drivers.sinkFactory),
		BTAntiLeechMetricsFunc: btAntiLeechMetricsAdapter(drivers.protocols.btWrapper),
		MaintenanceMetricsFunc: maintMetricsFunc,
		AutomationMetricsFunc:  automationMetricsFunc,
		EnableMetrics:          cfg.API.EnableMetrics,
		EnablePprof:            cfg.API.EnablePprof,
		CORSAllowOrigin:        cfg.Server.CORSAllowOrigin,
		BuildVersion:           apiBuildVersion(),
		Logger:                 logger,
	})
	if err != nil {
		return nil, fmt.Errorf("create native api v1 handler: %w", err)
	}
	return apiHandler, nil
}
