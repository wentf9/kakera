package conformance

import (
	"encoding/base64"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"go.uber.org/goleak"
)

func TestAria2Explorer_HeadersArrayAndStringForms(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	payloadArray := makeDeterministicPayload(0xb1, 64<<10)
	arrayPath := "/explorer/array-headers.bin"
	arrayURL := env.fileSrv.addStatic(arrayPath, payloadArray, "")

	gidArr := callRPC[string](env, "ae-arr", "aria2.addUri", []string{arrayURL}, map[string]any{
		"out":    "array-headers.bin",
		"header": []string{"Cookie: sid=secret123", "Referer: https://example.com"},
	})
	env.waitStatus(gidArr, "complete", testPollTimeout)

	arrReqs := env.fileSrv.recordedFor(arrayPath)
	if len(arrReqs) == 0 {
		t.Fatalf("no HTTP requests recorded for %s", arrayPath)
	}
	assertRecordedHeaderPresent(t, arrReqs, "Cookie", "sid=secret123")
	assertRecordedHeaderPresent(t, arrReqs, "Referer", "https://example.com")

	arrOpts := callRPC[map[string]string](env, "ae-arr-opt", "aria2.getOption", gidArr)
	if strings.Contains(arrOpts["header"], "secret123") {
		t.Fatalf("aria2.getOption leaked raw Cookie secret: %q", arrOpts["header"])
	}

	payloadStr := makeDeterministicPayload(0xb2, 64<<10)
	strPath := "/explorer/string-header.bin"
	strURL := env.fileSrv.addStatic(strPath, payloadStr, "")

	gidStr := callRPC[string](env, "ae-str", "aria2.addUri", []string{strURL}, map[string]any{
		"out":    "string-header.bin",
		"header": "User-Agent: Mozilla/5.0",
	})
	env.waitStatus(gidStr, "complete", testPollTimeout)

	strReqs := env.fileSrv.recordedFor(strPath)
	if len(strReqs) == 0 {
		t.Fatalf("no HTTP requests recorded for %s", strPath)
	}
	assertRecordedHeaderPresent(t, strReqs, "User-Agent", "Mozilla/5.0")
}

func assertRecordedHeaderPresent(t *testing.T, reqs []recordedHTTPReq, headerName, wantVal string) {
	t.Helper()
	var seen []string
	for _, r := range reqs {
		got := r.Headers.Get(headerName)
		seen = append(seen, r.Method+":"+got)
		if got == wantVal {
			return
		}
	}
	t.Fatalf("loopback server never received %s: %q (recorded=%v)", headerName, wantVal, seen)
}

func TestAria2Explorer_RFC5987FilenameAndOutOverride(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	const wantCJKName = "测试文件.bin"
	const disposition = `attachment; filename="fallback.bin"; filename*=UTF-8''%E6%B5%8B%E8%AF%95%E6%96%87%E4%BB%B6.bin`

	payload1 := makeDeterministicPayload(0xc1, 96<<10)
	url1 := env.fileSrv.addStatic("/explorer/download-cjk", payload1, disposition)

	gid1 := callRPC[string](env, "ae-cjk", "aria2.addUri", []string{url1})
	env.waitStatus(gid1, "complete", testPollTimeout)

	_, hash1 := env.readDownloadedFile(wantCJKName)
	if hash1 != sha256Hex(payload1) {
		t.Fatalf("%s SHA-256 = %s, want %s", wantCJKName, hash1, sha256Hex(payload1))
	}
	files1 := callRPC[[]aria2rpc.FileDTO](env, "ae-cjk-files", "aria2.getFiles", gid1)
	if len(files1) != 1 || !strings.HasSuffix(files1[0].Path, wantCJKName) || files1[0].Index != "1" || files1[0].Selected != "true" {
		t.Fatalf("getFiles for RFC 5987 download = %+v, want path ending with %q", files1, wantCJKName)
	}

	t.Run("explicit_out_overrides_content_disposition", func(t *testing.T) {
		const explicitOut = "override-输出.bin"
		payload2 := makeDeterministicPayload(0xc2, 48<<10)
		url2 := env.fileSrv.addStatic("/explorer/download-override", payload2, disposition)

		gid2 := callRPC[string](env, "ae-out", "aria2.addUri", []string{url2}, map[string]any{"out": explicitOut})
		env.waitStatus(gid2, "complete", testPollTimeout)

		_, hash2 := env.readDownloadedFile(explicitOut)
		if hash2 != sha256Hex(payload2) {
			t.Fatalf("%s SHA-256 = %s, want %s", explicitOut, hash2, sha256Hex(payload2))
		}
		files2 := callRPC[[]aria2rpc.FileDTO](env, "ae-out-files", "aria2.getFiles", gid2)
		if len(files2) != 1 || !strings.HasSuffix(files2[0].Path, explicitOut) {
			t.Fatalf("getFiles for out override = %+v, want path ending with %q", files2, explicitOut)
		}
	})
}

func TestAria2Explorer_AuthFailureAndZeroSecretLeak(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	const wrongSecret = "wrongsecret123"

	singleCases := []struct {
		name string
		req  map[string]any
	}{
		{
			name: "wrong_token",
			req: map[string]any{
				"jsonrpc": "2.0",
				"id":      "auth-wrong",
				"method":  "aria2.getVersion",
				"params":  []any{"token:" + wrongSecret},
			},
		},
		{
			name: "missing_token",
			req: map[string]any{
				"jsonrpc": "2.0",
				"id":      "auth-missing",
				"method":  "aria2.getGlobalStat",
				"params":  []any{},
			},
		},
		{
			name: "wrong_outer_multicall_token",
			req: map[string]any{
				"jsonrpc": "2.0",
				"id":      "auth-mc-outer",
				"method":  "system.multicall",
				"params": []any{
					"token:" + wrongSecret,
					[]map[string]any{{"methodName": "aria2.getVersion", "params": []any{}}},
				},
			},
		},
	}

	for _, tc := range singleCases {
		code, _, raw := env.postJSON(tc.req)
		if code != http.StatusBadRequest {
			t.Fatalf("%s: HTTP status = %d, want 400, body=%s", tc.name, code, string(raw))
		}
		assertNoSecretLeak(t, tc.name+" response", string(raw), wrongSecret, testRPCSecret)
		var resp rpcEnvelope
		if err := jsonv2.Unmarshal(raw, &resp); err != nil || resp.Error == nil {
			t.Fatalf("%s: expected RPC error, got err=%v resp=%+v", tc.name, err, resp)
		}
		if resp.Error.Code != aria2rpc.CodeAria2Unauthorized || resp.Error.Message != "Unauthorized" {
			t.Fatalf("%s: error = %+v, want {code: 1, message: \"Unauthorized\"}", tc.name, resp.Error)
		}
	}

	t.Run("multicall_wrong_inner_token_no_secret_leak", func(t *testing.T) {
		mcReq := map[string]any{
			"jsonrpc": "2.0",
			"id":      "auth-mc-inner",
			"method":  "system.multicall",
			"params": [][]map[string]any{{
				{"methodName": "aria2.getVersion", "params": []any{"token:" + wrongSecret}},
				{"methodName": "aria2.getGlobalStat", "params": []any{env.tokenParam()}},
			}},
		}
		code, _, raw := env.postJSON(mcReq)
		if code != http.StatusOK {
			t.Fatalf("inner multicall auth HTTP %d: %s", code, string(raw))
		}
		assertNoSecretLeak(t, "inner multicall response", string(raw), wrongSecret, testRPCSecret)

		var mcEnv rpcEnvelope
		if err := jsonv2.Unmarshal(raw, &mcEnv); err != nil || mcEnv.Error != nil {
			t.Fatalf("inner multicall decode err=%v rpcErr=%+v", err, mcEnv.Error)
		}
		var items []jsontext.Value
		if err := jsonv2.Unmarshal(mcEnv.Result, &items); err != nil || len(items) != 2 {
			t.Fatalf("inner multicall items len=%d err=%v", len(items), err)
		}
		var innerErr rpcErrObj
		if items[0].Kind() != '{' || jsonv2.Unmarshal(items[0], &innerErr) != nil ||
			innerErr.Code != aria2rpc.CodeAria2Unauthorized || innerErr.Message != "Unauthorized" {
			t.Fatalf("inner multicall item[0] = %s, want {code: 1, message: \"Unauthorized\"}", string(items[0]))
		}
		_ = unwrapMulticallItem[aria2rpc.GlobalStatDTO](t, items[1])
	})

	assertNoSecretLeak(t, "server logs", env.logBuf.String(), wrongSecret, testRPCSecret)
}

func assertNoSecretLeak(t *testing.T, where, text string, forbidden ...string) {
	t.Helper()
	for _, s := range forbidden {
		if strings.Contains(text, s) {
			t.Fatalf("%s leaked forbidden secret %q in:\n%s", where, s, text)
		}
	}
}

func TestAria2Explorer_RemoveTasksWithTrailingRemoveFileFlag(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	httpPayload := makeDeterministicPayload(0xd1, 32<<10)
	httpURL := env.fileSrv.addStatic("/explorer/completed-del.bin", httpPayload, "")
	httpGID := callRPC[string](env, "ae-http-add", "aria2.addUri", []string{httpURL}, map[string]any{"out": "completed-del.bin"})
	env.waitStatus(httpGID, "complete", testPollTimeout)

	httpDelItems := callAriaNgMulticall(t, env, "ae-http-del", []map[string]any{{
		"methodName": "aria2.removeDownloadResult",
		"params":     []any{env.tokenParam(), httpGID, true},
	}})
	if got := unwrapMulticallItem[string](t, httpDelItems[0]); got != "OK" {
		t.Fatalf("Aria2 Explorer removeDownloadResult(gid, true) = %q, want OK", got)
	}
	if _, gotHash := env.readDownloadedFile("completed-del.bin"); gotHash != sha256Hex(httpPayload) {
		t.Fatalf("completed-del.bin must remain intact on disk when removeFile=true; hash=%s", gotHash)
	}

	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "ae-bt-seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(ae-bt-seed): %v", err)
	}
	built := buildConformanceTorrent(t, env.sfs, seedDir, "ae-paused-bt", 16384, "http://127.0.0.1:1/announce", []btFileFixture{
		{name: "payload.bin", data: makeDeterministicPayload(0xd2, 32<<10)},
	})
	btGID := callRPC[string](env, "ae-bt-add", "aria2.addTorrent",
		base64.StdEncoding.EncodeToString(built.metaBlob), []string{}, map[string]any{"pause": "true"})
	env.waitStatus(btGID, "paused", testPollTimeout)

	btForceItems := callAriaNgMulticall(t, env, "ae-bt-force-rm", []map[string]any{{
		"methodName": "aria2.forceRemove",
		"params":     []any{env.tokenParam(), btGID, false},
	}})
	if got := unwrapMulticallItem[string](t, btForceItems[0]); got != btGID {
		t.Fatalf("Aria2 Explorer forceRemove(gid, false) = %q, want %q", got, btGID)
	}
	env.waitStatus(btGID, "removed", testPollTimeout)

	btClearItems := callAriaNgMulticall(t, env, "ae-bt-clear", []map[string]any{{
		"methodName": "aria2.removeDownloadResult",
		"params":     []any{env.tokenParam(), btGID, false},
	}})
	if got := unwrapMulticallItem[string](t, btClearItems[0]); got != "OK" {
		t.Fatalf("Aria2 Explorer removeDownloadResult(gid, false) = %q, want OK", got)
	}

	if stopped := callRPC[[]map[string]any](env, "ae-stopped", "aria2.tellStopped", -1, 100); len(stopped) != 0 {
		t.Fatalf("expected empty stopped list after Aria2 Explorer removals, got %+v", stopped)
	}
}
