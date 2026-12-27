package seamguard

import (
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestSeamGuardEngineAllRuleKinds(t *testing.T) {
	injectedRules := []SeamRule{
		{
			ID:          "T-CALL",
			Active:      true,
			Kind:        RuleKindCall,
			CallerScope: []string{"internal/entry"},
			AllowPkgs:   []string{"internal/entry/webui"},
			Targets: []SymbolTarget{
				{PkgPath: repoMod + "core/engine", Receiver: "TaskFacade", Names: []string{"RawCommit"}},
				{PkgPath: repoMod + "core/engine", Receiver: "", Names: []string{"DirectHelper"}},
			},
			CanonicalAPI:  "core/engine.SafeCommit",
			Diagnostic:    "must not call raw commit directly",
			ActivationRef: "test",
		},
		{
			ID:          "T-SYM",
			Active:      true,
			Kind:        RuleKindSymbolUse,
			CallerScope: []string{"internal/entry/cli"},
			Targets: []SymbolTarget{
				{PkgPath: repoMod + "core/engine", Names: []string{"ForbiddenType", "ForbiddenFunc"}},
				{PkgPath: repoMod + "core/engine", Receiver: "TaskFacade", Names: []string{"UnsafeMethod"}},
				{PkgPath: repoMod + "core/engine", Receiver: "SecretHolder", Names: []string{"RawToken"}},
				{PkgPath: repoMod + "internal/entry/cli", Receiver: "BadStruct", Names: []string{"LegacyField", "EmbeddedBad"}},
			},
			CanonicalAPI:  "canonical.SafeAPI",
			Diagnostic:    "forbidden symbol, method, or field reference",
			ActivationRef: "test",
		},
		{
			ID:          "T-PREFIX",
			Active:      true,
			Kind:        RuleKindCallArgPrefix,
			CallerScope: []string{"internal/entry/cli"},
			Targets: []SymbolTarget{
				{PkgPath: repoMod + "core/engine", Names: []string{"BuildURL"}},
			},
			ArgIndex:      0,
			ArgPrefixes:   []string{"http://user:", "https://secret:"},
			CanonicalAPI:  "core/domain/redact.URL",
			Diagnostic:    "do not build credential-prefixed URL strings manually",
			ActivationRef: "test",
		},
		{
			ID:          "T-EXACT",
			Active:      true,
			Kind:        RuleKindCallArgExact,
			CallerScope: []string{"internal/entry/cli"},
			Targets: []SymbolTarget{
				{PkgPath: repoMod + "core/engine", Receiver: "EnvReader", Names: []string{"Lookup"}},
			},
			ArgIndex:       0,
			ArgExactValues: []string{"NO_COLOR", "KAKERA_COLOR"},
			CanonicalAPI:   "internal/host/sys.DetectColorEnv",
			Diagnostic:     "do not read color env keys ad hoc",
			ActivationRef:  "test",
		},
		{
			ID:            "T-ANSI",
			Active:        true,
			Kind:          RuleKindRawANSISGR,
			CallerScope:   []string{"internal/entry"},
			AllowPkgs:     []string{"internal/termstyle"},
			CanonicalAPI:  "internal/termstyle.Styler",
			Diagnostic:    "raw ANSI SGR escape forbidden",
			ActivationRef: "test",
		},
		{
			ID:            "T-IFACE",
			Active:        true,
			Kind:          RuleKindInterfaceMethod,
			CallerScope:   []string{"internal/entry/tui"},
			MethodNames:   []string{"ReadDir", "ListDir"},
			CanonicalAPI:  "tui.SafeBrowser",
			Diagnostic:    "directory scanning methods forbidden in TUI interfaces",
			ActivationRef: "test",
		},
		{
			ID:          "T-RET",
			Active:      true,
			Kind:        RuleKindReturnSymbol,
			CallerScope: []string{"internal/entry/cli"},
			AllowFuncs:  []string{"allowedReturnWrapper"},
			Targets: []SymbolTarget{
				{PkgPath: repoMod + "core/engine", Receiver: ReceiverPackageLevel, Names: []string{"ErrForbiddenSentinel"}},
			},
			CanonicalAPI:  "core/engine.WrapCanonicalErr",
			Diagnostic:    "must not return or wrap ErrForbiddenSentinel directly",
			ActivationRef: "test",
		},
	}

	files := map[string]string{
		"github.com/wentf9/kakera/core/engine/engine.go": strings.Join([]string{
			"package engine",
			`import "errors"`,
			"var ErrForbiddenSentinel = errors.New(\"forbidden\")",
			"var ErrSafe = errors.New(\"safe\")",
			"const ImportedRed = \"\\x1b[31m\"",
			"const ImportedSafe = \"\\x1b[?25h\"",
			"type ForbiddenType struct{}",
			"func ForbiddenFunc() {}",
			"func DirectHelper() {}",
			"func BuildURL(s string) string { return s }",
			"type EnvReader interface { Lookup(key string) (string, bool) }",
			"type TaskFacade struct{}",
			"func (*TaskFacade) RawCommit() {}",
			"func (*TaskFacade) UnsafeMethod() {}",
			"type SecretHolder struct { RawToken string }",
			"type Wrapper struct { SecretHolder }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/entry/webui/webui.go": strings.Join([]string{
			"package webui",
			`import "github.com/wentf9/kakera/core/engine"`,
			"func Allowed(tf *engine.TaskFacade) { tf.RawCommit(); engine.DirectHelper() }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/entry/cli/cli.go": strings.Join([]string{
			"package cli",
			"import (",
			`	"errors"`,
			`	"fmt"`,
			`	"github.com/wentf9/kakera/core/engine"`,
			")",
			"func allowedReturnWrapper() error { return engine.ErrForbiddenSentinel }",
			"func badDirectReturn() error { return engine.ErrForbiddenSentinel } // want `seamguard\\[T-RET\\]: .*core/engine\\.WrapCanonicalErr`",
			"func badWrapReturn() error { return fmt.Errorf(\"wrap: %w\", engine.ErrForbiddenSentinel) } // want `seamguard\\[T-RET\\]: .*core/engine\\.WrapCanonicalErr`",
			"func okErrorPredicate(err error) bool { return errors.Is(err, engine.ErrForbiddenSentinel) }",
			"func okCheckThenSafe(err error) error {",
			"	if errors.Is(err, engine.ErrForbiddenSentinel) { return engine.ErrSafe }",
			"	return nil",
			"}",
			"type EmbeddedBad struct{}",
			"type BadStruct struct {",
			"	EmbeddedBad // want `seamguard\\[T-SYM\\]: .*canonical\\.SafeAPI`",
			"	LegacyField string // want `seamguard\\[T-SYM\\]: .*canonical\\.SafeAPI`",
			"	OKField     string",
			"}",
			`const csi = "\x1b["`,
			`const badConcat = csi + "32m" // want ` + "`seamguard\\[T-ANSI\\]: .*internal/termstyle\\.Styler`",
			`const badImported = engine.ImportedRed // want ` + "`seamguard\\[T-ANSI\\]: .*internal/termstyle\\.Styler`",
			`const okImported = engine.ImportedSafe`,
			`const colorKey = "NO_COLOR"`,
			"func Check(tf *engine.TaskFacade, env engine.EnvReader, w engine.Wrapper, host string) {",
			"	tf.RawCommit() // want `seamguard\\[T-CALL\\]: .*core/engine\\.SafeCommit`",
			"	engine.DirectHelper() // want `seamguard\\[T-CALL\\]: .*core/engine\\.SafeCommit`",
			"	var ft engine.ForbiddenType // want `seamguard\\[T-SYM\\]: .*canonical\\.SafeAPI`",
			"	fn := engine.ForbiddenFunc // want `seamguard\\[T-SYM\\]: .*canonical\\.SafeAPI`",
			"	m := tf.UnsafeMethod // want `seamguard\\[T-SYM\\]: .*canonical\\.SafeAPI`",
			"	_ = w.RawToken // want `seamguard\\[T-SYM\\]: .*canonical\\.SafeAPI`",
			"	_ = engine.SecretHolder{RawToken: \"x\"} // want `seamguard\\[T-SYM\\]: .*canonical\\.SafeAPI`",
			"	_ = engine.BuildURL(\"http://user:\" + host) // want `seamguard\\[T-PREFIX\\]: .*core/domain/redact\\.URL`",
			"	_ = engine.BuildURL(\"https://public/\" + host)",
			"	_, _ = env.Lookup(\"no_color\") // want `seamguard\\[T-EXACT\\]: .*internal/host/sys\\.DetectColorEnv`",
			"	_, _ = env.Lookup(colorKey) // want `seamguard\\[T-EXACT\\]: .*internal/host/sys\\.DetectColorEnv`",
			"	_, _ = env.Lookup(\"KAKERA_\" + \"COLOR\") // want `seamguard\\[T-EXACT\\]: .*internal/host/sys\\.DetectColorEnv`",
			"	_, _ = env.Lookup(\"TERM\")",
			"	_ = \"\\x1b[1;33m\" + host // want `seamguard\\[T-ANSI\\]: .*internal/termstyle\\.Styler`",
			"	_ = engine.ImportedRed + host // want `seamguard\\[T-ANSI\\]: .*internal/termstyle\\.Styler`",
			"	_, _, _ = badConcat, badImported, okImported",
			"	_, _, _ = ft, fn, m",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/entry/cli/cli_ext_test.go": strings.Join([]string{
			"package cli_test",
			"import (",
			`	"testing"`,
			`	"github.com/wentf9/kakera/core/engine"`,
			")",
			"func TestExempt(t *testing.T) { engine.DirectHelper(); _ = \"\\x1b[31m\" }",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/internal/entry/api/api.go": strings.Join([]string{
			"package api",
			"type DirScanner interface { ReadDir(string) ([]string, error) }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/internal/entry/tui/tui.go": strings.Join([]string{
			"package tui",
			`import "github.com/wentf9/kakera/internal/entry/api"`,
			"type Good interface { Render() string }",
			"type BadDirect interface {",
			"	ReadDir(string) ([]string, error) // want `seamguard\\[T-IFACE\\]: .*tui\\.SafeBrowser`",
			"	ListDir(string) ([]string, error) // want `seamguard\\[T-IFACE\\]: .*tui\\.SafeBrowser`",
			"}",
			"type BadEmbed interface {",
			"	api.DirScanner // want `seamguard\\[T-IFACE\\]: .*tui\\.SafeBrowser`",
			"}",
			"func InlineBad(x any) {",
			"	_, _ = x.(interface{ ListDir(string) ([]string, error) }) // want `seamguard\\[T-IFACE\\]: .*tui\\.SafeBrowser`",
			"}",
			"",
		}, "\n"),

		"github.com/wentf9/kakera/tools/kakeravet/sample/sample.go": strings.Join([]string{
			"package sample",
			`const s = "\x1b[31m"`,
			"func Use() string { return s }",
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
		newAnalyzerWithRules(injectedRules),
		"github.com/wentf9/kakera/internal/entry/webui",
		"github.com/wentf9/kakera/internal/entry/cli",
		"github.com/wentf9/kakera/internal/entry/api",
		"github.com/wentf9/kakera/internal/entry/tui",
		"github.com/wentf9/kakera/tools/kakeravet/sample",
	)
}

func TestSeamGuardPromotedEmbeddedInterfaceMethod(t *testing.T) {
	rules := []SeamRule{
		{
			ID:          "T-PROMO-CALL",
			Active:      true,
			Kind:        RuleKindCall,
			CallerScope: []string{"core/internal/rangesteal"},
			Targets: []SymbolTarget{
				{PkgPath: repoMod + "core/ports", Receiver: "RandomAccessFile", Names: []string{"WriteAt"}},
			},
			CanonicalAPI:  "ports.DiskSink",
			Diagnostic:    "promoted embedded call matched on outer receiver",
			ActivationRef: "test",
		},
		{
			ID:          "T-PROMO-SYM",
			Active:      true,
			Kind:        RuleKindSymbolUse,
			CallerScope: []string{"core/internal/rangesteal"},
			Targets: []SymbolTarget{
				{PkgPath: repoMod + "core/ports", Receiver: "RandomAccessFile", Names: []string{"ReadAt"}},
			},
			CanonicalAPI:  "ports.DiskSink",
			Diagnostic:    "promoted embedded method selector matched on outer receiver",
			ActivationRef: "test",
		},
	}

	files := map[string]string{
		"github.com/wentf9/kakera/core/ports/ports.go": strings.Join([]string{
			"package ports",
			`import "io"`,
			"type RandomAccessFile interface {",
			"	io.ReaderAt",
			"	io.WriterAt",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/internal/rangesteal/promo.go": strings.Join([]string{
			"package rangesteal",
			"import (",
			`	"io"`,
			`	"github.com/wentf9/kakera/core/ports"`,
			")",
			"func Check(f ports.RandomAccessFile, other io.WriterAt) {",
			"	_, _ = f.WriteAt(nil, 0) // want `seamguard\\[T-PROMO-CALL\\]: .*ports\\.DiskSink`",
			"	_, _ = (f.WriteAt)(nil, 0) // want `seamguard\\[T-PROMO-CALL\\]: .*ports\\.DiskSink`",
			"	_, _ = ports.RandomAccessFile.WriteAt(f, nil, 0) // want `seamguard\\[T-PROMO-CALL\\]: .*ports\\.DiskSink`",
			"	_, _ = other.WriteAt(nil, 0)",
			"	mv := f.ReadAt // want `seamguard\\[T-PROMO-SYM\\]: .*ports\\.DiskSink`",
			"	me := ports.RandomAccessFile.ReadAt // want `seamguard\\[T-PROMO-SYM\\]: .*ports\\.DiskSink`",
			"	_, _ = mv, me",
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
		newAnalyzerWithRules(rules),
		"github.com/wentf9/kakera/core/internal/rangesteal",
	)
}
