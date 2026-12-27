package rangesteal

import (
	"math"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/ports"
)

func FuzzComputeSplitPoint(f *testing.F) {
	f.Add(int64(0), int64(0), int64(0))
	f.Add(int64(0), int64(4096), int64(4096))
	f.Add(int64(0), int64(8192), int64(4096))
	f.Add(int64(0), int64(math.MaxInt64), int64(8192))
	f.Add(int64(math.MaxInt64-8192), int64(math.MaxInt64), int64(8192))
	f.Add(int64(math.MaxInt64-4096), int64(math.MaxInt64), int64(4096))
	f.Add(int64(10000), int64(4096), int64(8192))

	f.Fuzz(func(t *testing.T, cursor, end, minSplit int64) {
		if cursor < 0 || end < 0 {
			return
		}
		mid, ok := computeSplitPoint(cursor, end, minSplit)
		if !ok {
			if minSplit >= 2*fsPageAlignBytes && end > cursor && end-cursor >= minSplit {
				t.Fatalf("computeSplitPoint(%d, %d, %d) unexpectedly returned ok=false", cursor, end, minSplit)
			}
			return
		}
		if mid <= cursor || mid >= end {
			t.Fatalf("computeSplitPoint(%d, %d, %d) = %d out of strict (%d, %d)", cursor, end, minSplit, mid, cursor, end)
		}
		if mid%fsPageAlignBytes != 0 {
			t.Fatalf("computeSplitPoint(%d, %d, %d) = %d not %d-aligned", cursor, end, minSplit, mid, fsPageAlignBytes)
		}
		effMin := max(minSplit, fsPageAlignBytes)
		if end-cursor < effMin {
			t.Fatalf("computeSplitPoint(%d, %d, %d) split below effMin %d", cursor, end, minSplit, effMin)
		}
	})
}

func FuzzComputeBackoff(f *testing.F) {
	f.Add(int64(0), 0, int64(0))
	f.Add(int64(10*time.Millisecond), 1, int64(0))
	f.Add(int64(5*time.Second), 5, int64(60*time.Second))
	f.Add(int64((1<<60)+1), 5, int64(0))
	f.Add(int64(5*time.Second), math.MinInt, int64(math.MaxInt64))
	f.Add(int64(math.MaxInt64), math.MaxInt, int64(math.MaxInt64))
	f.Add(int64(math.MinInt64), -1, int64(-100))

	f.Fuzz(func(t *testing.T, baseNS int64, attempt int, retryAfterNS int64) {
		base := time.Duration(baseNS)
		var err error
		if retryAfterNS != 0 {
			err = &ports.RemoteError{
				Kind:       ports.ErrTransientRemote,
				HTTPStatus: 503,
				RetryAfter: time.Duration(retryAfterNS),
			}
		}
		got := computeBackoff(base, attempt, err)
		if got <= 0 {
			t.Fatalf("computeBackoff(%v, %d, %v) = %v, want > 0", base, attempt, retryAfterNS, got)
		}
		if got > maxRetryAfterCap {
			t.Fatalf("computeBackoff(%v, %d, %v) = %v, exceeds cap %v", base, attempt, retryAfterNS, got, maxRetryAfterCap)
		}
		if attempt < math.MaxInt {
			next := computeBackoff(base, attempt+1, err)
			if next < got {
				t.Fatalf("non-monotonic backoff: attempt %d -> %v, attempt %d -> %v (base=%v retryAfter=%v)",
					attempt, got, attempt+1, next, base, retryAfterNS)
			}
		}
	})
}

func FuzzIsSupportedHTTPURI(f *testing.F) {
	seeds := []string{
		"",
		"http://example.com",
		"https://example.com/file.bin",
		"http://example.com:/file",
		"http://[::1]:/file",
		"https://[2001:db8::1]:443/v6",
		"http://[fe80::1%25eth0]/v6",
		"http://example.com/%ZZ",
		"http://[[[a]/file",
		"http://[not-ipv6]/file",
		"http://user:pass@example.com:8080/a?b=c#d",
		"http://example.com:0/path",
		"http://example.com:65536/path",
		"http://example.com/a#%ZZ",
		"http://[::ffff:192.0.2.1]:80/v4mapped",
		"ftp://example.com/a",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		if !isSupportedHTTPURI(raw) {
			return
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("isSupportedHTTPURI(%q) = true, but url.Parse failed: %v", raw, err)
		}
		if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
			t.Fatalf("isSupportedHTTPURI(%q) = true, unexpected scheme %q", raw, u.Scheme)
		}
		if u.Hostname() == "" {
			t.Fatalf("isSupportedHTTPURI(%q) = true, empty hostname", raw)
		}
		if strings.HasPrefix(u.Host, "[") {
			addr, ipErr := netip.ParseAddr(u.Hostname())
			if ipErr != nil || !addr.Is6() {
				t.Fatalf("isSupportedHTTPURI(%q) = true, invalid IPv6 host %q (err=%v)", raw, u.Hostname(), ipErr)
			}
		}
	})
}

func FuzzExtractURLBaseName(f *testing.F) {
	seeds := []string{
		"",
		"https://example.com/dir/file.zip",
		"https://example.com/dir/foo%252Fbar.zip",
		"https://example.com/dir/hello%20world.zip",
		"https://example.com/dir/../secret.bin",
		"https://example.com/a/b/..%5cfile.bin",
		"https://example.com/",
		"https://example.com/.",
		"https://example.com/..",
		"https://example.com/%ZZ",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		got := extractURLBaseName(raw)
		if got == "" {
			return
		}
		if got == "." || got == ".." {
			t.Fatalf("extractURLBaseName(%q) returned traversal component %q", raw, got)
		}
		if strings.ContainsAny(got, `/\`) {
			t.Fatalf("extractURLBaseName(%q) = %q contains path separator", raw, got)
		}
		if strings.TrimSpace(got) != got {
			t.Fatalf("extractURLBaseName(%q) = %q has untrimmed whitespace", raw, got)
		}
	})
}
