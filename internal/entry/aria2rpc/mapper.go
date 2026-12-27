package aria2rpc

import (
	"cmp"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

type GlobalStatDTO struct {
	DownloadSpeed   string `json:"downloadSpeed"`
	UploadSpeed     string `json:"uploadSpeed"`
	NumActive       string `json:"numActive"`
	NumWaiting      string `json:"numWaiting"`
	NumStopped      string `json:"numStopped"`
	NumStoppedTotal string `json:"numStoppedTotal"`
}

type VersionDTO struct {
	Version         string   `json:"version"`
	EnabledFeatures []string `json:"enabledFeatures"`
}

type URIDTO struct {
	URI    string `json:"uri"`
	Status string `json:"status"`
}

type FileDTO struct {
	Index           string   `json:"index"`
	Path            string   `json:"path"`
	Length          string   `json:"length"`
	CompletedLength string   `json:"completedLength"`
	Selected        string   `json:"selected"`
	URIs            []URIDTO `json:"uris"`
}

type PeerDTO struct {
	PeerID        string `json:"peerId"`
	IP            string `json:"ip"`
	Port          string `json:"port"`
	Bitfield      string `json:"bitfield"`
	AmChoking     string `json:"amChoking"`
	PeerChoking   string `json:"peerChoking"`
	Seeder        string `json:"seeder"`
	DownloadSpeed string `json:"downloadSpeed"`
	UploadSpeed   string `json:"uploadSpeed"`
}

type ServerDTO struct {
	URI           string `json:"uri"`
	CurrentURI    string `json:"currentUri"`
	DownloadSpeed string `json:"downloadSpeed"`
}

type FileServersDTO struct {
	Index   string      `json:"index"`
	Servers []ServerDTO `json:"servers"`
}

func MapTaskState(state task.TaskStateKind) (string, error) {
	switch state {
	case task.StatePending:
		return "waiting", nil
	case task.StateResolving, task.StateActive, task.StateVerifying, task.StateFinalizing, task.StateSeeding:
		return "active", nil
	case task.StatePaused:
		return "paused", nil
	case task.StateCompleted:
		return "complete", nil
	case task.StateError:
		return "error", nil
	case task.StateRemoved:
		return "removed", nil
	default:
		return "", fmt.Errorf("%w: invalid task state %v", engine.ErrIllegalState, state)
	}
}

func MapGlobalStat(stat engine.GlobalStat) GlobalStatDTO {
	return GlobalStatDTO{
		DownloadSpeed:   formatNonNegInt64(stat.DownloadSpeed),
		UploadSpeed:     formatNonNegInt64(stat.UploadSpeed),
		NumActive:       strconv.Itoa(max(stat.NumActive, 0)),
		NumWaiting:      strconv.Itoa(max(stat.NumWaiting, 0)),
		NumStopped:      strconv.Itoa(max(stat.NumStopped, 0)),
		NumStoppedTotal: strconv.Itoa(max(stat.NumStoppedTotal, 0)),
	}
}

func MapPeers(peers []engine.PeerInfo) []PeerDTO {
	out := make([]PeerDTO, len(peers))
	for i, p := range peers {
		out[i] = PeerDTO{
			PeerID:        p.PeerID,
			IP:            p.IP,
			Port:          strconv.Itoa(max(p.Port, 0)),
			Bitfield:      p.Bitfield,
			AmChoking:     strconv.FormatBool(p.AmChoking),
			PeerChoking:   strconv.FormatBool(p.PeerChoking),
			Seeder:        strconv.FormatBool(p.Seeder),
			DownloadSpeed: formatNonNegInt64(p.DownloadSpeed),
			UploadSpeed:   formatNonNegInt64(p.UploadSpeed),
		}
	}
	return out
}

func MapFileServers(servers []engine.ServerInfo) []FileServersDTO {
	if len(servers) == 0 {
		return []FileServersDTO{}
	}
	srvs := make([]ServerDTO, len(servers))
	for i, srv := range servers {
		cur := srv.CurrentURI
		if cur == "" {
			cur = srv.URI
		}
		srvs[i] = ServerDTO{
			URI:           redact.URL(srv.URI),
			CurrentURI:    redact.URL(cur),
			DownloadSpeed: formatNonNegInt64(srv.DownloadSpeed),
		}
	}
	return []FileServersDTO{{
		Index:   "1",
		Servers: srvs,
	}}
}

func MapTaskURIs(uris []string, state task.TaskStateKind) []URIDTO {
	out := make([]URIDTO, len(uris))
	status := "waiting"
	if state == task.StateActive || state == task.StateResolving {
		status = "used"
	}
	for i, u := range uris {
		out[i] = URIDTO{URI: redact.URL(u), Status: status}
	}
	return out
}

// MapTaskFiles omits magnet: URIs from files[].uris (matching aria2c) and synthesizes a placeholder entry pre-metadata so AriaNg displays the filename.
func MapTaskFiles(t *task.Task) []FileDTO {
	if t == nil {
		return []FileDTO{}
	}
	uris := MapTaskURIs(filterFileURIs(t), t.State)
	if len(t.Files) > 0 {
		out := make([]FileDTO, len(t.Files))
		for i, f := range t.Files {
			completed := f.CompletedLength
			if i < len(t.Metrics.FileCompletedLengths) && t.Metrics.FileCompletedLengths[i] > completed {
				completed = t.Metrics.FileCompletedLengths[i]
			}
			out[i] = FileDTO{
				Index:           strconv.Itoa(f.Index + 1),
				Path:            joinDirAndDest(t.TargetDir, f.RelPath),
				Length:          formatNonNegInt64(f.Length),
				CompletedLength: formatNonNegInt64(completed),
				Selected:        strconv.FormatBool(f.Selected),
				URIs:            cloneURIDTOs(uris),
			}
		}
		return out
	}
	if t.Name == "" && len(uris) == 0 {
		return []FileDTO{}
	}
	return []FileDTO{{
		Index:           "1",
		Path:            joinDirAndName(t.TargetDir, ensureValidUTF8(t.Name)),
		Length:          formatNonNegInt64(t.Progress.TotalLength),
		CompletedLength: formatNonNegInt64(t.Progress.CompletedLength),
		Selected:        "true",
		URIs:            uris,
	}}
}

func filterFileURIs(t *task.Task) []string {
	if t.Protocol != task.ProtocolBitTorrent || len(t.URIs) == 0 {
		return t.URIs
	}
	var out []string
	for _, u := range t.URIs {
		if isMagnetURI(u) {
			continue
		}
		out = append(out, u)
	}
	return out
}

func isMagnetURI(u string) bool {
	trimmed := strings.TrimSpace(u)
	const scheme = "magnet:"
	return len(trimmed) >= len(scheme) && strings.EqualFold(trimmed[:len(scheme)], scheme)
}

func MapTaskStatus(t *task.Task, keys []string) (map[string]any, error) {
	return mapTaskStatusWithTrackers(t, keys, nil)
}

func mapTaskStatusWithTrackers(t *task.Task, keys []string, liveTrackers []engine.TrackerInfo) (map[string]any, error) {
	if t == nil || !t.ID.IsValid() {
		return nil, fmt.Errorf("%w: missing or invalid task", engine.ErrInvalidTaskID)
	}
	status, err := MapTaskState(t.State)
	if err != nil {
		return nil, err
	}
	needBitTorrent := len(keys) == 0 || slices.Contains(keys, "bittorrent")
	full := buildFullTaskStatusMap(t, status, needBitTorrent, liveTrackers)
	if len(keys) == 0 {
		return full, nil
	}
	return projectStatusKeys(full, keys), nil
}

func buildFullTaskStatusMap(t *task.Task, status string, needBitTorrent bool, liveTrackers []engine.TrackerInfo) map[string]any {
	full := map[string]any{
		"gid":             t.ID.String(),
		"status":          status,
		"totalLength":     formatNonNegInt64(t.Progress.TotalLength),
		"completedLength": formatNonNegInt64(t.Progress.CompletedLength),
		"uploadLength":    formatNonNegInt64(t.Progress.UploadedLength),
		"downloadSpeed":   formatNonNegInt64(t.Metrics.DownloadSpeed),
		"uploadSpeed":     formatNonNegInt64(t.Metrics.UploadSpeed),
		"connections":     strconv.Itoa(max(t.Metrics.Connections, 0)),
		"dir":             t.TargetDir.Raw(),
		"files":           MapTaskFiles(t),
	}
	if t.State == task.StateVerifying {
		full["verifiedLength"] = formatNonNegInt64(t.Metrics.VerifiedLength)
	}
	populateBitfieldAndProtocolFields(full, t, needBitTorrent, liveTrackers)
	populateTaskErrorFields(full, t)
	return full
}

func populateBitfieldAndProtocolFields(full map[string]any, t *task.Task, needBitTorrent bool, liveTrackers []engine.TrackerInfo) {
	if t.Protocol == task.ProtocolBitTorrent {
		if len(t.Progress.Bitfield) > 0 {
			full["bitfield"] = hex.EncodeToString(t.Progress.Bitfield)
		}
		full["pieceLength"] = formatNonNegInt64(t.Progress.PieceLength)
		full["numPieces"] = strconv.Itoa(max(t.Progress.NumPieces, 0))
		if ih, ok := t.InfoHash.Get(); ok && ih.IsValid() {
			full["infoHash"] = ih.String()
		}
		full["numSeeders"] = strconv.Itoa(max(t.Metrics.NumSeeders, 0))
		full["seeder"] = strconv.FormatBool(t.State == task.StateSeeding)
		if needBitTorrent {
			if btMap := buildBitTorrentStatus(t, liveTrackers); len(btMap) > 0 {
				full["bittorrent"] = btMap
			}
		}
		return
	}
	bfHex, pieceLen, numPieces := interval.ProjectBitfield(t.Progress.TotalLength, t.Progress.Segments)
	if bfHex != "" {
		full["bitfield"] = bfHex
	}
	full["pieceLength"] = formatNonNegInt64(pieceLen)
	full["numPieces"] = strconv.Itoa(max(numPieces, 0))
}

func buildBitTorrentStatus(t *task.Task, liveTrackers []engine.TrackerInfo) map[string]any {
	btMap := make(map[string]any)
	if len(t.MetaBlob) > 0 {
		if meta, err := task.ParseTorrentDisplayMeta(t.MetaBlob); err == nil {
			if meta.Mode != "" {
				btMap["mode"] = meta.Mode
			}
			announceList := mergeLiveTrackers(redactAnnounceList(meta.AnnounceList), liveTrackers)
			if len(announceList) > 0 {
				btMap["announceList"] = announceList
			}
			if meta.CreationDate > 0 {
				btMap["creationDate"] = meta.CreationDate
			}
			if comment := redact.Text(meta.Comment); comment != "" {
				btMap["comment"] = ensureValidUTF8(comment)
			}
			infoName := t.Name
			if infoName == "" {
				infoName = meta.Name
			}
			if infoName != "" {
				btMap["info"] = map[string]any{"name": ensureValidUTF8(infoName)}
			}
			return btMap
		}
	}
	announceList := mergeLiveTrackers(extractMagnetAnnounceList(t.URIs), liveTrackers)
	if len(announceList) > 0 {
		btMap["announceList"] = announceList
	}
	if t.Name != "" {
		btMap["info"] = map[string]any{"name": ensureValidUTF8(t.Name)}
	}
	return btMap
}

func mergeLiveTrackers(announceList [][]string, live []engine.TrackerInfo) [][]string {
	if len(live) == 0 {
		return announceList
	}
	seen := make(map[string]struct{}, len(announceList)+len(live))
	for _, tier := range announceList {
		for _, u := range tier {
			seen[u] = struct{}{}
		}
	}
	sorted := slices.Clone(live)
	slices.SortStableFunc(sorted, func(a, b engine.TrackerInfo) int {
		return cmp.Compare(a.Tier, b.Tier)
	})
	var curTier int
	var curGroup []string
	flush := func() {
		if len(curGroup) > 0 {
			announceList = append(announceList, curGroup)
			curGroup = nil
		}
	}
	for i, tr := range sorted {
		redacted := redact.TrackerURL(tr.URL)
		if redacted == "" {
			continue
		}
		if _, dup := seen[redacted]; dup {
			continue
		}
		seen[redacted] = struct{}{}
		if len(curGroup) > 0 && (i == 0 || tr.Tier != curTier) {
			flush()
		}
		curTier = tr.Tier
		curGroup = append(curGroup, redacted)
	}
	flush()
	return announceList
}

func redactAnnounceList(tiers [][]string) [][]string {
	if len(tiers) == 0 {
		return nil
	}
	out := make([][]string, 0, len(tiers))
	for _, tier := range tiers {
		clean := make([]string, 0, len(tier))
		for _, u := range tier {
			if redacted := redact.TrackerURL(u); redacted != "" {
				clean = append(clean, redacted)
			}
		}
		if len(clean) > 0 {
			out = append(out, clean)
		}
	}
	return out
}

func extractMagnetAnnounceList(uris []string) [][]string {
	var tiers [][]string
	seen := make(map[string]struct{})
	for _, u := range uris {
		for _, tier := range task.ParseMagnetTrackers(u) {
			clean := make([]string, 0, len(tier))
			for _, tr := range tier {
				if _, dup := seen[tr]; dup {
					continue
				}
				seen[tr] = struct{}{}
				if redacted := redact.TrackerURL(tr); redacted != "" {
					clean = append(clean, redacted)
				}
			}
			if len(clean) > 0 {
				tiers = append(tiers, clean)
			}
		}
	}
	return tiers
}

func populateTaskErrorFields(full map[string]any, t *task.Task) {
	switch {
	case t.State == task.StateCompleted:
		full["errorCode"] = "0"
	case t.State == task.StateError:
		code := aria2CodeForErrorKind(t.ErrorKind)
		if code <= 0 {
			code = CodeAria2Unknown
		}
		full["errorCode"] = strconv.Itoa(code)
		if t.ErrorMessage != "" {
			full["errorMessage"] = ensureValidUTF8(redact.Text(t.ErrorMessage))
		}
	case t.ErrorKind.IsError():
		full["errorCode"] = strconv.Itoa(aria2CodeForErrorKind(t.ErrorKind))
		if t.ErrorMessage != "" {
			full["errorMessage"] = ensureValidUTF8(redact.Text(t.ErrorMessage))
		}
	}
}

func projectStatusKeys(full map[string]any, keys []string) map[string]any {
	projected := make(map[string]any, len(keys))
	for _, k := range keys {
		if v, ok := full[k]; ok {
			projected[k] = v
		}
	}
	return projected
}

func normalizeWindowsDirForFilePath(raw string) string {
	return strings.TrimRight(strings.ReplaceAll(raw, `\`, "/"), "/")
}

func joinWindowsFilePath(dirRaw, rel string) string {
	return normalizeWindowsDirForFilePath(dirRaw) + "/" + strings.ReplaceAll(rel, `\`, "/")
}

func joinDirAndDest(dir pathalg.LocalDir, dest pathalg.LocalRootedDest) string {
	if !dest.IsValid() {
		if dir.Flavor() == pathalg.LocalPathFlavorWindows {
			return strings.ReplaceAll(dir.Raw(), `\`, "/")
		}
		return dir.Raw()
	}
	if !dir.IsValid() {
		return dest.SlashPath()
	}
	base := dir.Raw()
	if dir.Flavor() == pathalg.LocalPathFlavorWindows {
		return joinWindowsFilePath(base, dest.SlashPath())
	}
	if base == "/" {
		return "/" + dest.SlashPath()
	}
	return base + "/" + dest.SlashPath()
}

func joinDirAndName(dir pathalg.LocalDir, name string) string {
	if name == "" {
		return ""
	}
	if !dir.IsValid() {
		return name
	}
	base := dir.Raw()
	if dir.Flavor() == pathalg.LocalPathFlavorWindows {
		return joinWindowsFilePath(base, name)
	}
	if base == "/" {
		return "/" + name
	}
	return base + "/" + name
}

func formatNonNegInt64(n int64) string {
	if n <= 0 {
		return "0"
	}
	return strconv.FormatInt(n, 10)
}

func cloneURIDTOs(in []URIDTO) []URIDTO {
	out := make([]URIDTO, len(in))
	copy(out, in)
	return out
}

func ensureValidUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}
