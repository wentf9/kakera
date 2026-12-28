package cli_test

import (
	"bytes"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/internal/entry/cli"
)

func TestLogFormatFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero cli.LogFormat
	if zero != cli.LogFormatInvalid {
		t.Fatalf("zero LogFormat = %v, want LogFormatInvalid", zero)
	}
	if zero.IsValid() {
		t.Fatal("zero LogFormat must not be valid")
	}
	if got := zero.String(); got != "invalid" {
		t.Fatalf("LogFormatInvalid.String() = %q, want %q", got, "invalid")
	}
	if cli.LogFormat(99).IsValid() {
		t.Fatal("out-of-range LogFormat must not be valid")
	}
	if got := cli.LogFormat(99).String(); got != "invalid" {
		t.Fatalf("out-of-range LogFormat.String() = %q, want %q", got, "invalid")
	}
	if !cli.LogFormatText.IsValid() || cli.LogFormatText.String() != "text" {
		t.Fatalf("LogFormatText invalid: valid=%v str=%q", cli.LogFormatText.IsValid(), cli.LogFormatText.String())
	}
	if !cli.LogFormatJSON.IsValid() || cli.LogFormatJSON.String() != "json" {
		t.Fatalf("LogFormatJSON invalid: valid=%v str=%q", cli.LogFormatJSON.IsValid(), cli.LogFormatJSON.String())
	}
}

func TestParseLogLevel(t *testing.T) {
	defer goleak.VerifyNone(t)

	valid := []struct {
		raw  string
		want slog.Level
	}{
		{"debug", slog.LevelDebug},
		{"DEBUG", slog.LevelDebug},
		{" info ", slog.LevelInfo},
		{"INFO", slog.LevelInfo},
		{"warn", slog.LevelWarn},
		{"WARN", slog.LevelWarn},
		{"warning", slog.LevelWarn},
		{"Warning", slog.LevelWarn},
		{"error", slog.LevelError},
		{"ERROR", slog.LevelError},
	}
	for _, tc := range valid {
		got, err := cli.ParseLogLevel(tc.raw)
		if err != nil {
			t.Fatalf("ParseLogLevel(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParseLogLevel(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	for _, raw := range []string{"", "trace", "fatal", "notice"} {
		if _, err := cli.ParseLogLevel(raw); !errors.Is(err, cli.ErrInvalidLogConfig) {
			t.Fatalf("ParseLogLevel(%q) error = %v, want ErrInvalidLogConfig", raw, err)
		}
	}

	_, err := cli.ParseLogLevel("token:SecretLevelToken123")
	if !errors.Is(err, cli.ErrInvalidLogConfig) {
		t.Fatalf("expected ErrInvalidLogConfig, got %v", err)
	}
	if strings.Contains(err.Error(), "SecretLevelToken123") {
		t.Fatalf("ParseLogLevel leaked secret in error: %q", err.Error())
	}
}

func TestParseLogFormat(t *testing.T) {
	defer goleak.VerifyNone(t)

	valid := []struct {
		raw  string
		want cli.LogFormat
	}{
		{"text", cli.LogFormatText},
		{" TEXT ", cli.LogFormatText},
		{"json", cli.LogFormatJSON},
		{"JSON", cli.LogFormatJSON},
	}
	for _, tc := range valid {
		got, err := cli.ParseLogFormat(tc.raw)
		if err != nil {
			t.Fatalf("ParseLogFormat(%q) unexpected error: %v", tc.raw, err)
		}
		if got != tc.want {
			t.Fatalf("ParseLogFormat(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	for _, raw := range []string{"", "yaml", "xml", "console"} {
		got, err := cli.ParseLogFormat(raw)
		if !errors.Is(err, cli.ErrInvalidLogConfig) {
			t.Fatalf("ParseLogFormat(%q) error = %v, want ErrInvalidLogConfig", raw, err)
		}
		if got != cli.LogFormatInvalid {
			t.Fatalf("ParseLogFormat(%q) = %v, want LogFormatInvalid", raw, got)
		}
	}

	_, err := cli.ParseLogFormat("token:SecretFormatToken456")
	if !errors.Is(err, cli.ErrInvalidLogConfig) || strings.Contains(err.Error(), "SecretFormatToken456") {
		t.Fatalf("ParseLogFormat error not properly redacted: %v", err)
	}
}

func TestNewLoggerFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var buf bytes.Buffer
	if _, _, err := cli.NewLogger(nil, slog.LevelInfo, cli.LogFormatText); !errors.Is(err, cli.ErrInvalidLogConfig) {
		t.Fatalf("NewLogger(nil, ...) error = %v, want ErrInvalidLogConfig", err)
	}
	if _, _, err := cli.NewLogger(&buf, slog.LevelInfo, cli.LogFormatInvalid); !errors.Is(err, cli.ErrInvalidLogConfig) {
		t.Fatalf("NewLogger(..., LogFormatInvalid) error = %v, want ErrInvalidLogConfig", err)
	}
	if _, _, err := cli.NewLogger(&buf, slog.LevelInfo, cli.LogFormat(77)); !errors.Is(err, cli.ErrInvalidLogConfig) {
		t.Fatalf("NewLogger(..., LogFormat(77)) error = %v, want ErrInvalidLogConfig", err)
	}
}

func TestNewLoggerDynamicLevelVar(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, format := range []cli.LogFormat{cli.LogFormatText, cli.LogFormatJSON} {
		t.Run(format.String(), func(t *testing.T) {
			verifyDynamicLevelBehavior(t, format)
		})
	}
}

func verifyDynamicLevelBehavior(t *testing.T, format cli.LogFormat) {
	t.Helper()
	var buf bytes.Buffer
	logger, levelVar, err := cli.NewLogger(&buf, slog.LevelInfo, format)
	if err != nil {
		t.Fatalf("NewLogger unexpected error: %v", err)
	}
	if levelVar == nil || levelVar.Level() != slog.LevelInfo {
		t.Fatalf("initial LevelVar = %v, want INFO", levelVar)
	}

	logger.Debug("dropped-debug-1")
	if buf.Len() != 0 {
		t.Fatalf("debug message should be suppressed at INFO level, got %q", buf.String())
	}

	logger.Info("visible-info", "key", "max-download-limit", "bytes", 1024)
	assertInfoRecord(t, format, buf.Bytes())

	buf.Reset()
	levelVar.Set(slog.LevelDebug)
	logger.Debug("visible-debug-2")
	if !strings.Contains(buf.String(), "visible-debug-2") {
		t.Fatalf("debug message should appear after LevelVar.Set(DEBUG), got %q", buf.String())
	}

	buf.Reset()
	levelVar.Set(slog.LevelError)
	logger.Warn("dropped-warn-3")
	if buf.Len() != 0 {
		t.Fatalf("warn message should be suppressed at ERROR level, got %q", buf.String())
	}
	logger.Error("visible-error-4")
	if !strings.Contains(buf.String(), "visible-error-4") {
		t.Fatalf("error message should appear at ERROR level, got %q", buf.String())
	}
}

func assertInfoRecord(t *testing.T, format cli.LogFormat, raw []byte) {
	t.Helper()
	out := string(raw)
	if !strings.Contains(out, "visible-info") || !strings.Contains(out, "max-download-limit") {
		t.Fatalf("expected info record with benign key attr, got %q", out)
	}
	if format != cli.LogFormatJSON {
		return
	}
	var parsed map[string]any
	if err := jsonv2.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("JSON handler emitted invalid JSON: %v (%q)", err, out)
	}
	if parsed["msg"] != "visible-info" || parsed["key"] != "max-download-limit" {
		t.Fatalf("unexpected JSON fields: %#v", parsed)
	}
}

type panicNilError struct {
	msg string
}

func (e *panicNilError) Error() string {
	return e.msg
}

type panicNilStringer struct {
	val string
}

func (s *panicNilStringer) String() string {
	return s.val
}

type sampleTextMarshaler struct {
	text string
	err  error
}

func (m sampleTextMarshaler) MarshalText() ([]byte, error) {
	if m.err != nil {
		return nil, m.err
	}
	return []byte(m.text), nil
}

func TestNewLoggerAutomaticRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, format := range []cli.LogFormat{cli.LogFormatText, cli.LogFormatJSON} {
		t.Run(format.String(), func(t *testing.T) {
			verifyRedactionForFormat(t, format)
		})
	}
}

func verifyRedactionForFormat(t *testing.T, format cli.LogFormat) {
	t.Helper()
	const (
		urlPass      = "URLPassCanary11"
		ptPasskey    = "PTPasskeyCanary22"
		bearerToken  = "BearerCanary33"
		cookieSecret = "CookieCanary44"
		aria2Tok     = "Aria2TokenCanary55"
		boxSecret    = "BoxCanary66"
		proxyPass    = "ProxyPassCanary77"
		rawAuthVal   = "OpaqueAuthCanary88"
		textMarshSec = "TextMarshalerCanary99"
	)

	canaries := []string{
		urlPass, ptPasskey, bearerToken, cookieSecret, aria2Tok,
		boxSecret, proxyPass, rawAuthVal, textMarshSec,
	}

	parsedURL, err := url.Parse("https://alice:" + urlPass + "@cdn.example.com/file.iso?passkey=" + ptPasskey + "&part=1")
	if err != nil {
		t.Fatalf("url.Parse failed: %v", err)
	}

	var buf bytes.Buffer
	logger, _, err := cli.NewLogger(&buf, slog.LevelDebug, format)
	if err != nil {
		t.Fatalf("NewLogger error: %v", err)
	}

	box := secret.New(boxSecret)

	reqErr := fmt.Errorf("fetch https://bob:%s@mirror.example.com/a?passkey=%s failed: Authorization: Bearer %s; Cookie: sid=%s; token:%s",
		urlPass, ptPasskey, bearerToken, cookieSecret, aria2Tok)

	logger.Error(
		"download failed for https://alice:"+urlPass+"@host.example/x?passkey="+ptPasskey+" token:"+aria2Tok,
		"url", "https://alice:"+urlPass+"@host.example/y?passkey="+ptPasskey,
		"header_auth", "Authorization: Bearer "+bearerToken,
		"header_cookie", "Cookie: sid="+cookieSecret+"; theme=dark",
		"rpc_call", "token:"+aria2Tok,
		"err", reqErr,
		"url_obj", parsedURL,
		"secret_ptr", &box,
		"secret_val", box,
		"Authorization", rawAuthVal,
		"Cookie", "sid="+cookieSecret,
		"proxy", "proxyuser:"+proxyPass+"@proxy.internal:8080",
		"proxy_override", "http://proxyuser:"+proxyPass+"@proxy.internal:8080",
		"headers_slice", []string{"Authorization: Bearer " + bearerToken, "Cookie: sid=" + cookieSecret, "User-Agent: Kakera"},
		"headers_map", map[string][]string{"Authorization": {"Bearer " + bearerToken}, "Cookie": {"sid=" + cookieSecret}, "Accept": {"*/*"}},
		"meta_map", map[string]string{"passkey": ptPasskey, "note": "token:" + aria2Tok, "task_id": "0123456789abcdef"},
		"raw_bytes", []byte("token:"+aria2Tok),
		"marshaler_ok", sampleTextMarshaler{text: "https://u:" + textMarshSec + "@h/file"},
		"marshaler_err", sampleTextMarshaler{err: errors.New("token:" + textMarshSec)},
		"typed_nil_err", (*panicNilError)(nil),
		"typed_nil_str", (*panicNilStringer)(nil),
	)

	scoped := logger.With("token", aria2Tok, "upstream", "https://u:"+urlPass+"@upstream.local/z").WithGroup("rpc")
	scoped.Info(
		"rpc dispatch",
		slog.Group("auth",
			slog.String("header", "Authorization: Bearer "+bearerToken),
			slog.String("secret", boxSecret),
		),
		slog.String("task_id", "0123456789abcdef"),
	)

	assertRedactedOutput(t, format, buf.String(), canaries)
}

func assertRedactedOutput(t *testing.T, format cli.LogFormat, output string, canaries []string) {
	t.Helper()
	for _, c := range canaries {
		if strings.Contains(output, c) {
			t.Fatalf("%s log leaked secret canary %q:\n%s", format, c, output)
		}
	}
	if !strings.Contains(output, redact.Placeholder) {
		t.Fatalf("%s log missing %q placeholder:\n%s", format, redact.Placeholder, output)
	}
	if !strings.Contains(output, "0123456789abcdef") {
		t.Fatalf("%s log should preserve non-sensitive task_id:\n%s", format, output)
	}
	if strings.Contains(output, "!ERROR:") {
		t.Fatalf("%s log emitted handler formatting error (e.g. secret.Box JSON marshal):\n%s", format, output)
	}
	if format != cli.LogFormatJSON {
		return
	}
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSON log lines, got %d:\n%s", len(lines), output)
	}
	for i, line := range lines {
		var rec map[string]any
		if err := jsonv2.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line %d is invalid JSON: %v (%s)", i, err, line)
		}
	}
}
