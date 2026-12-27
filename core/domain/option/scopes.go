package option

import (
	"slices"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
)

const (
	KeyDir                     = "dir"
	KeyOut                     = "out"
	KeyTempDir                 = "temp_dir"
	KeyMaxConnectionPerServer  = "max_connection_per_server"
	KeySplit                   = "split"
	KeyMinSplitSize            = "min_split_size"
	KeyMaxDownloadLimit        = "max_download_limit"
	KeyMaxOverallDownloadLimit = "max_overall_download_limit"
	KeyMaxUploadLimit          = "max_upload_limit"
	KeyMaxOverallUploadLimit   = "max_overall_upload_limit"
	KeyMaxConcurrentDownloads  = "max_concurrent_downloads"
	KeyHeader                  = "header"
	KeyProxyOverride           = "proxy_override"
	KeyUserAgent               = "user_agent"
	KeyReferer                 = "referer"
	KeyChecksum                = "checksum"
	KeySelectFile              = "select_file"
	KeySeedRatio               = "seed_ratio"
	KeySeedTime                = "seed_time"
	KeyMaxTries                = "max_tries"
	KeyRetryWait               = "retry_wait"
	KeyTimeout                 = "timeout"
	KeyConnectTimeout          = "connect_timeout"
	KeyLowestSpeedLimit        = "lowest_speed_limit"
	KeyAutoFileRenaming        = "auto_file_renaming"
	KeyAllowOverwrite          = "allow_overwrite"
	KeyContinue                = "continue"
	KeyCheckCertificate        = "check_certificate"
	KeySequentialDownload      = "bt_sequential"
)

func GlobalKeys() []string {
	return []string{
		KeyMaxOverallDownloadLimit, KeyMaxOverallUploadLimit, KeyMaxConcurrentDownloads,
		KeyMaxConnectionPerServer, KeySplit, KeyMinSplitSize,
		KeyMaxDownloadLimit, KeyMaxUploadLimit,
		KeyHeader, KeyUserAgent, KeyReferer,
		KeySeedRatio, KeySeedTime,
		KeyMaxTries, KeyRetryWait, KeyTimeout, KeyConnectTimeout,
		KeyLowestSpeedLimit, KeyAutoFileRenaming, KeyAllowOverwrite,
		KeyContinue, KeyCheckCertificate, KeySequentialDownload,
	}
}

func CategoryKeys() []string {
	return []string{
		KeyDir, KeyTempDir, KeyProxyOverride,
		KeyMaxConnectionPerServer, KeySplit, KeyMinSplitSize,
		KeyMaxDownloadLimit, KeyMaxUploadLimit,
		KeyHeader, KeyUserAgent, KeyReferer,
		KeySeedRatio, KeySeedTime,
		KeyMaxTries, KeyRetryWait, KeyTimeout, KeyConnectTimeout,
		KeyLowestSpeedLimit, KeyAutoFileRenaming, KeyAllowOverwrite,
		KeyContinue, KeyCheckCertificate, KeySequentialDownload,
	}
}

func TaskKeys() []string {
	return []string{
		KeyDir, KeyOut, KeyTempDir, KeyProxyOverride, KeyChecksum, KeySelectFile,
		KeyMaxConnectionPerServer, KeySplit, KeyMinSplitSize,
		KeyMaxDownloadLimit, KeyMaxUploadLimit,
		KeyHeader, KeyUserAgent, KeyReferer,
		KeySeedRatio, KeySeedTime,
		KeyMaxTries, KeyRetryWait, KeyTimeout, KeyConnectTimeout,
		KeyLowestSpeedLimit, KeyAutoFileRenaming, KeyAllowOverwrite,
		KeyContinue, KeyCheckCertificate, KeySequentialDownload,
	}
}

type GlobalOptions struct {
	MaxOverallDownloadLimit ByteRate           `json:"max_overall_download_limit"`
	MaxOverallUploadLimit   ByteRate           `json:"max_overall_upload_limit"`
	MaxConcurrentDownloads  int                `json:"max_concurrent_downloads"`
	MaxConnectionPerServer  int                `json:"max_connection_per_server"`
	Split                   int                `json:"split"`
	MinSplitSize            ByteSize           `json:"min_split_size"`
	MaxDownloadLimit        ByteRate           `json:"max_download_limit"`
	MaxUploadLimit          ByteRate           `json:"max_upload_limit"`
	Header                  []string           `json:"header"`
	UserAgent               string             `json:"user_agent"`
	Referer                 string             `json:"referer"`
	SeedRatio               float64            `json:"seed_ratio"`
	SeedTime                SeedTime           `json:"seed_time"`
	MaxTries                int                `json:"max_tries"`
	RetryWait               algebraic.Duration `json:"retry_wait"`
	Timeout                 algebraic.Duration `json:"timeout"`
	ConnectTimeout          algebraic.Duration `json:"connect_timeout"`
	LowestSpeedLimit        ByteRate           `json:"lowest_speed_limit"`
	AutoFileRenaming        bool               `json:"auto_file_renaming"`
	AllowOverwrite          bool               `json:"allow_overwrite"`
	Continue                bool               `json:"continue"`
	CheckCertificate        bool               `json:"check_certificate"`
	SequentialDownload      bool               `json:"bt_sequential"`
}

func (g GlobalOptions) Clone() GlobalOptions {
	out := g
	out.Header = cloneStrings(g.Header)
	return out
}

func (g GlobalOptions) Redacted() GlobalOptions {
	out := g.Clone()
	if out.Header != nil {
		out.Header = redact.HeaderSlice(out.Header)
	}
	out.Referer = redact.URL(out.Referer)
	return out
}

func (g GlobalOptions) Equal(other GlobalOptions) bool {
	return len(g.DiffKeys(other)) == 0
}

func (g GlobalOptions) DiffKeys(other GlobalOptions) []string {
	return collectMarkedKeys([]keyFlag{
		{KeyMaxOverallDownloadLimit, !g.MaxOverallDownloadLimit.Equal(other.MaxOverallDownloadLimit)},
		{KeyMaxOverallUploadLimit, !g.MaxOverallUploadLimit.Equal(other.MaxOverallUploadLimit)},
		{KeyMaxConcurrentDownloads, g.MaxConcurrentDownloads != other.MaxConcurrentDownloads},
		{KeyMaxConnectionPerServer, g.MaxConnectionPerServer != other.MaxConnectionPerServer},
		{KeySplit, g.Split != other.Split},
		{KeyMinSplitSize, !g.MinSplitSize.Equal(other.MinSplitSize)},
		{KeyMaxDownloadLimit, !g.MaxDownloadLimit.Equal(other.MaxDownloadLimit)},
		{KeyMaxUploadLimit, !g.MaxUploadLimit.Equal(other.MaxUploadLimit)},
		{KeyHeader, !slices.Equal(g.Header, other.Header)},
		{KeyUserAgent, g.UserAgent != other.UserAgent},
		{KeyReferer, g.Referer != other.Referer},
		{KeySeedRatio, g.SeedRatio != other.SeedRatio},
		{KeySeedTime, !g.SeedTime.Equal(other.SeedTime)},
		{KeyMaxTries, g.MaxTries != other.MaxTries},
		{KeyRetryWait, !g.RetryWait.Equal(other.RetryWait)},
		{KeyTimeout, !g.Timeout.Equal(other.Timeout)},
		{KeyConnectTimeout, !g.ConnectTimeout.Equal(other.ConnectTimeout)},
		{KeyLowestSpeedLimit, !g.LowestSpeedLimit.Equal(other.LowestSpeedLimit)},
		{KeyAutoFileRenaming, g.AutoFileRenaming != other.AutoFileRenaming},
		{KeyAllowOverwrite, g.AllowOverwrite != other.AllowOverwrite},
		{KeyContinue, g.Continue != other.Continue},
		{KeyCheckCertificate, g.CheckCertificate != other.CheckCertificate},
		{KeySequentialDownload, g.SequentialDownload != other.SequentialDownload},
	})
}

type DomainOptions struct {
	Dir                    algebraic.Option[string]             `json:"dir,omitzero"`
	TempDir                algebraic.Option[string]             `json:"temp_dir,omitzero"`
	ProxyOverride          algebraic.Option[ProxyOverride]      `json:"proxy_override,omitzero"`
	MaxConnectionPerServer algebraic.Option[int]                `json:"max_connection_per_server,omitzero"`
	Split                  algebraic.Option[int]                `json:"split,omitzero"`
	MinSplitSize           algebraic.Option[ByteSize]           `json:"min_split_size,omitzero"`
	MaxDownloadLimit       algebraic.Option[ByteRate]           `json:"max_download_limit,omitzero"`
	MaxUploadLimit         algebraic.Option[ByteRate]           `json:"max_upload_limit,omitzero"`
	Header                 algebraic.Option[[]string]           `json:"header,omitzero"`
	UserAgent              algebraic.Option[string]             `json:"user_agent,omitzero"`
	Referer                algebraic.Option[string]             `json:"referer,omitzero"`
	SeedRatio              algebraic.Option[float64]            `json:"seed_ratio,omitzero"`
	SeedTime               algebraic.Option[SeedTime]           `json:"seed_time,omitzero"`
	MaxTries               algebraic.Option[int]                `json:"max_tries,omitzero"`
	RetryWait              algebraic.Option[algebraic.Duration] `json:"retry_wait,omitzero"`
	Timeout                algebraic.Option[algebraic.Duration] `json:"timeout,omitzero"`
	ConnectTimeout         algebraic.Option[algebraic.Duration] `json:"connect_timeout,omitzero"`
	LowestSpeedLimit       algebraic.Option[ByteRate]           `json:"lowest_speed_limit,omitzero"`
	AutoFileRenaming       algebraic.Option[bool]               `json:"auto_file_renaming,omitzero"`
	AllowOverwrite         algebraic.Option[bool]               `json:"allow_overwrite,omitzero"`
	Continue               algebraic.Option[bool]               `json:"continue,omitzero"`
	CheckCertificate       algebraic.Option[bool]               `json:"check_certificate,omitzero"`
	SequentialDownload     algebraic.Option[bool]               `json:"bt_sequential,omitzero"`
}

func (d DomainOptions) Clone() DomainOptions {
	out := d
	out.Header = cloneOptionStrings(d.Header)
	return out
}

func (d DomainOptions) IsEmpty() bool {
	return len(d.SetKeys()) == 0
}

func (d DomainOptions) Redacted() DomainOptions {
	out := d.Clone()
	out.Header = redactOptionHeaders(out.Header)
	out.ProxyOverride = redactOptionProxy(out.ProxyOverride)
	out.Referer = redactOptionReferer(out.Referer)
	return out
}

func (d DomainOptions) SetKeys() []string {
	return collectMarkedKeys([]keyFlag{
		{KeyDir, d.Dir.IsSome()},
		{KeyTempDir, d.TempDir.IsSome()},
		{KeyProxyOverride, d.ProxyOverride.IsSome()},
		{KeyMaxConnectionPerServer, d.MaxConnectionPerServer.IsSome()},
		{KeySplit, d.Split.IsSome()},
		{KeyMinSplitSize, d.MinSplitSize.IsSome()},
		{KeyMaxDownloadLimit, d.MaxDownloadLimit.IsSome()},
		{KeyMaxUploadLimit, d.MaxUploadLimit.IsSome()},
		{KeyHeader, d.Header.IsSome()},
		{KeyUserAgent, d.UserAgent.IsSome()},
		{KeyReferer, d.Referer.IsSome()},
		{KeySeedRatio, d.SeedRatio.IsSome()},
		{KeySeedTime, d.SeedTime.IsSome()},
		{KeyMaxTries, d.MaxTries.IsSome()},
		{KeyRetryWait, d.RetryWait.IsSome()},
		{KeyTimeout, d.Timeout.IsSome()},
		{KeyConnectTimeout, d.ConnectTimeout.IsSome()},
		{KeyLowestSpeedLimit, d.LowestSpeedLimit.IsSome()},
		{KeyAutoFileRenaming, d.AutoFileRenaming.IsSome()},
		{KeyAllowOverwrite, d.AllowOverwrite.IsSome()},
		{KeyContinue, d.Continue.IsSome()},
		{KeyCheckCertificate, d.CheckCertificate.IsSome()},
		{KeySequentialDownload, d.SequentialDownload.IsSome()},
	})
}

type CategoryOptions struct {
	Dir                    algebraic.Option[string]             `json:"dir,omitzero"`
	TempDir                algebraic.Option[string]             `json:"temp_dir,omitzero"`
	ProxyOverride          algebraic.Option[ProxyOverride]      `json:"proxy_override,omitzero"`
	MaxConnectionPerServer algebraic.Option[int]                `json:"max_connection_per_server,omitzero"`
	Split                  algebraic.Option[int]                `json:"split,omitzero"`
	MinSplitSize           algebraic.Option[ByteSize]           `json:"min_split_size,omitzero"`
	MaxDownloadLimit       algebraic.Option[ByteRate]           `json:"max_download_limit,omitzero"`
	MaxUploadLimit         algebraic.Option[ByteRate]           `json:"max_upload_limit,omitzero"`
	Header                 algebraic.Option[[]string]           `json:"header,omitzero"`
	UserAgent              algebraic.Option[string]             `json:"user_agent,omitzero"`
	Referer                algebraic.Option[string]             `json:"referer,omitzero"`
	SeedRatio              algebraic.Option[float64]            `json:"seed_ratio,omitzero"`
	SeedTime               algebraic.Option[SeedTime]           `json:"seed_time,omitzero"`
	MaxTries               algebraic.Option[int]                `json:"max_tries,omitzero"`
	RetryWait              algebraic.Option[algebraic.Duration] `json:"retry_wait,omitzero"`
	Timeout                algebraic.Option[algebraic.Duration] `json:"timeout,omitzero"`
	ConnectTimeout         algebraic.Option[algebraic.Duration] `json:"connect_timeout,omitzero"`
	LowestSpeedLimit       algebraic.Option[ByteRate]           `json:"lowest_speed_limit,omitzero"`
	AutoFileRenaming       algebraic.Option[bool]               `json:"auto_file_renaming,omitzero"`
	AllowOverwrite         algebraic.Option[bool]               `json:"allow_overwrite,omitzero"`
	Continue               algebraic.Option[bool]               `json:"continue,omitzero"`
	CheckCertificate       algebraic.Option[bool]               `json:"check_certificate,omitzero"`
	SequentialDownload     algebraic.Option[bool]               `json:"bt_sequential,omitzero"`
}

func (c CategoryOptions) Clone() CategoryOptions {
	out := c
	out.Header = cloneOptionStrings(c.Header)
	return out
}

func (c CategoryOptions) IsEmpty() bool {
	return len(c.SetKeys()) == 0
}

func (c CategoryOptions) Redacted() CategoryOptions {
	out := c.Clone()
	out.Header = redactOptionHeaders(out.Header)
	out.ProxyOverride = redactOptionProxy(out.ProxyOverride)
	out.Referer = redactOptionReferer(out.Referer)
	return out
}

func (c CategoryOptions) SetKeys() []string {
	return collectMarkedKeys([]keyFlag{
		{KeyDir, c.Dir.IsSome()},
		{KeyTempDir, c.TempDir.IsSome()},
		{KeyProxyOverride, c.ProxyOverride.IsSome()},
		{KeyMaxConnectionPerServer, c.MaxConnectionPerServer.IsSome()},
		{KeySplit, c.Split.IsSome()},
		{KeyMinSplitSize, c.MinSplitSize.IsSome()},
		{KeyMaxDownloadLimit, c.MaxDownloadLimit.IsSome()},
		{KeyMaxUploadLimit, c.MaxUploadLimit.IsSome()},
		{KeyHeader, c.Header.IsSome()},
		{KeyUserAgent, c.UserAgent.IsSome()},
		{KeyReferer, c.Referer.IsSome()},
		{KeySeedRatio, c.SeedRatio.IsSome()},
		{KeySeedTime, c.SeedTime.IsSome()},
		{KeyMaxTries, c.MaxTries.IsSome()},
		{KeyRetryWait, c.RetryWait.IsSome()},
		{KeyTimeout, c.Timeout.IsSome()},
		{KeyConnectTimeout, c.ConnectTimeout.IsSome()},
		{KeyLowestSpeedLimit, c.LowestSpeedLimit.IsSome()},
		{KeyAutoFileRenaming, c.AutoFileRenaming.IsSome()},
		{KeyAllowOverwrite, c.AllowOverwrite.IsSome()},
		{KeyContinue, c.Continue.IsSome()},
		{KeyCheckCertificate, c.CheckCertificate.IsSome()},
		{KeySequentialDownload, c.SequentialDownload.IsSome()},
	})
}

type TaskOptions struct {
	Dir                    algebraic.Option[string]             `json:"dir,omitzero"`
	Out                    algebraic.Option[string]             `json:"out,omitzero"`
	TempDir                algebraic.Option[string]             `json:"temp_dir,omitzero"`
	ProxyOverride          algebraic.Option[ProxyOverride]      `json:"proxy_override,omitzero"`
	Checksum               algebraic.Option[Checksum]           `json:"checksum,omitzero"`
	SelectFile             algebraic.Option[FileSelection]      `json:"select_file,omitzero"`
	MaxConnectionPerServer algebraic.Option[int]                `json:"max_connection_per_server,omitzero"`
	Split                  algebraic.Option[int]                `json:"split,omitzero"`
	MinSplitSize           algebraic.Option[ByteSize]           `json:"min_split_size,omitzero"`
	MaxDownloadLimit       algebraic.Option[ByteRate]           `json:"max_download_limit,omitzero"`
	MaxUploadLimit         algebraic.Option[ByteRate]           `json:"max_upload_limit,omitzero"`
	Header                 algebraic.Option[[]string]           `json:"header,omitzero"`
	UserAgent              algebraic.Option[string]             `json:"user_agent,omitzero"`
	Referer                algebraic.Option[string]             `json:"referer,omitzero"`
	SeedRatio              algebraic.Option[float64]            `json:"seed_ratio,omitzero"`
	SeedTime               algebraic.Option[SeedTime]           `json:"seed_time,omitzero"`
	MaxTries               algebraic.Option[int]                `json:"max_tries,omitzero"`
	RetryWait              algebraic.Option[algebraic.Duration] `json:"retry_wait,omitzero"`
	Timeout                algebraic.Option[algebraic.Duration] `json:"timeout,omitzero"`
	ConnectTimeout         algebraic.Option[algebraic.Duration] `json:"connect_timeout,omitzero"`
	LowestSpeedLimit       algebraic.Option[ByteRate]           `json:"lowest_speed_limit,omitzero"`
	AutoFileRenaming       algebraic.Option[bool]               `json:"auto_file_renaming,omitzero"`
	AllowOverwrite         algebraic.Option[bool]               `json:"allow_overwrite,omitzero"`
	Continue               algebraic.Option[bool]               `json:"continue,omitzero"`
	CheckCertificate       algebraic.Option[bool]               `json:"check_certificate,omitzero"`
	SequentialDownload     algebraic.Option[bool]               `json:"bt_sequential,omitzero"`
}

func (t TaskOptions) Clone() TaskOptions {
	out := t
	out.Header = cloneOptionStrings(t.Header)
	return out
}

func (t TaskOptions) IsEmpty() bool {
	return len(t.SetKeys()) == 0
}

func (t TaskOptions) Redacted() TaskOptions {
	out := t.Clone()
	out.Header = redactOptionHeaders(out.Header)
	out.ProxyOverride = redactOptionProxy(out.ProxyOverride)
	out.Referer = redactOptionReferer(out.Referer)
	return out
}

func (t TaskOptions) SetKeys() []string {
	return collectMarkedKeys([]keyFlag{
		{KeyDir, t.Dir.IsSome()},
		{KeyOut, t.Out.IsSome()},
		{KeyTempDir, t.TempDir.IsSome()},
		{KeyProxyOverride, t.ProxyOverride.IsSome()},
		{KeyChecksum, t.Checksum.IsSome()},
		{KeySelectFile, t.SelectFile.IsSome()},
		{KeyMaxConnectionPerServer, t.MaxConnectionPerServer.IsSome()},
		{KeySplit, t.Split.IsSome()},
		{KeyMinSplitSize, t.MinSplitSize.IsSome()},
		{KeyMaxDownloadLimit, t.MaxDownloadLimit.IsSome()},
		{KeyMaxUploadLimit, t.MaxUploadLimit.IsSome()},
		{KeyHeader, t.Header.IsSome()},
		{KeyUserAgent, t.UserAgent.IsSome()},
		{KeyReferer, t.Referer.IsSome()},
		{KeySeedRatio, t.SeedRatio.IsSome()},
		{KeySeedTime, t.SeedTime.IsSome()},
		{KeyMaxTries, t.MaxTries.IsSome()},
		{KeyRetryWait, t.RetryWait.IsSome()},
		{KeyTimeout, t.Timeout.IsSome()},
		{KeyConnectTimeout, t.ConnectTimeout.IsSome()},
		{KeyLowestSpeedLimit, t.LowestSpeedLimit.IsSome()},
		{KeyAutoFileRenaming, t.AutoFileRenaming.IsSome()},
		{KeyAllowOverwrite, t.AllowOverwrite.IsSome()},
		{KeyContinue, t.Continue.IsSome()},
		{KeyCheckCertificate, t.CheckCertificate.IsSome()},
		{KeySequentialDownload, t.SequentialDownload.IsSome()},
	})
}

type keyFlag struct {
	key string
	on  bool
}

func collectMarkedKeys(items []keyFlag) []string {
	var keys []string
	for _, item := range items {
		if item.on {
			keys = append(keys, item.key)
		}
	}
	return keys
}

func cloneStrings(in []string) []string {
	if in == nil {
		return nil
	}
	return slices.Clone(in)
}

func cloneNonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	return slices.Clone(in)
}

func cloneOptionStrings(opt algebraic.Option[[]string]) algebraic.Option[[]string] {
	if h, ok := opt.Get(); ok {
		return algebraic.Some(cloneStrings(h))
	}
	return opt
}

func redactOptionHeaders(opt algebraic.Option[[]string]) algebraic.Option[[]string] {
	if h, ok := opt.Get(); ok {
		return algebraic.Some(redact.HeaderSlice(h))
	}
	return opt
}

func redactOptionProxy(opt algebraic.Option[ProxyOverride]) algebraic.Option[ProxyOverride] {
	if p, ok := opt.Get(); ok {
		return algebraic.Some(p.Redacted())
	}
	return opt
}

func redactOptionReferer(opt algebraic.Option[string]) algebraic.Option[string] {
	if r, ok := opt.Get(); ok {
		return algebraic.Some(redact.URL(r))
	}
	return opt
}
