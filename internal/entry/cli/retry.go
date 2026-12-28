package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

const (
	retryListPageSize = 100
	retryMaxListPages = 1000
)

type RetryFlags struct {
	Client ClientFlags
	ID     string
	All    bool
}

type RetryFailureDTO struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

type RetryAllResultDTO struct {
	Retried []string          `json:"retried"`
	Failed  []RetryFailureDTO `json:"failed"`
}

func FormatRetryUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s retry [flags] <id>\n  %s retry [flags] --all\n\n", prog, prog)
	b.WriteString("Flags:\n")
	b.WriteString("      --all                  Retry all tasks currently in error state\n")
	appendClientFlagsUsage(&b, "retry")
	return b.String()
}

func parseRetryArgs(args []string) (ParsedCommand, error) {
	var flags RetryFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("retry", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	fs.BoolVar(&flags.All, "all", false, "retry all tasks currently in error state")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "retry"}, nil
	}
	if flags.All {
		if len(posArgs) > 0 {
			return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
				"%w: retry --all cannot be combined with positional argument %q",
				ErrInvalidArgs,
				redactFlagError(posArgs[0]),
			)
		}
		return ParsedCommand{Kind: CommandRetry, Retry: flags}, nil
	}
	if len(posArgs) == 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: retry requires <id> or --all", ErrInvalidArgs)
	}
	if len(posArgs) > 1 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected positional argument %q for retry",
			ErrInvalidArgs,
			redactFlagError(posArgs[1]),
		)
	}
	id, err := parseCLIValidTaskID(posArgs[0])
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.ID = id
	return ParsedCommand{Kind: CommandRetry, Retry: flags}, nil
}

func runRetryCommand(
	ctx context.Context,
	client *APIClient,
	flags RetryFlags,
	jsonMode bool,
	out, errOut io.Writer,
	styler termstyle.Styler,
) error {
	if flags.All {
		return runRetryAll(ctx, client, jsonMode, out, errOut, styler)
	}
	return runRetrySingle(ctx, client, flags.ID, jsonMode, out, styler)
}

func runRetrySingle(
	ctx context.Context,
	client *APIClient,
	id string,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	taskItem, err := client.GetTask(ctx, id)
	if err != nil {
		return err
	}
	state := strings.TrimSpace(taskItem.State)
	if !strings.EqualFold(state, "error") {
		displayState := redact.Text(state)
		if displayState == "" {
			displayState = "unknown"
		}
		if strings.EqualFold(state, "paused") {
			return fmt.Errorf(
				"%w: task %s is in state %q, not \"error\" (use \"kakera resume\" to resume paused tasks)",
				ErrTaskNotRetryable,
				id,
				displayState,
			)
		}
		return fmt.Errorf(
			"%w: task %s is in state %q, not \"error\"",
			ErrTaskNotRetryable,
			id,
			displayState,
		)
	}
	if err := client.ResumeTask(ctx, id); err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, StatusResponse{Status: "ok"})
	}
	return RenderActionStatus(out, "Retried", id, styler)
}

func runRetryAll(
	ctx context.Context,
	client *APIClient,
	jsonMode bool,
	out, errOut io.Writer,
	styler termstyle.Styler,
) error {
	ids, err := collectErroredTaskIDs(ctx, client)
	if err != nil {
		return err
	}
	result := RetryAllResultDTO{
		Retried: make([]string, 0, len(ids)),
		Failed:  make([]RetryFailureDTO, 0),
	}
	for _, id := range ids {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if resumeErr := client.ResumeTask(ctx, id); resumeErr != nil {
			if ctx != nil && ctx.Err() != nil {
				return ctx.Err()
			}
			result.Failed = append(result.Failed, RetryFailureDTO{
				ID:    id,
				Error: client.redactString(resumeErr.Error()),
			})
			continue
		}
		result.Retried = append(result.Retried, id)
	}

	if jsonMode {
		if err := RenderJSON(out, result); err != nil {
			return err
		}
	} else {
		if err := renderRetryAllText(out, errOut, result, styler); err != nil {
			return err
		}
	}
	if len(result.Failed) > 0 {
		return fmt.Errorf("retry --all: %d of %d task(s) failed", len(result.Failed), len(ids))
	}
	return nil
}

func collectErroredTaskIDs(ctx context.Context, client *APIClient) ([]string, error) {
	seen := make(map[string]struct{})
	var ids []string
	offset := 0
	for range retryMaxListPages {
		list, err := client.ListTasks(ctx, ListTasksFilter{
			State:  "error",
			Offset: offset,
			Limit:  retryListPageSize,
		})
		if err != nil {
			return nil, err
		}
		if len(list.Items) == 0 {
			break
		}
		addedThisPage := 0
		for _, item := range list.Items {
			if st := strings.TrimSpace(item.State); st != "" && !strings.EqualFold(st, "error") {
				continue
			}
			id := strings.ToLower(strings.TrimSpace(item.ID))
			if id == "" {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
			addedThisPage++
		}
		offset += len(list.Items)
		if list.Total > 0 && offset >= list.Total {
			break
		}
		if len(list.Items) < retryListPageSize || addedThisPage == 0 {
			break
		}
	}
	return ids, nil
}

func renderRetryAllText(
	out, errOut io.Writer,
	result RetryAllResultDTO,
	styler termstyle.Styler,
) error {
	if len(result.Retried) == 0 && len(result.Failed) == 0 {
		if out != nil {
			_, err := fmt.Fprintln(out, styler.Muted("No errored tasks to retry."))
			return err
		}
		return nil
	}
	for _, id := range result.Retried {
		if err := RenderActionStatus(out, "Retried", id, styler); err != nil {
			return err
		}
	}
	if errOut != nil {
		for _, f := range result.Failed {
			_, _ = fmt.Fprintf(errOut, "%s %s: %s\n", styler.Error("Failed"), styler.Bold(f.ID), f.Error)
		}
	}
	if out == nil {
		return nil
	}
	if len(result.Failed) == 0 {
		_, err := fmt.Fprintf(out, "%s\n", styler.Muted(fmt.Sprintf("Retried %d task(s).", len(result.Retried))))
		return err
	}
	_, err := fmt.Fprintf(out, "%s\n", styler.Muted(fmt.Sprintf("Retried %d task(s), %d failed.", len(result.Retried), len(result.Failed))))
	return err
}
