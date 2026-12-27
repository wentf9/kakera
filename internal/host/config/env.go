package config

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

const (
	EnvListenAddr              = "KAKERA_LISTEN_ADDR"
	EnvListenPort              = "KAKERA_LISTEN_PORT"
	EnvRPCSecret               = "KAKERA_RPC_SECRET"
	EnvCORSAllowOrigin         = "KAKERA_CORS_ALLOW_ORIGIN"
	EnvAllowOriginAll          = "KAKERA_ALLOW_ORIGIN_ALL"
	EnvTLSCert                 = "KAKERA_TLS_CERT"
	EnvTLSKey                  = "KAKERA_TLS_KEY"
	EnvDir                     = "KAKERA_DIR"
	EnvTempDir                 = "KAKERA_TEMP_DIR"
	EnvStateDir                = "KAKERA_STATE_DIR"
	EnvDBName                  = "KAKERA_DB_NAME"
	EnvPartSuffix              = "KAKERA_PART_SUFFIX"
	EnvDiskBufferBudget        = "KAKERA_DISK_BUFFER_BUDGET"
	EnvDiskBlockSize           = "KAKERA_DISK_BLOCK_SIZE"
	EnvDuplicatePolicy         = "KAKERA_DUPLICATE_POLICY"
	EnvAutoResume              = "KAKERA_AUTO_RESUME"
	EnvHistoryMaxItems         = "KAKERA_STORAGE_HISTORY_MAX_ITEMS"
	EnvHistoryMaxAgeDays       = "KAKERA_STORAGE_HISTORY_MAX_AGE_DAYS"
	EnvHistoryCleanupScope     = "KAKERA_STORAGE_HISTORY_CLEANUP_SCOPE"
	EnvHistoryCleanupInterval  = "KAKERA_STORAGE_HISTORY_CLEANUP_INTERVAL"
	EnvDiskSpaceMinFree        = "KAKERA_STORAGE_DISK_SPACE_MIN_FREE"
	EnvDiskSpaceCheckInterval  = "KAKERA_STORAGE_DISK_SPACE_CHECK_INTERVAL"
	EnvLogLevel                = "KAKERA_LOG_LEVEL"
	EnvLogFormat               = "KAKERA_LOG_FORMAT"
	EnvLogFile                 = "KAKERA_LOG_FILE"
	EnvLogMaxSize              = "KAKERA_LOG_MAX_SIZE"
	EnvLogMaxBackups           = "KAKERA_LOG_MAX_BACKUPS"
	EnvAllProxy                = "KAKERA_ALL_PROXY"
	EnvNoProxy                 = "KAKERA_NO_PROXY"
	EnvDNSServers              = "KAKERA_DNS_SERVERS"
	EnvDoHURL                  = "KAKERA_DOH_URL"
	EnvIPPreference            = "KAKERA_IP_PREFERENCE"
	EnvEnableHTTP3             = "KAKERA_ENABLE_HTTP3"
	EnvWebUI                   = "KAKERA_WEB_UI"
	EnvWebUIDir                = "KAKERA_WEB_UI_DIR"
	EnvAPIEnabled              = "KAKERA_API_ENABLED"
	EnvEnableMetrics           = "KAKERA_ENABLE_METRICS"
	EnvEnablePprof             = "KAKERA_ENABLE_PPROF"
	EnvMaxConcurrentDownloads  = "KAKERA_MAX_CONCURRENT_DOWNLOADS"
	EnvMaxConnectionPerServer  = "KAKERA_MAX_CONNECTION_PER_SERVER"
	EnvSplit                   = "KAKERA_SPLIT"
	EnvMinSplitSize            = "KAKERA_MIN_SPLIT_SIZE"
	EnvMaxDownloadLimit        = "KAKERA_MAX_DOWNLOAD_LIMIT"
	EnvMaxOverallDownloadLimit = "KAKERA_MAX_OVERALL_DOWNLOAD_LIMIT"
	EnvMaxUploadLimit          = "KAKERA_MAX_UPLOAD_LIMIT"
	EnvMaxOverallUploadLimit   = "KAKERA_MAX_OVERALL_UPLOAD_LIMIT"
	EnvLowestSpeedLimit        = "KAKERA_LOWEST_SPEED_LIMIT"
	EnvUserAgent               = "KAKERA_USER_AGENT"
	EnvReferer                 = "KAKERA_REFERER"
	EnvSeedRatio               = "KAKERA_SEED_RATIO"
	EnvSeedTime                = "KAKERA_SEED_TIME"
	EnvMaxTries                = "KAKERA_MAX_TRIES"
	EnvRetryWait               = "KAKERA_RETRY_WAIT"
	EnvTimeout                 = "KAKERA_TIMEOUT"
	EnvConnectTimeout          = "KAKERA_CONNECT_TIMEOUT"
	EnvAutoFileRenaming        = "KAKERA_AUTO_FILE_RENAMING"
	EnvAllowOverwrite          = "KAKERA_ALLOW_OVERWRITE"
	EnvContinue                = "KAKERA_CONTINUE"
	EnvCheckCertificate        = "KAKERA_CHECK_CERTIFICATE"
	EnvBTSequential            = "KAKERA_BT_SEQUENTIAL"
)

const (
	EnvCompatQBittorrentEnabled     = "KAKERA_COMPAT_QBITTORRENT_ENABLED"
	EnvCompatQBittorrentPathPrefix  = "KAKERA_COMPAT_QBITTORRENT_PATH_PREFIX"
	EnvCompatQBittorrentUsername    = "KAKERA_COMPAT_QBITTORRENT_USERNAME"
	EnvCompatQBittorrentPassword    = "KAKERA_COMPAT_QBITTORRENT_PASSWORD"
	EnvCompatTransmissionEnabled    = "KAKERA_COMPAT_TRANSMISSION_ENABLED"
	EnvCompatTransmissionPathPrefix = "KAKERA_COMPAT_TRANSMISSION_PATH_PREFIX"
	EnvCompatTransmissionUsername   = "KAKERA_COMPAT_TRANSMISSION_USERNAME"
	EnvCompatTransmissionPassword   = "KAKERA_COMPAT_TRANSMISSION_PASSWORD"
)

func ApplyEnv(cfg *Config, env ports.EnvPort) error {
	if cfg == nil {
		return fmt.Errorf("%w: nil Config", ErrInvalidConfig)
	}
	if env == nil {
		return nil
	}
	if err := applyServerEnv(&cfg.Server, env); err != nil {
		return err
	}
	if err := applyStorageEnv(&cfg.Storage, &cfg.EnvCLILayer, env); err != nil {
		return err
	}
	if err := applyLogEnv(&cfg.Log, env); err != nil {
		return err
	}
	if err := applyProxyEnv(&cfg.Proxy, &cfg.EnvCLILayer, cfg.YAMLLayer, env); err != nil {
		return err
	}
	if err := applyNetworkEnv(&cfg.Network, env); err != nil {
		return err
	}
	if err := applyWebUIEnv(&cfg.WebUI, env); err != nil {
		return err
	}
	if err := applyAPIEnv(&cfg.API, env); err != nil {
		return err
	}
	if err := applyCompatEnv(&cfg.Compat, env); err != nil {
		return err
	}
	if err := applyAutomationEnv(&cfg.Automation, env); err != nil {
		return err
	}
	if err := applyStreamingEnv(&cfg.Streaming, env); err != nil {
		return err
	}
	return applyDownloadEnv(&cfg.EnvCLILayer, env)
}

func applyServerEnv(s *ServerConfig, env ports.EnvPort) error {
	if v, ok, err := lookupClean(env, EnvListenAddr); err != nil {
		return err
	} else if ok {
		s.ListenAddr = v
	}
	if v, ok, err := lookupClean(env, EnvListenPort); err != nil {
		return err
	} else if ok {
		n, convErr := strconv.Atoi(v)
		if convErr != nil {
			return envParseErr(EnvListenPort, v, convErr)
		}
		s.ListenPort = n
	}
	if v, ok := env.LookupEnv(EnvRPCSecret); ok && v != "" {
		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, EnvRPCSecret)
		}
		s.RPCSecret = secret.New(v)
	}
	var originPtr *string
	if v, ok := env.LookupEnv(EnvCORSAllowOrigin); ok {
		originPtr = &v
	}
	var allowAllPtr *bool
	if v, ok, err := lookupClean(env, EnvAllowOriginAll); err != nil {
		return err
	} else if ok {
		b, parseErr := strconv.ParseBool(v)
		if parseErr != nil {
			return envParseErr(EnvAllowOriginAll, v, parseErr)
		}
		allowAllPtr = &b
	}
	if err := applyCORSConfig(s, originPtr, allowAllPtr); err != nil {
		return err
	}
	if v, ok, err := lookupClean(env, EnvTLSCert); err != nil {
		return err
	} else if ok {
		s.TLSCert = v
	}
	if v, ok, err := lookupClean(env, EnvTLSKey); err != nil {
		return err
	} else if ok {
		s.TLSKey = v
	}
	return nil
}

func applyStorageEnv(st *StorageConfig, layer *option.GlobalOptionLayer, env ports.EnvPort) error {
	if v, ok := lookupNonEmpty(env, EnvDir); ok {
		st.Dir = v
		layer.Dir = algebraic.Some(v)
	}
	if v, ok := lookupNonEmpty(env, EnvTempDir); ok {
		st.TempDir = v
		layer.TempDir = algebraic.Some(v)
	}
	if v, ok := lookupNonEmpty(env, EnvStateDir); ok {
		st.StateDir = v
	}
	if v, ok := lookupNonEmpty(env, EnvDBName); ok {
		st.DBName = v
	}
	if v, ok := lookupNonEmpty(env, EnvPartSuffix); ok {
		st.PartSuffix = v
	}
	if v, ok := lookupNonEmpty(env, EnvDiskBufferBudget); ok {
		sz, err := option.ParseByteSize(v)
		if err != nil {
			return envParseErr(EnvDiskBufferBudget, v, err)
		}
		st.DiskBufferBudget = sz
	}
	if v, ok := lookupNonEmpty(env, EnvDiskBlockSize); ok {
		sz, err := option.ParseByteSize(v)
		if err != nil {
			return envParseErr(EnvDiskBlockSize, v, err)
		}
		st.DiskBlockSize = sz
	}
	if v, ok := lookupNonEmpty(env, EnvDuplicatePolicy); ok {
		st.DuplicatePolicy = strings.ToLower(v)
	}
	if v, ok := lookupNonEmpty(env, EnvAutoResume); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return envParseErr(EnvAutoResume, v, err)
		}
		st.AutoResume = b
	}
	if err := applyStorageMaintenanceEnv(st, env); err != nil {
		return err
	}
	return nil
}

func applyStorageMaintenanceEnv(st *StorageConfig, env ports.EnvPort) error {
	if v, ok, err := lookupClean(env, EnvHistoryMaxItems); err != nil {
		return err
	} else if ok {
		n, convErr := strconv.Atoi(v)
		if convErr != nil {
			return envParseErr(EnvHistoryMaxItems, v, convErr)
		}
		st.HistoryMaxItems = n
	}
	if v, ok, err := lookupClean(env, EnvHistoryMaxAgeDays); err != nil {
		return err
	} else if ok {
		n, convErr := strconv.Atoi(v)
		if convErr != nil {
			return envParseErr(EnvHistoryMaxAgeDays, v, convErr)
		}
		st.HistoryMaxAgeDays = n
	}
	if v, ok := lookupNonEmpty(env, EnvHistoryCleanupScope); ok {
		st.HistoryCleanupScope = strings.ToLower(v)
	}
	if v, ok := lookupNonEmpty(env, EnvHistoryCleanupInterval); ok {
		d, err := algebraic.ParseDuration(v)
		if err != nil {
			return envParseErr(EnvHistoryCleanupInterval, v, err)
		}
		st.HistoryCleanupInterval = d
	}
	if v, ok := lookupNonEmpty(env, EnvDiskSpaceMinFree); ok {
		sz, err := option.ParseByteSize(v)
		if err != nil {
			return envParseErr(EnvDiskSpaceMinFree, v, err)
		}
		st.DiskSpaceMinFree = sz
	}
	if v, ok := lookupNonEmpty(env, EnvDiskSpaceCheckInterval); ok {
		d, err := algebraic.ParseDuration(v)
		if err != nil {
			return envParseErr(EnvDiskSpaceCheckInterval, v, err)
		}
		st.DiskSpaceCheckInterval = d
	}
	return nil
}

func applyLogEnv(l *LogConfig, env ports.EnvPort) error {
	if v, ok := lookupNonEmpty(env, EnvLogLevel); ok {
		l.Level = strings.ToLower(v)
	}
	if v, ok := lookupNonEmpty(env, EnvLogFormat); ok {
		l.Format = strings.ToLower(v)
	}
	if v, ok := env.LookupEnv(EnvLogFile); ok {
		l.File = strings.TrimSpace(v)
	}
	if v, ok := lookupNonEmpty(env, EnvLogMaxSize); ok {
		sz, err := option.ParseByteSize(v)
		if err != nil {
			return envParseErr(EnvLogMaxSize, v, err)
		}
		l.MaxSize = sz
	}
	if v, ok := lookupNonEmpty(env, EnvLogMaxBackups); ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			return envParseErr(EnvLogMaxBackups, v, err)
		}
		l.MaxBackups = n
	}
	return nil
}

func applyProxyEnv(p *ProxyConfig, envLayer *option.GlobalOptionLayer, yamlLayer option.GlobalOptionLayer, env ports.EnvPort) error {
	envProxySet := false
	if v, ok := env.LookupEnv(EnvAllProxy); ok {
		envProxySet = true
		target, err := sys.ParseProxyTarget(v)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvAllProxy, err)
		}
		p.Target = target
		// Shadow lower globalDyn/yaml download.all_proxy with Some("") so FetchOptions.ProxyURL stays empty and routes via ProxyRouter (preserving no_proxy and secret.Box credentials) while higher domain/category/task layers still win.
		envLayer.AllProxy = algebraic.Some("")
	}
	if v, ok := env.LookupEnv(EnvNoProxy); ok {
		p.NoProxy = splitCommaList(v)
		if !envProxySet && len(p.NoProxy) > 0 && p.Target.Kind == ports.ProxyKindDirect {
			if yamlProxy, hasYAML := yamlLayer.AllProxy.Get(); hasYAML && yamlProxy != "" {
				target, err := parseCredentialFreeDownloadProxy(yamlProxy)
				if err != nil {
					return err
				}
				p.Target = target
				envLayer.AllProxy = algebraic.Some("")
			}
		}
	}
	return nil
}

func applyNetworkEnv(n *NetworkConfig, env ports.EnvPort) error {
	if v, ok := env.LookupEnv(EnvDNSServers); ok {
		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, EnvDNSServers)
		}
		n.DNSServers = splitCommaList(v)
	}
	if v, ok := env.LookupEnv(EnvDoHURL); ok {
		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, EnvDoHURL)
		}
		n.DoHURL = strings.TrimSpace(v)
	}
	if v, ok, err := lookupClean(env, EnvIPPreference); err != nil {
		return err
	} else if ok {
		pref, parseErr := sys.ParseIPPreference(v)
		if parseErr != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, EnvIPPreference, parseErr)
		}
		n.IPPreference = pref
	}
	if v, ok, err := lookupClean(env, EnvEnableHTTP3); err != nil {
		return err
	} else if ok {
		b, parseErr := strconv.ParseBool(v)
		if parseErr != nil {
			return envParseErr(EnvEnableHTTP3, v, parseErr)
		}
		n.EnableHTTP3 = b
	}
	if v, ok := env.LookupEnv(EnvNetworkCookiesFile); ok {
		clean, cleanErr := normalizeOptionalFilePath(EnvNetworkCookiesFile, v)
		if cleanErr != nil {
			return cleanErr
		}
		n.CookiesFile = clean
	}
	if v, ok, err := lookupClean(env, EnvNetworkNetrcEnabled); err != nil {
		return err
	} else if ok {
		b, parseErr := strconv.ParseBool(v)
		if parseErr != nil {
			return envParseErr(EnvNetworkNetrcEnabled, v, parseErr)
		}
		n.NetrcEnabled = b
	}
	if v, ok := env.LookupEnv(EnvNetworkNetrcPath); ok {
		clean, cleanErr := normalizeOptionalFilePath(EnvNetworkNetrcPath, v)
		if cleanErr != nil {
			return cleanErr
		}
		n.NetrcPath = clean
	}
	return nil
}

func applyAPIEnv(a *APIConfig, env ports.EnvPort) error {
	bindings := []struct {
		key string
		dst *bool
	}{
		{EnvAPIEnabled, &a.Enabled},
		{EnvEnableMetrics, &a.EnableMetrics},
		{EnvEnablePprof, &a.EnablePprof},
	}
	for _, b := range bindings {
		if v, ok, err := lookupClean(env, b.key); err != nil {
			return err
		} else if ok {
			parsed, parseErr := strconv.ParseBool(v)
			if parseErr != nil {
				return envParseErr(b.key, v, parseErr)
			}
			*b.dst = parsed
		}
	}
	return nil
}

type compatEnvSpec struct {
	cfgPrefix, enabled, pathPrefix, username, password string
}

func compatEnvSpecs() [2]compatEnvSpec {
	return [2]compatEnvSpec{
		{"compat.qbittorrent", EnvCompatQBittorrentEnabled, EnvCompatQBittorrentPathPrefix, EnvCompatQBittorrentUsername, EnvCompatQBittorrentPassword},
		{"compat.transmission", EnvCompatTransmissionEnabled, EnvCompatTransmissionPathPrefix, EnvCompatTransmissionUsername, EnvCompatTransmissionPassword},
	}
}

func applyCompatEnv(c *CompatConfig, env ports.EnvPort) error {
	specs := compatEnvSpecs()
	targets := [2]*CompatProtocolConfig{&c.QBittorrent, &c.Transmission}
	for i, s := range specs {
		if err := applyCompatProtocolEnv(targets[i], env, s); err != nil {
			return err
		}
	}
	return nil
}

func applyCompatProtocolEnv(dst *CompatProtocolConfig, env ports.EnvPort, s compatEnvSpec) error {
	if b, ok, err := lookupCompatBoolEnv(env, s.enabled); err != nil {
		return err
	} else if ok {
		dst.Enabled = b
	}
	if v, ok, err := lookupCompatNoCtrlEnv(env, s.pathPrefix, false); err != nil {
		return err
	} else if ok {
		dst.PathPrefix = v
	}
	if v, ok, err := lookupCompatUsernameEnv(env, s.username); err != nil {
		return err
	} else if ok {
		dst.Username = v
	}
	if v, ok, err := lookupCompatNoCtrlEnv(env, s.password, true); err != nil {
		return err
	} else if ok {
		dst.Password = secret.New(v)
	}
	return nil
}

func lookupCompatBoolEnv(env ports.EnvPort, key string) (bool, bool, error) {
	v, ok, err := lookupCompatNoCtrlEnv(env, key, true)
	if err != nil || !ok {
		return false, false, err
	}
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return false, false, nil
	}
	b, parseErr := strconv.ParseBool(trimmed)
	if parseErr != nil {
		return false, false, envParseErr(key, trimmed, parseErr)
	}
	return b, true, nil
}

func lookupCompatNoCtrlEnv(env ports.EnvPort, key string, ignoreEmpty bool) (string, bool, error) {
	v, ok := env.LookupEnv(key)
	if !ok || (ignoreEmpty && v == "") {
		return "", false, nil
	}
	if hasControlChars(v) {
		return "", false, fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, key)
	}
	return v, true, nil
}

func lookupCompatUsernameEnv(env ports.EnvPort, key string) (string, bool, error) {
	v, ok := env.LookupEnv(key)
	if !ok {
		return "", false, nil
	}
	trimmed, err := normalizeCompatUsername(key, v)
	if err != nil {
		return "", false, err
	}
	return trimmed, trimmed != "", nil
}

func applyWebUIEnv(w *WebUIConfig, env ports.EnvPort) error {
	dirSet := false
	if v, ok := env.LookupEnv(EnvWebUIDir); ok {
		if strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, EnvWebUIDir)
		}
		trimmed := strings.TrimSpace(v)
		if v != "" && trimmed == "" {
			return fmt.Errorf("%w: %s must not be whitespace-only", ErrInvalidConfig, EnvWebUIDir)
		}
		w.Dir = trimmed
		if trimmed != "" {
			dirSet = true
		}
	}
	if v, ok, err := lookupClean(env, EnvWebUI); err != nil {
		return err
	} else if ok {
		b, parseErr := strconv.ParseBool(v)
		if parseErr != nil {
			return envParseErr(EnvWebUI, v, parseErr)
		}
		w.Enabled = b
	} else if dirSet {
		w.Enabled = true
	}
	return nil
}

func applyDownloadEnv(layer *option.GlobalOptionLayer, env ports.EnvPort) error {
	if err := applyDownloadIntEnv(layer, env); err != nil {
		return err
	}
	if err := applyDownloadQuantityEnv(layer, env); err != nil {
		return err
	}
	if err := applyDownloadDurationEnv(layer, env); err != nil {
		return err
	}
	if err := applyDownloadBoolEnv(layer, env); err != nil {
		return err
	}
	if v, ok := env.LookupEnv(EnvUserAgent); ok {
		layer.UserAgent = algebraic.Some(v)
	}
	if v, ok := env.LookupEnv(EnvReferer); ok {
		layer.Referer = algebraic.Some(v)
	}
	if v, ok := lookupNonEmpty(env, EnvSeedRatio); ok {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return envParseErr(EnvSeedRatio, v, err)
		}
		layer.SeedRatio = algebraic.Some(f)
	}
	return nil
}

func applyDownloadIntEnv(layer *option.GlobalOptionLayer, env ports.EnvPort) error {
	bindings := []struct {
		key string
		dst *algebraic.Option[int]
	}{
		{EnvMaxConcurrentDownloads, &layer.MaxConcurrentDownloads},
		{EnvMaxConnectionPerServer, &layer.MaxConnectionPerServer},
		{EnvSplit, &layer.Split},
		{EnvMaxTries, &layer.MaxTries},
	}
	for _, b := range bindings {
		if v, ok := lookupNonEmpty(env, b.key); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				return envParseErr(b.key, v, err)
			}
			*b.dst = algebraic.Some(n)
		}
	}
	return nil
}

func applyDownloadQuantityEnv(layer *option.GlobalOptionLayer, env ports.EnvPort) error {
	if v, ok := lookupNonEmpty(env, EnvMinSplitSize); ok {
		sz, err := option.ParseByteSize(v)
		if err != nil {
			return envParseErr(EnvMinSplitSize, v, err)
		}
		layer.MinSplitSize = algebraic.Some(sz)
	}
	rates := []struct {
		key string
		dst *algebraic.Option[option.ByteRate]
	}{
		{EnvMaxDownloadLimit, &layer.MaxDownloadLimit},
		{EnvMaxOverallDownloadLimit, &layer.MaxOverallDownloadLimit},
		{EnvMaxUploadLimit, &layer.MaxUploadLimit},
		{EnvMaxOverallUploadLimit, &layer.MaxOverallUploadLimit},
		{EnvLowestSpeedLimit, &layer.LowestSpeedLimit},
	}
	for _, r := range rates {
		if v, ok := lookupNonEmpty(env, r.key); ok {
			rate, err := option.ParseByteRate(v)
			if err != nil {
				return envParseErr(r.key, v, err)
			}
			*r.dst = algebraic.Some(rate)
		}
	}
	return nil
}

func applyDownloadDurationEnv(layer *option.GlobalOptionLayer, env ports.EnvPort) error {
	bindings := []struct {
		key string
		dst *algebraic.Option[algebraic.Duration]
	}{
		{EnvSeedTime, &layer.SeedTime},
		{EnvRetryWait, &layer.RetryWait},
		{EnvTimeout, &layer.Timeout},
		{EnvConnectTimeout, &layer.ConnectTimeout},
	}
	for _, b := range bindings {
		if v, ok := lookupNonEmpty(env, b.key); ok {
			d, err := algebraic.ParseDuration(v)
			if err != nil {
				return envParseErr(b.key, v, err)
			}
			*b.dst = algebraic.Some(d)
		}
	}
	return nil
}

func applyDownloadBoolEnv(layer *option.GlobalOptionLayer, env ports.EnvPort) error {
	bindings := []struct {
		key string
		dst *algebraic.Option[bool]
	}{
		{EnvAutoFileRenaming, &layer.AutoFileRenaming},
		{EnvAllowOverwrite, &layer.AllowOverwrite},
		{EnvContinue, &layer.Continue},
		{EnvCheckCertificate, &layer.CheckCertificate},
		{EnvBTSequential, &layer.SequentialDownload},
	}
	for _, b := range bindings {
		if v, ok := lookupNonEmpty(env, b.key); ok {
			parsed, err := strconv.ParseBool(v)
			if err != nil {
				return envParseErr(b.key, v, err)
			}
			*b.dst = algebraic.Some(parsed)
		}
	}
	return nil
}

func lookupClean(env ports.EnvPort, key string) (string, bool, error) {
	v, ok := env.LookupEnv(key)
	if !ok {
		return "", false, nil
	}
	if strings.ContainsAny(v, "\x00\r\n") {
		return "", false, fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, key)
	}
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return "", false, nil
	}
	return trimmed, true, nil
}

func lookupNonEmpty(env ports.EnvPort, key string) (string, bool) {
	v, ok := env.LookupEnv(key)
	if !ok {
		return "", false
	}
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}

func splitCommaList(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func envParseErr(key, val string, err error) error {
	return fmt.Errorf("%w: %s=%q: %s", ErrInvalidConfig, key, redact.Text(val), redact.Text(err.Error()))
}
