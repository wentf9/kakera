package transmission

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"go.uber.org/goleak"
)

type posCall struct {
	gid task.GID
	pos int
	how engine.PositionHow
}

type removeCall struct {
	gid  task.GID
	opts engine.RemoveOptions
}

type fakeActionsBackend struct {
	mu             sync.Mutex
	tasks          []*task.Task
	addTorrentReqs []engine.AddTorrentRequest
	addURIReqs     []engine.AddURIRequest
	addResult      *task.Task
	addErr         error
	prioCalls      map[task.GID]map[int]int
	prioErr        error
	pausedGIDs     []task.GID
	unpausedGIDs   []task.GID
	recheckGIDs    []task.GID
	reannounceGIDs []task.GID
	removeCalls    []removeCall
	posCalls       []posCall
	pauseErrByGID  map[task.GID]error
	unpauseErrBy   map[task.GID]error
	recheckErrBy   map[task.GID]error
	reannErrBy     map[task.GID]error
	removeErrBy    map[task.GID]error
	posErrBy       map[task.GID]error
}

func (f *fakeActionsBackend) IsValid() bool { return true }

func (f *fakeActionsBackend) Search(_ context.Context, _ engine.TaskFilter) (engine.SearchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return engine.SearchResult{Items: slices.Clone(f.tasks), Total: len(f.tasks)}, nil
}

func (f *fakeActionsBackend) GetEffectiveGlobalOptions(context.Context) (engine.GlobalOptionsSnapshot, error) {
	return engine.GlobalOptionsSnapshot{}, nil
}

func (f *fakeActionsBackend) ChangeGlobalOption(context.Context, option.GlobalOptionLayer) error {
	return nil
}

func (f *fakeActionsBackend) GetTaskOption(context.Context, task.GID) (option.EffectiveTaskOptions, error) {
	return option.EffectiveTaskOptions{}, nil
}

func (f *fakeActionsBackend) Trackers(context.Context, task.GID) ([]engine.TrackerInfo, error) {
	return nil, nil
}

func (f *fakeActionsBackend) Peers(context.Context, task.GID) ([]engine.PeerInfo, error) {
	return nil, nil
}

func (f *fakeActionsBackend) AddTorrent(_ context.Context, req engine.AddTorrentRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addTorrentReqs = append(f.addTorrentReqs, req)
	if f.addErr != nil {
		return nil, f.addErr
	}
	return f.addResult, nil
}

func (f *fakeActionsBackend) AddURI(_ context.Context, req engine.AddURIRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addURIReqs = append(f.addURIReqs, req)
	if f.addErr != nil {
		return nil, f.addErr
	}
	return f.addResult, nil
}

func (f *fakeActionsBackend) SetFilePriorities(_ context.Context, gid task.GID, priorities map[int]int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prioErr != nil {
		return f.prioErr
	}
	if f.prioCalls == nil {
		f.prioCalls = make(map[task.GID]map[int]int)
	}
	f.prioCalls[gid] = priorities
	return nil
}

func (f *fakeActionsBackend) Pause(_ context.Context, gid task.GID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pausedGIDs = append(f.pausedGIDs, gid)
	return f.pauseErrByGID[gid]
}

func (f *fakeActionsBackend) Unpause(_ context.Context, gid task.GID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unpausedGIDs = append(f.unpausedGIDs, gid)
	return f.unpauseErrBy[gid]
}

func (f *fakeActionsBackend) Recheck(_ context.Context, gid task.GID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recheckGIDs = append(f.recheckGIDs, gid)
	return f.recheckErrBy[gid]
}

func (f *fakeActionsBackend) Reannounce(_ context.Context, gid task.GID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reannounceGIDs = append(f.reannounceGIDs, gid)
	return f.reannErrBy[gid]
}

func (f *fakeActionsBackend) RemoveWithOptions(_ context.Context, gid task.GID, opts engine.RemoveOptions) (engine.RemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeCalls = append(f.removeCalls, removeCall{gid: gid, opts: opts})
	return engine.RemoveResult{}, f.removeErrBy[gid]
}

func (f *fakeActionsBackend) ChangePosition(_ context.Context, gid task.GID, pos int, how engine.PositionHow) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posCalls = append(f.posCalls, posCall{gid: gid, pos: pos, how: how})
	return pos, f.posErrBy[gid]
}

func (f *fakeActionsBackend) ChangeTaskOption(context.Context, task.GID, option.TaskOptionLayer) error {
	return nil
}

func (f *fakeActionsBackend) SetTags(context.Context, task.GID, []task.TagName) (*task.Task, error) {
	return nil, nil
}

func (f *fakeActionsBackend) MoveLocation(context.Context, task.GID, engine.MoveLocationRequest) (*task.Task, error) {
	return nil, nil
}

func (f *fakeActionsBackend) RenamePath(context.Context, task.GID, engine.RenamePathRequest) (*task.Task, error) {
	return nil, nil
}

func makeMultiFileTorrentBlob() []byte {
	// Valid 3-file v1 torrent bencode: files a.mkv, b.nfo, c.srt.
	pieces := strings.Repeat("B", 20)
	return []byte("d4:infod5:filesld6:lengthi500e4:pathl5:a.mkveed6:lengthi100e4:pathl5:b.nfoeed6:lengthi200e4:pathl5:c.srteee4:name4:Pack12:piece lengthi16384e6:pieces20:" + pieces + "ee")
}

func TestTorrentAdd_MetainfoMagnetHTTPFetchAndOptions(t *testing.T) {
	defer goleak.VerifyNone(t)

	blob := makeMultiFileTorrentBlob()
	meta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	ihHex := strings.ToLower(meta.InfoHash.String())
	added := mustBTTask(t, 501, ihHex, task.StatePaused)
	added.Name = "Pack"
	added.Files = []task.TaskFile{
		{Index: 1, RelPath: mustDest(t, "Pack/a.mkv"), Length: 500, Selected: true},
		{Index: 2, RelPath: mustDest(t, "Pack/b.nfo"), Length: 100, Selected: false},
		{Index: 3, RelPath: mustDest(t, "Pack/c.srt"), Length: 200, Selected: true},
	}

	var fetchedURL string
	fb := &fakeActionsBackend{addResult: added}
	h, err := newHandlerWithBackend(Config{
		TorrentFetcher: func(_ context.Context, rawURL, _ string) ([]byte, error) {
			fetchedURL = rawURL
			return blob, nil
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// 1. Base64 metainfo with download-dir, paused, labels, files-wanted/unwanted, and priorities.
	b64 := base64.StdEncoding.EncodeToString(blob)
	payload := fmt.Sprintf(`{"method":"torrent-add","arguments":{
		"metainfo":%q,"download-dir":"/downloads/tv","paused":true,
		"labels":["sonarr","tv-hd","sonarr"],
		"files-wanted":[0,2],"files-unwanted":[1],
		"priority-high":[0],"priority-low":[1],"priority-normal":[2]
	}}`, b64)
	code, out := mustCallSessionRPC(t, h, payload)
	if code != http.StatusOK || out["result"] != "success" {
		t.Fatalf("torrent-add metainfo = (%d, %v)", code, out)
	}
	addedDTO := out["arguments"].(map[string]any)["torrent-added"].(map[string]any)
	if addedDTO["id"] != float64(1) || addedDTO["hashString"] != ihHex || addedDTO["name"] != "Pack" {
		t.Fatalf("torrent-added DTO = %v", addedDTO)
	}
	req := fb.addTorrentReqs[0]
	if d, _ := req.Options.Dir.Get(); d != "/downloads/tv" || !req.Paused || len(req.Tags) != 2 {
		t.Fatalf("AddTorrent req = %+v", req)
	}
	if sel, ok := req.Options.SelectFile.Get(); !ok || sel.String() != "1,3" {
		t.Fatalf("SelectFile = (%v, %v), want 1,3", sel, ok)
	}
	prios := fb.prioCalls[added.GID]
	if prios[1] != task.FilePriorityHigh || prios[2] != task.FilePriorityLow || prios[3] != task.FilePriorityNormal {
		t.Fatalf("SetFilePriorities = %v", prios)
	}

	// 2. Magnet URI filename -> AddURI.
	magHash := "0123456789abcdef0123456789abcdef01234567"
	magTask := mustBTTask(t, 502, magHash, task.StateResolving)
	magTask.Name = "MagnetShow"
	fb.addResult = magTask
	_, out = mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"torrent-add","arguments":{"filename":"magnet:?xt=urn:btih:%s&dn=MagnetShow","files-wanted":[0,2]}}`, magHash))
	if out["result"] != "success" || len(fb.addURIReqs) != 1 {
		t.Fatalf("magnet add = (%v, uriReqs=%d)", out, len(fb.addURIReqs))
	}
	if sel, ok := fb.addURIReqs[0].Options.SelectFile.Get(); !ok || sel.String() != "1,3" {
		t.Fatalf("magnet SelectFile = (%v, %v), want 1,3", sel, ok)
	}

	// 3. HTTP(S) .torrent URL -> TorrentFetcher -> AddTorrent.
	fb.addResult = added
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-add","arguments":{"filename":"https://indexer.example/dl/123.torrent","files-unwanted":[1]}}`)
	if out["result"] != "success" || fetchedURL != "https://indexer.example/dl/123.torrent" || len(fb.addTorrentReqs) != 2 {
		t.Fatalf("http torrent add = (%v, url=%q, count=%d)", out, fetchedURL, len(fb.addTorrentReqs))
	}
	if sel, ok := fb.addTorrentReqs[1].Options.SelectFile.Get(); !ok || sel.String() != "1,3" {
		t.Fatalf("files-unwanted only SelectFile = (%v, %v), want 1,3", sel, ok)
	}
}

func TestTorrentAdd_DuplicateAndValidationErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	blob := makeMultiFileTorrentBlob()
	meta, _ := task.ParseTorrentMeta(blob)
	ihHex := strings.ToLower(meta.InfoHash.String())
	existing := mustBTTask(t, 100, ihHex, task.StateSeeding)
	existing.Name = "Existing.Pack"

	fb := &fakeActionsBackend{tasks: []*task.Task{existing}, addErr: engine.ErrDuplicateTask}
	h, err := newHandlerWithBackend(Config{
		TorrentFetcher: func(_ context.Context, _ string, _ string) ([]byte, error) {
			return nil, fmt.Errorf("%w: fetch https://pt.example/dl?passkey=LEAK999 failed", engine.ErrRemoteTransient)
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// Duplicate via metainfo returns result:"success" with torrent-duplicate.
	b64 := base64.StdEncoding.EncodeToString(blob)
	_, out := mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"torrent-add","arguments":{"metainfo":%q}}`, b64))
	if out["result"] != "success" {
		t.Fatalf("duplicate metainfo result = %v", out)
	}
	dup := out["arguments"].(map[string]any)["torrent-duplicate"].(map[string]any)
	if dup["id"] != float64(1) || dup["hashString"] != ihHex || dup["name"] != "Existing.Pack" {
		t.Fatalf("torrent-duplicate = %v", dup)
	}

	// Duplicate via magnet URI also resolves existing task.
	_, out = mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"torrent-add","arguments":{"filename":"magnet:?xt=urn:btih:%s"}}`, ihHex))
	if out["result"] != "success" || out["arguments"].(map[string]any)["torrent-duplicate"] == nil {
		t.Fatalf("duplicate magnet = %v", out)
	}

	// Duplicate when task already purged falls back to duplicate task error.
	fb.tasks = nil
	_, out = mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"torrent-add","arguments":{"metainfo":%q}}`, b64))
	if !strings.HasPrefix(out["result"].(string), "duplicate task:") {
		t.Fatalf("purged duplicate fallback = %v", out)
	}

	// HTTP fetch error redacts passkey.
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-add","arguments":{"filename":"https://pt.example/dl.torrent"}}`)
	if !strings.HasPrefix(out["result"].(string), "transient remote error:") || strings.Contains(out["result"].(string), "LEAK999") {
		t.Fatalf("fetch error = %q", out["result"])
	}

	// Validation & scheme rejections.
	for _, tc := range []struct {
		payload string
		prefix  string
	}{
		{`{"method":"torrent-add","arguments":{}}`, "bad request:"},
		{fmt.Sprintf(`{"method":"torrent-add","arguments":{"metainfo":%q,"filename":"magnet:?xt=urn:btih:%s"}}`, b64, ihHex), "bad request:"},
		{`{"method":"torrent-add","arguments":{"metainfo":"!!!not-b64!!!"}}`, "bad request:"},
		{`{"method":"torrent-add","arguments":{"metainfo":"bm90LWJlbmNvZGU="}}`, "invalid option:"},
		{`{"method":"torrent-add","arguments":{"filename":"file:///etc/passwd"}}`, "unsupported protocol:"},
		{`{"method":"torrent-add","arguments":{"filename":"/local/path.torrent"}}`, "unsupported protocol:"},
		{fmt.Sprintf(`{"method":"torrent-add","arguments":{"metainfo":%q,"files-wanted":[99]}}`, b64), "bad request:"},
		{fmt.Sprintf(`{"method":"torrent-add","arguments":{"metainfo":%q,"files-unwanted":[0,1,2]}}`, b64), "bad request:"},
		{fmt.Sprintf(`{"method":"torrent-add","arguments":{"metainfo":%q,"priority-high":[-1]}}`, b64), "bad request:"},
		{fmt.Sprintf(`{"method":"torrent-add","arguments":{"metainfo":%q,"labels":["bad,comma"]}}`, b64), "bad request:"},
	} {
		_, errOut := mustCallSessionRPC(t, h, tc.payload)
		if !strings.HasPrefix(errOut["result"].(string), tc.prefix) {
			t.Errorf("payload %s => %q, want prefix %q", tc.payload, errOut["result"], tc.prefix)
		}
	}

	// Nil TorrentFetcher rejects HTTP URL cleanly.
	hNoFetch, _ := newHandlerWithBackend(Config{}, fb)
	_, errOut := mustCallSessionRPC(t, hNoFetch, `{"method":"torrent-add","arguments":{"filename":"https://pt.example/a.torrent"}}`)
	if !strings.HasPrefix(errOut["result"].(string), "bad request:") {
		t.Fatalf("nil fetcher = %q", errOut["result"])
	}
}

func TestTorrentLifecycle_StartStopVerifyReannounce(t *testing.T) {
	defer goleak.VerifyNone(t)

	t1 := mustBTTask(t, 1, fmt.Sprintf("%040x", 1), task.StatePaused)
	t2 := mustBTTask(t, 2, fmt.Sprintf("%040x", 2), task.StateActive)
	fb := &fakeActionsBackend{
		tasks:         []*task.Task{t1, t2},
		unpauseErrBy:  map[task.GID]error{t2.GID: engine.ErrIllegalState},
		pauseErrByGID: map[task.GID]error{t1.GID: engine.ErrIllegalState},
		reannErrBy:    map[task.GID]error{t1.GID: engine.ErrIllegalState},
	}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	for _, method := range []string{"torrent-start", "torrent-start-now", "torrent-stop", "torrent-verify", "torrent-reannounce"} {
		_, out := mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":%q}`, method))
		if out["result"] != "success" {
			t.Fatalf("%s result = %v, want success", method, out)
		}
	}
	if len(fb.unpausedGIDs) != 4 || len(fb.pausedGIDs) != 2 || len(fb.recheckGIDs) != 2 || len(fb.reannounceGIDs) != 2 {
		t.Fatalf("call counts: unpause=%d pause=%d recheck=%d reann=%d",
			len(fb.unpausedGIDs), len(fb.pausedGIDs), len(fb.recheckGIDs), len(fb.reannounceGIDs))
	}

	// torrent-verify must NOT swallow ErrIllegalState; fatal/not-interruptible errors always surface.
	fb.recheckErrBy = map[task.GID]error{t1.GID: engine.ErrIllegalState}
	_, out := mustCallSessionRPC(t, h, `{"method":"torrent-verify","arguments":{"ids":[1]}}`)
	if !strings.HasPrefix(out["result"].(string), "illegal state:") {
		t.Fatalf("torrent-verify ErrIllegalState = %q", out["result"])
	}
	fb.pauseErrByGID[t2.GID] = engine.ErrNotInterruptible
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-stop","arguments":{"ids":[2]}}`)
	if !strings.HasPrefix(out["result"].(string), "operation not interruptible:") {
		t.Fatalf("torrent-stop ErrNotInterruptible = %q", out["result"])
	}
	fb.unpauseErrBy[t1.GID] = engine.ErrEngineClosed
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-start","arguments":{"ids":[1]}}`)
	if !strings.HasPrefix(out["result"].(string), "engine closed:") {
		t.Fatalf("torrent-start ErrEngineClosed = %q", out["result"])
	}
}

func TestTorrentRemove_DeleteLocalDataAndIDPruning(t *testing.T) {
	defer goleak.VerifyNone(t)

	t1 := mustBTTask(t, 1, fmt.Sprintf("%040x", 1), task.StateSeeding)
	t2 := mustBTTask(t, 2, fmt.Sprintf("%040x", 2), task.StatePaused)
	t3 := mustBTTask(t, 3, fmt.Sprintf("%040x", 3), task.StateFinalizing)
	fb := &fakeActionsBackend{
		tasks:       []*task.Task{t1, t2, t3},
		removeErrBy: map[task.GID]error{t3.GID: engine.ErrNotInterruptible},
	}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	h.ids.Sync(fb.tasks)

	// Remove t1 with delete-local-data: true -> Force/Purge/DeleteFiles all true, t1 pruned from IDMap.
	_, out := mustCallSessionRPC(t, h, `{"method":"torrent-remove","arguments":{"ids":[1],"delete-local-data":true}}`)
	if out["result"] != "success" || len(fb.removeCalls) != 1 {
		t.Fatalf("remove t1 = (%v, calls=%d)", out, len(fb.removeCalls))
	}
	wantOpts := engine.RemoveOptions{Force: true, Purge: true, DeleteFiles: true}
	if fb.removeCalls[0].gid != t1.GID || fb.removeCalls[0].opts != wantOpts {
		t.Fatalf("removeCalls[0] = %+v, want %+v", fb.removeCalls[0], wantOpts)
	}
	if _, ok := h.ids.ID(t1.GID); ok {
		t.Fatalf("removed t1 GID still in IDMap")
	}

	// Remove t2 (delete-local-data: false) + t3 (ErrNotInterruptible): t2 still pruned, error surfaced.
	fb.tasks = []*task.Task{t2, t3}
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-remove","arguments":{"ids":[2,3],"delete-local-data":false}}`)
	if !strings.HasPrefix(out["result"].(string), "operation not interruptible:") {
		t.Fatalf("remove t2+t3 = %q", out["result"])
	}
	if fb.removeCalls[1].opts.DeleteFiles {
		t.Fatalf("t2 DeleteFiles should be false")
	}
	if _, ok := h.ids.ID(t2.GID); ok {
		t.Fatalf("successfully removed t2 should have been pruned even when t3 errored")
	}
	if _, ok := h.ids.ID(t3.GID); !ok {
		t.Fatalf("unremoved t3 should remain in IDMap")
	}
}

func TestQueueMove_DirectionsOrderingAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	t1 := mustBTTask(t, 1, fmt.Sprintf("%040x", 1), task.StatePending)
	t1.QueueOrder = 10
	t2 := mustBTTask(t, 2, fmt.Sprintf("%040x", 2), task.StatePending)
	t2.QueueOrder = 20
	t3 := mustBTTask(t, 3, fmt.Sprintf("%040x", 3), task.StateActive)
	t3.QueueOrder = 30
	fb := &fakeActionsBackend{
		tasks:    []*task.Task{t1, t2, t3},
		posErrBy: map[task.GID]error{t3.GID: engine.ErrIllegalState},
	}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	for _, tc := range []struct {
		method    string
		wantPos   int
		wantHow   engine.PositionHow
		wantFirst task.GID
	}{
		{"queue-move-top", 0, engine.PositionSet, t2.GID},
		{"queue-move-up", -1, engine.PositionCur, t1.GID},
		{"queue-move-down", 1, engine.PositionCur, t2.GID},
		{"queue-move-bottom", 0, engine.PositionEnd, t1.GID},
	} {
		fb.posCalls = nil
		_, out := mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":%q,"arguments":{"ids":[1,2]}}`, tc.method))
		if out["result"] != "success" || len(fb.posCalls) != 2 {
			t.Fatalf("%s = (%v, calls=%v)", tc.method, out, fb.posCalls)
		}
		if fb.posCalls[0].gid != tc.wantFirst || fb.posCalls[0].pos != tc.wantPos || fb.posCalls[0].how != tc.wantHow {
			t.Fatalf("%s first call = %+v, want gid=%s pos=%d how=%v", tc.method, fb.posCalls[0], tc.wantFirst, tc.wantPos, tc.wantHow)
		}
	}

	// Active task ErrIllegalState is skipped quietly; ErrEngineClosed propagates.
	_, out := mustCallSessionRPC(t, h, `{"method":"queue-move-top","arguments":{"ids":[3]}}`)
	if out["result"] != "success" {
		t.Fatalf("queue-move-top on active task = %v, want success", out)
	}
	fb.posErrBy[t1.GID] = engine.ErrEngineClosed
	_, out = mustCallSessionRPC(t, h, `{"method":"queue-move-bottom","arguments":{"ids":[1]}}`)
	if !strings.HasPrefix(out["result"].(string), "engine closed:") {
		t.Fatalf("queue-move-bottom ErrEngineClosed = %q", out["result"])
	}
}
