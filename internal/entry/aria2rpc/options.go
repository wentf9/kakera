package aria2rpc

import (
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
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/engine"
)

const (
	optDir                    = "dir"
	optOut                    = "out"
	optTempDir                = "temp-dir"
	optAllProxy               = "all-proxy"
	optChecksum               = "checksum"
	optSelectFile             = "select-file"
	optMaxConnectionPerServer = "max-connection-per-server"
	optSplit                  = "split"
	optMinSplitSize           = "min-split-size"
	optMaxDownloadLimit       = "max-download-limit"
	optMaxUploadLimit         = "max-upload-limit"
	optHeader                 = "header"
	optUserAgent              = "user-agent"
	optReferer                = "referer"
	optSeedRatio              = "seed-ratio"
	optSeedTime               = "seed-time"
	optMaxTries               = "max-tries"
	optRetryWait              = "retry-wait"
	optTimeout                = "timeout"
	optConnectTimeout         = "connect-timeout"
	optLowestSpeedLimit       = "lowest-speed-limit"
	optAutoFileRenaming       = "auto-file-renaming"
	optAllowOverwrite         = "allow-overwrite"
	optContinue               = "continue"
	optCheckCertificate       = "check-certificate"
	optBTSequential           = "bt-sequential"
	maxAria2SelectFileLen     = 1 << 16
)

// MapAria2ToTaskOptions parses Aria2 kebab-case per-task options for task creation into option.TaskOptions.
func MapAria2ToTaskOptions(raw map[string]any) (option.TaskOptions, error) {
	patch, err := MapAria2ToTaskOptionsPatch(raw)
	if err != nil {
		return option.TaskOptions{}, err
	}
	var base option.TaskOptions
	opts := base.ApplyPatch(patch)
	if err := opts.Validate(); err != nil {
		return option.TaskOptions{}, wrapOptionError(err)
	}
	return opts, nil
}

// MapAria2ToTaskOptionsPatch parses Aria2 kebab-case per-task options into option.TaskOptionsPatch.
// Unknown, global-only, or credential keys fail closed with engine.ErrInvalidOption.
func MapAria2ToTaskOptionsPatch(raw map[string]any) (option.TaskOptionsPatch, error) {
	var patch option.TaskOptionsPatch
	if len(raw) == 0 {
		return patch, nil
	}
	appliers := [3]func(*option.TaskOptionsPatch, string, any) (bool, error){
		applyTaskPathTransferPatch,
		applyTaskNetworkIntegrityPatch,
		applyTaskRetryBehaviorPatch,
	}
	for _, k := range slices.Sorted(maps.Keys(raw)) {
		v := raw[k]
		matched := false
		for _, apply := range appliers {
			ok, err := apply(&patch, k, v)
			if err != nil {
				return option.TaskOptionsPatch{}, err
			}
			if ok {
				matched = true
				break
			}
		}
		if !matched {
			if isForbiddenCredentialKey(k) {
				return option.TaskOptionsPatch{}, fmt.Errorf("%w: forbidden option %q", engine.ErrInvalidOption, redact.Text(k))
			}
			return option.TaskOptionsPatch{}, fmt.Errorf("%w: unsupported task option %q", engine.ErrInvalidOption, redact.Text(k))
		}
	}
	if err := patch.Validate(); err != nil {
		return option.TaskOptionsPatch{}, wrapOptionError(err)
	}
	return patch, nil
}

func applyTaskPathTransferPatch(p *option.TaskOptionsPatch, key string, val any) (bool, error) {
	switch key {
	case optDir:
		return setTaskPatchFrom(&p.Dir, key, val, optAsString)
	case optOut:
		return setTaskPatchFrom(&p.Out, key, val, optAsString)
	case optTempDir:
		return setTaskPatchFrom(&p.TempDir, key, val, optAsString)
	case optMaxConnectionPerServer:
		return setTaskPatchFrom(&p.MaxConnectionPerServer, key, val, optAsInt)
	case optSplit:
		return setTaskPatchFrom(&p.Split, key, val, optAsInt)
	case optMinSplitSize:
		return setTaskPatchFrom(&p.MinSplitSize, key, val, optAsByteSize)
	case optMaxDownloadLimit:
		return setTaskPatchFrom(&p.MaxDownloadLimit, key, val, optAsByteRate)
	case optMaxUploadLimit:
		return setTaskPatchFrom(&p.MaxUploadLimit, key, val, optAsByteRate)
	default:
		return false, nil
	}
}

func applyTaskNetworkIntegrityPatch(p *option.TaskOptionsPatch, key string, val any) (bool, error) {
	switch key {
	case optHeader:
		lines, err := optAsHeaders(val)
		if err != nil {
			return true, err
		}
		p.Header = algebraic.SetPatch(lines)
		return true, nil
	case optAllProxy:
		s, err := optAsString(key, val)
		if err != nil {
			return true, err
		}
		if s == "" {
			p.ProxyOverride = algebraic.SetPatch(option.DirectProxyOverride())
			return true, nil
		}
		po, err := option.ParseProxyOverride(s)
		if err != nil {
			return true, fmt.Errorf("%w: invalid %s", engine.ErrInvalidOption, key)
		}
		p.ProxyOverride = algebraic.SetPatch(po)
		return true, nil
	case optUserAgent:
		return setTaskPatchFrom(&p.UserAgent, key, val, optAsString)
	case optReferer:
		return setTaskPatchFrom(&p.Referer, key, val, optAsString)
	case optChecksum:
		s, err := optAsString(key, val)
		if err != nil {
			return true, err
		}
		cs, err := option.ParseChecksum(s)
		if err != nil {
			return true, fmt.Errorf("%w: %w", engine.ErrInvalidChecksum, err)
		}
		p.Checksum = algebraic.SetPatch(cs)
		return true, nil
	case optSelectFile:
		s, err := optAsString(key, val)
		if err != nil {
			return true, err
		}
		sel, err := parseAria2FileSelection(s)
		if err != nil {
			return true, err
		}
		p.SelectFile = algebraic.SetPatch(sel)
		return true, nil
	case optSeedRatio:
		return setTaskPatchFrom(&p.SeedRatio, key, val, optAsFloat)
	case optSeedTime:
		d, err := optAsMinutesDuration(key, val)
		if err != nil {
			return true, err
		}
		st, err := option.SeedTimeDuration(d)
		if err != nil {
			return true, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
		}
		p.SeedTime = algebraic.SetPatch(st)
		return true, nil
	default:
		return false, nil
	}
}

func applyTaskRetryBehaviorPatch(p *option.TaskOptionsPatch, key string, val any) (bool, error) {
	switch key {
	case optMaxTries:
		return setTaskPatchFrom(&p.MaxTries, key, val, optAsInt)
	case optRetryWait:
		return setTaskPatchFrom(&p.RetryWait, key, val, optAsSecondsDuration)
	case optTimeout:
		return setTaskPatchFrom(&p.Timeout, key, val, optAsSecondsDuration)
	case optConnectTimeout:
		return setTaskPatchFrom(&p.ConnectTimeout, key, val, optAsSecondsDuration)
	case optLowestSpeedLimit:
		return setTaskPatchFrom(&p.LowestSpeedLimit, key, val, optAsByteRate)
	case optAutoFileRenaming:
		return setTaskPatchFrom(&p.AutoFileRenaming, key, val, optAsBool)
	case optAllowOverwrite:
		return setTaskPatchFrom(&p.AllowOverwrite, key, val, optAsBool)
	case optContinue:
		return setTaskPatchFrom(&p.Continue, key, val, optAsBool)
	case optCheckCertificate:
		return setTaskPatchFrom(&p.CheckCertificate, key, val, optAsBool)
	case optBTSequential:
		return setTaskPatchFrom(&p.SequentialDownload, key, val, optAsBool)
	default:
		return false, nil
	}
}

func setTaskPatchFrom[T any](dst *algebraic.Patch[T], key string, val any, parse func(string, any) (T, error)) (bool, error) {
	v, err := parse(key, val)
	if err != nil {
		return true, err
	}
	*dst = algebraic.SetPatch(v)
	return true, nil
}

// MapEffectiveTaskOptionsToAria2 projects redacted effective per-task options to Aria2 kebab-case strings.
func MapEffectiveTaskOptionsToAria2(eff option.EffectiveTaskOptions) map[string]string {
	safe := eff.Redacted()
	out := make(map[string]string, 26)
	setOptStr(out, optDir, safe.Dir)
	setOptStr(out, optOut, safe.Out)
	setOptStr(out, optTempDir, safe.TempDir)
	out[optMaxConnectionPerServer] = strconv.Itoa(safe.MaxConnectionPerServer)
	out[optSplit] = strconv.Itoa(safe.Split)
	out[optMinSplitSize] = safe.MinSplitSize.String()
	out[optMaxDownloadLimit] = safe.MaxDownloadLimit.String()
	out[optMaxUploadLimit] = safe.MaxUploadLimit.String()
	if len(safe.Header) > 0 {
		out[optHeader] = strings.Join(safe.Header, "\n")
	}
	if po, ok := safe.ProxyOverride.Get(); ok {
		if po.IsDirect() {
			out[optAllProxy] = ""
		} else if u, ok := po.URL(); ok {
			out[optAllProxy] = u
		}
	}
	out[optUserAgent] = safe.UserAgent
	if safe.Referer != "" {
		out[optReferer] = safe.Referer
	}
	if cs, ok := safe.Checksum.Get(); ok && cs.IsValid() {
		out[optChecksum] = cs.String()
	}
	if sel, ok := safe.SelectFile.Get(); ok && sel.IsValid() {
		out[optSelectFile] = formatAria2FileSelection(sel)
	}
	out[optSeedRatio] = formatFloatOption(safe.SeedRatio)
	if dur, ok := safe.SeedTime.Duration(); ok {
		out[optSeedTime] = formatMinutesDuration(dur)
	}
	out[optMaxTries] = strconv.Itoa(safe.MaxTries)
	out[optRetryWait] = formatSecondsDuration(safe.RetryWait)
	out[optTimeout] = formatSecondsDuration(safe.Timeout)
	out[optConnectTimeout] = formatSecondsDuration(safe.ConnectTimeout)
	out[optLowestSpeedLimit] = safe.LowestSpeedLimit.String()
	out[optAutoFileRenaming] = strconv.FormatBool(safe.AutoFileRenaming)
	out[optAllowOverwrite] = strconv.FormatBool(safe.AllowOverwrite)
	out[optContinue] = strconv.FormatBool(safe.Continue)
	out[optCheckCertificate] = strconv.FormatBool(safe.CheckCertificate)
	out[optBTSequential] = strconv.FormatBool(safe.SequentialDownload)
	return out
}

func setOptStr(out map[string]string, key string, opt algebraic.Option[string]) {
	if v, ok := opt.Get(); ok {
		out[key] = v
	}
}

// parseAria2FileSelection parses Aria2's 1-based [1, MaxSelectableFileCount] select-file grammar into 0-based FileSelection.
func parseAria2FileSelection(raw string) (option.FileSelection, error) {
	var zero option.FileSelection
	if raw == "" || len(raw) > maxAria2SelectFileLen {
		return zero, fmt.Errorf("%w: invalid select-file", engine.ErrInvalidOption)
	}
	parts := strings.Split(raw, ",")
	ranges := make([]option.IndexRange, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			return zero, fmt.Errorf("%w: empty select-file entry", engine.ErrInvalidOption)
		}
		loRaw, hiRaw, isRange := strings.Cut(part, "-")
		lo, err := parseAria2OneBasedIndex(loRaw)
		if err != nil {
			return zero, err
		}
		hi := lo
		if isRange {
			hi, err = parseAria2OneBasedIndex(hiRaw)
			if err != nil {
				return zero, err
			}
			if hi < lo {
				return zero, fmt.Errorf("%w: descending select-file range %d-%d", engine.ErrInvalidOption, lo, hi)
			}
		}
		ranges = append(ranges, option.IndexRange{Lo: lo - 1, Hi: hi - 1})
	}
	sel, err := option.FileSelectionFromRanges(ranges)
	if err != nil {
		return zero, fmt.Errorf("%w: %w", engine.ErrInvalidOption, err)
	}
	return sel, nil
}

func parseAria2OneBasedIndex(raw string) (int, error) {
	if raw == "" {
		return 0, fmt.Errorf("%w: empty select-file index", engine.ErrInvalidOption)
	}
	for i := range len(raw) {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, fmt.Errorf("%w: invalid select-file index", engine.ErrInvalidOption)
		}
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > option.MaxSelectableFileCount {
		return 0, fmt.Errorf("%w: select-file index out of range [1, %d]", engine.ErrInvalidOption, option.MaxSelectableFileCount)
	}
	return n, nil
}

// formatAria2FileSelection converts a 0-based core FileSelection back into Aria2's 1-based select-file syntax.
func formatAria2FileSelection(sel option.FileSelection) string {
	ranges := sel.Ranges()
	if len(ranges) == 0 {
		return ""
	}
	var b []byte
	for i, r := range ranges {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, int64(r.Lo+1), 10)
		if r.Hi != r.Lo {
			b = append(b, '-')
			b = strconv.AppendInt(b, int64(r.Hi+1), 10)
		}
	}
	return string(b)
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

func extractTaskAddOptions(raw map[string]any) (option.TaskOptions, bool, error) {
	if len(raw) == 0 {
		return option.TaskOptions{}, false, nil
	}
	pauseVal, hasPause := raw["pause"]
	if !hasPause {
		opts, err := MapAria2ToTaskOptions(raw)
		return opts, false, err
	}
	paused, err := optAsBool("pause", pauseVal)
	if err != nil {
		return option.TaskOptions{}, false, err
	}
	filtered := make(map[string]any, len(raw)-1)
	for k, v := range raw {
		if k == "pause" {
			continue
		}
		filtered[k] = v
	}
	opts, err := MapAria2ToTaskOptions(filtered)
	return opts, paused, err
}
