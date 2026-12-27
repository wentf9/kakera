package extproto

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wentf9/kakera/core/conc"
)

type testTLSMaterial struct {
	serverCfg *tls.Config
	clientCfg *tls.Config
}

func generateLoopbackTLS(t *testing.T) testTLSMaterial {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("x509.CreateCertificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("x509.ParseCertificate: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	tlsCert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}
	return testTLSMaterial{
		serverCfg: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{tlsCert},
		},
		clientCfg: &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    pool,
			ServerName: "127.0.0.1",
		},
	}
}

type mockFTPServer struct {
	ln          net.Listener
	nursery     *conc.Nursery
	user        string
	pass        string
	files       map[string][]byte
	tlsCfg      *tls.Config
	implicitTLS bool
	useEPSV     bool
	slowDelay   time.Duration

	mu          sync.Mutex
	seenCmds    []string
	restOffsets []int64
	conns       map[net.Conn]struct{}
}

func startMockFTPServer(
	t *testing.T,
	user, pass string,
	files map[string][]byte,
	tlsCfg *tls.Config,
	implicitTLS bool,
	useEPSV bool,
) *mockFTPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(ftp): %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("conc.NewNursery(ftp): %v", err)
	}
	srv := &mockFTPServer{
		ln:          ln,
		nursery:     nursery,
		user:        user,
		pass:        pass,
		files:       files,
		tlsCfg:      tlsCfg,
		implicitTLS: implicitTLS,
		useEPSV:     useEPSV,
		conns:       make(map[net.Conn]struct{}),
	}
	if err := nursery.Go(srv.acceptLoop); err != nil {
		_ = ln.Close()
		_ = nursery.Close()
		t.Fatalf("nursery.Go(ftp): %v", err)
	}
	return srv
}

func (s *mockFTPServer) Addr() string {
	return s.ln.Addr().String()
}

func (s *mockFTPServer) Close() {
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	_ = s.nursery.Close()
}

func (s *mockFTPServer) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.seenCmds))
	copy(out, s.seenCmds)
	return out
}

func (s *mockFTPServer) RestOffsets() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]int64, len(s.restOffsets))
	copy(out, s.restOffsets)
	return out
}

func (s *mockFTPServer) recordCmd(cmd string) {
	s.mu.Lock()
	s.seenCmds = append(s.seenCmds, cmd)
	s.mu.Unlock()
}

func (s *mockFTPServer) recordRest(off int64) {
	s.mu.Lock()
	s.restOffsets = append(s.restOffsets, off)
	s.mu.Unlock()
}

func (s *mockFTPServer) acceptLoop(ctx context.Context) error {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return nil
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		c := conn
		_ = s.nursery.Go(func(gCtx context.Context) error {
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.serveConn(gCtx, c)
			return nil
		})
	}
}

type mockFTPSession struct {
	srv     *mockFTPServer
	conn    net.Conn
	reader  *bufio.Reader
	authed  bool
	gotUser string
	restOff int64
	protP   bool
	dataLn  net.Listener
}

func (ms *mockFTPSession) closeDataLn() {
	if ms.dataLn != nil {
		_ = ms.dataLn.Close()
		ms.dataLn = nil
	}
}

func (ms *mockFTPSession) reply(msg string) {
	_, _ = io.WriteString(ms.conn, msg+"\r\n")
}

func (s *mockFTPServer) serveConn(ctx context.Context, conn net.Conn) {
	if s.implicitTLS && s.tlsCfg != nil {
		tc := tls.Server(conn, s.tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			return
		}
		conn = tc
	}
	ms := &mockFTPSession{
		srv:    s,
		conn:   conn,
		reader: bufio.NewReader(conn),
	}
	defer ms.closeDataLn()
	ms.reply("220 Kakera-mock-ftp ready")

	for {
		line, err := ms.reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, arg, _ := strings.Cut(line, " ")
		verb = strings.ToUpper(strings.TrimSpace(verb))
		s.recordCmd(verb)
		if err := ms.dispatch(ctx, verb, arg); err != nil {
			return
		}
	}
}

func (ms *mockFTPSession) dispatch(ctx context.Context, verb, arg string) error {
	switch verb {
	case "AUTH":
		return ms.handleAuth(ctx, arg)
	case "USER":
		ms.gotUser = arg
		ms.reply("331 Password required")
	case "PASS":
		ms.handlePass(arg)
	case "PBSZ":
		ms.reply("200 PBSZ=0")
	case "PROT":
		ms.protP = strings.EqualFold(arg, "P")
		ms.reply("200 PROT set")
	case "TYPE":
		ms.reply("200 Switching to Binary mode")
	case "SIZE":
		ms.handleSize(arg)
	case "REST":
		ms.handleRest(arg)
	case "EPSV":
		ms.handleEPSV()
	case "PASV":
		ms.handlePASV()
	case "RETR":
		return ms.handleRetr(ctx, arg)
	case "QUIT":
		ms.reply("221 Goodbye")
		return io.EOF
	default:
		ms.reply("502 Command not implemented")
	}
	return nil
}

func (ms *mockFTPSession) handleAuth(ctx context.Context, arg string) error {
	if !strings.EqualFold(arg, "TLS") || ms.srv.tlsCfg == nil {
		ms.reply("502 AUTH unsupported")
		return nil
	}
	ms.reply("234 Proceed with TLS")
	tc := tls.Server(ms.conn, ms.srv.tlsCfg)
	if err := tc.HandshakeContext(ctx); err != nil {
		return err
	}
	ms.conn = tc
	ms.reader = bufio.NewReader(tc)
	return nil
}

func (ms *mockFTPSession) handlePass(arg string) {
	if ms.gotUser == ms.srv.user && arg == ms.srv.pass {
		ms.authed = true
		ms.reply("230 Login successful")
		return
	}
	ms.reply("530 Login incorrect")
}

func (ms *mockFTPSession) handleSize(arg string) {
	if !ms.authed {
		ms.reply("530 Not logged in")
		return
	}
	if data, ok := ms.srv.files[arg]; ok {
		ms.reply(fmt.Sprintf("213 %d", len(data)))
		return
	}
	ms.reply("550 File not found")
}

func (ms *mockFTPSession) handleRest(arg string) {
	off, err := strconv.ParseInt(strings.TrimSpace(arg), 10, 64)
	if err != nil || off < 0 {
		ms.reply("501 Bad REST offset")
		return
	}
	ms.restOff = off
	ms.srv.recordRest(off)
	ms.reply("350 Restart position accepted")
}

func (ms *mockFTPSession) handleEPSV() {
	if !ms.srv.useEPSV {
		ms.reply("502 EPSV disabled")
		return
	}
	ms.closeDataLn()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		ms.reply("425 Cannot open passive socket")
		return
	}
	ms.dataLn = ln
	port := ln.Addr().(*net.TCPAddr).Port
	ms.reply(fmt.Sprintf("229 Entering Extended Passive Mode (|||%d|)", port))
}

func (ms *mockFTPSession) handlePASV() {
	ms.closeDataLn()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		ms.reply("425 Cannot open passive socket")
		return
	}
	ms.dataLn = ln
	port := ln.Addr().(*net.TCPAddr).Port
	ms.reply(fmt.Sprintf("227 Entering Passive Mode (127,0,0,1,%d,%d)", port/256, port%256))
}

func (ms *mockFTPSession) handleRetr(ctx context.Context, arg string) error {
	if !ms.authed {
		ms.reply("530 Not logged in")
		return nil
	}
	payload, ok := ms.srv.files[arg]
	if !ok {
		ms.reply("550 File not found")
		ms.closeDataLn()
		return nil
	}
	if ms.dataLn == nil {
		ms.reply("425 Use PASV first")
		return nil
	}
	ms.reply("150 Opening BINARY mode data connection")
	dc, err := ms.dataLn.Accept()
	ms.closeDataLn()
	if err != nil {
		ms.reply("425 Accept failed")
		return nil
	}
	if ms.protP && ms.srv.tlsCfg != nil {
		tc := tls.Server(dc, ms.srv.tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			_ = dc.Close()
			return err
		}
		dc = tc
	}
	sendSlice := payload
	if ms.restOff > 0 && ms.restOff <= int64(len(payload)) {
		sendSlice = payload[ms.restOff:]
	}
	ms.restOff = 0
	writePayloadSlowOrFast(ctx, dc, sendSlice, ms.srv.slowDelay)
	_ = dc.Close()
	ms.reply("226 Transfer complete")
	return nil
}

func writePayloadSlowOrFast(ctx context.Context, w io.Writer, data []byte, stepDelay time.Duration) {
	if stepDelay <= 0 {
		_, _ = w.Write(data)
		return
	}
	const step = 4096
	for len(data) > 0 {
		n := min(len(data), step)
		if _, err := w.Write(data[:n]); err != nil {
			return
		}
		data = data[n:]
		timer := time.NewTimer(stepDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

type mockWebDAVServer struct {
	srv            *httptest.Server
	user           string
	pass           string
	files          map[string][]byte
	headDisallowed bool
	slowDelay      time.Duration

	mu             sync.Mutex
	seenMethods    []string
	seenRangeHdrs  []string
	propfindHits   atomic.Int32
	authFailureHit atomic.Int32
}

func startMockWebDAVServer(t *testing.T, user, pass string, files map[string][]byte, headDisallowed bool) *mockWebDAVServer {
	t.Helper()
	m := &mockWebDAVServer{
		user:           user,
		pass:           pass,
		files:          files,
		headDisallowed: headDisallowed,
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	return m
}

func (m *mockWebDAVServer) Close() { m.srv.Close() }

func (m *mockWebDAVServer) HostPort() string {
	return strings.TrimPrefix(m.srv.URL, "http://")
}

func (m *mockWebDAVServer) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.seenMethods = append(m.seenMethods, r.Method)
	if rh := r.Header.Get("Range"); rh != "" {
		m.seenRangeHdrs = append(m.seenRangeHdrs, rh)
	}
	m.mu.Unlock()

	if m.user != "" || m.pass != "" {
		u, p, ok := r.BasicAuth()
		if !ok || u != m.user || p != m.pass {
			m.authFailureHit.Add(1)
			w.Header().Set("WWW-Authenticate", `Basic realm="Kakera-webdav"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}

	data, ok := m.files[r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	sum := sha256.Sum256(data)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	lastMod := "Wed, 21 Oct 2025 07:28:00 GMT"

	switch r.Method {
	case http.MethodHead:
		if m.headDisallowed {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", lastMod)
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
	case "PROPFIND":
		m.propfindHits.Add(1)
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = fmt.Fprintf(w,
			`<?xml version="1.0" encoding="utf-8"?>`+
				`<D:multistatus xmlns:D="DAV:"><D:response><D:propstat><D:prop>`+
				`<D:getcontentlength>%d</D:getcontentlength>`+
				`<D:getetag>%s</D:getetag>`+
				`<D:getlastmodified>%s</D:getlastmodified>`+
				`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`,
			len(data), etag, lastMod,
		)
	case http.MethodGet:
		serveRangedHTTPPayload(w, r, data, etag, lastMod, m.slowDelay)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func serveRangedHTTPPayload(w http.ResponseWriter, r *http.Request, data []byte, etag, lastMod string, slowDelay time.Duration) {
	w.Header().Set("ETag", etag)
	w.Header().Set("Last-Modified", lastMod)
	w.Header().Set("Accept-Ranges", "bytes")

	rangeHdr := r.Header.Get("Range")
	if strings.HasPrefix(rangeHdr, "bytes=") {
		spec := strings.TrimPrefix(rangeHdr, "bytes=")
		startStr, _, _ := strings.Cut(spec, "-")
		start, err := strconv.ParseInt(startStr, 10, 64)
		if err != nil || start < 0 || start >= int64(len(data)) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		slice := data[start:]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		writePayloadSlowOrFast(r.Context(), w, slice, slowDelay)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	writePayloadSlowOrFast(r.Context(), w, data, slowDelay)
}

type mockS3Server struct {
	srv         *httptest.Server
	accessKeyID string
	secretKey   string
	region      string
	objects     map[string][]byte
	slowDelay   time.Duration

	mu              sync.Mutex
	verifiedCount   int
	rejectedCount   int
	verifiedHeaders []string
}

func startMockS3Server(t *testing.T, accessKeyID, secretKey, region string, objects map[string][]byte) *mockS3Server {
	t.Helper()
	m := &mockS3Server{
		accessKeyID: accessKeyID,
		secretKey:   secretKey,
		region:      region,
		objects:     objects,
	}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	return m
}

func (m *mockS3Server) Close()      { m.srv.Close() }
func (m *mockS3Server) URL() string { return m.srv.URL }

func (m *mockS3Server) VerifiedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.verifiedCount
}

func (m *mockS3Server) handle(w http.ResponseWriter, r *http.Request) {
	if err := m.verifyAWSv4(r); err != nil {
		m.mu.Lock()
		m.rejectedCount++
		m.mu.Unlock()
		http.Error(w, "SignatureDoesNotMatch: "+err.Error(), http.StatusForbidden)
		return
	}
	m.mu.Lock()
	m.verifiedCount++
	m.verifiedHeaders = append(m.verifiedHeaders, r.Header.Get("Authorization"))
	m.mu.Unlock()

	data, ok := m.objects[r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	sum := sha256.Sum256(data)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	lastMod := "Wed, 21 Oct 2025 07:28:00 GMT"

	if r.Method == http.MethodHead {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.Header().Set("ETag", etag)
		w.Header().Set("Last-Modified", lastMod)
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		return
	}
	if im := r.Header.Get("If-Match"); im != "" && im != etag {
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	serveRangedHTTPPayload(w, r, data, etag, lastMod, m.slowDelay)
}

func (m *mockS3Server) verifyAWSv4(r *http.Request) error {
	amzDate := r.Header.Get("X-Amz-Date")
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	auth := r.Header.Get("Authorization")
	if amzDate == "" || payloadHash != emptyPayloadSHA256 {
		return fmt.Errorf("missing or invalid X-Amz-Date / X-Amz-Content-Sha256")
	}
	const prefix = "AWS4-HMAC-SHA256 "
	if !strings.HasPrefix(auth, prefix) {
		return fmt.Errorf("missing AWS4-HMAC-SHA256 Authorization prefix")
	}

	fields := make(map[string]string)
	for _, part := range strings.Split(strings.TrimPrefix(auth, prefix), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok {
			fields[k] = v
		}
	}
	dateStamp := amzDate[:8]
	wantScope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, m.region)
	wantCred := m.accessKeyID + "/" + wantScope
	if fields["Credential"] != wantCred {
		return fmt.Errorf("credential mismatch: got %q, want %q", fields["Credential"], wantCred)
	}
	signedList := strings.Split(fields["SignedHeaders"], ";")
	if len(signedList) == 0 {
		return fmt.Errorf("empty SignedHeaders")
	}
	var ch strings.Builder
	for _, name := range signedList {
		var val string
		if name == "host" {
			val = normalizeHeaderValue(r.Host)
		} else {
			vals := r.Header.Values(name)
			norm := make([]string, len(vals))
			for i, v := range vals {
				norm[i] = normalizeHeaderValue(v)
			}
			val = strings.Join(norm, ",")
		}
		ch.WriteString(name + ":" + val + "\n")
	}

	canonicalReq := strings.Join([]string{
		r.Method,
		awsURIEncode(r.URL.Path, false),
		normalizeAWSQuery(r.URL.RawQuery),
		ch.String(),
		fields["SignedHeaders"],
		payloadHash,
	}, "\n")
	reqHash := sha256.Sum256([]byte(canonicalReq))
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		wantScope,
		hex.EncodeToString(reqHash[:]),
	}, "\n")

	kDate := testHMAC([]byte("AWS4"+m.secretKey), []byte(dateStamp))
	kRegion := testHMAC(kDate, []byte(m.region))
	kService := testHMAC(kRegion, []byte("s3"))
	kSigning := testHMAC(kService, []byte("aws4_request"))
	wantSig := hex.EncodeToString(testHMAC(kSigning, []byte(stringToSign)))
	if !hmac.Equal([]byte(fields["Signature"]), []byte(wantSig)) {
		return fmt.Errorf("signature mismatch: got %s, want %s", fields["Signature"], wantSig)
	}
	return nil
}

func testHMAC(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(data)
	return mac.Sum(nil)
}

type mockSFTPServer struct {
	ln          net.Listener
	nursery     *conc.Nursery
	hostSigner  ssh.Signer
	serverCfg   *ssh.ServerConfig
	files       map[string][]byte
	slowDelay   time.Duration
	mu          sync.Mutex
	conns       map[net.Conn]struct{}
	readOffsets []uint64
}

func generateTestSSHKey(t *testing.T) (ssh.Signer, []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey(ssh): %v", err)
	}
	der, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("x509.MarshalECPrivateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
	signer, err := ssh.ParsePrivateKey(pemBytes)
	if err != nil {
		t.Fatalf("ssh.ParsePrivateKey: %v", err)
	}
	return signer, pemBytes
}

func startMockSFTPServer(
	t *testing.T,
	wantUser, wantPass string,
	allowedPubKey ssh.PublicKey,
	files map[string][]byte,
) *mockSFTPServer {
	t.Helper()
	hostSigner, _ := generateTestSSHKey(t)
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == wantUser && string(pass) == wantPass {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("bad credentials")
		},
	}
	if allowedPubKey != nil {
		cfg.PublicKeyCallback = func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if c.User() == wantUser && bytes.Equal(key.Marshal(), allowedPubKey.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unknown public key")
		}
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(sftp): %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("conc.NewNursery(sftp): %v", err)
	}
	srv := &mockSFTPServer{
		ln:         ln,
		nursery:    nursery,
		hostSigner: hostSigner,
		serverCfg:  cfg,
		files:      files,
		conns:      make(map[net.Conn]struct{}),
	}
	if err := nursery.Go(srv.acceptLoop); err != nil {
		_ = ln.Close()
		_ = nursery.Close()
		t.Fatalf("nursery.Go(sftp): %v", err)
	}
	return srv
}

func (s *mockSFTPServer) Addr() string           { return s.ln.Addr().String() }
func (s *mockSFTPServer) HostKey() ssh.PublicKey { return s.hostSigner.PublicKey() }
func (s *mockSFTPServer) ReadOffsets() []uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]uint64, len(s.readOffsets))
	copy(out, s.readOffsets)
	return out
}

func (s *mockSFTPServer) Close() {
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	_ = s.nursery.Close()
}

func (s *mockSFTPServer) acceptLoop(ctx context.Context) error {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return nil
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()
		c := conn
		_ = s.nursery.Go(func(gCtx context.Context) error {
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.serveSSHConn(gCtx, c)
			return nil
		})
	}
}

func (s *mockSFTPServer) serveSSHConn(ctx context.Context, conn net.Conn) {
	sc, chans, reqs, err := ssh.NewServerConn(conn, s.serverCfg)
	if err != nil {
		return
	}
	defer func() { _ = sc.Close() }()

	_ = s.nursery.Go(func(context.Context) error {
		ssh.DiscardRequests(reqs)
		return nil
	})

	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "only session supported")
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			continue
		}
		channel := ch
		requests := chReqs
		_ = s.nursery.Go(func(gCtx context.Context) error {
			defer func() { _ = channel.Close() }()
			s.serveSFTPChannel(gCtx, channel, requests)
			return nil
		})
	}
}

func (s *mockSFTPServer) serveSFTPChannel(ctx context.Context, ch ssh.Channel, reqs <-chan *ssh.Request) {
	started := make(chan struct{}, 1)
	_ = s.nursery.Go(func(context.Context) error {
		for req := range reqs {
			if req.Type == "subsystem" && len(req.Payload) >= 4 {
				nameLen := binary.BigEndian.Uint32(req.Payload[:4])
				if int(4+nameLen) <= len(req.Payload) && string(req.Payload[4:4+nameLen]) == "sftp" {
					_ = req.Reply(true, nil)
					select {
					case started <- struct{}{}:
					default:
					}
					continue
				}
			}
			_ = req.Reply(false, nil)
		}
		return nil
	})

	select {
	case <-started:
	case <-ctx.Done():
		return
	}

	handles := make(map[string][]byte)
	nextHandle := 0
	for {
		pktType, body, err := readSFTPPacketFrom(ch)
		if err != nil {
			return
		}
		if err := s.handleSFTPPacket(ctx, ch, pktType, body, handles, &nextHandle); err != nil {
			return
		}
	}
}

func (s *mockSFTPServer) handleSFTPPacket(
	ctx context.Context,
	ch ssh.Channel,
	pktType byte,
	body []byte,
	handles map[string][]byte,
	nextHandle *int,
) error {
	switch pktType {
	case sshFXPInit:
		var p [4]byte
		binary.BigEndian.PutUint32(p[:], sftpVersion3)
		return writeSFTPPacketTo(ch, sshFXPVersion, p[:])
	case sshFXPOpen:
		return s.handleSFTPOpen(ch, body, handles, nextHandle)
	case sshFXPFstat:
		return s.handleSFTPFstat(ch, body, handles)
	case sshFXPRead:
		return s.handleSFTPRead(ctx, ch, body, handles)
	case sshFXPClose:
		return s.handleSFTPClose(ch, body, handles)
	default:
		return fmt.Errorf("unsupported SFTP packet %d", pktType)
	}
}

func (s *mockSFTPServer) handleSFTPOpen(ch ssh.Channel, body []byte, handles map[string][]byte, nextHandle *int) error {
	reqID, rest, err := readUint32(body)
	if err != nil {
		return err
	}
	rawPath, _, err := readSFTPString(rest)
	if err != nil {
		return err
	}
	data, ok := s.files[string(rawPath)]
	if !ok {
		return writeSFTPStatusTo(ch, reqID, sshFXNoSuchFile, "no such file")
	}
	*nextHandle++
	hid := "h" + strconv.Itoa(*nextHandle)
	handles[hid] = data
	var p []byte
	p = binary.BigEndian.AppendUint32(p, reqID)
	p = appendSFTPString(p, []byte(hid))
	return writeSFTPPacketTo(ch, sshFXPHandle, p)
}

func (s *mockSFTPServer) handleSFTPFstat(ch ssh.Channel, body []byte, handles map[string][]byte) error {
	reqID, rest, err := readUint32(body)
	if err != nil {
		return err
	}
	hid, _, err := readSFTPString(rest)
	if err != nil {
		return err
	}
	data, ok := handles[string(hid)]
	if !ok {
		return writeSFTPStatusTo(ch, reqID, sshFXNoSuchFile, "bad handle")
	}
	var p []byte
	p = binary.BigEndian.AppendUint32(p, reqID)
	p = binary.BigEndian.AppendUint32(p, sshFilexferAttrSize|sshFilexferAttrACModTime)
	p = binary.BigEndian.AppendUint64(p, uint64(len(data)))
	p = binary.BigEndian.AppendUint32(p, 1700000000)
	p = binary.BigEndian.AppendUint32(p, 1700000001)
	return writeSFTPPacketTo(ch, sshFXPAttrs, p)
}

func (s *mockSFTPServer) handleSFTPRead(ctx context.Context, ch ssh.Channel, body []byte, handles map[string][]byte) error {
	reqID, rest, err := readUint32(body)
	if err != nil {
		return err
	}
	hid, rest, err := readSFTPString(rest)
	if err != nil {
		return err
	}
	off, rest, err := readUint64(rest)
	if err != nil {
		return err
	}
	length, _, err := readUint32(rest)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.readOffsets = append(s.readOffsets, off)
	s.mu.Unlock()

	data, ok := handles[string(hid)]
	if !ok {
		return writeSFTPStatusTo(ch, reqID, sshFXNoSuchFile, "bad handle")
	}
	if off >= uint64(len(data)) {
		return writeSFTPStatusTo(ch, reqID, sshFXEOF, "EOF")
	}
	if s.slowDelay > 0 {
		timer := time.NewTimer(s.slowDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	end := min(off+uint64(length), uint64(len(data)))
	var p []byte
	p = binary.BigEndian.AppendUint32(p, reqID)
	p = appendSFTPString(p, data[off:end])
	return writeSFTPPacketTo(ch, sshFXPData, p)
}

func (s *mockSFTPServer) handleSFTPClose(ch ssh.Channel, body []byte, handles map[string][]byte) error {
	reqID, rest, err := readUint32(body)
	if err != nil {
		return err
	}
	hid, _, err := readSFTPString(rest)
	if err != nil {
		return err
	}
	delete(handles, string(hid))
	return writeSFTPStatusTo(ch, reqID, sshFXOK, "ok")
}

func readSFTPPacketFrom(r io.Reader) (byte, []byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n < 1 || n > maxSFTPPacketBytes {
		return 0, nil, fmt.Errorf("invalid packet len %d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return 0, nil, err
	}
	return buf[0], buf[1:], nil
}

func writeSFTPPacketTo(w io.Writer, pktType byte, payload []byte) error {
	var hdr [5]byte
	binary.BigEndian.PutUint32(hdr[:4], uint32(1+len(payload)))
	hdr[4] = pktType
	if err := writeAllWriter(w, hdr[:]); err != nil {
		return err
	}
	return writeAllWriter(w, payload)
}

func writeSFTPStatusTo(w io.Writer, reqID, code uint32, msg string) error {
	var p []byte
	p = binary.BigEndian.AppendUint32(p, reqID)
	p = binary.BigEndian.AppendUint32(p, code)
	p = appendSFTPString(p, []byte(msg))
	p = appendSFTPString(p, []byte("en"))
	return writeSFTPPacketTo(w, sshFXPStatus, p)
}
