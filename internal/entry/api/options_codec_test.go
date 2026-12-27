package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/engine"
)

func TestOptionsCodec_UploadLimitsSnakeAndKebabAndScope(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("task-scope-accepts-snake-and-kebab-upload-limit", testCodecTaskScopeUploadLimits)
	t.Run("task-scope-rejects-global-overall-upload-limit", testCodecTaskScopeRejectsOverallUploadLimit)
	t.Run("global-scope-accepts-both-keys-snake-and-kebab", testCodecGlobalScopeUploadLimits)
	t.Run("rejects-duplicate-canonical-option-keys-deterministically", testCodecRejectsDuplicateCanonicalKeys)
	t.Run("rejects-read-only-runtime-keys-and-strips-legacy", testCodecRejectsReadOnlyRuntimeKeys)
}

func testCodecTaskScopeUploadLimits(t *testing.T) {
	cases := []struct {
		name    string
		raw     map[string]any
		wantBPS int64
	}{
		{"snake-string", map[string]any{"max_upload_limit": "512K"}, 512 << 10},
		{"kebab-string", map[string]any{"max-upload-limit": "2M"}, 2 << 20},
		{"snake-int-zero", map[string]any{"max_upload_limit": 0}, 0},
		{"kebab-string-zero", map[string]any{"max-upload-limit": "0"}, 0},
		{"kebab-float-int", map[string]any{"max-upload-limit": float64(65536)}, 65536},
	}
	for _, tc := range cases {
		layer, err := decodeOptionLayerMap(tc.raw, true)
		if err != nil {
			t.Fatalf("%s: decodeOptionLayerMap(%v): %v", tc.name, tc.raw, err)
		}
		got, ok := layer.MaxUploadLimit.Get()
		if !ok || got.BytesPerSec() != tc.wantBPS {
			t.Fatalf("%s: MaxUploadLimit = (%v, %v), want Some(%d)", tc.name, got, ok, tc.wantBPS)
		}
		if len(layer.LegacyPassthrough) != 0 {
			t.Fatalf("%s: upload limit leaked into LegacyPassthrough: %v", tc.name, layer.LegacyPassthrough)
		}
	}
}

func testCodecTaskScopeRejectsOverallUploadLimit(t *testing.T) {
	for _, key := range []string{"max_overall_upload_limit", "max-overall-upload-limit"} {
		if _, err := decodeOptionLayerMap(map[string]any{key: "1M"}, true); !errors.Is(err, engine.ErrInvalidOption) {
			t.Fatalf("task scope %s err = %v, want ErrInvalidOption", key, err)
		}
	}
}

func testCodecGlobalScopeUploadLimits(t *testing.T) {
	layerSnake, err := decodeOptionLayerMap(map[string]any{
		"max_upload_limit":         "256K",
		"max_overall_upload_limit": "4M",
	}, false)
	if err != nil {
		t.Fatalf("decodeOptionLayerMap(snake): %v", err)
	}
	if ul, ok := layerSnake.MaxUploadLimit.Get(); !ok || ul.BytesPerSec() != 256<<10 {
		t.Fatalf("snake MaxUploadLimit = (%v, %v), want Some(256K)", ul, ok)
	}
	if oul, ok := layerSnake.MaxOverallUploadLimit.Get(); !ok || oul.BytesPerSec() != 4<<20 {
		t.Fatalf("snake MaxOverallUploadLimit = (%v, %v), want Some(4M)", oul, ok)
	}

	layerKebab, err := decodeOptionLayerMap(map[string]any{
		"max-upload-limit":         0,
		"max-overall-upload-limit": "0",
	}, false)
	if err != nil {
		t.Fatalf("decodeOptionLayerMap(kebab): %v", err)
	}
	if ul, ok := layerKebab.MaxUploadLimit.Get(); !ok || !ul.IsUnlimited() {
		t.Fatalf("kebab MaxUploadLimit = (%v, %v), want Some(0)", ul, ok)
	}
	if oul, ok := layerKebab.MaxOverallUploadLimit.Get(); !ok || !oul.IsUnlimited() {
		t.Fatalf("kebab MaxOverallUploadLimit = (%v, %v), want Some(0)", oul, ok)
	}
}

func TestHandler_UploadLimitsEndToEndTaskTorrentAndGlobal(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{BuildVersion: "2.0.0-test"}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	assertGlobalUploadLimitHandlers(t, h)
	assertTaskUploadLimitHandlers(t, h)
	assertTorrentUploadLimitHandlers(t, h)
	assertDuplicateAndReadOnlyOptionHTTPRejections(t, h)
}

func testCodecRejectsDuplicateCanonicalKeys(t *testing.T) {
	cases := []struct {
		name      string
		raw       map[string]any
		taskScope bool
		wantKey   string
	}{
		{
			name:      "upload-limit-snake-and-kebab",
			raw:       map[string]any{"max_upload_limit": "512K", "max-upload-limit": "1M"},
			taskScope: true,
			wantKey:   option.KeyMaxUploadLimit,
		},
		{
			name:      "upload-limit-same-value-still-rejected",
			raw:       map[string]any{"max_upload_limit": "512K", "max-upload-limit": "512K"},
			taskScope: true,
			wantKey:   option.KeyMaxUploadLimit,
		},
		{
			name:      "overall-upload-limit-global-scope",
			raw:       map[string]any{"max_overall_upload_limit": "1M", "max-overall-upload-limit": "2M"},
			taskScope: false,
			wantKey:   option.KeyMaxOverallUploadLimit,
		},
		{
			name:      "headers-and-header",
			raw:       map[string]any{"headers": []string{"X-A: 1"}, "header": []string{"X-B: 2"}},
			taskScope: true,
			wantKey:   option.KeyHeader,
		},
		{
			name:      "bt-sequential-snake-and-kebab",
			raw:       map[string]any{"bt_sequential": true, "bt-sequential": false},
			taskScope: true,
			wantKey:   option.KeySequentialDownload,
		},
		{
			name:      "trimmed-whitespace-alias",
			raw:       map[string]any{"dir": "/a", " dir ": "/b"},
			taskScope: true,
			wantKey:   option.KeyDir,
		},
	}
	for _, tc := range cases {
		_, err := decodeOptionLayerMap(tc.raw, tc.taskScope)
		if !errors.Is(err, engine.ErrInvalidOption) {
			t.Fatalf("%s: err = %v, want ErrInvalidOption", tc.name, err)
		}
		if !strings.Contains(err.Error(), "duplicate option") || !strings.Contains(err.Error(), tc.wantKey) {
			t.Fatalf("%s: unexpected error message %q", tc.name, err.Error())
		}
	}

	conflictWithBadVal := map[string]any{"max_upload_limit": "not-a-rate", "max-upload-limit": "1M"}
	var firstMsg string
	for i := range 20 {
		_, err := decodeOptionLayerMap(conflictWithBadVal, true)
		if !errors.Is(err, engine.ErrInvalidOption) || !strings.Contains(err.Error(), "duplicate option") {
			t.Fatalf("iter %d: err = %v, want deterministic duplicate option ErrInvalidOption", i, err)
		}
		if i == 0 {
			firstMsg = err.Error()
		} else if err.Error() != firstMsg {
			t.Fatalf("iter %d: non-deterministic error %q != %q", i, err.Error(), firstMsg)
		}
	}
}

func testCodecRejectsReadOnlyRuntimeKeys(t *testing.T) {
	for _, key := range option.ReadOnlyRuntimeKeys() {
		for _, taskScope := range []bool{true, false} {
			if _, err := decodeOptionLayerMap(map[string]any{key: "override"}, taskScope); !errors.Is(err, engine.ErrInvalidOption) {
				t.Fatalf("read-only key %q (taskScope=%v) err = %v, want ErrInvalidOption", key, taskScope, err)
			}
		}
		snake := strings.ReplaceAll(key, "-", "_")
		if _, err := decodeOptionLayerMap(map[string]any{snake: "override"}, false); !errors.Is(err, engine.ErrInvalidOption) {
			t.Fatalf("read-only snake key %q err = %v, want ErrInvalidOption", snake, err)
		}
	}

	eff, err := option.ResolveEffectiveOptions(option.TaskOptionLayer{}, option.TaskOptionLayer{}, option.GlobalOptionLayer{}, option.GlobalOptionLayer{}, option.GlobalOptionLayer{})
	if err != nil {
		t.Fatalf("ResolveEffectiveOptions: %v", err)
	}
	eff.LegacyPassthrough["log-level"] = "stale-debug"
	eff.LegacyPassthrough["no-proxy"] = "stale.local"
	eff.LegacyPassthrough["file-allocation"] = "none"
	mapped := mapEffectiveTaskOptionsToMap(eff)
	for _, key := range option.ReadOnlyRuntimeKeys() {
		if v, leaked := mapped[key]; leaked {
			t.Fatalf("mapEffectiveTaskOptionsToMap leaked stale read-only key %q=%v", key, v)
		}
	}
	if mapped["file-allocation"] != "none" {
		t.Fatalf("legitimate passthrough lost in mapEffectiveTaskOptionsToMap: %+v", mapped)
	}
}

func assertDuplicateAndReadOnlyOptionHTTPRejections(t *testing.T, h *Handler) {
	t.Helper()
	addRec := doAPIReq(t, h, http.MethodPost, "/api/v2/tasks", `{"uris":["https://example.com/ro-dup.bin"]}`, nil)
	if addRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v2/tasks = (%d, %q)", addRec.Code, addRec.Body.String())
	}
	var created TaskDTO
	mustDecodeJSON(t, addRec.Body.Bytes(), &created)

	torB64 := base64.StdEncoding.EncodeToString([]byte("d8:announce19:http://t.local/test4:infod4:name4:testee"))

	dupRequests := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPatch, "/api/v2/options", `{"max_upload_limit":"512K","max-upload-limit":"1M"}`},
		{http.MethodPatch, "/api/v2/tasks/" + created.GID + "/options", `{"max_upload_limit":"512K","max-upload-limit":"1M"}`},
		{http.MethodPost, "/api/v2/tasks", `{"uris":["https://example.com/dup.bin"],"options":{"bt_sequential":true,"bt-sequential":false}}`},
		{http.MethodPost, "/api/v2/tasks/torrent", fmt.Sprintf(`{"torrent_base64":%q,"options":{"select_file":"1","select-file":"2"}}`, torB64)},
	}
	for _, req := range dupRequests {
		rec := doAPIReq(t, h, req.method, req.path, req.body, nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), CodeInvalidOption) {
			t.Fatalf("%s %s duplicate keys = (%d, %q), want 400 invalid_option", req.method, req.path, rec.Code, rec.Body.String())
		}
	}

	for _, key := range option.ReadOnlyRuntimeKeys() {
		globalRec := doAPIReq(t, h, http.MethodPatch, "/api/v2/options", fmt.Sprintf(`{%q:"override"}`, key), nil)
		if globalRec.Code != http.StatusBadRequest || !strings.Contains(globalRec.Body.String(), CodeInvalidOption) {
			t.Fatalf("PATCH /api/v2/options(%s) = (%d, %q), want 400 invalid_option", key, globalRec.Code, globalRec.Body.String())
		}
		taskRec := doAPIReq(t, h, http.MethodPatch, "/api/v2/tasks/"+created.GID+"/options", fmt.Sprintf(`{%q:"override"}`, key), nil)
		if taskRec.Code != http.StatusBadRequest || !strings.Contains(taskRec.Body.String(), CodeInvalidOption) {
			t.Fatalf("PATCH task options(%s) = (%d, %q), want 400 invalid_option", key, taskRec.Code, taskRec.Body.String())
		}
	}
	addRoRec := doAPIReq(t, h, http.MethodPost, "/api/v2/tasks", `{"uris":["https://example.com/ro.bin"],"options":{"log-level":"debug"}}`, nil)
	if addRoRec.Code != http.StatusBadRequest || !strings.Contains(addRoRec.Body.String(), CodeInvalidOption) {
		t.Fatalf("POST /api/v2/tasks(log-level) = (%d, %q), want 400 invalid_option", addRoRec.Code, addRoRec.Body.String())
	}
	torRoRec := doAPIReq(t, h, http.MethodPost, "/api/v2/tasks/torrent",
		fmt.Sprintf(`{"torrent_base64":%q,"options":{"enable-dht":"false"}}`, torB64), nil)
	if torRoRec.Code != http.StatusBadRequest || !strings.Contains(torRoRec.Body.String(), CodeInvalidOption) {
		t.Fatalf("POST /api/v2/tasks/torrent(enable-dht) = (%d, %q), want 400 invalid_option", torRoRec.Code, torRoRec.Body.String())
	}
}

func assertGlobalUploadLimitHandlers(t *testing.T, h *Handler) {
	t.Helper()

	initGlob := doAPIReq(t, h, http.MethodGet, "/api/v2/options", "", nil)
	if initGlob.Code != http.StatusOK {
		t.Fatalf("GET /api/v2/options = (%d, %q)", initGlob.Code, initGlob.Body.String())
	}
	var opts map[string]any
	mustDecodeJSON(t, initGlob.Body.Bytes(), &opts)
	if opts[option.KeyMaxUploadLimit] != "0" || opts[option.KeyMaxOverallUploadLimit] != "0" {
		t.Fatalf("default global upload limits = (%v, %v), want (\"0\", \"0\")",
			opts[option.KeyMaxUploadLimit], opts[option.KeyMaxOverallUploadLimit])
	}

	patchSnake := doAPIReq(t, h, http.MethodPatch, "/api/v2/options",
		`{"max_upload_limit":"512K","max_overall_upload_limit":"2M"}`, nil)
	if patchSnake.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v2/options (snake) = (%d, %q)", patchSnake.Code, patchSnake.Body.String())
	}
	mustDecodeJSON(t, patchSnake.Body.Bytes(), &opts)
	if opts[option.KeyMaxUploadLimit] != "524288" || opts[option.KeyMaxOverallUploadLimit] != "2097152" {
		t.Fatalf("after snake PATCH = (%v, %v), want (524288, 2097152)",
			opts[option.KeyMaxUploadLimit], opts[option.KeyMaxOverallUploadLimit])
	}

	patchKebab := doAPIReq(t, h, http.MethodPatch, "/api/v2/options",
		`{"max-upload-limit":131072,"max-overall-upload-limit":0}`, nil)
	if patchKebab.Code != http.StatusOK {
		t.Fatalf("PATCH /api/v2/options (kebab) = (%d, %q)", patchKebab.Code, patchKebab.Body.String())
	}
	mustDecodeJSON(t, patchKebab.Body.Bytes(), &opts)
	if opts[option.KeyMaxUploadLimit] != "131072" || opts[option.KeyMaxOverallUploadLimit] != "0" {
		t.Fatalf("after kebab PATCH = (%v, %v), want (131072, 0)",
			opts[option.KeyMaxUploadLimit], opts[option.KeyMaxOverallUploadLimit])
	}

	badGlob := doAPIReq(t, h, http.MethodPatch, "/api/v2/options", `{"max_overall_upload_limit":-1}`, nil)
	if badGlob.Code != http.StatusBadRequest || !strings.Contains(badGlob.Body.String(), CodeInvalidOption) {
		t.Fatalf("invalid global PATCH = (%d, %q), want 400 invalid_option", badGlob.Code, badGlob.Body.String())
	}
}

func assertTaskUploadLimitHandlers(t *testing.T, h *Handler) {
	t.Helper()

	inheritRec := doAPIReq(t, h, http.MethodPost, "/api/v2/tasks",
		`{"uris":["https://example.com/inherit.bin"],"max_upload_limit":null}`, nil)
	if inheritRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v2/tasks (inherit) = (%d, %q)", inheritRec.Code, inheritRec.Body.String())
	}
	var inheritTask TaskDTO
	mustDecodeJSON(t, inheritRec.Body.Bytes(), &inheritTask)
	assertTaskOptionValue(t, h, inheritTask.GID, option.KeyMaxUploadLimit, "131072")

	addRec := doAPIReq(t, h, http.MethodPost, "/api/v2/tasks",
		`{"uris":["https://example.com/ul.bin"],"max_upload_limit":0,"options":{"max-upload-limit":"1M"}}`, nil)
	if addRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v2/tasks (explicit zero) = (%d, %q)", addRec.Code, addRec.Body.String())
	}
	var zeroTask TaskDTO
	mustDecodeJSON(t, addRec.Body.Bytes(), &zeroTask)
	assertTaskOptionValue(t, h, zeroTask.GID, option.KeyMaxUploadLimit, "0")

	strRec := doAPIReq(t, h, http.MethodPost, "/api/v2/tasks",
		`{"uris":["https://example.com/ul2.bin"],"max_upload_limit":"384K"}`, nil)
	if strRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/v2/tasks (384K) = (%d, %q)", strRec.Code, strRec.Body.String())
	}
	var strTask TaskDTO
	mustDecodeJSON(t, strRec.Body.Bytes(), &strTask)
	assertTaskOptionValue(t, h, strTask.GID, option.KeyMaxUploadLimit, "393216")

	patchSnake := doAPIReq(t, h, http.MethodPatch, "/api/v2/tasks/"+strTask.GID+"/options",
		`{"max_upload_limit":"1M"}`, nil)
	if patchSnake.Code != http.StatusOK || !strings.Contains(patchSnake.Body.String(), `"max-upload-limit":"1048576"`) {
		t.Fatalf("PATCH task snake = (%d, %q)", patchSnake.Code, patchSnake.Body.String())
	}
	patchKebab := doAPIReq(t, h, http.MethodPatch, "/api/v2/tasks/"+strTask.GID+"/options",
		`{"max-upload-limit":0}`, nil)
	if patchKebab.Code != http.StatusOK || !strings.Contains(patchKebab.Body.String(), `"max-upload-limit":"0"`) {
		t.Fatalf("PATCH task kebab zero = (%d, %q)", patchKebab.Code, patchKebab.Body.String())
	}

	for _, body := range []string{`{"max_overall_upload_limit":"1M"}`, `{"max-overall-upload-limit":"1M"}`} {
		rec := doAPIReq(t, h, http.MethodPatch, "/api/v2/tasks/"+strTask.GID+"/options", body, nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), CodeInvalidOption) {
			t.Fatalf("PATCH task %s = (%d, %q), want 400 invalid_option", body, rec.Code, rec.Body.String())
		}
	}

	for _, rawVal := range []string{`-1`, `"bad"`, `true`} {
		body := fmt.Sprintf(`{"uris":["https://example.com/bad.bin"],"max_upload_limit":%s}`, rawVal)
		rec := doAPIReq(t, h, http.MethodPost, "/api/v2/tasks", body, nil)
		if rec.Code != http.StatusBadRequest ||
			!strings.Contains(rec.Body.String(), CodeInvalidOption) ||
			!strings.Contains(rec.Body.String(), "max_upload_limit") {
			t.Fatalf("POST /api/v2/tasks invalid %s = (%d, %q)", rawVal, rec.Code, rec.Body.String())
		}
	}
}

func assertTorrentUploadLimitHandlers(t *testing.T, h *Handler) {
	t.Helper()
	torB64 := base64.StdEncoding.EncodeToString([]byte("d8:announce19:http://t.local/test4:infod4:name4:testee"))

	recStr := doAPIReq(t, h, http.MethodPost, "/api/v2/tasks/torrent",
		fmt.Sprintf(`{"torrent_base64":%q,"max_upload_limit":"1M"}`, torB64), nil)
	if recStr.Code != http.StatusCreated {
		t.Fatalf("POST /api/v2/tasks/torrent (1M) = (%d, %q)", recStr.Code, recStr.Body.String())
	}
	var torStr TaskDTO
	mustDecodeJSON(t, recStr.Body.Bytes(), &torStr)
	assertTaskOptionValue(t, h, torStr.GID, option.KeyMaxUploadLimit, "1048576")

	recZero := doAPIReq(t, h, http.MethodPost, "/api/v2/tasks/torrent",
		fmt.Sprintf(`{"torrent_base64":%q,"max_upload_limit":0,"options":{"max_upload_limit":"256K"}}`, torB64), nil)
	if recZero.Code != http.StatusCreated {
		t.Fatalf("POST /api/v2/tasks/torrent (0) = (%d, %q)", recZero.Code, recZero.Body.String())
	}
	var torZero TaskDTO
	mustDecodeJSON(t, recZero.Body.Bytes(), &torZero)
	assertTaskOptionValue(t, h, torZero.GID, option.KeyMaxUploadLimit, "0")

	recBad := doAPIReq(t, h, http.MethodPost, "/api/v2/tasks/torrent",
		fmt.Sprintf(`{"torrent_base64":%q,"max_upload_limit":"-5K"}`, torB64), nil)
	if recBad.Code != http.StatusBadRequest ||
		!strings.Contains(recBad.Body.String(), CodeInvalidOption) ||
		!strings.Contains(recBad.Body.String(), "max_upload_limit") {
		t.Fatalf("POST /api/v2/tasks/torrent invalid = (%d, %q)", recBad.Code, recBad.Body.String())
	}
}

func assertTaskOptionValue(t *testing.T, h *Handler, gid, key string, want any) {
	t.Helper()
	rec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+gid+"/options", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v2/tasks/%s/options = (%d, %q)", gid, rec.Code, rec.Body.String())
	}
	var opts map[string]any
	mustDecodeJSON(t, rec.Body.Bytes(), &opts)
	if opts[key] != want {
		t.Fatalf("task %s option %q = %v, want %v (all=%v)", gid, key, opts[key], want, opts)
	}
}
