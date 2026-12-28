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
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	name, err := task.ParseCategoryName(req.Name)
	if err != nil {
		writeEngineError(w, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err))
		return
	}
	if err := validateCategoryOptions(&req.Options); err != nil {
		writeEngineError(w, err)
		return
	}
	created, err := h.backend.CreateCategory(r.Context(), engine.CreateCategoryRequest{
		Name:    name,
		Options: req.Options,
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
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if req.Options == nil {
		writeEngineError(w, fmt.Errorf("%w: options object is required", ErrBadRequest))
		return
	}
	if err := validateCategoryOptions(req.Options); err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.backend.UpdateCategory(r.Context(), name, *req.Options)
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
	var req PatchCategoryRequest
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if err := validateCategoryOptionsPatch(&req.Options); err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.backend.PatchCategory(r.Context(), name, req.Options)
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
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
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
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req SetTaskCategoryRequest
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	if req.Category.IsUnset() {
		writeEngineError(w, fmt.Errorf("%w: category field is required", ErrBadRequest))
		return
	}
	catOpt := algebraic.None[task.CategoryName]()
	if rawCat, ok := req.Category.Get(); ok {
		parsed, parseErr := task.ParseCategoryName(rawCat)
		if parseErr != nil {
			writeEngineError(w, fmt.Errorf("%w: %w", engine.ErrInvalidOption, parseErr))
			return
		}
		catOpt = algebraic.Some(parsed)
	}
	updated, err := h.backend.SetTaskCategory(r.Context(), id, catOpt)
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
	if err := h.readStrictJSONObject(w, r, &payload); err != nil {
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
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	tags, err := h.readRequiredTaskTags(w, r, true)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.backend.SetTaskTags(r.Context(), id, tags)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(updated))
}

func (h *Handler) handleAddTaskTags(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	tags, err := h.readRequiredTaskTags(w, r, false)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.backend.AddTaskTags(r.Context(), id, tags)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(updated))
}

func (h *Handler) handleRemoveTaskTags(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	tags, err := h.readRequiredTaskTags(w, r, false)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.backend.RemoveTaskTags(r.Context(), id, tags)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(updated))
}

func (h *Handler) handleRemoveTaskTag(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	name, err := parsePathTagName(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	updated, err := h.backend.RemoveTaskTags(r.Context(), id, []task.TagName{name})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(updated))
}
