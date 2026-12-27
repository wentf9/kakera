package transmission

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"go.uber.org/goleak"
)

type fakeTorrentGetBackend struct {
	mu          sync.Mutex
	tasks       []*task.Task
	taskOpts    map[task.TaskID]option.EffectiveTaskOptions
	trackers    map[task.TaskID][]engine.TrackerInfo
	peers       map[task.TaskID][]engine.PeerInfo
	searchErr   error
	optsErr     error
	trackersErr error
	peersErr    error
	optsCalls   int
	trCalls     int
	peersCalls  int
}

func (f *fakeTorrentGetBackend) IsValid() bool { return true }

func (f *fakeTorrentGetBackend) Search(_ context.Context, filter engine.TaskFilter) (engine.SearchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.searchErr != nil {
		return engine.SearchResult{}, f.searchErr
	}
	out := make([]*task.Task, 0, len(f.tasks))
	for _, t := range f.tasks {
		if len(filter.Protocols) > 0 && t != nil {
			matched := false
			for _, p := range filter.Protocols {
				if t.Protocol == p {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		out = append(out, t)
	}
	return engine.SearchResult{Items: out, Total: len(out)}, nil
}

func (f *fakeTorrentGetBackend) Get(_ context.Context, id task.TaskID) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.tasks {
		if t != nil && t.ID == id {
			return t, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeTorrentGetBackend) FindByInfoHash(context.Context, task.InfoHash) ([]*task.Task, error) {
	return nil, nil
}

func (f *fakeTorrentGetBackend) GlobalOptions(context.Context) (engine.GlobalRuntimeSnapshot, error) {
	return engine.GlobalRuntimeSnapshot{}, nil
}

func (f *fakeTorrentGetBackend) GlobalStat(context.Context) (engine.GlobalStat, error) {
	return engine.GlobalStat{}, nil
}

func (f *fakeTorrentGetBackend) EffectiveOptions(_ context.Context, id task.TaskID) (option.EffectiveTaskOptions, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.optsCalls++
	if f.optsErr != nil {
		return option.EffectiveTaskOptions{}, f.optsErr
	}
	return f.taskOpts[id], nil
}

func (f *fakeTorrentGetBackend) Trackers(_ context.Context, id task.TaskID) ([]engine.TrackerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.trCalls++
	if f.trackersErr != nil {
		return nil, f.trackersErr
	}
	return f.trackers[id], nil
}

func (f *fakeTorrentGetBackend) Peers(_ context.Context, id task.TaskID) ([]engine.PeerInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.peersCalls++
	if f.peersErr != nil {
		return nil, f.peersErr
	}
	return f.peers[id], nil
}

func (f *fakeTorrentGetBackend) AddTorrent(context.Context, engine.AddTorrentRequest) (*task.Task, error) {
	return nil, nil
}

func (f *fakeTorrentGetBackend) AddURI(context.Context, engine.AddURIRequest) (*task.Task, error) {
	return nil, nil
}

func (f *fakeTorrentGetBackend) SetFilePriorities(context.Context, task.TaskID, map[int]int) error {
	return nil
}

func (f *fakeTorrentGetBackend) Pause(context.Context, task.TaskID, engine.PauseOptions) error {
	return nil
}
func (f *fakeTorrentGetBackend) Resume(context.Context, task.TaskID) error     { return nil }
func (f *fakeTorrentGetBackend) Recheck(context.Context, task.TaskID) error    { return nil }
func (f *fakeTorrentGetBackend) Reannounce(context.Context, task.TaskID) error { return nil }

func (f *fakeTorrentGetBackend) Remove(context.Context, task.TaskID, engine.RemoveOptions) (engine.RemoveResult, error) {
	return engine.RemoveResult{}, nil
}

func (f *fakeTorrentGetBackend) MovePosition(context.Context, task.TaskID, int, engine.QueueMoveOrigin) (int, error) {
	return 0, nil
}

func (f *fakeTorrentGetBackend) PatchOptions(context.Context, task.TaskID, option.TaskOptionsPatch) error {
	return nil
}

func (f *fakeTorrentGetBackend) SetTags(context.Context, task.TaskID, []task.TagName) (*task.Task, error) {
	return nil, nil
}

func (f *fakeTorrentGetBackend) MoveLocation(context.Context, task.TaskID, engine.MoveLocationRequest) (*task.Task, error) {
	return nil, nil
}

func (f *fakeTorrentGetBackend) RenamePath(context.Context, task.TaskID, engine.RenamePathRequest) (*task.Task, error) {
	return nil, nil
}

func makePrivateTorrentBlob() []byte {
	// Valid minimal v1 private torrent bencode: info{length:1000,name:"demo.mkv",piece length:16384,pieces:<20B>,private:1}.
	pieces := strings.Repeat("A", 20)
	return []byte("d8:announce29:https://pt.example/announce?k4:infod6:lengthi1000e4:name8:demo.mkv12:piece lengthi16384e6:pieces20:" + pieces + "7:privatei1eee")
}

func mustTag(t *testing.T, raw string) task.TagName {
	t.Helper()
	tag, err := task.ParseTagName(raw)
	if err != nil {
		t.Fatalf("ParseTagName(%q): %v", raw, err)
	}
	return tag
}

func mustDest(t *testing.T, raw string) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", raw, err)
	}
	return d
}

func TestTorrentGet_AllFieldsProjectionAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	dir, err := pathalg.ParseLocalDirFor("/downloads/tv", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	ihHex := "0123456789abcdef0123456789abcdef01234567"
	tk := mustBTTask(t, 1001, ihHex, task.StateActive)
	tk.Name = "Show.S01E01.1080p"
	tk.TargetDir = dir
	tk.MetaBlob = makePrivateTorrentBlob()
	tk.Tags = []task.TagName{mustTag(t, "sonarr"), mustTag(t, "tv-hd")}
	tk.QueueOrder = 3
	tk.CreatedAt = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	tk.UpdatedAt = time.Date(2026, 12, 24, 10, 5, 0, 0, time.UTC)
	tk.URIs = []string{"magnet:?xt=urn:btih:" + ihHex + "&tr=https://pt.example/announce?passkey=SECRETKEY123"}
	tk.ErrorMessage = "warn https://alice:SecretPw99@pt.example/announce?passkey=SECRETKEY123"
	tk.Files = []task.TaskFile{
		{Index: 0, RelPath: mustDest(t, "Show/ep01.mkv"), Length: 800, CompletedLength: 200, Selected: true, Priority: task.FilePriorityHigh},
		{Index: 1, RelPath: mustDest(t, "Show/sample.mkv"), Length: 200, CompletedLength: 0, Selected: false, Priority: task.FilePriorityLow},
	}
	tk.Progress = task.TaskProgress{TotalLength: 1000, CompletedLength: 400, UploadedLength: 600}
	tk.Metrics = task.TaskLiveMetrics{
		DownloadSpeed: 100, UploadSpeed: 50, Connections: 2,
		FileCompletedLengths: []int64{400, 0},
	}
	tk.Options.SeedRatio = algebraic.Some(2.5)
	st45 := mustSeedTimeDur(t, 45*time.Minute)
	tk.Options.SeedTime = algebraic.Some(st45)

	dlLim, _ := option.NewByteRate(2_000_000)
	ulLim, _ := option.NewByteRate(500)
	lastAnn := time.Date(2026, 12, 24, 10, 4, 0, 0, time.UTC)
	nextAnn := time.Date(2026, 12, 24, 10, 34, 0, 0, time.UTC)
	fb := &fakeTorrentGetBackend{
		tasks: []*task.Task{tk},
		taskOpts: map[task.TaskID]option.EffectiveTaskOptions{
			tk.ID: {
				MaxDownloadLimit: dlLim, MaxUploadLimit: ulLim,
				SeedRatio: 2.5, SeedTime: st45, SequentialDownload: true,
			},
		},
		trackers: map[task.TaskID][]engine.TrackerInfo{
			tk.ID: {{
				URL: "https://pt.example/announce/a1b2c3d4e5f60718293a4b5c6d7e8f90?passkey=SECRETKEY123", Tier: 0,
				Status: engine.TrackerStatusWorking, NumPeers: 12, NumSeeds: 8, NumLeeches: 4, NumDownloaded: 99,
				Message: "ok passkey=SECRETKEY123", LastAnnounceAt: lastAnn, NextAnnounceAt: nextAnn, AnnounceSuccess: true,
			}},
		},
		peers: map[task.TaskID][]engine.PeerInfo{
			tk.ID: {
				{IP: "198.51.100.1", Port: 51413, Seeder: true, DownloadSpeed: 100, UploadSpeed: 0, PeerChoking: false, AmChoking: true},
				{IP: "198.51.100.2", Port: 51414, Seeder: false, DownloadSpeed: 0, UploadSpeed: 50, PeerChoking: true, AmChoking: false},
			},
		},
	}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	payload := `{"method":"torrent-get","arguments":{"fields":[
		"id","hashString","name","status","totalSize","sizeWhenDone","leftUntilDone",
		"downloadedEver","uploadedEver","percentDone","recheckProgress","rateDownload","rateUpload",
		"eta","uploadRatio","downloadDir","addedDate","doneDate","isFinished","isStalled","isPrivate",
		"error","errorString","labels","queuePosition","seedRatioLimit","seedRatioMode",
		"seedIdleLimit","seedIdleMode","downloadLimit","downloadLimited","uploadLimit","uploadLimited",
		"files","fileStats","wanted","priorities","trackers","trackerStats","peers",
		"peersConnected","peersSendingToUs","peersGettingFromUs","magnetLink","sequentialDownload","fileCount"
	]}}`
	code, out := mustCallSessionRPC(t, h, payload)
	if code != http.StatusOK || out["result"] != "success" {
		t.Fatalf("torrent-get = (%d, %v)", code, out)
	}
	tor := out["arguments"].(map[string]any)["torrents"].([]any)[0].(map[string]any)
	wantScalars := map[string]any{
		"id": float64(1), "hashString": ihHex, "name": "Show.S01E01.1080p", "status": float64(4),
		"totalSize": float64(1000), "sizeWhenDone": float64(800), "leftUntilDone": float64(400),
		"downloadedEver": float64(400), "uploadedEver": float64(600), "percentDone": float64(0.5),
		"recheckProgress": float64(0), "rateDownload": float64(100), "rateUpload": float64(50),
		"eta": float64(4), "uploadRatio": float64(1.5), "downloadDir": "/downloads/tv",
		"addedDate": float64(tk.CreatedAt.Unix()), "doneDate": float64(0),
		"isFinished": false, "isStalled": false, "isPrivate": true, "error": float64(3),
		"queuePosition": float64(3), "seedRatioLimit": float64(2.5), "seedRatioMode": float64(1),
		"seedIdleLimit": float64(45), "seedIdleMode": float64(1),
		"downloadLimit": float64(2000), "downloadLimited": true, "uploadLimit": float64(1), "uploadLimited": true,
		"peersConnected": float64(2), "peersSendingToUs": float64(1), "peersGettingFromUs": float64(1),
		"sequentialDownload": true, "fileCount": float64(2),
	}
	for k, want := range wantScalars {
		if tor[k] != want {
			t.Errorf("field %q = %#v, want %#v", k, tor[k], want)
		}
	}
	assertNoLeakedSecrets(t, tor, "SECRETKEY123", "SecretPw99", "a1b2c3d4e5f60718293a4b5c6d7e8f90")
	assertFilesAndTrackersAndPeers(t, tor, lastAnn, nextAnn)
}

func assertNoLeakedSecrets(t *testing.T, tor map[string]any, secrets ...string) {
	t.Helper()
	raw := fmt.Sprint(tor["errorString"], tor["magnetLink"], tor["trackers"], tor["trackerStats"])
	for _, s := range secrets {
		if strings.Contains(raw, s) {
			t.Errorf("torrent-get leaked secret %q in %s", s, raw)
		}
	}
}

func assertFilesAndTrackersAndPeers(t *testing.T, tor map[string]any, lastAnn, nextAnn time.Time) {
	t.Helper()
	files := tor["files"].([]any)
	f0 := files[0].(map[string]any)
	if f0["name"] != "Show/ep01.mkv" || f0["bytesCompleted"] != float64(400) || f0["length"] != float64(800) {
		t.Errorf("files[0] = %v", f0)
	}
	wanted := tor["wanted"].([]any)
	prios := tor["priorities"].([]any)
	if wanted[0] != float64(1) || wanted[1] != float64(0) || prios[0] != float64(1) || prios[1] != float64(-1) {
		t.Errorf("wanted=%v prios=%v", wanted, prios)
	}
	ts0 := tor["trackerStats"].([]any)[0].(map[string]any)
	if ts0["announceState"] != float64(1) || ts0["hasAnnounced"] != true || ts0["lastAnnounceSucceeded"] != true ||
		ts0["lastAnnounceTime"] != float64(lastAnn.Unix()) || ts0["nextAnnounceTime"] != float64(nextAnn.Unix()) ||
		ts0["seederCount"] != float64(8) || ts0["leecherCount"] != float64(4) || ts0["lastAnnouncePeerCount"] != float64(12) {
		t.Errorf("trackerStats[0] = %v", ts0)
	}
	p0 := tor["peers"].([]any)[0].(map[string]any)
	if p0["address"] != "198.51.100.1" || p0["isDownloadingFrom"] != true || p0["progress"] != float64(1) {
		t.Errorf("peers[0] = %v", p0)
	}
	labels := tor["labels"].([]any)
	if len(labels) != 2 || labels[0] != "sonarr" || labels[1] != "tv-hd" {
		t.Errorf("labels = %v", labels)
	}
}

func TestTorrentGet_LazyFetchingAvoidsNPlusOne(t *testing.T) {
	defer goleak.VerifyNone(t)

	tk := mustBTTask(t, 10, strings.Repeat("a", 40), task.StateActive)
	tk.Metrics.Connections = 5
	fb := &fakeTorrentGetBackend{tasks: []*task.Task{tk}}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// Lightweight poll must make ZERO option/tracker/peer calls.
	_, out := mustCallSessionRPC(t, h, `{"method":"torrent-get","arguments":{"fields":["id","hashString","name","status","percentDone","leftUntilDone","isFinished","peersConnected"]}}`)
	if out["result"] != "success" {
		t.Fatalf("lightweight poll = %v", out)
	}
	if fb.optsCalls != 0 || fb.trCalls != 0 || fb.peersCalls != 0 {
		t.Fatalf("lightweight poll triggered lazy fetches: opts=%d tr=%d peers=%d", fb.optsCalls, fb.trCalls, fb.peersCalls)
	}
	tor := out["arguments"].(map[string]any)["torrents"].([]any)[0].(map[string]any)
	if tor["peersConnected"] != float64(5) || len(tor) != 8 {
		t.Fatalf("lightweight projection = %v", tor)
	}

	// Requesting only option field fetches only EffectiveOptions.
	_, _ = mustCallSessionRPC(t, h, `{"method":"torrent-get","arguments":{"fields":["id","seedRatioLimit"]}}`)
	if fb.optsCalls != 1 || fb.trCalls != 0 || fb.peersCalls != 0 {
		t.Fatalf("option-only poll calls: opts=%d tr=%d peers=%d", fb.optsCalls, fb.trCalls, fb.peersCalls)
	}
	// Requesting only trackerStats fetches only Trackers.
	_, _ = mustCallSessionRPC(t, h, `{"method":"torrent-get","arguments":{"fields":["id","trackerStats"]}}`)
	if fb.optsCalls != 1 || fb.trCalls != 1 || fb.peersCalls != 0 {
		t.Fatalf("tracker-only poll calls: opts=%d tr=%d peers=%d", fb.optsCalls, fb.trCalls, fb.peersCalls)
	}
	// Requesting only peersSendingToUs fetches only Peers.
	_, _ = mustCallSessionRPC(t, h, `{"method":"torrent-get","arguments":{"fields":["id","peersSendingToUs"]}}`)
	if fb.optsCalls != 1 || fb.trCalls != 1 || fb.peersCalls != 1 {
		t.Fatalf("peer-only poll calls: opts=%d tr=%d peers=%d", fb.optsCalls, fb.trCalls, fb.peersCalls)
	}
}

func TestTorrentGet_AllStatusesAndFinalizingSafety(t *testing.T) {
	defer goleak.VerifyNone(t)

	doneAt := algebraic.Some(time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC))
	cases := []struct {
		name         string
		state        task.TaskStateKind
		completedAt  algebraic.Option[time.Time]
		completedLen int64
		verifiedLen  int64
		wantStatus   int
		wantFinished bool
		wantPctLt1   bool
		wantLeftGt0  bool
	}{
		{"paused-dl", task.StatePaused, algebraic.None[time.Time](), 500, 0, 0, false, true, true},
		{"paused-done", task.StatePaused, doneAt, 1000, 0, 0, true, false, false},
		{"completed", task.StateCompleted, doneAt, 1000, 0, 0, true, false, false},
		{"error", task.StateError, algebraic.None[time.Time](), 200, 0, 0, false, true, true},
		{"verifying", task.StateVerifying, algebraic.None[time.Time](), 1000, 500, 2, false, false, false},
		{"pending-dl", task.StatePending, algebraic.None[time.Time](), 0, 0, 3, false, true, true},
		{"pending-up", task.StatePending, doneAt, 1000, 0, 5, false, false, false},
		{"resolving", task.StateResolving, algebraic.None[time.Time](), 0, 0, 4, false, true, true},
		{"active", task.StateActive, algebraic.None[time.Time](), 500, 0, 4, false, true, true},
		{"finalizing-full-bytes", task.StateFinalizing, algebraic.None[time.Time](), 1000, 0, 4, false, true, true},
		{"seeding", task.StateSeeding, doneAt, 1000, 0, 6, false, false, false},
	}

	tasks := make([]*task.Task, len(cases))
	for i, tc := range cases {
		tk := mustBTTask(t, int64(i+1), fmt.Sprintf("%040x", i+1), tc.state)
		tk.CompletedAt = tc.completedAt
		tk.Progress = task.TaskProgress{TotalLength: 1000, CompletedLength: tc.completedLen}
		tk.Metrics = task.TaskLiveMetrics{VerifiedLength: tc.verifiedLen}
		tasks[i] = tk
	}
	h, err := newHandlerWithBackend(Config{}, &fakeTorrentGetBackend{tasks: tasks})
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	_, out := mustCallSessionRPC(t, h, `{"method":"torrent-get","arguments":{"fields":["id","status","percentDone","leftUntilDone","isFinished","recheckProgress","isStalled"]}}`)
	list := out["arguments"].(map[string]any)["torrents"].([]any)
	for i, tc := range cases {
		tor := list[i].(map[string]any)
		if tor["status"] != float64(tc.wantStatus) || tor["isFinished"] != tc.wantFinished {
			t.Errorf("%s: status=%v finished=%v, want (%d, %v)", tc.name, tor["status"], tor["isFinished"], tc.wantStatus, tc.wantFinished)
		}
		pct, left := tor["percentDone"].(float64), tor["leftUntilDone"].(float64)
		if tc.wantPctLt1 && pct >= 1.0 {
			t.Errorf("%s: percentDone=%v must be < 1.0", tc.name, pct)
		}
		if !tc.wantPctLt1 && pct != 1.0 {
			t.Errorf("%s: percentDone=%v, want 1.0", tc.name, pct)
		}
		if tc.wantLeftGt0 && left <= 0 {
			t.Errorf("%s: leftUntilDone=%v must be > 0", tc.name, left)
		}
		if !tc.wantLeftGt0 && left != 0 {
			t.Errorf("%s: leftUntilDone=%v, want 0", tc.name, left)
		}
		if tc.state == task.StateVerifying && tor["recheckProgress"] != float64(0.5) {
			t.Errorf("verifying recheckProgress = %v, want 0.5", tor["recheckProgress"])
		}
	}
}

func TestTorrentGet_IDsRecentlyActiveBTOnlyAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	h1, h2 := strings.Repeat("1", 40), strings.Repeat("2", 40)
	t1 := mustBTTask(t, 10, h1, task.StateActive)
	t2 := mustBTTask(t, 20, h2, task.StateSeeding)
	tRem := mustBTTask(t, 30, strings.Repeat("3", 40), task.StateRemoved)
	tHTTP := mustBTTask(t, 40, "", task.StateActive)
	tHTTP.Protocol = task.ProtocolHTTP

	fb := &fakeTorrentGetBackend{tasks: []*task.Task{t1, t2, tRem, tHTTP}}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// Default (omitted ids): only 2 BT tasks, no "removed" key.
	_, out := mustCallSessionRPC(t, h, `{"method":"torrent-get","arguments":{"fields":["id","hashString"]}}`)
	args := out["arguments"].(map[string]any)
	if len(args["torrents"].([]any)) != 2 {
		t.Fatalf("expected 2 BT tasks, got %v", args["torrents"])
	}
	if _, hasRemoved := args["removed"]; hasRemoved {
		t.Fatalf("omitted ids must not include removed key")
	}

	// "recently-active" includes "removed": [].
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-get","arguments":{"ids":"recently-active","fields":["id"]}}`)
	args = out["arguments"].(map[string]any)
	if len(args["torrents"].([]any)) != 2 {
		t.Fatalf("recently-active torrents = %v", args["torrents"])
	}
	rem, ok := args["removed"].([]any)
	if !ok || len(rem) != 0 {
		t.Fatalf("recently-active removed = %#v, want []", args["removed"])
	}

	// Mixed int32 + case-insensitive hashString filtering.
	_, out = mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"torrent-get","arguments":{"ids":[%q, 1],"fields":["id","hashString"]}}`, strings.ToUpper(h2)))
	list := out["arguments"].(map[string]any)["torrents"].([]any)
	if len(list) != 2 || list[0].(map[string]any)["hashString"] != h2 || list[1].(map[string]any)["id"] != float64(1) {
		t.Fatalf("filtered list = %v", list)
	}

	// Missing fields / unsupported format fail closed.
	_, errOut := mustCallSessionRPC(t, h, `{"method":"torrent-get","arguments":{}}`)
	if !strings.HasPrefix(errOut["result"].(string), "bad request:") {
		t.Fatalf("missing fields = %v", errOut)
	}
	_, errOut = mustCallSessionRPC(t, h, `{"method":"torrent-get","arguments":{"fields":["id"],"format":"table"}}`)
	if !strings.HasPrefix(errOut["result"].(string), "bad request:") {
		t.Fatalf("table format = %v", errOut)
	}

	// Concurrent ErrNotFound on lazy fetch degrades gracefully; ErrEngineClosed propagates.
	fb.optsErr, fb.trackersErr, fb.peersErr = engine.ErrNotFound, engine.ErrNotFound, engine.ErrNotFound
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-get","arguments":{"ids":[1],"fields":["id","seedRatioLimit","trackers","peers"]}}`)
	if out["result"] != "success" {
		t.Fatalf("ErrNotFound lazy fetch should degrade cleanly, got %v", out)
	}
	fb.trackersErr = engine.ErrEngineClosed
	_, errOut = mustCallSessionRPC(t, h, `{"method":"torrent-get","arguments":{"ids":[1],"fields":["id","trackers"]}}`)
	if !strings.HasPrefix(errOut["result"].(string), "engine closed:") {
		t.Fatalf("ErrEngineClosed = %v", errOut)
	}
}

func TestTorrentGet_SeedRatioSeedTimeAndErrorKindFallback(t *testing.T) {
	defer goleak.VerifyNone(t)

	tGlobalUnlim := mustBTTask(t, 1, fmt.Sprintf("%040x", 1), task.StateSeeding)
	tGlobalSub := mustBTTask(t, 2, fmt.Sprintf("%040x", 2), task.StateSeeding)
	tZero := mustBTTask(t, 3, fmt.Sprintf("%040x", 3), task.StateSeeding)
	tZero.Options.SeedRatio = algebraic.Some(0.0)
	stZero := mustSeedTimeDur(t, 0)
	tZero.Options.SeedTime = algebraic.Some(stZero)
	tSubMin := mustBTTask(t, 4, fmt.Sprintf("%040x", 4), task.StateSeeding)
	tSubMin.Options.SeedRatio = algebraic.Some(1.75)
	stSub := mustSeedTimeDur(t, 20*time.Second)
	tSubMin.Options.SeedTime = algebraic.Some(stSub)
	tHours := mustBTTask(t, 5, fmt.Sprintf("%040x", 5), task.StateSeeding)
	stHours := mustSeedTimeDur(t, 120*time.Minute)
	tHours.Options.SeedTime = algebraic.Some(stHours)
	tTaskUnlim := mustBTTask(t, 6, fmt.Sprintf("%040x", 6), task.StateError)
	tTaskUnlim.Options.SeedTime = algebraic.Some(option.SeedTimeUnlimited())
	tTaskUnlim.ErrorKind = task.ErrorDiskIO // empty ErrorMessage -> falls back to ErrorKind.String()

	fb := &fakeTorrentGetBackend{
		tasks: []*task.Task{tGlobalUnlim, tGlobalSub, tZero, tSubMin, tHours, tTaskUnlim},
		taskOpts: map[task.TaskID]option.EffectiveTaskOptions{
			tGlobalUnlim.ID: {SeedRatio: 1.0, SeedTime: option.SeedTimeUnlimited()},
			tGlobalSub.ID:   {SeedRatio: 2.0, SeedTime: mustSeedTimeDur(t, 30*time.Second)},
			tZero.ID:        {SeedRatio: 0.0, SeedTime: stZero},
			tSubMin.ID:      {SeedRatio: 1.75, SeedTime: stSub},
			tHours.ID:       {SeedRatio: 1.0, SeedTime: stHours},
			tTaskUnlim.ID:   {SeedRatio: 1.0, SeedTime: option.SeedTimeUnlimited()},
		},
	}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	_, out := mustCallSessionRPC(t, h, `{"method":"torrent-get","arguments":{"fields":["id","seedRatioMode","seedRatioLimit","seedIdleMode","seedIdleLimit","error","errorString"]}}`)
	list := out["arguments"].(map[string]any)["torrents"].([]any)
	want := []struct {
		rMode  int
		rLim   float64
		iMode  int
		iLim   int64
		errNum int
		errStr string
	}{
		{0, 1.0, 0, 0, 0, ""},
		{0, 2.0, 0, 1, 0, ""},
		{2, 0.0, 1, 0, 0, ""},
		{1, 1.75, 1, 1, 0, ""},
		{0, 1.0, 1, 120, 0, ""},
		{0, 1.0, 2, 0, 3, "disk_io"},
	}
	for i, w := range want {
		tor := list[i].(map[string]any)
		if tor["seedRatioMode"] != float64(w.rMode) || tor["seedRatioLimit"] != w.rLim ||
			tor["seedIdleMode"] != float64(w.iMode) || tor["seedIdleLimit"] != float64(w.iLim) ||
			tor["error"] != float64(w.errNum) || tor["errorString"] != w.errStr {
			t.Errorf("case %d = %v, want %+v", i, tor, w)
		}
	}
}
