package automation

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

// RelocateFileSnapshot records metadata for a verified selected file to support settle_delay checks.
type RelocateFileSnapshot struct {
	RelPath string
	Size    int64
	ModTime time.Time
}

// SourceReadyResult reports Stage 2 source readiness and missing relative paths for diagnostics.
type SourceReadyResult struct {
	Ready        bool
	MissingFiles []string
	Reason       string
}

// CandidateVerifyResult reports Stage 4 candidate verification outcomes and diagnostics.
type CandidateVerifyResult struct {
	Matched             bool
	EffectiveVerifyMode RelocateVerifyMode
	FailureReason       string
	FailedFile          string
	FileSnapshots       []RelocateFileSnapshot
	FatalErr            error
}

type relocateLstatFS interface {
	Lstat(name string) (fs.FileInfo, error)
}

// CheckRelocateSourceReady evaluates Stage 2 source-directory readiness for t under checkMode.
func CheckRelocateSourceReady(
	ctx context.Context,
	rfs RelocateFS,
	t *task.Task,
	checkMode RelocateSourceCheck,
) (res SourceReadyResult, retErr error) {
	if ctx == nil || rfs == nil || t == nil {
		return SourceReadyResult{}, fmt.Errorf("%w: context, fs, and task are required", ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return SourceReadyResult{}, err
	}
	flavor := rfs.LocalPathFlavor()
	if !flavor.IsValid() {
		return SourceReadyResult{}, fmt.Errorf("%w: invalid fs path flavor", ErrInvalidArgument)
	}
	selected, err := relocateSelectedFiles(t, flavor)
	if err != nil {
		return SourceReadyResult{}, err
	}
	if len(selected) == 0 {
		return SourceReadyResult{Ready: false, Reason: "no_selected_files"}, nil
	}
	switch checkMode {
	case RelocateSourceCheckAlways:
		return SourceReadyResult{Ready: true, Reason: "always"}, nil
	case RelocateSourceCheckAnyMissing, RelocateSourceCheckAllMissing:
		return checkSourceFilesMissing(ctx, rfs, t, selected, checkMode)
	case RelocateSourceCheckInvalid:
		return SourceReadyResult{}, fmt.Errorf("%w: invalid source_check mode", ErrInvalidArgument)
	default:
		return SourceReadyResult{}, fmt.Errorf("%w: unsupported source_check mode %v", ErrInvalidArgument, checkMode)
	}
}

func checkSourceFilesMissing(
	ctx context.Context,
	rfs RelocateFS,
	t *task.Task,
	selected []task.TaskFile,
	checkMode RelocateSourceCheck,
) (res SourceReadyResult, retErr error) {
	allRel := selectedFileRelPaths(selected)
	if t.State == task.StateError && t.ErrorKind == task.ErrorNotFound {
		return SourceReadyResult{Ready: true, MissingFiles: allRel, Reason: "task_error_not_found"}, nil
	}
	if !t.TargetDir.IsValid() || t.TargetDir.Flavor() != rfs.LocalPathFlavor() {
		return SourceReadyResult{}, fmt.Errorf("%w: task target dir is invalid or mismatches host flavor", ErrInvalidArgument)
	}
	rofs, closer, err := rfs.OpenReadOnlyFS(t.TargetDir)
	if err != nil {
		if ctx.Err() != nil {
			return SourceReadyResult{}, ctx.Err()
		}
		if kind, ok := classifyRelocateMissingOrNonRegularErr(err); ok {
			return SourceReadyResult{Ready: true, MissingFiles: allRel, Reason: "source_dir_" + kind}, nil
		}
		return SourceReadyResult{}, err
	}
	defer func() {
		if cerr := closer.Close(); cerr != nil && retErr == nil {
			retErr = cerr
		}
	}()

	var missing []string
	for _, sf := range selected {
		if err := ctx.Err(); err != nil {
			return SourceReadyResult{}, err
		}
		rel := sf.RelPath.SlashPath()
		fi, lerr := relocateLstatNoFollow(rofs, ".", rel)
		if lerr != nil {
			if _, ok := classifyRelocateMissingOrNonRegularErr(lerr); ok {
				missing = append(missing, rel)
				continue
			}
			return SourceReadyResult{}, lerr
		}
		if !fi.Mode().IsRegular() {
			missing = append(missing, rel)
		}
	}
	ready := false
	switch checkMode {
	case RelocateSourceCheckAnyMissing:
		ready = len(missing) > 0
	case RelocateSourceCheckAllMissing:
		ready = len(missing) == len(selected)
	case RelocateSourceCheckAlways, RelocateSourceCheckInvalid:
		ready = false
	}
	if !ready {
		return SourceReadyResult{Ready: false, MissingFiles: missing, Reason: "source_present"}, nil
	}
	return SourceReadyResult{Ready: true, MissingFiles: missing, Reason: checkMode.String()}, nil
}

// VerifyRelocateCandidate executes Stage 4 boundary checks, no-follow Lstat size verification,
// and cryptographic BT piece SHA-1 validation for candDir.
func VerifyRelocateCandidate(
	ctx context.Context,
	rfs RelocateFS,
	t *task.Task,
	candDir string,
	verifyMode RelocateVerifyMode,
	sourcePrefixes []string,
	allowedRoots []string,
) (res CandidateVerifyResult) {
	if ctx == nil || rfs == nil || t == nil {
		return CandidateVerifyResult{FailureReason: "invalid_arguments", FatalErr: fmt.Errorf("%w: context, fs, and task are required", ErrInvalidArgument)}
	}
	if err := ctx.Err(); err != nil {
		return CandidateVerifyResult{FailureReason: "context_canceled", FatalErr: err}
	}
	if !verifyMode.IsValid() {
		return CandidateVerifyResult{FailureReason: "invalid_verify_mode", FatalErr: fmt.Errorf("%w: invalid verify_mode %v", ErrInvalidArgument, verifyMode)}
	}
	flavor := rfs.LocalPathFlavor()
	if !flavor.IsValid() {
		return CandidateVerifyResult{FailureReason: "invalid_flavor", FatalErr: fmt.Errorf("%w: invalid fs path flavor", ErrInvalidArgument)}
	}
	selected, err := relocateSelectedFiles(t, flavor)
	if err != nil {
		return CandidateVerifyResult{FailureReason: "invalid_task_files", FatalErr: err}
	}
	if len(selected) == 0 {
		return CandidateVerifyResult{FailureReason: "no_selected_files"}
	}
	candLocalDir, reason := checkRelocateCandidateBoundaries(candDir, flavor, t.TargetDir, sourcePrefixes, allowedRoots)
	if reason != "" {
		return CandidateVerifyResult{FailureReason: reason}
	}
	rofs, closer, err := rfs.OpenReadOnlyFS(candLocalDir)
	if err != nil {
		if ctx.Err() != nil {
			return CandidateVerifyResult{FailureReason: "context_canceled", FatalErr: ctx.Err()}
		}
		if kind, nonFatal := classifyRelocateCandidateFSErr(err); nonFatal {
			return CandidateVerifyResult{FailureReason: kind}
		}
		return CandidateVerifyResult{FailureReason: "fs_open_error", FatalErr: err}
	}
	defer func() {
		if cerr := closer.Close(); cerr != nil && res.FatalErr == nil {
			res.Matched = false
			res.FailureReason = "fs_close_error"
			res.FatalErr = cerr
		}
	}()
	return verifyRelocateCandidateInOpenFS(ctx, rfs, rofs, ".", candLocalDir, t, selected, verifyMode)
}

func verifyRelocateCandidateInOpenFS(
	ctx context.Context,
	rfs RelocateFS,
	rofs fs.FS,
	baseRel string,
	candLocalDir pathalg.LocalDir,
	t *task.Task,
	selected []task.TaskFile,
	verifyMode RelocateVerifyMode,
) CandidateVerifyResult {
	snaps, failReason, failedFile, fatalErr := verifyCandidateMetadataInFS(ctx, rofs, baseRel, selected)
	if fatalErr != nil || failReason != "" {
		return CandidateVerifyResult{FailureReason: failReason, FailedFile: failedFile, FatalErr: fatalErr}
	}
	effMode, failReason, failedFile, fatalErr := verifyCandidateContent(ctx, rfs, t, candLocalDir, verifyMode)
	if fatalErr != nil || failReason != "" {
		return CandidateVerifyResult{
			EffectiveVerifyMode: effMode,
			FailureReason:       failReason,
			FailedFile:          failedFile,
			FatalErr:            fatalErr,
		}
	}
	return CandidateVerifyResult{
		Matched:             true,
		EffectiveVerifyMode: effMode,
		FileSnapshots:       snaps,
	}
}

func checkRelocateCandidateBoundaries(
	candDir string,
	flavor pathalg.LocalPathFlavor,
	taskDir pathalg.LocalDir,
	sourcePrefixes []string,
	allowedRoots []string,
) (pathalg.LocalDir, string) {
	var zero pathalg.LocalDir
	candLocal, err := ParseRelocateLocalDir(candDir, flavor)
	if err != nil {
		return zero, "invalid_candidate_dir"
	}
	cleanCand := relocateLocalDirSlash(candLocal)
	if taskDir.IsValid() && SameRelocateLocalDir(cleanCand, relocateLocalDirSlash(taskDir)) {
		return zero, "same_as_task_dir"
	}
	if len(sourcePrefixes) > 0 && WithinRelocatePrefixes(cleanCand, sourcePrefixes) {
		return zero, "within_source_prefixes"
	}
	if len(allowedRoots) == 0 || !WithinRelocatePrefixes(cleanCand, allowedRoots) {
		return zero, "outside_allowed_roots"
	}
	return candLocal, ""
}

func verifyCandidateMetadataInFS(
	ctx context.Context,
	rofs fs.FS,
	baseRel string,
	selected []task.TaskFile,
) ([]RelocateFileSnapshot, string, string, error) {
	snaps := make([]RelocateFileSnapshot, 0, len(selected))
	for _, sf := range selected {
		if err := ctx.Err(); err != nil {
			return nil, "context_canceled", "", err
		}
		rel := sf.RelPath.SlashPath()
		fi, err := relocateLstatNoFollow(rofs, baseRel, rel)
		if err != nil {
			if kind, nonFatal := classifyRelocateCandidateFSErr(err); nonFatal {
				return nil, kind, rel, nil
			}
			return nil, "fs_lstat_error", rel, err
		}
		if !fi.Mode().IsRegular() {
			return nil, "not_regular_file", rel, nil
		}
		if fi.Size() != sf.Length {
			return nil, "size_mismatch", rel, nil
		}
		snaps = append(snaps, RelocateFileSnapshot{
			RelPath: rel,
			Size:    fi.Size(),
			ModTime: fi.ModTime().UTC(),
		})
	}
	return snaps, "", "", nil
}

func verifyCandidateContent(
	ctx context.Context,
	rfs RelocateFS,
	t *task.Task,
	candLocalDir pathalg.LocalDir,
	verifyMode RelocateVerifyMode,
) (RelocateVerifyMode, string, string, error) {
	switch verifyMode {
	case RelocateVerifyModeSize:
		return RelocateVerifyModeSize, "", "", nil
	case RelocateVerifyModeAuto, RelocateVerifyModeQuickHash, RelocateVerifyModeFullHash:
		plan, err := buildBTPiecePlan(t, verifyMode)
		if err != nil {
			if verifyMode == RelocateVerifyModeAuto {
				return RelocateVerifyModeSize, "", "", nil
			}
			return verifyMode, "no_verifiable_bt_pieces", "", nil
		}
		effMode := verifyMode
		if verifyMode == RelocateVerifyModeAuto {
			effMode = RelocateVerifyModeQuickHash
		}
		reason, failedFile, fatalErr := verifyBTPiecePlan(ctx, rfs, t, candLocalDir, plan)
		return effMode, reason, failedFile, fatalErr
	case RelocateVerifyModeInvalid:
		return RelocateVerifyModeInvalid, "invalid_verify_mode", "", fmt.Errorf("%w: invalid verify_mode", ErrInvalidArgument)
	default:
		return RelocateVerifyModeInvalid, "invalid_verify_mode", "", fmt.Errorf("%w: unsupported verify_mode %v", ErrInvalidArgument, verifyMode)
	}
}

func relocateLstatNoFollow(rofs fs.FS, baseRel, fileRel string) (fs.FileInfo, error) {
	lf, ok := rofs.(relocateLstatFS)
	if !ok {
		return nil, fmt.Errorf("%w: filesystem reader does not support no-follow lstat", ErrUnsupportedFile)
	}
	if !fs.ValidPath(baseRel) || !fs.ValidPath(fileRel) || fileRel == "." {
		return nil, fmt.Errorf("%w: invalid relative path", fs.ErrInvalid)
	}
	rel := path.Join(baseRel, fileRel)
	if !fs.ValidPath(rel) || rel == "." {
		return nil, fmt.Errorf("%w: invalid relative path", fs.ErrInvalid)
	}
	segs := strings.Split(rel, "/")
	var cur string
	var fi fs.FileInfo
	for i, seg := range segs {
		if i == 0 {
			cur = seg
		} else {
			cur += "/" + seg
		}
		var err error
		fi, err = lf.Lstat(cur)
		if err != nil {
			return nil, err
		}
		mode := fi.Mode()
		if mode&fs.ModeSymlink != 0 || (!fi.IsDir() && mode&fs.ModeIrregular != 0) {
			return nil, fmt.Errorf("%w: %q is a symlink or reparse surrogate", ports.ErrPathEscape, cur)
		}
		if i < len(segs)-1 && !fi.IsDir() {
			return nil, fmt.Errorf("%w: %q is not a directory", ports.ErrInvalidArgument, cur)
		}
	}
	return fi, nil
}

func relocateSelectedFiles(t *task.Task, flavor pathalg.LocalPathFlavor) ([]task.TaskFile, error) {
	if t == nil {
		return nil, fmt.Errorf("%w: nil task", ErrInvalidArgument)
	}
	var out []task.TaskFile
	for _, f := range t.Files {
		if !f.Selected {
			continue
		}
		if !f.RelPath.IsValid() || f.RelPath.Flavor() != flavor {
			return nil, fmt.Errorf("%w: selected file %d has invalid path or flavor mismatch", ErrInvalidArgument, f.Index)
		}
		rel := f.RelPath.SlashPath()
		if !fs.ValidPath(rel) || rel == "." {
			return nil, fmt.Errorf("%w: selected file %d has invalid relative path", ErrInvalidArgument, f.Index)
		}
		if f.Length < 0 {
			return nil, fmt.Errorf("%w: selected file %d has unknown length", ErrInvalidArgument, f.Index)
		}
		out = append(out, f)
	}
	return out, nil
}

func selectedFileRelPaths(selected []task.TaskFile) []string {
	out := make([]string, len(selected))
	for i, f := range selected {
		out[i] = f.RelPath.SlashPath()
	}
	return out
}

func classifyRelocateMissingOrNonRegularErr(err error) (string, bool) {
	if err == nil || errors.Is(err, ErrUnsupportedFile) || errors.Is(err, fs.ErrPermission) {
		return "", false
	}
	if errors.Is(err, ports.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		return "not_found", true
	}
	if errors.Is(err, ports.ErrPathEscape) {
		return "symlink_or_escape", true
	}
	if errors.Is(err, ports.ErrInvalidArgument) || errors.Is(err, fs.ErrInvalid) {
		return "not_a_directory", true
	}
	return classifyRelocateFSErrMessage(err.Error(), false)
}

func classifyRelocateCandidateFSErr(err error) (string, bool) {
	if err == nil || errors.Is(err, ErrUnsupportedFile) {
		return "", false
	}
	if errors.Is(err, fs.ErrPermission) {
		return "permission_denied", true
	}
	if kind, ok := classifyRelocateMissingOrNonRegularErr(err); ok {
		return kind, true
	}
	return classifyRelocateFSErrMessage(err.Error(), true)
}

func classifyRelocateFSErrMessage(raw string, includePermission bool) (string, bool) {
	msg := strings.ToLower(raw)
	switch {
	case strings.Contains(msg, "not a directory"), strings.Contains(msg, "directory name is invalid"):
		return "not_a_directory", true
	case strings.Contains(msg, "too many levels of symbolic links"), strings.Contains(msg, "too many links"), strings.Contains(msg, "eloop"):
		return "symlink_loop", true
	case strings.Contains(msg, "escapes from parent"):
		return "symlink_or_escape", true
	case includePermission && (strings.Contains(msg, "permission denied") || strings.Contains(msg, "access is denied")):
		return "permission_denied", true
	default:
		return "", false
	}
}
