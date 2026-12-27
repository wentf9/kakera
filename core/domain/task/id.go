package task

import (
	"encoding"
	"fmt"
)

var (
	_ encoding.TextAppender    = TaskID(0)
	_ encoding.TextMarshaler   = TaskID(0)
	_ encoding.TextUnmarshaler = (*TaskID)(nil)
)

const (
	TaskIDHexLen = 16
	hexDigits    = "0123456789abcdef"
)

type TaskID int64

func ParseTaskID(raw string) (TaskID, error) {
	if len(raw) != TaskIDHexLen {
		return 0, fmt.Errorf("%w: length %d, want %d", ErrInvalidTaskID, len(raw), TaskIDHexLen)
	}
	if raw[0] < '0' || raw[0] > '7' {
		return 0, fmt.Errorf("%w: leading nibble must be '0'..'7'", ErrInvalidTaskID)
	}
	var v uint64
	for i := range TaskIDHexLen {
		d, ok := lowerHexVal(raw[i])
		if !ok {
			return 0, fmt.Errorf("%w: non-lowercase-hex byte at offset %d", ErrInvalidTaskID, i)
		}
		v = (v << 4) | uint64(d)
	}
	if v == 0 {
		return 0, fmt.Errorf("%w: all-zero task id is reserved", ErrInvalidTaskID)
	}
	return TaskID(v), nil
}

func TaskIDFromInt64(v int64) (TaskID, error) {
	if v <= 0 {
		return 0, fmt.Errorf("%w: %d", ErrInvalidTaskID, v)
	}
	return TaskID(v), nil
}

func (id TaskID) IsValid() bool {
	return id > 0
}

func (id TaskID) Int64() int64 {
	return int64(id)
}

func (id TaskID) String() string {
	if !id.IsValid() {
		return ""
	}
	buf := formatTaskIDHex(id)
	return string(buf[:])
}

func (id TaskID) AppendText(b []byte) ([]byte, error) {
	if !id.IsValid() {
		return b, ErrInvalidTaskID
	}
	buf := formatTaskIDHex(id)
	return append(b, buf[:]...), nil
}

func (id TaskID) MarshalText() ([]byte, error) {
	return id.AppendText(nil)
}

func (id *TaskID) UnmarshalText(text []byte) error {
	if id == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseTaskID(string(text))
	*id = parsed
	return err
}

func formatTaskIDHex(id TaskID) [TaskIDHexLen]byte {
	var buf [TaskIDHexLen]byte
	v := uint64(id)
	for i := TaskIDHexLen - 1; i >= 0; i-- {
		buf[i] = hexDigits[v&0xf]
		v >>= 4
	}
	return buf
}

func lowerHexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	default:
		return 0, false
	}
}
