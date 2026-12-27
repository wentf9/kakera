package option

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
)

const (
	MaxConnectionsPerServer   = 256
	MaxSplit                  = 256
	MinMinSplitSize           = mib
	MaxMinSplitSize           = gib
	MaxConcurrentDownloadsCap = 1000
	MaxTriesCap               = 1_000_000
	MaxRetryWait              = 600 * time.Second
	MaxTimeout                = 600 * time.Second
	maxStringOptionLen        = 4096
)

func (g GlobalOptions) Validate() error {
	return errors.Join(
		validateByteRateValue(KeyMaxOverallDownloadLimit, g.MaxOverallDownloadLimit),
		validateByteRateValue(KeyMaxOverallUploadLimit, g.MaxOverallUploadLimit),
		validateIntValue(KeyMaxConcurrentDownloads, g.MaxConcurrentDownloads, 1, MaxConcurrentDownloadsCap),
		validateIntValue(KeyMaxConnectionPerServer, g.MaxConnectionPerServer, 1, MaxConnectionsPerServer),
		validateIntValue(KeySplit, g.Split, 1, MaxSplit),
		validateMinSplitSizeValue(g.MinSplitSize),
		validateByteRateValue(KeyMaxDownloadLimit, g.MaxDownloadLimit),
		validateByteRateValue(KeyMaxUploadLimit, g.MaxUploadLimit),
		validateHeadersValue(g.Header),
		validateText(KeyUserAgent, g.UserAgent),
		validateText(KeyReferer, g.Referer),
		validateSeedRatioValue(g.SeedRatio),
		validateSeedTimeValue(g.SeedTime),
		validateIntValue(KeyMaxTries, g.MaxTries, 0, MaxTriesCap),
		validateDurationValue(KeyRetryWait, g.RetryWait, 0, MaxRetryWait),
		validateDurationValue(KeyTimeout, g.Timeout, time.Second, MaxTimeout),
		validateDurationValue(KeyConnectTimeout, g.ConnectTimeout, time.Second, MaxTimeout),
		validateByteRateValue(KeyLowestSpeedLimit, g.LowestSpeedLimit),
	)
}

func (d DomainOptions) Validate() error {
	return validateOptional23(
		d.Dir, d.TempDir, d.ProxyOverride,
		d.MaxConnectionPerServer, d.Split, d.MinSplitSize,
		d.MaxDownloadLimit, d.MaxUploadLimit,
		d.Header, d.UserAgent, d.Referer,
		d.SeedRatio, d.SeedTime,
		d.MaxTries, d.RetryWait, d.Timeout, d.ConnectTimeout,
		d.LowestSpeedLimit,
	)
}

func (c CategoryOptions) Validate() error {
	return validateOptional23(
		c.Dir, c.TempDir, c.ProxyOverride,
		c.MaxConnectionPerServer, c.Split, c.MinSplitSize,
		c.MaxDownloadLimit, c.MaxUploadLimit,
		c.Header, c.UserAgent, c.Referer,
		c.SeedRatio, c.SeedTime,
		c.MaxTries, c.RetryWait, c.Timeout, c.ConnectTimeout,
		c.LowestSpeedLimit,
	)
}

func (t TaskOptions) Validate() error {
	return errors.Join(
		validateOptional23(
			t.Dir, t.TempDir, t.ProxyOverride,
			t.MaxConnectionPerServer, t.Split, t.MinSplitSize,
			t.MaxDownloadLimit, t.MaxUploadLimit,
			t.Header, t.UserAgent, t.Referer,
			t.SeedRatio, t.SeedTime,
			t.MaxTries, t.RetryWait, t.Timeout, t.ConnectTimeout,
			t.LowestSpeedLimit,
		),
		validateOpt(t.Out, func(v string) error { return validatePathValue(KeyOut, v) }),
		validateOpt(t.Checksum, validateChecksumValue),
		validateOpt(t.SelectFile, validateFileSelectionValue),
	)
}

func (p CategoryOptionsPatch) Validate() error {
	return validatePatch23(
		p.Dir, p.TempDir, p.ProxyOverride,
		p.MaxConnectionPerServer, p.Split, p.MinSplitSize,
		p.MaxDownloadLimit, p.MaxUploadLimit,
		p.Header, p.UserAgent, p.Referer,
		p.SeedRatio, p.SeedTime,
		p.MaxTries, p.RetryWait, p.Timeout, p.ConnectTimeout,
		p.LowestSpeedLimit,
		p.AutoFileRenaming, p.AllowOverwrite, p.Continue, p.CheckCertificate, p.SequentialDownload,
	)
}

func (p TaskOptionsPatch) Validate() error {
	return errors.Join(
		validatePatch23(
			p.Dir, p.TempDir, p.ProxyOverride,
			p.MaxConnectionPerServer, p.Split, p.MinSplitSize,
			p.MaxDownloadLimit, p.MaxUploadLimit,
			p.Header, p.UserAgent, p.Referer,
			p.SeedRatio, p.SeedTime,
			p.MaxTries, p.RetryWait, p.Timeout, p.ConnectTimeout,
			p.LowestSpeedLimit,
			p.AutoFileRenaming, p.AllowOverwrite, p.Continue, p.CheckCertificate, p.SequentialDownload,
		),
		validatePatch(KeyOut, p.Out, func(v string) error { return validatePathValue(KeyOut, v) }),
		validatePatch(KeyChecksum, p.Checksum, validateChecksumValue),
		validatePatch(KeySelectFile, p.SelectFile, validateFileSelectionValue),
	)
}

func validateOptional23(
	dir, tempDir algebraic.Option[string],
	proxyOverride algebraic.Option[ProxyOverride],
	maxConn, split algebraic.Option[int],
	minSplitSize algebraic.Option[ByteSize],
	maxDL, maxUL algebraic.Option[ByteRate],
	header algebraic.Option[[]string],
	userAgent, referer algebraic.Option[string],
	seedRatio algebraic.Option[float64],
	seedTime algebraic.Option[SeedTime],
	maxTries algebraic.Option[int],
	retryWait, timeout, connectTimeout algebraic.Option[algebraic.Duration],
	lowestSpeed algebraic.Option[ByteRate],
) error {
	return errors.Join(
		validateOpt(dir, func(v string) error { return validatePathValue(KeyDir, v) }),
		validateOpt(tempDir, func(v string) error { return validatePathValue(KeyTempDir, v) }),
		validateOpt(proxyOverride, validateProxyOverrideValue),
		validateOpt(maxConn, func(v int) error { return validateIntValue(KeyMaxConnectionPerServer, v, 1, MaxConnectionsPerServer) }),
		validateOpt(split, func(v int) error { return validateIntValue(KeySplit, v, 1, MaxSplit) }),
		validateOpt(minSplitSize, validateMinSplitSizeValue),
		validateOpt(maxDL, func(v ByteRate) error { return validateByteRateValue(KeyMaxDownloadLimit, v) }),
		validateOpt(maxUL, func(v ByteRate) error { return validateByteRateValue(KeyMaxUploadLimit, v) }),
		validateOpt(header, validateHeadersValue),
		validateOpt(userAgent, func(v string) error { return validateText(KeyUserAgent, v) }),
		validateOpt(referer, func(v string) error { return validateText(KeyReferer, v) }),
		validateOpt(seedRatio, validateSeedRatioValue),
		validateOpt(seedTime, validateSeedTimeValue),
		validateOpt(maxTries, func(v int) error { return validateIntValue(KeyMaxTries, v, 0, MaxTriesCap) }),
		validateOpt(retryWait, func(v algebraic.Duration) error { return validateDurationValue(KeyRetryWait, v, 0, MaxRetryWait) }),
		validateOpt(timeout, func(v algebraic.Duration) error { return validateDurationValue(KeyTimeout, v, time.Second, MaxTimeout) }),
		validateOpt(connectTimeout, func(v algebraic.Duration) error {
			return validateDurationValue(KeyConnectTimeout, v, time.Second, MaxTimeout)
		}),
		validateOpt(lowestSpeed, func(v ByteRate) error { return validateByteRateValue(KeyLowestSpeedLimit, v) }),
	)
}

func validatePatch23(
	dir, tempDir algebraic.Patch[string],
	proxyOverride algebraic.Patch[ProxyOverride],
	maxConn, split algebraic.Patch[int],
	minSplitSize algebraic.Patch[ByteSize],
	maxDL, maxUL algebraic.Patch[ByteRate],
	header algebraic.Patch[[]string],
	userAgent, referer algebraic.Patch[string],
	seedRatio algebraic.Patch[float64],
	seedTime algebraic.Patch[SeedTime],
	maxTries algebraic.Patch[int],
	retryWait, timeout, connectTimeout algebraic.Patch[algebraic.Duration],
	lowestSpeed algebraic.Patch[ByteRate],
	autoRename, allowOverwrite, cont, checkCert, seqDL algebraic.Patch[bool],
) error {
	return errors.Join(
		validatePatch(KeyDir, dir, func(v string) error { return validatePathValue(KeyDir, v) }),
		validatePatch(KeyTempDir, tempDir, func(v string) error { return validatePathValue(KeyTempDir, v) }),
		validatePatch(KeyProxyOverride, proxyOverride, validateProxyOverrideValue),
		validatePatch(KeyMaxConnectionPerServer, maxConn, func(v int) error { return validateIntValue(KeyMaxConnectionPerServer, v, 1, MaxConnectionsPerServer) }),
		validatePatch(KeySplit, split, func(v int) error { return validateIntValue(KeySplit, v, 1, MaxSplit) }),
		validatePatch(KeyMinSplitSize, minSplitSize, validateMinSplitSizeValue),
		validatePatch(KeyMaxDownloadLimit, maxDL, func(v ByteRate) error { return validateByteRateValue(KeyMaxDownloadLimit, v) }),
		validatePatch(KeyMaxUploadLimit, maxUL, func(v ByteRate) error { return validateByteRateValue(KeyMaxUploadLimit, v) }),
		validatePatch(KeyHeader, header, validateHeadersValue),
		validatePatch(KeyUserAgent, userAgent, func(v string) error { return validateText(KeyUserAgent, v) }),
		validatePatch(KeyReferer, referer, func(v string) error { return validateText(KeyReferer, v) }),
		validatePatch(KeySeedRatio, seedRatio, validateSeedRatioValue),
		validatePatch(KeySeedTime, seedTime, validateSeedTimeValue),
		validatePatch(KeyMaxTries, maxTries, func(v int) error { return validateIntValue(KeyMaxTries, v, 0, MaxTriesCap) }),
		validatePatch(KeyRetryWait, retryWait, func(v algebraic.Duration) error { return validateDurationValue(KeyRetryWait, v, 0, MaxRetryWait) }),
		validatePatch(KeyTimeout, timeout, func(v algebraic.Duration) error { return validateDurationValue(KeyTimeout, v, time.Second, MaxTimeout) }),
		validatePatch(KeyConnectTimeout, connectTimeout, func(v algebraic.Duration) error {
			return validateDurationValue(KeyConnectTimeout, v, time.Second, MaxTimeout)
		}),
		validatePatch(KeyLowestSpeedLimit, lowestSpeed, func(v ByteRate) error { return validateByteRateValue(KeyLowestSpeedLimit, v) }),
		validateBoolPatch(KeyAutoFileRenaming, autoRename),
		validateBoolPatch(KeyAllowOverwrite, allowOverwrite),
		validateBoolPatch(KeyContinue, cont),
		validateBoolPatch(KeyCheckCertificate, checkCert),
		validateBoolPatch(KeySequentialDownload, seqDL),
	)
}

func validateOpt[T any](o algebraic.Option[T], fn func(T) error) error {
	v, ok := o.Get()
	if !ok {
		return nil
	}
	return fn(v)
}

func validatePatch[T any](key string, p algebraic.Patch[T], fn func(T) error) error {
	if v, ok := p.Get(); ok {
		return fn(v)
	}
	if p.IsUnset() || p.IsClear() {
		return nil
	}
	return invalid(key, "invalid patch state")
}

func validateBoolPatch(key string, p algebraic.Patch[bool]) error {
	if p.IsUnset() || p.IsSet() || p.IsClear() {
		return nil
	}
	return invalid(key, "invalid patch state")
}

func invalid(key, format string, args ...any) error {
	return fmt.Errorf("%w: %s: %s", ErrInvalidOption, key, fmt.Sprintf(format, args...))
}

func validatePathValue(key, v string) error {
	if v == "" {
		return invalid(key, "must not be empty")
	}
	return validateText(key, v)
}

func validateText(key, v string) error {
	if len(v) > maxStringOptionLen {
		return invalid(key, "exceeds %d bytes", maxStringOptionLen)
	}
	if strings.ContainsAny(v, "\x00\r\n") {
		return invalid(key, "must not contain NUL, CR, or LF")
	}
	return nil
}

func validateIntValue(key string, v, lo, hi int) error {
	if v < lo || v > hi {
		return invalid(key, "value %d out of range [%d, %d]", v, lo, hi)
	}
	return nil
}

func validateMinSplitSizeValue(v ByteSize) error {
	if v.Bytes() < MinMinSplitSize || v.Bytes() > MaxMinSplitSize {
		return invalid(KeyMinSplitSize, "value %d out of range [%d, %d]", v.Bytes(), MinMinSplitSize, MaxMinSplitSize)
	}
	return nil
}

func validateByteRateValue(key string, v ByteRate) error {
	if v.BytesPerSec() < 0 {
		return invalid(key, "negative rate %d", v.BytesPerSec())
	}
	return nil
}

func validateDurationValue(key string, v algebraic.Duration, lo, hi time.Duration) error {
	if v.Std() < lo || v.Std() > hi {
		return invalid(key, "value %s out of range [%s, %s]", v.Std(), lo, hi)
	}
	return nil
}

func validateSeedRatioValue(v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return invalid(KeySeedRatio, "must be a finite non-negative number")
	}
	return nil
}

func validateSeedTimeValue(v SeedTime) error {
	if !v.IsValid() {
		return fmt.Errorf("%w: %s: %w", ErrInvalidOption, KeySeedTime, ErrInvalidSeedTime)
	}
	return nil
}

func validateProxyOverrideValue(v ProxyOverride) error {
	if !v.IsValid() {
		return fmt.Errorf("%w: %s: %w", ErrInvalidOption, KeyProxyOverride, ErrInvalidProxyOverride)
	}
	return nil
}

func validateChecksumValue(v Checksum) error {
	if !v.IsValid() {
		return fmt.Errorf("%w: %s: %w", ErrInvalidOption, KeyChecksum, ErrInvalidChecksum)
	}
	return nil
}

func validateFileSelectionValue(v FileSelection) error {
	if !v.IsValid() {
		return fmt.Errorf("%w: %s: %w", ErrInvalidOption, KeySelectFile, ErrInvalidFileSelection)
	}
	return nil
}

func validateHeadersValue(lines []string) error {
	for i, line := range lines {
		name, _, hasColon := strings.Cut(line, ":")
		if !hasColon || !isHTTPHeaderName(strings.TrimSpace(name)) {
			return invalid(KeyHeader, "line %d is not a valid \"Name: value\" header", i)
		}
		if err := validateText(KeyHeader, line); err != nil {
			return err
		}
	}
	return nil
}

func isHTTPHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0 {
			continue
		}
		return false
	}
	return true
}
