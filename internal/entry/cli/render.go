package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

const (
	kibFloat = 1024.0
	mibFloat = 1024.0 * kibFloat
	gibFloat = 1024.0 * mibFloat
	tibFloat = 1024.0 * gibFloat

	tableProgressBarWidth  = 12
	detailProgressBarWidth = 24
	shortGIDLength         = 8
)

func FormatBytes(n int64) string {
	if n < 0 {
		return "unknown"
	}
	if n < 1024 {
		return strconv.FormatInt(n, 10) + " B"
	}
	v := float64(n)
	switch {
	case v < mibFloat:
		return fmt.Sprintf("%.1f KiB", v/kibFloat)
	case v < gibFloat:
		return fmt.Sprintf("%.1f MiB", v/mibFloat)
	case v < tibFloat:
		return fmt.Sprintf("%.2f GiB", v/gibFloat)
	default:
		return fmt.Sprintf("%.2f TiB", v/tibFloat)
	}
}

func FormatSpeed(bps int64) string {
	if bps <= 0 {
		return "0 B/s"
	}
	return FormatBytes(bps) + "/s"
}

func CalcPercent(completed, total int64) float64 {
	if total <= 0 || completed <= 0 {
		return 0
	}
	if completed >= total {
		return 100
	}
	return float64(completed) * 100.0 / float64(total)
}

func ShortGID(gid string) string {
	if len(gid) <= shortGIDLength {
		return gid
	}
	return gid[:shortGIDLength]
}

func RenderJSON(w io.Writer, v any) error {
	if w == nil {
		return nil
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func RenderTaskList(w io.Writer, list TaskListDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	if len(list.Items) == 0 {
		_, err := fmt.Fprintln(w, styler.Muted("No tasks found."))
		return err
	}

	const (
		colGID      = 10
		colProto    = 7
		colState    = 13
		colProgress = 20
		colSpeed    = 13
		colSize     = 11
		colCat      = 14
	)

	var b strings.Builder
	header := padRight("GID", colGID) + " " +
		padRight("PROTO", colProto) + " " +
		padRight("STATE", colState) + " " +
		padRight("PROGRESS", colProgress) + " " +
		padLeft("SPEED", colSpeed) + " " +
		padLeft("SIZE", colSize) + "  " +
		padRight("CATEGORY", colCat) + " NAME"
	b.WriteString(styler.Bold(header))
	b.WriteByte('\n')

	for _, item := range list.Items {
		pct := CalcPercent(item.CompletedLength, item.TotalLength)
		gidCell := styler.Muted(ShortGID(item.GID))
		protoCell := strings.ToLower(strings.TrimSpace(item.Protocol))
		if protoCell == "" {
			protoCell = "-"
		}
		stateCell := styler.StateBadge(item.State)
		progCell := fmt.Sprintf("%s %5.1f%%", styler.ProgressBar(pct, tableProgressBarWidth), pct)
		speedCell := FormatSpeed(item.DownloadSpeed)
		if item.DownloadSpeed > 0 {
			speedCell = styler.Accent(speedCell)
		} else {
			speedCell = styler.Muted(speedCell)
		}
		sizeCell := FormatBytes(item.TotalLength)
		catCell := styler.Muted("-")
		if item.Category != "" {
			catCell = styler.Info(redact.Text(item.Category))
		}
		name := displayTaskName(item)
		if len(item.Tags) > 0 {
			name += " " + styler.Muted("["+redact.Text(strings.Join(item.Tags, ", "))+"]")
		}

		b.WriteString(padRight(gidCell, colGID))
		b.WriteByte(' ')
		b.WriteString(padRight(protoCell, colProto))
		b.WriteByte(' ')
		b.WriteString(padRight(stateCell, colState))
		b.WriteByte(' ')
		b.WriteString(padRight(progCell, colProgress))
		b.WriteByte(' ')
		b.WriteString(padLeft(speedCell, colSpeed))
		b.WriteByte(' ')
		b.WriteString(padLeft(sizeCell, colSize))
		b.WriteString("  ")
		b.WriteString(padRight(catCell, colCat))
		b.WriteByte(' ')
		b.WriteString(name)
		b.WriteByte('\n')
	}

	if list.Total > len(list.Items) {
		fmt.Fprintf(&b, "%s\n", styler.Muted(fmt.Sprintf("Showing %d of %d tasks", len(list.Items), list.Total)))
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderTaskDetail(w io.Writer, task TaskDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	pct := CalcPercent(task.CompletedLength, task.TotalLength)
	var b strings.Builder

	fmt.Fprintf(&b, "%s  %s\n", styler.Bold("Task:"), displayTaskName(task))
	fmt.Fprintf(&b, "%s  %s\n", styler.Muted("GID:         "), task.GID)
	fmt.Fprintf(&b, "%s  %s\n", styler.Muted("State:       "), styler.StateBadge(task.State))
	fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Protocol:    "), task.Protocol)
	if task.Category != "" {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Category:    "), redact.Text(task.Category))
	}
	if len(task.Tags) > 0 {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Tags:        "), redact.Text(strings.Join(task.Tags, ", ")))
	}
	fmt.Fprintf(
		&b,
		"%s  %s %.1f%% (%s / %s)\n",
		styler.Muted("Progress:    "),
		styler.ProgressBar(pct, detailProgressBarWidth),
		pct,
		FormatBytes(task.CompletedLength),
		FormatBytes(task.TotalLength),
	)
	fmt.Fprintf(
		&b,
		"%s  down %s | up %s\n",
		styler.Muted("Speed:       "),
		styler.Accent(FormatSpeed(task.DownloadSpeed)),
		styler.Info(FormatSpeed(task.UploadSpeed)),
	)
	fmt.Fprintf(&b, "%s  %d (seeders: %d)\n", styler.Muted("Connections: "), task.Connections, task.NumSeeders)
	if task.Dir != "" {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Directory:   "), task.Dir)
	}
	if task.CreatedAt != "" {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Created:     "), task.CreatedAt)
	}
	if task.UpdatedAt != "" {
		fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Updated:     "), task.UpdatedAt)
	}
	if task.ErrorCode != 0 || task.ErrorMessage != "" {
		errMsg := redact.Text(task.ErrorMessage)
		if task.ErrorCode != 0 {
			fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Error:       "), styler.Error(fmt.Sprintf("[%d] %s", task.ErrorCode, errMsg)))
		} else {
			fmt.Fprintf(&b, "%s  %s\n", styler.Muted("Error:       "), styler.Error(errMsg))
		}
	}
	if len(task.URIs) > 0 {
		fmt.Fprintf(&b, "%s\n", styler.Bold("URIs:"))
		for _, u := range task.URIs {
			fmt.Fprintf(&b, "  - %s\n", redact.URL(u))
		}
	}
	if len(task.Files) > 0 {
		fmt.Fprintf(&b, "%s\n", styler.Bold("Files:"))
		for _, f := range task.Files {
			sel := " "
			if f.Selected {
				sel = "*"
			}
			fpct := CalcPercent(f.CompletedLength, f.Length)
			fmt.Fprintf(&b, "  [%s] #%d %s (%s / %s, %.1f%%)\n",
				sel, f.Index, f.Path, FormatBytes(f.CompletedLength), FormatBytes(f.Length), fpct)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func RenderTaskAdded(w io.Writer, task TaskDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	_, err := fmt.Fprintf(
		w,
		"%s %s %s %s\n",
		styler.Success("Added"),
		styler.Bold(task.GID),
		styler.StateBadge(task.State),
		displayTaskName(task),
	)
	return err
}

func RenderActionStatus(w io.Writer, action, gid string, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	_, err := fmt.Fprintf(w, "%s %s\n", styler.Success(action), styler.Bold(gid))
	return err
}

func RenderTaskHotSwapped(w io.Writer, task TaskDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	_, err := fmt.Fprintf(
		w,
		"%s %s %s (%d URI(s))\n",
		styler.Success("Hot-swapped"),
		styler.Bold(task.GID),
		styler.StateBadge(task.State),
		len(task.URIs),
	)
	return err
}

type ClientExecOptions struct {
	Stdout       io.Writer
	Stderr       io.Writer
	IsTTY        bool
	LookupEnv    func(string) (string, bool)
	ReadFile     func(path string, maxBytes int64) ([]byte, error)
	MatchCookies func(path string, uris []string) (string, error)
	HTTPClient   *http.Client
}

func RunClientCommand(
	ctx context.Context,
	parsed ParsedCommand,
	out, errOut io.Writer,
	isTTY bool,
	lookupEnv func(string) (string, bool),
) error {
	return RunClientCommandWithOptions(ctx, parsed, ClientExecOptions{
		Stdout:    out,
		Stderr:    errOut,
		IsTTY:     isTTY,
		LookupEnv: lookupEnv,
	})
}

func RunClientCommandWithOptions(
	ctx context.Context,
	parsed ParsedCommand,
	opts ClientExecOptions,
) error {
	out := opts.Stdout
	if out == nil {
		out = io.Discard
	}
	errOut := opts.Stderr
	if errOut == nil {
		errOut = io.Discard
	}
	clientFlags, ok := parsed.clientFlags()
	if !ok {
		return fmt.Errorf("%w: command %q is not a client subcommand", ErrInvalidArgs, parsed.Kind.String())
	}
	apiURL, err := clientFlags.ResolveAPIURL(opts.LookupEnv)
	if err != nil {
		return err
	}
	token, err := clientFlags.ResolveToken(opts.LookupEnv)
	if err != nil {
		return err
	}
	client, err := NewAPIClient(APIClientConfig{
		BaseURL:    apiURL,
		Token:      token,
		Timeout:    clientFlags.ResolveTimeout(),
		HTTPClient: opts.HTTPClient,
	})
	if err != nil {
		return err
	}
	defer client.Close()

	styler := termstyle.NewStyler(clientFlags.ResolveColorEnabled(opts.IsTTY, opts.LookupEnv))
	return dispatchClientCommand(ctx, client, parsed, clientFlags.JSON, opts.ReadFile, opts.MatchCookies, out, errOut, styler)
}

func (c ParsedCommand) clientFlags() (ClientFlags, bool) {
	switch c.Kind {
	case CommandAdd:
		return c.Add.Client, true
	case CommandAddTorrent:
		return c.AddTorrent.Client, true
	case CommandAddMetalink:
		return c.AddMetalink.Client, true
	case CommandLS:
		return c.LS.Client, true
	case CommandStatus:
		return c.Status.Client, true
	case CommandPause:
		return c.Pause.Client, true
	case CommandResume:
		return c.Resume.Client, true
	case CommandRetry:
		return c.Retry.Client, true
	case CommandRecheck:
		return c.Recheck.Client, true
	case CommandFinish:
		return c.Finish.Client, true
	case CommandRM:
		return c.RM.Client, true
	case CommandHotSwap:
		return c.HotSwap.Client, true
	case CommandConfig:
		return c.Config.Client, true
	case CommandCookies:
		return c.Cookies.Client, true
	case CommandBTBans:
		return c.BTBans.Client, true
	case CommandCategory:
		return c.Category.Client, true
	case CommandTag:
		return c.Tag.Client, true
	case CommandWatch:
		return c.Watch.Client, true
	case CommandRSS:
		return c.RSS.Client, true
	default:
		return ClientFlags{}, false
	}
}

func dispatchClientCommand(
	ctx context.Context,
	client *APIClient,
	parsed ParsedCommand,
	jsonMode bool,
	readFile func(path string, maxBytes int64) ([]byte, error),
	matchCookies func(path string, uris []string) (string, error),
	out, errOut io.Writer,
	styler termstyle.Styler,
) error {
	switch parsed.Kind {
	case CommandAdd:
		return runAddCommand(ctx, client, parsed.Add, jsonMode, matchCookies, out, styler)
	case CommandAddTorrent:
		return runAddTorrentCommand(ctx, client, parsed.AddTorrent, jsonMode, readFile, out, styler)
	case CommandAddMetalink:
		return runAddMetalinkCommand(ctx, client, parsed.AddMetalink, jsonMode, readFile, out, styler)
	case CommandLS:
		return runLSCommand(ctx, client, parsed.LS, jsonMode, out, styler)
	case CommandStatus:
		return runStatusCommand(ctx, client, parsed.Status, jsonMode, out, styler)
	case CommandPause:
		return runPauseCommand(ctx, client, parsed.Pause, jsonMode, out, styler)
	case CommandResume:
		return runResumeCommand(ctx, client, parsed.Resume, jsonMode, out, styler)
	case CommandRetry:
		return runRetryCommand(ctx, client, parsed.Retry, jsonMode, out, errOut, styler)
	case CommandRecheck:
		return runRecheckCommand(ctx, client, parsed.Recheck, jsonMode, out, styler)
	case CommandFinish:
		return runFinishCommand(ctx, client, parsed.Finish, jsonMode, out, styler)
	case CommandRM:
		return runRMCommand(ctx, client, parsed.RM, jsonMode, out, errOut, styler)
	case CommandHotSwap:
		return runHotSwapCommand(ctx, client, parsed.HotSwap, jsonMode, out, styler)
	case CommandConfig:
		return runConfigCommand(ctx, client, parsed.Config, jsonMode, out, styler)
	case CommandCookies:
		return runCookiesCommand(ctx, client, parsed.Cookies, jsonMode, readFile, out, styler)
	case CommandBTBans:
		return runBTBansCommand(ctx, client, parsed.BTBans, jsonMode, out, styler)
	case CommandCategory:
		return runCategoryCommand(ctx, client, parsed.Category, jsonMode, out, styler)
	case CommandTag:
		return runTagCommand(ctx, client, parsed.Tag, jsonMode, out, styler)
	case CommandWatch:
		return runWatchCommand(ctx, client, parsed.Watch, jsonMode, out, styler)
	case CommandRSS:
		return runRSSCommand(ctx, client, parsed.RSS, jsonMode, out, styler)
	default:
		return fmt.Errorf("%w: unsupported client command %q", ErrInvalidArgs, parsed.Kind.String())
	}
}

func runAddCommand(
	ctx context.Context,
	client *APIClient,
	flags AddFlags,
	jsonMode bool,
	matchCookies func(path string, uris []string) (string, error),
	out io.Writer,
	styler termstyle.Styler,
) error {
	headers, err := resolveAddRequestHeaders(flags, matchCookies)
	if err != nil {
		return err
	}
	req := AddTaskRequest{
		URIs:    flags.URIs,
		Tags:    flags.Tags,
		Headers: headers,
	}
	if cat, ok := flags.Category.Get(); ok {
		req.Category = cat
	}
	if dir, ok := flags.Dir.Get(); ok {
		req.Dir = dir
	}
	if outName, ok := flags.Out.Get(); ok {
		req.Out = outName
	}
	if split, ok := flags.Split.Get(); ok {
		req.Split = split
	}
	if rate, ok := flags.MaxDownloadLimit.Get(); ok {
		req.MaxDownloadLimit = rate.String()
	}
	if seq, ok := flags.BTSequential.Get(); ok {
		req.BTSequential = &seq
	}
	if checkCert, ok := flags.CheckCertificate.Get(); ok {
		req.CheckCertificate = &checkCert
	}
	task, err := client.AddTask(ctx, req)
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, task)
	}
	return RenderTaskAdded(out, task, styler)
}

func resolveAddRequestHeaders(flags AddFlags, matchCookies func(path string, uris []string) (string, error)) ([]string, error) {
	cookiePath, hasCookies := flags.LoadCookies.Get()
	if !hasCookies {
		return flags.Headers, nil
	}
	if matchCookies == nil {
		return nil, fmt.Errorf("%w: cookie matcher is not configured for --load-cookies", ErrInvalidAPIConfig)
	}
	matched, err := matchCookies(cookiePath, flags.URIs)
	if err != nil {
		return nil, fmt.Errorf("load cookies %q: %w", redact.Text(cookiePath), err)
	}
	if strings.ContainsAny(matched, "\x00\r\n") {
		return nil, fmt.Errorf("%w: matched cookie header contains control characters", ErrInvalidArgs)
	}
	trimmed := strings.TrimSpace(matched)
	if trimmed == "" {
		return flags.Headers, nil
	}
	return mergeLoadedCookieHeader(flags.Headers, trimmed), nil
}

// mergeLoadedCookieHeader 将匹配到的 Cookie 合并进请求头，显式 -H "Cookie: ..." 中的同名键优先级更高。
func mergeLoadedCookieHeader(headers []string, loadedCookie string) []string {
	merged := make([]string, 0, len(headers)+1)
	var explicitCookies []string
	for _, h := range headers {
		name, val, ok := strings.Cut(h, ":")
		if ok && strings.EqualFold(strings.TrimSpace(name), "Cookie") {
			if v := strings.TrimSpace(val); v != "" {
				explicitCookies = append(explicitCookies, v)
			}
			continue
		}
		merged = append(merged, h)
	}
	if len(explicitCookies) == 0 {
		return append(merged, "Cookie: "+loadedCookie)
	}
	seen := make(map[string]struct{})
	var pairs []string
	appendCookiePairs := func(raw string) {
		for part := range strings.SplitSeq(raw, ";") {
			p := strings.TrimSpace(part)
			if p == "" {
				continue
			}
			k, _, hasEq := strings.Cut(p, "=")
			if hasEq {
				key := strings.TrimSpace(k)
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
			}
			pairs = append(pairs, p)
		}
	}
	for _, exp := range explicitCookies {
		appendCookiePairs(exp)
	}
	appendCookiePairs(loadedCookie)
	return append(merged, "Cookie: "+strings.Join(pairs, "; "))
}

func runLSCommand(
	ctx context.Context,
	client *APIClient,
	flags LSFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	limit := DefaultListLimit
	if v, ok := flags.Limit.Get(); ok {
		limit = v
	}
	offset := 0
	if v, ok := flags.Offset.Get(); ok {
		offset = v
	}
	cat, _ := flags.Category.Get()
	list, err := client.ListTasks(ctx, ListTasksFilter{
		Query:         flags.Query,
		State:         flags.State,
		Protocol:      flags.Protocol,
		Category:      cat,
		Uncategorized: flags.Uncategorized,
		Tags:          flags.Tags,
		Untagged:      flags.Untagged,
		Offset:        offset,
		Limit:         limit,
	})
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, list)
	}
	return RenderTaskList(out, list, styler)
}

func runStatusCommand(
	ctx context.Context,
	client *APIClient,
	flags StatusFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	task, err := client.GetTask(ctx, flags.GID)
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, task)
	}
	return RenderTaskDetail(out, task, styler)
}

func runPauseCommand(
	ctx context.Context,
	client *APIClient,
	flags PauseFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	if err := client.PauseTask(ctx, flags.GID, flags.Force); err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, StatusResponse{Status: "ok"})
	}
	label := "Paused"
	if flags.Force {
		label = "Force-paused"
	}
	return RenderActionStatus(out, label, flags.GID, styler)
}

func runResumeCommand(
	ctx context.Context,
	client *APIClient,
	flags ResumeFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	if err := client.ResumeTask(ctx, flags.GID); err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, StatusResponse{Status: "ok"})
	}
	return RenderActionStatus(out, "Resumed", flags.GID, styler)
}

func runHotSwapCommand(
	ctx context.Context,
	client *APIClient,
	flags HotSwapFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	task, err := client.HotSwapTask(ctx, flags.GID, HotSwapRequest{
		URIs:    flags.URIs,
		Headers: flags.Headers,
	})
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, task)
	}
	return RenderTaskHotSwapped(out, task, styler)
}

func displayTaskName(task TaskDTO) string {
	if trimmed := strings.TrimSpace(task.Name); trimmed != "" {
		return redact.Text(trimmed)
	}
	if len(task.URIs) > 0 {
		return redact.URL(task.URIs[0])
	}
	if task.GID != "" {
		return task.GID
	}
	return "(unnamed)"
}

func visibleWidth(s string) int {
	return utf8.RuneCountInString(termstyle.StripANSI(s))
}

func padRight(s string, width int) string {
	vis := visibleWidth(s)
	if vis >= width {
		return s
	}
	return s + strings.Repeat(" ", width-vis)
}

func padLeft(s string, width int) string {
	vis := visibleWidth(s)
	if vis >= width {
		return s
	}
	return strings.Repeat(" ", width-vis) + s
}
