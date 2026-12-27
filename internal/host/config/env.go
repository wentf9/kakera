package config

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

const (
	EnvListenAddr              = "KAKERA_LISTEN_ADDR"
	EnvListenPort              = "KAKERA_LISTEN_PORT"
	EnvSecret                  = "KAKERA_SECRET"
	EnvCORSAllowOrigin         = "KAKERA_CORS_ALLOW_ORIGIN"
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
	EnvCompatAria2Enabled           = "KAKERA_COMPAT_ARIA2_ENABLED"
	EnvCompatAria2PathPrefix        = "KAKERA_COMPAT_ARIA2_PATH_PREFIX"
	EnvCompatAria2Secret            = "KAKERA_COMPAT_ARIA2_SECRET"
	EnvCompatAria2AllowShutdown     = "KAKERA_COMPAT_ARIA2_ALLOW_SHUTDOWN"
	EnvCompatQBittorrentEnabled     = "KAKERA_COMPAT_QBITTORRENT_ENABLED"
	EnvCompatQBittorrentPathPrefix  = "KAKERA_COMPAT_QBITTORRENT_PATH_PREFIX"
	EnvCompatQBittorrentUsername    = "KAKERA_COMPAT_QBITTORRENT_USERNAME"
	EnvCompatQBittorrentPassword    = "KAKERA_COMPAT_QBITTORRENT_PASSWORD"
	EnvCompatTransmissionEnabled    = "KAKERA_COMPAT_TRANSMISSION_ENABLED"
	EnvCompatTransmissionPathPrefix = "KAKERA_COMPAT_TRANSMISSION_PATH_PREFIX"
	EnvCompatTransmissionUsername   = "KAKERA_COMPAT_TRANSMISSION_USERNAME"
	EnvCompatTransmissionPassword   = "KAKERA_COMPAT_TRANSMISSION_PASSWORD"
)

type compatEnvSpec struct {
	cfgPrefix, enabled, pathPrefix, username, password string
}

func compatEnvSpecs() [2]compatEnvSpec {
	return [2]compatEnvSpec{
		{"compat.qbittorrent", EnvCompatQBittorrentEnabled, EnvCompatQBittorrentPathPrefix, EnvCompatQBittorrentUsername, EnvCompatQBittorrentPassword},
		{"compat.transmission", EnvCompatTransmissionEnabled, EnvCompatTransmissionPathPrefix, EnvCompatTransmissionUsername, EnvCompatTransmissionPassword},
	}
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
