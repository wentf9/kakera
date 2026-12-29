package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/sys"
)

func main() {
	os.Exit(runProcess(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func runProcess(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runProcessWithContext(context.Background(), args, stdin, stdout, stderr, sys.NewSystemEnv(), nil)
}

func runProcessWithContext(
	ctx context.Context,
	args []string,
	stdin io.Reader,
	stdout, stderr io.Writer,
	env ports.EnvPort,
	hooks *serveHooks,
) int {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}

	parsed, err := cli.ParseArgs(args)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "kakera: %s\n", redact.Error(err))
		return exitCodeUsage
	}

	switch parsed.Kind {
	case cli.CommandHelp:
		_, _ = io.WriteString(stdout, parsed.Usage("kakera"))
		return exitCodeOK
	case cli.CommandVersion:
		_, _ = io.WriteString(stdout, cli.FormatVersion(buildVersion, buildCommit, buildTime))
		return exitCodeOK
	case cli.CommandServe:
		return runServe(ctx, &parsed.Serve, env, stderr, hooks)
	case cli.CommandImportSession:
		return runImportSession(ctx, &parsed.ImportSession, env, stdout, stderr)
	case cli.CommandAdd,
		cli.CommandAddTorrent,
		cli.CommandAddMetalink,
		cli.CommandLS,
		cli.CommandStatus,
		cli.CommandPause,
		cli.CommandResume,
		cli.CommandRetry,
		cli.CommandRecheck,
		cli.CommandFinish,
		cli.CommandRelocate,
		cli.CommandOpenListBridge,
		cli.CommandRM,
		cli.CommandHotSwap,
		cli.CommandConfig,
		cli.CommandCookies,
		cli.CommandBTBans,
		cli.CommandCategory,
		cli.CommandTag,
		cli.CommandWatch,
		cli.CommandRSS:
		return runClientSubcommand(ctx, parsed, env, stdout, stderr)
	case cli.CommandTUI:
		return runTUI(ctx, &parsed.TUI, env, stdin, stdout, stderr)
	case cli.CommandDownload:
		return runDirectDownload(ctx, &parsed.Download, env, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "kakera: invalid command %q\n", parsed.Kind.String())
		return exitCodeError
	}
}
