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

// MaxAPITorrentFileBytes caps raw .torrent reads at 3,000,000 B (4,000,000 B base64) to leave JSON framing headroom inside Native API v1's 4 MiB DefaultMaxBodyBytes.
const MaxAPITorrentFileBytes = 3_000_000

type AddTorrentFlags struct {
	Client           ClientFlags
	TorrentPath      string
	WebSeedURIs      []string
	Category         algebraic.Option[string]
	Tags             []string
	Dir              algebraic.Option[string]
	SelectFile       algebraic.Option[option.FileSelection]
	BTSequential     algebraic.Option[bool]
	MaxDownloadLimit algebraic.Option[option.ByteRate]
	MaxUploadLimit   algebraic.Option[option.ByteRate]
	ProxyOverride    algebraic.Option[option.ProxyOverride]
	SeedRatio        algebraic.Option[float64]
	SeedTime         algebraic.Option[option.SeedTime]
	Position         algebraic.Option[int]
	Paused           algebraic.Option[bool]
}

type AddTorrentRequest struct {
	TorrentBase64 string              `json:"torrent_base64"`
	URIs          []string            `json:"uris,omitempty"`
	Category      string              `json:"category,omitempty"`
	Tags          []string            `json:"tags,omitempty"`
	Position      *int                `json:"position,omitzero"`
	Paused        bool                `json:"paused,omitzero"`
	Options       *option.TaskOptions `json:"options,omitzero"`
}

func FormatAddTorrentUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s add-torrent [flags] <torrent-file> [webseed-uri...]\n\n", prog)
	b.WriteString("Flags:\n")
	b.WriteString("  -d, --dir <path>                 Download target directory\n")
	b.WriteString("      --select-file <spec>         0-based file index selection (e.g. 0-2,4)\n")
	b.WriteString("      --bt-sequential              Download BitTorrent pieces sequentially\n")
	b.WriteString("      --max-download-limit <rate>  Per-task download speed limit (e.g. 10M, 500K, 0)\n")
	b.WriteString("      --max-upload-limit <rate>    Per-task upload speed limit (e.g. 5M, 200K, 0)\n")
	b.WriteString("      --proxy-override <spec>      Per-task proxy override (\"direct\" or proxy URL)\n")
	b.WriteString("      --seed-ratio <ratio>         Stop seeding after reaching ratio (0 disables limit)\n")
	b.WriteString("      --seed-time <duration>       Minimum seeding duration (e.g. 0s, 30m, 2h, unlimited)\n")
	b.WriteString("      --position <n>               Zero-based queue insertion position\n")
	b.WriteString("      --paused                     Add task in paused state\n")
	b.WriteString("      --category <name>            Assign task to a category\n")
	b.WriteString("      --tag <tag>                  Attach tag (repeatable or comma-separated)\n")
	appendClientFlagsUsage(&b, "add-torrent")
	return b.String()
}

func (c *APIClient) AddTorrent(ctx context.Context, req AddTorrentRequest) (TaskDTO, error) {
	if !c.IsValid() {
		return TaskDTO{}, ErrInvalidAPIConfig
	}
	if strings.TrimSpace(req.TorrentBase64) == "" {
		return TaskDTO{}, fmt.Errorf("%w: torrent_base64 must not be empty", ErrInvalidArgs)
	}
	var out TaskDTO
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/tasks/torrent", nil, req, &out); err != nil {
		return TaskDTO{}, err
	}
	return out, nil
}

func parseAddTorrentArgs(args []string) (ParsedCommand, error) {
	var flags AddTorrentFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("add-torrent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	dirFlag := &optStringFlag{dst: &flags.Dir}
	fs.Var(dirFlag, "dir", "download target directory")
	fs.Var(dirFlag, "d", "shorthand for --dir")
	fs.Var(&optFileSelectionFlag{dst: &flags.SelectFile}, "select-file", "0-based file index selection")
	fs.Var(&optBoolFlag{dst: &flags.BTSequential}, "bt-sequential", "download BitTorrent pieces sequentially")
	fs.Var(&optByteRateFlag{dst: &flags.MaxDownloadLimit}, "max-download-limit", "per-task download speed limit")
	fs.Var(&optByteRateFlag{dst: &flags.MaxUploadLimit}, "max-upload-limit", "per-task upload speed limit")
	fs.Var(&optProxyOverrideFlag{dst: &flags.ProxyOverride, deferredErr: &deferred.proxyErr}, "proxy-override", "per-task proxy override (direct or proxy URL)")
	fs.Var(&optNonNegFloatFlag{dst: &flags.SeedRatio}, "seed-ratio", "seed ratio limit (>= 0)")
	fs.Var(&optSeedTimeFlag{dst: &flags.SeedTime}, "seed-time", "minimum seeding duration (duration or unlimited)")
	fs.Var(&optIntFlag{dst: &flags.Position, min: 0, max: math.MaxInt}, "position", "queue insertion position (>= 0)")
	fs.Var(&optBoolFlag{dst: &flags.Paused}, "paused", "add task in paused state")
	fs.Var(&optCategoryFlag{dst: &flags.Category}, "category", "task category name")
	fs.Var(&tagListFlag{dst: &flags.Tags}, "tag", "task tag (repeatable or comma-separated)")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "add-torrent"}, nil
	}
	if len(posArgs) == 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: add-torrent requires <torrent-file>", ErrInvalidArgs)
	}
	torrentPath, err := validateTorrentPathArg(posArgs[0])
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.TorrentPath = torrentPath

	if len(posArgs) > 1 {
		uris, uriErr := validatePositionalURIs("add-torrent", posArgs[1:])
		if uriErr != nil {
			return ParsedCommand{Kind: CommandInvalid}, uriErr
		}
		flags.WebSeedURIs = uris
	}
	return ParsedCommand{Kind: CommandAddTorrent, AddTorrent: flags}, nil
}

func validateTorrentPathArg(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: torrent file path must not contain control characters", ErrInvalidArgs)
	}
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: torrent file path must not be empty", ErrInvalidArgs)
	}
	return raw, nil
}

func runAddTorrentCommand(
	ctx context.Context,
	client *APIClient,
	flags AddTorrentFlags,
	jsonMode bool,
	readFile func(path string, maxBytes int64) ([]byte, error),
	out io.Writer,
	styler termstyle.Styler,
) error {
	if readFile == nil {
		return fmt.Errorf("%w: file reader is not configured for add-torrent", ErrInvalidAPIConfig)
	}
	blob, err := readFile(flags.TorrentPath, MaxAPITorrentFileBytes)
	if err != nil {
		return fmt.Errorf("read torrent file %q: %w", redact.Text(flags.TorrentPath), err)
	}
	if int64(len(blob)) > MaxAPITorrentFileBytes {
		return fmt.Errorf("%w: torrent file %q exceeds %d bytes", ErrFileTooLarge, redact.Text(flags.TorrentPath), MaxAPITorrentFileBytes)
	}
	if _, err := task.ParseTorrentMeta(blob); err != nil {
		return fmt.Errorf("invalid torrent file %q: %w", redact.Text(flags.TorrentPath), err)
	}

	req := buildAddTorrentRequest(blob, flags)
	added, err := client.AddTorrent(ctx, req)
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, added)
	}
	return RenderTaskAdded(out, added, styler)
}

func buildAddTorrentRequest(blob []byte, flags AddTorrentFlags) AddTorrentRequest {
	req := AddTorrentRequest{
		TorrentBase64: base64.StdEncoding.EncodeToString(blob),
		URIs:          flags.WebSeedURIs,
		Tags:          flags.Tags,
		Paused:        flags.Paused.OrElse(false),
	}
	if cat, ok := flags.Category.Get(); ok {
		req.Category = cat
	}
	if pos, ok := flags.Position.Get(); ok {
		req.Position = &pos
	}
	opts := option.TaskOptions{
		Dir:                flags.Dir,
		SelectFile:         flags.SelectFile,
		SequentialDownload: flags.BTSequential,
		MaxDownloadLimit:   flags.MaxDownloadLimit,
		MaxUploadLimit:     flags.MaxUploadLimit,
		ProxyOverride:      flags.ProxyOverride,
		SeedRatio:          flags.SeedRatio,
		SeedTime:           flags.SeedTime,
	}
	if !opts.IsEmpty() {
		req.Options = &opts
	}
	return req
}
