package api

import (
	"bytes"
	jsonv2 "encoding/json/v2"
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

func (h *Handler) handlePatchConfig(w http.ResponseWriter, r *http.Request) {
	if h.runtimeConfigStore == nil {
		writeEngineError(w, fmt.Errorf("%w: runtime config store is not configured", ErrNotConfigured))
		return
	}
	body, err := h.readConfigBody(w, r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req PatchConfigRequest
	if err := decodeStrictConfigJSONObject(body, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if len(req.Patch) == 0 {
		writeEngineError(w, fmt.Errorf("%w: patch must be a non-empty JSON object", ErrBadRequest))
		return
	}
	res, postWrite, err := h.runtimeConfigStore.PatchConfig(r.Context(), req.Patch, req.Temporary)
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

func (h *Handler) handleResetConfig(w http.ResponseWriter, r *http.Request) {
	if h.runtimeConfigStore == nil {
		writeEngineError(w, fmt.Errorf("%w: runtime config store is not configured", ErrNotConfigured))
		return
	}
	body, err := h.readConfigBody(w, r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req ResetConfigRequest
	if err := decodeStrictConfigJSONObject(body, &req); err != nil {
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
	res, postWrite, err := h.runtimeConfigStore.ResetConfig(r.Context(), req.Keys, scope)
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

func (h *Handler) handleReloadConfig(w http.ResponseWriter, r *http.Request) {
	if h.runtimeConfigStore == nil {
		writeEngineError(w, fmt.Errorf("%w: runtime config store is not configured", ErrNotConfigured))
		return
	}
	body, err := h.readConfigBody(w, r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req ReloadConfigRequest
	if len(bytes.TrimSpace(body)) > 0 {
		if err := decodeStrictConfigJSONObject(body, &req); err != nil {
			writeEngineError(w, err)
			return
		}
	}
	res, postWrite, err := h.runtimeConfigStore.ReloadConfig(r.Context(), req.Force)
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

func (h *Handler) readConfigBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	return h.readBoundedBody(w, r)
}

func decodeStrictConfigJSONObject(body []byte, dst any) error {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("%w: invalid JSON request body", ErrBadRequest)
	}
	if err := jsonv2.Unmarshal(trimmed, dst, jsonv2.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("%w: invalid JSON request body", ErrBadRequest)
	}
	return nil
}
