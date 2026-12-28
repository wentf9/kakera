package api

import (
	"errors"
	"fmt"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/engine"
)

// TaskOptionsViewDTO is the read-side wire projection of option.TaskOptions.
// ProxyOverride is carried as an optional redacted string so credentialed proxy
// URLs serialized as "http://[REDACTED]@host:port" unmarshal cleanly on Go clients
// while write requests keep strict option.ProxyOverride validation.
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

// EffectiveTaskOptionsViewDTO is the read-side wire projection of option.EffectiveTaskOptions.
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

// CategoryOptionsViewDTO is the read-side wire projection of option.CategoryOptions.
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

func wrapOptionErr(err error) error {
	if errors.Is(err, option.ErrInvalidChecksum) {
		return fmt.Errorf("%w: %w", engine.ErrInvalidChecksum, err)
	}
	return fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
}

func validateTaskOptions(opts *option.TaskOptions) error {
	if h, ok := opts.Header.Get(); ok && h == nil {
		opts.Header = algebraic.Some([]string{})
	}
	if err := opts.Validate(); err != nil {
		return wrapOptionErr(err)
	}
	return nil
}

func validateTaskOptionsPatch(patch *option.TaskOptionsPatch) error {
	if patch.IsEmpty() {
		return fmt.Errorf("%w: at least one option patch field must be provided", ErrBadRequest)
	}
	if h, ok := patch.Header.Get(); ok && h == nil {
		patch.Header = algebraic.SetPatch([]string{})
	}
	if err := patch.Validate(); err != nil {
		return wrapOptionErr(err)
	}
	return nil
}

func validateCategoryOptions(opts *option.CategoryOptions) error {
	if h, ok := opts.Header.Get(); ok && h == nil {
		opts.Header = algebraic.Some([]string{})
	}
	if err := opts.Validate(); err != nil {
		return wrapOptionErr(err)
	}
	return nil
}

func validateCategoryOptionsPatch(patch *option.CategoryOptionsPatch) error {
	if patch.IsEmpty() {
		return fmt.Errorf("%w: at least one category option patch field must be provided", ErrBadRequest)
	}
	if h, ok := patch.Header.Get(); ok && h == nil {
		patch.Header = algebraic.SetPatch([]string{})
	}
	if err := patch.Validate(); err != nil {
		return wrapOptionErr(err)
	}
	return nil
}

func buildTaskOptionsResponse(eff option.EffectiveTaskOptions, overrides option.TaskOptions) TaskOptionsResponse {
	return TaskOptionsResponse{
		Effective: mapEffectiveTaskOptionsToView(eff),
		Overrides: mapTaskOptionsToView(overrides),
	}
}

func mapProxyOverrideToView(opt algebraic.Option[option.ProxyOverride]) algebraic.Option[string] {
	p, ok := opt.Get()
	if !ok || !p.IsValid() {
		return algebraic.None[string]()
	}
	return algebraic.Some(p.String())
}

func normalizeOptionHeaders(opt algebraic.Option[[]string]) algebraic.Option[[]string] {
	if h, ok := opt.Get(); ok && h == nil {
		return algebraic.Some([]string{})
	}
	return opt
}

func mapEffectiveTaskOptionsToView(eff option.EffectiveTaskOptions) EffectiveTaskOptionsViewDTO {
	safe := eff.Redacted()
	hdrs := safe.Header
	if hdrs == nil {
		hdrs = []string{}
	}
	return EffectiveTaskOptionsViewDTO{
		Dir:                    safe.Dir,
		Out:                    safe.Out,
		TempDir:                safe.TempDir,
		ProxyOverride:          mapProxyOverrideToView(safe.ProxyOverride),
		Checksum:               safe.Checksum,
		SelectFile:             safe.SelectFile,
		MaxConnectionPerServer: safe.MaxConnectionPerServer,
		Split:                  safe.Split,
		MinSplitSize:           safe.MinSplitSize,
		MaxDownloadLimit:       safe.MaxDownloadLimit,
		MaxUploadLimit:         safe.MaxUploadLimit,
		Header:                 hdrs,
		UserAgent:              safe.UserAgent,
		Referer:                safe.Referer,
		SeedRatio:              safe.SeedRatio,
		SeedTime:               safe.SeedTime,
		MaxTries:               safe.MaxTries,
		RetryWait:              safe.RetryWait,
		Timeout:                safe.Timeout,
		ConnectTimeout:         safe.ConnectTimeout,
		LowestSpeedLimit:       safe.LowestSpeedLimit,
		AutoFileRenaming:       safe.AutoFileRenaming,
		AllowOverwrite:         safe.AllowOverwrite,
		Continue:               safe.Continue,
		CheckCertificate:       safe.CheckCertificate,
		SequentialDownload:     safe.SequentialDownload,
	}
}

func mapTaskOptionsToView(opts option.TaskOptions) TaskOptionsViewDTO {
	safe := opts.Redacted()
	return TaskOptionsViewDTO{
		Dir:                    safe.Dir,
		Out:                    safe.Out,
		TempDir:                safe.TempDir,
		ProxyOverride:          mapProxyOverrideToView(safe.ProxyOverride),
		Checksum:               safe.Checksum,
		SelectFile:             safe.SelectFile,
		MaxConnectionPerServer: safe.MaxConnectionPerServer,
		Split:                  safe.Split,
		MinSplitSize:           safe.MinSplitSize,
		MaxDownloadLimit:       safe.MaxDownloadLimit,
		MaxUploadLimit:         safe.MaxUploadLimit,
		Header:                 normalizeOptionHeaders(safe.Header),
		UserAgent:              safe.UserAgent,
		Referer:                safe.Referer,
		SeedRatio:              safe.SeedRatio,
		SeedTime:               safe.SeedTime,
		MaxTries:               safe.MaxTries,
		RetryWait:              safe.RetryWait,
		Timeout:                safe.Timeout,
		ConnectTimeout:         safe.ConnectTimeout,
		LowestSpeedLimit:       safe.LowestSpeedLimit,
		AutoFileRenaming:       safe.AutoFileRenaming,
		AllowOverwrite:         safe.AllowOverwrite,
		Continue:               safe.Continue,
		CheckCertificate:       safe.CheckCertificate,
		SequentialDownload:     safe.SequentialDownload,
	}
}

func mapCategoryOptionsToView(opts option.CategoryOptions) CategoryOptionsViewDTO {
	safe := opts.Redacted()
	return CategoryOptionsViewDTO{
		Dir:                    safe.Dir,
		TempDir:                safe.TempDir,
		ProxyOverride:          mapProxyOverrideToView(safe.ProxyOverride),
		MaxConnectionPerServer: safe.MaxConnectionPerServer,
		Split:                  safe.Split,
		MinSplitSize:           safe.MinSplitSize,
		MaxDownloadLimit:       safe.MaxDownloadLimit,
		MaxUploadLimit:         safe.MaxUploadLimit,
		Header:                 normalizeOptionHeaders(safe.Header),
		UserAgent:              safe.UserAgent,
		Referer:                safe.Referer,
		SeedRatio:              safe.SeedRatio,
		SeedTime:               safe.SeedTime,
		MaxTries:               safe.MaxTries,
		RetryWait:              safe.RetryWait,
		Timeout:                safe.Timeout,
		ConnectTimeout:         safe.ConnectTimeout,
		LowestSpeedLimit:       safe.LowestSpeedLimit,
		AutoFileRenaming:       safe.AutoFileRenaming,
		AllowOverwrite:         safe.AllowOverwrite,
		Continue:               safe.Continue,
		CheckCertificate:       safe.CheckCertificate,
		SequentialDownload:     safe.SequentialDownload,
	}
}
