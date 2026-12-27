package interval

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func TestRangeValidityAndLen(t *testing.T) {
	if (Range{}).IsValid() || (Range{}).Len() != 0 {
		t.Fatal("zero Range must be invalid with Len 0")
	}
	if (Range{Start: -1, End: 5}).IsValid() || (Range{Start: -1, End: 5}).Len() != 0 {
		t.Fatal("negative start must be invalid")
	}
	if (Range{Start: 10, End: 10}).IsValid() || (Range{Start: 10, End: 5}).IsValid() {
		t.Fatal("end <= start must be invalid")
	}
	r := Range{Start: 10, End: 25}
	if !r.IsValid() || r.Len() != 15 {
		t.Fatalf("valid range = (%v, len=%d)", r.IsValid(), r.Len())
	}
	maxR := Range{Start: 0, End: math.MaxInt64}
	if !maxR.IsValid() || maxR.Len() != math.MaxInt64 {
		t.Fatalf("MaxInt64 range failed: valid=%v len=%d", maxR.IsValid(), maxR.Len())
	}
}

func TestSetNewAddImmutabilityAndDefensiveCopy(t *testing.T) {
	var zero Set
	if !zero.IsEmpty() || zero.Len() != 0 || zero.TotalCovered() != 0 || zero.Ranges() != nil {
		t.Fatalf("zero Set unexpected state: empty=%v len=%d cov=%d", zero.IsEmpty(), zero.Len(), zero.TotalCovered())
	}
	if !zero.Equal(Empty()) {
		t.Fatal("zero Set must equal Empty()")
	}

	empty, err := New()
	if err != nil || !empty.Equal(zero) {
		t.Fatalf("New() = (%v, %v)", empty, err)
	}

	if _, err := New(Range{Start: 0, End: 0}); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("New empty range err = %v, want %v", err, ErrInvalidRange)
	}
	if _, err := New(Range{Start: -1, End: 10}); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("New negative start err = %v, want %v", err, ErrInvalidRange)
	}
	if _, err := New(Range{Start: 10, End: 5}); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("New inverted range err = %v, want %v", err, ErrInvalidRange)
	}

	input := []Range{{Start: 20, End: 30}, {Start: 0, End: 10}, {Start: 10, End: 15}, {Start: 5, End: 12}}
	origInput := slices.Clone(input)
	s, err := New(input...)
	if err != nil {
		t.Fatalf("New valid ranges failed: %v", err)
	}
	if !slices.Equal(input, origInput) {
		t.Fatal("New mutated caller input slice")
	}
	want := []Range{{Start: 0, End: 15}, {Start: 20, End: 30}}
	if !slices.Equal(s.Ranges(), want) || s.Len() != 2 || s.TotalCovered() != 25 || s.IsEmpty() {
		t.Fatalf("New merged = %v (cov=%d), want %v", s.Ranges(), s.TotalCovered(), want)
	}

	gotRanges := s.Ranges()
	gotRanges[0].End = 999
	if s.Ranges()[0].End != 15 {
		t.Fatal("Ranges() leaked mutable internal slice")
	}

	bridged, err := s.Add(15, 20)
	if err != nil {
		t.Fatalf("Add bridge failed: %v", err)
	}
	if !slices.Equal(s.Ranges(), want) {
		t.Fatalf("Add mutated original set: got %v, want %v", s.Ranges(), want)
	}
	if !slices.Equal(bridged.Ranges(), []Range{{Start: 0, End: 30}}) || bridged.TotalCovered() != 30 {
		t.Fatalf("bridged = %v", bridged.Ranges())
	}

	same, err := s.Add(10, 10)
	if err != nil || !same.Equal(s) {
		t.Fatalf("Add(10,10) = (%v, %v)", same.Ranges(), err)
	}
	same2, err := s.Add(2, 8)
	if err != nil || !same2.Equal(s) {
		t.Fatalf("idempotent Add(2,8) = (%v, %v)", same2.Ranges(), err)
	}
	if _, err := s.Add(-1, 5); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("Add(-1, 5) err = %v, want %v", err, ErrInvalidRange)
	}
	if _, err := s.Add(8, 3); !errors.Is(err, ErrInvalidRange) {
		t.Fatalf("Add(8, 3) err = %v, want %v", err, ErrInvalidRange)
	}
}

func TestSetContainsRangeAndMissing(t *testing.T) {
	s, err := New(Range{Start: 10, End: 20}, Range{Start: 30, End: 50}, Range{Start: 80, End: 120})
	if err != nil {
		t.Fatal(err)
	}

	containsTrue := [][2]int64{
		{10, 20}, {10, 11}, {15, 20}, {30, 50}, {35, 45}, {80, 120},
	}
	for _, r := range containsTrue {
		if !s.ContainsRange(r[0], r[1]) {
			t.Errorf("ContainsRange(%d, %d) = false, want true", r[0], r[1])
		}
	}

	containsFalse := [][2]int64{
		{-1, 5}, {0, 0}, {10, 10}, {15, 12},
		{0, 10}, {9, 11}, {10, 21}, {20, 30}, {15, 35}, {49, 51}, {119, 121}, {120, 130},
	}
	for _, r := range containsFalse {
		if s.ContainsRange(r[0], r[1]) {
			t.Errorf("ContainsRange(%d, %d) = true, want false", r[0], r[1])
		}
	}
	if Empty().ContainsRange(0, 1) || Empty().ContainsRange(0, 0) {
		t.Fatal("Empty set must not contain any range")
	}

	if got := s.Missing(0); got != nil {
		t.Fatalf("Missing(0) = %v, want nil", got)
	}
	if got := s.Missing(-10); got != nil {
		t.Fatalf("Missing(-10) = %v, want nil", got)
	}
	if got := Empty().Missing(100); !slices.Equal(got, []Range{{Start: 0, End: 100}}) {
		t.Fatalf("Empty.Missing(100) = %v", got)
	}
	want100 := []Range{{Start: 0, End: 10}, {Start: 20, End: 30}, {Start: 50, End: 80}}
	if got := s.Missing(100); !slices.Equal(got, want100) {
		t.Fatalf("s.Missing(100) = %v, want %v", got, want100)
	}
	want40 := []Range{{Start: 0, End: 10}, {Start: 20, End: 30}}
	if got := s.Missing(40); !slices.Equal(got, want40) {
		t.Fatalf("s.Missing(40) = %v, want %v", got, want40)
	}
	want150 := []Range{{Start: 0, End: 10}, {Start: 20, End: 30}, {Start: 50, End: 80}, {Start: 120, End: 150}}
	if got := s.Missing(150); !slices.Equal(got, want150) {
		t.Fatalf("s.Missing(150) = %v, want %v", got, want150)
	}

	full, err := New(Range{Start: 0, End: 100})
	if err != nil {
		t.Fatal(err)
	}
	if got := full.Missing(100); got != nil {
		t.Fatalf("full.Missing(100) = %v, want nil", got)
	}
	if got := full.Missing(50); got != nil {
		t.Fatalf("overcovered.Missing(50) = %v, want nil", got)
	}
}

func TestBinaryCodecRoundTripAndValidation(t *testing.T) {
	if blob := Empty().MarshalBinary(); blob != nil {
		t.Fatalf("Empty().MarshalBinary() = %x, want nil", blob)
	}
	decEmpty, err := UnmarshalBinary(nil)
	if err != nil || !decEmpty.IsEmpty() {
		t.Fatalf("UnmarshalBinary(nil) = (%v, %v)", decEmpty, err)
	}
	decEmpty2, err := UnmarshalBinary([]byte{})
	if err != nil || !decEmpty2.IsEmpty() {
		t.Fatalf("UnmarshalBinary(empty) = (%v, %v)", decEmpty2, err)
	}

	s, err := New(Range{Start: 0, End: 1024}, Range{Start: 4096, End: math.MaxInt64})
	if err != nil {
		t.Fatal(err)
	}
	blob := s.MarshalBinary()
	if len(blob) != 2*BinaryRangeSize {
		t.Fatalf("MarshalBinary len = %d, want %d", len(blob), 2*BinaryRangeSize)
	}
	if got := binary.LittleEndian.Uint64(blob[0:8]); got != 0 {
		t.Fatalf("range 0 start = %d, want 0", got)
	}
	if got := binary.LittleEndian.Uint64(blob[8:16]); got != 1024 {
		t.Fatalf("range 0 end = %d, want 1024", got)
	}
	if got := binary.LittleEndian.Uint64(blob[16:24]); got != 4096 {
		t.Fatalf("range 1 start = %d, want 4096", got)
	}
	if got := binary.LittleEndian.Uint64(blob[24:32]); got != math.MaxInt64 {
		t.Fatalf("range 1 end = %d, want MaxInt64", got)
	}
	decoded, err := UnmarshalBinary(blob)
	if err != nil || !decoded.Equal(s) {
		t.Fatalf("round-trip failed: got=%v err=%v", decoded.Ranges(), err)
	}

	encodePair := func(pairs ...[2]uint64) []byte {
		out := make([]byte, len(pairs)*BinaryRangeSize)
		for i, p := range pairs {
			binary.LittleEndian.PutUint64(out[i*16:i*16+8], p[0])
			binary.LittleEndian.PutUint64(out[i*16+8:i*16+16], p[1])
		}
		return out
	}

	badBlobs := []struct {
		name    string
		data    []byte
		wantErr error
	}{
		{"len_1", []byte{0x01}, ErrInvalidBinaryLength},
		{"len_15", make([]byte, 15), ErrInvalidBinaryLength},
		{"len_17", make([]byte, 17), ErrInvalidBinaryLength},
		{"overflow_start", encodePair([2]uint64{uint64(math.MaxInt64) + 1, math.MaxUint64}), ErrRangeOverflow},
		{"overflow_end", encodePair([2]uint64{0, uint64(math.MaxInt64) + 1}), ErrRangeOverflow},
		{"zero_length", encodePair([2]uint64{10, 10}), ErrInvalidRange},
		{"inverted", encodePair([2]uint64{20, 10}), ErrInvalidRange},
		{"unsorted", encodePair([2]uint64{20, 30}, [2]uint64{0, 10}), ErrUnnormalizedBinary},
		{"overlapping", encodePair([2]uint64{0, 10}, [2]uint64{5, 15}), ErrUnnormalizedBinary},
		{"adjacent_unmerged", encodePair([2]uint64{0, 10}, [2]uint64{10, 20}), ErrUnnormalizedBinary},
		{"duplicate", encodePair([2]uint64{0, 10}, [2]uint64{0, 10}), ErrUnnormalizedBinary},
		{"too_many_ranges", make([]byte, (MaxBinaryRanges+1)*BinaryRangeSize), ErrTooManyRanges},
	}
	for _, tc := range badBlobs {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := UnmarshalBinary(tc.data); !errors.Is(err, tc.wantErr) || !got.IsEmpty() {
				t.Fatalf("UnmarshalBinary(%s) = (%v, %v), want %v", tc.name, got.Ranges(), err, tc.wantErr)
			}
		})
	}
}

func TestProjectBitfield(t *testing.T) {
	if h, pl, n := ProjectBitfield(0, Empty()); h != "" || pl != 0 || n != 0 {
		t.Fatalf("total=0 got (%q, %d, %d)", h, pl, n)
	}
	if h, pl, n := ProjectBitfield(-100, Empty()); h != "" || pl != 0 || n != 0 {
		t.Fatalf("total=-100 got (%q, %d, %d)", h, pl, n)
	}

	const mib = int64(1 << 20)

	if h, pl, n := ProjectBitfield(1, Empty()); h != "00" || pl != mib || n != 1 {
		t.Fatalf("1B empty got (%q, %d, %d)", h, pl, n)
	}
	s1, err := New(Range{Start: 0, End: 1})
	if err != nil {
		t.Fatal(err)
	}
	if h, pl, n := ProjectBitfield(1, s1); h != "80" || pl != mib || n != 1 {
		t.Fatalf("1B full got (%q, %d, %d)", h, pl, n)
	}

	testProjectBitfield10Pieces(t, mib)

	if _, pl4g, n4g := ProjectBitfield(4096*mib, Empty()); pl4g != mib || n4g != 4096 {
		t.Fatalf("4 GiB exact: pl=%d n=%d", pl4g, n4g)
	}
	if _, plOver, nOver := ProjectBitfield(4096*mib+1, Empty()); plOver != 2*mib || nOver != 2049 {
		t.Fatalf("4 GiB + 1: pl=%d n=%d, want (%d, 2049)", plOver, nOver, 2*mib)
	}

	fullMax, err := New(Range{Start: 0, End: math.MaxInt64})
	if err != nil {
		t.Fatal(err)
	}
	hMax, plMax, nMax := ProjectBitfield(math.MaxInt64, fullMax)
	if plMax != int64(1<<51) || nMax != 4096 {
		t.Fatalf("MaxInt64 projection: pl=%d n=%d, want (%d, 4096)", plMax, nMax, int64(1<<51))
	}
	if hMax != strings.Repeat("ff", 4096/8) {
		t.Fatalf("MaxInt64 full bitfield mismatch: len=%d", len(hMax))
	}
	if hMax != strings.ToLower(hMax) {
		t.Fatal("ProjectBitfield hex string must be lowercase")
	}
}

func testProjectBitfield10Pieces(t *testing.T, mib int64) {
	t.Helper()
	total10 := 9*mib + mib/2
	s10, err := New(
		Range{Start: 0, End: mib},
		Range{Start: mib, End: 2*mib - 1},
		Range{Start: 2 * mib, End: 3 * mib},
		Range{Start: 7 * mib, End: 9 * mib},
		Range{Start: 9 * mib, End: total10 - 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("MSBFirst10Pieces", func(t *testing.T) {
		want := fmt.Sprintf("%02x%02x", 0b1010_0001, 0b1000_0000)
		h, pl, n := ProjectBitfield(total10, s10)
		if h != want || pl != mib || n != 10 {
			t.Fatalf("10-piece bitfield = (%q, pl=%d, n=%d), want (%q, %d, 10)", h, pl, n, want, mib)
		}
	})
	t.Run("CompleteTailPiece", func(t *testing.T) {
		want := fmt.Sprintf("%02x%02x", 0b1010_0001, 0b1100_0000)
		s10Done, addErr := s10.Add(total10-1, total10)
		if addErr != nil {
			t.Fatal(addErr)
		}
		if h2, _, _ := ProjectBitfield(total10, s10Done); h2 != want {
			t.Fatalf("10-piece tail completed = %q, want %q", h2, want)
		}
	})
}

func TestSetPropertyAgainstBitmapModel(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 1337))
	const domainSize = 512

	for trial := range 200 {
		s, bitmap := buildRandomSetAndBitmap(t, rng, trial, domainSize)
		verifySetMatchesBitmap(t, trial, s, bitmap)
		total := int64(rng.IntN(domainSize + 1))
		verifyMissingComplement(t, trial, s, total)
		verifyCodecAndBitfield(t, trial, s, total)
	}
}

func buildRandomSetAndBitmap(t *testing.T, rng *rand.Rand, trial, domainSize int) (Set, []bool) {
	t.Helper()
	bitmap := make([]bool, domainSize)
	s := Empty()
	ops := rng.IntN(40) + 1
	for range ops {
		start := int64(rng.IntN(domainSize))
		end := start + int64(rng.IntN(domainSize-int(start)+1))
		next, err := s.Add(start, end)
		if err != nil {
			t.Fatalf("trial %d Add(%d,%d) failed: %v", trial, start, end, err)
		}
		s = next
		for i := start; i < end; i++ {
			bitmap[i] = true
		}
	}
	return s, bitmap
}

func verifySetMatchesBitmap(t *testing.T, trial int, s Set, bitmap []bool) {
	t.Helper()
	rs := s.Ranges()
	var covered int64
	for i, r := range rs {
		if !r.IsValid() || (i > 0 && rs[i-1].End >= r.Start) {
			t.Fatalf("trial %d invalid/unnormalized ranges: %v", trial, rs)
		}
		covered += r.Len()
	}
	if s.TotalCovered() != covered {
		t.Fatalf("trial %d TotalCovered=%d, want %d", trial, s.TotalCovered(), covered)
	}
	var bitmapCovered int64
	for i, want := range bitmap {
		if got := s.ContainsRange(int64(i), int64(i+1)); got != want {
			t.Fatalf("trial %d byte %d: set=%v bitmap=%v", trial, i, got, want)
		}
		if want {
			bitmapCovered++
		}
	}
	if covered != bitmapCovered {
		t.Fatalf("trial %d covered=%d bitmap=%d", trial, covered, bitmapCovered)
	}
}

func verifyMissingComplement(t *testing.T, trial int, s Set, total int64) {
	t.Helper()
	filled := s
	for _, m := range s.Missing(total) {
		if s.ContainsRange(m.Start, m.End) {
			t.Fatalf("trial %d missing range %v already covered", trial, m)
		}
		var err error
		filled, err = filled.Add(m.Start, m.End)
		if err != nil {
			t.Fatalf("trial %d filling missing %v failed: %v", trial, m, err)
		}
	}
	if total > 0 && !filled.ContainsRange(0, total) {
		t.Fatalf("trial %d set union missing did not cover [0, %d)", trial, total)
	}
}

func verifyCodecAndBitfield(t *testing.T, trial int, s Set, total int64) {
	t.Helper()
	decoded, err := UnmarshalBinary(s.MarshalBinary())
	if err != nil || !decoded.Equal(s) {
		t.Fatalf("trial %d binary round-trip mismatch: %v", trial, err)
	}
	if total <= 0 {
		return
	}
	h, pl, np := ProjectBitfield(total, s)
	raw, err := hex.DecodeString(h)
	if err != nil || len(raw) != (np+7)/8 || pl < DefaultBitfieldPieceLength || np < 1 || np > MaxBitfieldPieces {
		t.Fatalf("trial %d ProjectBitfield invalid: h=%q pl=%d np=%d err=%v", trial, h, pl, np, err)
	}
}
