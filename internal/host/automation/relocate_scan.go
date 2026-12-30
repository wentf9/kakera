package automation

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

const maxRelocateRejectedTraces = 50

// RelocateScanTask defines one task participating in a single-pass multi-task local scan.
type RelocateScanTask struct {
	Task           *task.Task
	VerifyMode     RelocateVerifyMode
	SourcePrefixes []string
}

// RelocateScanOutcome captures verified candidates and snapshots for one scanned task.
type RelocateScanOutcome struct {
	VerifiedDirs   []string
	VerifiedTraces []RelocateTestCandidateTrace
	FileSnapshots  map[string][]RelocateFileSnapshot
	EffectiveMode  RelocateVerifyMode
	Warnings       []string
}

// EvaluateLocalScanLocator runs bounded read-only local directory scan for a single task.
func EvaluateLocalScanLocator(
	ctx context.Context,
	rfs RelocateFS,
	loc *CompiledRelocateLocator,
	t *task.Task,
	verifyMode RelocateVerifyMode,
	sourcePrefixes []string,
) RelocateLocatorResult {
	res := RelocateLocatorResult{FileSnapshots: make(map[string][]RelocateFileSnapshot)}
	if ctx == nil || rfs == nil || loc == nil || t == nil {
		res.Err = fmt.Errorf("%w: context, fs, locator, and task are required", ErrInvalidArgument)
		return res
	}
	outcomes, warnings, err := ScanRootsMultiTask(ctx, rfs, loc.Roots, loc.MaxDepth, loc.IgnoreDirs, []RelocateScanTask{{
		Task:           t,
		VerifyMode:     verifyMode,
		SourcePrefixes: sourcePrefixes,
	}})
	res.Warnings = append(res.Warnings, warnings...)
	if err != nil {
		res.Err = err
		return res
	}
	if out, ok := outcomes[t.ID]; ok && out != nil {
		res.VerifiedDirs = out.VerifiedDirs
		res.VerifiedTraces = out.VerifiedTraces
		res.FileSnapshots = out.FileSnapshots
		res.EffectiveMode = out.EffectiveMode
		res.Warnings = append(res.Warnings, out.Warnings...)
	}
	return res
}

type scanTaskState struct {
	task            *task.Task
	taskDir         string
	selected        []task.TaskFile
	verifyMode      RelocateVerifyMode
	sourcePrefixes  []string
	seenDirs        map[string]struct{}
	outcome         *RelocateScanOutcome
	omittedWarnings int
	rejectedTraces  int
}

type multiTaskScanCtx struct {
	rfs             RelocateFS
	flavor          pathalg.LocalPathFlavor
	maxDepth        int
	ignoreSet       map[string]struct{}
	byFirstTop      map[string][]*scanTaskState
	allTasks        []*scanTaskState
	activeRemaining int
	warnings        []string
	omittedWarnings int
}

func (sc *multiTaskScanCtx) addWarning(msg string) {
	sc.warnings = appendCappedWarning(sc.warnings, &sc.omittedWarnings, msg)
}

func (st *scanTaskState) addWarning(msg string) {
	st.outcome.Warnings = appendCappedWarning(st.outcome.Warnings, &st.omittedWarnings, msg)
}

func (sc *multiTaskScanCtx) finalize() []string {
	for _, st := range sc.allTasks {
		st.outcome.Warnings = finalizeCappedWarnings(st.outcome.Warnings, st.omittedWarnings)
		if st.rejectedTraces > maxRelocateRejectedTraces {
			omitted := st.rejectedTraces - maxRelocateRejectedTraces
			st.outcome.VerifiedTraces = append(st.outcome.VerifiedTraces, RelocateTestCandidateTrace{
				Detail: fmt.Sprintf("... (%d more rejected candidates omitted)", omitted),
			})
		}
	}
	return finalizeCappedWarnings(sc.warnings, sc.omittedWarnings)
}

// ScanRootsMultiTask performs a single-pass merged read-only walk over roots for all tasks sharing the same scan spec.
func ScanRootsMultiTask(
	ctx context.Context,
	rfs RelocateFS,
	roots []string,
	maxDepth int,
	ignoreDirs []string,
	tasks []RelocateScanTask,
) (map[task.TaskID]*RelocateScanOutcome, []string, error) {
	if ctx == nil || rfs == nil {
		return nil, nil, fmt.Errorf("%w: context and fs are required", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if maxDepth < 0 || maxDepth > MaxRelocateScanDepth {
		return nil, nil, fmt.Errorf("%w: max_depth out of range [0, %d]", ErrInvalidArgument, MaxRelocateScanDepth)
	}
	flavor := rfs.LocalPathFlavor()
	if !flavor.IsValid() {
		return nil, nil, fmt.Errorf("%w: invalid fs path flavor", ErrInvalidArgument)
	}
	outcomes, byFirstTop, allTasks, err := prepareScanTaskIndex(tasks, flavor)
	if err != nil || len(allTasks) == 0 {
		return outcomes, nil, err
	}
	ignoreSet := make(map[string]struct{}, len(ignoreDirs))
	for _, d := range ignoreDirs {
		ignoreSet[relocateSegmentKey(d, flavor)] = struct{}{}
	}
	sc := &multiTaskScanCtx{
		rfs:             rfs,
		flavor:          flavor,
		maxDepth:        maxDepth,
		ignoreSet:       ignoreSet,
		byFirstTop:      byFirstTop,
		allTasks:        allTasks,
		activeRemaining: len(allTasks),
	}
	for _, root := range dedupeLocalDirs(roots) {
		if sc.activeRemaining <= 0 {
			break
		}
		if err := sc.scanSingleRoot(ctx, root); err != nil {
			return outcomes, sc.finalize(), err
		}
	}
	return outcomes, sc.finalize(), nil
}

func prepareScanTaskIndex(
	tasks []RelocateScanTask,
	flavor pathalg.LocalPathFlavor,
) (map[task.TaskID]*RelocateScanOutcome, map[string][]*scanTaskState, []*scanTaskState, error) {
	outcomes := make(map[task.TaskID]*RelocateScanOutcome, len(tasks))
	byFirstTop := make(map[string][]*scanTaskState)
	var allTasks []*scanTaskState
	for _, st := range tasks {
		if st.Task == nil {
			continue
		}
		if _, dup := outcomes[st.Task.ID]; dup {
			continue
		}
		if !st.VerifyMode.IsValid() {
			return nil, nil, nil, fmt.Errorf("%w: invalid verify_mode %v", ErrInvalidArgument, st.VerifyMode)
		}
		out := &RelocateScanOutcome{FileSnapshots: make(map[string][]RelocateFileSnapshot)}
		outcomes[st.Task.ID] = out
		selected, err := relocateSelectedFiles(st.Task, flavor)
		if err != nil {
			return nil, nil, nil, err
		}
		if len(selected) == 0 {
			continue
		}
		firstTop, _, _ := strings.Cut(selected[0].RelPath.SlashPath(), "/")
		topKey := relocateSegmentKey(firstTop, flavor)
		taskDir := ""
		if st.Task.TargetDir.IsValid() {
			taskDir = relocateLocalDirSlash(st.Task.TargetDir)
		}
		state := &scanTaskState{
			task:           st.Task,
			taskDir:        taskDir,
			selected:       selected,
			verifyMode:     st.VerifyMode,
			sourcePrefixes: st.SourcePrefixes,
			seenDirs:       make(map[string]struct{}),
			outcome:        out,
		}
		byFirstTop[topKey] = append(byFirstTop[topKey], state)
		allTasks = append(allTasks, state)
	}
	return outcomes, byFirstTop, allTasks, nil
}

func (sc *multiTaskScanCtx) scanSingleRoot(ctx context.Context, root string) (retErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	rootDir, err := ParseRelocateLocalDir(root, sc.flavor)
	if err != nil {
		return err
	}
	cleanRoot := relocateLocalDirSlash(rootDir)
	rofs, closer, err := sc.rfs.OpenReadOnlyFS(rootDir)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, fs.ErrPermission) {
			sc.addWarning(fmt.Sprintf("permission denied opening scan root %s", redact.Text(cleanRoot)))
			return nil
		}
		if kind, nonFatal := classifyRelocateCandidateFSErr(err); nonFatal {
			sc.addWarning(fmt.Sprintf("skipped scan root %s: %s", redact.Text(cleanRoot), kind))
			return nil
		}
		return err
	}
	defer func() {
		if cerr := closer.Close(); cerr != nil && retErr == nil {
			retErr = cerr
		}
	}()
	return sc.walkDir(ctx, rofs, cleanRoot, ".", 0)
}

func (sc *multiTaskScanCtx) walkDir(ctx context.Context, rofs fs.FS, cleanRoot, relDir string, depth int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sc.activeRemaining <= 0 {
		return nil
	}
	entries, err := fs.ReadDir(rofs, relDir)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, fs.ErrPermission) {
			sc.addWarning(fmt.Sprintf("permission denied scanning %s", redact.Text(scanDisplayDir(cleanRoot, relDir))))
			return nil
		}
		if _, nonFatal := classifyRelocateCandidateFSErr(err); nonFatal {
			return nil
		}
		return err
	}
	if err := sc.matchDirEntries(ctx, rofs, cleanRoot, relDir, entries); err != nil {
		return err
	}
	if depth >= sc.maxDepth || sc.activeRemaining <= 0 {
		return nil
	}
	for _, e := range entries {
		if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		if _, ignored := sc.ignoreSet[relocateSegmentKey(e.Name(), sc.flavor)]; ignored {
			continue
		}
		nextRel := e.Name()
		if relDir != "." {
			nextRel = relDir + "/" + e.Name()
		}
		if err := sc.walkDir(ctx, rofs, cleanRoot, nextRel, depth+1); err != nil {
			return err
		}
		if sc.activeRemaining <= 0 {
			return nil
		}
	}
	return nil
}

func (sc *multiTaskScanCtx) matchDirEntries(ctx context.Context, rofs fs.FS, cleanRoot, relDir string, entries []fs.DirEntry) error {
	candDir := scanDisplayDir(cleanRoot, relDir)
	candKey := RelocateDirKey(candDir)
	for _, e := range entries {
		if e.Type()&fs.ModeSymlink != 0 || (!e.IsDir() && e.Type()&fs.ModeIrregular != 0) {
			continue
		}
		matchedTasks := sc.byFirstTop[relocateSegmentKey(e.Name(), sc.flavor)]
		for _, st := range matchedTasks {
			if len(st.outcome.VerifiedDirs) > 1 {
				continue
			}
			if _, seen := st.seenDirs[candKey]; seen {
				continue
			}
			st.seenDirs[candKey] = struct{}{}
			if err := sc.verifyTaskCandidateInScan(ctx, rofs, relDir, candDir, candKey, st); err != nil {
				return err
			}
		}
	}
	return nil
}

func (sc *multiTaskScanCtx) verifyTaskCandidateInScan(
	ctx context.Context,
	rofs fs.FS,
	relDir, candDir, candKey string,
	st *scanTaskState,
) error {
	if st.taskDir != "" && SameRelocateLocalDir(candDir, st.taskDir) {
		return nil
	}
	if len(st.sourcePrefixes) > 0 && WithinRelocatePrefixes(candDir, st.sourcePrefixes) {
		if st.rejectedTraces < maxRelocateRejectedTraces {
			st.outcome.VerifiedTraces = append(st.outcome.VerifiedTraces, RelocateTestCandidateTrace{
				Dir:      candDir,
				Verified: false,
				Detail:   "within_source_prefixes",
			})
		}
		st.rejectedTraces++
		return nil
	}
	candLocal, err := ParseRelocateLocalDir(candDir, sc.flavor)
	if err != nil {
		return nil
	}
	vr := verifyRelocateCandidateInOpenFS(ctx, sc.rfs, rofs, relDir, candLocal, st.task, st.selected, st.verifyMode)
	if vr.FatalErr != nil {
		return vr.FatalErr
	}
	if vr.FailureReason == "permission_denied" {
		st.addWarning(fmt.Sprintf("permission denied inspecting %s", redact.Text(candDir)))
	}
	detail := vr.FailureReason
	if vr.FailedFile != "" {
		detail += ":" + vr.FailedFile
	}
	if vr.Matched {
		st.outcome.VerifiedTraces = append(st.outcome.VerifiedTraces, RelocateTestCandidateTrace{
			Dir:      candDir,
			Verified: true,
			Detail:   detail,
		})
		st.outcome.VerifiedDirs = append(st.outcome.VerifiedDirs, candDir)
		st.outcome.FileSnapshots[candKey] = vr.FileSnapshots
		st.outcome.EffectiveMode = vr.EffectiveVerifyMode
		if len(st.outcome.VerifiedDirs) > 1 {
			sc.activeRemaining--
		}
		return nil
	}
	if st.rejectedTraces < maxRelocateRejectedTraces {
		st.outcome.VerifiedTraces = append(st.outcome.VerifiedTraces, RelocateTestCandidateTrace{
			Dir:      candDir,
			Verified: false,
			Detail:   detail,
		})
	}
	st.rejectedTraces++
	return nil
}

func scanDisplayDir(cleanRoot, relDir string) string {
	if relDir == "" || relDir == "." {
		return cleanRoot
	}
	return joinRelocateBaseSubpath(cleanRoot, "/"+relDir)
}

func relocateSegmentKey(seg string, flavor pathalg.LocalPathFlavor) string {
	if flavor == pathalg.LocalPathFlavorWindows {
		return strings.ToLower(seg)
	}
	return seg
}
