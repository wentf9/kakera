package webui

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/entry/cli"
	"go.uber.org/goleak"
)

func TestI18n_CatalogManifestAndKeyParity(t *testing.T) {
	defer goleak.VerifyNone(t)

	sub, err := openEmbeddedAssets()
	if err != nil {
		t.Fatalf("openEmbeddedAssets(): %v", err)
	}
	reg, err := loadLocaleRegistry(sub)
	if err != nil {
		t.Fatalf("loadLocaleRegistry(): %v", err)
	}
	if len(reg.locales) < 2 {
		t.Fatalf("expected at least 2 locales in manifest, got %d", len(reg.locales))
	}

	t.Run("no_orphan_locale_files", func(t *testing.T) {
		registeredFiles := make(map[string]bool, len(reg.locales))
		for _, loc := range reg.locales {
			registeredFiles[strings.TrimPrefix(loc.File, "/")] = true
		}
		entries, err := fs.ReadDir(sub, "locales")
		if err != nil {
			t.Fatalf("fs.ReadDir(locales): %v", err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || entry.Name() == "manifest.json" {
				continue
			}
			rel := path.Join("locales", entry.Name())
			if !registeredFiles[rel] {
				t.Errorf("orphan locale file %q is not registered in %s", rel, embeddedLocaleManifest)
			}
		}
	})

	baseCatalog := loadFlatCatalog(t, sub, reg.fallbackLocale.File)
	if len(baseCatalog) == 0 {
		t.Fatalf("fallback catalog %q is empty", reg.fallbackLocale.File)
	}
	placeholderRE := regexp.MustCompile(`\{([a-zA-Z0-9_.-]+)\}`)

	for _, loc := range reg.locales {
		if loc.Code == reg.fallbackLocale.Code {
			continue
		}
		targetCatalog := loadFlatCatalog(t, sub, loc.File)
		assertCatalogParity(t, reg.fallbackLocale.Code, baseCatalog, loc.Code, targetCatalog, placeholderRE)
	}
}

type catalogEntry struct {
	scalar      string
	pluralForms map[string]string
}

func (e catalogEntry) isPlural() bool {
	return len(e.pluralForms) > 0
}

func assertCatalogParity(
	t *testing.T,
	baseCode string,
	baseCatalog map[string]catalogEntry,
	targetCode string,
	targetCatalog map[string]catalogEntry,
	placeholderRE *regexp.Regexp,
) {
	t.Helper()
	for _, msg := range checkCatalogParity(baseCode, baseCatalog, targetCode, targetCatalog, placeholderRE) {
		t.Error(msg)
	}
}

func checkCatalogParity(
	baseCode string,
	baseCatalog map[string]catalogEntry,
	targetCode string,
	targetCatalog map[string]catalogEntry,
	placeholderRE *regexp.Regexp,
) []string {
	var errs []string
	for k, baseEntry := range baseCatalog {
		targetEntry, ok := targetCatalog[k]
		if !ok {
			errs = append(errs, fmt.Sprintf("locale %q missing key %q (present in %q)", targetCode, k, baseCode))
			continue
		}
		if baseEntry.isPlural() != targetEntry.isPlural() {
			errs = append(errs, fmt.Sprintf("locale %q key %q shape mismatch: plural=%v, want plural=%v (from %q)",
				targetCode, k, targetEntry.isPlural(), baseEntry.isPlural(), baseCode))
			continue
		}
		basePlaceholders := entryPlaceholders(placeholderRE, baseEntry)
		errs = append(errs, checkEntryFormPlaceholders(baseCode, k, baseEntry, basePlaceholders, placeholderRE)...)
		errs = append(errs, checkEntryFormPlaceholders(targetCode, k, targetEntry, basePlaceholders, placeholderRE)...)
	}
	for k := range targetCatalog {
		if _, ok := baseCatalog[k]; !ok {
			errs = append(errs, fmt.Sprintf("locale %q has extra key %q not present in %q", targetCode, k, baseCode))
		}
	}
	return errs
}

func checkEntryFormPlaceholders(
	localeCode string,
	key string,
	entry catalogEntry,
	want []string,
	placeholderRE *regexp.Regexp,
) []string {
	if !entry.isPlural() {
		got := extractPlaceholders(placeholderRE, entry.scalar)
		if !slices.Equal(want, got) {
			return []string{fmt.Sprintf("locale %q key %q placeholders = %v, want %v", localeCode, key, got, want)}
		}
		return nil
	}
	var errs []string
	for form, val := range entry.pluralForms {
		got := extractPlaceholders(placeholderRE, val)
		if !slices.Equal(want, got) {
			errs = append(errs, fmt.Sprintf("locale %q key %q (form %q) placeholders = %v, want %v", localeCode, key, form, got, want))
		}
	}
	return errs
}

func entryPlaceholders(re *regexp.Regexp, entry catalogEntry) []string {
	if !entry.isPlural() {
		return extractPlaceholders(re, entry.scalar)
	}
	return extractPlaceholders(re, entry.pluralForms["other"])
}

type i18nJSKeyMatchers struct {
	staticCall *regexp.Regexp
	prefixCall *regexp.Regexp
	propKey    *regexp.Regexp
}

func buildI18nJSKeyMatchers() i18nJSKeyMatchers {
	propKeyPattern := `(?:^|[^a-zA-Z0-9_])(?:unit|error|toast|defaultValue|placeholder|` +
		`label|desc|title|message|confirm|cancel|hint|group|i18n)Key\s*:\s*` +
		`(?:"([a-zA-Z0-9_.-]+)"|'([a-zA-Z0-9_.-]+)')`
	return i18nJSKeyMatchers{
		staticCall: regexp.MustCompile(`(?:^|[^a-zA-Z0-9_])(?:t|makeLocalizedError|showError|showToast|i18nKey)\(\s*(?:"([a-zA-Z0-9_.-]+)"|'([a-zA-Z0-9_.-]+)')\s*[,)]`),
		prefixCall: regexp.MustCompile(`(?:^|[^a-zA-Z0-9_])(?:t|i18nKey)\(\s*(?:"([a-zA-Z0-9_.-]+\.)"|'([a-zA-Z0-9_.-]+\.)')\s*\+`),
		propKey:    regexp.MustCompile(propKeyPattern),
	}
}

func matchedQuotedGroup(m []string) string {
	if m[1] != "" {
		return m[1]
	}
	return m[2]
}

func TestI18n_HTMLAndJSKeyReferences(t *testing.T) {
	defer goleak.VerifyNone(t)

	sub, err := openEmbeddedAssets()
	if err != nil {
		t.Fatalf("openEmbeddedAssets(): %v", err)
	}
	baseFlat := loadFlatCatalog(t, sub, "/locales/en.json")
	usedKeys := make(map[string]bool, len(baseFlat))

	collectHTMLI18nKeys(t, sub, baseFlat, usedKeys)
	collectAllJSI18nKeys(t, sub, baseFlat, usedKeys)

	for k := range baseFlat {
		if !usedKeys[k] {
			t.Errorf("catalog key %q in en.json is not referenced by index.html or assets/**/*.js", k)
		}
	}
}

func TestI18n_ErrorKindAndConfigSchemaKeys(t *testing.T) {
	defer goleak.VerifyNone(t)

	sub, err := openEmbeddedAssets()
	if err != nil {
		t.Fatalf("openEmbeddedAssets(): %v", err)
	}
	baseFlat := loadFlatCatalog(t, sub, "/locales/en.json")

	t.Run("error_kind_bijection", func(t *testing.T) {
		assertErrorKindI18nBijection(t, baseFlat)
	})
	t.Run("config_schema_sections_and_fields_bijection", func(t *testing.T) {
		assertConfigSchemaI18nBijection(t, baseFlat)
	})
}

func assertErrorKindI18nBijection(t *testing.T, baseFlat map[string]catalogEntry) {
	t.Helper()
	wantKinds := make([]string, 0, len(task.AllErrorKinds()))
	for _, k := range task.AllErrorKinds() {
		wantKinds = append(wantKinds, k.String())
	}
	slices.Sort(wantKinds)

	gotKinds := make([]string, 0, len(wantKinds))
	for k := range baseFlat {
		if after, ok := strings.CutPrefix(k, "errorKind."); ok {
			gotKinds = append(gotKinds, after)
		}
	}
	slices.Sort(gotKinds)
	if !slices.Equal(gotKinds, wantKinds) {
		t.Fatalf("errorKind.* keys in en.json diverge from task.AllErrorKinds():\ngot  (%d): %v\nwant (%d): %v",
			len(gotKinds), gotKinds, len(wantKinds), wantKinds)
	}
}

func assertConfigSchemaI18nBijection(t *testing.T, baseFlat map[string]catalogEntry) {
	t.Helper()
	meta := cli.AllRuntimeConfigFieldMeta()
	wantSections := make(map[string]bool)
	wantFieldKeys := make(map[string]bool, len(meta)*2)
	for _, m := range meta {
		sec, _, _ := strings.Cut(m.Key, ".")
		wantSections[sec] = true
		wantFieldKeys["cfg.field."+m.Key+".label"] = true
		wantFieldKeys["cfg.field."+m.Key+".desc"] = true
	}

	for sec := range wantSections {
		for _, suffix := range []string{".title", ".desc"} {
			k := "cfg.section." + sec + suffix
			if _, ok := baseFlat[k]; !ok {
				t.Errorf("missing section i18n key %q in en.json", k)
			}
		}
	}
	for k := range baseFlat {
		if after, ok := strings.CutPrefix(k, "cfg.section."); ok {
			sec, _, _ := strings.Cut(after, ".")
			if !wantSections[sec] {
				t.Errorf("stale section i18n key %q in en.json", k)
			}
		}
		if strings.HasPrefix(k, "cfg.field.") && !wantFieldKeys[k] {
			t.Errorf("stale config field i18n key %q in en.json", k)
		}
	}
	for k := range wantFieldKeys {
		if _, ok := baseFlat[k]; !ok {
			t.Errorf("missing config field i18n key %q in en.json", k)
		}
	}
}

func collectHTMLI18nKeys(t *testing.T, sub fs.FS, baseFlat map[string]catalogEntry, usedKeys map[string]bool) {
	t.Helper()
	htmlRaw, err := fs.ReadFile(sub, defaultIndexFile)
	if err != nil {
		t.Fatalf("read %s: %v", defaultIndexFile, err)
	}
	for _, msg := range checkHTMLI18nKeys(defaultIndexFile, string(htmlRaw), baseFlat, usedKeys) {
		t.Error(msg)
	}
}

func checkHTMLI18nKeys(file, htmlSrc string, baseFlat map[string]catalogEntry, usedKeys map[string]bool) []string {
	htmlAttrRE := regexp.MustCompile(`(data-i18n(?:-[a-z0-9-]+)?)\s*=\s*(?:"([^"]+)"|'([^']+)')`)
	var errs []string
	for _, m := range htmlAttrRE.FindAllStringSubmatch(htmlSrc, -1) {
		attr := m[1]
		key := m[2]
		if key == "" {
			key = m[3]
		}
		switch attr {
		case "data-i18n", "data-i18n-placeholder", "data-i18n-title", "data-i18n-aria-label":
		default:
			errs = append(errs, fmt.Sprintf("%s uses unwired i18n attribute %q (key %q)", file, attr, key))
			continue
		}
		if _, ok := baseFlat[key]; !ok {
			errs = append(errs, fmt.Sprintf("%s references missing i18n key %q", file, key))
		}
		usedKeys[key] = true
	}
	return errs
}

func collectAllJSI18nKeys(t *testing.T, sub fs.FS, baseFlat map[string]catalogEntry, usedKeys map[string]bool) {
	t.Helper()
	matchers := buildI18nJSKeyMatchers()
	walkErr := fs.WalkDir(sub, ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(rel, ".js") || rel == "i18n.js" {
			return nil
		}
		raw, readErr := fs.ReadFile(sub, rel)
		if readErr != nil {
			return readErr
		}
		for _, msg := range checkJSFileI18nKeys(rel, string(raw), matchers, baseFlat, usedKeys) {
			t.Error(msg)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk embedded js assets: %v", walkErr)
	}
}

func checkJSFileI18nKeys(
	rel string,
	src string,
	matchers i18nJSKeyMatchers,
	baseFlat map[string]catalogEntry,
	usedKeys map[string]bool,
) []string {
	var errs []string
	for _, m := range matchers.staticCall.FindAllStringSubmatch(src, -1) {
		errs = append(errs, checkStaticI18nKey(rel, matchedQuotedGroup(m), baseFlat, usedKeys)...)
	}
	for _, m := range matchers.propKey.FindAllStringSubmatch(src, -1) {
		errs = append(errs, checkStaticI18nKey(rel, matchedQuotedGroup(m), baseFlat, usedKeys)...)
	}
	for _, m := range matchers.prefixCall.FindAllStringSubmatch(src, -1) {
		errs = append(errs, checkPrefixI18nKey(rel, matchedQuotedGroup(m), baseFlat, usedKeys)...)
	}
	return errs
}

func checkStaticI18nKey(rel, key string, baseFlat map[string]catalogEntry, usedKeys map[string]bool) []string {
	usedKeys[key] = true
	if _, ok := baseFlat[key]; !ok {
		return []string{fmt.Sprintf("%s references missing i18n key %q", rel, key)}
	}
	return nil
}

func checkPrefixI18nKey(rel, prefix string, baseFlat map[string]catalogEntry, usedKeys map[string]bool) []string {
	matchedAny := false
	for k := range baseFlat {
		if strings.HasPrefix(k, prefix) {
			usedKeys[k] = true
			matchedAny = true
		}
	}
	if !matchedAny {
		return []string{fmt.Sprintf("%s dynamic i18n prefix %q matches no keys in en.json", rel, prefix)}
	}
	return nil
}

func TestI18n_HandlerAssetsAndNegotiation(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := NewHandler(Config{})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	if got := h.DefaultLocale(); got != "en" {
		t.Fatalf("DefaultLocale() = %q, want %q", got, "en")
	}

	locales := h.SupportedLocales()
	if len(locales) != 4 {
		t.Fatalf("SupportedLocales() len = %d, want 4", len(locales))
	}
	var fresh []LocaleInfo
	t.Run("defensive_copy", func(t *testing.T) {
		locales[0].Code = "mutated"
		if len(locales[0].Aliases) > 0 {
			locales[0].Aliases[0] = "mutated-alias"
		}
		fresh = h.SupportedLocales()
		if fresh[0].Code != "en" {
			t.Fatalf("SupportedLocales() was not defensively copied: got %q", fresh[0].Code)
		}
	})

	assertEmbeddedI18nAssetsServed(t, h, fresh)
	assertAcceptLanguageNegotiation(t, h)
}

func assertEmbeddedI18nAssetsServed(t *testing.T, h *Handler, locales []LocaleInfo) {
	t.Helper()

	recEngine := httptest.NewRecorder()
	h.ServeHTTP(recEngine, httptest.NewRequest(http.MethodGet, "/i18n.js", nil))
	if recEngine.Code != http.StatusOK {
		t.Fatalf("GET /i18n.js status = %d, want 200", recEngine.Code)
	}
	assertSecurityHeaders(t, recEngine.Header())
	if ct := recEngine.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("GET /i18n.js Content-Type = %q, want javascript", ct)
	}
	if !strings.Contains(recEngine.Body.String(), "kakeraI18n") {
		t.Errorf("GET /i18n.js missing kakeraI18n export")
	}

	jsonPaths := make([]string, 0, len(locales)+1)
	jsonPaths = append(jsonPaths, "/locales/manifest.json")
	for _, loc := range locales {
		jsonPaths = append(jsonPaths, loc.File)
	}
	for _, p := range jsonPaths {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", p, rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("GET %s Content-Type = %q, want application/json", p, ct)
		}
	}

	for _, denied := range []string{"/locales", "/locales/", "/locales/missing.json"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, denied, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s status = %d, want 404", denied, rec.Code)
		}
		assertSecurityHeaders(t, rec.Header())
	}

	recTrav := httptest.NewRecorder()
	h.ServeHTTP(recTrav, httptest.NewRequest(http.MethodGet, "/locales/../index.html", nil))
	if recTrav.Code != http.StatusBadRequest {
		t.Errorf("GET /locales/../index.html status = %d, want 400", recTrav.Code)
	}
}

func assertAcceptLanguageNegotiation(t *testing.T, h *Handler) {
	t.Helper()

	cases := []struct {
		name        string
		target      string
		acceptLangs []string
		wantLang    string
		wantDir     string
	}{
		{name: "default empty header", target: "/", wantLang: "en", wantDir: "ltr"},
		{name: "zh-CN exact", target: "/", acceptLangs: []string{"zh-CN,zh;q=0.9,en;q=0.8"}, wantLang: "zh-CN", wantDir: "ltr"},
		{name: "zh-HK alias to zh-TW", target: "/", acceptLangs: []string{"zh-HK,zh-CN;q=0.9"}, wantLang: "zh-TW", wantDir: "ltr"},
		{name: "zh-Hant-US prefix to zh-TW", target: "/", acceptLangs: []string{"zh-Hant-US"}, wantLang: "zh-TW", wantDir: "ltr"},
		{name: "zh-Hans-SG prefix to zh-CN", target: "/", acceptLangs: []string{"zh-Hans-SG"}, wantLang: "zh-CN", wantDir: "ltr"},
		{name: "quality order prefers en over ja", target: "/", acceptLangs: []string{"fr-FR;q=1.0, ja-JP;q=0.7, en;q=0.8"}, wantLang: "en", wantDir: "ltr"},
		{name: "quality order picks ja", target: "/", acceptLangs: []string{"fr-FR, ja-JP;q=0.8, en;q=0.5"}, wantLang: "ja", wantDir: "ltr"},
		{name: "q=0 rejected", target: "/", acceptLangs: []string{"zh-CN;q=0, ja;q=0.5"}, wantLang: "ja", wantDir: "ltr"},
		{name: "NaN quality rejected", target: "/", acceptLangs: []string{"ja;q=NaN, en;q=0.5"}, wantLang: "en", wantDir: "ltr"},
		{name: "wildcard falls back to default", target: "/", acceptLangs: []string{"*;q=0.5"}, wantLang: "en", wantDir: "ltr"},
		{name: "wildcard outranks lower q language", target: "/", acceptLangs: []string{"*, ja;q=0.1"}, wantLang: "en", wantDir: "ltr"},
		{name: "wildcard after unsupported outranks lower q", target: "/", acceptLangs: []string{"fr;q=0.9, *;q=0.5, ja;q=0.1"}, wantLang: "en", wantDir: "ltr"},
		{name: "higher q language outranks wildcard", target: "/", acceptLangs: []string{"ja;q=0.9, *;q=0.5"}, wantLang: "ja", wantDir: "ltr"},
		{name: "malformed q lacking equals rejected", target: "/", acceptLangs: []string{"ja;q, en;q=0.5"}, wantLang: "en", wantDir: "ltr"},
		{name: "q with 3 frac digits accepted", target: "/", acceptLangs: []string{"ja;q=0.123, en;q=0.1"}, wantLang: "ja", wantDir: "ltr"},
		{name: "q with 4 frac digits rejected", target: "/", acceptLangs: []string{"ja;q=0.1234, en;q=0.1"}, wantLang: "en", wantDir: "ltr"},
		{name: "q 1.0000 with 4 frac digits rejected", target: "/", acceptLangs: []string{"ja;q=1.0000, en;q=0.1"}, wantLang: "en", wantDir: "ltr"},
		{name: "excessive params per entry rejected", target: "/", acceptLangs: []string{"ja;a=1;b=2;c=3;d=4;e=5;f=6;g=7;h=8;q=0.9, en;q=0.5"}, wantLang: "en", wantDir: "ltr"},
		{name: "duplicate q param rejected", target: "/", acceptLangs: []string{"ja;q=0.5;q=0.9, en;q=0.4"}, wantLang: "en", wantDir: "ltr"},
		{name: "multi-header Accept-Language RFC 9110", target: "/", acceptLangs: []string{"fr-FR;q=1.0", "ja;q=0.8"}, wantLang: "ja", wantDir: "ltr"},
		{name: "multi-header quality merge prefers second header", target: "/", acceptLangs: []string{"ja;q=0.4", "zh-CN;q=0.9"}, wantLang: "zh-CN", wantDir: "ltr"},
		{name: "query param overrides Accept-Language", target: "/?lang=ja", acceptLangs: []string{"zh-CN"}, wantLang: "ja", wantDir: "ltr"},
		{name: "invalid query falls back to Accept-Language", target: "/?lang=../../etc", acceptLangs: []string{"zh-TW"}, wantLang: "zh-TW", wantDir: "ltr"},
		{name: "SPA route negotiates Accept-Language", target: "/tasks/active", acceptLangs: []string{"zh-CN"}, wantLang: "zh-CN", wantDir: "ltr"},
	}

	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, tc.target, nil)
		for _, hdr := range tc.acceptLangs {
			req.Header.Add("Accept-Language", hdr)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, want 200", tc.name, rec.Code)
		}
		if vary := rec.Header().Get("Vary"); vary != "Accept-Language" {
			t.Errorf("%s: Vary = %q, want %q", tc.name, vary, "Accept-Language")
		}
		wantTag := `<html lang="` + tc.wantLang + `" dir="` + tc.wantDir + `" data-default-locale="en">`
		if !strings.Contains(rec.Body.String(), wantTag) {
			t.Errorf("%s: body missing %q", tc.name, wantTag)
		}
	}
}

func TestI18n_DefaultLocaleConfigAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := NewHandler(Config{Title: "Custom <Hub>", DefaultLocale: "zh_tw"})
	if err != nil {
		t.Fatalf("NewHandler(zh_tw) error = %v", err)
	}
	if got := h.DefaultLocale(); got != "zh-TW" {
		t.Fatalf("DefaultLocale() = %q, want %q", got, "zh-TW")
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `<html lang="zh-TW" dir="ltr" data-default-locale="zh-TW">`) {
		t.Errorf("GET / missing negotiated default locale HTML attributes")
	}
	if !strings.Contains(body, "<title>Custom &lt;Hub&gt;</title>") {
		t.Errorf("GET / missing escaped custom title")
	}

	t.Run("wildcard_accept_language_uses_custom_default", func(t *testing.T) {
		reqWild := httptest.NewRequest(http.MethodGet, "/", nil)
		reqWild.Header.Set("Accept-Language", "*, ja;q=0.1")
		recWild := httptest.NewRecorder()
		h.ServeHTTP(recWild, reqWild)
		if recWild.Code != http.StatusOK || !strings.Contains(recWild.Body.String(), `<html lang="zh-TW" dir="ltr" data-default-locale="zh-TW">`) {
			t.Errorf("GET / with Accept-Language: *, ja;q=0.1 did not resolve to custom defaultLocale zh-TW")
		}
	})

	t.Run("reject_unsupported_and_malformed_default_locale", func(t *testing.T) {
		for _, bad := range []string{
			"fr-FR",
			"xx-YY",
			"en\r\nX-Injected: 1",
			"zh\x00CN",
			string([]byte{0xff, 0xfe}),
		} {
			if _, err := NewHandler(Config{DefaultLocale: bad}); !errors.Is(err, ErrInvalidConfig) {
				t.Errorf("NewHandler(DefaultLocale=%q) err = %v, want ErrInvalidConfig", bad, err)
			}
		}
	})

	t.Run("zero_and_external_handlers_empty_locale_metadata", func(t *testing.T) {
		var zero Handler
		if zero.SupportedLocales() != nil || zero.DefaultLocale() != "" {
			t.Errorf("zero handler exposed non-empty locale metadata")
		}
		ext, err := NewHandler(Config{ExternalFS: fstest.MapFS{"index.html": {Data: []byte("<html>ext</html>")}}})
		if err != nil {
			t.Fatalf("NewHandler(ExternalFS) error = %v", err)
		}
		if ext.SupportedLocales() != nil || ext.DefaultLocale() != "" {
			t.Errorf("external handler exposed non-empty locale metadata")
		}
	})
}

func TestI18n_RegistryValidationEdgeCases(t *testing.T) {
	defer goleak.VerifyNone(t)

	validFS := fstest.MapFS{
		"locales/en.json": {Data: []byte(`{"ok":"OK"}`)},
		"locales/ar.json": {Data: []byte(`{"ok":"حسنا"}`)},
	}

	t.Run("rtl_locale_negotiates_dir_rtl", func(t *testing.T) {
		reg, err := buildLocaleRegistry(validFS, localeManifest{
			DefaultLocale:  "en",
			FallbackLocale: "en",
			Locales: []LocaleInfo{
				{Code: "en", Name: "English", NativeName: "English", Dir: "ltr", File: "/locales/en.json"},
				{Code: "ar", Name: "Arabic", NativeName: "العربية", Dir: "rtl", File: "/locales/ar.json", Aliases: []string{"ar-SA"}},
			},
		})
		if err != nil {
			t.Fatalf("buildLocaleRegistry(RTL) error = %v", err)
		}
		if loc, ok := reg.matchTag("ar-EG"); !ok || loc.Code != "ar" || loc.Dir != "rtl" {
			t.Fatalf("matchTag(ar-EG) = (%+v, %v), want (ar/rtl, true)", loc, ok)
		}
	})

	badManifests := []struct {
		name     string
		manifest localeManifest
	}{
		{name: "empty locales", manifest: localeManifest{}},
		{
			name: "invalid dir",
			manifest: localeManifest{
				DefaultLocale:  "en",
				FallbackLocale: "en",
				Locales:        []LocaleInfo{{Code: "en", Name: "English", NativeName: "English", Dir: "up", File: "/locales/en.json"}},
			},
		},
		{
			name: "missing asset file",
			manifest: localeManifest{
				DefaultLocale:  "en",
				FallbackLocale: "en",
				Locales:        []LocaleInfo{{Code: "en", Name: "English", NativeName: "English", Dir: "ltr", File: "/locales/missing.json"}},
			},
		},
		{
			name: "unsafe traversal file",
			manifest: localeManifest{
				DefaultLocale:  "en",
				FallbackLocale: "en",
				Locales:        []LocaleInfo{{Code: "en", Name: "English", NativeName: "English", Dir: "ltr", File: "/locales/../en.json"}},
			},
		},
		{
			name: "conflicting alias",
			manifest: localeManifest{
				DefaultLocale:  "en",
				FallbackLocale: "en",
				Locales: []LocaleInfo{
					{Code: "en", Name: "English", NativeName: "English", Dir: "ltr", File: "/locales/en.json", Aliases: []string{"shared"}},
					{Code: "ar", Name: "Arabic", NativeName: "العربية", Dir: "rtl", File: "/locales/ar.json", Aliases: []string{"shared"}},
				},
			},
		},
		{
			name: "unknown defaultLocale",
			manifest: localeManifest{
				DefaultLocale:  "fr",
				FallbackLocale: "en",
				Locales:        []LocaleInfo{{Code: "en", Name: "English", NativeName: "English", Dir: "ltr", File: "/locales/en.json"}},
			},
		},
		{
			name: "untrimmed locale code whitespace",
			manifest: localeManifest{
				DefaultLocale:  "en",
				FallbackLocale: "en",
				Locales:        []LocaleInfo{{Code: " en ", Name: "English", NativeName: "English", Dir: "ltr", File: "/locales/en.json"}},
			},
		},
		{
			name: "locale code with newline",
			manifest: localeManifest{
				DefaultLocale:  "en",
				FallbackLocale: "en",
				Locales:        []LocaleInfo{{Code: "en\n", Name: "English", NativeName: "English", Dir: "ltr", File: "/locales/en.json"}},
			},
		},
		{
			name: "untrimmed alias whitespace",
			manifest: localeManifest{
				DefaultLocale:  "en",
				FallbackLocale: "en",
				Locales:        []LocaleInfo{{Code: "en", Name: "English", NativeName: "English", Dir: "ltr", File: "/locales/en.json", Aliases: []string{" en-US "}}},
			},
		},
		{
			name: "invalid char in alias",
			manifest: localeManifest{
				DefaultLocale:  "en",
				FallbackLocale: "en",
				Locales:        []LocaleInfo{{Code: "en", Name: "English", NativeName: "English", Dir: "ltr", File: "/locales/en.json", Aliases: []string{"en\x00US"}}},
			},
		},
		{
			name: "control char in name",
			manifest: localeManifest{
				DefaultLocale:  "en",
				FallbackLocale: "en",
				Locales:        []LocaleInfo{{Code: "en", Name: "English\n", NativeName: "English", Dir: "ltr", File: "/locales/en.json"}},
			},
		},
		{
			name: "untrimmed manifest defaultLocale",
			manifest: localeManifest{
				DefaultLocale:  " en ",
				FallbackLocale: "en",
				Locales:        []LocaleInfo{{Code: "en", Name: "English", NativeName: "English", Dir: "ltr", File: "/locales/en.json"}},
			},
		},
	}

	for _, tc := range badManifests {
		if _, err := buildLocaleRegistry(validFS, tc.manifest); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("%s: buildLocaleRegistry err = %v, want ErrInvalidConfig", tc.name, err)
		}
	}
}

func TestI18n_RegistryGuardrailSelfTests(t *testing.T) {
	defer goleak.VerifyNone(t)

	placeholderRE := regexp.MustCompile(`\{([a-zA-Z0-9_.-]+)\}`)

	t.Run("catalog_parity_shape_and_placeholders", func(t *testing.T) {
		baseValid := map[string]catalogEntry{
			"items": {pluralForms: map[string]string{"one": "{count} item", "other": "{count} items"}},
			"title": {scalar: "Hello {name}"},
		}
		targetValid := map[string]catalogEntry{
			"items": {pluralForms: map[string]string{"other": "{count} 件"}},
			"title": {scalar: "こんにちは {name}"},
		}
		if errs := checkCatalogParity("en", baseValid, "ja", targetValid, placeholderRE); len(errs) != 0 {
			t.Errorf("valid plural/scalar parity reported errors: %v", errs)
		}

		targetPluralAsScalar := map[string]catalogEntry{
			"items": {scalar: "{count} 件"},
			"title": {scalar: "こんにちは {name}"},
		}
		if errs := checkCatalogParity("en", baseValid, "ja", targetPluralAsScalar, placeholderRE); len(errs) == 0 {
			t.Error("expected shape mismatch error when base is plural and target is scalar")
		}

		targetScalarAsPlural := map[string]catalogEntry{
			"items": {pluralForms: map[string]string{"other": "{count} 件"}},
			"title": {pluralForms: map[string]string{"other": "こんにちは {name}"}},
		}
		if errs := checkCatalogParity("en", baseValid, "ja", targetScalarAsPlural, placeholderRE); len(errs) == 0 {
			t.Error("expected shape mismatch error when base is scalar and target is plural")
		}

		baseBadOneForm := map[string]catalogEntry{
			"items": {pluralForms: map[string]string{"one": "{cnt} item", "other": "{count} items"}},
			"title": {scalar: "Hello {name}"},
		}
		if errs := checkCatalogParity("en", baseBadOneForm, "ja", targetValid, placeholderRE); len(errs) == 0 {
			t.Error("expected error when base plural form 'one' has mismatched placeholder")
		}
	})

	t.Run("html_attr_allowlist_rejects_typos", func(t *testing.T) {
		baseFlat := map[string]catalogEntry{
			"a": {scalar: "A"},
			"b": {scalar: "B"},
			"c": {scalar: "C"},
			"d": {scalar: "D"},
		}
		used := make(map[string]bool)
		validHTML := `<div data-i18n="a" data-i18n-placeholder='b' data-i18n-title="c" data-i18n-aria-label='d'></div>`
		if errs := checkHTMLI18nKeys("index.html", validHTML, baseFlat, used); len(errs) != 0 {
			t.Errorf("valid HTML attributes produced errors: %v", errs)
		}
		if errs := checkHTMLI18nKeys("index.html", `<span data-i18n-label="a"></span>`, baseFlat, make(map[string]bool)); len(errs) == 0 {
			t.Error("expected unwired attribute data-i18n-label to be rejected")
		}
	})

	t.Run("js_quote_and_descriptor_key_matchers", func(t *testing.T) {
		matchers := buildI18nJSKeyMatchers()
		jsCatalog := map[string]catalogEntry{
			"k.t":           {scalar: "x"},
			"k.err":         {scalar: "x"},
			"k.toast":       {scalar: "x"},
			"k.unit":        {scalar: "x"},
			"k.defaultVal":  {scalar: "x"},
			"k.placeholder": {scalar: "x"},
			"k.i18n":        {scalar: "x"},
		}
		jsSample := `
		t('k.t');
		makeLocalizedError('k.err', null);
		showToast("k.toast");
		const d = { unitKey: 'k.unit', errorKey: "k.err", toastKey: 'k.toast', defaultValueKey: "k.defaultVal", placeholderKey: 'k.placeholder', i18nKey: 'k.i18n' };
	`
		jsUsed := make(map[string]bool)
		if errs := checkJSFileI18nKeys("sample.js", jsSample, matchers, jsCatalog, jsUsed); len(errs) != 0 {
			t.Errorf("valid JS references produced errors: %v", errs)
		}
		for k := range jsCatalog {
			if !jsUsed[k] {
				t.Errorf("expected JS matcher to record key %q", k)
			}
		}
		badJSSample := `t('missing.single'); const o = { unitKey: 'missing.unit', defaultValueKey: "missing.def" };`
		if errs := checkJSFileI18nKeys("bad.js", badJSSample, matchers, jsCatalog, make(map[string]bool)); len(errs) != 3 {
			t.Errorf("expected 3 missing-key errors from single/double-quoted JS sample, got %d (%v)", len(errs), errs)
		}
	})
}

func loadFlatCatalog(t *testing.T, sub fs.FS, filePath string) map[string]catalogEntry {
	t.Helper()
	rel := strings.TrimPrefix(filePath, "/")
	raw, err := fs.ReadFile(sub, rel)
	if err != nil {
		t.Fatalf("read catalog %q: %v", rel, err)
	}
	var root map[string]any
	if err := jsonv2.Unmarshal(raw, &root); err != nil {
		t.Fatalf("decode catalog %q: %v", rel, err)
	}
	flat := make(map[string]catalogEntry)
	flattenTestCatalog(t, rel, "", root, flat)
	return flat
}

func isPluralMap(node map[string]any) bool {
	if len(node) == 0 {
		return false
	}
	if _, hasOther := node["other"]; !hasOther {
		return false
	}
	for k, v := range node {
		switch k {
		case "zero", "one", "two", "few", "many", "other":
		default:
			return false
		}
		if _, ok := v.(string); !ok {
			return false
		}
	}
	return true
}

func flattenTestCatalog(t *testing.T, file, prefix string, node map[string]any, out map[string]catalogEntry) {
	t.Helper()
	if len(node) == 0 {
		t.Errorf("catalog %q key %q is an empty object", file, prefix)
		return
	}
	if prefix != "" && isPluralMap(node) {
		forms := make(map[string]string, len(node))
		for k, v := range node {
			s, _ := v.(string)
			if strings.TrimSpace(s) == "" {
				t.Errorf("catalog %q key %q plural form %q is empty", file, prefix, k)
			}
			forms[k] = s
		}
		out[prefix] = catalogEntry{pluralForms: forms}
		return
	}
	for k, v := range node {
		full := k
		if prefix != "" {
			full = prefix + "." + k
		}
		switch typed := v.(type) {
		case string:
			if strings.TrimSpace(typed) == "" {
				t.Errorf("catalog %q key %q has empty translation string", file, full)
			}
			out[full] = catalogEntry{scalar: typed}
		case map[string]any:
			flattenTestCatalog(t, file, full, typed, out)
		default:
			t.Errorf("catalog %q key %q has unsupported value type %T", file, full, v)
		}
	}
}

func extractPlaceholders(re *regexp.Regexp, s string) []string {
	matches := re.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	slices.Sort(out)
	return out
}
