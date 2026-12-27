package interval

import (
	"encoding/binary"
	"fmt"
	"math"
)

func (s Set) MarshalBinary() []byte {
	if len(s.ranges) == 0 {
		return nil
	}
	buf := make([]byte, len(s.ranges)*BinaryRangeSize)
	for i, r := range s.ranges {
		off := i * BinaryRangeSize
		binary.LittleEndian.PutUint64(buf[off:off+8], uint64(r.Start))
		binary.LittleEndian.PutUint64(buf[off+8:off+16], uint64(r.End))
	}
	return buf
}

func UnmarshalBinary(data []byte) (Set, error) {
	if len(data) == 0 {
		return Set{}, nil
	}
	if len(data)%BinaryRangeSize != 0 {
		return Set{}, fmt.Errorf("%w: got %d bytes", ErrInvalidBinaryLength, len(data))
	}
	count := len(data) / BinaryRangeSize
	if count > MaxBinaryRanges {
		return Set{}, fmt.Errorf("%w: %d exceeds limit %d", ErrTooManyRanges, count, MaxBinaryRanges)
	}
	ranges := make([]Range, count)
	for i := range count {
		off := i * BinaryRangeSize
		uStart := binary.LittleEndian.Uint64(data[off : off+8])
		uEnd := binary.LittleEndian.Uint64(data[off+8 : off+16])
		if uStart > math.MaxInt64 || uEnd > math.MaxInt64 {
			return Set{}, fmt.Errorf("%w: range %d [%d, %d)", ErrRangeOverflow, i, uStart, uEnd)
		}
		start, end := int64(uStart), int64(uEnd)
		if end <= start {
			return Set{}, fmt.Errorf("%w: range %d [%d, %d)", ErrInvalidRange, i, start, end)
		}
		if i > 0 && ranges[i-1].End >= start {
			return Set{}, fmt.Errorf("%w: range %d [%d, %d) not strictly after [%d, %d)",
				ErrUnnormalizedBinary, i, start, end, ranges[i-1].Start, ranges[i-1].End)
		}
		ranges[i] = Range{Start: start, End: end}
	}
	return Set{ranges: ranges}, nil
}
