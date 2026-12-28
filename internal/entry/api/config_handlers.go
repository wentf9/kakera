package api

import (
	"fmt"
	"net/http"
)

const defaultResetScope = "all"

func (h *Handler) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	if h.runtimeConfigStore == nil {
		writeEngineError(w, fmt.Errorf("%w: runtime config store is not configured", ErrNotConfigured))
		return
	}
	snap, err := h.runtimeConfigStore.GetConfig(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (h *Handler) handlePatchConfig(w http.ResponseWriter, r *http.Request, callerAuthenticated bool) {
	if h.runtimeConfigStore == nil {
		writeEngineError(w, fmt.Errorf("%w: runtime config store is not configured", ErrNotConfigured))
		return
	}
	var req PatchConfigRequest
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if len(req.Patch) == 0 {
		writeEngineError(w, fmt.Errorf("%w: patch must be a non-empty JSON object", ErrBadRequest))
		return
	}
	res, postWrite, err := h.runtimeConfigStore.PatchConfig(r.Context(), req.Patch, req.Temporary, callerAuthenticated)
	if postWrite != nil {
		defer func() {
			_ = http.NewResponseController(w).Flush()
			postWrite()
		}()
	}
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleResetConfig(w http.ResponseWriter, r *http.Request, callerAuthenticated bool) {
	if h.runtimeConfigStore == nil {
		writeEngineError(w, fmt.Errorf("%w: runtime config store is not configured", ErrNotConfigured))
		return
	}
	var req ResetConfigRequest
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if len(req.Keys) == 0 {
		writeEngineError(w, fmt.Errorf("%w: keys must be a non-empty array", ErrBadRequest))
		return
	}
	scope := req.Scope
	if scope == "" {
		scope = defaultResetScope
	}
	res, postWrite, err := h.runtimeConfigStore.ResetConfig(r.Context(), req.Keys, scope, callerAuthenticated)
	if postWrite != nil {
		defer func() {
			_ = http.NewResponseController(w).Flush()
			postWrite()
		}()
	}
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleReloadConfig(w http.ResponseWriter, r *http.Request, callerAuthenticated bool) {
	if h.runtimeConfigStore == nil {
		writeEngineError(w, fmt.Errorf("%w: runtime config store is not configured", ErrNotConfigured))
		return
	}
	var req ReloadConfigRequest
	if err := h.readOptionalStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	res, postWrite, err := h.runtimeConfigStore.ReloadConfig(r.Context(), req.Force, callerAuthenticated)
	if postWrite != nil {
		defer func() {
			_ = http.NewResponseController(w).Flush()
			postWrite()
		}()
	}
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
