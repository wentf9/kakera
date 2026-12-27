package http

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	nethttp "net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/httpauth"
)

var _ ports.RangeFetcher = (*Fetcher)(nil)

const kiB = 1 << 10

const (
	DefaultMaxConnsPerHost     = 128
	DefaultMaxIdleConnsPerHost = 128
	DefaultMaxIdleConns        = 256
	DefaultReadBufferSize      = 64 * kiB
	DefaultWriteBufferSize     = 64 * kiB
	DefaultConnectTimeout      = 30 * time.Second
	DefaultRequestTimeout      = 60 * time.Second
	DefaultUserAgent           = "Kakera/0.1.0"
	DefaultMaxRedirects        = 10
	DefaultHTTP3Cooldown       = 5 * time.Minute

	defaultIdleConnTimeout       = 90 * time.Second
	defaultExpectContinueTimeout = 1 * time.Second
	defaultDialKeepAlive         = 30 * time.Second
	maxTransportPoolSize         = 32
	maxDrainProbeBodyBytes       = 4096
)

var (
	ErrInvalidConfig     = errors.New("http: invalid fetcher config")
	ErrInvalidFetcher    = fmt.Errorf("http: uninitialized fetcher: %w", ports.ErrInvalidArgument)
	ErrFetcherClosed     = fmt.Errorf("http: fetcher closed: %w", ports.ErrFetcherClosed)
	ErrInvalidProxy      = errors.New("http: invalid proxy configuration")
	ErrSOCKS5Unsupported = errors.New("http: socks5 dialer not configured")
)

type Config struct {
	DNS          ports.DNSResolver
	ProxyRouter  ports.ProxyRouter
	SOCKS5Dialer func(ctx context.Context, proxy ports.ProxyTarget, network, addr string) (net.Conn, error)

	MaxConnsPerHost       int
	MaxIdleConnsPerHost   int
	MaxIdleConns          int
	ReadBufferSize        int
	WriteBufferSize       int
	DefaultConnectTimeout time.Duration
	DefaultRequestTimeout time.Duration
	DefaultUserAgent      string
	TLSConfig             *tls.Config
	EnableHTTP3           bool
	HTTP3Cooldown         time.Duration
	Cookies               *httpauth.CookieStore
	Netrc                 *httpauth.NetrcStore
}

//kakera:opaque
//kakera:failclosed
type Fetcher struct {
	cfg           Config
	dns           ports.DNSResolver
	proxyRouter   ports.ProxyRouter
	socks5Dialer  func(ctx context.Context, proxy ports.ProxyTarget, network, addr string) (net.Conn, error)
	baseTLS       *tls.Config
	baseTransport *nethttp.Transport

	poolMu  sync.Mutex
	pool    map[transportKey]*transportEntry
	poolSeq int64

	enableHTTP3 atomic.Bool

	h3PoolMu  sync.Mutex
	h3Pool    map[http3Key]*http3Entry
	h3PoolSeq int64
	h3Retired []*http3Entry

	h3CooldownMu  sync.Mutex
	h3Cooldown    map[string]time.Time
	h3CooldownGen uint64

	authMu  sync.RWMutex
	cookies *httpauth.CookieStore
	netrc   *httpauth.NetrcStore

	valid  bool
	closed atomic.Bool
}

func NewFetcher(cfg Config) (*Fetcher, error) {
	norm, baseTLS, err := validateAndNormalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	f := &Fetcher{
		cfg:          norm,
		dns:          norm.DNS,
		proxyRouter:  norm.ProxyRouter,
		socks5Dialer: norm.SOCKS5Dialer,
		baseTLS:      baseTLS,
		pool:         make(map[transportKey]*transportEntry),
		h3Pool:       make(map[http3Key]*http3Entry),
		cookies:      norm.Cookies,
		netrc:        norm.Netrc,
		valid:        true,
	}
	f.enableHTTP3.Store(norm.EnableHTTP3)
	f.baseTransport = f.buildDirectTransport(false, norm.DefaultConnectTimeout)
	return f, nil
}

func (f *Fetcher) IsValid() bool {
	return f != nil && f.valid && !f.closed.Load()
}

func (f *Fetcher) SetEnableHTTP3(enabled bool) {
	if f == nil || !f.valid || f.closed.Load() {
		return
	}
	var toClose []*http3Entry
	var active []*http3Entry
	var clearCooldown bool

	f.h3PoolMu.Lock()
	if f.closed.Load() {
		f.h3PoolMu.Unlock()
		return
	}
	prev := f.enableHTTP3.Swap(enabled)
	switch {
	case prev && !enabled:
		toClose, active = f.drainHTTP3PoolLocked()
		clearCooldown = true
	case !prev && enabled:
		clearCooldown = true
	}
	f.h3PoolMu.Unlock()

	finishRetireHTTP3(toClose, active)
	if clearCooldown {
		f.clearHTTP3Cooldown()
	}
}

// SetAuthStores 线程安全地热替换 HTTP CookieStore 与 NetrcStore，无需重建底层连接池。
func (f *Fetcher) SetAuthStores(cookies *httpauth.CookieStore, netrc *httpauth.NetrcStore) {
	if f == nil || !f.valid || f.closed.Load() {
		return
	}
	f.authMu.Lock()
	if !f.closed.Load() {
		f.cookies = cookies
		f.netrc = netrc
	}
	f.authMu.Unlock()
}

func (f *Fetcher) RetireIdleTransports() {
	if f == nil || !f.valid || f.closed.Load() {
		return
	}
	f.retirePooledTransports()
	f.retireHTTP3Transports()
	f.clearHTTP3Cooldown()
}

func (f *Fetcher) retirePooledTransports() {
	if f.baseTransport != nil {
		f.baseTransport.CloseIdleConnections()
	}

	f.poolMu.Lock()
	entries := make([]*transportEntry, 0, len(f.pool))
	for k, e := range f.pool {
		e.retired.Store(true)
		entries = append(entries, e)
		delete(f.pool, k)
	}
	f.poolMu.Unlock()

	for _, e := range entries {
		e.finishRetire()
	}
}

func (f *Fetcher) Close() error {
	if f == nil || !f.valid {
		return nil
	}
	if f.closed.Swap(true) {
		return nil
	}
	f.authMu.Lock()
	f.cookies = nil
	f.netrc = nil
	f.authMu.Unlock()
	f.retirePooledTransports()
	f.closeHTTP3Transports()
	f.clearHTTP3Cooldown()
	return nil
}

func (f *Fetcher) checkUsable() error {
	if f == nil || !f.valid {
		return ErrInvalidFetcher
	}
	if f.closed.Load() {
		return ErrFetcherClosed
	}
	return nil
}

func validateAndNormalizeConfig(cfg Config) (Config, *tls.Config, error) {
	if err := validateNumericConfig(cfg); err != nil {
		return Config{}, nil, err
	}
	if strings.ContainsAny(cfg.DefaultUserAgent, "\x00\r\n") {
		return Config{}, nil, fmt.Errorf("%w: %w: DefaultUserAgent contains control characters", ErrInvalidConfig, ports.ErrInvalidArgument)
	}
	norm := applyConfigDefaults(cfg)
	var baseTLS *tls.Config
	if cfg.TLSConfig != nil {
		baseTLS = cfg.TLSConfig.Clone()
	}
	return norm, baseTLS, nil
}

func validateNumericConfig(cfg Config) error {
	switch {
	case cfg.MaxConnsPerHost < 0:
		return fmt.Errorf("%w: %w: MaxConnsPerHost must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.MaxIdleConnsPerHost < 0:
		return fmt.Errorf("%w: %w: MaxIdleConnsPerHost must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.MaxIdleConns < 0:
		return fmt.Errorf("%w: %w: MaxIdleConns must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.ReadBufferSize < 0:
		return fmt.Errorf("%w: %w: ReadBufferSize must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.WriteBufferSize < 0:
		return fmt.Errorf("%w: %w: WriteBufferSize must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.DefaultConnectTimeout < 0:
		return fmt.Errorf("%w: %w: DefaultConnectTimeout must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.DefaultRequestTimeout < 0:
		return fmt.Errorf("%w: %w: DefaultRequestTimeout must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	case cfg.HTTP3Cooldown < 0:
		return fmt.Errorf("%w: %w: HTTP3Cooldown must be >= 0", ErrInvalidConfig, ports.ErrInvalidArgument)
	default:
		return nil
	}
}

func applyConfigDefaults(cfg Config) Config {
	if cfg.MaxConnsPerHost == 0 {
		cfg.MaxConnsPerHost = DefaultMaxConnsPerHost
	}
	if cfg.MaxIdleConnsPerHost == 0 {
		cfg.MaxIdleConnsPerHost = min(DefaultMaxIdleConnsPerHost, cfg.MaxConnsPerHost)
	}
	if cfg.MaxIdleConns == 0 {
		cfg.MaxIdleConns = max(DefaultMaxIdleConns, cfg.MaxIdleConnsPerHost)
	}
	if cfg.ReadBufferSize == 0 {
		cfg.ReadBufferSize = DefaultReadBufferSize
	}
	if cfg.WriteBufferSize == 0 {
		cfg.WriteBufferSize = DefaultWriteBufferSize
	}
	if cfg.DefaultConnectTimeout == 0 {
		cfg.DefaultConnectTimeout = DefaultConnectTimeout
	}
	if cfg.DefaultRequestTimeout == 0 {
		cfg.DefaultRequestTimeout = DefaultRequestTimeout
	}
	if cfg.DefaultUserAgent == "" {
		cfg.DefaultUserAgent = DefaultUserAgent
	}
	if cfg.HTTP3Cooldown == 0 {
		cfg.HTTP3Cooldown = DefaultHTTP3Cooldown
	}
	return cfg
}
