package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

func TestBTAntiLeechStaticContracts(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := NewHandler(Config{})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/js/bt-bans.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /js/bt-bans.js status = %d, want 200", rec.Code)
	}
	assertSecurityHeaders(t, rec.Header())
	assertEmbeddedCSPHeader(t, rec.Header())

	bansRaw, err := os.ReadFile(filepath.Join("assets", "js", "bt-bans.js"))
	if err != nil {
		t.Fatalf("read bt-bans.js: %v", err)
	}
	bansSrc := string(bansRaw)

	for _, needle := range []string{
		"kakeraBtBans",
		`"/kakera/api/v1/bt/bans"`,
		`"/kakera/api/v1/bt/rules/refresh"`,
		`"data-bt-rules-refresh"`,
		`encodeURIComponent(prefix)`,
		`kakera.confirm`,
		`preserveError: true`,
		`mutatingAction`,
		`"cfg-bt"`,
	} {
		if !strings.Contains(bansSrc, needle) {
			t.Errorf("bt-bans.js missing required token %q", needle)
		}
	}

	if strings.Contains(bansSrc, `reasonInput.maxLength`) {
		t.Error("bt-bans.js must not set reasonInput.maxLength (UTF-16 units); enforce 128 UTF-8 bytes in JS")
	}

	settingsRaw, err := os.ReadFile(filepath.Join("assets", "js", "settings.js"))
	if err != nil {
		t.Fatalf("read settings.js: %v", err)
	}
	settingsSrc := string(settingsRaw)
	for _, needle := range []string{
		`"bt-bans"`,
		"kakeraBtBans",
	} {
		if !strings.Contains(settingsSrc, needle) {
			t.Errorf("settings.js missing required token %q", needle)
		}
	}

	rules := buildXSSGuardRules()
	for name, src := range map[string]string{
		"bt-bans.js":  bansSrc,
		"settings.js": settingsSrc,
	} {
		for _, hit := range scanXSSGuardViolations(src, false, rules) {
			t.Errorf("%s matched banned XSS/eval pattern %q", name, hit)
		}
	}
}
