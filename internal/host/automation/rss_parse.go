package automation

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

const (
	maxRSSItemKeyBytes = 256
	torrentMIMEToken   = "bittorrent"
)

type rawFeedItem struct {
	guid            string
	about           string
	title           string
	description     string
	contentEncoded  string
	link            string
	categories      []string
	pubDate         string
	dcDate          string
	sizeBytes       int64
	enclosures      []rawEnclosure
	magnetCandidate string
	infoHashRaw     string
}

type rawEnclosure struct {
	url    string
	mime   string
	length int64
}

type xmlRSSItem struct {
	Title       string            `xml:"title"`
	Description string            `xml:"description"`
	GUID        string            `xml:"guid"`
	Link        string            `xml:"link"`
	PubDate     string            `xml:"pubDate"`
	Categories  []string          `xml:"category"`
	Enclosures  []xmlRSSEnclosure `xml:"enclosure"`
	Size        string            `xml:"size"`
	ContentLen  string            `xml:"contentLength"`
	Attrs       []xmlNameValAttr  `xml:"attr"`
	Torrents    []xmlTorrentExt   `xml:"torrent"`
	Extra       []xmlGenericNode  `xml:",any"`
}

type xmlRSSEnclosure struct {
	URL    string `xml:"url,attr"`
	Length string `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

type xmlNameValAttr struct {
	XMLName xml.Name
	Name    string `xml:"name,attr"`
	Value   string `xml:"value,attr"`
}

type xmlTorrentExt struct {
	MagnetURI     string `xml:"magnetURI"`
	InfoHash      string `xml:"infoHash"`
	ContentLength string `xml:"contentLength"`
}

type xmlGenericNode struct {
	XMLName xml.Name
	Attrs   []xml.Attr `xml:",any,attr"`
	Body    string     `xml:",chardata"`
}

type xmlAtomEntry struct {
	ID         string            `xml:"id"`
	Title      string            `xml:"title"`
	Summary    string            `xml:"summary"`
	Content    string            `xml:"content"`
	Published  string            `xml:"published"`
	Updated    string            `xml:"updated"`
	Links      []xmlAtomLink     `xml:"link"`
	Categories []xmlAtomCategory `xml:"category"`
	Attrs      []xmlNameValAttr  `xml:"attr"`
	Torrents   []xmlTorrentExt   `xml:"torrent"`
}

type xmlAtomLink struct {
	Href   string `xml:"href,attr"`
	Rel    string `xml:"rel,attr"`
	Type   string `xml:"type,attr"`
	Length string `xml:"length,attr"`
}

type xmlAtomCategory struct {
	Term  string `xml:"term,attr"`
	Label string `xml:"label,attr"`
}

type xmlRDFItem struct {
	About       string            `xml:"about,attr"`
	Title       string            `xml:"title"`
	Description string            `xml:"description"`
	Link        string            `xml:"link"`
	Enclosures  []xmlRSSEnclosure `xml:"enclosure"`
	Attrs       []xmlNameValAttr  `xml:"attr"`
	Torrents    []xmlTorrentExt   `xml:"torrent"`
	Extra       []xmlGenericNode  `xml:",any"`
}

// ParseRSSFeed reads and parses an RSS 2.0, Atom 1.0, RSS 1.0/RDF, or Torznab/Newznab feed
// from r with strict byte-size and item-count caps.
func ParseRSSFeed(r io.Reader, maxFeedBytes int64, maxItems int) ([]RSSFeedItem, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil feed reader", ErrInvalidArgument)
	}
	if maxFeedBytes <= 0 {
		return nil, fmt.Errorf("%w: maxFeedBytes must be positive", ErrInvalidArgument)
	}
	if maxItems <= 0 {
		return nil, fmt.Errorf("%w: maxItems must be positive", ErrInvalidArgument)
	}
	data, err := io.ReadAll(io.LimitReader(r, maxFeedBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read feed body: %w", err)
	}
	if int64(len(data)) > maxFeedBytes {
		return nil, fmt.Errorf("%w: feed body exceeds %d-byte limit", ErrFileTooLarge, maxFeedBytes)
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("%w: empty feed document", ErrInvalidArgument)
	}

	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	dec.Entity = xml.HTMLEntity
	dec.CharsetReader = rssCharsetReader

	root, err := readXMLRootStart(dec)
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(root.Name.Local) {
	case "rss":
		return parseXMLFeedItems(dec, "item", "RSS", maxItems, convertRSS2Item)
	case "feed":
		return parseXMLFeedItems(dec, "entry", "Atom", maxItems, convertAtomEntry)
	case "rdf":
		return parseXMLFeedItems(dec, "item", "RDF", maxItems, convertRDFItem)
	default:
		return nil, fmt.Errorf("%w: unsupported feed root element <%s>", ErrInvalidArgument, redact.Text(root.Name.Local))
	}
}

func readXMLRootStart(dec *xml.Decoder) (xml.StartElement, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return xml.StartElement{}, fmt.Errorf("%w: feed contains no XML root element", ErrInvalidArgument)
			}
			return xml.StartElement{}, fmt.Errorf("%w: malformed feed XML: %s", ErrInvalidArgument, redact.Error(err))
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se, nil
		}
	}
}

func parseXMLFeedItems[T any](
	dec *xml.Decoder,
	itemTag string,
	kind string,
	maxItems int,
	convert func(T) rawFeedItem,
) ([]RSSFeedItem, error) {
	items := make([]RSSFeedItem, 0)
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return items, nil
		}
		if err != nil {
			return nil, fmt.Errorf("%w: malformed %s XML: %s", ErrInvalidArgument, kind, redact.Error(err))
		}
		se, ok := tok.(xml.StartElement)
		if !ok || !strings.EqualFold(se.Name.Local, itemTag) {
			continue
		}
		if len(items) >= maxItems {
			if skipErr := dec.Skip(); skipErr != nil {
				return nil, fmt.Errorf("%w: malformed %s %s: %s", ErrInvalidArgument, kind, itemTag, redact.Error(skipErr))
			}
			continue
		}
		var raw T
		if decErr := dec.DecodeElement(&raw, &se); decErr != nil {
			return nil, fmt.Errorf("%w: decode %s %s: %s", ErrInvalidArgument, kind, itemTag, redact.Error(decErr))
		}
		items = append(items, normalizeRSSFeedItem(convert(raw)))
	}
}

func convertRSS2Item(raw xmlRSSItem) rawFeedItem {
	out := rawFeedItem{
		guid:        strings.TrimSpace(raw.GUID),
		title:       strings.TrimSpace(raw.Title),
		description: strings.TrimSpace(raw.Description),
		link:        strings.TrimSpace(raw.Link),
		pubDate:     strings.TrimSpace(raw.PubDate),
		categories:  appendCleanedStrings(nil, raw.Categories),
	}
	if sz := parsePositiveInt64(raw.Size); sz > 0 {
		out.sizeBytes = sz
	} else if sz := parsePositiveInt64(raw.ContentLen); sz > 0 {
		out.sizeBytes = sz
	}
	for _, enc := range raw.Enclosures {
		out.enclosures = append(out.enclosures, rawEnclosure{
			url:    strings.TrimSpace(enc.URL),
			mime:   strings.TrimSpace(enc.Type),
			length: parsePositiveInt64(enc.Length),
		})
	}
	applyGenericExtras(&out, raw.Extra)
	applyTorznabAttrs(&out, raw.Attrs)
	applyTorrentExts(&out, raw.Torrents)
	return out
}

func convertAtomEntry(raw xmlAtomEntry) rawFeedItem {
	out := rawFeedItem{
		guid:           strings.TrimSpace(raw.ID),
		title:          strings.TrimSpace(raw.Title),
		description:    strings.TrimSpace(raw.Summary),
		contentEncoded: strings.TrimSpace(raw.Content),
		pubDate:        strings.TrimSpace(raw.Published),
		dcDate:         strings.TrimSpace(raw.Updated),
	}
	for _, cat := range raw.Categories {
		val := strings.TrimSpace(cat.Label)
		if val == "" {
			val = strings.TrimSpace(cat.Term)
		}
		if val != "" {
			out.categories = append(out.categories, val)
		}
	}
	for _, ln := range raw.Links {
		href := strings.TrimSpace(ln.Href)
		if href == "" {
			continue
		}
		rel := strings.ToLower(strings.TrimSpace(ln.Rel))
		if rel == "enclosure" {
			out.enclosures = append(out.enclosures, rawEnclosure{
				url:    href,
				mime:   strings.TrimSpace(ln.Type),
				length: parsePositiveInt64(ln.Length),
			})
			continue
		}
		if out.link == "" && (rel == "" || rel == "alternate") {
			out.link = href
		}
	}
	applyTorznabAttrs(&out, raw.Attrs)
	applyTorrentExts(&out, raw.Torrents)
	return out
}

func convertRDFItem(raw xmlRDFItem) rawFeedItem {
	out := rawFeedItem{
		about:       strings.TrimSpace(raw.About),
		title:       strings.TrimSpace(raw.Title),
		description: strings.TrimSpace(raw.Description),
		link:        strings.TrimSpace(raw.Link),
	}
	if out.link == "" && out.about != "" {
		out.link = out.about
	}
	for _, enc := range raw.Enclosures {
		out.enclosures = append(out.enclosures, rawEnclosure{
			url:    strings.TrimSpace(enc.URL),
			mime:   strings.TrimSpace(enc.Type),
			length: parsePositiveInt64(enc.Length),
		})
	}
	applyGenericExtras(&out, raw.Extra)
	applyTorznabAttrs(&out, raw.Attrs)
	applyTorrentExts(&out, raw.Torrents)
	return out
}

func applyGenericExtras(dst *rawFeedItem, nodes []xmlGenericNode) {
	for _, node := range nodes {
		local := strings.ToLower(node.XMLName.Local)
		body := strings.TrimSpace(node.Body)
		switch local {
		case "encoded":
			if dst.contentEncoded == "" {
				dst.contentEncoded = body
			}
		case "date":
			if dst.dcDate == "" {
				dst.dcDate = body
			}
		case "subject":
			if body != "" {
				dst.categories = append(dst.categories, body)
			}
		case "magneturi":
			if dst.magnetCandidate == "" && body != "" {
				dst.magnetCandidate = body
			}
		case "infohash":
			if dst.infoHashRaw == "" && body != "" {
				dst.infoHashRaw = body
			}
		}
	}
}

func applyTorznabAttrs(dst *rawFeedItem, attrs []xmlNameValAttr) {
	for _, attr := range attrs {
		if !isTorznabOrNewznabAttr(attr.XMLName) {
			continue
		}
		val := strings.TrimSpace(attr.Value)
		if val == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(attr.Name)) {
		case "magneturl":
			if dst.magnetCandidate == "" {
				dst.magnetCandidate = val
			}
		case "infohash":
			if dst.infoHashRaw == "" {
				dst.infoHashRaw = val
			}
		case "size":
			if sz := parsePositiveInt64(val); sz > 0 && dst.sizeBytes == 0 {
				dst.sizeBytes = sz
			}
		case "category":
			dst.categories = append(dst.categories, val)
		}
	}
}

func isTorznabOrNewznabAttr(name xml.Name) bool {
	if !strings.EqualFold(name.Local, "attr") {
		return false
	}
	space := strings.ToLower(name.Space)
	return space == "" || strings.Contains(space, "torznab") || strings.Contains(space, "newznab")
}

func applyTorrentExts(dst *rawFeedItem, exts []xmlTorrentExt) {
	for _, ext := range exts {
		if dst.magnetCandidate == "" {
			if m := strings.TrimSpace(ext.MagnetURI); m != "" {
				dst.magnetCandidate = m
			}
		}
		if dst.infoHashRaw == "" {
			if ih := strings.TrimSpace(ext.InfoHash); ih != "" {
				dst.infoHashRaw = ih
			}
		}
		if dst.sizeBytes == 0 {
			if sz := parsePositiveInt64(ext.ContentLength); sz > 0 {
				dst.sizeBytes = sz
			}
		}
	}
}

type rssDownloadTarget struct {
	url       string
	mime      string
	isTorrent bool
	encLen    int64
}

func normalizeRSSFeedItem(raw rawFeedItem) RSSFeedItem {
	desc := raw.description
	if desc == "" {
		desc = raw.contentEncoded
	}
	guid := raw.guid
	if guid == "" {
		guid = raw.about
	}
	pubAt := parseRSSDate(raw.pubDate)
	if pubAt.IsZero() {
		pubAt = parseRSSDate(raw.dcDate)
	}
	target := selectRSSDownloadTarget(raw)
	sizeBytes := raw.sizeBytes
	if sizeBytes <= 0 && target.encLen > 0 {
		sizeBytes = target.encLen
	}
	ih := extractEarlyRSSInfoHash(raw, target.url)
	linkHash := computeRSSLinkHash(target.url, raw.link)
	itemKey := buildRSSItemKey(guid, ih, linkHash, raw.title, pubAt)
	return RSSFeedItem{
		GUID:          guid,
		ItemKey:       itemKey,
		Title:         raw.title,
		Description:   desc,
		Link:          raw.link,
		Categories:    dedupeStringsPreserveOrder(raw.categories),
		PublishedAt:   pubAt,
		SizeBytes:     sizeBytes,
		DownloadURL:   target.url,
		DownloadMIME:  target.mime,
		IsTorrentHint: target.isTorrent,
		InfoHash:      ih,
		LinkHash:      linkHash,
	}
}

func selectRSSDownloadTarget(raw rawFeedItem) rssDownloadTarget {
	if raw.magnetCandidate != "" && !hasASCIIControlChar(raw.magnetCandidate) {
		if _, ok := task.ParseMagnetInfoHash(raw.magnetCandidate); ok {
			return rssDownloadTarget{url: raw.magnetCandidate, encLen: firstEnclosureLen(raw.enclosures)}
		}
	}
	for _, enc := range raw.enclosures {
		parsed, err := parseAllowedRSSDownloadURL(enc.url)
		if err != nil {
			continue
		}
		if parsed == nil {
			return rssDownloadTarget{url: enc.url, mime: enc.mime, encLen: enc.length}
		}
		if isTorrentParsedURLOrMIME(parsed, enc.mime) {
			return rssDownloadTarget{url: enc.url, mime: enc.mime, isTorrent: true, encLen: enc.length}
		}
	}
	for _, enc := range raw.enclosures {
		if _, err := parseAllowedRSSDownloadURL(enc.url); err == nil {
			return rssDownloadTarget{url: enc.url, mime: enc.mime, encLen: enc.length}
		}
	}
	if parsed, err := parseAllowedRSSDownloadURL(raw.link); err == nil {
		if parsed == nil {
			return rssDownloadTarget{url: raw.link}
		}
		return rssDownloadTarget{url: raw.link, isTorrent: isTorrentParsedURLOrMIME(parsed, "")}
	}
	return rssDownloadTarget{}
}

func firstEnclosureLen(enclosures []rawEnclosure) int64 {
	for _, enc := range enclosures {
		if enc.length > 0 {
			return enc.length
		}
	}
	return 0
}

func extractEarlyRSSInfoHash(raw rawFeedItem, dlURL string) task.InfoHash {
	if raw.infoHashRaw != "" {
		if ih, err := task.ParseInfoHash(strings.TrimSpace(raw.infoHashRaw)); err == nil {
			return ih
		}
	}
	for _, cand := range []string{dlURL, raw.magnetCandidate, raw.link} {
		if cand == "" {
			continue
		}
		if ih, ok := task.ParseMagnetInfoHash(cand); ok {
			return ih
		}
	}
	var zeroHash task.InfoHash
	return zeroHash
}

func parseAllowedRSSDownloadURL(raw string) (*url.URL, error) {
	if raw == "" || hasASCIIControlChar(raw) {
		return nil, fmt.Errorf("%w: empty or invalid download URL", ErrInvalidArgument)
	}
	if isMagnetURI(raw) {
		if _, ok := task.ParseMagnetInfoHash(raw); !ok {
			return nil, fmt.Errorf("%w: invalid magnet URI", ErrInvalidArgument)
		}
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("%w: unsupported download URL scheme", ErrInvalidArgument)
	}
	return u, nil
}

func isMagnetURI(raw string) bool {
	const prefix = "magnet:"
	return len(raw) >= len(prefix) && strings.EqualFold(raw[:len(prefix)], prefix)
}

func isTorrentParsedURLOrMIME(u *url.URL, mime string) bool {
	if strings.Contains(strings.ToLower(mime), torrentMIMEToken) {
		return true
	}
	return u != nil && strings.EqualFold(path.Ext(u.Path), ".torrent")
}
