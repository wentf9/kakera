package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

func LoadFromEnv(env ports.EnvPort) (*Config, error) {
	return BuildConfig(YAMLConfig{}, env)
}

func LoadFromReader(r io.Reader, env ports.EnvPort) (*Config, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil YAML reader", ErrInvalidConfig)
	}
	rawBytes, err := readBoundedYAML(r)
	if err != nil {
		return nil, err
	}

	rawCfg, err := decodeStrictYAML(rawBytes)
	if err != nil {
		return nil, err
	}
	return BuildConfig(rawCfg, env)
}

func LoadFromScopedFS(
	fs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	env ports.EnvPort,
) (*Config, error) {
	if fs == nil {
		return nil, fmt.Errorf("%w: nil ScopedRootFS", ErrInvalidConfig)
	}
	if !dir.IsValid() || !dest.IsValid() {
		return nil, fmt.Errorf("%w: invalid config directory or file path", ErrInvalidConfig)
	}
	var rawBytes []byte
	err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		rc, openErr := root.OpenRead(dest)
		if openErr != nil {
			return openErr
		}
		data, readErr := readBoundedYAML(rc)
		closeErr := rc.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		rawBytes = data
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("config: read %q: %w", dest.SlashPath(), err)
	}

	rawCfg, err := decodeStrictYAML(rawBytes)
	if err != nil {
		return nil, err
	}
	return BuildConfig(rawCfg, env)
}

func BuildConfig(raw YAMLConfig, env ports.EnvPort) (*Config, error) {
	cfg := DefaultConfig()
	if err := applyYAMLConfig(cfg, &raw); err != nil {
		return nil, err
	}
	if env != nil {
		if err := ApplyEnv(cfg, env); err != nil {
			return nil, err
		}
	}
	if err := validateRuntimeConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func readBoundedYAML(r io.Reader) ([]byte, error) {
	limited := io.LimitReader(r, MaxConfigFileBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("%w: read YAML: %s", ErrInvalidConfig, redact.Text(err.Error()))
	}
	if len(data) > MaxConfigFileBytes {
		return nil, fmt.Errorf("%w: exceeds %d bytes", ErrConfigTooLarge, MaxConfigFileBytes)
	}
	return data, nil
}

func decodeStrictYAML(rawBytes []byte) (YAMLConfig, error) {
	if len(bytes.TrimSpace(rawBytes)) == 0 {
		return YAMLConfig{}, nil
	}
	var rawCfg YAMLConfig
	dec := yaml.NewDecoder(bytes.NewReader(rawBytes))
	dec.KnownFields(true)
	if err := dec.Decode(&rawCfg); err != nil {
		if errors.Is(err, io.EOF) {
			return YAMLConfig{}, nil
		}
		return YAMLConfig{}, fmt.Errorf("%w: decode YAML: %s", ErrInvalidConfig, redact.Text(err.Error()))
	}
	var trailing yaml.Node
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return YAMLConfig{}, fmt.Errorf("%w: multiple YAML documents are not supported", ErrInvalidConfig)
		}
		return YAMLConfig{}, fmt.Errorf("%w: trailing YAML content: %s", ErrInvalidConfig, redact.Text(err.Error()))
	}
	return rawCfg, nil
}

func applyYAMLConfig(cfg *Config, raw *YAMLConfig) error {
	if err := applyYAMLServer(&cfg.Server, &raw.Server); err != nil {
		return err
	}
	if err := applyYAMLStorage(&cfg.Storage, &raw.Storage); err != nil {
		return err
	}
	if err := applyYAMLLog(&cfg.Log, &raw.Log); err != nil {
		return err
	}
	hasYAMLProxy := strings.TrimSpace(raw.Proxy.AllProxy) != "" || len(raw.Proxy.Rules) > 0
	if err := applyYAMLProxy(&cfg.Proxy, &raw.Proxy); err != nil {
		return err
	}
	if err := applyYAMLSchedule(&cfg.Schedule, &raw.Schedule); err != nil {
		return err
	}
	if err := applyYAMLNetwork(&cfg.Network, &raw.Network); err != nil {
		return err
	}
	if err := applyYAMLBitTorrent(&cfg.BT, &raw.BT); err != nil {
		return err
	}
	if err := applyYAMLHooks(&cfg.Hooks, &raw.Hooks); err != nil {
		return err
	}
	if err := applyYAMLWebUI(&cfg.WebUI, &raw.WebUI); err != nil {
		return err
	}
	applyYAMLAPI(&cfg.API, &raw.API)
	if err := applyYAMLCompat(&cfg.Compat, &raw.Compat); err != nil {
		return err
	}
	if err := applyYAMLAutomation(&cfg.Automation, &raw.Automation); err != nil {
		return err
	}
	if err := applyYAMLStreaming(&cfg.Streaming, &raw.Streaming); err != nil {
		return err
	}
	if err := applyYAMLExtProto(&cfg.ExtProto, &raw.ExtProto); err != nil {
		return err
	}
	layer, err := YAMLToOptionLayer(raw.Download)
	if err != nil {
		return err
	}
	if err := layer.ValidateGlobalScope(); err != nil {
		return fmt.Errorf("%w: download global scope: %w", ErrInvalidConfig, err)
	}
	if err := reconcileYAMLDownloadProxy(cfg, &layer, hasYAMLProxy); err != nil {
		return err
	}
	cfg.YAMLLayer = layer
	if cfg.Storage.Dir == "" {
		if d, ok := layer.Dir.Get(); ok {
			cfg.Storage.Dir = d
		}
	}
	if cfg.Storage.TempDir == "" {
		if td, ok := layer.TempDir.Get(); ok {
			cfg.Storage.TempDir = td
		}
	}
	return nil
}

func applyYAMLServer(dst *ServerConfig, src *YAMLServerConfig) error {
	if src.ListenAddr != "" {
		if strings.ContainsAny(src.ListenAddr, "\x00\r\n") {
			return fmt.Errorf("%w: server.listen_addr must not contain control characters", ErrInvalidConfig)
		}
		dst.ListenAddr = strings.TrimSpace(src.ListenAddr)
	}
	if src.ListenPort != nil {
		dst.ListenPort = *src.ListenPort
	}
	if src.RPCSecret != "" {
		if strings.ContainsAny(src.RPCSecret, "\x00\r\n") {
			return fmt.Errorf("%w: server.rpc_secret must not contain control characters", ErrInvalidConfig)
		}
		dst.RPCSecret = secret.New(src.RPCSecret)
	}
	if err := applyCORSConfig(dst, src.CORSAllowOrigin, src.AllowOriginAll); err != nil {
		return err
	}
	if src.TLSCert != "" {
		dst.TLSCert = src.TLSCert
	}
	if src.TLSKey != "" {
		dst.TLSKey = src.TLSKey
	}
	return nil
}

func applyCORSConfig(dst *ServerConfig, origin *string, allowAll *bool) error {
	if origin != nil && strings.ContainsAny(*origin, "\x00\r\n") {
		return fmt.Errorf("%w: server.cors_allow_origin must not contain control characters", ErrInvalidConfig)
	}
	switch {
	case origin != nil && allowAll != nil:
		val := strings.TrimSpace(*origin)
		if *allowAll && val != "*" {
			return fmt.Errorf("%w: server.allow_origin_all=true conflicts with server.cors_allow_origin=%q", ErrInvalidConfig, val)
		}
		if !*allowAll && val == "*" {
			return fmt.Errorf("%w: server.allow_origin_all=false conflicts with server.cors_allow_origin=\"*\"", ErrInvalidConfig)
		}
		dst.CORSAllowOrigin = val
		dst.AllowOriginAll = *allowAll
	case origin != nil:
		val := strings.TrimSpace(*origin)
		dst.CORSAllowOrigin = val
		dst.AllowOriginAll = val == "*"
	case allowAll != nil:
		dst.AllowOriginAll = *allowAll
		if *allowAll {
			dst.CORSAllowOrigin = "*"
		} else {
			dst.CORSAllowOrigin = ""
		}
	}
	return nil
}

func applyYAMLStorage(dst *StorageConfig, src *YAMLStorageConfig) error {
	if src.Dir != "" {
		dst.Dir = src.Dir
	}
	if src.TempDir != "" {
		dst.TempDir = src.TempDir
	}
	if src.StateDir != "" {
		dst.StateDir = src.StateDir
	}
	if src.DBName != "" {
		dst.DBName = src.DBName
	}
	if src.PartSuffix != "" {
		dst.PartSuffix = src.PartSuffix
	}
	if src.DiskBufferBudget != "" {
		sz, err := option.ParseByteSize(strings.TrimSpace(src.DiskBufferBudget))
		if err != nil {
			return fmt.Errorf("%w: storage.disk_buffer_budget: %w", ErrInvalidConfig, err)
		}
		dst.DiskBufferBudget = sz
	}
	if src.DiskBlockSize != "" {
		sz, err := option.ParseByteSize(strings.TrimSpace(src.DiskBlockSize))
		if err != nil {
			return fmt.Errorf("%w: storage.disk_block_size: %w", ErrInvalidConfig, err)
		}
		dst.DiskBlockSize = sz
	}
	if src.DuplicatePolicy != "" {
		dst.DuplicatePolicy = strings.ToLower(strings.TrimSpace(src.DuplicatePolicy))
	}
	if src.AutoResume != nil {
		dst.AutoResume = *src.AutoResume
	}
	if src.HistoryMaxItems != nil {
		dst.HistoryMaxItems = *src.HistoryMaxItems
	}
	if src.HistoryMaxAgeDays != nil {
		dst.HistoryMaxAgeDays = *src.HistoryMaxAgeDays
	}
	if src.HistoryCleanupScope != "" {
		dst.HistoryCleanupScope = strings.ToLower(strings.TrimSpace(src.HistoryCleanupScope))
	}
	if src.HistoryCleanupInterval != nil {
		dst.HistoryCleanupInterval = *src.HistoryCleanupInterval
	}
	if src.DiskSpaceMinFree != "" {
		sz, err := option.ParseByteSize(strings.TrimSpace(src.DiskSpaceMinFree))
		if err != nil {
			return fmt.Errorf("%w: storage.disk_space_min_free: %w", ErrInvalidConfig, err)
		}
		dst.DiskSpaceMinFree = sz
	}
	if src.DiskSpaceCheckInterval != nil {
		dst.DiskSpaceCheckInterval = *src.DiskSpaceCheckInterval
	}
	return nil
}

func applyYAMLLog(dst *LogConfig, src *YAMLLogConfig) error {
	if src.Level != "" {
		dst.Level = strings.ToLower(strings.TrimSpace(src.Level))
	}
	if src.Format != "" {
		dst.Format = strings.ToLower(strings.TrimSpace(src.Format))
	}
	if src.File != "" {
		dst.File = src.File
	}
	if src.MaxSize != "" {
		sz, err := option.ParseByteSize(strings.TrimSpace(src.MaxSize))
		if err != nil {
			return fmt.Errorf("%w: log.max_size: %w", ErrInvalidConfig, err)
		}
		dst.MaxSize = sz
	}
	if src.MaxBackups != nil {
		dst.MaxBackups = *src.MaxBackups
	}
	return nil
}

func applyYAMLProxy(dst *ProxyConfig, src *YAMLProxyConfig) error {
	if src.AllProxy != "" {
		target, err := sys.ParseProxyTarget(src.AllProxy)
		if err != nil {
			return fmt.Errorf("%w: proxy.all_proxy: %w", ErrInvalidConfig, err)
		}
		dst.Target = target
	}
	if len(src.NoProxy) > 0 {
		dst.NoProxy = slices.Clone(src.NoProxy)
	}
	if err := applyYAMLProxyRules(dst, src); err != nil {
		return err
	}
	return nil
}

func reconcileYAMLDownloadProxy(cfg *Config, layer *option.OptionLayer, hasYAMLProxy bool) error {
	proxyStr, ok := layer.AllProxy.Get()
	if !ok {
		return nil
	}
	if proxyStr != "" {
		target, err := parseCredentialFreeDownloadProxy(proxyStr)
		if err != nil {
			return err
		}
		if hasYAMLProxy {
			layer.AllProxy = algebraic.None[string]()
			return nil
		}
		if len(cfg.Proxy.NoProxy) > 0 {
			cfg.Proxy.Target = target
			layer.AllProxy = algebraic.None[string]()
		}
		return nil
	}
	if hasYAMLProxy {
		layer.AllProxy = algebraic.None[string]()
	}
	return nil
}

func parseCredentialFreeDownloadProxy(rawProxy string) (ports.ProxyTarget, error) {
	target, err := sys.ParseProxyTarget(rawProxy)
	if err != nil {
		return ports.ProxyTarget{}, fmt.Errorf("%w: download.all_proxy: %w", ErrInvalidConfig, err)
	}
	if target.Username != "" || target.Password.IsValid() {
		return ports.ProxyTarget{}, fmt.Errorf("%w: download.all_proxy must not contain credentials in global config; use proxy.all_proxy instead", ErrInvalidConfig)
	}
	return target, nil
}

func validateRuntimeConfig(cfg *Config) error {
	if err := validateServerConfig(&cfg.Server); err != nil {
		return err
	}
	if err := validateStorageConfig(&cfg.Storage); err != nil {
		return err
	}
	if err := validateLogConfig(&cfg.Log); err != nil {
		return err
	}
	if err := validateProxyConfig(&cfg.Proxy); err != nil {
		return err
	}
	if err := validateScheduleConfig(&cfg.Schedule); err != nil {
		return err
	}
	if err := validateNetworkConfig(&cfg.Network); err != nil {
		return err
	}
	if err := validateBitTorrentConfig(&cfg.BT); err != nil {
		return err
	}
	if err := validateHooksConfig(&cfg.Hooks); err != nil {
		return err
	}
	if err := validateWebUIConfig(&cfg.WebUI); err != nil {
		return err
	}
	if err := validateCompatConfig(&cfg.Compat); err != nil {
		return err
	}
	if err := validateAutomationConfig(&cfg.Automation); err != nil {
		return err
	}
	if err := validateStreamingConfig(&cfg.Streaming); err != nil {
		return err
	}
	if err := validateExtProtoConfig(&cfg.ExtProto); err != nil {
		return err
	}
	if err := cfg.YAMLLayer.ValidateGlobalScope(); err != nil {
		return fmt.Errorf("%w: yaml download layer: %w", ErrInvalidConfig, err)
	}
	if proxyStr, ok := cfg.YAMLLayer.AllProxy.Get(); ok && proxyStr != "" {
		if _, err := parseCredentialFreeDownloadProxy(proxyStr); err != nil {
			return err
		}
	}
	if err := cfg.EnvCLILayer.ValidateGlobalScope(); err != nil {
		return fmt.Errorf("%w: env download layer: %w", ErrInvalidConfig, err)
	}
	if proxyStr, ok := cfg.EnvCLILayer.AllProxy.Get(); ok && proxyStr != "" {
		if _, err := parseCredentialFreeDownloadProxy(proxyStr); err != nil {
			return err
		}
	}
	return nil
}

func validateServerConfig(s *ServerConfig) error {
	if strings.TrimSpace(s.ListenAddr) == "" || strings.ContainsAny(s.ListenAddr, "\x00\r\n") {
		return fmt.Errorf("%w: server.listen_addr must be a non-empty address without control characters", ErrInvalidConfig)
	}
	if s.ListenPort < 0 || s.ListenPort > 65535 {
		return fmt.Errorf("%w: server.listen_port %d out of range [0, 65535]", ErrInvalidConfig, s.ListenPort)
	}
	if strings.ContainsAny(s.CORSAllowOrigin, "\x00\r\n") {
		return fmt.Errorf("%w: server.cors_allow_origin must not contain control characters", ErrInvalidConfig)
	}
	hasCert := s.TLSCert != ""
	hasKey := s.TLSKey != ""
	if hasCert != hasKey {
		return fmt.Errorf("%w: server.tls_cert and server.tls_key must both be set or both empty", ErrInvalidConfig)
	}
	if strings.ContainsAny(s.TLSCert, "\x00\r\n") || strings.ContainsAny(s.TLSKey, "\x00\r\n") {
		return fmt.Errorf("%w: TLS paths must not contain control characters", ErrInvalidConfig)
	}
	return nil
}

func validateStorageConfig(st *StorageConfig) error {
	if st.DBName == "" || st.DBName == "." || st.DBName == ".." || strings.ContainsAny(st.DBName, "/\\\x00\r\n") {
		return fmt.Errorf("%w: storage.db_name %q must be a single filename", ErrInvalidConfig, redact.Text(st.DBName))
	}
	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		if err := pathalg.ValidatePartSuffixFor(st.PartSuffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
			return fmt.Errorf("%w: storage.part_suffix %q is invalid: %w", ErrInvalidConfig, redact.Text(st.PartSuffix), err)
		}
	}
	if st.DiskBufferBudget.Bytes() <= 0 {
		return fmt.Errorf("%w: storage.disk_buffer_budget must be positive", ErrInvalidConfig)
	}
	if st.DiskBlockSize.Bytes() <= 0 {
		return fmt.Errorf("%w: storage.disk_block_size must be positive", ErrInvalidConfig)
	}
	if st.DiskBlockSize.Bytes() > st.DiskBufferBudget.Bytes() {
		return fmt.Errorf("%w: storage.disk_block_size (%d) exceeds storage.disk_buffer_budget (%d)",
			ErrInvalidConfig, st.DiskBlockSize.Bytes(), st.DiskBufferBudget.Bytes())
	}
	switch st.DuplicatePolicy {
	case "reject", "skip", "allow":
	default:
		return fmt.Errorf("%w: storage.duplicate_policy %q must be reject, skip, or allow", ErrInvalidConfig, redact.Text(st.DuplicatePolicy))
	}
	if st.HistoryMaxItems < 0 {
		return fmt.Errorf("%w: storage.history_max_items must be >= 0", ErrInvalidConfig)
	}
	if st.HistoryMaxAgeDays < 0 {
		return fmt.Errorf("%w: storage.history_max_age_days must be >= 0", ErrInvalidConfig)
	}
	if !sys.HistoryCleanupScope(st.HistoryCleanupScope).IsValid() {
		return fmt.Errorf("%w: storage.history_cleanup_scope %q must be completed or all_stopped",
			ErrInvalidConfig, redact.Text(st.HistoryCleanupScope))
	}
	if st.HistoryCleanupInterval.Std() < time.Second {
		return fmt.Errorf("%w: storage.history_cleanup_interval must be >= 1s", ErrInvalidConfig)
	}
	if st.DiskSpaceMinFree.Bytes() < 0 {
		return fmt.Errorf("%w: storage.disk_space_min_free must be >= 0", ErrInvalidConfig)
	}
	if st.DiskSpaceCheckInterval.Std() < time.Second {
		return fmt.Errorf("%w: storage.disk_space_check_interval must be >= 1s", ErrInvalidConfig)
	}
	for _, p := range []struct{ name, val string }{
		{"storage.dir", st.Dir},
		{"storage.temp_dir", st.TempDir},
		{"storage.state_dir", st.StateDir},
	} {
		if strings.ContainsAny(p.val, "\x00\r\n") {
			return fmt.Errorf("%w: %s contains control characters", ErrInvalidConfig, p.name)
		}
	}
	return nil
}

func validateLogConfig(l *LogConfig) error {
	switch l.Level {
	case "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("%w: log.level %q must be debug, info, warn, or error", ErrInvalidConfig, redact.Text(l.Level))
	}
	switch l.Format {
	case "text", "json":
	default:
		return fmt.Errorf("%w: log.format %q must be text or json", ErrInvalidConfig, redact.Text(l.Format))
	}
	if strings.ContainsAny(l.File, "\x00\r\n") {
		return fmt.Errorf("%w: log.file contains control characters", ErrInvalidConfig)
	}
	if l.MaxSize.Bytes() <= 0 {
		return fmt.Errorf("%w: log.max_size must be positive", ErrInvalidConfig)
	}
	if l.MaxBackups < 0 {
		return fmt.Errorf("%w: log.max_backups must be non-negative", ErrInvalidConfig)
	}
	return nil
}

func validateProxyConfig(p *ProxyConfig) error {
	if !p.Target.IsValid() {
		return fmt.Errorf("%w: proxy target is invalid", ErrInvalidConfig)
	}
	if len(p.NoProxy) > 0 {
		if err := sys.ValidateNoProxy(p.NoProxy); err != nil {
			return fmt.Errorf("%w: proxy.no_proxy: %w", ErrInvalidConfig, err)
		}
	}
	return validateProxyRulesConfig(p.Rules)
}
