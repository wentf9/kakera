package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func seedLocationTestTask(t *testing.T, fb *fakeAPIBackend, state task.TaskStateKind) *task.Task {
	t.Helper()
	added, err := fb.AddURI(context.Background(), engine.AddURIRequest{
		URIs: []string{"https://example.com/movie.mkv"},
	})
	if err != nil {
		t.Fatalf("AddURI: %v", err)
	}
	rel, err := pathalg.ParseLocalRootedDestFor("movie/movie.mkv", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	stored := fb.tasks[added.ID.String()]
	stored.Protocol = task.ProtocolBitTorrent
	stored.State = state
	stored.Progress = task.TaskProgress{
		TotalLength:     1024,
		CompletedLength: 1024,
		Bitfield:        []byte{0xc0},
		PieceLength:     512,
		NumPieces:       2,
	}
	stored.Files = []task.TaskFile{
		{Index: 0, RelPath: rel, Length: 1024, CompletedLength: 1024, Selected: true, Priority: 1},
	}
	if state == task.StateError {
		stored.ErrorKind = task.ErrorNotFound
		stored.ErrorMessage = "bt: seeding file missing: movie/movie.mkv"
	}
	cp := stored.Clone()
	return &cp
}

func assertLocationDetailProgress(t *testing.T, dto TaskDTO) {
	t.Helper()
	if dto.Progress.Bitfield != "c0" || dto.Progress.PieceLength != 512 || dto.Progress.NumPieces != 2 {
		t.Fatalf("expected detail progress fields (bitfield=c0 piece_length=512 num_pieces=2), got %+v", dto.Progress)
	}
}

func TestHandler_MoveTaskLocation_DefaultsAndExplicitFlags(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	tk := seedLocationTestTask(t, fb, task.StateSeeding)
	endpoint := "/kakera/api/v1/tasks/" + tk.ID.String() + "/location"

	// Default move_files (false) and omitted auto_resume -> AutoResume: true, Resume: false, dir trimmed.
	rec := doAPIReq(t, h, http.MethodPost, endpoint, `{"dir":"  /data/movies  "}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST location default = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var dto TaskDTO
	mustDecodeJSON(t, rec.Body.Bytes(), &dto)
	if dto.ID != tk.ID.String() || dto.Dir != "/data/movies" || dto.State != "seeding" {
		t.Fatalf("unexpected default DTO: %+v", dto)
	}
	assertLocationDetailProgress(t, dto)
	if len(dto.Files) != 1 || dto.Files[0].Path != "/data/movies/movie/movie.mkv" {
		t.Fatalf("expected updated file path, got %+v", dto.Files)
	}

	// Explicit move_files: true and auto_resume: false on seeding task -> 409 illegal_state even if resume: true.
	rec = doAPIReq(t, h, http.MethodPost, endpoint, `{"dir":"/data/archive","move_files":true,"auto_resume":false,"resume":true}`, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("POST location seeding auto_resume=false = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	var ae APIError
	mustDecodeJSON(t, rec.Body.Bytes(), &ae)
	if ae.Code != CodeIllegalState {
		t.Fatalf("code = %q, want %q", ae.Code, CodeIllegalState)
	}

	// Explicit auto_resume: null defaults to true.
	rec = doAPIReq(t, h, http.MethodPost, endpoint, `{"dir":"/data/null-auto","move_files":false,"auto_resume":null}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST location null auto_resume = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	mustDecodeJSON(t, rec.Body.Bytes(), &dto)
	assertLocationDetailProgress(t, dto)

	// Explicit move_files: true and auto_resume: false succeeds on paused task.
	paused := seedLocationTestTask(t, fb, task.StatePaused)
	rec = doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+paused.ID.String()+"/location", `{"dir":"/data/archive","move_files":true,"auto_resume":false}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST location paused explicit = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	mustDecodeJSON(t, rec.Body.Bytes(), &dto)
	if dto.Dir != "/data/archive" || dto.State != "paused" {
		t.Fatalf("unexpected paused DTO: %+v", dto)
	}
	assertLocationDetailProgress(t, dto)

	fb.mu.Lock()
	defer fb.mu.Unlock()
	if len(fb.moveLocationCalls) != 4 {
		t.Fatalf("moveLocationCalls = %d, want 4", len(fb.moveLocationCalls))
	}
	wantCalls := []fakeMoveLocationCall{
		{id: tk.ID, req: engine.MoveLocationRequest{Dir: "/data/movies", MoveFiles: false, AutoResume: true, Resume: false}},
		{id: tk.ID, req: engine.MoveLocationRequest{Dir: "/data/archive", MoveFiles: true, AutoResume: false, Resume: true}},
		{id: tk.ID, req: engine.MoveLocationRequest{Dir: "/data/null-auto", MoveFiles: false, AutoResume: true, Resume: false}},
		{id: paused.ID, req: engine.MoveLocationRequest{Dir: "/data/archive", MoveFiles: true, AutoResume: false, Resume: false}},
	}
	for i, want := range wantCalls {
		got := fb.moveLocationCalls[i]
		if got != want {
			t.Fatalf("call[%d] = %+v, want %+v", i, got, want)
		}
	}
	if len(fb.resumeCalls) != 0 || len(fb.getTaskCalls) != 0 {
		t.Fatalf("expected atomic MoveLocation with 0 secondary resume/get calls, got resume=%v get=%v", fb.resumeCalls, fb.getTaskCalls)
	}
}

type moveLocationResumeCase struct {
	name           string
	initState      task.TaskStateKind
	resumeFlag     bool
	wantFinalState string
}

func runMoveLocationResumeCase(t *testing.T, tc moveLocationResumeCase) {
	t.Helper()
	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	tk := seedLocationTestTask(t, fb, tc.initState)
	body := `{"dir":"/data/repointed","move_files":false,"auto_resume":true,"resume":false}`
	if tc.resumeFlag {
		body = `{"dir":"/data/repointed","move_files":false,"auto_resume":true,"resume":true}`
	}
	rec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+tk.ID.String()+"/location", body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST location = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var dto TaskDTO
	mustDecodeJSON(t, rec.Body.Bytes(), &dto)
	if dto.Dir != "/data/repointed" || dto.State != tc.wantFinalState {
		t.Fatalf("dto = (dir=%q state=%q), want (/data/repointed, %q)", dto.Dir, dto.State, tc.wantFinalState)
	}
	assertLocationDetailProgress(t, dto)
	if tc.resumeFlag && (tc.initState == task.StateError || tc.initState == task.StatePaused) && dto.ErrorKind != "" {
		t.Fatalf("expected cleared error_kind after atomic resume, got %q", dto.ErrorKind)
	}

	fb.mu.Lock()
	defer fb.mu.Unlock()
	if len(fb.moveLocationCalls) != 1 || fb.moveLocationCalls[0].req.Resume != tc.resumeFlag {
		t.Fatalf("moveLocationCalls = %+v, want 1 call with Resume=%v", fb.moveLocationCalls, tc.resumeFlag)
	}
	if len(fb.resumeCalls) != 0 || len(fb.getTaskCalls) != 0 {
		t.Fatalf("expected 0 non-atomic resume/get calls, got resume=%d get=%d", len(fb.resumeCalls), len(fb.getTaskCalls))
	}
}

func TestHandler_MoveTaskLocation_ResumeBehavior(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []moveLocationResumeCase{
		{
			name:           "error_with_resume_true",
			initState:      task.StateError,
			resumeFlag:     true,
			wantFinalState: "pending",
		},
		{
			name:           "paused_with_resume_true",
			initState:      task.StatePaused,
			resumeFlag:     true,
			wantFinalState: "pending",
		},
		{
			name:           "seeding_with_resume_true_noop",
			initState:      task.StateSeeding,
			resumeFlag:     true,
			wantFinalState: "seeding",
		},
		{
			name:           "completed_with_resume_true_noop",
			initState:      task.StateCompleted,
			resumeFlag:     true,
			wantFinalState: "completed",
		},
		{
			name:           "error_with_resume_false_stays_error",
			initState:      task.StateError,
			resumeFlag:     false,
			wantFinalState: "error",
		},
		{
			name:           "paused_with_resume_false_stays_paused",
			initState:      task.StatePaused,
			resumeFlag:     false,
			wantFinalState: "paused",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runMoveLocationResumeCase(t, tc)
		})
	}
}

func TestHandler_MoveTaskLocation_ValidationAndBackendErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{MaxBodyBytes: 256}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	tk := seedLocationTestTask(t, fb, task.StatePaused)
	validPath := "/kakera/api/v1/tasks/" + tk.ID.String() + "/location"

	assertLocationInputValidation(t, h, fb, validPath)
	assertLocationBackendErrors(t, h, fb, validPath)
}

func assertLocationInputValidation(t *testing.T, h *Handler, fb *fakeAPIBackend, validPath string) {
	t.Helper()
	// Non-POST methods must not dispatch to handleMoveTaskLocation (rejected by catch-all handleNotFound).
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec := doAPIReq(t, h, method, validPath, "", nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s location HTTP = %d, want 404 (body=%s)", method, rec.Code, rec.Body.String())
		}
		var methodErr APIError
		mustDecodeJSON(t, rec.Body.Bytes(), &methodErr)
		if methodErr.Code != CodeNotFound {
			t.Fatalf("%s location code = %q, want %q", method, methodErr.Code, CodeNotFound)
		}
	}

	inputCases := []struct {
		name        string
		path        string
		body        string
		headers     map[string]string
		wantHTTP    int
		wantCode    string
		wantMsgPart string
	}{
		{"invalid_task_id", "/kakera/api/v1/tasks/not-a-task-id/location", `{"dir":"/data/new"}`, nil, http.StatusBadRequest, CodeInvalidTaskID, ""},
		{
			name:        "missing_content_type",
			path:        validPath,
			body:        `{"dir":"/data/new"}`,
			headers:     map[string]string{"Content-Type": ""},
			wantHTTP:    http.StatusUnsupportedMediaType,
			wantCode:    CodeUnsupportedMediaType,
			wantMsgPart: "application/json",
		},
		{
			name:        "text_plain_content_type",
			path:        validPath,
			body:        `{"dir":"/data/new"}`,
			headers:     map[string]string{"Content-Type": "text/plain; charset=utf-8"},
			wantHTTP:    http.StatusUnsupportedMediaType,
			wantCode:    CodeUnsupportedMediaType,
			wantMsgPart: "application/json",
		},
		{
			name:        "form_content_type",
			path:        validPath,
			body:        `{"dir":"/data/new"}`,
			headers:     map[string]string{"Content-Type": "application/x-www-form-urlencoded"},
			wantHTTP:    http.StatusUnsupportedMediaType,
			wantCode:    CodeUnsupportedMediaType,
			wantMsgPart: "application/json",
		},
		{"empty_body", validPath, ``, map[string]string{"Content-Type": "application/json"}, http.StatusBadRequest, CodeBadRequest, ""},
		{"non_object_json", validPath, `["/data/new"]`, nil, http.StatusBadRequest, CodeBadRequest, ""},
		{"unknown_field", validPath, `{"dir":"/data/new","unknown_flag":true}`, nil, http.StatusBadRequest, CodeBadRequest, ""},
		{"trailing_garbage", validPath, `{"dir":"/data/new"} trailing`, nil, http.StatusBadRequest, CodeBadRequest, ""},
		{"oversized_body", validPath, `{"dir":"/` + strings.Repeat("a", 300) + `"}`, nil, http.StatusBadRequest, CodeBadRequest, "exceeds maximum size"},
		{"missing_dir", validPath, `{"move_files":false}`, nil, http.StatusBadRequest, CodeInvalidPath, "dir must not be empty"},
		{"empty_dir", validPath, `{"dir":""}`, nil, http.StatusBadRequest, CodeInvalidPath, "dir must not be empty"},
		{"whitespace_dir", validPath, `{"dir":"   "}`, nil, http.StatusBadRequest, CodeInvalidPath, "dir must not be empty"},
		{"nul_in_dir", validPath, `{"dir":"/data/a\u0000b"}`, nil, http.StatusBadRequest, CodeInvalidPath, "NUL or newline"},
		{"cr_in_dir", validPath, `{"dir":"/data/a\rb"}`, nil, http.StatusBadRequest, CodeInvalidPath, "NUL or newline"},
		{"lf_in_dir", validPath, `{"dir":"/data/a\nb"}`, nil, http.StatusBadRequest, CodeInvalidPath, "NUL or newline"},
		{"trailing_lf_in_dir", validPath, `{"dir":"/data/movies\n"}`, nil, http.StatusBadRequest, CodeInvalidPath, "NUL or newline"},
	}

	for _, tc := range inputCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doAPIReq(t, h, http.MethodPost, tc.path, tc.body, tc.headers)
			if rec.Code != tc.wantHTTP {
				t.Fatalf("HTTP = %d, want %d (body=%s)", rec.Code, tc.wantHTTP, rec.Body.String())
			}
			var ae APIError
			mustDecodeJSON(t, rec.Body.Bytes(), &ae)
			if ae.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q (msg=%q)", ae.Code, tc.wantCode, ae.Message)
			}
			if tc.wantMsgPart != "" && !strings.Contains(ae.Message, tc.wantMsgPart) {
				t.Fatalf("message = %q, want substring %q", ae.Message, tc.wantMsgPart)
			}
		})
	}

	fb.mu.Lock()
	if len(fb.moveLocationCalls) != 0 {
		fb.mu.Unlock()
		t.Fatalf("expected 0 backend calls for invalid requests, got %d", len(fb.moveLocationCalls))
	}
	fb.mu.Unlock()
}

func assertLocationBackendErrors(t *testing.T, h *Handler, fb *fakeAPIBackend, validPath string) {
	t.Helper()
	// Backend-validated relative path -> 400 invalid_path.
	rec := doAPIReq(t, h, http.MethodPost, validPath, `{"dir":"relative/path"}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("relative path HTTP = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	var ae APIError
	mustDecodeJSON(t, rec.Body.Bytes(), &ae)
	if ae.Code != CodeInvalidPath {
		t.Fatalf("relative path code = %q, want %q", ae.Code, CodeInvalidPath)
	}

	// Missing task -> 404 not_found.
	rec = doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/0000000000009999/location", `{"dir":"/data/new"}`, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing task HTTP = %d, want 404 (body=%s)", rec.Code, rec.Body.String())
	}
	mustDecodeJSON(t, rec.Body.Bytes(), &ae)
	if ae.Code != CodeNotFound {
		t.Fatalf("missing task code = %q, want %q", ae.Code, CodeNotFound)
	}

	// Backend conflict / state / space / closed errors.
	backendErrCases := []struct {
		name     string
		err      error
		wantHTTP int
		wantCode string
	}{
		{"file_conflict", engine.ErrFileConflict, http.StatusConflict, CodeFileConflict},
		{"illegal_state", engine.ErrIllegalState, http.StatusConflict, CodeIllegalState},
		{"not_interruptible", engine.ErrNotInterruptible, http.StatusConflict, CodeNotInterruptible},
		{"insufficient_space", engine.ErrInsufficientSpace, http.StatusInsufficientStorage, CodeInsufficientSpace},
		{"permission_denied", engine.ErrPermissionDenied, http.StatusForbidden, CodePermissionDenied},
		{"engine_closed", engine.ErrEngineClosed, http.StatusServiceUnavailable, CodeEngineClosed},
	}
	for _, tc := range backendErrCases {
		t.Run(tc.name, func(t *testing.T) {
			fb.mu.Lock()
			fb.moveLocationErr = tc.err
			fb.mu.Unlock()
			defer func() {
				fb.mu.Lock()
				fb.moveLocationErr = nil
				fb.mu.Unlock()
			}()

			r := doAPIReq(t, h, http.MethodPost, validPath, `{"dir":"/data/new"}`, nil)
			if r.Code != tc.wantHTTP {
				t.Fatalf("HTTP = %d, want %d (body=%s)", r.Code, tc.wantHTTP, r.Body.String())
			}
			var errResp APIError
			mustDecodeJSON(t, r.Body.Bytes(), &errResp)
			if errResp.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q (msg=%q)", errResp.Code, tc.wantCode, errResp.Message)
			}
		})
	}
}

func TestHandler_MoveTaskLocation_Authorization(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{Secret: secret.New("s3cr3t-location-token")}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	tk := seedLocationTestTask(t, fb, task.StatePaused)
	path := "/kakera/api/v1/tasks/" + tk.ID.String() + "/location"
	body := `{"dir":"/data/authed","move_files":false,"resume":true}`

	// Missing Authorization header -> 401.
	rec := doAPIReq(t, h, http.MethodPost, path, body, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth HTTP = %d, want 401 (body=%s)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer realm="kakera"` {
		t.Fatalf("WWW-Authenticate = %q", got)
	}
	var ae APIError
	mustDecodeJSON(t, rec.Body.Bytes(), &ae)
	if ae.Code != CodeUnauthorized {
		t.Fatalf("code = %q, want %q", ae.Code, CodeUnauthorized)
	}

	// Wrong bearer token -> 401.
	rec = doAPIReq(t, h, http.MethodPost, path, body, map[string]string{
		"Authorization": "Bearer wrong-token",
	})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong auth HTTP = %d, want 401 (body=%s)", rec.Code, rec.Body.String())
	}

	fb.mu.Lock()
	if len(fb.moveLocationCalls) != 0 {
		fb.mu.Unlock()
		t.Fatalf("backend should not be called when unauthorized, got %d calls", len(fb.moveLocationCalls))
	}
	fb.mu.Unlock()

	// Valid bearer token -> 200 OK.
	rec = doAPIReq(t, h, http.MethodPost, path, body, map[string]string{
		"Authorization": "Bearer s3cr3t-location-token",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("valid auth HTTP = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var dto TaskDTO
	mustDecodeJSON(t, rec.Body.Bytes(), &dto)
	if dto.Dir != "/data/authed" || dto.State != "pending" {
		t.Fatalf("authed dto = (dir=%q state=%q), want (/data/authed, pending)", dto.Dir, dto.State)
	}
	assertLocationDetailProgress(t, dto)
}

type moveLocationSameDirCase struct {
	name           string
	initState      task.TaskStateKind
	body           string
	wantFinalState string
}

func runMoveLocationSameDirCase(t *testing.T, tc moveLocationSameDirCase) {
	t.Helper()
	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	tk := seedLocationTestTask(t, fb, tc.initState)
	curDir, err := pathalg.ParseLocalDirFor("/data/current", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	fb.mu.Lock()
	fb.tasks[tk.ID.String()].TargetDir = curDir
	fb.mu.Unlock()

	rec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+tk.ID.String()+"/location", tc.body, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST location sameDir = (%d, %s), want 200", rec.Code, rec.Body.String())
	}
	var dto TaskDTO
	mustDecodeJSON(t, rec.Body.Bytes(), &dto)
	if dto.Dir != "/data/current" || dto.State != tc.wantFinalState {
		t.Fatalf("dto = (dir=%q state=%q), want (/data/current, %q)", dto.Dir, dto.State, tc.wantFinalState)
	}
	assertLocationDetailProgress(t, dto)
	if tc.initState == task.StateError && (dto.ErrorKind != "" || dto.ErrorMessage != "") {
		t.Fatalf("expected cleared error fields after sameDir resume, got kind=%q msg=%q", dto.ErrorKind, dto.ErrorMessage)
	}

	fb.mu.Lock()
	pinnedDir, hasDir := fb.tasks[tk.ID.String()].Options.Dir.Get()
	resumeCalls := len(fb.resumeCalls)
	getCalls := len(fb.getTaskCalls)
	fb.mu.Unlock()
	if !hasDir || pinnedDir != "/data/current" {
		t.Fatalf("Options.Dir = (%q, %v), want (/data/current, true)", pinnedDir, hasDir)
	}
	if resumeCalls != 0 || getCalls != 0 {
		t.Fatalf("expected 0 non-atomic resume/get calls, got resume=%d get=%d", resumeCalls, getCalls)
	}
}

func TestHandler_MoveTaskLocation_SameDirAndResume(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []moveLocationSameDirCase{
		{
			name:           "paused_same_dir_resume_true",
			initState:      task.StatePaused,
			body:           `{"dir":"/data/current","move_files":false,"resume":true}`,
			wantFinalState: "pending",
		},
		{
			name:           "error_same_dir_resume_true",
			initState:      task.StateError,
			body:           `{"dir":"/data/current","move_files":false,"resume":true}`,
			wantFinalState: "pending",
		},
		{
			name:           "seeding_same_dir_auto_resume_false_resume_true",
			initState:      task.StateSeeding,
			body:           `{"dir":"/data/current","move_files":true,"auto_resume":false,"resume":true}`,
			wantFinalState: "seeding",
		},
		{
			name:           "completed_same_dir_resume_true",
			initState:      task.StateCompleted,
			body:           `{"dir":"/data/current","move_files":false,"resume":true}`,
			wantFinalState: "completed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runMoveLocationSameDirCase(t, tc)
		})
	}
}

func TestHandler_MoveTaskLocation_NonMovableStates(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name     string
		state    task.TaskStateKind
		wantHTTP int
		wantCode string
	}{
		{"finalizing", task.StateFinalizing, http.StatusConflict, CodeNotInterruptible},
		{"verifying", task.StateVerifying, http.StatusConflict, CodeIllegalState},
		{"removed", task.StateRemoved, http.StatusConflict, CodeIllegalState},
	}

	for _, tc := range cases {
		for _, dirCase := range []struct {
			suffix string
			dst    string
		}{
			{"different_dir", "/data/moved"},
			{"same_dir", "/data/current"},
		} {
			t.Run(tc.name+"/"+dirCase.suffix, func(t *testing.T) {
				fb := newFakeAPIBackend(t)
				h, err := newHandlerWithBackend(Config{}, fb)
				if err != nil {
					t.Fatalf("newHandlerWithBackend: %v", err)
				}
				defer func() { _ = h.Shutdown(context.Background()) }()

				tk := seedLocationTestTask(t, fb, tc.state)
				curDir, err := pathalg.ParseLocalDirFor("/data/current", pathalg.LocalPathFlavorPOSIX)
				if err != nil {
					t.Fatalf("ParseLocalDirFor: %v", err)
				}
				fb.mu.Lock()
				fb.tasks[tk.ID.String()].TargetDir = curDir
				fb.mu.Unlock()

				body := `{"dir":"` + dirCase.dst + `","move_files":false,"resume":true}`
				rec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+tk.ID.String()+"/location", body, nil)
				if rec.Code != tc.wantHTTP {
					t.Fatalf("POST location (%s/%s) = (%d, %s), want %d", tc.name, dirCase.suffix, rec.Code, rec.Body.String(), tc.wantHTTP)
				}
				var ae APIError
				mustDecodeJSON(t, rec.Body.Bytes(), &ae)
				if ae.Code != tc.wantCode {
					t.Fatalf("code = %q, want %q (msg=%q)", ae.Code, tc.wantCode, ae.Message)
				}

				fb.mu.Lock()
				gotDir := fb.tasks[tk.ID.String()].TargetDir.Raw()
				gotState := fb.tasks[tk.ID.String()].State
				fb.mu.Unlock()
				if gotDir != "/data/current" || gotState != tc.state {
					t.Fatalf("task mutated on rejected move: dir=%q state=%v, want (/data/current, %v)", gotDir, gotState, tc.state)
				}
			})
		}
	}
}
