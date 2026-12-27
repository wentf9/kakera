package api

import (
	"fmt"
	"net/http"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/engine"
)

// handleAddMetalink 处理 POST /api/v2/tasks/metalink，解析 Metalink 文档并拆单创建下载任务。
func (h *Handler) handleAddMetalink(w http.ResponseWriter, r *http.Request) {
	var req AddMetalinkRequest
	if err := h.readJSONBody(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	metaBlob, err := h.decodeBase64Payload(req.MetalinkBase64, "metalink_base64")
	if err != nil {
		writeEngineError(w, err)
		return
	}
	layer, err := buildAddMetalinkOptionLayer(&req)
	if err != nil {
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
	paused := req.Paused != nil && *req.Paused
	tasks, err := h.backend.AddMetalink(r.Context(), engine.AddMetalinkRequest{
		MetaBlob: metaBlob,
		Options:  layer,
		Category: catOpt,
		Tags:     tags,
		Position: posOpt,
		Paused:   paused,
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

// buildAddMetalinkOptionLayer 合并 options 字段与顶层便捷字段，并执行任务级作用域校验。
func buildAddMetalinkOptionLayer(req *AddMetalinkRequest) (option.TaskOptionLayer, error) {
	var layer option.TaskOptionLayer
	if len(req.Options) > 0 {
		var err error
		layer, err = decodeOptionLayerMap(req.Options, true)
		if err != nil {
			return option.TaskOptionLayer{}, err
		}
	}
	if req.Dir != nil {
		layer.Dir = algebraic.Some(*req.Dir)
	}
	if br, ok, err := decodeByteRateJSONValue("max_download_limit", req.MaxDownloadLimit); err != nil {
		return option.TaskOptionLayer{}, err
	} else if ok {
		layer.MaxDownloadLimit = algebraic.Some(br)
	}
	if req.SelectFile != nil {
		sel, err := option.ParseFileSelection(*req.SelectFile)
		if err != nil {
			return option.TaskOptionLayer{}, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
		}
		layer.SelectFile = algebraic.Some(sel)
	}
	if err := layer.ValidateTaskScope(); err != nil {
		return option.TaskOptionLayer{}, wrapOptionErr(err)
	}
	return layer, nil
}

// handleFinishTask 处理 POST /api/v2/tasks/{gid}/finish，触发直播录制任务优雅收尾交付。
func (h *Handler) handleFinishTask(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.backend.FinishRecording(r.Context(), gid); err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}
