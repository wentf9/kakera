package interval

import "errors"

const (
	BinaryRangeSize = 16

	MaxBinaryRanges = 65536

	DefaultBitfieldPieceLength int64 = 1 << 20

	MaxBitfieldPieces = 4096
)

var (
	ErrInvalidRange = errors.New("interval: invalid byte range")

	ErrInvalidBinaryLength = errors.New("interval: invalid binary length")

	ErrRangeOverflow = errors.New("interval: range bound overflows int64")

	ErrUnnormalizedBinary = errors.New("interval: binary ranges are not strictly sorted and merged")

	ErrTooManyRanges = errors.New("interval: binary payload exceeds maximum range count")
)
