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

func TestAutomation_BundleAndHTTPServing(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := NewHandler(Config{})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	recJS := httptest.NewRecorder()
	h.ServeHTTP(recJS, httptest.NewRequest(http.MethodGet, "/js/automation.js", nil))
	if recJS.Code != http.StatusOK {
		t.Fatalf("GET /js/automation.js status = %d, want 200", recJS.Code)
	}
	assertSecurityHeaders(t, recJS.Header())
	if ct := recJS.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("GET /js/automation.js Content-Type = %q, want javascript", ct)
	}
	jsBody := recJS.Body.String()
	for _, token := range []string{
		"kakeraAutomation",
		"/api/v2/watch/status",
		"/api/v2/watch/scan",
		"/api/v2/watch/history",
		"/api/v2/rss/feeds",
		"/api/v2/rss/refresh",
		"/api/v2/rss/rules",
		"/api/v2/rss/rules/test",
		"/api/v2/rss/items",
	} {
		if !strings.Contains(jsBody, token) {
			t.Errorf("embedded /js/automation.js missing token %q", token)
		}
	}

	recHTML := httptest.NewRecorder()
	h.ServeHTTP(recHTML, httptest.NewRequest(http.MethodGet, "/", nil))
	if recHTML.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", recHTML.Code)
	}
	htmlBody := recHTML.Body.String()
	appIdx := strings.Index(htmlBody, `<script src="/app.js" defer></script>`)
	rtIdx := strings.Index(htmlBody, `<script src="/js/runtime-config.js" defer></script>`)
	autoIdx := strings.Index(htmlBody, `<script src="/js/automation.js" defer></script>`)
	settingsIdx := strings.Index(htmlBody, `<script src="/js/settings.js" defer></script>`)
	if appIdx < 0 || rtIdx < 0 || autoIdx < 0 || settingsIdx < 0 {
		t.Fatalf("index.html missing required script tags (app=%d rt=%d auto=%d settings=%d)",
			appIdx, rtIdx, autoIdx, settingsIdx)
	}
	if autoIdx <= appIdx || autoIdx <= rtIdx || autoIdx >= settingsIdx {
		t.Errorf("index.html must load /js/automation.js after /app.js & /js/runtime-config.js and before /js/settings.js (app=%d rt=%d auto=%d settings=%d)",
			appIdx, rtIdx, autoIdx, settingsIdx)
	}
}

func TestAutomation_StaticContracts(t *testing.T) {
	defer goleak.VerifyNone(t)

	fileTokens := []struct {
		rel    string
		tokens []string
	}{
		{
			rel: filepath.Join("js", "automation.js"),
			tokens: []string{
				"kakeraAutomation",
				`["watch", "feeds", "rules", "activity"]`,
				"/api/v2/watch/status",
				"/api/v2/watch/scan",
				"/api/v2/watch/history?",
				"/api/v2/rss/feeds",
				"/api/v2/rss/refresh",
				"/api/v2/rss/rules",
				"/api/v2/rss/rules/test",
				"/episodes",
				"/api/v2/rss/items?",
				"/api/v2/categories",
				"clear_cookie",
				"clear_headers",
				"has_cookie",
				"episode_keys",
				"dedup_status",
				"smart_episode",
				"stop_on_match",
				"max_downloads_per_poll",
				"not_configured",
				"unauthorized",
				"kakera.confirm",
				"data-auto-watch-scan-all",
				"data-auto-watch-scan-dir",
				"data-auto-task-gid",
				"data-auto-feed-form",
				"data-auto-feed-clear-cookie",
				"data-auto-feed-clear-headers",
				"data-auto-rss-refresh-all",
				"data-auto-rule-form",
				"data-auto-rule-category",
				"auto-rule-category-list",
				"datalist",
				"sessionGen",
				"data-auto-rule-test-draft",
				"data-auto-rule-reset-ep",
				"data-auto-dryrun-panel",
				"data-auto-dryrun-results",
				"data-auto-activity-feed",
				"data-auto-activity-rule",
				"data-auto-activity-status",
				"data-auto-activity-search",
			},
		},
		{
			rel: filepath.Join("js", "settings.js"),
			tokens: []string{
				`"automation"`,
				"settings.navAutomation",
				"createAutomationModule",
				"kakeraAutomation",
				"automationModule.renderSection()",
				"automationModule.onActivate",
				"automationModule.onSessionReset()",
				"automationModule.onAuthChanged()",
				"automationModule.onStateChange()",
				"automationModule.refreshCurrentTab(true)",
				`detail:open`,
			},
		},
		{
			rel: filepath.Join("js", "status.js"),
			tokens: []string{
				"extractAutomationMetrics",
				"kakera_automation_watch_dirs_active",
				"kakera_automation_watch_scans_total",
				"kakera_automation_watch_files_total",
				"kakera_automation_rss_feeds_active",
				"kakera_automation_rss_rules_active",
				"kakera_automation_rss_polls_total",
				"kakera_automation_rss_items_total",
				`data-metrics-group", "automation"`,
				"diag.metricsAutomation",
			},
		},
	}

	rules := buildXSSGuardRules()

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
		for _, hit := range scanXSSGuardViolations(src, false, rules) {
			t.Errorf("assets/%s matched banned XSS/eval pattern %q", tc.rel, hit)
		}
		if strings.Contains(src, ".maxLength") && tc.rel == filepath.Join("js", "automation.js") {
			t.Errorf("assets/%s must not set HTML .maxLength (UTF-16 units); enforce UTF-8 byte bounds in JS", tc.rel)
		}
	}
}
