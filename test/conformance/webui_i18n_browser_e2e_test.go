//go:build e2e

package conformance

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/httpserver"
	"github.com/wentf9/kakera/internal/entry/webui"
	"go.uber.org/goleak"
)

func newWebUII18nServer(
	t *testing.T,
	env *conformanceEnv,
	secretStr string,
	uiHandler *webui.Handler,
) (*httptest.Server, func()) {
	t.Helper()
	var apiSec secret.Box
	if secretStr != "" {
		apiSec = secret.New(secretStr)
	}
	apiH, err := api.NewHandler(api.Config{
		Engine:               env.eng,
		Secret:               apiSec,
		BuildVersion:         testV2BuildVersion,
		Logger:               slog.New(slog.DiscardHandler),
		SSEKeepaliveInterval: algebraic.FromStdDuration(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("api.NewHandler: %v", err)
	}
	gwSrv, err := httpserver.NewServer(httpserver.Config{
		NativeAPI: apiH,
		WebUI:     uiHandler,
		Logger:    slog.New(slog.DiscardHandler),
	})
	if err != nil {
		_ = apiH.Shutdown(context.Background())
		t.Fatalf("httpserver.NewServer: %v", err)
	}
	ts := httptest.NewServer(gwSrv.Handler())
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = apiH.Shutdown(ctx)
		_ = gwSrv.Shutdown(ctx)
		ts.Close()
	}
	return ts, cleanup
}

func TestBuiltInWebUI_I18nBrowserE2E(t *testing.T) {
	defer goleak.VerifyNone(t)
	chromeBin := findChromeBinary(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	payload := []byte("Kakera built-in WebUI i18n E2E payload\n")
	dlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(payload)
	}))
	defer dlSrv.Close()

	uiHandler, err := webui.NewHandler(webui.Config{
		Title:         "My <NAS> Hub",
		DefaultLocale: "en",
	})
	if err != nil {
		t.Fatalf("webui.NewHandler: %v", err)
	}
	ts, closeServer := newWebUII18nServer(t, env, testRPCSecret, uiHandler)
	defer closeServer()

	// Verify compat.aria2 is NOT mounted: POST falls through to WebUI (405 Method Not Allowed).
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, ts.URL+"/compat/aria2/jsonrpc", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("new POST /compat/aria2/jsonrpc: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /compat/aria2/jsonrpc: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /compat/aria2/jsonrpc status = %d, want 405 (Aria2 compat unmounted)", resp.StatusCode)
	}

	browser := startAriaNgBrowser(t, chromeBin)
	defer browser.close()
	browser.enableConsoleErrorCapture()
	installWebUICSPCapture(browser)

	_ = browser.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": fmt.Sprintf(`sessionStorage.setItem('kakera_api_secret', %q);`, testRPCSecret),
	})

	browser.navigate(ts.URL + "/")
	waitBuiltInWebUIConnected(browser)

	verifyBuiltInWebUIInitialEnglish(t, browser)
	verifyBuiltInWebUIDownloadAndZhCNSwitch(t, browser, dlSrv.URL+"/sample.bin")
	verifyBuiltInWebUIErrorRetranslationAndPersistence(t, browser, ts.URL)
	verifyBuiltInWebUII18nEngineUnitContract(t, browser)

	assertNoWebUICSPViolations(t, browser)
	browser.assertCleanAndOffline()
}

func waitBuiltInWebUIConnected(browser *ariaNgBrowserSession) {
	browser.waitFor(browserStepTimeout, "built-in WebUI connected via API v1 + SSE and populated locale selector",
		fmt.Sprintf(`document.getElementById('version-badge') && `+
			`document.getElementById('version-badge').textContent.trim() === %q && `+
			`window.kakera && window.kakera.state.connected === true && `+
			`window.kakera.state.capabilities.apiV1 === true && `+
			`window.kakera.state.sseState === 'connected' && `+
			`document.querySelectorAll('#locale-select option').length === 4`, testV2BuildVersion))
}

func verifyBuiltInWebUIInitialEnglish(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()

	if got := browser.evalString(`document.title`); got != "My <NAS> Hub" {
		t.Fatalf("document.title = %q, want %q", got, "My <NAS> Hub")
	}
	if got := browser.evalString(`document.getElementById('brand-title').textContent`); got != "My <NAS> Hub" {
		t.Fatalf("#brand-title = %q, want %q", got, "My <NAS> Hub")
	}
	if got := browser.evalString(`document.documentElement.lang`); got != "en" {
		t.Fatalf("<html lang> = %q, want %q", got, "en")
	}
	if got := browser.evalString(`document.getElementById('btn-add-open').textContent.trim()`); got != "+ Add Download" {
		t.Fatalf("#btn-add-open = %q, want %q", got, "+ Add Download")
	}
	gotOpts := browser.evalString(
		`Array.from(document.querySelectorAll('#locale-select option')).map(o => o.value + ':' + o.textContent).join(',')`)
	if gotOpts != "en:English,zh-CN:简体中文,zh-TW:繁體中文,ja:日本語" {
		t.Fatalf("locale selector options = %q", gotOpts)
	}
}

func verifyBuiltInWebUIDownloadAndZhCNSwitch(t *testing.T, browser *ariaNgBrowserSession, downloadURL string) {
	t.Helper()

	_ = browser.evalAny(fmt.Sprintf(`(() => {
		document.getElementById('btn-add-open').click();
		const uris = document.getElementById('add-uris');
		uris.value = %q;
		uris.dispatchEvent(new Event('input', { bubbles: true }));
		const out = document.getElementById('add-out');
		out.value = 'i18n-test.bin';
		out.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('#add-panel form.add-form').requestSubmit();
	})()`, downloadURL))

	browser.waitFor(browserStepTimeout, "completed task card in English",
		`document.body.innerText.includes('i18n-test.bin') && `+
			`Array.from(document.querySelectorAll('.task-card .badge-state')).some(b => b.textContent.trim().toLowerCase() === 'completed')`)

	_ = browser.evalAny(`(() => {
		const sel = document.getElementById('locale-select');
		sel.value = 'zh-CN';
		sel.dispatchEvent(new Event('change', { bubbles: true }));
	})()`)

	browser.waitFor(browserStepTimeout, "zh-CN translations applied",
		`document.documentElement.lang === 'zh-CN' && document.getElementById('btn-add-open').textContent.trim() === '+ 添加下载'`)

	if got := browser.evalString(`document.title`); got != "My <NAS> Hub" {
		t.Fatalf("document.title after zh-CN switch = %q, want %q", got, "My <NAS> Hub")
	}
	if got := browser.evalString(`localStorage.getItem('kakera_locale')`); got != "zh-CN" {
		t.Fatalf("localStorage kakera_locale = %q, want %q", got, "zh-CN")
	}
	if got := browser.evalString(`document.getElementById('btn-theme').textContent.trim()`); got != "主题：自动" {
		t.Fatalf("#btn-theme = %q, want %q", got, "主题：自动")
	}
	if got := browser.evalString(`document.getElementById('btn-poll').textContent.trim()`); got != "实时：开" {
		t.Fatalf("#btn-poll = %q, want %q", got, "实时：开")
	}
	if got := browser.evalString(`document.getElementById('features-label').textContent`); !strings.HasPrefix(got, "支持功能：") {
		t.Fatalf("#features-label = %q, want prefix %q", got, "支持功能：")
	}
	if got := browser.evalString(`document.getElementById('last-updated').textContent`); !strings.HasPrefix(got, "已更新 ") {
		t.Fatalf("#last-updated = %q, want prefix %q", got, "已更新 ")
	}
	if got := browser.evalString(`document.getElementById('api-endpoint-label').textContent`); !strings.HasPrefix(got, "API：") {
		t.Fatalf("#api-endpoint-label = %q, want prefix %q", got, "API：")
	}
	if !browser.evalBool(`Array.from(document.querySelectorAll('.task-card .badge-state')).some(b => b.textContent.trim() === '已完成')`) {
		t.Fatalf("task status badge was not translated to 已完成")
	}
	if !browser.evalBool(`Array.from(document.querySelectorAll('.task-card button')).some(b => b.textContent.trim() === '清除')`) {
		t.Fatalf("task clear action button was not translated to 清除")
	}

	_ = browser.evalAny(`(() => {
		const input = document.getElementById('task-search');
		input.value = '已完成';
		input.dispatchEvent(new Event('input', { bubbles: true }));
	})()`)
	if !browser.evalBool(`document.querySelectorAll('.task-card').length === 1`) {
		t.Fatalf("localized status search '已完成' did not match completed task")
	}

	_ = browser.evalAny(`(() => {
		const input = document.getElementById('task-search');
		input.value = '不存在的任务';
		input.dispatchEvent(new Event('input', { bubbles: true }));
	})()`)
	if got := browser.evalString(`document.querySelector('.empty-state').textContent.trim()`); got != "没有匹配筛选条件的下载任务。" {
		t.Fatalf("localized empty filter message = %q", got)
	}
	_ = browser.evalAny(`(() => {
		const input = document.getElementById('task-search');
		input.value = '';
		input.dispatchEvent(new Event('input', { bubbles: true }));
	})()`)
}

func verifyBuiltInWebUIErrorRetranslationAndPersistence(t *testing.T, browser *ariaNgBrowserSession, baseURL string) {
	t.Helper()

	_ = browser.evalAny(`(() => {
		document.getElementById('btn-add-open').click();
		const uris = document.getElementById('add-uris');
		uris.value = '   ';
		uris.dispatchEvent(new Event('input', { bubbles: true }));
		document.querySelector('#add-panel form.add-form').requestSubmit();
	})()`)
	browser.waitFor(browserStepTimeout, "zh-CN empty URI alert",
		`document.querySelector('#add-panel .alert[role="alert"]') && `+
			`document.querySelector('#add-panel .alert[role="alert"]').textContent.trim() === '请至少输入一条下载链接。'`)

	_ = browser.evalAny(`(() => {
		const sel = document.getElementById('locale-select');
		sel.value = 'ja';
		sel.dispatchEvent(new Event('change', { bubbles: true }));
	})()`)
	browser.waitFor(browserStepTimeout, "active add-panel error re-translated to ja",
		`document.documentElement.lang === 'ja' && `+
			`document.querySelector('#add-panel .alert[role="alert"]') && `+
			`document.querySelector('#add-panel .alert[role="alert"]').textContent.trim() === 'ダウンロード URI を1件以上入力してください。'`)

	_ = browser.evalAny(`window.__preReload = true;`)
	if !browser.evalBool(`window.__preReload === true`) {
		t.Fatalf("failed to set __preReload sentinel before ja reload")
	}
	_ = browser.call("Page.reload", map[string]any{"ignoreCache": true})
	browser.waitFor(browserStepTimeout, "persisted ja after true reload",
		`window.__preReload === undefined && document.documentElement.lang === 'ja' && `+
			`document.getElementById('btn-add-open').textContent.trim() === '+ ダウンロードを追加' && `+
			`document.getElementById('locale-select').value === 'ja'`)

	_ = browser.evalAny(`window.__preReload = true;`)
	browser.navigate(baseURL + "/?lang=zh-TW")
	browser.waitFor(browserStepTimeout, "query override zh-TW",
		`window.__preReload === undefined && document.documentElement.lang === 'zh-TW' && `+
			`document.getElementById('btn-add-open').textContent.trim() === '+ 新增下載' && `+
			`document.getElementById('locale-select').value === 'zh-TW' && `+
			`location.search.includes('lang=zh-TW')`)
	if got := browser.evalString(`localStorage.getItem('kakera_locale')`); got != "ja" {
		t.Fatalf("query ?lang=zh-TW unexpectedly overwrote stored locale: got %q, want %q", got, "ja")
	}

	_ = browser.evalAny(`(() => {
		const sel = document.getElementById('locale-select');
		sel.value = 'zh-CN';
		sel.dispatchEvent(new Event('change', { bubbles: true }));
	})()`)
	browser.waitFor(browserStepTimeout, "manual switch to zh-CN strips ?lang= query param",
		`document.documentElement.lang === 'zh-CN' && `+
			`document.getElementById('btn-add-open').textContent.trim() === '+ 添加下载' && `+
			`document.getElementById('locale-select').value === 'zh-CN' && `+
			`!location.search.includes('lang=')`)
	if got := browser.evalString(`location.search`); strings.Contains(got, "lang=") {
		t.Fatalf("location.search still contains lang= after manual locale switch: %q", got)
	}
	if got := browser.evalString(`localStorage.getItem('kakera_locale')`); got != "zh-CN" {
		t.Fatalf("localStorage kakera_locale after manual switch = %q, want %q", got, "zh-CN")
	}

	_ = browser.evalAny(`window.__preReload = true;`)
	if !browser.evalBool(`window.__preReload === true`) {
		t.Fatalf("failed to set __preReload sentinel before post-cleanup reload")
	}
	_ = browser.call("Page.reload", map[string]any{"ignoreCache": true})
	browser.waitFor(browserStepTimeout, "persisted zh-CN after true reload without ?lang=",
		`window.__preReload === undefined && document.documentElement.lang === 'zh-CN' && `+
			`document.getElementById('btn-add-open').textContent.trim() === '+ 添加下载' && `+
			`document.getElementById('locale-select').value === 'zh-CN' && `+
			`!location.search.includes('lang=')`)
}

func verifyBuiltInWebUII18nEngineUnitContract(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()

	ok := browser.evalBool(`(async () => {
		const manifest = {
			defaultLocale: 'en',
			fallbackLocale: 'en',
			locales: [
				{ code: 'en', name: 'English', nativeName: 'English', dir: 'ltr', file: '/locales/en.json' },
				{ code: 'ar', name: 'Arabic', nativeName: 'العربية', dir: 'rtl', file: '/locales/ar.json', aliases: ['ar-SA'] },
				{ code: 'ja', name: 'Japanese', nativeName: '日本語', dir: 'ltr', file: '/locales/ja.json' }
			]
		};
		const catalogs = {
			'/locales/en.json': {
				greeting: 'Hello {name}',
				onlyEn: 'English fallback value',
				items: { one: '{count} item', other: '{count} items' }
			},
			'/locales/ar.json': {
				greeting: 'مرحبا {name}'
			},
			'/locales/ja.json': {
				greeting: 'こんにちは {name}',
				items: { other: '{count}件' }
			}
		};
		let releaseAr;
		const arGate = new Promise((r) => { releaseAr = r; });
		const fakeFetch = async (url) => {
			if (url === '/locales/manifest.json') {
				return { ok: true, status: 200, json: async () => manifest };
			}
			if (url === '/locales/ar.json') {
				await arGate;
			}
			if (catalogs[url]) {
				return { ok: true, status: 200, json: async () => catalogs[url] };
			}
			return { ok: false, status: 404, json: async () => ({}) };
		};
		const attrs = {};
		const fakeDoc = {
			documentElement: {
				setAttribute: (k, v) => { attrs[k] = v; },
				getAttribute: (k) => attrs[k] || ''
			},
			querySelectorAll: () => []
		};
		const eng = window.kakeraI18n.createI18n({
			fetch: fakeFetch,
			storage: null,
			document: fakeDoc,
			locationSearch: '',
			navigatorLanguages: ['en-US']
		});
		await eng.init();
		if (eng.t('items', { count: 1 }) !== '1 item') throw new Error('plural one failed');
		if (eng.t('items', { count: 3 }) !== '3 items') throw new Error('plural other failed');
		if (eng.t('greeting', { name: '$&' }) !== 'Hello $&') throw new Error('special $ interpolation failed');
		if (eng.t('greeting', {}) !== 'Hello {name}') throw new Error('missing param preservation failed');
		if (eng.t('__proto__') !== '__proto__') throw new Error('prototype safety failed');

		// Race test: start slow switch to ar, then fast switch to ja before ar resolves.
		const slowAr = eng.setLocale('ar-EG', { persist: false });
		const fastJa = await eng.setLocale('ja', { persist: false });
		releaseAr();
		const arResult = await slowAr;
		if (!fastJa || arResult !== false || eng.getLocale() !== 'ja') {
			throw new Error('out-of-order switch race failed: ' + eng.getLocale());
		}
		if (eng.t('onlyEn') !== 'English fallback value') {
			throw new Error('fallback to en catalog failed');
		}
		// Now switch cleanly to RTL locale ar and verify dir="rtl".
		const switchedAr = await eng.setLocale('ar-SA', { persist: false });
		if (!switchedAr || attrs.lang !== 'ar' || attrs.dir !== 'rtl') {
			throw new Error('RTL switch failed: ' + JSON.stringify(attrs));
		}

		// Verify server data-default-locale fallback when navigator.languages is unmatched.
		const attrs2 = { 'data-default-locale': 'ja' };
		const fakeDoc2 = {
			documentElement: {
				setAttribute: (k, v) => { attrs2[k] = v; },
				getAttribute: (k) => attrs2[k] || ''
			},
			querySelectorAll: () => []
		};
		const eng2 = window.kakeraI18n.createI18n({
			fetch: fakeFetch,
			storage: null,
			document: fakeDoc2,
			locationSearch: '',
			navigatorLanguages: ['fr-FR', 'de-DE']
		});
		await eng2.init();
		if (eng2.getLocale() !== 'ja' || attrs2.lang !== 'ja') {
			throw new Error('data-default-locale fallback failed: ' + eng2.getLocale());
		}
		return true;
	})()`)
	if !ok {
		t.Fatalf("i18n engine V8 unit contract check returned false")
	}
}
