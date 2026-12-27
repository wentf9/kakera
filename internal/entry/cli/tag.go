package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

//kakera:failclosed
type TagActionKind uint8

const (
	TagActionInvalid TagActionKind = iota
	TagActionList
	TagActionCreate
	TagActionRemove
	TagActionTaskAdd
	TagActionTaskDel
	TagActionTaskSet
)

func (k TagActionKind) IsValid() bool {
	return k >= TagActionList && k <= TagActionTaskSet
}

func (k TagActionKind) String() string {
	names := [...]string{"invalid", "ls", "create", "rm", "add", "del", "set"}
	if int(k) < len(names) {
		return names[k]
	}
	return "invalid"
}

type TagFlags struct {
	Client ClientFlags
	Action TagActionKind
	GID    string
	Name   string
	Tags   []string
	Clear  bool
}

func FormatTagUsage(progName string) string {
	p := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s tag [ls] [flags]\n  %s tag create [flags] <tag>...\n  %s tag rm [flags] <tag>\n", p, p, p)
	fmt.Fprintf(&b, "  %s tag add|del [flags] <gid> <tag>...\n  %s tag set [flags] <gid> [<tag>... | --clear]\n\n", p, p)
	b.WriteString("Flags:\n" +
		"      --clear                Remove all tags from the task (tag set only)\n")
	appendClientFlagsUsage(&b, "tag")
	return b.String()
}

func parseTagArgs(args []string) (ParsedCommand, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		if len(args) > 0 && isHelpFlag(args[0]) {
			return ParsedCommand{Kind: CommandHelp, HelpTopic: "tag"}, nil
		}
		return parseTagActionArgs(TagActionList, args)
	}
	aliases := map[string]TagActionKind{
		"ls": TagActionList, "list": TagActionList,
		"create": TagActionCreate, "new": TagActionCreate,
		"rm": TagActionRemove, "delete": TagActionRemove,
		"add": TagActionTaskAdd,
		"del": TagActionTaskDel,
		"set": TagActionTaskSet,
	}
	action, ok := aliases[strings.ToLower(strings.TrimSpace(args[0]))]
	if !ok {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: unknown tag action %q", ErrInvalidArgs, redactFlagError(args[0]))
	}
	return parseTagActionArgs(action, args[1:])
}

func parseTagActionArgs(action TagActionKind, rest []string) (ParsedCommand, error) {
	flags := TagFlags{Action: action}
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("tag "+action.String(), flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	if action == TagActionTaskSet {
		fs.BoolVar(&flags.Clear, "clear", false, "clear all tags on the task")
	}

	posArgs, helpRequested, err := parseClientFlagSet(fs, rest, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "tag"}, nil
	}
	if err := validateTagActionPosArgs(&flags, posArgs); err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	return ParsedCommand{Kind: CommandTag, Tag: flags}, nil
}

func validateTagActionPosArgs(flags *TagFlags, posArgs []string) error {
	switch flags.Action {
	case TagActionList:
		if len(posArgs) > 0 {
			return fmt.Errorf("%w: unexpected argument %q for tag ls", ErrInvalidArgs, redactFlagError(posArgs[0]))
		}
	case TagActionCreate:
		if len(posArgs) == 0 {
			return fmt.Errorf("%w: tag create requires at least one <tag>", ErrInvalidArgs)
		}
		norm, err := parseCLITagList(posArgs)
		if err != nil {
			return err
		}
		flags.Tags = norm
	case TagActionRemove:
		if len(posArgs) != 1 {
			return fmt.Errorf("%w: tag rm requires <tag>", ErrInvalidArgs)
		}
		tg, err := parseCLITagName(posArgs[0])
		if err != nil {
			return err
		}
		flags.Name = tg.String()
	case TagActionTaskAdd, TagActionTaskDel:
		if len(posArgs) < 2 {
			return fmt.Errorf("%w: tag %s requires <gid> and at least one <tag>", ErrInvalidArgs, flags.Action.String())
		}
		gid, err := parseCLIValidGID(posArgs[0])
		if err != nil {
			return err
		}
		norm, err := parseCLITagList(posArgs[1:])
		if err != nil {
			return err
		}
		flags.GID, flags.Tags = gid, norm
	case TagActionTaskSet:
		return validateTagSetPosArgs(flags, posArgs)
	default:
		return fmt.Errorf("%w: invalid tag action", ErrInvalidArgs)
	}
	return nil
}

func validateTagSetPosArgs(flags *TagFlags, posArgs []string) error {
	if len(posArgs) == 0 {
		return fmt.Errorf("%w: tag set requires <gid> [<tag>... | --clear]", ErrInvalidArgs)
	}
	gid, err := parseCLIValidGID(posArgs[0])
	if err != nil {
		return err
	}
	tagArgs := posArgs[1:]
	if flags.Clear && len(tagArgs) > 0 {
		return fmt.Errorf("%w: tag set cannot combine --clear with tag arguments", ErrInvalidFlag)
	}
	if !flags.Clear && len(tagArgs) == 0 {
		return fmt.Errorf("%w: tag set requires at least one <tag> or --clear", ErrInvalidArgs)
	}
	norm, err := parseCLITagList(tagArgs)
	if err != nil {
		return err
	}
	flags.GID, flags.Tags = gid, norm
	return nil
}

func runTagCommand(ctx context.Context, client *APIClient, flags TagFlags, jsonMode bool, out io.Writer, styler termstyle.Styler) error {
	switch flags.Action {
	case TagActionList:
		list, err := client.ListTags(ctx)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, list, func() error { return RenderTagList(out, list, styler) })
	case TagActionCreate:
		created, err := client.CreateTags(ctx, flags.Tags)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, created, func() error { return RenderTagList(out, created, styler) })
	case TagActionRemove:
		res, err := client.DeleteTag(ctx, flags.Name)
		if err != nil {
			return err
		}
		return renderJSONOr(out, jsonMode, res, func() error {
			_, err := fmt.Fprintf(out, "%s tag %s (%d task(s) updated)\n", styler.Success("Deleted"), styler.Bold(flags.Name), res.AffectedTasks)
			return err
		})
	case TagActionTaskAdd, TagActionTaskDel, TagActionTaskSet:
		return runTagTaskMutation(ctx, client, flags, jsonMode, out, styler)
	default:
		return fmt.Errorf("%w: invalid tag action", ErrInvalidArgs)
	}
}

func runTagTaskMutation(ctx context.Context, client *APIClient, flags TagFlags, jsonMode bool, out io.Writer, styler termstyle.Styler) error {
	var (
		updated TaskDTO
		err     error
	)
	switch flags.Action {
	case TagActionTaskAdd:
		updated, err = client.AddTaskTags(ctx, flags.GID, flags.Tags)
	case TagActionTaskDel:
		updated, err = client.RemoveTaskTags(ctx, flags.GID, flags.Tags)
	case TagActionTaskSet:
		var tags []string
		if !flags.Clear {
			tags = slices.Clone(flags.Tags)
		}
		updated, err = client.SetTaskTags(ctx, flags.GID, tags)
	}
	if err != nil {
		return err
	}
	return renderJSONOr(out, jsonMode, updated, func() error {
		if len(updated.Tags) == 0 {
			_, err := fmt.Fprintf(out, "%s tags on %s\n", styler.Success("Cleared"), styler.Bold(flags.GID))
			return err
		}
		_, err := fmt.Fprintf(out, "%s tags on %s: %s\n", styler.Success("Updated"), styler.Bold(flags.GID), redact.Text(strings.Join(updated.Tags, ", ")))
		return err
	})
}

func RenderTagList(w io.Writer, list TagListDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	if len(list.Items) == 0 {
		_, err := fmt.Fprintln(w, styler.Muted("No tags found."))
		return err
	}
	const colTag, colTasks = 24, 6
	var b strings.Builder
	hdr := padRight("TAG", colTag) + " " + padLeft("TASKS", colTasks) + "  CREATED"
	b.WriteString(styler.Bold(hdr) + "\n")
	for _, item := range list.Items {
		created := item.CreatedAt
		if created == "" {
			created = "-"
		}
		b.WriteString(padRight(redact.Text(item.Name), colTag) + " " +
			padLeft(strconv.Itoa(item.TaskCount), colTasks) + "  " +
			styler.Muted(redact.Text(created)) + "\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}
