package option

import (
	"encoding"
	"fmt"

	"github.com/wentf9/kakera/core/domain/algebraic"
)

var (
	_ encoding.TextAppender    = SeedTime{}
	_ encoding.TextMarshaler   = SeedTime{}
	_ encoding.TextUnmarshaler = (*SeedTime)(nil)
)

//kakera:failclosed
type seedTimeKind uint8

const (
	seedTimeInvalid seedTimeKind = iota
	seedTimeUnlimited
	seedTimeDuration
)

//kakera:opaque
//kakera:failclosed
type SeedTime struct {
	kind seedTimeKind
	dur  algebraic.Duration
}

func SeedTimeUnlimited() SeedTime {
	return SeedTime{kind: seedTimeUnlimited}
}

func SeedTimeDuration(d algebraic.Duration) (SeedTime, error) {
	if d.IsNegative() {
		return SeedTime{}, fmt.Errorf("%w: negative duration %s", ErrInvalidSeedTime, d.String())
	}
	return SeedTime{
		kind: seedTimeDuration,
		dur:  d,
	}, nil
}

func ParseSeedTime(raw string) (SeedTime, error) {
	if raw == "unlimited" {
		return SeedTimeUnlimited(), nil
	}
	if raw == "" {
		return SeedTime{}, fmt.Errorf("%w: empty value", ErrInvalidSeedTime)
	}
	d, err := algebraic.ParseDuration(raw)
	if err != nil {
		return SeedTime{}, fmt.Errorf("%w: %w", ErrInvalidSeedTime, err)
	}
	return SeedTimeDuration(d)
}

func (s SeedTime) IsValid() bool {
	switch s.kind {
	case seedTimeUnlimited:
		return true
	case seedTimeDuration:
		return !s.dur.IsNegative()
	default:
		return false
	}
}

func (s SeedTime) IsUnlimited() bool {
	return s.kind == seedTimeUnlimited
}

func (s SeedTime) Duration() (algebraic.Duration, bool) {
	if s.kind != seedTimeDuration || s.dur.IsNegative() {
		return algebraic.ZeroDuration(), false
	}
	return s.dur, true
}

func (s SeedTime) Equal(other SeedTime) bool {
	if !s.IsValid() || !other.IsValid() || s.kind != other.kind {
		return false
	}
	switch s.kind {
	case seedTimeUnlimited:
		return true
	case seedTimeDuration:
		return s.dur.Equal(other.dur)
	default:
		return false
	}
}

func (s SeedTime) String() string {
	switch s.kind {
	case seedTimeUnlimited:
		return "unlimited"
	case seedTimeDuration:
		if s.dur.IsNegative() {
			return ""
		}
		return s.dur.String()
	default:
		return ""
	}
}

func (s SeedTime) AppendText(b []byte) ([]byte, error) {
	switch s.kind {
	case seedTimeUnlimited:
		return append(b, "unlimited"...), nil
	case seedTimeDuration:
		if s.dur.IsNegative() {
			return b, ErrInvalidSeedTime
		}
		return s.dur.AppendText(b)
	default:
		return b, ErrInvalidSeedTime
	}
}

func (s SeedTime) MarshalText() ([]byte, error) {
	return s.AppendText(nil)
}

func (s *SeedTime) UnmarshalText(text []byte) error {
	if s == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseSeedTime(string(text))
	*s = parsed
	return err
}
