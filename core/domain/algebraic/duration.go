package algebraic

import (
	"cmp"
	"encoding"
	"fmt"
	"math"
	"time"
)

var (
	_ encoding.TextAppender    = Duration{}
	_ encoding.TextMarshaler   = Duration{}
	_ encoding.TextUnmarshaler = (*Duration)(nil)
)

// Duration wraps time.Duration because Go 1.27 encoding/json/v2 rejects bare time.Duration with SemanticError; wrap in Option[Duration] or FirstWins[Duration] to distinguish unset from 0s.
//
//kakera:opaque
type Duration struct {
	raw time.Duration
}

func ZeroDuration() Duration {
	return Duration{}
}

func FromStdDuration(d time.Duration) Duration {
	return Duration{raw: d}
}

func ParseDuration(raw string) (Duration, error) {
	if raw == "" {
		return Duration{}, fmt.Errorf("%w: duration must not be empty", ErrInvalidDuration)
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return Duration{}, fmt.Errorf("%w: %w", ErrInvalidDuration, err)
	}
	return Duration{raw: d}, nil
}

func (d Duration) Std() time.Duration {
	return d.raw
}

func (d Duration) String() string {
	return d.raw.String()
}

func (d Duration) IsZero() bool {
	return d.raw == 0
}

func (d Duration) IsPositive() bool {
	return d.raw > 0
}

func (d Duration) IsNegative() bool {
	return d.raw < 0
}

func (d Duration) Equal(other Duration) bool {
	return d.raw == other.raw
}

func (d Duration) Compare(other Duration) int {
	return cmp.Compare(d.raw, other.raw)
}

func (d Duration) CheckedAdd(other Duration) (Duration, error) {
	a, b := int64(d.raw), int64(other.raw)
	if b > 0 && a > math.MaxInt64-b {
		return Duration{}, ErrDurationOverflow
	}
	if b < 0 && a < math.MinInt64-b {
		return Duration{}, ErrDurationOverflow
	}
	return Duration{raw: time.Duration(a + b)}, nil
}

func (d Duration) AppendText(b []byte) ([]byte, error) {
	return append(b, d.raw.String()...), nil
}

func (d Duration) MarshalText() ([]byte, error) {
	return d.AppendText(nil)
}

func (d *Duration) UnmarshalText(text []byte) error {
	if d == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseDuration(string(text))
	if err != nil {
		*d = Duration{}
		return err
	}
	*d = parsed
	return nil
}
