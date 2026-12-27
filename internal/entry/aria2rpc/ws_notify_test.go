package aria2rpc

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/internal/entry/compat"
	"go.uber.org/goleak"
)

func mustTestEventMeta(t *testing.T, seq uint64) events.EventMeta {
	t.Helper()
	meta, err := events.NewEventMeta(seq, time.Unix(1700000000+int64(seq), 0).UTC())
	if err != nil {
		t.Fatalf("NewEventMeta(%d): %v", seq, err)
	}
	return meta
}

func startTestWSServer(t *testing.T, h *Handler) (wsURL string, httpAddr string, cleanup func()) {
	t.Helper()
	ts := httptest.NewServer(h)
	ws := "ws" + strings.TrimPrefix(ts.URL, "http") + "/jsonrpc"
	addr := strings.TrimPrefix(ts.URL, "http://")
	return ws, addr, func() {
		_ = h.Shutdown(context.Background())
		ts.Close()
	}
}

func readWSNotification(t *testing.T, ctx context.Context, conn *websocket.Conn) (method, gid string) {
	t.Helper()
	_, msg, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("ws Read notification: %v", err)
	}
	var raw map[string]jsontext.Value
	if err := jsonv2.Unmarshal(msg, &raw); err != nil {
		t.Fatalf("unmarshal raw notification %s: %v", string(msg), err)
	}
	if _, hasID := raw["id"]; hasID {
		t.Fatalf("WebSocket notification must omit \"id\" field, got: %s", string(msg))
	}
	var notif rpcNotification
	if err := jsonv2.Unmarshal(msg, &notif); err != nil {
		t.Fatalf("unmarshal rpcNotification %s: %v", string(msg), err)
	}
	if notif.JSONRPC != jsonRPCVersion {
		t.Fatalf("notification jsonrpc = %q, want %q", notif.JSONRPC, jsonRPCVersion)
	}
	return notif.Method, notif.Params[0].GID
}

func syncWSConnected(t *testing.T, ctx context.Context, conn *websocket.Conn) {
	t.Helper()
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":"sync","method":"aria2.getVersion"}`)); err != nil {
		t.Fatalf("sync write: %v", err)
	}
	_, msg, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(msg), `"sync"`) {
		t.Fatalf("sync read = (%q, %v)", string(msg), err)
	}
}

func TestWSNotify_AllSixLifecycleNotificationsAndNoDuplicates(t *testing.T) {
	defer goleak.VerifyNone(t)

	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 128})
	if err != nil {
		t.Fatalf("NewSystemBus: %v", err)
	}
	defer bus.Close()

	fb := newFakeBackend(t)
	fb.bus = bus
	h, err := newHandlerWithBackend(Config{CORSAllowOrigin: DefaultCORSAllowOrigin}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	wsURL, _, cleanup := startTestWSServer(t, h)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c1 := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = c1.CloseNow() }()
	c2 := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = c2.CloseNow() }()

	syncWSConnected(t, ctx, c1)
	syncWSConnected(t, ctx, c2)

	id := mustParseTestTaskID(t, "0123456789abcdef")

	var seq uint64
	nextMeta := func() events.EventMeta {
		seq++
		return mustTestEventMeta(t, seq)
	}
	publish := func(ev events.Event, evErr error) {
		t.Helper()
		if evErr != nil {
			t.Fatalf("construct event: %v", evErr)
		}
		if err := bus.Publish(ev); err != nil {
			t.Fatalf("bus.Publish: %v", err)
		}
	}

	publish(events.NewTaskAdded(nextMeta(), id, task.ProtocolHTTP))
	publish(events.NewTaskStateChanged(nextMeta(), id, task.StateResolving, task.StateActive))
	publish(events.NewTaskProgressUpdated(nextMeta(), id, events.ProgressSnapshot{TotalLength: 100, CompletedLength: 50}))
	publish(events.NewGlobalConfigChanged(nextMeta(), []string{"download.split"}))
	publish(events.NewGlobalStatUpdated(nextMeta(), events.GlobalStat{NumActive: 1}))

	publish(events.NewTaskStateChangedWithProtocol(nextMeta(), id, task.StatePending, task.StateResolving, task.ProtocolHTTP))
	publish(events.NewTaskStateChangedWithProtocol(nextMeta(), id, task.StateActive, task.StatePaused, task.ProtocolHTTP))
	publish(events.NewTaskStateChangedWithProtocol(nextMeta(), id, task.StateActive, task.StateRemoved, task.ProtocolHTTP))
	publish(events.NewTaskRemoved(nextMeta(), id))
	publish(events.NewTaskStateChangedWithProtocol(nextMeta(), id, task.StateCompleted, task.StateRemoved, task.ProtocolHTTP))
	publish(events.NewTaskStateChangedWithProtocol(nextMeta(), id, task.StateError, task.StateRemoved, task.ProtocolHTTP))
	publish(events.NewTaskStateChangedWithProtocol(nextMeta(), id, task.StateFinalizing, task.StateCompleted, task.ProtocolHTTP))
	publish(events.NewTaskCompleted(nextMeta(), id))
	publish(events.NewTaskStateChangedWithProtocol(nextMeta(), id, task.StateFinalizing, task.StateSeeding, task.ProtocolBitTorrent))
	publish(events.NewTaskStateChangedWithProtocol(nextMeta(), id, task.StateSeeding, task.StateCompleted, task.ProtocolBitTorrent))
	publish(events.NewTaskStateChangedWithProtocol(nextMeta(), id, task.StateFinalizing, task.StateCompleted, task.ProtocolBitTorrent))
	publish(events.NewTaskStateChangedWithProtocol(nextMeta(), id, task.StateActive, task.StateError, task.ProtocolHTTP))
	publish(events.NewTaskErrored(nextMeta(), id, task.ErrorNotFound, "not found"))
	publish(events.NewTaskStateChangedWithProtocol(nextMeta(), id, task.StatePending, task.StateSeeding, task.ProtocolBitTorrent))
	publish(events.NewTaskStateChanged(nextMeta(), id, task.StateActive, task.StateVerifying))
	publish(events.NewTaskStateChanged(nextMeta(), id, task.StateVerifying, task.StateFinalizing))

	wantMethods := []string{
		"aria2.onDownloadStart",
		"aria2.onDownloadPause",
		"aria2.onDownloadStop",
		"aria2.onDownloadComplete",
		"aria2.onBtDownloadComplete",
		"aria2.onDownloadComplete",
		"aria2.onBtDownloadComplete",
		"aria2.onDownloadComplete",
		"aria2.onDownloadError",
		"aria2.onDownloadStart",
	}

	for ci, conn := range []*websocket.Conn{c1, c2} {
		for i, want := range wantMethods {
			gotMethod, gotGID := readWSNotification(t, ctx, conn)
			if gotMethod != want || gotGID != id.String() {
				t.Fatalf("client %d notif[%d] = (%q, %q), want (%q, %q)", ci, i, gotMethod, gotGID, want, id.String())
			}
		}
		syncWSConnected(t, ctx, conn)
	}
}

func TestWSNotify_HandlerMountedOnHTTPServer(t *testing.T) {
	defer goleak.VerifyNone(t)

	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 64})
	if err != nil {
		t.Fatalf("NewSystemBus: %v", err)
	}
	defer bus.Close()

	fb := newFakeBackend(t)
	fb.bus = bus
	h, err := newHandlerWithBackend(Config{CORSAllowOrigin: DefaultCORSAllowOrigin}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	wsURL, _, cleanup := startTestWSServer(t, h)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = conn.CloseNow() }()
	syncWSConnected(t, ctx, conn)

	id := mustParseTestTaskID(t, "7edcba9876543210")
	ev, err := events.NewTaskStateChanged(mustTestEventMeta(t, 1), id, task.StateFinalizing, task.StateCompleted)
	if err != nil {
		t.Fatalf("NewTaskStateChanged: %v", err)
	}
	if err := bus.Publish(ev); err != nil {
		t.Fatalf("bus.Publish: %v", err)
	}
	method, gotGID := readWSNotification(t, ctx, conn)
	if method != "aria2.onDownloadComplete" || gotGID != id.String() {
		t.Fatalf("handler notification = (%q, %q), want (aria2.onDownloadComplete, %q)", method, gotGID, id.String())
	}
}

func TestWSNotify_SlowClientIsolationAndNonBlockingDrop(t *testing.T) {
	defer goleak.VerifyNone(t)

	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 256})
	if err != nil {
		t.Fatalf("NewSystemBus: %v", err)
	}
	defer bus.Close()

	fb := newFakeBackend(t)
	fb.bus = bus
	h, err := newHandlerWithBackend(Config{CORSAllowOrigin: DefaultCORSAllowOrigin}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	wsURL, _, cleanup := startTestWSServer(t, h)
	defer cleanup()

	slowWriteEntered := make(chan struct{})
	slowClient := newWSClient(nil, true)
	var slowWrites atomic.Int64
	slowClient.writeFn = func(wCtx context.Context, _ []byte) error {
		if slowWrites.Add(1) == 1 {
			close(slowWriteEntered)
		}
		<-wCtx.Done()
		return wCtx.Err()
	}
	if !h.registerWSConn(slowClient) {
		t.Fatal("failed to register slow client")
	}
	if err := h.wsNursery.Go(func(wCtx context.Context) error {
		defer h.unregisterWSConn(slowClient)
		defer slowClient.stop()
		slowClient.runWriter(wCtx)
		return nil
	}); err != nil {
		t.Fatalf("spawn slow writer: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	fastConn := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = fastConn.CloseNow() }()
	syncWSConnected(t, ctx, fastConn)

	publishAndExpectStartBatch(t, ctx, bus, fastConn, slowWriteEntered, 1, 1)
	publishAndExpectStartBatch(t, ctx, bus, fastConn, nil, 2, 51)
	publishAndExpectStartBatch(t, ctx, bus, fastConn, nil, 52, 101)
	if slowWrites.Load() != 1 {
		t.Fatalf("slow client writes = %d, want 1 (still stalled on first write)", slowWrites.Load())
	}
	if qLen := len(slowClient.notifyCh); qLen != wsOutboundQueueSize {
		t.Fatalf("slow client queued notifications = %d, want full cap %d (excess dropped non-blocking)", qLen, wsOutboundQueueSize)
	}
}

func publishAndExpectStartBatch(
	t *testing.T,
	ctx context.Context,
	bus *events.SystemBus,
	fastConn *websocket.Conn,
	waitFirst <-chan struct{},
	startID, endID int,
) {
	t.Helper()
	for i := startID; i <= endID; i++ {
		id := task.TaskID(i)
		ev, err := events.NewTaskStateChanged(mustTestEventMeta(t, uint64(i)), id, task.StatePending, task.StateResolving)
		if err != nil {
			t.Fatalf("NewTaskStateChanged: %v", err)
		}
		if err := bus.Publish(ev); err != nil {
			t.Fatalf("bus.Publish(%d): %v", i, err)
		}
		if waitFirst != nil && i == startID {
			select {
			case <-waitFirst:
			case <-ctx.Done():
				t.Fatal("slow writer never entered first write")
			}
		}
	}
	for i := startID; i <= endID; i++ {
		wantID := task.TaskID(i)
		method, gotGID := readWSNotification(t, ctx, fastConn)
		if method != "aria2.onDownloadStart" || gotGID != wantID.String() {
			t.Fatalf("fast client notif[%d] = (%q, %q), want (aria2.onDownloadStart, %q)", i, method, gotGID, wantID.String())
		}
	}
}

func TestWSNotify_ConcurrentRPCRepliesAndPushSerialization(t *testing.T) {
	defer goleak.VerifyNone(t)

	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 256})
	if err != nil {
		t.Fatalf("NewSystemBus: %v", err)
	}
	defer bus.Close()

	fb := newFakeBackend(t)
	fb.bus = bus
	h, err := newHandlerWithBackend(Config{
		CORSAllowOrigin: DefaultCORSAllowOrigin,
		BuildVersion:    "1.37.0-race",
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	wsURL, _, cleanup := startTestWSServer(t, h)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = conn.CloseNow() }()
	syncWSConnected(t, ctx, conn)

	const rpcCount = 40
	const eventCount = 40
	if err := conc.RunWait(ctx, func(rCtx context.Context, n *conc.Nursery) error {
		if err := n.Go(func(context.Context) error {
			return publishPausedBurst(t, bus, eventCount)
		}); err != nil {
			return err
		}
		if err := n.Go(func(wCtx context.Context) error {
			return sendVersionRPCBurst(wCtx, conn, rpcCount)
		}); err != nil {
			return err
		}
		return readMixedRPCAndNotifications(t, rCtx, conn, rpcCount, eventCount)
	}); err != nil {
		t.Fatalf("concurrent RPC + push test failed: %v", err)
	}
}

func publishPausedBurst(t *testing.T, bus *events.SystemBus, count int) error {
	for i := 1; i <= count; i++ {
		ev, err := events.NewTaskStateChanged(mustTestEventMeta(t, uint64(i)), task.TaskID(i), task.StateActive, task.StatePaused)
		if err != nil {
			return err
		}
		_ = bus.Publish(ev)
	}
	return nil
}

func sendVersionRPCBurst(ctx context.Context, conn *websocket.Conn, count int) error {
	for i := range count {
		req := `{"jsonrpc":"2.0","id":"r-` + strconv.Itoa(i) + `","method":"aria2.getVersion"}`
		if err := conn.Write(ctx, websocket.MessageText, []byte(req)); err != nil {
			return err
		}
	}
	return nil
}

func readMixedRPCAndNotifications(t *testing.T, ctx context.Context, conn *websocket.Conn, wantRPCs, wantNotifs int) error {
	gotRPCIDs := make(map[string]bool, wantRPCs)
	gotNotifs := 0
	for len(gotRPCIDs) < wantRPCs || gotNotifs < wantNotifs {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		var raw map[string]jsontext.Value
		if err := jsonv2.Unmarshal(msg, &raw); err != nil {
			t.Errorf("corrupted/interleaved WS frame %q: %v", string(msg), err)
			return err
		}
		if idRaw, hasID := raw["id"]; hasID {
			var id string
			if err := jsonv2.Unmarshal(idRaw, &id); err != nil {
				return err
			}
			gotRPCIDs[id] = true
			continue
		}
		var notif rpcNotification
		if err := jsonv2.Unmarshal(msg, &notif); err != nil {
			return err
		}
		if notif.Method != "aria2.onDownloadPause" {
			t.Errorf("unexpected notification method %q", notif.Method)
		}
		gotNotifs++
	}
	return nil
}

func TestWSNotify_ShutdownOverWebSocketFlushesOKBeforeClose(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("graceful", func(t *testing.T) {
		runWSShutdownCase(t, "aria2.shutdown", false)
	})
	t.Run("force", func(t *testing.T) {
		runWSShutdownCase(t, "aria2.forceShutdown", true)
	})
	t.Run("disabled_by_default_rejects_over_ws", func(t *testing.T) {
		runWSShutdownDisabledCase(t)
	})
}

func runWSShutdownCase(t *testing.T, method string, wantForce bool) {
	t.Helper()
	fb := newFakeBackend(t)
	shutdownReqCh := make(chan bool, 1)
	h, err := newHandlerWithBackend(Config{
		CORSAllowOrigin: DefaultCORSAllowOrigin,
		AllowShutdown:   true,
		OnShutdown: func(force bool) {
			shutdownReqCh <- force
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	wsURL, _, cleanup := startTestWSServer(t, h)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsConn := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = wsConn.CloseNow() }()

	if err := conc.RunWait(ctx, func(rCtx context.Context, n *conc.Nursery) error {
		if err := n.Go(func(sCtx context.Context) error {
			return awaitShutdownSignalAndStop(t, sCtx, h, shutdownReqCh, wantForce)
		}); err != nil {
			return err
		}
		return sendAndVerifyWSShutdownOK(t, rCtx, wsConn, method)
	}); err != nil {
		t.Fatalf("WS %s flow failed: %v", method, err)
	}
}

func runWSShutdownDisabledCase(t *testing.T) {
	t.Helper()
	fb := newFakeBackend(t)
	var fired atomic.Bool
	h, err := newHandlerWithBackend(Config{
		CORSAllowOrigin: DefaultCORSAllowOrigin,
		OnShutdown: func(bool) {
			fired.Store(true)
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	wsURL, _, cleanup := startTestWSServer(t, h)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsConn := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = wsConn.CloseNow() }()

	if err := wsConn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":"sd-deny","method":"aria2.shutdown"}`)); err != nil {
		t.Fatalf("ws write shutdown: %v", err)
	}
	_, msg, err := wsConn.Read(ctx)
	if err != nil {
		t.Fatalf("ws read shutdown: %v", err)
	}
	_, rpcErr := decodeRPCError(t, msg)
	if rpcErr.Code != CodeAria2Unauthorized || rpcErr.Message != "Unauthorized" {
		t.Fatalf("WS shutdown when AllowShutdown=false got %+v, want Unauthorized", rpcErr)
	}
	if fired.Load() {
		t.Fatal("OnShutdown unexpectedly fired when AllowShutdown=false")
	}
}

func awaitShutdownSignalAndStop(t *testing.T, ctx context.Context, h *Handler, ch <-chan bool, wantForce bool) error {
	select {
	case forced := <-ch:
		if forced != wantForce {
			t.Errorf("OnShutdown force = %v, want %v", forced, wantForce)
		}
		return h.Shutdown(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func sendAndVerifyWSShutdownOK(t *testing.T, ctx context.Context, conn *websocket.Conn, method string) error {
	req := `{"jsonrpc":"2.0","id":"sd-ws","method":"` + method + `"}`
	if err := conn.Write(ctx, websocket.MessageText, []byte(req)); err != nil {
		return err
	}
	_, msg, err := conn.Read(ctx)
	if err != nil {
		return err
	}
	var resp struct {
		ID     string `json:"id"`
		Result string `json:"result"`
	}
	if err := jsonv2.Unmarshal(msg, &resp); err != nil || resp.ID != "sd-ws" || resp.Result != "OK" {
		t.Errorf("WS %s response = %s (err=%v), want id=sd-ws result=OK", method, string(msg), err)
	}
	_, _, _ = conn.Read(ctx)
	return nil
}

func TestWSNotify_FailClosedAuthGate(t *testing.T) {
	defer goleak.VerifyNone(t)

	bus, err := events.NewSystemBus(events.SystemBusConfig{DefaultSubscriberBuffer: 64})
	if err != nil {
		t.Fatalf("NewSystemBus: %v", err)
	}
	defer bus.Close()

	fb := newFakeBackend(t)
	fb.bus = bus
	h, err := newHandlerWithBackend(Config{
		Credentials:     compat.Credentials{Password: secret.New("ws-gate-secret")},
		CORSAllowOrigin: DefaultCORSAllowOrigin,
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	wsURL, _, cleanup := startTestWSServer(t, h)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	canaryConn := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = canaryConn.CloseNow() }()
	wsCallExpectID(t, ctx, canaryConn, "canary-auth", `{"jsonrpc":"2.0","id":"canary-auth","method":"aria2.getVersion","params":["token:ws-gate-secret"]}`)

	directConn := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = directConn.CloseNow() }()
	outerMCConn := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = outerMCConn.CloseNow() }()
	innerMCConn := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = innerMCConn.CloseNow() }()

	wsCallExpectID(t, ctx, directConn, "pre-list", `{"jsonrpc":"2.0","id":"pre-list","method":"system.listMethods"}`)
	wsCallExpectID(t, ctx, directConn, "bad-tok", `{"jsonrpc":"2.0","id":"bad-tok","method":"aria2.getVersion","params":["token:WRONG-SECRET"]}`)
	wsCallExpectID(t, ctx, outerMCConn, "bad-mc", `{"jsonrpc":"2.0","id":"bad-mc","method":"system.multicall","params":["token:WRONG-OUTER",[]]}`)

	id1 := mustParseTestTaskID(t, "1111111111111111")
	ev1, err := events.NewTaskStateChanged(mustTestEventMeta(t, 1), id1, task.StatePending, task.StateResolving)
	if err != nil {
		t.Fatalf("NewTaskStateChanged: %v", err)
	}
	if err := bus.Publish(ev1); err != nil {
		t.Fatalf("bus.Publish(ev1): %v", err)
	}
	if m, g := readWSNotification(t, ctx, canaryConn); m != notifyDownloadStart || g != id1.String() {
		t.Fatalf("canary got (%q, %q), want (%q, %q)", m, g, notifyDownloadStart, id1.String())
	}

	wsCallExpectID(t, ctx, directConn, "auth-1", `{"jsonrpc":"2.0","id":"auth-1","method":"aria2.getVersion","params":["token:ws-gate-secret"]}`)
	wsCallExpectID(t, ctx, outerMCConn, "auth-2", `{"jsonrpc":"2.0","id":"auth-2","method":"system.multicall","params":["token:ws-gate-secret",[]]}`)
	wsCallExpectID(t, ctx, innerMCConn, "auth-3", `{"jsonrpc":"2.0","id":"auth-3","method":"system.multicall","params":[[{"methodName":"aria2.getVersion","params":["token:ws-gate-secret"]}]]}`)

	id2 := mustParseTestTaskID(t, "2222222222222222")
	ev2, err := events.NewTaskStateChangedWithProtocol(mustTestEventMeta(t, 2), id2, task.StateFinalizing, task.StateCompleted, task.ProtocolHTTP)
	if err != nil {
		t.Fatalf("NewTaskStateChangedWithProtocol: %v", err)
	}
	if err := bus.Publish(ev2); err != nil {
		t.Fatalf("bus.Publish(ev2): %v", err)
	}
	for i, conn := range []*websocket.Conn{canaryConn, directConn, outerMCConn, innerMCConn} {
		method, gotGID := readWSNotification(t, ctx, conn)
		if method != notifyDownloadComplete || gotGID != id2.String() {
			t.Fatalf("authed client %d got (%q, %q), want (%q, %q)", i, method, gotGID, notifyDownloadComplete, id2.String())
		}
	}
}

func wsCallExpectID(t *testing.T, ctx context.Context, conn *websocket.Conn, wantID, reqJSON string) {
	t.Helper()
	if err := conn.Write(ctx, websocket.MessageText, []byte(reqJSON)); err != nil {
		t.Fatalf("ws write %s: %v", wantID, err)
	}
	_, msg, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("ws read %s: %v", wantID, err)
	}
	var env struct {
		ID string `json:"id"`
	}
	if err := jsonv2.Unmarshal(msg, &env); err != nil || env.ID != wantID {
		t.Fatalf("expected RPC reply id=%q (no leaked notification), got %s (err=%v)", wantID, string(msg), err)
	}
}

func TestHandler_OnShutdownReentrantAndCoalescing(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("reentrant-shutdown-no-deadlock", runReentrantShutdownSubtest)
	t.Run("coalesce-batch-and-force-escalation", runCoalesceShutdownSubtest)
}

func runReentrantShutdownSubtest(t *testing.T) {
	fb := newFakeBackend(t)
	cbDone := make(chan error, 1)
	var h *Handler
	var err error
	h, err = newHandlerWithBackend(Config{
		CORSAllowOrigin: DefaultCORSAllowOrigin,
		AllowShutdown:   true,
		OnShutdown: func(bool) {
			cbDone <- h.Shutdown(context.Background())
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	wsURL, _, cleanup := startTestWSServer(t, h)
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsConn := dialTestWS(t, ctx, wsURL, nil)
	defer func() { _ = wsConn.CloseNow() }()

	start := time.Now()
	if err := wsConn.Write(ctx, websocket.MessageText, []byte(`{"jsonrpc":"2.0","id":"re","method":"aria2.shutdown"}`)); err != nil {
		t.Fatalf("WS write shutdown: %v", err)
	}
	_, msg, err := wsConn.Read(ctx)
	if err != nil || !strings.Contains(string(msg), `"OK"`) {
		t.Fatalf("WS shutdown reply = (%q, %v), want OK", string(msg), err)
	}
	_, _, _ = wsConn.Read(ctx)
	select {
	case shutErr := <-cbDone:
		if shutErr != nil {
			t.Fatalf("re-entrant h.Shutdown error: %v", shutErr)
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("re-entrant shutdown took %v, expected <200ms", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("deadlock: re-entrant h.Shutdown inside OnShutdown timed out")
	}
}

func runCoalesceShutdownSubtest(t *testing.T) {
	fb := newFakeBackend(t)
	var softCount, forceCount atomic.Int32
	cbCh := make(chan bool, 16)
	h, err := newHandlerWithBackend(Config{
		AllowShutdown: true,
		OnShutdown: func(force bool) {
			if force {
				forceCount.Add(1)
			} else {
				softCount.Add(1)
			}
			cbCh <- force
		},
	}, fb)
	if err != nil {
		t.Fatalf("newHandlerWithBackend: %v", err)
	}
	defer func() { _ = h.Shutdown(context.Background()) }()

	rec := postJSONRPC(t, h, buildShutdownBatchJSON("aria2.shutdown", 10))
	if rec.Code != 200 {
		t.Fatalf("batch soft shutdown HTTP status = %d", rec.Code)
	}
	if got := waitBoolChan(t, cbCh); got {
		t.Fatal("first coalesced callback had force=true, want false")
	}
	_ = mustCallRPCOK[string](t, h, "aria2.shutdown", `[]`)

	recForce := postJSONRPC(t, h, buildShutdownBatchJSON("aria2.forceShutdown", 5))
	if recForce.Code != 200 {
		t.Fatalf("batch force shutdown HTTP status = %d", recForce.Code)
	}
	if got := waitBoolChan(t, cbCh); !got {
		t.Fatal("escalated callback had force=false, want true")
	}
	_ = mustCallRPCOK[string](t, h, "aria2.forceShutdown", `[]`)
	_ = mustCallRPCOK[string](t, h, "aria2.shutdown", `[]`)

	if err := h.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if softCount.Load() != 1 || forceCount.Load() != 1 {
		t.Fatalf("callback counts = (soft=%d, force=%d), want (1, 1)", softCount.Load(), forceCount.Load())
	}
}

func buildShutdownBatchJSON(method string, count int) string {
	var b strings.Builder
	b.WriteByte('[')
	for i := range count {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"jsonrpc":"2.0","id":"s-`)
		b.WriteString(strconv.Itoa(i))
		b.WriteString(`","method":"`)
		b.WriteString(method)
		b.WriteString(`"}`)
	}
	b.WriteByte(']')
	return b.String()
}

func waitBoolChan(t *testing.T, ch <-chan bool) bool {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnShutdown callback")
		return false
	}
}
