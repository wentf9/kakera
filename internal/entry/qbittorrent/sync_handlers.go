package qbittorrent

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

type (
	categoryDTO struct {
		Name     string `json:"name"`
		SavePath string `json:"savePath"`
	}
	syncMaindataDTO struct {
		RID         int64                     `json:"rid"`
		FullUpdate  bool                      `json:"full_update"`
		Torrents    map[string]torrentInfoDTO `json:"torrents"`
		Categories  map[string]categoryDTO    `json:"categories"`
		Tags        []string                  `json:"tags"`
		ServerState map[string]any            `json:"server_state"`
	}
	peerDTO struct {
		Client      string  `json:"client"`
		Connection  string  `json:"connection"`
		Country     string  `json:"country"`
		CountryCode string  `json:"country_code"`
		DLSpeed     int64   `json:"dl_speed"`
		Downloaded  int64   `json:"downloaded"`
		Files       string  `json:"files"`
		Flags       string  `json:"flags"`
		FlagsDesc   string  `json:"flags_desc"`
		IP          string  `json:"ip"`
		Port        int     `json:"port"`
		Progress    float64 `json:"progress"`
		Relevance   float64 `json:"relevance"`
		UPSpeed     int64   `json:"up_speed"`
		Uploaded    int64   `json:"uploaded"`
	}
	syncPeersDTO struct {
		RID        int64              `json:"rid"`
		FullUpdate bool               `json:"full_update"`
		Peers      map[string]peerDTO `json:"peers"`
	}
)

func (h *Handler) handleSyncMaindata(w http.ResponseWriter, r *http.Request) {
	if err := h.writeSyncMaindata(w, r); err != nil {
		writeEngineError(w, err)
	}
}

func (h *Handler) writeSyncMaindata(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	tasks, err := compat.ListBTTasks(ctx, h.backend)
	if err != nil {
		return err
	}
	snap, err := h.backend.GetEffectiveGlobalOptions(ctx)
	if err != nil {
		return err
	}
	stat, err := h.backend.GlobalStat(ctx)
	if err != nil {
		return err
	}
	cats, err := h.backend.ListCategories(ctx)
	if err != nil {
		return err
	}
	tags, err := h.backend.ListTags(ctx)
	if err != nil {
		return err
	}
	now := h.clock()
	torrents := make(map[string]torrentInfoDTO, len(tasks))
	var dlData, upData int64
	for _, t := range tasks {
		dto := mapTorrentInfo(t, snap, now)
		if dto.Hash != "" {
			torrents[dto.Hash] = dto
		}
		dlData += max(t.Progress.CompletedLength, 0)
		upData += max(t.Progress.UploadedLength, 0)
	}
	var freeSpace int64
	if dir := snap.Defaults.Dir.OrElse(""); h.diskSpaceFunc != nil && dir != "" {
		if rawBytes, dErr := h.diskSpaceFunc(ctx, dir); dErr == nil {
			freeSpace = int64(min(rawBytes, math.MaxInt64))
		}
	}
	globalRatio := "0.00"
	if dlData > 0 {
		globalRatio = fmt.Sprintf("%.2f", float64(upData)/float64(dlData))
	}
	h.mu.RLock()
	altSpeed := h.altSpeedMode
	h.mu.RUnlock()
	writeJSON(w, http.StatusOK, syncMaindataDTO{
		RID: h.syncRID.Add(1), FullUpdate: true, Torrents: torrents,
		Categories: categoriesMap(cats), Tags: tagNamesSlice(tags),
		ServerState: map[string]any{
			"all" + "time_dl":      dlData,
			"all" + "time_ul":      upData,
			"connection_status":    "connected",
			"dht_nodes":            0,
			"dl_info_data":         dlData,
			"dl_info_speed":        stat.DownloadSpeed,
			"dl_rate_limit":        snap.Global.MaxOverallDownloadLimit.BytesPerSec(),
			"free_space_on_disk":   freeSpace,
			"global_ratio":         globalRatio,
			"queueing":             true,
			"refresh_interval":     1500,
			"up_info_data":         upData,
			"up_info_speed":        stat.UploadSpeed,
			"up_rate_limit":        snap.Global.MaxOverallUploadLimit.BytesPerSec(),
			"use_alt_speed_limits": altSpeed,
		},
	})
	return nil
}

func (h *Handler) handleSyncTorrentPeers(w http.ResponseWriter, r *http.Request) {
	t, err := h.resolveSingleTaskByHash(r.Context(), r.URL.Query().Get("hash"))
	if err != nil {
		writeEngineError(w, err)
		return
	}
	rawPeers, err := h.backend.Peers(r.Context(), t.GID)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	peers := make(map[string]peerDTO, len(rawPeers))
	for _, p := range rawPeers {
		peers[net.JoinHostPort(p.IP, strconv.Itoa(p.Port))] = mapPeerDTO(p)
	}
	writeJSON(w, http.StatusOK, syncPeersDTO{RID: h.syncRID.Add(1), FullUpdate: true, Peers: peers})
}

func mapPeerDTO(p engine.PeerInfo) peerDTO {
	prog, flags := 0.0, ""
	if p.Seeder {
		prog = 1.0
	}
	if !p.PeerChoking {
		flags += "D"
	}
	if !p.AmChoking {
		flags += "U"
	}
	return peerDTO{
		Client: sanitizePeerClient(p.PeerID), Connection: "BT",
		DLSpeed: p.DownloadSpeed, Flags: flags, IP: p.IP, Port: p.Port, Progress: prog, UPSpeed: p.UploadSpeed,
	}
}

func sanitizePeerClient(raw string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == utf8.RuneError {
			return -1
		}
		return r
	}, raw)
}
