package sys

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/ports"
)

const (
	socks5Version        byte = 0x05
	socks5MethodNoAuth   byte = 0x00
	socks5MethodUserPass byte = 0x02
	socks5MethodNoAccept byte = 0xFF

	socks5AuthVersion byte = 0x01
	socks5AuthSuccess byte = 0x00

	socks5CmdConnect byte = 0x01
	socks5Reserved   byte = 0x00

	socks5AddrIPv4   byte = 0x01
	socks5AddrDomain byte = 0x03
	socks5AddrIPv6   byte = 0x04

	socks5ReplySucceeded byte = 0x00

	maxSOCKS5DomainLen = 255
)

type socks5Target struct {
	host  string
	port  uint16
	ip    netip.Addr
	hasIP bool
}

func DialSOCKS5(ctx context.Context, proxy ports.ProxyTarget, network, addr string) (net.Conn, error) {
	target, hasAuth, err := validateSOCKS5Inputs(ctx, proxy, network, addr)
	if err != nil {
		return nil, err
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", proxy.Address)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("%w: dial proxy %s: %s", ErrSOCKS5Handshake, proxy.String(), redact.Text(err.Error()))
	}
	if err := runSOCKS5HandshakeWithContext(ctx, conn, proxy, target, hasAuth); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func validateSOCKS5Inputs(ctx context.Context, proxy ports.ProxyTarget, network, addr string) (socks5Target, bool, error) {
	if ctx == nil {
		return socks5Target{}, false, fmt.Errorf("%w: nil context", ports.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return socks5Target{}, false, err
	}
	if !proxy.IsValid() || proxy.Kind != ports.ProxyKindSOCKS5 {
		return socks5Target{}, false, fmt.Errorf("%w: expected valid SOCKS5 proxy target, got %s", ErrInvalidProxyURL, proxy.String())
	}
	switch network {
	case "tcp", "tcp4", "tcp6":
	default:
		return socks5Target{}, false, fmt.Errorf("%w: unsupported SOCKS5 network %q", ports.ErrInvalidArgument, redact.Text(network))
	}
	hasAuth := proxy.Username != "" || proxy.Password.IsValid()
	if len(proxy.Username) > maxSOCKS5CredLen || proxy.Password.Len() > maxSOCKS5CredLen {
		return socks5Target{}, false, fmt.Errorf("%w: credentials exceed %d bytes", ErrSOCKS5Auth, maxSOCKS5CredLen)
	}
	target, err := parseSOCKS5Target(addr)
	if err != nil {
		return socks5Target{}, false, err
	}
	return target, hasAuth, nil
}

func parseSOCKS5Target(addr string) (socks5Target, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return socks5Target{}, fmt.Errorf("%w: %q", ErrInvalidTargetAddr, redact.Text(addr))
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum < 1 || portNum > 65535 {
		return socks5Target{}, fmt.Errorf("%w: invalid port in %q", ErrInvalidTargetAddr, redact.Text(addr))
	}
	if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
		if ip.Zone() != "" {
			return socks5Target{}, fmt.Errorf("%w: IPv6 zone IDs are not supported by SOCKS5", ErrInvalidTargetAddr)
		}
		return socks5Target{host: host, port: uint16(portNum), ip: ip.Unmap(), hasIP: true}, nil
	}
	if len(host) > maxSOCKS5DomainLen {
		return socks5Target{}, fmt.Errorf("%w: domain length %d exceeds %d", ErrInvalidTargetAddr, len(host), maxSOCKS5DomainLen)
	}
	return socks5Target{host: host, port: uint16(portNum)}, nil
}

func runSOCKS5HandshakeWithContext(
	ctx context.Context,
	conn net.Conn,
	proxy ports.ProxyTarget,
	target socks5Target,
	hasAuth bool,
) error {
	// Expire via AfterFunc instead of upfront conn.SetDeadline: Go netpoll timers can fire before context timers, returning i/o timeout while ctx.Err()==nil.
	cancelDone := make(chan struct{})
	var canceled atomic.Bool
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		canceled.Store(true)
		_ = conn.SetDeadline(time.Unix(1, 0))
	})

	hsErr := socks5Handshake(conn, proxy, target, hasAuth)

	if !stopCancel() {
		<-cancelDone
	}
	if canceled.Load() || ctx.Err() != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
	}
	return hsErr
}

func socks5Handshake(conn net.Conn, proxy ports.ProxyTarget, target socks5Target, hasAuth bool) error {
	method, err := socks5NegotiateMethod(conn, hasAuth)
	if err != nil {
		return err
	}
	switch method {
	case socks5MethodNoAuth:
	case socks5MethodUserPass:
		if !hasAuth {
			return fmt.Errorf("%w: server selected username/password auth without client credentials", ErrSOCKS5Auth)
		}
		if err := socks5AuthenticateUserPass(conn, proxy.Username, proxy.Password); err != nil {
			return err
		}
	case socks5MethodNoAccept:
		return fmt.Errorf("%w: proxy rejected all offered authentication methods", ErrSOCKS5Auth)
	default:
		return fmt.Errorf("%w: unsupported authentication method 0x%02x", ErrSOCKS5Handshake, method)
	}
	if err := socks5SendConnect(conn, target); err != nil {
		return err
	}
	return socks5ReadConnectReply(conn)
}

func socks5NegotiateMethod(conn net.Conn, hasAuth bool) (byte, error) {
	var greeting []byte
	if hasAuth {
		greeting = []byte{socks5Version, 2, socks5MethodNoAuth, socks5MethodUserPass}
	} else {
		greeting = []byte{socks5Version, 1, socks5MethodNoAuth}
	}
	if err := writeFull(conn, greeting); err != nil {
		return 0, fmt.Errorf("%w: write greeting: %s", ErrSOCKS5Handshake, redact.Text(err.Error()))
	}
	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return 0, fmt.Errorf("%w: read method selection: %s", ErrSOCKS5Handshake, redact.Text(err.Error()))
	}
	if resp[0] != socks5Version {
		return 0, fmt.Errorf("%w: unexpected SOCKS version 0x%02x", ErrSOCKS5Handshake, resp[0])
	}
	return resp[1], nil
}

func socks5AuthenticateUserPass(conn net.Conn, username string, password secret.Box) error {
	pw, _ := password.Reveal()
	if len(username) > maxSOCKS5CredLen || len(pw) > maxSOCKS5CredLen {
		return fmt.Errorf("%w: credentials exceed %d bytes", ErrSOCKS5Auth, maxSOCKS5CredLen)
	}
	pkt := make([]byte, 3+len(username)+len(pw))
	pkt[0] = socks5AuthVersion
	pkt[1] = byte(len(username))
	copy(pkt[2:], username)
	pkt[2+len(username)] = byte(len(pw))
	copy(pkt[3+len(username):], pw)
	if writeErr := writeFull(conn, pkt); writeErr != nil {
		return fmt.Errorf("%w: write auth packet: %s", ErrSOCKS5Auth, redact.Text(writeErr.Error()))
	}

	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return fmt.Errorf("%w: read auth response: %s", ErrSOCKS5Auth, redact.Text(err.Error()))
	}
	if resp[0] != socks5AuthVersion {
		return fmt.Errorf("%w: unexpected RFC 1929 auth version 0x%02x", ErrSOCKS5Auth, resp[0])
	}
	if resp[1] != socks5AuthSuccess {
		return fmt.Errorf("%w: credentials rejected (status 0x%02x)", ErrSOCKS5Auth, resp[1])
	}
	return nil
}

func socks5SendConnect(conn net.Conn, target socks5Target) error {
	req := make([]byte, 0, 4+maxSOCKS5DomainLen+3)
	req = append(req, socks5Version, socks5CmdConnect, socks5Reserved)
	switch {
	case target.hasIP && target.ip.Is4():
		ip4 := target.ip.As4()
		req = append(req, socks5AddrIPv4)
		req = append(req, ip4[:]...)
	case target.hasIP && target.ip.Is6():
		ip6 := target.ip.As16()
		req = append(req, socks5AddrIPv6)
		req = append(req, ip6[:]...)
	default:
		req = append(req, socks5AddrDomain, byte(len(target.host)))
		req = append(req, target.host...)
	}
	req = binary.BigEndian.AppendUint16(req, target.port)
	if err := writeFull(conn, req); err != nil {
		return fmt.Errorf("%w: write connect request: %s", ErrSOCKS5Handshake, redact.Text(err.Error()))
	}
	return nil
}

func socks5ReadConnectReply(conn net.Conn) error {
	var hdr [4]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return fmt.Errorf("%w: read connect reply header: %s", ErrSOCKS5Handshake, redact.Text(err.Error()))
	}
	if hdr[0] != socks5Version {
		return fmt.Errorf("%w: unexpected reply version 0x%02x", ErrSOCKS5Handshake, hdr[0])
	}
	if hdr[1] != socks5ReplySucceeded {
		return fmt.Errorf("%w: %s (code 0x%02x)", ErrSOCKS5Connect, socks5ReplyMessage(hdr[1]), hdr[1])
	}
	return drainSOCKS5BindAddr(conn, hdr[3])
}

func drainSOCKS5BindAddr(conn net.Conn, atyp byte) error {
	var discard [maxSOCKS5DomainLen + 2]byte
	switch atyp {
	case socks5AddrIPv4:
		if _, err := io.ReadFull(conn, discard[:4+2]); err != nil {
			return fmt.Errorf("%w: read IPv4 bind address: %s", ErrSOCKS5Handshake, redact.Text(err.Error()))
		}
		return nil
	case socks5AddrIPv6:
		if _, err := io.ReadFull(conn, discard[:16+2]); err != nil {
			return fmt.Errorf("%w: read IPv6 bind address: %s", ErrSOCKS5Handshake, redact.Text(err.Error()))
		}
		return nil
	case socks5AddrDomain:
		var lenBuf [1]byte
		if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
			return fmt.Errorf("%w: read domain bind length: %s", ErrSOCKS5Handshake, redact.Text(err.Error()))
		}
		n := int(lenBuf[0]) + 2
		if _, err := io.ReadFull(conn, discard[:n]); err != nil {
			return fmt.Errorf("%w: read domain bind address: %s", ErrSOCKS5Handshake, redact.Text(err.Error()))
		}
		return nil
	default:
		return fmt.Errorf("%w: unsupported reply address type 0x%02x", ErrSOCKS5Handshake, atyp)
	}
}

func socks5ReplyMessage(code byte) string {
	switch code {
	case 0x01:
		return "general SOCKS server failure"
	case 0x02:
		return "connection not allowed by ruleset"
	case 0x03:
		return "network unreachable"
	case 0x04:
		return "host unreachable"
	case 0x05:
		return "connection refused"
	case 0x06:
		return "TTL expired"
	case 0x07:
		return "command not supported"
	case 0x08:
		return "address type not supported"
	default:
		return "unknown reply error"
	}
}

func writeFull(w io.Writer, buf []byte) error {
	for len(buf) > 0 {
		n, err := w.Write(buf)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		buf = buf[n:]
	}
	return nil
}
