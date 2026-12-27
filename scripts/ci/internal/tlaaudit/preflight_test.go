package tlaaudit_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/wentf9/kakera/scripts/ci/internal/tlaaudit"
)

func sampleModules() ([]tlaaudit.ModuleInfo, tlaaudit.SoftTargets) {
	mods := []tlaaudit.ModuleInfo{
		{
			Name:              "DualActor",
			TLA:               "DualActor.tla",
			Configs:           []string{"DualActor.cfg", "DualActor_MultiBuf.cfg"},
			OwnedGoFiles:      []string{"core/internal/foundation/actor/dual_actor.go"},
			SharedSeamFiles:   []string{"core/engine/facades.go"},
			ContractFiles:     []string{"core/internal/foundation/actor/dual_actor.go"},
			AssumptionSources: []string{"core/conc/nursery.go", "core/osfs"},
			EffectiveLines:    320,
			Variables:         12,
			NormativeConfigs:  3,
		},
		{
			Name:             "RangeSteal",
			TLA:              "RangeSteal.tla",
			Configs:          []string{"RangeSteal.cfg", "RangeSteal_MultiFault.cfg"},
			OwnedGoFiles:     []string{"core/internal/transfer/steal.go"},
			ContractFiles:    []string{"core/internal/transfer/steal.go"},
			StateContractGo:  []string{"core/internal/transfer/state.go"},
			EffectiveLines:   470,
			Variables:        16,
			NormativeConfigs: 4,
			Override:         tlaaudit.LegacyOverride{MaxLines: 489, MaxCfgs: 4},
		},
	}
	return mods, tlaaudit.SoftTargets{MaxLines: 450, MaxVars: 18, MaxCfgs: 3}
}

func TestAnalyzePreflightEmptyAndUnrelated(t *testing.T) {
	mods, targets := sampleModules()
	rep := tlaaudit.AnalyzePreflight("HEAD", []string{"README.md"}, mods, targets)
	if rep.HighestTier != "none" || len(rep.ImpactedModules) != 0 || len(rep.RequiredCommands) != 0 {
		t.Fatalf("expected none impact, got %+v", rep)
	}
}

func TestAnalyzePreflightAssumptionTier(t *testing.T) {
	mods, targets := sampleModules()
	for _, changed := range []string{"core/conc/nursery.go", "core/osfs/ops_unix.go"} {
		rep := tlaaudit.AnalyzePreflight("origin/master", []string{changed}, mods, targets)
		if rep.HighestTier != "assumption" || len(rep.ImpactedModules) != 1 || rep.ImpactedModules[0].Tier != "assumption" {
			t.Fatalf("expected assumption tier on DualActor for %s, got %+v", changed, rep)
		}
		joined := strings.Join(rep.RequiredCommands, "\n")
		for _, want := range []string{"--stage=gate --strict --diff-base=origin/master", "--stage=all", "--stage=cross"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("missing %q in commands for %s:\n%s", want, changed, joined)
			}
		}
	}
}

func TestAnalyzePreflightSharedSeamIsContract(t *testing.T) {
	mods, targets := sampleModules()
	rep := tlaaudit.AnalyzePreflight("HEAD", []string{"core/engine/facades.go"}, mods, targets)
	if rep.HighestTier != "contract" || len(rep.ImpactedModules) != 1 || rep.ImpactedModules[0].Module != "DualActor" || rep.ImpactedModules[0].Tier != "contract" {
		t.Fatalf("expected DualActor contract tier for shared_seam_files, got %+v", rep)
	}
}

func TestAnalyzePreflightContractOverridesAssumption(t *testing.T) {
	mods, targets := sampleModules()
	rep := tlaaudit.AnalyzePreflight("HEAD", []string{"core/internal/transfer/state.go", "core/conc/nursery.go"}, mods, targets)
	if rep.HighestTier != "contract" || len(rep.ImpactedModules) != 2 {
		t.Fatalf("expected contract highest tier with 2 impacted modules, got %+v", rep)
	}
	if rep.ImpactedModules[1].Module != "RangeSteal" || rep.ImpactedModules[1].Tier != "contract" {
		t.Fatalf("expected RangeSteal contract tier, got %+v", rep.ImpactedModules)
	}
}

func TestAnalyzePreflightSpecOverridesContract(t *testing.T) {
	mods, targets := sampleModules()
	rep := tlaaudit.AnalyzePreflight("HEAD", []string{"core/internal/foundation/actor/dual_actor.go", "docs/tla/DualActor.tla"}, mods, targets)
	if rep.HighestTier != "spec" || len(rep.ImpactedModules) != 1 || rep.ImpactedModules[0].Tier != "spec" {
		t.Fatalf("expected spec precedence on DualActor, got %+v", rep)
	}
	joined := strings.Join(rep.RequiredCommands, "\n")
	if !strings.Contains(joined, "--stage=tla --tla-module=DualActor") || !strings.Contains(joined, "--stage=mutate --tla-module=DualActor") {
		t.Fatalf("expected module TLA/mutate commands, got:\n%s", joined)
	}
	if strings.Contains(joined, "GOWORK=off") {
		t.Fatalf("commands must never set GOWORK=off externally: %s", joined)
	}
}

func TestAnalyzePreflightToolingOverridesAllAndFormatsJSON(t *testing.T) {
	mods, targets := sampleModules()
	rep := tlaaudit.AnalyzePreflight("HEAD", []string{"scripts/ci/gate.go", "docs/tla/DualActor.tla"}, mods, targets)
	if rep.HighestTier != "tooling" || len(rep.ToolingReasons) != 1 {
		t.Fatalf("expected tooling tier, got %+v", rep)
	}
	joined := strings.Join(rep.RequiredCommands, "\n")
	for _, want := range []string{"--self-test", "--stage=tla --tla-module=all", "--stage=mutate --tla-module=all"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in tooling commands:\n%s", want, joined)
		}
	}
	rawJSON, err := json.Marshal(rep)
	if err != nil || !json.Valid(rawJSON) {
		t.Fatalf("expected valid JSON, err=%v", err)
	}
	md := tlaaudit.FormatPreflight(rep)
	if !strings.Contains(md, "highest_tier=tooling") || !strings.Contains(md, "[complexity]") {
		t.Fatalf("unexpected preflight format:\n%s", md)
	}
}

func TestComputeAndFormatMetricsRatchetTightenHint(t *testing.T) {
	mods, targets := sampleModules()
	rep := tlaaudit.ComputeMetrics(mods, targets)
	if len(rep.Modules) != 2 {
		t.Fatalf("expected 2 modules, got %d", len(rep.Modules))
	}
	rs := rep.Modules[1]
	if len(rs.OverBudget) != 0 {
		t.Fatalf("RangeSteal with override 489/4 should not be over-budget, got %v", rs.OverBudget)
	}
	if len(rs.TightenHints) != 1 || !strings.Contains(rs.TightenHints[0], "actual 470 < override 489") {
		t.Fatalf("expected tighten hint for lines 470 < 489, got %v", rs.TightenHints)
	}
	txt := tlaaudit.FormatMetrics(rep)
	if !strings.Contains(txt, "[can tighten ratchet:") {
		t.Fatalf("expected [can tighten ratchet] in formatted output:\n%s", txt)
	}
}
