package verifykit

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const StatusPass, StatusFail, StatusSkip, StatusWarn = "pass", "fail", "skip", "warn"

type StepResult struct {
	Name       string `json:"name"`
	Layer      string `json:"layer"`
	Status     string `json:"status"`
	DurationMS int64  `json:"duration_ms"`
	Evidence   string `json:"evidence"`
	Error      string `json:"error"`
}

type Report struct {
	OK         bool         `json:"ok"`
	Selector   string       `json:"selector"`
	DurationMS int64        `json:"duration_ms"`
	Steps      []StepResult `json:"steps"`
	Warnings   []string     `json:"warnings"`
}

type SyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *SyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *SyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type Recorder struct {
	started               time.Time
	selector, evidenceDir string
	steps                 []StepResult
	warnings              []string
	errs                  []error
}

func NewRecorder(selector, evidenceDir string) *Recorder {
	return &Recorder{started: time.Now(), selector: selector, evidenceDir: strings.TrimSpace(evidenceDir), steps: []StepResult{}, warnings: []string{}}
}

func (r *Recorder) AddWarning(msg string) {
	if r != nil && strings.TrimSpace(msg) != "" {
		r.warnings = append(r.warnings, msg)
	}
}

func (r *Recorder) RecordStep(name, layer, status string, dur time.Duration, rawLog string, stepErr error) error {
	if r == nil {
		return nil
	}
	evPath, errText := "", ""
	if r.evidenceDir != "" {
		p := filepath.Join(r.evidenceDir, fmt.Sprintf("%03d-%s.log", len(r.steps)+1, SanitizeStepName(name)))
		if err := writeFileWithDir(p, []byte(rawLog)); err != nil {
			r.errs = append(r.errs, err)
			return err
		}
		evPath = filepath.ToSlash(p)
	}
	if stepErr != nil {
		errText = stepErr.Error()
		r.errs = append(r.errs, fmt.Errorf("%s: %w", name, stepErr))
	}
	r.steps = append(r.steps, StepResult{Name: name, Layer: layer, Status: status, DurationMS: max(dur.Milliseconds(), int64(0)), Evidence: evPath, Error: errText})
	return nil
}

func (r *Recorder) Err() error {
	if r == nil {
		return nil
	}
	return errors.Join(r.errs...)
}

func (r *Recorder) BuildReport() Report {
	if r == nil {
		return Report{OK: true, Steps: []StepResult{}, Warnings: []string{}}
	}
	return Report{OK: len(r.errs) == 0, Selector: r.selector, DurationMS: max(time.Since(r.started).Milliseconds(), int64(0)), Steps: slices.Clone(r.steps), Warnings: slices.Clone(r.warnings)}
}

func (r *Recorder) WriteJSON(w io.Writer) error {
	data, err := json.MarshalIndent(r.BuildReport(), "", "  ")
	if err != nil {
		return fmt.Errorf("marshal verify report: %w", err)
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

func (r *Recorder) WriteSummaryFile() error {
	if r == nil || r.evidenceDir == "" {
		return nil
	}
	var buf bytes.Buffer
	if err := r.WriteJSON(&buf); err != nil {
		return err
	}
	return writeFileWithDir(filepath.Join(r.evidenceDir, "summary.json"), buf.Bytes())
}

func (r *Recorder) Finalize(runErr error, jsonOut bool, stdout io.Writer) error {
	if runErr != nil && r.Err() == nil {
		_ = r.RecordStep("preflight", "L2", StatusFail, 0, "", runErr)
	}
	if err := r.WriteSummaryFile(); err != nil && runErr == nil {
		runErr = err
	}
	if jsonOut {
		if err := r.WriteJSON(stdout); err != nil && runErr == nil {
			runErr = err
		}
	}
	if err := r.Err(); err != nil {
		return err
	}
	return runErr
}

func StatusOf(err error) string {
	if err != nil {
		return StatusFail
	}
	return StatusPass
}

func SanitizeStepName(name string) string {
	var b strings.Builder
	for i := range len(name) {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			b.WriteByte(c)
		} else if b.Len() > 0 && b.String()[b.Len()-1] != '-' {
			b.WriteByte('-')
		}
	}
	if out := strings.Trim(b.String(), "-"); out != "" {
		return out
	}
	return "step"
}

func ResolveTLAJar(flagVal string, getenv func(string) string, homeDir func() (string, error)) string {
	for _, c := range []string{flagVal, getenv("TLA_JAR"), getenv("TLA2TOOLS_JAR")} {
		if s := strings.TrimSpace(c); s != "" {
			return s
		}
	}
	if home, err := homeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".cache", "tlaplus", "tla2tools.jar")
	}
	return ""
}

func writeFileWithDir(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
