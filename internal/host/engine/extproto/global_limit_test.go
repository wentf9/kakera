package extproto

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/core/ports/tck"
)

type spyGlobalLimiter struct {
	calls atomic.Int64
	bytes atomic.Int64
}

func (s *spyGlobalLimiter) WaitN(ctx context.Context, n int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.calls.Add(1)
	s.bytes.Add(n)
	return nil
}

type gatedGlobalLimiter struct {
	enteredOnce sync.Once
	entered     chan struct{}
	release     chan struct{}
	calls       atomic.Int64
	bytes       atomic.Int64
}

func newGatedGlobalLimiter() *gatedGlobalLimiter {
	return &gatedGlobalLimiter{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (g *gatedGlobalLimiter) WaitN(ctx context.Context, n int64) error {
	g.calls.Add(1)
	g.bytes.Add(n)
	g.enteredOnce.Do(func() { close(g.entered) })
	select {
	case <-g.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestExtProto_GlobalDownloadLimiterAcrossEnginesAndFailClosed(t *testing.T) {
	defer verifyNoLeaks(t)

	t.Run("zero_value_fail_closed", func(t *testing.T) {
		var (
			zeroFTP    FTPEngine
			zeroWebDAV WebDAVEngine
			zeroS3     S3Engine
			zeroSFTP   SFTPEngine
		)
		for _, aware := range []ports.GlobalDownloadLimiterAwareEngine{&zeroFTP, &zeroWebDAV, &zeroS3, &zeroSFTP} {
			if err := aware.SetGlobalDownloadLimiter(nil); !errors.Is(err, ErrEngineClosed) {
				t.Fatalf("zero %T.SetGlobalDownloadLimiter err = %v, want ErrEngineClosed", aware, err)
			}
		}
	})

	t.Run("webdav_live_transfer_invokes_global_limiter", func(t *testing.T) {
		payload := makeTestPayload(96*kiB, 0x3C)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("Content-Length", "98304")
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(payload)
		}))
		defer srv.Close()

		base, dir := newTestInfra(t)
		eng, err := NewWebDAVEngine(WebDAVConfig{
			BaseConfig: base,
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatalf("NewWebDAVEngine: %v", err)
		}
		defer func() { _ = eng.Close() }()

		spy := &spyGlobalLimiter{}
		if err := eng.SetGlobalDownloadLimiter(spy); err != nil {
			t.Fatalf("SetGlobalDownloadLimiter: %v", err)
		}

		webdavURI := "webdav://" + strings.TrimPrefix(srv.URL, "http://") + "/paced.bin"
		tk := makeExtTask(t, task.ProtocolWebDAV, dir, webdavURI)
		opts := defaultTestOpts()
		opts.MaxDownloadLimit = option.UnlimitedByteRate()

		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
			t.Fatalf("Start: %v", err)
		}
		cb.waitDone(t, 10*time.Second)

		if spy.calls.Load() == 0 || spy.bytes.Load() != int64(len(payload)) {
			t.Fatalf("WebDAV global download limiter observed (calls=%d, bytes=%d), want (>0, %d)",
				spy.calls.Load(), spy.bytes.Load(), len(payload))
		}

		if err := eng.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := eng.SetGlobalDownloadLimiter(spy); !errors.Is(err, ErrEngineClosed) {
			t.Fatalf("closed WebDAVEngine.SetGlobalDownloadLimiter err = %v, want ErrEngineClosed", err)
		}
	})

	t.Run("sftp_live_transfer_invokes_global_limiter", testSFTPGlobalLimiterSpy)
	t.Run("sftp_live_transfer_throttled_by_global_limiter", testSFTPGlobalLimiterThrottles)
	t.Run("sftp_cancel_unblocks_global_limiter_wait", testSFTPGlobalLimiterCancel)
}

func testSFTPGlobalLimiterSpy(t *testing.T) {
	payload := makeTestPayload(96*kiB, 0x5A)
	srv := startMockSFTPServer(t, "sftpuser", "sftppass", nil, map[string][]byte{
		"/paced.bin": payload,
	})
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: ssh.FixedHostKey(srv.HostKey()),
		Username:        "sftpuser",
		Password:        secret.New("sftppass"),
		ReadChunkSize:   16 * kiB,
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	spy := &spyGlobalLimiter{}
	if err := eng.SetGlobalDownloadLimiter(spy); err != nil {
		t.Fatalf("SetGlobalDownloadLimiter: %v", err)
	}

	sftpURI := "sftp://" + srv.Addr() + "/paced.bin"
	tk := makeExtTask(t, task.ProtocolSFTP, dir, sftpURI)
	opts := defaultTestOpts()
	opts.MaxDownloadLimit = option.UnlimitedByteRate()

	cb := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cb.waitDone(t, 10*time.Second)

	if spy.calls.Load() < 6 || spy.bytes.Load() != int64(len(payload)) {
		t.Fatalf("SFTP global download limiter observed (calls=%d, bytes=%d), want (>=6, %d)",
			spy.calls.Load(), spy.bytes.Load(), len(payload))
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := eng.SetGlobalDownloadLimiter(spy); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("closed SFTPEngine.SetGlobalDownloadLimiter err = %v, want ErrEngineClosed", err)
	}
}

func testSFTPGlobalLimiterThrottles(t *testing.T) {
	payload := makeTestPayload(64*kiB, 0x6B)
	srv := startMockSFTPServer(t, "sftpuser", "sftppass", nil, map[string][]byte{
		"/gated.bin": payload,
	})
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: ssh.FixedHostKey(srv.HostKey()),
		Username:        "sftpuser",
		Password:        secret.New("sftppass"),
		ReadChunkSize:   16 * kiB,
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	gate := newGatedGlobalLimiter()
	if err := eng.SetGlobalDownloadLimiter(gate); err != nil {
		t.Fatalf("SetGlobalDownloadLimiter: %v", err)
	}

	sftpURI := "sftp://" + srv.Addr() + "/gated.bin"
	tk := makeExtTask(t, task.ProtocolSFTP, dir, sftpURI)
	opts := defaultTestOpts()
	opts.MaxDownloadLimit = option.UnlimitedByteRate()

	cb := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
		t.Fatalf("Start: %v", err)
	}

	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SFTP transfer to invoke global download limiter")
	}

	select {
	case <-cb.doneCh:
		t.Fatal("SFTP transfer completed while global download limiter gate was closed")
	default:
	}
	if got := gate.bytes.Load(); got != 16*kiB {
		t.Fatalf("bytes paced while gated on first chunk = %d, want %d", got, 16*kiB)
	}

	close(gate.release)
	cb.waitDone(t, 10*time.Second)

	if got := gate.bytes.Load(); got != int64(len(payload)) {
		t.Fatalf("total paced SFTP bytes = %d, want %d", got, len(payload))
	}
}

func testSFTPGlobalLimiterCancel(t *testing.T) {
	payload := makeTestPayload(64*kiB, 0x7C)
	srv := startMockSFTPServer(t, "sftpuser", "sftppass", nil, map[string][]byte{
		"/cancel.bin": payload,
	})
	defer srv.Close()

	base, dir := newTestInfra(t)
	eng, err := NewSFTPEngine(SFTPConfig{
		BaseConfig:      base,
		HostKeyCallback: ssh.FixedHostKey(srv.HostKey()),
		Username:        "sftpuser",
		Password:        secret.New("sftppass"),
		ReadChunkSize:   16 * kiB,
	})
	if err != nil {
		t.Fatalf("NewSFTPEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	gate := newGatedGlobalLimiter()
	if err := eng.SetGlobalDownloadLimiter(gate); err != nil {
		t.Fatalf("SetGlobalDownloadLimiter: %v", err)
	}

	sftpURI := "sftp://" + srv.Addr() + "/cancel.bin"
	tk := makeExtTask(t, task.ProtocolSFTP, dir, sftpURI)
	opts := defaultTestOpts()
	opts.MaxDownloadLimit = option.UnlimitedByteRate()

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	select {
	case <-gate.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SFTP transfer to enter global limiter")
	}

	cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sess.Cancel(cancelCtx); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
}

func TestExtProto_SFTP_TCKGlobalDownloadLimiterAwareEngine(t *testing.T) {
	defer verifyNoLeaks(t)
	tck.RunGlobalDownloadLimiterAwareEngineSuite(t, tck.GlobalDownloadLimiterEngineFactory{
		NewCase: func(t *testing.T) tck.GlobalDownloadLimiterEngineCase {
			payload := makeTestPayload(64*kiB, 0x8D)
			srv := startMockSFTPServer(t, "sftpuser", "sftppass", nil, map[string][]byte{
				"/tck-paced.bin": payload,
			})
			t.Cleanup(srv.Close)

			base, dir := newTestInfra(t)
			eng, err := NewSFTPEngine(SFTPConfig{
				BaseConfig:      base,
				HostKeyCallback: ssh.FixedHostKey(srv.HostKey()),
				Username:        "sftpuser",
				Password:        secret.New("sftppass"),
				ReadChunkSize:   16 * kiB,
			})
			if err != nil {
				t.Fatalf("NewSFTPEngine: %v", err)
			}
			t.Cleanup(func() { _ = eng.Close() })

			sftpURI := "sftp://" + srv.Addr() + "/tck-paced.bin"
			return tck.GlobalDownloadLimiterEngineCase{
				Engine: eng,
				Aware:  eng,
				CompleteTask: func(t *testing.T) (*task.Task, option.EffectiveTaskOptions) {
					opts := defaultTestOpts()
					opts.MaxDownloadLimit = option.UnlimitedByteRate()
					return makeExtTask(t, task.ProtocolSFTP, dir, sftpURI), opts
				},
			}
		},
	})
}
