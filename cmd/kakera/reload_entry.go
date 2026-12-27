package main

import (
	"context"
	"crypto/sha256"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/webui"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/sys"
)

const (
	tlsCertDigestKey = "tls_cert"
	tlsKeyDigestKey  = "tls_key"
)

type nativeAPIBuilder func(cfg *config.Config) (*api.Handler, error)

// reloaderSlot uses a mutex instead of atomic.Pointer[configReloader] because configReloader holds secret.Box (secretguard).
type reloaderSlot struct {
	mu sync.Mutex
	r  *configReloader
}

func (s *reloaderSlot) store(r *configReloader) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.r = r
	s.mu.Unlock()
}

func (s *reloaderSlot) load() *configReloader {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	r := s.r
	s.mu.Unlock()
	return r
}

type apiReloadKind uint8

const (
	apiReloadNone apiReloadKind = iota
	apiReloadEnable
	apiReloadDisable
	apiReloadUpdate
)

type stagedEntryReload struct {
	tlsChanged    bool
	tlsCleared    bool
	tlsCertDigest [32]byte
	tlsKeyDigest  [32]byte
	rebind        bool
	prepared      *aria2rpc.PreparedListener
	swapWebUI     bool
	nextUI        *webui.Handler
	nextUICloser  io.Closer
	apiTransition apiReloadKind
	nextAPI       *api.Handler
	compat        stagedCompatReload
}

func (s *stagedEntryReload) abort() {
	if s == nil {
		return
	}
	if s.prepared != nil {
		s.prepared.Abort()
		s.prepared = nil
	}
	if s.nextUICloser != nil {
		_ = s.nextUICloser.Close()
		s.nextUICloser = nil
		s.nextUI = nil
	}
	if s.nextAPI != nil {
		_ = s.nextAPI.Shutdown(context.Background())
		s.nextAPI = nil
	}
	s.compat.abort()
}

func isIPv6Disabled(cfg *config.Config) bool {
	return cfg != nil && cfg.Network.IPPreference == sys.IPPreferenceIPv4Only
}

func wrapEntryPreflightErr(err error) error {
	if err == nil ||
		errors.Is(err, config.ErrInvalidConfig) ||
		errors.Is(err, aria2rpc.ErrServerClosed) ||
		errors.Is(err, aria2rpc.ErrServerInvalid) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", config.ErrInvalidConfig, err)
}

func loadRPCTLSPEMWithDigests(
	sfs *osfs.ScopedFS,
	srvCfg config.ServerConfig,
) ([]byte, secret.Box, map[string][32]byte, error) {
	if srvCfg.TLSCert == "" && srvCfg.TLSKey == "" {
		return nil, secret.None(), nil, nil
	}
	certPEM, err := readScopedFile(sfs, srvCfg.TLSCert, tlsCertDigestKey)
	if err != nil {
		return nil, secret.None(), nil, wrapEntryPreflightErr(err)
	}
	keyBytes, err := readScopedFile(sfs, srvCfg.TLSKey, tlsKeyDigestKey)
	if err != nil {
		return nil, secret.None(), nil, wrapEntryPreflightErr(err)
	}
	digests := map[string][32]byte{
		tlsCertDigestKey: sha256.Sum256(certPEM),
		tlsKeyDigestKey:  sha256.Sum256(keyBytes),
	}
	return certPEM, secret.New(string(keyBytes)), digests, nil
}

func reconcileRuntimeCORSPatch(patch config.SparseLayer, nextRuntime *config.SparseLayer) error {
	hasOrigin := patch.Has("server.cors_allow_origin")
	hasAllowAll := patch.Has("server.allow_origin_all")
	if hasOrigin == hasAllowAll {
		return nil
	}
	if hasOrigin {
		nextRuntime.Delete("server.allow_origin_all")
		return nil
	}
	rawAllowAll, _ := patch.Get("server.allow_origin_all")
	var allowAll bool
	if err := jsonv2.Unmarshal(rawAllowAll, &allowAll); err != nil {
		return nil
	}
	if allowAll {
		nextRuntime.Delete("server.cors_allow_origin")
		return nil
	}
	if rawOrigin, ok := nextRuntime.Get("server.cors_allow_origin"); ok {
		var origin string
		if err := jsonv2.Unmarshal(rawOrigin, &origin); err == nil && strings.TrimSpace(origin) == "*" {
			return nextRuntime.Set("server.cors_allow_origin", jsontext.Value(`""`))
		}
	}
	return nil
}

func (r *configReloader) prepareEntryReloadLocked(
	ctx context.Context,
	next *config.Config,
	probeTLS bool,
) (_ *stagedEntryReload, retErr error) {
	if r.rpcServer == nil {
		return nil, nil
	}
	prev := r.active.Config
	staged := &stagedEntryReload{}
	defer func() {
		if retErr != nil {
			staged.abort()
		}
	}()

	certPEM, keyPEM, err := r.stageTLSReloadLocked(staged, prev.Server, next.Server, probeTLS)
	if err != nil {
		return nil, err
	}
	if err := r.stageWebUIReloadLocked(staged, prev.WebUI, next.WebUI); err != nil {
		return nil, err
	}
	if err := r.stageAPIReloadLocked(staged, prev, next); err != nil {
		return nil, err
	}
	if err := r.stageCompatReloadLocked(&staged.compat, prev, next); err != nil {
		return nil, err
	}
	if !slices.Equal(prev.Proxy.NoProxy, next.Proxy.NoProxy) {
		if normalized := sys.NormalizeNoProxyEntries(next.Proxy.NoProxy); len(normalized) > 0 {
			joined := strings.Join(normalized, ",")
			if len(joined) > aria2rpc.MaxReadOnlyGlobalOptionValueLen {
				return nil, fmt.Errorf(
					"%w: proxy.no_proxy exceeds maximum RPC read-only option length (%d bytes)",
					config.ErrInvalidConfig, aria2rpc.MaxReadOnlyGlobalOptionValueLen,
				)
			}
		}
	}

	prevAddr := formatListenAddr(prev.Server.ListenAddr, prev.Server.ListenPort)
	nextAddr := formatListenAddr(next.Server.ListenAddr, next.Server.ListenPort)
	staged.rebind = prevAddr != nextAddr
	if staged.tlsChanged || staged.rebind {
		if !staged.tlsChanged {
			certPEM = nil
			keyPEM = secret.None()
		}
		prep, prepErr := r.rpcServer.PrepareListener(ctx, nextAddr, staged.tlsChanged, certPEM, keyPEM, staged.rebind)
		if prepErr != nil {
			return nil, wrapEntryPreflightErr(prepErr)
		}
		staged.prepared = prep
	}
	return staged, nil
}

func (r *configReloader) stageTLSReloadLocked(
	staged *stagedEntryReload,
	prev, next config.ServerConfig,
	probeTLS bool,
) ([]byte, secret.Box, error) {
	prevHasTLS := prev.TLSCert != "" || prev.TLSKey != ""
	nextHasTLS := next.TLSCert != "" || next.TLSKey != ""
	pathChanged := prev.TLSCert != next.TLSCert || prev.TLSKey != next.TLSKey
	if !nextHasTLS {
		if prevHasTLS {
			staged.tlsChanged = true
			staged.tlsCleared = true
		}
		return nil, secret.None(), nil
	}
	if !pathChanged && !probeTLS {
		return nil, secret.None(), nil
	}
	certPEM, keyPEM, digests, err := loadRPCTLSPEMWithDigests(r.sfs, next)
	if err != nil {
		return nil, secret.None(), err
	}
	prevCert, okCert := r.fileDigests[tlsCertDigestKey]
	prevKey, okKey := r.fileDigests[tlsKeyDigestKey]
	if pathChanged || !prevHasTLS || !okCert || !okKey || prevCert != digests[tlsCertDigestKey] || prevKey != digests[tlsKeyDigestKey] {
		staged.tlsChanged = true
		staged.tlsCertDigest = digests[tlsCertDigestKey]
		staged.tlsKeyDigest = digests[tlsKeyDigestKey]
		return certPEM, keyPEM, nil
	}
	return nil, secret.None(), nil
}

func (r *configReloader) stageWebUIReloadLocked(staged *stagedEntryReload, prev, next config.WebUIConfig) error {
	if r.uiHandler == nil || prev == next || (!prev.Enabled && !next.Enabled) {
		return nil
	}
	staged.swapWebUI = true
	if !next.Enabled {
		return nil
	}
	h, closer, err := buildWebUIHandler(next)
	if err != nil {
		return wrapEntryPreflightErr(err)
	}
	staged.nextUI = h
	staged.nextUICloser = closer
	return nil
}

func (r *configReloader) stageAPIReloadLocked(staged *stagedEntryReload, prev, next *config.Config) error {
	curAPI := r.apiHandler
	switch {
	case !next.API.Enabled && curAPI != nil:
		staged.apiTransition = apiReloadDisable
	case next.API.Enabled && curAPI == nil:
		if r.buildAPI == nil {
			return fmt.Errorf("%w: native api builder is not configured", config.ErrInvalidConfig)
		}
		h, err := r.buildAPI(next)
		if err != nil {
			return wrapEntryPreflightErr(err)
		}
		staged.apiTransition = apiReloadEnable
		staged.nextAPI = h
	case next.API.Enabled && curAPI != nil:
		if prev.API != next.API ||
			prev.Server.CORSAllowOrigin != next.Server.CORSAllowOrigin ||
			!secretBoxEqual(prev.Server.RPCSecret, next.Server.RPCSecret) {
			staged.apiTransition = apiReloadUpdate
		}
	}
	return nil
}

func (r *configReloader) commitEntryReloadLocked(
	staged *stagedEntryReload,
	next *config.Config,
) (postWrite func(), tlsReloaded bool, err error) {
	if r.rpcServer == nil || staged == nil {
		return nil, false, nil
	}
	defer func() {
		if err != nil {
			staged.abort()
		}
	}()

	prev := r.active.Config
	clearingAuth := (prev.Server.RPCSecret.IsValid() && !next.Server.RPCSecret.IsValid()) || compatAuthWeakened(prev, next)
	var boundAddr string
	var drainOld func()
	if clearingAuth {
		if boundAddr, drainOld, err = commitPreparedListener(staged.prepared); err != nil {
			return nil, false, err
		}
	}
	oldAPI, nextReadOnly, runtimeChanged, mutErr := r.applyEntryMutationsLocked(staged, prev, next)
	if mutErr != nil {
		return nil, false, mutErr
	}
	retiredCompat, compatErr := r.applyCompatTransitionsLocked(&staged.compat, prev, next)
	if compatErr != nil {
		return nil, false, compatErr
	}
	if !clearingAuth {
		if boundAddr, drainOld, err = commitPreparedListener(staged.prepared); err != nil {
			return nil, false, err
		}
	}

	prevBoundAddr := r.boundAddr
	if staged.prepared != nil && boundAddr != "" {
		r.boundAddr = boundAddr
	}
	r.warnCompatUnauthAfterReloadLocked(prevBoundAddr, r.boundAddr, prev, next, &staged.compat)
	if runtimeChanged {
		r.rpcDisableIPv6 = isIPv6Disabled(next)
		r.rpcReadOnlyOpts = nextReadOnly
	}
	r.updateTLSDigestsLocked(staged)
	return r.buildPostWrite(drainOld, oldAPI, retiredCompat), staged.tlsChanged, nil
}

func commitPreparedListener(prep *aria2rpc.PreparedListener) (string, func(), error) {
	if prep == nil {
		return "", nil, nil
	}
	return prep.Commit()
}

func (r *configReloader) applyEntryMutationsLocked(
	staged *stagedEntryReload,
	prev, next *config.Config,
) (*api.Handler, map[string]string, bool, error) {
	if !secretBoxEqual(prev.Server.RPCSecret, next.Server.RPCSecret) {
		if err := r.rpcServer.UpdateSecret(next.Server.RPCSecret); err != nil {
			return nil, nil, false, err
		}
	}
	nextDisableIPv6 := isIPv6Disabled(next)
	nextReadOnly := r.nextRPCReadOnlyOptsLocked(prev, next)
	runtimeChanged := prev.Server.CORSAllowOrigin != next.Server.CORSAllowOrigin ||
		nextDisableIPv6 != r.rpcDisableIPv6 ||
		!maps.Equal(r.rpcReadOnlyOpts, nextReadOnly)
	if runtimeChanged {
		if err := r.rpcServer.UpdateRuntime(aria2rpc.RuntimeUpdate{
			CORSAllowOrigin:       next.Server.CORSAllowOrigin,
			DisableIPv6:           nextDisableIPv6,
			ReadOnlyGlobalOptions: maps.Clone(nextReadOnly),
		}); err != nil {
			return nil, nil, false, err
		}
	}
	oldAPI, err := r.applyAPITransitionLocked(staged, next)
	if err != nil {
		return nil, nil, false, err
	}
	if staged.swapWebUI && r.uiHandler != nil {
		r.uiHandler.Swap(staged.nextUI, staged.nextUICloser)
		staged.nextUI = nil
		staged.nextUICloser = nil
	}
	return oldAPI, nextReadOnly, runtimeChanged, nil
}

func (r *configReloader) applyAPITransitionLocked(staged *stagedEntryReload, next *config.Config) (*api.Handler, error) {
	switch staged.apiTransition {
	case apiReloadEnable:
		nextAPI := staged.nextAPI
		staged.nextAPI = nil
		if nextAPI != nil {
			r.rpcServer.SetNativeAPI(nextAPI)
		}
		r.apiHandler = nextAPI
		return nil, nil
	case apiReloadDisable:
		oldAPI := r.apiHandler
		// Pass untyped nil so http.Handler never wraps typed-nil (*api.Handler)(nil).
		r.rpcServer.SetNativeAPI(nil)
		r.apiHandler = nil
		if oldAPI != nil {
			r.retiredAPIs = append(r.retiredAPIs, oldAPI)
		}
		return oldAPI, nil
	case apiReloadUpdate:
		err := r.apiHandler.UpdateRuntime(api.RuntimeUpdate{
			CORSAllowOrigin: next.Server.CORSAllowOrigin,
			EnableMetrics:   next.API.EnableMetrics,
			EnablePprof:     next.API.EnablePprof,
			Secret:          next.Server.RPCSecret,
		})
		return nil, err
	default:
		return nil, nil
	}
}

func (r *configReloader) updateTLSDigestsLocked(staged *stagedEntryReload) {
	if staged.tlsCleared {
		delete(r.fileDigests, tlsCertDigestKey)
		delete(r.fileDigests, tlsKeyDigestKey)
		return
	}
	if staged.tlsChanged {
		if r.fileDigests == nil {
			r.fileDigests = make(map[string][32]byte, 2)
		}
		r.fileDigests[tlsCertDigestKey] = staged.tlsCertDigest
		r.fileDigests[tlsKeyDigestKey] = staged.tlsKeyDigest
	}
}

func (r *configReloader) nextRPCReadOnlyOptsLocked(prev, next *config.Config) map[string]string {
	logChanged := prev.Log.Level != next.Log.Level
	noProxyChanged := !slices.Equal(prev.Proxy.NoProxy, next.Proxy.NoProxy)
	if !logChanged && !noProxyChanged && r.btWrapper == nil {
		return r.rpcReadOnlyOpts
	}
	cp := maps.Clone(r.rpcReadOnlyOpts)
	if logChanged {
		if lvl, ok := mapAria2LogLevel(next.Log.Level); ok {
			if cp == nil {
				cp = make(map[string]string, 2)
			}
			cp["log-level"] = lvl
		} else {
			delete(cp, "log-level")
		}
	}
	if noProxyChanged {
		if normalized := sys.NormalizeNoProxyEntries(next.Proxy.NoProxy); len(normalized) > 0 {
			if cp == nil {
				cp = make(map[string]string, 1)
			}
			cp["no-proxy"] = strings.Join(normalized, ",")
		} else {
			delete(cp, "no-proxy")
		}
	}
	if r.btWrapper != nil {
		cp = r.syncBTReadOnlyOptsLocked(cp)
	}
	if len(cp) == 0 {
		return nil
	}
	return cp
}

func (r *configReloader) syncBTReadOnlyOptsLocked(opts map[string]string) map[string]string {
	if btCfg, btEnabled := r.btWrapper.EffectiveClientConfig(); btEnabled {
		if opts == nil {
			opts = make(map[string]string, 6)
		}
		applyBTReadOnlyGlobalOptions(opts, btCfg)
		return opts
	}
	deleteBTReadOnlyGlobalOptions(opts)
	return opts
}

func (r *configReloader) refreshBTReadOnlyOptions() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refreshBTReadOnlyOptionsLocked()
}

func (r *configReloader) refreshBTReadOnlyOptionsLocked() {
	if !r.valid || r.closed || r.rpcServer == nil || r.btWrapper == nil || r.active.Config == nil {
		return
	}
	nextOpts := r.syncBTReadOnlyOptsLocked(maps.Clone(r.rpcReadOnlyOpts))
	if len(nextOpts) == 0 {
		nextOpts = nil
	}
	if maps.Equal(r.rpcReadOnlyOpts, nextOpts) {
		return
	}
	if err := r.rpcServer.UpdateRuntime(aria2rpc.RuntimeUpdate{
		CORSAllowOrigin:       r.active.Config.Server.CORSAllowOrigin,
		DisableIPv6:           r.rpcDisableIPv6,
		ReadOnlyGlobalOptions: maps.Clone(nextOpts),
	}); err != nil {
		if r.logger != nil {
			r.logger.Warn("refresh bt read-only rpc options failed", slog.String("error", redact.Error(err)))
		}
		return
	}
	r.rpcReadOnlyOpts = nextOpts
}

func (r *configReloader) buildPostWrite(
	drainOld func(),
	oldAPI *api.Handler,
	retiredCompat []compatShutdownHandler,
) func() {
	if drainOld == nil && oldAPI == nil && len(retiredCompat) == 0 {
		return nil
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			if drainOld != nil {
				drainOld()
			}
			if oldAPI != nil {
				r.scheduleRetiredAPIDrain(oldAPI)
			}
			if len(retiredCompat) > 0 {
				r.scheduleRetiredCompatDrain(retiredCompat)
			}
		})
	}
}

func (r *configReloader) goDrainTask(fn func(context.Context)) {
	if r == nil || fn == nil {
		return
	}
	r.drainMu.Lock()
	if r.drainClosed || r.drainNursery == nil {
		r.drainMu.Unlock()
		return
	}
	_ = r.drainNursery.Go(func(ctx context.Context) error {
		fn(ctx)
		return nil
	})
	r.drainMu.Unlock()
}

func (r *configReloader) scheduleRetiredAPIDrain(oldAPI *api.Handler) {
	r.goDrainTask(func(nCtx context.Context) {
		defer r.removeRetiredAPI(oldAPI)
		graceCtx, cancel := context.WithTimeout(nCtx, apiShutdownGrace)
		defer cancel()
		_ = oldAPI.Shutdown(graceCtx)
	})
}

func (r *configReloader) scheduleBTClientActivated() {
	r.goDrainTask(func(context.Context) {
		r.refreshBTReadOnlyOptions()
	})
}

func (r *configReloader) scheduleBTIdleRetire() {
	r.goDrainTask(func(nCtx context.Context) {
		r.retireBTIfIdle(nCtx)
	})
}

func (r *configReloader) retireBTIfIdle(ctx context.Context) {
	r.mu.Lock()
	if !r.valid || r.closed || r.btWrapper == nil {
		r.mu.Unlock()
		return
	}
	btWrap := r.btWrapper
	r.mu.Unlock()
	retireCtx, cancel := context.WithTimeout(ctx, btWrapperCloseTimeout)
	defer cancel()
	_ = btWrap.RetireIfIdle(retireCtx)
}

// removeRetiredAPI avoids generic slices helpers because api.Handler holds secret.Box (secretguard).
func (r *configReloader) removeRetiredAPI(target *api.Handler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, h := range r.retiredAPIs {
		if h == target {
			copy(r.retiredAPIs[i:], r.retiredAPIs[i+1:])
			r.retiredAPIs[len(r.retiredAPIs)-1] = nil
			r.retiredAPIs = r.retiredAPIs[:len(r.retiredAPIs)-1]
			return
		}
	}
}

// takeAPIHandlersForShutdown ignores r.closed because LIFO closes config-reloader before entry-servers.
func (r *configReloader) takeAPIHandlersForShutdown() []*api.Handler {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.valid {
		return nil
	}
	var out []*api.Handler
	if r.apiHandler != nil {
		out = append(out, r.apiHandler)
		r.apiHandler = nil
	}
	for _, h := range r.retiredAPIs {
		if h != nil {
			out = append(out, h)
		}
	}
	r.retiredAPIs = nil
	return out
}

func shutdownTrackedAPIHandlers(ctx context.Context, ref *reloaderSlot, initial *api.Handler) error {
	if reloader := ref.load(); reloader != nil {
		handlers := reloader.takeAPIHandlersForShutdown()
		var errs []error
		for _, h := range handlers {
			if err := h.Shutdown(ctx); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	if initial != nil {
		return initial.Shutdown(ctx)
	}
	return nil
}

func (r *configReloader) rollbackDBLocked(ctx context.Context, prevDBEncoded map[string]string, cause error) error {
	rbCtx, rbCancel := context.WithTimeout(context.WithoutCancel(ctx), dbRollbackTimeout)
	rbErr := r.store.SaveRuntimeConfig(rbCtx, prevDBEncoded, r.clk.Now())
	rbCancel()
	if rbErr != nil {
		return errors.Join(cause, fmt.Errorf("rollback runtime_config: %w", rbErr))
	}
	return cause
}
