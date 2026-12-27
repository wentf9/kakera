package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/entry/cli"
)

const (
	tuiTaskListLimit  = 200
	defaultReqTimeout = 10 * time.Second
)

type tasksLoadedMsg struct {
	epoch            uint64
	tab              statusTab
	query            string
	stats            cli.StatsDTO
	tasks            []cli.TaskDTO
	total            int
	categories       []cli.CategoryDTO
	categoriesLoaded bool
	tags             []cli.TagDTO
	tagsLoaded       bool
	err              error
}

type actionDoneMsg struct {
	action   string
	gid      string
	purged   bool
	warnings []string
	err      error
}

type batchActionDoneMsg struct {
	kind      batchActionKind
	succeeded []string
	failed    []batchFailure
	warnings  []string
	skipped   int
}

type tickMsg time.Time

type sseRefreshMsg struct {
	event string
}

type detailLoadedMsg struct {
	epoch        uint64
	gid          string
	task         cli.TaskDTO
	peers        []cli.TaskPeerDTO
	peersFetched bool
	peersErr     error
	err          error
}

type filePatchedMsg struct {
	epoch uint64
	gid   string
	task  cli.TaskDTO
	desc  string
	err   error
}

func fetchSnapshotCmd(ctxFn func() context.Context, client *cli.APIClient, query string) tea.Cmd {
	return fetchFilteredSnapshotCmd(ctxFn, client, 0, statusTabAll, query, taxonomyFilter{})
}

func fetchFilteredSnapshotCmd(
	ctxFn func() context.Context,
	client *cli.APIClient,
	epoch uint64,
	tab statusTab,
	query string,
	tax taxonomyFilter,
) tea.Cmd {
	return func() tea.Msg {
		ctx := resolveCmdContext(ctxFn)
		stats, statsErr := client.GetStats(ctx)
		filter := cli.ListTasksFilter{
			State:         tab.APIStateParam(),
			Query:         query,
			Category:      tax.category,
			Uncategorized: tax.uncategorized && tax.category == "",
			Untagged:      tax.untagged && tax.tag == "",
			Limit:         tuiTaskListLimit,
		}
		if tax.tag != "" {
			filter.Tags = []string{tax.tag}
		}
		list, listErr := client.ListTasks(ctx, filter)
		if statsErr != nil {
			return tasksLoadedMsg{epoch: epoch, tab: tab, query: query, err: statsErr}
		}
		if listErr != nil {
			return tasksLoadedMsg{epoch: epoch, tab: tab, query: query, stats: stats, err: listErr}
		}
		msg := tasksLoadedMsg{
			epoch: epoch,
			tab:   tab,
			query: query,
			stats: stats,
			tasks: list.Items,
			total: list.Total,
		}
		if cats, err := client.ListCategories(ctx); err == nil {
			msg.categories = cats.Items
			msg.categoriesLoaded = true
		}
		if tags, err := client.ListTags(ctx); err == nil {
			msg.tags = tags.Items
			msg.tagsLoaded = true
		}
		return msg
	}
}

func pauseTaskCmd(ctxFn func() context.Context, client *cli.APIClient, gid string) tea.Cmd {
	return func() tea.Msg {
		err := client.PauseTask(resolveCmdContext(ctxFn), gid, false)
		return actionDoneMsg{action: "Paused", gid: gid, err: err}
	}
}

func resumeTaskCmd(ctxFn func() context.Context, client *cli.APIClient, gid string) tea.Cmd {
	return func() tea.Msg {
		err := client.ResumeTask(resolveCmdContext(ctxFn), gid)
		return actionDoneMsg{action: "Resumed", gid: gid, err: err}
	}
}

func recheckTaskCmd(ctxFn func() context.Context, client *cli.APIClient, gid string) tea.Cmd {
	return func() tea.Msg {
		err := client.RecheckTask(resolveCmdContext(ctxFn), gid)
		return actionDoneMsg{action: "Rechecking", gid: gid, err: err}
	}
}

func deleteTaskCmd(ctxFn func() context.Context, client *cli.APIClient, gid string) tea.Cmd {
	return func() tea.Msg {
		err := client.DeleteTask(resolveCmdContext(ctxFn), gid, false, false)
		return actionDoneMsg{action: "Deleted", gid: gid, err: err}
	}
}

func deleteTaskWithOptionsCmd(
	ctxFn func() context.Context,
	client *cli.APIClient,
	gid string,
	action string,
	opts cli.DeleteTaskOptions,
) tea.Cmd {
	return func() tea.Msg {
		resp, err := client.DeleteTaskWithOptions(resolveCmdContext(ctxFn), gid, opts)
		return actionDoneMsg{action: action, gid: gid, purged: opts.Purge, warnings: resp.Warnings, err: err}
	}
}

func batchActionCmd(
	ctxFn func() context.Context,
	client *cli.APIClient,
	token string,
	kind batchActionKind,
	targets []batchTarget,
	skipped int,
) tea.Cmd {
	items := append([]batchTarget(nil), targets...)
	return func() tea.Msg {
		ctx := resolveCmdContext(ctxFn)
		res := batchActionDoneMsg{
			kind:    kind,
			skipped: skipped,
		}
		for _, target := range items {
			if err := ctx.Err(); err != nil {
				res.failed = append(res.failed, batchFailure{
					GID: target.GID,
					Err: redactTUIError(err, token),
				})
				break
			}
			warnings, err := executeBatchTarget(ctx, client, kind, target)
			for _, w := range warnings {
				if cleaned := strings.TrimSpace(sanitizeDisplayText(w, token)); cleaned != "" {
					res.warnings = append(res.warnings, cleaned)
				}
			}
			if err != nil {
				res.failed = append(res.failed, batchFailure{
					GID: target.GID,
					Err: redactTUIError(err, token),
				})
				continue
			}
			res.succeeded = append(res.succeeded, target.GID)
		}
		return res
	}
}

func executeBatchTarget(
	ctx context.Context,
	client *cli.APIClient,
	kind batchActionKind,
	target batchTarget,
) ([]string, error) {
	isRemoved := strings.EqualFold(strings.TrimSpace(target.State), "removed")
	switch kind {
	case batchActionPause:
		return nil, client.PauseTask(ctx, target.GID, false)
	case batchActionResume:
		return nil, client.ResumeTask(ctx, target.GID)
	case batchActionRecheck:
		return nil, client.RecheckTask(ctx, target.GID)
	case batchActionDelete:
		resp, err := client.DeleteTaskWithOptions(ctx, target.GID, cli.DeleteTaskOptions{
			Purge: isRemoved,
		})
		return resp.Warnings, err
	case batchActionDeleteFiles:
		resp, err := client.DeleteTaskWithOptions(ctx, target.GID, cli.DeleteTaskOptions{
			DeleteFiles: true,
			Purge:       isRemoved,
		})
		return resp.Warnings, err
	case batchActionPurge:
		resp, err := client.DeleteTaskWithOptions(ctx, target.GID, cli.DeleteTaskOptions{
			Purge: true,
		})
		return resp.Warnings, err
	case batchActionInvalid:
		return nil, fmt.Errorf("%w: invalid batch action", ErrInvalidConfig)
	default:
		return nil, fmt.Errorf("%w: invalid batch action", ErrInvalidConfig)
	}
}

func addTaskCmd(ctxFn func() context.Context, client *cli.APIClient, uris []string) tea.Cmd {
	return func() tea.Msg {
		task, err := client.AddTask(resolveCmdContext(ctxFn), cli.AddTaskRequest{URIs: uris})
		return actionDoneMsg{action: "Added", gid: task.GID, err: err}
	}
}

func hotSwapTaskCmd(ctxFn func() context.Context, client *cli.APIClient, gid string, uris []string) tea.Cmd {
	return func() tea.Msg {
		task, err := client.HotSwapTask(resolveCmdContext(ctxFn), gid, cli.HotSwapRequest{URIs: uris})
		resGID := task.GID
		if resGID == "" {
			resGID = gid
		}
		return actionDoneMsg{action: "Hot-swapped", gid: resGID, err: err}
	}
}

func fetchDetailCmd(
	ctxFn func() context.Context,
	client *cli.APIClient,
	epoch uint64,
	gid string,
	includePeers bool,
) tea.Cmd {
	return func() tea.Msg {
		ctx := resolveCmdContext(ctxFn)
		taskDTO, err := client.GetTask(ctx, gid)
		if err != nil {
			return detailLoadedMsg{
				epoch: epoch,
				gid:   gid,
				err:   err,
			}
		}
		msg := detailLoadedMsg{
			epoch: epoch,
			gid:   gid,
			task:  taskDTO,
		}
		if includePeers || strings.EqualFold(strings.TrimSpace(taskDTO.Protocol), "bt") {
			peersResp, pErr := client.GetTaskPeers(ctx, gid)
			msg.peersFetched = true
			msg.peers = peersResp.Peers
			msg.peersErr = pErr
		}
		return msg
	}
}

func patchTaskFilesCmd(
	ctxFn func() context.Context,
	client *cli.APIClient,
	epoch uint64,
	gid string,
	req cli.PatchTaskFilesRequest,
	desc string,
) tea.Cmd {
	return func() tea.Msg {
		updated, err := client.PatchTaskFiles(resolveCmdContext(ctxFn), gid, req)
		return filePatchedMsg{
			epoch: epoch,
			gid:   gid,
			task:  updated,
			desc:  desc,
			err:   err,
		}
	}
}

func scheduleTickCmd(interval time.Duration) tea.Cmd {
	if interval <= 0 {
		interval = cli.DefaultTUIRefresh
	}
	return tea.Tick(interval, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func resolveCmdContext(ctxFn func() context.Context) context.Context {
	if ctxFn != nil {
		if ctx := ctxFn(); ctx != nil {
			return ctx
		}
	}
	return context.Background()
}

func splitModalURIs(raw string) []string {
	fields := strings.Fields(raw)
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		trimmed := strings.TrimSpace(f)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func redactTUIError(err error, token string) string {
	if err == nil {
		return ""
	}
	msg := redact.Error(err)
	if token != "" {
		msg = strings.ReplaceAll(msg, token, redact.Placeholder)
	}
	return msg
}
