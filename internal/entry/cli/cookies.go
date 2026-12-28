package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

// MaxAPICookieFileBytes 限制本地读取的 Cookie 导入文件体积，留出 JSON 包装余量以符合 Native API v1 4 MiB 请求上限。
const MaxAPICookieFileBytes = 3_000_000

// CookiesAction 标识 kakera cookies 子命令的具体操作类型。
//
//kakera:failclosed
type CookiesAction uint8

const (
	CookiesActionInvalid CookiesAction = iota
	CookiesActionStatus
	CookiesActionImport
	CookiesActionClear
)

// IsValid 校验 cookies 子动作是否为合法非零枚举值。
func (a CookiesAction) IsValid() bool {
	switch a {
	case CookiesActionStatus, CookiesActionImport, CookiesActionClear:
		return true
	default:
		return false
	}
}

// String 返回 cookies 子动作的命令行名称。
func (a CookiesAction) String() string {
	switch a {
	case CookiesActionStatus:
		return "status"
	case CookiesActionImport:
		return "import"
	case CookiesActionClear:
		return "clear"
	default:
		return "invalid"
	}
}

// CookiesFlags 保存 kakera cookies 子命令解析后的参数。
type CookiesFlags struct {
	Client   ClientFlags
	Action   CookiesAction
	FilePath string
	Replace  bool
	Domain   algebraic.Option[string]
}

// CookieDomainSummaryDTO 对应 GET /kakera/api/v1/http/cookies 中按域名聚合的脱敏统计项（不含明文 Value）。
type CookieDomainSummaryDTO struct {
	Domain        string   `json:"domain"`
	Count         int      `json:"count"`
	SecureCount   int      `json:"secure_count"`
	HTTPOnlyCount int      `json:"http_only_count"`
	SessionCount  int      `json:"session_count"`
	ExpiredCount  int      `json:"expired_count"`
	Sources       []string `json:"sources"`
	Names         []string `json:"names"`
}

// CookieStoreSummaryDTO 对应 GET /kakera/api/v1/http/cookies 返回的双层 Cookie 存储脱敏摘要。
type CookieStoreSummaryDTO struct {
	FileCount    int                      `json:"file_count"`
	RuntimeCount int                      `json:"runtime_count"`
	TotalCount   int                      `json:"total_count"`
	Domains      []CookieDomainSummaryDTO `json:"domains"`
}

// ImportHTTPCookiesRequest 对应 POST /kakera/api/v1/http/cookies/import 请求体。
type ImportHTTPCookiesRequest struct {
	Content string `json:"content"`
	Mode    string `json:"mode,omitempty"`
}

// ImportHTTPCookiesResponse 对应 POST /kakera/api/v1/http/cookies/import 响应体。
type ImportHTTPCookiesResponse struct {
	Imported int                   `json:"imported"`
	Summary  CookieStoreSummaryDTO `json:"summary"`
}

// ClearHTTPCookiesResponse 对应 DELETE /kakera/api/v1/http/cookies 响应体。
type ClearHTTPCookiesResponse struct {
	Cleared int                   `json:"cleared"`
	Summary CookieStoreSummaryDTO `json:"summary"`
}

// FormatCookiesUsage 返回 cookies 子命令的帮助文本。
func FormatCookiesUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s cookies [status] [flags]\n", prog)
	fmt.Fprintf(&b, "  %s cookies import [flags] <cookie-file>\n", prog)
	fmt.Fprintf(&b, "  %s cookies clear [flags]\n\n", prog)
	b.WriteString("Subcommands:\n")
	b.WriteString("  status                       Show summary of loaded HTTP cookies (default; values are never exposed)\n")
	b.WriteString("  import <file>                Import Netscape cookies.txt or JSON cookies into server memory\n")
	b.WriteString("  clear                        Clear runtime in-memory HTTP cookies on the server\n\n")
	b.WriteString("Subcommand Flags:\n")
	b.WriteString("      --replace                Replace existing runtime cookies instead of merging (cookies import)\n")
	b.WriteString("      --domain <domain>        Clear runtime cookies only for the specified domain (cookies clear)\n\n")
	b.WriteString("Common Flags:\n")
	appendClientFlagsUsage(&b, "cookies")
	return b.String()
}

// GetHTTPCookies 调用 GET /kakera/api/v1/http/cookies 获取脱敏的 Cookie 域名统计摘要。
func (c *APIClient) GetHTTPCookies(ctx context.Context) (CookieStoreSummaryDTO, error) {
	if !c.IsValid() {
		return CookieStoreSummaryDTO{}, ErrInvalidAPIConfig
	}
	var out CookieStoreSummaryDTO
	if err := c.doJSON(ctx, http.MethodGet, "/kakera/api/v1/http/cookies", nil, nil, &out); err != nil {
		return CookieStoreSummaryDTO{}, err
	}
	return out, nil
}

// ImportHTTPCookies 调用 POST /kakera/api/v1/http/cookies/import 将 Cookie 内容导入服务端运行时内存层。
func (c *APIClient) ImportHTTPCookies(ctx context.Context, req ImportHTTPCookiesRequest) (ImportHTTPCookiesResponse, error) {
	if !c.IsValid() {
		return ImportHTTPCookiesResponse{}, ErrInvalidAPIConfig
	}
	if strings.TrimSpace(req.Content) == "" {
		return ImportHTTPCookiesResponse{}, fmt.Errorf("%w: cookie content must not be empty", ErrInvalidArgs)
	}
	var out ImportHTTPCookiesResponse
	if err := c.doJSON(ctx, http.MethodPost, "/kakera/api/v1/http/cookies/import", nil, req, &out); err != nil {
		return ImportHTTPCookiesResponse{}, err
	}
	return out, nil
}

// ClearHTTPCookies 调用 DELETE /kakera/api/v1/http/cookies 清空全部或指定域名的运行时内存 Cookie。
func (c *APIClient) ClearHTTPCookies(ctx context.Context, domain string) (ClearHTTPCookiesResponse, error) {
	if !c.IsValid() {
		return ClearHTTPCookiesResponse{}, ErrInvalidAPIConfig
	}
	var q url.Values
	if domain != "" {
		cleanDomain, err := validateCookieDomainArg(domain)
		if err != nil {
			return ClearHTTPCookiesResponse{}, err
		}
		q = url.Values{"domain": []string{cleanDomain}}
	}
	var out ClearHTTPCookiesResponse
	if err := c.doJSON(ctx, http.MethodDelete, "/kakera/api/v1/http/cookies", q, nil, &out); err != nil {
		return ClearHTTPCookiesResponse{}, err
	}
	return out, nil
}

func parseCookiesArgs(args []string) (ParsedCommand, error) {
	if len(args) == 0 {
		return parseCookiesStatusArgs(nil)
	}
	if isHelpFlag(args[0]) {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "cookies"}, nil
	}
	switch args[0] {
	case "status":
		return parseCookiesStatusArgs(args[1:])
	case "import":
		return parseCookiesImportArgs(args[1:])
	case "clear":
		return parseCookiesClearArgs(args[1:])
	default:
		if strings.HasPrefix(args[0], "-") {
			return parseCookiesStatusArgs(args)
		}
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unknown cookies subcommand %q (expected status, import, or clear)",
			ErrInvalidArgs,
			redactFlagError(args[0]),
		)
	}
}

func parseCookiesStatusArgs(args []string) (ParsedCommand, error) {
	var flags CookiesFlags
	flags.Action = CookiesActionStatus
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("cookies status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "cookies"}, nil
	}
	if len(posArgs) > 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected positional argument %q for cookies status",
			ErrInvalidArgs,
			redactFlagError(posArgs[0]),
		)
	}
	return ParsedCommand{Kind: CommandCookies, Cookies: flags}, nil
}

func parseCookiesImportArgs(args []string) (ParsedCommand, error) {
	var flags CookiesFlags
	flags.Action = CookiesActionImport
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("cookies import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	fs.BoolVar(&flags.Replace, "replace", false, "replace existing runtime cookies instead of merging")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "cookies"}, nil
	}
	if len(posArgs) == 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: cookies import requires <cookie-file>", ErrInvalidArgs)
	}
	if len(posArgs) > 1 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected positional argument %q for cookies import",
			ErrInvalidArgs,
			redactFlagError(posArgs[1]),
		)
	}
	path, err := validateCookieFilePathArg(posArgs[0])
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.FilePath = path
	return ParsedCommand{Kind: CommandCookies, Cookies: flags}, nil
}

func parseCookiesClearArgs(args []string) (ParsedCommand, error) {
	var flags CookiesFlags
	flags.Action = CookiesActionClear
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("cookies clear", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	fs.Var(&optCookieDomainFlag{dst: &flags.Domain}, "domain", "domain filter for clearing runtime cookies")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "cookies"}, nil
	}
	if len(posArgs) > 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected positional argument %q for cookies clear",
			ErrInvalidArgs,
			redactFlagError(posArgs[0]),
		)
	}
	return ParsedCommand{Kind: CommandCookies, Cookies: flags}, nil
}

func validateCookieFilePathArg(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: cookie file path must not contain control characters", ErrInvalidArgs)
	}
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%w: cookie file path must not be empty", ErrInvalidArgs)
	}
	return raw, nil
}

func validateCookieDomainArg(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n \t") {
		return "", fmt.Errorf("%w: cookie domain must not contain whitespace or control characters", ErrInvalidFlag)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: cookie domain must not be empty", ErrInvalidFlag)
	}
	return trimmed, nil
}

type optCookieDomainFlag struct {
	dst *algebraic.Option[string]
}

func (f *optCookieDomainFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	v, _ := f.dst.Get()
	return v
}

func (f *optCookieDomainFlag) Set(raw string) error {
	clean, err := validateCookieDomainArg(raw)
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(clean)
	return nil
}

func runCookiesCommand(
	ctx context.Context,
	client *APIClient,
	flags CookiesFlags,
	jsonMode bool,
	readFile func(path string, maxBytes int64) ([]byte, error),
	out io.Writer,
	styler termstyle.Styler,
) error {
	switch flags.Action {
	case CookiesActionStatus:
		summary, err := client.GetHTTPCookies(ctx)
		if err != nil {
			return err
		}
		if jsonMode {
			return RenderJSON(out, summary)
		}
		return RenderCookieStoreSummary(out, summary, styler)
	case CookiesActionImport:
		return runCookiesImportCommand(ctx, client, flags, jsonMode, readFile, out, styler)
	case CookiesActionClear:
		return runCookiesClearCommand(ctx, client, flags, jsonMode, out, styler)
	default:
		return fmt.Errorf("%w: invalid cookies action %q", ErrInvalidArgs, flags.Action.String())
	}
}

func runCookiesImportCommand(
	ctx context.Context,
	client *APIClient,
	flags CookiesFlags,
	jsonMode bool,
	readFile func(path string, maxBytes int64) ([]byte, error),
	out io.Writer,
	styler termstyle.Styler,
) error {
	if readFile == nil {
		return fmt.Errorf("%w: file reader is not configured for cookies import", ErrInvalidAPIConfig)
	}
	raw, err := readFile(flags.FilePath, MaxAPICookieFileBytes)
	if err != nil {
		return fmt.Errorf("read cookie file %q: %w", redact.Text(flags.FilePath), err)
	}
	if int64(len(raw)) > MaxAPICookieFileBytes {
		return fmt.Errorf("%w: cookie file %q exceeds %d bytes", ErrFileTooLarge, redact.Text(flags.FilePath), MaxAPICookieFileBytes)
	}
	content := string(raw)
	if strings.TrimSpace(content) == "" {
		return fmt.Errorf("%w: cookie file %q is empty", ErrInvalidArgs, redact.Text(flags.FilePath))
	}
	mode := "merge"
	if flags.Replace {
		mode = "replace"
	}
	resp, err := client.ImportHTTPCookies(ctx, ImportHTTPCookiesRequest{
		Content: content,
		Mode:    mode,
	})
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, resp)
	}
	if _, err := fmt.Fprintf(out, "%s %d cookie(s) (mode: %s)\n", styler.Success("Imported"), resp.Imported, mode); err != nil {
		return err
	}
	return RenderCookieStoreSummary(out, resp.Summary, styler)
}

func runCookiesClearCommand(
	ctx context.Context,
	client *APIClient,
	flags CookiesFlags,
	jsonMode bool,
	out io.Writer,
	styler termstyle.Styler,
) error {
	domain, hasDomain := flags.Domain.Get()
	resp, err := client.ClearHTTPCookies(ctx, domain)
	if err != nil {
		return err
	}
	if jsonMode {
		return RenderJSON(out, resp)
	}
	if hasDomain {
		if _, err := fmt.Fprintf(out, "%s %d runtime cookie(s) for %s\n", styler.Success("Cleared"), resp.Cleared, redact.Text(domain)); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(out, "%s %d runtime cookie(s)\n", styler.Success("Cleared"), resp.Cleared); err != nil {
			return err
		}
	}
	return RenderCookieStoreSummary(out, resp.Summary, styler)
}

// RenderCookieStoreSummary 以脱敏表格形式渲染双层 HTTP Cookie 域名统计（绝不输出任何明文 Cookie 值）。
func RenderCookieStoreSummary(w io.Writer, summary CookieStoreSummaryDTO, styler termstyle.Styler) error {
	if w == nil {
		return nil
	}
	var b strings.Builder
	fmt.Fprintf(
		&b,
		"%s total=%d (file=%d, runtime=%d)\n",
		styler.Bold("HTTP Cookies:"),
		summary.TotalCount,
		summary.FileCount,
		summary.RuntimeCount,
	)
	if len(summary.Domains) == 0 {
		fmt.Fprintln(&b, styler.Muted("No HTTP cookies loaded."))
		_, err := io.WriteString(w, b.String())
		return err
	}

	const (
		colDomain  = 28
		colNum     = 7
		colSources = 14
	)
	header := padRight("DOMAIN", colDomain) + " " +
		padLeft("COUNT", colNum) + " " +
		padLeft("SECURE", colNum) + " " +
		padLeft("HTTPONLY", colNum+1) + " " +
		padLeft("SESSION", colNum) + " " +
		padLeft("EXPIRED", colNum) + "  " +
		padRight("SOURCES", colSources) + " NAMES"
	b.WriteString(styler.Bold(header))
	b.WriteByte('\n')

	for _, d := range summary.Domains {
		sources := "-"
		if len(d.Sources) > 0 {
			sources = redact.Text(strings.Join(d.Sources, ","))
		}
		names := "-"
		if len(d.Names) > 0 {
			names = redact.Text(strings.Join(d.Names, ", "))
		}
		b.WriteString(padRight(redact.Text(d.Domain), colDomain))
		b.WriteByte(' ')
		b.WriteString(padLeft(strconv.Itoa(d.Count), colNum))
		b.WriteByte(' ')
		b.WriteString(padLeft(strconv.Itoa(d.SecureCount), colNum))
		b.WriteByte(' ')
		b.WriteString(padLeft(strconv.Itoa(d.HTTPOnlyCount), colNum+1))
		b.WriteByte(' ')
		b.WriteString(padLeft(strconv.Itoa(d.SessionCount), colNum))
		b.WriteByte(' ')
		b.WriteString(padLeft(strconv.Itoa(d.ExpiredCount), colNum))
		b.WriteString("  ")
		b.WriteString(padRight(sources, colSources))
		b.WriteByte(' ')
		b.WriteString(names)
		b.WriteByte('\n')
	}
	_, err := io.WriteString(w, b.String())
	return err
}
