package config

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

func ParseEnvToSparse(env ports.EnvPort) (SparseLayer, error) {
	layer := NewSparseLayer()
	if env == nil {
		return layer, nil
	}
	if err := parseServerEnvSparse(&layer, env); err != nil {
		return SparseLayer{}, err
	}
	if err := parseStorageEnvSparse(&layer, env); err != nil {
		return SparseLayer{}, err
	}
	if err := parseLogEnvSparse(&layer, env); err != nil {
		return SparseLayer{}, err
	}
	if err := parseProxyEnvSparse(&layer, env); err != nil {
		return SparseLayer{}, err
	}
	if err := parseNetworkEnvSparse(&layer, env); err != nil {
		return SparseLayer{}, err
	}
	if err := parseWebUIAndAPIEnvSparse(&layer, env); err != nil {
		return SparseLayer{}, err
	}
	if err := parseCompatEnvSparse(&layer, env); err != nil {
		return SparseLayer{}, err
	}
	if err := parseAutomationEnvSparse(&layer, env); err != nil {
		return SparseLayer{}, err
	}
	if err := parseStreamingEnvSparse(&layer, env); err != nil {
		return SparseLayer{}, err
	}
	if err := parseDownloadEnvSparse(&layer, env); err != nil {
		return SparseLayer{}, err
	}
	return layer, nil
}

func parseServerEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	for _, b := range []struct{ envKey, cfgKey string }{
		{EnvListenAddr, "server.listen_addr"},
		{EnvTLSCert, "server.tls_cert"},
		{EnvTLSKey, "server.tls_key"},
	} {
		if v, ok, err := lookupClean(env, b.envKey); err != nil {
			return err
		} else if ok {
			if err := setSparseJSON(layer, b.cfgKey, v); err != nil {
				return err
			}
		}
	}
	if err := parseCleanIntEnv(layer, env, EnvListenPort, "server.listen_port"); err != nil {
		return err
	}
	if v, ok := env.LookupEnv(EnvSecret); ok && v != "" {
		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, EnvSecret)
		}
		if err := setSparseJSON(layer, "server.secret", v); err != nil {
			return err
		}
	}
	if v, ok := env.LookupEnv(EnvCORSAllowOrigin); ok {
		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("%w: server.cors_allow_origin must not contain control characters", ErrInvalidConfig)
		}
		if err := setSparseJSON(layer, "server.cors_allow_origin", v); err != nil {
			return err
		}
	}
	return nil
}

func parseStorageEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	for _, b := range []struct{ envKey, cfgKey string }{
		{EnvDir, "storage.dir"},
		{EnvTempDir, "storage.temp_dir"},
		{EnvStateDir, "storage.state_dir"},
		{EnvDBName, "storage.db_name"},
		{EnvPartSuffix, "storage.part_suffix"},
	} {
		if v, ok := lookupNonEmpty(env, b.envKey); ok {
			if err := setSparseJSON(layer, b.cfgKey, v); err != nil {
				return err
			}
		}
	}
	if err := parseByteSizeEnv(layer, env, EnvDiskBufferBudget, "storage.disk_buffer_budget"); err != nil {
		return err
	}
	if err := parseByteSizeEnv(layer, env, EnvDiskBlockSize, "storage.disk_block_size"); err != nil {
		return err
	}
	if v, ok := lookupNonEmpty(env, EnvDuplicatePolicy); ok {
		if err := setSparseJSON(layer, "storage.duplicate_policy", strings.ToLower(v)); err != nil {
			return err
		}
	}
	if err := parseNonEmptyBoolEnv(layer, env, EnvAutoResume, "storage.auto_resume"); err != nil {
		return err
	}
	if err := parseCleanIntEnv(layer, env, EnvHistoryMaxItems, "storage.history_max_items"); err != nil {
		return err
	}
	if err := parseCleanIntEnv(layer, env, EnvHistoryMaxAgeDays, "storage.history_max_age_days"); err != nil {
		return err
	}
	if v, ok := lookupNonEmpty(env, EnvHistoryCleanupScope); ok {
		if err := setSparseJSON(layer, "storage.history_cleanup_scope", strings.ToLower(v)); err != nil {
			return err
		}
	}
	if err := parseDurationEnv(layer, env, EnvHistoryCleanupInterval, "storage.history_cleanup_interval"); err != nil {
		return err
	}
	if err := parseByteSizeEnv(layer, env, EnvDiskSpaceMinFree, "storage.disk_space_min_free"); err != nil {
		return err
	}
	return parseDurationEnv(layer, env, EnvDiskSpaceCheckInterval, "storage.disk_space_check_interval")
}

func parseLogEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if v, ok := lookupNonEmpty(env, EnvLogLevel); ok {
		if err := setSparseJSON(layer, "log.level", strings.ToLower(v)); err != nil {
			return err
		}
	}
	if v, ok := lookupNonEmpty(env, EnvLogFormat); ok {
		if err := setSparseJSON(layer, "log.format", strings.ToLower(v)); err != nil {
			return err
		}
	}
	if v, ok := env.LookupEnv(EnvLogFile); ok {
		if err := setSparseJSON(layer, "log.file", strings.TrimSpace(v)); err != nil {
			return err
		}
	}
	if err := parseByteSizeEnv(layer, env, EnvLogMaxSize, "log.max_size"); err != nil {
		return err
	}
	if v, ok := lookupNonEmpty(env, EnvLogMaxBackups); ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return envParseErr(EnvLogMaxBackups, v, err)
		}
		return setSparseJSON(layer, "log.max_backups", n)
	}
	return nil
}

func parseProxyEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if v, ok := env.LookupEnv(EnvAllProxy); ok {
		if _, err := sys.ParseProxyTarget(v); err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvAllProxy, err)
		}
		if err := setSparseJSON(layer, "proxy.all_proxy", strings.TrimSpace(v)); err != nil {
			return err
		}
	}
	if v, ok := env.LookupEnv(EnvNoProxy); ok {
		list := splitCommaList(v)
		if list == nil {
			list = []string{}
		}
		if err := setSparseJSON(layer, "proxy.no_proxy", list); err != nil {
			return err
		}
	}
	return nil
}

func parseNetworkEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if v, ok := env.LookupEnv(EnvDNSServers); ok {
		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, EnvDNSServers)
		}
		list := splitCommaList(v)
		if list == nil {
			list = []string{}
		}
		if err := setSparseJSON(layer, "network.dns_servers", list); err != nil {
			return err
		}
	}
	if v, ok := env.LookupEnv(EnvDoHURL); ok {
		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, EnvDoHURL)
		}
		if err := setSparseJSON(layer, "network.doh_url", strings.TrimSpace(v)); err != nil {
			return err
		}
	}
	if v, ok, err := lookupClean(env, EnvIPPreference); err != nil {
		return err
	} else if ok {
		if _, parseErr := sys.ParseIPPreference(v); parseErr != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvIPPreference, parseErr)
		}
		if err := setSparseJSON(layer, "network.ip_preference", v); err != nil {
			return err
		}
	}
	if err := parseCleanBoolEnv(layer, env, EnvEnableHTTP3, "network.enable_http3"); err != nil {
		return err
	}
	return parseNetworkAuthEnvSparse(layer, env)
}

func parseNetworkAuthEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if v, ok := env.LookupEnv(EnvNetworkCookiesFile); ok {
		clean, cleanErr := normalizeOptionalFilePath(EnvNetworkCookiesFile, v)
		if cleanErr != nil {
			return cleanErr
		}
		if err := setSparseJSON(layer, "network.cookies_file", clean); err != nil {
			return err
		}
	}
	if err := parseCleanBoolEnv(layer, env, EnvNetworkNetrcEnabled, "network.netrc_enabled"); err != nil {
		return err
	}
	if v, ok := env.LookupEnv(EnvNetworkNetrcPath); ok {
		clean, cleanErr := normalizeOptionalFilePath(EnvNetworkNetrcPath, v)
		if cleanErr != nil {
			return cleanErr
		}
		if err := setSparseJSON(layer, "network.netrc_path", clean); err != nil {
			return err
		}
	}
	return nil
}

func parseWebUIAndAPIEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if v, ok := env.LookupEnv(EnvWebUIDir); ok {
		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, EnvWebUIDir)
		}
		trimmed := strings.TrimSpace(v)
		if v != "" && trimmed == "" {
			return fmt.Errorf("%w: %s must not be whitespace-only", ErrInvalidConfig, EnvWebUIDir)
		}
		if err := setSparseJSON(layer, "webui.dir", trimmed); err != nil {
			return err
		}
	}
	for _, b := range []struct{ envKey, cfgKey string }{
		{EnvWebUI, "webui.enabled"},
		{EnvAPIEnabled, "api.enabled"},
		{EnvEnableMetrics, "api.enable_metrics"},
		{EnvEnablePprof, "api.enable_pprof"},
	} {
		if err := parseCleanBoolEnv(layer, env, b.envKey, b.cfgKey); err != nil {
			return err
		}
	}
	return nil
}

func parseCompatEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if err := parseCompatAria2EnvSparse(layer, env); err != nil {
		return err
	}
	for _, s := range compatEnvSpecs() {
		if err := parseCompatProtocolEnvSparse(layer, env, s); err != nil {
			return err
		}
	}
	return nil
}

func parseCompatAria2EnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if b, ok, err := lookupCompatBoolEnv(env, EnvCompatAria2Enabled); err != nil {
		return err
	} else if ok {
		if err := setSparseJSON(layer, "compat.aria2.enabled", b); err != nil {
			return err
		}
	}
	if v, ok, err := lookupCompatNoCtrlEnv(env, EnvCompatAria2PathPrefix, false); err != nil {
		return err
	} else if ok {
		if err := setSparseJSON(layer, "compat.aria2.path_prefix", v); err != nil {
			return err
		}
	}
	if v, ok, err := lookupCompatNoCtrlEnv(env, EnvCompatAria2Secret, true); err != nil {
		return err
	} else if ok {
		if err := setSparseJSON(layer, "compat.aria2.secret", v); err != nil {
			return err
		}
	}
	if b, ok, err := lookupCompatBoolEnv(env, EnvCompatAria2AllowShutdown); err != nil {
		return err
	} else if ok {
		return setSparseJSON(layer, "compat.aria2.allow_shutdown", b)
	}
	return nil
}

func parseCompatProtocolEnvSparse(layer *SparseLayer, env ports.EnvPort, s compatEnvSpec) error {
	if b, ok, err := lookupCompatBoolEnv(env, s.enabled); err != nil {
		return err
	} else if ok {
		if err := setSparseJSON(layer, s.cfgPrefix+".enabled", b); err != nil {
			return err
		}
	}
	if v, ok, err := lookupCompatNoCtrlEnv(env, s.pathPrefix, false); err != nil {
		return err
	} else if ok {
		if err := setSparseJSON(layer, s.cfgPrefix+".path_prefix", v); err != nil {
			return err
		}
	}
	if v, ok, err := lookupCompatUsernameEnv(env, s.username); err != nil {
		return err
	} else if ok {
		if err := setSparseJSON(layer, s.cfgPrefix+".username", v); err != nil {
			return err
		}
	}
	if v, ok, err := lookupCompatNoCtrlEnv(env, s.password, true); err != nil {
		return err
	} else if ok {
		return setSparseJSON(layer, s.cfgPrefix+".password", v)
	}
	return nil
}

func parseCleanIntEnv(layer *SparseLayer, env ports.EnvPort, envKey, cfgKey string) error {
	v, ok, err := lookupClean(env, envKey)
	if err != nil || !ok {
		return err
	}
	n, convErr := strconv.Atoi(v)
	if convErr != nil {
		return envParseErr(envKey, v, convErr)
	}
	return setSparseJSON(layer, cfgKey, n)
}

func parseCleanBoolEnv(layer *SparseLayer, env ports.EnvPort, envKey, cfgKey string) error {
	v, ok, err := lookupClean(env, envKey)
	if err != nil || !ok {
		return err
	}
	b, parseErr := strconv.ParseBool(v)
	if parseErr != nil {
		return envParseErr(envKey, v, parseErr)
	}
	return setSparseJSON(layer, cfgKey, b)
}

func parseNonEmptyBoolEnv(layer *SparseLayer, env ports.EnvPort, envKey, cfgKey string) error {
	v, ok := lookupNonEmpty(env, envKey)
	if !ok {
		return nil
	}
	b, parseErr := strconv.ParseBool(v)
	if parseErr != nil {
		return envParseErr(envKey, v, parseErr)
	}
	return setSparseJSON(layer, cfgKey, b)
}

func parseByteSizeEnv(layer *SparseLayer, env ports.EnvPort, envKey, cfgKey string) error {
	v, ok := lookupNonEmpty(env, envKey)
	if !ok {
		return nil
	}
	if _, err := option.ParseByteSize(v); err != nil {
		return envParseErr(envKey, v, err)
	}
	return setSparseJSON(layer, cfgKey, v)
}

func parseDurationEnv(layer *SparseLayer, env ports.EnvPort, envKey, cfgKey string) error {
	v, ok := lookupNonEmpty(env, envKey)
	if !ok {
		return nil
	}
	d, err := algebraic.ParseDuration(v)
	if err != nil {
		return envParseErr(envKey, v, err)
	}
	return setSparseJSON(layer, cfgKey, d.String())
}
