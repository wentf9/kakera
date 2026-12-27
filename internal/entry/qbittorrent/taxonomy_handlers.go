package qbittorrent

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

func categoriesMap(cats []engine.CategorySummary) map[string]categoryDTO {
	out := make(map[string]categoryDTO, len(cats))
	for _, c := range cats {
		name := c.Category.Name.String()
		out[name] = categoryDTO{Name: name, SavePath: c.Category.Options.Dir.OrElse("")}
	}
	return out
}

func tagNamesSlice(tags []task.TagSummary) []string {
	out := make([]string, len(tags))
	for i, tg := range tags {
		out[i] = tg.Name.String()
	}
	return out
}

func (h *Handler) handleListCategories(w http.ResponseWriter, r *http.Request) {
	cats, err := h.backend.ListCategories(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, categoriesMap(cats))
}

func (h *Handler) parseRequiredCategoryForm(w http.ResponseWriter, r *http.Request) (task.CategoryName, int, string) {
	var zero task.CategoryName
	if err := h.parseForm(w, r); err != nil {
		st, msg := MapEngineError(err)
		return zero, st, msg
	}
	raw := r.PostFormValue("category")
	if strings.TrimSpace(raw) == "" {
		return zero, http.StatusBadRequest, "Category name is empty"
	}
	catName, err := task.ParseCategoryName(raw)
	if err != nil {
		return zero, http.StatusConflict, "Category name is invalid"
	}
	return catName, 0, ""
}

func (h *Handler) handleCreateCategory(w http.ResponseWriter, r *http.Request) {
	catName, st, msg := h.parseRequiredCategoryForm(w, r)
	if st != 0 {
		writeText(w, st, msg)
		return
	}
	var opts option.CategoryOptionLayer
	if sp := strings.TrimSpace(r.PostFormValue("savePath")); sp != "" {
		opts.Dir = algebraic.Some(sp)
	}
	if _, err := h.backend.CreateCategory(r.Context(), engine.CreateCategoryRequest{Name: catName, Options: opts}); err != nil {
		writeEngineError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleEditCategory(w http.ResponseWriter, r *http.Request) {
	catName, st, msg := h.parseRequiredCategoryForm(w, r)
	if st != 0 {
		writeText(w, st, msg)
		return
	}
	var patch engine.CategoryOptionPatch
	if sp := strings.TrimSpace(r.PostFormValue("savePath")); sp != "" {
		patch.Layer.Dir = algebraic.Some(sp)
	} else {
		patch.ClearKeys = []string{option.KeyDir}
	}
	if _, err := h.backend.PatchCategory(r.Context(), catName, patch); err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			writeText(w, http.StatusConflict, "Category does not exist")
			return
		}
		writeEngineError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleRemoveCategories(w http.ResponseWriter, r *http.Request) {
	if err := h.parseForm(w, r); err != nil {
		writeEngineError(w, err)
		return
	}
	for line := range strings.SplitSeq(strings.ReplaceAll(r.PostFormValue("categories"), "\r\n", "\n"), "\n") {
		catName, err := task.ParseCategoryName(strings.TrimSpace(line))
		if err != nil {
			continue
		}
		if _, err := h.backend.DeleteCategory(r.Context(), catName); err != nil && !errors.Is(err, engine.ErrNotFound) {
			writeEngineError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleSetCategory(w http.ResponseWriter, r *http.Request) {
	if err := h.parseForm(w, r); err != nil {
		writeEngineError(w, err)
		return
	}
	catOpt := algebraic.None[task.CategoryName]()
	if rawCat := r.PostFormValue("category"); strings.TrimSpace(rawCat) != "" {
		catName, err := task.ParseCategoryName(rawCat)
		if err != nil {
			writeText(w, http.StatusConflict, "Category name is invalid")
			return
		}
		if _, err := h.backend.GetCategory(r.Context(), catName); err != nil {
			if errors.Is(err, engine.ErrNotFound) {
				writeText(w, http.StatusConflict, "Category does not exist")
				return
			}
			writeEngineError(w, err)
			return
		}
		catOpt = algebraic.Some(catName)
	}
	tasks, err := compat.ResolveBTTasksByHashes(r.Context(), h.backend, []string{r.PostFormValue("hashes")})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	for _, t := range tasks {
		if _, err := h.backend.SetTaskCategory(r.Context(), t.GID, catOpt); err != nil && !errors.Is(err, engine.ErrNotFound) {
			writeEngineError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleListTags(w http.ResponseWriter, r *http.Request) {
	tags, err := h.backend.ListTags(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, tagNamesSlice(tags))
}

func (h *Handler) parseTagsForm(w http.ResponseWriter, r *http.Request) ([]task.TagName, error) {
	if err := h.parseForm(w, r); err != nil {
		return nil, err
	}
	raw := r.PostFormValue("tags")
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []task.TagName
	for part := range strings.SplitSeq(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		tg, err := task.ParseTagName(trimmed)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid tag name", ErrBadRequest)
		}
		out = append(out, tg)
	}
	return out, nil
}

func (h *Handler) handleCreateTags(w http.ResponseWriter, r *http.Request) {
	tags, err := h.parseTagsForm(w, r)
	if err == nil && len(tags) > 0 {
		_, err = h.backend.CreateTags(r.Context(), tags)
	}
	if err != nil {
		writeEngineError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleDeleteTags(w http.ResponseWriter, r *http.Request) {
	tags, err := h.parseTagsForm(w, r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	for _, tg := range tags {
		if _, err := h.backend.DeleteTag(r.Context(), tg); err != nil && !errors.Is(err, engine.ErrNotFound) {
			writeEngineError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleAddTags(w http.ResponseWriter, r *http.Request) {
	h.mutateTaskTags(w, r, false)
}
func (h *Handler) handleRemoveTags(w http.ResponseWriter, r *http.Request) {
	h.mutateTaskTags(w, r, true)
}

func (h *Handler) mutateTaskTags(w http.ResponseWriter, r *http.Request, remove bool) {
	tags, err := h.parseTagsForm(w, r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	tasks, err := compat.ResolveBTTasksByHashes(r.Context(), h.backend, []string{r.PostFormValue("hashes")})
	if err != nil {
		writeEngineError(w, err)
		return
	}
	for _, t := range tasks {
		var mErr error
		switch {
		case !remove && len(tags) > 0:
			_, mErr = h.backend.AddTaskTags(r.Context(), t.GID, tags)
		case remove && len(tags) == 0:
			_, mErr = h.backend.SetTaskTags(r.Context(), t.GID, nil)
		case remove:
			_, mErr = h.backend.RemoveTaskTags(r.Context(), t.GID, tags)
		}
		if mErr != nil && !errors.Is(mErr, engine.ErrNotFound) {
			writeEngineError(w, mErr)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}
