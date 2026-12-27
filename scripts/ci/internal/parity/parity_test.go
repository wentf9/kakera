package parity_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wentf9/kakera/scripts/ci/internal/parity"
)

func testStages() []string {
	return []string{"kakeravet", "core", "root", "e2e", "cross", "dst", "gate", "tla", "mutate", "hygiene", "all"}
}

func testFlags() []string {
	return []string{
		"stage", "layer", "profile", "pkg", "cross-os", "verbose", "skip-lint", "gowork-off",
		"strict", "diff-base", "allow-multi-module", "allow-large-change",
		"tla-module", "sany-only", "normative-only", "bugs-only", "self-test", "dst-seeds",
	}
}

func testLayers() []string   { return []string{"L0", "L1", "L2", "L3", "L4", "L5"} }
func testProfiles() []string { return []string{"quick", "pr", "ci", "full", "release"} }

func writeFixtureFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func createCleanFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	makefile := strings.Join([]string{
		"VERIFY_CMD := go run ./scripts/ci/verify.go",
		".PHONY: verify verify-kakeravet verify-core verify-root verify-e2e verify-cross verify-dst verify-gate verify-gate-strict verify-tla verify-mutate verify-hygiene ci",
		"verify:",
		"\t$(VERIFY_CMD) --stage=all",
		"verify-kakeravet:",
		"\t$(VERIFY_CMD) --stage=kakeravet",
		"verify-core:",
		"\t$(VERIFY_CMD) --stage=core",
		"verify-root:",
		"\t$(VERIFY_CMD) --stage=root",
		"verify-e2e:",
		"\t$(VERIFY_CMD) --stage=e2e",
		"verify-cross:",
		"\t$(VERIFY_CMD) --stage=cross",
		"verify-dst:",
		"\t$(VERIFY_CMD) --stage=dst --dst-seeds=10000",
		"verify-gate:",
		"\t$(VERIFY_CMD) --stage=gate",
		"verify-gate-strict:",
		"\t$(VERIFY_CMD) --stage=gate --strict",
		"verify-tla:",
		"\t$(VERIFY_CMD) --stage=tla --tla-module=all",
		"verify-mutate:",
		"\t$(VERIFY_CMD) --stage=mutate --tla-module=all",
		"verify-hygiene:",
		"\t$(VERIFY_CMD) --stage=hygiene",
		"ci: self-test verify-hygiene verify verify-gate-strict verify-e2e verify-cross",
		"help:",
		"\t@echo \"  verify          Run all\"",
		"\t@echo \"  verify-kakeravet  Run kakeravet\"",
		"\t@echo \"  verify-core     Run core\"",
		"\t@echo \"  verify-root     Run root\"",
		"\t@echo \"  verify-e2e      Run e2e\"",
		"\t@echo \"  verify-cross    Run cross\"",
		"\t@echo \"  verify-dst      Run dst\"",
		"\t@echo \"  verify-gate     Run gate\"",
		"\t@echo \"  verify-tla      Run tla\"",
		"\t@echo \"  verify-mutate   Run mutate\"",
		"\t@echo \"  verify-hygiene  Run hygiene\"",
	}, "\n") + "\n"

	docCmds := strings.Join([]string{
		"```sh",
		"go run ./scripts/ci/verify.go --self-test",
		"go run ./scripts/ci/verify.go --stage=hygiene",
		"go run ./scripts/ci/verify.go --stage=all",
		"go run ./scripts/ci/verify.go --stage=gate --strict --diff-base=HEAD",
		"```",
	}, "\n") + "\n"

	writeFixtureFile(t, root, "Makefile", makefile)
	writeFixtureFile(t, root, "AGENTS.md", "# Agents\n\n"+docCmds)
	writeFixtureFile(t, root, "docs/ROADMAP.md", "# Roadmap\n\n"+docCmds)
	writeFixtureFile(t, root, "docs/development/formal-abstraction-layering.md", "# Layering\n\n"+docCmds)
	writeFixtureFile(t, root, "scripts/release/package.go", "package main\nconst maxReleaseBinaryBytes = 35 << 20\n")
	writeFixtureFile(t, root, "cmd/kakera/process_e2e_test.go", "package main\nfunc f() { const maxBinarySizeMiB float64 = 35.0; _ = maxBinarySizeMiB }\n")
	return root
}

func TestCheckCleanFixturePasses(t *testing.T) {
	root := createCleanFixture(t)
	err := parity.Check(parity.Config{
		RepoRoot:      root,
		ValidStages:   testStages(),
		ValidLayers:   testLayers(),
		ValidProfiles: testProfiles(),
		ValidFlags:    testFlags(),
	})
	if err != nil {
		t.Fatalf("expected clean fixture to pass, got: %v", err)
	}
}

func TestCheckRejectsInvalidLayerAndProfileSelectors(t *testing.T) {
	root := createCleanFixture(t)
	writeFixtureFile(t, root, "AGENTS.md", "# Agents\n\n```sh\ngo run ./scripts/ci/verify.go --layer=L9\n```\n")
	writeFixtureFile(t, root, "docs/ROADMAP.md", "# Roadmap\n\n```sh\ngo run ./scripts/ci/verify.go --layer=L9\n```\n")
	err := parity.Check(parity.Config{
		RepoRoot:      root,
		ValidStages:   testStages(),
		ValidLayers:   testLayers(),
		ValidProfiles: testProfiles(),
		ValidFlags:    testFlags(),
	})
	if err == nil || !strings.Contains(err.Error(), `unknown verify.go --layer="L9"`) {
		t.Fatalf("expected invalid layer error, got: %v", err)
	}

	root2 := createCleanFixture(t)
	writeFixtureFile(t, root2, "docs/development/formal-abstraction-layering.md", "# Layering\n\n```sh\ngo run ./scripts/ci/verify.go --profile=bogus\n```\n")
	err2 := parity.Check(parity.Config{
		RepoRoot:      root2,
		ValidStages:   testStages(),
		ValidLayers:   testLayers(),
		ValidProfiles: testProfiles(),
		ValidFlags:    testFlags(),
	})
	if err2 == nil || !strings.Contains(err2.Error(), `unknown verify.go --profile="bogus"`) {
		t.Fatalf("expected invalid profile error, got: %v", err2)
	}
}

func TestCheckRejectsTamperedBinarySizeCeiling(t *testing.T) {
	root := createCleanFixture(t)
	writeFixtureFile(t, root, "cmd/kakera/process_e2e_test.go", "package main\nfunc f() { const maxBinarySizeMiB float64 = 36.0; _ = maxBinarySizeMiB }\n")
	err := parity.Check(parity.Config{
		RepoRoot:    root,
		ValidStages: testStages(),
		ValidFlags:  testFlags(),
	})
	if err == nil || !strings.Contains(err.Error(), "binary-ceiling") {
		t.Fatalf("expected binary-ceiling mismatch error, got: %v", err)
	}
}

func TestCheckRejectsBogusStageInAgentsDoc(t *testing.T) {
	root := createCleanFixture(t)
	writeFixtureFile(t, root, "AGENTS.md", "# Agents\n\n```sh\ngo run ./scripts/ci/verify.go --stage=bogus\n```\n")
	err := parity.Check(parity.Config{
		RepoRoot:    root,
		ValidStages: testStages(),
		ValidFlags:  testFlags(),
	})
	if err == nil || !strings.Contains(err.Error(), `unknown verify.go --stage="bogus"`) {
		t.Fatalf("expected bogus stage error, got: %v", err)
	}
}

func TestCheckRejectsUnknownFlagInLayeringDoc(t *testing.T) {
	root := createCleanFixture(t)
	writeFixtureFile(t, root, "docs/development/formal-abstraction-layering.md", "# Layering\n\n```sh\ngo run ./scripts/ci/verify.go --stage=all --future-flag\n```\n")
	err := parity.Check(parity.Config{
		RepoRoot:    root,
		ValidStages: testStages(),
		ValidFlags:  testFlags(),
	})
	if err == nil || !strings.Contains(err.Error(), "unknown verify.go flag --future-flag") {
		t.Fatalf("expected unknown flag error, got: %v", err)
	}
}

func TestCheckRejectsAgentsVsRoadmapCommandDrift(t *testing.T) {
	root := createCleanFixture(t)
	writeFixtureFile(t, root, "docs/ROADMAP.md", "# Roadmap\n\n```sh\ngo run ./scripts/ci/verify.go --self-test\n```\n")
	err := parity.Check(parity.Config{
		RepoRoot:    root,
		ValidStages: testStages(),
		ValidFlags:  testFlags(),
	})
	if err == nil || !strings.Contains(err.Error(), "verification command blocks diverge") {
		t.Fatalf("expected AGENTS vs ROADMAP drift error, got: %v", err)
	}
}

func TestCheckRejectsMissingMakefileStageHelpAndNonStrictCI(t *testing.T) {
	cases := []struct {
		name    string
		replace [2]string
		wantSub string
	}{
		{
			name:    "missing help entry",
			replace: [2]string{"\t@echo \"  verify-hygiene  Run hygiene\"", ""},
			wantSub: "target verify-hygiene missing from help output",
		},
		{
			name:    "missing phony entry",
			replace: [2]string{" verify-hygiene", ""},
			wantSub: "target verify-hygiene missing from .PHONY",
		},
		{
			name:    "non-strict gate in ci",
			replace: [2]string{"verify verify-gate-strict", "verify verify-gate"},
			wantSub: "ci target must use verify-gate-strict",
		},
		{
			name:    "missing hygiene in ci",
			replace: [2]string{"self-test verify-hygiene verify", "self-test verify"},
			wantSub: "ci target must include verify-hygiene",
		},
		{
			name:    "unknown stage in Makefile",
			replace: [2]string{"--stage=hygiene", "--stage=nonexistent"},
			wantSub: `unknown verify.go --stage="nonexistent"`,
		},
		{
			name:    "wrong stage under verify-hygiene target",
			replace: [2]string{"verify-hygiene:\n\t$(VERIFY_CMD) --stage=hygiene", "verify-hygiene:\n\t$(VERIFY_CMD) --stage=core"},
			wantSub: "target verify-hygiene does not invoke --stage=hygiene",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := createCleanFixture(t)
			mfPath := filepath.Join(root, "Makefile")
			raw, err := os.ReadFile(mfPath)
			if err != nil {
				t.Fatalf("read Makefile: %v", err)
			}
			updated := strings.Replace(string(raw), tc.replace[0], tc.replace[1], 1)
			if err := os.WriteFile(mfPath, []byte(updated), 0o644); err != nil {
				t.Fatalf("write Makefile: %v", err)
			}
			checkErr := parity.Check(parity.Config{
				RepoRoot:    root,
				ValidStages: testStages(),
				ValidFlags:  testFlags(),
			})
			if checkErr == nil || !strings.Contains(checkErr.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantSub, checkErr)
			}
		})
	}
}

func TestCheckCIWorkflowParity_ValidAndInvalid(t *testing.T) {
	validCI := strings.Join([]string{
		"name: CI",
		"env:",
		"  GORACE: atexit_sleep_ms=0",
		"jobs:",
		"  detect:",
		"    runs-on: ubuntu-latest",
		"    steps:",
		"      - run: |",
		"          go run ./scripts/ci/verify.go --self-test",
		"          go run ./scripts/ci/verify.go --stage=hygiene && echo -n ok",
		"          go run ./scripts/ci/verify.go --stage=cross --cross-os=${{ matrix.goos }} --skip-lint",
		"          go run ./scripts/ci/verify.go --layer=L0 --profile=quick",
		"  lint:",
		"    runs-on: ubuntu-latest",
		"    steps:",
		"      - name: lint core",
		"        env:",
		"          GOWORK: off",
		"        run: golangci-lint run ./...",
	}, "\n") + "\n"

	root := createCleanFixture(t)
	writeFixtureFile(t, root, ".github/workflows/ci.yml", validCI)
	if err := parity.Check(parity.Config{
		RepoRoot:      root,
		ValidStages:   testStages(),
		ValidLayers:   testLayers(),
		ValidProfiles: testProfiles(),
		ValidFlags:    testFlags(),
	}); err != nil {
		t.Fatalf("expected valid ci.yml to pass, got: %v", err)
	}

	cases := []struct {
		name    string
		content string
		wantSub string
	}{
		{
			name:    "top-level GOWORK off",
			content: "name: CI\nenv:\n  GOWORK: off\njobs:\n  a:\n    steps:\n      - run: go run ./scripts/ci/verify.go --self-test\n",
			wantSub: "workflow/job-level GOWORK: off is forbidden",
		},
		{
			name:    "job-level GOWORK off",
			content: "name: CI\njobs:\n  a:\n    env:\n      GOWORK: \"off\"\n    steps:\n      - run: go run ./scripts/ci/verify.go --self-test\n",
			wantSub: "workflow/job-level GOWORK: off is forbidden",
		},
		{
			name:    "inline GOWORK=off on verify.go",
			content: "name: CI\njobs:\n  a:\n    steps:\n      - run: GOWORK=off go run ./scripts/ci/verify.go --stage=core\n",
			wantSub: "external GOWORK=off with verify.go is forbidden",
		},
		{
			name:    "unknown stage",
			content: "name: CI\njobs:\n  a:\n    steps:\n      - run: go run ./scripts/ci/verify.go --stage=bogus\n",
			wantSub: `unknown verify.go --stage="bogus"`,
		},
		{
			name:    "unknown layer",
			content: "name: CI\njobs:\n  a:\n    steps:\n      - run: go run ./scripts/ci/verify.go --layer=L9\n",
			wantSub: `unknown verify.go --layer="L9"`,
		},
		{
			name:    "unknown profile",
			content: "name: CI\njobs:\n  a:\n    steps:\n      - run: go run ./scripts/ci/verify.go --profile=nightly\n",
			wantSub: `unknown verify.go --profile="nightly"`,
		},
		{
			name:    "unknown flag",
			content: "name: CI\njobs:\n  a:\n    steps:\n      - run: go run ./scripts/ci/verify.go --stage=core --not-a-flag\n",
			wantSub: "unknown verify.go flag --not-a-flag",
		},
		{
			name:    "unknown stage inside command substitution",
			content: "name: CI\njobs:\n  a:\n    steps:\n      - run: out=\"$(go run ./scripts/ci/verify.go --stage=bogus)\"\n",
			wantSub: `unknown verify.go --stage="bogus"`,
		},
		{
			name:    "no verify.go invocation",
			content: "name: CI\njobs:\n  a:\n    steps:\n      - run: go test ./...\n",
			wantSub: "must invoke scripts/ci/verify.go at least once",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := createCleanFixture(t)
			writeFixtureFile(t, r, ".github/workflows/ci.yml", tc.content)
			err := parity.Check(parity.Config{
				RepoRoot:      r,
				ValidStages:   testStages(),
				ValidLayers:   testLayers(),
				ValidProfiles: testProfiles(),
				ValidFlags:    testFlags(),
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantSub, err)
			}
		})
	}
}

func TestCheckReleaseWorkflowParity_ValidAndInvalid(t *testing.T) {
	pkgWithTargets := strings.Join([]string{
		"package main",
		"const maxReleaseBinaryBytes = 35 << 20",
		"type target struct{ id string }",
		"var allTargets = []target{{id: \"linux-amd64\"}, {id: \"darwin-arm64\"}, {id: \"windows-amd64\"}}",
	}, "\n") + "\n"

	validRelease := strings.Join([]string{
		"name: Release",
		"permissions:",
		"  contents: read",
		"jobs:",
		"  build:",
		"    runs-on: ubuntu-latest",
		"    steps:",
		"      - run: |",
		"          go run ./scripts/ci/verify.go --stage=hygiene",
		"          go run ./scripts/ci/verify.go --stage=gate --strict",
		"          EXPECTED_ARCHIVE_COUNT=3",
	}, "\n") + "\n"

	root := createCleanFixture(t)
	writeFixtureFile(t, root, "scripts/release/package.go", pkgWithTargets)
	writeFixtureFile(t, root, ".github/workflows/release.yml", validRelease)
	if err := parity.Check(parity.Config{
		RepoRoot:      root,
		ValidStages:   testStages(),
		ValidLayers:   testLayers(),
		ValidProfiles: testProfiles(),
		ValidFlags:    testFlags(),
	}); err != nil {
		t.Fatalf("expected valid release.yml to pass, got: %v", err)
	}

	cases := []struct {
		name    string
		content string
		wantSub string
	}{
		{
			name:    "mismatched archive count",
			content: strings.ReplaceAll(validRelease, "EXPECTED_ARCHIVE_COUNT=3", "EXPECTED_ARCHIVE_COUNT=9"),
			wantSub: `EXPECTED_ARCHIVE_COUNT="9" != package.go allTargets count (3)`,
		},
		{
			name:    "missing archive count",
			content: strings.ReplaceAll(validRelease, "EXPECTED_ARCHIVE_COUNT=3", "echo ok"),
			wantSub: "missing EXPECTED_ARCHIVE_COUNT assertion matching package.go allTargets (3)",
		},
		{
			name:    "unknown verify flag",
			content: strings.ReplaceAll(validRelease, "--stage=hygiene", "--stage=hygiene --bogus-flag"),
			wantSub: "unknown verify.go flag --bogus-flag",
		},
		{
			name:    "global GOWORK off",
			content: "name: Release\nenv:\n  GOWORK: off\n" + validRelease,
			wantSub: "workflow/job-level GOWORK: off is forbidden",
		},
		{
			name:    "inline GOWORK=off",
			content: strings.ReplaceAll(validRelease, "go run ./scripts/ci/verify.go --stage=hygiene", "GOWORK=off go run ./scripts/ci/verify.go --stage=hygiene"),
			wantSub: "external GOWORK=off with verify.go is forbidden",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := createCleanFixture(t)
			writeFixtureFile(t, r, "scripts/release/package.go", pkgWithTargets)
			writeFixtureFile(t, r, ".github/workflows/release.yml", tc.content)
			err := parity.Check(parity.Config{
				RepoRoot:      r,
				ValidStages:   testStages(),
				ValidLayers:   testLayers(),
				ValidProfiles: testProfiles(),
				ValidFlags:    testFlags(),
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantSub, err)
			}
		})
	}
}
