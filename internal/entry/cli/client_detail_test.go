package cli_test

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/internal/entry/cli"
)

func boolPtr(v bool) *bool { return &v }
func intPtr(v int) *int    { return &v }

func newDetailTestClient(t *testing.T, srv *httptest.Server, token string) *cli.APIClient {
	t.Helper()
	client, err := cli.NewAPIClient(cli.APIClientConfig{
		BaseURL:    srv.URL,
		Token:      token,
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewAPIClient: %v", err)
	}
	return client
}

func TestAPIClientGetTaskDecodesDetailFields(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretToken = "DetailTaskSecret7711"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secretToken {
			writeMockJSON(w, http.StatusUnauthorized, map[string]string{
				"code":    "unauthorized",
				"message": "bad token " + secretToken,
			})
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/kakera/api/v1/tasks/"+testTaskID {
			writeMockJSON(w, http.StatusNotFound, map[string]string{"code": "not_found", "message": "not found"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"`+testTaskID+`",
			"protocol":"http",
			"state":"active",
			"name":"ubuntu.iso",
			"uris":["https://example.com/ubuntu.iso"],
			"dir":"/downloads",
			"progress":{
				"total_length":4194304,
				"completed_length":2097152,
				"uploaded_length":0,
				"bitfield":"f0a0",
				"piece_length":262144,
				"num_pieces":16,
				"segments":[
					{"start":0,"end":1048576},
					{"start":2097152,"end":3145728}
				]
			},
			"metrics":{
				"download_speed":1048576,
				"upload_speed":0,
				"connections":4,
				"num_seeders":0
			},
			"files":[
				{"index":0,"path":"ubuntu.iso","length":4194304,"completed_length":2097152,"selected":true,"priority":0}
			]
		}`)
	}))
	defer srv.Close()

	client := newDetailTestClient(t, srv, secretToken)
	defer client.Close()

	got, err := client.GetTask(context.Background(), strings.ToUpper(testTaskID))
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if got.Progress.Bitfield != "f0a0" || got.Progress.PieceLength != 262144 || got.Progress.NumPieces != 16 {
		t.Fatalf("detail bitfield fields mismatch: bitfield=%q piece_length=%d num_pieces=%d",
			got.Progress.Bitfield, got.Progress.PieceLength, got.Progress.NumPieces)
	}
	wantSegments := []cli.TaskSegmentDTO{
		{Start: 0, End: 1048576},
		{Start: 2097152, End: 3145728},
	}
	if len(got.Progress.Segments) != len(wantSegments) || got.Progress.Segments[0] != wantSegments[0] || got.Progress.Segments[1] != wantSegments[1] {
		t.Fatalf("Segments = %+v, want %+v", got.Progress.Segments, wantSegments)
	}

	encoded, err := jsonv2.Marshal(sampleTaskDTO())
	if err != nil {
		t.Fatalf("jsonv2.Marshal(sampleTaskDTO): %v", err)
	}
	for _, field := range []string{`"bitfield"`, `"piece_length"`, `"num_pieces"`, `"segments"`} {
		if strings.Contains(string(encoded), field) {
			t.Fatalf("zero detail field %s should be omitted: %s", field, encoded)
		}
	}
}

func TestAPIClientGetTaskPeersPopulated(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretToken = "PeersSecretCanary101"
	var gotMethod, gotPath, gotAuth string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"task_id":"`+testTaskID+`",
			"peers":[
				{
					"peer_id":"-qB4520-1234567890ab",
					"ip":"203.0.113.10",
					"port":51413,
					"bitfield":"f0",
					"am_choking":false,
					"peer_choking":false,
					"seeder":true,
					"download_speed":1024,
					"upload_speed":512
				},
				{
					"peer_id":"-KK0001-abcdef012345",
					"ip":"2001:db8::1",
					"port":6881,
					"am_choking":true,
					"peer_choking":true,
					"seeder":false,
					"download_speed":0,
					"upload_speed":2048
				}
			]
		}`)
	}))
	defer srv.Close()

	client := newDetailTestClient(t, srv, secretToken)
	defer client.Close()
	got, err := client.GetTaskPeers(context.Background(), " "+strings.ToUpper(testTaskID)+" ")
	if err != nil {
		t.Fatalf("GetTaskPeers: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/kakera/api/v1/tasks/"+testTaskID+"/peers" {
		t.Fatalf("request = %s %s, want GET /kakera/api/v1/tasks/%s/peers", gotMethod, gotPath, testTaskID)
	}
	if gotAuth != "Bearer "+secretToken {
		t.Fatalf("Authorization = %q, want Bearer token", gotAuth)
	}
	if got.TaskID != testTaskID || len(got.Peers) != 2 {
		t.Fatalf("unexpected peers response: %+v", got)
	}
	want0 := cli.TaskPeerDTO{
		PeerID:        "-qB4520-1234567890ab",
		IP:            "203.0.113.10",
		Port:          51413,
		Bitfield:      "f0",
		AmChoking:     false,
		PeerChoking:   false,
		Seeder:        true,
		DownloadSpeed: 1024,
		UploadSpeed:   512,
	}
	if got.Peers[0] != want0 {
		t.Fatalf("Peers[0] = %+v, want %+v", got.Peers[0], want0)
	}
	want1 := cli.TaskPeerDTO{
		PeerID:        "-KK0001-abcdef012345",
		IP:            "2001:db8::1",
		Port:          6881,
		Bitfield:      "",
		AmChoking:     true,
		PeerChoking:   true,
		Seeder:        false,
		DownloadSpeed: 0,
		UploadSpeed:   2048,
	}
	if got.Peers[1] != want1 {
		t.Fatalf("Peers[1] = %+v, want %+v", got.Peers[1], want1)
	}
}

func TestAPIClientGetTaskPeersNormalizesEmptyAndNull(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name string
		body string
	}{
		{name: "empty array", body: `{"task_id":"` + testTaskID + `","peers":[]}`},
		{name: "null peers and empty task_id", body: `{"peers":null}`},
		{name: "omitted fields", body: `{}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			client := newDetailTestClient(t, srv, "")
			defer client.Close()
			got, err := client.GetTaskPeers(context.Background(), strings.ToUpper(testTaskID))
			if err != nil {
				t.Fatalf("GetTaskPeers: %v", err)
			}
			if got.TaskID != testTaskID {
				t.Fatalf("TaskID = %q, want %q", got.TaskID, testTaskID)
			}
			if got.Peers == nil || len(got.Peers) != 0 {
				t.Fatalf("Peers = %#v, want non-nil empty slice", got.Peers)
			}
		})
	}
}

func TestAPIClientGetTaskPeersInvalidIDAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero cli.APIClient
	if _, err := zero.GetTaskPeers(context.Background(), testTaskID); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.GetTaskPeers err = %v, want ErrInvalidAPIConfig", err)
	}
	if _, err := zero.GetTaskPeers(context.Background(), "bad"); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.GetTaskPeers(bad) err = %v, want ErrInvalidAPIConfig", err)
	}
	var nilClient *cli.APIClient
	if _, err := nilClient.GetTaskPeers(context.Background(), testTaskID); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("nil.GetTaskPeers err = %v, want ErrInvalidAPIConfig", err)
	}

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := newDetailTestClient(t, srv, "")
	defer client.Close()
	for _, badID := range []string{"", "not-hex", "../stats", "8000000000000000", "0000000000000000", testTaskID + "\n"} {
		if _, err := client.GetTaskPeers(context.Background(), badID); !errors.Is(err, cli.ErrInvalidArgs) {
			t.Fatalf("GetTaskPeers(%q) err = %v, want ErrInvalidArgs", badID, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP hits for invalid task IDs, got %d", hits.Load())
	}
}

func TestAPIClientGetTaskPeersHTTPErrorRedactsToken(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretToken = "PeersTokenCanary8899"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeMockJSON(w, http.StatusNotFound, map[string]string{
			"code":    "not_found",
			"message": "task missing for token " + secretToken,
		})
	}))
	defer srv.Close()

	client := newDetailTestClient(t, srv, secretToken)
	defer client.Close()
	_, err := client.GetTaskPeers(context.Background(), testTaskID)
	if !errors.Is(err, cli.ErrAPIStatus) {
		t.Fatalf("GetTaskPeers err = %v, want ErrAPIStatus", err)
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Fatalf("error leaked secret token: %q", err.Error())
	}
	apiErr, ok := errors.AsType[*cli.APIError](err)
	if !ok || apiErr.StatusCode != http.StatusNotFound || apiErr.Code != "not_found" {
		t.Fatalf("unexpected APIError: %#v", apiErr)
	}
}

func assertPatchFilesBody(t *testing.T, gotBody []byte, wantRawFiles []map[string]any) {
	t.Helper()
	var decodedBody struct {
		Files []map[string]any `json:"files"`
	}
	if err := jsonv2.Unmarshal(gotBody, &decodedBody); err != nil {
		t.Fatalf("unmarshal request body %q: %v", string(gotBody), err)
	}
	if len(decodedBody.Files) != len(wantRawFiles) {
		t.Fatalf("files len = %d, want %d (body=%s)", len(decodedBody.Files), len(wantRawFiles), string(gotBody))
	}
	for i, wantItem := range wantRawFiles {
		gotItem := decodedBody.Files[i]
		if len(gotItem) != len(wantItem) {
			t.Fatalf("files[%d] = %#v, want exact keys %#v", i, gotItem, wantItem)
		}
		for k, wantVal := range wantItem {
			if gotItem[k] != wantVal {
				t.Fatalf("files[%d][%q] = %#v, want %#v", i, k, gotItem[k], wantVal)
			}
		}
	}
}

func TestAPIClientPatchTaskFilesPayloads(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretToken = "PatchFilesSecret3344"

	cases := []struct {
		name         string
		id           string
		req          cli.PatchTaskFilesRequest
		wantRawFiles []map[string]any
	}{
		{
			name: "selected only false on index 0",
			id:   testTaskID,
			req: cli.PatchTaskFilesRequest{
				Files: []cli.PatchTaskFileItem{
					{Index: 0, Selected: boolPtr(false)},
				},
			},
			wantRawFiles: []map[string]any{
				{"index": float64(0), "selected": false},
			},
		},
		{
			name: "priority only zero",
			id:   testTaskID,
			req: cli.PatchTaskFilesRequest{
				Files: []cli.PatchTaskFileItem{
					{Index: 0, Priority: intPtr(0)},
				},
			},
			wantRawFiles: []map[string]any{
				{"index": float64(0), "priority": float64(0)},
			},
		},
		{
			name: "combined with uppercase id",
			id:   strings.ToUpper(testTaskID),
			req: cli.PatchTaskFilesRequest{
				Files: []cli.PatchTaskFileItem{
					{Index: 0, Selected: boolPtr(true), Priority: intPtr(2)},
					{Index: 2, Selected: boolPtr(false)},
					{Index: 3, Priority: intPtr(-1)},
				},
			},
			wantRawFiles: []map[string]any{
				{"index": float64(0), "selected": true, "priority": float64(2)},
				{"index": float64(2), "selected": false},
				{"index": float64(3), "priority": float64(-1)},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotMethod, gotPath, gotAuth, gotContentType string
			var gotBody []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotMethod = r.Method
				gotPath = r.URL.Path
				gotAuth = r.Header.Get("Authorization")
				gotContentType = r.Header.Get("Content-Type")
				gotBody, _ = io.ReadAll(r.Body)

				respTask := sampleTaskDTO()
				respTask.Protocol = "bt"
				respTask.Progress.Bitfield = "ff00"
				respTask.Progress.PieceLength = 524288
				respTask.Progress.NumPieces = 16
				respTask.Files = []cli.TaskFileDTO{
					{Index: 0, Path: "a.bin", Length: 1024, Selected: true, Priority: 2},
					{Index: 1, Path: "b.bin", Length: 2048, Selected: false, Priority: 0},
				}
				writeMockJSON(w, http.StatusOK, respTask)
			}))
			defer srv.Close()

			client := newDetailTestClient(t, srv, secretToken)
			defer client.Close()
			updated, err := client.PatchTaskFiles(context.Background(), tc.id, tc.req)
			if err != nil {
				t.Fatalf("PatchTaskFiles: %v", err)
			}
			if gotMethod != http.MethodPatch || gotPath != "/kakera/api/v1/tasks/"+testTaskID+"/files" {
				t.Fatalf("request = %s %s, want PATCH /kakera/api/v1/tasks/%s/files", gotMethod, gotPath, testTaskID)
			}
			if gotAuth != "Bearer "+secretToken || gotContentType != "application/json" {
				t.Fatalf("headers mismatch: auth=%q content-type=%q", gotAuth, gotContentType)
			}
			assertPatchFilesBody(t, gotBody, tc.wantRawFiles)
			if updated.ID != testTaskID || updated.Progress.Bitfield != "ff00" || updated.Progress.PieceLength != 524288 || updated.Progress.NumPieces != 16 {
				t.Fatalf("unexpected updated task detail fields: %+v", updated)
			}
			if len(updated.Files) != 2 || updated.Files[0].Priority != 2 || updated.Files[1].Selected {
				t.Fatalf("unexpected updated files: %+v", updated.Files)
			}
		})
	}
}

func TestAPIClientPatchTaskFilesValidationFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := newDetailTestClient(t, srv, "")
	defer client.Close()

	cases := []struct {
		name string
		id   string
		req  cli.PatchTaskFilesRequest
	}{
		{
			name: "bad id",
			id:   "../evil",
			req:  cli.PatchTaskFilesRequest{Files: []cli.PatchTaskFileItem{{Index: 0, Selected: boolPtr(true)}}},
		},
		{
			name: "empty id",
			id:   "",
			req:  cli.PatchTaskFilesRequest{Files: []cli.PatchTaskFileItem{{Index: 0, Selected: boolPtr(true)}}},
		},
		{
			name: "nil files slice",
			id:   testTaskID,
			req:  cli.PatchTaskFilesRequest{},
		},
		{
			name: "empty files slice",
			id:   testTaskID,
			req:  cli.PatchTaskFilesRequest{Files: []cli.PatchTaskFileItem{}},
		},
		{
			name: "negative index",
			id:   testTaskID,
			req:  cli.PatchTaskFilesRequest{Files: []cli.PatchTaskFileItem{{Index: -1, Selected: boolPtr(true)}}},
		},
		{
			name: "negative index on second item",
			id:   testTaskID,
			req: cli.PatchTaskFilesRequest{
				Files: []cli.PatchTaskFileItem{
					{Index: 0, Selected: boolPtr(true)},
					{Index: -2, Priority: intPtr(1)},
				},
			},
		},
		{
			name: "no selected or priority fields",
			id:   testTaskID,
			req:  cli.PatchTaskFilesRequest{Files: []cli.PatchTaskFileItem{{Index: 0}}},
		},
		{
			name: "second item missing fields",
			id:   testTaskID,
			req: cli.PatchTaskFilesRequest{
				Files: []cli.PatchTaskFileItem{
					{Index: 0, Selected: boolPtr(true)},
					{Index: 1},
				},
			},
		},
		{
			name: "duplicate file index",
			id:   testTaskID,
			req: cli.PatchTaskFilesRequest{
				Files: []cli.PatchTaskFileItem{
					{Index: 0, Selected: boolPtr(true)},
					{Index: 0, Priority: intPtr(1)},
				},
			},
		},
		{
			name: "priority below minimum",
			id:   testTaskID,
			req: cli.PatchTaskFilesRequest{
				Files: []cli.PatchTaskFileItem{
					{Index: 0, Priority: intPtr(-2)},
				},
			},
		},
		{
			name: "priority above maximum",
			id:   testTaskID,
			req: cli.PatchTaskFilesRequest{
				Files: []cli.PatchTaskFileItem{
					{Index: 0, Priority: intPtr(3)},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := client.PatchTaskFiles(context.Background(), tc.id, tc.req); !errors.Is(err, cli.ErrInvalidArgs) {
				t.Fatalf("PatchTaskFiles(%s) err = %v, want ErrInvalidArgs", tc.name, err)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP hits for invalid requests, got %d", hits.Load())
	}
}

func TestAPIClientPatchTaskFilesConflictAndZeroClient(t *testing.T) {
	defer goleak.VerifyNone(t)

	req := cli.PatchTaskFilesRequest{
		Files: []cli.PatchTaskFileItem{{Index: 0, Selected: boolPtr(false)}},
	}
	var zero cli.APIClient
	if _, err := zero.PatchTaskFiles(context.Background(), testTaskID, req); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.PatchTaskFiles err = %v, want ErrInvalidAPIConfig", err)
	}
	if _, err := zero.PatchTaskFiles(context.Background(), "bad", cli.PatchTaskFilesRequest{}); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("zero.PatchTaskFiles(bad) err = %v, want ErrInvalidAPIConfig", err)
	}
	var nilClient *cli.APIClient
	if _, err := nilClient.PatchTaskFiles(context.Background(), testTaskID, req); !errors.Is(err, cli.ErrInvalidAPIConfig) {
		t.Fatalf("nil.PatchTaskFiles err = %v, want ErrInvalidAPIConfig", err)
	}

	const secretToken = "PatchConflictCanary5566"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeMockJSON(w, http.StatusConflict, map[string]string{
			"code":    "illegal_state",
			"message": "cannot modify files in state completed; auth=Bearer " + secretToken,
		})
	}))
	defer srv.Close()

	client := newDetailTestClient(t, srv, secretToken)
	defer client.Close()
	_, err := client.PatchTaskFiles(context.Background(), testTaskID, req)
	if !errors.Is(err, cli.ErrAPIStatus) {
		t.Fatalf("PatchTaskFiles err = %v, want ErrAPIStatus", err)
	}
	if strings.Contains(err.Error(), secretToken) {
		t.Fatalf("error leaked secret token: %q", err.Error())
	}
	apiErr, ok := errors.AsType[*cli.APIError](err)
	if !ok || apiErr.StatusCode != http.StatusConflict || apiErr.Code != "illegal_state" {
		t.Fatalf("unexpected APIError: %#v", apiErr)
	}
}
