package api

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
)

func (h *Handler) handleListTasks(w http.ResponseWriter, r *http.Request) {
	filter, err := parseTaskFilterQuery(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	res, err := h.backend.SearchTasks(r.Context(), filter)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	items := make([]TaskDTO, len(res.Items))
	for i, t := range res.Items {
		items[i] = mapTaskToDTO(t)
	}
	writeJSON(w, http.StatusOK, TaskListResponse{
		Total: res.Total,
		Items: items,
	})
}

func (h *Handler) handleAddTask(w http.ResponseWriter, r *http.Request) {
	var req AddTaskRequest
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if len(req.URIs) == 0 {
		writeEngineError(w, fmt.Errorf("%w: uris must not be empty", engine.ErrInvalidURI))
		return
	}
	if err := validateTaskOptions(&req.Options); err != nil {
		writeEngineError(w, err)
		return
	}
	posOpt, err := decodeOptionalPosition(req.Position)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	catOpt, tags, err := parseOptionalCategoryAndTags(req.Category, req.Tags)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	t, err := h.backend.AddURI(r.Context(), engine.AddURIRequest{
		URIs:     req.URIs,
		Options:  req.Options,
		Category: catOpt,
		Tags:     tags,
		Position: posOpt,
		Paused:   req.Paused,
	})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, mapTaskToDTO(t))
}

func (h *Handler) handleAddTorrent(w http.ResponseWriter, r *http.Request) {
	var req AddTorrentRequest
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	metaBlob, err := h.decodeTorrentBase64(req.TorrentBase64)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := validateTaskOptions(&req.Options); err != nil {
		writeEngineError(w, err)
		return
	}
	posOpt, err := decodeOptionalPosition(req.Position)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	catOpt, tags, err := parseOptionalCategoryAndTags(req.Category, req.Tags)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	t, err := h.backend.AddTorrent(r.Context(), engine.AddTorrentRequest{
		MetaBlob: metaBlob,
		URIs:     req.URIs,
		Options:  req.Options,
		Category: catOpt,
		Tags:     tags,
		Position: posOpt,
		Paused:   req.Paused,
	})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, mapTaskToDTO(t))
}

func (h *Handler) handleGetTask(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	t, err := h.backend.GetTask(r.Context(), id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(t))
}

func (h *Handler) handleGetTaskOptions(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	ctx := r.Context()
	eff, err := h.backend.GetEffectiveTaskOptions(ctx, id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	overrides, err := h.backend.GetTaskOptions(ctx, id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, buildTaskOptionsResponse(eff, overrides))
}

func (h *Handler) handlePatchTaskOptions(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var patch option.TaskOptionsPatch
	if err := h.readStrictJSONObject(w, r, &patch); err != nil {
		writeEngineError(w, err)
		return
	}
	if err := validateTaskOptionsPatch(&patch); err != nil {
		writeEngineError(w, err)
		return
	}
	ctx := r.Context()
	if err := h.backend.PatchTaskOptions(ctx, id, patch); err != nil {
		writeEngineError(w, err)
		return
	}
	eff, err := h.backend.GetEffectiveTaskOptions(ctx, id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	overrides, err := h.backend.GetTaskOptions(ctx, id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, buildTaskOptionsResponse(eff, overrides))
}

func (h *Handler) handleHotSwapTask(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req HotSwapRequest
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if len(req.URIs) == 0 && req.Header == nil {
		writeEngineError(w, fmt.Errorf("%w: uris or header must be provided", ErrBadRequest))
		return
	}
	if req.Header != nil {
		hdrPatch := option.TaskOptionsPatch{
			Header: algebraic.SetPatch(nonNilStrings(*req.Header)),
		}
		if err := hdrPatch.Validate(); err != nil {
			writeEngineError(w, wrapOptionErr(err))
			return
		}
		if err := h.backend.PatchTaskOptions(r.Context(), id, hdrPatch); err != nil {
			writeEngineError(w, err)
			return
		}
	}
	if len(req.URIs) > 0 {
		if err := h.backend.UpdateURIs(r.Context(), id, req.URIs); err != nil {
			writeEngineError(w, err)
			return
		}
	}
	t, err := h.backend.GetTask(r.Context(), id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(t))
}

func (h *Handler) handlePauseTask(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	force, err := parseBoolQueryParam(r, "force")
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.backend.Pause(r.Context(), id, engine.PauseOptions{Force: force}); err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}

func (h *Handler) handlePauseAllTasks(w http.ResponseWriter, r *http.Request) {
	force, err := parseBoolQueryParam(r, "force")
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.backend.PauseAll(r.Context(), engine.PauseOptions{Force: force}); err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}

func (h *Handler) handleResumeTask(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.backend.Resume(r.Context(), id); err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}

func (h *Handler) handleResumeAllTasks(w http.ResponseWriter, r *http.Request) {
	if err := h.backend.ResumeAll(r.Context()); err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}

func (h *Handler) handlePurgeStoppedTasks(w http.ResponseWriter, r *http.Request) {
	purged, err := h.backend.PurgeStopped(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, PurgeStoppedResponse{
		Status: "ok",
		Purged: purged,
	})
}

func (h *Handler) handleMoveTaskPosition(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req MoveTaskPositionRequest
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if req.Pos == nil {
		writeEngineError(w, fmt.Errorf("%w: pos is required", ErrBadRequest))
		return
	}
	origin, err := parseQueueMoveOrigin(req.Origin)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	newPos, err := h.backend.MovePosition(r.Context(), id, *req.Pos, origin)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, MoveTaskPositionResponse{
		TaskID:   id.String(),
		Position: newPos,
	})
}

func (h *Handler) handleMoveTaskLocation(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req MoveTaskLocationRequest
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if strings.ContainsAny(req.Dir, "\x00\r\n") {
		writeEngineError(w, fmt.Errorf("%w: dir must not contain NUL or newline characters", engine.ErrInvalidPath))
		return
	}
	dir := strings.TrimSpace(req.Dir)
	if dir == "" {
		writeEngineError(w, fmt.Errorf("%w: dir must not be empty", engine.ErrInvalidPath))
		return
	}
	autoResume := true
	if req.AutoResume != nil {
		autoResume = *req.AutoResume
	}
	t, err := h.backend.MoveLocation(r.Context(), id, engine.MoveLocationRequest{
		Dir:        dir,
		MoveFiles:  req.MoveFiles,
		AutoResume: autoResume,
		Resume:     req.Resume,
	})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(t))
}

func parseQueueMoveOrigin(raw string) (engine.QueueMoveOrigin, error) {
	switch raw {
	case "start":
		return engine.QueueStart, nil
	case "current":
		return engine.QueueCurrent, nil
	case "end":
		return engine.QueueEnd, nil
	default:
		return engine.QueueMoveOriginInvalid, fmt.Errorf("%w: origin must be start, current, or end", engine.ErrInvalidOption)
	}
}

func (h *Handler) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	force, err := parseBoolQueryParam(r, "force")
	if err != nil {
		writeEngineError(w, err)
		return
	}
	purge, err := parseBoolQueryParam(r, "purge")
	if err != nil {
		writeEngineError(w, err)
		return
	}
	deleteFiles, err := parseBoolQueryParam(r, "delete_files")
	if err != nil {
		writeEngineError(w, err)
		return
	}
	onlyIfStopped, err := parseBoolQueryParam(r, "only_if_stopped")
	if err != nil {
		writeEngineError(w, err)
		return
	}
	res, err := h.backend.Remove(r.Context(), id, engine.RemoveOptions{
		Force:         force,
		Purge:         purge,
		DeleteFiles:   deleteFiles,
		OnlyIfStopped: onlyIfStopped,
	})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var warnings []string
	if len(res.Warnings) > 0 {
		warnings = make([]string, len(res.Warnings))
		for i, warning := range res.Warnings {
			warnings[i] = redact.Text(warning)
		}
	}
	writeJSON(w, http.StatusOK, DeleteTaskResponse{
		Status:       "ok",
		DeletedFiles: res.DeletedFiles,
		Warnings:     warnings,
	})
}
