package transmission

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

type (
	torrentIDsArgs struct {
		IDs jsontext.Value `json:"ids"`
	}
	torrentRemoveArgs struct {
		IDs             jsontext.Value `json:"ids"`
		DeleteLocalData bool           `json:"delete-local-data"`
	}
	torrentAddArgs struct {
		Metainfo       string   `json:"metainfo"`
		Filename       string   `json:"filename"`
		DownloadDir    string   `json:"download-dir"`
		Paused         bool     `json:"paused"`
		Labels         []string `json:"labels"`
		FilesWanted    []int    `json:"files-wanted"`
		FilesUnwanted  []int    `json:"files-unwanted"`
		PriorityHigh   []int    `json:"priority-high"`
		PriorityNormal []int    `json:"priority-normal"`
		PriorityLow    []int    `json:"priority-low"`
	}
	resolvedAddSource struct {
		metaBlob  []byte
		meta      task.TorrentMeta
		hasMeta   bool
		magnetURI string
		infoHash  task.InfoHash
	}
)

func (h *Handler) handleTorrentAdd(ctx context.Context, rawArgs jsontext.Value) (any, error) {
	var args torrentAddArgs
	if err := decodeOptionalArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	src, err := h.resolveAddSource(ctx, args)
	if err != nil {
		return nil, err
	}
	tags, err := parseLabels(args.Labels)
	if err != nil {
		return nil, err
	}
	var opts option.TaskOptionLayer
	if args.DownloadDir != "" {
		opts.Dir = algebraic.Some(args.DownloadDir)
	}
	fileCount := 0
	if src.hasMeta {
		fileCount = len(src.meta.Files)
	}
	if sel, ok, err := buildAddFileSelection(args.FilesWanted, args.FilesUnwanted, fileCount); err != nil {
		return nil, err
	} else if ok {
		opts.SelectFile = algebraic.Some(sel)
	}
	prioMap, err := buildAddFilePriorities(args.PriorityLow, args.PriorityNormal, args.PriorityHigh, fileCount)
	if err != nil {
		return nil, err
	}

	var added *task.Task
	if src.hasMeta {
		added, err = h.backend.AddTorrent(ctx, engine.AddTorrentRequest{
			MetaBlob: src.metaBlob, Options: opts, Tags: tags, Paused: args.Paused,
		})
	} else {
		added, err = h.backend.AddURI(ctx, engine.AddURIRequest{
			URIs: []string{src.magnetURI}, Options: opts, Tags: tags, Paused: args.Paused,
		})
	}
	if err != nil {
		if errors.Is(err, engine.ErrDuplicateTask) {
			return h.resolveDuplicateTorrent(ctx, src, err)
		}
		return nil, err
	}
	if len(prioMap) > 0 && len(added.Files) > 0 {
		if err := h.backend.SetFilePriorities(ctx, added.GID, prioMap); err != nil {
			return nil, err
		}
	}
	id := h.ids.Assign(added.GID)
	return map[string]any{"torrent-added": torrentAddSummary(added, id)}, nil
}

func (h *Handler) resolveAddSource(ctx context.Context, args torrentAddArgs) (resolvedAddSource, error) {
	metaB64 := strings.TrimSpace(args.Metainfo)
	filename := strings.TrimSpace(args.Filename)
	if metaB64 == "" && filename == "" {
		return resolvedAddSource{}, fmt.Errorf("%w: metainfo or filename is required", ErrBadRequest)
	}
	if metaB64 != "" && filename != "" {
		return resolvedAddSource{}, fmt.Errorf("%w: metainfo and filename are mutually exclusive", ErrBadRequest)
	}
	var blob []byte
	if metaB64 != "" {
		if base64.StdEncoding.DecodedLen(len(metaB64)) > task.MaxTorrentMetaBytes+3 {
			return resolvedAddSource{}, fmt.Errorf("%w: metainfo exceeds maximum size", ErrBadRequest)
		}
		decoded, err := base64.StdEncoding.DecodeString(metaB64)
		if err != nil || len(decoded) == 0 || len(decoded) > task.MaxTorrentMetaBytes {
			return resolvedAddSource{}, fmt.Errorf("%w: invalid base64 metainfo", ErrBadRequest)
		}
		blob = decoded
	} else if compat.IsMagnetURI(filename) {
		ih, _ := task.ParseMagnetInfoHash(filename)
		return resolvedAddSource{magnetURI: filename, infoHash: ih}, nil
	} else if compat.IsHTTPURL(filename) {
		if h.torrentFetcher == nil {
			return resolvedAddSource{}, fmt.Errorf("%w: HTTP torrent URL fetching unavailable", ErrBadRequest)
		}
		fetched, err := h.torrentFetcher(ctx, filename, "")
		if err != nil {
			return resolvedAddSource{}, err
		}
		if len(fetched) == 0 || len(fetched) > task.MaxTorrentMetaBytes {
			return resolvedAddSource{}, fmt.Errorf("%w: fetched torrent metainfo is empty or too large", ErrBadRequest)
		}
		blob = fetched
	} else {
		return resolvedAddSource{}, fmt.Errorf("%w: unsupported filename scheme", engine.ErrUnsupportedProtocol)
	}
	meta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		return resolvedAddSource{}, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	return resolvedAddSource{metaBlob: blob, meta: meta, hasMeta: true, infoHash: meta.InfoHash}, nil
}

func (h *Handler) resolveDuplicateTorrent(ctx context.Context, src resolvedAddSource, dupErr error) (any, error) {
	allBT, err := compat.ListBTTasks(ctx, h.backend)
	if err != nil {
		return nil, err
	}
	h.ids.Sync(allBT)
	wantHash := ""
	if src.infoHash.IsValid() {
		wantHash = strings.ToLower(src.infoHash.String())
	}
	for _, t := range allBT {
		if (wantHash != "" && compat.TaskHash(t) == wantHash) ||
			(wantHash == "" && src.magnetURI != "" && slices.Contains(t.URIs, src.magnetURI)) {
			id := h.ids.Assign(t.GID)
			return map[string]any{"torrent-duplicate": torrentAddSummary(t, id)}, nil
		}
	}
	return nil, dupErr
}

func torrentAddSummary(t *task.Task, id int32) map[string]any {
	name := t.Name
	if name == "" {
		name = compat.TaskHash(t)
	}
	return map[string]any{"id": id, "hashString": compat.TaskHash(t), "name": name}
}

func parseLabels(labels []string) ([]task.TagName, error) {
	if len(labels) == 0 {
		return nil, nil
	}
	tags := make([]task.TagName, 0, len(labels))
	for _, raw := range labels {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		tag, err := task.ParseTagName(trimmed)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrBadRequest, err)
		}
		tags = append(tags, tag)
	}
	norm, err := task.NormalizeTagNames(tags)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadRequest, err)
	}
	return norm, nil
}

func buildAddFileSelection(wanted, unwanted []int, fileCount int) (option.FileSelection, bool, error) {
	var zero option.FileSelection
	if len(wanted) == 0 && len(unwanted) == 0 {
		return zero, false, nil
	}
	if err := validateFileIndices(wanted, fileCount); err != nil {
		return zero, false, err
	}
	if err := validateFileIndices(unwanted, fileCount); err != nil {
		return zero, false, err
	}
	if fileCount == 0 && len(unwanted) > 0 {
		return zero, false, nil
	}
	selected := selectedOneBasedIndices(wanted, unwanted, fileCount)
	if len(selected) == 0 {
		return zero, false, fmt.Errorf("%w: at least one file must be wanted", ErrBadRequest)
	}
	sel, err := formatFileSelection(selected)
	return sel, err == nil, err
}

func selectedOneBasedIndices(wanted, unwanted []int, fileCount int) []int {
	if fileCount == 0 {
		out := make([]int, len(wanted))
		for i, idx := range wanted {
			out[i] = idx + 1
		}
		return out
	}
	flags := make([]bool, fileCount)
	if len(unwanted) > 0 {
		for i := range flags {
			flags[i] = true
		}
		for _, idx := range unwanted {
			flags[idx] = false
		}
	}
	for _, idx := range wanted {
		flags[idx] = true
	}
	var out []int
	for i, ok := range flags {
		if ok {
			out = append(out, i+1)
		}
	}
	return out
}

func buildAddFilePriorities(low, normal, high []int, fileCount int) (map[int]int, error) {
	if len(low) == 0 && len(normal) == 0 && len(high) == 0 {
		return nil, nil
	}
	groups := []struct {
		indices []int
		prio    int
	}{
		{normal, task.FilePriorityNormal},
		{low, task.FilePriorityLow},
		{high, task.FilePriorityHigh},
	}
	out := make(map[int]int, len(low)+len(normal)+len(high))
	for _, g := range groups {
		if err := validateFileIndices(g.indices, fileCount); err != nil {
			return nil, err
		}
		for _, idx := range g.indices {
			out[idx+1] = g.prio
		}
	}
	return out, nil
}

func validateFileIndices(indices []int, fileCount int) error {
	for _, idx := range indices {
		if idx < 0 || (fileCount > 0 && idx >= fileCount) || idx >= option.MaxSelectableFileIndex {
			return fmt.Errorf("%w: file index %d out of range", ErrBadRequest, idx)
		}
	}
	return nil
}

func formatFileSelection(oneBased []int) (option.FileSelection, error) {
	sorted := slices.Clone(oneBased)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	parts := make([]string, len(sorted))
	for i, idx := range sorted {
		parts[i] = strconv.Itoa(idx)
	}
	var zero option.FileSelection
	sel, err := option.ParseFileSelection(strings.Join(parts, ","))
	if err != nil {
		return zero, fmt.Errorf("%w: %w", ErrBadRequest, err)
	}
	return sel, nil
}

func (h *Handler) handleTorrentRemove(ctx context.Context, rawArgs jsontext.Value) (any, error) {
	var args torrentRemoveArgs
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
	removed := make(map[task.GID]struct{}, len(matched))
	var firstErr error
	for _, t := range matched {
		_, err := h.backend.RemoveWithOptions(ctx, t.GID, engine.RemoveOptions{
			Force: true, Purge: true, DeleteFiles: args.DeleteLocalData,
		})
		if err != nil && !errors.Is(err, engine.ErrNotFound) {
			firstErr = err
			break
		}
		removed[t.GID] = struct{}{}
	}
	if len(removed) > 0 {
		remaining := make([]*task.Task, 0, len(allBT)-len(removed))
		for _, t := range allBT {
			if _, gone := removed[t.GID]; !gone {
				remaining = append(remaining, t)
			}
		}
		h.ids.Sync(remaining)
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return emptyArgs{}, nil
}

func (h *Handler) handleQueueMove(ctx context.Context, rawArgs jsontext.Value, pos int, how engine.PositionHow, descending bool) (any, error) {
	var args torrentIDsArgs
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
	ordered := slices.Clone(matched)
	slices.SortFunc(ordered, func(a, b *task.Task) int {
		if descending {
			return cmp.Compare(b.QueueOrder, a.QueueOrder)
		}
		return cmp.Compare(a.QueueOrder, b.QueueOrder)
	})
	for _, t := range ordered {
		if _, err := h.backend.ChangePosition(ctx, t.GID, pos, how); err != nil {
			if isIgnorableIllegalState(err) {
				continue
			}
			return nil, err
		}
	}
	return emptyArgs{}, nil
}

func (h *Handler) forEachResolvedTask(
	ctx context.Context,
	rawArgs jsontext.Value,
	ignoreIllegalState bool,
	fn func(context.Context, *task.Task) error,
) (any, error) {
	var args torrentIDsArgs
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
	for _, t := range matched {
		if err := fn(ctx, t); err != nil {
			if ignoreIllegalState && isIgnorableIllegalState(err) {
				continue
			}
			return nil, err
		}
	}
	return emptyArgs{}, nil
}

func isIgnorableIllegalState(err error) bool {
	return errors.Is(err, engine.ErrIllegalState) && !errors.Is(err, engine.ErrNotInterruptible)
}
