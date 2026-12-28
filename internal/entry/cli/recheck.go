package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/wentf9/kakera/internal/termstyle"
)

type RecheckFlags struct {
	Client ClientFlags
	ID     string
}

func FormatRecheckUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s recheck [flags] <id>\n\n", prog)
	b.WriteString("Flags:\n")
	appendClientFlagsUsage(&b, "recheck")
	return b.String()
}

func parseRecheckArgs(args []string) (ParsedCommand, error) {
	var flags RecheckFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("recheck", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "recheck"}, nil
	}
	id, err := validateSingleTaskIDArg("recheck", posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.ID = id
	return ParsedCommand{Kind: CommandRecheck, Recheck: flags}, nil
}

func runRecheckCommand(
	ctx context.Context,
	client *APIClient,
	flags RecheckFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	if err := client.RecheckTask(ctx, flags.ID); err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, StatusResponse{Status: "ok"})
	}
	return RenderActionStatus(out, "Rechecking", flags.ID, styler)
}
