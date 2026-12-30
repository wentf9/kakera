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
	assertEmbeddedCSPHeader(t, recJS.Header())
	if ct := recJS.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("GET /js/automation.js Content-Type = %q, want javascript", ct)
	}
	jsBody := recJS.Body.String()
	for _, token := range []string{
		"kakeraAutomation",
		"/kakera/api/v1/watch/status",
		"/kakera/api/v1/watch/scan",
		"/kakera/api/v1/watch/history",
		"/kakera/api/v1/rss/feeds",
		"/kakera/api/v1/rss/refresh",
		"/kakera/api/v1/rss/rules",
		"/kakera/api/v1/rss/rules/test",
		"/kakera/api/v1/rss/items",
	} {
		if !strings.Contains(jsBody, token) {
			t.Errorf("embedded /js/automation.js missing token %q", token)
		}
	}

	recRelocJS := httptest.NewRecorder()
	h.ServeHTTP(recRelocJS, httptest.NewRequest(http.MethodGet, "/js/automation-relocate.js", nil))
	if recRelocJS.Code != http.StatusOK {
		t.Fatalf("GET /js/automation-relocate.js status = %d, want 200", recRelocJS.Code)
	}
	assertSecurityHeaders(t, recRelocJS.Header())
	assertEmbeddedCSPHeader(t, recRelocJS.Header())
	if ct := recRelocJS.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("GET /js/automation-relocate.js Content-Type = %q, want javascript", ct)
	}
	relocJSBody := recRelocJS.Body.String()
	for _, token := range []string{
		"kakeraAutomationRelocate",
		"/kakera/api/v1/relocate/status",
		"/kakera/api/v1/relocate/reconcile",
		"/kakera/api/v1/relocate/test",
		"/kakera/api/v1/relocate/history",
		"buildRelocateTestPayload",
		"parseRelocateSampleResponse",
	} {
		if !strings.Contains(relocJSBody, token) {
			t.Errorf("embedded /js/automation-relocate.js missing token %q", token)
		}
	}

	recHTML := httptest.NewRecorder()
	h.ServeHTTP(recHTML, httptest.NewRequest(http.MethodGet, "/", nil))
	if recHTML.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", recHTML.Code)
	}
	htmlBody := recHTML.Body.String()
	appIdx := strings.Index(htmlBody, `<script src="/app.js" defer></script>`)
	cfgIdx := strings.Index(htmlBody, `<script src="/js/config-panel.js" defer></script>`)
	relocIdx := strings.Index(htmlBody, `<script src="/js/automation-relocate.js" defer></script>`)
	autoIdx := strings.Index(htmlBody, `<script src="/js/automation.js" defer></script>`)
	settingsIdx := strings.Index(htmlBody, `<script src="/js/settings.js" defer></script>`)
	if appIdx < 0 || cfgIdx < 0 || relocIdx < 0 || autoIdx < 0 || settingsIdx < 0 {
		t.Fatalf("index.html missing required script tags (app=%d cfg=%d reloc=%d auto=%d settings=%d)",
			appIdx, cfgIdx, relocIdx, autoIdx, settingsIdx)
	}
	if relocIdx <= appIdx || relocIdx <= cfgIdx || relocIdx >= autoIdx || autoIdx >= settingsIdx {
		t.Errorf("index.html must load /js/automation-relocate.js before /js/automation.js, after /app.js & /js/config-panel.js, and before /js/settings.js")
	}
}

func TestAutomation_StaticContracts(t *testing.T) {
	defer goleak.VerifyNone(t)

	fileTokens := []struct {
		rel    string
		tokens []string
	}{
		{
			rel: filepath.Join("js", "api-client.js"),
			tokens: []string{
				"getRelocateStatus",
				"reconcileRelocate",
				"testRelocateRule",
				"listRelocateHistory",
				"isForbiddenError",
				`"/relocate/status"`,
				`"/relocate/reconcile"`,
				`"/relocate/test"`,
				`"/relocate/history"`,
			},
		},
		{
			rel: filepath.Join("js", "automation-relocate.js"),
			tokens: []string{
				"kakeraAutomationRelocate",
				"/kakera/api/v1/relocate/status",
				"/kakera/api/v1/relocate/reconcile",
				"/kakera/api/v1/relocate/test",
				"/kakera/api/v1/relocate/history?",
				"getRelocateStatus",
				"reconcileRelocate",
				"testRelocateRule",
				"listRelocateHistory",
				"isForbiddenApiError",
				"parseRelocateHintsText",
				"parseRelocateSampleResponse",
				"buildRelocateTestPayload",
				"cfg-automation",
				"data-auto-relocate-reconcile-all",
				"data-auto-relocate-dryrun-all",
				"data-auto-relocate-rule-run",
				"data-auto-relocate-rule-dryrun",
				"data-auto-relocate-rule-test",
				"data-auto-relocate-tester",
				"data-auto-relocate-test-mode",
				"data-auto-relocate-test-draft",
				"data-auto-relocate-test-hints",
				"data-auto-relocate-test-sample",
				"data-auto-relocate-test-submit",
				"data-auto-relocate-stage-draft",
				"data-auto-relocate-redacted-hint",
				"data-auto-relocate-preflight-warnings",
				"data-auto-relocate-trace-results",
				"data-auto-relocate-history",
				"data-auto-relocate-hist-rule",
				"data-auto-relocate-hist-action",
				"data-auto-relocate-hist-task",
				"sessionGen",
			},
		},
		{
			rel: filepath.Join("js", "automation.js"),
			tokens: []string{
				"kakeraAutomation",
				"kakeraAutomationRelocate",
				"openRelocateTester",
				`["watch", "relocate", "feeds", "rules", "activity"]`,
				"/kakera/api/v1/watch/status",
				"/kakera/api/v1/watch/scan",
				"/kakera/api/v1/watch/history?",
				"/kakera/api/v1/rss/feeds",
				"/kakera/api/v1/rss/refresh",
				"/kakera/api/v1/rss/rules",
				"/kakera/api/v1/rss/rules/test",
				"/episodes",
				"/kakera/api/v1/rss/items?",
				"/kakera/api/v1/categories",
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
				"data-auto-task-id",
				"task_ids",
				"task_id",
				"cfg-automation",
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
				"kakeraAutomation",
				"stageRelocateRule",
				"scrollToSubgroup",
				"openRelocateTester",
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
				"kakera_automation_relocate_rules_active",
				"kakera_automation_relocate_runs_total",
				"kakera_automation_relocate_relocated_total",
				"kakera_automation_relocate_ambiguous_total",
				"kakera_automation_relocate_settling_total",
				"kakera_automation_relocate_errors_total",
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
		if strings.Contains(src, ".maxLength") && (tc.rel == filepath.Join("js", "automation.js") || tc.rel == filepath.Join("js", "automation-relocate.js")) {
			t.Errorf("assets/%s must not set HTML .maxLength (UTF-16 units); enforce UTF-8 byte bounds in JS", tc.rel)
		}
	}
}
