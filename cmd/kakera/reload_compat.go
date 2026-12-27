package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/entry/qbittorrent"
	"github.com/wentf9/kakera/internal/entry/transmission"
	"github.com/wentf9/kakera/internal/host/config"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
)

const compatTorrentFetchTimeout = 30 * time.Second

type (
	qbHandlerBuilder      func(cfg *config.Config) (*qbittorrent.Handler, error)
	trHandlerBuilder      func(cfg *config.Config) (*transmission.Handler, error)
	compatShutdownHandler interface{ Shutdown(context.Context) error }
	errSentinelMap        struct{ from, to error }

	compatReloaderDeps struct {
		qbHandler *qbittorrent.Handler
		trHandler *transmission.Handler
		buildQB   qbHandlerBuilder
		buildTR   trHandlerBuilder
	}
	compatReloaderState struct {
		deps    compatReloaderDeps
		retired []compatShutdownHandler
	}
	stagedCompatReload struct {
		qbTransition apiReloadKind
		trTransition apiReloadKind
		nextQB       *qbittorrent.Handler
		nextTR       *transmission.Handler
		mountChanged bool
	}
	compatWireResult struct {
		deps  compatReloaderDeps
		mount *aria2rpc.CompatMount
	}
)

func (s *stagedCompatReload) abort() {
	if s != nil {
		_ = shutdownCompatPair(context.Background(), s.nextQB, s.nextTR)
		s.nextQB, s.nextTR = nil, nil
	}
}

func wireInitialCompatHandlers(args engineWireArgs, eng *engine.Engine) (compatWireResult, error) {
	torrentFetcher := buildCompatTorrentFetcher(args.drivers.fetcher)
	diskSpace := buildCompatDiskSpaceFunc(args.sfs)
	btInfo := buildCompatBTRuntimeInfoFunc(args.drivers.protocols.btWrapper)
	logger := args.logger
	qbVer := qbittorrent.DefaultBuildVersion
	if v := strings.TrimSpace(buildVersion); v != "" && v != "dev" {
		qbVer = v
	}
	buildQB := func(cfg *config.Config) (*qbittorrent.Handler, error) {
		if cfg == nil || !cfg.Compat.QBittorrent.Enabled {
			return nil, nil
		}
		return qbittorrent.NewHandler(qbittorrent.Config{
			Engine: eng, Credentials: compatCredentials(cfg.Compat.QBittorrent, cfg.Server.RPCSecret),
			PathPrefix: cfg.Compat.QBittorrent.PathPrefix, CORSAllowOrigin: cfg.Server.CORSAllowOrigin,
			BuildVersion: qbVer, TorrentFetcher: torrentFetcher,
			DiskSpaceFunc: diskSpace, BTRuntimeInfoFunc: btInfo, Logger: logger,
		})
	}
	buildTR := func(cfg *config.Config) (*transmission.Handler, error) {
		if cfg == nil || !cfg.Compat.Transmission.Enabled {
			return nil, nil
		}
		return transmission.NewHandler(transmission.Config{
			Engine: eng, Credentials: compatCredentials(cfg.Compat.Transmission, cfg.Server.RPCSecret),
			CORSAllowOrigin: cfg.Server.CORSAllowOrigin, BuildVersion: transmission.DefaultBuildVersion,
			TorrentFetcher: torrentFetcher, DiskSpaceFunc: diskSpace, BTRuntimeInfoFunc: btInfo, Logger: logger,
		})
	}
	qbHandler, err := buildQB(args.cfg)
	if err != nil {
		return compatWireResult{}, fmt.Errorf("create qbittorrent compat handler: %w", err)
	}
	trHandler, err := buildTR(args.cfg)
	if err != nil {
		_ = shutdownCompatPair(context.Background(), qbHandler, nil)
		return compatWireResult{}, fmt.Errorf("create transmission compat handler: %w", err)
	}
	return compatWireResult{
		deps:  compatReloaderDeps{qbHandler: qbHandler, trHandler: trHandler, buildQB: buildQB, buildTR: buildTR},
		mount: buildCompatMount(args.cfg, qbHandler, trHandler),
	}, nil
}

func compatCredentials(proto config.CompatProtocolConfig, rpcSecret secret.Box) compat.Credentials {
	return compat.Credentials{Username: proto.Username, Password: proto.Password, FallbackSecret: rpcSecret}
}

func buildCompatMount(cfg *config.Config, qb *qbittorrent.Handler, tr *transmission.Handler) *aria2rpc.CompatMount {
	if cfg == nil || (qb == nil && tr == nil) {
		return nil
	}
	// Guard non-nil pointers so http.Handler never wraps a typed-nil compat handler.
	mount := &aria2rpc.CompatMount{}
	if qb != nil {
		mount.QBittorrentPrefix, mount.QBittorrent = cfg.Compat.QBittorrent.PathPrefix, qb
	}
	if tr != nil {
		mount.TransmissionPrefix, mount.Transmission = cfg.Compat.Transmission.PathPrefix, tr
	}
	return mount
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

func buildCompatDiskSpaceFunc(sfs *osfs.ScopedFS) compat.DiskSpaceFunc {
	if sfs == nil {
		return nil
	}
	mappings := []errSentinelMap{
		{ports.ErrNotFound, engine.ErrNotFound}, {ports.ErrInvalidArgument, engine.ErrInvalidPath},
		{ports.ErrFlavorMismatch, engine.ErrInvalidPath}, {ports.ErrInsufficientSpace, engine.ErrInsufficientSpace},
	}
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
	weak := func(p, n config.CompatProtocolConfig) bool {
		return n.Enabled && !compatCredentials(n, next.Server.RPCSecret).AuthRequired() &&
			(!p.Enabled || compatCredentials(p, prev.Server.RPCSecret).AuthRequired())
	}
	return weak(prev.Compat.QBittorrent, next.Compat.QBittorrent) || weak(prev.Compat.Transmission, next.Compat.Transmission)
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
			(prefixAffectsRuntime && prefixDiff) || prev.Server.CORSAllowOrigin != next.Server.CORSAllowOrigin ||
			!secretBoxEqual(prev.Server.RPCSecret, next.Server.RPCSecret) {
			return apiReloadUpdate, prefixDiff
		}
		return apiReloadNone, prefixDiff
	default:
		return apiReloadNone, false
	}
}

func (r *configReloader) stageCompatReloadLocked(staged *stagedCompatReload, prev, next *config.Config) error {
	qbKind, qbMount := classifyCompatTransition(r.compat.deps.qbHandler != nil, prev.Compat.QBittorrent, next.Compat.QBittorrent, prev, next, true)
	staged.qbTransition, staged.mountChanged = qbKind, qbMount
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
	var retired []compatShutdownHandler
	if staged.qbTransition == apiReloadEnable {
		r.compat.deps.qbHandler, staged.nextQB = staged.nextQB, nil
	} else if staged.qbTransition == apiReloadDisable && r.compat.deps.qbHandler != nil {
		retired, r.compat.retired, r.compat.deps.qbHandler = append(retired, r.compat.deps.qbHandler), append(r.compat.retired, r.compat.deps.qbHandler), nil
	}
	if staged.trTransition == apiReloadEnable {
		r.compat.deps.trHandler, staged.nextTR = staged.nextTR, nil
	} else if staged.trTransition == apiReloadDisable && r.compat.deps.trHandler != nil {
		retired, r.compat.retired, r.compat.deps.trHandler = append(retired, r.compat.deps.trHandler), append(r.compat.retired, r.compat.deps.trHandler), nil
	}
	if staged.mountChanged {
		r.rpcServer.SetCompat(buildCompatMount(next, r.compat.deps.qbHandler, r.compat.deps.trHandler))
	}
	return retired, nil
}

func (r *configReloader) applyCompatUpdatesLocked(staged *stagedCompatReload, prev, next *config.Config) error {
	mkQB := func(c *config.Config) qbittorrent.RuntimeUpdate {
		return qbittorrent.RuntimeUpdate{
			Credentials: compatCredentials(c.Compat.QBittorrent, c.Server.RPCSecret),
			PathPrefix:  c.Compat.QBittorrent.PathPrefix, CORSAllowOrigin: c.Server.CORSAllowOrigin,
		}
	}
	if staged.qbTransition == apiReloadUpdate {
		if err := r.compat.deps.qbHandler.UpdateRuntime(mkQB(next)); err != nil {
			return err
		}
	}
	if staged.trTransition == apiReloadUpdate {
		if err := r.compat.deps.trHandler.UpdateRuntime(transmission.RuntimeUpdate{
			Credentials: compatCredentials(next.Compat.Transmission, next.Server.RPCSecret), CORSAllowOrigin: next.Server.CORSAllowOrigin,
		}); err != nil {
			if staged.qbTransition == apiReloadUpdate {
				_ = r.compat.deps.qbHandler.UpdateRuntime(mkQB(prev))
			}
			return err
		}
	}
	return nil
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
	out := make([]compatShutdownHandler, 0, len(r.compat.retired)+2)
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
	ctx context.Context, ref *reloaderSlot, initialQB *qbittorrent.Handler, initialTR *transmission.Handler,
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
	return shutdownCompatPair(ctx, initialQB, initialTR)
}

func shutdownCompatPair(ctx context.Context, qb *qbittorrent.Handler, tr *transmission.Handler) error {
	var errs []error
	if qb != nil {
		errs = append(errs, qb.Shutdown(ctx))
	}
	if tr != nil {
		errs = append(errs, tr.Shutdown(ctx))
	}
	return errors.Join(errs...)
}

func parseBoundHost(raw string) (string, netip.Addr) {
	s := strings.TrimSpace(raw)
	if ap, err := netip.ParseAddrPort(s); err == nil {
		return "", ap.Addr().WithZone("").Unmap()
	}
	if strings.HasPrefix(s, "[") {
		if end := strings.IndexByte(s, ']'); end > 0 {
			s = s[1:end]
		}
	} else if idx := strings.LastIndexByte(s, ':'); idx >= 0 && !strings.Contains(s[:idx], ":") {
		s = s[:idx]
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		return "", addr.WithZone("").Unmap()
	}
	return s, netip.Addr{}
}

func unauthCompatNonLoopback(boundAddr string, cfg *config.Config) (bool, bool) {
	host, addr := parseBoundHost(boundAddr)
	if cfg == nil || (addr.IsValid() && addr.IsLoopback()) || strings.EqualFold(host, "localhost") {
		return false, false
	}
	return cfg.Compat.QBittorrent.Enabled && !compatCredentials(cfg.Compat.QBittorrent, cfg.Server.RPCSecret).AuthRequired(),
		cfg.Compat.Transmission.Enabled && !compatCredentials(cfg.Compat.Transmission, cfg.Server.RPCSecret).AuthRequired()
}

func warnUnauthCompatIfNonLoopback(logger *slog.Logger, boundAddr string, cfg *config.Config) {
	warnQB, warnTR := unauthCompatNonLoopback(boundAddr, cfg)
	emitUnauthCompatWarnings(logger, boundAddr, cfg, warnQB, warnTR)
}

func (r *configReloader) warnCompatUnauthAfterReloadLocked(
	prevAddr, nextAddr string, prev, next *config.Config, staged *stagedCompatReload,
) {
	prevQB, prevTR := unauthCompatNonLoopback(prevAddr, prev)
	nextQB, nextTR := unauthCompatNonLoopback(nextAddr, next)
	addrChanged := prevAddr != nextAddr
	emitUnauthCompatWarnings(r.logger, nextAddr, next,
		nextQB && (!prevQB || staged.qbTransition == apiReloadEnable || addrChanged),
		nextTR && (!prevTR || staged.trTransition == apiReloadEnable || addrChanged))
}

func emitUnauthCompatWarnings(logger *slog.Logger, boundAddr string, cfg *config.Config, warnQB, warnTR bool) {
	if logger == nil || cfg == nil {
		return
	}
	const msg = "compat endpoint enabled without authentication on non-loopback address"
	if warnQB {
		logger.Warn(msg, slog.String("protocol", "qbittorrent"), slog.String("addr", boundAddr), slog.String("path_prefix", cfg.Compat.QBittorrent.PathPrefix))
	}
	if warnTR {
		logger.Warn(msg, slog.String("protocol", "transmission"), slog.String("addr", boundAddr), slog.String("path_prefix", cfg.Compat.Transmission.PathPrefix))
	}
}
