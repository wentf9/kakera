package cli_test

import (
	"bytes"
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/slogtest"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/entry/cli"
)

var errWriteAfterClose = errors.New("write after close")

type trackingWriter struct {
	id               string
	buf              bytes.Buffer
	closed           bool
	closes           int
	writesAfterClose int
	closeErr         error
	events           *[]string
}

func (w *trackingWriter) Write(p []byte) (int, error) {
	if w.closed {
		w.writesAfterClose++
		return 0, errWriteAfterClose
	}
	return w.buf.Write(p)
}

func (w *trackingWriter) Close() error {
	if w.events != nil {
		*w.events = append(*w.events, "close:"+w.id)
	}
	w.closed = true
	w.closes++
	return w.closeErr
}

func parseJSONLines(t *testing.T, raw string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	out := make([]map[string]any, 0, len(lines))
	for i, line := range lines {
		var rec map[string]any
		if err := jsonv2.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line %d is invalid JSON: %v (%s)", i, err, line)
		}
		out = append(out, rec)
	}
	return out
}

func TestLogControllerFailClosedAndConstructorValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero cli.LogController
	for _, tc := range []struct {
		name string
		ctrl *cli.LogController
	}{
		{name: "nil", ctrl: nil},
		{name: "zero", ctrl: &zero},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ctrl.IsValid() {
				t.Fatalf("%s controller must not be valid", tc.name)
			}
			tc.ctrl.SetLevel(slog.LevelDebug)
			called := false
			err := tc.ctrl.Reconfigure(false, func() (io.Writer, io.Closer, error) {
				called = true
				return io.Discard, nil, nil
			}, slog.LevelInfo, cli.LogFormatText)
			if !errors.Is(err, cli.ErrLogControllerClosed) {
				t.Fatalf("Reconfigure error = %v, want ErrLogControllerClosed", err)
			}
			if called {
				t.Fatal("openFn must not be called on invalid controller")
			}
			if err := tc.ctrl.Close(); err != nil {
				t.Fatalf("Close error = %v, want nil", err)
			}
		})
	}

	cases := []struct {
		name   string
		w      io.Writer
		format cli.LogFormat
	}{
		{name: "nil_writer", w: nil, format: cli.LogFormatText},
		{name: "invalid_format", w: &bytes.Buffer{}, format: cli.LogFormatInvalid},
		{name: "unknown_format", w: &bytes.Buffer{}, format: cli.LogFormat(77)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			closer := &trackingWriter{id: tc.name}
			if _, _, err := cli.NewReloadableLogger(tc.w, closer, slog.LevelInfo, tc.format); !errors.Is(err, cli.ErrInvalidLogConfig) {
				t.Fatalf("NewReloadableLogger error = %v, want ErrInvalidLogConfig", err)
			}
			if closer.closes != 0 {
				t.Fatalf("NewReloadableLogger must not close caller closer on error, closes=%d", closer.closes)
			}
		})
	}
}

func TestLogControllerLevelFormatFileAndRotationSwap(t *testing.T) {
	defer goleak.VerifyNone(t)

	const secretToken = "ReloadSecretCanary42"
	w1 := &trackingWriter{id: "file1"}
	logger, ctrl, err := cli.NewReloadableLogger(w1, w1, slog.LevelInfo, cli.LogFormatText)
	if err != nil {
		t.Fatalf("NewReloadableLogger: %v", err)
	}
	if !ctrl.IsValid() {
		t.Fatal("controller must be valid after construction")
	}

	scoped := logger.With("token", secretToken)
	scoped.Debug("drop-debug")
	scoped.Info("hello-text")
	if strings.Contains(w1.buf.String(), "drop-debug") || !strings.Contains(w1.buf.String(), "hello-text") {
		t.Fatalf("unexpected initial text output: %q", w1.buf.String())
	}
	if strings.Contains(w1.buf.String(), secretToken) || !strings.Contains(w1.buf.String(), redact.Placeholder) {
		t.Fatalf("initial text output failed redaction: %q", w1.buf.String())
	}

	ctrl.SetLevel(slog.LevelDebug)
	scoped.Debug("seen-debug")
	ctrl.SetLevel(slog.LevelError)
	scoped.Warn("drop-warn")
	if !strings.Contains(w1.buf.String(), "seen-debug") || strings.Contains(w1.buf.String(), "drop-warn") {
		t.Fatalf("unexpected output after SetLevel: %q", w1.buf.String())
	}

	w2 := &trackingWriter{id: "file2"}
	if err := ctrl.Reconfigure(false, func() (io.Writer, io.Closer, error) {
		return w2, w2, nil
	}, slog.LevelInfo, cli.LogFormatJSON); err != nil {
		t.Fatalf("Reconfigure(text->json): %v", err)
	}
	if w1.closes != 1 || w1.writesAfterClose != 0 {
		t.Fatalf("w1 closes=%d writesAfterClose=%d, want 1/0", w1.closes, w1.writesAfterClose)
	}
	scoped.Info("hello-json", "url", "https://u:"+secretToken+"@example.com/a")
	recs := parseJSONLines(t, w2.buf.String())
	if len(recs) != 1 || recs[0]["msg"] != "hello-json" {
		t.Fatalf("unexpected json records: %#v", recs)
	}
	if strings.Contains(w2.buf.String(), secretToken) {
		t.Fatalf("json output after reconfigure leaked secret: %q", w2.buf.String())
	}

	w3 := &trackingWriter{id: "file2-rotated"}
	if err := ctrl.Reconfigure(true, func() (io.Writer, io.Closer, error) {
		return w3, w3, nil
	}, slog.LevelWarn, cli.LogFormatJSON); err != nil {
		t.Fatalf("Reconfigure(sameFilePath rotation): %v", err)
	}
	if w2.closes != 1 {
		t.Fatalf("w2 closes=%d, want 1", w2.closes)
	}
	logger.Info("drop-info-after-warn")
	logger.Warn("kept-warn")
	if recs := parseJSONLines(t, w3.buf.String()); len(recs) != 1 || recs[0]["msg"] != "kept-warn" {
		t.Fatalf("unexpected rotated json records: %#v", recs)
	}

	var stderrBuf bytes.Buffer
	if err := ctrl.Reconfigure(false, func() (io.Writer, io.Closer, error) {
		return &stderrBuf, nil, nil
	}, slog.LevelInfo, cli.LogFormatText); err != nil {
		t.Fatalf("Reconfigure(json->text stderr): %v", err)
	}
	if w3.closes != 1 {
		t.Fatalf("w3 closes=%d, want 1", w3.closes)
	}
	logger.Info("back-to-text")
	if !strings.Contains(stderrBuf.String(), "msg=back-to-text") {
		t.Fatalf("unexpected stderr text output: %q", stderrBuf.String())
	}
	if err := ctrl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestLogControllerDerivedHandlersSyncAndNonAliasing(t *testing.T) {
	defer goleak.VerifyNone(t)

	w1 := &trackingWriter{id: "1"}
	logger, ctrl, err := cli.NewReloadableLogger(w1, w1, slog.LevelDebug, cli.LogFormatText)
	if err != nil {
		t.Fatalf("NewReloadableLogger: %v", err)
	}
	defer func() {
		if err := ctrl.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	baseH := logger.Handler()
	if baseH.WithAttrs(nil) != baseH || baseH.WithAttrs([]slog.Attr{}) != baseH {
		t.Fatal("WithAttrs(empty) must return receiver")
	}
	if baseH.WithGroup("") != baseH {
		t.Fatal("WithGroup(\"\") must return receiver")
	}

	rawAttrs := make([]slog.Attr, 1, 4)
	rawAttrs[0] = slog.String("svc", "original")
	parent := slog.New(baseH.WithAttrs(rawAttrs)).WithGroup("http")
	rawAttrs[0] = slog.String("svc", "mutated")

	childA := parent.With("req", "a").WithGroup("meta")
	childB := parent.With("req", "b")
	grandchildA := childA.With("hop", 2)

	childA.Info("before-a", "k", "va")
	childB.Info("before-b", "k", "vb")
	if !strings.Contains(w1.buf.String(), "svc=original") || strings.Contains(w1.buf.String(), "mutated") {
		t.Fatalf("WithAttrs failed to clone input slice: %q", w1.buf.String())
	}

	w2 := &trackingWriter{id: "2"}
	if err := ctrl.Reconfigure(false, func() (io.Writer, io.Closer, error) {
		return w2, w2, nil
	}, slog.LevelDebug, cli.LogFormatJSON); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}

	childC := parent.With("req", "c")
	parent.Info("after-parent")
	childA.Info("after-a", "k", "va")
	childB.Info("after-b", "k", "vb")
	grandchildA.Info("after-grand", "k", "vg")
	childC.Info("after-c", "k", "vc")

	recs := parseJSONLines(t, w2.buf.String())
	if len(recs) != 5 {
		t.Fatalf("expected 5 JSON records, got %d:\n%s", len(recs), w2.buf.String())
	}
	assertDerivedRecord(t, recs[0], "after-parent", "", nil)
	assertDerivedRecord(t, recs[1], "after-a", "a", map[string]any{"k": "va"})
	assertDerivedRecord(t, recs[2], "after-b", "b", nil)
	assertDerivedRecord(t, recs[3], "after-grand", "a", map[string]any{"hop": 2, "k": "vg"})
	assertDerivedRecord(t, recs[4], "after-c", "c", nil)
	if w1.writesAfterClose != 0 {
		t.Fatalf("w1 writesAfterClose = %d, want 0", w1.writesAfterClose)
	}
}

func assertDerivedRecord(t *testing.T, rec map[string]any, wantMsg, wantReq string, wantMeta map[string]any) {
	t.Helper()
	if rec["msg"] != wantMsg {
		t.Fatalf("msg = %v, want %q (%#v)", rec["msg"], wantMsg, rec)
	}
	if rec["svc"] != "original" {
		t.Fatalf("%s svc = %v, want original (%#v)", wantMsg, rec["svc"], rec)
	}
	if wantReq == "" {
		if _, exists := rec["http"]; exists {
			t.Fatalf("%s unexpected http group: %#v", wantMsg, rec)
		}
		return
	}
	httpMap, ok := rec["http"].(map[string]any)
	if !ok || httpMap["req"] != wantReq {
		t.Fatalf("%s http = %#v, want req=%q", wantMsg, rec["http"], wantReq)
	}
	if wantMeta == nil {
		if _, exists := httpMap["meta"]; exists {
			t.Fatalf("%s unexpected meta group (sibling aliasing): %#v", wantMsg, httpMap)
		}
		return
	}
	metaMap, ok := httpMap["meta"].(map[string]any)
	if !ok {
		t.Fatalf("%s missing meta group: %#v", wantMsg, httpMap)
	}
	for k, v := range wantMeta {
		if fmt.Sprint(metaMap[k]) != fmt.Sprint(v) {
			t.Fatalf("%s meta[%q] = %v, want %v", wantMsg, k, metaMap[k], v)
		}
	}
}

func TestLogControllerSameFilePathOrderingAndFailure(t *testing.T) {
	defer goleak.VerifyNone(t)

	var events []string
	w1 := &trackingWriter{id: "1", events: &events}
	logger, ctrl, err := cli.NewReloadableLogger(w1, w1, slog.LevelInfo, cli.LogFormatText)
	if err != nil {
		t.Fatalf("NewReloadableLogger: %v", err)
	}
	derived := logger.With("comp", "worker")

	w2 := &trackingWriter{id: "2", events: &events}
	if err := ctrl.Reconfigure(true, func() (io.Writer, io.Closer, error) {
		events = append(events, "open:2")
		return w2, w2, nil
	}, slog.LevelInfo, cli.LogFormatText); err != nil {
		t.Fatalf("Reconfigure(sameFilePath): %v", err)
	}
	if want := []string{"close:1", "open:2"}; !slices.Equal(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	derived.Info("on-w2")
	if !strings.Contains(w2.buf.String(), "on-w2") || w1.writesAfterClose != 0 {
		t.Fatalf("w2=%q w1.writesAfterClose=%d", w2.buf.String(), w1.writesAfterClose)
	}

	openBoom := errors.New("disk full")
	events = nil
	err = ctrl.Reconfigure(true, func() (io.Writer, io.Closer, error) {
		events = append(events, "open:fail")
		return nil, nil, openBoom
	}, slog.LevelDebug, cli.LogFormatJSON)
	if !errors.Is(err, openBoom) {
		t.Fatalf("Reconfigure error = %v, want %v", err, openBoom)
	}
	if want := []string{"close:2", "open:fail"}; !slices.Equal(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	if !ctrl.IsValid() {
		t.Fatal("controller should remain valid (recoverable) after failed reopen")
	}
	if logger.Enabled(context.Background(), slog.LevelError) {
		t.Fatal("logger should report disabled while redirected to discard after failed reopen")
	}
	logger.Error("must-discard-root")
	derived.Error("must-discard-derived")
	if err := derived.Handler().Handle(context.Background(), slog.NewRecord(time.Unix(1, 0), slog.LevelError, "direct", 0)); err != nil {
		t.Fatalf("direct Handle while discarded returned error: %v", err)
	}
	if w2.writesAfterClose != 0 || w2.closes != 1 {
		t.Fatalf("w2 writesAfterClose=%d closes=%d, want 0/1", w2.writesAfterClose, w2.closes)
	}

	w3 := &trackingWriter{id: "3"}
	if err := ctrl.Reconfigure(true, func() (io.Writer, io.Closer, error) {
		return w3, w3, nil
	}, slog.LevelInfo, cli.LogFormatText); err != nil {
		t.Fatalf("recovery Reconfigure: %v", err)
	}
	derived.Info("recovered")
	if !strings.Contains(w3.buf.String(), "recovered") {
		t.Fatalf("recovered log missing: %q", w3.buf.String())
	}
	if err := ctrl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertAllWritersClosedOnce(t, []*trackingWriter{w1, w2, w3})
}

func TestLogControllerSameFilePathCloseErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	closeBoom := errors.New("flush failed")
	openBoom := errors.New("reopen failed")

	w0 := &trackingWriter{id: "0", closeErr: closeBoom}
	logger, ctrl, err := cli.NewReloadableLogger(w0, w0, slog.LevelInfo, cli.LogFormatText)
	if err != nil {
		t.Fatalf("NewReloadableLogger: %v", err)
	}
	err = ctrl.Reconfigure(true, func() (io.Writer, io.Closer, error) {
		return nil, nil, openBoom
	}, slog.LevelInfo, cli.LogFormatText)
	if !errors.Is(err, closeBoom) || !errors.Is(err, openBoom) {
		t.Fatalf("Reconfigure error = %v, want closeBoom and openBoom", err)
	}

	w1 := &trackingWriter{id: "1", closeErr: closeBoom}
	if err := ctrl.Reconfigure(true, func() (io.Writer, io.Closer, error) {
		return w1, w1, nil
	}, slog.LevelInfo, cli.LogFormatText); err != nil {
		t.Fatalf("setup w1: %v", err)
	}
	discardedCloser := &trackingWriter{id: "discarded"}
	err = ctrl.Reconfigure(true, func() (io.Writer, io.Closer, error) {
		return nil, discardedCloser, nil
	}, slog.LevelInfo, cli.LogFormatText)
	if !errors.Is(err, closeBoom) || !errors.Is(err, cli.ErrInvalidLogConfig) {
		t.Fatalf("Reconfigure error = %v, want closeBoom and ErrInvalidLogConfig", err)
	}

	w2 := &trackingWriter{id: "2", closeErr: closeBoom}
	if err := ctrl.Reconfigure(true, func() (io.Writer, io.Closer, error) {
		return w2, w2, nil
	}, slog.LevelInfo, cli.LogFormatText); err != nil {
		t.Fatalf("setup w2: %v", err)
	}
	w3 := &trackingWriter{id: "3"}
	err = ctrl.Reconfigure(true, func() (io.Writer, io.Closer, error) {
		return w3, w3, nil
	}, slog.LevelInfo, cli.LogFormatText)
	if !errors.Is(err, closeBoom) {
		t.Fatalf("expected closeBoom, got %v", err)
	}
	logger.Info("on-w3")
	if !strings.Contains(w3.buf.String(), "on-w3") {
		t.Fatalf("w3 missing log: %q", w3.buf.String())
	}
	if err := ctrl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertAllWritersClosedOnce(t, []*trackingWriter{w0, w1, w2, w3, discardedCloser})
}

func assertAllWritersClosedOnce(t *testing.T, writers []*trackingWriter) {
	t.Helper()
	for _, w := range writers {
		if w.closes != 1 || w.writesAfterClose != 0 {
			t.Fatalf("writer %s closes=%d writesAfterClose=%d, want 1/0", w.id, w.closes, w.writesAfterClose)
		}
	}
}

func TestLogControllerSameFilePathNilCloserPreservesWriterOnFailure(t *testing.T) {
	defer goleak.VerifyNone(t)

	var stderr bytes.Buffer
	logger, ctrl, err := cli.NewReloadableLogger(&stderr, nil, slog.LevelInfo, cli.LogFormatText)
	if err != nil {
		t.Fatalf("NewReloadableLogger: %v", err)
	}
	defer func() { _ = ctrl.Close() }()

	openErr := errors.New("boom")
	err = ctrl.Reconfigure(true, func() (io.Writer, io.Closer, error) {
		return nil, nil, openErr
	}, slog.LevelDebug, cli.LogFormatJSON)
	if !errors.Is(err, openErr) {
		t.Fatalf("error = %v, want %v", err, openErr)
	}
	logger.Info("still-stderr")
	if !strings.Contains(stderr.String(), "still-stderr") {
		t.Fatalf("stderr writer lost after failed reopen with nil closer: %q", stderr.String())
	}
}

func TestLogControllerDifferentFilePathOrderingAndRollback(t *testing.T) {
	defer goleak.VerifyNone(t)

	var events []string
	w1 := &trackingWriter{id: "1", events: &events}
	logger, ctrl, err := cli.NewReloadableLogger(w1, w1, slog.LevelWarn, cli.LogFormatText)
	if err != nil {
		t.Fatalf("NewReloadableLogger: %v", err)
	}

	openErr := errors.New("permission denied")
	err = ctrl.Reconfigure(false, func() (io.Writer, io.Closer, error) {
		events = append(events, "open:fail")
		return nil, nil, openErr
	}, slog.LevelDebug, cli.LogFormatJSON)
	if !errors.Is(err, openErr) {
		t.Fatalf("error = %v, want %v", err, openErr)
	}
	if w1.closes != 0 {
		t.Fatalf("w1 was closed on failed open: closes=%d", w1.closes)
	}
	logger.Info("still-dropped-at-warn")
	logger.Warn("still-text-on-w1")
	if strings.Contains(w1.buf.String(), "still-dropped-at-warn") || !strings.Contains(w1.buf.String(), "msg=still-text-on-w1") {
		t.Fatalf("unexpected w1 after rollback: %q", w1.buf.String())
	}

	discardCloseErr := errors.New("discard close err")
	badCloser := &trackingWriter{id: "bad", closeErr: discardCloseErr}
	err = ctrl.Reconfigure(false, func() (io.Writer, io.Closer, error) {
		return nil, badCloser, nil
	}, slog.LevelDebug, cli.LogFormatJSON)
	if !errors.Is(err, cli.ErrInvalidLogConfig) || !errors.Is(err, discardCloseErr) {
		t.Fatalf("error = %v, want ErrInvalidLogConfig and discardCloseErr", err)
	}
	if badCloser.closes != 1 || w1.closes != 0 {
		t.Fatalf("badCloser.closes=%d w1.closes=%d, want 1/0", badCloser.closes, w1.closes)
	}

	events = nil
	oldCloseErr := errors.New("old close err")
	w1.closeErr = oldCloseErr
	w2 := &trackingWriter{id: "2", events: &events}
	err = ctrl.Reconfigure(false, func() (io.Writer, io.Closer, error) {
		events = append(events, "open:2")
		return w2, w2, nil
	}, slog.LevelInfo, cli.LogFormatJSON)
	if !errors.Is(err, oldCloseErr) {
		t.Fatalf("error = %v, want oldCloseErr", err)
	}
	if want := []string{"open:2", "close:1"}; !slices.Equal(events, want) {
		t.Fatalf("events = %v, want %v", events, want)
	}
	logger.Info("now-on-w2")
	if recs := parseJSONLines(t, w2.buf.String()); len(recs) != 1 || recs[0]["msg"] != "now-on-w2" {
		t.Fatalf("unexpected w2 records: %#v", recs)
	}
	if err := ctrl.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if w1.closes != 1 || w2.closes != 1 {
		t.Fatalf("w1.closes=%d w2.closes=%d, want 1/1", w1.closes, w2.closes)
	}
}

func TestLogControllerReconfigureValidationBeforeSideEffects(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, same := range []bool{false, true} {
		w := &trackingWriter{id: fmt.Sprintf("same-%v", same)}
		logger, ctrl, err := cli.NewReloadableLogger(w, w, slog.LevelInfo, cli.LogFormatText)
		if err != nil {
			t.Fatalf("NewReloadableLogger: %v", err)
		}
		if err := ctrl.Reconfigure(same, nil, slog.LevelInfo, cli.LogFormatText); !errors.Is(err, cli.ErrInvalidLogConfig) {
			t.Fatalf("same=%v nil openFn error = %v, want ErrInvalidLogConfig", same, err)
		}
		called := false
		err = ctrl.Reconfigure(same, func() (io.Writer, io.Closer, error) {
			called = true
			return io.Discard, nil, nil
		}, slog.LevelInfo, cli.LogFormatInvalid)
		if !errors.Is(err, cli.ErrInvalidLogConfig) || called {
			t.Fatalf("same=%v invalid format err=%v called=%v", same, err, called)
		}
		if w.closes != 0 {
			t.Fatalf("same=%v validation closed active writer", same)
		}
		logger.Info("still-alive")
		if !strings.Contains(w.buf.String(), "still-alive") {
			t.Fatalf("same=%v writer no longer active", same)
		}
		if err := ctrl.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}
}

func TestLogControllerCloseIdempotentAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	closeErr := errors.New("close failed once")
	w := &trackingWriter{id: "1", closeErr: closeErr}
	logger, ctrl, err := cli.NewReloadableLogger(w, w, slog.LevelDebug, cli.LogFormatText)
	if err != nil {
		t.Fatalf("NewReloadableLogger: %v", err)
	}
	derived := logger.With("k", "v")

	if err := ctrl.Close(); !errors.Is(err, closeErr) {
		t.Fatalf("first Close error = %v, want %v", err, closeErr)
	}
	if ctrl.IsValid() {
		t.Fatal("controller must be invalid after Close")
	}
	if err := ctrl.Close(); err != nil {
		t.Fatalf("second Close error = %v, want nil", err)
	}
	if w.closes != 1 {
		t.Fatalf("closes = %d, want 1", w.closes)
	}

	called := false
	err = ctrl.Reconfigure(false, func() (io.Writer, io.Closer, error) {
		called = true
		return io.Discard, nil, nil
	}, slog.LevelInfo, cli.LogFormatText)
	if !errors.Is(err, cli.ErrLogControllerClosed) || called {
		t.Fatalf("Reconfigure after Close err=%v called=%v", err, called)
	}
	ctrl.SetLevel(slog.LevelDebug)
	if logger.Enabled(context.Background(), slog.LevelError) || derived.Enabled(context.Background(), slog.LevelError) {
		t.Fatal("loggers must be disabled after Close")
	}
	logger.Error("after-close-root")
	derived.Error("after-close-derived")
	if err := derived.Handler().Handle(context.Background(), slog.NewRecord(time.Unix(1, 0), slog.LevelError, "direct", 0)); err != nil {
		t.Fatalf("direct Handle after Close: %v", err)
	}
	if w.writesAfterClose != 0 {
		t.Fatalf("writesAfterClose = %d, want 0", w.writesAfterClose)
	}
}

func TestLogControllerSlogtest(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("initial", func(t *testing.T) { runSlogtestSuite(t, false) })
	t.Run("after_reconfigure", func(t *testing.T) { runSlogtestSuite(t, true) })
}

func runSlogtestSuite(t *testing.T, reconfigured bool) {
	var bufs sync.Map
	slogtest.Run(t, func(t *testing.T) slog.Handler {
		var buf bytes.Buffer
		bufs.Store(t.Name(), &buf)
		return newSlogtestHandler(t, &buf, reconfigured)
	}, func(t *testing.T) map[string]any {
		return readSlogtestResult(t, &bufs)
	})
}

func newSlogtestHandler(t *testing.T, buf *bytes.Buffer, reconfigured bool) slog.Handler {
	t.Helper()
	if !reconfigured {
		logger, ctrl, err := cli.NewReloadableLogger(buf, nil, slog.LevelDebug, cli.LogFormatJSON)
		if err != nil {
			t.Fatalf("NewReloadableLogger: %v", err)
		}
		t.Cleanup(func() { _ = ctrl.Close() })
		return logger.Handler()
	}
	var initial bytes.Buffer
	logger, ctrl, err := cli.NewReloadableLogger(&initial, nil, slog.LevelError, cli.LogFormatText)
	if err != nil {
		t.Fatalf("NewReloadableLogger: %v", err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })
	if err := ctrl.Reconfigure(false, func() (io.Writer, io.Closer, error) {
		return buf, nil, nil
	}, slog.LevelDebug, cli.LogFormatJSON); err != nil {
		t.Fatalf("Reconfigure: %v", err)
	}
	return logger.Handler()
}

func readSlogtestResult(t *testing.T, bufs *sync.Map) map[string]any {
	t.Helper()
	v, ok := bufs.Load(t.Name())
	if !ok {
		t.Fatalf("missing buffer for %s", t.Name())
	}
	buf, ok := v.(*bytes.Buffer)
	if !ok {
		t.Fatalf("unexpected buffer type %T", v)
	}
	var out map[string]any
	if err := jsonv2.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("jsonv2.Unmarshal(%q): %v", buf.String(), err)
	}
	return out
}

func TestLogControllerConcurrentRace(t *testing.T) {
	defer goleak.VerifyNone(t)

	var (
		writersMu sync.Mutex
		writers   []*trackingWriter
	)
	newWriter := func(id string) *trackingWriter {
		w := &trackingWriter{id: id}
		writersMu.Lock()
		writers = append(writers, w)
		writersMu.Unlock()
		return w
	}

	initial := newWriter("init")
	logger, ctrl, err := cli.NewReloadableLogger(initial, initial, slog.LevelDebug, cli.LogFormatText)
	if err != nil {
		t.Fatalf("NewReloadableLogger: %v", err)
	}
	sharedDerived := logger.With("svc", "race").WithGroup("grp")

	const iterations = 150
	var closedOnce atomic.Bool
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}

	spawnConcurrentLoggers(t, nursery, ctrl, logger, sharedDerived, 4, iterations)
	if err := nursery.Go(func(_ context.Context) error {
		levels := []slog.Level{slog.LevelDebug, slog.LevelInfo, slog.LevelWarn, slog.LevelError}
		for i := range iterations {
			ctrl.SetLevel(levels[i%len(levels)])
		}
		return nil
	}); err != nil {
		t.Fatalf("nursery.Go setLevel: %v", err)
	}
	if err := nursery.Go(func(_ context.Context) error {
		return runConcurrentReconfigures(ctrl, newWriter, &closedOnce)
	}); err != nil {
		t.Fatalf("nursery.Go reconfigure: %v", err)
	}

	if err := nursery.Wait(); err != nil {
		t.Fatalf("nursery.Wait: %v", err)
	}
	if !closedOnce.Load() {
		t.Fatal("expected concurrent Close to run")
	}
	if err := ctrl.Close(); err != nil {
		t.Fatalf("final idempotent Close: %v", err)
	}
	assertAllWritersClosedOnce(t, writers)
}

func spawnConcurrentLoggers(
	t *testing.T,
	nursery *conc.Nursery,
	ctrl *cli.LogController,
	logger *slog.Logger,
	sharedDerived *slog.Logger,
	workers int,
	iterations int,
) {
	t.Helper()
	for g := range workers {
		if err := nursery.Go(func(ctx context.Context) error {
			for i := range iterations {
				_ = ctrl.IsValid()
				logger.InfoContext(ctx, "root", "g", g, "i", i)
				sharedDerived.WarnContext(ctx, "shared", "g", g, "i", i)
				sharedDerived.With("leaf", g*1000+i).DebugContext(ctx, "sibling", "v", i)
			}
			return nil
		}); err != nil {
			t.Fatalf("nursery.Go logger %d: %v", g, err)
		}
	}
}

func runConcurrentReconfigures(
	ctrl *cli.LogController,
	newWriter func(string) *trackingWriter,
	closedOnce *atomic.Bool,
) error {
	openErr := errors.New("transient")
	for i := range 60 {
		format := cli.LogFormatText
		if i%3 == 0 {
			format = cli.LogFormatJSON
		}
		err := ctrl.Reconfigure(i%2 == 0, func() (io.Writer, io.Closer, error) {
			return nextConcurrentWriter(i, openErr, newWriter)
		}, slog.LevelDebug, format)
		if err != nil && !isExpectedConcurrentReconfigErr(err, openErr) {
			return fmt.Errorf("unexpected Reconfigure error at %d: %w", i, err)
		}
		if i == 50 {
			if closeErr := ctrl.Close(); closeErr != nil {
				return fmt.Errorf("concurrent Close: %w", closeErr)
			}
			closedOnce.Store(true)
		}
	}
	return nil
}

func nextConcurrentWriter(i int, openErr error, newWriter func(string) *trackingWriter) (io.Writer, io.Closer, error) {
	switch i % 7 {
	case 5:
		return nil, nil, openErr
	case 6:
		return nil, newWriter(fmt.Sprintf("nilw-%d", i)), nil
	default:
		w := newWriter(fmt.Sprintf("r-%d", i))
		return w, w, nil
	}
}

func isExpectedConcurrentReconfigErr(err, openErr error) bool {
	return errors.Is(err, openErr) ||
		errors.Is(err, cli.ErrInvalidLogConfig) ||
		errors.Is(err, cli.ErrLogControllerClosed)
}
