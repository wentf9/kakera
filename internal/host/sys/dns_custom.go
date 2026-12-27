package sys

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/ports"
)

var _ ports.DNSResolver = (*CustomDNSResolver)(nil)

const (
	defaultDNSTimeout      = 5 * time.Second
	defaultDNSDialKeepLive = 30 * time.Second
	defaultDoHIdleTimeout  = 60 * time.Second
	defaultDoHMaxIdleConns = 16
	maxDoHErrorDrainBytes  = 4096
	dohContentType         = "application/dns-message"
)

//kakera:failclosed
type IPPreference uint8

const (
	IPPreferenceInvalid IPPreference = iota
	IPPreferenceAuto
	IPPreferenceIPv4First
	IPPreferenceIPv6First
	IPPreferenceIPv4Only
	IPPreferenceIPv6Only
)

func AllIPPreferences() []IPPreference {
	return []IPPreference{
		IPPreferenceAuto,
		IPPreferenceIPv4First,
		IPPreferenceIPv6First,
		IPPreferenceIPv4Only,
		IPPreferenceIPv6Only,
	}
}

func ParseIPPreference(raw string) (IPPreference, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "auto":
		return IPPreferenceAuto, nil
	case "ipv4_first", "ipv4-first":
		return IPPreferenceIPv4First, nil
	case "ipv6_first", "ipv6-first":
		return IPPreferenceIPv6First, nil
	case "ipv4_only", "ipv4-only":
		return IPPreferenceIPv4Only, nil
	case "ipv6_only", "ipv6-only":
		return IPPreferenceIPv6Only, nil
	default:
		return IPPreferenceInvalid, fmt.Errorf("%w: invalid IP preference %q", ports.ErrInvalidArgument, redact.Text(raw))
	}
}

func (p IPPreference) IsValid() bool {
	switch p {
	case IPPreferenceAuto, IPPreferenceIPv4First, IPPreferenceIPv6First, IPPreferenceIPv4Only, IPPreferenceIPv6Only:
		return true
	default:
		return false
	}
}

func (p IPPreference) String() string {
	switch p {
	case IPPreferenceAuto:
		return "auto"
	case IPPreferenceIPv4First:
		return "ipv4_first"
	case IPPreferenceIPv6First:
		return "ipv6_first"
	case IPPreferenceIPv4Only:
		return "ipv4_only"
	case IPPreferenceIPv6Only:
		return "ipv6_only"
	default:
		return "invalid"
	}
}

func OrderAndFilterAddrs(addrs []netip.Addr, pref IPPreference) ([]netip.Addr, error) {
	if !pref.IsValid() {
		return nil, fmt.Errorf("%w: invalid IP preference %v", ports.ErrInvalidArgument, pref)
	}
	all, v4, v6 := partitionUniqueAddrs(addrs)
	switch pref {
	case IPPreferenceAuto:
		if len(all) == 0 {
			return nil, fmt.Errorf("%w: preference %s", ErrNoMatchingIPAddress, pref)
		}
		return all, nil
	case IPPreferenceIPv4First:
		if len(all) == 0 {
			return nil, fmt.Errorf("%w: preference %s", ErrNoMatchingIPAddress, pref)
		}
		out := make([]netip.Addr, 0, len(v4)+len(v6))
		out = append(out, v4...)
		out = append(out, v6...)
		return out, nil
	case IPPreferenceIPv6First:
		if len(all) == 0 {
			return nil, fmt.Errorf("%w: preference %s", ErrNoMatchingIPAddress, pref)
		}
		out := make([]netip.Addr, 0, len(v6)+len(v4))
		out = append(out, v6...)
		out = append(out, v4...)
		return out, nil
	case IPPreferenceIPv4Only:
		if len(v4) == 0 {
			return nil, fmt.Errorf("%w: preference %s", ErrNoMatchingIPAddress, pref)
		}
		return v4, nil
	case IPPreferenceIPv6Only:
		if len(v6) == 0 {
			return nil, fmt.Errorf("%w: preference %s", ErrNoMatchingIPAddress, pref)
		}
		return v6, nil
	default:
		return nil, fmt.Errorf("%w: invalid IP preference %v", ports.ErrInvalidArgument, pref)
	}
}

func partitionUniqueAddrs(addrs []netip.Addr) (all, v4, v6 []netip.Addr) {
	if len(addrs) == 0 {
		return nil, nil, nil
	}
	seen := make(map[netip.Addr]struct{}, len(addrs))
	all = make([]netip.Addr, 0, len(addrs))
	for _, raw := range addrs {
		if !raw.IsValid() {
			continue
		}
		addr := raw.Unmap()
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		all = append(all, addr)
		if addr.Is4() {
			v4 = append(v4, addr)
		} else {
			v6 = append(v6, addr)
		}
	}
	return all, v4, v6
}

type CustomDNSConfig struct {
	Servers               []string
	DoHURL                string
	AllowInsecureLoopback bool
	Preference            IPPreference
	Timeout               time.Duration
	Transport             http.RoundTripper
	Fallback              ports.DNSResolver
}

//kakera:opaque
//kakera:failclosed
type CustomDNSResolver struct {
	valid      bool
	preference IPPreference
	timeout    time.Duration
	servers    []string
	dohURL     string
	dohClient  *http.Client
	ownTrans   *http.Transport
	fallback   ports.DNSResolver
}

func NewCustomDNSResolver(cfg CustomDNSConfig) (*CustomDNSResolver, error) {
	pref := cfg.Preference
	if pref == IPPreferenceInvalid {
		pref = IPPreferenceAuto
	} else if !pref.IsValid() {
		return nil, fmt.Errorf("%w: invalid IP preference %v", ErrInvalidDNSConfig, cfg.Preference)
	}
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("%w: negative timeout %s", ErrInvalidDNSConfig, cfg.Timeout)
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = defaultDNSTimeout
	}
	servers, err := normalizeDNSServers(cfg.Servers)
	if err != nil {
		return nil, err
	}
	dohURL, err := validateDoHURL(cfg.DoHURL, cfg.AllowInsecureLoopback)
	if err != nil {
		return nil, err
	}

	var dohClient *http.Client
	var ownTrans *http.Transport
	if dohURL != "" {
		rt := cfg.Transport
		if rt == nil {
			ownTrans = newDoHTransport(timeout)
			rt = ownTrans
		}
		dohClient = &http.Client{
			Transport:     rt,
			CheckRedirect: checkDoHRedirect,
		}
	}

	fallback := cfg.Fallback
	if fallback == nil {
		fallback = NewSystemDNSResolver()
	}

	return &CustomDNSResolver{
		valid:      true,
		preference: pref,
		timeout:    timeout,
		servers:    servers,
		dohURL:     dohURL,
		dohClient:  dohClient,
		ownTrans:   ownTrans,
		fallback:   fallback,
	}, nil
}

func (r *CustomDNSResolver) IsValid() bool {
	return r != nil && r.valid
}

func (r *CustomDNSResolver) Preference() IPPreference {
	if !r.IsValid() {
		return IPPreferenceInvalid
	}
	return r.preference
}

func (r *CustomDNSResolver) Close() error {
	if r != nil && r.ownTrans != nil {
		r.ownTrans.CloseIdleConnections()
	}
	return nil
}

func (r *CustomDNSResolver) LookupIPAddr(ctx context.Context, host string) ([]netip.Addr, error) {
	if !r.IsValid() {
		return nil, ErrInvalidDNSResolver
	}
	if ctx == nil {
		return nil, fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if strings.ContainsAny(host, "\x00\r\n") {
		return nil, fmt.Errorf("%w: invalid host %q", ports.ErrInvalidArgument, redact.Text(host))
	}
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: invalid host %q", ports.ErrInvalidArgument, redact.Text(host))
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("sys: dns lookup %q: %w", redact.Text(trimmed), ctxErr)
	}

	if addr, err := netip.ParseAddr(trimmed); err == nil {
		return OrderAndFilterAddrs([]netip.Addr{addr.Unmap()}, r.preference)
	}

	if r.dohURL != "" {
		addrs, err := r.lookupDoH(ctx, trimmed)
		if err == nil {
			return addrs, nil
		}
		if len(r.servers) == 0 || ctx.Err() != nil {
			return nil, err
		}
	}

	if len(r.servers) > 0 {
		return r.lookupCustomServers(ctx, trimmed)
	}

	addrs, err := r.fallback.LookupIPAddr(ctx, trimmed)
	if err != nil {
		return nil, err
	}
	return OrderAndFilterAddrs(addrs, r.preference)
}

func (r *CustomDNSResolver) lookupCustomServers(ctx context.Context, host string) ([]netip.Addr, error) {
	network, err := customServerNetwork(r.preference)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, srvAddr := range r.servers {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("sys: custom dns lookup %q: %w", redact.Text(host), ctxErr)
		}
		addrs, srvErr := r.lookupSingleServer(ctx, srvAddr, network, host)
		if srvErr != nil {
			lastErr = srvErr
			continue
		}
		ordered, filterErr := OrderAndFilterAddrs(addrs, r.preference)
		if filterErr != nil {
			lastErr = filterErr
			continue
		}
		return ordered, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("sys: custom dns lookup %q: %w", redact.Text(host), ctxErr)
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("%w: no addresses returned for %q", ErrNoMatchingIPAddress, redact.Text(host))
}

func (r *CustomDNSResolver) lookupSingleServer(ctx context.Context, srvAddr, network, host string) ([]netip.Addr, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(dialCtx context.Context, dialNet, _ string) (net.Conn, error) {
			d := &net.Dialer{Timeout: r.timeout}
			return d.DialContext(dialCtx, dialNet, srvAddr)
		},
	}
	addrs, err := resolver.LookupNetIP(attemptCtx, network, host)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("sys: custom dns lookup %q via %s: %w", redact.Text(host), redact.Text(srvAddr), ctxErr)
		}
		return nil, fmt.Errorf("sys: custom dns lookup %q via %s: %s", redact.Text(host), redact.Text(srvAddr), redact.Text(err.Error()))
	}
	return addrs, nil
}

func (r *CustomDNSResolver) lookupDoH(ctx context.Context, host string) ([]netip.Addr, error) {
	switch r.preference {
	case IPPreferenceIPv4Only:
		addrs, err := r.queryDoHRecord(ctx, host, dnsTypeA)
		if err != nil {
			return nil, err
		}
		return OrderAndFilterAddrs(addrs, r.preference)
	case IPPreferenceIPv6Only:
		addrs, err := r.queryDoHRecord(ctx, host, dnsTypeAAAA)
		if err != nil {
			return nil, err
		}
		return OrderAndFilterAddrs(addrs, r.preference)
	case IPPreferenceAuto, IPPreferenceIPv4First, IPPreferenceIPv6First:
		return r.lookupDoHDualStack(ctx, host)
	default:
		return nil, fmt.Errorf("%w: invalid IP preference %v", ports.ErrInvalidArgument, r.preference)
	}
}

func (r *CustomDNSResolver) lookupDoHDualStack(ctx context.Context, host string) ([]netip.Addr, error) {
	var (
		v4Addrs []netip.Addr
		v6Addrs []netip.Addr
		v4Err   error
		v6Err   error
	)
	nurseryErr := conc.RunWait(ctx, func(_ context.Context, n *conc.Nursery) error {
		if err := n.Go(func(qCtx context.Context) error {
			v4Addrs, v4Err = r.queryDoHRecord(qCtx, host, dnsTypeA)
			return nil
		}); err != nil {
			return err
		}
		return n.Go(func(qCtx context.Context) error {
			v6Addrs, v6Err = r.queryDoHRecord(qCtx, host, dnsTypeAAAA)
			return nil
		})
	})
	if nurseryErr != nil {
		return nil, fmt.Errorf("sys: doh lookup %q: %s", redact.Text(host), redact.Text(nurseryErr.Error()))
	}
	if errors.Is(v4Err, ErrMalformedDNSMessage) {
		return nil, v4Err
	}
	if errors.Is(v6Err, ErrMalformedDNSMessage) {
		return nil, v6Err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("sys: doh lookup %q: %w", redact.Text(host), ctxErr)
	}

	combined := make([]netip.Addr, 0, len(v4Addrs)+len(v6Addrs))
	combined = append(combined, v4Addrs...)
	combined = append(combined, v6Addrs...)
	if len(combined) > 0 {
		return OrderAndFilterAddrs(combined, r.preference)
	}
	if v4Err != nil {
		return nil, v4Err
	}
	if v6Err != nil {
		return nil, v6Err
	}
	return nil, fmt.Errorf("%w: no addresses returned for %q", ErrNoMatchingIPAddress, redact.Text(host))
}

func (r *CustomDNSResolver) queryDoHRecord(ctx context.Context, host string, qtype uint16) ([]netip.Addr, error) {
	queryWire, err := encodeDNSQuery(host, qtype)
	if err != nil {
		return nil, err
	}
	attemptCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, r.dohURL, bytes.NewReader(queryWire))
	if err != nil {
		return nil, fmt.Errorf("%w: build request for %s: %s", ErrDoHQueryFailed, redact.URL(r.dohURL), redact.Text(err.Error()))
	}
	req.Header.Set("Content-Type", dohContentType)
	req.Header.Set("Accept", dohContentType)

	resp, err := r.dohClient.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("sys: doh lookup %q: %w", redact.Text(host), ctxErr)
		}
		return nil, fmt.Errorf("%w: %s: %s", ErrDoHQueryFailed, redact.URL(r.dohURL), redact.Text(err.Error()))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDoHErrorDrainBytes))
		return nil, fmt.Errorf("%w: %s returned HTTP %d", ErrDoHQueryFailed, redact.URL(r.dohURL), resp.StatusCode)
	}
	respWire, err := io.ReadAll(io.LimitReader(resp.Body, maxDNSMessageBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("sys: doh lookup %q: %w", redact.Text(host), ctxErr)
		}
		return nil, fmt.Errorf("%w: read response from %s: %s", ErrDoHQueryFailed, redact.URL(r.dohURL), redact.Text(err.Error()))
	}
	if len(respWire) > maxDNSMessageBytes {
		return nil, fmt.Errorf("%w: DoH response exceeds %d bytes", ErrMalformedDNSMessage, maxDNSMessageBytes)
	}
	return decodeDNSResponse(respWire, host, qtype)
}

func customServerNetwork(pref IPPreference) (string, error) {
	switch pref {
	case IPPreferenceIPv4Only:
		return "ip4", nil
	case IPPreferenceIPv6Only:
		return "ip6", nil
	case IPPreferenceAuto, IPPreferenceIPv4First, IPPreferenceIPv6First:
		return "ip", nil
	default:
		return "", fmt.Errorf("%w: invalid IP preference %v", ports.ErrInvalidArgument, pref)
	}
}

func newDoHTransport(timeout time.Duration) *http.Transport {
	return &http.Transport{
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		DialContext:           (&net.Dialer{Timeout: timeout, KeepAlive: defaultDNSDialKeepLive}).DialContext,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       defaultDoHIdleTimeout,
		MaxIdleConns:          defaultDoHMaxIdleConns,
		MaxIdleConnsPerHost:   defaultDoHMaxIdleConns,
	}
}

func checkDoHRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > 0 && via[0] != nil && via[0].URL != nil && req != nil && req.URL != nil &&
		strings.EqualFold(via[0].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return fmt.Errorf(
			"%w: DoH redirect downgrade from %s to %s is forbidden",
			ErrDoHQueryFailed,
			via[0].URL.Scheme,
			req.URL.Scheme,
		)
	}
	target := ""
	if req != nil && req.URL != nil {
		target = redact.URL(req.URL.String())
	}
	return fmt.Errorf("%w: DoH redirects are not allowed (target %s)", ErrDoHQueryFailed, target)
}

func normalizeDNSServers(rawServers []string) ([]string, error) {
	if len(rawServers) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(rawServers))
	for _, raw := range rawServers {
		norm, err := normalizeDNSServerAddr(raw)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, norm) {
			out = append(out, norm)
		}
	}
	return out, nil
}

func normalizeDNSServerAddr(raw string) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: DNS server %q contains control characters", ErrInvalidDNSConfig, redact.Text(raw))
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.Contains(trimmed, "://") {
		return "", fmt.Errorf("%w: invalid DNS server %q", ErrInvalidDNSConfig, redact.Text(raw))
	}
	if addr, err := netip.ParseAddr(trimmed); err == nil {
		return net.JoinHostPort(addr.Unmap().String(), "53"), nil
	}
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		inner := trimmed[1 : len(trimmed)-1]
		addr, err := netip.ParseAddr(inner)
		if err != nil {
			return "", fmt.Errorf("%w: invalid bracketed DNS server %q", ErrInvalidDNSConfig, redact.Text(raw))
		}
		return net.JoinHostPort(addr.Unmap().String(), "53"), nil
	}
	if strings.Contains(trimmed, ":") {
		host, port, err := net.SplitHostPort(trimmed)
		if err != nil || host == "" || strings.ContainsAny(host, " \t/") {
			return "", fmt.Errorf("%w: invalid DNS server %q", ErrInvalidDNSConfig, redact.Text(raw))
		}
		portNum, convErr := strconv.Atoi(port)
		if convErr != nil || portNum < 1 || portNum > 65535 {
			return "", fmt.Errorf("%w: invalid DNS server port in %q", ErrInvalidDNSConfig, redact.Text(raw))
		}
		if addr, addrErr := netip.ParseAddr(host); addrErr == nil {
			host = addr.Unmap().String()
		}
		return net.JoinHostPort(host, strconv.Itoa(portNum)), nil
	}
	if strings.ContainsAny(trimmed, " \t/") {
		return "", fmt.Errorf("%w: invalid DNS server %q", ErrInvalidDNSConfig, redact.Text(raw))
	}
	return net.JoinHostPort(trimmed, "53"), nil
}

func validateDoHURL(raw string, allowInsecureLoopback bool) (string, error) {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return "", fmt.Errorf("%w: DoH URL contains control characters", ErrInvalidDNSConfig)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Opaque != "" {
		return "", fmt.Errorf("%w: invalid DoH URL %q", ErrInvalidDNSConfig, redact.URL(trimmed))
	}
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("%w: DoH URL %q missing host", ErrInvalidDNSConfig, redact.URL(trimmed))
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !allowInsecureLoopback {
			return "", fmt.Errorf("%w: DoH URL %q must use https scheme", ErrInvalidDNSConfig, redact.URL(trimmed))
		}
		if err := requireLoopbackDoHHost(host, trimmed); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("%w: unsupported DoH URL scheme in %q", ErrInvalidDNSConfig, redact.URL(trimmed))
	}
	if port := u.Port(); port != "" {
		portNum, convErr := strconv.Atoi(port)
		if convErr != nil || portNum < 1 || portNum > 65535 {
			return "", fmt.Errorf("%w: invalid DoH URL port in %q", ErrInvalidDNSConfig, redact.URL(trimmed))
		}
	}
	return u.String(), nil
}

func requireLoopbackDoHHost(host, raw string) error {
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !addr.Unmap().IsLoopback() {
		return fmt.Errorf("%w: DoH URL %q must use https scheme for non-loopback host", ErrInvalidDNSConfig, redact.URL(raw))
	}
	return nil
}
