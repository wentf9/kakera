package option_test

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/option"
)

func TestParseByteRateAndSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"0", 0}, {"1", 1}, {"1024", 1024}, {"007", 7},
		{"500K", 500 << 10}, {"500k", 500 << 10}, {"10M", 10 << 20}, {"10m", 10 << 20},
		{"1G", 1 << 30}, {"2g", 2 << 30}, {"0K", 0},
		{"9223372036854775807", math.MaxInt64},
		{"8589934591G", 8589934591 << 30},
	}
	for _, tc := range cases {
		r, err := option.ParseByteRate(tc.in)
		if err != nil || r.BytesPerSec() != tc.want || r.IsUnlimited() != (tc.want == 0) {
			t.Fatalf("ParseByteRate(%q) = (%d, %v), want %d", tc.in, r.BytesPerSec(), err, tc.want)
		}
		s, err := option.ParseByteSize(tc.in)
		if err != nil || s.Bytes() != tc.want {
			t.Fatalf("ParseByteSize(%q) = (%d, %v), want %d", tc.in, s.Bytes(), err, tc.want)
		}
		back, err := option.ParseByteRate(r.String())
		if err != nil || !back.Equal(r) {
			t.Fatalf("ByteRate String round-trip failed for %q: %q (%v)", tc.in, r.String(), err)
		}
	}
	bad := []string{
		"", "K", "M", "-1", "+1", " 1", "1 ", "1.5M", "1KB", "1T", "1MM", "0x10", "1e3",
		"9223372036854775808", "8589934592G", "9007199254740992M", "99999999999999999999",
	}
	for _, in := range bad {
		if _, err := option.ParseByteRate(in); !errors.Is(err, option.ErrInvalidByteRate) {
			t.Fatalf("ParseByteRate(%q) = %v, want ErrInvalidByteRate", in, err)
		}
		if _, err := option.ParseByteSize(in); !errors.Is(err, option.ErrInvalidByteSize) {
			t.Fatalf("ParseByteSize(%q) = %v, want ErrInvalidByteSize", in, err)
		}
	}
	if _, err := option.NewByteRate(-1); !errors.Is(err, option.ErrInvalidByteRate) {
		t.Fatalf("NewByteRate(-1) = %v", err)
	}
	if _, err := option.NewByteSize(-1); !errors.Is(err, option.ErrInvalidByteSize) {
		t.Fatalf("NewByteSize(-1) = %v", err)
	}
	if r, err := option.NewByteRate(42); err != nil || r.String() != "42" {
		t.Fatalf("NewByteRate(42) = (%v, %v)", r, err)
	}
	if !option.UnlimitedByteRate().IsUnlimited() {
		t.Fatal("UnlimitedByteRate must be unlimited")
	}
}

func TestByteQuantityTextCodec(t *testing.T) {
	var r option.ByteRate
	if err := r.UnmarshalText([]byte("10M")); err != nil || r.BytesPerSec() != 10<<20 {
		t.Fatalf("UnmarshalText(10M) = (%v, %v)", r, err)
	}
	if text, err := r.MarshalText(); err != nil || string(text) != "10485760" {
		t.Fatalf("MarshalText = (%s, %v)", text, err)
	}
	if err := r.UnmarshalText([]byte("bad")); !errors.Is(err, option.ErrInvalidByteRate) || !r.IsUnlimited() {
		t.Fatalf("UnmarshalText(bad) must reset: %v %v", r, err)
	}
	var s option.ByteSize
	if err := s.UnmarshalText([]byte("2M")); err != nil || s.Bytes() != 2<<20 || s.String() != "2097152" {
		t.Fatalf("ByteSize UnmarshalText(2M) = (%v, %v)", s, err)
	}
	if text, err := s.MarshalText(); err != nil || string(text) != "2097152" {
		t.Fatalf("ByteSize MarshalText = (%s, %v)", text, err)
	}
	if err := s.UnmarshalText([]byte("-2")); !errors.Is(err, option.ErrInvalidByteSize) || s.Bytes() != 0 {
		t.Fatalf("ByteSize UnmarshalText(-2) must reset: %v %v", s, err)
	}
	var nilRate *option.ByteRate
	var nilSize *option.ByteSize
	if !errors.Is(nilRate.UnmarshalText([]byte("1")), option.ErrNilReceiver) || !errors.Is(nilSize.UnmarshalText([]byte("1")), option.ErrNilReceiver) {
		t.Fatal("nil receivers must return ErrNilReceiver")
	}
}

func TestParseChecksum(t *testing.T) {
	sum := sha256.Sum256([]byte("payload"))
	hexSum := hex.EncodeToString(sum[:])
	c, err := option.ParseChecksum("SHA-256=" + strings.ToUpper(hexSum))
	if err != nil || !c.IsValid() || c.Algorithm() != option.ChecksumSHA256 || c.HexDigest() != hexSum ||
		c.String() != "sha-256="+hexSum || !c.Matches(sum[:]) || c.Matches(sum[:31]) {
		t.Fatalf("ParseChecksum(sha-256) = (%v, %v)", c, err)
	}
	h, err := c.NewHasher()
	if err != nil {
		t.Fatalf("NewHasher: %v", err)
	}
	_, _ = h.Write([]byte("payload"))
	if !c.Matches(h.Sum(nil)) {
		t.Fatal("NewHasher digest must match")
	}
	for _, tc := range []struct {
		in   string
		algo option.ChecksumAlgorithm
	}{
		{"md5=" + strings.Repeat("a", 32), option.ChecksumMD5},
		{"sha-1=" + strings.Repeat("b", 40), option.ChecksumSHA1},
		{"sha1=" + strings.Repeat("c", 40), option.ChecksumSHA1},
		{"sha-224=" + strings.Repeat("d", 56), option.ChecksumSHA224},
		{"sha224=" + strings.Repeat("e", 56), option.ChecksumSHA224},
		{"sha256=" + strings.Repeat("d", 64), option.ChecksumSHA256},
		{"sha-384=" + strings.Repeat("f", 96), option.ChecksumSHA384},
		{"sha384=" + strings.Repeat("1", 96), option.ChecksumSHA384},
		{"sha-512=" + strings.Repeat("2", 128), option.ChecksumSHA512},
		{"sha512=" + strings.Repeat("3", 128), option.ChecksumSHA512},
	} {
		got, err := option.ParseChecksum(tc.in)
		if err != nil || got.Algorithm() != tc.algo || got.Algorithm().DigestSize()*2 != len(got.HexDigest()) {
			t.Fatalf("ParseChecksum(%q) = (%v, %v)", tc.in, got, err)
		}
		if _, err := got.NewHasher(); err != nil {
			t.Fatalf("NewHasher(%s): %v", tc.algo, err)
		}
		round, err := option.ParseChecksum(got.String())
		if err != nil || !round.Equal(got) {
			t.Fatalf("Checksum canonical round-trip failed for %q", tc.in)
		}
	}
	sum224 := sha256.Sum224([]byte("payload"))
	sum384 := sha512.Sum384([]byte("payload"))
	sum512 := sha512.Sum512([]byte("payload"))
	assertDigestHasherMatches(t, "sha-224", sum224[:], option.ChecksumSHA224)
	assertDigestHasherMatches(t, "sha-384", sum384[:], option.ChecksumSHA384)
	assertDigestHasherMatches(t, "sha-512", sum512[:], option.ChecksumSHA512)
	bad := []string{
		"", "md5", "md5=", "=abc", "crc32=deadbeef", "sha-999=" + strings.Repeat("a", 128),
		"md5=" + strings.Repeat("a", 31), "md5=" + strings.Repeat("g", 32), "sha-1=" + strings.Repeat("a", 32),
		"sha-224=" + strings.Repeat("a", 54), "sha-384=" + strings.Repeat("a", 94), "sha-512=" + strings.Repeat("a", 126),
		" md5=" + strings.Repeat("a", 32), "md5 =" + strings.Repeat("a", 32),
	}
	for _, in := range bad {
		if c, err := option.ParseChecksum(in); !errors.Is(err, option.ErrInvalidChecksum) || c.IsValid() {
			t.Fatalf("ParseChecksum(%q) = (%v, %v), want ErrInvalidChecksum", in, c, err)
		}
	}
	var zero option.Checksum
	if zero.IsValid() || zero.String() != "" || zero.HexDigest() != "" || zero.Equal(zero) || zero.Matches(nil) {
		t.Fatal("zero Checksum must be fail-closed")
	}
	if _, err := zero.NewHasher(); !errors.Is(err, option.ErrInvalidChecksum) {
		t.Fatalf("zero NewHasher = %v", err)
	}
	if _, err := zero.MarshalText(); !errors.Is(err, option.ErrInvalidChecksum) {
		t.Fatalf("zero MarshalText = %v", err)
	}
	if option.ChecksumAlgorithmInvalid.String() != "invalid" || option.ChecksumAlgorithmInvalid.DigestSize() != 0 {
		t.Fatal("invalid algorithm contract")
	}
}

func assertDigestHasherMatches(t *testing.T, prefix string, sum []byte, wantAlgo option.ChecksumAlgorithm) {
	t.Helper()
	hexSum := hex.EncodeToString(sum)
	c, err := option.ParseChecksum(strings.ToUpper(prefix) + "=" + strings.ToUpper(hexSum))
	if err != nil || !c.IsValid() || c.Algorithm() != wantAlgo || c.String() != prefix+"="+hexSum {
		t.Fatalf("ParseChecksum(%s) = (%v, %v)", prefix, c, err)
	}
	h, err := c.NewHasher()
	if err != nil {
		t.Fatalf("NewHasher(%s): %v", prefix, err)
	}
	_, _ = h.Write([]byte("payload"))
	if !c.Matches(h.Sum(nil)) {
		t.Fatalf("%s NewHasher digest mismatch", prefix)
	}
}

func TestChecksumTextCodec(t *testing.T) {
	spec := "md5=" + strings.Repeat("0f", 16)
	var c option.Checksum
	if err := c.UnmarshalText([]byte(spec)); err != nil || c.String() != spec {
		t.Fatalf("UnmarshalText = (%v, %v)", c, err)
	}
	if text, err := c.MarshalText(); err != nil || string(text) != spec {
		t.Fatalf("MarshalText = (%s, %v)", text, err)
	}
	if err := c.UnmarshalText([]byte("bogus")); !errors.Is(err, option.ErrInvalidChecksum) || c.IsValid() {
		t.Fatalf("UnmarshalText(bogus) must reset: %v", err)
	}
	var nilC *option.Checksum
	if err := nilC.UnmarshalText([]byte(spec)); !errors.Is(err, option.ErrNilReceiver) {
		t.Fatalf("nil UnmarshalText = %v", err)
	}
}

func TestParseFileSelection(t *testing.T) {
	cases := []struct {
		in, canon string
		count     int
		has, not  []int
	}{
		{"1", "1", 1, []int{1}, []int{0, 2}},
		{"1-5,8,9", "1-5,8-9", 7, []int{1, 3, 5, 8, 9}, []int{0, 6, 7, 10}},
		{"9,8,1-5", "1-5,8-9", 7, []int{1, 9}, []int{6}},
		{"3-3,2,1", "1-3", 3, []int{1, 2, 3}, []int{4}},
		{"1-10,2-4,6-12", "1-12", 12, []int{1, 12}, []int{13}},
		{"1048576", "1048576", 1, []int{option.MaxSelectableFileIndex}, []int{1}},
	}
	for _, tc := range cases {
		assertFileSelection(t, tc.in, tc.canon, tc.count, tc.has, tc.not)
	}
	bad := []string{"", ",", "0", "-1", "1-", "-", "5-3", "1,,2", "a", "1 ", " 1", "1048577", "123456789", strings.Repeat("1,", 40000) + "1"}
	for _, in := range bad {
		if s, err := option.ParseFileSelection(in); !errors.Is(err, option.ErrInvalidFileSelection) || s.IsValid() {
			t.Fatalf("ParseFileSelection(%q) = (%v, %v), want ErrInvalidFileSelection", in, s, err)
		}
	}
	var zero option.FileSelection
	if zero.IsValid() || zero.Contains(1) || zero.Count() != 0 || zero.String() != "" || zero.Equal(zero) {
		t.Fatal("zero FileSelection must be fail-closed")
	}
	if _, err := zero.MarshalText(); !errors.Is(err, option.ErrInvalidFileSelection) {
		t.Fatalf("zero MarshalText = %v", err)
	}
	var dst option.FileSelection
	if err := dst.UnmarshalText([]byte("2,1")); err != nil || dst.String() != "1-2" {
		t.Fatalf("UnmarshalText = (%v, %v)", dst, err)
	}
	if text, err := dst.MarshalText(); err != nil || string(text) != "1-2" {
		t.Fatalf("MarshalText = (%s, %v)", text, err)
	}
	if err := dst.UnmarshalText([]byte("x")); !errors.Is(err, option.ErrInvalidFileSelection) || dst.IsValid() {
		t.Fatalf("UnmarshalText(x) must reset: %v", err)
	}
	var nilSel *option.FileSelection
	if err := nilSel.UnmarshalText([]byte("1")); !errors.Is(err, option.ErrNilReceiver) {
		t.Fatalf("nil UnmarshalText = %v", err)
	}
}

func assertFileSelection(t *testing.T, in, canon string, count int, has, not []int) {
	t.Helper()
	s, err := option.ParseFileSelection(in)
	if err != nil || !s.IsValid() || s.String() != canon || s.Count() != count {
		t.Fatalf("ParseFileSelection(%q) = (%q, count=%d, %v)", in, s.String(), s.Count(), err)
	}
	for _, i := range has {
		if !s.Contains(i) {
			t.Fatalf("%q must contain %d", in, i)
		}
	}
	for _, i := range not {
		if s.Contains(i) {
			t.Fatalf("%q must not contain %d", in, i)
		}
	}
	round, err := option.ParseFileSelection(s.String())
	if err != nil || !round.Equal(s) {
		t.Fatalf("FileSelection round-trip failed for %q", in)
	}
}

func FuzzParseByteRate(f *testing.F) {
	for _, seed := range []string{"0", "10M", "500K", "1G", "1024", "-1", "1.5M", "9223372036854775807", "8589934592G", ""} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		r, err := option.ParseByteRate(raw)
		if err != nil {
			if !errors.Is(err, option.ErrInvalidByteRate) || !r.IsUnlimited() {
				t.Fatalf("ParseByteRate(%q) error contract violated: %v %v", raw, r, err)
			}
			return
		}
		if r.BytesPerSec() < 0 {
			t.Fatalf("ParseByteRate(%q) produced negative rate %d", raw, r.BytesPerSec())
		}
		back, err := option.ParseByteRate(r.String())
		if err != nil || !back.Equal(r) {
			t.Fatalf("ParseByteRate canonical round-trip failed: raw=%q canon=%q err=%v", raw, r.String(), err)
		}
		size, err := option.ParseByteSize(raw)
		if err != nil || size.Bytes() != r.BytesPerSec() {
			t.Fatalf("ParseByteSize/ParseByteRate disagree on %q", raw)
		}
	})
}

func FuzzParseChecksum(f *testing.F) {
	for _, seed := range []string{
		"md5=" + strings.Repeat("a", 32), "sha-1=" + strings.Repeat("B", 40),
		"sha-224=" + strings.Repeat("c", 56), "sha-256=" + strings.Repeat("0", 64),
		"sha-384=" + strings.Repeat("d", 96), "sha-512=" + strings.Repeat("e", 128),
		"", "md5=", "sha-512=00", "md5=zz",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		c, err := option.ParseChecksum(raw)
		if err != nil {
			if !errors.Is(err, option.ErrInvalidChecksum) || c.IsValid() {
				t.Fatalf("ParseChecksum(%q) error contract violated: %v", raw, err)
			}
			return
		}
		if !c.IsValid() || len(c.HexDigest()) != c.Algorithm().DigestSize()*2 || c.HexDigest() != strings.ToLower(c.HexDigest()) {
			t.Fatalf("ParseChecksum(%q) accepted invalid checksum %q", raw, c.String())
		}
		round, err := option.ParseChecksum(c.String())
		if err != nil || !round.Equal(c) || round.String() != c.String() {
			t.Fatalf("ParseChecksum canonical round-trip failed for %q", raw)
		}
	})
}

func FuzzParseFileSelection(f *testing.F) {
	for _, seed := range []string{"1", "1-5,8,9", "9,8,1-5", "0", "5-3", "", "1,,2", "1048576"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		s, err := option.ParseFileSelection(raw)
		if err != nil {
			if !errors.Is(err, option.ErrInvalidFileSelection) || s.IsValid() {
				t.Fatalf("ParseFileSelection(%q) error contract violated: %v", raw, err)
			}
			return
		}
		round, err := option.ParseFileSelection(s.String())
		if err != nil || !round.Equal(s) || round.String() != s.String() || round.Count() != s.Count() {
			t.Fatalf("ParseFileSelection canonical round-trip failed: raw=%q canon=%q err=%v", raw, s.String(), err)
		}
		if s.Contains(0) || s.Contains(option.MaxSelectableFileIndex+1) {
			t.Fatalf("ParseFileSelection(%q) contains out-of-range index", raw)
		}
	})
}
