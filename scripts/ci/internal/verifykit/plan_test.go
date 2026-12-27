package verifykit

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/scripts/ci/internal/tlaaudit"
)

func TestResolveChangedFiles_CSVAndFallbacks(t *testing.T) {
	files, fb := ResolveChangedFiles(DiffOptions{
		ChangedCSV: `./docs/ROADMAP.md, core\osfs\fs_windows.go, docs/ROADMAP.md`,
		EventName:  "schedule",
	})
	if fb || !slices.Equal(files, []string{"core/osfs/fs_windows.go", "docs/ROADMAP.md"}) {
		t.Fatalf("ChangedCSV got (%v, fb=%v)", files, fb)
	}

	for _, ev := range []string{"schedule", "workflow_dispatch"} {
		if _, fb := ResolveChangedFiles(DiffOptions{EventName: ev, RunGit: func(...string) (int, string) { return 0, "" }}); !fb {
			t.Errorf("event=%s must trigger fallback", ev)
		}
	}

	if _, fb := ResolveChangedFiles(DiffOptions{DiffBase: "0000000000000000000000000000000000000000", RunGit: func(...string) (int, string) { return 0, "" }}); !fb {
		t.Error("zero SHA diff-base must trigger fallback")
	}

	if _, fb := ResolveChangedFiles(DiffOptions{
		DiffBase:  "base123",
		EventName: "push",
		RunGit: func(args ...string) (int, string) {
			if args[0] == "rev-parse" {
				return 1, ""
			}
			return 0, ""
		},
	}); !fb {
		t.Error("empty push diff must trigger fail-safe fallback")
	}

	if _, fb := ResolveChangedFiles(DiffOptions{
		DiffBase: "HEAD",
		RunGit:   func(...string) (int, string) { return 128, "" },
	}); !fb {
		t.Error("git error must trigger fail-safe fallback")
	}
}

func TestResolveChangedFiles_GitDiffModes(t *testing.T) {
	headFiles, headFB := ResolveChangedFiles(DiffOptions{
		DiffBase: "HEAD",
		RunGit: func(args ...string) (int, string) {
			if args[0] == "diff" {
				return 0, "cmd/kakera/main.go\n"
			}
			if args[0] == "ls-files" {
				return 0, "specs/lean/IntervalAlgebra.lean\n"
			}
			return 1, ""
		},
	})
	if headFB || !slices.Equal(headFiles, []string{"cmd/kakera/main.go", "specs/lean/IntervalAlgebra.lean"}) {
		t.Fatalf("HEAD diff got (%v, fb=%v)", headFiles, headFB)
	}

	mergeFiles, mergeFB := ResolveChangedFiles(DiffOptions{
		DiffBase:  "abc123",
		EventName: "pull_request",
		RunGit: func(args ...string) (int, string) {
			if args[0] == "rev-parse" {
				return 0, "deadbeef\n"
			}
			if slices.Equal(args, []string{"diff", "--name-only", "HEAD^1", "HEAD"}) {
				return 0, "core/domain/interval/set.go\n"
			}
			return 1, ""
		},
	})
	if mergeFB || !slices.Equal(mergeFiles, []string{"core/domain/interval/set.go"}) {
		t.Fatalf("PR synthetic merge diff got (%v, fb=%v)", mergeFiles, mergeFB)
	}

	threeDotFiles, threeDotFB := ResolveChangedFiles(DiffOptions{
		DiffBase:  "origin/master",
		EventName: "pull_request",
		RunGit: func(args ...string) (int, string) {
			if args[0] == "rev-parse" {
				return 1, ""
			}
			if slices.Equal(args, []string{"diff", "--name-only", "origin/master...HEAD"}) {
				return 0, "internal/host/hook/tck_test.go\n"
			}
			return 1, ""
		},
	})
	if threeDotFB || !slices.Equal(threeDotFiles, []string{"internal/host/hook/tck_test.go"}) {
		t.Fatalf("three-dot diff got (%v, fb=%v)", threeDotFiles, threeDotFB)
	}
}

func TestResolveChangedFiles_NonPRMergeRespectsDiffBase(t *testing.T) {
	for _, nonPREvent := range []string{"push", ""} {
		nonPRFiles, nonPRFB := ResolveChangedFiles(DiffOptions{
			DiffBase:  "HEAD~5",
			EventName: nonPREvent,
			RunGit: func(args ...string) (int, string) {
				if args[0] == "rev-parse" {
					t.Errorf("event=%q must not use PR HEAD^2 shortcut", nonPREvent)
					return 0, "deadbeef\n"
				}
				if slices.Equal(args, []string{"diff", "--name-only", "HEAD~5...HEAD"}) {
					return 0, "cmd/kakera/main.go\n"
				}
				return 1, ""
			},
		})
		if nonPRFB || !slices.Equal(nonPRFiles, []string{"cmd/kakera/main.go"}) {
			t.Fatalf("event=%q non-PR diff got (%v, fb=%v)", nonPREvent, nonPRFiles, nonPRFB)
		}
	}
}

func TestClassifyPlan_Matrix(t *testing.T) {
	docs := ClassifyPlan(PlanConfig{DiffBase: "HEAD", ChangedFiles: []string{"docs/ROADMAP.md"}})
	if !docs.DocsOnly || docs.Code || docs.Core || docs.TLA || docs.CrossPlatform || docs.E2E {
		t.Fatalf("docs-only misclassification: %+v", docs)
	}
	if !slices.Equal(docs.RecommendedCommands, []string{"go run ./scripts/ci/verify.go --stage=hygiene"}) {
		t.Fatalf("docs-only commands = %v", docs.RecommendedCommands)
	}

	coreEdit := ClassifyPlan(PlanConfig{DiffBase: "HEAD", ChangedFiles: []string{"core/domain/interval/set.go"}})
	if coreEdit.DocsOnly || !coreEdit.Code || !coreEdit.Core || !coreEdit.Lean || !coreEdit.E2E || coreEdit.CrossPlatform {
		t.Fatalf("core/interval misclassification: %+v", coreEdit)
	}

	rootEdit := ClassifyPlan(PlanConfig{DiffBase: "HEAD", ChangedFiles: []string{"internal/host/hook/dispatcher.go"}})
	if !rootEdit.Code || rootEdit.Core || rootEdit.Kakeravet || !rootEdit.E2E || rootEdit.CrossPlatform {
		t.Fatalf("root host misclassification: %+v", rootEdit)
	}

	vetEdit := ClassifyPlan(PlanConfig{DiffBase: "HEAD", ChangedFiles: []string{"tools/kakeravet/analyzers/seamguard/seamguard.go"}})
	if !vetEdit.Code || !vetEdit.Core || !vetEdit.Kakeravet {
		t.Fatalf("kakeravet misclassification: %+v", vetEdit)
	}

	tlaEdit := ClassifyPlan(PlanConfig{
		DiffBase:     "HEAD",
		ChangedFiles: []string{"docs/tla/DualActor.tla"},
		Preflight: &tlaaudit.PreflightReport{
			HighestTier:      "spec",
			ImpactedModules:  []tlaaudit.ModuleImpact{{Module: "DualActor", Tier: "spec"}},
			RequiredCommands: []string{"go run ./scripts/ci/verify.go --stage=tla --tla-module=DualActor"},
		},
	})
	if tlaEdit.DocsOnly || !tlaEdit.TLA || tlaEdit.TLAPreflightTier != "spec" || !slices.Equal(tlaEdit.TLAImpactedModules, []string{"DualActor"}) {
		t.Fatalf("tla misclassification: %+v", tlaEdit)
	}
	if !slices.Contains(tlaEdit.RecommendedCommands, "go run ./scripts/ci/verify.go --stage=tla --tla-module=DualActor") {
		t.Fatalf("tla commands missing preflight recommendation: %v", tlaEdit.RecommendedCommands)
	}

	leanEdit := ClassifyPlan(PlanConfig{DiffBase: "HEAD", ChangedFiles: []string{"specs/lean/PathAlgSanitize.lean"}})
	if leanEdit.DocsOnly || !leanEdit.Lean || leanEdit.Code || !slices.Contains(leanEdit.RecommendedCommands, "go run ./scripts/ci/verify.go --stage=lean") {
		t.Fatalf("lean spec misclassification: %+v", leanEdit)
	}

	winEdit := ClassifyPlan(PlanConfig{DiffBase: "HEAD", ChangedFiles: []string{"core/osfs/fs_windows.go"}})
	if !winEdit.CrossPlatform || !winEdit.Core || !winEdit.Code || winEdit.Draft {
		t.Fatalf("windows file misclassification: %+v", winEdit)
	}

	winDraft := ClassifyPlan(PlanConfig{DiffBase: "HEAD", ChangedFiles: []string{"core/osfs/fs_windows.go"}, Draft: true})
	if winDraft.CrossPlatform || !winDraft.Draft || !winDraft.Core || !winDraft.Code {
		t.Fatalf("draft windows misclassification: %+v", winDraft)
	}
}

func TestClassifyPlan_LeanDomainsAndSpecs(t *testing.T) {
	domainCases := []struct {
		file      string
		wantCore  bool
		wantCross bool
	}{
		{"core/domain/interval/set.go", true, false},
		{"core/domain/pathalg/sanitize.go", true, true},
		{"core/domain/option/resolve.go", true, false},
		{"core/domain/option/selection.go", true, false},
		{"core/domain/algebraic/firstwins.go", true, false},
		{"core/domain/fsm/transition.go", true, false},
		{"core/domain/task/torrent_files.go", true, false},
		{"core/domain/task/metalink.go", true, false},
		{"core/internal/scheduler/finalizer.go", true, false},
		{"core/internal/rangesteal/mirror.go", true, false},
		{"core/internal/rangesteal/worker.go", true, false},
		{"internal/host/engine/bt/layout.go", false, false},
		{"internal/host/engine/extproto/recursive.go", false, false},
		{"internal/host/engine/hls/tracks.go", false, false},
		{"internal/host/engine/dash/tracks.go", false, false},
		{"internal/host/engine/http/fetch.go", false, false},
	}
	for _, tc := range domainCases {
		got := ClassifyPlan(PlanConfig{DiffBase: "HEAD", ChangedFiles: []string{tc.file}})
		if got.DocsOnly || !got.Code || got.Core != tc.wantCore || !got.Lean || !got.E2E || got.CrossPlatform != tc.wantCross {
			t.Fatalf("%s misclassification: %+v", tc.file, got)
		}
		if !slices.Contains(got.RecommendedCommands, "go run ./scripts/ci/verify.go --stage=lean") {
			t.Fatalf("%s missing lean command: %v", tc.file, got.RecommendedCommands)
		}
	}
	for _, spec := range []string{
		"specs/lean/IntervalAlgebra.lean",
		"specs/lean/OptionResolve.lean",
		"specs/lean/PathAlgConflict.lean",
		"specs/lean/PathAlgMultiFile.lean",
		"specs/lean/PathAlgSanitize.lean",
		"specs/lean/RangeStealMirror.lean",
		"specs/lean/RangeStealSlice.lean",
		"specs/lean/TaskFSM.lean",
	} {
		got := ClassifyPlan(PlanConfig{DiffBase: "HEAD", ChangedFiles: []string{spec}})
		if got.DocsOnly || !got.Lean || got.Code || !slices.Contains(got.RecommendedCommands, "go run ./scripts/ci/verify.go --stage=lean") {
			t.Fatalf("%s misclassification: %+v", spec, got)
		}
	}
}

func TestClassifyPlan_FallbackOmitsInvalidDiffBase(t *testing.T) {
	fb := ClassifyPlan(PlanConfig{DiffBase: "0000000000000000000000000000000000000000", Fallback: true})
	if !fb.Fallback || fb.DocsOnly || !fb.Code || !fb.Core || !fb.Kakeravet || !fb.TLA || !fb.Lean || !fb.CrossPlatform || !fb.E2E || !fb.Release {
		t.Fatalf("fallback misclassification: %+v", fb)
	}
	for _, cmd := range fb.RecommendedCommands {
		if strings.Contains(cmd, "--diff-base=") {
			t.Errorf("fallback must not emit --diff-base= with invalid ref: %q", cmd)
		}
		if strings.Contains(cmd, "GOWORK=off") || strings.Contains(cmd, "--stage=fuzz") || strings.Contains(cmd, "--stage=bench") {
			t.Errorf("forbidden or unimplemented command emitted: %q", cmd)
		}
	}
	if !slices.Contains(fb.RecommendedCommands, "go run ./scripts/ci/verify.go --stage=gate --strict") {
		t.Errorf("fallback missing plain --stage=gate --strict command: %v", fb.RecommendedCommands)
	}
}

func TestPlanJSONAndPlatformPatterns(t *testing.T) {
	res := ClassifyPlan(PlanConfig{DiffBase: "HEAD", ChangedFiles: []string{"cmd/kakera/process_e2e_unix_test.go"}})
	if !res.CrossPlatform {
		t.Fatal("expected _unix_test.go to set cross_platform=true")
	}
	var buf bytes.Buffer
	if err := WritePlanJSON(&buf, res); err != nil {
		t.Fatalf("WritePlanJSON: %v", err)
	}
	var parsed PlanResult
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal plan json: %v", err)
	}
	if !parsed.CrossPlatform || parsed.TLAPreflightTier != "none" || parsed.TLAImpactedModules == nil {
		t.Fatalf("unexpected decoded plan: %+v", parsed)
	}
	if !strings.Contains(FormatPlanText(parsed), "cross_platform=true") {
		t.Errorf("FormatPlanText missing cross_platform=true: %s", FormatPlanText(parsed))
	}
}
