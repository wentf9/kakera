package cli

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

func TestRelocate_ParseArgsAndUsage(t *testing.T) {
	defer goleak.VerifyNone(t)

	const id = "00000000000000ab"
	cmd, err := ParseArgs([]string{"relocate", "--dir", "/data/movies", id})
	if err != nil {
		t.Fatalf("ParseArgs(relocate defaults): %v", err)
	}
	if cmd.Kind != CommandRelocate || cmd.Relocate.ID != id || cmd.Relocate.Dir != "/data/movies" ||
		cmd.Relocate.MoveFiles || cmd.Relocate.NoAutoResume || cmd.Relocate.Resume {
		t.Fatalf("unexpected default relocate cmd: %+v", cmd.Relocate)
	}

	cmd2, err := ParseArgs([]string{"relocate", id, "-d", "/data/tv", "--move-files", "--no-auto-resume", "--resume", "--json"})
	if err != nil {
		t.Fatalf("ParseArgs(relocate all flags): %v", err)
	}
	if cmd2.Relocate.Dir != "/data/tv" || !cmd2.Relocate.MoveFiles || !cmd2.Relocate.NoAutoResume || !cmd2.Relocate.Resume || !cmd2.Relocate.Client.JSON {
		t.Fatalf("unexpected all-flags relocate cmd: %+v", cmd2.Relocate)
	}

	helpCmd, err := ParseArgs([]string{"relocate", "--help"})
	if err != nil || helpCmd.Kind != CommandHelp || helpCmd.HelpTopic != "relocate" {
		t.Fatalf("relocate --help = (%+v, %v)", helpCmd, err)
	}
	usage := helpCmd.Usage("kakera")
	for _, want := range []string{"kakera relocate [flags] <id>", "--dir", "--move-files", "--no-auto-resume", "--resume"} {
		if !strings.Contains(usage, want) {
			t.Errorf("relocate usage missing %q:\n%s", want, usage)
		}
	}

	for _, tc := range []struct {
		args    []string
		wantErr error
	}{
		{args: []string{"relocate"}, wantErr: ErrInvalidArgs},
		{args: []string{"relocate", id}, wantErr: ErrInvalidArgs},
		{args: []string{"relocate", "--dir", "   ", id}, wantErr: ErrInvalidArgs},
		{args: []string{"relocate", "--dir", "/data\nbad", id}, wantErr: ErrInvalidArgs},
		{args: []string{"relocate", "--dir", "/data/movies\n", id}, wantErr: ErrInvalidArgs},
		{args: []string{"relocate", "--dir", "\r/data/movies", id}, wantErr: ErrInvalidArgs},
		{args: []string{"relocate", "--dir", "/data\x00bad", id}, wantErr: ErrInvalidArgs},
		{args: []string{"relocate", "--dir", "/data", "bad-id"}, wantErr: ErrInvalidArgs},
		{args: []string{"relocate", "--dir", "/data", id, "extra"}, wantErr: ErrInvalidArgs},
		{args: []string{"relocate", "--bogus", "--dir", "/data", id}, wantErr: ErrInvalidFlag},
	} {
		if _, err := ParseArgs(tc.args); !errors.Is(err, tc.wantErr) {
			t.Errorf("ParseArgs(%v) err = %v, want %v", tc.args, err, tc.wantErr)
		}
	}
}

func TestRelocate_HTTPExecution(t *testing.T) {
	defer goleak.VerifyNone(t)

	const id = "00000000000000ab"
	var (
		gotMethod, gotPath, gotAuth string
		gotBody                     map[string]any
		statusToReturn              = http.StatusOK
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		gotBody = nil
		_ = jsonv2.UnmarshalRead(r.Body, &gotBody)
		w.WriteHeader(statusToReturn)
		if statusToReturn != http.StatusOK {
			_ = jsonv2.MarshalWrite(w, map[string]string{"code": "conflict", "message": "task finalizing"})
			return
		}
		dir, _ := gotBody["dir"].(string)
		_ = jsonv2.MarshalWrite(w, TaskDTO{ID: id, Protocol: "bt", State: "seeding", Dir: dir})
	}))
	defer srv.Close()

	// Default flags: move_files=false, auto_resume=true, resume=false (text output).
	cmd, err := ParseArgs([]string{"relocate", id, "--dir", "/data/movies", "--api-url", srv.URL, "--token", "tok123", "--color", "never"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunClientCommandWithOptions(context.Background(), cmd, ClientExecOptions{Stdout: &out, HTTPClient: srv.Client()}); err != nil {
		t.Fatalf("relocate text: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/kakera/api/v1/tasks/"+id+"/location" || gotAuth != "Bearer tok123" {
		t.Fatalf("unexpected request: %s %s auth=%q", gotMethod, gotPath, gotAuth)
	}
	if gotBody["dir"] != "/data/movies" || gotBody["move_files"] != false || gotBody["auto_resume"] != true || gotBody["resume"] != false {
		t.Fatalf("unexpected default payload: %#v", gotBody)
	}
	if !strings.Contains(out.String(), "Relocated") || !strings.Contains(out.String(), id) || !strings.Contains(out.String(), "/data/movies") {
		t.Fatalf("unexpected text output: %q", out.String())
	}

	// Explicit flags + --json output.
	jsonCmd, err := ParseArgs([]string{
		"relocate", id, "--dir", "/data/archive", "--move-files", "--no-auto-resume", "--resume", "--json", "--api-url", srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	var jOut bytes.Buffer
	if err := RunClientCommandWithOptions(context.Background(), jsonCmd, ClientExecOptions{Stdout: &jOut, HTTPClient: srv.Client()}); err != nil {
		t.Fatalf("relocate json: %v", err)
	}
	if gotBody["dir"] != "/data/archive" || gotBody["move_files"] != true || gotBody["auto_resume"] != false || gotBody["resume"] != true {
		t.Fatalf("unexpected explicit payload: %#v", gotBody)
	}
	var decoded TaskDTO
	if err := jsonv2.Unmarshal(jOut.Bytes(), &decoded); err != nil || decoded.ID != id || decoded.Dir != "/data/archive" {
		t.Fatalf("unexpected json output (%v): %s", err, jOut.String())
	}

	// Error response maps to APIError.
	statusToReturn = http.StatusConflict
	err = RunClientCommandWithOptions(context.Background(), cmd, ClientExecOptions{Stdout: &bytes.Buffer{}, HTTPClient: srv.Client()})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 APIError, got %v", err)
	}

	// Client-side validation rejects empty dir and control characters (including leading/trailing) without HTTP call.
	client, err := NewAPIClient(APIClientConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.MoveTaskLocation(context.Background(), id, MoveTaskLocationRequest{Dir: "  "}); !errors.Is(err, ErrInvalidArgs) || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("MoveTaskLocation empty dir err = %v, want ErrInvalidArgs(empty)", err)
	}
	for _, badDir := range []string{"/data/movies\n", "\r/data/movies", "/data\nbad", "/data\x00bad"} {
		if _, err := client.MoveTaskLocation(context.Background(), id, MoveTaskLocationRequest{Dir: badDir}); !errors.Is(err, ErrInvalidArgs) || !strings.Contains(err.Error(), "control characters") {
			t.Fatalf("MoveTaskLocation(%q) err = %v, want ErrInvalidArgs(control characters)", badDir, err)
		}
	}
}
