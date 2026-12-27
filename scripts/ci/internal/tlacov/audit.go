package tlacov

import (
	"bytes"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// IsTerminalStutter reports whether name is one of Kakera's 4 whitelisted terminal stutter actions.
func IsTerminalStutter(name string) bool {
	return name == "TerminalStutter" || name == "TerminatedStutter" || name == "QuiescentStutter" || name == "StutterTerminal"
}

// Directive represents a validated cov:* comment directive attached to a TLA+ source line.
type Directive struct {
	Kind, Target string // "allow", "cfg", "defensive-unreachable"
	Line         int
}

// DirectiveAuditResult holds line-attached directives, exemption counts, and static validation errors.
type DirectiveAuditResult struct {
	ByLine         map[int][]Directive
	DefensiveCount int
	Errors         []string
}

type covParser struct {
	mod                    string
	validCfgs, validConsts map[string]bool
	openBase               string
	openDir                Directive
	openLine               int
	pending                []Directive
	res                    DirectiveAuditResult
}

// AuditDirectives validates all cov:* comment directives in tlaSource and maps them to source lines.
func AuditDirectives(moduleName, tlaSource string, validCfgs, validConsts map[string]bool) DirectiveAuditResult {
	p := covParser{mod: moduleName, validCfgs: validCfgs, validConsts: validConsts, res: DirectiveAuditResult{ByLine: map[int][]Directive{}}}
	tokRE, btRE := regexp.MustCompile(`\bcov:[A-Za-z0-9_-]+`), regexp.MustCompile("`[^`]*`")
	depth := 0
	for i, raw := range strings.Split(strings.ReplaceAll(tlaSource, "\r\n", "\n"), "\n") {
		var code, cmt string
		code, cmt, depth = scanTLALine(raw, depth)
		hasCode, cmt := strings.TrimSpace(code) != "", btRE.ReplaceAllString(cmt, "")
		for _, loc := range tokRE.FindAllStringIndex(cmt, -1) {
			p.step(i+1, cmt[loc[0]:loc[1]], cmt[loc[1]:], hasCode)
		}
		if hasCode && len(p.pending) > 0 {
			p.res.ByLine[i+1], p.pending = append(p.res.ByLine[i+1], p.pending...), nil
		} else if !hasCode && strings.TrimSpace(raw) == "" {
			p.pending = nil
		}
	}
	if p.openBase != "" {
		p.res.Errors = append(p.res.Errors, fmt.Sprintf("FAIL [cov-directive] %s:%d: unclosed cov block %q", p.mod, p.openLine, p.openBase))
	}
	return p.res
}

func (p *covParser) step(ln int, rawTok, after string, hasCode bool) {
	base, mode := rawTok, "single"
	if m := regexp.MustCompile(`^(cov:[A-Za-z0-9_-]+?)-(start|begin|end)$`).FindStringSubmatch(rawTok); m != nil {
		base, mode = m[1], "open"
		if m[2] == "end" {
			mode = "close"
		}
	}
	dir, errMsg := p.parseBase(ln, rawTok, base, mode, after)
	if errMsg != "" {
		p.res.Errors = append(p.res.Errors, errMsg)
		return
	}
	if mode == "close" {
		if p.openBase == "" {
			p.res.Errors = append(p.res.Errors, fmt.Sprintf("FAIL [cov-directive] %s:%d: stray %q with no matching -start/-begin", p.mod, ln, rawTok))
		} else if p.openBase != base {
			p.res.Errors = append(p.res.Errors, fmt.Sprintf("FAIL [cov-directive] %s:%d: mismatched %q closing open %q (line %d)", p.mod, ln, rawTok, p.openBase, p.openLine))
		} else {
			for cur := p.openLine; cur <= ln; cur++ {
				p.res.ByLine[cur] = append(p.res.ByLine[cur], p.openDir)
			}
			p.openBase = ""
		}
		return
	}
	if mode == "open" && p.openBase != "" {
		p.res.Errors = append(p.res.Errors, fmt.Sprintf("FAIL [cov-directive] %s:%d: nested cov block %q inside open %q (line %d)", p.mod, ln, base, p.openBase, p.openLine))
		return
	}
	if dir.Kind == "defensive-unreachable" {
		p.res.DefensiveCount++
	}
	if mode == "open" {
		p.openBase, p.openDir, p.openLine = base, dir, ln
	} else {
		p.res.ByLine[ln] = append(p.res.ByLine[ln], dir)
		if !hasCode {
			p.pending = append(p.pending, dir)
		}
	}
}

func (p *covParser) parseBase(ln int, rawTok, base, mode, after string) (Directive, string) {
	pfx := fmt.Sprintf("FAIL [cov-directive] %s:%d: ", p.mod, ln)
	if base == "cov:defensive-unreachable" {
		if mode == "close" {
			return Directive{Kind: "defensive-unreachable", Line: ln}, ""
		}
		if m := regexp.MustCompile(`^\s*\(([^()]+)\)`).FindStringSubmatch(after); m != nil && strings.TrimSpace(m[1]) != "" {
			return Directive{Kind: "defensive-unreachable", Target: strings.TrimSpace(m[1]), Line: ln}, ""
		}
		return Directive{}, pfx + rawTok + " requires non-empty parenthetical (<reason>)"
	}
	m := regexp.MustCompile(`^cov:(allow|cfg)-([A-Za-z0-9_.-]+)-only$`).FindStringSubmatch(base)
	if m == nil || (m[1] == "allow" && !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`).MatchString(m[2])) {
		return Directive{}, fmt.Sprintf("%sunknown or malformed cov directive %q", pfx, rawTok)
	}
	if m[1] == "allow" && p.validConsts != nil && !p.validConsts[m[2]] {
		return Directive{}, fmt.Sprintf("%s%s references unknown constant %q", pfx, rawTok, m[2])
	}
	if m[1] == "cfg" && p.validCfgs != nil && !p.validCfgs[m[2]] {
		return Directive{}, fmt.Sprintf("%s%s references unknown config %q", pfx, rawTok, m[2])
	}
	return Directive{Kind: m[1], Target: m[2], Line: ln}, ""
}

// IsConstantDisabled reports whether a .cfg constant assignment disables a guarded path.
func IsConstantDisabled(val string) bool {
	v := strings.TrimSpace(val)
	return v == "FALSE" || v == "0" || (strings.HasPrefix(v, "{") && strings.HasSuffix(v, "}") && strings.TrimSpace(v[1:len(v)-1]) == "")
}

// IsPureStutterAction runs transitive DFS over TLA+ operator definitions to detect pure-stutter actions.
func IsPureStutterAction(tlaSource string, key ActionKey) bool {
	m := maskTLAComments(tlaSource)
	return isPureStutterMasked(m, extractOpBodies(m), key)
}

func isPureStutterMasked(masked string, ops map[string]string, key ActionKey) bool {
	root := extractActionExpr(masked, ops, key)
	if root == "" {
		return false
	}
	strRE, primedRE := regexp.MustCompile(`"(?:\\.|[^"\\])*"`), regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*'`)
	unchangedRE, identRE := regexp.MustCompile(`\bUNCHANGED\b`), regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*\b`)
	visited, stack, hasUnchanged := map[string]bool{key.Name: key.Subloc == ""}, []string{root}, false
	for len(stack) > 0 {
		expr := strRE.ReplaceAllString(stack[len(stack)-1], `""`)
		stack = stack[:len(stack)-1]
		if primedRE.MatchString(expr) {
			return false
		}
		hasUnchanged = hasUnchanged || unchangedRE.MatchString(expr)
		for _, id := range identRE.FindAllString(expr, -1) {
			if body, ok := ops[id]; ok && !visited[id] {
				visited[id], stack = true, append(stack, body)
			}
		}
	}
	return hasUnchanged
}

// ConfigCheckInput supplies inputs for per-config dead-action and pure-stutter verification.
type ConfigCheckInput struct {
	ModuleName, CfgName, TLASource string
	CfgConstants                   map[string]string
	Directives                     map[int][]Directive
	Report                         Report
}

// ConfigCheckResult summarizes per-config dead-action/stutter results and action enabled flags.
type ConfigCheckResult struct {
	Errors, Warnings   []string
	Enabled, Defensive map[ActionKey]bool
}

// CheckConfigCoverage enforces Allow*-aware per-config dead-action and transitive pure-stutter gates.
func CheckConfigCoverage(in ConfigCheckInput) ConfigCheckResult {
	res := ConfigCheckResult{Enabled: make(map[ActionKey]bool, len(in.Report.Actions)), Defensive: map[ActionKey]bool{}}
	cfgBase, masked := strings.TrimSuffix(in.CfgName, ".cfg"), maskTLAComments(in.TLASource)
	ops := extractOpBodies(masked)
	for _, k := range slices.SortedFunc(maps.Keys(in.Report.Actions), CompareActionKeys) {
		c := in.Report.Actions[k]
		disabled, defensive := evalActionDisabled(k, cfgBase, in.CfgConstants, masked, ops, in.Directives)
		res.Enabled[k], res.Defensive[k] = !disabled, defensive
		if c.Total == 0 && !disabled {
			res.Errors = append(res.Errors, fmt.Sprintf("FAIL [dead-action] %s: %s executed 0 times (enabled in this cfg)", in.CfgName, k))
		} else if c.Total > 0 && c.Distinct == 0 && !IsTerminalStutter(k.Name) {
			if isPureStutterMasked(masked, ops, k) {
				res.Errors = append(res.Errors, fmt.Sprintf("FAIL [stutter] %s: non-terminal action %s has distinct=0, total=%d and only UNCHANGED (no primed variables)", in.CfgName, k, c.Total))
			} else {
				res.Warnings = append(res.Warnings, fmt.Sprintf("%s: %s has distinct=0, total=%d (convergent transitions with primed variables)", in.CfgName, k, c.Total))
			}
		}
	}
	return res
}

type modActEntry struct {
	enCnt, enTot, allTot int64
	defensive            bool
}

// ModuleTracker aggregates per-config coverage checks to verify module-wide action liveness.
type ModuleTracker struct{ entries map[ActionKey]modActEntry }

// NewModuleTracker creates an initialized ModuleTracker.
func NewModuleTracker() *ModuleTracker { return &ModuleTracker{entries: map[ActionKey]modActEntry{}} }

// Record merges one config's TLC coverage report and check result into the module tracker.
func (t *ModuleTracker) Record(rep Report, chk ConfigCheckResult) {
	for k, c := range rep.Actions {
		e := t.entries[k]
		e.allTot, e.defensive = e.allTot+c.Total, e.defensive || chk.Defensive[k]
		if chk.Enabled[k] {
			e.enCnt, e.enTot = e.enCnt+1, e.enTot+c.Total
		}
		t.entries[k] = e
	}
}

// Check returns FAIL [dead-action] errors for actions never executed across enabled/all configs.
func (t *ModuleTracker) Check(moduleName string) []string {
	var errs []string
	for _, k := range slices.SortedFunc(maps.Keys(t.entries), CompareActionKeys) {
		if e := t.entries[k]; !e.defensive && ((e.enCnt > 0 && e.enTot == 0) || (e.enCnt == 0 && e.allTot == 0)) {
			errs = append(errs, fmt.Sprintf("FAIL [dead-action] module %s: %s executed 0 times across normative configs", moduleName, k))
		}
	}
	return errs
}

func evalActionDisabled(key ActionKey, cfgBase string, cfgConsts map[string]string, masked string, ops map[string]string, directives map[int][]Directive) (bool, bool) {
	dirs := append([]Directive(nil), directives[key.Line]...)
	if sp, ok := parseSublocSpan(key.Subloc); ok && sp[0] != key.Line {
		dirs = append(dirs, directives[sp[0]]...)
	}
	hasCfgDir, cfgMatch := false, false
	for _, d := range dirs {
		if d.Kind == "defensive-unreachable" {
			return true, true
		}
		if d.Kind == "allow" && IsConstantDisabled(cfgConsts[d.Target]) {
			return true, false
		}
		if d.Kind == "cfg" {
			hasCfgDir, cfgMatch = true, cfgMatch || d.Target == cfgBase
		}
	}
	if hasCfgDir && !cfgMatch {
		return true, false
	}
	return hasDisabledPrefixConjunct(extractActionExpr(masked, ops, key), cfgConsts), false
}

func hasDisabledPrefixConjunct(expr string, cfgConsts map[string]string) bool {
	if len(cfgConsts) == 0 || strings.TrimSpace(expr) == "" {
		return false
	}
	identRE, ltRE := regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`), regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\s*<\s*([A-Za-z_][A-Za-z0-9_]*)$`)
	for _, c := range extractTopLevelPrefixConjuncts(expr) {
		if (identRE.MatchString(c) && cfgConsts[c] == "FALSE") || (ltRE.MatchString(c) && strings.TrimSpace(cfgConsts[ltRE.FindStringSubmatch(c)[1]]) == "0") {
			return true
		}
	}
	return false
}

func extractTopLevelPrefixConjuncts(expr string) []string {
	s, kwRE, idRE := stripOuterParens(strings.TrimSpace(expr)), regexp.MustCompile(`^(?:IF|CASE)\b`), regexp.MustCompile(`[A-Za-z0-9_]`)
	var out []string
	var cur strings.Builder
	depth := 0
	for i := 0; i < len(s); i++ {
		if delta, step := scanBracketStep(s, i); step > 0 {
			depth, i = max(0, depth+delta), i+step-1
			cur.WriteString(s[i-step+1 : i+1])
		} else if depth == 0 && i+1 < len(s) && s[i:i+2] == `/\` {
			if p := strings.TrimSpace(cur.String()); p != "" {
				out = append(out, p)
			}
			cur.Reset()
			i++
		} else if depth == 0 && ((i+1 < len(s) && s[i:i+2] == `\/`) || ((i == 0 || !idRE.MatchString(s[i-1:i])) && kwRE.MatchString(s[i:]))) {
			break
		} else {
			cur.WriteByte(s[i])
		}
	}
	if p := strings.TrimSpace(cur.String()); p != "" {
		out = append(out, p)
	}
	return out
}

func scanBracketStep(s string, i int) (int, int) {
	if strings.IndexByte("([{", s[i]) >= 0 {
		return 1, 1
	}
	if strings.IndexByte(")]}", s[i]) >= 0 {
		return -1, 1
	}
	if two := s[i:min(i+2, len(s))]; two == "<<" || two == ">>" {
		if two == "<<" {
			return 1, 2
		}
		return -1, 2
	}
	return 0, 0
}

func stripOuterParens(s string) string {
	for len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		d := 0
		for i := 0; i < len(s); i++ {
			if s[i] == '(' {
				d++
			}
			if s[i] == ')' {
				d--
				if d == 0 && i < len(s)-1 {
					return s
				}
			}
		}
		if d != 0 {
			return s
		}
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func parseSublocSpan(subloc string) ([4]int, bool) {
	var sp [4]int
	fields := strings.Fields(subloc)
	if len(fields) != 4 {
		return sp, false
	}
	for idx, f := range fields {
		for _, ch := range []byte(f) {
			if ch < '0' || ch > '9' {
				return sp, false
			}
			sp[idx] = sp[idx]*10 + int(ch-'0')
		}
	}
	return sp, sp[0] >= 1 && sp[2] >= sp[0] && sp[1] >= 1 && sp[3] >= 1
}

func extractActionExpr(masked string, ops map[string]string, key ActionKey) string {
	sp, ok := parseSublocSpan(key.Subloc)
	if !ok {
		return ops[key.Name]
	}
	lines := strings.Split(strings.ReplaceAll(masked, "\r\n", "\n"), "\n")
	if sp[0] > len(lines) || sp[2] > len(lines) {
		return ""
	}
	part := slices.Clone(lines[sp[0]-1 : sp[2]])
	last := len(part) - 1
	part[last] = part[last][:min(sp[3], len(part[last]))]
	part[0] = part[0][min(sp[1]-1, len(part[0])):]
	return strings.Join(part, "\n")
}

func extractOpBodies(masked string) map[string]string {
	opDefRE, secEndRE := regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)(?:\([^)]*\))?\s*==(.*)$`), regexp.MustCompile(`^(?:====+|----+)$`)
	ops, cur := map[string]string{}, ""
	for _, line := range strings.Split(strings.ReplaceAll(masked, "\r\n", "\n"), "\n") {
		if m := opDefRE.FindStringSubmatch(line); m != nil {
			cur, ops[m[1]] = m[1], m[2]+"\n"
		} else if secEndRE.MatchString(strings.TrimSpace(line)) {
			cur = ""
		} else if cur != "" {
			ops[cur] += line + "\n"
		}
	}
	return ops
}

func maskTLAComments(src string) string {
	lines := strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	depth := 0
	for i, line := range lines {
		lines[i], _, depth = scanTLALine(line, depth)
	}
	return strings.Join(lines, "\n")
}

func scanTLALine(line string, depth int) (string, string, int) {
	code, inStr := bytes.Repeat([]byte{' '}, len(line)), false
	var cmt strings.Builder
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
			code[i], code[i+1], i = line[i], line[i+1], i+1
		case inStr:
			inStr, code[i] = line[i] != '"', line[i]
		case two == `\*`:
			return string(code), cmt.String() + " " + line[i+2:], depth
		case two == "(*":
			depth, i = 1, i+1
			cmt.WriteByte(' ')
		default:
			inStr, code[i] = line[i] == '"', line[i]
		}
	}
	return string(code), cmt.String(), depth
}
