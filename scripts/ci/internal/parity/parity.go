// Package parity validates cross-file verification consistency across verify.go, Makefile, docs, and release/E2E ceilings.
package parity

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Config configures repository-wide parity checks.
type Config struct {
	RepoRoot      string
	ValidStages   []string
	ValidLayers   []string
	ValidProfiles []string
	ValidFlags    []string
}

// Check runs all cross-file parity checks and returns a combined error on any drift.
func Check(cfg Config) error {
	if strings.TrimSpace(cfg.RepoRoot) == "" {
		return errors.New("parity: RepoRoot must not be empty")
	}
	return errors.Join(
		checkMakefileParity(cfg),
		checkDocsParity(cfg),
		checkCIWorkflowParity(cfg),
		checkReleaseWorkflowParity(cfg),
		checkBinarySizeCeilingParity(cfg.RepoRoot),
	)
}

func checkMakefileParity(cfg Config) error {
	raw, err := os.ReadFile(filepath.Join(cfg.RepoRoot, "Makefile"))
	if err != nil {
		return fmt.Errorf("parity(Makefile): read Makefile: %w", err)
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	stageSet, flagSet := toSet(cfg.ValidStages), toSet(cfg.ValidFlags)
	layerSet, profileSet := toSet(cfg.ValidLayers), toSet(cfg.ValidProfiles)

	targets := make(map[string]bool)
	phony := make(map[string]bool)
	helpEntries := make(map[string]bool)
	targetStages := make(map[string][]string)
	curTarget, ciDeps := "", ""
	var errs []error

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		collectMakefileMetadata(line, trimmed, targets, phony, helpEntries, &curTarget, &ciDeps)
		if !strings.HasPrefix(line, "\t") {
			continue
		}
		if strings.Contains(trimmed, "$(VERIFY_CMD)") || strings.Contains(trimmed, "scripts/ci/verify.go") {
			seen := make(map[string]bool)
			errs = append(errs, validateVerifyCommandTokens(fmt.Sprintf("Makefile:%d", i+1), trimmed, stageSet, layerSet, profileSet, flagSet, seen)...)
			for st := range seen {
				targetStages[curTarget] = append(targetStages[curTarget], st)
			}
		}
	}

	errs = append(errs, checkMakefileRequiredStages(cfg.ValidStages, targets, phony, helpEntries, targetStages)...)
	errs = append(errs, checkMakefileCITarget(ciDeps)...)
	return errors.Join(errs...)
}

func collectMakefileMetadata(line, trimmed string, targets, phony, helpEntries map[string]bool, curTarget, ciDeps *string) {
	if rest, ok := strings.CutPrefix(trimmed, ".PHONY:"); ok {
		for tok := range strings.FieldsSeq(rest) {
			phony[tok] = true
		}
		return
	}
	if strings.HasPrefix(line, "\t") {
		if idx := strings.Index(trimmed, `@echo "  `); idx >= 0 {
			rest := trimmed[idx+len(`@echo "  `):]
			if name, _, ok := strings.Cut(rest, " "); ok && name != "" {
				helpEntries[name] = true
			}
		}
		return
	}
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return
	}
	name, deps, ok := strings.Cut(trimmed, ":")
	if !ok || strings.HasPrefix(deps, "=") || strings.ContainsAny(name, " \t$()") {
		return
	}
	*curTarget = name
	targets[name] = true
	if name == "ci" {
		*ciDeps = strings.TrimSpace(deps)
	}
}

func checkMakefileRequiredStages(validStages []string, targets, phony, helpEntries map[string]bool, targetStages map[string][]string) []error {
	var errs []error
	for _, stage := range validStages {
		target := "verify-" + stage
		if stage == "all" {
			target = "verify"
		}
		if !targets[target] {
			errs = append(errs, fmt.Errorf("parity(Makefile): missing target %s for stage %q", target, stage))
		} else if !slices.Contains(targetStages[target], stage) {
			errs = append(errs, fmt.Errorf("parity(Makefile): target %s does not invoke --stage=%s", target, stage))
		}
		if !phony[target] {
			errs = append(errs, fmt.Errorf("parity(Makefile): target %s missing from .PHONY", target))
		}
		if !helpEntries[target] {
			errs = append(errs, fmt.Errorf("parity(Makefile): target %s missing from help output", target))
		}
	}
	return errs
}

func checkMakefileCITarget(ciDeps string) []error {
	if ciDeps == "" {
		return []error{errors.New("parity(Makefile): missing ci target")}
	}
	deps := strings.Fields(ciDeps)
	var errs []error
	if !slices.Contains(deps, "verify-hygiene") {
		errs = append(errs, errors.New("parity(Makefile): ci target must include verify-hygiene"))
	}
	if !slices.Contains(deps, "verify-gate-strict") {
		errs = append(errs, errors.New("parity(Makefile): ci target must include verify-gate-strict"))
	}
	if slices.Contains(deps, "verify-gate") {
		errs = append(errs, errors.New("parity(Makefile): ci target must use verify-gate-strict rather than non-strict verify-gate"))
	}
	return errs
}

func checkDocsParity(cfg Config) error {
	stageSet, flagSet := toSet(cfg.ValidStages), toSet(cfg.ValidFlags)
	layerSet, profileSet := toSet(cfg.ValidLayers), toSet(cfg.ValidProfiles)
	var errs []error
	agentsCmds, err := extractDocVerifyCommands(filepath.Join(cfg.RepoRoot, "AGENTS.md"), "AGENTS.md", stageSet, layerSet, profileSet, flagSet, &errs)
	if err != nil {
		errs = append(errs, err)
	}
	roadmapCmds, err := extractDocVerifyCommands(filepath.Join(cfg.RepoRoot, "docs", "ROADMAP.md"), "docs/ROADMAP.md", stageSet, layerSet, profileSet, flagSet, &errs)
	if err != nil {
		errs = append(errs, err)
	}
	if len(agentsCmds) == 0 {
		errs = append(errs, errors.New("parity(docs): AGENTS.md contains no scripts/ci/verify.go commands"))
	}
	if len(roadmapCmds) == 0 {
		errs = append(errs, errors.New("parity(docs): docs/ROADMAP.md contains no scripts/ci/verify.go commands"))
	}
	if len(agentsCmds) > 0 && len(roadmapCmds) > 0 && !slices.Equal(agentsCmds, roadmapCmds) {
		errs = append(errs, fmt.Errorf("parity(docs): verification command blocks diverge between AGENTS.md (%v) and docs/ROADMAP.md (%v)", agentsCmds, roadmapCmds))
	}
	layeringPath := filepath.Join(cfg.RepoRoot, "docs", "development", "formal-abstraction-layering.md")
	if _, statErr := os.Stat(layeringPath); statErr == nil {
		if _, parseErr := extractDocVerifyCommands(layeringPath, "docs/development/formal-abstraction-layering.md", stageSet, layerSet, profileSet, flagSet, &errs); parseErr != nil {
			errs = append(errs, parseErr)
		}
	}
	return errors.Join(errs...)
}

func extractDocVerifyCommands(absPath, label string, stageSet, layerSet, profileSet, flagSet map[string]bool, errs *[]error) ([]string, error) {
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("parity(docs): read %s: %w", label, err)
	}
	inShell := false
	var cmds []string
	for i, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, "```"); ok {
			lang := strings.ToLower(strings.TrimSpace(rest))
			inShell = !inShell && (lang == "sh" || lang == "bash" || lang == "shell")
			continue
		}
		if !inShell || trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		code, _, _ := strings.Cut(trimmed, " #")
		code = strings.TrimSpace(code)
		if !strings.Contains(code, "scripts/ci/verify.go") {
			continue
		}
		cmds = append(cmds, strings.Join(strings.Fields(code), " "))
		*errs = append(*errs, validateVerifyCommandTokens(fmt.Sprintf("%s:%d", label, i+1), code, stageSet, layerSet, profileSet, flagSet, nil)...)
	}
	return cmds, nil
}

func validateVerifyCommandTokens(loc, line string, stageSet, layerSet, profileSet, flagSet, seenStages map[string]bool) []error {
	var errs []error
	for _, seg := range splitShellCommandSegments(line) {
		errs = append(errs, validateVerifySegment(loc, seg, stageSet, layerSet, profileSet, flagSet, seenStages, false)...)
	}
	return errs
}

func isVerifyCmdToken(tok string) bool {
	if tok == "$(VERIFY_CMD)" {
		return true
	}
	return strings.HasSuffix(strings.Trim(tok, `"'()`), "scripts/ci/verify.go")
}

func validateVerifySegment(loc string, fields []string, stageSet, layerSet, profileSet, flagSet, seenStages map[string]bool, forbidGoworkOff bool) []error {
	start := slices.IndexFunc(fields, isVerifyCmdToken)
	if start < 0 {
		return nil
	}
	var errs []error
	if forbidGoworkOff {
		for _, tok := range fields[:start] {
			if isInlineGoworkOff(tok) {
				errs = append(errs, fmt.Errorf("parity(%s): external GOWORK=off with verify.go is forbidden", loc))
			}
		}
	}
	for i := start + 1; i < len(fields); i++ {
		tok := strings.TrimSuffix(fields[i], ")")
		if !strings.HasPrefix(tok, "-") {
			continue
		}
		name, val, hasEq := parseFlagToken(tok)
		if name == "" {
			continue
		}
		if !flagSet[name] {
			errs = append(errs, fmt.Errorf("parity(%s): unknown verify.go flag --%s", loc, name))
			continue
		}
		switch name {
		case "stage", "layer", "profile":
			if !hasEq && i+1 < len(fields) {
				i++
				val = strings.TrimSuffix(fields[i], ")")
			}
			val = strings.Trim(val, `"'`)
			errs = append(errs, validateSelectorToken(loc, name, val, stageSet, layerSet, profileSet, seenStages)...)
		}
	}
	return errs
}

func checkCIWorkflowParity(cfg Config) error {
	return checkWorkflowFileParity(cfg, filepath.Join(".github", "workflows", "ci.yml"))
}

func checkReleaseWorkflowParity(cfg Config) error {
	relPath := filepath.Join(".github", "workflows", "release.yml")
	absPath := filepath.Join(cfg.RepoRoot, relPath)
	raw, err := os.ReadFile(absPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("parity(%s): read workflow: %w", filepath.ToSlash(relPath), err)
	}
	return errors.Join(
		checkWorkflowFileParity(cfg, relPath),
		checkReleaseArchiveCountParity(cfg.RepoRoot, filepath.ToSlash(relPath), string(raw)),
	)
}

func checkWorkflowFileParity(cfg Config, relPath string) error {
	rel := filepath.ToSlash(relPath)
	raw, err := os.ReadFile(filepath.Join(cfg.RepoRoot, relPath))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("parity(%s): read workflow: %w", rel, err)
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	stageSet, flagSet := toSet(cfg.ValidStages), toSet(cfg.ValidFlags)
	layerSet, profileSet := toSet(cfg.ValidLayers), toSet(cfg.ValidProfiles)

	var errs []error
	errs = append(errs, checkCIWorkflowEnvGuards(rel, lines)...)
	verifyInvocations := 0
	for i := 0; i < len(lines); i++ {
		startLine := i + 1
		joined := strings.TrimSpace(lines[i])
		if joined == "" || strings.HasPrefix(joined, "#") {
			continue
		}
		for strings.HasSuffix(joined, `\`) && i+1 < len(lines) {
			i++
			joined = strings.TrimSpace(strings.TrimSuffix(joined, `\`)) + " " + strings.TrimSpace(lines[i])
		}
		if !strings.Contains(joined, "scripts/ci/verify.go") {
			continue
		}
		loc := fmt.Sprintf("%s:%d", rel, startLine)
		candidate := unwrapCIWorkflowCommand(joined)
		matched := false
		for _, seg := range splitShellCommandSegments(candidate) {
			if slices.ContainsFunc(seg, isVerifyCmdToken) {
				matched = true
				verifyInvocations++
				errs = append(errs, validateVerifySegment(loc, seg, stageSet, layerSet, profileSet, flagSet, nil, true)...)
			}
		}
		if !matched {
			errs = append(errs, fmt.Errorf("parity(%s): could not parse scripts/ci/verify.go invocation %q", loc, joined))
		}
	}
	if verifyInvocations == 0 {
		errs = append(errs, fmt.Errorf("parity(%s): workflow must invoke scripts/ci/verify.go at least once", rel))
	}
	return errors.Join(errs...)
}

func checkReleaseArchiveCountParity(repoRoot, rel, content string) error {
	want, err := parsePackageAllTargetsCount(filepath.Join(repoRoot, "scripts", "release", "package.go"))
	if err != nil {
		return fmt.Errorf("parity(release-targets): %w", err)
	}
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var errs []error
	found := 0
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		rawVal, ok := extractExpectedArchiveCountVal(trimmed)
		if !ok {
			continue
		}
		found++
		got, parseErr := strconv.Atoi(rawVal)
		if parseErr != nil || got != want {
			errs = append(errs, fmt.Errorf("parity(%s:%d): EXPECTED_ARCHIVE_COUNT=%q != package.go allTargets count (%d)", rel, i+1, rawVal, want))
		}
	}
	if found == 0 {
		errs = append(errs, fmt.Errorf("parity(%s): missing EXPECTED_ARCHIVE_COUNT assertion matching package.go allTargets (%d)", rel, want))
	}
	return errors.Join(errs...)
}

func extractExpectedArchiveCountVal(trimmed string) (string, bool) {
	if rest, ok := strings.CutPrefix(trimmed, "EXPECTED_ARCHIVE_COUNT="); ok {
		return strings.Trim(stripYAMLComment(rest), `"'`), true
	}
	if rest, ok := strings.CutPrefix(trimmed, "EXPECTED_ARCHIVE_COUNT:"); ok {
		return strings.Trim(stripYAMLComment(rest), `"'`), true
	}
	return "", false
}

func parsePackageAllTargetsCount(filePath string) (int, error) {
	file, err := parser.ParseFile(token.NewFileSet(), filePath, nil, 0)
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", filepath.Base(filePath), err)
	}
	var count int
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		gd, ok := n.(*ast.GenDecl)
		if found || !ok || gd.Tok != token.VAR {
			return !found
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, ident := range vs.Names {
				if ident.Name == "allTargets" && i < len(vs.Values) {
					if cl, ok := vs.Values[i].(*ast.CompositeLit); ok {
						count = len(cl.Elts)
						found = true
						return false
					}
				}
			}
		}
		return true
	})
	if !found || count <= 0 {
		return 0, fmt.Errorf("non-empty var allTargets slice literal not found in %s", filepath.Base(filePath))
	}
	return count, nil
}

func checkCIWorkflowEnvGuards(rel string, lines []string) []error {
	var errs []error
	envIndent := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if envIndent >= 0 && indent <= envIndent {
			envIndent = -1
		}
		if rest, ok := strings.CutPrefix(trimmed, "env:"); ok && indent <= 4 {
			inline := stripYAMLComment(rest)
			if inline == "" {
				envIndent = indent
			} else if strings.Contains(strings.ToUpper(inline), "GOWORK") && strings.Contains(strings.ToLower(inline), "off") {
				errs = append(errs, fmt.Errorf("parity(%s:%d): workflow/job-level GOWORK: off is forbidden", rel, i+1))
			}
			continue
		}
		if envIndent >= 0 && isYAMLGoworkOffEntry(trimmed) {
			errs = append(errs, fmt.Errorf("parity(%s:%d): workflow/job-level GOWORK: off is forbidden (only step-level GOWORK: off on non-verify.go tools is allowed)", rel, i+1))
		}
	}
	return errs
}

func isYAMLGoworkOffEntry(trimmed string) bool {
	key, val, ok := strings.Cut(trimmed, ":")
	if !ok || strings.TrimSpace(key) != "GOWORK" {
		return false
	}
	clean := strings.Trim(stripYAMLComment(val), `"'`)
	return strings.EqualFold(clean, "off")
}

func stripYAMLComment(s string) string {
	if before, _, ok := strings.Cut(s, " #"); ok {
		s = before
	}
	return strings.TrimSpace(s)
}

func isInlineGoworkOff(tok string) bool {
	k, v, ok := strings.Cut(strings.Trim(tok, `"'`), "=")
	return ok && k == "GOWORK" && strings.EqualFold(strings.Trim(v, `"'`), "off")
}

func unwrapCIWorkflowCommand(line string) string {
	s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- "))
	if rest, ok := strings.CutPrefix(s, "run:"); ok {
		s = strings.TrimSpace(rest)
	}
	if len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		s = s[1 : len(s)-1]
	}
	if idx := strings.Index(s, "$("); idx >= 0 && strings.Contains(s[idx+2:], "scripts/ci/verify.go") {
		s = strings.TrimSpace(s[idx+2:])
		s = strings.TrimSuffix(s, `)"`)
		s = strings.TrimSuffix(s, `)'`)
		s = strings.TrimSuffix(s, ")")
	}
	return s
}

func splitShellCommandSegments(line string) [][]string {
	var segs [][]string
	var cur []string
	var tok strings.Builder
	flushTok := func() {
		if tok.Len() > 0 {
			cur = append(cur, tok.String())
			tok.Reset()
		}
	}
	flushSeg := func() {
		flushTok()
		if len(cur) > 0 {
			segs = append(segs, cur)
			cur = nil
		}
	}
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if ch == '\'' || ch == '"' {
			i = scanShellQuoted(line, i, ch, &tok)
			continue
		}
		if strings.HasPrefix(line[i:], "${{") {
			i = scanActionsExpr(line, i, &tok)
			continue
		}
		if ch == '#' && tok.Len() == 0 {
			break
		}
		if ch == ' ' || ch == '\t' {
			flushTok()
			continue
		}
		if step := shellSeparatorLen(line, i); step > 0 {
			i += step - 1
			flushSeg()
			continue
		}
		tok.WriteByte(ch)
	}
	flushSeg()
	return segs
}

func scanShellQuoted(line string, start int, quote byte, tok *strings.Builder) int {
	tok.WriteByte(quote)
	for i := start + 1; i < len(line); i++ {
		ch := line[i]
		tok.WriteByte(ch)
		if ch == '\\' && quote == '"' && i+1 < len(line) {
			i++
			tok.WriteByte(line[i])
		} else if ch == quote {
			return i
		}
	}
	return len(line) - 1
}

func scanActionsExpr(line string, start int, tok *strings.Builder) int {
	tok.WriteString("${{")
	for i := start + 3; i < len(line); i++ {
		tok.WriteByte(line[i])
		if line[i] == '}' && i+1 < len(line) && line[i+1] == '}' {
			tok.WriteByte(line[i+1])
			return i + 1
		}
	}
	return len(line) - 1
}

func shellSeparatorLen(line string, i int) int {
	switch line[i] {
	case ';':
		return 1
	case '|':
		if i+1 < len(line) && line[i+1] == '|' {
			return 2
		}
		return 1
	case '&':
		if i+1 < len(line) && line[i+1] == '&' {
			return 2
		}
	}
	return 0
}

func validateSelectorToken(loc, name, val string, stageSet, layerSet, profileSet, seenStages map[string]bool) []error {
	switch name {
	case "stage":
		if !stageSet[val] {
			return []error{fmt.Errorf("parity(%s): unknown verify.go --stage=%q", loc, val)}
		}
		if seenStages != nil {
			seenStages[val] = true
		}
	case "layer":
		if len(layerSet) > 0 && !layerSet[val] {
			return []error{fmt.Errorf("parity(%s): unknown verify.go --layer=%q", loc, val)}
		}
	case "profile":
		if len(profileSet) > 0 && !profileSet[val] {
			return []error{fmt.Errorf("parity(%s): unknown verify.go --profile=%q", loc, val)}
		}
	}
	return nil
}

func parseFlagToken(tok string) (name, val string, hasEq bool) {
	trimmed := strings.TrimPrefix(tok, "--")
	if trimmed == tok {
		trimmed = strings.TrimPrefix(tok, "-")
	}
	if trimmed == "" || strings.HasPrefix(trimmed, "-") {
		return "", "", false
	}
	return strings.Cut(trimmed, "=")
}

func checkBinarySizeCeilingParity(repoRoot string) error {
	pkgBytes, err := parseConstIntExpr(filepath.Join(repoRoot, "scripts", "release", "package.go"), "maxReleaseBinaryBytes")
	if err != nil {
		return fmt.Errorf("parity(binary-ceiling): %w", err)
	}
	e2eMiB, err := parseConstFloatExpr(filepath.Join(repoRoot, "cmd", "kakera", "process_e2e_test.go"), "maxBinarySizeMiB")
	if err != nil {
		return fmt.Errorf("parity(binary-ceiling): %w", err)
	}
	if pkgBytes <= 0 || e2eMiB <= 0 {
		return fmt.Errorf("parity(binary-ceiling): ceilings must be positive (package.go=%d bytes, process_e2e_test.go=%.2f MiB)", pkgBytes, e2eMiB)
	}
	e2eBytes := int64(math.Round(e2eMiB * float64(1<<20)))
	if pkgBytes != e2eBytes {
		return fmt.Errorf("parity(binary-ceiling): maxReleaseBinaryBytes (%d) != maxBinarySizeMiB (%.2f MiB = %d)", pkgBytes, e2eMiB, e2eBytes)
	}
	return nil
}

func parseConstIntExpr(filePath, constName string) (int64, error) {
	expr, err := findConstExpr(filePath, constName)
	if err != nil {
		return 0, err
	}
	return evalConstInt(expr)
}

func parseConstFloatExpr(filePath, constName string) (float64, error) {
	expr, err := findConstExpr(filePath, constName)
	if err != nil {
		return 0, err
	}
	lit, ok := expr.(*ast.BasicLit)
	if !ok || (lit.Kind != token.FLOAT && lit.Kind != token.INT) {
		return 0, fmt.Errorf("const %s in %s is not a numeric literal", constName, filepath.Base(filePath))
	}
	return strconv.ParseFloat(lit.Value, 64)
}

func findConstExpr(filePath, constName string) (ast.Expr, error) {
	file, err := parser.ParseFile(token.NewFileSet(), filePath, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", filepath.Base(filePath), err)
	}
	var found ast.Expr
	ast.Inspect(file, func(n ast.Node) bool {
		gd, ok := n.(*ast.GenDecl)
		if found != nil || !ok || gd.Tok != token.CONST {
			return found == nil
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, ident := range vs.Names {
				if ident.Name == constName && i < len(vs.Values) {
					found = vs.Values[i]
					return false
				}
			}
		}
		return true
	})
	if found == nil {
		return nil, fmt.Errorf("const %s not found in %s", constName, filepath.Base(filePath))
	}
	return found, nil
}

func evalConstInt(expr ast.Expr) (int64, error) {
	switch e := expr.(type) {
	case *ast.ParenExpr:
		return evalConstInt(e.X)
	case *ast.BasicLit:
		if e.Kind != token.INT {
			return 0, fmt.Errorf("expected int literal, got %s", e.Value)
		}
		return strconv.ParseInt(e.Value, 0, 64)
	case *ast.BinaryExpr:
		lhs, err := evalConstInt(e.X)
		if err != nil {
			return 0, err
		}
		rhs, err := evalConstInt(e.Y)
		if err != nil {
			return 0, err
		}
		if e.Op == token.SHL && rhs >= 0 && rhs < 63 {
			return lhs << uint(rhs), nil
		}
		if e.Op == token.MUL {
			return lhs * rhs, nil
		}
		return 0, fmt.Errorf("unsupported binary op %s (rhs=%d)", e.Op, rhs)
	default:
		return 0, fmt.Errorf("unsupported const expression %T", expr)
	}
}

func toSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, item := range items {
		out[item] = true
	}
	return out
}
