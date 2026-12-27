package scheduler

import (
	"context"
	"fmt"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

func extractFilePriorities(files []task.TaskFile) []int {
	if len(files) == 0 {
		return nil
	}
	out := make([]int, len(files))
	for i, f := range files {
		out[i] = f.Priority
	}
	return out
}

func shouldFlushFilePriorities(entry *taskEntry) bool {
	return entry.task.Protocol == task.ProtocolBitTorrent &&
		len(entry.task.Files) > 0 &&
		entry.task.State != task.StateSeeding &&
		entry.task.State != task.StateFinalizing &&
		entry.task.State != task.StateVerifying &&
		!entry.task.State.IsTerminal()
}

func preserveExistingFilePriorities(files, existing []task.TaskFile) {
	for i := range files {
		if i < len(existing) && existing[i].Index == files[i].Index && files[i].Priority == 0 {
			files[i].Priority = existing[i].Priority
		}
	}
}

func (s *Scheduler) handleSetFilePriorities(ctx context.Context, gid task.GID, priorities map[int]int) error {
	if s.shuttingDown {
		return ErrSchedulerClosed
	}
	entry, err := s.lookupOrLoadEntry(ctx, gid)
	if err != nil {
		return err
	}
	if _, deleting := s.pendingFileDeletes[entry.task.ID]; deleting {
		return fmt.Errorf("%w: task %s is pending file deletion", ErrIllegalState, entry.task.GID)
	}
	if err := s.rejectIfPendingFileMove(entry.task.ID, entry.task.GID); err != nil {
		return err
	}
	switch entry.task.State {
	case task.StateFinalizing:
		return fmt.Errorf("%w: cannot change file priorities while finalizing", ErrNotInterruptible)
	case task.StateCompleted, task.StateRemoved, task.StateSeeding, task.StateVerifying:
		return fmt.Errorf("%w: cannot change file priorities in state %s", ErrIllegalState, entry.task.State)
	case task.StatePending, task.StateResolving, task.StateActive, task.StatePaused, task.StateError:
	default:
		return fmt.Errorf("%w: cannot change file priorities in state %s", ErrIllegalState, entry.task.State)
	}
	if len(entry.task.Files) == 0 {
		return fmt.Errorf("%w: task %s has no resolved files", ErrIllegalState, entry.task.GID)
	}
	if entry.task.Protocol != task.ProtocolBitTorrent {
		return fmt.Errorf("%w: file priorities are only supported for BitTorrent tasks", ErrInvalidOption)
	}

	candidate := entry.task.Clone()
	var metaPtr *task.TorrentMeta
	if len(candidate.MetaBlob) > 0 {
		if parsed, parseErr := task.ParseTorrentMeta(candidate.MetaBlob); parseErr == nil {
			metaPtr = &parsed
		}
	}
	updatedFiles, err := task.ApplyTaskFilePriorities(candidate.Files, metaPtr, priorities)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidOption, err)
	}
	candidate.Files = updatedFiles
	candidate.UpdatedAt = s.cfg.clock.Now()

	eff, err := s.resolveTaskOptions(&candidate)
	if err != nil {
		return err
	}
	nextPrios := extractFilePriorities(updatedFiles)
	if entry.session != nil {
		prevEff, prevErr := s.resolveTaskOptions(&entry.task)
		prevPrios := extractFilePriorities(entry.task.Files)
		if err := entry.session.UpdateOptions(ports.SessionUpdate{
			Options:        eff,
			FilePriorities: algebraic.Some(nextPrios),
		}); err != nil {
			return mapSessionUpdateErr(err)
		}
		if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
			rollbackEff := prevEff
			if prevErr != nil {
				rollbackEff = eff
			}
			_ = entry.session.UpdateOptions(ports.SessionUpdate{
				Options:        rollbackEff,
				FilePriorities: algebraic.Some(prevPrios),
			})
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
