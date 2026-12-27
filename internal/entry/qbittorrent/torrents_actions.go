package qbittorrent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

func (h *Handler) batchActionHandler(skipIllegalState bool, fn func(context.Context, *task.Task) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := h.parseForm(w, r); err != nil {
			writeEngineError(w, err)
			return
		}
		h.runResolvedBatch(w, r, skipIllegalState, fn)
	}
}

func (h *Handler) handleToggleSequentialDownload(w http.ResponseWriter, r *http.Request) {
	h.batchActionHandler(true, func(ctx context.Context, t *task.Task) error {
		return h.backend.PatchOptions(ctx, t.ID, option.TaskOptionsPatch{
			SequentialDownload: algebraic.SetPatch(!t.Options.SequentialDownload.OrElse(false)),
		})
	})(w, r)
}

func (h *Handler) handleTorrentsDelete(w http.ResponseWriter, r *http.Request) {
	if err := h.parseForm(w, r); err != nil {
		writeEngineError(w, err)
		return
	}
	deleteFiles, err := parseOptionalBoolForm(r.PostFormValue("deleteFiles"), false)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	opts := engine.RemoveOptions{Force: true, Purge: true, DeleteFiles: deleteFiles}
	h.runResolvedBatch(w, r, false, func(ctx context.Context, t *task.Task) error {
		_, rErr := h.backend.Remove(ctx, t.ID, opts)
		return rErr
	})
}

func (h *Handler) handleTorrentFilePrio(w http.ResponseWriter, r *http.Request) {
	if err := h.parseForm(w, r); err != nil {
		writeEngineError(w, err)
		return
	}
	qbPrio, mappedPrio, err := parseQBFilePriority(r.PostFormValue("priority"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	indices, err := parsePipeFileIDs(r.PostFormValue("id"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	t, err := h.resolveSingleTaskByHash(r.Context(), r.PostFormValue("hash"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.applyFilePriority(r.Context(), t, indices, qbPrio, mappedPrio); err != nil {
		writeEngineError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) applyFilePriority(ctx context.Context, t *task.Task, indices []int, qbPrio, mappedPrio int) error {
	if len(t.Files) == 0 {
		return fmt.Errorf("%w: torrent metadata has not downloaded yet", engine.ErrIllegalState)
	}
	for _, idx := range indices {
		if idx >= len(t.Files) {
			return fmt.Errorf("%w: file id %d out of range", ErrBadRequest, idx)
		}
	}
	if qbPrio == 0 {
		sel, err := buildUpdatedSelection(t.Files, indices, false)
		if err != nil {
			return err
		}
		return h.backend.PatchOptions(ctx, t.ID, option.TaskOptionsPatch{SelectFile: algebraic.SetPatch(sel)})
	}
	if needsFileSelection(t.Files, indices) {
		sel, err := buildUpdatedSelection(t.Files, indices, true)
		if err != nil {
			return err
		}
		if err := h.backend.PatchOptions(ctx, t.ID, option.TaskOptionsPatch{SelectFile: algebraic.SetPatch(sel)}); err != nil {
			return err
		}
	}
	prios := make(map[int]int, len(indices))
	for _, idx := range indices {
		prios[idx] = mappedPrio
	}
	return h.backend.SetFilePriorities(ctx, t.ID, prios)
}

func (h *Handler) speedLimitHandler(upload bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := h.parseForm(w, r); err != nil {
			writeEngineError(w, err)
			return
		}
		rate, err := parseSpeedLimitForm(r.PostFormValue("limit"))
		if err != nil {
			writeEngineError(w, err)
			return
		}
		var patch option.TaskOptionsPatch
		if upload {
			patch.MaxUploadLimit = algebraic.SetPatch(rate)
		} else {
			patch.MaxDownloadLimit = algebraic.SetPatch(rate)
		}
		h.runResolvedBatch(w, r, false, func(ctx context.Context, t *task.Task) error {
			return h.backend.PatchOptions(ctx, t.ID, patch.Clone())
		})
	}
}

func (h *Handler) handleTorrentSetShareLimits(w http.ResponseWriter, r *http.Request) {
	if err := h.parseForm(w, r); err != nil {
		writeEngineError(w, err)
		return
	}
	patch, err := parseShareLimitsPatch(r.PostFormValue("ratioLimit"), r.PostFormValue("seedingTimeLimit"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if rawInactive := strings.TrimSpace(r.PostFormValue("inactiveSeedingTimeLimit")); rawInactive != "" {
		if v, err := strconv.ParseInt(rawInactive, 10, 64); err != nil || v > math.MaxInt64/int64(time.Minute) {
			writeEngineError(w, fmt.Errorf("%w: invalid inactiveSeedingTimeLimit", ErrBadRequest))
			return
		}
	}
	h.runResolvedBatch(w, r, false, func(ctx context.Context, t *task.Task) error {
		if patch.IsEmpty() {
			return nil
		}
		return h.backend.PatchOptions(ctx, t.ID, patch.Clone())
	})
}

func parseShareLimitsPatch(ratioRaw, seedTimeRaw string) (option.TaskOptionsPatch, error) {
	var patch option.TaskOptionsPatch
	if raw := strings.TrimSpace(ratioRaw); raw != "" {
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return option.TaskOptionsPatch{}, fmt.Errorf("%w: invalid ratioLimit", ErrBadRequest)
		}
		switch {
		case v >= 0:
			patch.SeedRatio = algebraic.SetPatch(v)
		case v == -1:
			patch.SeedRatio = algebraic.SetPatch(0.0)
		case v == -2:
			patch.SeedRatio = algebraic.ClearPatch[float64]()
		default:
			return option.TaskOptionsPatch{}, fmt.Errorf("%w: invalid ratioLimit", ErrBadRequest)
		}
	}
	if raw := strings.TrimSpace(seedTimeRaw); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < -2 || v > math.MaxInt64/int64(time.Minute) {
			return option.TaskOptionsPatch{}, fmt.Errorf("%w: invalid seedingTimeLimit", ErrBadRequest)
		}
		switch v {
		case -2:
			patch.SeedTime = algebraic.ClearPatch[option.SeedTime]()
		case -1:
			patch.SeedTime = algebraic.SetPatch(option.SeedTimeUnlimited())
		case 0:
			st, sErr := option.SeedTimeDuration(algebraic.ZeroDuration())
			if sErr != nil {
				return option.TaskOptionsPatch{}, fmt.Errorf("%w: %w", ErrBadRequest, sErr)
			}
			patch.SeedTime = algebraic.SetPatch(st)
		default:
			st, sErr := option.SeedTimeDuration(algebraic.FromStdDuration(time.Duration(v) * time.Minute))
			if sErr != nil {
				return option.TaskOptionsPatch{}, fmt.Errorf("%w: %w", ErrBadRequest, sErr)
			}
			patch.SeedTime = algebraic.SetPatch(st)
		}
	}
	return patch, nil
}

func (h *Handler) handleSetForceStart(w http.ResponseWriter, _ *http.Request) {
	writeText(w, http.StatusNotImplemented, "Not Implemented")
}

func (h *Handler) handleSetAutoManagement(w http.ResponseWriter, _ *http.Request) {
	writeText(w, http.StatusNotImplemented, "Not Implemented")
}

func (h *Handler) queuePriorityHandler(pos int, origin engine.QueueMoveOrigin, descending bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := h.parseForm(w, r); err != nil {
			writeEngineError(w, err)
			return
		}
		tasks, err := compat.ResolveBTTasksByHashes(r.Context(), h.backend, r.PostFormValue("hashes"))
		if err != nil {
			writeEngineError(w, err)
			return
		}
		ordered := slices.Clone(tasks)
		slices.SortFunc(ordered, func(a, b *task.Task) int {
			if descending {
				return cmp.Compare(b.QueueOrder, a.QueueOrder)
			}
			return cmp.Compare(a.QueueOrder, b.QueueOrder)
		})
		for _, t := range ordered {
			if _, err := h.backend.MovePosition(r.Context(), t.ID, pos, origin); err != nil && !isIgnorableActionErr(err) {
				writeEngineError(w, err)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	}
}

func (h *Handler) handleSetLocation(w http.ResponseWriter, r *http.Request) {
	if err := h.parseForm(w, r); err != nil {
		writeEngineError(w, err)
		return
	}
	loc := strings.TrimSpace(r.PostFormValue("location"))
	if loc == "" || strings.ContainsAny(loc, "\x00\r\n") {
		writeEngineError(w, fmt.Errorf("%w: location is required", ErrBadRequest))
		return
	}
	tasks, err := compat.ResolveBTTasksByHashes(r.Context(), h.backend, r.PostFormValue("hashes"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	req := engine.MoveLocationRequest{Dir: loc, MoveFiles: true, AutoResume: true}
	for _, t := range tasks {
		if _, err := h.backend.MoveLocation(r.Context(), t.ID, req); err != nil {
			writeEngineError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleRenameTorrent(w http.ResponseWriter, r *http.Request) {
	if err := h.parseForm(w, r); err != nil {
		writeEngineError(w, err)
		return
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" {
		writeEngineError(w, fmt.Errorf("%w: name is required", ErrBadRequest))
		return
	}
	t, err := h.resolveSingleTaskByHash(r.Context(), r.PostFormValue("hash"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if _, err := h.backend.RenameTask(r.Context(), t.ID, name); err != nil {
		writeEngineError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleRenamePath(w http.ResponseWriter, r *http.Request) {
	if err := h.parseForm(w, r); err != nil {
		writeEngineError(w, err)
		return
	}
	oldPath, newPath := strings.TrimSpace(r.PostFormValue("oldPath")), strings.TrimSpace(r.PostFormValue("newPath"))
	if oldPath == "" || newPath == "" || strings.ContainsAny(oldPath+newPath, "\x00\r\n") {
		writeEngineError(w, fmt.Errorf("%w: oldPath and newPath are required", ErrBadRequest))
		return
	}
	t, err := h.resolveSingleTaskByHash(r.Context(), r.PostFormValue("hash"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if _, err := h.backend.RenamePath(r.Context(), t.ID, engine.RenamePathRequest{
		OldPath: oldPath, NewPath: newPath, AutoResume: true,
	}); err != nil {
		writeEngineError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) runResolvedBatch(w http.ResponseWriter, r *http.Request, skipIllegalState bool, fn func(context.Context, *task.Task) error) {
	tasks, err := compat.ResolveBTTasksByHashes(r.Context(), h.backend, r.PostFormValue("hashes"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	for _, t := range tasks {
		if err := fn(r.Context(), t); err != nil {
			if (skipIllegalState && isIgnorableActionErr(err)) || errors.Is(err, engine.ErrNotFound) {
				continue
			}
			writeEngineError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func isIgnorableActionErr(err error) bool {
	if errors.Is(err, engine.ErrNotInterruptible) {
		return false
	}
	return errors.Is(err, engine.ErrIllegalState) || errors.Is(err, engine.ErrNotFound)
}

func parseQBFilePriority(raw string) (qbPrio, mapped int, err error) {
	v, convErr := strconv.Atoi(strings.TrimSpace(raw))
	if convErr != nil {
		return 0, 0, fmt.Errorf("%w: invalid priority", ErrBadRequest)
	}
	switch v {
	case 0, 1:
		return v, task.FilePriorityNormal, nil
	case 6:
		return 6, task.FilePriorityHigh, nil
	case 7:
		return 7, task.FilePriorityHighest, nil
	default:
		return 0, 0, fmt.Errorf("%w: unsupported priority %d", ErrBadRequest, v)
	}
}

func parsePipeFileIDs(raw string) ([]int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: id parameter is required", ErrBadRequest)
	}
	var out []int
	for part := range strings.SplitSeq(trimmed, "|") {
		idx, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || idx < 0 || idx > option.MaxSelectableFileIndex {
			return nil, fmt.Errorf("%w: invalid file id", ErrBadRequest)
		}
		out = append(out, idx)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func needsFileSelection(files []task.TaskFile, indices []int) bool {
	for _, idx := range indices {
		if !files[idx].Selected {
			return true
		}
	}
	return false
}

func buildUpdatedSelection(files []task.TaskFile, indices []int, selectedVal bool) (option.FileSelection, error) {
	var zero option.FileSelection
	flags := make([]bool, len(files))
	for i, f := range files {
		flags[i] = f.Selected
	}
	for _, idx := range indices {
		flags[idx] = selectedVal
	}
	var selected []int
	for i, ok := range flags {
		if ok {
			selected = append(selected, i)
		}
	}
	if len(selected) == 0 {
		return zero, fmt.Errorf("%w: at least one file must remain selected", ErrBadRequest)
	}
	sel, err := option.FileSelectionFromIndices(selected)
	if err != nil {
		return zero, fmt.Errorf("%w: %w", ErrBadRequest, err)
	}
	return sel, nil
}

func parseSpeedLimitForm(raw string) (option.ByteRate, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return option.UnlimitedByteRate(), fmt.Errorf("%w: invalid limit", ErrBadRequest)
	}
	if v <= 0 {
		return option.UnlimitedByteRate(), nil
	}
	rate, rErr := option.NewByteRate(v)
	if rErr != nil {
		return option.UnlimitedByteRate(), fmt.Errorf("%w: %w", ErrBadRequest, rErr)
	}
	return rate, nil
}

func parseStrictBoolForm(raw, name string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true":
		return true, nil
	case "false":
		return false, nil
	default:
		return false, fmt.Errorf("%w: invalid %s boolean", ErrBadRequest, name)
	}
}

func parseOptionalBoolForm(raw string, def bool) (bool, error) {
	if strings.TrimSpace(raw) == "" {
		return def, nil
	}
	return parseStrictBoolForm(raw, "boolean")
}
