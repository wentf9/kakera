package scheduler

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/task"
)

const maxTaskDisplayNameBytes = 512

type ctrlRenameTask struct {
	ctx   context.Context
	gid   task.GID
	name  string
	reply chan taskResult
}

func (ctrlRenameTask) isSchedCtrl() {}

func (s *Scheduler) RenameTask(ctx context.Context, gid task.GID, name string) (*task.Task, error) {
	if err := s.checkOpen(ctx); err != nil {
		return nil, err
	}
	if !gid.IsValid() {
		return nil, fmt.Errorf("%w: invalid gid", ErrNotFound)
	}
	trimmed, err := validateTaskDisplayName(name)
	if err != nil {
		return nil, err
	}
	res, err := sendCtrlVal(ctx, s, func(reply chan taskResult) schedCtrl {
		return ctrlRenameTask{ctx: ctx, gid: gid, name: trimmed, reply: reply}
	})
	return res.task, firstErr(err, res.err)
}

func validateTaskDisplayName(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fmt.Errorf("%w: task name must be valid UTF-8", ErrInvalidOption)
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: task name contains control character", ErrInvalidOption)
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > maxTaskDisplayNameBytes {
		return "", fmt.Errorf("%w: task name must be 1..%d bytes", ErrInvalidOption, maxTaskDisplayNameBytes)
	}
	return trimmed, nil
}

func (s *Scheduler) handleRenameTask(ctx context.Context, gid task.GID, name string) (*task.Task, error) {
	if s.shuttingDown {
		return nil, ErrSchedulerClosed
	}
	entry, err := s.lookupOrLoadEntry(ctx, gid)
	if err != nil {
		return nil, err
	}
	if entry.task.State == task.StateFinalizing {
		return nil, fmt.Errorf("%w: cannot rename task while finalizing", ErrNotInterruptible)
	}
	if entry.task.State == task.StateRemoved {
		return nil, fmt.Errorf("%w: cannot rename removed task %s", ErrIllegalState, gid)
	}
	if _, deleting := s.pendingFileDeletes[entry.task.ID]; deleting {
		return nil, fmt.Errorf("%w: task %s is pending file deletion", ErrIllegalState, entry.task.GID)
	}
	if err := s.rejectIfPendingFileMove(entry.task.ID, entry.task.GID); err != nil {
		return nil, err
	}
	candidate := entry.task.Clone()
	candidate.Name = name
	candidate.UpdatedAt = s.cfg.clock.Now()
	if err := s.cfg.repo.UpdateTask(ctx, &candidate); err != nil {
		return nil, mapRepoErr(err)
	}
	if cur, ok := s.tasks[entry.task.ID]; ok && cur == entry {
		entry.task = candidate
	}
	cp := candidate.Clone()
	return &cp, nil
}
