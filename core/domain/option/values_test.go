package option_test

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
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

func TestSeedTimeSemantics(t *testing.T) {
	var zero option.SeedTime
	if zero.IsValid() || zero.IsUnlimited() || zero.String() != "" || zero.Equal(zero) {
		t.Fatalf("zero SeedTime must be fail-closed: %+v", zero)
	}
	if d, ok := zero.Duration(); ok || !d.IsZero() {
		t.Fatalf("zero SeedTime.Duration() = (%v, %v), want (0s, false)", d, ok)
	}
	if _, err := zero.MarshalText(); !errors.Is(err, option.ErrInvalidSeedTime) {
		t.Fatalf("zero SeedTime.MarshalText = %v, want ErrInvalidSeedTime", err)
	}

	unlim := option.SeedTimeUnlimited()
	if !unlim.IsValid() || !unlim.IsUnlimited() || unlim.String() != "unlimited" || !unlim.Equal(unlim) {
		t.Fatalf("SeedTimeUnlimited invalid: %+v", unlim)
	}
	if _, ok := unlim.Duration(); ok {
		t.Fatal("SeedTimeUnlimited.Duration() must return false")
	}

	stopNow, err := option.SeedTimeDuration(algebraic.ZeroDuration())
	if err != nil || !stopNow.IsValid() || stopNow.IsUnlimited() || stopNow.String() != "0s" {
		t.Fatalf("SeedTimeDuration(0s) = (%+v, %v)", stopNow, err)
	}
	if d, ok := stopNow.Duration(); !ok || !d.IsZero() {
		t.Fatalf("SeedTimeDuration(0s).Duration() = (%v, %v)", d, ok)
	}
	if unlim.Equal(stopNow) || stopNow.Equal(unlim) {
		t.Fatal("SeedTimeUnlimited must not equal SeedTimeDuration(0s)")
	}
	if _, err := option.SeedTimeDuration(algebraic.FromStdDuration(-time.Second)); !errors.Is(err, option.ErrInvalidSeedTime) {
		t.Fatalf("SeedTimeDuration(-1s) = %v, want ErrInvalidSeedTime", err)
	}
}

func TestSeedTimeParse(t *testing.T) {
	unlim := option.SeedTimeUnlimited()
	stopNow, err := option.SeedTimeDuration(algebraic.ZeroDuration())
	if err != nil {
		t.Fatal(err)
	}
	parsedUnlim, err := option.ParseSeedTime("unlimited")
	if err != nil || !parsedUnlim.Equal(unlim) {
		t.Fatalf("ParseSeedTime(unlimited) = (%+v, %v)", parsedUnlim, err)
	}
	parsedDur, err := option.ParseSeedTime("60m")
	if err != nil || !parsedDur.IsValid() || parsedDur.IsUnlimited() || parsedDur.String() != "1h0m0s" {
		t.Fatalf("ParseSeedTime(60m) = (%+v, %v)", parsedDur, err)
	}
	if d, ok := parsedDur.Duration(); !ok || d.Std() != time.Hour {
		t.Fatalf("ParseSeedTime(60m).Duration() = (%v, %v)", d, ok)
	}
	if parsedZero, err := option.ParseSeedTime("0s"); err != nil || !parsedZero.Equal(stopNow) {
		t.Fatalf("ParseSeedTime(0s) = (%+v, %v)", parsedZero, err)
	}
	if parsedBareZero, err := option.ParseSeedTime("0"); err != nil || !parsedBareZero.Equal(stopNow) {
		t.Fatalf("ParseSeedTime(0) = (%+v, %v)", parsedBareZero, err)
	}

	for _, bad := range []string{"", " ", " unlimited", "unlimited ", "UNLIMITED", "10", "-1s", "-5m", " 5s", "5s ", "abc"} {
		if st, err := option.ParseSeedTime(bad); !errors.Is(err, option.ErrInvalidSeedTime) || st.IsValid() {
			t.Fatalf("ParseSeedTime(%q) = (%+v, %v), want ErrInvalidSeedTime", bad, st, err)
		}
	}
}

func TestSeedTimeTextAndJSONCodec(t *testing.T) {
	unlim := option.SeedTimeUnlimited()
	parsedDur, err := option.ParseSeedTime("60m")
	if err != nil {
		t.Fatal(err)
	}
	if appended, err := unlim.AppendText([]byte("p:")); err != nil || string(appended) != "p:unlimited" {
		t.Fatalf("AppendText(unlimited) = (%q, %v)", appended, err)
	}
	if appendedDur, err := parsedDur.AppendText([]byte("p:")); err != nil || string(appendedDur) != "p:1h0m0s" {
		t.Fatalf("AppendText(1h) = (%q, %v)", appendedDur, err)
	}

	raw, err := jsonv2.Marshal(parsedDur, jsonv2.Deterministic(true))
	if err != nil || string(raw) != `"1h0m0s"` {
		t.Fatalf("jsonv2.Marshal(SeedTime) = (%s, %v)", raw, err)
	}
	var dst option.SeedTime
	if err := jsonv2.Unmarshal(raw, &dst); err != nil || !dst.Equal(parsedDur) {
		t.Fatalf("jsonv2.Unmarshal(SeedTime) = (%+v, %v)", dst, err)
	}
	if err := dst.UnmarshalText([]byte("-10s")); !errors.Is(err, option.ErrInvalidSeedTime) || dst.IsValid() {
		t.Fatalf("UnmarshalText(-10s) must reset: dst=%+v err=%v", dst, err)
	}
	var nilST *option.SeedTime
	if err := nilST.UnmarshalText([]byte("unlimited")); !errors.Is(err, option.ErrNilReceiver) {
		t.Fatalf("nil SeedTime.UnmarshalText = %v, want ErrNilReceiver", err)
	}
}

func TestProxyOverrideSemanticsAndValidURLs(t *testing.T) {
	var zero option.ProxyOverride
	if zero.IsValid() || zero.IsDirect() || zero.Kind() != option.ProxyOverrideInvalid || zero.String() != "" || zero.Equal(zero) {
		t.Fatalf("zero ProxyOverride must be fail-closed: %+v", zero)
	}
	if u, ok := zero.URL(); ok || u != "" {
		t.Fatalf("zero ProxyOverride.URL() = (%q, %v)", u, ok)
	}
	if _, err := zero.MarshalText(); !errors.Is(err, option.ErrInvalidProxyOverride) {
		t.Fatalf("zero ProxyOverride.MarshalText = %v, want ErrInvalidProxyOverride", err)
	}
	if option.ProxyOverrideInvalid.IsValid() || option.ProxyOverrideInvalid.String() != "invalid" {
		t.Fatal("ProxyOverrideInvalid contract mismatch")
	}

	direct := option.DirectProxyOverride()
	if !direct.IsValid() || !direct.IsDirect() || direct.Kind() != option.ProxyOverrideDirect ||
		direct.String() != "direct" || !direct.Equal(direct) || !direct.Redacted().Equal(direct) {
		t.Fatalf("DirectProxyOverride invalid: %+v", direct)
	}
	if _, ok := direct.URL(); ok {
		t.Fatal("DirectProxyOverride.URL() must return false")
	}
	if parsed, err := option.ParseProxyOverride("direct"); err != nil || !parsed.Equal(direct) {
		t.Fatalf("ParseProxyOverride(direct) = (%+v, %v)", parsed, err)
	}

	validURLs := []string{
		"http://proxy.lan:8080",
		"https://proxy.lan:8443/",
		"HTTP://PROXY.LAN",
		"http://[::1]:8080",
		"http://[::1]",
		"socks5://127.0.0.1:1080",
		"socks5h://user:secret-pass@proxy.lan:1080",
		"http://user:" + strings.Repeat("a", 300) + "@proxy.lan:8080",
		"socks5://" + strings.Repeat("u", 255) + ":" + strings.Repeat("p", 255) + "@proxy.lan:1080",
	}
	for _, rawURL := range validURLs {
		assertValidProxyOverrideRoundTrip(t, rawURL)
	}
}

func assertValidProxyOverrideRoundTrip(t *testing.T, rawURL string) {
	t.Helper()
	po, err := option.ParseProxyOverride(rawURL)
	if err != nil || !po.IsValid() || po.IsDirect() || po.Kind() != option.ProxyOverrideURL {
		t.Fatalf("ParseProxyOverride(%q) = (%+v, %v)", rawURL, po, err)
	}
	if gotURL, ok := po.URL(); !ok || gotURL != rawURL {
		t.Fatalf("URL() = (%q, %v), want %q", gotURL, ok, rawURL)
	}
	marshaled, err := po.MarshalText()
	if err != nil || string(marshaled) != rawURL {
		t.Fatalf("MarshalText(%q) = (%q, %v)", rawURL, marshaled, err)
	}
	var round option.ProxyOverride
	if err := round.UnmarshalText(marshaled); err != nil || !round.Equal(po) {
		t.Fatalf("UnmarshalText round-trip failed for %q: (%+v, %v)", rawURL, round, err)
	}
}

func TestProxyOverrideRedactionAndInvalidInputs(t *testing.T) {
	withCreds, err := option.ParseProxyOverride("socks5h://alice:top-secret-pw@proxy.lan:1080")
	if err != nil {
		t.Fatalf("ParseProxyOverride with creds: %v", err)
	}
	if strings.Contains(withCreds.String(), "top-secret-pw") || strings.Contains(withCreds.String(), "alice") || !strings.Contains(withCreds.String(), redact.Placeholder) {
		t.Fatalf("ProxyOverride.String() leaked credentials: %q", withCreds.String())
	}
	redacted := withCreds.Redacted()
	if !redacted.IsValid() || redacted.IsDirect() {
		t.Fatalf("Redacted() must stay valid URL: %+v", redacted)
	}
	redactedText, err := redacted.MarshalText()
	if err != nil || strings.Contains(string(redactedText), "top-secret-pw") || strings.Contains(string(redactedText), "alice") {
		t.Fatalf("Redacted().MarshalText() leaked credentials: (%q, %v)", redactedText, err)
	}

	badWithSecret := []string{
		"ftp://alice:mysecret@proxy.lan:21",
		"http://alice:mysecret@proxy.lan:8080/path",
		"http://alice:mysecret@proxy.lan:8080?x=1",
		"http://alice:mysecret@proxy.lan:8080?",
		"http://alice:mysecret@proxy.lan:8080#frag",
		"http://alice:mysecret@proxy.lan:8080#",
		"http://alice:mysecret@proxy.lan:",
		"http://alice:mysecret@proxy.lan:0",
		"http://alice:mysecret@proxy.lan:65536",
		"http://alice:mysecret@:8080",
		" http://alice:mysecret@proxy.lan:8080",
		"http://alice:mysecret@proxy.lan:8080 ",
		"http://alice:mysecret@proxy.lan:8080\r\n",
		"http://alice:mysecret@proxy.lan:8080\x00",
		"http://alice:mysecret@proxy.lan:8080\x7f",
		"alice:mysecret@proxy.lan:8080",
		"foo/alice:mysecret@proxy.lan",
		" http:alice:mysecret://proxy.lan",
		" http:alice:mysecret@proxy.lan://x",
		"http:alice:mysecret://proxy.lan",
		"ftp:alice:mysecret://proxy.lan",
		"http://alice:8080/mysecret@proxy.lan:8080",
		"http://alice:8080?mysecret@proxy.lan:8080",
		"http://alice:8080#mysecret@proxy.lan:8080",
		"http://alice:mysecret#x@proxy.lan:8080",
		"http://alice:mysecret",
		"socks5://alice:" + strings.Repeat("s", 256) + "@proxy.lan:1080",
		"socks5h://" + strings.Repeat("u", 256) + ":mysecret@proxy.lan:1080",
		"http://alice:mysecret@" + strings.Repeat("a", 4100) + ".lan:8080",
	}
	for _, bad := range badWithSecret {
		assertProxyRejectedWithoutSecret(t, bad)
	}
	if po, err := option.ParseProxyOverride(" " + strings.Repeat("a", 5000)); !errors.Is(err, option.ErrInvalidProxyOverride) ||
		po.IsValid() || !strings.Contains(err.Error(), "exceeds") || strings.Contains(err.Error(), strings.Repeat("a", 64)) {
		t.Fatalf("oversized whitespace-padded input must fail length check first without echoing input: (%+v, %v)", po, err)
	}
	for _, bad := range []string{"", "DIRECT", " direct", "direct ", "http://[::1]:", "http://[::1]:99999"} {
		if po, err := option.ParseProxyOverride(bad); !errors.Is(err, option.ErrInvalidProxyOverride) || po.IsValid() {
			t.Fatalf("ParseProxyOverride(%q) = (%+v, %v), want ErrInvalidProxyOverride", bad, po, err)
		}
	}

	dst := option.DirectProxyOverride()
	if err := dst.UnmarshalText([]byte("bad-proxy")); !errors.Is(err, option.ErrInvalidProxyOverride) || dst.IsValid() {
		t.Fatalf("UnmarshalText(bad) must reset to zero: dst=%+v err=%v", dst, err)
	}
	var nilPO *option.ProxyOverride
	if err := nilPO.UnmarshalText([]byte("direct")); !errors.Is(err, option.ErrNilReceiver) {
		t.Fatalf("nil ProxyOverride.UnmarshalText = %v, want ErrNilReceiver", err)
	}
}

func assertProxyRejectedWithoutSecret(t *testing.T, bad string) {
	t.Helper()
	po, err := option.ParseProxyOverride(bad)
	if !errors.Is(err, option.ErrInvalidProxyOverride) || po.IsValid() {
		t.Fatalf("ParseProxyOverride(%q) = (%+v, %v), want ErrInvalidProxyOverride", redact.ProxyURL(bad), po, err)
	}
	msg := err.Error()
	if strings.Contains(msg, "alice") || strings.Contains(msg, "mysecret") || strings.Contains(msg, strings.Repeat("s", 32)) || strings.Contains(msg, strings.Repeat("u", 32)) {
		t.Fatalf("ParseProxyOverride error leaked credentials: %v", err)
	}
}

func TestParseFileSelectionZeroBased(t *testing.T) {
	if option.MaxSelectableFileCount != 1<<20 || option.MaxSelectableFileIndex != (1<<20)-1 {
		t.Fatalf("MaxSelectableFile constants mismatch: count=%d index=%d", option.MaxSelectableFileCount, option.MaxSelectableFileIndex)
	}
	cases := []struct {
		in, canon string
		count     int
		has, not  []int
		ranges    []option.IndexRange
	}{
		{"0", "0", 1, []int{0}, []int{-1, 1}, []option.IndexRange{{Lo: 0, Hi: 0}}},
		{"0-3,5", "0-3,5", 5, []int{0, 1, 3, 5}, []int{-1, 4, 6}, []option.IndexRange{{Lo: 0, Hi: 3}, {Lo: 5, Hi: 5}}},
		{"9,8,0-5", "0-5,8-9", 8, []int{0, 1, 5, 8, 9}, []int{-1, 6, 7, 10}, []option.IndexRange{{Lo: 0, Hi: 5}, {Lo: 8, Hi: 9}}},
		{"3-3,2,1,0", "0-3", 4, []int{0, 1, 2, 3}, []int{4}, []option.IndexRange{{Lo: 0, Hi: 3}}},
		{"0-10,2-4,6-12", "0-12", 13, []int{0, 12}, []int{13}, []option.IndexRange{{Lo: 0, Hi: 12}}},
		{"1048575", "1048575", 1, []int{option.MaxSelectableFileIndex}, []int{0, 1048576}, []option.IndexRange{{Lo: 1048575, Hi: 1048575}}},
	}
	for _, tc := range cases {
		assertFileSelection(t, tc.in, tc.canon, tc.count, tc.has, tc.not, tc.ranges)
	}
	bad := []string{
		"", ",", "-1", "0-", "-", "5-3", "1,,2", "a", "0 ", " 0",
		"1048576", "1048577", "123456789", strings.Repeat("0,", 40000) + "0",
	}
	for _, in := range bad {
		if s, err := option.ParseFileSelection(in); !errors.Is(err, option.ErrInvalidFileSelection) || s.IsValid() {
			t.Fatalf("ParseFileSelection(%q) = (%v, %v), want ErrInvalidFileSelection", in, s, err)
		}
	}

	var zero option.FileSelection
	if zero.IsValid() || zero.Contains(0) || zero.Count() != 0 || zero.String() != "" || zero.Equal(zero) || zero.Ranges() != nil {
		t.Fatal("zero FileSelection must be fail-closed")
	}
	if _, err := zero.MarshalText(); !errors.Is(err, option.ErrInvalidFileSelection) {
		t.Fatalf("zero MarshalText = %v", err)
	}
}

func TestFileSelectionConstructorsAndCodec(t *testing.T) {
	fromRangesInput := []option.IndexRange{{Lo: 5, Hi: 5}, {Lo: 0, Hi: 2}, {Lo: 3, Hi: 3}}
	selRanges, err := option.FileSelectionFromRanges(fromRangesInput)
	if err != nil || selRanges.String() != "0-3,5" {
		t.Fatalf("FileSelectionFromRanges = (%q, %v), want 0-3,5", selRanges.String(), err)
	}
	fromRangesInput[0] = option.IndexRange{Lo: 99, Hi: 99}
	gotRanges := selRanges.Ranges()
	gotRanges[0].Lo = 77
	if !slices.Equal(selRanges.Ranges(), []option.IndexRange{{Lo: 0, Hi: 3}, {Lo: 5, Hi: 5}}) {
		t.Fatalf("FileSelectionFromRanges/Ranges defensive copy broken: %+v", selRanges.Ranges())
	}

	selIndices, err := option.FileSelectionFromIndices([]int{5, 2, 0, 1, 3, 2})
	if err != nil || !selIndices.Equal(selRanges) {
		t.Fatalf("FileSelectionFromIndices = (%q, %v), want 0-3,5", selIndices.String(), err)
	}

	for _, badRanges := range [][]option.IndexRange{
		nil,
		{},
		{{Lo: -1, Hi: 0}},
		{{Lo: 3, Hi: 2}},
		{{Lo: 0, Hi: option.MaxSelectableFileIndex + 1}},
	} {
		if s, err := option.FileSelectionFromRanges(badRanges); !errors.Is(err, option.ErrInvalidFileSelection) || s.IsValid() {
			t.Fatalf("FileSelectionFromRanges(%+v) = (%+v, %v), want ErrInvalidFileSelection", badRanges, s, err)
		}
	}
	for _, badIndices := range [][]int{nil, {}, {-1}, {option.MaxSelectableFileIndex + 1}} {
		if s, err := option.FileSelectionFromIndices(badIndices); !errors.Is(err, option.ErrInvalidFileSelection) || s.IsValid() {
			t.Fatalf("FileSelectionFromIndices(%+v) = (%+v, %v), want ErrInvalidFileSelection", badIndices, s, err)
		}
	}

	var dst option.FileSelection
	if err := dst.UnmarshalText([]byte("2,0,1")); err != nil || dst.String() != "0-2" {
		t.Fatalf("UnmarshalText = (%v, %v)", dst, err)
	}
	if text, err := dst.MarshalText(); err != nil || string(text) != "0-2" {
		t.Fatalf("MarshalText = (%s, %v)", text, err)
	}
	if err := dst.UnmarshalText([]byte("x")); !errors.Is(err, option.ErrInvalidFileSelection) || dst.IsValid() {
		t.Fatalf("UnmarshalText(x) must reset: %v", err)
	}
	var nilSel *option.FileSelection
	if err := nilSel.UnmarshalText([]byte("0")); !errors.Is(err, option.ErrNilReceiver) {
		t.Fatalf("nil UnmarshalText = %v", err)
	}
}

func assertFileSelection(t *testing.T, in, canon string, count int, has, not []int, wantRanges []option.IndexRange) {
	t.Helper()
	s, err := option.ParseFileSelection(in)
	if err != nil || !s.IsValid() || s.String() != canon || s.Count() != count {
		t.Fatalf("ParseFileSelection(%q) = (%q, count=%d, %v)", in, s.String(), s.Count(), err)
	}
	if !slices.Equal(s.Ranges(), wantRanges) {
		t.Fatalf("ParseFileSelection(%q).Ranges() = %+v, want %+v", in, s.Ranges(), wantRanges)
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
	for _, seed := range []string{"0", "0-3,5", "9,8,0-5", "1048575", "1048576", "-1", "5-3", "", "0,,2"} {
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
		fromRanges, err := option.FileSelectionFromRanges(s.Ranges())
		if err != nil || !fromRanges.Equal(s) {
			t.Fatalf("FileSelectionFromRanges round-trip failed for %q: %v", raw, err)
		}
		if s.Contains(-1) || s.Contains(option.MaxSelectableFileIndex+1) {
			t.Fatalf("ParseFileSelection(%q) contains out-of-range index", raw)
		}
	})
}
