package webui

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/cli"
	"go.uber.org/goleak"
)

func TestWebUISchemaParity_OptionsAndRuntimeConfig(t *testing.T) {
	defer goleak.VerifyNone(t)

	optRaw, err := os.ReadFile(filepath.Join("assets", "js", "options-schema.js"))
	if err != nil {
		t.Fatalf("read options-schema.js: %v", err)
	}
	optSrc := string(optRaw)

	rtRaw, err := os.ReadFile(filepath.Join("assets", "js", "runtime-config.js"))
	if err != nil {
		t.Fatalf("read runtime-config.js: %v", err)
	}
	rtSrc := string(rtRaw)

	t.Run("options_schema_plane1_matches_option_first_class_keys", func(t *testing.T) {
		block := extractJSConstBlock(t, optSrc, "const OPTIONS = Object.freeze([", "const READONLY_KEYS = Object.freeze([")
		got := extractJSKeys(block, `key:\s*"([a-z0-9-]+)"`)
		want := slices.Clone(option.FirstClassKeys())
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("options-schema.js OPTIONS keys mismatch:\ngot  (%d): %v\nwant (%d): %v", len(got), got, len(want), want)
		}
	})

	t.Run("options_schema_readonly_matches_option_readonly_runtime_keys", func(t *testing.T) {
		block := extractJSConstBlock(t, optSrc, "const READONLY_KEYS = Object.freeze([", "const ARIA2_ROUTED_RUNTIME_KEYS = Object.freeze([")
		got := extractJSKeys(block, `key:\s*"([a-z0-9-]+)"`)
		want := slices.Clone(option.ReadOnlyRuntimeKeys())
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("options-schema.js READONLY_KEYS mismatch:\ngot  (%d): %v\nwant (%d): %v", len(got), got, len(want), want)
		}
	})

	t.Run("options_schema_readonly_and_routed_match_aria2rpc_runtime_keys", func(t *testing.T) {
		roBlock := extractJSConstBlock(t, optSrc, "const READONLY_KEYS = Object.freeze([", "const ARIA2_ROUTED_RUNTIME_KEYS = Object.freeze([")
		routedBlock := extractJSConstBlock(t, optSrc, "const ARIA2_ROUTED_RUNTIME_KEYS = Object.freeze([", "const STARTUP_ONLY_GROUPS = Object.freeze([")
		got := append(extractJSKeys(roBlock, `key:\s*"([a-z0-9-]+)"`), extractJSKeys(routedBlock, `key:\s*"([a-z0-9-]+)"`)...)
		slices.Sort(got)
		wantArr := aria2rpc.RuntimeOptionKeys()
		want := wantArr[:]
		if !slices.Equal(got, want) {
			t.Fatalf("options-schema.js READONLY_KEYS+ARIA2_ROUTED_RUNTIME_KEYS mismatch:\ngot  (%d): %v\nwant (%d): %v", len(got), got, len(want), want)
		}
	})

	t.Run("runtime_config_and_startup_keys_partition_go_metadata", func(t *testing.T) {
		cliMeta := cli.AllRuntimeConfigFieldMeta()
		wantAll := make([]string, 0, len(cliMeta))
		for _, m := range cliMeta {
			wantAll = append(wantAll, m.Key)
		}
		slices.Sort(wantAll)

		rtKeys := extractJSKeys(rtSrc, `key:\s*"([a-z0-9_]+\.[a-z0-9_.]+)"`)
		startupBlock := extractJSConstBlock(t, optSrc, "const STARTUP_ONLY_GROUPS = Object.freeze([", "const KNOWN_PLANE1_SET")
		startupKeys := extractJSKeys(startupBlock, `key:\s*"([a-z0-9_]+\.[a-z0-9_.]+)"`)

		combined := make([]string, 0, len(rtKeys)+len(startupKeys)+1)
		combined = append(combined, rtKeys...)
		combined = append(combined, startupKeys...)
		combined = append(combined, "proxy.rules")
		slices.Sort(combined)

		if !slices.Equal(combined, wantAll) {
			t.Fatalf("WebUI runtime-config + startup-only + proxy.rules keys diverge from Go runtime config metadata:\ngot  (%d): %v\nwant (%d): %v",
				len(combined), combined, len(wantAll), wantAll)
		}
	})

	t.Run("runtime_config_sections_referenced_by_options_schema_exist", func(t *testing.T) {
		assertOptionsSchemaRuntimeRefsExist(t, optSrc, rtSrc)
	})
}

func assertOptionsSchemaRuntimeRefsExist(t *testing.T, optSrc, rtSrc string) {
	t.Helper()
	sectionBlock := extractJSConstBlock(t, rtSrc, "const SECTIONS = Object.freeze([", "const FIELD_BY_KEY")
	sectionIDs := extractJSKeys(sectionBlock, `id:\s*"(rt-[a-z0-9-]+)"`)
	if len(sectionIDs) != 14 {
		t.Fatalf("runtime-config.js SECTIONS count = %d (%v), want 14", len(sectionIDs), sectionIDs)
	}

	roBlock := extractJSConstBlock(t, optSrc, "const READONLY_KEYS = Object.freeze([", "const STARTUP_ONLY_GROUPS = Object.freeze([")
	rtSections := extractJSKeys(roBlock, `rtSection:\s*"(rt-[a-z0-9-]+)"`)
	for _, sec := range rtSections {
		if !slices.Contains(sectionIDs, sec) {
			t.Errorf("options-schema.js references unknown rtSection %q", sec)
		}
	}

	cliMeta := cli.AllRuntimeConfigFieldMeta()
	metaKeys := make(map[string]bool, len(cliMeta))
	for _, m := range cliMeta {
		metaKeys[m.Key] = true
	}
	for _, rk := range extractJSKeys(roBlock, `rtKey:\s*"([a-z0-9_]+\.[a-z0-9_.]+)"`) {
		if !metaKeys[rk] {
			t.Errorf("options-schema.js references unknown rtKey %q", rk)
		}
	}
}

func TestProxyURLValidator_MalformedPercentEncodingFailClosedContract(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name         string
		relPath      string
		wantCatchErr string
	}{
		{
			name:         "runtime_config_js",
			relPath:      filepath.Join("assets", "js", "runtime-config.js"),
			wantCatchErr: `i18nKey("rt.err.invalidProxyUrl")`,
		},
		{
			name:         "settings_js",
			relPath:      filepath.Join("assets", "js", "settings.js"),
			wantCatchErr: `i18nKey("proxy.errInvalidProxyUrl")`,
		},
	}

	catchRe := regexp.MustCompile(`(?s)decodeURIComponent\([^)]+\).*?catch\s*\([^)]*\)\s*\{([^}]*)\}`)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(tc.relPath)
			if err != nil {
				t.Fatalf("read %s: %v", tc.relPath, err)
			}
			m := catchRe.FindStringSubmatch(string(raw))
			if len(m) < 2 {
				t.Fatalf("%s: missing decodeURIComponent try/catch block", tc.relPath)
			}
			catchBody := m[1]
			if !strings.Contains(catchBody, "return ") || !strings.Contains(catchBody, tc.wantCatchErr) {
				t.Fatalf("%s: decodeURIComponent catch block must fail closed returning %s, got:\n%s", tc.relPath, tc.wantCatchErr, catchBody)
			}
		})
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

func extractJSKeys(src, pattern string) []string {
	re := regexp.MustCompile(pattern)
	matches := re.FindAllStringSubmatch(src, -1)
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
