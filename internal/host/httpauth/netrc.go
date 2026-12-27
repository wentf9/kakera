package httpauth

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/secret"
)

const (
	// MaxNetrcFileBytes 限制单次解析的 .netrc 输入最大体积（1 MiB）。
	MaxNetrcFileBytes = 1 << 20
	// MaxNetrcEntries 限制单次解析与存储允许的最大 .netrc 条目数。
	MaxNetrcEntries = 4096
)

// NetrcEntry 表示一条解析后的 .netrc 凭证记录。
// Password 封装在 secret.Box 中，避免在日志、错误或序列化输出中泄漏明文。
type NetrcEntry struct {
	// Machine 为标准化后的主机名（小写、去端口、去 IPv6 方括号、去尾点）；
	// 当 IsDefault 为 true 时为空字符串。
	Machine string
	// IsDefault 为 true 时表示该条目为 .netrc 的 default 回退块。
	IsDefault bool
	// Login 为登录用户名。
	Login string
	// Password 为封装在 secret.Box 中的登录密码。
	Password secret.Box
	// Account 为可选 account 字段。
	Account string
}

// String 返回脱敏后的 NetrcEntry 描述，绝不包含明文 Password。
func (e NetrcEntry) String() string {
	if e.IsDefault {
		return fmt.Sprintf("NetrcEntry{default=true, login=%s, password=%s}", e.Login, redactedValueText)
	}
	return fmt.Sprintf("NetrcEntry{machine=%s, login=%s, password=%s}", e.Machine, e.Login, redactedValueText)
}

// GoString 返回脱敏后的 Go 语法描述，绝不包含明文 Password。
func (e NetrcEntry) GoString() string {
	return e.String()
}

// NetrcStore 提供线程安全的 .netrc 凭证只读查询与原子热替换。
//
//kakera:opaque
//kakera:failclosed
type NetrcStore struct {
	mu           sync.RWMutex
	machines     map[string]NetrcEntry
	defaultEntry NetrcEntry
	hasDefault   bool
	count        int
	valid        bool
}

// NewNetrcStore 创建一个有效的空 NetrcStore。
func NewNetrcStore() *NetrcStore {
	return &NetrcStore{
		valid: true,
	}
}

// IsValid 报告 NetrcStore 是否已通过构造器正确初始化。
func (s *NetrcStore) IsValid() bool {
	return s != nil && s.valid
}

// Replace 原子替换 NetrcStore 中的全部凭证条目。
// 遵循标准 .netrc 顺序：同一主机或 default 出现多条有效凭证时，以首次出现的条目为准。
func (s *NetrcStore) Replace(entries []NetrcEntry) error {
	if !s.IsValid() {
		return ErrInvalidStore
	}
	if len(entries) > MaxNetrcEntries {
		return fmt.Errorf("%w: %w: netrc entry count %d exceeds %d", ErrInvalidNetrcData, ErrTooManyNetrcEntries, len(entries), MaxNetrcEntries)
	}
	machines, defaultEntry, hasDefault, count, err := buildNetrcIndex(entries)
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.machines = machines
	s.defaultEntry = defaultEntry
	s.hasDefault = hasDefault
	s.count = count
	s.mu.Unlock()
	return nil
}

// Clear 原子清空 NetrcStore 中的全部凭证条目。
func (s *NetrcStore) Clear() {
	if !s.IsValid() {
		return
	}
	s.mu.Lock()
	s.machines = nil
	s.defaultEntry = NetrcEntry{}
	s.hasDefault = false
	s.count = 0
	s.mu.Unlock()
}

// Len 返回当前已索引的有效凭证条目数。
func (s *NetrcStore) Len() int {
	if !s.IsValid() {
		return 0
	}
	s.mu.RLock()
	n := s.count
	s.mu.RUnlock()
	return n
}

// Lookup 按标准化主机名查询凭证（自动去除端口、IPv6 方括号、转小写与去除单个尾随点号）。
// 优先精确匹配 machine 条目；仅当 allowDefault 为 true 时回退 default 条目。
func (s *NetrcStore) Lookup(host string, allowDefault bool) (login string, pass secret.Box, matchedDefault bool, ok bool) {
	if !s.IsValid() {
		return "", secret.None(), false, false
	}
	norm := normalizeNetrcHost(host)
	if norm == "" {
		return "", secret.None(), false, false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if entry, found := s.machines[norm]; found {
		return entry.Login, entry.Password, false, true
	}
	if allowDefault && s.hasDefault {
		return s.defaultEntry.Login, s.defaultEntry.Password, true, true
	}
	return "", secret.None(), false, false
}

// ParseNetrc 按标准 .netrc 词法规则解析文本内容。
// 支持 machine/default/login/password/account/macdef、# 行注释与双引号字符串；
// 密码统一封装于 secret.Box，报错信息绝不回显密码或敏感文本。
func ParseNetrc(data []byte) ([]NetrcEntry, error) {
	if len(data) > MaxNetrcFileBytes {
		return nil, fmt.Errorf("%w: %w: input size %d exceeds %d bytes", ErrInvalidNetrcData, ErrNetrcDataTooLarge, len(data), MaxNetrcFileBytes)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, fmt.Errorf("%w: input contains NUL byte", ErrInvalidNetrcData)
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("%w: input is not valid UTF-8", ErrInvalidNetrcData)
	}

	sc := netrcScanner{src: string(data), line: 1}
	var entries []NetrcEntry
	curIdx := -1

	for {
		tok, ok, err := sc.nextToken(false)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		if tok.quoted {
			return nil, fmt.Errorf("%w: line %d unexpected quoted token at keyword position", ErrInvalidNetrcData, tok.line)
		}
		curIdx, err = applyNetrcKeyword(&sc, tok, &entries, curIdx)
		if err != nil {
			return nil, err
		}
	}
	return entries, nil
}

func applyNetrcKeyword(sc *netrcScanner, tok netrcToken, entries *[]NetrcEntry, curIdx int) (int, error) {
	switch tok.text {
	case "machine":
		if len(*entries) >= MaxNetrcEntries {
			return curIdx, fmt.Errorf("%w: %w: entry count exceeds %d", ErrInvalidNetrcData, ErrTooManyNetrcEntries, MaxNetrcEntries)
		}
		val, err := readRequiredNetrcValue(sc, "machine", tok.line)
		if err != nil {
			return curIdx, err
		}
		norm := normalizeNetrcHost(val)
		if norm == "" {
			return curIdx, fmt.Errorf("%w: line %d invalid machine host", ErrInvalidNetrcData, tok.line)
		}
		*entries = append(*entries, NetrcEntry{Machine: norm})
		return len(*entries) - 1, nil
	case "default":
		if len(*entries) >= MaxNetrcEntries {
			return curIdx, fmt.Errorf("%w: %w: entry count exceeds %d", ErrInvalidNetrcData, ErrTooManyNetrcEntries, MaxNetrcEntries)
		}
		*entries = append(*entries, NetrcEntry{IsDefault: true})
		return len(*entries) - 1, nil
	case "login":
		if curIdx < 0 {
			return curIdx, fmt.Errorf("%w: line %d login appears before machine/default", ErrInvalidNetrcData, tok.line)
		}
		val, err := readRequiredNetrcValue(sc, "login", tok.line)
		if err != nil {
			return curIdx, err
		}
		(*entries)[curIdx].Login = val
		return curIdx, nil
	case "password":
		if curIdx < 0 {
			return curIdx, fmt.Errorf("%w: line %d password appears before machine/default", ErrInvalidNetrcData, tok.line)
		}
		val, err := readRequiredNetrcValue(sc, "password", tok.line)
		if err != nil {
			return curIdx, err
		}
		(*entries)[curIdx].Password = secret.New(val)
		return curIdx, nil
	case "account":
		if curIdx < 0 {
			return curIdx, fmt.Errorf("%w: line %d account appears before machine/default", ErrInvalidNetrcData, tok.line)
		}
		val, err := readRequiredNetrcValue(sc, "account", tok.line)
		if err != nil {
			return curIdx, err
		}
		(*entries)[curIdx].Account = val
		return curIdx, nil
	case "macdef":
		if err := sc.skipMacroDef(tok.line); err != nil {
			return curIdx, err
		}
		return curIdx, nil
	default:
		return curIdx, fmt.Errorf("%w: line %d unknown netrc keyword", ErrInvalidNetrcData, tok.line)
	}
}

func readRequiredNetrcValue(sc *netrcScanner, keyword string, kwLine int) (string, error) {
	valTok, ok, err := sc.nextToken(false)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%w: line %d missing value for %s", ErrInvalidNetrcData, kwLine, keyword)
	}
	if hasASCIIControl(valTok.text) {
		return "", fmt.Errorf("%w: line %d %s contains control characters", ErrInvalidNetrcData, valTok.line, keyword)
	}
	return valTok.text, nil
}

type netrcToken struct {
	text   string
	quoted bool
	line   int
}

type netrcScanner struct {
	src  string
	pos  int
	line int
}

func (s *netrcScanner) nextToken(sameLineOnly bool) (netrcToken, bool, error) {
	if !s.skipWhitespaceAndComments(sameLineOnly) {
		return netrcToken{}, false, nil
	}
	tokLine := s.line
	if s.src[s.pos] == '"' {
		text, err := s.readQuotedString(tokLine)
		if err != nil {
			return netrcToken{}, false, err
		}
		return netrcToken{text: text, quoted: true, line: tokLine}, true, nil
	}
	start := s.pos
	for s.pos < len(s.src) && !isNetrcSpace(s.src[s.pos]) {
		b := s.src[s.pos]
		if b < 0x20 || b == 0x7f {
			return netrcToken{}, false, fmt.Errorf("%w: line %d contains control character", ErrInvalidNetrcData, tokLine)
		}
		s.pos++
	}
	return netrcToken{text: s.src[start:s.pos], quoted: false, line: tokLine}, true, nil
}

func (s *netrcScanner) skipWhitespaceAndComments(sameLineOnly bool) bool {
	for s.pos < len(s.src) {
		b := s.src[s.pos]
		switch b {
		case ' ', '\t', '\v', '\f':
			s.pos++
		case '\r':
			if sameLineOnly {
				return false
			}
			s.pos++
		case '\n':
			if sameLineOnly {
				return false
			}
			s.pos++
			s.line++
		case '#':
			if sameLineOnly {
				return false
			}
			s.skipRestOfLine()
		default:
			return true
		}
	}
	return false
}

func (s *netrcScanner) readQuotedString(tokLine int) (string, error) {
	// 跳过起始双引号。
	s.pos++
	var b strings.Builder
	for s.pos < len(s.src) {
		ch := s.src[s.pos]
		if ch == '"' {
			s.pos++
			return b.String(), nil
		}
		if ch == '\n' || ch == '\r' {
			return "", fmt.Errorf("%w: line %d unterminated quoted string", ErrInvalidNetrcData, tokLine)
		}
		if ch == '\\' {
			s.pos++
			if s.pos >= len(s.src) {
				return "", fmt.Errorf("%w: line %d unterminated escape sequence", ErrInvalidNetrcData, tokLine)
			}
			esc := s.src[s.pos]
			if esc < 0x20 || esc == 0x7f {
				return "", fmt.Errorf("%w: line %d invalid escaped control character", ErrInvalidNetrcData, tokLine)
			}
			b.WriteByte(esc)
			s.pos++
			continue
		}
		if ch < 0x20 || ch == 0x7f {
			return "", fmt.Errorf("%w: line %d quoted string contains control character", ErrInvalidNetrcData, tokLine)
		}
		b.WriteByte(ch)
		s.pos++
	}
	return "", fmt.Errorf("%w: line %d unterminated quoted string", ErrInvalidNetrcData, tokLine)
}

func (s *netrcScanner) skipMacroDef(kwLine int) error {
	nameTok, ok, err := s.nextToken(true)
	if err != nil {
		return err
	}
	if !ok || nameTok.text == "" {
		return fmt.Errorf("%w: line %d missing macdef name", ErrInvalidNetrcData, kwLine)
	}
	// 消耗 macdef 声明行剩余内容（含换行符）。
	s.skipRestOfLine()
	// 跳过宏定义体，直至遇到空行或文件结束。
	for s.pos < len(s.src) {
		lineStart := s.pos
		for s.pos < len(s.src) && s.src[s.pos] != '\n' {
			s.pos++
		}
		rawLine := strings.TrimSuffix(s.src[lineStart:s.pos], "\r")
		if s.pos < len(s.src) && s.src[s.pos] == '\n' {
			s.pos++
			s.line++
		}
		if strings.TrimSpace(rawLine) == "" {
			break
		}
	}
	return nil
}

func (s *netrcScanner) skipRestOfLine() {
	for s.pos < len(s.src) {
		ch := s.src[s.pos]
		s.pos++
		if ch == '\n' {
			s.line++
			return
		}
	}
}

func isNetrcSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == '\v' || b == '\f'
}

func buildNetrcIndex(entries []NetrcEntry) (map[string]NetrcEntry, NetrcEntry, bool, int, error) {
	machines := make(map[string]NetrcEntry, len(entries))
	var defaultEntry NetrcEntry
	hasDefault := false
	count := 0

	for i, raw := range entries {
		norm, err := normalizeStoredNetrcEntry(raw, i)
		if err != nil {
			return nil, NetrcEntry{}, false, 0, err
		}
		// 仅包含 macdef 等元信息而无任何登录名或密码的空块不占凭证槽位。
		if norm.Login == "" && !norm.Password.IsValid() {
			continue
		}
		if norm.IsDefault {
			if !hasDefault {
				defaultEntry = norm
				hasDefault = true
				count++
			}
			continue
		}
		if _, exists := machines[norm.Machine]; !exists {
			machines[norm.Machine] = norm
			count++
		}
	}
	return machines, defaultEntry, hasDefault, count, nil
}

func normalizeStoredNetrcEntry(e NetrcEntry, idx int) (NetrcEntry, error) {
	if hasASCIIControl(e.Login) {
		return NetrcEntry{}, fmt.Errorf("%w: entry[%d] login contains control characters", ErrInvalidNetrcData, idx)
	}
	if hasASCIIControl(e.Account) {
		return NetrcEntry{}, fmt.Errorf("%w: entry[%d] account contains control characters", ErrInvalidNetrcData, idx)
	}
	if e.Password.IsValid() {
		plain, ok := e.Password.Reveal()
		if !ok || hasASCIIControl(plain) {
			return NetrcEntry{}, fmt.Errorf("%w: entry[%d] password contains control characters", ErrInvalidNetrcData, idx)
		}
	}
	if e.IsDefault {
		if e.Machine != "" {
			return NetrcEntry{}, fmt.Errorf("%w: entry[%d] default entry must not specify machine", ErrInvalidNetrcData, idx)
		}
		return e, nil
	}
	normHost := normalizeNetrcHost(e.Machine)
	if normHost == "" {
		return NetrcEntry{}, fmt.Errorf("%w: entry[%d] has invalid machine host", ErrInvalidNetrcData, idx)
	}
	e.Machine = normHost
	return e, nil
}

// normalizeNetrcHost 标准化 .netrc 主机名：去除端口、去除 IPv6 方括号、转小写并去除单个尾随点号。
// 非法输入返回空字符串。
func normalizeNetrcHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || hasControlOrSpace(s) {
		return ""
	}
	// 先识别裸 IP（含无方括号 IPv6），避免把 IPv6 冒号误拆为端口。
	if addr := parseIPNoZone(s); addr.IsValid() {
		return addr.String()
	}
	// 处理方括号包裹的 IPv6（含可选 :port）。
	if strings.HasPrefix(s, "[") {
		return normalizeBracketedNetrcIP(s)
	}
	// 处理 host:port（仅允许单个冒号）。
	if colon := strings.IndexByte(s, ':'); colon >= 0 {
		if strings.IndexByte(s[colon+1:], ':') >= 0 || !isValidPortString(s[colon+1:]) {
			return ""
		}
		s = s[:colon]
	}
	if s == "" {
		return ""
	}
	if addr := parseIPNoZone(s); addr.IsValid() {
		return addr.String()
	}
	// 仅允许剥离单个尾随点号。
	s = strings.TrimSuffix(s, ".")
	if s == "" || strings.HasPrefix(s, ".") || strings.HasSuffix(s, ".") {
		return ""
	}
	s = strings.ToLower(s)
	if !isValidDNSName(s) {
		return ""
	}
	return s
}

func normalizeBracketedNetrcIP(s string) string {
	closeIdx := strings.IndexByte(s, ']')
	if closeIdx <= 1 {
		return ""
	}
	inner := s[1:closeIdx]
	rest := s[closeIdx+1:]
	if rest != "" && (!strings.HasPrefix(rest, ":") || !isValidPortString(rest[1:])) {
		return ""
	}
	addr := parseIPNoZone(inner)
	if !addr.IsValid() {
		return ""
	}
	return addr.String()
}

func isValidPortString(s string) bool {
	if len(s) == 0 || len(s) > 5 {
		return false
	}
	val := 0
	for i := range len(s) {
		b := s[i]
		if b < '0' || b > '9' {
			return false
		}
		val = val*10 + int(b-'0')
	}
	return val >= 1 && val <= 65535
}
