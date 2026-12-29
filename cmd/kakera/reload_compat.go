package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/entry/qbittorrent"
	"github.com/wentf9/kakera/internal/entry/transmission"
	"github.com/wentf9/kakera/internal/host/config"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/routeprefix"
)

const compatTorrentFetchTimeout = 30 * time.Second

type (
	aria2HandlerBuilder   func(cfg *config.Config) (*aria2rpc.Handler, error)
	qbHandlerBuilder      func(cfg *config.Config) (*qbittorrent.Handler, error)
	trHandlerBuilder      func(cfg *config.Config) (*transmission.Handler, error)
	compatShutdownHandler interface{ Shutdown(context.Context) error }
	errSentinelMap        struct{ from, to error }

	compatReloaderDeps struct {
		aria2Handler *aria2rpc.Handler
		qbHandler    *qbittorrent.Handler
		trHandler    *transmission.Handler
		buildAria2   aria2HandlerBuilder
		buildQB      qbHandlerBuilder
		buildTR      trHandlerBuilder
	}
	compatReloaderState struct {
		deps    compatReloaderDeps
		retired []compatShutdownHandler
	}
	stagedCompatReload struct {
		aria2Transition apiReloadKind
		qbTransition    apiReloadKind
		trTransition    apiReloadKind
		nextAria2       *aria2rpc.Handler
		nextQB          *qbittorrent.Handler
		nextTR          *transmission.Handler
		mountChanged    bool
	}
	compatWireResult struct {
		deps   compatReloaderDeps
		mounts []httpserver.CompatMount
	}
)

func (s *stagedCompatReload) abort() {
	if s != nil {
		_ = shutdownCompatTriple(context.Background(), s.nextAria2, s.nextQB, s.nextTR)
		s.nextAria2, s.nextQB, s.nextTR = nil, nil, nil
	}
}

func wireInitialCompatHandlers(args engineWireArgs, eng *engine.Engine) (compatWireResult, error) {
	globalConfig := newCompatGlobalConfigBridge(args.reloaderRef, args.drivers.protocols.btWrapper)
	torrentFetcher := buildCompatTorrentFetcher(args.drivers.fetcher)
	diskSpace := buildCompatDiskSpaceFunc(args.sfs)
	btInfo := buildCompatBTRuntimeInfoFunc(args.drivers.protocols.btWrapper)
	logger := args.logger
	onShutdown := args.onShutdown
	aria2Ver := rpcBuildVersion()
	qbVer := qbittorrent.DefaultBuildVersion
	if v := strings.TrimSpace(buildVersion); v != "" && v != "dev" {
		qbVer = v
	}

	buildAria2 := func(cfg *config.Config) (*aria2rpc.Handler, error) {
		if cfg == nil || !cfg.Compat.Aria2.Enabled {
			return nil, nil
		}
		return aria2rpc.NewHandler(aria2rpc.Config{
			Engine:          eng,
			GlobalConfig:    globalConfig,
			Credentials:     aria2Credentials(cfg.Compat.Aria2),
			CORSAllowOrigin: cfg.Server.CORSAllowOrigin,
			BuildVersion:    aria2Ver,
			Logger:          logger,
			AllowShutdown:   cfg.Compat.Aria2.AllowShutdown,
			OnShutdown:      onShutdown,
			DisableIPv6:     isIPv6Disabled(cfg),
		})
	}
	buildQB := func(cfg *config.Config) (*qbittorrent.Handler, error) {
		if cfg == nil || !cfg.Compat.QBittorrent.Enabled {
			return nil, nil
		}
		return qbittorrent.NewHandler(qbittorrent.Config{
			Engine:            eng,
			GlobalConfig:      globalConfig,
			Credentials:       compatCredentials(cfg.Compat.QBittorrent),
			PathPrefix:        cfg.Compat.QBittorrent.PathPrefix,
			CORSAllowOrigin:   cfg.Server.CORSAllowOrigin,
			BuildVersion:      qbVer,
			TorrentFetcher:    torrentFetcher,
			DiskSpaceFunc:     diskSpace,
			BTRuntimeInfoFunc: btInfo,
			Logger:            logger,
		})
	}
	buildTR := func(cfg *config.Config) (*transmission.Handler, error) {
		if cfg == nil || !cfg.Compat.Transmission.Enabled {
			return nil, nil
		}
		return transmission.NewHandler(transmission.Config{
			Engine:            eng,
			GlobalConfig:      globalConfig,
			Credentials:       compatCredentials(cfg.Compat.Transmission),
			CORSAllowOrigin:   cfg.Server.CORSAllowOrigin,
			BuildVersion:      transmission.DefaultBuildVersion,
			TorrentFetcher:    torrentFetcher,
			DiskSpaceFunc:     diskSpace,
			BTRuntimeInfoFunc: btInfo,
			Logger:            logger,
		})
	}

	aria2Handler, err := buildAria2(args.cfg)
	if err != nil {
		return compatWireResult{}, fmt.Errorf("create aria2 compat handler: %w", err)
	}
	qbHandler, err := buildQB(args.cfg)
	if err != nil {
		_ = shutdownCompatTriple(context.Background(), aria2Handler, nil, nil)
		return compatWireResult{}, fmt.Errorf("create qbittorrent compat handler: %w", err)
	}
	trHandler, err := buildTR(args.cfg)
	if err != nil {
		_ = shutdownCompatTriple(context.Background(), aria2Handler, qbHandler, nil)
		return compatWireResult{}, fmt.Errorf("create transmission compat handler: %w", err)
	}
	return compatWireResult{
		deps: compatReloaderDeps{
			aria2Handler: aria2Handler,
			qbHandler:    qbHandler,
			trHandler:    trHandler,
			buildAria2:   buildAria2,
			buildQB:      buildQB,
			buildTR:      buildTR,
		},
		mounts: buildCompatMounts(args.cfg, aria2Handler, qbHandler, trHandler),
	}, nil
}

func aria2Credentials(a config.CompatAria2Config) compat.Credentials {
	return compat.Credentials{Password: a.Secret}
}

func compatCredentials(proto config.CompatProtocolConfig) compat.Credentials {
	return compat.Credentials{Username: proto.Username, Password: proto.Password}
}

func buildCompatMounts(
	cfg *config.Config,
	aria2H *aria2rpc.Handler,
	qb *qbittorrent.Handler,
	tr *transmission.Handler,
) []httpserver.CompatMount {
	if cfg == nil || (aria2H == nil && qb == nil && tr == nil) {
		return nil
	}
	// Guard non-nil pointers so http.Handler never wraps a typed-nil compat handler.
	mounts := make([]httpserver.CompatMount, 0, 3)
	if aria2H != nil {
		mounts = append(mounts, httpserver.CompatMount{
			Name:           "aria2",
			Prefix:         cfg.Compat.Aria2.PathPrefix,
			IntrinsicRoute: routeprefix.Aria2IntrinsicRoute,
			Handler:        aria2H,
		})
	}
	if qb != nil {
		mounts = append(mounts, httpserver.CompatMount{
			Name:           "qbittorrent",
			Prefix:         cfg.Compat.QBittorrent.PathPrefix,
			IntrinsicRoute: routeprefix.QBittorrentIntrinsicRoute,
			Handler:        qb,
		})
	}
	if tr != nil {
		mounts = append(mounts, httpserver.CompatMount{
			Name:           "transmission",
			Prefix:         cfg.Compat.Transmission.PathPrefix,
			IntrinsicRoute: routeprefix.TransmissionIntrinsicRoute,
			Handler:        tr,
		})
	}
	return mounts
}

func mapSentinelError(err error, mappings []errSentinelMap) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	for _, m := range mappings {
		if errors.Is(err, m.from) {
			return fmt.Errorf("%w: %w", m.to, err)
		}
	}
	return err
}

func buildCompatTorrentFetcher(fetcher *hosthttp.Fetcher) compat.TorrentURLFetcher {
	if fetcher == nil {
		return nil
	}
	mappings := []errSentinelMap{
		{hosthttp.ErrFetcherClosed, engine.ErrEngineClosed}, {hosthttp.ErrInvalidFetcher, engine.ErrEngineClosed},
		{ports.ErrInvalidArgument, engine.ErrInvalidURI}, {ports.ErrLinkExpired, engine.ErrLinkExpired},
		{ports.ErrSourceChanged, engine.ErrSourceChanged}, {ports.ErrFatalRemote, engine.ErrRemoteFatal},
		{ports.ErrTransientRemote, engine.ErrRemoteTransient},
	}
	return func(ctx context.Context, rawURL, cookie string) ([]byte, error) {
		data, err := fetcher.FetchTorrentMeta(ctx, rawURL, cookie, task.MaxTorrentMetaBytes, compatTorrentFetchTimeout)
		return data, mapSentinelError(err, mappings)
	}
}

func compatDiskSpaceErrMappings() []errSentinelMap {
	return []errSentinelMap{
		{ports.ErrNotFound, engine.ErrNotFound},
		{ports.ErrPathEscape, engine.ErrInvalidPath},
		{ports.ErrInvalidArgument, engine.ErrInvalidPath},
		{ports.ErrFlavorMismatch, engine.ErrInvalidPath},
		{ports.ErrInsufficientSpace, engine.ErrInsufficientSpace},
		{ports.ErrReadOnly, engine.ErrPermissionDenied},
		{fs.ErrPermission, engine.ErrPermissionDenied},
	}
}

func buildCompatDiskSpaceFunc(sfs *osfs.ScopedFS) compat.DiskSpaceFunc {
	if sfs == nil {
		return nil
	}
	mappings := compatDiskSpaceErrMappings()
	return func(ctx context.Context, dir string) (uint64, error) {
		if ctx != nil && ctx.Err() != nil {
			return 0, ctx.Err()
		}
		localDir, err := pathalg.ParseLocalDirFor(dir, sfs.LocalPathFlavor())
		if err != nil {
			return 0, fmt.Errorf("%w: %w", engine.ErrInvalidPath, err)
		}
		info, err := sfs.StatSpace(localDir)
		return info.AvailableBytes, mapSentinelError(err, mappings)
	}
}

func buildCompatBTRuntimeInfoFunc(btWrap *toggleableBTEngine) compat.BTRuntimeInfoFunc {
	return func() compat.BTRuntimeInfo {
		if btWrap != nil {
			if btCfg, ok := btWrap.EffectiveClientConfig(); ok {
				return compat.BTRuntimeInfo{
					ListenPort: btCfg.ListenPort, EnableDHT: btCfg.EnableDHT,
					EnablePEX: btCfg.EnablePEX, EnableLPD: btCfg.EnableLPD,
				}
			}
		}
		return compat.BTRuntimeInfo{}
	}
}

func compatAuthWeakened(prev, next *config.Config) bool {
	if prev == nil || next == nil {
		return false
	}
	aria2Weak := next.Compat.Aria2.Enabled && !aria2Credentials(next.Compat.Aria2).AuthRequired() &&
		(!prev.Compat.Aria2.Enabled || aria2Credentials(prev.Compat.Aria2).AuthRequired())
	protoWeak := func(p, n config.CompatProtocolConfig) bool {
		return n.Enabled && !compatCredentials(n).AuthRequired() &&
			(!p.Enabled || compatCredentials(p).AuthRequired())
	}
	return aria2Weak ||
		protoWeak(prev.Compat.QBittorrent, next.Compat.QBittorrent) ||
		protoWeak(prev.Compat.Transmission, next.Compat.Transmission)
}

func classifyAria2Transition(hasCur bool, prev, next *config.Config) (apiReloadKind, bool) {
	prevA, nextA := prev.Compat.Aria2, next.Compat.Aria2
	switch {
	case !nextA.Enabled && hasCur:
		return apiReloadDisable, true
	case nextA.Enabled && !hasCur:
		return apiReloadEnable, true
	case nextA.Enabled && hasCur:
		prefixDiff := prevA.PathPrefix != nextA.PathPrefix
		if !secretBoxEqual(prevA.Secret, nextA.Secret) ||
			prevA.AllowShutdown != nextA.AllowShutdown ||
			prev.Server.CORSAllowOrigin != next.Server.CORSAllowOrigin ||
			isIPv6Disabled(prev) != isIPv6Disabled(next) {
			return apiReloadUpdate, prefixDiff
		}
		return apiReloadNone, prefixDiff
	default:
		return apiReloadNone, false
	}
}

func classifyCompatTransition(
	hasCur bool, prevP, nextP config.CompatProtocolConfig, prev, next *config.Config, prefixAffectsRuntime bool,
) (apiReloadKind, bool) {
	switch {
	case !nextP.Enabled && hasCur:
		return apiReloadDisable, true
	case nextP.Enabled && !hasCur:
		return apiReloadEnable, true
	case nextP.Enabled && hasCur:
		prefixDiff := prevP.PathPrefix != nextP.PathPrefix
		if prevP.Username != nextP.Username || !secretBoxEqual(prevP.Password, nextP.Password) ||
			(prefixAffectsRuntime && prefixDiff) || prev.Server.CORSAllowOrigin != next.Server.CORSAllowOrigin {
			return apiReloadUpdate, prefixDiff
		}
		return apiReloadNone, prefixDiff
	default:
		return apiReloadNone, false
	}
}

func (r *configReloader) stageCompatReloadLocked(staged *stagedCompatReload, prev, next *config.Config) error {
	aria2Kind, aria2Mount := classifyAria2Transition(r.compat.deps.aria2Handler != nil, prev, next)
	staged.aria2Transition, staged.mountChanged = aria2Kind, aria2Mount
	if aria2Kind == apiReloadEnable {
		if r.compat.deps.buildAria2 == nil {
			return fmt.Errorf("%w: aria2 compat builder is not configured", config.ErrInvalidConfig)
		}
		h, err := r.compat.deps.buildAria2(next)
		if err != nil {
			return wrapEntryPreflightErr(err)
		}
		staged.nextAria2 = h
	}

	qbKind, qbMount := classifyCompatTransition(r.compat.deps.qbHandler != nil, prev.Compat.QBittorrent, next.Compat.QBittorrent, prev, next, true)
	staged.qbTransition, staged.mountChanged = qbKind, staged.mountChanged || qbMount
	if qbKind == apiReloadEnable {
		if r.compat.deps.buildQB == nil {
			return fmt.Errorf("%w: qbittorrent compat builder is not configured", config.ErrInvalidConfig)
		}
		h, err := r.compat.deps.buildQB(next)
		if err != nil {
			return wrapEntryPreflightErr(err)
		}
		staged.nextQB = h
	}

	trKind, trMount := classifyCompatTransition(r.compat.deps.trHandler != nil, prev.Compat.Transmission, next.Compat.Transmission, prev, next, false)
	staged.trTransition, staged.mountChanged = trKind, staged.mountChanged || trMount
	if trKind == apiReloadEnable {
		if r.compat.deps.buildTR == nil {
			return fmt.Errorf("%w: transmission compat builder is not configured", config.ErrInvalidConfig)
		}
		h, err := r.compat.deps.buildTR(next)
		if err != nil {
			return wrapEntryPreflightErr(err)
		}
		staged.nextTR = h
	}
	return nil
}

func (r *configReloader) applyCompatTransitionsLocked(
	staged *stagedCompatReload, prev, next *config.Config,
) ([]compatShutdownHandler, error) {
	if err := r.applyCompatUpdatesLocked(staged, prev, next); err != nil {
		return nil, err
	}

	nextAria2 := selectNextAria2Handler(staged.aria2Transition, r.compat.deps.aria2Handler, staged.nextAria2)
	nextQB := selectNextQBHandler(staged.qbTransition, r.compat.deps.qbHandler, staged.nextQB)
	nextTR := selectNextTRHandler(staged.trTransition, r.compat.deps.trHandler, staged.nextTR)

	if staged.mountChanged {
		if err := r.httpServer.UpdateCompatMounts(buildCompatMounts(next, nextAria2, nextQB, nextTR)); err != nil {
			r.rollbackCompatUpdatesLocked(staged, prev)
			return nil, err
		}
	}

	var retired []compatShutdownHandler
	switch staged.aria2Transition {
	case apiReloadEnable:
		r.compat.deps.aria2Handler, staged.nextAria2 = staged.nextAria2, nil
	case apiReloadDisable:
		if r.compat.deps.aria2Handler != nil {
			retired = append(retired, r.compat.deps.aria2Handler)
			r.compat.retired = append(r.compat.retired, r.compat.deps.aria2Handler)
			r.compat.deps.aria2Handler = nil
		}
	}
	switch staged.qbTransition {
	case apiReloadEnable:
		r.compat.deps.qbHandler, staged.nextQB = staged.nextQB, nil
	case apiReloadDisable:
		if r.compat.deps.qbHandler != nil {
			retired = append(retired, r.compat.deps.qbHandler)
			r.compat.retired = append(r.compat.retired, r.compat.deps.qbHandler)
			r.compat.deps.qbHandler = nil
		}
	}
	switch staged.trTransition {
	case apiReloadEnable:
		r.compat.deps.trHandler, staged.nextTR = staged.nextTR, nil
	case apiReloadDisable:
		if r.compat.deps.trHandler != nil {
			retired = append(retired, r.compat.deps.trHandler)
			r.compat.retired = append(r.compat.retired, r.compat.deps.trHandler)
			r.compat.deps.trHandler = nil
		}
	}
	return retired, nil
}

func selectNextAria2Handler(kind apiReloadKind, cur, staged *aria2rpc.Handler) *aria2rpc.Handler {
	switch kind {
	case apiReloadEnable:
		return staged
	case apiReloadDisable:
		return nil
	default:
		return cur
	}
}

func selectNextQBHandler(kind apiReloadKind, cur, staged *qbittorrent.Handler) *qbittorrent.Handler {
	switch kind {
	case apiReloadEnable:
		return staged
	case apiReloadDisable:
		return nil
	default:
		return cur
	}
}

func selectNextTRHandler(kind apiReloadKind, cur, staged *transmission.Handler) *transmission.Handler {
	switch kind {
	case apiReloadEnable:
		return staged
	case apiReloadDisable:
		return nil
	default:
		return cur
	}
}

func (r *configReloader) applyCompatUpdatesLocked(staged *stagedCompatReload, prev, next *config.Config) error {
	if staged.aria2Transition == apiReloadUpdate {
		if err := updateAria2HandlerRuntime(r.compat.deps.aria2Handler, prev, next); err != nil {
			return err
		}
	}
	if staged.qbTransition == apiReloadUpdate {
		if err := r.compat.deps.qbHandler.UpdateRuntime(makeQBRuntimeUpdate(next)); err != nil {
			if staged.aria2Transition == apiReloadUpdate {
				_ = updateAria2HandlerRuntime(r.compat.deps.aria2Handler, next, prev)
			}
			return err
		}
	}
	if staged.trTransition == apiReloadUpdate {
		if err := r.compat.deps.trHandler.UpdateRuntime(makeTRRuntimeUpdate(next)); err != nil {
			if staged.qbTransition == apiReloadUpdate {
				_ = r.compat.deps.qbHandler.UpdateRuntime(makeQBRuntimeUpdate(prev))
			}
			if staged.aria2Transition == apiReloadUpdate {
				_ = updateAria2HandlerRuntime(r.compat.deps.aria2Handler, next, prev)
			}
			return err
		}
	}
	return nil
}

func (r *configReloader) rollbackCompatUpdatesLocked(staged *stagedCompatReload, prev *config.Config) {
	if staged.trTransition == apiReloadUpdate && r.compat.deps.trHandler != nil {
		_ = r.compat.deps.trHandler.UpdateRuntime(makeTRRuntimeUpdate(prev))
	}
	if staged.qbTransition == apiReloadUpdate && r.compat.deps.qbHandler != nil {
		_ = r.compat.deps.qbHandler.UpdateRuntime(makeQBRuntimeUpdate(prev))
	}
	if staged.aria2Transition == apiReloadUpdate && r.compat.deps.aria2Handler != nil {
		_ = applyAria2FullRuntime(r.compat.deps.aria2Handler, prev)
	}
}

func updateAria2HandlerRuntime(h *aria2rpc.Handler, prev, next *config.Config) error {
	if err := h.UpdateRuntime(aria2rpc.RuntimeUpdate{
		CORSAllowOrigin: next.Server.CORSAllowOrigin,
		DisableIPv6:     isIPv6Disabled(next),
	}); err != nil {
		return err
	}
	if err := h.UpdateCredentials(aria2Credentials(next.Compat.Aria2)); err != nil {
		_ = h.UpdateRuntime(aria2rpc.RuntimeUpdate{
			CORSAllowOrigin: prev.Server.CORSAllowOrigin,
			DisableIPv6:     isIPv6Disabled(prev),
		})
		return err
	}
	if err := h.UpdateAllowShutdown(next.Compat.Aria2.AllowShutdown); err != nil {
		_ = h.UpdateCredentials(aria2Credentials(prev.Compat.Aria2))
		_ = h.UpdateRuntime(aria2rpc.RuntimeUpdate{
			CORSAllowOrigin: prev.Server.CORSAllowOrigin,
			DisableIPv6:     isIPv6Disabled(prev),
		})
		return err
	}
	return nil
}

func applyAria2FullRuntime(h *aria2rpc.Handler, cfg *config.Config) error {
	return errors.Join(
		h.UpdateRuntime(aria2rpc.RuntimeUpdate{
			CORSAllowOrigin: cfg.Server.CORSAllowOrigin,
			DisableIPv6:     isIPv6Disabled(cfg),
		}),
		h.UpdateCredentials(aria2Credentials(cfg.Compat.Aria2)),
		h.UpdateAllowShutdown(cfg.Compat.Aria2.AllowShutdown),
	)
}

func makeQBRuntimeUpdate(cfg *config.Config) qbittorrent.RuntimeUpdate {
	return qbittorrent.RuntimeUpdate{
		Credentials:     compatCredentials(cfg.Compat.QBittorrent),
		PathPrefix:      cfg.Compat.QBittorrent.PathPrefix,
		CORSAllowOrigin: cfg.Server.CORSAllowOrigin,
	}
}

func makeTRRuntimeUpdate(cfg *config.Config) transmission.RuntimeUpdate {
	return transmission.RuntimeUpdate{
		Credentials:     compatCredentials(cfg.Compat.Transmission),
		CORSAllowOrigin: cfg.Server.CORSAllowOrigin,
	}
}

func (r *configReloader) scheduleRetiredCompatDrain(retired []compatShutdownHandler) {
	for _, old := range retired {
		r.goDrainTask(func(nCtx context.Context) {
			defer r.removeRetiredCompat(old)
			graceCtx, cancel := context.WithTimeout(nCtx, apiShutdownGrace)
			defer cancel()
			_ = old.Shutdown(graceCtx)
		})
	}
}

// removeRetiredCompat avoids generic slices helpers because compat handlers hold secret.Box (secretguard).
func (r *configReloader) removeRetiredCompat(target compatShutdownHandler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, h := range r.compat.retired {
		if h == target {
			copy(r.compat.retired[i:], r.compat.retired[i+1:])
			last := len(r.compat.retired) - 1
			r.compat.retired[last] = nil
			r.compat.retired = r.compat.retired[:last]
			return
		}
	}
}

// takeCompatHandlersForShutdown ignores r.closed because LIFO closes config-reloader before entry-servers.
func (r *configReloader) takeCompatHandlersForShutdown() []compatShutdownHandler {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.valid {
		return nil
	}
	out := make([]compatShutdownHandler, 0, len(r.compat.retired)+3)
	if r.compat.deps.aria2Handler != nil {
		out, r.compat.deps.aria2Handler = append(out, r.compat.deps.aria2Handler), nil
	}
	if r.compat.deps.qbHandler != nil {
		out, r.compat.deps.qbHandler = append(out, r.compat.deps.qbHandler), nil
	}
	if r.compat.deps.trHandler != nil {
		out, r.compat.deps.trHandler = append(out, r.compat.deps.trHandler), nil
	}
	out, r.compat.retired = append(out, r.compat.retired...), nil
	return out
}

func shutdownTrackedCompatHandlers(
	ctx context.Context,
	ref *reloaderSlot,
	initialAria2 *aria2rpc.Handler,
	initialQB *qbittorrent.Handler,
	initialTR *transmission.Handler,
) error {
	if reloader := ref.load(); reloader != nil {
		var errs []error
		for _, h := range reloader.takeCompatHandlersForShutdown() {
			if h != nil {
				errs = append(errs, h.Shutdown(ctx))
			}
		}
		return errors.Join(errs...)
	}
	return shutdownCompatTriple(ctx, initialAria2, initialQB, initialTR)
}

func shutdownCompatTriple(
	ctx context.Context,
	aria2H *aria2rpc.Handler,
	qb *qbittorrent.Handler,
	tr *transmission.Handler,
) error {
	var errs []error
	if aria2H != nil {
		errs = append(errs, aria2H.Shutdown(ctx))
	}
	if qb != nil {
		errs = append(errs, qb.Shutdown(ctx))
	}
	if tr != nil {
		errs = append(errs, tr.Shutdown(ctx))
	}
	return errors.Join(errs...)
}
