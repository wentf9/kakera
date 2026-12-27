package sys

import "errors"

var (
	ErrInvalidProxyURL        = errors.New("sys: invalid proxy URL")
	ErrUnsupportedProxyScheme = errors.New("sys: unsupported proxy scheme")
	ErrSOCKS5Handshake        = errors.New("sys: socks5 handshake failed")
	ErrSOCKS5Auth             = errors.New("sys: socks5 authentication failed")
	ErrSOCKS5Connect          = errors.New("sys: socks5 connect failed")
	ErrInvalidTargetAddr      = errors.New("sys: invalid target address")
	ErrRouterClosed           = errors.New("sys: proxy router closed")
	ErrInvalidProxyRule       = errors.New("sys: invalid proxy rule")
	ErrInvalidSchedule        = errors.New("sys: invalid rate schedule")
	ErrSchedulerClosed        = errors.New("sys: rate schedule controller closed")
	ErrSchedulerStarted       = errors.New("sys: rate schedule controller already started")
	ErrInvalidDNSConfig       = errors.New("sys: invalid DNS config")
	ErrInvalidDNSResolver     = errors.New("sys: uninitialized DNS resolver")
	ErrNoMatchingIPAddress    = errors.New("sys: no matching IP address")
	ErrMalformedDNSMessage    = errors.New("sys: malformed DNS wire message")
	ErrDoHQueryFailed         = errors.New("sys: DoH query failed")
)
