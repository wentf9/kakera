package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
)

const (
	minRPCListenPort = 0
	maxRPCListenPort = 65535
)

//kakera:failclosed
type CommandKind uint8

const (
	CommandInvalid CommandKind = iota
	CommandServe
	CommandImportSession
	CommandAdd
	CommandAddTorrent
	CommandAddMetalink
	CommandLS
	CommandStatus
	CommandPause
	CommandResume
	CommandRetry
	CommandRecheck
	CommandFinish
	CommandRM
	CommandHotSwap
	CommandConfig
	CommandCookies
	CommandBTBans
	CommandCategory
	CommandTag
	CommandWatch
	CommandRSS
	CommandTUI
	CommandDownload
	CommandVersion
	CommandHelp
)

func (k CommandKind) IsValid() bool {
	switch k {
	case CommandServe,
		CommandImportSession,
		CommandAdd,
		CommandAddTorrent,
		CommandAddMetalink,
		CommandLS,
		CommandStatus,
		CommandPause,
		CommandResume,
		CommandRetry,
		CommandRecheck,
		CommandFinish,
		CommandRM,
		CommandHotSwap,
		CommandConfig,
		CommandCookies,
		CommandBTBans,
		CommandCategory,
		CommandTag,
		CommandWatch,
		CommandRSS,
		CommandTUI,
		CommandDownload,
		CommandVersion,
		CommandHelp:
		return true
	default:
		return false
	}
}

func (k CommandKind) String() string {
	switch k {
	case CommandServe:
		return "serve"
	case CommandImportSession:
		return "import-session"
	case CommandAdd:
		return "add"
	case CommandAddTorrent:
		return "add-torrent"
	case CommandAddMetalink:
		return "add-metalink"
	case CommandLS:
		return "ls"
	case CommandStatus:
		return "status"
	case CommandPause:
		return "pause"
	case CommandResume:
		return "resume"
	case CommandRetry:
		return "retry"
	case CommandRecheck:
		return "recheck"
	case CommandFinish:
		return "finish"
	case CommandRM:
		return "rm"
	case CommandHotSwap:
		return "hotswap"
	case CommandConfig:
		return "config"
	case CommandCookies:
		return "cookies"
	case CommandBTBans:
		return "bt-bans"
	case CommandCategory:
		return "category"
	case CommandTag:
		return "tag"
	case CommandWatch:
		return "watch"
	case CommandRSS:
		return "rss"
	case CommandTUI:
		return "tui"
	case CommandDownload:
		return "get"
	case CommandVersion:
		return "version"
	case CommandHelp:
		return "help"
	default:
		return "invalid"
	}
}

type ServeFlags struct {
	ConfigPath             algebraic.Option[string]
	Dir                    algebraic.Option[string]
	TempDir                algebraic.Option[string]
	StateDir               algebraic.Option[string]
	RPCListenAddr          algebraic.Option[string]
	RPCListenPort          algebraic.Option[int]
	RPCSecret              secret.Box
	RPCSecretSet           bool
	LogLevel               algebraic.Option[string]
	LogFormat              algebraic.Option[string]
	LogFile                algebraic.Option[string]
	MaxConcurrentDownloads algebraic.Option[int]
	AllowOriginAll         algebraic.Option[bool]
	WebUI                  algebraic.Option[bool]
	WebUIDir               algebraic.Option[string]
}

type ImportSessionFlags struct {
	SessionPath string
	ConfigPath  algebraic.Option[string]
	Dir         algebraic.Option[string]
	TempDir     algebraic.Option[string]
	StateDir    algebraic.Option[string]
	LogLevel    algebraic.Option[string]
	LogFormat   algebraic.Option[string]
	DryRun      bool
}

type ParsedCommand struct {
	Kind          CommandKind
	Serve         ServeFlags
	ImportSession ImportSessionFlags
	Add           AddFlags
	AddTorrent    AddTorrentFlags
	AddMetalink   AddMetalinkFlags
	LS            LSFlags
	Status        StatusFlags
	Pause         PauseFlags
	Resume        ResumeFlags
	Retry         RetryFlags
	Recheck       RecheckFlags
	Finish        FinishFlags
	RM            RMFlags
	HotSwap       HotSwapFlags
	Config        ConfigFlags
	Cookies       CookiesFlags
	BTBans        BTBansFlags
	Category      CategoryFlags
	Tag           TagFlags
	Watch         WatchFlags
	RSS           RSSFlags
	TUI           TUIFlags
	Download      DirectFlags
	HelpTopic     string
}

func (c ParsedCommand) Usage(progName string) string {
	switch c.HelpTopic {
	case "serve":
		return FormatServeUsage(progName)
	case "import-session":
		return FormatImportSessionUsage(progName)
	case "add":
		return FormatAddUsage(progName)
	case "add-torrent":
		return FormatAddTorrentUsage(progName)
	case "add-metalink":
		return FormatAddMetalinkUsage(progName)
	case "ls":
		return FormatLSUsage(progName)
	case "status":
		return FormatStatusUsage(progName)
	case "pause":
		return FormatPauseUsage(progName)
	case "resume":
		return FormatResumeUsage(progName)
	case "retry":
		return FormatRetryUsage(progName)
	case "recheck":
		return FormatRecheckUsage(progName)
	case "finish":
		return FormatFinishUsage(progName)
	case "rm":
		return FormatRMUsage(progName)
	case "hotswap":
		return FormatHotSwapUsage(progName)
	case "config":
		return FormatConfigUsage(progName)
	case "cookies":
		return FormatCookiesUsage(progName)
	case "bt-bans":
		return FormatBTBansUsage(progName)
	case "category":
		return FormatCategoryUsage(progName)
	case "tag":
		return FormatTagUsage(progName)
	case "watch":
		return FormatWatchUsage(progName)
	case "rss":
		return FormatRSSUsage(progName)
	case "tui":
		return FormatTUIUsage(progName)
	case "get":
		return FormatDirectUsage(progName)
	default:
		return FormatUsage(progName)
	}
}

func ParseArgs(args []string) (ParsedCommand, error) {
	if len(args) == 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: missing command (run \"kakera help\" for usage)", ErrInvalidArgs)
	}

	switch args[0] {
	case "serve":
		return parseServeArgs(args[1:])
	case "import-session":
		return parseImportSessionArgs(args[1:])
	case "add":
		return parseAddArgs(args[1:])
	case "add-torrent":
		return parseAddTorrentArgs(args[1:])
	case "add-metalink":
		return parseAddMetalinkArgs(args[1:])
	case "ls":
		return parseLSArgs(args[1:])
	case "status":
		return parseStatusArgs(args[1:])
	case "pause":
		return parsePauseArgs(args[1:])
	case "resume":
		return parseResumeArgs(args[1:])
	case "retry":
		return parseRetryArgs(args[1:])
	case "recheck":
		return parseRecheckArgs(args[1:])
	case "finish":
		return parseFinishArgs(args[1:])
	case "rm":
		return parseRMArgs(args[1:])
	case "hotswap":
		return parseHotSwapArgs(args[1:])
	case "config":
		return parseConfigArgs(args[1:])
	case "cookies":
		return parseCookiesArgs(args[1:])
	case "bt-bans":
		return parseBTBansArgs(args[1:])
	case "category":
		return parseCategoryArgs(args[1:])
	case "tag":
		return parseTagArgs(args[1:])
	case "watch":
		return parseWatchArgs(args[1:])
	case "rss":
		return parseRSSArgs(args[1:])
	case "tui":
		return parseTUIArgs(args[1:])
	case "get":
		return parseDirectDownloadArgs(args[1:])
	case "version", "--version", "-v", "-version":
		return parseVersionArgs(args[0], args[1:])
	case "help", "--help", "-h", "-help":
		return parseHelpArgs(args[0], args[1:])
	default:
		if isDirectDownloadInvocation(args) {
			return parseDirectDownloadArgs(args)
		}
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: %q", ErrUnknownCommand, redactFlagError(args[0]))
	}
}

func parseVersionArgs(cmd string, rest []string) (ParsedCommand, error) {
	if len(rest) == 0 {
		return ParsedCommand{Kind: CommandVersion}, nil
	}
	if cmd == "version" && len(rest) == 1 && isHelpFlag(rest[0]) {
		return ParsedCommand{Kind: CommandHelp}, nil
	}
	return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
		"%w: unexpected argument %q for %s",
		ErrInvalidArgs,
		redactFlagError(rest[0]),
		cmd,
	)
}

func parseHelpArgs(cmd string, rest []string) (ParsedCommand, error) {
	if len(rest) == 0 {
		return ParsedCommand{Kind: CommandHelp}, nil
	}
	if cmd != "help" {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected argument %q for %s",
			ErrInvalidArgs,
			redactFlagError(rest[0]),
			cmd,
		)
	}
	if len(rest) > 1 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected argument %q for help",
			ErrInvalidArgs,
			redactFlagError(rest[1]),
		)
	}
	switch rest[0] {
	case "serve", "import-session", "add", "add-torrent", "add-metalink",
		"ls", "status", "pause", "resume", "retry", "recheck", "finish",
		"rm", "hotswap", "config", "cookies", "bt-bans", "category", "tag",
		"watch", "rss", "tui", "get":
		return ParsedCommand{Kind: CommandHelp, HelpTopic: rest[0]}, nil
	case "version", "help":
		return ParsedCommand{Kind: CommandHelp}, nil
	default:
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unknown help topic %q",
			ErrUnknownCommand,
			redactFlagError(rest[0]),
		)
	}
}

func parseServeArgs(args []string) (ParsedCommand, error) {
	var flags ServeFlags
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	secretVal := &secretFlagValue{box: &flags.RPCSecret, set: &flags.RPCSecretSet}
	registerServeFlags(fs, &flags, secretVal)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ParsedCommand{Kind: CommandHelp, HelpTopic: "serve"}, nil
		}
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: %s", ErrInvalidFlag, redactFlagError(err.Error()))
	}
	if secretVal.err != nil {
		return ParsedCommand{Kind: CommandInvalid}, secretVal.err
	}
	if fs.NArg() > 0 {
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf(
			"%w: unexpected positional argument %q for serve",
			ErrInvalidArgs,
			redactFlagError(fs.Arg(0)),
		)
	}
	if flags.WebUIDir.IsSome() && flags.WebUI.IsNone() {
		flags.WebUI = algebraic.Some(true)
	}
	return ParsedCommand{Kind: CommandServe, Serve: flags}, nil
}

func registerServeFlags(fs *flag.FlagSet, f *ServeFlags, secretVal *secretFlagValue) {
	cfgFlag := &optStringFlag{dst: &f.ConfigPath}
	fs.Var(cfgFlag, "config", "path to YAML configuration file")
	fs.Var(cfgFlag, "c", "shorthand for --config")

	dirFlag := &optStringFlag{dst: &f.Dir}
	fs.Var(dirFlag, "dir", "default download target directory")
	fs.Var(dirFlag, "d", "shorthand for --dir")

	fs.Var(&optStringFlag{dst: &f.TempDir}, "temp-dir", "temporary directory for in-progress downloads")
	fs.Var(&optStringFlag{dst: &f.StateDir}, "state-dir", "directory for SQLite state database")
	fs.Var(&optStringFlag{dst: &f.RPCListenAddr, trim: true}, "rpc-listen-addr", "RPC server bind address")
	fs.Var(&optIntFlag{dst: &f.RPCListenPort, min: minRPCListenPort, max: maxRPCListenPort}, "rpc-listen-port", "RPC server bind port (0-65535)")
	fs.Var(secretVal, "rpc-secret", "RPC authentication secret token (empty string disables)")
	fs.Var(&optLogLevelFlag{dst: &f.LogLevel}, "log-level", "log level (debug, info, warn, error)")
	fs.Var(&optLogFormatFlag{dst: &f.LogFormat}, "log-format", "log output format (text, json)")
	fs.Var(&optStringFlag{dst: &f.LogFile, allowEmpty: true}, "log-file", "log output file path (empty for stderr)")
	fs.Var(&optIntFlag{dst: &f.MaxConcurrentDownloads, min: 1, max: option.MaxConcurrentDownloadsCap}, "max-concurrent-downloads", "maximum concurrent active downloads")
	fs.Var(&optBoolFlag{dst: &f.AllowOriginAll}, "rpc-allow-origin-all", "allow all CORS origins for RPC requests")
	fs.Var(&optBoolFlag{dst: &f.WebUI}, "web-ui", "serve embedded or external AriaNg WebUI on the RPC port")
	fs.Var(&optStringFlag{dst: &f.WebUIDir}, "web-ui-dir", "external AriaNg WebUI directory path (implies --web-ui)")
}

func parseImportSessionArgs(args []string) (ParsedCommand, error) {
	var flags ImportSessionFlags
	var inputOpt algebraic.Option[string]

	fs := flag.NewFlagSet("import-session", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerImportSessionFlags(fs, &flags, &inputOpt)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ParsedCommand{Kind: CommandHelp, HelpTopic: "import-session"}, nil
		}
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: %s", ErrInvalidFlag, redactFlagError(err.Error()))
	}

	sessionPath, err := resolveImportSessionPath(inputOpt, fs.Args())
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.SessionPath = sessionPath
	return ParsedCommand{Kind: CommandImportSession, ImportSession: flags}, nil
}

func registerImportSessionFlags(fs *flag.FlagSet, f *ImportSessionFlags, inputOpt *algebraic.Option[string]) {
	inputFlag := &optStringFlag{dst: inputOpt}
	fs.Var(inputFlag, "input", "path to aria2.session file")
	fs.Var(inputFlag, "i", "shorthand for --input")

	cfgFlag := &optStringFlag{dst: &f.ConfigPath}
	fs.Var(cfgFlag, "config", "path to YAML configuration file")
	fs.Var(cfgFlag, "c", "shorthand for --config")

	dirFlag := &optStringFlag{dst: &f.Dir}
	fs.Var(dirFlag, "dir", "default download target directory")
	fs.Var(dirFlag, "d", "shorthand for --dir")

	fs.Var(&optStringFlag{dst: &f.TempDir}, "temp-dir", "temporary directory for in-progress downloads")
	fs.Var(&optStringFlag{dst: &f.StateDir}, "state-dir", "directory for SQLite state database")
	fs.Var(&optLogLevelFlag{dst: &f.LogLevel}, "log-level", "log level (debug, info, warn, error)")
	fs.Var(&optLogFormatFlag{dst: &f.LogFormat}, "log-format", "log output format (text, json)")
	fs.BoolVar(&f.DryRun, "dry-run", false, "validate and preview session entries without importing")
}

func resolveImportSessionPath(inputOpt algebraic.Option[string], posArgs []string) (string, error) {
	if inputPath, ok := inputOpt.Get(); ok {
		if len(posArgs) > 0 {
			return "", fmt.Errorf(
				"%w: session path specified both via --input and positional argument %q",
				ErrInvalidArgs,
				redactFlagError(posArgs[0]),
			)
		}
		return inputPath, nil
	}
	if len(posArgs) == 0 {
		return "", fmt.Errorf("%w: missing aria2 session file path (pass <session-file> or --input <path>)", ErrInvalidArgs)
	}
	if len(posArgs) > 1 {
		return "", fmt.Errorf(
			"%w: unexpected positional argument %q for import-session",
			ErrInvalidArgs,
			redactFlagError(posArgs[1]),
		)
	}
	pos := posArgs[0]
	if strings.ContainsAny(pos, "\x00\r\n") {
		return "", fmt.Errorf("%w: session path must not contain control characters", ErrInvalidArgs)
	}
	if strings.TrimSpace(pos) == "" {
		return "", fmt.Errorf("%w: session path must not be empty", ErrInvalidArgs)
	}
	return pos, nil
}

func isHelpFlag(arg string) bool {
	return arg == "-h" || arg == "-help" || arg == "--help"
}

type optStringFlag struct {
	dst        *algebraic.Option[string]
	trim       bool
	allowEmpty bool
}

func (f *optStringFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	v, _ := f.dst.Get()
	return v
}

func (f *optStringFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	val := raw
	if f.trim {
		val = strings.TrimSpace(val)
	}
	if val == "" {
		if !f.allowEmpty {
			return errors.New("must not be empty")
		}
		*f.dst = algebraic.Some("")
		return nil
	}
	if strings.TrimSpace(val) == "" {
		return errors.New("must not be whitespace-only")
	}
	*f.dst = algebraic.Some(val)
	return nil
}

type optIntFlag struct {
	dst *algebraic.Option[int]
	min int
	max int
}

func (f *optIntFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return strconv.Itoa(v)
	}
	return ""
}

func (f *optIntFlag) Set(raw string) error {
	trimmed := strings.TrimSpace(raw)
	n, err := strconv.Atoi(trimmed)
	if err != nil {
		return fmt.Errorf("expected integer: %w", err)
	}
	if n < f.min || n > f.max {
		return fmt.Errorf("value %d out of range [%d, %d]", n, f.min, f.max)
	}
	*f.dst = algebraic.Some(n)
	return nil
}

type optBoolFlag struct {
	dst *algebraic.Option[bool]
}

func (f *optBoolFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return strconv.FormatBool(v)
	}
	return ""
}

func (f *optBoolFlag) IsBoolFlag() bool {
	return true
}

func (f *optBoolFlag) Set(raw string) error {
	b, err := strconv.ParseBool(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("expected boolean: %w", err)
	}
	*f.dst = algebraic.Some(b)
	return nil
}

type optLogLevelFlag struct {
	dst *algebraic.Option[string]
}

func (f *optLogLevelFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	v, _ := f.dst.Get()
	return v
}

func (f *optLogLevelFlag) Set(raw string) error {
	lvl, err := ParseLogLevel(raw)
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(canonicalLogLevel(lvl))
	return nil
}

type optLogFormatFlag struct {
	dst *algebraic.Option[string]
}

func (f *optLogFormatFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	v, _ := f.dst.Get()
	return v
}

func (f *optLogFormatFlag) Set(raw string) error {
	format, err := ParseLogFormat(raw)
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(format.String())
	return nil
}

type secretFlagValue struct {
	box *secret.Box
	set *bool
	err error
}

func (f *secretFlagValue) String() string {
	return ""
}

func (f *secretFlagValue) Set(raw string) error {
	*f.box = secret.None()
	if strings.ContainsAny(raw, "\x00\r\n") {
		// Defer instead of returning to flag.FlagSet, whose "invalid value %q" error would echo the raw secret.
		if f.err == nil {
			f.err = fmt.Errorf("%w: --rpc-secret must not contain control characters", ErrInvalidFlag)
		}
		return nil
	}
	if f.err != nil {
		// Sticky error: flag.FlagSet keeps parsing after Set returns nil, so a later valid value must not clear an earlier error.
		return nil
	}
	*f.set = true
	if raw == "" {
		return nil
	}
	*f.box = secret.New(raw)
	return nil
}

// redactFlagError scrubs flag.FlagSet's verbatim dashed-flag errors (e.g. "---rpc-secret=...") missed by redact.Text before applying redact.Text.
func redactFlagError(msg string) string {
	if msg == "" {
		return ""
	}
	s := scrubDashedSecretFlagAssignments(msg)
	return redact.Text(s)
}

func scrubDashedSecretFlagAssignments(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '-' {
			b.WriteByte(s[i])
			i++
			continue
		}
		j := i
		for j < len(s) && s[j] == '-' {
			j++
		}
		keyEnd, matched := matchSecretFlagKeyEq(s, j)
		if !matched {
			b.WriteString(s[i:j])
			i = j
			continue
		}
		valStart := keyEnd + 1
		b.WriteString(s[i:valStart])
		if valStart < len(s) && (s[valStart] == '"' || s[valStart] == '\'') {
			quote := s[valStart]
			end := scanQuotedEnd(s, valStart, quote)
			b.WriteByte(quote)
			b.WriteString(redact.Placeholder)
			b.WriteByte(quote)
			i = end
			continue
		}
		end := scanFlagValEnd(s, valStart)
		if end > valStart {
			b.WriteString(redact.Placeholder)
		}
		i = end
	}
	return b.String()
}

func matchSecretFlagKeyEq(s string, start int) (int, bool) {
	if start+1 < len(s) && s[start] == 'H' && s[start+1] == '=' {
		return start + 1, true
	}
	keys := []string{
		"rpc-secret",
		"rpc_secret",
		"token",
		"all-proxy",
		"all_proxy",
		"header",
		"headers",
		"cookie",
		"cookies",
		"referer",
		"password",
		"passphrase",
		"secret-access-key",
		"secret_access_key",
	}
	for _, k := range keys {
		end := start + len(k)
		if end < len(s) && s[end] == '=' && strings.EqualFold(s[start:end], k) {
			return end, true
		}
	}
	return start, false
}

func scanQuotedEnd(s string, quoteStart int, quote byte) int {
	for i := quoteStart + 1; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == quote {
			return i + 1
		}
	}
	return len(s)
}

func scanFlagValEnd(s string, start int) int {
	end := start
	for end < len(s) && s[end] > 0x20 && s[end] != 0x7f && s[end] != '"' && s[end] != '\'' {
		end++
	}
	return end
}
