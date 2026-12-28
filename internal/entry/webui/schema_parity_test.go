package webui

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

func TestWebUISchemaDrivenConfigContracts(t *testing.T) {
	defer goleak.VerifyNone(t)

	jsDir := filepath.Join("assets", "js")

	t.Run("legacy_hardcoded_schema_files_removed", func(t *testing.T) {
		assertLegacySchemaFilesRemoved(t, jsDir)
	})
	t.Run("config_panel_is_schema_driven_without_155_key_copy", func(t *testing.T) {
		assertConfigPanelSchemaDriven(t, jsDir)
	})
	t.Run("task_options_bijection_with_api_view_dtos", func(t *testing.T) {
		assertTaskOptionsBijection(t, jsDir)
	})
	t.Run("security_no_xss_inline_style_maxlength_or_v2_endpoints", func(t *testing.T) {
		assertConfigModulesSecurityGuards(t, jsDir)
	})
}

func assertLegacySchemaFilesRemoved(t *testing.T, jsDir string) {
	t.Helper()
	for _, legacy := range []string{"options-schema.js", "runtime-config.js"} {
		if _, err := os.Stat(filepath.Join(jsDir, legacy)); !os.IsNotExist(err) {
			t.Errorf("legacy file %s must be removed in Phase 6 (stat err=%v)", legacy, err)
		}
	}
}

func assertConfigPanelSchemaDriven(t *testing.T, jsDir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(jsDir, "config-panel.js"))
	if err != nil {
		t.Fatalf("read config-panel.js: %v", err)
	}
	src := string(raw)
	if !strings.Contains(src, "schema.fields") || !strings.Contains(src, "schema.sections") {
		t.Fatal("config-panel.js must drive sections and fields from GET /kakera/api/v1/config schema.{sections,fields}")
	}
	keyRE := regexp.MustCompile(`"([a-z]+\.[a-z0-9_]+(?:\.[a-z0-9_]+)?)"`)
	seen := make(map[string]bool)
	for _, m := range keyRE.FindAllStringSubmatch(src, -1) {
		k := m[1]
		if strings.HasPrefix(k, "cfg.") || strings.HasPrefix(k, "settings.") {
			continue
		}
		seen[k] = true
	}
	if len(seen) > 65 {
		t.Fatalf("config-panel.js embeds %d config-key literals (limit 65); keep config-panel.js strictly schema-driven", len(seen))
	}
}

func assertTaskOptionsBijection(t *testing.T, jsDir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(jsDir, "task-options.js"))
	if err != nil {
		t.Fatalf("read task-options.js: %v", err)
	}
	block := extractJSConstBlock(t, string(raw), "const OPTIONS = Object.freeze([", "const OPTION_BY_KEY")

	gotTaskKeys := extractTaskOptionKeys(block)
	apiCodecRaw, err := os.ReadFile(filepath.Join("..", "api", "options_codec.go"))
	if err != nil {
		t.Fatalf("read options_codec.go: %v", err)
	}
	apiCodecSrc := string(apiCodecRaw)
	wantTaskKeys := extractGoStructJSONTags(t, apiCodecSrc, "type TaskOptionsViewDTO struct {")
	if !slices.Equal(gotTaskKeys, wantTaskKeys) {
		t.Fatalf("task-options.js task keys diverge from api.TaskOptionsViewDTO:\ngot  (%d): %v\nwant (%d): %v",
			len(gotTaskKeys), gotTaskKeys, len(wantTaskKeys), wantTaskKeys)
	}

	wantCatKeys := extractGoStructJSONTags(t, apiCodecSrc, "type CategoryOptionsViewDTO struct {")
	taskOnlyKeys := extractTaskOnlyOptionKeys(block)
	gotCatKeys := make([]string, 0, len(gotTaskKeys))
	for _, k := range gotTaskKeys {
		if !slices.Contains(taskOnlyKeys, k) {
			gotCatKeys = append(gotCatKeys, k)
		}
	}
	if !slices.Equal(gotCatKeys, wantCatKeys) {
		t.Fatalf("task-options.js category keys diverge from api.CategoryOptionsViewDTO:\ngot  (%d): %v\nwant (%d): %v",
			len(gotCatKeys), gotCatKeys, len(wantCatKeys), wantCatKeys)
	}
}

func assertConfigModulesSecurityGuards(t *testing.T, jsDir string) {
	t.Helper()
	forbiddenPatterns := []struct {
		name string
		re   *regexp.Regexp
	}{
		{name: "innerHTML", re: regexp.MustCompile(`\binnerHTML\b`)},
		{name: "outerHTML", re: regexp.MustCompile(`\bouterHTML\b`)},
		{name: "insertAdjacentHTML", re: regexp.MustCompile(`\binsertAdjacentHTML\b`)},
		{name: "document.write", re: regexp.MustCompile(`\bdocument\.write\b`)},
		{name: "setAttribute_style", re: regexp.MustCompile(`setAttribute\(\s*["']style["']`)},
		{name: "utf8_dom_maxLength", re: regexp.MustCompile(`\.maxLength\b`)},
		{name: "legacy_api_v2", re: regexp.MustCompile(`/api/v2/`)},
	}
	for _, rel := range []string{
		"config-validators.js",
		"task-options.js",
		"config-widgets.js",
		"config-panel.js",
		"settings.js",
	} {
		raw, err := os.ReadFile(filepath.Join(jsDir, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		src := string(raw)
		for _, pat := range forbiddenPatterns {
			if pat.re.MatchString(src) {
				t.Errorf("%s contains forbidden pattern %q", rel, pat.name)
			}
		}
	}
}

func TestProxyURLValidator_MalformedPercentEncodingFailClosedContract(t *testing.T) {
	defer goleak.VerifyNone(t)

	relPath := filepath.Join("assets", "js", "config-validators.js")
	raw, err := os.ReadFile(relPath)
	if err != nil {
		t.Fatalf("read %s: %v", relPath, err)
	}
	catchRe := regexp.MustCompile(`(?s)decodeURIComponent\([^)]+\).*?catch\s*\([^)]*\)\s*\{([^}]*)\}`)
	m := catchRe.FindStringSubmatch(string(raw))
	if len(m) < 2 {
		t.Fatalf("%s: missing decodeURIComponent try/catch block", relPath)
	}
	catchBody := m[1]
	wantCatchErr := `i18nKey("cfg.err.invalidProxyUrl")`
	if !strings.Contains(catchBody, "return ") || !strings.Contains(catchBody, wantCatchErr) {
		t.Fatalf("%s: decodeURIComponent catch block must fail closed returning %s, got:\n%s", relPath, wantCatchErr, catchBody)
	}
}

func extractJSConstBlock(t *testing.T, src, startMarker, endMarker string) string {
	t.Helper()
	start := strings.Index(src, startMarker)
	if start < 0 {
		t.Fatalf("missing start marker %q", startMarker)
	}
	rest := src[start:]
	end := strings.Index(rest, endMarker)
	if end < 0 {
		t.Fatalf("missing end marker %q after %q", endMarker, startMarker)
	}
	return rest[:end]
}

func extractTaskOptionKeys(block string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(k string) {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for _, m := range regexp.MustCompile(`key:\s*"([a-z0-9_]+)"`).FindAllStringSubmatch(block, -1) {
		add(m[1])
	}
	for _, m := range regexp.MustCompile(`sharedDownloadOpt\(\s*"([a-z0-9_]+)"`).FindAllStringSubmatch(block, -1) {
		add(m[1])
	}
	slices.Sort(out)
	return out
}

func extractTaskOnlyOptionKeys(block string) []string {
	re := regexp.MustCompile(`\{[^{}]*key:\s*"([a-z0-9_]+)"[^{}]*scope:\s*"T"[^{}]*\}`)
	var out []string
	for _, m := range re.FindAllStringSubmatch(block, -1) {
		out = append(out, m[1])
	}
	slices.Sort(out)
	return out
}

func extractGoStructJSONTags(t *testing.T, src, structHeader string) []string {
	t.Helper()
	block := extractJSConstBlock(t, src, structHeader, "\n}")
	re := regexp.MustCompile("`json:\"([a-z0-9_]+)(?:,[^\"]*)?\"`")
	matches := re.FindAllStringSubmatch(block, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		out = append(out, m[1])
	}
	slices.Sort(out)
	return out
}
