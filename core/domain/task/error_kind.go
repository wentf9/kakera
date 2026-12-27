package task

import (
	"encoding"
	"fmt"
)

var (
	_ encoding.TextAppender    = ErrorNone
	_ encoding.TextMarshaler   = ErrorNone
	_ encoding.TextUnmarshaler = (*ErrorKind)(nil)
)

//kakera:failclosed
type ErrorKind uint8

const (
	ErrorNone ErrorKind = iota
	ErrorUnknown
	ErrorTimeout
	ErrorNotFound
	ErrorNetwork
	ErrorSourceChanged
	ErrorInsufficientSpace
	ErrorFileConflict
	ErrorDiskIO
	ErrorRemoteFatal
	ErrorAuthFailed
	ErrorProtocol
	ErrorInvalidInput
	ErrorChecksumMismatch
	ErrorCanceled
)

func AllErrorKinds() []ErrorKind {
	return []ErrorKind{
		ErrorUnknown,
		ErrorTimeout,
		ErrorNotFound,
		ErrorNetwork,
		ErrorSourceChanged,
		ErrorInsufficientSpace,
		ErrorFileConflict,
		ErrorDiskIO,
		ErrorRemoteFatal,
		ErrorAuthFailed,
		ErrorProtocol,
		ErrorInvalidInput,
		ErrorChecksumMismatch,
		ErrorCanceled,
	}
}

func (k ErrorKind) IsValid() bool {
	return k >= ErrorNone && k <= ErrorCanceled
}

func (k ErrorKind) IsError() bool {
	return k >= ErrorUnknown && k <= ErrorCanceled
}

func (k ErrorKind) String() string {
	switch k {
	case ErrorNone:
		return ""
	case ErrorUnknown:
		return "unknown"
	case ErrorTimeout:
		return "timeout"
	case ErrorNotFound:
		return "not_found"
	case ErrorNetwork:
		return "network"
	case ErrorSourceChanged:
		return "source_changed"
	case ErrorInsufficientSpace:
		return "insufficient_space"
	case ErrorFileConflict:
		return "file_conflict"
	case ErrorDiskIO:
		return "disk_io"
	case ErrorRemoteFatal:
		return "remote_fatal"
	case ErrorAuthFailed:
		return "auth_failed"
	case ErrorProtocol:
		return "protocol"
	case ErrorInvalidInput:
		return "invalid_input"
	case ErrorChecksumMismatch:
		return "checksum_mismatch"
	case ErrorCanceled:
		return "canceled"
	default:
		return "invalid"
	}
}

func ParseErrorKind(raw string) (ErrorKind, error) {
	if raw == "" {
		return ErrorNone, nil
	}
	for _, k := range AllErrorKinds() {
		if k.String() == raw {
			return k, nil
		}
	}
	return ErrorNone, fmt.Errorf("%w: %q", ErrInvalidErrorKind, raw)
}

func (k ErrorKind) AppendText(b []byte) ([]byte, error) {
	if !k.IsValid() {
		return b, fmt.Errorf("%w: %d", ErrInvalidErrorKind, uint8(k))
	}
	if k == ErrorNone {
		return b, nil
	}
	return append(b, k.String()...), nil
}

func (k ErrorKind) MarshalText() ([]byte, error) {
	return k.AppendText(nil)
}

func (k *ErrorKind) UnmarshalText(text []byte) error {
	if k == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseErrorKind(string(text))
	*k = parsed
	return err
}
