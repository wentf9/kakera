package conformance

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/host/engine/bt"
	"github.com/wentf9/kakera/internal/host/sys"
	"go.uber.org/goleak"
)

func TestV1_BitTorrentAddTorrentAndGetPeers(t *testing.T) {
	defer goleak.VerifyNone(t)

	tracker := newBTLoopbackTracker(t)
	defer tracker.close()

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	alphaData := makeDeterministicPayload(0x51, 128<<10)
	betaData := makeDeterministicPayload(0x52, 128<<10)
	const torrentName = "v1-conformance-pack"
	const pieceLen = 16384

	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(seed): %v", err)
	}
	built := buildConformanceTorrent(t, env.sfs, seedDir, torrentName, pieceLen, tracker.url(), []btFileFixture{
		{name: "alpha.bin", data: alphaData},
		{name: "beta.bin", data: betaData},
	})

	stopSeeder := startLoopbackBTSeeder(t, env.sfs, seedDir, built, tracker)
	defer stopSeeder()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	ws := env.dialWS(ctx)
	defer ws.close()
	_ = callWSRPC[aria2rpc.VersionDTO](ctx, ws, env.secret, "bt-ws-sync", "aria2.getVersion")

	b64Blob := base64.StdEncoding.EncodeToString(built.metaBlob)
	gid := callRPC[string](env, "bt-add", "aria2.addTorrent", b64Blob, []string{}, map[string]any{
		"max-download-limit": "32K",
		"seed-ratio":         "100",
	})
	if !isLowerHex16(gid) {
		t.Fatalf("aria2.addTorrent returned invalid GID %q", gid)
	}

	waitAndAssertBTPeers(t, env, gid)

	assertBTFilesWire(t, env, gid, len(alphaData), len(betaData))

	if ok := callRPC[string](env, "bt-unlimit", "aria2.changeOption", gid, map[string]any{"max-download-limit": "0"}); ok != "OK" {
		t.Fatalf("changeOption(max-download-limit=0) = %q, want OK", ok)
	}

	seedingRaw, seedingStatus := waitBTSeedingStatus(t, env, gid, built.meta.TotalLength)
	auditAria2WireJSON(t, "bt_tell_status_seeding", seedingRaw)
	assertBTSeedingStatusFields(t, seedingStatus, built.meta.InfoHash.String(), torrentName, pieceLen, built.meta.TotalLength)

	if _, h := env.readDownloadedFile(torrentName + "/alpha.bin"); h != sha256Hex(alphaData) {
		t.Fatalf("alpha.bin SHA-256 = %s, want %s", h, sha256Hex(alphaData))
	}
	if _, h := env.readDownloadedFile(torrentName + "/beta.bin"); h != sha256Hex(betaData) {
		t.Fatalf("beta.bin SHA-256 = %s, want %s", h, sha256Hex(betaData))
	}

	ws.expectNotification(ctx, "aria2.onDownloadStart", gid)
	ws.expectNotification(ctx, "aria2.onBtDownloadComplete", gid)

	if got := callRPC[string](env, "bt-pause", "aria2.pause", gid); got != gid {
		t.Fatalf("aria2.pause = %q, want %q", got, gid)
	}
	env.waitStatus(gid, "paused", testPollTimeout)
	ws.expectNotification(ctx, "aria2.onDownloadPause", gid)
	tracker.waitAnnounce(t, testPollTimeout, func(rec btAnnounceRecord) bool {
		return strings.HasPrefix(rec.peerID, bt.DefaultPeerIDPrefix) && rec.event == "stopped"
	})

	if got := callRPC[string](env, "bt-remove", "aria2.remove", gid); got != gid {
		t.Fatalf("aria2.remove = %q, want %q", got, gid)
	}
	env.waitStatus(gid, "removed", testPollTimeout)
	ws.expectNotification(ctx, "aria2.onDownloadStop", gid)
}

func waitAndAssertBTPeers(t *testing.T, env *conformanceEnv, gid string) {
	t.Helper()
	waitAndAssertBTPeersWithPrefix(t, env, gid, defaultSeederPeerPrefix)
}

const defaultSeederPeerPrefix = "-SD0100-"

func waitAndAssertBTPeersWithPrefix(t *testing.T, env *conformanceEnv, gid, wantPrefix string) {
	t.Helper()
	deadline := time.Now().Add(testPollTimeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	var lastRaw []byte
	for {
		code, _, raw := env.postJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      "bt-peers",
			"method":  "aria2.getPeers",
			"params":  []any{env.tokenParam(), gid},
		})
		if code != http.StatusOK {
			t.Fatalf("aria2.getPeers HTTP %d: %s", code, string(raw))
		}
		lastRaw = raw
		matched, err := checkLoopbackSeederPeer(raw, wantPrefix)
		if err != nil {
			t.Fatalf("aria2.getPeers decode: %v (raw=%s)", err, string(raw))
		}
		if matched {
			assertPeerWireCompliance(t, raw, wantPrefix)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for aria2.getPeers to report loopback seeder; last=%s", string(lastRaw))
		}
		<-ticker.C
	}
}

func checkLoopbackSeederPeer(raw []byte, wantPrefix string) (bool, error) {
	var env rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &env); err != nil {
		return false, err
	}
	if env.Error != nil {
		return false, fmt.Errorf("unexpected RPC error: %+v", env.Error)
	}
	var peers []aria2rpc.PeerDTO
	if err := jsonv2.Unmarshal(env.Result, &peers); err != nil {
		return false, err
	}
	for _, p := range peers {
		portNum, err := strconv.Atoi(p.Port)
		if err != nil {
			return false, fmt.Errorf("invalid peer port %q: %w", p.Port, err)
		}
		rawID, idErr := decodePercentEncodedPeerID(p.PeerID)
		if idErr != nil {
			continue
		}
		if p.IP == "127.0.0.1" && portNum > 0 && bytes.HasPrefix(rawID, []byte(wantPrefix)) && p.Seeder == "true" {
			return true, nil
		}
	}
	return false, nil
}

func assertPeerWireCompliance(t *testing.T, raw []byte, wantPrefix string) {
	t.Helper()
	var env rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &env); err != nil || env.Error != nil {
		t.Fatalf("getPeers envelope err=%v rpcErr=%+v", err, env.Error)
	}
	var peers []map[string]jsontext.Value
	if err := jsonv2.Unmarshal(env.Result, &peers); err != nil || len(peers) == 0 {
		t.Fatalf("getPeers wire objects err=%v len=%d", err, len(peers))
	}
	for i, peer := range peers {
		prefix := "aria2.getPeers[" + strconv.Itoa(i) + "]"
		assertWireStringIntFields(t, peer, []string{"port", "downloadSpeed", "uploadSpeed"})
		for _, boolField := range []string{"amChoking", "peerChoking", "seeder"} {
			v := decodeJSONString(t, peer[boolField])
			if v != "true" && v != "false" {
				t.Errorf("%s.%s = %q, want \"true\" or \"false\"", prefix, boolField, v)
			}
		}
		pid := decodeJSONString(t, peer["peerId"])
		rawID, err := decodePercentEncodedPeerID(pid)
		if err != nil {
			t.Errorf("%s.peerId invalid percent-encoding: %v", prefix, err)
		} else if wantPrefix != "" && !bytes.HasPrefix(rawID, []byte(wantPrefix)) {
			t.Errorf("%s.peerId decoded = %q, want prefix %q", prefix, string(rawID), wantPrefix)
		}
		if bfRaw, ok := peer["bitfield"]; ok {
			bf := decodeJSONString(t, bfRaw)
			if bf != "" && (len(bf)%2 != 0 || !isLowerHex(bf, len(bf))) {
				t.Errorf("%s.bitfield = %q, want even lowercase hex string", prefix, bf)
			}
		}
	}
}

func assertBTFilesWire(t *testing.T, env *conformanceEnv, gid string, alphaLen, betaLen int) {
	t.Helper()
	code, _, raw := env.postJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      "bt-files",
		"method":  "aria2.getFiles",
		"params":  []any{env.tokenParam(), gid},
	})
	if code != http.StatusOK {
		t.Fatalf("aria2.getFiles HTTP %d: %s", code, string(raw))
	}
	auditAria2WireJSON(t, "bt_get_files", raw)

	var resp rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &resp); err != nil || resp.Error != nil {
		t.Fatalf("aria2.getFiles decode err=%v rpcErr=%+v", err, resp.Error)
	}
	var files []aria2rpc.FileDTO
	if err := jsonv2.Unmarshal(resp.Result, &files); err != nil {
		t.Fatalf("unmarshal bt getFiles %s: %v", string(resp.Result), err)
	}
	if len(files) != 2 {
		t.Fatalf("bt getFiles len = %d, want 2 (%+v)", len(files), files)
	}
	if files[0].Index != "1" || files[0].Selected != "true" || files[0].Length != strconv.Itoa(alphaLen) || !strings.HasSuffix(files[0].Path, "alpha.bin") {
		t.Fatalf("bt getFiles[0] unexpected: %+v", files[0])
	}
	if files[1].Index != "2" || files[1].Selected != "true" || files[1].Length != strconv.Itoa(betaLen) || !strings.HasSuffix(files[1].Path, "beta.bin") {
		t.Fatalf("bt getFiles[1] unexpected: %+v", files[1])
	}
}

func waitBTSeedingStatus(t *testing.T, env *conformanceEnv, gid string, totalLen int64) ([]byte, map[string]any) {
	t.Helper()
	deadline := time.Now().Add(testPollTimeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	wantLen := strconv.FormatInt(totalLen, 10)
	var lastRaw []byte
	var lastObj map[string]any
	for {
		code, _, raw := env.postJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      "bt-status",
			"method":  "aria2.tellStatus",
			"params":  []any{env.tokenParam(), gid},
		})
		if code != http.StatusOK {
			t.Fatalf("aria2.tellStatus HTTP %d: %s", code, string(raw))
		}
		var resp rpcEnvelope
		if err := jsonv2.Unmarshal(raw, &resp); err != nil || resp.Error != nil {
			t.Fatalf("aria2.tellStatus decode err=%v rpcErr=%+v", err, resp.Error)
		}
		var obj map[string]any
		if err := jsonv2.Unmarshal(resp.Result, &obj); err != nil {
			t.Fatalf("unmarshal tellStatus result: %v", err)
		}
		lastRaw = raw
		lastObj = obj
		if obj["status"] == "active" && obj["seeder"] == "true" && obj["completedLength"] == wantLen {
			return raw, obj
		}
		if obj["status"] == "error" {
			t.Fatalf("BitTorrent task transitioned to error: %+v", obj)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for BT task %s to enter seeding; last=%+v (raw=%s)", gid, lastObj, string(lastRaw))
		}
		<-ticker.C
	}
}

func assertBTSeedingStatusFields(
	t *testing.T,
	status map[string]any,
	wantInfoHash, wantName string,
	pieceLen, totalLen int64,
) {
	t.Helper()
	wantPieces := strconv.FormatInt((totalLen+pieceLen-1)/pieceLen, 10)
	if status["infoHash"] != wantInfoHash {
		t.Fatalf("tellStatus.infoHash = %v, want %q", status["infoHash"], wantInfoHash)
	}
	if status["bitfield"] != "ffff" {
		t.Fatalf("tellStatus.bitfield = %v, want \"ffff\"", status["bitfield"])
	}
	if status["pieceLength"] != strconv.FormatInt(pieceLen, 10) || status["numPieces"] != wantPieces {
		t.Fatalf("tellStatus piece geometry = (pieceLength=%v, numPieces=%v), want (%d, %s)",
			status["pieceLength"], status["numPieces"], pieceLen, wantPieces)
	}
	if status["totalLength"] != strconv.FormatInt(totalLen, 10) || status["seeder"] != "true" {
		t.Fatalf("tellStatus total/seeder unexpected: %+v", status)
	}
	btMeta, ok := status["bittorrent"].(map[string]any)
	if !ok {
		t.Fatalf("tellStatus missing bittorrent object: %+v", status)
	}
	infoObj, ok := btMeta["info"].(map[string]any)
	if !ok || infoObj["name"] != wantName {
		t.Fatalf("tellStatus.bittorrent.info.name = %+v, want %q", btMeta, wantName)
	}
}

type btFileFixture struct {
	name string
	data []byte
}

type builtConformanceTorrent struct {
	metaBlob []byte
	meta     task.TorrentMeta
	files    []task.TaskFile
}

func buildConformanceTorrent(
	t *testing.T,
	sfs *osfs.ScopedFS,
	seedDir pathalg.LocalDir,
	name string,
	pieceLen int64,
	trackerURL string,
	files []btFileFixture,
) builtConformanceTorrent {
	t.Helper()
	if err := sfs.EnsureRoot(seedDir, 0o755); err != nil {
		t.Fatalf("EnsureRoot(seedDir): %v", err)
	}
	flavor := sfs.LocalPathFlavor()
	rootFolder, err := pathalg.LocalRootedDestFromComponentsFor(flavor, name)
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor(%s): %v", name, err)
	}
	if err := sfs.WithRoot(seedDir, func(root ports.RootHandle) error {
		return root.MkdirAll(rootFolder, 0o755)
	}); err != nil {
		t.Fatalf("MkdirAll(%s): %v", name, err)
	}

	var concat bytes.Buffer
	infoFiles := make([]any, 0, len(files))
	taskFiles := make([]task.TaskFile, 0, len(files))
	for i, f := range files {
		dest, dErr := pathalg.LocalRootedDestFromComponentsFor(flavor, name, f.name)
		if dErr != nil {
			t.Fatalf("LocalRootedDestFromComponentsFor(%s/%s): %v", name, f.name, dErr)
		}
		writeScopedFixtureFile(t, sfs, seedDir, dest, f.data)
		concat.Write(f.data)
		infoFiles = append(infoFiles, map[string]any{
			"length": int64(len(f.data)),
			"path":   []any{f.name},
		})
		taskFiles = append(taskFiles, task.TaskFile{
			Index:    i + 1,
			RelPath:  dest,
			Length:   int64(len(f.data)),
			Selected: true,
		})
	}

	pieces := computeSHA1Pieces(concat.Bytes(), int(pieceLen))
	rootDict := map[string]any{
		"announce":      trackerURL,
		"announce-list": []any{[]any{trackerURL}},
		"info": map[string]any{
			"files":        infoFiles,
			"name":         name,
			"piece length": pieceLen,
			"pieces":       pieces,
		},
	}
	blob := mustEncodeBencode(t, rootDict)
	meta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta: %v", err)
	}
	return builtConformanceTorrent{
		metaBlob: blob,
		meta:     meta,
		files:    taskFiles,
	}
}

func writeScopedFixtureFile(
	t *testing.T,
	sfs *osfs.ScopedFS,
	dir pathalg.LocalDir,
	dest pathalg.LocalRootedDest,
	data []byte,
) {
	t.Helper()
	raf, err := sfs.OpenRandomAccess(dir, dest, 0o644)
	if err != nil {
		t.Fatalf("OpenRandomAccess(%s): %v", dest.SlashPath(), err)
	}
	if _, err := raf.WriteAt(data, 0); err != nil {
		_ = raf.Close()
		t.Fatalf("WriteAt(%s): %v", dest.SlashPath(), err)
	}
	if err := errors.Join(raf.Sync(), raf.Close()); err != nil {
		t.Fatalf("Sync/Close(%s): %v", dest.SlashPath(), err)
	}
}

func computeSHA1Pieces(data []byte, pieceLen int) []byte {
	var out bytes.Buffer
	for off := 0; off < len(data); off += pieceLen {
		end := min(off+pieceLen, len(data))
		sum := sha1.Sum(data[off:end])
		out.Write(sum[:])
	}
	return out.Bytes()
}

type noopBTSessionCallbacks struct{}

func (noopBTSessionCallbacks) OnMetadataResolved(context.Context, ports.ResolvedMetadata) error {
	return nil
}
func (noopBTSessionCallbacks) OnProgress(task.TaskProgress)   {}
func (noopBTSessionCallbacks) OnStateHint(task.TaskStateKind) {}
func (noopBTSessionCallbacks) OnCompleted()                   {}
func (noopBTSessionCallbacks) OnError(int, error)             {}

func startLoopbackBTSeeder(
	t *testing.T,
	sfs *osfs.ScopedFS,
	seedDir pathalg.LocalDir,
	built builtConformanceTorrent,
	tracker *btLoopbackTracker,
) func() {
	t.Helper()
	return startLoopbackBTSeederWithPrefix(t, sfs, seedDir, built, tracker, defaultSeederPeerPrefix)
}

func startLoopbackBTSeederWithPrefix(
	t *testing.T,
	sfs *osfs.ScopedFS,
	seedDir pathalg.LocalDir,
	built builtConformanceTorrent,
	tracker *btLoopbackTracker,
	seederPrefix string,
) func() {
	t.Helper()
	seederEng, err := bt.NewEngine(bt.Config{
		FS:                      sfs,
		Clock:                   sys.NewRealClock(),
		ListenHost:              "127.0.0.1",
		ListenPort:              0,
		EnableDHT:               false,
		EnablePEX:               false,
		EnableLPD:               false,
		NoDefaultPortForwarding: true,
		DisableIPv6:             true,
		DisableUTP:              true,
		PeerIDPrefix:            seederPrefix,
	})
	if err != nil {
		t.Fatalf("bt.NewEngine(seeder): %v", err)
	}

	gid, err := task.GIDFromTaskID(task.TaskID(9001))
	if err != nil {
		_ = seederEng.Close()
		t.Fatalf("GIDFromTaskID: %v", err)
	}
	now := time.Now().UTC()
	seedTask := &task.Task{
		ID:              task.TaskID(9001),
		GID:             gid,
		Protocol:        task.ProtocolBitTorrent,
		State:           task.StateSeeding,
		FinalizingPhase: task.FinalizingPhaseNone,
		Name:            built.meta.Name,
		InfoHash:        algebraic.Some(built.meta.InfoHash),
		MetaBlob:        built.metaBlob,
		TargetDir:       seedDir,
		Files:           built.files,
		CreatedAt:       now,
		UpdatedAt:       now,
		CompletedAt:     algebraic.Some(now),
	}
	opts, err := option.ResolveEffectiveOptions(
		option.TaskOptionLayer{SeedRatio: algebraic.Some(100.0)},
		option.TaskOptionLayer{},
		option.GlobalOptionLayer{},
		option.GlobalOptionLayer{},
		option.GlobalOptionLayer{},
	)
	if err != nil {
		_ = seederEng.Close()
		t.Fatalf("ResolveEffectiveOptions(seeder): %v", err)
	}

	sess, err := seederEng.Start(context.Background(), seedTask, opts, noopBTSessionCallbacks{})
	if err != nil {
		_ = seederEng.Close()
		t.Fatalf("seederEng.Start: %v", err)
	}

	tracker.waitAnnounce(t, testPollTimeout, func(rec btAnnounceRecord) bool {
		return strings.HasPrefix(rec.peerID, seederPrefix) && rec.port > 0
	})

	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = sess.Cancel(ctx)
		_ = seederEng.CloseContext(ctx)
	}
}

type btAnnounceRecord struct {
	peerID string
	event  string
	port   int
}

type btPeerAddr struct {
	ip   net.IP
	port uint16
}

type btLoopbackTracker struct {
	srv     *httptest.Server
	mu      sync.Mutex
	peers   map[[20]byte]map[string]btPeerAddr
	records []btAnnounceRecord
	notify  chan struct{}
}

func newBTLoopbackTracker(t *testing.T) *btLoopbackTracker {
	t.Helper()
	tr := &btLoopbackTracker{
		peers:  make(map[[20]byte]map[string]btPeerAddr),
		notify: make(chan struct{}, 64),
	}
	tr.srv = httptest.NewServer(http.HandlerFunc(tr.handleAnnounce))
	return tr
}

func (tr *btLoopbackTracker) url() string {
	return tr.srv.URL + "/announce"
}

func (tr *btLoopbackTracker) close() {
	if tr != nil && tr.srv != nil {
		tr.srv.Close()
	}
}

func (tr *btLoopbackTracker) handleAnnounce(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rawIH := q.Get("info_hash")
	if len(rawIH) != 20 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var ih [20]byte
	copy(ih[:], rawIH)

	peerID := q.Get("peer_id")
	event := q.Get("event")
	port, _ := strconv.Atoi(q.Get("port"))

	tr.mu.Lock()
	tr.records = append(tr.records, btAnnounceRecord{peerID: peerID, event: event, port: port})
	swarm, ok := tr.peers[ih]
	if !ok {
		swarm = make(map[string]btPeerAddr)
		tr.peers[ih] = swarm
	}
	if event == "stopped" {
		delete(swarm, peerID)
	} else if port > 0 && port <= 65535 {
		swarm[peerID] = btPeerAddr{ip: net.IPv4(127, 0, 0, 1).To4(), port: uint16(port)}
	}
	var compact []byte
	for pid, pe := range swarm {
		if pid == peerID {
			continue
		}
		var entry [6]byte
		copy(entry[:4], pe.ip.To4())
		binary.BigEndian.PutUint16(entry[4:6], pe.port)
		compact = append(compact, entry[:]...)
	}
	tr.mu.Unlock()

	select {
	case tr.notify <- struct{}{}:
	default:
	}

	var buf bytes.Buffer
	if err := encodeBencode(&buf, map[string]any{
		"interval":   5,
		"complete":   1,
		"incomplete": 1,
		"peers":      compact,
	}); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write(buf.Bytes())
}

func (tr *btLoopbackTracker) waitAnnounce(t *testing.T, timeout time.Duration, pred func(btAnnounceRecord) bool) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		tr.mu.Lock()
		recs := slices.Clone(tr.records)
		tr.mu.Unlock()
		for _, rec := range recs {
			if pred(rec) {
				return
			}
		}
		select {
		case <-tr.notify:
		case <-timer.C:
			t.Fatalf("timed out after %v waiting for tracker announce; records=%+v", timeout, recs)
		}
	}
}

func mustEncodeBencode(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := encodeBencode(&buf, v); err != nil {
		t.Fatalf("encodeBencode: %v", err)
	}
	return buf.Bytes()
}

func encodeBencode(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case string:
		buf.WriteString(strconv.Itoa(len(x)))
		buf.WriteByte(':')
		buf.WriteString(x)
		return nil
	case []byte:
		buf.WriteString(strconv.Itoa(len(x)))
		buf.WriteByte(':')
		buf.Write(x)
		return nil
	case int:
		buf.WriteByte('i')
		buf.WriteString(strconv.Itoa(x))
		buf.WriteByte('e')
		return nil
	case int64:
		buf.WriteByte('i')
		buf.WriteString(strconv.FormatInt(x, 10))
		buf.WriteByte('e')
		return nil
	case []any:
		buf.WriteByte('l')
		for _, elem := range x {
			if err := encodeBencode(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
		return nil
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		buf.WriteByte('d')
		for _, k := range keys {
			if err := encodeBencode(buf, k); err != nil {
				return err
			}
			if err := encodeBencode(buf, x[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('e')
		return nil
	default:
		return fmt.Errorf("unsupported bencode type %T", v)
	}
}

func isLowerHex(s string, wantLen int) bool {
	if len(s) != wantLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func decodePercentEncodedPeerID(encoded string) ([]byte, error) {
	if len(encoded) < 20 || len(encoded) > 60 {
		return nil, fmt.Errorf("encoded peerId length %d out of [20, 60]", len(encoded))
	}
	out := make([]byte, 0, 20)
	for i := 0; i < len(encoded); {
		b := encoded[i]
		if b == '%' {
			if i+2 >= len(encoded) {
				return nil, fmt.Errorf("truncated percent escape at %d in %q", i, encoded)
			}
			hi, ok1 := fromUpperHexDigit(encoded[i+1])
			lo, ok2 := fromUpperHexDigit(encoded[i+2])
			if !ok1 || !ok2 {
				return nil, fmt.Errorf("non-uppercase or invalid percent escape %q in %q", encoded[i:i+3], encoded)
			}
			decoded := (hi << 4) | lo
			if isRFC3986Unreserved(decoded) {
				return nil, fmt.Errorf("RFC 3986 unreserved byte 0x%02x must not be percent-encoded in %q", decoded, encoded)
			}
			out = append(out, decoded)
			i += 3
			continue
		}
		if !isRFC3986Unreserved(b) {
			return nil, fmt.Errorf("non-unreserved byte 0x%02x must be percent-encoded in peerId %q", b, encoded)
		}
		out = append(out, b)
		i++
	}
	if len(out) != 20 {
		return nil, fmt.Errorf("decoded peerId length = %d, want 20 (encoded=%q)", len(out), encoded)
	}
	return out, nil
}

func isRFC3986Unreserved(b byte) bool {
	return (b >= 'A' && b <= 'Z') ||
		(b >= 'a' && b <= 'z') ||
		(b >= '0' && b <= '9') ||
		b == '-' || b == '.' || b == '_' || b == '~'
}

func fromUpperHexDigit(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}
