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

func TestRecheck_ParseArgsAndUsage(t *testing.T) {
	defer goleak.VerifyNone(t)

	const id = "0000000000000042"
	cmd, err := ParseArgs([]string{"recheck", "--json", "--api-url", "http://127.0.0.1:6801", id})
	if err != nil {
		t.Fatalf("ParseArgs recheck: %v", err)
	}
	if cmd.Kind != CommandRecheck || cmd.Recheck.ID != id || !cmd.Recheck.Client.JSON {
		t.Fatalf("unexpected recheck parsed command: %+v", cmd)
	}
	helpCmd, err := ParseArgs([]string{"help", "recheck"})
	if err != nil || helpCmd.Kind != CommandHelp || !strings.Contains(helpCmd.Usage("kakera"), "recheck [flags] <id>") {
		t.Fatalf("help recheck unexpected: cmd=%+v err=%v usage=%q", helpCmd, err, helpCmd.Usage("kakera"))
	}
	if !strings.Contains(FormatUsage("kakera"), "recheck ") {
		t.Fatal("top-level usage missing recheck command")
	}
	subHelp, err := ParseArgs([]string{"recheck", "--help"})
	if err != nil || subHelp.Kind != CommandHelp || subHelp.HelpTopic != "recheck" {
		t.Fatalf("recheck --help unexpected: %+v err=%v", subHelp, err)
	}
	if _, err := ParseArgs([]string{"recheck"}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("recheck missing id err = %v, want ErrInvalidArgs", err)
	}
	if _, err := ParseArgs([]string{"recheck", "not-an-id"}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("recheck invalid id err = %v, want ErrInvalidArgs", err)
	}
}

func TestRecheck_ClientAndCommandExecution(t *testing.T) {
	defer goleak.VerifyNone(t)

	const id = "00000000000000ab"
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_ = jsonv2.MarshalWrite(w, StatusResponse{Status: "ok"})
	}))
	defer srv.Close()

	parsed, err := ParseArgs([]string{"recheck", "--api-url", srv.URL, "--color", "never", id})
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	err = RunClientCommand(context.Background(), parsed, &out, &errOut, false, nil)
	if err != nil {
		t.Fatalf("RunClientCommand text: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/kakera/api/v1/tasks/"+id+"/recheck" {
		t.Fatalf("request = %s %s", gotMethod, gotPath)
	}
	if !strings.Contains(out.String(), "Rechecking") || !strings.Contains(out.String(), id) {
		t.Fatalf("stdout = %q", out.String())
	}

	parsedJSON, err := ParseArgs([]string{"recheck", "--api-url", srv.URL, "--json", id})
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := RunClientCommand(context.Background(), parsedJSON, &out, &errOut, false, nil); err != nil {
		t.Fatalf("RunClientCommand json: %v", err)
	}
	var st StatusResponse
	if err := jsonv2.Unmarshal(out.Bytes(), &st); err != nil || st.Status != "ok" {
		t.Fatalf("json stdout = %q err=%v", out.String(), err)
	}

	var dto TaskDTO
	if err := jsonv2.Unmarshal([]byte(`{"id":"`+id+`","state":"verifying","metrics":{"verified_length":2048}}`), &dto); err != nil {
		t.Fatal(err)
	}
	if dto.Metrics.VerifiedLength != 2048 {
		t.Fatalf("Metrics.VerifiedLength = %d, want 2048", dto.Metrics.VerifiedLength)
	}
}
