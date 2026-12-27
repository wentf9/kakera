package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

const (
	maxDirectOptionStringLen = 4096
)

type DirectFlags struct {
	Targets        []string
	IsTorrentFile  bool
	IsMetalinkFile bool

	ConfigPath algebraic.Option[string]
	Dir        algebraic.Option[string]
	Out        algebraic.Option[string]
	TempDir    algebraic.Option[string]

	Headers                []string
	LoadCookies            algebraic.Option[string]
	Netrc                  algebraic.Option[bool]
	NetrcPath              algebraic.Option[string]
	TrackSelection         algebraic.Option[string]
	AudioLanguages         []string
	SubtitleLanguages      []string
	HLSLiveDuration        algebraic.Option[algebraic.Duration]
	HLSLiveMaxBytes        algebraic.Option[option.ByteSize]
	HLSLiveFromStart       algebraic.Option[bool]
	Split                  algebraic.Option[int]
	MaxConnectionPerServer algebraic.Option[int]
	MaxDownloadLimit       algebraic.Option[option.ByteRate]
	MaxUploadLimit         algebraic.Option[option.ByteRate]
	AllProxy               algebraic.Option[string]
	UserAgent              algebraic.Option[string]
	Referer                algebraic.Option[string]
	Checksum               algebraic.Option[option.Checksum]
	SelectFile             algebraic.Option[option.FileSelection]
	BTSequential           algebraic.Option[bool]
	SeedRatio              algebraic.Option[float64]
	SeedTime               algebraic.Option[algebraic.Duration]
	CheckCertificate       algebraic.Option[bool]
	AllowOverwrite         algebraic.Option[bool]
	AutoFileRenaming       algebraic.Option[bool]
	Continue               algebraic.Option[bool]
	MaxTries               algebraic.Option[int]
	RetryWait              algebraic.Option[algebraic.Duration]
	Timeout                algebraic.Option[algebraic.Duration]
	ConnectTimeout         algebraic.Option[algebraic.Duration]

	LogLevel algebraic.Option[string]
	Quiet    bool
	JSON     bool
	Color    termstyle.ColorMode
}

func (f DirectFlags) ResolveColorEnabled(isTTY bool, lookupEnv func(string) (string, bool)) bool {
	mode := f.Color
	if !mode.IsValid() {
		mode = termstyle.ColorModeAuto
	}
	return termstyle.ResolveColorEnabled(mode, isTTY, lookupEnv)
}

func (f DirectFlags) IsBitTorrentTarget() bool {
	if f.IsTorrentFile {
		return true
	}
	for _, target := range f.Targets {
		if hasURISchemeFold(target, "magnet:") {
			return true
		}
	}
	return false
}

func FormatDirectUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s [flags] <url|magnet|.torrent|.meta4>...\n  %s get [flags] <url|magnet|.torrent|.meta4>...\n\n", prog, prog)
	b.WriteString("Description:\n")
	b.WriteString("  Download one or more mirror URLs, a magnet URI, a local .torrent file\n")
	b.WriteString("  (with optional trailing http(s) WebSeed URIs), or a local .meta4/.metalink\n")
	b.WriteString("  file in the foreground without a running Kakera daemon. BitTorrent downloads\n")
	b.WriteString("  exit immediately on completion unless --seed-time or --seed-ratio is given.\n\n")
	b.WriteString("Flags:\n")
	b.WriteString("  -c, --config <path>                     Path to YAML configuration file\n")
	b.WriteString("  -d, --dir <path>                        Download target directory (default current dir)\n")
	b.WriteString("  -o, --out <name>                        Output filename relative to target directory\n")
	b.WriteString("      --temp-dir <path>                   Temporary directory for in-progress downloads\n")
	b.WriteString("  -H, --header <\"Name: value\">            Custom HTTP request header (repeatable)\n")
	b.WriteString("      --load-cookies <path>               Load Netscape cookies.txt or JSON cookie file\n")
	b.WriteString("      --netrc                             Enable .netrc authentication lookup\n")
	b.WriteString("      --no-netrc                          Disable .netrc authentication lookup\n")
	b.WriteString("      --netrc-path <path>                 Explicit path to .netrc file\n")
	b.WriteString("      --track-selection <mode>            HLS/DASH track mode: default, all, video_only\n")
	b.WriteString("      --audio-lang <lang>                 Preferred audio language tag (repeatable/comma-separated)\n")
	b.WriteString("      --sub-lang <lang>                   Preferred subtitle language tag (repeatable/comma-separated)\n")
	b.WriteString("      --hls-live-duration <duration>      Stop HLS live recording after duration (e.g. 30m, 1h)\n")
	b.WriteString("      --hls-live-max-bytes <size>         Stop HLS live recording after byte limit (e.g. 500M, 2G)\n")
	b.WriteString("      --hls-live-from-start               Start HLS live recording from first playlist segment\n")
	b.WriteString("  -s, --split <n>                         Number of split connections (1-256)\n")
	b.WriteString("  -x, --max-connection-per-server <n>     Max connections per server (1-256)\n")
	b.WriteString("      --max-download-limit <rate>         Per-task download speed limit (e.g. 10M, 500K, 0)\n")
	b.WriteString("      --max-upload-limit <rate>           Per-task upload speed limit (e.g. 2M, 0)\n")
	b.WriteString("      --all-proxy <url>                   Proxy URL for all protocols (empty disables)\n")
	b.WriteString("  -U, --user-agent <agent>                Custom HTTP User-Agent string\n")
	b.WriteString("      --referer <url>                     Custom HTTP Referer header\n")
	b.WriteString("      --checksum <type=hex>               Expected digest (md5, sha-1, sha-224, sha-256, sha-384, sha-512)\n")
	b.WriteString("      --select-file <spec>                1-based file index selection for torrents (e.g. 1-3,5)\n")
	b.WriteString("      --bt-sequential                     Download BitTorrent pieces sequentially\n")
	b.WriteString("      --seed-ratio <ratio>                BitTorrent share ratio target (>= 0; enables seeding)\n")
	b.WriteString("      --seed-time <duration>              BitTorrent seeding duration (>= 0, e.g. 5m, 1h; default 0s)\n")
	b.WriteString("      --check-certificate                 Verify TLS certificates (pass --check-certificate=false to skip)\n")
	b.WriteString("      --allow-overwrite                   Overwrite existing destination file\n")
	b.WriteString("      --auto-file-renaming                Auto-rename colliding destination files\n")
	b.WriteString("      --continue                          Resume partially downloaded files\n")
	b.WriteString("      --max-tries <n>                     Maximum retry attempts (0 for unlimited)\n")
	b.WriteString("      --retry-wait <duration>             Wait between retries (0s-600s)\n")
	b.WriteString("      --timeout <duration>                Transfer I/O timeout (1s-600s)\n")
	b.WriteString("      --connect-timeout <duration>        Connection establishment timeout (1s-600s)\n")
	b.WriteString("      --log-level <level>                 Enable stderr engine logs: debug, info, warn, error\n")
	b.WriteString("  -q, --quiet                             Suppress live progress bar on stderr\n")
	b.WriteString("      --json                              Emit final TaskDTO JSON on stdout (suppresses progress)\n")
	b.WriteString("      --color <mode>                      Color mode: auto, always, never (default auto)\n")
	b.WriteString("  -h, --help                              Show help for get\n")
	return b.String()
}

type directDeferredErrs struct {
	headerErr   error
	allProxyErr error
	refererErr  error
}

func (d *directDeferredErrs) first() error {
	if d.headerErr != nil {
		return d.headerErr
	}
	if d.allProxyErr != nil {
		return d.allProxyErr
	}
	return d.refererErr
}

func isDirectDownloadInvocation(args []string) bool {
	if len(args) == 0 {
		return false
	}
	first := args[0]
	if looksLikeDirectTarget(first) {
		return true
	}
	if !strings.HasPrefix(first, "-") || first == "-" {
		return false
	}
	if isKnownDirectFlag(first) {
		return true
	}
	for _, tok := range args[1:] {
		if looksLikeDirectTarget(tok) {
			return true
		}
	}
	return false
}

func looksLikeDirectTarget(tok string) bool {
	if tok == "" || tok[0] == '-' {
		return false
	}
	return hasDirectURIScheme(tok) || looksLikeTorrentPath(tok) || looksLikeMetalinkPath(tok)
}

func hasDirectURIScheme(tok string) bool {
	schemes := []string{
		"http://",
		"https://",
		"hls+http://",
		"hls+https://",
		"dash+http://",
		"dash+https://",
		"magnet:",
		"ftp://",
		"ftps://",
		"sftp://",
		"s3://",
		"webdav://",
		"webdavs://",
	}
	for _, scheme := range schemes {
		if hasURISchemeFold(tok, scheme) {
			return true
		}
	}
	return false
}

func hasHTTPOrHTTPSScheme(tok string) bool {
	return hasURISchemeFold(tok, "http://") || hasURISchemeFold(tok, "https://")
}

func hasURISchemeFold(tok, prefix string) bool {
	return len(tok) > len(prefix) && strings.EqualFold(tok[:len(prefix)], prefix)
}

func looksLikeTorrentPath(tok string) bool {
	return looksLikeLocalExtPath(tok, ".torrent")
}

func looksLikeMetalinkPath(tok string) bool {
	return looksLikeLocalExtPath(tok, ".meta4") || looksLikeLocalExtPath(tok, ".metalink")
}

func looksLikeLocalExtPath(tok, suffix string) bool {
	if tok == "" || hasDirectURIScheme(tok) {
		return false
	}
	if len(tok) <= len(suffix) || !strings.EqualFold(tok[len(tok)-len(suffix):], suffix) {
		return false
	}
	base := tok
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	if len(base) <= len(suffix) {
		return false
	}
	stem := strings.TrimSpace(base[:len(base)-len(suffix)])
	return stem != ""
}

func isKnownDirectFlag(tok string) bool {
	if !strings.HasPrefix(tok, "-") || tok == "-" || tok == "--" || strings.HasPrefix(tok, "---") {
		return false
	}
	name := strings.TrimPrefix(strings.TrimPrefix(tok, "-"), "-")
	name, _, _ = strings.Cut(name, "=")
	switch name {
	case "c", "config",
		"d", "dir",
		"o", "out",
		"temp-dir",
		"H", "header",
		"load-cookies",
		"netrc",
		"no-netrc",
		"netrc-path",
		"track-selection",
		"audio-lang",
		"sub-lang",
		"hls-live-duration",
		"hls-live-max-bytes",
		"hls-live-from-start",
		"s", "split",
		"x", "max-connection-per-server",
		"max-download-limit",
		"max-upload-limit",
		"all-proxy",
		"U", "user-agent",
		"referer",
		"checksum",
		"select-file",
		"bt-sequential",
		"seed-ratio",
		"seed-time",
		"check-certificate",
		"allow-overwrite",
		"auto-file-renaming",
		"continue",
		"max-tries",
		"retry-wait",
		"timeout",
		"connect-timeout",
		"log-level",
		"q", "quiet",
		"json",
		"color":
		return true
	default:
		return false
	}
}

func parseDirectDownloadArgs(args []string) (ParsedCommand, error) {
	var flags DirectFlags
	var deferred directDeferredErrs
	var netrcOpt algebraic.Option[bool]
	var noNetrcOpt algebraic.Option[bool]

	fs := flag.NewFlagSet("get", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerDirectFlags(fs, &flags, &deferred, &netrcOpt, &noNetrcOpt)

	flagArgs, posArgs := splitInterleavedArgs(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ParsedCommand{Kind: CommandHelp, HelpTopic: "get"}, nil
		}
		return ParsedCommand{Kind: CommandInvalid}, fmt.Errorf("%w: %s", ErrInvalidFlag, redactFlagError(err.Error()))
	}
	if derr := deferred.first(); derr != nil {
		return ParsedCommand{Kind: CommandInvalid}, derr
	}
	netrcResolved, err := resolveDirectNetrcFlag(netrcOpt, noNetrcOpt)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.Netrc = netrcResolved
	if fs.NArg() > 0 {
		posArgs = append(fs.Args(), posArgs...)
	}

	targets, isTorrentFile, isMetalinkFile, err := validateDirectTargets(posArgs)
	if err != nil {
		return ParsedCommand{Kind: CommandInvalid}, err
	}
	flags.Targets = targets
	flags.IsTorrentFile = isTorrentFile
	flags.IsMetalinkFile = isMetalinkFile
	return ParsedCommand{Kind: CommandDownload, Download: flags}, nil
}

func resolveDirectNetrcFlag(netrcOpt, noNetrcOpt algebraic.Option[bool]) (algebraic.Option[bool], error) {
	nVal, hasNetrc := netrcOpt.Get()
	noVal, hasNoNetrc := noNetrcOpt.Get()
	if hasNetrc && hasNoNetrc {
		return algebraic.None[bool](), fmt.Errorf("%w: --netrc and --no-netrc are mutually exclusive", ErrInvalidFlag)
	}
	if hasNetrc {
		return algebraic.Some(nVal), nil
	}
	if hasNoNetrc {
		return algebraic.Some(!noVal), nil
	}
	return algebraic.None[bool](), nil
}

func registerDirectFlags(
	fs *flag.FlagSet,
	f *DirectFlags,
	deferred *directDeferredErrs,
	netrcOpt, noNetrcOpt *algebraic.Option[bool],
) {
	f.Color = termstyle.ColorModeAuto

	cfgFlag := &optStringFlag{dst: &f.ConfigPath}
	fs.Var(cfgFlag, "config", "path to YAML configuration file")
	fs.Var(cfgFlag, "c", "shorthand for --config")

	dirFlag := &optStringFlag{dst: &f.Dir}
	fs.Var(dirFlag, "dir", "download target directory")
	fs.Var(dirFlag, "d", "shorthand for --dir")

	outFlag := &optStringFlag{dst: &f.Out}
	fs.Var(outFlag, "out", "output filename")
	fs.Var(outFlag, "o", "shorthand for --out")

	fs.Var(&optStringFlag{dst: &f.TempDir}, "temp-dir", "temporary directory for in-progress downloads")

	hdrFlag := &headerListFlag{dst: &f.Headers, deferredErr: &deferred.headerErr}
	fs.Var(hdrFlag, "header", "custom HTTP request header (repeatable)")
	fs.Var(hdrFlag, "H", "shorthand for --header")

	fs.Var(&optStringFlag{dst: &f.LoadCookies}, "load-cookies", "path to Netscape/JSON cookie file")
	fs.Var(&optBoolFlag{dst: netrcOpt}, "netrc", "enable .netrc authentication")
	fs.Var(&optBoolFlag{dst: noNetrcOpt}, "no-netrc", "disable .netrc authentication")
	fs.Var(&optStringFlag{dst: &f.NetrcPath}, "netrc-path", "explicit .netrc file path")
	fs.Var(&optTrackSelectionFlag{dst: &f.TrackSelection}, "track-selection", "HLS/DASH track selection mode")
	fs.Var(&langListFlag{dst: &f.AudioLanguages}, "audio-lang", "preferred audio language (repeatable/comma-separated)")
	fs.Var(&langListFlag{dst: &f.SubtitleLanguages}, "sub-lang", "preferred subtitle language (repeatable/comma-separated)")
	fs.Var(&optNonNegDurationFlag{dst: &f.HLSLiveDuration}, "hls-live-duration", "maximum HLS live recording duration")
	fs.Var(&optOptionByteSizeFlag{dst: &f.HLSLiveMaxBytes}, "hls-live-max-bytes", "maximum HLS live recording bytes")
	fs.Var(&optBoolFlag{dst: &f.HLSLiveFromStart}, "hls-live-from-start", "record HLS live stream from start")

	splitFlag := &optIntFlag{dst: &f.Split, min: 1, max: option.MaxSplit}
	fs.Var(splitFlag, "split", "number of split connections")
	fs.Var(splitFlag, "s", "shorthand for --split")

	connFlag := &optIntFlag{dst: &f.MaxConnectionPerServer, min: 1, max: option.MaxConnectionsPerServer}
	fs.Var(connFlag, "max-connection-per-server", "maximum connections per server")
	fs.Var(connFlag, "x", "shorthand for --max-connection-per-server")

	fs.Var(&optByteRateFlag{dst: &f.MaxDownloadLimit}, "max-download-limit", "per-task download speed limit")
	fs.Var(&optByteRateFlag{dst: &f.MaxUploadLimit}, "max-upload-limit", "per-task upload speed limit")

	fs.Var(&optRedactedStringFlag{
		dst:         &f.AllProxy,
		flagName:    "--all-proxy",
		allowEmpty:  true,
		deferredErr: &deferred.allProxyErr,
	}, "all-proxy", "proxy URL for all protocols")

	uaFlag := &optStringFlag{dst: &f.UserAgent, allowEmpty: true}
	fs.Var(uaFlag, "user-agent", "custom HTTP User-Agent string")
	fs.Var(uaFlag, "U", "shorthand for --user-agent")

	fs.Var(&optRedactedStringFlag{
		dst:         &f.Referer,
		flagName:    "--referer",
		allowEmpty:  true,
		deferredErr: &deferred.refererErr,
	}, "referer", "custom HTTP Referer header")

	fs.Var(&optChecksumFlag{dst: &f.Checksum}, "checksum", "expected file checksum")
	fs.Var(&optFileSelectionFlag{dst: &f.SelectFile}, "select-file", "1-based torrent file selection")
	fs.Var(&optBoolFlag{dst: &f.BTSequential}, "bt-sequential", "download BitTorrent pieces sequentially")
	fs.Var(&optNonNegFloatFlag{dst: &f.SeedRatio}, "seed-ratio", "BitTorrent share ratio target")
	fs.Var(&optNonNegDurationFlag{dst: &f.SeedTime}, "seed-time", "BitTorrent seeding duration")

	fs.Var(&optBoolFlag{dst: &f.CheckCertificate}, "check-certificate", "verify TLS certificates")
	fs.Var(&optBoolFlag{dst: &f.AllowOverwrite}, "allow-overwrite", "overwrite existing destination file")
	fs.Var(&optBoolFlag{dst: &f.AutoFileRenaming}, "auto-file-renaming", "auto-rename colliding destination files")
	fs.Var(&optBoolFlag{dst: &f.Continue}, "continue", "resume partially downloaded files")

	fs.Var(&optIntFlag{dst: &f.MaxTries, min: 0, max: option.MaxTriesCap}, "max-tries", "maximum retry attempts")
	fs.Var(&optDurationFlag{dst: &f.RetryWait, min: 0, max: option.MaxRetryWait}, "retry-wait", "wait between retries")
	fs.Var(&optDurationFlag{dst: &f.Timeout, min: time.Second, max: option.MaxTimeout}, "timeout", "transfer timeout")
	fs.Var(&optDurationFlag{dst: &f.ConnectTimeout, min: time.Second, max: option.MaxTimeout}, "connect-timeout", "connection timeout")

	fs.Var(&optLogLevelFlag{dst: &f.LogLevel}, "log-level", "log level (debug, info, warn, error)")
	fs.BoolVar(&f.Quiet, "quiet", false, "suppress live progress output")
	fs.BoolVar(&f.Quiet, "q", false, "shorthand for --quiet")
	fs.BoolVar(&f.JSON, "json", false, "emit final TaskDTO JSON on stdout")
	fs.Var(&colorModeFlagValue{dst: &f.Color}, "color", "color output mode: auto, always, never")
}

func validateDirectTargets(posArgs []string) (targets []string, isTorrent, isMetalink bool, err error) {
	if len(posArgs) == 0 {
		return nil, false, false, fmt.Errorf("%w: get requires at least one <url>, <magnet>, <.torrent>, or <.meta4> target", ErrInvalidArgs)
	}
	targets = make([]string, 0, len(posArgs))
	for _, raw := range posArgs {
		if strings.ContainsAny(raw, "\x00\r\n") {
			return nil, false, false, fmt.Errorf("%w: target must not contain control characters", ErrInvalidArgs)
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil, false, false, fmt.Errorf("%w: target must not be empty", ErrInvalidArgs)
		}
		targets = append(targets, trimmed)
	}

	if looksLikeMetalinkPath(targets[0]) {
		if len(targets) > 1 {
			return nil, false, false, fmt.Errorf("%w: multiple targets after metalink file are not supported", ErrInvalidArgs)
		}
		return targets, false, true, nil
	}
	if looksLikeTorrentPath(targets[0]) {
		if err := validateDirectTorrentWebSeeds(targets[1:]); err != nil {
			return nil, false, false, err
		}
		return targets, true, false, nil
	}
	if err := validateDirectURITargets(targets); err != nil {
		return nil, false, false, err
	}
	return targets, false, false, nil
}

func validateDirectTorrentWebSeeds(extras []string) error {
	for _, extra := range extras {
		if looksLikeTorrentPath(extra) || looksLikeMetalinkPath(extra) {
			return fmt.Errorf("%w: multiple local metadata files are not supported in a single download", ErrInvalidArgs)
		}
		if !hasHTTPOrHTTPSScheme(extra) {
			return fmt.Errorf(
				"%w: extra target %q after .torrent file must be an http:// or https:// WebSeed URI",
				ErrInvalidArgs,
				redactFlagError(extra),
			)
		}
	}
	return nil
}

func validateDirectURITargets(targets []string) error {
	if !hasDirectURIScheme(targets[0]) {
		return fmt.Errorf(
			"%w: unsupported target %q (expected URL, magnet URI, .torrent, or .meta4/.metalink file)",
			ErrInvalidArgs,
			redactFlagError(targets[0]),
		)
	}
	for _, extra := range targets[1:] {
		if looksLikeTorrentPath(extra) || looksLikeMetalinkPath(extra) {
			return fmt.Errorf(
				"%w: cannot mix URI target with local metadata file %q",
				ErrInvalidArgs,
				redactFlagError(extra),
			)
		}
		if !hasDirectURIScheme(extra) {
			return fmt.Errorf(
				"%w: unsupported mirror target %q",
				ErrInvalidArgs,
				redact.URL(redactFlagError(extra)),
			)
		}
	}
	return nil
}

type optTrackSelectionFlag struct {
	dst *algebraic.Option[string]
}

func (f *optTrackSelectionFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	v, _ := f.dst.Get()
	return v
}

func (f *optTrackSelectionFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	mode := strings.ToLower(strings.TrimSpace(raw))
	switch mode {
	case "default", "all", "video_only":
		*f.dst = algebraic.Some(mode)
		return nil
	default:
		return fmt.Errorf("expected default, all, or video_only (got %q)", redactFlagError(raw))
	}
}

type langListFlag struct {
	dst *[]string
}

func (f *langListFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	return strings.Join(*f.dst, ",")
}

func (f *langListFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	parts := strings.Split(raw, ",")
	added := 0
	for _, part := range parts {
		lang := strings.TrimSpace(part)
		if lang == "" {
			return errors.New("language tag must not be empty")
		}
		*f.dst = append(*f.dst, lang)
		added++
	}
	if added == 0 {
		return errors.New("language tag must not be empty")
	}
	return nil
}

type optOptionByteSizeFlag struct {
	dst *algebraic.Option[option.ByteSize]
}

func (f *optOptionByteSizeFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return v.String()
	}
	return ""
}

func (f *optOptionByteSizeFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	sz, err := option.ParseByteSize(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(sz)
	return nil
}

type optRedactedStringFlag struct {
	dst         *algebraic.Option[string]
	flagName    string
	allowEmpty  bool
	deferredErr *error
}

func (f *optRedactedStringFlag) String() string {
	return ""
}

func (f *optRedactedStringFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		*f.dst = algebraic.None[string]()
		if f.deferredErr != nil && *f.deferredErr == nil {
			*f.deferredErr = fmt.Errorf("%w: %s must not contain control characters", ErrInvalidFlag, f.flagName)
		}
		return nil
	}
	if len(raw) > maxDirectOptionStringLen {
		*f.dst = algebraic.None[string]()
		if f.deferredErr != nil && *f.deferredErr == nil {
			*f.deferredErr = fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalidFlag, f.flagName, maxDirectOptionStringLen)
		}
		return nil
	}
	if raw == "" && !f.allowEmpty {
		*f.dst = algebraic.None[string]()
		if f.deferredErr != nil && *f.deferredErr == nil {
			*f.deferredErr = fmt.Errorf("%w: %s must not be empty", ErrInvalidFlag, f.flagName)
		}
		return nil
	}
	if f.deferredErr != nil && *f.deferredErr != nil {
		*f.dst = algebraic.None[string]()
		return nil
	}
	*f.dst = algebraic.Some(raw)
	return nil
}

type optChecksumFlag struct {
	dst *algebraic.Option[option.Checksum]
}

func (f *optChecksumFlag) String() string {
	if f == nil || f.dst == nil {
		return ""
	}
	if v, ok := f.dst.Get(); ok {
		return v.String()
	}
	return ""
}

func (f *optChecksumFlag) Set(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	cs, err := option.ParseChecksum(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	*f.dst = algebraic.Some(cs)
	return nil
}
