package tui

import (
	"fmt"
	"maps"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/wentf9/kakera/internal/entry/cli"
)

//kakera:failclosed
type batchActionKind uint8

const (
	batchActionInvalid batchActionKind = iota
	batchActionPause
	batchActionResume
	batchActionRecheck
	batchActionDelete
	batchActionDeleteFiles
	batchActionPurge
)

func (k batchActionKind) IsValid() bool {
	switch k {
	case batchActionPause, batchActionResume, batchActionRecheck,
		batchActionDelete, batchActionDeleteFiles, batchActionPurge:
		return true
	case batchActionInvalid:
		return false
	default:
		return false
	}
}

func (k batchActionKind) String() string {
	switch k {
	case batchActionPause:
		return "pause"
	case batchActionResume:
		return "resume"
	case batchActionRecheck:
		return "recheck"
	case batchActionDelete:
		return "delete"
	case batchActionDeleteFiles:
		return "delete_files"
	case batchActionPurge:
		return "purge"
	case batchActionInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

func (k batchActionKind) Verb() string {
	switch k {
	case batchActionPause:
		return "pause"
	case batchActionResume:
		return "resume"
	case batchActionRecheck:
		return "recheck"
	case batchActionDelete:
		return "delete"
	case batchActionDeleteFiles:
		return "delete with files"
	case batchActionPurge:
		return "purge"
	case batchActionInvalid:
		return ""
	default:
		return ""
	}
}

func (k batchActionKind) PastTense() string {
	switch k {
	case batchActionPause:
		return "Paused"
	case batchActionResume:
		return "Resumed"
	case batchActionRecheck:
		return "Rechecking"
	case batchActionDelete:
		return "Deleted"
	case batchActionDeleteFiles:
		return "Deleted (files)"
	case batchActionPurge:
		return "Purged"
	case batchActionInvalid:
		return ""
	default:
		return ""
	}
}

type batchTarget struct {
	GID   string
	State string
}

type batchFailure struct {
	GID string
	Err string
}

type pendingConfirm struct {
	kind             batchActionKind
	targets          []batchTarget
	skipped          int
	singleDisplayGID string
}

func isTaskEligibleForBatch(kind batchActionKind, state string) bool {
	s := strings.ToLower(strings.TrimSpace(state))
	switch kind {
	case batchActionPause:
		return s == "pending" || s == "resolving" || s == "active" || s == "verifying" || s == "seeding"
	case batchActionResume:
		return s == "paused" || s == "error"
	case batchActionRecheck:
		return s == "completed" || s == "error" || s == "paused"
	case batchActionDelete, batchActionDeleteFiles:
		return s != "finalizing"
	case batchActionPurge:
		return s == "completed" || s == "error" || s == "removed"
	case batchActionInvalid:
		return false
	default:
		return false
	}
}

func (m Model) isMarked(gid string) bool {
	if gid == "" || len(m.markedGIDs) == 0 {
		return false
	}
	_, ok := m.markedGIDs[gid]
	return ok
}

func (m Model) markedCount() int {
	return len(m.markedGIDs)
}

func (m *Model) toggleMarkSelected() {
	selected, ok := m.selectedTask()
	if !ok || selected.GID == "" {
		return
	}
	next := maps.Clone(m.markedGIDs)
	if next == nil {
		next = make(map[string]struct{}, 1)
	}
	if _, exists := next[selected.GID]; exists {
		delete(next, selected.GID)
	} else {
		next[selected.GID] = struct{}{}
	}
	if len(next) == 0 {
		m.markedGIDs = nil
		return
	}
	m.markedGIDs = next
}

func (m *Model) toggleMarkAllVisible() {
	if len(m.tasks) == 0 {
		return
	}
	allMarked := true
	for _, t := range m.tasks {
		if t.GID != "" && !m.isMarked(t.GID) {
			allMarked = false
			break
		}
	}
	if allMarked {
		m.clearMarks()
		return
	}
	next := make(map[string]struct{}, len(m.tasks))
	for _, t := range m.tasks {
		if t.GID != "" {
			next[t.GID] = struct{}{}
		}
	}
	if len(next) == 0 {
		m.markedGIDs = nil
		return
	}
	m.markedGIDs = next
}

func (m *Model) clearMarks() {
	m.markedGIDs = nil
}

func (m *Model) pruneMarksToVisible() {
	if len(m.markedGIDs) == 0 {
		return
	}
	next := make(map[string]struct{}, min(len(m.markedGIDs), len(m.tasks)))
	for _, t := range m.tasks {
		if _, ok := m.markedGIDs[t.GID]; ok {
			next[t.GID] = struct{}{}
		}
	}
	if len(next) == 0 {
		m.markedGIDs = nil
		return
	}
	m.markedGIDs = next
}

func (m *Model) removeMarkedGIDs(gids []string) {
	if len(m.markedGIDs) == 0 || len(gids) == 0 {
		return
	}
	next := maps.Clone(m.markedGIDs)
	for _, gid := range gids {
		delete(next, gid)
	}
	if len(next) == 0 {
		m.markedGIDs = nil
		return
	}
	m.markedGIDs = next
}

func (m Model) orderedMarkedTasks() []cli.TaskDTO {
	if len(m.markedGIDs) == 0 || len(m.tasks) == 0 {
		return nil
	}
	out := make([]cli.TaskDTO, 0, min(len(m.markedGIDs), len(m.tasks)))
	for _, t := range m.tasks {
		if _, ok := m.markedGIDs[t.GID]; ok {
			out = append(out, t)
		}
	}
	return out
}

func filterBatchTargets(marked []cli.TaskDTO, kind batchActionKind) ([]batchTarget, int) {
	targets := make([]batchTarget, 0, len(marked))
	skipped := 0
	for _, t := range marked {
		if isTaskEligibleForBatch(kind, t.State) {
			targets = append(targets, batchTarget{GID: t.GID, State: t.State})
		} else {
			skipped++
		}
	}
	return targets, skipped
}

func (m Model) triggerBatchOrSingleAction(kind batchActionKind) (tea.Model, tea.Cmd) {
	if m.markedCount() > 0 {
		return m.triggerBatchAction(kind)
	}
	return m.triggerSingleAction(kind)
}

func (m Model) triggerBatchAction(kind batchActionKind) (tea.Model, tea.Cmd) {
	marked := m.orderedMarkedTasks()
	if len(marked) == 0 {
		m.clearMarks()
		m.statusMsg = "No task selected"
		return m, nil
	}
	targets, skipped := filterBatchTargets(marked, kind)
	if len(targets) == 0 {
		m.errMsg = ""
		m.statusMsg = fmt.Sprintf("No marked tasks eligible to %s (%d skipped)", kind.Verb(), skipped)
		return m, nil
	}
	switch kind {
	case batchActionPause, batchActionResume, batchActionRecheck:
		m.errMsg = ""
		m.statusMsg = fmt.Sprintf("Applying %s to %d task(s)...", kind.Verb(), len(targets))
		return m, batchActionCmd(m.ctxFn, m.client, m.token, kind, targets, skipped)
	case batchActionDelete, batchActionDeleteFiles, batchActionPurge:
		m.mode = inputModeConfirmDelete
		m.confirm = pendingConfirm{
			kind:    kind,
			targets: targets,
			skipped: skipped,
		}
		m.errMsg = ""
		return m, nil
	case batchActionInvalid:
		return m, nil
	default:
		return m, nil
	}
}

func (m Model) triggerSingleAction(kind batchActionKind) (tea.Model, tea.Cmd) {
	selected, ok := m.selectedTask()
	if !ok {
		m.statusMsg = "No task selected"
		return m, nil
	}
	switch kind {
	case batchActionPause:
		return m, pauseTaskCmd(m.ctxFn, m.client, selected.GID)
	case batchActionResume:
		return m, resumeTaskCmd(m.ctxFn, m.client, selected.GID)
	case batchActionRecheck:
		return m, recheckTaskCmd(m.ctxFn, m.client, selected.GID)
	case batchActionDelete:
		return m, deleteTaskCmd(m.ctxFn, m.client, selected.GID)
	case batchActionDeleteFiles:
		m.mode = inputModeConfirmDelete
		m.confirm = pendingConfirm{
			kind:             batchActionDeleteFiles,
			targets:          []batchTarget{{GID: selected.GID, State: selected.State}},
			singleDisplayGID: selected.GID,
		}
		m.errMsg = ""
		return m, nil
	case batchActionPurge:
		if !isTaskEligibleForBatch(batchActionPurge, selected.State) {
			m.errMsg = ""
			m.statusMsg = fmt.Sprintf(
				"Cannot purge %s: state %q is not terminal (completed/error/removed)",
				cli.ShortGID(selected.GID),
				selected.State,
			)
			return m, nil
		}
		m.mode = inputModeConfirmDelete
		m.confirm = pendingConfirm{
			kind:             batchActionPurge,
			targets:          []batchTarget{{GID: selected.GID, State: selected.State}},
			singleDisplayGID: selected.GID,
		}
		m.errMsg = ""
		return m, nil
	case batchActionInvalid:
		return m, nil
	default:
		return m, nil
	}
}

func (m Model) executeSingleConfirm(confirm pendingConfirm) tea.Cmd {
	target := confirm.targets[0]
	isRemoved := strings.EqualFold(strings.TrimSpace(target.State), "removed")
	switch confirm.kind {
	case batchActionDeleteFiles:
		return deleteTaskWithOptionsCmd(m.ctxFn, m.client, target.GID, "Deleted (files)", cli.DeleteTaskOptions{
			DeleteFiles: true,
			Purge:       isRemoved,
		})
	case batchActionPurge:
		return deleteTaskWithOptionsCmd(m.ctxFn, m.client, target.GID, "Purged", cli.DeleteTaskOptions{
			Purge: true,
		})
	case batchActionDelete:
		return deleteTaskWithOptionsCmd(m.ctxFn, m.client, target.GID, "Deleted", cli.DeleteTaskOptions{
			Purge: isRemoved,
		})
	case batchActionPause, batchActionResume, batchActionRecheck, batchActionInvalid:
		return nil
	default:
		return nil
	}
}

func (m Model) handleBatchActionDone(msg batchActionDoneMsg) (Model, tea.Cmd) {
	m.removeMarkedGIDs(msg.succeeded)

	warningsText := formatRedactedWarnings(msg.warnings, m.token)
	succeededCount := len(msg.succeeded)
	failedCount := len(msg.failed)

	if failedCount == 0 {
		m.errMsg = ""
		m.statusMsg = formatBatchSuccessStatus(msg.kind, succeededCount, msg.skipped, warningsText)
		return m, m.refreshSnapshotCmd()
	}

	if succeededCount == 0 {
		m.statusMsg = ""
		m.errMsg = formatBatchFailureError(msg.kind, msg.failed, m.token)
		return m, nil
	}

	m.statusMsg = formatBatchPartialStatus(msg.kind, succeededCount, failedCount, msg.skipped, msg.failed, warningsText, m.token)
	m.errMsg = formatBatchFailureError(msg.kind, msg.failed, m.token)
	return m, m.refreshSnapshotCmd()
}

func formatRedactedWarnings(warnings []string, token string) string {
	if len(warnings) == 0 {
		return ""
	}
	cleaned := make([]string, 0, len(warnings))
	for _, w := range warnings {
		s := strings.TrimSpace(sanitizeDisplayText(w, token))
		if s != "" {
			cleaned = append(cleaned, s)
		}
	}
	return strings.Join(cleaned, "; ")
}

func formatBatchSuccessStatus(kind batchActionKind, succeeded, skipped int, warningsText string) string {
	base := fmt.Sprintf("%s %d task(s)", kind.PastTense(), succeeded)
	if skipped > 0 {
		base += fmt.Sprintf(" (%d skipped)", skipped)
	}
	if warningsText != "" {
		base += fmt.Sprintf(" (warnings: %s)", warningsText)
	}
	return base
}

func formatBatchPartialStatus(
	kind batchActionKind,
	succeeded, failedCount, skipped int,
	failed []batchFailure,
	warningsText, token string,
) string {
	base := fmt.Sprintf("%s %d task(s), %d failed", kind.PastTense(), succeeded, failedCount)
	if skipped > 0 {
		base += fmt.Sprintf(", %d skipped", skipped)
	}
	if len(failed) > 0 {
		first := failed[0]
		base += fmt.Sprintf(" (first %s: %s)", cli.ShortGID(first.GID), sanitizeDisplayText(first.Err, token))
	}
	if warningsText != "" {
		base += fmt.Sprintf(" (warnings: %s)", warningsText)
	}
	return base
}

func formatBatchFailureError(kind batchActionKind, failed []batchFailure, token string) string {
	if len(failed) == 0 {
		return ""
	}
	first := failed[0]
	firstErr := sanitizeDisplayText(first.Err, token)
	if len(failed) == 1 {
		return fmt.Sprintf("%s failed for %s: %s", kind.Verb(), cli.ShortGID(first.GID), firstErr)
	}
	return fmt.Sprintf("%s failed for %d task(s) (first %s: %s)", kind.Verb(), len(failed), cli.ShortGID(first.GID), firstErr)
}
