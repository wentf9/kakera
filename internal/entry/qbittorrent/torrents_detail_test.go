package qbittorrent

import (
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/internal/entry/compat"
)

func buildValidTorrentBlob(t *testing.T, announce, comment string, private bool, pieceLen, length int64) []byte {
	t.Helper()
	privPart := ""
	if private {
		privPart = "7:privatei1e"
	}
	numPieces := max((length+pieceLen-1)/pieceLen, 1)
	pieces := strings.Repeat("a", int(numPieces)*20)
	info := fmt.Sprintf("d6:lengthi%de4:name8:demo.mkv12:piece lengthi%de6:pieces%d:%s%se", length, pieceLen, len(pieces), pieces, privPart)
	var b strings.Builder
	b.WriteString("d")
	if announce != "" {
		fmt.Fprintf(&b, "8:announce%d:%s", len(announce), announce)
	}
	if comment != "" {
		fmt.Fprintf(&b, "7:comment%d:%s", len(comment), comment)
	}
	b.WriteString("13:creation datei1700000000e")
	b.WriteString("4:info")
	b.WriteString(info)
	b.WriteString("e")
	raw := []byte(b.String())
	if _, err := task.ParseTorrentMeta(raw); err != nil {
		t.Fatalf("buildValidTorrentBlob produced invalid torrent: %v", err)
	}
	return raw
}

func TestTorrentPropertiesAndTrackers_PrivateBEP27AndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	now := time.Date(2026, time.December, 25, 12, 0, 0, 0, time.UTC)
	const passkey = "cafebabedeadbeef9988776655443322"
	privIH := mustQBIH(t, "1111111111111111111111111111111111111111")
	pubIH := mustQBIH(t, "2222222222222222222222222222222222222222")
	privID, pubID := task.TaskID(10), task.TaskID(11)

	privBlob := buildValidTorrentBlob(t, "https://pt.example/"+passkey+"/announce", "secret token=abc123", true, 262144, 1048576)
	pubBlob := buildValidTorrentBlob(t, "https://pub.example/announce", "public release", false, 65536, 131072)

	fb := &fakeQBBackend{
		tasks: []*task.Task{
			{
				ID: privID, Protocol: task.ProtocolBitTorrent, State: task.StateActive,
				Name: "PrivateShow", InfoHash: algebraic.Some(privIH), MetaBlob: privBlob,
				TargetDir: mustQBDir(t, "/downloads"),
				Progress: task.TaskProgress{
					TotalLength: 1048576, CompletedLength: 524288, UploadedLength: 262144,
					PieceLength: 262144, NumPieces: 4, Bitfield: []byte{0b1010_0000},
				},
				Metrics:   task.TaskLiveMetrics{DownloadSpeed: 1024, UploadSpeed: 512, Connections: 10, NumSeeders: 3},
				CreatedAt: now.Add(-5 * time.Minute),
			},
			{
				ID: pubID, Protocol: task.ProtocolBitTorrent, State: task.StateCompleted,
				Name: "PublicISO", InfoHash: algebraic.Some(pubIH), MetaBlob: pubBlob,
				TargetDir: mustQBDir(t, "/downloads"),
				Progress:  task.TaskProgress{TotalLength: 131072, CompletedLength: 131072, PieceLength: 65536, NumPieces: 2, Bitfield: []byte{0b1100_0000}},
				CreatedAt: now.Add(-10 * time.Minute), CompletedAt: algebraic.Some(now.Add(-time.Minute)),
			},
		},
		trackers: map[task.TaskID][]engine.TrackerInfo{
			privID: {
				{
					URL:  "https://pt.example/" + passkey + "/announce?passkey=" + passkey,
					Tier: 0, Status: engine.TrackerStatusWorking, NumPeers: 12, NumSeeds: 8, NumLeeches: 4,
					Message: "ok token=leaked-val",
				},
				{URL: "https://backup.example/announce", Tier: 1, Status: engine.TrackerStatusNotWorking, Message: "timeout"},
			},
			pubID: {
				{URL: "https://pub.example/announce", Tier: 0, Status: engine.TrackerStatusNotContacted},
			},
		},
	}
	h, err := newHandlerWithBackend(Config{
		PathPrefix: DefaultPathPrefix,
		Clock:      func() time.Time { return now },
		BTRuntimeInfoFunc: func() compat.BTRuntimeInfo {
			return compat.BTRuntimeInfo{ListenPort: 6881, EnableDHT: true, EnablePEX: true, EnableLPD: false}
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// Properties for private torrent.
	propRec := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/properties?hash="+strings.ToUpper(privIH.String()), nil)
	var prop torrentPropertiesDTO
	if propRec.Code != http.StatusOK || jsonv2.Unmarshal(propRec.Body.Bytes(), &prop) != nil {
		t.Fatalf("properties = (%d, %q)", propRec.Code, propRec.Body.String())
	}
	if !prop.IsPrivate || prop.CreationDate != 1700000000 || prop.PieceSize != 262144 ||
		prop.PiecesNum != 4 || prop.PiecesHave != 2 || prop.Seeds != 3 || prop.Peers != 7 ||
		prop.TimeElapsed != 300 || strings.Contains(prop.Comment, "abc123") {
		t.Fatalf("unexpected private properties: %+v", prop)
	}

	// Trackers for private torrent: BEP-27 forces [DHT]/[PeX]/[LSD] Disabled even though DHT/PEX enabled globally; passkey redacted.
	trRec := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/trackers?hash="+privIH.String(), nil)
	var trs []trackerDTO
	if trRec.Code != http.StatusOK || jsonv2.Unmarshal(trRec.Body.Bytes(), &trs) != nil || len(trs) != 5 {
		t.Fatalf("private trackers = (%d, len=%d, body=%q)", trRec.Code, len(trs), trRec.Body.String())
	}
	for i := range 3 {
		if trs[i].Tier != -1 || trs[i].Status != 0 || trs[i].Msg != "This torrent is private" {
			t.Fatalf("private synthetic row %d mismatch: %+v", i, trs[i])
		}
	}
	if trs[3].Status != 2 || trs[4].Status != 4 || strings.Contains(trs[3].URL, passkey) ||
		!strings.Contains(trs[3].URL, redact.Placeholder) || strings.Contains(trs[3].Msg, "leaked-val") {
		t.Fatalf("real tracker redaction/status mismatch: %+v", trs[3:])
	}

	// Trackers for public torrent: DHT & PeX Working (2), LSD Disabled (0).
	pubTrRec := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/trackers?hash="+pubIH.String(), nil)
	var pubTrs []trackerDTO
	if pubTrRec.Code != http.StatusOK || jsonv2.Unmarshal(pubTrRec.Body.Bytes(), &pubTrs) != nil || len(pubTrs) != 4 {
		t.Fatalf("public trackers = (%d, len=%d)", pubTrRec.Code, len(pubTrs))
	}
	if pubTrs[0].Status != 2 || pubTrs[1].Status != 2 || pubTrs[2].Status != 0 || pubTrs[3].Status != 1 {
		t.Fatalf("public tracker statuses mismatch: %+v", pubTrs)
	}

	// Missing/bad hash -> 400; unknown hash -> 404.
	for _, path := range []string{"/api/v2/torrents/properties", "/api/v2/torrents/trackers?hash=all", "/api/v2/torrents/files?hash=a|b"} {
		if r := doAuthedReq(h, "", http.MethodGet, path, nil); r.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", path, r.Code)
		}
	}
	if r := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/properties?hash=ffffffffffffffffffffffffffffffffffffffff", nil); r.Code != http.StatusNotFound {
		t.Fatalf("unknown hash properties = %d, want 404", r.Code)
	}
}

func TestTorrentFilesAndPieceStates(t *testing.T) {
	defer goleak.VerifyNone(t)

	ih := mustQBIH(t, "3333333333333333333333333333333333333333")
	ihDone := mustQBIH(t, "4444444444444444444444444444444444444444")
	fb := &fakeQBBackend{
		tasks: []*task.Task{
			{
				ID: 20, Protocol: task.ProtocolBitTorrent, State: task.StateActive,
				Name: "Season1", InfoHash: algebraic.Some(ih), TargetDir: mustQBDir(t, "/downloads"),
				Files: []task.TaskFile{
					{Index: 0, RelPath: mustQBDest(t, "S1/ep01.mkv"), Length: 1000, CompletedLength: 200, Selected: true, Priority: task.FilePriorityHighest},
					{Index: 1, RelPath: mustQBDest(t, "S1/ep02.mkv"), Length: 1000, CompletedLength: 1000, Selected: true, Priority: task.FilePriorityHigh},
					{Index: 2, RelPath: mustQBDest(t, "S1/ep03.mkv"), Length: 1000, CompletedLength: 0, Selected: true, Priority: task.FilePriorityLow},
					{Index: 3, RelPath: mustQBDest(t, "S1/sample.mkv"), Length: 500, CompletedLength: 0, Selected: false, Priority: task.FilePriorityNormal},
				},
				Progress: task.TaskProgress{TotalLength: 3500, PieceLength: 1000, NumPieces: 4, Bitfield: []byte{0b1011_0000}},
				Metrics:  task.TaskLiveMetrics{FileCompletedLengths: []int64{500, 1000, 0, 0}},
			},
			{
				ID: 21, Protocol: task.ProtocolBitTorrent, State: task.StateCompleted,
				Name: "Done", InfoHash: algebraic.Some(ihDone), TargetDir: mustQBDir(t, "/downloads"),
				Progress: task.TaskProgress{TotalLength: 2000, PieceLength: 1000, NumPieces: 2, Bitfield: []byte{0x00}},
			},
		},
	}
	h, err := newHandlerWithBackend(Config{PathPrefix: DefaultPathPrefix}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}

	// All files: 0-based index, exact priorities (7, 6, 1, 0), progress, piece_range.
	fRec := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/files?hash="+ih.String(), nil)
	var files []torrentFileDTO
	if fRec.Code != http.StatusOK || jsonv2.Unmarshal(fRec.Body.Bytes(), &files) != nil || len(files) != 4 {
		t.Fatalf("files = (%d, len=%d, body=%q)", fRec.Code, len(files), fRec.Body.String())
	}
	wantPrio := []int{7, 6, 1, 0}
	for i, want := range wantPrio {
		if files[i].Index != i || files[i].Priority != want {
			t.Fatalf("file[%d] = (idx=%d, prio=%d), want (%d, %d)", i, files[i].Index, files[i].Priority, i, want)
		}
	}
	if files[0].Progress != 0.5 || files[0].Name != "S1/ep01.mkv" || files[0].PieceRange != [2]int{0, 0} || files[3].PieceRange != [2]int{3, 3} {
		t.Fatalf("file details mismatch: %+v", files)
	}

	// Filtered indexes=0|3.
	filtRec := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/files?hash="+ih.String()+"&indexes=0|3", nil)
	var filt []torrentFileDTO
	if filtRec.Code != http.StatusOK || jsonv2.Unmarshal(filtRec.Body.Bytes(), &filt) != nil || len(filt) != 2 || filt[0].Index != 0 || filt[1].Index != 3 {
		t.Fatalf("filtered files = (%d, %+v)", filtRec.Code, filt)
	}
	if r := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/files?hash="+ih.String()+"&indexes=-1", nil); r.Code != http.StatusBadRequest {
		t.Fatalf("negative indexes = %d, want 400", r.Code)
	}

	// pieceStates: bitfield 0b1011_0000 over 4 pieces -> [2, 0, 2, 2].
	psRec := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/pieceStates?hash="+ih.String(), nil)
	var states []int
	if psRec.Code != http.StatusOK || jsonv2.Unmarshal(psRec.Body.Bytes(), &states) != nil || !slices.Equal(states, []int{2, 0, 2, 2}) {
		t.Fatalf("pieceStates active = (%d, %v), want [2 0 2 2]", psRec.Code, states)
	}
	// Completed task projects all pieces as 2 even if transient bitfield is cleared.
	doneRec := doAuthedReq(h, "", http.MethodGet, "/api/v2/torrents/pieceStates?hash="+ihDone.String(), nil)
	var doneStates []int
	if doneRec.Code != http.StatusOK || jsonv2.Unmarshal(doneRec.Body.Bytes(), &doneStates) != nil || !slices.Equal(doneStates, []int{2, 2}) {
		t.Fatalf("pieceStates completed = (%d, %v), want [2 2]", doneRec.Code, doneStates)
	}
}
