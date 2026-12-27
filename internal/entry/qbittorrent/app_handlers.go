package qbittorrent

import (
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/internal/entry/compat"
)

type (
	buildInfoDTO struct {
		Qt            string `json:"qt"`
		Libtorrent    string `json:"libtorrent"`
		Boost         string `json:"boost"`
		OpenSSL       string `json:"openssl"`
		Zlib          string `json:"zlib"`
		Bitness       int    `json:"bitness"`
		KakeraVersion string `json:"kakera_version"`
	}
	preferencesDTO struct {
		SavePath               string  `json:"save_path"`
		TempPathEnabled        bool    `json:"temp_path_enabled"`
		TempPath               string  `json:"temp_path"`
		DLLimit                int64   `json:"dl_limit"`
		UPLimit                int64   `json:"up_limit"`
		MaxActiveDownloads     int     `json:"max_active_downloads"`
		MaxActiveTorrents      int     `json:"max_active_torrents"`
		MaxActiveUploads       int     `json:"max_active_uploads"`
		QueueingEnabled        bool    `json:"queueing_enabled"`
		MaxRatioEnabled        bool    `json:"max_ratio_enabled"`
		MaxRatio               float64 `json:"max_ratio"`
		MaxSeedingTimeEnabled  bool    `json:"max_seeding_time_enabled"`
		MaxSeedingTime         int64   `json:"max_seeding_time"`
		MaxRatioAct            int     `json:"max_ratio_act"`
		DHT                    bool    `json:"dht"`
		PEX                    bool    `json:"pex"`
		LSD                    bool    `json:"lsd"`
		ListenPort             int     `json:"listen_port"`
		AutoTMMEnabled         bool    `json:"auto_tmm_enabled"`
		TorrentContentLayout   string  `json:"torrent_content_layout"`
		CreateSubfolderEnabled bool    `json:"create_subfolder_enabled"`
		StartPausedEnabled     bool    `json:"start_paused_enabled"`
	}
	preferencesPatch struct {
		SavePath              *string  `json:"save_path"`
		TempPathEnabled       *bool    `json:"temp_path_enabled"`
		TempPath              *string  `json:"temp_path"`
		DLLimit               *int64   `json:"dl_limit"`
		UPLimit               *int64   `json:"up_limit"`
		MaxActiveDownloads    *int     `json:"max_active_downloads"`
		MaxRatioEnabled       *bool    `json:"max_ratio_enabled"`
		MaxRatio              *float64 `json:"max_ratio"`
		MaxSeedingTimeEnabled *bool    `json:"max_seeding_time_enabled"`
		MaxSeedingTime        *int64   `json:"max_seeding_time"`
	}
	transferInfoDTO struct {
		ConnectionStatus string `json:"connection_status"`
		DHTNodes         int    `json:"dht_nodes"`
		DLInfoData       int64  `json:"dl_info_data"`
		DLInfoSpeed      int64  `json:"dl_info_speed"`
		DLRateLimit      int64  `json:"dl_rate_limit"`
		UPInfoData       int64  `json:"up_info_data"`
		UPInfoSpeed      int64  `json:"up_info_speed"`
		UPRateLimit      int64  `json:"up_rate_limit"`
	}
)

func (h *Handler) handleAppVersion(w http.ResponseWriter, _ *http.Request) {
	writeText(w, http.StatusOK, QBVersion)
}

func (h *Handler) handleWebAPIVersion(w http.ResponseWriter, _ *http.Request) {
	writeText(w, http.StatusOK, WebAPIVersion)
}

func (h *Handler) handleBuildInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, buildInfoDTO{
		Qt: "6.7.2", Libtorrent: "2.0.10.0", Boost: "1.85.0",
		OpenSSL: "3.3.1", Zlib: "1.3.1", Bitness: 64, KakeraVersion: h.buildVersion,
	})
}

func (h *Handler) handleDefaultSavePath(w http.ResponseWriter, r *http.Request) {
	snap, err := h.backend.GetEffectiveGlobalOptions(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeText(w, http.StatusOK, snap.Defaults.Dir.OrElse(""))
}

func (h *Handler) handleGetPreferences(w http.ResponseWriter, r *http.Request) {
	snap, err := h.backend.GetEffectiveGlobalOptions(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var btInfo compat.BTRuntimeInfo
	if h.btRuntimeInfoFunc != nil {
		btInfo = h.btRuntimeInfoFunc()
	}
	tempDir := snap.Defaults.TempDir.OrElse("")
	maxRatioEnabled, maxRatio := snap.Defaults.SeedRatio > 0, -1.0
	if maxRatioEnabled {
		maxRatio = snap.Defaults.SeedRatio
	}
	maxSeedEnabled, maxSeedMin := false, int64(-1)
	if st, ok := snap.Defaults.SeedTime.Get(); ok {
		maxSeedEnabled = true
		if d := st.Std(); d <= 0 {
			maxSeedMin = 0
		} else {
			maxSeedMin = max(int64(d/time.Minute), 1)
		}
	}
	maxConc := snap.Global.MaxConcurrentDownloads
	writeJSON(w, http.StatusOK, preferencesDTO{
		SavePath: snap.Defaults.Dir.OrElse(""), TempPathEnabled: tempDir != "", TempPath: tempDir,
		DLLimit: snap.Global.MaxOverallDownloadLimit.BytesPerSec(), UPLimit: snap.Global.MaxOverallUploadLimit.BytesPerSec(),
		MaxActiveDownloads: maxConc, MaxActiveTorrents: maxConc, MaxActiveUploads: maxConc,
		QueueingEnabled: true, MaxRatioEnabled: maxRatioEnabled, MaxRatio: maxRatio,
		MaxSeedingTimeEnabled: maxSeedEnabled, MaxSeedingTime: maxSeedMin, MaxRatioAct: 0,
		DHT: btInfo.EnableDHT, PEX: btInfo.EnablePEX, LSD: btInfo.EnableLPD, ListenPort: btInfo.ListenPort,
		AutoTMMEnabled: true, TorrentContentLayout: "Original", CreateSubfolderEnabled: true, StartPausedEnabled: false,
	})
}

func (h *Handler) handleSetPreferences(w http.ResponseWriter, r *http.Request) {
	if err := h.parseForm(w, r); err != nil {
		writeEngineError(w, err)
		return
	}
	raw := strings.TrimSpace(r.PostFormValue("json"))
	if raw == "" || raw[0] != '{' {
		writeEngineError(w, fmt.Errorf("%w: json object parameter is required", ErrBadRequest))
		return
	}
	var p preferencesPatch
	if err := jsonv2.Unmarshal([]byte(raw), &p); err != nil {
		writeEngineError(w, fmt.Errorf("%w: invalid preferences json", ErrBadRequest))
		return
	}
	layer, err := buildGlobalOptionLayerFromPatch(&p)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if !layer.IsEmpty() {
		if err := h.backend.ChangeGlobalOption(r.Context(), layer); err != nil {
			writeEngineError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func buildGlobalOptionLayerFromPatch(p *preferencesPatch) (option.GlobalOptionLayer, error) {
	var layer option.GlobalOptionLayer
	if p.SavePath != nil {
		trimmed := strings.TrimSpace(*p.SavePath)
		if trimmed == "" {
			return option.GlobalOptionLayer{}, fmt.Errorf("%w: save_path must not be empty", ErrBadRequest)
		}
		layer.Dir = algebraic.Some(trimmed)
	}
	if p.TempPath != nil && (p.TempPathEnabled == nil || *p.TempPathEnabled) {
		if trimmed := strings.TrimSpace(*p.TempPath); trimmed != "" {
			layer.TempDir = algebraic.Some(trimmed)
		}
	}
	if p.DLLimit != nil {
		rate, err := parseClampByteRate(*p.DLLimit)
		if err != nil {
			return option.GlobalOptionLayer{}, err
		}
		layer.MaxOverallDownloadLimit = algebraic.Some(rate)
	}
	if p.UPLimit != nil {
		rate, err := parseClampByteRate(*p.UPLimit)
		if err != nil {
			return option.GlobalOptionLayer{}, err
		}
		layer.MaxOverallUploadLimit = algebraic.Some(rate)
	}
	if p.MaxActiveDownloads != nil {
		if *p.MaxActiveDownloads <= 0 {
			return option.GlobalOptionLayer{}, fmt.Errorf("%w: max_active_downloads must be > 0", ErrBadRequest)
		}
		layer.MaxConcurrentDownloads = algebraic.Some(*p.MaxActiveDownloads)
	}
	if err := applySeedPatch(&layer, p); err != nil {
		return option.GlobalOptionLayer{}, err
	}
	return layer, nil
}

func applySeedPatch(layer *option.GlobalOptionLayer, p *preferencesPatch) error {
	if p.MaxRatioEnabled != nil && !*p.MaxRatioEnabled {
		layer.SeedRatio = algebraic.Some(0.0)
	} else if p.MaxRatio != nil {
		if math.IsNaN(*p.MaxRatio) || math.IsInf(*p.MaxRatio, 0) {
			return fmt.Errorf("%w: invalid max_ratio", ErrBadRequest)
		}
		layer.SeedRatio = algebraic.Some(max(*p.MaxRatio, 0.0))
	}
	if (p.MaxSeedingTimeEnabled != nil && !*p.MaxSeedingTimeEnabled) || p.MaxSeedingTime == nil {
		return nil
	}
	const maxMin = math.MaxInt64 / int64(time.Minute)
	if *p.MaxSeedingTime > maxMin {
		return fmt.Errorf("%w: max_seeding_time overflow", ErrBadRequest)
	}
	switch {
	case *p.MaxSeedingTime < 0:
		return nil
	case *p.MaxSeedingTime == 0:
		if p.MaxSeedingTimeEnabled != nil && *p.MaxSeedingTimeEnabled {
			layer.SeedTime = algebraic.Some(algebraic.ZeroDuration())
		}
	default:
		layer.SeedTime = algebraic.Some(algebraic.FromStdDuration(time.Duration(*p.MaxSeedingTime) * time.Minute))
	}
	return nil
}

func (h *Handler) handleTransferInfo(w http.ResponseWriter, r *http.Request) {
	stat, err := h.backend.GlobalStat(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	snap, err := h.backend.GetEffectiveGlobalOptions(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	tasks, err := compat.ListBTTasks(r.Context(), h.backend)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var dlData, upData int64
	for _, t := range tasks {
		dlData += t.Progress.CompletedLength
		upData += t.Progress.UploadedLength
	}
	writeJSON(w, http.StatusOK, transferInfoDTO{
		ConnectionStatus: "connected", DHTNodes: 0,
		DLInfoData: dlData, DLInfoSpeed: stat.DownloadSpeed, DLRateLimit: snap.Global.MaxOverallDownloadLimit.BytesPerSec(),
		UPInfoData: upData, UPInfoSpeed: stat.UploadSpeed, UPRateLimit: snap.Global.MaxOverallUploadLimit.BytesPerSec(),
	})
}

func (h *Handler) handleSpeedLimitsMode(w http.ResponseWriter, _ *http.Request) {
	h.mu.RLock()
	alt := h.altSpeedMode
	h.mu.RUnlock()
	if alt {
		writeText(w, http.StatusOK, "1")
		return
	}
	writeText(w, http.StatusOK, "0")
}

func (h *Handler) handleToggleSpeedLimitsMode(w http.ResponseWriter, _ *http.Request) {
	h.mu.Lock()
	h.altSpeedMode = !h.altSpeedMode
	h.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (h *Handler) handleDownloadLimit(w http.ResponseWriter, r *http.Request) {
	h.writeSpeedLimit(w, r, false)
}

func (h *Handler) handleUploadLimit(w http.ResponseWriter, r *http.Request) {
	h.writeSpeedLimit(w, r, true)
}

func (h *Handler) writeSpeedLimit(w http.ResponseWriter, r *http.Request, upload bool) {
	snap, err := h.backend.GetEffectiveGlobalOptions(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	bps := snap.Global.MaxOverallDownloadLimit.BytesPerSec()
	if upload {
		bps = snap.Global.MaxOverallUploadLimit.BytesPerSec()
	}
	writeText(w, http.StatusOK, strconv.FormatInt(bps, 10))
}

func (h *Handler) handleSetDownloadLimit(w http.ResponseWriter, r *http.Request) {
	h.setSpeedLimit(w, r, false)
}

func (h *Handler) handleSetUploadLimit(w http.ResponseWriter, r *http.Request) {
	h.setSpeedLimit(w, r, true)
}

func (h *Handler) setSpeedLimit(w http.ResponseWriter, r *http.Request, upload bool) {
	if err := h.parseForm(w, r); err != nil {
		writeEngineError(w, err)
		return
	}
	raw := strings.TrimSpace(r.PostFormValue("limit"))
	val, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		writeEngineError(w, fmt.Errorf("%w: invalid limit", ErrBadRequest))
		return
	}
	rate, err := parseClampByteRate(val)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var layer option.GlobalOptionLayer
	if upload {
		layer.MaxOverallUploadLimit = algebraic.Some(rate)
	} else {
		layer.MaxOverallDownloadLimit = algebraic.Some(rate)
	}
	if err := h.backend.ChangeGlobalOption(r.Context(), layer); err != nil {
		writeEngineError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func parseClampByteRate(val int64) (option.ByteRate, error) {
	if val <= 0 {
		return option.UnlimitedByteRate(), nil
	}
	rate, err := option.NewByteRate(val)
	if err != nil {
		return option.UnlimitedByteRate(), fmt.Errorf("%w: %w", ErrBadRequest, err)
	}
	return rate, nil
}
