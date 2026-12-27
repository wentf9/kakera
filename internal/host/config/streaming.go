package config

import (
	"encoding/json/jsontext"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

const (
	// DefaultNetworkNetrcEnabled 默认关闭 .netrc 自动认证（fail-closed）。
	DefaultNetworkNetrcEnabled = false

	// DefaultStreamingDASHEnabled 默认启用静态 VOD MPEG-DASH 协议引擎。
	DefaultStreamingDASHEnabled = true
	// DefaultStreamingTrackSelection 默认流媒体轨道选择策略。
	DefaultStreamingTrackSelection = "default"
	// DefaultStreamingHLSLiveMaxDuration 默认 HLS 直播录制最大时长（0 表示不限制）。
	DefaultStreamingHLSLiveMaxDuration = time.Duration(0)
	// DefaultStreamingHLSLiveMaxBytes 默认 HLS 直播录制最大体积（0 表示不限制）。
	DefaultStreamingHLSLiveMaxBytes = int64(0)
	// DefaultStreamingHLSLiveStallTimeout 默认 HLS 直播停更超时时间。
	DefaultStreamingHLSLiveStallTimeout = 60 * time.Second
	// DefaultStreamingHLSLiveFromStart 默认是否从当前直播窗口最旧分片开始录制。
	DefaultStreamingHLSLiveFromStart = false

	// MinStreamingHLSLiveStallTimeout 规定 HLS 直播停更超时的最小允许值。
	MinStreamingHLSLiveStallTimeout = 5 * time.Second

	maxStreamingLanguageEntries = 64
	maxStreamingLanguageBytes   = 64
)

const (
	EnvNetworkCookiesFile  = "KAKERA_NETWORK_COOKIES_FILE"
	EnvNetworkNetrcEnabled = "KAKERA_NETWORK_NETRC_ENABLED"
	EnvNetworkNetrcPath    = "KAKERA_NETWORK_NETRC_PATH"

	EnvStreamingDASHEnabled         = "KAKERA_STREAMING_DASH_ENABLED"
	EnvStreamingTrackSelection      = "KAKERA_STREAMING_TRACK_SELECTION"
	EnvStreamingAudioLanguages      = "KAKERA_STREAMING_AUDIO_LANGUAGES"
	EnvStreamingSubtitleLanguages   = "KAKERA_STREAMING_SUBTITLE_LANGUAGES"
	EnvStreamingHLSLiveMaxDuration  = "KAKERA_STREAMING_HLS_LIVE_MAX_DURATION"
	EnvStreamingHLSLiveMaxBytes     = "KAKERA_STREAMING_HLS_LIVE_MAX_BYTES"
	EnvStreamingHLSLiveStallTimeout = "KAKERA_STREAMING_HLS_LIVE_STALL_TIMEOUT"
	EnvStreamingHLSLiveFromStart    = "KAKERA_STREAMING_HLS_LIVE_FROM_START"
)

// StreamingConfig 保存生效后的流媒体（HLS / DASH）运行时配置。
type StreamingConfig struct {
	DASHEnabled         bool
	TrackSelection      string
	AudioLanguages      []string
	SubtitleLanguages   []string
	HLSLiveMaxDuration  algebraic.Duration
	HLSLiveMaxBytes     option.ByteSize
	HLSLiveStallTimeout algebraic.Duration
	HLSLiveFromStart    bool
}

func defaultStreamingConfig() StreamingConfig {
	maxBytes, _ := option.NewByteSize(DefaultStreamingHLSLiveMaxBytes)
	return StreamingConfig{
		DASHEnabled:         DefaultStreamingDASHEnabled,
		TrackSelection:      DefaultStreamingTrackSelection,
		HLSLiveMaxDuration:  algebraic.FromStdDuration(DefaultStreamingHLSLiveMaxDuration),
		HLSLiveMaxBytes:     maxBytes,
		HLSLiveStallTimeout: algebraic.FromStdDuration(DefaultStreamingHLSLiveStallTimeout),
		HLSLiveFromStart:    DefaultStreamingHLSLiveFromStart,
	}
}

// DefaultNetrcCandidatePaths 通过注入的 EnvPort 解析默认 .netrc 候选路径列表（先 .netrc 后 _netrc）。
// 当 HOME 与 USERPROFILE 均不可用或含控制字符时返回空切片。
func DefaultNetrcCandidatePaths(env ports.EnvPort) []string {
	if env == nil {
		return nil
	}
	home := ""
	if v, ok := env.LookupEnv("HOME"); ok {
		home = strings.TrimSpace(v)
	}
	if home == "" {
		if v, ok := env.LookupEnv("USERPROFILE"); ok {
			home = strings.TrimSpace(v)
		}
	}
	if home == "" || hasControlChars(home) {
		return nil
	}
	sep := "/"
	if strings.Contains(home, "\\") && !strings.Contains(home, "/") {
		sep = "\\"
	}
	trimmed := strings.TrimRight(home, "/\\")
	return []string{
		trimmed + sep + ".netrc",
		trimmed + sep + "_netrc",
	}
}

func normalizeOptionalFilePath(field, raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, field)
	}
	trimmed := strings.TrimSpace(raw)
	if raw != "" && trimmed == "" {
		return "", fmt.Errorf("%w: %s must not be whitespace-only", ErrInvalidConfig, field)
	}
	return trimmed, nil
}

func normalizeStreamingTrackSelection(field, raw string) (string, error) {
	if hasControlChars(raw) {
		return "", fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, field)
	}
	val := strings.ToLower(strings.TrimSpace(raw))
	switch val {
	case "default", "all", "video_only":
		return val, nil
	default:
		return "", fmt.Errorf("%w: %s %q must be default, all, or video_only", ErrInvalidConfig, field, redact.Text(raw))
	}
}

func normalizeStreamingLanguages(field string, items []string) ([]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if len(items) > maxStreamingLanguageEntries {
		return nil, fmt.Errorf("%w: %s exceeds maximum %d entries", ErrInvalidConfig, field, maxStreamingLanguageEntries)
	}
	out := make([]string, 0, len(items))
	for i, raw := range items {
		if hasControlChars(raw) {
			return nil, fmt.Errorf("%w: %s[%d] must not contain control characters", ErrInvalidConfig, field, i)
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: %s[%d] must not be empty", ErrInvalidConfig, field, i)
		}
		if len(trimmed) > maxStreamingLanguageBytes {
			return nil, fmt.Errorf("%w: %s[%d] exceeds %d bytes", ErrInvalidConfig, field, i, maxStreamingLanguageBytes)
		}
		out = append(out, trimmed)
	}
	return out, nil
}

func applyYAMLStreaming(dst *StreamingConfig, src *YAMLStreamingConfig) error {
	if src.DASHEnabled != nil {
		dst.DASHEnabled = *src.DASHEnabled
	}
	if src.TrackSelection != "" {
		val, err := normalizeStreamingTrackSelection("streaming.track_selection", src.TrackSelection)
		if err != nil {
			return err
		}
		dst.TrackSelection = val
	}
	if len(src.AudioLanguages) > 0 {
		langs, err := normalizeStreamingLanguages("streaming.audio_languages", src.AudioLanguages)
		if err != nil {
			return err
		}
		dst.AudioLanguages = langs
	}
	if len(src.SubtitleLanguages) > 0 {
		langs, err := normalizeStreamingLanguages("streaming.subtitle_languages", src.SubtitleLanguages)
		if err != nil {
			return err
		}
		dst.SubtitleLanguages = langs
	}
	if src.HLSLiveMaxDuration != nil {
		dst.HLSLiveMaxDuration = *src.HLSLiveMaxDuration
	}
	if src.HLSLiveMaxBytes != "" {
		if hasControlChars(src.HLSLiveMaxBytes) {
			return fmt.Errorf("%w: streaming.hls_live_max_bytes must not contain control characters", ErrInvalidConfig)
		}
		sz, err := option.ParseByteSize(strings.TrimSpace(src.HLSLiveMaxBytes))
		if err != nil {
			return fmt.Errorf("%w: streaming.hls_live_max_bytes: %w", ErrInvalidConfig, err)
		}
		dst.HLSLiveMaxBytes = sz
	}
	if src.HLSLiveStallTimeout != nil {
		dst.HLSLiveStallTimeout = *src.HLSLiveStallTimeout
	}
	if src.HLSLiveFromStart != nil {
		dst.HLSLiveFromStart = *src.HLSLiveFromStart
	}
	return nil
}

func populateYAMLStreaming(b *yamlSparseBuilder, s *YAMLStreamingConfig) {
	addYAMLPtr(b, "streaming.dash_enabled", s.DASHEnabled)
	b.addStr("streaming.track_selection", s.TrackSelection)
	addYAMLSlice(b, "streaming.audio_languages", s.AudioLanguages)
	addYAMLSlice(b, "streaming.subtitle_languages", s.SubtitleLanguages)
	addYAMLPtr(b, "streaming.hls_live_max_duration", s.HLSLiveMaxDuration)
	b.addStr("streaming.hls_live_max_bytes", s.HLSLiveMaxBytes)
	addYAMLPtr(b, "streaming.hls_live_stall_timeout", s.HLSLiveStallTimeout)
	addYAMLPtr(b, "streaming.hls_live_from_start", s.HLSLiveFromStart)
}

func applyStreamingKey(dst *StreamingConfig, spec FieldSpec, raw jsontext.Value) error {
	switch spec.Key {
	case "streaming.dash_enabled":
		return decodeSparseJSON(raw, spec.Key, false, &dst.DASHEnabled)
	case "streaming.track_selection":
		var s string
		if err := decodeSparseJSON(raw, spec.Key, false, &s); err != nil {
			return err
		}
		val, err := normalizeStreamingTrackSelection(spec.Key, s)
		if err != nil {
			return err
		}
		dst.TrackSelection = val
		return nil
	case "streaming.audio_languages":
		var list []string
		if err := decodeStringSlice(raw, spec.Key, &list); err != nil {
			return err
		}
		langs, err := normalizeStreamingLanguages(spec.Key, list)
		if err != nil {
			return err
		}
		dst.AudioLanguages = langs
		return nil
	case "streaming.subtitle_languages":
		var list []string
		if err := decodeStringSlice(raw, spec.Key, &list); err != nil {
			return err
		}
		langs, err := normalizeStreamingLanguages(spec.Key, list)
		if err != nil {
			return err
		}
		dst.SubtitleLanguages = langs
		return nil
	case "streaming.hls_live_max_duration":
		return decodeSparseJSON(raw, spec.Key, false, &dst.HLSLiveMaxDuration)
	case "streaming.hls_live_max_bytes":
		var rawSize string
		if err := decodeSparseJSON(raw, spec.Key, false, &rawSize); err != nil {
			return err
		}
		if hasControlChars(rawSize) {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, spec.Key)
		}
		sz, err := option.ParseByteSize(strings.TrimSpace(rawSize))
		if err != nil {
			return fmt.Errorf("%w: %s: %w", ErrInvalidConfig, spec.Key, err)
		}
		dst.HLSLiveMaxBytes = sz
		return nil
	case "streaming.hls_live_stall_timeout":
		return decodeSparseJSON(raw, spec.Key, false, &dst.HLSLiveStallTimeout)
	case "streaming.hls_live_from_start":
		return decodeSparseJSON(raw, spec.Key, false, &dst.HLSLiveFromStart)
	default:
		return fmt.Errorf("%w: unhandled key %q", ErrInvalidConfig, spec.Key)
	}
}

func applyStreamingEnv(dst *StreamingConfig, env ports.EnvPort) error {
	if err := applyStreamingBoolEnv(dst, env); err != nil {
		return err
	}
	if v, ok, err := lookupClean(env, EnvStreamingTrackSelection); err != nil {
		return err
	} else if ok {
		val, normErr := normalizeStreamingTrackSelection(EnvStreamingTrackSelection, v)
		if normErr != nil {
			return normErr
		}
		dst.TrackSelection = val
	}
	if err := applyStreamingLangsEnv(dst, env); err != nil {
		return err
	}
	if v, ok, err := lookupClean(env, EnvStreamingHLSLiveMaxDuration); err != nil {
		return err
	} else if ok {
		d, parseErr := algebraic.ParseDuration(v)
		if parseErr != nil {
			return envParseErr(EnvStreamingHLSLiveMaxDuration, v, parseErr)
		}
		dst.HLSLiveMaxDuration = d
	}
	if v, ok, err := lookupClean(env, EnvStreamingHLSLiveMaxBytes); err != nil {
		return err
	} else if ok {
		if hasControlChars(v) {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, EnvStreamingHLSLiveMaxBytes)
		}
		sz, parseErr := option.ParseByteSize(v)
		if parseErr != nil {
			return envParseErr(EnvStreamingHLSLiveMaxBytes, v, parseErr)
		}
		dst.HLSLiveMaxBytes = sz
	}
	if v, ok, err := lookupClean(env, EnvStreamingHLSLiveStallTimeout); err != nil {
		return err
	} else if ok {
		d, parseErr := algebraic.ParseDuration(v)
		if parseErr != nil {
			return envParseErr(EnvStreamingHLSLiveStallTimeout, v, parseErr)
		}
		dst.HLSLiveStallTimeout = d
	}
	return nil
}

func applyStreamingBoolEnv(dst *StreamingConfig, env ports.EnvPort) error {
	for _, b := range []struct {
		key string
		dst *bool
	}{
		{EnvStreamingDASHEnabled, &dst.DASHEnabled},
		{EnvStreamingHLSLiveFromStart, &dst.HLSLiveFromStart},
	} {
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

func applyStreamingLangsEnv(dst *StreamingConfig, env ports.EnvPort) error {
	for _, item := range []struct {
		envKey string
		dst    *[]string
	}{
		{EnvStreamingAudioLanguages, &dst.AudioLanguages},
		{EnvStreamingSubtitleLanguages, &dst.SubtitleLanguages},
	} {
		if v, ok := env.LookupEnv(item.envKey); ok {
			if hasControlChars(v) {
				return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, item.envKey)
			}
			langs, err := normalizeStreamingLanguages(item.envKey, splitCommaList(v))
			if err != nil {
				return err
			}
			*item.dst = langs
		}
	}
	return nil
}

func parseStreamingEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if err := parseCleanBoolEnv(layer, env, EnvStreamingDASHEnabled, "streaming.dash_enabled"); err != nil {
		return err
	}
	if v, ok, err := lookupClean(env, EnvStreamingTrackSelection); err != nil {
		return err
	} else if ok {
		val, normErr := normalizeStreamingTrackSelection(EnvStreamingTrackSelection, v)
		if normErr != nil {
			return normErr
		}
		if err := setSparseJSON(layer, "streaming.track_selection", val); err != nil {
			return err
		}
	}
	if err := parseStreamingLangsEnvSparse(layer, env); err != nil {
		return err
	}
	if err := parseStreamingLiveLimitsEnvSparse(layer, env); err != nil {
		return err
	}
	return parseCleanBoolEnv(layer, env, EnvStreamingHLSLiveFromStart, "streaming.hls_live_from_start")
}

func parseStreamingLangsEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	for _, item := range []struct {
		envKey, cfgKey string
	}{
		{EnvStreamingAudioLanguages, "streaming.audio_languages"},
		{EnvStreamingSubtitleLanguages, "streaming.subtitle_languages"},
	} {
		if v, ok := env.LookupEnv(item.envKey); ok {
			if hasControlChars(v) {
				return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, item.envKey)
			}
			langs, err := normalizeStreamingLanguages(item.envKey, splitCommaList(v))
			if err != nil {
				return err
			}
			if langs == nil {
				langs = []string{}
			}
			if err := setSparseJSON(layer, item.cfgKey, langs); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseStreamingLiveLimitsEnvSparse(layer *SparseLayer, env ports.EnvPort) error {
	if err := parseCleanDurationEnv(layer, env, EnvStreamingHLSLiveMaxDuration, "streaming.hls_live_max_duration"); err != nil {
		return err
	}
	if v, ok, err := lookupClean(env, EnvStreamingHLSLiveMaxBytes); err != nil {
		return err
	} else if ok {
		if hasControlChars(v) {
			return fmt.Errorf("%w: %s must not contain control characters", ErrInvalidConfig, EnvStreamingHLSLiveMaxBytes)
		}
		if _, parseErr := option.ParseByteSize(v); parseErr != nil {
			return envParseErr(EnvStreamingHLSLiveMaxBytes, v, parseErr)
		}
		if err := setSparseJSON(layer, "streaming.hls_live_max_bytes", v); err != nil {
			return err
		}
	}
	return parseCleanDurationEnv(layer, env, EnvStreamingHLSLiveStallTimeout, "streaming.hls_live_stall_timeout")
}

func parseCleanDurationEnv(layer *SparseLayer, env ports.EnvPort, envKey, cfgKey string) error {
	v, ok, err := lookupClean(env, envKey)
	if err != nil || !ok {
		return err
	}
	d, parseErr := algebraic.ParseDuration(v)
	if parseErr != nil {
		return envParseErr(envKey, v, parseErr)
	}
	return setSparseJSON(layer, cfgKey, d.String())
}

func validateStreamingConfig(s *StreamingConfig) error {
	if _, err := normalizeStreamingTrackSelection("streaming.track_selection", s.TrackSelection); err != nil {
		return err
	}
	if _, err := normalizeStreamingLanguages("streaming.audio_languages", s.AudioLanguages); err != nil {
		return err
	}
	if _, err := normalizeStreamingLanguages("streaming.subtitle_languages", s.SubtitleLanguages); err != nil {
		return err
	}
	if s.HLSLiveMaxDuration.Std() < 0 {
		return fmt.Errorf("%w: streaming.hls_live_max_duration %s must be >= 0s", ErrInvalidConfig, s.HLSLiveMaxDuration)
	}
	if s.HLSLiveMaxBytes.Bytes() < 0 {
		return fmt.Errorf("%w: streaming.hls_live_max_bytes must be >= 0", ErrInvalidConfig)
	}
	if s.HLSLiveStallTimeout.Std() < MinStreamingHLSLiveStallTimeout {
		return fmt.Errorf("%w: streaming.hls_live_stall_timeout %s must be >= %s",
			ErrInvalidConfig, s.HLSLiveStallTimeout, MinStreamingHLSLiveStallTimeout)
	}
	return nil
}
