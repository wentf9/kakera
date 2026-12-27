package option

import (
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
	MaxSelectableFileIndex = 1 << 20
	maxSelectionSpecLen    = 1 << 16
)

type indexRange struct {
	lo, hi int
}

//kakera:opaque
//kakera:failclosed
type FileSelection struct {
	ranges []indexRange
}

func ParseFileSelection(raw string) (FileSelection, error) {
	if raw == "" {
		return FileSelection{}, fmt.Errorf("%w: empty specification", ErrInvalidFileSelection)
	}
	if len(raw) > maxSelectionSpecLen {
		return FileSelection{}, fmt.Errorf("%w: specification exceeds %d bytes", ErrInvalidFileSelection, maxSelectionSpecLen)
	}
	var ranges []indexRange
	for part := range strings.SplitSeq(raw, ",") {
		r, err := parseIndexRange(part)
		if err != nil {
			return FileSelection{}, err
		}
		ranges = append(ranges, r)
	}
	return FileSelection{ranges: normalizeRanges(ranges)}, nil
}

func parseIndexRange(part string) (indexRange, error) {
	loRaw, hiRaw, isRange := strings.Cut(part, "-")
	lo, err := parseFileIndex(loRaw)
	if err != nil {
		return indexRange{}, err
	}
	if !isRange {
		return indexRange{lo: lo, hi: lo}, nil
	}
	hi, err := parseFileIndex(hiRaw)
	if err != nil {
		return indexRange{}, err
	}
	if hi < lo {
		return indexRange{}, fmt.Errorf("%w: descending range %q", ErrInvalidFileSelection, part)
	}
	return indexRange{lo: lo, hi: hi}, nil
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
	if n < 1 || n > MaxSelectableFileIndex {
		return 0, fmt.Errorf("%w: index %d out of range [1, %d]", ErrInvalidFileSelection, n, MaxSelectableFileIndex)
	}
	return n, nil
}

func normalizeRanges(in []indexRange) []indexRange {
	slices.SortFunc(in, func(a, b indexRange) int { return a.lo - b.lo })
	out := make([]indexRange, 0, len(in))
	for _, r := range in {
		if n := len(out); n > 0 && r.lo <= out[n-1].hi+1 {
			out[n-1].hi = max(out[n-1].hi, r.hi)
			continue
		}
		out = append(out, r)
	}
	return out
}

func (s FileSelection) IsValid() bool {
	return len(s.ranges) > 0
}

func (s FileSelection) Contains(index int) bool {
	i, found := slices.BinarySearchFunc(s.ranges, index, func(r indexRange, target int) int {
		switch {
		case r.hi < target:
			return -1
		case r.lo > target:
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
		total += r.hi - r.lo + 1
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
		b = strconv.AppendInt(b, int64(r.lo), 10)
		if r.hi != r.lo {
			b = append(b, '-')
			b = strconv.AppendInt(b, int64(r.hi), 10)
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
