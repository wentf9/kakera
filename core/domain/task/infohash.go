package task

import (
	"encoding"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

var (
	_ encoding.TextAppender    = InfoHash{}
	_ encoding.TextMarshaler   = InfoHash{}
	_ encoding.TextUnmarshaler = (*InfoHash)(nil)
)

const (
	infoHashV1Bytes = 20
	infoHashV2Bytes = 32
)

var ErrInvalidInfoHash = errors.New("task: invalid info hash")

//kakera:opaque
//kakera:failclosed
type InfoHash struct {
	hex string
}

func ParseInfoHash(raw string) (InfoHash, error) {
	var b []byte
	var err error
	switch len(raw) {
	case infoHashV1Bytes * 2, infoHashV2Bytes * 2:
		b, err = hex.DecodeString(raw)
	case 32:
		b, err = base32.StdEncoding.DecodeString(strings.ToUpper(raw))
	default:
		return InfoHash{}, fmt.Errorf("%w: unsupported length %d", ErrInvalidInfoHash, len(raw))
	}
	if err != nil {
		return InfoHash{}, fmt.Errorf("%w: %w", ErrInvalidInfoHash, err)
	}
	return InfoHashFromBytes(b)
}

func InfoHashFromBytes(b []byte) (InfoHash, error) {
	if len(b) != infoHashV1Bytes && len(b) != infoHashV2Bytes {
		return InfoHash{}, fmt.Errorf("%w: digest must be 20 or 32 bytes, got %d", ErrInvalidInfoHash, len(b))
	}
	allZero := true
	for _, c := range b {
		if c != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return InfoHash{}, fmt.Errorf("%w: all-zero digest", ErrInvalidInfoHash)
	}
	return InfoHash{hex: hex.EncodeToString(b)}, nil
}

func (h InfoHash) IsValid() bool {
	return len(h.hex) == infoHashV1Bytes*2 || len(h.hex) == infoHashV2Bytes*2
}

func (h InfoHash) Version() int {
	switch len(h.hex) {
	case infoHashV1Bytes * 2:
		return 1
	case infoHashV2Bytes * 2:
		return 2
	default:
		return 0
	}
}

func (h InfoHash) Bytes() []byte {
	if !h.IsValid() {
		return nil
	}
	b := make([]byte, len(h.hex)/2)
	for i := range b {
		b[i] = hexNibble(h.hex[2*i])<<4 | hexNibble(h.hex[2*i+1])
	}
	return b
}

func (h InfoHash) String() string {
	return h.hex
}

func (h InfoHash) Equal(other InfoHash) bool {
	return h.IsValid() && h.hex == other.hex
}

func (h InfoHash) AppendText(b []byte) ([]byte, error) {
	if !h.IsValid() {
		return b, ErrInvalidInfoHash
	}
	return append(b, h.hex...), nil
}

func (h InfoHash) MarshalText() ([]byte, error) {
	return h.AppendText(nil)
}

func (h *InfoHash) UnmarshalText(text []byte) error {
	if h == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseInfoHash(string(text))
	*h = parsed
	return err
}

func hexNibble(c byte) byte {
	if c >= 'a' {
		return c - 'a' + 10
	}
	return c - '0'
}
