package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/termstyle"
)

const (
	DefaultAPIURL         = "http://127.0.0.1:6800"
	DefaultAPITimeout     = 15 * time.Second
	DefaultTUIRefresh     = time.Second
	DefaultListLimit      = 50
	nativeAPIV1PathSuffix = "/kakera/api/v1"

	EnvAPIURL = "KAKERA_API_URL"
	EnvSecret = "KAKERA_SECRET"

	minAPITimeout = 100 * time.Millisecond
	maxAPITimeout = 10 * time.Minute
	minTUIRefresh = 100 * time.Millisecond
	maxTUIRefresh = time.Hour
	maxListLimit  = 1000
	maxListOffset = 1_000_000
)

type ClientFlags struct {
	APIURL  algebraic.Option[string]
	Token   algebraic.Option[string]
	JSON    bool
	Color   termstyle.ColorMode
	Timeout algebraic.Option[algebraic.Duration]
}

func (f ClientFlags) ResolveAPIURL(lookupEnv func(string) (string, bool)) (string, error) {
	if v, ok := f.APIURL.Get(); ok {
		return normalizeAPIURL(v)
	}
	if lookupEnv != nil {
		if envVal, ok := lookupEnv(EnvAPIURL); ok && strings.TrimSpace(envVal) != "" {
			return normalizeAPIURL(envVal)
		}
	}
	return DefaultAPIURL, nil
}

func (f ClientFlags) ResolveToken(lookupEnv func(string) (string, bool)) (string, error) {
	if v, ok := f.Token.Get(); ok {
		if strings.ContainsAny(v, "\x00\r\n") {
			return "", fmt.Errorf("%w: token must not contain control characters", ErrInvalidFlag)
		}
		return v, nil
	}
	if lookupEnv != nil {
		if envVal, ok := lookupEnv(EnvSecret); ok && envVal != "" {
			if strings.ContainsAny(envVal, "\x00\r\n") {
				return "", fmt.Errorf("%w: %s must not contain control characters", ErrInvalidAPIConfig, EnvSecret)
			}
			return envVal, nil
		}
	}
	return "", nil
}

func (f ClientFlags) ResolveTimeout() time.Duration {
	if d, ok := f.Timeout.Get(); ok && d.IsPositive() {
		return d.Std()
	}
	return DefaultAPITimeout
}

func (f ClientFlags) ResolveColorEnabled(isTTY bool, lookupEnv func(string) (string, bool)) bool {
	mode := f.Color
	if !mode.IsValid() {
		mode = termstyle.ColorModeAuto
	}
	return termstyle.ResolveColorEnabled(mode, isTTY, lookupEnv)
}

type AddFlags struct {
	Client           ClientFlags
	URIs             []string
	Category         algebraic.Option[string]
	Tags             []string
	Position         algebraic.Option[int]
	Paused           algebraic.Option[bool]
	Dir              algebraic.Option[string]
	Out              algebraic.Option[string]
	Headers          []string
	LoadCookies      algebraic.Option[string]
	Split            algebraic.Option[int]
	MaxDownloadLimit algebraic.Option[option.ByteRate]
	ProxyOverride    algebraic.Option[option.ProxyOverride]
	BTSequential     algebraic.Option[bool]
	CheckCertificate algebraic.Option[bool]
}

type LSFlags struct {
	Client        ClientFlags
	Query         string
	State         string
	Protocol      string
	Category      algebraic.Option[string]
	Uncategorized bool
	Tags          []string
	Untagged      bool
	Limit         algebraic.Option[int]
	Offset        algebraic.Option[int]
}

type StatusFlags struct {
	Client ClientFlags
	ID     string
}

type PauseFlags struct {
	Client ClientFlags
	ID     string
	Force  bool
}

type ResumeFlags struct {
	Client ClientFlags
	ID     string
}

type HotSwapFlags struct {
	Client  ClientFlags
	ID      string
	URIs    []string
	Headers []string
}

type TUIFlags struct {
	Client  ClientFlags
	Refresh algebraic.Option[algebraic.Duration]
}

func (f TUIFlags) ResolveRefresh() time.Duration {
	if d, ok := f.Refresh.Get(); ok && d.IsPositive() {
		return d.Std()
	}
	return DefaultTUIRefresh
}

type clientDeferredErrs struct {
	tokenErr  error
	urlErr    error
	headerErr error
	proxyErr  error
}

func (d *clientDeferredErrs) first() error {
	if d.tokenErr != nil {
		return d.tokenErr
	}
	if d.urlErr != nil {
		return d.urlErr
	}
	if d.headerErr != nil {
		return d.headerErr
	}
	return d.proxyErr
}

func registerClientFlags(fs *flag.FlagSet, c *ClientFlags, deferred *clientDeferredErrs) {
	c.Color = termstyle.ColorModeAuto
	fs.Var(&optAPIURLFlag{dst: &c.APIURL, deferredErr: &deferred.urlErr}, "api-url", "Kakera server base URL (/kakera/api/v1 appended automatically)")
	tokVal := &clientTokenFlagValue{dst: &c.Token, deferredErr: &deferred.tokenErr}
	fs.Var(tokVal, "token", "API authentication bearer token")
	fs.Var(tokVal, "secret", "alias for --token")
	fs.BoolVar(&c.JSON, "json", false, "emit machine-readable JSON output")
	fs.Var(&colorModeFlagValue{dst: &c.Color}, "color", "color output mode: auto, always, never")
	fs.Var(&optDurationFlag{dst: &c.Timeout, min: minAPITimeout, max: maxAPITimeout}, "timeout", "HTTP request timeout")
}

func parseAddArgs(args []string) (ParsedCommand, error) {
	var flags AddFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	dirFlag := &optStringFlag{dst: &flags.Dir}
	fs.Var(dirFlag, "dir", "download target directory")
	fs.Var(dirFlag, "d", "shorthand for --dir")
	outFlag := &optStringFlag{dst: &flags.Out}
	fs.Var(outFlag, "out", "output filename")
	fs.Var(outFlag, "o", "shorthand for --out")
	hdrFlag := &headerListFlag{dst: &flags.Headers, deferredErr: &deferred.headerErr}
	fs.Var(hdrFlag, "header", "custom HTTP request header (repeatable)")
	fs.Var(hdrFlag, "H", "shorthand for --header")
	fs.Var(&optStringFlag{dst: &flags.LoadCookies}, "load-cookies", "path to Netscape/JSON cookie file")
	splitFlag := &optIntFlag{dst: &flags.Split, min: 1, max: option.MaxSplit}
	fs.Var(splitFlag, "split", "number of download connections")
	fs.Var(splitFlag, "s", "shorthand for --split")
	fs.Var(&optByteRateFlag{dst: &flags.MaxDownloadLimit}, "max-download-limit", "per-task download speed limit")
	fs.Var(&optProxyOverrideFlag{dst: &flags.ProxyOverride, deferredErr: &deferred.proxyErr}, "proxy-override", "per-task proxy override (direct or proxy URL)")
	fs.Var(&optBoolFlag{dst: &flags.BTSequential}, "bt-sequential", "download BitTorrent pieces sequentially")
	fs.Var(&optBoolFlag{dst: &flags.CheckCertificate}, "check-certificate", "verify TLS certificates")
	fs.Var(&optIntFlag{dst: &flags.Position, min: 0, max: math.MaxInt}, "position", "queue insertion position (>= 0)")
	fs.Var(&optBoolFlag{dst: &flags.Paused}, "paused", "add task in paused state")
	fs.Var(&optCategoryFlag{dst: &flags.Category}, "category", "task category name")
	fs.Var(&tagListFlag{dst: &flags.Tags}, "tag", "task tag (repeatable or comma-separated)")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "add"}, nil
	}
	uris, err := validatePositionalURIs("add", posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.URIs = uris
	return ParsedCommand{Kind: CommandAdd, Add: flags}, nil
}

func parseLSArgs(args []string) (ParsedCommand, error) {
	var flags LSFlags
	var deferred clientDeferredErrs
	var queryOpt algebraic.Option[string]
	fs := flag.NewFlagSet("ls", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	qFlag := &optStringFlag{dst: &queryOpt, allowEmpty: true}
	fs.Var(qFlag, "q", "search query matching task ID, name, or URI")
	fs.Var(&stateFilterFlag{dst: &flags.State}, "state", "filter by task state")
	fs.Var(&protocolFilterFlag{dst: &flags.Protocol}, "protocol", "filter by task protocol")
	fs.Var(&optCategoryFlag{dst: &flags.Category}, "category", "filter by task category")
	fs.BoolVar(&flags.Uncategorized, "uncategorized", false, "filter uncategorized tasks")
	fs.Var(&tagListFlag{dst: &flags.Tags}, "tag", "filter by tag (repeatable or comma-separated, AND)")
	fs.BoolVar(&flags.Untagged, "untagged", false, "filter untagged tasks")
	fs.Var(&optIntFlag{dst: &flags.Limit, min: 1, max: maxListLimit}, "limit", "maximum tasks to return")
	fs.Var(&optIntFlag{dst: &flags.Offset, min: 0, max: maxListOffset}, "offset", "pagination offset")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "ls"}, nil
	}
	if len(posArgs) > 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected positional argument %q for ls",
			ErrInvalidArgs,
			redactFlagError(posArgs[0]),
		)
	}
	if flags.Category.IsSome() && flags.Uncategorized {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: --category and --uncategorized are mutually exclusive", ErrInvalidFlag)
	}
	if len(flags.Tags) > 0 && flags.Untagged {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: --tag and --untagged are mutually exclusive", ErrInvalidFlag)
	}
	flags.Query, _ = queryOpt.Get()
	return ParsedCommand{Kind: CommandLS, LS: flags}, nil
}

func parseStatusArgs(args []string) (ParsedCommand, error) {
	var flags StatusFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "status"}, nil
	}
	id, err := validateSingleTaskIDArg("status", posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.ID = id
	return ParsedCommand{Kind: CommandStatus, Status: flags}, nil
}

func parsePauseArgs(args []string) (ParsedCommand, error) {
	var flags PauseFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("pause", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	fs.BoolVar(&flags.Force, "force", false, "force immediate pause without waiting")
	fs.BoolVar(&flags.Force, "f", false, "shorthand for --force")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "pause"}, nil
	}
	id, err := validateSingleTaskIDArg("pause", posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.ID = id
	return ParsedCommand{Kind: CommandPause, Pause: flags}, nil
}

func parseResumeArgs(args []string) (ParsedCommand, error) {
	var flags ResumeFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "resume"}, nil
	}
	id, err := validateSingleTaskIDArg("resume", posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.ID = id
	return ParsedCommand{Kind: CommandResume, Resume: flags}, nil
}

func parseHotSwapArgs(args []string) (ParsedCommand, error) {
	var flags HotSwapFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("hotswap", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)

	hdrFlag := &headerListFlag{dst: &flags.Headers, deferredErr: &deferred.headerErr}
	fs.Var(hdrFlag, "header", "replacement HTTP request header (repeatable)")
	fs.Var(hdrFlag, "H", "shorthand for --header")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "hotswap"}, nil
	}
	if len(posArgs) < 2 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: hotswap requires <id> and at least one <uri>", ErrInvalidArgs)
	}
	id, err := parseCLIValidTaskID(posArgs[0])
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	uris, err := validatePositionalURIs("hotswap", posArgs[1:])
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.ID = id
	flags.URIs = uris
	return ParsedCommand{Kind: CommandHotSwap, HotSwap: flags}, nil
}

func parseTUIArgs(args []string) (ParsedCommand, error) {
	var flags TUIFlags
	var deferred clientDeferredErrs
	fs := flag.NewFlagSet("tui", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerClientFlags(fs, &flags.Client, &deferred)
	fs.Var(&optDurationFlag{dst: &flags.Refresh, min: minTUIRefresh, max: maxTUIRefresh}, "refresh", "polling refresh interval")

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "tui"}, nil
	}
	if len(posArgs) > 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected positional argument %q for tui",
			ErrInvalidArgs,
			redactFlagError(posArgs[0]),
		)
	}
	return ParsedCommand{Kind: CommandTUI, TUI: flags}, nil
}

type boolFlagChecker interface {
	IsBoolFlag() bool
}

func parseClientFlagSet(fs *flag.FlagSet, args []string, deferred *clientDeferredErrs) (posArgs []string, helpRequested bool, err error) {
	flagArgs, posArgs := splitInterleavedArgs(fs, args)
	if parseErr := fs.Parse(flagArgs); parseErr != nil {
		if errors.Is(parseErr, flag.ErrHelp) {
			return nil, true, nil
		}
		return nil, false, fmt.Errorf("%w: %s", ErrInvalidFlag, redactFlagError(parseErr.Error()))
	}
	if deferred != nil {
		if derr := deferred.first(); derr != nil {
			return nil, false, derr
		}
	}
	if fs.NArg() > 0 {
		posArgs = append(fs.Args(), posArgs...)
	}
	return posArgs, false, nil
}

func splitInterleavedArgs(fs *flag.FlagSet, args []string) (flagArgs, posArgs []string) {
	for i := 0; i < len(args); {
		arg := args[i]
		if arg == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			posArgs = append(posArgs, arg)
			i++
			continue
		}
		flagArgs = append(flagArgs, arg)
		if strings.HasPrefix(arg, "---") || strings.ContainsRune(arg, '=') {
			i++
			continue
		}
		name := strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-")
		if name == "h" || name == "help" {
			i++
			continue
		}
		fl := fs.Lookup(name)
		if fl == nil {
			i++
			continue
		}
		if bf, ok := fl.Value.(boolFlagChecker); ok && bf.IsBoolFlag() {
			i++
			continue
		}
		if i+1 < len(args) {
			flagArgs = append(flagArgs, args[i+1])
			i += 2
			continue
		}
		i++
	}
	return flagArgs, posArgs
}

func validateSingleTaskIDArg(cmd string, posArgs []string) (string, error) {
	if len(posArgs) == 0 {
		return "", fmt.Errorf("%w: %s requires <id>", ErrInvalidArgs, cmd)
	}
	if len(posArgs) > 1 {
		return "", fmt.Errorf("%w: unexpected positional argument %q for %s", ErrInvalidArgs, redactFlagError(posArgs[1]), cmd)
	}
	return parseCLIValidTaskID(posArgs[0])
}

func parseCLIValidTaskID(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: task id must not contain control characters", ErrInvalidArgs)
	}
	normalized := strings.ToLower(strings.TrimSpace(raw))
	id, err := task.ParseTaskID(normalized)
	if err != nil {
		return "", fmt.Errorf("%w: invalid task id %q (expected 16 lowercase hex characters)", ErrInvalidArgs, redactFlagError(raw))
	}
	return id.String(), nil
}

func validatePositionalURIs(cmd string, rawURIs []string) ([]string, error) {
	if len(rawURIs) == 0 {
		return nil, fmt.Errorf("%w: %s requires at least one <uri>", ErrInvalidArgs, cmd)
	}
	uris := make([]string, 0, len(rawURIs))
	for _, raw := range rawURIs {
		if strings.ContainsAny(raw, "\x00\r\n") {
			return nil, fmt.Errorf("%w: uri must not contain control characters", ErrInvalidArgs)
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, fmt.Errorf("%w: uri must not be empty", ErrInvalidArgs)
		}
		uris = append(uris, trimmed)
	}
	return uris, nil
}

func normalizeAPIURL(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: --api-url must not contain control characters", ErrInvalidFlag)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: --api-url must not be empty", ErrInvalidFlag)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed == nil {
		return "", fmt.Errorf("%w: invalid --api-url %q", ErrInvalidFlag, redactFlagError(trimmed))
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("%w: --api-url must use http:// or https:// with a non-empty host", ErrInvalidFlag)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%w: --api-url must not include query parameters or fragments", ErrInvalidFlag)
	}
	stripTrailingNativeAPIV1Path(parsed)
	return strings.TrimRight(parsed.String(), "/"), nil
}

func stripTrailingNativeAPIV1Path(u *url.URL) {
	trimmedPath := strings.TrimRight(u.Path, "/")
	beforePath, ok := strings.CutSuffix(trimmedPath, nativeAPIV1PathSuffix)
	if !ok {
		return
	}
	if u.RawPath != "" {
		trimmedRaw := strings.TrimRight(u.RawPath, "/")
		beforeRaw, rawOK := strings.CutSuffix(trimmedRaw, nativeAPIV1PathSuffix)
		if !rawOK {
			return
		}
		cleanRaw := strings.TrimRight(beforeRaw, "/")
		if slashDiff := len(beforeRaw) - len(cleanRaw); slashDiff <= len(beforePath) {
			u.RawPath = cleanRaw
			u.Path = beforePath[:len(beforePath)-slashDiff]
		}
		return
	}
	u.Path = strings.TrimRight(beforePath, "/")
}

type optAPIURLFlag struct {
	dst         *algebraic.Option[string]
	deferredErr *error
}

func (f *optAPIURLFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	v, _ := f.dst.Get()
	return v
}

func (f *optAPIURLFlag) Set(raw string) error {
	normalized, err := normalizeAPIURL(raw)
	if err != nil {
		if f.deferredErr != nil && *f.deferredErr == nil {
			*f.deferredErr = err
		}
		return nil
	}
	if f.deferredErr != nil && *f.deferredErr != nil {
		return nil
	}
	*f.dst = algebraic.Some(normalized)
	return nil
}

type clientTokenFlagValue struct {
	dst         *algebraic.Option[string]
	deferredErr *error
}

func (f *clientTokenFlagValue) String() string {
	return ""
}

func (f *clientTokenFlagValue) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		if f.deferredErr != nil && *f.deferredErr == nil {
			*f.deferredErr = fmt.Errorf("%w: --token must not contain control characters", ErrInvalidFlag)
		}
		return nil
	}
	if f.deferredErr != nil && *f.deferredErr != nil {
		return nil
	}
	*f.dst = algebraic.Some(raw)
	return nil
}

type colorModeFlagValue struct {
	dst *termstyle.ColorMode
}

func (f *colorModeFlagValue) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return f.dst.String()
}

func (f *colorModeFlagValue) Set(raw string) error {
	mode, err := termstyle.ParseColorMode(raw)
	if err != nil {
		return err
	}
	*f.dst = mode
	return nil
}

type optDurationFlag struct {
	dst *algebraic.Option[algebraic.Duration]
	min time.Duration
	max time.Duration
}

func (f *optDurationFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return v.String()
	}
	return ""
}

func (f *optDurationFlag) Set(raw string) error {
	d, err := algebraic.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	if d.Std() < f.min || d.Std() > f.max {
		return fmt.Errorf("duration %s out of range [%s, %s]", d.Std(), f.min, f.max)
	}
	*f.dst = algebraic.Some(d)
	return nil
}

type headerListFlag struct {
	dst         *[]string
	deferredErr *error
}

func (f *headerListFlag) String() string {
	return ""
}

func (f *headerListFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		if f.deferredErr != nil && *f.deferredErr == nil {
			*f.deferredErr = fmt.Errorf("%w: --header must not contain control characters", ErrInvalidFlag)
		}
		return nil
	}
	name, _, hasColon := strings.Cut(raw, ":")
	if !hasColon || !isValidHTTPHeaderName(strings.TrimSpace(name)) {
		if f.deferredErr != nil && *f.deferredErr == nil {
			*f.deferredErr = fmt.Errorf("%w: --header must use \"Name: value\" format", ErrInvalidFlag)
		}
		return nil
	}
	if f.deferredErr != nil && *f.deferredErr != nil {
		return nil
	}
	*f.dst = append(*f.dst, raw)
	return nil
}

func isValidHTTPHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0 {
			continue
		}
		return false
	}
	return true
}

type stateFilterFlag struct {
	dst *string
}

func (f *stateFilterFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return *f.dst
}

func (f *stateFilterFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	parts := strings.Split(raw, ",")
	normalized := make([]string, 0, len(parts))
	for _, part := range parts {
		tok := strings.ToLower(strings.TrimSpace(part))
		switch tok {
		case "waiting":
			tok = task.StatePending.String()
		case "complete":
			tok = task.StateCompleted.String()
		}
		st, err := task.ParseTaskStateKind(tok)
		if err != nil {
			return fmt.Errorf("unknown task state %q", tok)
		}
		normalized = append(normalized, st.String())
	}
	*f.dst = strings.Join(normalized, ",")
	return nil
}

type protocolFilterFlag struct {
	dst *string
}

func (f *protocolFilterFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return *f.dst
}

func (f *protocolFilterFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	parts := strings.Split(raw, ",")
	normalized := make([]string, 0, len(parts))
	for _, part := range parts {
		tok := strings.ToLower(strings.TrimSpace(part))
		p, err := task.ParseProtocol(tok)
		if err != nil {
			return fmt.Errorf("unknown protocol %q", tok)
		}
		normalized = append(normalized, p.String())
	}
	*f.dst = strings.Join(normalized, ",")
	return nil
}
