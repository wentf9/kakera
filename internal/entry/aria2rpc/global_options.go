package aria2rpc

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

const (
	maxPeerIDPrefixLen      = 20
	maxPeerAgentLen         = 256
	maxListenPort           = 65535
	maxGlobalOptionValueLen = 4096
)

func (h *Handler) rpcGetGlobalOption(ctx context.Context, params []jsontext.Value) (any, *rpcError) {
	if len(params) != 0 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.getGlobalOption takes no parameters")
	}
	if h.globalConfig == nil {
		return nil, engineRPCErr(compat.ErrConfigBridgeClosed)
	}
	snap, err := h.globalConfig.Snapshot(ctx)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	return MapGlobalConfigSnapshotToAria2(snap), nil
}

func (h *Handler) rpcChangeGlobalOption(ctx context.Context, params []jsontext.Value, callerAuthed bool) (any, *rpcError) {
	if len(params) != 1 {
		return nil, newRPCErr(CodeInvalidParams, "aria2.changeGlobalOption expects 1 parameter")
	}
	rawOpts, rpcErr := decodeObjectParam(params[0], "options")
	if rpcErr != nil {
		return nil, rpcErr
	}
	patch, err := BuildGlobalConfigPatchFromAria2(rawOpts)
	if err != nil {
		return nil, engineRPCErr(err)
	}
	if h.globalConfig == nil {
		return nil, engineRPCErr(compat.ErrConfigBridgeClosed)
	}
	if !patch.IsEmpty() {
		if err := h.globalConfig.ApplyPatch(ctx, patch, false, callerAuthed); err != nil {
			return nil, engineRPCErr(err)
		}
	}
	return "OK", nil
}

// MapGlobalConfigSnapshotToAria2 projects the 44 supported global config keys into Aria2 kebab-case string options.
func MapGlobalConfigSnapshotToAria2(snap compat.GlobalConfigSnapshot) map[string]string {
	dl := snap.Download.Redacted()
	out := make(map[string]string, 44)
	encodeGlobalDownloadSnapshot(out, dl)
	encodeGlobalSystemSnapshot(out, snap)
	return out
}

func encodeGlobalDownloadSnapshot(out map[string]string, dl option.GlobalOptions) {
	out["max-overall-download-limit"] = dl.MaxOverallDownloadLimit.String()
	out["max-overall-upload-limit"] = dl.MaxOverallUploadLimit.String()
	out["max-concurrent-downloads"] = strconv.Itoa(dl.MaxConcurrentDownloads)
	out["max-connection-per-server"] = strconv.Itoa(dl.MaxConnectionPerServer)
	out["split"] = strconv.Itoa(dl.Split)
	out["min-split-size"] = dl.MinSplitSize.String()
	out["max-download-limit"] = dl.MaxDownloadLimit.String()
	out["max-upload-limit"] = dl.MaxUploadLimit.String()
	if len(dl.Header) > 0 {
		out["header"] = strings.Join(dl.Header, "\n")
	}
	out["user-agent"] = dl.UserAgent
	if dl.Referer != "" {
		out["referer"] = dl.Referer
	}
	out["seed-ratio"] = formatFloatOption(dl.SeedRatio)
	if dur, ok := dl.SeedTime.Duration(); ok {
		out["seed-time"] = formatMinutesDuration(dur)
	}
	out["max-tries"] = strconv.Itoa(dl.MaxTries)
	out["retry-wait"] = formatSecondsDuration(dl.RetryWait)
	out["timeout"] = formatSecondsDuration(dl.Timeout)
	out["connect-timeout"] = formatSecondsDuration(dl.ConnectTimeout)
	out["lowest-speed-limit"] = dl.LowestSpeedLimit.String()
	out["auto-file-renaming"] = strconv.FormatBool(dl.AutoFileRenaming)
	out["allow-overwrite"] = strconv.FormatBool(dl.AllowOverwrite)
	out["continue"] = strconv.FormatBool(dl.Continue)
	out["check-certificate"] = strconv.FormatBool(dl.CheckCertificate)
	out["bt-sequential"] = strconv.FormatBool(dl.SequentialDownload)
}

func encodeGlobalSystemSnapshot(out map[string]string, snap compat.GlobalConfigSnapshot) {
	setIfNonEmpty(out, "dir", snap.Dir)
	setIfNonEmpty(out, "temp-dir", snap.TempDir)
	if snap.DiskBufferBudget.Bytes() > 0 {
		out["disk-cache"] = strconv.FormatInt(snap.DiskBufferBudget.Bytes(), 10)
	}
	if snap.AllProxy != "" {
		out["all-proxy"] = redact.ProxyURL(snap.AllProxy)
	}
	if len(snap.NoProxy) > 0 {
		out["no-proxy"] = strings.Join(snap.NoProxy, ",")
	}
	setIfNonEmpty(out, "log-level", snap.LogLevel)
	setIfNonEmpty(out, "log", snap.LogFile)
	if len(snap.DNSServers) > 0 {
		out["async-dns-server"] = strings.Join(snap.DNSServers, ",")
	}
	out["disable-ipv6"] = strconv.FormatBool(snap.DisableIPv6)
	out["listen-port"] = strconv.Itoa(snap.BTListenPort)
	out["enable-dht"] = strconv.FormatBool(snap.BTEnableDHT)
	out["enable-peer-exchange"] = strconv.FormatBool(snap.BTEnablePEX)
	out["bt-enable-lpd"] = strconv.FormatBool(snap.BTEnableLPD)
	setIfNonEmpty(out, "peer-id-prefix", snap.BTPeerIDPrefix)
	setIfNonEmpty(out, "peer-agent", snap.BTUserAgent)
	setIfNonEmpty(out, "on-download-start", snap.OnDownloadStart)
	setIfNonEmpty(out, "on-download-pause", snap.OnDownloadPause)
	setIfNonEmpty(out, "on-download-stop", snap.OnDownloadStop)
	setIfNonEmpty(out, "on-download-complete", snap.OnDownloadComplete)
	setIfNonEmpty(out, "on-download-error", snap.OnDownloadError)
	setIfNonEmpty(out, "on-bt-download-complete", snap.OnBTDownloadComplete)
}

func setIfNonEmpty(out map[string]string, key, val string) {
	if val != "" {
		out[key] = val
	}
}

// BuildGlobalConfigPatchFromAria2 maps the 44 supported Aria2 kebab-case global options into a canonical dotted-key patch.
// Explicitly allowlisted harmless AriaNg UI options are scalar-validated and ignored without persistence; unknown or credential keys fail closed.
func BuildGlobalConfigPatchFromAria2(raw map[string]any) (compat.GlobalConfigPatch, error) {
	patch := compat.NewGlobalConfigPatch()
	appliers := [4]func(*compat.GlobalConfigPatch, string, any) (bool, error){
		applyGlobalDownloadTransferOption,
		applyGlobalDownloadBehaviorOption,
		applyGlobalStorageNetOption,
		applyGlobalBTHookOption,
	}
	for _, k := range slices.Sorted(maps.Keys(raw)) {
		v := raw[k]
		matched := false
		for _, apply := range appliers {
			ok, err := apply(&patch, k, v)
			if err != nil {
				return compat.GlobalConfigPatch{}, err
			}
			if ok {
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		if isHarmlessAriaNgUIKey(k) {
			if err := validateHarmlessScalar(k, v); err != nil {
				return compat.GlobalConfigPatch{}, err
			}
			continue
		}
		return compat.GlobalConfigPatch{}, fmt.Errorf("%w: unsupported global option %q", engine.ErrInvalidOption, redact.Text(k))
	}
	return patch, nil
}

func applyGlobalDownloadTransferOption(p *compat.GlobalConfigPatch, k string, v any) (bool, error) {
	switch k {
	case "max-overall-download-limit":
		return true, setGlobalByteRate(p, "download.max_overall_download_limit", k, v)
	case "max-overall-upload-limit":
		return true, setGlobalByteRate(p, "download.max_overall_upload_limit", k, v)
	case "max-download-limit":
		return true, setGlobalByteRate(p, "download.max_download_limit", k, v)
	case "max-upload-limit":
		return true, setGlobalByteRate(p, "download.max_upload_limit", k, v)
	case "lowest-speed-limit":
		return true, setGlobalByteRate(p, "download.lowest_speed_limit", k, v)
	case "max-concurrent-downloads":
		return true, setGlobalIntRange(p, "download.max_concurrent_downloads", k, v, 1, option.MaxConcurrentDownloadsCap)
	case "max-connection-per-server":
		return true, setGlobalIntRange(p, "download.max_connection_per_server", k, v, 1, option.MaxConnectionsPerServer)
	case "split":
		return true, setGlobalIntRange(p, "download.split", k, v, 1, option.MaxSplit)
	case "min-split-size":
		bs, err := optAsByteSize(k, v)
		if err != nil {
			return true, err
		}
		if bs.Bytes() < option.MinMinSplitSize || bs.Bytes() > option.MaxMinSplitSize {
			return true, fmt.Errorf("%w: %s out of range", engine.ErrInvalidOption, k)
		}
		return true, p.SetByteSize("download.min_split_size", bs)
	case "max-tries":
		return true, setGlobalIntRange(p, "download.max_tries", k, v, 0, option.MaxTriesCap)
	case "retry-wait":
		return true, setGlobalDurationRange(p, "download.retry_wait", k, v, 0, option.MaxRetryWait)
	case "timeout":
		return true, setGlobalDurationRange(p, "download.timeout", k, v, time.Second, option.MaxTimeout)
	case "connect-timeout":
		return true, setGlobalDurationRange(p, "download.connect_timeout", k, v, time.Second, option.MaxTimeout)
	default:
		return false, nil
	}
}

func applyGlobalDownloadBehaviorOption(p *compat.GlobalConfigPatch, k string, v any) (bool, error) {
	switch k {
	case "header":
		lines, err := optAsHeaders(v)
		if err != nil {
			return true, err
		}
		for _, line := range lines {
			if hasASCIIControlChar(line) || len(line) > maxGlobalOptionValueLen {
				return true, fmt.Errorf("%w: invalid header value", engine.ErrInvalidOption)
			}
		}
		return true, p.SetStringSlice("download.header", lines)
	case "user-agent":
		return true, setGlobalText(p, "download.user_agent", k, v)
	case "referer":
		return true, setGlobalText(p, "download.referer", k, v)
	case "seed-ratio":
		f, err := optAsFloat(k, v)
		if err != nil {
			return true, err
		}
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
			return true, fmt.Errorf("%w: %s must be finite and >= 0", engine.ErrInvalidOption, k)
		}
		return true, p.SetFloat("download.seed_ratio", f)
	case "seed-time":
		d, err := optAsMinutesDuration(k, v)
		if err != nil {
			return true, err
		}
		st, err := option.SeedTimeDuration(d)
		if err != nil {
			return true, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
		}
		return true, p.SetSeedTime("download.seed_time", st)
	case "auto-file-renaming":
		return true, setGlobalBool(p, "download.auto_file_renaming", k, v)
	case "allow-overwrite":
		return true, setGlobalBool(p, "download.allow_overwrite", k, v)
	case "continue":
		return true, setGlobalBool(p, "download.continue", k, v)
	case "check-certificate":
		return true, setGlobalBool(p, "download.check_certificate", k, v)
	case "bt-sequential":
		return true, setGlobalBool(p, "download.bt_sequential", k, v)
	default:
		return false, nil
	}
}

func applyGlobalStorageNetOption(p *compat.GlobalConfigPatch, k string, v any) (bool, error) {
	switch k {
	case "dir":
		return true, setGlobalString(p, "storage.dir", k, v, func(key string, val any) (string, error) { return parseGlobalDir(key, val, false) })
	case "temp-dir":
		return true, setGlobalString(p, "storage.temp_dir", k, v, func(key string, val any) (string, error) { return parseGlobalDir(key, val, true) })
	case "disk-cache":
		bs, err := parseRuntimeDiskCache(k, v)
		if err != nil {
			return true, err
		}
		return true, p.SetByteSize("storage.disk_buffer_budget", bs)
	case "all-proxy":
		return true, setGlobalString(p, "proxy.all_proxy", k, v, parseGlobalProxy)
	case "no-proxy":
		return true, setGlobalCSV(p, "proxy.no_proxy", k, v, true)
	case "log-level":
		return true, setGlobalString(p, "log.level", k, v, parseRuntimeLogLevel)
	case "log":
		return true, setGlobalString(p, "log.file", k, v, parseRuntimeLogPath)
	case "async-dns-server":
		return true, setGlobalCSV(p, "network.dns_servers", k, v, false)
	case "disable-ipv6":
		b, err := optAsBool(k, v)
		if err != nil {
			return true, err
		}
		pref := "auto"
		if b {
			pref = "ipv4_only"
		}
		return true, p.SetString("network.ip_preference", pref)
	default:
		return false, nil
	}
}

func applyGlobalBTHookOption(p *compat.GlobalConfigPatch, k string, v any) (bool, error) {
	switch k {
	case "listen-port":
		port, err := parseRuntimeListenPort(k, v)
		if err != nil {
			return true, err
		}
		return true, p.SetInt("bt.listen_port", port)
	case "enable-dht":
		return true, setGlobalBool(p, "bt.enable_dht", k, v)
	case "enable-peer-exchange":
		return true, setGlobalBool(p, "bt.enable_pex", k, v)
	case "bt-enable-lpd":
		return true, setGlobalBool(p, "bt.enable_lpd", k, v)
	case "peer-id-prefix":
		return true, setGlobalString(p, "bt.peer_id_prefix", k, v, func(key string, val any) (string, error) {
			return parseRuntimeBoundedString(key, val, maxPeerIDPrefixLen)
		})
	case "peer-agent":
		return true, setGlobalString(p, "bt.user_agent", k, v, func(key string, val any) (string, error) {
			return parseRuntimeBoundedString(key, val, maxPeerAgentLen)
		})
	case "on-download-start":
		return true, setGlobalString(p, "hooks.on_download_start", k, v, parseRuntimeHookScript)
	case "on-download-pause":
		return true, setGlobalString(p, "hooks.on_download_pause", k, v, parseRuntimeHookScript)
	case "on-download-stop":
		return true, setGlobalString(p, "hooks.on_download_stop", k, v, parseRuntimeHookScript)
	case "on-download-complete":
		return true, setGlobalString(p, "hooks.on_download_complete", k, v, parseRuntimeHookScript)
	case "on-download-error":
		return true, setGlobalString(p, "hooks.on_download_error", k, v, parseRuntimeHookScript)
	case "on-bt-download-complete":
		return true, setGlobalString(p, "hooks.on_bt_download_complete", k, v, parseRuntimeHookScript)
	default:
		return false, nil
	}
}

func setGlobalBool(p *compat.GlobalConfigPatch, cfgKey, key string, val any) error {
	b, err := optAsBool(key, val)
	if err != nil {
		return err
	}
	return p.SetBool(cfgKey, b)
}

func setGlobalString(p *compat.GlobalConfigPatch, cfgKey, key string, val any, parse func(string, any) (string, error)) error {
	s, err := parse(key, val)
	if err != nil {
		return err
	}
	return p.SetString(cfgKey, s)
}

func setGlobalCSV(p *compat.GlobalConfigPatch, cfgKey, key string, val any, dropEmpty bool) error {
	tokens, err := parseRuntimeCSV(key, val, dropEmpty)
	if err != nil {
		return err
	}
	return p.SetStringSlice(cfgKey, tokens)
}

func setGlobalByteRate(p *compat.GlobalConfigPatch, cfgKey, key string, val any) error {
	br, err := optAsByteRate(key, val)
	if err != nil {
		return err
	}
	return p.SetByteRate(cfgKey, br)
}

func setGlobalIntRange(p *compat.GlobalConfigPatch, cfgKey, key string, val any, lo, hi int) error {
	n, err := optAsInt(key, val)
	if err != nil {
		return err
	}
	if n < lo || n > hi {
		return fmt.Errorf("%w: %s must be in [%d, %d]", engine.ErrInvalidOption, key, lo, hi)
	}
	return p.SetInt(cfgKey, n)
}

func setGlobalDurationRange(p *compat.GlobalConfigPatch, cfgKey, key string, val any, lo, hi time.Duration) error {
	d, err := optAsSecondsDuration(key, val)
	if err != nil {
		return err
	}
	if d.Std() < lo || d.Std() > hi {
		return fmt.Errorf("%w: %s out of range", engine.ErrInvalidOption, key)
	}
	return p.SetDuration(cfgKey, d)
}

func setGlobalText(p *compat.GlobalConfigPatch, cfgKey, key string, val any) error {
	s, err := optAsString(key, val)
	if err != nil {
		return err
	}
	if hasASCIIControlChar(s) || len(s) > maxGlobalOptionValueLen {
		return fmt.Errorf("%w: invalid %s", engine.ErrInvalidOption, key)
	}
	return p.SetString(cfgKey, s)
}

func parseGlobalProxy(key string, val any) (string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return "", err
	}
	if hasASCIIControlChar(s) {
		return "", fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed != "" {
		po, err := option.ParseProxyOverride(trimmed)
		if err != nil || po.IsDirect() {
			return "", fmt.Errorf("%w: invalid %s", engine.ErrInvalidOption, key)
		}
	}
	return trimmed, nil
}

func parseGlobalDir(key string, val any, allowEmpty bool) (string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return "", err
	}
	if hasASCIIControlChar(s) {
		return "", fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" && !allowEmpty {
		return "", fmt.Errorf("%w: %s must not be empty", engine.ErrInvalidOption, key)
	}
	if len(trimmed) > maxGlobalOptionValueLen {
		return "", fmt.Errorf("%w: %s exceeds %d bytes", engine.ErrInvalidOption, key, maxGlobalOptionValueLen)
	}
	return trimmed, nil
}

func isHarmlessAriaNgUIKey(key string) bool {
	switch key {
	case "file-allocation", "enable-mmap", "no-file-allocation-limit", "force-save",
		"auto-save-interval", "save-session-interval", "allow-piece-length-change",
		"always-resume", "max-resume-failure-tries", "max-file-not-found",
		"realtime-chunk-checksum", "remove-control-file", "dry-run",
		"enable-http-keep-alive", "enable-http-pipelining", "reuse-uri",
		"remote-time", "conditional-get", "content-disposition-default-utf8",
		"parameterized-uri", "http-accept-gzip", "http-no-cache", "use-head",
		"follow-torrent", "follow-metalink", "metalink-enable-unique-protocol",
		"metalink-preferred-protocol", "metalink-language", "metalink-location",
		"metalink-os", "metalink-version", "pause-metadata", "bt-save-metadata",
		"bt-hash-check-seed", "bt-seed-unverified", "bt-detach-seed-only",
		"bt-remove-unselected-file", "bt-max-open-files", "bt-max-peers",
		"bt-request-peer-speed-limit", "bt-tracker-connect-timeout",
		"bt-tracker-interval", "bt-tracker-timeout", "bt-stop-timeout",
		"bt-require-crypto", "bt-min-crypto-level", "bt-force-encryption",
		"bt-enable-hook-after-hash-check", "bt-load-saved-metadata",
		"bt-metadata-only", "enable-dht6", "dht-listen-port", "summary-interval",
		"console-log-level", "enable-color", "human-readable",
		"show-console-readout", "truncate-console-readout", "stop-with-process":
		return true
	default:
		return false
	}
}

func validateHarmlessScalar(key string, val any) error {
	switch v := val.(type) {
	case string:
		if hasASCIIControlChar(v) || len(v) > maxGlobalOptionValueLen {
			return fmt.Errorf("%w: invalid value for %s", engine.ErrInvalidOption, key)
		}
		return nil
	case bool, int, int64:
		return nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("%w: %s must be a finite number", engine.ErrInvalidOption, key)
		}
		return nil
	default:
		return fmt.Errorf("%w: %s must be a scalar value", engine.ErrInvalidOption, key)
	}
}

func hasASCIIControlChar(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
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

func parseRuntimeCSV(key string, val any, dropEmpty bool) ([]string, error) {
	s, err := optAsString(key, val)
	if err != nil {
		return nil, err
	}
	if hasASCIIControlChar(s) {
		return nil, fmt.Errorf("%w: %s must not contain control characters", engine.ErrInvalidOption, key)
	}
	if s == "" {
		return []string{}, nil
	}
	var tokens []string
	for part := range strings.SplitSeq(s, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			if dropEmpty {
				continue
			}
			return nil, fmt.Errorf("%w: %s must not contain empty entries", engine.ErrInvalidOption, key)
		}
		tokens = append(tokens, tok)
	}
	if len(strings.Join(tokens, ",")) > maxGlobalOptionValueLen {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", engine.ErrInvalidOption, key, maxGlobalOptionValueLen)
	}
	return tokens, nil
}

func parseRuntimeDiskCache(key string, val any) (option.ByteSize, error) {
	var zero option.ByteSize
	bs, err := optAsByteSize(key, val)
	if err != nil {
		return zero, err
	}
	if bs.Bytes() <= 0 {
		return zero, fmt.Errorf("%w: %s must be greater than 0", engine.ErrInvalidOption, key)
	}
	return bs, nil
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
