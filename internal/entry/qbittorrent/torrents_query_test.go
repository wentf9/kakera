package qbittorrent

import (
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func mustQBDir(t *testing.T, raw string) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor(%q): %v", raw, err)
	}
	return d
}

func mustQBDest(t *testing.T, raw string) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", raw, err)
	}
	return d
}

func mustQBIH(t *testing.T, hexStr string) task.InfoHash {
	t.Helper()
	ih, err := task.ParseInfoHash(hexStr)
	if err != nil {
		t.Fatalf("ParseInfoHash(%q): %v", hexStr, err)
	}
	return ih
}

func mustQBCat(t *testing.T, raw string) task.CategoryName {
	t.Helper()
	c, err := task.ParseCategoryName(raw)
	if err != nil {
		t.Fatalf("ParseCategoryName(%q): %v", raw, err)
	}
	return c
}

func mustQBTag(t *testing.T, raw string) task.TagName {
	t.Helper()
	tg, err := task.ParseTagName(raw)
	if err != nil {
		t.Fatalf("ParseTagName(%q): %v", raw, err)
	}
	return tg
}

func TestMapTaskState_AllStates(t *testing.T) {
	defer goleak.VerifyNone(t)

	doneAt := algebraic.Some(time.Date(2026, time.December, 25, 11, 0, 0, 0, time.UTC))
	cases := []struct {
		name string
		task *task.Task
		want string
	}{
		{"completed", &task.Task{State: task.StateCompleted}, "pausedUP"},
		{"finalizing", &task.Task{State: task.StateFinalizing}, "moving"},
		{"seeding_active", &task.Task{State: task.StateSeeding, Metrics: task.TaskLiveMetrics{UploadSpeed: 10}}, "uploading"},
		{"seeding_stalled", &task.Task{State: task.StateSeeding}, "stalledUP"},
		{"active_downloading", &task.Task{State: task.StateActive, Metrics: task.TaskLiveMetrics{DownloadSpeed: 10}}, "downloading"},
		{"active_stalled", &task.Task{State: task.StateActive}, "stalledDL"},
		{"resolving", &task.Task{State: task.StateResolving}, "metaDL"},
		{"verifying_dl", &task.Task{State: task.StateVerifying, Progress: task.TaskProgress{TotalLength: 100, CompletedLength: 50}}, "checkingDL"},
		{"verifying_up", &task.Task{State: task.StateVerifying, CompletedAt: doneAt}, "checkingUP"},
		{"pending_dl", &task.Task{State: task.StatePending}, "queuedDL"},
		{"pending_up", &task.Task{State: task.StatePending, CompletedAt: doneAt}, "queuedUP"},
		{"paused_dl", &task.Task{State: task.StatePaused}, "pausedDL"},
		{"paused_up", &task.Task{State: task.StatePaused, CompletedAt: doneAt}, "pausedUP"},
		{"error", &task.Task{State: task.StateError}, "error"},
		{"removed", &task.Task{State: task.StateRemoved}, "unknown"},
	}
	for _, tc := range cases {
		if got := mapTaskState(tc.task); got != tc.want {
			t.Errorf("%s: mapTaskState = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestTorrentsInfo_FieldsRedactionAndSeedTimeContract(t *testing.T) {
	defer goleak.VerifyNone(t)

	now := time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)
	created := now.Add(-10 * time.Minute)
	completed := now.Add(-2 * time.Minute)
	const passkey = "deadbeefcafebabe1234567890abcdef"
	announce := "https://pt.example/" + passkey + "/announce?passkey=" + passkey
	metaBlob := []byte(fmt.Sprintf("d8:announce%d:%s4:infod6:lengthi1000e4:name9:movie.mkvee", len(announce), announce))

	dlLim, _ := option.NewByteRate(500_000)
	upLim, _ := option.NewByteRate(100_000)
	ih1 := mustQBIH(t, "1111111111111111111111111111111111111111")
	ih2 := mustQBIH(t, "2222222222222222222222222222222222222222")
	ih3 := mustQBIH(t, "3333333333333333333333333333333333333333")
	ih4 := mustQBIH(t, "4444444444444444444444444444444444444444")

	st0, _ := option.SeedTimeDuration(algebraic.ZeroDuration())
	st30s, _ := option.SeedTimeDuration(algebraic.FromStdDuration(30 * time.Second))
	st60m, _ := option.SeedTimeDuration(algebraic.FromStdDuration(60 * time.Minute))
	gOpts := option.DefaultGlobalOptions()
	gOpts.SeedRatio = 2.0
	gOpts.SeedTime = st60m

	fb := &fakeQBBackend{
		globalSnap: engine.GlobalRuntimeSnapshot{Options: gOpts, DefaultTargetDir: mustQBDir(t, "/downloads")},
		globalInit: true,
		tasks: []*task.Task{
			{
				ID: 1, Protocol: task.ProtocolBitTorrent, State: task.StateCompleted,
				Name: "Movie.2026", InfoHash: algebraic.Some(ih1), MetaBlob: metaBlob,
				TargetDir: mustQBDir(t, "/downloads"),
				Files:     []task.TaskFile{{Index: 0, RelPath: mustQBDest(t, "Movie/movie.mkv"), Length: 1000, CompletedLength: 1000, Selected: true}},
				Category:  algebraic.Some(mustQBCat(t, "movies")),
				Tags:      []task.TagName{mustQBTag(t, "hd"), mustQBTag(t, "pt")},
				Options: option.TaskOptions{
					MaxDownloadLimit:   algebraic.Some(dlLim),
					MaxUploadLimit:     algebraic.Some(upLim),
					SeedRatio:          algebraic.Some(0.0), // explicit unlimited -> -1
					SeedTime:           algebraic.Some(st0),
					SequentialDownload: algebraic.Some(true),
				},
				Progress:    task.TaskProgress{TotalLength: 1000, CompletedLength: 950, UploadedLength: 2000},
				Metrics:     task.TaskLiveMetrics{Connections: 12, NumSeeders: 4},
				CreatedAt:   created,
				CompletedAt: algebraic.Some(completed),
			},
			{
				ID: 2, Protocol: task.ProtocolBitTorrent, State: task.StateFinalizing,
				Name: "Finalizing.Show", InfoHash: algebraic.Some(ih2),
				TargetDir: mustQBDir(t, "/downloads"),
				Options:   option.TaskOptions{SeedTime: algebraic.Some(st30s)},
				Progress:  task.TaskProgress{TotalLength: 1000, CompletedLength: 1000},
				CreatedAt: created,
			},
			{
				ID: 3, Protocol: task.ProtocolBitTorrent, State: task.StateResolving,
				Name: "Magnet.UnknownSize", InfoHash: algebraic.Some(ih3),
				TargetDir: mustQBDir(t, "/downloads"),
				Progress:  task.TaskProgress{TotalLength: task.UnknownLength, CompletedLength: 0},
				CreatedAt: created,
			},
			{
				ID: 4, Protocol: task.ProtocolBitTorrent, State: task.StateSeeding,
				Name: "Unlimited.SeedTime", InfoHash: algebraic.Some(ih4),
				TargetDir: mustQBDir(t, "/downloads"),
				Options:   option.TaskOptions{SeedTime: algebraic.Some(option.SeedTimeUnlimited())},
				Progress:  task.TaskProgress{TotalLength: 1000, CompletedLength: 1000},
				CreatedAt: created,
			},
		},
	}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix, Clock: func() time.Time { return now }}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/info?sort=hash", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("torrents/info = (%d, %q)", rec.Code, rec.Body.String())
	}
	var items []torrentInfoDTO
	if err := jsonv2.Unmarshal(rec.Body.Bytes(), &items); err != nil || len(items) != 4 {
		t.Fatalf("unmarshal = (%d, %v)", len(items), err)
	}

	// Task 1: completed -> pausedUP, AutoTMM=false, progress 1.0, redacted magnet/tracker, SeedRatio=-1, SeedTime=Some(0)->0.
	m := items[0]
	if m.State != "pausedUP" || m.AutoTMM || m.Progress != 1.0 || m.AmountLeft != 0 || m.Completed != 1000 ||
		m.ETA != qbInfiniteETA || m.Ratio != 2.0 || m.Category != "movies" || m.Tags != "hd, pt" ||
		m.ContentPath != "/downloads/Movie/movie.mkv" || m.RootPath != "/downloads/Movie" ||
		m.DLLimit != 500_000 || m.UPLimit != 100_000 || !m.SeqDL || m.TimeActive != 600 || m.SeedingTime != 120 ||
		m.RatioLimit != -1 || m.MaxRatio != -1 || m.SeedingTimeLimit != 0 || m.MaxSeedingTime != 0 ||
		m.NumSeeds != 4 || m.NumLeechs != 8 ||
		m.InfoHashV1 != ih1.String() || m.CompletionOn != completed.Unix() {
		t.Fatalf("completed task DTO mismatch: %+v", m)
	}
	if strings.Contains(m.MagnetURI, passkey) || strings.Contains(m.Tracker, passkey) ||
		!strings.Contains(m.Tracker, redact.Placeholder) {
		t.Fatalf("passkey leaked in magnet=%q or tracker=%q", m.MagnetURI, m.Tracker)
	}

	// Task 2: finalizing -> moving, progress capped < 1.0, sub-minute SeedTime(30s) -> 1, inherits global ratio 2.0.
	fin := items[1]
	if fin.State != "moving" || fin.Progress >= 1.0 || fin.RatioLimit != -2 || fin.MaxRatio != 2.0 ||
		fin.SeedingTimeLimit != 1 || fin.MaxSeedingTime != 1 || fin.CompletionOn != 0 {
		t.Fatalf("finalizing task DTO mismatch: %+v", fin)
	}

	// Task 3: unknown size clamped >= 0 (never -1), inherits global SeedTime=60m -> seeding_time_limit=-2, max_seeding_time=60.
	mag := items[2]
	if mag.State != "metaDL" || mag.Size != 0 || mag.TotalSize != 0 || mag.SeedingTimeLimit != -2 || mag.MaxSeedingTime != 60 {
		t.Fatalf("unknown-size task DTO mismatch: %+v", mag)
	}

	// Task 4: task-level SeedTimeUnlimited overrides finite global 60m -> (-1, -1).
	unlim := items[3]
	if unlim.SeedingTimeLimit != -1 || unlim.MaxSeedingTime != -1 {
		t.Fatalf("unlimited task SeedTime DTO mismatch: (%d, %d), want (-1, -1)", unlim.SeedingTimeLimit, unlim.MaxSeedingTime)
	}
}

func TestTorrentsInfo_FilterCategoryTagHashesSortAndPagination(t *testing.T) {
	defer goleak.VerifyNone(t)

	now := time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)
	ihA := mustQBIH(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	ihB := mustQBIH(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	ihC := mustQBIH(t, "cccccccccccccccccccccccccccccccccccccccc")
	ihD := mustQBIH(t, "dddddddddddddddddddddddddddddddddddddddd")

	fb := &fakeQBBackend{
		tasks: []*task.Task{
			{
				ID: 1, Protocol: task.ProtocolBitTorrent, State: task.StateActive,
				Name: "Beta", InfoHash: algebraic.Some(ihA), TargetDir: mustQBDir(t, "/dl"),
				Category: algebraic.Some(mustQBCat(t, "tv")), Tags: []task.TagName{mustQBTag(t, "sonarr")},
				Progress:  task.TaskProgress{TotalLength: 200, CompletedLength: 100},
				Metrics:   task.TaskLiveMetrics{DownloadSpeed: 50},
				CreatedAt: now.Add(-3 * time.Minute),
			},
			{
				ID: 2, Protocol: task.ProtocolBitTorrent, State: task.StateSeeding,
				Name: "Alpha", InfoHash: algebraic.Some(ihB), TargetDir: mustQBDir(t, "/dl"),
				Category:  algebraic.Some(mustQBCat(t, "tv")),
				Progress:  task.TaskProgress{TotalLength: 500, CompletedLength: 500},
				Metrics:   task.TaskLiveMetrics{UploadSpeed: 20},
				CreatedAt: now.Add(-2 * time.Minute), CompletedAt: algebraic.Some(now.Add(-time.Minute)),
			},
			{
				ID: 3, Protocol: task.ProtocolBitTorrent, State: task.StatePaused,
				Name: "Gamma", InfoHash: algebraic.Some(ihC), TargetDir: mustQBDir(t, "/dl"),
				Progress:  task.TaskProgress{TotalLength: 300, CompletedLength: 50},
				CreatedAt: now.Add(-time.Minute),
			},
			{
				ID: 4, Protocol: task.ProtocolBitTorrent, State: task.StateError,
				Name: "Delta", InfoHash: algebraic.Some(ihD), TargetDir: mustQBDir(t, "/dl"),
				Progress:  task.TaskProgress{TotalLength: 100, CompletedLength: 0},
				CreatedAt: now,
			},
			{
				ID: 5, Protocol: task.ProtocolHTTP, State: task.StateActive,
				Name: "HTTPExcluded", TargetDir: mustQBDir(t, "/dl"),
			},
		},
	}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix, Clock: func() time.Time { return now }}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	queryHashes := func(qs string) []string {
		rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/info"+qs, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /torrents/info%s = (%d, %q)", qs, rec.Code, rec.Body.String())
		}
		var out []torrentInfoDTO
		if err := jsonv2.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal %s: %v", qs, err)
		}
		hashes := make([]string, len(out))
		for i, item := range out {
			hashes[i] = item.Hash
		}
		return hashes
	}

	if got := queryHashes("?filter=seeding"); len(got) != 1 || got[0] != ihB.String() {
		t.Fatalf("filter=seeding = %v, want [%s]", got, ihB.String())
	}
	if got := queryHashes("?filter=stopped"); len(got) != 1 || got[0] != ihC.String() {
		t.Fatalf("filter=stopped = %v, want [%s]", got, ihC.String())
	}
	if got := queryHashes("?filter=errored"); len(got) != 1 || got[0] != ihD.String() {
		t.Fatalf("filter=errored = %v, want [%s]", got, ihD.String())
	}
	if got := queryHashes("?filter=active"); len(got) != 2 {
		t.Fatalf("filter=active = %v, want 2 items", got)
	}
	if got := queryHashes("?category=tv&tag=sonarr"); len(got) != 1 || got[0] != ihA.String() {
		t.Fatalf("category=tv&tag=sonarr = %v, want [%s]", got, ihA.String())
	}
	if got := queryHashes("?category="); len(got) != 2 {
		t.Fatalf("empty category filter = %v, want 2 uncategorized tasks", got)
	}
	if got := queryHashes("?hashes=" + strings.ToUpper(ihC.String()) + "|" + ihA.String() + "&sort=name"); len(got) != 2 || got[0] != ihA.String() || got[1] != ihC.String() {
		t.Fatalf("hashes+sort=name = %v, want [Beta Gamma]", got)
	}
	if got := queryHashes("?sort=size&reverse=true&offset=1&limit=2"); len(got) != 2 || got[0] != ihC.String() || got[1] != ihA.String() {
		t.Fatalf("sort=size reverse offset=1 limit=2 = %v, want [300(C) 200(A)]", got)
	}
	if got := queryHashes("?sort=size&offset=-1"); len(got) != 1 || got[0] != ihB.String() {
		t.Fatalf("negative offset=-1 = %v, want [500(B)]", got)
	}
	if got := queryHashes("?offset=10"); len(got) != 0 {
		t.Fatalf("offset beyond len = %v, want []", got)
	}

	// Engine error maps cleanly.
	fb.searchErr = engine.ErrEngineClosed
	if rec := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/info", nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed search = %d, want 503", rec.Code)
	}
}
