package api

import (
	"encoding/hex"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

const maxDetailSegments = 256

func mapTaskToDetailDTO(t *task.Task) TaskDTO {
	dto := mapTaskToDTO(t)
	if t == nil {
		return dto
	}
	if t.Protocol == task.ProtocolBitTorrent || len(t.Progress.Bitfield) > 0 || t.Progress.NumPieces > 0 {
		if len(t.Progress.Bitfield) > 0 {
			dto.Progress.Bitfield = hex.EncodeToString(t.Progress.Bitfield)
		}
		dto.Progress.PieceLength = max(t.Progress.PieceLength, 0)
		dto.Progress.NumPieces = max(t.Progress.NumPieces, 0)
	} else {
		bfHex, pieceLen, numPieces := interval.ProjectBitfield(t.Progress.TotalLength, t.Progress.Segments)
		if bfHex != "" {
			dto.Progress.Bitfield = bfHex
		}
		dto.Progress.PieceLength = max(pieceLen, 0)
		dto.Progress.NumPieces = max(numPieces, 0)
	}
	if t.Protocol != task.ProtocolBitTorrent && !t.Progress.Segments.IsEmpty() {
		ranges := t.Progress.Segments.Ranges()
		if len(ranges) > maxDetailSegments {
			ranges = ranges[:maxDetailSegments]
		}
		segments := make([]TaskSegmentDTO, len(ranges))
		for i, r := range ranges {
			segments[i] = TaskSegmentDTO{
				Start: r.Start,
				End:   r.End,
			}
		}
		dto.Progress.Segments = segments
	}
	return dto
}

func mapPeersToDTO(peers []engine.PeerInfo) []TaskPeerDTO {
	out := make([]TaskPeerDTO, len(peers))
	for i, p := range peers {
		out[i] = TaskPeerDTO{
			PeerID:        ensureValidUTF8(p.PeerID),
			IP:            ensureValidUTF8(p.IP),
			Port:          max(p.Port, 0),
			Bitfield:      ensureValidUTF8(p.Bitfield),
			AmChoking:     p.AmChoking,
			PeerChoking:   p.PeerChoking,
			Seeder:        p.Seeder,
			DownloadSpeed: max(p.DownloadSpeed, 0),
			UploadSpeed:   max(p.UploadSpeed, 0),
		}
	}
	return out
}

func mapServersToDTO(servers []engine.ServerInfo) []TaskServerDTO {
	out := make([]TaskServerDTO, len(servers))
	for i, s := range servers {
		out[i] = TaskServerDTO{
			URI:           ensureValidUTF8(redact.URL(s.URI)),
			CurrentURI:    ensureValidUTF8(redact.URL(s.CurrentURI)),
			DownloadSpeed: max(s.DownloadSpeed, 0),
		}
	}
	return out
}

func mapTrackerStatus(status engine.TrackerStatus) string {
	switch status {
	case engine.TrackerStatusDisabled:
		return "disabled"
	case engine.TrackerStatusNotContacted:
		return "not_contacted"
	case engine.TrackerStatusWorking:
		return "working"
	case engine.TrackerStatusUpdating:
		return "updating"
	case engine.TrackerStatusNotWorking:
		return "not_working"
	case engine.TrackerStatusInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func mapTrackersToDTO(trackers []engine.TrackerInfo) []TaskTrackerDTO {
	out := make([]TaskTrackerDTO, len(trackers))
	for i, raw := range trackers {
		ti := raw.Redacted()
		out[i] = TaskTrackerDTO{
			URL:             ensureValidUTF8(ti.URL),
			Tier:            max(ti.Tier, 0),
			Status:          mapTrackerStatus(ti.Status),
			NumPeers:        max(ti.NumPeers, 0),
			NumSeeds:        ti.NumSeeds,
			NumLeeches:      ti.NumLeeches,
			NumDownloaded:   ti.NumDownloaded,
			Message:         ensureValidUTF8(ti.Message),
			LastAnnounceAt:  formatTimestamp(ti.LastAnnounceAt),
			NextAnnounceAt:  formatTimestamp(ti.NextAnnounceAt),
			AnnounceSuccess: ti.AnnounceSuccess,
		}
	}
	return out
}

func ensureValidUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

func (h *Handler) handleGetTaskPeers(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	peers, err := h.backend.GetPeers(r.Context(), id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, TaskPeersResponse{
		TaskID: id.String(),
		Peers:  mapPeersToDTO(peers),
	})
}

func (h *Handler) handleGetTaskServers(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	servers, err := h.backend.GetServers(r.Context(), id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, TaskServersResponse{
		TaskID:  id.String(),
		Servers: mapServersToDTO(servers),
	})
}

func (h *Handler) handleGetTaskTrackers(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	trackers, err := h.backend.GetTrackers(r.Context(), id)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, TaskTrackersResponse{
		TaskID:   id.String(),
		Trackers: mapTrackersToDTO(trackers),
	})
}

func (h *Handler) handleReannounceTask(w http.ResponseWriter, r *http.Request) {
	id, err := parsePathTaskID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.backend.Reannounce(r.Context(), id); err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, StatusResponse{Status: "ok"})
}
