package webui

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"go.uber.org/goleak"
)

func assertSecurityHeaders(t *testing.T, hdr http.Header) {
	t.Helper()
	if got := hdr.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want %q", got, "nosniff")
	}
	if got := hdr.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want %q", got, "no-referrer")
	}
	if got := hdr.Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Errorf("X-Frame-Options = %q, want %q", got, "SAMEORIGIN")
	}
}

func TestHandler_ZeroValueFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero Handler
	if zero.IsValid() {
		t.Fatal("zero-value Handler.IsValid() = true, want false")
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	zero.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("zero-value status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	assertSecurityHeaders(t, rec.Header())

	var nilHandler *Handler
	if nilHandler.IsValid() {
		t.Fatal("nil Handler.IsValid() = true, want false")
	}
	recNil := httptest.NewRecorder()
	nilHandler.ServeHTTP(recNil, req)
	if recNil.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil handler status = %d, want %d", recNil.Code, http.StatusServiceUnavailable)
	}
	assertSecurityHeaders(t, recNil.Header())
}

func TestNewHandler_ConfigValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	badTitles := []string{
		"Kakera\r\nX-Injected: 1",
		"Kakera\x00bad",
		"Kakera\nbad",
		string([]byte{0xff, 0xfe}),
	}
	for _, title := range badTitles {
		h, err := NewHandler(Config{Title: title})
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("NewHandler(Title=%q) err = %v, want ErrInvalidConfig", title, err)
		}
		if h != nil {
			t.Errorf("NewHandler(Title=%q) returned non-nil handler on error", title)
		}
	}
}

func TestNewHandler_EmbeddedTemplateMarkersFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	validHTML := []byte("<!doctype html>\n" + defaultHTMLTag + "\n<head>" + defaultTitleTag + "</head>\n<body>" + defaultBrandTag + "</body></html>")
	if err := validateEmbeddedIndexTemplate(validHTML); err != nil {
		t.Fatalf("validateEmbeddedIndexTemplate(valid) error = %v", err)
	}
	for _, marker := range []string{defaultHTMLTag, defaultTitleTag, defaultBrandTag} {
		broken := bytes.Replace(validHTML, []byte(marker), []byte("<!-- missing -->"), 1)
		if err := validateEmbeddedIndexTemplate(broken); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("validateEmbeddedIndexTemplate(missing %q) err = %v, want ErrInvalidConfig", marker, err)
		}
	}
}

func TestHandler_EmbeddedDashboard(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := NewHandler(Config{Title: "My <NAS> Downloader"})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	if !h.IsValid() {
		t.Fatal("NewHandler() returned invalid handler")
	}

	for _, reqPath := range []string{"/", "/index.html"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, reqPath, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", reqPath, rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("GET %s Content-Type = %q, want text/html", reqPath, ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("GET %s Cache-Control = %q, want no-cache", reqPath, cc)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "<title>My &lt;NAS&gt; Downloader</title>") {
			t.Errorf("GET %s missing escaped custom title in HTML", reqPath)
		}
		if strings.Contains(body, "<title>My <NAS> Downloader</title>") {
			t.Errorf("GET %s contains unescaped title HTML", reqPath)
		}
	}

	recJS := httptest.NewRecorder()
	h.ServeHTTP(recJS, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if recJS.Code != http.StatusOK {
		t.Fatalf("GET /app.js status = %d, want 200", recJS.Code)
	}
	assertSecurityHeaders(t, recJS.Header())
	if ct := recJS.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("GET /app.js Content-Type = %q, want javascript", ct)
	}
	jsBody := recJS.Body.String()
	for _, token := range []string{
		"/jsonrpc",
		"aria2.getVersion",
		"aria2.getGlobalStat",
		"aria2.tellActive",
		"aria2.tellWaiting",
		"aria2.tellStopped",
		"[-1, 100]",
		"aria2.addUri",
		"aria2.pause",
		"aria2.unpause",
		"aria2.remove",
		"sessionStorage",
	} {
		if !strings.Contains(jsBody, token) {
			t.Errorf("embedded /app.js missing expected RPC/storage token %q", token)
		}
	}
	errIdx := strings.Index(jsBody, "data && data.error")
	lastOKIdx := strings.LastIndex(jsBody, "if (!resp.ok)")
	if errIdx < 0 || lastOKIdx < 0 || errIdx > lastOKIdx {
		t.Errorf("embedded /app.js must inspect JSON data.error before throwing on HTTP !resp.ok")
	}

	recCSS := httptest.NewRecorder()
	h.ServeHTTP(recCSS, httptest.NewRequest(http.MethodGet, "/style.css", nil))
	if recCSS.Code != http.StatusOK {
		t.Fatalf("GET /style.css status = %d, want 200", recCSS.Code)
	}
	assertSecurityHeaders(t, recCSS.Header())
	if ct := recCSS.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Errorf("GET /style.css Content-Type = %q, want text/css", ct)
	}

	recSchema := httptest.NewRecorder()
	h.ServeHTTP(recSchema, httptest.NewRequest(http.MethodGet, "/js/options-schema.js", nil))
	if recSchema.Code != http.StatusOK {
		t.Fatalf("GET /js/options-schema.js status = %d, want 200", recSchema.Code)
	}
	assertSecurityHeaders(t, recSchema.Header())
	if ct := recSchema.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("GET /js/options-schema.js Content-Type = %q, want javascript", ct)
	}
	if !strings.Contains(recSchema.Body.String(), "kakeraOptionsSchema") {
		t.Errorf("embedded /js/options-schema.js missing kakeraOptionsSchema export")
	}

	assertAllEmbeddedJSCSSServed(t, h)
}

func assertAllEmbeddedJSCSSServed(t *testing.T, h *Handler) {
	t.Helper()
	sub, err := openEmbeddedAssets()
	if err != nil {
		t.Fatalf("openEmbeddedAssets(): %v", err)
	}
	walkErr := fs.WalkDir(sub, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		var wantCT string
		switch {
		case strings.HasSuffix(rel, ".js"):
			wantCT = "javascript"
		case strings.HasSuffix(rel, ".css"):
			wantCT = "text/css"
		default:
			return nil
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+rel, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET /%s status = %d, want 200", rel, rec.Code)
			return nil
		}
		assertSecurityHeaders(t, rec.Header())
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, wantCT) {
			t.Errorf("GET /%s Content-Type = %q, want %q", rel, ct, wantCT)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk embedded assets: %v", walkErr)
	}
}

func TestHandler_ExternalFS_AriaNgLayout(t *testing.T) {
	defer goleak.VerifyNone(t)

	extFS := fstest.MapFS{
		"index.html":          {Data: []byte("<!doctype html><title>AriaNg</title>"), ModTime: time.Unix(1700000000, 0)},
		"js/aria-ng.min.js":   {Data: []byte("console.log('ariang');"), ModTime: time.Unix(1700000000, 0)},
		"css/aria-ng.min.css": {Data: []byte("body{margin:0}"), ModTime: time.Unix(1700000000, 0)},
		"langs/en.txt":        {Data: []byte("OK=OK\n"), ModTime: time.Unix(1700000000, 0)},
		"sub/index.html":      {Data: []byte("<h1>Subpage</h1>"), ModTime: time.Unix(1700000000, 0)},
	}

	h, err := NewHandler(Config{ExternalFS: extFS, Title: "IgnoredForExternal"})
	if err != nil {
		t.Fatalf("NewHandler(ExternalFS) error = %v", err)
	}

	cases := []struct {
		name       string
		path       string
		wantCode   int
		wantSubstr string
		wantCT     string
	}{
		{name: "root_index", path: "/", wantCode: http.StatusOK, wantSubstr: "AriaNg", wantCT: "text/html"},
		{name: "explicit_index", path: "/index.html", wantCode: http.StatusOK, wantSubstr: "AriaNg", wantCT: "text/html"},
		{name: "js_asset", path: "/js/aria-ng.min.js", wantCode: http.StatusOK, wantSubstr: "ariang", wantCT: "javascript"},
		{name: "css_asset", path: "/css/aria-ng.min.css", wantCode: http.StatusOK, wantSubstr: "margin:0", wantCT: "text/css"},
		{name: "txt_asset", path: "/langs/en.txt", wantCode: http.StatusOK, wantSubstr: "OK=OK", wantCT: "text/plain"},
		{name: "subdir_index_no_slash", path: "/sub", wantCode: http.StatusOK, wantSubstr: "Subpage", wantCT: "text/html"},
		{name: "subdir_index_with_slash", path: "/sub/", wantCode: http.StatusOK, wantSubstr: "Subpage", wantCT: "text/html"},
		{name: "dir_without_index_no_listing", path: "/js", wantCode: http.StatusNotFound},
		{name: "dir_without_index_slash_no_listing", path: "/js/", wantCode: http.StatusNotFound},
		{name: "spa_fallback_extensionless", path: "/downloading", wantCode: http.StatusOK, wantSubstr: "AriaNg", wantCT: "text/html"},
		{name: "spa_fallback_nested_extensionless", path: "/settings/aria2/basic", wantCode: http.StatusOK, wantSubstr: "AriaNg", wantCT: "text/html"},
		{name: "missing_js_with_ext_404", path: "/js/missing.js", wantCode: http.StatusNotFound},
		{name: "missing_css_with_ext_404", path: "/css/missing.css", wantCode: http.StatusNotFound},
		{name: "missing_map_with_ext_404", path: "/js/aria-ng.min.js.map", wantCode: http.StatusNotFound},
		{name: "missing_png_with_ext_404", path: "/img/logo.png", wantCode: http.StatusNotFound},
		{name: "missing_favicon_404", path: "/favicon.ico", wantCode: http.StatusNotFound},
		{name: "hidden_dotfile_env_404", path: "/.env", wantCode: http.StatusNotFound},
		{name: "hidden_dotdir_git_404", path: "/.git/config", wantCode: http.StatusNotFound},
	}

	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != tc.wantCode {
			t.Errorf("%s (GET %s) status = %d, want %d (body=%q)", tc.name, tc.path, rec.Code, tc.wantCode, rec.Body.String())
			continue
		}
		assertSecurityHeaders(t, rec.Header())
		if tc.wantSubstr != "" && !strings.Contains(rec.Body.String(), tc.wantSubstr) {
			t.Errorf("%s (GET %s) body = %q, want substring %q", tc.name, tc.path, rec.Body.String(), tc.wantSubstr)
		}
		if tc.wantCT != "" && !strings.Contains(rec.Header().Get("Content-Type"), tc.wantCT) {
			t.Errorf("%s (GET %s) Content-Type = %q, want %q", tc.name, tc.path, rec.Header().Get("Content-Type"), tc.wantCT)
		}
	}
}

func TestHandler_SPAFallbackVsMissingAsset404_Embedded(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := NewHandler(Config{})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	for _, route := range []string{"/tasks", "/tasks/active", "/settings/rpc"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200 (SPA fallback)", route, rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
		if !strings.Contains(rec.Body.String(), "<title>Kakera</title>") {
			t.Errorf("GET %s did not return embedded index.html", route)
		}
	}

	for _, missing := range []string{"/missing.js", "/missing.css", "/bundle.js.map", "/icons/logo.png", "/data.json"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, missing, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", missing, rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
	}
}

func TestHandler_PathTraversalAndMalformedRejection(t *testing.T) {
	defer goleak.VerifyNone(t)

	extFS := fstest.MapFS{
		"index.html": {Data: []byte("<html>ok</html>")},
		"secret.txt": {Data: []byte("secret")},
	}
	h, err := NewHandler(Config{ExternalFS: extFS})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	requests := []struct {
		name    string
		path    string
		rawPath string
	}{
		{name: "dotdot root", path: "/../secret.txt"},
		{name: "nested dotdot", path: "/a/b/../../secret.txt"},
		{name: "trailing dotdot", path: "/a/.."},
		{name: "bare dotdot", path: "/.."},
		{name: "encoded dotdot in RawPath", path: "/secret.txt", rawPath: "/%2e%2e/secret.txt"},
		{name: "mixed encoded dotdot", path: "/secret.txt", rawPath: "/.%2e/secret.txt"},
		{name: "backslash in Path", path: `/foo\bar`},
		{name: "encoded backslash in RawPath", path: "/foo/bar", rawPath: "/foo%5cbar"},
		{name: "encoded slash lowercase in RawPath", path: "/a/b", rawPath: "/a%2fb"},
		{name: "encoded slash uppercase in RawPath", path: "/a/b", rawPath: "/a%2Fb"},
		{name: "encoded dotdot slash in RawPath", path: "/secret.txt", rawPath: "/%2e%2e%2fsecret.txt"},
		{name: "nul byte in Path", path: "/index.html\x00.js"},
		{name: "encoded nul in RawPath", path: "/index.html", rawPath: "/index.html%00"},
		{name: "control char in Path", path: "/index\r\n.html"},
		{name: "invalid utf8 in Path", path: string([]byte{'/', 0xff, 0xfe})},
	}

	for _, tc := range requests {
		req := &http.Request{
			Method: http.MethodGet,
			URL: &url.URL{
				Path:    tc.path,
				RawPath: tc.rawPath,
			},
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (body=%q)", tc.name, rec.Code, rec.Body.String())
		}
		assertSecurityHeaders(t, rec.Header())
	}
}

func TestHandler_NeverInterceptsReservedPaths(t *testing.T) {
	defer goleak.VerifyNone(t)

	extFS := fstest.MapFS{
		"index.html":       {Data: []byte("<html>ui</html>")},
		"jsonrpc":          {Data: []byte("should-never-serve")},
		"JSONRPC":          {Data: []byte("should-never-serve")},
		"healthz":          {Data: []byte("should-never-serve")},
		"Healthz":          {Data: []byte("should-never-serve")},
		"api/v2/health":    {Data: []byte("should-never-serve")},
		"API/V2/health":    {Data: []byte("should-never-serve")},
		"metrics":          {Data: []byte("should-never-serve")},
		"Metrics":          {Data: []byte("should-never-serve")},
		"debug/pprof/heap": {Data: []byte("should-never-serve")},
		"Debug/PProf/heap": {Data: []byte("should-never-serve")},
	}
	extHandler, err := NewHandler(Config{ExternalFS: extFS})
	if err != nil {
		t.Fatalf("NewHandler(ExternalFS) error = %v", err)
	}
	embHandler, err := NewHandler(Config{})
	if err != nil {
		t.Fatalf("NewHandler(embedded) error = %v", err)
	}

	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/jsonrpc"},
		{http.MethodPost, "/jsonrpc"},
		{http.MethodGet, "/jsonrpc/ws"},
		{http.MethodGet, "/JSONRPC"},
		{http.MethodGet, "/JSONRPC/ws"},
		{http.MethodGet, "/JsonRpc/"},
		{http.MethodGet, "/healthz"},
		{http.MethodHead, "/healthz"},
		{http.MethodGet, "/healthz/live"},
		{http.MethodGet, "/Healthz"},
		{http.MethodGet, "/HEALTHZ/live"},
		{http.MethodGet, "/api/v2"},
		{http.MethodGet, "/api/v2/health"},
		{http.MethodGet, "/api/v2/tasks"},
		{http.MethodPost, "/api/v2/tasks"},
		{http.MethodGet, "/api/v2/events"},
		{http.MethodGet, "/API/V2"},
		{http.MethodGet, "/API/V2/health"},
		{http.MethodGet, "/Api/V2/tasks"},
		{http.MethodGet, "/metrics"},
		{http.MethodHead, "/metrics"},
		{http.MethodGet, "/metrics/extra"},
		{http.MethodGet, "/Metrics"},
		{http.MethodGet, "/METRICS/extra"},
		{http.MethodGet, "/debug/pprof"},
		{http.MethodGet, "/debug/pprof/"},
		{http.MethodGet, "/debug/pprof/heap"},
		{http.MethodGet, "/Debug/PProf"},
		{http.MethodGet, "/DEBUG/PPROF/heap"},
	}
	for _, h := range []*Handler{extHandler, embHandler} {
		for _, tc := range cases {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s status = %d, want 404", tc.method, tc.path, rec.Code)
			}
			assertSecurityHeaders(t, rec.Header())
			if tc.method == http.MethodHead && rec.Body.Len() != 0 {
				t.Errorf("HEAD %s wrote non-empty body (%d bytes)", tc.path, rec.Body.Len())
			}
		}
	}
}

type xssGuardRule struct {
	name     string
	re       *regexp.Regexp
	htmlOnly bool
}

func buildXSSGuardRules() []xssGuardRule {
	return []xssGuardRule{
		{name: "innerHTML", re: regexp.MustCompile(`\binnerHTML\b`)},
		{name: "outerHTML", re: regexp.MustCompile(`\bouterHTML\b`)},
		{name: "insertAdjacentHTML", re: regexp.MustCompile(`\binsertAdjacentHTML\b`)},
		{name: "document.write", re: regexp.MustCompile(`\bdocument\.write\b`)},
		{name: "eval(", re: regexp.MustCompile(`\beval\s*\(`)},
		{name: "new Function", re: regexp.MustCompile(`\bnew\s+Function\b`)},
		{name: "Function(", re: regexp.MustCompile(`\bFunction\s*\(`)},
		{name: "javascript:", re: regexp.MustCompile(`(?i)javascript:`)},
		{name: "srcdoc", re: regexp.MustCompile(`(?i)\bsrcdoc\b`)},
		{name: "DOMParser", re: regexp.MustCompile(`\bDOMParser\b`)},
		{name: "parseFromString", re: regexp.MustCompile(`\bparseFromString\b`)},
		{name: "createContextualFragment", re: regexp.MustCompile(`\bcreateContextualFragment\b`)},
		{name: "setHTMLUnsafe", re: regexp.MustCompile(`\bsetHTMLUnsafe\b`)},
		{name: "parseHTMLUnsafe", re: regexp.MustCompile(`\bparseHTMLUnsafe\b`)},
		{name: `setAttribute("on...`, re: regexp.MustCompile(`(?i)\bsetAttribute\s*\(\s*["'\x60]on`)},
		{name: "string-arg setTimeout/setInterval", re: regexp.MustCompile(`\bset(?:Timeout|Interval)\s*\(\s*["'\x60]`)},
		{name: "inline HTML on* handler", re: regexp.MustCompile(`(?i)\son[a-z]+\s*=`), htmlOnly: true},
	}
}

func scanXSSGuardViolations(src string, isHTML bool, rules []xssGuardRule) []string {
	var hits []string
	for _, rule := range rules {
		if rule.htmlOnly && !isHTML {
			continue
		}
		if rule.re.MatchString(src) {
			hits = append(hits, rule.name)
		}
	}
	return hits
}

func TestEmbeddedAssets_StaticXSSGuard(t *testing.T) {
	defer goleak.VerifyNone(t)

	sub, err := openEmbeddedAssets()
	if err != nil {
		t.Fatalf("openEmbeddedAssets(): %v", err)
	}
	rules := buildXSSGuardRules()
	htmlCount := 0
	jsCount := 0
	walkErr := fs.WalkDir(sub, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		isHTML := rel == defaultIndexFile || strings.HasSuffix(rel, ".html")
		isJS := strings.HasSuffix(rel, ".js")
		if !isHTML && !isJS {
			return nil
		}
		if isHTML {
			htmlCount++
		} else {
			jsCount++
		}
		raw, readErr := fs.ReadFile(sub, rel)
		if readErr != nil {
			return readErr
		}
		for _, hit := range scanXSSGuardViolations(string(raw), isHTML, rules) {
			t.Errorf("embedded asset %q matched banned XSS/eval pattern %q", rel, hit)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk embedded assets: %v", walkErr)
	}
	if htmlCount < 1 {
		t.Fatalf("expected at least 1 embedded HTML file scanned, got %d", htmlCount)
	}
	if jsCount < 3 {
		t.Fatalf("expected at least 3 embedded JS files scanned, got %d", jsCount)
	}

	assertXSSGuardDetectsVectors(t, rules)
}

func assertXSSGuardDetectsVectors(t *testing.T, rules []xssGuardRule) {
	t.Helper()
	vectors := []struct {
		src    string
		isHTML bool
	}{
		{src: `el.innerHTML = x`},
		{src: `el.outerHTML = x`},
		{src: `el.insertAdjacentHTML("beforeend", x)`},
		{src: `document.write(x)`},
		{src: `eval ("1+1")`},
		{src: `new Function("return 1")`},
		{src: `const f = Function("return 1")`},
		{src: `<a href="JAVASCRIPT:alert(1)">x</a>`, isHTML: true},
		{src: `<iframe srcdoc="<script>1</script>"></iframe>`, isHTML: true},
		{src: `new DOMParser()`},
		{src: `p.parseFromString(s, "text/html")`},
		{src: `range.createContextualFragment(s)`},
		{src: `el.setHTMLUnsafe(s)`},
		{src: `Document.parseHTMLUnsafe(s)`},
		{src: `el.setAttribute("onclick", "alert(1)")`},
		{src: `el.setAttribute('onerror', 'alert(1)')`},
		{src: `setTimeout("alert(1)", 10)`},
		{src: `setInterval('tick()', 10)`},
		{src: `<button onclick="boom()">x</button>`, isHTML: true},
	}
	for _, v := range vectors {
		if hits := scanXSSGuardViolations(v.src, v.isHTML, rules); len(hits) == 0 {
			t.Errorf("XSS guard failed to detect vector %q (isHTML=%v)", v.src, v.isHTML)
		}
	}
	for _, safe := range []struct {
		src    string
		isHTML bool
	}{
		{src: `setTimeout(() => tick(), 100); setInterval(poll, 2000);`},
		{src: `<button id="btn" type="button" data-i18n="nav.downloads">Downloads</button>`, isHTML: true},
	} {
		if hits := scanXSSGuardViolations(safe.src, safe.isHTML, rules); len(hits) != 0 {
			t.Errorf("XSS guard false-positived on safe snippet %q: %v", safe.src, hits)
		}
	}
}

func TestEmbeddedAssets_ValidFS(t *testing.T) {
	defer goleak.VerifyNone(t)

	sub, err := openEmbeddedAssets()
	if err != nil {
		t.Fatalf("openEmbeddedAssets(): %v", err)
	}
	if err := fstest.TestFS(
		sub,
		"index.html",
		"favicon.svg",
		"app.js",
		"style.css",
		"i18n.js",
		"js/options-schema.js",
		"js/runtime-config.js",
		"locales/manifest.json",
		"locales/en.json",
	); err != nil {
		t.Fatalf("fstest.TestFS(embeddedAssets): %v", err)
	}
}

func TestHandler_VaryPreservesUpstreamHeader(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := NewHandler(Config{})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	for _, target := range []string{"/", "/index.html", "/tasks/active"} {
		rec := httptest.NewRecorder()
		rec.Header().Set("Vary", "Origin")
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", target, rec.Code)
		}
		got := rec.Header().Values("Vary")
		want := []string{"Origin", "Accept-Language"}
		if !slices.Equal(got, want) {
			t.Errorf("GET %s Vary = %v, want %v", target, got, want)
		}
	}
}

func TestHandler_MethodsHeadAndDisallowed(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := NewHandler(Config{})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	for _, reqPath := range []string{"/", "/app.js", "/tasks/active"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, reqPath, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("HEAD %s status = %d, want 200", reqPath, rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
		if rec.Body.Len() != 0 {
			t.Errorf("HEAD %s body len = %d, want 0", reqPath, rec.Body.Len())
		}
		if rec.Header().Get("Content-Length") == "" {
			t.Errorf("HEAD %s missing Content-Length header", reqPath)
		}
	}

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, "/", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s / status = %d, want 405", method, rec.Code)
		}
		if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
			t.Errorf("%s / Allow = %q, want %q", method, allow, "GET, HEAD")
		}
		assertSecurityHeaders(t, rec.Header())
	}
}

func TestHandler_ExternalMissingIndexAndNonSeekableFile(t *testing.T) {
	defer goleak.VerifyNone(t)

	emptyHandler, err := NewHandler(Config{ExternalFS: fstest.MapFS{}})
	if err != nil {
		t.Fatalf("NewHandler(empty) error = %v", err)
	}
	for _, p := range []string{"/", "/dashboard"} {
		rec := httptest.NewRecorder()
		emptyHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s on empty FS status = %d, want 404", p, rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
	}

	t.Run("non_seekable_file_served", func(t *testing.T) {
		nsFS := nonSeekableFS{inner: fstest.MapFS{
			"index.html": {Data: []byte("<html>streamed</html>")},
		}}
		nsHandler, err := NewHandler(Config{ExternalFS: nsFS})
		if err != nil {
			t.Fatalf("NewHandler(nonSeekableFS) error = %v", err)
		}
		rec := httptest.NewRecorder()
		nsHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "streamed") {
			t.Fatalf("GET / on nonSeekableFS: code=%d body=%q", rec.Code, rec.Body.String())
		}
		assertSecurityHeaders(t, rec.Header())
	})
}

type nonSeekableFS struct {
	inner fs.FS
}

func (n nonSeekableFS) Open(name string) (fs.File, error) {
	f, err := n.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return nonSeekableFile{File: f}, nil
}

type nonSeekableFile struct {
	fs.File
}

var _ io.Reader = nonSeekableFile{}
