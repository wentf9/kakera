package main

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/host/config"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/engine/extproto"
	"github.com/wentf9/kakera/internal/host/hook"
	"github.com/wentf9/kakera/internal/host/sys"
)

const (
	aria2MaxPeerIDPrefixLen = 20
	aria2MaxPeerAgentLen    = 256
	aria2MaxListenPort      = 65535
)

type patchStageHook func(prevDB, prevRT, nextDB, nextRT config.SparseLayer) error

type patchRollbackEntry struct {
	key       string
	hadPrevDB bool
	prevDBVal jsontext.Value
	hadNextDB bool
	nextDBVal jsontext.Value
	hadPrevRT bool
	prevRTVal jsontext.Value
	hadNextRT bool
	nextRTVal jsontext.Value
}

func (r *configReloader) ApplyPatchWithRollback(
	ctx context.Context,
	rawPatch config.SparseLayer,
	temporary, checkPrivilege bool,
) (ReloadReport, func(context.Context), error) {
	var captured []patchRollbackEntry
	report, err := r.applyPatchWithHook(ctx, rawPatch, temporary, checkPrivilege, func(prevDB, prevRT, nextDB, nextRT config.SparseLayer) error {
		var capErr error
		captured, capErr = capturePatchRollback(prevDB, prevRT, nextDB, nextRT)
		return capErr
	})
	if err != nil || len(captured) == 0 {
		return report, nil, err
	}
	return report, r.buildPatchRollback(captured), nil
}

func capturePatchRollback(prevDB, prevRT, nextDB, nextRT config.SparseLayer) ([]patchRollbackEntry, error) {
	keySet := make(map[string]struct{}, prevDB.Len()+prevRT.Len()+nextDB.Len()+nextRT.Len())
	addSparseKeys(keySet, prevDB)
	addSparseKeys(keySet, prevRT)
	addSparseKeys(keySet, nextDB)
	addSparseKeys(keySet, nextRT)

	var entries []patchRollbackEntry
	for _, key := range slices.Sorted(maps.Keys(keySet)) {
		prevDBVal, hadPrevDB := prevDB.Get(key)
		nextDBVal, hadNextDB := nextDB.Get(key)
		prevRTVal, hadPrevRT := prevRT.Get(key)
		nextRTVal, hadNextRT := nextRT.Get(key)

		dbEq, err := sparseEntryCanonicalEqual(key, hadPrevDB, prevDBVal, hadNextDB, nextDBVal)
		if err != nil {
			return nil, err
		}
		rtEq, err := sparseEntryCanonicalEqual(key, hadPrevRT, prevRTVal, hadNextRT, nextRTVal)
		if err != nil {
			return nil, err
		}
		if dbEq && rtEq {
			continue
		}
		entries = append(entries, patchRollbackEntry{
			key:       key,
			hadPrevDB: hadPrevDB,
			prevDBVal: prevDBVal,
			hadNextDB: hadNextDB,
			nextDBVal: nextDBVal,
			hadPrevRT: hadPrevRT,
			prevRTVal: prevRTVal,
			hadNextRT: hadNextRT,
			nextRTVal: nextRTVal,
		})
	}
	return entries, nil
}

func addSparseKeys(dst map[string]struct{}, layer config.SparseLayer) {
	for _, k := range layer.Keys() {
		dst[k] = struct{}{}
	}
}

func sparseEntryCanonicalEqual(key string, hasA bool, a jsontext.Value, hasB bool, b jsontext.Value) (bool, error) {
	if hasA != hasB {
		return false, nil
	}
	if !hasA {
		return true, nil
	}
	return canonicalJSONEqual(key, slices.Clone(a), slices.Clone(b))
}

func (r *configReloader) buildPatchRollback(entries []patchRollbackEntry) func(context.Context) {
	var once sync.Once
	return func(rbCtx context.Context) {
		once.Do(func() {
			r.runPatchRollback(rbCtx, entries)
		})
	}
}

func (r *configReloader) runPatchRollback(rbCtx context.Context, entries []patchRollbackEntry) {
	if rbCtx == nil {
		rbCtx = context.Background()
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(rbCtx), dbRollbackTimeout)
	defer cancel()

	r.mu.Lock()
	postWrite, postSync := r.runPatchRollbackLocked(c, entries)
	r.mu.Unlock()
	if postSync.hasAsync() {
		r.scheduleBTAsyncRefresh(postSync)
	}
	if postWrite != nil {
		postWrite()
	}
}

func (r *configReloader) runPatchRollbackLocked(ctx context.Context, entries []patchRollbackEntry) (func(), btPostReloadSync) {
	if !r.valid || r.closed {
		if r.logger != nil {
			r.logger.Warn("skipping config patch rollback: reloader is closed")
		}
		return nil, btPostReloadSync{}
	}
	nextDB, nextRT, matched, err := r.stageRollbackCASLocked(entries)
	if err != nil {
		r.logRollbackError(err)
		return nil, btPostReloadSync{}
	}
	if matched == 0 {
		return nil, btPostReloadSync{}
	}
	candidate, err := r.resolveStackLocked(r.yamlLayer, nextDB, nextRT, r.yamlDownload)
	if err != nil {
		r.logRollbackError(err)
		return nil, btPostReloadSync{}
	}
	r.enforceReadOnlyLocked(&candidate)
	rbReport, rbSync, rbErr := r.commitLayerChangeLocked(ctx, nextDB, nextRT, candidate, false, false, false)
	if rbErr != nil {
		r.logRollbackError(rbErr)
		return rbReport.AfterResponseFlush, btPostReloadSync{}
	}
	return rbReport.AfterResponseFlush, rbSync
}

func (r *configReloader) stageRollbackCASLocked(entries []patchRollbackEntry) (config.SparseLayer, config.SparseLayer, int, error) {
	var zero config.SparseLayer
	nextDB := r.dbLayer.Clone()
	nextRT := r.runtimeLayer.Clone()
	matched := 0
	for _, e := range entries {
		curDB, hasCurDB := r.dbLayer.Get(e.key)
		curRT, hasCurRT := r.runtimeLayer.Get(e.key)
		dbMatch, err := sparseEntryCanonicalEqual(e.key, hasCurDB, curDB, e.hadNextDB, e.nextDBVal)
		if err != nil {
			return zero, zero, 0, err
		}
		rtMatch, err := sparseEntryCanonicalEqual(e.key, hasCurRT, curRT, e.hadNextRT, e.nextRTVal)
		if err != nil {
			return zero, zero, 0, err
		}
		if !dbMatch || !rtMatch {
			continue
		}
		matched++
		if err := restoreSparseEntry(&nextDB, e.key, e.hadPrevDB, e.prevDBVal); err != nil {
			return zero, zero, 0, err
		}
		if err := restoreSparseEntry(&nextRT, e.key, e.hadPrevRT, e.prevRTVal); err != nil {
			return zero, zero, 0, err
		}
	}
	return nextDB, nextRT, matched, nil
}

func restoreSparseEntry(dst *config.SparseLayer, key string, had bool, val jsontext.Value) error {
	if had {
		return dst.Set(key, val)
	}
	dst.Delete(key)
	return nil
}

func (r *configReloader) logRollbackError(err error) {
	if r.logger != nil {
		r.logger.Error("rollback config patch failed", slog.String("error", redact.Error(err)))
	}
}

type aria2HookOptionMapping struct {
	aria2Key  string
	configKey string
	kind      fsm.HookKind
}

func aria2HookOptionMappings() [6]aria2HookOptionMapping {
	return [6]aria2HookOptionMapping{
		{"on-download-start", "hooks.on_download_start", fsm.HookStart},
		{"on-download-pause", "hooks.on_download_pause", fsm.HookPause},
		{"on-download-stop", "hooks.on_download_stop", fsm.HookStop},
		{"on-download-complete", "hooks.on_download_complete", fsm.HookComplete},
		{"on-download-error", "hooks.on_download_error", fsm.HookError},
		{"on-bt-download-complete", "hooks.on_bt_download_complete", fsm.HookBtComplete},
	}
}

func buildRuntimeGlobalOptions(cfg *config.Config, btWrap *toggleableBTEngine) map[string]string {
	if cfg == nil {
		return nil
	}
	out := initialReadOnlyGlobalOptions(cfg, btWrap)
	if out == nil {
		out = make(map[string]string, 10)
	}
	if cfg.Log.File != "" {
		out["log"] = cfg.Log.File
	}
	out["disk-cache"] = strconv.FormatInt(cfg.Storage.DiskBufferBudget.Bytes(), 10)
	if len(cfg.Network.DNSServers) > 0 {
		out["async-dns-server"] = strings.Join(cfg.Network.DNSServers, ",")
	}
	out["disable-ipv6"] = strconv.FormatBool(isIPv6Disabled(cfg))
	for _, m := range aria2HookOptionMappings() {
		if script := cfg.Hooks.Scripts[m.kind]; script != "" {
			out[m.aria2Key] = script
		}
	}
	return out
}

//kakera:opaque
//kakera:failclosed
type runtimeOptionsStoreAdapter struct {
	valid     bool
	reloader  *reloaderSlot
	btWrapper *toggleableBTEngine
	initial   map[string]string
}

var _ aria2rpc.RuntimeOptionsStore = (*runtimeOptionsStoreAdapter)(nil)

func newRuntimeOptionsStoreAdapter(
	cfg *config.Config,
	btWrap *toggleableBTEngine,
	reloader *reloaderSlot,
) *runtimeOptionsStoreAdapter {
	if reloader == nil {
		return nil
	}
	return &runtimeOptionsStoreAdapter{
		valid:     true,
		reloader:  reloader,
		btWrapper: btWrap,
		initial:   maps.Clone(buildRuntimeGlobalOptions(cfg, btWrap)),
	}
}

func (a *runtimeOptionsStoreAdapter) IsValid() bool {
	return a != nil && a.valid && a.reloader != nil
}

func (a *runtimeOptionsStoreAdapter) GetRuntimeOptions() map[string]string {
	if !a.IsValid() {
		return nil
	}
	reloader := a.reloader.load()
	if reloader == nil {
		return maps.Clone(a.initial)
	}
	snap := reloader.Snapshot()
	if len(snap.Sources) == 0 {
		return nil
	}
	return buildRuntimeGlobalOptions(&snap.Config, a.btWrapper)
}

func (a *runtimeOptionsStoreAdapter) ValidateAndApplyRuntimeOptions(
	ctx context.Context,
	patch aria2rpc.RuntimeOptionPatch,
	hasSecret bool,
) (func(context.Context), error) {
	if !a.IsValid() {
		return nil, engine.ErrEngineClosed
	}
	if patch.IsEmpty() {
		return nil, nil
	}
	reloader := a.reloader.load()
	if reloader == nil || !reloader.IsValid() {
		return nil, engine.ErrEngineClosed
	}
	sparse, hasPrivileged, err := encodeAria2RuntimePatch(patch)
	if err != nil {
		return nil, err
	}
	if !hasSecret && hasPrivileged {
		return nil, fmt.Errorf("%w: privileged runtime option requires rpc secret", engine.ErrInvalidOption)
	}
	report, rollback, err := reloader.ApplyPatchWithRollback(ctx, sparse, false, true)
	if report.AfterResponseFlush != nil {
		report.AfterResponseFlush()
	}
	if err != nil {
		return nil, mapRuntimeOptionPatchError(err)
	}
	return rollback, nil
}

type runtimePatchEncoder struct {
	sparse        config.SparseLayer
	hasPrivileged bool
}

func (e *runtimePatchEncoder) set(cfgKey string, val any) error {
	raw, err := jsonv2.Marshal(val, jsonv2.Deterministic(true))
	if err != nil {
		return fmt.Errorf("%w: encode %s", engine.ErrInvalidOption, cfgKey)
	}
	if spec, ok := config.LookupFieldSpec(cfgKey); ok && spec.Privileged {
		e.hasPrivileged = true
	}
	if err := e.sparse.Set(cfgKey, jsontext.Value(raw)); err != nil {
		return fmt.Errorf("%w: %s", engine.ErrInvalidOption, redact.Error(err))
	}
	return nil
}

func encodeAria2RuntimePatch(patch aria2rpc.RuntimeOptionPatch) (config.SparseLayer, bool, error) {
	var zero config.SparseLayer
	enc := runtimePatchEncoder{sparse: config.NewSparseLayer()}
	if err := encodeAria2RuntimeCore(&enc, patch); err != nil {
		return zero, false, err
	}
	if err := encodeAria2RuntimeBT(&enc, patch); err != nil {
		return zero, false, err
	}
	if err := encodeAria2RuntimeHooks(&enc, patch); err != nil {
		return zero, false, err
	}
	return enc.sparse, enc.hasPrivileged, nil
}

func encodeAria2RuntimeCore(enc *runtimePatchEncoder, patch aria2rpc.RuntimeOptionPatch) error {
	if v, ok := patch.AsyncDNSServer.Get(); ok {
		if err := encodeAria2DNSServers(enc, "async-dns-server", v); err != nil {
			return err
		}
	}
	if v, ok := patch.DisableIPv6.Get(); ok {
		pref := "auto"
		if v {
			pref = "ipv4_only"
		}
		if err := enc.set("network.ip_preference", pref); err != nil {
			return err
		}
	}
	if v, ok := patch.DiskCache.Get(); ok {
		if err := encodeAria2DiskCache(enc, "disk-cache", v); err != nil {
			return err
		}
	}
	if v, ok := patch.Log.Get(); ok {
		if err := encodeAria2LogPath(enc, "log", v); err != nil {
			return err
		}
	}
	if v, ok := patch.LogLevel.Get(); ok {
		if err := encodeAria2LogLevel(enc, "log-level", v); err != nil {
			return err
		}
	}
	if v, ok := patch.NoProxy.Get(); ok {
		if err := encodeAria2NoProxy(enc, "no-proxy", v); err != nil {
			return err
		}
	}
	return nil
}

func encodeAria2RuntimeBT(enc *runtimePatchEncoder, patch aria2rpc.RuntimeOptionPatch) error {
	if v, ok := patch.BTEnableLPD.Get(); ok {
		if err := enc.set("bt.enable_lpd", v); err != nil {
			return err
		}
	}
	if v, ok := patch.EnableDHT.Get(); ok {
		if err := enc.set("bt.enable_dht", v); err != nil {
			return err
		}
	}
	if v, ok := patch.EnablePeerExchange.Get(); ok {
		if err := enc.set("bt.enable_pex", v); err != nil {
			return err
		}
	}
	if v, ok := patch.ListenPort.Get(); ok {
		if v < 0 || v > aria2MaxListenPort {
			return fmt.Errorf("%w: listen-port must be an integer between 0 and %d", engine.ErrInvalidOption, aria2MaxListenPort)
		}
		if err := enc.set("bt.listen_port", v); err != nil {
			return err
		}
	}
	if v, ok := patch.PeerAgent.Get(); ok {
		if err := encodeAria2BoundedString(enc, "peer-agent", "bt.user_agent", v, aria2MaxPeerAgentLen); err != nil {
			return err
		}
	}
	if v, ok := patch.PeerIDPrefix.Get(); ok {
		if err := encodeAria2BoundedString(enc, "peer-id-prefix", "bt.peer_id_prefix", v, aria2MaxPeerIDPrefixLen); err != nil {
			return err
		}
	}
	return nil
}

func encodeAria2RuntimeHooks(enc *runtimePatchEncoder, patch aria2rpc.RuntimeOptionPatch) error {
	hooks := [6]struct {
		aria2Key  string
		configKey string
		val       algebraic.Option[string]
	}{
		{"on-bt-download-complete", "hooks.on_bt_download_complete", patch.OnBTDownloadComplete},
		{"on-download-complete", "hooks.on_download_complete", patch.OnDownloadComplete},
		{"on-download-error", "hooks.on_download_error", patch.OnDownloadError},
		{"on-download-pause", "hooks.on_download_pause", patch.OnDownloadPause},
		{"on-download-start", "hooks.on_download_start", patch.OnDownloadStart},
		{"on-download-stop", "hooks.on_download_stop", patch.OnDownloadStop},
	}
	for _, h := range hooks {
		if v, ok := h.val.Get(); ok {
			if err := encodeAria2HookScript(enc, h.aria2Key, h.configKey, v); err != nil {
				return err
			}
		}
	}
	return nil
}

func encodeAria2LogLevel(enc *runtimePatchEncoder, key, s string) error {
	if hasASCIIControlChar(s) {
		return fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	norm := strings.ToLower(strings.TrimSpace(s))
	if norm == "notice" {
		norm = "info"
	}
	switch norm {
	case "debug", "info", "warn", "error":
		return enc.set("log.level", norm)
	default:
		return fmt.Errorf("%w: %s must be debug, info, notice, warn, or error", engine.ErrInvalidOption, key)
	}
}

func encodeAria2LogPath(enc *runtimePatchEncoder, key, s string) error {
	if s != "" {
		if hasASCIIControlChar(s) {
			return fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
		}
		if strings.TrimSpace(s) == "" {
			return fmt.Errorf("%w: %s must not be whitespace-only", engine.ErrInvalidOption, key)
		}
	}
	return enc.set("log.file", s)
}

func encodeAria2NoProxy(enc *runtimePatchEncoder, key, s string) error {
	if hasASCIIControlChar(s) {
		return fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	if s == "" {
		return enc.set("proxy.no_proxy", []string{})
	}
	entries := sys.NormalizeNoProxyEntries([]string{s})
	if len(entries) == 0 {
		return enc.set("proxy.no_proxy", []string{})
	}
	if len(strings.Join(entries, ",")) > aria2rpc.MaxReadOnlyGlobalOptionValueLen {
		return fmt.Errorf("%w: %s exceeds %d bytes", engine.ErrInvalidOption, key, aria2rpc.MaxReadOnlyGlobalOptionValueLen)
	}
	return enc.set("proxy.no_proxy", entries)
}

func encodeAria2DiskCache(enc *runtimePatchEncoder, key, s string) error {
	bs, err := option.ParseByteSize(s)
	if err != nil || bs.Bytes() <= 0 {
		return fmt.Errorf("%w: %s must be a positive byte size", engine.ErrInvalidOption, key)
	}
	return enc.set("storage.disk_buffer_budget", strconv.FormatInt(bs.Bytes(), 10))
}

func encodeAria2DNSServers(enc *runtimePatchEncoder, key, s string) error {
	if hasASCIIControlChar(s) {
		return fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	if s == "" {
		return enc.set("network.dns_servers", []string{})
	}
	var entries []string
	for part := range strings.SplitSeq(s, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			return fmt.Errorf("%w: %s must not contain empty entries", engine.ErrInvalidOption, key)
		}
		entries = append(entries, tok)
	}
	if len(strings.Join(entries, ",")) > aria2rpc.MaxReadOnlyGlobalOptionValueLen {
		return fmt.Errorf("%w: %s exceeds %d bytes", engine.ErrInvalidOption, key, aria2rpc.MaxReadOnlyGlobalOptionValueLen)
	}
	return enc.set("network.dns_servers", entries)
}

func encodeAria2BoundedString(enc *runtimePatchEncoder, key, cfgKey, s string, maxLen int) error {
	if len(s) == 0 || len(s) > maxLen {
		return fmt.Errorf("%w: %s length must be between 1 and %d bytes", engine.ErrInvalidOption, key, maxLen)
	}
	if hasASCIIControlChar(s) {
		return fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("%w: %s must not be whitespace-only", engine.ErrInvalidOption, key)
	}
	return enc.set(cfgKey, s)
}

func encodeAria2HookScript(enc *runtimePatchEncoder, key, cfgKey, s string) error {
	if s == "" {
		return enc.set(cfgKey, "")
	}
	if hasASCIIControlChar(s) {
		return fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return fmt.Errorf("%w: %s must not be whitespace-only", engine.ErrInvalidOption, key)
	}
	return enc.set(cfgKey, trimmed)
}

func hasASCIIControlChar(s string) bool {
	for i := range len(s) {
		if b := s[i]; b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func mapRuntimeOptionPatchError(err error) error {
	switch {
	case errors.Is(err, engine.ErrEngineClosed):
		return err
	case errors.Is(err, errReloaderClosed),
		errors.Is(err, aria2rpc.ErrServerClosed),
		errors.Is(err, aria2rpc.ErrServerInvalid),
		errors.Is(err, sys.ErrSchedulerClosed),
		errors.Is(err, sys.ErrRouterClosed),
		errors.Is(err, sys.ErrInvalidDNSResolver),
		errors.Is(err, bt.ErrEngineClosed),
		errors.Is(err, bt.ErrInvalidEngine),
		errors.Is(err, extproto.ErrEngineClosed),
		errors.Is(err, extproto.ErrInvalidEngine),
		errors.Is(err, hook.ErrDispatcherClosed),
		errors.Is(err, hook.ErrInvalidDispatcher):
		return fmt.Errorf("%w: %w", engine.ErrEngineClosed, err)
	case errors.Is(err, config.ErrInvalidConfig),
		errors.Is(err, config.ErrConfigTooLarge),
		errors.Is(err, errConfigForbidden),
		errors.Is(err, errConfigLocked),
		errors.Is(err, errConfigReadOnly):
		return fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	default:
		return err
	}
}
