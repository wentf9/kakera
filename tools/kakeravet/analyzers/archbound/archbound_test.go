package archbound_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/wentf9/kakera/tools/kakeravet/analyzers/archbound"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestArchBoundCGOBanAST(t *testing.T) {
	fset := token.NewFileSet()
	src := "package osfs\n\nimport \"C\"\n"
	file, err := parser.ParseFile(fset, "cgo.go", src, 0)
	if err != nil {
		t.Fatalf("ParseFile failed: %v", err)
	}
	var diags []analysis.Diagnostic
	pass := &analysis.Pass{
		Fset:  fset,
		Pkg:   types.NewPackage("github.com/wentf9/kakera/core/osfs", "osfs"),
		Files: []*ast.File{file},
		Report: func(d analysis.Diagnostic) {
			diags = append(diags, d)
		},
	}
	if _, err := archbound.NewAnalyzer().Run(pass); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if len(diags) != 1 || !strings.Contains(diags[0].Message, `CGO pseudo-package "C"`) {
		t.Fatalf("expected 1 CGO diagnostic, got %+v", diags)
	}
}

func TestArchBoundAnalysis(t *testing.T) {
	files := map[string]string{
		"modernc.org/sqlite/sqlite.go":              "package sqlite\nfunc Open() {}\n",
		"go.yaml.in/yaml/v3/yaml.go":                "package yaml\nfunc Unmarshal() {}\n",
		"github.com/coder/websocket/ws.go":          "package websocket\nfunc Accept() {}\n",
		"github.com/anacrolix/torrent/torrent.go":   "package torrent\nfunc NewClient() {}\n",
		"github.com/quic-go/quic-go/http3/http3.go": "package http3\ntype RoundTripper struct{}\n",
		"charm.land/bubbletea/v2/tea.go":            "package tea\nfunc NewProgram() {}\n",
		"go.uber.org/goleak/goleak.go":              "package goleak\nfunc VerifyNone() {}\n",
		"golang.org/x/sys/unix/unix.go":             "package unix\nfunc Fallocate() {}\n",
		"golang.org/x/crypto/ssh/ssh.go":            "package ssh\nfunc Password(s string) string { return s }\n",
		"golang.org/x/time/rate/rate.go":            "package rate\ntype Limiter struct{}\nfunc NewLimiter() *Limiter { return &Limiter{} }\n",
		"example.com/thirdparty/thirdparty.go":      "package thirdparty\nfunc Hello() {}\n",

		"github.com/wentf9/kakera/core/domain/algebraic/algebraic.go": strings.Join([]string{
			"package algebraic",
			`import (`,
			`	"encoding"`,
			`	"encoding/json/jsontext"`,
			`	"errors"`,
			`	"time"`,
			`)`,
			"var _ encoding.TextMarshaler",
			"var _ = jsontext.Value(nil)",
			"func ValidUTC() (time.Duration, time.Time, error) {",
			"	return time.Second, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), errors.New(\"ok\")",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/domain/task/task.go": strings.Join([]string{
			"package task",
			"import (",
			`	"crypto/sha256"`,
			`	"crypto/sha512"`,
			`	"encoding/xml"`,
			`	"net/url"`,
			`	"os" // want "archbound: core/domain/\\* is forbidden from importing non-allowlisted stdlib"`,
			`	"path/filepath" // want "archbound: core/domain/\\* is forbidden from importing non-allowlisted stdlib"`,
			`	"runtime" // want "archbound: core/domain/\\* is forbidden from importing non-allowlisted stdlib"`,
			`	"sync/atomic"`,
			`	"time"`,
			`	"example.com/thirdparty" // want "archbound: package .* is forbidden from importing external dependency"`,
			`	"golang.org/x/time/rate" // want "archbound: package .* is forbidden from importing external dependency"`,
			`	"github.com/wentf9/kakera/core/domain/algebraic"`,
			")",
			"func Check(raw string) {",
			"	var b atomic.Bool",
			"	_ = b.Load()",
			"	var _ xml.Name",
			"	runtime.KeepAlive(raw)",
			"	_, _, _ = sha256.New(), sha512.New(), url.PathEscape(raw)",
			"	_, _, _ = algebraic.ValidUTC()",
			"	_ = os.ErrNotExist",
			"	_ = filepath.Clean(raw)",
			"	thirdparty.Hello()",
			"	_ = rate.NewLimiter()",
			"	_, _ = time.LoadLocation(\"UTC\") // want `archbound: core/domain/\\* must not depend on host timezone symbol time\\.LoadLocation`",
			"	_ = time.Local // want `archbound: core/domain/\\* must not depend on host timezone symbol time\\.Local`",
			"	_ = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Local() // want `archbound: core/domain/\\* must not depend on host timezone method \\(time\\.Time\\)\\.Local`",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/domain/secret/secret.go": strings.Join([]string{
			"package secret",
			"import (",
			`	"crypto/subtle"`,
			`	"runtime" // want "archbound: core/domain/\\* is forbidden from importing non-allowlisted stdlib"`,
			`	"sync/atomic"`,
			")",
			"type Box struct { wiped atomic.Bool }",
			"func Eq(a, b []byte) bool { runtime.KeepAlive(a); return subtle.ConstantTimeCompare(a, b) == 1 }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/domain/secret/secret_test.go": strings.Join([]string{
			"package secret",
			"import (",
			`	"context"`,
			`	"math/rand/v2"`,
			`	"testing"`,
			`	"go.uber.org/goleak"`,
			`	"github.com/wentf9/kakera/core/conc"`,
			")",
			"func TestRaceAndProperty(t *testing.T) {",
			"	goleak.VerifyNone()",
			"	_ = conc.Run(context.Background())",
			"	_ = rand.NewPCG(1, 2)",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/conc/conc.go": strings.Join([]string{
			"package conc",
			`import "context"`,
			"func Run(ctx context.Context) error { return ctx.Err() }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/conc/conc_test.go": strings.Join([]string{
			"package conc",
			"import (",
			`	"math/rand/v2"`,
			`	"testing"`,
			`	"go.uber.org/goleak"`,
			")",
			"func TestClean(t *testing.T) { goleak.VerifyNone(); _ = rand.NewPCG(1, 2) }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/events/events.go": strings.Join([]string{
			"package events",
			"import (",
			`	"github.com/wentf9/kakera/core/conc"`,
			`	"github.com/wentf9/kakera/core/domain/algebraic"`,
			")",
			"var Run = conc.Run",
			"var ValidUTC = algebraic.ValidUTC",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/ports/ports.go": strings.Join([]string{
			"package ports",
			"import (",
			`	"io/fs"`,
			`	"github.com/wentf9/kakera/core/domain/algebraic"`,
			`	"github.com/wentf9/kakera/core/events"`,
			")",
			"var _ fs.FileMode = 0",
			"var ValidUTC = algebraic.ValidUTC",
			"var EventRun = events.Run",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/internal/foundation/limiter/limiter.go": strings.Join([]string{
			"package limiter",
			"func New() int { return 1 }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/ports/tck/tck.go": strings.Join([]string{
			"package tck",
			"import (",
			`	"go.uber.org/goleak"`,
			`	"github.com/wentf9/kakera/core/internal/foundation/limiter"`,
			`	"github.com/wentf9/kakera/core/osfs" // want "archbound: layer core/ports/tck is forbidden from importing core/osfs"`,
			`	"github.com/wentf9/kakera/core/ports"`,
			")",
			"func Run() { goleak.VerifyNone(); _ = limiter.New(); osfs.Use(); _ = ports.ValidUTC }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/osfs/osfs.go": strings.Join([]string{
			"package osfs",
			"import (",
			`	"net/http" // want "archbound: core/osfs is forbidden from importing network, exec, or SQL stdlib"`,
			`	"os"`,
			`	"golang.org/x/sys/unix"`,
			`	"github.com/wentf9/kakera/core/ports"`,
			")",
			"func Use() { _ = os.ErrNotExist; _ = http.StatusOK; unix.Fallocate(); _ = ports.ValidUTC }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/engine/engine.go": strings.Join([]string{
			"package engine",
			"import (",
			`	"github.com/wentf9/kakera/core/conc"`,
			`	"github.com/wentf9/kakera/core/events"`,
			`	"github.com/wentf9/kakera/core/ports"`,
			")",
			"func Start() { _, _, _ = conc.Run, events.Run, ports.ValidUTC }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/storage/sqlite/sqlite.go": strings.Join([]string{
			"package sqlite",
			"import (",
			`	"database/sql"`,
			`	"modernc.org/sqlite"`,
			`	"github.com/wentf9/kakera/core/ports"`,
			")",
			"func Init() { var _ *sql.DB; sqlite.Open(); _ = ports.ValidUTC }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/domain/redact/redact.go": strings.Join([]string{
			"package redact",
			"func Text(s string) string { return s }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/routeprefix/prefix.go": strings.Join([]string{
			"package routeprefix",
			"import (",
			`	"errors"`,
			`	"fmt"`,
			`	"io" // want "archbound: internal/leaf package internal/routeprefix is forbidden from importing non-allowlisted stdlib"`,
			`	"net/http" // want "archbound: internal/leaf package internal/routeprefix is forbidden from importing non-allowlisted stdlib"`,
			`	"os" // want "archbound: internal/leaf package internal/routeprefix is forbidden from importing non-allowlisted stdlib"`,
			`	"slices"`,
			`	"strings"`,
			`	"example.com/thirdparty" // want "archbound: package .* is forbidden from importing external dependency"`,
			`	"github.com/wentf9/kakera/core/domain/redact"`,
			`	"github.com/wentf9/kakera/core/engine" // want "archbound: layer internal/leaf is forbidden from importing core/engine"`,
			")",
			"func Validate(s string) error {",
			"	_, _, _ = io.EOF, http.StatusOK, os.ErrNotExist",
			"	thirdparty.Hello()",
			"	engine.Start()",
			"	_ = slices.Clone([]string{strings.ToLower(redact.Text(s))})",
			"	return fmt.Errorf(\"%w\", errors.New(\"bad\"))",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/config/config.go": strings.Join([]string{
			"package config",
			"import (",
			`	"go.yaml.in/yaml/v3"`,
			`	"modernc.org/sqlite" // want "archbound: package .* is forbidden from importing external dependency"`,
			`	"github.com/wentf9/kakera/core/engine" // want "archbound: layer internal/host is forbidden from importing core/engine"`,
			`	"github.com/wentf9/kakera/internal/routeprefix"`,
			")",
			"func Load() { yaml.Unmarshal(); sqlite.Open(); engine.Start(); _ = routeprefix.Validate(\"/compat/aria2\") }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/engine/bt/bt.go": strings.Join([]string{
			"package bt",
			"import (",
			`	"github.com/anacrolix/torrent"`,
			`	"golang.org/x/time/rate"`,
			`	"github.com/quic-go/quic-go/http3" // want "archbound: package .* is forbidden from importing external dependency"`,
			")",
			"func Start() { torrent.NewClient(); _ = rate.NewLimiter(); var _ http3.RoundTripper }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/engine/http/http.go": strings.Join([]string{
			"package httpengine",
			"import (",
			`	"github.com/quic-go/quic-go/http3"`,
			`	"github.com/anacrolix/torrent" // want "archbound: package .* is forbidden from importing external dependency"`,
			`	"golang.org/x/time/rate" // want "archbound: package .* is forbidden from importing external dependency"`,
			")",
			"func Fetch() { var _ http3.RoundTripper; torrent.NewClient(); _ = rate.NewLimiter() }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/httpauth/httpauth.go": strings.Join([]string{
			"package httpauth",
			"import (",
			`	"net/url"`,
			`	"net/http" // want "archbound: host package internal/host/httpauth is forbidden from importing network/TLS stdlib"`,
			`	"os" // want "archbound: host package internal/host/httpauth production code is forbidden from importing"`,
			`	"github.com/wentf9/kakera/core/ports"`,
			")",
			"func Match(raw string) { _, _ = url.Parse(raw); _ = http.StatusOK; _ = os.ErrNotExist; _, _, _ = ports.ValidUTC() }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/engine/dash/dash.go": strings.Join([]string{
			"package dash",
			"import (",
			`	"encoding/xml"`,
			`	"net/http"`,
			`	"github.com/wentf9/kakera/internal/host/httpauth"`,
			`	"github.com/quic-go/quic-go/http3" // want "archbound: package .* is forbidden from importing external dependency"`,
			")",
			"func Parse() { var _ xml.Name; _ = http.StatusOK; httpauth.Match(\"\"); var _ http3.RoundTripper }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/engine/extproto/extproto.go": strings.Join([]string{
			"package extproto",
			"import (",
			`	"golang.org/x/crypto/ssh"`,
			`	"github.com/quic-go/quic-go/http3" // want "archbound: package .* is forbidden from importing external dependency"`,
			")",
			"func Dial() { _ = ssh.Password(\"x\"); var _ http3.RoundTripper }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/automation/automation.go": strings.Join([]string{
			"package automation",
			"import (",
			`	"crypto/tls" // want "archbound: host package internal/host/automation is forbidden from importing network/TLS stdlib"`,
			`	"encoding/xml"`,
			`	"net" // want "archbound: host package internal/host/automation is forbidden from importing network/TLS stdlib"`,
			`	"net/http"`,
			`	_ "net/http/pprof" // want "archbound: host package internal/host/automation is forbidden from importing network/TLS stdlib"`,
			`	"os" // want "archbound: host package internal/host/automation production code is forbidden from importing"`,
			`	"example.com/thirdparty" // want "archbound: package .* is forbidden from importing external dependency"`,
			`	"github.com/wentf9/kakera/core/engine" // want "archbound: layer internal/host is forbidden from importing core/engine"`,
			`	"github.com/wentf9/kakera/core/osfs"`,
			`	"github.com/wentf9/kakera/core/ports"`,
			`	"github.com/wentf9/kakera/internal/host/engine/http" // want "archbound: protocol driver .* may only be imported by internal/host/engine registry"`,
			`	"github.com/wentf9/kakera/internal/host/storage/sqlite" // want "archbound: internal/host/storage/sqlite may only be wired from cmd/kakera or tests"`,
			")",
			"func Run() {",
			"	var _ *tls.Config",
			"	var _ xml.Name",
			"	var _ net.Conn",
			"	_ = http.StatusNotModified",
			"	_ = os.ErrNotExist",
			"	thirdparty.Hello()",
			"	engine.Start()",
			"	osfs.Use()",
			"	_, _, _ = ports.ValidUTC()",
			"	httpengine.Fetch()",
			"	sqlite.Init()",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/entry/httpserver/server.go": strings.Join([]string{
			"package httpserver",
			"import (",
			`	"crypto/tls"`,
			`	"os" // want "archbound: internal/entry/\\* production code is forbidden from importing OS filesystem stdlib"`,
			`	"github.com/coder/websocket" // want "archbound: package .* is forbidden from importing external dependency"`,
			`	"github.com/wentf9/kakera/core/conc"`,
			`	"github.com/wentf9/kakera/internal/host/config" // want "archbound: layer internal/entry is forbidden from importing internal/host"`,
			`	"github.com/wentf9/kakera/internal/routeprefix"`,
			")",
			"func Start() { var _ *tls.Config; _ = os.ErrNotExist; websocket.Accept(); _ = conc.Run; config.Load(); _ = routeprefix.Validate(\"/compat/aria2\") }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/entry/aria2rpc/rpc.go": strings.Join([]string{
			"package aria2rpc",
			"import (",
			`	"crypto/tls" // want "archbound: crypto/tls is only allowed in internal/entry/httpserver"`,
			`	"github.com/coder/websocket"`,
			`	"golang.org/x/time/rate" // want "archbound: package .* is forbidden from importing external dependency"`,
			`	"github.com/wentf9/kakera/core/engine"`,
			`	"github.com/wentf9/kakera/internal/host/storage/sqlite" // want "archbound: layer internal/entry is forbidden from importing internal/host"`,
			`	"github.com/wentf9/kakera/internal/routeprefix"`,
			")",
			"func Serve() { var _ *tls.Config; websocket.Accept(); _ = rate.NewLimiter(); engine.Start(); sqlite.Init(); _ = routeprefix.Validate(\"/compat/aria2\") }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/entry/tui/tui.go": strings.Join([]string{
			"package tui",
			`import "charm.land/bubbletea/v2"`,
			"func Run() { tea.NewProgram() }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/cmd/kakera/main.go": strings.Join([]string{
			"package main",
			"import (",
			`	"github.com/wentf9/kakera/core/engine"`,
			`	"github.com/wentf9/kakera/internal/entry/aria2rpc"`,
			`	"github.com/wentf9/kakera/internal/host/storage/sqlite"`,
			")",
			"func main() { engine.Start(); sqlite.Init(); aria2rpc.Serve() }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/rogue/rogue.go": strings.Join([]string{
			"package rogue // want `archbound: unregistered repository package`",
			"func Sneaky() {}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/mystery/mystery.go": strings.Join([]string{
			"package mystery // want `archbound: unregistered repository package`",
			"func Sneaky() {}",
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
		archbound.NewAnalyzer(),
		"github.com/wentf9/kakera/core/domain/algebraic",
		"github.com/wentf9/kakera/core/domain/redact",
		"github.com/wentf9/kakera/core/domain/task",
		"github.com/wentf9/kakera/core/domain/secret",
		"github.com/wentf9/kakera/core/conc",
		"github.com/wentf9/kakera/core/events",
		"github.com/wentf9/kakera/core/ports",
		"github.com/wentf9/kakera/core/internal/foundation/limiter",
		"github.com/wentf9/kakera/core/ports/tck",
		"github.com/wentf9/kakera/core/osfs",
		"github.com/wentf9/kakera/core/engine",
		"github.com/wentf9/kakera/internal/routeprefix",
		"github.com/wentf9/kakera/internal/host/storage/sqlite",
		"github.com/wentf9/kakera/internal/host/config",
		"github.com/wentf9/kakera/internal/host/engine/bt",
		"github.com/wentf9/kakera/internal/host/engine/http",
		"github.com/wentf9/kakera/internal/host/httpauth",
		"github.com/wentf9/kakera/internal/host/engine/dash",
		"github.com/wentf9/kakera/internal/host/engine/extproto",
		"github.com/wentf9/kakera/internal/host/automation",
		"github.com/wentf9/kakera/internal/entry/httpserver",
		"github.com/wentf9/kakera/internal/entry/aria2rpc",
		"github.com/wentf9/kakera/internal/entry/tui",
		"github.com/wentf9/kakera/cmd/kakera",
		"github.com/wentf9/kakera/internal/rogue",
		"github.com/wentf9/kakera/core/mystery",
		"example.com/thirdparty",
	)
}
