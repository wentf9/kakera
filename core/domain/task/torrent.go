package task

import (
	"bytes"
	"crypto/sha1"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	MaxTorrentMetaBytes = 32 << 20
	maxTorrentBlobBytes = MaxTorrentMetaBytes
	maxBencodeDepth     = 64
	maxBencodeItems     = 1_000_000
	torrentNoName       = "-"
)

var ErrInvalidTorrent = errors.New("task: invalid torrent metainfo")

type TorrentFileMeta struct {
	Path    []string
	Length  int64
	Padding bool
}

type TorrentMeta struct {
	InfoHash     InfoHash
	Name         string
	Mode         string
	Private      bool
	PieceLength  int64
	TotalLength  int64
	Pieces       []byte
	Files        []TorrentFileMeta
	Trackers     []string
	AnnounceList [][]string
	CreationDate int64
	Comment      string
	WebSeeds     []string
}

func (m TorrentMeta) PieceHash(index int) ([20]byte, bool) {
	if index < 0 || index >= len(m.Pieces)/infoHashV1Bytes {
		return [20]byte{}, false
	}
	var out [20]byte
	copy(out[:], m.Pieces[index*infoHashV1Bytes:(index+1)*infoHashV1Bytes])
	return out, true
}

func ParseTorrentMeta(blob []byte) (TorrentMeta, error) {
	if len(blob) == 0 {
		return TorrentMeta{}, fmt.Errorf("%w: empty metainfo", ErrInvalidTorrent)
	}
	if len(blob) > maxTorrentBlobBytes {
		return TorrentMeta{}, fmt.Errorf("%w: size %d exceeds maximum %d bytes", ErrInvalidTorrent, len(blob), maxTorrentBlobBytes)
	}
	if blob[0] != 'd' {
		return TorrentMeta{}, fmt.Errorf("%w: root must be a bencode dictionary", ErrInvalidTorrent)
	}

	p := &bencodeParser{data: blob}
	rootVal, err := p.parseValue(0)
	if err != nil {
		return TorrentMeta{}, err
	}
	if p.pos != len(blob) {
		return TorrentMeta{}, fmt.Errorf("%w: trailing garbage at byte offset %d", ErrInvalidTorrent, p.pos)
	}
	if rootVal.kind != bKindDict {
		return TorrentMeta{}, fmt.Errorf("%w: root must be a bencode dictionary", ErrInvalidTorrent)
	}

	return extractTorrentMeta(blob, rootVal.dictVal)
}

func hasASCIIControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func cleanTorrentURL(raw []byte) (string, bool) {
	if len(raw) == 0 || !utf8.Valid(raw) {
		return "", false
	}
	s := string(raw)
	if hasASCIIControlChar(s) {
		return "", false
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	return s, true
}

func resolveTorrentName(utf8Raw, plainRaw []byte) (string, error) {
	if len(utf8Raw) > 0 && utf8.Valid(utf8Raw) {
		return string(utf8Raw), nil
	}
	if len(plainRaw) > 0 {
		return strings.ToValidUTF8(string(plainRaw), "\uFFFD"), nil
	}
	if len(utf8Raw) > 0 {
		return strings.ToValidUTF8(string(utf8Raw), "\uFFFD"), nil
	}
	return "", fmt.Errorf("%w: missing or invalid info.name", ErrInvalidTorrent)
}

func resolveTorrentComment(utf8Raw, plainRaw []byte) string {
	if len(utf8Raw) > 0 && utf8.Valid(utf8Raw) {
		return string(utf8Raw)
	}
	if len(plainRaw) > 0 {
		return strings.ToValidUTF8(string(plainRaw), "\uFFFD")
	}
	if len(utf8Raw) > 0 {
		return strings.ToValidUTF8(string(utf8Raw), "\uFFFD")
	}
	return ""
}

func extractTorrentMeta(blob []byte, root map[string]bValue) (TorrentMeta, error) {
	infoVal, ok := root["info"]
	if !ok || infoVal.kind != bKindDict {
		return TorrentMeta{}, fmt.Errorf("%w: missing or non-dict info entry", ErrInvalidTorrent)
	}
	rawInfo := blob[infoVal.start:infoVal.end]
	digest := sha1.Sum(rawInfo)
	ih, err := InfoHashFromBytes(digest[:])
	if err != nil {
		return TorrentMeta{}, fmt.Errorf("%w: %w", ErrInvalidTorrent, err)
	}

	info := infoVal.dictVal
	name, err := extractInfoName(info)
	if err != nil {
		return TorrentMeta{}, err
	}
	pieceLen, err := extractPieceLength(info)
	if err != nil {
		return TorrentMeta{}, err
	}
	privateFlag, err := extractPrivateFlag(info)
	if err != nil {
		return TorrentMeta{}, err
	}
	mode, files, totalLen, err := extractInfoFiles(info, name)
	if err != nil {
		return TorrentMeta{}, err
	}
	pieces, err := validateInfoPieces(info, pieceLen, totalLen)
	if err != nil {
		return TorrentMeta{}, err
	}
	trackers, announceList, err := extractTrackers(root)
	if err != nil {
		return TorrentMeta{}, err
	}
	creationDate, err := extractCreationDate(root)
	if err != nil {
		return TorrentMeta{}, err
	}
	comment, err := extractComment(root)
	if err != nil {
		return TorrentMeta{}, err
	}
	webSeeds, err := extractWebSeeds(root)
	if err != nil {
		return TorrentMeta{}, err
	}

	return TorrentMeta{
		InfoHash:     ih,
		Name:         name,
		Mode:         mode,
		Private:      privateFlag,
		PieceLength:  pieceLen,
		TotalLength:  totalLen,
		Pieces:       pieces,
		Files:        files,
		Trackers:     trackers,
		AnnounceList: announceList,
		CreationDate: creationDate,
		Comment:      comment,
		WebSeeds:     webSeeds,
	}, nil
}

func extractInfoName(info map[string]bValue) (string, error) {
	var utf8Raw []byte
	if v, ok := info["name.utf-8"]; ok {
		if v.kind != bKindBytes {
			return "", fmt.Errorf("%w: info.name.utf-8 must be a byte string", ErrInvalidTorrent)
		}
		utf8Raw = v.bytesVal
	}
	var plainRaw []byte
	if v, ok := info["name"]; ok {
		if v.kind != bKindBytes {
			return "", fmt.Errorf("%w: missing or invalid info.name", ErrInvalidTorrent)
		}
		plainRaw = v.bytesVal
	}
	return resolveTorrentName(utf8Raw, plainRaw)
}

func extractPieceLength(info map[string]bValue) (int64, error) {
	v, ok := info["piece length"]
	if !ok || v.kind != bKindInt || v.intVal <= 0 {
		return 0, fmt.Errorf("%w: missing or non-positive info.piece length", ErrInvalidTorrent)
	}
	return v.intVal, nil
}

func extractPrivateFlag(info map[string]bValue) (bool, error) {
	v, ok := info["private"]
	if !ok {
		return false, nil
	}
	if v.kind != bKindInt {
		return false, fmt.Errorf("%w: info.private must be an integer", ErrInvalidTorrent)
	}
	switch v.intVal {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, fmt.Errorf("%w: info.private must be 0 or 1, got %d", ErrInvalidTorrent, v.intVal)
	}
}

func extractInfoFiles(info map[string]bValue, rootName string) (string, []TorrentFileMeta, int64, error) {
	lenVal, hasLen := info["length"]
	filesVal, hasFiles := info["files"]
	if hasLen == hasFiles {
		return "", nil, 0, fmt.Errorf("%w: info must specify exactly one of length or files", ErrInvalidTorrent)
	}
	if hasLen {
		if lenVal.kind != bKindInt || lenVal.intVal < 0 {
			return "", nil, 0, fmt.Errorf("%w: invalid single-file info.length", ErrInvalidTorrent)
		}
		return "single", []TorrentFileMeta{{Path: []string{rootName}, Length: lenVal.intVal}}, lenVal.intVal, nil
	}
	if filesVal.kind != bKindList || len(filesVal.listVal) == 0 {
		return "", nil, 0, fmt.Errorf("%w: info.files must be a non-empty list", ErrInvalidTorrent)
	}
	files, total, err := parseMultiFileEntries(filesVal.listVal, rootName)
	if err != nil {
		return "", nil, 0, err
	}
	return "multi", files, total, nil
}

func parseMultiFileEntries(entries []bValue, rootName string) ([]TorrentFileMeta, int64, error) {
	files := make([]TorrentFileMeta, 0, len(entries))
	var total int64
	for i, elem := range entries {
		if elem.kind != bKindDict {
			return nil, 0, fmt.Errorf("%w: info.files[%d] must be a dict", ErrInvalidTorrent, i)
		}
		fLenVal, ok := elem.dictVal["length"]
		if !ok || fLenVal.kind != bKindInt || fLenVal.intVal < 0 {
			return nil, 0, fmt.Errorf("%w: info.files[%d] invalid length", ErrInvalidTorrent, i)
		}
		if fLenVal.intVal > math.MaxInt64-total {
			return nil, 0, fmt.Errorf("%w: total length overflow", ErrInvalidTorrent)
		}
		total += fLenVal.intVal

		comps, err := extractFilePathComponents(elem.dictVal, rootName, i)
		if err != nil {
			return nil, 0, err
		}
		padding, err := extractFilePaddingFlag(elem.dictVal, i)
		if err != nil {
			return nil, 0, err
		}
		files = append(files, TorrentFileMeta{Path: comps, Length: fLenVal.intVal, Padding: padding})
	}
	return files, total, nil
}

func extractFilePaddingFlag(entry map[string]bValue, idx int) (bool, error) {
	attrVal, ok := entry["attr"]
	if !ok {
		return false, nil
	}
	if attrVal.kind != bKindBytes {
		return false, fmt.Errorf("%w: info.files[%d].attr must be a byte string", ErrInvalidTorrent, idx)
	}
	return bytes.IndexByte(attrVal.bytesVal, 'p') >= 0, nil
}

func extractFilePathComponents(entry map[string]bValue, rootName string, idx int) ([]string, error) {
	pathVal, hasUTF8 := entry["path.utf-8"]
	if !hasUTF8 {
		var ok bool
		pathVal, ok = entry["path"]
		if !ok {
			return nil, fmt.Errorf("%w: info.files[%d] missing path", ErrInvalidTorrent, idx)
		}
	}
	if pathVal.kind != bKindList || len(pathVal.listVal) == 0 {
		return nil, fmt.Errorf("%w: info.files[%d] path must be a non-empty list", ErrInvalidTorrent, idx)
	}
	comps := make([]string, 0, 1+len(pathVal.listVal))
	if rootName != "" && rootName != torrentNoName {
		comps = append(comps, rootName)
	}
	for j, seg := range pathVal.listVal {
		if seg.kind != bKindBytes || len(seg.bytesVal) == 0 {
			return nil, fmt.Errorf("%w: info.files[%d].path[%d] must be a non-empty string", ErrInvalidTorrent, idx, j)
		}
		comps = append(comps, strings.ToValidUTF8(string(seg.bytesVal), "\uFFFD"))
	}
	return comps, nil
}

func validateInfoPieces(info map[string]bValue, pieceLen, totalLen int64) ([]byte, error) {
	piecesVal, ok := info["pieces"]
	if !ok || piecesVal.kind != bKindBytes {
		return nil, fmt.Errorf("%w: missing or invalid info.pieces", ErrInvalidTorrent)
	}
	if len(piecesVal.bytesVal)%infoHashV1Bytes != 0 {
		return nil, fmt.Errorf("%w: info.pieces length %d is not a multiple of %d", ErrInvalidTorrent, len(piecesVal.bytesVal), infoHashV1Bytes)
	}
	var expectedPieces int64
	if totalLen > 0 {
		expectedPieces = (totalLen-1)/pieceLen + 1
	}
	gotPieces := int64(len(piecesVal.bytesVal) / infoHashV1Bytes)
	if gotPieces != expectedPieces {
		return nil, fmt.Errorf("%w: info.pieces count %d does not match expected %d", ErrInvalidTorrent, gotPieces, expectedPieces)
	}
	return slices.Clone(piecesVal.bytesVal), nil
}

func extractTrackers(root map[string]bValue) ([]string, [][]string, error) {
	var flat []string
	flatSeen := make(map[string]struct{})
	addFlat := func(s string) {
		if s == "" {
			return
		}
		if _, dup := flatSeen[s]; dup {
			return
		}
		flatSeen[s] = struct{}{}
		flat = append(flat, s)
	}

	var announce string
	if ann, ok := root["announce"]; ok {
		if ann.kind != bKindBytes {
			return nil, nil, fmt.Errorf("%w: announce must be a string", ErrInvalidTorrent)
		}
		if clean, valid := cleanTorrentURL(ann.bytesVal); valid {
			announce = clean
			addFlat(announce)
		}
	}

	var announceList [][]string
	if listVal, ok := root["announce-list"]; ok {
		if listVal.kind != bKindList {
			return nil, nil, fmt.Errorf("%w: announce-list must be a list", ErrInvalidTorrent)
		}
		tierSeen := make(map[string]struct{})
		for i, tier := range listVal.listVal {
			cleanTier, err := parseAnnounceTier(tier, i, tierSeen, addFlat)
			if err != nil {
				return nil, nil, err
			}
			if len(cleanTier) > 0 {
				announceList = append(announceList, cleanTier)
			}
		}
	}
	if len(announceList) == 0 && announce != "" {
		announceList = [][]string{{announce}}
	}
	return flat, announceList, nil
}

func parseAnnounceTier(
	tier bValue,
	tierIdx int,
	tierSeen map[string]struct{},
	onURL func(string),
) ([]string, error) {
	if tier.kind != bKindList {
		return nil, fmt.Errorf("%w: announce-list[%d] must be a list", ErrInvalidTorrent, tierIdx)
	}
	var cleanTier []string
	for j, tr := range tier.listVal {
		if tr.kind != bKindBytes {
			return nil, fmt.Errorf("%w: announce-list[%d][%d] must be a string", ErrInvalidTorrent, tierIdx, j)
		}
		s, valid := cleanTorrentURL(tr.bytesVal)
		if !valid {
			continue
		}
		onURL(s)
		if _, dup := tierSeen[s]; dup {
			continue
		}
		tierSeen[s] = struct{}{}
		cleanTier = append(cleanTier, s)
	}
	return cleanTier, nil
}

func extractCreationDate(root map[string]bValue) (int64, error) {
	v, ok := root["creation date"]
	if !ok {
		return 0, nil
	}
	if v.kind != bKindInt {
		return 0, fmt.Errorf("%w: creation date must be an integer", ErrInvalidTorrent)
	}
	if v.intVal <= 0 {
		return 0, nil
	}
	return v.intVal, nil
}

func extractComment(root map[string]bValue) (string, error) {
	var utf8Raw []byte
	if v, ok := root["comment.utf-8"]; ok {
		if v.kind != bKindBytes {
			return "", fmt.Errorf("%w: comment.utf-8 must be a byte string", ErrInvalidTorrent)
		}
		utf8Raw = v.bytesVal
	}
	var plainRaw []byte
	if v, ok := root["comment"]; ok {
		if v.kind != bKindBytes {
			return "", fmt.Errorf("%w: comment must be a byte string", ErrInvalidTorrent)
		}
		plainRaw = v.bytesVal
	}
	return resolveTorrentComment(utf8Raw, plainRaw), nil
}

func extractWebSeeds(root map[string]bValue) ([]string, error) {
	val, ok := root["url-list"]
	if !ok {
		return nil, nil
	}
	var out []string
	seen := make(map[string]struct{})
	add := func(raw []byte) {
		s, valid := cleanTorrentURL(raw)
		if !valid {
			return
		}
		if _, dup := seen[s]; dup {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}

	switch val.kind {
	case bKindBytes:
		add(val.bytesVal)
	case bKindList:
		for i, elem := range val.listVal {
			if elem.kind != bKindBytes {
				return nil, fmt.Errorf("%w: url-list[%d] must be a string", ErrInvalidTorrent, i)
			}
			add(elem.bytesVal)
		}
	default:
		return nil, fmt.Errorf("%w: url-list must be a string or list of strings", ErrInvalidTorrent)
	}
	return out, nil
}

type bKind uint8

const (
	bKindInt bKind = iota + 1
	bKindBytes
	bKindList
	bKindDict
)

type bValue struct {
	kind     bKind
	start    int
	end      int
	intVal   int64
	bytesVal []byte
	listVal  []bValue
	dictVal  map[string]bValue
}

type bencodeParser struct {
	data  []byte
	pos   int
	items int
}

func (p *bencodeParser) countItem() error {
	p.items++
	if p.items > maxBencodeItems {
		return fmt.Errorf("%w: bencode element count exceeds limit", ErrInvalidTorrent)
	}
	return nil
}

func (p *bencodeParser) parseValue(depth int) (bValue, error) {
	if err := p.countItem(); err != nil {
		return bValue{}, err
	}
	if p.pos >= len(p.data) {
		return bValue{}, fmt.Errorf("%w: unexpected EOF at offset %d", ErrInvalidTorrent, p.pos)
	}
	switch c := p.data[p.pos]; {
	case c == 'i':
		return p.parseInt()
	case c == 'l':
		return p.parseList(depth)
	case c == 'd':
		return p.parseDict(depth)
	case c >= '0' && c <= '9':
		return p.parseBytes()
	default:
		return bValue{}, fmt.Errorf("%w: unexpected token %q at offset %d", ErrInvalidTorrent, c, p.pos)
	}
}

func (p *bencodeParser) skipByte(expected byte) {
	if p.pos >= len(p.data) || p.data[p.pos] != expected {
		panic(fmt.Sprintf("task: bencode parser expected %q at offset %d", expected, p.pos))
	}
	p.pos++
}

func (p *bencodeParser) parseInt() (bValue, error) {
	start := p.pos
	p.skipByte('i')
	numStart := p.pos
	for p.pos < len(p.data) && p.data[p.pos] != 'e' {
		p.pos++
	}
	if p.pos >= len(p.data) {
		return bValue{}, fmt.Errorf("%w: unterminated integer at offset %d", ErrInvalidTorrent, start)
	}
	raw := string(p.data[numStart:p.pos])
	p.skipByte('e')

	if !isCanonicalBencodeInt(raw) {
		return bValue{}, fmt.Errorf("%w: non-canonical integer %q at offset %d", ErrInvalidTorrent, raw, start)
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return bValue{}, fmt.Errorf("%w: integer overflow %q at offset %d", ErrInvalidTorrent, raw, start)
	}
	return bValue{kind: bKindInt, start: start, end: p.pos, intVal: n}, nil
}

func isCanonicalBencodeInt(s string) bool {
	if s == "" {
		return false
	}
	digits := s
	if s[0] == '-' {
		digits = s[1:]
		if digits == "" || digits == "0" {
			return false
		}
	}
	if len(digits) > 1 && digits[0] == '0' {
		return false
	}
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}

func (p *bencodeParser) parseBytes() (bValue, error) {
	start := p.pos
	lenStart := p.pos
	for p.pos < len(p.data) && p.data[p.pos] != ':' {
		c := p.data[p.pos]
		if c < '0' || c > '9' {
			return bValue{}, fmt.Errorf("%w: invalid string length byte %q at offset %d", ErrInvalidTorrent, c, p.pos)
		}
		p.pos++
	}
	if p.pos >= len(p.data) {
		return bValue{}, fmt.Errorf("%w: unterminated string length at offset %d", ErrInvalidTorrent, start)
	}
	lenStr := string(p.data[lenStart:p.pos])
	if lenStr == "" || (len(lenStr) > 1 && lenStr[0] == '0') {
		return bValue{}, fmt.Errorf("%w: non-canonical string length %q at offset %d", ErrInvalidTorrent, lenStr, start)
	}
	length, err := strconv.ParseInt(lenStr, 10, 64)
	if err != nil || length < 0 {
		return bValue{}, fmt.Errorf("%w: invalid string length %q at offset %d", ErrInvalidTorrent, lenStr, start)
	}
	p.skipByte(':')
	if length > int64(len(p.data)-p.pos) {
		return bValue{}, fmt.Errorf("%w: string length %d exceeds remaining input at offset %d", ErrInvalidTorrent, length, start)
	}
	val := p.data[p.pos : p.pos+int(length)]
	p.pos += int(length)
	return bValue{kind: bKindBytes, start: start, end: p.pos, bytesVal: val}, nil
}

func (p *bencodeParser) parseList(depth int) (bValue, error) {
	if depth >= maxBencodeDepth {
		return bValue{}, fmt.Errorf("%w: nesting depth exceeds %d", ErrInvalidTorrent, maxBencodeDepth)
	}
	start := p.pos
	p.skipByte('l')
	var elems []bValue
	for {
		if p.pos >= len(p.data) {
			return bValue{}, fmt.Errorf("%w: unterminated list at offset %d", ErrInvalidTorrent, start)
		}
		if p.data[p.pos] == 'e' {
			p.pos++
			return bValue{kind: bKindList, start: start, end: p.pos, listVal: elems}, nil
		}
		elem, err := p.parseValue(depth + 1)
		if err != nil {
			return bValue{}, err
		}
		elems = append(elems, elem)
	}
}

func (p *bencodeParser) parseDict(depth int) (bValue, error) {
	if depth >= maxBencodeDepth {
		return bValue{}, fmt.Errorf("%w: nesting depth exceeds %d", ErrInvalidTorrent, maxBencodeDepth)
	}
	start := p.pos
	p.skipByte('d')
	m := make(map[string]bValue)
	for {
		if p.pos >= len(p.data) {
			return bValue{}, fmt.Errorf("%w: unterminated dictionary at offset %d", ErrInvalidTorrent, start)
		}
		if p.data[p.pos] == 'e' {
			p.pos++
			return bValue{kind: bKindDict, start: start, end: p.pos, dictVal: m}, nil
		}
		if p.data[p.pos] < '0' || p.data[p.pos] > '9' {
			return bValue{}, fmt.Errorf("%w: dictionary key must be a byte string at offset %d", ErrInvalidTorrent, p.pos)
		}
		if err := p.countItem(); err != nil {
			return bValue{}, err
		}
		keyVal, err := p.parseBytes()
		if err != nil {
			return bValue{}, err
		}
		key := string(keyVal.bytesVal)
		if _, dup := m[key]; dup {
			return bValue{}, fmt.Errorf("%w: duplicate dictionary key %q at offset %d", ErrInvalidTorrent, key, keyVal.start)
		}
		val, err := p.parseValue(depth + 1)
		if err != nil {
			return bValue{}, err
		}
		m[key] = val
	}
}
