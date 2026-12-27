package extproto

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

type remoteListedEntry struct {
	RelSegments  []string
	RemoteKey    string
	Size         int64
	ETag         string
	LastModified string
	AcceptRanges bool
}

type recursivePlanSpec struct {
	Name         string
	TotalLength  int64
	ManifestETag string
	AcceptRanges bool
	Files        []transferFileItem
}

func resolveRecursivePlan(
	entries []remoteListedEntry,
	opts option.EffectiveTaskOptions,
	suggestedRoot string,
	rawURI string,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
	maxDepth int,
	maxFiles int,
) (*recursivePlanSpec, error) {
	if !flavor.IsValid() {
		return nil, fmt.Errorf("%w: invalid path flavor %v", ports.ErrInvalidArgument, flavor)
	}
	if len(entries) == 0 {
		return nil, wrapRedactedErr(ErrEmptyDirectory, "remote directory contains no downloadable files", nil)
	}
	if maxFiles > 0 && len(entries) > maxFiles {
		return nil, wrapRedactedErr(ErrRecursiveLimitExceeded, fmt.Sprintf("recursive entry count %d exceeds limit %d", len(entries), maxFiles), nil)
	}
	if len(entries) > 1 && opts.Checksum.IsSome() {
		return nil, fmt.Errorf("%w: checksum option is not supported for multi-file recursive downloads", ports.ErrInvalidArgument)
	}

	rootSegs, err := resolveRecursiveRootSegments(opts, suggestedRoot, rawURI, flavor)
	if err != nil {
		return nil, err
	}

	sorted := sortListedEntries(entries)
	files, err := materializeRecursiveFiles(sorted, rootSegs, partSuffix, flavor, maxDepth)
	if err != nil {
		return nil, err
	}
	if err := applyRecursiveSelection(files, opts.SelectFile); err != nil {
		return nil, err
	}

	totalLen, anyRange, err := assignVirtualLayout(files)
	if err != nil {
		return nil, err
	}

	return &recursivePlanSpec{
		Name:         rootSegs[len(rootSegs)-1],
		TotalLength:  totalLen,
		ManifestETag: computeManifestETag(files),
		AcceptRanges: anyRange,
		Files:        files,
	}, nil
}

func resolveRecursiveRootSegments(
	opts option.EffectiveTaskOptions,
	suggestedRoot string,
	rawURI string,
	flavor pathalg.LocalPathFlavor,
) ([]string, error) {
	if outRaw, ok := opts.Out.Get(); ok && strings.TrimSpace(outRaw) != "" {
		dest, err := pathalg.ParseLocalRootedDestFor(outRaw, flavor)
		if err != nil {
			return nil, err
		}
		return dest.Segments(), nil
	}
	rawRoot := strings.TrimSpace(suggestedRoot)
	if rawRoot == "" {
		rawRoot = extractRecursiveRootName(rawURI)
	}
	if rawRoot == "" {
		rawRoot = pathalg.DefaultSanitizedFileName
	}
	sanitized := pathalg.SanitizeFileNameFor(rawRoot, flavor)
	if err := pathalg.ValidateLocalComponentFor(sanitized, flavor); err != nil {
		return nil, err
	}
	return []string{sanitized}, nil
}

func extractRecursiveRootName(rawURI string) string {
	u, err := url.Parse(rawURI)
	if err != nil {
		return ""
	}
	trimmedPath := strings.Trim(u.Path, "/")
	if trimmedPath != "" {
		last := trimmedPath
		if idx := strings.LastIndexByte(trimmedPath, '/'); idx >= 0 {
			last = trimmedPath[idx+1:]
		}
		if decoded, decErr := url.PathUnescape(last); decErr == nil && decoded != "" {
			last = decoded
		}
		if base := extractUntrustedBase(last); base != "" {
			return base
		}
	}
	return strings.TrimSpace(u.Hostname())
}

func sortListedEntries(entries []remoteListedEntry) []remoteListedEntry {
	sorted := make([]remoteListedEntry, len(entries))
	copy(sorted, entries)
	slices.SortStableFunc(sorted, func(a, b remoteListedEntry) int {
		if c := cmp.Compare(a.RemoteKey, b.RemoteKey); c != 0 {
			return c
		}
		return cmp.Compare(strings.Join(a.RelSegments, "/"), strings.Join(b.RelSegments, "/"))
	})
	return sorted
}

const maxRecursiveDedupAttempts = 10000

func materializeRecursiveFiles(
	sorted []remoteListedEntry,
	rootSegs []string,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
	maxDepth int,
) ([]transferFileItem, error) {
	if err := pathalg.ValidatePartSuffixFor(partSuffix, pathalg.MinPartSuffixHeadroom, flavor); err != nil {
		return nil, fmt.Errorf("%w: %w", ports.ErrInvalidArgument, err)
	}
	maxBaseBytes := pathalg.MaxComponentBytes - len(partSuffix)

	sanitizedParts := make([][]string, len(sorted))
	usedDirs := make(map[string]struct{})
	for i, e := range sorted {
		if e.Size < 0 {
			return nil, wrapRedactedErr(ErrProtocol, "recursive entry missing content length", nil)
		}
		parts, err := sanitizeEntryPathParts(e.RelSegments, rootSegs, maxBaseBytes, flavor, maxDepth)
		if err != nil {
			return nil, err
		}
		sanitizedParts[i] = parts
		recordDirPrefixes(usedDirs, parts[:len(parts)-1], flavor)
	}

	occupied := make(map[string]struct{}, len(usedDirs)+len(sorted)*2)
	maps.Copy(occupied, usedDirs)
	files := make([]transferFileItem, len(sorted))
	for i, e := range sorted {
		dest, partDest, err := allocateUniqueDest(sanitizedParts[i], partSuffix, maxBaseBytes, flavor, occupied)
		if err != nil {
			return nil, err
		}
		files[i] = transferFileItem{
			Index:        i + 1,
			RelPath:      dest,
			PartDest:     partDest,
			RemoteKey:    e.RemoteKey,
			Length:       e.Size,
			ETag:         strings.TrimSpace(e.ETag),
			LastModified: strings.TrimSpace(e.LastModified),
			AcceptRanges: e.AcceptRanges,
			Selected:     true,
		}
	}
	return files, nil
}

func sanitizeEntryPathParts(
	relSegments []string,
	rootSegs []string,
	maxBaseBytes int,
	flavor pathalg.LocalPathFlavor,
	maxDepth int,
) ([]string, error) {
	if len(relSegments) == 0 {
		return nil, fmt.Errorf("%w: recursive entry has empty relative path", ports.ErrInvalidArgument)
	}
	if maxDepth > 0 && len(relSegments)-1 > maxDepth {
		return nil, wrapRedactedErr(ErrRecursiveLimitExceeded, fmt.Sprintf("recursive depth %d exceeds limit %d", len(relSegments)-1, maxDepth), nil)
	}
	parts := make([]string, 0, len(rootSegs)+len(relSegments))
	parts = append(parts, rootSegs...)

	lastIdx := len(relSegments) - 1
	for i, seg := range relSegments {
		if err := validateUntrustedRelSegment(seg); err != nil {
			return nil, err
		}
		if i < lastIdx {
			parts = append(parts, pathalg.SanitizeFileNameFor(seg, flavor))
		} else {
			parts = append(parts, pathalg.SanitizeFileNameWithMaxBytesFor(seg, maxBaseBytes, flavor))
		}
	}
	return parts, nil
}

func validateUntrustedRelSegment(seg string) error {
	switch {
	case seg == "":
		return fmt.Errorf("%w: empty relative path segment", pathalg.ErrPathTraversal)
	case seg == "." || seg == "..":
		return fmt.Errorf("%w: traversal segment %q", pathalg.ErrPathTraversal, seg)
	case strings.IndexByte(seg, 0) >= 0:
		return fmt.Errorf("%w: relative segment contains NUL", pathalg.ErrContainsNUL)
	case strings.ContainsRune(seg, '/'):
		return fmt.Errorf("%w: relative segment contains '/'", pathalg.ErrPathTraversal)
	default:
		return nil
	}
}

func recordDirPrefixes(usedDirs map[string]struct{}, dirParts []string, flavor pathalg.LocalPathFlavor) {
	if len(dirParts) == 0 {
		return
	}
	var b strings.Builder
	for i, seg := range dirParts {
		if i > 0 {
			b.WriteByte('/')
		}
		b.WriteString(seg)
		key := b.String()
		if flavor == pathalg.LocalPathFlavorWindows {
			key = strings.ToLower(key)
		}
		usedDirs[key] = struct{}{}
	}
}

func allocateUniqueDest(
	parts []string,
	partSuffix string,
	maxBaseBytes int,
	flavor pathalg.LocalPathFlavor,
	occupied map[string]struct{},
) (dest, partDest pathalg.LocalRootedDest, err error) {
	var zero pathalg.LocalRootedDest
	baseDest, err := pathalg.LocalRootedDestFromComponentsFor(flavor, parts...)
	if err != nil {
		return zero, zero, err
	}
	basePart, err := baseDest.WithSuffix(partSuffix)
	if err != nil {
		return zero, zero, err
	}
	if !destOrPartCollides(baseDest, basePart, flavor, occupied) {
		occupied[canonicalDestKey(baseDest, flavor)] = struct{}{}
		occupied[canonicalDestKey(basePart, flavor)] = struct{}{}
		return baseDest, basePart, nil
	}

	leaf := baseDest.Base()
	for attempt := 1; attempt <= maxRecursiveDedupAttempts; attempt++ {
		candBase, cErr := pathalg.ResolveConflictNameWithMaxBytesFor(leaf, attempt, maxBaseBytes, flavor)
		if cErr != nil {
			return zero, zero, cErr
		}
		candDest, wErr := baseDest.WithBase(candBase)
		if wErr != nil {
			return zero, zero, wErr
		}
		candPart, sErr := candDest.WithSuffix(partSuffix)
		if sErr != nil {
			return zero, zero, sErr
		}
		if destOrPartCollides(candDest, candPart, flavor, occupied) {
			continue
		}
		occupied[canonicalDestKey(candDest, flavor)] = struct{}{}
		occupied[canonicalDestKey(candPart, flavor)] = struct{}{}
		return candDest, candPart, nil
	}
	return zero, zero, fmt.Errorf("%w: too many colliding paths for %s", ports.ErrInvalidArgument, baseDest.SlashPath())
}

func canonicalDestKey(dest pathalg.LocalRootedDest, flavor pathalg.LocalPathFlavor) string {
	k := dest.SlashPath()
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.ToLower(k)
	}
	return k
}

func destOrPartCollides(
	dest, partDest pathalg.LocalRootedDest,
	flavor pathalg.LocalPathFlavor,
	occupied map[string]struct{},
) bool {
	if _, ok := occupied[canonicalDestKey(dest, flavor)]; ok {
		return true
	}
	_, ok := occupied[canonicalDestKey(partDest, flavor)]
	return ok
}

func applyRecursiveSelection(files []transferFileItem, selOpt algebraic.Option[option.FileSelection]) error {
	sel, hasSel := selOpt.Get()
	if !hasSel || !sel.IsValid() {
		return nil
	}
	selectedCount := 0
	for i := range files {
		files[i].Selected = sel.Contains(files[i].Index)
		if files[i].Selected {
			selectedCount++
		}
	}
	if selectedCount == 0 {
		return fmt.Errorf("%w: select-file %q matched none of %d files", ports.ErrInvalidArgument, sel.String(), len(files))
	}
	return nil
}

func assignVirtualLayout(files []transferFileItem) (totalLength int64, anyAcceptRanges bool, err error) {
	var vCursor int64
	for i := range files {
		files[i].VirtualStart = vCursor
		if !files[i].Selected {
			continue
		}
		if files[i].AcceptRanges {
			anyAcceptRanges = true
		}
		if files[i].Length > 0 {
			if files[i].Length > math.MaxInt64-vCursor {
				return 0, false, wrapRedactedErr(ErrProtocol, "recursive total length overflows int64", nil)
			}
			vCursor += files[i].Length
		}
	}
	return vCursor, anyAcceptRanges, nil
}

func computeManifestETag(files []transferFileItem) string {
	h := sha256.New()
	_, _ = h.Write([]byte("kakera-extproto-manifest-v1\n"))
	for _, f := range files {
		_, _ = fmt.Fprintf(h, "%d\x00%s\x00%s\x00%d\x00%t\x00%s\x00%s\n",
			f.Index, f.RemoteKey, f.RelPath.SlashPath(), f.Length, f.Selected, f.ETag, f.LastModified)
	}
	return "manifest:sha256:" + hex.EncodeToString(h.Sum(nil))
}

func extractLocalCoveredRanges(priorSegs interval.Set, vStart, fileLen int64) []interval.Range {
	if fileLen <= 0 || priorSegs.IsEmpty() {
		return nil
	}
	vEnd := vStart + fileLen
	var local []interval.Range
	for _, r := range priorSegs.Ranges() {
		if r.End <= vStart {
			continue
		}
		if r.Start >= vEnd {
			break
		}
		lo := max(r.Start, vStart) - vStart
		hi := min(r.End, vEnd) - vStart
		if hi > lo {
			local = append(local, interval.Range{Start: lo, End: hi})
		}
	}
	return local
}

func (s *Session) prepareRecursivePlan(
	ctx context.Context,
	suggestedRoot string,
	entries []remoteListedEntry,
) (plan *transferPlan, alreadyComplete bool, err error) {
	opts := s.currentOptions()
	flavor := s.base.FS.LocalPathFlavor()

	spec, err := resolveRecursivePlan(
		entries, opts, suggestedRoot, s.primaryURI(), s.base.PartSuffix, flavor,
		s.base.MaxRecursiveDepth, s.base.MaxRecursiveFiles,
	)
	if err != nil {
		return nil, false, err
	}

	reconciled, err := s.reconcileRecursiveDiskAndSpace(spec, opts.Continue)
	if err != nil {
		return nil, false, err
	}

	s.applyRecursiveSessionState(spec, reconciled)

	resolved := ports.ResolvedMetadata{
		Name:          spec.Name,
		TotalLength:   spec.TotalLength,
		ETag:          spec.ManifestETag,
		AcceptRanges:  spec.AcceptRanges,
		ResetProgress: reconciled.resetProgress,
		Files:         reconciled.taskFiles,
	}
	if err := s.cb.OnMetadataResolved(ctx, resolved); err != nil {
		return nil, false, err
	}
	s.cb.OnStateHint(task.StateActive)
	if reconciled.resetProgress && len(reconciled.initialDurable) > 0 {
		s.emitProgress(true, false)
	}

	for _, idx := range reconciled.zeroFilesToCreate {
		if err := ensureEmptyPartFile(ctx, s.base, s.workDir, spec.Files[idx].PartDest); err != nil {
			return nil, false, err
		}
		spec.Files[idx].AlreadyDone = true
	}

	plan = &transferPlan{
		Name:          spec.Name,
		TotalLength:   spec.TotalLength,
		ETag:          spec.ManifestETag,
		AcceptRanges:  spec.AcceptRanges,
		ResetProgress: reconciled.resetProgress,
		Recursive:     true,
		Files:         spec.Files,
		Pending:       reconciled.pending,
	}
	if len(reconciled.pending) == 0 {
		s.progMu.Lock()
		s.alreadySynced = true
		s.progMu.Unlock()
		return plan, true, nil
	}
	return plan, false, nil
}

type recursiveReconcileResult struct {
	taskFiles         []task.TaskFile
	initialDurable    []interval.Range
	pending           []filePendingRange
	zeroFilesToCreate []int
	resetProgress     bool
}

func (s *Session) reconcileRecursiveDiskAndSpace(
	spec *recursivePlanSpec,
	allowContinue bool,
) (*recursiveReconcileResult, error) {
	prior := s.taskSnapshot.Progress
	allowResume := allowContinue && prior.ETag != "" && prior.ETag == spec.ManifestETag && prior.TotalLength == spec.TotalLength
	resetProgress := !prior.Segments.IsEmpty() && !allowResume

	if err := s.base.FS.EnsureRoot(s.workDir, defaultDirPerm); err != nil {
		return nil, err
	}

	res := &recursiveReconcileResult{
		taskFiles:     make([]task.TaskFile, len(spec.Files)),
		resetProgress: resetProgress,
	}
	var totalNeeded int64

	err := s.base.FS.WithRoot(s.workDir, func(root ports.RootHandle) error {
		for i := range spec.Files {
			needed, fErr := reconcileOneRecursiveFile(root, &spec.Files[i], i, prior, allowResume, res)
			if fErr != nil {
				return fErr
			}
			if needed > math.MaxInt64-totalNeeded {
				return wrapRedactedErr(ErrProtocol, "recursive remaining space overflows int64", nil)
			}
			totalNeeded += needed
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	space, err := s.base.FS.StatSpace(s.workDir)
	if err != nil {
		return nil, err
	}
	if totalNeeded > 0 && uint64(totalNeeded) > space.AvailableBytes {
		return nil, fmt.Errorf("%w: need %d bytes, available %d bytes", ports.ErrInsufficientSpace, totalNeeded, space.AvailableBytes)
	}
	return res, nil
}

func reconcileOneRecursiveFile(
	root ports.RootHandle,
	f *transferFileItem,
	idx int,
	prior task.TaskProgress,
	allowResume bool,
	res *recursiveReconcileResult,
) (needed int64, err error) {
	if !f.Selected {
		res.taskFiles[idx] = task.TaskFile{
			Index:    f.Index,
			RelPath:  f.RelPath,
			Length:   f.Length,
			Selected: false,
		}
		return 0, nil
	}

	var localPrior []interval.Range
	if allowResume && f.Length > 0 {
		localPrior = extractLocalCoveredRanges(prior.Segments, f.VirtualStart, f.Length)
		if !f.AcceptRanges && len(localPrior) > 0 {
			covSet, _ := interval.New(localPrior...)
			if covSet.TotalCovered() != f.Length || !covSet.ContainsRange(0, f.Length) {
				localPrior = nil
				res.resetProgress = true
			}
		}
	}

	resolvedLocal, existingSize, alreadyComplete, partReset, rErr := reconcilePartFileInRoot(
		root, f.PartDest, f.Length, localPrior, allowResume,
	)
	if rErr != nil {
		return 0, rErr
	}
	if partReset {
		res.resetProgress = true
	}

	if f.Length == 0 {
		f.AlreadyDone = alreadyComplete
		if !alreadyComplete {
			res.zeroFilesToCreate = append(res.zeroFilesToCreate, idx)
		}
		res.taskFiles[idx] = task.TaskFile{
			Index:    f.Index,
			RelPath:  f.RelPath,
			Length:   0,
			Selected: true,
		}
		return 0, nil
	}

	f.InitialCovered = resolvedLocal
	f.AlreadyDone = alreadyComplete

	covSet, _ := interval.New(resolvedLocal...)
	covBytes := covSet.TotalCovered()
	for _, r := range resolvedLocal {
		res.initialDurable = append(res.initialDurable, interval.Range{
			Start: f.VirtualStart + r.Start,
			End:   f.VirtualStart + r.End,
		})
	}
	if !alreadyComplete {
		for _, r := range covSet.Missing(f.Length) {
			res.pending = append(res.pending, filePendingRange{fileIdx: idx, r: r})
		}
		needed = max(f.Length-existingSize, int64(0))
	}
	res.taskFiles[idx] = task.TaskFile{
		Index:           f.Index,
		RelPath:         f.RelPath,
		Length:          f.Length,
		CompletedLength: covBytes,
		Selected:        true,
	}
	return needed, nil
}

func (s *Session) applyRecursiveSessionState(spec *recursivePlanSpec, rec *recursiveReconcileResult) {
	layouts := make([]fileVirtualLayout, len(spec.Files))
	for i, f := range spec.Files {
		layouts[i] = fileVirtualLayout{
			virtualStart: f.VirtualStart,
			length:       f.Length,
			selected:     f.Selected,
		}
	}

	if len(spec.Files) == 1 {
		s.sinkMu.Lock()
		s.targetDest = spec.Files[0].RelPath
		s.partDest = spec.Files[0].PartDest
		s.sinkMu.Unlock()
	}

	s.progMu.Lock()
	s.totalLength = spec.TotalLength
	s.etag = spec.ManifestETag
	s.lastModified = ""
	s.acceptRanges = spec.AcceptRanges
	s.fileLayouts = layouts
	s.flushed.resetRanges(rec.initialDurable)
	s.durable.resetRanges(rec.initialDurable)
	s.lastAckBytes = s.flushed.totalCovered()
	now := s.base.Clock.Now()
	s.lastSampleAt = now
	s.lastSyncAt = now
	s.progMu.Unlock()
}

func (s *Session) runRecursivePlan(
	ctx context.Context,
	suggestedRoot string,
	entries []remoteListedEntry,
	factory workerFactory,
) error {
	plan, alreadyComplete, err := s.prepareRecursivePlan(ctx, suggestedRoot, entries)
	if err != nil {
		return err
	}
	if alreadyComplete {
		return nil
	}
	return s.runTransferPlan(ctx, plan, factory, nil)
}
