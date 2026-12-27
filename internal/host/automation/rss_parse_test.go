package automation_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/internal/host/automation"
)

const (
	testHashHexA = "0123456789abcdef0123456789abcdef01234567"
	testHashHexB = "fedcba9876543210fedcba9876543210fedcba98"
)

func TestParseRSSFeed_RSS2TorznabAndTorrentExtensions(t *testing.T) {
	t.Parallel()
	const doc = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"
     xmlns:torznab="http://torznab.com/schemas/2015/feed"
     xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"
     xmlns:content="http://purl.org/rss/1.0/modules/content/">
  <channel>
    <title>PT &amp; Anime Feed &mdash; HD</title>
    <item>
      <title>[SubsPlease] Frieren - 05 (1080p) &amp; Special</title>
      <guid>https://pt.example/details.php?id=101&amp;passkey=SECRET_KEY_123</guid>
      <link>https://pt.example/details.php?id=101</link>
      <content:encoded>Encoded &nbsp; summary</content:encoded>
      <pubDate>Fri, 25 Dec 2026 10:00:00 +0000</pubDate>
      <category>Anime</category>
      <category>Anime</category>
      <enclosure url="https://pt.example/download.php?id=101&amp;passkey=SECRET_KEY_123" length="1073741824" type="application/x-bittorrent" />
      <torznab:attr name="infohash" value="` + testHashHexA + `" />
      <torznab:attr name="size" value="2147483648" />
      <torznab:attr name="category" value="5070" />
    </item>
    <item>
      <title>Show.S01E02.1080p</title>
      <link>https://indexer.example/item/2</link>
      <description>Torznab magnet item</description>
      <torznab:attr name="magneturl" value="magnet:?xt=urn:btih:` + testHashHexB + `&amp;dn=Show" />
      <newznab:attr name="size" value="536870912" />
    </item>
    <item>
      <title>EZRSS.S02E03.720p</title>
      <link>https://ezrss.example/3</link>
      <torrent>
        <magnetURI>magnet:?xt=urn:btih:` + testHashHexA + `&amp;dn=EZ</magnetURI>
        <infoHash>` + testHashHexA + `</infoHash>
        <contentLength>700000000</contentLength>
      </torrent>
    </item>
  </channel>
</rss>`

	items, err := automation.ParseRSSFeed(strings.NewReader(doc), 1<<20, 200)
	if err != nil {
		t.Fatalf("ParseRSSFeed: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("len(items) = %d, want 3", len(items))
	}

	first := items[0]
	if first.Title != "[SubsPlease] Frieren - 05 (1080p) & Special" {
		t.Fatalf("item[0].Title = %q", first.Title)
	}
	if !strings.Contains(first.Description, "Encoded") {
		t.Fatalf("expected content:encoded fallback, got %q", first.Description)
	}
	if !first.IsTorrentHint || first.DownloadMIME != "application/x-bittorrent" {
		t.Fatalf("expected torrent hint, got isTorrent=%v mime=%q", first.IsTorrentHint, first.DownloadMIME)
	}
	if first.InfoHash.String() != testHashHexA {
		t.Fatalf("item[0].InfoHash = %q, want %q", first.InfoHash.String(), testHashHexA)
	}
	if first.SizeBytes != 2147483648 {
		t.Fatalf("item[0].SizeBytes = %d, want 2147483648", first.SizeBytes)
	}
	if !slices.Equal(first.Categories, []string{"Anime", "5070"}) {
		t.Fatalf("item[0].Categories = %v", first.Categories)
	}
	if strings.Contains(first.ItemKey, "SECRET_KEY_123") {
		t.Fatalf("item_key leaked passkey: %q", first.ItemKey)
	}
	if first.PublishedAt.UTC() != time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC) {
		t.Fatalf("item[0].PublishedAt = %v", first.PublishedAt)
	}

	second := items[1]
	if !strings.HasPrefix(second.DownloadURL, "magnet:?xt=urn:btih:") || second.IsTorrentHint {
		t.Fatalf("item[1] expected magnet download target, got url=%q isTorrent=%v", second.DownloadURL, second.IsTorrentHint)
	}
	if second.InfoHash.String() != testHashHexB {
		t.Fatalf("item[1].InfoHash = %q, want %q", second.InfoHash.String(), testHashHexB)
	}
	if second.SizeBytes != 536870912 {
		t.Fatalf("item[1].SizeBytes = %d, want 536870912", second.SizeBytes)
	}
	if second.ItemKey != "btih:"+testHashHexB {
		t.Fatalf("item[1].ItemKey = %q, want btih fallback", second.ItemKey)
	}

	third := items[2]
	if !strings.HasPrefix(third.DownloadURL, "magnet:?xt=urn:btih:"+testHashHexA) || third.SizeBytes != 700000000 {
		t.Fatalf("item[2] torrent extension mismatch: %+v", third)
	}
}

func TestParseRSSFeed_AtomAndRDF(t *testing.T) {
	t.Parallel()
	const atomDoc = `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Atom Feed</title>
  <entry>
    <id>urn:uuid:atom-1</id>
    <title>Linux ISO 2026.12.25</title>
    <summary>Direct HTTP release</summary>
    <published>2026-12-25T08:30:00Z</published>
    <category term="linux" label="Linux" />
    <link rel="alternate" href="https://mirror.example/releases/1" />
    <link rel="enclosure" href="https://mirror.example/files/distro.iso" type="application/octet-stream" length="123456" />
  </entry>
  <entry>
    <id>urn:uuid:atom-2</id>
    <title>Torrent Entry</title>
    <content>Body content</content>
    <updated>2026-12-25T09:00:00Z</updated>
    <link href="https://mirror.example/files/distro.torrent" />
  </entry>
</feed>`

	atomItems, err := automation.ParseRSSFeed(strings.NewReader(atomDoc), 1<<20, 50)
	if err != nil {
		t.Fatalf("ParseRSSFeed(Atom): %v", err)
	}
	if len(atomItems) != 2 {
		t.Fatalf("len(atomItems) = %d, want 2", len(atomItems))
	}
	if atomItems[0].DownloadURL != "https://mirror.example/files/distro.iso" || atomItems[0].IsTorrentHint || atomItems[0].SizeBytes != 123456 {
		t.Fatalf("atom[0] mismatch: %+v", atomItems[0])
	}
	if !slices.Equal(atomItems[0].Categories, []string{"Linux"}) || atomItems[0].ItemKey != "urn:uuid:atom-1" {
		t.Fatalf("atom[0] metadata mismatch: %+v", atomItems[0])
	}
	if atomItems[1].DownloadURL != "https://mirror.example/files/distro.torrent" || !atomItems[1].IsTorrentHint || atomItems[1].Description != "Body content" {
		t.Fatalf("atom[1] mismatch: %+v", atomItems[1])
	}

	const rdfDoc = `<?xml version="1.0" encoding="ISO-8859-1"?>
<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"
         xmlns="http://purl.org/rss/1.0/"
         xmlns:dc="http://purl.org/dc/elements/1.1/">
  <item rdf:about="https://rdf.example/items/1">
    <title>RDF Release S01E01</title>
    <link>https://rdf.example/files/ep1.torrent</link>
    <description>RDF desc</description>
    <dc:date>2026-12-25T01:02:03Z</dc:date>
    <dc:subject>Drama</dc:subject>
  </item>
</rdf:RDF>`

	rdfItems, err := automation.ParseRSSFeed(strings.NewReader(rdfDoc), 1<<20, 50)
	if err != nil {
		t.Fatalf("ParseRSSFeed(RDF): %v", err)
	}
	if len(rdfItems) != 1 || rdfItems[0].GUID != "https://rdf.example/items/1" || !rdfItems[0].IsTorrentHint || !slices.Equal(rdfItems[0].Categories, []string{"Drama"}) {
		t.Fatalf("rdf[0] mismatch: %+v", rdfItems)
	}
}

func TestParseRSSFeed_LinkHashCanonicalizationAndLimits(t *testing.T) {
	t.Parallel()
	const doc = "\xEF\xBB\xBF" + `<rss version="2.0"><channel>
  <item><title>A</title><link>HTTPS://EXAMPLE.COM:443/dl/file.iso?b=2&amp;a=1#frag1</link></item>
  <item><title>B</title><link>https://example.com/dl/file.iso?a=1&amp;b=2#frag2</link></item>
  <item><title>C</title><link>javascript:alert(1)</link></item>
  <item><title>D</title><link>https://example.com/dl/4.iso</link></item>
</channel></rss>`

	items, err := automation.ParseRSSFeed(strings.NewReader(doc), 1<<20, 3)
	if err != nil {
		t.Fatalf("ParseRSSFeed: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("maxItems cap failed: got %d, want 3", len(items))
	}
	if items[0].LinkHash == "" || items[0].LinkHash != items[1].LinkHash {
		t.Fatalf("canonical link_hash mismatch: %q vs %q", items[0].LinkHash, items[1].LinkHash)
	}
	if items[2].DownloadURL != "" {
		t.Fatalf("unsafe scheme must not be selected as download URL, got %q", items[2].DownloadURL)
	}

	// Byte limit boundary check: exact size succeeds, +1 fails with ErrFileTooLarge.
	smallDoc := `<rss version="2.0"><channel><item><title>X</title></item></channel></rss>`
	if _, err := automation.ParseRSSFeed(strings.NewReader(smallDoc), int64(len(smallDoc)), 10); err != nil {
		t.Fatalf("exact maxFeedBytes should pass: %v", err)
	}
	if _, err := automation.ParseRSSFeed(strings.NewReader(smallDoc), int64(len(smallDoc)-1), 10); !errors.Is(err, automation.ErrFileTooLarge) {
		t.Fatalf("exceeded maxFeedBytes err = %v, want ErrFileTooLarge", err)
	}

	for _, bad := range []string{
		"",
		"<html><body>not a feed</body></html>",
		"<rss><channel><item><title>unclosed",
	} {
		if _, err := automation.ParseRSSFeed(bytes.NewBufferString(bad), 1<<20, 10); !errors.Is(err, automation.ErrInvalidArgument) {
			t.Fatalf("ParseRSSFeed(%q) err = %v, want ErrInvalidArgument", bad, err)
		}
	}
}

func TestParseRSSFeed_ISO88591NonASCIIBytes(t *testing.T) {
	t.Parallel()
	// ISO-8859-1 bytes: 0xE9='é', 0xFC='ü', 0xF1='ñ'
	raw := append([]byte(`<?xml version="1.0" encoding="ISO-8859-1"?><rss version="2.0"><channel><item><title>Caf`), 0xE9, ' ', 0xFC, 'b', 'e', 'r', ' ', 'a', 0xF1, 'o')
	raw = append(raw, []byte(`</title><link>https://example.com/a.torrent</link></item></channel></rss>`)...)
	items, err := automation.ParseRSSFeed(bytes.NewReader(raw), 1<<20, 10)
	if err != nil {
		t.Fatalf("ParseRSSFeed(ISO-8859-1): %v", err)
	}
	if len(items) != 1 || items[0].Title != "Café über año" {
		t.Fatalf("ISO-8859-1 decode mismatch: %+v", items)
	}
}
