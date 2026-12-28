package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/wentf9/kakera/internal/termstyle"
)

// FinishFlags 保存 kakera finish 子命令解析后的参数。
type FinishFlags struct {
	Client ClientFlags
	ID     string
}

// FormatFinishUsage 返回 finish 子命令的帮助文本。
func FormatFinishUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s finish [flags] <id>\n\n", prog)
	b.WriteString("Description:\n")
	b.WriteString("  Gracefully stop a live HLS recording task and finalize recorded files.\n\n")
	b.WriteString("Flags:\n")
	appendClientFlagsUsage(&b, "finish")
	return b.String()
}

// FinishTask 调用 POST /kakera/api/v1/tasks/{id}/finish 触发直播录制任务优雅收尾并交付已录数据。
func (c *APIClient) FinishTask(ctx context.Context, id string) error {
	cleanID, err := parseCLIValidTaskID(id)
	if err != nil {
		return err
	}
	var ack StatusResponse
	return c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/tasks/"+cleanID+"/finish", nil, nil, &ack)
}

func parseFinishArgs(args []string) (ParsedCommand, error) {
	var flags FinishFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("finish", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "finish"}, nil
	}
	id, err := validateSingleTaskIDArg("finish", posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.ID = id
	return ParsedCommand{Kind: CommandFinish, Finish: flags}, nil
}

func runFinishCommand(
	ctx context.Context,
	client *APIClient,
	flags FinishFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	if err := client.FinishTask(ctx, flags.ID); err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, StatusResponse{Status: "ok"})
	}
	return RenderActionStatus(out, "Finishing", flags.ID, styler)
}
