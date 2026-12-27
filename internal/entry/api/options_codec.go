package api

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/engine"
)

func decodeByteRateJSONValue(field string, raw jsontext.Value) (option.ByteRate, bool, error) {
	if len(raw) == 0 || raw.Kind() == 'n' {
		return option.UnlimitedByteRate(), false, nil
	}
	switch raw.Kind() {
	case '"':
		var s string
		if err := jsonv2.Unmarshal(raw, &s); err != nil {
			return option.UnlimitedByteRate(), false, fmt.Errorf("%w: %s must be a valid byte-rate string", engine.ErrInvalidOption, field)
		}
		br, err := option.ParseByteRate(s)
		if err != nil {
			return option.UnlimitedByteRate(), false, fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, field, err)
		}
		return br, true, nil
	case '0':
		var n int64
		if err := jsonv2.Unmarshal(raw, &n); err != nil {
			return option.UnlimitedByteRate(), false, fmt.Errorf("%w: %s must be a non-negative integer", engine.ErrInvalidOption, field)
		}
		br, err := option.NewByteRate(n)
		if err != nil {
			return option.UnlimitedByteRate(), false, fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, field, err)
		}
		return br, true, nil
	default:
		return option.UnlimitedByteRate(), false, fmt.Errorf("%w: %s must be a byte-rate string or integer", engine.ErrInvalidOption, field)
	}
}

func decodeOptionLayerMap(raw map[string]any, taskScope bool) (option.OptionLayer, error) {
	var layer option.OptionLayer
	keys := slices.Sorted(maps.Keys(raw))
	seen := make(map[string]string, len(keys))
	for _, k := range keys {
		normKey := normalizeOptionKey(k)
		if prevKey, dup := seen[normKey]; dup {
			return option.OptionLayer{}, fmt.Errorf("%w: duplicate option %q (conflicting keys %q and %q)", engine.ErrInvalidOption, normKey, prevKey, k)
		}
		seen[normKey] = k
	}
	for _, k := range keys {
		normKey := normalizeOptionKey(k)
		if err := applyOptionMapEntry(&layer, normKey, raw[k]); err != nil {
			return option.OptionLayer{}, err
		}
	}
	if taskScope {
		if err := layer.ValidateTaskScope(); err != nil {
			return option.OptionLayer{}, wrapOptionErr(err)
		}
		return layer, nil
	}
	if err := layer.ValidateGlobalScope(); err != nil {
		return option.OptionLayer{}, wrapOptionErr(err)
	}
	return layer, nil
}

func NormalizeOptionKey(key string) string {
	return normalizeOptionKey(key)
}

func normalizeOptionKey(key string) string {
	return option.NormalizeKey(key)
}

func applyOptionMapEntry(layer *option.OptionLayer, key string, val any) error {
	if handled, err := applyTransferOptionEntry(layer, key, val); handled || err != nil {
		return err
	}
	if handled, err := applyNetworkOptionEntry(layer, key, val); handled || err != nil {
		return err
	}
	if handled, err := applyBehaviorOptionEntry(layer, key, val); handled || err != nil {
		return err
	}
	s, err := optScalarString(key, val)
	if err != nil {
		return err
	}
	if layer.LegacyPassthrough == nil {
		layer.LegacyPassthrough = make(map[string]string)
	}
	layer.LegacyPassthrough[key] = s
	return nil
}

func applyTransferOptionEntry(layer *option.OptionLayer, key string, val any) (bool, error) {
	switch key {
	case option.KeyDir:
		return setStringOpt(key, val, &layer.Dir)
	case option.KeyOut:
		return setStringOpt(key, val, &layer.Out)
	case option.KeyTempDir:
		return setStringOpt(key, val, &layer.TempDir)
	case option.KeyMaxConnectionPerServer:
		return setIntOpt(key, val, &layer.MaxConnectionPerServer)
	case option.KeySplit:
		return setIntOpt(key, val, &layer.Split)
	case option.KeyMinSplitSize:
		bs, err := optByteSize(key, val)
		if err != nil {
			return true, err
		}
		layer.MinSplitSize = algebraic.Some(bs)
		return true, nil
	case option.KeyMaxDownloadLimit:
		return setByteRateOpt(key, val, &layer.MaxDownloadLimit)
	case option.KeyMaxOverallDownloadLimit:
		return setByteRateOpt(key, val, &layer.MaxOverallDownloadLimit)
	case option.KeyMaxUploadLimit:
		return setByteRateOpt(key, val, &layer.MaxUploadLimit)
	case option.KeyMaxOverallUploadLimit:
		return setByteRateOpt(key, val, &layer.MaxOverallUploadLimit)
	case option.KeyMaxConcurrentDownloads:
		return setIntOpt(key, val, &layer.MaxConcurrentDownloads)
	default:
		return false, nil
	}
}

func applyNetworkOptionEntry(layer *option.OptionLayer, key string, val any) (bool, error) {
	switch key {
	case option.KeyHeader:
		lines, err := optHeaders(val)
		if err != nil {
			return true, err
		}
		layer.Header = algebraic.Some(lines)
		return true, nil
	case option.KeyAllProxy:
		return setStringOpt(key, val, &layer.AllProxy)
	case option.KeyUserAgent:
		return setStringOpt(key, val, &layer.UserAgent)
	case option.KeyReferer:
		return setStringOpt(key, val, &layer.Referer)
	case option.KeyChecksum:
		s, err := optString(key, val)
		if err != nil {
			return true, err
		}
		cs, err := option.ParseChecksum(s)
		if err != nil {
			return true, fmt.Errorf("%w: %w", engine.ErrInvalidChecksum, err)
		}
		layer.Checksum = algebraic.Some(cs)
		return true, nil
	case option.KeySelectFile:
		s, err := optString(key, val)
		if err != nil {
			return true, err
		}
		sel, err := option.ParseFileSelection(s)
		if err != nil {
			return true, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
		}
		layer.SelectFile = algebraic.Some(sel)
		return true, nil
	case option.KeySeedRatio:
		f, err := optFloat(key, val)
		if err != nil {
			return true, err
		}
		layer.SeedRatio = algebraic.Some(f)
		return true, nil
	case option.KeySeedTime:
		d, err := optMinutesDuration(key, val)
		if err != nil {
			return true, err
		}
		layer.SeedTime = algebraic.Some(d)
		return true, nil
	default:
		return false, nil
	}
}

func applyBehaviorOptionEntry(layer *option.OptionLayer, key string, val any) (bool, error) {
	switch key {
	case option.KeyMaxTries:
		return setIntOpt(key, val, &layer.MaxTries)
	case option.KeyRetryWait:
		return setSecondsDurationOpt(key, val, &layer.RetryWait)
	case option.KeyTimeout:
		return setSecondsDurationOpt(key, val, &layer.Timeout)
	case option.KeyConnectTimeout:
		return setSecondsDurationOpt(key, val, &layer.ConnectTimeout)
	case option.KeyLowestSpeedLimit:
		return setByteRateOpt(key, val, &layer.LowestSpeedLimit)
	case option.KeyAutoFileRenaming:
		return setBoolOpt(key, val, &layer.AutoFileRenaming)
	case option.KeyAllowOverwrite:
		return setBoolOpt(key, val, &layer.AllowOverwrite)
	case option.KeyContinue:
		return setBoolOpt(key, val, &layer.Continue)
	case option.KeyCheckCertificate:
		return setBoolOpt(key, val, &layer.CheckCertificate)
	case option.KeySequentialDownload:
		return setBoolOpt(key, val, &layer.SequentialDownload)
	default:
		return false, nil
	}
}

func mapEffectiveTaskOptionsToMap(eff option.EffectiveTaskOptions) map[string]any {
	safe := eff.Redacted()
	out := make(map[string]any, 27+len(safe.LegacyPassthrough))
	for k, v := range maps.Clone(safe.LegacyPassthrough) {
		if option.IsReadOnlyRuntimeKey(k) {
			continue
		}
		out[k] = v
	}
	if v, ok := safe.Dir.Get(); ok {
		out[option.KeyDir] = v
	}
	if v, ok := safe.Out.Get(); ok {
		out[option.KeyOut] = v
	}
	if v, ok := safe.TempDir.Get(); ok {
		out[option.KeyTempDir] = v
	}
	out[option.KeyMaxConnectionPerServer] = safe.MaxConnectionPerServer
	out[option.KeySplit] = safe.Split
	out[option.KeyMinSplitSize] = safe.MinSplitSize.String()
	out[option.KeyMaxDownloadLimit] = safe.MaxDownloadLimit.String()
	out[option.KeyMaxUploadLimit] = safe.MaxUploadLimit.String()
	if len(safe.Header) > 0 {
		out[option.KeyHeader] = safe.Header
	} else {
		out[option.KeyHeader] = []string{}
	}
	if v, ok := safe.AllProxy.Get(); ok {
		out[option.KeyAllProxy] = v
	}
	out[option.KeyUserAgent] = safe.UserAgent
	if v, ok := safe.Referer.Get(); ok {
		out[option.KeyReferer] = v
	}
	if cs, ok := safe.Checksum.Get(); ok && cs.IsValid() {
		out[option.KeyChecksum] = cs.String()
	}
	if sel, ok := safe.SelectFile.Get(); ok && sel.IsValid() {
		out[option.KeySelectFile] = sel.String()
	}
	out[option.KeySeedRatio] = safe.SeedRatio
	if st, ok := safe.SeedTime.Get(); ok {
		out[option.KeySeedTime] = st.String()
	}
	out[option.KeyMaxTries] = safe.MaxTries
	out[option.KeyRetryWait] = safe.RetryWait.String()
	out[option.KeyTimeout] = safe.Timeout.String()
	out[option.KeyConnectTimeout] = safe.ConnectTimeout.String()
	out[option.KeyLowestSpeedLimit] = safe.LowestSpeedLimit.String()
	out[option.KeyAutoFileRenaming] = safe.AutoFileRenaming
	out[option.KeyAllowOverwrite] = safe.AllowOverwrite
	out[option.KeyContinue] = safe.Continue
	out[option.KeyCheckCertificate] = safe.CheckCertificate
	out[option.KeySequentialDownload] = safe.SequentialDownload
	return out
}

func mapGlobalOptionsToMap(snap engine.GlobalOptionsSnapshot) map[string]any {
	safe := snap.Redacted()
	out := mapEffectiveTaskOptionsToMap(safe.Defaults)
	out[option.KeyMaxOverallDownloadLimit] = safe.Global.MaxOverallDownloadLimit.String()
	out[option.KeyMaxOverallUploadLimit] = safe.Global.MaxOverallUploadLimit.String()
	out[option.KeyMaxConcurrentDownloads] = safe.Global.MaxConcurrentDownloads
	return out
}

func setStringOpt(key string, val any, dst *algebraic.Option[string]) (bool, error) {
	s, err := optString(key, val)
	if err != nil {
		return true, err
	}
	*dst = algebraic.Some(s)
	return true, nil
}

func setIntOpt(key string, val any, dst *algebraic.Option[int]) (bool, error) {
	n, err := optInt(key, val)
	if err != nil {
		return true, err
	}
	*dst = algebraic.Some(n)
	return true, nil
}

func setBoolOpt(key string, val any, dst *algebraic.Option[bool]) (bool, error) {
	b, err := optBool(key, val)
	if err != nil {
		return true, err
	}
	*dst = algebraic.Some(b)
	return true, nil
}

func setByteRateOpt(key string, val any, dst *algebraic.Option[option.ByteRate]) (bool, error) {
	br, err := optByteRate(key, val)
	if err != nil {
		return true, err
	}
	*dst = algebraic.Some(br)
	return true, nil
}

func setSecondsDurationOpt(key string, val any, dst *algebraic.Option[algebraic.Duration]) (bool, error) {
	d, err := optSecondsDuration(key, val)
	if err != nil {
		return true, err
	}
	*dst = algebraic.Some(d)
	return true, nil
}

func wrapOptionErr(err error) error {
	if errors.Is(err, option.ErrInvalidChecksum) {
		return fmt.Errorf("%w: %w", engine.ErrInvalidChecksum, err)
	}
	return fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
}

func optString(key string, val any) (string, error) {
	s, ok := val.(string)
	if !ok {
		return "", fmt.Errorf("%w: %s must be a string", engine.ErrInvalidOption, key)
	}
	return s, nil
}

func optInt(key string, val any) (int, error) {
	switch v := val.(type) {
	case string:
		n, err := strconv.Atoi(v)
		if err != nil {
			return 0, fmt.Errorf("%w: %s must be an integer", engine.ErrInvalidOption, key)
		}
		return n, nil
	case int:
		return v, nil
	case int64:
		if v < math.MinInt || v > math.MaxInt {
			return 0, fmt.Errorf("%w: %s overflows int", engine.ErrInvalidOption, key)
		}
		return int(v), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < float64(math.MinInt) || v >= float64(math.MaxInt) {
			return 0, fmt.Errorf("%w: %s must be an integer", engine.ErrInvalidOption, key)
		}
		return int(v), nil
	default:
		return 0, fmt.Errorf("%w: %s must be an integer", engine.ErrInvalidOption, key)
	}
}

func optFloat(key string, val any) (float64, error) {
	switch v := val.(type) {
	case string:
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return 0, fmt.Errorf("%w: %s must be a number", engine.ErrInvalidOption, key)
		}
		return f, nil
	case float64:
		return v, nil
	case int:
		return float64(v), nil
	case int64:
		return float64(v), nil
	default:
		return 0, fmt.Errorf("%w: %s must be a number", engine.ErrInvalidOption, key)
	}
}

func optBool(key string, val any) (bool, error) {
	switch v := val.(type) {
	case bool:
		return v, nil
	case string:
		switch v {
		case "true":
			return true, nil
		case "false":
			return false, nil
		default:
			return false, fmt.Errorf("%w: %s must be true or false", engine.ErrInvalidOption, key)
		}
	default:
		return false, fmt.Errorf("%w: %s must be a boolean", engine.ErrInvalidOption, key)
	}
}

func optByteRate(key string, val any) (option.ByteRate, error) {
	switch v := val.(type) {
	case string:
		br, err := option.ParseByteRate(v)
		if err != nil {
			return option.UnlimitedByteRate(), fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, key, err)
		}
		return br, nil
	case int:
		return newCheckedByteRate(key, int64(v))
	case int64:
		return newCheckedByteRate(key, v)
	case float64:
		n, err := exactInt64(key, v)
		if err != nil {
			return option.UnlimitedByteRate(), err
		}
		return newCheckedByteRate(key, n)
	default:
		return option.UnlimitedByteRate(), fmt.Errorf("%w: %s must be a byte-rate string or integer", engine.ErrInvalidOption, key)
	}
}

func newCheckedByteRate(key string, n int64) (option.ByteRate, error) {
	br, err := option.NewByteRate(n)
	if err != nil {
		return option.UnlimitedByteRate(), fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, key, err)
	}
	return br, nil
}

func optByteSize(key string, val any) (option.ByteSize, error) {
	var zero option.ByteSize
	switch v := val.(type) {
	case string:
		bs, err := option.ParseByteSize(v)
		if err != nil {
			return zero, fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, key, err)
		}
		return bs, nil
	case int:
		return newCheckedByteSize(key, int64(v))
	case int64:
		return newCheckedByteSize(key, v)
	case float64:
		n, err := exactInt64(key, v)
		if err != nil {
			return zero, err
		}
		return newCheckedByteSize(key, n)
	default:
		return zero, fmt.Errorf("%w: %s must be a byte-size string or integer", engine.ErrInvalidOption, key)
	}
}

func newCheckedByteSize(key string, n int64) (option.ByteSize, error) {
	var zero option.ByteSize
	bs, err := option.NewByteSize(n)
	if err != nil {
		return zero, fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, key, err)
	}
	return bs, nil
}

func optHeaders(val any) ([]string, error) {
	switch v := val.(type) {
	case string:
		if v == "" {
			return []string{}, nil
		}
		return strings.Split(v, "\n"), nil
	case []string:
		out := make([]string, len(v))
		copy(out, v)
		return out, nil
	case []any:
		out := make([]string, len(v))
		for i, elem := range v {
			s, ok := elem.(string)
			if !ok {
				return nil, fmt.Errorf("%w: header[%d] must be a string", engine.ErrInvalidOption, i)
			}
			out[i] = s
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: header must be a string or string array", engine.ErrInvalidOption)
	}
}

func optMinutesDuration(key string, val any) (algebraic.Duration, error) {
	if s, ok := val.(string); ok {
		if d, err := algebraic.ParseDuration(s); err == nil {
			if d.IsNegative() {
				return algebraic.ZeroDuration(), fmt.Errorf("%w: %s must be non-negative", engine.ErrInvalidOption, key)
			}
			return d, nil
		}
	}
	f, err := optFloat(key, val)
	if err != nil {
		return algebraic.ZeroDuration(), err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f >= float64(math.MaxInt64)/float64(time.Minute) {
		return algebraic.ZeroDuration(), fmt.Errorf("%w: %s must be a non-negative duration", engine.ErrInvalidOption, key)
	}
	return algebraic.FromStdDuration(time.Duration(int64(math.Round(f * float64(time.Minute))))), nil
}

func optSecondsDuration(key string, val any) (algebraic.Duration, error) {
	if s, ok := val.(string); ok {
		if d, err := algebraic.ParseDuration(s); err == nil {
			if d.IsNegative() {
				return algebraic.ZeroDuration(), fmt.Errorf("%w: %s must be non-negative", engine.ErrInvalidOption, key)
			}
			return d, nil
		}
	}
	n, err := optInt(key, val)
	if err != nil {
		return algebraic.ZeroDuration(), err
	}
	if n < 0 || int64(n) > math.MaxInt64/int64(time.Second) {
		return algebraic.ZeroDuration(), fmt.Errorf("%w: %s must be non-negative seconds", engine.ErrInvalidOption, key)
	}
	return algebraic.FromStdDuration(time.Duration(n) * time.Second), nil
}

func optScalarString(key string, val any) (string, error) {
	switch v := val.(type) {
	case string:
		return v, nil
	case bool:
		return strconv.FormatBool(v), nil
	case int:
		return strconv.Itoa(v), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return "", fmt.Errorf("%w: %s must be a finite number", engine.ErrInvalidOption, key)
		}
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	default:
		return "", fmt.Errorf("%w: %s must be a scalar value", engine.ErrInvalidOption, key)
	}
}

func exactInt64(key string, v float64) (int64, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v < 0 || v >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("%w: %s must be a non-negative integer", engine.ErrInvalidOption, key)
	}
	return int64(v), nil
}
