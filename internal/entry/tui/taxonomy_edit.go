package tui

import (
	"context"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/entry/cli"
)

//kakera:failclosed
type tagEditOp uint8

const (
	tagEditOpInvalid tagEditOp = iota
	tagEditOpSet
	tagEditOpAdd
	tagEditOpRemove
)

func (op tagEditOp) IsValid() bool {
	switch op {
	case tagEditOpSet, tagEditOpAdd, tagEditOpRemove:
		return true
	case tagEditOpInvalid:
		return false
	default:
		return false
	}
}

func (op tagEditOp) String() string {
	switch op {
	case tagEditOpSet:
		return "set"
	case tagEditOpAdd:
		return "add"
	case tagEditOpRemove:
		return "remove"
	case tagEditOpInvalid:
		return "invalid"
	default:
		return "invalid"
	}
}

type taxonomyActionDoneMsg struct {
	verb             string
	pastTense        string
	singleID         string
	succeeded        []string
	failed           []batchFailure
	categories       []cli.CategoryDTO
	categoriesLoaded bool
	tags             []cli.TagDTO
	tagsLoaded       bool
}

func (m Model) enterTaxonomyInputMode(mode inputMode) Model {
	if !mode.IsValid() {
		return m
	}
	if m.markedCount() > 0 {
		marked := m.orderedMarkedTasks()
		if len(marked) == 0 {
			m.clearMarks()
			m.statusMsg = "No task selected"
			return m
		}
		ids := make([]string, len(marked))
		for i, t := range marked {
			ids[i] = t.ID
		}
		m.taxonomyTargets = ids
		m.taxonomyBatch = true
	} else {
		selected, ok := m.selectedTask()
		if !ok || selected.ID == "" {
			m.statusMsg = "No task selected"
			return m
		}
		m.taxonomyTargets = []string{selected.ID}
		m.taxonomyBatch = false
	}
	m.mode = mode
	m.inputBuf = ""
	m.errMsg = ""
	return m
}

func (m Model) enterDetailTaxonomyMode(mode inputMode) Model {
	if !mode.IsValid() || m.detail.id == "" || m.detail.notFound {
		m.statusMsg = "No task selected"
		return m
	}
	m.taxonomyTargets = []string{m.detail.id}
	m.taxonomyBatch = false
	m.mode = mode
	m.inputBuf = ""
	m.errMsg = ""
	return m
}

func (m Model) submitSetCategory(raw string, targets []string, isBatch bool) (tea.Model, tea.Cmd) {
	if len(targets) == 0 {
		m.statusMsg = "No task selected"
		return m, nil
	}
	catOpt := algebraic.None[string]()
	if raw != "" {
		parsed, err := task.ParseCategoryName(raw)
		if err != nil {
			m.errMsg = redactTUIError(err, m.token)
			m.statusMsg = ""
			return m, nil
		}
		catOpt = algebraic.Some(parsed.String())
	}
	verb, past := "clear category", "Cleared category"
	if category, ok := catOpt.Get(); ok {
		verb = "set category"
		past = fmt.Sprintf("Set category %q", sanitizeDisplayText(category, m.token))
	}
	return m.dispatchTaxonomyMutation(targets, isBatch, verb, past, func(ctx context.Context, client *cli.APIClient, id string) error {
		_, err := client.SetTaskCategory(ctx, id, catOpt)
		return err
	})
}

func (m Model) submitEditTags(raw string, targets []string, isBatch bool) (tea.Model, tea.Cmd) {
	if len(targets) == 0 {
		m.statusMsg = "No task selected"
		return m, nil
	}
	op, tags, err := parseTagEditInput(raw)
	if err != nil {
		m.errMsg = redactTUIError(err, m.token)
		m.statusMsg = ""
		return m, nil
	}
	verb, past := tagEditLabels(op, tags)
	return m.dispatchTaxonomyMutation(targets, isBatch, verb, past, func(ctx context.Context, client *cli.APIClient, id string) error {
		switch op {
		case tagEditOpAdd:
			_, callErr := client.AddTaskTags(ctx, id, tags)
			return callErr
		case tagEditOpRemove:
			_, callErr := client.RemoveTaskTags(ctx, id, tags)
			return callErr
		case tagEditOpSet:
			_, callErr := client.SetTaskTags(ctx, id, tags)
			return callErr
		case tagEditOpInvalid:
			return fmt.Errorf("%w: invalid tag edit operation", ErrInvalidConfig)
		default:
			return fmt.Errorf("%w: invalid tag edit operation", ErrInvalidConfig)
		}
	})
}

func (m Model) dispatchTaxonomyMutation(
	targets []string,
	isBatch bool,
	verb, past string,
	fn func(context.Context, *cli.APIClient, string) error,
) (tea.Model, tea.Cmd) {
	m.errMsg = ""
	if isBatch {
		m.statusMsg = fmt.Sprintf("Applying %s to %d task(s)...", verb, len(targets))
	} else {
		m.statusMsg = fmt.Sprintf("Applying %s to %s...", verb, cli.ShortTaskID(targets[0]))
	}
	return m, applyTaxonomyCmd(m.ctxFn, m.client, m.token, targets, isBatch, verb, past, fn)
}

func parseTagEditInput(raw string) (tagEditOp, []string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return tagEditOpSet, nil, nil
	}
	op := tagEditOpSet
	body := trimmed
	switch {
	case strings.HasPrefix(trimmed, "+"):
		op = tagEditOpAdd
		body = strings.TrimSpace(trimmed[1:])
	case strings.HasPrefix(trimmed, "-"):
		op = tagEditOpRemove
		body = strings.TrimSpace(trimmed[1:])
	}
	if body == "" {
		return tagEditOpInvalid, nil, fmt.Errorf("at least one tag is required")
	}
	parts := strings.Split(body, ",")
	parsed := make([]task.TagName, 0, len(parts))
	for _, part := range parts {
		tg, err := task.ParseTagName(strings.TrimSpace(part))
		if err != nil {
			return tagEditOpInvalid, nil, err
		}
		parsed = append(parsed, tg)
	}
	norm, err := task.NormalizeTagNames(parsed)
	if err != nil {
		return tagEditOpInvalid, nil, err
	}
	out := make([]string, len(norm))
	for i, tg := range norm {
		out[i] = tg.String()
	}
	return op, out, nil
}

func tagEditLabels(op tagEditOp, tags []string) (string, string) {
	switch op {
	case tagEditOpAdd:
		return "add tags", "Added tags"
	case tagEditOpRemove:
		return "remove tags", "Removed tags"
	case tagEditOpSet:
		if len(tags) == 0 {
			return "clear tags", "Cleared tags"
		}
		return "set tags", "Updated tags"
	case tagEditOpInvalid:
		return "update tags", "Updated tags"
	default:
		return "update tags", "Updated tags"
	}
}

func applyTaxonomyCmd(
	ctxFn func() context.Context,
	client *cli.APIClient,
	token string,
	targets []string,
	isBatch bool,
	verb, pastTense string,
	fn func(context.Context, *cli.APIClient, string) error,
) tea.Cmd {
	ids := append([]string(nil), targets...)
	return func() tea.Msg {
		ctx := resolveCmdContext(ctxFn)
		res := taxonomyActionDoneMsg{verb: verb, pastTense: pastTense}
		if !isBatch && len(ids) == 1 {
			res.singleID = ids[0]
		}
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				res.failed = append(res.failed, batchFailure{ID: id, Err: redactTUIError(err, token)})
				break
			}
			if err := fn(ctx, client, id); err != nil {
				res.failed = append(res.failed, batchFailure{ID: id, Err: redactTUIError(err, token)})
				continue
			}
			res.succeeded = append(res.succeeded, id)
		}
		if len(res.succeeded) > 0 && ctx.Err() == nil {
			if cats, err := client.ListCategories(ctx); err == nil {
				res.categories = cats.Items
				res.categoriesLoaded = true
			}
			if tags, err := client.ListTags(ctx); err == nil {
				res.tags = tags.Items
				res.tagsLoaded = true
			}
		}
		return res
	}
}

func (m Model) handleTaxonomyActionDone(msg taxonomyActionDoneMsg) (Model, tea.Cmd) {
	if msg.categoriesLoaded {
		m.categories = msg.categories
	}
	if msg.tagsLoaded {
		m.tags = msg.tags
	}
	if msg.singleID == "" {
		m.removeMarkedIDs(msg.succeeded)
	}
	succeeded, failed := len(msg.succeeded), len(msg.failed)
	if failed == 0 {
		m.errMsg = ""
		if msg.singleID != "" {
			m.statusMsg = fmt.Sprintf("%s %s", msg.pastTense, cli.ShortTaskID(msg.singleID))
		} else {
			m.statusMsg = fmt.Sprintf("%s on %d task(s)", msg.pastTense, succeeded)
		}
		return m, m.refreshCurrentViewCmd()
	}
	errText := formatTaxonomyFailure(msg.verb, msg.failed, m.token)
	if succeeded == 0 {
		m.statusMsg = ""
		m.errMsg = errText
		return m, nil
	}
	first := msg.failed[0]
	m.statusMsg = fmt.Sprintf(
		"%s on %d task(s), %d failed (first %s: %s)",
		msg.pastTense, succeeded, failed, cli.ShortTaskID(first.ID), sanitizeDisplayText(first.Err, m.token),
	)
	m.errMsg = errText
	return m, m.refreshCurrentViewCmd()
}

func (m Model) refreshCurrentViewCmd() tea.Cmd {
	if m.effectiveView() == viewKindDetail {
		return m.refreshDetailCmd()
	}
	return m.refreshSnapshotCmd()
}

func formatTaxonomyFailure(verb string, failed []batchFailure, token string) string {
	if len(failed) == 0 {
		return ""
	}
	first := failed[0]
	firstErr := sanitizeDisplayText(first.Err, token)
	if len(failed) == 1 {
		return fmt.Sprintf("%s failed for %s: %s", verb, cli.ShortTaskID(first.ID), firstErr)
	}
	return fmt.Sprintf("%s failed for %d task(s) (first %s: %s)", verb, len(failed), cli.ShortTaskID(first.ID), firstErr)
}

func (m Model) renderTaxonomyModal(pal tuiPalette, forCategory bool) string {
	innerWidth := m.modalInnerWidth()
	title := m.taxonomyModalTitle(forCategory)
	var hints, help string
	if forCategory {
		hints = formatTaxonomyHints("Categories", "", collectCategoryNames(m.categories), innerWidth, m.token)
		help = "Enter submit (empty clears) · Esc cancel"
	} else {
		hints = formatTaxonomyHints("Tags", "#", collectTagNames(m.tags), innerWidth, m.token)
		help = "tag1,tag2 replace · +add · -remove · empty clear · Esc cancel"
	}
	inputDisplay := truncatePathTail(sanitizeDisplayText(m.inputBuf, m.token), max(innerWidth-3, 12))
	body := fmt.Sprintf("%s\n> %s_\n%s\n%s",
		truncateText(title, innerWidth),
		inputDisplay,
		m.styler.Muted(truncateText(hints, innerWidth)),
		m.styler.Muted(truncateText(help, innerWidth)),
	)
	return pal.modalBox.Render(body)
}

func (m Model) modalInnerWidth() int {
	width := m.width
	if width <= 0 {
		width = defaultViewWidth
	}
	return max(min(max(width-2, 40), 76)-4, 32)
}

func (m Model) taxonomyModalTitle(forCategory bool) string {
	prefix := "Edit Tags"
	if forCategory {
		prefix = "Set Category"
	}
	if m.taxonomyBatch {
		return fmt.Sprintf("%s for %d marked task(s)", prefix, len(m.taxonomyTargets))
	}
	id := ""
	if len(m.taxonomyTargets) > 0 {
		id = m.taxonomyTargets[0]
	}
	current := m.lookupTaskForModal(id)
	if forCategory {
		cat := strings.TrimSpace(sanitizeDisplayText(current.Category, m.token))
		if cat == "" {
			cat = "none"
		}
		return fmt.Sprintf("%s for %s (current: %s)", prefix, cli.ShortTaskID(id), cat)
	}
	tags := sanitizeTaskTags(current.Tags, m.token)
	if len(tags) == 0 {
		return fmt.Sprintf("%s for %s (current: none)", prefix, cli.ShortTaskID(id))
	}
	prefixed := make([]string, len(tags))
	for i, tg := range tags {
		prefixed[i] = "#" + tg
	}
	return fmt.Sprintf("%s for %s (current: %s)", prefix, cli.ShortTaskID(id), strings.Join(prefixed, " "))
}

func (m Model) lookupTaskForModal(id string) cli.TaskDTO {
	if m.effectiveView() == viewKindDetail && (id == "" || m.detail.task.ID == id || m.detail.id == id) {
		return m.detail.task
	}
	for _, t := range m.tasks {
		if t.ID == id {
			return t
		}
	}
	return cli.TaskDTO{ID: id}
}

func formatTaxonomyHints(label, prefix string, names []string, maxWidth int, token string) string {
	if len(names) == 0 {
		return label + ": (none)"
	}
	clean := make([]string, len(names))
	for i, n := range names {
		clean[i] = prefix + sanitizeDisplayText(n, token)
	}
	return truncateText(label+": "+strings.Join(clean, ", "), maxWidth)
}
