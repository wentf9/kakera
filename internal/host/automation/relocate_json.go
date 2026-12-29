package automation

import (
	"bytes"
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
)

type jsonPathStepKind uint8

const (
	jsonPathStepField jsonPathStepKind = iota
	jsonPathStepIndexOrField
	jsonPathStepArrayFanout
	jsonPathStepWildcard
)

type jsonPathStep struct {
	kind  jsonPathStepKind
	key   string
	index int
}

type compiledJSONPath struct {
	raw   string
	steps []jsonPathStep
}

func compileJSONPath(expr string) (compiledJSONPath, error) {
	if expr == "" || expr == "." {
		return compiledJSONPath{raw: expr}, nil
	}
	if hasASCIIControlChar(expr) {
		return compiledJSONPath{}, fmt.Errorf("%w: json path contains control characters", ErrInvalidArgument)
	}
	parts := strings.Split(expr, ".")
	steps := make([]jsonPathStep, 0, len(parts))
	for _, seg := range parts {
		if seg == "" {
			return compiledJSONPath{}, fmt.Errorf("%w: invalid empty segment in json path %q", ErrInvalidArgument, redact.Text(expr))
		}
		if seg == "*" {
			steps = append(steps, jsonPathStep{kind: jsonPathStepWildcard})
			continue
		}
		fanouts := 0
		base := seg
		for strings.HasSuffix(base, "[]") {
			fanouts++
			base = base[:len(base)-2]
		}
		if strings.ContainsAny(base, "[]") {
			return compiledJSONPath{}, fmt.Errorf("%w: unsupported bracket syntax in json path %q", ErrInvalidArgument, redact.Text(expr))
		}
		if base != "" {
			if idx, ok := parseNonNegDecimal(base); ok {
				steps = append(steps, jsonPathStep{kind: jsonPathStepIndexOrField, key: base, index: idx})
			} else {
				steps = append(steps, jsonPathStep{kind: jsonPathStepField, key: base})
			}
		} else if fanouts == 0 {
			return compiledJSONPath{}, fmt.Errorf("%w: invalid segment in json path %q", ErrInvalidArgument, redact.Text(expr))
		}
		for range fanouts {
			steps = append(steps, jsonPathStep{kind: jsonPathStepArrayFanout})
		}
	}
	return compiledJSONPath{raw: expr, steps: steps}, nil
}

// EvalJSONPath evaluates a lightweight JSON path expression ("", ".", "a.b.c", "a.0.b", "a[].b", "a.*.b").
func EvalJSONPath(root any, expr string) []any {
	cp, err := compileJSONPath(expr)
	if err != nil {
		return nil
	}
	return evalCompiledJSONPath(root, cp)
}

func evalCompiledJSONPath(root any, cp compiledJSONPath) []any {
	cur := []any{root}
	for _, st := range cp.steps {
		if len(cur) == 0 {
			return nil
		}
		next := make([]any, 0, len(cur))
		for _, node := range cur {
			next = applyJSONPathStep(next, node, st)
		}
		cur = next
	}
	return cur
}

func applyJSONPathStep(dst []any, node any, st jsonPathStep) []any {
	switch st.kind {
	case jsonPathStepField:
		if m, ok := node.(map[string]any); ok {
			if v, exists := m[st.key]; exists {
				dst = append(dst, v)
			}
		}
	case jsonPathStepIndexOrField:
		switch c := node.(type) {
		case []any:
			if st.index >= 0 && st.index < len(c) {
				dst = append(dst, c[st.index])
			}
		case map[string]any:
			if v, exists := c[st.key]; exists {
				dst = append(dst, v)
			}
		}
	case jsonPathStepArrayFanout:
		if arr, ok := node.([]any); ok {
			dst = append(dst, arr...)
		}
	case jsonPathStepWildcard:
		switch c := node.(type) {
		case []any:
			dst = append(dst, c...)
		case map[string]any:
			keys := make([]string, 0, len(c))
			for k := range c {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, k := range keys {
				dst = append(dst, c[k])
			}
		}
	}
	return dst
}

type compiledJSONRequire struct {
	path     compiledJSONPath
	expected any
}

type compiledJSONExtractEntry struct {
	path            compiledJSONPath
	re              *regexp.Regexp
	template        string
	subpathTemplate string
	emitBaseAlso    bool
}

// CompiledJSONExtractSpec is a precompiled declarative JSON/NDJSON candidate extractor.
type CompiledJSONExtractSpec struct {
	hasOKCheck     bool
	okPath         compiledJSONPath
	okEquals       any
	itemsPath      compiledJSONPath
	skipIfNonEmpty []compiledJSONPath
	requireEquals  []compiledJSONRequire
	ignoreCase     bool
	extract        []compiledJSONExtractEntry
}

// CompileJSONExtractSpec validates and compiles a RelocateJSONExtractSpec.
func CompileJSONExtractSpec(spec RelocateJSONExtractSpec) (*CompiledJSONExtractSpec, error) {
	if len(spec.Extract) == 0 {
		return nil, fmt.Errorf("%w: extract_spec requires at least one extract entry", ErrInvalidArgument)
	}
	out := &CompiledJSONExtractSpec{ignoreCase: spec.IgnoreCase}
	if spec.OKPath != "" {
		okp, err := compileJSONPath(spec.OKPath)
		if err != nil {
			return nil, fmt.Errorf("ok_path: %w", err)
		}
		if !isSupportedJSONScalar(spec.OKEquals) {
			return nil, fmt.Errorf("%w: ok_equals must be a JSON scalar when ok_path is set", ErrInvalidArgument)
		}
		out.hasOKCheck, out.okPath, out.okEquals = true, okp, spec.OKEquals
	} else if spec.OKEquals != nil {
		return nil, fmt.Errorf("%w: ok_equals requires ok_path", ErrInvalidArgument)
	}
	itemsPath, err := compileJSONPath(spec.ItemsPath)
	if err != nil {
		return nil, fmt.Errorf("items_path: %w", err)
	}
	out.itemsPath = itemsPath
	for _, sp := range spec.SkipIfNonEmpty {
		if sp == "" {
			return nil, fmt.Errorf("%w: skip_if_non_empty entry must not be empty", ErrInvalidArgument)
		}
		cp, serr := compileJSONPath(sp)
		if serr != nil {
			return nil, fmt.Errorf("skip_if_non_empty: %w", serr)
		}
		out.skipIfNonEmpty = append(out.skipIfNonEmpty, cp)
	}
	reqKeys := make([]string, 0, len(spec.RequireEquals))
	for k := range spec.RequireEquals {
		reqKeys = append(reqKeys, k)
	}
	slices.Sort(reqKeys)
	for _, k := range reqKeys {
		cp, rerr := compileJSONPath(k)
		if rerr != nil {
			return nil, fmt.Errorf("require_equals[%q]: %w", redact.Text(k), rerr)
		}
		exp := spec.RequireEquals[k]
		if !isSupportedJSONScalar(exp) {
			return nil, fmt.Errorf("%w: require_equals[%q] must be a JSON scalar", ErrInvalidArgument, redact.Text(k))
		}
		out.requireEquals = append(out.requireEquals, compiledJSONRequire{path: cp, expected: exp})
	}
	for i, e := range spec.Extract {
		ce, cerr := compileJSONExtractEntry(e)
		if cerr != nil {
			return nil, fmt.Errorf("extract[%d]: %w", i, cerr)
		}
		out.extract = append(out.extract, ce)
	}
	return out, nil
}

func compileJSONExtractEntry(e RelocateJSONExtractEntry) (compiledJSONExtractEntry, error) {
	cp, err := compileJSONPath(e.Path)
	if err != nil {
		return compiledJSONExtractEntry{}, err
	}
	out := compiledJSONExtractEntry{path: cp, template: e.Template, subpathTemplate: e.SubpathTemplate, emitBaseAlso: e.EmitBaseAlso}
	if e.Regex == "" {
		if e.Template != "" || e.SubpathTemplate != "" || e.EmitBaseAlso {
			return compiledJSONExtractEntry{}, fmt.Errorf("%w: template/subpath_template/emit_base_also require regex", ErrInvalidArgument)
		}
		return out, nil
	}
	re, err := compileBoundedRelocateRegex(e.Regex)
	if err != nil {
		return compiledJSONExtractEntry{}, err
	}
	out.re = re
	if out.template == "" {
		if re.NumSubexp() >= 1 {
			out.template = "${1}"
		} else {
			out.template = "${0}"
		}
	}
	return out, nil
}

// DecodeRelocateJSON decodes a single JSON document or bounded NDJSON stream.
func DecodeRelocateJSON(data []byte, format RelocateFileFormat, maxLines int) ([]any, []string, error) {
	switch format {
	case RelocateFileFormatJSON:
		var doc any
		if err := jsonv2.Unmarshal(data, &doc); err != nil {
			return nil, nil, fmt.Errorf("%w: invalid json: %w", ErrInvalidArgument, err)
		}
		return []any{doc}, nil, nil
	case RelocateFileFormatNDJSON:
		docs, warnings, omitted := decodeRelocateNDJSONCore(data, maxLines)
		return docs, finalizeCappedWarnings(warnings, omitted), nil
	case RelocateFileFormatInvalid:
		return nil, nil, fmt.Errorf("%w: invalid json format", ErrInvalidArgument)
	default:
		return nil, nil, fmt.Errorf("%w: unsupported json format %v", ErrInvalidArgument, format)
	}
}

func decodeRelocateNDJSONCore(data []byte, maxLines int) ([]any, []string, int) {
	if maxLines <= 0 {
		maxLines = DefaultRelocateNDJSONMaxLines
	}
	ring := make([]any, 0, min(maxLines, 64))
	nextIdx, wrapped, omittedWarnings, lineNo := 0, false, 0, 0
	var warnings []string
	for len(data) > 0 {
		lineNo++
		var line []byte
		if idx := bytes.IndexByte(data, '\n'); idx >= 0 {
			line, data = data[:idx], data[idx+1:]
		} else {
			line, data = data, nil
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var doc any
		if err := jsonv2.Unmarshal(line, &doc); err != nil {
			warnings = appendCappedWarning(warnings, &omittedWarnings, fmt.Sprintf("line %d: invalid JSON", lineNo))
			continue
		}
		ring, nextIdx, wrapped = appendBoundedRing(ring, maxLines, nextIdx, wrapped, doc)
	}
	return linearizeRing(ring, nextIdx, wrapped), warnings, omittedWarnings
}

func appendBoundedRing(ring []any, limit, nextIdx int, wrapped bool, doc any) ([]any, int, bool) {
	if len(ring) < limit {
		return append(ring, doc), nextIdx, wrapped
	}
	ring[nextIdx] = doc
	return ring, (nextIdx + 1) % limit, true
}

func linearizeRing(ring []any, nextIdx int, wrapped bool) []any {
	if !wrapped {
		return ring
	}
	docs := make([]any, 0, len(ring))
	docs = append(docs, ring[nextIdx:]...)
	docs = append(docs, ring[:nextIdx]...)
	return docs
}

func appendCappedWarning(warnings []string, omitted *int, msg string) []string {
	if len(warnings) < MaxRelocateNDJSONWarnings {
		return append(warnings, msg)
	}
	*omitted++
	return warnings
}

func finalizeCappedWarnings(warnings []string, omitted int) []string {
	if omitted > 0 {
		return append(warnings, fmt.Sprintf("... (%d more warnings omitted)", omitted))
	}
	return warnings
}

// ExtractBytes decodes raw JSON or NDJSON payload and extracts ordered unique candidate strings.
func (s *CompiledJSONExtractSpec) ExtractBytes(
	data []byte,
	format RelocateFileFormat,
	maxLines int,
	vars RelocateTaskVars,
) ([]string, []string, error) {
	if s == nil {
		return nil, nil, fmt.Errorf("%w: nil extract spec", ErrInvalidArgument)
	}
	switch format {
	case RelocateFileFormatJSON:
		docs, _, err := DecodeRelocateJSON(data, format, maxLines)
		if err != nil {
			return nil, nil, err
		}
		out, err := s.Extract(docs[0], vars)
		return out, nil, err
	case RelocateFileFormatNDJSON:
		docs, warnings, omitted := decodeRelocateNDJSONCore(data, maxLines)
		seen := make(map[string]struct{})
		var out []string
		for i, doc := range docs {
			cands, cerr := s.Extract(doc, vars)
			if cerr != nil {
				warnings = appendCappedWarning(warnings, &omitted, fmt.Sprintf("record %d: %v", i+1, cerr))
				continue
			}
			for _, c := range cands {
				if _, dup := seen[c]; dup {
					continue
				}
				seen[c] = struct{}{}
				out = append(out, c)
			}
		}
		return out, finalizeCappedWarnings(warnings, omitted), nil
	case RelocateFileFormatInvalid:
		return nil, nil, fmt.Errorf("%w: invalid json format", ErrInvalidArgument)
	default:
		return nil, nil, fmt.Errorf("%w: unsupported json format %v", ErrInvalidArgument, format)
	}
}

// Extract evaluates the compiled spec against a decoded JSON value.
func (s *CompiledJSONExtractSpec) Extract(doc any, vars RelocateTaskVars) ([]string, error) {
	if s == nil {
		return nil, fmt.Errorf("%w: nil extract spec", ErrInvalidArgument)
	}
	if s.hasOKCheck {
		vals := evalCompiledJSONPath(doc, s.okPath)
		if len(vals) != 1 || !jsonScalarEqual(vals[0], s.okEquals, false) {
			return nil, fmt.Errorf("%w: ok_path %q check failed", ErrInvalidArgument, redact.Text(s.okPath.raw))
		}
	}
	items := normalizeExtractedItems(evalCompiledJSONPath(doc, s.itemsPath))
	seen := make(map[string]struct{})
	var out []string
	for _, item := range items {
		if s.shouldSkipItem(item) || !s.matchesRequirements(item, vars) {
			continue
		}
		for _, c := range s.extractFromItem(item) {
			if _, dup := seen[c]; dup {
				continue
			}
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	return out, nil
}

func normalizeExtractedItems(raw []any) []any {
	var out []any
	for _, v := range raw {
		if v == nil {
			continue
		}
		if arr, ok := v.([]any); ok {
			for _, elem := range arr {
				if elem != nil {
					out = append(out, elem)
				}
			}
			continue
		}
		out = append(out, v)
	}
	return out
}

func (s *CompiledJSONExtractSpec) shouldSkipItem(item any) bool {
	for _, sp := range s.skipIfNonEmpty {
		for _, v := range evalCompiledJSONPath(item, sp) {
			if isJSONNonEmpty(v) {
				return true
			}
		}
	}
	return false
}

func (s *CompiledJSONExtractSpec) matchesRequirements(item any, vars RelocateTaskVars) bool {
	for _, req := range s.requireEquals {
		exp := req.expected
		if str, ok := exp.(string); ok {
			expanded := ExpandRelocateTemplate(str, vars)
			if hasRelocateTaskPlaceholder(str) && expanded == "" {
				return false
			}
			exp = expanded
		}
		vals := evalCompiledJSONPath(item, req.path)
		matched := false
		for _, v := range vals {
			if jsonScalarEqual(v, exp, s.ignoreCase) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func (s *CompiledJSONExtractSpec) extractFromItem(item any) []string {
	var out []string
	for _, ex := range s.extract {
		for _, v := range evalCompiledJSONPath(item, ex.path) {
			str, ok := v.(string)
			if !ok || str == "" {
				continue
			}
			out = appendExtractedStrings(out, str, ex)
		}
	}
	return out
}

func appendExtractedStrings(dst []string, raw string, ex compiledJSONExtractEntry) []string {
	if ex.re == nil {
		if hasASCIIControlChar(raw) {
			return dst
		}
		return append(dst, raw)
	}
	loc := ex.re.FindStringSubmatchIndex(raw)
	if loc == nil {
		return dst
	}
	base := string(ex.re.ExpandString(nil, ex.template, raw, loc))
	if base == "" || hasASCIIControlChar(base) {
		return dst
	}
	if ex.subpathTemplate == "" {
		return append(dst, base)
	}
	sub := string(ex.re.ExpandString(nil, ex.subpathTemplate, raw, loc))
	if hasASCIIControlChar(sub) {
		return dst
	}
	joined := joinRelocateBaseSubpath(base, path.Clean("/"+sub))
	if ex.emitBaseAlso {
		dst = append(dst, base)
		if joined != base {
			dst = append(dst, joined)
		}
		return dst
	}
	return append(dst, joined)
}

func isSupportedJSONScalar(v any) bool {
	switch n := v.(type) {
	case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	case float32:
		return !math.IsNaN(float64(n)) && !math.IsInf(float64(n), 0)
	case float64:
		return !math.IsNaN(n) && !math.IsInf(n, 0)
	default:
		return false
	}
}

func jsonScalarEqual(actual, expected any, ignoreCase bool) bool {
	switch e := expected.(type) {
	case string:
		a, ok := actual.(string)
		if !ok {
			return false
		}
		if ignoreCase {
			return strings.EqualFold(a, e)
		}
		return a == e
	case bool:
		a, ok := actual.(bool)
		return ok && a == e
	default:
		af, aok := toJSONFloat64(actual)
		ef, eok := toJSONFloat64(expected)
		return aok && eok && af == ef
	}
}

func toJSONFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	case float32:
		f := float64(n)
		return f, !math.IsNaN(f) && !math.IsInf(f, 0)
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	default:
		return 0, false
	}
}

func isJSONNonEmpty(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(x) != ""
	case bool:
		return x
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	default:
		f, ok := toJSONFloat64(x)
		return ok && f != 0
	}
}

func parseNonNegDecimal(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := range len(s) {
		b := s[i]
		if b < '0' || b > '9' {
			return 0, false
		}
		d := int(b - '0')
		if n > (math.MaxInt-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

func compileBoundedRelocateRegex(expr string) (*regexp.Regexp, error) {
	if len(expr) == 0 || len(expr) > MaxRelocateRegexBytes {
		return nil, fmt.Errorf("%w: regex length must be in [1, %d]", ErrInvalidArgument, MaxRelocateRegexBytes)
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid regex: %w", ErrInvalidArgument, err)
	}
	return re, nil
}
