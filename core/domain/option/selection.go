package option

import (
	"cmp"
	"encoding"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

var (
	_ encoding.TextAppender    = FileSelection{}
	_ encoding.TextMarshaler   = FileSelection{}
	_ encoding.TextUnmarshaler = (*FileSelection)(nil)
)

const (
	MaxSelectableFileCount = 1 << 20
	MaxSelectableFileIndex = MaxSelectableFileCount - 1
	maxSelectionSpecLen    = 1 << 16
)

type IndexRange struct {
	Lo int
	Hi int
}

//kakera:opaque
//kakera:failclosed
type FileSelection struct {
	ranges []IndexRange
}

func ParseFileSelection(raw string) (FileSelection, error) {
	if raw == "" {
		return FileSelection{}, fmt.Errorf("%w: empty specification", ErrInvalidFileSelection)
	}
	if len(raw) > maxSelectionSpecLen {
		return FileSelection{}, fmt.Errorf("%w: specification exceeds %d bytes", ErrInvalidFileSelection, maxSelectionSpecLen)
	}
	var ranges []IndexRange
	for part := range strings.SplitSeq(raw, ",") {
		r, err := parseIndexRange(part)
		if err != nil {
			return FileSelection{}, err
		}
		ranges = append(ranges, r)
	}
	return FileSelection{ranges: normalizeRanges(ranges)}, nil
}

func FileSelectionFromRanges(ranges []IndexRange) (FileSelection, error) {
	if len(ranges) == 0 {
		return FileSelection{}, fmt.Errorf("%w: empty range list", ErrInvalidFileSelection)
	}
	cp := make([]IndexRange, len(ranges))
	for i, r := range ranges {
		if r.Lo < 0 || r.Lo > MaxSelectableFileIndex || r.Hi < 0 || r.Hi > MaxSelectableFileIndex {
			return FileSelection{}, fmt.Errorf("%w: range [%d, %d] out of bounds [0, %d]", ErrInvalidFileSelection, r.Lo, r.Hi, MaxSelectableFileIndex)
		}
		if r.Hi < r.Lo {
			return FileSelection{}, fmt.Errorf("%w: descending range [%d, %d]", ErrInvalidFileSelection, r.Lo, r.Hi)
		}
		cp[i] = r
	}
	return FileSelection{ranges: normalizeRanges(cp)}, nil
}

func FileSelectionFromIndices(indices []int) (FileSelection, error) {
	if len(indices) == 0 {
		return FileSelection{}, fmt.Errorf("%w: empty index list", ErrInvalidFileSelection)
	}
	ranges := make([]IndexRange, len(indices))
	for i, idx := range indices {
		if idx < 0 || idx > MaxSelectableFileIndex {
			return FileSelection{}, fmt.Errorf("%w: index %d out of range [0, %d]", ErrInvalidFileSelection, idx, MaxSelectableFileIndex)
		}
		ranges[i] = IndexRange{Lo: idx, Hi: idx}
	}
	return FileSelection{ranges: normalizeRanges(ranges)}, nil
}

func parseIndexRange(part string) (IndexRange, error) {
	loRaw, hiRaw, isRange := strings.Cut(part, "-")
	lo, err := parseFileIndex(loRaw)
	if err != nil {
		return IndexRange{}, err
	}
	if !isRange {
		return IndexRange{Lo: lo, Hi: lo}, nil
	}
	hi, err := parseFileIndex(hiRaw)
	if err != nil {
		return IndexRange{}, err
	}
	if hi < lo {
		return IndexRange{}, fmt.Errorf("%w: descending range %q", ErrInvalidFileSelection, part)
	}
	return IndexRange{Lo: lo, Hi: hi}, nil
}

func parseFileIndex(raw string) (int, error) {
	if raw == "" || len(raw) > 8 {
		return 0, fmt.Errorf("%w: invalid index %q", ErrInvalidFileSelection, raw)
	}
	n := 0
	for i := range len(raw) {
		c := raw[i]
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("%w: invalid index %q", ErrInvalidFileSelection, raw)
		}
		n = n*10 + int(c-'0')
	}
	if n < 0 || n > MaxSelectableFileIndex {
		return 0, fmt.Errorf("%w: index %d out of range [0, %d]", ErrInvalidFileSelection, n, MaxSelectableFileIndex)
	}
	return n, nil
}

func normalizeRanges(in []IndexRange) []IndexRange {
	slices.SortFunc(in, func(a, b IndexRange) int {
		if c := cmp.Compare(a.Lo, b.Lo); c != 0 {
			return c
		}
		return cmp.Compare(a.Hi, b.Hi)
	})
	out := make([]IndexRange, 0, len(in))
	for _, r := range in {
		if n := len(out); n > 0 && r.Lo <= out[n-1].Hi+1 {
			out[n-1].Hi = max(out[n-1].Hi, r.Hi)
			continue
		}
		out = append(out, r)
	}
	return out
}

func (s FileSelection) IsValid() bool {
	return len(s.ranges) > 0
}

func (s FileSelection) Ranges() []IndexRange {
	if len(s.ranges) == 0 {
		return nil
	}
	return slices.Clone(s.ranges)
}

func (s FileSelection) Contains(index int) bool {
	i, found := slices.BinarySearchFunc(s.ranges, index, func(r IndexRange, target int) int {
		switch {
		case r.Hi < target:
			return -1
		case r.Lo > target:
			return 1
		default:
			return 0
		}
	})
	return found && i < len(s.ranges)
}

func (s FileSelection) Count() int {
	total := 0
	for _, r := range s.ranges {
		total += r.Hi - r.Lo + 1
	}
	return total
}

func (s FileSelection) Equal(other FileSelection) bool {
	return s.IsValid() && slices.Equal(s.ranges, other.ranges)
}

func (s FileSelection) String() string {
	var b []byte
	for i, r := range s.ranges {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, int64(r.Lo), 10)
		if r.Hi != r.Lo {
			b = append(b, '-')
			b = strconv.AppendInt(b, int64(r.Hi), 10)
		}
	}
	return string(b)
}

func (s FileSelection) AppendText(b []byte) ([]byte, error) {
	if !s.IsValid() {
		return b, ErrInvalidFileSelection
	}
	return append(b, s.String()...), nil
}

func (s FileSelection) MarshalText() ([]byte, error) {
	return s.AppendText(nil)
}

func (s *FileSelection) UnmarshalText(text []byte) error {
	if s == nil {
		return ErrNilReceiver
	}
	parsed, err := ParseFileSelection(string(text))
	*s = parsed
	return err
}
