//go:build e2e

package conformance

import (
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/compat"
	"github.com/wentf9/kakera/internal/host/sys"
	"go.uber.org/goleak"
)

func TestAriaNgBrowserE2E_BitTorrentAndHighValueFeatures(t *testing.T) {
	defer goleak.VerifyNone(t)
	chromeBin := findChromeBinary(t)

	tracker := newBTLoopbackTracker(t)
	defer tracker.close()

	env := newConformanceEnv(t, envOptions{
		secret: testRPCSecret,
		initialConfig: &compat.GlobalConfigSnapshot{
			BTEnabled:      true,
			BTListenPort:   26881,
			BTEnableDHT:    true,
			BTEnablePEX:    true,
			BTEnableLPD:    false,
			BTPeerIDPrefix: "-KK0100-",
			BTUserAgent:    "Kakera/0.1.0",
			NoProxy:        []string{"localhost", "127.0.0.1"},
			LogLevel:       "info",
		},
		readOnlyConfigKeys: []string{
			"bt.listen_port",
			"bt.enable_dht",
			"bt.enable_pex",
			"bt.enable_lpd",
			"bt.peer_id_prefix",
			"bt.user_agent",
			"proxy.no_proxy",
			"log.level",
		},
	})
	defer env.close()

	const (
		torrentName  = "browser-bt-pack"
		seederPrefix = "-qB4520-"
		passkeyVal   = "browser-secret-passkey-123"
		trackerPw    = "browser-secret-pw-456"
	)
	creationUnix := time.Date(2025, 1, 15, 0, 0, 0, 0, time.UTC).Unix()
	readmeData := makeDeterministicPayload(0x51, 48<<10)
	skipData := makeDeterministicPayload(0x52, 64<<10)
	keepData := makeDeterministicPayload(0x53, 256<<10)

	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "browser-bt-seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(browser-bt-seed): %v", err)
	}
	primaryTracker := tracker.url() + "?passkey=" + passkeyVal
	secondaryTracker := "http://truser:" + trackerPw + "@127.0.0.1:1/announce"
	built := buildRichMultiFileTorrent(t, env.sfs, seedDir, richTorrentOptions{
		name:         torrentName,
		pieceLen:     16384,
		announce:     primaryTracker,
		announceList: [][]string{{primaryTracker}, {secondaryTracker}},
		creationDate: creationUnix,
		comment:      "AriaNg browser E2E multi-file torrent",
		files: []richBTFileSpec{
			{path: []string{"docs", "readme.txt"}, data: readmeData},
			{path: []string{"media", "skip.bin"}, data: skipData},
			{path: []string{"media", "keep.bin"}, data: keepData},
		},
	})

	stopSeeder := startLoopbackBTSeederWithPrefix(t, env.sfs, seedDir, built, tracker, seederPrefix)
	defer stopSeeder()

	b64Blob := base64.StdEncoding.EncodeToString(built.metaBlob)
	gid := callRPC[string](env, "br-bt-add", "aria2.addTorrent", b64Blob, []string{}, map[string]any{
		"pause":              "true",
		"max-download-limit": "8K",
		"seed-ratio":         "100",
	})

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

	verifyAriaNgStatusDynamicFeatures(t, browser)

	verifyAriaNgBTSettingsAndQuickUploadLimit(t, browser, env)

	openAriaNgTaskDetailByName(browser, "#!/waiting", torrentName)
	verifyAriaNgPausedBTOverviewAndSettings(t, browser, env, torrentName, passkeyVal, trackerPw)
	verifyAriaNgInteractiveSelectFile(t, browser, env, gid)

	startPausedTaskFromWaitingList(browser, torrentName)
	openAriaNgTaskDetailByName(browser, "#!/downloading", torrentName)
	verifyAriaNgBTPeersClientDisplay(t, browser, "qBittorrent 4.5.2")

	if ok := callRPC[string](env, "br-bt-unlim", "aria2.changeOption", gid, map[string]any{"max-download-limit": "0"}); ok != "OK" {
		t.Fatalf("changeOption(max-download-limit=0) = %q, want OK", ok)
	}
	verifyAriaNgBTFilesCompletion(t, browser)

	if _, gotHash := env.readDownloadedFile(torrentName + "/docs/readme.txt"); gotHash != sha256Hex(readmeData) {
		t.Fatalf("readme.txt SHA-256 = %s, want %s", gotHash, sha256Hex(readmeData))
	}
	if _, gotHash := env.readDownloadedFile(torrentName + "/media/keep.bin"); gotHash != sha256Hex(keepData) {
		t.Fatalf("keep.bin SHA-256 = %s, want %s", gotHash, sha256Hex(keepData))
	}
	assertDownloadedFileAbsent(t, env, torrentName+"/media/skip.bin")

	browser.assertCleanAndOffline()
}

func verifyAriaNgStatusDynamicFeatures(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()
	navigateAriaNgRoute(browser, "#!/status")
	browser.waitFor(browserStepTimeout, "status enabledFeatures labels",
		`document.querySelectorAll('label[for^="feature_"] span').length >= 6`)
	rawJSON := browser.evalString(`JSON.stringify(Array.from(document.querySelectorAll('label[for^="feature_"] span')).map(el => el.textContent.trim()))`)
	var features []string
	if err := jsonv2.Unmarshal([]byte(rawJSON), &features); err != nil {
		t.Fatalf("unmarshal status features %s: %v", rawJSON, err)
	}
	want := []string{"Async DNS", "BitTorrent", "HTTPS", "IPv6", "Message Digest", "Metalink"}
	if !slices.Equal(features, want) {
		t.Fatalf("AriaNg #!/status enabledFeatures = %v, want %v", features, want)
	}
}

func verifyAriaNgBTSettingsAndQuickUploadLimit(t *testing.T, browser *ariaNgBrowserSession, env *conformanceEnv) {
	t.Helper()
	navigateAriaNgRoute(browser, "#!/settings/aria2/bt")
	browser.waitFor(browserStepTimeout, "read-only echoed BT settings populated",
		`document.querySelector('[data-option-key="listen-port"] input') && `+
			`document.querySelector('[data-option-key="listen-port"] input').value === '26881' && `+
			`document.querySelector('[data-option-key="peer-id-prefix"] input') && `+
			`document.querySelector('[data-option-key="peer-id-prefix"] input').value === '-KK0100-' && `+
			`document.querySelector('[data-option-key="peer-agent"] input') && `+
			`document.querySelector('[data-option-key="peer-agent"] input').value === 'Kakera/0.1.0'`)

	browser.waitFor(browserStepTimeout, "read-only echoed enable-dht and bt-enable-lpd selects",
		`document.querySelector('[data-option-key="enable-dht"] select') && `+
			`document.querySelector('[data-option-key="enable-dht"] select').value.includes('true') && `+
			`document.querySelector('[data-option-key="bt-enable-lpd"] select') && `+
			`document.querySelector('[data-option-key="bt-enable-lpd"] select').value.includes('false')`)

	browser.waitFor(browserStepTimeout, "Footer Quick Global Rate Limit trigger",
		`document.querySelector('a[ng-click="showQuickSettingDialog(\'globalSpeedLimit\', \'Global Rate Limit\')"]')`)
	_ = browser.evalAny(`(function(){
		document.querySelector('a[ng-click="showQuickSettingDialog(\'globalSpeedLimit\', \'Global Rate Limit\')"]').click();
		return true;
	})()`)
	browser.waitFor(browserStepTimeout, "Quick Rate Limit modal upload input",
		`document.querySelector('.modal.in [data-option-key="max-overall-upload-limit"] input')`)
	_ = browser.evalAny(`(function(){
		var inp = document.querySelector('.modal.in [data-option-key="max-overall-upload-limit"] input');
		inp.value = '512K';
		inp.dispatchEvent(new Event('input', {bubbles: true}));
		inp.dispatchEvent(new Event('change', {bubbles: true}));
		return true;
	})()`)
	browser.waitFor(browserStepTimeout, "Quick Rate Limit max-overall-upload-limit green checkmark",
		`document.querySelector('.modal.in [data-option-key="max-overall-upload-limit"] .form-group.has-success')`)

	gopts := callRPC[map[string]string](env, "br-gopt-ul", "aria2.getGlobalOption")
	if gopts["max-overall-upload-limit"] != "524288" {
		t.Fatalf("after Quick Rate Limit edit, getGlobalOption[max-overall-upload-limit] = %q, want \"524288\"", gopts["max-overall-upload-limit"])
	}

	_ = browser.evalAny(`(function(){
		var inp = document.querySelector('.modal.in [data-option-key="max-overall-upload-limit"] input');
		inp.value = '0';
		inp.dispatchEvent(new Event('input', {bubbles: true}));
		inp.dispatchEvent(new Event('change', {bubbles: true}));
		return true;
	})()`)
	waitGlobalOptionValue(t, env, "max-overall-upload-limit", "0")
	browser.waitFor(browserStepTimeout, "Quick Rate Limit max-overall-upload-limit reset green checkmark",
		`document.querySelector('.modal.in [data-option-key="max-overall-upload-limit"] .form-group.has-success') && `+
			`!document.querySelector('.modal.in [data-option-key="max-overall-upload-limit"] .form-group.has-warning')`)
	_ = browser.evalAny(`(function(){
		var closeBtn = document.querySelector('.modal.in button[data-dismiss="modal"]');
		if (closeBtn) closeBtn.click();
		return true;
	})()`)
	browser.waitFor(browserStepTimeout, "Quick Rate Limit modal closed", `!document.querySelector('.modal.in')`)
}

func waitGlobalOptionValue(t *testing.T, env *conformanceEnv, key, want string) {
	t.Helper()
	deadline := time.Now().Add(browserStepTimeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	var last string
	for {
		gopts := callRPC[map[string]string](env, "br-gopt-wait", "aria2.getGlobalOption")
		last = gopts[key]
		if last == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for getGlobalOption[%q] == %q; last=%q", key, want, last)
		}
		<-ticker.C
	}
}

func openAriaNgTaskDetailByName(browser *ariaNgBrowserSession, listRoute, taskName string) {
	browser.t.Helper()
	navigateAriaNgRoute(browser, listRoute)
	browser.waitFor(browserStepTimeout, taskName+" visible in "+listRoute,
		fmt.Sprintf(`Array.from(document.querySelectorAll('.task-table-body > .row')).some(r => r.innerText.includes(%q) && r.querySelector('a[href*="#!/task/detail/"]'))`, taskName))
	_ = browser.evalAny(fmt.Sprintf(`(function(){
		var row = Array.from(document.querySelectorAll('.task-table-body > .row')).find(r => r.innerText.includes(%q));
		var link = row && row.querySelector('a[href*="#!/task/detail/"]');
		if (link) link.click();
		return Boolean(link);
	})()`, taskName))
	browser.waitFor(browserStepTimeout, "task detail overview for "+taskName,
		fmt.Sprintf(`location.hash.startsWith('#!/task/detail/') && document.querySelector('#overview-items') && document.querySelector('#overview-items').innerText.includes(%q)`, taskName))
}

func verifyAriaNgPausedBTOverviewAndSettings(
	t *testing.T,
	browser *ariaNgBrowserSession,
	env *conformanceEnv,
	torrentName, forbiddenPasskey, forbiddenPw string,
) {
	t.Helper()
	browser.waitFor(browserStepTimeout, "BT Overview Seed Creation Time and Trackers",
		`document.querySelector('#overview-items').innerText.includes('Seed Creation Time') && `+
			`document.querySelector('#overview-items').innerText.includes('BT Tracker Servers') && `+
			`document.querySelector('#overview-items').innerText.includes('2025')`)

	overviewText := browser.evalString(`document.querySelector('#overview-items').innerText`)
	for _, wantSub := range []string{torrentName, "Seed Creation Time", "BT Tracker Servers", "[REDACTED]", "Download Dir"} {
		if !strings.Contains(overviewText, wantSub) {
			t.Fatalf("BT Overview missing %q:\n%s", wantSub, overviewText)
		}
	}
	for _, forbidden := range []string{"NaN", forbiddenPasskey, forbiddenPw} {
		if strings.Contains(overviewText, forbidden) {
			t.Fatalf("BT Overview leaked/rendered %q:\n%s", forbidden, overviewText)
		}
	}

	browser.waitFor(browserStepTimeout, "Task Detail Settings tab link",
		`document.querySelector('a[ng-click="changeTab(\'settings\')"]')`)
	_ = browser.evalAny(`(function(){ document.querySelector('a[ng-click="changeTab(\'settings\')"]').click(); return true; })()`)
	browser.waitFor(browserStepTimeout, "Task Detail Settings non-empty Download Dir",
		fmt.Sprintf(
			`document.querySelector('.tab-pane.active [data-option-key="dir"] input') && `+
				`document.querySelector('.tab-pane.active [data-option-key="dir"] input').value === %q`,
			env.downloadDir.Raw(),
		))
}

func verifyAriaNgInteractiveSelectFile(
	t *testing.T,
	browser *ariaNgBrowserSession,
	env *conformanceEnv,
	gid string,
) {
	t.Helper()
	_ = browser.evalAny(`(function(){ document.querySelector('a[ng-click="changeTab(\'filelist\')"]').click(); return true; })()`)

	browser.waitFor(browserStepTimeout, "multi-file virtual directory tree and file checkboxes",
		`document.querySelectorAll('.tab-pane.active i.icon-dir-expand').length >= 2 && `+
			`document.querySelector('#file_1') && document.querySelector('#file_1').checked && `+
			`document.querySelector('#file_2') && document.querySelector('#file_2').checked && `+
			`document.querySelector('#file_3') && document.querySelector('#file_3').checked`)

	_ = browser.evalAny(`(function(){ document.querySelector('#file_2').click(); return true; })()`)

	deadline := time.Now().Add(browserStepTimeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()
	for {
		files := callRPC[[]aria2rpc.FileDTO](env, "br-sel-poll", "aria2.getFiles", gid)
		if len(files) == 3 && files[0].Selected == "true" && files[1].Selected == "false" && files[2].Selected == "true" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("backend did not persist AriaNg checkbox select-file change: %+v", files)
		}
		<-ticker.C
	}

	if err := sys.NewRealClock().Sleep(context.Background(), 750*time.Millisecond); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	staysSelected := browser.evalBool(`Boolean(document.querySelector('#file_1').checked && !document.querySelector('#file_2').checked && document.querySelector('#file_3').checked)`)
	if !staysSelected {
		t.Fatalf("AriaNg Files tab checkbox snapped back after refresh cycle")
	}
}

func startPausedTaskFromWaitingList(browser *ariaNgBrowserSession, taskName string) {
	browser.t.Helper()
	navigateAriaNgRoute(browser, "#!/waiting")
	browser.waitFor(browserStepTimeout, taskName+" paused row in #!/waiting",
		fmt.Sprintf(`Array.from(document.querySelectorAll('.task-table-body > .row')).some(r => r.innerText.includes(%q) && r.innerText.includes('Paused'))`, taskName))
	_ = browser.evalAny(fmt.Sprintf(`(function(){
		var row = Array.from(document.querySelectorAll('.task-table-body > .row')).find(r => r.innerText.includes(%q));
		if (row) row.click();
		return Boolean(row);
	})()`, taskName))
	browser.waitFor(browserStepTimeout, "Start toolbar button enabled",
		`!document.querySelector('a[ng-click="changeTasksState(\'start\')"]').parentElement.classList.contains('disabled')`)
	_ = browser.evalAny(`(function(){ document.querySelector('a[ng-click="changeTasksState(\'start\')"]').click(); return true; })()`)
	browser.waitFor(browserStepTimeout, "redirect to #!/downloading after BT Start", `location.hash === '#!/downloading'`)
}

func verifyAriaNgBTPeersClientDisplay(t *testing.T, browser *ariaNgBrowserSession, wantClient string) {
	t.Helper()
	browser.waitFor(browserStepTimeout, "Peers tab link visible on active BT task",
		`document.querySelector('a[ng-click="changeTab(\'btpeers\')"]')`)
	_ = browser.evalAny(`(function(){ document.querySelector('a[ng-click="changeTab(\'btpeers\')"]').click(); return true; })()`)
	browser.waitFor(browserStepTimeout, "Peers tab showing parsed client "+wantClient,
		fmt.Sprintf(
			`document.querySelector('.tab-pane.active') && `+
				`Array.from(document.querySelectorAll('.tab-pane.active .peer-client')).some(el => el.textContent.includes(%q))`,
			wantClient,
		))
	peersText := browser.evalString(`document.querySelector('.tab-pane.active').innerText`)
	if strings.Contains(peersText, "NaN") {
		t.Fatalf("Peers tab rendered NaN: %s", peersText)
	}
}

func verifyAriaNgBTFilesCompletion(t *testing.T, browser *ariaNgBrowserSession) {
	t.Helper()
	_ = browser.evalAny(`(function(){ document.querySelector('a[ng-click="changeTab(\'filelist\')"]').click(); return true; })()`)
	browser.waitFor(browserStepTimeout, "Files tab showing 100.00% on selected files and 0.00% on unselected",
		`document.querySelector('.tab-pane.active [data-file-index="1"]') && `+
			`document.querySelector('.tab-pane.active [data-file-index="1"]').innerText.includes('100.00%') && `+
			`document.querySelector('.tab-pane.active [data-file-index="2"]') && `+
			`document.querySelector('.tab-pane.active [data-file-index="2"]').innerText.includes('0.00%') && `+
			`document.querySelector('.tab-pane.active [data-file-index="3"]') && `+
			`document.querySelector('.tab-pane.active [data-file-index="3"]').innerText.includes('100.00%')`)

	filesText := browser.evalString(`document.querySelector('.tab-pane.active').innerText`)
	if strings.Contains(filesText, "NaN") {
		t.Fatalf("Files tab rendered NaN: %s", filesText)
	}
}
