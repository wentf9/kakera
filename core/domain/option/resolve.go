package option

import (
	"fmt"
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

func DefaultGlobalOptions() GlobalOptions {
	return GlobalOptions{
		MaxOverallDownloadLimit: UnlimitedByteRate(),
		MaxOverallUploadLimit:   UnlimitedByteRate(),
		MaxConcurrentDownloads:  DefaultMaxConcurrentDownloads,
		MaxConnectionPerServer:  DefaultMaxConnectionPerServer,
		Split:                   DefaultSplit,
		MinSplitSize:            ByteSize{n: DefaultMinSplitSize},
		MaxDownloadLimit:        UnlimitedByteRate(),
		MaxUploadLimit:          UnlimitedByteRate(),
		Header:                  []string{},
		UserAgent:               DefaultUserAgent,
		Referer:                 "",
		SeedRatio:               DefaultSeedRatio,
		SeedTime:                SeedTimeUnlimited(),
		MaxTries:                DefaultMaxTries,
		RetryWait:               algebraic.FromStdDuration(DefaultRetryWait),
		Timeout:                 algebraic.FromStdDuration(DefaultTimeout),
		ConnectTimeout:          algebraic.FromStdDuration(DefaultConnectTimeout),
		LowestSpeedLimit:        UnlimitedByteRate(),
		AutoFileRenaming:        true,
		AllowOverwrite:          false,
		Continue:                true,
		CheckCertificate:        true,
		SequentialDownload:      false,
	}
}

type EffectiveTaskOptions struct {
	Dir                    algebraic.Option[string]        `json:"dir,omitzero"`
	Out                    algebraic.Option[string]        `json:"out,omitzero"`
	TempDir                algebraic.Option[string]        `json:"temp_dir,omitzero"`
	ProxyOverride          algebraic.Option[ProxyOverride] `json:"proxy_override,omitzero"`
	Checksum               algebraic.Option[Checksum]      `json:"checksum,omitzero"`
	SelectFile             algebraic.Option[FileSelection] `json:"select_file,omitzero"`
	MaxConnectionPerServer int                             `json:"max_connection_per_server"`
	Split                  int                             `json:"split"`
	MinSplitSize           ByteSize                        `json:"min_split_size"`
	MaxDownloadLimit       ByteRate                        `json:"max_download_limit"`
	MaxUploadLimit         ByteRate                        `json:"max_upload_limit"`
	Header                 []string                        `json:"header"`
	UserAgent              string                          `json:"user_agent"`
	Referer                string                          `json:"referer"`
	SeedRatio              float64                         `json:"seed_ratio"`
	SeedTime               SeedTime                        `json:"seed_time"`
	MaxTries               int                             `json:"max_tries"`
	RetryWait              algebraic.Duration              `json:"retry_wait"`
	Timeout                algebraic.Duration              `json:"timeout"`
	ConnectTimeout         algebraic.Duration              `json:"connect_timeout"`
	LowestSpeedLimit       ByteRate                        `json:"lowest_speed_limit"`
	AutoFileRenaming       bool                            `json:"auto_file_renaming"`
	AllowOverwrite         bool                            `json:"allow_overwrite"`
	Continue               bool                            `json:"continue"`
	CheckCertificate       bool                            `json:"check_certificate"`
	SequentialDownload     bool                            `json:"bt_sequential"`
}

func (e EffectiveTaskOptions) Clone() EffectiveTaskOptions {
	out := e
	out.Header = cloneStrings(e.Header)
	return out
}

func (e EffectiveTaskOptions) Redacted() EffectiveTaskOptions {
	out := e.Clone()
	if out.Header != nil {
		out.Header = redact.HeaderSlice(out.Header)
	}
	out.ProxyOverride = redactOptionProxy(out.ProxyOverride)
	out.Referer = redact.URL(out.Referer)
	return out
}

func Resolve(
	task TaskOptions,
	category CategoryOptions,
	domain DomainOptions,
	global GlobalOptions,
) (EffectiveTaskOptions, error) {
	if err := task.Validate(); err != nil {
		return EffectiveTaskOptions{}, fmt.Errorf("task options: %w", err)
	}
	if err := category.Validate(); err != nil {
		return EffectiveTaskOptions{}, fmt.Errorf("category options: %w", err)
	}
	if err := domain.Validate(); err != nil {
		return EffectiveTaskOptions{}, fmt.Errorf("domain options: %w", err)
	}
	if err := global.Validate(); err != nil {
		return EffectiveTaskOptions{}, fmt.Errorf("global options: %w", err)
	}
	return EffectiveTaskOptions{
		Dir:                    resolve3(task.Dir, category.Dir, domain.Dir),
		Out:                    task.Out,
		TempDir:                resolve3(task.TempDir, category.TempDir, domain.TempDir),
		ProxyOverride:          resolve3(task.ProxyOverride, category.ProxyOverride, domain.ProxyOverride),
		Checksum:               task.Checksum,
		SelectFile:             task.SelectFile,
		MaxConnectionPerServer: resolve4(task.MaxConnectionPerServer, category.MaxConnectionPerServer, domain.MaxConnectionPerServer, global.MaxConnectionPerServer),
		Split:                  resolve4(task.Split, category.Split, domain.Split, global.Split),
		MinSplitSize:           resolve4(task.MinSplitSize, category.MinSplitSize, domain.MinSplitSize, global.MinSplitSize),
		MaxDownloadLimit:       resolve4(task.MaxDownloadLimit, category.MaxDownloadLimit, domain.MaxDownloadLimit, global.MaxDownloadLimit),
		MaxUploadLimit:         resolve4(task.MaxUploadLimit, category.MaxUploadLimit, domain.MaxUploadLimit, global.MaxUploadLimit),
		Header:                 cloneNonNilStrings(resolve4(task.Header, category.Header, domain.Header, global.Header)),
		UserAgent:              resolve4(task.UserAgent, category.UserAgent, domain.UserAgent, global.UserAgent),
		Referer:                resolve4(task.Referer, category.Referer, domain.Referer, global.Referer),
		SeedRatio:              resolve4(task.SeedRatio, category.SeedRatio, domain.SeedRatio, global.SeedRatio),
		SeedTime:               resolve4(task.SeedTime, category.SeedTime, domain.SeedTime, global.SeedTime),
		MaxTries:               resolve4(task.MaxTries, category.MaxTries, domain.MaxTries, global.MaxTries),
		RetryWait:              resolve4(task.RetryWait, category.RetryWait, domain.RetryWait, global.RetryWait),
		Timeout:                resolve4(task.Timeout, category.Timeout, domain.Timeout, global.Timeout),
		ConnectTimeout:         resolve4(task.ConnectTimeout, category.ConnectTimeout, domain.ConnectTimeout, global.ConnectTimeout),
		LowestSpeedLimit:       resolve4(task.LowestSpeedLimit, category.LowestSpeedLimit, domain.LowestSpeedLimit, global.LowestSpeedLimit),
		AutoFileRenaming:       resolve4(task.AutoFileRenaming, category.AutoFileRenaming, domain.AutoFileRenaming, global.AutoFileRenaming),
		AllowOverwrite:         resolve4(task.AllowOverwrite, category.AllowOverwrite, domain.AllowOverwrite, global.AllowOverwrite),
		Continue:               resolve4(task.Continue, category.Continue, domain.Continue, global.Continue),
		CheckCertificate:       resolve4(task.CheckCertificate, category.CheckCertificate, domain.CheckCertificate, global.CheckCertificate),
		SequentialDownload:     resolve4(task.SequentialDownload, category.SequentialDownload, domain.SequentialDownload, global.SequentialDownload),
	}, nil
}

func resolve3[T any](task, category, domain algebraic.Option[T]) algebraic.Option[T] {
	return task.Or(category).Or(domain)
}

func resolve4[T any](task, category, domain algebraic.Option[T], global T) T {
	return task.Or(category).Or(domain).OrElse(global)
}
