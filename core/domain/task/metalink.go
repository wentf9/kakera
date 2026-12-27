package task

import (
	"bytes"
	"cmp"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
)

const (
	// MaxMetalinkBytes 限制单个 Metalink 文档的最大字节数（2 MiB）。
	MaxMetalinkBytes = 2 << 20
	// MaxMetalinkFiles 限制单个 Metalink 文档允许包含的最大文件条目数。
	MaxMetalinkFiles = 256
	// MaxMetalinkURLsPerFile 限制单个文件条目允许包含的最大镜像 URL 数。
	MaxMetalinkURLsPerFile = 64

	defaultMetalinkPriority = 1_000_000
	maxMetalinkV4Priority   = 999_999
	maxMetalinkV3Preference = 100
	maxMetalinkXMLDepth     = 32
	maxMetalinkXMLTokens    = 200_000

	metalinkV4Namespace = "urn:ietf:params:xml:ns:metalink"
	metalinkV3Namespace = "http://www.metalinker.org/"
)

// ErrInvalidMetalink 表示 Metalink（v4/v3）文档格式非法、超限或违反安全约束。
var ErrInvalidMetalink = errors.New("task: invalid metalink")

// MetalinkURL 表示 Metalink 文件条目中的单个镜像地址及其归一化优先级。
type MetalinkURL struct {
	URI      string
	Priority int    // 归一化排序权重：数值越小优先级越高（v4 priority 升序；v3 preference 反转）
	Location string // 可选镜像地理位置标签
}

// MetalinkFile 表示 Metalink 文档解析出的单个待下载文件条目。
type MetalinkFile struct {
	Name     string                            // 原始相对路径（校验无 NUL/控制符/绝对路径/.. 穿越/保留名）
	Size     algebraic.Option[int64]           // 可选声明字节数
	Checksum algebraic.Option[option.Checksum] // 选取最强受支持摘要算法（sha-512 > sha-384 > sha-256 > sha-224 > sha-1 > md5）
	URLs     []MetalinkURL                     // 仅保留合法 http/https/ftp/ftps URI，按优先级稳定排序
}

// MetalinkMeta 表示解析后的 Metalink v3/v4 元信息。
type MetalinkMeta struct {
	Version int // 3 或 4
	Files   []MetalinkFile
}

// SelectProtocolMirrorURIs 从当前文件按优先级排序的镜像中，
// 提取最高优先级镜像所属协议组（HTTP/HTTPS 或 FTP/FTPS）的全部同协议镜像 URI（去重保序）。
func (f MetalinkFile) SelectProtocolMirrorURIs() []string {
	if len(f.URLs) == 0 {
		return nil
	}
	targetGroup := metalinkSchemeGroup(f.URLs[0].URI)
	if targetGroup == "" {
		return nil
	}
	out := make([]string, 0, len(f.URLs))
	seen := make(map[string]struct{}, len(f.URLs))
	for _, u := range f.URLs {
		if metalinkSchemeGroup(u.URI) != targetGroup {
			continue
		}
		if _, dup := seen[u.URI]; dup {
			continue
		}
		seen[u.URI] = struct{}{}
		out = append(out, u.URI)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ParseMetalinkMeta 解析并严格校验 Metalink v4（RFC 5854）或 Metalink v3 XML 文档。
// 解析过程强制禁用实体扩展与 DOCTYPE 指令（防 XXE / Billion Laughs），并对文件路径执行跨平台安全校验。
func ParseMetalinkMeta(data []byte) (*MetalinkMeta, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty metalink document", ErrInvalidMetalink)
	}
	if len(data) > MaxMetalinkBytes {
		return nil, fmt.Errorf("%w: size %d exceeds maximum %d bytes", ErrInvalidMetalink, len(data), MaxMetalinkBytes)
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("%w: document is not valid UTF-8", ErrInvalidMetalink)
	}

	p := &metalinkParser{
		dec:       newSafeMetalinkDecoder(data),
		seenNames: make(map[string]struct{}),
	}
	return p.parse()
}

func newSafeMetalinkDecoder(data []byte) *xml.Decoder {
	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	// 空映射禁用所有非内置 XML 实体，彻底杜绝 XXE 与实体放大攻击。
	dec.Entity = map[string]string{}
	return dec
}

type metalinkParser struct {
	dec       *xml.Decoder
	tokens    int
	version   int
	files     []MetalinkFile
	seenNames map[string]struct{}
}

func (p *metalinkParser) nextToken() (xml.Token, error) {
	p.tokens++
	if p.tokens > maxMetalinkXMLTokens {
		return nil, fmt.Errorf("%w: xml token count exceeds limit %d", ErrInvalidMetalink, maxMetalinkXMLTokens)
	}
	tok, err := p.dec.Token()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.EOF
		}
		return nil, fmt.Errorf("%w: xml decode: %w", ErrInvalidMetalink, err)
	}
	// 严格拒绝任何 XML 指令（如 <!DOCTYPE ...> / <!ENTITY ...>），防止 XXE 与 Billion Laughs。
	if _, isDirective := tok.(xml.Directive); isDirective {
		return nil, fmt.Errorf("%w: xml directive (DOCTYPE/ENTITY) is forbidden", ErrInvalidMetalink)
	}
	return tok, nil
}

func (p *metalinkParser) parse() (*MetalinkMeta, error) {
	rootStart, err := p.readRootStart()
	if err != nil {
		return nil, err
	}
	if err := p.parseRootChildren(rootStart); err != nil {
		return nil, err
	}
	if err := p.ensureNoTrailingContent(); err != nil {
		return nil, err
	}
	if len(p.files) == 0 {
		return nil, fmt.Errorf("%w: metalink contains no file entries", ErrInvalidMetalink)
	}
	if err := p.ensureNoDirConflicts(); err != nil {
		return nil, err
	}
	if p.version == 0 {
		p.version = 4
	}
	return &MetalinkMeta{
		Version: p.version,
		Files:   p.files,
	}, nil
}

func (p *metalinkParser) ensureNoDirConflicts() error {
	seenDirs := make(map[string]struct{})
	for _, f := range p.files {
		segs := strings.Split(f.Name, "/")
		if len(segs) <= 1 {
			continue
		}
		var b strings.Builder
		for i := range len(segs) - 1 {
			if i > 0 {
				b.WriteByte('/')
			}
			b.WriteString(strings.ToLower(segs[i]))
			seenDirs[b.String()] = struct{}{}
		}
	}
	for _, f := range p.files {
		if _, conflict := seenDirs[strings.ToLower(f.Name)]; conflict {
			return fmt.Errorf("%w: file name %q conflicts with directory path", ErrInvalidMetalink, f.Name)
		}
	}
	return nil
}

func (p *metalinkParser) readRootStart() (xml.StartElement, error) {
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return xml.StartElement{}, fmt.Errorf("%w: missing root <metalink> element", ErrInvalidMetalink)
		}
		if err != nil {
			return xml.StartElement{}, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local != "metalink" {
				return xml.StartElement{}, fmt.Errorf("%w: unexpected root element <%s>", ErrInvalidMetalink, t.Name.Local)
			}
			p.version = detectMetalinkRootVersion(t)
			return t, nil
		case xml.CharData:
			if len(bytes.TrimSpace(t)) > 0 {
				return xml.StartElement{}, fmt.Errorf("%w: unexpected text before root element", ErrInvalidMetalink)
			}
		case xml.Comment, xml.ProcInst:
		}
	}
}

func detectMetalinkRootVersion(root xml.StartElement) int {
	if root.Name.Space == metalinkV4Namespace {
		return 4
	}
	if root.Name.Space == metalinkV3Namespace {
		return 3
	}
	for _, attr := range root.Attr {
		if attr.Name.Local == "version" {
			v := strings.TrimSpace(attr.Value)
			if strings.HasPrefix(v, "3") {
				return 3
			}
			if strings.HasPrefix(v, "4") {
				return 4
			}
		}
	}
	return 0
}

func (p *metalinkParser) parseRootChildren(_ xml.StartElement) error {
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: unexpected EOF inside <metalink>", ErrInvalidMetalink)
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return nil
		case xml.StartElement:
			if err := p.handleRootChildStart(t); err != nil {
				return err
			}
		}
	}
}

func (p *metalinkParser) handleRootChildStart(se xml.StartElement) error {
	switch se.Name.Local {
	case "file":
		if p.version == 0 || p.version == 4 {
			p.version = 4
			return p.parseFileElement(se, 2)
		}
	case "files":
		if p.version == 0 || p.version == 3 {
			p.version = 3
			return p.parseV3FilesContainer(2)
		}
	}
	return p.skipElement(2)
}

func (p *metalinkParser) parseV3FilesContainer(depth int) error {
	if depth > maxMetalinkXMLDepth {
		return fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMetalink, maxMetalinkXMLDepth)
	}
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: unexpected EOF inside <files>", ErrInvalidMetalink)
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return nil
		case xml.StartElement:
			if t.Name.Local == "file" {
				if err := p.parseFileElement(t, depth+1); err != nil {
					return err
				}
				continue
			}
			if err := p.skipElement(depth + 1); err != nil {
				return err
			}
		}
	}
}

type metalinkFileBuilder struct {
	name       string
	size       algebraic.Option[int64]
	hashes     map[option.ChecksumAlgorithm]option.Checksum
	urls       []MetalinkURL
	isV3       bool
	hasSizeTag bool
}

func (p *metalinkParser) parseFileElement(start xml.StartElement, depth int) error {
	if depth > maxMetalinkXMLDepth {
		return fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMetalink, maxMetalinkXMLDepth)
	}
	if len(p.files) >= MaxMetalinkFiles {
		return fmt.Errorf("%w: file count exceeds maximum %d", ErrInvalidMetalink, MaxMetalinkFiles)
	}
	name, ok := getXMLAttr(start.Attr, "name")
	if !ok {
		return fmt.Errorf("%w: <file> missing required name attribute", ErrInvalidMetalink)
	}
	if err := validateMetalinkFileName(name); err != nil {
		return err
	}
	normNameKey := strings.ToLower(name)
	if _, dup := p.seenNames[normNameKey]; dup {
		return fmt.Errorf("%w: duplicate file name %q", ErrInvalidMetalink, name)
	}

	fb := &metalinkFileBuilder{
		name:   name,
		hashes: make(map[option.ChecksumAlgorithm]option.Checksum),
		isV3:   p.version == 3,
	}
	if err := p.parseFileChildren(fb, depth); err != nil {
		return err
	}
	if len(fb.urls) == 0 {
		return fmt.Errorf("%w: file %q has no supported http/https/ftp/ftps mirror URLs", ErrInvalidMetalink, name)
	}
	slices.SortStableFunc(fb.urls, func(a, b MetalinkURL) int {
		return cmp.Compare(a.Priority, b.Priority)
	})
	p.seenNames[normNameKey] = struct{}{}
	p.files = append(p.files, MetalinkFile{
		Name:     fb.name,
		Size:     fb.size,
		Checksum: pickStrongestChecksum(fb.hashes),
		URLs:     fb.urls,
	})
	return nil
}

func (p *metalinkParser) parseFileChildren(fb *metalinkFileBuilder, depth int) error {
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: unexpected EOF inside <file>", ErrInvalidMetalink)
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return nil
		case xml.StartElement:
			if err := p.handleFileChildStart(fb, t, depth+1); err != nil {
				return err
			}
		}
	}
}

func (p *metalinkParser) handleFileChildStart(fb *metalinkFileBuilder, start xml.StartElement, depth int) error {
	switch start.Name.Local {
	case "size":
		return p.parseSizeElement(fb, depth)
	case "hash":
		if !fb.isV3 {
			return p.parseHashElement(fb, start, depth)
		}
		return p.skipElement(depth)
	case "url":
		if !fb.isV3 {
			return p.parseURLElement(fb, start, depth)
		}
		return p.skipElement(depth)
	case "verification":
		if fb.isV3 {
			return p.parseV3Verification(fb, depth)
		}
		return p.skipElement(depth)
	case "resources":
		if fb.isV3 {
			return p.parseV3Resources(fb, depth)
		}
		return p.skipElement(depth)
	default:
		// 显式跳过 <pieces>、<metaurl>、<signature> 等非整文件哈希/非直连镜像元素。
		return p.skipElement(depth)
	}
}

func (p *metalinkParser) parseV3Verification(fb *metalinkFileBuilder, depth int) error {
	if depth > maxMetalinkXMLDepth {
		return fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMetalink, maxMetalinkXMLDepth)
	}
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: unexpected EOF inside <verification>", ErrInvalidMetalink)
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return nil
		case xml.StartElement:
			if t.Name.Local == "hash" {
				if err := p.parseHashElement(fb, t, depth+1); err != nil {
					return err
				}
				continue
			}
			// 跳过 <pieces> 内的分片哈希及其他校验扩展元素。
			if err := p.skipElement(depth + 1); err != nil {
				return err
			}
		}
	}
}

func (p *metalinkParser) parseV3Resources(fb *metalinkFileBuilder, depth int) error {
	if depth > maxMetalinkXMLDepth {
		return fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMetalink, maxMetalinkXMLDepth)
	}
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: unexpected EOF inside <resources>", ErrInvalidMetalink)
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return nil
		case xml.StartElement:
			if t.Name.Local == "url" {
				if err := p.parseURLElement(fb, t, depth+1); err != nil {
					return err
				}
				continue
			}
			if err := p.skipElement(depth + 1); err != nil {
				return err
			}
		}
	}
}

func (p *metalinkParser) parseSizeElement(fb *metalinkFileBuilder, depth int) error {
	raw, err := p.readElementText(depth)
	if err != nil {
		return err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n < 0 {
		return fmt.Errorf("%w: invalid <size> value %q", ErrInvalidMetalink, raw)
	}
	if prev, has := fb.size.Get(); has && prev != n {
		return fmt.Errorf("%w: conflicting <size> values %d and %d", ErrInvalidMetalink, prev, n)
	}
	fb.size = algebraic.Some(n)
	fb.hasSizeTag = true
	return nil
}

func (p *metalinkParser) parseHashElement(fb *metalinkFileBuilder, start xml.StartElement, depth int) error {
	rawText, err := p.readElementText(depth)
	if err != nil {
		return err
	}
	rawType, _ := getXMLAttr(start.Attr, "type")
	normAlgo, supported := normalizeMetalinkHashType(rawType)
	if !supported {
		// 忽略不受支持的摘要类型（如 pgp/ed2k/tiger），避免破坏合法文档兼容。
		return nil
	}
	hexVal := strings.TrimSpace(rawText)
	cs, err := option.ParseChecksum(normAlgo + "=" + hexVal)
	if err != nil {
		return fmt.Errorf("%w: invalid %s hash for %q: %w", ErrInvalidMetalink, normAlgo, fb.name, err)
	}
	if prev, dup := fb.hashes[cs.Algorithm()]; dup && !prev.Equal(cs) {
		return fmt.Errorf("%w: conflicting %s hashes for %q", ErrInvalidMetalink, normAlgo, fb.name)
	}
	fb.hashes[cs.Algorithm()] = cs
	return nil
}

func (p *metalinkParser) parseURLElement(fb *metalinkFileBuilder, start xml.StartElement, depth int) error {
	rawText, err := p.readElementText(depth)
	if err != nil {
		return err
	}
	if fb.isV3 {
		if urlType, ok := getXMLAttr(start.Attr, "type"); ok {
			t := strings.ToLower(strings.TrimSpace(urlType))
			if t != "" && !isSupportedMetalinkScheme(t) {
				// 忽略 bittorrent/rsync 等非直连镜像条目。
				return nil
			}
		}
	}
	rawURI := strings.TrimSpace(rawText)
	if rawURI == "" {
		return nil
	}
	if hasASCIIControlChar(rawURI) {
		return fmt.Errorf("%w: mirror URL contains control character", ErrInvalidMetalink)
	}
	parsedURI, err := url.Parse(rawURI)
	if err != nil {
		return fmt.Errorf("%w: malformed mirror URL: %w", ErrInvalidMetalink, err)
	}
	scheme := strings.ToLower(parsedURI.Scheme)
	if !isSupportedMetalinkScheme(scheme) {
		// 忽略非 http/https/ftp/ftps 协议镜像。
		return nil
	}
	if parsedURI.Host == "" || parsedURI.Hostname() == "" || strings.ContainsAny(rawURI, " \t") {
		return fmt.Errorf("%w: invalid %s mirror URL host", ErrInvalidMetalink, scheme)
	}

	prio, err := parseMetalinkURLPriority(start.Attr, fb.isV3)
	if err != nil {
		return err
	}
	loc, _ := getXMLAttr(start.Attr, "location")
	loc = strings.TrimSpace(loc)
	if hasASCIIControlChar(loc) {
		return fmt.Errorf("%w: mirror location contains control character", ErrInvalidMetalink)
	}
	if len(fb.urls) >= MaxMetalinkURLsPerFile {
		return fmt.Errorf("%w: file %q URL count exceeds maximum %d", ErrInvalidMetalink, fb.name, MaxMetalinkURLsPerFile)
	}
	fb.urls = append(fb.urls, MetalinkURL{
		URI:      rawURI,
		Priority: prio,
		Location: loc,
	})
	return nil
}

func parseMetalinkURLPriority(attrs []xml.Attr, isV3 bool) (int, error) {
	if isV3 {
		raw, ok := getXMLAttr(attrs, "preference")
		if !ok || strings.TrimSpace(raw) == "" {
			return defaultMetalinkPriority, nil
		}
		pref, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil || pref < 0 || pref > maxMetalinkV3Preference {
			return 0, fmt.Errorf("%w: invalid v3 preference %q", ErrInvalidMetalink, raw)
		}
		// v3 preference 范围为 [0, 100]（越高越优先），反转为升序权重 [1, 101]。
		return maxMetalinkV3Preference - pref + 1, nil
	}
	raw, ok := getXMLAttr(attrs, "priority")
	if !ok || strings.TrimSpace(raw) == "" {
		return defaultMetalinkPriority, nil
	}
	prio, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || prio < 1 || prio > maxMetalinkV4Priority {
		return 0, fmt.Errorf("%w: invalid v4 priority %q", ErrInvalidMetalink, raw)
	}
	return prio, nil
}

func (p *metalinkParser) readElementText(depth int) (string, error) {
	if depth > maxMetalinkXMLDepth {
		return "", fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMetalink, maxMetalinkXMLDepth)
	}
	var b strings.Builder
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return "", fmt.Errorf("%w: unexpected EOF inside text element", ErrInvalidMetalink)
		}
		if err != nil {
			return "", err
		}
		switch t := tok.(type) {
		case xml.EndElement:
			return b.String(), nil
		case xml.CharData:
			b.Write(t)
		case xml.StartElement:
			return "", fmt.Errorf("%w: unexpected nested element <%s>", ErrInvalidMetalink, t.Name.Local)
		}
	}
}

func (p *metalinkParser) skipElement(depth int) error {
	if depth > maxMetalinkXMLDepth {
		return fmt.Errorf("%w: xml nesting depth exceeds %d", ErrInvalidMetalink, maxMetalinkXMLDepth)
	}
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: unexpected EOF while skipping element", ErrInvalidMetalink)
		}
		if err != nil {
			return err
		}
		switch tok.(type) {
		case xml.EndElement:
			return nil
		case xml.StartElement:
			if err := p.skipElement(depth + 1); err != nil {
				return err
			}
		}
	}
}

func (p *metalinkParser) ensureNoTrailingContent() error {
	for {
		tok, err := p.nextToken()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.CharData:
			if len(bytes.TrimSpace(t)) > 0 {
				return fmt.Errorf("%w: unexpected trailing text after </metalink>", ErrInvalidMetalink)
			}
		case xml.Comment, xml.ProcInst:
		default:
			return fmt.Errorf("%w: unexpected trailing XML token after </metalink>", ErrInvalidMetalink)
		}
	}
}

// validateMetalinkFileName 对 Metalink 文件相对路径执行跨平台安全校验，拒绝路径穿越、反斜杠、控制符与保留名。
func validateMetalinkFileName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: empty file name", ErrInvalidMetalink)
	}
	if strings.ContainsRune(name, '\\') {
		return fmt.Errorf("%w: file name %q must not contain backslash", ErrInvalidMetalink, name)
	}
	if hasASCIIControlChar(name) {
		return fmt.Errorf("%w: file name %q contains control character", ErrInvalidMetalink, name)
	}
	if _, err := pathalg.ParseLocalRootedDestFor(name, pathalg.LocalPathFlavorPOSIX); err != nil {
		return fmt.Errorf("%w: invalid file name %q: %w", ErrInvalidMetalink, name, err)
	}
	if _, err := pathalg.ParseLocalRootedDestFor(name, pathalg.LocalPathFlavorWindows); err != nil {
		return fmt.Errorf("%w: invalid file name %q: %w", ErrInvalidMetalink, name, err)
	}
	return nil
}

func getXMLAttr(attrs []xml.Attr, local string) (string, bool) {
	for _, a := range attrs {
		if a.Name.Local == local {
			return a.Value, true
		}
	}
	return "", false
}

func normalizeMetalinkHashType(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "sha-512", "sha512":
		return "sha-512", true
	case "sha-384", "sha384":
		return "sha-384", true
	case "sha-256", "sha256":
		return "sha-256", true
	case "sha-224", "sha224":
		return "sha-224", true
	case "sha-1", "sha1":
		return "sha-1", true
	case "md5":
		return "md5", true
	default:
		return "", false
	}
}

func pickStrongestChecksum(hashes map[option.ChecksumAlgorithm]option.Checksum) algebraic.Option[option.Checksum] {
	order := []option.ChecksumAlgorithm{
		option.ChecksumSHA512,
		option.ChecksumSHA384,
		option.ChecksumSHA256,
		option.ChecksumSHA224,
		option.ChecksumSHA1,
		option.ChecksumMD5,
	}
	for _, algo := range order {
		if cs, ok := hashes[algo]; ok && cs.IsValid() {
			return algebraic.Some(cs)
		}
	}
	return algebraic.None[option.Checksum]()
}

func isSupportedMetalinkScheme(scheme string) bool {
	switch scheme {
	case "http", "https", "ftp", "ftps":
		return true
	default:
		return false
	}
}

func metalinkSchemeGroup(rawURI string) string {
	u, err := url.Parse(rawURI)
	if err != nil {
		return ""
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return "http"
	case "ftp", "ftps":
		return "ftp"
	default:
		return ""
	}
}
