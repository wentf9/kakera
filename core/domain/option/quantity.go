package option

import (
	"encoding"
	"fmt"
	"math"
	"strconv"
)

var (
	_ encoding.TextAppender    = ByteRate{}
	_ encoding.TextMarshaler   = ByteRate{}
	_ encoding.TextUnmarshaler = (*ByteRate)(nil)
	_ encoding.TextAppender    = ByteSize{}
	_ encoding.TextMarshaler   = ByteSize{}
	_ encoding.TextUnmarshaler = (*ByteSize)(nil)
)

const (
	KiB = int64(1) << 10
	MiB = int64(1) << 20
	GiB = int64(1) << 30
	TiB = int64(1) << 40

	kib = KiB
	mib = MiB
	gib = GiB
)

//kakera:opaque
type ByteRate struct {
	bps int64
}

func UnlimitedByteRate() ByteRate {
	return ByteRate{}
}

func NewByteRate(bytesPerSec int64) (ByteRate, error) {
	if bytesPerSec < 0 {
		return ByteRate{}, fmt.Errorf("%w: negative value %d", ErrInvalidByteRate, bytesPerSec)
	}
	return ByteRate{bps: bytesPerSec}, nil
}

func ParseByteRate(raw string) (ByteRate, error) {
	n, err := parseByteQuantity(raw)
	if err != nil {
		return ByteRate{}, fmt.Errorf("%w: %w", ErrInvalidByteRate, err)
	}
	return ByteRate{bps: n}, nil
}

func (r ByteRate) BytesPerSec() int64 {
	return r.bps
}

func (r ByteRate) IsUnlimited() bool {
	return r.bps == 0
}

func (r ByteRate) Equal(other ByteRate) bool {
	return r.bps == other.bps
}

func (r ByteRate) String() string {
	return strconv.FormatInt(r.bps, 10)
}

func (r ByteRate) AppendText(b []byte) ([]byte, error) {
	return strconv.AppendInt(b, r.bps, 10), nil
}

func (r ByteRate) MarshalText() ([]byte, error) {
	return r.AppendText(nil)
}

func (r *ByteRate) UnmarshalText(text []byte) error {
	if r == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseByteRate(string(text))
	*r = parsed
	return err
}

//kakera:opaque
type ByteSize struct {
	n int64
}

func NewByteSize(n int64) (ByteSize, error) {
	if n < 0 {
		return ByteSize{}, fmt.Errorf("%w: negative value %d", ErrInvalidByteSize, n)
	}
	return ByteSize{n: n}, nil
}

func ParseByteSize(raw string) (ByteSize, error) {
	n, err := parseByteQuantity(raw)
	if err != nil {
		return ByteSize{}, fmt.Errorf("%w: %w", ErrInvalidByteSize, err)
	}
	return ByteSize{n: n}, nil
}

func (s ByteSize) Bytes() int64 {
	return s.n
}

func (s ByteSize) Equal(other ByteSize) bool {
	return s.n == other.n
}

func (s ByteSize) String() string {
	return strconv.FormatInt(s.n, 10)
}

func (s ByteSize) AppendText(b []byte) ([]byte, error) {
	return strconv.AppendInt(b, s.n, 10), nil
}

func (s ByteSize) MarshalText() ([]byte, error) {
	return s.AppendText(nil)
}

func (s *ByteSize) UnmarshalText(text []byte) error {
	if s == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseByteSize(string(text))
	*s = parsed
	return err
}

func parseByteQuantity(raw string) (int64, error) {
	if raw == "" {
		return 0, fmt.Errorf("empty value")
	}
	digits, mult := raw, int64(1)
	switch raw[len(raw)-1] {
	case 'K', 'k':
		digits, mult = raw[:len(raw)-1], kib
	case 'M', 'm':
		digits, mult = raw[:len(raw)-1], mib
	case 'G', 'g':
		digits, mult = raw[:len(raw)-1], gib
	}
	if digits == "" {
		return 0, fmt.Errorf("missing digits in %q", raw)
	}
	var n int64
	for i := range len(digits) {
		c := digits[i]
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("invalid character %q in %q", c, raw)
		}
		d := int64(c - '0')
		if n > (math.MaxInt64-d)/10 {
			return 0, fmt.Errorf("value %q overflows int64", raw)
		}
		n = n*10 + d
	}
	if n > math.MaxInt64/mult {
		return 0, fmt.Errorf("value %q overflows int64", raw)
	}
	return n * mult, nil
}
