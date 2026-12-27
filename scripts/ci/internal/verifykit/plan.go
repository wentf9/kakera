package verifykit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"slices"
	"strings"

	"github.com/wentf9/kakera/scripts/ci/internal/tlaaudit"
)

type DiffOptions struct {
	DiffBase, ChangedCSV, EventName, BeforeSHA string
	RunGit                                     func(args ...string) (int, string)
}

type PlanConfig struct {
	DiffBase     string
	ChangedFiles []string
	Fallback     bool
	Draft        bool
	Preflight    *tlaaudit.PreflightReport
}

type PlanResult struct {
	DiffBase            string   `json:"diff_base"`
	DocsOnly            bool     `json:"docs_only"`
	Code                bool     `json:"code"`
	Core                bool     `json:"core"`
	Kakeravet           bool     `json:"kakeravet"`
	TLA                 bool     `json:"tla"`
	Lean                bool     `json:"lean"`
	CrossPlatform       bool     `json:"cross_platform"`
	E2E                 bool     `json:"e2e"`
	Release             bool     `json:"release"`
	Draft               bool     `json:"draft"`
	Fallback            bool     `json:"fallback"`
	ChangedFiles        []string `json:"changed_files"`
	TLAPreflightTier    string   `json:"tla_preflight_tier"`
	TLAImpactedModules  []string `json:"tla_impacted_modules"`
	RecommendedCommands []string `json:"recommended_commands"`
}

func DefaultGitRunner(dir string) func(args ...string) (int, string) {
	return func(args ...string) (int, string) {
		cmd := exec.Command("git", append([]string{"-c", "core.quotePath=false"}, args...)...)
		var stdout, stderr bytes.Buffer
		cmd.Dir, cmd.Stdout, cmd.Stderr = dir, &stdout, &stderr
		if err := cmd.Run(); err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				return exitErr.ExitCode(), stdout.String()
			}
			return -1, ""
		}
		return 0, stdout.String()
	}
}

func IsZeroSHA(sha string) bool {
	s := strings.TrimSpace(sha)
	return s != "" && strings.Trim(s, "0") == ""
}

func NormalizePlanPath(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if s == "" {
		return ""
	}
	cleaned := strings.TrimPrefix(path.Clean(s), "./")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func ResolveChangedFiles(opts DiffOptions) ([]string, bool) {
	if strings.TrimSpace(opts.ChangedCSV) != "" {
		return mergeUniquePaths(strings.Split(opts.ChangedCSV, ","), nil), false
	}
	event := strings.TrimSpace(opts.EventName)
	if event == "schedule" || event == "workflow_dispatch" {
		return []string{}, true
	}
	diffBase := strings.TrimSpace(opts.DiffBase)
	if diffBase == "" {
		diffBase = "HEAD"
	}
	if IsZeroSHA(diffBase) || opts.RunGit == nil {
		return []string{}, true
	}
	if diffBase == "HEAD" {
		return resolveHEADFiles(opts.RunGit, event, strings.TrimSpace(opts.BeforeSHA))
	}
	return resolveRefFiles(opts.RunGit, diffBase, event)
}

func resolveHEADFiles(runGit func(...string) (int, string), event, beforeSHA string) ([]string, bool) {
	if event == "push" && beforeSHA != "" {
		if IsZeroSHA(beforeSHA) {
			return []string{}, true
		}
		code, out := runGit("diff", "--name-only", beforeSHA, "HEAD")
		files := splitLinePaths(out)
		if code != 0 || len(files) == 0 {
			return []string{}, true
		}
		return files, false
	}
	code1, trackedOut := runGit("diff", "--name-only", "HEAD")
	code2, untrackedOut := runGit("ls-files", "--others", "--exclude-standard")
	if code1 != 0 || code2 != 0 {
		return []string{}, true
	}
	return mergeUniquePaths(splitLinePaths(trackedOut), splitLinePaths(untrackedOut)), false
}

func resolveRefFiles(runGit func(...string) (int, string), diffBase, event string) ([]string, bool) {
	var code int
	var out string
	isPR := event == "pull_request" || event == "pull_request_target"
	if isPR {
		if mergeCode, _ := runGit("rev-parse", "--verify", "--quiet", "HEAD^2"); mergeCode == 0 {
			code, out = runGit("diff", "--name-only", "HEAD^1", "HEAD")
		} else {
			code, out = runRefDiff(runGit, diffBase)
		}
	} else {
		code, out = runRefDiff(runGit, diffBase)
	}
	if code != 0 {
		return []string{}, true
	}
	files := splitLinePaths(out)
	if len(files) == 0 && event == "push" {
		return []string{}, true
	}
	return files, false
}

func runRefDiff(runGit func(...string) (int, string), diffBase string) (int, string) {
	code, out := runGit("diff", "--name-only", diffBase+"...HEAD")
	if code != 0 {
		code, out = runGit("diff", "--name-only", diffBase, "HEAD")
	}
	return code, out
}

func ClassifyPlan(cfg PlanConfig) PlanResult {
	diffBase := strings.TrimSpace(cfg.DiffBase)
	if diffBase == "" {
		diffBase = "HEAD"
	}
	files := mergeUniquePaths(cfg.ChangedFiles, nil)
	res := PlanResult{
		DiffBase: diffBase, Draft: cfg.Draft, Fallback: cfg.Fallback, ChangedFiles: files,
		TLAPreflightTier: "none", TLAImpactedModules: []string{}, RecommendedCommands: []string{},
	}
	applyPreflight(&res, cfg.Preflight)
	if cfg.Fallback {
		res.Code, res.Core, res.Kakeravet, res.TLA, res.Lean, res.E2E, res.Release = true, true, true, true, true, true, true
		res.CrossPlatform = !cfg.Draft
		res.RecommendedCommands = buildPlanCommands(res, cfg.Preflight)
		return res
	}
	if len(files) == 0 {
		return res
	}
	allDocs, needsCross := true, false
	for _, p := range files {
		if !isDocsOnlyFile(p) {
			allDocs = false
		}
		applyFileFlags(&res, &needsCross, p)
	}
	res.DocsOnly, res.CrossPlatform = allDocs, needsCross && !cfg.Draft
	res.RecommendedCommands = buildPlanCommands(res, cfg.Preflight)
	return res
}

func applyPreflight(res *PlanResult, pf *tlaaudit.PreflightReport) {
	if pf == nil {
		return
	}
	if tier := strings.TrimSpace(pf.HighestTier); tier != "" {
		res.TLAPreflightTier = tier
	}
	if res.TLAPreflightTier != "none" {
		res.TLA = true
	}
	for _, imp := range pf.ImpactedModules {
		if !slices.Contains(res.TLAImpactedModules, imp.Module) {
			res.TLAImpactedModules = append(res.TLAImpactedModules, imp.Module)
		}
	}
	slices.Sort(res.TLAImpactedModules)
}

func applyFileFlags(res *PlanResult, needsCross *bool, p string) {
	if isDocsOnlyFile(p) {
		return
	}
	if strings.HasPrefix(p, "docs/tla/") {
		res.TLA = true
		return
	}
	if strings.HasPrefix(p, "specs/lean/") {
		res.Lean = true
		return
	}
	global := isGlobalBuildFile(p)
	res.Code = true
	res.Core = res.Core || global || strings.HasPrefix(p, "core/") || strings.HasPrefix(p, "tools/kakeravet/")
	res.Kakeravet = res.Kakeravet || global || strings.HasPrefix(p, "tools/kakeravet/")
	res.Lean = res.Lean || isLeanAnchoredFile(p)
	res.E2E = res.E2E || global || hasAnyPrefix(p, "core/", "cmd/", "internal/", "test/")
	res.Release = res.Release || isReleaseFile(p)
	*needsCross = *needsCross || isCrossPlatformFile(p)
}

func isLeanAnchoredFile(p string) bool {
	if hasAnyPrefix(p,
		"core/domain/interval/",
		"core/domain/pathalg/",
		"core/domain/option/",
		"core/domain/fsm/",
		"core/internal/rangesteal/",
	) {
		return true
	}
	switch p {
	case "core/domain/algebraic/firstwins.go",
		"core/domain/task/torrent_files.go",
		"core/domain/task/metalink.go",
		"core/internal/scheduler/finalizer.go",
		"internal/host/engine/bt/layout.go",
		"internal/host/engine/extproto/recursive.go",
		"internal/host/engine/hls/tracks.go",
		"internal/host/engine/dash/tracks.go",
		"internal/host/engine/http/fetch.go":
		return true
	default:
		return false
	}
}

func buildPlanCommands(res PlanResult, pf *tlaaudit.PreflightReport) []string {
	var cmds []string
	add := func(c string) {
		if c != "" && !slices.Contains(cmds, c) {
			cmds = append(cmds, c)
		}
	}
	diffArg := " --diff-base=" + res.DiffBase
	if res.Fallback {
		for _, c := range []string{
			"go run ./scripts/ci/verify.go --self-test",
			"go run ./scripts/ci/verify.go --stage=hygiene",
			"go run ./scripts/ci/verify.go --stage=gate --strict",
			"go run ./scripts/ci/verify.go --stage=all",
			"go run ./scripts/ci/verify.go --stage=dst --dst-seeds=2000",
			"go run ./scripts/ci/verify.go --stage=e2e",
		} {
			add(c)
		}
		if res.CrossPlatform {
			add("go run ./scripts/ci/verify.go --stage=cross")
		}
		return cmds
	}
	add("go run ./scripts/ci/verify.go --stage=hygiene")
	if res.DocsOnly {
		return cmds
	}
	if res.Code || res.TLA {
		add("go run ./scripts/ci/verify.go --stage=gate --strict" + diffArg)
	}
	if pf != nil {
		for _, c := range pf.RequiredCommands {
			add(c)
		}
	}
	if res.Kakeravet && !res.Core {
		add("go run ./scripts/ci/verify.go --stage=kakeravet")
	}
	if res.Core && res.Code {
		add("go run ./scripts/ci/verify.go --stage=all")
		add("go run ./scripts/ci/verify.go --stage=dst --dst-seeds=2000")
	} else if res.Code {
		add("go run ./scripts/ci/verify.go --stage=root")
	}
	if res.E2E {
		add("go run ./scripts/ci/verify.go --stage=e2e")
	}
	if res.Lean {
		add("go run ./scripts/ci/verify.go --stage=lean")
	}
	if res.CrossPlatform {
		add("go run ./scripts/ci/verify.go --stage=cross")
	}
	if res.Release {
		add("go run ./scripts/release/package.go self-test")
	}
	return cmds
}

func WritePlanJSON(w io.Writer, res PlanResult) error {
	data, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal verify plan: %w", err)
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

func FormatPlanText(res PlanResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[plan] diff_base=%s files=%d fallback=%v draft=%v docs_only=%v\n",
		res.DiffBase, len(res.ChangedFiles), res.Fallback, res.Draft, res.DocsOnly)
	fmt.Fprintf(&b, "[plan] flags: code=%v core=%v kakeravet=%v tla=%v(tier=%s) lean=%v e2e=%v cross_platform=%v release=%v\n",
		res.Code, res.Core, res.Kakeravet, res.TLA, res.TLAPreflightTier, res.Lean, res.E2E, res.CrossPlatform, res.Release)
	if len(res.TLAImpactedModules) > 0 {
		fmt.Fprintf(&b, "[plan] tla_modules: %s\n", strings.Join(res.TLAImpactedModules, ", "))
	}
	for _, c := range res.RecommendedCommands {
		fmt.Fprintf(&b, "  - %s\n", c)
	}
	return b.String()
}

func hasAnyPrefix(p string, prefixes ...string) bool {
	for _, pre := range prefixes {
		if strings.HasPrefix(p, pre) {
			return true
		}
	}
	return false
}

func isDocsOnlyFile(p string) bool {
	if strings.HasPrefix(p, "docs/tla/") {
		return false
	}
	if hasAnyPrefix(p, "docs/", ".agents/skills/") || strings.HasSuffix(p, "/AGENTS.md") {
		return true
	}
	return slices.Contains([]string{"README.md", "README_zh.md", "README_en.md", "AGENTS.md", "LICENSE", "CHANGELOG.md", ".github/dependabot.yml"}, p)
}

func isGlobalBuildFile(p string) bool {
	return strings.HasPrefix(p, "scripts/ci/") || slices.Contains([]string{
		"go.work", "go.work.sum", "go.mod", "go.sum", "core/go.mod", "core/go.sum",
		"tools/kakeravet/go.mod", "tools/kakeravet/go.sum", ".golangci.yml", "Makefile", ".github/workflows/ci.yml",
	}, p)
}

func isReleaseFile(p string) bool {
	return strings.HasPrefix(p, "scripts/release/") || slices.Contains([]string{"Dockerfile", ".dockerignore", ".github/workflows/release.yml", "Makefile"}, p)
}

func isCrossPlatformFile(p string) bool {
	return isGlobalBuildFile(p) || isPlatformGoFile(p) || p == ".gitattributes" ||
		hasAnyPrefix(p, "core/osfs/", "core/domain/pathalg/", "internal/host/sys/", "scripts/release/")
}

func isPlatformGoFile(p string) bool {
	if !strings.HasSuffix(p, ".go") {
		return false
	}
	base := strings.TrimSuffix(strings.TrimSuffix(p[strings.LastIndex(p, "/")+1:], ".go"), "_test")
	idx := strings.LastIndexByte(base, '_')
	if idx < 0 {
		return false
	}
	return slices.Contains([]string{"windows", "darwin", "unix", "linux", "freebsd", "bsd", "posix", "nonwindows", "other", "platform", "amd64", "arm64"}, base[idx+1:])
}

func splitLinePaths(out string) []string {
	return mergeUniquePaths(strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n"), nil)
}

func mergeUniquePaths(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, list := range [][]string{a, b} {
		for _, raw := range list {
			if p := NormalizePlanPath(raw); p != "" && !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	slices.Sort(out)
	return out
}
