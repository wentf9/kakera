package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	jsonv2 "encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
)

func buildValidSingleFileTorrent(name string, pieceLen int, content []byte) []byte {
	var pieces bytes.Buffer
	for off := 0; off < len(content); off += pieceLen {
		end := min(off+pieceLen, len(content))
		sum := sha1.Sum(content[off:end])
		pieces.Write(sum[:])
	}
	info := fmt.Sprintf("d6:lengthi%de4:name%d:%s12:piece lengthi%de6:pieces%d:%se",
		len(content), len(name), name, pieceLen, pieces.Len(), pieces.String())
	return []byte("d4:info" + info + "e")
}

func waitForAPITask(t *testing.T, client *http.Client, baseURL, secret, id string, timeout time.Duration, pred func(api.TaskDTO) bool) api.TaskDTO {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last api.TaskDTO
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, baseURL+"/kakera/api/v1/tasks/"+id, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		resp, err := client.Do(req)
		if err == nil {
			var dto api.TaskDTO
			decErr := jsonv2.UnmarshalRead(resp.Body, &dto)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && decErr == nil {
				last = dto
				if pred(dto) {
					return dto
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for task %s; last state=%q error_kind=%q dir=%q completed=%d/%d",
		id, last.State, last.ErrorKind, last.Dir, last.Progress.CompletedLength, last.Progress.TotalLength)
	return last
}

func seedIntraRootSymlinkDistractors(t *testing.T, scanRoot, fileName string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	for _, dir := range []string{"AAA", "plex"} {
		if err := os.MkdirAll(filepath.Join(scanRoot, dir), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	if err := os.Symlink(fileName, filepath.Join(scanRoot, "AAA", fileName)); err != nil {
		t.Fatalf("symlink loop: %v", err)
	}
	if err := os.Symlink(filepath.Join("..", "tvshows", "anime", fileName), filepath.Join(scanRoot, "plex", fileName)); err != nil {
		t.Fatalf("intra-root file symlink: %v", err)
	}
}

func TestOpenListBridgeAndRelocate_EndToEndMissingSeedingRecovery(t *testing.T) {
	verifyNoGoroutineLeaks(t)

	const secret = "openlist-e2e-sec"
	f := startEntryDaemon(t, fmt.Sprintf(`
server:
  listen_addr: 127.0.0.1
  listen_port: 0
  secret: %q
api:
  enabled: true
bt:
  enabled: true
  listen_port: 0
  enable_dht: false
  enable_pex: false
  enable_lpd: false
  enable_port_forwarding: false
download:
  seed_ratio: 2.0
  seed_time: unlimited
`, secret), nil, true)

	baseURL := "http://" + f.daemon.addr
	root := t.TempDir()
	tempPrefix := filepath.Join(root, "temp", "aria2")
	taskTempDir := filepath.Join(tempPrefix, "uuid-openlist-1")
	scanRoot := filepath.Join(root, "data")
	movedDir := filepath.Join(scanRoot, "tvshows", "anime")
	movedDir2 := filepath.Join(scanRoot, "archive")
	for _, d := range []string{taskTempDir, movedDir, movedDir2} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	const fileName = "episode01.mkv"
	payload := bytes.Repeat([]byte("KakeraOpenListSeedData0123456789"), 1024) // 32 KiB = 2 pieces
	torrentBytes := buildValidSingleFileTorrent(fileName, 16384, payload)
	if err := os.WriteFile(filepath.Join(taskTempDir, fileName+".part"), payload, 0o644); err != nil {
		t.Fatalf("write part file: %v", err)
	}

	addBody, err := jsonv2.Marshal(map[string]any{
		"torrent_base64": base64.StdEncoding.EncodeToString(torrentBytes),
		"options":        map[string]any{"dir": taskTempDir},
	})
	if err != nil {
		t.Fatalf("marshal add-torrent: %v", err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, baseURL+"/kakera/api/v1/tasks/torrent", bytes.NewReader(addBody))
	if err != nil {
		t.Fatalf("new add-torrent req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := f.client.Do(req)
	if err != nil {
		t.Fatalf("POST /tasks/torrent: %v", err)
	}
	var added api.TaskDTO
	decErr := jsonv2.UnmarshalRead(resp.Body, &added)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || decErr != nil {
		t.Fatalf("POST /tasks/torrent = %d decErr=%v", resp.StatusCode, decErr)
	}

	// 1. Wait until torrent finalizes and enters seeding at 100%.
	seeding := waitForAPITask(t, f.client, baseURL, secret, added.ID, 10*time.Second, func(d api.TaskDTO) bool {
		return d.State == "seeding" && d.Progress.CompletedLength == int64(len(payload))
	})
	if seeding.Progress.TotalLength != int64(len(payload)) {
		t.Fatalf("unexpected total length %d, want %d", seeding.Progress.TotalLength, len(payload))
	}

	// 2. Simulate OpenList moving the finalized file away and deleting the temp UUID dir.
	if err := os.Rename(filepath.Join(taskTempDir, fileName), filepath.Join(movedDir, fileName)); err != nil {
		t.Fatalf("simulate OpenList move: %v", err)
	}
	if err := os.Remove(taskTempDir); err != nil {
		t.Fatalf("remove temp dir: %v", err)
	}
	// Place an intra-root symlink copy and symlink loop under scanRoot to verify real openReadOnlyDirFS ignores them (no false ambiguity / ELOOP abort).
	seedIntraRootSymlinkDistractors(t, scanRoot, fileName)

	// 3. Kakera's seeding health check detects the missing file, transitions to error(not_found), and preserves 100% progress.
	errored := waitForAPITask(t, f.client, baseURL, secret, added.ID, 10*time.Second, func(d api.TaskDTO) bool {
		return d.State == "error"
	})
	if errored.ErrorKind != "not_found" {
		t.Fatalf("errored.ErrorKind = %q, want not_found (msg=%q)", errored.ErrorKind, errored.ErrorMessage)
	}
	if errored.Progress.CompletedLength != int64(len(payload)) {
		t.Fatalf("progress regressed on missing seeding file: completed=%d, want %d", errored.Progress.CompletedLength, len(payload))
	}

	// 4. Run `kakera openlist-bridge --once` via CLI; it discovers movedDir and repoints + resumes seeding.
	var stdout, stderr bytes.Buffer
	code := runProcessWithContext(context.Background(), []string{
		"openlist-bridge",
		"--api-url", baseURL,
		"--token", secret,
		"--temp-prefix", tempPrefix,
		"--scan-root", scanRoot,
		"--once",
		"--json",
	}, nil, &stdout, &stderr, staticEnv{}, nil)
	if code != exitCodeOK {
		t.Fatalf("openlist-bridge exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	var actions []cli.BridgeAction
	if err := jsonv2.Unmarshal(stdout.Bytes(), &actions); err != nil {
		t.Fatalf("unmarshal bridge actions: %v (out=%s)", err, stdout.String())
	}
	if len(actions) != 1 || actions[0].Action != "relocated" || actions[0].TaskID != added.ID || filepath.Clean(actions[0].ToDir) != filepath.Clean(movedDir) {
		t.Fatalf("unexpected bridge actions: %+v", actions)
	}

	// 5. Verify Kakera resumed seeding from movedDir with full 100% progress.
	resumed := waitForAPITask(t, f.client, baseURL, secret, added.ID, 10*time.Second, func(d api.TaskDTO) bool {
		return d.State == "seeding" && filepath.Clean(d.Dir) == filepath.Clean(movedDir)
	})
	if resumed.Progress.CompletedLength != int64(len(payload)) {
		t.Fatalf("resumed completed=%d, want %d", resumed.Progress.CompletedLength, len(payload))
	}

	// 6. Verify manual `kakera relocate --move-files` moves the seeding file to movedDir2 and keeps seeding.
	stdout.Reset()
	stderr.Reset()
	code = runProcessWithContext(context.Background(), []string{
		"relocate",
		"--api-url", baseURL,
		"--token", secret,
		"--dir", movedDir2,
		"--move-files",
		"--json",
		added.ID,
	}, nil, &stdout, &stderr, staticEnv{}, nil)
	if code != exitCodeOK {
		t.Fatalf("relocate exit=%d stderr=%s stdout=%s", code, stderr.String(), stdout.String())
	}
	waitForAPITask(t, f.client, baseURL, secret, added.ID, 10*time.Second, func(d api.TaskDTO) bool {
		return d.State == "seeding" && filepath.Clean(d.Dir) == filepath.Clean(movedDir2)
	})
	if _, err := os.Stat(filepath.Join(movedDir2, fileName)); err != nil {
		t.Fatalf("expected moved file in %s: %v", movedDir2, err)
	}
	if _, err := os.Stat(filepath.Join(movedDir, fileName)); !os.IsNotExist(err) {
		t.Fatalf("expected source file removed from %s, stat err=%v", movedDir, err)
	}
}
