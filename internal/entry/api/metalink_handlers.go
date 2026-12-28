package api

import (
	"net/http"

	"github.com/wentf9/kakera/core/engine"
)

// handleAddMetalink 处理 POST /kakera/api/v1/tasks/metalink，解析 Metalink 文档并拆单创建下载任务。
func (h *Handler) handleAddMetalink(w http.ResponseWriter, r *http.Request) {
	var req AddMetalinkRequest
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	metaBlob, err := h.decodeBase64Payload(req.MetalinkBase64, "metalink_base64")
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
	tasks, err := h.backend.AddMetalink(r.Context(), engine.AddMetalinkRequest{
		MetaBlob: metaBlob,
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
	items := make([]TaskDTO, len(tasks))
	for i, t := range tasks {
		items[i] = mapTaskToDTO(t)
	}
	writeJSON(w, http.StatusCreated, AddMetalinkResponse{Items: items})
}

// handleFinishTask 处理 POST /kakera/api/v1/tasks/{id}/finish，触发直播录制任务优雅收尾交付。
func (h *Handler) handleFinishTask(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.backend.FinishRecording(r.Context(), id); err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}
