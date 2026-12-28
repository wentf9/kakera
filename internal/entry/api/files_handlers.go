package api

import (
	"fmt"
	"net/http"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

type PatchTaskFileItem struct {
	Index    *int  `json:"index"`
	Selected *bool `json:"selected,omitempty"`
	Priority *int  `json:"priority,omitempty"`
}

type PatchTaskFilesRequest struct {
	Files []PatchTaskFileItem `json:"files"`
}

type validatedFilePatches struct {
	selUpdates  map[int]bool
	prioUpdates map[int]int
}

func validatePatchTaskFilesRequest(req PatchTaskFilesRequest) (validatedFilePatches, error) {
	if len(req.Files) == 0 {
		return validatedFilePatches{}, fmt.Errorf("%w: files list must not be empty", engine.ErrInvalidOption)
	}
	seen := make(map[int]struct{}, len(req.Files))
	out := validatedFilePatches{
		selUpdates:  make(map[int]bool),
		prioUpdates: make(map[int]int),
	}
	for _, item := range req.Files {
		if item.Index == nil {
			return validatedFilePatches{}, fmt.Errorf("%w: file index is required", engine.ErrInvalidOption)
		}
		idx := *item.Index
		if idx < 0 {
			return validatedFilePatches{}, fmt.Errorf("%w: file index %d must be >= 0", engine.ErrInvalidOption, idx)
		}
		if _, dup := seen[idx]; dup {
			return validatedFilePatches{}, fmt.Errorf("%w: duplicate file index %d", engine.ErrInvalidOption, idx)
		}
		seen[idx] = struct{}{}
		if item.Selected == nil && item.Priority == nil {
			return validatedFilePatches{}, fmt.Errorf("%w: file %d must specify selected and/or priority", engine.ErrInvalidOption, idx)
		}
		if item.Priority != nil {
			p := *item.Priority
			if p < task.FilePriorityMinAllowed || p > task.FilePriorityMaxAllowed {
				return validatedFilePatches{}, fmt.Errorf("%w: file %d priority %d out of range [%d, %d]",
					engine.ErrInvalidOption, idx, p, task.FilePriorityMinAllowed, task.FilePriorityMaxAllowed)
			}
			out.prioUpdates[idx] = p
		}
		if item.Selected != nil {
			out.selUpdates[idx] = *item.Selected
		}
	}
	return out, nil
}

func validatePatchTaskFilesAgainstTask(cur *task.Task, patches validatedFilePatches) error {
	if cur == nil || len(cur.Files) == 0 {
		return fmt.Errorf("%w: task has no resolved files", engine.ErrIllegalState)
	}
	switch cur.State {
	case task.StateFinalizing:
		return fmt.Errorf("%w: cannot modify files while finalizing", engine.ErrNotInterruptible)
	case task.StateCompleted, task.StateRemoved, task.StateSeeding, task.StateVerifying, task.StateInvalid:
		return fmt.Errorf("%w: cannot modify files in state %s", engine.ErrIllegalState, cur.State)
	case task.StatePending, task.StateResolving, task.StateActive, task.StatePaused, task.StateError:
	default:
		return fmt.Errorf("%w: cannot modify files in state %s", engine.ErrIllegalState, cur.State)
	}
	for idx := range patches.selUpdates {
		if idx >= len(cur.Files) {
			return fmt.Errorf("%w: file index %d out of range [0, %d)", engine.ErrInvalidOption, idx, len(cur.Files))
		}
	}
	if len(patches.prioUpdates) == 0 {
		return nil
	}
	if cur.Protocol != task.ProtocolBitTorrent {
		return fmt.Errorf("%w: file priorities are only supported for BitTorrent tasks", engine.ErrInvalidOption)
	}
	var metaPtr *task.TorrentMeta
	if len(cur.MetaBlob) > 0 {
		if parsed, err := task.ParseTorrentMeta(cur.MetaBlob); err == nil {
			metaPtr = &parsed
		}
	}
	if _, err := task.ApplyTaskFilePriorities(cur.Files, metaPtr, patches.prioUpdates); err != nil {
		return fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	return nil
}

func buildFileSelectionPatch(files []task.TaskFile, updates map[int]bool) (option.TaskOptionsPatch, error) {
	var indices []int
	for _, f := range files {
		sel := f.Selected
		if next, ok := updates[f.Index]; ok {
			sel = next
		}
		if sel {
			indices = append(indices, f.Index)
		}
	}
	if len(indices) == 0 {
		return option.TaskOptionsPatch{}, fmt.Errorf("%w: at least one file must remain selected", engine.ErrInvalidOption)
	}
	parsed, err := option.FileSelectionFromIndices(indices)
	if err != nil {
		return option.TaskOptionsPatch{}, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	return option.TaskOptionsPatch{SelectFile: algebraic.SetPatch(parsed)}, nil
}

func previousFileSelectionPatch(cur *task.Task) option.TaskOptionsPatch {
	if prev, ok := cur.Options.SelectFile.Get(); ok && prev.IsValid() {
		return option.TaskOptionsPatch{SelectFile: algebraic.SetPatch(prev)}
	}
	return option.TaskOptionsPatch{SelectFile: algebraic.ClearPatch[option.FileSelection]()}
}

func (h *Handler) handlePatchTaskFiles(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req PatchTaskFilesRequest
	if err := h.readStrictJSONObject(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	patches, err := validatePatchTaskFilesRequest(req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	ctx := r.Context()
	cur, err := h.backend.GetTask(ctx, id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := validatePatchTaskFilesAgainstTask(cur, patches); err != nil {
		writeEngineError(w, err)
		return
	}

	var (
		hasSelRollback bool
		prevSelPatch   option.TaskOptionsPatch
	)
	if len(patches.selUpdates) > 0 {
		selPatch, selErr := buildFileSelectionPatch(cur.Files, patches.selUpdates)
		if selErr != nil {
			writeEngineError(w, selErr)
			return
		}
		prevSelPatch = previousFileSelectionPatch(cur)
		hasSelRollback = true
		if err := h.backend.PatchTaskOptions(ctx, id, selPatch); err != nil {
			writeEngineError(w, err)
			return
		}
	}
	if len(patches.prioUpdates) > 0 {
		if err := h.backend.SetFilePriorities(ctx, id, patches.prioUpdates); err != nil {
			if hasSelRollback {
				_ = h.backend.PatchTaskOptions(ctx, id, prevSelPatch)
			}
			writeEngineError(w, err)
			return
		}
	}
	updated, err := h.backend.GetTask(ctx, id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(updated))
}

func (h *Handler) handleRecheckTask(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.backend.Recheck(r.Context(), id); err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}
