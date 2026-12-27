package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

type PatchTaskFileItem struct {
	Index    int   `json:"index"`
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
		if item.Index < 1 {
			return validatedFilePatches{}, fmt.Errorf("%w: file index %d must be >= 1", engine.ErrInvalidOption, item.Index)
		}
		if _, dup := seen[item.Index]; dup {
			return validatedFilePatches{}, fmt.Errorf("%w: duplicate file index %d", engine.ErrInvalidOption, item.Index)
		}
		seen[item.Index] = struct{}{}
		if item.Selected == nil && item.Priority == nil {
			return validatedFilePatches{}, fmt.Errorf("%w: file %d must specify selected and/or priority", engine.ErrInvalidOption, item.Index)
		}
		if item.Priority != nil {
			p := *item.Priority
			if p < task.FilePriorityLow || p > task.FilePriorityHighest {
				return validatedFilePatches{}, fmt.Errorf("%w: file %d priority %d out of range [%d, %d]",
					engine.ErrInvalidOption, item.Index, p, task.FilePriorityLow, task.FilePriorityHighest)
			}
			out.prioUpdates[item.Index] = p
		}
		if item.Selected != nil {
			out.selUpdates[item.Index] = *item.Selected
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
	case task.StateCompleted, task.StateRemoved, task.StateSeeding, task.StateVerifying:
		return fmt.Errorf("%w: cannot modify files in state %s", engine.ErrIllegalState, cur.State)
	case task.StatePending, task.StateResolving, task.StateActive, task.StatePaused, task.StateError:
	default:
		return fmt.Errorf("%w: cannot modify files in state %s", engine.ErrIllegalState, cur.State)
	}
	for idx := range patches.selUpdates {
		if idx > len(cur.Files) {
			return fmt.Errorf("%w: file index %d out of range [1, %d]", engine.ErrInvalidOption, idx, len(cur.Files))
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

func buildFileSelectionLayer(files []task.TaskFile, updates map[int]bool) (option.TaskOptionLayer, error) {
	var selected []string
	for _, f := range files {
		sel := f.Selected
		if next, ok := updates[f.Index]; ok {
			sel = next
		}
		if sel {
			selected = append(selected, strconv.Itoa(f.Index))
		}
	}
	if len(selected) == 0 {
		return option.TaskOptionLayer{}, fmt.Errorf("%w: at least one file must remain selected", engine.ErrInvalidOption)
	}
	parsed, err := option.ParseFileSelection(strings.Join(selected, ","))
	if err != nil {
		return option.TaskOptionLayer{}, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	return option.TaskOptionLayer{SelectFile: algebraic.Some(parsed)}, nil
}

func previousFileSelectionLayer(cur *task.Task) (option.TaskOptionLayer, error) {
	if prev, ok := cur.Options.SelectFile.Get(); ok && prev.IsValid() {
		return option.TaskOptionLayer{SelectFile: algebraic.Some(prev)}, nil
	}
	return buildFileSelectionLayer(cur.Files, nil)
}

func (h *Handler) handlePatchTaskFiles(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var req PatchTaskFilesRequest
	if err := h.readJSONBody(w, r, &req); err != nil {
		writeEngineError(w, err)
		return
	}
	patches, err := validatePatchTaskFilesRequest(req)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	ctx := r.Context()
	cur, err := h.backend.GetTask(ctx, gid)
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
		prevSelLayer   option.TaskOptionLayer
	)
	if len(patches.selUpdates) > 0 {
		selLayer, selErr := buildFileSelectionLayer(cur.Files, patches.selUpdates)
		if selErr != nil {
			writeEngineError(w, selErr)
			return
		}
		var prevErr error
		prevSelLayer, prevErr = previousFileSelectionLayer(cur)
		if prevErr == nil {
			hasSelRollback = true
		}
		if err := h.backend.ChangeTaskOption(ctx, gid, selLayer); err != nil {
			writeEngineError(w, err)
			return
		}
	}
	if len(patches.prioUpdates) > 0 {
		if err := h.backend.SetFilePriorities(ctx, gid, patches.prioUpdates); err != nil {
			if hasSelRollback {
				_ = h.backend.ChangeTaskOption(ctx, gid, prevSelLayer)
			}
			writeEngineError(w, err)
			return
		}
	}
	updated, err := h.backend.GetTask(ctx, gid)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTaskToDetailDTO(updated))
}

func (h *Handler) handleRecheckTask(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.backend.Recheck(r.Context(), gid); err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}
