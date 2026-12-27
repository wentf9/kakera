package api

import (
	"encoding/hex"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/interval"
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
			dto.Bitfield = hex.EncodeToString(t.Progress.Bitfield)
		}
		dto.PieceLength = max(t.Progress.PieceLength, 0)
		dto.NumPieces = max(t.Progress.NumPieces, 0)
	} else {
		bfHex, pieceLen, numPieces := interval.ProjectBitfield(t.Progress.TotalLength, t.Progress.Segments)
		if bfHex != "" {
			dto.Bitfield = bfHex
		}
		dto.PieceLength = max(pieceLen, 0)
		dto.NumPieces = max(numPieces, 0)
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
		dto.Segments = segments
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

func ensureValidUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "\uFFFD")
}

func (h *Handler) handleGetTaskPeers(w http.ResponseWriter, r *http.Request) {
	gid, err := parsePathGID(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	peers, err := h.backend.GetPeers(r.Context(), gid)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, TaskPeersResponse{
		GID:   gid.String(),
		Peers: mapPeersToDTO(peers),
	})
}
