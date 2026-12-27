package cli

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/termstyle"
)

// MaxAPITorrentFileBytes caps raw .torrent reads at 3,000,000 B (4,000,000 B base64) to leave JSON framing headroom inside Native API v2's 4 MiB DefaultMaxBodyBytes.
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
	SeedRatio        algebraic.Option[float64]
	SeedTime         algebraic.Option[algebraic.Duration]
	Position         algebraic.Option[int]
}

type AddTorrentRequest struct {
	TorrentBase64  string         `json:"torrent_base64"`
	URIs           []string       `json:"uris,omitempty"`
	Category       string         `json:"category,omitempty"`
	Tags           []string       `json:"tags,omitempty"`
	Dir            string         `json:"dir,omitempty"`
	MaxUploadLimit string         `json:"max_upload_limit,omitempty"`
	BTSequential   *bool          `json:"bt_sequential,omitempty"`
	SelectFile     string         `json:"select_file,omitempty"`
	Position       *int           `json:"position,omitempty"`
	Options        map[string]any `json:"options,omitempty"`
}

func FormatAddTorrentUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s add-torrent [flags] <torrent-file> [webseed-uri...]\n\n", prog)
	b.WriteString("Flags:\n")
	b.WriteString("  -d, --dir <path>                 Download target directory\n")
	b.WriteString("      --select-file <spec>         1-based file index selection (e.g. 1-3,5)\n")
	b.WriteString("      --bt-sequential              Download BitTorrent pieces sequentially\n")
	b.WriteString("      --max-download-limit <rate>  Per-task download speed limit (e.g. 10M, 500K, 0)\n")
	b.WriteString("      --max-upload-limit <rate>    Per-task upload speed limit (e.g. 5M, 200K, 0)\n")
	b.WriteString("      --seed-ratio <ratio>         Stop seeding after reaching ratio (0 disables limit)\n")
	b.WriteString("      --seed-time <duration>       Minimum seeding duration (e.g. 0s, 30m, 2h)\n")
	b.WriteString("      --position <n>               Zero-based queue insertion position\n")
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
	if err := c.doJSON(ctx, http.MethodPost, "/api/v2/tasks/torrent", nil, req, &out); err != nil {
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
	fs.Var(&optFileSelectionFlag{dst: &flags.SelectFile}, "select-file", "1-based file index selection")
	fs.Var(&optBoolFlag{dst: &flags.BTSequential}, "bt-sequential", "download BitTorrent pieces sequentially")
	fs.Var(&optByteRateFlag{dst: &flags.MaxDownloadLimit}, "max-download-limit", "per-task download speed limit")
	fs.Var(&optByteRateFlag{dst: &flags.MaxUploadLimit}, "max-upload-limit", "per-task upload speed limit")
	fs.Var(&optNonNegFloatFlag{dst: &flags.SeedRatio}, "seed-ratio", "seed ratio limit (>= 0)")
	fs.Var(&optNonNegDurationFlag{dst: &flags.SeedTime}, "seed-time", "minimum seeding duration (>= 0)")
	fs.Var(&optIntFlag{dst: &flags.Position, min: 0, max: math.MaxInt}, "position", "queue insertion position (>= 0)")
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
	}
	if cat, ok := flags.Category.Get(); ok {
		req.Category = cat
	}
	if dir, ok := flags.Dir.Get(); ok {
		req.Dir = dir
	}
	if sel, ok := flags.SelectFile.Get(); ok {
		req.SelectFile = sel.String()
	}
	if seq, ok := flags.BTSequential.Get(); ok {
		req.BTSequential = &seq
	}
	if rate, ok := flags.MaxUploadLimit.Get(); ok {
		req.MaxUploadLimit = rate.String()
	}
	if pos, ok := flags.Position.Get(); ok {
		req.Position = &pos
	}
	var opts map[string]any
	if rate, ok := flags.MaxDownloadLimit.Get(); ok {
		opts = putOptionValue(opts, "max_download_limit", rate.String())
	}
	if ratio, ok := flags.SeedRatio.Get(); ok {
		opts = putOptionValue(opts, "seed_ratio", ratio)
	}
	if seedTime, ok := flags.SeedTime.Get(); ok {
		opts = putOptionValue(opts, "seed_time", seedTime.String())
	}
	if len(opts) > 0 {
		req.Options = opts
	}
	return req
}

func putOptionValue(m map[string]any, key string, val any) map[string]any {
	if m == nil {
		m = make(map[string]any, 3)
	}
	m[key] = val
	return m
}

type optFileSelectionFlag struct {
	dst *algebraic.Option[option.FileSelection]
}

func (f *optFileSelectionFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return v.String()
	}
	return ""
}

func (f *optFileSelectionFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	sel, err := option.ParseFileSelection(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(sel)
	return nil
}

type optNonNegFloatFlag struct {
	dst *algebraic.Option[float64]
}

func (f *optNonNegFloatFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func (f *optNonNegFloatFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return fmt.Errorf("expected finite non-negative number: %w", err)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || math.Signbit(v) {
		return errors.New("must be a finite non-negative number")
	}
	*f.dst = algebraic.Some(v)
	return nil
}

type optNonNegDurationFlag struct {
	dst *algebraic.Option[algebraic.Duration]
}

func (f *optNonNegDurationFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return v.String()
	}
	return ""
}

func (f *optNonNegDurationFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	d, err := algebraic.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	if d.IsNegative() {
		return fmt.Errorf("duration %s must be non-negative", d.Std())
	}
	*f.dst = algebraic.Some(d)
	return nil
}
