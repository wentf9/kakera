package extproto

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"
	"golang.org/x/crypto/ssh"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/interval"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
	"github.com/wentf9/kakera/internal/host/disk"
	"github.com/wentf9/kakera/internal/host/sys"
)

func verifyNoLeaks(t *testing.T) {
	t.Helper()
	goleak.VerifyNone(t)
}

func newTestInfra(t *testing.T) (BaseConfig, pathalg.LocalDir) {
	t.Helper()
	fs := osfs.NewScopedFS()
	clk := sys.NewRealClock()
	sinkFactory, err := disk.NewSinkFactory(disk.FactoryConfig{
		FS:    fs,
		Clock: clk,
	})
	if err != nil {
		t.Fatalf("disk.NewSinkFactory: %v", err)
	}
	dir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("osfs.ResolveLocalDir: %v", err)
	}
	return BaseConfig{
		FS:          fs,
		SinkFactory: sinkFactory,
		Clock:       clk,
	}, dir
}

func makeTestPayload(size int, seed byte) []byte {
	out := make([]byte, size)
	x := uint32(seed) + 1
	for i := range out {
		x = x*1664525 + 1013904223
		out[i] = byte(x >> 24)
	}
	return out
}

func defaultTestOpts() option.EffectiveTaskOptions {
	eff, err := option.Resolve(
		option.TaskOptions{},
		option.CategoryOptions{},
		option.DomainOptions{},
		option.DefaultGlobalOptions(),
	)
	if err != nil {
		panic(err)
	}
	return eff
}

func makeExtTask(t *testing.T, proto task.Protocol, dir pathalg.LocalDir, uri string) *task.Task {
	t.Helper()
	now := time.Now().UTC()
	return &task.Task{
		ID:              task.TaskID(2001),
		Protocol:        proto,
		State:           task.StateResolving,
		FinalizingPhase: task.FinalizingPhaseNone,
		URIs:            []string{uri},
		TargetDir:       dir,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
}

func seedPartialFile(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, fileName string, prefix []byte, total int64) (pathalg.LocalRootedDest, task.TaskProgress) {
	t.Helper()
	dest, err := pathalg.LocalRootedDestFromComponentsFor(fs.LocalPathFlavor(), fileName)
	if err != nil {
		t.Fatalf("LocalRootedDestFromComponentsFor: %v", err)
	}
	partDest, err := dest.WithSuffix(DefaultPartSuffix)
	if err != nil {
		t.Fatalf("WithSuffix: %v", err)
	}
	if err := fs.EnsureRoot(dir, defaultDirPerm); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	raf, err := fs.OpenRandomAccess(dir, partDest, 0o644)
	if err != nil {
		t.Fatalf("OpenRandomAccess: %v", err)
	}
	if _, err := raf.WriteAt(prefix, 0); err != nil {
		_ = raf.Close()
		t.Fatalf("WriteAt: %v", err)
	}
	if err := errors.Join(raf.Sync(), raf.Close()); err != nil {
		t.Fatalf("Sync/Close: %v", err)
	}
	segs, err := interval.New(interval.Range{Start: 0, End: int64(len(prefix))})
	if err != nil {
		t.Fatalf("interval.New: %v", err)
	}
	return dest, task.TaskProgress{
		TotalLength:     total,
		CompletedLength: int64(len(prefix)),
		Segments:        segs,
		AcceptRanges:    true,
	}
}

func readPartSHA256(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, relDest pathalg.LocalRootedDest) ([32]byte, int64) {
	t.Helper()
	partDest, err := relDest.WithSuffix(DefaultPartSuffix)
	if err != nil {
		t.Fatalf("WithSuffix: %v", err)
	}
	var sum [32]byte
	var size int64
	err = fs.WithRoot(dir, func(root ports.RootHandle) error {
		rc, err := root.OpenRead(partDest)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		h := sha256.New()
		n, err := io.Copy(h, rc)
		if err != nil {
			return err
		}
		size = n
		copy(sum[:], h.Sum(nil))
		return nil
	})
	if err != nil {
		t.Fatalf("readPartSHA256(%s): %v", partDest.SlashPath(), err)
	}
	return sum, size
}

type testCallbacks struct {
	mu           sync.Mutex
	metas        []ports.ResolvedMetadata
	progresses   []task.TaskProgress
	metrics      []task.TaskLiveMetrics
	stateHints   []task.TaskStateKind
	completedCnt int
	errKind      task.ErrorKind
	errVal       error
	doneCh       chan struct{}
	errCh        chan error
	doneOnce     sync.Once
	errOnce      sync.Once
}

func newTestCallbacks() *testCallbacks {
	return &testCallbacks{
		doneCh: make(chan struct{}),
		errCh:  make(chan error, 4),
	}
}

func (c *testCallbacks) OnMetadataResolved(_ context.Context, meta ports.ResolvedMetadata) error {
	c.mu.Lock()
	c.metas = append(c.metas, meta.Clone())
	c.mu.Unlock()
	return nil
}

func (c *testCallbacks) OnProgress(snap task.TaskProgress, metrics task.TaskLiveMetrics) {
	c.mu.Lock()
	c.progresses = append(c.progresses, snap.Clone())
	c.metrics = append(c.metrics, metrics.Clone())
	c.mu.Unlock()
}

func (c *testCallbacks) OnStateHint(state task.TaskStateKind) {
	c.mu.Lock()
	c.stateHints = append(c.stateHints, state)
	c.mu.Unlock()
}

func (c *testCallbacks) OnCompleted() {
	c.mu.Lock()
	c.completedCnt++
	c.mu.Unlock()
	c.doneOnce.Do(func() { close(c.doneCh) })
}

func (c *testCallbacks) OnError(kind task.ErrorKind, err error) {
	c.mu.Lock()
	c.errKind = kind
	c.errVal = err
	c.mu.Unlock()
	c.errOnce.Do(func() {
		select {
		case c.errCh <- err:
		default:
		}
	})
}

func (c *testCallbacks) waitDone(t *testing.T, timeout time.Duration) ports.ResolvedMetadata {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.doneCh:
	case err := <-c.errCh:
		t.Fatalf("unexpected OnError while waiting for completion: %v", err)
	case <-timer.C:
		t.Fatal("timed out waiting for OnCompleted")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.metas) == 0 {
		t.Fatal("expected OnMetadataResolved before OnCompleted")
	}
	if len(c.progresses) == 0 {
		t.Fatal("expected OnProgress before OnCompleted")
	}
	return c.metas[len(c.metas)-1].Clone()
}

func (c *testCallbacks) waitError(t *testing.T, timeout time.Duration) (task.ErrorKind, error) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-c.errCh:
	case <-c.doneCh:
		t.Fatal("unexpected OnCompleted when expecting OnError")
	case <-timer.C:
		t.Fatal("timed out waiting for OnError")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.errKind, c.errVal
}

func TestFTP_PASVResumeAndExplicitFTPS(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(128*1024+777, 0x1A)
	wantSum := sha256.Sum256(payload)
	const secretPass = "ftpSecretPass!99"

	ftpSrv := startMockFTPServer(t, "alice", secretPass, map[string][]byte{
		"/pub/archive.bin": payload,
	}, nil, false, false)
	defer ftpSrv.Close()

	base, dir := newTestInfra(t)
	passBox := secret.New(secretPass)
	eng, err := NewFTPEngine(FTPConfig{
		BaseConfig: base,
		Username:   "alice",
		Password:   passBox,
	})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}

	tk := makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+ftpSrv.Addr()+"/pub/archive.bin")
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), tk, defaultTestOpts(), cb)
	if err != nil {
		t.Fatalf("FTPEngine.Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("FTP full download mismatch: size=%d (want %d), sum=%x (want %x)", gotSize, len(payload), gotSum, wantSum)
	}
	if !slices.Contains(ftpSrv.Commands(), "PASV") || !slices.Contains(ftpSrv.Commands(), "SIZE") || !slices.Contains(ftpSrv.Commands(), "RETR") {
		t.Fatalf("expected USER/PASS/SIZE/PASV/RETR commands, got %v", ftpSrv.Commands())
	}
	_ = sess.Cancel(context.Background())

	resumeDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	resumeAt := int64(50000)
	dest, priorProg := seedPartialFile(t, base.FS, resumeDir, "archive.bin", payload[:resumeAt], int64(len(payload)))
	resumeTask := makeExtTask(t, task.ProtocolFTP, resumeDir, "ftp://"+ftpSrv.Addr()+"/pub/archive.bin")
	resumeTask.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}
	resumeTask.Progress = priorProg

	cbRes := newTestCallbacks()
	sessRes, err := eng.Start(context.Background(), resumeTask, defaultTestOpts(), cbRes)
	if err != nil {
		t.Fatalf("FTPEngine.Start(resume): %v", err)
	}
	resMeta := cbRes.waitDone(t, 10*time.Second)
	if resMeta.ResetProgress {
		t.Fatal("expected resume without ResetProgress")
	}
	gotSum, gotSize = readPartSHA256(t, base.FS, resumeDir, resMeta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("FTP resumed download mismatch: size=%d (want %d), sum=%x (want %x)", gotSize, len(payload), gotSum, wantSum)
	}
	if !slices.Contains(ftpSrv.RestOffsets(), resumeAt) {
		t.Fatalf("expected FTP REST %d, saw offsets %v", resumeAt, ftpSrv.RestOffsets())
	}
	_ = sessRes.Cancel(context.Background())

	if err := eng.Close(); err != nil {
		t.Fatalf("FTPEngine.Close: %v", err)
	}
	if eng.cfg.Password.IsValid() {
		t.Fatal("expected FTPEngine.Close to clear Password reference")
	}
}

func TestFTPS_ExplicitAndImplicitTLSAndAuthRedaction(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(96*1024+555, 0x1F)
	wantSum := sha256.Sum256(payload)
	base, ftpsDir := newTestInfra(t)

	tlsMat := generateLoopbackTLS(t)
	ftpsSrv := startMockFTPServer(t, "bob", "tlsSecret!42", map[string][]byte{
		"/secure/payload.bin": payload,
	}, tlsMat.serverCfg, false, true)
	defer ftpsSrv.Close()

	ftpsEng, err := NewFTPEngine(FTPConfig{
		BaseConfig: base,
		TLSConfig:  tlsMat.clientCfg,
	})
	if err != nil {
		t.Fatalf("NewFTPEngine(ftps): %v", err)
	}
	defer func() { _ = ftpsEng.Close() }()

	ftpsTask := makeExtTask(t, task.ProtocolFTP, ftpsDir, "ftps://bob:tlsSecret!42@"+ftpsSrv.Addr()+"/secure/payload.bin")
	cbTLS := newTestCallbacks()
	ftpsSess, err := ftpsEng.Start(context.Background(), ftpsTask, defaultTestOpts(), cbTLS)
	if err != nil {
		t.Fatalf("FTPEngine.Start(ftps): %v", err)
	}
	ftpsMeta := cbTLS.waitDone(t, 10*time.Second)
	gotSum, gotSize := readPartSHA256(t, base.FS, ftpsDir, ftpsMeta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("FTPS download mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	if !slices.Contains(ftpsSrv.Commands(), "AUTH") || !slices.Contains(ftpsSrv.Commands(), "PROT") || !slices.Contains(ftpsSrv.Commands(), "EPSV") {
		t.Fatalf("expected FTPS AUTH/PROT/EPSV commands, got %v", ftpsSrv.Commands())
	}
	_ = ftpsSess.Cancel(context.Background())

	badTask := makeExtTask(t, task.ProtocolFTP, ftpsDir, "ftps://bob:WRONG_SUPER_SECRET_PW@"+ftpsSrv.Addr()+"/secure/payload.bin")
	cbBad := newTestCallbacks()
	badSess, err := ftpsEng.Start(context.Background(), badTask, defaultTestOpts(), cbBad)
	if err != nil {
		t.Fatalf("Start(bad auth): %v", err)
	}
	kind, authErr := cbBad.waitError(t, 10*time.Second)
	if kind != task.ErrorAuthFailed || !errors.Is(authErr, ErrAuthFailed) {
		t.Fatalf("FTP bad auth = (%v, %v), want (ErrorAuthFailed, ErrAuthFailed)", kind, authErr)
	}
	if strings.Contains(authErr.Error(), "WRONG_SUPER_SECRET_PW") {
		t.Fatalf("raw password leaked in FTP error: %s", authErr.Error())
	}
	_ = badSess.Cancel(context.Background())

	impSrv := startMockFTPServer(t, "carol", "impPass!77", map[string][]byte{
		"/implicit/data.bin": payload,
	}, tlsMat.serverCfg, true, true)
	defer impSrv.Close()

	impDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir(implicit ftps): %v", err)
	}
	impEng, err := NewFTPEngine(FTPConfig{
		BaseConfig:  base,
		Username:    "carol",
		Password:    secret.New("impPass!77"),
		TLSConfig:   tlsMat.clientCfg,
		ImplicitTLS: true,
	})
	if err != nil {
		t.Fatalf("NewFTPEngine(implicit ftps): %v", err)
	}
	defer func() { _ = impEng.Close() }()

	impTask := makeExtTask(t, task.ProtocolFTP, impDir, "ftps://"+impSrv.Addr()+"/implicit/data.bin")
	cbImp := newTestCallbacks()
	impSess, err := impEng.Start(context.Background(), impTask, defaultTestOpts(), cbImp)
	if err != nil {
		t.Fatalf("FTPEngine.Start(implicit ftps): %v", err)
	}
	impMeta := cbImp.waitDone(t, 10*time.Second)
	gotSum, gotSize = readPartSHA256(t, base.FS, impDir, impMeta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("implicit FTPS download mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	if slices.Contains(impSrv.Commands(), "AUTH") {
		t.Fatalf("implicit FTPS must not send AUTH TLS, got %v", impSrv.Commands())
	}
	_ = impSess.Cancel(context.Background())
}

func TestWebDAV_BasicAuthHeadPropfindAndRangeResume(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(96*1024+333, 0x2B)
	wantSum := sha256.Sum256(payload)
	const davUser = "davuser"
	const davPass = "davSecret#77"

	davSrv := startMockWebDAVServer(t, davUser, davPass, map[string][]byte{
		"/docs/report.bin": payload,
	}, false)
	defer davSrv.Close()

	base, dir := newTestInfra(t)
	passBox := secret.New(davPass)
	eng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		Username:   davUser,
		Password:   passBox,
		HTTPClient: davSrv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}

	resumeAt := int64(40000)
	dest, priorProg := seedPartialFile(t, base.FS, dir, "report.bin", payload[:resumeAt], int64(len(payload)))
	tk := makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+davSrv.HostPort()+"/docs/report.bin")
	tk.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}
	tk.Progress = priorProg

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), tk, defaultTestOpts(), cb)
	if err != nil {
		t.Fatalf("WebDAVEngine.Start(resume): %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	if meta.ResetProgress {
		t.Fatal("expected WebDAV Range resume without ResetProgress")
	}
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("WebDAV resumed mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	davSrv.mu.Lock()
	ranges := slices.Clone(davSrv.seenRangeHdrs)
	davSrv.mu.Unlock()
	if !slices.Contains(ranges, "bytes=40000-") {
		t.Fatalf("expected WebDAV Range header bytes=40000-, got %v", ranges)
	}
	_ = sess.Cancel(context.Background())

	if err := eng.Close(); err != nil {
		t.Fatalf("WebDAVEngine.Close: %v", err)
	}
	if eng.cfg.Password.IsValid() {
		t.Fatal("expected WebDAVEngine.Close to clear Password reference")
	}

	pfSrv := startMockWebDAVServer(t, davUser, davPass, map[string][]byte{
		"/docs/propfind.bin": payload,
	}, true)
	defer pfSrv.Close()

	pfDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir: %v", err)
	}
	pfEng, err := NewWebDAVEngine(WebDAVConfig{
		BaseConfig: base,
		HTTPClient: pfSrv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWebDAVEngine(pf): %v", err)
	}
	defer func() { _ = pfEng.Close() }()

	pfTask := makeExtTask(t, task.ProtocolWebDAV, pfDir, "webdav://"+davUser+":davSecret%2377@"+pfSrv.HostPort()+"/docs/propfind.bin")
	cbPF := newTestCallbacks()
	pfSess, err := pfEng.Start(context.Background(), pfTask, defaultTestOpts(), cbPF)
	if err != nil {
		t.Fatalf("WebDAVEngine.Start(PROPFIND): %v", err)
	}
	pfMeta := cbPF.waitDone(t, 10*time.Second)
	if pfSrv.propfindHits.Load() == 0 {
		t.Fatal("expected PROPFIND fallback after HEAD 405")
	}
	gotSum, gotSize = readPartSHA256(t, base.FS, pfDir, pfMeta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("WebDAV PROPFIND download mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	_ = pfSess.Cancel(context.Background())
}

func TestS3_AWSv4SignatureVerificationRangeResumeAndWipe(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(110*1024+511, 0x3C)
	wantSum := sha256.Sum256(payload)
	const accessKey = "AKIAKAKERATESTKEY01"
	const secretKey = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYKAKERAKEY"
	const region = "us-west-2"

	s3Srv := startMockS3Server(t, accessKey, secretKey, region, map[string][]byte{
		"/releases/v2/bundle.tar.gz": payload,
	})
	defer s3Srv.Close()

	base, dir := newTestInfra(t)
	secretBox := secret.New(secretKey)
	eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        s3Srv.URL(),
		Region:          region,
		AccessKeyID:     accessKey,
		SecretAccessKey: secretBox,
		UsePathStyle:    true,
		HTTPClient:      s3Srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}

	tk := makeExtTask(t, task.ProtocolS3, dir, "s3://releases/v2/bundle.tar.gz")
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), tk, defaultTestOpts(), cb)
	if err != nil {
		t.Fatalf("S3Engine.Start: %v", err)
	}
	meta := cb.waitDone(t, 10*time.Second)
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("S3 full download mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	if s3Srv.VerifiedCount() < 2 {
		t.Fatalf("expected >= 2 verified AWS4-HMAC-SHA256 requests (HEAD+GET), got %d", s3Srv.VerifiedCount())
	}
	_ = sess.Cancel(context.Background())

	resumeDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir(s3 resume): %v", err)
	}
	resumeAt := int64(65536)
	dest, priorProg := seedPartialFile(t, base.FS, resumeDir, "bundle.tar.gz", payload[:resumeAt], int64(len(payload)))
	priorProg.ETag = meta.ETag
	resTask := makeExtTask(t, task.ProtocolS3, resumeDir, "s3://releases/v2/bundle.tar.gz")
	resTask.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}
	resTask.Progress = priorProg

	cbRes := newTestCallbacks()
	resSess, err := eng.Start(context.Background(), resTask, defaultTestOpts(), cbRes)
	if err != nil {
		t.Fatalf("S3Engine.Start(resume): %v", err)
	}
	resMeta := cbRes.waitDone(t, 10*time.Second)
	if resMeta.ResetProgress {
		t.Fatal("expected S3 Range resume without ResetProgress")
	}
	gotSum, gotSize = readPartSHA256(t, base.FS, resumeDir, resMeta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("S3 resumed mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	_ = resSess.Cancel(context.Background())

	badBox := secret.New("WRONG_AWS_SECRET_KEY_VALUE")
	badEng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        s3Srv.URL(),
		Region:          region,
		AccessKeyID:     accessKey,
		SecretAccessKey: badBox,
		UsePathStyle:    true,
		HTTPClient:      s3Srv.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3Engine(bad): %v", err)
	}
	cbBad := newTestCallbacks()
	badSess, err := badEng.Start(context.Background(), makeExtTask(t, task.ProtocolS3, resumeDir, "s3://releases/v2/bundle.tar.gz"), defaultTestOpts(), cbBad)
	if err != nil {
		t.Fatalf("Start(bad S3): %v", err)
	}
	kind, authErr := cbBad.waitError(t, 10*time.Second)
	if kind != task.ErrorAuthFailed || !errors.Is(authErr, ErrAuthFailed) {
		t.Fatalf("S3 bad sig = (%v, %v), want (ErrorAuthFailed, ErrAuthFailed)", kind, authErr)
	}
	_ = badSess.Cancel(context.Background())
	_ = badEng.Close()
	if badEng.currentSnapshot() != nil {
		t.Fatal("expected bad S3Engine.Close to clear config snapshot")
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("S3Engine.Close: %v", err)
	}
	if eng.currentSnapshot() != nil {
		t.Fatal("expected S3Engine.Close to clear config snapshot")
	}
}

func TestSFTP_HostKeyFailClosedPasswordAndKeyAuthAndResume(t *testing.T) {
	defer verifyNoLeaks(t)

	payload := makeTestPayload(100*1024+123, 0x4D)
	wantSum := sha256.Sum256(payload)
	const sshUser = "sftpuser"
	const sshPass = "sftpSecretPass$88"

	clientSigner, clientKeyPEM := generateTestSSHKey(t)
	sftpSrv := startMockSFTPServer(t, sshUser, sshPass, clientSigner.PublicKey(), map[string][]byte{
		"/srv/backup.zst": payload,
	})
	defer sftpSrv.Close()

	base, dir := newTestInfra(t)

	if _, err := NewSFTPEngine(SFTPConfig{BaseConfig: base}); !errors.Is(err, ErrHostKeyRequired) {
		t.Fatalf("NewSFTPEngine(nil HostKeyCallback) = %v, want ErrHostKeyRequired", err)
	}

	wrongHostSigner, _ := generateTestSSHKey(t)
	mismatchPass := secret.New(sshPass)
	mismatchEng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: ssh.FixedHostKey(wrongHostSigner.PublicKey()),
		Username:        sshUser,
		Password:        mismatchPass,
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine(mismatch): %v", err)
	}
	cbMismatch := newTestCallbacks()
	mSess, err := mismatchEng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+sftpSrv.Addr()+"/srv/backup.zst"), defaultTestOpts(), cbMismatch)
	if err != nil {
		t.Fatalf("Start(host key mismatch): %v", err)
	}
	kind, hkErr := cbMismatch.waitError(t, 10*time.Second)
	if kind != task.ErrorAuthFailed || !errors.Is(hkErr, ErrHostKeyRejected) {
		t.Fatalf("host key mismatch = (%v, %v), want (ErrorAuthFailed, ErrHostKeyRejected)", kind, hkErr)
	}
	_ = mSess.Cancel(context.Background())
	_ = mismatchEng.Close()
	if mismatchEng.currentSnapshot() != nil {
		t.Fatal("expected SFTPEngine.Close to clear config snapshot")
	}

	passBox := secret.New(sshPass)
	eng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: ssh.FixedHostKey(sftpSrv.HostKey()),
		Username:        sshUser,
		Password:        passBox,
		ReadChunkSize:   16 * 1024,
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}

	resumeAt := int64(49152)
	dest, priorProg := seedPartialFile(t, base.FS, dir, "backup.zst", payload[:resumeAt], int64(len(payload)))
	resTask := makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+sftpSrv.Addr()+"/srv/backup.zst")
	resTask.Files = []task.TaskFile{{Index: 0, RelPath: dest, Length: int64(len(payload)), Selected: true}}
	resTask.Progress = priorProg

	cbRes := newTestCallbacks()
	sessRes, err := eng.Start(context.Background(), resTask, defaultTestOpts(), cbRes)
	if err != nil {
		t.Fatalf("SFTPEngine.Start(resume): %v", err)
	}
	resMeta := cbRes.waitDone(t, 10*time.Second)
	if resMeta.ResetProgress {
		t.Fatal("expected SFTP resume without ResetProgress")
	}
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, resMeta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("SFTP resumed mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	offsets := sftpSrv.ReadOffsets()
	if len(offsets) == 0 || offsets[0] != uint64(resumeAt) {
		t.Fatalf("expected first SFTP READ at offset %d, got offsets %v", resumeAt, offsets)
	}
	_ = sessRes.Cancel(context.Background())

	if err := eng.Close(); err != nil {
		t.Fatalf("SFTPEngine.Close: %v", err)
	}
	if eng.currentSnapshot() != nil {
		t.Fatal("expected SFTPEngine.Close to clear config snapshot")
	}

	keyDir, err := osfs.ResolveLocalDir(t.TempDir())
	if err != nil {
		t.Fatalf("ResolveLocalDir(key): %v", err)
	}
	keyBox := secret.New(string(clientKeyPEM))
	keyEng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: ssh.FixedHostKey(sftpSrv.HostKey()),
		Username:        sshUser,
		PrivateKey:      keyBox,
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine(key): %v", err)
	}
	cbKey := newTestCallbacks()
	keySess, err := keyEng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, keyDir, "sftp://"+sftpSrv.Addr()+"/srv/backup.zst"), defaultTestOpts(), cbKey)
	if err != nil {
		t.Fatalf("SFTPEngine.Start(key): %v", err)
	}
	keyMeta := cbKey.waitDone(t, 10*time.Second)
	gotSum, gotSize = readPartSHA256(t, base.FS, keyDir, keyMeta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("SFTP key-auth mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	_ = keySess.Cancel(context.Background())
	if err := keyEng.Close(); err != nil {
		t.Fatalf("SFTPEngine.Close(key): %v", err)
	}
	if keyEng.currentSnapshot() != nil {
		t.Fatal("expected SFTPEngine.Close to clear config snapshot")
	}
}

func TestExtProto_TCKProtocolEngineSuiteAndFailClosedZeroValues(t *testing.T) {
	defer verifyNoLeaks(t)

	assertFailClosedZeroEnginesAndSessions(t)

	smallPayload := makeTestPayload(24*1024, 0x5E)
	slowPayload := makeTestPayload(256*1024, 0x6F)

	t.Run("FTP_TCK", func(t *testing.T) {
		tck.RunProtocolEngineSuite(t, tck.ProtocolEngineFactory{
			NewCase: func(t *testing.T) tck.ProtocolEngineCase {
				srv := startMockFTPServer(t, "u", "p", map[string][]byte{
					"/fast.bin": smallPayload,
					"/slow.bin": slowPayload,
				}, nil, false, true)
				srv.slowDelay = 25 * time.Millisecond
				base, dir := newTestInfra(t)
				eng, err := NewFTPEngine(FTPConfig{
					BaseConfig: base,
					Username:   "u",
					Password:   secret.New("p"),
				})
				if err != nil {
					t.Fatalf("NewFTPEngine: %v", err)
				}
				t.Cleanup(func() {
					_ = eng.Close()
					srv.Close()
				})
				return tck.ProtocolEngineCase{
					Engine:      eng,
					ValidURIs:   []string{"ftp://host/file.bin", "ftps://host:990/file.bin", "ftp://host/"},
					InvalidURIs: []string{"http://host/file", "s3://b/k", "sftp://host/f", "ftp://", "ftp://host"},
					CompleteTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
						srv.slowDelay = 0
						return makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/fast.bin"), defaultTestOpts()
					},
					LongRunningTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
						srv.slowDelay = 25 * time.Millisecond
						return makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/slow.bin"), defaultTestOpts()
					},
					FatalErrorTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
						return makeExtTask(t, task.ProtocolFTP, dir, "ftp://"+srv.Addr()+"/missing.bin"), defaultTestOpts()
					},
				}
			},
		})
	})

	t.Run("WebDAV_TCK", func(t *testing.T) {
		tck.RunProtocolEngineSuite(t, tck.ProtocolEngineFactory{
			NewCase: func(t *testing.T) tck.ProtocolEngineCase {
				srv := startMockWebDAVServer(t, "u", "p", map[string][]byte{
					"/fast.bin": smallPayload,
					"/slow.bin": slowPayload,
				}, false)
				srv.srv.Config.SetKeepAlivesEnabled(false)
				base, dir := newTestInfra(t)
				eng, err := NewWebDAVEngine(WebDAVConfig{
					BaseConfig: base,
					Username:   "u",
					Password:   secret.New("p"),
					HTTPClient: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}},
				})
				if err != nil {
					t.Fatalf("NewWebDAVEngine: %v", err)
				}
				t.Cleanup(func() {
					_ = eng.Close()
					srv.Close()
				})
				return tck.ProtocolEngineCase{
					Engine:      eng,
					ValidURIs:   []string{"webdav://host/file.bin", "webdavs://host/file.bin"},
					InvalidURIs: []string{"http://host/file", "ftp://host/file", "webdav://"},
					CompleteTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
						srv.slowDelay = 0
						return makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/fast.bin"), defaultTestOpts()
					},
					LongRunningTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
						srv.slowDelay = 25 * time.Millisecond
						return makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/slow.bin"), defaultTestOpts()
					},
					FatalErrorTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
						return makeExtTask(t, task.ProtocolWebDAV, dir, "webdav://"+srv.HostPort()+"/missing.bin"), defaultTestOpts()
					},
				}
			},
		})
	})

	t.Run("S3_TCK", func(t *testing.T) {
		tck.RunProtocolEngineSuite(t, tck.ProtocolEngineFactory{
			NewCase: func(t *testing.T) tck.ProtocolEngineCase {
				srv := startMockS3Server(t, "AKIA123", "SECRET123", "us-east-1", map[string][]byte{
					"/bkt/fast.bin": smallPayload,
					"/bkt/slow.bin": slowPayload,
				})
				srv.srv.Config.SetKeepAlivesEnabled(false)
				base, dir := newTestInfra(t)
				eng, err := NewS3Engine(S3Config{
					BaseConfig:      base,
					Endpoint:        srv.URL(),
					Region:          "us-east-1",
					AccessKeyID:     "AKIA123",
					SecretAccessKey: secret.New("SECRET123"),
					UsePathStyle:    true,
					HTTPClient:      &http.Client{Transport: &http.Transport{DisableKeepAlives: true}},
				})
				if err != nil {
					t.Fatalf("NewS3Engine: %v", err)
				}
				t.Cleanup(func() {
					_ = eng.Close()
					srv.Close()
				})
				return tck.ProtocolEngineCase{
					Engine:      eng,
					ValidURIs:   []string{"s3://bucket/key.bin", "S3://bucket/a/b.bin", "s3://bucket/"},
					InvalidURIs: []string{"s3://bucket", "https://s3.example/b/k"},
					CompleteTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
						srv.slowDelay = 0
						return makeExtTask(t, task.ProtocolS3, dir, "s3://bkt/fast.bin"), defaultTestOpts()
					},
					LongRunningTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
						srv.slowDelay = 25 * time.Millisecond
						return makeExtTask(t, task.ProtocolS3, dir, "s3://bkt/slow.bin"), defaultTestOpts()
					},
					FatalErrorTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
						return makeExtTask(t, task.ProtocolS3, dir, "s3://bkt/missing.bin"), defaultTestOpts()
					},
				}
			},
		})
	})

	t.Run("SFTP_TCK", func(t *testing.T) {
		tck.RunProtocolEngineSuite(t, tck.ProtocolEngineFactory{
			NewCase: func(t *testing.T) tck.ProtocolEngineCase {
				srv := startMockSFTPServer(t, "u", "p", nil, map[string][]byte{
					"/fast.bin": smallPayload,
					"/slow.bin": slowPayload,
				})
				base, dir := newTestInfra(t)
				eng, err := NewSFTPEngine(SFTPConfig{
					BaseConfig:      base,
					HostKeyCallback: ssh.FixedHostKey(srv.HostKey()),
					Username:        "u",
					Password:        secret.New("p"),
					ReadChunkSize:   4 * 1024,
				})
				if err != nil {
					t.Fatalf("NewSFTPEngine: %v", err)
				}
				t.Cleanup(func() {
					_ = eng.Close()
					srv.Close()
				})
				return tck.ProtocolEngineCase{
					Engine:      eng,
					ValidURIs:   []string{"sftp://user@host/path/file.bin", "sftp://host:2222/file.bin", "sftp://host/"},
					InvalidURIs: []string{"sftp://host", "ftp://host/file.bin"},
					CompleteTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
						srv.slowDelay = 0
						return makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+srv.Addr()+"/fast.bin"), defaultTestOpts()
					},
					LongRunningTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
						srv.slowDelay = 25 * time.Millisecond
						return makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+srv.Addr()+"/slow.bin"), defaultTestOpts()
					},
					FatalErrorTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
						return makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+srv.Addr()+"/missing.bin"), defaultTestOpts()
					},
				}
			},
		})
	})
}

func assertFailClosedZeroEnginesAndSessions(t *testing.T) {
	t.Helper()
	var (
		zFTP    FTPEngine
		zDAV    WebDAVEngine
		zS3     S3Engine
		zSFTP   SFTPEngine
		zSess   Session
		dummyCB = newTestCallbacks()
	)
	if zFTP.IsValid() || zDAV.IsValid() || zS3.IsValid() || zSFTP.IsValid() || zSess.IsValid() {
		t.Fatal("zero-value engines and sessions must not be valid")
	}
	for _, eng := range []ports.ProtocolEngine{&zFTP, &zDAV, &zS3, &zSFTP} {
		if _, err := eng.Start(context.Background(), &task.Task{}, defaultTestOpts(), dummyCB); !errors.Is(err, ErrInvalidEngine) {
			t.Fatalf("zero %T.Start err = %v, want ErrInvalidEngine", eng, err)
		}
	}
	if err := zSess.Pause(context.Background()); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("zero Session.Pause = %v, want ErrInvalidSession", err)
	}
	if err := zSess.Cancel(context.Background()); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("zero Session.Cancel = %v, want ErrInvalidSession", err)
	}
	if err := zSess.UpdateOptions(ports.SessionUpdate{}); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("zero Session.UpdateOptions = %v, want ErrInvalidSession", err)
	}

	base, _ := newTestInfra(t)
	if _, err := NewS3Engine(S3Config{BaseConfig: base, AccessKeyID: "only-id"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewS3Engine(missing SecretAccessKey) = %v, want ErrInvalidConfig", err)
	}
	if _, err := NewSFTPEngine(SFTPConfig{
		BaseConfig: base,
		HostKeyCallback: func(string, net.Addr, ssh.PublicKey) error {
			return nil
		},
		PrivateKeyPassphrase: secret.New("orphan-passphrase"),
	}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("NewSFTPEngine(passphrase without key) = %v, want ErrInvalidConfig", err)
	}
	_ = algebraic.Some(true)
}

func TestSFTP_KnownHostsAndFailClosedCallbacks(t *testing.T) {
	defer verifyNoLeaks(t)

	hostSigner, _ := generateTestSSHKey(t)
	otherSigner, _ := generateTestSSHKey(t)
	revokedSigner, _ := generateTestSSHKey(t)
	caSigner, _ := generateTestSSHKey(t)

	hostAuth := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey())))
	revokedAuth := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(revokedSigner.PublicKey())))
	caAuth := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(caSigner.PublicKey())))

	fc := FailClosedHostKeyCallback()
	if err := fc("example.com:22", nil, hostSigner.PublicKey()); !errors.Is(err, ErrHostKeyRejected) {
		t.Fatalf("FailClosedHostKeyCallback err = %v, want ErrHostKeyRejected", err)
	}

	hashedDefault := makeHashedKnownHostToken("hashed.example.com", []byte("0123456789abcdef"))
	hashedPort := makeHashedKnownHostToken("[10.0.0.5]:2222", []byte("fedcba9876543210"))
	khData := strings.Join([]string{
		"# OpenSSH known_hosts fixture",
		"",
		"Example.COM,192.0.2.10 " + hostAuth,
		"[127.0.0.1]:2222,[::1]:2222 " + hostAuth,
		hashedDefault + " " + hostAuth,
		hashedPort + " " + hostAuth,
		"@cert-authority ca.example.com " + caAuth,
		"revoked.example.com " + revokedAuth,
		"@revoked revoked.example.com " + revokedAuth,
	}, "\r\n")

	cb, err := ParseKnownHostsCallback([]byte(khData))
	if err != nil {
		t.Fatalf("ParseKnownHostsCallback: %v", err)
	}

	for _, addr := range []string{
		"example.com:22",
		"EXAMPLE.COM",
		"192.0.2.10:22",
		"127.0.0.1:2222",
		"[::1]:2222",
		"hashed.example.com:22",
		"10.0.0.5:2222",
	} {
		if err := cb(addr, nil, hostSigner.PublicKey()); err != nil {
			t.Fatalf("known_hosts rejected valid host %q: %v", addr, err)
		}
	}

	rejectCases := []struct {
		name string
		addr string
		key  ssh.PublicKey
	}{
		{"wrong_port", "127.0.0.1:22", hostSigner.PublicKey()},
		{"unknown_host", "unknown.example.com:22", hostSigner.PublicKey()},
		{"key_mismatch", "example.com:22", otherSigner.PublicKey()},
		{"hashed_key_mismatch", "hashed.example.com:22", otherSigner.PublicKey()},
		{"cert_authority_not_host_key", "ca.example.com:22", caSigner.PublicKey()},
		{"revoked_takes_precedence", "revoked.example.com:22", revokedSigner.PublicKey()},
		{"nil_key", "example.com:22", nil},
	}
	for _, tc := range rejectCases {
		if err := cb(tc.addr, nil, tc.key); !errors.Is(err, ErrHostKeyRejected) {
			t.Fatalf("case %s (%q): err = %v, want ErrHostKeyRejected", tc.name, tc.addr, err)
		}
	}

	invalidInputs := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"comments_only", "# only comments\n   \n"},
		{"missing_key", "example.com\n"},
		{"bad_key", "example.com ssh-ed25519 NOT_VALID_BASE64!!!\n"},
		{"bad_marker", "@unknown example.com " + hostAuth + "\n"},
		{"wildcard_trusted", "* " + hostAuth + "\n"},
		{"bad_hash_version", "|2|AAAA|BBBB " + hostAuth + "\n"},
		{"bad_hash_digest_len", "|1|" + base64.StdEncoding.EncodeToString([]byte("salt")) + "|" + base64.StdEncoding.EncodeToString([]byte("short")) + " " + hostAuth + "\n"},
		{"empty_comma_pattern", "a.example,,b.example " + hostAuth + "\n"},
	}
	for _, tc := range invalidInputs {
		if _, err := ParseKnownHostsCallback([]byte(tc.raw)); !errors.Is(err, ErrInvalidConfig) {
			t.Fatalf("ParseKnownHostsCallback(%s) = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	payload := makeTestPayload(32*1024, 0x9B)
	wantSum := sha256.Sum256(payload)
	sftpSrv := startMockSFTPServer(t, "khuser", "khpass", nil, map[string][]byte{
		"/data/kh.bin": payload,
	})
	defer sftpSrv.Close()

	base, dir := newTestInfra(t)
	host, port, err := net.SplitHostPort(sftpSrv.Addr())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	srvHashed := makeHashedKnownHostToken(fmt.Sprintf("[%s]:%s", host, port), []byte("sftp-test-salt!!"))
	srvKHLine := srvHashed + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sftpSrv.HostKey()))) + "\n"
	srvCB, err := ParseKnownHostsCallback([]byte(srvKHLine))
	if err != nil {
		t.Fatalf("ParseKnownHostsCallback(loopback): %v", err)
	}

	eng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: srvCB,
		Username:        "khuser",
		Password:        secret.New("khpass"),
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine(known_hosts): %v", err)
	}
	defer func() { _ = eng.Close() }()

	dlCB := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+sftpSrv.Addr()+"/data/kh.bin"), defaultTestOpts(), dlCB)
	if err != nil {
		t.Fatalf("Start(known_hosts): %v", err)
	}
	meta := dlCB.waitDone(t, 10*time.Second)
	gotSum, gotSize := readPartSHA256(t, base.FS, dir, meta.Files[0].RelPath)
	if gotSize != int64(len(payload)) || gotSum != wantSum {
		t.Fatalf("known_hosts SFTP download mismatch: size=%d, sum=%x", gotSize, gotSum)
	}
	_ = sess.Cancel(context.Background())

	fcEng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: FailClosedHostKeyCallback(),
		Username:        "khuser",
		Password:        secret.New("khpass"),
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine(failclosed): %v", err)
	}
	defer func() { _ = fcEng.Close() }()

	fcCB := newTestCallbacks()
	fcSess, err := fcEng.Start(context.Background(), makeExtTask(t, task.ProtocolSFTP, dir, "sftp://"+sftpSrv.Addr()+"/data/kh.bin"), defaultTestOpts(), fcCB)
	if err != nil {
		t.Fatalf("Start(failclosed): %v", err)
	}
	kind, rejErr := fcCB.waitError(t, 10*time.Second)
	if kind != task.ErrorAuthFailed || !errors.Is(rejErr, ErrHostKeyRejected) {
		t.Fatalf("FailClosedHostKeyCallback SFTP = (%v, %v), want (ErrorAuthFailed, ErrHostKeyRejected)", kind, rejErr)
	}
	_ = fcSess.Cancel(context.Background())
}

func makeHashedKnownHostToken(hostToken string, salt []byte) string {
	mac := hmac.New(sha1.New, salt)
	_, _ = mac.Write([]byte(hostToken))
	return "|1|" + base64.StdEncoding.EncodeToString(salt) + "|" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

type raceTestEngines struct {
	ftp  *FTPEngine
	dav  *WebDAVEngine
	s3   *S3Engine
	sftp *SFTPEngine
}

func newRaceTestEngines(t *testing.T, base BaseConfig) raceTestEngines {
	t.Helper()
	ftpEng, err := NewFTPEngine(FTPConfig{BaseConfig: base, Username: "u", Password: secret.New("pw")})
	if err != nil {
		t.Fatalf("NewFTPEngine: %v", err)
	}
	davEng, err := NewWebDAVEngine(WebDAVConfig{BaseConfig: base, Username: "u", Password: secret.New("pw")})
	if err != nil {
		t.Fatalf("NewWebDAVEngine: %v", err)
	}
	s3Eng, err := NewS3Engine(S3Config{
		BaseConfig:      base,
		Endpoint:        "http://127.0.0.1:9000",
		AccessKeyID:     "AKIA",
		SecretAccessKey: secret.New("secret"),
	})
	if err != nil {
		t.Fatalf("NewS3Engine: %v", err)
	}
	sftpEng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: FailClosedHostKeyCallback(),
		Username:        "u",
		Password:        secret.New("pw"),
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	return raceTestEngines{ftp: ftpEng, dav: davEng, s3: s3Eng, sftp: sftpEng}
}

func (e raceTestEngines) closeAll(ctx context.Context) error {
	return errors.Join(
		e.ftp.CloseContext(ctx),
		e.dav.CloseContext(ctx),
		e.s3.CloseContext(ctx),
		e.sftp.CloseContext(ctx),
	)
}

func (e raceTestEngines) readCredsLoop() error {
	for range 20 {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://127.0.0.1:9000/b/k", nil)
		_, ftpErr := e.ftp.resolvePasswordBox(&ftpTarget{})
		_, davErr := e.dav.resolvePasswordBox(&webdavTarget{})
		s3Err := e.s3.signRequest(e.s3.currentSnapshot(), req)
		_, sftpErr := e.sftp.buildSSHAuthMethods(e.sftp.currentSnapshot(), &sftpTarget{})
		for _, err := range []error{ftpErr, davErr, s3Err, sftpErr} {
			if err != nil && !errors.Is(err, ErrEngineClosed) {
				return err
			}
		}
	}
	return nil
}

func runCloseContextRaceIteration(t *testing.T, base BaseConfig) {
	t.Helper()
	engs := newRaceTestEngines(t, base)
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	start := make(chan struct{})
	err := conc.RunWait(context.Background(), func(_ context.Context, n *conc.Nursery) error {
		for i := range 4 {
			closeCtx := context.Background()
			if i%2 == 1 {
				closeCtx = canceledCtx
			}
			_ = n.Go(func(_ context.Context) error {
				<-start
				return engs.closeAll(closeCtx)
			})
			_ = n.Go(func(_ context.Context) error {
				<-start
				return engs.readCredsLoop()
			})
		}
		close(start)
		return nil
	})
	if err != nil {
		t.Fatalf("concurrent CloseContext/cred read failed: %v", err)
	}
	if engs.ftp.cfg.Password.IsValid() || engs.dav.cfg.Password.IsValid() ||
		engs.s3.currentSnapshot() != nil || engs.sftp.currentSnapshot() != nil {
		t.Fatal("expected all engine credential references to be cleared after CloseContext")
	}
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://127.0.0.1:9000/b/k", nil)
	if err := engs.s3.signRequest(engs.s3.currentSnapshot(), req); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("s3Eng.signRequest after CloseContext = %v, want ErrEngineClosed", err)
	}
}

func TestExtProto_CloseContextConcurrentWithCloseAndCredReads(t *testing.T) {
	defer verifyNoLeaks(t)
	base, _ := newTestInfra(t)
	for range 10 {
		runCloseContextRaceIteration(t, base)
	}
}
