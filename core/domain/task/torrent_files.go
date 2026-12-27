package task

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
)

const maxTorrentDestDedupAttempts = 10000

func SanitizeTorrentFileDest(
	rawComponents []string,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (pathalg.LocalRootedDest, error) {
	var zeroDest pathalg.LocalRootedDest
	if err := pathalg.ValidatePartSuffixFor(partSuffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return zeroDest, err
	}
	maxLeafBytes := pathalg.MaxComponentBytes - len(partSuffix)

	splitParts := splitUntrustedTorrentComponents(rawComponents, flavor)
	cleanParts := make([]string, 0, max(len(splitParts), 1))
	for i, seg := range splitParts {
		limit := pathalg.MaxComponentBytes
		if i == len(splitParts)-1 {
			limit = maxLeafBytes
		}
		clean := pathalg.SanitizeFileNameWithMaxBytesFor(seg, limit, flavor)
		if clean == "" {
			return zeroDest, fmt.Errorf("%w: failed to sanitize torrent path component", ErrInvalidTorrent)
		}
		cleanParts = append(cleanParts, clean)
	}
	if len(cleanParts) == 0 {
		cleanParts = []string{pathalg.SanitizeFileNameWithMaxBytesFor("", maxLeafBytes, flavor)}
	}

	dest, err := pathalg.LocalRootedDestFromComponentsFor(flavor, cleanParts...)
	if err != nil {
		return zeroDest, fmt.Errorf("%w: %w", ErrInvalidTorrent, err)
	}
	if _, err := dest.WithSuffix(partSuffix); err != nil {
		return zeroDest, fmt.Errorf("%w: %w", ErrInvalidTorrent, err)
	}
	return dest, nil
}

func BuildTorrentTaskFiles(
	meta TorrentMeta,
	selectFile algebraic.Option[option.FileSelection],
	outOverride algebraic.Option[string],
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) ([]TaskFile, error) {
	if len(meta.Files) == 0 {
		return nil, fmt.Errorf("%w: torrent contains no files", ErrInvalidTorrent)
	}
	if err := pathalg.ValidatePartSuffixFor(partSuffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return nil, err
	}
	sel, hasSelect := selectFile.Get()
	if hasSelect && !sel.IsValid() {
		return nil, fmt.Errorf("%w: invalid select-file", option.ErrInvalidFileSelection)
	}

	isSingle := isSingleFileTorrentMeta(meta)
	outRaw, hasOut := outOverride.Get()

	initialDests, usedDirs, err := prepareInitialTorrentDests(meta.Files, isSingle, hasOut, outRaw, partSuffix, flavor)
	if err != nil {
		return nil, err
	}

	occupied := make(map[string]struct{}, len(usedDirs)+len(meta.Files)*2)
	maps.Copy(occupied, usedDirs)

	files := make([]TaskFile, 0, len(meta.Files))
	selectedCount := 0
	for i, fm := range meta.Files {
		fileIdx := i + 1
		dest := initialDests[i]
		if isSingle && hasOut {
			partDest, pErr := dest.WithSuffix(partSuffix)
			if pErr != nil {
				return nil, pErr
			}
			recordTorrentDestAndPart(dest, partDest, occupied, flavor)
		} else {
			dest, err = deduplicateTorrentDest(dest, occupied, partSuffix, flavor)
			if err != nil {
				return nil, err
			}
		}
		selected := !fm.Padding
		if hasSelect && !fm.Padding {
			selected = sel.Contains(fileIdx)
		}
		if selected {
			selectedCount++
		}
		files = append(files, TaskFile{
			Index:    fileIdx,
			RelPath:  dest,
			Length:   fm.Length,
			Selected: selected,
		})
	}
	if selectedCount == 0 {
		return nil, fmt.Errorf("%w: no selectable non-padding files matched", option.ErrInvalidFileSelection)
	}
	return files, nil
}

func ApplyTorrentFileSelection(
	files []TaskFile,
	meta *TorrentMeta,
	sel option.FileSelection,
) ([]TaskFile, error) {
	if !sel.IsValid() {
		return nil, fmt.Errorf("%w: invalid file selection", option.ErrInvalidFileSelection)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("%w: no files available for selection", option.ErrInvalidFileSelection)
	}

	updated := slices.Clone(files)
	selectedCount := 0
	for i := range updated {
		isPadding := meta != nil && i < len(meta.Files) && meta.Files[i].Padding
		if isPadding {
			updated[i].Selected = false
			continue
		}
		updated[i].Selected = sel.Contains(updated[i].Index)
		if updated[i].Selected {
			selectedCount++
		}
	}
	if selectedCount == 0 {
		return nil, fmt.Errorf("%w: selection %q matched zero non-padding files", option.ErrInvalidFileSelection, sel.String())
	}
	return updated, nil
}

func isSingleFileTorrentMeta(meta TorrentMeta) bool {
	if meta.Mode != "" {
		return meta.Mode == "single" && len(meta.Files) == 1
	}
	return len(meta.Files) == 1 && len(meta.Files[0].Path) <= 1
}

func prepareInitialTorrentDests(
	rawFiles []TorrentFileMeta,
	isSingleFile bool,
	hasOut bool,
	outRaw string,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) ([]pathalg.LocalRootedDest, map[string]struct{}, error) {
	initial := make([]pathalg.LocalRootedDest, len(rawFiles))
	usedDirs := make(map[string]struct{})
	for i, fm := range rawFiles {
		fileIdx := i + 1
		if fm.Length < 0 {
			return nil, nil, fmt.Errorf("%w: file %d has negative length %d", ErrInvalidTorrent, fileIdx, fm.Length)
		}
		var (
			dest pathalg.LocalRootedDest
			err  error
		)
		if isSingleFile && hasOut {
			dest, err = pathalg.ParseLocalRootedDestFor(outRaw, flavor)
			if err != nil {
				return nil, nil, err
			}
			if _, err = dest.WithSuffix(partSuffix); err != nil {
				return nil, nil, err
			}
		} else {
			dest, err = SanitizeTorrentFileDest(fm.Path, partSuffix, flavor)
			if err != nil {
				return nil, nil, err
			}
		}
		initial[i] = dest
		recordTorrentDirPrefixes(dest, usedDirs, flavor)
	}
	return initial, usedDirs, nil
}

func recordTorrentDirPrefixes(dest pathalg.LocalRootedDest, usedDirs map[string]struct{}, flavor pathalg.LocalPathFlavor) {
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

func splitUntrustedTorrentComponents(rawComponents []string, flavor pathalg.LocalPathFlavor) []string {
	var out []string
	for _, comp := range rawComponents {
		for _, piece := range splitRawTorrentSegmentForFlavor(comp, flavor) {
			if piece == "" || piece == "." || piece == ".." {
				continue
			}
			out = append(out, piece)
		}
	}
	return out
}

func splitRawTorrentSegmentForFlavor(raw string, flavor pathalg.LocalPathFlavor) []string {
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.FieldsFunc(raw, func(r rune) bool {
			return r == '/' || r == '\\'
		})
	}
	// POSIX treats '\' as a literal filename byte, never a directory separator.
	return strings.Split(raw, "/")
}

func torrentDedupKey(dest pathalg.LocalRootedDest, flavor pathalg.LocalPathFlavor) string {
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.ToLower(dest.SlashPath())
	}
	return dest.SlashPath()
}

func deduplicateTorrentDest(
	dest pathalg.LocalRootedDest,
	occupied map[string]struct{},
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) (pathalg.LocalRootedDest, error) {
	var zeroDest pathalg.LocalRootedDest
	partDest, err := dest.WithSuffix(partSuffix)
	if err != nil {
		return zeroDest, fmt.Errorf("%w: %w", ErrInvalidTorrent, err)
	}
	if !torrentDestOrPartOccupied(dest, partDest, occupied, flavor) {
		recordTorrentDestAndPart(dest, partDest, occupied, flavor)
		return dest, nil
	}
	for attempt := 1; attempt <= maxTorrentDestDedupAttempts; attempt++ {
		alt, altPart, err := conflictTorrentDestWithSuffixBudget(dest, attempt, partSuffix, flavor)
		if err != nil {
			return zeroDest, err
		}
		if !torrentDestOrPartOccupied(alt, altPart, occupied, flavor) {
			recordTorrentDestAndPart(alt, altPart, occupied, flavor)
			return alt, nil
		}
	}
	return zeroDest, fmt.Errorf("%w: too many colliding paths for %s", ErrInvalidTorrent, dest.SlashPath())
}

func torrentDestOrPartOccupied(
	dest pathalg.LocalRootedDest,
	partDest pathalg.LocalRootedDest,
	occupied map[string]struct{},
	flavor pathalg.LocalPathFlavor,
) bool {
	if _, dup := occupied[torrentDedupKey(dest, flavor)]; dup {
		return true
	}
	_, dup := occupied[torrentDedupKey(partDest, flavor)]
	return dup
}

func recordTorrentDestAndPart(
	dest pathalg.LocalRootedDest,
	partDest pathalg.LocalRootedDest,
	occupied map[string]struct{},
	flavor pathalg.LocalPathFlavor,
) {
	occupied[torrentDedupKey(dest, flavor)] = struct{}{}
	occupied[torrentDedupKey(partDest, flavor)] = struct{}{}
}

func conflictTorrentDestWithSuffixBudget(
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
