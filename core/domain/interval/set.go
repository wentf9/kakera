package interval

import (
	"cmp"
	"fmt"
	"slices"
)

type Range struct {
	Start int64
	End   int64
}

func (r Range) IsValid() bool {
	return r.Start >= 0 && r.End > r.Start
}

func (r Range) Len() int64 {
	if !r.IsValid() {
		return 0
	}
	return r.End - r.Start
}

type Set struct {
	ranges []Range
}

func Empty() Set {
	return Set{}
}

func New(ranges ...Range) (Set, error) {
	if len(ranges) == 0 {
		return Set{}, nil
	}
	for i, r := range ranges {
		if !r.IsValid() {
			return Set{}, fmt.Errorf("%w: index %d [%d, %d)", ErrInvalidRange, i, r.Start, r.End)
		}
	}
	sorted := slices.Clone(ranges)
	slices.SortFunc(sorted, func(a, b Range) int {
		if c := cmp.Compare(a.Start, b.Start); c != 0 {
			return c
		}
		return cmp.Compare(a.End, b.End)
	})
	merged := make([]Range, 0, len(sorted))
	cur := sorted[0]
	for _, r := range sorted[1:] {
		if r.Start <= cur.End {
			if r.End > cur.End {
				cur.End = r.End
			}
			continue
		}
		merged = append(merged, cur)
		cur = r
	}
	merged = append(merged, cur)
	return Set{ranges: merged}, nil
}

func (s Set) Add(start, end int64) (Set, error) {
	if start < 0 || end < start {
		return Set{}, fmt.Errorf("%w: [%d, %d)", ErrInvalidRange, start, end)
	}
	if start == end || s.ContainsRange(start, end) {
		return s, nil
	}
	n := len(s.ranges)
	out := make([]Range, 0, n+1)
	i := 0
	for i < n && s.ranges[i].End < start {
		out = append(out, s.ranges[i])
		i++
	}
	mergedStart, mergedEnd := start, end
	for i < n && s.ranges[i].Start <= mergedEnd {
		if s.ranges[i].Start < mergedStart {
			mergedStart = s.ranges[i].Start
		}
		if s.ranges[i].End > mergedEnd {
			mergedEnd = s.ranges[i].End
		}
		i++
	}
	out = append(out, Range{Start: mergedStart, End: mergedEnd})
	out = append(out, s.ranges[i:]...)
	return Set{ranges: out}, nil
}

func (s Set) Ranges() []Range {
	if len(s.ranges) == 0 {
		return nil
	}
	return slices.Clone(s.ranges)
}

func (s Set) Len() int {
	return len(s.ranges)
}

func (s Set) IsEmpty() bool {
	return len(s.ranges) == 0
}

func (s Set) TotalCovered() int64 {
	var total int64
	for _, r := range s.ranges {
		total += r.End - r.Start
	}
	return total
}

func (s Set) ContainsRange(start, end int64) bool {
	if start < 0 || end <= start || len(s.ranges) == 0 {
		return false
	}
	idx := s.firstRangeStartingAfter(start)
	if idx == 0 {
		return false
	}
	return s.ranges[idx-1].End >= end
}

func (s Set) firstRangeStartingAfter(start int64) int {
	lo, hi := 0, len(s.ranges)
	for lo < hi {
		mid := lo + (hi-lo)/2
		if s.ranges[mid].Start <= start {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

func (s Set) Missing(total int64) []Range {
	if total <= 0 {
		return nil
	}
	var missing []Range
	cursor := int64(0)
	for _, r := range s.ranges {
		if r.Start >= total {
			break
		}
		if r.Start > cursor {
			missing = append(missing, Range{Start: cursor, End: r.Start})
		}
		if r.End > cursor {
			cursor = r.End
		}
		if cursor >= total {
			return missing
		}
	}
	if cursor < total {
		missing = append(missing, Range{Start: cursor, End: total})
	}
	return missing
}

func (s Set) Equal(other Set) bool {
	return slices.Equal(s.ranges, other.ranges)
}
