package qbittorrent

import (
	"math/bits"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

const qbInfiniteETA int64 = 8640000

type torrentInfoDTO struct {
	AddedOn           int64   `json:"added_on"`
	AmountLeft        int64   `json:"amount_left"`
	AutoTMM           bool    `json:"auto_tmm"`
	Availability      float64 `json:"availability"`
	Category          string  `json:"category"`
	Completed         int64   `json:"completed"`
	CompletionOn      int64   `json:"completion_on"`
	ContentPath       string  `json:"content_path"`
	DLLimit           int64   `json:"dl_limit"`
	DLSpeed           int64   `json:"dlspeed"`
	Downloaded        int64   `json:"downloaded"`
	DownloadedSession int64   `json:"downloaded_session"`
	ETA               int64   `json:"eta"`
	ForceStart        bool    `json:"force_start"`
	Hash              string  `json:"hash"`
	InfoHashV1        string  `json:"infohash_v1"`
	InfoHashV2        string  `json:"infohash_v2"`
	MagnetURI         string  `json:"magnet_uri"`
	MaxRatio          float64 `json:"max_ratio"`
	MaxSeedingTime    int64   `json:"max_seeding_time"`
	Name              string  `json:"name"`
	NumComplete       int     `json:"num_complete"`
	NumIncomplete     int     `json:"num_incomplete"`
	NumLeechs         int     `json:"num_leechs"`
	NumSeeds          int     `json:"num_seeds"`
	Priority          int64   `json:"priority"`
	Progress          float64 `json:"progress"`
	Ratio             float64 `json:"ratio"`
	RatioLimit        float64 `json:"ratio_limit"`
	RootPath          string  `json:"root_path"`
	SavePath          string  `json:"save_path"`
	SeedingTime       int64   `json:"seeding_time"`
	SeedingTimeLimit  int64   `json:"seeding_time_limit"`
	SeqDL             bool    `json:"seq_dl"`
	Size              int64   `json:"size"`
	State             string  `json:"state"`
	SuperSeeding      bool    `json:"super_seeding"`
	Tags              string  `json:"tags"`
	TimeActive        int64   `json:"time_active"`
	TotalSize         int64   `json:"total_size"`
	Tracker           string  `json:"tracker"`
	UPLimit           int64   `json:"up_limit"`
	Uploaded          int64   `json:"uploaded"`
	UploadedSession   int64   `json:"uploaded_session"`
	UPSpeed           int64   `json:"upspeed"`
}

type (
	torrentPropertiesDTO struct {
		SavePath               string  `json:"save_path"`
		CreationDate           int64   `json:"creation_date"`
		PieceSize              int64   `json:"piece_size"`
		Comment                string  `json:"comment"`
		TotalWasted            int64   `json:"total_wasted"`
		TotalUploaded          int64   `json:"total_uploaded"`
		TotalUploadedSession   int64   `json:"total_uploaded_session"`
		TotalDownloaded        int64   `json:"total_downloaded"`
		TotalDownloadedSession int64   `json:"total_downloaded_session"`
		UPLimit                int64   `json:"up_limit"`
		DLLimit                int64   `json:"dl_limit"`
		TimeElapsed            int64   `json:"time_elapsed"`
		SeedingTime            int64   `json:"seeding_time"`
		NbConnections          int     `json:"nb_connections"`
		NbConnectionsLimit     int     `json:"nb_connections_limit"`
		ShareRatio             float64 `json:"share_ratio"`
		AdditionDate           int64   `json:"addition_date"`
		CompletionDate         int64   `json:"completion_date"`
		CreatedBy              string  `json:"created_by"`
		DLSpeedAvg             int64   `json:"dl_speed_avg"`
		DLSpeed                int64   `json:"dl_speed"`
		ETA                    int64   `json:"eta"`
		LastSeen               int64   `json:"last_seen"`
		Peers                  int     `json:"peers"`
		PeersTotal             int     `json:"peers_total"`
		PiecesHave             int     `json:"pieces_have"`
		PiecesNum              int     `json:"pieces_num"`
		Reannounce             int64   `json:"reannounce"`
		Seeds                  int     `json:"seeds"`
		SeedsTotal             int     `json:"seeds_total"`
		TotalSize              int64   `json:"total_size"`
		UPSpeedAvg             int64   `json:"up_speed_avg"`
		UPSpeed                int64   `json:"up_speed"`
		IsPrivate              bool    `json:"is_private"`
	}
	trackerDTO struct {
		URL           string `json:"url"`
		Status        int    `json:"status"`
		Tier          int    `json:"tier"`
		NumPeers      int    `json:"num_peers"`
		NumSeeds      int    `json:"num_seeds"`
		NumLeeches    int    `json:"num_leeches"`
		NumDownloaded int    `json:"num_downloaded"`
		Msg           string `json:"msg"`
	}
	torrentFileDTO struct {
		Index        int     `json:"index"`
		Name         string  `json:"name"`
		Size         int64   `json:"size"`
		Progress     float64 `json:"progress"`
		Priority     int     `json:"priority"`
		IsSeed       bool    `json:"is_seed"`
		PieceRange   [2]int  `json:"piece_range"`
		Availability float64 `json:"availability"`
	}
)

func mapTaskState(t *task.Task) string {
	done := t.CompletedAt.IsSome() || (t.Progress.TotalLength > 0 && t.Progress.CompletedLength >= t.Progress.TotalLength)
	switch t.State {
	case task.StateCompleted:
		return "pausedUP"
	case task.StateFinalizing:
		return "moving"
	case task.StateSeeding:
		if t.Metrics.UploadSpeed > 0 {
			return "uploading"
		}
		return "stalledUP"
	case task.StateActive:
		if t.Metrics.DownloadSpeed > 0 {
			return "downloading"
		}
		return "stalledDL"
	case task.StateResolving:
		return "metaDL"
	case task.StateVerifying:
		if done {
			return "checkingUP"
		}
		return "checkingDL"
	case task.StatePending:
		if t.CompletedAt.IsSome() {
			return "queuedUP"
		}
		return "queuedDL"
	case task.StatePaused:
		if t.CompletedAt.IsSome() {
			return "pausedUP"
		}
		return "pausedDL"
	case task.StateError:
		return "error"
	case task.StateRemoved, task.StateInvalid:
		return "unknown"
	default:
		return "unknown"
	}
}

func isDownloadComplete(t *task.Task) bool {
	if t.State == task.StateCompleted || t.State == task.StateSeeding {
		return true
	}
	return t.CompletedAt.IsSome() && t.State != task.StateFinalizing && t.State != task.StateVerifying && t.State != task.StateError
}

func mapTorrentInfo(t *task.Task, snap engine.GlobalRuntimeSnapshot, now time.Time) torrentInfoDTO {
	total := max(t.Progress.TotalLength, 0)
	completed := max(t.Progress.CompletedLength, 0)
	uploaded := max(t.Progress.UploadedLength, 0)
	done := isDownloadComplete(t)
	if done && total > 0 {
		completed = total
	}
	amountLeft := max(total-completed, 0)
	if done {
		amountLeft = 0
	}
	progress := computeProgress(t.State, done, total, completed)
	eta := computeETA(amountLeft, t.Metrics.DownloadSpeed)
	ratio := computeRatio(total, completed, uploaded)
	contentPath, rootPath := compat.ComputeContentAndRootPath(t)
	ihV1, ihV2 := extractInfoHashes(t)
	ratioLim, maxRatio, seedTimeLim, maxSeedTime := projectSeedLimits(t, snap)
	catStr := ""
	if cat, ok := t.Category.Get(); ok {
		catStr = cat.String()
	}
	addedOn, completionOn, timeActive, seedingTime := computeTimestamps(t, now)
	return torrentInfoDTO{
		AddedOn: addedOn, AmountLeft: amountLeft, AutoTMM: false, Availability: progress,
		Category: catStr, Completed: completed, CompletionOn: completionOn, ContentPath: contentPath,
		DLLimit: t.Options.MaxDownloadLimit.OrElse(option.UnlimitedByteRate()).BytesPerSec(),
		DLSpeed: t.Metrics.DownloadSpeed, Downloaded: completed, DownloadedSession: completed,
		ETA: eta, Hash: compat.TaskHash(t), InfoHashV1: ihV1, InfoHashV2: ihV2,
		MagnetURI: compat.RedactedMagnetURI(t), MaxRatio: maxRatio, MaxSeedingTime: maxSeedTime,
		Name: t.Name, NumComplete: t.Metrics.NumSeeders, NumSeeds: t.Metrics.NumSeeders,
		NumLeechs: max(t.Metrics.Connections-t.Metrics.NumSeeders, 0),
		Priority:  t.QueueOrder, Progress: progress, Ratio: ratio, RatioLimit: ratioLim,
		RootPath: rootPath, SavePath: t.TargetDir.Raw(), SeedingTime: seedingTime,
		SeedingTimeLimit: seedTimeLim, SeqDL: t.Options.SequentialDownload.OrElse(false),
		Size: total, State: mapTaskState(t), Tags: joinTaskTags(t.Tags),
		TimeActive: timeActive, TotalSize: total, Tracker: firstRedactedTracker(t.MetaBlob),
		UPLimit:  t.Options.MaxUploadLimit.OrElse(option.UnlimitedByteRate()).BytesPerSec(),
		Uploaded: uploaded, UploadedSession: uploaded, UPSpeed: t.Metrics.UploadSpeed,
	}
}

func computeProgress(state task.TaskStateKind, done bool, total, completed int64) float64 {
	if done {
		return 1.0
	}
	if total <= 0 {
		return 0.0
	}
	p := min(max(float64(completed)/float64(total), 0.0), 1.0)
	if state == task.StateFinalizing && p >= 1.0 {
		return 0.9999
	}
	return p
}

func computeETA(amountLeft, dlSpeed int64) int64 {
	if amountLeft > 0 && dlSpeed > 0 {
		return min(amountLeft/dlSpeed, qbInfiniteETA)
	}
	return qbInfiniteETA
}

func computeRatio(total, completed, uploaded int64) float64 {
	if completed > 0 {
		return float64(uploaded) / float64(completed)
	}
	if total > 0 {
		return float64(uploaded) / float64(total)
	}
	return 0.0
}

func computeTimestamps(t *task.Task, now time.Time) (addedOn, completionOn, timeActive, seedingTime int64) {
	if !t.CreatedAt.IsZero() {
		addedOn = t.CreatedAt.Unix()
		if now.After(t.CreatedAt) {
			timeActive = int64(now.Sub(t.CreatedAt) / time.Second)
		}
	}
	if c, ok := t.CompletedAt.Get(); ok && !c.IsZero() {
		completionOn = c.Unix()
		if now.After(c) {
			seedingTime = int64(now.Sub(c) / time.Second)
		}
	}
	return addedOn, completionOn, timeActive, seedingTime
}

func projectSeedLimits(t *task.Task, snap engine.GlobalRuntimeSnapshot) (ratioLim, maxRatio float64, seedTimeLim, maxSeedTime int64) {
	ratioLim, maxRatio = -2.0, -1.0
	if r, ok := t.Options.SeedRatio.Get(); ok {
		if r <= 0 {
			ratioLim, maxRatio = -1.0, -1.0
		} else {
			ratioLim, maxRatio = r, r
		}
	} else if snap.Options.SeedRatio > 0 {
		maxRatio = snap.Options.SeedRatio
	}
	seedTimeLim, maxSeedTime = -2, -1
	if st, ok := t.Options.SeedTime.Get(); ok {
		if st.IsUnlimited() {
			seedTimeLim, maxSeedTime = -1, -1
		} else if dur, hasDur := st.Duration(); hasDur {
			mins := durationToSeedMinutes(dur.Std())
			seedTimeLim, maxSeedTime = mins, mins
		}
	} else if dur, hasDur := snap.Options.SeedTime.Duration(); hasDur {
		maxSeedTime = durationToSeedMinutes(dur.Std())
	}
	return ratioLim, maxRatio, seedTimeLim, maxSeedTime
}

func durationToSeedMinutes(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return max(int64(d/time.Minute), 1)
}

func extractInfoHashes(t *task.Task) (v1, v2 string) {
	if ih, ok := t.InfoHash.Get(); ok && ih.IsValid() {
		if ih.Version() == 2 {
			return "", strings.ToLower(ih.String())
		}
		return strings.ToLower(ih.String()), ""
	}
	return "", ""
}

func firstRedactedTracker(metaBlob []byte) string {
	if len(metaBlob) == 0 {
		return ""
	}
	if dm, err := task.ParseTorrentDisplayMeta(metaBlob); err == nil {
		for _, tier := range dm.AnnounceList {
			for _, tr := range tier {
				if tr != "" {
					return redact.TrackerURL(tr)
				}
			}
		}
	}
	return ""
}

func joinTaskTags(tags []task.TagName) string {
	if len(tags) == 0 {
		return ""
	}
	parts := make([]string, len(tags))
	for i, tg := range tags {
		parts[i] = tg.String()
	}
	return strings.Join(parts, ", ")
}

func mapTorrentProperties(t *task.Task, now time.Time) torrentPropertiesDTO {
	total := max(t.Progress.TotalLength, 0)
	completed := max(t.Progress.CompletedLength, 0)
	uploaded := max(t.Progress.UploadedLength, 0)
	done := isDownloadComplete(t)
	if done && total > 0 {
		completed = total
	}
	amountLeft := max(total-completed, 0)
	if done {
		amountLeft = 0
	}
	addedOn, completionOn, timeActive, seedingTime := computeTimestamps(t, now)
	meta := extractTorrentMetaFields(t)
	return torrentPropertiesDTO{
		SavePath: t.TargetDir.Raw(), CreationDate: meta.creationDate, PieceSize: meta.pieceLen, Comment: meta.comment,
		TotalUploaded: uploaded, TotalUploadedSession: uploaded, TotalDownloaded: completed,
		TotalDownloadedSession: completed,
		UPLimit:                t.Options.MaxUploadLimit.OrElse(option.UnlimitedByteRate()).BytesPerSec(),
		DLLimit:                t.Options.MaxDownloadLimit.OrElse(option.UnlimitedByteRate()).BytesPerSec(),
		TimeElapsed:            timeActive, SeedingTime: seedingTime, NbConnections: t.Metrics.Connections,
		ShareRatio: computeRatio(total, completed, uploaded), AdditionDate: addedOn,
		CompletionDate: completionOn, DLSpeed: t.Metrics.DownloadSpeed,
		ETA: computeETA(amountLeft, t.Metrics.DownloadSpeed), Peers: max(t.Metrics.Connections-t.Metrics.NumSeeders, 0),
		PiecesHave: countPiecesHave(t), PiecesNum: t.Progress.NumPieces,
		Seeds: t.Metrics.NumSeeders, TotalSize: total, UPSpeed: t.Metrics.UploadSpeed, IsPrivate: meta.isPrivate,
	}
}

func mapTrackerStatus(st engine.TrackerStatus) int {
	switch st {
	case engine.TrackerStatusDisabled, engine.TrackerStatusInvalid:
		return 0
	case engine.TrackerStatusNotContacted:
		return 1
	case engine.TrackerStatusWorking:
		return 2
	case engine.TrackerStatusUpdating:
		return 3
	case engine.TrackerStatusNotWorking:
		return 4
	default:
		return 0
	}
}

func mapTaskFilePriority(f task.TaskFile) int {
	if !f.Selected {
		return 0
	}
	switch {
	case f.Priority >= task.FilePriorityHighest:
		return 7
	case f.Priority == task.FilePriorityHigh:
		return 6
	default:
		return 1
	}
}

type torrentMetaSummary struct {
	isPrivate    bool
	creationDate int64
	comment      string
	pieceLen     int64
}

func extractTorrentMetaFields(t *task.Task) torrentMetaSummary {
	out := torrentMetaSummary{pieceLen: t.Progress.PieceLength}
	if len(t.MetaBlob) == 0 {
		return out
	}
	if meta, err := task.ParseTorrentMeta(t.MetaBlob); err == nil {
		if out.pieceLen <= 0 {
			out.pieceLen = meta.PieceLength
		}
		out.isPrivate = meta.Private
		out.creationDate = meta.CreationDate
		out.comment = redact.Text(meta.Comment)
		return out
	}
	if dm, err := task.ParseTorrentDisplayMeta(t.MetaBlob); err == nil {
		out.creationDate = dm.CreationDate
		out.comment = redact.Text(dm.Comment)
	}
	return out
}

func countPiecesHave(t *task.Task) int {
	if t.Progress.NumPieces <= 0 {
		return 0
	}
	if isDownloadComplete(t) {
		return t.Progress.NumPieces
	}
	have := 0
	for _, b := range t.Progress.Bitfield {
		have += bits.OnesCount8(b)
	}
	return min(have, t.Progress.NumPieces)
}
