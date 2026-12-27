package tlaaudit

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

// ModuleInfo carries module path mappings and complexity measurements for preflight and metrics.
type ModuleInfo struct {
	Name              string         `json:"name"`
	TLA               string         `json:"tla"`
	Configs           []string       `json:"configs"`
	OwnedGoFiles      []string       `json:"owned_go_files"`
	SharedSeamFiles   []string       `json:"shared_seam_files,omitempty"`
	ContractFiles     []string       `json:"contract_files"`
	StateContractGo   []string       `json:"state_contract_files,omitempty"`
	AssumptionSources []string       `json:"assumption_sources,omitempty"`
	EffectiveLines    int            `json:"effective_lines"`
	Variables         int            `json:"variables"`
	NormativeConfigs  int            `json:"normative_configs"`
	Override          LegacyOverride `json:"override,omitempty"`
}

// SoftTargets holds global protocol-tier soft budget limits from manifest.json policies.
type SoftTargets struct {
	MaxLines int `json:"max_lines"`
	MaxVars  int `json:"max_vars"`
	MaxCfgs  int `json:"max_cfgs"`
}

// ModuleMetrics summarizes actual complexity vs legacy ratchet override vs global soft targets.
type ModuleMetrics struct {
	Name         string         `json:"name"`
	Lines        int            `json:"lines"`
	Vars         int            `json:"vars"`
	Cfgs         int            `json:"normative_configs"`
	Ratchet      LegacyOverride `json:"ratchet"`
	Targets      SoftTargets    `json:"targets"`
	TightenHints []string       `json:"tighten_hints,omitempty"`
	OverBudget   []string       `json:"over_budget,omitempty"`
}

// MetricsReport aggregates protocol-tier complexity metrics across all registered modules.
type MetricsReport struct {
	Targets SoftTargets     `json:"targets"`
	Modules []ModuleMetrics `json:"modules"`
}

// ModuleImpact records the highest impact tier and matching file reasons for one module.
type ModuleImpact struct {
	Module  string   `json:"module"`
	Tier    string   `json:"tier"`
	Reasons []string `json:"reasons"`
}

// PreflightReport summarizes tiered diff impact, required verification commands, and metrics.
type PreflightReport struct {
	DiffBase         string         `json:"diff_base,omitempty"`
	ChangedFiles     []string       `json:"changed_files"`
	HighestTier      string         `json:"highest_tier"`
	ToolingReasons   []string       `json:"tooling_reasons,omitempty"`
	ImpactedModules  []ModuleImpact `json:"impacted_modules"`
	RequiredCommands []string       `json:"required_commands"`
	Metrics          MetricsReport  `json:"metrics"`
}

// ComputeMetrics calculates actual vs ratchet vs soft-target complexity metrics for every module.
func ComputeMetrics(modules []ModuleInfo, targets SoftTargets) MetricsReport {
	rep := MetricsReport{Targets: targets, Modules: make([]ModuleMetrics, 0, len(modules))}
	for _, m := range modules {
		rLines, rVars, rCfgs := EffectiveSoftBudgets(targets.MaxLines, targets.MaxVars, targets.MaxCfgs, m.Override)
		mm := ModuleMetrics{
			Name:    m.Name,
			Lines:   m.EffectiveLines,
			Vars:    m.Variables,
			Cfgs:    m.NormativeConfigs,
			Ratchet: LegacyOverride{MaxLines: rLines, MaxVars: rVars, MaxCfgs: rCfgs},
			Targets: targets,
		}
		if m.Override.MaxLines > 0 && m.EffectiveLines < m.Override.MaxLines {
			mm.TightenHints = append(mm.TightenHints, fmt.Sprintf("lines: actual %d < override %d (target %d)", m.EffectiveLines, m.Override.MaxLines, targets.MaxLines))
		}
		if m.Override.MaxVars > 0 && m.Variables < m.Override.MaxVars {
			mm.TightenHints = append(mm.TightenHints, fmt.Sprintf("vars: actual %d < override %d (target %d)", m.Variables, m.Override.MaxVars, targets.MaxVars))
		}
		if m.Override.MaxCfgs > 0 && m.NormativeConfigs < m.Override.MaxCfgs {
			mm.TightenHints = append(mm.TightenHints, fmt.Sprintf("cfgs: actual %d < override %d (target %d)", m.NormativeConfigs, m.Override.MaxCfgs, targets.MaxCfgs))
		}
		if rLines > 0 && m.EffectiveLines > rLines {
			mm.OverBudget = append(mm.OverBudget, fmt.Sprintf("lines %d > %d", m.EffectiveLines, rLines))
		}
		if rVars > 0 && m.Variables > rVars {
			mm.OverBudget = append(mm.OverBudget, fmt.Sprintf("vars %d > %d", m.Variables, rVars))
		}
		if rCfgs > 0 && m.NormativeConfigs > rCfgs {
			mm.OverBudget = append(mm.OverBudget, fmt.Sprintf("cfgs %d > %d", m.NormativeConfigs, rCfgs))
		}
		rep.Modules = append(rep.Modules, mm)
	}
	return rep
}

// FormatMetrics renders a human-readable complexity ratchet summary with tighten hints.
func FormatMetrics(rep MetricsReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[complexity] targets: lines<=%d vars<=%d cfgs<=%d\n", rep.Targets.MaxLines, rep.Targets.MaxVars, rep.Targets.MaxCfgs)
	for _, m := range rep.Modules {
		fmt.Fprintf(&b, "  %-20s lines=%3d/%-3d (target %d)  vars=%2d/%-2d (target %d)  cfgs=%d/%d (target %d)",
			m.Name, m.Lines, m.Ratchet.MaxLines, m.Targets.MaxLines, m.Vars, m.Ratchet.MaxVars, m.Targets.MaxVars, m.Cfgs, m.Ratchet.MaxCfgs, m.Targets.MaxCfgs)
		if len(m.OverBudget) > 0 {
			fmt.Fprintf(&b, "  [over-budget: %s]", strings.Join(m.OverBudget, ", "))
		}
		if len(m.TightenHints) > 0 {
			fmt.Fprintf(&b, "  [can tighten ratchet: %s]", strings.Join(m.TightenHints, "; "))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// AnalyzePreflight classifies changed files into tiered module impacts (tooling > spec > contract > assumption)
// and computes exact required_commands invoking scripts/ci/verify.go.
func AnalyzePreflight(diffBase string, changedFiles []string, modules []ModuleInfo, targets SoftTargets) PreflightReport {
	cleanFiles := normalizePaths(changedFiles)
	rep := PreflightReport{
		DiffBase:         diffBase,
		ChangedFiles:     cleanFiles,
		HighestTier:      "none",
		ImpactedModules:  []ModuleImpact{},
		RequiredCommands: []string{},
		Metrics:          ComputeMetrics(modules, targets),
	}

	modTier := make(map[string]string)
	modReasons := make(map[string]map[string]bool)
	recordMod := func(mod, tier, reason string) {
		if tierRank(tier) > tierRank(modTier[mod]) {
			modTier[mod] = tier
		}
		if modReasons[mod] == nil {
			modReasons[mod] = map[string]bool{}
		}
		modReasons[mod][reason] = true
		if tierRank(tier) > tierRank(rep.HighestTier) {
			rep.HighestTier = tier
		}
	}

	toolingSeen := map[string]bool{}
	for _, f := range cleanFiles {
		if isToolingPath(f) && !toolingSeen[f] {
			toolingSeen[f] = true
			rep.ToolingReasons = append(rep.ToolingReasons, "tooling: "+f)
			rep.HighestTier = "tooling"
		}
		for _, m := range modules {
			if tier, ok := classifyFileForModule(f, m); ok {
				recordMod(m.Name, tier, tier+": "+f)
			}
		}
	}

	for _, m := range modules {
		if tier, ok := modTier[m.Name]; ok {
			rep.ImpactedModules = append(rep.ImpactedModules, ModuleImpact{
				Module:  m.Name,
				Tier:    tier,
				Reasons: slices.Sorted(maps.Keys(modReasons[m.Name])),
			})
		}
	}
	rep.RequiredCommands = buildRequiredCommands(diffBase, rep.HighestTier, rep.ImpactedModules)
	return rep
}

// FormatPreflight renders a Markdown-friendly preflight impact and required_commands summary.
func FormatPreflight(rep PreflightReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### TLA+ Preflight Impact (`highest_tier=%s`, `changed_files=%d`)\n", rep.HighestTier, len(rep.ChangedFiles))
	if len(rep.ToolingReasons) > 0 {
		b.WriteString("- **tooling**: " + strings.Join(rep.ToolingReasons, ", ") + "\n")
	}
	for _, imp := range rep.ImpactedModules {
		fmt.Fprintf(&b, "- **%s** (`%s`): %s\n", imp.Module, imp.Tier, strings.Join(imp.Reasons, ", "))
	}
	if len(rep.RequiredCommands) == 0 {
		b.WriteString("\n**Required commands**: none (no TLA+/contract/assumption paths touched)\n\n")
	} else {
		b.WriteString("\n**Required commands**:\n")
		for _, cmd := range rep.RequiredCommands {
			fmt.Fprintf(&b, "- `%s`\n", cmd)
		}
		b.WriteByte('\n')
	}
	b.WriteString(FormatMetrics(rep.Metrics))
	return b.String()
}

func tierRank(tier string) int {
	switch tier {
	case "assumption":
		return 1
	case "contract":
		return 2
	case "spec":
		return 3
	case "tooling":
		return 4
	default:
		return 0
	}
}

func isToolingPath(p string) bool {
	return p == "scripts/ci/gate.go" ||
		strings.HasPrefix(p, "scripts/ci/internal/tlacov/") ||
		strings.HasPrefix(p, "scripts/ci/internal/tlaaudit/") ||
		p == "docs/tla/manifest.json" ||
		p == "docs/tla/state_contracts.json"
}

func classifyFileForModule(f string, m ModuleInfo) (string, bool) {
	if f == "docs/tla/"+m.TLA || slices.ContainsFunc(m.Configs, func(c string) bool { return f == "docs/tla/"+c }) {
		return "spec", true
	}
	if matchesAnyPath(f, m.OwnedGoFiles) || matchesAnyPath(f, m.SharedSeamFiles) || matchesAnyPath(f, m.ContractFiles) || matchesAnyPath(f, m.StateContractGo) {
		return "contract", true
	}
	if matchesAnyPath(f, m.AssumptionSources) {
		return "assumption", true
	}
	return "", false
}

func matchesAnyPath(file string, sources []string) bool {
	for _, src := range sources {
		s := strings.TrimSuffix(filepath.ToSlash(strings.TrimSpace(src)), "/")
		if s != "" && (file == s || strings.HasPrefix(file, s+"/")) {
			return true
		}
	}
	return false
}

func buildRequiredCommands(diffBase, highestTier string, impacts []ModuleImpact) []string {
	if highestTier == "none" {
		return []string{}
	}
	diffArg := ""
	if strings.TrimSpace(diffBase) != "" {
		diffArg = " --diff-base=" + strings.TrimSpace(diffBase)
	}
	var cmds []string
	add := func(c string) {
		if !slices.Contains(cmds, c) {
			cmds = append(cmds, c)
		}
	}
	if highestTier == "tooling" {
		add("go run ./scripts/ci/verify.go --self-test")
		add("go run ./scripts/ci/verify.go --stage=gate --strict" + diffArg)
		add("go run ./scripts/ci/verify.go --stage=tla --tla-module=all")
		add("go run ./scripts/ci/verify.go --stage=mutate --tla-module=all")
		return cmds
	}
	add("go run ./scripts/ci/verify.go --stage=gate --strict" + diffArg)
	needAll, needCross := false, false
	for _, imp := range impacts {
		switch imp.Tier {
		case "spec":
			add("go run ./scripts/ci/verify.go --stage=tla --tla-module=" + imp.Module)
			add("go run ./scripts/ci/verify.go --stage=mutate --tla-module=" + imp.Module)
		case "contract":
			needAll = true
		case "assumption":
			needAll, needCross = true, true
		}
	}
	if needAll {
		add("go run ./scripts/ci/verify.go --stage=all")
	}
	if needCross {
		add("go run ./scripts/ci/verify.go --stage=cross")
	}
	return cmds
}

func normalizePaths(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, raw := range in {
		p := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(raw)), "./")
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}
