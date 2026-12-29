package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/sys"
)

//kakera:opaque
//kakera:failclosed
type compatGlobalConfigBridge struct {
	valid     bool
	reloader  *reloaderSlot
	btWrapper *toggleableBTEngine
}

var _ compat.GlobalConfigBridge = (*compatGlobalConfigBridge)(nil)

func newCompatGlobalConfigBridge(reloader *reloaderSlot, btWrap *toggleableBTEngine) compat.GlobalConfigBridge {
	if reloader == nil {
		return nil
	}
	return &compatGlobalConfigBridge{
		valid:     true,
		reloader:  reloader,
		btWrapper: btWrap,
	}
}

func (b *compatGlobalConfigBridge) IsValid() bool {
	return b != nil && b.valid && b.reloader != nil
}

func (b *compatGlobalConfigBridge) Snapshot(ctx context.Context) (compat.GlobalConfigSnapshot, error) {
	if !b.IsValid() {
		return compat.GlobalConfigSnapshot{}, compat.ErrConfigBridgeClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return compat.GlobalConfigSnapshot{}, ctx.Err()
	}
	reloader := b.reloader.load()
	if reloader == nil {
		return compat.GlobalConfigSnapshot{}, compat.ErrConfigBridgeClosed
	}
	snap := reloader.Snapshot()
	if len(snap.Sources) == 0 {
		return compat.GlobalConfigSnapshot{}, compat.ErrConfigBridgeClosed
	}
	cfg := &snap.Config

	dir := snap.TargetDir
	if dir == "" {
		dir = cfg.Storage.Dir
	}
	tempDir := snap.TempDir
	if tempDir == "" {
		tempDir = cfg.Storage.TempDir
	}

	allProxy := ""
	if cfg.Proxy.Target.IsValid() && cfg.Proxy.Target.Kind != ports.ProxyKindDirect {
		allProxy = cfg.Proxy.Target.String()
	}

	out := compat.GlobalConfigSnapshot{
		Download:             cfg.GlobalOptions().Redacted(),
		Dir:                  dir,
		TempDir:              tempDir,
		DiskBufferBudget:     cfg.Storage.DiskBufferBudget,
		AllProxy:             allProxy,
		NoProxy:              sys.NormalizeNoProxyEntries(cfg.Proxy.NoProxy),
		LogLevel:             cfg.Log.Level,
		LogFile:              cfg.Log.File,
		DNSServers:           slices.Clone(cfg.Network.DNSServers),
		DisableIPv6:          isIPv6Disabled(cfg),
		OnDownloadStart:      cfg.Hooks.Scripts[fsm.HookStart],
		OnDownloadPause:      cfg.Hooks.Scripts[fsm.HookPause],
		OnDownloadStop:       cfg.Hooks.Scripts[fsm.HookStop],
		OnDownloadComplete:   cfg.Hooks.Scripts[fsm.HookComplete],
		OnDownloadError:      cfg.Hooks.Scripts[fsm.HookError],
		OnBTDownloadComplete: cfg.Hooks.Scripts[fsm.HookBtComplete],
	}
	populateCompatSnapshotBT(&out, cfg, b.btWrapper)
	return out, nil
}

func populateCompatSnapshotBT(dst *compat.GlobalConfigSnapshot, cfg *config.Config, btWrap *toggleableBTEngine) {
	if btWrap != nil {
		btCfg, enabled := btWrap.EffectiveClientConfig()
		if !enabled {
			return
		}
		dst.BTEnabled = true
		dst.BTListenPort = btCfg.ListenPort
		dst.BTEnableDHT = btCfg.EnableDHT
		dst.BTEnablePEX = btCfg.EnablePEX
		dst.BTEnableLPD = btCfg.EnableLPD
		dst.BTPeerIDPrefix = btCfg.PeerIDPrefix
		if dst.BTPeerIDPrefix == "" {
			dst.BTPeerIDPrefix = bt.DefaultPeerIDPrefix
		}
		dst.BTUserAgent = btCfg.UserAgent
		if dst.BTUserAgent == "" {
			dst.BTUserAgent = bt.DefaultUserAgent
		}
		return
	}
	if cfg == nil || !cfg.BT.Enabled {
		return
	}
	dst.BTEnabled = true
	dst.BTListenPort = cfg.BT.ListenPort
	dst.BTEnableDHT = cfg.BT.EnableDHT
	dst.BTEnablePEX = cfg.BT.EnablePEX
	dst.BTEnableLPD = cfg.BT.EnableLPD
	dst.BTPeerIDPrefix = cfg.BT.PeerIDPrefix
	dst.BTUserAgent = cfg.BT.UserAgent
}

func (b *compatGlobalConfigBridge) ApplyPatch(
	ctx context.Context,
	patch compat.GlobalConfigPatch,
	temporary, callerAuthenticated bool,
) error {
	if !b.IsValid() {
		return compat.ErrConfigBridgeClosed
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	reloader := b.reloader.load()
	if reloader == nil {
		return compat.ErrConfigBridgeClosed
	}
	if patch.IsEmpty() {
		return nil
	}
	sparse, err := config.FromRawMap(patch.Values())
	if err != nil {
		return fmt.Errorf("%w: %s", compat.ErrConfigInvalid, redact.Error(err))
	}
	report, err := reloader.ApplyPatch(ctx, sparse, temporary, callerAuthenticated)
	if report.AfterResponseFlush != nil {
		report.AfterResponseFlush()
	}
	if err != nil {
		return mapCompatConfigError(err)
	}
	return nil
}

func mapCompatConfigError(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case isRuntimeConfigClosedError(err), errors.Is(err, engine.ErrEngineClosed):
		return fmt.Errorf("%w: %s", compat.ErrConfigBridgeClosed, redact.Error(err))
	case errors.Is(err, errConfigForbidden):
		return fmt.Errorf("%w: %s", compat.ErrConfigForbidden, redact.Error(err))
	case errors.Is(err, errConfigLocked):
		return fmt.Errorf("%w: %s", compat.ErrConfigLocked, redact.Error(err))
	case errors.Is(err, config.ErrReadOnlyField), errors.Is(err, errConfigReadOnly):
		return fmt.Errorf("%w: %s", compat.ErrConfigReadOnly, redact.Error(err))
	case errors.Is(err, engine.ErrPermissionDenied),
		errors.Is(err, ports.ErrReadOnly),
		errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("%w: %s", engine.ErrPermissionDenied, redact.Error(err))
	case isCompatInvalidPathError(err):
		return fmt.Errorf("%w: %s", compat.ErrConfigInvalidPath, redact.Error(err))
	case errors.Is(err, config.ErrInvalidConfig),
		errors.Is(err, config.ErrConfigTooLarge),
		errors.Is(err, engine.ErrInvalidConfig),
		errors.Is(err, engine.ErrInvalidOption):
		return fmt.Errorf("%w: %s", compat.ErrConfigInvalid, redact.Error(err))
	default:
		return errors.New(redact.Error(err))
	}
}

func isCompatInvalidPathError(err error) bool {
	return errors.Is(err, engine.ErrInvalidPath) ||
		errors.Is(err, pathalg.ErrInvalidDir) ||
		errors.Is(err, pathalg.ErrNotAbsolute) ||
		errors.Is(err, pathalg.ErrPathTraversal) ||
		errors.Is(err, pathalg.ErrInvalidComponent) ||
		errors.Is(err, pathalg.ErrReservedName) ||
		errors.Is(err, pathalg.ErrComponentTooLong) ||
		errors.Is(err, pathalg.ErrEmptyPath) ||
		errors.Is(err, pathalg.ErrContainsNUL) ||
		errors.Is(err, pathalg.ErrInvalidUTF8) ||
		errors.Is(err, pathalg.ErrInvalidFlavor)
}
