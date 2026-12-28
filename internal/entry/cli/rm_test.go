package cli

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

func TestRM_ParseArgsAndUsage(t *testing.T) {
	defer goleak.VerifyNone(t)

	const id = "0000000000000042"
	cmd, err := ParseArgs([]string{"rm", "-f", "--purge", "--delete-files", "--json", "--api-url", "http://127.0.0.1:6801", id})
	if err != nil {
		t.Fatalf("ParseArgs rm: %v", err)
	}
	if cmd.Kind != CommandRM || cmd.RM.ID != id || !cmd.RM.Force || !cmd.RM.Purge || !cmd.RM.DeleteFiles || !cmd.RM.Client.JSON {
		t.Fatalf("unexpected rm parsed command: %+v", cmd)
	}

	helpCmd, err := ParseArgs([]string{"help", "rm"})
	if err != nil || helpCmd.Kind != CommandHelp || !strings.Contains(helpCmd.Usage("kakera"), "--delete-files") {
		t.Fatalf("help rm unexpected: cmd=%+v err=%v usage=%q", helpCmd, err, helpCmd.Usage("kakera"))
	}
	if !strings.Contains(FormatUsage("kakera"), "rm ") {
		t.Fatal("top-level usage missing rm command")
	}

	subHelp, err := ParseArgs([]string{"rm", "--help"})
	if err != nil || subHelp.Kind != CommandHelp || subHelp.HelpTopic != "rm" {
		t.Fatalf("rm --help unexpected: %+v err=%v", subHelp, err)
	}
	if _, err := ParseArgs([]string{"rm"}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("rm missing id err = %v, want ErrInvalidArgs", err)
	}
	if _, err := ParseArgs([]string{"rm", "not-an-id"}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("rm invalid id err = %v, want ErrInvalidArgs", err)
	}
}

func TestRM_ClientAndCommandExecution(t *testing.T) {
	defer goleak.VerifyNone(t)

	const id = "00000000000000ab"
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/kakera/api/v1/tasks/"+id {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_ = jsonv2.MarshalWrite(w, DeleteTaskResponse{
			Status:       "ok",
			DeletedFiles: []string{"/dl/a.bin", "/dl/b.bin"},
			Warnings:     []string{"failed https://user:secretpass@example.com/c?token=tok99 echo-tok"},
		})
	}))
	defer srv.Close()

	parsed, err := ParseArgs([]string{"rm", "--api-url", srv.URL, "--token", "echo-tok", "--color", "never", "-f", "--purge", "--delete-files", id})
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if err := RunClientCommand(context.Background(), parsed, &out, &errOut, false, nil); err != nil {
		t.Fatalf("RunClientCommand rm text: %v", err)
	}
	for _, want := range []string{"force=true", "purge=true", "delete_files=true"} {
		if !strings.Contains(gotQuery, want) {
			t.Fatalf("DELETE query %q missing %q", gotQuery, want)
		}
	}
	if !strings.Contains(out.String(), "Purged (2 file(s) deleted)") {
		t.Fatalf("stdout = %q, want deleted count summary", out.String())
	}
	if !strings.Contains(errOut.String(), "warning:") ||
		strings.Contains(errOut.String(), "secretpass") ||
		strings.Contains(errOut.String(), "tok99") ||
		strings.Contains(errOut.String(), "echo-tok") {
		t.Fatalf("stderr warnings unexpected or unredacted: %q", errOut.String())
	}

	parsedJSON, err := ParseArgs([]string{"rm", "--api-url", srv.URL, "--token", "echo-tok", "--json", "--delete-files", id})
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if err := RunClientCommand(context.Background(), parsedJSON, &out, &errOut, false, nil); err != nil {
		t.Fatalf("RunClientCommand rm json: %v", err)
	}
	var decoded DeleteTaskResponse
	if err := jsonv2.Unmarshal(out.Bytes(), &decoded); err != nil {
		t.Fatalf("decode json stdout %q: %v", out.String(), err)
	}
	if decoded.Status != "ok" || !slices.Equal(decoded.DeletedFiles, []string{"/dl/a.bin", "/dl/b.bin"}) || len(decoded.Warnings) != 1 {
		t.Fatalf("decoded JSON = %+v", decoded)
	}
	if strings.Contains(decoded.Warnings[0], "secretpass") ||
		strings.Contains(decoded.Warnings[0], "tok99") ||
		strings.Contains(decoded.Warnings[0], "echo-tok") {
		t.Fatalf("JSON warning unredacted: %q", decoded.Warnings[0])
	}
}
