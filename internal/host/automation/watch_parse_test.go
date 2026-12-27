package automation_test

import (
	"bytes"
	"crypto/sha1"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/host/automation"
)

func buildValidTestTorrent(t *testing.T, name string, payload []byte) ([]byte, task.InfoHash) {
	t.Helper()
	pieceLen := int64(16384)
	if len(payload) == 0 {
		payload = []byte("hello-kakera-watch-torrent")
	}
	digest := sha1.Sum(payload)
	var info bytes.Buffer
	fmt.Fprintf(&info, "d6:lengthi%de4:name%d:%s12:piece lengthi%de6:pieces20:", len(payload), len(name), name, pieceLen)
	info.Write(digest[:])
	info.WriteByte('e')

	infoBytes := info.Bytes()
	infoDigest := sha1.Sum(infoBytes)
	ih, err := task.InfoHashFromBytes(infoDigest[:])
	if err != nil {
		t.Fatalf("InfoHashFromBytes: %v", err)
	}

	const announce = "http://tracker.test/announce"
	var root bytes.Buffer
	fmt.Fprintf(&root, "d8:announce%d:%s4:info", len(announce), announce)
	root.Write(infoBytes)
	root.WriteByte('e')
	return root.Bytes(), ih
}

type failClosedEnum interface {
	comparable
	IsValid() bool
	String() string
	MarshalText() ([]byte, error)
}

func assertFailClosedEnum[T failClosedEnum](
	t *testing.T,
	all []T,
	parse func(string) (T, error),
	unmarshal func(*T, []byte) error,
	badInputs ...string,
) {
	t.Helper()
	var zero T
	if zero.IsValid() || zero.String() != "invalid" {
		t.Fatalf("zero %T: valid=%v str=%q", zero, zero.IsValid(), zero.String())
	}
	if _, err := zero.MarshalText(); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("zero %T MarshalText err = %v, want ErrInvalidArgument", zero, err)
	}
	if err := unmarshal(nil, []byte(all[0].String())); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("nil %T UnmarshalText err = %v, want ErrInvalidArgument", zero, err)
	}
	for _, v := range all {
		assertSingleEnumRoundTrip(t, v, parse, unmarshal)
	}
	for _, bad := range badInputs {
		decoded := all[0]
		if err := unmarshal(&decoded, []byte(bad)); !errors.Is(err, automation.ErrInvalidArgument) || decoded.IsValid() {
			t.Fatalf("%T UnmarshalText(%q) = (%v, %v), want ErrInvalidArgument & invalid", zero, bad, decoded, err)
		}
	}
}

func assertSingleEnumRoundTrip[T failClosedEnum](
	t *testing.T,
	v T,
	parse func(string) (T, error),
	unmarshal func(*T, []byte) error,
) {
	t.Helper()
	if !v.IsValid() {
		t.Fatalf("%T(%v) must be valid", v, v)
	}
	parsed, err := parse("  " + strings.ToUpper(v.String()) + " ")
	if err != nil || parsed != v {
		t.Fatalf("parse(%q) = (%v, %v), want %v", v.String(), parsed, err, v)
	}
	txt, err := v.MarshalText()
	if err != nil || string(txt) != v.String() {
		t.Fatalf("MarshalText(%v) = (%q, %v)", v, txt, err)
	}
	var decoded T
	if err := unmarshal(&decoded, txt); err != nil || decoded != v {
		t.Fatalf("UnmarshalText(%q) = (%v, %v), want %v", txt, decoded, err, v)
	}
}

func TestEnums_RoundTripAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("WatchOnSuccess", func(t *testing.T) {
		assertFailClosedEnum(t, automation.AllWatchOnSuccess(), automation.ParseWatchOnSuccess, (*automation.WatchOnSuccess).UnmarshalText, "", "explode")
	})
	t.Run("WatchOnError", func(t *testing.T) {
		assertFailClosedEnum(t, automation.AllWatchOnError(), automation.ParseWatchOnError, (*automation.WatchOnError).UnmarshalText, "", "delete")
	})
	t.Run("WatchFileKind", func(t *testing.T) {
		assertFailClosedEnum(t, automation.AllWatchFileKinds(), automation.ParseWatchFileKind, (*automation.WatchFileKind).UnmarshalText, "", "nzb")
	})
	t.Run("WatchResultStatus", func(t *testing.T) {
		assertFailClosedEnum(t, automation.AllWatchResultStatuses(), automation.ParseWatchResultStatus, (*automation.WatchResultStatus).UnmarshalText, "", "unknown")
	})
	t.Run("RSSItemStatus", func(t *testing.T) {
		assertFailClosedEnum(t, automation.AllRSSItemStatuses(), automation.ParseRSSItemStatus, (*automation.RSSItemStatus).UnmarshalText, "", "bogus")
	})
	t.Run("RSSMatchField", func(t *testing.T) {
		assertFailClosedEnum(t, automation.AllRSSMatchFields(), automation.ParseRSSMatchField, (*automation.RSSMatchField).UnmarshalText, "", "author")
	})
}

func TestWatchFileKindForExtensionAndName(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name string
		want automation.WatchFileKind
	}{
		{"ubuntu.torrent", automation.WatchFileKindTorrent},
		{"UBUNTU.TORRENT", automation.WatchFileKindTorrent},
		{"item.magnet", automation.WatchFileKindMagnet},
		{"batch.urls", automation.WatchFileKindURLs},
		{"links.TXT", automation.WatchFileKindURLs},
	}
	for _, tc := range cases {
		got, err := automation.WatchFileKindForName(tc.name)
		if err != nil || got != tc.want {
			t.Fatalf("WatchFileKindForName(%q) = (%v, %v), want %v", tc.name, got, err, tc.want)
		}
	}
	for _, bad := range []string{"readme.md", "noext", "item.nzb", ""} {
		if _, err := automation.WatchFileKindForName(bad); !errors.Is(err, automation.ErrUnsupportedFile) {
			t.Fatalf("WatchFileKindForName(%q) err = %v, want ErrUnsupportedFile", bad, err)
		}
	}
}

func TestParseWatchFile_Torrent(t *testing.T) {
	defer goleak.VerifyNone(t)

	blob, wantIH := buildValidTestTorrent(t, "sample.iso", []byte("torrent-content-bytes"))
	blobCopy := bytes.Clone(blob)
	parsed, err := automation.ParseWatchFile(automation.WatchFileKindTorrent, blobCopy)
	if err != nil {
		t.Fatalf("ParseWatchFile(torrent): %v", err)
	}
	if parsed.Kind != automation.WatchFileKindTorrent || !parsed.InfoHash.Equal(wantIH) || !bytes.Equal(parsed.MetaBlob, blob) {
		t.Fatalf("unexpected parsed torrent: kind=%v ih=%v len=%d", parsed.Kind, parsed.InfoHash, len(parsed.MetaBlob))
	}
	blobCopy[0] = 'X'
	if !bytes.Equal(parsed.MetaBlob, blob) {
		t.Fatal("ParseWatchFile must defensively clone torrent MetaBlob")
	}

	if _, err := automation.ParseWatchFile(automation.WatchFileKindTorrent, nil); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("empty torrent err = %v, want ErrInvalidArgument", err)
	}
	if _, err := automation.ParseWatchFile(automation.WatchFileKindTorrent, []byte("not-bencode")); !errors.Is(err, task.ErrInvalidTorrent) {
		t.Fatalf("malformed torrent err = %v, want task.ErrInvalidTorrent", err)
	}
	tooLarge := make([]byte, task.MaxTorrentMetaBytes+1)
	if _, err := automation.ParseWatchFile(automation.WatchFileKindTorrent, tooLarge); !errors.Is(err, automation.ErrFileTooLarge) {
		t.Fatalf("oversized torrent err = %v, want ErrFileTooLarge", err)
	}
}

func TestParseWatchFile_Magnet(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		hexMagnet    = "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=alpha"
		base32Magnet = "magnet:?xt=urn:btih:ABCDEFGHIJKLMNOPQRSTUVWXYZ234567&dn=beta"
	)

	single, err := automation.ParseWatchFile(automation.WatchFileKindMagnet, []byte("\xEF\xBB\xBF\r\n# comment\r\n  "+hexMagnet+"  \r\n\r\n"))
	if err != nil {
		t.Fatalf("ParseWatchFile(single magnet): %v", err)
	}
	if single.Kind != automation.WatchFileKindMagnet || len(single.URIs) != 1 || single.URIs[0] != hexMagnet {
		t.Fatalf("unexpected single magnet result: %+v", single)
	}
	if !single.InfoHash.IsValid() || single.InfoHash.String() != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatalf("unexpected InfoHash: %q", single.InfoHash)
	}

	multi, err := automation.ParseWatchFile(automation.WatchFileKindMagnet, []byte(hexMagnet+"\n# mid\n"+base32Magnet+"\n"))
	if err != nil {
		t.Fatalf("ParseWatchFile(multi magnet): %v", err)
	}
	if len(multi.URIs) != 2 || multi.URIs[0] != hexMagnet || multi.URIs[1] != base32Magnet {
		t.Fatalf("unexpected multi magnet URIs: %v", multi.URIs)
	}

	if _, err := automation.ParseWatchFile(automation.WatchFileKindMagnet, []byte("# only comments\n  \n")); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("empty magnet list err = %v, want ErrInvalidArgument", err)
	}

	_, err = automation.ParseWatchFile(automation.WatchFileKindMagnet, []byte("magnet:?dn=missinghash&tr=https://pt.test/announce?passkey=secret999\n"))
	if !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("malformed magnet err = %v, want ErrInvalidArgument", err)
	}
	if strings.Contains(err.Error(), "secret999") {
		t.Fatalf("error leaked passkey: %s", err.Error())
	}

	if _, err := automation.ParseWatchFile(automation.WatchFileKindMagnet, []byte{0xff, 0xfe}); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("invalid UTF-8 err = %v", err)
	}
	if _, err := automation.ParseWatchFile(automation.WatchFileKindMagnet, []byte(hexMagnet+"\x00\n")); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("control char magnet err = %v", err)
	}

	var maxLines strings.Builder
	for range automation.MaxWatchListEntries {
		maxLines.WriteString(hexMagnet)
		maxLines.WriteByte('\n')
	}
	if res, err := automation.ParseWatchFile(automation.WatchFileKindMagnet, []byte(maxLines.String())); err != nil || len(res.URIs) != automation.MaxWatchListEntries {
		t.Fatalf("500 magnet entries = (%d, %v), want 500", len(res.URIs), err)
	}
	maxLines.WriteString(hexMagnet)
	maxLines.WriteByte('\n')
	if _, err := automation.ParseWatchFile(automation.WatchFileKindMagnet, []byte(maxLines.String())); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("501 magnet entries err = %v, want ErrInvalidArgument", err)
	}
}

func TestParseWatchFile_URLs(t *testing.T) {
	defer goleak.VerifyNone(t)

	validLines := []string{
		"http://example.com/a.bin",
		"HTTPS://example.com:8443/b.bin?id=1",
		"ftp://ftp.example.com/c.bin",
		"ftps://ftps.example.com/d.bin",
		"sftp://sftp.example.com:22/e.bin",
		"s3://my-bucket/path/f.bin",
		"webdav://dav.example.com/g.bin",
		"webdavs://dav.example.com/h.bin",
		"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=item",
	}
	payload := "\xEF\xBB\xBF# header comment\r\n\r\n" + strings.Join(validLines, "\r\n") + "\r\n# footer\r\n"
	parsed, err := automation.ParseWatchFile(automation.WatchFileKindURLs, []byte(payload))
	if err != nil {
		t.Fatalf("ParseWatchFile(urls): %v", err)
	}
	if parsed.Kind != automation.WatchFileKindURLs || len(parsed.URIs) != len(validLines) {
		t.Fatalf("unexpected urls result: kind=%v count=%d", parsed.Kind, len(parsed.URIs))
	}

	invalidURIs := []struct {
		name string
		raw  string
	}{
		{"empty_comments_only", "# nothing here\n   \n"},
		{"file_scheme", "file:///etc/passwd\n"},
		{"javascript_scheme", "javascript:alert(1)\n"},
		{"missing_host", "https:///nohost/file.bin\n"},
		{"bad_port_high", "https://example.com:70000/a.bin\n"},
		{"bad_port_zero", "https://example.com:0/a.bin\n"},
		{"bad_magnet", "magnet:?dn=missing_btih\n"},
		{"control_char", "https://example.com/a\x07b.bin\n"},
		{"embedded_cr", "https://example.com/a\rb.bin\n"},
	}
	for _, tc := range invalidURIs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := automation.ParseWatchFile(automation.WatchFileKindURLs, []byte(tc.raw)); !errors.Is(err, automation.ErrInvalidArgument) {
				t.Fatalf("ParseWatchFile(%s) err = %v, want ErrInvalidArgument", tc.name, err)
			}
		})
	}

	_, err = automation.ParseWatchFile(automation.WatchFileKindURLs, []byte("gopher://user:topsecret@example.com/item?rsskey=myrsssecret\n"))
	if !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("unsupported scheme err = %v", err)
	}
	if strings.Contains(err.Error(), "topsecret") || strings.Contains(err.Error(), "myrsssecret") {
		t.Fatalf("error leaked credentials: %s", err.Error())
	}

	var maxLines strings.Builder
	for i := range automation.MaxWatchListEntries + 1 {
		fmt.Fprintf(&maxLines, "https://example.com/file-%d.bin\n", i)
	}
	if _, err := automation.ParseWatchFile(automation.WatchFileKindURLs, []byte(maxLines.String())); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("501 URL entries err = %v, want ErrInvalidArgument", err)
	}

	if _, err := automation.ParseWatchFile(automation.WatchFileKindInvalid, []byte("https://example.com/a.bin")); !errors.Is(err, automation.ErrUnsupportedFile) {
		t.Fatalf("invalid kind err = %v, want ErrUnsupportedFile", err)
	}
}
