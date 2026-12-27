package main

import (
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

	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "entry", "webui", "assets", "js", "runtime-config.js"))
	if err != nil {
		t.Fatalf("read runtime-config.js: %v", err)
	}
	src := string(raw)

	keyRE := regexp.MustCompile(`key:\s*"(bt\.anti_leech\.[a-z_]+)"`)
	matches := keyRE.FindAllStringSubmatch(src, -1)
	seen := make(map[string]int, len(matches))
	gotKeys := make([]string, 0, len(matches))
	for _, m := range matches {
		seen[m[1]]++
		if seen[m[1]] > 1 {
			t.Errorf("duplicate bt.anti_leech key in runtime-config.js: %s", m[1])
		}
		gotKeys = append(gotKeys, m[1])
	}
	slices.Sort(gotKeys)

	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("runtime-config.js bt.anti_leech.* keys do not match config.AllFieldSpecs():\ngot:  %v\nwant: %v", gotKeys, wantKeys)
	}
}
