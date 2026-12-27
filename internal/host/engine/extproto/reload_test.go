package extproto

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
)

type idleConnectionCloser interface {
	CloseIdleConnections()
}

type closeIdleTrackingTransport struct {
	base       http.RoundTripper
	closeCount atomic.Int32
}

func (t *closeIdleTrackingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.base == nil {
		return nil, errors.New("unexpected RoundTrip on stub transport")
	}
	return t.base.RoundTrip(req)
}

func (t *closeIdleTrackingTransport) CloseIdleConnections() {
	t.closeCount.Add(1)
	if ci, ok := t.base.(idleConnectionCloser); ok {
		ci.CloseIdleConnections()
	}
}

func generateEncryptedTestSSHKey(t *testing.T, passphrase string) (ssh.Signer, []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ecdsa.GenerateKey: %v", err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	if err != nil {
		t.Fatalf("ssh.MarshalPrivateKeyWithPassphrase: %v", err)
	}
	pemBytes := pem.EncodeToMemory(block)
	signer, err := ssh.ParsePrivateKeyWithPassphrase(pemBytes, []byte(passphrase))
	if err != nil {
		t.Fatalf("ssh.ParsePrivateKeyWithPassphrase: %v", err)
	}
	return signer, pemBytes
}

func mustParseKnownHostsForAddr(t *testing.T, addr string, pub ssh.PublicKey) ssh.HostKeyCallback {
	t.Helper()
	host, port, ok := strings.Cut(addr, ":")
	if !ok {
		t.Fatalf("invalid host:port %q", addr)
	}
	line := fmt.Sprintf("[%s]:%s %s\n", host, port, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))))
	cb, err := ParseKnownHostsCallback([]byte(line))
	if err != nil {
		t.Fatalf("ParseKnownHostsCallback(%s): %v", addr, err)
	}
	return cb
}

func readPartSHA256WithSuffix(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, relDest pathalg.LocalRootedDest, suffix string) ([32]byte, int64) {
	t.Helper()
	if suffix == "" {
		suffix = DefaultPartSuffix
	}
	partDest, err := relDest.WithSuffix(suffix)
	if err != nil {
		t.Fatalf("WithSuffix(%q): %v", suffix, err)
	}
	var sum [32]byte
	var size int64
	err = fs.WithRoot(dir, func(root ports.RootHandle) error {
		rc, openErr := root.OpenRead(partDest)
		if openErr != nil {
			return openErr
		}
		defer func() { _ = rc.Close() }()
		h := sha256.New()
		n, copyErr := io.Copy(h, rc)
		if copyErr != nil {
			return copyErr
		}
		size = n
		copy(sum[:], h.Sum(nil))
		return nil
	})
	if err != nil {
		t.Fatalf("readPartSHA256WithSuffix(%s): %v", partDest.SlashPath(), err)
	}
	return sum, size
}

func runExtDownloadExpectOK(t *testing.T, base BaseConfig, eng ports.ProtocolEngine, uri string, want []byte) {
	t.Helper()
	dir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, eng.Protocol(), dir, uri), defaultTestOpts(), cb)
	if err != nil {
		t.Fatalf("Start(%s): %v", uri, err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	gotSum, gotSize := readPartSHA256WithSuffix(t, base.FS, dir, meta.Files[0].RelPath, base.PartSuffix)
	_ = sess.Cancel(context.Background())
	if gotSize != int64(len(want)) || gotSum != sha256.Sum256(want) {
		t.Fatalf("download(%s) mismatch: got size=%d sum=%x, want size=%d sum=%x",
			uri, gotSize, gotSum, len(want), sha256.Sum256(want))
	}
}

func runExtDownloadExpectErr(t *testing.T, eng ports.ProtocolEngine, uri string, wantErr error) {
	t.Helper()
	dir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, eng.Protocol(), dir, uri), defaultTestOpts(), cb)
	if err != nil {
		if !errors.Is(err, wantErr) {
			t.Fatalf("Start(%s) err = %v, want %v", uri, err, wantErr)
		}
		return
	}
	_, gotErr := cb.waitError(t, 10*time.Second)
	_ = sess.Cancel(context.Background())
	if !errors.Is(gotErr, wantErr) {
		t.Fatalf("download(%s) err = %v, want %v", uri, gotErr, wantErr)
	}
}

func TestS3_PrepareAndUpdateConfigValidationAndBasePreserved(t *testing.T) {
	defer verifyNoLeaks(t)
	base, _ := newTestInfra(t)
	base.PartSuffix = ".custompart"

	payload1 := makeTestPayload(16*1024, 0x11)
	payload2 := makeTestPayload(12*1024, 0x22)
	srv1 := startMockS3Server(t, "AKIA1", "SECRET1", "us-east-1", map[string][]byte{"/my-bucket/obj.bin": payload1})
	defer srv1.Close()
	srv2 := startMockS3Server(t, "AKIA2", "SECRET2", "eu-west-1", map[string][]byte{"/my-bucket/obj.bin": payload2})
	defer srv2.Close()

	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        srv1.URL(),
		Region:          "us-east-1",
		AccessKeyID:     "AKIA1",
		SecretAccessKey: secret.New("SECRET1"),
		UsePathStyle:    true,
		HTTPClient:      srv1.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	origBase := eng.base
	origSnap := eng.currentSnapshot()

	invalidCases := []struct {
		name string
		cfg  S3Config
	}{
		{"access-key-without-secret", S3Config{AccessKeyID: "AKIA"}},
		{"secret-without-access-key", S3Config{SecretAccessKey: secret.New("SECRET")}},
		{"bad-region", S3Config{Region: "us east 1"}},
		{"ctrl-region", S3Config{Region: "us-east-1\n"}},
		{"bad-access-key", S3Config{AccessKeyID: "AK/IA", SecretAccessKey: secret.New("S")}},
		{"bad-endpoint-scheme", S3Config{Endpoint: "ftp://example.com"}},
		{"ctrl-endpoint", S3Config{Endpoint: "http://example.com\r\n"}},
		{"missing-endpoint-host", S3Config{Endpoint: "https:///path"}},
	}
	for _, tc := range invalidCases {
		if err := ValidateS3Config(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("ValidateS3Config(%s) = %v, want ErrInvalidConfig", tc.name, err)
		}
		if _, err := eng.PrepareUpdate(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("PrepareUpdate(%s) = %v, want ErrInvalidConfig", tc.name, err)
		}
		if err := eng.UpdateConfig(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("UpdateConfig(%s) = %v, want ErrInvalidConfig", tc.name, err)
		}
	}
	if eng.currentSnapshot() != origSnap {
		t.Fatal("invalid S3 updates must not mutate active snapshot")
	}

	nextCfg := S3Config{
		BaseConfig:      BaseConfig{PartSuffix: "../evil"},
		Endpoint:        srv2.URL(),
		Region:          "eu-west-1",
		AccessKeyID:     "AKIA2",
		SecretAccessKey: secret.New("SECRET2"),
		UsePathStyle:    true,
	}
	if err := ValidateS3Config(nextCfg); err != nil {
		t.Fatalf("ValidateS3Config(valid): %v", err)
	}
	aborted, err := eng.PrepareUpdate(nextCfg)
	if err != nil {
		t.Fatalf("PrepareUpdate(abort): %v", err)
	}
	if !aborted.IsValid() {
		t.Fatal("expected prepared S3 update to be valid before Abort")
	}
	aborted.Abort()
	aborted.Abort()
	if aborted.IsValid() {
		t.Fatal("expected prepared S3 update to be invalid after Abort")
	}
	if err := aborted.Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Commit after Abort = %v, want ErrInvalidConfig", err)
	}
	if eng.currentSnapshot() != origSnap {
		t.Fatal("aborted S3 update must not mutate active snapshot")
	}

	var zeroPrep PreparedS3Update
	if (*PreparedS3Update)(nil).IsValid() || zeroPrep.IsValid() {
		t.Fatal("nil/zero PreparedS3Update must not be valid")
	}
	(*PreparedS3Update)(nil).Abort()
	zeroPrep.Abort()
	if err := (*PreparedS3Update)(nil).Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("nil PreparedS3Update.Commit = %v, want ErrInvalidConfig", err)
	}
	if err := zeroPrep.Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("zero PreparedS3Update.Commit = %v, want ErrInvalidConfig", err)
	}

	prep, err := eng.PrepareUpdate(nextCfg)
	if err != nil {
		t.Fatalf("PrepareUpdate(commit): %v", err)
	}
	if err := prep.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if prep.IsValid() {
		t.Fatal("expected prepared S3 update to be invalid after Commit")
	}
	if err := prep.Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("second Commit = %v, want ErrInvalidConfig", err)
	}
	if eng.base != origBase {
		t.Fatal("UpdateConfig/Commit must preserve immutable BaseConfig")
	}
	runExtDownloadExpectOK(t, origBase, eng, "s3://my-bucket/obj.bin", payload2)
}

func TestS3_HTTPClientReplacementMatrix(t *testing.T) {
	defer verifyNoLeaks(t)
	base, _ := newTestInfra(t)

	eng, err := NewS3Engine(S3Config{
		BaseConfig: base,
		Endpoint:   "https://s3.us-east-1.amazonaws.com",
		Region:     "us-east-1",
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	tr1 := &closeIdleTrackingTransport{base: eng.currentSnapshot().httpClient.Transport}
	eng.mu.Lock()
	eng.snap.httpClient.Transport = tr1
	client1 := eng.snap.httpClient
	eng.mu.Unlock()

	if err := eng.UpdateConfig(S3Config{
		Endpoint:     "https://s3.us-east-1.amazonaws.com",
		Region:       "us-east-1",
		UsePathStyle: true,
	}); err != nil {
		t.Fatalf("UpdateConfig(4a): %v", err)
	}
	if s := eng.currentSnapshot(); !s.ownsHTTPClient || s.httpClient != client1 {
		t.Fatal("case 4a: expected owned httpClient to be reused")
	}
	if got := tr1.closeCount.Load(); got != 0 {
		t.Fatalf("case 4a: CloseIdleConnections count = %d, want 0", got)
	}

	if err := eng.UpdateConfig(S3Config{
		Endpoint: "https://minio.local:9000",
		Region:   "us-east-1",
	}); err != nil {
		t.Fatalf("UpdateConfig(4b): %v", err)
	}
	if s := eng.currentSnapshot(); !s.ownsHTTPClient || s.httpClient != client1 {
		t.Fatal("case 4b: expected owned httpClient to be reused on endpoint change")
	}
	if got := tr1.closeCount.Load(); got != 1 {
		t.Fatalf("case 4b: CloseIdleConnections count = %d, want 1", got)
	}

	if err := eng.UpdateConfig(S3Config{Region: "eu-central-1"}); err != nil {
		t.Fatalf("UpdateConfig(4c): %v", err)
	}
	if got := tr1.closeCount.Load(); got != 2 {
		t.Fatalf("case 4c: CloseIdleConnections count = %d, want 2", got)
	}

	if err := eng.UpdateConfig(S3Config{
		Region:        "eu-central-1",
		SkipVerifyTLS: true,
	}); err != nil {
		t.Fatalf("UpdateConfig(3): %v", err)
	}
	snap3 := eng.currentSnapshot()
	if !snap3.ownsHTTPClient || snap3.httpClient == client1 {
		t.Fatal("case 3: expected new owned httpClient when SkipVerifyTLS toggles")
	}
	httpTr, ok := snap3.httpClient.Transport.(*http.Transport)
	if !ok || httpTr.TLSClientConfig == nil || !httpTr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("case 3: expected new owned transport to have InsecureSkipVerify=true")
	}
	if got := tr1.closeCount.Load(); got != 3 {
		t.Fatalf("case 3: CloseIdleConnections count = %d, want 3", got)
	}

	tr2 := &closeIdleTrackingTransport{base: snap3.httpClient.Transport}
	eng.mu.Lock()
	eng.snap.httpClient.Transport = tr2
	eng.mu.Unlock()

	assertS3InjectedClientMatrix(t, eng, tr2)
}

func assertS3InjectedClientMatrix(t *testing.T, eng *S3Engine, prevOwnedTr *closeIdleTrackingTransport) {
	t.Helper()
	injectedTr := &closeIdleTrackingTransport{}
	injected := &http.Client{Transport: injectedTr}
	if err := eng.UpdateConfig(S3Config{
		Endpoint:      "https://custom.local:9000",
		SkipVerifyTLS: false,
		HTTPClient:    injected,
	}); err != nil {
		t.Fatalf("UpdateConfig(1): %v", err)
	}
	snap1 := eng.currentSnapshot()
	if snap1.ownsHTTPClient || snap1.httpClient.Transport != injectedTr || snap1.httpClient.CheckRedirect == nil {
		t.Fatal("case 1: expected wrapped injected httpClient with ownsHTTPClient=false")
	}
	if got := prevOwnedTr.closeCount.Load(); got != 1 {
		t.Fatalf("case 1: expected old owned CloseIdleConnections count = 1, got %d", got)
	}
	if got := injectedTr.closeCount.Load(); got != 0 {
		t.Fatalf("case 1: injected CloseIdleConnections count = %d, want 0", got)
	}

	if err := eng.UpdateConfig(S3Config{
		Endpoint:      "https://custom2.local:9000",
		SkipVerifyTLS: true,
	}); err != nil {
		t.Fatalf("UpdateConfig(2): %v", err)
	}
	snap2 := eng.currentSnapshot()
	if snap2.ownsHTTPClient || snap2.httpClient != snap1.httpClient {
		t.Fatal("case 2: expected injected httpClient to be preserved when omitted")
	}
	if got := injectedTr.closeCount.Load(); got != 0 {
		t.Fatalf("case 2: injected CloseIdleConnections count = %d, want 0", got)
	}
	opts := defaultTestOpts()
	opts.CheckCertificate = false
	chosen, cleanup := eng.clientForOptions(snap2, opts)
	defer cleanup()
	if chosen != snap2.httpClient {
		t.Fatal("case 2: clientForOptions must keep preserved injected client even when CheckCertificate=false")
	}

	injectedTr2 := &closeIdleTrackingTransport{}
	injected2 := &http.Client{Transport: injectedTr2}
	if err := eng.UpdateConfig(S3Config{
		Endpoint:   "https://custom3.local:9000",
		HTTPClient: injected2,
	}); err != nil {
		t.Fatalf("UpdateConfig(1b): %v", err)
	}
	if s := eng.currentSnapshot(); s.ownsHTTPClient || s.httpClient.Transport != injectedTr2 {
		t.Fatal("case 1b: expected new injected httpClient with ownsHTTPClient=false")
	}
	if got := injectedTr.closeCount.Load(); got != 0 {
		t.Fatalf("case 1b: previous injected CloseIdleConnections count = %d, want 0", got)
	}
}

func TestS3_InFlightSnapshotIsolationAndSupersededClientCleanup(t *testing.T) {
	defer verifyNoLeaks(t)
	base, dir := newTestInfra(t)
	payload := makeTestPayload(8*1024, 0x33)

	headSeen := make(chan struct{})
	releaseHead := make(chan struct{})
	var getAuth atomic.Value

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			close(headSeen)
			<-releaseHead
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			getAuth.Store(r.Header.Get("Authorization"))
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(payload)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        srv.URL,
		Region:          "us-east-1",
		AccessKeyID:     "AKIAOLD",
		SecretAccessKey: secret.New("SECRETOLD"),
		UsePathStyle:    true,
		SkipVerifyTLS:   true,
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	oldTr := &closeIdleTrackingTransport{base: eng.currentSnapshot().httpClient.Transport}
	eng.mu.Lock()
	eng.snap.httpClient.Transport = oldTr
	eng.mu.Unlock()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, dir, "s3://bucket/file.bin"), defaultTestOpts(), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	<-headSeen
	if err := eng.UpdateConfig(S3Config{
		Endpoint:        srv.URL,
		Region:          "ap-south-1",
		AccessKeyID:     "AKIANEW",
		SecretAccessKey: secret.New("SECRETNEW"),
		UsePathStyle:    true,
		SkipVerifyTLS:   false,
	}); err != nil {
		t.Fatalf("UpdateConfig mid-transfer: %v", err)
	}
	close(releaseHead)

	meta := cb.waitDone(t, 10*time.Second)
	gotSum, _ := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	_ = sess.Cancel(context.Background())
	if gotSum != sha256.Sum256(payload) {
		t.Fatal("in-flight S3 transfer payload mismatch")
	}
	if auth, _ := getAuth.Load().(string); !strings.Contains(auth, "Credential=AKIAOLD/") || !strings.Contains(auth, "/us-east-1/") {
		t.Fatalf("expected GET to keep old snapshot credentials, got %q", auth)
	}
	if got := oldTr.closeCount.Load(); got < 2 {
		t.Fatalf("expected superseded owned client CloseIdleConnections >= 2, got %d", got)
	}
}

func TestSFTP_PrepareUpdateValidationKeyParsingAndRotation(t *testing.T) {
	defer verifyNoLeaks(t)
	base, _ := newTestInfra(t)

	compatEng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: FailClosedHostKeyCallback(),
		Username:        "u",
		PrivateKey:      secret.New("not-a-valid-pem"),
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine backward compat failed: %v", err)
	}
	_ = compatEng.Close()

	key1Signer, key1PEM := generateEncryptedTestSSHKey(t, "pass-one")
	key2Signer, key2PEM := generateEncryptedTestSSHKey(t, "pass-two")
	payload1 := makeTestPayload(10*1024, 0x55)
	payload2 := makeTestPayload(14*1024, 0x66)

	srv1 := startMockSFTPServer(t, "user1", "", key1Signer.PublicKey(), map[string][]byte{"/f.bin": payload1})
	defer srv1.Close()
	srv2 := startMockSFTPServer(t, "user2", "", key2Signer.PublicKey(), map[string][]byte{"/f.bin": payload2})
	defer srv2.Close()

	kh1CB := mustParseKnownHostsForAddr(t, srv1.Addr(), srv1.HostKey())
	kh2CB := mustParseKnownHostsForAddr(t, srv2.Addr(), srv2.HostKey())

	base.PartSuffix = ".sftppart"
	eng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:           base,
		HostKeyCallback:      kh1CB,
		Username:             "user1",
		PrivateKey:           secret.New(string(key1PEM)),
		PrivateKeyPassphrase: secret.New("pass-one"),
		ReadChunkSize:        16 * 1024,
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	origBase := eng.base
	origSnap := eng.currentSnapshot()
	runExtDownloadExpectOK(t, origBase, eng, "sftp://"+srv1.Addr()+"/f.bin", payload1)

	invalidCases := []struct {
		name    string
		cfg     SFTPConfig
		wantErr error
	}{
		{"nil-host-key", SFTPConfig{Username: "u"}, ErrHostKeyRequired},
		{"ctrl-username", SFTPConfig{HostKeyCallback: kh1CB, Username: "u\n"}, ErrInvalidConfig},
		{"passphrase-without-key", SFTPConfig{HostKeyCallback: kh1CB, PrivateKeyPassphrase: secret.New("p")}, ErrInvalidConfig},
		{"negative-chunk", SFTPConfig{HostKeyCallback: kh1CB, ReadChunkSize: -1}, ErrInvalidConfig},
		{"corrupt-pem", SFTPConfig{HostKeyCallback: kh1CB, PrivateKey: secret.New("not-a-valid-pem")}, ErrInvalidConfig},
		{"missing-passphrase", SFTPConfig{HostKeyCallback: kh1CB, PrivateKey: secret.New(string(key1PEM))}, ErrInvalidConfig},
		{"wrong-passphrase", SFTPConfig{HostKeyCallback: kh1CB, PrivateKey: secret.New(string(key1PEM)), PrivateKeyPassphrase: secret.New("wrong")}, ErrInvalidConfig},
	}
	for _, tc := range invalidCases {
		if err := ValidateSFTPConfig(tc.cfg); !errors.Is(err, tc.wantErr) {
			t.Fatalf("ValidateSFTPConfig(%s) = %v, want %v", tc.name, err, tc.wantErr)
		}
		if _, err := eng.PrepareUpdate(tc.cfg); !errors.Is(err, tc.wantErr) {
			t.Fatalf("PrepareUpdate(%s) = %v, want %v", tc.name, err, tc.wantErr)
		}
		if err := eng.UpdateConfig(tc.cfg); !errors.Is(err, tc.wantErr) {
			t.Fatalf("UpdateConfig(%s) = %v, want %v", tc.name, err, tc.wantErr)
		}
	}
	if eng.currentSnapshot() != origSnap {
		t.Fatal("invalid SFTP updates must not mutate active snapshot")
	}

	var zeroPrep PreparedSFTPUpdate
	if (*PreparedSFTPUpdate)(nil).IsValid() || zeroPrep.IsValid() {
		t.Fatal("nil/zero PreparedSFTPUpdate must not be valid")
	}
	if err := zeroPrep.Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("zero PreparedSFTPUpdate.Commit = %v, want ErrInvalidConfig", err)
	}

	nextCfg := SFTPConfig{
		BaseConfig:           BaseConfig{PartSuffix: "../evil"},
		HostKeyCallback:      kh2CB,
		Username:             "user2",
		PrivateKey:           secret.New(string(key2PEM)),
		PrivateKeyPassphrase: secret.New("pass-two"),
		ReadChunkSize:        0,
	}
	if err := ValidateSFTPConfig(nextCfg); err != nil {
		t.Fatalf("ValidateSFTPConfig(valid): %v", err)
	}
	aborted, err := eng.PrepareUpdate(nextCfg)
	if err != nil {
		t.Fatalf("PrepareUpdate(abort): %v", err)
	}
	aborted.Abort()
	aborted.Abort()
	if err := aborted.Commit(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Commit after Abort = %v, want ErrInvalidConfig", err)
	}
	if eng.currentSnapshot() != origSnap {
		t.Fatal("aborted SFTP update must not mutate active snapshot")
	}

	if err := eng.UpdateConfig(nextCfg); err != nil {
		t.Fatalf("UpdateConfig(rotate): %v", err)
	}
	if eng.base != origBase {
		t.Fatal("SFTPEngine.UpdateConfig must preserve immutable BaseConfig")
	}
	if got := eng.currentSnapshot().readChunkSize; got != defaultSFTPReadChunk {
		t.Fatalf("ReadChunkSize = %d, want %d", got, defaultSFTPReadChunk)
	}
	runExtDownloadExpectOK(t, origBase, eng, "sftp://"+srv2.Addr()+"/f.bin", payload2)
	runExtDownloadExpectErr(t, eng, "sftp://"+srv1.Addr()+"/f.bin", ErrHostKeyRejected)

	if err := eng.UpdateConfig(SFTPConfig{
		HostKeyCallback:      FailClosedHostKeyCallback(),
		Username:             "user2",
		PrivateKey:           secret.New(string(key2PEM)),
		PrivateKeyPassphrase: secret.New("pass-two"),
	}); err != nil {
		t.Fatalf("UpdateConfig(fail-closed): %v", err)
	}
	runExtDownloadExpectErr(t, eng, "sftp://"+srv2.Addr()+"/f.bin", ErrHostKeyRejected)

	if err := eng.UpdateConfig(SFTPConfig{HostKeyCallback: kh2CB, ReadChunkSize: 1024}); err != nil {
		t.Fatalf("UpdateConfig(min clamp): %v", err)
	}
	if got := eng.currentSnapshot().readChunkSize; got != minSFTPReadChunk {
		t.Fatalf("clamped min ReadChunkSize = %d, want %d", got, minSFTPReadChunk)
	}
	if err := eng.UpdateConfig(SFTPConfig{HostKeyCallback: kh2CB, ReadChunkSize: 1 << 20}); err != nil {
		t.Fatalf("UpdateConfig(max clamp): %v", err)
	}
	if got := eng.currentSnapshot().readChunkSize; got != maxSFTPReadChunk {
		t.Fatalf("clamped max ReadChunkSize = %d, want %d", got, maxSFTPReadChunk)
	}
}

func TestExtProto_ReloadFailClosed(t *testing.T) {
	defer verifyNoLeaks(t)
	base, _ := newTestInfra(t)

	var zeroS3 S3Engine
	var zeroSFTP SFTPEngine
	for _, eng := range []*S3Engine{nil, &zeroS3} {
		if _, err := eng.PrepareUpdate(S3Config{}); !errors.Is(err, ErrInvalidEngine) {
			t.Fatalf("S3Engine.PrepareUpdate(invalid) = %v, want ErrInvalidEngine", err)
		}
		if err := eng.UpdateConfig(S3Config{}); !errors.Is(err, ErrInvalidEngine) {
			t.Fatalf("S3Engine.UpdateConfig(invalid) = %v, want ErrInvalidEngine", err)
		}
	}
	validSFTPCfg := SFTPConfig{HostKeyCallback: FailClosedHostKeyCallback()}
	for _, eng := range []*SFTPEngine{nil, &zeroSFTP} {
		if _, err := eng.PrepareUpdate(validSFTPCfg); !errors.Is(err, ErrInvalidEngine) {
			t.Fatalf("SFTPEngine.PrepareUpdate(invalid) = %v, want ErrInvalidEngine", err)
		}
		if err := eng.UpdateConfig(validSFTPCfg); !errors.Is(err, ErrInvalidEngine) {
			t.Fatalf("SFTPEngine.UpdateConfig(invalid) = %v, want ErrInvalidEngine", err)
		}
	}

	assertS3ClosedFailClosed(t, base)
	assertSFTPClosedFailClosed(t, base, validSFTPCfg)
}

func assertS3ClosedFailClosed(t *testing.T, base BaseConfig) {
	t.Helper()
	s3Eng, err := NewS3Engine(S3Config{BaseConfig: base, AccessKeyID: "AK", SecretAccessKey: secret.New("SK")})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	staleS3Snap := s3Eng.currentSnapshot()
	pendingS3, err := s3Eng.PrepareUpdate(S3Config{Region: "eu-west-1"})
	if err != nil {
		t.Fatalf("PrepareUpdate(s3): %v", err)
	}
	_ = s3Eng.Close()
	if err := pendingS3.Commit(); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("pendingS3.Commit after Close = %v, want ErrEngineClosed", err)
	}
	if _, err := s3Eng.PrepareUpdate(S3Config{}); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("s3Eng.PrepareUpdate after Close = %v, want ErrEngineClosed", err)
	}
	if err := s3Eng.UpdateConfig(S3Config{}); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("s3Eng.UpdateConfig after Close = %v, want ErrEngineClosed", err)
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://s3.us-east-1.amazonaws.com/b/k", nil)
	if err := s3Eng.signRequest(staleS3Snap, req); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("s3Eng.signRequest(stale) after Close = %v, want ErrEngineClosed", err)
	}
	if _, _, err := s3Eng.buildObjectURL(nil, "s3://bucket/key"); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("s3Eng.buildObjectURL(nil) = %v, want ErrEngineClosed", err)
	}
}

func assertSFTPClosedFailClosed(t *testing.T, base BaseConfig, validCfg SFTPConfig) {
	t.Helper()
	sftpEng, err := NewSFTPEngine(SFTPConfig{BaseConfig: base, HostKeyCallback: FailClosedHostKeyCallback(), Password: secret.New("pw")})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	staleSFTPSnap := sftpEng.currentSnapshot()
	pendingSFTP, err := sftpEng.PrepareUpdate(validCfg)
	if err != nil {
		t.Fatalf("PrepareUpdate(sftp): %v", err)
	}
	_ = sftpEng.Close()
	if err := pendingSFTP.Commit(); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("pendingSFTP.Commit after Close = %v, want ErrEngineClosed", err)
	}
	if _, err := sftpEng.PrepareUpdate(validCfg); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("sftpEng.PrepareUpdate after Close = %v, want ErrEngineClosed", err)
	}
	if _, err := sftpEng.buildSSHAuthMethods(staleSFTPSnap, &sftpTarget{}); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("sftpEng.buildSSHAuthMethods(stale) after Close = %v, want ErrEngineClosed", err)
	}
	if _, err := sftpEng.parseTarget(nil, "sftp://127.0.0.1:22/f"); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("sftpEng.parseTarget(nil) = %v, want ErrEngineClosed", err)
	}
}

func TestExtProto_ReloadConcurrentCloseRace(t *testing.T) {
	defer verifyNoLeaks(t)
	base, _ := newTestInfra(t)
	s3Srv := startMockS3Server(t, "AKIA", "SECRET", "us-east-1", map[string][]byte{"/my-bucket/k.bin": []byte("hello")})
	defer s3Srv.Close()
	sftpSrv := startMockSFTPServer(t, "u", "pw", nil, map[string][]byte{"/k.bin": []byte("hello")})
	defer sftpSrv.Close()
	sftpHK := mustParseKnownHostsForAddr(t, sftpSrv.Addr(), sftpSrv.HostKey())

	for range 8 {
		runReloadCloseRaceIteration(t, base, s3Srv.URL(), sftpSrv.Addr(), sftpHK)
	}
}

func runReloadCloseRaceIteration(t *testing.T, base BaseConfig, s3URL, sftpAddr string, sftpHK ssh.HostKeyCallback) {
	t.Helper()
	rS3, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        s3URL,
		AccessKeyID:     "AKIA",
		SecretAccessKey: secret.New("SECRET"),
		UsePathStyle:    true,
	})
	if err != nil {
		t.Fatalf("NewS3Engine(race): %v", err)
	}
	rSFTP, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: sftpHK,
		Username:        "u",
		Password:        secret.New("pw"),
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine(race): %v", err)
	}
	s3Tasks := make([]*task.Task, 3)
	sftpTasks := make([]*task.Task, 3)
	for i := range 3 {
		dir, dErr := osfs.ResolveLocalDir(t.TempDir())
		if dErr != nil {
			t.Fatalf("ResolveLocalDir: %v", dErr)
		}
		s3Tasks[i] = makeExtTask(t, task.ProtocolS3, dir, "s3://my-bucket/k.bin")
		sftpTasks[i] = makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+sftpAddr+"/k.bin")
	}
	startCh := make(chan struct{})
	runErr := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		for i := range 3 {
			toggle := i%2 == 0
			s3Task := s3Tasks[i]
			sftpTask := sftpTasks[i]
			_ = n.Go(func(context.Context) error {
				<-startCh
				return spamReloadEngines(rS3, rSFTP, s3URL, sftpHK, toggle)
			})
			_ = n.Go(func(gCtx context.Context) error {
				<-startCh
				if sess, sErr := rS3.Start(gCtx, s3Task, defaultTestOpts(), newTestCallbacks()); sErr == nil {
					_ = sess.Cancel(context.Background())
				}
				if sess, sErr := rSFTP.Start(gCtx, sftpTask, defaultTestOpts(), newTestCallbacks()); sErr == nil {
					_ = sess.Cancel(context.Background())
				}
				return nil
			})
		}
		_ = n.Go(func(context.Context) error {
			<-startCh
			return errors.Join(rS3.CloseContext(ctx), rSFTP.CloseContext(ctx))
		})
		close(startCh)
		return nil
	})
	if runErr != nil {
		t.Fatalf("concurrent reload/close race failed: %v", runErr)
	}
	if rS3.currentSnapshot() != nil || rSFTP.currentSnapshot() != nil {
		t.Fatal("expected snapshots to remain nil after CloseContext (no secret resurrection)")
	}
}

func spamReloadEngines(rS3 *S3Engine, rSFTP *SFTPEngine, s3URL string, sftpHK ssh.HostKeyCallback, toggle bool) error {
	for j := range 10 {
		uErr := rS3.UpdateConfig(S3Config{
			Endpoint:        s3URL,
			AccessKeyID:     "AKIA",
			SecretAccessKey: secret.New("SECRET"),
			UsePathStyle:    true,
			SkipVerifyTLS:   toggle == (j%2 == 0),
		})
		if uErr != nil && !errors.Is(uErr, ErrEngineClosed) {
			return uErr
		}
		uErr = rSFTP.UpdateConfig(SFTPConfig{
			HostKeyCallback: sftpHK,
			Username:        "u2",
			Password:        secret.New("pw2"),
		})
		if uErr != nil && !errors.Is(uErr, ErrEngineClosed) {
			return uErr
		}
	}
	return nil
}
