package verifykit

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDefaultLeanRunner_CapturesOutput(t *testing.T) {
	out, err := DefaultLeanRunner("go", "version")
	if err != nil {
		t.Fatalf("DefaultLeanRunner(go, version) failed: %v", err)
	}
	if !strings.Contains(out, "go version") {
		t.Fatalf("DefaultLeanRunner returned unexpected output: %q", out)
	}
}

func TestCheckLeanSpecs_ProgressiveSkipWhenEmpty(t *testing.T) {
	root := t.TempDir()
	res, err := CheckLeanSpecs(root, true, func(string) (string, error) { return "", errors.New("missing") }, func() (string, error) { return "", errors.New("no home") }, nil)
	if err != nil || !res.Skipped || res.Warned {
		t.Fatalf("missing specs/lean dir should progressive-skip cleanly: (%+v, %v)", res, err)
	}
	if err := os.MkdirAll(filepath.Join(root, "specs", "lean"), 0o755); err != nil {
		t.Fatal(err)
	}
	res2, err := CheckLeanSpecs(root, true, func(string) (string, error) { return "", errors.New("missing") }, func() (string, error) { return "", errors.New("no home") }, nil)
	if err != nil || !res2.Skipped {
		t.Fatalf("empty specs/lean dir should progressive-skip cleanly: (%+v, %v)", res2, err)
	}
}

func TestAuditLeanSource_PositiveAndNegative(t *testing.T) {
	valid := `
-- sorry and axiom in line comment are fine
/- nested /- sorry axiom -/ comment -/
def note : String := "sorry axiom"
def quoteChar : Char := '"'
def escQuote : Char := '\''
def backslash : Char := '\\'
def prime' : Nat := 1
theorem ok : 1 + 1 = 2 := rfl
#print axioms ok
`
	if err := AuditLeanSource("Good.lean", valid); err != nil {
		t.Fatalf("valid Lean source rejected: %v", err)
	}

	cases := []struct {
		name    string
		src     string
		wantSub string
	}{
		{"code_sorry", "theorem bad : True := by sorry\n#print axioms bad\n", "sorry"},
		{"sorry_after_quote_char", "def q : Char := '\"'\ntheorem bad : True := by sorry\n#print axioms bad\n", "sorry"},
		{"custom_axiom", "axiom cheat : False\ntheorem bad : True := trivial\n#print axioms bad\n", "axiom"},
		{"axiom_after_quote_char", "def q : Char := '\"'\naxiom cheat : False\n#print axioms cheat\n", "axiom"},
		{"missing_print_axioms", "theorem ok : 1 = 1 := rfl\n", "#print axioms"},
		{"commented_print_axioms", "theorem ok : 1 = 1 := rfl\n-- #print axioms ok\n", "#print axioms"},
	}
	for _, tc := range cases {
		err := AuditLeanSource(tc.name+".lean", tc.src)
		if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
			t.Errorf("%s: got err=%v, want substring %q", tc.name, err, tc.wantSub)
		}
	}
}

func TestValidateLeanAxiomOutput(t *testing.T) {
	goodOutputs := []string{
		"'ok' does not depend on any axioms\n",
		"'ok' depends on axioms: [propext, Classical.choice, Quot.sound]\n",
		"'OptionResolve.prefix_selection_counterexamples_and_rejections' depends on axioms: [propext,\n Classical.choice,\n Quot.sound]\n",
		"'Long.thm' depends on axioms:\n [propext,\n  Quot.sound]\n",
	}
	for _, good := range goodOutputs {
		if err := ValidateLeanAxiomOutput("A.lean", good); err != nil {
			t.Fatalf("valid axiom output rejected (%q): %v", good, err)
		}
	}
	for _, bad := range []string{
		"'ok' depends on axioms: [sorryAx]\n",
		"'ok' depends on axioms: [propext, CustomCheat]\n",
		"'ok' depends on axioms: [propext,\n Lean.ofReduceBool,\n Quot.sound]\n",
		"'ok' depends on axioms: [propext,\n Classical.choice,\n Lean.trustCompiler]\n",
		"'ok' depends on axioms: [propext,\n Classical.choice\n",
		"'ok' depends on axioms:\n [propext\n",
		"'ok' depends on axioms: [propext,\n'next' depends on axioms: [propext]\n",
		"'ok' depends on axioms: [propext] CustomCheat\n",
		"'ok' depends on axioms: []\n",
		"warning: declaration uses `sorry`\n'ok' does not depend on any axioms\n",
		"unrelated output without print axioms\n",
	} {
		if err := ValidateLeanAxiomOutput("Bad.lean", bad); err == nil {
			t.Errorf("expected error for output %q", bad)
		}
	}
}

func TestCheckLeanSpecs_ReadmeSyncAndMissingBinary(t *testing.T) {
	root := t.TempDir()
	leanDir := filepath.Join(root, "specs", "lean")
	if err := os.MkdirAll(leanDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leanDir, "Demo.lean"), []byte("theorem ok : 1 = 1 := rfl\n#print axioms ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leanDir, "README.md"), []byte("# Specs\n- `specs/lean/*.lean`\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	noBin := func(string) (string, error) { return "", errors.New("not found") }
	noHome := func() (string, error) { return "", errors.New("no home") }
	if _, err := CheckLeanSpecs(root, false, noBin, noHome, nil); err == nil || !strings.Contains(err.Error(), "Demo.lean") {
		t.Fatalf("expected README missing Demo.lean error, got %v", err)
	}

	if err := os.WriteFile(filepath.Join(leanDir, "README.md"), []byte("# Specs\n- Demo.lean\n- Ghost.lean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckLeanSpecs(root, false, noBin, noHome, nil); err == nil || !strings.Contains(err.Error(), "Ghost.lean") {
		t.Fatalf("expected README Ghost.lean drift error, got %v", err)
	}

	if err := os.WriteFile(filepath.Join(leanDir, "README.md"), []byte("# Specs\n- specs/lean/Demo.lean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	warnRes, err := CheckLeanSpecs(root, false, noBin, noHome, nil)
	if err != nil || !warnRes.Skipped || !warnRes.Warned {
		t.Fatalf("missing lean without --require-lean got (%+v, %v)", warnRes, err)
	}
	if _, err := CheckLeanSpecs(root, true, noBin, noHome, nil); err == nil {
		t.Fatal("missing lean with --require-lean must fail")
	}

	okRes, err := CheckLeanSpecs(root, true, func(string) (string, error) { return "/usr/bin/lean", nil }, noHome, func(_, _ string) (string, error) {
		return "'ok' depends on axioms: [propext, Classical.choice]\n", nil
	})
	if err != nil || okRes.Skipped || !slices.Equal(okRes.Files, []string{"Demo.lean"}) {
		t.Fatalf("passing lean check got (%+v, %v)", okRes, err)
	}
}

func TestParseListedTargets(t *testing.T) {
	out := "FuzzA\nFuzzB\nok  \tgithub.com/wentf9/kakera/core/domain/interval\t0.001s\n" +
		"?   \tgithub.com/wentf9/kakera/core/ports\t[no test files]\n" +
		"ok  \tgithub.com/wentf9/kakera/core/domain/secret\t0.001s\n" +
		"FuzzC\nok  \tgithub.com/wentf9/kakera/core/domain/pathalg\t0.001s\n"
	got := ParseListedTargets(out, "Fuzz")
	want := []ListedTarget{
		{Pkg: "github.com/wentf9/kakera/core/domain/interval", Name: "FuzzA"},
		{Pkg: "github.com/wentf9/kakera/core/domain/interval", Name: "FuzzB"},
		{Pkg: "github.com/wentf9/kakera/core/domain/pathalg", Name: "FuzzC"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ParseListedTargets = %+v, want %+v", got, want)
	}
}
