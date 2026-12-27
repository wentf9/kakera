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
		KakeraVersion string `json:"kakera_version"`
		Bitness       int    `json:"bitness"`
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
		KakeraVersion: h.buildVersion,
		Bitness:       64,
	})
}

func (h *Handler) handleDefaultSavePath(w http.ResponseWriter, r *http.Request) {
	snap, err := h.backend.GlobalOptions(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	writeText(w, http.StatusOK, snap.DefaultTargetDir.Raw())
}

func (h *Handler) handleGetPreferences(w http.ResponseWriter, r *http.Request) {
	snap, err := h.backend.GlobalOptions(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	var btInfo compat.BTRuntimeInfo
	if h.btRuntimeInfoFunc != nil {
		btInfo = h.btRuntimeInfoFunc()
	}
	tempDir := ""
	if td, ok := snap.DefaultTempDir.Get(); ok {
		tempDir = td.Raw()
	}
	maxRatioEnabled, maxRatio := snap.Options.SeedRatio > 0, -1.0
	if maxRatioEnabled {
		maxRatio = snap.Options.SeedRatio
	}
	maxSeedEnabled, maxSeedMin := false, int64(-1)
	if d, ok := snap.Options.SeedTime.Duration(); ok {
		maxSeedEnabled = true
		maxSeedMin = durationToSeedMinutes(d.Std())
	}
	maxConc := snap.Options.MaxConcurrentDownloads
	writeJSON(w, http.StatusOK, preferencesDTO{
		SavePath: snap.DefaultTargetDir.Raw(), TempPathEnabled: tempDir != "", TempPath: tempDir,
		DLLimit: snap.Options.MaxOverallDownloadLimit.BytesPerSec(), UPLimit: snap.Options.MaxOverallUploadLimit.BytesPerSec(),
		MaxActiveDownloads: maxConc, MaxActiveTorrents: maxConc, MaxActiveUploads: maxConc,
		QueueingEnabled: true, MaxRatioEnabled: maxRatioEnabled, MaxRatio: maxRatio,
		MaxSeedingTimeEnabled: maxSeedEnabled, MaxSeedingTime: maxSeedMin, MaxRatioAct: 0,
		DHT: btInfo.EnableDHT, PEX: btInfo.EnablePEX, LSD: btInfo.EnableLPD, ListenPort: btInfo.ListenPort,
		AutoTMMEnabled: false, TorrentContentLayout: "Original", CreateSubfolderEnabled: true, StartPausedEnabled: false,
	})
}

func (h *Handler) handleSetPreferences(w http.ResponseWriter, r *http.Request) {
	callerAuthed, err := h.resolveCallerAuth(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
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
	patch, err := buildGlobalConfigPatchFromPrefs(&p)
	if err != nil {
		writeEngineError(w, err)
		return
	}
	if !patch.IsEmpty() {
		if h.globalConfig == nil {
			writeEngineError(w, compat.ErrConfigBridgeClosed)
			return
		}
		if err := h.globalConfig.ApplyPatch(r.Context(), patch, false, callerAuthed); err != nil {
			writeEngineError(w, err)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func buildGlobalConfigPatchFromPrefs(p *preferencesPatch) (compat.GlobalConfigPatch, error) {
	var patch compat.GlobalConfigPatch
	if p.SavePath != nil {
		trimmed := strings.TrimSpace(*p.SavePath)
		if trimmed == "" {
			return compat.GlobalConfigPatch{}, fmt.Errorf("%w: save_path must not be empty", ErrBadRequest)
		}
		if err := patch.SetString("storage.dir", trimmed); err != nil {
			return compat.GlobalConfigPatch{}, err
		}
	}
	if p.TempPathEnabled != nil && !*p.TempPathEnabled {
		if err := patch.SetString("storage.temp_dir", ""); err != nil {
			return compat.GlobalConfigPatch{}, err
		}
	} else if p.TempPath != nil {
		if trimmed := strings.TrimSpace(*p.TempPath); trimmed != "" {
			if err := patch.SetString("storage.temp_dir", trimmed); err != nil {
				return compat.GlobalConfigPatch{}, err
			}
		}
	}
	if err := applyTransferAndQueuePrefs(&patch, p); err != nil {
		return compat.GlobalConfigPatch{}, err
	}
	if err := applySeedPrefs(&patch, p); err != nil {
		return compat.GlobalConfigPatch{}, err
	}
	return patch, nil
}

func applyTransferAndQueuePrefs(patch *compat.GlobalConfigPatch, p *preferencesPatch) error {
	if p.DLLimit != nil {
		rate, err := parseClampByteRate(*p.DLLimit)
		if err != nil {
			return err
		}
		if err := patch.SetByteRate("download.max_overall_download_limit", rate); err != nil {
			return err
		}
	}
	if p.UPLimit != nil {
		rate, err := parseClampByteRate(*p.UPLimit)
		if err != nil {
			return err
		}
		if err := patch.SetByteRate("download.max_overall_upload_limit", rate); err != nil {
			return err
		}
	}
	if p.MaxActiveDownloads != nil {
		if *p.MaxActiveDownloads <= 0 || *p.MaxActiveDownloads > option.MaxConcurrentDownloadsCap {
			return fmt.Errorf("%w: max_active_downloads must be in [1, %d]", ErrBadRequest, option.MaxConcurrentDownloadsCap)
		}
		if err := patch.SetInt("download.max_concurrent_downloads", *p.MaxActiveDownloads); err != nil {
			return err
		}
	}
	return nil
}

func applySeedPrefs(patch *compat.GlobalConfigPatch, p *preferencesPatch) error {
	if p.MaxRatioEnabled != nil && !*p.MaxRatioEnabled {
		if err := patch.SetFloat("download.seed_ratio", 0.0); err != nil {
			return err
		}
	} else if p.MaxRatio != nil {
		if math.IsNaN(*p.MaxRatio) || math.IsInf(*p.MaxRatio, 0) {
			return fmt.Errorf("%w: invalid max_ratio", ErrBadRequest)
		}
		if err := patch.SetFloat("download.seed_ratio", max(*p.MaxRatio, 0.0)); err != nil {
			return err
		}
	}
	if p.MaxSeedingTimeEnabled != nil && !*p.MaxSeedingTimeEnabled {
		return patch.SetSeedTime("download.seed_time", option.SeedTimeUnlimited())
	}
	if p.MaxSeedingTime == nil {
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
			st, err := option.SeedTimeDuration(algebraic.ZeroDuration())
			if err != nil {
				return fmt.Errorf("%w: %w", ErrBadRequest, err)
			}
			return patch.SetSeedTime("download.seed_time", st)
		}
	default:
		st, err := option.SeedTimeDuration(algebraic.FromStdDuration(time.Duration(*p.MaxSeedingTime) * time.Minute))
		if err != nil {
			return fmt.Errorf("%w: %w", ErrBadRequest, err)
		}
		return patch.SetSeedTime("download.seed_time", st)
	}
	return nil
}

func (h *Handler) handleTransferInfo(w http.ResponseWriter, r *http.Request) {
	stat, err := h.backend.GlobalStat(r.Context())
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
		DLInfoData: dlData, DLInfoSpeed: stat.DownloadSpeed, DLRateLimit: stat.EffectiveDownloadLimit,
		UPInfoData: upData, UPInfoSpeed: stat.UploadSpeed, UPRateLimit: stat.EffectiveUploadLimit,
	})
}

func (h *Handler) handleSpeedLimitsMode(w http.ResponseWriter, _ *http.Request) {
	writeText(w, http.StatusOK, "0")
}

func (h *Handler) handleToggleSpeedLimitsMode(w http.ResponseWriter, _ *http.Request) {
	writeText(w, http.StatusNotImplemented, "Not Implemented")
}

func (h *Handler) handleDownloadLimit(w http.ResponseWriter, r *http.Request) {
	h.writeSpeedLimit(w, r, false)
}

func (h *Handler) handleUploadLimit(w http.ResponseWriter, r *http.Request) {
	h.writeSpeedLimit(w, r, true)
}

func (h *Handler) writeSpeedLimit(w http.ResponseWriter, r *http.Request, upload bool) {
	stat, err := h.backend.GlobalStat(r.Context())
	if err != nil {
		writeEngineError(w, err)
		return
	}
	bps := stat.EffectiveDownloadLimit
	if upload {
		bps = stat.EffectiveUploadLimit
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
	callerAuthed, err := h.resolveCallerAuth(r)
	if err != nil {
		writeEngineError(w, err)
		return
	}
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
	if h.globalConfig == nil {
		writeEngineError(w, compat.ErrConfigBridgeClosed)
		return
	}
	var patch compat.GlobalConfigPatch
	key := "download.max_overall_download_limit"
	if upload {
		key = "download.max_overall_upload_limit"
	}
	if err := patch.SetByteRate(key, rate); err != nil {
		writeEngineError(w, err)
		return
	}
	if err := h.globalConfig.ApplyPatch(r.Context(), patch, false, callerAuthed); err != nil {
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
