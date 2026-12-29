package webui

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

func TestLocationAndPieces_BundleAndHTTPServing(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := NewHandler(Config{})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	recJS := httptest.NewRecorder()
	h.ServeHTTP(recJS, httptest.NewRequest(http.MethodGet, "/js/detail.js", nil))
	if recJS.Code != http.StatusOK {
		t.Fatalf("GET /js/detail.js status = %d, want 200", recJS.Code)
	}
	assertSecurityHeaders(t, recJS.Header())
	assertEmbeddedCSPHeader(t, recJS.Header())
	if ct := recJS.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("GET /js/detail.js Content-Type = %q, want javascript", ct)
	}

	recCSS := httptest.NewRecorder()
	h.ServeHTTP(recCSS, httptest.NewRequest(http.MethodGet, "/css/detail.css", nil))
	if recCSS.Code != http.StatusOK {
		t.Fatalf("GET /css/detail.css status = %d, want 200", recCSS.Code)
	}
	assertSecurityHeaders(t, recCSS.Header())
	assertEmbeddedCSPHeader(t, recCSS.Header())
	if ct := recCSS.Header().Get("Content-Type"); !strings.Contains(ct, "text/css") {
		t.Errorf("GET /css/detail.css Content-Type = %q, want text/css", ct)
	}
	cssSrc := recCSS.Body.String()
	for _, cls := range []string{
		".detail-relocate-form",
		".detail-relocate-options",
		".detail-relocate-option",
		".detail-relocate-hint",
		".detail-relocate-actions",
	} {
		if !strings.Contains(cssSrc, cls) {
			t.Errorf("embedded /css/detail.css missing rule %q", cls)
		}
	}
}

func TestLocationAndPieces_StaticContracts(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := NewHandler(Config{})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/js/detail.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /js/detail.js status = %d, want 200", rec.Code)
	}
	jsSrc := rec.Body.String()

	// Piece & peer bitfield percentage helpers (runtime behavior verified in
	// cmd/kakera/webui_js_validators_test.go TestWebUI_LocationAndPiecesRuntimeNode).
	for _, token := range []string{
		"formatPiecePct",
		"bitfieldProgressPct",
	} {
		if !strings.Contains(jsSrc, token) {
			t.Errorf("embedded /js/detail.js missing piece percentage helper %q", token)
		}
	}
	if strings.Contains(jsSrc, "Math.round((completed / numPieces) * 100)") {
		t.Error("detail.js must not round piece completion with Math.round((completed / numPieces) * 100)")
	}
	if strings.Contains(jsSrc, "Math.round((set / total) * 100)") {
		t.Error("detail.js must not round peer bitfield progress with Math.round((set / total) * 100)")
	}

	// Relocate Directory structural surface contracts (DOM hooks, endpoint, wire keys, toasts).
	for _, token := range []string{
		"RELOCATE_BLOCKED_STATES",
		"data-detail-relocate",
		"detail-relocate-dir",
		"detail-relocate-move-files",
		"detail-relocate-auto-resume",
		"data-detail-relocate-submit",
		`"/kakera/api/v1/tasks/"`,
		`"/location"`,
		"move_files",
		"auto_resume",
		"resume",
		"toast.relocateSuccess",
		"toast.relocateFailed",
	} {
		if !strings.Contains(jsSrc, token) {
			t.Errorf("embedded /js/detail.js missing relocate contract token %q", token)
		}
	}

	rules := buildXSSGuardRules()
	for _, hit := range scanXSSGuardViolations(jsSrc, false, rules) {
		t.Errorf("embedded /js/detail.js matched banned XSS/eval pattern %q", hit)
	}
}

func TestLocationAndPieces_I18nRelocateKeys(t *testing.T) {
	defer goleak.VerifyNone(t)

	sub, err := openEmbeddedAssets()
	if err != nil {
		t.Fatalf("openEmbeddedAssets(): %v", err)
	}
	reg, err := loadLocaleRegistry(sub)
	if err != nil {
		t.Fatalf("loadLocaleRegistry(): %v", err)
	}

	wantPlaceholders := map[string][]string{
		"detail.relocate.title":          nil,
		"detail.relocate.desc":           nil,
		"detail.relocate.dirLabel":       nil,
		"detail.relocate.dirPlaceholder": nil,
		"detail.relocate.moveFilesLabel": nil,
		"detail.relocate.moveFilesHint":  nil,
		"detail.relocate.resumeLabel":    nil,
		"detail.relocate.resumeHint":     nil,
		"detail.relocate.lockedReason":   {"state"},
		"detail.relocate.emptyDir":       nil,
		"detail.relocate.submit":         nil,
		"detail.relocate.submitting":     nil,
		"toast.relocateSuccess":          nil,
		"toast.relocateFailed":           {"message"},
	}
	placeholderRE := regexp.MustCompile(`\{([a-zA-Z0-9_.-]+)\}`)

	for _, loc := range reg.locales {
		cat := loadFlatCatalog(t, sub, loc.File)
		for key, wantPh := range wantPlaceholders {
			entry, ok := cat[key]
			if !ok {
				t.Errorf("locale %q missing key %q", loc.Code, key)
				continue
			}
			if entry.isPlural() || strings.TrimSpace(entry.scalar) == "" {
				t.Errorf("locale %q key %q must be a non-empty scalar string", loc.Code, key)
				continue
			}
			gotPh := extractPlaceholders(placeholderRE, entry.scalar)
			if !slices.Equal(gotPh, wantPh) {
				t.Errorf("locale %q key %q placeholders = %v, want %v", loc.Code, key, gotPh, wantPh)
			}
		}
	}
}
