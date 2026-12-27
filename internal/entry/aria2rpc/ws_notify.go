package aria2rpc

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/engine"
	"github.com/wentf9/kakera/core/events"
)

const (
	wsOutboundQueueSize = 64
	wsWriteTimeout      = 5 * time.Second
)

const (
	notifyBtDownloadComplete = "aria2.onBtDownloadComplete"
	notifyDownloadComplete   = "aria2.onDownloadComplete"
	notifyDownloadError      = "aria2.onDownloadError"
	notifyDownloadPause      = "aria2.onDownloadPause"
	notifyDownloadStart      = "aria2.onDownloadStart"
	notifyDownloadStop       = "aria2.onDownloadStop"
)

type rpcNotification struct {
	JSONRPC string                `json:"jsonrpc"`
	Method  string                `json:"method"`
	Params  [1]rpcNotificationArg `json:"params"`
}

type rpcNotificationArg struct {
	GID string `json:"gid"`
}

type wsRespMsg struct {
	payload []byte
	errCh   chan error
}

type wsClient struct {
	conn     *websocket.Conn
	respCh   chan wsRespMsg
	notifyCh chan []byte
	done     chan struct{}
	stopOnce sync.Once
	authed   atomic.Bool
	writeFn  func(ctx context.Context, payload []byte) error
}

func newWSClient(conn *websocket.Conn, authed bool) *wsClient {
	c := &wsClient{
		conn:     conn,
		respCh:   make(chan wsRespMsg),
		notifyCh: make(chan []byte, wsOutboundQueueSize),
		done:     make(chan struct{}),
	}
	c.authed.Store(authed)
	return c
}

func (c *wsClient) markAuthed() {
	c.authed.Store(true)
}

func (c *wsClient) stop() {
	c.stopOnce.Do(func() {
		close(c.done)
	})
}

func (c *wsClient) closeOnWriteErr() {
	c.stop()
	if c.conn != nil {
		_ = c.conn.CloseNow()
	}
}

func (c *wsClient) tryEnqueueNotification(payload []byte) bool {
	select {
	case <-c.done:
		return false
	default:
	}
	select {
	case c.notifyCh <- payload:
		return true
	case <-c.done:
		return false
	default:
		return false
	}
}

func (c *wsClient) sendResponse(ctx context.Context, payload []byte) error {
	errCh := make(chan error, 1)
	select {
	case c.respCh <- wsRespMsg{payload: payload, errCh: errCh}:
	case <-c.done:
		return context.Canceled
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-errCh:
		return err
	case <-c.done:
		return context.Canceled
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *wsClient) writeFrame(ctx context.Context, payload []byte) error {
	if c.writeFn != nil {
		return c.writeFn(ctx, payload)
	}
	writeCtx, cancel := context.WithTimeout(ctx, wsWriteTimeout)
	defer cancel()
	return c.conn.Write(writeCtx, websocket.MessageText, payload)
}

func (c *wsClient) runWriter(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case req := <-c.respCh:
			err := c.writeFrame(ctx, req.payload)
			req.errCh <- err
			if err != nil {
				c.closeOnWriteErr()
				return
			}
			continue
		default:
		}

		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case req := <-c.respCh:
			err := c.writeFrame(ctx, req.payload)
			req.errCh <- err
			if err != nil {
				c.closeOnWriteErr()
				return
			}
		case notif := <-c.notifyCh:
			if !c.authed.Load() {
				continue
			}
			if err := c.writeFrame(ctx, notif); err != nil {
				c.closeOnWriteErr()
				return
			}
		}
	}
}

func (h *Handler) serveWSConn(ctx context.Context, client *wsClient) {
	defer func() {
		client.stop()
		if client.conn != nil {
			_ = client.conn.CloseNow()
		}
	}()
	_ = conc.RunScoped(ctx, func(cCtx context.Context, n *conc.Nursery) error {
		if err := n.Go(func(wCtx context.Context) error {
			defer client.stop()
			client.runWriter(wCtx)
			return nil
		}); err != nil {
			return err
		}
		h.runWSReader(cCtx, client)
		client.stop()
		return nil
	})
}

func (h *Handler) runWSReader(ctx context.Context, client *wsClient) {
	for {
		msgType, payload, err := client.conn.Read(ctx)
		if err != nil {
			return
		}
		if msgType != websocket.MessageText && msgType != websocket.MessageBinary {
			continue
		}
		res := h.handlePayloadWithHooks(ctx, payload, client.markAuthed)
		if len(res.body) > 0 {
			if err := client.sendResponse(ctx, res.body); err != nil {
				return
			}
		}
		h.firePostWriteHooks(res.hooks)
	}
}

func (h *Handler) ensureEventBroadcaster() {
	h.eventSubMu.Lock()
	defer h.eventSubMu.Unlock()

	h.mu.Lock()
	closed := h.closed
	already := h.broadcasterStarted
	h.mu.Unlock()
	if closed || already {
		return
	}

	sub, err := h.backend.SubscribeEvents(h.wsNursery.Context())
	if err != nil {
		if !errors.Is(err, engine.ErrEngineClosed) && !errors.Is(err, context.Canceled) {
			h.logger.Warn("aria2rpc event bus subscribe failed", slog.String("error", redact.Error(err)))
		}
		return
	}
	if sub == nil {
		h.mu.Lock()
		h.broadcasterStarted = true
		h.mu.Unlock()
		return
	}

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		sub.Close()
		return
	}
	h.eventSub = sub
	h.broadcasterStarted = true
	h.mu.Unlock()

	if err := h.wsNursery.Go(func(ctx context.Context) error {
		h.runEventBroadcaster(ctx, sub)
		return nil
	}); err != nil {
		h.mu.Lock()
		if h.eventSub == sub {
			h.eventSub = nil
			h.broadcasterStarted = false
		}
		h.mu.Unlock()
		sub.Close()
	}
}

func (h *Handler) runEventBroadcaster(ctx context.Context, sub *events.SystemSubscription) {
	defer sub.Close()
	for {
		ev, ok, err := sub.Next(ctx)
		if err != nil || !ok {
			return
		}
		if dropped := sub.DrainDroppedDelta(); dropped > 0 {
			h.logger.Debug("aria2rpc event bus dropped notifications", slog.Uint64("dropped", dropped))
		}
		methods, gidStr, matched := mapEventToNotifications(ev)
		if !matched {
			continue
		}
		for _, method := range methods {
			payload, marshalErr := jsonv2.Marshal(rpcNotification{
				JSONRPC: jsonRPCVersion,
				Method:  method,
				Params:  [1]rpcNotificationArg{{GID: gidStr}},
			})
			if marshalErr != nil {
				continue
			}
			h.broadcastNotification(payload)
		}
	}
}

func (h *Handler) broadcastNotification(payload []byte) {
	h.mu.Lock()
	if h.closed || len(h.activeWS) == 0 {
		h.mu.Unlock()
		return
	}
	clients := make([]*wsClient, 0, len(h.activeWS))
	for c := range h.activeWS {
		if c.authed.Load() {
			clients = append(clients, c)
		}
	}
	h.mu.Unlock()

	for _, c := range clients {
		if !c.tryEnqueueNotification(payload) {
			h.logger.Debug("aria2rpc websocket notification dropped for slow client")
		}
	}
}

func mapEventToNotifications(ev events.Event) (methods []string, gid string, ok bool) {
	if ev == nil || !ev.IsValid() {
		return nil, "", false
	}
	switch e := ev.(type) {
	case *events.TaskStateChanged:
		if !e.TaskID().IsValid() {
			return nil, "", false
		}
		methods = mapStateTransitionToNotification(e)
		if len(methods) == 0 {
			return nil, "", false
		}
		return methods, e.TaskID().String(), true
	case *events.TaskAdded,
		*events.TaskProgressUpdated,
		*events.TaskCompleted,
		*events.TaskErrored,
		*events.TaskRemoved,
		*events.GlobalConfigChanged,
		*events.GlobalStatUpdated:
		return nil, "", false
	default:
		return nil, "", false
	}
}

func mapStateTransitionToNotification(ev *events.TaskStateChanged) []string {
	if ev == nil || !ev.IsValid() {
		return nil
	}
	from, to := ev.From(), ev.To()
	switch to {
	case task.StateResolving:
		if from == task.StatePending {
			return []string{notifyDownloadStart}
		}
		return nil
	case task.StateSeeding:
		if from == task.StatePending {
			return []string{notifyDownloadStart}
		}
		if from == task.StateFinalizing {
			return []string{notifyBtDownloadComplete}
		}
		return nil
	case task.StatePaused:
		return []string{notifyDownloadPause}
	case task.StateRemoved:
		if from.IsValid() && !from.IsTerminal() {
			return []string{notifyDownloadStop}
		}
		return nil
	case task.StateCompleted:
		if from == task.StateFinalizing && ev.Protocol() == task.ProtocolBitTorrent {
			return []string{notifyBtDownloadComplete, notifyDownloadComplete}
		}
		return []string{notifyDownloadComplete}
	case task.StateError:
		return []string{notifyDownloadError}
	case task.StateInvalid, task.StatePending, task.StateActive, task.StateVerifying, task.StateFinalizing:
		return nil
	default:
		return nil
	}
}

func (h *Handler) wsAcceptOptionsForRequest(r *http.Request) (*websocket.AcceptOptions, error) {
	origin := h.corsOrigin()
	if origin == "" {
		return nil, nil
	}
	if origin == "*" {
		return &websocket.AcceptOptions{InsecureSkipVerify: true}, nil
	}
	if !strings.Contains(origin, "://") {
		return &websocket.AcceptOptions{OriginPatterns: []string{origin}}, nil
	}
	allowed, err := parseExplicitOrigin(origin)
	if err != nil {
		return nil, err
	}
	reqOrigin := r.Header.Get("Origin")
	if reqOrigin == "" {
		return &websocket.AcceptOptions{OriginPatterns: []string{escapeOriginPatternHost(allowed.Host)}}, nil
	}
	parsedReq, err := parseExplicitOrigin(reqOrigin)
	if err != nil {
		return nil, err
	}
	if isSameOriginRequest(r, parsedReq) {
		return nil, nil
	}
	if !strings.EqualFold(parsedReq.Scheme, allowed.Scheme) {
		return nil, errors.New("websocket origin scheme mismatch")
	}
	return &websocket.AcceptOptions{OriginPatterns: []string{escapeOriginPatternHost(allowed.Host)}}, nil
}

func parseExplicitOrigin(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("invalid origin URL")
	}
	if !strings.EqualFold(u.Scheme, "http") && !strings.EqualFold(u.Scheme, "https") {
		return nil, errors.New("unsupported origin scheme")
	}
	return u, nil
}

func isSameOriginRequest(r *http.Request, origin *url.URL) bool {
	if !strings.EqualFold(origin.Host, r.Host) {
		return false
	}
	wantScheme := "http"
	if r.TLS != nil {
		wantScheme = "https"
	}
	return strings.EqualFold(origin.Scheme, wantScheme)
}

func escapeOriginPatternHost(host string) string {
	var b strings.Builder
	b.Grow(len(host))
	for i := range len(host) {
		switch host[i] {
		case '\\', '*', '?', '[':
			b.WriteByte('\\')
		}
		b.WriteByte(host[i])
	}
	return b.String()
}
