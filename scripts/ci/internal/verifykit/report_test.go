package verifykit

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRecorder_JSONKeepGoingAndEvidenceDir(t *testing.T) {
	evDir := filepath.Join(t.TempDir(), "evidence")
	rec := NewRecorder("stage=all", evDir)
	rec.AddWarning("tla2tools.jar missing; skipping tla")

	if err := rec.RecordStep("core:build", "L3", StatusPass, 15*time.Millisecond, "build ok\n", nil); err != nil {
		t.Fatalf("RecordStep(pass): %v", err)
	}
	if err := rec.RecordStep("core:test", "L3", StatusFail, 25*time.Millisecond, "FAIL pkg\n", errors.New("exit status 1")); err != nil {
		t.Fatalf("RecordStep(fail): %v", err)
	}
	if err := rec.RecordStep("root:test", "L3", StatusPass, 10*time.Millisecond, "ok pkg\n", nil); err != nil {
		t.Fatalf("RecordStep(keep-going pass): %v", err)
	}

	if rec.Err() == nil || !strings.Contains(rec.Err().Error(), "core:test") {
		t.Fatalf("Recorder.Err() = %v, want core:test failure", rec.Err())
	}

	var out bytes.Buffer
	if err := rec.WriteJSON(&out); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	var rep Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal WriteJSON output: %v\nraw:\n%s", err, out.String())
	}
	if rep.OK || rep.Selector != "stage=all" || len(rep.Steps) != 3 || len(rep.Warnings) != 1 {
		t.Fatalf("unexpected report: %+v", rep)
	}
	if rep.Steps[0].Status != StatusPass || rep.Steps[1].Status != StatusFail || rep.Steps[2].Status != StatusPass {
		t.Fatalf("unexpected step statuses: %+v", rep.Steps)
	}
	if rep.Steps[1].Error != "exit status 1" {
		t.Fatalf("step[1].Error = %q, want exit status 1", rep.Steps[1].Error)
	}

	for i, step := range rep.Steps {
		if step.Evidence == "" {
			t.Fatalf("step[%d] missing evidence path", i)
		}
		raw, err := os.ReadFile(filepath.FromSlash(step.Evidence))
		if err != nil {
			t.Fatalf("read step[%d] evidence %s: %v", i, step.Evidence, err)
		}
		if len(raw) == 0 {
			t.Errorf("step[%d] evidence file is empty", i)
		}
	}

	if err := rec.WriteSummaryFile(); err != nil {
		t.Fatalf("WriteSummaryFile: %v", err)
	}
	sumRaw, err := os.ReadFile(filepath.Join(evDir, "summary.json"))
	if err != nil {
		t.Fatalf("read summary.json: %v", err)
	}
	var sumRep Report
	if err := json.Unmarshal(sumRaw, &sumRep); err != nil {
		t.Fatalf("unmarshal summary.json: %v", err)
	}
	if len(sumRep.Steps) != 3 || sumRep.OK {
		t.Fatalf("unexpected summary.json report: %+v", sumRep)
	}
}

func TestRecorder_PassReportEmptySlicesNotNull(t *testing.T) {
	rec := NewRecorder("stage=hygiene", "")
	if err := rec.RecordStep("hygiene:parity", "L2", StatusPass, time.Millisecond, "", nil); err != nil {
		t.Fatalf("RecordStep: %v", err)
	}
	var out bytes.Buffer
	if err := rec.WriteJSON(&out); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	if strings.Contains(out.String(), `"warnings": null`) {
		t.Fatalf("warnings must serialize as [], not null:\n%s", out.String())
	}
	if rec.Err() != nil {
		t.Fatalf("expected nil Err on passing recorder, got %v", rec.Err())
	}
}

func TestSanitizeStepNameAndSyncBuffer(t *testing.T) {
	if got := SanitizeStepName("core:go test ./..."); got != "core-go-test" {
		t.Errorf("SanitizeStepName got %q, want core-go-test", got)
	}
	if got := SanitizeStepName("///"); got != "step" {
		t.Errorf("SanitizeStepName(empty) got %q, want step", got)
	}
	var sb SyncBuffer
	if _, err := sb.Write([]byte("hello ")); err != nil {
		t.Fatalf("Write 1: %v", err)
	}
	if _, err := sb.Write([]byte("world")); err != nil {
		t.Fatalf("Write 2: %v", err)
	}
	if sb.String() != "hello world" {
		t.Errorf("SyncBuffer.String() = %q, want 'hello world'", sb.String())
	}
}

func TestResolveTLAJarPrecedence(t *testing.T) {
	fakeHome := func() (string, error) { return "/home/tester", nil }
	empty := func(string) string { return "" }
	if got := ResolveTLAJar("/flag/tla.jar", func(string) string { return "/env/tla.jar" }, fakeHome); got != "/flag/tla.jar" {
		t.Errorf("flag precedence got %q", got)
	}
	if got := ResolveTLAJar("", func(k string) string {
		if k == "TLA_JAR" {
			return "/env/tla1.jar"
		}
		if k == "TLA2TOOLS_JAR" {
			return "/env/tla2.jar"
		}
		return ""
	}, fakeHome); got != "/env/tla1.jar" {
		t.Errorf("TLA_JAR precedence got %q", got)
	}
	if got := ResolveTLAJar("", func(k string) string {
		if k == "TLA2TOOLS_JAR" {
			return "/env/tla2.jar"
		}
		return ""
	}, fakeHome); got != "/env/tla2.jar" {
		t.Errorf("TLA2TOOLS_JAR precedence got %q", got)
	}
	wantDef := filepath.Join("/home/tester", ".cache", "tlaplus", "tla2tools.jar")
	if got := ResolveTLAJar("", empty, fakeHome); got != wantDef {
		t.Errorf("default jar got %q, want %q", got, wantDef)
	}
}
