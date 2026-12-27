package cli

import (
	"fmt"
	"strings"
)

const defaultProgName = "kakera"

func FormatUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s <command> [flags]\n  %s [flags] <url|magnet|.torrent|.meta4>...\n\n", prog, prog)
	b.WriteString("Commands:\n")
	b.WriteString("  get             Download URL(s), magnet URI, .torrent, or .meta4 file in the foreground\n")
	b.WriteString("  serve           Start the Kakera download daemon and RPC/API server\n")
	b.WriteString("  add             Add a new download task via Native API v2\n")
	b.WriteString("  add-torrent     Add a local .torrent file via Native API v2\n")
	b.WriteString("  add-metalink    Add a local .meta4/.metalink file via Native API v2\n")
	b.WriteString("  ls              List and filter download tasks via Native API v2\n")
	b.WriteString("  status          Show detailed status for a task by GID\n")
	b.WriteString("  pause           Pause a download task by GID\n")
	b.WriteString("  resume          Resume a paused or errored task by GID\n")
	b.WriteString("  retry           Retry an errored task by GID (or --all errored tasks)\n")
	b.WriteString("  recheck         Verify downloaded/partial files for a task by GID\n")
	b.WriteString("  finish          Gracefully stop a live HLS recording task and save files by GID\n")
	b.WriteString("  rm              Remove a task (optionally purge and delete files) by GID\n")
	b.WriteString("  hotswap         Hot-swap download URIs and headers for an existing task\n")
	b.WriteString("  config          Manage runtime configuration and global download options\n")
	b.WriteString("  cookies         Inspect, import, or clear server in-memory HTTP cookies\n")
	b.WriteString("  bt-bans         Manage BitTorrent anti-leech bans and rule subscriptions\n")
	b.WriteString("  category        Manage task categories and category rules\n")
	b.WriteString("  tag             Manage global tags and task tag assignments\n")
	b.WriteString("  watch           Inspect and trigger watch directory automation\n")
	b.WriteString("  rss             Manage RSS feeds, filter rules, and activity via Native API v2\n")
	b.WriteString("  tui             Launch the interactive terminal dashboard\n")
	b.WriteString("  import-session  Import download entries from an existing aria2.session file\n")
	b.WriteString("  version         Print build version information\n")
	b.WriteString("  help            Show usage information (try \"help serve\" or \"help add\")\n\n")
	b.WriteString("Global Shortcuts:\n")
	b.WriteString("  -h, --help       Show this help message\n")
	b.WriteString("  -v, --version    Print build version information\n\n")
	fmt.Fprintf(&b, "Run \"%s <command> --help\" for detailed command flags.\n", prog)
	return b.String()
}

func FormatServeUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s serve [flags]\n\n", prog)
	b.WriteString("Flags:\n")
	b.WriteString("  -c, --config <path>                Path to YAML configuration file\n")
	b.WriteString("  -d, --dir <path>                   Default download target directory\n")
	b.WriteString("      --temp-dir <path>              Temporary directory for in-progress downloads\n")
	b.WriteString("      --state-dir <path>             Directory for SQLite state database\n")
	b.WriteString("      --rpc-listen-addr <addr>       RPC server bind address (default 127.0.0.1)\n")
	b.WriteString("      --rpc-listen-port <port>       RPC server bind port, 0-65535 (default 6800)\n")
	b.WriteString("      --rpc-secret <token>           RPC authentication secret token (empty disables)\n")
	b.WriteString("      --rpc-allow-origin-all         Allow all CORS origins for RPC requests\n")
	b.WriteString("      --web-ui                       Serve embedded or external AriaNg WebUI on the RPC port\n")
	b.WriteString("      --web-ui-dir <path>            External AriaNg WebUI directory path (implies --web-ui)\n")
	b.WriteString("      --max-concurrent-downloads <n> Maximum concurrent active downloads (1-1000)\n")
	b.WriteString("      --log-level <level>            Log level: debug, info, warn, error (default info)\n")
	b.WriteString("      --log-format <format>          Log format: text, json (default text)\n")
	b.WriteString("      --log-file <path>              Log output file path (empty writes to stderr)\n")
	b.WriteString("  -h, --help                         Show help for serve\n")
	return b.String()
}

func FormatImportSessionUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s import-session [flags] <session-file>\n  %s import-session [flags] -i <session-file>\n\n", prog, prog)
	b.WriteString("Flags:\n")
	b.WriteString("  -i, --input <path>        Path to aria2.session file (alternative to positional arg)\n")
	b.WriteString("  -c, --config <path>       Path to YAML configuration file\n")
	b.WriteString("  -d, --dir <path>          Default download target directory\n")
	b.WriteString("      --temp-dir <path>     Temporary directory for in-progress downloads\n")
	b.WriteString("      --state-dir <path>    Directory for SQLite state database\n")
	b.WriteString("      --log-level <level>   Log level: debug, info, warn, error (default info)\n")
	b.WriteString("      --log-format <format> Log format: text, json (default text)\n")
	b.WriteString("      --dry-run             Parse and validate session entries without writing to SQLite\n")
	b.WriteString("  -h, --help                Show help for import-session\n")
	return b.String()
}

func FormatAddUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s add [flags] <uri...>\n\n", prog)
	b.WriteString("Flags:\n")
	b.WriteString("  -d, --dir <path>                 Download target directory\n")
	b.WriteString("  -o, --out <name>                 Output filename\n")
	b.WriteString("  -H, --header <\"K: V\">            Custom HTTP request header (repeatable)\n")
	b.WriteString("      --load-cookies <file>        Load Netscape/JSON cookies and match against target URIs\n")
	b.WriteString("  -s, --split <n>                  Number of connections (1-256)\n")
	b.WriteString("      --max-download-limit <rate>  Per-task download speed limit (e.g. 10M, 500K, 0)\n")
	b.WriteString("      --bt-sequential              Download BitTorrent pieces sequentially\n")
	b.WriteString("      --check-certificate          Verify TLS certificates (pass --check-certificate=false to skip)\n")
	b.WriteString("      --category <name>            Assign task to a category\n")
	b.WriteString("      --tag <tag>                  Attach tag (repeatable or comma-separated)\n")
	appendClientFlagsUsage(&b, "add")
	return b.String()
}

func FormatLSUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s ls [flags]\n\n", prog)
	b.WriteString("Flags:\n")
	b.WriteString("      --q <query>            Search query matching GID, name, or URI\n")
	b.WriteString("      --state <state>        Filter by state (active, pending, paused, completed, error, ...)\n")
	b.WriteString("      --protocol <proto>     Filter by protocol (http, bt, hls, dash, ftp, sftp, webdav, s3)\n")
	b.WriteString("      --category <name>      Filter by task category\n")
	b.WriteString("      --uncategorized        Filter uncategorized tasks only\n")
	b.WriteString("      --tag <tag>            Filter by tag (repeatable or comma-separated, AND)\n")
	b.WriteString("      --untagged             Filter untagged tasks only\n")
	b.WriteString("      --limit <n>            Maximum number of tasks to return (default 50)\n")
	b.WriteString("      --offset <n>           Pagination offset (default 0)\n")
	appendClientFlagsUsage(&b, "ls")
	return b.String()
}

func FormatStatusUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s status [flags] <gid>\n\n", prog)
	b.WriteString("Flags:\n")
	appendClientFlagsUsage(&b, "status")
	return b.String()
}

func FormatPauseUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s pause [flags] <gid>\n\n", prog)
	b.WriteString("Flags:\n")
	b.WriteString("  -f, --force                Force immediate pause\n")
	appendClientFlagsUsage(&b, "pause")
	return b.String()
}

func FormatResumeUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s resume [flags] <gid>\n\n", prog)
	b.WriteString("Flags:\n")
	appendClientFlagsUsage(&b, "resume")
	return b.String()
}

func FormatHotSwapUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s hotswap [flags] <gid> <uri...>\n\n", prog)
	b.WriteString("Flags:\n")
	b.WriteString("  -H, --header <\"K: V\">      Replacement HTTP request header (repeatable)\n")
	appendClientFlagsUsage(&b, "hotswap")
	return b.String()
}

func FormatTUIUsage(progName string) string {
	prog := normalizeProgName(progName)
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s tui [flags]\n\n", prog)
	b.WriteString("Flags:\n")
	b.WriteString("      --refresh <duration>   Polling refresh interval (default 1s)\n")
	appendClientFlagsUsage(&b, "tui")
	return b.String()
}

func appendClientFlagsUsage(b *strings.Builder, cmd string) {
	b.WriteString("      --api-url <url>        Native API v2 base URL (default http://127.0.0.1:6800, env KAKERA_API_URL)\n")
	b.WriteString("      --token <secret>       Bearer authentication token (alias --rpc-secret, env KAKERA_RPC_SECRET)\n")
	b.WriteString("      --rpc-secret <secret>  Alias for --token\n")
	b.WriteString("      --json                 Emit machine-readable JSON output\n")
	b.WriteString("      --color <mode>         Color mode: auto, always, never (default auto)\n")
	b.WriteString("      --timeout <duration>   HTTP request timeout (default 15s)\n")
	fmt.Fprintf(b, "  -h, --help                 Show help for %s\n", cmd)
}

func FormatVersion(version, commit, buildTime string) string {
	v := strings.TrimSpace(version)
	if v == "" {
		v = "dev"
	}
	c := strings.TrimSpace(commit)
	if c == "" {
		c = "unknown"
	}
	bt := strings.TrimSpace(buildTime)
	if bt == "" {
		bt = "unknown"
	}
	return fmt.Sprintf("kakera %s (commit %s, built %s)\n", v, c, bt)
}

func normalizeProgName(progName string) string {
	trimmed := strings.TrimSpace(progName)
	if trimmed == "" {
		return defaultProgName
	}
	return trimmed
}
