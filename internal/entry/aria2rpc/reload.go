package aria2rpc

import (
	"fmt"

	"github.com/wentf9/kakera/internal/entry/compat"
)

type RuntimeUpdate struct {
	CORSAllowOrigin string
	DisableIPv6     bool
}

type handlerRuntimeConfig struct {
	corsAllowOrigin string
	disableIPv6     bool
}

func normalizeCORSAllowOrigin(raw string) (string, error) {
	corsOrigin, err := compat.ValidateCORSAllowOrigin(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return corsOrigin, nil
}

func (h *Handler) runtimeConfig() handlerRuntimeConfig {
	if cfg := h.runtimeCfg.Load(); cfg != nil {
		return *cfg
	}
	return handlerRuntimeConfig{}
}

func (h *Handler) corsOrigin() string {
	return h.runtimeConfig().corsAllowOrigin
}

func (h *Handler) UpdateRuntime(upd RuntimeUpdate) error {
	if !h.IsValid() {
		return ErrHandlerInvalid
	}
	corsOrigin, err := normalizeCORSAllowOrigin(upd.CORSAllowOrigin)
	if err != nil {
		return err
	}
	next := &handlerRuntimeConfig{
		corsAllowOrigin: corsOrigin,
		disableIPv6:     upd.DisableIPv6,
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrHandlerClosed
	}
	h.runtimeCfg.Store(next)
	return nil
}

func (h *Handler) currentCreds() (authRequired bool, creds compat.Credentials) {
	h.credsMu.RLock()
	authRequired, creds = h.authRequired, h.creds
	h.credsMu.RUnlock()
	return authRequired, creds
}

// verifySecretWithHook runs onAuthSuccess under credsMu.RLock to prevent UpdateCredentials interleaving; callback must be lock-free.
func (h *Handler) verifySecretWithHook(candidate string, onAuthSuccess func()) (authRequired, matched bool) {
	h.credsMu.RLock()
	defer h.credsMu.RUnlock()
	if !h.authRequired {
		return false, false
	}
	if !h.creds.AuthRequired() || !h.creds.VerifySecret(candidate) {
		return true, false
	}
	if onAuthSuccess != nil {
		onAuthSuccess()
	}
	return true, true
}

func (h *Handler) UpdateCredentials(next compat.Credentials) error {
	if !h.IsValid() {
		return ErrHandlerInvalid
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrHandlerClosed
	}
	h.credsMu.Lock()
	defer h.credsMu.Unlock()
	nextReq := next.AuthRequired()
	if h.authRequired == nextReq && h.creds.Equal(next) {
		return nil
	}
	h.creds = next
	h.authRequired = nextReq
	authed := !nextReq
	for c := range h.activeWS {
		c.authed.Store(authed)
	}
	return nil
}

func (h *Handler) UpdateAllowShutdown(allow bool) error {
	if !h.IsValid() {
		return ErrHandlerInvalid
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return ErrHandlerClosed
	}
	h.allowShutdown.Store(allow)
	return nil
}

func (h *Handler) allowShutdownEnabled() bool {
	return h != nil && h.allowShutdown.Load()
}
