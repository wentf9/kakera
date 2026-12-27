package qbittorrent

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func makeActionTestTask(t *testing.T, id int64, hexChar string, state task.TaskStateKind, qOrder int64) (*task.Task, string) {
	t.Helper()
	ih := mustQBIH(t, strings.Repeat(hexChar, 40))
	tk := &task.Task{
		ID: task.TaskID(id), Protocol: task.ProtocolBitTorrent,
		State: state, QueueOrder: qOrder, Name: "torrent-" + hexChar,
		InfoHash: algebraic.Some(ih), TargetDir: mustQBDir(t, "/downloads"),
		Files: []task.TaskFile{
			{Index: 0, RelPath: mustQBDest(t, "Show/ep01.mkv"), Length: 1000, Selected: true, Priority: task.FilePriorityNormal},
			{Index: 1, RelPath: mustQBDest(t, "Show/ep02.mkv"), Length: 1000, Selected: false, Priority: task.FilePriorityNormal},
			{Index: 2, RelPath: mustQBDest(t, "Show/ep03.mkv"), Length: 1000, Selected: true, Priority: task.FilePriorityNormal},
		},
	}
	return tk, ih.String()
}

func TestTorrentsActions_PauseResumeDeleteRecheckReannounce(t *testing.T) {
	defer goleak.VerifyNone(t)

	t1, h1 := makeActionTestTask(t, 10, "a", task.StateActive, 1)
	t2, h2 := makeActionTestTask(t, 11, "b", task.StatePaused, 2)
	fb := &fakeQBBackend{
		tasks:         []*task.Task{t1, t2},
		pauseErr:      map[task.TaskID]error{t2.ID: engine.ErrIllegalState},
		resumeErr:     map[task.TaskID]error{t1.ID: engine.ErrIllegalState},
		reannounceErr: map[task.TaskID]error{t2.ID: engine.ErrIllegalState},
	}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// pause/stop and resume/start skip benign ErrIllegalState.
	for _, ep := range []string{"/api/v2/torrents/pause", "/api/v2/torrents/stop"} {
		if rec := doAuthedReq(h, "", http.MethodPost, ep, url.Values{"hashes": {"all"}}); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d, want 200", ep, rec.Code)
		}
	}
	for _, ep := range []string{"/api/v2/torrents/resume", "/api/v2/torrents/start"} {
		if rec := doAuthedReq(h, "", http.MethodPost, ep, url.Values{"hashes": {h1 + "|" + h2}}); rec.Code != http.StatusOK {
			t.Fatalf("%s = %d, want 200", ep, rec.Code)
		}
	}
	if len(fb.pausedIDs) != 2 || len(fb.resumedIDs) != 2 {
		t.Fatalf("paused=%d resumed=%d, want (2, 2)", len(fb.pausedIDs), len(fb.resumedIDs))
	}

	// Never swallow ErrNotInterruptible or ErrEngineClosed.
	fb.pauseErr[t1.ID] = engine.ErrNotInterruptible
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/pause", url.Values{"hashes": {h1}}); rec.Code != http.StatusConflict {
		t.Fatalf("pause ErrNotInterruptible = %d, want 409", rec.Code)
	}
	fb.pauseErr[t1.ID] = engine.ErrEngineClosed
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/pause", url.Values{"hashes": {h1}}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("pause ErrEngineClosed = %d, want 503", rec.Code)
	}

	// recheck & reannounce (reannounce skips benign ErrIllegalState; recheck surfaces it).
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/reannounce", url.Values{"hashes": {"all"}}); rec.Code != http.StatusOK || len(fb.reannounced) != 1 {
		t.Fatalf("reannounce = (%d, count=%d), want (200, 1)", rec.Code, len(fb.reannounced))
	}
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/recheck", url.Values{"hashes": {h1}}); rec.Code != http.StatusOK || len(fb.recheckedIDs) != 1 {
		t.Fatalf("recheck = (%d, count=%d), want (200, 1)", rec.Code, len(fb.recheckedIDs))
	}
	fb.recheckErr = map[task.TaskID]error{t1.ID: engine.ErrNotInterruptible}
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/recheck", url.Values{"hashes": {h1}}); rec.Code != http.StatusConflict {
		t.Fatalf("recheck ErrNotInterruptible = %d, want 409", rec.Code)
	}

	// delete passes Force:true, Purge:true, DeleteFiles and rejects invalid bool.
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/delete", url.Values{"hashes": {h1}, "deleteFiles": {"nope"}}); rec.Code != http.StatusBadRequest {
		t.Fatalf("delete bad bool = %d, want 400", rec.Code)
	}
	if rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/delete", url.Values{"hashes": {h1}, "deleteFiles": {"true"}}); rec.Code != http.StatusOK {
		t.Fatalf("delete = %d, want 200", rec.Code)
	}
	if len(fb.removedCalls) != 1 || !fb.removedCalls[0].opts.Force || !fb.removedCalls[0].opts.Purge || !fb.removedCalls[0].opts.DeleteFiles {
		t.Fatalf("remove opts mismatch: %+v", fb.removedCalls)
	}
}

func TestTorrentsActions_FilePrioAndSelectionMerging(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Verify 0-based upper boundary: MaxSelectableFileIndex (1048575) allowed; 1048576 rejected.
	if ids, err := parsePipeFileIDs(strconv.Itoa(option.MaxSelectableFileIndex)); err != nil || len(ids) != 1 || ids[0] != option.MaxSelectableFileIndex {
		t.Fatalf("parsePipeFileIDs(%d) = (%v, %v)", option.MaxSelectableFileIndex, ids, err)
	}
	if _, err := parsePipeFileIDs(strconv.Itoa(option.MaxSelectableFileIndex + 1)); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("parsePipeFileIDs(%d) err = %v, want ErrBadRequest", option.MaxSelectableFileIndex+1, err)
	}

	t1, h1 := makeActionTestTask(t, 20, "c", task.StateActive, 1)
	tEmpty, hEmpty := makeActionTestTask(t, 21, "d", task.StateResolving, 2)
	tEmpty.Files = nil
	fb := &fakeQBBackend{tasks: []*task.Task{t1, tEmpty}}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// Priority 0 deselects 0-based index 0 while keeping 0-based index 2 selected ("2").
	rec := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/filePrio", url.Values{"hash": {h1}, "id": {"0"}, "priority": {"0"}})
	if rec.Code != http.StatusOK || len(fb.taskPatchCalls) != 1 {
		t.Fatalf("filePrio(0) = (%d, patches=%+v)", rec.Code, fb.taskPatchCalls)
	}
	if sel, _ := fb.taskPatchCalls[0].patch.SelectFile.Get(); sel.String() != "2" {
		t.Fatalf("filePrio(0) SelectFile = %q, want 2", sel.String())
	}

	// Deselecting the last remaining selected file -> 400.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/filePrio", url.Values{"hash": {h1}, "id": {"2"}, "priority": {"0"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("filePrio deselect all = %d, want 400", r.Code)
	}

	// Priority 6 (High) on currently-deselected index 1 re-selects via 0-based SelectFile ("1-2") + calls SetFilePriorities(1->High).
	rec = doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/filePrio", url.Values{"hash": {h1}, "id": {"1"}, "priority": {"6"}})
	if rec.Code != http.StatusOK || len(fb.taskPatchCalls) != 2 || len(fb.filePrioCalls) != 1 {
		t.Fatalf("filePrio(6) = (%d, patches=%d, prios=%d)", rec.Code, len(fb.taskPatchCalls), len(fb.filePrioCalls))
	}
	if sel, _ := fb.taskPatchCalls[1].patch.SelectFile.Get(); sel.String() != "1-2" {
		t.Fatalf("re-select = %q, want 1-2", sel.String())
	}
	if fb.filePrioCalls[0].prios[1] != task.FilePriorityHigh {
		t.Fatalf("priority map = %+v, want {1: High}", fb.filePrioCalls[0].prios)
	}

	// Priority 7 (Highest) & 1 (Normal) on already-selected 0-based files call SetFilePriorities without redundant SelectFile.
	rec7 := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/filePrio", url.Values{"hash": {h1}, "id": {"1|2"}, "priority": {"7"}})
	rec1 := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/filePrio", url.Values{"hash": {h1}, "id": {"2"}, "priority": {"1"}})
	if rec7.Code != http.StatusOK || rec1.Code != http.StatusOK || len(fb.taskPatchCalls) != 2 || len(fb.filePrioCalls) != 3 {
		t.Fatalf("filePrio(7/1) = (%d/%d, patches=%d, prios=%d)", rec7.Code, rec1.Code, len(fb.taskPatchCalls), len(fb.filePrioCalls))
	}
	if fb.filePrioCalls[1].prios[1] != task.FilePriorityHighest || fb.filePrioCalls[1].prios[2] != task.FilePriorityHighest ||
		fb.filePrioCalls[2].prios[2] != task.FilePriorityNormal {
		t.Fatalf("filePrio(7/1) maps = %+v / %+v", fb.filePrioCalls[1].prios, fb.filePrioCalls[2].prios)
	}

	// Invalid priority, invalid/out-of-range id, unknown hash (404), and empty metadata (409).
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/filePrio", url.Values{"hash": {h1}, "id": {"0"}, "priority": {"5"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("bad prio = %d, want 400", r.Code)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/filePrio", url.Values{"hash": {h1}, "id": {"9"}, "priority": {"1"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("out-of-range id = %d, want 400", r.Code)
	}
	unknownHash := mustQBIH(t, strings.Repeat("f", 40)).String()
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/filePrio", url.Values{"hash": {unknownHash}, "id": {"0"}, "priority": {"1"}}); r.Code != http.StatusNotFound {
		t.Fatalf("unknown hash = %d, want 404", r.Code)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/filePrio", url.Values{"hash": {hEmpty}, "id": {"0"}, "priority": {"1"}}); r.Code != http.StatusConflict {
		t.Fatalf("empty files = %d, want 409", r.Code)
	}
}

func TestTorrentsActions_SpeedAndShareLimits(t *testing.T) {
	defer goleak.VerifyNone(t)

	t1, h1 := makeActionTestTask(t, 30, "1", task.StateSeeding, 1)
	fb := &fakeQBBackend{tasks: []*task.Task{t1}}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// setDownloadLimit & setUploadLimit (positive + <=0 unlimited + invalid).
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setDownloadLimit", url.Values{"hashes": {h1}, "limit": {"512000"}}); r.Code != http.StatusOK {
		t.Fatalf("setDownloadLimit = %d", r.Code)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setUploadLimit", url.Values{"hashes": {h1}, "limit": {"0"}}); r.Code != http.StatusOK {
		t.Fatalf("setUploadLimit(0) = %d", r.Code)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setDownloadLimit", url.Values{"hashes": {h1}, "limit": {"bad"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("setDownloadLimit(bad) = %d, want 400", r.Code)
	}
	dl0, okDL0 := fb.taskPatchCalls[0].patch.MaxDownloadLimit.Get()
	ul1, okUL1 := fb.taskPatchCalls[1].patch.MaxUploadLimit.Get()
	if len(fb.taskPatchCalls) != 2 || !okDL0 || dl0.BytesPerSec() != 512000 || !okUL1 || ul1.BytesPerSec() != 0 {
		t.Fatalf("speed limit calls mismatch: %+v", fb.taskPatchCalls)
	}

	// 1) ratioLimit=-1 (0.0), seedingTimeLimit=-1 (SetPatch(SeedTimeUnlimited)), inactiveSeedingTimeLimit=-2 (validated, no-op).
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setShareLimits", url.Values{
		"hashes": {h1}, "ratioLimit": {"-1"}, "seedingTimeLimit": {"-1"}, "inactiveSeedingTimeLimit": {"-2"},
	}); r.Code != http.StatusOK {
		t.Fatalf("setShareLimits(-1/-1) = %d", r.Code)
	}
	c2 := fb.taskPatchCalls[2].patch
	r2, okR2 := c2.SeedRatio.Get()
	st2, okST2 := c2.SeedTime.Get()
	if !okR2 || r2 != 0.0 || !okST2 || !st2.IsUnlimited() {
		t.Fatalf("setShareLimits(-1/-1) patch mismatch: ratio=%v time=%v", c2.SeedRatio, c2.SeedTime)
	}

	// 2) ratioLimit=-2 (ClearPatch), seedingTimeLimit=0 -> explicit SetPatch(SeedTimeDuration(0s)).
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setShareLimits", url.Values{
		"hashes": {h1}, "ratioLimit": {"-2"}, "seedingTimeLimit": {"0"},
	}); r.Code != http.StatusOK {
		t.Fatalf("setShareLimits(-2/0) = %d", r.Code)
	}
	c3 := fb.taskPatchCalls[3].patch
	st3, okST3 := c3.SeedTime.Get()
	dur3, okDur3 := st3.Duration()
	if !c3.SeedRatio.IsClear() || !okST3 || !okDur3 || dur3.Std() != 0 {
		t.Fatalf("setShareLimits(-2/0) patch mismatch: ratio=%v time=%v", c3.SeedRatio, c3.SeedTime)
	}

	// 3) ratioLimit=1.5, seedingTimeLimit=90 -> SetPatch(1.5), SetPatch(90m).
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setShareLimits", url.Values{
		"hashes": {h1}, "ratioLimit": {"1.5"}, "seedingTimeLimit": {"90"},
	}); r.Code != http.StatusOK {
		t.Fatalf("setShareLimits(1.5/90) = %d", r.Code)
	}
	c4 := fb.taskPatchCalls[4].patch
	r4, _ := c4.SeedRatio.Get()
	st4, _ := c4.SeedTime.Get()
	dur4, _ := st4.Duration()
	if r4 != 1.5 || dur4.Std() != 90*time.Minute {
		t.Fatalf("setShareLimits(1.5/90) patch mismatch: ratio=%v time=%v", c4.SeedRatio, c4.SeedTime)
	}

	// 4) ratioLimit=-2 & seedingTimeLimit=-2 emits ClearPatch on both (clears overrides to inherit global).
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setShareLimits", url.Values{
		"hashes": {h1}, "ratioLimit": {"-2"}, "seedingTimeLimit": {"-2"},
	}); r.Code != http.StatusOK || len(fb.taskPatchCalls) != 6 {
		t.Fatalf("setShareLimits(-2/-2) = (%d, calls=%d)", r.Code, len(fb.taskPatchCalls))
	}
	c5 := fb.taskPatchCalls[5].patch
	if !c5.SeedRatio.IsClear() || !c5.SeedTime.IsClear() {
		t.Fatalf("setShareLimits(-2/-2) must emit ClearPatch on both, got ratio=%v time=%v", c5.SeedRatio, c5.SeedTime)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setShareLimits", url.Values{
		"hashes": {h1}, "seedingTimeLimit": {"-3"},
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("setShareLimits(-3) = %d, want 400", r.Code)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setShareLimits", url.Values{
		"hashes": {h1}, "inactiveSeedingTimeLimit": {"abc"},
	}); r.Code != http.StatusBadRequest {
		t.Fatalf("setShareLimits bad inactive = %d, want 400", r.Code)
	}
}

func TestTorrentsActions_FlagsHonest501AndQueueOrdering(t *testing.T) {
	defer goleak.VerifyNone(t)

	t1, h1 := makeActionTestTask(t, 40, "2", task.StatePaused, 10)
	t2, h2 := makeActionTestTask(t, 41, "3", task.StateActive, 20)
	t3, h3 := makeActionTestTask(t, 42, "4", task.StateActive, 30)
	fb := &fakeQBBackend{tasks: []*task.Task{t3, t1, t2}} // intentionally unsorted
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// toggleSequentialDownload flips false -> true -> false.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/toggleSequentialDownload", url.Values{"hashes": {h1}}); r.Code != http.StatusOK || !t1.Options.SequentialDownload.OrElse(false) {
		t.Fatalf("toggle 1 = (%d, seq=%v)", r.Code, t1.Options.SequentialDownload)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/toggleSequentialDownload", url.Values{"hashes": {h1}}); r.Code != http.StatusOK || t1.Options.SequentialDownload.OrElse(true) {
		t.Fatalf("toggle 2 = (%d, seq=%v)", r.Code, t1.Options.SequentialDownload)
	}

	// setForceStart & setAutoManagement return honest 501 Not Implemented.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setForceStart", url.Values{"hashes": {h1 + "|" + h2}, "value": {"true"}}); r.Code != http.StatusNotImplemented {
		t.Fatalf("setForceStart = %d, want 501", r.Code)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setAutoManagement", url.Values{"hashes": {h1}, "enable": {"true"}}); r.Code != http.StatusNotImplemented {
		t.Fatalf("setAutoManagement = %d, want 501", r.Code)
	}

	// Queue priority sort order: topPrio(desc: t3,t1), bottomPrio(asc: t1,t3), increasePrio(asc: t1,t3), decreasePrio(desc: t3,t1).
	for _, tc := range []struct {
		ep     string
		pos    int
		origin engine.QueueMoveOrigin
		first  task.TaskID
		last   task.TaskID
	}{
		{"/api/v2/torrents/topPrio", 0, engine.QueueStart, t3.ID, t1.ID},
		{"/api/v2/torrents/bottomPrio", 0, engine.QueueEnd, t1.ID, t3.ID},
		{"/api/v2/torrents/increasePrio", -1, engine.QueueCurrent, t1.ID, t3.ID},
		{"/api/v2/torrents/decreasePrio", 1, engine.QueueCurrent, t3.ID, t1.ID},
	} {
		fb.queuePosCalls = nil
		if r := doAuthedReq(h, "", http.MethodPost, tc.ep, url.Values{"hashes": {h1 + "|" + h3}}); r.Code != http.StatusOK {
			t.Fatalf("%s = %d", tc.ep, r.Code)
		}
		if len(fb.queuePosCalls) != 2 || fb.queuePosCalls[0].id != tc.first || fb.queuePosCalls[1].id != tc.last ||
			fb.queuePosCalls[0].pos != tc.pos || fb.queuePosCalls[0].origin != tc.origin {
			t.Fatalf("%s calls = %+v", tc.ep, fb.queuePosCalls)
		}
	}
	fb.movePosErr = map[task.TaskID]error{t1.ID: engine.ErrIllegalState}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/topPrio", url.Values{"hashes": {h1}}); r.Code != http.StatusOK {
		t.Fatalf("topPrio benign ErrIllegalState = %d, want 200", r.Code)
	}
}

func TestTorrentsActions_LocationAndRenames(t *testing.T) {
	defer goleak.VerifyNone(t)

	t1, h1 := makeActionTestTask(t, 50, "5", task.StateSeeding, 1)
	fb := &fakeQBBackend{tasks: []*task.Task{t1}}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// setLocation: success, empty location -> 400, conflict -> 409.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setLocation", url.Values{"hashes": {h1}, "location": {"/mnt/media"}}); r.Code != http.StatusOK {
		t.Fatalf("setLocation = %d", r.Code)
	}
	if len(fb.moveLocCalls) != 1 || fb.moveLocCalls[0].req.Dir != "/mnt/media" || !fb.moveLocCalls[0].req.MoveFiles || !fb.moveLocCalls[0].req.AutoResume {
		t.Fatalf("setLocation call mismatch: %+v", fb.moveLocCalls)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setLocation", url.Values{"hashes": {h1}, "location": {"   "}}); r.Code != http.StatusBadRequest {
		t.Fatalf("setLocation empty = %d, want 400", r.Code)
	}
	fb.moveLocErr = engine.ErrFileConflict
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/setLocation", url.Values{"hashes": {h1}, "location": {"/mnt/dup"}}); r.Code != http.StatusConflict {
		t.Fatalf("setLocation conflict = %d, want 409", r.Code)
	}

	// rename: success, empty name -> 400, unknown hash -> 404.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/rename", url.Values{"hash": {h1}, "name": {"New Title"}}); r.Code != http.StatusOK || t1.Name != "New Title" {
		t.Fatalf("rename = (%d, name=%q)", r.Code, t1.Name)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/rename", url.Values{"hash": {h1}, "name": {""}}); r.Code != http.StatusBadRequest {
		t.Fatalf("rename empty = %d, want 400", r.Code)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/rename", url.Values{"hash": {mustQBIH(t, strings.Repeat("e", 40)).String()}, "name": {"X"}}); r.Code != http.StatusNotFound {
		t.Fatalf("rename unknown = %d, want 404", r.Code)
	}

	// renameFile & renameFolder: success, missing path -> 400, unknown hash -> 404, invalid path -> 400, conflict -> 409.
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/renameFile", url.Values{"hash": {h1}, "oldPath": {"Show/ep01.mkv"}, "newPath": {"Show/S01E01.mkv"}}); r.Code != http.StatusOK {
		t.Fatalf("renameFile = %d", r.Code)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/renameFolder", url.Values{"hash": {h1}, "oldPath": {"Show"}, "newPath": {"Series"}}); r.Code != http.StatusOK {
		t.Fatalf("renameFolder = %d", r.Code)
	}
	if len(fb.renamePathCall) != 2 || !fb.renamePathCall[0].req.AutoResume || fb.renamePathCall[1].req.NewPath != "Series" {
		t.Fatalf("renamePath calls = %+v", fb.renamePathCall)
	}
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/renameFile", url.Values{"hash": {h1}, "oldPath": {""}, "newPath": {"b"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("renameFile empty = %d, want 400", r.Code)
	}
	unknownHash := mustQBIH(t, strings.Repeat("e", 40)).String()
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/renameFolder", url.Values{"hash": {unknownHash}, "oldPath": {"a"}, "newPath": {"b"}}); r.Code != http.StatusNotFound {
		t.Fatalf("renameFolder unknown = %d, want 404", r.Code)
	}
	fb.renamePathErr = engine.ErrInvalidPath
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/renameFile", url.Values{"hash": {h1}, "oldPath": {"../bad"}, "newPath": {"b"}}); r.Code != http.StatusBadRequest {
		t.Fatalf("renameFile ErrInvalidPath = %d, want 400", r.Code)
	}
	fb.renamePathErr = engine.ErrFileConflict
	if r := doAuthedReq(h, "", http.MethodPost, "/api/v2/torrents/renameFolder", url.Values{"hash": {h1}, "oldPath": {"a"}, "newPath": {"b"}}); r.Code != http.StatusConflict {
		t.Fatalf("renameFolder ErrFileConflict = %d, want 409", r.Code)
	}
}
