package conformance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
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
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/entry/aria2rpc"
	"github.com/wentf9/kakera/internal/host/sys"
	"go.uber.org/goleak"
)

type richBTFileSpec struct {
	path []string
	data []byte
}

type richTorrentOptions struct {
	name         string
	pieceLen     int64
	announce     string
	announceList [][]string
	creationDate int64
	comment      string
	private      bool
	files        []richBTFileSpec
}

func buildRichMultiFileTorrent(
	t *testing.T,
	sfs *osfs.ScopedFS,
	seedDir pathalg.LocalDir,
	opts richTorrentOptions,
) builtConformanceTorrent {
	t.Helper()
	if err := sfs.EnsureRoot(seedDir, 0o755); err != nil {
		t.Fatalf("EnsureRoot(seedDir): %v", err)
	}
	flavor := sfs.LocalPathFlavor()

	var concat bytes.Buffer
	infoFiles := make([]any, 0, len(opts.files))
	taskFiles := make([]task.TaskFile, 0, len(opts.files))
	for i, f := range opts.files {
		fullParts := make([]string, 0, 1+len(f.path))
		fullParts = append(fullParts, opts.name)
		fullParts = append(fullParts, f.path...)
		dest, err := pathalg.LocalRootedDestFromComponentsFor(flavor, fullParts...)
		if err != nil {
			t.Fatalf("LocalRootedDestFromComponentsFor(%v): %v", fullParts, err)
		}
		ensureParentDirs(t, sfs, seedDir, flavor, fullParts[:len(fullParts)-1])
		writeScopedFixtureFile(t, sfs, seedDir, dest, f.data)
		concat.Write(f.data)

		bPath := make([]any, len(f.path))
		for j, seg := range f.path {
			bPath[j] = seg
		}
		infoFiles = append(infoFiles, map[string]any{
			"length": int64(len(f.data)),
			"path":   bPath,
		})
		taskFiles = append(taskFiles, task.TaskFile{
			Index:    i + 1,
			RelPath:  dest,
			Length:   int64(len(f.data)),
			Selected: true,
		})
	}

	infoDict := map[string]any{
		"files":        infoFiles,
		"name":         opts.name,
		"piece length": opts.pieceLen,
		"pieces":       computeSHA1Pieces(concat.Bytes(), int(opts.pieceLen)),
	}
	if opts.private {
		infoDict["private"] = int64(1)
	}
	rootDict := map[string]any{
		"announce": opts.announce,
		"info":     infoDict,
	}
	if len(opts.announceList) > 0 {
		tiers := make([]any, len(opts.announceList))
		for i, tier := range opts.announceList {
			bTier := make([]any, len(tier))
			for j, u := range tier {
				bTier[j] = u
			}
			tiers[i] = bTier
		}
		rootDict["announce-list"] = tiers
	}
	if opts.creationDate > 0 {
		rootDict["creation date"] = opts.creationDate
	}
	if opts.comment != "" {
		rootDict["comment"] = opts.comment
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

func ensureParentDirs(
	t *testing.T,
	sfs *osfs.ScopedFS,
	seedDir pathalg.LocalDir,
	flavor pathalg.LocalPathFlavor,
	dirParts []string,
) {
	t.Helper()
	if len(dirParts) == 0 {
		return
	}
	parentDest, err := pathalg.LocalRootedDestFromComponentsFor(flavor, dirParts...)
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor(dir %v): %v", dirParts, err)
	}
	if err := sfs.WithRoot(seedDir, func(root ports.RootHandle) error {
		return root.MkdirAll(parentDest, 0o755)
	}); err != nil {
		t.Fatalf("MkdirAll(%v): %v", dirParts, err)
	}
}

func (tr *btLoopbackTracker) removePeerPrefix(prefix string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	for _, swarm := range tr.peers {
		for pid := range swarm {
			if strings.HasPrefix(pid, prefix) {
				delete(swarm, pid)
			}
		}
	}
}

func TestAriaNgHighValue_BTMetadataPeersPerFileProgressAndRestart(t *testing.T) {
	defer goleak.VerifyNone(t)

	tracker := newBTLoopbackTracker(t)
	defer tracker.close()

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	const (
		torrentName  = "hv-multi-pack"
		pieceLen     = int64(16384)
		creationUnix = int64(1735689600)
		passkeyVal   = "secret-passkey-999"
		trackerPw    = "secret-tracker-pw-888"
		commentTok   = "secret-comment-bearer-777"
		seederPrefix = "-qB4520-"
	)
	readmeData := makeDeterministicPayload(0x61, 48<<10)
	skipData := makeDeterministicPayload(0x62, 64<<10)
	keepData := makeDeterministicPayload(0x63, 256<<10)

	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "hv-seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(hv-seed): %v", err)
	}
	primaryTracker := tracker.url() + "?passkey=" + passkeyVal
	secondaryTracker := "http://truser:" + trackerPw + "@127.0.0.1:1/announce?token=" + passkeyVal
	built := buildRichMultiFileTorrent(t, env.sfs, seedDir, richTorrentOptions{
		name:         torrentName,
		pieceLen:     pieceLen,
		announce:     primaryTracker,
		announceList: [][]string{{primaryTracker}, {secondaryTracker}},
		creationDate: creationUnix,
		comment:      "Kakera high-value pack Authorization: Bearer " + commentTok,
		files: []richBTFileSpec{
			{path: []string{"docs", "readme.txt"}, data: readmeData},
			{path: []string{"media", "skip.bin"}, data: skipData},
			{path: []string{"media", "keep.bin"}, data: keepData},
		},
	})

	stopSeeder := startLoopbackBTSeederWithPrefix(t, env.sfs, seedDir, built, tracker, seederPrefix)
	defer stopSeeder()

	b64Blob := base64.StdEncoding.EncodeToString(built.metaBlob)
	gid := callRPC[string](env, "hv-bt-add", "aria2.addTorrent", b64Blob, []string{}, map[string]any{
		"pause":              "true",
		"max-download-limit": "8K",
		"seed-ratio":         "100",
	})

	assertMultiFileBTMetadataWire(t, env, gid, torrentName, creationUnix, passkeyVal, trackerPw, commentTok)
	assertFileSelectionStates(t, env, gid, []bool{true, true, true})

	if ok := callRPC[string](env, "hv-sel", "aria2.changeOption", gid, map[string]any{"select-file": "1,3"}); ok != "OK" {
		t.Fatalf("paused changeOption(select-file=1,3) = %q, want OK", ok)
	}
	assertFileSelectionStates(t, env, gid, []bool{true, false, true})

	for i, badSel := range []string{"", "0", "99", "abc", "3-1"} {
		errObj := callAriaNgRPCExpect400(t, env, "hv-badsel-"+strconv.Itoa(i), "aria2.changeOption", gid, map[string]any{
			"select-file": badSel,
		})
		if errObj.Code != aria2rpc.CodeAria2InvalidOption {
			t.Errorf("paused invalid select-file=%q code = %d, want %d", badSel, errObj.Code, aria2rpc.CodeAria2InvalidOption)
		}
	}
	assertFileSelectionStates(t, env, gid, []bool{true, false, true})

	if got := callRPC[string](env, "hv-unpause", "aria2.unpause", gid); got != gid {
		t.Fatalf("unpause = %q, want %q", got, gid)
	}
	waitAndAssertBTPeersWithPrefix(t, env, gid, seederPrefix)
	waitLiveSelectedFileProgress(t, env, gid, testPollTimeout)

	activeBadErr := callAriaNgRPCExpect400(t, env, "hv-active-badsel", "aria2.changeOption", gid, map[string]any{
		"select-file": "99",
	})
	if activeBadErr.Code != aria2rpc.CodeAria2InvalidOption {
		t.Fatalf("active invalid select-file code = %d, want %d", activeBadErr.Code, aria2rpc.CodeAria2InvalidOption)
	}
	assertFileSelectionStates(t, env, gid, []bool{true, false, true})

	if ok := callRPC[string](env, "hv-unlim", "aria2.changeOption", gid, map[string]any{"max-download-limit": "0"}); ok != "OK" {
		t.Fatalf("changeOption(max-download-limit=0) = %q, want OK", ok)
	}
	waitBTSeedingStatus(t, env, gid, int64(len(readmeData)+len(keepData)))

	seedSelErr := callAriaNgRPCExpect400(t, env, "hv-seed-sel", "aria2.changeOption", gid, map[string]any{"select-file": "1"})
	if seedSelErr.Code != aria2rpc.CodeAria2IllegalState {
		t.Fatalf("seeding select-file code = %d, want %d (%+v)", seedSelErr.Code, aria2rpc.CodeAria2IllegalState, seedSelErr)
	}

	assertPerFileCompletedBytes(t, env, gid, []int64{int64(len(readmeData)), 0, int64(len(keepData))}, []bool{true, false, true})
	if _, gotHash := env.readDownloadedFile(torrentName + "/docs/readme.txt"); gotHash != sha256Hex(readmeData) {
		t.Fatalf("readme.txt SHA-256 = %s, want %s", gotHash, sha256Hex(readmeData))
	}
	if _, gotHash := env.readDownloadedFile(torrentName + "/media/keep.bin"); gotHash != sha256Hex(keepData) {
		t.Fatalf("keep.bin SHA-256 = %s, want %s", gotHash, sha256Hex(keepData))
	}
	assertDownloadedFileAbsent(t, env, torrentName+"/media/skip.bin")

	assertUnresolvedMagnetTrackerRedaction(t, env)

	if got := callRPC[string](env, "hv-pause", "aria2.pause", gid); got != gid {
		t.Fatalf("pause = %q, want %q", got, gid)
	}
	env.waitStatus(gid, "paused", testPollTimeout)
	stateDir := env.stateDir
	downloadDir := env.downloadDir
	env.close()

	reopened := newConformanceEnv(t, envOptions{
		secret:           testRPCSecret,
		reuseStateDir:    stateDir,
		reuseDownloadDir: downloadDir,
	})
	defer reopened.close()

	assertMultiFileBTMetadataWire(t, reopened, gid, torrentName, creationUnix, passkeyVal, trackerPw, commentTok)
	assertPerFileCompletedBytes(t, reopened, gid, []int64{int64(len(readmeData)), 0, int64(len(keepData))}, []bool{true, false, true})
}

func assertMultiFileBTMetadataWire(
	t *testing.T,
	env *conformanceEnv,
	gid, wantName string,
	wantCreation int64,
	forbiddenSecrets ...string,
) {
	t.Helper()
	code, _, raw := env.postJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      "hv-bt-meta",
		"method":  "aria2.tellStatus",
		"params":  []any{env.tokenParam(), gid},
	})
	if code != http.StatusOK {
		t.Fatalf("tellStatus HTTP %d: %s", code, string(raw))
	}
	auditAria2WireJSON(t, "hv_bt_tell_status", raw)

	rawText := string(raw)
	for _, secretVal := range forbiddenSecrets {
		if strings.Contains(rawText, secretVal) {
			t.Fatalf("tellStatus leaked secret %q in wire response: %s", secretVal, rawText)
		}
	}

	var resp rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &resp); err != nil || resp.Error != nil {
		t.Fatalf("tellStatus envelope err=%v rpcErr=%+v", err, resp.Error)
	}
	var statusObj map[string]jsontext.Value
	if err := jsonv2.Unmarshal(resp.Result, &statusObj); err != nil {
		t.Fatalf("unmarshal tellStatus object: %v", err)
	}
	var btObj map[string]jsontext.Value
	if err := jsonv2.Unmarshal(statusObj["bittorrent"], &btObj); err != nil {
		t.Fatalf("unmarshal bittorrent object: %v (raw=%s)", err, string(statusObj["bittorrent"]))
	}
	if decodeJSONString(t, btObj["mode"]) != "multi" {
		t.Fatalf("bittorrent.mode = %s, want \"multi\"", string(btObj["mode"]))
	}
	cdRaw, ok := btObj["creationDate"]
	if !ok || cdRaw.Kind() != '0' {
		t.Fatalf("bittorrent.creationDate must be JSON integer, got kind=%q raw=%s", cdRaw.Kind(), string(cdRaw))
	}
	var gotCD int64
	if err := jsonv2.Unmarshal(cdRaw, &gotCD); err != nil || gotCD != wantCreation {
		t.Fatalf("bittorrent.creationDate = %d (err=%v), want %d", gotCD, err, wantCreation)
	}
	comment := decodeJSONString(t, btObj["comment"])
	if !strings.Contains(comment, "Kakera high-value pack") {
		t.Fatalf("bittorrent.comment = %q, missing expected prefix", comment)
	}
	var announceList [][]string
	if err := jsonv2.Unmarshal(btObj["announceList"], &announceList); err != nil || len(announceList) != 2 {
		t.Fatalf("bittorrent.announceList = %v (err=%v), want 2 tiers", announceList, err)
	}
	var infoObj map[string]string
	if err := jsonv2.Unmarshal(btObj["info"], &infoObj); err != nil || infoObj["name"] != wantName {
		t.Fatalf("bittorrent.info = %v (err=%v), want name=%q", infoObj, err, wantName)
	}
}

func assertFileSelectionStates(t *testing.T, env *conformanceEnv, gid string, wantSelected []bool) {
	t.Helper()
	files := callRPC[[]aria2rpc.FileDTO](env, "hv-getfiles", "aria2.getFiles", gid)
	if len(files) != len(wantSelected) {
		t.Fatalf("getFiles len = %d, want %d (%+v)", len(files), len(wantSelected), files)
	}
	for i, want := range wantSelected {
		wantStr := strconv.FormatBool(want)
		if files[i].Index != strconv.Itoa(i+1) || files[i].Selected != wantStr {
			t.Fatalf("getFiles[%d] = (index=%q, selected=%q), want (%d, %q)", i, files[i].Index, files[i].Selected, i+1, wantStr)
		}
	}
}

func waitLiveSelectedFileProgress(t *testing.T, env *conformanceEnv, gid string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	for {
		files := callRPC[[]aria2rpc.FileDTO](env, "hv-live-files", "aria2.getFiles", gid)
		if len(files) == 3 {
			f0, err0 := strconv.ParseInt(files[0].CompletedLength, 10, 64)
			f1, err1 := strconv.ParseInt(files[1].CompletedLength, 10, 64)
			f2, err2 := strconv.ParseInt(files[2].CompletedLength, 10, 64)
			if err0 == nil && err1 == nil && err2 == nil && (f0 > 0 || f2 > 0) {
				if f1 != 0 || files[1].Selected != "false" {
					t.Fatalf("unselected file[1] leaked live progress: %+v", files[1])
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for live per-file completedLength > 0 on selected files")
		}
		<-ticker.C
	}
}

func assertPerFileCompletedBytes(
	t *testing.T,
	env *conformanceEnv,
	gid string,
	wantCompleted []int64,
	wantSelected []bool,
) {
	t.Helper()
	files := callRPC[[]aria2rpc.FileDTO](env, "hv-files-progress", "aria2.getFiles", gid)
	if len(files) != len(wantCompleted) {
		t.Fatalf("getFiles len = %d, want %d (%+v)", len(files), len(wantCompleted), files)
	}
	for i, wantBytes := range wantCompleted {
		wantStr := strconv.FormatInt(wantBytes, 10)
		wantSel := strconv.FormatBool(wantSelected[i])
		if files[i].CompletedLength != wantStr || files[i].Selected != wantSel {
			t.Fatalf("files[%d] = (completedLength=%q, selected=%q, path=%q), want (%q, %q)",
				i, files[i].CompletedLength, files[i].Selected, files[i].Path, wantStr, wantSel)
		}
	}
}

func assertDownloadedFileAbsent(t *testing.T, env *conformanceEnv, rel string) {
	t.Helper()
	dest, err := pathalg.ParseLocalRootedDestFor(rel, osfs.HostLocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", rel, err)
	}
	err = env.sfs.WithRoot(env.downloadDir, func(root ports.RootHandle) error {
		_, lErr := root.Lstat(dest)
		return lErr
	})
	if err == nil {
		t.Fatalf("unselected file %q unexpectedly exists in downloadDir", rel)
	}
}

func assertUnresolvedMagnetTrackerRedaction(t *testing.T, env *conformanceEnv) {
	t.Helper()
	const (
		magUserPw  = "mag-secret-pw-4242"
		magPasskey = "mag-secret-passkey-4242"
		magPathHex = "deadbeefcafebabe1122334455667788"
	)
	trUserPass := "http://u1:" + magUserPw + "@127.0.0.1:1/announce?passkey=" + magPasskey
	trPathKey := "https://pt.example/" + magPathHex + "/announce"
	magURI := "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=mag-pack" +
		"&tr=" + url.QueryEscape(trUserPass) +
		"&tr=" + url.QueryEscape(trPathKey)
	magGID := callRPC[string](env, "hv-mag-add", "aria2.addUri", []string{magURI}, map[string]any{"pause": "true"})

	statusRaw := postRPCExpect200AndNoSecrets(t, env, "hv-mag-status", "aria2.tellStatus", []any{magGID}, magUserPw, magPasskey, magPathHex)
	filesRaw := postRPCExpect200AndNoSecrets(t, env, "hv-mag-files", "aria2.getFiles", []any{magGID}, magUserPw, magPasskey, magPathHex)
	urisRaw := postRPCExpect200AndNoSecrets(t, env, "hv-mag-uris", "aria2.getUris", []any{magGID}, magUserPw, magPasskey, magPathHex)

	if strings.Contains(string(filesRaw), "magnet:") {
		t.Fatalf("magnet getFiles must omit raw magnet: URIs, got: %s", string(filesRaw))
	}
	if !strings.Contains(string(urisRaw), "[REDACTED]") {
		t.Fatalf("magnet getUris must redact secrets with [REDACTED], got: %s", string(urisRaw))
	}

	var resp rpcEnvelope
	if err := jsonv2.Unmarshal(statusRaw, &resp); err != nil || resp.Error != nil {
		t.Fatalf("magnet tellStatus decode err=%v rpcErr=%+v", err, resp.Error)
	}
	var st struct {
		Files      []aria2rpc.FileDTO `json:"files"`
		BitTorrent struct {
			AnnounceList [][]string `json:"announceList"`
		} `json:"bittorrent"`
	}
	if err := jsonv2.Unmarshal(resp.Result, &st); err != nil {
		t.Fatalf("unmarshal magnet status: %v", err)
	}
	if len(st.BitTorrent.AnnounceList) != 2 {
		t.Fatalf("unresolved magnet announceList = %v, want 2 redacted tiers", st.BitTorrent.AnnounceList)
	}
	for i, tier := range st.BitTorrent.AnnounceList {
		if len(tier) != 1 || !strings.Contains(tier[0], "[REDACTED]") {
			t.Fatalf("unresolved magnet announceList[%d] = %v, want 1 redacted tracker", i, tier)
		}
	}
	for i, f := range st.Files {
		if len(f.URIs) != 0 {
			t.Fatalf("unresolved magnet tellStatus.files[%d].uris = %+v, want empty (magnet omitted)", i, f.URIs)
		}
	}
}

func TestAriaNgHighValue_GetOptionDefaultDirAndTempDirBackfill(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret, useTempDir: true})
	defer env.close()

	wantTempDir, ok := env.tempDir.Get()
	if !ok {
		t.Fatal("expected env.tempDir to be configured")
	}

	targetPath := "/hv/dir-backfill.bin"
	targetURL := env.fileSrv.url(targetPath)

	gid := callRPC[string](env, "bf-add", "aria2.addUri", []string{targetURL}, map[string]any{
		"out":   "dir-backfill.bin",
		"pause": "true",
	})
	opts := callRPC[map[string]string](env, "bf-getopt", "aria2.getOption", gid)
	if opts["dir"] != env.downloadDir.Raw() {
		t.Fatalf("getOption[dir] = %q, want default %q", opts["dir"], env.downloadDir.Raw())
	}
	if opts["temp-dir"] != wantTempDir.Raw() {
		t.Fatalf("getOption[temp-dir] = %q, want default %q", opts["temp-dir"], wantTempDir.Raw())
	}

	payload := makeDeterministicPayload(0x74, 48<<10)
	env.fileSrv.addStatic(targetPath, payload, "")
	if got := callRPC[string](env, "bf-rm", "aria2.forceRemove", gid); got != gid {
		t.Fatalf("forceRemove = %q, want %q", got, gid)
	}
	env.waitStatus(gid, "removed", testPollTimeout)

	otherDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "other-dl"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(other-dl): %v", err)
	}
	if err := env.sfs.EnsureRoot(otherDir, 0o755); err != nil {
		t.Fatalf("EnsureRoot(other-dl): %v", err)
	}
	if res := callRPC[string](env, "bf-chgglob", "aria2.changeGlobalOption", map[string]any{"dir": otherDir.Raw()}); res != "OK" {
		t.Fatalf("changeGlobalOption(dir) = %q, want OK", res)
	}

	forwarded := make(map[string]any, len(opts))
	for k, v := range opts {
		forwarded[k] = v
	}
	retryGID := callRPC[string](env, "bf-retry", "aria2.addUri", []string{targetURL}, forwarded)
	env.waitStatus(retryGID, "complete", testPollTimeout)
	retryOpts := callRPC[map[string]string](env, "bf-retry-opt", "aria2.getOption", retryGID)
	if retryOpts["dir"] != env.downloadDir.Raw() {
		t.Fatalf("retried task getOption[dir] = %q, want %q", retryOpts["dir"], env.downloadDir.Raw())
	}
	if _, gotHash := env.readDownloadedFile("dir-backfill.bin"); gotHash != sha256Hex(payload) {
		t.Fatalf("retried dir-backfill.bin SHA-256 = %s, want %s", gotHash, sha256Hex(payload))
	}
}

type sftpStubProtocolEngine struct{}

func (sftpStubProtocolEngine) Protocol() task.Protocol { return task.ProtocolSFTP }

func (sftpStubProtocolEngine) CanHandle(uri string) bool {
	return strings.HasPrefix(strings.ToLower(uri), "sftp://")
}

func (sftpStubProtocolEngine) Start(
	_ context.Context,
	_ *task.Task,
	_ option.EffectiveTaskOptions,
	_ ports.SessionCallbacks,
) (ports.ProtocolSession, error) {
	return nil, errors.New("sftp stub engine does not execute sessions")
}

func TestAriaNgHighValue_DynamicEnabledFeaturesAndReadOnlyGlobalOptions(t *testing.T) {
	defer goleak.VerifyNone(t)

	featureCases := []struct {
		name string
		opts envOptions
		want []string
	}{
		{
			name: "HTTPOnly_IPv6",
			opts: envOptions{secret: testRPCSecret, disableBT: true},
			want: []string{"Async DNS", "HTTPS", "IPv6", "Message Digest", "Metalink"},
		},
		{
			name: "HTTP_BT_IPv6",
			opts: envOptions{secret: testRPCSecret},
			want: []string{"Async DNS", "BitTorrent", "HTTPS", "IPv6", "Message Digest", "Metalink"},
		},
		{
			name: "HTTP_BT_SFTP_IPv6",
			opts: envOptions{secret: testRPCSecret, extraEngines: []ports.ProtocolEngine{sftpStubProtocolEngine{}}},
			want: []string{"Async DNS", "BitTorrent", "HTTPS", "IPv6", "Message Digest", "Metalink", "SFTP"},
		},
		{
			name: "HTTPOnly_DisableIPv6",
			opts: envOptions{secret: testRPCSecret, disableBT: true, disableIPv6: true},
			want: []string{"Async DNS", "HTTPS", "Message Digest", "Metalink"},
		},
	}
	for _, tc := range featureCases {
		t.Run(tc.name, func(t *testing.T) {
			env := newConformanceEnv(t, tc.opts)
			defer env.close()
			ver := callRPC[aria2rpc.VersionDTO](env, "ver-"+tc.name, "aria2.getVersion")
			if !slices.Equal(ver.EnabledFeatures, tc.want) {
				t.Fatalf("enabledFeatures = %v, want %v", ver.EnabledFeatures, tc.want)
			}
			if slices.Contains(ver.EnabledFeatures, "GZip") {
				t.Fatalf("enabledFeatures must never advertise GZip: %v", ver.EnabledFeatures)
			}
		})
	}

	allEight := map[string]string{
		"listen-port":          "26881",
		"enable-dht":           "true",
		"enable-peer-exchange": "true",
		"bt-enable-lpd":        "false",
		"peer-id-prefix":       "-KK0100-",
		"peer-agent":           "Kakera/0.1.0",
		"no-proxy":             "localhost,127.0.0.1",
		"log-level":            "info",
	}
	env := newConformanceEnv(t, envOptions{
		secret:                testRPCSecret,
		readOnlyGlobalOptions: allEight,
	})
	defer env.close()

	gopts := callRPC[map[string]string](env, "ro-global", "aria2.getGlobalOption")
	for k, wantVal := range allEight {
		if gopts[k] != wantVal {
			t.Errorf("getGlobalOption[%q] = %q, want %q", k, gopts[k], wantVal)
		}
	}

	gid := callRPC[string](env, "ro-add", "aria2.addUri", []string{env.fileSrv.url("/ro/a.bin")}, map[string]any{"pause": "true"})
	topts := callRPC[map[string]string](env, "ro-task", "aria2.getOption", gid)
	for k := range allEight {
		if _, leaked := topts[k]; leaked {
			t.Errorf("getOption(gid) leaked read-only global key %q=%q", k, topts[k])
		}
	}

	t.Run("reject_invalid_readonly_global_options_config", func(t *testing.T) {
		for _, bad := range []map[string]string{
			{"metalink-language": "en"},
			{"rpc-secret": "should-fail"},
			{"split": "8"},
		} {
			if _, err := aria2rpc.NewServer(aria2rpc.Config{
				Engine:                env.eng,
				ReadOnlyGlobalOptions: bad,
			}); !errors.Is(err, aria2rpc.ErrInvalidConfig) {
				t.Errorf("NewServer(ReadOnlyGlobalOptions=%v) err = %v, want ErrInvalidConfig", bad, err)
			}
		}
	})

	assertReadOnlyRuntime3PlaneContract(t, env, gid, allEight)

	stateDir := env.stateDir
	downloadDir := env.downloadDir
	env.close()

	reopened := newConformanceEnv(t, envOptions{
		secret:           testRPCSecret,
		reuseStateDir:    stateDir,
		reuseDownloadDir: downloadDir,
	})
	defer reopened.close()

	reopenedGlobal := callRPC[map[string]string](reopened, "ro-reopen-glob", "aria2.getGlobalOption")
	reopenedTask := callRPC[map[string]string](reopened, "ro-reopen-task", "aria2.getOption", gid)
	for _, k := range option.ReadOnlyRuntimeKeys() {
		if v, exists := reopenedGlobal[k]; exists {
			t.Errorf("read-only key %q=%q leaked into SQLite persisted getGlobalOption", k, v)
		}
		if v, exists := reopenedTask[k]; exists {
			t.Errorf("read-only key %q=%q leaked into reopened getOption(gid)", k, v)
		}
	}
}

func assertReadOnlyRuntime3PlaneContract(
	t *testing.T,
	env *conformanceEnv,
	gid string,
	allEight map[string]string,
) {
	t.Helper()
	mutations := map[string]string{
		"bt-enable-lpd":        "true",
		"enable-dht":           "false",
		"enable-peer-exchange": "false",
		"listen-port":          "6999",
		"log-level":            "debug",
		"no-proxy":             "evil.example",
		"peer-agent":           "mutated/9.9",
		"peer-id-prefix":       "-MU9999-",
	}
	sampleURL := env.fileSrv.url("/ro/reject.bin")
	for _, k := range option.ReadOnlyRuntimeKeys() {
		mutVal := mutations[k]
		if e := callAriaNgRPCExpect400(t, env, "ro-chgglob-"+k, "aria2.changeGlobalOption", map[string]any{k: mutVal}); e.Code != aria2rpc.CodeAria2InvalidOption {
			t.Errorf("changeGlobalOption(%s) code = %d, want %d (%+v)", k, e.Code, aria2rpc.CodeAria2InvalidOption, e)
		}
		if e := callAriaNgRPCExpect400(t, env, "ro-chgopt-"+k, "aria2.changeOption", gid, map[string]any{k: mutVal}); e.Code != aria2rpc.CodeAria2InvalidOption {
			t.Errorf("changeOption(%s) code = %d, want %d (%+v)", k, e.Code, aria2rpc.CodeAria2InvalidOption, e)
		}
		if e := callAriaNgRPCExpect400(t, env, "ro-add-"+k, "aria2.addUri", []string{sampleURL}, map[string]any{k: mutVal}); e.Code != aria2rpc.CodeAria2InvalidOption {
			t.Errorf("addUri(%s) code = %d, want %d (%+v)", k, e.Code, aria2rpc.CodeAria2InvalidOption, e)
		}
	}

	t.Run("mixed_mutable_and_readonly_fails_atomically", func(t *testing.T) {
		assertMixedMutableAndReadOnlyAtomicFail(t, env, gid, allEight)
	})

	t.Run("plane3_passthrough_preserves_plane2", func(t *testing.T) {
		if ok := callRPC[string](env, "ro-plane3", "aria2.changeGlobalOption", map[string]any{"enable-mmap": "true"}); ok != "OK" {
			t.Fatalf("Plane 3 changeGlobalOption(enable-mmap) = %q, want OK", ok)
		}
		plane3Global := callRPC[map[string]string](env, "ro-plane3-get", "aria2.getGlobalOption")
		if plane3Global["enable-mmap"] != "true" || plane3Global["log-level"] != allEight["log-level"] {
			t.Fatalf("Plane 3 echo mismatch: enable-mmap=%q log-level=%q", plane3Global["enable-mmap"], plane3Global["log-level"])
		}
	})
}

func assertMixedMutableAndReadOnlyAtomicFail(
	t *testing.T,
	env *conformanceEnv,
	gid string,
	allEight map[string]string,
) {
	t.Helper()
	beforeSplit := callRPC[map[string]string](env, "ro-split-before", "aria2.getGlobalOption")["split"]
	mixErr := callAriaNgRPCExpect400(t, env, "ro-mix", "aria2.changeGlobalOption", map[string]any{
		"split":     "12",
		"log-level": "debug",
	})
	if mixErr.Code != aria2rpc.CodeAria2InvalidOption {
		t.Fatalf("mixed changeGlobalOption code = %d, want %d", mixErr.Code, aria2rpc.CodeAria2InvalidOption)
	}
	afterGlobal := callRPC[map[string]string](env, "ro-after-glob", "aria2.getGlobalOption")
	if afterGlobal["split"] != beforeSplit {
		t.Fatalf("mixed changeGlobalOption partially applied split=%q, want %q", afterGlobal["split"], beforeSplit)
	}
	for k, wantVal := range allEight {
		if afterGlobal[k] != wantVal {
			t.Errorf("getGlobalOption[%q] = %q after rejected mutations, want true YAML %q", k, afterGlobal[k], wantVal)
		}
	}

	afterTask := callRPC[map[string]string](env, "ro-after-task", "aria2.getOption", gid)
	for _, k := range option.ReadOnlyRuntimeKeys() {
		if v, leaked := afterTask[k]; leaked {
			t.Errorf("getOption(gid) leaked read-only key %q=%q after rejected mutations", k, v)
		}
	}
}

func TestAriaNgHighValue_UploadLimitsScopeAndLiveBTThrottling(t *testing.T) {
	defer goleak.VerifyNone(t)

	tracker := newBTLoopbackTracker(t)
	defer tracker.close()

	seederEnv := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer seederEnv.close()

	assertUploadLimitScopeContract(t, seederEnv)

	const initPrefix = "-IN0100-"
	payload := makeDeterministicPayload(0x81, 384<<10)
	built := prepareAndSeedTorrentOnEnv(t, seederEnv, tracker, "hv-ul-public", payload, false, initPrefix)
	gid := built.gid

	t.Run("global_upload_limit_16K_below_burst_floor", func(t *testing.T) {
		if ok := callRPC[string](seederEnv, "ul-glob-set", "aria2.changeGlobalOption", map[string]any{
			"max-overall-upload-limit": "16K",
		}); ok != "OK" {
			t.Fatalf("changeGlobalOption(16K) = %q, want OK", ok)
		}
		assertLeecherThrottledThenUnthrottled(t, built.torrent, payload, func() {
			if ok := callRPC[string](seederEnv, "ul-glob-unlim", "aria2.changeGlobalOption", map[string]any{
				"max-overall-upload-limit": "0",
			}); ok != "OK" {
				t.Fatalf("changeGlobalOption(0) = %q, want OK", ok)
			}
		})
	})

	t.Run("task_upload_limit_16K", func(t *testing.T) {
		if ok := callRPC[string](seederEnv, "ul-task-set", "aria2.changeOption", gid, map[string]any{
			"max-upload-limit": "16K",
		}); ok != "OK" {
			t.Fatalf("changeOption(max-upload-limit=16K) = %q, want OK", ok)
		}
		assertLeecherThrottledThenUnthrottled(t, built.torrent, payload, func() {
			if ok := callRPC[string](seederEnv, "ul-task-unlim", "aria2.changeOption", gid, map[string]any{
				"max-upload-limit": "0",
			}); ok != "OK" {
				t.Fatalf("changeOption(max-upload-limit=0) = %q, want OK", ok)
			}
		})
	})

	t.Run("private_bep27_torrent_global_upload_limit", func(t *testing.T) {
		privPayload := makeDeterministicPayload(0x82, 384<<10)
		privBuilt := prepareAndSeedTorrentOnEnv(t, seederEnv, tracker, "hv-ul-private", privPayload, true, initPrefix)
		if ok := callRPC[string](seederEnv, "ul-priv-glob", "aria2.changeGlobalOption", map[string]any{
			"max-overall-upload-limit": "16K",
		}); ok != "OK" {
			t.Fatalf("changeGlobalOption(private 16K) = %q, want OK", ok)
		}
		assertLeecherThrottledThenUnthrottled(t, privBuilt.torrent, privPayload, func() {
			if ok := callRPC[string](seederEnv, "ul-priv-unlim", "aria2.changeGlobalOption", map[string]any{
				"max-overall-upload-limit": "0",
			}); ok != "OK" {
				t.Fatalf("changeGlobalOption(private 0) = %q, want OK", ok)
			}
		})
	})
}

func assertUploadLimitScopeContract(t *testing.T, env *conformanceEnv) {
	t.Helper()
	sampleURL := env.fileSrv.url("/ul/scope.bin")

	if e := callAriaNgRPCExpect400(t, env, "ul-scope-add", "aria2.addUri", []string{sampleURL}, map[string]any{
		"max-overall-upload-limit": "64K",
	}); e.Code != aria2rpc.CodeAria2InvalidOption {
		t.Fatalf("addUri(max-overall-upload-limit) code = %d, want %d", e.Code, aria2rpc.CodeAria2InvalidOption)
	}

	gid := callRPC[string](env, "ul-scope-task", "aria2.addUri", []string{sampleURL}, map[string]any{
		"pause":            "true",
		"max-upload-limit": "64K",
	})
	if e := callAriaNgRPCExpect400(t, env, "ul-scope-chg", "aria2.changeOption", gid, map[string]any{
		"max-overall-upload-limit": "64K",
	}); e.Code != aria2rpc.CodeAria2InvalidOption {
		t.Fatalf("changeOption(max-overall-upload-limit) code = %d, want %d", e.Code, aria2rpc.CodeAria2InvalidOption)
	}

	if ok := callRPC[string](env, "ul-g-set", "aria2.changeGlobalOption", map[string]any{
		"max-overall-upload-limit": "256K",
		"max-upload-limit":         "128K",
	}); ok != "OK" {
		t.Fatalf("changeGlobalOption upload limits = %q, want OK", ok)
	}
	gopts := callRPC[map[string]string](env, "ul-g-get", "aria2.getGlobalOption")
	if gopts["max-overall-upload-limit"] != "262144" || gopts["max-upload-limit"] != "131072" {
		t.Fatalf("getGlobalOption upload limits mismatch: %+v", gopts)
	}
	topts := callRPC[map[string]string](env, "ul-t-get1", "aria2.getOption", gid)
	if topts["max-upload-limit"] != "65536" {
		t.Fatalf("getOption[max-upload-limit] = %q, want 65536", topts["max-upload-limit"])
	}
	if ok := callRPC[string](env, "ul-t-zero", "aria2.changeOption", gid, map[string]any{"max-upload-limit": "0"}); ok != "OK" {
		t.Fatalf("changeOption(max-upload-limit=0) = %q, want OK", ok)
	}
	toptsZero := callRPC[map[string]string](env, "ul-t-get2", "aria2.getOption", gid)
	if toptsZero["max-upload-limit"] != "0" {
		t.Fatalf("explicit task 0 must override global 128K; got %q", toptsZero["max-upload-limit"])
	}

	_ = callRPC[string](env, "ul-g-reset", "aria2.changeGlobalOption", map[string]any{
		"max-overall-upload-limit": "0",
		"max-upload-limit":         "0",
	})
	_ = callRPC[string](env, "ul-scope-rm", "aria2.forceRemove", gid)
	env.waitStatus(gid, "removed", testPollTimeout)
}

type seededEnvTorrent struct {
	gid     string
	torrent builtConformanceTorrent
}

func prepareAndSeedTorrentOnEnv(
	t *testing.T,
	seederEnv *conformanceEnv,
	tracker *btLoopbackTracker,
	name string,
	payload []byte,
	private bool,
	initPrefix string,
) seededEnvTorrent {
	t.Helper()
	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "init-"+name))
	if err != nil {
		t.Fatalf("ResolveLocalDir(init-%s): %v", name, err)
	}
	built := buildRichMultiFileTorrent(t, seederEnv.sfs, seedDir, richTorrentOptions{
		name:     name,
		pieceLen: 16384,
		announce: tracker.url(),
		private:  private,
		files:    []richBTFileSpec{{path: []string{"payload.bin"}, data: payload}},
	})
	stopInit := startLoopbackBTSeederWithPrefix(t, seederEnv.sfs, seedDir, built, tracker, initPrefix)
	initStopped := false
	defer func() {
		if !initStopped {
			stopInit()
		}
	}()
	b64Blob := base64.StdEncoding.EncodeToString(built.metaBlob)
	gid := callRPC[string](seederEnv, "seed-add-"+name, "aria2.addTorrent", b64Blob, []string{}, map[string]any{
		"seed-ratio": "100",
	})
	waitBTSeedingStatus(t, seederEnv, gid, int64(len(payload)))
	stopInit()
	initStopped = true
	tracker.removePeerPrefix(initPrefix)
	return seededEnvTorrent{gid: gid, torrent: built}
}

func assertLeecherThrottledThenUnthrottled(
	t *testing.T,
	built builtConformanceTorrent,
	payload []byte,
	unthrottle func(),
) {
	t.Helper()
	leecher := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer leecher.close()

	b64Blob := base64.StdEncoding.EncodeToString(built.metaBlob)
	leechGID := callRPC[string](leecher, "leech-add", "aria2.addTorrent", b64Blob, []string{}, map[string]any{
		"seed-ratio": "100",
	})
	leecher.waitCompletedAtLeast(leechGID, 16<<10, testPollTimeout)

	if err := sys.NewRealClock().Sleep(context.Background(), 600*time.Millisecond); err != nil {
		t.Fatalf("sleep: %v", err)
	}
	mid := callRPC[map[string]any](leecher, "leech-mid", "aria2.tellStatus", leechGID)
	midBytes, err := strconv.ParseInt(mid["completedLength"].(string), 10, 64)
	if err != nil {
		t.Fatalf("parse mid completedLength: %v", err)
	}
	if midBytes >= int64(len(payload)) || midBytes > 256<<10 {
		t.Fatalf("16 KiB/s upload cap did not throttle: leecher received %d / %d bytes", midBytes, len(payload))
	}

	unthrottle()
	waitBTSeedingStatus(t, leecher, leechGID, int64(len(payload)))
	if _, gotHash := leecher.readDownloadedFile(built.meta.Name + "/payload.bin"); gotHash != sha256Hex(payload) {
		t.Fatalf("leecher payload SHA-256 = %s, want %s", gotHash, sha256Hex(payload))
	}
}

func TestAriaNgHighValue_ChecksumsAndVerifiedLengthOnlyInVerifying(t *testing.T) {
	defer goleak.VerifyNone(t)

	assertExtendedChecksums(t)

	assertVerifiedLengthStateInvariants(t)
}

func assertExtendedChecksums(t *testing.T) {
	t.Helper()
	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	payload := makeDeterministicPayload(0x95, 96<<10)
	s224 := sha256.Sum224(payload)
	s384 := sha512.Sum384(payload)
	s512 := sha512.Sum512(payload)

	cases := []struct {
		algo   string
		digest string
	}{
		{algo: "sha-224", digest: hex.EncodeToString(s224[:])},
		{algo: "sha-384", digest: hex.EncodeToString(s384[:])},
		{algo: "sha-512", digest: hex.EncodeToString(s512[:])},
	}

	for _, tc := range cases {
		fileURL := env.fileSrv.addStatic("/cs/"+tc.algo+".bin", payload, "")
		okName := "ok-" + tc.algo + ".bin"
		okGID := callRPC[string](env, "cs-ok-"+tc.algo, "aria2.addUri", []string{fileURL}, map[string]any{
			"out":      okName,
			"checksum": tc.algo + "=" + tc.digest,
		})
		doneStatus := env.waitStatus(okGID, "complete", testPollTimeout)
		assertNoVerifiedFields(t, "complete/"+tc.algo, doneStatus)
		if _, gotHash := env.readDownloadedFile(okName); gotHash != sha256Hex(payload) {
			t.Fatalf("%s SHA-256 mismatch: got %s, want %s", okName, gotHash, sha256Hex(payload))
		}

		badDigest := flipFirstHexNibble(tc.digest)
		badGID := callRPC[string](env, "cs-bad-"+tc.algo, "aria2.addUri", []string{fileURL}, map[string]any{
			"out":      "bad-" + tc.algo + ".bin",
			"checksum": tc.algo + "=" + badDigest,
		})
		errStatus := env.waitStatus(badGID, "error", testPollTimeout)
		if errStatus["errorCode"] != "32" {
			t.Fatalf("%s wrong digest errorCode = %v, want \"32\"", tc.algo, errStatus["errorCode"])
		}
		assertNoVerifiedFields(t, "error/"+tc.algo, errStatus)
	}
}

func assertVerifiedLengthStateInvariants(t *testing.T) {
	t.Helper()
	baseFS := osfs.NewScopedFS()
	gfs := newGatedVerifyFS(baseFS, "verify-progress.bin.part", 256*1024)

	env := newConformanceEnv(t, envOptions{
		secret:                 testRPCSecret,
		maxConcurrentDownloads: 2,
		customFS:               gfs,
	})
	defer env.close()
	defer gfs.release()

	verPayload := makeDeterministicPayload(0x9a, 512<<10)
	verSum := sha512.Sum512(verPayload)
	verURL := env.fileSrv.addStatic("/cs/verify-progress.bin", verPayload, "")
	verGID := callRPC[string](env, "ver-add", "aria2.addUri", []string{verURL}, map[string]any{
		"out":      "verify-progress.bin",
		"checksum": "sha-512=" + hex.EncodeToString(verSum[:]),
	})
	gfs.waitGated(t, testPollTimeout)

	verRaw, verObj := waitVerifiedLengthAtLeast(t, env, verGID, 256*1024, testPollTimeout)
	auditAria2WireJSON(t, "state_verifying_tell_status", verRaw)
	if verObj["status"] != "active" {
		t.Fatalf("verifying task Aria2 status = %v, want \"active\"", verObj["status"])
	}
	if _, hasPending := verObj["verifyIntegrityPending"]; hasPending {
		t.Fatalf("verifying task unexpectedly emitted verifyIntegrityPending: %+v", verObj)
	}

	selErr := callAriaNgRPCExpect400(t, env, "ver-select-file-reject", "aria2.changeOption", verGID, map[string]any{
		"select-file": "1",
	})
	if selErr.Code != aria2rpc.CodeAria2IllegalState {
		t.Fatalf("changeOption(select-file) during StateVerifying code = %d, want %d (%+v)",
			selErr.Code, aria2rpc.CodeAria2IllegalState, selErr)
	}

	actURL, actGate := env.fileSrv.addGated("/cs/active-only.bin", makeDeterministicPayload(0x9b, 128<<10), 32<<10)
	defer actGate.release()
	actGID := callRPC[string](env, "ver-act", "aria2.addUri", []string{actURL}, map[string]any{
		"out":                       "active-only.bin",
		"split":                     "1",
		"max-connection-per-server": "1",
	})
	actGate.waitPrefix(t, testPollTimeout)
	actStatus := env.waitStatus(actGID, "active", testPollTimeout)
	assertNoVerifiedFields(t, "active-downloading", actStatus)

	waitGID := callRPC[string](env, "ver-wait", "aria2.addUri", []string{env.fileSrv.url("/cs/queued.bin")}, map[string]any{
		"out": "queued.bin",
	})
	waitStatus := env.waitStatus(waitGID, "waiting", testPollTimeout)
	assertNoVerifiedFields(t, "waiting", waitStatus)

	pausedGID := callRPC[string](env, "ver-paused", "aria2.addUri", []string{env.fileSrv.url("/cs/paused.bin")}, map[string]any{
		"out":   "paused.bin",
		"pause": "true",
	})
	assertNoVerifiedFields(t, "paused", callRPC[map[string]any](env, "ver-paused-st", "aria2.tellStatus", pausedGID))

	_ = callRPC[string](env, "ver-rm-wait", "aria2.forceRemove", waitGID)
	remStatus := env.waitStatus(waitGID, "removed", testPollTimeout)
	assertNoVerifiedFields(t, "removed", remStatus)

	gfs.release()
	doneStatus := env.waitStatus(verGID, "complete", testPollTimeout)
	assertNoVerifiedFields(t, "complete-after-verify", doneStatus)

	actGate.release()
	env.waitStatus(actGID, "complete", testPollTimeout)
}

func waitVerifiedLengthAtLeast(
	t *testing.T,
	env *conformanceEnv,
	gid string,
	minBytes int64,
	timeout time.Duration,
) ([]byte, map[string]any) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(testPollInterval)
	defer ticker.Stop()

	var lastRaw []byte
	for {
		code, _, raw := env.postJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      "poll-ver",
			"method":  "aria2.tellStatus",
			"params":  []any{env.tokenParam(), gid},
		})
		if code != http.StatusOK {
			t.Fatalf("tellStatus(verifying) HTTP %d: %s", code, string(raw))
		}
		lastRaw = raw
		var resp rpcEnvelope
		if err := jsonv2.Unmarshal(raw, &resp); err != nil || resp.Error != nil {
			t.Fatalf("tellStatus(verifying) decode err=%v rpcErr=%+v", err, resp.Error)
		}
		var obj map[string]any
		if err := jsonv2.Unmarshal(resp.Result, &obj); err != nil {
			t.Fatalf("unmarshal verifying status: %v", err)
		}
		if rawVL, ok := obj["verifiedLength"].(string); ok {
			if n, err := strconv.ParseInt(rawVL, 10, 64); err == nil && n >= minBytes {
				return raw, obj
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for verifiedLength >= %d; last=%s", minBytes, string(lastRaw))
		}
		<-ticker.C
	}
}

func assertNoVerifiedFields(t *testing.T, label string, status map[string]any) {
	t.Helper()
	for _, key := range []string{"verifiedLength", "verifyIntegrityPending"} {
		if v, present := status[key]; present {
			t.Errorf("%s: tellStatus must omit %q outside StateVerifying, got %v", label, key, v)
		}
	}
}

func flipFirstHexNibble(hexStr string) string {
	if hexStr == "" {
		return "0"
	}
	if hexStr[0] == '0' {
		return "1" + hexStr[1:]
	}
	return "0" + hexStr[1:]
}

type gatedVerifyFS struct {
	*osfs.ScopedFS
	targetSuffix string
	gateAt       int64

	mu          sync.Mutex
	hooked      bool
	gatedCh     chan struct{}
	releaseCh   chan struct{}
	releaseOnce sync.Once
}

func newGatedVerifyFS(base *osfs.ScopedFS, targetSuffix string, gateAt int64) *gatedVerifyFS {
	return &gatedVerifyFS{
		ScopedFS:     base,
		targetSuffix: targetSuffix,
		gateAt:       gateAt,
		gatedCh:      make(chan struct{}),
		releaseCh:    make(chan struct{}),
	}
}

func (g *gatedVerifyFS) release() {
	g.releaseOnce.Do(func() { close(g.releaseCh) })
}

func (g *gatedVerifyFS) waitGated(t *testing.T, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-g.gatedCh:
	case <-timer.C:
		t.Fatal("timed out waiting for checksum verifier to hit gated read threshold")
	}
}

func (g *gatedVerifyFS) WithRoot(dir pathalg.LocalDir, fn func(root ports.RootHandle) error) error {
	return fn(&gatedVerifyRootHandle{parent: g, dir: dir})
}

type gatedVerifyRootHandle struct {
	parent *gatedVerifyFS
	dir    pathalg.LocalDir
}

func (h *gatedVerifyRootHandle) Flavor() pathalg.LocalPathFlavor {
	return h.parent.LocalPathFlavor()
}

func (h *gatedVerifyRootHandle) Lstat(dest pathalg.LocalRootedDest) (ports.FileInfo, error) {
	var fi ports.FileInfo
	err := h.parent.ScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var lErr error
		fi, lErr = root.Lstat(dest)
		return lErr
	})
	return fi, err
}

func (h *gatedVerifyRootHandle) ReadFile(dest pathalg.LocalRootedDest) ([]byte, error) {
	var data []byte
	err := h.parent.ScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var rErr error
		data, rErr = root.ReadFile(dest)
		return rErr
	})
	return data, err
}

func (h *gatedVerifyRootHandle) OpenRead(dest pathalg.LocalRootedDest) (io.ReadCloser, error) {
	data, err := h.ReadFile(dest)
	if err != nil {
		return nil, err
	}
	shouldGate := false
	if strings.HasSuffix(dest.SlashPath(), h.parent.targetSuffix) {
		h.parent.mu.Lock()
		if !h.parent.hooked {
			h.parent.hooked = true
			shouldGate = true
		}
		h.parent.mu.Unlock()
	}
	if !shouldGate {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	return &gatedVerifyReadCloser{
		reader:    bytes.NewReader(data),
		gateAt:    h.parent.gateAt,
		gatedCh:   h.parent.gatedCh,
		releaseCh: h.parent.releaseCh,
	}, nil
}

func (h *gatedVerifyRootHandle) OpenWriteNew(dest pathalg.LocalRootedDest, perm fs.FileMode) (ports.SyncWriteCloser, error) {
	var swc ports.SyncWriteCloser
	err := h.parent.ScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		var oErr error
		swc, oErr = root.OpenWriteNew(dest, perm)
		return oErr
	})
	return swc, err
}

func (h *gatedVerifyRootHandle) MkdirAll(dest pathalg.LocalRootedDest, perm fs.FileMode) error {
	return h.parent.ScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.MkdirAll(dest, perm)
	})
}

func (h *gatedVerifyRootHandle) AtomicReplace(dest pathalg.LocalRootedDest, data []byte, perm fs.FileMode) error {
	return h.parent.ScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.AtomicReplace(dest, data, perm)
	})
}

func (h *gatedVerifyRootHandle) Rename(src, dst pathalg.LocalRootedDest) error {
	return h.parent.ScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.Rename(src, dst)
	})
}

func (h *gatedVerifyRootHandle) Remove(dest pathalg.LocalRootedDest) error {
	return h.parent.ScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.Remove(dest)
	})
}

func (h *gatedVerifyRootHandle) SyncDir(dest algebraic.Option[pathalg.LocalRootedDest]) error {
	return h.parent.ScopedFS.WithRoot(h.dir, func(root ports.RootHandle) error {
		return root.SyncDir(dest)
	})
}

type gatedVerifyReadCloser struct {
	reader    *bytes.Reader
	readBytes int64
	gateAt    int64
	gated     bool
	gatedCh   chan struct{}
	releaseCh chan struct{}
}

func (r *gatedVerifyReadCloser) Read(p []byte) (int, error) {
	if !r.gated && r.readBytes >= r.gateAt {
		r.gated = true
		close(r.gatedCh)
		<-r.releaseCh
	}
	n, err := r.reader.Read(p)
	r.readBytes += int64(n)
	return n, err
}

func (r *gatedVerifyReadCloser) Close() error { return nil }

func postRPCExpect200AndNoSecrets(
	t *testing.T,
	env *conformanceEnv,
	id, method string,
	params []any,
	forbiddenSecrets ...string,
) []byte {
	t.Helper()
	allParams := make([]any, 0, len(params)+1)
	if env.secret != "" && strings.HasPrefix(method, "aria2.") {
		allParams = append(allParams, env.tokenParam())
	}
	allParams = append(allParams, params...)
	code, _, raw := env.postJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  allParams,
	})
	if code != http.StatusOK {
		t.Fatalf("%s HTTP %d, want 200: %s", method, code, string(raw))
	}
	var resp rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &resp); err != nil || resp.Error != nil {
		t.Fatalf("%s envelope err=%v rpcErr=%+v (raw=%s)", method, err, resp.Error, string(raw))
	}
	rawText := string(raw)
	for _, sec := range forbiddenSecrets {
		if sec != "" && strings.Contains(rawText, sec) {
			t.Fatalf("%s leaked secret %q in full JSON response: %s", method, sec, rawText)
		}
	}
	return raw
}

func TestAriaNgHighValue_FullJSONMagnetAndPTTrackerRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	assertFullJSONMagnetRedaction(t, env)
	assertFullJSONPTMultiFileTorrentRedaction(t, env)
}

func assertFullJSONMagnetRedaction(t *testing.T, env *conformanceEnv) {
	t.Helper()
	const (
		userPw      = "mag-pw-secret-9001"
		passkey     = "mag-pk-secret-9002"
		torrentPass = "mag-tpass-secret-9003"
		authKey     = "mag-authkey-secret-9004"
		hexBefore   = "a1b2c3d4e5f60718293a4b5c6d7e8f90"
		hexAfter    = "1029384756abcdef1029384756abcdef"
		hexUDP      = "fedcba9876543210fedcba9876543210"
	)
	secrets := []string{userPw, passkey, torrentPass, authKey, hexBefore, hexAfter, hexUDP}
	trackers := []string{
		"http://ptuser:" + userPw + "@127.0.0.1:1/announce?passkey=" + passkey + "&torrent_pass=" + torrentPass + "&authkey=" + authKey,
		"https://pt1.example/" + hexBefore + "/announce",
		"https://pt2.example/announce/" + hexAfter,
		"udp://pt3.example:6969/" + hexUDP + "/announce",
	}
	var magBuilder strings.Builder
	magBuilder.WriteString("magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01&dn=pt-mag-pack")
	for _, tr := range trackers {
		magBuilder.WriteString("&tr=")
		magBuilder.WriteString(url.QueryEscape(tr))
	}

	gid := callRPC[string](env, "red-mag-add", "aria2.addUri", []string{magBuilder.String()}, map[string]any{"pause": "true"})
	statusRaw := postRPCExpect200AndNoSecrets(t, env, "red-mag-status", "aria2.tellStatus", []any{gid}, secrets...)
	filesRaw := postRPCExpect200AndNoSecrets(t, env, "red-mag-files", "aria2.getFiles", []any{gid}, secrets...)
	urisRaw := postRPCExpect200AndNoSecrets(t, env, "red-mag-uris", "aria2.getUris", []any{gid}, secrets...)

	if strings.Contains(string(filesRaw), "magnet:") {
		t.Fatalf("magnet getFiles must omit raw magnet: URIs: %s", string(filesRaw))
	}
	if !strings.Contains(string(urisRaw), "[REDACTED]") {
		t.Fatalf("magnet getUris must redact embedded tracker secrets: %s", string(urisRaw))
	}

	var resp rpcEnvelope
	if err := jsonv2.Unmarshal(statusRaw, &resp); err != nil {
		t.Fatalf("unmarshal magnet status envelope: %v", err)
	}
	var st struct {
		Files      []aria2rpc.FileDTO `json:"files"`
		BitTorrent struct {
			AnnounceList [][]string `json:"announceList"`
		} `json:"bittorrent"`
	}
	if err := jsonv2.Unmarshal(resp.Result, &st); err != nil {
		t.Fatalf("unmarshal magnet status result: %v", err)
	}
	if len(st.BitTorrent.AnnounceList) != len(trackers) {
		t.Fatalf("magnet announceList tiers = %d, want %d (%v)", len(st.BitTorrent.AnnounceList), len(trackers), st.BitTorrent.AnnounceList)
	}
	for i, tier := range st.BitTorrent.AnnounceList {
		if len(tier) != 1 || !strings.Contains(tier[0], "[REDACTED]") {
			t.Fatalf("magnet announceList[%d] = %v, want 1 redacted tracker", i, tier)
		}
	}
	for i, f := range st.Files {
		if len(f.URIs) != 0 {
			t.Fatalf("BT tellStatus.files[%d].uris = %+v, want empty (magnet omitted)", i, f.URIs)
		}
	}
}

func assertFullJSONPTMultiFileTorrentRedaction(t *testing.T, env *conformanceEnv) {
	t.Helper()
	const (
		hexBefore   = "0f1e2d3c4b5a69788796a5b4c3d2e1f0"
		hexAfter    = "aa11bb22cc33dd44ee55ff6600778899"
		hexUDP      = "99887766554433221100ffeeddccbbaa"
		torrentPass = "pt-torrent-pass-secret-77"
		authKey     = "pt-authkey-secret-88"
		pidSecret   = "pt-pid-secret-99"
		ukSecret    = "pt-uk-secret-101"
		userPw      = "pt-userinfo-pw-102"
		passkey     = "pt-query-passkey-103"
		commentTok  = "pt-comment-bearer-104"
		wsPw        = "pt-webseed-pw-105"
		wsTok       = "pt-webseed-tok-106"
	)
	secrets := []string{
		hexBefore, hexAfter, hexUDP, torrentPass, authKey, pidSecret, ukSecret,
		userPw, passkey, commentTok, wsPw, wsTok,
	}
	trBefore := "https://pt1.example/" + hexBefore + "/announce"
	trAfter := "https://pt2.example/announce/" + hexAfter
	trUDP := "udp://pt3.example:6969/" + hexUDP + "/announce"
	trQuery := "https://pt4.example/announce.php?torrent_pass=" + torrentPass + "&authkey=" + authKey + "&pid=" + pidSecret + "&uk=" + ukSecret
	trUser := "http://ptuser:" + userPw + "@127.0.0.1:1/announce?passkey=" + passkey
	webseed := "http://wsuser:" + wsPw + "@127.0.0.1:1/seed/pack?token=" + wsTok

	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "pt-red-seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(pt-red-seed): %v", err)
	}
	built := buildRichMultiFileTorrent(t, env.sfs, seedDir, richTorrentOptions{
		name:         "pt-redacted-pack",
		pieceLen:     16384,
		announce:     trBefore,
		announceList: [][]string{{trBefore}, {trAfter}, {trUDP}, {trQuery}, {trUser}},
		creationDate: 1735689600,
		comment:      "PT pack Authorization: Bearer " + commentTok,
		files: []richBTFileSpec{
			{path: []string{"dir", "a.bin"}, data: makeDeterministicPayload(0x11, 16<<10)},
			{path: []string{"dir", "b.bin"}, data: makeDeterministicPayload(0x12, 16<<10)},
		},
	})
	b64Blob := base64.StdEncoding.EncodeToString(built.metaBlob)
	gid := callRPC[string](env, "red-pt-add", "aria2.addTorrent", b64Blob, []string{webseed}, map[string]any{"pause": "true"})

	statusRaw := postRPCExpect200AndNoSecrets(t, env, "red-pt-status", "aria2.tellStatus", []any{gid}, secrets...)
	filesRaw := postRPCExpect200AndNoSecrets(t, env, "red-pt-files", "aria2.getFiles", []any{gid}, secrets...)
	urisRaw := postRPCExpect200AndNoSecrets(t, env, "red-pt-uris", "aria2.getUris", []any{gid}, secrets...)

	var resp rpcEnvelope
	if err := jsonv2.Unmarshal(statusRaw, &resp); err != nil {
		t.Fatalf("unmarshal pt status envelope: %v", err)
	}
	var st struct {
		BitTorrent struct {
			AnnounceList [][]string `json:"announceList"`
		} `json:"bittorrent"`
	}
	if err := jsonv2.Unmarshal(resp.Result, &st); err != nil {
		t.Fatalf("unmarshal pt status result: %v", err)
	}
	if len(st.BitTorrent.AnnounceList) != 5 {
		t.Fatalf("pt announceList tiers = %d, want 5 (%v)", len(st.BitTorrent.AnnounceList), st.BitTorrent.AnnounceList)
	}
	for i, tier := range st.BitTorrent.AnnounceList {
		if len(tier) != 1 || !strings.Contains(tier[0], "[REDACTED]") {
			t.Fatalf("pt announceList[%d] = %v, want 1 redacted tracker", i, tier)
		}
	}
	if !strings.Contains(string(filesRaw), "[REDACTED]") || !strings.Contains(string(urisRaw), "[REDACTED]") {
		t.Fatalf("non-magnet webseed must be retained redacted in getFiles & getUris; files=%s uris=%s", string(filesRaw), string(urisRaw))
	}
}

func TestAriaNgHighValue_InvalidUTF8TorrentAndMagnetResilience(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	waitBlob := buildInvalidUTF8CommentTorrentBlob(t, "utf8-wait-pack", []byte("legacy-\xff\xfe-comment-wait"), 0x21)
	stopBlob := buildInvalidUTF8CommentTorrentBlob(t, "utf8-stop-pack", []byte("legacy-\xff\xfe-comment-stop"), 0x22)

	torWaitGID := callRPC[string](env, "utf8-tor-wait", "aria2.addTorrent", base64.StdEncoding.EncodeToString(waitBlob), []string{}, map[string]any{"pause": "true"})
	torStopGID := callRPC[string](env, "utf8-tor-stop", "aria2.addTorrent", base64.StdEncoding.EncodeToString(stopBlob), []string{}, map[string]any{"pause": "true"})
	if got := callRPC[string](env, "utf8-tor-rm", "aria2.forceRemove", torStopGID); got != torStopGID {
		t.Fatalf("forceRemove = %q, want %q", got, torStopGID)
	}
	env.waitStatus(torStopGID, "removed", testPollTimeout)

	magBadTrURL := "magnet:?xt=urn:btih:2233445566778899aabbccddeeff001122334455&dn=bad-tr&tr=http%3A%2F%2Ft.example%2F%FF&tr=http%3A%2F%2Ft.example%2Fannounce"
	magRawFF := "magnet:?xt=urn:btih:33445566778899aabbccddeeff00112233445566&tr=%FF"
	magGID1 := callRPC[string](env, "utf8-mag-1", "aria2.addUri", []string{magBadTrURL}, map[string]any{"pause": "true"})
	magGID2 := callRPC[string](env, "utf8-mag-2", "aria2.addUri", []string{magRawFF}, map[string]any{"pause": "true"})

	allGIDs := []string{torWaitGID, torStopGID, magGID1, magGID2}
	assertListingEndpointsHTTP200(t, env, "live", allGIDs)

	stateDir := env.stateDir
	downloadDir := env.downloadDir
	env.close()

	reopened := newConformanceEnv(t, envOptions{
		secret:           testRPCSecret,
		reuseStateDir:    stateDir,
		reuseDownloadDir: downloadDir,
	})
	defer reopened.close()

	assertListingEndpointsHTTP200(t, reopened, "reopened", allGIDs)
}

func buildInvalidUTF8CommentTorrentBlob(t *testing.T, name string, rawComment []byte, seed byte) []byte {
	t.Helper()
	payload := makeDeterministicPayload(seed, 16<<10)
	rootDict := map[string]any{
		"announce": "http://127.0.0.1:1/announce",
		"comment":  rawComment,
		"info": map[string]any{
			"length":       int64(len(payload)),
			"name":         name + ".bin",
			"piece length": int64(16384),
			"pieces":       computeSHA1Pieces(payload, 16384),
		},
	}
	return mustEncodeBencode(t, rootDict)
}

func assertListingEndpointsHTTP200(t *testing.T, env *conformanceEnv, tag string, gids []string) {
	t.Helper()
	for i, gid := range gids {
		_ = postRPCExpect200AndNoSecrets(t, env, tag+"-status-"+strconv.Itoa(i), "aria2.tellStatus", []any{gid})
	}
	_ = postRPCExpect200AndNoSecrets(t, env, tag+"-active", "aria2.tellActive", nil)
	_ = postRPCExpect200AndNoSecrets(t, env, tag+"-waiting", "aria2.tellWaiting", []any{0, 50})
	_ = postRPCExpect200AndNoSecrets(t, env, tag+"-stopped", "aria2.tellStopped", []any{-1, 50})
}

func TestAriaNgHighValue_PausedSingleFileTorrentRenameOutAndUnpause(t *testing.T) {
	defer goleak.VerifyNone(t)

	tracker := newBTLoopbackTracker(t)
	defer tracker.close()

	env := newConformanceEnv(t, envOptions{secret: testRPCSecret})
	defer env.close()

	const (
		origName    = "orig-single.bin"
		renamedOut  = "renamed/custom-single.bin"
		seederPref  = "-RN0100-"
		pieceLength = int64(16384)
	)
	payload := makeDeterministicPayload(0x44, 64<<10)
	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "single-out-seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir(single-out-seed): %v", err)
	}
	built := buildSingleFileConformanceTorrent(t, env.sfs, seedDir, origName, pieceLength, tracker.url(), payload)

	stopSeeder := startLoopbackBTSeederWithPrefix(t, env.sfs, seedDir, built, tracker, seederPref)
	defer stopSeeder()

	b64Blob := base64.StdEncoding.EncodeToString(built.metaBlob)
	gid := callRPC[string](env, "sf-add", "aria2.addTorrent", b64Blob, []string{}, map[string]any{
		"pause":      "true",
		"seed-ratio": "100",
	})
	assertSingleFilePathSuffix(t, env, gid, "/"+origName)

	if ok := callRPC[string](env, "sf-rename", "aria2.changeOption", gid, map[string]any{"out": renamedOut}); ok != "OK" {
		t.Fatalf("changeOption(out=%q) = %q, want OK", renamedOut, ok)
	}
	assertSingleFilePathSuffix(t, env, gid, "/"+renamedOut)
	if gotOut := callRPC[map[string]string](env, "sf-getopt", "aria2.getOption", gid)["out"]; gotOut != renamedOut {
		t.Fatalf("getOption[out] = %q, want %q", gotOut, renamedOut)
	}

	if got := callRPC[string](env, "sf-unpause", "aria2.unpause", gid); got != gid {
		t.Fatalf("unpause = %q, want %q", got, gid)
	}
	waitBTSeedingStatus(t, env, gid, int64(len(payload)))

	assertSingleFilePathSuffix(t, env, gid, "/"+renamedOut)
	assertPerFileCompletedBytes(t, env, gid, []int64{int64(len(payload))}, []bool{true})
	if _, gotHash := env.readDownloadedFile(renamedOut); gotHash != sha256Hex(payload) {
		t.Fatalf("%s SHA-256 = %s, want %s", renamedOut, gotHash, sha256Hex(payload))
	}
	assertDownloadedFileAbsent(t, env, origName)
}

func buildSingleFileConformanceTorrent(
	t *testing.T,
	sfs *osfs.ScopedFS,
	seedDir pathalg.LocalDir,
	name string,
	pieceLen int64,
	trackerURL string,
	data []byte,
) builtConformanceTorrent {
	t.Helper()
	if err := sfs.EnsureRoot(seedDir, 0o755); err != nil {
		t.Fatalf("EnsureRoot(seedDir): %v", err)
	}
	dest, err := pathalg.LocalRootedDestFromComponentsFor(sfs.LocalPathFlavor(), name)
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor(%s): %v", name, err)
	}
	writeScopedFixtureFile(t, sfs, seedDir, dest, data)

	rootDict := map[string]any{
		"announce":      trackerURL,
		"announce-list": []any{[]any{trackerURL}},
		"info": map[string]any{
			"length":       int64(len(data)),
			"name":         name,
			"piece length": pieceLen,
			"pieces":       computeSHA1Pieces(data, int(pieceLen)),
		},
	}
	blob := mustEncodeBencode(t, rootDict)
	meta, err := task.ParseTorrentMeta(blob)
	if err != nil {
		t.Fatalf("ParseTorrentMeta(single): %v", err)
	}
	return builtConformanceTorrent{
		metaBlob: blob,
		meta:     meta,
		files: []task.TaskFile{{
			Index:    1,
			RelPath:  dest,
			Length:   int64(len(data)),
			Selected: true,
		}},
	}
}

func assertSingleFilePathSuffix(t *testing.T, env *conformanceEnv, gid, wantSuffix string) {
	t.Helper()
	files := callRPC[[]aria2rpc.FileDTO](env, "sf-getfiles", "aria2.getFiles", gid)
	if len(files) != 1 || !strings.HasSuffix(files[0].Path, wantSuffix) {
		t.Fatalf("getFiles = %+v, want 1 file ending with %q", files, wantSuffix)
	}
	var st struct {
		Files []aria2rpc.FileDTO `json:"files"`
	}
	raw := postRPCExpect200AndNoSecrets(t, env, "sf-status", "aria2.tellStatus", []any{gid})
	var resp rpcEnvelope
	if err := jsonv2.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal tellStatus envelope: %v", err)
	}
	if err := jsonv2.Unmarshal(resp.Result, &st); err != nil {
		t.Fatalf("unmarshal tellStatus files: %v", err)
	}
	if len(st.Files) != 1 || !strings.HasSuffix(st.Files[0].Path, wantSuffix) {
		t.Fatalf("tellStatus.files = %+v, want 1 file ending with %q", st.Files, wantSuffix)
	}
}

type memRuntimeOptionsStore struct {
	mu            sync.Mutex
	values        map[string]string
	locked        map[string]bool
	applyCalls    int
	rollbackCalls int
}

var _ aria2rpc.RuntimeOptionsStore = (*memRuntimeOptionsStore)(nil)

func newMemRuntimeOptionsStore(initial map[string]string, locked ...string) *memRuntimeOptionsStore {
	l := make(map[string]bool, len(locked))
	for _, k := range locked {
		l[k] = true
	}
	v := maps.Clone(initial)
	if v == nil {
		v = make(map[string]string)
	}
	return &memRuntimeOptionsStore{values: v, locked: l}
}

func (s *memRuntimeOptionsStore) GetRuntimeOptions() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.values)
}

func (s *memRuntimeOptionsStore) ValidateAndApplyRuntimeOptions(
	_ context.Context,
	patch aria2rpc.RuntimeOptionPatch,
	hasSecret bool,
) (func(context.Context), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.applyCalls++

	next := maps.Clone(s.values)
	for k, strVal := range patch.FormatMap() {
		if s.locked[k] {
			return nil, fmt.Errorf("%w: %s is locked by env or cli", engine.ErrInvalidOption, k)
		}
		if !hasSecret && isPrivilegedAria2RuntimeKey(k) {
			return nil, fmt.Errorf("%w: %s requires rpc secret", engine.ErrInvalidOption, k)
		}
		if strVal == "" && isOmitWhenEmptyAria2RuntimeKey(k) {
			delete(next, k)
		} else {
			next[k] = strVal
		}
	}
	prev := maps.Clone(s.values)
	s.values = next
	var once sync.Once
	return func(context.Context) {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.rollbackCalls++
			s.values = prev
		})
	}, nil
}

func (s *memRuntimeOptionsStore) counts() (apply, rollback int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.applyCalls, s.rollbackCalls
}

func isPrivilegedAria2RuntimeKey(k string) bool {
	return k == "log" || strings.HasPrefix(k, "on-download-") || k == "on-bt-download-complete"
}

func isOmitWhenEmptyAria2RuntimeKey(k string) bool {
	return k == "log" || k == "no-proxy" || k == "async-dns-server" ||
		strings.HasPrefix(k, "on-download-") || k == "on-bt-download-complete"
}

func all18Aria2RuntimeKeys() []string {
	keys := aria2rpc.RuntimeOptionKeys()
	return keys[:]
}

func TestAriaNgHighValue_RuntimeOptions18KeyContract(t *testing.T) {
	defer goleak.VerifyNone(t)

	ctx := context.Background()
	store := newMemRuntimeOptionsStore(map[string]string{
		"log-level":    "warn",
		"disk-cache":   "67108864",
		"disable-ipv6": "false",
	}, "no-proxy")

	env := newConformanceEnv(t, envOptions{
		secret:              testRPCSecret,
		disableBT:           true,
		runtimeOptionsStore: store,
	})
	defer env.close()

	assertConformance18KeyReadWriteAndSQLiteIsolation(t, ctx, env, store)
	assertConformanceRuntimeOptionsTaskRejectionAndTransports(t, ctx, env, store)
	assertConformanceRuntimeOptionsMixedBatchAndValidation(t, env, store)
	assertConformanceRuntimeOptionsStalePassthroughStripping(t, ctx)
	assertConformanceRuntimeOptionsS1AndNilStore(t)
}

func assertConformance18KeyReadWriteAndSQLiteIsolation(
	t *testing.T,
	ctx context.Context,
	env *conformanceEnv,
	store *memRuntimeOptionsStore,
) {
	t.Helper()
	if e := callRPCExpectError(env, "rt-lock", "aria2.changeGlobalOption", map[string]any{"no-proxy": "localhost"}); e.Code != aria2rpc.CodeAria2InvalidOption {
		t.Fatalf("locked no-proxy code = %d, want %d", e.Code, aria2rpc.CodeAria2InvalidOption)
	}
	store.mu.Lock()
	delete(store.locked, "no-proxy")
	store.mu.Unlock()

	patch18 := map[string]any{
		"log-level":               "notice",
		"log":                     "/tmp/kakera-conformance.log",
		"no-proxy":                " localhost , , 127.0.0.1 ",
		"disk-cache":              "64M",
		"async-dns-server":        " 1.1.1.1 , 8.8.8.8 ",
		"disable-ipv6":            "true",
		"listen-port":             "26881",
		"enable-dht":              "true",
		"enable-peer-exchange":    "true",
		"bt-enable-lpd":           "false",
		"peer-id-prefix":          "-KK0100-",
		"peer-agent":              "Kakera/0.1.0",
		"on-download-start":       " /bin/start.sh ",
		"on-download-pause":       "/bin/pause.sh",
		"on-download-stop":        "/bin/stop.sh",
		"on-download-complete":    "/bin/done.sh",
		"on-download-error":       "/bin/err.sh",
		"on-bt-download-complete": "/bin/bt.sh",
	}
	if ok := callRPC[string](env, "rt-all18", "aria2.changeGlobalOption", patch18); ok != "OK" {
		t.Fatalf("changeGlobalOption(all18) = %q, want OK", ok)
	}
	want := map[string]string{
		"log-level":               "info",
		"log":                     "/tmp/kakera-conformance.log",
		"no-proxy":                "localhost,127.0.0.1",
		"disk-cache":              "67108864",
		"async-dns-server":        "1.1.1.1,8.8.8.8",
		"disable-ipv6":            "true",
		"listen-port":             "26881",
		"enable-dht":              "true",
		"enable-peer-exchange":    "true",
		"bt-enable-lpd":           "false",
		"peer-id-prefix":          "-KK0100-",
		"peer-agent":              "Kakera/0.1.0",
		"on-download-start":       "/bin/start.sh",
		"on-download-pause":       "/bin/pause.sh",
		"on-download-stop":        "/bin/stop.sh",
		"on-download-complete":    "/bin/done.sh",
		"on-download-error":       "/bin/err.sh",
		"on-bt-download-complete": "/bin/bt.sh",
	}
	gopts := callRPC[map[string]string](env, "rt-get18", "aria2.getGlobalOption")
	for k, w := range want {
		if gopts[k] != w {
			t.Errorf("getGlobalOption[%q] = %q, want %q", k, gopts[k], w)
		}
	}
	if ok := callRPC[string](env, "rt-ipv6-off", "aria2.changeGlobalOption", map[string]any{"disable-ipv6": "false", "log": ""}); ok != "OK" {
		t.Fatalf("changeGlobalOption(disable-ipv6=false) = %q", ok)
	}
	gopts2 := callRPC[map[string]string](env, "rt-get18-2", "aria2.getGlobalOption")
	if gopts2["disable-ipv6"] != "false" {
		t.Fatalf("disable-ipv6 = %q, want false", gopts2["disable-ipv6"])
	}
	if v, ok := gopts2["log"]; ok {
		t.Fatalf("cleared log still present: %q", v)
	}

	gLayer, err := env.store.GetGlobalOptions(ctx)
	if err != nil {
		t.Fatalf("store.GetGlobalOptions: %v", err)
	}
	if !gLayer.IsEmpty() {
		t.Fatalf("global_options unexpectedly populated by runtime-only writes: %+v", gLayer)
	}
}

func assertConformanceRuntimeOptionsTaskRejectionAndTransports(
	t *testing.T,
	ctx context.Context,
	env *conformanceEnv,
	store *memRuntimeOptionsStore,
) {
	t.Helper()
	gid := callRPC[string](env, "rt-base-add", "aria2.addUri", []string{env.fileSrv.url("/rt/base.bin")}, map[string]any{"pause": "true"})
	seedDir, err := osfs.ResolveLocalDir(filepath.Join(t.TempDir(), "rt-seed"))
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	built := buildSingleFileConformanceTorrent(t, env.sfs, seedDir, "rt.bin", 16384, "http://127.0.0.1:1/announce", makeDeterministicPayload(0x11, 16384))
	torB64 := base64.StdEncoding.EncodeToString(built.metaBlob)
	applyBefore, _ := store.counts()

	for _, k := range all18Aria2RuntimeKeys() {
		if e := callRPCExpectError(env, "rt-au-"+k, "aria2.addUri", []string{env.fileSrv.url("/rt/x.bin")}, map[string]any{k: "v"}); e.Code != aria2rpc.CodeAria2InvalidOption {
			t.Errorf("addUri(%s) code = %d, want %d", k, e.Code, aria2rpc.CodeAria2InvalidOption)
		}
		if e := callRPCExpectError(env, "rt-at-"+k, "aria2.addTorrent", torB64, []string{}, map[string]any{k: "v"}); e.Code != aria2rpc.CodeAria2InvalidOption {
			t.Errorf("addTorrent(%s) code = %d, want %d", k, e.Code, aria2rpc.CodeAria2InvalidOption)
		}
		if e := callRPCExpectError(env, "rt-co-"+k, "aria2.changeOption", gid, map[string]any{k: "v"}); e.Code != aria2rpc.CodeAria2InvalidOption {
			t.Errorf("changeOption(%s) code = %d, want %d", k, e.Code, aria2rpc.CodeAria2InvalidOption)
		}
	}
	if applyAfter, _ := store.counts(); applyAfter != applyBefore {
		t.Fatalf("rejected task RPCs invoked store %d times", applyAfter-applyBefore)
	}

	mcCode, _, mcBody := env.postJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      "rt-mc",
		"method":  "system.multicall",
		"params": []any{
			env.tokenParam(),
			[]any{
				map[string]any{"methodName": "aria2.addUri", "params": []any{[]string{env.fileSrv.url("/rt/m.bin")}, map[string]any{"disk-cache": "16M"}}},
				map[string]any{"methodName": "aria2.changeGlobalOption", "params": []any{map[string]any{"disk-cache": "0"}}},
			},
		},
	})
	if mcCode != http.StatusOK {
		t.Fatalf("multicall HTTP status = %d, want 200 (body=%s)", mcCode, string(mcBody))
	}
	var mcEnv struct {
		Result []rpcErrObj `json:"result"`
	}
	if err := jsonv2.Unmarshal(mcBody, &mcEnv); err != nil || len(mcEnv.Result) != 2 ||
		mcEnv.Result[0].Code != aria2rpc.CodeAria2InvalidOption || mcEnv.Result[1].Code != aria2rpc.CodeAria2InvalidOption {
		t.Fatalf("multicall body = %s, want two inner code %d errors", string(mcBody), aria2rpc.CodeAria2InvalidOption)
	}

	batchCode, _, batchBody := env.postJSON([]any{
		map[string]any{"jsonrpc": "2.0", "id": "b1", "method": "aria2.changeGlobalOption", "params": []any{env.tokenParam(), map[string]any{"disk-cache": "0"}}},
		map[string]any{"jsonrpc": "2.0", "id": "b2", "method": "aria2.changeOption", "params": []any{env.tokenParam(), gid, map[string]any{"log-level": "debug"}}},
	})
	if batchCode != http.StatusOK {
		t.Fatalf("batch HTTP status = %d, want 200 (body=%s)", batchCode, string(batchBody))
	}
	var batchEnv []rpcEnvelope
	if err := jsonv2.Unmarshal(batchBody, &batchEnv); err != nil || len(batchEnv) != 2 ||
		batchEnv[0].Error == nil || batchEnv[0].Error.Code != aria2rpc.CodeAria2InvalidOption ||
		batchEnv[1].Error == nil || batchEnv[1].Error.Code != aria2rpc.CodeAria2InvalidOption {
		t.Fatalf("batch body = %s, want two inner code %d errors", string(batchBody), aria2rpc.CodeAria2InvalidOption)
	}

	ws := env.dialWS(ctx)
	defer ws.close()
	wsErr1 := callWSRPCExpectError(ctx, ws, "ws-1", "aria2.changeGlobalOption", env.tokenParam(), map[string]any{"disk-cache": "0"})
	wsErr2 := callWSRPCExpectError(ctx, ws, "ws-2", "aria2.addUri", env.tokenParam(), []string{env.fileSrv.url("/rt/w.bin")}, map[string]any{"log": "/tmp/x"})
	if wsErr1.Code != aria2rpc.CodeAria2InvalidOption || wsErr2.Code != aria2rpc.CodeAria2InvalidOption {
		t.Fatalf("ws error codes = (%d, %d), want (%d, %d)", wsErr1.Code, wsErr2.Code, aria2rpc.CodeAria2InvalidOption, aria2rpc.CodeAria2InvalidOption)
	}
}

func assertConformanceRuntimeOptionsMixedBatchAndValidation(
	t *testing.T,
	env *conformanceEnv,
	store *memRuntimeOptionsStore,
) {
	t.Helper()
	beforeSplit := callRPC[map[string]string](env, "rt-sp0", "aria2.getGlobalOption")["split"]
	beforeLog := callRPC[map[string]string](env, "rt-lg0", "aria2.getGlobalOption")["log-level"]
	applyBefore, rbBefore := store.counts()

	badCases := []map[string]any{
		{"split": "12", "log-level": "bad"},
		{"split": "bad", "log-level": "debug"},
		{"disk-cache": "0"},
		{"listen-port": "6881-6999"},
		{"peer-agent": ""},
		{"async-dns-server": "1.1.1.1,,8.8.8.8"},
	}
	for i, p := range badCases {
		if e := callRPCExpectError(env, "rt-bad-"+strconv.Itoa(i), "aria2.changeGlobalOption", p); e.Code != aria2rpc.CodeAria2InvalidOption {
			t.Errorf("bad case %v code = %d, want %d", p, e.Code, aria2rpc.CodeAria2InvalidOption)
		}
	}
	if applyAfter, rbAfter := store.counts(); applyAfter != applyBefore || rbAfter != rbBefore {
		t.Fatalf("invalid cases touched store: apply=%d->%d rb=%d->%d", applyBefore, applyAfter, rbBefore, rbAfter)
	}
	afterBad := callRPC[map[string]string](env, "rt-after-bad", "aria2.getGlobalOption")
	if afterBad["split"] != beforeSplit || afterBad["log-level"] != beforeLog {
		t.Fatalf("invalid cases mutated state: split=%q log-level=%q", afterBad["split"], afterBad["log-level"])
	}

	relErr := callRPCExpectError(env, "rt-rel-dir", "aria2.changeGlobalOption", map[string]any{
		"dir":       "relative/dir",
		"log-level": "debug",
	})
	if relErr.Code != aria2rpc.CodeAria2InvalidPath {
		t.Fatalf("relative dir mixed patch code = %d, want %d (%+v)", relErr.Code, aria2rpc.CodeAria2InvalidPath, relErr)
	}
	if _, rbAfter := store.counts(); rbAfter != rbBefore+1 {
		t.Fatalf("rollback count = %d, want %d", rbAfter, rbBefore+1)
	}
	if got := callRPC[map[string]string](env, "rt-after-rb", "aria2.getGlobalOption")["log-level"]; got != beforeLog {
		t.Fatalf("log-level after rollback = %q, want %q", got, beforeLog)
	}
}

func assertConformanceRuntimeOptionsStalePassthroughStripping(t *testing.T, ctx context.Context) {
	t.Helper()
	new10 := map[string]any{
		"log":                     "/stale/log",
		"disk-cache":              "1234",
		"async-dns-server":        "9.9.9.9",
		"disable-ipv6":            "true",
		"on-download-start":       "/stale/s.sh",
		"on-download-pause":       "/stale/p.sh",
		"on-download-stop":        "/stale/t.sh",
		"on-download-complete":    "/stale/c.sh",
		"on-download-error":       "/stale/e.sh",
		"on-bt-download-complete": "/stale/b.sh",
		"enable-mmap":             "true",
	}

	nilEnv := newConformanceEnv(t, envOptions{secret: testRPCSecret, disableBT: true})
	if ok := callRPC[string](nilEnv, "st-g", "aria2.changeGlobalOption", new10); ok != "OK" {
		nilEnv.close()
		t.Fatalf("seed global passthrough = %q", ok)
	}
	taskOpts := maps.Clone(new10)
	taskOpts["pause"] = "true"
	gid := callRPC[string](nilEnv, "st-t", "aria2.addUri", []string{nilEnv.fileSrv.url("/st/a.bin")}, taskOpts)
	for _, ro := range option.ReadOnlyRuntimeKeys() {
		err := nilEnv.store.SaveGlobalOptions(ctx, option.GlobalOptionLayer{
			LegacyPassthrough: map[string]string{ro: "stale"},
		}, time.Now())
		if err == nil {
			nilEnv.close()
			t.Fatalf("SaveGlobalOptions unexpectedly accepted read-only key %q", ro)
		}
	}
	stateDir, downloadDir := nilEnv.stateDir, nilEnv.downloadDir
	nilEnv.close()

	mounted := newConformanceEnv(t, envOptions{
		secret:              testRPCSecret,
		disableBT:           true,
		reuseStateDir:       stateDir,
		reuseDownloadDir:    downloadDir,
		runtimeOptionsStore: newMemRuntimeOptionsStore(nil),
	})
	defer mounted.close()

	gopts := callRPC[map[string]string](mounted, "st-getg", "aria2.getGlobalOption")
	topts := callRPC[map[string]string](mounted, "st-gett", "aria2.getOption", gid)
	for _, k := range all18Aria2RuntimeKeys() {
		if v, ok := gopts[k]; ok {
			t.Errorf("getGlobalOption leaked stale key %q=%q", k, v)
		}
		if v, ok := topts[k]; ok {
			t.Errorf("getOption leaked stale key %q=%q", k, v)
		}
	}
	if gopts["enable-mmap"] != "true" || topts["enable-mmap"] != "true" {
		t.Fatalf("legitimate passthrough enable-mmap lost: global=%q task=%q", gopts["enable-mmap"], topts["enable-mmap"])
	}

	roStale := map[string]string{"enable-mmap": "true"}
	for _, ro := range option.ReadOnlyRuntimeKeys() {
		roStale[ro] = "stale-" + ro
	}
	mappedGlobal := aria2rpc.MapGlobalOptionsSnapshotToAria2(engine.GlobalOptionsSnapshot{
		Defaults: option.EffectiveTaskOptions{LegacyPassthrough: roStale},
	})
	mappedTask := aria2rpc.MapEffectiveTaskOptionsToAria2(option.EffectiveTaskOptions{LegacyPassthrough: roStale})
	for _, ro := range option.ReadOnlyRuntimeKeys() {
		if v, ok := mappedGlobal[ro]; ok {
			t.Errorf("MapGlobalOptionsSnapshotToAria2 leaked %q=%q", ro, v)
		}
		if v, ok := mappedTask[ro]; ok {
			t.Errorf("MapEffectiveTaskOptionsToAria2 leaked %q=%q", ro, v)
		}
	}
}

func assertConformanceRuntimeOptionsS1AndNilStore(t *testing.T) {
	t.Helper()
	t.Run("unauthenticated_rejects_privileged_runtime_keys", func(t *testing.T) {
		store := newMemRuntimeOptionsStore(nil)
		noSecEnv := newConformanceEnv(t, envOptions{disableBT: true, runtimeOptionsStore: store})
		defer noSecEnv.close()

		for _, k := range all18Aria2RuntimeKeys() {
			if !isPrivilegedAria2RuntimeKey(k) {
				continue
			}
			if e := callRPCExpectError(noSecEnv, "s1-"+k, "aria2.changeGlobalOption", map[string]any{k: "/tmp/x"}); e.Code != aria2rpc.CodeAria2InvalidOption {
				t.Errorf("unauthed %s code = %d, want %d", k, e.Code, aria2rpc.CodeAria2InvalidOption)
			}
		}
		if ok := callRPC[string](noSecEnv, "s1-ok", "aria2.changeGlobalOption", map[string]any{"log-level": "debug"}); ok != "OK" {
			t.Fatalf("unauthed non-privileged log-level = %q, want OK", ok)
		}
	})

	t.Run("nil_store_retains_readonly_code28", func(t *testing.T) {
		nilEnv := newConformanceEnv(t, envOptions{
			disableBT:             true,
			readOnlyGlobalOptions: map[string]string{"log-level": "info"},
		})
		defer nilEnv.close()
		for _, ro := range option.ReadOnlyRuntimeKeys() {
			if e := callRPCExpectError(nilEnv, "nil-ro-"+ro, "aria2.changeGlobalOption", map[string]any{ro: "x"}); e.Code != aria2rpc.CodeAria2InvalidOption {
				t.Errorf("nil-store read-only %s code = %d, want %d", ro, e.Code, aria2rpc.CodeAria2InvalidOption)
			}
		}
	})
}
