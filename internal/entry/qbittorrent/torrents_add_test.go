package qbittorrent

import (
	"bytes"
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/engine"
)

func doMultipartAdd(t *testing.T, h http.Handler, fields map[string]string, files map[string][]byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("WriteField(%s): %v", k, err)
		}
	}
	for name, blob := range files {
		pw, err := mw.CreateFormFile("torrents", name)
		if err != nil {
			t.Fatalf("CreateFormFile(%s): %v", name, err)
		}
		if _, err := pw.Write(blob); err != nil {
			t.Fatalf("Write(%s): %v", name, err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("mw.Close: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/torrents/add", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTorrentsAdd_MultipartFilesOptionsRenameAndDuplicate(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := &fakeQBBackend{}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	blob1 := buildValidTorrentBlob(t, "https://tracker.example/announce", "", false, 65536, 131072)
	rec := doMultipartAdd(t, h, map[string]string{
		"savepath":           "/downloads/movies",
		"category":           "movies-radarr",
		"tags":               "4k, hdr",
		"stopped":            "true",
		"dlLimit":            "1000000",
		"upLimit":            "250000",
		"ratioLimit":         "2.5",
		"seedingTimeLimit":   "120",
		"sequentialDownload": "true",
		"addToTopOfQueue":    "true",
		"rename":             "Custom Movie Name",
	}, map[string][]byte{"movie.torrent": blob1})
	if rec.Code != http.StatusOK || rec.Body.String() != "Ok." {
		t.Fatalf("multipart add = (%d, %q), want (200, Ok.)", rec.Code, rec.Body.String())
	}

	// Category auto-created with empty savePath; torrent options, tags, position, paused, and rename applied.
	if len(fb.categories) != 1 || fb.categories[0].Category.Name.String() != "movies-radarr" || fb.categories[0].Category.Options.Dir.IsSome() {
		t.Fatalf("auto-created category mismatch: %+v", fb.categories)
	}
	if len(fb.addedTors) != 1 {
		t.Fatalf("addedTors = %d, want 1", len(fb.addedTors))
	}
	req := fb.addedTors[0]
	st120, okST := req.Options.SeedTime.Get()
	dur120, okDur := st120.Duration()
	if req.Options.Dir.OrElse("") != "/downloads/movies" || !req.Paused || req.Position.OrElse(-1) != 0 ||
		req.Options.MaxDownloadLimit.OrElse(option.UnlimitedByteRate()).BytesPerSec() != 1000000 ||
		req.Options.MaxUploadLimit.OrElse(option.UnlimitedByteRate()).BytesPerSec() != 250000 ||
		req.Options.SeedRatio.OrElse(-1) != 2.5 ||
		!okST || !okDur || dur120.Std() != 120*time.Minute ||
		!req.Options.SequentialDownload.OrElse(false) || len(req.Tags) != 2 {
		t.Fatalf("add torrent request options mismatch: %+v", req)
	}
	if len(fb.tasks) != 1 || fb.tasks[0].Name != "Custom Movie Name" {
		t.Fatalf("rename did not apply: %+v", fb.tasks)
	}

	// Re-uploading the exact same torrent hits ErrDuplicateTask -> idempotent 200 Ok. without re-adding.
	dupRec := doMultipartAdd(t, h, map[string]string{"category": "movies-radarr"}, map[string][]byte{"dup.torrent": blob1})
	if dupRec.Code != http.StatusOK || dupRec.Body.String() != "Ok." || len(fb.tasks) != 1 {
		t.Fatalf("duplicate add = (%d, %q, tasks=%d), want (200, Ok., 1)", dupRec.Code, dupRec.Body.String(), len(fb.tasks))
	}

	// Multi-file upload adds both distinct torrents (and autoTMM=true ignores savepath).
	blob2 := buildValidTorrentBlob(t, "https://tracker2.example/announce", "c2", false, 65536, 65536)
	blob3 := buildValidTorrentBlob(t, "https://tracker3.example/announce", "c3", false, 32768, 65536)
	multiRec := doMultipartAdd(t, h, map[string]string{
		"autoTMM":  "true",
		"savepath": "/should/be/ignored",
	}, map[string][]byte{"a.torrent": blob2, "b.torrent": blob3})
	if multiRec.Code != http.StatusOK || len(fb.tasks) != 3 {
		t.Fatalf("multi-file add = (%d, tasks=%d), want (200, 3)", multiRec.Code, len(fb.tasks))
	}
	if fb.addedTors[1].Options.Dir.IsSome() {
		t.Fatalf("autoTMM=true should ignore savepath, got %v", fb.addedTors[1].Options.Dir)
	}
}

func TestTorrentsAdd_MagnetHTTPFetchCookieAndSeedLimits(t *testing.T) {
	defer goleak.VerifyNone(t)

	const passkey = "deadbeefcafebabe1122334455667788"
	fetchedBlob := buildValidTorrentBlob(t, "https://pt.example/"+passkey+"/announce", "", true, 65536, 131072)
	var gotURL, gotCookie string

	fb := &fakeQBBackend{}
	h, err := newHandlerWithBackend(Config{
		PathPrefix: DefaultPathPrefix,
		TorrentFetcher: func(_ context.Context, rawURL, cookie string) ([]byte, error) {
			gotURL, gotCookie = rawURL, cookie
			return fetchedBlob, nil
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// urlencoded magnet + HTTP .torrent URL with cookie, ratioLimit=-1 (0.0), seedingTimeLimit=-1 (SeedTimeUnlimited).
	magnet := "magnet:?xt=urn:btih:1111111111111111111111111111111111111111&dn=Show"
	torURL := "https://indexer.example/download.torrent?passkey=" + passkey
	rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/add", url.Values{
		"urls":             {magnet + "\r\n" + torURL + "\nftp://ignored.invalid/file"},
		"cookie":           {"uid=42; pass=secret"},
		"paused":           {"true"},
		"ratioLimit":       {"-1"},
		"seedingTimeLimit": {"-1"},
	})
	if rec.Code != http.StatusOK || rec.Body.String() != "Ok." {
		t.Fatalf("urlencoded add = (%d, %q), want (200, Ok.)", rec.Code, rec.Body.String())
	}
	if gotURL != torURL || gotCookie != "uid=42; pass=secret" {
		t.Fatalf("TorrentFetcher args = (%q, %q)", gotURL, gotCookie)
	}
	if len(fb.addedURIs) != 1 || len(fb.addedTors) != 1 {
		t.Fatalf("added = (uris=%d, tors=%d), want (1, 1)", len(fb.addedURIs), len(fb.addedTors))
	}
	uReq := fb.addedURIs[0]
	stUnlim, hasUnlim := uReq.Options.SeedTime.Get()
	if !uReq.Paused || uReq.Options.SeedRatio.OrElse(-1) != 0.0 || !hasUnlim || !stUnlim.IsUnlimited() {
		t.Fatalf("ratioLimit=-1 / seedingTimeLimit=-1 mismatch: ratio=%v time=%v", uReq.Options.SeedRatio, uReq.Options.SeedTime)
	}

	// seedingTimeLimit=0 explicitly sets Some(SeedTimeDuration(0)); ratioLimit=-2 leaves SeedRatio=None.
	rec0 := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/add", url.Values{
		"urls":             {magnet},
		"ratioLimit":       {"-2"},
		"seedingTimeLimit": {"0"},
	})
	if rec0.Code != http.StatusOK {
		t.Fatalf("add(seedTime=0) = (%d, %q)", rec0.Code, rec0.Body.String())
	}
	uReq0 := fb.addedURIs[1]
	st0, hasST0 := uReq0.Options.SeedTime.Get()
	dur0, hasDur0 := st0.Duration()
	if uReq0.Options.SeedRatio.IsSome() || !hasST0 || !hasDur0 || dur0.Std() != 0 {
		t.Fatalf("ratioLimit=-2 / seedingTimeLimit=0 mismatch: ratio=%v time=%v", uReq0.Options.SeedRatio, uReq0.Options.SeedTime)
	}

	// seedingTimeLimit < -2 returns 400.
	if recBad := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/add", url.Values{
		"urls":             {magnet},
		"seedingTimeLimit": {"-3"},
	}); recBad.Code != http.StatusBadRequest {
		t.Fatalf("seedingTimeLimit=-3 = %d, want 400", recBad.Code)
	}

	// Multipart request carrying urls-only (common in *arr clients) also works.
	mpURLRec := doMultipartAdd(t, h, map[string]string{
		"urls":             magnet,
		"seedingTimeLimit": "-2",
	}, nil)
	if mpURLRec.Code != http.StatusOK || len(fb.addedURIs) != 3 || fb.addedURIs[2].Options.SeedTime.IsSome() {
		t.Fatalf("multipart urls-only add = (%d, uris=%d)", mpURLRec.Code, len(fb.addedURIs))
	}
}

func TestTorrentsAdd_ErrorsAndEdgeCases(t *testing.T) {
	defer goleak.VerifyNone(t)

	const passkey = "deadbeefcafebabe1122334455667788"
	magnet := "magnet:?xt=urn:btih:1111111111111111111111111111111111111111&dn=Show"
	torURL := "https://indexer.example/download.torrent?passkey=" + passkey

	fb := &fakeQBBackend{}
	h, err := newHandlerWithBackend(Config{
		PathPrefix: DefaultPathPrefix,
		TorrentFetcher: func(_ context.Context, _, _ string) ([]byte, error) {
			return nil, errors.New("403 forbidden https://pt.example/" + passkey)
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// Empty payload or bad option must NOT auto-create orphan categories.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/add", url.Values{"category": {"orphan-empty"}}); r.Code != http.StatusUnsupportedMediaType || r.Body.String() != "Fails." {
		t.Fatalf("empty add = (%d, %q), want (415, Fails.)", r.Code, r.Body.String())
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/add", url.Values{"urls": {magnet}, "dlLimit": {"bad"}, "category": {"orphan-bad"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("bad dlLimit = %d, want 400", r.Code)
	}
	if len(fb.categories) != 0 {
		t.Fatalf("failed requests should not create categories, got %+v", fb.categories)
	}

	// Unsupported scheme only, empty multipart file, failed fetch, or nil fetcher -> 415 Fails.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/add", url.Values{"urls": {"file:///etc/passwd"}}); r.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("unsupported scheme add = %d, want 415", r.Code)
	}
	if r := doMultipartAdd(t, h, nil, map[string][]byte{"empty.torrent": nil}); r.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("empty torrent part = %d, want 415", r.Code)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/add", url.Values{"urls": {torURL}}); r.Code != http.StatusUnsupportedMediaType || strings.Contains(r.Body.String(), passkey) {
		t.Fatalf("failed fetch add = (%d, %q), want 415 without passkey", r.Code, r.Body.String())
	}
	hNoFetch, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend(noFetch): %v", err)
	}
	if r := doAuthedReq(hNoFetch, "", http.MethodPost, "/api/v2/torrents/add", url.Values{"urls": {torURL}}); r.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("nil fetcher add = %d, want 415", r.Code)
	}

	// Closed engine -> 503; context canceled -> 408; context deadline -> 504.
	fb.addURIErr = engine.ErrEngineClosed
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/add", url.Values{"urls": {magnet}}); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed engine add = %d, want 503", r.Code)
	}
	fb.addURIErr = context.Canceled
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/add", url.Values{"urls": {magnet}}); r.Code != http.StatusRequestTimeout {
		t.Fatalf("canceled add = %d, want 408", r.Code)
	}
	fb.addURIErr = context.DeadlineExceeded
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/add", url.Values{"urls": {magnet}}); r.Code != http.StatusGatewayTimeout {
		t.Fatalf("deadline add = %d, want 504", r.Code)
	}
}
