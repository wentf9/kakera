package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

type MoveTaskLocationRequest struct {
	Dir        string `json:"dir"`
	MoveFiles  bool   `json:"move_files"`
	AutoResume bool   `json:"auto_resume"`
	Resume     bool   `json:"resume"`
}

type RelocateFlags struct {
	Client ClientFlags
	Action RelocateActionKind

	ID, Dir                         string
	MoveFiles, NoAutoResume, Resume bool

	RuleID     algebraic.Option[string]
	RuleFile   algebraic.Option[string]
	TaskID     algebraic.Option[string]
	SampleFile algebraic.Option[string]
	Hints      []string
	DryRun     bool
	HistoryAct algebraic.Option[string]
	Limit      algebraic.Option[int]
	Offset     algebraic.Option[int]
}

func FormatRelocateUsage(progName string) string {
	p := normalizeProgName(progName)
	var b strings.Builder
	b.WriteString("Usage:\n")
	fmt.Fprintf(&b, "  %s relocate [flags] <id>\n", p)
	fmt.Fprintf(&b, "  %s relocate status [flags]\n", p)
	fmt.Fprintf(&b, "  %s relocate run [--rule <id>] [--task <id>] [--hint <dir>...] [--dry-run] [flags]\n", p)
	fmt.Fprintf(&b, "  %s relocate test (--rule <id> | --rule-file <path>) [--task <id>] [--hint <dir>...] [--sample-file <path>] [flags]\n", p)
	fmt.Fprintf(&b, "  %s relocate history [--rule <id>] [--task <id>] [--action <action>] [--limit <n>] [--offset <n>] [flags]\n\n", p)
	b.WriteString("Actions:\n")
	b.WriteString("  <id>                       Manually change a single task's directory\n")
	b.WriteString("  status                     Show auto-relocate controller status, settings, and rule counters\n")
	b.WriteString("  run                        Trigger an immediate auto-relocate reconcile pass\n")
	b.WriteString("  test                       Run a dry-run diagnostic trace for a saved or draft JSON rule\n")
	b.WriteString("  history                    List persisted auto-relocate audit history entries\n\n")
	b.WriteString("Manual Relocate Flags (<id>):\n")
	b.WriteString("  -d, --dir <path>           New task directory path (required)\n")
	b.WriteString("      --move-files           Move existing files on disk to the new directory\n")
	b.WriteString("      --no-auto-resume       Do not auto-resume active/seeding tasks after relocating\n")
	b.WriteString("      --resume               Also resume paused or errored tasks after relocating\n\n")
	b.WriteString("Auto-Relocate Flags (status / run / test / history):\n")
	b.WriteString("      --rule <id>            Target or filter by relocate rule ID\n")
	b.WriteString("      --rule-file <path>     Path to a draft relocate rule JSON file (test; max 4 MiB)\n")
	b.WriteString("      --task <id>            Target or filter by 16-hex task ID\n")
	b.WriteString("      --hint <dir>           Candidate target directory hint (repeatable; run/test)\n")
	b.WriteString("      --dry-run              Evaluate candidates without modifying tasks (run)\n")
	b.WriteString("      --sample-file <path>   Path to an offline JSON or NDJSON sample response file (test; max 4 MiB)\n")
	b.WriteString("      --action <action>      Filter history by action: relocated, dry_run, ambiguous, settling, error\n")
	b.WriteString("      --limit <n>            Maximum history entries to return (1-500, default 50)\n")
	b.WriteString("      --offset <n>           Pagination offset (default 0)\n\n")
	b.WriteString("Client Flags:\n")
	appendClientFlagsUsage(&b, "relocate")
	return b.String()
}

func validateLocationDir(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: dir must not contain control characters", ErrInvalidArgs)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: dir must not be empty", ErrInvalidArgs)
	}
	return trimmed, nil
}

func (c *APIClient) MoveTaskLocation(ctx context.Context, id string, req MoveTaskLocationRequest) (TaskDTO, error) {
	cleanID, err := parseCLIValidTaskID(id)
	if err != nil {
		return TaskDTO{}, err
	}
	dir, err := validateLocationDir(req.Dir)
	if err != nil {
		return TaskDTO{}, err
	}
	req.Dir = dir
	var out TaskDTO
	return out, c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/tasks/"+cleanID+"/location", nil, req, &out)
}

func parseRelocateArgs(args []string) (ParsedCommand, error) {
	if len(args) > 0 {
		switch strings.ToLower(strings.TrimSpace(args[0])) {
		case "status":
			return parseRelocateSubActionArgs(RelocateActionStatus, args[1:])
		case "run":
			return parseRelocateSubActionArgs(RelocateActionRun, args[1:])
		case "test":
			return parseRelocateSubActionArgs(RelocateActionTest, args[1:])
		case "history":
			return parseRelocateSubActionArgs(RelocateActionHistory, args[1:])
		}
	}
	f, helpReq, err := parseRelocateMoveFlags(args)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpReq {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "relocate"}, nil
	}
	return ParsedCommand{Kind: CommandRelocate, Relocate: f}, nil
}

func parseRelocateMoveFlags(args []string) (RelocateFlags, bool, error) {
	f := RelocateFlags{Action: RelocateActionMove}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("relocate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &f.Client, &deferred)
	fs.StringVar(&f.Dir, "dir", "", "")
	fs.StringVar(&f.Dir, "d", "", "")
	fs.BoolVar(&f.MoveFiles, "move-files", false, "")
	fs.BoolVar(&f.NoAutoResume, "no-auto-resume", false, "")
	fs.BoolVar(&f.Resume, "resume", false, "")
	posArgs, helpReq, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return RelocateFlags{}, false, err
	}
	if helpReq {
		return RelocateFlags{}, true, nil
	}
	if f.ID, err = validateSingleTaskIDArg("relocate", posArgs); err != nil {
		return RelocateFlags{}, false, err
	}
	dir, err := validateLocationDir(f.Dir)
	if err != nil {
		return RelocateFlags{}, false, err
	}
	f.Dir = dir
	return f, false, nil
}

func runRelocateCommand(
	ctx context.Context,
	client *APIClient,
	f RelocateFlags,
	jsonMode bool,
	readFile func(path string, maxBytes int64) ([]byte, error),
	out io.Writer,
	styler termstyle.Styler,
) error {
	switch f.Action {
	case RelocateActionMove:
		return runRelocateMoveCommand(ctx, client, f, jsonMode, out, styler)
	case RelocateActionStatus, RelocateActionRun, RelocateActionTest, RelocateActionHistory:
		return runRelocateAutoCommand(ctx, client, f, jsonMode, readFile, out, styler)
	default:
		return fmt.Errorf("%w: invalid relocate action %q", ErrInvalidArgs, f.Action.String())
	}
}

func runRelocateMoveCommand(ctx context.Context, client *APIClient, f RelocateFlags, jsonMode bool, out io.Writer, styler termstyle.Styler) error {
	tk, err := client.MoveTaskLocation(ctx, f.ID, MoveTaskLocationRequest{
		Dir:        f.Dir,
		MoveFiles:  f.MoveFiles,
		AutoResume: !f.NoAutoResume,
		Resume:     f.Resume,
	})
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, tk)
	}
	_, err = fmt.Fprintf(out, "%s %s %s %s\n", styler.Success("Relocated"), styler.Bold(tk.ID), styler.StateBadge(tk.State), redact.Text(tk.Dir))
	return err
}
