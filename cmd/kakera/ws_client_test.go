package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

type testWSConn struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialTestWS(t *testing.T, addr, path string) *testWSConn {
	t.Helper()
	conn, status, err := tryDialTestWS(addr, path, "http://ariang.local", nil)
	if err != nil {
		t.Fatalf("dial ws %s%s (status=%d): %v", addr, path, status, err)
	}
	return conn
}

func dialTestWSTLS(t *testing.T, addr, path, origin string, tlsCfg *tls.Config) *testWSConn {
	t.Helper()
	conn, status, err := tryDialTestWS(addr, path, origin, tlsCfg)
	if err != nil {
		t.Fatalf("dial wss %s%s (status=%d): %v", addr, path, status, err)
	}
	return conn
}

func tryDialTestWS(addr, path, origin string, tlsCfg *tls.Config) (*testWSConn, int, error) {
	var (
		conn net.Conn
		err  error
	)
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	if tlsCfg != nil {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("dial %s: %w", addr, err)
	}
	if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		_ = conn.Close()
		return nil, 0, fmt.Errorf("set deadline: %w", err)
	}

	var nonce [16]byte
	if _, err := io.ReadFull(rand.Reader, nonce[:]); err != nil {
		_ = conn.Close()
		return nil, 0, fmt.Errorf("generate ws key: %w", err)
	}
	wsKey := base64.StdEncoding.EncodeToString(nonce[:])

	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n",
		path, addr, wsKey)
	if origin != "" {
		fmt.Fprintf(&reqBuf, "Origin: %s\r\n", origin)
	}
	reqBuf.WriteString("\r\n")
	if _, err := io.WriteString(conn, reqBuf.String()); err != nil {
		_ = conn.Close()
		return nil, 0, fmt.Errorf("write upgrade: %w", err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, 0, fmt.Errorf("read upgrade response: %w", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		_ = conn.Close()
		return nil, resp.StatusCode, fmt.Errorf("upgrade status = %d, want 101", resp.StatusCode)
	}

	sum := sha1.Sum([]byte(wsKey + wsGUID))
	wantAccept := base64.StdEncoding.EncodeToString(sum[:])
	if got := strings.TrimSpace(resp.Header.Get("Sec-WebSocket-Accept")); got != wantAccept {
		_ = conn.Close()
		return nil, resp.StatusCode, fmt.Errorf("Sec-WebSocket-Accept = %q, want %q", got, wantAccept)
	}

	_ = conn.SetDeadline(time.Time{})
	return &testWSConn{conn: conn, br: br}, resp.StatusCode, nil
}

func (c *testWSConn) SendText(payload []byte) error {
	return c.writeMaskedFrame(0x1, payload)
}

const (
	wsOpcodeClose byte = 0x8
	wsOpcodePing  byte = 0x9
	wsOpcodePong  byte = 0xA
)

func (c *testWSConn) ReadText(timeout time.Duration) ([]byte, error) {
	if err := c.conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	defer func() { _ = c.conn.SetReadDeadline(time.Time{}) }()

	var assembled []byte
	for {
		fin, opcode, data, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		switch opcode {
		case wsOpcodePing:
			if err := c.writeMaskedFrame(wsOpcodePong, data); err != nil {
				return nil, err
			}
		case wsOpcodePong:
			continue
		case wsOpcodeClose:
			return nil, io.EOF
		case 0x1, 0x2, 0x0:
			assembled = append(assembled, data...)
			if fin {
				return assembled, nil
			}
		default:
			return nil, fmt.Errorf("unexpected ws opcode 0x%x", opcode)
		}
	}
}

func (c *testWSConn) Close() error {
	_ = c.writeMaskedFrame(wsOpcodeClose, nil)
	return c.conn.Close()
}

func (c *testWSConn) writeMaskedFrame(opcode byte, payload []byte) error {
	var mask [4]byte
	if _, err := io.ReadFull(rand.Reader, mask[:]); err != nil {
		return err
	}
	hdr := make([]byte, 0, 14)
	hdr = append(hdr, 0x80|opcode)
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 0x80|126)
		hdr = binary.BigEndian.AppendUint16(hdr, uint16(n))
	default:
		hdr = append(hdr, 0x80|127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	hdr = append(hdr, mask[:]...)

	masked := make([]byte, n)
	for i, b := range payload {
		masked[i] = b ^ mask[i%4]
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	defer func() { _ = c.conn.SetWriteDeadline(time.Time{}) }()
	if _, err := c.conn.Write(hdr); err != nil {
		return err
	}
	if len(masked) > 0 {
		if _, err := c.conn.Write(masked); err != nil {
			return err
		}
	}
	return nil
}

func (c *testWSConn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = hdr[0]&0x80 != 0
	opcode = hdr[0] & 0x0F
	masked := hdr[1]&0x80 != 0
	length := uint64(hdr[1] & 0x7F)

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > 16<<20 {
		return false, 0, nil, errors.New("ws frame exceeds 16 MiB test limit")
	}

	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload = make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return fin, opcode, payload, nil
}
