package cli

import (
	"context"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/termstyle"
)

// MaxAPIMetalinkFileBytes 限制本地读取的 Metalink 文档体积，与内核 task.MaxMetalinkBytes 对齐并留出 JSON/Base64 封包余量。
const MaxAPIMetalinkFileBytes = task.MaxMetalinkBytes

// AddMetalinkFlags 保存 kakera add-metalink 子命令解析后的命令行参数。
type AddMetalinkFlags struct {
	Client           ClientFlags
	MetalinkPath     string
	Dir              algebraic.Option[string]
	SelectFile       algebraic.Option[option.FileSelection]
	Category         algebraic.Option[string]
	Tags             []string
	Position         algebraic.Option[int]
	Paused           algebraic.Option[bool]
	MaxDownloadLimit algebraic.Option[option.ByteRate]
	ProxyOverride    algebraic.Option[option.ProxyOverride]
}

// AddMetalinkRequest 对应 Native API v1 POST /kakera/api/v1/tasks/metalink 请求体。
type AddMetalinkRequest struct {
	MetalinkBase64 string              `json:"metalink_base64"`
	Category       string              `json:"category,omitempty"`
	Tags           []string            `json:"tags,omitempty"`
	Position       *int                `json:"position,omitzero"`
	Paused         bool                `json:"paused,omitzero"`
	Options        *option.TaskOptions `json:"options,omitzero"`
}

// AddMetalinkResponse 对应 Native API v1 POST /kakera/api/v1/tasks/metalink 响应体。
type AddMetalinkResponse struct {
	Items []TaskDTO `json:"items"`
}

// FormatAddMetalinkUsage 返回 add-metalink 子命令的帮助文本。
func FormatAddMetalinkUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s add-metalink [flags] <metalink-file>\n\n", prog)
	b.WriteString("Flags:\n")
	b.WriteString("  -d, --dir <path>                 Download target directory\n")
	b.WriteString("      --select-file <spec>         0-based file index selection (e.g. 0-2,4)\n")
	b.WriteString("      --max-download-limit <rate>  Per-task download speed limit (e.g. 10M, 500K, 0)\n")
	b.WriteString("      --proxy-override <spec>      Per-task proxy override (\"direct\" or proxy URL)\n")
	b.WriteString("      --position <n>               Zero-based queue insertion position\n")
	b.WriteString("      --paused                     Add created tasks in paused state\n")
	b.WriteString("      --category <name>            Assign tasks to a category\n")
	b.WriteString("      --tag <tag>                  Attach tag (repeatable or comma-separated)\n")
	appendClientFlagsUsage(&b, "add-metalink")
	return b.String()
}

// AddMetalink 调用 POST /kakera/api/v1/tasks/metalink 提交 Metalink 文档并拆单创建下载任务。
func (c *APIClient) AddMetalink(ctx context.Context, req AddMetalinkRequest) (AddMetalinkResponse, error) {
	if !c.IsValid() {
		return AddMetalinkResponse{}, ErrInvalidAPIConfig
	}
	if strings.TrimSpace(req.MetalinkBase64) == "" {
		return AddMetalinkResponse{}, fmt.Errorf("%w: metalink_base64 must not be empty", ErrInvalidArgs)
	}
	var out AddMetalinkResponse
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/tasks/metalink", nil, req, &out); err != nil {
		return AddMetalinkResponse{}, err
	}
	return out, nil
}

func parseAddMetalinkArgs(args []string) (ParsedCommand, error) {
	var flags AddMetalinkFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("add-metalink", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	dirFlag := &optStringFlag{dst: &flags.Dir}
	fs.Var(dirFlag, "dir", "download target directory")
	fs.Var(dirFlag, "d", "shorthand for --dir")
	fs.Var(&optFileSelectionFlag{dst: &flags.SelectFile}, "select-file", "0-based file index selection")
	fs.Var(&optByteRateFlag{dst: &flags.MaxDownloadLimit}, "max-download-limit", "per-task download speed limit")
	fs.Var(&optProxyOverrideFlag{dst: &flags.ProxyOverride, deferredErr: &deferred.proxyErr}, "proxy-override", "per-task proxy override (direct or proxy URL)")
	fs.Var(&optIntFlag{dst: &flags.Position, min: 0, max: math.MaxInt}, "position", "queue insertion position (>= 0)")
	fs.Var(&optBoolFlag{dst: &flags.Paused}, "paused", "add tasks in paused state")
	fs.Var(&optCategoryFlag{dst: &flags.Category}, "category", "task category name")
	fs.Var(&tagListFlag{dst: &flags.Tags}, "tag", "task tag (repeatable or comma-separated)")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "add-metalink"}, nil
	}
	if len(posArgs) == 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: add-metalink requires <metalink-file>", ErrInvalidArgs)
	}
	if len(posArgs) > 1 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected positional argument %q for add-metalink",
			ErrInvalidArgs,
			redactFlagError(posArgs[1]),
		)
	}
	metaPath, err := validateMetalinkPathArg(posArgs[0])
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.MetalinkPath = metaPath
	return ParsedCommand{Kind: CommandAddMetalink, AddMetalink: flags}, nil
}

func validateMetalinkPathArg(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: metalink file path must not contain control characters", ErrInvalidArgs)
	}
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: metalink file path must not be empty", ErrInvalidArgs)
	}
	return raw, nil
}

func runAddMetalinkCommand(
	ctx context.Context,
	client *APIClient,
	flags AddMetalinkFlags,
	jsonMode bool,
	readFile func(path string, maxBytes int64) ([]byte, error),
	out io.Writer,
	styler termstyle.Styler,
) error {
	if readFile == nil {
		return fmt.Errorf("%w: file reader is not configured for add-metalink", ErrInvalidAPIConfig)
	}
	blob, err := readFile(flags.MetalinkPath, MaxAPIMetalinkFileBytes)
	if err != nil {
		return fmt.Errorf("read metalink file %q: %w", redact.Text(flags.MetalinkPath), err)
	}
	if int64(len(blob)) > MaxAPIMetalinkFileBytes {
		return fmt.Errorf("%w: metalink file %q exceeds %d bytes", ErrFileTooLarge, redact.Text(flags.MetalinkPath), MaxAPIMetalinkFileBytes)
	}
	if _, err := task.ParseMetalinkMeta(blob); err != nil {
		return fmt.Errorf("invalid metalink file %q: %w", redact.Text(flags.MetalinkPath), err)
	}

	req := buildAddMetalinkRequest(blob, flags)
	resp, err := client.AddMetalink(ctx, req)
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, resp)
	}
	if len(resp.Items) == 0 {
		_, err := fmt.Fprintln(out, styler.Muted("No tasks created."))
		return err
	}
	for _, item := range resp.Items {
		if err := RenderTaskAdded(out, item, styler); err != nil {
			return err
		}
	}
	return nil
}

func buildAddMetalinkRequest(blob []byte, flags AddMetalinkFlags) AddMetalinkRequest {
	req := AddMetalinkRequest{
		MetalinkBase64: base64.StdEncoding.EncodeToString(blob),
		Tags:           flags.Tags,
		Paused:         flags.Paused.OrElse(false),
	}
	if cat, ok := flags.Category.Get(); ok {
		req.Category = cat
	}
	if pos, ok := flags.Position.Get(); ok {
		req.Position = &pos
	}
	opts := option.TaskOptions{
		Dir:              flags.Dir,
		SelectFile:       flags.SelectFile,
		MaxDownloadLimit: flags.MaxDownloadLimit,
		ProxyOverride:    flags.ProxyOverride,
	}
	if !opts.IsEmpty() {
		req.Options = &opts
	}
	return req
}
