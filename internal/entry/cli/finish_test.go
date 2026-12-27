package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

func TestFinish_ParseArgsAndHTTP(t *testing.T) {
	defer goleak.VerifyNone(t)

	const gid = "00000000000000ff"
	cmd, err := ParseArgs([]string{"finish", gid, "--json"})
	if err != nil {
		t.Fatalf("ParseArgs(finish): %v", err)
	}
	if cmd.Kind != CommandFinish || cmd.Finish.GID != gid || !cmd.Finish.Client.JSON {
		t.Fatalf("unexpected parsed finish cmd: %+v", cmd)
	}

	helpCmd, err := ParseArgs([]string{"finish", "--help"})
	if err != nil || helpCmd.Kind != CommandHelp || helpCmd.HelpTopic != "finish" {
		t.Fatalf("finish --help = (%+v, %v)", helpCmd, err)
	}
	if !strings.Contains(helpCmd.Usage("kakera"), "kakera finish [flags] <gid>") {
		t.Fatalf("unexpected finish usage:\n%s", helpCmd.Usage("kakera"))
	}

	for _, bad := range [][]string{{"finish"}, {"finish", "bad-gid"}, {"finish", gid, "extra"}} {
		if _, err := ParseArgs(bad); !errors.Is(err, ErrInvalidArgs) {
			t.Errorf("ParseArgs(%v) err = %v, want ErrInvalidArgs", bad, err)
		}
	}

	var calledPath string
	statusToReturn := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		calledPath = r.URL.Path
		w.WriteHeader(statusToReturn)
		if statusToReturn == http.StatusOK {
			_ = json.NewEncoder(w).Encode(StatusResponse{Status: "ok"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "illegal_state", "message": "not live"})
	}))
	defer srv.Close()

	// 成功文本输出。
	textCmd, err := ParseArgs([]string{"finish", gid, "--api-url", srv.URL, "--color", "never"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunClientCommandWithOptions(context.Background(), textCmd, ClientExecOptions{
		Stdout:     &out,
		HTTPClient: srv.Client(),
	}); err != nil {
		t.Fatalf("finish text: %v", err)
	}
	if calledPath != "/api/v2/tasks/"+gid+"/finish" {
		t.Fatalf("calledPath = %q", calledPath)
	}
	if !strings.Contains(out.String(), "Finishing") || !strings.Contains(out.String(), gid) {
		t.Fatalf("unexpected finish output: %q", out.String())
	}

	// JSON 输出。
	jsonCmd, err := ParseArgs([]string{"finish", gid, "--api-url", srv.URL, "--json"})
	if err != nil {
		t.Fatal(err)
	}
	var jOut bytes.Buffer
	if err := RunClientCommandWithOptions(context.Background(), jsonCmd, ClientExecOptions{
		Stdout:     &jOut,
		HTTPClient: srv.Client(),
	}); err != nil {
		t.Fatalf("finish json: %v", err)
	}
	if !strings.Contains(jOut.String(), `"status": "ok"`) {
		t.Fatalf("unexpected json output: %s", jOut.String())
	}

	// 非直播 409 Conflict 透传 APIError。
	statusToReturn = http.StatusConflict
	err = RunClientCommandWithOptions(context.Background(), textCmd, ClientExecOptions{
		Stdout:     &bytes.Buffer{},
		HTTPClient: srv.Client(),
	})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 APIError, got %v", err)
	}
}
