package verifykit

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"
)

type LeanCheckResult struct {
	Skipped, Warned bool
	Message         string
	Files           []string
	RawOutput       string
}

type LeanRunner func(leanBin, filePath string) (string, error)

func DefaultLeanRunner(leanBin, filePath string) (string, error) {
	out, err := exec.Command(leanBin, filePath).CombinedOutput()
	return string(out), err
}

func FindLeanBinary(lookPath func(string) (string, error), homeDir func() (string, error)) string {
	if p, err := lookPath("lean"); err == nil && strings.TrimSpace(p) != "" {
		return p
	}
	if home, err := homeDir(); err == nil && strings.TrimSpace(home) != "" {
		name := "lean"
		if runtime.GOOS == "windows" {
			name = "lean.exe"
		}
		cand := filepath.Join(home, ".elan", "bin", name)
		if info, statErr := os.Stat(cand); statErr == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}

// CheckLeanSpecs audits specs/lean/*.lean for README sync, zero sorry/custom axioms,
// mandatory #print axioms, and clean Lean 4 compilation with standard axioms only.
func CheckLeanSpecs(repoRoot string, requireLean bool, lookPath func(string) (string, error), homeDir func() (string, error), runLean LeanRunner) (LeanCheckResult, error) {
	leanDir := filepath.Join(repoRoot, "specs", "lean")
	files, err := listLeanFiles(leanDir)
	if err != nil || len(files) == 0 {
		if err != nil {
			return LeanCheckResult{}, err
		}
		return LeanCheckResult{Skipped: true, Message: "specs/lean has no .lean files yet"}, nil
	}
	if err := checkLeanReadmeSync(leanDir, files); err != nil {
		return LeanCheckResult{Files: files}, err
	}
	for _, name := range files {
		raw, err := os.ReadFile(filepath.Join(leanDir, name))
		if err != nil {
			return LeanCheckResult{Files: files}, fmt.Errorf("read specs/lean/%s: %w", name, err)
		}
		if err := AuditLeanSource(name, string(raw)); err != nil {
			return LeanCheckResult{Files: files}, err
		}
	}
	leanBin := FindLeanBinary(lookPath, homeDir)
	if leanBin == "" {
		if requireLean {
			return LeanCheckResult{Files: files}, errors.New("lean binary not found (--require-lean is set)")
		}
		return LeanCheckResult{Skipped: true, Warned: true, Message: "lean binary not found on PATH or ~/.elan/bin (pass --require-lean to fail)", Files: files}, nil
	}
	if runLean == nil {
		runLean = DefaultLeanRunner
	}
	return runLeanFiles(leanDir, leanBin, files, runLean)
}

func runLeanFiles(leanDir, leanBin string, files []string, runLean LeanRunner) (LeanCheckResult, error) {
	var combined strings.Builder
	for _, name := range files {
		out, runErr := runLean(leanBin, filepath.Join(leanDir, name))
		fmt.Fprintf(&combined, "=== lean specs/lean/%s ===\n%s\n", name, strings.TrimSpace(out))
		if runErr != nil {
			return LeanCheckResult{Files: files, RawOutput: combined.String()}, fmt.Errorf("lean specs/lean/%s failed: %w\n%s", name, runErr, strings.TrimSpace(out))
		}
		if err := ValidateLeanAxiomOutput(name, out); err != nil {
			return LeanCheckResult{Files: files, RawOutput: combined.String()}, err
		}
	}
	return LeanCheckResult{Files: files, RawOutput: combined.String()}, nil
}

func listLeanFiles(leanDir string) ([]string, error) {
	entries, err := os.ReadDir(leanDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read specs/lean: %w", err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".lean") {
			files = append(files, e.Name())
		}
	}
	slices.Sort(files)
	return files, nil
}

func checkLeanReadmeSync(leanDir string, diskFiles []string) error {
	raw, err := os.ReadFile(filepath.Join(leanDir, "README.md"))
	if err != nil {
		return fmt.Errorf("specs/lean/README.md required when .lean specs exist: %w", err)
	}
	mentioned := extractMentionedLeanFiles(string(raw))
	var errs []error
	for _, f := range diskFiles {
		if !slices.Contains(mentioned, f) {
			errs = append(errs, fmt.Errorf("specs/lean/README.md is missing entry for %s", f))
		}
	}
	for _, m := range mentioned {
		if !slices.Contains(diskFiles, m) {
			errs = append(errs, fmt.Errorf("specs/lean/README.md references missing spec %s", m))
		}
	}
	return errors.Join(errs...)
}

func extractMentionedLeanFiles(readme string) []string {
	var found []string
	for i := 0; i < len(readme); {
		idx := strings.Index(readme[i:], ".lean")
		if idx < 0 {
			break
		}
		end, after := i+idx, i+idx+len(".lean")
		start := end
		for start > 0 && isLeanFileStemChar(readme[start-1]) {
			start--
		}
		if start < end && (after >= len(readme) || !isLeanFileStemChar(readme[after])) {
			if name := readme[start:after]; !slices.Contains(found, name) {
				found = append(found, name)
			}
		}
		i = after
	}
	slices.Sort(found)
	return found
}

func isLeanFileStemChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func AuditLeanSource(fileName, src string) error {
	tokens := tokenizeLean(StripLeanCommentsAndStrings(src))
	hasPrintAxioms := false
	for i, tok := range tokens {
		switch tok {
		case "sorry", "sorryAx":
			return fmt.Errorf("specs/lean/%s contains forbidden token %q", fileName, tok)
		case "axiom":
			return fmt.Errorf("specs/lean/%s contains forbidden custom axiom declaration", fileName)
		case "#print":
			if i+1 < len(tokens) && tokens[i+1] == "axioms" {
				hasPrintAxioms = true
			}
		}
	}
	if !hasPrintAxioms {
		return fmt.Errorf("specs/lean/%s must contain at least one '#print axioms' directive", fileName)
	}
	return nil
}

func StripLeanCommentsAndStrings(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	for i := 0; i < len(src); i++ {
		if src[i] == '-' && i+1 < len(src) && src[i+1] == '-' {
			for i+1 < len(src) && src[i+1] != '\n' {
				i++
			}
			continue
		}
		if src[i] == '/' && i+1 < len(src) && src[i+1] == '-' {
			i = skipLeanBlockComment(src, i+2, &b)
			b.WriteByte(' ')
			continue
		}
		if src[i] == '\'' {
			if end, ok := matchLeanCharLiteral(src, i); ok {
				i = end
				b.WriteByte(' ')
				continue
			}
		}
		if src[i] == '"' {
			i = skipLeanString(src, i+1)
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(src[i])
	}
	return b.String()
}

func matchLeanCharLiteral(src string, i int) (int, bool) {
	if (i > 0 && isLeanWordChar(src[i-1])) || i+1 >= len(src) {
		return 0, false
	}
	if src[i+1] == '\\' {
		if i+2 >= len(src) || src[i+2] == '\n' {
			return 0, false
		}
		if i+3 < len(src) && src[i+3] == '\'' {
			return i + 3, true
		}
		if src[i+2] == 'x' && i+5 < len(src) && src[i+5] == '\'' {
			return i + 5, true
		}
		if src[i+2] == 'u' && i+7 < len(src) && src[i+7] == '\'' {
			return i + 7, true
		}
		return 0, false
	}
	r, size := utf8.DecodeRuneInString(src[i+1:])
	if r == utf8.RuneError || r == '\'' || r == '\n' || r == '\r' {
		return 0, false
	}
	if i+1+size < len(src) && src[i+1+size] == '\'' {
		return i + 1 + size, true
	}
	return 0, false
}

func skipLeanBlockComment(src string, i int, b *strings.Builder) int {
	for depth := 1; i < len(src) && depth > 0; i++ {
		if src[i] == '/' && i+1 < len(src) && src[i+1] == '-' {
			depth++
			i++
		} else if src[i] == '-' && i+1 < len(src) && src[i+1] == '/' {
			depth--
			i++
		} else if src[i] == '\n' {
			b.WriteByte('\n')
		}
	}
	return i - 1
}

func skipLeanString(src string, i int) int {
	for ; i < len(src); i++ {
		if src[i] == '\\' && i+1 < len(src) {
			i++
		} else if src[i] == '"' {
			return i
		}
	}
	return len(src) - 1
}

func tokenizeLean(src string) []string {
	var toks []string
	for i := 0; i < len(src); {
		if (src[i] == '#' && i+1 < len(src) && isLeanWordChar(src[i+1])) || isLeanWordChar(src[i]) {
			start := i
			for i++; i < len(src) && isLeanWordChar(src[i]); i++ {
			}
			toks = append(toks, src[start:i])
			continue
		}
		i++
	}
	return toks
}

func isLeanWordChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '\''
}

func ValidateLeanAxiomOutput(fileName, out string) error {
	found := false
	listState := 0 // 0=idle, 1=awaiting '[', 2=accumulating until ']'
	var listBuf strings.Builder
	for raw := range strings.SplitSeq(out, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if strings.Contains(line, "sorryAx") || strings.Contains(line, "uses `sorry`") || strings.Contains(line, "uses 'sorry'") {
			return fmt.Errorf("specs/lean/%s uses sorry/sorryAx: %s", fileName, line)
		}
		if listState != 0 {
			nextState, err := consumeLeanAxiomContinuation(fileName, listState, line, &listBuf)
			if err != nil {
				return err
			}
			listState = nextState
			continue
		}
		if strings.Contains(line, "does not depend on any axioms") {
			found = true
			continue
		}
		if _, after, ok := strings.Cut(line, "depends on axioms:"); ok {
			found = true
			nextState, err := startLeanAxiomList(fileName, strings.TrimSpace(after), &listBuf)
			if err != nil {
				return err
			}
			listState = nextState
		}
	}
	if listState != 0 {
		return fmt.Errorf("specs/lean/%s has unclosed '#print axioms' list", fileName)
	}
	if !found {
		return fmt.Errorf("specs/lean/%s produced no '#print axioms' output", fileName)
	}
	return nil
}

func startLeanAxiomList(fileName, after string, buf *strings.Builder) (int, error) {
	buf.Reset()
	if after == "" {
		return 1, nil
	}
	return consumeLeanAxiomContinuation(fileName, 1, after, buf)
}

func consumeLeanAxiomContinuation(fileName string, state int, line string, buf *strings.Builder) (int, error) {
	chunk := line
	if state == 1 {
		rest, ok := strings.CutPrefix(chunk, "[")
		if !ok {
			return 0, fmt.Errorf("specs/lean/%s malformed '#print axioms' list: %q", fileName, line)
		}
		chunk = rest
	}
	if before, after, closed := strings.Cut(chunk, "]"); closed {
		if strings.Contains(before, "[") || strings.TrimSpace(after) != "" {
			return 0, fmt.Errorf("specs/lean/%s malformed '#print axioms' list: %q", fileName, line)
		}
		buf.WriteString(before)
		err := validateAxiomItems(fileName, buf.String())
		buf.Reset()
		return 0, err
	}
	if strings.Contains(chunk, "[") {
		return 0, fmt.Errorf("specs/lean/%s has unclosed '#print axioms' list before %q", fileName, line)
	}
	buf.WriteString(chunk)
	buf.WriteByte(' ')
	return 2, nil
}

func validateAxiomItems(fileName, content string) error {
	count := 0
	for item := range strings.SplitSeq(content, ",") {
		ax := strings.TrimSpace(item)
		if ax == "" {
			continue
		}
		count++
		if !slices.Contains([]string{"propext", "Classical.choice", "Quot.sound"}, ax) {
			return fmt.Errorf("specs/lean/%s depends on non-standard axiom %q", fileName, ax)
		}
	}
	if count == 0 {
		return fmt.Errorf("specs/lean/%s produced empty '#print axioms' list", fileName)
	}
	return nil
}

type ListedTarget struct {
	Pkg  string
	Name string
}

func ParseListedTargets(output, prefix string) []ListedTarget {
	var out []ListedTarget
	var pending []string
	for raw := range strings.SplitSeq(output, "\n") {
		line := strings.TrimSpace(strings.TrimSuffix(raw, "\r"))
		if strings.HasPrefix(line, prefix) && !strings.ContainsAny(line, " \t") {
			pending = append(pending, line)
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "ok" {
			for _, name := range pending {
				out = append(out, ListedTarget{Pkg: fields[1], Name: name})
			}
			pending = nil
		} else if len(fields) >= 1 && fields[0] == "?" {
			pending = nil
		}
	}
	return out
}
