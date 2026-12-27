package http

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	nethttp "net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
)

type transportKey struct {
	kind           ports.ProxyKind
	address        string
	username       string
	authDigest     [32]byte
	hasPassword    bool
	skipVerifyTLS  bool
	connectTimeout time.Duration
}

type transportEntry struct {
	transport *nethttp.Transport
	lastUsed  int64
	refs      atomic.Int64
	retired   atomic.Bool
}

func (e *transportEntry) release() {
	if e.refs.Add(-1) == 0 && e.retired.Load() {
		if e.transport != nil {
			e.transport.CloseIdleConnections()
		}
	}
}

func (e *transportEntry) finishRetire() {
	if e.transport != nil {
		e.transport.CloseIdleConnections()
	}
}

type transportBodyReleaser struct {
	io.ReadCloser
	entry     *transportEntry
	closeOnce sync.Once
}

func (b *transportBodyReleaser) Close() error {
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

type routingRoundTripper struct {
	fetcher               *Fetcher
	override              ports.ProxyTarget
	skipVerifyTLS         bool
	connectTimeout        time.Duration
	disableHTTP3          bool
	forceIdentityEncoding bool
	applySubscriptionAuth bool
}

func (rt *routingRoundTripper) RoundTrip(req *nethttp.Request) (*nethttp.Response, error) {
	if err := rt.fetcher.checkUsable(); err != nil {
		return nil, err
	}
	req = rt.prepareRequest(req)

	if rt.canUseFastPath() {
		return rt.fetcher.baseTransport.RoundTrip(req)
	}

	target, err := rt.resolveProxyTarget(req)
	if err != nil {
		return nil, err
	}

	if rt.shouldAttemptHTTP3(req, target) {
		if resp, outcome, err := rt.tryRoundTripHTTP3(req); outcome == h3OutcomeDone {
			return resp, err
		}
	}

	if target.Kind == ports.ProxyKindDirect &&
		!rt.skipVerifyTLS && rt.connectTimeout == rt.fetcher.cfg.DefaultConnectTimeout {
		return rt.fetcher.baseTransport.RoundTrip(req)
	}

	entry, err := rt.fetcher.acquireTransport(target, rt.skipVerifyTLS, rt.connectTimeout)
	if err != nil {
		return nil, err
	}

	resp, err := entry.transport.RoundTrip(req)
	if err != nil {
		entry.release()
		return nil, err
	}
	if resp != nil && resp.Body != nil {
		resp.Body = &transportBodyReleaser{
			ReadCloser: resp.Body,
			entry:      entry,
		}
		return resp, nil
	}
	entry.release()
	return resp, nil
}

func (rt *routingRoundTripper) prepareRequest(req *nethttp.Request) *nethttp.Request {
	if req == nil {
		return nil
	}
	needIdentity := rt.forceIdentityEncoding && req.Header.Get("Accept-Encoding") == ""
	// 仅对初始跳（req.Response == nil）在 RoundTrip 注入订阅认证；重定向跳均由 CheckRedirect 统一处理。
	needSubAuth := rt.applySubscriptionAuth && req.Response == nil
	if !needIdentity && !needSubAuth {
		return req
	}
	cloned := req.Clone(req.Context())
	if cloned.Header == nil {
		cloned.Header = make(nethttp.Header, 2)
	}
	if needSubAuth {
		// 订阅客户端首跳按域匹配 Cookie，且 .netrc 严禁 default 回退。
		rt.fetcher.applyInitialRequestAuth(cloned, initialAuthCrossOriginFallback)
	}
	if needIdentity {
		cloned.Header.Set("Accept-Encoding", "identity")
	}
	return cloned
}

func (rt *routingRoundTripper) canUseFastPath() bool {
	return (rt.disableHTTP3 || !rt.fetcher.enableHTTP3.Load()) &&
		!rt.override.IsValid() &&
		rt.fetcher.proxyRouter == nil &&
		!rt.skipVerifyTLS &&
		rt.connectTimeout == rt.fetcher.cfg.DefaultConnectTimeout
}

type h3AttemptOutcome uint8

const (
	h3OutcomeFallbackTCP h3AttemptOutcome = iota
	h3OutcomeDone
)

func (rt *routingRoundTripper) tryRoundTripHTTP3(req *nethttp.Request) (*nethttp.Response, h3AttemptOutcome, error) {
	authority := http3AuthorityKey(req)
	inCooldown, cooldownGen := rt.fetcher.checkHTTP3Cooldown(authority)
	if inCooldown {
		return nil, h3OutcomeFallbackTCP, nil
	}
	resp, h3Err := rt.fetcher.roundTripHTTP3(req, rt.skipVerifyTLS, rt.connectTimeout)
	if h3Err == nil {
		return resp, h3OutcomeDone, nil
	}
	if !errors.Is(h3Err, errHTTP3Disabled) {
		if req.Context().Err() != nil || rt.fetcher.closed.Load() {
			return nil, h3OutcomeDone, h3Err
		}
		rt.fetcher.recordHTTP3FailureForGen(authority, cooldownGen)
	}
	return nil, h3OutcomeFallbackTCP, nil
}

func (rt *routingRoundTripper) shouldAttemptHTTP3(req *nethttp.Request, target ports.ProxyTarget) bool {
	return !rt.disableHTTP3 &&
		rt.fetcher.enableHTTP3.Load() &&
		target.Kind == ports.ProxyKindDirect &&
		req != nil && req.URL != nil &&
		strings.EqualFold(req.URL.Scheme, "https") &&
		(req.Body == nil || req.Body == nethttp.NoBody)
}

func (rt *routingRoundTripper) resolveProxyTarget(req *nethttp.Request) (ports.ProxyTarget, error) {
	if rt.override.IsValid() {
		return rt.override, nil
	}
	if rt.fetcher.proxyRouter == nil {
		return ports.ProxyTarget{Kind: ports.ProxyKindDirect}, nil
	}
	target, err := rt.fetcher.proxyRouter.Route(req.Context(), req.URL.String())
	if err != nil {
		if req.Context().Err() != nil {
			return ports.ProxyTarget{}, req.Context().Err()
		}
		return ports.ProxyTarget{}, fmt.Errorf("%w: %w: %s", ErrInvalidProxy, ports.ErrInvalidArgument, redact.Error(err))
	}
	if !target.IsValid() {
		return ports.ProxyTarget{}, fmt.Errorf("%w: %w: proxy router returned invalid target %s", ErrInvalidProxy, ports.ErrInvalidArgument, target.String())
	}
	return target, nil
}

func (f *Fetcher) acquireTransport(
	target ports.ProxyTarget,
	skipVerifyTLS bool,
	connectTimeout time.Duration,
) (*transportEntry, error) {
	if target.Kind == ports.ProxyKindSOCKS5 && f.socks5Dialer == nil {
		return nil, fmt.Errorf("%w: %w: SOCKS5 proxy %s requires SOCKS5Dialer", ErrSOCKS5Unsupported, ports.ErrInvalidArgument, target.String())
	}

	key := buildTransportKey(target, skipVerifyTLS, connectTimeout)

	var evicted *transportEntry
	f.poolMu.Lock()
	if f.closed.Load() {
		f.poolMu.Unlock()
		return nil, ErrFetcherClosed
	}
	if existing, ok := f.pool[key]; ok {
		f.poolSeq++
		existing.lastUsed = f.poolSeq
		existing.refs.Add(1)
		f.poolMu.Unlock()
		return existing, nil
	}

	tr := f.buildScopedTransport(target.Kind, target.Address, target.Username, target.Password, skipVerifyTLS, connectTimeout)

	f.poolSeq++
	entry := &transportEntry{
		transport: tr,
		lastUsed:  f.poolSeq,
	}
	entry.refs.Store(1)
	if len(f.pool) >= maxTransportPoolSize {
		evicted = f.evictOldestLocked()
	}
	f.pool[key] = entry
	f.poolMu.Unlock()

	if evicted != nil {
		evicted.finishRetire()
	}
	return entry, nil
}

func (f *Fetcher) evictOldestLocked() *transportEntry {
	var oldestKey transportKey
	var oldest *transportEntry
	for k, e := range f.pool {
		if oldest == nil || e.lastUsed < oldest.lastUsed {
			oldestKey = k
			oldest = e
		}
	}
	if oldest != nil {
		oldest.retired.Store(true)
		delete(f.pool, oldestKey)
	}
	return oldest
}

func buildTransportKey(
	target ports.ProxyTarget,
	skipVerifyTLS bool,
	connectTimeout time.Duration,
) transportKey {
	key := transportKey{
		kind:           target.Kind,
		address:        target.Address,
		username:       target.Username,
		skipVerifyTLS:  skipVerifyTLS,
		connectTimeout: connectTimeout,
	}
	if pw, ok := target.Password.Reveal(); ok {
		key.authDigest = sha256.Sum256([]byte(pw))
		key.hasPassword = true
	}
	return key
}

func (f *Fetcher) buildDirectTransport(skipVerifyTLS bool, connectTimeout time.Duration) *nethttp.Transport {
	return &nethttp.Transport{
		DialContext:           f.makeDialContext(connectTimeout),
		TLSClientConfig:       f.cloneTLSConfig(skipVerifyTLS),
		ForceAttemptHTTP2:     true,
		DisableCompression:    true,
		MaxConnsPerHost:       f.cfg.MaxConnsPerHost,
		MaxIdleConnsPerHost:   f.cfg.MaxIdleConnsPerHost,
		MaxIdleConns:          f.cfg.MaxIdleConns,
		ReadBufferSize:        f.cfg.ReadBufferSize,
		WriteBufferSize:       f.cfg.WriteBufferSize,
		IdleConnTimeout:       defaultIdleConnTimeout,
		TLSHandshakeTimeout:   connectTimeout,
		ExpectContinueTimeout: defaultExpectContinueTimeout,
	}
}

func (f *Fetcher) buildScopedTransport(
	kind ports.ProxyKind,
	addr string,
	username string,
	passBox secret.Box,
	skipVerifyTLS bool,
	connectTimeout time.Duration,
) *nethttp.Transport {
	tr := f.buildDirectTransport(skipVerifyTLS, connectTimeout)
	switch kind {
	case ports.ProxyKindDirect:
		return tr
	case ports.ProxyKindHTTP, ports.ProxyKindHTTPS:
		tr.Proxy = func(_ *nethttp.Request) (*url.URL, error) {
			return proxyURLFromTarget(kind, addr, username, passBox)
		}
		return tr
	case ports.ProxyKindSOCKS5:
		dialTarget := ports.ProxyTarget{
			Kind:     ports.ProxyKindSOCKS5,
			Address:  addr,
			Username: username,
			Password: passBox,
		}
		tr.Proxy = nil
		tr.DialContext = func(ctx context.Context, network, targetAddr string) (net.Conn, error) {
			dialCtx, cancel := context.WithTimeout(ctx, connectTimeout)
			defer cancel()
			return f.socks5Dialer(dialCtx, dialTarget, network, targetAddr)
		}
		return tr
	default:
		return tr
	}
}

func proxyURLFromTarget(kind ports.ProxyKind, addr, username string, pass secret.Box) (*url.URL, error) {
	u := &url.URL{
		Scheme: kind.String(),
		Host:   addr,
	}
	if plain, ok := pass.Reveal(); ok {
		u.User = url.UserPassword(username, plain)
		return u, nil
	}
	if username != "" {
		u.User = url.User(username)
	}
	return u, nil
}

func (f *Fetcher) cloneTLSConfig(skipVerifyTLS bool) *tls.Config {
	if f.baseTLS == nil && !skipVerifyTLS {
		return nil
	}
	var cfg *tls.Config
	if f.baseTLS != nil {
		cfg = f.baseTLS.Clone()
	} else {
		cfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if skipVerifyTLS {
		cfg.InsecureSkipVerify = true
	}
	return cfg
}

func (f *Fetcher) makeDialContext(connectTimeout time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	baseDialer := &net.Dialer{
		Timeout:   connectTimeout,
		KeepAlive: defaultDialKeepAlive,
	}
	if f.dns == nil {
		return baseDialer.DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		return dialWithCustomDNS(ctx, baseDialer, f.dns, connectTimeout, network, addr)
	}
}

func dialWithCustomDNS(
	ctx context.Context,
	baseDialer *net.Dialer,
	resolver ports.DNSResolver,
	connectTimeout time.Duration,
	network, addr string,
) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	if _, parseErr := netip.ParseAddr(host); parseErr == nil {
		return baseDialer.DialContext(dialCtx, network, addr)
	}

	addrs, err := resolver.LookupIPAddr(dialCtx, host)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, ip := range addrs {
		if !ip.IsValid() {
			continue
		}
		if err := dialCtx.Err(); err != nil {
			return nil, err
		}
		conn, dialErr := baseDialer.DialContext(dialCtx, network, net.JoinHostPort(ip.String(), port))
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

func resolveOverrideProxy(opt algebraic.Option[option.ProxyOverride]) (ports.ProxyTarget, error) {
	po, ok := opt.Get()
	if !ok {
		return ports.ProxyTarget{}, nil
	}
	if !po.IsValid() {
		return ports.ProxyTarget{}, fmt.Errorf("%w: %w: invalid proxy override", ErrInvalidProxy, ports.ErrInvalidArgument)
	}
	if po.IsDirect() {
		return ports.ProxyTarget{Kind: ports.ProxyKindDirect}, nil
	}
	raw, ok := po.URL()
	if !ok {
		return ports.ProxyTarget{}, fmt.Errorf("%w: %w: invalid proxy override", ErrInvalidProxy, ports.ErrInvalidArgument)
	}
	return parseOverrideProxyURL(raw)
}

func parseOverrideProxyURL(raw string) (ports.ProxyTarget, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ports.ProxyTarget{}, fmt.Errorf("%w: %w: empty proxy URL", ErrInvalidProxy, ports.ErrInvalidArgument)
	}
	if strings.ContainsAny(trimmed, "\x00\r\n") {
		return ports.ProxyTarget{}, fmt.Errorf("%w: %w: proxy URL contains control characters", ErrInvalidProxy, ports.ErrInvalidArgument)
	}
	if !strings.Contains(trimmed, "://") {
		return ports.ProxyTarget{}, fmt.Errorf("%w: %w: proxy URL missing explicit scheme (%s)", ErrInvalidProxy, ports.ErrInvalidArgument, redact.ProxyURL(trimmed))
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ports.ProxyTarget{}, fmt.Errorf("%w: %w: malformed proxy URL %s", ErrInvalidProxy, ports.ErrInvalidArgument, redact.ProxyURL(trimmed))
	}
	kind, defaultPort, err := parseProxyScheme(u.Scheme)
	if err != nil {
		return ports.ProxyTarget{}, err
	}
	if err := validateOverrideProxyComponents(u, trimmed); err != nil {
		return ports.ProxyTarget{}, err
	}
	addr, err := normalizeOverrideProxyAddr(u, defaultPort, trimmed)
	if err != nil {
		return ports.ProxyTarget{}, err
	}
	target := ports.ProxyTarget{
		Kind:    kind,
		Address: addr,
	}
	if u.User != nil {
		target.Username = u.User.Username()
		if pass, hasPass := u.User.Password(); hasPass {
			target.Password = secret.New(pass)
		}
	}
	return target, nil
}

func validateOverrideProxyComponents(u *url.URL, raw string) error {
	if u.Opaque != "" {
		return fmt.Errorf("%w: %w: opaque proxy URL %s is not supported", ErrInvalidProxy, ports.ErrInvalidArgument, redact.ProxyURL(raw))
	}
	if u.Path != "" && u.Path != "/" {
		return fmt.Errorf("%w: %w: proxy URL %s must not include a path", ErrInvalidProxy, ports.ErrInvalidArgument, redact.ProxyURL(raw))
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%w: %w: proxy URL %s must not include query or fragment", ErrInvalidProxy, ports.ErrInvalidArgument, redact.ProxyURL(raw))
	}
	return nil
}

func normalizeOverrideProxyAddr(u *url.URL, defaultPort, raw string) (string, error) {
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("%w: %w: proxy URL missing host (%s)", ErrInvalidProxy, ports.ErrInvalidArgument, redact.ProxyURL(raw))
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", fmt.Errorf("%w: %w: proxy URL has empty port (%s)", ErrInvalidProxy, ports.ErrInvalidArgument, redact.ProxyURL(raw))
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 1 || portNum > 65535 {
		return "", fmt.Errorf("%w: %w: invalid proxy port %q in %s", ErrInvalidProxy, ports.ErrInvalidArgument, redact.Text(port), redact.ProxyURL(raw))
	}
	return net.JoinHostPort(host, strconv.Itoa(portNum)), nil
}

func parseProxyScheme(scheme string) (ports.ProxyKind, string, error) {
	switch strings.ToLower(scheme) {
	case "http":
		return ports.ProxyKindHTTP, "80", nil
	case "https":
		return ports.ProxyKindHTTPS, "443", nil
	case "socks5", "socks5h":
		return ports.ProxyKindSOCKS5, "1080", nil
	default:
		return ports.ProxyKindInvalid, "", fmt.Errorf("%w: %w: unsupported proxy scheme %q", ErrInvalidProxy, ports.ErrInvalidArgument, scheme)
	}
}

const maxSubscriptionRedirects = 5

func (f *Fetcher) SubscriptionHTTPClient(timeout time.Duration) *nethttp.Client {
	if !f.IsValid() {
		return nil
	}
	if timeout <= 0 {
		timeout = f.cfg.DefaultConnectTimeout
	}
	return &nethttp.Client{
		Transport: &routingRoundTripper{
			fetcher:               f,
			connectTimeout:        f.cfg.DefaultConnectTimeout,
			disableHTTP3:          true,
			forceIdentityEncoding: true,
			applySubscriptionAuth: true,
		},
		Timeout: timeout,
		CheckRedirect: func(req *nethttp.Request, via []*nethttp.Request) error {
			if req == nil || req.URL == nil || req.URL.Hostname() == "" {
				return &ports.RemoteError{
					Kind:    ports.ErrFatalRemote,
					Message: "invalid redirect URL",
				}
			}
			var explicitCookies []string
			if len(via) > 0 && via[0] != nil {
				explicitCookies = via[0].Header.Values("Cookie")
			}
			return f.checkRedirectPolicyWithAuth(req, via, maxSubscriptionRedirects, explicitCookies, false, nil, nil)
		},
	}
}

func (f *Fetcher) newHTTPClient(opts ports.FetchOptions, override ports.ProxyTarget) *nethttp.Client {
	return f.newHTTPClientTracked(opts, override, false, nil, nil)
}

func (f *Fetcher) newHTTPClientTracked(
	opts ports.FetchOptions,
	override ports.ProxyTarget,
	priorDowngraded bool,
	credsStripped *atomic.Bool,
	downgraded *atomic.Bool,
) *nethttp.Client {
	connectTimeout := opts.ConnectTimeout.Std()
	if connectTimeout <= 0 {
		connectTimeout = f.cfg.DefaultConnectTimeout
	}
	maxRedirects := normalizeMaxRedirects(opts.MaxRedirects)
	explicitCookies := extractExplicitCookiesFromOpts(opts)
	return &nethttp.Client{
		Transport: &routingRoundTripper{
			fetcher:        f,
			override:       override,
			skipVerifyTLS:  opts.SkipVerifyTLS,
			connectTimeout: connectTimeout,
		},
		CheckRedirect: func(req *nethttp.Request, via []*nethttp.Request) error {
			return f.checkRedirectPolicyWithAuth(req, via, maxRedirects, explicitCookies, priorDowngraded, credsStripped, downgraded)
		},
	}
}

func normalizeMaxRedirects(configured int) int {
	switch {
	case configured == 0:
		return DefaultMaxRedirects
	case configured < 0:
		return 0
	default:
		return configured
	}
}

func validateRedirectTargetAndLimit(req *nethttp.Request, via []*nethttp.Request, maxRedirects int) error {
	if len(via) > maxRedirects {
		return &ports.RemoteError{
			Kind:    ports.ErrFatalRemote,
			Message: fmt.Sprintf("too many redirects (limit %d)", maxRedirects),
		}
	}
	if !isHTTPScheme(req.URL.Scheme) {
		return &ports.RemoteError{
			Kind:    ports.ErrFatalRemote,
			Message: fmt.Sprintf("unsupported redirect scheme %q", req.URL.Scheme),
		}
	}
	return nil
}

func urlsDifferInOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return true
	}
	if !strings.EqualFold(a.Scheme, b.Scheme) {
		return true
	}
	aHost, aPort := canonicalHostPort(a)
	bHost, bPort := canonicalHostPort(b)
	return aHost != bHost || aPort != bPort
}

func redirectChainMustStripCredentials(next *url.URL, via []*nethttp.Request) bool {
	if len(via) == 0 || next == nil {
		return false
	}
	prev := via[0].URL
	for i := 1; i < len(via); i++ {
		cur := via[i].URL
		if hopChangesOriginOrDowngrades(prev, cur) {
			return true
		}
		prev = cur
	}
	return hopChangesOriginOrDowngrades(prev, next) || hopChangesOriginOrDowngrades(via[0].URL, next)
}

func hopChangesOriginOrDowngrades(from, to *url.URL) bool {
	if from == nil || to == nil {
		return true
	}
	if strings.EqualFold(from.Scheme, "https") && strings.EqualFold(to.Scheme, "http") {
		return true
	}
	fromHost, fromPort := canonicalHostPort(from)
	toHost, toPort := canonicalHostPort(to)
	return fromHost != toHost || fromPort != toPort
}

func canonicalHostPort(u *url.URL) (host, port string) {
	host = strings.ToLower(u.Hostname())
	port = u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return host, port
}

func isHTTPScheme(scheme string) bool {
	return strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")
}

func validateHTTPURI(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "\x00\r\n") {
		return fmt.Errorf("%w: invalid HTTP URI", ports.ErrInvalidArgument)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%w: malformed HTTP URI %s", ports.ErrInvalidArgument, redact.URL(raw))
	}
	if !isHTTPScheme(u.Scheme) || u.Hostname() == "" {
		return fmt.Errorf("%w: unsupported HTTP URI %s", ports.ErrInvalidArgument, redact.URL(raw))
	}
	return nil
}
