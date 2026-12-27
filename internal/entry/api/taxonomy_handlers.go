package api

import (
	"fmt"
	"net/http"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func parsePathCategoryName(r *http.Request) (task.CategoryName, error) {
	var zero task.CategoryName
	name, err := task.ParseCategoryName(r.PathValue("name"))
	if err != nil {
		return zero, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	return name, nil
}

func (h *Handler) handleListCategories(w http.ResponseWriter, r *http.Request) {
	items, err := h.backend.ListCategories(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	dtos := make([]CategoryDTO, len(items))
	for i, item := range items {
		dtos[i] = mapCategorySummaryToDTO(item)
	}
	writeJSON(w, http.StatusOK, CategoryListResponse{Items: dtos})
}

func (h *Handler) handleCreateCategory(w http.ResponseWriter, r *http.Request) {
	var req CreateCategoryRequest
	if err := h.readJSONBody(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	name, err := task.ParseCategoryName(req.Name)
	if err != nil {
		writeEngineError(w, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err))
		return
	}
	layer, err := buildCategoryOptionLayer(&req.UpdateCategoryRequest)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	created, err := h.backend.CreateCategory(r.Context(), engine.CreateCategoryRequest{
		Name:    name,
		Options: layer,
	})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, mapCategorySummaryToDTO(created))
}

func (h *Handler) handleGetCategory(w http.ResponseWriter, r *http.Request) {
	name, err := parsePathCategoryName(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	got, err := h.backend.GetCategory(r.Context(), name)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapCategorySummaryToDTO(got))
}

func (h *Handler) handleUpdateCategory(w http.ResponseWriter, r *http.Request) {
	name, err := parsePathCategoryName(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req UpdateCategoryRequest
	if err := h.readJSONBody(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	layer, err := buildCategoryOptionLayer(&req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.backend.UpdateCategory(r.Context(), name, layer)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapCategorySummaryToDTO(updated))
}

func (h *Handler) handlePatchCategory(w http.ResponseWriter, r *http.Request) {
	name, err := parsePathCategoryName(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var raw map[string]any
	if err := h.readJSONBody(w, r, &raw); err != nil {
		writeEngineError(w, err)
		return
	}
	patch, err := decodeCategoryOptionPatchMap(raw)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.backend.PatchCategory(r.Context(), name, patch)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapCategorySummaryToDTO(updated))
}

func (h *Handler) handleDeleteCategory(w http.ResponseWriter, r *http.Request) {
	name, err := parsePathCategoryName(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	affected, err := h.backend.DeleteCategory(r.Context(), name)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, DeleteTaxonomyResponse{
		Status:        "ok",
		AffectedTasks: affected,
	})
}

func parsePathTagName(r *http.Request) (task.TagName, error) {
	var zero task.TagName
	name, err := task.ParseTagName(r.PathValue("name"))
	if err != nil {
		return zero, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	return name, nil
}

func (h *Handler) handleListTags(w http.ResponseWriter, r *http.Request) {
	items, err := h.backend.ListTags(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, TagListResponse{Items: mapTagSummariesToDTOs(items)})
}

func (h *Handler) handleCreateTags(w http.ResponseWriter, r *http.Request) {
	var req CreateTagsRequest
	if err := h.readJSONBody(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	raw := make([]string, 0, len(req.Tags)+1)
	if req.Name != "" {
		raw = append(raw, req.Name)
	}
	raw = append(raw, req.Tags...)
	if len(raw) == 0 {
		writeEngineError(w, fmt.Errorf("%w: at least one tag name is required", engine.ErrInvalidOption))
		return
	}
	tags, err := parseRawTagsList(raw)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	created, err := h.backend.CreateTags(r.Context(), tags)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, TagListResponse{Items: mapTagSummariesToDTOs(created)})
}

func (h *Handler) handleDeleteTag(w http.ResponseWriter, r *http.Request) {
	name, err := parsePathTagName(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	affected, err := h.backend.DeleteTag(r.Context(), name)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, DeleteTaxonomyResponse{
		Status:        "ok",
		AffectedTasks: affected,
	})
}

func (h *Handler) handleSetTaskCategory(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var raw map[string]any
	if err := h.readJSONBody(w, r, &raw); err != nil {
		writeEngineError(w, err)
		return
	}
	val, exists := raw["category"]
	if !exists {
		writeEngineError(w, fmt.Errorf("%w: category field is required", ErrBadRequest))
		return
	}
	catOpt := algebraic.None[task.CategoryName]()
	if val != nil {
		s, ok := val.(string)
		if !ok {
			writeEngineError(w, fmt.Errorf("%w: category must be a string or null", engine.ErrInvalidOption))
			return
		}
		if s != "" {
			parsed, parseErr := task.ParseCategoryName(s)
			if parseErr != nil {
				writeEngineError(w, fmt.Errorf("%w: %w", engine.ErrInvalidOption, parseErr))
				return
			}
			catOpt = algebraic.Some(parsed)
		}
	}
	updated, err := h.backend.SetTaskCategory(r.Context(), gid, catOpt)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(updated))
}

func (h *Handler) readRequiredTaskTags(w http.ResponseWriter, r *http.Request, allowEmpty bool) ([]task.TagName, error) {
	var payload struct {
		Tags *[]string `json:"tags"`
	}
	if err := h.readJSONBody(w, r, &payload); err != nil {
		return nil, err
	}
	if payload.Tags == nil {
		return nil, fmt.Errorf("%w: tags array is required", ErrBadRequest)
	}
	if !allowEmpty && len(*payload.Tags) == 0 {
		return nil, fmt.Errorf("%w: at least one tag is required", engine.ErrInvalidOption)
	}
	return parseRawTagsList(*payload.Tags)
}

func (h *Handler) handleSetTaskTags(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	tags, err := h.readRequiredTaskTags(w, r, true)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.backend.SetTaskTags(r.Context(), gid, tags)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(updated))
}

func (h *Handler) handleAddTaskTags(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	tags, err := h.readRequiredTaskTags(w, r, false)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.backend.AddTaskTags(r.Context(), gid, tags)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(updated))
}

func (h *Handler) handleRemoveTaskTags(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	tags, err := h.readRequiredTaskTags(w, r, false)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.backend.RemoveTaskTags(r.Context(), gid, tags)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(updated))
}

func (h *Handler) handleRemoveTaskTag(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	name, err := parsePathTagName(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.backend.RemoveTaskTags(r.Context(), gid, []task.TagName{name})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(updated))
}
