package main

import (
	jsonv2 "encoding/json/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/internal/host/config"
)

func TestBTAntiLeechWebUIConfigBijection(t *testing.T) {
	defer goleak.VerifyNone(t)

	wantKeys := collectBTAntiLeechFieldKeys(t)
	assertBTAntiLeechSubgroupBijection(t, wantKeys)
	t.Run("all_four_locales_cover_all_25_bt_anti_leech_fields", func(t *testing.T) {
		assertBTAntiLeechLocalesComplete(t, wantKeys)
	})
}

func collectBTAntiLeechFieldKeys(t *testing.T) []string {
	t.Helper()
	var wantKeys []string
	for _, spec := range config.AllFieldSpecs() {
		if strings.HasPrefix(spec.Key, "bt.anti_leech.") {
			wantKeys = append(wantKeys, spec.Key)
		}
	}
	slices.Sort(wantKeys)
	if len(wantKeys) != 25 {
		t.Fatalf("expected 25 bt.anti_leech.* specs in config.AllFieldSpecs(), got %d: %v", len(wantKeys), wantKeys)
	}
	return wantKeys
}

func assertBTAntiLeechSubgroupBijection(t *testing.T, wantKeys []string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "entry", "webui", "assets", "js", "config-panel.js"))
	if err != nil {
		t.Fatalf("read config-panel.js: %v", err)
	}
	src := string(raw)

	start := strings.Index(src, "const BT_ANTI_LEECH_SUBGROUPS = Object.freeze({")
	if start < 0 {
		t.Fatal("config-panel.js missing BT_ANTI_LEECH_SUBGROUPS definition")
	}
	rest := src[start:]
	end := strings.Index(rest, "});")
	if end < 0 {
		t.Fatal("config-panel.js unterminated BT_ANTI_LEECH_SUBGROUPS block")
	}

	validSubgroups := map[string]bool{"core": true, "download": true, "lists": true, "progress": true}
	entryRE := regexp.MustCompile(`"(bt\.anti_leech\.[a-z_]+)":\s*"([a-z]+)"`)
	matches := entryRE.FindAllStringSubmatch(rest[:end], -1)
	seen := make(map[string]int, len(matches))
	gotKeys := make([]string, 0, len(matches))
	for _, m := range matches {
		k, sub := m[1], m[2]
		if !validSubgroups[sub] {
			t.Errorf("bt.anti_leech key %q mapped to invalid subgroup %q", k, sub)
		}
		seen[k]++
		if seen[k] > 1 {
			t.Errorf("duplicate bt.anti_leech key in config-panel.js: %s", k)
		}
		gotKeys = append(gotKeys, k)
	}
	slices.Sort(gotKeys)

	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("config-panel.js BT_ANTI_LEECH_SUBGROUPS keys do not match config.AllFieldSpecs():\ngot:  %v\nwant: %v", gotKeys, wantKeys)
	}
}

func assertBTAntiLeechLocalesComplete(t *testing.T, wantKeys []string) {
	t.Helper()
	for _, loc := range []string{"en.json", "zh-CN.json", "zh-TW.json", "ja.json"} {
		p := filepath.Join("..", "..", "internal", "entry", "webui", "assets", "locales", loc)
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read locale %s: %v", loc, err)
		}
		var root map[string]any
		if err := jsonv2.Unmarshal(data, &root); err != nil {
			t.Fatalf("decode locale %s: %v", loc, err)
		}
		assertBTAntiLeechLocaleKeys(t, loc, root, wantKeys)
	}
}

func assertBTAntiLeechLocaleKeys(t *testing.T, loc string, root map[string]any, wantKeys []string) {
	t.Helper()
	for _, key := range wantKeys {
		for _, leaf := range []string{"label", "desc"} {
			s, ok := lookupNestedJSON(root, "cfg.field."+key+"."+leaf).(string)
			if !ok || strings.TrimSpace(s) == "" {
				t.Errorf("locale %s missing non-empty cfg.field.%s.%s", loc, key, leaf)
			}
		}
	}
}

func lookupNestedJSON(root map[string]any, dotPath string) any {
	var cur any = root
	for part := range strings.SplitSeq(dotPath, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur, ok = m[part]
		if !ok {
			return nil
		}
	}
	return cur
}
