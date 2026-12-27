package interval

import (
	"encoding/binary"
	"encoding/hex"
	"math"
	"strings"
	"testing"
)

func FuzzIntervalAddAndMissing(f *testing.F) {
	f.Add([]byte{0, 10, 5, 20, 20, 30}, int64(64))
	f.Add([]byte{50, 60, 0, 5, 5, 50}, int64(60))
	f.Add([]byte{}, int64(100))
	f.Add([]byte{0, 255}, int64(128))

	f.Fuzz(func(t *testing.T, ops []byte, rawTotal int64) {
		total := clampFuzzTotal(rawTotal)
		s := applyFuzzAddOps(t, ops)
		assertNormalizedSet(t, s)
		assertMissingInvariants(t, s, total)
	})
}

func clampFuzzTotal(rawTotal int64) int64 {
	if rawTotal < -16 {
		return -16
	}
	if rawTotal > 512 {
		return (rawTotal % 512) + 1
	}
	return rawTotal
}

func applyFuzzAddOps(t *testing.T, ops []byte) Set {
	t.Helper()
	s := Empty()
	for i := 0; i+1 < len(ops); i += 2 {
		a, b := int64(ops[i]), int64(ops[i+1])
		if a > b {
			a, b = b, a
		}
		prevLen := s.Len()
		next, err := s.Add(a, b)
		if err != nil {
			t.Fatalf("valid Add(%d, %d) failed: %v", a, b, err)
		}
		if s.Len() != prevLen {
			t.Fatalf("Add mutated receiver length: %d -> %d", prevLen, s.Len())
		}
		s = next
	}
	return s
}

func assertNormalizedSet(t *testing.T, s Set) {
	t.Helper()
	rs := s.Ranges()
	var covered int64
	for i, r := range rs {
		if !r.IsValid() || (i > 0 && rs[i-1].End >= r.Start) {
			t.Fatalf("invalid or unnormalized ranges: %v", rs)
		}
		if !s.ContainsRange(r.Start, r.End) {
			t.Fatalf("set does not contain its own range %v", r)
		}
		covered += r.Len()
	}
	if s.TotalCovered() != covered {
		t.Fatalf("TotalCovered=%d != sum=%d", s.TotalCovered(), covered)
	}
}

func assertMissingInvariants(t *testing.T, s Set, total int64) {
	t.Helper()
	missing := s.Missing(total)
	if total <= 0 {
		if len(missing) != 0 {
			t.Fatalf("Missing(%d) = %v, want empty", total, missing)
		}
		return
	}
	var missSum int64
	filled := s
	for i, m := range missing {
		if !m.IsValid() || m.End > total || (i > 0 && missing[i-1].End >= m.Start) {
			t.Fatalf("invalid missing range %v in %v for total %d", m, missing, total)
		}
		if s.ContainsRange(m.Start, m.Start+1) {
			t.Fatalf("missing range %v overlaps covered set", m)
		}
		missSum += m.Len()
		var err error
		filled, err = filled.Add(m.Start, m.End)
		if err != nil {
			t.Fatalf("Add missing %v failed: %v", m, err)
		}
	}
	if !filled.ContainsRange(0, total) {
		t.Fatalf("set + missing did not cover [0, %d)", total)
	}
	if coveredWithin(s, total)+missSum != total {
		t.Fatalf("coveredWithin + missSum != total (%d)", total)
	}
}

func coveredWithin(s Set, total int64) int64 {
	var sum int64
	for _, r := range s.Ranges() {
		if r.Start >= total {
			break
		}
		sum += min(r.End, total) - r.Start
	}
	return sum
}

func FuzzIntervalBinaryCodec(f *testing.F) {
	s1, _ := New(Range{Start: 0, End: 10}, Range{Start: 20, End: 40})
	f.Add(s1.MarshalBinary())
	f.Add([]byte{})
	f.Add([]byte{1, 2, 3})
	bad := make([]byte, 32)
	binary.LittleEndian.PutUint64(bad[0:8], 0)
	binary.LittleEndian.PutUint64(bad[8:16], 10)
	binary.LittleEndian.PutUint64(bad[16:24], 10)
	binary.LittleEndian.PutUint64(bad[24:32], 20)
	f.Add(bad)

	f.Fuzz(func(t *testing.T, data []byte) {
		s, err := UnmarshalBinary(data)
		if err != nil {
			if !s.IsEmpty() {
				t.Fatalf("failed UnmarshalBinary returned non-empty set: %v", s.Ranges())
			}
			return
		}
		assertNormalizedSet(t, s)
		if s.Len()*BinaryRangeSize != len(data) {
			t.Fatalf("decoded count %d does not match data len %d", s.Len(), len(data))
		}
		reencoded := s.MarshalBinary()
		if len(reencoded) != len(data) {
			t.Fatalf("reencoded len %d != %d", len(reencoded), len(data))
		}
		for i := range data {
			if reencoded[i] != data[i] {
				t.Fatalf("reencoded byte %d mismatch: %x != %x", i, reencoded[i], data[i])
			}
		}
	})
}

func FuzzProjectBitfield(f *testing.F) {
	f.Add(int64(0), int64(0), int64(0))
	f.Add(int64(-1), int64(0), int64(10))
	f.Add(int64(1), int64(0), int64(1))
	f.Add(int64(10<<20), int64(0), int64(5<<20))
	f.Add(int64(4096<<20)+1, int64(0), int64(4096<<20)+1)
	f.Add(int64(math.MaxInt64), int64(0), int64(math.MaxInt64))

	f.Fuzz(func(t *testing.T, total, start, end int64) {
		s := Empty()
		if start >= 0 && end > start {
			var err error
			s, err = s.Add(start, end)
			if err != nil {
				t.Fatalf("Add(%d, %d) failed: %v", start, end, err)
			}
		}
		hexStr, pieceLen, numPieces := ProjectBitfield(total, s)
		assertBitfieldProjection(t, total, hexStr, pieceLen, numPieces)
	})
}

func assertBitfieldProjection(t *testing.T, total int64, hexStr string, pieceLen int64, numPieces int) {
	t.Helper()
	if total <= 0 {
		if hexStr != "" || pieceLen != 0 || numPieces != 0 {
			t.Fatalf("total=%d expected empty projection, got (%q, %d, %d)", total, hexStr, pieceLen, numPieces)
		}
		return
	}
	if pieceLen < DefaultBitfieldPieceLength || numPieces < 1 || numPieces > MaxBitfieldPieces {
		t.Fatalf("invalid projection params for total=%d: pieceLen=%d numPieces=%d", total, pieceLen, numPieces)
	}
	if hexStr != strings.ToLower(hexStr) {
		t.Fatalf("hex string not lowercase: %q", hexStr)
	}
	raw, err := hex.DecodeString(hexStr)
	if err != nil || len(raw) != (numPieces+7)/8 {
		t.Fatalf("invalid hex output %q (len=%d, want=%d, err=%v)", hexStr, len(raw), (numPieces+7)/8, err)
	}
	if rem := numPieces % 8; rem != 0 {
		mask := byte((1 << (8 - uint(rem))) - 1)
		if raw[len(raw)-1]&mask != 0 {
			t.Fatalf("trailing unused bits set in final byte 0x%02x (numPieces=%d)", raw[len(raw)-1], numPieces)
		}
	}
}
