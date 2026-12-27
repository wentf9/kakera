package option

import (
	"fmt"
	"maps"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
)

const (
	DefaultMaxConnectionPerServer = 16
	DefaultSplit                  = 16
	DefaultMinSplitSize           = 2 * mib
	DefaultMaxConcurrentDownloads = 5
	DefaultUserAgent              = "Kakera/0.1.0"
	DefaultSeedRatio              = 1.0
	DefaultMaxTries               = 5
	DefaultRetryWait              = 5 * time.Second
	DefaultTimeout                = 60 * time.Second
	DefaultConnectTimeout         = 30 * time.Second
)

func BuiltinDefaults() GlobalOptionLayer {
	return GlobalOptionLayer{
		MaxConnectionPerServer:  algebraic.Some(DefaultMaxConnectionPerServer),
		Split:                   algebraic.Some(DefaultSplit),
		MinSplitSize:            algebraic.Some(ByteSize{n: DefaultMinSplitSize}),
		MaxDownloadLimit:        algebraic.Some(UnlimitedByteRate()),
		MaxOverallDownloadLimit: algebraic.Some(UnlimitedByteRate()),
		MaxUploadLimit:          algebraic.Some(UnlimitedByteRate()),
		MaxOverallUploadLimit:   algebraic.Some(UnlimitedByteRate()),
		MaxConcurrentDownloads:  algebraic.Some(DefaultMaxConcurrentDownloads),
		Header:                  algebraic.Some([]string{}),
		UserAgent:               algebraic.Some(DefaultUserAgent),
		SeedRatio:               algebraic.Some(DefaultSeedRatio),
		MaxTries:                algebraic.Some(DefaultMaxTries),
		RetryWait:               algebraic.Some(algebraic.FromStdDuration(DefaultRetryWait)),
		Timeout:                 algebraic.Some(algebraic.FromStdDuration(DefaultTimeout)),
		ConnectTimeout:          algebraic.Some(algebraic.FromStdDuration(DefaultConnectTimeout)),
		LowestSpeedLimit:        algebraic.Some(UnlimitedByteRate()),
		AutoFileRenaming:        algebraic.Some(true),
		AllowOverwrite:          algebraic.Some(false),
		Continue:                algebraic.Some(true),
		CheckCertificate:        algebraic.Some(true),
		SequentialDownload:      algebraic.Some(false),
	}
}

type EffectiveTaskOptions struct {
	Dir                    algebraic.Option[string]             `json:"dir,omitzero"`
	Out                    algebraic.Option[string]             `json:"out,omitzero"`
	TempDir                algebraic.Option[string]             `json:"temp-dir,omitzero"`
	MaxConnectionPerServer int                                  `json:"max-connection-per-server"`
	Split                  int                                  `json:"split"`
	MinSplitSize           ByteSize                             `json:"min-split-size"`
	MaxDownloadLimit       ByteRate                             `json:"max-download-limit"`
	MaxUploadLimit         ByteRate                             `json:"max-upload-limit"`
	Header                 []string                             `json:"header"`
	AllProxy               algebraic.Option[string]             `json:"all-proxy,omitzero"`
	UserAgent              string                               `json:"user-agent"`
	Referer                algebraic.Option[string]             `json:"referer,omitzero"`
	Checksum               algebraic.Option[Checksum]           `json:"checksum,omitzero"`
	SelectFile             algebraic.Option[FileSelection]      `json:"select-file,omitzero"`
	SeedRatio              float64                              `json:"seed-ratio"`
	SeedTime               algebraic.Option[algebraic.Duration] `json:"seed-time,omitzero"`
	MaxTries               int                                  `json:"max-tries"`
	RetryWait              algebraic.Duration                   `json:"retry-wait"`
	Timeout                algebraic.Duration                   `json:"timeout"`
	ConnectTimeout         algebraic.Duration                   `json:"connect-timeout"`
	LowestSpeedLimit       ByteRate                             `json:"lowest-speed-limit"`
	AutoFileRenaming       bool                                 `json:"auto-file-renaming"`
	AllowOverwrite         bool                                 `json:"allow-overwrite"`
	Continue               bool                                 `json:"continue"`
	CheckCertificate       bool                                 `json:"check-certificate"`
	SequentialDownload     bool                                 `json:"bt-sequential"`
	LegacyPassthrough      map[string]string                    `json:"legacy-passthrough"`
}

func (e EffectiveTaskOptions) Clone() EffectiveTaskOptions {
	out := e
	out.Header = cloneStrings(e.Header)
	out.LegacyPassthrough = maps.Clone(e.LegacyPassthrough)
	return out
}

func (e EffectiveTaskOptions) Redacted() EffectiveTaskOptions {
	out := e.Clone()
	if out.Header != nil {
		out.Header = redact.HeaderSlice(out.Header)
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

type EffectiveGlobalOptions struct {
	MaxOverallDownloadLimit ByteRate `json:"max-overall-download-limit"`
	MaxOverallUploadLimit   ByteRate `json:"max-overall-upload-limit"`
	MaxConcurrentDownloads  int      `json:"max-concurrent-downloads"`
}

func (e EffectiveGlobalOptions) Redacted() EffectiveGlobalOptions {
	return e
}

func ResolveEffectiveOptions(task, domain, globalDyn, envCli, yaml OptionLayer) (EffectiveTaskOptions, error) {
	return ResolveEffectiveOptionsWithCategory(task, CategoryOptionLayer{}, domain, globalDyn, envCli, yaml)
}

func ResolveEffectiveOptionsWithCategory(task, category, domain, globalDyn, envCli, yaml OptionLayer) (EffectiveTaskOptions, error) {
	if err := validateLayersWithCategory(task, category, domain, globalDyn, envCli, yaml); err != nil {
		return EffectiveTaskOptions{}, err
	}
	layers := []OptionLayer{task, category, domain, envCli, globalDyn, yaml, BuiltinDefaults()}
	header, _ := fold(layers, func(l OptionLayer) algebraic.Option[[]string] { return l.Header }).Get()
	return EffectiveTaskOptions{
		Dir:                    fold(layers, func(l OptionLayer) algebraic.Option[string] { return l.Dir }).ToOption(),
		Out:                    fold(layers, func(l OptionLayer) algebraic.Option[string] { return l.Out }).ToOption(),
		TempDir:                fold(layers, func(l OptionLayer) algebraic.Option[string] { return l.TempDir }).ToOption(),
		MaxConnectionPerServer: mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[int] { return l.MaxConnectionPerServer }),
		Split:                  mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[int] { return l.Split }),
		MinSplitSize:           mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[ByteSize] { return l.MinSplitSize }),
		MaxDownloadLimit:       mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[ByteRate] { return l.MaxDownloadLimit }),
		MaxUploadLimit:         mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[ByteRate] { return l.MaxUploadLimit }),
		Header:                 cloneStrings(header),
		AllProxy:               fold(layers, func(l OptionLayer) algebraic.Option[string] { return l.AllProxy }).ToOption(),
		UserAgent:              mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[string] { return l.UserAgent }),
		Referer:                fold(layers, func(l OptionLayer) algebraic.Option[string] { return l.Referer }).ToOption(),
		Checksum:               fold(layers, func(l OptionLayer) algebraic.Option[Checksum] { return l.Checksum }).ToOption(),
		SelectFile:             fold(layers, func(l OptionLayer) algebraic.Option[FileSelection] { return l.SelectFile }).ToOption(),
		SeedRatio:              mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[float64] { return l.SeedRatio }),
		SeedTime:               fold(layers, func(l OptionLayer) algebraic.Option[algebraic.Duration] { return l.SeedTime }).ToOption(),
		MaxTries:               mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[int] { return l.MaxTries }),
		RetryWait:              mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[algebraic.Duration] { return l.RetryWait }),
		Timeout:                mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[algebraic.Duration] { return l.Timeout }),
		ConnectTimeout:         mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[algebraic.Duration] { return l.ConnectTimeout }),
		LowestSpeedLimit:       mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[ByteRate] { return l.LowestSpeedLimit }),
		AutoFileRenaming:       mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[bool] { return l.AutoFileRenaming }),
		AllowOverwrite:         mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[bool] { return l.AllowOverwrite }),
		Continue:               mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[bool] { return l.Continue }),
		CheckCertificate:       mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[bool] { return l.CheckCertificate }),
		SequentialDownload:     mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[bool] { return l.SequentialDownload }),
		LegacyPassthrough:      mergePassthrough(layers),
	}, nil
}

func ResolveEffectiveGlobalOptions(globalDyn, envCli, yaml GlobalOptionLayer) (EffectiveGlobalOptions, error) {
	for _, nl := range []namedLayer{{"global-dynamic", globalDyn}, {"env-cli", envCli}, {"yaml", yaml}} {
		if err := nl.layer.ValidateGlobalScope(); err != nil {
			return EffectiveGlobalOptions{}, fmt.Errorf("%s layer: %w", nl.name, err)
		}
	}
	layers := []OptionLayer{envCli, globalDyn, yaml, BuiltinDefaults()}
	return EffectiveGlobalOptions{
		MaxOverallDownloadLimit: mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[ByteRate] { return l.MaxOverallDownloadLimit }),
		MaxOverallUploadLimit:   mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[ByteRate] { return l.MaxOverallUploadLimit }),
		MaxConcurrentDownloads:  mustFoldDefault(layers, func(l OptionLayer) algebraic.Option[int] { return l.MaxConcurrentDownloads }),
	}, nil
}

type namedLayer struct {
	name  string
	layer OptionLayer
}

func validateLayersWithCategory(task, category, domain, globalDyn, envCli, yaml OptionLayer) error {
	if err := task.ValidateTaskScope(); err != nil {
		return fmt.Errorf("task layer: %w", err)
	}
	if err := category.ValidateCategoryScope(); err != nil {
		return fmt.Errorf("category layer: %w", err)
	}
	if err := domain.ValidateTaskScope(); err != nil {
		return fmt.Errorf("domain layer: %w", err)
	}
	for _, nl := range []namedLayer{{"global-dynamic", globalDyn}, {"env-cli", envCli}, {"yaml", yaml}} {
		if err := nl.layer.ValidateGlobalScope(); err != nil {
			return fmt.Errorf("%s layer: %w", nl.name, err)
		}
	}
	return nil
}

func fold[T any](layers []OptionLayer, get func(OptionLayer) algebraic.Option[T]) algebraic.FirstWins[T] {
	acc := algebraic.UnsetFirstWins[T]()
	for _, l := range layers {
		acc = acc.Combine(algebraic.FirstWinsFromOption(get(l)))
	}
	return acc
}

func mustFoldDefault[T any](layers []OptionLayer, get func(OptionLayer) algebraic.Option[T]) T {
	v, ok := fold(layers, get).Get()
	if !ok {
		panic("option: missing builtin default")
	}
	return v
}

func mergePassthrough(layers []OptionLayer) map[string]string {
	out := make(map[string]string)
	for i := len(layers) - 1; i >= 0; i-- {
		maps.Copy(out, layers[i].LegacyPassthrough)
	}
	return out
}
