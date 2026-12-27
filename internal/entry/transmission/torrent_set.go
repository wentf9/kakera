package transmission

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

type (
	torrentSetArgs struct {
		IDs                jsontext.Value `json:"ids"`
		Labels             *[]string      `json:"labels"`
		SeedRatioLimit     *float64       `json:"seedRatioLimit"`
		SeedRatioMode      *int           `json:"seedRatioMode"`
		SeedIdleLimit      *int64         `json:"seedIdleLimit"`
		SeedIdleMode       *int           `json:"seedIdleMode"`
		DownloadLimit      *int64         `json:"downloadLimit"`
		DownloadLimited    *bool          `json:"downloadLimited"`
		UploadLimit        *int64         `json:"uploadLimit"`
		UploadLimited      *bool          `json:"uploadLimited"`
		SequentialDownload *bool          `json:"sequentialDownload"`
		FilesWanted        *[]int         `json:"files-wanted"`
		FilesUnwanted      *[]int         `json:"files-unwanted"`
		PriorityHigh       *[]int         `json:"priority-high"`
		PriorityNormal     *[]int         `json:"priority-normal"`
		PriorityLow        *[]int         `json:"priority-low"`
		QueuePosition      *int           `json:"queuePosition"`
	}
	torrentSetLocationArgs struct {
		IDs      jsontext.Value `json:"ids"`
		Location string         `json:"location"`
		Move     bool           `json:"move"`
	}
	torrentRenamePathArgs struct {
		IDs  jsontext.Value `json:"ids"`
		Path string         `json:"path"`
		Name string         `json:"name"`
	}
)

func (h *Handler) handleTorrentSet(ctx context.Context, rawArgs jsontext.Value) (any, error) {
	var args torrentSetArgs
	if err := decodeOptionalArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	basePatch, err := buildTorrentSetBasePatch(args)
	if err != nil {
		return nil, err
	}
	var tags []task.TagName
	if args.Labels != nil {
		if tags, err = parseLabels(*args.Labels); err != nil {
			return nil, err
		}
	}
	if args.QueuePosition != nil && *args.QueuePosition < 0 {
		return nil, fmt.Errorf("%w: queuePosition must be >= 0", ErrBadRequest)
	}
	allBT, err := compat.ListBTTasks(ctx, h.backend)
	if err != nil {
		return nil, err
	}
	matched, err := h.ids.ResolveIDs(allBT, args.IDs)
	if err != nil {
		return nil, err
	}
	for _, t := range matched {
		if err := h.applyTorrentSetToTask(ctx, t, args, basePatch, tags); err != nil {
			return nil, err
		}
	}
	return emptyArgs{}, nil
}

func (h *Handler) applyTorrentSetToTask(
	ctx context.Context,
	t *task.Task,
	args torrentSetArgs,
	basePatch option.TaskOptionsPatch,
	tags []task.TagName,
) error {
	patch := basePatch.Clone()
	if args.FilesWanted != nil || args.FilesUnwanted != nil {
		sel, err := buildMergedTaskSelection(t, args.FilesWanted, args.FilesUnwanted)
		if err != nil {
			return err
		}
		patch.SelectFile = algebraic.SetPatch(sel)
	}
	prios, err := buildTaskSetPriorities(t, args.PriorityLow, args.PriorityNormal, args.PriorityHigh)
	if err != nil {
		return err
	}
	if !patch.IsEmpty() {
		if err := h.backend.PatchOptions(ctx, t.ID, patch); err != nil {
			return err
		}
	}
	if len(prios) > 0 {
		if err := h.backend.SetFilePriorities(ctx, t.ID, prios); err != nil {
			return err
		}
	}
	if args.Labels != nil {
		if _, err := h.backend.SetTags(ctx, t.ID, tags); err != nil {
			return err
		}
	}
	if args.QueuePosition != nil {
		if _, err := h.backend.MovePosition(ctx, t.ID, *args.QueuePosition, engine.QueueStart); err != nil && !isIgnorableIllegalState(err) {
			return err
		}
	}
	return nil
}

func buildTorrentSetBasePatch(args torrentSetArgs) (option.TaskOptionsPatch, error) {
	var patch option.TaskOptionsPatch
	if err := applySpeedLimitTaskPatch(&patch.MaxDownloadLimit, args.DownloadLimit, args.DownloadLimited); err != nil {
		return patch, err
	}
	if err := applySpeedLimitTaskPatch(&patch.MaxUploadLimit, args.UploadLimit, args.UploadLimited); err != nil {
		return patch, err
	}
	if err := applyTorrentSeedLimits(&patch, args); err != nil {
		return patch, err
	}
	if args.SequentialDownload != nil {
		patch.SequentialDownload = algebraic.SetPatch(*args.SequentialDownload)
	}
	if !patch.IsEmpty() {
		if err := patch.Validate(); err != nil {
			return patch, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
		}
	}
	return patch, nil
}

func applySpeedLimitTaskPatch(dst *algebraic.Patch[option.ByteRate], kbps *int64, enabled *bool) error {
	if enabled != nil && !*enabled {
		*dst = algebraic.SetPatch(option.UnlimitedByteRate())
		return nil
	}
	if kbps == nil {
		return nil
	}
	if *kbps < 0 || *kbps > math.MaxInt64/speedBytesPerKB {
		return fmt.Errorf("%w: speed limit out of range", ErrBadRequest)
	}
	br, err := option.NewByteRate(*kbps * speedBytesPerKB)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBadRequest, err)
	}
	*dst = algebraic.SetPatch(br)
	return nil
}

func applyTorrentSeedLimits(patch *option.TaskOptionsPatch, args torrentSetArgs) error {
	if args.SeedRatioMode != nil && (*args.SeedRatioMode < 0 || *args.SeedRatioMode > 2) {
		return fmt.Errorf("%w: seedRatioMode must be 0, 1, or 2", ErrBadRequest)
	}
	switch {
	case args.SeedRatioMode != nil && *args.SeedRatioMode == 0:
		patch.SeedRatio = algebraic.ClearPatch[float64]()
	case args.SeedRatioMode != nil && *args.SeedRatioMode == 2:
		patch.SeedRatio = algebraic.SetPatch(0.0)
	case args.SeedRatioLimit != nil:
		if math.IsNaN(*args.SeedRatioLimit) || math.IsInf(*args.SeedRatioLimit, 0) || *args.SeedRatioLimit < 0 {
			return fmt.Errorf("%w: seedRatioLimit must be a finite non-negative number", ErrBadRequest)
		}
		patch.SeedRatio = algebraic.SetPatch(*args.SeedRatioLimit)
	}
	if args.SeedIdleMode != nil && (*args.SeedIdleMode < 0 || *args.SeedIdleMode > 2) {
		return fmt.Errorf("%w: seedIdleMode must be 0, 1, or 2", ErrBadRequest)
	}
	switch {
	case args.SeedIdleMode != nil && *args.SeedIdleMode == 0:
		patch.SeedTime = algebraic.ClearPatch[option.SeedTime]()
	case args.SeedIdleMode != nil && *args.SeedIdleMode == 2:
		patch.SeedTime = algebraic.SetPatch(option.SeedTimeUnlimited())
	case args.SeedIdleLimit != nil:
		if *args.SeedIdleLimit < 0 || *args.SeedIdleLimit > math.MaxInt64/int64(time.Minute) {
			return fmt.Errorf("%w: seedIdleLimit out of range", ErrBadRequest)
		}
		// SeedTime contract (#77): write 0s only when seedIdleMode==1 && limit==0.
		if *args.SeedIdleLimit > 0 || (args.SeedIdleMode != nil && *args.SeedIdleMode == 1) {
			st, err := option.SeedTimeDuration(algebraic.FromStdDuration(time.Duration(*args.SeedIdleLimit) * time.Minute))
			if err != nil {
				return fmt.Errorf("%w: %w", ErrBadRequest, err)
			}
			patch.SeedTime = algebraic.SetPatch(st)
		}
	}
	return nil
}

func buildMergedTaskSelection(t *task.Task, wanted, unwanted *[]int) (option.FileSelection, error) {
	var zero option.FileSelection
	if len(t.Files) == 0 {
		return zero, fmt.Errorf("%w: torrent has no file metadata yet", ErrBadRequest)
	}
	flags := make([]bool, len(t.Files))
	for i, f := range t.Files {
		flags[i] = f.Selected
	}
	if err := applySelectionFlags(flags, unwanted, false); err != nil {
		return zero, err
	}
	if err := applySelectionFlags(flags, wanted, true); err != nil {
		return zero, err
	}
	var selected []int
	for i, ok := range flags {
		if ok {
			selected = append(selected, i)
		}
	}
	if len(selected) == 0 {
		return zero, fmt.Errorf("%w: at least one file must be wanted", ErrBadRequest)
	}
	return formatFileSelection(selected)
}

func applySelectionFlags(flags []bool, indices *[]int, val bool) error {
	if indices == nil {
		return nil
	}
	if len(*indices) == 0 {
		for i := range flags {
			flags[i] = val
		}
		return nil
	}
	if err := validateFileIndices(*indices, len(flags)); err != nil {
		return err
	}
	for _, idx := range *indices {
		flags[idx] = val
	}
	return nil
}

func buildTaskSetPriorities(t *task.Task, low, normal, high *[]int) (map[int]int, error) {
	if low == nil && normal == nil && high == nil {
		return nil, nil
	}
	n := len(t.Files)
	if n == 0 {
		return nil, fmt.Errorf("%w: torrent has no file metadata yet", ErrBadRequest)
	}
	groups := []struct {
		list *[]int
		prio int
	}{
		{normal, task.FilePriorityNormal},
		{low, task.FilePriorityLow},
		{high, task.FilePriorityHigh},
	}
	out := make(map[int]int)
	for _, g := range groups {
		if g.list == nil {
			continue
		}
		if len(*g.list) == 0 {
			for i := range n {
				out[i] = g.prio
			}
			continue
		}
		if err := validateFileIndices(*g.list, n); err != nil {
			return nil, err
		}
		for _, idx := range *g.list {
			out[idx] = g.prio
		}
	}
	return out, nil
}

func (h *Handler) handleTorrentSetLocation(ctx context.Context, rawArgs jsontext.Value) (any, error) {
	var args torrentSetLocationArgs
	if err := decodeOptionalArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	loc := strings.TrimSpace(args.Location)
	if loc == "" || strings.ContainsAny(loc, "\x00\r\n") {
		return nil, fmt.Errorf("%w: location is required", ErrBadRequest)
	}
	allBT, err := compat.ListBTTasks(ctx, h.backend)
	if err != nil {
		return nil, err
	}
	matched, err := h.ids.ResolveIDs(allBT, args.IDs)
	if err != nil {
		return nil, err
	}
	for _, t := range matched {
		if _, err := h.backend.MoveLocation(ctx, t.ID, engine.MoveLocationRequest{
			Dir: loc, MoveFiles: args.Move, AutoResume: true,
		}); err != nil {
			return nil, err
		}
	}
	return emptyArgs{}, nil
}

func (h *Handler) handleTorrentRenamePath(ctx context.Context, rawArgs jsontext.Value) (any, error) {
	var args torrentRenamePathArgs
	if err := decodeOptionalArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	allBT, err := compat.ListBTTasks(ctx, h.backend)
	if err != nil {
		return nil, err
	}
	matched, err := h.ids.ResolveIDs(allBT, args.IDs)
	if err != nil {
		return nil, err
	}
	if len(matched) != 1 {
		return nil, fmt.Errorf("%w: torrent-rename-path requires exactly 1 torrent", ErrBadRequest)
	}
	t := matched[0]
	flavor := t.TargetDir.Flavor()
	if !flavor.IsValid() {
		flavor = hostPathFlavor()
	}
	oldDest, err := pathalg.ParseLocalRootedDestFor(args.Path, flavor)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidPath, err)
	}
	if strings.ContainsAny(args.Name, "/\\") {
		return nil, fmt.Errorf("%w: name must be a single path component", engine.ErrInvalidPath)
	}
	if err := pathalg.ValidateLocalComponentFor(args.Name, flavor); err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidPath, err)
	}
	segs := oldDest.Segments()
	segs[len(segs)-1] = args.Name
	newDest, err := pathalg.LocalRootedDestFromComponentsFor(flavor, segs...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidPath, err)
	}
	if _, err := h.backend.RenamePath(ctx, t.ID, engine.RenamePathRequest{
		OldPath: oldDest.SlashPath(), NewPath: newDest.SlashPath(), AutoResume: true,
	}); err != nil {
		return nil, err
	}
	id, _ := h.ids.ID(t.ID)
	return map[string]any{"path": args.Path, "name": args.Name, "id": id}, nil
}
