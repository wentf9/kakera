package cli_test

import (
	"errors"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/entry/cli"
)

func TestCommandKindFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero cli.CommandKind
	if zero != cli.CommandInvalid {
		t.Fatalf("zero CommandKind = %v, want CommandInvalid", zero)
	}
	if zero.IsValid() {
		t.Fatal("zero CommandKind must not be valid")
	}
	if got := zero.String(); got != "invalid" {
		t.Fatalf("CommandInvalid.String() = %q, want %q", got, "invalid")
	}

	unknown := cli.CommandKind(99)
	if unknown.IsValid() {
		t.Fatal("out-of-range CommandKind must not be valid")
	}
	if got := unknown.String(); got != "invalid" {
		t.Fatalf("out-of-range CommandKind.String() = %q, want %q", got, "invalid")
	}

	validCases := []struct {
		kind cli.CommandKind
		want string
	}{
		{cli.CommandServe, "serve"},
		{cli.CommandImportSession, "import-session"},
		{cli.CommandAdd, "add"},
		{cli.CommandAddTorrent, "add-torrent"},
		{cli.CommandAddMetalink, "add-metalink"},
		{cli.CommandLS, "ls"},
		{cli.CommandStatus, "status"},
		{cli.CommandPause, "pause"},
		{cli.CommandResume, "resume"},
		{cli.CommandRetry, "retry"},
		{cli.CommandRecheck, "recheck"},
		{cli.CommandFinish, "finish"},
		{cli.CommandRelocate, "relocate"},
		{cli.CommandRM, "rm"},
		{cli.CommandHotSwap, "hotswap"},
		{cli.CommandConfig, "config"},
		{cli.CommandCookies, "cookies"},
		{cli.CommandBTBans, "bt-bans"},
		{cli.CommandCategory, "category"},
		{cli.CommandTag, "tag"},
		{cli.CommandWatch, "watch"},
		{cli.CommandRSS, "rss"},
		{cli.CommandTUI, "tui"},
		{cli.CommandDownload, "get"},
		{cli.CommandVersion, "version"},
		{cli.CommandHelp, "help"},
	}
	for _, tc := range validCases {
		if !tc.kind.IsValid() {
			t.Fatalf("%v.IsValid() = false, want true", tc.kind)
		}
		if got := tc.kind.String(); got != tc.want {
			t.Fatalf("%v.String() = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

func TestParseArgsSubcommands(t *testing.T) {
	defer goleak.VerifyNone(t)

	validCases := []struct {
		name      string
		args      []string
		wantKind  cli.CommandKind
		wantTopic string
	}{
		{name: "serve bare", args: []string{"serve"}, wantKind: cli.CommandServe},
		{name: "serve with trailing double-dash", args: []string{"serve", "--"}, wantKind: cli.CommandServe},
		{name: "version subcommand", args: []string{"version"}, wantKind: cli.CommandVersion},
		{name: "version long flag", args: []string{"--version"}, wantKind: cli.CommandVersion},
		{name: "version short flag", args: []string{"-v"}, wantKind: cli.CommandVersion},
		{name: "version single-dash flag", args: []string{"-version"}, wantKind: cli.CommandVersion},
		{name: "version help flag", args: []string{"version", "--help"}, wantKind: cli.CommandHelp},
		{name: "help subcommand", args: []string{"help"}, wantKind: cli.CommandHelp},
		{name: "help long flag", args: []string{"--help"}, wantKind: cli.CommandHelp},
		{name: "help short flag", args: []string{"-h"}, wantKind: cli.CommandHelp},
		{name: "help single-dash flag", args: []string{"-help"}, wantKind: cli.CommandHelp},
		{name: "help version", args: []string{"help", "version"}, wantKind: cli.CommandHelp},
		{name: "help help", args: []string{"help", "help"}, wantKind: cli.CommandHelp},
		{name: "help serve", args: []string{"help", "serve"}, wantKind: cli.CommandHelp, wantTopic: "serve"},
		{name: "help import-session", args: []string{"help", "import-session"}, wantKind: cli.CommandHelp, wantTopic: "import-session"},
		{name: "serve --help", args: []string{"serve", "--help"}, wantKind: cli.CommandHelp, wantTopic: "serve"},
		{name: "serve -h", args: []string{"serve", "-h"}, wantKind: cli.CommandHelp, wantTopic: "serve"},
		{name: "serve -help", args: []string{"serve", "-help"}, wantKind: cli.CommandHelp, wantTopic: "serve"},
		{name: "import-session --help", args: []string{"import-session", "--help"}, wantKind: cli.CommandHelp, wantTopic: "import-session"},
		{name: "import-session -h", args: []string{"import-session", "-h"}, wantKind: cli.CommandHelp, wantTopic: "import-session"},
		{name: "import-session -help", args: []string{"import-session", "-help"}, wantKind: cli.CommandHelp, wantTopic: "import-session"},
		{name: "help add", args: []string{"help", "add"}, wantKind: cli.CommandHelp, wantTopic: "add"},
		{name: "help add-torrent", args: []string{"help", "add-torrent"}, wantKind: cli.CommandHelp, wantTopic: "add-torrent"},
		{name: "help add-metalink", args: []string{"help", "add-metalink"}, wantKind: cli.CommandHelp, wantTopic: "add-metalink"},
		{name: "help finish", args: []string{"help", "finish"}, wantKind: cli.CommandHelp, wantTopic: "finish"},
		{name: "help relocate", args: []string{"help", "relocate"}, wantKind: cli.CommandHelp, wantTopic: "relocate"},
		{name: "relocate --help", args: []string{"relocate", "--help"}, wantKind: cli.CommandHelp, wantTopic: "relocate"},
		{name: "relocate status --help", args: []string{"relocate", "status", "--help"}, wantKind: cli.CommandHelp, wantTopic: "relocate"},
		{name: "relocate run --help", args: []string{"relocate", "run", "--help"}, wantKind: cli.CommandHelp, wantTopic: "relocate"},
		{name: "relocate test --help", args: []string{"relocate", "test", "--help"}, wantKind: cli.CommandHelp, wantTopic: "relocate"},
		{name: "relocate history --help", args: []string{"relocate", "history", "--help"}, wantKind: cli.CommandHelp, wantTopic: "relocate"},
		{name: "help cookies", args: []string{"help", "cookies"}, wantKind: cli.CommandHelp, wantTopic: "cookies"},
		{name: "help ls", args: []string{"help", "ls"}, wantKind: cli.CommandHelp, wantTopic: "ls"},
		{name: "help status", args: []string{"help", "status"}, wantKind: cli.CommandHelp, wantTopic: "status"},
		{name: "help pause", args: []string{"help", "pause"}, wantKind: cli.CommandHelp, wantTopic: "pause"},
		{name: "help resume", args: []string{"help", "resume"}, wantKind: cli.CommandHelp, wantTopic: "resume"},
		{name: "help retry", args: []string{"help", "retry"}, wantKind: cli.CommandHelp, wantTopic: "retry"},
		{name: "help hotswap", args: []string{"help", "hotswap"}, wantKind: cli.CommandHelp, wantTopic: "hotswap"},
		{name: "help config", args: []string{"help", "config"}, wantKind: cli.CommandHelp, wantTopic: "config"},
		{name: "help bt-bans", args: []string{"help", "bt-bans"}, wantKind: cli.CommandHelp, wantTopic: "bt-bans"},
		{name: "help watch", args: []string{"help", "watch"}, wantKind: cli.CommandHelp, wantTopic: "watch"},
		{name: "help rss", args: []string{"help", "rss"}, wantKind: cli.CommandHelp, wantTopic: "rss"},
		{name: "help tui", args: []string{"help", "tui"}, wantKind: cli.CommandHelp, wantTopic: "tui"},
		{name: "help get", args: []string{"help", "get"}, wantKind: cli.CommandHelp, wantTopic: "get"},
		{name: "add --help", args: []string{"add", "--help"}, wantKind: cli.CommandHelp, wantTopic: "add"},
		{name: "add-torrent --help", args: []string{"add-torrent", "--help"}, wantKind: cli.CommandHelp, wantTopic: "add-torrent"},
		{name: "ls -h", args: []string{"ls", "-h"}, wantKind: cli.CommandHelp, wantTopic: "ls"},
		{name: "status --help", args: []string{"status", "--help"}, wantKind: cli.CommandHelp, wantTopic: "status"},
		{name: "pause -help", args: []string{"pause", "-help"}, wantKind: cli.CommandHelp, wantTopic: "pause"},
		{name: "resume --help", args: []string{"resume", "--help"}, wantKind: cli.CommandHelp, wantTopic: "resume"},
		{name: "retry --help", args: []string{"retry", "--help"}, wantKind: cli.CommandHelp, wantTopic: "retry"},
		{name: "hotswap --help", args: []string{"hotswap", "--help"}, wantKind: cli.CommandHelp, wantTopic: "hotswap"},
		{name: "config --help", args: []string{"config", "--help"}, wantKind: cli.CommandHelp, wantTopic: "config"},
		{name: "config -h", args: []string{"config", "-h"}, wantKind: cli.CommandHelp, wantTopic: "config"},
		{name: "config get --help", args: []string{"config", "get", "--help"}, wantKind: cli.CommandHelp, wantTopic: "config"},
		{name: "config set --help", args: []string{"config", "set", "--help"}, wantKind: cli.CommandHelp, wantTopic: "config"},
		{name: "config reset --help", args: []string{"config", "reset", "--help"}, wantKind: cli.CommandHelp, wantTopic: "config"},
		{name: "config reload --help", args: []string{"config", "reload", "--help"}, wantKind: cli.CommandHelp, wantTopic: "config"},
		{name: "bt-bans --help", args: []string{"bt-bans", "--help"}, wantKind: cli.CommandHelp, wantTopic: "bt-bans"},
		{name: "bt-bans -h", args: []string{"bt-bans", "-h"}, wantKind: cli.CommandHelp, wantTopic: "bt-bans"},
		{name: "watch --help", args: []string{"watch", "--help"}, wantKind: cli.CommandHelp, wantTopic: "watch"},
		{name: "watch scan --help", args: []string{"watch", "scan", "--help"}, wantKind: cli.CommandHelp, wantTopic: "watch"},
		{name: "rss --help", args: []string{"rss", "--help"}, wantKind: cli.CommandHelp, wantTopic: "rss"},
		{name: "rss feed add --help", args: []string{"rss", "feed", "add", "--help"}, wantKind: cli.CommandHelp, wantTopic: "rss"},
		{name: "rss rule test --help", args: []string{"rss", "rule", "test", "--help"}, wantKind: cli.CommandHelp, wantTopic: "rss"},
		{name: "tui --help", args: []string{"tui", "--help"}, wantKind: cli.CommandHelp, wantTopic: "tui"},
		{name: "get --help", args: []string{"get", "--help"}, wantKind: cli.CommandHelp, wantTopic: "get"},
		{name: "get -h", args: []string{"get", "-h"}, wantKind: cli.CommandHelp, wantTopic: "get"},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := cli.ParseArgs(tc.args)
			if err != nil {
				t.Fatalf("ParseArgs(%v) unexpected error: %v", tc.args, err)
			}
			if cmd.Kind != tc.wantKind {
				t.Fatalf("Kind = %v, want %v", cmd.Kind, tc.wantKind)
			}
			if cmd.HelpTopic != tc.wantTopic {
				t.Fatalf("HelpTopic = %q, want %q", cmd.HelpTopic, tc.wantTopic)
			}
			assertCommandHelpUsage(t, cmd, tc.wantKind, tc.wantTopic)
		})
	}
}

func assertCommandHelpUsage(t *testing.T, cmd cli.ParsedCommand, wantKind cli.CommandKind, wantTopic string) {
	t.Helper()
	topicFormatters := map[string]func(string) string{
		"serve":          cli.FormatServeUsage,
		"import-session": cli.FormatImportSessionUsage,
		"add":            cli.FormatAddUsage,
		"add-torrent":    cli.FormatAddTorrentUsage,
		"add-metalink":   cli.FormatAddMetalinkUsage,
		"ls":             cli.FormatLSUsage,
		"status":         cli.FormatStatusUsage,
		"pause":          cli.FormatPauseUsage,
		"resume":         cli.FormatResumeUsage,
		"retry":          cli.FormatRetryUsage,
		"recheck":        cli.FormatRecheckUsage,
		"finish":         cli.FormatFinishUsage,
		"relocate":       cli.FormatRelocateUsage,
		"rm":             cli.FormatRMUsage,
		"hotswap":        cli.FormatHotSwapUsage,
		"config":         cli.FormatConfigUsage,
		"cookies":        cli.FormatCookiesUsage,
		"bt-bans":        cli.FormatBTBansUsage,
		"watch":          cli.FormatWatchUsage,
		"rss":            cli.FormatRSSUsage,
		"tui":            cli.FormatTUIUsage,
		"get":            cli.FormatDirectUsage,
	}
	if formatter, ok := topicFormatters[wantTopic]; ok {
		if got, want := cmd.Usage("kakera"), formatter("kakera"); got != want {
			t.Fatalf("Usage() mismatch for %s help:\ngot:\n%s\nwant:\n%s", wantTopic, got, want)
		}
		return
	}
	if wantKind == cli.CommandHelp {
		if got, want := cmd.Usage("kakera"), cli.FormatUsage("kakera"); got != want {
			t.Fatalf("Usage() mismatch for top-level help:\ngot:\n%s\nwant:\n%s", got, want)
		}
	}
}

func TestParseArgsInvalidSubcommandsAndPositionalArgs(t *testing.T) {
	defer goleak.VerifyNone(t)

	invalidCases := []struct {
		name    string
		args    []string
		wantErr error
	}{
		{name: "nil args", args: nil, wantErr: cli.ErrInvalidArgs},
		{name: "empty args", args: []string{}, wantErr: cli.ErrInvalidArgs},
		{name: "empty token", args: []string{""}, wantErr: cli.ErrUnknownCommand},
		{name: "unknown subcommand", args: []string{"download"}, wantErr: cli.ErrUnknownCommand},
		{name: "unknown top-level flag", args: []string{"--bogus"}, wantErr: cli.ErrUnknownCommand},
		{name: "unknown help topic", args: []string{"help", "bogus"}, wantErr: cli.ErrUnknownCommand},
		{name: "help extra positional", args: []string{"help", "serve", "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "--help extra positional", args: []string{"--help", "serve"}, wantErr: cli.ErrInvalidArgs},
		{name: "version extra positional", args: []string{"version", "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "--version extra positional", args: []string{"--version", "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "serve unexpected positional", args: []string{"serve", "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "serve flag then positional", args: []string{"serve", "--dir", "/downloads", "extra"}, wantErr: cli.ErrInvalidArgs},
		{name: "serve positional after double-dash", args: []string{"serve", "--", "--dir", "/downloads"}, wantErr: cli.ErrInvalidArgs},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := cli.ParseArgs(tc.args)
			if err == nil {
				t.Fatalf("ParseArgs(%v) = %+v, nil; want error %v", tc.args, cmd, tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseArgs(%v) error = %v, want errors.Is(..., %v)", tc.args, err, tc.wantErr)
			}
			if cmd.Kind != cli.CommandInvalid || cmd.Kind.IsValid() {
				t.Fatalf("failed ParseArgs returned valid CommandKind %v", cmd.Kind)
			}
		})
	}
}

func TestParseArgsServeOmittedVsSetFlags(t *testing.T) {
	defer goleak.VerifyNone(t)

	bare, err := cli.ParseArgs([]string{"serve"})
	if err != nil {
		t.Fatalf("ParseArgs(serve) unexpected error: %v", err)
	}

	if bare.Serve.ConfigPath.IsSome() ||
		bare.Serve.Dir.IsSome() ||
		bare.Serve.TempDir.IsSome() ||
		bare.Serve.StateDir.IsSome() ||
		bare.Serve.ListenAddr.IsSome() ||
		bare.Serve.ListenPort.IsSome() ||
		bare.Serve.Secret.IsValid() ||
		bare.Serve.SecretSet ||
		bare.Serve.CORSAllowOrigin.IsSome() ||
		bare.Serve.LogLevel.IsSome() ||
		bare.Serve.LogFormat.IsSome() ||
		bare.Serve.LogFile.IsSome() ||
		bare.Serve.MaxConcurrentDownloads.IsSome() ||
		bare.Serve.WebUI.IsSome() ||
		bare.Serve.WebUIDir.IsSome() {
		t.Fatalf("bare serve should have all optional flags unset, got: %+v", bare.Serve)
	}

	fullArgs := []string{
		"serve",
		"--config", "/etc/kakera/config.yaml",
		"--dir", "/data/downloads",
		"--temp-dir", "/tmp/kakera-part",
		"--state-dir", "/var/lib/kakera",
		"--listen-addr", " 0.0.0.0 ",
		"--listen-port", "6801",
		"--secret", "my-api-token-42",
		"--cors-allow-origin", "https://ui.example.com",
		"--log-level", "WARNING",
		"--log-format", "JSON",
		"--log-file", "/var/log/kakera.log",
		"--max-concurrent-downloads", "12",
		"--web-ui",
		"--web-ui-dir", "/srv/webui",
	}
	full, err := cli.ParseArgs(fullArgs)
	if err != nil {
		t.Fatalf("ParseArgs(full) unexpected error: %v", err)
	}

	assertOptionEqual(t, "ConfigPath", full.Serve.ConfigPath, "/etc/kakera/config.yaml")
	assertOptionEqual(t, "Dir", full.Serve.Dir, "/data/downloads")
	assertOptionEqual(t, "TempDir", full.Serve.TempDir, "/tmp/kakera-part")
	assertOptionEqual(t, "StateDir", full.Serve.StateDir, "/var/lib/kakera")
	assertOptionEqual(t, "ListenAddr", full.Serve.ListenAddr, "0.0.0.0")
	assertOptionEqual(t, "ListenPort", full.Serve.ListenPort, 6801)
	assertOptionEqual(t, "CORSAllowOrigin", full.Serve.CORSAllowOrigin, "https://ui.example.com")
	assertOptionEqual(t, "LogLevel", full.Serve.LogLevel, "warn")
	assertOptionEqual(t, "LogFormat", full.Serve.LogFormat, "json")
	assertOptionEqual(t, "LogFile", full.Serve.LogFile, "/var/log/kakera.log")
	assertOptionEqual(t, "MaxConcurrentDownloads", full.Serve.MaxConcurrentDownloads, 12)
	assertOptionEqual(t, "WebUI", full.Serve.WebUI, true)
	assertOptionEqual(t, "WebUIDir", full.Serve.WebUIDir, "/srv/webui")

	if !full.Serve.SecretSet {
		t.Fatal("SecretSet = false, want true")
	}
	if !full.Serve.Secret.IsValid() {
		t.Fatal("Secret must be valid")
	}
	if !full.Serve.Secret.EqualString("my-api-token-42") {
		t.Fatal("Secret content mismatch")
	}
}

func TestParseArgsServeShortAliasesAndBoundaryValues(t *testing.T) {
	defer goleak.VerifyNone(t)

	cmd, err := cli.ParseArgs([]string{
		"serve",
		"-c", "/first.yaml",
		"-d", "/first-dir",
		"--listen-port", "0",
		"--max-concurrent-downloads", "1",
		"--log-file", "",
		"--cors-allow-origin", "",
	})
	if err != nil {
		t.Fatalf("ParseArgs unexpected error: %v", err)
	}

	assertOptionEqual(t, "ConfigPath", cmd.Serve.ConfigPath, "/first.yaml")
	assertOptionEqual(t, "Dir", cmd.Serve.Dir, "/first-dir")
	assertOptionEqual(t, "ListenPort", cmd.Serve.ListenPort, 0)
	assertOptionEqual(t, "MaxConcurrentDownloads", cmd.Serve.MaxConcurrentDownloads, 1)
	assertOptionEqual(t, "LogFile", cmd.Serve.LogFile, "")
	assertOptionEqual(t, "CORSAllowOrigin", cmd.Serve.CORSAllowOrigin, "")

	cmd2, err := cli.ParseArgs([]string{
		"serve",
		"-c", "/first.yaml",
		"--config", "/second.yaml",
		"-d", "/first-dir",
		"--dir", "/second-dir",
		"--listen-port", "65535",
		"--max-concurrent-downloads", "1000",
		"--log-level", "DEBUG",
		"--log-format", "Text",
		"--cors-allow-origin", "*",
	})
	if err != nil {
		t.Fatalf("ParseArgs upper bounds unexpected error: %v", err)
	}

	assertOptionEqual(t, "ConfigPath", cmd2.Serve.ConfigPath, "/second.yaml")
	assertOptionEqual(t, "Dir", cmd2.Serve.Dir, "/second-dir")
	assertOptionEqual(t, "ListenPort", cmd2.Serve.ListenPort, 65535)
	assertOptionEqual(t, "MaxConcurrentDownloads", cmd2.Serve.MaxConcurrentDownloads, 1000)
	assertOptionEqual(t, "LogLevel", cmd2.Serve.LogLevel, "debug")
	assertOptionEqual(t, "LogFormat", cmd2.Serve.LogFormat, "text")
	assertOptionEqual(t, "CORSAllowOrigin", cmd2.Serve.CORSAllowOrigin, "*")
}

func TestParseArgsServeInvalidFlags(t *testing.T) {
	defer goleak.VerifyNone(t)

	invalidCases := []struct {
		name string
		args []string
	}{
		{name: "unknown flag", args: []string{"serve", "--no-such-flag"}},
		{name: "removed legacy rpc-listen-addr", args: []string{"serve", "--rpc-listen-addr", "127.0.0.1"}},
		{name: "removed legacy rpc-listen-port", args: []string{"serve", "--rpc-listen-port", "6800"}},
		{name: "removed legacy rpc-secret", args: []string{"serve", "--rpc-secret", "tok"}},
		{name: "removed legacy rpc-allow-origin-all", args: []string{"serve", "--rpc-allow-origin-all"}},
		{name: "negative port", args: []string{"serve", "--listen-port", "-1"}},
		{name: "port 65536", args: []string{"serve", "--listen-port", "65536"}},
		{name: "port 70000", args: []string{"serve", "--listen-port", "70000"}},
		{name: "port non-numeric", args: []string{"serve", "--listen-port", "abc"}},
		{name: "max-concurrent zero", args: []string{"serve", "--max-concurrent-downloads", "0"}},
		{name: "max-concurrent negative", args: []string{"serve", "--max-concurrent-downloads", "-3"}},
		{name: "max-concurrent above cap", args: []string{"serve", "--max-concurrent-downloads", "1001"}},
		{name: "max-concurrent non-numeric", args: []string{"serve", "--max-concurrent-downloads", "many"}},
		{name: "invalid log level", args: []string{"serve", "--log-level", "trace"}},
		{name: "empty log level", args: []string{"serve", "--log-level", ""}},
		{name: "invalid log format", args: []string{"serve", "--log-format", "yaml"}},
		{name: "empty log format", args: []string{"serve", "--log-format", ""}},
		{name: "CRLF cors-allow-origin", args: []string{"serve", "--cors-allow-origin", "https://a.test\r\n"}},
		{name: "empty config", args: []string{"serve", "--config", ""}},
		{name: "whitespace config", args: []string{"serve", "--config", "   "}},
		{name: "newline config", args: []string{"serve", "--config", "a\nb"}},
		{name: "empty dir", args: []string{"serve", "--dir", ""}},
		{name: "empty temp-dir", args: []string{"serve", "--temp-dir", ""}},
		{name: "empty state-dir", args: []string{"serve", "--state-dir", ""}},
		{name: "empty listen addr", args: []string{"serve", "--listen-addr", ""}},
		{name: "CRLF listen addr", args: []string{"serve", "--listen-addr", "127.0.0.1\r\n"}},
		{name: "NUL log file", args: []string{"serve", "--log-file", "kakera\x00.log"}},
		{name: "whitespace-only log file", args: []string{"serve", "--log-file", "   "}},
		{name: "missing secret argument", args: []string{"serve", "--secret"}},
		{name: "invalid web-ui bool", args: []string{"serve", "--web-ui=maybe"}},
		{name: "empty web-ui-dir", args: []string{"serve", "--web-ui-dir", ""}},
		{name: "whitespace web-ui-dir", args: []string{"serve", "--web-ui-dir", "   "}},
		{name: "control char web-ui-dir", args: []string{"serve", "--web-ui-dir", "/srv/web\nui"}},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := cli.ParseArgs(tc.args)
			if err == nil {
				t.Fatalf("ParseArgs(%v) = %+v, nil; want ErrInvalidFlag", tc.args, cmd)
			}
			if !errors.Is(err, cli.ErrInvalidFlag) {
				t.Fatalf("ParseArgs(%v) error = %v, want ErrInvalidFlag", tc.args, err)
			}
			if cmd.Kind != cli.CommandInvalid {
				t.Fatalf("Kind = %v, want CommandInvalid", cmd.Kind)
			}
			if cmd.Serve.Secret.IsValid() {
				t.Fatal("failed ParseArgs must not return valid Secret")
			}
		})
	}
}

func TestParseArgsSecretLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)

	emptyCmd, err := cli.ParseArgs([]string{"serve", "--secret", ""})
	if err != nil {
		t.Fatalf("ParseArgs(empty secret) unexpected error: %v", err)
	}
	if !emptyCmd.Serve.SecretSet || emptyCmd.Serve.Secret.IsValid() {
		t.Fatalf("empty --secret = (set=%v, valid=%v), want (true, false)", emptyCmd.Serve.SecretSet, emptyCmd.Serve.Secret.IsValid())
	}

	secretCmd, err := cli.ParseArgs([]string{"serve", "--secret", "alpha-secret-999"})
	if err != nil {
		t.Fatalf("ParseArgs(secret) unexpected error: %v", err)
	}
	boxRef := secretCmd.Serve.Secret
	if !secretCmd.Serve.SecretSet || !boxRef.EqualString("alpha-secret-999") {
		t.Fatal("expected valid secret.Box matching --secret")
	}
}

func TestParseArgsSecretOverrideAndMalformedReset(t *testing.T) {
	defer goleak.VerifyNone(t)

	overrideCmd, err := cli.ParseArgs([]string{"serve", "--secret", "first-secret", "--secret", "second-secret"})
	if err != nil {
		t.Fatalf("ParseArgs repeated secret error: %v", err)
	}
	if !overrideCmd.Serve.Secret.EqualString("second-secret") {
		t.Fatal("repeated --secret should keep last value")
	}

	clearCmd, err := cli.ParseArgs([]string{"serve", "--secret", "first-secret", "--secret="})
	if err != nil {
		t.Fatalf("ParseArgs clear secret error: %v", err)
	}
	if !clearCmd.Serve.SecretSet || clearCmd.Serve.Secret.IsValid() {
		t.Fatal("clearing --secret with empty string should leave SecretSet=true and Secret invalid")
	}

	badAfterGood, err := cli.ParseArgs([]string{"serve", "--secret", "first-secret", "--secret", "bad\nsecret"})
	if !errors.Is(err, cli.ErrInvalidFlag) || badAfterGood.Kind != cli.CommandInvalid || badAfterGood.Serve.Secret.IsValid() {
		t.Fatalf("malformed after valid = (%+v, %v), want CommandInvalid/ErrInvalidFlag with invalid Secret", badAfterGood, err)
	}

	helpCmd, err := cli.ParseArgs([]string{"serve", "--secret", "ephemeral-secret", "--help"})
	if err != nil {
		t.Fatalf("ParseArgs(serve --secret ... --help) unexpected error: %v", err)
	}
	if helpCmd.Kind != cli.CommandHelp || helpCmd.HelpTopic != "serve" || helpCmd.Serve.Secret.IsValid() {
		t.Fatalf("unexpected help result: %+v", helpCmd)
	}
}

func TestParseArgsSecretZeroEcho(t *testing.T) {
	defer goleak.VerifyNone(t)

	const canary = "SuperSecretCanaryXYZ987"
	echoVectors := [][]string{
		{"serve", "--secret", canary + "\nbad"},
		{"serve", "--secret", canary + "\x00bad"},
		{"serve", "--secret", canary + "\nbad", "--secret", "later-valid-secret"},
		{"serve", "--secret", "earlier-valid-secret", "--secret", canary + "\rbad", "--secret", "later-valid-secret"},
		{"serve", "--secret", canary, "--listen-port", "-1"},
		{"serve", "--secret", canary, "--unknown-flag"},
		{"serve", "--secret", canary, "unexpected-pos"},
		{"serve", "---secret=" + canary},
		{"serve", `---secret="` + canary + `"`},
		{"---secret=" + canary},
		{"--secret=" + canary},
		{"serve", "--rpc-secret=" + canary},
		{"serve", "--listen-port", "token:" + canary},
		{"serve", "--log-level", "https://user:" + canary + "@example.com/file?passkey=" + canary},
		{"serve", "token:" + canary},
		{"token:" + canary},
	}
	for _, vec := range echoVectors {
		cmd, parseErr := cli.ParseArgs(vec)
		if parseErr == nil {
			t.Fatalf("ParseArgs(%v) succeeded; want error", vec)
		}
		if cmd.Kind != cli.CommandInvalid || cmd.Serve.Secret.IsValid() {
			t.Fatalf("ParseArgs(%v) returned non-fail-closed command %+v on error", vec, cmd)
		}
		if strings.Contains(parseErr.Error(), canary) {
			t.Fatalf("ParseArgs(%v) leaked secret canary in error: %q", vec, parseErr.Error())
		}
	}

	t.Run("malformed_secret_not_cleared_by_later_valid_flag", func(t *testing.T) {
		if _, err := cli.ParseArgs([]string{"serve", "--secret", canary + "\nbad", "--secret", "later-valid"}); !errors.Is(err, cli.ErrInvalidFlag) {
			t.Fatalf("malformed then valid --secret error = %v, want ErrInvalidFlag", err)
		}
	})

	_, tokErr := cli.ParseArgs([]string{"serve", "token:" + canary})
	if tokErr == nil || !strings.Contains(tokErr.Error(), redact.Placeholder) {
		t.Fatalf("expected redacted placeholder in error, got: %v", tokErr)
	}
}

func TestParseArgsServeWebUIImplications(t *testing.T) {
	defer goleak.VerifyNone(t)

	cmd1, err := cli.ParseArgs([]string{"serve", "--web-ui"})
	if err != nil {
		t.Fatalf("ParseArgs(--web-ui): %v", err)
	}
	assertOptionEqual(t, "WebUI", cmd1.Serve.WebUI, true)
	if cmd1.Serve.WebUIDir.IsSome() {
		t.Fatalf("WebUIDir should be None, got %v", cmd1.Serve.WebUIDir)
	}

	cmd2, err := cli.ParseArgs([]string{"serve", "--web-ui-dir", "/srv/webui"})
	if err != nil {
		t.Fatalf("ParseArgs(--web-ui-dir): %v", err)
	}
	assertOptionEqual(t, "WebUI", cmd2.Serve.WebUI, true)
	assertOptionEqual(t, "WebUIDir", cmd2.Serve.WebUIDir, "/srv/webui")

	for _, args := range [][]string{
		{"serve", "--web-ui-dir", "/srv/webui", "--web-ui=false"},
		{"serve", "--web-ui=false", "--web-ui-dir", "/srv/webui"},
	} {
		cmd3, err := cli.ParseArgs(args)
		if err != nil {
			t.Fatalf("ParseArgs(%v): %v", args, err)
		}
		assertOptionEqual(t, "WebUI", cmd3.Serve.WebUI, false)
		assertOptionEqual(t, "WebUIDir", cmd3.Serve.WebUIDir, "/srv/webui")
	}
}

func TestParseArgsImportSession(t *testing.T) {
	defer goleak.VerifyNone(t)

	cmd, err := cli.ParseArgs([]string{"import-session", "/var/lib/aria2/aria2.session"})
	if err != nil {
		t.Fatalf("ParseArgs(import-session positional): %v", err)
	}
	if cmd.Kind != cli.CommandImportSession {
		t.Fatalf("Kind = %v, want CommandImportSession", cmd.Kind)
	}
	if cmd.ImportSession.SessionPath != "/var/lib/aria2/aria2.session" || cmd.ImportSession.DryRun || cmd.ImportSession.IsDaemonMode() {
		t.Fatalf("unexpected ImportSession: %+v", cmd.ImportSession)
	}
	if cmd.ImportSession.ConfigPath.IsSome() || cmd.ImportSession.Dir.IsSome() ||
		cmd.ImportSession.TempDir.IsSome() || cmd.ImportSession.StateDir.IsSome() ||
		cmd.ImportSession.LogLevel.IsSome() || cmd.ImportSession.LogFormat.IsSome() ||
		cmd.ImportSession.APIURL.IsSome() || cmd.ImportSession.Token.IsSome() || cmd.ImportSession.Timeout.IsSome() {
		t.Fatalf("omitted optional flags should be None: %+v", cmd.ImportSession)
	}

	fullOffline, err := cli.ParseArgs([]string{
		"import-session",
		"-i", "/first.session",
		"--input", "/final.session",
		"-c", "/etc/kakera.yaml",
		"-d", "/data/downloads",
		"--temp-dir", "/data/tmp",
		"--state-dir", "/data/state",
		"--log-level", "DEBUG",
		"--log-format", "JSON",
		"--dry-run",
		"--json",
	})
	if err != nil {
		t.Fatalf("ParseArgs(import-session offline full): %v", err)
	}
	if fullOffline.Kind != cli.CommandImportSession || fullOffline.ImportSession.SessionPath != "/final.session" ||
		!fullOffline.ImportSession.DryRun || !fullOffline.ImportSession.JSON || fullOffline.ImportSession.IsDaemonMode() {
		t.Fatalf("unexpected ImportSession fullOffline: %+v", fullOffline.ImportSession)
	}
	assertOptionEqual(t, "ConfigPath", fullOffline.ImportSession.ConfigPath, "/etc/kakera.yaml")
	assertOptionEqual(t, "Dir", fullOffline.ImportSession.Dir, "/data/downloads")
	assertOptionEqual(t, "TempDir", fullOffline.ImportSession.TempDir, "/data/tmp")
	assertOptionEqual(t, "StateDir", fullOffline.ImportSession.StateDir, "/data/state")
	assertOptionEqual(t, "LogLevel", fullOffline.ImportSession.LogLevel, "debug")
	assertOptionEqual(t, "LogFormat", fullOffline.ImportSession.LogFormat, "json")

	posWithFlags, err := cli.ParseArgs([]string{"import-session", "/my/aria2.session", "--dry-run=true", "--state-dir", "/st"})
	if err != nil {
		t.Fatalf("ParseArgs(import-session interleaved): %v", err)
	}
	if posWithFlags.ImportSession.SessionPath != "/my/aria2.session" || !posWithFlags.ImportSession.DryRun {
		t.Fatalf("unexpected posWithFlags: %+v", posWithFlags.ImportSession)
	}
	assertOptionEqual(t, "StateDir", posWithFlags.ImportSession.StateDir, "/st")

	daemonCmd, err := cli.ParseArgs([]string{
		"import-session",
		"/my/aria2.session",
		"--api-url", "http://127.0.0.1:6800/",
		"--secret", "daemon-tok-1",
		"--timeout", "30s",
		"--json",
		"--dry-run",
	})
	if err != nil {
		t.Fatalf("ParseArgs(import-session daemon): %v", err)
	}
	if !daemonCmd.ImportSession.IsDaemonMode() || !daemonCmd.ImportSession.JSON || !daemonCmd.ImportSession.DryRun {
		t.Fatalf("unexpected daemon ImportSession: %+v", daemonCmd.ImportSession)
	}
	assertOptionEqual(t, "APIURL", daemonCmd.ImportSession.APIURL, "http://127.0.0.1:6800")
	tok, err := daemonCmd.ImportSession.ResolveToken(nil)
	if err != nil || tok != "daemon-tok-1" {
		t.Fatalf("ResolveToken = (%q, %v), want daemon-tok-1", tok, err)
	}
	if daemonCmd.ImportSession.ResolveTimeout() != 30*1e9 {
		t.Fatalf("ResolveTimeout = %v, want 30s", daemonCmd.ImportSession.ResolveTimeout())
	}

	daemonEnvCmd, err := cli.ParseArgs([]string{"import-session", "--api-url", "http://127.0.0.1:6800", "/my/aria2.session"})
	if err != nil {
		t.Fatalf("ParseArgs(import-session daemon env): %v", err)
	}
	envTok, err := daemonEnvCmd.ImportSession.ResolveToken(func(k string) (string, bool) {
		if k == cli.EnvSecret {
			return "env-secret-tok", true
		}
		return "", false
	})
	if err != nil || envTok != "env-secret-tok" {
		t.Fatalf("ResolveToken(env) = (%q, %v), want env-secret-tok", envTok, err)
	}
}

func TestParseArgsImportSessionErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	const canary = "ImportSecretCanary555"
	cases := []struct {
		name    string
		args    []string
		wantErr error
	}{
		{name: "missing path", args: []string{"import-session"}, wantErr: cli.ErrInvalidArgs},
		{name: "missing path with dry-run", args: []string{"import-session", "--dry-run"}, wantErr: cli.ErrInvalidArgs},
		{name: "both input and positional", args: []string{"import-session", "-i", "/a.session", "/b.session"}, wantErr: cli.ErrInvalidArgs},
		{name: "extra positional arg", args: []string{"import-session", "/a.session", "/b.session"}, wantErr: cli.ErrInvalidArgs},
		{name: "empty positional", args: []string{"import-session", ""}, wantErr: cli.ErrInvalidArgs},
		{name: "whitespace positional", args: []string{"import-session", "   "}, wantErr: cli.ErrInvalidArgs},
		{name: "newline positional", args: []string{"import-session", "/a\n.session"}, wantErr: cli.ErrInvalidArgs},
		{name: "nul positional", args: []string{"import-session", "/a\x00.session"}, wantErr: cli.ErrInvalidArgs},
		{name: "unknown flag", args: []string{"import-session", "--bogus", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "empty input flag", args: []string{"import-session", "--input", ""}, wantErr: cli.ErrInvalidFlag},
		{name: "invalid log level", args: []string{"import-session", "--log-level", "trace", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "invalid log format", args: []string{"import-session", "--log-format", "xml", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "invalid dry-run bool", args: []string{"import-session", "--dry-run=maybe", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "api-url conflict with config", args: []string{"import-session", "--api-url", "http://127.0.0.1:6800", "--config", "/etc/k.yaml", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "api-url conflict with dir", args: []string{"import-session", "--api-url", "http://127.0.0.1:6800", "--dir", "/dl", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "api-url conflict with temp-dir", args: []string{"import-session", "--api-url", "http://127.0.0.1:6800", "--temp-dir", "/tmp", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "api-url conflict with state-dir", args: []string{"import-session", "--api-url", "http://127.0.0.1:6800", "--state-dir", "/st", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "api-url conflict with log-level", args: []string{"import-session", "--api-url", "http://127.0.0.1:6800", "--log-level", "debug", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "api-url conflict with log-format", args: []string{"import-session", "--api-url", "http://127.0.0.1:6800", "--log-format", "json", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "token without api-url", args: []string{"import-session", "--token", canary, "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "secret without api-url", args: []string{"import-session", "--secret", canary, "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "timeout without api-url", args: []string{"import-session", "--timeout", "10s", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "control char token redacted", args: []string{"import-session", "--api-url", "http://127.0.0.1:6800", "--token", canary + "\n", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "invalid api-url redacted", args: []string{"import-session", "--api-url", "ftp://user:" + canary + "@127.0.0.1:6800", "/a.session"}, wantErr: cli.ErrInvalidFlag},
		{name: "redacts secret in extra positional", args: []string{"import-session", "/a.session", "token:" + canary}, wantErr: cli.ErrInvalidArgs},
		{name: "redacts secret in bad flag value", args: []string{"import-session", "--log-level", "https://u:" + canary + "@example.com/dl"}, wantErr: cli.ErrInvalidFlag},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := cli.ParseArgs(tc.args)
			if err == nil {
				t.Fatalf("ParseArgs(%v) succeeded; want %v", tc.args, tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("ParseArgs(%v) error = %v, want %v", tc.args, err, tc.wantErr)
			}
			if cmd.Kind != cli.CommandInvalid {
				t.Fatalf("Kind = %v, want CommandInvalid", cmd.Kind)
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatalf("error leaked secret canary: %q", err.Error())
			}
		})
	}
}

func TestFormatUsageAndVersion(t *testing.T) {
	defer goleak.VerifyNone(t)

	usage := cli.FormatUsage("")
	for _, want := range []string{
		"Usage:", "kakera <command> [flags]", "kakera [flags] <url|magnet|.torrent|.meta4>...",
		"get", "serve", "add", "add-torrent", "add-metalink", "ls", "status", "pause", "resume", "retry", "recheck", "finish",
		"relocate", "rm", "hotswap", "config", "cookies", "bt-bans", "watch", "rss", "tui",
		"import-session", "version", "help", "--help", "--version",
	} {
		if !strings.Contains(usage, want) {
			t.Errorf("FormatUsage(\"\") missing %q:\n%s", want, usage)
		}
	}
	if strings.Contains(usage, "\x1b[") {
		t.Fatalf("FormatUsage must not emit raw ANSI escape sequences: %q", usage)
	}

	customUsage := cli.FormatUsage("custom-kakera")
	if !strings.Contains(customUsage, "custom-kakera <command> [flags]") {
		t.Fatalf("FormatUsage did not use custom program name:\n%s", customUsage)
	}

	serveUsage := cli.FormatServeUsage("")
	requiredFlags := []string{
		"--config", "-c",
		"--dir", "-d",
		"--temp-dir",
		"--state-dir",
		"--listen-addr",
		"--listen-port",
		"--secret",
		"--cors-allow-origin",
		"--web-ui",
		"--web-ui-dir",
		"--max-concurrent-downloads",
		"--log-level",
		"--log-format",
		"--log-file",
		"--help",
	}
	for _, flagName := range requiredFlags {
		if !strings.Contains(serveUsage, flagName) {
			t.Errorf("FormatServeUsage missing flag %q:\n%s", flagName, serveUsage)
		}
	}
	if strings.Contains(serveUsage, "\x1b[") {
		t.Fatalf("FormatServeUsage must not emit raw ANSI escape sequences: %q", serveUsage)
	}

	importUsage := cli.FormatImportSessionUsage("")
	importFlags := []string{
		"kakera import-session",
		"-i", "--input",
		"--api-url", "--token", "--secret", "--timeout", "--json",
		"-c", "--config",
		"-d", "--dir",
		"--temp-dir",
		"--state-dir",
		"--log-level",
		"--log-format",
		"--dry-run",
		"--help",
	}
	for _, flagName := range importFlags {
		if !strings.Contains(importUsage, flagName) {
			t.Errorf("FormatImportSessionUsage missing %q:\n%s", flagName, importUsage)
		}
	}
	if strings.Contains(importUsage, "\x1b[") {
		t.Fatalf("FormatImportSessionUsage must not emit raw ANSI escape sequences: %q", importUsage)
	}

	defaultVer := cli.FormatVersion("", "", "")
	if defaultVer != "kakera dev (commit unknown, built unknown)\n" {
		t.Fatalf("FormatVersion default = %q", defaultVer)
	}

	explicitVer := cli.FormatVersion("v1.0.0", "c817c87", "2026-12-13T00:00:00Z")
	wantVer := "kakera v1.0.0 (commit c817c87, built 2026-12-13T00:00:00Z)\n"
	if explicitVer != wantVer {
		t.Fatalf("FormatVersion explicit = %q, want %q", explicitVer, wantVer)
	}
}

func assertOptionEqual[T comparable](t *testing.T, name string, opt interface {
	Get() (T, bool)
}, want T) {
	t.Helper()
	got, ok := opt.Get()
	if !ok {
		t.Fatalf("%s = None, want Some(%v)", name, want)
	}
	if got != want {
		t.Fatalf("%s = Some(%v), want Some(%v)", name, got, want)
	}
}
