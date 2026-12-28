package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func seedFakeBTTask(t *testing.T, fb *fakeAPIBackend, state task.TaskStateKind) string {
	t.Helper()
	fb.mu.Lock()
	defer fb.mu.Unlock()
	id := fb.newTaskID()
	dir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	d1, err := pathalg.ParseLocalRootedDestFor("album/a.bin", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := pathalg.ParseLocalRootedDestFor("album/b.bin", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	fb.tasks[id.String()] = &task.Task{
		ID:        id,
		Protocol:  task.ProtocolBitTorrent,
		State:     state,
		Name:      "album",
		URIs:      []string{"magnet:?xt=urn:btih:0000000000000000000000000000000000000001"},
		TargetDir: dir,
		Files: []task.TaskFile{
			{Index: 0, RelPath: d1, Length: 100, Selected: true, Priority: task.FilePriorityNormal},
			{Index: 1, RelPath: d2, Length: 200, Selected: true, Priority: task.FilePriorityLow},
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	fb.order = append(fb.order, id.String())
	return id.String()
}

func TestHandler_PatchTaskFiles_ValidationAndUpdates(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	btID := seedFakeBTTask(t, fb, task.StatePaused)
	freshRollbackID := seedFakeBTTask(t, fb, task.StatePaused)
	seedID := seedFakeBTTask(t, fb, task.StateSeeding)
	finID := seedFakeBTTask(t, fb, task.StateFinalizing)
	httpTask := createTestHTTP(t, h, "one.iso")

	getRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+btID, "", nil)
	var gotDTO TaskDTO
	mustDecodeJSON(t, getRec.Body.Bytes(), &gotDTO)
	if len(gotDTO.Files) != 2 || gotDTO.Files[0].Index != 0 || gotDTO.Files[1].Index != 1 ||
		gotDTO.Files[0].Priority != 0 || gotDTO.Files[1].Priority != -1 {
		t.Fatalf("GET files = %+v, want 0-based indices (0, 1) and priorities (0, -1)", gotDTO.Files)
	}

	badBodies := []string{
		`{"files":[]}`,
		`{"files":[{"priority":1}]}`,
		`{"files":[{"index":-1,"priority":1}]}`,
		`{"files":[{"index":2,"priority":1}]}`,
		`{"files":[{"index":0,"priority":1},{"index":0,"priority":2}]}`,
		`{"files":[{"index":0}]}`,
		`{"files":[{"index":0,"priority":3}]}`,
		`{"files":[{"index":0,"priority":-2}]}`,
		`{"files":[{"index":0,"selected":false},{"index":1,"selected":false}]}`,
		`{"files":[{"index":0,"priority":1}],"unknown":true}`,
	}
	for _, body := range badBodies {
		if r := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/tasks/"+btID+"/files", body, nil); r.Code != http.StatusBadRequest {
			t.Errorf("PATCH %s = (%d, %q), want 400", body, r.Code, r.Body.String())
		}
	}

	nonBTPath := "/kakera/api/v1/tasks/" + httpTask.ID + "/files"
	if r := doAPIReq(t, h, http.MethodPatch, nonBTPath, `{"files":[{"index":0,"priority":1}]}`, nil); r.Code != http.StatusConflict && r.Code != http.StatusBadRequest {
		t.Errorf("non-BT PATCH = (%d, %q)", r.Code, r.Body.String())
	}
	for _, tc := range []struct {
		name string
		id   string
	}{
		{"seeding", seedID},
		{"finalizing", finID},
	} {
		if r := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/tasks/"+tc.id+"/files", `{"files":[{"index":0,"priority":1}]}`, nil); r.Code != http.StatusConflict {
			t.Errorf("%s PATCH = (%d, %q), want 409", tc.name, r.Code, r.Body.String())
		}
	}

	rPrio := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/tasks/"+btID+"/files", `{"files":[{"index":0,"priority":2}]}`, nil)
	if rPrio.Code != http.StatusOK {
		t.Fatalf("priority-only PATCH = (%d, %q)", rPrio.Code, rPrio.Body.String())
	}
	mustDecodeJSON(t, rPrio.Body.Bytes(), &gotDTO)
	if gotDTO.Files[0].Priority != 2 || gotDTO.Files[1].Priority != -1 || !gotDTO.Files[0].Selected {
		t.Fatalf("after priority PATCH: %+v", gotDTO.Files)
	}

	rBoth := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/tasks/"+btID+"/files", `{"files":[{"index":0,"priority":1},{"index":1,"selected":false}]}`, nil)
	if rBoth.Code != http.StatusOK {
		t.Fatalf("combined PATCH = (%d, %q)", rBoth.Code, rBoth.Body.String())
	}
	mustDecodeJSON(t, rBoth.Body.Bytes(), &gotDTO)
	if gotDTO.Files[0].Priority != 1 || !gotDTO.Files[0].Selected || gotDTO.Files[1].Selected {
		t.Fatalf("after combined PATCH: %+v", gotDTO.Files)
	}

	// Rollback when a prior explicit SelectFile override existed.
	fb.mu.Lock()
	fb.setPrioErr = engine.ErrIllegalState
	fb.mu.Unlock()
	rFail := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/tasks/"+btID+"/files", `{"files":[{"index":0,"priority":0},{"index":1,"selected":true}]}`, nil)
	fb.mu.Lock()
	fb.setPrioErr = nil
	fb.mu.Unlock()
	if rFail.Code != http.StatusConflict {
		t.Fatalf("failing SetFilePriorities PATCH = (%d, %q), want 409", rFail.Code, rFail.Body.String())
	}
	afterFail := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+btID, "", nil)
	mustDecodeJSON(t, afterFail.Body.Bytes(), &gotDTO)
	if gotDTO.Files[1].Selected {
		t.Fatalf("selection was not rolled back after SetFilePriorities failure: %+v", gotDTO.Files)
	}

	// Rollback when prior SelectFile was None (clears via ClearPatch and restores all selected).
	fb.mu.Lock()
	fb.setPrioErr = engine.ErrIllegalState
	fb.mu.Unlock()
	rFailClear := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/tasks/"+freshRollbackID+"/files", `{"files":[{"index":0,"priority":1},{"index":1,"selected":false}]}`, nil)
	fb.mu.Lock()
	fb.setPrioErr = nil
	fb.mu.Unlock()
	if rFailClear.Code != http.StatusConflict {
		t.Fatalf("failing fresh rollback PATCH = (%d, %q), want 409", rFailClear.Code, rFailClear.Body.String())
	}
	fb.mu.Lock()
	clearedSel := fb.tasks[freshRollbackID].Options.SelectFile.IsNone()
	file1Sel := fb.tasks[freshRollbackID].Files[1].Selected
	fb.mu.Unlock()
	if !clearedSel || !file1Sel {
		t.Fatalf("ClearPatch rollback failed: selectFileNone=%v file1Selected=%v, want true/true", clearedSel, file1Sel)
	}
}

func TestHandler_RecheckTaskAndVerifiedLength(t *testing.T) {
	defer goleak.VerifyNone(t)
	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	btID := seedFakeBTTask(t, fb, task.StateCompleted)

	if r := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/not-a-task-id/recheck", "", nil); r.Code != http.StatusBadRequest {
		t.Fatalf("bad task id recheck = (%d, %q), want 400", r.Code, r.Body.String())
	}
	if r := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/0000000000009999/recheck", "", nil); r.Code != http.StatusNotFound {
		t.Fatalf("missing task id recheck = (%d, %q), want 404", r.Code, r.Body.String())
	}

	fb.mu.Lock()
	fb.tasks[btID].Metrics.VerifiedLength = 512
	fb.mu.Unlock()
	rBefore := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+btID, "", nil)
	var beforeDTO TaskDTO
	mustDecodeJSON(t, rBefore.Body.Bytes(), &beforeDTO)
	if beforeDTO.Metrics.VerifiedLength != 0 {
		t.Fatalf("completed task exposed verified_length=%d, want 0", beforeDTO.Metrics.VerifiedLength)
	}

	for _, wantErr := range []error{engine.ErrIllegalState, engine.ErrNotInterruptible} {
		fb.mu.Lock()
		fb.recheckErr = wantErr
		fb.mu.Unlock()
		rConflict := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+btID+"/recheck", "", nil)
		if rConflict.Code != http.StatusConflict {
			t.Fatalf("recheck(%v) = (%d, %q), want 409", wantErr, rConflict.Code, rConflict.Body.String())
		}
	}
	fb.mu.Lock()
	fb.recheckErr = nil
	fb.mu.Unlock()

	rOK := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+btID+"/recheck", "", nil)
	if rOK.Code != http.StatusOK {
		t.Fatalf("recheck OK = (%d, %q), want 200", rOK.Code, rOK.Body.String())
	}
	var status StatusResponse
	mustDecodeJSON(t, rOK.Body.Bytes(), &status)
	if status.Status != "ok" {
		t.Fatalf("status = %+v, want ok", status)
	}
	rVer := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+btID, "", nil)
	var verDTO TaskDTO
	mustDecodeJSON(t, rVer.Body.Bytes(), &verDTO)
	if verDTO.State != "verifying" || verDTO.Metrics.VerifiedLength != 512 {
		t.Fatalf("verifying DTO = (state=%q verified_length=%d), want (verifying, 512)", verDTO.State, verDTO.Metrics.VerifiedLength)
	}
}
