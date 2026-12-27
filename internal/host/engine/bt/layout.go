package bt

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"strings"
	"unicode/utf8"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

// resolvedTorrentInfoHash requires tor.Info() != nil because anacrolix/torrent's hybrid/v2 canonicalShortInfohash stabilizes only after Info resolves.
func resolvedTorrentInfoHash(tor *torrent.Torrent) (string, bool) {
	if tor == nil || tor.Info() == nil {
		return "", false
	}
	return strings.ToLower(tor.InfoHash().HexString()), true
}

func resolvedTorrentInfoHashBytes(tor *torrent.Torrent) ([20]byte, bool) {
	ihHex, ok := resolvedTorrentInfoHash(tor)
	if !ok {
		return [20]byte{}, false
	}
	return decodeInfoHashHex20(ihHex)
}

func decodeInfoHashHex20(s string) ([20]byte, bool) {
	var out [20]byte
	if len(s) != len(out)*2 {
		return [20]byte{}, false
	}
	for i := range out {
		hi, okHi := hexNibble(s[i*2])
		lo, okLo := hexNibble(s[i*2+1])
		if !okHi || !okLo {
			return [20]byte{}, false
		}
		out[i] = hi<<4 | lo
	}
	return out, true
}

func hexNibble(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

type parsedTorrentMeta struct {
	metaInfo  *metainfo.MetaInfo
	info      metainfo.Info
	taskMeta  task.TorrentMeta
	isPrivate bool
}

func parseTorrentMetadata(blob []byte) (*parsedTorrentMeta, error) {
	tMeta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		return nil, wrapRedactedErr(ErrInvalidTorrent, "domain parser rejected metainfo", err)
	}
	mi, err := metainfo.Load(bytes.NewReader(blob))
	if err != nil {
		return nil, wrapRedactedErr(ErrInvalidTorrent, "metainfo decode failed", err)
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return nil, wrapRedactedErr(ErrInvalidTorrent, "metainfo info decode failed", err)
	}
	isPrivate := tMeta.Private || (info.Private != nil && *info.Private)
	return &parsedTorrentMeta{
		metaInfo:  mi,
		info:      info,
		taskMeta:  tMeta,
		isPrivate: isPrivate,
	}, nil
}

type layoutFile struct {
	index     int
	offset    int64
	length    int64
	relPath   pathalg.LocalRootedDest
	partDest  pathalg.LocalRootedDest
	selected  bool
	isPadding bool
	priority  int
}

type torrentLayout struct {
	name          string
	pieceLength   int64
	numPieces     int
	totalLength   int64
	totalSelected int64
	files         []layoutFile
	taskFiles     []task.TaskFile
}

func buildTorrentLayout(
	info *metainfo.Info,
	opts option.EffectiveTaskOptions,
	existingFiles []task.TaskFile,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (*torrentLayout, error) {
	if info == nil || info.PieceLength <= 0 {
		return nil, fmt.Errorf("%w: missing torrent info or piece length", ErrInvalidTorrent)
	}
	if err := pathalg.ValidatePartSuffixFor(partSuffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return nil, fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	upverted := info.UpvertedFiles()
	if len(upverted) == 0 {
		return nil, fmt.Errorf("%w: torrent contains no files", ErrInvalidTorrent)
	}

	sel, hasSelectFile := opts.SelectFile.Get()
	isSingleFile := !info.IsDir() && len(upverted) == 1
	outOpt, hasOut := opts.Out.Get()

	initialDests, usedDirs, err := prepareInitialLayoutDests(info, upverted, isSingleFile, hasOut, outOpt, existingFiles, partSuffix, flavor)
	if err != nil {
		return nil, err
	}

	layout := &torrentLayout{
		name:        sanitizeDisplayName(bestTorrentName(info), partSuffix, flavor),
		pieceLength: info.PieceLength,
		numPieces:   info.NumPieces(),
		totalLength: info.TotalLength(),
		files:       make([]layoutFile, 0, len(upverted)),
		taskFiles:   make([]task.TaskFile, 0, len(upverted)),
	}

	occupied := make(map[string]struct{}, len(usedDirs)+len(upverted)*2)
	maps.Copy(occupied, usedDirs)
	var selectedCount int

	for i, fi := range upverted {
		fileIdx := i + 1
		isPad := strings.Contains(fi.Attr, "p")
		selected := !isPad
		if hasSelectFile && !isPad {
			selected = sel.Contains(fileIdx)
		}

		dest := initialDests[i].dest
		var partDest pathalg.LocalRootedDest
		if initialDests[i].preserved {
			partDest, err = dest.WithSuffix(partSuffix)
			if err != nil {
				return nil, fmt.Errorf("%w: build part path for file %d: %w", ErrInvalidTorrent, fileIdx, err)
			}
			recordLayoutDestAndPart(dest, partDest, occupied, flavor)
		} else {
			dest, partDest, err = deduplicateDest(dest, occupied, partSuffix, flavor)
			if err != nil {
				return nil, err
			}
		}

		if selected {
			selectedCount++
			layout.totalSelected += fi.Length
		}

		prio := 0
		if i < len(existingFiles) && existingFiles[i].Index == fileIdx && !isPad {
			prio = existingFiles[i].Priority
		}

		lf := layoutFile{
			index:     fileIdx,
			offset:    fi.TorrentOffset,
			length:    fi.Length,
			relPath:   dest,
			partDest:  partDest,
			selected:  selected,
			isPadding: isPad,
			priority:  prio,
		}
		layout.files = append(layout.files, lf)
		layout.taskFiles = append(layout.taskFiles, task.TaskFile{
			Index:    fileIdx,
			RelPath:  dest,
			Length:   fi.Length,
			Selected: selected,
			Priority: prio,
		})
	}

	if selectedCount == 0 {
		return nil, fmt.Errorf("%w: %w", ErrEmptySelection, ports.ErrInvalidArgument)
	}
	return layout, nil
}

type initialLayoutDest struct {
	dest      pathalg.LocalRootedDest
	preserved bool
}

func prepareInitialLayoutDests(
	info *metainfo.Info,
	upverted []metainfo.FileInfo,
	isSingleFile bool,
	hasOut bool,
	outRaw string,
	existingFiles []task.TaskFile,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) ([]initialLayoutDest, map[string]struct{}, error) {
	initial := make([]initialLayoutDest, len(upverted))
	usedDirs := make(map[string]struct{})
	for i, fi := range upverted {
		dest, preserved, err := resolveInitialLayoutFileDest(info, fi, i, isSingleFile, hasOut, outRaw, existingFiles, partSuffix, flavor)
		if err != nil {
			return nil, nil, err
		}
		initial[i] = initialLayoutDest{dest: dest, preserved: preserved}
		recordLayoutDirPrefixes(dest, usedDirs, flavor)
	}
	return initial, usedDirs, nil
}

func resolveInitialLayoutFileDest(
	info *metainfo.Info,
	fi metainfo.FileInfo,
	idx int,
	isSingleFile bool,
	hasOut bool,
	outRaw string,
	existingFiles []task.TaskFile,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (pathalg.LocalRootedDest, bool, error) {
	var zeroDest pathalg.LocalRootedDest
	if idx < len(existingFiles) && existingFiles[idx].Index == idx+1 &&
		existingFiles[idx].RelPath.IsValid() && existingFiles[idx].RelPath.Flavor() == flavor {
		dest := existingFiles[idx].RelPath
		if _, err := dest.WithSuffix(partSuffix); err == nil {
			return dest, true, nil
		}
	}
	if isSingleFile && hasOut {
		dest, err := pathalg.ParseLocalRootedDestFor(outRaw, flavor)
		if err != nil {
			return zeroDest, false, fmt.Errorf("%w: invalid out option: %w", ErrInvalidConfig, err)
		}
		if _, err := dest.WithSuffix(partSuffix); err != nil {
			return zeroDest, false, fmt.Errorf("%w: invalid out option with suffix: %w", ErrInvalidConfig, err)
		}
		return dest, true, nil
	}
	dest, err := SanitizeTorrentFileDest(rawTorrentFileComponents(info, fi), partSuffix, flavor)
	if err != nil {
		return zeroDest, false, err
	}
	return dest, false, nil
}

func recordLayoutDirPrefixes(dest pathalg.LocalRootedDest, usedDirs map[string]struct{}, flavor pathalg.LocalPathFlavor) {
	dirs := dest.DirSegments()
	if len(dirs) == 0 {
		return
	}
	var b strings.Builder
	for i, seg := range dirs {
		if i > 0 {
			b.WriteByte('/')
		}
		if flavor == pathalg.LocalPathFlavorWindows {
			b.WriteString(strings.ToLower(seg))
		} else {
			b.WriteString(seg)
		}
		usedDirs[b.String()] = struct{}{}
	}
}

func rawTorrentFileComponents(info *metainfo.Info, fi metainfo.FileInfo) []string {
	bestPath := bestTorrentFilePath(fi)
	rootName := bestTorrentName(info)
	if len(bestPath) == 0 {
		return []string{rootName}
	}
	if rootName == "" || rootName == metainfo.NoName {
		return bestPath
	}
	out := make([]string, 0, 1+len(bestPath))
	out = append(out, rootName)
	out = append(out, bestPath...)
	return out
}

func bestTorrentName(info *metainfo.Info) string {
	if info.HasV2() {
		return strings.ToValidUTF8(info.BestName(), "\uFFFD")
	}
	if info.NameUtf8 != "" && utf8.ValidString(info.NameUtf8) {
		return info.NameUtf8
	}
	if info.Name != "" {
		return strings.ToValidUTF8(info.Name, "\uFFFD")
	}
	return strings.ToValidUTF8(info.NameUtf8, "\uFFFD")
}

func bestTorrentFilePath(fi metainfo.FileInfo) []string {
	raw := fi.BestPath()
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, len(raw))
	for i, seg := range raw {
		out[i] = strings.ToValidUTF8(seg, "\uFFFD")
	}
	return out
}

func SanitizeTorrentFileDest(
	rawComponents []string,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (pathalg.LocalRootedDest, error) {
	var zeroDest pathalg.LocalRootedDest
	dest, err := task.SanitizeTorrentFileDest(rawComponents, partSuffix, flavor)
	if err != nil {
		if errors.Is(err, pathalg.ErrInvalidFlavor) || errors.Is(err, pathalg.ErrInvalidSuffix) {
			return zeroDest, fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
		}
		return zeroDest, fmt.Errorf("%w: %w", ErrInvalidTorrent, err)
	}
	return dest, nil
}

func sanitizeDisplayName(raw, partSuffix string, flavor pathalg.LocalPathFlavor) string {
	maxBytes := max(pathalg.MaxComponentBytes-len(partSuffix), 1)
	return pathalg.SanitizeFileNameWithMaxBytesFor(raw, maxBytes, flavor)
}

func dedupKey(dest pathalg.LocalRootedDest, flavor pathalg.LocalPathFlavor) string {
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.ToLower(dest.SlashPath())
	}
	return dest.SlashPath()
}

func deduplicateDest(
	dest pathalg.LocalRootedDest,
	occupied map[string]struct{},
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (pathalg.LocalRootedDest, pathalg.LocalRootedDest, error) {
	var zeroDest pathalg.LocalRootedDest
	partDest, err := dest.WithSuffix(partSuffix)
	if err != nil {
		return zeroDest, zeroDest, fmt.Errorf("%w: %w", ErrInvalidTorrent, err)
	}
	if !layoutDestOrPartOccupied(dest, partDest, occupied, flavor) {
		recordLayoutDestAndPart(dest, partDest, occupied, flavor)
		return dest, partDest, nil
	}
	const maxDedupAttempts = 10000
	for attempt := 1; attempt <= maxDedupAttempts; attempt++ {
		alt, altPart, err := conflictDestWithSuffixBudget(dest, attempt, partSuffix, flavor)
		if err != nil {
			return zeroDest, zeroDest, err
		}
		if !layoutDestOrPartOccupied(alt, altPart, occupied, flavor) {
			recordLayoutDestAndPart(alt, altPart, occupied, flavor)
			return alt, altPart, nil
		}
	}
	return zeroDest, zeroDest, fmt.Errorf("%w: too many colliding paths for %s", ErrInvalidTorrent, dest.SlashPath())
}

func layoutDestOrPartOccupied(
	dest, partDest pathalg.LocalRootedDest,
	occupied map[string]struct{},
	flavor pathalg.LocalPathFlavor,
) bool {
	if _, dup := occupied[dedupKey(dest, flavor)]; dup {
		return true
	}
	_, dup := occupied[dedupKey(partDest, flavor)]
	return dup
}

func recordLayoutDestAndPart(
	dest, partDest pathalg.LocalRootedDest,
	occupied map[string]struct{},
	flavor pathalg.LocalPathFlavor,
) {
	occupied[dedupKey(dest, flavor)] = struct{}{}
	occupied[dedupKey(partDest, flavor)] = struct{}{}
}

func conflictDestWithSuffixBudget(
	candidate pathalg.LocalRootedDest,
	attempt int,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (pathalg.LocalRootedDest, pathalg.LocalRootedDest, error) {
	var zeroDest pathalg.LocalRootedDest
	maxLeafBytes := pathalg.MaxComponentBytes - len(partSuffix)
	altBase, err := pathalg.ResolveConflictNameWithMaxBytesFor(candidate.Base(), attempt, maxLeafBytes, flavor)
	if err != nil {
		return zeroDest, zeroDest, fmt.Errorf("%w: %w", ErrInvalidTorrent, err)
	}
	altDest, err := candidate.WithBase(altBase)
	if err != nil {
		return zeroDest, zeroDest, fmt.Errorf("%w: %w", ErrInvalidTorrent, err)
	}
	altPart, err := altDest.WithSuffix(partSuffix)
	if err != nil {
		return zeroDest, zeroDest, fmt.Errorf("%w: %w", ErrInvalidTorrent, err)
	}
	return altDest, altPart, nil
}

func marshalCanonicalMetainfo(tor *torrent.Torrent, extraTrackers [][]string, extraWebSeeds []string) ([]byte, error) {
	mi := tor.Metainfo()
	if len(mi.InfoBytes) == 0 {
		return nil, fmt.Errorf("%w: resolved torrent missing info bytes", ErrInvalidTorrent)
	}
	if len(extraTrackers) > 0 {
		mi.AnnounceList = mergeAnnounceLists(mi.UpvertedAnnounceList(), extraTrackers)
		if mi.Announce == "" && len(mi.AnnounceList) > 0 && len(mi.AnnounceList[0]) > 0 {
			mi.Announce = mi.AnnounceList[0][0]
		}
	}
	if len(extraWebSeeds) > 0 {
		mi.UrlList = mergeUniqueStrings(mi.UrlList, extraWebSeeds)
	}
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		return nil, wrapRedactedErr(ErrInvalidTorrent, "encode canonical metainfo", err)
	}
	return buf.Bytes(), nil
}

func mergeAnnounceLists(base, extra [][]string) [][]string {
	seen := make(map[string]struct{})
	var out [][]string
	addTier := func(tier []string) {
		var clean []string
		for _, u := range tier {
			u = strings.TrimSpace(u)
			if u == "" {
				continue
			}
			if _, ok := seen[u]; ok {
				continue
			}
			seen[u] = struct{}{}
			clean = append(clean, u)
		}
		if len(clean) > 0 {
			out = append(out, clean)
		}
	}
	for _, tier := range base {
		addTier(tier)
	}
	for _, tier := range extra {
		addTier(tier)
	}
	return out
}

func mergeUniqueStrings(base, extra []string) []string {
	seen := make(map[string]struct{}, len(base)+len(extra))
	var out []string
	for _, list := range [][]string{base, extra} {
		for _, s := range list {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			if _, ok := seen[s]; ok {
				continue
			}
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}
