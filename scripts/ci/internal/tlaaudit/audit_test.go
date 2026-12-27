package tlaaudit_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wentf9/kakera/scripts/ci/internal/tlaaudit"
)

func TestCheckPruningDirectives(t *testing.T) {
	if errs := tlaaudit.CheckPruningDirectives("M", "M.cfg", nil); len(errs) != 0 {
		t.Fatalf("expected 0 errors on empty pruning list, got %v", errs)
	}
	for _, kw := range []string{"SYMMETRY", "CONSTRAINT", "CONSTRAINTS", "ACTION_CONSTRAINT", "ACTION_CONSTRAINTS", "VIEW"} {
		errs := tlaaudit.CheckPruningDirectives("M", "M.cfg", []string{kw})
		if len(errs) != 1 || !strings.Contains(errs[0], kw) {
			t.Fatalf("expected pruning error for %s, got %v", kw, errs)
		}
	}
}

func TestCheckLineRefsReadme(t *testing.T) {
	if errs := tlaaudit.CheckLineRefs("README", "docs/tla/README.md", "See dual_actor.go (NewDualActor) and L1/L2 layers."); len(errs) != 0 {
		t.Fatalf("expected clean prose to pass, got %v", errs)
	}
	errs := tlaaudit.CheckLineRefs("README", "docs/tla/README.md", "See dual_actor.go:142 for details.")
	if len(errs) != 1 || !strings.Contains(errs[0], "dual_actor.go:142") && !strings.Contains(errs[0], ".go:142") {
		t.Fatalf("expected line-ref error, got %v", errs)
	}
}

func TestAuditExemptions(t *testing.T) {
	t.Run("clean with backtick prose ignored", func(t *testing.T) {
		files := map[string]string{
			"Demo.tla": "\\* Prose citing `audit:allow-sf` and `cov:defensive-unreachable` must be ignored.\nNext == TRUE\n",
			"Demo.cfg": "SPECIFICATION Spec\n",
		}
		l := tlaaudit.AuditExemptions(files, nil)
		if len(l.Errors) != 0 {
			t.Fatalf("expected 0 errors, got %v", l.Errors)
		}
		summary := tlaaudit.FormatExemptionLedger(l)
		if !strings.Contains(summary, "[exemption-ledger]") || !strings.Contains(summary, "audit:allow-sf=0/0") {
			t.Fatalf("unexpected ledger format: %q", summary)
		}
	})

	t.Run("default zero ceiling rejects real exemption and missing reason", func(t *testing.T) {
		files := map[string]string{
			"Demo.tla": "\\* audit:allow-sf\n\\* cov:defensive-unreachable (guard)\n",
		}
		l := tlaaudit.AuditExemptions(files, nil)
		joined := strings.Join(l.Errors, "\n")
		for _, want := range []string{"parenthetical", "audit:allow-sf count 1 exceeds ceiling 0", "cov:defensive-unreachable count 1 exceeds ceiling 0"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("missing %q in errors:\n%s", want, joined)
			}
		}
	})

	t.Run("configured ceiling allows valid reason and rejects unknown tag", func(t *testing.T) {
		files := map[string]string{
			"Demo.tla": "\\* audit:allow-typeok-bound (bounded fuel)\n",
		}
		l := tlaaudit.AuditExemptions(files, map[string]int{"audit:allow-typeok-bound": 1})
		if len(l.Errors) != 0 || l.Counts["audit:allow-typeok-bound"] != 1 {
			t.Fatalf("expected allowed exemption, got count=%d errs=%v", l.Counts["audit:allow-typeok-bound"], l.Errors)
		}
		bad := tlaaudit.AuditExemptions(map[string]string{"Demo.tla": "\\* audit:allow-bogus (why)\n"}, nil)
		if len(bad.Errors) == 0 || !strings.Contains(bad.Errors[0], "unknown exemption tag") {
			t.Fatalf("expected unknown tag error, got %v", bad.Errors)
		}
	})
}

func TestConfigFloorsAndBudgetShrink(t *testing.T) {
	baseCfg := "CONSTANTS\n  MaxOps = 4\n  ReqIds = {1, 2, 3, 4}\n  AllowCancel = TRUE\n"
	shrunkCfg := "CONSTANTS\n  MaxOps = 3\n  ReqIds = {1, 2}\n  AllowCancel = TRUE\n"
	baseConsts := tlaaudit.ParseCfgConstants(baseCfg)
	curConsts := tlaaudit.ParseCfgConstants(shrunkCfg)

	// Static floor violations.
	floorErrs := tlaaudit.CheckConfigFloors("Demo", "Demo.cfg", curConsts, map[string]int{"MaxOps": 4}, map[string]int{"ReqIds": 3})
	if len(floorErrs) != 2 {
		t.Fatalf("expected 2 floor violations, got %v", floorErrs)
	}
	if okErrs := tlaaudit.CheckConfigFloors("Demo", "Demo.cfg", baseConsts, map[string]int{"MaxOps": 4}, map[string]int{"ReqIds": 4}); len(okErrs) != 0 {
		t.Fatalf("expected 0 floor violations on baseline, got %v", okErrs)
	}

	// TLA-11 diff shrink without manifest update -> fail.
	shrinkErrs := tlaaudit.CheckCfgBudgetShrink("Demo.cfg", baseConsts, curConsts, false)
	if len(shrinkErrs) != 2 || !strings.Contains(strings.Join(shrinkErrs, "\n"), "TLA-11:") {
		t.Fatalf("expected 2 TLA-11 shrink errors, got %v", shrinkErrs)
	}
	// With manifest floor/notes updated -> allowed (triggers [review-flag] in manifest diff).
	if allowErrs := tlaaudit.CheckCfgBudgetShrink("Demo.cfg", baseConsts, curConsts, true); len(allowErrs) != 0 {
		t.Fatalf("expected shrink allowed when manifest floor changed, got %v", allowErrs)
	}
}

func TestValidateModuleMetadataAndLegacyOverrides(t *testing.T) {
	dir := t.TempDir()
	realGo := filepath.Join(dir, "core", "a.go")
	if err := os.MkdirAll(filepath.Dir(realGo), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realGo, []byte("package core\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	okErrs := tlaaudit.ValidateModuleMetadata(
		dir, "Demo", []string{"core/owned.go"}, nil, []string{"core/a.go"},
		&tlaaudit.RefinementContract{AbstractSummary: "sum", ProtocolSeams: []string{"seam"}, OutOfScope: []string{"ui"}},
		[]tlaaudit.DelegatedItem{{Item: "check", OwnerLayer: "kakeravet", Refs: []string{"core/a.go::Foo"}}},
	)
	if len(okErrs) != 0 {
		t.Fatalf("expected 0 metadata errors, got %v", okErrs)
	}

	badErrs := tlaaudit.ValidateModuleMetadata(
		dir, "Demo", []string{"core/a.go"}, nil, []string{"core/a.go", "core/a_test.go", "core/missing.go"},
		&tlaaudit.RefinementContract{},
		[]tlaaudit.DelegatedItem{{Item: "", OwnerLayer: "bogus", Refs: []string{"core/nope.go"}}},
	)
	joined := strings.Join(badErrs, "\n")
	for _, want := range []string{"overlaps", "test or markdown", "missing on disk", "abstract_summary", "invalid owner_layer", "ref missing on disk"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in metadata errors:\n%s", want, joined)
		}
	}

	ml, mv, mc := tlaaudit.EffectiveSoftBudgets(450, 18, 3, tlaaudit.LegacyOverride{MaxLines: 489, MaxCfgs: 4})
	if ml != 489 || mv != 18 || mc != 4 {
		t.Fatalf("EffectiveSoftBudgets = (%d, %d, %d), want (489, 18, 4)", ml, mv, mc)
	}
}
