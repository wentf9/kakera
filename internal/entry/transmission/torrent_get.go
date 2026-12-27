package transmission

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

const finalizingMaxPercent = 0.9999

type (
	torrentGetArgs struct {
		IDs    jsontext.Value `json:"ids"`
		Fields []string       `json:"fields"`
		Format string         `json:"format"`
	}
	torrentFieldNeeds struct {
		fields   map[string]struct{}
		options  bool
		trackers bool
		peers    bool
	}
	torrentLazyData struct {
		effOpts  option.EffectiveTaskOptions
		trackers []engine.TrackerInfo
		peers    []engine.PeerInfo
		hasPeers bool
	}
	torrentMetrics struct {
		totalSize, sizeWhenDone, leftUntilDone, downloaded, uploaded int64
		percentDone                                                  float64
	}
)

func (h *Handler) handleTorrentGet(ctx context.Context, rawArgs jsontext.Value) (any, error) {
	var args torrentGetArgs
	if err := decodeOptionalArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	if args.Fields == nil {
		return nil, fmt.Errorf("%w: no fields specified", ErrBadRequest)
	}
	if args.Format != "" && args.Format != "objects" {
		return nil, fmt.Errorf("%w: unsupported format %q", ErrBadRequest, args.Format)
	}
	allBT, err := compat.ListBTTasks(ctx, h.backend)
	if err != nil {
		return nil, err
	}
	matched, err := h.ids.ResolveIDs(allBT, args.IDs)
	if err != nil {
		return nil, err
	}
	needs := analyzeTorrentFieldNeeds(args.Fields)
	torrents := make([]map[string]any, 0, len(matched))
	for _, t := range matched {
		id, _ := h.ids.ID(t.ID)
		lazy, err := h.fetchTorrentLazyData(ctx, t, needs)
		if err != nil {
			return nil, err
		}
		torrents = append(torrents, projectTorrent(t, id, needs, lazy))
	}
	resp := map[string]any{"torrents": torrents}
	if recent, err := isRecentlyActiveSelector(args.IDs); err == nil && recent {
		resp["removed"] = []int32{}
	}
	return resp, nil
}

func isRecentlyActiveSelector(raw jsontext.Value) (bool, error) {
	if raw.Kind() != '"' {
		return false, nil
	}
	var s string
	if err := jsonv2.Unmarshal(raw, &s); err != nil {
		return false, err
	}
	return s == "recently-active", nil
}

func analyzeTorrentFieldNeeds(fields []string) torrentFieldNeeds {
	n := torrentFieldNeeds{fields: make(map[string]struct{}, len(fields))}
	for _, f := range fields {
		n.fields[f] = struct{}{}
		switch f {
		case "seedRatioLimit", "seedRatioMode", "seedIdleLimit", "seedIdleMode",
			"downloadLimit", "downloadLimited", "uploadLimit", "uploadLimited", "sequentialDownload":
			n.options = true
		case "trackers", "trackerStats":
			n.trackers = true
		case "peers", "peersSendingToUs", "peersGettingFromUs":
			n.peers = true
		}
	}
	return n
}

func (n torrentFieldNeeds) want(field string) bool {
	_, ok := n.fields[field]
	return ok
}

func (h *Handler) fetchTorrentLazyData(ctx context.Context, t *task.Task, needs torrentFieldNeeds) (torrentLazyData, error) {
	var data torrentLazyData
	if needs.options {
		eff, err := h.backend.EffectiveOptions(ctx, t.ID)
		if err != nil && !errors.Is(err, engine.ErrNotFound) {
			return data, err
		}
		data.effOpts = eff
	}
	if needs.trackers {
		trs, err := h.backend.Trackers(ctx, t.ID)
		if err != nil && !errors.Is(err, engine.ErrNotFound) {
			return data, err
		}
		data.trackers = trs
	}
	if needs.peers {
		peers, err := h.backend.Peers(ctx, t.ID)
		if err != nil && !errors.Is(err, engine.ErrNotFound) {
			return data, err
		}
		data.peers, data.hasPeers = peers, true
	}
	return data, nil
}

func projectTorrent(t *task.Task, id int32, needs torrentFieldNeeds, lazy torrentLazyData) map[string]any {
	out := make(map[string]any, len(needs.fields))
	m := computeTorrentMetrics(t)
	projectCoreFields(out, t, id, m, needs)
	projectOptionFields(out, t, lazy.effOpts, needs)
	projectFileFields(out, t, needs)
	projectTrackerFields(out, lazy.trackers, needs)
	projectPeerFields(out, t, lazy, needs)
	return out
}

func projectCoreFields(out map[string]any, t *task.Task, id int32, m torrentMetrics, needs torrentFieldNeeds) {
	name := t.Name
	if name == "" {
		name = compat.TaskHash(t)
	}
	doneAt, _ := t.CompletedAt.Get()
	errCode := 0
	if t.State == task.StateError || t.ErrorKind.IsError() || t.ErrorMessage != "" {
		errCode = 3
	}
	stalled := (t.State == task.StateActive || t.State == task.StateSeeding) && t.Metrics.DownloadSpeed == 0 && t.Metrics.UploadSpeed == 0
	finished := t.State == task.StateCompleted || (t.State == task.StatePaused && t.CompletedAt.IsSome())
	for k, v := range map[string]any{
		"id": id, "hashString": compat.TaskHash(t), "name": name, "status": torrentStatus(t),
		"totalSize": m.totalSize, "sizeWhenDone": m.sizeWhenDone, "leftUntilDone": m.leftUntilDone,
		"downloadedEver": m.downloaded, "uploadedEver": m.uploaded, "percentDone": m.percentDone,
		"recheckProgress": computeRecheckProgress(t, m.totalSize),
		"rateDownload":    max(int64(0), t.Metrics.DownloadSpeed), "rateUpload": max(int64(0), t.Metrics.UploadSpeed),
		"eta": computeETA(t, m.leftUntilDone), "uploadRatio": computeUploadRatio(m),
		"downloadDir": t.TargetDir.Raw(), "addedDate": unixOrZero(t.CreatedAt),
		"activityDate": unixOrZero(t.UpdatedAt), "doneDate": unixOrZero(doneAt),
		"isFinished": finished, "isStalled": stalled, "error": errCode,
		"queuePosition": t.QueueOrder, "fileCount": len(t.Files),
	} {
		if needs.want(k) {
			out[k] = v
		}
	}
	if needs.want("isPrivate") {
		private := false
		if len(t.MetaBlob) > 0 {
			if meta, err := task.ParseTorrentMeta(t.MetaBlob); err == nil {
				private = meta.Private
			}
		}
		out["isPrivate"] = private
	}
	if needs.want("errorString") {
		msg := redact.Text(t.ErrorMessage)
		if msg == "" && t.ErrorKind.IsError() {
			msg = t.ErrorKind.String()
		}
		out["errorString"] = msg
	}
	if needs.want("labels") {
		labels := make([]string, len(t.Tags))
		for i, tag := range t.Tags {
			labels[i] = tag.String()
		}
		out["labels"] = labels
	}
	if needs.want("magnetLink") {
		out["magnetLink"] = compat.RedactedMagnetURI(t)
	}
}

func projectOptionFields(out map[string]any, t *task.Task, eff option.EffectiveTaskOptions, needs torrentFieldNeeds) {
	if !needs.options {
		return
	}
	ratioMode, ratioLimit := 0, eff.SeedRatio
	if r, ok := t.Options.SeedRatio.Get(); ok {
		if r == 0 {
			ratioMode, ratioLimit = 2, 0
		} else {
			ratioMode, ratioLimit = 1, r
		}
	}
	// 3-state SeedTime projection: Unlimited -> mode 2 (0); Duration -> mode 1; None -> mode 0 (inherit global).
	idleMode, idleLimit := 0, int64(0)
	if st, ok := t.Options.SeedTime.Get(); ok {
		if st.IsUnlimited() {
			idleMode, idleLimit = 2, 0
		} else if dur, ok := st.Duration(); ok {
			idleMode, idleLimit = 1, seedTimeToMinutes(dur)
		}
	} else if dur, ok := eff.SeedTime.Duration(); ok {
		idleLimit = seedTimeToMinutes(dur)
	}
	dlKB, dlLim := bytesPerSecToKBps(eff.MaxDownloadLimit.BytesPerSec())
	ulKB, ulLim := bytesPerSecToKBps(eff.MaxUploadLimit.BytesPerSec())
	for k, v := range map[string]any{
		"seedRatioMode": ratioMode, "seedRatioLimit": ratioLimit,
		"seedIdleMode": idleMode, "seedIdleLimit": idleLimit,
		"downloadLimit": dlKB, "downloadLimited": dlLim,
		"uploadLimit": ulKB, "uploadLimited": ulLim,
		"sequentialDownload": eff.SequentialDownload,
	} {
		if needs.want(k) {
			out[k] = v
		}
	}
}

func projectFileFields(out map[string]any, t *task.Task, needs torrentFieldNeeds) {
	if !needs.want("files") && !needs.want("fileStats") && !needs.want("wanted") && !needs.want("priorities") {
		return
	}
	files, stats := make([]map[string]any, len(t.Files)), make([]map[string]any, len(t.Files))
	wanted, prios := make([]int, len(t.Files)), make([]int, len(t.Files))
	for i, f := range t.Files {
		length := max(int64(0), f.Length)
		done := fileCompletedBytes(t, i, f, length)
		prio := mapFilePriority(f.Priority)
		files[i] = map[string]any{"bytesCompleted": done, "length": length, "name": f.RelPath.SlashPath()}
		stats[i] = map[string]any{"bytesCompleted": done, "wanted": f.Selected, "priority": prio}
		if f.Selected {
			wanted[i] = 1
		}
		prios[i] = prio
	}
	for k, v := range map[string]any{"files": files, "fileStats": stats, "wanted": wanted, "priorities": prios} {
		if needs.want(k) {
			out[k] = v
		}
	}
}

func projectTrackerFields(out map[string]any, trs []engine.TrackerInfo, needs torrentFieldNeeds) {
	if !needs.trackers {
		return
	}
	if needs.want("trackers") {
		list := make([]map[string]any, len(trs))
		for i, tr := range trs {
			list[i] = map[string]any{"id": i, "announce": redact.TrackerURL(tr.URL), "scrape": "", "tier": tr.Tier}
		}
		out["trackers"] = list
	}
	if needs.want("trackerStats") {
		stats := make([]map[string]any, len(trs))
		for i, tr := range trs {
			stats[i] = map[string]any{
				"id": i, "announce": redact.TrackerURL(tr.URL), "tier": tr.Tier,
				"announceState": trackerAnnounceState(tr.Status), "hasAnnounced": !tr.LastAnnounceAt.IsZero(),
				"lastAnnounceSucceeded": tr.AnnounceSuccess, "lastAnnounceResult": redact.Text(tr.Message),
				"lastAnnounceTime": unixOrZero(tr.LastAnnounceAt), "nextAnnounceTime": unixOrZero(tr.NextAnnounceAt),
				"lastAnnouncePeerCount": tr.NumPeers, "seederCount": tr.NumSeeds,
				"leecherCount": tr.NumLeeches, "downloadCount": tr.NumDownloaded,
			}
		}
		out["trackerStats"] = stats
	}
}

func projectPeerFields(out map[string]any, t *task.Task, lazy torrentLazyData, needs torrentFieldNeeds) {
	if needs.want("peersConnected") {
		conn := max(0, t.Metrics.Connections)
		if lazy.hasPeers && len(lazy.peers) > conn {
			conn = len(lazy.peers)
		}
		out["peersConnected"] = conn
	}
	if !needs.peers {
		return
	}
	peers := make([]map[string]any, len(lazy.peers))
	var sending, getting int
	for i, p := range lazy.peers {
		if p.DownloadSpeed > 0 {
			sending++
		}
		if p.UploadSpeed > 0 {
			getting++
		}
		prog := 0.0
		if p.Seeder {
			prog = 1.0
		}
		peers[i] = map[string]any{
			"address": p.IP, "port": p.Port, "clientName": "",
			"isUploadingTo": p.UploadSpeed > 0, "isDownloadingFrom": p.DownloadSpeed > 0,
			"rateToClient": max(int64(0), p.DownloadSpeed), "rateToPeer": max(int64(0), p.UploadSpeed),
			"clientIsChoked": p.PeerChoking, "peerIsChoked": p.AmChoking, "progress": prog,
		}
	}
	for k, v := range map[string]any{"peers": peers, "peersSendingToUs": sending, "peersGettingFromUs": getting} {
		if needs.want(k) {
			out[k] = v
		}
	}
}

func computeTorrentMetrics(t *task.Task) torrentMetrics {
	total := max(int64(0), t.Progress.TotalLength)
	var fileTotal, selectedTotal int64
	for _, f := range t.Files {
		fl := max(int64(0), f.Length)
		fileTotal += fl
		if f.Selected {
			selectedTotal += fl
		}
	}
	if total == 0 && fileTotal > 0 {
		total = fileTotal
	}
	sizeWhenDone := total
	if len(t.Files) > 0 {
		sizeWhenDone = selectedTotal
	}
	downloaded, uploaded := max(int64(0), t.Progress.CompletedLength), max(int64(0), t.Progress.UploadedLength)
	var left int64
	var pct float64
	switch {
	case t.State == task.StateCompleted || t.State == task.StateSeeding:
		left, pct = 0, 1.0
	case t.State == task.StateFinalizing:
		// Keep leftUntilDone > 0 and percentDone < 1.0 while finalizing so *arr waits for atomic commit to TargetDir.
		left = max(int64(1), sizeWhenDone-downloaded)
		if sizeWhenDone > 0 {
			pct = min(finalizingMaxPercent, max(0.0, float64(downloaded)/float64(sizeWhenDone)))
		} else {
			pct = finalizingMaxPercent
		}
	case t.CompletedAt.IsSome():
		left, pct = 0, 1.0
	case sizeWhenDone > 0:
		left = max(int64(0), sizeWhenDone-downloaded)
		pct = min(1.0, max(0.0, float64(downloaded)/float64(sizeWhenDone)))
	}
	return torrentMetrics{total, sizeWhenDone, left, downloaded, uploaded, pct}
}

func torrentStatus(t *task.Task) int {
	switch t.State {
	case task.StatePaused, task.StateCompleted, task.StateError, task.StateInvalid, task.StateRemoved:
		return 0
	case task.StateVerifying:
		return 2
	case task.StatePending:
		if t.CompletedAt.IsSome() {
			return 5
		}
		return 3
	case task.StateResolving, task.StateActive, task.StateFinalizing:
		return 4
	case task.StateSeeding:
		return 6
	default:
		return 0
	}
}

func computeRecheckProgress(t *task.Task, totalSize int64) float64 {
	if t.State != task.StateVerifying || totalSize <= 0 {
		return 0
	}
	return min(1.0, max(0.0, float64(t.Metrics.VerifiedLength)/float64(totalSize)))
}

func computeETA(t *task.Task, left int64) int64 {
	if t.State != task.StateActive || left <= 0 || t.Metrics.DownloadSpeed <= 0 {
		return -1
	}
	return left / t.Metrics.DownloadSpeed
}

func computeUploadRatio(m torrentMetrics) float64 {
	if m.downloaded > 0 {
		return float64(m.uploaded) / float64(m.downloaded)
	}
	if m.totalSize > 0 && m.uploaded > 0 {
		return float64(m.uploaded) / float64(m.totalSize)
	}
	return 0
}

func fileCompletedBytes(t *task.Task, idx int, f task.TaskFile, length int64) int64 {
	if (t.State == task.StateCompleted || t.State == task.StateSeeding) && f.Selected {
		return length
	}
	done := max(int64(0), f.CompletedLength)
	if idx < len(t.Metrics.FileCompletedLengths) && t.Metrics.FileCompletedLengths[idx] > done {
		done = t.Metrics.FileCompletedLengths[idx]
	}
	return min(done, length)
}

func mapFilePriority(prio int) int {
	switch {
	case prio < task.FilePriorityNormal:
		return -1
	case prio > task.FilePriorityNormal:
		return 1
	default:
		return 0
	}
}

func trackerAnnounceState(st engine.TrackerStatus) int {
	switch st {
	case engine.TrackerStatusDisabled, engine.TrackerStatusInvalid:
		return 0
	case engine.TrackerStatusWorking, engine.TrackerStatusNotWorking:
		return 1
	case engine.TrackerStatusNotContacted:
		return 2
	case engine.TrackerStatusUpdating:
		return 3
	default:
		return 0
	}
}

func seedTimeToMinutes(d algebraic.Duration) int64 {
	if !d.IsPositive() {
		return 0
	}
	return max(int64(1), int64(d.Std()/time.Minute))
}

func unixOrZero(ts time.Time) int64 {
	if ts.IsZero() {
		return 0
	}
	return ts.Unix()
}
