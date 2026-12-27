package task

import "fmt"

type TorrentDisplayMeta struct {
	Name         string
	Mode         string
	AnnounceList [][]string
	CreationDate int64
	Comment      string
}

type displayInfoResult struct {
	nameRaw     []byte
	nameUTF8Raw []byte
	hasLen      bool
	hasFiles    bool
}

func ParseTorrentDisplayMeta(metaBlob []byte) (TorrentDisplayMeta, error) {
	if len(metaBlob) == 0 {
		return TorrentDisplayMeta{}, fmt.Errorf("%w: empty metainfo", ErrInvalidTorrent)
	}
	if len(metaBlob) > maxTorrentBlobBytes {
		return TorrentDisplayMeta{}, fmt.Errorf("%w: size %d exceeds maximum %d bytes", ErrInvalidTorrent, len(metaBlob), maxTorrentBlobBytes)
	}
	if metaBlob[0] != 'd' {
		return TorrentDisplayMeta{}, fmt.Errorf("%w: root must be a bencode dictionary", ErrInvalidTorrent)
	}

	p := &bencodeParser{data: metaBlob}
	meta, err := p.scanDisplayRoot()
	if err != nil {
		return TorrentDisplayMeta{}, err
	}
	if p.pos != len(metaBlob) {
		return TorrentDisplayMeta{}, fmt.Errorf("%w: trailing garbage at byte offset %d", ErrInvalidTorrent, p.pos)
	}
	return meta, nil
}

type displayRootState struct {
	seenInfo       bool
	infoRes        displayInfoResult
	announce       string
	announceList   [][]string
	creationDate   int64
	commentRaw     []byte
	commentUTF8Raw []byte
}

func (p *bencodeParser) scanDisplayRoot() (TorrentDisplayMeta, error) {
	if err := p.countItem(); err != nil {
		return TorrentDisplayMeta{}, err
	}
	start := p.pos
	p.skipByte('d')

	seenRoot := make(map[string]struct{}, 8)
	var st displayRootState

	for {
		if p.pos >= len(p.data) {
			return TorrentDisplayMeta{}, fmt.Errorf("%w: unterminated dictionary at offset %d", ErrInvalidTorrent, start)
		}
		if p.data[p.pos] == 'e' {
			p.pos++
			break
		}
		key, err := p.parseDictKey(seenRoot)
		if err != nil {
			return TorrentDisplayMeta{}, err
		}
		if err := p.scanDisplayRootField(key, &st); err != nil {
			return TorrentDisplayMeta{}, err
		}
	}

	return finalizeDisplayMeta(st)
}

func (p *bencodeParser) scanDisplayRootField(key string, st *displayRootState) error {
	switch key {
	case "info":
		infoRes, err := p.scanDisplayInfo(1)
		if err != nil {
			return err
		}
		st.infoRes = infoRes
		st.seenInfo = true
		return nil
	case "announce":
		raw, err := p.parseDisplayBytesValue("announce")
		if err != nil {
			return err
		}
		if clean, valid := cleanTorrentURL(raw); valid {
			st.announce = clean
		}
		return nil
	case "announce-list":
		list, err := p.parseDisplayAnnounceList(1)
		if err != nil {
			return err
		}
		st.announceList = list
		return nil
	case "creation date":
		n, err := p.parseDisplayIntValue("creation date")
		if err != nil {
			return err
		}
		if n > 0 {
			st.creationDate = n
		}
		return nil
	case "comment":
		raw, err := p.parseDisplayBytesValue("comment")
		if err != nil {
			return err
		}
		st.commentRaw = raw
		return nil
	case "comment.utf-8":
		raw, err := p.parseDisplayBytesValue("comment.utf-8")
		if err != nil {
			return err
		}
		st.commentUTF8Raw = raw
		return nil
	default:
		return p.skipValue(1)
	}
}

func finalizeDisplayMeta(st displayRootState) (TorrentDisplayMeta, error) {
	if !st.seenInfo {
		return TorrentDisplayMeta{}, fmt.Errorf("%w: missing or non-dict info entry", ErrInvalidTorrent)
	}
	if st.infoRes.hasLen == st.infoRes.hasFiles {
		return TorrentDisplayMeta{}, fmt.Errorf("%w: info must specify exactly one of length or files", ErrInvalidTorrent)
	}
	name, err := resolveTorrentName(st.infoRes.nameUTF8Raw, st.infoRes.nameRaw)
	if err != nil {
		return TorrentDisplayMeta{}, err
	}
	mode := "multi"
	if st.infoRes.hasLen {
		mode = "single"
	}
	announceList := st.announceList
	if len(announceList) == 0 && st.announce != "" {
		announceList = [][]string{{st.announce}}
	}
	return TorrentDisplayMeta{
		Name:         name,
		Mode:         mode,
		AnnounceList: announceList,
		CreationDate: st.creationDate,
		Comment:      resolveTorrentComment(st.commentUTF8Raw, st.commentRaw),
	}, nil
}

func (p *bencodeParser) scanDisplayInfo(depth int) (displayInfoResult, error) {
	if err := p.countItem(); err != nil {
		return displayInfoResult{}, err
	}
	if depth >= maxBencodeDepth {
		return displayInfoResult{}, fmt.Errorf("%w: nesting depth exceeds %d", ErrInvalidTorrent, maxBencodeDepth)
	}
	if p.pos >= len(p.data) || p.data[p.pos] != 'd' {
		return displayInfoResult{}, fmt.Errorf("%w: missing or non-dict info entry", ErrInvalidTorrent)
	}
	start := p.pos
	p.skipByte('d')

	seen := make(map[string]struct{}, 8)
	var res displayInfoResult

	for {
		if p.pos >= len(p.data) {
			return displayInfoResult{}, fmt.Errorf("%w: unterminated dictionary at offset %d", ErrInvalidTorrent, start)
		}
		if p.data[p.pos] == 'e' {
			p.pos++
			return res, nil
		}
		key, err := p.parseDictKey(seen)
		if err != nil {
			return displayInfoResult{}, err
		}
		switch key {
		case "name.utf-8":
			res.nameUTF8Raw, err = p.parseDisplayBytesValue("info.name.utf-8")
		case "name":
			res.nameRaw, err = p.parseDisplayBytesValue("info.name")
		case "length":
			var n int64
			n, err = p.parseDisplayIntValue("info.length")
			if err == nil && n < 0 {
				err = fmt.Errorf("%w: invalid single-file info.length", ErrInvalidTorrent)
			}
			res.hasLen = true
		case "files":
			err = p.skipDisplayNonEmptyList(depth + 1)
			res.hasFiles = true
		default:
			err = p.skipValue(depth + 1)
		}
		if err != nil {
			return displayInfoResult{}, err
		}
	}
}

func (p *bencodeParser) parseDisplayAnnounceList(depth int) ([][]string, error) {
	if err := p.countItem(); err != nil {
		return nil, err
	}
	if depth >= maxBencodeDepth {
		return nil, fmt.Errorf("%w: nesting depth exceeds %d", ErrInvalidTorrent, maxBencodeDepth)
	}
	if p.pos >= len(p.data) || p.data[p.pos] != 'l' {
		return nil, fmt.Errorf("%w: announce-list must be a list", ErrInvalidTorrent)
	}
	start := p.pos
	p.skipByte('l')

	var announceList [][]string
	tierSeen := make(map[string]struct{})
	for tierIdx := 0; ; tierIdx++ {
		if p.pos >= len(p.data) {
			return nil, fmt.Errorf("%w: unterminated list at offset %d", ErrInvalidTorrent, start)
		}
		if p.data[p.pos] == 'e' {
			p.pos++
			return announceList, nil
		}
		cleanTier, err := p.parseDisplayAnnounceTier(depth+1, tierIdx, tierSeen)
		if err != nil {
			return nil, err
		}
		if len(cleanTier) > 0 {
			announceList = append(announceList, cleanTier)
		}
	}
}

func (p *bencodeParser) parseDisplayAnnounceTier(depth, tierIdx int, tierSeen map[string]struct{}) ([]string, error) {
	if err := p.countItem(); err != nil {
		return nil, err
	}
	if depth >= maxBencodeDepth {
		return nil, fmt.Errorf("%w: nesting depth exceeds %d", ErrInvalidTorrent, maxBencodeDepth)
	}
	if p.pos >= len(p.data) || p.data[p.pos] != 'l' {
		return nil, fmt.Errorf("%w: announce-list[%d] must be a list", ErrInvalidTorrent, tierIdx)
	}
	start := p.pos
	p.skipByte('l')

	var cleanTier []string
	for elemIdx := 0; ; elemIdx++ {
		if p.pos >= len(p.data) {
			return nil, fmt.Errorf("%w: unterminated list at offset %d", ErrInvalidTorrent, start)
		}
		if p.data[p.pos] == 'e' {
			p.pos++
			return cleanTier, nil
		}
		if err := p.countItem(); err != nil {
			return nil, err
		}
		if p.pos >= len(p.data) || p.data[p.pos] < '0' || p.data[p.pos] > '9' {
			return nil, fmt.Errorf("%w: announce-list[%d][%d] must be a string", ErrInvalidTorrent, tierIdx, elemIdx)
		}
		v, err := p.parseBytes()
		if err != nil {
			return nil, err
		}
		s, valid := cleanTorrentURL(v.bytesVal)
		if !valid {
			continue
		}
		if _, dup := tierSeen[s]; dup {
			continue
		}
		tierSeen[s] = struct{}{}
		cleanTier = append(cleanTier, s)
	}
}

func (p *bencodeParser) parseDictKey(seen map[string]struct{}) (string, error) {
	if p.data[p.pos] < '0' || p.data[p.pos] > '9' {
		return "", fmt.Errorf("%w: dictionary key must be a byte string at offset %d", ErrInvalidTorrent, p.pos)
	}
	if err := p.countItem(); err != nil {
		return "", err
	}
	keyVal, err := p.parseBytes()
	if err != nil {
		return "", err
	}
	key := string(keyVal.bytesVal)
	if _, dup := seen[key]; dup {
		return "", fmt.Errorf("%w: duplicate dictionary key %q at offset %d", ErrInvalidTorrent, key, keyVal.start)
	}
	seen[key] = struct{}{}
	return key, nil
}

func (p *bencodeParser) parseDisplayBytesValue(field string) ([]byte, error) {
	if err := p.countItem(); err != nil {
		return nil, err
	}
	if p.pos >= len(p.data) || p.data[p.pos] < '0' || p.data[p.pos] > '9' {
		return nil, fmt.Errorf("%w: %s must be a byte string", ErrInvalidTorrent, field)
	}
	v, err := p.parseBytes()
	if err != nil {
		return nil, err
	}
	return v.bytesVal, nil
}

func (p *bencodeParser) parseDisplayIntValue(field string) (int64, error) {
	if err := p.countItem(); err != nil {
		return 0, err
	}
	if p.pos >= len(p.data) || p.data[p.pos] != 'i' {
		return 0, fmt.Errorf("%w: %s must be an integer", ErrInvalidTorrent, field)
	}
	v, err := p.parseInt()
	if err != nil {
		return 0, err
	}
	return v.intVal, nil
}

func (p *bencodeParser) skipDisplayNonEmptyList(depth int) error {
	if err := p.countItem(); err != nil {
		return err
	}
	if depth >= maxBencodeDepth {
		return fmt.Errorf("%w: nesting depth exceeds %d", ErrInvalidTorrent, maxBencodeDepth)
	}
	if p.pos >= len(p.data) || p.data[p.pos] != 'l' {
		return fmt.Errorf("%w: info.files must be a non-empty list", ErrInvalidTorrent)
	}
	start := p.pos
	p.skipByte('l')
	if p.pos >= len(p.data) {
		return fmt.Errorf("%w: unterminated list at offset %d", ErrInvalidTorrent, start)
	}
	if p.data[p.pos] == 'e' {
		return fmt.Errorf("%w: info.files must be a non-empty list", ErrInvalidTorrent)
	}
	for {
		if p.pos >= len(p.data) {
			return fmt.Errorf("%w: unterminated list at offset %d", ErrInvalidTorrent, start)
		}
		if p.data[p.pos] == 'e' {
			p.pos++
			return nil
		}
		if err := p.skipValue(depth + 1); err != nil {
			return err
		}
	}
}

func (p *bencodeParser) skipValue(depth int) error {
	if err := p.countItem(); err != nil {
		return err
	}
	if p.pos >= len(p.data) {
		return fmt.Errorf("%w: unexpected EOF at offset %d", ErrInvalidTorrent, p.pos)
	}
	switch c := p.data[p.pos]; {
	case c == 'i':
		_, err := p.parseInt()
		return err
	case c == 'l':
		return p.skipList(depth)
	case c == 'd':
		return p.skipDict(depth)
	case c >= '0' && c <= '9':
		_, err := p.parseBytes()
		return err
	default:
		return fmt.Errorf("%w: unexpected token %q at offset %d", ErrInvalidTorrent, c, p.pos)
	}
}

func (p *bencodeParser) skipList(depth int) error {
	if depth >= maxBencodeDepth {
		return fmt.Errorf("%w: nesting depth exceeds %d", ErrInvalidTorrent, maxBencodeDepth)
	}
	start := p.pos
	p.skipByte('l')
	for {
		if p.pos >= len(p.data) {
			return fmt.Errorf("%w: unterminated list at offset %d", ErrInvalidTorrent, start)
		}
		if p.data[p.pos] == 'e' {
			p.pos++
			return nil
		}
		if err := p.skipValue(depth + 1); err != nil {
			return err
		}
	}
}

func (p *bencodeParser) skipDict(depth int) error {
	if depth >= maxBencodeDepth {
		return fmt.Errorf("%w: nesting depth exceeds %d", ErrInvalidTorrent, maxBencodeDepth)
	}
	start := p.pos
	p.skipByte('d')
	for {
		if p.pos >= len(p.data) {
			return fmt.Errorf("%w: unterminated dictionary at offset %d", ErrInvalidTorrent, start)
		}
		if p.data[p.pos] == 'e' {
			p.pos++
			return nil
		}
		if p.data[p.pos] < '0' || p.data[p.pos] > '9' {
			return fmt.Errorf("%w: dictionary key must be a byte string at offset %d", ErrInvalidTorrent, p.pos)
		}
		if err := p.countItem(); err != nil {
			return err
		}
		if _, err := p.parseBytes(); err != nil {
			return err
		}
		if err := p.skipValue(depth + 1); err != nil {
			return err
		}
	}
}
