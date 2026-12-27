package automation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

const (
	watchDirPerm            fs.FileMode = 0o755
	watchProcessedSubdir                = ".processed"
	watchFailedSubdir                   = ".failed"
	watchAddedSuffix                    = ".added"
	watchFailedSuffix                   = ".failed"
	maxWatchIDBytes                     = 128
	maxWatchCollisionTries              = 32
	maxWatchEntryErrorLines             = 5
)

type watchPendingFile struct {
	size        int64
	modTime     time.Time
	firstSeenAt time.Time
}

type compiledWatchDir struct {
	cfg            WatchDirConfig
	patternSet     map[string]WatchFileKind
	pending        map[string]watchPendingFile
	pendingCount   int
	lastScanAt     time.Time
	lastError      string
	scansTotal     uint64
	enqueuedTotal  uint64
	duplicateTotal uint64
	partialTotal   uint64
	errorTotal     uint64
}

type watchCandidate struct {
	relPath string
	dest    pathalg.LocalRootedDest
	kind    WatchFileKind
	size    int64
	modTime time.Time
}

type watchReadResult struct {
	vanished, skipped, unsettled, tooLarge bool
	size                                   int64
	modTime                                time.Time
	sha256Hex                              string
	data                                   []byte
	errMessage                             string
}

type watchProcessOutcome struct {
	status         WatchResultStatus
	enqueuedCount  int
	duplicateCount int
	errorCount     int
	taskIDs        []task.TaskID
	category       string
	errorMessage   string
	useOnSuccess   bool
}

type ParsedWatchFile struct {
	Kind     WatchFileKind
	MetaBlob []byte
	InfoHash task.InfoHash
	URIs     []string
}

// WatchFileKindForExtension maps a lowercase or mixed-case file extension (including leading '.') to its WatchFileKind.
func WatchFileKindForExtension(ext string) (WatchFileKind, error) {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".torrent":
		return WatchFileKindTorrent, nil
	case ".magnet":
		return WatchFileKindMagnet, nil
	case ".urls", ".txt":
		return WatchFileKindURLs, nil
	default:
		return WatchFileKindInvalid, fmt.Errorf("%w: unsupported extension %q", ErrUnsupportedFile, redact.Text(ext))
	}
}

// WatchFileKindForName maps a filename to its WatchFileKind based on its extension.
func WatchFileKindForName(name string) (WatchFileKind, error) {
	return WatchFileKindForExtension(path.Ext(name))
}

// ParseWatchFile parses and validates watch file bytes according to kind.
func ParseWatchFile(kind WatchFileKind, data []byte) (ParsedWatchFile, error) {
	switch kind {
	case WatchFileKindTorrent:
		return parseWatchTorrent(data)
	case WatchFileKindMagnet:
		return parseWatchMagnetList(data)
	case WatchFileKindURLs:
		return parseWatchURLList(data)
	case WatchFileKindInvalid:
		return ParsedWatchFile{}, fmt.Errorf("%w: unsupported watch file kind %q", ErrUnsupportedFile, kind)
	default:
		return ParsedWatchFile{}, fmt.Errorf("%w: unsupported watch file kind %q", ErrUnsupportedFile, kind)
	}
}

func parseWatchTorrent(data []byte) (ParsedWatchFile, error) {
	if len(data) == 0 {
		return ParsedWatchFile{}, fmt.Errorf("%w: empty torrent file", ErrInvalidArgument)
	}
	if len(data) > task.MaxTorrentMetaBytes {
		return ParsedWatchFile{}, fmt.Errorf("%w: torrent size %d exceeds maximum %d bytes", ErrFileTooLarge, len(data), task.MaxTorrentMetaBytes)
	}
	meta, err := task.ParseTorrentMeta(data)
	if err != nil {
		return ParsedWatchFile{}, fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	return ParsedWatchFile{Kind: WatchFileKindTorrent, MetaBlob: slices.Clone(data), InfoHash: meta.InfoHash}, nil
}

func parseWatchMagnetList(data []byte) (ParsedWatchFile, error) {
	lines, err := decodeWatchTextLines(data)
	if err != nil {
		return ParsedWatchFile{}, err
	}
	var uris []string
	var singleHash task.InfoHash
	for i, rawLine := range lines {
		line, skip, lineErr := sanitizeWatchTextLine(rawLine, i+1)
		if lineErr != nil {
			return ParsedWatchFile{}, lineErr
		}
		if skip {
			continue
		}
		if len(uris) >= MaxWatchListEntries {
			return ParsedWatchFile{}, fmt.Errorf("%w: magnet file exceeds maximum %d entries", ErrInvalidArgument, MaxWatchListEntries)
		}
		ih, ok := task.ParseMagnetInfoHash(line)
		if !ok {
			return ParsedWatchFile{}, fmt.Errorf("%w: line %d: invalid magnet URI %q", ErrInvalidArgument, i+1, redact.URL(line))
		}
		if len(uris) == 0 {
			singleHash = ih
		}
		uris = append(uris, line)
	}
	if len(uris) == 0 {
		return ParsedWatchFile{}, fmt.Errorf("%w: magnet file contains no valid entries", ErrInvalidArgument)
	}
	out := ParsedWatchFile{Kind: WatchFileKindMagnet, URIs: uris}
	if len(uris) == 1 {
		out.InfoHash = singleHash
	}
	return out, nil
}

func parseWatchURLList(data []byte) (ParsedWatchFile, error) {
	lines, err := decodeWatchTextLines(data)
	if err != nil {
		return ParsedWatchFile{}, err
	}
	var uris []string
	var singleHash task.InfoHash
	for i, rawLine := range lines {
		line, skip, lineErr := sanitizeWatchTextLine(rawLine, i+1)
		if lineErr != nil {
			return ParsedWatchFile{}, lineErr
		}
		if skip {
			continue
		}
		if len(uris) >= MaxWatchListEntries {
			return ParsedWatchFile{}, fmt.Errorf("%w: url list file exceeds maximum %d entries", ErrInvalidArgument, MaxWatchListEntries)
		}
		ih, uriErr := validateWatchURI(line)
		if uriErr != nil {
			return ParsedWatchFile{}, fmt.Errorf("%w: line %d: %w", ErrInvalidArgument, i+1, uriErr)
		}
		if len(uris) == 0 && ih.IsValid() {
			singleHash = ih
		}
		uris = append(uris, line)
	}
	if len(uris) == 0 {
		return ParsedWatchFile{}, fmt.Errorf("%w: url list file contains no valid entries", ErrInvalidArgument)
	}
	out := ParsedWatchFile{Kind: WatchFileKindURLs, URIs: uris}
	if len(uris) == 1 && singleHash.IsValid() {
		out.InfoHash = singleHash
	}
	return out, nil
}

func decodeWatchTextLines(data []byte) ([]string, error) {
	trimmed := bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if !utf8.Valid(trimmed) {
		return nil, fmt.Errorf("%w: file is not valid UTF-8", ErrInvalidArgument)
	}
	return strings.Split(string(trimmed), "\n"), nil
}

func sanitizeWatchTextLine(rawLine string, lineNo int) (line string, skip bool, err error) {
	rawLine = strings.TrimSuffix(rawLine, "\r")
	if hasWatchLineControlChar(rawLine) {
		return "", false, fmt.Errorf("%w: line %d contains control character", ErrInvalidArgument, lineNo)
	}
	trimmed := strings.TrimSpace(rawLine)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", true, nil
	}
	return trimmed, false, nil
}

func hasWatchLineControlChar(s string) bool {
	for i := range len(s) {
		b := s[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return true
		}
	}
	return false
}

func hasASCIIControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func validateWatchURI(raw string) (task.InfoHash, error) {
	var zeroHash task.InfoHash
	if raw == "" {
		return zeroHash, fmt.Errorf("empty URI")
	}
	if hasASCIIControlChar(raw) {
		return zeroHash, fmt.Errorf("URI %q contains control character", redact.URL(raw))
	}
	const magnetPrefix = "magnet:"
	if len(raw) >= len(magnetPrefix) && strings.EqualFold(raw[:len(magnetPrefix)], magnetPrefix) {
		ih, ok := task.ParseMagnetInfoHash(raw)
		if !ok {
			return zeroHash, fmt.Errorf("invalid magnet URI %q", redact.URL(raw))
		}
		return ih, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return zeroHash, fmt.Errorf("invalid URI %q", redact.URL(raw))
	}
	scheme := strings.ToLower(u.Scheme)
	if !isSupportedWatchURIScheme(scheme) {
		return zeroHash, fmt.Errorf("unsupported URI scheme %q in %q", redact.Text(u.Scheme), redact.URL(raw))
	}
	if u.Opaque != "" || u.Hostname() == "" {
		return zeroHash, fmt.Errorf("URI %q must include a host", redact.URL(raw))
	}
	if port := u.Port(); port != "" {
		portNum, convErr := strconv.Atoi(port)
		if convErr != nil || portNum < 1 || portNum > 65535 {
			return zeroHash, fmt.Errorf("invalid port in URI %q", redact.URL(raw))
		}
	}
	return zeroHash, nil
}

func isSupportedWatchURIScheme(scheme string) bool {
	switch scheme {
	case "http", "https", "ftp", "ftps", "sftp", "s3", "webdav", "webdavs":
		return true
	default:
		return false
	}
}

func isIgnoredWatchEntry(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || name == watchProcessedSubdir || name == watchFailedSubdir {
		return true
	}
	lower := strings.ToLower(name)
	for _, suf := range []string{".tmp", ".part", ".crdownload", ".aria2", ".partial", watchAddedSuffix, watchFailedSuffix} {
		if strings.HasSuffix(lower, suf) {
			return true
		}
	}
	return false
}

func matchWatchPattern(name string, patternSet map[string]WatchFileKind) (WatchFileKind, bool) {
	ext := strings.ToLower(path.Ext(name))
	if ext == "" {
		return WatchFileKindInvalid, false
	}
	kind, ok := patternSet[ext]
	return kind, ok && kind.IsValid()
}

func resolveWatchTargetCategory(cfg WatchDirConfig, dest pathalg.LocalRootedDest) (algebraic.Option[task.CategoryName], string, error) {
	if cfg.MapSubdirsToCategory {
		if dirSegs := dest.DirSegments(); len(dirSegs) > 0 {
			top := dirSegs[0]
			cat, err := task.ParseCategoryName(top)
			if err != nil {
				return algebraic.None[task.CategoryName](), redact.Text(top), err
			}
			return algebraic.Some(cat), cat.String(), nil
		}
	}
	if cat, ok := cfg.Category.Get(); ok {
		return cfg.Category, cat.String(), nil
	}
	return algebraic.None[task.CategoryName](), "", nil
}

func resolveNonCollidingDest(root ports.RootHandle, baseDst pathalg.LocalRootedDest, nowMS int64) (pathalg.LocalRootedDest, error) {
	var zeroDest pathalg.LocalRootedDest
	if _, err := root.Lstat(baseDst); errors.Is(err, ports.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return baseDst, nil
	} else if err != nil {
		return zeroDest, err
	}
	tsSuffix := "." + strconv.FormatInt(nowMS, 10)
	for attempt := range maxWatchCollisionTries {
		suffix := tsSuffix
		if attempt > 0 {
			suffix = tsSuffix + "." + strconv.Itoa(attempt)
		}
		cand, err := baseDst.WithSuffix(suffix)
		if err != nil {
			return zeroDest, err
		}
		if _, err := root.Lstat(cand); errors.Is(err, ports.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
			return cand, nil
		} else if err != nil {
			return zeroDest, err
		}
	}
	return zeroDest, fmt.Errorf("%w: unable to allocate unique destination for %q", ErrConflict, baseDst.SlashPath())
}

func classifyURIOutcome(enqueued, duplicates, errCount int, taskIDs []task.TaskID, catRaw string, errLines []string) watchProcessOutcome {
	out := watchProcessOutcome{
		enqueuedCount: enqueued, duplicateCount: duplicates, errorCount: errCount,
		taskIDs: taskIDs, category: catRaw,
	}
	if errCount > 0 {
		out.errorMessage = formatEntryErrors(errLines, errCount)
		if enqueued > 0 || duplicates > 0 {
			out.status = WatchResultStatusPartial
		} else {
			out.status = WatchResultStatusError
		}
		return out
	}
	if enqueued > 0 {
		out.status = WatchResultStatusEnqueued
	} else {
		out.status = WatchResultStatusDuplicate
	}
	out.useOnSuccess = true
	return out
}

func formatEntryErrors(errLines []string, totalErrors int) string {
	joined := strings.Join(errLines, "; ")
	if extra := totalErrors - len(errLines); extra > 0 {
		return fmt.Sprintf("%s (+%d more)", joined, extra)
	}
	return joined
}

func pruneVanishedPending(pending map[string]watchPendingFile, candidates []watchCandidate) {
	if len(pending) == 0 {
		return
	}
	present := make(map[string]struct{}, len(candidates))
	for _, cand := range candidates {
		present[cand.relPath] = struct{}{}
	}
	for rel := range pending {
		if _, ok := present[rel]; !ok {
			delete(pending, rel)
		}
	}
}

func isContextAbort(ctxErr, err error) bool {
	if ctxErr == nil {
		return false
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func normalizeWatchTimingAndSize(cfg WatchControllerConfig) (pollInterval, settleDelay time.Duration, maxFileSize int64, err error) {
	if cfg.PollInterval.IsNegative() {
		return 0, 0, 0, fmt.Errorf("%w: PollInterval must be >= 0", ErrInvalidArgument)
	}
	pollInterval = DefaultWatchPollInterval
	if cfg.PollInterval.IsPositive() {
		pollInterval = cfg.PollInterval.Std()
		if pollInterval < MinWatchPollInterval {
			return 0, 0, 0, fmt.Errorf("%w: PollInterval must be >= %s", ErrInvalidArgument, MinWatchPollInterval)
		}
	}
	if cfg.SettleDelay.IsNegative() {
		return 0, 0, 0, fmt.Errorf("%w: SettleDelay must be >= 0", ErrInvalidArgument)
	}
	settleDelay = cfg.SettleDelay.Std()
	maxFileSize = cfg.MaxFileSize.Bytes()
	if maxFileSize < 0 {
		return 0, 0, 0, fmt.Errorf("%w: MaxFileSize must be >= 0", ErrInvalidArgument)
	}
	if maxFileSize == 0 {
		maxFileSize = DefaultWatchMaxFileSize
	}
	if maxFileSize > MaxWatchFileSizeLimit {
		return 0, 0, 0, fmt.Errorf("%w: MaxFileSize %d exceeds maximum %d bytes", ErrInvalidArgument, maxFileSize, MaxWatchFileSizeLimit)
	}
	return pollInterval, settleDelay, maxFileSize, nil
}

func compileWatchDirs(rawDirs []WatchDirConfig, flavor pathalg.LocalPathFlavor) ([]*compiledWatchDir, map[string]*compiledWatchDir, error) {
	out := make([]*compiledWatchDir, 0, len(rawDirs))
	byID := make(map[string]*compiledWatchDir, len(rawDirs))
	seenPaths := make(map[string]struct{}, len(rawDirs))
	for i, d := range rawDirs {
		compiled, normPath, err := compileSingleWatchDir(i, d, flavor)
		if err != nil {
			return nil, nil, err
		}
		if _, dup := byID[compiled.cfg.ID]; dup {
			return nil, nil, fmt.Errorf("%w: duplicate watch directory id %q", ErrConflict, compiled.cfg.ID)
		}
		if _, dup := seenPaths[normPath]; dup {
			return nil, nil, fmt.Errorf("%w: duplicate watch directory path %q", ErrConflict, redact.Text(compiled.cfg.Dir.Raw()))
		}
		byID[compiled.cfg.ID] = compiled
		seenPaths[normPath] = struct{}{}
		out = append(out, compiled)
	}
	return out, byID, nil
}

func compileSingleWatchDir(idx int, raw WatchDirConfig, flavor pathalg.LocalPathFlavor) (*compiledWatchDir, string, error) {
	if !isValidWatchID(raw.ID) {
		return nil, "", fmt.Errorf("%w: watch dirs[%d]: invalid id %q", ErrInvalidArgument, idx, redact.Text(raw.ID))
	}
	if !raw.Dir.IsValid() {
		return nil, "", fmt.Errorf("%w: watch dirs[%d]: invalid directory", ErrInvalidArgument, idx)
	}
	if raw.Dir.Flavor() != flavor {
		return nil, "", fmt.Errorf("%w: watch dirs[%d]: directory flavor %s does not match FS flavor %s", ErrInvalidArgument, idx, raw.Dir.Flavor(), flavor)
	}
	if cat, ok := raw.Category.Get(); ok && !cat.IsValid() {
		return nil, "", fmt.Errorf("%w: watch dirs[%d]: invalid category", ErrInvalidArgument, idx)
	}
	tags, err := task.NormalizeTagNames(raw.Tags)
	if err != nil {
		return nil, "", fmt.Errorf("%w: watch dirs[%d]: %w", ErrInvalidArgument, idx, err)
	}
	if raw.SaveDir != "" && (!utf8.ValidString(raw.SaveDir) || hasASCIIControlChar(raw.SaveDir)) {
		return nil, "", fmt.Errorf("%w: watch dirs[%d]: invalid save_dir", ErrInvalidArgument, idx)
	}
	if !raw.OnSuccess.IsValid() {
		return nil, "", fmt.Errorf("%w: watch dirs[%d]: invalid on_success action", ErrInvalidArgument, idx)
	}
	if !raw.OnError.IsValid() {
		return nil, "", fmt.Errorf("%w: watch dirs[%d]: invalid on_error action", ErrInvalidArgument, idx)
	}
	patterns, patternSet, err := compileWatchPatterns(idx, raw.Patterns)
	if err != nil {
		return nil, "", err
	}
	cfgCopy := raw
	cfgCopy.Tags = tags
	cfgCopy.Patterns = patterns
	normPath := raw.Dir.Raw()
	if flavor == pathalg.LocalPathFlavorWindows {
		normPath = strings.ToLower(normPath)
	}
	return &compiledWatchDir{
		cfg: cfgCopy, patternSet: patternSet, pending: make(map[string]watchPendingFile),
	}, normPath, nil
}

func compileWatchPatterns(idx int, raw []string) ([]string, map[string]WatchFileKind, error) {
	if len(raw) == 0 {
		raw = DefaultWatchPatterns()
	}
	patternSet := make(map[string]WatchFileKind, len(raw))
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		norm := strings.ToLower(strings.TrimSpace(p))
		if len(norm) < 2 || norm[0] != '.' || strings.ContainsAny(norm, `/\ `) || hasASCIIControlChar(norm) {
			return nil, nil, fmt.Errorf("%w: watch dirs[%d]: invalid pattern %q", ErrInvalidArgument, idx, redact.Text(p))
		}
		kind, err := WatchFileKindForExtension(norm)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: watch dirs[%d]: %w", ErrInvalidArgument, idx, err)
		}
		if _, dup := patternSet[norm]; dup {
			continue
		}
		patternSet[norm] = kind
		out = append(out, norm)
	}
	return out, patternSet, nil
}

func isValidWatchID(id string) bool {
	if id == "" || id == "." || id == ".." || len(id) > maxWatchIDBytes {
		return false
	}
	for i := range len(id) {
		b := id[i]
		isAlpha := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
		isDigit := b >= '0' && b <= '9'
		if !isAlpha && !isDigit && b != '.' && b != '_' && b != '-' {
			return false
		}
	}
	return true
}

func snapshotWatchDirStatus(d *compiledWatchDir) WatchDirStatus {
	tags := make([]string, len(d.cfg.Tags))
	for j, tg := range d.cfg.Tags {
		tags[j] = tg.String()
	}
	catStr := ""
	if cat, ok := d.cfg.Category.Get(); ok {
		catStr = cat.String()
	}
	return WatchDirStatus{
		ID: d.cfg.ID, Path: d.cfg.Dir.Raw(), Enabled: d.cfg.Enabled,
		Recursive: d.cfg.Recursive, MapSubdirsToCategory: d.cfg.MapSubdirsToCategory,
		AutoCreateCategory: d.cfg.AutoCreateCategory, Category: catStr, Tags: tags,
		SaveDir: d.cfg.SaveDir, Paused: d.cfg.Paused, OnSuccess: d.cfg.OnSuccess,
		OnError: d.cfg.OnError, Patterns: slices.Clone(d.cfg.Patterns),
		PendingSettleCount: d.pendingCount, LastScanAt: d.lastScanAt, LastError: d.lastError,
		ScansTotal: d.scansTotal, EnqueuedTotal: d.enqueuedTotal,
		DuplicateTotal: d.duplicateTotal, PartialTotal: d.partialTotal, ErrorTotal: d.errorTotal,
	}
}

func readWatchFileInRoot(
	root ports.RootHandle,
	cand watchCandidate,
	settleDelay time.Duration,
	maxFileSize int64,
) (watchReadResult, error) {
	var res watchReadResult
	fi, lstatErr := root.Lstat(cand.dest)
	if lstatErr != nil {
		return res, classifyWatchOpenErr(&res, lstatErr)
	}
	if fi.IsSymlink || fi.IsDir || !fi.Mode.IsRegular() {
		res.skipped = true
		return res, nil
	}
	res.size, res.modTime = fi.Size, fi.ModTime
	if settleDelay > 0 && (fi.Size != cand.size || !fi.ModTime.Equal(cand.modTime)) {
		res.unsettled = true
		return res, nil
	}
	if fi.Size > maxFileSize {
		res.tooLarge = true
		res.errMessage = redact.Error(fmt.Errorf("%w: file size %d exceeds limit %d bytes", ErrFileTooLarge, fi.Size, maxFileSize))
		return res, nil
	}
	rc, openErr := root.OpenRead(cand.dest)
	if openErr != nil {
		return res, classifyWatchOpenErr(&res, openErr)
	}
	data, readErr := io.ReadAll(io.LimitReader(rc, maxFileSize+1))
	closeErr := rc.Close()
	if readErr != nil {
		return res, readErr
	}
	if closeErr != nil {
		return res, closeErr
	}
	if int64(len(data)) > maxFileSize {
		res.tooLarge, res.size = true, int64(len(data))
		res.errMessage = redact.Error(fmt.Errorf("%w: file exceeds limit %d bytes", ErrFileTooLarge, maxFileSize))
		return res, nil
	}
	if settleDelay > 0 && int64(len(data)) != cand.size {
		res.unsettled, res.size = true, int64(len(data))
		return res, nil
	}
	sum := sha256.Sum256(data)
	res.data, res.size, res.sha256Hex = data, int64(len(data)), hex.EncodeToString(sum[:])
	return res, nil
}

func classifyWatchOpenErr(res *watchReadResult, err error) error {
	if errors.Is(err, ports.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		res.vanished = true
		return nil
	}
	if errors.Is(err, ports.ErrPathEscape) {
		res.skipped = true
		return nil
	}
	return err
}

func renameToUniqueInRoot(root ports.RootHandle, src, baseDst pathalg.LocalRootedDest, nowMS int64) error {
	dst, err := resolveNonCollidingDest(root, baseDst, nowMS)
	if err != nil {
		return err
	}
	err = root.Rename(src, dst)
	if errors.Is(err, ports.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func applyWatchSuccessAction(wfs WatchFS, dir *compiledWatchDir, src pathalg.LocalRootedDest, nowMS int64) error {
	switch dir.cfg.OnSuccess {
	case WatchOnSuccessKeep:
		return nil
	case WatchOnSuccessDelete:
		return wfs.WithRoot(dir.cfg.Dir, func(root ports.RootHandle) error {
			err := root.Remove(src)
			if errors.Is(err, ports.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		})
	case WatchOnSuccessRename:
		return renameWatchWithSuffix(wfs, dir.cfg.Dir, src, watchAddedSuffix, nowMS)
	case WatchOnSuccessMove:
		return moveWatchIntoSubdir(wfs, dir.cfg.Dir, src, watchProcessedSubdir, nowMS)
	case WatchOnCompletedInvalid:
		return fmt.Errorf("%w: invalid on_success action", ErrInvalidArgument)
	default:
		return fmt.Errorf("%w: invalid on_success action", ErrInvalidArgument)
	}
}

func applyWatchErrorAction(wfs WatchFS, dir *compiledWatchDir, src pathalg.LocalRootedDest, nowMS int64) error {
	switch dir.cfg.OnError {
	case WatchOnErrorKeep:
		return nil
	case WatchOnErrorRename:
		return renameWatchWithSuffix(wfs, dir.cfg.Dir, src, watchFailedSuffix, nowMS)
	case WatchOnErrorMove:
		return moveWatchIntoSubdir(wfs, dir.cfg.Dir, src, watchFailedSubdir, nowMS)
	case WatchOnErrorInvalid:
		return fmt.Errorf("%w: invalid on_error action", ErrInvalidArgument)
	default:
		return fmt.Errorf("%w: invalid on_error action", ErrInvalidArgument)
	}
}

func renameWatchWithSuffix(wfs WatchFS, rootDir pathalg.LocalDir, src pathalg.LocalRootedDest, suffix string, nowMS int64) error {
	return wfs.WithRoot(rootDir, func(root ports.RootHandle) error {
		baseDst, err := src.WithSuffix(suffix)
		if err != nil {
			return err
		}
		return renameToUniqueInRoot(root, src, baseDst, nowMS)
	})
}

func moveWatchIntoSubdir(wfs WatchFS, rootDir pathalg.LocalDir, src pathalg.LocalRootedDest, subdir string, nowMS int64) error {
	return wfs.WithRoot(rootDir, func(root ports.RootHandle) error {
		parts := append([]string{subdir}, src.Segments()...)
		baseDst, err := pathalg.LocalRootedDestFromComponentsFor(root.Flavor(), parts...)
		if err != nil {
			return err
		}
		parentDest, err := pathalg.LocalRootedDestFromComponentsFor(root.Flavor(), baseDst.DirSegments()...)
		if err != nil {
			return err
		}
		if err := root.MkdirAll(parentDest, watchDirPerm); err != nil {
			return err
		}
		return renameToUniqueInRoot(root, src, baseDst, nowMS)
	})
}

func accumulateDirSummary(summary *WatchScanSummary, dirSum WatchDirScanSummary) {
	summary.Dirs = append(summary.Dirs, dirSum)
	summary.DirsScanned++
	summary.ScannedFiles += dirSum.ScannedFiles
	summary.PendingSettle += dirSum.PendingSettle
	summary.EnqueuedFiles += dirSum.EnqueuedFiles
	summary.DuplicateFiles += dirSum.DuplicateFiles
	summary.PartialFiles += dirSum.PartialFiles
	summary.ErrorFiles += dirSum.ErrorFiles
	summary.EnqueuedTasks += dirSum.EnqueuedTasks
	summary.TaskIDs = append(summary.TaskIDs, dirSum.TaskIDs...)
}
