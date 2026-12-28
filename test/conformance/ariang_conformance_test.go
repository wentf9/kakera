package conformance

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"go.uber.org/goleak"
)

func TestAriaNg_InitialConnectMulticall(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	reqBody := map[string]any{
		"jsonrpc": "2.0",
		"id":      "QXJpYU5nXzE3MDAwMDAwMDBfMQ==",
		"method":  "system.multicall",
		"params": [][]map[string]any{{
			{"methodName": "aria2.getVersion", "params": []any{env.tokenParam()}},
			{"methodName": "aria2.getGlobalOption", "params": []any{env.tokenParam()}},
			{"methodName": "aria2.getGlobalStat", "params": []any{env.tokenParam()}},
		}},
	}
	code, _, raw := env.postJSON(reqBody)
	if code != http.StatusOK {
		t.Fatalf("AriaNg connect multicall HTTP %d: %s", code, string(raw))
	}
	if strings.Contains(string(raw), testRPCSecret) || strings.Contains(string(raw), "rpc-secret") {
		t.Fatalf("connect multicall response leaked secret or rpc-secret: %s", string(raw))
	}

	var resp rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal connect multicall: %v", err)
	}
	if resp.Error != nil {
		t.Fatalf("unexpected RPC error: %+v", resp.Error)
	}
	var items []jsontext.Value
	if err := jsonv2.Unmarshal(resp.Result, &items); err != nil || len(items) != 3 {
		t.Fatalf("expected 3 multicall items, got len=%d err=%v raw=%s", len(items), err, string(resp.Result))
	}

	ver := unwrapMulticallItem[aria2rpc.VersionDTO](t, items[0])
	if ver.Version != testBuildVersion {
		t.Fatalf("version = %q, want %q", ver.Version, testBuildVersion)
	}
	wantFeatures := []string{"Async DNS", "BitTorrent", "HTTPS", "IPv6", "Message Digest", "Metalink"}
	if !slices.Equal(ver.EnabledFeatures, wantFeatures) {
		t.Fatalf("enabledFeatures = %v, want %v", ver.EnabledFeatures, wantFeatures)
	}

	gopts := unwrapMulticallItem[map[string]string](t, items[1])
	for _, key := range []string{"dir", "split", "max-connection-per-server", "max-concurrent-downloads", "check-certificate"} {
		if strings.TrimSpace(gopts[key]) == "" {
			t.Errorf("getGlobalOption missing required key %q: %+v", key, gopts)
		}
	}
	if gopts["check-certificate"] != "true" {
		t.Errorf("getGlobalOption[check-certificate] = %q, want \"true\"", gopts["check-certificate"])
	}
	if gopts["dir"] != env.downloadDir.Raw() {
		t.Errorf("getGlobalOption[dir] = %q, want %q", gopts["dir"], env.downloadDir.Raw())
	}
	if _, leaked := gopts["rpc-secret"]; leaked {
		t.Fatalf("getGlobalOption leaked rpc-secret key: %+v", gopts)
	}

	rawStat := unwrapMulticallItem[map[string]jsontext.Value](t, items[2])
	assertWireStringIntFields(t, rawStat, []string{
		"downloadSpeed", "uploadSpeed", "numActive", "numWaiting", "numStopped", "numStoppedTotal",
	})

	wantNotifs := []string{
		"aria2.onBtDownloadComplete",
		"aria2.onDownloadComplete",
		"aria2.onDownloadError",
		"aria2.onDownloadPause",
		"aria2.onDownloadStart",
		"aria2.onDownloadStop",
	}
	notifs := callRPC[[]string](env, "ariang-list-notifs", "system.listNotifications")
	if !slices.Equal(notifs, wantNotifs) {
		t.Fatalf("system.listNotifications = %v, want %v", notifs, wantNotifs)
	}
}

func TestAriaNg_DashboardPollingAndVirtualBitfield(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	const threeMiB = 3 << 20
	completedPayload := makeDeterministicPayload(0x11, threeMiB)
	pausedPayload := makeDeterministicPayload(0x22, threeMiB)
	activePayload := makeDeterministicPayload(0x33, threeMiB)

	doneURL := env.fileSrv.addStatic("/ariang/complete-3m.bin", completedPayload, "")
	pausedURL, pausedGate := env.fileSrv.addGated("/ariang/paused-3m.bin", pausedPayload, (1<<20)+(512<<10))
	activeURL, activeGate := env.fileSrv.addGated("/ariang/active-3m.bin", activePayload, 64<<10)

	doneGID := callRPC[string](env, "a1", "aria2.addUri", []string{doneURL}, map[string]any{"out": "complete-3m.bin"})
	env.waitStatus(doneGID, "complete", testPollTimeout)

	pausedGID := callRPC[string](env, "a2", "aria2.addUri", []string{pausedURL}, map[string]any{
		"out":                       "paused-3m.bin",
		"split":                     "1",
		"max-connection-per-server": "1",
	})
	pausedGate.waitPrefix(t, testPollTimeout)
	env.waitCompletedAtLeast(pausedGID, 1<<20, testPollTimeout)
	if got := callRPC[string](env, "p1", "aria2.pause", pausedGID); got != pausedGID {
		t.Fatalf("aria2.pause returned %q, want %q", got, pausedGID)
	}
	env.waitStatus(pausedGID, "paused", testPollTimeout)

	activeGID := callRPC[string](env, "a3", "aria2.addUri", []string{activeURL}, map[string]any{
		"out":                       "active-3m.bin",
		"split":                     "1",
		"max-connection-per-server": "1",
	})
	activeGate.waitPrefix(t, testPollTimeout)
	env.waitStatus(activeGID, "active", testPollTimeout)

	pollKeys := []string{
		"gid", "status", "totalLength", "completedLength",
		"downloadSpeed", "connections", "pieceLength", "numPieces", "bitfield",
	}
	pollReq := map[string]any{
		"jsonrpc": "2.0",
		"id":      "ariang-dashboard-poll",
		"method":  "system.multicall",
		"params": [][]map[string]any{{
			{"methodName": "aria2.getGlobalStat", "params": []any{env.tokenParam()}},
			{"methodName": "aria2.tellActive", "params": []any{env.tokenParam(), pollKeys}},
			{"methodName": "aria2.tellWaiting", "params": []any{env.tokenParam(), 0, 1000, pollKeys}},
			{"methodName": "aria2.tellStopped", "params": []any{env.tokenParam(), -1, 1000, pollKeys}},
		}},
	}
	code, _, raw := env.postJSON(pollReq)
	if code != http.StatusOK {
		t.Fatalf("dashboard poll HTTP %d: %s", code, string(raw))
	}
	var envResp rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &envResp); err != nil || envResp.Error != nil {
		t.Fatalf("dashboard poll decode err=%v rpcErr=%+v", err, envResp.Error)
	}
	var items []jsontext.Value
	if err := jsonv2.Unmarshal(envResp.Result, &items); err != nil || len(items) != 4 {
		t.Fatalf("dashboard poll expected 4 items, got len=%d err=%v", len(items), err)
	}

	assertAriaNgDashboardResults(t, items, pollKeys, activeGID, pausedGID, doneGID)
	assertAriaNgVirtualBitfields(t, env, doneGID, pausedGID)

	activeGate.release()
	pausedGate.release()
	env.waitStatus(activeGID, "complete", testPollTimeout)
}

func assertAriaNgDashboardResults(
	t *testing.T,
	items []jsontext.Value,
	pollKeys []string,
	activeGID, pausedGID, doneGID string,
) {
	t.Helper()
	stat := unwrapMulticallItem[aria2rpc.GlobalStatDTO](t, items[0])
	if stat.NumActive != "1" || stat.NumWaiting != "1" || stat.NumStopped != "1" {
		t.Fatalf("unexpected dashboard global stat: %+v", stat)
	}

	activeList := unwrapMulticallItem[[]map[string]jsontext.Value](t, items[1])
	waitingList := unwrapMulticallItem[[]map[string]jsontext.Value](t, items[2])
	stoppedList := unwrapMulticallItem[[]map[string]jsontext.Value](t, items[3])

	if len(activeList) != 1 || decodeJSONString(t, activeList[0]["gid"]) != activeGID {
		t.Fatalf("tellActive mismatch: %s", string(items[1]))
	}
	if len(waitingList) != 1 || decodeJSONString(t, waitingList[0]["gid"]) != pausedGID {
		t.Fatalf("tellWaiting mismatch: %s", string(items[2]))
	}
	if len(stoppedList) != 1 || decodeJSONString(t, stoppedList[0]["gid"]) != doneGID {
		t.Fatalf("tellStopped mismatch: %s", string(items[3]))
	}

	numKeys := []string{"totalLength", "completedLength", "downloadSpeed", "connections", "pieceLength", "numPieces"}
	for _, list := range [][]map[string]jsontext.Value{activeList, waitingList, stoppedList} {
		for _, item := range list {
			assertProjectedKeysOnly(t, item, pollKeys)
			assertWireStringIntFields(t, item, numKeys)
		}
	}
}

func assertAriaNgVirtualBitfields(t *testing.T, env *conformanceEnv, doneGID, pausedGID string) {
	t.Helper()
	doneDetail := callRPC[map[string]jsontext.Value](env, "det-done", "aria2.tellStatus", doneGID)
	if decodeJSONString(t, doneDetail["pieceLength"]) != "1048576" ||
		decodeJSONString(t, doneDetail["numPieces"]) != "3" ||
		decodeJSONString(t, doneDetail["bitfield"]) != "e0" {
		t.Fatalf("completed 3 MiB virtual bitfield mismatch: %v", doneDetail)
	}
	assertValidBitfieldWire(t, doneDetail)

	pausedDetail := callRPC[map[string]jsontext.Value](env, "det-paused", "aria2.tellStatus", pausedGID)
	assertValidBitfieldWire(t, pausedDetail)
	pausedBF := decodeJSONString(t, pausedDetail["bitfield"])
	if decodeJSONString(t, pausedDetail["pieceLength"]) != "1048576" ||
		decodeJSONString(t, pausedDetail["numPieces"]) != "3" ||
		pausedBF != "80" {
		t.Fatalf("paused 3 MiB (>=1.5 MiB flushed) bitfield mismatch: bf=%q pieceLen=%s numPieces=%s completed=%s",
			pausedBF, string(pausedDetail["pieceLength"]), string(pausedDetail["numPieces"]), string(pausedDetail["completedLength"]))
	}
}

func TestAriaNg_FullTaskLifecycleAndLegacyOptions(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	payload1 := makeDeterministicPayload(0x44, 256<<10)
	payload2 := makeDeterministicPayload(0x55, 128<<10)
	url1, gate1 := env.fileSrv.addGated("/ariang/lifecycle1.bin", payload1, 64<<10)
	url2, gate2 := env.fileSrv.addGated("/ariang/lifecycle2.bin", payload2, 32<<10)

	gid1 := callRPC[string](env, "lc-add1", "aria2.addUri", []string{url1}, map[string]any{
		"out":                       "lifecycle1.bin",
		"split":                     "4",
		"max-connection-per-server": "4",
		"header":                    []string{"X-AriaNg-Client: 1.3.7"},
		"max-download-limit":        "1M",
	})
	gate1.waitPrefix(t, testPollTimeout)

	if got := callRPC[string](env, "lc-pause", "aria2.pause", gid1); got != gid1 {
		t.Fatalf("pause returned %q, want %q", got, gid1)
	}
	env.waitStatus(gid1, "paused", testPollTimeout)

	assertAriaNgOptionsAndInspection(t, env, gid1, url1)

	gate1.release()
	if got := callRPC[string](env, "lc-unpause", "aria2.unpause", gid1); got != gid1 {
		t.Fatalf("unpause returned %q, want %q", got, gid1)
	}
	env.waitStatus(gid1, "complete", testPollTimeout)

	_, gotHash := env.readDownloadedFile("lifecycle1.bin")
	if gotHash != sha256Hex(payload1) {
		t.Fatalf("lifecycle1.bin SHA-256 = %s, want %s", gotHash, sha256Hex(payload1))
	}

	gid2 := callRPC[string](env, "lc-add2", "aria2.addUri", []string{url2}, map[string]any{"out": "lifecycle2.bin"})
	gate2.waitPrefix(t, testPollTimeout)
	if got := callRPC[string](env, "lc-rem", "aria2.remove", gid2); got != gid2 {
		t.Fatalf("remove returned %q, want %q", got, gid2)
	}
	env.waitStatus(gid2, "removed", testPollTimeout)

	if ok := callRPC[string](env, "lc-remres", "aria2.removeDownloadResult", gid2); ok != "OK" {
		t.Fatalf("removeDownloadResult = %q, want OK", ok)
	}
	stopped := callRPC[[]map[string]any](env, "lc-stopped1", "aria2.tellStopped", 0, 10)
	if len(stopped) != 1 || stopped[0]["gid"] != gid1 {
		t.Fatalf("tellStopped after removeDownloadResult = %+v, want only %s", stopped, gid1)
	}

	if ok := callRPC[string](env, "lc-purge", "aria2.purgeDownloadResult"); ok != "OK" {
		t.Fatalf("purgeDownloadResult = %q, want OK", ok)
	}
	stoppedAfter := callRPC[[]map[string]any](env, "lc-stopped2", "aria2.tellStopped", 0, 10)
	if len(stoppedAfter) != 0 {
		t.Fatalf("tellStopped after purgeDownloadResult = %+v, want empty", stoppedAfter)
	}
}

func assertAriaNgOptionsAndInspection(t *testing.T, env *conformanceEnv, gid, srcURL string) {
	t.Helper()
	files := callRPC[[]aria2rpc.FileDTO](env, "lc-files", "aria2.getFiles", gid)
	if len(files) != 1 || files[0].Index != "1" || files[0].Selected != "true" || !strings.HasSuffix(files[0].Path, "lifecycle1.bin") {
		t.Fatalf("unexpected getFiles: %+v", files)
	}
	uris := callRPC[[]aria2rpc.URIDTO](env, "lc-uris", "aria2.getUris", gid)
	if len(uris) != 1 || uris[0].URI != srcURL || uris[0].Status != "waiting" {
		t.Fatalf("unexpected getUris while paused: %+v", uris)
	}

	topts := callRPC[map[string]string](env, "lc-getopt", "aria2.getOption", gid)
	if topts["split"] != "4" || topts["max-connection-per-server"] != "4" || topts["max-download-limit"] != "1048576" {
		t.Fatalf("getOption mismatch: %+v", topts)
	}
	if ok := callRPC[string](env, "lc-chgopt", "aria2.changeOption", gid, map[string]any{"max-download-limit": "0"}); ok != "OK" {
		t.Fatalf("changeOption = %q, want OK", ok)
	}
	toptsAfter := callRPC[map[string]string](env, "lc-getopt2", "aria2.getOption", gid)
	if toptsAfter["max-download-limit"] != "0" {
		t.Fatalf("changeOption(0) did not persist unlimited rate: %+v", toptsAfter)
	}

	if ok := callRPC[string](env, "lc-chgglob", "aria2.changeGlobalOption", map[string]any{
		"enable-mmap":                "false",
		"file-allocation":            "prealloc",
		"max-overall-download-limit": "2M",
	}); ok != "OK" {
		t.Fatalf("changeGlobalOption = %q, want OK", ok)
	}
	gopts := callRPC[map[string]string](env, "lc-getglob", "aria2.getGlobalOption")
	if gopts["max-overall-download-limit"] != "2097152" {
		t.Fatalf("getGlobalOption[max-overall-download-limit] = %q, want 2097152", gopts["max-overall-download-limit"])
	}
	if _, persisted := gopts["enable-mmap"]; persisted {
		t.Fatalf("harmless AriaNg UI key enable-mmap must not persist in getGlobalOption: %+v", gopts)
	}
	if _, persisted := gopts["file-allocation"]; persisted {
		t.Fatalf("harmless AriaNg UI key file-allocation must not persist in getGlobalOption: %+v", gopts)
	}
	if errObj := callRPCExpectError(env, "lc-unknown-opt", "aria2.changeGlobalOption", map[string]any{
		"unknown-nonexistent-option": "1",
	}); errObj.Code != aria2rpc.CodeAria2InvalidOption {
		t.Fatalf("unknown global option error = %+v, want code %d", errObj, aria2rpc.CodeAria2InvalidOption)
	}
}

func TestAriaNg_MulticallPartialFailureIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	reqBody := map[string]any{
		"jsonrpc": "2.0",
		"id":      "ariang-partial-fail",
		"method":  "system.multicall",
		"params": [][]map[string]any{{
			{"methodName": "aria2.getVersion", "params": []any{env.tokenParam()}},
			{"methodName": "aria2.tellStatus", "params": []any{env.tokenParam(), "deadbeefdeadbeef"}},
			{"methodName": "aria2.getGlobalStat", "params": []any{env.tokenParam()}},
		}},
	}
	code, _, raw := env.postJSON(reqBody)
	if code != http.StatusOK {
		t.Fatalf("multicall partial fail HTTP %d: %s", code, string(raw))
	}
	var envResp rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &envResp); err != nil || envResp.Error != nil {
		t.Fatalf("multicall partial fail envelope err=%v rpcErr=%+v", err, envResp.Error)
	}
	var items []jsontext.Value
	if err := jsonv2.Unmarshal(envResp.Result, &items); err != nil || len(items) != 3 {
		t.Fatalf("expected 3 items, got len=%d err=%v raw=%s", len(items), err, string(envResp.Result))
	}

	ver := unwrapMulticallItem[aria2rpc.VersionDTO](t, items[0])
	if ver.Version != testBuildVersion {
		t.Fatalf("item[0] version = %q, want %q", ver.Version, testBuildVersion)
	}
	if items[1].Kind() != '{' {
		t.Fatalf("item[1] error must be JSON object (NOT array-wrapped), got %s", string(items[1]))
	}
	var itemErr rpcErrObj
	if err := jsonv2.Unmarshal(items[1], &itemErr); err != nil {
		t.Fatalf("unmarshal item[1] error: %v", err)
	}
	if itemErr.Code != aria2rpc.CodeAria2NotFound || itemErr.Message == "" {
		t.Fatalf("item[1] error = %+v, want code=%d with non-empty message", itemErr, aria2rpc.CodeAria2NotFound)
	}

	stat := unwrapMulticallItem[aria2rpc.GlobalStatDTO](t, items[2])
	if stat.NumActive != "0" || stat.NumWaiting != "0" || stat.NumStopped != "0" {
		t.Fatalf("item[2] sibling stat aborted or corrupted: %+v", stat)
	}
}

func assertProjectedKeysOnly(t *testing.T, obj map[string]jsontext.Value, allowed []string) {
	t.Helper()
	for k := range obj {
		if !slices.Contains(allowed, k) {
			t.Errorf("projected status returned unrequested key %q (allowed=%v)", k, allowed)
		}
	}
}

func assertWireStringIntFields(t *testing.T, obj map[string]jsontext.Value, fields []string) {
	t.Helper()
	for _, f := range fields {
		v, ok := obj[f]
		if !ok {
			t.Errorf("missing expected numeric-string field %q in %v", f, obj)
			continue
		}
		if v.Kind() != '"' {
			t.Errorf("field %q must be JSON string, got token kind %q (%s)", f, v.Kind(), string(v))
			continue
		}
		s := decodeJSONString(t, v)
		if _, err := strconv.ParseInt(s, 10, 64); err != nil {
			t.Errorf("field %q = %q is not a decimal integer string: %v", f, s, err)
		}
	}
}

func assertValidBitfieldWire(t *testing.T, detail map[string]jsontext.Value) {
	t.Helper()
	bfRaw, ok := detail["bitfield"]
	if !ok {
		t.Fatalf("expected bitfield field in tellStatus detail: %v", detail)
	}
	bf := decodeJSONString(t, bfRaw)
	if bf == "" || len(bf)%2 != 0 {
		t.Fatalf("invalid hex bitfield length: %q", bf)
	}
	for i := range len(bf) {
		c := bf[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			t.Fatalf("bitfield %q contains non-lowercase-hex char %q", bf, c)
		}
	}
	numPieces, err := strconv.Atoi(decodeJSONString(t, detail["numPieces"]))
	if err != nil || numPieces <= 0 || numPieces > 4096 {
		t.Fatalf("numPieces = %q out of valid range [1, 4096]", string(detail["numPieces"]))
	}
	wantHexLen := ((numPieces + 7) / 8) * 2
	if len(bf) != wantHexLen {
		t.Fatalf("bitfield hex length = %d, want %d for numPieces=%d", len(bf), wantHexLen, numPieces)
	}
}

func decodeJSONString(t *testing.T, raw jsontext.Value) string {
	t.Helper()
	if raw.Kind() != '"' {
		t.Fatalf("expected JSON string token, got %q (%s)", raw.Kind(), string(raw))
	}
	var s string
	if err := jsonv2.Unmarshal(raw, &s); err != nil {
		t.Fatalf("unmarshal JSON string %s: %v", string(raw), err)
	}
	return s
}
