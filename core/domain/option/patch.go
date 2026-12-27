package option

import (
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
)

type CategoryOptionsPatch struct {
	Dir                    algebraic.Patch[string]             `json:"dir,omitzero"`
	TempDir                algebraic.Patch[string]             `json:"temp_dir,omitzero"`
	ProxyOverride          algebraic.Patch[ProxyOverride]      `json:"proxy_override,omitzero"`
	MaxConnectionPerServer algebraic.Patch[int]                `json:"max_connection_per_server,omitzero"`
	Split                  algebraic.Patch[int]                `json:"split,omitzero"`
	MinSplitSize           algebraic.Patch[ByteSize]           `json:"min_split_size,omitzero"`
	MaxDownloadLimit       algebraic.Patch[ByteRate]           `json:"max_download_limit,omitzero"`
	MaxUploadLimit         algebraic.Patch[ByteRate]           `json:"max_upload_limit,omitzero"`
	Header                 algebraic.Patch[[]string]           `json:"header,omitzero"`
	UserAgent              algebraic.Patch[string]             `json:"user_agent,omitzero"`
	Referer                algebraic.Patch[string]             `json:"referer,omitzero"`
	SeedRatio              algebraic.Patch[float64]            `json:"seed_ratio,omitzero"`
	SeedTime               algebraic.Patch[SeedTime]           `json:"seed_time,omitzero"`
	MaxTries               algebraic.Patch[int]                `json:"max_tries,omitzero"`
	RetryWait              algebraic.Patch[algebraic.Duration] `json:"retry_wait,omitzero"`
	Timeout                algebraic.Patch[algebraic.Duration] `json:"timeout,omitzero"`
	ConnectTimeout         algebraic.Patch[algebraic.Duration] `json:"connect_timeout,omitzero"`
	LowestSpeedLimit       algebraic.Patch[ByteRate]           `json:"lowest_speed_limit,omitzero"`
	AutoFileRenaming       algebraic.Patch[bool]               `json:"auto_file_renaming,omitzero"`
	AllowOverwrite         algebraic.Patch[bool]               `json:"allow_overwrite,omitzero"`
	Continue               algebraic.Patch[bool]               `json:"continue,omitzero"`
	CheckCertificate       algebraic.Patch[bool]               `json:"check_certificate,omitzero"`
	SequentialDownload     algebraic.Patch[bool]               `json:"bt_sequential,omitzero"`
}

func (p CategoryOptionsPatch) IsEmpty() bool {
	return len(p.ChangedKeys()) == 0
}

func (p CategoryOptionsPatch) Clone() CategoryOptionsPatch {
	out := p
	out.Header = clonePatchStrings(p.Header)
	return out
}

func (p CategoryOptionsPatch) Redacted() CategoryOptionsPatch {
	out := p.Clone()
	out.Header = redactPatchHeaders(out.Header)
	out.ProxyOverride = redactPatchProxy(out.ProxyOverride)
	out.Referer = redactPatchReferer(out.Referer)
	return out
}

func (p CategoryOptionsPatch) ChangedKeys() []string {
	return collectMarkedKeys([]keyFlag{
		{KeyDir, !p.Dir.IsUnset()},
		{KeyTempDir, !p.TempDir.IsUnset()},
		{KeyProxyOverride, !p.ProxyOverride.IsUnset()},
		{KeyMaxConnectionPerServer, !p.MaxConnectionPerServer.IsUnset()},
		{KeySplit, !p.Split.IsUnset()},
		{KeyMinSplitSize, !p.MinSplitSize.IsUnset()},
		{KeyMaxDownloadLimit, !p.MaxDownloadLimit.IsUnset()},
		{KeyMaxUploadLimit, !p.MaxUploadLimit.IsUnset()},
		{KeyHeader, !p.Header.IsUnset()},
		{KeyUserAgent, !p.UserAgent.IsUnset()},
		{KeyReferer, !p.Referer.IsUnset()},
		{KeySeedRatio, !p.SeedRatio.IsUnset()},
		{KeySeedTime, !p.SeedTime.IsUnset()},
		{KeyMaxTries, !p.MaxTries.IsUnset()},
		{KeyRetryWait, !p.RetryWait.IsUnset()},
		{KeyTimeout, !p.Timeout.IsUnset()},
		{KeyConnectTimeout, !p.ConnectTimeout.IsUnset()},
		{KeyLowestSpeedLimit, !p.LowestSpeedLimit.IsUnset()},
		{KeyAutoFileRenaming, !p.AutoFileRenaming.IsUnset()},
		{KeyAllowOverwrite, !p.AllowOverwrite.IsUnset()},
		{KeyContinue, !p.Continue.IsUnset()},
		{KeyCheckCertificate, !p.CheckCertificate.IsUnset()},
		{KeySequentialDownload, !p.SequentialDownload.IsUnset()},
	})
}

func (p CategoryOptionsPatch) Compose(next CategoryOptionsPatch) CategoryOptionsPatch {
	return CategoryOptionsPatch{
		Dir:                    p.Dir.Compose(next.Dir),
		TempDir:                p.TempDir.Compose(next.TempDir),
		ProxyOverride:          p.ProxyOverride.Compose(next.ProxyOverride),
		MaxConnectionPerServer: p.MaxConnectionPerServer.Compose(next.MaxConnectionPerServer),
		Split:                  p.Split.Compose(next.Split),
		MinSplitSize:           p.MinSplitSize.Compose(next.MinSplitSize),
		MaxDownloadLimit:       p.MaxDownloadLimit.Compose(next.MaxDownloadLimit),
		MaxUploadLimit:         p.MaxUploadLimit.Compose(next.MaxUploadLimit),
		Header:                 clonePatchStrings(p.Header.Compose(next.Header)),
		UserAgent:              p.UserAgent.Compose(next.UserAgent),
		Referer:                p.Referer.Compose(next.Referer),
		SeedRatio:              p.SeedRatio.Compose(next.SeedRatio),
		SeedTime:               p.SeedTime.Compose(next.SeedTime),
		MaxTries:               p.MaxTries.Compose(next.MaxTries),
		RetryWait:              p.RetryWait.Compose(next.RetryWait),
		Timeout:                p.Timeout.Compose(next.Timeout),
		ConnectTimeout:         p.ConnectTimeout.Compose(next.ConnectTimeout),
		LowestSpeedLimit:       p.LowestSpeedLimit.Compose(next.LowestSpeedLimit),
		AutoFileRenaming:       p.AutoFileRenaming.Compose(next.AutoFileRenaming),
		AllowOverwrite:         p.AllowOverwrite.Compose(next.AllowOverwrite),
		Continue:               p.Continue.Compose(next.Continue),
		CheckCertificate:       p.CheckCertificate.Compose(next.CheckCertificate),
		SequentialDownload:     p.SequentialDownload.Compose(next.SequentialDownload),
	}
}

func (c CategoryOptions) ApplyPatch(p CategoryOptionsPatch) CategoryOptions {
	return CategoryOptions{
		Dir:                    p.Dir.Apply(c.Dir),
		TempDir:                p.TempDir.Apply(c.TempDir),
		ProxyOverride:          p.ProxyOverride.Apply(c.ProxyOverride),
		MaxConnectionPerServer: p.MaxConnectionPerServer.Apply(c.MaxConnectionPerServer),
		Split:                  p.Split.Apply(c.Split),
		MinSplitSize:           p.MinSplitSize.Apply(c.MinSplitSize),
		MaxDownloadLimit:       p.MaxDownloadLimit.Apply(c.MaxDownloadLimit),
		MaxUploadLimit:         p.MaxUploadLimit.Apply(c.MaxUploadLimit),
		Header:                 cloneOptionStrings(p.Header.Apply(c.Header)),
		UserAgent:              p.UserAgent.Apply(c.UserAgent),
		Referer:                p.Referer.Apply(c.Referer),
		SeedRatio:              p.SeedRatio.Apply(c.SeedRatio),
		SeedTime:               p.SeedTime.Apply(c.SeedTime),
		MaxTries:               p.MaxTries.Apply(c.MaxTries),
		RetryWait:              p.RetryWait.Apply(c.RetryWait),
		Timeout:                p.Timeout.Apply(c.Timeout),
		ConnectTimeout:         p.ConnectTimeout.Apply(c.ConnectTimeout),
		LowestSpeedLimit:       p.LowestSpeedLimit.Apply(c.LowestSpeedLimit),
		AutoFileRenaming:       p.AutoFileRenaming.Apply(c.AutoFileRenaming),
		AllowOverwrite:         p.AllowOverwrite.Apply(c.AllowOverwrite),
		Continue:               p.Continue.Apply(c.Continue),
		CheckCertificate:       p.CheckCertificate.Apply(c.CheckCertificate),
		SequentialDownload:     p.SequentialDownload.Apply(c.SequentialDownload),
	}
}

type TaskOptionsPatch struct {
	Dir                    algebraic.Patch[string]             `json:"dir,omitzero"`
	Out                    algebraic.Patch[string]             `json:"out,omitzero"`
	TempDir                algebraic.Patch[string]             `json:"temp_dir,omitzero"`
	ProxyOverride          algebraic.Patch[ProxyOverride]      `json:"proxy_override,omitzero"`
	Checksum               algebraic.Patch[Checksum]           `json:"checksum,omitzero"`
	SelectFile             algebraic.Patch[FileSelection]      `json:"select_file,omitzero"`
	MaxConnectionPerServer algebraic.Patch[int]                `json:"max_connection_per_server,omitzero"`
	Split                  algebraic.Patch[int]                `json:"split,omitzero"`
	MinSplitSize           algebraic.Patch[ByteSize]           `json:"min_split_size,omitzero"`
	MaxDownloadLimit       algebraic.Patch[ByteRate]           `json:"max_download_limit,omitzero"`
	MaxUploadLimit         algebraic.Patch[ByteRate]           `json:"max_upload_limit,omitzero"`
	Header                 algebraic.Patch[[]string]           `json:"header,omitzero"`
	UserAgent              algebraic.Patch[string]             `json:"user_agent,omitzero"`
	Referer                algebraic.Patch[string]             `json:"referer,omitzero"`
	SeedRatio              algebraic.Patch[float64]            `json:"seed_ratio,omitzero"`
	SeedTime               algebraic.Patch[SeedTime]           `json:"seed_time,omitzero"`
	MaxTries               algebraic.Patch[int]                `json:"max_tries,omitzero"`
	RetryWait              algebraic.Patch[algebraic.Duration] `json:"retry_wait,omitzero"`
	Timeout                algebraic.Patch[algebraic.Duration] `json:"timeout,omitzero"`
	ConnectTimeout         algebraic.Patch[algebraic.Duration] `json:"connect_timeout,omitzero"`
	LowestSpeedLimit       algebraic.Patch[ByteRate]           `json:"lowest_speed_limit,omitzero"`
	AutoFileRenaming       algebraic.Patch[bool]               `json:"auto_file_renaming,omitzero"`
	AllowOverwrite         algebraic.Patch[bool]               `json:"allow_overwrite,omitzero"`
	Continue               algebraic.Patch[bool]               `json:"continue,omitzero"`
	CheckCertificate       algebraic.Patch[bool]               `json:"check_certificate,omitzero"`
	SequentialDownload     algebraic.Patch[bool]               `json:"bt_sequential,omitzero"`
}

func (p TaskOptionsPatch) IsEmpty() bool {
	return len(p.ChangedKeys()) == 0
}

func (p TaskOptionsPatch) Clone() TaskOptionsPatch {
	out := p
	out.Header = clonePatchStrings(p.Header)
	return out
}

func (p TaskOptionsPatch) Redacted() TaskOptionsPatch {
	out := p.Clone()
	out.Header = redactPatchHeaders(out.Header)
	out.ProxyOverride = redactPatchProxy(out.ProxyOverride)
	out.Referer = redactPatchReferer(out.Referer)
	return out
}

func (p TaskOptionsPatch) ChangedKeys() []string {
	return collectMarkedKeys([]keyFlag{
		{KeyDir, !p.Dir.IsUnset()},
		{KeyOut, !p.Out.IsUnset()},
		{KeyTempDir, !p.TempDir.IsUnset()},
		{KeyProxyOverride, !p.ProxyOverride.IsUnset()},
		{KeyChecksum, !p.Checksum.IsUnset()},
		{KeySelectFile, !p.SelectFile.IsUnset()},
		{KeyMaxConnectionPerServer, !p.MaxConnectionPerServer.IsUnset()},
		{KeySplit, !p.Split.IsUnset()},
		{KeyMinSplitSize, !p.MinSplitSize.IsUnset()},
		{KeyMaxDownloadLimit, !p.MaxDownloadLimit.IsUnset()},
		{KeyMaxUploadLimit, !p.MaxUploadLimit.IsUnset()},
		{KeyHeader, !p.Header.IsUnset()},
		{KeyUserAgent, !p.UserAgent.IsUnset()},
		{KeyReferer, !p.Referer.IsUnset()},
		{KeySeedRatio, !p.SeedRatio.IsUnset()},
		{KeySeedTime, !p.SeedTime.IsUnset()},
		{KeyMaxTries, !p.MaxTries.IsUnset()},
		{KeyRetryWait, !p.RetryWait.IsUnset()},
		{KeyTimeout, !p.Timeout.IsUnset()},
		{KeyConnectTimeout, !p.ConnectTimeout.IsUnset()},
		{KeyLowestSpeedLimit, !p.LowestSpeedLimit.IsUnset()},
		{KeyAutoFileRenaming, !p.AutoFileRenaming.IsUnset()},
		{KeyAllowOverwrite, !p.AllowOverwrite.IsUnset()},
		{KeyContinue, !p.Continue.IsUnset()},
		{KeyCheckCertificate, !p.CheckCertificate.IsUnset()},
		{KeySequentialDownload, !p.SequentialDownload.IsUnset()},
	})
}

func (p TaskOptionsPatch) Compose(next TaskOptionsPatch) TaskOptionsPatch {
	return TaskOptionsPatch{
		Dir:                    p.Dir.Compose(next.Dir),
		Out:                    p.Out.Compose(next.Out),
		TempDir:                p.TempDir.Compose(next.TempDir),
		ProxyOverride:          p.ProxyOverride.Compose(next.ProxyOverride),
		Checksum:               p.Checksum.Compose(next.Checksum),
		SelectFile:             p.SelectFile.Compose(next.SelectFile),
		MaxConnectionPerServer: p.MaxConnectionPerServer.Compose(next.MaxConnectionPerServer),
		Split:                  p.Split.Compose(next.Split),
		MinSplitSize:           p.MinSplitSize.Compose(next.MinSplitSize),
		MaxDownloadLimit:       p.MaxDownloadLimit.Compose(next.MaxDownloadLimit),
		MaxUploadLimit:         p.MaxUploadLimit.Compose(next.MaxUploadLimit),
		Header:                 clonePatchStrings(p.Header.Compose(next.Header)),
		UserAgent:              p.UserAgent.Compose(next.UserAgent),
		Referer:                p.Referer.Compose(next.Referer),
		SeedRatio:              p.SeedRatio.Compose(next.SeedRatio),
		SeedTime:               p.SeedTime.Compose(next.SeedTime),
		MaxTries:               p.MaxTries.Compose(next.MaxTries),
		RetryWait:              p.RetryWait.Compose(next.RetryWait),
		Timeout:                p.Timeout.Compose(next.Timeout),
		ConnectTimeout:         p.ConnectTimeout.Compose(next.ConnectTimeout),
		LowestSpeedLimit:       p.LowestSpeedLimit.Compose(next.LowestSpeedLimit),
		AutoFileRenaming:       p.AutoFileRenaming.Compose(next.AutoFileRenaming),
		AllowOverwrite:         p.AllowOverwrite.Compose(next.AllowOverwrite),
		Continue:               p.Continue.Compose(next.Continue),
		CheckCertificate:       p.CheckCertificate.Compose(next.CheckCertificate),
		SequentialDownload:     p.SequentialDownload.Compose(next.SequentialDownload),
	}
}

func (t TaskOptions) ApplyPatch(p TaskOptionsPatch) TaskOptions {
	return TaskOptions{
		Dir:                    p.Dir.Apply(t.Dir),
		Out:                    p.Out.Apply(t.Out),
		TempDir:                p.TempDir.Apply(t.TempDir),
		ProxyOverride:          p.ProxyOverride.Apply(t.ProxyOverride),
		Checksum:               p.Checksum.Apply(t.Checksum),
		SelectFile:             p.SelectFile.Apply(t.SelectFile),
		MaxConnectionPerServer: p.MaxConnectionPerServer.Apply(t.MaxConnectionPerServer),
		Split:                  p.Split.Apply(t.Split),
		MinSplitSize:           p.MinSplitSize.Apply(t.MinSplitSize),
		MaxDownloadLimit:       p.MaxDownloadLimit.Apply(t.MaxDownloadLimit),
		MaxUploadLimit:         p.MaxUploadLimit.Apply(t.MaxUploadLimit),
		Header:                 cloneOptionStrings(p.Header.Apply(t.Header)),
		UserAgent:              p.UserAgent.Apply(t.UserAgent),
		Referer:                p.Referer.Apply(t.Referer),
		SeedRatio:              p.SeedRatio.Apply(t.SeedRatio),
		SeedTime:               p.SeedTime.Apply(t.SeedTime),
		MaxTries:               p.MaxTries.Apply(t.MaxTries),
		RetryWait:              p.RetryWait.Apply(t.RetryWait),
		Timeout:                p.Timeout.Apply(t.Timeout),
		ConnectTimeout:         p.ConnectTimeout.Apply(t.ConnectTimeout),
		LowestSpeedLimit:       p.LowestSpeedLimit.Apply(t.LowestSpeedLimit),
		AutoFileRenaming:       p.AutoFileRenaming.Apply(t.AutoFileRenaming),
		AllowOverwrite:         p.AllowOverwrite.Apply(t.AllowOverwrite),
		Continue:               p.Continue.Apply(t.Continue),
		CheckCertificate:       p.CheckCertificate.Apply(t.CheckCertificate),
		SequentialDownload:     p.SequentialDownload.Apply(t.SequentialDownload),
	}
}

func clonePatchStrings(p algebraic.Patch[[]string]) algebraic.Patch[[]string] {
	if h, ok := p.Get(); ok {
		return algebraic.SetPatch(cloneStrings(h))
	}
	return p
}

func redactPatchHeaders(p algebraic.Patch[[]string]) algebraic.Patch[[]string] {
	if h, ok := p.Get(); ok {
		return algebraic.SetPatch(redact.HeaderSlice(h))
	}
	return p
}

func redactPatchProxy(p algebraic.Patch[ProxyOverride]) algebraic.Patch[ProxyOverride] {
	if po, ok := p.Get(); ok {
		return algebraic.SetPatch(po.Redacted())
	}
	return p
}

func redactPatchReferer(p algebraic.Patch[string]) algebraic.Patch[string] {
	if r, ok := p.Get(); ok {
		return algebraic.SetPatch(redact.URL(r))
	}
	return p
}
