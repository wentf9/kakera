package conformance

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/entry/cli"
	"go.uber.org/goleak"
)

func TestV2_NativeRESTAPIAndSSEAndMetrics(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newV2ConformanceEnv(t, v2EnvOptions{
		secret:            testRPCSecret,
		enablePprof:       false,
		initialProxyRules: mustBuildInitialProxyRules(t),
	})
	defer env.close()

	verifyV2AuthAndPprofDisabled(t, env)
	alphaID := verifyV2SSEAndTaskFilter(t, env)
	verifyV2DetailChunksPeersAndClient(t, env, alphaID, 128<<10)
	verifyV2HotSwapURLAndHeaders(t, env)
	verifyV2PrometheusMetrics(t, env)
	verifyV2ProxyRulesLiveUpdateAndRedaction(t, env)
	verifyAria2RPCBackwardCompatCoexistence(t, env)
}

func verifyV2AuthAndPprofDisabled(t *testing.T, env *v2ConformanceEnv) {
	t.Helper()
	code, _, body := env.apiRequest(http.MethodGet, "/kakera/api/v1/health", nil, "")
	if code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/health without auth = %d (%s), want 200", code, string(body))
	}
	health := mustDecodeJSONInto[api.StatusResponse](t, body)
	if health.Status != "ok" {
		t.Fatalf("health status = %q, want ok", health.Status)
	}

	for _, path := range []string{"/kakera/api/v1/tasks", "/kakera/api/v1/events", "/metrics", "/kakera/api/v1/config"} {
		if c, _, b := env.apiRequest(http.MethodGet, path, nil, ""); c != http.StatusUnauthorized {
			t.Fatalf("unauthed GET %s = %d (%s), want 401", path, c, string(b))
		}
		if c, _, b := env.apiRequest(http.MethodGet, path, nil, "wrong-bearer-token"); c != http.StatusUnauthorized {
			t.Fatalf("wrong-token GET %s = %d (%s), want 401", path, c, string(b))
		}
	}

	// Bearer-only enforcement: legacy X-Kakera-Token header must be rejected with 401.
	xTokReq, err := http.NewRequestWithContext(context.Background(), http.MethodGet, env.httpSrv.URL+"/kakera/api/v1/tasks", nil)
	if err != nil {
		t.Fatalf("NewRequest(X-Kakera-Token): %v", err)
	}
	xTokReq.Header.Set("X-Kakera-Token", env.secret)
	xTokResp, err := env.httpClient.Do(xTokReq)
	if err != nil {
		t.Fatalf("GET /kakera/api/v1/tasks with X-Kakera-Token: %v", err)
	}
	_ = xTokResp.Body.Close()
	if xTokResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("X-Kakera-Token GET /kakera/api/v1/tasks = %d, want 401", xTokResp.StatusCode)
	}

	// Removed legacy routes must return 404.
	for _, removedPath := range []string{"/kakera/api/v2/health", "/kakera/api/v2/tasks", "/kakera/api/v1/options", "/kakera/api/v1/proxy/rules"} {
		if c, _, b := env.apiRequest(http.MethodGet, removedPath, nil, env.secret); c != http.StatusNotFound {
			t.Fatalf("removed route GET %s = %d (%s), want 404", removedPath, c, string(b))
		}
	}

	for _, pprofPath := range []string{"/debug/pprof/", "/debug/pprof/cmdline"} {
		if c, _, b := env.apiRequest(http.MethodGet, pprofPath, nil, env.secret); c != http.StatusNotFound {
			t.Fatalf("disabled GET %s = %d (%s), want 404", pprofPath, c, string(b))
		}
	}
}

func verifyV2SSEAndTaskFilter(t *testing.T, env *v2ConformanceEnv) string {
	t.Helper()
	sse := openV2SSEClient(t, env, env.secret)
	defer sse.close()

	alphaPayload := makeDeterministicPayload(0xa1, 128<<10)
	alphaURL := env.fileSrv.addStatic("/v2/alpha-target.bin", alphaPayload, "")
	code, _, raw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", api.AddTaskRequest{
		URIs:    []string{alphaURL},
		Options: option.TaskOptions{Out: algebraic.Some("v2-alpha-target.bin")},
	}, env.secret)
	if code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks(alpha) = %d: %s", code, string(raw))
	}
	alphaTask := mustDecodeJSONInto[api.TaskDTO](t, raw)
	if alphaTask.ID == "" || alphaTask.Protocol != "http" {
		t.Fatalf("unexpected alpha TaskDTO: %+v", alphaTask)
	}

	sse.waitForTypes(testPollTimeout, alphaTask.ID, []string{
		"task_added",
		"task_state_changed",
		"task_completed",
	})
	env.waitV2TaskState(alphaTask.ID, "completed", testPollTimeout)
	if _, h := env.readDownloadedFile("v2-alpha-target.bin"); h != sha256Hex(alphaPayload) {
		t.Fatalf("v2-alpha-target.bin SHA-256 = %s, want %s", h, sha256Hex(alphaPayload))
	}

	betaPayload := makeDeterministicPayload(0xa2, 64<<10)
	betaURL := env.fileSrv.addStatic("/v2/beta-other.bin", betaPayload, "")
	code, _, raw = env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", api.AddTaskRequest{
		URIs:    []string{betaURL},
		Options: option.TaskOptions{Out: algebraic.Some("v2-beta-other.bin")},
	}, env.secret)
	if code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks(beta) = %d: %s", code, string(raw))
	}
	betaTask := mustDecodeJSONInto[api.TaskDTO](t, raw)
	env.waitV2TaskState(betaTask.ID, "completed", testPollTimeout)

	pausedPayload := makeDeterministicPayload(0xa3, 256<<10)
	pausedURL, pausedGate := env.fileSrv.addGated("/v2/alpha-paused.bin", pausedPayload, 32<<10)
	code, _, raw = env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", api.AddTaskRequest{
		URIs: []string{pausedURL},
		Options: option.TaskOptions{
			Out:                    algebraic.Some("v2-alpha-paused.bin"),
			Split:                  algebraic.Some(1),
			MaxConnectionPerServer: algebraic.Some(1),
		},
	}, env.secret)
	if code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks(paused) = %d: %s", code, string(raw))
	}
	pausedTask := mustDecodeJSONInto[api.TaskDTO](t, raw)
	pausedGate.waitPrefix(t, testPollTimeout)
	if c, _, b := env.apiRequest(http.MethodPost, "/kakera/api/v1/tasks/"+pausedTask.ID+"/pause", nil, env.secret); c != http.StatusOK {
		t.Fatalf("POST pause = %d: %s", c, string(b))
	}
	env.waitV2TaskState(pausedTask.ID, "paused", testPollTimeout)

	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?q=v2-alpha&protocol=http&state=completed", 1, alphaTask.ID)
	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?q=v2-alpha&protocol=http&state=paused", 1, pausedTask.ID)
	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?q=v2-alpha&protocol=bt&state=completed", 0, "")

	pausedGate.release()
	if c, _, b := env.apiRequest(http.MethodDelete, "/kakera/api/v1/tasks/"+pausedTask.ID+"?force=true", nil, env.secret); c != http.StatusOK {
		t.Fatalf("DELETE paused task = %d: %s", c, string(b))
	}
	env.waitV2TaskState(pausedTask.ID, "removed", testPollTimeout)
	return alphaTask.ID
}

func verifyV2DetailChunksPeersAndClient(t *testing.T, env *v2ConformanceEnv, completedID string, wantLen int64) {
	t.Helper()
	verifyV2DetailChunksAndPeersHTTP(t, env, completedID, wantLen)
	verifyV2DetailAPIClientRoundTrip(t, env, completedID, wantLen)
}

func verifyV2DetailChunksAndPeersHTTP(t *testing.T, env *v2ConformanceEnv, completedID string, wantLen int64) {
	t.Helper()

	verCode, _, verRaw := env.apiRequest(http.MethodGet, "/kakera/api/v1/version", nil, env.secret)
	if verCode != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/version = %d: %s", verCode, string(verRaw))
	}
	ver := mustDecodeJSONInto[api.VersionResponse](t, verRaw)
	for _, feat := range []string{"peers", "bitfield"} {
		if !slices.Contains(ver.Features, feat) {
			t.Fatalf("GET /kakera/api/v1/version features %v missing %q", ver.Features, feat)
		}
	}

	if c, _, b := env.apiRequest(http.MethodGet, "/kakera/api/v1/tasks/"+completedID+"/peers", nil, ""); c != http.StatusUnauthorized {
		t.Fatalf("unauthed GET /peers = %d (%s), want 401", c, string(b))
	}
	if c, _, b := env.apiRequest(http.MethodGet, "/kakera/api/v1/tasks/not-a-id/peers", nil, env.secret); c != http.StatusBadRequest {
		t.Fatalf("invalid task id GET /peers = %d (%s), want 400", c, string(b))
	}
	if c, _, b := env.apiRequest(http.MethodGet, "/kakera/api/v1/tasks/ffffffffffffffff/peers", nil, env.secret); c != http.StatusBadRequest {
		t.Fatalf("high-bit task id GET /peers = %d (%s), want 400", c, string(b))
	}
	if c, _, b := env.apiRequest(http.MethodGet, "/kakera/api/v1/tasks/7fffffffffffffff/peers", nil, env.secret); c != http.StatusNotFound {
		t.Fatalf("missing valid task id GET /peers = %d (%s), want 404", c, string(b))
	}

	detCode, _, detRaw := env.apiRequest(http.MethodGet, "/kakera/api/v1/tasks/"+completedID, nil, env.secret)
	if detCode != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/tasks/%s = %d: %s", completedID, detCode, string(detRaw))
	}
	det := mustDecodeJSONInto[api.TaskDTO](t, detRaw)
	if det.Progress.Bitfield != "80" || det.Progress.PieceLength != 1<<20 || det.Progress.NumPieces != 1 {
		t.Fatalf("detail bitfield geometry = (%q, %d, %d), want (\"80\", %d, 1)", det.Progress.Bitfield, det.Progress.PieceLength, det.Progress.NumPieces, 1<<20)
	}
	if len(det.Progress.Segments) != 1 || det.Progress.Segments[0] != (api.TaskSegmentDTO{Start: 0, End: wantLen}) {
		t.Fatalf("detail segments = %+v, want [{0 %d}]", det.Progress.Segments, wantLen)
	}

	listCode, _, listRaw := env.apiRequest(http.MethodGet, "/kakera/api/v1/tasks?state=completed,error,removed", nil, env.secret)
	if listCode != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/tasks(stopped tab) = %d: %s", listCode, string(listRaw))
	}
	for _, omitted := range []string{`"bitfield"`, `"piece_length"`, `"num_pieces"`, `"segments"`} {
		if strings.Contains(string(listRaw), omitted) {
			t.Fatalf("GET /kakera/api/v1/tasks list must omit %s: %s", omitted, string(listRaw))
		}
	}

	peersCode, _, peersRaw := env.apiRequest(http.MethodGet, "/kakera/api/v1/tasks/"+completedID+"/peers", nil, env.secret)
	if peersCode != http.StatusOK || !strings.Contains(string(peersRaw), `"peers":[]`) {
		t.Fatalf("GET /peers = (%d, %s), want 200 with empty JSON array", peersCode, string(peersRaw))
	}
}

func verifyV2DetailAPIClientRoundTrip(t *testing.T, env *v2ConformanceEnv, completedID string, wantLen int64) {
	t.Helper()

	client, err := cli.NewAPIClient(cli.APIClientConfig{
		BaseURL:    env.httpSrv.URL,
		Token:      env.secret,
		HTTPClient: env.httpClient,
	})
	if err != nil {
		t.Fatalf("cli.NewAPIClient: %v", err)
	}
	defer client.Close()

	cliTask, err := client.GetTask(context.Background(), completedID)
	if err != nil {
		t.Fatalf("APIClient.GetTask: %v", err)
	}
	if cliTask.Progress.Bitfield != "80" || cliTask.Progress.PieceLength != 1<<20 || cliTask.Progress.NumPieces != 1 ||
		len(cliTask.Progress.Segments) != 1 || cliTask.Progress.Segments[0] != (cli.TaskSegmentDTO{Start: 0, End: wantLen}) {
		t.Fatalf("APIClient.GetTask detail mismatch: %+v", cliTask)
	}
	cliPeers, err := client.GetTaskPeers(context.Background(), completedID)
	if err != nil {
		t.Fatalf("APIClient.GetTaskPeers: %v", err)
	}
	if cliPeers.TaskID != completedID || cliPeers.Peers == nil || len(cliPeers.Peers) != 0 {
		t.Fatalf("APIClient.GetTaskPeers = %+v, want empty non-nil peers", cliPeers)
	}
	stoppedList, err := client.ListTasks(context.Background(), cli.ListTasksFilter{
		State: "completed,error,removed",
		Limit: 50,
	})
	if err != nil {
		t.Fatalf("APIClient.ListTasks(stopped): %v", err)
	}
	if stoppedList.Total != 3 || len(stoppedList.Items) != 3 {
		t.Fatalf("APIClient.ListTasks(stopped) = (total=%d, items=%d), want 3", stoppedList.Total, len(stoppedList.Items))
	}
}

func assertFilteredTaskList(t *testing.T, env *v2ConformanceEnv, path string, wantTotal int, wantID string) {
	t.Helper()
	code, _, raw := env.apiRequest(http.MethodGet, path, nil, env.secret)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, code, string(raw))
	}
	list := mustDecodeJSONInto[api.TaskListResponse](t, raw)
	if list.Total != wantTotal || len(list.Items) != wantTotal {
		t.Fatalf("GET %s = (total=%d, items=%d), want %d (raw=%s)", path, list.Total, len(list.Items), wantTotal, string(raw))
	}
	if wantID != "" && list.Items[0].ID != wantID {
		t.Fatalf("GET %s item[0].ID = %q, want %q", path, list.Items[0].ID, wantID)
	}
}

func verifyV2HotSwapURLAndHeaders(t *testing.T, env *v2ConformanceEnv) {
	t.Helper()
	const (
		headerName  = "X-HotSwap-Auth"
		headerValue = "fresh-v2-hotswap-token"
		freshPath   = "/v2/hotswap-fresh.bin"
	)
	swapPayload := makeDeterministicPayload(0xa7, 256<<10)
	stalledURL, stalledGate := env.fileSrv.addGated("/v2/hotswap-stalled.bin", swapPayload, 64<<10)
	freshSrv := newAuthSwapServerFixture(freshPath, headerName, headerValue, swapPayload)
	defer freshSrv.close()
	freshURL := freshSrv.url(freshPath)

	code, _, raw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", api.AddTaskRequest{
		URIs: []string{stalledURL},
		Options: option.TaskOptions{
			Out:                    algebraic.Some("v2-hotswap.bin"),
			Split:                  algebraic.Some(1),
			MaxConnectionPerServer: algebraic.Some(1),
		},
	}, env.secret)
	if code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks(hotswap) = %d: %s", code, string(raw))
	}
	created := mustDecodeJSONInto[api.TaskDTO](t, raw)
	stalledGate.waitPrefix(t, testPollTimeout)
	env.waitV2TaskState(created.ID, "active", testPollTimeout)

	hsCode, _, hsRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks/"+created.ID+"/hotswap", api.HotSwapRequest{
		URIs:   []string{freshURL},
		Header: slicePtr([]string{headerName + ": " + headerValue}),
	}, env.secret)
	if hsCode != http.StatusOK {
		t.Fatalf("POST /kakera/api/v1/tasks/%s/hotswap = %d: %s", created.ID, hsCode, string(hsRaw))
	}
	swapped := mustDecodeJSONInto[api.TaskDTO](t, hsRaw)
	if !slices.Equal(swapped.URIs, []string{freshURL}) {
		t.Fatalf("hotswap returned URIs = %v, want [%s]", swapped.URIs, freshURL)
	}

	env.waitV2TaskState(created.ID, "completed", testPollTimeout)
	stalledGate.release()

	if freshSrv.authedHits.Load() < 1 || freshSrv.unauthHits.Load() != 0 {
		t.Fatalf("fresh hotswap server hits: authed=%d unauth=%d, want >=1 and 0",
			freshSrv.authedHits.Load(), freshSrv.unauthHits.Load())
	}
	if _, h := env.readDownloadedFile("v2-hotswap.bin"); h != sha256Hex(swapPayload) {
		t.Fatalf("v2-hotswap.bin SHA-256 = %s, want %s", h, sha256Hex(swapPayload))
	}
}

func verifyV2PrometheusMetrics(t *testing.T, env *v2ConformanceEnv) {
	t.Helper()
	code, hdr, raw := env.apiRequest(http.MethodGet, "/metrics", nil, env.secret)
	if code != http.StatusOK {
		t.Fatalf("GET /metrics = %d: %s", code, string(raw))
	}
	ct := hdr.Get("Content-Type")
	if !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Fatalf("GET /metrics Content-Type = %q, want Prometheus v0.0.4 text/plain", ct)
	}
	body := string(raw)
	requiredSubstrings := []string{
		"# TYPE kakera_download_speed_bytes_per_second gauge",
		"kakera_download_speed_bytes_per_second ",
		"# TYPE kakera_tasks_by_state gauge",
		`kakera_tasks_by_state{state="completed"} 3`,
		"# TYPE kakera_disk_write_latency_seconds histogram",
		`kakera_disk_write_latency_seconds_bucket{le="+Inf"} `,
		"kakera_disk_write_latency_seconds_bucket{le=",
		"# TYPE kakera_disk_buffer_in_flight_bytes gauge",
		"kakera_disk_buffer_in_flight_bytes ",
		"kakera_disk_writes_total ",
		"kakera_disk_bytes_written_total ",
	}
	for _, want := range requiredSubstrings {
		if !strings.Contains(body, want) {
			t.Errorf("GET /metrics missing %q\nbody:\n%s", want, body)
		}
	}
	if writes := parsePrometheusMetricInt(t, body, "kakera_disk_writes_total"); writes <= 0 {
		t.Fatalf("kakera_disk_writes_total = %d, want > 0 after completed downloads", writes)
	}
	if written := parsePrometheusMetricInt(t, body, "kakera_disk_bytes_written_total"); written <= 0 {
		t.Fatalf("kakera_disk_bytes_written_total = %d, want > 0 after completed downloads", written)
	}
}

func parsePrometheusMetricInt(t *testing.T, body, name string) int64 {
	t.Helper()
	prefix := name + " "
	for line := range strings.SplitSeq(body, "\n") {
		if valStr, ok := strings.CutPrefix(line, prefix); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(valStr), 10, 64)
			if err != nil {
				t.Fatalf("parse Prometheus metric %s value %q: %v", name, valStr, err)
			}
			return n
		}
	}
	t.Fatalf("Prometheus metric line %q not found", name)
	return 0
}

func verifyV2ProxyRulesLiveUpdateAndRedaction(t *testing.T, env *v2ConformanceEnv) {
	t.Helper()
	code, _, initRaw := env.apiRequest(http.MethodGet, "/kakera/api/v1/config", nil, env.secret)
	if code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/config(initial) = %d: %s", code, string(initRaw))
	}
	if strings.Contains(string(initRaw), "InitSecretPass42") {
		t.Fatalf("GET /kakera/api/v1/config leaked initial proxy password: %s", string(initRaw))
	}
	initSnap := mustDecodeJSONInto[api.RuntimeConfigSnapshotDTO](t, initRaw)
	if len(initSnap.Values.Proxy.Rules) != 2 || !strings.Contains(initSnap.Values.Proxy.Rules[1].ProxyURL, "[REDACTED]") {
		t.Fatalf("initial proxy rules unexpected: %+v", initSnap.Values.Proxy.Rules)
	}

	const (
		httpProxySecret  = "TopSecretHTTPProxyPass99"
		socksProxySecret = "TopSecretSocksProxyPass88"
	)
	updatedRules := []api.ProxyRuleDTO{
		{Kind: "cidr", Pattern: "127.0.0.0/8", Action: "direct"},
		{Kind: "domain_suffix", Pattern: "corp.internal", Action: "proxy", ProxyURL: "http://bob:" + httpProxySecret + "@127.0.0.1:7890"},
		{Kind: "keyword", Pattern: "mirror-gw", Action: "proxy", ProxyURL: "socks5://carol:" + socksProxySecret + "@127.0.0.1:1080"},
		{Kind: "default", Action: "direct"},
	}
	rulesJSON, err := jsonv2.Marshal(updatedRules)
	if err != nil {
		t.Fatalf("marshal updatedRules: %v", err)
	}
	patchCode, _, patchRaw := env.apiJSON(http.MethodPatch, "/kakera/api/v1/config", api.PatchConfigRequest{
		Patch: map[string]jsontext.Value{"proxy.rules": jsontext.Value(rulesJSON)},
	}, env.secret)
	if patchCode != http.StatusOK {
		t.Fatalf("PATCH /kakera/api/v1/config(proxy.rules) = %d: %s", patchCode, string(patchRaw))
	}
	if strings.Contains(string(patchRaw), httpProxySecret) || strings.Contains(string(patchRaw), socksProxySecret) {
		t.Fatalf("PATCH /kakera/api/v1/config leaked proxy secret: %s", string(patchRaw))
	}

	getCode, _, getRaw := env.apiRequest(http.MethodGet, "/kakera/api/v1/config", nil, env.secret)
	if getCode != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/config(updated) = %d: %s", getCode, string(getRaw))
	}
	if strings.Contains(string(getRaw), httpProxySecret) || strings.Contains(string(getRaw), socksProxySecret) {
		t.Fatalf("GET /kakera/api/v1/config leaked updated proxy secret: %s", string(getRaw))
	}
	gotSnap := mustDecodeJSONInto[api.RuntimeConfigSnapshotDTO](t, getRaw)
	gotRules := gotSnap.Values.Proxy.Rules
	if len(gotRules) != 4 {
		t.Fatalf("GET /kakera/api/v1/config proxy.rules len = %d, want 4 (%+v)", len(gotRules), gotRules)
	}
	if gotRules[1].Pattern != "corp.internal" || !strings.Contains(gotRules[1].ProxyURL, "[REDACTED]") {
		t.Fatalf("updated rule[1] unexpected: %+v", gotRules[1])
	}
	if gotRules[2].Pattern != "mirror-gw" || !strings.Contains(gotRules[2].ProxyURL, "[REDACTED]") {
		t.Fatalf("updated rule[2] unexpected: %+v", gotRules[2])
	}

	ctx := context.Background()
	corpTarget, err := env.drivers.ruleRouter.Route(ctx, "https://dl.corp.internal/release.tar.zst")
	if err != nil || corpTarget.Kind != ports.ProxyKindHTTP || corpTarget.Address != "127.0.0.1:7890" || corpTarget.Username != "bob" {
		t.Fatalf("live Route(corp.internal) = (%+v, %v), want HTTP 127.0.0.1:7890 user=bob", corpTarget, err)
	}
	gwTarget, err := env.drivers.ruleRouter.Route(ctx, "https://cdn.example.org/mirror-gw/asset.bin")
	if err != nil || gwTarget.Kind != ports.ProxyKindSOCKS5 || gwTarget.Address != "127.0.0.1:1080" || gwTarget.Username != "carol" {
		t.Fatalf("live Route(mirror-gw) = (%+v, %v), want SOCKS5 127.0.0.1:1080 user=carol", gwTarget, err)
	}
	localTarget, err := env.drivers.ruleRouter.Route(ctx, "http://127.0.0.1:18080/direct.bin")
	if err != nil || localTarget.Kind != ports.ProxyKindDirect {
		t.Fatalf("live Route(127.0.0.1) = (%+v, %v), want Direct", localTarget, err)
	}
}

func verifyAria2RPCBackwardCompatCoexistence(t *testing.T, env *v2ConformanceEnv) {
	t.Helper()
	if c, _, b := env.apiRequest(http.MethodGet, "/healthz", nil, ""); c != http.StatusOK || !strings.Contains(string(b), `"ok"`) {
		t.Fatalf("GET /healthz = (%d, %q), want 200 ok", c, string(b))
	}

	tokenParam := "token:" + env.secret
	connectReq := renderFixtureTemplate(t, "ariang_connect_multicall.req.json", map[string]string{
		"{{TOKEN}}": tokenParam,
	})
	code, _, connectRaw := env.rpcPostRaw(connectReq)
	if code != http.StatusOK {
		t.Fatalf("AriaNg connect multicall on V2 server HTTP %d: %s", code, string(connectRaw))
	}
	auditAria2WireJSON(t, "v2_coexist_ariang_connect", connectRaw)
	connectEnv := mustDecodeJSONInto[rpcEnvelope](t, connectRaw)
	if connectEnv.Error != nil {
		t.Fatalf("AriaNg connect multicall RPC error: %+v", connectEnv.Error)
	}
	var mcItems []jsontext.Value
	if err := jsonv2.Unmarshal(connectEnv.Result, &mcItems); err != nil || len(mcItems) != 3 {
		t.Fatalf("AriaNg multicall items len=%d err=%v", len(mcItems), err)
	}
	gopts := unwrapMulticallItem[map[string]string](t, mcItems[1])
	if gopts["bt-sequential"] != "false" {
		t.Fatalf("aria2.getGlobalOption[bt-sequential] = %q, want \"false\"", gopts["bt-sequential"])
	}

	batchReq := []map[string]any{
		{"jsonrpc": "2.0", "id": "m1", "method": "aria2.getGlobalStat", "params": []any{tokenParam}},
		{"jsonrpc": "2.0", "id": "m2", "method": "aria2.tellStopped", "params": []any{tokenParam, 0, 10}},
	}
	bCode, _, bRaw := env.rpcPostJSON(batchReq)
	if bCode != http.StatusOK {
		t.Fatalf("Motrix batch on V2 server HTTP %d: %s", bCode, string(bRaw))
	}
	auditAria2WireJSON(t, "v2_coexist_motrix_batch", bRaw)
	batchResp := mustDecodeJSONInto[[]rpcEnvelope](t, bRaw)
	if len(batchResp) != 2 || batchResp[0].Error != nil || batchResp[1].Error != nil {
		t.Fatalf("Motrix batch response unexpected: %+v", batchResp)
	}
	stat := mustDecodeJSONInto[aria2rpc.GlobalStatDTO](t, batchResp[0].Result)
	if stat.NumStopped != "4" {
		t.Fatalf("Motrix getGlobalStat.NumStopped = %q, want \"4\" (3 completed + 1 removed)", stat.NumStopped)
	}

	rpcPayload := makeDeterministicPayload(0xa9, 96<<10)
	rpcFileURL := env.fileSrv.addStatic("/v2/coexist-explorer.bin", rpcPayload, "")
	addCode, _, addRaw := env.rpcPostJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      "exp-add",
		"method":  "aria2.addUri",
		"params": []any{
			tokenParam,
			[]string{rpcFileURL},
			map[string]any{
				"out":    "v2-coexist-explorer.bin",
				"header": []string{"X-Explorer-Coexist: v2"},
			},
		},
	})
	if addCode != http.StatusOK {
		t.Fatalf("Aria2 Explorer addUri HTTP %d: %s", addCode, string(addRaw))
	}
	addEnv := mustDecodeJSONInto[rpcEnvelope](t, addRaw)
	if addEnv.Error != nil {
		t.Fatalf("Aria2 Explorer addUri RPC error: %+v", addEnv.Error)
	}
	rpcTaskID := mustDecodeJSONInto[string](t, addEnv.Result)
	v1View := env.waitV2TaskState(rpcTaskID, "completed", testPollTimeout)
	if v1View.Name != "v2-coexist-explorer.bin" || v1View.Protocol != "http" {
		t.Fatalf("Native API v1 view of Aria2 RPC task unexpected: %+v", v1View)
	}
	if _, h := env.readDownloadedFile("v2-coexist-explorer.bin"); h != sha256Hex(rpcPayload) {
		t.Fatalf("v2-coexist-explorer.bin SHA-256 = %s, want %s", h, sha256Hex(rpcPayload))
	}
}

func TestV2_HLSAES128EndToEndThroughNativeAPI(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		hlsAuthHeader = "X-HLS-Conformance"
		hlsAuthValue  = "v2-aes128-ok"
	)
	hlsSrv := newHLSAES128Fixture(t, hlsAuthHeader, hlsAuthValue)
	defer hlsSrv.close()

	env := newV2ConformanceEnv(t, v2EnvOptions{
		secret:    testRPCSecret,
		enableHLS: true,
	})
	defer env.close()

	code, _, raw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", api.AddTaskRequest{
		URIs: []string{hlsSrv.hlsPlusURL()},
		Options: option.TaskOptions{
			Out:    algebraic.Some("v2-hls-aes128.ts"),
			Header: algebraic.Some([]string{hlsAuthHeader + ": " + hlsAuthValue}),
			Split:  algebraic.Some(3),
		},
	}, env.secret)
	if code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks(hls+http) = %d: %s", code, string(raw))
	}
	created := mustDecodeJSONInto[api.TaskDTO](t, raw)
	if created.ID == "" || created.Protocol != "hls" {
		t.Fatalf("created HLS TaskDTO = %+v, want protocol=hls", created)
	}

	done := env.waitV2TaskState(created.ID, "completed", testPollTimeout)
	if done.Protocol != "hls" || done.Progress.TotalLength != int64(len(hlsSrv.expectedPayload)) || done.Progress.CompletedLength != done.Progress.TotalLength {
		t.Fatalf("completed HLS TaskDTO = %+v, want len=%d", done, len(hlsSrv.expectedPayload))
	}
	if hlsSrv.missingHeaderHits.Load() != 0 {
		t.Fatalf("HLS custom header missing on %d requests", hlsSrv.missingHeaderHits.Load())
	}
	if hlsSrv.key1Hits.Load() != 1 || hlsSrv.key2Hits.Load() != 1 {
		t.Fatalf("expected deduplicated key fetches (1, 1), got (%d, %d)", hlsSrv.key1Hits.Load(), hlsSrv.key2Hits.Load())
	}
	if _, h := env.readDownloadedFile("v2-hls-aes128.ts"); h != hlsSrv.expectedSHA256 {
		t.Fatalf("v2-hls-aes128.ts SHA-256 = %s, want %s", h, hlsSrv.expectedSHA256)
	}
	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?protocol=hls&state=completed", 1, created.ID)

	autoCode, _, autoRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", api.AddTaskRequest{
		URIs: []string{hlsSrv.srv.URL + "/hls/master.m3u8"},
		Options: option.TaskOptions{
			Out:    algebraic.Some("v2-hls-autoroute.ts"),
			Header: algebraic.Some([]string{hlsAuthHeader + ": " + hlsAuthValue}),
		},
	}, env.secret)
	if autoCode != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks(auto m3u8) = %d: %s", autoCode, string(autoRaw))
	}
	autoCreated := mustDecodeJSONInto[api.TaskDTO](t, autoRaw)
	if autoCreated.Protocol != "hls" {
		t.Fatalf("plain .m3u8 routed to protocol=%q, want hls", autoCreated.Protocol)
	}
	env.waitV2TaskState(autoCreated.ID, "completed", testPollTimeout)
	if _, h := env.readDownloadedFile("v2-hls-autoroute.ts"); h != hlsSrv.expectedSHA256 {
		t.Fatalf("v2-hls-autoroute.ts SHA-256 = %s, want %s", h, hlsSrv.expectedSHA256)
	}
}

func TestV2_ExtProtoS3AndWebDAVEndToEndThroughNativeAPI(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		davUser     = "dav-v2-user"
		davPass     = "dav-v2-secret-pass"
		s3AccessKey = "AKIAV2CONFORMANCE01"
		s3SecretKey = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYV2CONFORMANCE"
		s3Region    = "us-west-2"
	)

	webdavPayload := makeDeterministicPayload(0xf1, 192<<10)
	s3Payload := makeDeterministicPayload(0xf2, 256<<10)

	webdavSrv := newWebDAVLoopbackFixture(davUser, davPass, map[string][]byte{
		"/dav/report-v2.bin": webdavPayload,
	})
	defer webdavSrv.close()

	s3Srv := newS3SigV4LoopbackFixture(s3AccessKey, s3SecretKey, s3Region, map[string][]byte{
		"/v2-bucket/releases/artifact.bin": s3Payload,
	})
	defer s3Srv.close()

	env := newV2ConformanceEnv(t, v2EnvOptions{
		secret: testRPCSecret,
		webdav: &v2WebDAVSetup{
			username: davUser,
			password: davPass,
		},
		s3: &v2S3Setup{
			endpoint:     s3Srv.url(),
			region:       s3Region,
			accessKeyID:  s3AccessKey,
			secretKey:    s3SecretKey,
			usePathStyle: true,
		},
	})
	defer env.close()

	wdCode, _, wdRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", api.AddTaskRequest{
		URIs:    []string{"webdav://" + webdavSrv.hostPort() + "/dav/report-v2.bin"},
		Options: option.TaskOptions{Out: algebraic.Some("v2-webdav-report.bin")},
	}, env.secret)
	if wdCode != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks(webdav) = %d: %s", wdCode, string(wdRaw))
	}
	wdTask := mustDecodeJSONInto[api.TaskDTO](t, wdRaw)
	if wdTask.ID == "" || wdTask.Protocol != "webdav" {
		t.Fatalf("created WebDAV TaskDTO = %+v, want protocol=webdav", wdTask)
	}

	s3Code, _, s3Raw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", api.AddTaskRequest{
		URIs:    []string{"s3://v2-bucket/releases/artifact.bin"},
		Options: option.TaskOptions{Out: algebraic.Some("v2-s3-artifact.bin")},
	}, env.secret)
	if s3Code != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks(s3) = %d: %s", s3Code, string(s3Raw))
	}
	s3Task := mustDecodeJSONInto[api.TaskDTO](t, s3Raw)
	if s3Task.ID == "" || s3Task.Protocol != "s3" {
		t.Fatalf("created S3 TaskDTO = %+v, want protocol=s3", s3Task)
	}

	wdDone := env.waitV2TaskState(wdTask.ID, "completed", testPollTimeout)
	s3Done := env.waitV2TaskState(s3Task.ID, "completed", testPollTimeout)
	if wdDone.Progress.TotalLength != int64(len(webdavPayload)) || wdDone.Progress.CompletedLength != wdDone.Progress.TotalLength {
		t.Fatalf("completed WebDAV TaskDTO = %+v, want len=%d", wdDone, len(webdavPayload))
	}
	if s3Done.Progress.TotalLength != int64(len(s3Payload)) || s3Done.Progress.CompletedLength != s3Done.Progress.TotalLength {
		t.Fatalf("completed S3 TaskDTO = %+v, want len=%d", s3Done, len(s3Payload))
	}

	if webdavSrv.propfindHits.Load() < 1 || webdavSrv.getHits.Load() < 1 || webdavSrv.authFailHits.Load() != 0 {
		t.Fatalf("WebDAV server counters: propfind=%d get=%d authFail=%d",
			webdavSrv.propfindHits.Load(), webdavSrv.getHits.Load(), webdavSrv.authFailHits.Load())
	}
	if s3Srv.verifiedHits.Load() < 2 || s3Srv.rejectedHits.Load() != 0 {
		t.Fatalf("S3 SigV4 server counters: verified=%d rejected=%d, want >=2 and 0",
			s3Srv.verifiedHits.Load(), s3Srv.rejectedHits.Load())
	}

	if _, h := env.readDownloadedFile("v2-webdav-report.bin"); h != sha256Hex(webdavPayload) {
		t.Fatalf("v2-webdav-report.bin SHA-256 = %s, want %s", h, sha256Hex(webdavPayload))
	}
	if _, h := env.readDownloadedFile("v2-s3-artifact.bin"); h != sha256Hex(s3Payload) {
		t.Fatalf("v2-s3-artifact.bin SHA-256 = %s, want %s", h, sha256Hex(s3Payload))
	}

	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?protocol=webdav&state=completed", 1, wdTask.ID)
	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?protocol=s3&state=completed", 1, s3Task.ID)

	s3DetCode, _, s3DetRaw := env.apiRequest(http.MethodGet, "/kakera/api/v1/tasks/"+s3Task.ID, nil, env.secret)
	if s3DetCode != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/tasks/%s = %d: %s", s3Task.ID, s3DetCode, string(s3DetRaw))
	}
	s3Det := mustDecodeJSONInto[api.TaskDTO](t, s3DetRaw)
	if s3Det.Progress.Bitfield != "80" || s3Det.Progress.PieceLength != 1<<20 || s3Det.Progress.NumPieces != 1 {
		t.Fatalf("S3 detail bitfield geometry = (%q, %d, %d), want (\"80\", %d, 1)", s3Det.Progress.Bitfield, s3Det.Progress.PieceLength, s3Det.Progress.NumPieces, 1<<20)
	}
	if len(s3Det.Progress.Segments) != 1 || s3Det.Progress.Segments[0] != (api.TaskSegmentDTO{Start: 0, End: int64(len(s3Payload))}) {
		t.Fatalf("S3 detail segments = %+v, want [{0 %d}]", s3Det.Progress.Segments, len(s3Payload))
	}
}

func TestV2_CategoriesAndTagsLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newV2ConformanceEnv(t, v2EnvOptions{secret: testRPCSecret})
	defer env.close()

	verifyV2TaxonomyVersionAndCategoryCreate(t, env)
	movieID, plainID := verifyV2TaxonomyTaskDownloadAndOptions(t, env)
	verifyV2TaxonomyPatchTagsFilterAndCascades(t, env, movieID, plainID)
}

func verifyV2TaxonomyVersionAndCategoryCreate(t *testing.T, env *v2ConformanceEnv) {
	t.Helper()
	code, _, raw := env.apiRequest(http.MethodGet, "/kakera/api/v1/version", nil, env.secret)
	if code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/version = %d: %s", code, string(raw))
	}
	ver := mustDecodeJSONInto[api.VersionResponse](t, raw)
	if !slices.Contains(ver.Features, "categories") || !slices.Contains(ver.Features, "tags") {
		t.Fatalf("version features = %v, want categories and tags", ver.Features)
	}

	createPayload := map[string]any{
		"name": "movies/4k",
		"options": map[string]any{
			"dir":                "movies/4k",
			"max_download_limit": "5M",
			"seed_ratio":         0.0,
			"bt_sequential":      false,
			"header":             []string{"Authorization: Bearer TopSecretCatHeader99"},
			"proxy_override":     "http://u:TopSecretCatProxy88@127.0.0.1:8080",
			"referer":            "https://ref.example/item?token=TopSecretRef77",
		},
	}
	cCode, _, cRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/categories", createPayload, env.secret)
	if cCode != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/categories = %d: %s", cCode, string(cRaw))
	}
	for _, s := range []string{"TopSecretCatHeader99", "TopSecretCatProxy88", "TopSecretRef77"} {
		if strings.Contains(string(cRaw), s) {
			t.Fatalf("POST /kakera/api/v1/categories leaked credential %q in %s", s, string(cRaw))
		}
	}
	catDTO := mustDecodeJSONInto[api.CategoryDTO](t, cRaw)
	if catDTO.Name != "movies/4k" ||
		catDTO.Options.Dir.OrElse("") != "movies/4k" ||
		catDTO.Options.MaxDownloadLimit.OrElse(option.UnlimitedByteRate()).BytesPerSec() != 5<<20 ||
		!catDTO.Options.SeedRatio.IsSome() || catDTO.Options.SeedRatio.OrElse(-1) != 0.0 ||
		!catDTO.Options.SequentialDownload.IsSome() || catDTO.Options.SequentialDownload.OrElse(true) {
		t.Fatalf("created CategoryDTO = %+v", catDTO)
	}

	dupCode, _, dupRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/categories", map[string]any{"name": "movies/4k"}, env.secret)
	if dupCode != http.StatusConflict {
		t.Fatalf("duplicate POST /kakera/api/v1/categories = %d: %s, want 409", dupCode, string(dupRaw))
	}
	dupErr := mustDecodeJSONInto[api.APIError](t, dupRaw)
	if dupErr.Code != api.CodeCategoryExists {
		t.Fatalf("duplicate error code = %q, want %q", dupErr.Code, api.CodeCategoryExists)
	}
}

func verifyV2TaxonomyTaskDownloadAndOptions(t *testing.T, env *v2ConformanceEnv) (movieID, plainID string) {
	t.Helper()
	moviePayload := makeDeterministicPayload(0xc1, 64<<10)
	movieURL := env.fileSrv.addStatic("/v2/tax-movie.bin", moviePayload, "")
	pCode, _, pRaw := env.apiJSON(http.MethodPatch, "/kakera/api/v1/categories/movies/4k", map[string]any{
		"options": map[string]any{"proxy_override": nil},
	}, env.secret)
	if pCode != http.StatusOK {
		t.Fatalf("PATCH clear proxy = %d: %s", pCode, string(pRaw))
	}

	catName := "movies/4k"
	addCode, _, addRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", api.AddTaskRequest{
		URIs:     []string{movieURL},
		Category: &catName,
		Tags:     []string{"pt", "4k", "pt"},
		Options:  option.TaskOptions{Out: algebraic.Some("tax-movie.bin")},
	}, env.secret)
	if addCode != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks(movies/4k) = %d: %s", addCode, string(addRaw))
	}
	movieTask := mustDecodeJSONInto[api.TaskDTO](t, addRaw)
	if movieTask.Category != "movies/4k" || !slices.Equal(movieTask.Tags, []string{"4k", "pt"}) {
		t.Fatalf("created movieTask taxonomy = (%q, %v)", movieTask.Category, movieTask.Tags)
	}
	if !strings.HasSuffix(strings.ReplaceAll(movieTask.Dir, `\`, "/"), "/movies/4k") {
		t.Fatalf("movieTask.Dir = %q, want suffix /movies/4k", movieTask.Dir)
	}
	env.waitV2TaskState(movieTask.ID, "completed", testPollTimeout)
	if _, h := env.readDownloadedFile("movies/4k/tax-movie.bin"); h != sha256Hex(moviePayload) {
		t.Fatalf("movies/4k/tax-movie.bin SHA-256 = %s, want %s", h, sha256Hex(moviePayload))
	}

	optCode, _, optRaw := env.apiRequest(http.MethodGet, "/kakera/api/v1/tasks/"+movieTask.ID+"/options", nil, env.secret)
	if optCode != http.StatusOK {
		t.Fatalf("GET task options = %d: %s", optCode, string(optRaw))
	}
	optsResp := mustDecodeJSONInto[api.TaskOptionsResponse](t, optRaw)
	if optsResp.Effective.MaxDownloadLimit.BytesPerSec() != 5<<20 || optsResp.Effective.SeedRatio != 0 || optsResp.Effective.SequentialDownload {
		t.Fatalf("effective task options did not inherit category layer: %+v", optsResp.Effective)
	}

	plainPayload := makeDeterministicPayload(0xc2, 16<<10)
	plainURL := env.fileSrv.addStatic("/v2/tax-plain.bin", plainPayload, "")
	pAddCode, _, pAddRaw := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks", api.AddTaskRequest{
		URIs:    []string{plainURL},
		Options: option.TaskOptions{Out: algebraic.Some("tax-plain.bin")},
	}, env.secret)
	if pAddCode != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tasks(plain) = %d: %s", pAddCode, string(pAddRaw))
	}
	plainTask := mustDecodeJSONInto[api.TaskDTO](t, pAddRaw)
	env.waitV2TaskState(plainTask.ID, "completed", testPollTimeout)
	return movieTask.ID, plainTask.ID
}

func verifyV2TaxonomyPatchTagsFilterAndCascades(t *testing.T, env *v2ConformanceEnv, movieID, plainID string) {
	t.Helper()
	pCode, _, pRaw := env.apiJSON(http.MethodPatch, "/kakera/api/v1/categories/movies%2F4k", map[string]any{
		"options": map[string]any{
			"max_download_limit": "0",
			"seed_ratio":         nil,
		},
	}, env.secret)
	if pCode != http.StatusOK {
		t.Fatalf("PATCH /kakera/api/v1/categories/movies%%2F4k = %d: %s", pCode, string(pRaw))
	}
	patched := mustDecodeJSONInto[api.CategoryDTO](t, pRaw)
	if !patched.Options.MaxDownloadLimit.IsSome() ||
		patched.Options.MaxDownloadLimit.OrElse(option.UnlimitedByteRate()).BytesPerSec() != 0 ||
		patched.Options.SeedRatio.IsSome() ||
		patched.TaskCount != 1 {
		t.Fatalf("patched CategoryDTO = %+v", patched)
	}

	if c, _, b := env.apiJSON(http.MethodPost, "/kakera/api/v1/tags", map[string]any{"tags": []string{"hdr", "4k"}}, env.secret); c != http.StatusCreated {
		t.Fatalf("POST /kakera/api/v1/tags = %d: %s", c, string(b))
	}
	if c, _, b := env.apiJSON(http.MethodPost, "/kakera/api/v1/tasks/"+movieID+"/tags", map[string]any{"tags": []string{"hdr"}}, env.secret); c != http.StatusOK {
		t.Fatalf("POST task tags = %d: %s", c, string(b))
	}
	rmCode, _, rmRaw := env.apiRequest(http.MethodDelete, "/kakera/api/v1/tasks/"+movieID+"/tags/pt", nil, env.secret)
	if rmCode != http.StatusOK {
		t.Fatalf("DELETE task tag pt = %d: %s", rmCode, string(rmRaw))
	}
	afterRm := mustDecodeJSONInto[api.TaskDTO](t, rmRaw)
	if !slices.Equal(afterRm.Tags, []string{"4k", "hdr"}) {
		t.Fatalf("movieTask tags after add/remove = %v, want [4k hdr]", afterRm.Tags)
	}

	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?category=movies/4k", 1, movieID)
	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?category=", 1, plainID)
	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?uncategorized=true", 1, plainID)
	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?tag=4k,hdr", 1, movieID)
	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?untagged=true", 1, plainID)
	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?q=MOVIES/4K", 1, movieID)
	assertFilteredTaskList(t, env, "/kakera/api/v1/tasks?q=HDR", 1, movieID)

	delTagCode, _, delTagRaw := env.apiRequest(http.MethodDelete, "/kakera/api/v1/tags/hdr", nil, env.secret)
	delTagResp := mustDecodeJSONInto[api.DeleteTaxonomyResponse](t, delTagRaw)
	if delTagCode != http.StatusOK || delTagResp.AffectedTasks != 1 {
		t.Fatalf("DELETE /kakera/api/v1/tags/hdr = %d %s", delTagCode, string(delTagRaw))
	}

	delCatCode, _, delCatRaw := env.apiRequest(http.MethodDelete, "/kakera/api/v1/categories/movies/4k", nil, env.secret)
	delCatResp := mustDecodeJSONInto[api.DeleteTaxonomyResponse](t, delCatRaw)
	if delCatCode != http.StatusOK || delCatResp.AffectedTasks != 1 {
		t.Fatalf("DELETE /kakera/api/v1/categories/movies/4k = %d %s", delCatCode, string(delCatRaw))
	}
	getCode, _, getRaw := env.apiRequest(http.MethodGet, "/kakera/api/v1/tasks/"+movieID, nil, env.secret)
	if getCode != http.StatusOK {
		t.Fatalf("GET movieTask after cascades = %d: %s", getCode, string(getRaw))
	}
	finalTask := mustDecodeJSONInto[api.TaskDTO](t, getRaw)
	if finalTask.Category != "" || !slices.Equal(finalTask.Tags, []string{"4k"}) ||
		!strings.HasSuffix(strings.ReplaceAll(finalTask.Dir, `\`, "/"), "/movies/4k") {
		t.Fatalf("movieTask after tag+category delete cascades = %+v", finalTask)
	}
}
