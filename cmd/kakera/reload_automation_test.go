package main

import (
	"context"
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

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/automation"
	"github.com/wentf9/kakera/internal/host/config"
	hosthttp "github.com/wentf9/kakera/internal/host/engine/http"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"github.com/wentf9/kakera/internal/host/sys"
)

func buildMinimalTestTorrent(name string) []byte {
	const announce = "http://tracker.local/announce"
	return fmt.Appendf(nil,
		"d8:announce%d:%s4:infod6:lengthi16384e4:name%d:%s12:piece lengthi16384e6:pieces20:01234567890123456789ee",
		len(announce), announce, len(name), name,
	)
}

func authHeaders(secret string) map[string]string {
	h := map[string]string{"Content-Type": "application/json"}
	if secret != "" {
		h["Authorization"] = "Bearer " + secret
	}
	return h
}

func mustUnmarshalJSON[T any](t *testing.T, body string) T {
	t.Helper()
	var out T
	if err := jsonv2.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("unmarshal JSON failed: %v\nbody=%s", err, body)
	}
	return out
}

func mustMarshalJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := jsonv2.Marshal(v)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}
	return string(raw)
}

func mustHTTPStatus(t *testing.T, f *entryDaemonFixture, method, url string, hdr map[string]string, reqBody string, want int) string {
	t.Helper()
	st, _, body := doEntryHTTP(t, f.client, method, url, hdr, reqBody)
	if st != want {
		t.Fatalf("%s %s = %d, want %d (body=%s)", method, url, st, want, body)
	}
	return body
}

func waitForWatchStartupScan(t *testing.T, f *entryDaemonFixture, base string, hdr map[string]string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		status := mustUnmarshalJSON[api.WatchStatusDTO](t, mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/watch/status", hdr, "", http.StatusOK))
		if status.LastScanAt != "" && status.ScansTotal >= 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	status := mustUnmarshalJSON[api.WatchStatusDTO](t, mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/watch/status", hdr, "", http.StatusOK))
	t.Fatalf("timed out waiting for initial watch startup scan: %+v", status)
}

func TestAutomationAdapters_FailClosedAndErrorMapping(t *testing.T) {
	defer goleak.VerifyNone(t)
	assertZeroAutomationAdaptersFailClosed(t)
	assertAutomationErrorMappings(t)
	assertClosedFetcherHTTPProvider(t)
	assertEngineTaskEnqueuerRealMappings(t)
}

func assertZeroAutomationAdaptersFailClosed(t *testing.T) {
	t.Helper()
	ctx := context.Background()

	var zeroFS osfsWatchFSAdapter
	var zeroDir pathalg.LocalDir
	if zeroFS.IsValid() {
		t.Fatal("zero osfsWatchFSAdapter must not be valid")
	}
	if _, err := newOSFSWatchFSAdapter(nil); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("newOSFSWatchFSAdapter(nil) = %v, want ErrInvalidArgument", err)
	}
	if _, _, err := zeroFS.OpenReadOnlyFS(zeroDir); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero osfsWatchFSAdapter.OpenReadOnlyFS = %v, want ErrControllerClosed", err)
	}

	var zeroEnq engineTaskEnqueuer
	var zeroCat task.CategoryName
	if zeroEnq.IsValid() {
		t.Fatal("zero engineTaskEnqueuer must not be valid")
	}
	if _, err := newEngineTaskEnqueuer(nil); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("newEngineTaskEnqueuer(nil) = %v, want ErrInvalidArgument", err)
	}
	if _, err := zeroEnq.AddURI(ctx, automation.EnqueueURIRequest{}); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero engineTaskEnqueuer.AddURI = %v, want ErrControllerClosed", err)
	}
	if _, err := zeroEnq.AddTorrent(ctx, automation.EnqueueTorrentRequest{}); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero engineTaskEnqueuer.AddTorrent = %v, want ErrControllerClosed", err)
	}
	if err := zeroEnq.EnsureCategory(ctx, zeroCat); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero engineTaskEnqueuer.EnsureCategory = %v, want ErrControllerClosed", err)
	}

	var zeroHTTP fetcherHTTPProvider
	if zeroHTTP.IsValid() {
		t.Fatal("zero fetcherHTTPProvider must not be valid")
	}
	if _, err := newFetcherHTTPProvider(nil); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("newFetcherHTTPProvider(nil) = %v, want ErrInvalidArgument", err)
	}
	if _, err := zeroHTTP.FetchTorrentMeta(ctx, "https://example.com/a.torrent", "", 1024, time.Second); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero fetcherHTTPProvider.FetchTorrentMeta = %v, want ErrControllerClosed", err)
	}

	var zeroStore sqliteAutomationStore
	if zeroStore.IsValid() {
		t.Fatal("zero sqliteAutomationStore must not be valid")
	}
	if _, err := newSQLiteAutomationStore(nil); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("newSQLiteAutomationStore(nil) = %v, want ErrInvalidArgument", err)
	}
	if _, err := zeroStore.ListRSSFeeds(ctx); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("zero sqliteAutomationStore.ListRSSFeeds = %v, want ErrControllerClosed", err)
	}

	var zeroAPI apiAutomationStoreAdapter
	if zeroAPI.IsValid() || newAPIAutomationStoreAdapter(nil) != nil {
		t.Fatal("zero or nil apiAutomationStoreAdapter must fail closed")
	}
	if _, err := zeroAPI.GetWatchStatus(ctx); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("zero apiAutomationStoreAdapter.GetWatchStatus = %v, want ErrHandlerClosed", err)
	}
}

func assertAutomationErrorMappings(t *testing.T) {
	t.Helper()
	cases := []struct {
		name string
		got  error
		want error
	}{
		{"sqlite-notfound", mapSQLiteAutomationErr(ports.ErrNotFound), automation.ErrNotFound},
		{"sqlite-conflict", mapSQLiteAutomationErr(ports.ErrAlreadyExists), automation.ErrConflict},
		{"sqlite-invalid", mapSQLiteAutomationErr(ports.ErrInvalidArgument), automation.ErrInvalidArgument},
		{"sqlite-closed", mapSQLiteAutomationErr(sqlite.ErrStoreClosed), automation.ErrControllerClosed},
		{"engine-dup", mapEngineEnqueueErr(engine.ErrDuplicateTask, false), automation.ErrDuplicateTask},
		{"engine-cat-missing", mapEngineEnqueueErr(engine.ErrNotFound, true), automation.ErrCategoryNotFound},
		{"engine-closed", mapEngineEnqueueErr(engine.ErrEngineClosed, false), automation.ErrControllerClosed},
		{"api-notfound", mapAutomationAPIError(automation.ErrNotFound), api.ErrNotFound},
		{"api-conflict", mapAutomationAPIError(automation.ErrConflict), api.ErrConflict},
		{"api-invalid", mapAutomationAPIError(automation.ErrInvalidArgument), api.ErrBadRequest},
		{"api-closed", mapAutomationAPIError(automation.ErrControllerClosed), api.ErrHandlerClosed},
		{"rtcfg-closed", mapRuntimeConfigError(automation.ErrControllerClosed), api.ErrHandlerClosed},
	}
	for _, tc := range cases {
		if !errors.Is(tc.got, tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

func assertClosedFetcherHTTPProvider(t *testing.T) {
	t.Helper()
	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		t.Fatalf("NewFetcher: %v", err)
	}
	hp, err := newFetcherHTTPProvider(fetcher)
	if err != nil {
		t.Fatalf("newFetcherHTTPProvider: %v", err)
	}
	if err := fetcher.Close(); err != nil {
		t.Fatalf("fetcher.Close: %v", err)
	}
	if _, err := hp.FetchTorrentMeta(context.Background(), "https://example.com/a.torrent", "", 1024, time.Second); !errors.Is(err, automation.ErrControllerClosed) {
		t.Fatalf("closed fetcher FetchTorrentMeta = %v, want automation.ErrControllerClosed", err)
	}
}

func assertEngineTaskEnqueuerRealMappings(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	sfs := osfs.NewScopedFS()
	root := t.TempDir()
	stateDir, err := osfs.ResolveLocalDir(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	targetDir, err := osfs.ResolveLocalDir(filepath.Join(root, "dl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := sfs.EnsureRoot(targetDir, defaultDirPerm); err != nil {
		t.Fatal(err)
	}
	dbName, err := pathalg.ParseLocalRootedDestFor("kakera.db", sfs.LocalPathFlavor())
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(ctx, sqlite.Config{FS: sfs, Dir: stateDir, DBName: dbName})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()

	fetcher, err := hosthttp.NewFetcher(hosthttp.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fetcher.Close() }()
	sinkFactory, err := buildTestDiskSinkFactory(sfs)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{
		Repo:             store,
		FS:               sfs,
		Clock:            sys.NewRealClock(),
		Entropy:          sys.NewCryptoEntropy(),
		DefaultTargetDir: targetDir,
		RangeFetcher:     fetcher,
		DiskSinkFactory:  sinkFactory,
		DuplicatePolicy:  engine.DuplicateReject,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng.Close(ctx) }()
	if err := eng.Bootstrap(ctx); err != nil {
		t.Fatal(err)
	}

	enq, err := newEngineTaskEnqueuer(eng)
	if err != nil {
		t.Fatal(err)
	}
	missingCat, err := task.ParseCategoryName("does-not-exist")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enq.AddURI(ctx, automation.EnqueueURIRequest{
		URIs:     []string{"https://example.com/file1.bin"},
		Category: algebraic.Some(missingCat),
		Paused:   true,
	}); !errors.Is(err, automation.ErrCategoryNotFound) {
		t.Fatalf("AddURI(missing category) err = %v, want automation.ErrCategoryNotFound", err)
	}

	if err := enq.EnsureCategory(ctx, missingCat); err != nil {
		t.Fatalf("EnsureCategory first: %v", err)
	}
	if err := enq.EnsureCategory(ctx, missingCat); err != nil {
		t.Fatalf("EnsureCategory second (idempotent): %v", err)
	}
	taskID, err := enq.AddURI(ctx, automation.EnqueueURIRequest{
		URIs:     []string{"https://example.com/file1.bin"},
		Category: algebraic.Some(missingCat),
		Paused:   true,
	})
	if err != nil || !taskID.IsValid() {
		t.Fatalf("AddURI(existing category) = (%v, %v)", taskID, err)
	}
	if _, err := enq.AddURI(ctx, automation.EnqueueURIRequest{
		URIs:     []string{"https://example.com/file1.bin"},
		Category: algebraic.Some(missingCat),
		Paused:   true,
	}); !errors.Is(err, automation.ErrDuplicateTask) {
		t.Fatalf("AddURI(duplicate) err = %v, want automation.ErrDuplicateTask", err)
	}
}

func buildTestDiskSinkFactory(sfs *osfs.ScopedFS) (ports.DiskSinkFactory, error) {
	cfg := config.DefaultConfig()
	drivers, err := wireDiskAndProtocols(sfs, nil, sys.NewRealClock(), nil, cfg, &reloaderSlot{}, nil, newShutdownStack(defaultShutdownGrace))
	if err != nil {
		return nil, err
	}
	_ = drivers.protocols.closeAll(context.Background())
	_ = drivers.fetcher.Close()
	_ = drivers.proxyWrapper.Close()
	_ = drivers.dnsWrapper.Close()
	return drivers.sinkFactory, nil
}

func TestAutomationWiring_DisabledByDefaultStillServesCRUDDryRunAndRefresh(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	const (
		rpcSecret   = "auto-disabled-sec"
		secretKey   = "TopSecretRSSPasskey77"
		secretCook  = "uid=99; pass=TopSecretCookieVal88"
		secretAuthH = "Bearer TopSecretHeaderVal99"
	)
	var sawCookie atomic.Value
	rssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawCookie.Store(r.Header.Get("Cookie"))
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>DisabledModeFeed</title>
  <item>
    <guid>item-1</guid>
    <title>[Sub] Demo Show S01E01 1080p</title>
    <link>https://dl.example.com/show1.bin?passkey=%s</link>
    <enclosure url="https://dl.example.com/show1.bin?passkey=%s" length="1048576" type="application/octet-stream"/>
  </item>
</channel></rss>`, secretKey, secretKey)
	}))
	defer rssSrv.Close()

	yamlCfg := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: %q
api:
  enabled: true
  enable_metrics: true
webui:
  enabled: false
bt:
  enabled: false
`, rpcSecret)
	f := startEntryDaemon(t, yamlCfg, nil, true)
	if f.daemon.automationEnabled || f.daemon.watchEnabled || f.daemon.rssEnabled {
		t.Fatalf("expected automation disabled by default, got auto=%v watch=%v rss=%v",
			f.daemon.automationEnabled, f.daemon.watchEnabled, f.daemon.rssEnabled)
	}
	base := "http://" + f.daemon.addr
	hdr := authHeaders(rpcSecret)

	assertDisabledWatchReadiness(t, f, base, hdr)
	feedID, ruleID := assertDisabledRSSCRUDAndDryRun(t, f, base, hdr, rssSrv.URL, secretKey, secretCook, secretAuthH, &sawCookie)
	assertDisabledRSSRefreshCleanupAndMetrics(t, f, base, hdr, feedID, ruleID, secretKey)
}

func assertDisabledWatchReadiness(t *testing.T, f *entryDaemonFixture, base string, hdr map[string]string) {
	t.Helper()
	wStatus := mustUnmarshalJSON[api.WatchStatusDTO](t, mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/watch/status", hdr, "", http.StatusOK))
	if wStatus.Enabled || wStatus.WatchEnabled || len(wStatus.Dirs) != 0 {
		t.Fatalf("unexpected disabled watch status: %+v", wStatus)
	}
	scanRes := mustUnmarshalJSON[api.WatchScanResultDTO](t, mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/watch/scan", hdr, `{}`, http.StatusOK))
	if scanRes.DirsScanned != 0 {
		t.Fatalf("disabled ScanWatch dirs_scanned = %d, want 0", scanRes.DirsScanned)
	}
	mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/watch/scan", hdr, `{"watch_id":"missing"}`, http.StatusNotFound)
	mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/watch/history", hdr, "", http.StatusOK)
}

func assertDisabledRSSCRUDAndDryRun(
	t *testing.T,
	f *entryDaemonFixture,
	base string,
	hdr map[string]string,
	srvURL, secretKey, secretCook, secretAuthH string,
	sawCookie *atomic.Value,
) (feedID, ruleID string) {
	t.Helper()
	feedCreateBody := fmt.Sprintf(`{
		"name": "DemoPT",
		"url": "%s/feed.xml?passkey=%s",
		"cookie": %q,
		"headers": {"Authorization": %q, "X-Site": "demo"},
		"backfill": true
	}`, srvURL, secretKey, secretCook, secretAuthH)
	body := mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/feeds", hdr, feedCreateBody, http.StatusCreated)
	for _, leaked := range []string{secretKey, secretCook, secretAuthH} {
		if strings.Contains(body, leaked) {
			t.Fatalf("POST /kakera/api/v1/rss/feeds leaked secret %q: %s", leaked, body)
		}
	}
	createdFeed := mustUnmarshalJSON[api.RSSFeedDTO](t, body)
	if !createdFeed.HasCookie || createdFeed.Headers["X-Site"] != "demo" {
		t.Fatalf("unexpected created feed: %+v", createdFeed)
	}
	mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/feeds", hdr, feedCreateBody, http.StatusConflict)

	patchedFeed := mustUnmarshalJSON[api.RSSFeedDTO](t, mustHTTPStatus(t, f, http.MethodPatch, base+"/kakera/api/v1/rss/feeds/"+createdFeed.ID, hdr, `{"user_agent":"Kakera-test/1"}`, http.StatusOK))
	if !patchedFeed.HasCookie || patchedFeed.UserAgent != "Kakera-test/1" {
		t.Fatalf("PATCH feed should preserve cookie: %+v", patchedFeed)
	}

	ruleBody := `{"name":"DemoRule","include_regex":"Demo Show","smart_episode":true,"paused":true}`
	createdRule := mustUnmarshalJSON[api.RSSRuleDTO](t, mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/rules", hdr, ruleBody, http.StatusCreated))
	mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/rules", hdr, ruleBody, http.StatusConflict)

	dryBody := mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/rules/test", hdr, fmt.Sprintf(`{"rule_id":%q,"feed_id":%q}`, createdRule.ID, createdFeed.ID), http.StatusOK)
	if strings.Contains(dryBody, secretKey) {
		t.Fatalf("TestRule leaked passkey: %s", dryBody)
	}
	dryRes := mustUnmarshalJSON[api.TestRSSRuleResponse](t, dryBody)
	if dryRes.TotalItems != 1 || dryRes.MatchedItems != 1 || !slices.Contains(dryRes.Items[0].EpisodeKeys, "S01E01") {
		t.Fatalf("unexpected dry-run result: %+v", dryRes)
	}
	if gotCook, _ := sawCookie.Load().(string); gotCook != secretCook {
		t.Fatalf("feed fetch cookie = %q, want %q", gotCook, secretCook)
	}
	return createdFeed.ID, createdRule.ID
}

func assertDisabledRSSRefreshCleanupAndMetrics(
	t *testing.T,
	f *entryDaemonFixture,
	base string,
	hdr map[string]string,
	feedID, ruleID, secretKey string,
) {
	t.Helper()
	refSum := mustUnmarshalJSON[api.RSSRefreshSummaryDTO](t, mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/feeds/"+feedID+"/refresh", hdr, "", http.StatusOK))
	if refSum.ItemsEnqueued != 1 || len(refSum.TaskIDs) != 1 {
		t.Fatalf("manual refresh summary = %+v, want 1 enqueued", refSum)
	}
	itemsBody := mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/rss/items?feed_id="+feedID, hdr, "", http.StatusOK)
	if strings.Contains(itemsBody, secretKey) {
		t.Fatalf("GET /kakera/api/v1/rss/items leaked passkey: %s", itemsBody)
	}
	itemsPage := mustUnmarshalJSON[api.RSSItemsPageDTO](t, itemsBody)
	if itemsPage.Total != 1 || itemsPage.Items[0].Status != "enqueued" {
		t.Fatalf("unexpected rss items page: %+v", itemsPage)
	}
	resetEp := mustUnmarshalJSON[api.ResetRSSEpisodesResponse](t, mustHTTPStatus(t, f, http.MethodDelete, base+"/kakera/api/v1/rss/rules/"+ruleID+"/episodes", hdr, "", http.StatusOK))
	if resetEp.Deleted != 1 {
		t.Fatalf("reset episodes deleted = %d, want 1", resetEp.Deleted)
	}
	cleared := mustUnmarshalJSON[api.RSSFeedDTO](t, mustHTTPStatus(t, f, http.MethodPatch, base+"/kakera/api/v1/rss/feeds/"+feedID, hdr, `{"clear_cookie":true}`, http.StatusOK))
	if cleared.HasCookie {
		t.Fatalf("clear_cookie did not clear cookie: %+v", cleared)
	}
	mustHTTPStatus(t, f, http.MethodDelete, base+"/kakera/api/v1/rss/rules/"+ruleID, hdr, "", http.StatusOK)
	mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/rss/rules/"+ruleID, hdr, "", http.StatusNotFound)
	mustHTTPStatus(t, f, http.MethodDelete, base+"/kakera/api/v1/rss/feeds/"+feedID, hdr, "", http.StatusOK)
	mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/rss/feeds/"+feedID, hdr, "", http.StatusNotFound)

	metricsBody := mustHTTPStatus(t, f, http.MethodGet, base+"/metrics", hdr, "", http.StatusOK)
	if !strings.Contains(metricsBody, `kakera_automation_rss_polls_total{result="ok"} 1`) ||
		!strings.Contains(metricsBody, `kakera_automation_rss_items_total{result="enqueued"} 1`) {
		t.Fatalf("metrics missing automation counters:\n%s", metricsBody)
	}
}

func TestAutomationWiring_WatchScanHistoryAutoCategoryAndTorrent(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	const rpcSecret = "watch-wire-sec"
	root := t.TempDir()
	watchAutoDir := filepath.Join(root, "watch-auto")
	watchStrictDir := filepath.Join(root, "watch-strict")
	saveOverrideDir := filepath.Join(root, "custom-save")
	if err := os.MkdirAll(filepath.Join(watchAutoDir, "anime"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(watchStrictDir, 0o755); err != nil {
		t.Fatal(err)
	}

	yamlCfg := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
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
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
automation:
  enabled: true
  watch:
    enabled: true
    poll_interval: "1h"
    settle_delay: "0s"
    dirs:
      - id: "w-cat"
        path: %q
        enabled: true
        recursive: true
        map_subdirs_to_category: true
        auto_create_category: true
        tags: ["watch"]
        save_dir: %q
        paused: true
        on_success: "rename"
        on_error: "rename"
      - id: "w-strict"
        path: %q
        enabled: true
        category: "missing-cat"
        auto_create_category: false
        paused: true
        on_success: "move"
        on_error: "rename"
`, rpcSecret, watchAutoDir, saveOverrideDir, watchStrictDir)

	f := startEntryDaemon(t, yamlCfg, nil, true)
	if !f.daemon.automationEnabled || !f.daemon.watchEnabled || f.daemon.rssEnabled {
		t.Fatalf("unexpected startup flags: auto=%v watch=%v rss=%v",
			f.daemon.automationEnabled, f.daemon.watchEnabled, f.daemon.rssEnabled)
	}
	base := "http://" + f.daemon.addr
	hdr := authHeaders(rpcSecret)
	waitForWatchStartupScan(t, f, base, hdr)

	urlsPath := filepath.Join(watchAutoDir, "anime", "ep01.urls")
	if err := os.WriteFile(urlsPath, []byte("https://dl.example.com/anime-ep01.mkv\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	torrentPath := filepath.Join(watchAutoDir, "pack.torrent")
	if err := os.WriteFile(torrentPath, buildMinimalTestTorrent("pack.bin"), 0o600); err != nil {
		t.Fatal(err)
	}
	strictFailPath := filepath.Join(watchStrictDir, "needs-cat.urls")
	if err := os.WriteFile(strictFailPath, []byte("https://dl.example.com/strict.bin\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	res := mustUnmarshalJSON[api.WatchScanResultDTO](t, mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/watch/scan", hdr, `{}`, http.StatusOK))
	if res.DirsScanned != 2 || res.FilesEnqueued != 2 || res.FilesError != 1 || res.TasksEnqueued != 2 || len(res.TaskIDs) != 2 {
		t.Fatalf("unexpected scan summary: %+v", res)
	}
	for _, wantPath := range []string{urlsPath + ".added", torrentPath + ".added", strictFailPath + ".failed"} {
		if _, err := os.Stat(wantPath); err != nil {
			t.Fatalf("expected post-processed file %s: %v", wantPath, err)
		}
	}
	mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/categories/anime", hdr, "", http.StatusOK)

	histPage := mustUnmarshalJSON[api.WatchHistoryPageDTO](t, mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/watch/history?watch_id=w-cat&status=enqueued", hdr, "", http.StatusOK))
	if histPage.Total != 2 || len(histPage.Items) != 2 {
		t.Fatalf("unexpected w-cat enqueued history: %+v", histPage)
	}
	errPage := mustUnmarshalJSON[api.WatchHistoryPageDTO](t, mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/watch/history?watch_id=w-strict&status=error", hdr, "", http.StatusOK))
	if errPage.Total != 1 || errPage.Items[0].ErrorMessage == "" {
		t.Fatalf("unexpected w-strict error history: %+v", errPage)
	}
	wStatus := mustUnmarshalJSON[api.WatchStatusDTO](t, mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/watch/status", hdr, "", http.StatusOK))
	if !wStatus.Enabled || !wStatus.WatchEnabled || wStatus.ActiveDirs != 2 || wStatus.EnqueuedTotal < 2 || wStatus.ErrorTotal < 1 {
		t.Fatalf("unexpected watch status: %+v", wStatus)
	}
	metricsBody := mustHTTPStatus(t, f, http.MethodGet, base+"/metrics", hdr, "", http.StatusOK)
	for _, want := range []string{
		"kakera_automation_watch_dirs_active 2",
		`kakera_automation_watch_files_total{result="enqueued"} 2`,
		`kakera_automation_watch_files_total{result="error"} 1`,
	} {
		if !strings.Contains(metricsBody, want) {
			t.Fatalf("watch metrics missing %q:\n%s", want, metricsBody)
		}
	}
}

func startTwoPhaseRSSServer(t *testing.T, torrentBytes []byte) (*httptest.Server, func(int)) {
	t.Helper()
	var mu sync.Mutex
	phase := 1
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dl/ep01.torrent" {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(torrentBytes)
			return
		}
		mu.Lock()
		curPhase := phase
		mu.Unlock()
		if curPhase == 2 && r.Header.Get("If-None-Match") == `"etag-v2"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/rss+xml")
		if curPhase == 1 {
			w.Header().Set("ETag", `"etag-v1"`)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>AnimePT</title>
  <item><guid>old-0</guid><title>Show S01E00 Pilot</title><link>%s/dl/old.bin</link></item>
</channel></rss>`, srv.URL)
			return
		}
		w.Header().Set("ETag", `"etag-v2"`)
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>AnimePT</title>
  <item>
    <guid>ep1-a</guid>
    <title>[GroupA] Show S01E01 1080p</title>
    <enclosure url="%s/dl/ep01.torrent" length="16384" type="application/x-bittorrent"/>
  </item>
  <item>
    <guid>ep1-b</guid>
    <title>[GroupB] Show S01E01 720p</title>
    <enclosure url="%s/dl/ep01b.bin" length="16384" type="application/octet-stream"/>
  </item>
  <item>
    <guid>ep1-cam</guid>
    <title>[GroupC] Show S01E02 CAM</title>
    <enclosure url="%s/dl/ep02cam.bin" length="16384" type="application/octet-stream"/>
  </item>
</channel></rss>`, srv.URL, srv.URL, srv.URL)
	}))
	t.Cleanup(srv.Close)
	return srv, func(p int) {
		mu.Lock()
		phase = p
		mu.Unlock()
	}
}

func TestAutomationWiring_RSSFullLifecycleSmartEpisodeAndMetrics(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	const rpcSecret = "rss-wire-sec"
	rssSrv, setPhase := startTwoPhaseRSSServer(t, buildMinimalTestTorrent("rss-ep01.mkv"))

	yamlCfg := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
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
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
automation:
  enabled: true
  rss:
    enabled: true
    default_interval: "1h"
    min_interval: "30s"
`, rpcSecret)
	f := startEntryDaemon(t, yamlCfg, nil, true)
	if !f.daemon.automationEnabled || f.daemon.watchEnabled || !f.daemon.rssEnabled {
		t.Fatalf("unexpected startup flags: auto=%v watch=%v rss=%v",
			f.daemon.automationEnabled, f.daemon.watchEnabled, f.daemon.rssEnabled)
	}
	base := "http://" + f.daemon.addr
	hdr := authHeaders(rpcSecret)

	feed := mustUnmarshalJSON[api.RSSFeedDTO](t, mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/feeds", hdr, fmt.Sprintf(`{
		"name": "AnimePT",
		"url": "%s/rss?passkey=secret-rss-pk",
		"enabled": false,
		"backfill": false
	}`, rssSrv.URL), http.StatusCreated))

	p1 := mustUnmarshalJSON[api.RSSRefreshSummaryDTO](t, mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/feeds/"+feed.ID+"/refresh", hdr, "", http.StatusOK))
	if !p1.Seeded || p1.ItemsSeeded != 1 || p1.ItemsEnqueued != 0 {
		t.Fatalf("phase1 seed mismatch: %+v", p1)
	}

	rule := mustUnmarshalJSON[api.RSSRuleDTO](t, mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/rules", hdr, `{
		"name": "ShowHD",
		"include_regex": "Show",
		"exclude_regex": "CAM",
		"smart_episode": true,
		"category": "anime",
		"auto_create_category": true,
		"tags": ["rss"],
		"paused": true
	}`, http.StatusCreated))
	mustHTTPStatus(t, f, http.MethodPatch, base+"/kakera/api/v1/rss/feeds/"+feed.ID, hdr, `{"enabled":true}`, http.StatusOK)

	setPhase(2)

	dryBody := mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/rules/test", hdr,
		fmt.Sprintf(`{"rule_id":%q,"feed_id":%q}`, rule.ID, feed.ID), http.StatusOK)
	dryRes := mustUnmarshalJSON[api.TestRSSRuleResponse](t, dryBody)
	if dryRes.TotalItems != 3 || dryRes.MatchedItems != 1 || dryRes.RuleID != rule.ID {
		t.Fatalf("unexpected phase2 dry-run: %+v", dryRes)
	}

	refAll := mustUnmarshalJSON[api.RSSRefreshAllDTO](t, mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/refresh", hdr, "", http.StatusOK))
	if refAll.FeedsTotal != 1 || refAll.FeedsOK != 1 || refAll.ItemsEnqueued != 1 {
		t.Fatalf("unexpected refresh-all summary: %+v", refAll)
	}
	r0 := refAll.Results[0]
	if r0.ItemsEnqueued != 1 || r0.ItemsEpisodeDup != 1 || r0.ItemsFiltered != 1 || len(r0.TaskIDs) != 1 {
		t.Fatalf("unexpected phase2 feed summary: %+v", r0)
	}

	ref304 := mustUnmarshalJSON[api.RSSRefreshSummaryDTO](t, mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/feeds/"+feed.ID+"/refresh", hdr, "", http.StatusOK))
	if !ref304.NotModified {
		t.Fatalf("expected 304 NotModified, got %+v", ref304)
	}

	metricsBody := mustHTTPStatus(t, f, http.MethodGet, base+"/metrics", hdr, "", http.StatusOK)
	for _, want := range []string{
		"kakera_automation_rss_feeds_active 1",
		"kakera_automation_rss_rules_active 1",
		`kakera_automation_rss_polls_total{result="ok"} 2`,
		`kakera_automation_rss_polls_total{result="not_modified"} 1`,
		`kakera_automation_rss_items_total{result="seeded"} 1`,
		`kakera_automation_rss_items_total{result="enqueued"} 1`,
		`kakera_automation_rss_items_total{result="episode_dup"} 1`,
		`kakera_automation_rss_items_total{result="filtered"} 1`,
	} {
		if !strings.Contains(metricsBody, want) {
			t.Fatalf("metrics missing %q:\n%s", want, metricsBody)
		}
	}
}

func TestAutomationHotReload_WatchDirsRSSPolicyRollbackMetricsAndAPIToggle(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	const rpcSecret = "hot-auto-sec"
	root := t.TempDir()
	w1Dir := filepath.Join(root, "w1")
	w2Dir := filepath.Join(root, "w2")
	if err := os.MkdirAll(w1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(w2Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	rssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml")
		_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>HotRSS</title><item><guid>g1</guid><title>Item1</title><link>https://dl.example.com/1.bin</link></item></channel></rss>`))
	}))
	defer rssSrv.Close()

	yamlCfg := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: %q
api:
  enabled: true
  enable_metrics: true
webui:
  enabled: false
bt:
  enabled: false
automation:
  enabled: true
  watch:
    enabled: true
    poll_interval: "1h"
    settle_delay: "0s"
    dirs:
      - id: "w1"
        path: %q
        enabled: true
        paused: true
        on_success: "rename"
  rss:
    enabled: false
    default_interval: "15m"
    min_interval: "1m"
`, rpcSecret, w1Dir)
	f := startEntryDaemon(t, yamlCfg, nil, true)
	base := "http://" + f.daemon.addr
	hdr := authHeaders(rpcSecret)
	waitForWatchStartupScan(t, f, base, hdr)

	// Accumulate 1 watch enqueue and 1 RSS poll before hot-reload.
	if err := os.WriteFile(filepath.Join(w1Dir, "a.urls"), []byte("https://dl.example.com/a.bin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := mustUnmarshalJSON[api.WatchScanResultDTO](t, mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/watch/scan", hdr, `{}`, http.StatusOK)); res.FilesEnqueued != 1 {
		t.Fatalf("initial watch scan = %+v", res)
	}
	feedBody := fmt.Sprintf(`{"name":"HotFeed","url":"%s/rss"}`, rssSrv.URL)
	feed := mustUnmarshalJSON[api.RSSFeedDTO](t, mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/feeds", hdr, feedBody, http.StatusCreated))
	mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/rss/feeds/"+feed.ID+"/refresh", hdr, "", http.StatusOK)

	assertHotReloadAddInvalidAndDisable(t, f, base, hdr, w1Dir, w2Dir, feed.ID)
	assertHotReloadAPITogglePreservesAutomation(t, f, base, hdr, feed.ID)
	assertPrivilegedWatchDirsGuardHTTP(t, w1Dir)
}

func assertHotReloadAddInvalidAndDisable(t *testing.T, f *entryDaemonFixture, base string, hdr map[string]string, w1Dir, w2Dir, feedID string) {
	t.Helper()
	// Add watch dir w2 + update RSS policy; cumulative metrics must be preserved.
	mustHTTPStatus(t, f, http.MethodPatch, base+"/kakera/api/v1/config", hdr, mustMarshalJSON(t, map[string]any{
		"patch": map[string]any{
			"automation.watch.dirs": []map[string]any{
				{"id": "w1", "path": w1Dir, "enabled": true, "paused": true, "on_success": "rename"},
				{"id": "w2", "path": w2Dir, "enabled": true, "paused": true, "on_success": "rename"},
			},
			"automation.rss.default_interval":       "20m",
			"automation.rss.max_concurrent_fetches": 5,
		},
	}), http.StatusOK)
	wStat := mustUnmarshalJSON[api.WatchStatusDTO](t, mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/watch/status", hdr, "", http.StatusOK))
	if len(wStat.Dirs) != 2 || wStat.ActiveDirs != 2 || wStat.ScansTotal < 1 || wStat.EnqueuedTotal < 1 {
		t.Fatalf("hot-reload add w2 lost state or metrics: %+v", wStat)
	}

	// Unsupported watch pattern (.zip) fails in Prepare -> 400 and preserves live w1+w2 controller.
	mustHTTPStatus(t, f, http.MethodPatch, base+"/kakera/api/v1/config", hdr, mustMarshalJSON(t, map[string]any{
		"patch": map[string]any{
			"automation.watch.dirs": []map[string]any{
				{"id": "bad", "path": w1Dir, "enabled": true, "patterns": []string{".zip"}},
			},
		},
	}), http.StatusBadRequest)
	wAfterBad := mustUnmarshalJSON[api.WatchStatusDTO](t, mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/watch/status", hdr, "", http.StatusOK))
	if len(wAfterBad.Dirs) != 2 || wAfterBad.Dirs[0].ID != "w1" || wAfterBad.Dirs[1].ID != "w2" {
		t.Fatalf("invalid patch corrupted live watch controller: %+v", wAfterBad)
	}

	// Remove w2 and disable automation -> active_dirs=0, cumulative metrics preserved, RSS CRUD still works.
	mustHTTPStatus(t, f, http.MethodPatch, base+"/kakera/api/v1/config", hdr, mustMarshalJSON(t, map[string]any{
		"patch": map[string]any{
			"automation.enabled": false,
			"automation.watch.dirs": []map[string]any{
				{"id": "w1", "path": w1Dir, "enabled": true, "paused": true, "on_success": "rename"},
			},
		},
	}), http.StatusOK)
	wDis := mustUnmarshalJSON[api.WatchStatusDTO](t, mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/watch/status", hdr, "", http.StatusOK))
	if wDis.Enabled || wDis.ActiveDirs != 0 || len(wDis.Dirs) != 1 || wDis.EnqueuedTotal < 1 {
		t.Fatalf("disabled watch status mismatch: %+v", wDis)
	}
	mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/rss/feeds/"+feedID, hdr, "", http.StatusOK)
}

func assertHotReloadAPITogglePreservesAutomation(t *testing.T, f *entryDaemonFixture, base string, hdr map[string]string, feedID string) {
	t.Helper()
	mustHTTPStatus(t, f, http.MethodPatch, base+"/kakera/api/v1/config", hdr, `{"patch":{"api.enabled":false}}`, http.StatusOK)
	mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/watch/status", hdr, "", http.StatusNotFound)

	rep, err := f.daemon.reloader.ApplyPatch(context.Background(), makeSparse(t, map[string]any{"api.enabled": true}), false, true)
	if err != nil {
		t.Fatalf("re-enable api.enabled: %v", err)
	}
	if rep.AfterResponseFlush != nil {
		rep.AfterResponseFlush()
	}

	mustHTTPStatus(t, f, http.MethodGet, base+"/kakera/api/v1/rss/feeds/"+feedID, hdr, "", http.StatusOK)
	metricsBody := mustHTTPStatus(t, f, http.MethodGet, base+"/metrics", hdr, "", http.StatusOK)
	if !strings.Contains(metricsBody, `kakera_automation_watch_files_total{result="enqueued"} 1`) ||
		!strings.Contains(metricsBody, `kakera_automation_rss_polls_total{result="ok"} 1`) {
		t.Fatalf("metrics lost automation counters after hot-reload + api toggle:\n%s", metricsBody)
	}
}

func assertPrivilegedWatchDirsGuardHTTP(t *testing.T, watchDir string) {
	t.Helper()
	noSecretYAML := `
server:
  listen_addr: 127.0.0.1
  listen_port: 0
api:
  enabled: true
webui:
  enabled: false
bt:
  enabled: false
`
	fNoSec := startEntryDaemon(t, noSecretYAML, nil, true)
	noSecBase := "http://" + fNoSec.daemon.addr
	mustHTTPStatus(t, fNoSec, http.MethodPatch, noSecBase+"/kakera/api/v1/config", authHeaders(""), mustMarshalJSON(t, map[string]any{
		"patch": map[string]any{
			"automation.watch.dirs": []map[string]any{{"id": "p1", "path": watchDir}},
		},
	}), http.StatusForbidden)
}

func TestAutomationShutdown_LIFOOrderingAndZeroLeaks(t *testing.T) {
	t.Cleanup(func() { goleak.VerifyNone(t) })

	ctx := context.Background()
	tmp := t.TempDir()
	watchDir := filepath.Join(tmp, "watch")
	if err := os.MkdirAll(watchDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(tmp, "kakera.yaml")
	writeYAMLFile(t, cfgPath, fmt.Sprintf(`
storage:
  state_dir: %q
api:
  enabled: true
webui:
  enabled: false
bt:
  enabled: false
automation:
  enabled: true
  watch:
    enabled: true
    poll_interval: "1h"
    dirs:
      - id: "w-life"
        path: %q
        enabled: true
  rss:
    enabled: true
    default_interval: "1h"
    min_interval: "30s"
`, filepath.Join(tmp, "state"), watchDir))

	flags := &cli.ServeFlags{
		ConfigPath: algebraic.Some(cfgPath),
		Dir:        algebraic.Some(filepath.Join(tmp, "dl")),
		ListenAddr: algebraic.Some("127.0.0.1"),
		ListenPort: algebraic.Some(0),
	}
	stack := newShutdownStack(defaultShutdownGrace)
	var stages []string
	stack.SetOnStage(func(stage string) { stages = append(stages, stage) })
	stderr := &lockedBuffer{}
	daemon, err := wireDaemon(ctx, flags, staticEnv{}, stderr, stack, func(bool) {})
	if err != nil {
		t.Fatalf("wireDaemon: %v", err)
	}
	if !daemon.automationEnabled || !daemon.watchEnabled || !daemon.rssEnabled {
		t.Fatalf("expected all automation flags enabled, got auto=%v watch=%v rss=%v",
			daemon.automationEnabled, daemon.watchEnabled, daemon.rssEnabled)
	}
	autoHolder := daemon.reloader.autoHolder
	if autoHolder == nil || !autoHolder.IsValid() {
		t.Fatal("expected valid autoHolder wired on reloader")
	}
	autoStore := newAPIAutomationStoreAdapter(autoHolder)

	if err := stack.Shutdown(ctx); err != nil {
		t.Fatalf("stack.Shutdown: %v", err)
	}
	if daemon.logCloser != nil {
		_ = daemon.logCloser.Close()
	}

	wantOrder := []string{
		"config-reloader",
		"entry-servers",
		"automation-controllers",
		"maintenance-guards",
		"rate-schedule",
		"core-engine",
		"events-and-hooks",
		"disk-pipeline",
		"sqlite-store",
	}
	if !slices.Equal(stages, wantOrder) {
		t.Fatalf("LIFO shutdown stages = %v, want %v", stages, wantOrder)
	}
	if autoHolder.IsValid() {
		t.Fatal("autoHolder must report IsValid()==false after shutdown")
	}
	if _, err := autoStore.GetWatchStatus(ctx); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("GetWatchStatus after shutdown = %v, want api.ErrHandlerClosed", err)
	}
	if _, err := autoStore.ListRSSFeeds(ctx); !errors.Is(err, api.ErrHandlerClosed) {
		t.Fatalf("ListRSSFeeds after shutdown = %v, want api.ErrHandlerClosed", err)
	}
}

func TestAutomationHolder_RollbackRestoresConfigAndPreservesMetrics(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	root := t.TempDir()
	w1Dir := filepath.Join(root, "w1")
	if err := os.MkdirAll(w1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	yamlCfg := fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: "rb-sec"
api:
  enabled: true
webui:
  enabled: false
bt:
  enabled: false
automation:
  enabled: true
  watch:
    enabled: true
    poll_interval: "1h"
    settle_delay: "0s"
    dirs:
      - id: "w1"
        path: %q
        enabled: true
        paused: true
        on_success: "rename"
`, w1Dir)
	f := startEntryDaemon(t, yamlCfg, nil, true)
	base := "http://" + f.daemon.addr
	hdr := authHeaders("rb-sec")
	waitForWatchStartupScan(t, f, base, hdr)

	if err := os.WriteFile(filepath.Join(w1Dir, "rb.urls"), []byte("https://dl.example.com/rb.bin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustHTTPStatus(t, f, http.MethodPost, base+"/kakera/api/v1/watch/scan", hdr, `{}`, http.StatusOK)

	r := f.daemon.reloader
	prevMetrics := r.autoHolder.Metrics()
	if prevMetrics.WatchScansTotal < 1 || prevMetrics.WatchFilesEnqueuedTotal < 1 {
		t.Fatalf("expected non-zero metrics before rollback, got %+v", prevMetrics)
	}

	r.mu.Lock()
	nextSnap := r.active
	nextCfg := cloneConfig(r.active.Config)
	nextCfg.Automation.Enabled = false
	nextCfg.Automation.Watch.Dirs = nil
	nextSnap.Config = &nextCfg
	staged, err := r.prepareCoreReloadLocked(nextSnap)
	if err != nil {
		r.mu.Unlock()
		t.Fatalf("prepareCoreReloadLocked: %v", err)
	}
	if err := r.commitCoreReloadLocked(context.Background(), staged); err != nil {
		r.mu.Unlock()
		t.Fatalf("commitCoreReloadLocked: %v", err)
	}
	if m := r.autoHolder.Metrics(); m.WatchDirsActive != 0 {
		r.mu.Unlock()
		t.Fatalf("expected WatchDirsActive==0 after commit disable, got %+v", m)
	}
	r.rollbackCoreReloadLocked(context.Background(), staged)
	r.mu.Unlock()

	after := r.autoHolder.Metrics()
	if after.WatchDirsActive != 1 ||
		after.WatchScansTotal < prevMetrics.WatchScansTotal ||
		after.WatchFilesEnqueuedTotal < prevMetrics.WatchFilesEnqueuedTotal {
		t.Fatalf("rollback failed to restore watch controller or lost metrics: before=%+v after=%+v", prevMetrics, after)
	}
}
