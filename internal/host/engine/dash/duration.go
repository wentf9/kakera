package dash

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	secondsPerDay   = 24 * 3600
	secondsPerMonth = 30 * secondsPerDay
	secondsPerYear  = 365 * secondsPerDay
)

// ParseISO8601Duration 解析 MPEG-DASH MPD 使用的 ISO 8601 非负时长（如 "PT1H2M3.5S"、"P1DT0.5S"）。
// 仅接受非负有限时长，遇到非法格式、负值或数值溢出时 fail-closed 返回 ErrInvalidMPD。
func ParseISO8601Duration(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if len(s) < 2 || s[0] != 'P' {
		return 0, fmt.Errorf("%w: invalid ISO 8601 duration %q", ErrInvalidMPD, raw)
	}
	s = s[1:]
	if s == "" || s == "T" {
		return 0, fmt.Errorf("%w: empty ISO 8601 duration %q", ErrInvalidMPD, raw)
	}

	inTime := false
	hasComponent := false
	var totalSeconds float64

	for len(s) > 0 {
		if s[0] == 'T' {
			if inTime || len(s) == 1 {
				return 0, fmt.Errorf("%w: malformed ISO 8601 duration %q", ErrInvalidMPD, raw)
			}
			inTime = true
			s = s[1:]
			continue
		}
		val, unit, rest, err := readDurationComponent(s, raw)
		if err != nil {
			return 0, err
		}
		sec, err := durationComponentToSeconds(val, unit, inTime, raw)
		if err != nil {
			return 0, err
		}
		totalSeconds += sec
		if math.IsNaN(totalSeconds) || math.IsInf(totalSeconds, 0) || totalSeconds*float64(time.Second) > float64(math.MaxInt64) {
			return 0, fmt.Errorf("%w: ISO 8601 duration overflow %q", ErrInvalidMPD, raw)
		}
		hasComponent = true
		s = rest
	}
	if !hasComponent {
		return 0, fmt.Errorf("%w: ISO 8601 duration has no components %q", ErrInvalidMPD, raw)
	}
	return time.Duration(math.Round(totalSeconds * float64(time.Second))), nil
}

func readDurationComponent(s, raw string) (val float64, unit byte, rest string, err error) {
	i := 0
	dots := 0
	for i < len(s) {
		c := s[i]
		if c >= '0' && c <= '9' {
			i++
			continue
		}
		if c == '.' && dots == 0 {
			dots++
			i++
			continue
		}
		break
	}
	if i == 0 || i >= len(s) {
		return 0, 0, "", fmt.Errorf("%w: invalid ISO 8601 duration component in %q", ErrInvalidMPD, raw)
	}
	numStr := s[:i]
	if numStr == "." || numStr[0] == '.' || numStr[len(numStr)-1] == '.' {
		return 0, 0, "", fmt.Errorf("%w: invalid ISO 8601 duration number %q in %q", ErrInvalidMPD, numStr, raw)
	}
	v, parseErr := strconv.ParseFloat(numStr, 64)
	if parseErr != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, 0, "", fmt.Errorf("%w: invalid ISO 8601 duration number %q in %q", ErrInvalidMPD, numStr, raw)
	}
	return v, s[i], s[i+1:], nil
}

func durationComponentToSeconds(val float64, unit byte, inTime bool, raw string) (float64, error) {
	if !inTime {
		switch unit {
		case 'Y':
			return val * secondsPerYear, nil
		case 'M':
			return val * secondsPerMonth, nil
		case 'W':
			return val * 7 * secondsPerDay, nil
		case 'D':
			return val * secondsPerDay, nil
		default:
			return 0, fmt.Errorf("%w: invalid date designator %q in %q", ErrInvalidMPD, unit, raw)
		}
	}
	switch unit {
	case 'H':
		return val * 3600, nil
	case 'M':
		return val * 60, nil
	case 'S':
		return val, nil
	default:
		return 0, fmt.Errorf("%w: invalid time designator %q in %q", ErrInvalidMPD, unit, raw)
	}
}
