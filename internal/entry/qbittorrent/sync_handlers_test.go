package qbittorrent

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"math"
	"net/http"
	"slices"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func TestSyncMaindata_MonotonicRIDFreeSpaceAndState(t *testing.T) {
	defer goleak.VerifyNone(t)

	now := time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)
	ih := mustQBIH(t, "5555555555555555555555555555555555555555")
	dlRate, _ := option.NewByteRate(1_000_000)
	upRate, _ := option.NewByteRate(250_000)
	var queriedDir string

	fb := &fakeQBBackend{
		globalSnap: engine.GlobalRuntimeSnapshot{
			Options:          option.DefaultGlobalOptions(),
			DefaultTargetDir: mustQBDir(t, "/downloads"),
		},
		globalInit: true,
		globalStat: engine.GlobalStat{
			DownloadSpeed:          4000,
			UploadSpeed:            1000,
			EffectiveDownloadLimit: dlRate.BytesPerSec(),
			EffectiveUploadLimit:   upRate.BytesPerSec(),
		},
		tasks: []*task.Task{
			{
				ID: 30, Protocol: task.ProtocolBitTorrent, State: task.StateSeeding,
				Name: "Ubuntu.ISO", InfoHash: algebraic.Some(ih), TargetDir: mustQBDir(t, "/downloads"),
				Category:  algebraic.Some(mustQBCat(t, "linux")),
				Progress:  task.TaskProgress{TotalLength: 2000, CompletedLength: 2000, UploadedLength: 3000},
				Metrics:   task.TaskLiveMetrics{UploadSpeed: 1000},
				CreatedAt: now.Add(-time.Hour), CompletedAt: algebraic.Some(now.Add(-10 * time.Minute)),
			},
		},
		categories: []engine.CategorySummary{
			{Category: task.Category{Name: mustQBCat(t, "linux"), Options: option.CategoryOptions{Dir: algebraic.Some("/downloads/linux")}}, TaskCount: 1},
		},
		tags: []task.TagSummary{
			{Name: mustQBTag(t, "iso"), TaskCount: 1},
		},
	}

	var diskErr error
	var freeBytes uint64 = 50_000_000_000
	h, err := newHandlerWithBackend(Config{
		PathPrefix: DefaultPathPrefix,
		Clock:      func() time.Time { return now },
		DiskSpaceFunc: func(_ context.Context, dir string) (uint64, error) {
			queriedDir = dir
			return freeBytes, diskErr
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// toggleSpeedLimitsMode returns 501; sync/maindata always reports use_alt_speed_limits=false and reflects EffectiveDownloadLimit.
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/transfer/toggleSpeedLimitsMode", nil); rec.Code != http.StatusNotImplemented {
		t.Fatalf("toggleSpeedLimitsMode = %d, want 501", rec.Code)
	}

	rec1 := doAuthedReq(h, "", http.MethodGet, "/api/v2/sync/maindata?rid=0", nil)
	var md1 syncMaindataDTO
	if rec1.Code != http.StatusOK || jsonv2.Unmarshal(rec1.Body.Bytes(), &md1) != nil {
		t.Fatalf("sync/maindata(1) = (%d, %q)", rec1.Code, rec1.Body.String())
	}
	if md1.RID != 1 || !md1.FullUpdate || queriedDir != "/downloads" ||
		len(md1.Torrents) != 1 || md1.Torrents[ih.String()].Name != "Ubuntu.ISO" || md1.Torrents[ih.String()].AutoTMM ||
		md1.Categories["linux"].SavePath != "/downloads/linux" || !slices.Equal(md1.Tags, []string{"iso"}) ||
		md1.ServerState["free_space_on_disk"] != float64(50_000_000_000) || md1.ServerState["global_ratio"] != "1.50" ||
		md1.ServerState["dl_info_speed"] != float64(4000) || md1.ServerState["up_info_speed"] != float64(1000) ||
		md1.ServerState["dl_rate_limit"] != float64(1_000_000) || md1.ServerState["up_rate_limit"] != float64(250_000) ||
		md1.ServerState["connection_status"] != "connected" || md1.ServerState["use_alt_speed_limits"] != false ||
		md1.ServerState["all"+"time_dl"] != float64(2000) || md1.ServerState["all"+"time_ul"] != float64(3000) {
		t.Fatalf("sync/maindata(1) mismatch: %+v", md1)
	}

	// Second call increments RID and clamps uint64 > MaxInt64 cleanly.
	freeBytes = math.MaxUint64
	rec2 := doAuthedReq(h, "", http.MethodGet, "/api/v2/sync/maindata?rid=1", nil)
	var md2 struct {
		RID         int64 `json:"rid"`
		ServerState struct {
			FreeSpaceOnDisk int64 `json:"free_space_on_disk"`
		} `json:"server_state"`
	}
	if rec2.Code != http.StatusOK || jsonv2.Unmarshal(rec2.Body.Bytes(), &md2) != nil {
		t.Fatalf("sync/maindata(2) = (%d, %q)", rec2.Code, rec2.Body.String())
	}
	if md2.RID <= md1.RID || md2.ServerState.FreeSpaceOnDisk != math.MaxInt64 {
		t.Fatalf("sync/maindata(2) RID/clamp mismatch: rid=%d free=%d", md2.RID, md2.ServerState.FreeSpaceOnDisk)
	}

	// DiskSpaceFunc error degrades free_space_on_disk to 0 without breaking maindata.
	diskErr = errors.New("statfs failed")
	rec3 := doAuthedReq(h, "", http.MethodGet, "/api/v2/sync/maindata?rid=2", nil)
	var md3 syncMaindataDTO
	_ = jsonv2.Unmarshal(rec3.Body.Bytes(), &md3)
	if rec3.Code != http.StatusOK || md3.ServerState["free_space_on_disk"] != float64(0) {
		t.Fatalf("disk error maindata = (%d, free=%v), want (200, 0)", rec3.Code, md3.ServerState["free_space_on_disk"])
	}

	// Engine errors propagate.
	fb.catsErr = engine.ErrEngineClosed
	if r := doAuthedReq(h, "", http.MethodGet, "/api/v2/sync/maindata", nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed cats maindata = %d, want 503", r.Code)
	}
}

func TestSyncTorrentPeers_IPv4IPv6SanitizationAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	ih := mustQBIH(t, "6666666666666666666666666666666666666666")
	tid := task.TaskID(40)
	fb := &fakeQBBackend{
		tasks: []*task.Task{
			{ID: tid, Protocol: task.ProtocolBitTorrent, State: task.StateActive, InfoHash: algebraic.Some(ih), TargetDir: mustQBDir(t, "/dl")},
		},
		peers: map[task.TaskID][]engine.PeerInfo{
			tid: {
				{IP: "203.0.113.5", Port: 51413, PeerID: "-qB4670-\xff\x00abc", Seeder: true, DownloadSpeed: 8192, UploadSpeed: 0, AmChoking: true, PeerChoking: false},
				{IP: "2001:db8::1", Port: 6881, PeerID: "-TR4060-", Seeder: false, DownloadSpeed: 0, UploadSpeed: 4096, AmChoking: false, PeerChoking: true},
			},
		},
	}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/sync/torrentPeers?hash="+ih.String()+"&rid=0", nil)
	var sp syncPeersDTO
	if rec.Code != http.StatusOK || jsonv2.Unmarshal(rec.Body.Bytes(), &sp) != nil {
		t.Fatalf("sync/torrentPeers = (%d, %q)", rec.Code, rec.Body.String())
	}
	if sp.RID != 1 || !sp.FullUpdate || len(sp.Peers) != 2 {
		t.Fatalf("sync/torrentPeers header mismatch: %+v", sp)
	}
	p4, ok4 := sp.Peers["203.0.113.5:51413"]
	p6, ok6 := sp.Peers["[2001:db8::1]:6881"]
	if !ok4 || !ok6 || p4.Progress != 1.0 || p4.Flags != "D" || p4.Client != "-qB4670-abc" ||
		p6.Progress != 0.0 || p6.Flags != "U" || p6.UPSpeed != 4096 {
		t.Fatalf("mapped peers mismatch: p4=%+v p6=%+v", p4, p6)
	}

	if r := doAuthedReq(h, "", http.MethodGet, "/api/v2/sync/torrentPeers", nil); r.Code != http.StatusBadRequest {
		t.Fatalf("missing hash torrentPeers = %d, want 400", r.Code)
	}
	if r := doAuthedReq(h, "", http.MethodGet, "/api/v2/sync/torrentPeers?hash=ffffffffffffffffffffffffffffffffffffffff", nil); r.Code != http.StatusNotFound {
		t.Fatalf("unknown hash torrentPeers = %d, want 404", r.Code)
	}
	fb.peersErr = engine.ErrEngineClosed
	if r := doAuthedReq(h, "", http.MethodGet, "/api/v2/sync/torrentPeers?hash="+ih.String(), nil); r.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed peers torrentPeers = %d, want 503", r.Code)
	}
}
