package transmission

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"runtime"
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
	snap, err := h.backend.GetEffectiveGlobalOptions(ctx)
	if err != nil {
		return nil, err
	}
	dlDir, _ := snap.Defaults.Dir.Get()
	incDir, hasInc := snap.Defaults.TempDir.Get()
	dlKB, dlEn := bytesPerSecToKBps(snap.Global.MaxOverallDownloadLimit.BytesPerSec())
	ulKB, ulEn := bytesPerSecToKBps(snap.Global.MaxOverallUploadLimit.BytesPerSec())
	idleMin, idleEn := int64(0), false
	if st, ok := snap.Defaults.SeedTime.Get(); ok {
		idleEn = true
		if st.IsPositive() {
			idleMin = max(int64(1), int64(st.Std()/time.Minute))
		}
	}
	var bt compat.BTRuntimeInfo
	if h.btInfo != nil {
		bt = h.btInfo()
	}
	resp := map[string]any{
		"rpc-version": RPCVersion, "rpc-version-minimum": RPCVersionMinimum, "version": h.buildVersion,
		"download-dir": dlDir, "incomplete-dir": incDir, "incomplete-dir-enabled": hasInc && incDir != "",
		"speed-limit-down": dlKB, "speed-limit-down-enabled": dlEn,
		"speed-limit-up": ulKB, "speed-limit-up-enabled": ulEn,
		"seedRatioLimit": snap.Defaults.SeedRatio, "seedRatioLimited": snap.Defaults.SeedRatio > 0,
		"idle-seeding-limit": idleMin, "idle-seeding-limit-enabled": idleEn,
		"download-queue-size": snap.Global.MaxConcurrentDownloads, "download-queue-enabled": snap.Global.MaxConcurrentDownloads > 0,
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

func (h *Handler) handleSessionSet(ctx context.Context, rawArgs jsontext.Value) (any, error) {
	var args sessionSetArgs
	if err := decodeOptionalArgs(rawArgs, &args); err != nil {
		return nil, err
	}
	layer, err := buildSessionOptionLayer(args)
	if err != nil {
		return nil, err
	}
	if !layer.IsEmpty() {
		if err := h.backend.ChangeGlobalOption(ctx, layer); err != nil {
			return nil, err
		}
	}
	return emptyArgs{}, nil
}

func buildSessionOptionLayer(args sessionSetArgs) (option.GlobalOptionLayer, error) {
	var layer option.GlobalOptionLayer
	if args.DownloadDir != nil {
		layer.Dir = algebraic.Some(*args.DownloadDir)
	}
	if args.IncompleteDir != nil && (args.IncompleteDirEnabled == nil || *args.IncompleteDirEnabled) {
		layer.TempDir = algebraic.Some(*args.IncompleteDir)
	}
	if err := applySpeedLimit(&layer.MaxOverallDownloadLimit, args.SpeedLimitDown, args.SpeedLimitDownEn); err != nil {
		return layer, err
	}
	if err := applySpeedLimit(&layer.MaxOverallUploadLimit, args.SpeedLimitUp, args.SpeedLimitUpEn); err != nil {
		return layer, err
	}
	if err := applySeedOptions(&layer, args); err != nil {
		return layer, err
	}
	if args.DownloadQueueSize != nil {
		layer.MaxConcurrentDownloads = algebraic.Some(*args.DownloadQueueSize)
	}
	if !layer.IsEmpty() {
		if err := layer.ValidateGlobalScope(); err != nil {
			return layer, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
		}
	}
	return layer, nil
}

func applySeedOptions(layer *option.GlobalOptionLayer, args sessionSetArgs) error {
	if args.SeedRatioLimited != nil && !*args.SeedRatioLimited {
		layer.SeedRatio = algebraic.Some(0.0)
	} else if args.SeedRatioLimit != nil {
		if math.IsNaN(*args.SeedRatioLimit) || math.IsInf(*args.SeedRatioLimit, 0) || *args.SeedRatioLimit < 0 {
			return fmt.Errorf("%w: seedRatioLimit must be a finite non-negative number", ErrBadRequest)
		}
		layer.SeedRatio = algebraic.Some(*args.SeedRatioLimit)
	}
	// In Kakera core, SeedTime=Some(0) stops seeding immediately (--seed-time=0) while None means unlimited.
	// Never write Some(0) when idle-seeding-limit-enabled is false.
	if args.IdleSeedingLimit != nil && (args.IdleSeedingLimitEn == nil || *args.IdleSeedingLimitEn) {
		if *args.IdleSeedingLimit < 0 || *args.IdleSeedingLimit > math.MaxInt64/int64(time.Minute) {
			return fmt.Errorf("%w: idle-seeding-limit out of range", ErrBadRequest)
		}
		layer.SeedTime = algebraic.Some(algebraic.FromStdDuration(time.Duration(*args.IdleSeedingLimit) * time.Minute))
	}
	return nil
}

func applySpeedLimit(dst *algebraic.Option[option.ByteRate], kbps *int64, enabled *bool) error {
	if enabled != nil && !*enabled {
		*dst = algebraic.Some(option.UnlimitedByteRate())
		return nil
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
	*dst = algebraic.Some(br)
	return nil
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
		dlSpeed += t.Progress.DownloadSpeed
		ulSpeed += t.Progress.UploadSpeed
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
