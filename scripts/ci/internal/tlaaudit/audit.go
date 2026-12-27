// Package tlaaudit implements static TLA+ manifest, pruning, exemption-ledger,
// line-ref, and diff-aware .cfg budget-shrink checks for scripts/ci/gate.go.
package tlaaudit

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// RefinementContract documents a TLA+ module's abstraction boundary and protocol seams.
type RefinementContract struct {
	AbstractSummary string   `json:"abstract_summary"`
	ProtocolSeams   []string `json:"protocol_seams"`
	OutOfScope      []string `json:"out_of_scope"`
}

// DelegatedItem records an obligation explicitly delegated from L1 TLA+ to another layer.
type DelegatedItem struct {
	Item       string   `json:"item"`
	OwnerLayer string   `json:"owner_layer"`
	Refs       []string `json:"refs"`
}

// LegacyOverride holds per-module soft-budget ratchet overrides for protocol-tier specs.
type LegacyOverride struct {
	MaxLines int `json:"max_lines,omitempty"`
	MaxVars  int `json:"max_vars,omitempty"`
	MaxCfgs  int `json:"max_cfgs,omitempty"`
}

// ExemptionLedger summarizes exemption tag counts against configured/default ceilings.
type ExemptionLedger struct {
	Counts map[string]int `json:"counts"`
	Limits map[string]int `json:"limits"`
	Errors []string       `json:"-"`
}

// KnownExemptionTags returns the canonical sorted list of tracked exemption tags.
func KnownExemptionTags() []string {
	return []string{"audit:allow-no-deadlock", "audit:allow-sf", "audit:allow-typeok-bound", "cov:defensive-unreachable"}
}

// CheckPruningDirectives rejects .cfg state-space pruning directives (SYMMETRY, CONSTRAINT, ACTION_CONSTRAINT, VIEW).
func CheckPruningDirectives(mod, cfg string, pruning []string) []string {
	var errs []string
	for _, kw := range pruning {
		errs = append(errs, fmt.Sprintf("module %s: %s uses forbidden state-space pruning directive %s", mod, cfg, kw))
	}
	return errs
}

// CheckLineRefs rejects hardcoded Go line numbers (e.g. file.go:123 or L123) in docs/tla specs/README.
func CheckLineRefs(scope, fname, raw string) []string {
	re := regexp.MustCompile(`(?:\.go:\d+|\bL\d{2,4}\b)`)
	for i, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		if m := re.FindString(line); m != "" {
			return []string{fmt.Sprintf("%s (%s:%d): must not reference hardcoded line numbers (found %q)", scope, fname, i+1, m)}
		}
	}
	return nil
}

// AuditExemptions scans .tla/.cfg comments (ignoring backtick prose) for audit:allow-* and
// cov:defensive-unreachable tags, verifies parenthetical reasons, and enforces limits (default 0).
func AuditExemptions(files map[string]string, limits map[string]int) ExemptionLedger {
	known := KnownExemptionTags()
	knownSet := make(map[string]bool, len(known))
	l := ExemptionLedger{Counts: make(map[string]int, len(known)), Limits: make(map[string]int, len(known))}
	for _, tag := range known {
		knownSet[tag], l.Counts[tag], l.Limits[tag] = true, 0, 0
	}
	for _, tag := range slices.Sorted(maps.Keys(limits)) {
		if !knownSet[tag] {
			l.Errors = append(l.Errors, fmt.Sprintf("exemption_limits: unknown exemption tag %q", tag))
		} else if limits[tag] < 0 {
			l.Errors = append(l.Errors, fmt.Sprintf("exemption_limits: negative ceiling %d for %q", limits[tag], tag))
		} else {
			l.Limits[tag] = limits[tag]
		}
	}
	for _, fname := range slices.Sorted(maps.Keys(files)) {
		scanExemptionFile(&l, fname, files[fname], knownSet)
	}
	for _, tag := range known {
		if l.Counts[tag] > l.Limits[tag] {
			l.Errors = append(l.Errors, fmt.Sprintf("TLA-12: exemption %s count %d exceeds ceiling %d", tag, l.Counts[tag], l.Limits[tag]))
		}
	}
	return l
}

func scanExemptionFile(l *ExemptionLedger, fname, content string, knownSet map[string]bool) {
	tokRE := regexp.MustCompile(`\b(audit:allow-[a-z0-9-]+|cov:defensive-unreachable)(?:-(start|begin|end))?\b`)
	btRE, reasonRE, depth := regexp.MustCompile("`[^`]*`"), regexp.MustCompile(`^\s*\(([^()]+)\)`), 0
	for i, raw := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		var cmt string
		_, cmt, depth = scanCodeAndComment(raw, depth)
		cmt = btRE.ReplaceAllString(cmt, "")
		for _, m := range tokRE.FindAllStringSubmatchIndex(cmt, -1) {
			if m[4] >= 0 && cmt[m[4]:m[5]] == "end" {
				continue
			}
			tag := cmt[m[2]:m[3]]
			if !knownSet[tag] {
				l.Errors = append(l.Errors, fmt.Sprintf("TLA-12 (%s:%d): unknown exemption tag %q", fname, i+1, tag))
				continue
			}
			if rm := reasonRE.FindStringSubmatch(cmt[m[1]:]); rm == nil || strings.TrimSpace(rm[1]) == "" {
				l.Errors = append(l.Errors, fmt.Sprintf("TLA-12 (%s:%d): %s requires non-empty parenthetical (<reason>)", fname, i+1, tag))
			}
			l.Counts[tag]++
		}
	}
}

// FormatExemptionLedger renders a deterministic single-line [exemption-ledger] summary.
func FormatExemptionLedger(l ExemptionLedger) string {
	var parts []string
	for _, tag := range KnownExemptionTags() {
		parts = append(parts, fmt.Sprintf("%s=%d/%d", tag, l.Counts[tag], l.Limits[tag]))
	}
	return "[exemption-ledger] " + strings.Join(parts, " ")
}

// ParseConstInt parses a non-negative integer constant literal without creating errors.
func ParseConstInt(val string) (int, bool) {
	s, v := strings.TrimSpace(val), 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		v = v*10 + int(s[i]-'0')
	}
	return v, s != ""
}

// ParseConstSetSize parses a TLA+ set literal `{...}` and returns its element count.
func ParseConstSetSize(val string) (int, bool) {
	s := strings.TrimSpace(val)
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return 0, false
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return 0, true
	}
	count, depth, inStr := 1, 0, false
	for i := 0; i < len(inner); i++ {
		ch := inner[i]
		switch {
		case inStr && ch == '\\' && i+1 < len(inner):
			i++
		case inStr:
			inStr = ch != '"'
		case ch == '"':
			inStr = true
		case ch == '{' || ch == '(' || ch == '[':
			depth++
		case ch == '}' || ch == ')' || ch == ']':
			depth = max(0, depth-1)
		case ch == ',' && depth == 0:
			count++
		}
	}
	return count, true
}

// ParseCfgConstants extracts CONSTANT/CONSTANTS assignments from raw .cfg text.
func ParseCfgConstants(raw string) map[string]string {
	consts := map[string]string{}
	kwRE := regexp.MustCompile(`^(SPECIFICATION|INIT|NEXT|CONSTANTS?|INVARIANTS?|PROPERTIES|PROPERTY|CONSTRAINTS?|ACTION_CONSTRAINTS?|SYMMETRY|VIEW|CHECK_DEADLOCK|ALIAS|POSTCONDITION|TERMINAL)\b`)
	assignRE := regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*=\s*(.+)$`)
	inConst, depth := false, 0
	for _, rawLine := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
		var code string
		code, _, depth = scanCodeAndComment(rawLine, depth)
		line := strings.TrimSpace(code)
		if line == "" {
			continue
		}
		if m := kwRE.FindStringSubmatch(line); m != nil {
			inConst = m[1] == "CONSTANT" || m[1] == "CONSTANTS"
			line = strings.TrimSpace(strings.TrimPrefix(line, m[1]))
		}
		if inConst && line != "" {
			if am := assignRE.FindStringSubmatch(line); am != nil {
				consts[am[1]] = strings.TrimSpace(am[2])
			}
		}
	}
	return consts
}

// CheckConfigFloors verifies that a .cfg meets declared static budget_floors and set_size_floors.
func CheckConfigFloors(mod, cfg string, consts map[string]string, budgetFloors, setSizeFloors map[string]int) []string {
	errs := checkFloorMap(mod, cfg, "budget_floors", "non-negative integer", consts, budgetFloors, ParseConstInt)
	return append(errs, checkFloorMap(mod, cfg, "set_size_floors", "set literal", consts, setSizeFloors, ParseConstSetSize)...)
}

func checkFloorMap(mod, cfg, field, kind string, consts map[string]string, floors map[string]int, parse func(string) (int, bool)) []string {
	var errs []string
	for _, k := range slices.Sorted(maps.Keys(floors)) {
		raw, ok := consts[k]
		if !ok {
			errs = append(errs, fmt.Sprintf("module %s: %s missing constant %s required by %s (>= %d)", mod, cfg, k, field, floors[k]))
		} else if got, okP := parse(raw); !okP {
			errs = append(errs, fmt.Sprintf("module %s: %s constant %s=%q is not a %s for %s", mod, cfg, k, raw, kind, field))
		} else if got < floors[k] {
			errs = append(errs, fmt.Sprintf("module %s: %s constant %s=%d violates %s (>= %d)", mod, cfg, k, got, field, floors[k]))
		}
	}
	return errs
}

// CheckCfgBudgetShrink enforces TLA-11: shrinking any integer constant or set cardinality in a
// normative .cfg vs diff-base fails unless manifest.json updated that config's floors/budget_notes.
func CheckCfgBudgetShrink(cfg string, baseConsts, curConsts map[string]string, manifestFloorChanged bool) []string {
	if manifestFloorChanged {
		return nil
	}
	var errs []string
	for _, k := range slices.Sorted(maps.Keys(baseConsts)) {
		curVal, ok := curConsts[k]
		if !ok {
			continue
		}
		if bInt, okB := ParseConstInt(baseConsts[k]); okB {
			if cInt, okC := ParseConstInt(curVal); okC && cInt < bInt {
				errs = append(errs, fmt.Sprintf("TLA-11: %s shrunk integer constant %s (%d -> %d) without updating manifest.json budget_floors/budget_notes", cfg, k, bInt, cInt))
			}
		} else if bSz, okB := ParseConstSetSize(baseConsts[k]); okB {
			if cSz, okC := ParseConstSetSize(curVal); okC && cSz < bSz {
				errs = append(errs, fmt.Sprintf("TLA-11: %s shrunk set constant %s (size %d -> %d) without updating manifest.json set_size_floors/budget_notes", cfg, k, bSz, cSz))
			}
		}
	}
	return errs
}

// EffectiveSoftBudgets applies optional per-module legacy_overrides to protocol-tier soft budgets.
func EffectiveSoftBudgets(maxLines, maxVars, maxCfgs int, ov LegacyOverride) (int, int, int) {
	pick := func(base, override int) int {
		if override > 0 {
			return override
		}
		return base
	}
	return pick(maxLines, ov.MaxLines), pick(maxVars, ov.MaxVars), pick(maxCfgs, ov.MaxCfgs)
}

// ValidateModuleMetadata checks assumption_sources, refinement_contract, and delegated_to_go when populated.
func ValidateModuleMetadata(repoRoot, modName string, owned, shared, assumptions []string, rc *RefinementContract, delegated []DelegatedItem) []string {
	errs := validateAssumptions(repoRoot, modName, owned, shared, assumptions)
	if rc != nil {
		if strings.TrimSpace(rc.AbstractSummary) == "" {
			errs = append(errs, fmt.Sprintf("module %s: refinement_contract.abstract_summary must be non-empty", modName))
		}
		if len(rc.ProtocolSeams) == 0 || len(rc.OutOfScope) == 0 {
			errs = append(errs, fmt.Sprintf("module %s: refinement_contract.protocol_seams and out_of_scope must be non-empty", modName))
		}
	}
	return append(errs, validateDelegated(repoRoot, modName, delegated)...)
}

func validateAssumptions(repoRoot, modName string, owned, shared, assumptions []string) []string {
	var errs []string
	other, seen := make(map[string]bool, len(owned)+len(shared)), map[string]bool{}
	for _, p := range append(slices.Clone(owned), shared...) {
		other[p] = true
	}
	for _, p := range assumptions {
		if seen[p] {
			errs = append(errs, fmt.Sprintf("module %s: duplicate assumption_sources entry %q", modName, p))
			continue
		}
		seen[p] = true
		if strings.HasSuffix(p, "_test.go") || strings.HasSuffix(p, ".md") {
			errs = append(errs, fmt.Sprintf("module %s: assumption_sources entry %q must not be a test or markdown file", modName, p))
		}
		if other[p] {
			errs = append(errs, fmt.Sprintf("module %s: assumption_sources entry %q overlaps owned_go_files/shared_seam_files", modName, p))
		}
		if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(p))); err != nil {
			errs = append(errs, fmt.Sprintf("module %s: assumption_sources entry missing on disk: %s", modName, p))
		}
	}
	return errs
}

func validateDelegated(repoRoot, modName string, delegated []DelegatedItem) []string {
	var errs []string
	layers := map[string]bool{"kakeravet": true, "unit": true, "synctest": true, "dst": true, "e2e": true, "design": true, "lean": true}
	for i, d := range delegated {
		if strings.TrimSpace(d.Item) == "" || len(d.Refs) == 0 {
			errs = append(errs, fmt.Sprintf("module %s: delegated_to_go[%d] requires non-empty item and refs", modName, i))
		}
		if !layers[d.OwnerLayer] {
			errs = append(errs, fmt.Sprintf("module %s: delegated_to_go[%d] invalid owner_layer %q", modName, i, d.OwnerLayer))
		}
		for _, ref := range d.Refs {
			refPath, _, _ := strings.Cut(ref, ":")
			if strings.TrimSpace(refPath) == "" {
				errs = append(errs, fmt.Sprintf("module %s: delegated_to_go[%d] empty ref path %q", modName, i, ref))
			} else if _, err := os.Stat(filepath.Join(repoRoot, filepath.FromSlash(refPath))); err != nil {
				errs = append(errs, fmt.Sprintf("module %s: delegated_to_go[%d] ref missing on disk: %s", modName, i, ref))
			}
		}
	}
	return errs
}

func scanCodeAndComment(line string, depth int) (string, string, int) {
	var code, cmt strings.Builder
	inStr := false
	for i := 0; i < len(line); i++ {
		two := line[i:min(i+2, len(line))]
		switch {
		case depth > 0 && two == "(*":
			depth, i = depth+1, i+1
		case depth > 0 && two == "*)":
			depth, i = depth-1, i+1
			cmt.WriteByte(' ')
		case depth > 0:
			cmt.WriteByte(line[i])
		case inStr && line[i] == '\\' && i+1 < len(line):
			code.WriteString(line[i : i+2])
			i++
		case inStr:
			inStr = line[i] != '"'
			code.WriteByte(line[i])
		case two == `\*`:
			return code.String(), cmt.String() + " " + line[i+2:], depth
		case two == "(*":
			depth, i = 1, i+1
			cmt.WriteByte(' ')
		default:
			inStr = line[i] == '"'
			code.WriteByte(line[i])
		}
	}
	return code.String(), cmt.String(), depth
}
