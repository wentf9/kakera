//go:build ignore

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/scripts/ci/internal/parity"
	"github.com/wentf9/kakera/scripts/ci/internal/tlaaudit"
	"github.com/wentf9/kakera/scripts/ci/internal/verifykit"
)

const (
	rootModulePath      = "github.com/wentf9/kakera"
	coreModulePath      = "github.com/wentf9/kakera/core"
	kakeravetModulePath = "github.com/wentf9/kakera/tools/kakeravet"
	vettoolBinaryName   = "kakeravet"
	defaultCrossOS      = "linux,darwin,windows,freebsd"
	defaultDSTSeeds     = "10000"
	defaultDSTTimeout   = "25m"
	defaultFuzzTime     = "3s"
	dstSeedsEnvKey      = "KAKERA_DST_SEEDS"

	e2eBinEnvKey        = "E2E_TEST_KAKERA_BIN"
	e2eCompatBinEnvKey  = "KAKERA_E2E_KAKERA_BIN"
	requireChromeEnvKey = "KAKERA_REQUIRE_CHROME"
	requireNodeEnvKey   = "KAKERA_REQUIRE_NODE"
	e2eBuildLDFlags     = "-s -w -X main.buildVersion=e2e-test -X main.buildCommit=e2e -X main.buildTime=2026-12-13"
)

var (
	replaceDirectiveRE = regexp.MustCompile(`(?m)^\s*replace(?:\s|\()`)
	golangciLintArgs   = []string{"run", "--max-issues-per-linter=0", "--max-same-issues=0", "./..."}
)

type options struct {
	stage, pkg, dstSeeds, diffBase, tlaModule       string
	crossOS                                         []string
	verbose, skipLint, goworkOff, strict, test      bool
	allowMultiModule, allowLargeChange, tlaSanyOnly bool
	tlaNormativeOnly, tlaBugsOnly                   bool

	evidenceDir, tlaJar, changedFiles, fuzzTime, layer, profile string
	jsonOut, keepGoing, plan, draft, stageExplicit              bool
	requireChrome, requireNode, requireTLC, requireLean         bool
}

type verifyRunner struct {
	repoRoot     string
	opts         options
	vettoolBuilt bool
	out          io.Writer

	rec *verifykit.Recorder
}

func (r *verifyRunner) logOut() io.Writer {
	if r.out != nil {
		return r.out
	}
	return os.Stdout
}

func (r *verifyRunner) logf(format string, args ...any) {
	fmt.Fprintf(r.logOut(), format, args...)
}

func (r *verifyRunner) extraTestEnv() []string {
	var extra []string
	if r.opts.requireChrome {
		extra = append(extra, requireChromeEnvKey+"=1")
	}
	if r.opts.requireNode {
		extra = append(extra, requireNodeEnvKey+"=1")
	}
	return extra
}

type cmdStep struct {
	name string
	args []string
	env  []string

	label, layer string
	evidence     verifykit.EvidenceMode
}

func main() {
	if err := runMain(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "[verify] ERROR: %v\n", err)
		os.Exit(1)
	}
}

func runMain(args []string) (retErr error) {
	opts, err := parseOptions(args)
	if err != nil {
		return err
	}
	if opts.plan {
		return runPlanMode(opts)
	}
	logOut, sel := io.Writer(os.Stdout), "stage="+opts.stage
	if opts.jsonOut {
		logOut = os.Stderr
	}
	if opts.test {
		sel = "self-test"
	} else if opts.layer != "" {
		sel = "layer=" + opts.layer
	} else if opts.profile != "" {
		sel = "profile=" + opts.profile
	}
	rec := verifykit.NewRecorder(sel, opts.evidenceDir)
	defer func() { retErr = rec.Finalize(retErr, opts.jsonOut, os.Stdout) }()
	wd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	repoRoot, err := filepath.Abs(wd)
	if err != nil {
		return fmt.Errorf("resolve absolute repo root: %w", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		return errors.New("verify.go must be run from the repository root (go.mod not found)")
	}
	if err := runSelfCheck(repoRoot, logOut, rec); err != nil {
		return err
	}
	if err := checkNoReplaceDirectives(repoRoot); err != nil {
		return err
	}
	if err := checkModuleConventions(repoRoot); err != nil {
		return err
	}
	if opts.test {
		if err := runInternalSelfTest(); err != nil {
			return err
		}
		if err := runRepoParityCheck(repoRoot); err != nil {
			return err
		}
		_ = rec.RecordStep("self-test", "L2", verifykit.StatusPass, 0, "", nil)
		if !opts.jsonOut {
			fmt.Println("[verify] self-test PASS")
		}
		return nil
	}
	return (&verifyRunner{repoRoot: repoRoot, opts: opts, out: logOut, rec: rec}).execute()
}

func parseOptions(args []string) (options, error) {
	return parseOptionsWithEnv(args, os.Getenv)
}

func validStages() []string {
	return []string{"kakeravet", "core", "root", "e2e", "cross", "dst", "gate", "tla", "mutate", "hygiene", "lean", "fuzz", "bench", "all"}
}

func validLayers() []string {
	return []string{"L0", "L1", "L2", "L3", "L4", "L5"}
}

func validProfiles() []string {
	return []string{"quick", "pr", "ci", "full", "release"}
}

func bindOptionsFlags(fs *flag.FlagSet, opts *options, crossOSRaw *string, getenv func(string) string) {
	fs.StringVar(&opts.stage, "stage", "all", "verification stage: all|kakeravet|core|root|e2e|cross|dst|gate|tla|mutate|hygiene|lean|fuzz|bench")
	fs.StringVar(&opts.layer, "layer", "", "verification layer (mutually exclusive with --stage/--profile): L0|L1|L2|L3|L4|L5")
	fs.StringVar(&opts.profile, "profile", "", "verification profile (mutually exclusive with --stage/--layer): quick|pr|ci|full|release")
	fs.StringVar(&opts.pkg, "pkg", "./...", "package pattern for core/root/e2e/dst go test")
	fs.StringVar(crossOSRaw, "cross-os", defaultCrossOS, "comma-separated target GOOS list for --stage=cross: linux|darwin|windows|freebsd")
	fs.BoolVar(&opts.verbose, "verbose", false, "pass -v to go test")
	fs.BoolVar(&opts.skipLint, "skip-lint", false, "skip golangci-lint steps")
	fs.BoolVar(&opts.goworkOff, "gowork-off", false, "force GOWORK=off for root module stages (release gate)")
	fs.BoolVar(&opts.strict, "strict", false, "fail on open defects, boundary gaps, or drift entries in --stage=gate")
	fs.StringVar(&opts.diffBase, "diff-base", "", "optional git diff base/range for change-budget check in --stage=gate")
	fs.BoolVar(&opts.allowMultiModule, "allow-multi-module", false, "override max_modules_per_change in --stage=gate --diff-base")
	fs.BoolVar(&opts.allowLargeChange, "allow-large-change", false, "override max_non_test_lines_per_change in --stage=gate --diff-base")
	fs.StringVar(&opts.tlaModule, "tla-module", "all", "module name or 'all' for --stage=tla|mutate")
	fs.BoolVar(&opts.tlaSanyOnly, "sany-only", false, "run SANY only for --stage=tla")
	fs.BoolVar(&opts.tlaNormativeOnly, "normative-only", false, "run SANY + normative configs only for --stage=tla")
	fs.BoolVar(&opts.tlaBugsOnly, "bugs-only", false, "run bug reproduction configs only for --stage=tla")
	fs.BoolVar(&opts.test, "self-test", false, "run pre-flight checks and internal invariant self-tests only")
	fs.StringVar(&opts.dstSeeds, "dst-seeds", strings.TrimSpace(getenv(dstSeedsEnvKey)), "seed count exported via "+dstSeedsEnvKey+" for --stage=dst")
	fs.BoolVar(&opts.jsonOut, "json", false, "emit structured JSON verification report to stdout")
	fs.BoolVar(&opts.keepGoing, "keep-going", false, "continue running remaining steps after a failure and report all errors")
	fs.StringVar(&opts.evidenceDir, "evidence-dir", "", "optional directory to persist per-step raw logs and summary.json")
	fs.BoolVar(&opts.requireChrome, "require-chrome", false, "export "+requireChromeEnvKey+"=1 so Chrome browser E2E fails if Chrome is missing")
	fs.BoolVar(&opts.requireNode, "require-node", false, "export "+requireNodeEnvKey+"=1 so Node JS runtime tests fail if node is missing")
	fs.BoolVar(&opts.requireTLC, "require-tlc", false, "fail instead of warning/skipping when tla2tools.jar is missing in --stage=tla|mutate")
	fs.BoolVar(&opts.requireLean, "require-lean", false, "fail instead of warning/skipping when lean binary is missing in --stage=lean")
	fs.StringVar(&opts.tlaJar, "tla-jar", "", "path to tla2tools.jar (overrides TLA_JAR, TLA2TOOLS_JAR, ~/.cache/tlaplus/tla2tools.jar)")
	fs.StringVar(&opts.fuzzTime, "fuzz-time", defaultFuzzTime, "per-target fuzz duration (e.g. 3s) for --stage=fuzz")
	fs.BoolVar(&opts.plan, "plan", false, "classify changed files and emit recommended checks without running stages")
	fs.BoolVar(&opts.draft, "draft", strings.EqualFold(strings.TrimSpace(getenv("PR_DRAFT")), "true"), "treat PR as draft in --plan (suppresses native multi-OS cross_platform)")
	fs.StringVar(&opts.changedFiles, "changed-files", "", "optional comma-separated repo-relative changed files for --plan")
}

func runPlanMode(opts options) error {
	wd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	repoRoot, err := filepath.Abs(wd)
	if err != nil {
		return fmt.Errorf("resolve absolute repo root: %w", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		return errors.New("verify.go must be run from the repository root (go.mod not found)")
	}
	diffBase := strings.TrimSpace(opts.diffBase)
	if diffBase == "" {
		diffBase = "HEAD"
	}
	files, fallback := verifykit.ResolveChangedFiles(verifykit.DiffOptions{
		DiffBase: diffBase, ChangedCSV: opts.changedFiles,
		EventName: os.Getenv("GITHUB_EVENT_NAME"), BeforeSHA: os.Getenv("GITHUB_BEFORE_SHA"),
		RunGit: verifykit.DefaultGitRunner(repoRoot),
	})
	var pf *tlaaudit.PreflightReport
	if !fallback && len(files) > 0 && pathExists(filepath.Join(repoRoot, "scripts", "ci", "gate.go")) && pathExists(filepath.Join(repoRoot, "docs", "tla", "manifest.json")) {
		raw, err := captureCmd(repoRoot, buildEnv(true), "go", "run", "./scripts/ci/gate.go", "preflight", "--diff-base="+diffBase, "--changed-files="+strings.Join(files, ","), "--json")
		if err != nil {
			return fmt.Errorf("run TLA+ preflight for --plan: %w", err)
		}
		var rep tlaaudit.PreflightReport
		if err := json.Unmarshal([]byte(raw), &rep); err != nil {
			return fmt.Errorf("decode gate preflight JSON: %w", err)
		}
		pf = &rep
	}
	plan := verifykit.ClassifyPlan(verifykit.PlanConfig{DiffBase: diffBase, ChangedFiles: files, Fallback: fallback, Draft: opts.draft, Preflight: pf})
	if opts.evidenceDir != "" {
		var buf bytes.Buffer
		if err := verifykit.WritePlanJSON(&buf, plan); err != nil {
			return err
		}
		if err := writeTestFile(filepath.Join(opts.evidenceDir, "plan.json"), buf.String()); err != nil {
			return err
		}
	}
	if opts.jsonOut {
		return verifykit.WritePlanJSON(os.Stdout, plan)
	}
	fmt.Print(verifykit.FormatPlanText(plan))
	return nil
}

func registeredFlags() []string {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	var opts options
	var crossOSRaw string
	bindOptionsFlags(fs, &opts, &crossOSRaw, func(string) string { return "" })
	var names []string
	fs.VisitAll(func(f *flag.Flag) {
		names = append(names, f.Name)
	})
	slices.Sort(names)
	return names
}

func parseOptionsWithEnv(args []string, getenv func(string) string) (options, error) {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	var opts options
	var crossOSRaw string
	bindOptionsFlags(fs, &opts, &crossOSRaw, getenv)
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	if fs.NArg() > 0 {
		return options{}, fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "stage" {
			opts.stageExplicit = true
		}
	})
	opts.layer = strings.TrimSpace(opts.layer)
	opts.profile = strings.TrimSpace(opts.profile)
	selectors := 0
	for _, set := range []bool{opts.stageExplicit, opts.layer != "", opts.profile != ""} {
		if set {
			selectors++
		}
	}
	if selectors > 1 {
		return options{}, errors.New("--stage, --layer, and --profile are mutually exclusive (specify at most one)")
	}
	if err := validateStage(opts.stage); err != nil {
		return options{}, err
	}
	if opts.layer != "" && !slices.Contains(validLayers(), opts.layer) {
		return options{}, fmt.Errorf("unknown --layer=%q (valid: %s)", opts.layer, strings.Join(validLayers(), "|"))
	}
	if opts.profile != "" && !slices.Contains(validProfiles(), opts.profile) {
		return options{}, fmt.Errorf("unknown --profile=%q (valid: %s)", opts.profile, strings.Join(validProfiles(), "|"))
	}
	crossOS, err := parseCrossOS(crossOSRaw)
	if err != nil {
		return options{}, err
	}
	opts.crossOS = crossOS
	opts.pkg = strings.TrimSpace(opts.pkg)
	if opts.pkg == "" {
		opts.pkg = "./..."
	}
	opts.dstSeeds = strings.TrimSpace(opts.dstSeeds)
	if opts.dstSeeds == "" {
		opts.dstSeeds = defaultDSTSeeds
	}
	n, err := strconv.Atoi(opts.dstSeeds)
	if err != nil || n <= 0 {
		return options{}, fmt.Errorf("invalid --dst-seeds=%q (must be a positive integer)", opts.dstSeeds)
	}
	opts.fuzzTime = strings.TrimSpace(opts.fuzzTime)
	if opts.fuzzTime == "" {
		opts.fuzzTime = defaultFuzzTime
	}
	if d, dErr := time.ParseDuration(opts.fuzzTime); dErr != nil || d <= 0 {
		return options{}, fmt.Errorf("invalid --fuzz-time=%q (must be a positive duration like 3s)", opts.fuzzTime)
	}
	return opts, nil
}

func validateStage(stage string) error {
	valid := validStages()
	if !slices.Contains(valid, stage) {
		return fmt.Errorf("unknown --stage=%q (valid: %s)", stage, strings.Join(valid, "|"))
	}
	return nil
}

func parseCrossOS(raw string) ([]string, error) {
	allowed := []string{"linux", "darwin", "windows", "freebsd"}
	var targets []string
	for part := range strings.SplitSeq(raw, ",") {
		goos := strings.TrimSpace(part)
		if goos == "" {
			return nil, fmt.Errorf("invalid --cross-os=%q (empty entry; valid: %s)", raw, strings.Join(allowed, ","))
		}
		if !slices.Contains(allowed, goos) {
			return nil, fmt.Errorf("unknown --cross-os target %q (valid: %s)", goos, strings.Join(allowed, ","))
		}
		if !slices.Contains(targets, goos) {
			targets = append(targets, goos)
		}
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("--cross-os must not be empty (valid: %s)", strings.Join(allowed, ","))
	}
	return targets, nil
}

func selfCheckScripts(repoRoot string) (scripts []string, hasGate, hasPkg bool) {
	const verifyRel = "./scripts/ci/verify.go"
	const gateRel = "./scripts/ci/gate.go"
	const pkgRel = "./scripts/release/package.go"
	scripts = []string{verifyRel}
	hasGate = pathExists(filepath.Join(repoRoot, "scripts", "ci", "gate.go"))
	if hasGate {
		scripts = append(scripts, gateRel)
	}
	hasPkg = pathExists(filepath.Join(repoRoot, "scripts", "release", "package.go"))
	if hasPkg {
		scripts = append(scripts, pkgRel)
	}
	return scripts, hasGate, hasPkg
}

func collectInternalScriptGoFiles(repoRoot string) []string {
	internalDir := filepath.Join(repoRoot, "scripts", "ci", "internal")
	if !pathExists(internalDir) {
		return nil
	}
	var files []string
	_ = filepath.WalkDir(internalDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		if rel, relErr := filepath.Rel(repoRoot, p); relErr == nil {
			files = append(files, "./"+filepath.ToSlash(rel))
		}
		return nil
	})
	slices.Sort(files)
	return files
}

func runSelfCheck(repoRoot string, logOut io.Writer, rec *verifykit.Recorder) (retErr error) {
	const gateRel = "./scripts/ci/gate.go"
	const pkgRel = "./scripts/release/package.go"
	started := time.Now()
	var buf verifykit.SyncBuffer
	defer func() {
		if recErr := rec.RecordStep("self-check", "L2", verifykit.StatusOf(retErr), time.Since(started), buf.String(), retErr); recErr != nil && retErr == nil {
			retErr = recErr
		}
	}()
	scripts, hasGateScript, hasPkgScript := selfCheckScripts(repoRoot)
	internalFiles := collectInternalScriptGoFiles(repoRoot)
	gofmtTargets := append(slices.Clone(scripts), internalFiles...)
	fmt.Fprintf(logOut, "[verify] self-check: gofmt & go vet %s\n", strings.Join(scripts, " "))
	env := buildEnv(true)
	run := func(dir, name string, args ...string) error {
		return runCmdStream(dir, env, logOut, &buf, name, args...)
	}
	out, err := captureCmd(repoRoot, env, "gofmt", append([]string{"-l"}, gofmtTargets...)...)
	if err != nil {
		return fmt.Errorf("gofmt self-check failed: %w", err)
	}
	if s := strings.TrimSpace(out); s != "" {
		return fmt.Errorf("unformatted script(s): %s", s)
	}
	for _, scriptRel := range scripts {
		if err := run(repoRoot, "go", "vet", scriptRel); err != nil {
			return err
		}
	}
	if len(internalFiles) > 0 {
		if err := run(repoRoot, "go", "test", "-race", "-shuffle=on", "-count=1", "./scripts/ci/internal/..."); err != nil {
			return err
		}
	}
	if hasGateScript {
		if err := run(repoRoot, "go", "run", gateRel, "self-test"); err != nil {
			return err
		}
	}
	if hasPkgScript {
		if err := run(repoRoot, "go", "run", pkgRel, "self-test"); err != nil {
			return err
		}
	}
	return nil
}

func runRepoParityCheck(repoRoot string) error {
	return parity.Check(parity.Config{
		RepoRoot:      repoRoot,
		ValidStages:   validStages(),
		ValidLayers:   validLayers(),
		ValidProfiles: validProfiles(),
		ValidFlags:    registeredFlags(),
	})
}

func workspaceModuleFiles() []string {
	return []string{
		"go.work",
		"go.mod",
		filepath.Join("core", "go.mod"),
		filepath.Join("tools", "kakeravet", "go.mod"),
	}
}

func checkNoReplaceDirectives(repoRoot string) error {
	for _, rel := range workspaceModuleFiles() {
		data, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("required workspace file missing: %s", filepath.ToSlash(rel))
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", filepath.ToSlash(rel), err)
		}
		if hasReplaceDirective(data) {
			return fmt.Errorf("forbidden replace directive in %s (use go.work or tagged releases)", filepath.ToSlash(rel))
		}
	}
	return nil
}

func hasReplaceDirective(content []byte) bool {
	return replaceDirectiveRE.Match(content)
}

func checkModuleConventions(repoRoot string) error {
	expectedMod := map[string]string{
		"go.mod":                        rootModulePath,
		filepath.Join("core", "go.mod"): coreModulePath,
		filepath.Join("tools", "kakeravet", "go.mod"): kakeravetModulePath,
	}
	var wantGoVer, wantSource string
	for _, rel := range workspaceModuleFiles() {
		data, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("required workspace file missing: %s", filepath.ToSlash(rel))
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", filepath.ToSlash(rel), err)
		}
		modPath, goVer := parseGoFileHeader(string(data))
		if wantMod, ok := expectedMod[rel]; ok && modPath != wantMod {
			return fmt.Errorf("%s declares module %q, want %q", filepath.ToSlash(rel), modPath, wantMod)
		}
		if goVer == "" {
			return fmt.Errorf("%s is missing a go version directive", filepath.ToSlash(rel))
		}
		if wantGoVer == "" {
			wantGoVer, wantSource = goVer, filepath.ToSlash(rel)
		} else if goVer != wantGoVer {
			return fmt.Errorf("%s declares go %q, expected %q (aligned with %s)", filepath.ToSlash(rel), goVer, wantGoVer, wantSource)
		}
	}
	if err := checkGoWorkUseList(repoRoot); err != nil {
		return err
	}
	return checkCoreDirectRequires(repoRoot)
}

func checkGoWorkUseList(repoRoot string) error {
	data, err := os.ReadFile(filepath.Join(repoRoot, "go.work"))
	if err != nil {
		return fmt.Errorf("read go.work: %w", err)
	}
	got := parseGoWorkUses(string(data))
	want := []string{".", "./core", "./tools/kakeravet"}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		return fmt.Errorf("go.work use list = %v, want exact %v", got, want)
	}
	return nil
}

func parseGoWorkUses(content string) []string {
	var uses []string
	inUseBlock := false
	for line := range strings.SplitSeq(content, "\n") {
		code, _, _ := strings.Cut(line, "//")
		trimmed := strings.TrimSpace(code)
		if trimmed == "" {
			continue
		}
		if inUseBlock {
			if trimmed == ")" {
				inUseBlock = false
				continue
			}
			fields := strings.Fields(trimmed)
			if len(fields) == 1 {
				uses = append(uses, strings.Trim(fields[0], "\""))
			}
			continue
		}
		if strings.HasPrefix(trimmed, "use ") {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "use"))
			if rest == "(" {
				inUseBlock = true
				continue
			}
			fields := strings.Fields(rest)
			if len(fields) == 1 {
				uses = append(uses, strings.Trim(fields[0], "\""))
			}
		} else if trimmed == "use(" || trimmed == "use (" {
			inUseBlock = true
		}
	}
	return uses
}

func checkCoreDirectRequires(repoRoot string) error {
	data, err := os.ReadFile(filepath.Join(repoRoot, "core", "go.mod"))
	if err != nil {
		return fmt.Errorf("read core/go.mod: %w", err)
	}
	allowed := []string{"go.uber.org/goleak", "golang.org/x/sys"}
	for _, mod := range parseDirectRequires(string(data)) {
		if !slices.Contains(allowed, mod) {
			return fmt.Errorf("core/go.mod declares unauthorized direct require %q (allowed: %v)", mod, allowed)
		}
	}
	return nil
}

func parseDirectRequires(content string) []string {
	var reqs []string
	inReqBlock := false
	for line := range strings.SplitSeq(content, "\n") {
		code, comment, hasComment := strings.Cut(line, "//")
		if hasComment && strings.EqualFold(strings.TrimSpace(comment), "indirect") {
			continue
		}
		trimmed := strings.TrimSpace(code)
		if trimmed == "" {
			continue
		}
		if inReqBlock {
			if trimmed == ")" {
				inReqBlock = false
				continue
			}
			fields := strings.Fields(trimmed)
			if len(fields) >= 2 {
				reqs = append(reqs, strings.Trim(fields[0], "\""))
			}
			continue
		}
		if strings.HasPrefix(trimmed, "require ") {
			rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "require"))
			if rest == "(" {
				inReqBlock = true
				continue
			}
			fields := strings.Fields(rest)
			if len(fields) >= 2 {
				reqs = append(reqs, strings.Trim(fields[0], "\""))
			}
		} else if trimmed == "require(" || trimmed == "require (" {
			inReqBlock = true
		}
	}
	return reqs
}

func parseGoFileHeader(content string) (modPath, goVer string) {
	for line := range strings.SplitSeq(content, "\n") {
		code, _, _ := strings.Cut(line, "//")
		fields := strings.Fields(code)
		if len(fields) != 2 {
			continue
		}
		if fields[0] == "module" && modPath == "" {
			modPath = strings.Trim(fields[1], "\"")
		}
		if fields[0] == "go" && goVer == "" {
			goVer = fields[1]
		}
	}
	return modPath, goVer
}

func (r *verifyRunner) execute() error {
	if r.opts.layer != "" {
		return r.executeLayer()
	}
	if r.opts.profile != "" {
		return r.executeProfile()
	}
	return r.executeStage()
}

func (r *verifyRunner) runChain(fns ...func() error) error {
	var firstErr error
	for _, fn := range fns {
		if err := fn(); err != nil {
			if !r.opts.keepGoing {
				return err
			}
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if recErr := r.rec.Err(); recErr != nil {
		return recErr
	}
	return firstErr
}

func (r *verifyRunner) withOpts(mod func(*options), fn func() error) error {
	orig := r.opts
	mod(&r.opts)
	err := fn()
	r.opts = orig
	return err
}

func (r *verifyRunner) executeLayer() error {
	switch r.opts.layer {
	case "L0":
		return r.runLeanStage()
	case "L1":
		fns := []func() error{func() error { return r.withOpts(func(o *options) { o.strict = true }, r.runGateStage) }}
		if r.opts.requireTLC {
			fns = append(fns,
				func() error { return r.runTLCStage("tla", false) },
				func() error { return r.runTLCStage("mutate", false) },
			)
		}
		return r.runChain(fns...)
	case "L2":
		return r.runL2Stage()
	case "L3":
		corePkg, rootPkg, err := resolveAllStagePkgs(r.repoRoot, r.opts.pkg)
		if err != nil {
			return err
		}
		var fns []func() error
		if corePkg != "" {
			fns = append(fns, func() error { return r.runCoreStage(corePkg) })
		}
		if rootPkg != "" {
			fns = append(fns, func() error { return r.runRootStage(rootPkg) })
		}
		return r.runChain(fns...)
	case "L4":
		return r.runDSTStage()
	case "L5":
		return r.runChain(func() error { return r.runE2EStage(r.opts.pkg, false) }, r.runCrossStage)
	default:
		return fmt.Errorf("unknown --layer=%q", r.opts.layer)
	}
}

func (r *verifyRunner) runL2Stage() error {
	r.logf("[verify] === Layer: L2 (hygiene + static kakeravet/vet/lint, no unit tests) ===\n")
	return r.runChain(
		r.runHygieneStage,
		func() error {
			kakeravetDir := filepath.Join(r.repoRoot, "tools", "kakeravet")
			if !hasGoFiles(kakeravetDir) {
				return nil
			}
			vettool, hasCmd, err := r.ensureVettool()
			if err != nil {
				return err
			}
			steps := []cmdStep{{name: "go", args: []string{"vet", "./..."}}}
			if hasCmd {
				steps = []cmdStep{{name: "go", args: []string{"vet", "-vettool=" + vettool, "./..."}}}
			}
			if !r.opts.skipLint {
				steps = append(steps, cmdStep{name: "golangci-lint", args: golangciLintArgs})
			}
			return r.runSteps(kakeravetDir, buildEnv(true), steps)
		},
		func() error {
			coreDir := filepath.Join(r.repoRoot, "core")
			if !hasGoFiles(coreDir) {
				return nil
			}
			vettool, _, err := r.ensureVettool()
			if err != nil {
				return err
			}
			return r.runSteps(coreDir, buildEnv(true), targetSteps(vettool, true, !r.opts.skipLint, nil, nil))
		},
		func() error {
			if !hasRootGoFiles(r.repoRoot) {
				return nil
			}
			if r.opts.goworkOff {
				if err := checkRootGoworkOffReady(r.repoRoot); err != nil {
					return err
				}
			}
			vettool, _, err := r.ensureVettool()
			if err != nil {
				return err
			}
			e2ePkgs, _ := resolveE2EStagePkgs(r.repoRoot, "./...")
			binTargets := rootBinaryTargets(r.repoRoot)
			return withTempDir("kakera-verify-l2-*", func(tmpDir string) error {
				steps := targetSteps(vettool, true, !r.opts.skipLint, e2ePkgs, binaryBuildSteps(tmpDir, runtime.GOOS, binTargets))
				return r.runSteps(r.repoRoot, buildEnv(r.opts.goworkOff), steps)
			})
		},
	)
}

func (r *verifyRunner) executeProfile() error {
	r.logf("[verify] === Profile: %s ===\n", r.opts.profile)
	strictGate := func(defaultDiff string) func() error {
		return func() error {
			return r.withOpts(func(o *options) {
				o.strict = true
				if o.diffBase == "" && defaultDiff != "" {
					o.diffBase = defaultDiff
				}
			}, r.runGateStage)
		}
	}
	runAll := func(reqNode, goworkOff bool) func() error {
		return func() error {
			return r.withOpts(func(o *options) {
				o.stage = "all"
				if reqNode {
					o.requireNode = true
				}
				if goworkOff {
					o.goworkOff = true
				}
			}, r.executeStage)
		}
	}
	runE2EDedup := func(reqChrome, reqNode, goworkOff bool) func() error {
		return func() error {
			return r.withOpts(func(o *options) {
				if reqChrome {
					o.requireChrome = true
				}
				if reqNode {
					o.requireNode = true
				}
				if goworkOff {
					o.goworkOff = true
				}
			}, func() error { return r.runE2EStage(r.opts.pkg, true) })
		}
	}
	switch r.opts.profile {
	case "quick":
		return r.runChain(r.runHygieneStage, strictGate("HEAD"), runAll(false, false))
	case "pr":
		return r.runChain(r.runHygieneStage, strictGate(""), runAll(false, false), r.runLeanStage, runE2EDedup(false, false, false))
	case "ci":
		return r.runChain(
			r.runHygieneStage, strictGate(""), runAll(true, false),
			func() error { return r.withOpts(func(o *options) { o.requireLean = true }, r.runLeanStage) },
			runE2EDedup(true, true, false), r.runCrossStage,
			func() error { return r.withOpts(func(o *options) { o.dstSeeds = "2000" }, r.runDSTStage) },
		)
	case "full":
		return r.runChain(
			r.runHygieneStage, strictGate(""), runAll(true, false),
			func() error { return r.withOpts(func(o *options) { o.requireLean = true }, r.runLeanStage) },
			runE2EDedup(true, true, false), r.runCrossStage,
			func() error { return r.withOpts(func(o *options) { o.dstSeeds = "10000" }, r.runDSTStage) },
			func() error {
				return r.withOpts(func(o *options) { o.requireTLC = true }, func() error { return r.runTLCStage("tla", false) })
			},
			func() error {
				return r.withOpts(func(o *options) { o.requireTLC = true }, func() error { return r.runTLCStage("mutate", false) })
			},
			r.runFuzzStage, r.runBenchStage,
		)
	case "release":
		if err := checkRootGoworkOffReady(r.repoRoot); err != nil {
			return err
		}
		return r.runChain(r.runHygieneStage, runAll(false, true), runE2EDedup(false, false, true))
	default:
		return fmt.Errorf("unknown --profile=%q", r.opts.profile)
	}
}

func (r *verifyRunner) executeStage() error {
	switch r.opts.stage {
	case "kakeravet":
		return r.runKakeravetStage()
	case "core":
		return r.runCoreStage(r.opts.pkg)
	case "root":
		return r.runRootStage(r.opts.pkg)
	case "e2e":
		return r.runE2EStage(r.opts.pkg, false)
	case "cross":
		return r.runCrossStage()
	case "dst":
		return r.runDSTStage()
	case "gate":
		return r.runGateStage()
	case "tla":
		return r.runTLAStage()
	case "mutate":
		return r.runMutateStage()
	case "hygiene":
		return r.runHygieneStage()
	case "lean":
		return r.runLeanStage()
	case "fuzz":
		return r.runFuzzStage()
	case "bench":
		return r.runBenchStage()
	case "all":
		if err := r.runKakeravetStage(); err != nil && !r.opts.keepGoing {
			return err
		}
		corePkg, rootPkg, err := resolveAllStagePkgs(r.repoRoot, r.opts.pkg)
		if err != nil {
			return err
		}
		if corePkg != "" {
			if err := r.runCoreStage(corePkg); err != nil && !r.opts.keepGoing {
				return err
			}
		}
		if rootPkg != "" {
			if err := r.runRootStage(rootPkg); err != nil && !r.opts.keepGoing {
				return err
			}
		}
		return r.rec.Err()
	default:
		return validateStage(r.opts.stage)
	}
}

func resolveAllStagePkgs(repoRoot, pkg string) (corePkg, rootPkg string, err error) {
	norm := strings.TrimSpace(filepath.ToSlash(pkg))
	if norm == "" || norm == "./..." || norm == "..." {
		return "./...", "./...", nil
	}
	if hasPathTraversal(norm) {
		return "", "", fmt.Errorf("--pkg=%q must not contain path traversal '..'", pkg)
	}
	norm = ensureRelativePkg(norm)
	if norm == "./core" || norm == "./core/..." || strings.HasPrefix(norm, "./core/") {
		sub := "." + strings.TrimPrefix(norm, "./core")
		if hasGoFiles(filepath.Join(repoRoot, "core", pkgDirRel(sub))) {
			return sub, "", nil
		}
		return "", "", fmt.Errorf("--pkg=%q targets core/ but no .go files were found there", pkg)
	}
	rel := pkgDirRel(norm)
	if hasGoFiles(filepath.Join(repoRoot, "core", rel)) {
		corePkg = norm
	}
	if hasRootGoFiles(repoRoot) && !isExcludedRootRel(rel) && hasGoFiles(filepath.Join(repoRoot, rel)) {
		rootPkg = norm
	}
	if corePkg == "" && rootPkg == "" {
		return "", "", fmt.Errorf("--stage=all with --pkg=%q matched no .go directories in core/ or root", pkg)
	}
	return corePkg, rootPkg, nil
}

func resolveE2EStagePkgs(repoRoot, pkg string) ([]string, error) {
	norm := strings.TrimSpace(filepath.ToSlash(pkg))
	if norm == "" || norm == "./..." || norm == "..." {
		var pkgs []string
		for _, candidate := range []string{"./cmd/kakera/...", "./test/..."} {
			if hasGoFiles(filepath.Join(repoRoot, pkgDirRel(candidate))) {
				pkgs = append(pkgs, candidate)
			}
		}
		return pkgs, nil
	}
	if hasPathTraversal(norm) {
		return nil, fmt.Errorf("--pkg=%q must not contain path traversal '..'", pkg)
	}
	norm = ensureRelativePkg(norm)
	rel := pkgDirRel(norm)
	if isExcludedRootRel(rel) || !hasGoFiles(filepath.Join(repoRoot, rel)) {
		return nil, fmt.Errorf("--stage=e2e with --pkg=%q matched no .go files in root module", pkg)
	}
	return []string{norm}, nil
}

func resolveDSTStagePkg(pkg string) (dstPkg string, explicit bool, err error) {
	norm := strings.TrimSpace(filepath.ToSlash(pkg))
	if norm == "" || norm == "./..." || norm == "..." {
		return "./internal/sim/...", false, nil
	}
	if hasPathTraversal(norm) {
		return "", false, fmt.Errorf("--pkg=%q must not contain path traversal '..'", pkg)
	}
	norm = ensureRelativePkg(norm)
	if norm == "./core" || norm == "./core/..." || strings.HasPrefix(norm, "./core/") {
		norm = "." + strings.TrimPrefix(norm, "./core")
	}
	return norm, true, nil
}

func hasPathTraversal(slashPkg string) bool {
	return slices.Contains(strings.Split(slashPkg, "/"), "..")
}

func ensureRelativePkg(norm string) string {
	if !strings.HasPrefix(norm, "./") && norm != "." {
		return "./" + strings.TrimPrefix(norm, "/")
	}
	return norm
}

func isExcludedRootRel(rel string) bool {
	if rel == "" {
		return false
	}
	first, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	switch first {
	case "scripts", "core", "tools", "bin", "dist", "docs", ".git", "testdata":
		return true
	default:
		return strings.HasPrefix(first, ".")
	}
}

func pkgDirRel(pkg string) string {
	if s := strings.TrimPrefix(strings.TrimSuffix(strings.TrimSuffix(pkg, "/..."), "..."), "./"); s != "." {
		return filepath.FromSlash(s)
	}
	return ""
}

func (r *verifyRunner) runKakeravetStage() error {
	kakeravetDir := filepath.Join(r.repoRoot, "tools", "kakeravet")
	if !hasGoFiles(kakeravetDir) {
		r.logf("[verify] skip kakeravet: tools/kakeravet has no .go files yet\n")
		return nil
	}
	hasCmd := hasGoFiles(filepath.Join(kakeravetDir, "cmd", "kakeravet"))
	r.logf("[verify] === Stage: kakeravet (GOWORK=off) ===\n")
	steps := []cmdStep{
		{name: "go", args: goTestArgs(r.opts.verbose, "./..."), label: "kakeravet:test", layer: "L2", evidence: verifykit.EvidenceTest},
	}
	if hasCmd {
		vettool := vettoolPath(r.repoRoot)
		if err := os.MkdirAll(filepath.Dir(vettool), 0o755); err != nil {
			return err
		}
		steps = append(steps,
			cmdStep{name: "go", args: []string{"build", "-o", vettool, "./cmd/kakeravet"}},
			cmdStep{name: "go", args: []string{"vet", "-vettool=" + vettool, "./..."}},
		)
	} else {
		r.logf("[verify] note: tools/kakeravet/cmd/kakeravet has no .go files yet; skipping bin/kakeravet build and self-vet\n")
		steps = append(steps, cmdStep{name: "go", args: []string{"vet", "./..."}})
	}
	if !r.opts.skipLint {
		steps = append(steps, cmdStep{name: "golangci-lint", args: golangciLintArgs})
	}
	if err := r.runSteps(kakeravetDir, buildEnv(true), steps); err != nil {
		return err
	}
	if hasCmd {
		r.vettoolBuilt = true
	}
	return nil
}

func (r *verifyRunner) ensureVettool() (string, bool, error) {
	kakeravetDir := filepath.Join(r.repoRoot, "tools", "kakeravet")
	if !hasGoFiles(filepath.Join(kakeravetDir, "cmd", "kakeravet")) {
		return "", false, nil
	}
	vettool := vettoolPath(r.repoRoot)
	if r.vettoolBuilt && pathExists(vettool) {
		return vettool, true, nil
	}
	if err := os.MkdirAll(filepath.Dir(vettool), 0o755); err != nil {
		return "", false, err
	}
	r.logf("[verify] building kakeravet -> %s\n", vettool)
	if err := r.execStep(kakeravetDir, buildEnv(true), cmdStep{name: "go", args: []string{"build", "-o", vettool, "./cmd/kakeravet"}, label: "kakeravet:build", layer: "L2"}); err != nil {
		return "", false, err
	}
	r.vettoolBuilt = true
	return vettool, true, nil
}

func (r *verifyRunner) runCoreStage(pkg string) error {
	dir := filepath.Join(r.repoRoot, "core")
	return r.runModuleStage(dir, "core (GOWORK=off)", pkg, true, hasGoFiles(dir), nil, "core/ has no .go files yet", nil)
}

func checkRootGoworkOffReady(repoRoot string) error {
	data, err := os.ReadFile(filepath.Join(repoRoot, "go.mod"))
	if err != nil {
		return fmt.Errorf("read go.mod: %w", err)
	}
	if !slices.Contains(parseDirectRequires(string(data)), coreModulePath) {
		return fmt.Errorf(
			"--gowork-off on root module requires %s in go.mod (pre-core/v1.0.0 workspace relies on go.work to resolve ./core; omit --gowork-off until core/vX.Y.Z is tagged and required in go.mod)",
			coreModulePath,
		)
	}
	return nil
}

func (r *verifyRunner) runRootStage(pkg string) error {
	hasRoot := hasRootGoFiles(r.repoRoot)
	if hasRoot && r.opts.goworkOff {
		if err := checkRootGoworkOffReady(r.repoRoot); err != nil {
			return err
		}
	}
	label := "root (go.work)"
	if r.opts.goworkOff {
		label = "root (GOWORK=off)"
	}
	binTargets := rootBinaryTargets(r.repoRoot)
	e2ePkgs, _ := resolveE2EStagePkgs(r.repoRoot, "./...")
	return r.runModuleStage(r.repoRoot, label, pkg, r.opts.goworkOff, hasRoot, e2ePkgs, "root module has no non-scripts .go files yet", binTargets)
}

func (r *verifyRunner) runModuleStage(modDir, label, pkg string, goworkOff, present bool, e2ePkgs []string, skipMsg string, binTargets []string) error {
	if !present {
		r.logf("[verify] skip: %s\n", skipMsg)
		return nil
	}
	vettool, _, err := r.ensureVettool()
	if err != nil {
		return err
	}
	r.logf("[verify] === Stage: %s, pkg=%s ===\n", label, pkg)
	return withTempDir("kakera-verify-bin-*", func(tmpDir string) error {
		steps := append(
			targetSteps(vettool, true, !r.opts.skipLint, e2ePkgs, binaryBuildSteps(tmpDir, runtime.GOOS, binTargets)),
			cmdStep{name: "go", args: goTestArgs(r.opts.verbose, pkg), env: r.extraTestEnv(), label: label + ":test", layer: "L3", evidence: verifykit.EvidenceTest},
		)
		return r.runSteps(modDir, buildEnv(goworkOff), steps)
	})
}

func e2eBinaryBuildStep(binPath string) cmdStep {
	return cmdStep{
		name: "go", args: []string{"build", "-trimpath", "-ldflags", e2eBuildLDFlags, "-o", binPath, "./cmd/kakera"},
		env: []string{"CGO_ENABLED=0"}, label: "e2e:build-kakera", layer: "L5",
	}
}

func shouldRunE2ELint(skipLint, dedupLint bool) bool {
	return !skipLint && !dedupLint
}

func (r *verifyRunner) runE2EStage(pkg string, dedupLint bool) error {
	if !hasRootGoFiles(r.repoRoot) {
		r.logf("[verify] skip e2e: root module has no non-scripts .go files yet\n")
		return nil
	}
	e2ePkgs, err := resolveE2EStagePkgs(r.repoRoot, pkg)
	if err != nil {
		return err
	}
	if len(e2ePkgs) == 0 {
		r.logf("[verify] skip e2e: no E2E packages found under ./cmd/kakera or ./test\n")
		return nil
	}
	if r.opts.goworkOff {
		if err := checkRootGoworkOffReady(r.repoRoot); err != nil {
			return err
		}
	}
	vettool, _, err := r.ensureVettool()
	if err != nil {
		return err
	}
	label := "e2e (go.work)"
	if r.opts.goworkOff {
		label = "e2e (GOWORK=off)"
	}
	r.logf("[verify] === Stage: %s, pkgs=%s ===\n", label, strings.Join(e2ePkgs, " "))
	tmpDir, err := os.MkdirTemp("", "kakera-verify-e2e-*")
	if err != nil {
		return fmt.Errorf("create temp e2e bin dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	baseEnv := buildEnv(r.opts.goworkOff)
	binPath := filepath.Join(tmpDir, exeName(runtime.GOOS, "kakera"))
	if err := r.execStep(r.repoRoot, overrideEnv(baseEnv, "CGO_ENABLED=0"), e2eBinaryBuildStep(binPath)); err != nil {
		return err
	}
	steps := make([]cmdStep, 0, 3)
	if vettool != "" {
		steps = append(steps, cmdStep{name: "go", args: append([]string{"vet", "-tags=e2e", "-vettool=" + vettool}, e2ePkgs...)})
	} else {
		steps = append(steps, cmdStep{name: "go", args: append([]string{"vet", "-tags=e2e"}, e2ePkgs...)})
	}
	if shouldRunE2ELint(r.opts.skipLint, dedupLint) {
		steps = append(steps, cmdStep{name: "golangci-lint", args: append([]string{"run", "--max-issues-per-linter=0", "--max-same-issues=0"}, e2ePkgs...)})
	}
	testEnv := append(r.extraTestEnv(), e2eBinEnvKey+"="+binPath, e2eCompatBinEnvKey+"="+binPath)
	steps = append(steps, cmdStep{name: "go", args: goTestWithTagsArgs(r.opts.verbose, "e2e", e2ePkgs...), env: testEnv, label: "e2e:test", layer: "L5", evidence: verifykit.EvidenceTest})
	return r.runSteps(r.repoRoot, baseEnv, steps)
}

func (r *verifyRunner) runDSTStage() error {
	coreDir := filepath.Join(r.repoRoot, "core")
	dstPkg, explicit, err := resolveDSTStagePkg(r.opts.pkg)
	if err != nil {
		return err
	}
	if !explicit && !hasGoFiles(coreDir) {
		r.logf("[verify] skip dst: core/ has no .go files yet\n")
		return nil
	}
	targetRel := pkgDirRel(dstPkg)
	targetDisplay := filepath.ToSlash(filepath.Join("core", targetRel))
	if !hasMatchingFiles(filepath.Join(coreDir, targetRel), "_test.go") {
		if explicit {
			return fmt.Errorf("--stage=dst with --pkg=%q matched no *_test.go files under %s", r.opts.pkg, targetDisplay)
		}
		r.logf("[verify] skip dst: %s has no *_test.go files yet\n", targetDisplay)
		return nil
	}
	env := buildEnv(true, dstSeedsEnvKey+"="+r.opts.dstSeeds)
	listOut, err := captureCmd(coreDir, env, "go", dstListArgs(dstPkg)...)
	if err != nil {
		return fmt.Errorf("list DST tests in %s: %w", dstPkg, err)
	}
	matched := parseListedDSTTests(listOut)
	if len(matched) == 0 {
		return fmt.Errorf("--stage=dst matched zero TestDST_* tests in %s (refusing silent false-green pass)", dstPkg)
	}
	r.logf("[verify] === Stage: dst (GOWORK=off, %s=%s, pkg=%s, tests=%d) ===\n", dstSeedsEnvKey, r.opts.dstSeeds, dstPkg, len(matched))
	return r.runSteps(coreDir, env, []cmdStep{
		{name: "go", args: dstTestArgs(r.opts.verbose, dstPkg), label: "dst:test", layer: "L4", evidence: verifykit.EvidenceTest},
	})
}

func (r *verifyRunner) hasGateManifest() bool {
	return pathExists(filepath.Join(r.repoRoot, "scripts", "ci", "gate.go")) &&
		pathExists(filepath.Join(r.repoRoot, "docs", "tla", "manifest.json"))
}

func (r *verifyRunner) ensureTLAJar(stage string) (string, bool, error) {
	jar := verifykit.ResolveTLAJar(r.opts.tlaJar, os.Getenv, os.UserHomeDir)
	if jar != "" && pathExists(jar) {
		return jar, true, nil
	}
	if r.opts.requireTLC {
		err := fmt.Errorf("tla2tools.jar not found at %q (--require-tlc is set; pass --tla-jar or set TLA_JAR/TLA2TOOLS_JAR)", jar)
		_ = r.rec.RecordStep(stage+":tlc", "L1", verifykit.StatusFail, 0, "", err)
		return "", false, err
	}
	msg := fmt.Sprintf("tla2tools.jar not found at %q; skipping %s (pass --require-tlc to fail)", jar, stage)
	r.logf("[verify] WARN: %s\n", msg)
	r.rec.AddWarning(msg)
	_ = r.rec.RecordStep(stage+":tlc", "L1", verifykit.StatusSkip, 0, msg+"\n", nil)
	return "", false, nil
}

func (r *verifyRunner) runGateStage() error {
	if !r.hasGateManifest() {
		r.logf("[verify] skip gate: scripts/ci/gate.go or docs/tla/manifest.json not present yet\n")
		return nil
	}
	r.logf("[verify] === Stage: gate (GOWORK=off, strict=%v) ===\n", r.opts.strict)
	args := []string{"run", "./scripts/ci/gate.go", "audit", "--check-hashes"}
	if r.opts.strict {
		args = append(args, "--strict")
	}
	if r.opts.diffBase != "" {
		args = append(args, "--diff-base="+r.opts.diffBase)
		if r.opts.allowMultiModule {
			args = append(args, "--allow-multi-module")
		}
		if r.opts.allowLargeChange {
			args = append(args, "--allow-large-change")
		}
	}
	return r.runSteps(r.repoRoot, buildEnv(true), []cmdStep{{name: "go", args: args, label: "gate:audit", layer: "L1"}})
}

func (r *verifyRunner) runTLCStage(stage string, runGate bool) error {
	if !r.hasGateManifest() {
		r.logf("[verify] skip %s: scripts/ci/gate.go or docs/tla/manifest.json not present yet\n", stage)
		return nil
	}
	if runGate {
		if err := r.runGateStage(); err != nil && !r.opts.keepGoing {
			return err
		}
	}
	jar, ok, err := r.ensureTLAJar(stage)
	if err != nil || !ok {
		return err
	}
	r.logf("[verify] === Stage: %s (module=%s) ===\n", stage, r.opts.tlaModule)
	args := []string{"run", "./scripts/ci/gate.go", stage, "--jar=" + jar, "--module=" + r.opts.tlaModule}
	if stage == "tla" {
		if r.opts.tlaSanyOnly {
			args = append(args, "--sany-only")
		}
		if r.opts.tlaNormativeOnly {
			args = append(args, "--normative-only")
		}
		if r.opts.tlaBugsOnly {
			args = append(args, "--bugs-only")
		}
	}
	return r.runSteps(r.repoRoot, buildEnv(true), []cmdStep{{name: "go", args: args, label: stage + ":run", layer: "L1"}})
}

func (r *verifyRunner) runTLAStage() error    { return r.runTLCStage("tla", true) }
func (r *verifyRunner) runMutateStage() error { return r.runTLCStage("mutate", true) }

func (r *verifyRunner) runHygieneStage() error {
	if !pathExists(filepath.Join(r.repoRoot, "Makefile")) && !hasRootGoFiles(r.repoRoot) && !hasGoFiles(filepath.Join(r.repoRoot, "core")) {
		r.logf("[verify] skip hygiene: repository files not populated yet\n")
		return nil
	}
	r.logf("[verify] === Stage: hygiene (GOWORK=off) ===\n")
	offEnv := buildEnv(true)
	for _, modDir := range []string{
		filepath.Join(r.repoRoot, "tools", "kakeravet"),
		filepath.Join(r.repoRoot, "core"),
		r.repoRoot,
	} {
		step := cmdStep{name: "go", args: []string{"mod", "verify"}, label: "hygiene:mod-verify:" + filepath.Base(modDir), layer: "L2"}
		if err := r.runSteps(modDir, offEnv, []cmdStep{step}); err != nil && !r.opts.keepGoing {
			return err
		}
	}
	started := time.Now()
	parityErr := runRepoParityCheck(r.repoRoot)
	_ = r.rec.RecordStep("hygiene:parity", "L2", verifykit.StatusOf(parityErr), time.Since(started), "", parityErr)
	if parityErr != nil && !r.opts.keepGoing {
		return parityErr
	}
	return r.rec.Err()
}

func (r *verifyRunner) runLeanStage() error {
	started := time.Now()
	res, err := verifykit.CheckLeanSpecs(r.repoRoot, r.opts.requireLean, exec.LookPath, os.UserHomeDir, verifykit.DefaultLeanRunner)
	if err != nil {
		_ = r.rec.RecordStep("lean:check", "L0", verifykit.StatusFail, time.Since(started), res.RawOutput, err)
		return err
	}
	if res.Skipped {
		if res.Warned {
			r.logf("[verify] WARN: %s\n", res.Message)
			r.rec.AddWarning(res.Message)
		} else {
			r.logf("[verify] skip lean: %s\n", res.Message)
		}
		return r.rec.RecordStep("lean:check", "L0", verifykit.StatusSkip, time.Since(started), res.Message+"\n", nil)
	}
	r.logf("[verify] === Stage: lean (files=%d) ===\n%s", len(res.Files), res.RawOutput)
	return r.rec.RecordStep("lean:check", "L0", verifykit.StatusPass, time.Since(started), res.RawOutput, nil)
}

type moduleTargetBatch struct {
	label   string
	dir     string
	env     []string
	targets []verifykit.ListedTarget
}

func (r *verifyRunner) discoverModuleTargets(stage, prefix string) ([]moduleTargetBatch, bool, error) {
	hasCore, hasRoot := hasGoFiles(filepath.Join(r.repoRoot, "core")), hasRootGoFiles(r.repoRoot)
	if !hasCore && !hasRoot {
		r.logf("[verify] skip %s: no Go modules populated yet\n", stage)
		return nil, true, nil
	}
	corePkg, rootPkg, err := resolveAllStagePkgs(r.repoRoot, r.opts.pkg)
	if err != nil {
		return nil, false, err
	}
	if rootPkg != "" && r.opts.goworkOff {
		if err := checkRootGoworkOffReady(r.repoRoot); err != nil {
			return nil, false, err
		}
	}
	var batches []moduleTargetBatch
	total := 0
	for _, mod := range []struct {
		label, dir, pkg string
		goworkOff       bool
	}{
		{"core", filepath.Join(r.repoRoot, "core"), corePkg, true},
		{"root", r.repoRoot, rootPkg, r.opts.goworkOff},
	} {
		if mod.pkg == "" || !hasGoFiles(mod.dir) {
			continue
		}
		env := buildEnv(mod.goworkOff)
		out, listErr := captureCmd(mod.dir, env, "go", "test", "-list", "^"+prefix, mod.pkg)
		if listErr != nil {
			return nil, false, fmt.Errorf("list %s* targets in %s (%s): %w", prefix, mod.label, mod.pkg, listErr)
		}
		targets := verifykit.ParseListedTargets(out, prefix)
		if len(targets) == 0 {
			r.logf("[verify] %s: %s has 0 %s* targets; skipping module\n", stage, mod.label, prefix)
			continue
		}
		total += len(targets)
		batches = append(batches, moduleTargetBatch{label: mod.label, dir: mod.dir, env: env, targets: targets})
	}
	if total == 0 {
		return nil, false, fmt.Errorf("--stage=%s matched zero %s* targets (refusing silent false-green pass)", stage, prefix)
	}
	return batches, false, nil
}

func (r *verifyRunner) runFuzzStage() error {
	batches, skipped, err := r.discoverModuleTargets("fuzz", "Fuzz")
	if err != nil || skipped {
		return err
	}
	for _, b := range batches {
		r.logf("[verify] === Stage: fuzz (%s, targets=%d, fuzztime=%s) ===\n", b.label, len(b.targets), r.opts.fuzzTime)
		steps := make([]cmdStep, 0, len(b.targets))
		for _, t := range b.targets {
			args := []string{"test"}
			if r.opts.verbose {
				args = append(args, "-v")
			}
			args = append(args, "-run=^$", "-fuzz=^"+t.Name+"$", "-fuzztime="+r.opts.fuzzTime, "-count=1", t.Pkg)
			steps = append(steps, cmdStep{name: "go", args: args, label: "fuzz:" + b.label + ":" + t.Name, layer: "L3", evidence: verifykit.EvidenceFuzz})
		}
		if err := r.runSteps(b.dir, b.env, steps); err != nil && !r.opts.keepGoing {
			return err
		}
	}
	return r.rec.Err()
}

func (r *verifyRunner) runBenchStage() error {
	batches, skipped, err := r.discoverModuleTargets("bench", "Benchmark")
	if err != nil || skipped {
		return err
	}
	for _, b := range batches {
		var pkgs []string
		for _, t := range b.targets {
			if !slices.Contains(pkgs, t.Pkg) {
				pkgs = append(pkgs, t.Pkg)
			}
		}
		r.logf("[verify] === Stage: bench (%s, targets=%d, pkgs=%d) ===\n", b.label, len(b.targets), len(pkgs))
		args := []string{"test"}
		if r.opts.verbose {
			args = append(args, "-v")
		}
		args = append(args, "-run=^$", "-bench=.", "-benchtime=1x", "-count=1")
		args = append(args, pkgs...)
		if err := r.runSteps(b.dir, b.env, []cmdStep{
			{name: "go", args: args, label: "bench:" + b.label, layer: "L3", evidence: verifykit.EvidenceBench},
		}); err != nil && !r.opts.keepGoing {
			return err
		}
	}
	return r.rec.Err()
}

func (r *verifyRunner) runCrossStage() error {
	kakeravetDir := filepath.Join(r.repoRoot, "tools", "kakeravet")
	coreDir := filepath.Join(r.repoRoot, "core")
	hasKakeravet := hasGoFiles(kakeravetDir)
	hasCore := hasGoFiles(coreDir)
	hasRoot := hasRootGoFiles(r.repoRoot)
	if !hasKakeravet && !hasCore && !hasRoot {
		r.logf("[verify] skip cross: no buildable Go modules found yet\n")
		return nil
	}
	if !hasCore {
		r.logf("[verify] cross: skipping empty core/ module\n")
	}
	if !hasRoot {
		r.logf("[verify] cross: skipping empty root module\n")
	} else if r.opts.goworkOff {
		if err := checkRootGoworkOffReady(r.repoRoot); err != nil {
			return err
		}
	}
	vettool, _, err := r.ensureVettool()
	if err != nil {
		return err
	}
	rootTargets := rootBinaryTargets(r.repoRoot)
	e2ePkgs, _ := resolveE2EStagePkgs(r.repoRoot, "./...")
	r.logf("[verify] === Stage: cross (%s cross-build, cross-vet & cross-lint, CGO_ENABLED=0) ===\n", strings.Join(r.opts.crossOS, ", "))
	return withTempDir("kakera-verify-cross-*", func(tmpDir string) error {
		for _, goos := range r.opts.crossOS {
			extra := []string{"GOOS=" + goos, "GOARCH=amd64", "CGO_ENABLED=0"}
			offEnv := buildEnv(true, extra...)
			rootEnv := buildEnv(r.opts.goworkOff, extra...)
			for _, t := range []struct {
				on, vet, lint bool
				dir           string
				env           []string
				e2ePkgs       []string
				extraBuilds   []cmdStep
			}{
				{hasKakeravet, false, false, kakeravetDir, offEnv, nil, nil},
				{hasCore, true, !r.opts.skipLint, coreDir, offEnv, nil, nil},
				{hasRoot, true, !r.opts.skipLint, r.repoRoot, rootEnv, e2ePkgs, binaryBuildSteps(filepath.Join(tmpDir, goos), goos, rootTargets)},
			} {
				if !t.on {
					continue
				}
				if err := r.runSteps(t.dir, t.env, targetSteps(vettool, t.vet, t.lint, t.e2ePkgs, t.extraBuilds)); err != nil && !r.opts.keepGoing {
					return err
				}
			}
		}
		return r.rec.Err()
	})
}

func targetSteps(vettool string, runVet, runLint bool, e2ePkgs []string, extraBuilds []cmdStep) []cmdStep {
	steps := append([]cmdStep{{name: "go", args: []string{"build", "./..."}}}, extraBuilds...)
	if runVet {
		if vettool != "" {
			steps = append(steps, cmdStep{name: "go", args: []string{"vet", "-vettool=" + vettool, "./..."}})
			if len(e2ePkgs) > 0 {
				steps = append(steps, cmdStep{name: "go", args: append([]string{"vet", "-tags=e2e", "-vettool=" + vettool}, e2ePkgs...)})
			}
		} else {
			steps = append(steps, cmdStep{name: "go", args: []string{"vet", "./..."}})
			if len(e2ePkgs) > 0 {
				steps = append(steps, cmdStep{name: "go", args: append([]string{"vet", "-tags=e2e"}, e2ePkgs...)})
			}
		}
	}
	if runLint {
		steps = append(steps, cmdStep{name: "golangci-lint", args: golangciLintArgs})
	}
	return steps
}

func goTestArgs(verbose bool, pkgs ...string) []string {
	return goTestWithTagsArgs(verbose, "", pkgs...)
}

func goTestWithTagsArgs(verbose bool, tags string, pkgs ...string) []string {
	args := []string{"test"}
	if tags != "" {
		args = append(args, "-tags="+tags)
	}
	if verbose {
		args = append(args, "-v")
	}
	args = append(args, "-race", "-shuffle=on", "-count=1")
	return append(args, pkgs...)
}

func dstListArgs(pkg string) []string {
	return []string{"test", "-list", "^TestDST_", pkg}
}

func parseListedDSTTests(output string) []string {
	var names []string
	for line := range strings.SplitSeq(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "TestDST_") && !strings.ContainsAny(trimmed, " \t") {
			names = append(names, trimmed)
		}
	}
	return names
}

func dstTestArgs(verbose bool, pkg string) []string {
	args := []string{"test"}
	if verbose {
		args = append(args, "-v")
	}
	return append(args, "-race", "-shuffle=on", "-count=1", "-timeout="+defaultDSTTimeout, "-run", "^TestDST_", pkg)
}

func vettoolPath(repoRoot string) string {
	return filepath.Join(repoRoot, "bin", exeName(runtime.GOOS, vettoolBinaryName))
}

func exeName(goos, base string) string {
	if goos == "windows" {
		return base + ".exe"
	}
	return base
}

func withTempDir(pattern string, fn func(string) error) error {
	dir, err := os.MkdirTemp("", pattern)
	if err != nil {
		return fmt.Errorf("create temp output dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	return fn(dir)
}

func buildEnv(goworkOff bool, extra ...string) []string {
	return buildEnvFrom(os.Environ(), goworkOff, extra...)
}

func buildEnvFrom(base []string, goworkOff bool, extra ...string) []string {
	out := make([]string, 0, len(base)+len(extra)+1)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || strings.EqualFold(k, "GOWORK") || slices.ContainsFunc(extra, func(e string) bool {
			ek, _, ok := strings.Cut(e, "=")
			return ok && strings.EqualFold(ek, k)
		}) {
			continue
		}
		out = append(out, kv)
	}
	if goworkOff {
		out = append(out, "GOWORK=off")
	}
	return append(out, extra...)
}

func (r *verifyRunner) runSteps(dir string, env []string, steps []cmdStep) error {
	var firstErr error
	for _, s := range steps {
		stepEnv := env
		if len(s.env) > 0 {
			stepEnv = overrideEnv(env, s.env...)
		}
		if err := r.execStep(dir, stepEnv, s); err != nil {
			if !r.opts.keepGoing {
				return err
			}
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func (r *verifyRunner) execStep(dir string, env []string, s cmdStep) error {
	label, layer := s.label, s.layer
	if label == "" && len(s.args) > 0 {
		label = s.name + ":" + s.args[0]
	}
	if layer == "" {
		layer = "L3"
		if s.name == "golangci-lint" || (s.name == "go" && len(s.args) > 0 && s.args[0] == "vet") {
			layer = "L2"
		}
	}
	started, captured := time.Now(), verifykit.SyncBuffer{}
	err := runCmdStream(dir, env, r.logOut(), &captured, s.name, s.args...)
	if err == nil && s.evidence != verifykit.EvidenceNone {
		err = verifykit.AssertGoTestEvidence(s.evidence, captured.String())
	}
	if err := r.rec.RecordStep(label, layer, verifykit.StatusOf(err), time.Since(started), captured.String(), err); err != nil {
		return err
	}
	return err
}

func overrideEnv(base []string, extra ...string) []string {
	out := make([]string, 0, len(base)+len(extra))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || slices.ContainsFunc(extra, func(e string) bool {
			ek, _, ok := strings.Cut(e, "=")
			return ok && strings.EqualFold(ek, k)
		}) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

func runCmdStream(dir string, env []string, logOut io.Writer, capture *verifykit.SyncBuffer, name string, args ...string) error {
	fmt.Fprintf(logOut, "[verify] (%s) %s %s\n", filepath.ToSlash(dir), name, strings.Join(args, " "))
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdout, cmd.Stderr = io.MultiWriter(logOut, capture), io.MultiWriter(os.Stderr, capture)
	return cmd.Run()
}

func captureCmd(dir string, env []string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, env, &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func rootBinaryTargets(root string) []string {
	var targets []string
	for _, pkg := range []string{"./cmd/kakera"} {
		if hasGoFiles(filepath.Join(root, pkgDirRel(pkg))) {
			targets = append(targets, pkg)
		}
	}
	return targets
}

func binaryBuildSteps(outDir, goos string, targets []string) []cmdStep {
	if outDir == "" {
		return nil
	}
	steps := make([]cmdStep, 0, len(targets))
	for _, pkg := range targets {
		binName := exeName(goos, filepath.Base(pkgDirRel(pkg)))
		steps = append(steps, cmdStep{name: "go", args: []string{"build", "-o", filepath.Join(outDir, binName), pkg}, env: []string{"CGO_ENABLED=0"}})
	}
	return steps
}

func hasRootGoFiles(root string) bool {
	found := false
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && p != root {
			rel, relErr := filepath.Rel(root, p)
			if relErr != nil || isExcludedRootRel(rel) || d.Name() == "testdata" || d.Name() == ".git" || pathExists(filepath.Join(p, "go.mod")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".go") {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

func hasGoFiles(dir string) bool {
	return hasMatchingFiles(dir, ".go")
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func hasMatchingFiles(dir, suffix string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && p != dir {
			if d.Name() == "testdata" || d.Name() == ".git" || d.Name() == "bin" || d.Name() == "dist" || pathExists(filepath.Join(p, "go.mod")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), suffix) {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

func runInternalSelfTest() error {
	for _, fn := range []func() error{
		selfTestReplaceDetection,
		selfTestVersionAlignment,
		selfTestGoworkOffGuard,
		selfTestProgressiveSkip,
		selfTestFlagAndEnvWiring,
		selfTestStagePlumbing,
	} {
		if err := fn(); err != nil {
			return err
		}
	}
	return nil
}

func writeTestFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

func selfTestReplaceDetection() error {
	if hasReplaceDirective([]byte("module m\n// replace a => b\n")) {
		return errors.New("self-test: comment replace line falsely flagged")
	}
	if !hasReplaceDirective([]byte("module m\nreplace a => ./a\n")) {
		return errors.New("self-test: single-line replace directive missed")
	}
	if !hasReplaceDirective([]byte("module m\n\treplace (\n\t\ta => ./a\n\t)\n")) {
		return errors.New("self-test: block replace directive missed")
	}
	return withTempDir("kakera-selftest-replace-*", func(dir string) error {
		files := map[string]string{
			"go.work":                "go 1.27.0\n\nuse (\n\t.\n\t./core\n\t./tools/kakeravet\n)\n",
			"go.mod":                 "module " + rootModulePath + "\n\ngo 1.27.0\n",
			"core/go.mod":            "module " + coreModulePath + "\n\ngo 1.27.0\n",
			"tools/kakeravet/go.mod": "module " + kakeravetModulePath + "\n\ngo 1.27.0\n",
		}
		for rel, body := range files {
			if err := writeTestFile(filepath.Join(dir, filepath.FromSlash(rel)), body); err != nil {
				return err
			}
		}
		if err := checkNoReplaceDirectives(dir); err != nil {
			return fmt.Errorf("self-test: clean workspace failed replace check: %w", err)
		}
		for _, rel := range []string{"go.work", "go.mod", "core/go.mod", "tools/kakeravet/go.mod"} {
			p := filepath.Join(dir, filepath.FromSlash(rel))
			orig := files[rel]
			if err := os.Remove(p); err != nil {
				return err
			}
			if err := checkNoReplaceDirectives(dir); err == nil {
				return fmt.Errorf("self-test: expected missing-file error for %s in checkNoReplaceDirectives", rel)
			}
			if err := writeTestFile(p, orig+"\nreplace example.com/foo => ./foo\n"); err != nil {
				return err
			}
			if err := checkNoReplaceDirectives(dir); err == nil {
				return fmt.Errorf("self-test: expected replace error for %s", rel)
			}
			if err := writeTestFile(p, orig); err != nil {
				return err
			}
		}
		return nil
	})
}

func selfTestVersionAlignment() error {
	pm, pv := parseGoFileHeader("module " + coreModulePath + " // comment\n\ngo 1.27.0 // aligned\n")
	if pm != coreModulePath || pv != "1.27.0" {
		return fmt.Errorf("self-test: parseGoFileHeader got (%q, %q)", pm, pv)
	}
	return withTempDir("kakera-selftest-ver-*", func(dir string) error {
		files := map[string]string{
			"go.work":                "go 1.27.0\n\nuse (\n\t.\n\t./core\n\t./tools/kakeravet\n)\n",
			"go.mod":                 "module " + rootModulePath + "\n\ngo 1.27.0\n",
			"core/go.mod":            "module " + coreModulePath + "\n\ngo 1.27.0\n",
			"tools/kakeravet/go.mod": "module " + kakeravetModulePath + "\n\ngo 1.27.0\n",
		}
		for rel, body := range files {
			if err := writeTestFile(filepath.Join(dir, filepath.FromSlash(rel)), body); err != nil {
				return err
			}
		}
		if err := checkModuleConventions(dir); err != nil {
			return fmt.Errorf("self-test: aligned modules failed convention check: %w", err)
		}
		for _, rel := range []string{"go.work", "go.mod", "core/go.mod", "tools/kakeravet/go.mod"} {
			p := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.Remove(p); err != nil {
				return err
			}
			if err := checkModuleConventions(dir); err == nil {
				return fmt.Errorf("self-test: expected missing-file error for %s in checkModuleConventions", rel)
			}
			if err := writeTestFile(p, files[rel]); err != nil {
				return err
			}
		}
		if err := writeTestFile(filepath.Join(dir, "go.work"), "go 1.26.0\nuse .\n"); err != nil {
			return err
		}
		if err := checkModuleConventions(dir); err == nil {
			return errors.New("self-test: expected go.work version mismatch error")
		}
		if err := writeTestFile(filepath.Join(dir, "go.work"), files["go.work"]); err != nil {
			return err
		}
		if err := writeTestFile(filepath.Join(dir, "core", "go.mod"), "module "+coreModulePath+"\n\ngo 1.26.0\n"); err != nil {
			return err
		}
		if err := checkModuleConventions(dir); err == nil {
			return errors.New("self-test: expected core/go.mod version mismatch error")
		}
		if err := writeTestFile(filepath.Join(dir, "core", "go.mod"), "module example.com/wrong/core\n\ngo 1.27.0\n"); err != nil {
			return err
		}
		if err := checkModuleConventions(dir); err == nil {
			return errors.New("self-test: expected core/go.mod wrong module path error")
		}
		if err := writeTestFile(filepath.Join(dir, "core", "go.mod"), files["core/go.mod"]); err != nil {
			return err
		}
		if err := writeTestFile(filepath.Join(dir, "go.work"), "go 1.27.0\n\nuse (\n\t.\n\t./core\n\t./tools/kakeravet\n\t./extra\n)\n"); err != nil {
			return err
		}
		if err := checkModuleConventions(dir); err == nil {
			return errors.New("self-test: expected go.work unexpected use entry error")
		}
		if err := writeTestFile(filepath.Join(dir, "go.work"), files["go.work"]); err != nil {
			return err
		}
		if err := writeTestFile(filepath.Join(dir, "core", "go.mod"), files["core/go.mod"]+"\nrequire example.com/indirect v1.0.0 // indirect\n"); err != nil {
			return err
		}
		if err := checkModuleConventions(dir); err != nil {
			return fmt.Errorf("self-test: indirect require in core/go.mod unexpectedly failed: %w", err)
		}
		if err := writeTestFile(filepath.Join(dir, "core", "go.mod"), files["core/go.mod"]+"\nrequire example.com/unauthorized v1.0.0\n"); err != nil {
			return err
		}
		if err := checkModuleConventions(dir); err == nil {
			return errors.New("self-test: expected core/go.mod unauthorized direct require error")
		}
		return nil
	})
}

func selfTestGoworkOffGuard() error {
	return withTempDir("kakera-selftest-gowork-*", func(dir string) error {
		for rel, body := range map[string]string{
			"go.work":                "go 1.27.0\n\nuse (\n\t.\n\t./core\n\t./tools/kakeravet\n)\n",
			"go.mod":                 "module " + rootModulePath + "\n\ngo 1.27.0\n",
			"core/go.mod":            "module " + coreModulePath + "\n\ngo 1.27.0\n",
			"tools/kakeravet/go.mod": "module " + kakeravetModulePath + "\n\ngo 1.27.0\n",
			"cmd/kakera/main.go":     "package main\n\nfunc main() {}\n",
		} {
			if err := writeTestFile(filepath.Join(dir, filepath.FromSlash(rel)), body); err != nil {
				return err
			}
		}
		if err := checkRootGoworkOffReady(dir); err == nil || !strings.Contains(err.Error(), "pre-core/v1.0.0") {
			return fmt.Errorf("self-test: expected pre-core/v1.0.0 diagnostic without core require, got %v", err)
		}
		var logBuf bytes.Buffer
		for _, stage := range []string{"root", "e2e", "cross"} {
			r := &verifyRunner{
				repoRoot: dir,
				opts:     options{stage: stage, pkg: "./...", crossOS: []string{"linux"}, dstSeeds: defaultDSTSeeds, goworkOff: true},
				out:      &logBuf,
			}
			if err := r.executeStage(); err == nil || !strings.Contains(err.Error(), "pre-core/v1.0.0") {
				return fmt.Errorf("self-test: stage=%s --gowork-off without core require got %v", stage, err)
			}
		}
		if err := writeTestFile(filepath.Join(dir, "go.mod"), "module "+rootModulePath+"\n\ngo 1.27.0\n\nrequire "+coreModulePath+" v1.0.0 // indirect\n"); err != nil {
			return err
		}
		if err := checkRootGoworkOffReady(dir); err == nil {
			return errors.New("self-test: indirect core require must not satisfy checkRootGoworkOffReady")
		}
		if err := writeTestFile(filepath.Join(dir, "go.mod"), "module "+rootModulePath+"\n\ngo 1.27.0\n\nrequire "+coreModulePath+" v1.0.0\n"); err != nil {
			return err
		}
		if err := checkRootGoworkOffReady(dir); err != nil {
			return fmt.Errorf("self-test: single-line core require failed checkRootGoworkOffReady: %w", err)
		}
		if err := writeTestFile(filepath.Join(dir, "go.mod"), "module "+rootModulePath+"\n\ngo 1.27.0\n\nrequire (\n\t"+coreModulePath+" v1.0.0\n)\n"); err != nil {
			return err
		}
		if err := checkRootGoworkOffReady(dir); err != nil {
			return fmt.Errorf("self-test: block core require failed checkRootGoworkOffReady: %w", err)
		}
		return nil
	})
}

func selfTestProgressiveSkip() error {
	return withTempDir("kakera-selftest-skip-*", func(dir string) error {
		for rel, body := range map[string]string{
			"go.work":                "go 1.27.0\n\nuse (\n\t.\n\t./core\n\t./tools/kakeravet\n)\n",
			"go.mod":                 "module " + rootModulePath + "\n\ngo 1.27.0\n",
			"core/go.mod":            "module " + coreModulePath + "\n\ngo 1.27.0\n",
			"tools/kakeravet/go.mod": "module " + kakeravetModulePath + "\n\ngo 1.27.0\n",
			"scripts/ci/verify.go":   "//go:build ignore\npackage main\n",
		} {
			if err := writeTestFile(filepath.Join(dir, filepath.FromSlash(rel)), body); err != nil {
				return err
			}
		}
		scripts, hasGate, hasPkg := selfCheckScripts(dir)
		if hasGate || hasPkg || !slices.Equal(scripts, []string{"./scripts/ci/verify.go"}) {
			return fmt.Errorf("self-test: empty repo selfCheckScripts got (%v, gate=%v, pkg=%v)", scripts, hasGate, hasPkg)
		}
		if hasGoFiles(filepath.Join(dir, "core")) {
			return errors.New("self-test: empty core/ falsely reported Go files")
		}
		if hasRootGoFiles(dir) {
			return errors.New("self-test: scripts-only root falsely reported root Go files")
		}
		if pkgs, err := resolveE2EStagePkgs(dir, "./..."); err != nil || len(pkgs) != 0 {
			return fmt.Errorf("self-test: empty e2e pkgs got (%v, %v)", pkgs, err)
		}
		var logBuf bytes.Buffer
		emptyRunner := &verifyRunner{
			repoRoot: dir,
			opts:     options{stage: "all", pkg: "./...", crossOS: []string{"linux"}, dstSeeds: defaultDSTSeeds},
			out:      &logBuf,
		}
		for _, stage := range []string{"kakeravet", "core", "root", "e2e", "dst", "cross", "gate", "tla", "mutate", "hygiene", "lean", "fuzz", "bench", "all"} {
			logBuf.Reset()
			emptyRunner.opts.stage = stage
			if err := emptyRunner.executeStage(); err != nil {
				return fmt.Errorf("self-test: empty repo stage=%s should skip cleanly, got %w", stage, err)
			}
			if !strings.Contains(logBuf.String(), "skip") {
				return fmt.Errorf("self-test: empty repo stage=%s did not emit a skip log line (got %q)", stage, logBuf.String())
			}
		}
		badDSTRunner := &verifyRunner{
			repoRoot: dir,
			opts:     options{stage: "dst", pkg: "./internal/typo", dstSeeds: defaultDSTSeeds},
			out:      &logBuf,
		}
		if err := badDSTRunner.executeStage(); err == nil {
			return errors.New("self-test: explicit --stage=dst --pkg=./internal/typo must fail loudly on empty core/")
		}
		for rel, body := range map[string]string{
			"core/conc/nursery.go":                  "package conc\n",
			"core/internal/sim/helper_test.go":      "package sim_test\n\nimport \"testing\"\n\nfunc TestHelper(t *testing.T) {}\n",
			"cmd/kakera/main.go":                    "package main\n\nfunc main() {}\n",
			"test/conformance/rpc_test.go":          "package conformance_test\n",
			"tools/kakeravet/internal/vetutil/d.go": "package vetutil\n",
		} {
			if err := writeTestFile(filepath.Join(dir, filepath.FromSlash(rel)), body); err != nil {
				return err
			}
		}
		if err := badDSTRunner.executeStage(); err == nil {
			return errors.New("self-test: explicit --stage=dst --pkg=./internal/typo must fail loudly on populated core/")
		}
		zeroDSTRunner := &verifyRunner{
			repoRoot: dir,
			opts:     options{stage: "dst", pkg: "./...", dstSeeds: defaultDSTSeeds},
			out:      &logBuf,
		}
		if err := zeroDSTRunner.executeStage(); err == nil {
			return errors.New("self-test: --stage=dst with *_test.go but zero TestDST_* must fail loudly")
		}
		if !hasGoFiles(filepath.Join(dir, "core")) || !hasRootGoFiles(dir) {
			return errors.New("self-test: populated repo failed Go file detection")
		}
		if !hasMatchingFiles(filepath.Join(dir, "core", "internal", "sim"), "_test.go") {
			return errors.New("self-test: populated core/internal/sim failed _test.go detection")
		}
		c1, r1, e1 := resolveAllStagePkgs(dir, "./core/conc/...")
		c2, r2, e2 := resolveAllStagePkgs(dir, "./cmd/kakera")
		_, _, trErr := resolveAllStagePkgs(dir, "../outside")
		e2ePkgs, e2eErr := resolveE2EStagePkgs(dir, "./...")
		if e1 != nil || c1 != "./conc/..." || r1 != "" {
			return fmt.Errorf("self-test: resolveAllStagePkgs(./core/conc/...) got (%q, %q, %v)", c1, r1, e1)
		}
		if e2 != nil || c2 != "" || r2 != "./cmd/kakera" {
			return fmt.Errorf("self-test: resolveAllStagePkgs(./cmd/kakera) got (%q, %q, %v)", c2, r2, e2)
		}
		if trErr == nil {
			return errors.New("self-test: path traversal should be rejected")
		}
		if e2eErr != nil || !slices.Equal(e2ePkgs, []string{"./cmd/kakera/...", "./test/..."}) {
			return fmt.Errorf("self-test: resolveE2EStagePkgs got (%v, %v)", e2ePkgs, e2eErr)
		}
		if !slices.Equal(rootBinaryTargets(dir), []string{"./cmd/kakera"}) {
			return fmt.Errorf("self-test: rootBinaryTargets got %v", rootBinaryTargets(dir))
		}
		return nil
	})
}

func selfTestFlagAndEnvWiring() error {
	emptyEnv := func(string) string { return "" }
	seedEnv := func(k string) string {
		if k == dstSeedsEnvKey {
			return "256"
		}
		return ""
	}
	defOpt, err := parseOptionsWithEnv(nil, emptyEnv)
	if err != nil || defOpt.stage != "all" || defOpt.dstSeeds != "10000" || !slices.Equal(defOpt.crossOS, []string{"linux", "darwin", "windows", "freebsd"}) {
		return fmt.Errorf("self-test: unexpected default options: (%+v, %v)", defOpt, err)
	}
	envOpt, err := parseOptionsWithEnv([]string{"--stage=dst"}, seedEnv)
	if err != nil || envOpt.dstSeeds != "256" {
		return fmt.Errorf("self-test: env %s wiring failed: (%+v, %v)", dstSeedsEnvKey, envOpt, err)
	}
	flagOpt, err := parseOptionsWithEnv([]string{"--stage=dst", "--dst-seeds=64"}, seedEnv)
	if err != nil || flagOpt.dstSeeds != "64" {
		return fmt.Errorf("self-test: flag --dst-seeds override failed: (%+v, %v)", flagOpt, err)
	}
	emptySeedOpt, err := parseOptionsWithEnv([]string{"--dst-seeds="}, emptyEnv)
	if err != nil || emptySeedOpt.dstSeeds != "10000" {
		return fmt.Errorf("self-test: empty --dst-seeds fallback failed: (%+v, %v)", emptySeedOpt, err)
	}
	dedupOpt, err := parseOptionsWithEnv([]string{"--cross-os=darwin, freebsd, darwin"}, emptyEnv)
	if err != nil || !slices.Equal(dedupOpt.crossOS, []string{"darwin", "freebsd"}) {
		return fmt.Errorf("self-test: cross-os dedup failed: (%+v, %v)", dedupOpt, err)
	}
	hygieneOpt, err := parseOptionsWithEnv([]string{"--stage=hygiene"}, emptyEnv)
	if err != nil || hygieneOpt.stage != "hygiene" {
		return fmt.Errorf("self-test: --stage=hygiene parse failed: (%+v, %v)", hygieneOpt, err)
	}
	strictOpt, err := parseOptionsWithEnv([]string{
		"--stage=e2e", "--json", "--keep-going", "--evidence-dir=/tmp/ev",
		"--require-chrome", "--require-node", "--require-tlc", "--tla-jar=/opt/tla.jar",
	}, emptyEnv)
	if err != nil || !strictOpt.jsonOut || !strictOpt.keepGoing || strictOpt.evidenceDir != "/tmp/ev" ||
		!strictOpt.requireChrome || !strictOpt.requireNode || !strictOpt.requireTLC || strictOpt.tlaJar != "/opt/tla.jar" {
		return fmt.Errorf("self-test: strict/reporting flag parse failed: (%+v, %v)", strictOpt, err)
	}
	if env := (&verifyRunner{opts: strictOpt}).extraTestEnv(); !slices.Contains(env, requireChromeEnvKey+"=1") || !slices.Contains(env, requireNodeEnvKey+"=1") {
		return fmt.Errorf("self-test: extraTestEnv mismatch: %v", env)
	}
	planOpt, err := parseOptionsWithEnv([]string{"--plan", "--changed-files=docs/ROADMAP.md"}, func(k string) string {
		if k == "PR_DRAFT" {
			return "true"
		}
		return ""
	})
	if err != nil || !planOpt.plan || !planOpt.draft || planOpt.changedFiles != "docs/ROADMAP.md" {
		return fmt.Errorf("self-test: --plan/PR_DRAFT parse failed: (%+v, %v)", planOpt, err)
	}
	leanOpt, err := parseOptionsWithEnv([]string{"--stage=lean", "--require-lean"}, emptyEnv)
	if err != nil || leanOpt.stage != "lean" || !leanOpt.requireLean {
		return fmt.Errorf("self-test: --stage=lean parse failed: (%+v, %v)", leanOpt, err)
	}
	fuzzOpt, err := parseOptionsWithEnv([]string{"--stage=fuzz", "--fuzz-time=2s"}, emptyEnv)
	if err != nil || fuzzOpt.stage != "fuzz" || fuzzOpt.fuzzTime != "2s" {
		return fmt.Errorf("self-test: --stage=fuzz parse failed: (%+v, %v)", fuzzOpt, err)
	}
	if benchOpt, err := parseOptionsWithEnv([]string{"--stage=bench"}, emptyEnv); err != nil || benchOpt.stage != "bench" {
		return fmt.Errorf("self-test: --stage=bench parse failed: (%+v, %v)", benchOpt, err)
	}
	if layerOpt, err := parseOptionsWithEnv([]string{"--layer=L2"}, emptyEnv); err != nil || layerOpt.layer != "L2" || layerOpt.stageExplicit {
		return fmt.Errorf("self-test: --layer=L2 parse failed: (%+v, %v)", layerOpt, err)
	}
	if profOpt, err := parseOptionsWithEnv([]string{"--profile=quick"}, emptyEnv); err != nil || profOpt.profile != "quick" || profOpt.stageExplicit {
		return fmt.Errorf("self-test: --profile=quick parse failed: (%+v, %v)", profOpt, err)
	}
	for _, badArgs := range [][]string{
		{"--stage=all", "extra-arg"},
		{"--stage=invalid"},
		{"--layer=L9"},
		{"--profile=bogus"},
		{"--stage=core", "--layer=L2"},
		{"--stage=core", "--profile=quick"},
		{"--layer=L2", "--profile=quick"},
		{"--cross-os=plan9"},
		{"--cross-os="},
		{"--cross-os=linux,"},
		{"--dst-seeds=0"},
		{"--dst-seeds=abc"},
		{"--fuzz-time=0s"},
		{"--fuzz-time=notaduration"},
	} {
		if _, err := parseOptionsWithEnv(badArgs, emptyEnv); err == nil {
			return fmt.Errorf("self-test: expected parse failure for %v", badArgs)
		}
	}
	rEnv := buildEnvFrom([]string{"PATH=/usr/bin", "GOWORK=off"}, false)
	if slices.ContainsFunc(rEnv, func(kv string) bool { k, _, _ := strings.Cut(kv, "="); return strings.EqualFold(k, "GOWORK") }) {
		return errors.New("self-test: buildEnvFrom(false) failed to strip GOWORK")
	}
	dstEnv := buildEnvFrom([]string{"PATH=/usr/bin", "gowork=/tmp/go.work", dstSeedsEnvKey + "=1"}, true, dstSeedsEnvKey+"=512")
	if !slices.Contains(dstEnv, "GOWORK=off") || !slices.Contains(dstEnv, dstSeedsEnvKey+"=512") || slices.Contains(dstEnv, dstSeedsEnvKey+"=1") {
		return fmt.Errorf("self-test: dst env wiring invalid: %v", dstEnv)
	}
	return nil
}

func selfTestStagePlumbing() error {
	dstPkg, dstExplicit, err := resolveDSTStagePkg("./...")
	if err != nil || dstPkg != "./internal/sim/..." || dstExplicit {
		return fmt.Errorf("self-test: resolveDSTStagePkg(./...) got (%q, %v, %v)", dstPkg, dstExplicit, err)
	}
	dstExpPkg, dstExpFlag, err := resolveDSTStagePkg("./core/internal/sim")
	if err != nil || dstExpPkg != "./internal/sim" || !dstExpFlag {
		return fmt.Errorf("self-test: resolveDSTStagePkg(./core/internal/sim) got (%q, %v, %v)", dstExpPkg, dstExpFlag, err)
	}
	if !slices.Equal(dstListArgs(dstPkg), []string{"test", "-list", "^TestDST_", "./internal/sim/..."}) {
		return fmt.Errorf("self-test: dstListArgs mismatch: %v", dstListArgs(dstPkg))
	}
	if len(parseListedDSTTests("testing: warning: no tests to run\nok  \tgithub.com/wentf9/kakera/core/internal/sim\t0.001s\n")) != 0 {
		return errors.New("self-test: parseListedDSTTests falsely matched warning output")
	}
	if len(parseListedDSTTests("?   \tgithub.com/wentf9/kakera/core/internal/sim\t[no test files]\n")) != 0 {
		return errors.New("self-test: parseListedDSTTests falsely matched no-test-files output")
	}
	listed := parseListedDSTTests("TestDST_Alpha\nTestDST_Beta\nok  \tgithub.com/wentf9/kakera/core/internal/sim\t0.002s\n")
	if !slices.Equal(listed, []string{"TestDST_Alpha", "TestDST_Beta"}) {
		return fmt.Errorf("self-test: parseListedDSTTests got %v", listed)
	}
	dstArgs := dstTestArgs(false, dstPkg)
	wantDST := []string{"test", "-race", "-shuffle=on", "-count=1", "-timeout=" + defaultDSTTimeout, "-run", "^TestDST_", "./internal/sim/..."}
	if !slices.Equal(dstArgs, wantDST) {
		return fmt.Errorf("self-test: dstTestArgs got %v, want %v", dstArgs, wantDST)
	}
	e2eArgs := goTestWithTagsArgs(false, "e2e", "./cmd/kakera/...", "./test/...")
	wantE2E := []string{"test", "-tags=e2e", "-race", "-shuffle=on", "-count=1", "./cmd/kakera/...", "./test/..."}
	if !slices.Equal(e2eArgs, wantE2E) {
		return fmt.Errorf("self-test: e2e args got %v, want %v", e2eArgs, wantE2E)
	}
	winBins := binaryBuildSteps("/tmp/out", "windows", []string{"./cmd/kakera"})
	if len(winBins) != 1 || !slices.Equal(winBins[0].args, []string{"build", "-o", filepath.Join("/tmp/out", "kakera.exe"), "./cmd/kakera"}) {
		return fmt.Errorf("self-test: win binaryBuildSteps got %+v", winBins)
	}
	full := targetSteps("/tmp/kakeravet", true, true, []string{"./cmd/kakera/...", "./test/..."}, winBins)
	if len(full) != 5 ||
		!slices.Equal(full[2].args, []string{"vet", "-vettool=/tmp/kakeravet", "./..."}) ||
		!slices.Equal(full[3].args, []string{"vet", "-tags=e2e", "-vettool=/tmp/kakeravet", "./cmd/kakera/...", "./test/..."}) ||
		full[4].name != "golangci-lint" {
		return fmt.Errorf("self-test: targetSteps full mismatch: %+v", full)
	}
	noLint := targetSteps("/tmp/kakeravet", true, false, nil, nil)
	if len(noLint) != 2 || !slices.Equal(noLint[1].args, []string{"vet", "-vettool=/tmp/kakeravet", "./..."}) {
		return fmt.Errorf("self-test: targetSteps noLint mismatch: %+v", noLint)
	}
	buildOnly := targetSteps("/tmp/kakeravet", false, false, nil, nil)
	if len(buildOnly) != 1 || !slices.Equal(buildOnly[0].args, []string{"build", "./..."}) {
		return fmt.Errorf("self-test: targetSteps buildOnly mismatch: %+v", buildOnly)
	}
	if exeName("windows", vettoolBinaryName) != "kakeravet.exe" || exeName("linux", vettoolBinaryName) != "kakeravet" {
		return errors.New("self-test: exeName mismatch")
	}
	if b := e2eBinaryBuildStep("/tmp/kakera-e2e"); !slices.Equal(b.args, []string{"build", "-trimpath", "-ldflags", e2eBuildLDFlags, "-o", "/tmp/kakera-e2e", "./cmd/kakera"}) || !slices.Contains(b.env, "CGO_ENABLED=0") {
		return fmt.Errorf("self-test: e2eBinaryBuildStep mismatch: %+v", b)
	}
	var warnLog bytes.Buffer
	warnRec := verifykit.NewRecorder("stage=tla", "")
	if _, ok, err := (&verifyRunner{opts: options{tlaJar: "/nonexistent/tla2tools.jar"}, out: &warnLog, rec: warnRec}).ensureTLAJar("tla"); err != nil || ok || len(warnRec.BuildReport().Warnings) != 1 {
		return fmt.Errorf("self-test: missing jar warn-skip failed: ok=%v err=%v", ok, err)
	}
	if _, ok, err := (&verifyRunner{opts: options{tlaJar: "/nonexistent/tla2tools.jar", requireTLC: true}, out: &warnLog, rec: warnRec}).ensureTLAJar("tla"); err == nil || ok {
		return fmt.Errorf("self-test: missing jar with --require-tlc must fail: ok=%v err=%v", ok, err)
	}
	if !shouldRunE2ELint(false, false) || shouldRunE2ELint(true, false) || shouldRunE2ELint(false, true) {
		return errors.New("self-test: shouldRunE2ELint dedup logic mismatch")
	}
	return nil
}
