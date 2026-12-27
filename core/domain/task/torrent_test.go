package task_test

import (
	"bytes"
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/task"
)

func bStr(s string) []byte {
	return []byte(strconv.Itoa(len(s)) + ":" + s)
}

func bBytes(b []byte) []byte {
	var out bytes.Buffer
	out.WriteString(strconv.Itoa(len(b)))
	out.WriteByte(':')
	out.Write(b)
	return out.Bytes()
}

func bInt(n int64) []byte {
	return []byte("i" + strconv.FormatInt(n, 10) + "e")
}

func bList(items ...[]byte) []byte {
	var out bytes.Buffer
	out.WriteByte('l')
	for _, it := range items {
		out.Write(it)
	}
	out.WriteByte('e')
	return out.Bytes()
}

func bDict(kvs ...[]byte) []byte {
	var out bytes.Buffer
	out.WriteByte('d')
	for _, kv := range kvs {
		out.Write(kv)
	}
	out.WriteByte('e')
	return out.Bytes()
}

func TestParseTorrentMeta_SingleFileAndPrivateAndTrackers(t *testing.T) {
	pieces := bytes.Repeat([]byte{0xab}, 40)
	rawInfo := bDict(
		bStr("length"), bInt(20480),
		bStr("name"), bStr("ubuntu-24.04.iso"),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(pieces),
		bStr("private"), bInt(1),
	)
	blob := bDict(
		bStr("announce"), bStr("https://tracker1.example/announce"),
		bStr("announce-list"), bList(
			bList(bStr("https://tracker1.example/announce"), bStr("https://tracker2.example/announce")),
			bList(bStr("udp://tracker3.example:6969/announce")),
		),
		bStr("info"), rawInfo,
		bStr("url-list"), bStr("https://cdn.example/ubuntu-24.04.iso"),
	)

	meta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	wantSum := sha1.Sum(rawInfo)
	wantHash := hex.EncodeToString(wantSum[:])
	if !meta.InfoHash.IsValid() || meta.InfoHash.String() != wantHash {
		t.Fatalf("InfoHash = %q, want %q", meta.InfoHash.String(), wantHash)
	}
	if meta.Name != "ubuntu-24.04.iso" || meta.Mode != "single" || !meta.Private || meta.PieceLength != 16384 || meta.TotalLength != 20480 {
		t.Fatalf("unexpected meta header: %+v", meta)
	}
	if len(meta.Files) != 1 || meta.Files[0].Length != 20480 || meta.Files[0].Padding || !slices.Equal(meta.Files[0].Path, []string{"ubuntu-24.04.iso"}) {
		t.Fatalf("unexpected Files: %+v", meta.Files)
	}
	wantTrackers := []string{
		"https://tracker1.example/announce",
		"https://tracker2.example/announce",
		"udp://tracker3.example:6969/announce",
	}
	if !slices.Equal(meta.Trackers, wantTrackers) {
		t.Fatalf("Trackers = %v, want %v", meta.Trackers, wantTrackers)
	}
	wantAnnounceList := [][]string{
		{"https://tracker1.example/announce", "https://tracker2.example/announce"},
		{"udp://tracker3.example:6969/announce"},
	}
	if len(meta.AnnounceList) != len(wantAnnounceList) ||
		!slices.Equal(meta.AnnounceList[0], wantAnnounceList[0]) ||
		!slices.Equal(meta.AnnounceList[1], wantAnnounceList[1]) {
		t.Fatalf("AnnounceList = %v, want %v", meta.AnnounceList, wantAnnounceList)
	}
	if !slices.Equal(meta.WebSeeds, []string{"https://cdn.example/ubuntu-24.04.iso"}) {
		t.Fatalf("WebSeeds = %v", meta.WebSeeds)
	}
}

func TestParseTorrentMeta_MultiFileAndWebSeedListAndUTF8(t *testing.T) {
	pieces := bytes.Repeat([]byte{0x11}, 20)
	rawInfo := bDict(
		bStr("files"), bList(
			bDict(
				bStr("length"), bInt(100),
				bStr("path"), bList(bStr("cd1"), bStr("track1.flac")),
			),
			bDict(
				bStr("length"), bInt(200),
				bStr("path"), bList(bStr("fallback.txt")),
				bStr("path.utf-8"), bList(bStr("extras"), bStr("notes-utf8.txt")),
			),
		),
		bStr("name"), bStr("album-fallback"),
		bStr("name.utf-8"), bStr("album-utf8"),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(pieces),
		bStr("private"), bInt(0),
	)
	blob := bDict(
		bStr("info"), rawInfo,
		bStr("url-list"), bList(
			bStr("https://mirror1.example/"),
			bStr("https://mirror2.example/"),
			bStr("https://mirror1.example/"),
		),
	)

	meta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta(multi): %v", err)
	}
	if meta.Private {
		t.Fatal("private=0 must parse as Private=false")
	}
	if meta.Name != "album-utf8" || meta.Mode != "multi" || meta.TotalLength != 300 {
		t.Fatalf("unexpected multi meta: %+v", meta)
	}
	if len(meta.Files) != 2 {
		t.Fatalf("len(Files) = %d, want 2", len(meta.Files))
	}
	if !slices.Equal(meta.Files[0].Path, []string{"album-utf8", "cd1", "track1.flac"}) || meta.Files[0].Length != 100 {
		t.Fatalf("Files[0] = %+v", meta.Files[0])
	}
	if !slices.Equal(meta.Files[1].Path, []string{"album-utf8", "extras", "notes-utf8.txt"}) || meta.Files[1].Length != 200 {
		t.Fatalf("Files[1] = %+v", meta.Files[1])
	}
	if !slices.Equal(meta.WebSeeds, []string{"https://mirror1.example/", "https://mirror2.example/"}) {
		t.Fatalf("WebSeeds = %v", meta.WebSeeds)
	}
}

func TestParseTorrentMeta_ZeroByteSingleFile(t *testing.T) {
	rawInfo := bDict(
		bStr("length"), bInt(0),
		bStr("name"), bStr("empty.txt"),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(nil),
	)
	blob := bDict(bStr("info"), rawInfo)
	meta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta(0-byte): %v", err)
	}
	if meta.TotalLength != 0 || len(meta.Files) != 1 || meta.Files[0].Length != 0 {
		t.Fatalf("unexpected 0-byte meta: %+v", meta)
	}
}

func TestParseTorrentMeta_RejectsMalformedFailClosed(t *testing.T) {
	validInfo := bDict(
		bStr("length"), bInt(10),
		bStr("name"), bStr("ok.bin"),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(bytes.Repeat([]byte{0x01}, 20)),
	)
	validTorrent := bDict(bStr("info"), validInfo)

	cases := map[string][]byte{
		"empty":            nil,
		"non-dict list":    []byte("le"),
		"non-dict int":     []byte("i42e"),
		"non-dict str":     []byte("3:abc"),
		"trailing garbage": append(bytes.Clone(validTorrent), 'x'),
		"trailing dict":    append(bytes.Clone(validTorrent), []byte("de")...),
		"missing info":     bDict(bStr("announce"), bStr("http://t.example")),
		"info not dict":    bDict(bStr("info"), bStr("oops")),
		"duplicate root":   bDict(bStr("info"), validInfo, bStr("info"), validInfo),
		"duplicate info": bDict(bStr("info"), bDict(
			bStr("length"), bInt(10),
			bStr("name"), bStr("a"),
			bStr("name"), bStr("b"),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 20)),
		)),
		"negative zero int": []byte("d1:ai-0ee"),
		"leading zero int":  []byte("d1:ai01ee"),
		"leading zero len":  []byte("d01:a1:be"),
		"truncated string":  []byte("d4:info99:short"),
		"unterminated dict": []byte("d4:infode"),
		"deeply nested":     []byte(strings.Repeat("d1:a", 70) + "i1e" + strings.Repeat("e", 70)),
		"both len and files": bDict(bStr("info"), bDict(
			bStr("files"), bList(bDict(bStr("length"), bInt(1), bStr("path"), bList(bStr("a")))),
			bStr("length"), bInt(1),
			bStr("name"), bStr("x"),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 20)),
		)),
		"neither len nor files": bDict(bStr("info"), bDict(
			bStr("name"), bStr("x"),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 20)),
		)),
		"zero piece length": bDict(bStr("info"), bDict(
			bStr("length"), bInt(10),
			bStr("name"), bStr("x"),
			bStr("piece length"), bInt(0),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 20)),
		)),
		"negative file length": bDict(bStr("info"), bDict(
			bStr("length"), bInt(-1),
			bStr("name"), bStr("x"),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 20)),
		)),
		"bad pieces len mod 20": bDict(bStr("info"), bDict(
			bStr("length"), bInt(10),
			bStr("name"), bStr("x"),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 19)),
		)),
		"pieces count mismatch": bDict(bStr("info"), bDict(
			bStr("length"), bInt(40000),
			bStr("name"), bStr("x"),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 20)),
		)),
		"private not int": bDict(bStr("info"), bDict(
			bStr("length"), bInt(10),
			bStr("name"), bStr("x"),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 20)),
			bStr("private"), bStr("1"),
		)),
		"private int out of range positive": bDict(bStr("info"), bDict(
			bStr("length"), bInt(10),
			bStr("name"), bStr("x"),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 20)),
			bStr("private"), bInt(2),
		)),
		"private int out of range negative": bDict(bStr("info"), bDict(
			bStr("length"), bInt(10),
			bStr("name"), bStr("x"),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 20)),
			bStr("private"), bInt(-1),
		)),
		"empty files list": bDict(bStr("info"), bDict(
			bStr("files"), bList(),
			bStr("name"), bStr("x"),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(nil),
		)),
		"empty file path segment": bDict(bStr("info"), bDict(
			bStr("files"), bList(bDict(bStr("length"), bInt(1), bStr("path"), bList(bStr("")))),
			bStr("name"), bStr("x"),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 20)),
		)),
		"bad announce type": bDict(
			bStr("announce"), bInt(123),
			bStr("info"), validInfo,
		),
		"bad url-list type": bDict(
			bStr("info"), validInfo,
			bStr("url-list"), bInt(1),
		),
		"bad creation date type": bDict(
			bStr("creation date"), bStr("2026-01-01"),
			bStr("info"), validInfo,
		),
		"bad comment type": bDict(
			bStr("comment"), bInt(42),
			bStr("info"), validInfo,
		),
		"bad comment.utf-8 type": bDict(
			bStr("comment.utf-8"), bInt(42),
			bStr("info"), validInfo,
		),
		"bad file attr type": bDict(bStr("info"), bDict(
			bStr("files"), bList(bDict(
				bStr("attr"), bInt(1),
				bStr("length"), bInt(10),
				bStr("path"), bList(bStr("a.bin")),
			)),
			bStr("name"), bStr("x"),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 20)),
		)),
		"missing name": bDict(bStr("info"), bDict(
			bStr("length"), bInt(10),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(bytes.Repeat([]byte{1}, 20)),
		)),
	}

	for name, blob := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := task.ParseTorrentMeta(blob); !errors.Is(err, task.ErrInvalidTorrent) {
				t.Fatalf("ParseTorrentMeta(%s) err = %v, want ErrInvalidTorrent", name, err)
			}
		})
	}
}

func TestParseMagnetInfoHash(t *testing.T) {
	raw20 := []byte{
		0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0xfe, 0xdc,
		0xba, 0x98, 0x76, 0x54, 0x32, 0x10, 0xaa, 0xbb, 0xcc, 0xdd,
	}
	wantHex := hex.EncodeToString(raw20)
	b32Upper := base32.StdEncoding.EncodeToString(raw20)
	b32Lower := strings.ToLower(b32Upper)

	good := []string{
		"magnet:?xt=urn:btih:" + wantHex,
		"MAGNET:?dn=Test+File&xt=URN:BTIH:" + strings.ToUpper(wantHex) + "&tr=https://t.example/ann",
		"magnet:?xt=urn%3Abtih%3A" + wantHex,
		"magnet:?xt=urn:btih:" + b32Upper,
		"magnet:?xt=urn:btih:" + b32Lower + "&dn=base32",
		"magnet:?xt=urn:btmh:1220" + strings.Repeat("ab", 32) + "&xt=urn:btih:" + wantHex,
	}
	for _, u := range good {
		ih, ok := task.ParseMagnetInfoHash(u)
		if !ok || !ih.IsValid() || ih.String() != wantHex {
			t.Errorf("ParseMagnetInfoHash(%q) = (%q, %v), want (%q, true)", u, ih.String(), ok, wantHex)
		}
	}

	bad := []string{
		"",
		"https://example.com/file.torrent",
		"magnet:",
		"magnet:?",
		"magnet:?dn=NoHash",
		"magnet:?xt=urn:sha1:" + wantHex,
		"magnet:?xt=urn:btih:" + strings.Repeat("0", 40),
		"magnet:?xt=urn:btih:short",
		"magnet:?xt=urn:btih:" + strings.Repeat("ab", 32),
		"magnet:?xt=urn:btih:zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
		fmt.Sprintf("magnet:?xt=urn:btih:%s\r\nX-Inject: 1", wantHex),
	}
	for _, u := range bad {
		if ih, ok := task.ParseMagnetInfoHash(u); ok || ih.IsValid() {
			t.Errorf("ParseMagnetInfoHash(%q) = (%q, %v), want (invalid, false)", u, ih.String(), ok)
		}
	}
}

func TestParseTorrentMeta_ExtendedFieldsAndPadding(t *testing.T) {
	pieces := bytes.Repeat([]byte{0x22}, 20)
	rawInfo := bDict(
		bStr("files"), bList(
			bDict(
				bStr("attr"), bStr("x"),
				bStr("length"), bInt(100),
				bStr("path"), bList(bStr("bin"), bStr("run.sh")),
			),
			bDict(
				bStr("attr"), bStr("p"),
				bStr("length"), bInt(64),
				bStr("path"), bList(bStr(".pad"), bStr("64")),
			),
		),
		bStr("name"), bStr("pkg"),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(pieces),
	)
	blob := bDict(
		bStr("announce"), bStr("https://fallback.example/announce"),
		bStr("announce-list"), bList(
			bList(bStr("  "), bStr("https://t1.example/ann"), bStr("https://t2.example/ann")),
			bList(bStr("https://t2.example/ann")),
			bList(bStr("udp://t3.example:6969/ann")),
		),
		bStr("comment"), bStr("ascii-fallback"),
		bStr("comment.utf-8"), bStr("utf8-comment-你好"),
		bStr("creation date"), bInt(1700000000),
		bStr("info"), rawInfo,
	)

	meta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	if meta.Mode != "multi" || meta.CreationDate != 1700000000 || meta.Comment != "utf8-comment-你好" {
		t.Fatalf("unexpected extended meta: %+v", meta)
	}
	if len(meta.Files) != 2 || meta.Files[0].Padding || !meta.Files[1].Padding {
		t.Fatalf("padding flags mismatch: %+v", meta.Files)
	}
	if len(meta.AnnounceList) != 2 ||
		!slices.Equal(meta.AnnounceList[0], []string{"https://t1.example/ann", "https://t2.example/ann"}) ||
		!slices.Equal(meta.AnnounceList[1], []string{"udp://t3.example:6969/ann"}) {
		t.Fatalf("AnnounceList = %v", meta.AnnounceList)
	}

	singleInfo := bDict(
		bStr("length"), bInt(10),
		bStr("name"), bStr("a.bin"),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(pieces),
	)
	fallbackBlob := bDict(
		bStr("announce"), bStr("https://only.example/ann"),
		bStr("comment"), bStr("plain-comment"),
		bStr("creation date"), bInt(-5),
		bStr("info"), singleInfo,
	)
	fbMeta, err := task.ParseTorrentMeta(fallbackBlob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta(fallback): %v", err)
	}
	if fbMeta.Mode != "single" || fbMeta.CreationDate != 0 || fbMeta.Comment != "plain-comment" {
		t.Fatalf("fallback meta mismatch: %+v", fbMeta)
	}
	if len(fbMeta.AnnounceList) != 1 || !slices.Equal(fbMeta.AnnounceList[0], []string{"https://only.example/ann"}) {
		t.Fatalf("fallback AnnounceList = %v", fbMeta.AnnounceList)
	}
}

func TestTorrentMeta_PiecesAndPieceHash(t *testing.T) {
	p0 := bytes.Repeat([]byte{0xaa}, 20)
	p1 := bytes.Repeat([]byte{0xbb}, 20)
	pieces := append(slices.Clone(p0), p1...)
	multiInfo := bDict(
		bStr("files"), bList(
			bDict(bStr("length"), bInt(16), bStr("path"), bList(bStr("a.bin"))),
			bDict(bStr("length"), bInt(10), bStr("path"), bList(bStr("b.bin"))),
		),
		bStr("name"), bStr("album"),
		bStr("piece length"), bInt(16),
		bStr("pieces"), bBytes(pieces),
	)
	blob := bDict(bStr("info"), multiInfo)
	meta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	copy(blob[bytes.Index(blob, p0):], bytes.Repeat([]byte{0xff}, 20))
	h0, ok := meta.PieceHash(0)
	if !ok || !bytes.Equal(h0[:], p0) {
		t.Fatalf("PieceHash(0) = (%x, %v), want %x", h0, ok, p0)
	}
	h1, ok := meta.PieceHash(1)
	if !ok || !bytes.Equal(h1[:], p1) {
		t.Fatalf("PieceHash(1) = (%x, %v), want %x", h1, ok, p1)
	}
	if _, ok := meta.PieceHash(-1); ok {
		t.Fatal("PieceHash(-1) unexpectedly ok")
	}
	if _, ok := meta.PieceHash(2); ok {
		t.Fatal("PieceHash(2) unexpectedly ok")
	}
	singleInfo := bDict(
		bStr("length"), bInt(10),
		bStr("name"), bStr("s.bin"),
		bStr("piece length"), bInt(16),
		bStr("pieces"), bBytes(p0),
	)
	sm, err := task.ParseTorrentMeta(bDict(bStr("info"), singleInfo))
	if err != nil {
		t.Fatalf("ParseTorrentMeta(single): %v", err)
	}
	sh0, ok := sm.PieceHash(0)
	if !ok || !bytes.Equal(sh0[:], p0) {
		t.Fatalf("single PieceHash(0) = (%x, %v), want %x", sh0, ok, p0)
	}
	if _, ok := sm.PieceHash(1); ok {
		t.Fatal("single PieceHash(1) unexpectedly ok")
	}
}

func TestParseMagnetTrackers(t *testing.T) {
	uri := "MAGNET:?xt=urn:btih:" + strings.Repeat("ab", 20) +
		"&tr=https%3A%2F%2Ft1.example%2Fannounce" +
		"&TR=udp%3A%2F%2Ft2.example%3A6969%2Fannounce" +
		"&tr=https%3A%2F%2Ft1.example%2Fannounce" +
		"&tr=%20%20&tr=bad%0d%0aheader#frag"
	tiers := task.ParseMagnetTrackers(uri)
	want := [][]string{
		{"https://t1.example/announce"},
		{"udp://t2.example:6969/announce"},
	}
	if len(tiers) != len(want) || !slices.Equal(tiers[0], want[0]) || !slices.Equal(tiers[1], want[1]) {
		t.Fatalf("ParseMagnetTrackers = %v, want %v", tiers, want)
	}
	for _, empty := range []string{
		"",
		"https://example.com/file.torrent",
		"magnet:",
		"magnet:?xt=urn:btih:" + strings.Repeat("ab", 20),
		"magnet:?tr=https://t.example/ann\r\n",
	} {
		if got := task.ParseMagnetTrackers(empty); len(got) != 0 {
			t.Fatalf("ParseMagnetTrackers(%q) = %v, want empty", empty, got)
		}
	}
}

func FuzzParseTorrentMeta(f *testing.F) {
	validInfo := bDict(
		bStr("length"), bInt(10),
		bStr("name"), bStr("ok.bin"),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(bytes.Repeat([]byte{0x01}, 20)),
	)
	f.Add(bDict(bStr("info"), validInfo))
	f.Add([]byte("d4:infod6:lengthi0e4:name1:a12:piece lengthi16e6:pieces0:ee"))
	f.Add([]byte("d1:ai-0ee"))
	f.Add([]byte(strings.Repeat("l", 100)))

	f.Fuzz(func(t *testing.T, data []byte) {
		meta, err := task.ParseTorrentMeta(data)
		if err != nil {
			if !errors.Is(err, task.ErrInvalidTorrent) {
				t.Fatalf("non-ErrInvalidTorrent error: %v", err)
			}
			return
		}
		if !meta.InfoHash.IsValid() || meta.Name == "" || meta.PieceLength <= 0 || meta.TotalLength < 0 || len(meta.Files) == 0 {
			t.Fatalf("parsed invalid TorrentMeta without error: %+v", meta)
		}
	})
}

func FuzzParseMagnetInfoHash(f *testing.F) {
	f.Add("magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567")
	f.Add("magnet:?xt=urn:btih:AEBAGBAFAYDQQCIKBMGA2DQPCAIREEYU")
	f.Add("http://example.com")
	f.Add("magnet:?xt=urn:btih:%ZZ")

	f.Fuzz(func(t *testing.T, raw string) {
		ih, ok := task.ParseMagnetInfoHash(raw)
		if ok && (!ih.IsValid() || ih.Version() != 1) {
			t.Fatalf("ParseMagnetInfoHash(%q) returned invalid or non-v1 hash %q", raw, ih.String())
		}
		if !ok && ih.IsValid() {
			t.Fatalf("ParseMagnetInfoHash(%q) returned valid hash with ok=false", raw)
		}
	})
}

func TestParseTorrentMeta_UTF8AndControlCharSanitization(t *testing.T) {
	pieces := bytes.Repeat([]byte{0x33}, 20)
	latin1Name := []byte{'c', 'a', 'f', 0xe9, '.', 'i', 's', 'o'}
	invalidUTF8Comment := []byte{0xff, 0xfe, 'b', 'a', 'd'}
	latin1Comment := []byte{'r', 'e', 'l', 'e', 'a', 's', 'e', ' ', 0xe9}
	rawInfo := bDict(
		bStr("length"), bInt(100),
		bStr("name"), bBytes(latin1Name),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(pieces),
	)
	blob := bDict(
		bStr("announce"), bBytes([]byte{'h', 't', 't', 'p', ':', '/', '/', 't', '.', 'e', 'x', '/', 0xff}),
		bStr("announce-list"), bList(
			bList(
				bBytes([]byte("https://bad-ctrl.example/ann\x07")),
				bBytes([]byte("https://bad-del.example/ann\x7f")),
				bBytes([]byte("https://bad-tab.example/ann\t")),
				bBytes([]byte{'h', 't', 't', 'p', 's', ':', '/', '/', 'b', 'a', 'd', '.', 'e', 'x', '/', 0xff}),
				bStr("https://good1.example/announce"),
			),
			bList(bBytes([]byte("https://bad-crlf.example/ann\r\n"))),
			bList(bStr("udp://good2.example:6969/announce")),
		),
		bStr("comment"), bBytes(latin1Comment),
		bStr("comment.utf-8"), bBytes(invalidUTF8Comment),
		bStr("info"), rawInfo,
		bStr("url-list"), bList(
			bBytes([]byte{'h', 't', 't', 'p', 's', ':', '/', '/', 'w', 's', '.', 'e', 'x', '/', 0xff}),
			bBytes([]byte("https://ws-ctrl.example/file\x1b")),
			bStr("https://ws-good.example/file.iso"),
		),
	)

	meta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta(legacy invalid UTF-8): %v", err)
	}
	if meta.Name != "caf\uFFFD.iso" {
		t.Fatalf("meta.Name = %q, want %q", meta.Name, "caf\uFFFD.iso")
	}
	if meta.Comment != "release \uFFFD" {
		t.Fatalf("meta.Comment = %q, want %q", meta.Comment, "release \uFFFD")
	}
	if !slices.Equal(meta.Trackers, []string{"https://good1.example/announce", "udp://good2.example:6969/announce"}) {
		t.Fatalf("meta.Trackers = %v", meta.Trackers)
	}
	if len(meta.AnnounceList) != 2 ||
		!slices.Equal(meta.AnnounceList[0], []string{"https://good1.example/announce"}) ||
		!slices.Equal(meta.AnnounceList[1], []string{"udp://good2.example:6969/announce"}) {
		t.Fatalf("meta.AnnounceList = %v", meta.AnnounceList)
	}
	if !slices.Equal(meta.WebSeeds, []string{"https://ws-good.example/file.iso"}) {
		t.Fatalf("meta.WebSeeds = %v", meta.WebSeeds)
	}
	if _, err := jsonv2.Marshal(meta); err != nil {
		t.Fatalf("jsonv2.Marshal(TorrentMeta) failed: %v", err)
	}

	blobOnlyBadUTF8Comment := bDict(
		bStr("comment.utf-8"), bBytes(invalidUTF8Comment),
		bStr("info"), rawInfo,
	)
	meta2, err := task.ParseTorrentMeta(blobOnlyBadUTF8Comment)
	if err != nil {
		t.Fatalf("ParseTorrentMeta(only invalid comment.utf-8): %v", err)
	}
	if !utf8.ValidString(meta2.Comment) || meta2.Comment != "\uFFFDbad" {
		t.Fatalf("meta2.Comment = %q, want %q", meta2.Comment, "\uFFFDbad")
	}
	if _, err := jsonv2.Marshal(meta2); err != nil {
		t.Fatalf("jsonv2.Marshal(meta2) failed: %v", err)
	}
}

func TestParseMagnetTrackers_RejectsInvalidUTF8AndControlChars(t *testing.T) {
	uri := "magnet:?xt=urn:btih:" + strings.Repeat("ab", 20) +
		"&tr=http%3A%2F%2Ft.example%2F%FF" +
		"&tr=http%3A%2F%2Ft.example%2Fann%00" +
		"&tr=http%3A%2F%2Ft.example%2Fann%09" +
		"&tr=http%3A%2F%2Ft.example%2Fann%1b" +
		"&tr=http%3A%2F%2Ft.example%2Fann%7f" +
		"&tr=http%3A%2F%2Ft.example%2Fann%0d%0a" +
		"&tr=https%3A%2F%2Fvalid.example%2Fannounce"
	got := task.ParseMagnetTrackers(uri)
	if len(got) != 1 || !slices.Equal(got[0], []string{"https://valid.example/announce"}) {
		t.Fatalf("ParseMagnetTrackers = %v, want [[https://valid.example/announce]]", got)
	}
	if _, err := jsonv2.Marshal(got); err != nil {
		t.Fatalf("jsonv2.Marshal(tiers): %v", err)
	}
}

func TestParseTorrentMeta_NoNameMultiAndSingleFile(t *testing.T) {
	pieces := bytes.Repeat([]byte{0x44}, 20)
	multiInfo := bDict(
		bStr("files"), bList(
			bDict(bStr("length"), bInt(50), bStr("path"), bList(bStr("dir"), bStr("a.bin"))),
			bDict(bStr("length"), bInt(60), bStr("path"), bList(bStr("b.bin"))),
		),
		bStr("name"), bStr("-"),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(pieces),
	)
	multiMeta, err := task.ParseTorrentMeta(bDict(bStr("info"), multiInfo))
	if err != nil {
		t.Fatalf("ParseTorrentMeta(NoName multi): %v", err)
	}
	if multiMeta.Name != "-" || multiMeta.Mode != "multi" {
		t.Fatalf("unexpected header: %+v", multiMeta)
	}
	if !slices.Equal(multiMeta.Files[0].Path, []string{"dir", "a.bin"}) ||
		!slices.Equal(multiMeta.Files[1].Path, []string{"b.bin"}) {
		t.Fatalf("NoName multi file paths = %+v, want [dir a.bin] and [b.bin]", multiMeta.Files)
	}

	singleInfo := bDict(
		bStr("length"), bInt(50),
		bStr("name"), bStr("-"),
		bStr("piece length"), bInt(16384),
		bStr("pieces"), bBytes(pieces),
	)
	singleMeta, err := task.ParseTorrentMeta(bDict(bStr("info"), singleInfo))
	if err != nil {
		t.Fatalf("ParseTorrentMeta(NoName single): %v", err)
	}
	if !slices.Equal(singleMeta.Files[0].Path, []string{"-"}) {
		t.Fatalf("NoName single path = %v, want [-]", singleMeta.Files[0].Path)
	}
}

func TestParseTorrentDisplayMeta_ParityWithFullParser(t *testing.T) {
	const pieceLen = 16384
	const numPieces = 100_000
	largePieces := bytes.Repeat([]byte{0x5a}, numPieces*20)
	largeSingleBlob := bDict(
		bStr("announce"), bStr("https://fallback.example/announce"),
		bStr("comment"), bStr("plain-comment"),
		bStr("creation date"), bInt(1735689600),
		bStr("info"), bDict(
			bStr("length"), bInt(numPieces*pieceLen),
			bStr("name"), bStr("huge-release.iso"),
			bStr("piece length"), bInt(pieceLen),
			bStr("pieces"), bBytes(largePieces),
		),
	)

	multiPieces := bytes.Repeat([]byte{0x77}, 20)
	multiBlob := bDict(
		bStr("announce"), bStr("https://root.example/ann"),
		bStr("announce-list"), bList(
			bList(bStr("https://t1.example/ann"), bBytes([]byte("https://bad.example/\xff")), bStr("https://t2.example/ann")),
			bList(bStr("https://t1.example/ann")),
			bList(bBytes([]byte("https://ctrl.example/\x07"))),
			bList(bStr("udp://t3.example:6969/ann")),
		),
		bStr("comment"), bBytes([]byte{'f', 'a', 'l', 'l', 0xe9}),
		bStr("comment.utf-8"), bStr("utf8-你好"),
		bStr("created by"), bStr("Kakera-test"),
		bStr("creation date"), bInt(-10),
		bStr("info"), bDict(
			bStr("files"), bList(
				bDict(bStr("length"), bInt(100), bStr("path"), bList(bStr("sub"), bStr("a.bin"))),
				bDict(bStr("length"), bInt(200), bStr("path"), bList(bStr("sub"), bStr("b.bin"))),
			),
			bStr("name"), bBytes([]byte{'n', 'a', 'm', 0xe9}),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(multiPieces),
			bStr("private"), bInt(1),
		),
		bStr("url-list"), bList(bStr("https://ws.example/")),
	)

	invalidUTF8Blob := bDict(
		bStr("announce"), bStr("https://only.example/announce"),
		bStr("comment"), bBytes([]byte{'o', 'k', ' ', 0xe9}),
		bStr("comment.utf-8"), bBytes([]byte{0xff, 0xfe}),
		bStr("info"), bDict(
			bStr("length"), bInt(10),
			bStr("name"), bBytes([]byte{'f', 0xff, '.', 'b', 'i', 'n'}),
			bStr("piece length"), bInt(16384),
			bStr("pieces"), bBytes(multiPieces),
		),
	)

	for name, blob := range map[string][]byte{
		"large-single": largeSingleBlob,
		"multi-utf8":   multiBlob,
		"invalid-utf8": invalidUTF8Blob,
	} {
		t.Run(name, func(t *testing.T) {
			assertDisplayMetaMatchesFull(t, blob)
		})
	}

	assertDisplayMetaRejectsBadInputs(t, invalidUTF8Blob)
}

func assertDisplayMetaMatchesFull(t *testing.T, blob []byte) {
	t.Helper()
	full, err := task.ParseTorrentMeta(blob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	disp, err := task.ParseTorrentDisplayMeta(blob)
	if err != nil {
		t.Fatalf("ParseTorrentDisplayMeta: %v", err)
	}
	if disp.Name != full.Name || disp.Mode != full.Mode ||
		disp.CreationDate != full.CreationDate || disp.Comment != full.Comment {
		t.Fatalf("display mismatch: got=%+v want=(name=%q mode=%q date=%d comment=%q)",
			disp, full.Name, full.Mode, full.CreationDate, full.Comment)
	}
	if len(disp.AnnounceList) != len(full.AnnounceList) {
		t.Fatalf("AnnounceList len = %d (%v), want %d (%v)", len(disp.AnnounceList), disp.AnnounceList, len(full.AnnounceList), full.AnnounceList)
	}
	for i := range disp.AnnounceList {
		if !slices.Equal(disp.AnnounceList[i], full.AnnounceList[i]) {
			t.Fatalf("AnnounceList[%d] = %v, want %v", i, disp.AnnounceList[i], full.AnnounceList[i])
		}
	}
	if _, err := jsonv2.Marshal(disp); err != nil {
		t.Fatalf("jsonv2.Marshal(disp): %v", err)
	}
}

func assertDisplayMetaRejectsBadInputs(t *testing.T, validBlob []byte) {
	t.Helper()
	for name, bad := range map[string][]byte{
		"empty":        nil,
		"non-dict":     []byte("le"),
		"missing info": bDict(bStr("announce"), bStr("https://t.example/ann")),
		"trailing":     append(bytes.Clone(validBlob), 'x'),
		"empty files": bDict(bStr("info"), bDict(
			bStr("files"), bList(),
			bStr("name"), bStr("x"),
		)),
		"both len and files": bDict(bStr("info"), bDict(
			bStr("files"), bList(bDict(bStr("length"), bInt(1), bStr("path"), bList(bStr("a")))),
			bStr("length"), bInt(1),
			bStr("name"), bStr("x"),
		)),
		"deeply nested": []byte(strings.Repeat("d1:a", 70) + "i1e" + strings.Repeat("e", 70)),
	} {
		t.Run("bad/"+name, func(t *testing.T) {
			if _, err := task.ParseTorrentDisplayMeta(bad); !errors.Is(err, task.ErrInvalidTorrent) {
				t.Fatalf("ParseTorrentDisplayMeta(%s) err = %v, want ErrInvalidTorrent", name, err)
			}
		})
	}
}
