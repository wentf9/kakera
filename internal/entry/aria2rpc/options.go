package aria2rpc

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/engine"
)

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
