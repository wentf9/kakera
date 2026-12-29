package cli

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"
)

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

func testOpenDirFS(dir string) (fs.FS, io.Closer, error) {
	fi, err := os.Stat(dir)
	if err != nil {
		return nil, nil, err
	}
	if !fi.IsDir() {
		return nil, nil, fs.ErrInvalid
	}
	return os.DirFS(dir), nopCloser{}, nil
}

func writeTestFile(t *testing.T, fullPath string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fullPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

type mockBridgeKakera struct {
	mu          sync.Mutex
	tasks       []TaskDTO
	omitInList  bool
	relocations map[string]MoveTaskLocationRequest
	locStatus   int
	onList      func(relocatedCount int)
}

func (m *mockBridgeKakera) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/tasks":
		m.handleList(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/kakera/api/v1/tasks/"):
		m.handleGet(w, strings.TrimPrefix(r.URL.Path, "/kakera/api/v1/tasks/"))
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/location"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/kakera/api/v1/tasks/"), "/location")
		m.handleLocation(w, r, id)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (m *mockBridgeKakera) handleList(w http.ResponseWriter, r *http.Request) {
	if m.onList != nil {
		m.onList(len(m.relocations))
	}
	wantState, wantProto := r.URL.Query().Get("state"), r.URL.Query().Get("protocol")
	var items []TaskDTO
	for _, tk := range m.tasks {
		if (wantState == "" || tk.State == wantState) && (wantProto == "" || tk.Protocol == wantProto) {
			if m.omitInList {
				tk.Files = nil
			}
			items = append(items, tk)
		}
	}
	_ = jsonv2.MarshalWrite(w, TaskListDTO{Total: len(items), Items: items})
}

func (m *mockBridgeKakera) handleGet(w http.ResponseWriter, id string) {
	for _, tk := range m.tasks {
		if tk.ID == id {
			_ = jsonv2.MarshalWrite(w, tk)
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

func (m *mockBridgeKakera) handleLocation(w http.ResponseWriter, r *http.Request, id string) {
	var req MoveTaskLocationRequest
	if err := jsonv2.UnmarshalRead(r.Body, &req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if m.locStatus != 0 && m.locStatus != http.StatusOK {
		w.WriteHeader(m.locStatus)
		_ = jsonv2.MarshalWrite(w, map[string]string{"code": "conflict", "message": "move rejected"})
		return
	}
	m.relocations[id] = req
	for i := range m.tasks {
		if m.tasks[i].ID == id {
			m.tasks[i].Dir = req.Dir
			m.tasks[i].State = "seeding"
			m.tasks[i].ErrorKind = ""
			_ = jsonv2.MarshalWrite(w, m.tasks[i])
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

func newMockBridgeKakeraServer(tasks []TaskDTO, omitInList bool) (*httptest.Server, *mockBridgeKakera) {
	state := &mockBridgeKakera{
		tasks:       tasks,
		omitInList:  omitInList,
		relocations: make(map[string]MoveTaskLocationRequest),
	}
	return httptest.NewServer(state), state
}

func runBridgeCLI(t *testing.T, ctx context.Context, srv *httptest.Server, lookupEnv func(string) (string, bool), args ...string) (string, string) {
	t.Helper()
	cmd, err := ParseArgs(args)
	if err != nil {
		t.Fatalf("ParseArgs(%v): %v", args, err)
	}
	var out, errOut bytes.Buffer
	if err := RunClientCommandWithOptions(ctx, cmd, ClientExecOptions{
		Stdout:     &out,
		Stderr:     &errOut,
		LookupEnv:  lookupEnv,
		HTTPClient: srv.Client(),
		OpenDirFS:  testOpenDirFS,
	}); err != nil {
		t.Fatalf("openlist-bridge run failed: %v (stderr=%q)", err, errOut.String())
	}
	return out.String(), errOut.String()
}

func TestOpenListBridge_ParseArgsAndUsage(t *testing.T) {
	defer goleak.VerifyNone(t)

	cmd, err := ParseArgs([]string{
		"openlist-bridge",
		"--temp-prefix", "/tmp/temp/aria2,/tmp/other",
		"--scan-root", "/data,/mnt/media",
		"--openlist-url", "http://127.0.0.1:5244/",
		"--openlist-token", "oltok",
		"--storage-map", "/unraid=/data,/unraid/hd=/mnt/hd",
		"--interval", "30s",
		"--max-depth", "4",
		"--once", "--dry-run",
	})
	if err != nil {
		t.Fatalf("ParseArgs(openlist-bridge): %v", err)
	}
	f := cmd.OpenListBridge
	if cmd.Kind != CommandOpenListBridge || len(f.TempPrefixes) != 2 || len(f.ScanRoots) != 2 ||
		f.OpenListURL != "http://127.0.0.1:5244" || f.OpenListToken != "oltok" ||
		f.Interval != 30*time.Second || f.MaxDepth != 4 || !f.Once || !f.DryRun {
		t.Fatalf("unexpected parsed flags: %+v", f)
	}
	if len(f.StorageMap) != 2 || f.StorageMap[0].VirtualPrefix != "/unraid/hd" {
		t.Fatalf("storage-map not sorted longest-prefix-first: %+v", f.StorageMap)
	}

	helpCmd, err := ParseArgs([]string{"openlist-bridge", "--help"})
	if err != nil || helpCmd.Kind != CommandHelp || helpCmd.HelpTopic != "openlist-bridge" {
		t.Fatalf("openlist-bridge --help = (%+v, %v)", helpCmd, err)
	}
	usage := helpCmd.Usage("kakera")
	for _, want := range []string{"--temp-prefix", "--scan-root", "--openlist-url", "--openlist-token", "--storage-map", "--interval", "--max-depth", "--once", "--dry-run"} {
		if !strings.Contains(usage, want) {
			t.Errorf("usage missing %q:\n%s", want, usage)
		}
	}

	const secretCanary = "SUPERSECRETOLTOKEN999"
	for _, tc := range []struct {
		args    []string
		wantErr error
	}{
		{args: []string{"openlist-bridge"}, wantErr: ErrInvalidArgs},
		{args: []string{"openlist-bridge", "--openlist-url", "http://127.0.0.1:5244"}, wantErr: ErrInvalidArgs},
		{args: []string{"openlist-bridge", "--storage-map", "/unraid=/data"}, wantErr: ErrInvalidArgs},
		{args: []string{"openlist-bridge", "--scan-root", "/data", "--openlist-url", "http://127.0.0.1:5244"}, wantErr: ErrInvalidArgs},
		{args: []string{"openlist-bridge", "--scan-root", "/data", "--storage-map", "/unraid=/data"}, wantErr: ErrInvalidArgs},
		{args: []string{"openlist-bridge", "--scan-root", "/data", "extra"}, wantErr: ErrInvalidArgs},
		{args: []string{"openlist-bridge", "--scan-root", "/data", "--temp-prefix", ""}, wantErr: ErrInvalidArgs},
		{args: []string{"openlist-bridge", "--scan-root", "/data", "--storage-map", "badentry"}, wantErr: ErrInvalidFlag},
		{args: []string{"openlist-bridge", "--scan-root", "/data", "--storage-map", "unraid=/data"}, wantErr: ErrInvalidFlag},
		{args: []string{"openlist-bridge", "--scan-root", "/data", "--storage-map", "/unraid=./data"}, wantErr: ErrInvalidFlag},
		{args: []string{"openlist-bridge", "--scan-root", "./data"}, wantErr: ErrInvalidFlag},
		{args: []string{"openlist-bridge", "--scan-root", "/data", "--temp-prefix", "./tmp"}, wantErr: ErrInvalidFlag},
		{args: []string{"openlist-bridge", "--storage-map", "/unraid=/data", "--openlist-url", "   "}, wantErr: ErrInvalidFlag},
		{args: []string{"openlist-bridge", "--storage-map", "/unraid=/data", "--openlist-url", "\n"}, wantErr: ErrInvalidFlag},
		{args: []string{"openlist-bridge", "--scan-root", "/data", "--openlist-url", "ftp://bad"}, wantErr: ErrInvalidFlag},
		{args: []string{"openlist-bridge", "--scan-root", "/data", "--openlist-token", secretCanary + "\nbad"}, wantErr: ErrInvalidFlag},
		{args: []string{"openlist-bridge", "--scan-root", "/data", "--interval", "1ms"}, wantErr: ErrInvalidFlag},
		{args: []string{"openlist-bridge", "--scan-root", "/data", "--max-depth", "-1"}, wantErr: ErrInvalidFlag},
	} {
		_, err := ParseArgs(tc.args)
		if !errors.Is(err, tc.wantErr) {
			t.Errorf("ParseArgs(%v) err = %v, want %v", tc.args, err, tc.wantErr)
		}
		if err != nil && strings.Contains(err.Error(), secretCanary) {
			t.Fatalf("ParseArgs leaked secret token in error: %q", err.Error())
		}
	}
}

func TestOpenListBridge_ScanRoot_UniqueMatchRepoints(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	tempPrefix := filepath.Join(root, "temp", "aria2")
	scanRoot := filepath.Join(root, "data")

	t1Dir, t1DestDir := filepath.Join(tempPrefix, "uuid-1"), filepath.Join(scanRoot, "Movies")
	writeTestFile(t, filepath.Join(t1DestDir, "movie.mkv"), "0123456789")

	t2Dir, t2DestDir := filepath.Join(tempPrefix, "uuid-2"), filepath.Join(scanRoot, "Music")
	writeTestFile(t, filepath.Join(t2DestDir, "Album", "01.flac"), "aaaa")
	writeTestFile(t, filepath.Join(t2DestDir, "Album", "02.flac"), "bbbbbb")

	t3Dir := filepath.Join(root, "other", "uuid-3")
	t4Dir := filepath.Join(tempPrefix, "uuid-4")

	const (
		id1 = "0000000000000001"
		id2 = "0000000000000002"
		id3 = "0000000000000003"
		id4 = "0000000000000004"
	)
	tasks := []TaskDTO{
		{
			ID: id1, Protocol: "bt", State: "seeding", Dir: t1Dir,
			Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(t1Dir, "movie.mkv"), Length: 10, Selected: true}},
		},
		{
			ID: id2, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t2Dir,
			Files: []TaskFileDTO{
				{Index: 0, Path: filepath.Join(t2Dir, "Album", "01.flac"), Length: 4, Selected: true},
				{Index: 1, Path: filepath.Join(t2Dir, "Album", "02.flac"), Length: 6, Selected: true},
				{Index: 2, Path: filepath.Join(t2Dir, "Album", "cover.jpg"), Length: 999, Selected: false},
			},
		},
		{
			ID: id3, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t3Dir,
			Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(t3Dir, "movie.mkv"), Length: 10, Selected: true}},
		},
		{
			ID: id4, Protocol: "bt", State: "error", ErrorKind: "disk_full", Dir: t4Dir,
			Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(t4Dir, "movie.mkv"), Length: 10, Selected: true}},
		},
	}

	srv, state := newMockBridgeKakeraServer(tasks, true)
	defer srv.Close()

	out, _ := runBridgeCLI(t, context.Background(), srv, nil,
		"openlist-bridge", "--api-url", srv.URL,
		"--temp-prefix", tempPrefix, "--scan-root", scanRoot,
		"--once", "--json",
	)
	want1 := MoveTaskLocationRequest{Dir: cleanSlash(t1DestDir), MoveFiles: false, AutoResume: true, Resume: true}
	want2 := MoveTaskLocationRequest{Dir: cleanSlash(t2DestDir), MoveFiles: false, AutoResume: true, Resume: true}
	if len(state.relocations) != 2 || state.relocations[id1] != want1 || state.relocations[id2] != want2 {
		t.Fatalf("unexpected relocations: %#v", state.relocations)
	}
	var actions []BridgeAction
	if err := jsonv2.Unmarshal([]byte(out), &actions); err != nil || len(actions) != 2 || actions[0].Action != "relocated" || actions[1].Action != "relocated" {
		t.Fatalf("unexpected json actions (%v): %s", err, out)
	}
}

func TestOpenListBridge_TempIntact_DoesNotRepoint(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	tempDir, scanRoot := filepath.Join(root, "temp", "aria2", "t1"), filepath.Join(root, "data")
	writeTestFile(t, filepath.Join(tempDir, "keep.mkv"), "12345")
	writeTestFile(t, filepath.Join(scanRoot, "Movies", "keep.mkv"), "12345")

	srv, state := newMockBridgeKakeraServer([]TaskDTO{{
		ID: "0000000000000010", Protocol: "bt", State: "seeding", Dir: tempDir,
		Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(tempDir, "keep.mkv"), Length: 5, Selected: true}},
	}}, false)
	defer srv.Close()

	runBridgeCLI(t, context.Background(), srv, nil,
		"openlist-bridge", "--api-url", srv.URL,
		"--temp-prefix", filepath.Join(root, "temp", "aria2"),
		"--scan-root", scanRoot, "--once",
	)
	if len(state.relocations) != 0 {
		t.Fatalf("relocated prematurely while temp intact: %#v", state.relocations)
	}
}

func TestOpenListBridge_SizeMismatch_DoesNotRepoint(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	tempDir, scanRoot := filepath.Join(root, "temp", "aria2", "t2"), filepath.Join(root, "data")
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(scanRoot, "Movies", "partial.mkv"), "1234")

	srv, state := newMockBridgeKakeraServer([]TaskDTO{{
		ID: "0000000000000011", Protocol: "bt", State: "seeding", Dir: tempDir,
		Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(tempDir, "partial.mkv"), Length: 10, Selected: true}},
	}}, false)
	defer srv.Close()

	runBridgeCLI(t, context.Background(), srv, nil,
		"openlist-bridge", "--api-url", srv.URL,
		"--temp-prefix", filepath.Join(root, "temp", "aria2"),
		"--scan-root", scanRoot, "--once",
	)
	if len(state.relocations) != 0 {
		t.Fatalf("relocated despite size mismatch: %#v", state.relocations)
	}
}

func TestOpenListBridge_AmbiguousAndMaxDepth_FailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	tempPrefix := filepath.Join(root, "temp", "aria2")
	scanRoot := filepath.Join(root, "data")
	tDupDir := filepath.Join(tempPrefix, "t3")
	tDeepDir := filepath.Join(tempPrefix, "t4")
	writeTestFile(t, filepath.Join(scanRoot, "DirA", "dup.mkv"), "abcdef")
	writeTestFile(t, filepath.Join(scanRoot, "DirB", "dup.mkv"), "abcdef")
	writeTestFile(t, filepath.Join(scanRoot, "L1", "L2", "deep.mkv"), "xyz")

	srv, state := newMockBridgeKakeraServer([]TaskDTO{
		{
			ID: "0000000000000012", Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: tDupDir,
			Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(tDupDir, "dup.mkv"), Length: 6, Selected: true}},
		},
		{
			ID: "0000000000000013", Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: tDeepDir,
			Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(tDeepDir, "deep.mkv"), Length: 3, Selected: true}},
		},
	}, false)
	defer srv.Close()

	out, errOut := runBridgeCLI(t, context.Background(), srv, nil,
		"openlist-bridge", "--api-url", srv.URL,
		"--temp-prefix", tempPrefix, "--scan-root", scanRoot,
		"--max-depth", "1", "--once", "--json",
	)
	if len(state.relocations) != 0 {
		t.Fatalf("expected 0 relocations for ambiguous/too-deep tasks, got %#v", state.relocations)
	}
	if !strings.Contains(errOut, "ambiguous") {
		t.Fatalf("expected ambiguity warning on stderr, got %q", errOut)
	}
	var actions []BridgeAction
	if err := jsonv2.Unmarshal([]byte(out), &actions); err != nil || len(actions) != 1 || actions[0].Action != "ambiguous" {
		t.Fatalf("expected single ambiguous action, got (%v) %s", err, out)
	}
}

func TestOpenListBridge_OpenListAPI_O1AndDryRunAndDaemon(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	tempPrefix := filepath.Join(root, "temp", "aria2")
	localData := filepath.Join(root, "data")

	t1Dir, t2Dir := filepath.Join(tempPrefix, "ol-1"), filepath.Join(tempPrefix, "ol-2")
	writeTestFile(t, filepath.Join(localData, "Movies", "film.mkv"), "12345678")
	writeTestFile(t, filepath.Join(localData, "Music", "Album", "track1.flac"), "1111")
	writeTestFile(t, filepath.Join(localData, "Music", "Album", "track2.flac"), "222222")

	var gotOLAuth string
	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/task/offline_download_transfer/done" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotOLAuth = r.Header.Get("Authorization")
		_ = jsonv2.MarshalWrite(w, map[string]any{
			"code": 200, "message": "success",
			"data": []map[string]any{
				{"name": "transfer /tmp/temp/aria2/ol-1/film.mkv to [/unraid/Movies]", "error": ""},
				{"name": "transfer /tmp/temp/aria2/ol-2/Album/track1.flac to [/unraid/Music/Album]", "error": ""},
				{"name": "transfer failed.mkv to [/unraid/Broken]", "error": "io error"},
			},
		})
	}))
	defer olSrv.Close()

	const (
		id1 = "0000000000000021"
		id2 = "0000000000000022"
	)
	tasks := []TaskDTO{
		{
			ID: id1, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t1Dir,
			Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(t1Dir, "film.mkv"), Length: 8, Selected: true}},
		},
		{
			ID: id2, Protocol: "bt", State: "seeding", Dir: t2Dir,
			Files: []TaskFileDTO{
				{Index: 0, Path: filepath.Join(t2Dir, "Album", "track1.flac"), Length: 4, Selected: true},
				{Index: 1, Path: filepath.Join(t2Dir, "Album", "track2.flac"), Length: 6, Selected: true},
			},
		},
	}

	kakeraSrv, state := newMockBridgeKakeraServer(tasks, false)
	defer kakeraSrv.Close()

	envLookup := func(k string) (string, bool) {
		if k == EnvOpenListToken {
			return "env-openlist-token", true
		}
		return "", false
	}

	// 1. Dry-run reports candidates without calling /location.
	dryOut, _ := runBridgeCLI(t, context.Background(), kakeraSrv, envLookup,
		"openlist-bridge", "--api-url", kakeraSrv.URL,
		"--temp-prefix", tempPrefix, "--openlist-url", olSrv.URL,
		"--storage-map", "/unraid="+localData, "--once", "--dry-run", "--color", "never",
	)
	if gotOLAuth != "env-openlist-token" {
		t.Fatalf("OpenList Authorization = %q, want env-openlist-token", gotOLAuth)
	}
	if len(state.relocations) != 0 {
		t.Fatalf("dry-run called /location: %#v", state.relocations)
	}
	if !strings.Contains(dryOut, "Dry-run "+id1) || !strings.Contains(dryOut, "Dry-run "+id2) {
		t.Fatalf("unexpected dry-run output: %q", dryOut)
	}

	// 2. Real O(1) repoint without --scan-root (daemon mode cancelled deterministically on next tick after pass completes).
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	state.mu.Lock()
	state.onList = func(relocatedCount int) {
		if relocatedCount >= 2 {
			cancel()
		}
	}
	state.mu.Unlock()
	liveOut, liveErr := runBridgeCLI(t, ctx, kakeraSrv, envLookup,
		"openlist-bridge", "--api-url", kakeraSrv.URL,
		"--temp-prefix", tempPrefix, "--openlist-url", olSrv.URL,
		"--storage-map", "/unraid="+localData, "--interval", "100ms", "--color", "never",
	)
	want1 := MoveTaskLocationRequest{Dir: cleanSlash(filepath.Join(localData, "Movies")), MoveFiles: false, AutoResume: true, Resume: true}
	want2 := MoveTaskLocationRequest{Dir: cleanSlash(localData) + "/Music", MoveFiles: false, AutoResume: true, Resume: true}
	if len(state.relocations) != 2 || state.relocations[id1] != want1 || state.relocations[id2] != want2 {
		t.Fatalf("unexpected O(1) relocations: %#v (want %+v, %+v)", state.relocations, want1, want2)
	}
	if !strings.Contains(liveOut, "Relocated "+id1) || !strings.Contains(liveOut, "Relocated "+id2) {
		t.Fatalf("unexpected daemon output: %q", liveOut)
	}
	if liveErr != "" {
		t.Fatalf("expected no stderr noise on clean cancel, got %q", liveErr)
	}
}

func TestOpenListBridge_TransferFormatVariantsAndFallback(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	tempPrefix := filepath.Join(root, "temp", "aria2")
	localData := filepath.Join(root, "data")

	t1Dir, t2Dir, t3Dir := filepath.Join(tempPrefix, "v1"), filepath.Join(tempPrefix, "v2"), filepath.Join(tempPrefix, "v3")
	writeTestFile(t, filepath.Join(localData, "Shows", "ep1.mkv"), "12345")
	writeTestFile(t, filepath.Join(localData, "Explicit", "doc.pdf"), "123456")
	writeTestFile(t, filepath.Join(localData, "Plain", "iso.img"), "1234567")

	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = jsonv2.MarshalWrite(w, map[string]any{
			"code": 200,
			"data": []map[string]any{
				{"name": "transfer /tmp/temp/aria2/v1/ep1.mkv to [/unraid](/Shows)"},
				{"name": "transfer doc", "destination": "/unraid/Explicit"},
				{"name": "transfer /tmp/temp/aria2/v3/iso.img to /unraid/Plain"},
			},
		})
	}))
	defer olSrv.Close()

	const (
		id1 = "0000000000000031"
		id2 = "0000000000000032"
		id3 = "0000000000000033"
	)
	kakeraSrv, state := newMockBridgeKakeraServer([]TaskDTO{
		{ID: id1, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t1Dir, Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(t1Dir, "ep1.mkv"), Length: 5, Selected: true}}},
		{ID: id2, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t2Dir, Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(t2Dir, "doc.pdf"), Length: 6, Selected: true}}},
		{ID: id3, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t3Dir, Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(t3Dir, "iso.img"), Length: 7, Selected: true}}},
	}, false)
	defer kakeraSrv.Close()

	runBridgeCLI(t, context.Background(), kakeraSrv, nil,
		"openlist-bridge", "--api-url", kakeraSrv.URL,
		"--temp-prefix", tempPrefix, "--openlist-url", olSrv.URL,
		"--storage-map", "/unraid="+localData, "--once", "--json",
	)
	if state.relocations[id1].Dir != cleanSlash(filepath.Join(localData, "Shows")) ||
		state.relocations[id2].Dir != cleanSlash(filepath.Join(localData, "Explicit")) ||
		state.relocations[id3].Dir != cleanSlash(filepath.Join(localData, "Plain")) {
		t.Fatalf("unexpected variant relocations: %#v", state.relocations)
	}

	badOL := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer badOL.Close()
	t4Dir := filepath.Join(tempPrefix, "v4")
	writeTestFile(t, filepath.Join(localData, "Fallback", "ok.bin"), "abcd")
	const id4 = "0000000000000034"
	fbSrv, fbState := newMockBridgeKakeraServer([]TaskDTO{
		{ID: id4, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t4Dir, Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(t4Dir, "ok.bin"), Length: 4, Selected: true}}},
	}, false)
	defer fbSrv.Close()

	_, fbErr := runBridgeCLI(t, context.Background(), fbSrv, nil,
		"openlist-bridge", "--api-url", fbSrv.URL,
		"--temp-prefix", tempPrefix, "--openlist-url", badOL.URL,
		"--storage-map", "/unraid="+localData, "--scan-root", localData, "--once",
	)
	if fbState.relocations[id4].Dir != cleanSlash(filepath.Join(localData, "Fallback")) {
		t.Fatalf("fallback did not relocate via scan-root: %#v (stderr=%q)", fbState.relocations, fbErr)
	}
}

func TestOpenListBridge_ParseTransferText_EdgeCasesAndConfinement(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name string
		text string
		want []string
	}{
		{
			name: "parentheses in destination path",
			text: "transfer /tmp/temp/aria2/v1/ep.mkv to [/unraid](/Movies/Dune (2024))",
			want: []string{"/unraid", "/unraid/Movies/Dune (2024)"},
		},
		{
			name: "to inside source filename with plain dest",
			text: "transfer /tmp/temp/aria2/v1/Back to the Future.mkv to /unraid/Plain",
			want: []string{"/unraid/Plain"},
		},
		{
			name: "to-bracket inside source filename with bracket dest",
			text: "transfer /tmp/temp/aria2/v1/Guide to [BD].mkv to [/unraid](/Movies)",
			want: []string{"/unraid", "/unraid/Movies"},
		},
		{
			name: "to-bracket inside source filename with plain dest",
			text: "transfer /tmp/temp/aria2/v1/Guide to [BD].mkv to /unraid/Plain",
			want: []string{"/unraid/Plain"},
		},
		{
			name: "to inside parenthesized destination",
			text: "transfer /tmp/temp/aria2/v1/ep.mkv to [/unraid](/Movies/Back to the Future)",
			want: []string{"/unraid", "/unraid/Movies/Back to the Future"},
		},
		{
			name: "dotdot traversal confined inside storage mount",
			text: "transfer /tmp/temp/aria2/v1/x.mkv to [/unraid](/../other)",
			want: []string{"/unraid", "/unraid/other"},
		},
		{
			name: "brackets inside mount path",
			text: "transfer /tmp/temp/aria2/v1/movie.mkv to [/unraid/Movies [4K]]",
			want: []string{"/unraid/Movies [4K]"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseTransferText(tc.text)
			if len(got) != len(tc.want) {
				t.Fatalf("parseTransferText(%q) = %v, want %v", tc.text, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("parseTransferText(%q)[%d] = %q, want %q", tc.text, i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestOpenListBridge_FileDestENOTDIRPermissionAndBoundarySafety(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	tempPrefix := filepath.Join(root, "temp", "aria2")
	localData := filepath.Join(root, "data")
	mediaRoot := filepath.Join(localData, "media")

	// 1. Regular file path returned directly as OpenList destination (cands[0] is file -> fs.ErrInvalid, cands[1] is parent dir).
	t1Dir := filepath.Join(tempPrefix, "f1")
	writeTestFile(t, filepath.Join(localData, "Movies", "film.mkv"), "12345678")

	// 2. Scan-root contains an unrelated regular file named "Album" (ENOTDIR on Album/01.flac) before real Music/Album.
	t2Dir := filepath.Join(tempPrefix, "f2")
	writeTestFile(t, filepath.Join(localData, "AAA", "Album"), "not-a-dir")
	writeTestFile(t, filepath.Join(localData, "Music", "Album", "01.flac"), "aaaa")
	writeTestFile(t, filepath.Join(localData, "Music", "Album", "02.flac"), "bbbbbb")

	// 3. Storage-map boundary: /media=<mediaRoot>, torrent "media/escape.mkv" exists at <localData>/media/escape.mkv,
	//    so stripping "/media" from <mediaRoot> yields <localData> (outside mediaRoot) and MUST NOT match.
	t3Dir := filepath.Join(tempPrefix, "f3")
	writeTestFile(t, filepath.Join(localData, "media", "escape.mkv"), "escape12")

	// 4. Prefix non-collision: dir under /temp/aria20 must not match /temp/aria2.
	t4Dir := filepath.Join(root, "temp", "aria20", "f4")
	writeTestFile(t, filepath.Join(localData, "Movies", "other.mkv"), "abcd")

	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = jsonv2.MarshalWrite(w, map[string]any{
			"code": 200,
			"data": []map[string]any{
				{"destination": "/unraid/Movies/film.mkv"},
				{"destination": "/unraid/PermDenied"},
				{"destination": "/media"},
				{"destination": "/unraid2/ShouldNotMap"},
			},
		})
	}))
	defer olSrv.Close()

	const (
		id1 = "0000000000000041"
		id2 = "0000000000000042"
		id3 = "0000000000000043"
		id4 = "0000000000000044"
	)
	kakeraSrv, state := newMockBridgeKakeraServer([]TaskDTO{
		{ID: id1, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t1Dir, Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(t1Dir, "film.mkv"), Length: 8, Selected: true}}},
		{ID: id2, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t2Dir, Files: []TaskFileDTO{
			{Index: 0, Path: filepath.Join(t2Dir, "Album", "01.flac"), Length: 4, Selected: true},
			{Index: 1, Path: filepath.Join(t2Dir, "Album", "02.flac"), Length: 6, Selected: true},
		}},
		{ID: id3, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t3Dir, Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(t3Dir, "media", "escape.mkv"), Length: 8, Selected: true}}},
		{ID: id4, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t4Dir, Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(t4Dir, "other.mkv"), Length: 4, Selected: true}}},
	}, false)
	defer kakeraSrv.Close()

	permDeniedDir := cleanSlash(filepath.Join(localData, "PermDenied"))
	customOpenDirFS := func(dir string) (fs.FS, io.Closer, error) {
		if cleanSlash(dir) == permDeniedDir {
			return nil, nil, fs.ErrPermission
		}
		return testOpenDirFS(dir)
	}

	cmd, err := ParseArgs([]string{
		"openlist-bridge", "--api-url", kakeraSrv.URL,
		"--temp-prefix", tempPrefix,
		"--openlist-url", olSrv.URL,
		"--storage-map", "/unraid=" + localData + ",/media=" + mediaRoot,
		"--scan-root", filepath.Join(localData, "AAA") + "," + filepath.Join(localData, "Music"),
		"--once", "--json",
	})
	if err != nil {
		t.Fatalf("ParseArgs: %v", err)
	}
	var out, errOut bytes.Buffer
	if err := RunClientCommandWithOptions(context.Background(), cmd, ClientExecOptions{
		Stdout:     &out,
		Stderr:     &errOut,
		HTTPClient: kakeraSrv.Client(),
		OpenDirFS:  customOpenDirFS,
	}); err != nil {
		t.Fatalf("RunClientCommandWithOptions: %v (stderr=%q)", err, errOut.String())
	}
	if state.relocations[id1].Dir != cleanSlash(filepath.Join(localData, "Movies")) {
		t.Fatalf("file-path OpenList dest did not relocate id1: %#v", state.relocations)
	}
	if state.relocations[id2].Dir != cleanSlash(filepath.Join(localData, "Music")) {
		t.Fatalf("ENOTDIR collision aborted scan for id2: %#v (stderr=%q)", state.relocations, errOut.String())
	}
	if _, escaped := state.relocations[id3]; escaped {
		t.Fatalf("id3 escaped storage-map localRoot: %#v", state.relocations[id3])
	}
	if _, collided := state.relocations[id4]; collided {
		t.Fatalf("id4 matched /temp/aria20 against /temp/aria2 prefix: %#v", state.relocations[id4])
	}
	if !strings.Contains(errOut.String(), "permission denied") {
		t.Fatalf("expected permission warning on stderr, got %q", errOut.String())
	}
}

func TestOpenListBridge_FailClosedOpenListCodeOnceErrorExitAndNilOrCanceledCtx(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	tempPrefix := filepath.Join(root, "temp", "aria2")
	localData := filepath.Join(root, "data")
	t1Dir := filepath.Join(tempPrefix, "e1")
	writeTestFile(t, filepath.Join(localData, "Movies", "ok.mkv"), "1234")
	const id1 = "0000000000000051"

	// 1. Missing "code" in OpenList JSON must fail closed (ErrAPIStatus) when --scan-root is unset.
	missingCodeOL := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"error":"proxy misroute"}`))
	}))
	defer missingCodeOL.Close()

	kakeraSrv, state := newMockBridgeKakeraServer([]TaskDTO{
		{ID: id1, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t1Dir, Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(t1Dir, "ok.mkv"), Length: 4, Selected: true}}},
	}, false)
	defer kakeraSrv.Close()

	cmdMissingCode, err := ParseArgs([]string{
		"openlist-bridge", "--api-url", kakeraSrv.URL,
		"--temp-prefix", tempPrefix, "--openlist-url", missingCodeOL.URL,
		"--storage-map", "/unraid=" + localData, "--once",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := RunClientCommandWithOptions(context.Background(), cmdMissingCode, ClientExecOptions{
		Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, HTTPClient: kakeraSrv.Client(), OpenDirFS: testOpenDirFS,
	}); !errors.Is(err, ErrAPIStatus) {
		t.Fatalf("missing code err = %v, want ErrAPIStatus", err)
	}

	// 2. --once returns non-nil error after rendering Action:"error" JSON when /location fails.
	state.mu.Lock()
	state.locStatus = http.StatusConflict
	state.mu.Unlock()
	cmdOnceErr, err := ParseArgs([]string{
		"openlist-bridge", "--api-url", kakeraSrv.URL,
		"--temp-prefix", tempPrefix, "--scan-root", localData, "--once", "--json",
	})
	if err != nil {
		t.Fatal(err)
	}
	var errJSONOut, errStderr bytes.Buffer
	onceErr := RunClientCommandWithOptions(context.Background(), cmdOnceErr, ClientExecOptions{
		Stdout: &errJSONOut, Stderr: &errStderr, HTTPClient: kakeraSrv.Client(), OpenDirFS: testOpenDirFS,
	})
	if onceErr == nil {
		t.Fatalf("expected non-nil error in --once mode when relocation fails (out=%s)", errJSONOut.String())
	}
	var actions []BridgeAction
	if decErr := jsonv2.Unmarshal(errJSONOut.Bytes(), &actions); decErr != nil || len(actions) != 1 || actions[0].Action != "error" {
		t.Fatalf("expected error action JSON before failure return (%v): %s", decErr, errJSONOut.String())
	}

	// 3. Nil ctx does not panic in --once mode, and canceled ctx stops scan immediately.
	state.mu.Lock()
	state.locStatus = http.StatusOK
	state.mu.Unlock()
	var nilOut bytes.Buffer
	var nilCtx context.Context
	if err := RunClientCommandWithOptions(nilCtx, cmdOnceErr, ClientExecOptions{
		Stdout: &nilOut, Stderr: &bytes.Buffer{}, HTTPClient: kakeraSrv.Client(), OpenDirFS: testOpenDirFS,
	}); err != nil {
		t.Fatalf("nil ctx run failed: %v", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := RunClientCommandWithOptions(canceledCtx, cmdOnceErr, ClientExecOptions{
		Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, HTTPClient: kakeraSrv.Client(), OpenDirFS: testOpenDirFS,
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}
}

type nonRegularFS struct{ name string }

func (f nonRegularFS) Open(name string) (fs.File, error) { return nil, fs.ErrInvalid }
func (f nonRegularFS) Stat(name string) (fs.FileInfo, error) {
	if name == f.name || name == "./"+f.name {
		return nonRegularFileInfo(f), nil
	}
	return nil, fs.ErrNotExist
}
func (f nonRegularFS) Lstat(name string) (fs.FileInfo, error) { return f.Stat(name) }

type statOnlyFS struct{ name string }

func (f statOnlyFS) Open(name string) (fs.File, error) { return nil, fs.ErrInvalid }
func (f statOnlyFS) Stat(name string) (fs.FileInfo, error) {
	if name == f.name {
		return nonRegularFileInfo(f), nil
	}
	return nil, fs.ErrNotExist
}

type nonRegularFileInfo struct{ name string }

func (fi nonRegularFileInfo) Name() string       { return fi.name }
func (fi nonRegularFileInfo) Size() int64        { return 0 }
func (fi nonRegularFileInfo) Mode() fs.FileMode  { return fs.ModeNamedPipe | 0o600 }
func (fi nonRegularFileInfo) ModTime() time.Time { return time.Time{} }
func (fi nonRegularFileInfo) IsDir() bool        { return false }
func (fi nonRegularFileInfo) Sys() any           { return nil }

func TestOpenListBridge_MatchesAllFiles_RejectsNonRegularAndHonorsContextCancel(t *testing.T) {
	defer goleak.VerifyNone(t)

	r := &bridgeRunner{errOut: io.Discard}
	selected := []TaskFileDTO{{Index: 0, Path: "empty.bin", Length: 0, Selected: true}}

	ok, err := r.matchesAllFiles(context.Background(), nonRegularFS{name: "empty.bin"}, ".", "/data", selected)
	if err != nil || ok {
		t.Fatalf("non-regular FIFO matched 0-byte torrent file: ok=%v err=%v", ok, err)
	}

	if _, err := r.matchesAllFiles(context.Background(), statOnlyFS{name: "empty.bin"}, ".", "/data", selected); !errors.Is(err, ErrInvalidAPIConfig) {
		t.Fatalf("stat-only FS without Lstat err = %v, want ErrInvalidAPIConfig", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.matchesAllFiles(canceledCtx, nonRegularFS{name: "empty.bin"}, ".", "/data", selected); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled matchesAllFiles err = %v, want context.Canceled", err)
	}
}

type symlinkBridgeFixtures struct {
	tempPrefix  string
	scanRoot    string
	symlinkRoot string
	taskDirs    [4]string
}

func mustSymlink(t *testing.T, oldname, newname string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(newname), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(oldname, newname); err != nil {
		t.Fatal(err)
	}
}

func setupSymlinkBridgeFixtures(t *testing.T) symlinkBridgeFixtures {
	t.Helper()
	root := t.TempDir()
	fx := symlinkBridgeFixtures{
		tempPrefix:  filepath.Join(root, "temp", "aria2"),
		scanRoot:    filepath.Join(root, "data"),
		symlinkRoot: filepath.Join(root, "symlink_root"),
	}
	fx.taskDirs = [4]string{
		filepath.Join(fx.tempPrefix, "sym-1"),
		filepath.Join(fx.tempPrefix, "sym-2"),
		filepath.Join(fx.tempPrefix, "sym-3"),
		filepath.Join(fx.tempPrefix, "sym-4"),
	}

	// 1. Real single-file copy + intra-root file symlink + intra-root symlink loop named firstTop.
	writeTestFile(t, filepath.Join(fx.scanRoot, "movies", "film.mkv"), "12345678")
	mustSymlink(t, "film.mkv", filepath.Join(fx.scanRoot, "AAA", "film.mkv"))
	mustSymlink(t, filepath.Join("..", "movies", "film.mkv"), filepath.Join(fx.scanRoot, "plex", "film.mkv"))

	// 2. Real multi-file album + intra-root directory symlink alongside it.
	writeTestFile(t, filepath.Join(fx.scanRoot, "music", "Album", "01.flac"), "aaaa")
	writeTestFile(t, filepath.Join(fx.scanRoot, "music", "Album", "02.flac"), "bbbbbb")
	mustSymlink(t, filepath.Join("..", "music", "Album"), filepath.Join(fx.scanRoot, "plex", "Album"))

	// 3. Symlinked candidate root pointing to a real directory (must be rejected).
	realOnlyDir := filepath.Join(root, "external_real")
	writeTestFile(t, filepath.Join(realOnlyDir, "isolated.mkv"), "abcdef")
	mustSymlink(t, realOnlyDir, fx.symlinkRoot)

	// 4. Temp file replaced by an intra-root symlink (still seeding state) must be treated as ready to relocate.
	writeTestFile(t, filepath.Join(fx.taskDirs[3], "target.bin"), "12345")
	mustSymlink(t, "target.bin", filepath.Join(fx.taskDirs[3], "linked.mkv"))
	writeTestFile(t, filepath.Join(fx.scanRoot, "shows", "linked.mkv"), "12345")

	return fx
}

func strictOpenDirFSForTest(dir string) (fs.FS, io.Closer, error) {
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, nil, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return nil, nil, fs.ErrInvalid
	}
	return os.DirFS(dir), nopCloser{}, nil
}

func TestOpenListBridge_SymlinksAndLoop_NoFollow(t *testing.T) {
	defer goleak.VerifyNone(t)
	if runtime.GOOS == "windows" {
		t.Skip("symlink fixture test requires POSIX")
	}

	fx := setupSymlinkBridgeFixtures(t)
	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = jsonv2.MarshalWrite(w, map[string]any{
			"code": 200,
			"data": []map[string]any{
				{"destination": "/unraid/AAA"},
				{"destination": "/unraid/plex"},
				{"destination": "/unraid/movies"},
				{"destination": "/unraid/music"},
				{"destination": "/symroot"},
			},
		})
	}))
	defer olSrv.Close()

	const (
		id1 = "0000000000000061"
		id2 = "0000000000000062"
		id3 = "0000000000000063"
		id4 = "0000000000000064"
	)
	kakeraSrv, state := newMockBridgeKakeraServer([]TaskDTO{
		{
			ID: id1, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: fx.taskDirs[0],
			Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(fx.taskDirs[0], "film.mkv"), Length: 8, Selected: true}},
		},
		{ID: id2, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: fx.taskDirs[1], Files: []TaskFileDTO{
			{Index: 0, Path: filepath.Join(fx.taskDirs[1], "Album", "01.flac"), Length: 4, Selected: true},
			{Index: 1, Path: filepath.Join(fx.taskDirs[1], "Album", "02.flac"), Length: 6, Selected: true},
		}},
		{
			ID: id3, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: fx.taskDirs[2],
			Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(fx.taskDirs[2], "isolated.mkv"), Length: 6, Selected: true}},
		},
		{
			ID: id4, Protocol: "bt", State: "seeding", Dir: fx.taskDirs[3],
			Files: []TaskFileDTO{{Index: 0, Path: filepath.Join(fx.taskDirs[3], "linked.mkv"), Length: 5, Selected: true}},
		},
	}, false)
	defer kakeraSrv.Close()

	// Verify both O(1) OpenList candidates and --scan-root walk ignore symlinks & loops.
	for _, tc := range []struct {
		name string
		args []string
	}{
		{
			name: "scan_root",
			args: []string{
				"openlist-bridge", "--api-url", kakeraSrv.URL,
				"--temp-prefix", fx.tempPrefix,
				"--scan-root", fx.scanRoot + "," + fx.symlinkRoot,
				"--once", "--json",
			},
		},
		{
			name: "openlist_o1",
			args: []string{
				"openlist-bridge", "--api-url", kakeraSrv.URL,
				"--temp-prefix", fx.tempPrefix,
				"--openlist-url", olSrv.URL,
				"--storage-map", "/unraid=" + fx.scanRoot + ",/symroot=" + fx.symlinkRoot,
				"--scan-root", fx.scanRoot,
				"--once", "--json",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state.mu.Lock()
			state.relocations = make(map[string]MoveTaskLocationRequest)
			state.tasks[0].Dir, state.tasks[0].State, state.tasks[0].ErrorKind = fx.taskDirs[0], "error", "not_found"
			state.tasks[1].Dir, state.tasks[1].State, state.tasks[1].ErrorKind = fx.taskDirs[1], "error", "not_found"
			state.tasks[2].Dir, state.tasks[2].State, state.tasks[2].ErrorKind = fx.taskDirs[2], "error", "not_found"
			state.tasks[3].Dir, state.tasks[3].State, state.tasks[3].ErrorKind = fx.taskDirs[3], "seeding", ""
			state.mu.Unlock()

			cmd, err := ParseArgs(tc.args)
			if err != nil {
				t.Fatalf("ParseArgs: %v", err)
			}
			var out, errOut bytes.Buffer
			if err := RunClientCommandWithOptions(context.Background(), cmd, ClientExecOptions{
				Stdout:     &out,
				Stderr:     &errOut,
				HTTPClient: kakeraSrv.Client(),
				OpenDirFS:  strictOpenDirFSForTest,
			}); err != nil {
				t.Fatalf("run failed: %v (stderr=%q)", err, errOut.String())
			}
			assertSymlinkRelocations(t, state.relocations, fx.scanRoot, id1, id2, id3, id4, errOut.String())
		})
	}
}

func assertSymlinkRelocations(t *testing.T, relocs map[string]MoveTaskLocationRequest, scanRoot, id1, id2, id3, id4, errOut string) {
	t.Helper()
	if got := relocs[id1].Dir; got != filepath.Join(scanRoot, "movies") {
		t.Fatalf("id1 relocated to %q, want %q (stderr=%q)", got, filepath.Join(scanRoot, "movies"), errOut)
	}
	if got := relocs[id2].Dir; got != filepath.Join(scanRoot, "music") {
		t.Fatalf("id2 relocated to %q, want %q (stderr=%q)", got, filepath.Join(scanRoot, "music"), errOut)
	}
	if _, ok := relocs[id3]; ok {
		t.Fatalf("id3 unexpectedly relocated to symlink root: %+v", relocs[id3])
	}
	if got := relocs[id4].Dir; got != filepath.Join(scanRoot, "shows") {
		t.Fatalf("id4 (symlinked temp leaf) relocated to %q, want %q", got, filepath.Join(scanRoot, "shows"))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestOpenListBridge_FetchOpenListDirs_RejectsRedirectsWithoutTokenLeak(t *testing.T) {
	defer goleak.VerifyNone(t)

	const olSecret = "OPENLIST_REDIRECT_SECRET_999"

	cases := []struct {
		name     string
		status   int
		location string
	}{
		{
			name:     "https_to_http_downgrade_same_host",
			status:   http.StatusFound,
			location: "http://openlist.example.com/stolen",
		},
		{
			name:     "subdomain_redirect",
			status:   http.StatusFound,
			location: "https://sub.openlist.example.com/stolen",
		},
		{
			name:     "cross_host_ssrf_redirect",
			status:   http.StatusTemporaryRedirect,
			location: "http://169.254.169.254/latest/meta-data/",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls int
			var leakedAuth string
			client, err := NewAPIClient(APIClientConfig{
				BaseURL: "http://127.0.0.1:6800",
				HTTPClient: &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						calls++
						if calls > 1 {
							leakedAuth = req.Header.Get("Authorization")
							return &http.Response{
								StatusCode: http.StatusOK,
								Header:     make(http.Header),
								Body:       io.NopCloser(strings.NewReader(`{"code":200,"data":[]}`)),
							}, nil
						}
						h := make(http.Header)
						h.Set("Location", tc.location)
						return &http.Response{
							StatusCode: tc.status,
							Header:     h,
							Body:       io.NopCloser(strings.NewReader("redirecting")),
						}, nil
					}),
				},
			})
			if err != nil {
				t.Fatalf("NewAPIClient: %v", err)
			}
			r := &bridgeRunner{
				client:  client,
				f:       OpenListBridgeFlags{OpenListURL: "https://openlist.example.com"},
				olToken: olSecret,
				errOut:  io.Discard,
			}
			_, err = r.fetchOpenListDirs(context.Background())
			if !errors.Is(err, ErrAPIStatus) {
				t.Fatalf("fetchOpenListDirs err = %v, want ErrAPIStatus", err)
			}
			if calls != 1 {
				t.Fatalf("redirect was followed: total HTTP calls = %d, want 1 (leakedAuth=%q)", calls, leakedAuth)
			}
			if leakedAuth != "" {
				t.Fatalf("OPENLIST_TOKEN leaked to redirect target: %q", leakedAuth)
			}
			if strings.Contains(err.Error(), olSecret) {
				t.Fatalf("error leaked OPENLIST_TOKEN: %q", err.Error())
			}
		})
	}

	// Real TLS -> HTTP downgrade end-to-end check with httptest servers.
	var sinkHits int
	var sinkAuth string
	httpSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sinkHits++
		sinkAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"code":200,"data":[]}`))
	}))
	defer httpSink.Close()

	tlsOL := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, httpSink.URL+"/stolen", http.StatusFound)
	}))
	defer tlsOL.Close()

	tlsClient, err := NewAPIClient(APIClientConfig{BaseURL: "http://127.0.0.1:6800", HTTPClient: tlsOL.Client()})
	if err != nil {
		t.Fatalf("NewAPIClient(tls): %v", err)
	}
	r := &bridgeRunner{
		client:  tlsClient,
		f:       OpenListBridgeFlags{OpenListURL: tlsOL.URL},
		olToken: olSecret,
		errOut:  io.Discard,
	}
	if _, err := r.fetchOpenListDirs(context.Background()); !errors.Is(err, ErrAPIStatus) {
		t.Fatalf("TLS->HTTP downgrade err = %v, want ErrAPIStatus", err)
	}
	if sinkHits != 0 || sinkAuth != "" {
		t.Fatalf("HTTP downgrade sink contacted: hits=%d auth=%q", sinkHits, sinkAuth)
	}
}

func TestOpenListBridge_FlavorAwarePaths_POSIXSpecialCharsAndWindows(t *testing.T) {
	defer goleak.VerifyNone(t)

	// 1. isAbsoluteSlashPath must require p[2] == '/' for drive-letter paths.
	if isAbsoluteSlashPath("S:01.mkv") {
		t.Fatalf("isAbsoluteSlashPath(%q) = true, want false", "S:01.mkv")
	}
	if isAbsoluteSlashPath("C:") {
		t.Fatalf("isAbsoluteSlashPath(%q) = true, want false", "C:")
	}
	if !isAbsoluteSlashPath("C:/data") || !isAbsoluteSlashPath("/data") {
		t.Fatalf("isAbsoluteSlashPath failed on valid absolute slash paths")
	}

	// 2. POSIX prefixes and filenames with '\', trailing spaces, and "S:01.mkv".
	cmd, err := ParseArgs([]string{
		"openlist-bridge",
		"--temp-prefix", `/tmp/a\b,/tmp/aria2 `,
		"--scan-root", `/data/x\y,/data/space `,
	})
	if err != nil {
		t.Fatalf("ParseArgs(POSIX backslash/trailing-space): %v", err)
	}
	if !withinPrefixes(`/tmp/a\b/u1`, cmd.OpenListBridge.TempPrefixes) {
		t.Fatalf("withinPrefixes failed for POSIX backslash prefix %v", cmd.OpenListBridge.TempPrefixes)
	}
	if !withinPrefixes(`/tmp/aria2 /u1 `, cmd.OpenListBridge.TempPrefixes) {
		t.Fatalf("withinPrefixes failed for POSIX trailing-space prefix %v", cmd.OpenListBridge.TempPrefixes)
	}

	posixFiles := extractSelectedFiles(TaskDTO{
		Dir: `/tmp/a\b/u1 `,
		Files: []TaskFileDTO{
			{Index: 0, Path: `/tmp/a\b/u1 /AC\DC.flac`, Length: 4, Selected: true},
			{Index: 1, Path: `/tmp/a\b/u1 /Album/01. Intro `, Length: 5, Selected: true},
			{Index: 2, Path: `S:01.mkv`, Length: 6, Selected: true},
			{Index: 3, Path: `AC\DC_rel.flac`, Length: 7, Selected: true},
		},
	})
	wantPOSIX := []string{`AC\DC.flac`, "Album/01. Intro ", "S:01.mkv", `AC\DC_rel.flac`}
	if len(posixFiles) != len(wantPOSIX) {
		t.Fatalf("extractSelectedFiles(POSIX) = %+v, want %v", posixFiles, wantPOSIX)
	}
	for i, want := range wantPOSIX {
		if posixFiles[i].Path != want {
			t.Fatalf("extractSelectedFiles(POSIX)[%d] = %q, want %q", i, posixFiles[i].Path, want)
		}
	}

	// 3. Windows flavor still maps '\' -> '/' and rejects drive-relative / POSIX-abs paths.
	winFiles := extractSelectedFiles(TaskDTO{
		Dir: `c:\temp\aria2\u1`,
		Files: []TaskFileDTO{
			{Index: 0, Path: `C:\temp\aria2\u1\Album\01.flac`, Length: 4, Selected: true},
			{Index: 1, Path: `Album\02.flac`, Length: 5, Selected: true},
		},
	})
	if len(winFiles) != 2 || winFiles[0].Path != "Album/01.flac" || winFiles[1].Path != "Album/02.flac" {
		t.Fatalf("extractSelectedFiles(Windows) = %+v", winFiles)
	}
	if badWin := extractSelectedFiles(TaskDTO{
		Dir:   `C:\temp\aria2\u1`,
		Files: []TaskFileDTO{{Index: 0, Path: `C:01.mkv`, Length: 4, Selected: true}},
	}); len(badWin) != 0 {
		t.Fatalf("extractSelectedFiles(Windows drive-relative) = %+v, want nil", badWin)
	}

	if runtime.GOOS == "windows" {
		return
	}

	// 4. End-to-end POSIX bridge run with '\', trailing space, and S:01.mkv files & dirs.
	root := t.TempDir()
	tempPrefix := filepath.Join(root, `temp\bs`)
	scanRoot := filepath.Join(root, `data\bs `)
	tIntactDir := filepath.Join(tempPrefix, "u-intact ")
	writeTestFile(t, filepath.Join(tIntactDir, `AC\DC.flac`), "1234")
	writeTestFile(t, filepath.Join(tIntactDir, "Album", "01. Intro "), "12345")
	writeTestFile(t, filepath.Join(tIntactDir, "S:01.mkv"), "123456")

	tMovedDir := filepath.Join(tempPrefix, "u-moved")
	destDir := filepath.Join(scanRoot, "Rock ", "Sub")
	writeTestFile(t, filepath.Join(destDir, `AC\DC.flac`), "1234")
	writeTestFile(t, filepath.Join(destDir, "Album", "01. Intro "), "12345")
	writeTestFile(t, filepath.Join(destDir, "S:01.mkv"), "123456")

	tLeafSpaceDir := filepath.Join(tempPrefix, "u-leaf-space")
	leafSpaceDest := filepath.Join(scanRoot, "LeafSpace ")
	writeTestFile(t, filepath.Join(leafSpaceDest, "02. Outro "), "99999")

	const (
		idIntact    = "0000000000000071"
		idMoved     = "0000000000000072"
		idLeafSpace = "0000000000000073"
	)
	srv, state := newMockBridgeKakeraServer([]TaskDTO{
		{
			ID: idIntact, Protocol: "bt", State: "seeding", Dir: tIntactDir,
			Files: []TaskFileDTO{
				{Index: 0, Path: filepath.Join(tIntactDir, `AC\DC.flac`), Length: 4, Selected: true},
				{Index: 1, Path: filepath.Join(tIntactDir, "Album", "01. Intro "), Length: 5, Selected: true},
				{Index: 2, Path: "S:01.mkv", Length: 6, Selected: true},
			},
		},
		{
			ID: idMoved, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: tMovedDir,
			Files: []TaskFileDTO{
				{Index: 0, Path: filepath.Join(tMovedDir, `AC\DC.flac`), Length: 4, Selected: true},
				{Index: 1, Path: filepath.Join(tMovedDir, "Album", "01. Intro "), Length: 5, Selected: true},
				{Index: 2, Path: "S:01.mkv", Length: 6, Selected: true},
			},
		},
		{
			ID: idLeafSpace, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: tLeafSpaceDir,
			Files: []TaskFileDTO{
				{Index: 0, Path: filepath.Join(tLeafSpaceDir, "02. Outro "), Length: 5, Selected: true},
			},
		},
	}, false)
	defer srv.Close()

	// Verify dry-run preserves exact leaf trailing space in scanned candidate dir without TrimSpace.
	dryOut, _ := runBridgeCLI(t, context.Background(), srv, nil,
		"openlist-bridge", "--api-url", srv.URL,
		"--temp-prefix", tempPrefix, "--scan-root", scanRoot,
		"--once", "--dry-run", "--json",
	)
	var dryActions []BridgeAction
	if err := jsonv2.Unmarshal([]byte(dryOut), &dryActions); err != nil {
		t.Fatalf("unmarshal dry actions: %v (%s)", err, dryOut)
	}
	foundLeafSpace := false
	for _, a := range dryActions {
		if a.TaskID == idLeafSpace && a.ToDir == leafSpaceDest {
			foundLeafSpace = true
		}
	}
	if !foundLeafSpace {
		t.Fatalf("dry-run did not preserve leaf trailing space %q in actions: %+v", leafSpaceDest, dryActions)
	}

	runBridgeCLI(t, context.Background(), srv, nil,
		"openlist-bridge", "--api-url", srv.URL,
		"--temp-prefix", tempPrefix, "--scan-root", scanRoot,
		"--once", "--json",
	)
	if _, movedIntact := state.relocations[idIntact]; movedIntact {
		t.Fatalf("intact POSIX backslash/trailing-space task was falsely relocated: %+v", state.relocations[idIntact])
	}
	if got := state.relocations[idMoved].Dir; got != destDir {
		t.Fatalf("moved POSIX backslash/trailing-space task relocated to %q, want %q", got, destDir)
	}
}

func TestOpenListBridge_RepeatableFlagsAndCSV(t *testing.T) {
	defer goleak.VerifyNone(t)

	// 1. Default --temp-prefix preserved when unset.
	defCmd, err := ParseArgs([]string{"openlist-bridge", "--scan-root", "/data"})
	if err != nil {
		t.Fatalf("ParseArgs(default temp-prefix): %v", err)
	}
	if len(defCmd.OpenListBridge.TempPrefixes) != 1 || defCmd.OpenListBridge.TempPrefixes[0] != DefaultOpenListTempPrefix {
		t.Fatalf("default TempPrefixes = %v, want [%s]", defCmd.OpenListBridge.TempPrefixes, DefaultOpenListTempPrefix)
	}

	// 2. Repeated flags accumulate instead of overwriting, and combine cleanly with CSV.
	cmd, err := ParseArgs([]string{
		"openlist-bridge",
		"--temp-prefix", "/tmp/a",
		"--temp-prefix", "/tmp/b,/tmp/c",
		"--scan-root", "/data1",
		"--scan-root", "/data2,/data3",
		"--openlist-url", "http://127.0.0.1:5244",
		"--storage-map", "/unraid=/data1",
		"--storage-map", "/unraid/hd=/data2,/media=/data3",
	})
	if err != nil {
		t.Fatalf("ParseArgs(repeated + CSV): %v", err)
	}
	f := cmd.OpenListBridge
	wantTemp := []string{"/tmp/a", "/tmp/b", "/tmp/c"}
	wantScan := []string{"/data1", "/data2", "/data3"}
	if len(f.TempPrefixes) != len(wantTemp) || f.TempPrefixes[0] != wantTemp[0] || f.TempPrefixes[1] != wantTemp[1] || f.TempPrefixes[2] != wantTemp[2] {
		t.Fatalf("TempPrefixes = %v, want %v", f.TempPrefixes, wantTemp)
	}
	if len(f.ScanRoots) != len(wantScan) || f.ScanRoots[0] != wantScan[0] || f.ScanRoots[1] != wantScan[1] || f.ScanRoots[2] != wantScan[2] {
		t.Fatalf("ScanRoots = %v, want %v", f.ScanRoots, wantScan)
	}
	if len(f.StorageMap) != 3 || f.StorageMap[0].VirtualPrefix != "/unraid/hd" {
		t.Fatalf("StorageMap = %+v, want 3 entries sorted longest-prefix-first", f.StorageMap)
	}

	// 3. Invalid or control-char values in repeated occurrences still fail closed.
	for _, args := range [][]string{
		{"openlist-bridge", "--scan-root", "/data1", "--scan-root", "./rel"},
		{"openlist-bridge", "--scan-root", "/data1", "--scan-root", "/data2\nbad"},
		{"openlist-bridge", "--scan-root", "/data1", "--temp-prefix", "/tmp/a", "--temp-prefix", "./rel"},
		{"openlist-bridge", "--openlist-url", "http://127.0.0.1:5244", "--storage-map", "/a=/data1", "--storage-map", "bad"},
	} {
		if _, err := ParseArgs(args); !errors.Is(err, ErrInvalidFlag) {
			t.Errorf("ParseArgs(%v) err = %v, want ErrInvalidFlag", args, err)
		}
	}
}

func TestOpenListBridge_O1MultiFileSubdirsLaterEntryInDone(t *testing.T) {
	defer goleak.VerifyNone(t)

	root := t.TempDir()
	tempPrefix := filepath.Join(root, "temp", "aria2")
	localData := filepath.Join(root, "data")

	// Task 1: multi-file torrent spanning Season1, Season2, Extras/Sub; OpenList /done only has Season2 dir.
	t1Dir := filepath.Join(tempPrefix, "multi-1")
	t1Dest := filepath.Join(localData, "TV")
	writeTestFile(t, filepath.Join(t1Dest, "Show", "Season1", "ep01.mkv"), "1111")
	writeTestFile(t, filepath.Join(t1Dest, "Show", "Season2", "ep02.mkv"), "22222")
	writeTestFile(t, filepath.Join(t1Dest, "Show", "Extras", "Sub", "behind.mkv"), "333333")

	// Task 2: multi-file torrent with root file as selected[0] and nested file as selected[1];
	// OpenList /done only has the nested file path (and an intermediate dir for dedup).
	t2Dir := filepath.Join(tempPrefix, "multi-2")
	t2Dest := filepath.Join(localData, "Docs")
	writeTestFile(t, filepath.Join(t2Dest, "readme.txt"), "hello")
	writeTestFile(t, filepath.Join(t2Dest, "Pack", "Sub", "manual.pdf"), "pdfdata")

	olSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = jsonv2.MarshalWrite(w, map[string]any{
			"code": 200,
			"data": []map[string]any{
				// Only a later file's subdirectory remains in /done (not Season1).
				{"name": "transfer /tmp/temp/aria2/multi-1/Show/Season2/ep02.mkv to [/unraid/TV/Show/Season2]"},
				// Duplicate candidate paths yielding the same base dir (must deduplicate, not become ambiguous).
				{"destination": "/unraid/Docs/Pack/Sub/manual.pdf"},
				{"destination": "/unraid/Docs/Pack"},
			},
		})
	}))
	defer olSrv.Close()

	const (
		id1 = "0000000000000081"
		id2 = "0000000000000082"
	)
	kakeraSrv, state := newMockBridgeKakeraServer([]TaskDTO{
		{
			ID: id1, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t1Dir,
			Files: []TaskFileDTO{
				{Index: 0, Path: filepath.Join(t1Dir, "Show", "Season1", "ep01.mkv"), Length: 4, Selected: true},
				{Index: 1, Path: filepath.Join(t1Dir, "Show", "Season2", "ep02.mkv"), Length: 5, Selected: true},
				{Index: 2, Path: filepath.Join(t1Dir, "Show", "Extras", "Sub", "behind.mkv"), Length: 6, Selected: true},
			},
		},
		{
			ID: id2, Protocol: "bt", State: "error", ErrorKind: "not_found", Dir: t2Dir,
			Files: []TaskFileDTO{
				{Index: 0, Path: filepath.Join(t2Dir, "readme.txt"), Length: 5, Selected: true},
				{Index: 1, Path: filepath.Join(t2Dir, "Pack", "Sub", "manual.pdf"), Length: 7, Selected: true},
			},
		},
	}, false)
	defer kakeraSrv.Close()

	// No --scan-root: resolution MUST succeed purely via O(1) suffix stripping across all selected files.
	runBridgeCLI(t, context.Background(), kakeraSrv, nil,
		"openlist-bridge", "--api-url", kakeraSrv.URL,
		"--temp-prefix", tempPrefix,
		"--openlist-url", olSrv.URL,
		"--storage-map", "/unraid="+localData,
		"--once", "--json",
	)
	if got := state.relocations[id1].Dir; got != cleanSlash(t1Dest) {
		t.Fatalf("id1 O(1) multi-file subdir relocation = %q, want %q", got, cleanSlash(t1Dest))
	}
	if got := state.relocations[id2].Dir; got != cleanSlash(t2Dest) {
		t.Fatalf("id2 O(1) root+subdir relocation = %q, want %q", got, cleanSlash(t2Dest))
	}
}

func TestOpenListBridge_DecodeOpenListDirs_CodeAndNonArrayData(t *testing.T) {
	defer goleak.VerifyNone(t)

	const olSecret = "OL_DECODE_SECRET_456"
	r := &bridgeRunner{
		f:       OpenListBridgeFlags{StorageMap: []StorageMapping{{VirtualPrefix: "/unraid", LocalDir: "/data"}}},
		olToken: olSecret,
		errOut:  io.Discard,
	}

	// Non-200 error responses with non-array data (null, "", {}) and code 0 must return ErrAPIStatus (not ErrAPIRequest).
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "error_401_null_data", body: `{"code":401,"message":"unauthorized","data":null}`},
		{name: "error_401_string_data", body: `{"code":401,"message":"unauthorized","data":""}`},
		{name: "error_500_object_data", body: `{"code":500,"message":"internal","data":{"detail":"err"}}`},
		{name: "code_zero_rejected", body: `{"code":0,"data":[]}`},
		{name: "missing_code_rejected", body: `{"data":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := r.decodeOpenListDirs([]byte(tc.body))
			if !errors.Is(err, ErrAPIStatus) {
				t.Fatalf("decodeOpenListDirs(%s) err = %v, want ErrAPIStatus", tc.body, err)
			}
		})
	}

	// Code 200 with null or omitted data returns empty dirs without error.
	for _, body := range []string{`{"code":200,"data":null}`, `{"code":200}`} {
		dirs, err := r.decodeOpenListDirs([]byte(body))
		if err != nil || len(dirs) != 0 {
			t.Fatalf("decodeOpenListDirs(%s) = (%v, %v), want (empty, nil)", body, dirs, err)
		}
	}

	// Code 200 with non-array data returns ErrAPIRequest and redacts token.
	for _, body := range []string{
		`{"code":200,"data":"unexpected ` + olSecret + `"}`,
		`{"code":200,"data":{"nested":1}}`,
	} {
		_, err := r.decodeOpenListDirs([]byte(body))
		if !errors.Is(err, ErrAPIRequest) {
			t.Fatalf("decodeOpenListDirs(%s) err = %v, want ErrAPIRequest", body, err)
		}
		if strings.Contains(err.Error(), olSecret) {
			t.Fatalf("decodeOpenListDirs leaked token: %q", err.Error())
		}
	}
}

type mockCaseInsensitiveDirEntry struct {
	name  string
	isDir bool
	size  int64
}

func (e mockCaseInsensitiveDirEntry) Name() string               { return e.name }
func (e mockCaseInsensitiveDirEntry) IsDir() bool                { return e.isDir }
func (e mockCaseInsensitiveDirEntry) Type() fs.FileMode          { return e.Mode().Type() }
func (e mockCaseInsensitiveDirEntry) Info() (fs.FileInfo, error) { return e, nil }
func (e mockCaseInsensitiveDirEntry) Size() int64                { return e.size }
func (e mockCaseInsensitiveDirEntry) ModTime() time.Time         { return time.Time{} }
func (e mockCaseInsensitiveDirEntry) Sys() any                   { return nil }
func (e mockCaseInsensitiveDirEntry) Mode() fs.FileMode {
	if e.isDir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}

// mockWinFS simulates a Windows case-insensitive filesystem rooted at a directory.
type mockWinFS struct {
	files map[string]int64 // relative slash paths (original casing) -> byte length
}

func (m mockWinFS) Open(string) (fs.File, error) { return nil, fs.ErrInvalid }

func (m mockWinFS) Lstat(name string) (fs.FileInfo, error) {
	want := strings.ToLower(strings.TrimPrefix(name, "./"))
	for p, sz := range m.files {
		lp := strings.ToLower(p)
		if lp == want {
			return mockCaseInsensitiveDirEntry{name: filepath.Base(p), isDir: false, size: sz}, nil
		}
		if strings.HasPrefix(lp, want+"/") {
			return mockCaseInsensitiveDirEntry{name: filepath.Base(want), isDir: true}, nil
		}
	}
	return nil, fs.ErrNotExist
}

func (m mockWinFS) ReadDir(name string) ([]fs.DirEntry, error) {
	prefix := ""
	if name != "." && name != "" {
		prefix = strings.ToLower(strings.TrimPrefix(name, "./")) + "/"
	}
	seen := make(map[string]mockCaseInsensitiveDirEntry)
	for p, sz := range m.files {
		lp := strings.ToLower(p)
		if prefix != "" && !strings.HasPrefix(lp, prefix) {
			continue
		}
		rest := p[len(prefix):]
		seg, _, hasSub := strings.Cut(rest, "/")
		key := strings.ToLower(seg)
		if _, ok := seen[key]; !ok {
			if hasSub {
				seen[key] = mockCaseInsensitiveDirEntry{name: seg, isDir: true}
			} else {
				seen[key] = mockCaseInsensitiveDirEntry{name: seg, isDir: false, size: sz}
			}
		}
	}
	if len(seen) == 0 && prefix != "" {
		return nil, fs.ErrNotExist
	}
	out := make([]fs.DirEntry, 0, len(seen))
	for _, de := range seen {
		out = append(out, de)
	}
	return out, nil
}

func TestOpenListBridge_WindowsCaseInsensitiveAndPOSIXCaseSensitive(t *testing.T) {
	defer goleak.VerifyNone(t)

	// 1. Windows prefix matching & selected-file extraction are case-insensitive beyond drive letter.
	if !withinPrefixes(`C:\temp\aria2\uuid-1`, []string{"C:/Temp/Aria2"}) {
		t.Fatalf("withinPrefixes(Windows mixed case) = false, want true")
	}
	if withinPrefixes(`C:\temp\aria20\uuid-1`, []string{"C:/Temp/Aria2"}) {
		t.Fatalf("withinPrefixes(Windows prefix collision) = true, want false")
	}
	winSelected := extractSelectedFiles(TaskDTO{
		Dir: `C:\Temp\Aria2\UUID-1`,
		Files: []TaskFileDTO{
			{Index: 0, Path: `c:\temp\aria2\uuid-1\Album\01.flac`, Length: 4, Selected: true},
			{Index: 1, Path: `C:\TEMP\ARIA2\uuid-1\Album\02.flac`, Length: 6, Selected: true},
		},
	})
	if len(winSelected) != 2 || winSelected[0].Path != "Album/01.flac" || winSelected[1].Path != "Album/02.flac" {
		t.Fatalf("extractSelectedFiles(Windows mixed case) = %+v", winSelected)
	}

	// 2. Windows O(1) suffix stripping, candidate dedup, same-dir skip, and scanRoot matching are case-insensitive.
	winTree := map[string]mockWinFS{
		"d:/data": {files: map[string]int64{
			"music/album/01.flac": 4,
			"music/album/02.flac": 6,
		}},
		"d:/data/music": {files: map[string]int64{
			"album/01.flac": 4,
			"album/02.flac": 6,
		}},
		"c:/temp/aria2/uuid-1": {files: map[string]int64{
			"album/01.flac": 4,
			"album/02.flac": 6,
		}},
	}
	openWinFS := func(dir string) (fs.FS, io.Closer, error) {
		if mfs, ok := winTree[strings.ToLower(cleanSlash(dir))]; ok {
			return mfs, nopCloser{}, nil
		}
		return nil, nil, fs.ErrNotExist
	}

	rWin := &bridgeRunner{
		f: OpenListBridgeFlags{
			TempPrefixes: []string{"C:/Temp/Aria2"},
			ScanRoots:    []string{"D:/Data", "d:/DATA"},
			StorageMap:   []StorageMapping{{VirtualPrefix: "/unraid", LocalDir: "D:/Data"}},
			MaxDepth:     4,
		},
		openDirFS: openWinFS,
		errOut:    io.Discard,
	}

	// O(1): OpenList returns different-case copies of the same Windows dir + different-case Album suffix.
	olDirs, err := rWin.decodeOpenListDirs([]byte(`{
		"code": 200,
		"data": [
			{"destination": "/unraid/Music/album"},
			{"destination": "/unraid/MUSIC/ALBUM"}
		]
	}`))
	if err != nil {
		t.Fatalf("decodeOpenListDirs(Windows): %v", err)
	}
	if len(olDirs) != 1 {
		t.Fatalf("decodeOpenListDirs(Windows) did not dedup case-variant dirs: %+v", olDirs)
	}

	o1Matches, err := rWin.findMatches(context.Background(), `C:\Temp\Aria2\UUID-1`, winSelected, []openListDir{
		{dir: "D:/Data/Music/album", localRoot: "D:/Data"},
		{dir: "D:/Data/MUSIC/ALBUM", localRoot: "D:/Data"},
	})
	if err != nil || len(o1Matches) != 1 || strings.ToLower(o1Matches[0]) != "d:/data/music" {
		t.Fatalf("findMatches(Windows O(1)) = (%v, %v), want single match D:/Data/Music", o1Matches, err)
	}

	// Scan-root: overlapping different-case Windows roots + lowercase "album" entry on disk must yield 1 match (not 0 or ambiguous).
	scanMatches, err := rWin.findMatches(context.Background(), `C:\Temp\Aria2\UUID-1`, winSelected, nil)
	if err != nil || len(scanMatches) != 1 || strings.ToLower(scanMatches[0]) != "d:/data/music" {
		t.Fatalf("findMatches(Windows scan-root) = (%v, %v), want single match D:/Data/Music", scanMatches, err)
	}

	// Same-dir skip on Windows must match case-insensitively (even if temp prefix differs).
	rSameWin := &bridgeRunner{
		f:         OpenListBridgeFlags{TempPrefixes: []string{"E:/OtherTemp"}, MaxDepth: 2},
		openDirFS: openWinFS,
		errOut:    io.Discard,
	}
	sameMatches, err := rSameWin.findMatches(context.Background(), `C:\Temp\Aria2\UUID-1`, winSelected, []openListDir{
		{dir: "c:/temp/aria2/uuid-1", localRoot: "C:/Temp"},
	})
	if err != nil || len(sameMatches) != 0 {
		t.Fatalf("findMatches(Windows same-dir different case) = (%v, %v), want empty", sameMatches, err)
	}

	// 3. POSIX MUST remain strictly case-sensitive!
	if withinPrefixes("/tmp/Aria2/u1", []string{"/tmp/aria2"}) {
		t.Fatalf("withinPrefixes(POSIX case diff) = true, want false")
	}
	if badPOSIX := extractSelectedFiles(TaskDTO{
		Dir:   "/tmp/aria2/u1",
		Files: []TaskFileDTO{{Index: 0, Path: "/tmp/Aria2/u1/movie.mkv", Length: 4, Selected: true}},
	}); len(badPOSIX) != 0 {
		t.Fatalf("extractSelectedFiles(POSIX case diff) = %+v, want nil", badPOSIX)
	}

	if runtime.GOOS == "windows" {
		return
	}
	root := t.TempDir()
	// Two directories differing only in case on POSIX must NOT be deduplicated (must be ambiguous!).
	writeTestFile(t, filepath.Join(root, "Movies", "film.mkv"), "1234")
	writeTestFile(t, filepath.Join(root, "movies", "film.mkv"), "1234")
	// Lowercase subdir "album" must NOT match "Album/01.flac" on POSIX.
	writeTestFile(t, filepath.Join(root, "music", "album", "01.flac"), "aaaa")

	rPOSIX := &bridgeRunner{
		f: OpenListBridgeFlags{
			TempPrefixes: []string{"/tmp/aria2"},
			ScanRoots:    []string{root},
			MaxDepth:     4,
		},
		openDirFS: testOpenDirFS,
		errOut:    io.Discard,
	}
	posixFilm := []TaskFileDTO{{Index: 0, Path: "film.mkv", Length: 4, Selected: true}}
	ambig, err := rPOSIX.findMatches(context.Background(), "/tmp/aria2/p1", posixFilm, []openListDir{
		{dir: filepath.Join(root, "Movies"), localRoot: root},
		{dir: filepath.Join(root, "movies"), localRoot: root},
	})
	if err != nil || len(ambig) != 2 {
		t.Fatalf("POSIX case-distinct O(1) dirs = (%v, %v), want 2 distinct matches (ambiguous)", ambig, err)
	}
	posixAlbum := []TaskFileDTO{{Index: 0, Path: "Album/01.flac", Length: 4, Selected: true}}
	noMatch, err := rPOSIX.findMatches(context.Background(), "/tmp/aria2/p2", posixAlbum, []openListDir{
		{dir: filepath.Join(root, "music", "album"), localRoot: root},
	})
	if err != nil || len(noMatch) != 0 {
		t.Fatalf("POSIX case-mismatch matched unexpectedly: (%v, %v)", noMatch, err)
	}
}
