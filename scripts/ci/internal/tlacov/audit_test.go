package tlacov_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wentf9/kakera/scripts/ci/internal/tlacov"
)

func TestTerminalStutterWhitelist(t *testing.T) {
	for _, name := range []string{"TerminalStutter", "TerminatedStutter", "QuiescentStutter", "StutterTerminal"} {
		if !tlacov.IsTerminalStutter(name) {
			t.Fatalf("expected %q to be whitelisted terminal stutter", name)
		}
	}
	if tlacov.IsTerminalStutter("NoopStutter") {
		t.Fatalf("unexpectedly whitelisted non-terminal stutter name")
	}
}

func TestDeadActionAndStutterDFS(t *testing.T) {
	tlaSrc := strings.Join([]string{
		"---- MODULE Demo ----",
		"CONSTANTS AllowExtra",
		"VARIABLES x",
		"vars == <<x>>",
		"HelperUnchanged == UNCHANGED vars",
		"DirectPureStutter == x = 0 /\\ UNCHANGED vars",
		"TransitivePureStutter == x = 0 /\\ HelperUnchanged",
		"ConvergentPrimed == x = 0 /\\ x' = x",
		"TerminalStutter == x = 1 /\\ UNCHANGED vars",
		"EnabledDeadAction == x = 99 /\\ x' = 100",
		"GuardedDisabled == /\\ AllowExtra /\\ x' = 2",
		"\\* cov:allow-AllowExtra-only",
		"DownstreamDisabled == x = 2 /\\ x' = 3",
		"====",
	}, "\n")

	validConsts := map[string]bool{"AllowExtra": true}
	validCfgs := map[string]bool{"Demo": true}
	dirRes := tlacov.AuditDirectives("Demo", tlaSrc, validCfgs, validConsts)
	if len(dirRes.Errors) != 0 {
		t.Fatalf("unexpected directive audit errors: %v", dirRes.Errors)
	}

	rep := tlacov.Report{
		Actions: map[tlacov.ActionKey]tlacov.ActionCounts{
			{Name: "DirectPureStutter", Line: 6}:     {Distinct: 0, Total: 5},
			{Name: "TransitivePureStutter", Line: 7}: {Distinct: 0, Total: 3},
			{Name: "ConvergentPrimed", Line: 8}:      {Distinct: 0, Total: 4},
			{Name: "TerminalStutter", Line: 9}:       {Distinct: 0, Total: 10},
			{Name: "EnabledDeadAction", Line: 10}:    {Distinct: 0, Total: 0},
			{Name: "GuardedDisabled", Line: 11}:      {Distinct: 0, Total: 0},
			{Name: "DownstreamDisabled", Line: 13}:   {Distinct: 0, Total: 0},
		},
	}

	chk := tlacov.CheckConfigCoverage(tlacov.ConfigCheckInput{
		ModuleName:   "Demo",
		CfgName:      "Demo.cfg",
		TLASource:    tlaSrc,
		CfgConstants: map[string]string{"AllowExtra": "FALSE"},
		Directives:   dirRes.ByLine,
		Report:       rep,
	})

	joinedErrs := strings.Join(chk.Errors, "\n")
	for _, want := range []string{
		"FAIL [stutter] Demo.cfg: non-terminal action DirectPureStutter@L6",
		"FAIL [stutter] Demo.cfg: non-terminal action TransitivePureStutter@L7",
		"FAIL [dead-action] Demo.cfg: EnabledDeadAction@L10",
	} {
		if !strings.Contains(joinedErrs, want) {
			t.Fatalf("missing expected error %q in:\n%s", want, joinedErrs)
		}
	}
	if len(chk.Errors) != 3 {
		t.Fatalf("expected exactly 3 errors (no false positives on TerminalStutter/GuardedDisabled/DownstreamDisabled), got %d:\n%s",
			len(chk.Errors), joinedErrs)
	}
	if len(chk.Warnings) != 1 || !strings.Contains(chk.Warnings[0], "ConvergentPrimed@L8") {
		t.Fatalf("expected 1 convergent warning for ConvergentPrimed, got %v", chk.Warnings)
	}

	// Verify module-wide dead-action catches an action disabled in all configs (never exercised anywhere).
	tracker := tlacov.NewModuleTracker()
	tracker.Record(
		tlacov.Report{Actions: map[tlacov.ActionKey]tlacov.ActionCounts{{Name: "GuardedDisabled", Line: 11}: {0, 0}}},
		tlacov.ConfigCheckResult{Enabled: map[tlacov.ActionKey]bool{}, Defensive: map[tlacov.ActionKey]bool{}},
	)
	modErrs := tracker.Check("Demo")
	if len(modErrs) != 1 || !strings.Contains(modErrs[0], "FAIL [dead-action]") {
		t.Fatalf("expected module-wide dead-action error for never-enabled action, got %v", modErrs)
	}
}

func TestDualActorMultiBufRealFixtureZeroWarningsZeroErrors(t *testing.T) {
	tlaPath := filepath.Join("..", "..", "..", "..", "docs", "tla", "DualActor.tla")
	raw, err := os.ReadFile(tlaPath)
	if err != nil {
		t.Fatalf("read DualActor.tla: %v", err)
	}
	tlaSrc := string(raw)
	dirRes := tlacov.AuditDirectives("DualActor", tlaSrc,
		map[string]bool{"DualActor": true, "DualActor_CtrlFlood": true, "DualActor_MultiBuf": true},
		map[string]bool{"AllowCallerCancel": true, "AllowCtrlFlood": true},
	)
	if len(dirRes.Errors) != 0 {
		t.Fatalf("unexpected directive errors on DualActor.tla: %v", dirRes.Errors)
	}

	rep := tlacov.Report{
		Actions: map[tlacov.ActionKey]tlacov.ActionCounts{
			{Name: "ExternalStopCloseAcq", Line: 103}:         {Distinct: 1721, Total: 58239},
			{Name: "TerminalStutter", Line: 269}:              {Distinct: 0, Total: 17814},
			{Name: "Next", Line: 298, Subloc: "300 9 300 48"}: {Distinct: 0, Total: 0},
			{Name: "Next", Line: 298, Subloc: "301 9 301 45"}: {Distinct: 0, Total: 0},
		},
	}
	chk := tlacov.CheckConfigCoverage(tlacov.ConfigCheckInput{
		ModuleName: "DualActor",
		CfgName:    "DualActor_MultiBuf.cfg",
		TLASource:  tlaSrc,
		CfgConstants: map[string]string{
			"AllowCallerCancel": "FALSE",
			"AllowCtrlFlood":    "FALSE",
		},
		Directives: dirRes.ByLine,
		Report:     rep,
	})
	if len(chk.Errors) != 0 || len(chk.Warnings) != 0 {
		t.Fatalf("DualActor_MultiBuf.cfg expected 0 errors and 0 warnings, got errs=%v warns=%v", chk.Errors, chk.Warnings)
	}

	// Flip AllowCallerCancel to TRUE -> subloc 300 MUST now fail closed as dead-action!
	chkFail := tlacov.CheckConfigCoverage(tlacov.ConfigCheckInput{
		ModuleName: "DualActor",
		CfgName:    "DualActor.cfg",
		TLASource:  tlaSrc,
		CfgConstants: map[string]string{
			"AllowCallerCancel": "TRUE",
			"AllowCtrlFlood":    "FALSE",
		},
		Directives: dirRes.ByLine,
		Report:     rep,
	})
	if len(chkFail.Errors) != 1 || !strings.Contains(chkFail.Errors[0], "Next@L298(300 9 300 48)") {
		t.Fatalf("expected dead-action fail on enabled Next@L298(300 9 300 48), got %v", chkFail.Errors)
	}
}

func TestAuditDirectivesValidation(t *testing.T) {
	validCfgs := map[string]bool{"Demo": true, "Demo_Alt": true}
	validConsts := map[string]bool{"AllowFoo": true}

	t.Run("valid single, multi-cfg, block, and backtick prose", func(t *testing.T) {
		src := strings.Join([]string{
			"\\* Documentation prose mentioning `cov:not-a-real-tag` is ignored.",
			"\\* cov:cfg-Demo-only cov:cfg-Demo_Alt-only",
			"OpA == TRUE",
			"\\* cov:allow-AllowFoo-only-start",
			"OpB == TRUE",
			"\\* cov:allow-AllowFoo-only-end",
			"\\* cov:defensive-unreachable (guard proven by TypeOK)",
			"OpC == FALSE",
		}, "\n")
		res := tlacov.AuditDirectives("Demo", src, validCfgs, validConsts)
		if len(res.Errors) != 0 {
			t.Fatalf("expected 0 errors, got %v", res.Errors)
		}
		if res.DefensiveCount != 1 {
			t.Fatalf("expected DefensiveCount=1, got %d", res.DefensiveCount)
		}
		if len(res.ByLine[3]) != 2 || len(res.ByLine[5]) != 1 || len(res.ByLine[8]) != 1 {
			t.Fatalf("unexpected directive line bindings: %+v", res.ByLine)
		}
	})

	cases := []struct {
		name string
		src  string
		want string
	}{
		{"unknown tag", "\\* cov:bogus-tag\nOp == TRUE", "unknown or malformed"},
		{"nested block", "\\* cov:allow-AllowFoo-only-start\n\\* cov:cfg-Demo-only-begin\n\\* cov:allow-AllowFoo-only-end", "nested cov block"},
		{"stray end", "\\* cov:cfg-Demo-only-end\nOp == TRUE", "stray"},
		{"mismatched end", "\\* cov:allow-AllowFoo-only-start\n\\* cov:cfg-Demo-only-end", "mismatched"},
		{"unclosed block", "\\* cov:allow-AllowFoo-only-start\nOp == TRUE", "unclosed cov block"},
		{"missing reason", "\\* cov:defensive-unreachable\nOp == TRUE", "parenthetical"},
		{"empty reason", "\\* cov:defensive-unreachable (   )\nOp == TRUE", "parenthetical"},
		{"unknown cfg", "\\* cov:cfg-NoSuchCfg-only\nOp == TRUE", "unknown config"},
		{"unknown const", "\\* cov:allow-NoSuchConst-only\nOp == TRUE", "unknown constant"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := tlacov.AuditDirectives("Demo", tc.src, validCfgs, validConsts)
			if len(res.Errors) == 0 || !strings.Contains(strings.Join(res.Errors, "\n"), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, res.Errors)
			}
		})
	}
}
