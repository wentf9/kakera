package aria2rpc

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/wentf9/kakera/core/domain/secret"
)

type RuntimeUpdate struct {
	CORSAllowOrigin       string
	DisableIPv6           bool
	ReadOnlyGlobalOptions map[string]string
}

type serverRuntimeConfig struct {
	corsAllowOrigin       string
	disableIPv6           bool
	readOnlyGlobalOptions map[string]string
}

func normalizeCORSAllowOrigin(raw string) (string, error) {
	corsOrigin := strings.TrimSpace(raw)
	if strings.ContainsAny(corsOrigin, "\r\n\x00") {
		return "", fmt.Errorf("%w: CORSAllowOrigin contains control characters", ErrInvalidConfig)
	}
	return corsOrigin, nil
}

func (s *Server) runtimeConfig() serverRuntimeConfig {
	if cfg := s.runtimeCfg.Load(); cfg != nil {
		return *cfg
	}
	return serverRuntimeConfig{}
}

func (s *Server) corsOrigin() string {
	return s.runtimeConfig().corsAllowOrigin
}

func (s *Server) UpdateRuntime(upd RuntimeUpdate) error {
	if !s.IsValid() {
		return ErrServerInvalid
	}
	corsOrigin, err := normalizeCORSAllowOrigin(upd.CORSAllowOrigin)
	if err != nil {
		return err
	}
	readOnlyOpts, err := sanitizeReadOnlyGlobalOptions(upd.ReadOnlyGlobalOptions)
	if err != nil {
		return err
	}
	next := &serverRuntimeConfig{
		corsAllowOrigin:       corsOrigin,
		disableIPv6:           upd.DisableIPv6,
		readOnlyGlobalOptions: readOnlyOpts,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrServerClosed
	}
	s.runtimeCfg.Store(next)
	return nil
}

func (s *Server) currentSecret() (hasSecret bool, box secret.Box) {
	s.secretMu.RLock()
	hasSecret, box = s.hasSecret, s.secret
	s.secretMu.RUnlock()
	return hasSecret, box
}

// verifySecretWithHook runs onAuthSuccess under secretMu.RLock to prevent UpdateSecret interleaving; callback must be lock-free.
func (s *Server) verifySecretWithHook(candidate string, onAuthSuccess func()) (hasSecret, matched bool) {
	s.secretMu.RLock()
	defer s.secretMu.RUnlock()
	if !s.hasSecret {
		return false, false
	}
	if !s.secret.EqualString(candidate) {
		return true, false
	}
	if onAuthSuccess != nil {
		onAuthSuccess()
	}
	return true, true
}

func (s *Server) UpdateSecret(next secret.Box) error {
	if !s.IsValid() {
		return ErrServerInvalid
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrServerClosed
	}
	s.secretMu.Lock()
	old := s.secret
	if old.IsValid() == next.IsValid() && (!old.IsValid() || old.Equal(next)) {
		s.secretMu.Unlock()
		s.mu.Unlock()
		return nil
	}
	s.secret = next
	s.hasSecret = next.IsValid()
	authed := !next.IsValid()
	for c := range s.activeWS {
		c.authed.Store(authed)
	}
	addr := s.boundNetAddr
	s.secretMu.Unlock()
	s.mu.Unlock()

	if !next.IsValid() && addr != nil {
		s.warnIfNonLoopbackUnauthenticated(addr, false)
	}
	return nil
}

func (s *Server) SetNativeAPI(h http.Handler) {
	if !s.IsValid() {
		return
	}
	s.setSubHandler(&s.nativeAPI, h)
}

func (s *Server) SetWebUI(h http.Handler) {
	if !s.IsValid() {
		return
	}
	s.setSubHandler(&s.webUI, h)
}

func (s *Server) setSubHandler(slot *atomic.Pointer[http.Handler], h http.Handler) {
	if !s.IsValid() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if h == nil {
		slot.Store(nil)
		return
	}
	if s.closed {
		return
	}
	hp := h
	slot.Store(&hp)
}

func (s *Server) handleNativeAPI(w http.ResponseWriter, r *http.Request) {
	if hp := s.nativeAPI.Load(); hp != nil && *hp != nil {
		(*hp).ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

func (s *Server) handleWebUI(w http.ResponseWriter, r *http.Request) {
	if hp := s.webUI.Load(); hp != nil && *hp != nil {
		(*hp).ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}
