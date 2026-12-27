// Package tlacov parses TLC output, enforces zero warnings, rejects vacuous initial-state mutations,
// and implements fail-closed TLC action/sub-expression coverage parsing.
package tlacov

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// ActionKey uniquely identifies a TLC action entry by (Name, Line, Subloc).
type ActionKey struct {
	Name   string
	Line   int
	Subloc string
}

// String renders a stable human-readable identifier for an ActionKey.
func (k ActionKey) String() string {
	if k.Subloc != "" {
		return fmt.Sprintf("%s@L%d(%s)", k.Name, k.Line, k.Subloc)
	}
	return fmt.Sprintf("%s@L%d", k.Name, k.Line)
}

// CompareActionKeys defines deterministic ordering for ActionKey sorting.
func CompareActionKeys(a, b ActionKey) int {
	if a.Line != b.Line {
		return a.Line - b.Line
	}
	if a.Name != b.Name {
		return strings.Compare(a.Name, b.Name)
	}
	return strings.Compare(a.Subloc, b.Subloc)
}

// ActionCounts holds TLC distinct and total transition counts for an action.
type ActionCounts struct {
	Distinct int64
	Total    int64
}

// SubexprSpan identifies a source span inside a TLA+ module.
type SubexprSpan struct {
	StartLine int
	StartCol  int
	EndLine   int
	EndCol    int
}

// Report holds parsed TLC diagnostics and fail-closed coverage statistics.
type Report struct {
	StatesSummary string
	Warnings      []string
	Actions       map[ActionKey]ActionCounts
	Subexprs      map[SubexprSpan]int64
	SubexprCtx    map[SubexprSpan][]string
	UnknownLines  []string
	FoundStats    bool
}

// CheckWarnings returns all lines in TLC output that begin with "Warning:".
func CheckWarnings(tlcOutput string) []string {
	var warns []string
	for raw := range strings.SplitSeq(strings.ReplaceAll(tlcOutput, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(raw, "Warning:") {
			warns = append(warns, strings.TrimSpace(raw))
		}
	}
	return warns
}

// CheckWarningsError fails hard if TLC emitted any ^Warning: line.
func CheckWarningsError(label, tlcOutput string) error {
	warns := CheckWarnings(tlcOutput)
	if len(warns) == 0 {
		return nil
	}
	return fmt.Errorf("FAIL [tlc-warning] %s: TLC emitted %d warning(s) (first: %s)", label, len(warns), warns[0])
}

// CheckVacuousInitialViolation rejects mutation probe runs whose violation occurred in the initial state.
func CheckVacuousInitialViolation(tlcOutput string) error {
	if strings.Contains(tlcOutput, "is violated by the initial state") {
		return fmt.Errorf("FAIL [vacuous-mutation]: violation occurred in the initial state (vacuous mutation probe)")
	}
	return nil
}

type covPatterns struct {
	statesRE  *regexp.Regexp
	actionRE  *regexp.Regexp
	invRE     *regexp.Regexp
	varRE     *regexp.Regexp
	subexprRE *regexp.Regexp
}

func newCovPatterns() covPatterns {
	return covPatterns{
		statesRE:  regexp.MustCompile(`^(\d+ states generated, \d+ distinct states found,.*)$`),
		actionRE:  regexp.MustCompile(`^<([A-Za-z0-9_]+)\s+line\s+(\d+),\s+col\s+\d+\s+to\s+line\s+\d+,\s+col\s+\d+\s+of\s+module\s+([A-Za-z0-9_]+)(?:\s*\(([^)]+)\))?>:\s+(\d+):(\d+)\s*$`),
		invRE:     regexp.MustCompile(`^<([A-Za-z0-9_]+)\s+line\s+(\d+),\s+col\s+\d+\s+to\s+line\s+\d+,\s+col\s+\d+\s+of\s+module\s+([A-Za-z0-9_]+)(?:\s*\(([^)]+)\))?>\s*$`),
		varRE:     regexp.MustCompile(`^<([A-Za-z0-9_]+)\s+line\s+(\d+),\s+col\s+\d+\s+to\s+line\s+\d+,\s+col\s+\d+\s+of\s+module\s+([A-Za-z0-9_]+)>:\s+(\d+)\s*$`),
		subexprRE: regexp.MustCompile(`^[ \t][ \t|]*line\s+(\d+),\s+col\s+(\d+)\s+to\s+line\s+(\d+),\s+col\s+(\d+)\s+of\s+module\s+([A-Za-z0-9_]+):\s+(\d+)(?::(\d+))?\s*$`),
	}
}

type blockState struct {
	actions    map[ActionKey]ActionCounts
	subexprs   map[SubexprSpan]int64
	subexprCtx map[SubexprSpan]map[string]bool
	unknown    []string
	section    string
	actionProp bool
}

func newBlockState() blockState {
	return blockState{
		actions:    make(map[ActionKey]ActionCounts),
		subexprs:   make(map[SubexprSpan]int64),
		subexprCtx: make(map[SubexprSpan]map[string]bool),
	}
}

// ParseCoverage parses the final TLC coverage statistics block fail-closed.
func ParseCoverage(tlcOutput, moduleName string, varsTupleLines map[int]bool) (Report, error) {
	pat := newCovPatterns()
	rep := Report{
		Warnings:   CheckWarnings(tlcOutput),
		Actions:    make(map[ActionKey]ActionCounts),
		Subexprs:   make(map[SubexprSpan]int64),
		SubexprCtx: make(map[SubexprSpan][]string),
	}

	inStats := false
	sawEnd := false
	cur := newBlockState()
	final := newBlockState()

	lines := strings.Split(strings.ReplaceAll(tlcOutput, "\r\n", "\n"), "\n")
	for idx, line := range lines {
		if m := pat.statesRE.FindStringSubmatch(line); m != nil {
			rep.StatesSummary = m[1]
		}
		if strings.HasPrefix(line, "The coverage statistics at ") {
			inStats = true
			rep.FoundStats = true
			sawEnd = false
			cur = newBlockState()
			continue
		}
		if inStats && strings.HasPrefix(line, "End of statistics") {
			inStats = false
			sawEnd = true
			final = cur
			continue
		}
		if !inStats || strings.TrimSpace(line) == "" {
			continue
		}
		parseCoverageLine(&cur, pat, idx+1, line, moduleName, varsTupleLines)
	}
	rep.Actions = final.actions
	rep.Subexprs = final.subexprs
	rep.UnknownLines = final.unknown
	for span, ctxSet := range final.subexprCtx {
		ctxs := make([]string, 0, len(ctxSet))
		for c := range ctxSet {
			ctxs = append(ctxs, c)
		}
		slices.Sort(ctxs)
		rep.SubexprCtx[span] = ctxs
	}

	if !rep.FoundStats {
		return rep, fmt.Errorf("FAIL [parser] %s: TLC output missing coverage statistics block", moduleName)
	}
	if !sawEnd {
		return rep, fmt.Errorf("FAIL [parser] %s: TLC coverage statistics block truncated (missing End of statistics)", moduleName)
	}
	if len(rep.UnknownLines) > 0 {
		return rep, fmt.Errorf("FAIL [parser] %s: %d unrecognized line(s) inside TLC coverage block (first: %s)", moduleName, len(rep.UnknownLines), rep.UnknownLines[0])
	}
	if len(rep.Actions) == 0 {
		return rep, fmt.Errorf("FAIL [parser] %s: parsed 0 non-Init actions from TLC coverage block", moduleName)
	}
	return rep, nil
}

func parseCoverageLine(st *blockState, pat covPatterns, logLine int, line, moduleName string, varsTupleLines map[int]bool) {
	if m := pat.actionRE.FindStringSubmatch(line); m != nil {
		actName, actMod, subloc := m[1], m[3], m[4]
		lineNo, _ := strconv.Atoi(m[2])
		distinct, _ := strconv.ParseInt(m[5], 10, 64)
		total, _ := strconv.ParseInt(m[6], 10, 64)
		st.actionProp = false
		st.section = formatSection(actName, subloc, "")
		if actMod == moduleName && actName != "Init" {
			key := ActionKey{Name: actName, Line: lineNo, Subloc: subloc}
			prev := st.actions[key]
			st.actions[key] = ActionCounts{Distinct: prev.Distinct + distinct, Total: prev.Total + total}
		}
		return
	}
	if m := pat.invRE.FindStringSubmatch(line); m != nil {
		invName, subloc := m[1], m[4]
		st.actionProp = (invName == "Action")
		st.section = formatSection(invName, subloc, " [invariant/property]")
		return
	}
	if pat.varRE.MatchString(line) {
		st.actionProp = false
		st.section = ""
		return
	}
	if m := pat.subexprRE.FindStringSubmatch(line); m != nil {
		parseSubexprLine(st, m, moduleName, varsTupleLines)
		return
	}
	st.unknown = append(st.unknown, fmt.Sprintf("log:%d: %s", logLine, line))
}

func parseSubexprLine(st *blockState, m []string, moduleName string, varsTupleLines map[int]bool) {
	if m[5] != moduleName {
		return
	}
	sLine, _ := strconv.Atoi(m[1])
	sCol, _ := strconv.Atoi(m[2])
	eLine, _ := strconv.Atoi(m[3])
	eCol, _ := strconv.Atoi(m[4])
	hits, _ := strconv.ParseInt(m[6], 10, 64)
	if st.actionProp && allLinesInSet(sLine, eLine, varsTupleLines) {
		return
	}
	span := SubexprSpan{StartLine: sLine, StartCol: sCol, EndLine: eLine, EndCol: eCol}
	st.subexprs[span] += hits
	if st.section != "" {
		if st.subexprCtx[span] == nil {
			st.subexprCtx[span] = make(map[string]bool)
		}
		st.subexprCtx[span][st.section] = true
	}
}

func formatSection(name, subloc, suffix string) string {
	if subloc != "" {
		return fmt.Sprintf("%s (%s)", name, subloc)
	}
	return name + suffix
}

func allLinesInSet(start, end int, set map[int]bool) bool {
	if len(set) == 0 || start > end {
		return false
	}
	for ln := start; ln <= end; ln++ {
		if !set[ln] {
			return false
		}
	}
	return true
}

// FindVarsTupleLines returns the 1-indexed line set of `vars == << ... >>` and any same-module
// helper tuple definitions `<helper> == << ... >>` transitively referenced by `vars`.
func FindVarsTupleLines(tlaSource string) map[int]bool {
	clean := stripTLACommentsPreservingLines(tlaSource)
	tupleDefRE := regexp.MustCompile(`^\s*([A-Za-z_][A-Za-z0-9_]*)\s*==\s*<<`)
	identRE := regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*\b`)

	type tupleDef struct {
		lines  []int
		idents []string
	}
	defs := make(map[string]tupleDef)
	lines := strings.Split(strings.ReplaceAll(clean, "\r\n", "\n"), "\n")

	curName := ""
	angleDepth := 0
	var curDef tupleDef
	for i, line := range lines {
		ln := i + 1
		if curName == "" {
			if m := tupleDefRE.FindStringSubmatch(line); m != nil {
				curName = m[1]
				curDef = tupleDef{}
				angleDepth = 0
			} else {
				continue
			}
		}
		curDef.lines = append(curDef.lines, ln)
		curDef.idents = append(curDef.idents, identRE.FindAllString(line, -1)...)
		angleDepth += strings.Count(line, "<<") - strings.Count(line, ">>")
		if angleDepth <= 0 {
			defs[curName] = curDef
			curName = ""
		}
	}

	result := make(map[int]bool)
	visited := make(map[string]bool)
	stack := []string{"vars"}
	for len(stack) > 0 {
		name := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if visited[name] {
			continue
		}
		visited[name] = true
		def, ok := defs[name]
		if !ok {
			continue
		}
		for _, ln := range def.lines {
			result[ln] = true
		}
		for _, id := range def.idents {
			if !visited[id] {
				stack = append(stack, id)
			}
		}
	}
	return result
}

func stripTLACommentsPreservingLines(src string) string {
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
