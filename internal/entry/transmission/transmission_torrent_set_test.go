package transmission

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"go.uber.org/goleak"
)

type moveCall struct {
	gid task.GID
	req engine.MoveLocationRequest
}

type renamePathCall struct {
	gid task.GID
	req engine.RenamePathRequest
}

type fakeSetBackend struct {
	mu          sync.Mutex
	tasks       []*task.Task
	optLayers   map[task.GID][]option.TaskOptionLayer
	prioCalls   map[task.GID]map[int]int
	tagCalls    map[task.GID][]task.TagName
	tagSetCount int
	posCalls    []posCall
	moveCalls   []moveCall
	renameCalls []renamePathCall
	optErr      error
	posErr      error
	moveErr     error
	renameErr   error
}

func (f *fakeSetBackend) IsValid() bool { return true }

func (f *fakeSetBackend) Search(_ context.Context, _ engine.TaskFilter) (engine.SearchResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return engine.SearchResult{Items: slices.Clone(f.tasks), Total: len(f.tasks)}, nil
}

func (f *fakeSetBackend) GetEffectiveGlobalOptions(context.Context) (engine.GlobalOptionsSnapshot, error) {
	return engine.GlobalOptionsSnapshot{}, nil
}

func (f *fakeSetBackend) ChangeGlobalOption(context.Context, option.GlobalOptionLayer) error {
	return nil
}

func (f *fakeSetBackend) GetTaskOption(context.Context, task.GID) (option.EffectiveTaskOptions, error) {
	return option.EffectiveTaskOptions{}, nil
}

func (f *fakeSetBackend) Trackers(context.Context, task.GID) ([]engine.TrackerInfo, error) {
	return nil, nil
}

func (f *fakeSetBackend) Peers(context.Context, task.GID) ([]engine.PeerInfo, error) { return nil, nil }

func (f *fakeSetBackend) AddTorrent(context.Context, engine.AddTorrentRequest) (*task.Task, error) {
	return nil, nil
}

func (f *fakeSetBackend) AddURI(context.Context, engine.AddURIRequest) (*task.Task, error) {
	return nil, nil
}

func (f *fakeSetBackend) SetFilePriorities(_ context.Context, gid task.GID, priorities map[int]int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prioCalls == nil {
		f.prioCalls = make(map[task.GID]map[int]int)
	}
	f.prioCalls[gid] = priorities
	return nil
}

func (f *fakeSetBackend) Pause(context.Context, task.GID) error      { return nil }
func (f *fakeSetBackend) Unpause(context.Context, task.GID) error    { return nil }
func (f *fakeSetBackend) Recheck(context.Context, task.GID) error    { return nil }
func (f *fakeSetBackend) Reannounce(context.Context, task.GID) error { return nil }

func (f *fakeSetBackend) RemoveWithOptions(context.Context, task.GID, engine.RemoveOptions) (engine.RemoveResult, error) {
	return engine.RemoveResult{}, nil
}

func (f *fakeSetBackend) ChangePosition(_ context.Context, gid task.GID, pos int, how engine.PositionHow) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posCalls = append(f.posCalls, posCall{gid: gid, pos: pos, how: how})
	return pos, f.posErr
}

func (f *fakeSetBackend) ChangeTaskOption(_ context.Context, gid task.GID, layer option.TaskOptionLayer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.optErr != nil {
		return f.optErr
	}
	if f.optLayers == nil {
		f.optLayers = make(map[task.GID][]option.TaskOptionLayer)
	}
	f.optLayers[gid] = append(f.optLayers[gid], layer.Clone())
	return nil
}

func (f *fakeSetBackend) SetTags(_ context.Context, gid task.GID, tags []task.TagName) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tagSetCount++
	if f.tagCalls == nil {
		f.tagCalls = make(map[task.GID][]task.TagName)
	}
	f.tagCalls[gid] = slices.Clone(tags)
	return nil, nil
}

func (f *fakeSetBackend) MoveLocation(_ context.Context, gid task.GID, req engine.MoveLocationRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moveCalls = append(f.moveCalls, moveCall{gid: gid, req: req})
	if f.moveErr != nil {
		return nil, f.moveErr
	}
	return nil, nil
}

func (f *fakeSetBackend) RenamePath(_ context.Context, gid task.GID, req engine.RenamePathRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renameCalls = append(f.renameCalls, renamePathCall{gid: gid, req: req})
	if f.renameErr != nil {
		return nil, f.renameErr
	}
	return nil, nil
}

func makeThreeFileTask(t *testing.T, id int64) *task.Task {
	t.Helper()
	dir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	tk := mustBTTask(t, id, fmt.Sprintf("%040x", id), task.StatePaused)
	tk.TargetDir = dir
	tk.Files = []task.TaskFile{
		{Index: 1, RelPath: mustDest(t, "Show/ep01.mkv"), Length: 500, Selected: true},
		{Index: 2, RelPath: mustDest(t, "Show/sample.mkv"), Length: 100, Selected: true},
		{Index: 3, RelPath: mustDest(t, "Show/ep01.srt"), Length: 50, Selected: false},
	}
	return tk
}

func TestTorrentSet_OptionsLimitsLabelsFilesPrioritiesAndQueue(t *testing.T) {
	defer goleak.VerifyNone(t)

	tk := makeThreeFileTask(t, 1)
	fb := &fakeSetBackend{tasks: []*task.Task{tk}}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	payload := `{"method":"torrent-set","arguments":{
		"ids":[1],
		"labels":["sonarr","tv-hd","sonarr"],
		"seedRatioMode":1,"seedRatioLimit":2.25,
		"seedIdleMode":1,"seedIdleLimit":60,
		"downloadLimit":1200,"downloadLimited":true,
		"uploadLimit":300,"uploadLimited":true,
		"sequentialDownload":true,
		"files-wanted":[2],"files-unwanted":[1],
		"priority-high":[0],"priority-low":[2],
		"queuePosition":0
	}}`
	code, out := mustCallSessionRPC(t, h, payload)
	if code != http.StatusOK || out["result"] != "success" {
		t.Fatalf("torrent-set = (%d, %v)", code, out)
	}
	layer := fb.optLayers[tk.GID][0]
	if dl, _ := layer.MaxDownloadLimit.Get(); dl.BytesPerSec() != 1_200_000 {
		t.Errorf("MaxDownloadLimit = %d, want 1200000", dl.BytesPerSec())
	}
	if ul, _ := layer.MaxUploadLimit.Get(); ul.BytesPerSec() != 300_000 {
		t.Errorf("MaxUploadLimit = %d, want 300000", ul.BytesPerSec())
	}
	if sr, _ := layer.SeedRatio.Get(); sr != 2.25 {
		t.Errorf("SeedRatio = %v, want 2.25", sr)
	}
	if st, _ := layer.SeedTime.Get(); st.Std() != 60*time.Minute {
		t.Errorf("SeedTime = %v, want 60m", st.Std())
	}
	if seq, ok := layer.SequentialDownload.Get(); !ok || !seq {
		t.Errorf("SequentialDownload = (%v, %v)", seq, ok)
	}
	if sel, ok := layer.SelectFile.Get(); !ok || sel.String() != "1,3" {
		t.Errorf("merged SelectFile = (%v, %v), want 1,3", sel, ok)
	}
	prios := fb.prioCalls[tk.GID]
	if prios[1] != task.FilePriorityHigh || prios[3] != task.FilePriorityLow || len(prios) != 2 {
		t.Errorf("SetFilePriorities = %v", prios)
	}
	if len(fb.tagCalls[tk.GID]) != 2 || fb.tagCalls[tk.GID][0].String() != "sonarr" || fb.tagCalls[tk.GID][1].String() != "tv-hd" {
		t.Errorf("SetTags = %v", fb.tagCalls[tk.GID])
	}
	if len(fb.posCalls) != 1 || fb.posCalls[0].pos != 0 || fb.posCalls[0].how != engine.PositionSet {
		t.Errorf("ChangePosition = %+v", fb.posCalls)
	}
}

func TestTorrentSet_ResetFlagsAndEmptySelectors(t *testing.T) {
	defer goleak.VerifyNone(t)

	tk := makeThreeFileTask(t, 1)
	fb := &fakeSetBackend{tasks: []*task.Task{tk}}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// downloadLimited:false resets limit to 0, empty labels clears tags, empty files-wanted selects all, empty priority-high sets all high.
	_, out := mustCallSessionRPC(t, h, `{"method":"torrent-set","arguments":{
		"ids":[1],"labels":[],"downloadLimit":999,"downloadLimited":false,"uploadLimited":false,
		"files-wanted":[],"priority-high":[]
	}}`)
	if out["result"] != "success" {
		t.Fatalf("reset torrent-set = %v", out)
	}
	layer := fb.optLayers[tk.GID][0]
	if dl, ok := layer.MaxDownloadLimit.Get(); !ok || !dl.IsUnlimited() {
		t.Errorf("reset dl limit = (%v, %v)", dl, ok)
	}
	if ul, ok := layer.MaxUploadLimit.Get(); !ok || !ul.IsUnlimited() {
		t.Errorf("reset ul limit = (%v, %v)", ul, ok)
	}
	if sel, ok := layer.SelectFile.Get(); !ok || sel.String() != "1-3" {
		t.Errorf("files-wanted:[] SelectFile = (%v, %v), want 1-3", sel, ok)
	}
	if len(fb.prioCalls[tk.GID]) != 3 || fb.prioCalls[tk.GID][2] != task.FilePriorityHigh {
		t.Errorf("priority-high:[] = %v", fb.prioCalls[tk.GID])
	}
	if len(fb.tagCalls[tk.GID]) != 0 || fb.tagSetCount != 1 {
		t.Errorf("empty labels did not clear tags: %v count=%d", fb.tagCalls[tk.GID], fb.tagSetCount)
	}

	// Omitted labels does not call SetTags; queuePosition skips ErrIllegalState.
	fb.posErr = engine.ErrIllegalState
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-set","arguments":{"ids":[1],"queuePosition":2}}`)
	if out["result"] != "success" || fb.tagSetCount != 1 {
		t.Fatalf("queuePosition illegal-state skip = (%v, tagCalls=%d)", out, fb.tagSetCount)
	}
}

func TestTorrentSet_SeedTimeContract77AndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	tk := makeThreeFileTask(t, 1)
	fb := &fakeSetBackend{tasks: []*task.Task{tk}}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// seedRatioMode=0 (global), seedIdleMode=0/2 (global/unlimited), and unflagged seedIdleLimit=0 must NEVER write SeedTime=Some(0).
	for _, body := range []string{
		`{"method":"torrent-set","arguments":{"ids":[1],"seedRatioMode":0,"seedRatioLimit":2.0,"seedIdleMode":0,"seedIdleLimit":0}}`,
		`{"method":"torrent-set","arguments":{"ids":[1],"seedIdleMode":2,"seedIdleLimit":0}}`,
		`{"method":"torrent-set","arguments":{"ids":[1],"seedIdleLimit":0}}`,
	} {
		_, out := mustCallSessionRPC(t, h, body)
		if out["result"] != "success" {
			t.Fatalf("%s => %v", body, out)
		}
	}
	if len(fb.optLayers[tk.GID]) != 0 {
		t.Fatalf("global/unlimited/unflagged-0 seed settings unexpectedly wrote layer: %+v", fb.optLayers[tk.GID])
	}

	// seedRatioMode=2 writes Some(0.0); explicit seedIdleMode=1 + seedIdleLimit=0 DOES write SeedTime=Some(0s).
	_, out := mustCallSessionRPC(t, h, `{"method":"torrent-set","arguments":{"ids":[1],"seedRatioMode":2,"seedIdleMode":1,"seedIdleLimit":0}}`)
	if out["result"] != "success" || len(fb.optLayers[tk.GID]) != 1 {
		t.Fatalf("explicit unlimited ratio + 0m seed-time = (%v, layers=%d)", out, len(fb.optLayers[tk.GID]))
	}
	l := fb.optLayers[tk.GID][0]
	if r, ok := l.SeedRatio.Get(); !ok || r != 0 {
		t.Errorf("seedRatioMode=2 => (%v, %v), want (0, true)", r, ok)
	}
	if st, ok := l.SeedTime.Get(); !ok || !st.IsZero() {
		t.Errorf("seedIdleMode=1,limit=0 => (%v, %v), want (0s, true)", st, ok)
	}

	// Invalid payloads fail closed without mutating backend.
	for _, bad := range []string{
		`{"method":"torrent-set","arguments":{"ids":[1],"seedRatioMode":3}}`,
		`{"method":"torrent-set","arguments":{"ids":[1],"seedRatioMode":1,"seedRatioLimit":-1}}`,
		`{"method":"torrent-set","arguments":{"ids":[1],"seedIdleMode":-1}}`,
		`{"method":"torrent-set","arguments":{"ids":[1],"seedIdleMode":1,"seedIdleLimit":-5}}`,
		`{"method":"torrent-set","arguments":{"ids":[1],"downloadLimit":-1}}`,
		`{"method":"torrent-set","arguments":{"ids":[1],"queuePosition":-1}}`,
		`{"method":"torrent-set","arguments":{"ids":[1],"files-unwanted":[]}}`,
		`{"method":"torrent-set","arguments":{"ids":[1],"files-wanted":[99]}}`,
		`{"method":"torrent-set","arguments":{"ids":[1],"priority-high":[-1]}}`,
		`{"method":"torrent-set","arguments":{"ids":[1],"labels":["bad,tag"]}}`,
	} {
		_, errOut := mustCallSessionRPC(t, h, bad)
		if errOut["result"] == "success" {
			t.Errorf("invalid torrent-set %s unexpectedly succeeded", bad)
		}
	}
	if len(fb.optLayers[tk.GID]) != 1 {
		t.Fatalf("invalid calls mutated backend: %d layers", len(fb.optLayers[tk.GID]))
	}
}

func TestTorrentSetLocation_MoveFlagsAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	tk := makeThreeFileTask(t, 1)
	fb := &fakeSetBackend{tasks: []*task.Task{tk}}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	for _, moveFlag := range []bool{true, false} {
		_, out := mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"torrent-set-location","arguments":{"ids":[1],"location":"/archive/movies","move":%v}}`, moveFlag))
		if out["result"] != "success" {
			t.Fatalf("set-location(move=%v) = %v", moveFlag, out)
		}
	}
	if len(fb.moveCalls) != 2 ||
		fb.moveCalls[0].req != (engine.MoveLocationRequest{Dir: "/archive/movies", MoveFiles: true, AutoResume: true}) ||
		fb.moveCalls[1].req != (engine.MoveLocationRequest{Dir: "/archive/movies", MoveFiles: false, AutoResume: true}) {
		t.Fatalf("moveCalls = %+v", fb.moveCalls)
	}

	// Empty/control location rejected before calling backend.
	for _, bad := range []string{
		`{"method":"torrent-set-location","arguments":{"ids":[1],"location":""}}`,
		`{"method":"torrent-set-location","arguments":{"ids":[1],"location":"   "}}`,
		`{"method":"torrent-set-location","arguments":{"ids":[1],"location":"/bad\u0000dir"}}`,
	} {
		_, errOut := mustCallSessionRPC(t, h, bad)
		if !strings.HasPrefix(errOut["result"].(string), "bad request:") {
			t.Errorf("%s => %q, want bad request", bad, errOut["result"])
		}
	}
	if len(fb.moveCalls) != 2 {
		t.Fatalf("invalid set-location called backend")
	}

	// Backend errors map cleanly.
	fb.moveErr = engine.ErrFileConflict
	_, errOut := mustCallSessionRPC(t, h, `{"method":"torrent-set-location","arguments":{"ids":[1],"location":"/archive","move":true}}`)
	if !strings.HasPrefix(errOut["result"].(string), "destination file conflict:") {
		t.Fatalf("ErrFileConflict = %q", errOut["result"])
	}
}

func TestTorrentRenamePath_RootNestedFolderAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	t1 := makeThreeFileTask(t, 1)
	t2 := makeThreeFileTask(t, 2)
	fb := &fakeSetBackend{tasks: []*task.Task{t1, t2}}
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	for _, tc := range []struct {
		path    string
		name    string
		wantNew string
	}{
		{"movie.mkv", "renamed.mkv", "renamed.mkv"},
		{"Show/S01/old.mkv", "ep01.mkv", "Show/S01/ep01.mkv"},
		{"Show", "Show.Renamed", "Show.Renamed"},
	} {
		fb.renameCalls = nil
		_, out := mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"torrent-rename-path","arguments":{"ids":[1],"path":%q,"name":%q}}`, tc.path, tc.name))
		if out["result"] != "success" {
			t.Fatalf("rename(%q -> %q) = %v", tc.path, tc.name, out)
		}
		args := out["arguments"].(map[string]any)
		if args["path"] != tc.path || args["name"] != tc.name || args["id"] != float64(1) {
			t.Fatalf("rename response = %v", args)
		}
		wantReq := engine.RenamePathRequest{OldPath: tc.path, NewPath: tc.wantNew, AutoResume: true}
		if len(fb.renameCalls) != 1 || fb.renameCalls[0].gid != t1.GID || fb.renameCalls[0].req != wantReq {
			t.Fatalf("renameCalls = %+v, want %+v", fb.renameCalls, wantReq)
		}
	}

	// Must select exactly 1 torrent (0 or 2 rejected).
	fb.renameCalls = nil
	for _, badIDs := range []string{`[999]`, `[1,2]`, `null`} {
		_, errOut := mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"torrent-rename-path","arguments":{"ids":%s,"path":"Show","name":"New"}}`, badIDs))
		if !strings.HasPrefix(errOut["result"].(string), "bad request:") {
			t.Errorf("ids=%s => %q, want bad request", badIDs, errOut["result"])
		}
	}

	// Reject slashes, backslashes, traversal, or empty in path/name.
	for _, bad := range []struct{ path, name string }{
		{"Show/old.mkv", "sub/new.mkv"},
		{"Show/old.mkv", `sub\new.mkv`},
		{"Show/old.mkv", ".."},
		{"Show/old.mkv", "."},
		{"Show/old.mkv", ""},
		{"../escape.mkv", "ok.mkv"},
		{"", "ok.mkv"},
	} {
		_, errOut := mustCallSessionRPC(t, h, fmt.Sprintf(`{"method":"torrent-rename-path","arguments":{"ids":[1],"path":%q,"name":%q}}`, bad.path, bad.name))
		if !strings.HasPrefix(errOut["result"].(string), "invalid path:") {
			t.Errorf("bad (%q, %q) => %q, want invalid path", bad.path, bad.name, errOut["result"])
		}
	}
	if len(fb.renameCalls) != 0 {
		t.Fatalf("invalid rename-path calls hit backend: %+v", fb.renameCalls)
	}

	// Backend conflict error surfaces cleanly.
	fb.renameErr = engine.ErrFileConflict
	_, errOut := mustCallSessionRPC(t, h, `{"method":"torrent-rename-path","arguments":{"ids":[1],"path":"Show/ep01.mkv","name":"ep02.mkv"}}`)
	if !strings.HasPrefix(errOut["result"].(string), "destination file conflict:") {
		t.Fatalf("ErrFileConflict = %q", errOut["result"])
	}
}
