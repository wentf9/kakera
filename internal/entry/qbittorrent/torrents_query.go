package qbittorrent

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

func (h *Handler) handleTorrentsInfo(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var tasks []*task.Task
	var err error
	if rawHashes := strings.TrimSpace(q.Get("hashes")); rawHashes != "" {
		tasks, err = compat.ResolveBTTasksByHashes(r.Context(), h.backend, rawHashes)
	} else {
		tasks, err = compat.ListBTTasks(r.Context(), h.backend)
	}
	if err != nil {
		writeEngineError(w, err)
		return
	}
	snap, err := h.backend.GlobalOptions(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	now := h.clock()
	filter := strings.ToLower(strings.TrimSpace(q.Get("filter")))
	hasCat, wantCat := q.Has("category"), q.Get("category")
	hasTag, wantTag := q.Has("tag"), q.Get("tag")

	out := make([]torrentInfoDTO, 0, len(tasks))
	for _, t := range tasks {
		dto := mapTorrentInfo(t, snap, now)
		if !matchesTorrentFilter(dto, filter) || (hasCat && dto.Category != wantCat) || (hasTag && !taskHasTag(t, wantTag)) {
			continue
		}
		out = append(out, dto)
	}
	sortTorrentInfos(out, strings.ToLower(strings.TrimSpace(q.Get("sort"))), strings.EqualFold(q.Get("reverse"), "true"))
	out = paginateTorrentInfos(out, q.Get("offset"), q.Get("limit"))
	writeJSON(w, http.StatusOK, out)
}

func matchesTorrentFilter(dto torrentInfoDTO, filter string) bool {
	switch filter {
	case "", "all":
		return true
	case "downloading":
		return dto.State == "downloading" || dto.State == "metaDL" || dto.State == "stalledDL" ||
			dto.State == "checkingDL" || dto.State == "queuedDL" || dto.State == "pausedDL" || dto.State == "moving"
	case "seeding":
		return dto.State == "uploading" || dto.State == "stalledUP" || dto.State == "checkingUP" || dto.State == "queuedUP"
	case "completed":
		return dto.State == "uploading" || dto.State == "stalledUP" || dto.State == "pausedUP" ||
			dto.State == "queuedUP" || dto.State == "checkingUP"
	case "paused", "stopped":
		return dto.State == "pausedDL" || dto.State == "pausedUP"
	case "active":
		return dto.DLSpeed > 0 || dto.UPSpeed > 0
	case "inactive":
		return dto.DLSpeed == 0 && dto.UPSpeed == 0
	case "resumed", "running":
		return dto.State != "pausedDL" && dto.State != "pausedUP"
	case "stalled":
		return dto.State == "stalledDL" || dto.State == "stalledUP"
	case "stalled_uploading":
		return dto.State == "stalledUP"
	case "stalled_downloading":
		return dto.State == "stalledDL"
	case "checking":
		return dto.State == "checkingDL" || dto.State == "checkingUP"
	case "errored":
		return dto.State == "error"
	case "moving":
		return dto.State == "moving"
	default:
		return true
	}
}

func taskHasTag(t *task.Task, want string) bool {
	if want == "" {
		return len(t.Tags) == 0
	}
	return slices.ContainsFunc(t.Tags, func(tg task.TagName) bool { return tg.String() == want })
}

func sortTorrentInfos(items []torrentInfoDTO, field string, reverse bool) {
	if field == "" {
		if reverse {
			slices.Reverse(items)
		}
		return
	}
	slices.SortStableFunc(items, func(a, b torrentInfoDTO) int {
		d := compareTorrentInfo(a, b, field)
		if reverse {
			return -d
		}
		return d
	})
}

func compareTorrentInfo(a, b torrentInfoDTO, field string) int {
	switch field {
	case "hash":
		return cmp.Compare(a.Hash, b.Hash)
	case "name":
		return cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	case "size":
		return cmp.Compare(a.Size, b.Size)
	case "progress":
		return cmp.Compare(a.Progress, b.Progress)
	case "dlspeed":
		return cmp.Compare(a.DLSpeed, b.DLSpeed)
	case "upspeed":
		return cmp.Compare(a.UPSpeed, b.UPSpeed)
	case "priority":
		return cmp.Compare(a.Priority, b.Priority)
	case "ratio":
		return cmp.Compare(a.Ratio, b.Ratio)
	case "eta":
		return cmp.Compare(a.ETA, b.ETA)
	case "state":
		return cmp.Compare(a.State, b.State)
	case "category":
		return cmp.Compare(a.Category, b.Category)
	case "added_on":
		return cmp.Compare(a.AddedOn, b.AddedOn)
	case "completion_on":
		return cmp.Compare(a.CompletionOn, b.CompletionOn)
	case "amount_left":
		return cmp.Compare(a.AmountLeft, b.AmountLeft)
	case "completed":
		return cmp.Compare(a.Completed, b.Completed)
	case "uploaded":
		return cmp.Compare(a.Uploaded, b.Uploaded)
	default:
		return cmp.Compare(a.AddedOn, b.AddedOn)
	}
}

func paginateTorrentInfos(items []torrentInfoDTO, offsetRaw, limitRaw string) []torrentInfoDTO {
	if offset, err := strconv.Atoi(strings.TrimSpace(offsetRaw)); err == nil && offset != 0 {
		if offset < 0 {
			offset = max(len(items)+offset, 0)
		}
		if offset >= len(items) {
			return []torrentInfoDTO{}
		}
		items = items[offset:]
	}
	if limit, err := strconv.Atoi(strings.TrimSpace(limitRaw)); err == nil && limit > 0 && limit < len(items) {
		items = items[:limit]
	}
	return items
}

func (h *Handler) handleTorrentProperties(w http.ResponseWriter, r *http.Request) {
	t, err := h.resolveSingleTaskByHash(r.Context(), r.URL.Query().Get("hash"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, mapTorrentProperties(t, h.clock()))
}

func (h *Handler) handleTorrentTrackers(w http.ResponseWriter, r *http.Request) {
	t, err := h.resolveSingleTaskByHash(r.Context(), r.URL.Query().Get("hash"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	live, err := h.backend.Trackers(r.Context(), t.ID)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	isPrivate := extractTorrentMetaFields(t).isPrivate
	var btInfo compat.BTRuntimeInfo
	if h.btRuntimeInfoFunc != nil {
		btInfo = h.btRuntimeInfoFunc()
	}
	out := make([]trackerDTO, 0, 3+len(live))
	out = append(out, syntheticTrackerRow("** [DHT] **", isPrivate, btInfo.EnableDHT))
	out = append(out, syntheticTrackerRow("** [PeX] **", isPrivate, btInfo.EnablePEX))
	out = append(out, syntheticTrackerRow("** [LSD] **", isPrivate, btInfo.EnableLPD))
	for _, tr := range live {
		out = append(out, trackerDTO{
			URL: redact.TrackerURL(tr.URL), Status: mapTrackerStatus(tr.Status), Tier: tr.Tier,
			NumPeers: tr.NumPeers, NumSeeds: tr.NumSeeds, NumLeeches: tr.NumLeeches,
			NumDownloaded: tr.NumDownloaded, Msg: redact.Text(tr.Message),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func syntheticTrackerRow(label string, isPrivate, enabled bool) trackerDTO {
	if isPrivate {
		return trackerDTO{URL: label, Status: 0, Tier: -1, Msg: "This torrent is private"}
	}
	st := 0
	if enabled {
		st = 2
	}
	return trackerDTO{URL: label, Status: st, Tier: -1}
}

func (h *Handler) handleTorrentFiles(w http.ResponseWriter, r *http.Request) {
	t, err := h.resolveSingleTaskByHash(r.Context(), r.URL.Query().Get("hash"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	filterIdx, err := parseIndexesParam(r.URL.Query().Get("indexes"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	isSeed := isDownloadComplete(t)
	pieceLen, numPieces := t.Progress.PieceLength, t.Progress.NumPieces
	out := make([]torrentFileDTO, 0, len(t.Files))
	var offset int64
	for i, f := range t.Files {
		size := max(f.Length, 0)
		pr := filePieceRange(offset, size, pieceLen, numPieces)
		offset += size
		idx := f.Index
		if idx < 0 {
			idx = i
		}
		if filterIdx != nil {
			if _, ok := filterIdx[idx]; !ok {
				continue
			}
		}
		completed := f.CompletedLength
		if i < len(t.Metrics.FileCompletedLengths) {
			completed = max(completed, t.Metrics.FileCompletedLengths[i])
		}
		prog := fileProgress(f, completed, isSeed)
		out = append(out, torrentFileDTO{
			Index: idx, Name: f.RelPath.SlashPath(), Size: size, Progress: prog,
			Priority: mapTaskFilePriority(f), IsSeed: isSeed, PieceRange: pr, Availability: prog,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleTorrentPieceStates(w http.ResponseWriter, r *http.Request) {
	t, err := h.resolveSingleTaskByHash(r.Context(), r.URL.Query().Get("hash"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	n := t.Progress.NumPieces
	if n <= 0 {
		writeJSON(w, http.StatusOK, []int{})
		return
	}
	states := make([]int, n)
	allDone := isDownloadComplete(t)
	for i := range n {
		if allDone || (i/8 < len(t.Progress.Bitfield) && t.Progress.Bitfield[i/8]&(1<<(7-uint(i%8))) != 0) {
			states[i] = 2
		}
	}
	writeJSON(w, http.StatusOK, states)
}

func (h *Handler) resolveSingleTaskByHash(ctx context.Context, rawHash string) (*task.Task, error) {
	hash := strings.TrimSpace(rawHash)
	if hash == "" || strings.EqualFold(hash, "all") || strings.ContainsRune(hash, '|') {
		return nil, fmt.Errorf("%w: valid hash parameter is required", ErrBadRequest)
	}
	matched, err := compat.ResolveBTTasksByHashes(ctx, h.backend, hash)
	if err != nil {
		return nil, err
	}
	if len(matched) == 0 {
		return nil, engine.ErrNotFound
	}
	return matched[0], nil
}

func parseIndexesParam(raw string) (map[int]struct{}, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	out := make(map[int]struct{})
	for part := range strings.SplitSeq(trimmed, "|") {
		idx, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || idx < 0 {
			return nil, fmt.Errorf("%w: invalid indexes parameter", ErrBadRequest)
		}
		out[idx] = struct{}{}
	}
	return out, nil
}

func fileProgress(f task.TaskFile, completed int64, isSeed bool) float64 {
	if isSeed && f.Selected {
		return 1.0
	}
	if f.Length <= 0 {
		return 0.0
	}
	return min(max(float64(completed)/float64(f.Length), 0.0), 1.0)
}

func filePieceRange(offset, size, pieceLen int64, numPieces int) [2]int {
	if pieceLen <= 0 || numPieces <= 0 {
		return [2]int{0, 0}
	}
	start := min(int(offset/pieceLen), numPieces-1)
	if size <= 0 {
		return [2]int{start, start}
	}
	end := min(int((offset+size-1)/pieceLen), numPieces-1)
	return [2]int{start, end}
}
