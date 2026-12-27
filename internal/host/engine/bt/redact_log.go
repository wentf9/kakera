package bt

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/wentf9/kakera/core/domain/redact"
)

var _ slog.Handler = (*redactingHandler)(nil)

type redactingHandler struct {
	next slog.Handler
}

func newRedactedLogger(base *slog.Logger) *slog.Logger {
	if base == nil {
		return slog.New(slog.DiscardHandler)
	}
	return slog.New(&redactingHandler{next: base.Handler()})
}

func (h *redactingHandler) Enabled(ctx context.Context, level slog.Level) bool {
	if h == nil || h.next == nil {
		return false
	}
	return h.next.Enabled(ctx, level)
}

func (h *redactingHandler) Handle(ctx context.Context, r slog.Record) error {
	if h == nil || h.next == nil {
		return nil
	}
	clean := slog.NewRecord(r.Time, r.Level, redact.Text(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		clean.AddAttrs(redactAttr(a))
		return true
	})
	return h.next.Handle(ctx, clean)
}

func (h *redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if h == nil || h.next == nil {
		return slog.DiscardHandler
	}
	clean := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		clean[i] = redactAttr(a)
	}
	return &redactingHandler{next: h.next.WithAttrs(clean)}
}

func (h *redactingHandler) WithGroup(name string) slog.Handler {
	if h == nil || h.next == nil {
		return slog.DiscardHandler
	}
	return &redactingHandler{next: h.next.WithGroup(name)}
}

func redactAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	if isFullyRedactedAttrKey(a.Key) {
		return slog.String(a.Key, redact.Placeholder)
	}
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, redactStringForKey(a.Key, v.String()))
	case slog.KindGroup:
		group := v.Group()
		out := make([]slog.Attr, len(group))
		for i, ga := range group {
			out[i] = redactAttr(ga)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(out...)}
	case slog.KindAny:
		return redactAnyAttr(a.Key, v.Any())
	default:
		return slog.Attr{Key: a.Key, Value: v}
	}
}

func redactAnyAttr(key string, val any) slog.Attr {
	switch x := val.(type) {
	case nil:
		return slog.Attr{Key: key, Value: slog.AnyValue(nil)}
	case error:
		return slog.String(key, redact.Error(x))
	case fmt.Stringer:
		return slog.String(key, redactStringForKey(key, x.String()))
	default:
		return slog.String(key, redactStringForKey(key, fmt.Sprint(x)))
	}
}

func isFullyRedactedAttrKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	if redact.IsSensitiveQueryParam(lower) || redact.IsSensitiveHeader(lower) {
		return true
	}
	return slices.Contains([]string{
		"rpc-secret", "rpc_secret", "passkey", "password", "passwd", "secret", "token",
	}, lower)
}

func redactStringForKey(key, val string) string {
	lower := strings.ToLower(strings.TrimSpace(key))
	if strings.Contains(lower, "url") || strings.Contains(lower, "uri") || strings.Contains(lower, "tracker") {
		return redact.URL(val)
	}
	return redact.Text(val)
}
