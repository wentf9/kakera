package tlacov_test

import (
	"strings"
	"testing"

	"github.com/wentf9/kakera/scripts/ci/internal/tlacov"
)

func TestCheckWarningsError(t *testing.T) {
	clean := "Model checking completed. No error has been found.\n277271 states generated, 71166 distinct states found, 0 states left on queue.\n"
	if err := tlacov.CheckWarningsError("DualActor.cfg", clean); err != nil {
		t.Fatalf("unexpected warning error on clean output: %v", err)
	}

	withWarn := "Starting...\nWarning: Please run the Java VM which executes TLC with a throughput optimized garbage collector.\nWarning: Line 42 unused operator.\n"
	warns := tlacov.CheckWarnings(withWarn)
	if len(warns) != 2 {
		t.Fatalf("expected 2 warnings, got %d (%v)", len(warns), warns)
	}
	err := tlacov.CheckWarningsError("DualActor.cfg", withWarn)
	if err == nil || !strings.Contains(err.Error(), "FAIL [tlc-warning]") {
		t.Fatalf("expected FAIL [tlc-warning], got %v", err)
	}
}

func TestCheckVacuousInitialViolation(t *testing.T) {
	realViolation := "Error: Invariant StopPhaseOrdering is violated.\nError: The behavior up to this point is:\nState 1: <Initial predicate>\nState 2: <ActorFinish>\n"
	if err := tlacov.CheckVacuousInitialViolation(realViolation); err != nil {
		t.Fatalf("unexpected error on non-vacuous violation: %v", err)
	}

	vacuous := "Error: Invariant StopPhaseOrdering is violated by the initial state:\nState 1: <Initial predicate>\n"
	err := tlacov.CheckVacuousInitialViolation(vacuous)
	if err == nil || !strings.Contains(err.Error(), "FAIL [vacuous-mutation]") {
		t.Fatalf("expected FAIL [vacuous-mutation], got %v", err)
	}
}

func TestParseCoverageDualActorMultiBufDistinctSublocs(t *testing.T) {
	tlcOut := strings.Join([]string{
		"7235541 states generated, 1549612 distinct states found, 0 states left on queue.",
		"The coverage statistics at 2026-12-26 00:06:13 (see https://explain.tlapl.us/module-coverage-statistics for how to interpret the following statistics).",
		"<phase line 49, col 36 to line 49, col 40 of module DualActor>: 7",
		"<Init line 67, col 1 to line 67, col 4 of module DualActor>: 1:1",
		"  line 68, col 8 to line 68, col 67 of module DualActor: 1",
		"<ExternalStopCloseAcq line 103, col 1 to line 103, col 20 of module DualActor>: 1721:58239",
		"  line 104, col 8 to line 104, col 17 of module DualActor: 1607851",
		"<TerminalStutter line 269, col 1 to line 269, col 15 of module DualActor>: 0:17814",
		"<Next line 298, col 1 to line 298, col 4 of module DualActor (300 9 300 48)>: 0:0",
		"<Next line 298, col 1 to line 298, col 4 of module DualActor (301 9 301 45)>: 0:0",
		"<TypeOK line 314, col 1 to line 314, col 6 of module DualActor>",
		"  line 315, col 5 to line 315, col 42 of module DualActor: 1549612",
		"End of statistics.",
	}, "\n")

	rep, err := tlacov.ParseCoverage(tlcOut, "DualActor", nil)
	if err != nil {
		t.Fatalf("ParseCoverage failed: %v", err)
	}
	if !strings.HasPrefix(rep.StatesSummary, "7235541 states generated") {
		t.Fatalf("unexpected StatesSummary: %q", rep.StatesSummary)
	}
	// Init must be excluded from Actions.
	for k := range rep.Actions {
		if k.Name == "Init" {
			t.Fatalf("Init should be excluded from Actions, found %v", k)
		}
	}
	// The two Next sublocs must remain distinct ActionKeys (not collapsed into one "Next").
	k300 := tlacov.ActionKey{Name: "Next", Line: 298, Subloc: "300 9 300 48"}
	k301 := tlacov.ActionKey{Name: "Next", Line: 298, Subloc: "301 9 301 45"}
	if _, ok := rep.Actions[k300]; !ok {
		t.Fatalf("missing distinct ActionKey %v", k300)
	}
	if _, ok := rep.Actions[k301]; !ok {
		t.Fatalf("missing distinct ActionKey %v", k301)
	}
	if len(rep.Actions) != 4 {
		t.Fatalf("expected 4 non-Init action entries, got %d (%v)", len(rep.Actions), rep.Actions)
	}
	stutterKey := tlacov.ActionKey{Name: "TerminalStutter", Line: 269}
	if got := rep.Actions[stutterKey]; got.Distinct != 0 || got.Total != 17814 {
		t.Fatalf("TerminalStutter counts = %+v, want {Distinct:0 Total:17814}", got)
	}
}

func TestParseCoverageStripsActionPropVarsTupleIncludingSubTuples(t *testing.T) {
	tlaSrc := strings.Join([]string{
		"---- MODULE BTSessionHandshake ----",
		"\\* vars == <<comment_ignored>>",
		"clientVars == <<pub, priv>>",
		"sessVars   == <<sess, sel>>",
		"vars       == <<cfg, clientVars, sessVars>>",
		"====",
	}, "\n")
	varsLines := tlacov.FindVarsTupleLines(tlaSrc)
	for _, want := range []int{3, 4, 5} {
		if !varsLines[want] {
			t.Fatalf("FindVarsTupleLines missing line %d (got %v)", want, varsLines)
		}
	}
	if varsLines[2] {
		t.Fatalf("FindVarsTupleLines falsely included commented line 2: %v", varsLines)
	}

	tlcOut := strings.Join([]string{
		"The coverage statistics at 2026-12-26 00:06:42.",
		"<StartShutdown line 420, col 1 to line 420, col 13 of module BTSessionHandshake>: 2346:6481",
		"<Action line 547, col 10 to line 547, col 84 of module BTSessionHandshake>",
		"  line 547, col 11 to line 547, col 78 of module BTSessionHandshake: 78715",
		"  |line 5, col 17 to line 5, col 19 of module BTSessionHandshake: 0",
		"  | |line 3, col 17 to line 3, col 19 of module BTSessionHandshake: 0",
		"  |  line 4, col 17 to line 4, col 20 of module BTSessionHandshake: 0",
		"End of statistics.",
	}, "\n")

	rep, err := tlacov.ParseCoverage(tlcOut, "BTSessionHandshake", varsLines)
	if err != nil {
		t.Fatalf("ParseCoverage failed: %v", err)
	}
	if len(rep.Subexprs) != 1 {
		t.Fatalf("expected only non-vars subexpr (line 547) to remain, got %v", rep.Subexprs)
	}
	wantSpan := tlacov.SubexprSpan{StartLine: 547, StartCol: 11, EndLine: 547, EndCol: 78}
	if rep.Subexprs[wantSpan] != 78715 {
		t.Fatalf("expected preserved action property P span %v=78715, got %v", wantSpan, rep.Subexprs)
	}
}

func TestParseCoverageFailsClosed(t *testing.T) {
	t.Run("missing coverage block", func(t *testing.T) {
		_, err := tlacov.ParseCoverage("10 states generated, 5 distinct states found, 0 states left on queue.\n", "Demo", nil)
		if err == nil || !strings.Contains(err.Error(), "FAIL [parser]") || !strings.Contains(err.Error(), "missing coverage statistics block") {
			t.Fatalf("expected FAIL [parser] missing coverage block, got %v", err)
		}
	})

	t.Run("unrecognized line inside coverage block", func(t *testing.T) {
		out := strings.Join([]string{
			"The coverage statistics at 2026-12-26 00:06:13.",
			"<Step line 10, col 1 to line 10, col 4 of module Demo>: 3:5",
			"TLC NEW UNKNOWN FORMAT LINE: 42",
			"End of statistics.",
		}, "\n")
		rep, err := tlacov.ParseCoverage(out, "Demo", nil)
		if err == nil || !strings.Contains(err.Error(), "FAIL [parser]") || len(rep.UnknownLines) != 1 {
			t.Fatalf("expected FAIL [parser] with 1 unknown line, got err=%v unknown=%v", err, rep.UnknownLines)
		}
	})

	t.Run("truncated coverage block missing End of statistics", func(t *testing.T) {
		out := strings.Join([]string{
			"The coverage statistics at 2026-12-26 00:06:13.",
			"<Step line 10, col 1 to line 10, col 4 of module Demo>: 3:5",
		}, "\n")
		_, err := tlacov.ParseCoverage(out, "Demo", nil)
		if err == nil || !strings.Contains(err.Error(), "FAIL [parser]") || !strings.Contains(err.Error(), "truncated") {
			t.Fatalf("expected FAIL [parser] truncated coverage block, got %v", err)
		}
	})

	t.Run("only Init and zero non-Init actions", func(t *testing.T) {
		out := strings.Join([]string{
			"The coverage statistics at 2026-12-26 00:06:13.",
			"<Init line 5, col 1 to line 5, col 4 of module Demo>: 1:1",
			"End of statistics.",
		}, "\n")
		_, err := tlacov.ParseCoverage(out, "Demo", nil)
		if err == nil || !strings.Contains(err.Error(), "FAIL [parser]") || !strings.Contains(err.Error(), "0 non-Init actions") {
			t.Fatalf("expected FAIL [parser] 0 non-Init actions, got %v", err)
		}
	})
}
