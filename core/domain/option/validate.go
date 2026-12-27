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
	maxPassthroughKeyLen      = 64
	maxPassthroughEntries     = 512
)

func (l OptionLayer) Validate() error {
	errs := []error{
		validatePathOpt(KeyDir, l.Dir),
		validatePathOpt(KeyOut, l.Out),
		validatePathOpt(KeyTempDir, l.TempDir),
		validateIntRange(KeyMaxConnectionPerServer, l.MaxConnectionPerServer, 1, MaxConnectionsPerServer),
		validateIntRange(KeySplit, l.Split, 1, MaxSplit),
		validateMinSplitSize(l.MinSplitSize),
		validateByteRate(KeyMaxDownloadLimit, l.MaxDownloadLimit),
		validateByteRate(KeyMaxOverallDownloadLimit, l.MaxOverallDownloadLimit),
		validateByteRate(KeyMaxUploadLimit, l.MaxUploadLimit),
		validateByteRate(KeyMaxOverallUploadLimit, l.MaxOverallUploadLimit),
		validateIntRange(KeyMaxConcurrentDownloads, l.MaxConcurrentDownloads, 1, MaxConcurrentDownloadsCap),
		validateHeaders(l.Header),
		validateTextOpt(KeyAllProxy, l.AllProxy, true),
		validateTextOpt(KeyUserAgent, l.UserAgent, true),
		validateTextOpt(KeyReferer, l.Referer, true),
		validateValidity(KeyChecksum, l.Checksum),
		validateValidity(KeySelectFile, l.SelectFile),
		validateSeedRatio(l.SeedRatio),
		validateDurationRange(KeySeedTime, l.SeedTime, 0, time.Duration(math.MaxInt64)),
		validateIntRange(KeyMaxTries, l.MaxTries, 0, MaxTriesCap),
		validateDurationRange(KeyRetryWait, l.RetryWait, 0, MaxRetryWait),
		validateDurationRange(KeyTimeout, l.Timeout, time.Second, MaxTimeout),
		validateDurationRange(KeyConnectTimeout, l.ConnectTimeout, time.Second, MaxTimeout),
		validateByteRate(KeyLowestSpeedLimit, l.LowestSpeedLimit),
		validatePassthrough(l.LegacyPassthrough),
	}
	return errors.Join(errs...)
}

func (l OptionLayer) ValidateTaskScope() error {
	var errs []error
	if l.MaxOverallDownloadLimit.IsSome() {
		errs = append(errs, scopeErr(KeyMaxOverallDownloadLimit, "task"))
	}
	if l.MaxOverallUploadLimit.IsSome() {
		errs = append(errs, scopeErr(KeyMaxOverallUploadLimit, "task"))
	}
	if l.MaxConcurrentDownloads.IsSome() {
		errs = append(errs, scopeErr(KeyMaxConcurrentDownloads, "task"))
	}
	return errors.Join(append(errs, l.Validate())...)
}

func (l OptionLayer) ValidateGlobalScope() error {
	var errs []error
	if l.Out.IsSome() {
		errs = append(errs, scopeErr(KeyOut, "global"))
	}
	if l.Checksum.IsSome() {
		errs = append(errs, scopeErr(KeyChecksum, "global"))
	}
	if l.SelectFile.IsSome() {
		errs = append(errs, scopeErr(KeySelectFile, "global"))
	}
	return errors.Join(append(errs, l.Validate())...)
}

func (l OptionLayer) ValidateCategoryScope() error {
	var errs []error
	if l.MaxOverallDownloadLimit.IsSome() {
		errs = append(errs, scopeErr(KeyMaxOverallDownloadLimit, "category"))
	}
	if l.MaxOverallUploadLimit.IsSome() {
		errs = append(errs, scopeErr(KeyMaxOverallUploadLimit, "category"))
	}
	if l.MaxConcurrentDownloads.IsSome() {
		errs = append(errs, scopeErr(KeyMaxConcurrentDownloads, "category"))
	}
	if l.Out.IsSome() {
		errs = append(errs, scopeErr(KeyOut, "category"))
	}
	if l.Checksum.IsSome() {
		errs = append(errs, scopeErr(KeyChecksum, "category"))
	}
	if l.SelectFile.IsSome() {
		errs = append(errs, scopeErr(KeySelectFile, "category"))
	}
	return errors.Join(append(errs, l.Validate())...)
}

func scopeErr(key, scope string) error {
	return fmt.Errorf("%w: %s is not permitted in a %s layer", ErrOptionScope, key, scope)
}

func invalid(key, format string, args ...any) error {
	return fmt.Errorf("%w: %s: %s", ErrInvalidOption, key, fmt.Sprintf(format, args...))
}

func validatePathOpt(key string, o algebraic.Option[string]) error {
	v, ok := o.Get()
	if !ok {
		return nil
	}
	if v == "" {
		return invalid(key, "must not be empty")
	}
	return validateText(key, v)
}

func validateTextOpt(key string, o algebraic.Option[string], allowEmpty bool) error {
	v, ok := o.Get()
	if !ok {
		return nil
	}
	if v == "" && !allowEmpty {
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

func validateIntRange(key string, o algebraic.Option[int], lo, hi int) error {
	v, ok := o.Get()
	if ok && (v < lo || v > hi) {
		return invalid(key, "value %d out of range [%d, %d]", v, lo, hi)
	}
	return nil
}

func validateMinSplitSize(o algebraic.Option[ByteSize]) error {
	v, ok := o.Get()
	if ok && (v.Bytes() < MinMinSplitSize || v.Bytes() > MaxMinSplitSize) {
		return invalid(KeyMinSplitSize, "value %d out of range [%d, %d]", v.Bytes(), MinMinSplitSize, MaxMinSplitSize)
	}
	return nil
}

func validateByteRate(key string, o algebraic.Option[ByteRate]) error {
	v, ok := o.Get()
	if ok && v.BytesPerSec() < 0 {
		return invalid(key, "negative rate %d", v.BytesPerSec())
	}
	return nil
}

func validateDurationRange(key string, o algebraic.Option[algebraic.Duration], lo, hi time.Duration) error {
	v, ok := o.Get()
	if ok && (v.Std() < lo || v.Std() > hi) {
		return invalid(key, "value %s out of range [%s, %s]", v.Std(), lo, hi)
	}
	return nil
}

func validateSeedRatio(o algebraic.Option[float64]) error {
	v, ok := o.Get()
	if ok && (math.IsNaN(v) || math.IsInf(v, 0) || v < 0) {
		return invalid(KeySeedRatio, "must be a finite non-negative number")
	}
	return nil
}

type validatable interface{ IsValid() bool }

func validateValidity[T validatable](key string, o algebraic.Option[T]) error {
	v, ok := o.Get()
	if ok && !v.IsValid() {
		return invalid(key, "invalid value")
	}
	return nil
}

func validateHeaders(o algebraic.Option[[]string]) error {
	lines, ok := o.Get()
	if !ok {
		return nil
	}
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

func validatePassthrough(m map[string]string) error {
	if len(m) > maxPassthroughEntries {
		return fmt.Errorf("%w: more than %d entries", ErrForbiddenPassthroughKey, maxPassthroughEntries)
	}
	for k, v := range m {
		if !isPassthroughKeySyntax(k) {
			return fmt.Errorf("%w: malformed key %q", ErrForbiddenPassthroughKey, k)
		}
		if IsFirstClassKey(k) {
			return fmt.Errorf("%w: %q is a first-class option", ErrForbiddenPassthroughKey, k)
		}
		if IsReadOnlyRuntimeKey(k) {
			return fmt.Errorf("%w: option %q is read-only at runtime; configure via YAML", ErrInvalidOption, k)
		}
		if isPersistForbiddenKey(k) {
			return fmt.Errorf("%w: %q must never be persisted", ErrForbiddenPassthroughKey, k)
		}
		if len(v) > maxStringOptionLen || strings.IndexByte(v, 0) >= 0 {
			return fmt.Errorf("%w: value for %q exceeds %d bytes or contains NUL", ErrForbiddenPassthroughKey, k, maxStringOptionLen)
		}
	}
	return nil
}

func isPassthroughKeySyntax(k string) bool {
	if k == "" || len(k) > maxPassthroughKeyLen || k[0] == '-' {
		return false
	}
	for i := range len(k) {
		c := k[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func isPersistForbiddenKey(k string) bool {
	return isCredentialLikeKey(k)
}
