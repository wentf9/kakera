package aria2rpc

import (
	"context"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"go.uber.org/goleak"
)

func TestMapper_RedactionBoundaryMagnetTrackersURIsAndWebSeeds(t *testing.T) {
	defer goleak.VerifyNone(t)

	const (
		pathKeyA    = "deadbeef00112233445566778899aabb"
		pathKeyB    = "fedcba9876543210fedcba9876543210"
		udpPathKey  = "a1b2c3d4e5f60718293a4b5c6d7e8f90"
		qPasskey    = "qpasskey9988"
		qTorPass    = "torpass7766"
		qAuthKey    = "authkey5544"
		qPID        = "pidsecret3322"
		qUK         = "uksecret1100"
		userPass    = "trackerpw4242"
		webseedPass = "webseedpw9090"
		webseedKey  = "webseedtok8080"
	)
	allSecrets := []string{
		pathKeyA, pathKeyB, udpPathKey,
		qPasskey, qTorPass, qAuthKey, qPID, qUK,
		userPass, webseedPass, webseedKey,
	}

	assertUnresolvedMagnetFullRPCRedaction(t, pathKeyA, pathKeyB, qPasskey, qTorPass, qAuthKey, userPass, allSecrets)
	assertResolvedTorrentAndWebSeedRedaction(t, pathKeyA, pathKeyB, udpPathKey, qPasskey, qTorPass, qAuthKey, qPID, qUK, userPass, webseedPass, webseedKey, allSecrets)
	assertHTTPURIsAndServersRedaction(t)
}

func assertUnresolvedMagnetFullRPCRedaction(
	t *testing.T,
	pathKeyA, pathKeyB, qPasskey, qTorPass, qAuthKey, userPass string,
	allSecrets []string,
) {
	t.Helper()
	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	magURI := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=PrivatePack" +
		"&tr=https%3A%2F%2Fpt1.example.com%2F" + pathKeyA + "%2Fannounce" +
		"&tr=https%3A%2F%2Fpt2.example.com%2Fannounce%2F" + pathKeyB +
		"&tr=http%3A%2F%2Fu1%3A" + userPass + "%40pt3.example.com%2Fannounce.php%3Fpasskey%3D" + qPasskey +
		"%26torrent_pass%3D" + qTorPass + "%26authkey%3D" + qAuthKey

	gid := mustParseTestGID(t, "1111222233334444")
	fb.seedTask(t, task.Task{
		ID:        101,
		GID:       gid,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateResolving,
		Name:      "PrivatePack",
		URIs:      []string{magURI},
		TargetDir: fb.defaultDir,
	})

	recStatus := postJSONRPC(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":"mag-st","method":"aria2.tellStatus","params":[%q]}`, gid.String()))
	if recStatus.Code != http.StatusOK {
		t.Fatalf("tellStatus HTTP %d: %s", recStatus.Code, recStatus.Body.String())
	}
	statusBody := recStatus.Body.String()
	for _, secret := range allSecrets {
		if strings.Contains(statusBody, secret) {
			t.Fatalf("unresolved magnet tellStatus JSON leaked secret %q: %s", secret, statusBody)
		}
	}

	var statusEnv struct {
		Result struct {
			Files      []FileDTO `json:"files"`
			BitTorrent struct {
				AnnounceList [][]string `json:"announceList"`
			} `json:"bittorrent"`
		} `json:"result"`
	}
	if err := jsonv2.Unmarshal(recStatus.Body.Bytes(), &statusEnv); err != nil {
		t.Fatalf("unmarshal tellStatus: %v", err)
	}
	if len(statusEnv.Result.Files) != 1 || len(statusEnv.Result.Files[0].URIs) != 0 {
		t.Fatalf("BT magnet files[].uris must omit magnet URIs, got: %+v", statusEnv.Result.Files)
	}
	al := statusEnv.Result.BitTorrent.AnnounceList
	if len(al) != 3 {
		t.Fatalf("announceList tiers = %#v, want 3 tiers", al)
	}
	if al[0][0] != "https://pt1.example.com/[REDACTED]/announce" {
		t.Fatalf("tier 0 = %q, want path passkey redacted", al[0][0])
	}
	if al[1][0] != "https://pt2.example.com/announce/[REDACTED]" {
		t.Fatalf("tier 1 = %q, want trailing path passkey redacted", al[1][0])
	}
	if !strings.Contains(al[2][0], "[REDACTED]@pt3.example.com") ||
		!strings.Contains(al[2][0], "torrent_pass=[REDACTED]") ||
		!strings.Contains(al[2][0], "authkey=[REDACTED]") {
		t.Fatalf("tier 2 = %q, expected userinfo + PT query params redacted", al[2][0])
	}

	files := mustCallRPCOK[[]FileDTO](t, h, "aria2.getFiles", fmt.Sprintf(`[%q]`, gid.String()))
	if len(files) != 1 || len(files[0].URIs) != 0 {
		t.Fatalf("aria2.getFiles on magnet task = %+v, want empty uris", files)
	}

	recURIs := postJSONRPC(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":"mag-uris","method":"aria2.getUris","params":[%q]}`, gid.String()))
	if recURIs.Code != http.StatusOK {
		t.Fatalf("getUris HTTP %d: %s", recURIs.Code, recURIs.Body.String())
	}
	urisBody := recURIs.Body.String()
	for _, secret := range allSecrets {
		if strings.Contains(urisBody, secret) {
			t.Fatalf("aria2.getUris JSON leaked secret %q: %s", secret, urisBody)
		}
	}
	if !strings.Contains(urisBody, "urn:btih:0123456789abcdef0123456789abcdef01234567") {
		t.Fatalf("aria2.getUris dropped magnet infohash: %s", urisBody)
	}
}

func assertResolvedTorrentAndWebSeedRedaction(
	t *testing.T,
	pathKeyA, pathKeyB, udpPathKey, qPasskey, qTorPass, qAuthKey, qPID, qUK, userPass, webseedPass, webseedKey string,
	allSecrets []string,
) {
	t.Helper()
	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	blob := mustValidMultiFileTorrentBytes(
		"PTRelease",
		[][]string{
			{
				"https://pt1.example.com/" + pathKeyA + "/announce",
				"https://pt2.example.com/announce/" + pathKeyB,
			},
			{
				"udp://pt3.example.com:6969/" + udpPathKey + "/announce",
				"https://u:" + userPass + "@pt4.example.com/announce.php?passkey=" + qPasskey +
					"&torrent_pass=" + qTorPass + "&authkey=" + qAuthKey + "&pid=" + qPID + "&uk=" + qUK,
			},
		},
		1700000100,
		"Private tracker https://pt1.example.com/"+pathKeyA+"/announce?authkey="+qAuthKey,
	)

	gid := mustParseTestGID(t, "5555666677778888")
	rel1, err := pathalg.ParseLocalRootedDestFor("PTRelease/a.bin", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor: %v", err)
	}
	magURI := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&tr=https%3A%2F%2Fpt1.example.com%2F" + pathKeyA + "%2Fannounce"
	webSeedURI := "https://wsuser:" + webseedPass + "@cdn.example.com/a.bin?passkey=" + webseedKey
	fb.seedTask(t, task.Task{
		ID:        102,
		GID:       gid,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateActive,
		Name:      "PTRelease",
		MetaBlob:  blob,
		URIs:      []string{magURI, webSeedURI},
		TargetDir: fb.defaultDir,
		Files: []task.TaskFile{{
			Index:           1,
			RelPath:         rel1,
			Length:          512,
			CompletedLength: 256,
			Selected:        true,
		}},
	})

	recStatus := postJSONRPC(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":"tor-st","method":"aria2.tellStatus","params":[%q]}`, gid.String()))
	if recStatus.Code != http.StatusOK {
		t.Fatalf("tellStatus HTTP %d: %s", recStatus.Code, recStatus.Body.String())
	}
	body := recStatus.Body.String()
	for _, secret := range allSecrets {
		if strings.Contains(body, secret) {
			t.Fatalf("resolved BT tellStatus JSON leaked secret %q: %s", secret, body)
		}
	}

	var statusEnv struct {
		Result struct {
			Files      []FileDTO `json:"files"`
			BitTorrent struct {
				AnnounceList [][]string `json:"announceList"`
			} `json:"bittorrent"`
		} `json:"result"`
	}
	if err := jsonv2.Unmarshal(recStatus.Body.Bytes(), &statusEnv); err != nil {
		t.Fatalf("unmarshal tellStatus: %v", err)
	}
	if len(statusEnv.Result.Files) != 1 || len(statusEnv.Result.Files[0].URIs) != 1 {
		t.Fatalf("resolved BT files[].uris = %+v, want exactly 1 redacted webseed URI", statusEnv.Result.Files)
	}
	gotWS := statusEnv.Result.Files[0].URIs[0].URI
	if gotWS != "https://[REDACTED]@cdn.example.com/a.bin?passkey=[REDACTED]" {
		t.Fatalf("webseed URI = %q, want redacted webseed", gotWS)
	}
	al := statusEnv.Result.BitTorrent.AnnounceList
	if len(al) != 2 || len(al[0]) != 2 || len(al[1]) != 2 {
		t.Fatalf("unexpected announceList: %#v", al)
	}
	if al[0][0] != "https://pt1.example.com/[REDACTED]/announce" ||
		al[0][1] != "https://pt2.example.com/announce/[REDACTED]" ||
		al[1][0] != "udp://pt3.example.com:6969/[REDACTED]/announce" {
		t.Fatalf("path passkeys not redacted: %#v", al)
	}
}

func assertHTTPURIsAndServersRedaction(t *testing.T) {
	t.Helper()
	uris := MapTaskURIs([]string{
		"https://alice:secretpw@files.example.com/pkg.bin?passkey=pk123&token=tok456",
	}, task.StateActive)
	if len(uris) != 1 || uris[0].Status != "used" ||
		uris[0].URI != "https://[REDACTED]@files.example.com/pkg.bin?passkey=[REDACTED]&token=[REDACTED]" {
		t.Fatalf("MapTaskURIs(HTTP) = %+v", uris)
	}
	srvs := MapFileServers([]engine.FileServers{{
		Index: 1,
		Servers: []engine.ServerInfo{{
			URI:        "https://alice:secretpw@mirror.example.com/pkg.bin?token=tok1",
			CurrentURI: "https://bob:otherpw@cdn.example.com/pkg.bin?authkey=ak2",
		}},
	}})
	if strings.Contains(srvs[0].Servers[0].URI, "secretpw") ||
		strings.Contains(srvs[0].Servers[0].URI, "tok1") ||
		strings.Contains(srvs[0].Servers[0].CurrentURI, "otherpw") ||
		strings.Contains(srvs[0].Servers[0].CurrentURI, "ak2") {
		t.Fatalf("MapFileServers leaked credentials: %+v", srvs)
	}
}

func TestRPC_NonUTF8TorrentAndMagnetNeverFailMarshal(t *testing.T) {
	defer goleak.VerifyNone(t)

	fb := newFakeBackend(t)
	srv, err := newServerWithBackend(Config{}, fb)
	if err != nil {
		t.Fatalf("newServerWithBackend: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()
	h := srv.Handler()

	rawBadComment := "legacy-\xff\xfe\x80-https://u:badsecret@pt.example.com/announce?passkey=csecret"
	rawBadName := "iso-\xff\xfe.bin"
	torBlob := mustValidMultiFileTorrentBytes(rawBadName, nil, 1700000200, rawBadComment)
	torGID := mustParseTestGID(t, "aaaa1111bbbb2222")
	fb.seedTask(t, task.Task{
		ID:        201,
		GID:       torGID,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateActive,
		Name:      "",
		MetaBlob:  torBlob,
		TargetDir: fb.defaultDir,
	})

	recTor := postJSONRPC(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":"utf8-tor","method":"aria2.tellStatus","params":[%q]}`, torGID.String()))
	if recTor.Code != http.StatusOK {
		t.Fatalf("non-UTF-8 torrent tellStatus HTTP %d: %s", recTor.Code, recTor.Body.String())
	}
	torBody := recTor.Body.String()
	if strings.Contains(torBody, `"error"`) || strings.Contains(torBody, "badsecret") || strings.Contains(torBody, "csecret") {
		t.Fatalf("non-UTF-8 torrent tellStatus failed or leaked secret: %s", torBody)
	}
	if !strings.Contains(torBody, "\uFFFD") {
		t.Fatalf("expected UTF-8 replacement character in sanitized torrent status: %s", torBody)
	}

	magGID := mustParseTestGID(t, "cccc3333dddd4444")
	badMagnet := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=bad\xff\xfe" +
		"&tr=https%3A%2F%2Fpt.example.com%2F%ff%fe%2Fannounce%3Fpasskey%3Dmagnonutf8sec" +
		"&tr=https%3A%2F%2Fgood.example.com%2Fannounce"
	fb.seedTask(t, task.Task{
		ID:        202,
		GID:       magGID,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateResolving,
		Name:      "mag-\xff\xfe",
		URIs:      []string{badMagnet},
		TargetDir: fb.defaultDir,
	})

	for _, method := range []string{"aria2.tellStatus", "aria2.getFiles", "aria2.getUris"} {
		rec := postJSONRPC(t, h, fmt.Sprintf(`{"jsonrpc":"2.0","id":"utf8-mag","method":%q,"params":[%q]}`, method, magGID.String()))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s on non-UTF-8 magnet HTTP %d: %s", method, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if strings.Contains(body, `"error"`) || strings.Contains(body, "magnonutf8sec") {
			t.Fatalf("%s on non-UTF-8 magnet errored or leaked secret: %s", method, body)
		}
	}
}

func TestMapper_DemandDrivenBitTorrentKeysAndFastDisplayMeta(t *testing.T) {
	gid := mustParseTestGID(t, "9999aaaabbbbcccc")
	dir, err := pathalg.ParseLocalDirFor("/downloads", pathalg.LocalPathFlavorPOSIX)
	if err != nil {
		t.Fatalf("ParseLocalDirFor: %v", err)
	}
	ih, err := task.ParseInfoHash(strings.Repeat("cd", 20))
	if err != nil {
		t.Fatalf("ParseInfoHash: %v", err)
	}

	const sha1PieceHashBytes = 20
	const pieceCount = (2 << 20) / sha1PieceHashBytes
	largePieces := strings.Repeat("p", pieceCount*sha1PieceHashBytes)
	largeBlob := buildSingleFileTorrentBlobWithPieces(
		"LargeISO.iso",
		int64(pieceCount)*16384,
		16384,
		largePieces,
		"https://pt.example.com/0123456789abcdef0123456789abcdef/announce",
		1700000300,
		"Fast display parse test",
	)
	btTask := &task.Task{
		ID:        301,
		GID:       gid,
		Protocol:  task.ProtocolBitTorrent,
		State:     task.StateActive,
		Name:      "LargeISO.iso",
		InfoHash:  algebraic.Some(ih),
		MetaBlob:  largeBlob,
		TargetDir: dir,
		Progress: task.TaskProgress{
			TotalLength:     int64(pieceCount) * 16384,
			CompletedLength: 1024,
			PieceLength:     16384,
			NumPieces:       pieceCount,
			NumSeeders:      7,
		},
	}

	ariaNgPollKeys := []string{
		"gid", "status", "totalLength", "completedLength", "uploadLength",
		"downloadSpeed", "uploadSpeed", "connections", "numSeeders", "seeder", "files", "dir",
	}
	polled, err := MapTaskStatus(btTask, ariaNgPollKeys)
	if err != nil {
		t.Fatalf("MapTaskStatus(12-key poll): %v", err)
	}
	if _, hasBT := polled["bittorrent"]; hasBT {
		t.Fatalf("12-key poll excluding bittorrent must omit bittorrent, got %+v", polled["bittorrent"])
	}
	if polled["gid"] != gid.String() || polled["status"] != "active" || polled["numSeeders"] != "7" || polled["seeder"] != "false" {
		t.Fatalf("12-key poll missing expected BT fields: %+v", polled)
	}

	withBT, err := MapTaskStatus(btTask, []string{"gid", "bittorrent"})
	if err != nil {
		t.Fatalf("MapTaskStatus(with bittorrent): %v", err)
	}
	btMap, ok := withBT["bittorrent"].(map[string]any)
	if !ok {
		t.Fatalf("missing bittorrent when explicitly requested: %+v", withBT)
	}
	if btMap["mode"] != "single" || btMap["creationDate"] != int64(1700000300) || btMap["comment"] != "Fast display parse test" {
		t.Fatalf("unexpected bittorrent display projection: %+v", btMap)
	}
	al, ok := btMap["announceList"].([][]string)
	if !ok || len(al) != 1 || len(al[0]) != 1 || al[0][0] != "https://pt.example.com/[REDACTED]/announce" {
		t.Fatalf("announceList = %#v, want path-redacted single tracker", btMap["announceList"])
	}
}

func buildSingleFileTorrentBlobWithPieces(
	name string,
	length, pieceLen int64,
	pieces, announce string,
	creationDate int64,
	comment string,
) []byte {
	var b strings.Builder
	b.Grow(len(pieces) + 256)
	b.WriteByte('d')
	if announce != "" {
		b.WriteString(bencodeStr("announce"))
		b.WriteString(bencodeStr(announce))
	}
	if comment != "" {
		b.WriteString(bencodeStr("comment"))
		b.WriteString(bencodeStr(comment))
	}
	if creationDate > 0 {
		b.WriteString(bencodeStr("creation date"))
		fmt.Fprintf(&b, "i%de", creationDate)
	}
	b.WriteString(bencodeStr("info"))
	b.WriteByte('d')
	b.WriteString(bencodeStr("length"))
	fmt.Fprintf(&b, "i%de", length)
	b.WriteString(bencodeStr("name"))
	b.WriteString(bencodeStr(name))
	b.WriteString(bencodeStr("piece length"))
	fmt.Fprintf(&b, "i%de", pieceLen)
	b.WriteString(bencodeStr("pieces"))
	b.WriteString(bencodeStr(pieces))
	b.WriteString("ee")
	return []byte(b.String())
}

func mustParseTestGID(t *testing.T, raw string) task.GID {
	t.Helper()
	gid, err := task.ParseGID(raw)
	if err != nil {
		t.Fatalf("ParseGID(%q): %v", raw, err)
	}
	return gid
}
