package config

import (
	"fmt"
	"maps"
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
)

func YAMLToOptionLayer(d YAMLDownloadConfig) (option.OptionLayer, error) {
	layer := option.OptionLayer{
		Dir:                     algebraic.OptionFromPtr(d.Dir),
		Out:                     algebraic.OptionFromPtr(d.Out),
		TempDir:                 algebraic.OptionFromPtr(d.TempDir),
		MaxConnectionPerServer:  algebraic.OptionFromPtr(d.MaxConnectionPerServer),
		Split:                   algebraic.OptionFromPtr(d.Split),
		MinSplitSize:            algebraic.OptionFromPtr(d.MinSplitSize),
		MaxDownloadLimit:        algebraic.OptionFromPtr(d.MaxDownloadLimit),
		MaxOverallDownloadLimit: algebraic.OptionFromPtr(d.MaxOverallDownloadLimit),
		MaxUploadLimit:          algebraic.OptionFromPtr(d.MaxUploadLimit),
		MaxOverallUploadLimit:   algebraic.OptionFromPtr(d.MaxOverallUploadLimit),
		MaxConcurrentDownloads:  algebraic.OptionFromPtr(d.MaxConcurrentDownloads),
		Header:                  headerFromPtr(d.Header),
		AllProxy:                algebraic.OptionFromPtr(d.AllProxy),
		UserAgent:               algebraic.OptionFromPtr(d.UserAgent),
		Referer:                 algebraic.OptionFromPtr(d.Referer),
		Checksum:                algebraic.OptionFromPtr(d.Checksum),
		SelectFile:              algebraic.OptionFromPtr(d.SelectFile),
		SeedRatio:               algebraic.OptionFromPtr(d.SeedRatio),
		SeedTime:                algebraic.OptionFromPtr(d.SeedTime),
		MaxTries:                algebraic.OptionFromPtr(d.MaxTries),
		RetryWait:               algebraic.OptionFromPtr(d.RetryWait),
		Timeout:                 algebraic.OptionFromPtr(d.Timeout),
		ConnectTimeout:          algebraic.OptionFromPtr(d.ConnectTimeout),
		LowestSpeedLimit:        algebraic.OptionFromPtr(d.LowestSpeedLimit),
		AutoFileRenaming:        algebraic.OptionFromPtr(d.AutoFileRenaming),
		AllowOverwrite:          algebraic.OptionFromPtr(d.AllowOverwrite),
		Continue:                algebraic.OptionFromPtr(d.Continue),
		CheckCertificate:        algebraic.OptionFromPtr(d.CheckCertificate),
		SequentialDownload:      algebraic.OptionFromPtr(d.BTSequential),
		LegacyPassthrough:       cloneNonEmptyMap(d.LegacyPassthrough),
	}
	if err := layer.Validate(); err != nil {
		return option.OptionLayer{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return layer, nil
}

func OptionLayerToYAML(l option.OptionLayer) (YAMLDownloadConfig, error) {
	if err := l.Validate(); err != nil {
		return YAMLDownloadConfig{}, fmt.Errorf("%w: %w", ErrInvalidConfig, err)
	}
	return YAMLDownloadConfig{
		Dir:                     ptrFromOption(l.Dir),
		Out:                     ptrFromOption(l.Out),
		TempDir:                 ptrFromOption(l.TempDir),
		MaxConnectionPerServer:  ptrFromOption(l.MaxConnectionPerServer),
		Split:                   ptrFromOption(l.Split),
		MinSplitSize:            ptrFromOption(l.MinSplitSize),
		MaxDownloadLimit:        ptrFromOption(l.MaxDownloadLimit),
		MaxOverallDownloadLimit: ptrFromOption(l.MaxOverallDownloadLimit),
		MaxUploadLimit:          ptrFromOption(l.MaxUploadLimit),
		MaxOverallUploadLimit:   ptrFromOption(l.MaxOverallUploadLimit),
		MaxConcurrentDownloads:  ptrFromOption(l.MaxConcurrentDownloads),
		Header:                  headerToPtr(l.Header),
		AllProxy:                ptrFromOption(l.AllProxy),
		UserAgent:               ptrFromOption(l.UserAgent),
		Referer:                 ptrFromOption(l.Referer),
		Checksum:                ptrFromOption(l.Checksum),
		SelectFile:              ptrFromOption(l.SelectFile),
		SeedRatio:               ptrFromOption(l.SeedRatio),
		SeedTime:                ptrFromOption(l.SeedTime),
		MaxTries:                ptrFromOption(l.MaxTries),
		RetryWait:               ptrFromOption(l.RetryWait),
		Timeout:                 ptrFromOption(l.Timeout),
		ConnectTimeout:          ptrFromOption(l.ConnectTimeout),
		LowestSpeedLimit:        ptrFromOption(l.LowestSpeedLimit),
		AutoFileRenaming:        ptrFromOption(l.AutoFileRenaming),
		AllowOverwrite:          ptrFromOption(l.AllowOverwrite),
		Continue:                ptrFromOption(l.Continue),
		CheckCertificate:        ptrFromOption(l.CheckCertificate),
		BTSequential:            ptrFromOption(l.SequentialDownload),
		LegacyPassthrough:       cloneNonEmptyMap(l.LegacyPassthrough),
	}, nil
}

func ptrFromOption[T any](opt algebraic.Option[T]) *T {
	v, ok := opt.Get()
	if !ok {
		return nil
	}
	return &v
}

func headerFromPtr(p *[]string) algebraic.Option[[]string] {
	if p == nil {
		return algebraic.None[[]string]()
	}
	if *p == nil {
		return algebraic.Some([]string{})
	}
	return algebraic.Some(slices.Clone(*p))
}

func headerToPtr(opt algebraic.Option[[]string]) *[]string {
	v, ok := opt.Get()
	if !ok {
		return nil
	}
	cp := slices.Clone(v)
	if cp == nil {
		cp = []string{}
	}
	return &cp
}

func cloneNonEmptyMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return maps.Clone(m)
}

func (d YAMLDownloadConfig) IsZero() bool {
	return d.Dir == nil && d.Out == nil && d.TempDir == nil &&
		d.MaxConnectionPerServer == nil && d.Split == nil && d.MinSplitSize == nil &&
		d.MaxDownloadLimit == nil && d.MaxOverallDownloadLimit == nil &&
		d.MaxUploadLimit == nil && d.MaxOverallUploadLimit == nil &&
		d.MaxConcurrentDownloads == nil && d.Header == nil && d.AllProxy == nil &&
		d.UserAgent == nil && d.Referer == nil && d.Checksum == nil && d.SelectFile == nil &&
		d.SeedRatio == nil && d.SeedTime == nil && d.MaxTries == nil && d.RetryWait == nil &&
		d.Timeout == nil && d.ConnectTimeout == nil && d.LowestSpeedLimit == nil &&
		d.AutoFileRenaming == nil && d.AllowOverwrite == nil && d.Continue == nil &&
		d.CheckCertificate == nil && d.BTSequential == nil && len(d.LegacyPassthrough) == 0
}

type yamlDownloadMarshalWire struct {
	Dir                     *string               `yaml:"dir,omitempty"`
	Out                     *string               `yaml:"out,omitempty"`
	TempDir                 *string               `yaml:"temp_dir,omitempty"`
	MaxConnectionPerServer  *int                  `yaml:"max_connection_per_server,omitempty"`
	Split                   *int                  `yaml:"split,omitempty"`
	MinSplitSize            *option.ByteSize      `yaml:"min_split_size,omitempty"`
	MaxDownloadLimit        *option.ByteRate      `yaml:"max_download_limit,omitempty"`
	MaxOverallDownloadLimit *option.ByteRate      `yaml:"max_overall_download_limit,omitempty"`
	MaxUploadLimit          *option.ByteRate      `yaml:"max_upload_limit,omitempty"`
	MaxOverallUploadLimit   *option.ByteRate      `yaml:"max_overall_upload_limit,omitempty"`
	MaxConcurrentDownloads  *int                  `yaml:"max_concurrent_downloads,omitempty"`
	Header                  *[]string             `yaml:"header,omitempty"`
	AllProxy                *string               `yaml:"all_proxy,omitempty"`
	UserAgent               *string               `yaml:"user_agent,omitempty"`
	Referer                 *string               `yaml:"referer,omitempty"`
	Checksum                *option.Checksum      `yaml:"checksum,omitempty"`
	SelectFile              *option.FileSelection `yaml:"select_file,omitempty"`
	SeedRatio               *float64              `yaml:"seed_ratio,omitempty"`
	SeedTime                *string               `yaml:"seed_time,omitempty"`
	MaxTries                *int                  `yaml:"max_tries,omitempty"`
	RetryWait               *string               `yaml:"retry_wait,omitempty"`
	Timeout                 *string               `yaml:"timeout,omitempty"`
	ConnectTimeout          *string               `yaml:"connect_timeout,omitempty"`
	LowestSpeedLimit        *option.ByteRate      `yaml:"lowest_speed_limit,omitempty"`
	AutoFileRenaming        *bool                 `yaml:"auto_file_renaming,omitempty"`
	AllowOverwrite          *bool                 `yaml:"allow_overwrite,omitempty"`
	Continue                *bool                 `yaml:"continue,omitempty"`
	CheckCertificate        *bool                 `yaml:"check_certificate,omitempty"`
	BTSequential            *bool                 `yaml:"bt_sequential,omitempty"`
	LegacyPassthrough       map[string]string     `yaml:"legacy_passthrough,omitempty"`
}

// MarshalYAML converts duration pointers to *string because yaml/v3's omitempty invokes algebraic.Duration.IsZero through non-nil pointers and would silently drop explicit 0s values.
func (d YAMLDownloadConfig) MarshalYAML() (any, error) {
	return yamlDownloadMarshalWire{
		Dir:                     d.Dir,
		Out:                     d.Out,
		TempDir:                 d.TempDir,
		MaxConnectionPerServer:  d.MaxConnectionPerServer,
		Split:                   d.Split,
		MinSplitSize:            d.MinSplitSize,
		MaxDownloadLimit:        d.MaxDownloadLimit,
		MaxOverallDownloadLimit: d.MaxOverallDownloadLimit,
		MaxUploadLimit:          d.MaxUploadLimit,
		MaxOverallUploadLimit:   d.MaxOverallUploadLimit,
		MaxConcurrentDownloads:  d.MaxConcurrentDownloads,
		Header:                  d.Header,
		AllProxy:                d.AllProxy,
		UserAgent:               d.UserAgent,
		Referer:                 d.Referer,
		Checksum:                d.Checksum,
		SelectFile:              d.SelectFile,
		SeedRatio:               d.SeedRatio,
		SeedTime:                durationPtrToText(d.SeedTime),
		MaxTries:                d.MaxTries,
		RetryWait:               durationPtrToText(d.RetryWait),
		Timeout:                 durationPtrToText(d.Timeout),
		ConnectTimeout:          durationPtrToText(d.ConnectTimeout),
		LowestSpeedLimit:        d.LowestSpeedLimit,
		AutoFileRenaming:        d.AutoFileRenaming,
		AllowOverwrite:          d.AllowOverwrite,
		Continue:                d.Continue,
		CheckCertificate:        d.CheckCertificate,
		BTSequential:            d.BTSequential,
		LegacyPassthrough:       d.LegacyPassthrough,
	}, nil
}

func durationPtrToText(d *algebraic.Duration) *string {
	if d == nil {
		return nil
	}
	s := d.String()
	return &s
}
