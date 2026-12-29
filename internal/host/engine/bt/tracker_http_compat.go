package bt

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anacrolix/torrent/bencode"
	trHttp "github.com/anacrolix/torrent/tracker/http"
)

const (
	trackerCompatHostPrefix     = "r"
	trackerCompatHostSuffix     = ".kakera-tracker-compat.invalid"
	trackerCompatErrIDHeader    = "X-Kakera-Tracker-Compat-Err-ID"
	trackerCompatErrIDCtxMarker = "ctx"
)

var errTrackerCompatStaleRequest = errors.New("tracker compat request state missing or canceled")

// normalizeHTTPTrackerResponse rewrites known non-standard empty-peer bencode values returned by some
// public HTTP/HTTPS trackers (empty dict "peers: de" or empty list/dict "peers6: le/de") into
// canonical empty compact strings ("0:") while preserving all other fields byte-for-byte.
// Non-dict, malformed, standard, or non-empty malformed peer fields are returned untouched (fail-closed).
func normalizeHTTPTrackerResponse(body []byte) []byte {
	if len(body) == 0 || body[0] != 'd' {
		return body
	}
	var dict map[string]bencode.Bytes
	if err := bencode.Unmarshal(body, &dict); err != nil {
		var trailing bencode.ErrUnusedTrailingBytes
		if !errors.As(err, &trailing) {
			return body
		}
	}
	changed := false
	if rawPeers, ok := dict["peers"]; ok && bytes.Equal(rawPeers, []byte("de")) {
		dict["peers"] = bencode.Bytes("0:")
		changed = true
	}
	if rawPeers6, ok := dict["peers6"]; ok && (bytes.Equal(rawPeers6, []byte("le")) || bytes.Equal(rawPeers6, []byte("de"))) {
		dict["peers6"] = bencode.Bytes("0:")
		changed = true
	}
	if !changed {
		return body
	}
	encoded, err := bencode.Marshal(dict)
	if err != nil {
		return body
	}
	return encoded
}

type pendingTrackerOutcome struct {
	raw         []byte
	err         error
	stopCleanup func() bool
}

// trackerHTTPCompatBridge hooks into anacrolix/torrent's HTTP/HTTPS tracker client (HttpRequestDirector,
// HTTPProxy, TrackerDialContext) without spawning extra goroutines or opening loopback sockets so
// HTTP 200 tracker responses pass through normalizeHTTPTrackerResponse while preserving real TLS,
// DefaultCheckRedirect, response-size limits, and native error URLs.
type trackerHTTPCompatBridge struct {
	client *http.Client
	dialer net.Dialer

	mu      sync.Mutex
	closed  bool
	nextID  uint64
	pending map[uint64]pendingTrackerOutcome
}

func newTrackerHTTPCompatBridge(skipVerifyTLS bool) *trackerHTTPCompatBridge {
	transport := &http.Transport{DisableKeepAlives: true}
	if skipVerifyTLS {
		transport.TLSClientConfig = &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true,
		}
	}
	return &trackerHTTPCompatBridge{
		client: &http.Client{
			CheckRedirect: trHttp.DefaultCheckRedirect,
			Transport:     transport,
		},
		pending: make(map[uint64]pendingTrackerOutcome),
	}
}

func (b *trackerHTTPCompatBridge) DirectRequest(req *http.Request) error {
	if b == nil || req == nil || req.URL == nil {
		return nil
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil
	}
	if b.isClosed() {
		setTrackerCompatErrHeader(req, trackerCompatErrIDCtxMarker)
		return nil
	}

	upstreamReq, err := http.NewRequestWithContext(req.Context(), req.Method, req.URL.String(), nil)
	if err != nil {
		b.stashError(req, err)
		return nil
	}
	upstreamReq.Header = req.Header.Clone()
	upstreamReq.Header.Del(trackerCompatErrIDHeader)
	if req.Host != "" {
		upstreamReq.Host = req.Host
	}

	resp, err := b.client.Do(upstreamReq)
	if err != nil {
		b.stashError(req, unwrapURLError(err))
		return nil
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, trHttp.DefaultMaxResponseBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		b.stashError(req, readErr)
		return nil
	}

	if resp.StatusCode == http.StatusOK && int64(len(body)) <= trHttp.DefaultMaxResponseBytes {
		body = normalizeHTTPTrackerResponse(body)
	}
	if ctx := req.Context(); ctx != nil && ctx.Err() != nil {
		setTrackerCompatErrHeader(req, trackerCompatErrIDCtxMarker)
		return nil
	}
	id, err := b.stash(req.Context(), pendingTrackerOutcome{
		raw: formatSyntheticHTTPResponse(resp.StatusCode, resp.Status, body),
	})
	if err != nil {
		setTrackerCompatErrHeader(req, trackerCompatErrIDCtxMarker)
		return nil
	}
	req.URL = &url.URL{
		Scheme: "http",
		Host:   formatTrackerCompatHost(id),
		Path:   "/announce",
	}
	return nil
}

func (b *trackerHTTPCompatBridge) Proxy(req *http.Request) (*url.URL, error) {
	if b == nil || req == nil {
		return nil, nil
	}
	idStr := req.Header.Get(trackerCompatErrIDHeader)
	if idStr == "" {
		return nil, nil
	}
	req.Header.Del(trackerCompatErrIDHeader)
	if idStr == trackerCompatErrIDCtxMarker {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, context.Canceled
	}
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil {
		return nil, errTrackerCompatStaleRequest
	}
	if out, ok := b.pop(id); ok && out.err != nil {
		return nil, out.err
	}
	if ctxErr := req.Context().Err(); ctxErr != nil {
		return nil, ctxErr
	}
	return nil, errTrackerCompatStaleRequest
}

func (b *trackerHTTPCompatBridge) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if b == nil {
		return nil, errTrackerCompatStaleRequest
	}
	id, err := parseTrackerCompatAddr(addr)
	if err != nil {
		return nil, err
	}
	if id == 0 {
		return b.dialer.DialContext(ctx, network, addr)
	}
	out, found := b.pop(id)
	if !found || len(out.raw) == 0 {
		if ctx != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
		}
		return nil, errTrackerCompatStaleRequest
	}
	return newStaticRespConn(out.raw), nil
}

func (b *trackerHTTPCompatBridge) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.closed = true
	stops := make([]func() bool, 0, len(b.pending))
	for _, entry := range b.pending {
		if entry.stopCleanup != nil {
			stops = append(stops, entry.stopCleanup)
		}
	}
	clear(b.pending)
	b.mu.Unlock()

	for _, stop := range stops {
		stop()
	}
	if b.client != nil {
		b.client.CloseIdleConnections()
	}
}

func (b *trackerHTTPCompatBridge) isClosed() bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	return closed
}

func (b *trackerHTTPCompatBridge) stash(ctx context.Context, out pendingTrackerOutcome) (uint64, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, errTrackerCompatStaleRequest
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			b.mu.Unlock()
			return 0, err
		}
	}
	if b.pending == nil {
		b.pending = make(map[uint64]pendingTrackerOutcome)
	}
	b.nextID++
	id := b.nextID
	if ctx != nil && ctx.Done() != nil {
		out.stopCleanup = context.AfterFunc(ctx, func() { b.drop(id) })
	}
	b.pending[id] = out
	b.mu.Unlock()
	return id, nil
}

func (b *trackerHTTPCompatBridge) stashError(req *http.Request, err error) {
	if ctx := req.Context(); ctx != nil && ctx.Err() != nil {
		setTrackerCompatErrHeader(req, trackerCompatErrIDCtxMarker)
		return
	}
	id, stashErr := b.stash(req.Context(), pendingTrackerOutcome{err: err})
	if stashErr != nil {
		setTrackerCompatErrHeader(req, trackerCompatErrIDCtxMarker)
		return
	}
	setTrackerCompatErrHeader(req, strconv.FormatUint(id, 10))
}

func setTrackerCompatErrHeader(req *http.Request, val string) {
	if req == nil {
		return
	}
	if req.Header == nil {
		req.Header = make(http.Header)
	}
	req.Header.Set(trackerCompatErrIDHeader, val)
}

func (b *trackerHTTPCompatBridge) pop(id uint64) (pendingTrackerOutcome, bool) {
	b.mu.Lock()
	entry, ok := b.pending[id]
	if ok {
		delete(b.pending, id)
	}
	b.mu.Unlock()
	if ok && entry.stopCleanup != nil {
		entry.stopCleanup()
	}
	return entry, ok
}

func (b *trackerHTTPCompatBridge) drop(id uint64) {
	b.mu.Lock()
	delete(b.pending, id)
	b.mu.Unlock()
}

func unwrapURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		return urlErr.Err
	}
	return err
}

func formatTrackerCompatHost(id uint64) string {
	return trackerCompatHostPrefix + strconv.FormatUint(id, 10) + trackerCompatHostSuffix
}

func parseTrackerCompatAddr(addr string) (uint64, error) {
	if strings.HasPrefix(addr, "[") {
		return 0, nil
	}
	host, _, _ := strings.Cut(addr, ":")
	host = strings.ToLower(host)
	if !strings.HasPrefix(host, trackerCompatHostPrefix) || !strings.HasSuffix(host, trackerCompatHostSuffix) {
		return 0, nil
	}
	numStr := host[len(trackerCompatHostPrefix) : len(host)-len(trackerCompatHostSuffix)]
	id, err := strconv.ParseUint(numStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid tracker compat host %q: %w", addr, err)
	}
	if id == 0 {
		return 0, errTrackerCompatStaleRequest
	}
	return id, nil
}

func formatSyntheticHTTPResponse(statusCode int, status string, body []byte) []byte {
	codePrefix := strconv.Itoa(statusCode)
	statusLine := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(status, "\r", ""), "\n", ""))
	if statusLine == "" || !strings.HasPrefix(statusLine, codePrefix) {
		if text := http.StatusText(statusCode); text != "" {
			statusLine = codePrefix + " " + text
		} else {
			statusLine = codePrefix + " "
		}
	} else if !strings.Contains(statusLine, " ") {
		statusLine += " "
	}
	var buf bytes.Buffer
	buf.Grow(len(statusLine) + len(body) + 64)
	_, _ = fmt.Fprintf(&buf, "HTTP/1.1 %s\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", statusLine, len(body))
	_, _ = buf.Write(body)
	return buf.Bytes()
}

// staticRespConn serves a pre-formatted HTTP/1.1 response only after the HTTP request headers
// terminate (\r\n\r\n), preventing net/http.Transport's readLoop from seeing unsolicited bytes.
type staticRespConn struct {
	mu        sync.Mutex
	reader    *bytes.Reader
	reqReady  chan struct{}
	closedCh  chan struct{}
	crlfState uint8
	reqDone   bool
	closed    bool
}

func newStaticRespConn(raw []byte) *staticRespConn {
	return &staticRespConn{
		reader:   bytes.NewReader(raw),
		reqReady: make(chan struct{}),
		closedCh: make(chan struct{}),
	}
}

func (c *staticRespConn) Read(p []byte) (int, error) {
	select {
	case <-c.closedCh:
		return 0, net.ErrClosed
	case <-c.reqReady:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	return c.reader.Read(p)
}

func (c *staticRespConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	if !c.reqDone {
		for _, b := range p {
			c.crlfState = advanceHeaderEndState(c.crlfState, b)
			if c.crlfState == 4 {
				c.reqDone = true
				close(c.reqReady)
				break
			}
		}
	}
	return len(p), nil
}

func advanceHeaderEndState(state, b byte) byte {
	switch state {
	case 0:
		if b == '\r' {
			return 1
		}
	case 1:
		if b == '\n' {
			return 2
		}
		if b == '\r' {
			return 1
		}
	case 2:
		if b == '\r' {
			return 3
		}
	case 3:
		if b == '\n' {
			return 4
		}
		if b == '\r' {
			return 1
		}
	}
	return 0
}

func (c *staticRespConn) Close() error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		close(c.closedCh)
	}
	c.mu.Unlock()
	return nil
}

func (c *staticRespConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 80}
}

func (c *staticRespConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 80}
}

func (c *staticRespConn) SetDeadline(time.Time) error      { return nil }
func (c *staticRespConn) SetReadDeadline(time.Time) error  { return nil }
func (c *staticRespConn) SetWriteDeadline(time.Time) error { return nil }
