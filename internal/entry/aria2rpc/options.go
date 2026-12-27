package aria2rpc

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/engine"
)

func MapAria2ToOptionLayer(raw map[string]any) (option.OptionLayer, error) {
	layer, err := decodeAria2OptionMap(raw)
	if err != nil {
		return option.OptionLayer{}, err
	}
	if err := layer.Validate(); err != nil {
		return option.OptionLayer{}, wrapOptionError(err)
	}
	return layer, nil
}

func MapAria2ToTaskOptionLayer(raw map[string]any) (option.TaskOptionLayer, error) {
	layer, err := decodeAria2OptionMap(raw)
	if err != nil {
		return option.TaskOptionLayer{}, err
	}
	if err := layer.ValidateTaskScope(); err != nil {
		return option.TaskOptionLayer{}, wrapOptionError(err)
	}
	return layer, nil
}

func MapAria2ToGlobalOptionLayer(raw map[string]any) (option.GlobalOptionLayer, error) {
	layer, err := decodeAria2OptionMap(raw)
	if err != nil {
		return option.GlobalOptionLayer{}, err
	}
	if err := layer.ValidateGlobalScope(); err != nil {
		return option.GlobalOptionLayer{}, wrapOptionError(err)
	}
	return layer, nil
}

// MapOptionLayerToAria2 preserves explicit zeros (omitting None) and encodes seed-time in minutes vs retry-wait/timeout/connect-timeout in seconds per Aria2 spec.
func MapOptionLayerToAria2(layer option.OptionLayer) map[string]string {
	out := make(map[string]string)
	encodePassthroughOptions(out, layer.LegacyPassthrough)
	encodePathAndTransferOptions(out, layer)
	encodeNetworkAndIntegrityOptions(out, layer)
	encodeRetryAndBehaviorOptions(out, layer)
	return out
}

func MapEffectiveTaskOptionsToAria2(eff option.EffectiveTaskOptions) map[string]string {
	safe := eff.Redacted()
	out := make(map[string]string, 27+len(safe.LegacyPassthrough))
	encodePassthroughOptions(out, safe.LegacyPassthrough)
	setOptString(out, option.KeyDir, safe.Dir)
	setOptString(out, option.KeyOut, safe.Out)
	setOptString(out, option.KeyTempDir, safe.TempDir)
	out[option.KeyMaxConnectionPerServer] = strconv.Itoa(safe.MaxConnectionPerServer)
	out[option.KeySplit] = strconv.Itoa(safe.Split)
	out[option.KeyMinSplitSize] = safe.MinSplitSize.String()
	out[option.KeyMaxDownloadLimit] = safe.MaxDownloadLimit.String()
	out[option.KeyMaxUploadLimit] = safe.MaxUploadLimit.String()
	if len(safe.Header) > 0 {
		out[option.KeyHeader] = strings.Join(safe.Header, "\n")
	}
	setOptString(out, option.KeyAllProxy, safe.AllProxy)
	out[option.KeyUserAgent] = safe.UserAgent
	setOptString(out, option.KeyReferer, safe.Referer)
	if cs, ok := safe.Checksum.Get(); ok && cs.IsValid() {
		out[option.KeyChecksum] = cs.String()
	}
	if sel, ok := safe.SelectFile.Get(); ok && sel.IsValid() {
		out[option.KeySelectFile] = sel.String()
	}
	out[option.KeySeedRatio] = formatFloatOption(safe.SeedRatio)
	if st, ok := safe.SeedTime.Get(); ok {
		out[option.KeySeedTime] = formatMinutesDuration(st)
	}
	out[option.KeyMaxTries] = strconv.Itoa(safe.MaxTries)
	out[option.KeyRetryWait] = formatSecondsDuration(safe.RetryWait)
	out[option.KeyTimeout] = formatSecondsDuration(safe.Timeout)
	out[option.KeyConnectTimeout] = formatSecondsDuration(safe.ConnectTimeout)
	out[option.KeyLowestSpeedLimit] = safe.LowestSpeedLimit.String()
	out[option.KeyAutoFileRenaming] = strconv.FormatBool(safe.AutoFileRenaming)
	out[option.KeyAllowOverwrite] = strconv.FormatBool(safe.AllowOverwrite)
	out[option.KeyContinue] = strconv.FormatBool(safe.Continue)
	out[option.KeyCheckCertificate] = strconv.FormatBool(safe.CheckCertificate)
	out[option.KeySequentialDownload] = strconv.FormatBool(safe.SequentialDownload)
	return out
}

func MapGlobalOptionsSnapshotToAria2(snap engine.GlobalOptionsSnapshot) map[string]string {
	safe := snap.Redacted()
	out := MapEffectiveTaskOptionsToAria2(safe.Defaults)
	out[option.KeyMaxOverallDownloadLimit] = safe.Global.MaxOverallDownloadLimit.String()
	out[option.KeyMaxOverallUploadLimit] = safe.Global.MaxOverallUploadLimit.String()
	out[option.KeyMaxConcurrentDownloads] = strconv.Itoa(safe.Global.MaxConcurrentDownloads)
	return out
}

func decodeAria2OptionMap(raw map[string]any) (option.OptionLayer, error) {
	var layer option.OptionLayer
	if len(raw) == 0 {
		return layer, nil
	}
	for k, v := range raw {
		if err := applyAria2Option(&layer, k, v); err != nil {
			return option.OptionLayer{}, err
		}
	}
	return layer, nil
}

func applyAria2Option(layer *option.OptionLayer, key string, val any) error {
	if handled, err := applyPathAndTransferOption(layer, key, val); handled || err != nil {
		return err
	}
	if handled, err := applyNetworkAndIntegrityOption(layer, key, val); handled || err != nil {
		return err
	}
	if handled, err := applyRetryAndBehaviorOption(layer, key, val); handled || err != nil {
		return err
	}
	return applyLegacyPassthroughOption(layer, key, val)
}

func applyPathAndTransferOption(layer *option.OptionLayer, key string, val any) (bool, error) {
	switch key {
	case option.KeyDir:
		s, err := optAsString(key, val)
		if err != nil {
			return true, err
		}
		layer.Dir = algebraic.Some(s)
		return true, nil
	case option.KeyOut:
		s, err := optAsString(key, val)
		if err != nil {
			return true, err
		}
		layer.Out = algebraic.Some(s)
		return true, nil
	case option.KeyTempDir:
		s, err := optAsString(key, val)
		if err != nil {
			return true, err
		}
		layer.TempDir = algebraic.Some(s)
		return true, nil
	case option.KeyMaxConnectionPerServer:
		n, err := optAsInt(key, val)
		if err != nil {
			return true, err
		}
		layer.MaxConnectionPerServer = algebraic.Some(n)
		return true, nil
	case option.KeySplit:
		n, err := optAsInt(key, val)
		if err != nil {
			return true, err
		}
		layer.Split = algebraic.Some(n)
		return true, nil
	case option.KeyMinSplitSize:
		bs, err := optAsByteSize(key, val)
		if err != nil {
			return true, err
		}
		layer.MinSplitSize = algebraic.Some(bs)
		return true, nil
	case option.KeyMaxDownloadLimit:
		br, err := optAsByteRate(key, val)
		if err != nil {
			return true, err
		}
		layer.MaxDownloadLimit = algebraic.Some(br)
		return true, nil
	case option.KeyMaxOverallDownloadLimit:
		return setOptFrom(&layer.MaxOverallDownloadLimit, key, val, optAsByteRate)
	case option.KeyMaxUploadLimit:
		return setOptFrom(&layer.MaxUploadLimit, key, val, optAsByteRate)
	case option.KeyMaxOverallUploadLimit:
		return setOptFrom(&layer.MaxOverallUploadLimit, key, val, optAsByteRate)
	case option.KeyMaxConcurrentDownloads:
		n, err := optAsInt(key, val)
		if err != nil {
			return true, err
		}
		layer.MaxConcurrentDownloads = algebraic.Some(n)
		return true, nil
	default:
		return false, nil
	}
}

func applyNetworkAndIntegrityOption(layer *option.OptionLayer, key string, val any) (bool, error) {
	switch key {
	case option.KeyHeader:
		lines, err := optAsHeaders(val)
		if err != nil {
			return true, err
		}
		layer.Header = algebraic.Some(lines)
		return true, nil
	case option.KeyAllProxy:
		s, err := optAsString(key, val)
		if err != nil {
			return true, err
		}
		layer.AllProxy = algebraic.Some(s)
		return true, nil
	case option.KeyUserAgent:
		s, err := optAsString(key, val)
		if err != nil {
			return true, err
		}
		layer.UserAgent = algebraic.Some(s)
		return true, nil
	case option.KeyReferer:
		s, err := optAsString(key, val)
		if err != nil {
			return true, err
		}
		layer.Referer = algebraic.Some(s)
		return true, nil
	case option.KeyChecksum:
		s, err := optAsString(key, val)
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
		s, err := optAsString(key, val)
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
		f, err := optAsFloat(key, val)
		if err != nil {
			return true, err
		}
		layer.SeedRatio = algebraic.Some(f)
		return true, nil
	case option.KeySeedTime:
		d, err := optAsMinutesDuration(key, val)
		if err != nil {
			return true, err
		}
		layer.SeedTime = algebraic.Some(d)
		return true, nil
	default:
		return false, nil
	}
}

func applyRetryAndBehaviorOption(layer *option.OptionLayer, key string, val any) (bool, error) {
	switch key {
	case option.KeyMaxTries:
		n, err := optAsInt(key, val)
		if err != nil {
			return true, err
		}
		layer.MaxTries = algebraic.Some(n)
		return true, nil
	case option.KeyRetryWait:
		d, err := optAsSecondsDuration(key, val)
		if err != nil {
			return true, err
		}
		layer.RetryWait = algebraic.Some(d)
		return true, nil
	case option.KeyTimeout:
		d, err := optAsSecondsDuration(key, val)
		if err != nil {
			return true, err
		}
		layer.Timeout = algebraic.Some(d)
		return true, nil
	case option.KeyConnectTimeout:
		d, err := optAsSecondsDuration(key, val)
		if err != nil {
			return true, err
		}
		layer.ConnectTimeout = algebraic.Some(d)
		return true, nil
	case option.KeyLowestSpeedLimit:
		br, err := optAsByteRate(key, val)
		if err != nil {
			return true, err
		}
		layer.LowestSpeedLimit = algebraic.Some(br)
		return true, nil
	case option.KeyAutoFileRenaming:
		b, err := optAsBool(key, val)
		if err != nil {
			return true, err
		}
		layer.AutoFileRenaming = algebraic.Some(b)
		return true, nil
	case option.KeyAllowOverwrite:
		b, err := optAsBool(key, val)
		if err != nil {
			return true, err
		}
		layer.AllowOverwrite = algebraic.Some(b)
		return true, nil
	case option.KeyContinue:
		b, err := optAsBool(key, val)
		if err != nil {
			return true, err
		}
		layer.Continue = algebraic.Some(b)
		return true, nil
	case option.KeyCheckCertificate:
		b, err := optAsBool(key, val)
		if err != nil {
			return true, err
		}
		layer.CheckCertificate = algebraic.Some(b)
		return true, nil
	case option.KeySequentialDownload:
		b, err := optAsBool(key, val)
		if err != nil {
			return true, err
		}
		layer.SequentialDownload = algebraic.Some(b)
		return true, nil
	default:
		return false, nil
	}
}

func applyLegacyPassthroughOption(layer *option.OptionLayer, key string, val any) error {
	strVal, err := optAsPassthroughString(key, val)
	if err != nil {
		return err
	}
	if layer.LegacyPassthrough == nil {
		layer.LegacyPassthrough = make(map[string]string)
	}
	layer.LegacyPassthrough[key] = strVal
	return nil
}

func encodePathAndTransferOptions(out map[string]string, layer option.OptionLayer) {
	setOptString(out, option.KeyDir, layer.Dir)
	setOptString(out, option.KeyOut, layer.Out)
	setOptString(out, option.KeyTempDir, layer.TempDir)
	if v, ok := layer.MaxConnectionPerServer.Get(); ok {
		out[option.KeyMaxConnectionPerServer] = strconv.Itoa(v)
	}
	if v, ok := layer.Split.Get(); ok {
		out[option.KeySplit] = strconv.Itoa(v)
	}
	if v, ok := layer.MinSplitSize.Get(); ok {
		out[option.KeyMinSplitSize] = v.String()
	}
	if v, ok := layer.MaxDownloadLimit.Get(); ok {
		out[option.KeyMaxDownloadLimit] = v.String()
	}
	if v, ok := layer.MaxOverallDownloadLimit.Get(); ok {
		out[option.KeyMaxOverallDownloadLimit] = v.String()
	}
	if v, ok := layer.MaxUploadLimit.Get(); ok {
		out[option.KeyMaxUploadLimit] = v.String()
	}
	if v, ok := layer.MaxOverallUploadLimit.Get(); ok {
		out[option.KeyMaxOverallUploadLimit] = v.String()
	}
	if v, ok := layer.MaxConcurrentDownloads.Get(); ok {
		out[option.KeyMaxConcurrentDownloads] = strconv.Itoa(v)
	}
}

func encodeNetworkAndIntegrityOptions(out map[string]string, layer option.OptionLayer) {
	if v, ok := layer.Header.Get(); ok {
		out[option.KeyHeader] = strings.Join(v, "\n")
	}
	setOptString(out, option.KeyAllProxy, layer.AllProxy)
	setOptString(out, option.KeyUserAgent, layer.UserAgent)
	setOptString(out, option.KeyReferer, layer.Referer)
	if v, ok := layer.Checksum.Get(); ok && v.IsValid() {
		out[option.KeyChecksum] = v.String()
	}
	if v, ok := layer.SelectFile.Get(); ok && v.IsValid() {
		out[option.KeySelectFile] = v.String()
	}
	if v, ok := layer.SeedRatio.Get(); ok {
		out[option.KeySeedRatio] = formatFloatOption(v)
	}
	if v, ok := layer.SeedTime.Get(); ok {
		out[option.KeySeedTime] = formatMinutesDuration(v)
	}
}

func encodeRetryAndBehaviorOptions(out map[string]string, layer option.OptionLayer) {
	if v, ok := layer.MaxTries.Get(); ok {
		out[option.KeyMaxTries] = strconv.Itoa(v)
	}
	if v, ok := layer.RetryWait.Get(); ok {
		out[option.KeyRetryWait] = formatSecondsDuration(v)
	}
	if v, ok := layer.Timeout.Get(); ok {
		out[option.KeyTimeout] = formatSecondsDuration(v)
	}
	if v, ok := layer.ConnectTimeout.Get(); ok {
		out[option.KeyConnectTimeout] = formatSecondsDuration(v)
	}
	if v, ok := layer.LowestSpeedLimit.Get(); ok {
		out[option.KeyLowestSpeedLimit] = v.String()
	}
	if v, ok := layer.AutoFileRenaming.Get(); ok {
		out[option.KeyAutoFileRenaming] = strconv.FormatBool(v)
	}
	if v, ok := layer.AllowOverwrite.Get(); ok {
		out[option.KeyAllowOverwrite] = strconv.FormatBool(v)
	}
	if v, ok := layer.Continue.Get(); ok {
		out[option.KeyContinue] = strconv.FormatBool(v)
	}
	if v, ok := layer.CheckCertificate.Get(); ok {
		out[option.KeyCheckCertificate] = strconv.FormatBool(v)
	}
	if v, ok := layer.SequentialDownload.Get(); ok {
		out[option.KeySequentialDownload] = strconv.FormatBool(v)
	}
}

func encodePassthroughOptions(out, passthrough map[string]string) {
	if len(passthrough) == 0 {
		return
	}
	cloned := maps.Clone(passthrough)
	for k, v := range cloned {
		if isForbiddenCredentialKey(k) || option.IsReadOnlyRuntimeKey(k) {
			continue
		}
		out[k] = v
	}
}

func isForbiddenCredentialKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	if k == "rpc" || strings.HasPrefix(k, "rpc-") {
		return true
	}
	for _, marker := range []string{
		"passwd", "password", "secret", "token", "passkey", "credential", "cookie", "authorization",
	} {
		if strings.Contains(k, marker) {
			return true
		}
	}
	for seg := range strings.SplitSeq(k, "-") {
		if seg == "key" || seg == "keys" || seg == "user" {
			return true
		}
	}
	return false
}

func setOptFrom[T any](dst *algebraic.Option[T], key string, val any, parse func(string, any) (T, error)) (bool, error) {
	v, err := parse(key, val)
	if err != nil {
		return true, err
	}
	*dst = algebraic.Some(v)
	return true, nil
}

func setOptString(out map[string]string, key string, opt algebraic.Option[string]) {
	if v, ok := opt.Get(); ok {
		out[key] = v
	}
}

func wrapOptionError(err error) error {
	if errors.Is(err, option.ErrInvalidChecksum) {
		return fmt.Errorf("%w: %w", engine.ErrInvalidChecksum, err)
	}
	return fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
}

func optAsString(key string, val any) (string, error) {
	s, ok := val.(string)
	if !ok {
		return "", fmt.Errorf("%w: %s must be a string", engine.ErrInvalidOption, key)
	}
	return s, nil
}

func optAsInt(key string, val any) (int, error) {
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
		return 0, fmt.Errorf("%w: %s must be an integer or numeric string", engine.ErrInvalidOption, key)
	}
}

func optAsFloat(key string, val any) (float64, error) {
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
		return 0, fmt.Errorf("%w: %s must be a number or numeric string", engine.ErrInvalidOption, key)
	}
}

func optAsBool(key string, val any) (bool, error) {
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
			return false, fmt.Errorf("%w: %s must be \"true\" or \"false\"", engine.ErrInvalidOption, key)
		}
	default:
		return false, fmt.Errorf("%w: %s must be a boolean", engine.ErrInvalidOption, key)
	}
}

func optAsByteRate(key string, val any) (option.ByteRate, error) {
	switch v := val.(type) {
	case string:
		br, err := option.ParseByteRate(v)
		if err != nil {
			return option.UnlimitedByteRate(), fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, key, err)
		}
		return br, nil
	case int:
		br, err := option.NewByteRate(int64(v))
		if err != nil {
			return option.UnlimitedByteRate(), fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, key, err)
		}
		return br, nil
	case int64:
		br, err := option.NewByteRate(v)
		if err != nil {
			return option.UnlimitedByteRate(), fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, key, err)
		}
		return br, nil
	case float64:
		n, err := floatToExactInt64(key, v)
		if err != nil {
			return option.UnlimitedByteRate(), err
		}
		br, err := option.NewByteRate(n)
		if err != nil {
			return option.UnlimitedByteRate(), fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, key, err)
		}
		return br, nil
	default:
		return option.UnlimitedByteRate(), fmt.Errorf("%w: %s must be a byte-rate string or integer", engine.ErrInvalidOption, key)
	}
}

func optAsByteSize(key string, val any) (option.ByteSize, error) {
	var zero option.ByteSize
	switch v := val.(type) {
	case string:
		bs, err := option.ParseByteSize(v)
		if err != nil {
			return zero, fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, key, err)
		}
		return bs, nil
	case int:
		bs, err := option.NewByteSize(int64(v))
		if err != nil {
			return zero, fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, key, err)
		}
		return bs, nil
	case int64:
		bs, err := option.NewByteSize(v)
		if err != nil {
			return zero, fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, key, err)
		}
		return bs, nil
	case float64:
		n, err := floatToExactInt64(key, v)
		if err != nil {
			return zero, err
		}
		bs, err := option.NewByteSize(n)
		if err != nil {
			return zero, fmt.Errorf("%w: %s: %w", engine.ErrInvalidOption, key, err)
		}
		return bs, nil
	default:
		return zero, fmt.Errorf("%w: %s must be a byte-size string or integer", engine.ErrInvalidOption, key)
	}
}

func optAsHeaders(val any) ([]string, error) {
	switch v := val.(type) {
	case string:
		if v == "" {
			return []string{}, nil
		}
		return strings.Split(v, "\n"), nil
	case []string:
		if len(v) == 0 {
			return []string{}, nil
		}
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

func optAsMinutesDuration(key string, val any) (algebraic.Duration, error) {
	f, err := optAsFloat(key, val)
	if err != nil {
		return algebraic.ZeroDuration(), err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return algebraic.ZeroDuration(), fmt.Errorf("%w: %s must be a non-negative number of minutes", engine.ErrInvalidOption, key)
	}
	maxMinutes := float64(math.MaxInt64) / float64(time.Minute)
	if f >= maxMinutes {
		return algebraic.ZeroDuration(), fmt.Errorf("%w: %s overflows duration", engine.ErrInvalidOption, key)
	}
	ns := math.Round(f * float64(time.Minute))
	if ns < 0 || ns >= float64(math.MaxInt64) {
		return algebraic.ZeroDuration(), fmt.Errorf("%w: %s overflows duration", engine.ErrInvalidOption, key)
	}
	return algebraic.FromStdDuration(time.Duration(int64(ns))), nil
}

func optAsSecondsDuration(key string, val any) (algebraic.Duration, error) {
	n, err := optAsInt(key, val)
	if err != nil {
		return algebraic.ZeroDuration(), err
	}
	if n < 0 {
		return algebraic.ZeroDuration(), fmt.Errorf("%w: %s must be non-negative seconds", engine.ErrInvalidOption, key)
	}
	if int64(n) > math.MaxInt64/int64(time.Second) {
		return algebraic.ZeroDuration(), fmt.Errorf("%w: %s overflows duration", engine.ErrInvalidOption, key)
	}
	return algebraic.FromStdDuration(time.Duration(n) * time.Second), nil
}

func optAsPassthroughString(key string, val any) (string, error) {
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
		return "", fmt.Errorf("%w: %s must be a scalar string, number, or boolean", engine.ErrInvalidOption, key)
	}
}

func floatToExactInt64(key string, v float64) (int64, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
		return 0, fmt.Errorf("%w: %s must be an integer", engine.ErrInvalidOption, key)
	}
	if v < 0 || v >= float64(math.MaxInt64) {
		return 0, fmt.Errorf("%w: %s out of int64 range", engine.ErrInvalidOption, key)
	}
	return int64(v), nil
}

func formatFloatOption(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func formatMinutesDuration(d algebraic.Duration) string {
	std := d.Std()
	if std%time.Minute == 0 {
		return strconv.FormatInt(int64(std/time.Minute), 10)
	}
	return strconv.FormatFloat(std.Minutes(), 'f', -1, 64)
}

func formatSecondsDuration(d algebraic.Duration) string {
	return strconv.FormatInt(int64(d.Std()/time.Second), 10)
}

func extractTaskAddOptions(raw map[string]any) (option.TaskOptionLayer, bool, error) {
	if len(raw) == 0 {
		return option.TaskOptionLayer{}, false, nil
	}
	pauseVal, hasPause := raw["pause"]
	if !hasPause {
		opts, err := MapAria2ToTaskOptionLayer(raw)
		return opts, false, err
	}
	paused, err := optAsBool("pause", pauseVal)
	if err != nil {
		return option.TaskOptionLayer{}, false, err
	}
	filtered := make(map[string]any, len(raw)-1)
	for k, v := range raw {
		if k == "pause" {
			continue
		}
		filtered[k] = v
	}
	opts, err := MapAria2ToTaskOptionLayer(filtered)
	return opts, paused, err
}
