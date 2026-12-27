package aria2rpc

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/engine"
)

const (
	maxPeerIDPrefixLen = 20
	maxPeerAgentLen    = 256
	maxListenPort      = 65535
)

type RuntimeOptionPatch struct {
	AsyncDNSServer       algebraic.Option[string]
	BTEnableLPD          algebraic.Option[bool]
	DisableIPv6          algebraic.Option[bool]
	DiskCache            algebraic.Option[string]
	EnableDHT            algebraic.Option[bool]
	EnablePeerExchange   algebraic.Option[bool]
	ListenPort           algebraic.Option[int]
	Log                  algebraic.Option[string]
	LogLevel             algebraic.Option[string]
	NoProxy              algebraic.Option[string]
	OnBTDownloadComplete algebraic.Option[string]
	OnDownloadComplete   algebraic.Option[string]
	OnDownloadError      algebraic.Option[string]
	OnDownloadPause      algebraic.Option[string]
	OnDownloadStart      algebraic.Option[string]
	OnDownloadStop       algebraic.Option[string]
	PeerAgent            algebraic.Option[string]
	PeerIDPrefix         algebraic.Option[string]
}

func (p RuntimeOptionPatch) IsEmpty() bool {
	return p.isCoreEmpty() && p.isBTEmpty() && p.isHooksEmpty()
}

func (p RuntimeOptionPatch) isCoreEmpty() bool {
	return !p.AsyncDNSServer.IsSome() &&
		!p.DisableIPv6.IsSome() &&
		!p.DiskCache.IsSome() &&
		!p.Log.IsSome() &&
		!p.LogLevel.IsSome() &&
		!p.NoProxy.IsSome()
}

func (p RuntimeOptionPatch) isBTEmpty() bool {
	return !p.BTEnableLPD.IsSome() &&
		!p.EnableDHT.IsSome() &&
		!p.EnablePeerExchange.IsSome() &&
		!p.ListenPort.IsSome() &&
		!p.PeerAgent.IsSome() &&
		!p.PeerIDPrefix.IsSome()
}

func (p RuntimeOptionPatch) isHooksEmpty() bool {
	return !p.OnBTDownloadComplete.IsSome() &&
		!p.OnDownloadComplete.IsSome() &&
		!p.OnDownloadError.IsSome() &&
		!p.OnDownloadPause.IsSome() &&
		!p.OnDownloadStart.IsSome() &&
		!p.OnDownloadStop.IsSome()
}

func (p RuntimeOptionPatch) FormatMap() map[string]string {
	out := make(map[string]string)
	p.formatCore(out)
	p.formatBT(out)
	p.formatHooks(out)
	return out
}

func (p RuntimeOptionPatch) formatCore(out map[string]string) {
	if v, ok := p.AsyncDNSServer.Get(); ok {
		out["async-dns-server"] = v
	}
	if v, ok := p.DisableIPv6.Get(); ok {
		out["disable-ipv6"] = strconv.FormatBool(v)
	}
	if v, ok := p.DiskCache.Get(); ok {
		out["disk-cache"] = v
	}
	if v, ok := p.Log.Get(); ok {
		out["log"] = v
	}
	if v, ok := p.LogLevel.Get(); ok {
		out["log-level"] = v
	}
	if v, ok := p.NoProxy.Get(); ok {
		out["no-proxy"] = v
	}
}

func (p RuntimeOptionPatch) formatBT(out map[string]string) {
	if v, ok := p.BTEnableLPD.Get(); ok {
		out["bt-enable-lpd"] = strconv.FormatBool(v)
	}
	if v, ok := p.EnableDHT.Get(); ok {
		out["enable-dht"] = strconv.FormatBool(v)
	}
	if v, ok := p.EnablePeerExchange.Get(); ok {
		out["enable-peer-exchange"] = strconv.FormatBool(v)
	}
	if v, ok := p.ListenPort.Get(); ok {
		out["listen-port"] = strconv.Itoa(v)
	}
	if v, ok := p.PeerAgent.Get(); ok {
		out["peer-agent"] = v
	}
	if v, ok := p.PeerIDPrefix.Get(); ok {
		out["peer-id-prefix"] = v
	}
}

func (p RuntimeOptionPatch) formatHooks(out map[string]string) {
	if v, ok := p.OnBTDownloadComplete.Get(); ok {
		out["on-bt-download-complete"] = v
	}
	if v, ok := p.OnDownloadComplete.Get(); ok {
		out["on-download-complete"] = v
	}
	if v, ok := p.OnDownloadError.Get(); ok {
		out["on-download-error"] = v
	}
	if v, ok := p.OnDownloadPause.Get(); ok {
		out["on-download-pause"] = v
	}
	if v, ok := p.OnDownloadStart.Get(); ok {
		out["on-download-start"] = v
	}
	if v, ok := p.OnDownloadStop.Get(); ok {
		out["on-download-stop"] = v
	}
}

type RuntimeOptionsStore interface {
	GetRuntimeOptions() map[string]string
	ValidateAndApplyRuntimeOptions(ctx context.Context, patch RuntimeOptionPatch, hasSecret bool) (rollback func(context.Context), err error)
}

func RuntimeOptionKeys() [18]string {
	return [18]string{
		"async-dns-server",
		"bt-enable-lpd",
		"disable-ipv6",
		"disk-cache",
		"enable-dht",
		"enable-peer-exchange",
		"listen-port",
		"log",
		"log-level",
		"no-proxy",
		"on-bt-download-complete",
		"on-download-complete",
		"on-download-error",
		"on-download-pause",
		"on-download-start",
		"on-download-stop",
		"peer-agent",
		"peer-id-prefix",
	}
}

func runtimeOptionKeys() [18]string {
	return RuntimeOptionKeys()
}

func isRuntimeOptionKey(key string) bool {
	switch key {
	case "async-dns-server",
		"bt-enable-lpd",
		"disable-ipv6",
		"disk-cache",
		"enable-dht",
		"enable-peer-exchange",
		"listen-port",
		"log",
		"log-level",
		"no-proxy",
		"on-bt-download-complete",
		"on-download-complete",
		"on-download-error",
		"on-download-pause",
		"on-download-start",
		"on-download-stop",
		"peer-agent",
		"peer-id-prefix":
		return true
	default:
		return false
	}
}

func deleteRuntimeOptionKeys(out map[string]string) {
	for _, k := range runtimeOptionKeys() {
		delete(out, k)
	}
}

func (s *Server) applyGlobalRuntimeOptions(out map[string]string) {
	if s.runtimeOptions == nil {
		mergeReadOnlyGlobalOptions(out, s.runtimeConfig().readOnlyGlobalOptions)
		return
	}
	deleteRuntimeOptionKeys(out)
	for k, v := range s.runtimeOptions.GetRuntimeOptions() {
		if isRuntimeOptionKey(k) {
			out[k] = v
		}
	}
}

func (s *Server) stripTaskRuntimeOptions(out map[string]string) map[string]string {
	if s.runtimeOptions != nil {
		deleteRuntimeOptionKeys(out)
	}
	return out
}

func (s *Server) rejectTaskRuntimeOptions(raw map[string]any) *rpcError {
	if s.runtimeOptions == nil || len(raw) == 0 {
		return nil
	}
	for _, k := range runtimeOptionKeys() {
		if _, exists := raw[k]; exists {
			return engineRPCErr(fmt.Errorf("%w: option %q is a global runtime option and cannot be set per task", engine.ErrInvalidOption, k))
		}
	}
	return nil
}

func (s *Server) changeGlobalOptionWithRuntime(ctx context.Context, rawOpts map[string]any) (any, *rpcError) {
	runtimeRaw, layerRaw := splitRuntimeOptions(rawOpts)
	if len(runtimeRaw) == 0 {
		layer, err := MapAria2ToGlobalOptionLayer(rawOpts)
		if err != nil {
			return nil, engineRPCErr(err)
		}
		if err := s.backend.ChangeGlobalOption(ctx, layer); err != nil {
			return nil, engineRPCErr(err)
		}
		return "OK", nil
	}
	layer, err := MapAria2ToGlobalOptionLayer(layerRaw)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	normalized, err := parseRuntimeOptions(runtimeRaw)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	hasSecret, _ := s.currentSecret()
	rollback, err := s.runtimeOptions.ValidateAndApplyRuntimeOptions(ctx, normalized, hasSecret)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	if !layer.IsEmpty() {
		if err := s.backend.ChangeGlobalOption(ctx, layer); err != nil {
			if rollback != nil {
				rollback(ctx)
			}
			return nil, engineRPCErr(err)
		}
	}
	return "OK", nil
}

func splitRuntimeOptions(raw map[string]any) (runtimeRaw, layerRaw map[string]any) {
	for k, v := range raw {
		if isRuntimeOptionKey(k) {
			if runtimeRaw == nil {
				runtimeRaw = make(map[string]any)
			}
			runtimeRaw[k] = v
			continue
		}
		if layerRaw == nil {
			layerRaw = make(map[string]any)
		}
		layerRaw[k] = v
	}
	return runtimeRaw, layerRaw
}

func parseRuntimeOptions(raw map[string]any) (RuntimeOptionPatch, error) {
	var out RuntimeOptionPatch
	for _, k := range runtimeOptionKeys() {
		v, ok := raw[k]
		if !ok {
			continue
		}
		if err := applyRuntimeOptionValue(&out, k, v); err != nil {
			return RuntimeOptionPatch{}, err
		}
	}
	return out, nil
}

func applyRuntimeOptionValue(out *RuntimeOptionPatch, key string, val any) error {
	switch key {
	case "log-level", "log", "no-proxy", "disk-cache", "async-dns-server", "disable-ipv6":
		return applyRuntimeCoreOption(out, key, val)
	case "listen-port", "enable-dht", "enable-peer-exchange", "bt-enable-lpd", "peer-id-prefix", "peer-agent":
		return applyRuntimeBTOption(out, key, val)
	case "on-download-start", "on-download-pause", "on-download-stop",
		"on-download-complete", "on-download-error", "on-bt-download-complete":
		return applyRuntimeHookOption(out, key, val)
	default:
		return fmt.Errorf("%w: unsupported runtime option %q", engine.ErrInvalidOption, key)
	}
}

func applyRuntimeCoreOption(out *RuntimeOptionPatch, key string, val any) error {
	switch key {
	case "log-level":
		v, err := parseRuntimeLogLevel(key, val)
		if err != nil {
			return err
		}
		out.LogLevel = algebraic.Some(v)
	case "log":
		v, err := parseRuntimeLogPath(key, val)
		if err != nil {
			return err
		}
		out.Log = algebraic.Some(v)
	case "no-proxy":
		v, err := parseRuntimeCSV(key, val, true)
		if err != nil {
			return err
		}
		out.NoProxy = algebraic.Some(v)
	case "disk-cache":
		v, err := parseRuntimeDiskCache(key, val)
		if err != nil {
			return err
		}
		out.DiskCache = algebraic.Some(v)
	case "async-dns-server":
		v, err := parseRuntimeCSV(key, val, false)
		if err != nil {
			return err
		}
		out.AsyncDNSServer = algebraic.Some(v)
	case "disable-ipv6":
		v, err := optAsBool(key, val)
		if err != nil {
			return err
		}
		out.DisableIPv6 = algebraic.Some(v)
	}
	return nil
}

func applyRuntimeBTOption(out *RuntimeOptionPatch, key string, val any) error {
	switch key {
	case "listen-port":
		v, err := parseRuntimeListenPort(key, val)
		if err != nil {
			return err
		}
		out.ListenPort = algebraic.Some(v)
	case "enable-dht":
		v, err := optAsBool(key, val)
		if err != nil {
			return err
		}
		out.EnableDHT = algebraic.Some(v)
	case "enable-peer-exchange":
		v, err := optAsBool(key, val)
		if err != nil {
			return err
		}
		out.EnablePeerExchange = algebraic.Some(v)
	case "bt-enable-lpd":
		v, err := optAsBool(key, val)
		if err != nil {
			return err
		}
		out.BTEnableLPD = algebraic.Some(v)
	case "peer-id-prefix":
		v, err := parseRuntimeBoundedString(key, val, maxPeerIDPrefixLen)
		if err != nil {
			return err
		}
		out.PeerIDPrefix = algebraic.Some(v)
	case "peer-agent":
		v, err := parseRuntimeBoundedString(key, val, maxPeerAgentLen)
		if err != nil {
			return err
		}
		out.PeerAgent = algebraic.Some(v)
	}
	return nil
}

func applyRuntimeHookOption(out *RuntimeOptionPatch, key string, val any) error {
	v, err := parseRuntimeHookScript(key, val)
	if err != nil {
		return err
	}
	switch key {
	case "on-download-start":
		out.OnDownloadStart = algebraic.Some(v)
	case "on-download-pause":
		out.OnDownloadPause = algebraic.Some(v)
	case "on-download-stop":
		out.OnDownloadStop = algebraic.Some(v)
	case "on-download-complete":
		out.OnDownloadComplete = algebraic.Some(v)
	case "on-download-error":
		out.OnDownloadError = algebraic.Some(v)
	case "on-bt-download-complete":
		out.OnBTDownloadComplete = algebraic.Some(v)
	}
	return nil
}

func parseRuntimeLogLevel(key string, val any) (string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return "", err
	}
	if hasASCIIControlChar(s) {
		return "", fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	norm := strings.ToLower(strings.TrimSpace(s))
	if norm == "notice" {
		norm = "info"
	}
	switch norm {
	case "debug", "info", "warn", "error":
		return norm, nil
	default:
		return "", fmt.Errorf("%w: %s must be debug, info, notice, warn, or error", engine.ErrInvalidOption, key)
	}
}

func parseRuntimeLogPath(key string, val any) (string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", nil
	}
	if hasASCIIControlChar(s) {
		return "", fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	if strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("%w: %s must not be whitespace-only", engine.ErrInvalidOption, key)
	}
	return s, nil
}

func parseRuntimeCSV(key string, val any, dropEmpty bool) (string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return "", err
	}
	if hasASCIIControlChar(s) {
		return "", fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	if s == "" {
		return "", nil
	}
	var tokens []string
	for part := range strings.SplitSeq(s, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			if dropEmpty {
				continue
			}
			return "", fmt.Errorf("%w: %s must not contain empty entries", engine.ErrInvalidOption, key)
		}
		tokens = append(tokens, tok)
	}
	joined := strings.Join(tokens, ",")
	if len(joined) > MaxReadOnlyGlobalOptionValueLen {
		return "", fmt.Errorf("%w: %s exceeds %d bytes", engine.ErrInvalidOption, key, MaxReadOnlyGlobalOptionValueLen)
	}
	return joined, nil
}

func parseRuntimeDiskCache(key string, val any) (string, error) {
	bs, err := optAsByteSize(key, val)
	if err != nil {
		return "", err
	}
	if bs.Bytes() <= 0 {
		return "", fmt.Errorf("%w: %s must be greater than 0", engine.ErrInvalidOption, key)
	}
	return strconv.FormatInt(bs.Bytes(), 10), nil
}

func parseRuntimeListenPort(key string, val any) (int, error) {
	p, err := optAsInt(key, val)
	if err != nil {
		return 0, err
	}
	if p < 0 || p > maxListenPort {
		return 0, fmt.Errorf("%w: %s must be between 0 and %d", engine.ErrInvalidOption, key, maxListenPort)
	}
	return p, nil
}

func parseRuntimeBoundedString(key string, val any, maxLen int) (string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return "", err
	}
	if len(s) == 0 || len(s) > maxLen {
		return "", fmt.Errorf("%w: %s length must be between 1 and %d bytes", engine.ErrInvalidOption, key, maxLen)
	}
	if hasASCIIControlChar(s) {
		return "", fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	if strings.TrimSpace(s) == "" {
		return "", fmt.Errorf("%w: %s must not be whitespace-only", engine.ErrInvalidOption, key)
	}
	return s, nil
}

func parseRuntimeHookScript(key string, val any) (string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return "", err
	}
	if s == "" {
		return "", nil
	}
	if hasASCIIControlChar(s) {
		return "", fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", fmt.Errorf("%w: %s must not be whitespace-only", engine.ErrInvalidOption, key)
	}
	return trimmed, nil
}
