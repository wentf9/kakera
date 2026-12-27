package osboundary_test

import (
	"strings"
	"testing"

	"github.com/wentf9/kakera/tools/kakeravet/analyzers/osboundary"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestOSBoundaryAnalysis(t *testing.T) {
	files := map[string]string{
		"golang.org/x/sys/unix/unix.go": strings.Join([]string{
			"package unix",
			"func Open(string, int, uint32) (int, error) { return 0, nil }",
			"func Fallocate(int, uint32, int64, int64) error { return nil }",
			"func Exec(string, []string, []string) error { return nil }",
			"func Getenv(string) (string, bool) { return \"\", false }",
			"",
		}, "\n"),
		"golang.org/x/sys/windows/windows.go": strings.Join([]string{
			"package windows",
			"func CreateFile() {}",
			"func CreateProcess() {}",
			"func GetEnvironmentVariable() {}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/osfs/osfs.go": strings.Join([]string{
			"package osfs",
			"import (",
			`	"os"`,
			`	"os/exec"`,
			`	"time"`,
			`	"golang.org/x/sys/unix"`,
			")",
			"func Allowed() {",
			"	_, _ = os.OpenRoot(\".\")",
			"	_, _ = os.Open(\"a\")",
			"	_ = os.MkdirAll(\"d\", 0o700)",
			"	_ = os.Rename(\"a\", \"b\")",
			"	_ = os.RemoveAll(\"d\")",
			"	_, _ = unix.Open(\"a\", 0, 0)",
			"	_ = unix.Fallocate(0, 0, 0, 0)",
			"}",
			"func Forbidden() {",
			"	_ = os.Getenv(\"HOME\") // want `osboundary: direct environment variable API \\(os\\.Getenv\\)`",
			"	_ = exec.Command(\"sh\") // want `osboundary: direct process execution API \\(os/exec\\.Command\\)`",
			"	_ = time.Now() // want `osboundary: direct wall-clock/timer API \\(time\\.Now\\)`",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/internal/rangesteal/steal.go": strings.Join([]string{
			"package rangesteal",
			"import (",
			`	"os"`,
			`	"os/exec"`,
			`	"syscall"`,
			`	"time"`,
			")",
			"type Clock interface { Now() time.Time; Sleep(time.Duration) }",
			"func Allowed(c Clock) time.Time {",
			"	c.Sleep(time.Second)",
			"	t := c.Now()",
			"	_ = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Sub(t)",
			"	return t.Add(time.Minute)",
			"}",
			"func Forbidden(r *os.Root) { // want `osboundary: direct OS filesystem primitive \\(os\\.Root\\)`",
			"	_, _ = r.Open(\"x\") // want `osboundary: calling os\\.Root methods is forbidden outside core/osfs`",
			"	_, _ = os.Open(\"x\") // want `osboundary: direct OS filesystem primitive \\(os\\.Open\\)`",
			"	_, _ = os.Create(\"x\") // want `osboundary: direct OS filesystem primitive \\(os\\.Create\\)`",
			"	_, _ = os.ReadFile(\"x\") // want `osboundary: direct OS filesystem primitive \\(os\\.ReadFile\\)`",
			"	_ = os.WriteFile(\"x\", nil, 0o600) // want `osboundary: direct OS filesystem primitive \\(os\\.WriteFile\\)`",
			"	_, _ = os.Stat(\"x\") // want `osboundary: direct OS filesystem primitive \\(os\\.Stat\\)`",
			"	_, _ = os.Lstat(\"x\") // want `osboundary: direct OS filesystem primitive \\(os\\.Lstat\\)`",
			"	_ = os.Chmod(\"x\", 0o600) // want `osboundary: direct OS filesystem primitive \\(os\\.Chmod\\)`",
			"	_, _ = os.CreateTemp(\"\", \"p\") // want `osboundary: direct OS filesystem primitive \\(os\\.CreateTemp\\)`",
			"	_, _ = os.MkdirTemp(\"\", \"p\") // want `osboundary: direct OS filesystem primitive \\(os\\.MkdirTemp\\)`",
			"	_, _ = syscall.Open(\"x\", 0, 0) // want `osboundary: direct OS filesystem primitive \\(syscall\\.Open\\)`",
			"	_, _ = os.LookupEnv(\"K\") // want `osboundary: direct environment variable API \\(os\\.LookupEnv\\)`",
			"	_ = os.Environ() // want `osboundary: direct environment variable API \\(os\\.Environ\\)`",
			"	_ = exec.CommandContext(nil, \"sh\") // want `osboundary: direct process execution API \\(os/exec\\.CommandContext\\)`",
			"	t := time.Now() // want `osboundary: direct wall-clock/timer API \\(time\\.Now\\)`",
			"	_ = time.Since(t) // want `osboundary: direct wall-clock/timer API \\(time\\.Since\\)`",
			"	_ = time.Until(t) // want `osboundary: direct wall-clock/timer API \\(time\\.Until\\)`",
			"	time.Sleep(time.Millisecond) // want `osboundary: direct wall-clock/timer API \\(time\\.Sleep\\)`",
			"	_ = time.After(time.Millisecond) // want `osboundary: direct wall-clock/timer API \\(time\\.After\\)`",
			"	_ = time.NewTimer(time.Millisecond) // want `osboundary: direct wall-clock/timer API \\(time\\.NewTimer\\)`",
			"	_ = time.NewTicker(time.Millisecond) // want `osboundary: direct wall-clock/timer API \\(time\\.NewTicker\\)`",
			"	_ = time.AfterFunc(time.Millisecond, func() {}) // want `osboundary: direct wall-clock/timer API \\(time\\.AfterFunc\\)`",
			"	_ = time.Tick(time.Millisecond) // want `osboundary: direct wall-clock/timer API \\(time\\.Tick\\)`",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/internal/rangesteal/steal_test.go": strings.Join([]string{
			"package rangesteal",
			"import (",
			`	"os"`,
			`	"os/exec"`,
			`	"testing"`,
			`	"time"`,
			")",
			"func TestExempt(t *testing.T) {",
			"	_, _ = os.Open(\"x\")",
			"	_ = os.Getenv(\"K\")",
			"	_ = exec.Command(\"sh\")",
			"	_ = time.Now()",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/internal/sim/sim.go": strings.Join([]string{
			"package sim",
			"import (",
			`	"os"`,
			`	"time"`,
			")",
			"func Allowed() { t := time.Now(); _ = time.Since(t); _ = time.NewTimer(time.Second) }",
			"func Forbidden() { _, _ = os.Open(\"x\") } // want `osboundary: direct OS filesystem primitive \\(os\\.Open\\)`",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/ports/tck/tck.go": strings.Join([]string{
			"package tck",
			"import (",
			`	"os"`,
			`	"time"`,
			")",
			"func Suite() { _, _ = os.ReadFile(\"x\"); _ = os.Getenv(\"K\"); _ = time.Now() }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/sys/sys.go": strings.Join([]string{
			"package sys",
			"import (",
			`	"os"`,
			`	"os/exec"`,
			`	"time"`,
			")",
			"func Allowed() {",
			"	_ = os.Getenv(\"HOME\")",
			"	_, _ = os.LookupEnv(\"PATH\")",
			"	_ = os.Environ()",
			"	_ = exec.Command(\"sh\")",
			"	_ = time.Now()",
			"	time.Sleep(time.Millisecond)",
			"}",
			"func Forbidden() {",
			"	_, _ = os.Open(\"x\") // want `osboundary: direct OS filesystem primitive \\(os\\.Open\\)`",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/hook/hook.go": strings.Join([]string{
			"package hook",
			"import (",
			`	"os"`,
			`	"os/exec"`,
			`	"time"`,
			")",
			"func Allowed() {",
			"	_ = exec.Command(\"echo\", \"done\")",
			"	_ = exec.CommandContext(nil, \"echo\", \"done\")",
			"	_ = time.Now()",
			"}",
			"func Forbidden() {",
			"	_ = os.Getenv(\"SECRET\") // want `osboundary: direct environment variable API \\(os\\.Getenv\\)`",
			"	_, _ = os.Open(\"x\") // want `osboundary: direct OS filesystem primitive \\(os\\.Open\\)`",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/automation/automation.go": strings.Join([]string{
			"package automation",
			"import (",
			`	"os"`,
			`	"os/exec"`,
			")",
			"func Forbidden() {",
			"	_, _ = os.Open(\"watch.torrent\") // want `osboundary: direct OS filesystem primitive \\(os\\.Open\\)`",
			"	_ = os.Getenv(\"RSS_COOKIE\") // want `osboundary: direct environment variable API \\(os\\.Getenv\\)`",
			"	_ = exec.Command(\"curl\") // want `osboundary: direct process execution API \\(os/exec\\.Command\\)`",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/storage/sqlite/repo.go": strings.Join([]string{
			"package sqlite",
			"import (",
			`	"database/sql"`,
			`	"os"`,
			`	"time"`,
			")",
			"func Allowed() { _, _ = sql.Open(\"sqlite\", \":memory:\"); _ = time.Now() }",
			"func Forbidden() { _, _ = os.Create(\"db\") } // want `osboundary: direct OS filesystem primitive \\(os\\.Create\\)`",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/disk/sink.go": strings.Join([]string{
			"package disk",
			"import (",
			`	"os"`,
			`	"time"`,
			`	"golang.org/x/sys/windows"`,
			")",
			"func Allowed() { _ = time.Now() }",
			"func Forbidden() {",
			"	_, _ = os.OpenFile(\"a\", 0, 0) // want `osboundary: direct OS filesystem primitive \\(os\\.OpenFile\\)`",
			"	windows.CreateFile() // want `osboundary: direct OS filesystem primitive \\(golang\\.org/x/sys/windows\\.CreateFile\\)`",
			"	windows.CreateProcess() // want `osboundary: direct process execution API \\(golang\\.org/x/sys/windows\\.CreateProcess\\)`",
			"	windows.GetEnvironmentVariable() // want `osboundary: direct environment variable API \\(golang\\.org/x/sys/windows\\.GetEnvironmentVariable\\)`",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/entry/aria2rpc/rpc.go": strings.Join([]string{
			"package aria2rpc",
			"import (",
			`	"os"`,
			`	"os/exec"`,
			")",
			"func Bad() {",
			"	_, _ = os.ReadFile(\"a\") // want `osboundary: direct OS filesystem primitive \\(os\\.ReadFile\\)`",
			"	_ = os.Getenv(\"RPC_SECRET\") // want `osboundary: direct environment variable API \\(os\\.Getenv\\)`",
			"	_, _ = exec.LookPath(\"aria2c\") // want `osboundary: direct process execution API \\(os/exec\\.LookPath\\)`",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/tools/kakeravet/sampletool/tool.go": strings.Join([]string{
			"package sampletool",
			"import (",
			`	"os"`,
			`	"os/exec"`,
			`	"time"`,
			")",
			"func Run() { _, _ = os.Open(\"a\"); _ = os.Getenv(\"X\"); _ = exec.Command(\"go\"); _ = time.Now() }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/scripts/ci/script.go": strings.Join([]string{
			"package ci",
			"import (",
			`	"os"`,
			`	"os/exec"`,
			")",
			"func Run() { _, _ = os.ReadFile(\"go.mod\"); _ = os.Getenv(\"GOWORK\"); _ = exec.Command(\"go\") }",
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
		osboundary.NewAnalyzer(),
		"github.com/wentf9/kakera/core/osfs",
		"github.com/wentf9/kakera/core/internal/rangesteal",
		"github.com/wentf9/kakera/core/internal/sim",
		"github.com/wentf9/kakera/core/ports/tck",
		"github.com/wentf9/kakera/internal/host/sys",
		"github.com/wentf9/kakera/internal/host/hook",
		"github.com/wentf9/kakera/internal/host/automation",
		"github.com/wentf9/kakera/internal/host/storage/sqlite",
		"github.com/wentf9/kakera/internal/host/disk",
		"github.com/wentf9/kakera/internal/entry/aria2rpc",
		"github.com/wentf9/kakera/tools/kakeravet/sampletool",
		"github.com/wentf9/kakera/scripts/ci",
	)
}

func TestOSBoundaryEdgeCases(t *testing.T) {
	files := map[string]string{
		"github.com/wentf9/kakera/core/domain/task/edge.go": strings.Join([]string{
			"package task",
			"import (",
			`	myos "os"`,
			`	. "time"`,
			")",
			"func AliasAndFuncValue() {",
			"	openFn := myos.Open // want `osboundary: direct OS filesystem primitive \\(os\\.Open\\)`",
			"	nowFn := Now // want `osboundary: direct wall-clock/timer API \\(time\\.Now\\)`",
			"	_, _ = openFn, nowFn",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/core/domain/task/edge_ext_test.go": strings.Join([]string{
			"package task_test",
			"import (",
			`	"os"`,
			`	"testing"`,
			`	"time"`,
			")",
			"func TestExtExempt(t *testing.T) { _, _ = os.Open(\"x\"); _ = time.Now() }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/host/engine/http/fetch.go": strings.Join([]string{
			"package httpengine",
			`import "os"`,
			"func Bad() { _ = os.MkdirAll(\"d\", 0o700) } // want `osboundary: direct OS filesystem primitive \\(os\\.MkdirAll\\)`",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/cmd/kakera/main.go": strings.Join([]string{
			"package main",
			`import "os"`,
			"func main() { _, _ = os.OpenFile(\"log\", 0, 0) } // want `osboundary: direct OS filesystem primitive \\(os\\.OpenFile\\)`",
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
		osboundary.NewAnalyzer(),
		"github.com/wentf9/kakera/core/domain/task",
		"github.com/wentf9/kakera/internal/host/engine/http",
		"github.com/wentf9/kakera/cmd/kakera",
	)
}

func TestOSBoundaryCoreContextTimeAPIs(t *testing.T) {
	files := map[string]string{
		"github.com/wentf9/kakera/core/internal/scheduler/ctx_bad.go": strings.Join([]string{
			"package scheduler",
			"import (",
			`	"context"`,
			`	"errors"`,
			`	"time"`,
			")",
			"func Bad(ctx context.Context) {",
			"	_, c1 := context.WithTimeout(ctx, time.Second) // want `osboundary: direct wall-clock/timer API \\(context\\.WithTimeout\\)`",
			"	_, c2 := context.WithTimeoutCause(ctx, time.Second, errors.New(\"x\")) // want `osboundary: direct wall-clock/timer API \\(context\\.WithTimeoutCause\\)`",
			"	_, c3 := context.WithDeadline(ctx, time.Time{}) // want `osboundary: direct wall-clock/timer API \\(context\\.WithDeadline\\)`",
			"	_, c4 := context.WithDeadlineCause(ctx, time.Time{}, errors.New(\"x\")) // want `osboundary: direct wall-clock/timer API \\(context\\.WithDeadlineCause\\)`",
			"	_, c5 := context.WithCancel(ctx)",
			"	c1(); c2(); c3(); c4(); c5()",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/internal/scheduler/ctx_ok_test.go": strings.Join([]string{
			"package scheduler",
			"import (",
			`	"context"`,
			`	"testing"`,
			`	"time"`,
			")",
			"func TestAllowed(t *testing.T) {",
			"	_, c := context.WithTimeout(context.Background(), time.Second)",
			"	c()",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/internal/sim/ctx_sim.go": strings.Join([]string{
			"package sim",
			"import (",
			`	"context"`,
			`	"time"`,
			")",
			"func Allowed(ctx context.Context) {",
			"	_, c := context.WithDeadline(ctx, time.Time{})",
			"	c()",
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
		osboundary.NewAnalyzer(),
		"github.com/wentf9/kakera/core/internal/scheduler",
		"github.com/wentf9/kakera/core/internal/sim",
	)
}
