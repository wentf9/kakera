package http

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	nethttp "net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/quic-go/quic-go/http3"
)

const (
	maxHTTP3PoolSize             = 8
	maxHTTP3CooldownEntries      = 256
	defaultHTTP3HandshakeTimeout = 2 * time.Second
	defaultHTTP3IdleTimeout      = 30 * time.Second
)

var errHTTP3Disabled = errors.New("http: http3 disabled")

type http3Key struct {
	skipVerifyTLS  bool
	connectTimeout time.Duration
}

type http3Entry struct {
	transport *http3.Transport
	lastUsed  int64
	refs      atomic.Int64
	retired   atomic.Bool
	closed    atomic.Bool
	closeOnce sync.Once
}

func (e *http3Entry) closeTransport() {
	e.closeOnce.Do(func() {
		if e.transport != nil {
			_ = e.transport.Close()
		}
		e.closed.Store(true)
	})
}

func (e *http3Entry) release() {
	if e.refs.Add(-1) == 0 && e.retired.Load() {
		e.closeTransport()
	}
}

func (e *http3Entry) forceClose() {
	e.retired.Store(true)
	e.closeTransport()
}

type http3BodyReleaser struct {
	io.ReadCloser
	entry     *http3Entry
	closeOnce sync.Once
}

func (b *http3BodyReleaser) Close() error {
	var err error
	b.closeOnce.Do(func() {
		if b.ReadCloser != nil {
			err = b.ReadCloser.Close()
		}
		if b.entry != nil {
			b.entry.release()
		}
	})
	return err
}

func (f *Fetcher) roundTripHTTP3(
	req *nethttp.Request,
	skipVerifyTLS bool,
	connectTimeout time.Duration,
) (*nethttp.Response, error) {
	entry, err := f.acquireHTTP3Transport(skipVerifyTLS, connectTimeout)
	if err != nil {
		return nil, err
	}

	h3Req := req.Clone(req.Context())
	resp, err := entry.transport.RoundTrip(h3Req)
	if err != nil {
		entry.release()
		return nil, err
	}
	if resp != nil && resp.Body != nil {
		resp.Body = &http3BodyReleaser{
			ReadCloser: resp.Body,
			entry:      entry,
		}
		return resp, nil
	}
	entry.release()
	return resp, nil
}

func (f *Fetcher) acquireHTTP3Transport(
	skipVerifyTLS bool,
	connectTimeout time.Duration,
) (*http3Entry, error) {
	key := http3Key{
		skipVerifyTLS:  skipVerifyTLS,
		connectTimeout: connectTimeout,
	}

	var evicted *http3Entry
	f.h3PoolMu.Lock()
	if f.closed.Load() {
		f.h3PoolMu.Unlock()
		return nil, ErrFetcherClosed
	}
	if !f.enableHTTP3.Load() {
		f.h3PoolMu.Unlock()
		return nil, errHTTP3Disabled
	}
	if existing, ok := f.h3Pool[key]; ok {
		f.h3PoolSeq++
		existing.lastUsed = f.h3PoolSeq
		existing.refs.Add(1)
		f.h3PoolMu.Unlock()
		return existing, nil
	}

	tr := f.buildHTTP3Transport(skipVerifyTLS, connectTimeout)
	f.h3PoolSeq++
	entry := &http3Entry{
		transport: tr,
		lastUsed:  f.h3PoolSeq,
	}
	entry.refs.Store(1)
	if len(f.h3Pool) >= maxHTTP3PoolSize {
		evicted = f.evictOldestHTTP3Locked()
	}
	f.h3Pool[key] = entry
	f.h3PoolMu.Unlock()

	if evicted != nil && evicted.refs.Load() == 0 {
		evicted.closeTransport()
	}
	return entry, nil
}

func (f *Fetcher) evictOldestHTTP3Locked() *http3Entry {
	var oldestKey http3Key
	var oldest *http3Entry
	for k, e := range f.h3Pool {
		if oldest == nil || e.lastUsed < oldest.lastUsed {
			oldestKey = k
			oldest = e
		}
	}
	if oldest != nil {
		oldest.retired.Store(true)
		delete(f.h3Pool, oldestKey)
		f.pruneRetiredHTTP3Locked()
		if oldest.refs.Load() > 0 {
			f.h3Retired = append(f.h3Retired, oldest)
		}
	}
	return oldest
}

func (f *Fetcher) pruneRetiredHTTP3Locked() {
	kept := f.h3Retired[:0]
	for _, prev := range f.h3Retired {
		if !prev.closed.Load() {
			kept = append(kept, prev)
		}
	}
	clear(f.h3Retired[len(kept):])
	f.h3Retired = kept
}

func (f *Fetcher) drainHTTP3PoolLocked() (toClose, active []*http3Entry) {
	f.pruneRetiredHTTP3Locked()
	for k, e := range f.h3Pool {
		// Dekker pair with http3Entry.release (refs.Add(-1) then retired.Load) prevents missed close on concurrent retirement.
		e.retired.Store(true)
		delete(f.h3Pool, k)
		if e.refs.Load() == 0 {
			toClose = append(toClose, e)
		} else {
			f.h3Retired = append(f.h3Retired, e)
			active = append(active, e)
		}
	}
	return toClose, active
}

func finishRetireHTTP3(toClose, active []*http3Entry) {
	for _, e := range toClose {
		e.closeTransport()
	}
	for _, e := range active {
		if e.transport != nil && !e.closed.Load() {
			e.transport.CloseIdleConnections()
		}
	}
}

func (f *Fetcher) retireHTTP3Transports() {
	f.h3PoolMu.Lock()
	if f.closed.Load() {
		f.h3PoolMu.Unlock()
		return
	}
	toClose, active := f.drainHTTP3PoolLocked()
	f.h3PoolMu.Unlock()

	finishRetireHTTP3(toClose, active)
}

func (f *Fetcher) closeHTTP3Transports() {
	f.h3PoolMu.Lock()
	entries := make([]*http3Entry, 0, len(f.h3Pool)+len(f.h3Retired))
	for k, e := range f.h3Pool {
		entries = append(entries, e)
		delete(f.h3Pool, k)
	}
	entries = append(entries, f.h3Retired...)
	f.h3Retired = nil
	f.h3PoolMu.Unlock()

	for _, e := range entries {
		e.forceClose()
	}
}

func http3AuthorityKey(req *nethttp.Request) string {
	if req == nil || req.URL == nil {
		return ""
	}
	host, port := canonicalHostPort(req.URL)
	if host == "" || port == "" {
		return ""
	}
	return net.JoinHostPort(host, port)
}

func (f *Fetcher) isHTTP3InCooldownAt(authority string, now time.Time) bool {
	inCooldown, _ := f.checkHTTP3CooldownAt(authority, now)
	return inCooldown
}

func (f *Fetcher) checkHTTP3Cooldown(authority string) (bool, uint64) {
	return f.checkHTTP3CooldownAt(authority, time.Now())
}

func (f *Fetcher) checkHTTP3CooldownAt(authority string, now time.Time) (bool, uint64) {
	if authority == "" || f.cfg.HTTP3Cooldown <= 0 {
		return false, 0
	}
	f.h3CooldownMu.Lock()
	defer f.h3CooldownMu.Unlock()
	gen := f.h3CooldownGen
	if len(f.h3Cooldown) == 0 {
		return false, gen
	}
	expiresAt, ok := f.h3Cooldown[authority]
	if !ok {
		return false, gen
	}
	if !now.Before(expiresAt) {
		delete(f.h3Cooldown, authority)
		return false, gen
	}
	return true, gen
}

func (f *Fetcher) recordHTTP3FailureAt(authority string, now time.Time) {
	if authority == "" || f.cfg.HTTP3Cooldown <= 0 || f.closed.Load() || !f.enableHTTP3.Load() {
		return
	}
	f.h3CooldownMu.Lock()
	defer f.h3CooldownMu.Unlock()
	if f.closed.Load() || !f.enableHTTP3.Load() {
		return
	}
	f.recordHTTP3FailureLocked(authority, now)
}

func (f *Fetcher) recordHTTP3FailureForGen(authority string, gen uint64) {
	f.recordHTTP3FailureAtForGen(authority, time.Now(), gen)
}

func (f *Fetcher) recordHTTP3FailureAtForGen(authority string, now time.Time, gen uint64) {
	if authority == "" || f.cfg.HTTP3Cooldown <= 0 || f.closed.Load() || !f.enableHTTP3.Load() {
		return
	}
	f.h3CooldownMu.Lock()
	defer f.h3CooldownMu.Unlock()
	if f.closed.Load() || !f.enableHTTP3.Load() || gen != f.h3CooldownGen {
		return
	}
	f.recordHTTP3FailureLocked(authority, now)
}

func (f *Fetcher) recordHTTP3FailureLocked(authority string, now time.Time) {
	if f.h3Cooldown == nil {
		f.h3Cooldown = make(map[string]time.Time)
	}
	if _, exists := f.h3Cooldown[authority]; !exists && len(f.h3Cooldown) >= maxHTTP3CooldownEntries {
		f.evictHTTP3CooldownLocked(now)
	}
	f.h3Cooldown[authority] = now.Add(f.cfg.HTTP3Cooldown)
}

func (f *Fetcher) evictHTTP3CooldownLocked(now time.Time) {
	for k, exp := range f.h3Cooldown {
		if !now.Before(exp) {
			delete(f.h3Cooldown, k)
		}
	}
	if len(f.h3Cooldown) < maxHTTP3CooldownEntries {
		return
	}
	var oldestKey string
	var oldestExp time.Time
	first := true
	for k, exp := range f.h3Cooldown {
		if first || exp.Before(oldestExp) {
			oldestKey = k
			oldestExp = exp
			first = false
		}
	}
	if !first {
		delete(f.h3Cooldown, oldestKey)
	}
}

func (f *Fetcher) clearHTTP3Cooldown() {
	f.h3CooldownMu.Lock()
	clear(f.h3Cooldown)
	f.h3Cooldown = nil
	f.h3CooldownGen++
	f.h3CooldownMu.Unlock()
}

func (f *Fetcher) buildHTTP3Transport(skipVerifyTLS bool, connectTimeout time.Duration) *http3.Transport {
	handshakeTimeout := defaultHTTP3HandshakeTimeout
	if connectTimeout > 0 && connectTimeout < handshakeTimeout {
		handshakeTimeout = connectTimeout
	}
	tr := &http3.Transport{
		TLSClientConfig: f.cloneHTTP3TLSConfig(skipVerifyTLS),
		QUICConfig: &quic.Config{
			HandshakeIdleTimeout: handshakeTimeout,
			MaxIdleTimeout:       defaultHTTP3IdleTimeout,
		},
		DisableCompression: true,
	}
	if f.dns != nil {
		tr.Dial = f.makeHTTP3Dial(handshakeTimeout)
	}
	return tr
}

func (f *Fetcher) cloneHTTP3TLSConfig(skipVerifyTLS bool) *tls.Config {
	cfg := f.cloneTLSConfig(skipVerifyTLS)
	if cfg == nil {
		cfg = &tls.Config{MinVersion: tls.VersionTLS12}
	} else if cfg.MinVersion < tls.VersionTLS12 {
		cfg.MinVersion = tls.VersionTLS12
	}
	return cfg
}

func (f *Fetcher) makeHTTP3Dial(
	dialTimeout time.Duration,
) func(ctx context.Context, addr string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
	return func(ctx context.Context, addr string, tlsCfg *tls.Config, cfg *quic.Config) (*quic.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
		defer cancel()

		if _, parseErr := netip.ParseAddr(host); parseErr == nil {
			return quic.DialAddr(dialCtx, addr, tlsCfg, cfg)
		}

		addrs, err := f.dns.LookupIPAddr(dialCtx, host)
		if err != nil {
			return nil, err
		}
		dialTLS := tlsCfg
		if dialTLS != nil && dialTLS.ServerName == "" {
			dialTLS = dialTLS.Clone()
			dialTLS.ServerName = host
		}

		var lastErr error
		for _, ip := range addrs {
			if !ip.IsValid() {
				continue
			}
			if err := dialCtx.Err(); err != nil {
				return nil, err
			}
			conn, dialErr := quic.DialAddr(dialCtx, net.JoinHostPort(ip.String(), port), dialTLS, cfg)
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, &net.DNSError{Err: "no valid addresses resolved", Name: host, IsNotFound: true}
	}
}
