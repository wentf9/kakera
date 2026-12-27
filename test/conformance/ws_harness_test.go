package conformance

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

type wsNotification struct {
	Method string
	GID    string
	Raw    []byte
}

type wsClient struct {
	t      *testing.T
	conn   *websocket.Conn
	notifs []wsNotification
}

func (e *conformanceEnv) dialWS(ctx context.Context) *wsClient {
	e.t.Helper()
	conn, resp, err := websocket.Dial(ctx, e.wsURL(), &websocket.DialOptions{
		HTTPClient: e.httpClient,
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		e.t.Fatalf("websocket.Dial(%s): %v", e.wsURL(), err)
	}
	return &wsClient{t: e.t, conn: conn}
}

func (c *wsClient) roundTrip(ctx context.Context, payload any) []byte {
	c.t.Helper()
	raw, err := jsonv2.Marshal(payload)
	if err != nil {
		c.t.Fatalf("ws marshal: %v", err)
	}
	if err := c.conn.Write(ctx, websocket.MessageText, raw); err != nil {
		c.t.Fatalf("ws write: %v", err)
	}
	for {
		_, msg, err := c.conn.Read(ctx)
		if err != nil {
			c.t.Fatalf("ws read: %v", err)
		}
		notif, err := parseWSNotificationFrame(msg)
		if err != nil {
			c.t.Fatalf("invalid ws frame: %v", err)
		}
		if notif != nil {
			c.notifs = append(c.notifs, *notif)
			continue
		}
		return msg
	}
}

func (c *wsClient) readNotification(ctx context.Context) wsNotification {
	c.t.Helper()
	if len(c.notifs) > 0 {
		out := c.notifs[0]
		c.notifs = c.notifs[1:]
		return out
	}
	_, msg, err := c.conn.Read(ctx)
	if err != nil {
		c.t.Fatalf("ws read notification: %v", err)
	}
	notif, err := parseWSNotificationFrame(msg)
	if err != nil {
		c.t.Fatalf("invalid ws notification frame: %v", err)
	}
	if notif == nil {
		c.t.Fatalf("expected server-pushed notification without \"id\" field, got RPC frame: %s", string(msg))
	}
	return *notif
}

func (c *wsClient) expectNotification(ctx context.Context, wantMethod, wantGID string) wsNotification {
	c.t.Helper()
	notif := c.readNotification(ctx)
	if notif.Method != wantMethod || notif.GID != wantGID {
		c.t.Fatalf("ws notification = (%q, %q), want (%q, %q); raw=%s",
			notif.Method, notif.GID, wantMethod, wantGID, string(notif.Raw))
	}
	return notif
}

func (c *wsClient) close() {
	if c == nil || c.conn == nil {
		return
	}
	_ = c.conn.Close(websocket.StatusNormalClosure, "conformance test done")
}

func callWSRPC[T any](ctx context.Context, ws *wsClient, secretToken string, id any, method string, params ...any) T {
	ws.t.Helper()
	allParams := make([]any, 0, len(params)+1)
	if secretToken != "" && strings.HasPrefix(method, "aria2.") {
		allParams = append(allParams, "token:"+secretToken)
	}
	allParams = append(allParams, params...)
	msg := ws.roundTrip(ctx, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  allParams,
	})
	var env rpcEnvelope
	if err := jsonv2.Unmarshal(msg, &env); err != nil {
		ws.t.Fatalf("ws %s unmarshal envelope: %v (msg=%s)", method, err, string(msg))
	}
	if env.Error != nil {
		ws.t.Fatalf("ws %s unexpected RPC error: %+v", method, env.Error)
	}
	var out T
	if err := jsonv2.Unmarshal(env.Result, &out); err != nil {
		ws.t.Fatalf("ws %s unmarshal result %s: %v", method, string(env.Result), err)
	}
	return out
}

func callWSRPCExpectError(ctx context.Context, ws *wsClient, id any, method string, params ...any) rpcErrObj {
	ws.t.Helper()
	msg := ws.roundTrip(ctx, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	var env rpcEnvelope
	if err := jsonv2.Unmarshal(msg, &env); err != nil {
		ws.t.Fatalf("ws %s unmarshal error envelope: %v (msg=%s)", method, err, string(msg))
	}
	if env.Error == nil {
		ws.t.Fatalf("ws %s expected RPC error, got success result=%s", method, string(env.Result))
	}
	return *env.Error
}

func parseWSNotificationFrame(msg []byte) (*wsNotification, error) {
	var raw map[string]jsontext.Value
	if err := jsonv2.Unmarshal(msg, &raw); err != nil {
		return nil, fmt.Errorf("unmarshal ws frame %q: %w", string(msg), err)
	}
	if _, hasID := raw["id"]; hasID {
		return nil, nil
	}
	ver, err := decodeJSONStringErr(raw["jsonrpc"])
	if err != nil {
		return nil, fmt.Errorf("notification jsonrpc field (raw=%s): %w", string(msg), err)
	}
	if ver != "2.0" {
		return nil, fmt.Errorf("notification jsonrpc = %q, want \"2.0\" (raw=%s)", ver, string(msg))
	}
	method, err := decodeJSONStringErr(raw["method"])
	if err != nil {
		return nil, fmt.Errorf("notification method field (raw=%s): %w", string(msg), err)
	}
	if method == "" {
		return nil, fmt.Errorf("notification missing method (raw=%s)", string(msg))
	}
	gid, err := parseNotificationGIDParam(raw["params"], msg)
	if err != nil {
		return nil, err
	}
	return &wsNotification{
		Method: method,
		GID:    gid,
		Raw:    slices.Clone(msg),
	}, nil
}

func parseNotificationGIDParam(paramsRaw jsontext.Value, fullMsg []byte) (string, error) {
	if paramsRaw.Kind() != '[' {
		return "", fmt.Errorf("notification params must be JSON array, got %s (raw=%s)", string(paramsRaw), string(fullMsg))
	}
	var params []map[string]jsontext.Value
	if err := jsonv2.Unmarshal(paramsRaw, &params); err != nil {
		return "", fmt.Errorf("notification params decode %s: %w", string(paramsRaw), err)
	}
	if len(params) != 1 || len(params[0]) != 1 {
		return "", fmt.Errorf("notification params must be 1-element [{\"gid\": ...}], got %s", string(paramsRaw))
	}
	gid, err := decodeJSONStringErr(params[0]["gid"])
	if err != nil {
		return "", fmt.Errorf("notification gid field (raw=%s): %w", string(fullMsg), err)
	}
	if !isLowerHex16(gid) {
		return "", fmt.Errorf("notification gid %q is not 16 lowercase hex chars (raw=%s)", gid, string(fullMsg))
	}
	return gid, nil
}

func decodeJSONStringErr(raw jsontext.Value) (string, error) {
	if raw.Kind() != '"' {
		return "", fmt.Errorf("expected JSON string token, got %q (%s)", raw.Kind(), string(raw))
	}
	var s string
	if err := jsonv2.Unmarshal(raw, &s); err != nil {
		return "", err
	}
	return s, nil
}

func isLowerHex16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
