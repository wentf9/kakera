package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func (s *Scheduler) handlePatchOptions(ctx context.Context, id task.TaskID, patch option.TaskOptionsPatch) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	if err := patch.Validate(); err != nil {
		return mapOptionErr(err)
	}
	entry, err := s.lookupOrLoadEntry(ctx, id)
	if err != nil {
		return err
	}
	if _, deleting := s.pendingFileDeletes[entry.task.ID]; deleting {
		return fmt.Errorf("%w: task %s is pending file deletion", ErrIllegalState, entry.task.ID)
	}
	if err := s.rejectIfPendingFileMove(entry.task.ID); err != nil {
		return err
	}
	if err := validatePatchOptionsState(entry.task.State, patch); err != nil {
		return err
	}
	if patch.Checksum.IsSet() && len(entry.task.Files) > 1 && entry.task.Protocol != task.ProtocolBitTorrent {
		return fmt.Errorf("%w: single-file checksum is not supported for multi-file tasks", ErrInvalidOption)
	}

	merged := entry.task.Options.ApplyPatch(patch)
	if err := merged.Validate(); err != nil {
		return mapOptionErr(err)
	}
	eff, err := s.resolveOptionsForTaskLayers(merged, entry.task.Category, entry.task.URIs)
	if err != nil {
		return err
	}
	targetDir, tempDir, err := s.resolveTaskDirs(eff)
	if err != nil {
		return err
	}
	if outRaw, ok := eff.Out.Get(); ok {
		if err := s.validateOutputPath(outRaw); err != nil {
			return err
		}
	}

	candidate := entry.task.Clone()
	candidate.Options = merged
	if !isActiveReportState(entry.task.State) {
		if err := s.applyNonActiveOptionPaths(entry, &candidate, patch, targetDir, tempDir, eff.SelectFile); err != nil {
			return err
		}
	}
	if len(candidate.Files) > 0 {
		if sel, hasSel := patch.SelectFile.Get(); hasSel {
			updatedFiles, selErr := applyCandidateSelectFile(&candidate, sel)
			if selErr != nil {
				return selErr
			}
			candidate.Files = updatedFiles
		} else if patch.SelectFile.IsClear() {
			candidate.Files = clearCandidateSelectFile(&candidate)
		}
	}
	candidate.UpdatedAt = s.cfg.clock.Now()

	return s.commitTaskOptionChange(ctx, entry, candidate, eff)
}

func (s *Scheduler) applyNonActiveOptionPaths(
	entry *taskEntry,
	candidate *task.Task,
	patch option.TaskOptionsPatch,
	targetDir pathalg.LocalDir,
	tempDir algebraic.Option[pathalg.LocalDir],
	selectFile algebraic.Option[option.FileSelection],
) error {
	preserveDirs := hasAnyTaskProgress(&entry.task) || entry.task.CompletedAt.IsSome() ||
		entry.hasLiveWorker() || s.isTaskDraining(entry.task.ID)
	if !patch.Dir.IsUnset() || !preserveDirs {
		candidate.TargetDir = targetDir
	}
	if !patch.TempDir.IsUnset() || !preserveDirs {
		candidate.TempDir = tempDir
	}
	if len(candidate.Files) == 1 {
		if outVal, hasOut := patch.Out.Get(); hasOut {
			if err := s.applyCandidateOutOverride(candidate, outVal, selectFile); err != nil {
				return err
			}
		} else if patch.Out.IsClear() {
			if err := s.applyCandidateOutOverride(candidate, "", selectFile); err != nil {
				return err
			}
		}
	}
	return nil
}

func validatePatchOptionsState(state task.TaskStateKind, patch option.TaskOptionsPatch) error {
	if state == task.StateFinalizing {
		return fmt.Errorf("%w: cannot change options while finalizing", ErrNotInterruptible)
	}
	if state == task.StateCompleted || state == task.StateRemoved {
		return fmt.Errorf("%w: cannot change options in state %s", ErrIllegalState, state)
	}
	if isActiveReportState(state) && (!patch.Dir.IsUnset() || !patch.Out.IsUnset() || !patch.TempDir.IsUnset()) {
		return fmt.Errorf("%w: cannot change path options while task is %s", ErrIllegalState, state)
	}
	if !patch.SelectFile.IsUnset() && (state == task.StateSeeding || state == task.StateVerifying) {
		return fmt.Errorf("%w: cannot change select-file while %s", ErrIllegalState, state)
	}
	return nil
}

func hasPartialTaskData(t *task.Task) bool {
	if len(t.Files) > 0 && t.Files[0].CompletedLength > 0 {
		return true
	}
	return t.Progress.CompletedLength > 0 || !t.Progress.Segments.IsEmpty()
}

func (s *Scheduler) applyCandidateOutOverride(
	candidate *task.Task,
	rawOut string,
	sel algebraic.Option[option.FileSelection],
) error {
	var btMeta task.TorrentMeta
	isBT := candidate.Protocol == task.ProtocolBitTorrent
	if isBT {
		if len(candidate.MetaBlob) == 0 {
			return nil
		}
		parsed, err := task.ParseTorrentMeta(candidate.MetaBlob)
		if err != nil || parsed.Mode != "single" {
			return nil
		}
		btMeta = parsed
	}
	if hasPartialTaskData(candidate) {
		return fmt.Errorf("%w: cannot change out after partial data exists", ErrIllegalState)
	}
	outVal := strings.TrimSpace(rawOut)
	if outVal == "" {
		if !isBT {
			return nil
		}
		rebuilt, err := task.BuildTorrentTaskFiles(btMeta, sel, algebraic.None[string](), s.cfg.partSuffix, s.cfg.flavor)
		if err != nil {
			if errors.Is(err, option.ErrInvalidFileSelection) || errors.Is(err, task.ErrInvalidTorrent) {
				return mapOptionErr(err)
			}
			return mapPathErr(err)
		}
		if len(rebuilt) == 1 {
			candidate.Files[0].RelPath = rebuilt[0].RelPath
		}
		return nil
	}
	dest, err := pathalg.ParseLocalRootedDestFor(outVal, s.cfg.flavor)
	if err != nil {
		return mapPathErr(err)
	}
	if _, err := dest.WithSuffix(s.cfg.partSuffix); err != nil {
		return mapPathErr(err)
	}
	candidate.Files[0].RelPath = dest
	return nil
}

func applyCandidateSelectFile(candidate *task.Task, sel option.FileSelection) ([]task.TaskFile, error) {
	var metaPtr *task.TorrentMeta
	if len(candidate.MetaBlob) > 0 {
		if parsed, err := task.ParseTorrentMeta(candidate.MetaBlob); err == nil {
			metaPtr = &parsed
		}
	}
	updated, err := task.ApplyTorrentFileSelection(candidate.Files, metaPtr, sel)
	if err != nil {
		return nil, mapOptionErr(err)
	}
	return updated, nil
}

func clearCandidateSelectFile(candidate *task.Task) []task.TaskFile {
	var metaPtr *task.TorrentMeta
	if len(candidate.MetaBlob) > 0 {
		if parsed, err := task.ParseTorrentMeta(candidate.MetaBlob); err == nil {
			metaPtr = &parsed
		}
	}
	updated := slices.Clone(candidate.Files)
	for i := range updated {
		isPadding := metaPtr != nil && i < len(metaPtr.Files) && metaPtr.Files[i].Padding
		updated[i].Selected = !isPadding
	}
	return updated
}

func (s *Scheduler) commitTaskOptionChange(
	ctx context.Context,
	entry *taskEntry,
	candidate task.Task,
	eff option.EffectiveTaskOptions,
) error {
	if entry.session != nil {
		prevEff, prevErr := s.resolveTaskOptions(&entry.task)
		if err := entry.session.UpdateOptions(ports.SessionUpdate{Options: eff}); err != nil {
			return mapSessionUpdateErr(err)
		}
		if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
			if prevErr == nil {
				_ = entry.session.UpdateOptions(ports.SessionUpdate{Options: prevEff})
			}
			return mapRepoErr(err)
		}
		entry.task = candidate
		return nil
	}

	if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
		return mapRepoErr(err)
	}
	entry.task = candidate
	if entry.activeSessionGen != 0 {
		entry.pendingOptsUpdate = true
	}
	return nil
}

func (s *Scheduler) pushGlobalOptionsToActiveSessions() {
	var running []*taskEntry
	for _, e := range s.tasks {
		if e.session != nil {
			running = append(running, e)
		} else if e.activeSessionGen != 0 {
			e.pendingOptsUpdate = true
		}
	}
	slices.SortFunc(running, func(a, b *taskEntry) int {
		return cmp.Compare(a.task.ID, b.task.ID)
	})
	for _, e := range running {
		if eff, err := s.resolveTaskOptions(&e.task); err == nil {
			_ = e.session.UpdateOptions(ports.SessionUpdate{Options: eff})
		}
	}
}

func attachGlobalDownloadLimiterToEngines(engines []ports.ProtocolEngine, lim ports.RateLimiter) error {
	for _, eng := range engines {
		aware, ok := eng.(ports.GlobalDownloadLimiterAwareEngine)
		if !ok {
			continue
		}
		if err := aware.SetGlobalDownloadLimiter(lim); err != nil {
			return err
		}
	}
	return nil
}

func (s *Scheduler) applyGlobalUploadLimit(bps int64) error {
	return applyGlobalUploadLimitToEngines(s.cfg.engines, bps)
}

func applyGlobalUploadLimitToEngines(engines []ports.ProtocolEngine, bps int64) error {
	for _, eng := range engines {
		aware, ok := eng.(ports.GlobalUploadLimitAwareEngine)
		if !ok {
			continue
		}
		if err := aware.SetGlobalUploadLimit(bps); err != nil {
			return err
		}
	}
	return nil
}

func applyGlobalUploadLimitAtomic(engines []ports.ProtocolEngine, nextBps, prevBps int64) error {
	var applied []ports.GlobalUploadLimitAwareEngine
	for _, eng := range engines {
		aware, ok := eng.(ports.GlobalUploadLimitAwareEngine)
		if !ok {
			continue
		}
		if err := aware.SetGlobalUploadLimit(nextBps); err != nil {
			for i := len(applied) - 1; i >= 0; i-- {
				_ = applied[i].SetGlobalUploadLimit(prevBps)
			}
			return err
		}
		applied = append(applied, aware)
	}
	return nil
}

func mapSessionUpdateErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, ErrInvalidOption),
		errors.Is(err, ErrIllegalState),
		errors.Is(err, ErrNotInterruptible),
		errors.Is(err, ErrInvalidPath),
		errors.Is(err, ErrInvalidURI),
		errors.Is(err, ErrSchedulerClosed):
		return err
	case errors.Is(err, ports.ErrInvalidArgument), isOptionDomainErr(err):
		return fmt.Errorf("%w: %w", ErrInvalidOption, err)
	case errors.Is(err, ports.ErrPathEscape), errors.Is(err, ports.ErrFlavorMismatch):
		return fmt.Errorf("%w: %w", ErrInvalidPath, err)
	case errors.Is(err, fsm.ErrNotInterruptible):
		return fmt.Errorf("%w: %w", ErrNotInterruptible, err)
	case errors.Is(err, fsm.ErrIllegalTransition),
		errors.Is(err, fsm.ErrAlreadyPaused),
		errors.Is(err, fsm.ErrTerminalState),
		errors.Is(err, fsm.ErrInvalidState):
		return fmt.Errorf("%w: %w", ErrIllegalState, err)
	default:
		return err
	}
}

func equalOptionalLocalDir(a, b algebraic.Option[pathalg.LocalDir]) bool {
	ad, aok := a.Get()
	bd, bok := b.Get()
	return aok == bok && (!aok || ad.Equal(bd))
}
