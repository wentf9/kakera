package seamguard

import (
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestDefaultRulesIntegrity(t *testing.T) {
	rules := defaultRules()
	if len(rules) != 7 {
		t.Fatalf("expected 7 active seamguard rules, got %d", len(rules))
	}
	seenIDs := make(map[string]bool, len(rules))
	var ids []string
	for _, r := range rules {
		assertRuleValid(t, r, seenIDs)
		if !r.Active {
			t.Fatalf("expected seamguard rule %s to be active", r.ID)
		}
		ids = append(ids, r.ID)
	}
	for _, want := range []string{"SG-01", "SG-02", "SG-03", "SG-04", "SG-05", "SG-06", "SG-07"} {
		if !slices.Contains(ids, want) {
			t.Fatalf("missing expected rule slot %s in %v", want, ids)
		}
	}
}

func assertRuleValid(t *testing.T, r SeamRule, seenIDs map[string]bool) {
	t.Helper()
	if r.ID == "" || seenIDs[r.ID] {
		t.Fatalf("invalid or duplicate rule ID: %q", r.ID)
	}
	seenIDs[r.ID] = true
	if r.CanonicalAPI == "" || r.Diagnostic == "" || r.ActivationRef == "" {
		t.Fatalf("rule %s missing metadata", r.ID)
	}
	if r.Kind != RuleKindRawANSISGR && r.Kind != RuleKindInterfaceMethod && len(r.Targets) == 0 {
		t.Fatalf("rule %s missing targets", r.ID)
	}
	for _, tgt := range r.Targets {
		if tgt.PkgPath == "" || len(tgt.Names) == 0 {
			t.Fatalf("rule %s has incomplete target: %+v", r.ID, tgt)
		}
	}
	switch r.Kind {
	case RuleKindCall, RuleKindSymbolUse, RuleKindRawANSISGR, RuleKindReturnSymbol:
	case RuleKindCallArgPrefix:
		if len(r.ArgPrefixes) == 0 {
			t.Fatalf("rule %s missing ArgPrefixes", r.ID)
		}
	case RuleKindCallArgExact:
		if len(r.ArgExactValues) == 0 {
			t.Fatalf("rule %s missing ArgExactValues", r.ID)
		}
	case RuleKindInterfaceMethod:
		if len(r.MethodNames) == 0 {
			t.Fatalf("rule %s missing MethodNames", r.ID)
		}
	default:
		t.Fatalf("rule %s has invalid kind %d", r.ID, r.Kind)
	}
}

func TestMatchPkgPrefixBoundary(t *testing.T) {
	if !matchPkgPrefix("internal/entry", "internal/entry") {
		t.Fatal("exact match failed")
	}
	if !matchPkgPrefix("internal/entry/cli", "internal/entry") {
		t.Fatal("subpkg match failed")
	}
	if matchPkgPrefix("internal/entry2", "internal/entry") {
		t.Fatal("sibling prefix false match")
	}
	if matchPkgPrefix("cmd/kakera", "") {
		t.Fatal("empty prefix should not match")
	}
}

func TestContainsANSISGR(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{name: "basic red", in: "\x1b[31m", want: true},
		{name: "reset", in: "\x1b[0m", want: true},
		{name: "bold red", in: "\x1b[1;31m", want: true},
		{name: "ansi256", in: "\x1b[38;5;117m", want: true},
		{name: "truecolor", in: "\x1b[38;2;1;2;3m", want: true},
		{name: "colon subparam", in: "\x1b[38:2::255:0:0m", want: true},
		{name: "empty sgr reset", in: "\x1b[m", want: true},
		{name: "octal esc", in: "\033[7m", want: true},
		{name: "embedded in text", in: "prefix \x1b[32mOK\x1b[0m suffix", want: true},
		{name: "double esc recovery", in: "\x1b\x1b[31m", want: true},
		{name: "non-sgr followed by sgr", in: "\x1b[?25h\x1b[31m", want: true},
		{name: "show cursor", in: "\x1b[?25h", want: false},
		{name: "erase line", in: "\x1b[K", want: false},
		{name: "clear home", in: "\x1b[2J\x1b[H", want: false},
		{name: "plain text", in: "plain text", want: false},
		{name: "unterminated sgr", in: "\x1b[31", want: false},
		{name: "private param ending m", in: "\x1b[?25m", want: false},
		{name: "osc title", in: "\x1b]0;title\x07", want: false},
		{name: "raw escaped backslash", in: `\x1b[31m`, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := containsANSISGR(tc.in); got != tc.want {
				t.Fatalf("containsANSISGR(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestSeamGuardInactiveRuleSkipped(t *testing.T) {
	inactive := defaultRules()
	for i := range inactive {
		inactive[i].Active = false
	}
	files := map[string]string{
		"github.com/wentf9/kakera/internal/entry/cli/cli.go": strings.Join([]string{
			"package cli",
			`const s = "\x1b[31mred\x1b[0m"`,
			"func Use() string { return s }",
			"",
		}, "\n"),
	}
	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatalf("WriteFiles failed: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, newAnalyzerWithRules(inactive), "github.com/wentf9/kakera/internal/entry/cli")
}

func TestSeamGuardP1RulesActiveByDefault(t *testing.T) {
	files := map[string]string{
		"github.com/wentf9/kakera/core/ports/ports.go": strings.Join([]string{
			"package ports",
			`import "io"`,
			"type RandomAccessFile interface {",
			"	io.ReaderAt",
			"	io.WriterAt",
			"}",
			"type DiskSink interface { Submit(off int64, p []byte) error }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/domain/interval/interval.go": strings.Join([]string{
			"package interval",
			"type Set struct{}",
			"func (*Set) Add(start, end int64) {}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/internal/rangesteal/worker.go": strings.Join([]string{
			"package rangesteal",
			"import (",
			`	"io"`,
			`	"github.com/wentf9/kakera/core/domain/interval"`,
			`	"github.com/wentf9/kakera/core/ports"`,
			")",
			"func Run(f ports.RandomAccessFile, sink ports.DiskSink, s *interval.Set) {",
			"	_, _ = f.WriteAt(nil, 0) // want `seamguard\\[SG-01\\]: .*BufferedFileSink`",
			"	var w io.WriterAt = f",
			"	_, _ = w.WriteAt(nil, 0) // want `seamguard\\[SG-01\\]: .*BufferedFileSink`",
			"	_, _ = ports.RandomAccessFile.WriteAt(f, nil, 0) // want `seamguard\\[SG-01\\]: .*BufferedFileSink`",
			"	_, _ = f.ReadAt(nil, 0)",
			"	_ = sink.Submit(0, nil)",
			"	s.Add(0, 10)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/disk/sink.go": strings.Join([]string{
			"package disk",
			"import (",
			`	"github.com/wentf9/kakera/core/domain/interval"`,
			`	"github.com/wentf9/kakera/core/ports"`,
			")",
			"func Write(f ports.RandomAccessFile, s *interval.Set) {",
			"	_, _ = f.WriteAt(nil, 0)",
			"	s.Add(0, 10) // want `seamguard\\[SG-02\\]: .*AckFlushed`",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/entry/aria2rpc/rpc.go": strings.Join([]string{
			"package aria2rpc",
			`import "log/slog"`,
			"func Log(val string) {",
			"	_ = slog.String(\"Authorization\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.Any(\"passkey\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"gid\", val)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/termstyle/styler.go": strings.Join([]string{
			"package termstyle",
			`const reset = "\x1b[0m"`,
			`func Red(s string) string { return "\x1b[31m" + s + reset }`,
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/entry/cli/cli.go": strings.Join([]string{
			"package cli",
			`const badRed = "\x1b[31m" // want ` + "`seamguard\\[SG-04\\]: .*internal/termstyle\\.Styler`",
			`const safeCursor = "\x1b[?25h"`,
			"func Use() (string, string) { return badRed, safeCursor }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/entry/cli/cli_test.go": strings.Join([]string{
			"package cli",
			`import "testing"`,
			`func TestExempt(t *testing.T) { _ = "\x1b[31m" }`,
			"",
		}, "\n"),
	}

	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatalf("WriteFiles failed: %v", err)
	}
	defer cleanup()

	analysistest.Run(
		t,
		dir,
		NewAnalyzer(),
		"github.com/wentf9/kakera/core/internal/rangesteal",
		"github.com/wentf9/kakera/internal/host/disk",
		"github.com/wentf9/kakera/internal/entry/aria2rpc",
		"github.com/wentf9/kakera/internal/termstyle",
		"github.com/wentf9/kakera/internal/entry/cli",
	)
}

func TestSeamGuardSG03ExpandedHostAndCmdScopes(t *testing.T) {
	files := map[string]string{
		"github.com/wentf9/kakera/internal/host/engine/http/http.go": strings.Join([]string{
			"package http",
			`import "log/slog"`,
			"func Log(val string) {",
			"	_ = slog.String(\"Authorization\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.Any(\"proxy-authorization\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"url\", val)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/engine/bt/bt.go": strings.Join([]string{
			"package bt",
			`import "log/slog"`,
			"func Log(val string) {",
			"	_ = slog.String(\"passkey\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"tracker\", val)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/sys/sys.go": strings.Join([]string{
			"package sys",
			`import "log/slog"`,
			"func Log(val string) {",
			"	_ = slog.Any(\"token\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"host\", val)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/config/config.go": strings.Join([]string{
			"package config",
			`import "log/slog"`,
			"func Log(val string) {",
			"	_ = slog.String(\"rpc_secret\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"path\", val)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/automation/automation.go": strings.Join([]string{
			"package automation",
			`import "log/slog"`,
			"func Log(val string) {",
			"	_ = slog.String(\"cookie\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"rsskey\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.Any(\"rss_key\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"rss-key\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"dlkey\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.Any(\"dl_key\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"dl-key\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	slog.Info(\"poll\", \"rsskey\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"feed_id\", val)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/entry/httpserver/server.go": strings.Join([]string{
			"package httpserver",
			`import "log/slog"`,
			"func Log(val string) {",
			"	_ = slog.String(\"Authorization\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	slog.Warn(\"req\", \"secret\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"addr\", val)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/entry/compat/auth.go": strings.Join([]string{
			"package compat",
			`import "log/slog"`,
			"func Log(val string) {",
			"	_ = slog.String(\"password\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"user\", val)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/entry/qbittorrent/auth.go": strings.Join([]string{
			"package qbittorrent",
			`import "log/slog"`,
			"func Log(val string) {",
			"	_ = slog.String(\"cookie\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"hash\", val)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/entry/transmission/auth.go": strings.Join([]string{
			"package transmission",
			`import "log/slog"`,
			"func Log(val string) {",
			"	_ = slog.String(\"Authorization\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"method\", val)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/cmd/kakera/main.go": strings.Join([]string{
			"package main",
			`import "log/slog"`,
			"func logCfg(val string) {",
			"	_ = slog.String(\"rpc-secret\", val) // want `seamguard\\[SG-03\\]: .*core/domain/redact`",
			"	_ = slog.String(\"addr\", val)",
			"}",
			"func main() { logCfg(\"x\") }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/domain/redact/redact.go": strings.Join([]string{
			"package redact",
			`import "log/slog"`,
			"func AllowedInRedact(val string) {",
			"	_ = slog.String(\"passkey\", val)",
			"}",
			"",
		}, "\n"),
	}

	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatalf("WriteFiles failed: %v", err)
	}
	defer cleanup()

	analysistest.Run(
		t,
		dir,
		NewAnalyzer(),
		"github.com/wentf9/kakera/internal/host/engine/http",
		"github.com/wentf9/kakera/internal/host/engine/bt",
		"github.com/wentf9/kakera/internal/host/sys",
		"github.com/wentf9/kakera/internal/host/config",
		"github.com/wentf9/kakera/internal/host/automation",
		"github.com/wentf9/kakera/internal/entry/httpserver",
		"github.com/wentf9/kakera/internal/entry/compat",
		"github.com/wentf9/kakera/internal/entry/qbittorrent",
		"github.com/wentf9/kakera/internal/entry/transmission",
		"github.com/wentf9/kakera/cmd/kakera",
		"github.com/wentf9/kakera/core/domain/redact",
	)
}

func TestSeamGuardSG03SlogKVVarargs(t *testing.T) {
	files := map[string]string{
		"github.com/wentf9/kakera/internal/host/engine/http/kv.go": strings.Join([]string{
			"package http",
			"import (",
			`	"context"`,
			`	"log/slog"`,
			")",
			"func LogKV(ctx context.Context, l *slog.Logger, val string) {",
			`	slog.Info("msg", "token", val) // want ` + "`seamguard\\[SG-03\\]: .*core/domain/redact`",
			`	slog.Info("msg", slog.String("ok", val), "passphrase", val) // want ` + "`seamguard\\[SG-03\\]: .*core/domain/redact`",
			`	l.WarnContext(ctx, "msg", "password", val) // want ` + "`seamguard\\[SG-03\\]: .*core/domain/redact`",
			`	l.Log(ctx, slog.LevelInfo, "msg", "secret_access_key", val) // want ` + "`seamguard\\[SG-03\\]: .*core/domain/redact`",
			`	_ = slog.With("passwd", val) // want ` + "`seamguard\\[SG-03\\]: .*core/domain/redact`",
			`	_ = slog.String("secret", val) // want ` + "`seamguard\\[SG-03\\]: .*core/domain/redact`",
			`	slog.Info("msg", "url", "token")`,
			`	slog.Info("msg", slog.String("ok", "x"), "host", val)`,
			"}",
			"",
		}, "\n"),
	}

	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatalf("WriteFiles failed: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, NewAnalyzer(), "github.com/wentf9/kakera/internal/host/engine/http")
}

func TestSeamGuardSG05BTLockOrder(t *testing.T) {
	files := map[string]string{
		"github.com/anacrolix/torrent/torrent.go": strings.Join([]string{
			"package torrent",
			"type Client struct{}",
			"func (*Client) Close() []error { return nil }",
			"func (*Client) Torrents() []*Torrent { return nil }",
			"type Torrent struct{}",
			"func (*Torrent) AllowDataUpload() {}",
			"func (*Torrent) Drop() {}",
			"func (*Torrent) Stats() int { return 0 }",
			"func (*Torrent) PieceStateRuns() int { return 0 }",
			"type Peer struct{}",
			"func (*Peer) Close() error { return nil }",
			"type PeerConn struct { Peer }",
			"func (*PeerConn) RemoteAddr() string { return \"\" }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/engine/bt/bt.go": strings.Join([]string{
			"package bt",
			`import "github.com/anacrolix/torrent"`,
			"type localHelper struct{}",
			"func (*localHelper) Close() {}",
			"type Engine struct {",
			"	pub  *torrent.Client",
			"	priv *torrent.Client",
			"}",
			"func (e *Engine) badClientLocked(c *torrent.Client) {",
			"	_ = c.Close() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"	_ = c.Torrents() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"	_ = (*torrent.Client).Close(c) // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"}",
			"func (e *Engine) badTorrentLocked(tor *torrent.Torrent) {",
			"	tor.AllowDataUpload() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"	_ = tor.Stats() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"	defer func() { tor.Drop() }() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"}",
			"func (e *Engine) badReadRLocked(tor *torrent.Torrent) int {",
			"	return tor.PieceStateRuns() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"}",
			"func badPeerConnLocked(pc *torrent.PeerConn) {",
			"	_ = pc.Close() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"	_ = pc.RemoteAddr() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"}",
			"func (e *Engine) detachClientsLocked(h *localHelper) (*torrent.Client, *torrent.Client) {",
			"	h.Close()",
			"	pub, priv := e.pub, e.priv",
			"	e.pub, e.priv = nil, nil",
			"	return pub, priv",
			"}",
			"func (e *Engine) unlockedCallsAllowed(c *torrent.Client, tor *torrent.Torrent, pc *torrent.PeerConn) {",
			"	_ = c.Close()",
			"	tor.AllowDataUpload()",
			"	_ = tor.Stats()",
			"	tor.Drop()",
			"	_ = pc.Close()",
			"	_ = pc.RemoteAddr()",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/engine/bt/bt_test.go": strings.Join([]string{
			"package bt",
			"import (",
			`	"testing"`,
			`	"github.com/anacrolix/torrent"`,
			")",
			"func assertHelperLocked(t *testing.T, tor *torrent.Torrent) {",
			"	t.Helper()",
			"	tor.Drop()",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/engine/http/other.go": strings.Join([]string{
			"package http",
			`import "github.com/anacrolix/torrent"`,
			"func otherPkgLocked(tor *torrent.Torrent) {",
			"	tor.Drop()",
			"}",
			"",
		}, "\n"),
	}

	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatalf("WriteFiles failed: %v", err)
	}
	defer cleanup()

	analysistest.Run(
		t,
		dir,
		NewAnalyzer(),
		"github.com/wentf9/kakera/internal/host/engine/bt",
		"github.com/wentf9/kakera/internal/host/engine/http",
	)
}

func TestSeamGuardSG05InlineLockSections(t *testing.T) {
	files := map[string]string{
		"github.com/anacrolix/torrent/torrent.go": strings.Join([]string{
			"package torrent",
			"type Client struct{}",
			"func (*Client) Close() []error { return nil }",
			"type Torrent struct{}",
			"func (*Torrent) AllowDataUpload() {}",
			"func (*Torrent) Drop() {}",
			"func (*Torrent) Stats() int { return 0 }",
			"type PeerConn struct{}",
			"func (*PeerConn) Close() error { return nil }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/engine/bt/inline.go": strings.Join([]string{
			"package bt",
			"import (",
			`	"sync"`,
			`	"github.com/anacrolix/torrent"`,
			")",
			"type Engine struct {",
			"	configMu sync.Mutex",
			"	mu       sync.Mutex",
			"}",
			"type Session struct {",
			"	updateMu sync.Mutex",
			"	stopMu   sync.Mutex",
			"	prioMu   sync.Mutex",
			"	mu       sync.RWMutex",
			"	once     sync.Once",
			"}",
			"func (s *Session) badInlineLock(tor *torrent.Torrent) {",
			"	s.mu.Lock()",
			"	_ = tor.Stats() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"	s.mu.Unlock()",
			"	_ = tor.Stats()",
			"}",
			"func (s *Session) badInlineRLock(tor *torrent.Torrent) {",
			"	s.mu.RLock()",
			"	_ = tor.Stats() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"	s.mu.RUnlock()",
			"	_ = tor.Stats()",
			"}",
			"func (s *Session) badDeferUnlock(tor *torrent.Torrent, pc *torrent.PeerConn) {",
			"	s.mu.Lock()",
			"	defer s.mu.Unlock()",
			"	tor.AllowDataUpload() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"	defer func() { _ = pc.Close() }() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"}",
			"func (s *Session) badSyncOnceUnderLock(tor *torrent.Torrent) {",
			"	s.mu.Lock()",
			"	s.once.Do(func() { tor.Drop() }) // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"	s.mu.Unlock()",
			"}",
			"func (s *Session) badAfterEarlyReturnUnlock(tor *torrent.Torrent, cond bool) {",
			"	s.mu.Lock()",
			"	if cond {",
			"		s.mu.Unlock()",
			"		tor.Drop()",
			"		return",
			"	}",
			"	_ = tor.Stats() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"	s.mu.Unlock()",
			"}",
			"func (e *Engine) goodUnlockedDeferAndOuterLocks(c *torrent.Client, tor *torrent.Torrent, s *Session) {",
			"	defer func() {",
			"		e.mu.Lock()",
			"		e.mu.Unlock()",
			"	}()",
			"	_ = c.Close()",
			"	e.configMu.Lock()",
			"	defer e.configMu.Unlock()",
			"	_ = c.Close()",
			"	s.updateMu.Lock()",
			"	defer s.updateMu.Unlock()",
			"	tor.AllowDataUpload()",
			"	s.prioMu.Lock()",
			"	defer s.prioMu.Unlock()",
			"	_ = tor.Stats()",
			"	s.stopMu.Lock()",
			"	defer s.stopMu.Unlock()",
			"	tor.Drop()",
			"}",
			"func (s *Session) goodUnlockBothBranches(tor *torrent.Torrent, cond bool) {",
			"	s.mu.Lock()",
			"	if cond {",
			"		s.mu.Unlock()",
			"	} else {",
			"		s.mu.Unlock()",
			"	}",
			"	_ = tor.Stats()",
			"}",
			"func badLocalMutex(tor *torrent.Torrent) {",
			"	var mu sync.Mutex",
			"	mu.Lock()",
			"	tor.Drop() // want `seamguard\\[SG-05\\]: .*Client\\._mu ABBA deadlock`",
			"	mu.Unlock()",
			"}",
			"",
		}, "\n"),
	}

	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatalf("WriteFiles failed: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, NewAnalyzer(), "github.com/wentf9/kakera/internal/host/engine/bt")
}

func TestSeamGuardSG06BTResolvedInfoHash(t *testing.T) {
	files := map[string]string{
		"github.com/anacrolix/torrent/torrent.go": strings.Join([]string{
			"package torrent",
			"type Hash [20]byte",
			"func (Hash) HexString() string { return \"\" }",
			"type Info struct{}",
			"type Torrent struct{}",
			"func (*Torrent) Info() *Info { return nil }",
			"func (*Torrent) InfoHash() Hash { return Hash{} }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/engine/bt/infohash.go": strings.Join([]string{
			"package bt",
			`import "github.com/anacrolix/torrent"`,
			"type Session struct{}",
			"type localTor struct{}",
			"func (*localTor) InfoHash() string { return \"\" }",
			"func resolvedTorrentInfoHash(tor *torrent.Torrent) (string, bool) {",
			"	if tor == nil || tor.Info() == nil {",
			"		return \"\", false",
			"	}",
			"	return tor.InfoHash().HexString(), true",
			"}",
			"func badDirect(tor *torrent.Torrent) {",
			"	_ = tor.InfoHash() // want `seamguard\\[SG-06\\]: .*resolvedTorrentInfoHash`",
			"	_ = (*torrent.Torrent).InfoHash(tor) // want `seamguard\\[SG-06\\]: .*resolvedTorrentInfoHash`",
			"	fn := func() { _ = tor.InfoHash() } // want `seamguard\\[SG-06\\]: .*resolvedTorrentInfoHash`",
			"	fn()",
			"}",
			"func (s *Session) resolvedTorrentInfoHash(tor *torrent.Torrent) {",
			"	_ = tor.InfoHash() // want `seamguard\\[SG-06\\]: .*resolvedTorrentInfoHash`",
			"}",
			"func allowedLocal(lt *localTor) string {",
			"	return lt.InfoHash()",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/engine/bt/infohash_test.go": strings.Join([]string{
			"package bt",
			"import (",
			`	"testing"`,
			`	"github.com/anacrolix/torrent"`,
			")",
			"func TestExempt(t *testing.T) {",
			"	var tor *torrent.Torrent",
			"	_ = tor.InfoHash()",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/engine/http/other.go": strings.Join([]string{
			"package http",
			`import "github.com/anacrolix/torrent"`,
			"func OtherPkg(tor *torrent.Torrent) { _ = tor.InfoHash() }",
			"",
		}, "\n"),
	}

	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatalf("WriteFiles failed: %v", err)
	}
	defer cleanup()

	analysistest.Run(
		t,
		dir,
		NewAnalyzer(),
		"github.com/wentf9/kakera/internal/host/engine/bt",
		"github.com/wentf9/kakera/internal/host/engine/http",
	)
}

func TestSeamGuardSG07PartBudgetedConflictAPI(t *testing.T) {
	files := map[string]string{
		"github.com/wentf9/kakera/core/domain/pathalg/sanitize.go": strings.Join([]string{
			"package pathalg",
			"type LocalPathFlavor uint8",
			"func ResolveConflictNameFor(base string, attempt int, flavor LocalPathFlavor) (string, error) { return base, nil }",
			"func ResolveConflictNameWithMaxBytesFor(base string, attempt, maxBytes int, flavor LocalPathFlavor) (string, error) { return base, nil }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/internal/scheduler/slots.go": strings.Join([]string{
			"package scheduler",
			`import "github.com/wentf9/kakera/core/domain/pathalg"`,
			"func conflict(base string, f pathalg.LocalPathFlavor) {",
			"	_, _ = pathalg.ResolveConflictNameFor(base, 1, f) // want `seamguard\\[SG-07\\]: .*ResolveConflictNameWithMaxBytesFor`",
			"	_, _ = pathalg.ResolveConflictNameWithMaxBytesFor(base, 1, 250, f)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/internal/scheduler/slots_test.go": strings.Join([]string{
			"package scheduler",
			"import (",
			`	"testing"`,
			`	"github.com/wentf9/kakera/core/domain/pathalg"`,
			")",
			"func TestExempt(t *testing.T) {",
			"	_, _ = pathalg.ResolveConflictNameFor(\"a\", 1, 0)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/domain/task/torrent.go": strings.Join([]string{
			"package task",
			`import "github.com/wentf9/kakera/core/domain/pathalg"`,
			"func conflict(base string, f pathalg.LocalPathFlavor) {",
			"	_, _ = pathalg.ResolveConflictNameFor(base, 1, f) // want `seamguard\\[SG-07\\]: .*ResolveConflictNameWithMaxBytesFor`",
			"	_, _ = pathalg.ResolveConflictNameWithMaxBytesFor(base, 1, 250, f)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/internal/rangesteal/resolve.go": strings.Join([]string{
			"package rangesteal",
			`import "github.com/wentf9/kakera/core/domain/pathalg"`,
			"func conflict(base string, f pathalg.LocalPathFlavor) {",
			"	_, _ = pathalg.ResolveConflictNameFor(base, 1, f) // want `seamguard\\[SG-07\\]: .*ResolveConflictNameWithMaxBytesFor`",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/host/engine/bt/layout.go": strings.Join([]string{
			"package bt",
			`import "github.com/wentf9/kakera/core/domain/pathalg"`,
			"func conflict(base string, f pathalg.LocalPathFlavor) {",
			"	_, _ = pathalg.ResolveConflictNameFor(base, 1, f) // want `seamguard\\[SG-07\\]: .*ResolveConflictNameWithMaxBytesFor`",
			"	_, _ = pathalg.ResolveConflictNameWithMaxBytesFor(base, 1, 250, f)",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/entry/cli/cli.go": strings.Join([]string{
			"package cli",
			`import "github.com/wentf9/kakera/core/domain/pathalg"`,
			"func allowedOutsideScope(base string, f pathalg.LocalPathFlavor) {",
			"	_, _ = pathalg.ResolveConflictNameFor(base, 1, f)",
			"}",
			"",
		}, "\n"),
	}

	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatalf("WriteFiles failed: %v", err)
	}
	defer cleanup()

	analysistest.Run(
		t,
		dir,
		NewAnalyzer(),
		"github.com/wentf9/kakera/core/internal/scheduler",
		"github.com/wentf9/kakera/core/domain/task",
		"github.com/wentf9/kakera/core/internal/rangesteal",
		"github.com/wentf9/kakera/internal/host/engine/bt",
		"github.com/wentf9/kakera/internal/entry/cli",
	)
}
