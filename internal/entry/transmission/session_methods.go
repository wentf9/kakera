package transmission

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"runtime"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

const speedBytesPerKB = int64(1000)

type sessionSetArgs struct {
	DownloadDir          *string  `json:"download-dir"`
	IncompleteDir        *string  `json:"incomplete-dir"`
	IncompleteDirEnabled *bool    `json:"incomplete-dir-enabled"`
	SpeedLimitDown       *int64   `json:"speed-limit-down"`
	SpeedLimitDownEn     *bool    `json:"speed-limit-down-enabled"`
	SpeedLimitUp         *int64   `json:"speed-limit-up"`
	SpeedLimitUpEn       *bool    `json:"speed-limit-up-enabled"`
	SeedRatioLimit       *float64 `json:"seedRatioLimit"`
	SeedRatioLimited     *bool    `json:"seedRatioLimited"`
	IdleSeedingLimit     *int64   `json:"idle-seeding-limit"`
	IdleSeedingLimitEn   *bool    `json:"idle-seeding-limit-enabled"`
	DownloadQueueSize    *int     `json:"download-queue-size"`
}

func (h *Handler) handleSessionGet(ctx context.Context, rawArgs jsontext.Value) (any, error) {
	var args struct {
		Fields []string `json:"fields"`
	}
	if err := decodeOptionalArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	snap, err := h.backend.GlobalOptions(ctx)
	if err != nil {
		return nil, err
	}
	stat, err := h.backend.GlobalStat(ctx)
	if err != nil {
		return nil, err
	}
	dlDir := snap.DefaultTargetDir.Raw()
	incDir := ""
	if td, ok := snap.DefaultTempDir.Get(); ok {
		incDir = td.Raw()
	}
	dlKB, dlEn := bytesPerSecToKBps(stat.EffectiveDownloadLimit)
	ulKB, ulEn := bytesPerSecToKBps(stat.EffectiveUploadLimit)
	idleMin, idleEn := int64(0), false
	if dur, ok := snap.Options.SeedTime.Duration(); ok {
		idleEn = true
		if dur.IsPositive() {
			idleMin = max(int64(1), int64(dur.Std()/time.Minute))
		}
	}
	var bt compat.BTRuntimeInfo
	if h.btInfo != nil {
		bt = h.btInfo()
	}
	resp := map[string]any{
		"rpc-version": RPCVersion, "rpc-version-minimum": RPCVersionMinimum, "version": h.buildVersion,
		"download-dir": dlDir, "incomplete-dir": incDir, "incomplete-dir-enabled": incDir != "",
		"speed-limit-down": dlKB, "speed-limit-down-enabled": dlEn,
		"speed-limit-up": ulKB, "speed-limit-up-enabled": ulEn,
		"seedRatioLimit": snap.Options.SeedRatio, "seedRatioLimited": snap.Options.SeedRatio > 0,
		"idle-seeding-limit": idleMin, "idle-seeding-limit-enabled": idleEn,
		"download-queue-size": snap.Options.MaxConcurrentDownloads, "download-queue-enabled": snap.Options.MaxConcurrentDownloads > 0,
		"dht-enabled": bt.EnableDHT, "pex-enabled": bt.EnablePEX, "lpd-enabled": bt.EnableLPD, "peer-port": bt.ListenPort,
		"units": map[string]any{
			"speed-units": []string{"B/s", "kB/s", "MB/s", "GB/s", "TB/s"}, "speed-bytes": 1000,
			"size-units": []string{"B", "kB", "MB", "GB", "TB"}, "size-bytes": 1000,
			"memory-units": []string{"B", "KiB", "MiB", "GiB", "TiB"}, "memory-bytes": 1024,
		},
	}
	if len(args.Fields) == 0 {
		return resp, nil
	}
	out := make(map[string]any, len(args.Fields))
	for _, f := range args.Fields {
		if v, ok := resp[f]; ok {
			out[f] = v
		}
	}
	return out, nil
}

func (h *Handler) handleSessionSet(ctx context.Context, rawArgs jsontext.Value, callerAuthed bool) (any, error) {
	var args sessionSetArgs
	if err := decodeOptionalArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	patch, err := buildSessionConfigPatch(args)
	if err != nil {
		return nil, err
	}
	if !patch.IsEmpty() {
		if h.globalConfig == nil {
			return nil, compat.ErrConfigBridgeClosed
		}
		if err := h.globalConfig.ApplyPatch(ctx, patch, false, callerAuthed); err != nil {
			return nil, err
		}
	}
	return emptyArgs{}, nil
}

func buildSessionConfigPatch(args sessionSetArgs) (compat.GlobalConfigPatch, error) {
	var patch compat.GlobalConfigPatch
	if args.DownloadDir != nil {
		trimmed := strings.TrimSpace(*args.DownloadDir)
		if trimmed == "" {
			return compat.GlobalConfigPatch{}, fmt.Errorf("%w: download-dir must not be empty", ErrBadRequest)
		}
		if err := patch.SetString("storage.dir", trimmed); err != nil {
			return compat.GlobalConfigPatch{}, err
		}
	}
	if args.IncompleteDirEnabled != nil && !*args.IncompleteDirEnabled {
		if err := patch.SetString("storage.temp_dir", ""); err != nil {
			return compat.GlobalConfigPatch{}, err
		}
	} else if args.IncompleteDir != nil {
		if err := patch.SetString("storage.temp_dir", strings.TrimSpace(*args.IncompleteDir)); err != nil {
			return compat.GlobalConfigPatch{}, err
		}
	}
	if err := applySpeedLimitPatch(&patch, "download.max_overall_download_limit", args.SpeedLimitDown, args.SpeedLimitDownEn); err != nil {
		return compat.GlobalConfigPatch{}, err
	}
	if err := applySpeedLimitPatch(&patch, "download.max_overall_upload_limit", args.SpeedLimitUp, args.SpeedLimitUpEn); err != nil {
		return compat.GlobalConfigPatch{}, err
	}
	if err := applySeedPatch(&patch, args); err != nil {
		return compat.GlobalConfigPatch{}, err
	}
	if args.DownloadQueueSize != nil {
		if *args.DownloadQueueSize < 1 || *args.DownloadQueueSize > option.MaxConcurrentDownloadsCap {
			return compat.GlobalConfigPatch{}, fmt.Errorf("%w: download-queue-size must be in [1, %d]", ErrBadRequest, option.MaxConcurrentDownloadsCap)
		}
		if err := patch.SetInt("download.max_concurrent_downloads", *args.DownloadQueueSize); err != nil {
			return compat.GlobalConfigPatch{}, err
		}
	}
	return patch, nil
}

func applySeedPatch(patch *compat.GlobalConfigPatch, args sessionSetArgs) error {
	if args.SeedRatioLimited != nil && !*args.SeedRatioLimited {
		if err := patch.SetFloat("download.seed_ratio", 0.0); err != nil {
			return err
		}
	} else if args.SeedRatioLimit != nil {
		if math.IsNaN(*args.SeedRatioLimit) || math.IsInf(*args.SeedRatioLimit, 0) || *args.SeedRatioLimit < 0 {
			return fmt.Errorf("%w: seedRatioLimit must be a finite non-negative number", ErrBadRequest)
		}
		if err := patch.SetFloat("download.seed_ratio", *args.SeedRatioLimit); err != nil {
			return err
		}
	}
	if args.IdleSeedingLimitEn != nil && !*args.IdleSeedingLimitEn {
		return patch.SetSeedTime("download.seed_time", option.SeedTimeUnlimited())
	}
	if args.IdleSeedingLimit == nil {
		return nil
	}
	if *args.IdleSeedingLimit < 0 || *args.IdleSeedingLimit > math.MaxInt64/int64(time.Minute) {
		return fmt.Errorf("%w: idle-seeding-limit out of range", ErrBadRequest)
	}
	// Guard #77: only write 0s when idle-seeding-limit-enabled is explicitly true.
	if *args.IdleSeedingLimit == 0 && (args.IdleSeedingLimitEn == nil || !*args.IdleSeedingLimitEn) {
		return nil
	}
	st, err := option.SeedTimeDuration(algebraic.FromStdDuration(time.Duration(*args.IdleSeedingLimit) * time.Minute))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBadRequest, err)
	}
	return patch.SetSeedTime("download.seed_time", st)
}

func applySpeedLimitPatch(patch *compat.GlobalConfigPatch, key string, kbps *int64, enabled *bool) error {
	if enabled != nil && !*enabled {
		return patch.SetByteRate(key, option.UnlimitedByteRate())
	}
	if kbps == nil {
		return nil
	}
	if *kbps < 0 || *kbps > math.MaxInt64/speedBytesPerKB {
		return fmt.Errorf("%w: speed limit out of range", ErrBadRequest)
	}
	br, err := option.NewByteRate(*kbps * speedBytesPerKB)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBadRequest, err)
	}
	return patch.SetByteRate(key, br)
}

func (h *Handler) handleSessionStats(ctx context.Context) (any, error) {
	tasks, err := compat.ListBTTasks(ctx, h.backend)
	if err != nil {
		return nil, err
	}
	h.ids.Sync(tasks)
	var activeCount, pausedCount int
	var dlSpeed, ulSpeed, dlBytes, ulBytes int64
	for _, t := range tasks {
		switch t.State {
		case task.StatePaused, task.StateCompleted, task.StateError:
			pausedCount++
		case task.StatePending, task.StateResolving, task.StateActive, task.StateVerifying, task.StateFinalizing, task.StateSeeding:
			activeCount++
		case task.StateInvalid, task.StateRemoved:
			continue
		}
		dlSpeed += t.Metrics.DownloadSpeed
		ulSpeed += t.Metrics.UploadSpeed
		dlBytes += t.Progress.CompletedLength
		ulBytes += t.Progress.UploadedLength
	}
	total := activeCount + pausedCount
	bucket := map[string]any{
		"uploadedBytes": ulBytes, "downloadedBytes": dlBytes, "filesAdded": total,
		"sessionCount": 1, "secondsActive": max(int64(0), int64(h.clock().Sub(h.startedAt)/time.Second)),
	}
	return map[string]any{
		"activeTorrentCount": activeCount, "pausedTorrentCount": pausedCount, "torrentCount": total,
		"downloadSpeed": dlSpeed, "uploadSpeed": ulSpeed, "current-stats": bucket, "cumulative-stats": bucket,
	}, nil
}

func (h *Handler) handleFreeSpace(ctx context.Context, rawArgs jsontext.Value) (any, error) {
	var args struct {
		Path string `json:"path"`
	}
	if err := decodeOptionalArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	dir, err := pathalg.ParseLocalDirFor(args.Path, hostPathFlavor())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", engine.ErrInvalidPath, err)
	}
	if h.diskSpace == nil {
		return nil, fmt.Errorf("%w: free-space unavailable", ErrBadRequest)
	}
	freeBytes, err := h.diskSpace(ctx, dir.Raw())
	if err != nil {
		return nil, err
	}
	return map[string]any{"path": dir.Raw(), "size-bytes": int64(min(freeBytes, uint64(math.MaxInt64)))}, nil
}

func decodeOptionalArgs(raw jsontext.Value, dst any) error {
	if len(raw) == 0 || raw.Kind() == 'n' {
		return nil
	}
	if err := jsonv2.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("%w: invalid arguments", ErrBadRequest)
	}
	return nil
}

func bytesPerSecToKBps(bps int64) (int64, bool) {
	if bps <= 0 {
		return 0, false
	}
	return max(int64(1), bps/speedBytesPerKB), true
}

func hostPathFlavor() pathalg.LocalPathFlavor {
	if runtime.GOOS == "windows" {
		return pathalg.LocalPathFlavorWindows
	}
	return pathalg.LocalPathFlavorPOSIX
}
