//go:build e2e

package conformance

import (
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/webui"
	"go.uber.org/goleak"
)

const browserStepTimeout = 15 * time.Second

func newExtractedAriaNgHandler(t *testing.T) *webui.Handler {
	t.Helper()
	uiDir := t.TempDir()
	_, _ = extractAriaNgAllInOne(t, uiDir)

	localUIDir, err := osfs.ResolveLocalDir(uiDir)
	if err != nil {
		t.Fatalf("ResolveLocalDir(uiDir): %v", err)
	}
	roFS, closer, err := osfs.OpenReadOnlyFS(localUIDir)
	if err != nil {
		t.Fatalf("OpenReadOnlyFS(uiDir): %v", err)
	}
	t.Cleanup(func() { _ = closer.Close() })

	uiHandler, err := webui.NewHandler(webui.Config{ExternalFS: roFS})
	if err != nil {
		t.Fatalf("webui.NewHandler: %v", err)
	}
	return uiHandler
}

func hostAndPortFromURL(t *testing.T, rawURL string) (string, string) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse URL %q: %v", rawURL, err)
	}
	return u.Hostname(), u.Port()
}

func TestAriaNgBrowserE2E_AuthFailureAndCommandAPISameOrigin(t *testing.T) {
	defer goleak.VerifyNone(t)
	chromeBin := findChromeBinary(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	uiHandler := newExtractedAriaNgHandler(t)
	_, ts, closeCustom := newCustomAria2HTTPServer(t, env, testRPCSecret, aria2rpc.DefaultCORSAllowOrigin, uiHandler)
	defer closeCustom()
	host, port := hostAndPortFromURL(t, ts.URL)

	browser := startAriaNgBrowser(t, chromeBin)
	defer browser.close()
	browser.seedAriaNgOptionsOnNextLoad(ariaNgSeedOptions{
		Protocol:   "http",
		HTTPMethod: "POST",
		RPCHost:    host,
		RPCPort:    port,
		Secret:     "wrong-browser-secret",
	})
	browser.navigate(ts.URL + "/")

	browser.waitFor(browserStepTimeout, "SweetAlert Authorization Failed dialog",
		`document.querySelector('.sweet-alert.visible') && document.querySelector('.sweet-alert.visible').innerText.includes('Authorization Failed!')`)

	if browser.evalBool(`Boolean(document.querySelector('.status-label.label-success'))`) {
		t.Fatalf("AriaNg falsely reported Connected status with wrong RPC secret")
	}

	b64URLSecret := base64.RawURLEncoding.EncodeToString([]byte(testRPCSecret))
	cmdURL := fmt.Sprintf("%s/#!/settings/rpc/set?protocol=http&host=%s&port=%s&interface=compat/aria2/jsonrpc&secret=%s", ts.URL, host, port, b64URLSecret)
	browser.navigate(cmdURL)
	waitAriaNgConnected(browser)

	navigateAriaNgRoute(browser, "#!/status")
	browser.waitFor(browserStepTimeout, "status page version 1.37.0-Kakera",
		`document.body.innerText.includes('1.37.0-Kakera') && document.body.innerText.includes('HTTPS') && document.body.innerText.includes('BitTorrent')`)
	if browser.evalBool(`Array.from(document.querySelectorAll('label[for^="feature_"] span')).some(el => el.textContent.trim() === 'GZip')`) {
		t.Fatalf("AriaNg #!/status unexpectedly displayed unsupported feature GZip")
	}

	browser.assertCleanAndOffline()
}

func TestAriaNgBrowserE2E_HTTPPostCrossOriginWorkflows(t *testing.T) {
	defer goleak.VerifyNone(t)
	chromeBin := findChromeBinary(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	uiSrv := httptest.NewServer(newExtractedAriaNgHandler(t))
	defer uiSrv.Close()

	rpcHost, rpcPort := hostAndPortFromURL(t, env.httpSrv.URL)
	browser := startAriaNgBrowser(t, chromeBin)
	defer browser.close()
	browser.seedAriaNgOptionsOnNextLoad(ariaNgSeedOptions{
		Protocol:   "http",
		HTTPMethod: "POST",
		RPCHost:    rpcHost,
		RPCPort:    rpcPort,
		Secret:     testRPCSecret,
	})
	browser.navigate(uiSrv.URL + "/")
	waitAriaNgConnected(browser)

	verifyAriaNgCoreBrowserFlows(t, browser, env, "http")
	verifyAriaNgSettingsAndNonGoals(t, browser)
	browser.assertCleanAndOffline()
}

func TestAriaNgBrowserE2E_WebSocketCrossOriginWorkflows(t *testing.T) {
	defer goleak.VerifyNone(t)
	chromeBin := findChromeBinary(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	uiSrv := httptest.NewServer(newExtractedAriaNgHandler(t))
	defer uiSrv.Close()

	rpcHost, rpcPort := hostAndPortFromURL(t, env.httpSrv.URL)
	browser := startAriaNgBrowser(t, chromeBin)
	defer browser.close()
	browser.seedAriaNgOptionsOnNextLoad(ariaNgSeedOptions{
		Protocol: "ws",
		RPCHost:  rpcHost,
		RPCPort:  rpcPort,
		Secret:   testRPCSecret,
	})
	browser.navigate(uiSrv.URL + "/")
	waitAriaNgConnected(browser)

	navigateAriaNgRoute(browser, "#!/status")
	browser.waitFor(browserStepTimeout, "WS status page version",
		`document.body.innerText.includes('1.37.0-Kakera')`)

	verifyAriaNgCoreBrowserFlows(t, browser, env, "ws")
	verifyAriaNgSaveSessionGracefulError(browser)
	browser.assertCleanAndOffline()
}

func waitAriaNgConnected(browser *ariaNgBrowserSession) {
	browser.waitFor(browserStepTimeout, "AriaNg Connected status badge",
		`document.querySelector('.status-label.label-success') && document.querySelector('.status-label.label-success').textContent.trim() === 'Connected'`)
}

func navigateAriaNgRoute(browser *ariaNgBrowserSession, hash string) {
	browser.t.Helper()
	_ = browser.evalAny(fmt.Sprintf(`(function(){ location.hash = %q; return true; })()`, hash))
	browser.waitFor(browserStepTimeout, "route "+hash, fmt.Sprintf(`location.hash === %q`, hash))
}

func submitAriaNgNewURL(browser *ariaNgBrowserSession, downloadURL string, pauseLater bool) {
	browser.t.Helper()
	navigateAriaNgRoute(browser, "#!/new")
	browser.waitFor(browserStepTimeout, "new task URL textarea", `document.querySelector('textarea[name="urls"]')`)
	_ = browser.evalAny(fmt.Sprintf(`(function(){
		var ta = document.querySelector('textarea[name="urls"]');
		ta.value = %q;
		ta.dispatchEvent(new Event('input', {bubbles: true}));
		ta.dispatchEvent(new Event('change', {bubbles: true}));
		return true;
	})()`, downloadURL))

	if pauseLater {
		browser.waitFor(browserStepTimeout, "Download Later enabled",
			`!document.querySelector('button[type="submit"]').disabled && document.querySelector('a[ng-click="startDownload(true)"]')`)
		_ = browser.evalAny(`(function(){ document.querySelector('a[ng-click="startDownload(true)"]').click(); return true; })()`)
		browser.waitFor(browserStepTimeout, "redirect to #!/waiting after Download Later", `location.hash === '#!/waiting'`)
		return
	}
	browser.waitFor(browserStepTimeout, "Download Now button enabled", `!document.querySelector('button[type="submit"]').disabled`)
	_ = browser.evalAny(`(function(){ document.querySelector('button[type="submit"]').click(); return true; })()`)
	browser.waitFor(browserStepTimeout, "redirect to #!/downloading after Download Now", `location.hash === '#!/downloading'`)
}

func verifyAriaNgCoreBrowserFlows(t *testing.T, browser *ariaNgBrowserSession, env *conformanceEnv, tag string) {
	t.Helper()

	firstName := tag + "-first.bin"
	firstPayload := makeDeterministicPayload(0x31, 64<<10)
	firstURL := env.fileSrv.addStatic("/browser/"+firstName, firstPayload, "")
	submitAriaNgNewURL(browser, firstURL, false)

	navigateAriaNgRoute(browser, "#!/stopped")
	browser.waitFor(browserStepTimeout, firstName+" completed in #!/stopped",
		fmt.Sprintf(
			`Array.from(document.querySelectorAll('.task-table-body > .row')).some(`+
				`r => r.innerText.includes(%q) && r.innerText.includes('100.00%%') && r.innerText.includes('64.00 KiB'))`,
			firstName,
		))
	assertStoppedTableHasNoGlitches(t, browser)

	laterName := tag + "-later.bin"
	laterPayload := makeDeterministicPayload(0x32, 128<<10)
	laterURL := env.fileSrv.addStatic("/browser/"+laterName, laterPayload, "")
	submitAriaNgNewURL(browser, laterURL, true)

	browser.waitFor(browserStepTimeout, laterName+" paused in #!/waiting",
		fmt.Sprintf(`Array.from(document.querySelectorAll('.task-table-body > .row')).some(r => r.innerText.includes(%q) && r.innerText.includes('Paused'))`, laterName))
	if recs := env.fileSrv.recordedFor("/browser/" + laterName); len(recs) != 0 {
		t.Fatalf("Download Later task fetched file while paused: %+v", recs)
	}

	_ = browser.evalAny(fmt.Sprintf(`(function(){
		var row = Array.from(document.querySelectorAll('.task-table-body > .row')).find(r => r.innerText.includes(%q));
		if (row) row.click();
		return Boolean(row);
	})()`, laterName))
	browser.waitFor(browserStepTimeout, "Start toolbar button enabled",
		`!document.querySelector('a[ng-click="changeTasksState(\'start\')"]').parentElement.classList.contains('disabled')`)
	_ = browser.evalAny(`(function(){ document.querySelector('a[ng-click="changeTasksState(\'start\')"]').click(); return true; })()`)
	browser.waitFor(browserStepTimeout, "redirect to #!/downloading after Start", `location.hash === '#!/downloading'`)

	navigateAriaNgRoute(browser, "#!/stopped")
	browser.waitFor(browserStepTimeout, laterName+" completed in #!/stopped",
		fmt.Sprintf(`Array.from(document.querySelectorAll('.task-table-body > .row')).some(r => r.innerText.includes(%q) && r.innerText.includes('100.00%%'))`, laterName))

	namesJSON := browser.evalString(`JSON.stringify(Array.from(document.querySelectorAll('.task-table-body > .row .task-name')).map(el => el.textContent.trim()))`)
	var names []string
	if err := jsonv2.Unmarshal([]byte(namesJSON), &names); err != nil {
		t.Fatalf("unmarshal stopped names %s: %v", namesJSON, err)
	}
	idxLater := slices.Index(names, laterName)
	idxFirst := slices.Index(names, firstName)
	if idxLater < 0 || idxFirst < 0 || idxLater >= idxFirst {
		t.Fatalf("stopped tasks not ordered newest-first in AriaNg DOM: %v (want %q before %q)", names, laterName, firstName)
	}

	verifyAriaNgTaskDetailPage(t, browser, laterName)

	verifyAriaNgRetryWorkflow(t, browser, env, tag+"-retry.bin")
}

func assertStoppedTableHasNoGlitches(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()
	text := browser.evalString(`document.querySelector('#task-table').innerText`)
	if strings.Contains(text, "NaN") {
		t.Fatalf("AriaNg task table rendered NaN: %s", text)
	}
	if strings.Contains(text, "0/") {
		t.Fatalf("AriaNg HTTP task table rendered spurious BT seeder prefix '0/': %s", text)
	}
}

func verifyAriaNgTaskDetailPage(t *testing.T, browser *ariaNgBrowserSession, taskName string) {
	t.Helper()
	_ = browser.evalAny(fmt.Sprintf(`(function(){
		var row = Array.from(document.querySelectorAll('.task-table-body > .row')).find(r => r.innerText.includes(%q));
		var link = row && row.querySelector('a[href*="#!/task/detail/"]');
		if (link) link.click();
		return Boolean(link);
	})()`, taskName))
	browser.waitFor(browserStepTimeout, "task detail overview for "+taskName,
		fmt.Sprintf(
			`location.hash.startsWith('#!/task/detail/') && document.querySelector('#overview-items') && `+
				`document.querySelector('#overview-items').innerText.includes(%q) && `+
				`document.querySelector('#overview-items').innerText.includes('Completed')`,
			taskName,
		))

	overviewText := browser.evalString(`document.querySelector('#overview-items').innerText`)
	if strings.Contains(overviewText, "NaN") {
		t.Fatalf("Task Detail overview contains NaN: %s", overviewText)
	}
	if browser.evalBool(`Boolean(document.querySelector('a[ng-click="changeTab(\'btpeers\')"]'))`) {
		t.Fatalf("HTTP Task Detail unexpectedly rendered BitTorrent Peers tab")
	}

	_ = browser.evalAny(`(function(){ document.querySelector('a[ng-click="changeTab(\'filelist\')"]').click(); return true; })()`)
	browser.waitFor(browserStepTimeout, "task detail Files tab",
		fmt.Sprintf(
			`document.querySelector('.tab-pane.active') && `+
				`document.querySelector('.tab-pane.active').innerText.includes(%q) && `+
				`document.querySelector('.tab-pane.active').innerText.includes('100.00%%')`,
			taskName,
		))

	if browser.evalBool(`Boolean(document.querySelector('a[ng-click="changeTab(\'pieces\')"]'))`) {
		_ = browser.evalAny(`(function(){ document.querySelector('a[ng-click="changeTab(\'pieces\')"]').click(); return true; })()`)
		browser.waitFor(browserStepTimeout, "task detail Pieces map", `document.querySelectorAll('.piece-map .piece').length > 0`)
		piecesText := browser.evalString(`document.querySelector('.tab-pane.active').innerText`)
		if strings.Contains(piecesText, "NaN") {
			t.Fatalf("Task Detail Pieces tab contains NaN: %s", piecesText)
		}
	}
}

func verifyAriaNgRetryWorkflow(t *testing.T, browser *ariaNgBrowserSession, env *conformanceEnv, retryName string) {
	t.Helper()
	retryPath := "/browser/" + retryName
	retryURL := env.fileSrv.url(retryPath)
	submitAriaNgNewURL(browser, retryURL, false)

	navigateAriaNgRoute(browser, "#!/stopped")
	browser.waitFor(browserStepTimeout, "failed 404 task with Retry button",
		fmt.Sprintf(`Array.from(document.querySelectorAll('.task-table-body > .row')).some(r => r.innerText.includes(%q) && r.querySelector('a[ng-click="retryTask(task)"]'))`, retryName))

	retryPayload := makeDeterministicPayload(0x33, 48<<10)
	env.fileSrv.addStatic(retryPath, retryPayload, "")

	_ = browser.evalAny(fmt.Sprintf(`(function(){
		var row = Array.from(document.querySelectorAll('.task-table-body > .row')).find(r => r.innerText.includes(%q));
		var btn = row && row.querySelector('a[ng-click="retryTask(task)"]');
		if (btn) btn.click();
		return Boolean(btn);
	})()`, retryName))
	browser.waitFor(browserStepTimeout, "Confirm Retry SweetAlert dialog",
		`document.querySelector('.sweet-alert.visible button.confirm')`)
	_ = browser.evalAny(`(function(){ document.querySelector('.sweet-alert.visible button.confirm').click(); return true; })()`)
	browser.waitFor(browserStepTimeout, "redirect to #!/downloading after Retry", `location.hash === '#!/downloading'`)

	navigateAriaNgRoute(browser, "#!/stopped")
	browser.waitFor(browserStepTimeout, "retried task "+retryName+" completed",
		fmt.Sprintf(`Array.from(document.querySelectorAll('.task-table-body > .row')).some(r => r.innerText.includes(%q) && r.innerText.includes('100.00%%'))`, retryName))

	if _, gotHash := env.readDownloadedFile(retryName); gotHash != sha256Hex(retryPayload) {
		t.Fatalf("retried %s SHA-256 = %s, want %s", retryName, gotHash, sha256Hex(retryPayload))
	}
}

func verifyAriaNgSettingsAndNonGoals(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()

	navigateAriaNgRoute(browser, "#!/settings/aria2/advanced")
	editAriaNgSettingInput(browser, "max-overall-download-limit", "2M")
	browser.waitFor(browserStepTimeout, "max-overall-download-limit success feedback",
		`document.querySelector('[data-option-key="max-overall-download-limit"] .form-group.has-success')`)

	navigateAriaNgRoute(browser, "#!/settings/aria2/http")
	editAriaNgSettingInput(browser, "http-user", "forbidden-user")
	browser.waitFor(browserStepTimeout, "http-user warning feedback",
		`document.querySelector('[data-option-key="http-user"] .form-group.has-warning')`)

	navigateAriaNgRoute(browser, "#!/settings/aria2/basic")
	editAriaNgSettingInput(browser, "dir", "relative/not-allowed")
	browser.waitFor(browserStepTimeout, "relative dir warning feedback",
		`document.querySelector('[data-option-key="dir"] .form-group.has-warning')`)

	verifyAriaNgSaveSessionGracefulError(browser)

	navigateAriaNgRoute(browser, "#!/settings/ariang/debug")
	browser.waitFor(browserStepTimeout, "Debug Mode selector",
		`document.querySelector('select[ng-model="context.sessionSettings.debugMode"]')`)
	_ = browser.evalAny(`(function(){
		var sel = document.querySelector('select[ng-model="context.sessionSettings.debugMode"]');
		for (var i = 0; i < sel.options.length; i++) {
			if (sel.options[i].text.trim() === 'Enabled') { sel.selectedIndex = i; break; }
		}
		sel.dispatchEvent(new Event('change', {bubbles: true}));
		return true;
	})()`)
	navigateAriaNgRoute(browser, "#!/debug")
	browser.waitFor(browserStepTimeout, "Debug RPC tab link", `document.querySelector('a[ng-click="changeTab(\'rpc\')"]')`)
	_ = browser.evalAny(`(function(){ document.querySelector('a[ng-click="changeTab(\'rpc\')"]').click(); return true; })()`)
	browser.waitFor(browserStepTimeout, "system.listMethods populated dropdown",
		`document.querySelectorAll('select[name="method"] option').length > 5`)

	methodsJSON := browser.evalString(`JSON.stringify(Array.from(document.querySelectorAll('select[name="method"] option')).map(o => o.textContent.trim()))`)
	var methods []string
	if err := jsonv2.Unmarshal([]byte(methodsJSON), &methods); err != nil {
		t.Fatalf("unmarshal debug methods %s: %v", methodsJSON, err)
	}
	for _, want := range []string{"aria2.addMetalink", "aria2.addUri", "aria2.getGlobalStat", "system.multicall"} {
		if !slices.Contains(methods, want) {
			t.Errorf("Debug Console method list missing %q: %v", want, methods)
		}
	}
	for _, absent := range []string{"aria2.saveSession", "aria2.getSessionInfo"} {
		if slices.Contains(methods, absent) {
			t.Errorf("Debug Console method list unexpectedly includes non-goal %q", absent)
		}
	}
}

func editAriaNgSettingInput(browser *ariaNgBrowserSession, optionKey, value string) {
	browser.t.Helper()
	sel := fmt.Sprintf(`[data-option-key="%s"] input`, optionKey)
	browser.waitFor(browserStepTimeout, "setting input "+optionKey, fmt.Sprintf(`document.querySelector(%q)`, sel))
	_ = browser.evalAny(fmt.Sprintf(`(function(){
		var inp = document.querySelector(%q);
		inp.value = %q;
		inp.dispatchEvent(new Event('input', {bubbles: true}));
		inp.dispatchEvent(new Event('change', {bubbles: true}));
		return true;
	})()`, sel, value))
}

func verifyAriaNgSaveSessionGracefulError(browser *ariaNgBrowserSession) {
	browser.t.Helper()
	navigateAriaNgRoute(browser, "#!/status")
	browser.waitFor(browserStepTimeout, "Save Session button on #!/status",
		`document.querySelector('button[ng-click="saveSession()"]')`)
	_ = browser.evalAny(`(function(){ document.querySelector('button[ng-click="saveSession()"]').click(); return true; })()`)
	browser.waitFor(browserStepTimeout, "Save Session error SweetAlert",
		`document.querySelector('.sweet-alert.visible') && document.querySelector('.sweet-alert.visible').innerText.toLowerCase().includes('method')`)
	_ = browser.evalAny(`(function(){ var b = document.querySelector('.sweet-alert.visible button.confirm'); if (b) b.click(); return true; })()`)
	waitAriaNgConnected(browser)
}
