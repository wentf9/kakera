package task

import (
	"encoding"
	"fmt"
)

var (
	_ encoding.TextAppender    = ProtocolInvalid
	_ encoding.TextMarshaler   = ProtocolInvalid
	_ encoding.TextUnmarshaler = (*Protocol)(nil)
)

//kakera:failclosed
type Protocol uint8

// Protocol string values are persisted verbatim in SQLite tasks.protocol; do not rename.
const (
	ProtocolInvalid Protocol = iota
	ProtocolHTTP
	ProtocolBitTorrent
	ProtocolHLS
	ProtocolFTP
	ProtocolSFTP
	ProtocolWebDAV
	ProtocolS3
	ProtocolDASH
)

func AllProtocols() []Protocol {
	return []Protocol{
		ProtocolHTTP,
		ProtocolBitTorrent,
		ProtocolHLS,
		ProtocolFTP,
		ProtocolSFTP,
		ProtocolWebDAV,
		ProtocolS3,
		ProtocolDASH,
	}
}

func (p Protocol) IsValid() bool {
	return p >= ProtocolHTTP && p <= ProtocolDASH
}

func (p Protocol) String() string {
	switch p {
	case ProtocolHTTP:
		return "http"
	case ProtocolBitTorrent:
		return "bt"
	case ProtocolHLS:
		return "hls"
	case ProtocolFTP:
		return "ftp"
	case ProtocolSFTP:
		return "sftp"
	case ProtocolWebDAV:
		return "webdav"
	case ProtocolS3:
		return "s3"
	case ProtocolDASH:
		return "dash"
	default:
		return "invalid"
	}
}

func ParseProtocol(raw string) (Protocol, error) {
	for _, p := range AllProtocols() {
		if p.String() == raw {
			return p, nil
		}
	}
	return ProtocolInvalid, fmt.Errorf("%w: %q", ErrInvalidProtocol, raw)
}

func (p Protocol) AppendText(b []byte) ([]byte, error) {
	if !p.IsValid() {
		return b, fmt.Errorf("%w: %d", ErrInvalidProtocol, uint8(p))
	}
	return append(b, p.String()...), nil
}

func (p Protocol) MarshalText() ([]byte, error) {
	return p.AppendText(nil)
}

func (p *Protocol) UnmarshalText(text []byte) error {
	if p == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseProtocol(string(text))
	*p = parsed
	return err
}
