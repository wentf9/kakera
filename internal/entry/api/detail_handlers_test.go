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

	btID := seedFakeBTTask(t, fb, task.StateActive)
	httpTask := createTestHTTP(t, h, "plain.bin")

	fb.mu.Lock()
	fb.peers[btID] = []engine.PeerInfo{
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

	rec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+btID+"/peers", "", nil)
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
	if resp.TaskID != btID || !slices.Equal(resp.Peers, wantPeers) {
		t.Fatalf("GET /peers response = %+v, want task_id=%q peers=%+v", resp, btID, wantPeers)
	}
	if strings.Contains(rec.Body.String(), `"bitfield":""`) {
		t.Fatalf("expected empty peer bitfield to be omitted, got %s", rec.Body.String())
	}

	emptyRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+httpTask.ID+"/peers", "", nil)
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("GET empty /peers = (%d, %q), want 200", emptyRec.Code, emptyRec.Body.String())
	}
	if !strings.Contains(emptyRec.Body.String(), `"peers":[]`) || strings.Contains(emptyRec.Body.String(), `"peers":null`) {
		t.Fatalf("expected non-null empty peers array, got %s", emptyRec.Body.String())
	}
	var emptyResp TaskPeersResponse
	mustDecodeJSON(t, emptyRec.Body.Bytes(), &emptyResp)
	if emptyResp.TaskID != httpTask.ID || emptyResp.Peers == nil || len(emptyResp.Peers) != 0 {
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

	btID := seedFakeBTTask(t, fb, task.StateActive)

	assertAPIError(t, doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/not-a-valid-id/peers", "", nil),
		http.StatusBadRequest, CodeInvalidTaskID)
	assertAPIError(t, doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/0000000000009999/peers", "", nil),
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
		rec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+btID+"/peers", "", nil)
		fb.mu.Lock()
		fb.peersErr = nil
		fb.mu.Unlock()
		assertAPIError(t, rec, tc.wantStatus, tc.wantCode)
		if strings.Contains(rec.Body.String(), "SuperSecretPass99") || strings.Contains(rec.Body.String(), "PKSECRET88") {
			t.Fatalf("%s leaked credentials in error response: %s", tc.name, rec.Body.String())
		}
	}

	validID, err := task.ParseTaskID(btID)
	if err != nil {
		t.Fatalf("ParseTaskID: %v", err)
	}
	var zeroEng engine.Engine
	if _, err := (engineBackend{eng: &zeroEng}).GetPeers(context.Background(), validID); !errors.Is(err, engine.ErrEngineClosed) {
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

	btID := seedFakeBTTask(t, fb, task.StateActive)
	path := "/kakera/api/v1/tasks/" + btID + "/peers"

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

	legacyAuth := doAPIReq(t, h, http.MethodGet, path, "", map[string]string{
		"X-Kakera-Token": "peer-secret-token",
	})
	if legacyAuth.Code != http.StatusUnauthorized {
		t.Fatalf("legacy X-Kakera-Token GET /peers = (%d, %q), want 401", legacyAuth.Code, legacyAuth.Body.String())
	}

	okRec := doAPIReq(t, h, http.MethodGet, path, "", map[string]string{
		"Authorization": "Bearer peer-secret-token",
	})
	if okRec.Code != http.StatusOK {
		t.Fatalf("authenticated GET /peers = (%d, %q), want 200", okRec.Code, okRec.Body.String())
	}
}

func TestHandler_GetTaskServersTrackersAndReannounce(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	btID := seedFakeBTTask(t, fb, task.StateActive)
	httpTask := createTestHTTP(t, h, "mirrors.iso")

	fb.mu.Lock()
	fb.servers[httpTask.ID] = []engine.ServerInfo{
		{
			URI:           "https://alice:ServerPass99@cdn1.example.com/mirrors.iso?token=Tok11",
			CurrentURI:    "https://bob:RedirPass88@edge.example.com/mirrors.iso?passkey=PK22",
			DownloadSpeed: 1048576,
		},
		{
			URI:           "https://cdn2.example.com/mirrors.iso",
			CurrentURI:    "https://cdn2.example.com/mirrors.iso",
			DownloadSpeed: -50,
		},
	}
	lastAt := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	nextAt := time.Date(2026, 12, 28, 1, 30, 0, 0, time.UTC)
	fb.trackers[btID] = []engine.TrackerInfo{
		{URL: "https://tracker1.example/announce?passkey=TrkSecret11", Tier: 0, Status: engine.TrackerStatusWorking, NumPeers: 12, NumSeeds: 8, NumLeeches: 4, NumDownloaded: 50, LastAnnounceAt: lastAt, NextAnnounceAt: nextAt, AnnounceSuccess: true},
		{URL: "udp://tracker2.example:6969/announce", Tier: 1, Status: engine.TrackerStatusNotContacted, NumPeers: -1},
		{URL: "https://tracker3.example/announce", Tier: 2, Status: engine.TrackerStatusUpdating},
		{URL: "https://tracker4.example/announce", Tier: 3, Status: engine.TrackerStatusNotWorking, Message: "timeout for https://u:MsgPass77@tracker4.example/announce?passkey=MsgPK66"},
		{URL: "https://tracker5.example/announce", Tier: 4, Status: engine.TrackerStatusDisabled},
		{URL: "https://tracker6.example/announce", Tier: 5, Status: engine.TrackerStatusInvalid},
	}
	fb.mu.Unlock()

	srvRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+httpTask.ID+"/servers", "", nil)
	if srvRec.Code != http.StatusOK {
		t.Fatalf("GET /servers = (%d, %q)", srvRec.Code, srvRec.Body.String())
	}
	for _, secretVal := range []string{"ServerPass99", "Tok11", "RedirPass88", "PK22"} {
		if strings.Contains(srvRec.Body.String(), secretVal) {
			t.Fatalf("GET /servers leaked secret %q: %s", secretVal, srvRec.Body.String())
		}
	}
	var srvResp TaskServersResponse
	mustDecodeJSON(t, srvRec.Body.Bytes(), &srvResp)
	if srvResp.TaskID != httpTask.ID || len(srvResp.Servers) != 2 ||
		srvResp.Servers[0].DownloadSpeed != 1048576 || srvResp.Servers[1].DownloadSpeed != 0 {
		t.Fatalf("GET /servers response mismatch: %+v", srvResp)
	}

	emptySrvRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+btID+"/servers", "", nil)
	if emptySrvRec.Code != http.StatusOK || !strings.Contains(emptySrvRec.Body.String(), `"servers":[]`) {
		t.Fatalf("empty GET /servers = (%d, %q)", emptySrvRec.Code, emptySrvRec.Body.String())
	}

	trkRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+btID+"/trackers", "", nil)
	if trkRec.Code != http.StatusOK {
		t.Fatalf("GET /trackers = (%d, %q)", trkRec.Code, trkRec.Body.String())
	}
	for _, secretVal := range []string{"TrkSecret11", "MsgPass77", "MsgPK66"} {
		if strings.Contains(trkRec.Body.String(), secretVal) {
			t.Fatalf("GET /trackers leaked secret %q: %s", secretVal, trkRec.Body.String())
		}
	}
	var trkResp TaskTrackersResponse
	mustDecodeJSON(t, trkRec.Body.Bytes(), &trkResp)
	if trkResp.TaskID != btID || len(trkResp.Trackers) != 6 {
		t.Fatalf("GET /trackers response mismatch: %+v", trkResp)
	}
	wantStatuses := []string{"working", "not_contacted", "updating", "not_working", "disabled", "invalid"}
	for i, want := range wantStatuses {
		if trkResp.Trackers[i].Status != want {
			t.Errorf("trackers[%d].Status = %q, want %q", i, trkResp.Trackers[i].Status, want)
		}
	}
	if trkResp.Trackers[0].LastAnnounceAt == "" || trkResp.Trackers[0].NextAnnounceAt == "" || !trkResp.Trackers[0].AnnounceSuccess {
		t.Fatalf("trackers[0] announce fields mismatch: %+v", trkResp.Trackers[0])
	}
	if trkResp.Trackers[1].NumPeers != 0 {
		t.Fatalf("negative NumPeers should clamp to 0, got %d", trkResp.Trackers[1].NumPeers)
	}

	emptyTrkRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+httpTask.ID+"/trackers", "", nil)
	if emptyTrkRec.Code != http.StatusOK || !strings.Contains(emptyTrkRec.Body.String(), `"trackers":[]`) {
		t.Fatalf("empty GET /trackers = (%d, %q)", emptyTrkRec.Code, emptyTrkRec.Body.String())
	}

	// Reannounce endpoint.
	reannRec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+btID+"/reannounce", "", nil)
	if reannRec.Code != http.StatusOK || !fb.reannounced[btID] {
		t.Fatalf("POST /reannounce = (%d, %q, reannounced=%v)", reannRec.Code, reannRec.Body.String(), fb.reannounced[btID])
	}
	assertAPIError(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+httpTask.ID+"/reannounce", "", nil),
		http.StatusConflict, CodeIllegalState)
	assertAPIError(t, doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/bad-id/servers", "", nil),
		http.StatusBadRequest, CodeInvalidTaskID)
	assertAPIError(t, doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/0000000000009999/trackers", "", nil),
		http.StatusNotFound, CodeNotFound)
	assertAPIError(t, doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/0000000000009999/reannounce", "", nil),
		http.StatusNotFound, CodeNotFound)
}

func TestHandler_GetTaskDetail_LiveFileCompletedLengthMerge(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	btID := seedFakeBTTask(t, fb, task.StateActive)
	fb.mu.Lock()
	fb.tasks[btID].Files[0].CompletedLength = 40
	fb.tasks[btID].Files[1].CompletedLength = 150
	fb.tasks[btID].Metrics.FileCompletedLengths = []int64{85, 120}
	fb.mu.Unlock()

	dto := mustDecodeOKTask(t, doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+btID, "", nil))
	if len(dto.Files) != 2 || dto.Files[0].CompletedLength != 85 || dto.Files[1].CompletedLength != 150 {
		t.Fatalf("expected max(persisted, live) completed lengths (85, 150), got %+v", dto.Files)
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

	btID := seedFakeBTTask(t, fb, task.StateActive)
	fb.mu.Lock()
	fb.tasks[btID].Progress.Bitfield = []byte{0xff, 0x80}
	fb.tasks[btID].Progress.PieceLength = 262144
	fb.tasks[btID].Progress.NumPieces = 9
	fb.mu.Unlock()

	btRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+btID, "", nil)
	btDTO := mustDecodeOKTask(t, btRec)
	if btDTO.Progress.Bitfield != "ff80" || btDTO.Progress.PieceLength != 262144 || btDTO.Progress.NumPieces != 9 || len(btDTO.Progress.Segments) != 0 {
		t.Fatalf("BT detail DTO = %+v", btDTO)
	}
	assertBodyOmitsKeys(t, btRec.Body.String(), `"segments"`)

	btPendingID := seedFakeBTTask(t, fb, task.StateResolving)
	fb.mu.Lock()
	fb.tasks[btPendingID].Progress.TotalLength = 4 * mib
	fb.tasks[btPendingID].Progress.PieceLength = -10
	fb.tasks[btPendingID].Progress.NumPieces = -3
	fb.mu.Unlock()

	btPendRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+btPendingID, "", nil)
	_ = mustDecodeOKTask(t, btPendRec)
	assertBodyOmitsKeys(t, btPendRec.Body.String(), `"bitfield"`, `"piece_length"`, `"num_pieces"`, `"segments"`)

	hlsID := seedFakeHLSTask(t, fb)
	hlsRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+hlsID, "", nil)
	hlsDTO := mustDecodeOKTask(t, hlsRec)
	if hlsDTO.Progress.Bitfield != "e0" || hlsDTO.Progress.NumPieces != 3 || hlsDTO.Progress.PieceLength != 0 || len(hlsDTO.Progress.Segments) != 0 {
		t.Fatalf("HLS detail DTO = %+v", hlsDTO)
	}
	assertBodyOmitsKeys(t, hlsRec.Body.String(), `"piece_length"`, `"segments"`)

	nilDTO := mapTaskToDetailDTO(nil)
	if nilDTO.URIs == nil || nilDTO.Files == nil || nilDTO.Progress.Bitfield != "" || nilDTO.Progress.Segments != nil {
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
	fb.tasks[httpTask.ID].Progress.TotalLength = 4 * mib
	fb.tasks[httpTask.ID].Progress.CompletedLength = 2 * mib
	fb.tasks[httpTask.ID].Progress.Segments = segs
	fb.mu.Unlock()

	httpDTO := mustDecodeOKTask(t, doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+httpTask.ID, "", nil))
	if httpDTO.Progress.Bitfield != "a0" || httpDTO.Progress.PieceLength != mib || httpDTO.Progress.NumPieces != 4 {
		t.Fatalf("HTTP projected geometry = (bf=%q pl=%d np=%d), want (a0, %d, 4)",
			httpDTO.Progress.Bitfield, httpDTO.Progress.PieceLength, httpDTO.Progress.NumPieces, mib)
	}
	wantSegs := []TaskSegmentDTO{
		{Start: 0, End: mib},
		{Start: 2 * mib, End: 3 * mib},
	}
	if !slices.Equal(httpDTO.Progress.Segments, wantSegs) {
		t.Fatalf("HTTP segments = %+v, want %+v", httpDTO.Progress.Segments, wantSegs)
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
	fb.tasks[manyTask.ID].Progress.TotalLength = 4 * mib
	fb.tasks[manyTask.ID].Progress.Segments = manySet
	fb.mu.Unlock()

	manyDTO := mustDecodeOKTask(t, doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+manyTask.ID, "", nil))
	if len(manyDTO.Progress.Segments) != maxDetailSegments {
		t.Fatalf("len(segments) = %d, want cap %d", len(manyDTO.Progress.Segments), maxDetailSegments)
	}
	wantLast := TaskSegmentDTO{
		Start: int64(maxDetailSegments-1) * 4096,
		End:   int64(maxDetailSegments-1)*4096 + 1024,
	}
	if manyDTO.Progress.Segments[0] != (TaskSegmentDTO{Start: 0, End: 1024}) || manyDTO.Progress.Segments[maxDetailSegments-1] != wantLast {
		t.Fatalf("unexpected capped segment bounds: first=%+v last=%+v", manyDTO.Progress.Segments[0], manyDTO.Progress.Segments[maxDetailSegments-1])
	}
	if manyDTO.Progress.Bitfield != "10" || manyDTO.Progress.PieceLength != mib || manyDTO.Progress.NumPieces != 4 {
		t.Fatalf("many-segs projected bitfield = (bf=%q pl=%d np=%d), want (10, %d, 4)",
			manyDTO.Progress.Bitfield, manyDTO.Progress.PieceLength, manyDTO.Progress.NumPieces, mib)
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
	fb.tasks[unknownEmpty.ID].Progress.TotalLength = task.UnknownLength
	fb.mu.Unlock()

	unkEmptyRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+unknownEmpty.ID, "", nil)
	_ = mustDecodeOKTask(t, unkEmptyRec)
	assertBodyOmitsKeys(t, unkEmptyRec.Body.String(), `"bitfield"`, `"piece_length"`, `"num_pieces"`, `"segments"`)

	unknownWithSeg := createTestHTTP(t, h, "unknown-seg.bin")
	unkSegSet := mustIntervalSet(t, interval.Range{Start: 0, End: 8192})
	fb.mu.Lock()
	fb.tasks[unknownWithSeg.ID].Progress.TotalLength = task.UnknownLength
	fb.tasks[unknownWithSeg.ID].Progress.Segments = unkSegSet
	fb.mu.Unlock()

	unkSegRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+unknownWithSeg.ID, "", nil)
	unkSegDTO := mustDecodeOKTask(t, unkSegRec)
	assertBodyOmitsKeys(t, unkSegRec.Body.String(), `"bitfield"`, `"piece_length"`, `"num_pieces"`)
	if !slices.Equal(unkSegDTO.Progress.Segments, []TaskSegmentDTO{{Start: 0, End: 8192}}) {
		t.Fatalf("unknown-length task segments = %+v", unkSegDTO.Progress.Segments)
	}

	knownEmpty := createTestHTTP(t, h, "known-empty.bin")
	fb.mu.Lock()
	fb.tasks[knownEmpty.ID].Progress.TotalLength = 2 * mib
	fb.mu.Unlock()

	knownEmptyRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+knownEmpty.ID, "", nil)
	knownEmptyDTO := mustDecodeOKTask(t, knownEmptyRec)
	assertBodyOmitsKeys(t, knownEmptyRec.Body.String(), `"segments"`)
	if knownEmptyDTO.Progress.Bitfield != "00" || knownEmptyDTO.Progress.PieceLength != mib || knownEmptyDTO.Progress.NumPieces != 2 {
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

	btID := seedFakeBTTask(t, fb, task.StatePaused)
	fb.mu.Lock()
	fb.tasks[btID].Progress.Bitfield = []byte{0xc0}
	fb.tasks[btID].Progress.PieceLength = 65536
	fb.tasks[btID].Progress.NumPieces = 2
	fb.mu.Unlock()

	rec := doAPIReq(t, h, http.MethodPatch, "/kakera/api/v1/tasks/"+btID+"/files", `{"files":[{"index":0,"priority":2}]}`, nil)
	dto := mustDecodeOKTask(t, rec)
	if dto.Files[0].Priority != 2 {
		t.Fatalf("updated file priority = %d, want 2", dto.Files[0].Priority)
	}
	if dto.Progress.Bitfield != "c0" || dto.Progress.PieceLength != 65536 || dto.Progress.NumPieces != 2 {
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

	btID := seedFakeBTTask(t, fb, task.StateActive)
	fb.mu.Lock()
	fb.tasks[btID].Progress.Bitfield = []byte{0xff}
	fb.tasks[btID].Progress.PieceLength = 262144
	fb.tasks[btID].Progress.NumPieces = 8
	fb.mu.Unlock()

	httpTask := createTestHTTP(t, h, "list-check.bin")
	segSet := mustIntervalSet(t, interval.Range{Start: 0, End: mib})
	fb.mu.Lock()
	fb.tasks[httpTask.ID].Progress.TotalLength = 2 * mib
	fb.tasks[httpTask.ID].Progress.Segments = segSet
	fb.mu.Unlock()

	listRec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks", "", nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/tasks = (%d, %q)", listRec.Code, listRec.Body.String())
	}
	assertBodyOmitsKeys(t, listRec.Body.String(), `"bitfield"`, `"piece_length"`, `"num_pieces"`, `"segments"`)
	var listResp TaskListResponse
	mustDecodeJSON(t, listRec.Body.Bytes(), &listResp)
	if listResp.Total != 2 || len(listResp.Items) != 2 {
		t.Fatalf("unexpected task list count: %+v", listResp)
	}
}

func TestHandler_Version_ReportsV1DetailFeatures(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeAPIBackend(t)
	h, err := newHandlerWithBackend(Config{BuildVersion: "1.0.0-detail"}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	rec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/version", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /kakera/api/v1/version = (%d, %q)", rec.Code, rec.Body.String())
	}
	var ver VersionResponse
	mustDecodeJSON(t, rec.Body.Bytes(), &ver)
	for _, want := range []string{"rest-v1", "peers", "servers", "trackers", "bitfield"} {
		if !slices.Contains(ver.Features, want) {
			t.Fatalf("GET /kakera/api/v1/version features %v missing %q", ver.Features, want)
		}
	}
	if slices.Contains(ver.Features, "proxy-rules") {
		t.Fatalf("GET /kakera/api/v1/version unexpectedly contains removed feature proxy-rules: %v", ver.Features)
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
	id := fb.newTaskID()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	fb.tasks[id.String()] = &task.Task{
		ID:        id,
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
	fb.order = append(fb.order, id.String())
	fb.mu.Unlock()

	rec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+id.String(), "", nil)
	dto := mustDecodeOKTask(t, rec)
	if dto.Progress.Bitfield != "a0" || dto.Progress.PieceLength != mib || dto.Progress.NumPieces != 4 {
		t.Fatalf("S3 bitfield geometry = (%q, %d, %d), want (\"a0\", %d, 4)",
			dto.Progress.Bitfield, dto.Progress.PieceLength, dto.Progress.NumPieces, mib)
	}
	wantSegs := []TaskSegmentDTO{{Start: 0, End: mib}, {Start: 2 * mib, End: 3 * mib}}
	if !slices.Equal(dto.Progress.Segments, wantSegs) {
		t.Fatalf("S3 segments = %+v, want %+v", dto.Progress.Segments, wantSegs)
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

	btID := seedFakeBTTask(t, fb, task.StateActive)
	fb.mu.Lock()
	fb.peers[btID] = []engine.PeerInfo{{
		PeerID:   "-UT\xff\xfe00-",
		IP:       "198.51.100.7\xff",
		Port:     6881,
		Bitfield: "f0\xff",
	}}
	fb.mu.Unlock()

	rec := doAPIReq(t, h, http.MethodGet, "/kakera/api/v1/tasks/"+btID+"/peers", "", nil)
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
	fb.tasks[httpTask.ID].Progress.TotalLength = 2 * mib
	fb.tasks[httpTask.ID].Progress.CompletedLength = mib
	fb.tasks[httpTask.ID].Progress.Segments = segSet
	fb.mu.Unlock()

	rec := doAPIReq(t, h, http.MethodPost, "/kakera/api/v1/tasks/"+httpTask.ID+"/hotswap",
		`{"uris":["https://mirror.example.com/swap-detail.bin"]}`, nil)
	dto := mustDecodeOKTask(t, rec)
	if dto.Progress.Bitfield != "80" || dto.Progress.PieceLength != mib || dto.Progress.NumPieces != 2 {
		t.Fatalf("POST /hotswap bitfield geometry = (%q, %d, %d), want (\"80\", %d, 2)",
			dto.Progress.Bitfield, dto.Progress.PieceLength, dto.Progress.NumPieces, mib)
	}
	if len(dto.Progress.Segments) != 1 || dto.Progress.Segments[0] != (TaskSegmentDTO{Start: 0, End: mib}) {
		t.Fatalf("POST /hotswap segments = %+v, want [{0 %d}]", dto.Progress.Segments, mib)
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
	id := fb.newTaskID()
	dir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	fb.tasks[id.String()] = &task.Task{
		ID:        id,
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
	fb.order = append(fb.order, id.String())
	return id.String()
}
