package option

import (
	"maps"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
)

const (
	KeyDir                     = "dir"
	KeyOut                     = "out"
	KeyTempDir                 = "temp-dir"
	KeyMaxConnectionPerServer  = "max-connection-per-server"
	KeySplit                   = "split"
	KeyMinSplitSize            = "min-split-size"
	KeyMaxDownloadLimit        = "max-download-limit"
	KeyMaxOverallDownloadLimit = "max-overall-download-limit"
	KeyMaxUploadLimit          = "max-upload-limit"
	KeyMaxOverallUploadLimit   = "max-overall-upload-limit"
	KeyMaxConcurrentDownloads  = "max-concurrent-downloads"
	KeyHeader                  = "header"
	KeyAllProxy                = "all-proxy"
	KeyUserAgent               = "user-agent"
	KeyReferer                 = "referer"
	KeyChecksum                = "checksum"
	KeySelectFile              = "select-file"
	KeySeedRatio               = "seed-ratio"
	KeySeedTime                = "seed-time"
	KeyMaxTries                = "max-tries"
	KeyRetryWait               = "retry-wait"
	KeyTimeout                 = "timeout"
	KeyConnectTimeout          = "connect-timeout"
	KeyLowestSpeedLimit        = "lowest-speed-limit"
	KeyAutoFileRenaming        = "auto-file-renaming"
	KeyAllowOverwrite          = "allow-overwrite"
	KeyContinue                = "continue"
	KeyCheckCertificate        = "check-certificate"
	KeySequentialDownload      = "bt-sequential"
)

func FirstClassKeys() []string {
	return []string{
		KeyDir, KeyOut, KeyTempDir, KeyMaxConnectionPerServer, KeySplit, KeyMinSplitSize,
		KeyMaxDownloadLimit, KeyMaxOverallDownloadLimit, KeyMaxUploadLimit, KeyMaxOverallUploadLimit,
		KeyMaxConcurrentDownloads, KeyHeader, KeyAllProxy, KeyUserAgent, KeyReferer, KeyChecksum,
		KeySelectFile, KeySeedRatio, KeySeedTime, KeyMaxTries, KeyRetryWait, KeyTimeout,
		KeyConnectTimeout, KeyLowestSpeedLimit, KeyAutoFileRenaming, KeyAllowOverwrite,
		KeyContinue, KeyCheckCertificate, KeySequentialDownload,
	}
}

func IsFirstClassKey(key string) bool {
	return slices.Contains(FirstClassKeys(), key)
}

func NormalizeKey(key string) string {
	trimmed := strings.TrimSpace(key)
	switch trimmed {
	case "headers":
		return KeyHeader
	case "temp_dir":
		return KeyTempDir
	case "max_connection_per_server":
		return KeyMaxConnectionPerServer
	case "min_split_size":
		return KeyMinSplitSize
	case "max_download_limit":
		return KeyMaxDownloadLimit
	case "max_overall_download_limit":
		return KeyMaxOverallDownloadLimit
	case "max_upload_limit":
		return KeyMaxUploadLimit
	case "max_overall_upload_limit":
		return KeyMaxOverallUploadLimit
	case "max_concurrent_downloads":
		return KeyMaxConcurrentDownloads
	case "all_proxy":
		return KeyAllProxy
	case "user_agent":
		return KeyUserAgent
	case "select_file":
		return KeySelectFile
	case "seed_ratio":
		return KeySeedRatio
	case "seed_time":
		return KeySeedTime
	case "max_tries":
		return KeyMaxTries
	case "retry_wait":
		return KeyRetryWait
	case "connect_timeout":
		return KeyConnectTimeout
	case "lowest_speed_limit":
		return KeyLowestSpeedLimit
	case "auto_file_renaming":
		return KeyAutoFileRenaming
	case "allow_overwrite":
		return KeyAllowOverwrite
	case "check_certificate":
		return KeyCheckCertificate
	case "bt_sequential":
		return KeySequentialDownload
	default:
		return trimmed
	}
}

func CategoryScopeKeys() []string {
	return []string{
		KeyDir, KeyTempDir, KeyMaxConnectionPerServer, KeySplit, KeyMinSplitSize,
		KeyMaxDownloadLimit, KeyMaxUploadLimit, KeyHeader, KeyAllProxy, KeyUserAgent,
		KeyReferer, KeySeedRatio, KeySeedTime, KeyMaxTries, KeyRetryWait, KeyTimeout,
		KeyConnectTimeout, KeyLowestSpeedLimit, KeyAutoFileRenaming, KeyAllowOverwrite,
		KeyContinue, KeyCheckCertificate, KeySequentialDownload,
	}
}

func IsCategoryScopeKey(key string) bool {
	return slices.Contains(CategoryScopeKeys(), key)
}

func ReadOnlyRuntimeKeys() []string {
	return []string{
		"bt-enable-lpd",
		"enable-dht",
		"enable-peer-exchange",
		"listen-port",
		"log-level",
		"no-proxy",
		"peer-agent",
		"peer-id-prefix",
	}
}

func IsReadOnlyRuntimeKey(key string) bool {
	return slices.Contains(ReadOnlyRuntimeKeys(), key)
}

type OptionLayer struct {
	Dir                     algebraic.Option[string]             `json:"dir,omitzero"`
	Out                     algebraic.Option[string]             `json:"out,omitzero"`
	TempDir                 algebraic.Option[string]             `json:"temp-dir,omitzero"`
	MaxConnectionPerServer  algebraic.Option[int]                `json:"max-connection-per-server,omitzero"`
	Split                   algebraic.Option[int]                `json:"split,omitzero"`
	MinSplitSize            algebraic.Option[ByteSize]           `json:"min-split-size,omitzero"`
	MaxDownloadLimit        algebraic.Option[ByteRate]           `json:"max-download-limit,omitzero"`
	MaxOverallDownloadLimit algebraic.Option[ByteRate]           `json:"max-overall-download-limit,omitzero"`
	MaxUploadLimit          algebraic.Option[ByteRate]           `json:"max-upload-limit,omitzero"`
	MaxOverallUploadLimit   algebraic.Option[ByteRate]           `json:"max-overall-upload-limit,omitzero"`
	MaxConcurrentDownloads  algebraic.Option[int]                `json:"max-concurrent-downloads,omitzero"`
	Header                  algebraic.Option[[]string]           `json:"header,omitzero"`
	AllProxy                algebraic.Option[string]             `json:"all-proxy,omitzero"`
	UserAgent               algebraic.Option[string]             `json:"user-agent,omitzero"`
	Referer                 algebraic.Option[string]             `json:"referer,omitzero"`
	Checksum                algebraic.Option[Checksum]           `json:"checksum,omitzero"`
	SelectFile              algebraic.Option[FileSelection]      `json:"select-file,omitzero"`
	SeedRatio               algebraic.Option[float64]            `json:"seed-ratio,omitzero"`
	SeedTime                algebraic.Option[algebraic.Duration] `json:"seed-time,omitzero"`
	MaxTries                algebraic.Option[int]                `json:"max-tries,omitzero"`
	RetryWait               algebraic.Option[algebraic.Duration] `json:"retry-wait,omitzero"`
	Timeout                 algebraic.Option[algebraic.Duration] `json:"timeout,omitzero"`
	ConnectTimeout          algebraic.Option[algebraic.Duration] `json:"connect-timeout,omitzero"`
	LowestSpeedLimit        algebraic.Option[ByteRate]           `json:"lowest-speed-limit,omitzero"`
	AutoFileRenaming        algebraic.Option[bool]               `json:"auto-file-renaming,omitzero"`
	AllowOverwrite          algebraic.Option[bool]               `json:"allow-overwrite,omitzero"`
	Continue                algebraic.Option[bool]               `json:"continue,omitzero"`
	CheckCertificate        algebraic.Option[bool]               `json:"check-certificate,omitzero"`
	SequentialDownload      algebraic.Option[bool]               `json:"bt-sequential,omitzero"`
	LegacyPassthrough       map[string]string                    `json:"legacy-passthrough,omitzero"`
}

type TaskOptionLayer = OptionLayer

type CategoryOptionLayer = OptionLayer

type GlobalOptionLayer = OptionLayer

func (l OptionLayer) Clone() OptionLayer {
	out := l
	if h, ok := l.Header.Get(); ok {
		out.Header = algebraic.Some(cloneStrings(h))
	}
	out.LegacyPassthrough = maps.Clone(l.LegacyPassthrough)
	return out
}

func (l OptionLayer) IsEmpty() bool {
	return len(l.LegacyPassthrough) == 0 && len(l.setKeys()) == 0
}

func (l OptionLayer) Redacted() OptionLayer {
	out := l.Clone()
	if h, ok := out.Header.Get(); ok {
		out.Header = algebraic.Some(redact.HeaderSlice(h))
	}
	if p, ok := out.AllProxy.Get(); ok {
		out.AllProxy = algebraic.Some(redact.ProxyURL(p))
	}
	if r, ok := out.Referer.Get(); ok {
		out.Referer = algebraic.Some(redact.URL(r))
	}
	redactPassthroughMap(out.LegacyPassthrough)
	return out
}

func (l OptionLayer) setKeys() []string {
	present := []struct {
		key string
		set bool
	}{
		{KeyDir, l.Dir.IsSome()}, {KeyOut, l.Out.IsSome()}, {KeyTempDir, l.TempDir.IsSome()},
		{KeyMaxConnectionPerServer, l.MaxConnectionPerServer.IsSome()}, {KeySplit, l.Split.IsSome()},
		{KeyMinSplitSize, l.MinSplitSize.IsSome()}, {KeyMaxDownloadLimit, l.MaxDownloadLimit.IsSome()},
		{KeyMaxOverallDownloadLimit, l.MaxOverallDownloadLimit.IsSome()},
		{KeyMaxUploadLimit, l.MaxUploadLimit.IsSome()},
		{KeyMaxOverallUploadLimit, l.MaxOverallUploadLimit.IsSome()},
		{KeyMaxConcurrentDownloads, l.MaxConcurrentDownloads.IsSome()}, {KeyHeader, l.Header.IsSome()},
		{KeyAllProxy, l.AllProxy.IsSome()}, {KeyUserAgent, l.UserAgent.IsSome()}, {KeyReferer, l.Referer.IsSome()},
		{KeyChecksum, l.Checksum.IsSome()}, {KeySelectFile, l.SelectFile.IsSome()}, {KeySeedRatio, l.SeedRatio.IsSome()},
		{KeySeedTime, l.SeedTime.IsSome()}, {KeyMaxTries, l.MaxTries.IsSome()}, {KeyRetryWait, l.RetryWait.IsSome()},
		{KeyTimeout, l.Timeout.IsSome()}, {KeyConnectTimeout, l.ConnectTimeout.IsSome()},
		{KeyLowestSpeedLimit, l.LowestSpeedLimit.IsSome()}, {KeyAutoFileRenaming, l.AutoFileRenaming.IsSome()},
		{KeyAllowOverwrite, l.AllowOverwrite.IsSome()}, {KeyContinue, l.Continue.IsSome()},
		{KeyCheckCertificate, l.CheckCertificate.IsSome()}, {KeySequentialDownload, l.SequentialDownload.IsSome()},
	}
	var keys []string
	for _, p := range present {
		if p.set {
			keys = append(keys, p.key)
		}
	}
	return keys
}

func (l OptionLayer) SetKeys() []string {
	return l.setKeys()
}

func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	return slices.Clone(in)
}

func redactPassthroughMap(m map[string]string) {
	for k, v := range m {
		if isCredentialLikeKey(k) {
			m[k] = redact.Placeholder
		} else {
			m[k] = redact.Text(v)
		}
	}
}

func isCredentialLikeKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "rpc" || strings.HasPrefix(k, "rpc-") {
		return true
	}
	for _, marker := range []string{
		"passwd", "password", "secret", "token", "passkey", "credential", "cookie", "authorization",
	} {
		if strings.Contains(k, marker) {
			return true
		}
	}
	for seg := range strings.SplitSeq(k, "-") {
		switch seg {
		case "key", "keys", "user":
			return true
		}
	}
	return false
}
