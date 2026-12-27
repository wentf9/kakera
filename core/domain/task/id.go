package task

import (
	"encoding"
	"fmt"
	"strconv"
)

var (
	_ encoding.TextAppender    = GID{}
	_ encoding.TextMarshaler   = GID{}
	_ encoding.TextUnmarshaler = (*GID)(nil)
)

const gidLen = 16

type TaskID int64

func (id TaskID) IsValid() bool {
	return id > 0
}

func (id TaskID) String() string {
	return strconv.FormatInt(int64(id), 10)
}

//kakera:opaque
//kakera:failclosed
type GID struct {
	raw string
}

func ParseGID(raw string) (GID, error) {
	if len(raw) != gidLen {
		return GID{}, fmt.Errorf("%w: length %d, want %d", ErrInvalidGID, len(raw), gidLen)
	}
	allZero := true
	for i := range len(raw) {
		c := raw[i]
		if !isLowerHex(c) {
			return GID{}, fmt.Errorf("%w: non-lowercase-hex byte at offset %d", ErrInvalidGID, i)
		}
		if c != '0' {
			allZero = false
		}
	}
	if allZero {
		return GID{}, fmt.Errorf("%w: all-zero gid is reserved", ErrInvalidGID)
	}
	return GID{raw: raw}, nil
}

func GIDFromTaskID(id TaskID) (GID, error) {
	if !id.IsValid() {
		return GID{}, fmt.Errorf("%w: %d", ErrInvalidTaskID, int64(id))
	}
	var buf [gidLen]byte
	v := uint64(id)
	for i := gidLen - 1; i >= 0; i-- {
		buf[i] = "0123456789abcdef"[v&0xf]
		v >>= 4
	}
	return GID{raw: string(buf[:])}, nil
}

func (g GID) IsValid() bool {
	return len(g.raw) == gidLen
}

func (g GID) String() string {
	return g.raw
}

func (g GID) Equal(other GID) bool {
	return g.IsValid() && g.raw == other.raw
}

func (g GID) AppendText(b []byte) ([]byte, error) {
	if !g.IsValid() {
		return b, ErrInvalidGID
	}
	return append(b, g.raw...), nil
}

func (g GID) MarshalText() ([]byte, error) {
	return g.AppendText(nil)
}

func (g *GID) UnmarshalText(text []byte) error {
	if g == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseGID(string(text))
	*g = parsed
	return err
}

func isLowerHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
}
