package cli

import (
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
)

// CategoryOptionsViewDTO is the read-side wire DTO for category options.
// ProxyOverride is algebraic.Option[string] rather than option.ProxyOverride so
// redacted server responses (e.g. "http://[REDACTED]@host:8080") decode cleanly
// while write-side requests keep strict option.CategoryOptions validation.
type CategoryOptionsViewDTO struct {
	Dir                    algebraic.Option[string]             `json:"dir,omitzero"`
	TempDir                algebraic.Option[string]             `json:"temp_dir,omitzero"`
	ProxyOverride          algebraic.Option[string]             `json:"proxy_override,omitzero"`
	MaxConnectionPerServer algebraic.Option[int]                `json:"max_connection_per_server,omitzero"`
	Split                  algebraic.Option[int]                `json:"split,omitzero"`
	MinSplitSize           algebraic.Option[option.ByteSize]    `json:"min_split_size,omitzero"`
	MaxDownloadLimit       algebraic.Option[option.ByteRate]    `json:"max_download_limit,omitzero"`
	MaxUploadLimit         algebraic.Option[option.ByteRate]    `json:"max_upload_limit,omitzero"`
	Header                 algebraic.Option[[]string]           `json:"header,omitzero"`
	UserAgent              algebraic.Option[string]             `json:"user_agent,omitzero"`
	Referer                algebraic.Option[string]             `json:"referer,omitzero"`
	SeedRatio              algebraic.Option[float64]            `json:"seed_ratio,omitzero"`
	SeedTime               algebraic.Option[option.SeedTime]    `json:"seed_time,omitzero"`
	MaxTries               algebraic.Option[int]                `json:"max_tries,omitzero"`
	RetryWait              algebraic.Option[algebraic.Duration] `json:"retry_wait,omitzero"`
	Timeout                algebraic.Option[algebraic.Duration] `json:"timeout,omitzero"`
	ConnectTimeout         algebraic.Option[algebraic.Duration] `json:"connect_timeout,omitzero"`
	LowestSpeedLimit       algebraic.Option[option.ByteRate]    `json:"lowest_speed_limit,omitzero"`
	AutoFileRenaming       algebraic.Option[bool]               `json:"auto_file_renaming,omitzero"`
	AllowOverwrite         algebraic.Option[bool]               `json:"allow_overwrite,omitzero"`
	Continue               algebraic.Option[bool]               `json:"continue,omitzero"`
	CheckCertificate       algebraic.Option[bool]               `json:"check_certificate,omitzero"`
	SequentialDownload     algebraic.Option[bool]               `json:"bt_sequential,omitzero"`
}

func (c CategoryOptionsViewDTO) Redacted() CategoryOptionsViewDTO {
	out := c
	if h, ok := out.Header.Get(); ok {
		out.Header = algebraic.Some(redact.HeaderSlice(slices.Clone(h)))
	}
	if p, ok := out.ProxyOverride.Get(); ok {
		out.ProxyOverride = algebraic.Some(redactProxyOverrideView(p))
	}
	if r, ok := out.Referer.Get(); ok {
		out.Referer = algebraic.Some(redact.URL(r))
	}
	return out
}

// TaskOptionsViewDTO is the read-side wire DTO for task option overrides.
type TaskOptionsViewDTO struct {
	Dir                    algebraic.Option[string]               `json:"dir,omitzero"`
	Out                    algebraic.Option[string]               `json:"out,omitzero"`
	TempDir                algebraic.Option[string]               `json:"temp_dir,omitzero"`
	ProxyOverride          algebraic.Option[string]               `json:"proxy_override,omitzero"`
	Checksum               algebraic.Option[option.Checksum]      `json:"checksum,omitzero"`
	SelectFile             algebraic.Option[option.FileSelection] `json:"select_file,omitzero"`
	MaxConnectionPerServer algebraic.Option[int]                  `json:"max_connection_per_server,omitzero"`
	Split                  algebraic.Option[int]                  `json:"split,omitzero"`
	MinSplitSize           algebraic.Option[option.ByteSize]      `json:"min_split_size,omitzero"`
	MaxDownloadLimit       algebraic.Option[option.ByteRate]      `json:"max_download_limit,omitzero"`
	MaxUploadLimit         algebraic.Option[option.ByteRate]      `json:"max_upload_limit,omitzero"`
	Header                 algebraic.Option[[]string]             `json:"header,omitzero"`
	UserAgent              algebraic.Option[string]               `json:"user_agent,omitzero"`
	Referer                algebraic.Option[string]               `json:"referer,omitzero"`
	SeedRatio              algebraic.Option[float64]              `json:"seed_ratio,omitzero"`
	SeedTime               algebraic.Option[option.SeedTime]      `json:"seed_time,omitzero"`
	MaxTries               algebraic.Option[int]                  `json:"max_tries,omitzero"`
	RetryWait              algebraic.Option[algebraic.Duration]   `json:"retry_wait,omitzero"`
	Timeout                algebraic.Option[algebraic.Duration]   `json:"timeout,omitzero"`
	ConnectTimeout         algebraic.Option[algebraic.Duration]   `json:"connect_timeout,omitzero"`
	LowestSpeedLimit       algebraic.Option[option.ByteRate]      `json:"lowest_speed_limit,omitzero"`
	AutoFileRenaming       algebraic.Option[bool]                 `json:"auto_file_renaming,omitzero"`
	AllowOverwrite         algebraic.Option[bool]                 `json:"allow_overwrite,omitzero"`
	Continue               algebraic.Option[bool]                 `json:"continue,omitzero"`
	CheckCertificate       algebraic.Option[bool]                 `json:"check_certificate,omitzero"`
	SequentialDownload     algebraic.Option[bool]                 `json:"bt_sequential,omitzero"`
}

func (t TaskOptionsViewDTO) Redacted() TaskOptionsViewDTO {
	out := t
	if h, ok := out.Header.Get(); ok {
		out.Header = algebraic.Some(redact.HeaderSlice(slices.Clone(h)))
	}
	if p, ok := out.ProxyOverride.Get(); ok {
		out.ProxyOverride = algebraic.Some(redactProxyOverrideView(p))
	}
	if r, ok := out.Referer.Get(); ok {
		out.Referer = algebraic.Some(redact.URL(r))
	}
	return out
}

// EffectiveTaskOptionsViewDTO is the read-side wire DTO for resolved task options.
type EffectiveTaskOptionsViewDTO struct {
	Dir                    algebraic.Option[string]               `json:"dir,omitzero"`
	Out                    algebraic.Option[string]               `json:"out,omitzero"`
	TempDir                algebraic.Option[string]               `json:"temp_dir,omitzero"`
	ProxyOverride          algebraic.Option[string]               `json:"proxy_override,omitzero"`
	Checksum               algebraic.Option[option.Checksum]      `json:"checksum,omitzero"`
	SelectFile             algebraic.Option[option.FileSelection] `json:"select_file,omitzero"`
	MaxConnectionPerServer int                                    `json:"max_connection_per_server"`
	Split                  int                                    `json:"split"`
	MinSplitSize           option.ByteSize                        `json:"min_split_size"`
	MaxDownloadLimit       option.ByteRate                        `json:"max_download_limit"`
	MaxUploadLimit         option.ByteRate                        `json:"max_upload_limit"`
	Header                 []string                               `json:"header"`
	UserAgent              string                                 `json:"user_agent"`
	Referer                string                                 `json:"referer"`
	SeedRatio              float64                                `json:"seed_ratio"`
	SeedTime               option.SeedTime                        `json:"seed_time"`
	MaxTries               int                                    `json:"max_tries"`
	RetryWait              algebraic.Duration                     `json:"retry_wait"`
	Timeout                algebraic.Duration                     `json:"timeout"`
	ConnectTimeout         algebraic.Duration                     `json:"connect_timeout"`
	LowestSpeedLimit       option.ByteRate                        `json:"lowest_speed_limit"`
	AutoFileRenaming       bool                                   `json:"auto_file_renaming"`
	AllowOverwrite         bool                                   `json:"allow_overwrite"`
	Continue               bool                                   `json:"continue"`
	CheckCertificate       bool                                   `json:"check_certificate"`
	SequentialDownload     bool                                   `json:"bt_sequential"`
}

func (e EffectiveTaskOptionsViewDTO) Redacted() EffectiveTaskOptionsViewDTO {
	out := e
	if out.Header != nil {
		out.Header = redact.HeaderSlice(slices.Clone(out.Header))
	}
	if p, ok := out.ProxyOverride.Get(); ok {
		out.ProxyOverride = algebraic.Some(redactProxyOverrideView(p))
	}
	out.Referer = redact.URL(out.Referer)
	return out
}

func redactProxyOverrideView(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.EqualFold(trimmed, "direct") {
		return "direct"
	}
	return redact.ProxyURL(raw)
}
