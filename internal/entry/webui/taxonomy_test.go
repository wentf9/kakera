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

func TestTaxonomy_BundleAndHTTPServing(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := NewHandler(Config{})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	recJS := httptest.NewRecorder()
	h.ServeHTTP(recJS, httptest.NewRequest(http.MethodGet, "/js/taxonomy.js", nil))
	if recJS.Code != http.StatusOK {
		t.Fatalf("GET /js/taxonomy.js status = %d, want 200", recJS.Code)
	}
	assertSecurityHeaders(t, recJS.Header())
	if ct := recJS.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("GET /js/taxonomy.js Content-Type = %q, want javascript", ct)
	}
	jsBody := recJS.Body.String()
	for _, token := range []string{
		"kakera.taxonomy",
		"/api/v2/categories",
		"/api/v2/tags",
		"taxonomy:changed",
	} {
		if !strings.Contains(jsBody, token) {
			t.Errorf("embedded /js/taxonomy.js missing token %q", token)
		}
	}

	recHTML := httptest.NewRecorder()
	h.ServeHTTP(recHTML, httptest.NewRequest(http.MethodGet, "/", nil))
	if recHTML.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", recHTML.Code)
	}
	htmlBody := recHTML.Body.String()
	appIdx := strings.Index(htmlBody, `<script src="/app.js" defer></script>`)
	taxIdx := strings.Index(htmlBody, `<script src="/js/taxonomy.js" defer></script>`)
	addIdx := strings.Index(htmlBody, `<script src="/js/add.js" defer></script>`)
	tasksIdx := strings.Index(htmlBody, `<script src="/js/tasks.js" defer></script>`)
	detailIdx := strings.Index(htmlBody, `<script src="/js/detail.js" defer></script>`)
	if appIdx < 0 || taxIdx < 0 || addIdx < 0 || tasksIdx < 0 || detailIdx < 0 {
		t.Fatalf("index.html missing required script tags (app=%d tax=%d add=%d tasks=%d detail=%d)",
			appIdx, taxIdx, addIdx, tasksIdx, detailIdx)
	}
	if taxIdx <= appIdx || taxIdx >= addIdx || taxIdx >= tasksIdx || taxIdx >= detailIdx {
		t.Errorf("index.html must load /js/taxonomy.js after /app.js and before consumer modules (app=%d tax=%d add=%d tasks=%d detail=%d)",
			appIdx, taxIdx, addIdx, tasksIdx, detailIdx)
	}
}

func TestTaxonomy_StaticContracts(t *testing.T) {
	defer goleak.VerifyNone(t)

	fileTokens := []struct {
		rel    string
		tokens []string
	}{
		{
			rel: "app.js",
			tokens: []string{
				"hasCategories",
				"hasTags",
				`v2Features.includes("categories")`,
				`v2Features.includes("tags")`,
				"api.taxonomy.refresh",
			},
		},
		{
			rel: filepath.Join("js", "taxonomy.js"),
			tokens: []string{
				"kakera.taxonomy",
				"/api/v2/categories",
				"/api/v2/tags",
				"/category",
				"/tags",
				"encodeCategoryPath",
				"encodeTagPath",
				"validateCategoryName",
				"validateTagName",
				"parseTagInput",
				"createCategoryBadge",
				"createTagChip",
				"formatCategorySummary",
				"session:reset",
				"taxonomy:changed",
			},
		},
		{
			rel: filepath.Join("js", "tasks.js"),
			tokens: []string{
				"task-category-filter",
				"task-tag-filter-bar",
				"btn-bulk-category",
				"btn-bulk-tags",
				"setTaskCategory",
				"addTaskTags",
				"removeTaskTags",
				"setTaskTags",
				"createCategoryBadge",
				"createTagChip",
				"taxonomy:changed",
			},
		},
		{
			rel: filepath.Join("js", "add.js"),
			tokens: []string{
				"add-category",
				"add-category-preview",
				"add-tags-input",
				`"/api/v2/tasks"`,
				`"/api/v2/tasks/torrent"`,
				`"aria2.addUri"`,
				`"aria2.addTorrent"`,
				"formatCategorySummary",
				"taxonomy:changed",
			},
		},
		{
			rel: filepath.Join("js", "detail.js"),
			tokens: []string{
				"detail-category-select",
				"detail-tag-input",
				"setTaskCategory",
				"addTaskTags",
				"removeTaskTag",
				"taxonomyEditor",
				"taxonomy:changed",
			},
		},
		{
			rel: filepath.Join("js", "settings.js"),
			tokens: []string{
				`"taxonomy"`,
				"settings.navTaxonomy",
				"renderTaxonomySection",
				"data-tax-cat-new",
				"data-tax-cat-name",
				"data-tax-cat-save-dir",
				"data-tax-cat-temp-dir",
				"data-tax-cat-dl-limit",
				"data-tax-cat-ul-limit",
				"data-tax-cat-seed-ratio",
				"data-tax-cat-seed-time",
				"data-tax-cat-bt-seq",
				"data-tax-cat-adv-toggle",
				"data-tax-clear-field",
				"data-tax-cat-edit",
				"data-tax-cat-delete",
				"data-tax-tag-input",
				"data-tax-tag-submit",
				"data-tax-tag-delete",
				"createCategory",
				"patchCategory",
				"deleteCategory",
				"createTags",
				"deleteTag",
				"clear_keys",
				"affected_tasks",
			},
		},
	}

	forbiddenSinks := []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write"}

	for _, tc := range fileTokens {
		raw, err := os.ReadFile(filepath.Join("assets", tc.rel))
		if err != nil {
			t.Fatalf("read assets/%s: %v", tc.rel, err)
		}
		src := string(raw)
		for _, tok := range tc.tokens {
			if !strings.Contains(src, tok) {
				t.Errorf("assets/%s missing required token %q", tc.rel, tok)
			}
		}
		for _, sink := range forbiddenSinks {
			if strings.Contains(src, sink) {
				t.Errorf("assets/%s contains forbidden HTML sink %q", tc.rel, sink)
			}
		}
	}

	settingsRaw, err := os.ReadFile(filepath.Join("assets", "js", "settings.js"))
	if err != nil {
		t.Fatalf("read assets/js/settings.js: %v", err)
	}
	if strings.Contains(string(settingsRaw), "nameInput.maxLength") {
		t.Error("assets/js/settings.js must not set nameInput.maxLength (HTML maxlength counts UTF-16 code units, not UTF-8 bytes); validate 128 UTF-8 bytes in JS instead")
	}
}
