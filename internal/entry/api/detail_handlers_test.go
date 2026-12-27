package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
)

func TestHandler_GetTaskPeers_ValidAndEmpty(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	btGID := seedFakeBTTask(t, fb, task.StateActive)
	httpTask := createTestHTTP(t, h, "plain.bin")

	fb.mu.Lock()
	fb.peers[btGID] = []engine.PeerInfo{
		{
			PeerID:        "-qB4520-abcdef123456",
			IP:            "203.0.113.10",
			Port:          51413,
			Bitfield:      "ffff",
			AmChoking:     false,
			PeerChoking:   false,
			Seeder:        true,
			DownloadSpeed: 524288,
			UploadSpeed:   131072,
		},
		{
			PeerID:        "-KK2000-%00%01%FFabc",
			IP:            "2001:db8::42",
			Port:          6881,
			Bitfield:      "",
			AmChoking:     true,
			PeerChoking:   false,
			Seeder:        false,
			DownloadSpeed: 65536,
			UploadSpeed:   0,
		},
		{
			PeerID:        "-TR4000-negvals00000",
			IP:            "198.51.100.7",
			Port:          -1,
			Bitfield:      "80",
			AmChoking:     true,
			PeerChoking:   true,
			Seeder:        false,
			DownloadSpeed: -100,
			UploadSpeed:   -250,
		},
	}
	fb.mu.Unlock()

	rec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+btGID+"/peers", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /peers = (%d, %q), want 200", rec.Code, rec.Body.String())
	}
	var resp TaskPeersResponse
	mustDecodeJSON(t, rec.Body.Bytes(), &resp)
	wantPeers := []TaskPeerDTO{
		{
			PeerID:        "-qB4520-abcdef123456",
			IP:            "203.0.113.10",
			Port:          51413,
			Bitfield:      "ffff",
			AmChoking:     false,
			PeerChoking:   false,
			Seeder:        true,
			DownloadSpeed: 524288,
			UploadSpeed:   131072,
		},
		{
			PeerID:        "-KK2000-%00%01%FFabc",
			IP:            "2001:db8::42",
			Port:          6881,
			Bitfield:      "",
			AmChoking:     true,
			PeerChoking:   false,
			Seeder:        false,
			DownloadSpeed: 65536,
			UploadSpeed:   0,
		},
		{
			PeerID:        "-TR4000-negvals00000",
			IP:            "198.51.100.7",
			Port:          0,
			Bitfield:      "80",
			AmChoking:     true,
			PeerChoking:   true,
			Seeder:        false,
			DownloadSpeed: 0,
			UploadSpeed:   0,
		},
	}
	if resp.GID != btGID || !slices.Equal(resp.Peers, wantPeers) {
		t.Fatalf("GET /peers response = %+v, want gid=%q peers=%+v", resp, btGID, wantPeers)
	}
	if strings.Contains(rec.Body.String(), `"bitfield":""`) {
		t.Fatalf("expected empty peer bitfield to be omitted, got %s", rec.Body.String())
	}

	emptyRec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+httpTask.GID+"/peers", "", nil)
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("GET empty /peers = (%d, %q), want 200", emptyRec.Code, emptyRec.Body.String())
	}
	if !strings.Contains(emptyRec.Body.String(), `"peers":[]`) || strings.Contains(emptyRec.Body.String(), `"peers":null`) {
		t.Fatalf("expected non-null empty peers array, got %s", emptyRec.Body.String())
	}
	var emptyResp TaskPeersResponse
	mustDecodeJSON(t, emptyRec.Body.Bytes(), &emptyResp)
	if emptyResp.GID != httpTask.GID || emptyResp.Peers == nil || len(emptyResp.Peers) != 0 {
		t.Fatalf("decoded empty peers = %+v", emptyResp)
	}
}

func TestHandler_GetTaskPeers_ErrorsAndDelegation(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	btGID := seedFakeBTTask(t, fb, task.StateActive)

	assertAPIError(t, doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/not-a-valid-gid/peers", "", nil),
		http.StatusBadRequest, CodeInvalidGID)
	assertAPIError(t, doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/0000000000009999/peers", "", nil),
		http.StatusNotFound, CodeNotFound)

	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"engine_closed", engine.ErrEngineClosed, http.StatusServiceUnavailable, CodeEngineClosed},
		{"deadline_exceeded", context.DeadlineExceeded, http.StatusGatewayTimeout, CodeRequestTimeout},
		{
			"redacted_transient",
			fmt.Errorf("%w: https://user:SuperSecretPass99@tracker.example.com/announce?passkey=PKSECRET88", engine.ErrRemoteTransient),
			http.StatusServiceUnavailable,
			CodeRemoteTransient,
		},
	} {
		fb.mu.Lock()
		fb.peersErr = tc.err
		fb.mu.Unlock()
		rec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+btGID+"/peers", "", nil)
		fb.mu.Lock()
		fb.peersErr = nil
		fb.mu.Unlock()
		assertAPIError(t, rec, tc.wantStatus, tc.wantCode)
		if strings.Contains(rec.Body.String(), "SuperSecretPass99") || strings.Contains(rec.Body.String(), "PKSECRET88") {
			t.Fatalf("%s leaked credentials in error response: %s", tc.name, rec.Body.String())
		}
	}

	validGID, err := task.ParseGID(btGID)
	if err != nil {
		t.Fatalf("ParseGID: %v", err)
	}
	var zeroEng engine.Engine
	if _, err := (engineBackend{eng: &zeroEng}).GetPeers(context.Background(), validGID); !errors.Is(err, engine.ErrEngineClosed) {
		t.Fatalf("engineBackend.GetPeers(zero engine) = %v, want ErrEngineClosed", err)
	}
}

func TestHandler_GetTaskPeers_Unauthorized(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{
		Secret: secret.New("peer-secret-token"),
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	btGID := seedFakeBTTask(t, fb, task.StateActive)
	path := "/api/v2/tasks/" + btGID + "/peers"

	noAuth := doAPIReq(t, h, http.MethodGet, path, "", nil)
	if noAuth.Code != http.StatusUnauthorized || noAuth.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("unauthenticated GET /peers = (%d, %q)", noAuth.Code, noAuth.Body.String())
	}

	wrongAuth := doAPIReq(t, h, http.MethodGet, path, "", map[string]string{
		"Authorization": "Bearer wrong-token",
	})
	if wrongAuth.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token GET /peers = (%d, %q)", wrongAuth.Code, wrongAuth.Body.String())
	}

	for _, hdrs := range []map[string]string{
		{"Authorization": "Bearer peer-secret-token"},
		{"X-Kakera-Token": "peer-secret-token"},
	} {
		okRec := doAPIReq(t, h, http.MethodGet, path, "", hdrs)
		if okRec.Code != http.StatusOK {
			t.Fatalf("authenticated GET /peers (%v) = (%d, %q), want 200", hdrs, okRec.Code, okRec.Body.String())
		}
	}
}

func TestHandler_GetTaskDetail_BTAndHLSBitfield(t *testing.T) {
	defer goleak.VerifyNone(t)

	const mib = int64(1 << 20)
	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	btGID := seedFakeBTTask(t, fb, task.StateActive)
	fb.mu.Lock()
	fb.tasks[btGID].Progress.Bitfield = []byte{0xff, 0x80}
	fb.tasks[btGID].Progress.PieceLength = 262144
	fb.tasks[btGID].Progress.NumPieces = 9
	fb.mu.Unlock()

	btRec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+btGID, "", nil)
	btDTO := mustDecodeOKTask(t, btRec)
	if btDTO.Bitfield != "ff80" || btDTO.PieceLength != 262144 || btDTO.NumPieces != 9 || len(btDTO.Segments) != 0 {
		t.Fatalf("BT detail DTO = %+v", btDTO)
	}
	assertBodyOmitsKeys(t, btRec.Body.String(), `"segments"`)

	btPendingGID := seedFakeBTTask(t, fb, task.StateResolving)
	fb.mu.Lock()
	fb.tasks[btPendingGID].Progress.TotalLength = 4 * mib
	fb.tasks[btPendingGID].Progress.PieceLength = -10
	fb.tasks[btPendingGID].Progress.NumPieces = -3
	fb.mu.Unlock()

	btPendRec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+btPendingGID, "", nil)
	_ = mustDecodeOKTask(t, btPendRec)
	assertBodyOmitsKeys(t, btPendRec.Body.String(), `"bitfield"`, `"piece_length"`, `"num_pieces"`, `"segments"`)

	hlsGID := seedFakeHLSTask(t, fb)
	hlsRec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+hlsGID, "", nil)
	hlsDTO := mustDecodeOKTask(t, hlsRec)
	if hlsDTO.Bitfield != "e0" || hlsDTO.NumPieces != 3 || hlsDTO.PieceLength != 0 || len(hlsDTO.Segments) != 0 {
		t.Fatalf("HLS detail DTO = %+v", hlsDTO)
	}
	assertBodyOmitsKeys(t, hlsRec.Body.String(), `"piece_length"`, `"segments"`)

	nilDTO := mapTaskToDetailDTO(nil)
	if nilDTO.URIs == nil || nilDTO.Files == nil || nilDTO.Bitfield != "" || nilDTO.Segments != nil {
		t.Fatalf("mapTaskToDetailDTO(nil) = %+v", nilDTO)
	}
}

func TestHandler_GetTaskDetail_HTTPProjectionAndSegmentCap(t *testing.T) {
	defer goleak.VerifyNone(t)

	const mib = int64(1 << 20)
	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	httpTask := createTestHTTP(t, h, "http-range.bin")
	segs := mustIntervalSet(t,
		interval.Range{Start: 0, End: mib},
		interval.Range{Start: 2 * mib, End: 3 * mib},
	)
	fb.mu.Lock()
	fb.tasks[httpTask.GID].Progress.TotalLength = 4 * mib
	fb.tasks[httpTask.GID].Progress.CompletedLength = 2 * mib
	fb.tasks[httpTask.GID].Progress.Segments = segs
	fb.mu.Unlock()

	httpDTO := mustDecodeOKTask(t, doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+httpTask.GID, "", nil))
	if httpDTO.Bitfield != "a0" || httpDTO.PieceLength != mib || httpDTO.NumPieces != 4 {
		t.Fatalf("HTTP projected geometry = (bf=%q pl=%d np=%d), want (a0, %d, 4)",
			httpDTO.Bitfield, httpDTO.PieceLength, httpDTO.NumPieces, mib)
	}
	wantSegs := []TaskSegmentDTO{
		{Start: 0, End: mib},
		{Start: 2 * mib, End: 3 * mib},
	}
	if !slices.Equal(httpDTO.Segments, wantSegs) {
		t.Fatalf("HTTP segments = %+v, want %+v", httpDTO.Segments, wantSegs)
	}

	manyTask := createTestHTTP(t, h, "many-segs.bin")
	ranges := make([]interval.Range, 0, 301)
	for i := range 300 {
		start := int64(i) * 4096
		ranges = append(ranges, interval.Range{Start: start, End: start + 1024})
	}
	ranges = append(ranges, interval.Range{Start: 3 * mib, End: 4 * mib})
	manySet := mustIntervalSet(t, ranges...)
	fb.mu.Lock()
	fb.tasks[manyTask.GID].Progress.TotalLength = 4 * mib
	fb.tasks[manyTask.GID].Progress.Segments = manySet
	fb.mu.Unlock()

	manyDTO := mustDecodeOKTask(t, doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+manyTask.GID, "", nil))
	if len(manyDTO.Segments) != maxDetailSegments {
		t.Fatalf("len(segments) = %d, want cap %d", len(manyDTO.Segments), maxDetailSegments)
	}
	wantLast := TaskSegmentDTO{
		Start: int64(maxDetailSegments-1) * 4096,
		End:   int64(maxDetailSegments-1)*4096 + 1024,
	}
	if manyDTO.Segments[0] != (TaskSegmentDTO{Start: 0, End: 1024}) || manyDTO.Segments[maxDetailSegments-1] != wantLast {
		t.Fatalf("unexpected capped segment bounds: first=%+v last=%+v", manyDTO.Segments[0], manyDTO.Segments[maxDetailSegments-1])
	}
	if manyDTO.Bitfield != "10" || manyDTO.PieceLength != mib || manyDTO.NumPieces != 4 {
		t.Fatalf("many-segs projected bitfield = (bf=%q pl=%d np=%d), want (10, %d, 4)",
			manyDTO.Bitfield, manyDTO.PieceLength, manyDTO.NumPieces, mib)
	}
}

func TestHandler_GetTaskDetail_UnknownLengthAndEmptySegments(t *testing.T) {
	defer goleak.VerifyNone(t)

	const mib = int64(1 << 20)
	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	unknownEmpty := createTestHTTP(t, h, "unknown-empty.bin")
	fb.mu.Lock()
	fb.tasks[unknownEmpty.GID].Progress.TotalLength = task.UnknownLength
	fb.mu.Unlock()

	unkEmptyRec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+unknownEmpty.GID, "", nil)
	_ = mustDecodeOKTask(t, unkEmptyRec)
	assertBodyOmitsKeys(t, unkEmptyRec.Body.String(), `"bitfield"`, `"piece_length"`, `"num_pieces"`, `"segments"`)

	unknownWithSeg := createTestHTTP(t, h, "unknown-seg.bin")
	unkSegSet := mustIntervalSet(t, interval.Range{Start: 0, End: 8192})
	fb.mu.Lock()
	fb.tasks[unknownWithSeg.GID].Progress.TotalLength = task.UnknownLength
	fb.tasks[unknownWithSeg.GID].Progress.Segments = unkSegSet
	fb.mu.Unlock()

	unkSegRec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+unknownWithSeg.GID, "", nil)
	unkSegDTO := mustDecodeOKTask(t, unkSegRec)
	assertBodyOmitsKeys(t, unkSegRec.Body.String(), `"bitfield"`, `"piece_length"`, `"num_pieces"`)
	if !slices.Equal(unkSegDTO.Segments, []TaskSegmentDTO{{Start: 0, End: 8192}}) {
		t.Fatalf("unknown-length task segments = %+v", unkSegDTO.Segments)
	}

	knownEmpty := createTestHTTP(t, h, "known-empty.bin")
	fb.mu.Lock()
	fb.tasks[knownEmpty.GID].Progress.TotalLength = 2 * mib
	fb.mu.Unlock()

	knownEmptyRec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+knownEmpty.GID, "", nil)
	knownEmptyDTO := mustDecodeOKTask(t, knownEmptyRec)
	assertBodyOmitsKeys(t, knownEmptyRec.Body.String(), `"segments"`)
	if knownEmptyDTO.Bitfield != "00" || knownEmptyDTO.PieceLength != mib || knownEmptyDTO.NumPieces != 2 {
		t.Fatalf("known-empty DTO = %+v", knownEmptyDTO)
	}
}

func TestHandler_PatchTaskFiles_ReturnsDetailDTO(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	btGID := seedFakeBTTask(t, fb, task.StatePaused)
	fb.mu.Lock()
	fb.tasks[btGID].Progress.Bitfield = []byte{0xc0}
	fb.tasks[btGID].Progress.PieceLength = 65536
	fb.tasks[btGID].Progress.NumPieces = 2
	fb.mu.Unlock()

	rec := doAPIReq(t, h, http.MethodPatch, "/api/v2/tasks/"+btGID+"/files", `{"files":[{"index":1,"priority":2}]}`, nil)
	dto := mustDecodeOKTask(t, rec)
	if dto.Files[0].Priority != 2 {
		t.Fatalf("updated file priority = %d, want 2", dto.Files[0].Priority)
	}
	if dto.Bitfield != "c0" || dto.PieceLength != 65536 || dto.NumPieces != 2 {
		t.Fatalf("PATCH /files did not return detail bitfield geometry: %+v", dto)
	}
}

func TestHandler_ListTasks_OmitsDetailBitfieldAndSegments(t *testing.T) {
	defer goleak.VerifyNone(t)

	const mib = int64(1 << 20)
	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	btGID := seedFakeBTTask(t, fb, task.StateActive)
	fb.mu.Lock()
	fb.tasks[btGID].Progress.Bitfield = []byte{0xff}
	fb.tasks[btGID].Progress.PieceLength = 262144
	fb.tasks[btGID].Progress.NumPieces = 8
	fb.mu.Unlock()

	httpTask := createTestHTTP(t, h, "list-check.bin")
	segSet := mustIntervalSet(t, interval.Range{Start: 0, End: mib})
	fb.mu.Lock()
	fb.tasks[httpTask.GID].Progress.TotalLength = 2 * mib
	fb.tasks[httpTask.GID].Progress.Segments = segSet
	fb.mu.Unlock()

	listRec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks", "", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v2/tasks = (%d, %q)", listRec.Code, listRec.Body.String())
	}
	assertBodyOmitsKeys(t, listRec.Body.String(), `"bitfield"`, `"piece_length"`, `"num_pieces"`, `"segments"`)
	var listResp TaskListResponse
	mustDecodeJSON(t, listRec.Body.Bytes(), &listResp)
	if listResp.Total != 2 || len(listResp.Items) != 2 {
		t.Fatalf("unexpected task list count: %+v", listResp)
	}
}

func TestHandler_Version_ReportsPeersAndBitfieldFeatures(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{BuildVersion: "2.0.0-detail"}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	rec := doAPIReq(t, h, http.MethodGet, "/api/v2/version", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v2/version = (%d, %q)", rec.Code, rec.Body.String())
	}
	var ver VersionResponse
	mustDecodeJSON(t, rec.Body.Bytes(), &ver)
	for _, want := range []string{"peers", "bitfield"} {
		if !slices.Contains(ver.Features, want) {
			t.Fatalf("GET /api/v2/version features %v missing %q", ver.Features, want)
		}
	}
}

func TestHandler_GetTask_ExtProtoRetainsBothBitfieldAndSegments(t *testing.T) {
	defer goleak.VerifyNone(t)

	const mib = int64(1 << 20)
	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	dir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	segSet := mustIntervalSet(t,
		interval.Range{Start: 0, End: mib},
		interval.Range{Start: 2 * mib, End: 3 * mib},
	)
	fb.mu.Lock()
	gid := fb.newGID()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	fb.tasks[gid.String()] = &task.Task{
		ID:        task.TaskID(fb.nextSeq),
		GID:       gid,
		Protocol:  task.ProtocolS3,
		State:     task.StateActive,
		Name:      "backup.tar.zst",
		URIs:      []string{"s3://bucket/backup.tar.zst"},
		TargetDir: dir,
		Progress: task.TaskProgress{
			TotalLength:     4 * mib,
			CompletedLength: 2 * mib,
			Bitfield:        []byte{0b1010_0000},
			PieceLength:     mib,
			NumPieces:       4,
			Segments:        segSet,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	fb.order = append(fb.order, gid.String())
	fb.mu.Unlock()

	rec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+gid.String(), "", nil)
	dto := mustDecodeOKTask(t, rec)
	if dto.Bitfield != "a0" || dto.PieceLength != mib || dto.NumPieces != 4 {
		t.Fatalf("S3 bitfield geometry = (%q, %d, %d), want (\"a0\", %d, 4)", dto.Bitfield, dto.PieceLength, dto.NumPieces, mib)
	}
	wantSegs := []TaskSegmentDTO{{Start: 0, End: mib}, {Start: 2 * mib, End: 3 * mib}}
	if !slices.Equal(dto.Segments, wantSegs) {
		t.Fatalf("S3 segments = %+v, want %+v", dto.Segments, wantSegs)
	}
}

func TestHandler_GetTaskPeers_SanitizesInvalidUTF8(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	btGID := seedFakeBTTask(t, fb, task.StateActive)
	fb.mu.Lock()
	fb.peers[btGID] = []engine.PeerInfo{{
		PeerID:   "-UT\xff\xfe00-",
		IP:       "198.51.100.7\xff",
		Port:     6881,
		Bitfield: "f0\xff",
	}}
	fb.mu.Unlock()

	rec := doAPIReq(t, h, http.MethodGet, "/api/v2/tasks/"+btGID+"/peers", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /peers with invalid UTF-8 = (%d, %q), want 200", rec.Code, rec.Body.String())
	}
	var resp TaskPeersResponse
	mustDecodeJSON(t, rec.Body.Bytes(), &resp)
	if len(resp.Peers) != 1 {
		t.Fatalf("peers len = %d, want 1", len(resp.Peers))
	}
	if !strings.Contains(resp.Peers[0].PeerID, "\uFFFD") || !strings.Contains(resp.Peers[0].IP, "\uFFFD") {
		t.Fatalf("expected invalid UTF-8 replacement in peer DTO: %+v", resp.Peers[0])
	}
}

func TestHandler_HotSwapTask_ReturnsDetailBitfieldAndSegments(t *testing.T) {
	defer goleak.VerifyNone(t)

	const mib = int64(1 << 20)
	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	httpTask := createTestHTTP(t, h, "swap-detail.bin")
	segSet := mustIntervalSet(t, interval.Range{Start: 0, End: mib})
	fb.mu.Lock()
	fb.tasks[httpTask.GID].Progress.TotalLength = 2 * mib
	fb.tasks[httpTask.GID].Progress.CompletedLength = mib
	fb.tasks[httpTask.GID].Progress.Segments = segSet
	fb.mu.Unlock()

	rec := doAPIReq(t, h, http.MethodPost, "/api/v2/tasks/"+httpTask.GID+"/hotswap",
		`{"uris":["https://mirror.example.com/swap-detail.bin"]}`, nil)
	dto := mustDecodeOKTask(t, rec)
	if dto.Bitfield != "80" || dto.PieceLength != mib || dto.NumPieces != 2 {
		t.Fatalf("POST /hotswap bitfield geometry = (%q, %d, %d), want (\"80\", %d, 2)",
			dto.Bitfield, dto.PieceLength, dto.NumPieces, mib)
	}
	if len(dto.Segments) != 1 || dto.Segments[0] != (TaskSegmentDTO{Start: 0, End: mib}) {
		t.Fatalf("POST /hotswap segments = %+v, want [{0 %d}]", dto.Segments, mib)
	}
}

func assertAPIError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = (%d, %q), want %d", rec.Code, rec.Body.String(), wantStatus)
	}
	var apiErr APIError
	mustDecodeJSON(t, rec.Body.Bytes(), &apiErr)
	if apiErr.Code != wantCode {
		t.Fatalf("error code = %q, want %q (body=%s)", apiErr.Code, wantCode, rec.Body.String())
	}
}

func mustDecodeOKTask(t *testing.T, rec *httptest.ResponseRecorder) TaskDTO {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("status = (%d, %q), want 200", rec.Code, rec.Body.String())
	}
	var dto TaskDTO
	mustDecodeJSON(t, rec.Body.Bytes(), &dto)
	return dto
}

func assertBodyOmitsKeys(t *testing.T, body string, keys ...string) {
	t.Helper()
	for _, key := range keys {
		if strings.Contains(body, key) {
			t.Fatalf("response must omit %s, got %s", key, body)
		}
	}
}

func mustIntervalSet(t *testing.T, ranges ...interval.Range) interval.Set {
	t.Helper()
	s, err := interval.New(ranges...)
	if err != nil {
		t.Fatalf("interval.New: %v", err)
	}
	return s
}

func seedFakeHLSTask(t *testing.T, fb *fakeAPIBackend) string {
	t.Helper()
	fb.mu.Lock()
	defer fb.mu.Unlock()
	gid := fb.newGID()
	dir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	fb.tasks[gid.String()] = &task.Task{
		ID:        task.TaskID(fb.nextSeq),
		GID:       gid,
		Protocol:  task.ProtocolHLS,
		State:     task.StateActive,
		Name:      "stream.ts",
		URIs:      []string{"https://video.example.com/live/index.m3u8"},
		TargetDir: dir,
		Progress: task.TaskProgress{
			TotalLength:     3 << 20,
			CompletedLength: 3 << 20,
			Bitfield:        []byte{0b1110_0000},
			NumPieces:       3,
		},
		CreatedAt: now,
		UpdatedAt: now,
	}
	fb.order = append(fb.order, gid.String())
	return gid.String()
}
