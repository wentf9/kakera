package automation

import (
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
)

// CompiledRelocateRule is the validated, precompiled runtime form of a RelocateRuleConfig.
type CompiledRelocateRule struct {
	ID          string
	Enabled     bool
	Flavor      pathalg.LocalPathFlavor
	Match       CompiledRelocateMatch
	SourceCheck RelocateSourceCheck
	VerifyMode  RelocateVerifyMode
	SettleDelay algebraic.Option[algebraic.Duration]
	Locators    []CompiledRelocateLocator
	AutoResume  bool
	Resume      bool
	DryRun      bool
}

type CompiledRelocateMatch struct {
	SourcePrefixes []string
	Protocols      []task.Protocol
	States         []RelocateMatchState
	Categories     []task.CategoryName
	Tags           []task.TagName
}

type CompiledRelocateLocator struct {
	ruleID             string
	Kind               RelocateLocatorKind
	FromPrefix         string
	ToPrefix           string
	MatchRegex         *regexp.Regexp
	Replace            string
	Dirs               []string
	Scope              RelocateHTTPScope
	Method             string
	URL                string
	Query              map[string]string
	QueryEnv           map[string]string
	HeaderEnv          map[string]string
	plainHeaders       map[string]string
	sensitiveHeaders   map[string]secret.Box
	envSecrets         map[string]secret.Box
	BodyJSON           any
	Timeout            algebraic.Option[algebraic.Duration]
	MaxResponseBytes   int64
	MaxRequestsPerPass int
	AllowRedirects     bool
	FilePath           string
	FileFormat         RelocateFileFormat
	MaxBytes           int64
	MaxLines           int
	ExtractSpec        *CompiledJSONExtractSpec
	PathMaps           []RelocatePathMap
	AllowedRoots       []string
	StripFileSuffixes  bool
	Roots              []string
	MaxDepth           int
	IgnoreDirs         []string
}

// ApplyHTTPHeaders applies configured plain, secret, and env-sourced headers to req.
// It fails closed if any configured header_env secret was not present in the environment.
func (l *CompiledRelocateLocator) ApplyHTTPHeaders(req *http.Request) error {
	if l == nil || req == nil {
		return fmt.Errorf("%w: nil locator or request", ErrInvalidArgument)
	}
	for k, v := range l.plainHeaders {
		req.Header.Set(k, v)
	}
	for k, box := range l.sensitiveHeaders {
		if val, ok := box.Reveal(); ok {
			req.Header.Set(k, val)
		}
	}
	for headerName, envName := range l.HeaderEnv {
		box, exists := l.envSecrets[envName]
		val, ok := box.Reveal()
		if !exists || !ok || val == "" {
			return fmt.Errorf("%w: required secret env %s is unset or invalid", ErrInvalidArgument, envName)
		}
		req.Header.Set(headerName, val)
	}
	return nil
}

// ResolveSecretQuery reveals configured query_env parameters for HTTP execution.
// It fails closed if any configured query_env secret was not present in the environment.
func (l *CompiledRelocateLocator) ResolveSecretQuery() (map[string]string, error) {
	if l == nil {
		return nil, fmt.Errorf("%w: nil locator", ErrInvalidArgument)
	}
	if len(l.QueryEnv) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(l.QueryEnv))
	for paramName, envName := range l.QueryEnv {
		box, exists := l.envSecrets[envName]
		val, ok := box.Reveal()
		if !exists || !ok || val == "" {
			return nil, fmt.Errorf("%w: required secret env %s is unset or invalid", ErrInvalidArgument, envName)
		}
		out[paramName] = val
	}
	return out, nil
}

// RedactedHeaders returns a safe diagnostic view of configured HTTP headers with secrets masked.
func (l *CompiledRelocateLocator) RedactedHeaders() map[string]string {
	if l == nil {
		return nil
	}
	out := make(map[string]string, len(l.plainHeaders)+len(l.sensitiveHeaders)+len(l.HeaderEnv))
	for k, v := range l.plainHeaders {
		out[k] = redact.HeaderValue(k, v)
	}
	for k := range l.sensitiveHeaders {
		out[k] = redact.Placeholder
	}
	for k := range l.HeaderEnv {
		out[k] = redact.Placeholder
	}
	return out
}

// CompileRelocateRule validates and compiles a RelocateRuleConfig for the target host flavor.
func CompileRelocateRule(rule RelocateRuleConfig, flavor pathalg.LocalPathFlavor, env ports.EnvPort) (*CompiledRelocateRule, error) {
	if !flavor.IsValid() {
		return nil, fmt.Errorf("%w: invalid path flavor", ErrInvalidArgument)
	}
	if err := ValidateRelocateRuleID(rule.ID); err != nil {
		return nil, err
	}
	match, err := compileRelocateMatch(rule.Match, flavor)
	if err != nil {
		return nil, fmt.Errorf("rule %q match: %w", rule.ID, err)
	}
	srcCheck := rule.SourceCheck
	if srcCheck == RelocateSourceCheckInvalid {
		srcCheck = RelocateSourceCheckAnyMissing
	} else if !srcCheck.IsValid() {
		return nil, fmt.Errorf("%w: rule %q invalid source_check", ErrInvalidArgument, rule.ID)
	}
	verifyMode := rule.VerifyMode
	if verifyMode == RelocateVerifyModeInvalid {
		verifyMode = RelocateVerifyModeAuto
	} else if !verifyMode.IsValid() {
		return nil, fmt.Errorf("%w: rule %q invalid verify_mode", ErrInvalidArgument, rule.ID)
	}
	var settle algebraic.Option[algebraic.Duration]
	if rule.SettleDelay != nil {
		d := rule.SettleDelay.Std()
		if d < 0 || d > MaxRelocateSettleDelay {
			return nil, fmt.Errorf("%w: rule %q settle_delay out of range [0, %s]", ErrInvalidArgument, rule.ID, MaxRelocateSettleDelay)
		}
		settle = algebraic.Some(*rule.SettleDelay)
	}
	if len(rule.Locators) == 0 || len(rule.Locators) > MaxRelocateLocatorsPerRule {
		return nil, fmt.Errorf("%w: rule %q requires 1..%d locators", ErrInvalidArgument, rule.ID, MaxRelocateLocatorsPerRule)
	}
	locators := make([]CompiledRelocateLocator, 0, len(rule.Locators))
	for i, loc := range rule.Locators {
		compiled, lerr := compileRelocateLocator(loc, flavor, env)
		if lerr != nil {
			return nil, fmt.Errorf("rule %q locator[%d]: %w", rule.ID, i, lerr)
		}
		compiled.ruleID = rule.ID
		locators = append(locators, compiled)
	}
	return &CompiledRelocateRule{
		ID:          rule.ID,
		Enabled:     boolOrDefault(rule.Enabled, true),
		Flavor:      flavor,
		Match:       match,
		SourceCheck: srcCheck,
		VerifyMode:  verifyMode,
		SettleDelay: settle,
		Locators:    locators,
		AutoResume:  boolOrDefault(rule.Action.AutoResume, true),
		Resume:      boolOrDefault(rule.Action.Resume, true),
		DryRun:      rule.Action.DryRun,
	}, nil
}

func compileRelocateMatch(m RelocateMatchConfig, flavor pathalg.LocalPathFlavor) (CompiledRelocateMatch, error) {
	if len(m.SourcePrefixes) == 0 && len(m.Categories) == 0 && len(m.Tags) == 0 {
		return CompiledRelocateMatch{}, fmt.Errorf("%w: at least one of source_prefixes, categories, or tags is required", ErrInvalidArgument)
	}
	prefixes, err := parseRelocateLocalDirs(m.SourcePrefixes, flavor)
	if err != nil {
		return CompiledRelocateMatch{}, err
	}
	protocols := slices.Clone(m.Protocols)
	if len(protocols) == 0 {
		protocols = []task.Protocol{task.ProtocolBitTorrent}
	}
	for _, p := range protocols {
		if !p.IsValid() {
			return CompiledRelocateMatch{}, fmt.Errorf("%w: invalid protocol %v", ErrInvalidArgument, p)
		}
	}
	states := slices.Clone(m.States)
	if len(states) == 0 {
		states = []RelocateMatchState{RelocateMatchStateSeeding, RelocateMatchStateErrorNotFound}
	}
	for _, s := range states {
		if !s.IsValid() {
			return CompiledRelocateMatch{}, fmt.Errorf("%w: invalid match state %v", ErrInvalidArgument, s)
		}
	}
	cats := make([]task.CategoryName, 0, len(m.Categories))
	for _, c := range m.Categories {
		parsed, cerr := task.ParseCategoryName(c)
		if cerr != nil {
			return CompiledRelocateMatch{}, fmt.Errorf("%w: %w", ErrInvalidArgument, cerr)
		}
		cats = append(cats, parsed)
	}
	tags := make([]task.TagName, 0, len(m.Tags))
	for _, t := range m.Tags {
		parsed, terr := task.ParseTagName(t)
		if terr != nil {
			return CompiledRelocateMatch{}, fmt.Errorf("%w: %w", ErrInvalidArgument, terr)
		}
		tags = append(tags, parsed)
	}
	return CompiledRelocateMatch{SourcePrefixes: prefixes, Protocols: protocols, States: states, Categories: cats, Tags: tags}, nil
}

func compileRelocateLocator(loc RelocateLocatorConfig, flavor pathalg.LocalPathFlavor, env ports.EnvPort) (CompiledRelocateLocator, error) {
	switch loc.Type {
	case RelocateLocatorPathRewrite:
		return compilePathRewriteLocator(loc, flavor)
	case RelocateLocatorHTTPJSON:
		return compileHTTPJSONLocator(loc, flavor, env)
	case RelocateLocatorFileJSON:
		return compileFileJSONLocator(loc, flavor)
	case RelocateLocatorLocalScan:
		return compileLocalScanLocator(loc, flavor)
	case RelocateLocatorHints:
		return CompiledRelocateLocator{}, fmt.Errorf("%w: locator type %q is reserved for push hints and cannot be configured in rules", ErrInvalidArgument, loc.Type)
	case RelocateLocatorKindInvalid:
		return CompiledRelocateLocator{}, fmt.Errorf("%w: locator type is required", ErrInvalidArgument)
	default:
		return CompiledRelocateLocator{}, fmt.Errorf("%w: unsupported locator type %v", ErrInvalidArgument, loc.Type)
	}
}

func compilePathRewriteLocator(loc RelocateLocatorConfig, flavor pathalg.LocalPathFlavor) (CompiledRelocateLocator, error) {
	out := CompiledRelocateLocator{Kind: RelocateLocatorPathRewrite, Replace: loc.Replace}
	if (loc.FromPrefix == "") != (loc.ToPrefix == "") {
		return out, fmt.Errorf("%w: from_prefix and to_prefix must be set together", ErrInvalidArgument)
	}
	if loc.FromPrefix != "" {
		fp, err := ParseRelocateLocalDir(loc.FromPrefix, flavor)
		if err != nil {
			return out, fmt.Errorf("from_prefix: %w", err)
		}
		tp, err := ParseRelocateLocalDir(loc.ToPrefix, flavor)
		if err != nil {
			return out, fmt.Errorf("to_prefix: %w", err)
		}
		out.FromPrefix = relocateLocalDirSlash(fp)
		out.ToPrefix = relocateLocalDirSlash(tp)
	}
	if loc.Replace != "" {
		if loc.MatchRegex == "" {
			return out, fmt.Errorf("%w: replace requires match_regex", ErrInvalidArgument)
		}
		if hasASCIIControlChar(loc.Replace) {
			return out, fmt.Errorf("%w: replace must not contain control characters", ErrInvalidArgument)
		}
	}
	if loc.MatchRegex != "" {
		re, err := compileBoundedRelocateRegex(loc.MatchRegex)
		if err != nil {
			return out, fmt.Errorf("match_regex: %w", err)
		}
		out.MatchRegex = re
	}
	for _, d := range loc.Dirs {
		if strings.TrimSpace(d) == "" || hasASCIIControlChar(d) {
			return out, fmt.Errorf("%w: dirs entry must be non-empty without control characters", ErrInvalidArgument)
		}
		out.Dirs = append(out.Dirs, d)
	}
	if out.FromPrefix == "" && out.MatchRegex == nil && len(out.Dirs) == 0 {
		return out, fmt.Errorf("%w: path_rewrite requires from_prefix/to_prefix, match_regex, or dirs", ErrInvalidArgument)
	}
	roots, err := parseRelocateLocalDirs(loc.AllowedRoots, flavor)
	if err != nil {
		return out, fmt.Errorf("allowed_roots: %w", err)
	}
	if len(roots) == 0 && out.ToPrefix != "" {
		roots = []string{out.ToPrefix}
	}
	if len(roots) == 0 {
		return out, fmt.Errorf("%w: allowed_roots is required", ErrInvalidArgument)
	}
	out.AllowedRoots = roots
	return out, nil
}

func compileHTTPJSONLocator(loc RelocateLocatorConfig, flavor pathalg.LocalPathFlavor, env ports.EnvPort) (CompiledRelocateLocator, error) {
	out := CompiledRelocateLocator{Kind: RelocateLocatorHTTPJSON, AllowRedirects: loc.AllowRedirects}
	out.Scope = loc.Scope
	if out.Scope == RelocateHTTPScopeInvalid {
		out.Scope = RelocateHTTPScopePass
	} else if !out.Scope.IsValid() {
		return out, fmt.Errorf("%w: invalid http scope", ErrInvalidArgument)
	}
	method := strings.ToUpper(strings.TrimSpace(loc.Method))
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodPost {
		return out, fmt.Errorf("%w: http method must be GET or POST", ErrInvalidArgument)
	}
	if method == http.MethodGet && loc.BodyJSON != nil {
		return out, fmt.Errorf("%w: body_json is only supported for POST requests", ErrInvalidArgument)
	}
	if loc.BodyJSON != nil {
		clonedBody, err := cloneRelocateJSONBody(loc.BodyJSON)
		if err != nil {
			return out, fmt.Errorf("body_json: %w", err)
		}
		out.BodyJSON = clonedBody
	}
	out.Method = method
	if err := validateRelocateHTTPURL(loc.URL); err != nil {
		return out, err
	}
	out.URL = loc.URL
	if err := compileHTTPLocatorParams(&out, loc, env); err != nil {
		return out, err
	}
	if out.Scope == RelocateHTTPScopePass {
		if err := validatePassScopeNoTaskPlaceholders(out.URL, out.Query, out.BodyJSON); err != nil {
			return out, err
		}
	}
	if err := compileExtractLocatorTail(&out, loc, flavor); err != nil {
		return out, err
	}
	return out, nil
}

func validatePassScopeNoTaskPlaceholders(rawURL string, query map[string]string, bodyJSON any) error {
	if hasRelocateTaskPlaceholder(rawURL) {
		return fmt.Errorf("%w: pass-scoped http_json url must not contain task placeholders", ErrInvalidArgument)
	}
	for _, v := range query {
		if hasRelocateTaskPlaceholder(v) {
			return fmt.Errorf("%w: pass-scoped http_json query must not contain task placeholders", ErrInvalidArgument)
		}
	}
	if bodyJSON != nil && jsonNodeHasTaskPlaceholder(bodyJSON, 0) {
		return fmt.Errorf("%w: pass-scoped http_json body_json must not contain task placeholders", ErrInvalidArgument)
	}
	return nil
}

func compileHTTPLocatorParams(out *CompiledRelocateLocator, loc RelocateLocatorConfig, env ports.EnvPort) error {
	if err := validateRelocateKVMap(loc.Query, false); err != nil {
		return fmt.Errorf("query: %w", err)
	}
	if err := validateRelocateEnvMap(loc.QueryEnv, false); err != nil {
		return fmt.Errorf("query_env: %w", err)
	}
	if err := validateRelocateQueryDisjoint(loc.Query, loc.QueryEnv); err != nil {
		return err
	}
	if err := validateRSSFeedHeaderMap(loc.Headers); err != nil {
		return fmt.Errorf("headers: %w", err)
	}
	if err := validateRelocateEnvMap(loc.HeaderEnv, true); err != nil {
		return fmt.Errorf("header_env: %w", err)
	}
	if err := validateRelocateHeadersDisjoint(loc.Headers, loc.HeaderEnv); err != nil {
		return err
	}
	if loc.Timeout != nil {
		d := loc.Timeout.Std()
		if d < MinRelocateHTTPTimeout || d > MaxRelocateHTTPTimeout {
			return fmt.Errorf("%w: timeout out of range [%s, %s]", ErrInvalidArgument, MinRelocateHTTPTimeout, MaxRelocateHTTPTimeout)
		}
		out.Timeout = algebraic.Some(*loc.Timeout)
	}
	if loc.MaxResponseBytes < 0 || loc.MaxResponseBytes > MaxRelocateResponseBytes {
		return fmt.Errorf("%w: max_response_bytes out of range (0, %d]", ErrInvalidArgument, MaxRelocateResponseBytes)
	}
	out.MaxResponseBytes = loc.MaxResponseBytes
	maxReq := loc.MaxRequestsPerPass
	if maxReq == 0 {
		maxReq = DefaultRelocateTaskHTTPMaxRequests
	}
	if maxReq < 1 || maxReq > MaxRelocateTaskHTTPMaxRequests {
		return fmt.Errorf("%w: max_requests_per_pass out of range [1, %d]", ErrInvalidArgument, MaxRelocateTaskHTTPMaxRequests)
	}
	out.MaxRequestsPerPass = maxReq
	out.Query = maps.Clone(loc.Query)
	out.QueryEnv = maps.Clone(loc.QueryEnv)
	out.HeaderEnv = maps.Clone(loc.HeaderEnv)
	out.plainHeaders, out.sensitiveHeaders, out.envSecrets = buildRelocateHTTPSecrets(loc.Headers, loc.HeaderEnv, loc.QueryEnv, env)
	return nil
}

func buildRelocateHTTPSecrets(
	headers, headerEnv, queryEnv map[string]string,
	env ports.EnvPort,
) (map[string]string, map[string]secret.Box, map[string]secret.Box) {
	plain := make(map[string]string)
	sens := make(map[string]secret.Box)
	for k, v := range headers {
		if redact.IsSensitiveHeader(k) {
			sens[k] = secret.New(v)
		} else {
			plain[k] = v
		}
	}
	envSecrets := make(map[string]secret.Box)
	if env != nil {
		for _, envName := range headerEnv {
			if val, ok := env.LookupEnv(envName); ok && !hasASCIIControlChar(val) {
				envSecrets[envName] = secret.New(val)
			}
		}
		for _, envName := range queryEnv {
			if val, ok := env.LookupEnv(envName); ok && !hasASCIIControlChar(val) {
				envSecrets[envName] = secret.New(val)
			}
		}
	}
	return plain, sens, envSecrets
}

func compileFileJSONLocator(loc RelocateLocatorConfig, flavor pathalg.LocalPathFlavor) (CompiledRelocateLocator, error) {
	out := CompiledRelocateLocator{Kind: RelocateLocatorFileJSON}
	fp, err := ParseRelocateLocalFile(loc.Path, flavor)
	if err != nil {
		return out, fmt.Errorf("path: %w", err)
	}
	out.FilePath = fp
	out.FileFormat = loc.Format
	if out.FileFormat == RelocateFileFormatInvalid {
		out.FileFormat = RelocateFileFormatJSON
	} else if !out.FileFormat.IsValid() {
		return out, fmt.Errorf("%w: invalid file format", ErrInvalidArgument)
	}
	if loc.MaxBytes < 0 || loc.MaxBytes > MaxRelocateResponseBytes {
		return out, fmt.Errorf("%w: max_bytes out of range (0, %d]", ErrInvalidArgument, MaxRelocateResponseBytes)
	}
	out.MaxBytes = loc.MaxBytes
	maxLines := loc.MaxLines
	if maxLines == 0 {
		maxLines = DefaultRelocateNDJSONMaxLines
	}
	if maxLines < 1 || maxLines > MaxRelocateNDJSONMaxLines {
		return out, fmt.Errorf("%w: max_lines out of range [1, %d]", ErrInvalidArgument, MaxRelocateNDJSONMaxLines)
	}
	out.MaxLines = maxLines
	if err := compileExtractLocatorTail(&out, loc, flavor); err != nil {
		return out, err
	}
	return out, nil
}

func compileExtractLocatorTail(out *CompiledRelocateLocator, loc RelocateLocatorConfig, flavor pathalg.LocalPathFlavor) error {
	if loc.ExtractSpec == nil {
		return fmt.Errorf("%w: extract_spec is required", ErrInvalidArgument)
	}
	spec, err := CompileJSONExtractSpec(*loc.ExtractSpec)
	if err != nil {
		return fmt.Errorf("extract_spec: %w", err)
	}
	out.ExtractSpec = spec
	pm, err := CompileRelocatePathMaps(loc.PathMaps, flavor)
	if err != nil {
		return fmt.Errorf("path_maps: %w", err)
	}
	out.PathMaps = pm
	roots, err := parseRelocateLocalDirs(loc.AllowedRoots, flavor)
	if err != nil {
		return fmt.Errorf("allowed_roots: %w", err)
	}
	for _, m := range pm {
		roots = append(roots, m.To)
	}
	if len(roots) == 0 {
		return fmt.Errorf("%w: allowed_roots is required when path_maps is empty", ErrInvalidArgument)
	}
	out.AllowedRoots = dedupeLocalDirs(roots)
	out.StripFileSuffixes = boolOrDefault(loc.StripFileSuffixes, true)
	return nil
}

func compileLocalScanLocator(loc RelocateLocatorConfig, flavor pathalg.LocalPathFlavor) (CompiledRelocateLocator, error) {
	out := CompiledRelocateLocator{Kind: RelocateLocatorLocalScan}
	if len(loc.Roots) == 0 {
		return out, fmt.Errorf("%w: local_scan requires at least one root", ErrInvalidArgument)
	}
	roots, err := parseRelocateLocalDirs(loc.Roots, flavor)
	if err != nil {
		return out, fmt.Errorf("roots: %w", err)
	}
	depth := DefaultRelocateScanDepth
	if loc.MaxDepth != nil {
		depth = *loc.MaxDepth
	}
	if depth < 0 || depth > MaxRelocateScanDepth {
		return out, fmt.Errorf("%w: max_depth out of range [0, %d]", ErrInvalidArgument, MaxRelocateScanDepth)
	}
	ignore := make([]string, 0, len(loc.IgnoreDirs))
	for _, d := range loc.IgnoreDirs {
		t := strings.TrimSpace(d)
		if t == "" || hasASCIIControlChar(t) || strings.ContainsAny(t, `/\`) {
			return out, fmt.Errorf("%w: invalid ignore_dirs entry", ErrInvalidArgument)
		}
		ignore = append(ignore, t)
	}
	out.Roots = roots
	out.AllowedRoots = roots
	out.MaxDepth = depth
	out.IgnoreDirs = ignore
	return out, nil
}

func validateRelocateHTTPURL(raw string) error {
	if raw == "" || hasASCIIControlChar(raw) || strings.TrimSpace(raw) != raw {
		return fmt.Errorf("%w: invalid http url", ErrInvalidArgument)
	}
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok || (!strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https")) {
		return fmt.Errorf("%w: url must use http or https scheme", ErrInvalidArgument)
	}
	authority := rest
	if idx := strings.IndexAny(rest, "/?#"); idx >= 0 {
		authority = rest[:idx]
	}
	if authority == "" || strings.Contains(authority, "{{") || strings.Contains(authority, "}}") {
		return fmt.Errorf("%w: url authority must be non-empty and must not contain template placeholders", ErrInvalidArgument)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: malformed http url %s", ErrInvalidArgument, redact.URL(raw))
	}
	if u.User != nil {
		return fmt.Errorf("%w: url must not embed userinfo credentials", ErrInvalidArgument)
	}
	if strings.Contains(u.RawQuery, "{{") || strings.Contains(u.RawQuery, "}}") ||
		strings.Contains(u.Fragment, "{{") || strings.Contains(u.Fragment, "}}") ||
		strings.Contains(u.RawFragment, "{{") || strings.Contains(u.RawFragment, "}}") {
		return fmt.Errorf("%w: url query and fragment must not contain template placeholders", ErrInvalidArgument)
	}
	return nil
}

func validateRelocateHeadersDisjoint(headers, headerEnv map[string]string) error {
	seenHeaders := make(map[string]struct{}, len(headers))
	for k := range headers {
		canon := http.CanonicalHeaderKey(k)
		if _, dup := seenHeaders[canon]; dup {
			return fmt.Errorf("%w: duplicate canonical header %q in headers", ErrInvalidArgument, redact.Text(canon))
		}
		seenHeaders[canon] = struct{}{}
	}
	seenEnv := make(map[string]struct{}, len(headerEnv))
	for k := range headerEnv {
		canon := http.CanonicalHeaderKey(k)
		if _, dup := seenEnv[canon]; dup {
			return fmt.Errorf("%w: duplicate canonical header %q in header_env", ErrInvalidArgument, redact.Text(canon))
		}
		if _, overlap := seenHeaders[canon]; overlap {
			return fmt.Errorf("%w: header %q cannot appear in both headers and header_env", ErrInvalidArgument, redact.Text(canon))
		}
		seenEnv[canon] = struct{}{}
	}
	return nil
}

func validateRelocateQueryDisjoint(query, queryEnv map[string]string) error {
	for k := range queryEnv {
		if _, overlap := query[k]; overlap {
			return fmt.Errorf("%w: query parameter %q cannot appear in both query and query_env", ErrInvalidArgument, redact.Text(k))
		}
	}
	return nil
}

func validateRelocateKVMap(m map[string]string, isHeader bool) error {
	for k, v := range m {
		if k == "" || hasASCIIControlChar(k) || hasASCIIControlChar(v) {
			return fmt.Errorf("%w: key/value must be non-empty without control characters", ErrInvalidArgument)
		}
		if isHeader && !isValidRSSHeaderName(k) {
			return fmt.Errorf("%w: invalid header name", ErrInvalidArgument)
		}
	}
	return nil
}

func validateRelocateEnvMap(m map[string]string, isHeader bool) error {
	for k, envName := range m {
		if k == "" || hasASCIIControlChar(k) || (isHeader && !isValidRSSHeaderName(k)) {
			return fmt.Errorf("%w: invalid parameter name", ErrInvalidArgument)
		}
		if err := ValidateRelocateSecretEnvName(envName); err != nil {
			return err
		}
	}
	return nil
}

func parseRelocateLocalDirs(raws []string, flavor pathalg.LocalPathFlavor) ([]string, error) {
	if len(raws) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(raws))
	for _, r := range raws {
		d, err := ParseRelocateLocalDir(r, flavor)
		if err != nil {
			return nil, err
		}
		out = append(out, relocateLocalDirSlash(d))
	}
	return dedupeLocalDirs(out), nil
}

func dedupeLocalDirs(dirs []string) []string {
	seen := make(map[string]struct{}, len(dirs))
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		k := RelocateDirKey(d)
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, d)
	}
	return out
}

func boolOrDefault(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}
