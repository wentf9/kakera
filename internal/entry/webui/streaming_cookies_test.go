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

func TestStreamingAndCookies_BundleAndHTTPServing(t *testing.T) {
	defer goleak.VerifyNone(t)

	h, err := NewHandler(Config{})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	recJS := httptest.NewRecorder()
	h.ServeHTTP(recJS, httptest.NewRequest(http.MethodGet, "/js/cookies.js", nil))
	if recJS.Code != http.StatusOK {
		t.Fatalf("GET /js/cookies.js status = %d, want 200", recJS.Code)
	}
	assertSecurityHeaders(t, recJS.Header())
	if ct := recJS.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("GET /js/cookies.js Content-Type = %q, want javascript", ct)
	}
	jsBody := recJS.Body.String()
	for _, token := range []string{
		"kakeraCookies",
		"/api/v2/http/cookies",
		"/api/v2/http/cookies/import",
		"/api/v2/http/cookies?domain=",
		"not_configured",
		"kakera.confirm",
	} {
		if !strings.Contains(jsBody, token) {
			t.Errorf("embedded /js/cookies.js missing token %q", token)
		}
	}

	recHTML := httptest.NewRecorder()
	h.ServeHTTP(recHTML, httptest.NewRequest(http.MethodGet, "/", nil))
	if recHTML.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", recHTML.Code)
	}
	htmlBody := recHTML.Body.String()
	autoIdx := strings.Index(htmlBody, `<script src="/js/automation.js" defer></script>`)
	cookiesIdx := strings.Index(htmlBody, `<script src="/js/cookies.js" defer></script>`)
	settingsIdx := strings.Index(htmlBody, `<script src="/js/settings.js" defer></script>`)
	if autoIdx < 0 || cookiesIdx < 0 || settingsIdx < 0 {
		t.Fatalf("index.html missing required script tags (auto=%d cookies=%d settings=%d)",
			autoIdx, cookiesIdx, settingsIdx)
	}
	if cookiesIdx <= autoIdx || cookiesIdx >= settingsIdx {
		t.Errorf("index.html must load /js/cookies.js after /js/automation.js and before /js/settings.js (auto=%d cookies=%d settings=%d)",
			autoIdx, cookiesIdx, settingsIdx)
	}
}

func TestStreamingAndCookies_StaticContracts(t *testing.T) {
	defer goleak.VerifyNone(t)

	fileTokens := []struct {
		rel    string
		tokens []string
	}{
		{
			rel: "app.js",
			tokens: []string{
				`dash: "DASH"`,
				`addMetalink: "aria2.addMetalink"`,
				`hasMetalink`,
				`hasHTTPCookies`,
				`hasHLSLive`,
				`dash+http://`,
				`.mpd`,
			},
		},
		{
			rel: filepath.Join("js", "add.js"),
			tokens: []string{
				`METALINK: "metalink"`,
				`MAX_METALINK_RAW_BYTES`,
				`data-add-tab", "metalink"`,
				`add-metalink-dropzone`,
				`add-metalink-select-file`,
				`/api/v2/tasks/metalink`,
				`aria2.addMetalink`,
				`metalink_base64`,
				`DASH (.mpd)`,
			},
		},
		{
			rel: filepath.Join("js", "tasks.js"),
			tokens: []string{
				`"dash"`,
				`dash: "DASH"`,
				`/finish`,
				`task.action.finishRecording`,
				`toast.finishRecordingNotLive`,
			},
		},
		{
			rel: filepath.Join("js", "detail.js"),
			tokens: []string{
				`dash: "DASH"`,
				`/finish`,
				`detail.action.finishRecording`,
				`toast.finishRecordingNotLive`,
			},
		},
		{
			rel: filepath.Join("js", "cookies.js"),
			tokens: []string{
				"kakeraCookies",
				"/api/v2/http/cookies",
				"/api/v2/http/cookies/import",
				"/api/v2/http/cookies?domain=",
				"data-cookies-ephemeral-notice",
				"data-cookies-import-form",
				"data-cookies-mode",
				"data-cookies-table",
				"data-cookies-clear-all",
				"data-cookies-clear-domain",
				"file_count",
				"runtime_count",
				"total_count",
				"secure_count",
				"http_only_count",
				"session_count",
				"expired_count",
				"not_configured",
				"kakera.confirm",
			},
		},
		{
			rel: filepath.Join("js", "settings.js"),
			tokens: []string{
				`"http-cookies"`,
				"settings.navHttpCookies",
				"createCookiesModule",
				"kakeraCookies",
				"cookiesModule.renderSection()",
				"cookiesModule.onActivate",
				"cookiesModule.onSessionReset()",
				"cookiesModule.onAuthChanged()",
				"cookiesModule.onStateChange()",
				"cookiesModule.refresh(true)",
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
		if tc.rel == filepath.Join("js", "cookies.js") && strings.Contains(src, ".maxLength") {
			t.Errorf("assets/%s must not set HTML .maxLength (UTF-16 units); enforce UTF-8 byte bounds in JS", tc.rel)
		}
	}
}
