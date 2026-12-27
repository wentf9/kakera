//go:build ignore

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/wentf9/kakera/scripts/ci/internal/tlaaudit"
	"github.com/wentf9/kakera/scripts/ci/internal/tlacov"
)

const (
	manifestRelPath       = "docs/tla/manifest.json"
	stateContractsRelPath = "docs/tla/state_contracts.json"
	tlaDirRelPath         = "docs/tla"
	tlaReadmeRelPath      = "docs/tla/README.md"
)

var (
	bugIdentRE      = regexp.MustCompile(`\bBug[A-Z][A-Za-z0-9_]*\b`)
	allowIdentRE    = regexp.MustCompile(`\bAllow[A-Z][A-Za-z0-9_]*\b`)
	sfRE            = regexp.MustCompile(`\bSF_`)
	wfStartRE       = regexp.MustCompile(`\bWF_`)
	tlaIdentTokenRE = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*\b`)
	constAssignRE   = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.+)$`)
	topLevelOpDefRE = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)(?:\([^)]*\))?\s*==`)
	tlaSectionEndRE = regexp.MustCompile(`^(?:====+|----+)$`)
	cfgKeywordRE    = regexp.MustCompile(`^(SPECIFICATION|INIT|NEXT|CONSTANT|CONSTANTS|INVARIANT|INVARIANTS|PROPERTY|PROPERTIES|CONSTRAINT|CONSTRAINTS|ACTION_CONSTRAINT|ACTION_CONSTRAINTS|SYMMETRY|VIEW|CHECK_DEADLOCK|ALIAS|POSTCONDITION|TERMINAL)\b`)
	tlaRefTokenRE   = regexp.MustCompile(`\b([A-Za-z][A-Za-z0-9_]*\.(?:tla|cfg))\b`)
	lineRefRE       = regexp.MustCompile(`(?:\.go:\d+|\bL\d{2,4}\b)`)
	tlaDeclStopRE   = regexp.MustCompile(`^(?:CONSTANTS?|VARIABLES?|ASSUME|AXIOM|THEOREM|LEMMA|PROPOSITION|COROLLARY|EXTENDS|INSTANCE|LOCAL|USE|HIDE)\b`)
	tlaIdentRE      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

type Manifest struct {
	SchemaVersion      int             `json:"schema_version"`
	HashBaselineCommit string          `json:"hash_baseline_commit"`
	Policies           Policies        `json:"policies"`
	Modules            []ModuleSpec    `json:"modules"`
	Defects            []DefectSpec    `json:"defects"`
	BoundaryGaps       []BoundaryGap   `json:"boundary_gaps"`
	DriftLedger        []DriftEntry    `json:"drift_ledger"`
	MutationProbes     []MutationProbe `json:"mutation_probes"`

	ExemptionLimits map[string]int                     `json:"exemption_limits,omitempty"`
	LegacyOverrides map[string]tlaaudit.LegacyOverride `json:"legacy_overrides,omitempty"`
}

type Policies struct {
	ForbidStrongFairness     bool     `json:"forbid_strong_fairness"`
	ForbidDeadlockFlag       bool     `json:"forbid_deadlock_flag"`
	MaxNonTestLinesPerChange int      `json:"max_non_test_lines_per_change"`
	MaxModulesPerChange      int      `json:"max_modules_per_change"`
	RequireTestsOnOwned      bool     `json:"require_tests_on_owned_change"`
	StaleOpenMarkers         []string `json:"stale_open_markers"`
	FaultFairnessRegex       string   `json:"fault_fairness_regex"`
	PropertyEscapeRegexes    []string `json:"property_escape_regexes"`
	MinMutationProbesPerMod  int      `json:"min_mutation_probes_per_module"`
	ForbidLineRefsInProtocol bool     `json:"forbid_line_refs_in_protocol_specs"`
	ForbidBugTogglesInProto  bool     `json:"forbid_bug_toggles_in_protocol_specs"`
	MaxLegacyBugToggles      int      `json:"max_legacy_bug_toggles"`
	MaxProtocolTLALines      int      `json:"max_protocol_tla_lines"`
	MaxProtocolTLAVars       int      `json:"max_protocol_tla_vars"`
	MaxProtocolNormativeCfgs int      `json:"max_protocol_normative_cfgs"`
}

type ContractSurfaceSpec struct {
	File             string   `json:"file"`
	Types            []string `json:"types,omitempty"`
	Enums            []string `json:"enums,omitempty"`
	Funcs            []string `json:"funcs,omitempty"`
	AllExportedTypes bool     `json:"all_exported_types,omitempty"`
}

type InvariantContract struct {
	Name        string   `json:"name"`
	Kind        string   `json:"kind"`
	GoTests     []string `json:"go_tests"`
	GoTestGapID string   `json:"go_test_gap_id,omitempty"`
}

type ModuleSpec struct {
	Name                  string                `json:"name"`
	TLA                   string                `json:"tla"`
	SpecTier              string                `json:"spec_tier"`
	OwnedGoFiles          []string              `json:"owned_go_files"`
	SharedSeamFiles       []string              `json:"shared_seam_files,omitempty"`
	ContractSurface       []ContractSurfaceSpec `json:"contract_surface"`
	ContractSurfaceSHA256 map[string]string     `json:"contract_surface_sha256"`
	EscapeHatches         []string              `json:"escape_hatches"`
	NonEscapeAllowConsts  []string              `json:"non_escape_allow_constants,omitempty"`
	AllowedFaultFairness  []FairnessExemption   `json:"allowed_fault_fairness"`
	Configs               []ConfigSpec          `json:"configs"`
	Invariants            []InvariantContract   `json:"invariants,omitempty"`

	AssumptionSources  []string                     `json:"assumption_sources,omitempty"`
	RefinementContract *tlaaudit.RefinementContract `json:"refinement_contract,omitempty"`
	DelegatedToGo      []tlaaudit.DelegatedItem     `json:"delegated_to_go,omitempty"`
}

type FairnessExemption struct {
	Substring string `json:"substring"`
	Rationale string `json:"rationale"`
}

type ConfigSpec struct {
	Cfg              string `json:"cfg"`
	Role             string `json:"role"`
	ExpectLiveness   bool   `json:"expect_liveness"`
	ExpectedExitCode int    `json:"expected_exit_code"`

	BudgetFloors  map[string]int `json:"budget_floors,omitempty"`
	SetSizeFloors map[string]int `json:"set_size_floors,omitempty"`
	BudgetNotes   string         `json:"budget_notes,omitempty"`
}

type DefectSpec struct {
	ID               string   `json:"id"`
	Module           string   `json:"module"`
	Cfg              string   `json:"cfg,omitempty"`
	Toggle           string   `json:"toggle,omitempty"`
	Kind             string   `json:"kind"`
	Status           string   `json:"status"`
	ExpectedExitCode int      `json:"expected_exit_code,omitempty"`
	GoTests          []string `json:"go_tests"`
	GoTestGapID      string   `json:"go_test_gap_id,omitempty"`
}

type BoundaryGap struct {
	ID              string   `json:"id"`
	Module          string   `json:"module"`
	Severity        string   `json:"severity"`
	Status          string   `json:"status"`
	IntroducedIn    string   `json:"introduced_in,omitempty"`
	AssumptionInTLA string   `json:"assumption_in_tla"`
	ProductionReal  string   `json:"production_reality"`
	Locations       []string `json:"locations"`
	CoveringTests   []string `json:"covering_tests"`
	Remediation     string   `json:"remediation,omitempty"`
	Rationale       string   `json:"rationale,omitempty"`
}

type DriftEntry struct {
	ID     string `json:"id"`
	Module string `json:"module"`
	File   string `json:"file"`
	Status string `json:"status"`
	Marker string `json:"marker"`
	Reason string `json:"reason"`
}

type MutationProbe struct {
	ID                string `json:"id"`
	Module            string `json:"module"`
	Cfg               string `json:"cfg"`
	Operator          string `json:"operator,omitempty"`
	Find              string `json:"find"`
	Replace           string `json:"replace"`
	ExpectedExitCode  int    `json:"expected_exit_code"`
	ExpectedViolation string `json:"expected_violation,omitempty"`
	Description       string `json:"description"`
}

type StateContracts struct {
	SchemaVersion int              `json:"schema_version"`
	Description   string           `json:"description"`
	Structs       []StructContract `json:"structs"`
}

type StructContract struct {
	ID             string                       `json:"id"`
	Module         string                       `json:"module"`
	File           string                       `json:"file"`
	Struct         string                       `json:"struct"`
	Axes           []string                     `json:"axes"`
	WatchedFields  map[string]map[string]string `json:"watched_fields"`
	BaselineFields []string                     `json:"baseline_fields"`
}

type auditOptions struct {
	checkHashes      bool
	strict           bool
	jsonOut          bool
	diffBase         string
	allowMultiModule bool
	allowLargeChange bool
}

type auditReport struct {
	OK               bool     `json:"ok"`
	Strict           bool     `json:"strict"`
	ModulesChecked   int      `json:"modules_checked"`
	NormativeConfigs int      `json:"normative_configs"`
	BugConfigs       int      `json:"bug_configs"`
	RetiredDefects   int      `json:"retired_defects"`
	MutationProbes   int      `json:"mutation_probes"`
	StructsChecked   int      `json:"structs_checked"`
	TestsVerified    int      `json:"tests_verified"`
	HashesChecked    int      `json:"hashes_checked"`
	Errors           []string `json:"errors"`
	Warnings         []string `json:"warnings"`
	Infos            []string `json:"infos,omitempty"`
	OpenDefects      []string `json:"open_defects"`
	OpenBoundaryGaps []string `json:"open_boundary_gaps"`
	OpenDriftItems   []string `json:"open_drift_items"`

	ExemptionLedger *tlaaudit.ExemptionLedger `json:"exemption_ledger,omitempty"`
}

func (r *auditReport) errf(format string, args ...any) {
	r.Errors = append(r.Errors, fmt.Sprintf(format, args...))
}

func (r *auditReport) warnf(format string, args ...any) {
	r.Warnings = append(r.Warnings, fmt.Sprintf(format, args...))
}

func (r *auditReport) infof(format string, args ...any) {
	r.Infos = append(r.Infos, fmt.Sprintf(format, args...))
}

type parsedCfg struct {
	spec          string
	init          string
	next          string
	constants     map[string]string
	invariants    []string
	properties    []string
	pruning       []string
	checkDeadlock string
}

func main() {
	if err := runMain(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "[gate] ERROR: %v\n", err)
		os.Exit(1)
	}
}

func runMain(args []string) error {
	sub := "audit"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		rest = args[1:]
	}
	if sub == "self-test" {
		if len(rest) > 0 {
			return fmt.Errorf("self-test takes no arguments: %v", rest)
		}
		if err := runSelfTest(); err != nil {
			return err
		}
		fmt.Println("[gate] self-test PASS")
		return nil
	}
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}
	switch sub {
	case "audit":
		return cmdAudit(repoRoot, rest)
	case "tla":
		return cmdTLA(repoRoot, rest)
	case "mutate":
		return cmdMutate(repoRoot, rest)
	case "preflight":
		return cmdPreflight(repoRoot, rest)
	case "metrics":
		return cmdMetrics(repoRoot, rest)
	case "update-hashes":
		return cmdUpdateHashes(repoRoot, rest, os.Stdout)
	default:
		return fmt.Errorf("unknown subcommand %q (valid: audit|tla|mutate|preflight|metrics|update-hashes|self-test)", sub)
	}
}

func findRepoRoot() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(wd)
	if err != nil {
		return "", err
	}
	if !pathExists(filepath.Join(abs, "go.mod")) {
		return "", errors.New("gate.go must be run from the repository root (go.mod not found)")
	}
	return abs, nil
}

func cmdAudit(repoRoot string, args []string) error {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	var opts auditOptions
	var failOnOpen bool
	fs.BoolVar(&opts.checkHashes, "check-hashes", false, "verify contract_surface_sha256 AST fingerprints against disk")
	fs.BoolVar(&opts.strict, "strict", false, "fail on any open defect, boundary gap, or drift entry")
	fs.BoolVar(&failOnOpen, "fail-on-open", false, "alias for --strict")
	fs.BoolVar(&opts.jsonOut, "json", false, "emit machine-readable JSON report")
	fs.StringVar(&opts.diffBase, "diff-base", "", "run git diff scope & budget gate against ref (e.g. HEAD~1 or HEAD)")
	fs.BoolVar(&opts.allowMultiModule, "allow-multi-module", false, "override max_modules_per_change in --diff-base mode")
	fs.BoolVar(&opts.allowLargeChange, "allow-large-change", false, "override max_non_test_lines_per_change in --diff-base mode")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional args: %v", fs.Args())
	}
	opts.strict = opts.strict || failOnOpen
	rep := runAudit(repoRoot, opts)
	if opts.jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		printAuditReport(os.Stdout, rep)
	}
	if !rep.OK {
		return fmt.Errorf("audit failed with %d error(s)", len(rep.Errors))
	}
	return nil
}

func runAudit(repoRoot string, opts auditOptions) auditReport {
	rep := auditReport{Strict: opts.strict}
	manifest, err := loadJSON[Manifest](filepath.Join(repoRoot, manifestRelPath))
	if err != nil {
		rep.errf("load %s: %v", manifestRelPath, err)
		return rep
	}
	if manifest.SchemaVersion != 2 {
		rep.errf("unsupported manifest schema_version=%d (want 2)", manifest.SchemaVersion)
	}
	var faultFFRE *regexp.Regexp
	if manifest.Policies.FaultFairnessRegex != "" {
		faultFFRE, err = regexp.Compile(manifest.Policies.FaultFairnessRegex)
		if err != nil {
			rep.errf("invalid fault_fairness_regex %q: %v", manifest.Policies.FaultFairnessRegex, err)
		}
	}
	propEscapeREs := make([]*regexp.Regexp, 0, len(manifest.Policies.PropertyEscapeRegexes))
	for _, pat := range manifest.Policies.PropertyEscapeRegexes {
		re, cErr := regexp.Compile(pat)
		if cErr != nil {
			rep.errf("invalid property_escape_regex %q: %v", pat, cErr)
			continue
		}
		propEscapeREs = append(propEscapeREs, re)
	}

	modByName := make(map[string]ModuleSpec, len(manifest.Modules))
	gapByID := make(map[string]BoundaryGap, len(manifest.BoundaryGaps))
	for _, g := range manifest.BoundaryGaps {
		if _, dup := gapByID[g.ID]; dup {
			rep.errf("duplicate boundary_gap id %q", g.ID)
		}
		gapByID[g.ID] = g
	}

	expectedFiles := make(map[string]bool)
	tlaRaw := make(map[string]string)
	tlaClean := make(map[string]string)
	tlaBugs := make(map[string]map[string]bool)
	tlaOps := make(map[string]map[string]string)
	testCache := make(map[string]map[string]bool)
	globalOwned := make(map[string]string)
	globalSurface := make(map[string]string)
	allSpecFiles := make(map[string]string)
	normCount := 0

	for _, m := range manifest.Modules {
		if _, dup := modByName[m.Name]; dup {
			rep.errf("duplicate module %q", m.Name)
			continue
		}
		modByName[m.Name] = m
		rep.ModulesChecked++
		expectedFiles[m.TLA] = true

		tlaPath := filepath.Join(repoRoot, tlaDirRelPath, m.TLA)
		rawBytes, rErr := os.ReadFile(tlaPath)
		if rErr != nil {
			rep.errf("module %s: missing TLA file %s", m.Name, m.TLA)
			continue
		}
		raw := string(rawBytes)
		allSpecFiles[m.TLA] = raw
		clean := stripTLAComments(raw)
		tlaRaw[m.Name] = raw
		tlaClean[m.Name] = clean
		tlaOps[m.Name] = extractTopLevelOps(clean)

		bugs := make(map[string]bool)
		for _, b := range bugIdentRE.FindAllString(clean, -1) {
			bugs[b] = true
		}
		tlaBugs[m.Name] = bugs

		auditAllowConstants(&rep, m, clean)
		auditFairness(&rep, m, clean, tlaOps[m.Name], manifest.Policies.ForbidStrongFairness, faultFFRE)
		auditModuleGoAndSurface(repoRoot, &rep, m, opts.checkHashes, globalOwned, globalSurface)

		invKind := make(map[string]string, len(m.Invariants))
		for _, ic := range m.Invariants {
			invKind[ic.Name] = ic.Kind
		}
		allAllows := make(map[string]bool, len(m.EscapeHatches)+len(m.NonEscapeAllowConsts))
		for _, a := range m.EscapeHatches {
			allAllows[a] = true
		}
		for _, a := range m.NonEscapeAllowConsts {
			allAllows[a] = true
		}
		usedAllows := make(map[string]bool, len(allAllows))
		validCfgs := make(map[string]bool, len(m.Configs))
		validConsts := make(map[string]bool, len(allAllows)+len(bugs))
		for a := range allAllows {
			validConsts[a] = true
		}
		for b := range bugs {
			validConsts[b] = true
		}
		hasNoEscapeCfg := len(m.EscapeHatches) == 0
		cfgProps := make(map[string]bool)
		cfgRaw := make(map[string]string, len(m.Configs))
		for _, c := range m.Configs {
			normCount++
			expectedFiles[c.Cfg] = true
			validCfgs[strings.TrimSuffix(c.Cfg, ".cfg")] = true
			if c.ExpectedExitCode != 0 {
				rep.errf("module %s: normative config %s must have expected_exit_code=0", m.Name, c.Cfg)
			}
			cfgPath := filepath.Join(repoRoot, tlaDirRelPath, c.Cfg)
			if cb, cErr := os.ReadFile(cfgPath); cErr == nil {
				cfgRaw[c.Cfg] = string(cb)
				allSpecFiles[c.Cfg] = string(cb)
			}
			pc, pErr := loadAndParseCfg(cfgPath)
			if pErr != nil {
				rep.errf("module %s: config %s: %v", m.Name, c.Cfg, pErr)
				continue
			}
			for k := range pc.constants {
				validConsts[k] = true
			}
			auditCfgCommon(&rep, m.Name, c.Cfg, pc, manifest.Policies.ForbidDeadlockFlag, tlaOps[m.Name], propEscapeREs)
			for _, fe := range tlaaudit.CheckConfigFloors(m.Name, c.Cfg, pc.constants, c.BudgetFloors, c.SetSizeFloors) {
				rep.errf("%s", fe)
			}
			for _, inv := range pc.invariants {
				if inv != "TypeOK" {
					cfgProps[inv] = true
				}
			}
			for _, prop := range pc.properties {
				cfgProps[prop] = true
			}
			if c.ExpectLiveness && pc.spec == "" {
				rep.errf("module %s: %s sets expect_liveness=true but has no SPECIFICATION", m.Name, c.Cfg)
			}
			if c.ExpectLiveness && len(pc.properties) == 0 {
				rep.errf("module %s: %s sets expect_liveness=true but declares no PROPERTY/PROPERTIES", m.Name, c.Cfg)
			}
			if c.ExpectLiveness && len(pc.properties) > 0 && (m.SpecTier == "protocol" || len(invKind) > 0) {
				if !slices.ContainsFunc(pc.properties, func(p string) bool { return invKind[p] == "liveness" }) {
					rep.errf("module %s: %s sets expect_liveness=true but declares no liveness PROPERTY (only action/safety properties)", m.Name, c.Cfg)
				}
			}
			allEscapeReachable := true
			if len(allAllows) > 0 {
				reachable := collectReachableTLAIdents(tlaOps[m.Name], pc.spec, pc.init, pc.next)
				for a := range allAllows {
					if reachable[a] {
						usedAllows[a] = true
					}
				}
				for _, eh := range m.EscapeHatches {
					if !reachable[eh] {
						allEscapeReachable = false
						if c.Role == "no_escape" {
							rep.errf("module %s: no_escape config %s does not transitively reference escape_hatch %q in its active SPECIFICATION/NEXT", m.Name, c.Cfg, eh)
						}
					}
				}
			}
			for b := range bugs {
				if val, ok := pc.constants[b]; !ok || val != "FALSE" {
					rep.errf("module %s: normative config %s must set %s = FALSE (got %q)", m.Name, c.Cfg, b, val)
				}
			}
			if len(m.EscapeHatches) > 0 && allConstantsFalse(pc.constants, m.EscapeHatches) && allEscapeReachable {
				hasNoEscapeCfg = true
			}
			if c.Role == "no_escape" && len(m.EscapeHatches) > 0 && !allConstantsFalse(pc.constants, m.EscapeHatches) {
				rep.errf("module %s: %s has role=no_escape but does not set all escape_hatches (%v) to FALSE", m.Name, c.Cfg, m.EscapeHatches)
			}
		}
		if !hasNoEscapeCfg {
			rep.errf("module %s: declares escape_hatches %v but has no normative config disabling all of them (deadlock-masking risk)", m.Name, m.EscapeHatches)
		}
		for _, a := range sortedKeys(allAllows) {
			if !usedAllows[a] {
				rep.errf("module %s: Allow* constant %q is never transitively referenced by any normative config's active SPECIFICATION/NEXT", m.Name, a)
			}
		}
		for _, ce := range tlacov.AuditDirectives(m.Name, raw, validCfgs, validConsts).Errors {
			rep.errf("%s", ce)
		}
		var safetyInvs []string
		for name, k := range invKind {
			if k == "safety" {
				safetyInvs = append(safetyInvs, name)
			}
		}
		for _, te := range tlaaudit.CheckTypeOKShadowing(m.Name, raw, safetyInvs, tlaOps[m.Name]) {
			rep.errf("%s", te)
		}
		for _, me := range tlaaudit.ValidateModuleMetadata(repoRoot, m.Name, m.OwnedGoFiles, m.SharedSeamFiles, m.AssumptionSources, m.RefinementContract, m.DelegatedToGo) {
			rep.errf("%s", me)
		}
		auditProtocolTier(repoRoot, &rep, manifest.Policies, manifest.LegacyOverrides[m.Name], m, raw, clean, cfgRaw, bugs, tlaOps[m.Name], cfgProps, gapByID, testCache)
	}
	rep.NormativeConfigs = normCount
	for modName := range manifest.LegacyOverrides {
		if _, ok := modByName[modName]; !ok {
			rep.errf("legacy_overrides: unknown module %q", modName)
		}
	}
	exLedger := tlaaudit.AuditExemptions(allSpecFiles, manifest.ExemptionLimits)
	rep.ExemptionLedger = &exLedger
	for _, ee := range exLedger.Errors {
		rep.errf("%s", ee)
	}

	auditDefects(repoRoot, &rep, manifest, modByName, gapByID, tlaBugs, tlaOps, propEscapeREs, expectedFiles, testCache)
	auditDiskBijection(repoRoot, &rep, expectedFiles)
	auditBoundaryGaps(repoRoot, &rep, manifest, modByName, testCache)
	auditMutationProbes(&rep, manifest, modByName, tlaRaw)
	auditDriftAndMarkers(repoRoot, &rep, manifest, modByName, expectedFiles)
	auditReadmeSync(repoRoot, &rep, modByName, expectedFiles, manifest.Policies.ForbidLineRefsInProtocol)
	auditStateContracts(repoRoot, &rep, modByName, gapByID)
	auditHygiene(repoRoot, &rep)

	if opts.diffBase != "" {
		auditDiffGate(repoRoot, &rep, manifest, opts)
	}
	if opts.strict {
		for _, id := range rep.OpenDefects {
			rep.errf("strict: open defect %s", id)
		}
		for _, id := range rep.OpenBoundaryGaps {
			rep.errf("strict: open boundary gap %s", id)
		}
		for _, id := range rep.OpenDriftItems {
			rep.errf("strict: open drift item %s", id)
		}
	}
	slices.Sort(rep.Errors)
	slices.Sort(rep.Warnings)
	slices.Sort(rep.Infos)
	slices.Sort(rep.OpenDefects)
	slices.Sort(rep.OpenBoundaryGaps)
	slices.Sort(rep.OpenDriftItems)
	rep.OK = len(rep.Errors) == 0
	return rep
}

func auditAllowConstants(rep *auditReport, m ModuleSpec, clean string) {
	found := make(map[string]bool)
	for _, a := range allowIdentRE.FindAllString(clean, -1) {
		found[a] = true
	}
	registered := make(map[string]string)
	for _, a := range m.EscapeHatches {
		if prev, dup := registered[a]; dup {
			rep.errf("module %s: Allow* constant %q duplicated in escape_hatches (already in %s)", m.Name, a, prev)
		}
		registered[a] = "escape_hatches"
		if !found[a] {
			rep.errf("module %s: escape_hatches entry %q not found in %s", m.Name, a, m.TLA)
		}
	}
	for _, a := range m.NonEscapeAllowConsts {
		if prev, dup := registered[a]; dup {
			rep.errf("module %s: Allow* constant %q listed in both non_escape_allow_constants and %s", m.Name, a, prev)
		}
		registered[a] = "non_escape_allow_constants"
		if !found[a] {
			rep.errf("module %s: non_escape_allow_constants entry %q not found in %s", m.Name, a, m.TLA)
		}
	}
	for _, a := range sortedKeys(found) {
		if _, ok := registered[a]; !ok {
			rep.errf("module %s: unregistered Allow* constant %q in %s (classify in escape_hatches or non_escape_allow_constants)", m.Name, a, m.TLA)
		}
	}
}

func auditFairness(rep *auditReport, m ModuleSpec, clean string, ops map[string]string, forbidSF bool, faultRE *regexp.Regexp) {
	if forbidSF {
		for i, line := range strings.Split(clean, "\n") {
			if sfRE.MatchString(line) {
				rep.errf("module %s (%s:%d): forbidden strong fairness SF_ detected", m.Name, m.TLA, i+1)
			}
		}
	}
	if faultRE == nil {
		return
	}
	for _, loc := range wfStartRE.FindAllStringIndex(clean, -1) {
		openIdx, closeIdx, ok := findWFCallExpr(clean, loc[1])
		if !ok {
			continue
		}
		end := len(clean)
		exprEnd := len(clean)
		if closeIdx >= 0 {
			end = closeIdx + 1
			exprEnd = closeIdx
		}
		full := clean[loc[0]:end]
		expr := clean[openIdx+1 : exprEnd]
		ln := 1 + strings.Count(clean[:loc[0]], "\n")
		collapsed := strings.Join(strings.Fields(full), " ")
		matchExemption := func() bool {
			for _, ex := range m.AllowedFaultFairness {
				if ex.Substring != "" && (strings.Contains(full, ex.Substring) || strings.Contains(collapsed, strings.Join(strings.Fields(ex.Substring), " "))) {
					if strings.TrimSpace(ex.Rationale) == "" {
						rep.errf("module %s: allowed_fault_fairness %q missing rationale", m.Name, ex.Substring)
					}
					return true
				}
			}
			return false
		}
		if faultRE.MatchString(expr) {
			if !matchExemption() {
				rep.errf("module %s (%s:%d): unallowlisted fault/error WF_ fairness %q", m.Name, m.TLA, ln, collapsed)
			}
			continue
		}
		if matchExemption() {
			continue
		}
		if hits := findCompositeWrapperFaultOps(expr, ops, faultRE); len(hits) > 0 {
			rep.infof("module %s (%s:%d): composite WF_ fairness %q expands to fault-named action(s) %v (verify post-fault drain / non-spontaneous)", m.Name, m.TLA, ln, collapsed, hits)
		}
	}
}

func isASCIIIdentStart(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || b == '_'
}

func isASCIIIdentPart(b byte) bool {
	return isASCIIIdentStart(b) || (b >= '0' && b <= '9')
}

func skipTLAString(s string, quoteIdx int) int {
	for i := quoteIdx + 1; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == '"' {
			return i
		}
	}
	return len(s) - 1
}

func findBalancedAngleTupleEnd(s string, openIdx int) int {
	depth := 0
	for i := openIdx; i+1 < len(s); i++ {
		if s[i] == '"' {
			i = skipTLAString(s, i)
			continue
		}
		if s[i] == '<' && s[i+1] == '<' {
			depth++
			i++
			continue
		}
		if s[i] == '>' && s[i+1] == '>' {
			depth--
			i++
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func findWFCallExpr(s string, wfEnd int) (openIdx, closeIdx int, ok bool) {
	i := wfEnd
	switch {
	case strings.HasPrefix(s[i:], "<<"):
		end := findBalancedAngleTupleEnd(s, i)
		if end < 0 {
			return 0, 0, false
		}
		i = end + 1
	case i < len(s) && s[i] == '(':
		end := findBalancedParenEnd(s, i)
		if end < 0 {
			return 0, 0, false
		}
		i = end + 1
	case i < len(s) && isASCIIIdentStart(s[i]):
		for i < len(s) && isASCIIIdentPart(s[i]) {
			i++
		}
	default:
		return 0, 0, false
	}
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	if i >= len(s) || s[i] != '(' {
		return 0, 0, false
	}
	return i, findBalancedParenEnd(s, i), true
}

func findBalancedParenEnd(s string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(s); i++ {
		switch s[i] {
		case '"':
			i = skipTLAString(s, i)
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func opRHS(def string) string {
	if _, rhs, ok := strings.Cut(def, "=="); ok {
		return rhs
	}
	return def
}

func collectReachableTLAIdents(ops map[string]string, roots ...string) map[string]bool {
	seen := make(map[string]bool)
	stack := make([]string, 0, len(roots))
	for _, r := range roots {
		if r = strings.TrimSpace(r); r != "" {
			stack = append(stack, r)
		}
	}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		if def, ok := ops[cur]; ok {
			for _, tok := range tlaIdentTokenRE.FindAllString(opRHS(def), -1) {
				if !seen[tok] {
					stack = append(stack, tok)
				}
			}
		}
	}
	return seen
}

func splitIdentWords(ident string) []string {
	runes := []rune(ident)
	var words []string
	for i := 0; i < len(runes); {
		r := runes[i]
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			i++
			continue
		}
		start := i
		switch {
		case unicode.IsDigit(r):
			for i < len(runes) && unicode.IsDigit(runes[i]) {
				i++
			}
		case unicode.IsUpper(r):
			for i < len(runes) && unicode.IsUpper(runes[i]) {
				i++
			}
			if i-start > 1 && i < len(runes) && unicode.IsLower(runes[i]) {
				i--
			} else if i-start == 1 {
				for i < len(runes) && unicode.IsLower(runes[i]) {
					i++
				}
			}
		default:
			for i < len(runes) && unicode.IsLower(runes[i]) {
				i++
			}
		}
		words = append(words, string(runes[start:i]))
	}
	return words
}

func hasCamelFaultToken(ident string, faultRE *regexp.Regexp) bool {
	return slices.ContainsFunc(splitIdentWords(ident), faultRE.MatchString)
}

func findCompositeWrapperFaultOps(expr string, ops map[string]string, faultRE *regexp.Regexp) []string {
	seen := make(map[string]bool)
	hits := make(map[string]bool)
	stack := tlaIdentTokenRE.FindAllString(expr, -1)
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		def, ok := ops[cur]
		if !ok {
			continue
		}
		if hasCamelFaultToken(cur, faultRE) {
			hits[cur] = true
		}
		rhs := opRHS(def)
		if !strings.Contains(rhs, "'") && !strings.Contains(rhs, "UNCHANGED") && strings.Contains(rhs, `\/`) {
			for _, tok := range tlaIdentTokenRE.FindAllString(rhs, -1) {
				if !seen[tok] {
					stack = append(stack, tok)
				}
			}
		}
	}
	return sortedKeys(hits)
}

func auditModuleGoAndSurface(repoRoot string, rep *auditReport, m ModuleSpec, checkHashes bool, globalOwned, globalSurface map[string]string) {
	allowedSet := make(map[string]bool, len(m.OwnedGoFiles)+len(m.SharedSeamFiles))
	ownedSet := make(map[string]bool, len(m.OwnedGoFiles))
	for _, f := range m.OwnedGoFiles {
		if prev, dup := globalOwned[f]; dup {
			rep.errf("module %s: owned_go_files entry %s is already owned by %s (must be disjoint)", m.Name, f, prev)
		} else {
			globalOwned[f] = m.Name
		}
		ownedSet[f] = true
		allowedSet[f] = true
		abs := filepath.Join(repoRoot, filepath.FromSlash(f))
		if !pathExists(abs) {
			rep.errf("module %s: owned_go_files entry missing on disk: %s", m.Name, f)
		}
	}
	for _, f := range m.SharedSeamFiles {
		if ownedSet[f] {
			rep.errf("module %s: shared_seam_files entry %s is already in owned_go_files", m.Name, f)
			continue
		}
		allowedSet[f] = true
		abs := filepath.Join(repoRoot, filepath.FromSlash(f))
		if !pathExists(abs) {
			rep.errf("module %s: shared_seam_files entry missing on disk: %s", m.Name, f)
		}
	}
	if len(m.ContractSurface) == 0 {
		rep.errf("module %s: contract_surface must declare at least one Go contract file", m.Name)
	}
	surfaceSet := make(map[string]bool, len(m.ContractSurface))
	for _, cs := range m.ContractSurface {
		if surfaceSet[cs.File] {
			rep.errf("module %s: duplicate contract_surface entry for %s", m.Name, cs.File)
			continue
		}
		surfaceSet[cs.File] = true
		if prev, dup := globalSurface[cs.File]; dup {
			rep.errf("module %s: contract_surface file %s is already hashed by %s", m.Name, cs.File, prev)
		} else {
			globalSurface[cs.File] = m.Name
		}
		if !allowedSet[cs.File] {
			rep.errf("module %s: contract_surface file %s must appear in owned_go_files or shared_seam_files", m.Name, cs.File)
			continue
		}
		if !pathExists(filepath.Join(repoRoot, filepath.FromSlash(cs.File))) {
			continue
		}
		got, err := hashContractSurfaceSpec(repoRoot, cs)
		if err != nil {
			rep.errf("module %s: contract_surface %s: %v", m.Name, cs.File, err)
			continue
		}
		if checkHashes {
			want, ok := m.ContractSurfaceSHA256[cs.File]
			if !ok || want == "" {
				rep.errf("module %s: missing contract_surface_sha256 for %s (run gate update-hashes --module=%s)", m.Name, cs.File, m.Name)
				continue
			}
			rep.HashesChecked++
			if got != want {
				rep.errf("module %s: contract-surface AST drift in %s (enum/type/signature changed; review %s and run gate update-hashes --module=%s)", m.Name, cs.File, m.TLA, m.Name)
			}
		}
	}
	for f := range m.ContractSurfaceSHA256 {
		if !surfaceSet[f] {
			rep.errf("module %s: stale contract_surface_sha256 key %s not in contract_surface", m.Name, f)
		}
	}
}

func auditProtocolTier(
	repoRoot string,
	rep *auditReport,
	pol Policies,
	ov tlaaudit.LegacyOverride,
	m ModuleSpec,
	raw, clean string,
	cfgRaw map[string]string,
	bugs map[string]bool,
	ops map[string]string,
	cfgProps map[string]bool,
	gapByID map[string]BoundaryGap,
	testCache map[string]map[string]bool,
) {
	if m.SpecTier != "protocol" && m.SpecTier != "legacy_detailed" {
		rep.errf("module %s: invalid spec_tier %q (want protocol or legacy_detailed)", m.Name, m.SpecTier)
		return
	}
	invByName := make(map[string]bool, len(m.Invariants))
	for _, ic := range m.Invariants {
		if invByName[ic.Name] {
			rep.errf("module %s: duplicate invariant contract %q", m.Name, ic.Name)
		}
		invByName[ic.Name] = true
		if ic.Kind != "safety" && ic.Kind != "liveness" && ic.Kind != "action" {
			rep.errf("module %s: invariant %q has invalid kind %q (want safety|liveness|action)", m.Name, ic.Name, ic.Kind)
		}
		if _, ok := ops[ic.Name]; !ok {
			rep.errf("module %s: invariant contract %q not defined in %s", m.Name, ic.Name, m.TLA)
		}
		if len(ic.GoTests) == 0 && ic.GoTestGapID == "" {
			rep.errf("module %s: invariant contract %q must list at least one go_tests entry or go_test_gap_id", m.Name, ic.Name)
		}
		if ic.GoTestGapID != "" {
			if _, ok := gapByID[ic.GoTestGapID]; !ok {
				rep.errf("module %s: invariant contract %q go_test_gap_id %q not found in boundary_gaps", m.Name, ic.Name, ic.GoTestGapID)
			}
		}
		for _, ref := range ic.GoTests {
			verifyGoTestRef(repoRoot, rep, "invariant "+m.Name+"."+ic.Name, ref, testCache)
		}
	}
	if m.SpecTier != "protocol" {
		return
	}
	if !hasRefinementMappingComment(raw) {
		rep.errf("module %s: protocol-tier %s must contain a Refinement Mapping header comment", m.Name, m.TLA)
	}
	if pol.ForbidBugTogglesInProto && len(bugs) > 0 {
		rep.errf("module %s: protocol-tier %s must not contain Bug* toggles (found %v)", m.Name, m.TLA, sortedKeys(bugs))
	}
	if pol.ForbidLineRefsInProtocol {
		checkLineRefs(rep, m.Name, m.TLA, raw)
		for _, cfg := range sortedStringMapKeys(cfgRaw) {
			checkLineRefs(rep, m.Name, cfg, cfgRaw[cfg])
		}
	}
	maxLines, maxVars, maxCfgs := tlaaudit.EffectiveSoftBudgets(pol.MaxProtocolTLALines, pol.MaxProtocolTLAVars, pol.MaxProtocolNormativeCfgs, ov)
	if eff := countEffectiveTLALines(clean); maxLines > 0 && eff > maxLines {
		rep.warnf("module %s: protocol-tier %s has %d effective code lines (soft budget <= %d)", m.Name, m.TLA, eff, maxLines)
	}
	if nv := countTLAVariables(clean); maxVars > 0 && nv > maxVars {
		rep.warnf("module %s: protocol-tier %s declares %d VARIABLES (soft budget <= %d)", m.Name, m.TLA, nv, maxVars)
	}
	if maxCfgs > 0 && len(m.Configs) > maxCfgs {
		rep.warnf("module %s: protocol-tier has %d normative configs (soft budget <= %d)", m.Name, len(m.Configs), maxCfgs)
	}
	for _, name := range sortedKeys(cfgProps) {
		if !invByName[name] {
			rep.errf("module %s: protocol-tier normative invariant/property %q missing from manifest invariants list", m.Name, name)
		}
	}
	for _, name := range sortedKeys(invByName) {
		if !cfgProps[name] {
			rep.errf("module %s: invariant contract %q is not referenced by any normative .cfg", m.Name, name)
		}
	}
}

func auditCfgCommon(rep *auditReport, mod, cfg string, pc parsedCfg, forbidDeadlock bool, ops map[string]string, propEscapeREs []*regexp.Regexp) {
	if pc.spec == "" && (pc.init == "" || pc.next == "") {
		rep.errf("module %s: %s must specify SPECIFICATION or both INIT and NEXT", mod, cfg)
	}
	if len(pc.invariants) == 0 {
		rep.errf("module %s: %s declares zero INVARIANT/INVARIANTS", mod, cfg)
	}
	if forbidDeadlock && strings.EqualFold(strings.TrimSpace(pc.checkDeadlock), "FALSE") {
		rep.errf("module %s: %s sets CHECK_DEADLOCK FALSE (forbidden)", mod, cfg)
	}
	for _, pe := range tlaaudit.CheckPruningDirectives(mod, cfg, pc.pruning) {
		rep.errf("%s", pe)
	}
	for _, p := range pc.properties {
		body, ok := ops[p]
		if !ok {
			rep.errf("module %s: %s references undefined PROPERTY %q", mod, cfg, p)
			continue
		}
		for _, re := range propEscapeREs {
			if re.MatchString(body) {
				rep.errf("module %s: %s PROPERTY %q matches forbidden escape disjunction %s", mod, cfg, p, re.String())
			}
		}
	}
}

func auditDefects(
	repoRoot string,
	rep *auditReport,
	manifest Manifest,
	modByName map[string]ModuleSpec,
	gapByID map[string]BoundaryGap,
	tlaBugs map[string]map[string]bool,
	tlaOps map[string]map[string]string,
	propEscapeREs []*regexp.Regexp,
	expectedFiles map[string]bool,
	testCache map[string]map[string]bool,
) {
	activeCount := 0
	retiredCount := 0
	registeredToggles := make(map[string]map[string]bool)
	for _, d := range manifest.Defects {
		if _, ok := modByName[d.Module]; !ok {
			rep.errf("defect %s: unknown module %q", d.ID, d.Module)
			continue
		}
		if d.Status == "retired" {
			retiredCount++
			if d.Cfg != "" || d.Toggle != "" {
				rep.errf("defect %s: retired defect must omit cfg and toggle (got cfg=%q toggle=%q)", d.ID, d.Cfg, d.Toggle)
			}
			if len(d.GoTests) == 0 {
				rep.errf("defect %s: retired defect must list at least one AST-verified go_tests entry", d.ID)
			}
			for _, ref := range d.GoTests {
				verifyGoTestRef(repoRoot, rep, "defect "+d.ID, ref, testCache)
			}
			continue
		}
		activeCount++
		expectedFiles[d.Cfg] = true
		if registeredToggles[d.Module] == nil {
			registeredToggles[d.Module] = make(map[string]bool)
		}
		if registeredToggles[d.Module][d.Toggle] {
			rep.errf("defect %s: duplicate toggle %q in module %s", d.ID, d.Toggle, d.Module)
		}
		registeredToggles[d.Module][d.Toggle] = true
		if !tlaBugs[d.Module][d.Toggle] {
			rep.errf("defect %s: toggle %q not found in %s.tla", d.ID, d.Toggle, d.Module)
		}
		if d.ExpectedExitCode != 11 && d.ExpectedExitCode != 12 && d.ExpectedExitCode != 13 {
			rep.errf("defect %s: expected_exit_code must be 11, 12, or 13 (got %d)", d.ID, d.ExpectedExitCode)
		}
		pc, err := loadAndParseCfg(filepath.Join(repoRoot, tlaDirRelPath, d.Cfg))
		if err != nil {
			rep.errf("defect %s: %s: %v", d.ID, d.Cfg, err)
			continue
		}
		auditCfgCommon(rep, d.Module, d.Cfg, pc, manifest.Policies.ForbidDeadlockFlag, tlaOps[d.Module], propEscapeREs)
		var trueToggles []string
		for b := range tlaBugs[d.Module] {
			val, ok := pc.constants[b]
			if !ok {
				rep.errf("defect %s: %s omits toggle %s", d.ID, d.Cfg, b)
				continue
			}
			if val == "TRUE" {
				trueToggles = append(trueToggles, b)
			} else if val != "FALSE" {
				rep.errf("defect %s: %s sets %s=%q (must be TRUE/FALSE)", d.ID, d.Cfg, b, val)
			}
		}
		if len(trueToggles) != 1 || trueToggles[0] != d.Toggle {
			rep.errf("defect %s: %s must enable only %s (got %v)", d.ID, d.Cfg, d.Toggle, trueToggles)
		}
		switch d.Status {
		case "resolved":
			if len(d.GoTests) == 0 && d.GoTestGapID == "" {
				rep.errf("defect %s: resolved defect must list at least one go_tests entry or go_test_gap_id", d.ID)
			}
			if d.GoTestGapID != "" {
				if _, ok := gapByID[d.GoTestGapID]; !ok {
					rep.errf("defect %s: go_test_gap_id %q not found in boundary_gaps", d.ID, d.GoTestGapID)
				}
			}
		case "open":
			rep.OpenDefects = append(rep.OpenDefects, fmt.Sprintf("%s (%s/%s)", d.ID, d.Module, d.Toggle))
		case "contract_guard":
		default:
			rep.errf("defect %s: invalid status %q", d.ID, d.Status)
		}
		for _, ref := range d.GoTests {
			verifyGoTestRef(repoRoot, rep, "defect "+d.ID, ref, testCache)
		}
	}
	rep.BugConfigs = activeCount
	rep.RetiredDefects = retiredCount
	if activeCount > manifest.Policies.MaxLegacyBugToggles {
		rep.errf("active legacy bug toggle count=%d exceeds ratchet max_legacy_bug_toggles=%d (do not add new Bug* toggles)", activeCount, manifest.Policies.MaxLegacyBugToggles)
	}
	for mod, bugs := range tlaBugs {
		for b := range bugs {
			if !registeredToggles[mod][b] {
				rep.errf("module %s: Bug toggle %q exists in .tla but is not registered in manifest.defects", mod, b)
			}
		}
	}
}

func auditDiskBijection(repoRoot string, rep *auditReport, expected map[string]bool) {
	entries, err := os.ReadDir(filepath.Join(repoRoot, tlaDirRelPath))
	if err != nil {
		rep.errf("read %s: %v", tlaDirRelPath, err)
		return
	}
	onDisk := make(map[string]bool)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			rep.errf("unexpected directory inside %s: %s", tlaDirRelPath, name)
			continue
		}
		if strings.HasSuffix(name, ".go") {
			rep.errf("forbidden .go file inside %s: %s", tlaDirRelPath, name)
			continue
		}
		if strings.HasSuffix(name, ".tla") || strings.HasSuffix(name, ".cfg") {
			onDisk[name] = true
			if !expected[name] {
				rep.errf("unregistered file in %s: %s (add to manifest.json)", tlaDirRelPath, name)
			}
		}
	}
	for f := range expected {
		if !onDisk[f] {
			rep.errf("manifest references missing file %s/%s", tlaDirRelPath, f)
		}
	}
}

func auditBoundaryGaps(repoRoot string, rep *auditReport, manifest Manifest, modByName map[string]ModuleSpec, testCache map[string]map[string]bool) {
	for _, g := range manifest.BoundaryGaps {
		if _, ok := modByName[g.Module]; !ok {
			rep.errf("boundary_gap %s: unknown module %q", g.ID, g.Module)
		}
		for _, loc := range g.Locations {
			if !pathExists(filepath.Join(repoRoot, filepath.FromSlash(loc))) {
				rep.errf("boundary_gap %s: location missing on disk: %s", g.ID, loc)
			}
		}
		switch g.Status {
		case "open":
			if strings.TrimSpace(g.Remediation) == "" {
				rep.errf("boundary_gap %s: open gap must declare remediation", g.ID)
			}
			rep.OpenBoundaryGaps = append(rep.OpenBoundaryGaps, fmt.Sprintf("%s [%s] (%s)", g.ID, g.Severity, g.Module))
		case "covered":
			if len(g.CoveringTests) == 0 {
				rep.errf("boundary_gap %s: covered gap must list covering_tests", g.ID)
			}
			for _, ref := range g.CoveringTests {
				verifyGoTestRef(repoRoot, rep, "boundary_gap "+g.ID, ref, testCache)
			}
		case "accepted_non_goal":
			if strings.TrimSpace(g.Rationale) == "" {
				rep.errf("boundary_gap %s: accepted_non_goal must declare rationale", g.ID)
			}
		default:
			rep.errf("boundary_gap %s: invalid status %q", g.ID, g.Status)
		}
	}
}

func auditMutationProbes(rep *auditReport, manifest Manifest, modByName map[string]ModuleSpec, tlaRaw map[string]string) {
	rep.MutationProbes = len(manifest.MutationProbes)
	seen := make(map[string]bool)
	countByMod := make(map[string]int)
	spansCache := make(map[string]map[string][][2]int, len(tlaRaw))
	for _, mp := range manifest.MutationProbes {
		if seen[mp.ID] {
			rep.errf("duplicate mutation_probe id %q", mp.ID)
		}
		seen[mp.ID] = true
		m, ok := modByName[mp.Module]
		if !ok {
			rep.errf("mutation_probe %s: unknown module %q", mp.ID, mp.Module)
			continue
		}
		countByMod[mp.Module]++
		if mp.Find == "" || mp.Find == mp.Replace {
			rep.errf("mutation_probe %s: find must be non-empty and differ from replace", mp.ID)
		}
		if mp.ExpectedExitCode != 11 && mp.ExpectedExitCode != 12 && mp.ExpectedExitCode != 13 {
			rep.errf("mutation_probe %s: expected_exit_code must be 11, 12, or 13 (got %d)", mp.ID, mp.ExpectedExitCode)
		}
		if mp.ExpectedViolation != "" && strings.TrimSpace(mp.ExpectedViolation) == "" {
			rep.errf("mutation_probe %s: expected_violation must not be whitespace-only", mp.ID)
		}
		cfgOK := slices.ContainsFunc(m.Configs, func(c ConfigSpec) bool { return c.Cfg == mp.Cfg })
		if !cfgOK {
			rep.errf("mutation_probe %s: cfg %q is not a normative config of %s", mp.ID, mp.Cfg, mp.Module)
		}
		haystack := tlaRaw[mp.Module]
		scope := m.TLA
		if mp.Operator != "" {
			spans, cached := spansCache[mp.Module]
			if !cached {
				spans = extractTopLevelOpSpans(haystack)
				spansCache[mp.Module] = spans
			}
			sp := spans[mp.Operator]
			if len(sp) != 1 {
				rep.errf("mutation_probe %s: operator %q matched %d definitions in %s (want 1)", mp.ID, mp.Operator, len(sp), m.TLA)
				continue
			}
			haystack = haystack[sp[0][0]:sp[0][1]]
			scope = m.TLA + ":" + mp.Operator
		}
		cnt := strings.Count(haystack, mp.Find)
		if cnt != 1 {
			rep.errf("mutation_probe %s: find snippet matched %d times in %s (must match exactly 1)", mp.ID, cnt, scope)
		}
	}
	if manifest.Policies.MinMutationProbesPerMod > 0 {
		for _, m := range manifest.Modules {
			if countByMod[m.Name] < manifest.Policies.MinMutationProbesPerMod {
				rep.errf("module %s: has %d mutation probes (min required: %d)", m.Name, countByMod[m.Name], manifest.Policies.MinMutationProbesPerMod)
			}
		}
	}
}

func auditDriftAndMarkers(repoRoot string, rep *auditReport, manifest Manifest, modByName map[string]ModuleSpec, expectedFiles map[string]bool) {
	type driftKey struct{ file, marker string }
	ledgerByKey := make(map[driftKey]DriftEntry)
	ledgerMatched := make(map[driftKey]bool)
	for _, de := range manifest.DriftLedger {
		if _, ok := modByName[de.Module]; !ok {
			rep.errf("drift_ledger %s: unknown module %q", de.ID, de.Module)
		}
		if de.Status == "open" {
			k := driftKey{file: filepath.ToSlash(de.File), marker: strings.ToLower(de.Marker)}
			ledgerByKey[k] = de
			rep.OpenDriftItems = append(rep.OpenDriftItems, fmt.Sprintf("%s (%s: %q)", de.ID, de.File, de.Marker))
		} else if de.Status != "resolved" {
			rep.errf("drift_ledger %s: invalid status %q", de.ID, de.Status)
		}
	}

	for fname := range expectedFiles {
		rel := filepath.ToSlash(filepath.Join(tlaDirRelPath, fname))
		data, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		lower := strings.ToLower(string(data))
		for _, marker := range manifest.Policies.StaleOpenMarkers {
			ml := strings.ToLower(marker)
			if !strings.Contains(lower, ml) {
				continue
			}
			k := driftKey{file: rel, marker: ml}
			if _, tracked := ledgerByKey[k]; tracked {
				ledgerMatched[k] = true
			} else {
				rep.errf("untracked stale marker %q in %s (update spec or track in drift_ledger)", marker, rel)
			}
		}
	}
	for k, de := range ledgerByKey {
		if !ledgerMatched[k] {
			rep.errf("drift_ledger %s (%s: %q) is marked open but marker no longer appears in file", de.ID, de.File, de.Marker)
		}
	}
}

func auditReadmeSync(repoRoot string, rep *auditReport, modByName map[string]ModuleSpec, expectedFiles map[string]bool, forbidLineRefs bool) {
	data, err := os.ReadFile(filepath.Join(repoRoot, tlaReadmeRelPath))
	if err != nil {
		rep.errf("read %s: %v", tlaReadmeRelPath, err)
		return
	}
	text := string(data)
	if forbidLineRefs {
		for _, le := range tlaaudit.CheckLineRefs("README", tlaReadmeRelPath, text) {
			rep.errf("%s", le)
		}
	}
	for _, m := range modByName {
		if !strings.Contains(text, m.TLA) {
			rep.errf("%s does not mention registered module file %s", tlaReadmeRelPath, m.TLA)
		}
	}
	for _, match := range tlaRefTokenRE.FindAllStringSubmatch(text, -1) {
		tok := match[1]
		if moduleForTLAFile(tok, modByName) != "" && !expectedFiles[tok] {
			rep.errf("%s references unregistered module file %s", tlaReadmeRelPath, tok)
		}
	}
}

func auditStateContracts(repoRoot string, rep *auditReport, modByName map[string]ModuleSpec, gapByID map[string]BoundaryGap) {
	sc, err := loadJSON[StateContracts](filepath.Join(repoRoot, stateContractsRelPath))
	if err != nil {
		rep.errf("load %s: %v", stateContractsRelPath, err)
		return
	}
	if sc.SchemaVersion != 1 {
		rep.errf("unsupported state_contracts schema_version=%d", sc.SchemaVersion)
	}
	pkgFuncsCache := make(map[string]map[string]pkgFuncInfo)
	for _, s := range sc.Structs {
		rep.StructsChecked++
		if _, ok := modByName[s.Module]; !ok {
			rep.errf("state_contract %s: unknown module %q", s.ID, s.Module)
		}
		abs := filepath.Join(repoRoot, filepath.FromSlash(s.File))
		astFields, fErr := extractStructFields(abs, s.Struct)
		if fErr != nil {
			rep.errf("state_contract %s: %v", s.ID, fErr)
			continue
		}
		dir := filepath.Dir(abs)
		pkgFuncs, ok := pkgFuncsCache[dir]
		if !ok {
			pkgFuncs, err = extractPkgCallGraph(dir)
			if err != nil {
				rep.errf("state_contract %s: parse package %s: %v", s.ID, filepath.Dir(s.File), err)
				continue
			}
			pkgFuncsCache[dir] = pkgFuncs
		}
		registered := make(map[string]bool)
		for _, bf := range s.BaselineFields {
			if registered[bf] {
				rep.errf("state_contract %s: duplicate baseline field %q", s.ID, bf)
			}
			registered[bf] = true
			if !astFields[bf] {
				rep.errf("state_contract %s: stale baseline field %q not present on %s", s.ID, bf, s.Struct)
			}
		}
		for wf, matrix := range s.WatchedFields {
			if registered[wf] {
				rep.errf("state_contract %s: field %q listed in both baseline_fields and watched_fields", s.ID, wf)
			}
			registered[wf] = true
			if !astFields[wf] {
				rep.errf("state_contract %s: stale watched field %q not present on %s", s.ID, wf, s.Struct)
			}
			for _, ax := range s.Axes {
				val, present := matrix[ax]
				if !present {
					rep.errf("state_contract %s.%s: missing symmetry axis %q", s.ID, wf, ax)
					continue
				}
				switch {
				case strings.HasPrefix(val, "handled:"):
					sym := strings.TrimPrefix(val, "handled:")
					if _, exists := pkgFuncs[sym]; !exists {
						rep.errf("state_contract %s.%s[%s]: handled symbol %q not declared in %s", s.ID, wf, ax, sym, filepath.Dir(s.File))
					} else if !funcReachesField(pkgFuncs, sym, wf) {
						rep.errf("state_contract %s.%s[%s]: handled symbol %q never references field %q (even transitively in %s)", s.ID, wf, ax, sym, wf, filepath.Dir(s.File))
					}
				case strings.HasPrefix(val, "n/a:"):
					if strings.TrimSpace(strings.TrimPrefix(val, "n/a:")) == "" {
						rep.errf("state_contract %s.%s[%s]: n/a entry requires a reason", s.ID, wf, ax)
					}
				case strings.HasPrefix(val, "open:"):
					gid := strings.TrimPrefix(val, "open:")
					if _, exists := gapByID[gid]; !exists {
						rep.errf("state_contract %s.%s[%s]: open gap %q not found in boundary_gaps", s.ID, wf, ax, gid)
					}
				default:
					rep.errf("state_contract %s.%s[%s]: value %q must start with handled:, n/a:, or open:", s.ID, wf, ax, val)
				}
			}
			for ax := range matrix {
				if !slices.Contains(s.Axes, ax) {
					rep.errf("state_contract %s.%s: unknown symmetry axis %q", s.ID, wf, ax)
				}
			}
		}
		for af := range astFields {
			if !registered[af] {
				rep.errf("state_contract %s: unregistered field %q on %s (add to watched_fields with symmetry matrix or baseline_fields)", s.ID, af, s.Struct)
			}
		}
	}
}

func auditHygiene(repoRoot string, rep *auditReport) {
	for _, rel := range []string{"states", "docs/tla/states"} {
		if pathExists(filepath.Join(repoRoot, filepath.FromSlash(rel))) {
			rep.errf("stray TLC artifact directory: %s", rel)
		}
	}
	_ = filepath.WalkDir(filepath.Join(repoRoot, tlaDirRelPath), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.Contains(name, "_TTrace_") || strings.HasSuffix(name, ".jar") {
			rel, _ := filepath.Rel(repoRoot, p)
			rep.errf("stray TLC artifact file: %s", filepath.ToSlash(rel))
		}
		return nil
	})
}

func auditDiffGate(repoRoot string, rep *auditReport, manifest Manifest, opts auditOptions) {
	out, err := captureCmd(repoRoot, "git", "diff", "--numstat", opts.diffBase)
	if err != nil {
		rep.errf("diff-gate git diff --numstat %s: %v", opts.diffBase, err)
		return
	}
	touchedRubric := evaluateDiffNumstat(rep, manifest, opts, out)
	var baseManifest *Manifest
	if baseRaw, bErr := captureCmd(repoRoot, "git", "show", opts.diffBase+":"+manifestRelPath); bErr == nil {
		var bm Manifest
		dec := json.NewDecoder(strings.NewReader(baseRaw))
		dec.DisallowUnknownFields()
		if jsonErr := dec.Decode(&bm); jsonErr == nil {
			baseManifest = &bm
		}
	}
	if touchedRubric {
		patch, pErr := captureCmd(repoRoot, "git", "diff", "-U0", opts.diffBase, "--", manifestRelPath, stateContractsRelPath)
		if pErr == nil {
			evaluateRubricDiff(rep, opts.diffBase, patch)
		}
		if baseManifest != nil {
			evaluateManifestSemanticDiff(rep, opts.diffBase, *baseManifest, manifest)
		}
	}
	auditCfgBudgetShrinkDiff(repoRoot, rep, opts.diffBase, out, baseManifest, manifest)
}

func auditCfgBudgetShrinkDiff(repoRoot string, rep *auditReport, diffBase, numstat string, baseM *Manifest, curM Manifest) {
	changed := map[string]bool{}
	for line := range strings.SplitSeq(strings.TrimSpace(numstat), "\n") {
		if parts := strings.Split(line, "\t"); len(parts) >= 3 {
			changed[filepath.ToSlash(parts[2])] = true
		}
	}
	baseCfgs := map[string]ConfigSpec{}
	if baseM != nil {
		for _, bm := range baseM.Modules {
			for _, bc := range bm.Configs {
				baseCfgs[bc.Cfg] = bc
			}
		}
	}
	for _, m := range curM.Modules {
		for _, c := range m.Configs {
			rel := tlaDirRelPath + "/" + c.Cfg
			if !changed[rel] {
				continue
			}
			baseRaw, err := captureCmd(repoRoot, "git", "show", diffBase+":"+rel)
			if err != nil {
				continue
			}
			curRaw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(rel)))
			if err != nil {
				continue
			}
			bc, hasBase := baseCfgs[c.Cfg]
			floorChanged := hasBase && (!jsonEqual(bc.BudgetFloors, c.BudgetFloors) || !jsonEqual(bc.SetSizeFloors, c.SetSizeFloors) || bc.BudgetNotes != c.BudgetNotes)
			for _, se := range tlaaudit.CheckCfgBudgetShrink(c.Cfg, tlaaudit.ParseCfgConstants(baseRaw), tlaaudit.ParseCfgConstants(string(curRaw)), floorChanged) {
				rep.errf("%s", se)
			}
		}
	}
}

func evaluateDiffNumstat(rep *auditReport, manifest Manifest, opts auditOptions, numstat string) bool {
	ownedByFile := make(map[string][]string)
	seamByFile := make(map[string][]string)
	for _, m := range manifest.Modules {
		for _, f := range m.OwnedGoFiles {
			ownedByFile[f] = append(ownedByFile[f], m.Name)
		}
		for _, f := range m.SharedSeamFiles {
			seamByFile[f] = append(seamByFile[f], m.Name)
		}
	}
	nonTestLines := 0
	touchedOwned := make(map[string]bool)
	touchedSeams := make(map[string]bool)
	touchedOwnedDirs := make(map[string]bool)
	touchedTestDirs := make(map[string]bool)
	touchedRubric := false
	for line := range strings.SplitSeq(strings.TrimSpace(numstat), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 3 {
			continue
		}
		file := filepath.ToSlash(parts[2])
		if file == manifestRelPath || file == stateContractsRelPath {
			touchedRubric = true
		}
		if strings.HasSuffix(file, "_test.go") {
			touchedTestDirs[filepath.ToSlash(filepath.Dir(file))] = true
			continue
		}
		if strings.HasSuffix(file, ".go") {
			a, _ := strconv.Atoi(parts[0])
			d, _ := strconv.Atoi(parts[1])
			nonTestLines += a + d
		}
		if len(ownedByFile[file]) > 0 {
			touchedOwnedDirs[filepath.ToSlash(filepath.Dir(file))] = true
			for _, mod := range ownedByFile[file] {
				touchedOwned[mod] = true
			}
		}
		for _, mod := range seamByFile[file] {
			touchedSeams[mod] = true
		}
	}
	emitBudget := rep.warnf
	if opts.strict {
		emitBudget = rep.errf
	}
	if manifest.Policies.MaxNonTestLinesPerChange > 0 && nonTestLines > manifest.Policies.MaxNonTestLinesPerChange && !opts.allowLargeChange {
		emitBudget("diff-gate: %d non-test Go lines changed vs %s exceeds budget %d (split if cohesive, or pass --allow-large-change)",
			nonTestLines, opts.diffBase, manifest.Policies.MaxNonTestLinesPerChange)
	}
	if manifest.Policies.MaxModulesPerChange > 0 && len(touchedOwned) > manifest.Policies.MaxModulesPerChange && !opts.allowMultiModule {
		mods := sortedKeys(touchedOwned)
		emitBudget("diff-gate: changes touch %d owned TLA+ modules (%s), exceeds budget %d (split if cohesive, or pass --allow-multi-module)",
			len(mods), strings.Join(mods, ", "), manifest.Policies.MaxModulesPerChange)
	}
	if manifest.Policies.RequireTestsOnOwned && len(touchedOwnedDirs) > 0 {
		if len(touchedTestDirs) == 0 {
			rep.errf("diff-gate: owned Go files changed vs %s with zero *_test.go files modified", opts.diffBase)
		} else {
			samePkg := false
			for d := range touchedOwnedDirs {
				if touchedTestDirs[d] {
					samePkg = true
					break
				}
			}
			if !samePkg {
				rep.warnf("diff-gate: owned Go files changed in %s, but modified *_test.go files are in other package(s) (%s)",
					strings.Join(sortedKeys(touchedOwnedDirs), ", "), strings.Join(sortedKeys(touchedTestDirs), ", "))
			}
		}
	}
	for _, mod := range sortedKeys(touchedOwned) {
		rep.infof("diff-gate: owned Go file(s) changed in %s — no .tla edit needed unless a contract-surface / protocol-level trigger fires (see docs/tla/manifest.json); verify with Go tests/DST", mod)
	}
	for _, mod := range sortedKeys(touchedSeams) {
		if touchedOwned[mod] {
			continue
		}
		rep.infof("diff-gate: shared seam Go file(s) referenced by %s changed — review cross-module boundary against docs/tla/manifest.json", mod)
	}
	return touchedRubric
}

var rubricTokens = []struct {
	token string
	label string
}{
	{`"policies"`, "policies block modified"},
	{`"forbid_strong_fairness"`, "forbid_strong_fairness modified"},
	{`"forbid_deadlock_flag"`, "forbid_deadlock_flag modified"},
	{`"forbid_line_refs_in_protocol_specs"`, "forbid_line_refs_in_protocol_specs modified"},
	{`"forbid_bug_toggles_in_protocol_specs"`, "forbid_bug_toggles_in_protocol_specs modified"},
	{`"max_legacy_bug_toggles"`, "max_legacy_bug_toggles ratchet modified"},
	{`"max_non_test_lines_per_change"`, "max_non_test_lines_per_change modified"},
	{`"max_modules_per_change"`, "max_modules_per_change modified"},
	{`"require_tests_on_owned_change"`, "require_tests_on_owned_change modified"},
	{`"min_mutation_probes_per_module"`, "min_mutation_probes_per_module modified"},
	{`"stale_open_markers"`, "stale_open_markers modified"},
	{`"fault_fairness_regex"`, "fault_fairness_regex modified"},
	{`"property_escape_regexes"`, "property_escape_regexes modified"},
	{`"spec_tier"`, "spec_tier modified"},
	{`"contract_surface"`, "contract_surface declaration list modified"},
	{`"contract_surface_sha256"`, "contract_surface_sha256 refreshed"},
	{`"invariants"`, "invariants test mapping modified"},
	{`"accepted_non_goal"`, "gap classified/downgraded to accepted_non_goal"},
	{`"retired"`, "defect retired (verify go_tests coverage and toggle removal)"},
	{`"toggle"`, "defect Bug* toggle modified/added"},
	{`"allowed_fault_fairness"`, "fault fairness exemption modified"},
	{`"non_escape_allow_constants"`, "Allow* classified as non-escape"},
	{`"baseline_fields"`, "baseline_fields modified"},
	{`"expected_exit_code"`, "expected_exit_code modified"},
	{`"expected_violation"`, "expected_violation modified"},
	{`"n/a:`, "n/a symmetry entry added"},
	{`"exemption_limits"`, "exemption_limits modified"},
	{`"legacy_overrides"`, "legacy_overrides modified"},
	{`"budget_floors"`, "budget_floors modified"},
	{`"set_size_floors"`, "set_size_floors modified"},
	{`"budget_notes"`, "budget_notes modified"},
	{`"assumption_sources"`, "assumption_sources modified"},
	{`"refinement_contract"`, "refinement_contract modified"},
	{`"delegated_to_go"`, "delegated_to_go modified"},
}

func evaluateRubricDiff(rep *auditReport, diffBase, patch string) {
	curFile := ""
	inExisting := false
	seen := make(map[string]bool)
	for line := range strings.SplitSeq(patch, "\n") {
		if strings.HasPrefix(line, "--- ") {
			trimmed := strings.TrimSpace(strings.TrimPrefix(line, "--- "))
			inExisting = trimmed != "/dev/null"
			curFile = strings.TrimPrefix(trimmed, "a/")
			continue
		}
		if !inExisting || !strings.HasPrefix(line, "+") || strings.HasPrefix(line, "+++") {
			continue
		}
		if curFile == stateContractsRelPath && !seen["file:state_contracts"] {
			seen["file:state_contracts"] = true
			rep.warnf("[review-flag] rubric diff vs %s: %s edited (verify new fields were placed in watched_fields, not baseline_fields)", diffBase, stateContractsRelPath)
		}
		for _, rt := range rubricTokens {
			if strings.Contains(line, rt.token) && !seen[rt.token] {
				seen[rt.token] = true
				rep.warnf("[review-flag] rubric diff vs %s: %s (confirm explicit reviewer approval)", diffBase, rt.label)
			}
		}
	}
}

func jsonEqual(a, b any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

func evaluateManifestSemanticDiff(rep *auditReport, diffBase string, baseM, curM Manifest) {
	addFlag := func(msg string) {
		full := fmt.Sprintf("[review-flag] rubric diff vs %s: %s (confirm explicit reviewer approval)", diffBase, msg)
		if !slices.Contains(rep.Warnings, full) {
			rep.warnf("%s", full)
		}
	}
	if !jsonEqual(baseM.Policies, curM.Policies) {
		addFlag("policies block modified")
	}
	if !jsonEqual(baseM.ExemptionLimits, curM.ExemptionLimits) {
		addFlag("exemption_limits modified")
	}
	if !jsonEqual(baseM.LegacyOverrides, curM.LegacyOverrides) {
		addFlag("legacy_overrides modified")
	}
	baseMods := make(map[string]ModuleSpec, len(baseM.Modules))
	for _, bm := range baseM.Modules {
		baseMods[bm.Name] = bm
	}
	curModNames := make(map[string]bool, len(curM.Modules))
	for _, cm := range curM.Modules {
		curModNames[cm.Name] = true
		bm, exists := baseMods[cm.Name]
		if !exists {
			continue
		}
		allFiles := make(map[string]bool, len(bm.ContractSurfaceSHA256)+len(cm.ContractSurfaceSHA256))
		for f := range bm.ContractSurfaceSHA256 {
			allFiles[f] = true
		}
		for f := range cm.ContractSurfaceSHA256 {
			allFiles[f] = true
		}
		for _, f := range sortedKeys(allFiles) {
			if bm.ContractSurfaceSHA256[f] != cm.ContractSurfaceSHA256[f] {
				addFlag(fmt.Sprintf("contract_surface_sha256 refreshed (%s: %s)", cm.Name, f))
			}
		}
		if bm.SpecTier != cm.SpecTier {
			addFlag(fmt.Sprintf("spec_tier modified (%s)", cm.Name))
		}
		if !jsonEqual(bm.ContractSurface, cm.ContractSurface) {
			addFlag(fmt.Sprintf("contract_surface declaration list modified (%s)", cm.Name))
		}
		if !jsonEqual(bm.NonEscapeAllowConsts, cm.NonEscapeAllowConsts) {
			addFlag(fmt.Sprintf("Allow* classified as non-escape (%s)", cm.Name))
		}
		if !jsonEqual(bm.AllowedFaultFairness, cm.AllowedFaultFairness) {
			addFlag(fmt.Sprintf("fault fairness exemption modified (%s)", cm.Name))
		}
		if !jsonEqual(bm.Invariants, cm.Invariants) {
			addFlag(fmt.Sprintf("invariants test mapping modified (%s)", cm.Name))
		}
		if !jsonEqual(bm.AssumptionSources, cm.AssumptionSources) {
			addFlag(fmt.Sprintf("assumption_sources modified (%s)", cm.Name))
		}
		if !jsonEqual(bm.RefinementContract, cm.RefinementContract) {
			addFlag(fmt.Sprintf("refinement_contract modified (%s)", cm.Name))
		}
		if !jsonEqual(bm.DelegatedToGo, cm.DelegatedToGo) {
			addFlag(fmt.Sprintf("delegated_to_go modified (%s)", cm.Name))
		}
		if !jsonEqual(bm.Configs, cm.Configs) {
			addFlag(fmt.Sprintf("normative configs/floors modified (%s)", cm.Name))
		}
	}
	for _, bm := range baseM.Modules {
		if !curModNames[bm.Name] {
			addFlag(fmt.Sprintf("module removed (%s)", bm.Name))
		}
	}
	baseGaps := make(map[string]BoundaryGap, len(baseM.BoundaryGaps))
	for _, g := range baseM.BoundaryGaps {
		baseGaps[g.ID] = g
	}
	for _, g := range curM.BoundaryGaps {
		if g.Status == "accepted_non_goal" && baseGaps[g.ID].Status != "accepted_non_goal" {
			addFlag(fmt.Sprintf("gap classified/downgraded to accepted_non_goal (%s)", g.ID))
		}
	}
	baseDefs := make(map[string]DefectSpec, len(baseM.Defects))
	for _, d := range baseM.Defects {
		baseDefs[d.ID] = d
	}
	for _, d := range curM.Defects {
		bd, exists := baseDefs[d.ID]
		if d.Status == "retired" && (!exists || bd.Status != "retired") {
			addFlag(fmt.Sprintf("defect retired (%s)", d.ID))
		}
		if exists && bd.Toggle != d.Toggle {
			addFlag(fmt.Sprintf("defect Bug* toggle modified (%s)", d.ID))
		}
		if exists && bd.ExpectedExitCode != d.ExpectedExitCode {
			addFlag(fmt.Sprintf("expected_exit_code modified (%s)", d.ID))
		}
	}
	baseProbes := make(map[string]MutationProbe, len(baseM.MutationProbes))
	for _, mp := range baseM.MutationProbes {
		baseProbes[mp.ID] = mp
	}
	for _, mp := range curM.MutationProbes {
		bp, exists := baseProbes[mp.ID]
		if exists && bp.ExpectedExitCode != mp.ExpectedExitCode {
			addFlag(fmt.Sprintf("expected_exit_code modified (%s)", mp.ID))
		}
		if exists && bp.ExpectedViolation != mp.ExpectedViolation {
			addFlag(fmt.Sprintf("expected_violation modified (%s)", mp.ID))
		}
	}
}

type tlcOpts struct {
	jar     string
	tmpdir  string
	xmx     string
	workers string
}

func defaultJarPath() string {
	if v := strings.TrimSpace(os.Getenv("TLA_JAR")); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "tlaplus", "tla2tools.jar")
}

func defaultTLCTmpDir() string {
	if v := strings.TrimSpace(os.Getenv("TLC_TMPDIR")); v != "" {
		return v
	}
	if pathExists("/var/tmp") {
		return "/var/tmp"
	}
	return os.TempDir()
}

func defaultTLCXmx() string {
	if v := strings.TrimSpace(os.Getenv("TLC_XMX")); v != "" {
		return v
	}
	return "2g"
}

func bindTLCOpts(fs *flag.FlagSet, o *tlcOpts) {
	fs.StringVar(&o.jar, "jar", defaultJarPath(), "path to tla2tools.jar (or TLA_JAR)")
	fs.StringVar(&o.tmpdir, "tmpdir", defaultTLCTmpDir(), "out-of-repo temp/metadir root (or TLC_TMPDIR)")
	fs.StringVar(&o.xmx, "xmx", defaultTLCXmx(), "JVM max heap (or TLC_XMX)")
	fs.StringVar(&o.workers, "workers", "auto", "TLC -workers value")
}

func cmdPreflight(repoRoot string, args []string) error {
	fs := flag.NewFlagSet("preflight", flag.ContinueOnError)
	var diffBase, changedCSV string
	var jsonOut bool
	fs.StringVar(&diffBase, "diff-base", "HEAD", "git ref to diff against when --changed-files is omitted")
	fs.StringVar(&changedCSV, "changed-files", "", "comma-separated repo-relative changed file paths")
	fs.BoolVar(&jsonOut, "json", false, "emit machine-readable JSON preflight report")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional args: %v", fs.Args())
	}
	infos, targets, err := loadModuleInfos(repoRoot)
	if err != nil {
		return err
	}
	var changed []string
	if strings.TrimSpace(changedCSV) != "" {
		changed = strings.Split(changedCSV, ",")
	} else {
		out, gErr := captureCmd(repoRoot, "git", "diff", "--name-only", diffBase)
		if gErr != nil {
			return fmt.Errorf("git diff --name-only %s: %w", diffBase, gErr)
		}
		changed = strings.Split(strings.TrimSpace(out), "\n")
	}
	rep := tlaaudit.AnalyzePreflight(diffBase, changed, infos, targets)
	if jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	fmt.Print(tlaaudit.FormatPreflight(rep))
	return nil
}

func cmdMetrics(repoRoot string, args []string) error {
	fs := flag.NewFlagSet("metrics", flag.ContinueOnError)
	var jsonOut bool
	fs.BoolVar(&jsonOut, "json", false, "emit machine-readable JSON metrics report")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional args: %v", fs.Args())
	}
	infos, targets, err := loadModuleInfos(repoRoot)
	if err != nil {
		return err
	}
	rep := tlaaudit.ComputeMetrics(infos, targets)
	if jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	fmt.Print(tlaaudit.FormatMetrics(rep))
	return nil
}

func loadModuleInfos(repoRoot string) ([]tlaaudit.ModuleInfo, tlaaudit.SoftTargets, error) {
	manifest, err := loadJSON[Manifest](filepath.Join(repoRoot, manifestRelPath))
	if err != nil {
		return nil, tlaaudit.SoftTargets{}, err
	}
	sc, err := loadJSON[StateContracts](filepath.Join(repoRoot, stateContractsRelPath))
	if err != nil {
		return nil, tlaaudit.SoftTargets{}, err
	}
	scFilesByMod := map[string][]string{}
	for _, s := range sc.Structs {
		scFilesByMod[s.Module] = append(scFilesByMod[s.Module], s.File)
	}
	infos := make([]tlaaudit.ModuleInfo, 0, len(manifest.Modules))
	for _, m := range manifest.Modules {
		rawBytes, rErr := os.ReadFile(filepath.Join(repoRoot, tlaDirRelPath, m.TLA))
		if rErr != nil {
			return nil, tlaaudit.SoftTargets{}, fmt.Errorf("read %s: %w", m.TLA, rErr)
		}
		clean := stripTLAComments(string(rawBytes))
		cfgs := make([]string, 0, len(m.Configs))
		for _, c := range m.Configs {
			cfgs = append(cfgs, c.Cfg)
		}
		contracts := make([]string, 0, len(m.ContractSurface))
		for _, cs := range m.ContractSurface {
			contracts = append(contracts, cs.File)
		}
		infos = append(infos, tlaaudit.ModuleInfo{
			Name:              m.Name,
			TLA:               m.TLA,
			Configs:           cfgs,
			OwnedGoFiles:      m.OwnedGoFiles,
			SharedSeamFiles:   m.SharedSeamFiles,
			ContractFiles:     contracts,
			StateContractGo:   scFilesByMod[m.Name],
			AssumptionSources: m.AssumptionSources,
			EffectiveLines:    countEffectiveTLALines(clean),
			Variables:         countTLAVariables(clean),
			NormativeConfigs:  len(m.Configs),
			Override:          manifest.LegacyOverrides[m.Name],
		})
	}
	targets := tlaaudit.SoftTargets{
		MaxLines: manifest.Policies.MaxProtocolTLALines,
		MaxVars:  manifest.Policies.MaxProtocolTLAVars,
		MaxCfgs:  manifest.Policies.MaxProtocolNormativeCfgs,
	}
	return infos, targets, nil
}

func cmdTLA(repoRoot string, args []string) error {
	fs := flag.NewFlagSet("tla", flag.ContinueOnError)
	var modFilter string
	var sanyOnly, normOnly, bugsOnly bool
	var to tlcOpts
	fs.StringVar(&modFilter, "module", "all", "module name or 'all'")
	fs.BoolVar(&sanyOnly, "sany-only", false, "run SANY syntax/semantic checks only")
	fs.BoolVar(&normOnly, "normative-only", false, "run SANY + normative/companion configs only")
	fs.BoolVar(&bugsOnly, "bugs-only", false, "run *_Bug_*.cfg reproduction configs only")
	bindTLCOpts(fs, &to)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !pathExists(to.jar) {
		return fmt.Errorf("tla2tools.jar not found at %s (set TLA_JAR or --jar)", to.jar)
	}
	manifest, err := loadJSON[Manifest](filepath.Join(repoRoot, manifestRelPath))
	if err != nil {
		return err
	}
	tlaDir := filepath.Join(repoRoot, tlaDirRelPath)
	if !bugsOnly {
		for _, m := range manifest.Modules {
			if modFilter != "all" && m.Name != modFilter {
				continue
			}
			fmt.Printf("[gate] [SANY] %s\n", m.TLA)
			if err := runStreamCmd(tlaDir, "java", "-cp", to.jar, "tla2sany.SANY", m.TLA); err != nil {
				return fmt.Errorf("SANY failed on %s: %w", m.TLA, err)
			}
		}
	}
	if sanyOnly {
		return nil
	}
	if !bugsOnly {
		for _, m := range manifest.Modules {
			if modFilter != "all" && m.Name != modFilter {
				continue
			}
			tlaBytes, rErr := os.ReadFile(filepath.Join(tlaDir, m.TLA))
			if rErr != nil {
				return fmt.Errorf("read %s: %w", m.TLA, rErr)
			}
			tlaSrc := string(tlaBytes)
			varsLines := tlacov.FindVarsTupleLines(tlaSrc)
			validCfgs, validConsts, cfgConsts := make(map[string]bool, len(m.Configs)), make(map[string]bool), make(map[string]map[string]string, len(m.Configs))
			for _, c := range m.Configs {
				validCfgs[strings.TrimSuffix(c.Cfg, ".cfg")] = true
				pc, pErr := loadAndParseCfg(filepath.Join(tlaDir, c.Cfg))
				if pErr != nil {
					return fmt.Errorf("parse %s: %w", c.Cfg, pErr)
				}
				cfgConsts[c.Cfg] = pc.constants
				for k := range pc.constants {
					validConsts[k] = true
				}
			}
			dirRes := tlacov.AuditDirectives(m.Name, tlaSrc, validCfgs, validConsts)
			if len(dirRes.Errors) > 0 {
				return fmt.Errorf("%s", strings.Join(dirRes.Errors, "\n"))
			}
			tracker := tlacov.NewModuleTracker()
			for _, c := range m.Configs {
				fmt.Printf("[gate] [TLC] %s (%s)\n", c.Cfg, m.TLA)
				rc, out, err := runTLC(tlaDir, to, c.Cfg, m.TLA, true)
				if err != nil {
					return err
				}
				if rc != c.ExpectedExitCode {
					fmt.Fprintln(os.Stderr, out)
					return fmt.Errorf("TLC %s exited %d, want %d", c.Cfg, rc, c.ExpectedExitCode)
				}
				if warnErr := tlacov.CheckWarningsError(c.Cfg, out); warnErr != nil {
					fmt.Fprintln(os.Stderr, out)
					return warnErr
				}
				covRep, covErr := tlacov.ParseCoverage(out, m.Name, varsLines)
				if covErr != nil {
					fmt.Fprintln(os.Stderr, out)
					return fmt.Errorf("TLC %s: %w", c.Cfg, covErr)
				}
				if covRep.StatesSummary != "" {
					fmt.Printf("[gate] [TLC]   %s\n", covRep.StatesSummary)
				}
				chk := tlacov.CheckConfigCoverage(tlacov.ConfigCheckInput{
					ModuleName: m.Name, CfgName: c.Cfg, TLASource: tlaSrc,
					CfgConstants: cfgConsts[c.Cfg], Directives: dirRes.ByLine, Report: covRep,
				})
				for _, w := range chk.Warnings {
					fmt.Printf("[gate] [warn]  %s\n", w)
				}
				if len(chk.Errors) > 0 {
					return fmt.Errorf("%s", strings.Join(chk.Errors, "\n"))
				}
				tracker.Record(covRep, chk)
			}
			if modErrs := tracker.Check(m.Name); len(modErrs) > 0 {
				return fmt.Errorf("%s", strings.Join(modErrs, "\n"))
			}
		}
	}
	if !normOnly {
		for _, d := range manifest.Defects {
			if d.Status == "retired" || (modFilter != "all" && d.Module != modFilter) {
				continue
			}
			fmt.Printf("[gate] [BUG] %s %s (expect rc=%d)\n", d.ID, d.Cfg, d.ExpectedExitCode)
			rc, out, err := runTLC(tlaDir, to, d.Cfg, d.Module+".tla", false)
			if err != nil {
				return err
			}
			if warnErr := tlacov.CheckWarningsError(d.ID+" ("+d.Cfg+")", out); warnErr != nil {
				fmt.Fprintln(os.Stderr, out)
				return warnErr
			}
			if rc != d.ExpectedExitCode {
				fmt.Fprintln(os.Stderr, out)
				return fmt.Errorf("BUG %s (%s) exited %d, want %d", d.ID, d.Cfg, rc, d.ExpectedExitCode)
			}
		}
	}
	fmt.Println("[gate] TLA verification PASS")
	return nil
}

func cmdMutate(repoRoot string, args []string) error {
	fs := flag.NewFlagSet("mutate", flag.ContinueOnError)
	var modFilter, probeFilter string
	var to tlcOpts
	fs.StringVar(&modFilter, "module", "all", "module name or 'all'")
	fs.StringVar(&probeFilter, "probe", "all", "probe ID or 'all'")
	bindTLCOpts(fs, &to)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !pathExists(to.jar) {
		return fmt.Errorf("tla2tools.jar not found at %s (set TLA_JAR or --jar)", to.jar)
	}
	manifest, err := loadJSON[Manifest](filepath.Join(repoRoot, manifestRelPath))
	if err != nil {
		return err
	}
	ran := 0
	for _, mp := range manifest.MutationProbes {
		if modFilter != "all" && mp.Module != modFilter {
			continue
		}
		if probeFilter != "all" && mp.ID != probeFilter {
			continue
		}
		ran++
		if err := runSingleMutationProbe(repoRoot, to, mp); err != nil {
			return err
		}
	}
	if ran == 0 {
		return fmt.Errorf("no mutation probes matched --module=%q --probe=%q", modFilter, probeFilter)
	}
	fmt.Printf("[gate] mutation probes PASS (%d/%d)\n", ran, ran)
	return nil
}

func runSingleMutationProbe(repoRoot string, to tlcOpts, mp MutationProbe) error {
	work, err := os.MkdirTemp(to.tmpdir, "kakera-mutate-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	srcDir := filepath.Join(repoRoot, tlaDirRelPath)
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || (!strings.HasSuffix(e.Name(), ".tla") && !strings.HasSuffix(e.Name(), ".cfg")) {
			continue
		}
		data, rErr := os.ReadFile(filepath.Join(srcDir, e.Name()))
		if rErr != nil {
			return rErr
		}
		if wErr := os.WriteFile(filepath.Join(work, e.Name()), data, 0o644); wErr != nil {
			return wErr
		}
	}
	tlaName := mp.Module + ".tla"
	tlaPath := filepath.Join(work, tlaName)
	origBytes, err := os.ReadFile(tlaPath)
	if err != nil {
		return err
	}
	orig := string(origBytes)
	var mutated string
	if mp.Operator != "" {
		spans := extractTopLevelOpSpans(orig)
		sp := spans[mp.Operator]
		if len(sp) != 1 {
			return fmt.Errorf("probe %s: operator %q matched %d definitions in %s", mp.ID, mp.Operator, len(sp), tlaName)
		}
		sub := orig[sp[0][0]:sp[0][1]]
		if cnt := strings.Count(sub, mp.Find); cnt != 1 {
			return fmt.Errorf("probe %s: find matched %d times in %s:%s", mp.ID, cnt, tlaName, mp.Operator)
		}
		mutated = orig[:sp[0][0]] + strings.Replace(sub, mp.Find, mp.Replace, 1) + orig[sp[0][1]:]
	} else {
		if cnt := strings.Count(orig, mp.Find); cnt != 1 {
			return fmt.Errorf("probe %s: find matched %d times in %s", mp.ID, cnt, tlaName)
		}
		mutated = strings.Replace(orig, mp.Find, mp.Replace, 1)
	}
	if err := os.WriteFile(tlaPath, []byte(mutated), 0o644); err != nil {
		return err
	}
	fmt.Printf("[gate] [MUTATE] %s (%s on %s, expect rc=%d)\n", mp.ID, mp.Module, mp.Cfg, mp.ExpectedExitCode)
	rc, out, err := runTLC(work, to, mp.Cfg, tlaName, false)
	if err != nil {
		return err
	}
	if warnErr := tlacov.CheckWarningsError(mp.ID+" ("+mp.Cfg+")", out); warnErr != nil {
		fmt.Fprintln(os.Stderr, out)
		return warnErr
	}
	if vacErr := tlacov.CheckVacuousInitialViolation(out); vacErr != nil {
		fmt.Fprintln(os.Stderr, out)
		return fmt.Errorf("probe %s (%s): %w", mp.ID, mp.Description, vacErr)
	}
	if rc != mp.ExpectedExitCode {
		fmt.Fprintln(os.Stderr, out)
		return fmt.Errorf("probe %s (%s) exited %d, want %d", mp.ID, mp.Description, rc, mp.ExpectedExitCode)
	}
	if want := strings.TrimSpace(mp.ExpectedViolation); want != "" && !strings.Contains(out, want) {
		fmt.Fprintln(os.Stderr, out)
		return fmt.Errorf("probe %s exited %d as expected, but output missing expected_violation %q", mp.ID, rc, want)
	}
	return nil
}

func runTLC(workDir string, to tlcOpts, cfg, tla string, coverage bool) (int, string, error) {
	meta, err := os.MkdirTemp(to.tmpdir, "kakera-tlc-meta-*")
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = os.RemoveAll(meta) }()
	args := []string{
		"-Xmx" + to.xmx,
		"-Djava.io.tmpdir=" + to.tmpdir,
		"-XX:+UseParallelGC",
		"-cp", to.jar,
		"tlc2.TLC",
		"-workers", to.workers,
		"-noGenerateSpecTE",
		"-lncheck", "final",
		"-metadir", meta,
		"-cleanup",
	}
	if coverage {
		args = append(args, "-coverage", "1")
	}
	args = append(args, "-config", cfg, tla)
	cmd := exec.Command("java", args...)
	cmd.Dir = workDir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	runErr := cmd.Run()
	if runErr == nil {
		return 0, buf.String(), nil
	}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		return exitErr.ExitCode(), buf.String(), nil
	}
	return -1, buf.String(), runErr
}

type hashReplacement struct {
	file   string
	oldVal string
	newVal string
}

func patchManifestHashes(raw []byte, oldCommit, newCommit string, replacements []hashReplacement) ([]byte, bool) {
	text := string(raw)
	if newCommit != "" && newCommit != oldCommit {
		needle := fmt.Sprintf(`"hash_baseline_commit": %q`, oldCommit)
		repl := fmt.Sprintf(`"hash_baseline_commit": %q`, newCommit)
		if strings.Count(text, needle) != 1 {
			return nil, false
		}
		text = strings.Replace(text, needle, repl, 1)
	}
	for _, r := range replacements {
		needle := fmt.Sprintf(`%q: %q`, r.file, r.oldVal)
		repl := fmt.Sprintf(`%q: %q`, r.file, r.newVal)
		if strings.Count(text, needle) != 1 {
			return nil, false
		}
		text = strings.Replace(text, needle, repl, 1)
	}
	return []byte(text), true
}

func cmdUpdateHashes(repoRoot string, args []string, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	fs := flag.NewFlagSet("update-hashes", flag.ContinueOnError)
	var modFilter string
	fs.StringVar(&modFilter, "module", "all", "module name or 'all'")
	if err := fs.Parse(args); err != nil {
		return err
	}
	p := filepath.Join(repoRoot, manifestRelPath)
	raw, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	m, err := loadJSON[Manifest](p)
	if err != nil {
		return err
	}
	oldCommit := m.HashBaselineCommit
	if head, hErr := captureCmd(repoRoot, "git", "rev-parse", "--short", "HEAD"); hErr == nil {
		m.HashBaselineCommit = strings.TrimSpace(head)
	}
	updated := 0
	var changed []string
	var replacements []hashReplacement
	hasStructural := false
	for i := range m.Modules {
		mod := &m.Modules[i]
		if modFilter != "all" && mod.Name != modFilter {
			continue
		}
		if mod.ContractSurfaceSHA256 == nil {
			mod.ContractSurfaceSHA256 = make(map[string]string, len(mod.ContractSurface))
		}
		validFiles := make(map[string]bool, len(mod.ContractSurface))
		for _, cs := range mod.ContractSurface {
			validFiles[cs.File] = true
			h, hErr := hashContractSurfaceSpec(repoRoot, cs)
			if hErr != nil {
				return fmt.Errorf("module %s contract_surface %s: %w", mod.Name, cs.File, hErr)
			}
			prev, existed := mod.ContractSurfaceSHA256[cs.File]
			if prev != h {
				changed = append(changed, fmt.Sprintf("%s: %s", mod.Name, cs.File))
				if existed {
					replacements = append(replacements, hashReplacement{file: cs.File, oldVal: prev, newVal: h})
				} else {
					hasStructural = true
				}
				mod.ContractSurfaceSHA256[cs.File] = h
			}
		}
		for f := range mod.ContractSurfaceSHA256 {
			if !validFiles[f] {
				changed = append(changed, fmt.Sprintf("%s: %s (removed)", mod.Name, f))
				hasStructural = true
				delete(mod.ContractSurfaceSHA256, f)
			}
		}
		updated++
	}
	if updated == 0 {
		return fmt.Errorf("no module matched --module=%q", modFilter)
	}
	if len(changed) == 0 {
		fmt.Fprintf(out, "[gate] 0 hashes changed across %d module(s); %s left untouched\n", updated, manifestRelPath)
		return nil
	}
	var outBytes []byte
	if !hasStructural {
		if patched, ok := patchManifestHashes(raw, oldCommit, m.HashBaselineCommit, replacements); ok {
			outBytes = patched
		}
	}
	if outBytes == nil {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(m); err != nil {
			return err
		}
		outBytes = buf.Bytes()
	}
	if err := os.WriteFile(p, outBytes, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(out, "[gate] updated %d hash(es) across %d module(s) (baseline %s):\n", len(changed), updated, m.HashBaselineCommit)
	for _, c := range changed {
		fmt.Fprintf(out, "  - %s\n", c)
	}
	fmt.Fprintln(out, "[gate] NOTE: update-hashes only records contract-surface AST fingerprints; it did NOT run go test, SANY, or TLC.")
	return nil
}

func stripTLAComments(src string) string {
	var out strings.Builder
	out.Grow(len(src))
	depth := 0
	inLine := false
	for i := 0; i < len(src); i++ {
		if inLine {
			if src[i] == '\n' {
				inLine = false
				out.WriteByte('\n')
			}
			continue
		}
		if depth > 0 {
			if i+1 < len(src) && src[i] == '(' && src[i+1] == '*' {
				depth++
				i++
			} else if i+1 < len(src) && src[i] == '*' && src[i+1] == ')' {
				depth--
				i++
			} else if src[i] == '\n' {
				out.WriteByte('\n')
			}
			continue
		}
		if i+1 < len(src) && src[i] == '\\' && src[i+1] == '*' {
			inLine = true
			i++
			continue
		}
		if i+1 < len(src) && src[i] == '(' && src[i+1] == '*' {
			depth = 1
			i++
			continue
		}
		out.WriteByte(src[i])
	}
	return out.String()
}

func extractTopLevelOps(clean string) map[string]string {
	ops := make(map[string]string)
	var curName string
	var curBody strings.Builder
	flush := func() {
		if curName != "" {
			ops[curName] = curBody.String()
		}
		curName = ""
		curBody.Reset()
	}
	for line := range strings.SplitSeq(clean, "\n") {
		if tlaSectionEndRE.MatchString(strings.TrimSpace(line)) {
			flush()
			continue
		}
		if m := topLevelOpDefRE.FindStringSubmatch(line); m != nil {
			flush()
			curName = m[1]
			curBody.WriteString(line)
			curBody.WriteByte('\n')
			continue
		}
		if curName != "" {
			curBody.WriteString(line)
			curBody.WriteByte('\n')
		}
	}
	flush()
	return ops
}

func maskTLAComments(src string) string {
	out := make([]byte, len(src))
	depth := 0
	inLine := false
	for i := 0; i < len(src); i++ {
		if inLine {
			if src[i] == '\n' {
				inLine = false
				out[i] = '\n'
			} else {
				out[i] = ' '
			}
			continue
		}
		if depth > 0 {
			if i+1 < len(src) && src[i] == '(' && src[i+1] == '*' {
				depth++
				out[i], out[i+1] = ' ', ' '
				i++
			} else if i+1 < len(src) && src[i] == '*' && src[i+1] == ')' {
				depth--
				out[i], out[i+1] = ' ', ' '
				i++
			} else if src[i] == '\n' {
				out[i] = '\n'
			} else {
				out[i] = ' '
			}
			continue
		}
		if i+1 < len(src) && src[i] == '\\' && src[i+1] == '*' {
			inLine = true
			out[i], out[i+1] = ' ', ' '
			i++
			continue
		}
		if i+1 < len(src) && src[i] == '(' && src[i+1] == '*' {
			depth = 1
			out[i], out[i+1] = ' ', ' '
			i++
			continue
		}
		out[i] = src[i]
	}
	return string(out)
}

func extractTopLevelOpSpans(raw string) map[string][][2]int {
	masked := maskTLAComments(raw)
	spans := make(map[string][][2]int)
	curName := ""
	curStart := 0
	closeCur := func(end int) {
		if curName != "" {
			spans[curName] = append(spans[curName], [2]int{curStart, end})
			curName = ""
		}
	}
	pos := 0
	for pos < len(masked) {
		nl := strings.IndexByte(masked[pos:], '\n')
		var line string
		var next int
		if nl < 0 {
			line = masked[pos:]
			next = len(masked)
		} else {
			line = masked[pos : pos+nl]
			next = pos + nl + 1
		}
		trimmed := strings.TrimSpace(line)
		if tlaSectionEndRE.MatchString(trimmed) {
			closeCur(pos)
		} else if m := topLevelOpDefRE.FindStringSubmatch(line); m != nil {
			closeCur(pos)
			curName = m[1]
			curStart = pos
		}
		pos = next
	}
	closeCur(len(masked))
	return spans
}

func countEffectiveTLALines(clean string) int {
	n := 0
	for line := range strings.SplitSeq(clean, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func countTLAVariables(clean string) int {
	seen := make(map[string]bool)
	inVars := false
	for rawLine := range strings.SplitSeq(clean, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if tlaSectionEndRE.MatchString(line) || topLevelOpDefRE.MatchString(rawLine) {
			inVars = false
			continue
		}
		if rest, ok := strings.CutPrefix(line, "VARIABLES"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			inVars = true
			line = strings.TrimSpace(rest)
		} else if rest, ok := strings.CutPrefix(line, "VARIABLE"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			inVars = true
			line = strings.TrimSpace(rest)
		} else if inVars && tlaDeclStopRE.MatchString(line) {
			inVars = false
			continue
		}
		if !inVars || line == "" {
			continue
		}
		for tok := range strings.SplitSeq(line, ",") {
			id := strings.TrimSpace(tok)
			if tlaIdentRE.MatchString(id) {
				seen[id] = true
			}
		}
	}
	return len(seen)
}

func checkLineRefs(rep *auditReport, mod, fname, raw string) {
	for i, line := range strings.Split(raw, "\n") {
		if m := lineRefRE.FindString(line); m != "" {
			rep.errf("module %s (%s:%d): protocol-tier spec must not reference Go line numbers (found %q)", mod, fname, i+1, m)
			return
		}
	}
}

func loadAndParseCfg(path string) (parsedCfg, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return parsedCfg{}, err
	}
	pc := parsedCfg{constants: make(map[string]string)}
	clean := stripTLAComments(string(data))
	section := ""
	for rawLine := range strings.SplitSeq(clean, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if m := cfgKeywordRE.FindStringSubmatch(line); m != nil {
			kw := m[1]
			rest := strings.TrimSpace(strings.TrimPrefix(line, kw))
			switch kw {
			case "SPECIFICATION":
				pc.spec = rest
				section = ""
			case "INIT":
				pc.init = rest
				section = ""
			case "NEXT":
				pc.next = rest
				section = ""
			case "CHECK_DEADLOCK":
				pc.checkDeadlock = rest
				section = ""
			case "CONSTANT", "CONSTANTS":
				section = "CONST"
				if rest != "" {
					addCfgConst(&pc, rest)
				}
			case "INVARIANT", "INVARIANTS":
				section = "INV"
				if rest != "" {
					pc.invariants = append(pc.invariants, strings.Fields(rest)...)
				}
			case "PROPERTY", "PROPERTIES":
				section = "PROP"
				if rest != "" {
					pc.properties = append(pc.properties, strings.Fields(rest)...)
				}
			case "SYMMETRY", "CONSTRAINT", "CONSTRAINTS", "ACTION_CONSTRAINT", "ACTION_CONSTRAINTS", "VIEW":
				pc.pruning = append(pc.pruning, kw)
				section = "OTHER"
			default:
				section = "OTHER"
			}
			continue
		}
		switch section {
		case "CONST":
			addCfgConst(&pc, line)
		case "INV":
			pc.invariants = append(pc.invariants, strings.Fields(line)...)
		case "PROP":
			pc.properties = append(pc.properties, strings.Fields(line)...)
		}
	}
	return pc, nil
}

func addCfgConst(pc *parsedCfg, line string) {
	if m := constAssignRE.FindStringSubmatch(line); m != nil {
		pc.constants[m[1]] = strings.TrimSpace(m[2])
	}
}

func allConstantsFalse(consts map[string]string, names []string) bool {
	for _, n := range names {
		if consts[n] != "FALSE" {
			return false
		}
	}
	return true
}

func hasRefinementMappingComment(raw string) bool {
	if !strings.Contains(strings.ToLower(raw), "refinement mapping") {
		return false
	}
	clean := strings.ToLower(stripTLAComments(raw))
	rawCount := strings.Count(strings.ToLower(raw), "refinement mapping")
	cleanCount := strings.Count(clean, "refinement mapping")
	return rawCount > cleanCount
}

func verifyGoTestRef(repoRoot string, rep *auditReport, owner, ref string, cache map[string]map[string]bool) {
	fileRel, fn, ok := strings.Cut(ref, ":")
	if !ok || fileRel == "" || fn == "" {
		rep.errf("%s: invalid go test ref %q (want path/to/file_test.go:TestName)", owner, ref)
		return
	}
	if !strings.HasSuffix(fileRel, "_test.go") {
		rep.errf("%s: go test ref %q must point to a *_test.go file", owner, ref)
		return
	}
	if !strings.HasPrefix(fn, "Test") {
		rep.errf("%s: go test ref %q function must start with Test", owner, ref)
		return
	}
	abs := filepath.Join(repoRoot, filepath.FromSlash(fileRel))
	funcs, cached := cache[abs]
	if !cached {
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, abs, nil, 0)
		if err != nil {
			rep.errf("%s: parse test file %s: %v", owner, fileRel, err)
			cache[abs] = nil
			return
		}
		funcs = extractValidTestFuncs(parsed)
		cache[abs] = funcs
	}
	if funcs == nil {
		return
	}
	if !funcs[fn] {
		rep.errf("%s: test function %s not found or invalid (want non-empty non-skip-only func(t *testing.T)) in %s", owner, fn, fileRel)
		return
	}
	rep.TestsVerified++
}

func extractValidTestFuncs(parsed *ast.File) map[string]bool {
	testingAlias := "testing"
	for _, imp := range parsed.Imports {
		if strings.Trim(imp.Path.Value, `"`) == "testing" {
			if imp.Name != nil && imp.Name.Name != "_" && imp.Name.Name != "." {
				testingAlias = imp.Name.Name
			}
		}
	}
	funcs := make(map[string]bool)
	for _, decl := range parsed.Decls {
		fd, isFn := decl.(*ast.FuncDecl)
		if !isFn || fd.Recv != nil || !strings.HasPrefix(fd.Name.Name, "Test") {
			continue
		}
		tParam, ok := matchTestingTParam(fd.Type, testingAlias)
		if !ok || fd.Body == nil || len(fd.Body.List) == 0 {
			continue
		}
		if isSingleSkipStmt(fd.Body.List, tParam) {
			continue
		}
		funcs[fd.Name.Name] = true
	}
	return funcs
}

func matchTestingTParam(ft *ast.FuncType, testingAlias string) (string, bool) {
	if ft == nil || ft.Results != nil && len(ft.Results.List) > 0 {
		return "", false
	}
	if ft.Params == nil || len(ft.Params.List) != 1 {
		return "", false
	}
	field := ft.Params.List[0]
	if len(field.Names) > 1 {
		return "", false
	}
	star, ok := field.Type.(*ast.StarExpr)
	if !ok {
		return "", false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok || pkg.Name != testingAlias || sel.Sel.Name != "T" {
		return "", false
	}
	if len(field.Names) == 1 {
		return field.Names[0].Name, true
	}
	return "", true
}

func isSingleSkipStmt(stmts []ast.Stmt, tParam string) bool {
	if len(stmts) != 1 || tParam == "" || tParam == "_" {
		return false
	}
	es, ok := stmts[0].(*ast.ExprStmt)
	if !ok {
		return false
	}
	call, ok := es.X.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok || id.Name != tParam {
		return false
	}
	return sel.Sel.Name == "Skip" || sel.Sel.Name == "Skipf" || sel.Sel.Name == "SkipNow"
}

func extractStructFields(filePath, structName string) (map[string]bool, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filePath, nil, 0)
	if err != nil {
		return nil, err
	}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name.Name != structName {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				return nil, fmt.Errorf("%s is not a struct in %s", structName, filePath)
			}
			fields := make(map[string]bool)
			for _, fld := range st.Fields.List {
				if len(fld.Names) == 0 {
					if name := embeddedFieldName(fld.Type); name != "" {
						fields[name] = true
					}
					continue
				}
				for _, n := range fld.Names {
					if n.Name != "_" {
						fields[n.Name] = true
					}
				}
			}
			return fields, nil
		}
	}
	return nil, fmt.Errorf("struct %s not found in %s", structName, filePath)
}

func embeddedFieldName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.StarExpr:
		return embeddedFieldName(t.X)
	case *ast.SelectorExpr:
		return t.Sel.Name
	case *ast.IndexExpr:
		return embeddedFieldName(t.X)
	default:
		return ""
	}
}

type pkgFuncInfo struct {
	fields  map[string]bool
	callees map[string]bool
}

func extractPkgCallGraph(dir string) (map[string]pkgFuncInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	graph := make(map[string]pkgFuncInfo)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, pErr := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
		if pErr != nil {
			return nil, pErr
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			info, exists := graph[fd.Name.Name]
			if !exists {
				info = pkgFuncInfo{fields: make(map[string]bool), callees: make(map[string]bool)}
			}
			if fd.Body != nil {
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.SelectorExpr:
						info.fields[x.Sel.Name] = true
					case *ast.KeyValueExpr:
						if id, ok := x.Key.(*ast.Ident); ok {
							info.fields[id.Name] = true
						}
					case *ast.CallExpr:
						switch fn := x.Fun.(type) {
						case *ast.Ident:
							info.callees[fn.Name] = true
						case *ast.SelectorExpr:
							info.callees[fn.Sel.Name] = true
						}
					}
					return true
				})
			}
			graph[fd.Name.Name] = info
		}
	}
	return graph, nil
}

func funcReachesField(graph map[string]pkgFuncInfo, sym, field string) bool {
	seen := make(map[string]bool)
	stack := []string{sym}
	for len(stack) > 0 {
		cur := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		info, ok := graph[cur]
		if !ok {
			continue
		}
		if info.fields[field] {
			return true
		}
		for callee := range info.callees {
			if !seen[callee] {
				stack = append(stack, callee)
			}
		}
	}
	return false
}

func moduleForTLAFile(name string, modByName map[string]ModuleSpec) string {
	base := strings.TrimSuffix(strings.TrimSuffix(name, ".tla"), ".cfg")
	if _, ok := modByName[base]; ok {
		return base
	}
	if prefix, _, ok := strings.Cut(base, "_"); ok {
		if _, exists := modByName[prefix]; exists {
			return prefix
		}
	}
	return ""
}

func loadJSON[T any](path string) (T, error) {
	var zero T
	data, err := os.ReadFile(path)
	if err != nil {
		return zero, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&zero); err != nil {
		return zero, err
	}
	return zero, nil
}

func hashContractSurfaceSpec(repoRoot string, spec ContractSurfaceSpec) (string, error) {
	if len(spec.Types)+len(spec.Enums)+len(spec.Funcs) == 0 && !spec.AllExportedTypes {
		return "", errors.New("must specify at least one of types, enums, funcs, or all_exported_types")
	}
	abs := filepath.Join(repoRoot, filepath.FromSlash(spec.File))
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, abs, nil, 0)
	if err != nil {
		return "", err
	}
	wantTypes := toSet(spec.Types)
	wantEnums := toSet(spec.Enums)
	wantFuncs := toSet(spec.Funcs)
	foundTypes := make(map[string]bool, len(wantTypes))
	foundEnums := make(map[string]bool, len(wantEnums))
	foundFuncs := make(map[string]bool, len(wantFuncs))
	exportedTypeCount := 0
	var items []string

	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			switch d.Tok {
			case token.TYPE:
				for _, s := range d.Specs {
					ts, ok := s.(*ast.TypeSpec)
					if !ok {
						continue
					}
					name := ts.Name.Name
					inTypes := wantTypes[name]
					inExported := spec.AllExportedTypes && ts.Name.IsExported()
					inEnums := wantEnums[name]
					if inTypes || inExported {
						rendered, rErr := renderASTNode(fset, ts)
						if rErr != nil {
							return "", rErr
						}
						items = append(items, "type|"+name+"|"+rendered)
						if inTypes {
							foundTypes[name] = true
						}
						if inExported {
							exportedTypeCount++
						}
					}
					if inEnums {
						rendered, rErr := renderASTNode(fset, ts)
						if rErr != nil {
							return "", rErr
						}
						items = append(items, "enumtype|"+name+"|"+rendered)
						foundEnums[name] = true
					}
				}
			case token.CONST:
				curType := ""
				for specIdx, s := range d.Specs {
					vs, ok := s.(*ast.ValueSpec)
					if !ok {
						continue
					}
					if vs.Type != nil {
						var rErr error
						curType, rErr = renderASTNode(fset, vs.Type)
						if rErr != nil {
							return "", rErr
						}
					} else if len(vs.Values) > 0 {
						curType = ""
					}
					if !wantEnums[curType] {
						continue
					}
					for i, ident := range vs.Names {
						if ident.Name == "_" {
							continue
						}
						val := "<inherited>"
						if i < len(vs.Values) {
							var rErr error
							val, rErr = renderASTNode(fset, vs.Values[i])
							if rErr != nil {
								return "", rErr
							}
						}
						items = append(items, fmt.Sprintf("enumconst|%s|%d|%s|%s", curType, specIdx, ident.Name, val))
					}
				}
			}
		case *ast.FuncDecl:
			key := d.Name.Name
			if d.Recv != nil && len(d.Recv.List) > 0 {
				key = recvBaseName(d.Recv.List[0].Type) + "." + d.Name.Name
			}
			if !wantFuncs[key] {
				continue
			}
			sig := *d
			sig.Body = nil
			sig.Doc = nil
			rendered, rErr := renderASTNode(fset, &sig)
			if rErr != nil {
				return "", rErr
			}
			items = append(items, "func|"+key+"|"+rendered)
			foundFuncs[key] = true
		}
	}
	for _, name := range sortedKeys(wantTypes) {
		if !foundTypes[name] {
			return "", fmt.Errorf("type %q not found", name)
		}
	}
	for _, name := range sortedKeys(wantEnums) {
		if !foundEnums[name] {
			return "", fmt.Errorf("enum type %q not found", name)
		}
	}
	for _, name := range sortedKeys(wantFuncs) {
		if !foundFuncs[name] {
			return "", fmt.Errorf("func %q not found", name)
		}
	}
	if spec.AllExportedTypes && exportedTypeCount == 0 {
		return "", errors.New("all_exported_types matched 0 exported types")
	}
	slices.Sort(items)
	sum := sha256.Sum256([]byte(strings.Join(items, "\n") + "\n"))
	return hex.EncodeToString(sum[:]), nil
}

func renderASTNode(fset *token.FileSet, n ast.Node) (string, error) {
	var buf bytes.Buffer
	if err := printer.Fprint(&buf, fset, n); err != nil {
		return "", err
	}
	return strings.Join(strings.Fields(buf.String()), " "), nil
}

func recvBaseName(expr ast.Expr) string {
	switch t := expr.(type) {
	case *ast.StarExpr:
		return recvBaseName(t.X)
	case *ast.IndexExpr:
		return recvBaseName(t.X)
	case *ast.IndexListExpr:
		return recvBaseName(t.X)
	case *ast.Ident:
		return t.Name
	default:
		return ""
	}
}

func toSet(xs []string) map[string]bool {
	s := make(map[string]bool, len(xs))
	for _, x := range xs {
		s[x] = true
	}
	return s
}

func sortedStringMapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func captureCmd(dir, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out.String(), nil
}

func runStreamCmd(dir, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func printAuditReport(w io.Writer, rep auditReport) {
	status := "PASS"
	if !rep.OK {
		status = "FAIL"
	}
	fmt.Fprintf(w, "[gate] audit %s (strict=%v): modules=%d normative=%d bugs=%d retired=%d probes=%d structs=%d tests_verified=%d surface_hashes=%d\n",
		status, rep.Strict, rep.ModulesChecked, rep.NormativeConfigs, rep.BugConfigs, rep.RetiredDefects, rep.MutationProbes, rep.StructsChecked, rep.TestsVerified, rep.HashesChecked)
	if len(rep.OpenDefects) > 0 || len(rep.OpenBoundaryGaps) > 0 || len(rep.OpenDriftItems) > 0 {
		fmt.Fprintf(w, "[gate] open tracking ledger: defects=%d boundary_gaps=%d drift=%d (pass --strict to fail on open)\n",
			len(rep.OpenDefects), len(rep.OpenBoundaryGaps), len(rep.OpenDriftItems))
		for _, s := range rep.OpenDefects {
			fmt.Fprintf(w, "  [open defect] %s\n", s)
		}
		for _, s := range rep.OpenBoundaryGaps {
			fmt.Fprintf(w, "  [open gap]    %s\n", s)
		}
		for _, s := range rep.OpenDriftItems {
			fmt.Fprintf(w, "  [open drift]  %s\n", s)
		}
	}
	if rep.ExemptionLedger != nil {
		fmt.Fprintf(w, "  %s\n", tlaaudit.FormatExemptionLedger(*rep.ExemptionLedger))
	}
	for _, info := range rep.Infos {
		fmt.Fprintf(w, "  [info]  %s\n", info)
	}
	for _, warn := range rep.Warnings {
		fmt.Fprintf(w, "  [warn]  %s\n", warn)
	}
	for _, e := range rep.Errors {
		fmt.Fprintf(w, "  [error] %s\n", e)
	}
}

func runSelfTest() error {
	if got := strings.TrimSpace(stripTLAComments("A \\* SF_bad\n(* SF_bad (* nested *) *)\nB")); got != "A \n\nB" {
		return fmt.Errorf("stripTLAComments got %q", got)
	}
	faultRE := regexp.MustCompile(`(?i)^(Err|Error|Fail|Crash|Abort|Drop|Stall|Timeout|Fault)$`)
	for _, tc := range []struct {
		ident string
		want  []string
		match bool
	}{
		{"DBErr", []string{"DB", "Err"}, true},
		{"IOError", []string{"IO", "Error"}, true},
		{"HTTPFail", []string{"HTTP", "Fail"}, true},
		{"TCPTimeout", []string{"TCP", "Timeout"}, true},
		{"BTAbort", []string{"BT", "Abort"}, true},
		{"ERR_Step", []string{"ERR", "Step"}, true},
		{"ERR1", []string{"ERR", "1"}, true},
		{"WriterRecordErrorDrain", []string{"Writer", "Record", "Error", "Drain"}, true},
		{"CleanStep", []string{"Clean", "Step"}, false},
		{"parseURL", []string{"parse", "URL"}, false},
	} {
		if got := splitIdentWords(tc.ident); !slices.Equal(got, tc.want) {
			return fmt.Errorf("splitIdentWords(%q) = %v, want %v", tc.ident, got, tc.want)
		}
		if got := hasCamelFaultToken(tc.ident, faultRE); got != tc.match {
			return fmt.Errorf("hasCamelFaultToken(%q) = %v, want %v", tc.ident, got, tc.match)
		}
	}
	return withTempRepo(func(dir string) error {
		rep := runAudit(dir, auditOptions{checkHashes: true, strict: true})
		if !rep.OK {
			return fmt.Errorf("clean fixture failed: %v", rep.Errors)
		}
		cases := []struct {
			name   string
			mutate func() error
			want   string
		}{
			{
				name: "orphan cfg file",
				mutate: func() error {
					return writeF(dir, "docs/tla/Demo_Orphan.cfg", "INIT Init\nNEXT Next\nINVARIANT TypeOK\n")
				},
				want: "unregistered file",
			},
			{
				name: "missing no_escape cfg",
				mutate: func() error {
					return writeF(dir, "docs/tla/Demo_NoEsc.cfg", "INIT Init\nNEXT Next\nCONSTANTS\nAllowStop = TRUE\nBugX = FALSE\nINVARIANT TypeOK\n")
				},
				want: "deadlock-masking",
			},
			{
				name: "forbidden SF_",
				mutate: func() error {
					return appendF(dir, "docs/tla/Demo.tla", "\nBadFair == SF_vars(Step)\n")
				},
				want: "forbidden strong fairness",
			},
			{
				name: "unallowlisted fault WF_",
				mutate: func() error {
					return appendF(dir, "docs/tla/Demo.tla", "\nBadFair == WF_vars(InjectCrash)\n")
				},
				want: "unallowlisted fault/error WF_",
			},
			{
				name: "multi-line unallowlisted fault WF_",
				mutate: func() error {
					return appendF(dir, "docs/tla/Demo.tla", "\nBadFair == WF_vars(\n    Step \\/\n    InjectCrash\n)\n")
				},
				want: "unallowlisted fault/error WF_",
			},
			{
				name: "tuple-subscript unallowlisted fault WF_",
				mutate: func() error {
					return appendF(dir, "docs/tla/Demo.tla", "\nBadFair == WF_<<x, y>>(InjectCrash)\n")
				},
				want: "unallowlisted fault/error WF_",
			},
			{
				name: "paren-subscript unallowlisted fault WF_",
				mutate: func() error {
					return appendF(dir, "docs/tla/Demo.tla", "\nBadFair == WF_(vars)(InjectCrash)\n")
				},
				want: "unallowlisted fault/error WF_",
			},
			{
				name: "string paren inside unallowlisted fault WF_",
				mutate: func() error {
					return appendF(dir, "docs/tla/Demo.tla", "\nBadFair == WF_vars(s = \")\" /\\ InjectCrash)\n")
				},
				want: "unallowlisted fault/error WF_",
			},
			{
				name: "whitespace expected_violation rejected",
				mutate: func() error {
					return replaceF(dir, "docs/tla/manifest.json", `"expected_exit_code": 11,`, `"expected_exit_code": 11, "expected_violation": "   ",`)
				},
				want: "expected_violation must not be whitespace-only",
			},
			{
				name: "no_escape bypass via role rename without reachable escape_hatch",
				mutate: func() error {
					if err := appendF(dir, "docs/tla/Demo.tla", "\nNextHardcoded == Step\n"); err != nil {
						return err
					}
					if err := replaceF(dir, "docs/tla/Demo_NoEsc.cfg", "NEXT Next", "NEXT NextHardcoded"); err != nil {
						return err
					}
					return replaceF(dir, "docs/tla/manifest.json", `"role": "no_escape"`, `"role": "safety"`)
				},
				want: "deadlock-masking",
			},
			{
				name: "dead Allow* escape hatch in no_escape cfg",
				mutate: func() error {
					if err := appendF(dir, "docs/tla/Demo.tla", "\nNextHardcoded == Step\n"); err != nil {
						return err
					}
					return replaceF(dir, "docs/tla/Demo_NoEsc.cfg", "NEXT Next", "NEXT NextHardcoded")
				},
				want: "does not transitively reference escape_hatch",
			},
			{
				name: "handled symbol never references field",
				mutate: func() error {
					if err := appendF(dir, "pkg/demo.go", "\nfunc noop() {}\n"); err != nil {
						return err
					}
					return replaceF(dir, "docs/tla/state_contracts.json", "handled:handleStop", "handled:noop")
				},
				want: "never references field \"flag\"",
			},
			{
				name: "expect_liveness with only action property",
				mutate: func() error {
					return replaceF(dir, "docs/tla/manifest.json", `"escape_hatches": ["AllowStop"],`, `"escape_hatches": ["AllowStop"], "invariants": [{"name": "Live", "kind": "action", "go_tests": ["pkg/demo_test.go:TestDemoFix"]}],`)
				},
				want: "declares no liveness PROPERTY",
			},
			{
				name: "non-orthogonal bug toggle in normative cfg",
				mutate: func() error {
					return replaceF(dir, "docs/tla/Demo.cfg", "BugX = FALSE", "BugX = TRUE")
				},
				want: "must set BugX = FALSE",
			},
			{
				name: "CHECK_DEADLOCK FALSE forbidden",
				mutate: func() error {
					return appendF(dir, "docs/tla/Demo.cfg", "\nCHECK_DEADLOCK FALSE\n")
				},
				want: "CHECK_DEADLOCK FALSE",
			},
			{
				name: "property escape disjunction",
				mutate: func() error {
					return replaceF(dir, "docs/tla/Demo.tla", "Live == <>done", "Live == <>done \\/ crashed")
				},
				want: "forbidden escape disjunction",
			},
			{
				name: "missing Go test symbol",
				mutate: func() error {
					return replaceF(dir, "pkg/demo_test.go", "TestDemoFix", "TestRenamed")
				},
				want: "not found or invalid",
			},
			{
				name: "empty Go test body rejected",
				mutate: func() error {
					return replaceF(dir, "pkg/demo_test.go", "func TestDemoFix(t *testing.T) { _ = t }", "func TestDemoFix(t *testing.T) {}")
				},
				want: "not found or invalid",
			},
			{
				name: "skip-only Go test body rejected",
				mutate: func() error {
					return replaceF(dir, "pkg/demo_test.go", "func TestDemoFix(t *testing.T) { _ = t }", `func TestDemoFix(t *testing.T) { t.Skip("todo") }`)
				},
				want: "not found or invalid",
			},
			{
				name: "wrong Go test signature rejected",
				mutate: func() error {
					return replaceF(dir, "pkg/demo_test.go", "func TestDemoFix(t *testing.T) { _ = t }", "func TestDemoFix(x int) { _ = x }")
				},
				want: "not found or invalid",
			},
			{
				name: "non-Test helper name rejected",
				mutate: func() error {
					if err := replaceF(dir, "pkg/demo_test.go", "TestDemoFix", "helperDemo"); err != nil {
						return err
					}
					return replaceF(dir, "docs/tla/manifest.json", "TestDemoFix", "helperDemo")
				},
				want: "must start with Test",
			},
			{
				name: "protocol tier missing Refinement Mapping header",
				mutate: func() error {
					if err := replaceF(dir, "docs/tla/Demo.tla", ", BugX", ""); err != nil {
						return err
					}
					if err := replaceF(dir, "docs/tla/Demo.cfg", "BugX = FALSE\n", ""); err != nil {
						return err
					}
					if err := replaceF(dir, "docs/tla/Demo_NoEsc.cfg", "BugX = FALSE\n", ""); err != nil {
						return err
					}
					_ = os.Remove(filepath.Join(dir, "docs/tla/Demo_Bug_X.cfg"))
					if err := replaceF(dir, "docs/tla/manifest.json", `"spec_tier": "legacy_detailed"`, `"spec_tier": "protocol"`); err != nil {
						return err
					}
					if err := replaceF(dir, "docs/tla/manifest.json", `"allowed_fault_fairness": [],`,
						`"allowed_fault_fairness": [], "invariants": [{"name": "Live", "kind": "liveness", "go_tests": ["pkg/demo_test.go:TestDemoFix"]}],`); err != nil {
						return err
					}
					if err := replaceF(dir, "docs/tla/manifest.json", `"max_legacy_bug_toggles": 1`, `"max_legacy_bug_toggles": 0`); err != nil {
						return err
					}
					return replaceF(dir, "docs/tla/manifest.json",
						"\"cfg\": \"Demo_Bug_X.cfg\", \"toggle\": \"BugX\",\n    \"kind\": \"defect\", \"status\": \"resolved\", \"expected_exit_code\": 12,",
						"\"kind\": \"defect\", \"status\": \"retired\",")
				},
				want: "Refinement Mapping header comment",
			},
			{
				name: "unregistered Go struct field",
				mutate: func() error {
					return replaceF(dir, "pkg/demo.go", "type S struct { flag bool }", "type S struct { flag bool; extra bool }")
				},
				want: "unregistered field \"extra\"",
			},
			{
				name: "stale handled symbol",
				mutate: func() error {
					return replaceF(dir, "pkg/demo.go", "func handleStop() { var s S; _ = s.flag }", "func handleOther() {}")
				},
				want: "handled symbol \"handleStop\" not declared",
			},
			{
				name: "untracked stale OPEN in Go marker",
				mutate: func() error {
					return appendF(dir, "docs/tla/Demo.tla", "\n\\* OPEN in Go\n")
				},
				want: "untracked stale marker",
			},
			{
				name: "contract-surface AST drift on signature change",
				mutate: func() error {
					return replaceF(dir, "pkg/demo.go", "func handleStop() { var s S; _ = s.flag }", "func handleStop(x int) { var s S; _ = s.flag }")
				},
				want: "contract-surface AST drift",
			},
			{
				name: "contract-surface AST drift on enum const addition",
				mutate: func() error {
					return replaceF(dir, "pkg/demo.go", "ModeB\n)", "ModeB\n\tModeC\n)")
				},
				want: "contract-surface AST drift",
			},
			{
				name: "contract-surface missing declared symbol",
				mutate: func() error {
					return replaceF(dir, "docs/tla/manifest.json", `"funcs": ["handleStop"]`, `"funcs": ["handleStop", "MissingFn"]`)
				},
				want: "func \"MissingFn\" not found",
			},
			{
				name: "unregistered Allow* constant",
				mutate: func() error {
					return replaceF(dir, "docs/tla/Demo.tla", "CONSTANTS AllowStop, BugX", "CONSTANTS AllowStop, AllowFastExit, BugX")
				},
				want: "unregistered Allow* constant \"AllowFastExit\"",
			},
			{
				name: "overlapping Allow* constant",
				mutate: func() error {
					return replaceF(dir, "docs/tla/manifest.json", `"escape_hatches": ["AllowStop"],`, `"escape_hatches": ["AllowStop"], "non_escape_allow_constants": ["AllowStop"],`)
				},
				want: "listed in both non_escape_allow_constants and escape_hatches",
			},
			{
				name: "legacy bug ratchet exceeded",
				mutate: func() error {
					return replaceF(dir, "docs/tla/manifest.json", `"max_legacy_bug_toggles": 1`, `"max_legacy_bug_toggles": 0`)
				},
				want: "exceeds ratchet max_legacy_bug_toggles=0",
			},
			{
				name: "retired defect without go_tests",
				mutate: func() error {
					if err := replaceF(dir, "docs/tla/Demo.tla", ", BugX", ""); err != nil {
						return err
					}
					if err := replaceF(dir, "docs/tla/Demo.cfg", "BugX = FALSE\n", ""); err != nil {
						return err
					}
					if err := replaceF(dir, "docs/tla/Demo_NoEsc.cfg", "BugX = FALSE\n", ""); err != nil {
						return err
					}
					_ = os.Remove(filepath.Join(dir, "docs/tla/Demo_Bug_X.cfg"))
					return replaceF(dir, "docs/tla/manifest.json",
						"\"cfg\": \"Demo_Bug_X.cfg\", \"toggle\": \"BugX\",\n    \"kind\": \"defect\", \"status\": \"resolved\", \"expected_exit_code\": 12,\n    \"go_tests\": [\"pkg/demo_test.go:TestDemoFix\"]",
						"\"kind\": \"defect\", \"status\": \"retired\",\n    \"go_tests\": []")
				},
				want: "retired defect must list at least one AST-verified go_tests entry",
			},
			{
				name: "duplicate owned_go_files across modules",
				mutate: func() error {
					if err := writeF(dir, "docs/tla/Demo2.tla", "---- MODULE Demo2 ----\nInit == TRUE\nNext == TRUE\nTypeOK == TRUE\n====\n"); err != nil {
						return err
					}
					if err := writeF(dir, "docs/tla/Demo2.cfg", "INIT Init\nNEXT Next\nINVARIANT TypeOK\n"); err != nil {
						return err
					}
					return replaceF(dir, "docs/tla/manifest.json",
						`"modules": [{`,
						`"modules": [{"name":"Demo2","tla":"Demo2.tla","spec_tier":"legacy_detailed","owned_go_files":["pkg/demo.go"],"contract_surface":[{"file":"pkg/demo.go","funcs":["handleStop"]}],"contract_surface_sha256":{},"escape_hatches":[],"allowed_fault_fairness":[],"configs":[{"cfg":"Demo2.cfg","role":"main","expect_liveness":false,"expected_exit_code":0}]}, {`)
				},
				want: "must be disjoint",
			},
			{
				name: "protocol tier forbids Bug* and line refs",
				mutate: func() error {
					if err := replaceF(dir, "docs/tla/manifest.json", `"spec_tier": "legacy_detailed"`, `"spec_tier": "protocol"`); err != nil {
						return err
					}
					return appendF(dir, "docs/tla/Demo.tla", "\n\\* demo.go:42\n")
				},
				want: "protocol-tier Demo.tla must not contain Bug* toggles",
			},
			{
				name: "protocol tier forbids Go line refs",
				mutate: func() error {
					if err := replaceF(dir, "docs/tla/Demo.tla", ", BugX", ""); err != nil {
						return err
					}
					if err := appendF(dir, "docs/tla/Demo.tla", "\n\\* see demo.go:42\n"); err != nil {
						return err
					}
					if err := replaceF(dir, "docs/tla/Demo.cfg", "BugX = FALSE\n", ""); err != nil {
						return err
					}
					if err := replaceF(dir, "docs/tla/Demo_NoEsc.cfg", "BugX = FALSE\n", ""); err != nil {
						return err
					}
					_ = os.Remove(filepath.Join(dir, "docs/tla/Demo_Bug_X.cfg"))
					if err := replaceF(dir, "docs/tla/manifest.json", `"spec_tier": "legacy_detailed"`, `"spec_tier": "protocol"`); err != nil {
						return err
					}
					return replaceF(dir, "docs/tla/manifest.json",
						"\"cfg\": \"Demo_Bug_X.cfg\", \"toggle\": \"BugX\",\n    \"kind\": \"defect\", \"status\": \"resolved\", \"expected_exit_code\": 12,",
						"\"kind\": \"defect\", \"status\": \"retired\",")
				},
				want: "must not reference Go line numbers",
			},
			{
				name: "protocol tier missing invariant mapping",
				mutate: func() error {
					if err := replaceF(dir, "docs/tla/Demo.tla", ", BugX", ""); err != nil {
						return err
					}
					if err := replaceF(dir, "docs/tla/Demo.cfg", "BugX = FALSE\n", ""); err != nil {
						return err
					}
					if err := replaceF(dir, "docs/tla/Demo_NoEsc.cfg", "BugX = FALSE\n", ""); err != nil {
						return err
					}
					_ = os.Remove(filepath.Join(dir, "docs/tla/Demo_Bug_X.cfg"))
					if err := replaceF(dir, "docs/tla/manifest.json", `"spec_tier": "legacy_detailed"`, `"spec_tier": "protocol"`); err != nil {
						return err
					}
					return replaceF(dir, "docs/tla/manifest.json",
						"\"cfg\": \"Demo_Bug_X.cfg\", \"toggle\": \"BugX\",\n    \"kind\": \"defect\", \"status\": \"resolved\", \"expected_exit_code\": 12,",
						"\"kind\": \"defect\", \"status\": \"retired\",")
				},
				want: "normative invariant/property \"Live\" missing from manifest invariants list",
			},
			{
				name: "operator-scoped mutation probe missing operator",
				mutate: func() error {
					return replaceF(dir, "docs/tla/manifest.json", `"operator": "Step"`, `"operator": "NoSuchOp"`)
				},
				want: "operator \"NoSuchOp\" matched 0 definitions",
			},
		}
		for _, tc := range cases {
			err := withTempRepo(func(d2 string) error {
				dir = d2
				if err := tc.mutate(); err != nil {
					return err
				}
				r := runAudit(d2, auditOptions{checkHashes: true, strict: true})
				if r.OK || !slices.ContainsFunc(r.Errors, func(s string) bool { return strings.Contains(s, tc.want) }) {
					return fmt.Errorf("case %q: expected error containing %q, got OK=%v errors=%v", tc.name, tc.want, r.OK, r.Errors)
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		if err := withTempRepo(func(d2 string) error {
			if err := appendF(d2, "pkg/demo.go", "\n// trailing comment\nfunc helperOnly() {}\n"); err != nil {
				return err
			}
			if err := replaceF(d2, "pkg/demo.go", "func handleStop() { var s S; _ = s.flag }", "func handleStop() {\n\t// body edit\n\tvar s S\n\t_ = s.flag\n}"); err != nil {
				return err
			}
			if err := replaceF(d2, "pkg/demo.go", "package pkg\n", "package pkg\n\n\n// shifted lines\n"); err != nil {
				return err
			}
			r := runAudit(d2, auditOptions{checkHashes: true, strict: true})
			if !r.OK {
				return fmt.Errorf("comment/body/line-shift edit unexpectedly failed: %v", r.Errors)
			}
			return nil
		}); err != nil {
			return err
		}
		if err := withTempRepo(func(d2 string) error {
			if err := replaceF(d2, "docs/tla/Demo.tla", "---- MODULE Demo ----\n", "---- MODULE Demo ----\n\\* Refinement Mapping: x -> S.flag\n"); err != nil {
				return err
			}
			if err := replaceF(d2, "docs/tla/Demo.tla", ", BugX", ""); err != nil {
				return err
			}
			if err := replaceF(d2, "docs/tla/Demo.cfg", "BugX = FALSE\n", ""); err != nil {
				return err
			}
			if err := replaceF(d2, "docs/tla/Demo_NoEsc.cfg", "BugX = FALSE\n", ""); err != nil {
				return err
			}
			_ = os.Remove(filepath.Join(d2, "docs/tla/Demo_Bug_X.cfg"))
			if err := replaceF(d2, "docs/tla/manifest.json", `"spec_tier": "legacy_detailed"`, `"spec_tier": "protocol"`); err != nil {
				return err
			}
			if err := replaceF(d2, "docs/tla/manifest.json", `"allowed_fault_fairness": [],`,
				`"allowed_fault_fairness": [], "invariants": [{"name": "Live", "kind": "liveness", "go_tests": ["pkg/demo_test.go:TestDemoFix"]}],`); err != nil {
				return err
			}
			if err := replaceF(d2, "docs/tla/manifest.json", `"max_legacy_bug_toggles": 1`, `"max_legacy_bug_toggles": 0`); err != nil {
				return err
			}
			if err := replaceF(d2, "docs/tla/manifest.json",
				"\"cfg\": \"Demo_Bug_X.cfg\", \"toggle\": \"BugX\",\n    \"kind\": \"defect\", \"status\": \"resolved\", \"expected_exit_code\": 12,",
				"\"kind\": \"defect\", \"status\": \"retired\","); err != nil {
				return err
			}
			r := runAudit(d2, auditOptions{checkHashes: true, strict: true})
			if !r.OK || r.RetiredDefects != 1 || r.BugConfigs != 0 {
				return fmt.Errorf("clean protocol-tier fixture failed: OK=%v retired=%d bugs=%d errors=%v", r.OK, r.RetiredDefects, r.BugConfigs, r.Errors)
			}
			return nil
		}); err != nil {
			return err
		}
		if err := selfTestDiffGate(); err != nil {
			return err
		}
		return nil
	})
}

func selfTestDiffGate() error {
	m := Manifest{
		Policies: Policies{
			MaxNonTestLinesPerChange: 100,
			MaxModulesPerChange:      1,
			RequireTestsOnOwned:      true,
		},
		Modules: []ModuleSpec{
			{Name: "A", OwnedGoFiles: []string{"a/a.go"}},
			{Name: "B", OwnedGoFiles: []string{"b/b.go"}, SharedSeamFiles: []string{"a/a.go"}},
		},
	}
	if err := selfTestDiffGateNonStrictWarnsOnBudgetButErrorsOnZeroTests(m); err != nil {
		return err
	}
	if err := selfTestDiffGateStrictPromotesBudgetToError(m); err != nil {
		return err
	}
	var ok auditReport
	evaluateDiffNumstat(&ok, m, auditOptions{diffBase: "HEAD~1", strict: true}, "20\t10\ta/a.go\n200\t0\ta/a_test.go\n")
	if len(ok.Errors) != 0 || len(ok.Warnings) != 0 || len(ok.Infos) != 2 {
		return fmt.Errorf("selfTestDiffGate clean diff failed: errors=%v warnings=%v infos=%v", ok.Errors, ok.Warnings, ok.Infos)
	}
	var rub auditReport
	evaluateRubricDiff(&rub, "HEAD~1", "--- a/docs/tla/manifest.json\n+++ b/docs/tla/manifest.json\n+  \"status\": \"accepted_non_goal\",\n--- /dev/null\n+++ b/docs/tla/state_contracts.json\n+  \"baseline_fields\": []\n")
	if len(rub.Warnings) != 1 || !strings.Contains(rub.Warnings[0], "accepted_non_goal") {
		return fmt.Errorf("selfTestDiffGate rubric diff got %v", rub.Warnings)
	}
	if err := selfTestManifestSemanticDiffCatchesInnerHashEdit(); err != nil {
		return err
	}
	if err := selfTestPatchManifestHashesPreservesKeyOrder(); err != nil {
		return err
	}
	return selfTestCmdUpdateHashesPreservesKeyOrder()
}

func selfTestDiffGateNonStrictWarnsOnBudgetButErrorsOnZeroTests(m Manifest) error {
	var warnRep auditReport
	evaluateDiffNumstat(&warnRep, m, auditOptions{diffBase: "HEAD~1", strict: false}, "80\t40\ta/a.go\n5\t0\tb/b.go\n")
	for _, want := range []string{"exceeds budget 100", "touch 2 owned TLA+ modules"} {
		if !slices.ContainsFunc(warnRep.Warnings, func(s string) bool { return strings.Contains(s, want) }) {
			return fmt.Errorf("selfTestDiffGate non-strict expected warning %q, got warnings=%v", want, warnRep.Warnings)
		}
	}
	if !slices.ContainsFunc(warnRep.Errors, func(s string) bool { return strings.Contains(s, "zero *_test.go") }) {
		return fmt.Errorf("selfTestDiffGate expected zero *_test.go error, got %v", warnRep.Errors)
	}
	return nil
}

func selfTestDiffGateStrictPromotesBudgetToError(m Manifest) error {
	var strictRep auditReport
	evaluateDiffNumstat(&strictRep, m, auditOptions{diffBase: "HEAD~1", strict: true}, "80\t40\ta/a.go\n5\t0\tb/b.go\n10\t0\tc/unrelated_test.go\n")
	for _, want := range []string{"exceeds budget 100", "touch 2 owned TLA+ modules"} {
		if !slices.ContainsFunc(strictRep.Errors, func(s string) bool { return strings.Contains(s, want) }) {
			return fmt.Errorf("selfTestDiffGate strict expected error %q, got errors=%v", want, strictRep.Errors)
		}
	}
	if !slices.ContainsFunc(strictRep.Warnings, func(s string) bool { return strings.Contains(s, "other package(s)") }) {
		return fmt.Errorf("selfTestDiffGate expected cross-package test warning, got %v", strictRep.Warnings)
	}
	return nil
}

func selfTestManifestSemanticDiffCatchesInnerHashEdit() error {
	baseM := Manifest{
		Modules: []ModuleSpec{{
			Name:                  "Demo",
			ContractSurfaceSHA256: map[string]string{"pkg/demo.go": "aaa"},
		}},
		BoundaryGaps: []BoundaryGap{{ID: "G-1", Status: "open"}},
	}
	sameM := Manifest{
		Modules: []ModuleSpec{{
			Name:                  "Demo",
			ContractSurfaceSHA256: map[string]string{"pkg/demo.go": "aaa"},
		}},
		BoundaryGaps: []BoundaryGap{{ID: "G-1", Status: "open"}},
	}
	var cleanSem auditReport
	evaluateManifestSemanticDiff(&cleanSem, "HEAD", baseM, sameM)
	if len(cleanSem.Warnings) != 0 {
		return fmt.Errorf("selfTestDiffGate identical manifests produced warnings: %v", cleanSem.Warnings)
	}
	curM := Manifest{
		Modules: []ModuleSpec{{
			Name:                  "Demo",
			ContractSurfaceSHA256: map[string]string{"pkg/demo.go": "bbb"},
		}},
		BoundaryGaps: []BoundaryGap{{ID: "G-1", Status: "accepted_non_goal"}},
	}
	var driftSem auditReport
	evaluateManifestSemanticDiff(&driftSem, "HEAD", baseM, curM)
	for _, want := range []string{"contract_surface_sha256 refreshed (Demo: pkg/demo.go)", "accepted_non_goal (G-1)"} {
		if !slices.ContainsFunc(driftSem.Warnings, func(s string) bool { return strings.Contains(s, want) }) {
			return fmt.Errorf("selfTestDiffGate semantic diff expected %q, got %v", want, driftSem.Warnings)
		}
	}
	return nil
}

func selfTestPatchManifestHashesPreservesKeyOrder() error {
	sampleJSON := "{\n  \"hash_baseline_commit\": \"abc\",\n  \"modules\": [\n    {\n      \"invariants\": [],\n      \"configs\": [],\n      \"contract_surface_sha256\": {\n        \"pkg/demo.go\": \"aaa\"\n      }\n    }\n  ]\n}\n"
	patched, patchedOK := patchManifestHashes([]byte(sampleJSON), "abc", "def", []hashReplacement{{file: "pkg/demo.go", oldVal: "aaa", newVal: "bbb"}})
	if !patchedOK {
		return errors.New("selfTestDiffGate patchManifestHashes returned ok=false")
	}
	wantPatched := strings.Replace(strings.Replace(sampleJSON, `"abc"`, `"def"`, 1), `"aaa"`, `"bbb"`, 1)
	if string(patched) != wantPatched {
		return fmt.Errorf("selfTestDiffGate patchManifestHashes altered formatting:\ngot:\n%s\nwant:\n%s", patched, wantPatched)
	}
	return nil
}

func selfTestCmdUpdateHashesPreservesKeyOrder() error {
	return withTempRepo(func(d2 string) error {
		if err := replaceF(d2, "docs/tla/manifest.json", `"escape_hatches": ["AllowStop"],`, `"invariants": [], "escape_hatches": ["AllowStop"],`); err != nil {
			return err
		}
		if err := replaceF(d2, "pkg/demo.go", "func handleStop() { var s S; _ = s.flag }", "func handleStop(x int) { var s S; _ = s.flag }"); err != nil {
			return err
		}
		before, rErr := os.ReadFile(filepath.Join(d2, "docs/tla/manifest.json"))
		if rErr != nil {
			return rErr
		}
		var updateLog bytes.Buffer
		if err := cmdUpdateHashes(d2, []string{"--module=Demo"}, &updateLog); err != nil {
			return err
		}
		if !strings.Contains(updateLog.String(), "updated 1 hash(es)") {
			return fmt.Errorf("cmdUpdateHashes did not log updated hash summary: %q", updateLog.String())
		}
		after, rErr := os.ReadFile(filepath.Join(d2, "docs/tla/manifest.json"))
		if rErr != nil {
			return rErr
		}
		if strings.Index(string(after), `"invariants"`) > strings.Index(string(after), `"configs"`) {
			return errors.New("cmdUpdateHashes reordered invariants/configs")
		}
		if bytes.Equal(before, after) {
			return errors.New("cmdUpdateHashes did not update changed hash")
		}
		r := runAudit(d2, auditOptions{checkHashes: true, strict: true})
		if !r.OK {
			return fmt.Errorf("audit failed after surgical cmdUpdateHashes: %v", r.Errors)
		}
		return nil
	})
}

func withTempRepo(fn func(string) error) error {
	dir, err := os.MkdirTemp("", "kakera-gate-test-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	goSrc := "package pkg\ntype Mode uint8\nconst (\n\tModeA Mode = iota\n\tModeB\n)\ntype S struct { flag bool }\nfunc handleStop() { var s S; _ = s.flag }\n"
	if err := writeF(dir, "pkg/demo.go", goSrc); err != nil {
		return err
	}
	goHash, err := hashContractSurfaceSpec(dir, ContractSurfaceSpec{
		File:  "pkg/demo.go",
		Enums: []string{"Mode"},
		Funcs: []string{"handleStop"},
	})
	if err != nil {
		return err
	}
	tlaSrc := "---- MODULE Demo ----\nCONSTANTS AllowStop, BugX\nVARIABLES x\nInit == x = TRUE\nNext == Step \\/ (AllowStop /\\ Other)\nStep == x' = TRUE\nOther == x' = TRUE\nTypeOK == x \\in BOOLEAN\nLive == <>done\nFair == WF_vars(Step)\nSpec == Init /\\ [][Next]_vars /\\ Fair\n====\n"
	files := map[string]string{
		"go.mod":                  "module example.com/demo\ngo 1.27.0\n",
		"pkg/demo_test.go":        "package pkg\nimport \"testing\"\nfunc TestDemoFix(t *testing.T) { _ = t }\n",
		"docs/tla/Demo.tla":       tlaSrc,
		"docs/tla/Demo.cfg":       "SPECIFICATION Spec\nCONSTANTS\nAllowStop = TRUE\nBugX = FALSE\nINVARIANTS\nTypeOK\nPROPERTIES\nLive\n",
		"docs/tla/Demo_NoEsc.cfg": "INIT Init\nNEXT Next\nCONSTANTS\nAllowStop = FALSE\nBugX = FALSE\nINVARIANT TypeOK\n",
		"docs/tla/Demo_Bug_X.cfg": "INIT Init\nNEXT Next\nCONSTANTS\nAllowStop = TRUE\nBugX = TRUE\nINVARIANT TypeOK\n",
		"docs/tla/README.md":      "Demo.tla\n",
		"docs/tla/manifest.json": fmt.Sprintf(`{
  "schema_version": 2,
  "hash_baseline_commit": "abc",
  "policies": {
    "forbid_strong_fairness": true,
    "forbid_deadlock_flag": true,
    "stale_open_markers": ["OPEN in Go"],
    "fault_fairness_regex": "(?i)(Crash|Err)",
    "property_escape_regexes": ["\\\\/\\s*crashed\\b"],
    "min_mutation_probes_per_module": 1,
    "forbid_line_refs_in_protocol_specs": true,
    "forbid_bug_toggles_in_protocol_specs": true,
    "max_legacy_bug_toggles": 1,
    "max_protocol_tla_lines": 50,
    "max_protocol_tla_vars": 4,
    "max_protocol_normative_cfgs": 3
  },
  "modules": [{
    "name": "Demo",
    "tla": "Demo.tla",
    "spec_tier": "legacy_detailed",
    "owned_go_files": ["pkg/demo.go"],
    "contract_surface": [{"file": "pkg/demo.go", "enums": ["Mode"], "funcs": ["handleStop"]}],
    "contract_surface_sha256": {"pkg/demo.go": "%s"},
    "escape_hatches": ["AllowStop"],
    "allowed_fault_fairness": [],
    "configs": [
      {"cfg": "Demo.cfg", "role": "main", "expect_liveness": true, "expected_exit_code": 0},
      {"cfg": "Demo_NoEsc.cfg", "role": "no_escape", "expect_liveness": false, "expected_exit_code": 0}
    ]
  }],
  "defects": [{
    "id": "D-1", "module": "Demo", "cfg": "Demo_Bug_X.cfg", "toggle": "BugX",
    "kind": "defect", "status": "resolved", "expected_exit_code": 12,
    "go_tests": ["pkg/demo_test.go:TestDemoFix"]
  }],
  "boundary_gaps": [],
  "drift_ledger": [],
  "mutation_probes": [{
    "id": "P-1", "module": "Demo", "cfg": "Demo.cfg",
    "operator": "Step", "find": "x' = TRUE", "replace": "x' = FALSE",
    "expected_exit_code": 11, "description": "break step"
  }]
}`, goHash),
		"docs/tla/state_contracts.json": `{
  "schema_version": 1,
  "structs": [{
    "id": "pkg.S", "module": "Demo", "file": "pkg/demo.go", "struct": "S",
    "axes": ["stop"],
    "watched_fields": {"flag": {"stop": "handled:handleStop"}},
    "baseline_fields": []
  }]
}`,
	}
	for rel, body := range files {
		if err := writeF(dir, rel, body); err != nil {
			return err
		}
	}
	return fn(dir)
}

func writeF(dir, rel, body string) error {
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(body), 0o644)
}

func appendF(dir, rel, extra string) error {
	p := filepath.Join(dir, filepath.FromSlash(rel))
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return os.WriteFile(p, append(b, extra...), 0o644)
}

func replaceF(dir, rel, old, nw string) error {
	p := filepath.Join(dir, filepath.FromSlash(rel))
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return os.WriteFile(p, []byte(strings.ReplaceAll(string(b), old, nw)), 0o644)
}
