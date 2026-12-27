package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

func LoadFromEnv(env ports.EnvPort) (*Config, error) {
	return resolveFromSparse(SparseLayer{}, env)
}

func LoadFromReader(r io.Reader, env ports.EnvPort) (*Config, error) {
	yamlLayer, err := LoadSparseFromReader(r)
	if err != nil {
		return nil, err
	}
	return resolveFromSparse(yamlLayer, env)
}

func LoadFromScopedFS(
	fs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	env ports.EnvPort,
) (*Config, error) {
	yamlLayer, err := LoadSparseFromScopedFS(fs, dir, dest)
	if err != nil {
		return nil, err
	}
	return resolveFromSparse(yamlLayer, env)
}

func resolveFromSparse(yamlLayer SparseLayer, env ports.EnvPort) (*Config, error) {
	envLayer, err := ParseEnvToSparse(env)
	if err != nil {
		return nil, err
	}
	resolved, err := ResolveLayers(LayerStack{
		YAML: yamlLayer,
		Env:  envLayer,
	})
	if err != nil {
		return nil, err
	}
	return resolved.Config, nil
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
	if err := validateCompatNonLoopbackAuth(&cfg.Server, &cfg.Compat); err != nil {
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
	if err := cfg.Download.Validate(); err != nil {
		return fmt.Errorf("%w: download: %w", ErrInvalidConfig, err)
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
