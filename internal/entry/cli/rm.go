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

type RMFlags struct {
	Client      ClientFlags
	GID         string
	Force       bool
	Purge       bool
	DeleteFiles bool
}

func FormatRMUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s rm [flags] <gid>\n\n", prog)
	b.WriteString("Flags:\n")
	b.WriteString("  -f, --force                Force immediate removal\n")
	b.WriteString("      --purge                Permanently delete the task record\n")
	b.WriteString("      --delete-files         Also delete downloaded/partial files from disk\n")
	appendClientFlagsUsage(&b, "rm")
	return b.String()
}

func parseRMArgs(args []string) (ParsedCommand, error) {
	var flags RMFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("rm", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	fs.BoolVar(&flags.Force, "force", false, "force immediate removal")
	fs.BoolVar(&flags.Force, "f", false, "shorthand for --force")
	fs.BoolVar(&flags.Purge, "purge", false, "permanently delete the task record")
	fs.BoolVar(&flags.DeleteFiles, "delete-files", false, "also delete downloaded/partial files from disk")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "rm"}, nil
	}
	gid, err := validateSingleGIDArg("rm", posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.GID = gid
	return ParsedCommand{Kind: CommandRM, RM: flags}, nil
}

func runRMCommand(
	ctx context.Context,
	client *APIClient,
	flags RMFlags,
	jsonMode bool,
	out, errOut io.Writer,
	styler termstyle.Styler,
) error {
	resp, err := client.DeleteTaskWithOptions(ctx, flags.GID, DeleteTaskOptions{
		Force:       flags.Force,
		Purge:       flags.Purge,
		DeleteFiles: flags.DeleteFiles,
	})
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, resp)
	}
	for _, w := range resp.Warnings {
		if errOut != nil {
			_, _ = fmt.Fprintf(errOut, "warning: %s\n", redact.Text(w))
		}
	}
	label := "Removed"
	if flags.Purge {
		label = "Purged"
	}
	if flags.DeleteFiles {
		label = fmt.Sprintf("%s (%d file(s) deleted)", label, len(resp.DeletedFiles))
	}
	return RenderActionStatus(out, label, flags.GID, styler)
}
