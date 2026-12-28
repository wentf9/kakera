package cli

import (
	"encoding"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
)

//kakera:failclosed
type LogFormat uint8

const (
	LogFormatInvalid LogFormat = iota
	LogFormatText
	LogFormatJSON
)

func (f LogFormat) IsValid() bool {
	switch f {
	case LogFormatText, LogFormatJSON:
		return true
	default:
		return false
	}
}

func (f LogFormat) String() string {
	switch f {
	case LogFormatText:
		return "text"
	case LogFormatJSON:
		return "json"
	default:
		return "invalid"
	}
}

func ParseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("%w: unsupported log level %q (want debug, info, warn, or error)", ErrInvalidLogConfig, redact.Text(raw))
	}
}

func ParseLogFormat(raw string) (LogFormat, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "text":
		return LogFormatText, nil
	case "json":
		return LogFormatJSON, nil
	default:
		return LogFormatInvalid, fmt.Errorf("%w: unsupported log format %q (want text or json)", ErrInvalidLogConfig, redact.Text(raw))
	}
}

func NewLogger(w io.Writer, level slog.Level, format LogFormat) (*slog.Logger, *slog.LevelVar, error) {
	levelVar := new(slog.LevelVar)
	levelVar.Set(level)
	handler, err := newLogHandler(w, levelVar, format)
	if err != nil {
		return nil, nil, err
	}
	return slog.New(handler), levelVar, nil
}

func validateLogFormat(format LogFormat) error {
	if !format.IsValid() {
		return fmt.Errorf("%w: invalid log format %q", ErrInvalidLogConfig, format.String())
	}
	return nil
}

func newLogHandler(w io.Writer, levelVar *slog.LevelVar, format LogFormat) (slog.Handler, error) {
	if w == nil {
		return nil, fmt.Errorf("%w: nil log writer", ErrInvalidLogConfig)
	}
	if err := validateLogFormat(format); err != nil {
		return nil, err
	}
	opts := &slog.HandlerOptions{
		Level:       levelVar,
		ReplaceAttr: redactLogAttr,
	}
	switch format {
	case LogFormatText:
		return slog.NewTextHandler(w, opts), nil
	case LogFormatJSON:
		return slog.NewJSONHandler(w, opts), nil
	default:
		return nil, fmt.Errorf("%w: invalid log format %q", ErrInvalidLogConfig, format.String())
	}
}

func canonicalLogLevel(level slog.Level) string {
	switch {
	case level <= slog.LevelDebug:
		return "debug"
	case level < slog.LevelWarn:
		return "info"
	case level < slog.LevelError:
		return "warn"
	default:
		return "error"
	}
}

func redactLogAttr(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 && (a.Key == slog.TimeKey || a.Key == slog.LevelKey || a.Key == slog.SourceKey) {
		return a
	}
	a.Value = redactLogValue(a.Key, a.Value)
	return a
}

func redactLogValue(key string, val slog.Value) slog.Value {
	val = val.Resolve()
	if val.Kind() == slog.KindGroup {
		attrs := val.Group()
		out := make([]slog.Attr, len(attrs))
		for i, child := range attrs {
			out[i] = slog.Attr{
				Key:   child.Key,
				Value: redactLogValue(child.Key, child.Value),
			}
		}
		return slog.GroupValue(out...)
	}
	if isSensitiveAttrKey(key) {
		return slog.StringValue(redact.Placeholder)
	}
	switch val.Kind() {
	case slog.KindString:
		return slog.StringValue(redactStringAttr(key, val.String()))
	case slog.KindAny:
		return redactAnyValue(val)
	default:
		return val
	}
}

func redactStringAttr(key, s string) string {
	if isProxyAttrKey(key) && s != "" && !strings.ContainsAny(s, " \t\r\n") {
		return redact.Text(redact.ProxyURL(s))
	}
	return redact.Text(s)
}

func redactAnyValue(val slog.Value) slog.Value {
	raw := val.Any()
	if raw == nil {
		return val
	}
	switch v := raw.(type) {
	case slog.Level, *slog.Source:
		return val
	case *secret.Box, secret.Box:
		return slog.StringValue(redact.Placeholder)
	case error:
		return slog.StringValue(safeRedactError(v))
	case []byte:
		return slog.StringValue(redact.Text(string(v)))
	case []string:
		return slog.AnyValue(redactStringSlice(v))
	case map[string][]string:
		return slog.AnyValue(redact.Headers(v))
	case map[string]string:
		return slog.AnyValue(redactStringMap(v))
	case fmt.Stringer:
		return slog.StringValue(redact.Text(safeStringer(v)))
	case encoding.TextMarshaler:
		return slog.StringValue(safeRedactTextMarshaler(v))
	default:
		return val
	}
}

func redactStringSlice(in []string) []string {
	if in == nil {
		return nil
	}
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = redact.Text(s)
	}
	return out
}

func redactStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		if isSensitiveAttrKey(k) {
			out[k] = redact.Placeholder
		} else {
			out[k] = redactStringAttr(k, v)
		}
	}
	return out
}

func isSensitiveAttrKey(key string) bool {
	if redact.IsSensitiveHeader(key) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "passkey",
		"token", "access_token", "access-token", "refresh_token", "refresh-token",
		"id_token", "id-token", "auth_token", "auth-token", "security_token", "security-token",
		"api_key", "api-key", "apikey", "access_key", "access-key", "secret_key", "secret-key",
		"secret", "client_secret", "client-secret", "rpc_secret", "rpc-secret",
		"password", "passwd", "pwd",
		"credential", "credentials",
		"jwt":
		return true
	default:
		return false
	}
}

func isProxyAttrKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "proxy", "proxy_override", "proxy-override", "proxy_url", "proxy-url",
		// Defensive log redaction for legacy or config proxy attribute names.
		"all_proxy", "all-proxy":
		return true
	default:
		return false
	}
}

func safeRedactError(err error) (out string) {
	defer func() {
		if recover() != nil {
			out = "<nil>"
		}
	}()
	return redact.Error(err)
}

func safeStringer(s fmt.Stringer) (out string) {
	defer func() {
		if recover() != nil {
			out = "<nil>"
		}
	}()
	return s.String()
}

func safeRedactTextMarshaler(m encoding.TextMarshaler) (out string) {
	defer func() {
		if recover() != nil {
			out = "<nil>"
		}
	}()
	b, err := m.MarshalText()
	if err != nil {
		return redact.Error(err)
	}
	return redact.Text(string(b))
}
