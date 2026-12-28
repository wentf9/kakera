package cli

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
)

type ImportSessionFlags struct {
	SessionPath string

	// Daemon mode (activated ONLY by explicit --api-url; never auto-triggered by KAKERA_API_URL).
	APIURL  algebraic.Option[string]
	Token   algebraic.Option[string]
	Timeout algebraic.Option[algebraic.Duration]
	JSON    bool

	// Offline SQLite exclusive-write mode (default when --api-url is omitted).
	ConfigPath algebraic.Option[string]
	Dir        algebraic.Option[string]
	TempDir    algebraic.Option[string]
	StateDir   algebraic.Option[string]
	LogLevel   algebraic.Option[string]
	LogFormat  algebraic.Option[string]

	DryRun bool
}

func (f ImportSessionFlags) IsDaemonMode() bool {
	return f.APIURL.IsSome()
}

func (f ImportSessionFlags) ResolveToken(lookupEnv func(string) (string, bool)) (string, error) {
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

func (f ImportSessionFlags) ResolveTimeout() time.Duration {
	if d, ok := f.Timeout.Get(); ok && d.IsPositive() {
		return d.Std()
	}
	return DefaultAPITimeout
}

type ImportSessionSummaryDTO struct {
	Mode              string `json:"mode"`
	DryRun            bool   `json:"dry_run"`
	TotalEntries      int    `json:"total_entries"`
	Imported          int    `json:"imported"`
	SkippedDuplicates int    `json:"skipped_duplicates"`
}

func FormatImportSessionUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s import-session [flags] <session-file>\n  %s import-session [flags] -i <session-file>\n\n", prog, prog)
	b.WriteString("Modes:\n")
	b.WriteString("  Daemon mode    Pass --api-url <url> to import into a running Kakera daemon via Native API v1\n")
	b.WriteString("  Offline mode   Omit --api-url to write directly to SQLite with an exclusive database lock\n\n")
	b.WriteString("Common Flags:\n")
	b.WriteString("  -i, --input <path>        Path to aria2.session file (alternative to positional arg)\n")
	b.WriteString("      --dry-run             Parse and validate session entries without importing\n")
	b.WriteString("      --json                Emit machine-readable JSON summary output\n\n")
	b.WriteString("Daemon Mode Flags (mutually exclusive with Offline Mode Flags):\n")
	b.WriteString("      --api-url <url>       Kakera server base URL (/kakera/api/v1 appended automatically; activates daemon mode)\n")
	b.WriteString("      --token <secret>      Bearer authentication token (alias --secret, env KAKERA_SECRET)\n")
	b.WriteString("      --secret <secret>     Alias for --token\n")
	b.WriteString("      --timeout <duration>  HTTP request timeout (default 15s)\n\n")
	b.WriteString("Offline Mode Flags (mutually exclusive with --api-url):\n")
	b.WriteString("  -c, --config <path>       Path to YAML configuration file\n")
	b.WriteString("  -d, --dir <path>          Default download target directory\n")
	b.WriteString("      --temp-dir <path>     Temporary directory for in-progress downloads\n")
	b.WriteString("      --state-dir <path>    Directory for SQLite state database\n")
	b.WriteString("      --log-level <level>   Log level: debug, info, warn, error (default info)\n")
	b.WriteString("      --log-format <format> Log format: text, json (default text)\n\n")
	b.WriteString("  -h, --help                Show help for import-session\n")
	return b.String()
}

func parseImportSessionArgs(args []string) (ParsedCommand, error) {
	var flags ImportSessionFlags
	var inputOpt algebraic.Option[string]
	var deferred clientDeferredErrs

	fs := flag.NewFlagSet("import-session", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerImportSessionFlags(fs, &flags, &inputOpt, &deferred)

	posArgs, helpRequested, err := parseClientFlagSet(fs, args, &deferred)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	if helpRequested {
		return ParsedCommand{Kind: CommandHelp, HelpTopic: "import-session"}, nil
	}
	if err := validateImportSessionModeFlags(flags); err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}

	sessionPath, err := resolveImportSessionPath(inputOpt, posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.SessionPath = sessionPath
	return ParsedCommand{Kind: CommandImportSession, ImportSession: flags}, nil
}

func registerImportSessionFlags(
	fs *flag.FlagSet,
	f *ImportSessionFlags,
	inputOpt *algebraic.Option[string],
	deferred *clientDeferredErrs,
) {
	inputFlag := &optStringFlag{dst: inputOpt}
	fs.Var(inputFlag, "input", "path to aria2.session file")
	fs.Var(inputFlag, "i", "shorthand for --input")

	fs.Var(&optAPIURLFlag{dst: &f.APIURL, deferredErr: &deferred.urlErr}, "api-url", "Kakera server base URL (/kakera/api/v1 appended automatically; activates daemon mode)")
	tokVal := &clientTokenFlagValue{dst: &f.Token, deferredErr: &deferred.tokenErr}
	fs.Var(tokVal, "token", "API authentication bearer token")
	fs.Var(tokVal, "secret", "alias for --token")
	fs.Var(&optDurationFlag{dst: &f.Timeout, min: minAPITimeout, max: maxAPITimeout}, "timeout", "HTTP request timeout")
	fs.BoolVar(&f.JSON, "json", false, "emit machine-readable JSON output")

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

func validateImportSessionModeFlags(f ImportSessionFlags) error {
	if f.APIURL.IsSome() {
		var conflicts []string
		if f.ConfigPath.IsSome() {
			conflicts = append(conflicts, "--config")
		}
		if f.Dir.IsSome() {
			conflicts = append(conflicts, "--dir")
		}
		if f.TempDir.IsSome() {
			conflicts = append(conflicts, "--temp-dir")
		}
		if f.StateDir.IsSome() {
			conflicts = append(conflicts, "--state-dir")
		}
		if f.LogLevel.IsSome() {
			conflicts = append(conflicts, "--log-level")
		}
		if f.LogFormat.IsSome() {
			conflicts = append(conflicts, "--log-format")
		}
		if len(conflicts) > 0 {
			return fmt.Errorf(
				"%w: --api-url (daemon mode) cannot be combined with offline flags: %s",
				ErrInvalidFlag,
				strings.Join(conflicts, ", "),
			)
		}
		return nil
	}

	var daemonOnly []string
	if f.Token.IsSome() {
		daemonOnly = append(daemonOnly, "--token/--secret")
	}
	if f.Timeout.IsSome() {
		daemonOnly = append(daemonOnly, "--timeout")
	}
	if len(daemonOnly) > 0 {
		return fmt.Errorf(
			"%w: %s require --api-url (daemon mode)",
			ErrInvalidFlag,
			strings.Join(daemonOnly, ", "),
		)
	}
	return nil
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
