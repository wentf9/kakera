package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/httpserver"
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
	prepared      *httpserver.PreparedListener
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
		errors.Is(err, httpserver.ErrServerClosed) ||
		errors.Is(err, httpserver.ErrServerInvalid) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %w", config.ErrInvalidConfig, err)
}

func loadServerTLSPEMWithDigests(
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

func (r *configReloader) prepareEntryReloadLocked(
	ctx context.Context,
	next *config.Config,
	probeTLS bool,
) (_ *stagedEntryReload, retErr error) {
	if r.httpServer == nil {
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

	prevAddr := formatListenAddr(prev.Server.ListenAddr, prev.Server.ListenPort)
	nextAddr := formatListenAddr(next.Server.ListenAddr, next.Server.ListenPort)
	staged.rebind = prevAddr != nextAddr
	if staged.tlsChanged || staged.rebind {
		if !staged.tlsChanged {
			certPEM = nil
			keyPEM = secret.None()
		}
		prep, prepErr := r.httpServer.PrepareListener(ctx, nextAddr, staged.tlsChanged, certPEM, keyPEM, staged.rebind)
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
	certPEM, keyPEM, digests, err := loadServerTLSPEMWithDigests(r.sfs, next)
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
			!secretBoxEqual(prev.Server.Secret, next.Server.Secret) {
			staged.apiTransition = apiReloadUpdate
		}
	}
	return nil
}

func (r *configReloader) commitEntryReloadLocked(
	staged *stagedEntryReload,
	next *config.Config,
) (postWrite func(), tlsReloaded bool, err error) {
	if r.httpServer == nil || staged == nil {
		return nil, false, nil
	}
	defer func() {
		if err != nil {
			staged.abort()
		}
	}()

	prev := r.active.Config
	clearingAuth := (prev.Server.Secret.IsValid() && !next.Server.Secret.IsValid()) || compatAuthWeakened(prev, next)
	var boundAddr string
	var drainOld func()
	if clearingAuth {
		if boundAddr, drainOld, err = commitPreparedListener(staged.prepared); err != nil {
			return nil, false, err
		}
	}
	httpUpdated, err := r.applyHTTPServerRuntimeLocked(prev, next)
	if err != nil {
		return nil, false, err
	}
	if err := r.applyAPIRuntimeUpdateLocked(staged.apiTransition, prev, next, httpUpdated); err != nil {
		return nil, false, err
	}
	prevCompat := r.compat.deps
	retiredCompat, compatErr := r.applyCompatTransitionsLocked(&staged.compat, prev, next)
	if compatErr != nil {
		r.rollbackHTTPAndAPIRuntimeLocked(staged.apiTransition, prev, httpUpdated)
		return nil, false, compatErr
	}
	oldAPI := r.commitAPISwapLocked(staged)
	if !clearingAuth {
		if boundAddr, drainOld, err = commitPreparedListener(staged.prepared); err != nil {
			r.rollbackAPISwapLocked(staged, oldAPI)
			r.rollbackCompatTransitionsLocked(&staged.compat, prev, prevCompat)
			r.rollbackHTTPAndAPIRuntimeLocked(staged.apiTransition, prev, httpUpdated)
			return nil, false, err
		}
	}
	if staged.swapWebUI && r.uiHandler != nil {
		r.uiHandler.Swap(staged.nextUI, staged.nextUICloser)
		staged.nextUI = nil
		staged.nextUICloser = nil
	}

	if staged.prepared != nil && boundAddr != "" {
		r.boundAddr = boundAddr
	}
	r.updateTLSDigestsLocked(staged)
	return r.buildPostWrite(drainOld, oldAPI, retiredCompat), staged.tlsChanged, nil
}

func (r *configReloader) applyAPIRuntimeUpdateLocked(
	apiTransition apiReloadKind,
	prev, next *config.Config,
	httpUpdated bool,
) error {
	if apiTransition != apiReloadUpdate {
		return nil
	}
	if err := r.apiHandler.UpdateRuntime(api.RuntimeUpdate{
		CORSAllowOrigin: next.Server.CORSAllowOrigin,
		EnableMetrics:   next.API.EnableMetrics,
		EnablePprof:     next.API.EnablePprof,
		Secret:          next.Server.Secret,
	}); err != nil {
		if httpUpdated {
			_ = r.httpServer.UpdateRuntime(httpserver.RuntimeUpdate{
				CORSAllowOrigin: prev.Server.CORSAllowOrigin,
				EnableMetrics:   prev.API.EnableMetrics,
				EnablePprof:     prev.API.EnablePprof,
			})
		}
		return err
	}
	return nil
}

func (r *configReloader) rollbackHTTPAndAPIRuntimeLocked(
	apiTransition apiReloadKind,
	prev *config.Config,
	httpUpdated bool,
) {
	if apiTransition == apiReloadUpdate && r.apiHandler != nil {
		_ = r.apiHandler.UpdateRuntime(api.RuntimeUpdate{
			CORSAllowOrigin: prev.Server.CORSAllowOrigin,
			EnableMetrics:   prev.API.EnableMetrics,
			EnablePprof:     prev.API.EnablePprof,
			Secret:          prev.Server.Secret,
		})
	}
	if httpUpdated {
		_ = r.httpServer.UpdateRuntime(httpserver.RuntimeUpdate{
			CORSAllowOrigin: prev.Server.CORSAllowOrigin,
			EnableMetrics:   prev.API.EnableMetrics,
			EnablePprof:     prev.API.EnablePprof,
		})
	}
}

func (r *configReloader) applyHTTPServerRuntimeLocked(prev, next *config.Config) (bool, error) {
	if prev.Server.CORSAllowOrigin == next.Server.CORSAllowOrigin &&
		prev.API.EnableMetrics == next.API.EnableMetrics &&
		prev.API.EnablePprof == next.API.EnablePprof {
		return false, nil
	}
	if err := r.httpServer.UpdateRuntime(httpserver.RuntimeUpdate{
		CORSAllowOrigin: next.Server.CORSAllowOrigin,
		EnableMetrics:   next.API.EnableMetrics,
		EnablePprof:     next.API.EnablePprof,
	}); err != nil {
		return false, err
	}
	return true, nil
}

func commitPreparedListener(prep *httpserver.PreparedListener) (string, func(), error) {
	if prep == nil {
		return "", nil, nil
	}
	return prep.Commit()
}

func (r *configReloader) commitAPISwapLocked(staged *stagedEntryReload) *api.Handler {
	switch staged.apiTransition {
	case apiReloadEnable:
		nextAPI := staged.nextAPI
		staged.nextAPI = nil
		if nextAPI != nil {
			r.httpServer.SetNativeAPI(nextAPI)
		}
		r.apiHandler = nextAPI
		return nil
	case apiReloadDisable:
		oldAPI := r.apiHandler
		// Pass untyped nil so http.Handler never wraps typed-nil (*api.Handler)(nil).
		r.httpServer.SetNativeAPI(nil)
		r.apiHandler = nil
		if oldAPI != nil {
			r.retiredAPIs = append(r.retiredAPIs, oldAPI)
		}
		return oldAPI
	default:
		return nil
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

func (r *configReloader) rollbackAPISwapLocked(staged *stagedEntryReload, oldAPI *api.Handler) {
	switch staged.apiTransition {
	case apiReloadEnable:
		r.httpServer.SetNativeAPI(nil)
		staged.nextAPI = r.apiHandler
		r.apiHandler = nil
	case apiReloadDisable:
		if oldAPI != nil {
			r.removeRetiredAPILocked(oldAPI)
			r.apiHandler = oldAPI
			r.httpServer.SetNativeAPI(oldAPI)
		}
	}
}

func (r *configReloader) rollbackCompatTransitionsLocked(
	staged *stagedCompatReload,
	prev *config.Config,
	prevDeps compatReloaderDeps,
) {
	switch staged.aria2Transition {
	case apiReloadEnable:
		staged.nextAria2 = r.compat.deps.aria2Handler
		r.compat.deps.aria2Handler = nil
	case apiReloadDisable:
		if prevDeps.aria2Handler != nil {
			r.removeRetiredCompatLocked(prevDeps.aria2Handler)
			r.compat.deps.aria2Handler = prevDeps.aria2Handler
		}
	}
	switch staged.qbTransition {
	case apiReloadEnable:
		staged.nextQB = r.compat.deps.qbHandler
		r.compat.deps.qbHandler = nil
	case apiReloadDisable:
		if prevDeps.qbHandler != nil {
			r.removeRetiredCompatLocked(prevDeps.qbHandler)
			r.compat.deps.qbHandler = prevDeps.qbHandler
		}
	}
	switch staged.trTransition {
	case apiReloadEnable:
		staged.nextTR = r.compat.deps.trHandler
		r.compat.deps.trHandler = nil
	case apiReloadDisable:
		if prevDeps.trHandler != nil {
			r.removeRetiredCompatLocked(prevDeps.trHandler)
			r.compat.deps.trHandler = prevDeps.trHandler
		}
	}
	r.rollbackCompatUpdatesLocked(staged, prev)
	if staged.mountChanged {
		_ = r.httpServer.UpdateCompatMounts(buildCompatMounts(
			prev,
			r.compat.deps.aria2Handler,
			r.compat.deps.qbHandler,
			r.compat.deps.trHandler,
		))
	}
}

// removeRetiredAPI avoids generic slices helpers because api.Handler holds secret.Box (secretguard).
func (r *configReloader) removeRetiredAPI(target *api.Handler) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeRetiredAPILocked(target)
}

func (r *configReloader) removeRetiredAPILocked(target *api.Handler) {
	for i, h := range r.retiredAPIs {
		if h == target {
			copy(r.retiredAPIs[i:], r.retiredAPIs[i+1:])
			r.retiredAPIs[len(r.retiredAPIs)-1] = nil
			r.retiredAPIs = r.retiredAPIs[:len(r.retiredAPIs)-1]
			return
		}
	}
}

// removeRetiredCompatLocked avoids generic slices helpers because compat handlers hold secret.Box (secretguard).
func (r *configReloader) removeRetiredCompatLocked(target compatShutdownHandler) {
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
