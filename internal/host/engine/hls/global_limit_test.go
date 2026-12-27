package hls

import (
	"context"
	"errors"
	"io"
	nethttp "net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/internal/host/sys"
)

type spyRateLimiter struct {
	calls atomic.Int64
	bytes atomic.Int64
}

func (s *spyRateLimiter) WaitN(ctx context.Context, n int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.calls.Add(1)
	s.bytes.Add(n)
	return nil
}

func TestHLS_GlobalDownloadLimiterEnforcedAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroEng Engine
	if err := zeroEng.SetGlobalDownloadLimiter(nil); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("zero Engine.SetGlobalDownloadLimiter err = %v, want ErrEngineClosed", err)
	}

	segPayload := deterministicBytes(808, 96<<10)
	mux := nethttp.NewServeMux()
	mux.HandleFunc("/global-lim.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/seg0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = w.Write(segPayload)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	spy := &spyRateLimiter{}
	if err := eng.SetGlobalDownloadLimiter(spy); err != nil {
		t.Fatalf("SetGlobalDownloadLimiter: %v", err)
	}

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000019", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/global-lim.m3u8"})
	opts := defaultTestEffectiveOptions()
	opts.MaxDownloadLimit = option.UnlimitedByteRate()

	cb := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cb.waitDone(t, 10*time.Second)

	if spy.calls.Load() == 0 || spy.bytes.Load() != int64(len(segPayload)) {
		t.Fatalf("global download limiter observed (calls=%d, bytes=%d), want (>0, %d)",
			spy.calls.Load(), spy.bytes.Load(), len(segPayload))
	}

	if err := eng.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := eng.SetGlobalDownloadLimiter(spy); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("closed Engine.SetGlobalDownloadLimiter err = %v, want ErrEngineClosed", err)
	}
}
