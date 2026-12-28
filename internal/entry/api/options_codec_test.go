package api

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

func TestHandler_TaskOptionsGetPatchAndRFC7396NullClear(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{BuildVersion: "1.0.0-test"}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	// Explicit null in POST options keeps None default (inherits global default).
	createBody := `{
		"uris": ["https://example.com/archive.tar.zst"],
		"options": {
			"dir": "/downloads",
			"max_download_limit": "2M",
			"max_upload_limit": null,
			"seed_time": "60m",
			"proxy_override": "http://alice:SecretProxyPw99@proxy.local:8080",
			"header": ["Authorization: Bearer SecretHeaderTok88", "X-Client: kakera"],
			"referer": "https://site.example/dl?token=SecretRefTok77",
			"timeout": "45s",
			"bt_sequential": true
		}
	}`
	addRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks", createBody, nil)
	if addRec.Code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks = (%d, %q)", addRec.Code, addRec.Body.String())
	}
	var created TaskDTO
	mustDecodeJSON(t, addRec.Body.Bytes(), &created)

	assertInitialRedactedTaskOptions(t, h, created.ID)
	assertPatchAndNullClearTaskOptions(t, h, created.ID)
}

func assertInitialRedactedTaskOptions(t *testing.T, h *Handler, taskID string) {
	t.Helper()
	// GET /kakera/api/v1/tasks/{id}/options returns {effective, overrides} with secrets redacted.
	getRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+taskID+"/options", "", nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET task options = (%d, %q)", getRec.Code, getRec.Body.String())
	}
	bodyStr := getRec.Body.String()
	for _, secretVal := range []string{"SecretProxyPw99", "SecretHeaderTok88", "SecretRefTok77"} {
		if strings.Contains(bodyStr, secretVal) {
			t.Fatalf("GET task options leaked secret %q in %s", secretVal, bodyStr)
		}
	}
	var resp TaskOptionsResponse
	mustDecodeJSON(t, getRec.Body.Bytes(), &resp)
	if resp.Overrides.MaxUploadLimit.IsSome() {
		t.Fatalf("explicit null in POST should keep MaxUploadLimit None, got %+v", resp.Overrides.MaxUploadLimit)
	}
	if resp.Effective.MaxDownloadLimit.BytesPerSec() != 2<<20 || resp.Effective.MaxUploadLimit.BytesPerSec() != 0 {
		t.Fatalf("effective limits mismatch: dl=%v ul=%v", resp.Effective.MaxDownloadLimit, resp.Effective.MaxUploadLimit)
	}
	if !resp.Effective.SequentialDownload || resp.Effective.SeedTime.String() != "1h0m0s" {
		t.Fatalf("effective seed_time/sequential mismatch: %+v", resp.Effective)
	}
	if po, ok := resp.Overrides.ProxyOverride.Get(); !ok || po != "http://[REDACTED]@proxy.local:8080" {
		t.Fatalf("unexpected overrides proxy_override: (%q, %v)", po, ok)
	}
	if po, ok := resp.Effective.ProxyOverride.Get(); !ok || po != "http://[REDACTED]@proxy.local:8080" {
		t.Fatalf("unexpected effective proxy_override: (%q, %v)", po, ok)
	}
}

func assertPatchAndNullClearTaskOptions(t *testing.T, h *Handler, taskID string) {
	t.Helper()
	// PATCH updates values: seed_time="0s", proxy_override="direct", max_upload_limit="512K", header=[].
	patchRec := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/tasks/"+taskID+"/options", `{
		"max_upload_limit": "512K",
		"seed_time": "0s",
		"proxy_override": "direct",
		"header": [],
		"bt_sequential": false
	}`, nil)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH task options = (%d, %q)", patchRec.Code, patchRec.Body.String())
	}
	var patchedResp TaskOptionsResponse
	mustDecodeJSON(t, patchRec.Body.Bytes(), &patchedResp)
	effProxy, hasEffProxy := patchedResp.Effective.ProxyOverride.Get()
	if patchedResp.Effective.MaxUploadLimit.BytesPerSec() != 512<<10 ||
		patchedResp.Effective.SeedTime.String() != "0s" ||
		patchedResp.Effective.SequentialDownload ||
		!hasEffProxy || effProxy != "direct" {
		t.Fatalf("after PATCH effective mismatch: %+v", patchedResp.Effective)
	}
	if hdrs, ok := patchedResp.Overrides.Header.Get(); !ok || hdrs == nil || len(hdrs) != 0 {
		t.Fatalf("explicit empty header [] should be Some([]), got (%v, %v)", hdrs, ok)
	}

	// RFC 7396 null clears overrides back to global defaults; omitted keys remain untouched.
	clearRec := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/tasks/"+taskID+"/options", `{
		"max_upload_limit": null,
		"seed_time": null,
		"proxy_override": null,
		"header": null
	}`, nil)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("PATCH clear options = (%d, %q)", clearRec.Code, clearRec.Body.String())
	}
	var clearedResp TaskOptionsResponse
	mustDecodeJSON(t, clearRec.Body.Bytes(), &clearedResp)
	if clearedResp.Overrides.MaxUploadLimit.IsSome() || clearedResp.Overrides.SeedTime.IsSome() ||
		clearedResp.Overrides.ProxyOverride.IsSome() || clearedResp.Overrides.Header.IsSome() {
		t.Fatalf("expected cleared fields to be None in overrides: %+v", clearedResp.Overrides)
	}
	if clearedResp.Overrides.MaxDownloadLimit.IsNone() {
		t.Fatalf("omitted max_download_limit must remain unchanged in overrides")
	}
	if !clearedResp.Effective.SeedTime.IsUnlimited() || clearedResp.Effective.MaxUploadLimit.BytesPerSec() != 0 || clearedResp.Effective.ProxyOverride.IsSome() {
		t.Fatalf("cleared effective values should fall back to defaults: %+v", clearedResp.Effective)
	}
	if clearedResp.Effective.Header == nil || !slices.Equal(clearedResp.Effective.Header, []string{}) {
		t.Fatalf("expected non-nil empty effective header slice, got %#v", clearedResp.Effective.Header)
	}

	// Set seed_time="unlimited" explicitly as an override.
	unlimRec := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/tasks/"+taskID+"/options", `{"seed_time":"unlimited"}`, nil)
	if unlimRec.Code != http.StatusOK {
		t.Fatalf("PATCH seed_time unlimited = (%d, %q)", unlimRec.Code, unlimRec.Body.String())
	}
	var unlimResp TaskOptionsResponse
	mustDecodeJSON(t, unlimRec.Body.Bytes(), &unlimResp)
	if st, ok := unlimResp.Overrides.SeedTime.Get(); !ok || !st.IsUnlimited() {
		t.Fatalf("seed_time unlimited override = (%v, %v)", st, ok)
	}
}

func TestHandler_TaskOptionsStrictRejectionsAndTorrentOptions(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	// Removed global /options endpoints return 404.
	for _, path := range []string{"/kakera/api/v1/options", "/api/v2/options"} {
		if r := doAPIReq(t, h, http.MethodGet, path, "", nil); r.Code != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404", path, r.Code)
		}
		if r := doAPIReq(t, h, http.MethodPatch, path, `{}`, nil); r.Code != http.StatusNotFound {
			t.Fatalf("PATCH %s = %d, want 404", path, r.Code)
		}
	}

	created := createTestHTTP(t, h, "opts.bin")

	badPatches := []struct {
		name     string
		body     string
		wantCode string
		secret   string
	}{
		{"empty_object", `{}`, CodeBadRequest, ""},
		{"kebab_case_rejected", `{"max-upload-limit":"1M"}`, CodeBadRequest, ""},
		{"legacy_all_proxy_rejected", `{"all_proxy":"http://127.0.0.1:8080"}`, CodeBadRequest, ""},
		{"global_only_key_rejected", `{"max_overall_upload_limit":"1M"}`, CodeBadRequest, ""},
		{"unknown_key_rejected", `{"unknown_option":true}`, CodeBadRequest, ""},
		{"numeric_byte_rate_rejected", `{"max_upload_limit":0}`, CodeBadRequest, ""},
		{"numeric_duration_rejected", `{"timeout":30}`, CodeBadRequest, ""},
		{"invalid_byte_rate", `{"max_upload_limit":"-5K"}`, CodeInvalidOption, ""},
		{"invalid_seed_time", `{"seed_time":"-1m"}`, CodeInvalidOption, ""},
		{"invalid_duration", `{"retry_wait":"notaduration"}`, CodeInvalidOption, ""},
		{"invalid_select_file", `{"select_file":"abc"}`, CodeInvalidOption, ""},
		{"invalid_checksum", `{"checksum":"bad-checksum"}`, CodeInvalidChecksum, ""},
		{"invalid_proxy_redacted", `{"proxy_override":"ftp://u:SecretProxyLeak99@proxy.local:21"}`, CodeInvalidOption, "SecretProxyLeak99"},
		{"literal_redacted_placeholder_rejected", `{"proxy_override":"http://[REDACTED]@proxy.local:8080"}`, CodeInvalidOption, ""},
		{"invalid_split_zero", `{"split":0}`, CodeInvalidOption, ""},
	}
	for _, tc := range badPatches {
		t.Run(tc.name, func(t *testing.T) {
			rec := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/tasks/"+created.ID+"/options", tc.body, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("PATCH %s = (%d, %q), want 400", tc.body, rec.Code, rec.Body.String())
			}
			var ae APIError
			mustDecodeJSON(t, rec.Body.Bytes(), &ae)
			if ae.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q (body=%s)", ae.Code, tc.wantCode, rec.Body.String())
			}
			if tc.secret != "" && strings.Contains(rec.Body.String(), tc.secret) {
				t.Fatalf("error response leaked secret %q: %s", tc.secret, rec.Body.String())
			}
		})
	}

	// POST /kakera/api/v1/tasks also rejects literal [REDACTED] proxy_override on write.
	badRedactedAdd := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks",
		`{"uris":["https://example.com/a.bin"],"options":{"proxy_override":"http://[REDACTED]@proxy.local:8080"}}`, nil)
	assertAPIError(t, badRedactedAdd, http.StatusBadRequest, CodeInvalidOption)

	// Torrent creation with unified options + paused flag.
	torB64 := base64.StdEncoding.EncodeToString([]byte("d8:announce19:http://t.local/test4:infod4:name4:testee"))
	torRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/torrent",
		fmt.Sprintf(`{"torrent_base64":%q,"paused":true,"options":{"max_upload_limit":"1M","bt_sequential":true,"seed_ratio":2.5}}`, torB64), nil)
	if torRec.Code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks/torrent = (%d, %q)", torRec.Code, torRec.Body.String())
	}
	var torTask TaskDTO
	mustDecodeJSON(t, torRec.Body.Bytes(), &torTask)
	if torTask.State != "paused" {
		t.Fatalf("paused torrent state = %q, want paused", torTask.State)
	}
	optRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+torTask.ID+"/options", "", nil)
	var torOpts TaskOptionsResponse
	mustDecodeJSON(t, optRec.Body.Bytes(), &torOpts)
	if torOpts.Effective.MaxUploadLimit.BytesPerSec() != 1<<20 || !torOpts.Effective.SequentialDownload || torOpts.Effective.SeedRatio != 2.5 {
		t.Fatalf("torrent effective options mismatch: %+v", torOpts.Effective)
	}

	// Torrent creation rejects legacy top-level option fields and invalid option values.
	badTorTop := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/torrent",
		fmt.Sprintf(`{"torrent_base64":%q,"max_upload_limit":"1M"}`, torB64), nil)
	assertAPIError(t, badTorTop, http.StatusBadRequest, CodeBadRequest)

	badTorVal := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/torrent",
		fmt.Sprintf(`{"torrent_base64":%q,"options":{"max_upload_limit":"-5K"}}`, torB64), nil)
	assertAPIError(t, badTorVal, http.StatusBadRequest, CodeInvalidOption)
}
