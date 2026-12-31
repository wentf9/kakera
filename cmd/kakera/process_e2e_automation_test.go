//go:build e2e

package main

import (
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"go.uber.org/goleak"
)

func buildNoTrackerTestTorrent(name string, length int) []byte {
	const pieceLen = 16384
	numPieces := max((length+pieceLen-1)/pieceLen, 1)
	pieces := strings.Repeat("01234567890123456789", numPieces)
	return fmt.Appendf(nil,
		"d4:infod6:lengthi%de4:name%d:%s12:piece lengthi%de6:pieces%d:%see",
		length, len(name), name, pieceLen, len(pieces), pieces,
	)
}

func writeFileAtomicE2E(t *testing.T, path string, data []byte) {
	t.Helper()
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		t.Fatalf("write temp %s: %v", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		t.Fatalf("rename %s -> %s: %v", tmpPath, path, err)
	}
}

func pollUntilE2E(t *testing.T, timeout time.Duration, desc string, cond func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		done, err := cond()
		if err != nil {
			t.Fatalf("error while waiting for %s: %v", desc, err)
		}
		if done {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}

func canonicalE2EDir(path string) string {
	cleaned := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}

func mustV1Status(t *testing.T, client *http.Client, method, url, token, body string, want int) string {
	t.Helper()
	st, respBody := doV1HTTP(t, client, method, url, token, body)
	if st != want {
		t.Fatalf("%s %s = %d, want %d (body=%s)", method, url, st, want, respBody)
	}
	return respBody
}

func newE2EHTTPClient(t *testing.T) *http.Client {
	t.Helper()
	tr := &http.Transport{DisableKeepAlives: true}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func mustListAllTasksE2E(t *testing.T, client *http.Client, base, token string) api.TaskListResponse {
	t.Helper()
	body := mustV1Status(t, client, http.MethodGet, base+"/kakera/api/v1/tasks?limit=100", token, "", http.StatusOK)
	return mustUnmarshalJSON[api.TaskListResponse](t, body)
}

func mustParseTorrentInfoHash(t *testing.T, blob []byte) string {
	t.Helper()
	meta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	return strings.ToLower(meta.InfoHash.String())
}

func TestProcessE2E_Automation_WatchDirectoryAutoCategoryAndRestart(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const (
		serverSecret  = "e2e-auto-watch-secret-1"
		showMagnetIH  = "1111111111111111111111111111111111111111"
		keepMagnetIH  = "2222222222222222222222222222222222222222"
		directBinName = "watch-direct.bin"
	)

	binPath, _ := e2eBinaryPath(t)
	directSpec := newE2EFileSpec(9101, 64*e2eKiB, `"watch-direct-v1"`, "")
	httpSrv := startE2EHTTPServer(t, map[string]e2eFileSpec{"/" + directBinName: directSpec})

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	watchMainDir := filepath.Join(root, "watch-main")
	watchKeepDir := filepath.Join(root, "watch-keep")
	animeSaveDir := filepath.Join(root, "anime-downloads")
	for _, d := range []string{
		filepath.Join(watchMainDir, "anime"),
		filepath.Join(watchMainDir, "missingcat"),
		watchKeepDir,
		animeSaveDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	cfgPath := filepath.Join(root, "watch.yaml")
	writeWatchE2EYAML(t, cfgPath, serverSecret, watchMainDir, watchKeepDir)

	client := newE2EHTTPClient(t)
	ep01Torrent := buildNoTrackerTestTorrent("ep01.mkv", 16384)
	ep01InfoHash := mustParseTorrentInfoHash(t, ep01Torrent)
	blockedTorrent := buildNoTrackerTestTorrent("blocked.mkv", 16384)

	d1 := startE2ECompatDaemon(t, dlDir, stateDir, nil, "--config", cfgPath)
	base1 := "http://" + d1.addr
	cliEnv1 := buildCLI23E2EEnv(false, "KAKERA_API_URL="+base1, config.EnvSecret+"="+serverSecret)

	catOut := mustExecE2ECLI(t, binPath, cliEnv1, "category", "create", "anime", "--dir", animeSaveDir, "--json")
	catDTO := mustUnmarshalJSON[cli.CategoryDTO](t, catOut)
	if catDTO.Name != "anime" {
		t.Fatalf("category create anime = %+v", catDTO)
	}

	dropWatchScenarioFiles(t, watchMainDir, watchKeepDir, ep01Torrent, blockedTorrent, showMagnetIH, keepMagnetIH, httpSrv.URL+"/"+directBinName)

	pollUntilE2E(t, 15*time.Second, "watch background poller to process and post-process all 6 dropped files", func() (bool, error) {
		stBody := mustV1Status(t, client, http.MethodGet, base1+"/kakera/api/v1/watch/status", serverSecret, "", http.StatusOK)
		st := mustUnmarshalJSON[api.WatchStatusDTO](t, stBody)
		if st.EnqueuedTotal < 4 || st.ErrorTotal < 2 {
			return false, nil
		}
		histBody := mustV1Status(t, client, http.MethodGet, base1+"/kakera/api/v1/watch/history?limit=50", serverSecret, "", http.StatusOK)
		return mustUnmarshalJSON[api.WatchHistoryPageDTO](t, histBody).Total >= 6, nil
	})

	verifyWatchPhase1APIAndCLI(t, client, base1, serverSecret, binPath, cliEnv1, watchMainDir, watchKeepDir)
	verifyWatchPhase1Tasks(t, client, base1, serverSecret, dlDir, animeSaveDir, ep01InfoHash, showMagnetIH, keepMagnetIH, directBinName, directSpec)

	d1.StopGracefully(t, 10*time.Second)
	assertNoSecretLeak(t, "watch d1 stderr", d1.Stderr(), serverSecret)

	d2 := startE2ECompatDaemon(t, dlDir, stateDir, nil, "--config", cfgPath)
	base2 := "http://" + d2.addr
	verifyWatchRestartDedup(t, client, base2, serverSecret, watchMainDir, watchKeepDir, ep01Torrent)

	d2.StopGracefully(t, 10*time.Second)
	assertNoSecretLeak(t, "watch d2 stderr", d2.Stderr(), serverSecret)
}

func writeWatchE2EYAML(t *testing.T, cfgPath, serverSecret, watchMainDir, watchKeepDir string) {
	t.Helper()
	yamlCfg := fmt.Sprintf(`server:
  secret: %q
api:
  enabled: true
  enable_metrics: true
webui:
  enabled: false
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_lpd: false
  enable_port_forwarding: false
  enable_pex: false
automation:
  enabled: true
  watch:
    enabled: true
    poll_interval: "1s"
    settle_delay: "0s"
    dirs:
      - id: "w-main"
        path: %q
        enabled: true
        recursive: true
        map_subdirs_to_category: true
        auto_create_category: false
        on_success: "rename"
        on_error: "rename"
      - id: "w-keep"
        path: %q
        enabled: true
        on_success: "keep"
        on_error: "rename"
`, serverSecret, watchMainDir, watchKeepDir)
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o600); err != nil {
		t.Fatalf("write %s: %v", cfgPath, err)
	}
}

func dropWatchScenarioFiles(
	t *testing.T,
	watchMainDir, watchKeepDir string,
	ep01Torrent, blockedTorrent []byte,
	showMagnetIH, keepMagnetIH, directURL string,
) {
	t.Helper()
	writeFileAtomicE2E(t, filepath.Join(watchMainDir, "anime", "ep01.torrent"), ep01Torrent)
	writeFileAtomicE2E(t, filepath.Join(watchMainDir, "show.magnet"),
		[]byte(fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=WatchShow\n", showMagnetIH)))
	writeFileAtomicE2E(t, filepath.Join(watchMainDir, "direct.urls"), []byte(directURL+"\n"))
	writeFileAtomicE2E(t, filepath.Join(watchMainDir, "bad.torrent"), []byte("not-a-valid-bencode-torrent"))
	writeFileAtomicE2E(t, filepath.Join(watchMainDir, "missingcat", "blocked.torrent"), blockedTorrent)
	writeFileAtomicE2E(t, filepath.Join(watchKeepDir, "keep.magnet"),
		[]byte(fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=KeepShow\n", keepMagnetIH)))
}

func verifyWatchPhase1APIAndCLI(
	t *testing.T,
	client *http.Client,
	base, token, binPath string,
	cliEnv []string,
	watchMainDir, watchKeepDir string,
) {
	t.Helper()
	statusBody := mustV1Status(t, client, http.MethodGet, base+"/kakera/api/v1/watch/status", token, "", http.StatusOK)
	apiStatus := mustUnmarshalJSON[api.WatchStatusDTO](t, statusBody)
	if !apiStatus.Enabled || !apiStatus.WatchEnabled || apiStatus.ActiveDirs != 2 || apiStatus.EnqueuedTotal != 4 || apiStatus.ErrorTotal != 2 {
		t.Fatalf("GET /kakera/api/v1/watch/status = %+v, want enabled active=2 enqueued=4 error=2", apiStatus)
	}

	cliStatus := mustUnmarshalJSON[cli.WatchStatusDTO](t, mustExecE2ECLI(t, binPath, cliEnv, "watch", "status", "--json"))
	if !cliStatus.Enabled || !cliStatus.WatchEnabled || cliStatus.ActiveDirs != 2 || cliStatus.EnqueuedTotal != 4 || cliStatus.ErrorTotal != 2 {
		t.Fatalf("cli watch status --json = %+v, want parity with API", cliStatus)
	}

	histBody := mustV1Status(t, client, http.MethodGet, base+"/kakera/api/v1/watch/history?limit=50", token, "", http.StatusOK)
	apiHist := mustUnmarshalJSON[api.WatchHistoryPageDTO](t, histBody)
	cliHist := mustUnmarshalJSON[cli.WatchHistoryPageDTO](t, mustExecE2ECLI(t, binPath, cliEnv, "watch", "history", "--json"))
	if apiHist.Total != 6 || cliHist.Total != 6 || len(apiHist.Items) != 6 || len(cliHist.Items) != 6 {
		t.Fatalf("watch history totals mismatch: api=%d cli=%d", apiHist.Total, cliHist.Total)
	}

	byKey := make(map[string]api.WatchHistoryItemDTO, len(apiHist.Items))
	for _, it := range apiHist.Items {
		byKey[it.WatchID+":"+it.RelPath] = it
	}
	for _, want := range []struct {
		key, status, category string
	}{
		{"w-main:anime/ep01.torrent", "enqueued", "anime"},
		{"w-main:show.magnet", "enqueued", ""},
		{"w-main:direct.urls", "enqueued", ""},
		{"w-main:bad.torrent", "error", ""},
		{"w-main:missingcat/blocked.torrent", "error", "missingcat"},
		{"w-keep:keep.magnet", "enqueued", ""},
	} {
		got, ok := byKey[want.key]
		if !ok {
			t.Fatalf("watch history missing %q (got keys=%v)", want.key, byKey)
		}
		if got.Status != want.status || got.Category != want.category {
			t.Fatalf("watch history[%s] = (status=%q cat=%q err=%q), want (%q, %q)",
				want.key, got.Status, got.Category, got.ErrorMessage, want.status, want.category)
		}
		if want.status == "error" && got.ErrorMessage == "" {
			t.Fatalf("watch history[%s] error entry missing error_message", want.key)
		}
	}

	verifyWatchRenamedFiles(t, watchMainDir, watchKeepDir)
}

func verifyWatchRenamedFiles(t *testing.T, watchMainDir, watchKeepDir string) {
	t.Helper()
	mustExist := []string{
		filepath.Join(watchMainDir, "anime", "ep01.torrent.added"),
		filepath.Join(watchMainDir, "show.magnet.added"),
		filepath.Join(watchMainDir, "direct.urls.added"),
		filepath.Join(watchMainDir, "bad.torrent.failed"),
		filepath.Join(watchMainDir, "missingcat", "blocked.torrent.failed"),
		filepath.Join(watchKeepDir, "keep.magnet"),
	}
	for _, p := range mustExist {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected file %s to exist: %v", p, err)
		}
	}
	mustBeGone := []string{
		filepath.Join(watchMainDir, "anime", "ep01.torrent"),
		filepath.Join(watchMainDir, "show.magnet"),
		filepath.Join(watchMainDir, "direct.urls"),
		filepath.Join(watchMainDir, "bad.torrent"),
		filepath.Join(watchMainDir, "missingcat", "blocked.torrent"),
	}
	for _, p := range mustBeGone {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected original file %s to be renamed away, stat err=%v", p, err)
		}
	}
}

func verifyWatchPhase1Tasks(
	t *testing.T,
	client *http.Client,
	base, token, dlDir, animeSaveDir, ep01InfoHash, showMagnetIH, keepMagnetIH, directBinName string,
	directSpec e2eFileSpec,
) {
	t.Helper()
	tasks := mustListAllTasksE2E(t, client, base, token)
	if tasks.Total != 4 || len(tasks.Items) != 4 {
		t.Fatalf("GET /kakera/api/v1/tasks = total %d (%+v), want 4", tasks.Total, tasks.Items)
	}

	var foundEp01, foundShowMagnet, foundKeepMagnet bool
	var directID string
	wantAnimeDir := canonicalE2EDir(animeSaveDir)
	for _, tk := range tasks.Items {
		switch strings.ToLower(tk.InfoHash) {
		case ep01InfoHash:
			foundEp01 = true
			if tk.Category != "anime" {
				t.Fatalf("ep01.torrent task category = %q, want anime", tk.Category)
			}
			if gotDir := canonicalE2EDir(tk.Dir); gotDir != wantAnimeDir {
				t.Fatalf("ep01.torrent task dir = %q, want %q", gotDir, wantAnimeDir)
			}
		case showMagnetIH:
			foundShowMagnet = true
			if tk.Category != "" {
				t.Fatalf("show.magnet task category = %q, want empty", tk.Category)
			}
		case keepMagnetIH:
			foundKeepMagnet = true
		default:
			if tk.Protocol == "http" {
				directID = tk.ID
			}
		}
	}
	if !foundEp01 || !foundShowMagnet || !foundKeepMagnet || directID == "" {
		t.Fatalf("missing expected watch tasks: ep01=%v show=%v keep=%v directID=%q (items=%+v)",
			foundEp01, foundShowMagnet, foundKeepMagnet, directID, tasks.Items)
	}

	addr := strings.TrimPrefix(base, "http://")
	waitV1TaskState(t, client, addr, token, directID, "completed")
	gotHash, gotLen := sha256FileHex(t, filepath.Join(dlDir, directBinName))
	if gotLen != directSpec.size || gotHash != directSpec.sha256Hex() {
		t.Fatalf("direct.urls downloaded file mismatch: len=%d (want %d) sha256=%s", gotLen, directSpec.size, gotHash)
	}
}

func verifyWatchRestartDedup(
	t *testing.T,
	client *http.Client,
	base, token, watchMainDir, watchKeepDir string,
	ep01Torrent []byte,
) {
	t.Helper()
	redropped := filepath.Join(watchMainDir, "anime", "ep01.torrent")
	writeFileAtomicE2E(t, redropped, ep01Torrent)

	pollUntilE2E(t, 15*time.Second, "restarted watch poller to deduplicate re-dropped ep01.torrent", func() (bool, error) {
		if _, err := os.Stat(redropped); err == nil {
			return false, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		stBody := mustV1Status(t, client, http.MethodGet, base+"/kakera/api/v1/watch/status", token, "", http.StatusOK)
		return mustUnmarshalJSON[api.WatchStatusDTO](t, stBody).DuplicateTotal >= 1, nil
	})

	scanBody := mustV1Status(t, client, http.MethodPost, base+"/kakera/api/v1/watch/scan", token, `{"watch_id":"w-keep"}`, http.StatusOK)
	scanRes := mustUnmarshalJSON[api.WatchScanResultDTO](t, scanBody)
	if scanRes.FilesEnqueued != 0 || scanRes.TasksEnqueued != 0 {
		t.Fatalf("restarted w-keep scan enqueued unexpected tasks: %+v", scanRes)
	}
	if _, err := os.Stat(filepath.Join(watchKeepDir, "keep.magnet")); err != nil {
		t.Fatalf("w-keep file should remain on disk: %v", err)
	}

	tasks := mustListAllTasksE2E(t, client, base, token)
	if tasks.Total != 4 {
		t.Fatalf("after restart dedup, task total = %d, want 4 (no double-enqueue)", tasks.Total)
	}

	statusBody := mustV1Status(t, client, http.MethodGet, base+"/kakera/api/v1/watch/status", token, "", http.StatusOK)
	st := mustUnmarshalJSON[api.WatchStatusDTO](t, statusBody)
	if st.DuplicateTotal < 1 {
		t.Fatalf("restarted watch status duplicate_total = %d, want >= 1 (%+v)", st.DuplicateTotal, st)
	}

	matches, err := filepath.Glob(filepath.Join(watchMainDir, "anime", "ep01.torrent.added.*"))
	if err != nil || len(matches) == 0 {
		t.Fatalf("expected collision-suffixed ep01.torrent.added.<ts> after re-drop, glob=(%v, %v)", matches, err)
	}
}

type mockRSSServerState struct {
	mu                      sync.Mutex
	phase                   int
	subAFetches             atomic.Int32
	unexpectedTorrentCounts atomic.Int32
	badCookieCounts         atomic.Int32
	badQueryCounts          atomic.Int32
}

func (s *mockRSSServerState) setPhase(p int) {
	s.mu.Lock()
	s.phase = p
	s.mu.Unlock()
}

func (s *mockRSSServerState) getPhase() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.phase
}

func startDynamicTorznabServer(
	t *testing.T,
	wantPasskey, wantRSSKey, wantCookie, s01e07InfoHash string,
	s01e05Torrent []byte,
) (*httptest.Server, *mockRSSServerState) {
	t.Helper()
	st := &mockRSSServerState{phase: 1}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/torznab":
			serveMockTorznabFeed(w, r, srv.URL, st, wantPasskey, wantRSSKey, wantCookie, s01e07InfoHash)
		case "/dl/cool-s01e05-suba.torrent":
			if r.Header.Get("Cookie") != wantCookie {
				st.badCookieCounts.Add(1)
				http.Error(w, "missing cookie", http.StatusForbidden)
				return
			}
			st.subAFetches.Add(1)
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(s01e05Torrent)
		case "/dl/cool-s01e05-subb.torrent", "/dl/cool-s01e06-cam.torrent", "/dl/cool-s01e05-subc.torrent":
			st.unexpectedTorrentCounts.Add(1)
			http.Error(w, "should not fetch filtered/episode_dup torrent", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, st
}

func serveMockTorznabFeed(
	w http.ResponseWriter,
	r *http.Request,
	baseURL string,
	st *mockRSSServerState,
	wantPasskey, wantRSSKey, wantCookie, s01e07InfoHash string,
) {
	if r.URL.Query().Get("passkey") != wantPasskey || r.URL.Query().Get("rsskey") != wantRSSKey {
		st.badQueryCounts.Add(1)
		http.Error(w, "invalid passkey/rsskey", http.StatusUnauthorized)
		return
	}
	if r.Header.Get("Cookie") != wantCookie {
		st.badCookieCounts.Add(1)
		http.Error(w, "missing feed cookie", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
	switch st.getPhase() {
	case 1:
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel><title>CoolPT</title>
  <item>
    <guid>seed-ep01</guid>
    <title>[SubA] CoolShow - S01E01 [1080p].torrent</title>
    <enclosure url="%s/dl/seed-ep01.torrent?passkey=%s&amp;rsskey=%s" length="524288000" type="application/x-bittorrent"/>
  </item>
  <item>
    <guid>seed-ep02</guid>
    <title>[SubA] CoolShow - S01E02 [1080p].torrent</title>
    <enclosure url="%s/dl/seed-ep02.torrent?passkey=%s&amp;rsskey=%s" length="524288000" type="application/x-bittorrent"/>
  </item>
</channel></rss>`, baseURL, wantPasskey, wantRSSKey, baseURL, wantPasskey, wantRSSKey)
	default:
		extraItem := ""
		if st.getPhase() >= 3 {
			extraItem = fmt.Sprintf(`
  <item>
    <guid>cool-s01e05-subc-post-restart</guid>
    <title>[SubC] CoolShow - S01E05 [WEBRip].torrent</title>
    <enclosure url="%s/dl/cool-s01e05-subc.torrent?passkey=%s&amp;rsskey=%s" length="419430400" type="application/x-bittorrent"/>
  </item>`, baseURL, wantPasskey, wantRSSKey)
		}
		magnetURL := fmt.Sprintf("magnet:?xt=urn:btih:%s&amp;dn=CoolShow-S01E07", s01e07InfoHash)
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:torznab="http://torznab.com/schemas/2015/feed"><channel><title>CoolPT</title>
  <item>
    <guid>cool-s01e05-suba</guid>
    <title>[SubA] CoolShow - S01E05 [1080p].torrent</title>
    <enclosure url="%s/dl/cool-s01e05-suba.torrent?passkey=%s&amp;rsskey=%s" length="524288000" type="application/x-bittorrent"/>
    <torznab:attr name="size" value="524288000"/>
  </item>
  <item>
    <guid>cool-s01e05-subb</guid>
    <title>[SubB] CoolShow - S01E05 [720p].torrent</title>
    <enclosure url="%s/dl/cool-s01e05-subb.torrent?passkey=%s&amp;rsskey=%s" length="262144000" type="application/x-bittorrent"/>
    <torznab:attr name="size" value="262144000"/>
  </item>
  <item>
    <guid>cool-s01e06-cam</guid>
    <title>[SubA] CoolShow - S01E06 [CAM].torrent</title>
    <enclosure url="%s/dl/cool-s01e06-cam.torrent?passkey=%s&amp;rsskey=%s" length="314572800" type="application/x-bittorrent"/>
    <torznab:attr name="size" value="314572800"/>
  </item>
  <item>
    <guid>cool-s01e07-magnet</guid>
    <title>[SubA] CoolShow - S01E07 [1080p]</title>
    <link>%s</link>
    <torznab:attr name="magneturl" value="%s"/>
    <torznab:attr name="size" value="629145600"/>
  </item>%s
</channel></rss>`,
			baseURL, wantPasskey, wantRSSKey,
			baseURL, wantPasskey, wantRSSKey,
			baseURL, wantPasskey, wantRSSKey,
			magnetURL, magnetURL, extraItem)
	}
}

func TestProcessE2E_Automation_RSSLifecycleDryRunCookieMetricsAndRestart(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const (
		serverSecret   = "e2e-auto-rss-secret-2"
		secretPasskey  = "SECRET_PASSKEY_999"
		secretRSSKey   = "SECRET_RSSKEY_888"
		secretCookie   = "SECRET_COOKIE_777"
		cookieHeader   = "sid=" + secretCookie
		s01e07InfoHash = "abcdef0123456789abcdef0123456789abcdef01"
	)

	binPath, _ := e2eBinaryPath(t)
	s01e05Torrent := buildNoTrackerTestTorrent("coolshow-s01e05.mkv", 32768)
	s01e05InfoHash := mustParseTorrentInfoHash(t, s01e05Torrent)
	rssSrv, rssState := startDynamicTorznabServer(t, secretPasskey, secretRSSKey, cookieHeader, s01e07InfoHash, s01e05Torrent)

	root := t.TempDir()
	dlDir := filepath.Join(root, "downloads")
	stateDir := filepath.Join(root, "state")
	watchDir := filepath.Join(root, "watch-metrics")
	animeSaveDir := filepath.Join(root, "anime-rss")
	for _, d := range []string{watchDir, animeSaveDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	cfgPath := filepath.Join(root, "rss.yaml")
	writeRSSE2EYAML(t, cfgPath, serverSecret, watchDir)

	client := newE2EHTTPClient(t)
	d1 := startE2ECompatDaemon(t, dlDir, stateDir, nil, "--config", cfgPath)
	base1 := "http://" + d1.addr
	cliEnv1 := buildCLI23E2EEnv(false, "KAKERA_API_URL="+base1, config.EnvSecret+"="+serverSecret)

	mustV1Status(t, client, http.MethodPost, base1+"/kakera/api/v1/categories", serverSecret,
		mustMarshalJSON(t, map[string]any{"name": "anime", "options": map[string]any{"dir": animeSaveDir}}), http.StatusCreated)

	feedURL := fmt.Sprintf("%s/torznab?passkey=%s&rsskey=%s", rssSrv.URL, secretPasskey, secretRSSKey)
	feedID := createAndSeedRSSFeedE2E(t, client, base1, serverSecret, binPath, cliEnv1, feedURL, cookieHeader, secretPasskey, secretRSSKey, secretCookie)

	rssState.setPhase(2)
	ruleID := createRSSRuleAndVerifyDryRunE2E(t, client, base1, serverSecret, binPath, cliEnv1, feedID, rssState, secretPasskey, secretRSSKey, secretCookie)
	verifyRSSPhase2RefreshAndTasks(t, client, base1, serverSecret, feedID, animeSaveDir, s01e05InfoHash, s01e07InfoHash, rssState, secretPasskey, secretRSSKey, secretCookie)

	pollUntilE2E(t, 10*time.Second, "initial watch startup scan to complete", func() (bool, error) {
		stBody := mustV1Status(t, client, http.MethodGet, base1+"/kakera/api/v1/watch/status", serverSecret, "", http.StatusOK)
		st := mustUnmarshalJSON[api.WatchStatusDTO](t, stBody)
		return st.LastScanAt != "" && st.ScansTotal >= 1, nil
	})
	writeFileAtomicE2E(t, filepath.Join(watchDir, "metrics-probe.magnet"),
		[]byte("magnet:?xt=urn:btih:4444444444444444444444444444444444444444&dn=MetricsProbe\n"))
	scanBody := mustV1Status(t, client, http.MethodPost, base1+"/kakera/api/v1/watch/scan", serverSecret, `{"watch_id":"w-metrics"}`, http.StatusOK)
	if scanRes := mustUnmarshalJSON[api.WatchScanResultDTO](t, scanBody); scanRes.FilesEnqueued != 1 {
		t.Fatalf("watch scan for metrics = %+v, want FilesEnqueued=1", scanRes)
	}
	verifyAutomationPrometheusMetricsE2E(t, client, base1, serverSecret)

	d1.StopGracefully(t, 10*time.Second)
	assertNoSecretLeak(t, "rss d1 stderr", d1.Stderr(), serverSecret, secretPasskey, secretRSSKey, secretCookie)

	d2 := startE2ECompatDaemon(t, dlDir, stateDir, nil, "--config", cfgPath)
	base2 := "http://" + d2.addr
	verifyRSSRestartPersistenceE2E(t, client, base2, serverSecret, feedID, ruleID, rssState)

	d2.StopGracefully(t, 10*time.Second)
	assertNoSecretLeak(t, "rss d2 stderr", d2.Stderr(), serverSecret, secretPasskey, secretRSSKey, secretCookie)
}

func writeRSSE2EYAML(t *testing.T, cfgPath, serverSecret, watchDir string) {
	t.Helper()
	yamlCfg := fmt.Sprintf(`server:
  secret: %q
api:
  enabled: true
  enable_metrics: true
webui:
  enabled: false
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_lpd: false
  enable_port_forwarding: false
  enable_pex: false
automation:
  enabled: true
  watch:
    enabled: true
    poll_interval: "1h"
    settle_delay: "0s"
    dirs:
      - id: "w-metrics"
        path: %q
        enabled: true
        on_success: "rename"
        on_error: "rename"
  rss:
    enabled: true
    default_interval: "1h"
    min_interval: "30s"
`, serverSecret, watchDir)
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o600); err != nil {
		t.Fatalf("write %s: %v", cfgPath, err)
	}
}

func createAndSeedRSSFeedE2E(
	t *testing.T,
	client *http.Client,
	base, token, binPath string,
	cliEnv []string,
	feedURL, cookieHeader, secretPasskey, secretRSSKey, secretCookie string,
) string {
	t.Helper()
	addOut := mustExecE2ECLI(t, binPath, cliEnv,
		"rss", "feed", "add",
		"--name", "CoolPT",
		"--url", feedURL,
		"--cookie", cookieHeader,
		"--backfill=false",
		"--disabled",
		"--json",
	)
	assertNoSecretLeak(t, "cli rss feed add --json", addOut, secretPasskey, secretRSSKey, secretCookie)
	created := mustUnmarshalJSON[cli.RSSFeedDTO](t, addOut)
	if !created.HasCookie || created.Backfill {
		t.Fatalf("created RSS feed unexpected: %+v", created)
	}

	seedBody := mustV1Status(t, client, http.MethodPost, base+"/kakera/api/v1/rss/feeds/"+created.ID+"/refresh", token, "", http.StatusOK)
	seedSum := mustUnmarshalJSON[api.RSSRefreshSummaryDTO](t, seedBody)
	if !seedSum.Seeded || seedSum.ItemsSeeded != 2 || seedSum.ItemsEnqueued != 0 {
		t.Fatalf("initial backfill=false refresh = %+v, want seeded=true items_seeded=2 items_enqueued=0", seedSum)
	}
	if tasks := mustListAllTasksE2E(t, client, base, token); tasks.Total != 0 {
		t.Fatalf("tasks after initial backfill=false seed = %d, want 0", tasks.Total)
	}

	// Enable feed now that NextPollAt is 1h in the future so feeds_active==1 without racing manual refresh.
	mustV1Status(t, client, http.MethodPatch, base+"/kakera/api/v1/rss/feeds/"+created.ID, token, `{"enabled":true}`, http.StatusOK)

	listBody := mustV1Status(t, client, http.MethodGet, base+"/kakera/api/v1/rss/feeds", token, "", http.StatusOK)
	assertNoSecretLeak(t, "GET /kakera/api/v1/rss/feeds", listBody, secretPasskey, secretRSSKey, secretCookie)
	feedList := mustUnmarshalJSON[api.RSSFeedListResponse](t, listBody)
	if len(feedList.Items) != 1 || !feedList.Items[0].HasCookie || !strings.Contains(feedList.Items[0].URL, redact.Placeholder) {
		t.Fatalf("GET /kakera/api/v1/rss/feeds redaction/cookie mismatch: %+v", feedList)
	}
	return created.ID
}

func createRSSRuleAndVerifyDryRunE2E(
	t *testing.T,
	client *http.Client,
	base, token, binPath string,
	cliEnv []string,
	feedID string,
	rssState *mockRSSServerState,
	secretPasskey, secretRSSKey, secretCookie string,
) string {
	t.Helper()
	ruleBody := mustV1Status(t, client, http.MethodPost, base+"/kakera/api/v1/rss/rules", token, mustMarshalJSON(t, map[string]any{
		"name":          "CoolShowRule",
		"include_regex": "CoolShow",
		"exclude_regex": "CAM",
		"smart_episode": true,
		"category":      "anime",
		"tags":          []string{"rss-auto"},
	}), http.StatusCreated)
	rule := mustUnmarshalJSON[api.RSSRuleDTO](t, ruleBody)

	apiDryBody := mustV1Status(t, client, http.MethodPost, base+"/kakera/api/v1/rss/rules/test", token,
		mustMarshalJSON(t, map[string]any{"rule_id": rule.ID, "feed_id": feedID}), http.StatusOK)
	assertNoSecretLeak(t, "POST /kakera/api/v1/rss/rules/test", apiDryBody, secretPasskey, secretRSSKey, secretCookie)
	assertDryRunVerdictsE2E(t, mustUnmarshalJSON[api.TestRSSRuleResponse](t, apiDryBody))

	cliDryOut := mustExecE2ECLI(t, binPath, cliEnv, "rss", "rule", "test", "--rule-id", rule.ID, "--feed", feedID, "--json")
	assertNoSecretLeak(t, "cli rss rule test --json", cliDryOut, secretPasskey, secretRSSKey, secretCookie)
	var cliDry api.TestRSSRuleResponse
	if err := jsonv2.Unmarshal([]byte(cliDryOut), &cliDry); err != nil {
		t.Fatalf("unmarshal cli rss rule test: %v (%s)", err, cliDryOut)
	}
	assertDryRunVerdictsE2E(t, cliDry)

	if tasks := mustListAllTasksE2E(t, client, base, token); tasks.Total != 0 {
		t.Fatalf("dry-run rule test had side effects: tasks=%d, want 0", tasks.Total)
	}
	itemsBody := mustV1Status(t, client, http.MethodGet, base+"/kakera/api/v1/rss/items?feed_id="+feedID, token, "", http.StatusOK)
	if page := mustUnmarshalJSON[api.RSSItemsPageDTO](t, itemsBody); page.Total != 2 {
		t.Fatalf("dry-run rule test wrote rss_seen_items: total=%d, want 2 seeded only", page.Total)
	}
	if rssState.subAFetches.Load() != 0 {
		t.Fatalf("dry-run unexpectedly fetched .torrent: count=%d", rssState.subAFetches.Load())
	}
	return rule.ID
}

func assertDryRunVerdictsE2E(t *testing.T, res api.TestRSSRuleResponse) {
	t.Helper()
	if res.TotalItems != 4 || res.MatchedItems != 2 || len(res.Items) != 4 {
		t.Fatalf("dry-run summary = (total=%d matched=%d len=%d), want (4, 2, 4): %+v",
			res.TotalItems, res.MatchedItems, len(res.Items), res)
	}
	byTitle := make(map[string]api.TestRSSRuleItemDTO, len(res.Items))
	for _, it := range res.Items {
		byTitle[it.Title] = it
	}
	subA := byTitle["[SubA] CoolShow - S01E05 [1080p].torrent"]
	if !subA.Matched || !slices.Contains(subA.EpisodeKeys, "S01E05") || subA.Category != "anime" || !slices.Equal(subA.Tags, []string{"rss-auto"}) {
		t.Fatalf("dry-run SubA S01E05 verdict unexpected: %+v", subA)
	}
	subB := byTitle["[SubB] CoolShow - S01E05 [720p].torrent"]
	if subB.Matched || subB.DedupStatus != "episode_dup" || !slices.Contains(subB.EpisodeKeys, "S01E05") {
		t.Fatalf("dry-run SubB S01E05 verdict unexpected: %+v", subB)
	}
	cam := byTitle["[SubA] CoolShow - S01E06 [CAM].torrent"]
	if cam.Matched || cam.DedupStatus != "" {
		t.Fatalf("dry-run S01E06 CAM verdict unexpected: %+v", cam)
	}
	ep7 := byTitle["[SubA] CoolShow - S01E07 [1080p]"]
	if !ep7.Matched || !slices.Contains(ep7.EpisodeKeys, "S01E07") || ep7.Category != "anime" || !slices.Equal(ep7.Tags, []string{"rss-auto"}) {
		t.Fatalf("dry-run S01E07 magnet verdict unexpected: %+v", ep7)
	}
}

func verifyRSSPhase2RefreshAndTasks(
	t *testing.T,
	client *http.Client,
	base, token, feedID, animeSaveDir, s01e05InfoHash, s01e07InfoHash string,
	rssState *mockRSSServerState,
	secretPasskey, secretRSSKey, secretCookie string,
) {
	t.Helper()
	refBody := mustV1Status(t, client, http.MethodPost, base+"/kakera/api/v1/rss/feeds/"+feedID+"/refresh", token, "", http.StatusOK)
	ref := mustUnmarshalJSON[api.RSSRefreshSummaryDTO](t, refBody)
	if ref.ItemsFetched != 4 || ref.ItemsEnqueued != 2 || ref.ItemsEpisodeDup != 1 || ref.ItemsFiltered != 1 || ref.ItemsError != 0 || len(ref.TaskIDs) != 2 {
		t.Fatalf("phase 2 RSS refresh summary unexpected: %+v", ref)
	}
	if rssState.subAFetches.Load() != 1 || rssState.unexpectedTorrentCounts.Load() != 0 ||
		rssState.badCookieCounts.Load() != 0 || rssState.badQueryCounts.Load() != 0 {
		t.Fatalf("mock RSS server assertions failed: subAFetches=%d unexpected=%d badCookie=%d badQuery=%d",
			rssState.subAFetches.Load(), rssState.unexpectedTorrentCounts.Load(),
			rssState.badCookieCounts.Load(), rssState.badQueryCounts.Load())
	}

	tasks := mustListAllTasksE2E(t, client, base, token)
	if tasks.Total != 2 || len(tasks.Items) != 2 {
		t.Fatalf("enqueued RSS tasks total = %d, want 2 (%+v)", tasks.Total, tasks.Items)
	}
	wantDir := canonicalE2EDir(animeSaveDir)
	gotHashes := make([]string, 0, 2)
	for _, tk := range tasks.Items {
		if tk.Category != "anime" || !slices.Equal(tk.Tags, []string{"rss-auto"}) || canonicalE2EDir(tk.Dir) != wantDir {
			t.Fatalf("RSS enqueued task metadata mismatch: %+v (want cat=anime tags=[rss-auto] dir=%s)", tk, wantDir)
		}
		gotHashes = append(gotHashes, strings.ToLower(tk.InfoHash))
	}
	slices.Sort(gotHashes)
	wantHashes := []string{s01e05InfoHash, s01e07InfoHash}
	slices.Sort(wantHashes)
	if !slices.Equal(gotHashes, wantHashes) {
		t.Fatalf("RSS enqueued infohashes = %v, want %v", gotHashes, wantHashes)
	}

	itemsBody := mustV1Status(t, client, http.MethodGet, base+"/kakera/api/v1/rss/items?feed_id="+feedID+"&limit=50", token, "", http.StatusOK)
	assertNoSecretLeak(t, "GET /kakera/api/v1/rss/items", itemsBody, secretPasskey, secretRSSKey, secretCookie)
	itemsPage := mustUnmarshalJSON[api.RSSItemsPageDTO](t, itemsBody)
	if itemsPage.Total != 6 {
		t.Fatalf("GET /kakera/api/v1/rss/items total = %d, want 6", itemsPage.Total)
	}
	statusByTitle := make(map[string]string, len(itemsPage.Items))
	for _, it := range itemsPage.Items {
		statusByTitle[it.Title] = it.Status
	}
	for title, wantStatus := range map[string]string{
		"[SubA] CoolShow - S01E01 [1080p].torrent": "seeded",
		"[SubA] CoolShow - S01E02 [1080p].torrent": "seeded",
		"[SubA] CoolShow - S01E05 [1080p].torrent": "enqueued",
		"[SubB] CoolShow - S01E05 [720p].torrent":  "episode_dup",
		"[SubA] CoolShow - S01E06 [CAM].torrent":   "filtered",
		"[SubA] CoolShow - S01E07 [1080p]":         "enqueued",
	} {
		if got := statusByTitle[title]; got != wantStatus {
			t.Fatalf("rss item %q status = %q, want %q", title, got, wantStatus)
		}
	}
}

func verifyAutomationPrometheusMetricsE2E(t *testing.T, client *http.Client, base, token string) {
	t.Helper()
	metricsBody := mustV1Status(t, client, http.MethodGet, base+"/metrics", token, "", http.StatusOK)
	for _, want := range []string{
		"kakera_automation_watch_dirs_active 1",
		"kakera_automation_watch_scans_total ",
		`kakera_automation_watch_files_total{result="enqueued"} 1`,
		"kakera_automation_rss_feeds_active 1",
		"kakera_automation_rss_rules_active 1",
		`kakera_automation_rss_polls_total{result="ok"} 2`,
		`kakera_automation_rss_items_total{result="seeded"} 2`,
		`kakera_automation_rss_items_total{result="enqueued"} 2`,
		`kakera_automation_rss_items_total{result="episode_dup"} 1`,
		`kakera_automation_rss_items_total{result="filtered"} 1`,
	} {
		if !strings.Contains(metricsBody, want) {
			t.Fatalf("GET /metrics missing %q:\n%s", want, metricsBody)
		}
	}
	if strings.Contains(metricsBody, "kakera_automation_watch_scans_total 0\n") {
		t.Fatalf("expected non-zero kakera_automation_watch_scans_total:\n%s", metricsBody)
	}
}

func verifyRSSRestartPersistenceE2E(
	t *testing.T,
	client *http.Client,
	base, token, feedID, ruleID string,
	rssState *mockRSSServerState,
) {
	t.Helper()
	// Phase 2 replay after restart: persisted rss_seen_items prevents re-downloading S01E05/S01E07.
	ref1 := mustUnmarshalJSON[api.RSSRefreshSummaryDTO](t,
		mustV1Status(t, client, http.MethodPost, base+"/kakera/api/v1/rss/feeds/"+feedID+"/refresh", token, "", http.StatusOK))
	if ref1.ItemsEnqueued != 0 || ref1.ItemsError != 0 {
		t.Fatalf("post-restart replay refresh unexpected: %+v", ref1)
	}
	if rssState.subAFetches.Load() != 1 {
		t.Fatalf("post-restart replay re-fetched S01E05 torrent: count=%d", rssState.subAFetches.Load())
	}

	// Phase 3 new GUID for S01E05: persisted rss_rule_episodes blocks SubC via smart_episode.
	rssState.setPhase(3)
	ref2 := mustUnmarshalJSON[api.RSSRefreshSummaryDTO](t,
		mustV1Status(t, client, http.MethodPost, base+"/kakera/api/v1/rss/feeds/"+feedID+"/refresh", token, "", http.StatusOK))
	if ref2.ItemsEnqueued != 0 || ref2.ItemsEpisodeDup != 1 || ref2.ItemsError != 0 {
		t.Fatalf("post-restart smart_episode dedup refresh unexpected: %+v", ref2)
	}
	if rssState.unexpectedTorrentCounts.Load() != 0 {
		t.Fatalf("post-restart smart_episode unexpectedly fetched torrent: count=%d", rssState.unexpectedTorrentCounts.Load())
	}

	// Verify total tasks remain 3 (2 RSS + 1 watch probe) and rule matched_count persisted.
	if tasks := mustListAllTasksE2E(t, client, base, token); tasks.Total != 3 {
		t.Fatalf("post-restart task total = %d, want 3", tasks.Total)
	}
	ruleBody := mustV1Status(t, client, http.MethodGet, base+"/kakera/api/v1/rss/rules/"+ruleID, token, "", http.StatusOK)
	rule := mustUnmarshalJSON[api.RSSRuleDTO](t, ruleBody)
	if rule.MatchedCount != 2 {
		t.Fatalf("persisted rule matched_count = %d, want 2", rule.MatchedCount)
	}
}

func TestProcessE2E_Automation_HotReloadAndPrivilegedGuard(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	const (
		serverSecret = "e2e-auto-hotreload-secret-3"
		hotMagnetIH  = "3333333333333333333333333333333333333333"
	)

	root := t.TempDir()
	hotWatchDir := filepath.Join(root, "watch-hot")
	if err := os.MkdirAll(hotWatchDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", hotWatchDir, err)
	}

	client := newE2EHTTPClient(t)

	// Sub-part A: Unauthenticated loopback daemon rejects privileged automation.watch.dirs patch with 403.
	noSecYAMLPath := filepath.Join(root, "nosec.yaml")
	if err := os.WriteFile(noSecYAMLPath, []byte("api:\n  enabled: true\nwebui:\n  enabled: false\nbt:\n  enabled: false\n"), 0o600); err != nil {
		t.Fatalf("write nosec yaml: %v", err)
	}
	dNoSec := startE2ECompatDaemon(t, filepath.Join(root, "dl-nosec"), filepath.Join(root, "state-nosec"), nil, "--config", noSecYAMLPath)
	mustV1Status(t, client, http.MethodPatch, "http://"+dNoSec.addr+"/kakera/api/v1/config", "", mustMarshalJSON(t, map[string]any{
		"patch": map[string]any{
			"automation.watch.dirs": []map[string]any{
				{"id": "w-forbidden", "path": hotWatchDir, "enabled": true},
			},
		},
	}), http.StatusForbidden)
	dNoSec.StopGracefully(t, 10*time.Second)

	// Sub-part B: Authenticated daemon dynamically adds a watch dir via PATCH /kakera/api/v1/config and ingests without restart.
	authYAMLPath := filepath.Join(root, "auth.yaml")
	authYAML := fmt.Sprintf(`server:
  secret: %q
api:
  enabled: true
webui:
  enabled: false
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_lpd: false
  enable_port_forwarding: false
  enable_pex: false
automation:
  enabled: true
  watch:
    enabled: true
    poll_interval: "1h"
    settle_delay: "0s"
`, serverSecret)
	if err := os.WriteFile(authYAMLPath, []byte(authYAML), 0o600); err != nil {
		t.Fatalf("write auth yaml: %v", err)
	}
	dAuth := startE2ECompatDaemon(t, filepath.Join(root, "dl-auth"), filepath.Join(root, "state-auth"), nil, "--config", authYAMLPath)
	base := "http://" + dAuth.addr

	before := mustUnmarshalJSON[api.WatchStatusDTO](t, mustV1Status(t, client, http.MethodGet, base+"/kakera/api/v1/watch/status", serverSecret, "", http.StatusOK))
	if before.ActiveDirs != 0 || len(before.Dirs) != 0 {
		t.Fatalf("initial watch dirs = %+v, want 0", before)
	}

	patchV1ConfigE2E(t, client, base, serverSecret, map[string]any{
		"automation.watch.dirs": []map[string]any{
			{
				"id":         "w-hot",
				"path":       hotWatchDir,
				"enabled":    true,
				"on_success": "rename",
				"on_error":   "rename",
			},
		},
	})

	pollUntilE2E(t, 10*time.Second, "hot-reloaded watch startup scan to complete", func() (bool, error) {
		stBody := mustV1Status(t, client, http.MethodGet, base+"/kakera/api/v1/watch/status", serverSecret, "", http.StatusOK)
		after := mustUnmarshalJSON[api.WatchStatusDTO](t, stBody)
		return after.ActiveDirs == 1 && len(after.Dirs) == 1 && after.Dirs[0].ID == "w-hot" &&
			after.LastScanAt != "" && after.ScansTotal >= 1 && after.Dirs[0].LastScanAt != "", nil
	})

	magnetPath := filepath.Join(hotWatchDir, "hot-ep.magnet")
	writeFileAtomicE2E(t, magnetPath, []byte(fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=HotReloadMagnet\n", hotMagnetIH)))

	scanRes := mustUnmarshalJSON[api.WatchScanResultDTO](t,
		mustV1Status(t, client, http.MethodPost, base+"/kakera/api/v1/watch/scan", serverSecret, `{"watch_id":"w-hot"}`, http.StatusOK))
	if scanRes.FilesEnqueued != 1 || scanRes.TasksEnqueued != 1 || len(scanRes.TaskIDs) != 1 {
		t.Fatalf("hot-reloaded watch scan result = %+v, want 1 enqueued task", scanRes)
	}
	if _, err := os.Stat(magnetPath + ".added"); err != nil {
		t.Fatalf("expected %s.added after hot-reload scan: %v", magnetPath, err)
	}

	taskDTO := mustUnmarshalJSON[api.TaskDTO](t,
		mustV1Status(t, client, http.MethodGet, base+"/kakera/api/v1/tasks/"+scanRes.TaskIDs[0], serverSecret, "", http.StatusOK))
	if strings.ToLower(taskDTO.InfoHash) != hotMagnetIH {
		t.Fatalf("hot-reloaded task info_hash = %q, want %q", taskDTO.InfoHash, hotMagnetIH)
	}

	dAuth.StopGracefully(t, 10*time.Second)
	assertNoSecretLeak(t, "hot-reload dAuth stderr", dAuth.Stderr(), serverSecret)
}
