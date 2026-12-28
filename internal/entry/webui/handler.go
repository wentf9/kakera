package webui

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/wentf9/kakera/internal/routeprefix"
)

const (
	defaultIndexFile              = "index.html"
	defaultTitleTag               = "<title>Kakera</title>"
	defaultBrandTag               = `<h1 id="brand-title">Kakera</h1>`
	maxAssetPathLen               = 512
	embeddedContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; " +
		"img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; " +
		"frame-ancestors 'self'; form-action 'self'"
)

var (
	ErrInvalidConfig  = errors.New("webui: invalid config")
	ErrHandlerInvalid = errors.New("webui: handler is not initialized")

	errInvalidRequestPath = errors.New("webui: invalid request path")
)

//go:embed assets
var embeddedAssets embed.FS

func openEmbeddedAssets() (fs.FS, error) {
	sub, err := fs.Sub(embeddedAssets, "assets")
	if err != nil {
		return nil, fmt.Errorf("%w: open embedded assets: %w", ErrInvalidConfig, err)
	}
	return sub, nil
}

var _ http.Handler = (*Handler)(nil)

type Config struct {
	ExternalFS    fs.FS
	Title         string
	DefaultLocale string
}

//kakera:opaque
//kakera:failclosed
type Handler struct {
	rootFS        fs.FS
	embeddedIndex []byte
	locales       *localeRegistry
	defaultLocale LocaleInfo
	isExternal    bool
	initialized   bool
}

func NewHandler(cfg Config) (*Handler, error) {
	if err := validateTitle(cfg.Title); err != nil {
		return nil, err
	}
	if err := validateDefaultLocaleInput(cfg.DefaultLocale); err != nil {
		return nil, err
	}
	if cfg.ExternalFS != nil {
		return &Handler{
			rootFS:      cfg.ExternalFS,
			isExternal:  true,
			initialized: true,
		}, nil
	}
	sub, err := openEmbeddedAssets()
	if err != nil {
		return nil, err
	}
	reg, err := loadLocaleRegistry(sub)
	if err != nil {
		return nil, err
	}
	defaultLoc := reg.defaultLocale
	if rawLocale := strings.TrimSpace(cfg.DefaultLocale); rawLocale != "" {
		matched, ok := reg.matchTag(rawLocale)
		if !ok {
			return nil, fmt.Errorf("%w: unsupported default locale %q", ErrInvalidConfig, rawLocale)
		}
		defaultLoc = matched
		reg.defaultLocale = matched
	}
	indexBytes, err := fs.ReadFile(sub, defaultIndexFile)
	if err != nil {
		return nil, fmt.Errorf("%w: read embedded %s: %w", ErrInvalidConfig, defaultIndexFile, err)
	}
	if err := validateEmbeddedIndexTemplate(indexBytes); err != nil {
		return nil, err
	}
	if title := strings.TrimSpace(cfg.Title); title != "" {
		indexBytes = applyEmbeddedTitle(indexBytes, title)
	}
	return &Handler{
		rootFS:        sub,
		embeddedIndex: indexBytes,
		locales:       reg,
		defaultLocale: defaultLoc,
		initialized:   true,
	}, nil
}

func (h *Handler) IsValid() bool {
	return h != nil && h.initialized && h.rootFS != nil
}

func (h *Handler) SupportedLocales() []LocaleInfo {
	if !h.IsValid() || h.isExternal {
		return nil
	}
	return h.locales.cloneLocales()
}

func (h *Handler) DefaultLocale() string {
	if !h.IsValid() || h.isExternal {
		return ""
	}
	return h.defaultLocale.Code
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	setSecurityHeaders(w)
	if !h.IsValid() {
		writeStatusText(w, r, http.StatusServiceUnavailable, ErrHandlerInvalid.Error())
		return
	}
	if !h.isExternal {
		setEmbeddedCSPHeaders(w)
	}
	if r == nil || r.URL == nil {
		writeStatusText(w, r, http.StatusBadRequest, http.StatusText(http.StatusBadRequest))
		return
	}

	cleaned, err := cleanRequestPath(r.URL.Path, r.URL.RawPath)
	if err != nil {
		writeStatusText(w, r, http.StatusBadRequest, http.StatusText(http.StatusBadRequest))
		return
	}
	if isReservedPath(cleaned) {
		writeStatusText(w, r, http.StatusNotFound, http.StatusText(http.StatusNotFound))
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeStatusText(w, r, http.StatusMethodNotAllowed, http.StatusText(http.StatusMethodNotAllowed))
		return
	}

	h.serveCleanedPath(w, r, cleaned)
}

func (h *Handler) serveCleanedPath(w http.ResponseWriter, r *http.Request, cleaned string) {
	if cleaned == "/" {
		h.serveRootIndex(w, r)
		return
	}
	rel := strings.TrimPrefix(cleaned, "/")
	if !fs.ValidPath(rel) {
		writeStatusText(w, r, http.StatusBadRequest, http.StatusText(http.StatusBadRequest))
		return
	}
	if hasHiddenSegment(rel) {
		writeStatusText(w, r, http.StatusNotFound, http.StatusText(http.StatusNotFound))
		return
	}
	if !h.isExternal && rel == defaultIndexFile {
		h.serveEmbeddedIndex(w, r)
		return
	}

	f, info, err := openPath(h.rootFS, rel)
	if err != nil {
		h.handleOpenError(w, r, rel, err)
		return
	}
	if info.IsDir() {
		_ = f.Close()
		h.serveDirectoryIndex(w, r, rel)
		return
	}
	defer func() { _ = f.Close() }()
	serveFileContent(w, r, rel, f, info)
}

func (h *Handler) serveDirectoryIndex(w http.ResponseWriter, r *http.Request, dirRel string) {
	indexRel := path.Join(dirRel, defaultIndexFile)
	f, info, err := openPath(h.rootFS, indexRel)
	if err != nil {
		writeStatusText(w, r, http.StatusNotFound, http.StatusText(http.StatusNotFound))
		return
	}
	defer func() { _ = f.Close() }()
	if info.IsDir() {
		writeStatusText(w, r, http.StatusNotFound, http.StatusText(http.StatusNotFound))
		return
	}
	serveFileContent(w, r, indexRel, f, info)
}

func (h *Handler) handleOpenError(w http.ResponseWriter, r *http.Request, rel string, err error) {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if shouldSPAFallback(rel) {
			h.serveRootIndex(w, r)
			return
		}
		writeStatusText(w, r, http.StatusNotFound, http.StatusText(http.StatusNotFound))
	case errors.Is(err, fs.ErrPermission):
		writeStatusText(w, r, http.StatusForbidden, http.StatusText(http.StatusForbidden))
	default:
		writeStatusText(w, r, http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError))
	}
}

func (h *Handler) serveRootIndex(w http.ResponseWriter, r *http.Request) {
	if !h.isExternal {
		h.serveEmbeddedIndex(w, r)
		return
	}
	f, info, err := openPath(h.rootFS, defaultIndexFile)
	if err != nil {
		writeStatusText(w, r, http.StatusNotFound, http.StatusText(http.StatusNotFound))
		return
	}
	defer func() { _ = f.Close() }()
	if info.IsDir() {
		writeStatusText(w, r, http.StatusNotFound, http.StatusText(http.StatusNotFound))
		return
	}
	serveFileContent(w, r, defaultIndexFile, f, info)
}

func (h *Handler) serveEmbeddedIndex(w http.ResponseWriter, r *http.Request) {
	activeLoc := h.resolveRequestLocale(r)
	body := applyEmbeddedLocaleAttrs(h.embeddedIndex, activeLoc, h.defaultLocale)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Add("Vary", "Accept-Language")
	http.ServeContent(w, r, defaultIndexFile, time.Time{}, bytes.NewReader(body))
}

func serveFileContent(w http.ResponseWriter, r *http.Request, rel string, f fs.File, info fs.FileInfo) {
	ext := strings.ToLower(path.Ext(rel))
	if ct := contentTypeForExt(ext); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if ext == ".html" || ext == ".htm" {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if rs, ok := f.(io.ReadSeeker); ok {
		http.ServeContent(w, r, path.Base(rel), info.ModTime(), rs)
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		writeStatusText(w, r, http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError))
		return
	}
	http.ServeContent(w, r, path.Base(rel), info.ModTime(), bytes.NewReader(data))
}

func openPath(fsys fs.FS, rel string) (fs.File, fs.FileInfo, error) {
	f, err := fsys.Open(rel)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func validateTitle(title string) error {
	if !utf8.ValidString(title) {
		return fmt.Errorf("%w: title is not valid UTF-8", ErrInvalidConfig)
	}
	if containsControlChar(title) {
		return fmt.Errorf("%w: title contains control characters", ErrInvalidConfig)
	}
	return nil
}

func validateEmbeddedIndexTemplate(indexHTML []byte) error {
	for _, marker := range []string{defaultHTMLTag, defaultTitleTag, defaultBrandTag} {
		if !bytes.Contains(indexHTML, []byte(marker)) {
			return fmt.Errorf("%w: embedded %s missing required marker %q", ErrInvalidConfig, defaultIndexFile, marker)
		}
	}
	return nil
}

func applyEmbeddedTitle(indexHTML []byte, title string) []byte {
	escaped := html.EscapeString(title)
	out := bytes.Replace(indexHTML, []byte(defaultTitleTag), []byte("<title>"+escaped+"</title>"), 1)
	out = bytes.Replace(out, []byte(defaultBrandTag), []byte(`<h1 id="brand-title">`+escaped+`</h1>`), 1)
	return out
}

func setSecurityHeaders(w http.ResponseWriter) {
	hdr := w.Header()
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Referrer-Policy", "no-referrer")
	hdr.Set("X-Frame-Options", "SAMEORIGIN")
}

func setEmbeddedCSPHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", embeddedContentSecurityPolicy)
}

func writeStatusText(w http.ResponseWriter, r *http.Request, code int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(code)
	if r != nil && r.Method == http.MethodHead {
		return
	}
	_, _ = io.WriteString(w, msg+"\n")
}

func cleanRequestPath(urlPath, rawPath string) (string, error) {
	if err := validatePathInput(urlPath); err != nil {
		return "", err
	}
	if rawPath != "" {
		if err := validateRawEncodedPath(rawPath); err != nil {
			return "", err
		}
	}
	cleaned := path.Clean("/" + urlPath)
	if !strings.HasPrefix(cleaned, "/") || hasDotDotSegment(cleaned) {
		return "", errInvalidRequestPath
	}
	return cleaned, nil
}

func validatePathInput(p string) error {
	if !utf8.ValidString(p) || containsControlChar(p) || strings.ContainsRune(p, '\\') {
		return errInvalidRequestPath
	}
	if hasDotDotSegment(p) {
		return errInvalidRequestPath
	}
	return nil
}

func validateRawEncodedPath(rawPath string) error {
	if err := validatePathInput(rawPath); err != nil {
		return err
	}
	lower := strings.ToLower(rawPath)
	if strings.Contains(lower, "%00") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%2f") {
		return errInvalidRequestPath
	}
	for seg := range strings.SplitSeq(lower, "/") {
		if seg == ".." || seg == "%2e%2e" || seg == ".%2e" || seg == "%2e." {
			return errInvalidRequestPath
		}
	}
	return nil
}

func containsControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func hasDotDotSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func isValidAssetPath(rel string) bool {
	if len(rel) == 0 || len(rel) > maxAssetPathLen {
		return false
	}
	if !utf8.ValidString(rel) || containsControlChar(rel) || strings.ContainsRune(rel, '\\') {
		return false
	}
	return fs.ValidPath(rel) && !hasHiddenSegment(rel) && path.Clean(rel) == rel
}

func hasHiddenSegment(rel string) bool {
	for seg := range strings.SplitSeq(rel, "/") {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

func isReservedPath(cleaned string) bool {
	if cleaned == "/" {
		return false
	}
	lower := strings.ToLower(cleaned)
	for _, prefix := range routeprefix.ReservedPrefixes() {
		if hasReservedPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func hasReservedPrefix(cleaned, prefix string) bool {
	return cleaned == prefix || strings.HasPrefix(cleaned, prefix+"/")
}

func shouldSPAFallback(rel string) bool {
	return path.Ext(path.Base(rel)) == ""
}

func contentTypeForExt(ext string) string {
	switch ext {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".json", ".map", ".webmanifest":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".ico":
		return "image/x-icon"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".ttf":
		return "font/ttf"
	case ".txt":
		return "text/plain; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	default:
		return mime.TypeByExtension(ext)
	}
}
