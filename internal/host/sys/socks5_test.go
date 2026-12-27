package sys_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type mockSOCKS5Record struct {
	mu           sync.Mutex
	methods      []byte
	authUser     string
	authPass     string
	atyp         byte
	dstAddr      string
	dstPort      uint16
	connected    bool
	handshakeHit chan struct{}
}

type mockSOCKS5Config struct {
	chooseMethod      byte
	expectUser        string
	expectPass        string
	authStatus        byte
	replyCode         byte
	replyBindATYP     byte
	stallAfterGreet   bool
	stallRelease      <-chan struct{}
	echoPayloadPrefix string
}

func runWithMockSOCKS5(
	t *testing.T,
	cfg mockSOCKS5Config,
	fn func(ctx context.Context, proxyAddr string, rec *mockSOCKS5Record),
) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock socks5: %v", err)
	}
	rec := &mockSOCKS5Record{handshakeHit: make(chan struct{})}

	runErr := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if err := n.Go(func(srvCtx context.Context) error {
			conn, accErr := ln.Accept()
			if accErr != nil {
				return nil
			}
			defer func() { _ = conn.Close() }()
			handleMockSOCKS5Conn(srvCtx, conn, cfg, rec)
			return nil
		}); err != nil {
			return err
		}
		fn(ctx, ln.Addr().String(), rec)
		_ = ln.Close()
		return nil
	})
	if runErr != nil {
		t.Fatalf("mock socks5 nursery failed: %v", runErr)
	}
}

func handleMockSOCKS5Conn(ctx context.Context, conn net.Conn, cfg mockSOCKS5Config, rec *mockSOCKS5Record) {
	var hdr [2]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}
	rec.mu.Lock()
	rec.methods = append([]byte(nil), methods...)
	rec.mu.Unlock()

	if cfg.stallAfterGreet {
		close(rec.handshakeHit)
		select {
		case <-cfg.stallRelease:
		case <-ctx.Done():
		}
		return
	}

	if _, err := conn.Write([]byte{0x05, cfg.chooseMethod}); err != nil {
		return
	}
	if cfg.chooseMethod == 0xFF {
		return
	}
	if cfg.chooseMethod == 0x02 {
		if err := handleMockRFC1929(conn, cfg, rec); err != nil {
			return
		}
	}
	handleMockConnectAndEcho(conn, cfg, rec)
}

func handleMockRFC1929(conn net.Conn, cfg mockSOCKS5Config, rec *mockSOCKS5Record) error {
	var authHdr [2]byte
	if _, err := io.ReadFull(conn, authHdr[:]); err != nil {
		return err
	}
	if authHdr[0] != 0x01 {
		return errors.New("bad rfc1929 version")
	}
	uBuf := make([]byte, authHdr[1])
	if _, err := io.ReadFull(conn, uBuf); err != nil {
		return err
	}
	var pLen [1]byte
	if _, err := io.ReadFull(conn, pLen[:]); err != nil {
		return err
	}
	pBuf := make([]byte, pLen[0])
	if _, err := io.ReadFull(conn, pBuf); err != nil {
		return err
	}
	rec.mu.Lock()
	rec.authUser = string(uBuf)
	rec.authPass = string(pBuf)
	rec.mu.Unlock()

	status := cfg.authStatus
	if status == 0x00 && (cfg.expectUser != "" || cfg.expectPass != "") {
		if string(uBuf) != cfg.expectUser || string(pBuf) != cfg.expectPass {
			status = 0x01
		}
	}
	if _, err := conn.Write([]byte{0x01, status}); err != nil {
		return err
	}
	if status != 0x00 {
		return errors.New("auth rejected")
	}
	return nil
}

func handleMockConnectAndEcho(conn net.Conn, cfg mockSOCKS5Config, rec *mockSOCKS5Record) {
	var req [4]byte
	if _, err := io.ReadFull(conn, req[:]); err != nil {
		return
	}
	if req[0] != 0x05 || req[1] != 0x01 || req[2] != 0x00 {
		return
	}
	dstAddr, err := readMockSOCKS5Addr(conn, req[3])
	if err != nil {
		return
	}
	var portBuf [2]byte
	if _, err := io.ReadFull(conn, portBuf[:]); err != nil {
		return
	}
	rec.mu.Lock()
	rec.atyp = req[3]
	rec.dstAddr = dstAddr
	rec.dstPort = binary.BigEndian.Uint16(portBuf[:])
	rec.connected = true
	rec.mu.Unlock()

	reply := buildMockReply(cfg.replyCode, cfg.replyBindATYP)
	if _, err := conn.Write(reply); err != nil || cfg.replyCode != 0x00 {
		return
	}
	buf := make([]byte, 128)
	n, err := conn.Read(buf)
	if err != nil || n == 0 {
		return
	}
	_, _ = conn.Write(append([]byte(cfg.echoPayloadPrefix), buf[:n]...))
}

func readMockSOCKS5Addr(conn net.Conn, atyp byte) (string, error) {
	switch atyp {
	case 0x01:
		var ip [4]byte
		if _, err := io.ReadFull(conn, ip[:]); err != nil {
			return "", err
		}
		return netip.AddrFrom4(ip).String(), nil
	case 0x04:
		var ip [16]byte
		if _, err := io.ReadFull(conn, ip[:]); err != nil {
			return "", err
		}
		return netip.AddrFrom16(ip).String(), nil
	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			return "", err
		}
		dom := make([]byte, l[0])
		if _, err := io.ReadFull(conn, dom); err != nil {
			return "", err
		}
		return string(dom), nil
	default:
		return "", errors.New("unsupported atyp")
	}
}

func buildMockReply(rep, bindATYP byte) []byte {
	switch bindATYP {
	case 0x04:
		out := []byte{0x05, rep, 0x00, 0x04}
		out = append(out, make([]byte, 16)...)
		return append(out, 0x04, 0x38)
	case 0x03:
		dom := "bnd.local"
		out := []byte{0x05, rep, 0x00, 0x03, byte(len(dom))}
		out = append(out, dom...)
		return append(out, 0x04, 0x38)
	default:
		return []byte{0x05, rep, 0x00, 0x01, 127, 0, 0, 1, 0x04, 0x38}
	}
}

type socks5TargetCase struct {
	name          string
	targetAddr    string
	wantATYP      byte
	wantDst       string
	wantPort      uint16
	replyBindATYP byte
}

func runNoAuthTargetCase(t *testing.T, tc socks5TargetCase) {
	t.Helper()
	cfg := mockSOCKS5Config{
		chooseMethod:      0x00,
		replyCode:         0x00,
		replyBindATYP:     tc.replyBindATYP,
		echoPayloadPrefix: "echo:",
	}
	runWithMockSOCKS5(t, cfg, func(ctx context.Context, proxyAddr string, rec *mockSOCKS5Record) {
		target, err := sys.ParseProxyTarget("socks5h://" + proxyAddr)
		if err != nil {
			t.Fatalf("ParseProxyTarget: %v", err)
		}
		conn, err := sys.DialSOCKS5(ctx, target, "tcp", tc.targetAddr)
		if err != nil {
			t.Fatalf("DialSOCKS5: %v", err)
		}
		defer func() { _ = conn.Close() }()

		assertEchoRoundTrip(t, conn, "ping", "echo:ping")
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if !bytes.Equal(rec.methods, []byte{0x00}) {
			t.Errorf("methods = %v, want [0]", rec.methods)
		}
		if rec.atyp != tc.wantATYP || rec.dstAddr != tc.wantDst || rec.dstPort != tc.wantPort {
			t.Errorf("recorded target = (atyp=0x%02x, addr=%q, port=%d), want (0x%02x, %q, %d)",
				rec.atyp, rec.dstAddr, rec.dstPort, tc.wantATYP, tc.wantDst, tc.wantPort)
		}
	})
}

func assertEchoRoundTrip(t *testing.T, conn net.Conn, send, want string) {
	t.Helper()
	if _, err := conn.Write([]byte(send)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	buf := make([]byte, len(want)+16)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if string(buf[:n]) != want {
		t.Fatalf("echoed = %q, want %q", buf[:n], want)
	}
}

func TestDialSOCKS5_NoAuth_IPv4_IPv6_Domain(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []socks5TargetCase{
		{
			name:          "ipv4-target",
			targetAddr:    "203.0.113.7:443",
			wantATYP:      0x01,
			wantDst:       "203.0.113.7",
			wantPort:      443,
			replyBindATYP: 0x01,
		},
		{
			name:          "domain-target-remote-dns",
			targetAddr:    "downloads.example.org:8080",
			wantATYP:      0x03,
			wantDst:       "downloads.example.org",
			wantPort:      8080,
			replyBindATYP: 0x03,
		},
		{
			name:          "ipv6-target",
			targetAddr:    "[2001:db8::42]:8443",
			wantATYP:      0x04,
			wantDst:       "2001:db8::42",
			wantPort:      8443,
			replyBindATYP: 0x04,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runNoAuthTargetCase(t, tc)
		})
	}
}

func TestDialSOCKS5_RFC1929AuthSuccess(t *testing.T) {
	defer goleak.VerifyNone(t)

	cfg := mockSOCKS5Config{
		chooseMethod:      0x02,
		expectUser:        "kakerauser",
		expectPass:        "s3cr3t-pass!",
		authStatus:        0x00,
		replyCode:         0x00,
		echoPayloadPrefix: "ok:",
	}
	runWithMockSOCKS5(t, cfg, func(ctx context.Context, proxyAddr string, rec *mockSOCKS5Record) {
		target, err := sys.ParseProxyTarget("socks5://kakerauser:s3cr3t-pass!@" + proxyAddr)
		if err != nil {
			t.Fatalf("ParseProxyTarget: %v", err)
		}

		conn, err := sys.DialSOCKS5(ctx, target, "tcp", "mirror.example.net:443")
		if err != nil {
			t.Fatalf("DialSOCKS5: %v", err)
		}
		defer func() { _ = conn.Close() }()

		assertEchoRoundTrip(t, conn, "GET", "ok:GET")

		rec.mu.Lock()
		defer rec.mu.Unlock()
		if !bytes.Equal(rec.methods, []byte{0x00, 0x02}) {
			t.Errorf("methods = %v, want [0 2]", rec.methods)
		}
		if rec.authUser != "kakerauser" || rec.authPass != "s3cr3t-pass!" {
			t.Errorf("auth = (%q, %q), want (kakerauser, s3cr3t-pass!)", rec.authUser, rec.authPass)
		}
	})
}

func TestDialSOCKS5_RFC1929AuthFailuresAndConnectErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	t.Run("auth-failure-no-secret-leak", func(t *testing.T) {
		const pw = "WrongSecretPass777"
		cfg := mockSOCKS5Config{
			chooseMethod: 0x02,
			expectUser:   "kakerauser",
			expectPass:   "expected-pass",
			authStatus:   0x01,
		}
		runWithMockSOCKS5(t, cfg, func(ctx context.Context, proxyAddr string, _ *mockSOCKS5Record) {
			target, err := sys.ParseProxyTarget("socks5://kakerauser:" + pw + "@" + proxyAddr)
			if err != nil {
				t.Fatalf("ParseProxyTarget: %v", err)
			}

			_, err = sys.DialSOCKS5(ctx, target, "tcp", "example.com:443")
			if !errors.Is(err, sys.ErrSOCKS5Auth) {
				t.Fatalf("DialSOCKS5 error = %v, want ErrSOCKS5Auth", err)
			}
			if strings.Contains(err.Error(), pw) {
				t.Fatalf("auth error leaked password: %v", err)
			}
		})
	})

	t.Run("server-demands-auth-without-client-creds", func(t *testing.T) {
		cfg := mockSOCKS5Config{chooseMethod: 0x02}
		runWithMockSOCKS5(t, cfg, func(ctx context.Context, proxyAddr string, _ *mockSOCKS5Record) {
			target := ports.ProxyTarget{Kind: ports.ProxyKindSOCKS5, Address: proxyAddr}
			if _, err := sys.DialSOCKS5(ctx, target, "tcp", "example.com:443"); !errors.Is(err, sys.ErrSOCKS5Auth) {
				t.Fatalf("DialSOCKS5 error = %v, want ErrSOCKS5Auth", err)
			}
		})
	})

	t.Run("no-acceptable-methods", func(t *testing.T) {
		cfg := mockSOCKS5Config{chooseMethod: 0xFF}
		runWithMockSOCKS5(t, cfg, func(ctx context.Context, proxyAddr string, _ *mockSOCKS5Record) {
			target := ports.ProxyTarget{Kind: ports.ProxyKindSOCKS5, Address: proxyAddr}
			if _, err := sys.DialSOCKS5(ctx, target, "tcp", "example.com:443"); !errors.Is(err, sys.ErrSOCKS5Auth) {
				t.Fatalf("DialSOCKS5 error = %v, want ErrSOCKS5Auth", err)
			}
		})
	})

	for _, code := range []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08} {
		cfg := mockSOCKS5Config{chooseMethod: 0x00, replyCode: code}
		runWithMockSOCKS5(t, cfg, func(ctx context.Context, proxyAddr string, _ *mockSOCKS5Record) {
			target := ports.ProxyTarget{Kind: ports.ProxyKindSOCKS5, Address: proxyAddr}
			if _, err := sys.DialSOCKS5(ctx, target, "tcp", "example.com:443"); !errors.Is(err, sys.ErrSOCKS5Connect) {
				t.Fatalf("reply 0x%02x error = %v, want ErrSOCKS5Connect", code, err)
			}
		})
	}
}

func TestDialSOCKS5_ContextCancelMidHandshake(t *testing.T) {
	defer goleak.VerifyNone(t)

	release := make(chan struct{})
	cfg := mockSOCKS5Config{
		stallAfterGreet: true,
		stallRelease:    release,
	}
	runWithMockSOCKS5(t, cfg, func(_ context.Context, proxyAddr string, rec *mockSOCKS5Record) {
		dialCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer close(release)

		target := ports.ProxyTarget{Kind: ports.ProxyKindSOCKS5, Address: proxyAddr}
		var dialErr error
		err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
			if goErr := n.Go(func(_ context.Context) error {
				_, dialErr = sys.DialSOCKS5(dialCtx, target, "tcp", "example.com:443")
				return nil
			}); goErr != nil {
				return goErr
			}
			select {
			case <-rec.handshakeHit:
				cancel()
			case <-time.After(3 * time.Second):
				t.Error("timed out waiting for mock socks5 server to receive greeting")
				cancel()
			}
			return nil
		})
		if err != nil {
			t.Fatalf("nursery: %v", err)
		}
		if !errors.Is(dialErr, context.Canceled) {
			t.Fatalf("DialSOCKS5 after cancel = %v, want context.Canceled", dialErr)
		}
	})

	t.Run("deadline-exceeded-mid-handshake", func(t *testing.T) {
		rel := make(chan struct{})
		timeoutCfg := mockSOCKS5Config{
			stallAfterGreet: true,
			stallRelease:    rel,
		}
		runWithMockSOCKS5(t, timeoutCfg, func(_ context.Context, proxyAddr string, _ *mockSOCKS5Record) {
			defer close(rel)
			dialCtx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
			defer cancel()
			target := ports.ProxyTarget{Kind: ports.ProxyKindSOCKS5, Address: proxyAddr}
			if _, err := sys.DialSOCKS5(dialCtx, target, "tcp", "example.com:443"); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("DialSOCKS5 timeout = %v, want context.DeadlineExceeded", err)
			}
		})
	})
}

func TestDialSOCKS5_InvalidInputsFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	httpTarget := ports.ProxyTarget{Kind: ports.ProxyKindHTTP, Address: "127.0.0.1:8080"}
	if _, err := sys.DialSOCKS5(context.Background(), httpTarget, "tcp", "example.com:443"); !errors.Is(err, sys.ErrInvalidProxyURL) {
		t.Fatalf("DialSOCKS5(HTTP proxy) = %v, want ErrInvalidProxyURL", err)
	}

	validTarget := ports.ProxyTarget{Kind: ports.ProxyKindSOCKS5, Address: "127.0.0.1:1080"}
	if _, err := sys.DialSOCKS5(context.Background(), validTarget, "udp", "example.com:443"); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("DialSOCKS5(udp) = %v, want ErrInvalidArgument", err)
	}
	longHost := strings.Repeat("a", 256) + ":443"
	if _, err := sys.DialSOCKS5(context.Background(), validTarget, "tcp", longHost); !errors.Is(err, sys.ErrInvalidTargetAddr) {
		t.Fatalf("DialSOCKS5(long domain) = %v, want ErrInvalidTargetAddr", err)
	}
	if _, err := sys.DialSOCKS5(context.Background(), validTarget, "tcp", "example.com:0"); !errors.Is(err, sys.ErrInvalidTargetAddr) {
		t.Fatalf("DialSOCKS5(port 0) = %v, want ErrInvalidTargetAddr", err)
	}
}
