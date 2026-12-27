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
	id  task.TaskID
	req engine.MoveLocationRequest
}

type renamePathCall struct {
	id  task.TaskID
	req engine.RenamePathRequest
}

type fakeSetBackend struct {
	mu          sync.Mutex
	tasks       []*task.Task
	optPatches  map[task.TaskID][]option.TaskOptionsPatch
	prioCalls   map[task.TaskID]map[int]int
	tagCalls    map[task.TaskID][]task.TagName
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

func (f *fakeSetBackend) Get(_ context.Context, id task.TaskID) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.tasks {
		if t != nil && t.ID == id {
			return t, nil
		}
	}
	return nil, engine.ErrNotFound
}

func (f *fakeSetBackend) FindByInfoHash(context.Context, task.InfoHash) ([]*task.Task, error) {
	return nil, nil
}

func (f *fakeSetBackend) GlobalOptions(context.Context) (engine.GlobalRuntimeSnapshot, error) {
	return engine.GlobalRuntimeSnapshot{}, nil
}

func (f *fakeSetBackend) GlobalStat(context.Context) (engine.GlobalStat, error) {
	return engine.GlobalStat{}, nil
}

func (f *fakeSetBackend) EffectiveOptions(context.Context, task.TaskID) (option.EffectiveTaskOptions, error) {
	return option.EffectiveTaskOptions{}, nil
}

func (f *fakeSetBackend) Trackers(context.Context, task.TaskID) ([]engine.TrackerInfo, error) {
	return nil, nil
}

func (f *fakeSetBackend) Peers(context.Context, task.TaskID) ([]engine.PeerInfo, error) {
	return nil, nil
}

func (f *fakeSetBackend) AddTorrent(context.Context, engine.AddTorrentRequest) (*task.Task, error) {
	return nil, nil
}

func (f *fakeSetBackend) AddURI(context.Context, engine.AddURIRequest) (*task.Task, error) {
	return nil, nil
}

func (f *fakeSetBackend) SetFilePriorities(_ context.Context, id task.TaskID, priorities map[int]int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prioCalls == nil {
		f.prioCalls = make(map[task.TaskID]map[int]int)
	}
	f.prioCalls[id] = priorities
	return nil
}

func (f *fakeSetBackend) Pause(context.Context, task.TaskID, engine.PauseOptions) error { return nil }
func (f *fakeSetBackend) Resume(context.Context, task.TaskID) error                     { return nil }
func (f *fakeSetBackend) Recheck(context.Context, task.TaskID) error                    { return nil }
func (f *fakeSetBackend) Reannounce(context.Context, task.TaskID) error                 { return nil }

func (f *fakeSetBackend) Remove(context.Context, task.TaskID, engine.RemoveOptions) (engine.RemoveResult, error) {
	return engine.RemoveResult{}, nil
}

func (f *fakeSetBackend) MovePosition(_ context.Context, id task.TaskID, pos int, origin engine.QueueMoveOrigin) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posCalls = append(f.posCalls, posCall{id: id, pos: pos, origin: origin})
	return pos, f.posErr
}

func (f *fakeSetBackend) PatchOptions(_ context.Context, id task.TaskID, patch option.TaskOptionsPatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.optErr != nil {
		return f.optErr
	}
	if f.optPatches == nil {
		f.optPatches = make(map[task.TaskID][]option.TaskOptionsPatch)
	}
	f.optPatches[id] = append(f.optPatches[id], patch.Clone())
	return nil
}

func (f *fakeSetBackend) SetTags(_ context.Context, id task.TaskID, tags []task.TagName) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tagSetCount++
	if f.tagCalls == nil {
		f.tagCalls = make(map[task.TaskID][]task.TagName)
	}
	f.tagCalls[id] = slices.Clone(tags)
	return nil, nil
}

func (f *fakeSetBackend) MoveLocation(_ context.Context, id task.TaskID, req engine.MoveLocationRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moveCalls = append(f.moveCalls, moveCall{id: id, req: req})
	if f.moveErr != nil {
		return nil, f.moveErr
	}
	return nil, nil
}

func (f *fakeSetBackend) RenamePath(_ context.Context, id task.TaskID, req engine.RenamePathRequest) (*task.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renameCalls = append(f.renameCalls, renamePathCall{id: id, req: req})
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
		{Index: 0, RelPath: mustDest(t, "Show/ep01.mkv"), Length: 500, Selected: true},
		{Index: 1, RelPath: mustDest(t, "Show/sample.mkv"), Length: 100, Selected: true},
		{Index: 2, RelPath: mustDest(t, "Show/ep01.srt"), Length: 50, Selected: false},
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
	patch := fb.optPatches[tk.ID][0]
	if dl, ok := patch.MaxDownloadLimit.Get(); !ok || dl.BytesPerSec() != 1_200_000 {
		t.Errorf("MaxDownloadLimit = (%v, %v), want 1200000", dl, ok)
	}
	if ul, ok := patch.MaxUploadLimit.Get(); !ok || ul.BytesPerSec() != 300_000 {
		t.Errorf("MaxUploadLimit = (%v, %v), want 300000", ul, ok)
	}
	if sr, ok := patch.SeedRatio.Get(); !ok || sr != 2.25 {
		t.Errorf("SeedRatio = (%v, %v), want 2.25", sr, ok)
	}
	if st, ok := patch.SeedTime.Get(); !ok {
		t.Errorf("SeedTime not set")
	} else if dur, ok := st.Duration(); !ok || dur.Std() != 60*time.Minute {
		t.Errorf("SeedTime = (%v, %v), want 60m", dur, ok)
	}
	if seq, ok := patch.SequentialDownload.Get(); !ok || !seq {
		t.Errorf("SequentialDownload = (%v, %v)", seq, ok)
	}
	if sel, ok := patch.SelectFile.Get(); !ok || sel.String() != "0,2" {
		t.Errorf("merged SelectFile = (%v, %v), want 0,2", sel, ok)
	}
	prios := fb.prioCalls[tk.ID]
	if prios[0] != task.FilePriorityHigh || prios[2] != task.FilePriorityLow || len(prios) != 2 {
		t.Errorf("SetFilePriorities = %v", prios)
	}
	if len(fb.tagCalls[tk.ID]) != 2 || fb.tagCalls[tk.ID][0].String() != "sonarr" || fb.tagCalls[tk.ID][1].String() != "tv-hd" {
		t.Errorf("SetTags = %v", fb.tagCalls[tk.ID])
	}
	if len(fb.posCalls) != 1 || fb.posCalls[0].pos != 0 || fb.posCalls[0].origin != engine.QueueStart {
		t.Errorf("MovePosition = %+v", fb.posCalls)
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
	patch := fb.optPatches[tk.ID][0]
	if dl, ok := patch.MaxDownloadLimit.Get(); !ok || !dl.IsUnlimited() {
		t.Errorf("reset dl limit = (%v, %v)", dl, ok)
	}
	if ul, ok := patch.MaxUploadLimit.Get(); !ok || !ul.IsUnlimited() {
		t.Errorf("reset ul limit = (%v, %v)", ul, ok)
	}
	if sel, ok := patch.SelectFile.Get(); !ok || sel.String() != "0-2" {
		t.Errorf("files-wanted:[] SelectFile = (%v, %v), want 0-2", sel, ok)
	}
	if len(fb.prioCalls[tk.ID]) != 3 || fb.prioCalls[tk.ID][1] != task.FilePriorityHigh {
		t.Errorf("priority-high:[] = %v", fb.prioCalls[tk.ID])
	}
	if len(fb.tagCalls[tk.ID]) != 0 || fb.tagSetCount != 1 {
		t.Errorf("empty labels did not clear tags: %v count=%d", fb.tagCalls[tk.ID], fb.tagSetCount)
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

	// Unflagged seedIdleLimit=0 must NEVER write SeedTime (preserves #77).
	_, out := mustCallSessionRPC(t, h, `{"method":"torrent-set","arguments":{"ids":[1],"seedIdleLimit":0}}`)
	if out["result"] != "success" || len(fb.optPatches[tk.ID]) != 0 {
		t.Fatalf("unflagged seedIdleLimit=0 = (%v, patches=%+v)", out, fb.optPatches[tk.ID])
	}

	// mode 0 sends ClearPatch to restore global inheritance.
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-set","arguments":{"ids":[1],"seedRatioMode":0,"seedRatioLimit":2.0,"seedIdleMode":0,"seedIdleLimit":0}}`)
	if out["result"] != "success" || len(fb.optPatches[tk.ID]) != 1 {
		t.Fatalf("mode 0 clear patch = (%v, patches=%d)", out, len(fb.optPatches[tk.ID]))
	}
	p0 := fb.optPatches[tk.ID][0]
	if !p0.SeedRatio.IsClear() || !p0.SeedTime.IsClear() {
		t.Errorf("mode 0 expected ClearPatch for SeedRatio and SeedTime, got %+v", p0)
	}

	// seedIdleMode=2 sets explicit SeedTimeUnlimited().
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-set","arguments":{"ids":[1],"seedIdleMode":2,"seedIdleLimit":0}}`)
	if out["result"] != "success" || len(fb.optPatches[tk.ID]) != 2 {
		t.Fatalf("seedIdleMode=2 = (%v, patches=%d)", out, len(fb.optPatches[tk.ID]))
	}
	if st, ok := fb.optPatches[tk.ID][1].SeedTime.Get(); !ok || !st.IsUnlimited() {
		t.Errorf("seedIdleMode=2 => (%v, %v), want Unlimited", st, ok)
	}

	// seedRatioMode=2 writes 0.0; explicit seedIdleMode=1 + seedIdleLimit=0 DOES write SeedTimeDuration(0).
	_, out = mustCallSessionRPC(t, h, `{"method":"torrent-set","arguments":{"ids":[1],"seedRatioMode":2,"seedIdleMode":1,"seedIdleLimit":0}}`)
	if out["result"] != "success" || len(fb.optPatches[tk.ID]) != 3 {
		t.Fatalf("explicit unlimited ratio + 0m seed-time = (%v, patches=%d)", out, len(fb.optPatches[tk.ID]))
	}
	p2 := fb.optPatches[tk.ID][2]
	if r, ok := p2.SeedRatio.Get(); !ok || r != 0 {
		t.Errorf("seedRatioMode=2 => (%v, %v), want (0, true)", r, ok)
	}
	if st, ok := p2.SeedTime.Get(); !ok {
		t.Errorf("seedIdleMode=1,limit=0 not set")
	} else if dur, ok := st.Duration(); !ok || !dur.IsZero() {
		t.Errorf("seedIdleMode=1,limit=0 => (%v, %v), want (0s, true)", dur, ok)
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
	if len(fb.optPatches[tk.ID]) != 3 {
		t.Fatalf("invalid calls mutated backend: %d patches", len(fb.optPatches[tk.ID]))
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
		if len(fb.renameCalls) != 1 || fb.renameCalls[0].id != t1.ID || fb.renameCalls[0].req != wantReq {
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
