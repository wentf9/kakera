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
	id     task.TaskID
	pos    int
	origin engine.QueueMoveOrigin
}

type removeCall struct {
	id   task.TaskID
	opts engine.RemoveOptions
}

type fakeActionsBackend struct {
	mu             sync.Mutex
	tasks          []*task.Task
	searchCalls    int
	findCalls      int
	addTorrentReqs []engine.AddTorrentRequest
	addURIReqs     []engine.AddURIRequest
	addResult      *task.Task
	addErr         error
	prioCalls      map[task.TaskID]map[int]int
	prioErr        error
	pausedIDs      []task.TaskID
	resumedIDs     []task.TaskID
	recheckIDs     []task.TaskID
	reannounceIDs  []task.TaskID
	removeCalls    []removeCall
	posCalls       []posCall
	pauseErrByID   map[task.TaskID]error
	resumeErrBy    map[task.TaskID]error
	recheckErrBy   map[task.TaskID]error
	reannErrBy     map[task.TaskID]error
	removeErrBy    map[task.TaskID]error
	posErrBy       map[task.TaskID]error
}

func (f *fakeActionsBackend) IsValid() bool { return true }

func (f *fakeActionsBackend) Search(_ context.Context, _ engine.TaskFilter) (engine.SearchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searchCalls++
	return engine.SearchResult{Items: slices.Clone(f.tasks), Total: len(f.tasks)}, nil
}

func (f *fakeActionsBackend) Get(_ context.Context, id task.TaskID) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.tasks {
		if t != nil && t.ID == id {
			return t, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeActionsBackend) FindByInfoHash(_ context.Context, ih task.InfoHash) ([]*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.findCalls++
	var out []*task.Task
	for _, t := range f.tasks {
		if t != nil {
			if tih, ok := t.InfoHash.Get(); ok && tih == ih {
				out = append(out, t)
			}
		}
	}
	return out, nil
}

func (f *fakeActionsBackend) GlobalOptions(context.Context) (engine.GlobalRuntimeSnapshot, error) {
	return engine.GlobalRuntimeSnapshot{}, nil
}

func (f *fakeActionsBackend) GlobalStat(context.Context) (engine.GlobalStat, error) {
	return engine.GlobalStat{}, nil
}

func (f *fakeActionsBackend) EffectiveOptions(context.Context, task.TaskID) (option.EffectiveTaskOptions, error) {
	return option.EffectiveTaskOptions{}, nil
}

func (f *fakeActionsBackend) Trackers(context.Context, task.TaskID) ([]engine.TrackerInfo, error) {
	return nil, nil
}

func (f *fakeActionsBackend) Peers(context.Context, task.TaskID) ([]engine.PeerInfo, error) {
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

func (f *fakeActionsBackend) SetFilePriorities(_ context.Context, id task.TaskID, priorities map[int]int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prioErr != nil {
		return f.prioErr
	}
	if f.prioCalls == nil {
		f.prioCalls = make(map[task.TaskID]map[int]int)
	}
	f.prioCalls[id] = priorities
	return nil
}

func (f *fakeActionsBackend) Pause(_ context.Context, id task.TaskID, _ engine.PauseOptions) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pausedIDs = append(f.pausedIDs, id)
	return f.pauseErrByID[id]
}

func (f *fakeActionsBackend) Resume(_ context.Context, id task.TaskID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumedIDs = append(f.resumedIDs, id)
	return f.resumeErrBy[id]
}

func (f *fakeActionsBackend) Recheck(_ context.Context, id task.TaskID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recheckIDs = append(f.recheckIDs, id)
	return f.recheckErrBy[id]
}

func (f *fakeActionsBackend) Reannounce(_ context.Context, id task.TaskID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reannounceIDs = append(f.reannounceIDs, id)
	return f.reannErrBy[id]
}

func (f *fakeActionsBackend) Remove(_ context.Context, id task.TaskID, opts engine.RemoveOptions) (engine.RemoveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeCalls = append(f.removeCalls, removeCall{id: id, opts: opts})
	return engine.RemoveResult{}, f.removeErrBy[id]
}

func (f *fakeActionsBackend) MovePosition(_ context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posCalls = append(f.posCalls, posCall{id: id, pos: pos, origin: origin})
	return pos, f.posErrBy[id]
}

func (f *fakeActionsBackend) PatchOptions(context.Context, task.TaskID, option.TaskOptionsPatch) error {
	return nil
}

func (f *fakeActionsBackend) SetTags(context.Context, task.TaskID, []task.TagName) (*task.Task, error) {
	return nil, nil
}

func (f *fakeActionsBackend) MoveLocation(context.Context, task.TaskID, engine.MoveLocationRequest) (*task.Task, error) {
	return nil, nil
}

func (f *fakeActionsBackend) RenamePath(context.Context, task.TaskID, engine.RenamePathRequest) (*task.Task, error) {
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
		{Index: 0, RelPath: mustDest(t, "Pack/a.mkv"), Length: 500, Selected: true},
		{Index: 1, RelPath: mustDest(t, "Pack/b.nfo"), Length: 100, Selected: false},
		{Index: 2, RelPath: mustDest(t, "Pack/c.srt"), Length: 200, Selected: true},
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

	// 1. Base64 metainfo with download-dir, paused, labels, 0-based files-wanted/unwanted, and priorities.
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
	if sel, ok := req.Options.SelectFile.Get(); !ok || sel.String() != "0,2" {
		t.Fatalf("SelectFile = (%v, %v), want 0,2", sel, ok)
	}
	prios := fb.prioCalls[added.ID]
	if prios[0] != task.FilePriorityHigh || prios[1] != task.FilePriorityLow || prios[2] != task.FilePriorityNormal {
		t.Fatalf("SetFilePriorities = %v", prios)
	}

	// 2. Magnet URI filename -> AddURI (including max selectable file index 1048575 boundary).
	magHash := "0123456789abcdef0123456789abcdef01234567"
	magTask := mustBTTask(t, 502, magHash, task.StateResolving)
	magTask.Name = "MagnetShow"
	fb.addResult = magTask
	_, out = mustCallSessionRPC(t, h, fmt.Sprintf(
		`{"method":"torrent-add","arguments":{"filename":"magnet:?xt=urn:btih:%s&dn=MagnetShow","files-wanted":[0,%d]}}`,
		magHash, option.MaxSelectableFileIndex,
	))
	if out["result"] != "success" || len(fb.addURIReqs) != 1 {
		t.Fatalf("magnet add = (%v, uriReqs=%d)", out, len(fb.addURIReqs))
	}
	if sel, ok := fb.addURIReqs[0].Options.SelectFile.Get(); !ok || sel.String() != fmt.Sprintf("0,%d", option.MaxSelectableFileIndex) {
		t.Fatalf("magnet SelectFile = (%v, %v)", sel, ok)
	}
	// Index MaxSelectableFileIndex+1 (1048576) is rejected.
	_, errOut := mustCallSessionRPC(t, h, fmt.Sprintf(
		`{"method":"torrent-add","arguments":{"filename":"magnet:?xt=urn:btih:%s","files-wanted":[%d]}}`,
		magHash, option.MaxSelectableFileIndex+1,
	))
	if !strings.HasPrefix(errOut["result"].(string), "bad request:") {
		t.Fatalf("out-of-bounds file index = %q, want bad request", errOut["result"])
	}

	// 3. HTTP(S) .torrent URL -> TorrentFetcher -> AddTorrent.
	fb.addResult = added
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-add","arguments":{"filename":"https://indexer.example/dl/123.torrent","files-unwanted":[1]}}`)
	if out["result"] != "success" || fetchedURL != "https://indexer.example/dl/123.torrent" || len(fb.addTorrentReqs) != 2 {
		t.Fatalf("http torrent add = (%v, url=%q, count=%d)", out, fetchedURL, len(fb.addTorrentReqs))
	}
	if sel, ok := fb.addTorrentReqs[1].Options.SelectFile.Get(); !ok || sel.String() != "0,2" {
		t.Fatalf("files-unwanted only SelectFile = (%v, %v), want 0,2", sel, ok)
	}
}

func TestTorrentAdd_DuplicateAndValidationErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	blob := makeMultiFileTorrentBlob()
	meta, _ := task.ParseTorrentMeta(blob)
	ihHex := strings.ToLower(meta.InfoHash.String())
	removedDup := mustBTTask(t, 99, ihHex, task.StateRemoved)
	existing := mustBTTask(t, 100, ihHex, task.StateSeeding)
	existing.Name = "Existing.Pack"

	fb := &fakeActionsBackend{tasks: []*task.Task{removedDup, existing}, addErr: engine.ErrDuplicateTask}
	h, err := newHandlerWithBackend(Config{
		TorrentFetcher: func(_ context.Context, _ string, _ string) ([]byte, error) {
			return nil, fmt.Errorf("%w: fetch https://pt.example/dl?passkey=LEAK999 failed", engine.ErrRemoteTransient)
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// Duplicate via metainfo resolves via O(1) FindByInfoHash (ZERO Search calls), skipping removed task.
	b64 := base64.StdEncoding.EncodeToString(blob)
	_, out := mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"torrent-add","arguments":{"metainfo":%q}}`, b64))
	if out["result"] != "success" {
		t.Fatalf("duplicate metainfo result = %v", out)
	}
	dup := out["arguments"].(map[string]any)["torrent-duplicate"].(map[string]any)
	if dup["id"] != float64(1) || dup["hashString"] != ihHex || dup["name"] != "Existing.Pack" {
		t.Fatalf("torrent-duplicate = %v", dup)
	}
	if fb.searchCalls != 0 || fb.findCalls != 1 {
		t.Fatalf("duplicate metainfo lookup calls: search=%d find=%d, want search=0 find=1", fb.searchCalls, fb.findCalls)
	}

	// Duplicate via magnet URI with valid InfoHash also uses O(1) FindByInfoHash (zero Search calls).
	_, out = mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"torrent-add","arguments":{"filename":"magnet:?xt=urn:btih:%s"}}`, ihHex))
	if out["result"] != "success" || out["arguments"].(map[string]any)["torrent-duplicate"] == nil {
		t.Fatalf("duplicate magnet = %v", out)
	}
	if fb.searchCalls != 0 || fb.findCalls != 2 {
		t.Fatalf("duplicate magnet lookup calls: search=%d find=%d, want search=0 find=2", fb.searchCalls, fb.findCalls)
	}

	// Duplicate when task already purged falls back to duplicate task error (still zero Search calls).
	fb.tasks = nil
	_, out = mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"torrent-add","arguments":{"metainfo":%q}}`, b64))
	if !strings.HasPrefix(out["result"].(string), "duplicate task:") || fb.searchCalls != 0 {
		t.Fatalf("purged duplicate fallback = (%v, search=%d)", out, fb.searchCalls)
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
		tasks:        []*task.Task{t1, t2},
		resumeErrBy:  map[task.TaskID]error{t2.ID: engine.ErrIllegalState},
		pauseErrByID: map[task.TaskID]error{t1.ID: engine.ErrIllegalState},
		reannErrBy:   map[task.TaskID]error{t1.ID: engine.ErrIllegalState},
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
	if len(fb.resumedIDs) != 4 || len(fb.pausedIDs) != 2 || len(fb.recheckIDs) != 2 || len(fb.reannounceIDs) != 2 {
		t.Fatalf("call counts: resume=%d pause=%d recheck=%d reann=%d",
			len(fb.resumedIDs), len(fb.pausedIDs), len(fb.recheckIDs), len(fb.reannounceIDs))
	}

	// torrent-verify must NOT swallow ErrIllegalState; fatal/not-interruptible errors always surface.
	fb.recheckErrBy = map[task.TaskID]error{t1.ID: engine.ErrIllegalState}
	_, out := mustCallSessionRPC(t, h, `{"method":"torrent-verify","arguments":{"ids":[1]}}`)
	if !strings.HasPrefix(out["result"].(string), "illegal state:") {
		t.Fatalf("torrent-verify ErrIllegalState = %q", out["result"])
	}
	fb.pauseErrByID[t2.ID] = engine.ErrNotInterruptible
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-stop","arguments":{"ids":[2]}}`)
	if !strings.HasPrefix(out["result"].(string), "operation not interruptible:") {
		t.Fatalf("torrent-stop ErrNotInterruptible = %q", out["result"])
	}
	fb.resumeErrBy[t1.ID] = engine.ErrEngineClosed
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
		removeErrBy: map[task.TaskID]error{t3.ID: engine.ErrNotInterruptible},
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
	if fb.removeCalls[0].id != t1.ID || fb.removeCalls[0].opts != wantOpts {
		t.Fatalf("removeCalls[0] = %+v, want %+v", fb.removeCalls[0], wantOpts)
	}
	if _, ok := h.ids.ID(t1.ID); ok {
		t.Fatalf("removed t1 ID still in IDMap")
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
	if _, ok := h.ids.ID(t2.ID); ok {
		t.Fatalf("successfully removed t2 should have been pruned even when t3 errored")
	}
	if _, ok := h.ids.ID(t3.ID); !ok {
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
		posErrBy: map[task.TaskID]error{t3.ID: engine.ErrIllegalState},
	}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	for _, tc := range []struct {
		method     string
		wantPos    int
		wantOrigin engine.QueueMoveOrigin
		wantFirst  task.TaskID
	}{
		{"queue-move-top", 0, engine.QueueStart, t2.ID},
		{"queue-move-up", -1, engine.QueueCurrent, t1.ID},
		{"queue-move-down", 1, engine.QueueCurrent, t2.ID},
		{"queue-move-bottom", 0, engine.QueueEnd, t1.ID},
	} {
		fb.posCalls = nil
		_, out := mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":%q,"arguments":{"ids":[1,2]}}`, tc.method))
		if out["result"] != "success" || len(fb.posCalls) != 2 {
			t.Fatalf("%s = (%v, calls=%v)", tc.method, out, fb.posCalls)
		}
		if fb.posCalls[0].id != tc.wantFirst || fb.posCalls[0].pos != tc.wantPos || fb.posCalls[0].origin != tc.wantOrigin {
			t.Fatalf("%s first call = %+v, want id=%s pos=%d origin=%v", tc.method, fb.posCalls[0], tc.wantFirst, tc.wantPos, tc.wantOrigin)
		}
	}

	// Active task ErrIllegalState is skipped quietly; ErrEngineClosed propagates.
	_, out := mustCallSessionRPC(t, h, `{"method":"queue-move-top","arguments":{"ids":[3]}}`)
	if out["result"] != "success" {
		t.Fatalf("queue-move-top on active task = %v, want success", out)
	}
	fb.posErrBy[t1.ID] = engine.ErrEngineClosed
	_, out = mustCallSessionRPC(t, h, `{"method":"queue-move-bottom","arguments":{"ids":[1]}}`)
	if !strings.HasPrefix(out["result"].(string), "engine closed:") {
		t.Fatalf("queue-move-bottom ErrEngineClosed = %q", out["result"])
	}
}
