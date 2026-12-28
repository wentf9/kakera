package conformance

import (
	"context"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/host/sys"
	"go.uber.org/goleak"
)

func TestV2_BitTorrentGlobalDownloadLimitDiskMetricsAndZeroSpeedAt100(t *testing.T) {
	defer goleak.VerifyNone(t)

	tracker := newBTLoopbackTracker(t)
	defer tracker.close()

	env := newV2ConformanceEnv(t, v2EnvOptions{secret: testRPCSecret})
	defer env.close()

	const torrentName = "v2-bt-e2e-fix"
	const pieceLen = 16384
	const pieceCount = 24
	payload := makeDeterministicPayload(0x6D, pieceCount*pieceLen)

	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(seed): %v", err)
	}
	built := buildConformanceTorrent(t, env.sfs, seedDir, torrentName, pieceLen, tracker.url(), []btFileFixture{
		{name: "movie.bin", data: payload},
	})
	stopSeeder := startLoopbackBTSeeder(t, env.sfs, seedDir, built, tracker)
	defer stopSeeder()

	okRes := callV2RPC[string](t, env, "gopt-limit", "aria2.changeGlobalOption", map[string]any{
		"max-overall-download-limit": "32K",
	})
	if okRes != "OK" {
		t.Fatalf("changeGlobalOption(32K) = %q, want OK", okRes)
	}

	b64Blob := base64.StdEncoding.EncodeToString(built.metaBlob)
	gid := callV2RPC[string](t, env, "bt-add", "aria2.addTorrent", b64Blob, []string{}, map[string]any{
		"seed-ratio": "0",
	})

	waitV2BTPoll(t, 10*time.Second, "initial BT progress under global cap", func() bool {
		st := callV2RPC[map[string]any](t, env, "bt-poll-1", "aria2.tellStatus", gid)
		return mustParseInt64(t, strField(st, "completedLength")) >= 16<<10
	})

	if err := sys.NewRealClock().Sleep(context.Background(), 500*time.Millisecond); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	midStatus := callV2RPC[map[string]any](t, env, "bt-poll-mid", "aria2.tellStatus", gid)
	midDone := mustParseInt64(t, strField(midStatus, "completedLength"))
	if midDone >= built.meta.TotalLength || midDone > 224<<10 {
		t.Fatalf("aria2.changeGlobalOption(max-overall-download-limit=32K) did not throttle BT: completed=%d / %d",
			midDone, built.meta.TotalLength)
	}

	midMetrics := fetchMetricsText(t, env)
	if writes := parsePromMetricFloat(t, midMetrics, "kakera_disk_writes_total"); writes <= 0 {
		t.Fatalf("expected kakera_disk_writes_total > 0 during BT download, got %v", writes)
	}
	if writtenBytes := parsePromMetricFloat(t, midMetrics, "kakera_disk_bytes_written_total"); writtenBytes <= 0 {
		t.Fatalf("expected kakera_disk_bytes_written_total > 0 during BT download, got %v", writtenBytes)
	}

	okRes = callV2RPC[string](t, env, "gopt-uncap", "aria2.changeGlobalOption", map[string]any{
		"max-overall-download-limit": "0",
	})
	if okRes != "OK" {
		t.Fatalf("changeGlobalOption(0) = %q, want OK", okRes)
	}

	var seedingStatus map[string]any
	waitV2BTPoll(t, 15*time.Second, "BT seeding at 100%", func() bool {
		st := callV2RPC[map[string]any](t, env, "bt-poll-seed", "aria2.tellStatus", gid)
		if strField(st, "seeder") == "true" && strField(st, "completedLength") == strconv.FormatInt(built.meta.TotalLength, 10) {
			seedingStatus = st
			return true
		}
		return false
	})

	if dlSpd := strField(seedingStatus, "downloadSpeed"); dlSpd != "0" {
		t.Fatalf("BT tellStatus downloadSpeed at 100%%/seeding = %q, want \"0\"", dlSpd)
	}
	if err := sys.NewRealClock().Sleep(context.Background(), 400*time.Millisecond); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	seedingStatus2 := callV2RPC[map[string]any](t, env, "bt-poll-seed-2", "aria2.tellStatus", gid)
	if dlSpd := strField(seedingStatus2, "downloadSpeed"); dlSpd != "0" {
		t.Fatalf("BT tellStatus downloadSpeed during seeding = %q, want \"0\"", dlSpd)
	}
	gStat := callV2RPC[map[string]any](t, env, "gstat-seed", "aria2.getGlobalStat")
	if dlSpd := strField(gStat, "downloadSpeed"); dlSpd != "0" {
		t.Fatalf("getGlobalStat downloadSpeed during seeding = %q, want \"0\"", dlSpd)
	}

	finalMetrics := fetchMetricsText(t, env)
	if bytesWritten := parsePromMetricFloat(t, finalMetrics, "kakera_disk_bytes_written_total"); bytesWritten < float64(len(payload)) {
		t.Fatalf("final kakera_disk_bytes_written_total = %v, want >= %d", bytesWritten, len(payload))
	}
	if peak := parsePromMetricFloat(t, finalMetrics, "kakera_disk_buffer_peak_bytes"); peak <= 0 {
		t.Fatalf("final kakera_disk_buffer_peak_bytes = %v, want > 0", peak)
	}
	if inFlight := parsePromMetricFloat(t, finalMetrics, "kakera_disk_buffer_in_flight_bytes"); inFlight != 0 {
		t.Fatalf("final kakera_disk_buffer_in_flight_bytes = %v, want 0 after finalize", inFlight)
	}
}

func callV2RPC[T any](t *testing.T, env *v2ConformanceEnv, id, method string, params ...any) T {
	t.Helper()
	fullParams := make([]any, 0, len(params)+1)
	if env.secret != "" {
		fullParams = append(fullParams, "token:"+env.secret)
	}
	fullParams = append(fullParams, params...)
	reqBody, err := jsonv2.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  fullParams,
	})
	if err != nil {
		t.Fatalf("marshal rpc %s: %v", method, err)
	}
	status, _, raw := env.apiRequest(http.MethodPost, aria2rpc.DefaultPathPrefix+"/jsonrpc", reqBody, "")
	if status != http.StatusOK {
		t.Fatalf("POST %s/jsonrpc %s status = %d body=%s", aria2rpc.DefaultPathPrefix, method, status, string(raw))
	}
	var envResp struct {
		Result T `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := jsonv2.Unmarshal(raw, &envResp); err != nil {
		t.Fatalf("unmarshal rpc %s: %v (body=%s)", method, err, string(raw))
	}
	if envResp.Error != nil {
		t.Fatalf("rpc %s error %d: %s", method, envResp.Error.Code, envResp.Error.Message)
	}
	return envResp.Result
}

func fetchMetricsText(t *testing.T, env *v2ConformanceEnv) string {
	t.Helper()
	status, _, body := env.apiRequest(http.MethodGet, "/metrics", nil, env.secret)
	if status != http.StatusOK {
		t.Fatalf("GET /metrics status = %d body=%s", status, string(body))
	}
	return string(body)
}

func parsePromMetricFloat(t *testing.T, text, metricName string) float64 {
	t.Helper()
	prefix := metricName + " "
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		valStr := strings.TrimSpace(strings.TrimPrefix(line, prefix))
		v, err := strconv.ParseFloat(valStr, 64)
		if err != nil {
			t.Fatalf("parse metric %s value %q: %v", metricName, valStr, err)
		}
		return v
	}
	t.Fatalf("metric %q not found in /metrics output:\n%s", metricName, text)
	return 0
}

func strField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func mustParseInt64(t *testing.T, raw string) int64 {
	t.Helper()
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatalf("ParseInt(%q): %v", raw, err)
	}
	return v
}

func waitV2BTPoll(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		if err := sys.NewRealClock().Sleep(context.Background(), 25*time.Millisecond); err != nil {
			t.Fatalf("sleep: %v", err)
		}
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, desc)
}
