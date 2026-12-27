package httpauth

import (
	"cmp"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/ports"
)

// ImportMode 表示内存运行时层 Cookie 的导入策略（fail-closed：零值无效）。
//
//kakera:failclosed
type ImportMode uint8

const (
	// ImportModeInvalid 表示未设置或非法的导入模式。
	ImportModeInvalid ImportMode = iota
	// ImportModeMerge 表示按 (domain, includeSubdomains, path, name) 去重合并并覆盖旧值。
	ImportModeMerge
	// ImportModeReplace 表示原子替换整个内存运行时层 Cookie 集合。
	ImportModeReplace
)

// IsValid 报告导入模式是否合法。
func (m ImportMode) IsValid() bool {
	switch m {
	case ImportModeMerge, ImportModeReplace:
		return true
	default:
		return false
	}
}

// String 返回导入模式的标准名称。
func (m ImportMode) String() string {
	switch m {
	case ImportModeMerge:
		return "merge"
	case ImportModeReplace:
		return "replace"
	default:
		return "invalid"
	}
}

// ParseImportMode 解析运行时 Cookie 导入模式（支持 "merge" 与 "replace"，不区分大小写）。
func ParseImportMode(raw string) (ImportMode, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "merge":
		return ImportModeMerge, nil
	case "replace":
		return ImportModeReplace, nil
	default:
		return ImportModeInvalid, fmt.Errorf("%w: unsupported mode", ErrInvalidImportMode)
	}
}

// CookieSource 表示 Cookie 的来源层级（fail-closed：零值无效）。
//
//kakera:failclosed
type CookieSource uint8

const (
	// CookieSourceInvalid 表示未知或无效来源。
	CookieSourceInvalid CookieSource = iota
	// CookieSourceFile 表示来自配置文件 network.cookies_file 的文件层 Cookie。
	CookieSourceFile
	// CookieSourceRuntime 表示来自 API v2 / WebUI 在线导入的内存层 Cookie。
	CookieSourceRuntime
)

// String 返回来源层名称。
func (s CookieSource) String() string {
	switch s {
	case CookieSourceFile:
		return "file"
	case CookieSourceRuntime:
		return "runtime"
	default:
		return "invalid"
	}
}

// CookieDomainSummary 表示按域名聚合的 Cookie 元数据摘要，绝不包含明文值。
type CookieDomainSummary struct {
	Domain        string
	Count         int
	SecureCount   int
	HTTPOnlyCount int
	SessionCount  int
	ExpiredCount  int
	Sources       []string
	Names         []string
}

// CookieStoreSummary 表示双层 CookieStore 的全局统计摘要，绝不包含明文值。
type CookieStoreSummary struct {
	FileCount    int
	RuntimeCount int
	TotalCount   int
	Domains      []CookieDomainSummary
}

// CookieStore 提供线程安全的双层只读 HTTP Cookie 存储（fileCookies + runtimeCookies）。
// 文件层供配置加载与 SIGHUP 热重载原子替换；运行时层仅驻留内存供在线导入/清理且永不落盘。
//
//kakera:opaque
//kakera:failclosed
type CookieStore struct {
	clock          ports.Clock
	mu             sync.RWMutex
	fileCookies    []Cookie
	runtimeCookies []Cookie
	valid          bool
}

// NewCookieStore 创建一个有效的双层 CookieStore。
// 若 clock 为 nil，则在过期判定时回退至系统当前时间。
func NewCookieStore(clock ports.Clock) *CookieStore {
	return &CookieStore{
		clock: clock,
		valid: true,
	}
}

// IsValid 报告 CookieStore 是否已通过构造器正确初始化。
func (s *CookieStore) IsValid() bool {
	return s != nil && s.valid
}

// ReplaceFileCookies 原子替换文件层 Cookie，不影响内存运行时层 Cookie。
func (s *CookieStore) ReplaceFileCookies(cookies []Cookie) error {
	if !s.IsValid() {
		return ErrInvalidStore
	}
	normalized, err := normalizeCookieSlice(cookies)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.fileCookies = normalized
	s.mu.Unlock()
	return nil
}

// ImportRuntimeCookies 向内存运行时层导入 Cookie，支持合并（merge）或整体替换（replace）。
// 返回本次成功导入的去重条目数；校验失败或合并超限时保持原有数据不变。
func (s *CookieStore) ImportRuntimeCookies(cookies []Cookie, mode ImportMode) (int, error) {
	if !s.IsValid() {
		return 0, ErrInvalidStore
	}
	if !mode.IsValid() {
		return 0, ErrInvalidImportMode
	}
	normalized, err := normalizeCookieSlice(cookies)
	if err != nil {
		return 0, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch mode {
	case ImportModeReplace:
		s.runtimeCookies = normalized
		return len(normalized), nil
	case ImportModeMerge:
		merged, mergeErr := mergeCookieSlices(s.runtimeCookies, normalized)
		if mergeErr != nil {
			return 0, mergeErr
		}
		s.runtimeCookies = merged
		return len(normalized), nil
	default:
		return 0, ErrInvalidImportMode
	}
}

// ClearRuntimeCookies 清空全部或指定域名的内存运行时层 Cookie，不影响文件层。
// domainFilter 为空串或全空白时清空全部内存层 Cookie；返回实际移除的条目数。
func (s *CookieStore) ClearRuntimeCookies(domainFilter string) int {
	if !s.IsValid() {
		return 0
	}
	trimmed := strings.TrimSpace(domainFilter)

	s.mu.Lock()
	defer s.mu.Unlock()

	if trimmed == "" {
		removed := len(s.runtimeCookies)
		s.runtimeCookies = nil
		return removed
	}
	filter := normalizeDomainFilter(trimmed)
	if filter == "" {
		return 0
	}
	kept := make([]Cookie, 0, len(s.runtimeCookies))
	removed := 0
	for _, c := range s.runtimeCookies {
		if c.Domain == filter {
			removed++
			continue
		}
		kept = append(kept, c)
	}
	if removed > 0 {
		if len(kept) == 0 {
			s.runtimeCookies = nil
		} else {
			s.runtimeCookies = kept
		}
	}
	return removed
}

// Summary 返回双层 CookieStore 的脱敏统计摘要，绝不返回任何明文 Cookie 值。
func (s *CookieStore) Summary() CookieStoreSummary {
	if !s.IsValid() {
		return CookieStoreSummary{Domains: []CookieDomainSummary{}}
	}
	now := s.nowUnix()

	s.mu.RLock()
	fileCount := len(s.fileCookies)
	runtimeCount := len(s.runtimeCookies)
	agg := make(map[string]*domainSummaryAccum)
	accumulateLayerSummary(agg, s.fileCookies, CookieSourceFile, now)
	accumulateLayerSummary(agg, s.runtimeCookies, CookieSourceRuntime, now)
	s.mu.RUnlock()

	domains := finalizeDomainSummaries(agg)
	return CookieStoreSummary{
		FileCount:    fileCount,
		RuntimeCount: runtimeCount,
		TotalCount:   fileCount + runtimeCount,
		Domains:      domains,
	}
}

// MatchHeader 根据 RFC 6265 规则为目标 URL 匹配并合并最终的 Cookie 请求头值。
// 合并优先级严格为：显式 Cookie Header > runtimeCookies > fileCookies；
// 同名去重保留高优先级，不同名按路径长度降序拼接。无有效 Cookie 时返回 ("", false)。
func (s *CookieStore) MatchHeader(targetURL *url.URL, existingHeaderValues []string) (string, bool) {
	if !s.IsValid() || targetURL == nil {
		return "", false
	}
	reqHost, reqPath, isHTTPS, reqIsIP, ok := extractTargetForCookieMatch(targetURL)
	if !ok {
		return "", false
	}

	explicitPairs, seenNames := parseExplicitCookieHeaders(existingHeaderValues)
	now := s.nowUnix()

	s.mu.RLock()
	defer s.mu.RUnlock()

	candidates := collectMatchingCandidates(s.runtimeCookies, s.fileCookies, reqHost, reqPath, isHTTPS, reqIsIP, now, seenNames)
	selected := deduplicateAndOrderCandidates(candidates, s.runtimeCookies, s.fileCookies)
	if len(explicitPairs) == 0 && len(selected) == 0 {
		return "", false
	}

	buf := make([]byte, 0, 128)
	wrote := false
	for _, pair := range explicitPairs {
		if wrote {
			buf = append(buf, ';', ' ')
		}
		buf = append(buf, pair.name...)
		buf = append(buf, '=')
		buf = append(buf, pair.value...)
		wrote = true
	}
	for _, cand := range selected {
		c := candidateCookie(cand, s.runtimeCookies, s.fileCookies)
		plain, valid := c.Value.Reveal()
		if !valid {
			continue
		}
		if wrote {
			buf = append(buf, ';', ' ')
		}
		buf = append(buf, c.Name...)
		buf = append(buf, '=')
		buf = append(buf, plain...)
		wrote = true
	}
	if !wrote {
		clear(buf)
		return "", false
	}
	header := string(buf)
	clear(buf)
	return header, true
}

func (s *CookieStore) nowUnix() int64 {
	if s.clock != nil {
		return s.clock.Now().Unix()
	}
	return time.Now().Unix()
}

func normalizeCookieSlice(in []Cookie) ([]Cookie, error) {
	if len(in) > MaxCookieEntries {
		return nil, fmt.Errorf("%w: %w: cookie count %d exceeds %d", ErrInvalidCookieData, ErrTooManyCookies, len(in), MaxCookieEntries)
	}
	if len(in) == 0 {
		return nil, nil
	}
	out := make([]Cookie, 0, len(in))
	indexByKey := make(map[cookieKey]int, len(in))
	for i, c := range in {
		norm, err := normalizeStoredCookie(c, i)
		if err != nil {
			return nil, err
		}
		appendOrReplaceCookie(&out, indexByKey, norm)
	}
	return out, nil
}

func mergeCookieSlices(existing, incoming []Cookie) ([]Cookie, error) {
	merged := make([]Cookie, 0, len(existing)+len(incoming))
	indexByKey := make(map[cookieKey]int, len(existing)+len(incoming))
	for _, c := range existing {
		appendOrReplaceCookie(&merged, indexByKey, c)
	}
	for _, c := range incoming {
		appendOrReplaceCookie(&merged, indexByKey, c)
	}
	if len(merged) > MaxCookieEntries {
		return nil, fmt.Errorf("%w: %w: merged runtime cookie count %d exceeds %d", ErrInvalidCookieData, ErrTooManyCookies, len(merged), MaxCookieEntries)
	}
	return merged, nil
}

func normalizeDomainFilter(raw string) string {
	if raw == "" || hasControlOrSpace(raw) {
		return ""
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		addr := parseIPNoZone(raw[1 : len(raw)-1])
		if !addr.IsValid() {
			return ""
		}
		return addr.String()
	}
	d := strings.TrimPrefix(raw, ".")
	d = strings.TrimSuffix(d, ".")
	if d == "" {
		return ""
	}
	if addr := parseIPNoZone(d); addr.IsValid() {
		return addr.String()
	}
	d = strings.ToLower(d)
	if !isValidDNSName(d) {
		return ""
	}
	return d
}

type domainSummaryAccum struct {
	domain        string
	count         int
	secureCount   int
	httpOnlyCount int
	sessionCount  int
	expiredCount  int
	hasFile       bool
	hasRuntime    bool
	nameSet       map[string]struct{}
}

func accumulateLayerSummary(agg map[string]*domainSummaryAccum, list []Cookie, src CookieSource, now int64) {
	for _, c := range list {
		acc, ok := agg[c.Domain]
		if !ok {
			acc = &domainSummaryAccum{
				domain:  c.Domain,
				nameSet: make(map[string]struct{}),
			}
			agg[c.Domain] = acc
		}
		acc.count++
		if c.Secure {
			acc.secureCount++
		}
		if c.HTTPOnly {
			acc.httpOnlyCount++
		}
		if c.Expires <= 0 {
			acc.sessionCount++
		} else if now > c.Expires {
			acc.expiredCount++
		}
		switch src {
		case CookieSourceFile:
			acc.hasFile = true
		case CookieSourceRuntime:
			acc.hasRuntime = true
		default:
			// 非法来源直接忽略（fail-closed）。
		}
		acc.nameSet[c.Name] = struct{}{}
	}
}

func finalizeDomainSummaries(agg map[string]*domainSummaryAccum) []CookieDomainSummary {
	out := make([]CookieDomainSummary, 0, len(agg))
	for _, acc := range agg {
		sources := make([]string, 0, 2)
		if acc.hasFile {
			sources = append(sources, CookieSourceFile.String())
		}
		if acc.hasRuntime {
			sources = append(sources, CookieSourceRuntime.String())
		}
		names := make([]string, 0, len(acc.nameSet))
		for name := range acc.nameSet {
			names = append(names, name)
		}
		slices.Sort(names)
		out = append(out, CookieDomainSummary{
			Domain:        acc.domain,
			Count:         acc.count,
			SecureCount:   acc.secureCount,
			HTTPOnlyCount: acc.httpOnlyCount,
			SessionCount:  acc.sessionCount,
			ExpiredCount:  acc.expiredCount,
			Sources:       sources,
			Names:         names,
		})
	}
	slices.SortFunc(out, func(a, b CookieDomainSummary) int {
		return cmp.Compare(a.Domain, b.Domain)
	})
	return out
}

func extractTargetForCookieMatch(u *url.URL) (host, reqPath string, isHTTPS, isIP, ok bool) {
	switch strings.ToLower(u.Scheme) {
	case "https":
		isHTTPS = true
	case "http":
		isHTTPS = false
	default:
		return "", "", false, false, false
	}
	rawHost := u.Hostname()
	if rawHost == "" || hasControlOrSpace(rawHost) {
		return "", "", false, false, false
	}
	if addr := parseIPNoZone(rawHost); addr.IsValid() {
		host = addr.String()
		isIP = true
	} else {
		host = strings.ToLower(rawHost)
	}
	reqPath = u.EscapedPath()
	if reqPath == "" || reqPath[0] != '/' {
		reqPath = "/"
	}
	return host, reqPath, isHTTPS, isIP, true
}

type explicitCookiePair struct {
	name  string
	value string
}

func parseExplicitCookieHeaders(headerValues []string) ([]explicitCookiePair, map[string]struct{}) {
	if len(headerValues) == 0 {
		return nil, nil
	}
	var pairs []explicitCookiePair
	seen := make(map[string]struct{})
	for _, headerVal := range headerValues {
		for rawPart := range strings.SplitSeq(headerVal, ";") {
			part := strings.TrimSpace(rawPart)
			if part == "" {
				continue
			}
			name, val, hasEq := strings.Cut(part, "=")
			name = strings.TrimSpace(name)
			val = strings.TrimSpace(val)
			if !hasEq || !isValidExplicitCookiePair(name, val) {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			pairs = append(pairs, explicitCookiePair{name: name, value: val})
		}
	}
	return pairs, seen
}

func isValidExplicitCookiePair(name, val string) bool {
	if name == "" || hasASCIIControl(val) || strings.IndexByte(val, ';') >= 0 {
		return false
	}
	for i := range len(name) {
		if !isCookieTokenByte(name[i]) {
			return false
		}
	}
	return true
}

type matchCandidate struct {
	sourceRank int // 1 = runtimeCookies, 0 = fileCookies
	index      int
	pathLen    int
	domainLen  int
	exactHost  bool
}

func collectMatchingCandidates(
	runtimeCookies, fileCookies []Cookie,
	reqHost, reqPath string,
	isHTTPS, reqIsIP bool,
	now int64,
	explicitNames map[string]struct{},
) []matchCandidate {
	var out []matchCandidate
	appendLayerCandidates(&out, runtimeCookies, 1, reqHost, reqPath, isHTTPS, reqIsIP, now, explicitNames)
	appendLayerCandidates(&out, fileCookies, 0, reqHost, reqPath, isHTTPS, reqIsIP, now, explicitNames)
	return out
}

func appendLayerCandidates(
	dst *[]matchCandidate,
	layer []Cookie,
	sourceRank int,
	reqHost, reqPath string,
	isHTTPS, reqIsIP bool,
	now int64,
	explicitNames map[string]struct{},
) {
	for i, c := range layer {
		if _, overridden := explicitNames[c.Name]; overridden {
			continue
		}
		if !cookieMatchesRequest(c, reqHost, reqPath, isHTTPS, reqIsIP, now) {
			continue
		}
		*dst = append(*dst, matchCandidate{
			sourceRank: sourceRank,
			index:      i,
			pathLen:    len(c.Path),
			domainLen:  len(c.Domain),
			exactHost:  !c.IncludeSubdomains,
		})
	}
}

func cookieMatchesRequest(c Cookie, reqHost, reqPath string, isHTTPS, reqIsIP bool, now int64) bool {
	if !c.Value.IsValid() {
		return false
	}
	if c.Secure && !isHTTPS {
		return false
	}
	if c.Expires > 0 && now > c.Expires {
		return false
	}
	if !cookieDomainMatches(c, reqHost, reqIsIP) {
		return false
	}
	return cookiePathMatches(c.Path, reqPath)
}

func cookieDomainMatches(c Cookie, reqHost string, reqIsIP bool) bool {
	if reqHost == "" || c.Domain == "" {
		return false
	}
	if reqHost == c.Domain {
		return true
	}
	if reqIsIP || !c.IncludeSubdomains {
		return false
	}
	// 防御性双重检查：单标签或 IP 字面量严禁子域后缀匹配。
	if !strings.Contains(c.Domain, ".") || parseIPNoZone(c.Domain).IsValid() {
		return false
	}
	return len(reqHost) > len(c.Domain) &&
		strings.HasSuffix(reqHost, c.Domain) &&
		reqHost[len(reqHost)-len(c.Domain)-1] == '.'
}

func cookiePathMatches(cookiePath, reqPath string) bool {
	if cookiePath == "" || cookiePath[0] != '/' {
		return false
	}
	if reqPath == "" || reqPath[0] != '/' {
		reqPath = "/"
	}
	if reqPath == cookiePath {
		return true
	}
	if !strings.HasPrefix(reqPath, cookiePath) {
		return false
	}
	return strings.HasSuffix(cookiePath, "/") || reqPath[len(cookiePath)] == '/'
}

func deduplicateAndOrderCandidates(candidates []matchCandidate, runtimeCookies, fileCookies []Cookie) []matchCandidate {
	if len(candidates) == 0 {
		return nil
	}
	// 同名裁决优先级：runtime > file -> 路径更长 -> 精确主机匹配 -> 域名更长 -> 插入顺序稳定。
	slices.SortFunc(candidates, func(a, b matchCandidate) int {
		if c := cmp.Compare(b.sourceRank, a.sourceRank); c != 0 {
			return c
		}
		if c := cmp.Compare(b.pathLen, a.pathLen); c != 0 {
			return c
		}
		if a.exactHost != b.exactHost {
			if a.exactHost {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.domainLen, a.domainLen); c != 0 {
			return c
		}
		return cmp.Compare(a.index, b.index)
	})

	selected := make([]matchCandidate, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	for _, cand := range candidates {
		name := candidateCookie(cand, runtimeCookies, fileCookies).Name
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		selected = append(selected, cand)
	}

	// RFC 6265 §5.4 最终输出顺序：按路径长度降序拼接，同长度下保持高优先级与稳定序。
	slices.SortFunc(selected, func(a, b matchCandidate) int {
		if c := cmp.Compare(b.pathLen, a.pathLen); c != 0 {
			return c
		}
		if c := cmp.Compare(b.sourceRank, a.sourceRank); c != 0 {
			return c
		}
		if c := cmp.Compare(b.domainLen, a.domainLen); c != 0 {
			return c
		}
		return cmp.Compare(a.index, b.index)
	})
	return selected
}

func candidateCookie(cand matchCandidate, runtimeCookies, fileCookies []Cookie) Cookie {
	if cand.sourceRank == 1 {
		return runtimeCookies[cand.index]
	}
	return fileCookies[cand.index]
}
