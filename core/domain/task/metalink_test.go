package task_test

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
)

func testHashes(payload []byte) (md5Hex, sha1Hex, sha224Hex, sha256Hex, sha384Hex, sha512Hex string) {
	m := md5.Sum(payload)
	s1 := sha1.Sum(payload)
	s224 := sha256.Sum224(payload)
	s256 := sha256.Sum256(payload)
	s384 := sha512.Sum384(payload)
	s512 := sha512.Sum512(payload)
	return hex.EncodeToString(m[:]),
		hex.EncodeToString(s1[:]),
		hex.EncodeToString(s224[:]),
		hex.EncodeToString(s256[:]),
		hex.EncodeToString(s384[:]),
		hex.EncodeToString(s512[:])
}

func TestParseMetalinkMeta_V4FullAndMirrorSelection(t *testing.T) {
	defer goleak.VerifyNone(t)

	md5H, sha1H, _, sha256H, _, sha512H := testHashes([]byte("Kakera-metalink-v4-payload"))
	doc := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="releases/debian-12.iso">
    <size>4096</size>
    <hash type="md5">%s</hash>
    <hash type="pgp">ignored-pgp-block</hash>
    <hash type="sha-256">%s</hash>
    <hash type="sha-512">%s</hash>
    <pieces type="sha-1" length="1024">
      <hash>%s</hash>
    </pieces>
    <metaurl mediatype="torrent">https://tracker.example/debian.torrent</metaurl>
    <url priority="20" location="de">http://de.example/debian-12.iso</url>
    <url location="fallback">https://fallback.example/debian-12.iso</url>
    <url priority="5" location="us">https://us1.example/debian-12.iso</url>
    <url priority="5" location="jp">https://jp1.example/debian-12.iso</url>
    <url priority="10" location="ftp">ftp://ftp.example/debian-12.iso</url>
    <url priority="15">rsync://rsync.example/debian-12.iso</url>
    <url priority="20" location="de-dup">http://de.example/debian-12.iso</url>
  </file>
  <file name="SHA256SUMS">
    <hash type="sha-1">%s</hash>
    <url priority="1">ftps://secure-ftp.example/SHA256SUMS</url>
    <url priority="2">ftp://plain-ftp.example/SHA256SUMS</url>
    <url priority="3">https://http-backup.example/SHA256SUMS</url>
  </file>
</metalink>`, md5H, sha256H, sha512H, sha1H, sha1H)

	// 验证含 UTF-8 BOM 也能正常解析。
	withBOM := append([]byte{0xEF, 0xBB, 0xBF}, []byte(doc)...)
	meta, err := task.ParseMetalinkMeta(withBOM)
	if err != nil {
		t.Fatalf("ParseMetalinkMeta(v4): %v", err)
	}
	if meta.Version != 4 || len(meta.Files) != 2 {
		t.Fatalf("meta = (v%d, %d files), want (v4, 2 files)", meta.Version, len(meta.Files))
	}

	f0 := meta.Files[0]
	if f0.Name != "releases/debian-12.iso" {
		t.Fatalf("f0.Name = %q, want releases/debian-12.iso", f0.Name)
	}
	if sz, ok := f0.Size.Get(); !ok || sz != 4096 {
		t.Fatalf("f0.Size = (%d, %v), want (4096, true)", sz, ok)
	}
	cs0, ok := f0.Checksum.Get()
	if !ok || cs0.Algorithm() != option.ChecksumSHA512 || cs0.HexDigest() != sha512H {
		t.Fatalf("f0.Checksum = (%v, %v), want sha-512=%s", cs0, ok, sha512H)
	}
	wantAllURLs := []string{
		"https://us1.example/debian-12.iso",
		"https://jp1.example/debian-12.iso",
		"ftp://ftp.example/debian-12.iso",
		"http://de.example/debian-12.iso",
		"http://de.example/debian-12.iso",
		"https://fallback.example/debian-12.iso",
	}
	gotAllURLs := make([]string, len(f0.URLs))
	for i, u := range f0.URLs {
		gotAllURLs[i] = u.URI
	}
	if !slices.Equal(gotAllURLs, wantAllURLs) {
		t.Fatalf("f0.URLs order = %v, want %v", gotAllURLs, wantAllURLs)
	}
	if f0.URLs[0].Priority != 5 || f0.URLs[0].Location != "us" {
		t.Fatalf("f0.URLs[0] = %+v, want priority=5 location=us", f0.URLs[0])
	}

	// 同协议镜像组提取：最高优先级为 https，返回去重后的全部 http/https 镜像且过滤 ftp。
	wantHTTPMirrors := []string{
		"https://us1.example/debian-12.iso",
		"https://jp1.example/debian-12.iso",
		"http://de.example/debian-12.iso",
		"https://fallback.example/debian-12.iso",
	}
	if got := f0.SelectProtocolMirrorURIs(); !slices.Equal(got, wantHTTPMirrors) {
		t.Fatalf("f0.SelectProtocolMirrorURIs() = %v, want %v", got, wantHTTPMirrors)
	}

	// 第二个文件最高优先级为 ftps，提取全部 ftp/ftps 镜像且过滤 https。
	f1 := meta.Files[1]
	if f1.Size.IsSome() {
		t.Fatalf("f1.Size expected None, got %+v", f1.Size)
	}
	cs1, ok := f1.Checksum.Get()
	if !ok || cs1.Algorithm() != option.ChecksumSHA1 || cs1.HexDigest() != sha1H {
		t.Fatalf("f1.Checksum = (%v, %v), want sha-1", cs1, ok)
	}
	wantFTPMirrors := []string{
		"ftps://secure-ftp.example/SHA256SUMS",
		"ftp://plain-ftp.example/SHA256SUMS",
	}
	if got := f1.SelectProtocolMirrorURIs(); !slices.Equal(got, wantFTPMirrors) {
		t.Fatalf("f1.SelectProtocolMirrorURIs() = %v, want %v", got, wantFTPMirrors)
	}
}

func TestParseMetalinkMeta_V3PreferenceHashAndPiecesIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	md5H, _, sha224H, sha256H, sha384H, _ := testHashes([]byte("Kakera-metalink-v3-payload"))
	// 故意在 <pieces> 内放入 sha512 分片哈希，验证其不会被误当成整文件校验和。
	_, _, _, _, _, fakePieceSHA512 := testHashes([]byte("piece-0-only"))
	doc := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<metalink version="3.0" xmlns="http://www.metalinker.org/">
  <files>
    <file name="bundle/app.tar.xz">
      <size>8192</size>
      <verification>
        <hash type="md5">%s</hash>
        <hash type="sha224">%s</hash>
        <hash type="sha256">%s</hash>
        <hash type="sha384">%s</hash>
        <hash type="ed2k">ignored</hash>
        <pieces type="sha512" length="4096">
          <hash piece="0">%s</hash>
        </pieces>
      </verification>
      <resources>
        <url type="bittorrent" preference="100">http://ignored.example/app.torrent</url>
        <url type="http" location="eu" preference="40">http://eu.example/app.tar.xz</url>
        <url type="https" location="us" preference="100">https://us.example/app.tar.xz</url>
        <url type="http" location="cn" preference="100">https://cn.example/app.tar.xz</url>
        <url type="http" location="tail">http://tail.example/app.tar.xz</url>
      </resources>
    </file>
  </files>
</metalink>`, md5H, sha224H, sha256H, sha384H, fakePieceSHA512)

	meta, err := task.ParseMetalinkMeta([]byte(doc))
	if err != nil {
		t.Fatalf("ParseMetalinkMeta(v3): %v", err)
	}
	if meta.Version != 3 || len(meta.Files) != 1 {
		t.Fatalf("meta = (v%d, %d files), want (v3, 1 file)", meta.Version, len(meta.Files))
	}
	f := meta.Files[0]
	cs, ok := f.Checksum.Get()
	if !ok || cs.Algorithm() != option.ChecksumSHA384 || cs.HexDigest() != sha384H {
		t.Fatalf("v3 strongest checksum = (%v, %v), want sha-384 (must ignore <pieces> sha512)", cs, ok)
	}
	want := []string{
		"https://us.example/app.tar.xz",
		"https://cn.example/app.tar.xz",
		"http://eu.example/app.tar.xz",
		"http://tail.example/app.tar.xz",
	}
	if got := f.SelectProtocolMirrorURIs(); !slices.Equal(got, want) {
		t.Fatalf("v3 sorted mirrors = %v, want %v", got, want)
	}
	if f.URLs[0].Priority != 1 || f.URLs[1].Priority != 1 || f.URLs[2].Priority != 61 {
		t.Fatalf("v3 inverted priorities = [%d, %d, %d], want [1, 1, 61]",
			f.URLs[0].Priority, f.URLs[1].Priority, f.URLs[2].Priority)
	}
}

func TestParseMetalinkMeta_SecurityRejections(t *testing.T) {
	defer goleak.VerifyNone(t)

	_, _, _, sha256H, _, _ := testHashes([]byte("ok"))

	xxeDoc := `<?xml version="1.0"?>
<!DOCTYPE metalink [<!ENTITY xxe SYSTEM "file:///etc/passwd">]>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="ok.bin"><url>https://example.com/&xxe;</url></file>
</metalink>`

	billionLaughs := `<?xml version="1.0"?>
<!DOCTYPE lolz [
  <!ENTITY lol "lol">
  <!ENTITY lol2 "&lol;&lol;&lol;&lol;">
]>
<metalink xmlns="urn:ietf:params:xml:ns:metalink">
  <file name="ok.bin"><url>https://example.com/a</url></file>
</metalink>`

	unsupportedSchemesDoc := `<metalink><file name="a.bin">` +
		`<url>magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa</url>` +
		`<url>file:///etc/passwd</url></file></metalink>`

	cases := []struct {
		name      string
		data      []byte
		extraErrs []error
	}{
		{name: "empty", data: nil},
		{name: "invalid_utf8", data: []byte{0xff, 0xfe, '<'}},
		{name: "wrong_root", data: []byte(`<rss><file name="a.bin"><url>https://example.com/a</url></file></rss>`)},
		{name: "xxe_doctype", data: []byte(xxeDoc)},
		{name: "billion_laughs_doctype", data: []byte(billionLaughs)},
		{name: "no_files", data: []byte(`<metalink xmlns="urn:ietf:params:xml:ns:metalink"></metalink>`)},
		{name: "missing_name", data: []byte(`<metalink><file><url>https://example.com/a</url></file></metalink>`)},
		{name: "path_traversal_dotdot", data: []byte(`<metalink><file name="../evil.sh"><url>https://example.com/a</url></file></metalink>`), extraErrs: []error{pathalg.ErrPathTraversal}},
		{name: "path_traversal_nested", data: []byte(`<metalink><file name="sub/../../evil.sh"><url>https://example.com/a</url></file></metalink>`), extraErrs: []error{pathalg.ErrPathTraversal}},
		{name: "abs_path", data: []byte(`<metalink><file name="/etc/passwd"><url>https://example.com/a</url></file></metalink>`), extraErrs: []error{pathalg.ErrPathTraversal}},
		{name: "backslash_path", data: []byte(`<metalink><file name="sub\evil.bin"><url>https://example.com/a</url></file></metalink>`)},
		{name: "windows_reserved_name", data: []byte(`<metalink><file name="sub/CON.txt"><url>https://example.com/a</url></file></metalink>`), extraErrs: []error{pathalg.ErrReservedName}},
		{name: "trailing_space_name", data: []byte(`<metalink><file name="bad.bin "><url>https://example.com/a</url></file></metalink>`)},
		{name: "duplicate_file_case_insensitive", data: []byte(`<metalink><file name="App.iso"><url>https://a.example/1</url></file><file name="app.iso"><url>https://a.example/2</url></file></metalink>`)},
		{name: "dir_prefix_conflict_dir_first", data: []byte(`<metalink><file name="sub/a.bin"><url>https://a.example/1</url></file><file name="sub"><url>https://a.example/2</url></file></metalink>`)},
		{name: "dir_prefix_conflict_file_first", data: []byte(`<metalink><file name="sub"><url>https://a.example/1</url></file><file name="sub/a.bin"><url>https://a.example/2</url></file></metalink>`)},
		{name: "dir_prefix_conflict_case_insensitive", data: []byte(`<metalink><file name="Sub/Nested/a.bin"><url>https://a.example/1</url></file><file name="sub/nested"><url>https://a.example/2</url></file></metalink>`)},
		{name: "dir_prefix_conflict_v3", data: []byte(`<metalink version="3.0"><files><file name="pkg"><resources><url>https://a.example/1</url></resources></file><file name="pkg/inner/a.bin"><resources><url>https://a.example/2</url></resources></file></files></metalink>`)},
		{name: "bad_hash_hex", data: []byte(`<metalink><file name="a.bin"><hash type="sha-256">not-hex</hash><url>https://example.com/a</url></file></metalink>`), extraErrs: []error{option.ErrInvalidChecksum}},
		{name: "conflicting_same_algo_hash", data: []byte(fmt.Sprintf(`<metalink><file name="a.bin"><hash type="sha-256">%s</hash><hash type="sha-256">%s</hash><url>https://example.com/a</url></file></metalink>`, sha256H, strings.Repeat("0", 64)))},
		{name: "negative_size", data: []byte(`<metalink><file name="a.bin"><size>-1</size><url>https://example.com/a</url></file></metalink>`)},
		{name: "only_unsupported_schemes", data: []byte(unsupportedSchemesDoc)},
		{name: "missing_url_host", data: []byte(`<metalink><file name="a.bin"><url>https:///no-host</url></file></metalink>`)},
		{name: "url_control_char", data: []byte("<metalink><file name=\"a.bin\"><url>https://example.com/a\r\nX-Bad: 1</url></file></metalink>")},
		{name: "invalid_v4_priority", data: []byte(`<metalink xmlns="urn:ietf:params:xml:ns:metalink"><file name="a.bin"><url priority="0">https://example.com/a</url></file></metalink>`)},
		{name: "invalid_v3_preference", data: []byte(`<metalink version="3.0"><files><file name="a.bin"><resources><url preference="101">https://example.com/a</url></resources></file></files></metalink>`)},
		{name: "trailing_element", data: []byte(`<metalink><file name="a.bin"><url>https://example.com/a</url></file></metalink><extra/>`)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta, err := task.ParseMetalinkMeta(tc.data)
			if !errors.Is(err, task.ErrInvalidMetalink) {
				t.Fatalf("ParseMetalinkMeta(%s) = (%+v, %v), want ErrInvalidMetalink", tc.name, meta, err)
			}
			for _, want := range tc.extraErrs {
				if !errors.Is(err, want) {
					t.Fatalf("ParseMetalinkMeta(%s) err = %v, want wrapped %v", tc.name, err, want)
				}
			}
		})
	}
}

func TestParseMetalinkMeta_LimitsEnforced(t *testing.T) {
	defer goleak.VerifyNone(t)

	// 体积超限。
	oversized := make([]byte, task.MaxMetalinkBytes+1)
	for i := range oversized {
		oversized[i] = ' '
	}
	if _, err := task.ParseMetalinkMeta(oversized); !errors.Is(err, task.ErrInvalidMetalink) {
		t.Fatalf("oversized err = %v, want ErrInvalidMetalink", err)
	}

	// 文件数超限。
	var manyFiles strings.Builder
	manyFiles.WriteString(`<metalink xmlns="urn:ietf:params:xml:ns:metalink">`)
	for i := range task.MaxMetalinkFiles + 1 {
		fmt.Fprintf(&manyFiles, `<file name="f%d.bin"><url>https://example.com/f%d.bin</url></file>`, i, i)
	}
	manyFiles.WriteString(`</metalink>`)
	if _, err := task.ParseMetalinkMeta([]byte(manyFiles.String())); !errors.Is(err, task.ErrInvalidMetalink) {
		t.Fatalf("too many files err = %v, want ErrInvalidMetalink", err)
	}

	// 单文件 URL 数超限。
	var manyURLs strings.Builder
	manyURLs.WriteString(`<metalink xmlns="urn:ietf:params:xml:ns:metalink"><file name="one.bin">`)
	for i := range task.MaxMetalinkURLsPerFile + 1 {
		fmt.Fprintf(&manyURLs, `<url priority="%d">https://m%d.example/one.bin</url>`, i+1, i)
	}
	manyURLs.WriteString(`</file></metalink>`)
	if _, err := task.ParseMetalinkMeta([]byte(manyURLs.String())); !errors.Is(err, task.ErrInvalidMetalink) {
		t.Fatalf("too many URLs err = %v, want ErrInvalidMetalink", err)
	}
}
