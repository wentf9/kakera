package httpauth

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"math"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/secret"
)

const (
	// MaxCookieFileBytes 限制单次解析的 Cookie 输入最大体积（4 MiB）。
	MaxCookieFileBytes = 4 << 20
	// MaxCookieEntries 限制单次解析与单层存储允许的最大 Cookie 条目数。
	MaxCookieEntries = 16384

	netscapeHTTPOnlyPrefix = "#HttpOnly_"
	maxHostnameBytes       = 253
	maxDomainLabelBytes    = 63
	millisThreshold        = 1e12
	maxReasonableMillis    = 1e16
	redactedValueText      = "[REDACTED]"
)

// Cookie 表示一条经标准化与安全校验的只读 HTTP Cookie。
// Value 封装在 secret.Box 中，防止在日志、错误或序列化输出中泄漏明文。
type Cookie struct {
	// Domain 为标准化后的小写域名或规范 IP 字面量（不含前导点号与端口）。
	Domain string
	// IncludeSubdomains 为 true 时允许匹配 Domain 及其子域；IP 与 localhost 强制为 false。
	IncludeSubdomains bool
	// Path 为标准化后的大小写敏感路径（以 '/' 开头）。
	Path string
	// Secure 为 true 时仅允许在 https 请求中发送。
	Secure bool
	// HTTPOnly 表示该 Cookie 具备 HttpOnly 属性。
	HTTPOnly bool
	// Expires 为 Unix 秒级过期时间戳；<= 0 表示会话 Cookie。
	Expires int64
	// Name 为校验通过的 Cookie 名称。
	Name string
	// Value 为封装在 secret.Box 中的 Cookie 值。
	Value secret.Box
}

// String 返回脱敏后的 Cookie 描述，绝不包含明文 Value。
func (c Cookie) String() string {
	return fmt.Sprintf(
		"Cookie{domain=%s, subdomains=%t, path=%s, secure=%t, httpOnly=%t, expires=%d, name=%s, value=%s}",
		c.Domain, c.IncludeSubdomains, c.Path, c.Secure, c.HTTPOnly, c.Expires, c.Name, redactedValueText,
	)
}

// GoString 返回脱敏后的 Go 语法描述，绝不包含明文 Value。
func (c Cookie) GoString() string {
	return c.String()
}

type cookieKey struct {
	domain            string
	includeSubdomains bool
	path              string
	name              string
}

func (c Cookie) key() cookieKey {
	return cookieKey{
		domain:            c.Domain,
		includeSubdomains: c.IncludeSubdomains,
		path:              c.Path,
		name:              c.Name,
	}
}

// ParseCookies 自动识别并解析 Netscape cookies.txt（含 #HttpOnly_ 前缀）或 JSON 格式 Cookie。
// 空白或纯注释输入返回空切片且无错误；若超过体积/条目上限或存在非法字段则返回错误且绝不回显明文值。
func ParseCookies(data []byte) ([]Cookie, error) {
	if len(data) > MaxCookieFileBytes {
		return nil, fmt.Errorf("%w: %w: input size %d exceeds %d bytes", ErrInvalidCookieData, ErrCookieDataTooLarge, len(data), MaxCookieFileBytes)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, fmt.Errorf("%w: input contains NUL byte", ErrInvalidCookieData)
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("%w: input is not valid UTF-8", ErrInvalidCookieData)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '[' || trimmed[0] == '{' {
		return parseJSONCookies(trimmed)
	}
	return parseNetscapeCookies(string(data))
}

func parseNetscapeCookies(content string) ([]Cookie, error) {
	var out []Cookie
	indexByKey := make(map[cookieKey]int)
	rawEntries := 0
	lineNo := 0

	for rawLine := range strings.SplitSeq(content, "\n") {
		lineNo++
		line := strings.TrimSuffix(rawLine, "\r")
		if strings.IndexByte(line, '\r') >= 0 {
			return nil, fmt.Errorf("%w: netscape line %d contains stray CR character", ErrInvalidCookieData, lineNo)
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		httpOnly, body, isComment := stripNetscapeLinePrefix(line)
		if isComment {
			continue
		}
		rawEntries++
		if rawEntries > MaxCookieEntries {
			return nil, fmt.Errorf("%w: %w: netscape cookie count exceeds %d", ErrInvalidCookieData, ErrTooManyCookies, MaxCookieEntries)
		}
		c, err := parseNetscapeLine(body, httpOnly, lineNo)
		if err != nil {
			return nil, err
		}
		appendOrReplaceCookie(&out, indexByKey, c)
	}
	return out, nil
}

func stripNetscapeLinePrefix(line string) (httpOnly bool, body string, isComment bool) {
	if len(line) >= len(netscapeHTTPOnlyPrefix) && strings.EqualFold(line[:len(netscapeHTTPOnlyPrefix)], netscapeHTTPOnlyPrefix) {
		return true, line[len(netscapeHTTPOnlyPrefix):], false
	}
	trimmedLeft := strings.TrimLeft(line, " \t")
	if strings.HasPrefix(trimmedLeft, "#") {
		return false, "", true
	}
	return false, line, false
}

func parseNetscapeLine(line string, httpOnly bool, lineNo int) (Cookie, error) {
	parts := strings.Split(line, "\t")
	if len(parts) != 7 {
		return Cookie{}, fmt.Errorf("%w: netscape line %d expected 7 tab-separated fields, got %d", ErrInvalidCookieData, lineNo, len(parts))
	}
	includeSubdomains, err := parseNetscapeBool(parts[1], "includeSubdomains", lineNo)
	if err != nil {
		return Cookie{}, err
	}
	secure, err := parseNetscapeBool(parts[3], "secure", lineNo)
	if err != nil {
		return Cookie{}, err
	}
	expires, err := parseNetscapeExpiry(parts[4], lineNo)
	if err != nil {
		return Cookie{}, err
	}
	return buildValidatedCookie(rawCookieInput{
		domain:            parts[0],
		includeSubdomains: includeSubdomains,
		path:              parts[2],
		allowEmptyPath:    false,
		secure:            secure,
		httpOnly:          httpOnly,
		expires:           expires,
		name:              parts[5],
		value:             parts[6],
		location:          fmt.Sprintf("netscape line %d", lineNo),
	})
}

func parseNetscapeBool(raw, field string, lineNo int) (bool, error) {
	switch {
	case strings.EqualFold(raw, "TRUE"):
		return true, nil
	case strings.EqualFold(raw, "FALSE"):
		return false, nil
	default:
		return false, fmt.Errorf("%w: netscape line %d has invalid %s boolean", ErrInvalidCookieData, lineNo, field)
	}
}

func parseNetscapeExpiry(raw string, lineNo int) (int64, error) {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return 0, fmt.Errorf("%w: netscape line %d has invalid expiry", ErrInvalidCookieData, lineNo)
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%w: netscape line %d has invalid expiry", ErrInvalidCookieData, lineNo)
	}
	return n, nil
}

func parseJSONCookies(trimmed []byte) ([]Cookie, error) {
	items, err := extractJSONCookieItems(trimmed)
	if err != nil {
		return nil, err
	}
	if len(items) > MaxCookieEntries {
		return nil, fmt.Errorf("%w: %w: json cookie count %d exceeds %d", ErrInvalidCookieData, ErrTooManyCookies, len(items), MaxCookieEntries)
	}
	out := make([]Cookie, 0, len(items))
	indexByKey := make(map[cookieKey]int, len(items))
	for i, rawItem := range items {
		c, err := parseSingleJSONCookie(rawItem, i)
		if err != nil {
			return nil, err
		}
		appendOrReplaceCookie(&out, indexByKey, c)
	}
	return out, nil
}

func extractJSONCookieItems(trimmed []byte) ([]jsontext.Value, error) {
	if trimmed[0] == '[' {
		var items []jsontext.Value
		if err := jsonv2.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("%w: invalid json cookie array", ErrInvalidCookieData)
		}
		return items, nil
	}
	var obj map[string]jsontext.Value
	if err := jsonv2.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("%w: invalid json cookie object", ErrInvalidCookieData)
	}
	rawList, ok := lookupJSONFieldCaseInsensitive(obj, "cookies")
	if !ok {
		return nil, fmt.Errorf("%w: json cookie object missing \"cookies\" array", ErrInvalidCookieData)
	}
	if rawList.Kind() != '[' {
		return nil, fmt.Errorf("%w: json \"cookies\" field must be an array", ErrInvalidCookieData)
	}
	var items []jsontext.Value
	if err := jsonv2.Unmarshal(rawList, &items); err != nil {
		return nil, fmt.Errorf("%w: invalid json \"cookies\" array", ErrInvalidCookieData)
	}
	return items, nil
}

func lookupJSONFieldCaseInsensitive(obj map[string]jsontext.Value, want string) (jsontext.Value, bool) {
	if v, ok := obj[want]; ok {
		return v, true
	}
	for k, v := range obj {
		if strings.EqualFold(k, want) {
			return v, true
		}
	}
	return nil, false
}

type jsonCookieFields struct {
	domain               string
	hasDomain            bool
	path                 string
	name                 string
	hasName              bool
	value                string
	secure               bool
	httpOnly             bool
	hostOnly             bool
	hasHostOnly          bool
	includeSubdomains    bool
	hasIncludeSubdomains bool
	session              bool
	hasSession           bool
	expirationDate       jsontext.Value
	expires              jsontext.Value
	expiry               jsontext.Value
}

func parseSingleJSONCookie(rawItem jsontext.Value, idx int) (Cookie, error) {
	loc := fmt.Sprintf("json cookie[%d]", idx)
	if rawItem.Kind() != '{' {
		return Cookie{}, fmt.Errorf("%w: %s must be a JSON object", ErrInvalidCookieData, loc)
	}
	var obj map[string]jsontext.Value
	if err := jsonv2.Unmarshal(rawItem, &obj); err != nil || obj == nil {
		return Cookie{}, fmt.Errorf("%w: %s is malformed", ErrInvalidCookieData, loc)
	}
	fields, err := decodeJSONCookieFields(obj, loc)
	if err != nil {
		return Cookie{}, err
	}
	if !fields.hasDomain {
		return Cookie{}, fmt.Errorf("%w: %s missing domain", ErrInvalidCookieData, loc)
	}
	if !fields.hasName {
		return Cookie{}, fmt.Errorf("%w: %s missing name", ErrInvalidCookieData, loc)
	}
	includeSubdomains := deriveJSONIncludeSubdomains(fields)
	expires, err := deriveJSONExpiry(fields, loc)
	if err != nil {
		return Cookie{}, err
	}
	return buildValidatedCookie(rawCookieInput{
		domain:            fields.domain,
		includeSubdomains: includeSubdomains,
		path:              fields.path,
		allowEmptyPath:    true,
		secure:            fields.secure,
		httpOnly:          fields.httpOnly,
		expires:           expires,
		name:              fields.name,
		value:             fields.value,
		location:          loc,
	})
}

func decodeJSONCookieFields(obj map[string]jsontext.Value, loc string) (jsonCookieFields, error) {
	var f jsonCookieFields
	for key, val := range obj {
		if err := applyJSONCookieField(&f, strings.ToLower(key), val, loc); err != nil {
			return jsonCookieFields{}, err
		}
	}
	return f, nil
}

func applyJSONCookieField(f *jsonCookieFields, lowerKey string, val jsontext.Value, loc string) error {
	if val.Kind() == 'n' {
		return nil
	}
	switch lowerKey {
	case "domain":
		s, err := unmarshalJSONString(val, "domain", loc)
		if err != nil {
			return err
		}
		f.domain, f.hasDomain = s, true
	case "path":
		s, err := unmarshalJSONString(val, "path", loc)
		if err != nil {
			return err
		}
		f.path = s
	case "name":
		s, err := unmarshalJSONString(val, "name", loc)
		if err != nil {
			return err
		}
		f.name, f.hasName = s, true
	case "value":
		s, err := unmarshalJSONString(val, "value", loc)
		if err != nil {
			return err
		}
		f.value = s
	case "secure":
		b, err := unmarshalJSONBool(val, "secure", loc)
		if err != nil {
			return err
		}
		f.secure = b
	case "httponly", "http_only":
		b, err := unmarshalJSONBool(val, "httpOnly", loc)
		if err != nil {
			return err
		}
		f.httpOnly = b
	case "hostonly", "host_only":
		b, err := unmarshalJSONBool(val, "hostOnly", loc)
		if err != nil {
			return err
		}
		f.hostOnly, f.hasHostOnly = b, true
	case "includesubdomains", "include_subdomains":
		b, err := unmarshalJSONBool(val, "includeSubdomains", loc)
		if err != nil {
			return err
		}
		f.includeSubdomains, f.hasIncludeSubdomains = b, true
	case "session":
		b, err := unmarshalJSONBool(val, "session", loc)
		if err != nil {
			return err
		}
		f.session, f.hasSession = b, true
	case "expirationdate", "expiration_date":
		f.expirationDate = val
	case "expires":
		f.expires = val
	case "expiry":
		f.expiry = val
	}
	return nil
}

func unmarshalJSONString(val jsontext.Value, field, loc string) (string, error) {
	if val.Kind() != '"' {
		return "", fmt.Errorf("%w: %s field %q must be a string", ErrInvalidCookieData, loc, field)
	}
	var s string
	if err := jsonv2.Unmarshal(val, &s); err != nil {
		return "", fmt.Errorf("%w: %s field %q is invalid string", ErrInvalidCookieData, loc, field)
	}
	return s, nil
}

func unmarshalJSONBool(val jsontext.Value, field, loc string) (bool, error) {
	if val.Kind() != 't' && val.Kind() != 'f' {
		return false, fmt.Errorf("%w: %s field %q must be a boolean", ErrInvalidCookieData, loc, field)
	}
	var b bool
	if err := jsonv2.Unmarshal(val, &b); err != nil {
		return false, fmt.Errorf("%w: %s field %q is invalid boolean", ErrInvalidCookieData, loc, field)
	}
	return b, nil
}

func deriveJSONIncludeSubdomains(f jsonCookieFields) bool {
	if f.hasHostOnly {
		return !f.hostOnly
	}
	if f.hasIncludeSubdomains {
		return f.includeSubdomains
	}
	return strings.HasPrefix(f.domain, ".")
}

func deriveJSONExpiry(f jsonCookieFields, loc string) (int64, error) {
	if f.hasSession && f.session {
		return 0, nil
	}
	if len(f.expirationDate) > 0 {
		return parseJSONExpiryValue(f.expirationDate, false, loc)
	}
	if len(f.expires) > 0 {
		// 兼容 Chrome DevTools / Playwright 导出：expires == -1 表示会话 Cookie。
		allowNegOneSession := !f.hasSession
		return parseJSONExpiryValue(f.expires, allowNegOneSession, loc)
	}
	if len(f.expiry) > 0 {
		return parseJSONExpiryValue(f.expiry, false, loc)
	}
	return 0, nil
}

func parseJSONExpiryValue(val jsontext.Value, allowNegOneSession bool, loc string) (int64, error) {
	switch val.Kind() {
	case 'n':
		return 0, nil
	case '0':
		var num float64
		if err := jsonv2.Unmarshal(val, &num); err != nil {
			return 0, fmt.Errorf("%w: %s has invalid expiry number", ErrInvalidCookieData, loc)
		}
		return normalizeExpiryFloat(num, allowNegOneSession, loc)
	case '"':
		var s string
		if err := jsonv2.Unmarshal(val, &s); err != nil {
			return 0, fmt.Errorf("%w: %s has invalid expiry string", ErrInvalidCookieData, loc)
		}
		return parseJSONExpiryString(s, allowNegOneSession, loc)
	default:
		return 0, fmt.Errorf("%w: %s has unsupported expiry type", ErrInvalidCookieData, loc)
	}
}

func parseJSONExpiryString(raw string, allowNegOneSession bool, loc string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	if num, err := strconv.ParseFloat(s, 64); err == nil {
		return normalizeExpiryFloat(num, allowNegOneSession, loc)
	}
	for _, layout := range []string{time.RFC3339, time.RFC1123, time.RFC1123Z, time.RFC850, time.ANSIC} {
		if ts, err := time.Parse(layout, s); err == nil {
			unix := ts.Unix()
			if unix <= 0 {
				// 历史零点及之前时间按已过期处理，绝不误转为 0（会话 Cookie）。
				return 1, nil
			}
			return unix, nil
		}
	}
	return 0, fmt.Errorf("%w: %s has invalid expiry format", ErrInvalidCookieData, loc)
}

func normalizeExpiryFloat(num float64, allowNegOneSession bool, loc string) (int64, error) {
	if math.IsNaN(num) || math.IsInf(num, 0) {
		return 0, fmt.Errorf("%w: %s has non-finite expiry", ErrInvalidCookieData, loc)
	}
	if num == 0 {
		return 0, nil
	}
	if allowNegOneSession && num == -1 {
		return 0, nil
	}
	if num < 0 || num > maxReasonableMillis {
		return 0, fmt.Errorf("%w: %s has out-of-range expiry", ErrInvalidCookieData, loc)
	}
	if num >= millisThreshold {
		num = math.Floor(num / 1000)
	} else {
		num = math.Floor(num)
	}
	if num < 1 {
		// 原值处于 (0, 1) 区间，向下取整为 0 时必须按已过期（1）处理，绝不误转为 0（会话 Cookie）。
		return 1, nil
	}
	return int64(num), nil
}

type rawCookieInput struct {
	domain            string
	includeSubdomains bool
	path              string
	allowEmptyPath    bool
	secure            bool
	httpOnly          bool
	expires           int64
	name              string
	value             string
	location          string
}

func buildValidatedCookie(in rawCookieInput) (Cookie, error) {
	domain, includeSubdomains, err := normalizeCookieDomain(in.domain, in.includeSubdomains, in.location)
	if err != nil {
		return Cookie{}, err
	}
	path, err := normalizeCookiePath(in.path, in.allowEmptyPath, in.location)
	if err != nil {
		return Cookie{}, err
	}
	if err := validateCookieName(in.name, in.location); err != nil {
		return Cookie{}, err
	}
	if err := validateCookieValue(in.value, in.location); err != nil {
		return Cookie{}, err
	}
	if in.expires < 0 {
		return Cookie{}, fmt.Errorf("%w: %s has negative expiry", ErrInvalidCookieData, in.location)
	}
	return Cookie{
		Domain:            domain,
		IncludeSubdomains: includeSubdomains,
		Path:              path,
		Secure:            in.secure,
		HTTPOnly:          in.httpOnly,
		Expires:           in.expires,
		Name:              in.name,
		Value:             secret.New(in.value),
	}, nil
}

func normalizeStoredCookie(c Cookie, idx int) (Cookie, error) {
	loc := fmt.Sprintf("cookie[%d]", idx)
	plain, ok := c.Value.Reveal()
	if !ok {
		return Cookie{}, fmt.Errorf("%w: %s has uninitialized value box", ErrInvalidCookieData, loc)
	}
	return buildValidatedCookie(rawCookieInput{
		domain:            c.Domain,
		includeSubdomains: c.IncludeSubdomains,
		path:              c.Path,
		allowEmptyPath:    false,
		secure:            c.Secure,
		httpOnly:          c.HTTPOnly,
		expires:           c.Expires,
		name:              c.Name,
		value:             plain,
		location:          loc,
	})
}

func normalizeCookieDomain(raw string, includeSubdomains bool, loc string) (string, bool, error) {
	if raw == "" || hasControlOrSpace(raw) {
		return "", false, fmt.Errorf("%w: %s has invalid domain", ErrInvalidCookieData, loc)
	}
	// 处理方括号包裹的 IPv6 字面量（禁止子域通配）。
	if strings.HasPrefix(raw, "[") || strings.HasSuffix(raw, "]") {
		if !strings.HasPrefix(raw, "[") || !strings.HasSuffix(raw, "]") {
			return "", false, fmt.Errorf("%w: %s has malformed bracketed domain", ErrInvalidCookieData, loc)
		}
		addr := parseIPNoZone(raw[1 : len(raw)-1])
		if !addr.IsValid() {
			return "", false, fmt.Errorf("%w: %s has invalid IPv6 domain", ErrInvalidCookieData, loc)
		}
		return addr.String(), false, nil
	}
	// 仅允许剥离单个前导点号（Netscape / RFC 6265 约定）。
	d := strings.TrimPrefix(raw, ".")
	if d == "" || strings.HasPrefix(d, ".") || strings.HasSuffix(d, ".") {
		return "", false, fmt.Errorf("%w: %s has invalid domain", ErrInvalidCookieData, loc)
	}
	// IP 字面量（IPv4 / IPv6）强制仅精确匹配，严禁子域通配。
	if addr := parseIPNoZone(d); addr.IsValid() {
		return addr.String(), false, nil
	}
	d = strings.ToLower(d)
	if !isValidDNSName(d) {
		return "", false, fmt.Errorf("%w: %s has invalid domain hostname", ErrInvalidCookieData, loc)
	}
	// 单标签域防护：除 localhost 精确匹配外，拒绝所有无点号域名及单标签子域通配。
	if !strings.Contains(d, ".") {
		if d == "localhost" && !includeSubdomains {
			return d, false, nil
		}
		return "", false, fmt.Errorf("%w: %s single-label domain is forbidden", ErrInvalidCookieData, loc)
	}
	return d, includeSubdomains, nil
}

func normalizeCookiePath(raw string, allowEmpty bool, loc string) (string, error) {
	if raw == "" {
		if allowEmpty {
			return "/", nil
		}
		return "", fmt.Errorf("%w: %s has empty path", ErrInvalidCookieData, loc)
	}
	if raw[0] != '/' || hasASCIIControl(raw) || strings.IndexByte(raw, ';') >= 0 {
		return "", fmt.Errorf("%w: %s has invalid path", ErrInvalidCookieData, loc)
	}
	return raw, nil
}

func validateCookieName(name, loc string) error {
	if name == "" {
		return fmt.Errorf("%w: %s has empty name", ErrInvalidCookieData, loc)
	}
	for i := range len(name) {
		if !isCookieTokenByte(name[i]) {
			return fmt.Errorf("%w: %s has invalid cookie name character", ErrInvalidCookieData, loc)
		}
	}
	return nil
}

func validateCookieValue(value, loc string) error {
	if hasASCIIControl(value) || strings.IndexByte(value, ';') >= 0 {
		return fmt.Errorf("%w: %s has invalid cookie value character", ErrInvalidCookieData, loc)
	}
	return nil
}

func appendOrReplaceCookie(dst *[]Cookie, indexByKey map[cookieKey]int, c Cookie) {
	k := c.key()
	if idx, exists := indexByKey[k]; exists {
		(*dst)[idx] = c
		return
	}
	indexByKey[k] = len(*dst)
	*dst = append(*dst, c)
}

func parseIPNoZone(raw string) netip.Addr {
	if raw == "" {
		return netip.Addr{}
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}
	}
	return addr.Unmap()
}

func isValidDNSName(s string) bool {
	if len(s) == 0 || len(s) > maxHostnameBytes {
		return false
	}
	start := 0
	for i := 0; i <= len(s); i++ {
		if i < len(s) && s[i] != '.' {
			continue
		}
		label := s[start:i]
		if !isValidDNSLabel(label) {
			return false
		}
		start = i + 1
	}
	return true
}

func isValidDNSLabel(label string) bool {
	if len(label) == 0 || len(label) > maxDomainLabelBytes {
		return false
	}
	if label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := range len(label) {
		b := label[i]
		if (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-' {
			continue
		}
		return false
	}
	return true
}

func isCookieTokenByte(b byte) bool {
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	default:
		return false
	}
}

func hasASCIIControl(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func hasControlOrSpace(s string) bool {
	for i := range len(s) {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
