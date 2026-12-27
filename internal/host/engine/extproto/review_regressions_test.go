package extproto

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

type stalledTCPListener struct {
	ln      net.Listener
	nursery *conc.Nursery
	mu      sync.Mutex
	conns   map[net.Conn]struct{}
	accepts chan struct{}
}

func startStalledTCPListener(t *testing.T) *stalledTCPListener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen(stalled): %v", err)
	}
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		_ = ln.Close()
		t.Fatalf("NewNursery(stalled): %v", err)
	}
	s := &stalledTCPListener{
		ln:      ln,
		nursery: nursery,
		conns:   make(map[net.Conn]struct{}),
		accepts: make(chan struct{}, 16),
	}
	if err := nursery.Go(func(ctx context.Context) error {
		for {
			c, err := ln.Accept()
			if err != nil {
				return nil
			}
			s.mu.Lock()
			s.conns[c] = struct{}{}
			s.mu.Unlock()
			select {
			case s.accepts <- struct{}{}:
			default:
			}
		}
	}); err != nil {
		_ = ln.Close()
		_ = nursery.Close()
		t.Fatalf("nursery.Go(stalled): %v", err)
	}
	return s
}

func (s *stalledTCPListener) Addr() string { return s.ln.Addr().String() }

func (s *stalledTCPListener) Close() {
	_ = s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	_ = s.nursery.Close()
}

func TestExtProto_StalledFTPAndSFTPHandshakeCancelAndTimeout(t *testing.T) {
	defer verifyNoLeaks(t)

	stalled := startStalledTCPListener(t)
	defer stalled.Close()
	base, dir := newTestInfra(t)

	ftpEng, err := NewFTPEngine(FTPConfig{BaseConfig: base})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	defer func() { _ = ftpEng.Close() }()

	shortOpts := defaultTestOpts()
	shortOpts.ConnectTimeout = algebraic.FromStdDuration(150 * time.Millisecond)
	cbFTPTimeout := newTestCallbacks()
	ftpTimeoutSess, err := ftpEng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+stalled.Addr()+"/file.bin"), shortOpts, cbFTPTimeout)
	if err != nil {
		t.Fatalf("FTP Start(timeout): %v", err)
	}
	kind, tErr := cbFTPTimeout.waitError(t, 2*time.Second)
	if !kind.IsError() || tErr == nil {
		t.Fatalf("expected FTP timeout OnError, got (%v, %v)", kind, tErr)
	}
	_ = ftpTimeoutSess.Cancel(context.Background())

	longOpts := defaultTestOpts()
	longOpts.ConnectTimeout = algebraic.FromStdDuration(10 * time.Second)
	cbFTPCancel := newTestCallbacks()
	ftpCancelSess, err := ftpEng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+stalled.Addr()+"/file.bin"), longOpts, cbFTPCancel)
	if err != nil {
		t.Fatalf("FTP Start(cancel): %v", err)
	}
	select {
	case <-stalled.accepts:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for FTP dial to reach stalled listener")
	}
	cancelStart := time.Now()
	if err := ftpCancelSess.Cancel(context.Background()); err != nil {
		t.Fatalf("FTP Cancel(stalled): %v", err)
	}
	if time.Since(cancelStart) > time.Second {
		t.Fatalf("FTP Cancel hung during stalled 220 greeting (%v)", time.Since(cancelStart))
	}

	sftpEng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: FailClosedHostKeyCallback(),
		Username:        "u",
		Password:        secret.New("p"),
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	defer func() { _ = sftpEng.Close() }()

	cbSFTPTimeout := newTestCallbacks()
	sftpTimeoutSess, err := sftpEng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+stalled.Addr()+"/file.bin"), shortOpts, cbSFTPTimeout)
	if err != nil {
		t.Fatalf("SFTP Start(timeout): %v", err)
	}
	kind, tErr = cbSFTPTimeout.waitError(t, 2*time.Second)
	if !kind.IsError() || tErr == nil {
		t.Fatalf("expected SFTP handshake timeout OnError, got (%v, %v)", kind, tErr)
	}
	_ = sftpTimeoutSess.Cancel(context.Background())

	cbSFTPCancel := newTestCallbacks()
	sftpCancelSess, err := sftpEng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+stalled.Addr()+"/file.bin"), longOpts, cbSFTPCancel)
	if err != nil {
		t.Fatalf("SFTP Start(cancel): %v", err)
	}
	select {
	case <-stalled.accepts:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SFTP dial to reach stalled listener")
	}
	cancelStart = time.Now()
	if err := sftpCancelSess.Cancel(context.Background()); err != nil {
		t.Fatalf("SFTP Cancel(stalled): %v", err)
	}
	if time.Since(cancelStart) > time.Second {
		t.Fatalf("SFTP Cancel hung during stalled SSH handshake (%v)", time.Since(cancelStart))
	}
}

func TestFTPS_CancelDuringActiveDataStreamNoRace(t *testing.T) {
	defer verifyNoLeaks(t)

	tlsMat := generateLoopbackTLS(t)
	payload := makeTestPayload(256*1024, 0x73)
	ftpsSrv := startMockFTPServer(t, "raceuser", "racepass", map[string][]byte{
		"/slow/data.bin": payload,
	}, tlsMat.serverCfg, false, true)
	ftpsSrv.slowDelay = 25 * time.Millisecond
	defer ftpsSrv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewFTPEngine(FTPConfig{
		BaseConfig: base,
		Username:   "raceuser",
		Password:   secret.New("racepass"),
		TLSConfig:  tlsMat.clientCfg,
	})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	for range 4 {
		cb := newTestCallbacks()
		sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolFTP, dir, "ftps://"+ftpsSrv.Addr()+"/slow/data.bin"), defaultTestOpts(), cb)
		if err != nil {
			t.Fatalf("FTPS Start: %v", err)
		}
		if err := base.Clock.Sleep(context.Background(), 20*time.Millisecond); err != nil {
			t.Fatalf("sleep: %v", err)
		}
		if err := sess.Cancel(context.Background()); err != nil {
			t.Fatalf("FTPS Cancel: %v", err)
		}
	}
}

func TestExtProto_RedirectStripsCredentialsAndIdentityEncoding(t *testing.T) {
	defer verifyNoLeaks(t)

	defClient := newDefaultHTTPClient(nil, false)
	if tr, ok := defClient.Transport.(*http.Transport); !ok || !tr.DisableCompression {
		t.Fatalf("expected newDefaultHTTPClient Transport.DisableCompression == true")
	}

	payload := makeTestPayload(16*1024, 0x8C)
	wantSum := sha256.Sum256(payload)

	var (
		targetMu       sync.Mutex
		targetAuth     string
		targetProxy    string
		targetCookie   string
		targetEncoding string
	)
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetMu.Lock()
		targetAuth = r.Header.Get("Authorization")
		targetProxy = r.Header.Get("Proxy-Authorization")
		targetCookie = r.Header.Get("Cookie")
		targetEncoding = r.Header.Get("Accept-Encoding")
		targetMu.Unlock()
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(payload)
		}
	}))
	defer targetSrv.Close()

	originSrv := newRedirectTestOriginServer(targetSrv.URL, payload)
	defer originSrv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   "u1",
		Password:   secret.New("p1"),
		HTTPClient: originSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	opts := defaultTestOpts()
	opts.Header = []string{
		"Cookie: session=supersecretcookie",
		"Proxy-Authorization: Basic cHJveHk6c2VjcmV0",
		"Accept-Encoding: gzip",
	}

	originHost := strings.TrimPrefix(originSrv.URL, "https://")
	cbCross := newTestCallbacks()
	sessCross, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdavs://"+originHost+"/downgrade.bin"), opts, cbCross)
	if err != nil {
		t.Fatalf("Start(cross-origin redirect): %v", err)
	}
	metaCross := cbCross.waitDone(t, 10*time.Second)
	gotSum, _ := readPartSHA256(t, base.FS, dir, metaCross.Files[0].RelPath)
	if gotSum != wantSum {
		t.Fatalf("cross-origin redirected SHA-256 mismatch")
	}
	_ = sessCross.Cancel(context.Background())

	targetMu.Lock()
	gotAuth, gotProxy, gotCookie, gotEnc := targetAuth, targetProxy, targetCookie, targetEncoding
	targetMu.Unlock()
	if gotAuth != "" || gotProxy != "" || gotCookie != "" {
		t.Fatalf("credentials leaked across HTTPS->HTTP/cross-origin redirect: auth=%q proxy=%q cookie=%q", gotAuth, gotProxy, gotCookie)
	}
	if gotEnc != "identity" {
		t.Fatalf("Accept-Encoding = %q, want \"identity\"", gotEnc)
	}

	sameDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	cbSame := newTestCallbacks()
	sessSame, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, sameDir, "webdavs://"+originHost+"/same-origin"), defaultTestOpts(), cbSame)
	if err != nil {
		t.Fatalf("Start(same-origin redirect): %v", err)
	}
	metaSame := cbSame.waitDone(t, 10*time.Second)
	gotSum, _ = readPartSHA256(t, base.FS, sameDir, metaSame.Files[0].RelPath)
	if gotSum != wantSum {
		t.Fatalf("same-origin redirected SHA-256 mismatch")
	}
	_ = sessSame.Cancel(context.Background())

	cbBad := newTestCallbacks()
	sessBad, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, sameDir, "webdavs://"+originHost+"/bad-scheme"), defaultTestOpts(), cbBad)
	if err != nil {
		t.Fatalf("Start(bad-scheme redirect): %v", err)
	}
	kind, redirErr := cbBad.waitError(t, 10*time.Second)
	if !kind.IsError() || redirErr == nil {
		t.Fatalf("expected error on ftp:// redirect, got (%v, %v)", kind, redirErr)
	}
	_ = sessBad.Cancel(context.Background())
}

func newRedirectTestOriginServer(targetURL string, payload []byte) *httptest.Server {
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same-origin":
			http.Redirect(w, r, "/same-final", http.StatusFound)
		case "/same-final":
			u, p, ok := r.BasicAuth()
			if !ok || u != "u1" || p != "p1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write(payload)
			}
		case "/bad-scheme":
			http.Redirect(w, r, "ftp://127.0.0.1/escape.bin", http.StatusFound)
		default:
			http.Redirect(w, r, targetURL+"/redirected.bin", http.StatusFound)
		}
	}))
}

func TestS3_BucketValidationAndSigV4Canonicalization(t *testing.T) {
	defer verifyNoLeaks(t)

	base, dir := newTestInfra(t)

	for _, badEP := range []string{"http://:9000", "https:opaque", "ftp://s3.example.com"} {
		if _, err := NewS3Engine(S3Config{BaseConfig: base, Endpoint: badEP}); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("NewS3Engine(endpoint=%q) = %v, want ErrInvalidConfig", badEP, err)
		}
	}

	if got := canonicalSigV4Host("https", "s3.us-east-1.amazonaws.com:443"); got != "s3.us-east-1.amazonaws.com" {
		t.Fatalf("canonicalSigV4Host(https:443) = %q", got)
	}
	if got := canonicalSigV4Host("http", "127.0.0.1:80"); got != "127.0.0.1" {
		t.Fatalf("canonicalSigV4Host(http:80) = %q", got)
	}
	if got := canonicalSigV4Host("https", "[::1]:443"); got != "[::1]" {
		t.Fatalf("canonicalSigV4Host(ipv6:443) = %q", got)
	}
	if got := canonicalSigV4Host("https", "127.0.0.1:9000"); got != "127.0.0.1:9000" {
		t.Fatalf("canonicalSigV4Host(non-default:9000) = %q", got)
	}

	payload := makeTestPayload(20*1024, 0xA5)
	wantSum := sha256.Sum256(payload)
	const accessKey = "AKIASTSKEY001"
	const secretKey = "SuperSecretSTSKey/ForSigV4Canonicalization"
	const region = "eu-central-1"

	var (
		gotRawQuery   string
		gotSTSToken   string
		gotSignedHdrs string
		captureMu     sync.Mutex
	)
	s3Srv := startMockS3Server(t, accessKey, secretKey, region, map[string][]byte{
		"/valid-bucket/releases/app.bin": payload,
	})
	origHandler := s3Srv.srv.Config.Handler
	s3Srv.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captureMu.Lock()
		gotRawQuery = r.URL.RawQuery
		gotSTSToken = r.Header.Get("X-Amz-Security-Token")
		gotSignedHdrs = r.Header.Get("Authorization")
		captureMu.Unlock()
		origHandler.ServeHTTP(w, r)
	})
	defer s3Srv.Close()

	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        s3Srv.URL(),
		Region:          region,
		AccessKeyID:     accessKey,
		SecretAccessKey: secret.New(secretKey),
		UsePathStyle:    true,
		HTTPClient:      s3Srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	for _, badURI := range []string{
		"s3://../admin/secret",
		"s3://bucket:8080/key",
		"s3://user@bucket/key",
		"s3://UPPERCASE/key",
		"s3://ab/key",
		"s3://bad..bucket/key",
		"s3://-leading/key",
	} {
		if eng.CanHandle(badURI) {
			t.Fatalf("S3Engine.CanHandle(%q) = true, want false", badURI)
		}
		if _, _, err := eng.buildObjectURL(eng.currentSnapshot(), badURI); !errors.Is(err, ErrUnsupportedURI) {
			t.Fatalf("S3Engine.buildObjectURL(%q) = %v, want ErrUnsupportedURI", badURI, err)
		}
	}

	opts := defaultTestOpts()
	opts.Header = []string{"X-Amz-Security-Token: sts-session-token-xyz"}
	cb := newTestCallbacks()
	sess, err := eng.Start(
		context.Background(),
		makeExtTask(t, task.ProtocolS3, dir, "s3://valid-bucket/releases/app.bin?z=hello%20world&versionId=v1+beta"),
		opts,
		cb,
	)
	if err != nil {
		t.Fatalf("S3Engine.Start(STS+query): %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	gotSum, _ := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSum != wantSum {
		t.Fatalf("S3 STS+query SHA-256 mismatch")
	}
	_ = sess.Cancel(context.Background())

	captureMu.Lock()
	rq, tok, auth := gotRawQuery, gotSTSToken, gotSignedHdrs
	captureMu.Unlock()
	if rq != "versionId=v1%2Bbeta&z=hello%20world" {
		t.Fatalf("normalized wire RawQuery = %q, want \"versionId=v1%%2Bbeta&z=hello%%20world\"", rq)
	}
	if tok != "sts-session-token-xyz" {
		t.Fatalf("X-Amz-Security-Token = %q, want \"sts-session-token-xyz\"", tok)
	}
	if !strings.Contains(auth, "x-amz-security-token") {
		t.Fatalf("expected x-amz-security-token in SignedHeaders, got %q", auth)
	}
}

type trackingSinkFactory struct {
	inner        ports.DiskSinkFactory
	syncCount    atomic.Int64
	flushCount   atomic.Int64
	durableBytes atomic.Int64
}

func (f *trackingSinkFactory) OpenSink(ctx context.Context, cfg ports.DiskSinkConfig) (ports.DiskSink, error) {
	var acked atomic.Int64
	wrappedCfg := cfg
	wrappedCfg.OnAckFlushed = func(offset, length int64) {
		end := offset + length
		for {
			cur := acked.Load()
			if end <= cur || acked.CompareAndSwap(cur, end) {
				break
			}
		}
		if cfg.OnAckFlushed != nil {
			cfg.OnAckFlushed(offset, length)
		}
	}
	s, err := f.inner.OpenSink(ctx, wrappedCfg)
	if err != nil {
		return nil, err
	}
	return &trackingSink{DiskSink: s, factory: f, acked: &acked}, nil
}

type trackingSink struct {
	ports.DiskSink
	factory *trackingSinkFactory
	acked   *atomic.Int64
}

func (s *trackingSink) Sync(ctx context.Context) error {
	pre := s.acked.Load()
	if err := s.DiskSink.Sync(ctx); err != nil {
		return err
	}
	s.factory.syncCount.Add(1)
	s.factory.durableBytes.Store(pre)
	return nil
}

func (s *trackingSink) FlushAndSync(ctx context.Context) error {
	if err := s.DiskSink.FlushAndSync(ctx); err != nil {
		return err
	}
	s.factory.flushCount.Add(1)
	s.factory.durableBytes.Store(s.acked.Load())
	return nil
}

func TestExtProto_DurableSegmentsAndExcessByteRejection(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(128*1024, 0xD1)
	wantSum := sha256.Sum256(payload)
	davSrv := startMockWebDAVServer(t, "", "", map[string][]byte{"/durable.bin": payload}, false)
	defer davSrv.Close()

	base, dir := newTestInfra(t)
	trackSF := &trackingSinkFactory{inner: base.SinkFactory}
	baseTracked := base
	baseTracked.SinkFactory = trackSF

	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: baseTracked,
		HTTPClient: davSrv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	var durabilityViolated atomic.Bool
	cb := newTestCallbacks()
	wrappedCB := &durabilityAssertCallbacks{
		testCallbacks: cb,
		onProgress: func(snap task.TaskProgress) {
			if snap.Segments.TotalCovered() > trackSF.durableBytes.Load() {
				durabilityViolated.Store(true)
			}
		},
	}
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+davSrv.HostPort()+"/durable.bin"), defaultTestOpts(), wrappedCB)
	if err != nil {
		t.Fatalf("Start(durable): %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	if durabilityViolated.Load() {
		t.Fatal("TaskProgress.Segments advertised unsynced WriteAt bytes before Sync/FlushAndSync")
	}
	if trackSF.flushCount.Load() == 0 {
		t.Fatal("expected FlushAndSync before OnCompleted")
	}
	finalSnap, _ := sess.Snapshot()
	if finalSnap.Segments.TotalCovered() != int64(len(payload)) {
		t.Fatalf("final durable segments = %d, want %d", finalSnap.Segments.TotalCovered(), len(payload))
	}
	gotSum, _ := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSum != wantSum {
		t.Fatal("durable download SHA-256 mismatch")
	}
	_ = sess.Cancel(context.Background())

	oversendPayload := makeTestPayload(2048, 0xE2)
	oversendSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "1024")
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for off := 0; off < len(oversendPayload); off += 512 {
			_, _ = w.Write(oversendPayload[off : off+512])
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer oversendSrv.Close()

	overDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	overEng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		HTTPClient: oversendSrv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine(oversend): %v", err)
	}
	defer func() { _ = overEng.Close() }()

	cbOver := newTestCallbacks()
	overHost := strings.TrimPrefix(oversendSrv.URL, "http://")
	overSess, err := overEng.Start(context.Background(), makeExtTask(t, task.ProtocolWebDAV, overDir, "webdav://"+overHost+"/oversend.bin"), defaultTestOpts(), cbOver)
	if err != nil {
		t.Fatalf("Start(oversend): %v", err)
	}
	_, overErr := cbOver.waitError(t, 10*time.Second)
	if !errors.Is(overErr, ports.ErrSourceChanged) {
		t.Fatalf("oversend err = %v, want ports.ErrSourceChanged", overErr)
	}
	_ = overSess.Cancel(context.Background())

	assertSFTPOversendRejected(t, base)
}

func assertSFTPOversendRejected(t *testing.T, base BaseConfig) {
	t.Helper()
	overDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir(sftp oversend): %v", err)
	}
	fullData := makeTestPayload(2048, 0xF3)
	sftpSrv := startMockSFTPServer(t, "u", "p", nil, map[string][]byte{
		"/grow.bin": fullData[:1024],
	})
	defer sftpSrv.Close()

	eng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: ssh.FixedHostKey(sftpSrv.HostKey()),
		Username:        "u",
		Password:        secret.New("p"),
		ReadChunkSize:   4 * 1024,
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine(oversend): %v", err)
	}
	defer func() { _ = eng.Close() }()

	pr1, pw1 := net.Pipe()
	pr2, pw2 := net.Pipe()
	defer func() {
		_ = pr1.Close()
		_ = pw1.Close()
		_ = pr2.Close()
		_ = pw2.Close()
	}()
	nursery, err := conc.NewNursery(context.Background())
	if err != nil {
		t.Fatalf("NewNursery: %v", err)
	}
	defer func() { _ = nursery.Close() }()
	_ = nursery.Go(func(context.Context) error {
		pktType, body, rErr := readSFTPPacketFrom(pr1)
		if rErr != nil || pktType != sshFXPRead {
			return nil
		}
		reqID, _, _ := readUint32(body)
		var p []byte
		p = append(p, byte(reqID>>24), byte(reqID>>16), byte(reqID>>8), byte(reqID))
		p = appendSFTPString(p, fullData)
		_ = writeSFTPPacketTo(pw2, sshFXPData, p)
		return nil
	})

	wire := newSFTPWireClient(pr2, pw1)
	cb := newTestCallbacks()
	tk := makeExtTask(t, task.ProtocolSFTP, overDir, "sftp://127.0.0.1:22/grow.bin")
	sess, err := startSession(context.Background(), eng.base, task.ProtocolSFTP, eng.CanHandle, &eng.life, tk, defaultTestOpts(), cb, func(ctx context.Context, s *Session) error {
		if _, _, pErr := s.prepareTransfer(ctx, remoteResource{SuggestedName: "grow.bin", TotalLength: 1024, AcceptRanges: true}); pErr != nil {
			return pErr
		}
		return eng.streamSFTP(ctx, eng.currentSnapshot(), s, wire, []byte("h1"), 0, 1024)
	})
	if err != nil {
		t.Fatalf("startSession(sftp oversend): %v", err)
	}
	_, overErr := cb.waitError(t, 10*time.Second)
	if !errors.Is(overErr, ports.ErrSourceChanged) {
		t.Fatalf("SFTP oversend err = %v, want ports.ErrSourceChanged", overErr)
	}
	_ = sess.Cancel(context.Background())
}

type durabilityAssertCallbacks struct {
	*testCallbacks
	onProgress func(task.TaskProgress)
}

func (c *durabilityAssertCallbacks) OnProgress(snap task.TaskProgress, metrics task.TaskLiveMetrics) {
	if c.onProgress != nil {
		c.onProgress(snap)
	}
	c.testCallbacks.OnProgress(snap, metrics)
}
