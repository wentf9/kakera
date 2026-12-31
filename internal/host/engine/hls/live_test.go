package hls

import (
	"context"
	"errors"
	"fmt"
	"io"
	nethttp "net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/fsm"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

// fakeLiveClock 提供线程安全的虚拟时钟，精确驱动直播轮询定时器与停更超时，零 time.Sleep。
type fakeLiveClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*fakeLiveTimer
	armedCh chan struct{}
}

type fakeLiveTimer struct {
	clock    *fakeLiveClock
	ch       chan time.Time
	deadline time.Time
	active   bool
	stopped  bool
}

func newFakeLiveClock(start time.Time) *fakeLiveClock {
	return &fakeLiveClock{
		now:     start,
		armedCh: make(chan struct{}, 1),
	}
}

func (c *fakeLiveClock) notifyArmedLocked() {
	select {
	case c.armedCh <- struct{}{}:
	default:
	}
}

func (c *fakeLiveClock) timerArmedCh() <-chan struct{} {
	return c.armedCh
}

// readyToAdvance returns true when at least one timer is actively armed and no
// live (unstopped) timer still has an unconsumed tick waiting in its channel.
func (c *fakeLiveClock) readyToAdvance() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	hasActive := false
	for _, tm := range c.timers {
		if tm.stopped {
			continue
		}
		if len(tm.ch) > 0 {
			return false
		}
		if tm.active {
			hasActive = true
		}
	}
	return hasActive
}

func (c *fakeLiveClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeLiveClock) Since(t time.Time) time.Duration {
	return c.Now().Sub(t)
}

func (c *fakeLiveClock) NewTimer(d time.Duration) ports.Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d < 0 {
		d = 0
	}
	tm := &fakeLiveTimer{
		clock:    c,
		ch:       make(chan time.Time, 1),
		deadline: c.now.Add(d),
		active:   true,
	}
	if d == 0 {
		tm.active = false
		tm.ch <- c.now
	} else {
		c.notifyArmedLocked()
	}
	c.timers = append(c.timers, tm)
	return tm
}

func (c *fakeLiveClock) Sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	tm := c.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *fakeLiveClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	now := c.now
	for _, tm := range c.timers {
		if tm.active && !tm.deadline.After(now) {
			tm.active = false
			select {
			case tm.ch <- now:
			default:
			}
		}
	}
	c.mu.Unlock()
}

func (t *fakeLiveTimer) C() <-chan time.Time { return t.ch }

func (t *fakeLiveTimer) Stop() bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	was := t.active
	t.active = false
	t.stopped = true
	return was
}

func (t *fakeLiveTimer) Reset(d time.Duration) bool {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	if d < 0 {
		d = 0
	}
	was := t.active
	t.stopped = false
	select {
	case <-t.ch:
	default:
	}
	if d == 0 {
		t.active = false
		t.ch <- t.clock.now
		return was
	}
	t.deadline = t.clock.now.Add(d)
	t.active = true
	t.clock.notifyArmedLocked()
	return was
}

func TestHLS_LiveSlidingWindowOutOfOrderAndEndList(t *testing.T) {
	defer goleak.VerifyNone(t)

	segs := make([][]byte, 6)
	for i := range segs {
		segs[i] = deterministicBytes(3100+i, 1024+i*111)
	}
	// LiveFromStart=false：初始列表含 0..3（4片），应从末尾 3 片（1,2,3）起录，后续推进到 4,5+ENDLIST。
	expected := concatBytes(segs[1], segs[2], segs[3], segs[4], segs[5])

	var pollCount atomic.Int32
	seg2Done := make(chan struct{})
	var seg2Once sync.Once
	var seg0Hits atomic.Int32

	initialWindow := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXTINF:2.0,\ns0.ts\n#EXTINF:2.0,\ns1.ts\n#EXTINF:2.0,\ns2.ts\n#EXTINF:2.0,\ns3.ts\n"
	mux := nethttp.NewServeMux()
	mux.HandleFunc("/live/channel.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		n := pollCount.Add(1)
		switch n {
		case 1:
			_, _ = io.WriteString(w, initialWindow)
		case 2:
			// 滑动窗口未变一次，验证缩短轮询与去重。
			_, _ = io.WriteString(w, initialWindow)
		case 3:
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:2\n#EXTINF:2.0,\ns2.ts\n#EXTINF:2.0,\ns3.ts\n#EXTINF:2.0,\ns4.ts\n")
		default:
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:3\n#EXTINF:2.0,\ns3.ts\n#EXTINF:2.0,\ns4.ts\n#EXTINF:2.0,\ns5.ts\n#EXT-X-ENDLIST\n")
		}
	})
	for i := range segs {
		idx := i
		mux.HandleFunc(fmt.Sprintf("/live/s%d.ts", idx), func(w nethttp.ResponseWriter, r *nethttp.Request) {
			if idx == 0 {
				seg0Hits.Add(1)
			}
			// 制造乱序到达：s1 等待 s2 先完成后才返回，验证有序重组缓冲。
			if idx == 1 {
				select {
				case <-seg2Done:
				case <-r.Context().Done():
					return
				}
			}
			_, _ = w.Write(segs[idx])
			if idx == 2 {
				seg2Once.Do(func() { close(seg2Done) })
			}
		})
	}

	srv := httptest.NewServer(mux)
	defer srv.Close()

	clk := newFakeLiveClock(time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC))
	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, clk))
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000301", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/live/channel.m3u8"})
	opts := defaultTestEffectiveOptions()
	opts.Split = 4
	opts.MaxConnectionPerServer = 4

	cb := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// 逐步推进虚拟时钟驱动各轮询周期直至自然收到 ENDLIST 交付。
	advanceUntilDone(t, clk, cb, 500*time.Millisecond)

	if seg0Hits.Load() != 0 {
		t.Fatalf("LiveFromStart=false should skip oldest s0.ts, got %d hits", seg0Hits.Load())
	}
	meta := cb.resolvedMeta()
	if len(meta.Files) != 1 || meta.Files[0].Length != int64(len(expected)) || meta.TotalLength != int64(len(expected)) {
		t.Fatalf("unexpected final live metadata: %+v (want len=%d)", meta, len(expected))
	}
	partDest := mustRootedDest(t, fs.LocalPathFlavor(), "channel.ts.part")
	assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), expected)
	assertStagingRemoved(t, fs, dir, tk.ID.String())
}

func TestHLS_LiveFinishRecordingAndVODRejectsFinish(t *testing.T) {
	defer goleak.VerifyNone(t)

	seg0 := deterministicBytes(3201, 2048)
	seg1 := deterministicBytes(3202, 2048)
	expected := concatBytes(seg0, seg1)

	seg1Served := make(chan struct{})
	var seg1Once sync.Once
	vodBlock := make(chan struct{})
	vodStarted := make(chan struct{})
	var vodOnce sync.Once

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/live/stream.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:10\n#EXTINF:4.0,\ns0.ts\n#EXTINF:4.0,\ns1.ts\n")
	})
	mux.HandleFunc("/live/s0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg0) })
	mux.HandleFunc("/live/s1.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = w.Write(seg1)
		seg1Once.Do(func() { close(seg1Served) })
	})
	mux.HandleFunc("/vod/movie.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nv0.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/vod/v0.ts", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
		vodOnce.Do(func() { close(vodStarted) })
		select {
		case <-vodBlock:
		case <-r.Context().Done():
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	// 1. VOD 会话调用 FinishRecording 必须拒绝并映射 fsm.ErrIllegalTransition。
	vodDir := mustLocalDir(t, t.TempDir())
	vodTask := makeHLSTask(t, "0000000000000302", vodDir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/vod/movie.m3u8"})
	vodCB := newTestCallbacks()
	vodSess, err := eng.Start(context.Background(), vodTask, defaultTestEffectiveOptions(), vodCB)
	if err != nil {
		t.Fatalf("Start VOD: %v", err)
	}
	<-vodStarted
	liveCap, ok := vodSess.(ports.LiveStoppableSession)
	if !ok {
		t.Fatal("Session must implement ports.LiveStoppableSession")
	}
	finErr := liveCap.FinishRecording(context.Background())
	if !errors.Is(finErr, ErrNotLiveSession) || !errors.Is(finErr, fsm.ErrIllegalTransition) {
		t.Fatalf("VOD FinishRecording err = %v, want ErrNotLiveSession + fsm.ErrIllegalTransition", finErr)
	}
	close(vodBlock)
	_ = vodSess.Cancel(context.Background())

	// 2. 直播会话调用 FinishRecording 优雅收尾并交付已录数据。
	liveDir := mustLocalDir(t, t.TempDir())
	liveTask := makeHLSTask(t, "0000000000000303", liveDir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/live/stream.m3u8"})
	liveCB := newTestCallbacks()
	liveSess, err := eng.Start(context.Background(), liveTask, defaultTestEffectiveOptions(), liveCB)
	if err != nil {
		t.Fatalf("Start live: %v", err)
	}
	select {
	case <-seg1Served:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for seg1")
	}
	if err := liveSess.(ports.LiveStoppableSession).FinishRecording(context.Background()); err != nil {
		t.Fatalf("FinishRecording: %v", err)
	}
	liveCB.waitDone(t, 10*time.Second)

	partDest := mustRootedDest(t, fs.LocalPathFlavor(), "stream.ts.part")
	assertSHA256Equal(t, readScopedFile(t, fs, liveDir, partDest), expected)
	assertStagingRemoved(t, fs, liveDir, liveTask.ID.String())
}

func TestHLS_LiveLimitsStallAnd404Delivery(t *testing.T) {
	defer goleak.VerifyNone(t)

	seg0 := deterministicBytes(3301, 1500)
	seg1 := deterministicBytes(3302, 1500)
	seg2 := deterministicBytes(3303, 1500)

	t.Run("LiveMaxDuration", func(t *testing.T) {
		mux := nethttp.NewServeMux()
		mux.HandleFunc("/dur.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:3.0,\ns0.ts\n#EXTINF:3.0,\ns1.ts\n#EXTINF:3.0,\ns2.ts\n")
		})
		mux.HandleFunc("/s0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg0) })
		mux.HandleFunc("/s1.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg1) })
		mux.HandleFunc("/s2.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg2) })

		srv := httptest.NewServer(mux)
		defer srv.Close()

		fs := osfs.NewScopedFS()
		fetcher := newLoopbackRangeFetcher(srv)
		defer fetcher.Close()

		cfg := DefaultConfig(fs, fetcher, sys.NewRealClock())
		cfg.StreamingPolicy.LiveMaxDuration = 6 * time.Second
		cfg.StreamingPolicy.LiveFromStart = true
		eng := mustNewEngine(t, cfg)
		defer func() { _ = eng.Close() }()

		dir := mustLocalDir(t, t.TempDir())
		tk := makeHLSTask(t, "0000000000000304", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/dur.m3u8"})
		opts := defaultTestEffectiveOptions()
		opts.Split = 1
		opts.MaxConnectionPerServer = 1
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
			t.Fatal(err)
		}
		cb.waitDone(t, 10*time.Second)

		partDest := mustRootedDest(t, fs.LocalPathFlavor(), "dur.ts.part")
		assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), concatBytes(seg0, seg1))
	})

	t.Run("LiveMaxBytes", func(t *testing.T) {
		mux := nethttp.NewServeMux()
		mux.HandleFunc("/bytes.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:3.0,\ns0.ts\n#EXTINF:3.0,\ns1.ts\n#EXTINF:3.0,\ns2.ts\n")
		})
		mux.HandleFunc("/s0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg0) })
		mux.HandleFunc("/s1.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg1) })
		mux.HandleFunc("/s2.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg2) })

		srv := httptest.NewServer(mux)
		defer srv.Close()

		fs := osfs.NewScopedFS()
		fetcher := newLoopbackRangeFetcher(srv)
		defer fetcher.Close()

		cfg := DefaultConfig(fs, fetcher, sys.NewRealClock())
		cfg.StreamingPolicy.LiveMaxBytes = 2500
		cfg.StreamingPolicy.LiveFromStart = true
		eng := mustNewEngine(t, cfg)
		defer func() { _ = eng.Close() }()

		dir := mustLocalDir(t, t.TempDir())
		tk := makeHLSTask(t, "0000000000000305", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/bytes.m3u8"})
		opts := defaultTestEffectiveOptions()
		opts.Split = 1
		opts.MaxConnectionPerServer = 1
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
			t.Fatal(err)
		}
		cb.waitDone(t, 10*time.Second)

		partDest := mustRootedDest(t, fs.LocalPathFlavor(), "bytes.ts.part")
		assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), concatBytes(seg0, seg1))
	})

	t.Run("LiveStallTimeoutDeliversRecordedData", func(t *testing.T) {
		mux := nethttp.NewServeMux()
		mux.HandleFunc("/stall.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.0,\ns0.ts\n")
		})
		mux.HandleFunc("/s0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg0) })

		srv := httptest.NewServer(mux)
		defer srv.Close()

		clk := newFakeLiveClock(time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC))
		fs := osfs.NewScopedFS()
		fetcher := newLoopbackRangeFetcher(srv)
		defer fetcher.Close()

		cfg := DefaultConfig(fs, fetcher, clk)
		cfg.StreamingPolicy.LiveStallTimeout = 5 * time.Second
		eng := mustNewEngine(t, cfg)
		defer func() { _ = eng.Close() }()

		dir := mustLocalDir(t, t.TempDir())
		tk := makeHLSTask(t, "0000000000000306", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/stall.m3u8"})
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb); err != nil {
			t.Fatal(err)
		}
		advanceUntilDone(t, clk, cb, 1*time.Second)

		partDest := mustRootedDest(t, fs.LocalPathFlavor(), "stall.ts.part")
		assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), seg0)
	})

	t.Run("Live404AfterRecordedSegmentDelivers", func(t *testing.T) {
		var hits atomic.Int32
		mux := nethttp.NewServeMux()
		mux.HandleFunc("/eof404.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
			if hits.Add(1) == 1 {
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\ns0.ts\n")
				return
			}
			w.WriteHeader(nethttp.StatusNotFound)
		})
		mux.HandleFunc("/s0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg0) })

		srv := httptest.NewServer(mux)
		defer srv.Close()

		clk := newFakeLiveClock(time.Date(2026, 12, 25, 14, 30, 0, 0, time.UTC))
		fs := osfs.NewScopedFS()
		fetcher := newLoopbackRangeFetcher(srv)
		defer fetcher.Close()

		eng := mustNewEngine(t, DefaultConfig(fs, fetcher, clk))
		defer func() { _ = eng.Close() }()

		dir := mustLocalDir(t, t.TempDir())
		tk := makeHLSTask(t, "0000000000000312", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/eof404.m3u8"})
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb); err != nil {
			t.Fatal(err)
		}
		advanceUntilDone(t, clk, cb, 500*time.Millisecond)

		partDest := mustRootedDest(t, fs.LocalPathFlavor(), "eof404.ts.part")
		assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), seg0)
	})

	t.Run("Live410AfterRecordedSegmentDelivers", func(t *testing.T) {
		var hits atomic.Int32
		mux := nethttp.NewServeMux()
		mux.HandleFunc("/gone.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
			if hits.Add(1) == 1 {
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\ns0.ts\n")
				return
			}
			w.WriteHeader(nethttp.StatusGone)
		})
		mux.HandleFunc("/s0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg0) })

		srv := httptest.NewServer(mux)
		defer srv.Close()

		clk := newFakeLiveClock(time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC))
		fs := osfs.NewScopedFS()
		fetcher := newLoopbackRangeFetcher(srv)
		defer fetcher.Close()

		eng := mustNewEngine(t, DefaultConfig(fs, fetcher, clk))
		defer func() { _ = eng.Close() }()

		dir := mustLocalDir(t, t.TempDir())
		tk := makeHLSTask(t, "0000000000000307", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/gone.m3u8"})
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb); err != nil {
			t.Fatal(err)
		}
		advanceUntilDone(t, clk, cb, 500*time.Millisecond)

		partDest := mustRootedDest(t, fs.LocalPathFlavor(), "gone.ts.part")
		assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), seg0)
	})
}

func TestHLS_LivePauseAndContinueResumeMultiTrack(t *testing.T) {
	defer goleak.VerifyNone(t)

	vid0 := deterministicBytes(3401, 1024)
	vid1 := deterministicBytes(3402, 1024)
	vid2 := deterministicBytes(3403, 1024)
	wantVideo := concatBytes(vid0, vid1, vid2)

	vtt0 := "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nPart A\n"
	vtt1 := "WEBVTT\n\n00:00:02.000 --> 00:00:04.000\nPart B\n"
	vtt2 := "WEBVTT\n\n00:00:04.000 --> 00:00:06.000\nPart C\n"
	wantSub := "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nPart A\n\n00:00:02.000 --> 00:00:04.000\nPart B\n\n00:00:04.000 --> 00:00:06.000\nPart C\n\n"

	var phase atomic.Int32
	phase.Store(1)
	var v0Hits atomic.Int32
	var v1Hits atomic.Int32

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/live/master.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, strings.Join([]string{
			"#EXTM3U",
			`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="sub",NAME="English",LANGUAGE="en",DEFAULT=YES,URI="sub.m3u8"`,
			`#EXT-X-STREAM-INF:BANDWIDTH=2000000,SUBTITLES="sub"`,
			"vid.m3u8",
		}, "\n"))
	})
	mux.HandleFunc("/live/vid.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		if phase.Load() == 1 {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.0,\nv0.ts\n#EXTINF:2.0,\nv1.ts\n")
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.0,\nv0.ts\n#EXTINF:2.0,\nv1.ts\n#EXTINF:2.0,\nv2.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/live/sub.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		if phase.Load() == 1 {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.0,\nc0.vtt\n#EXTINF:2.0,\nc1.vtt\n")
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.0,\nc0.vtt\n#EXTINF:2.0,\nc1.vtt\n#EXTINF:2.0,\nc2.vtt\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/live/v0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { v0Hits.Add(1); _, _ = w.Write(vid0) })
	mux.HandleFunc("/live/v1.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { v1Hits.Add(1); _, _ = w.Write(vid1) })
	mux.HandleFunc("/live/v2.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(vid2) })
	mux.HandleFunc("/live/c0.vtt", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = io.WriteString(w, vtt0) })
	mux.HandleFunc("/live/c1.vtt", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = io.WriteString(w, vtt1) })
	mux.HandleFunc("/live/c2.vtt", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = io.WriteString(w, vtt2) })

	srv := httptest.NewServer(mux)
	defer srv.Close()

	clk := newFakeLiveClock(time.Date(2026, 12, 25, 15, 0, 0, 0, time.UTC))
	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, clk))
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000308", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/live/master.m3u8"})
	opts := defaultTestEffectiveOptions()
	opts.Continue = true

	// 第一阶段：录制前 2 个分片后暂停。
	cb1 := newTestCallbacks()
	sess1, err := eng.Start(context.Background(), tk, opts, cb1)
	if err != nil {
		t.Fatalf("Start phase 1: %v", err)
	}
	wantPhase1Video := int64(len(vid0) + len(vid1))
	wantPhase1Sub := int64(len("WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nPart A\n\n00:00:02.000 --> 00:00:04.000\nPart B\n\n"))
	deadline := time.Now().Add(15 * time.Second)
	for {
		snap, metrics := sess1.Snapshot()
		if len(metrics.FileCompletedLengths) == 2 &&
			metrics.FileCompletedLengths[0] == wantPhase1Video &&
			metrics.FileCompletedLengths[1] == wantPhase1Sub {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for phase 1 commit, got snap=%+v metrics=%+v", snap, metrics)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := sess1.Pause(context.Background()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if _, pausedMetrics := sess1.Snapshot(); pausedMetrics.DownloadSpeed != 0 || pausedMetrics.Connections != 0 ||
		len(pausedMetrics.FileCompletedLengths) != 2 ||
		pausedMetrics.FileCompletedLengths[0] != wantPhase1Video ||
		pausedMetrics.FileCompletedLengths[1] != wantPhase1Sub {
		t.Fatalf("paused live Snapshot metrics = %+v, want speeds/conns=0 and FileCompletedLengths=[%d %d]",
			pausedMetrics, wantPhase1Video, wantPhase1Sub)
	}

	// 第二阶段：切换服务端推进到 v2+ENDLIST，使用 Continue=true 恢复续录。
	phase.Store(2)
	tkResumed := tk.Clone()
	tkResumed.Files = cb1.resolvedMeta().Files
	cb2 := newTestCallbacks()
	if _, err := eng.Start(context.Background(), &tkResumed, opts, cb2); err != nil {
		t.Fatalf("Start phase 2: %v", err)
	}
	cb2.waitDone(t, 10*time.Second)

	if v0Hits.Load() != 1 || v1Hits.Load() != 1 {
		t.Fatalf("resumed live session re-fetched old segments: v0=%d v1=%d, want 1/1", v0Hits.Load(), v1Hits.Load())
	}
	assertSHA256Equal(t, readScopedFile(t, fs, dir, mustRootedDest(t, fs.LocalPathFlavor(), "master/video.ts.part")), wantVideo)
	if gotSub := string(readScopedFile(t, fs, dir, mustRootedDest(t, fs.LocalPathFlavor(), "master/sub-en.vtt.part"))); gotSub != wantSub {
		t.Fatalf("resumed live subtitle mismatch:\n--- got ---\n%s\n--- want ---\n%s", gotSub, wantSub)
	}
	assertStagingRemoved(t, fs, dir, tk.ID.String())
}

func TestHLS_LiveFromStartDiscontinuityAES128MapSwitchAndCancelCleanup(t *testing.T) {
	defer goleak.VerifyNone(t)

	key := []byte("abcdef0123456789")
	ivMap := [16]byte{0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80, 0x90, 0xa0, 0xb0, 0xc0, 0xd0, 0xe0, 0xf0, 0x01}
	mapA := deterministicBytes(3501, 128)
	mapB := deterministicBytes(3502, 160)
	encMapB := encryptAES128CBC(t, mapB, key, ivMap)
	plainSegs := [][]byte{
		deterministicBytes(3510, 400),
		deterministicBytes(3511, 410),
		deterministicBytes(3512, 420),
		deterministicBytes(3513, 430),
		deterministicBytes(3514, 440),
	}
	encSeg4 := encryptAES128CBC(t, plainSegs[4], key, sequenceIV(4))
	wantAll := concatBytes(mapA, plainSegs[0], plainSegs[1], plainSegs[2], plainSegs[3], mapB, plainSegs[4])

	var poll atomic.Int32
	mux := nethttp.NewServeMux()
	mux.HandleFunc("/disc/live.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		if poll.Add(1) == 1 {
			// 初始 4 个分片（>3），验证 LiveFromStart=true 从第 0 片起录。
			_, _ = io.WriteString(w, strings.Join([]string{
				"#EXTM3U",
				"#EXT-X-VERSION:7",
				"#EXT-X-PLAYLIST-TYPE:EVENT",
				"#EXT-X-TARGETDURATION:2",
				"#EXT-X-MEDIA-SEQUENCE:0",
				"#EXT-X-DISCONTINUITY-SEQUENCE:1",
				`#EXT-X-MAP:URI="mapA.mp4"`,
				"#EXTINF:2.0,",
				"s0.m4s",
				"#EXTINF:2.0,",
				"s1.m4s",
				"#EXTINF:2.0,",
				"s2.m4s",
				"#EXTINF:2.0,",
				"s3.m4s",
			}, "\n"))
			return
		}
		_, _ = io.WriteString(w, strings.Join([]string{
			"#EXTM3U",
			"#EXT-X-VERSION:7",
			"#EXT-X-PLAYLIST-TYPE:EVENT",
			"#EXT-X-TARGETDURATION:2",
			"#EXT-X-MEDIA-SEQUENCE:0",
			"#EXT-X-DISCONTINUITY-SEQUENCE:1",
			`#EXT-X-MAP:URI="mapA.mp4"`,
			"#EXTINF:2.0,",
			"s0.m4s",
			"#EXTINF:2.0,",
			"s1.m4s",
			"#EXTINF:2.0,",
			"s2.m4s",
			"#EXTINF:2.0,",
			"s3.m4s",
			"#EXT-X-DISCONTINUITY",
			fmt.Sprintf(`#EXT-X-KEY:METHOD=AES-128,URI="k.bin",IV=0x%x`, ivMap),
			`#EXT-X-MAP:URI="mapB.mp4"`,
			`#EXT-X-KEY:METHOD=AES-128,URI="k.bin"`,
			"#EXTINF:2.0,",
			"s4.m4s",
			"#EXT-X-ENDLIST",
		}, "\n"))
	})
	mux.HandleFunc("/disc/mapA.mp4", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(mapA) })
	mux.HandleFunc("/disc/mapB.mp4", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(encMapB) })
	mux.HandleFunc("/disc/k.bin", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(key) })
	for i := range 4 {
		idx := i
		mux.HandleFunc(fmt.Sprintf("/disc/s%d.m4s", idx), func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(plainSegs[idx]) })
	}
	mux.HandleFunc("/disc/s4.m4s", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(encSeg4) })

	// 额外测试零字节停更超时与 Cancel 清理。
	mux.HandleFunc("/empty-stall.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\nempty.ts\n")
	})
	mux.HandleFunc("/empty.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { w.WriteHeader(nethttp.StatusOK) })

	srv := httptest.NewServer(mux)
	defer srv.Close()

	clk := newFakeLiveClock(time.Date(2026, 12, 25, 16, 0, 0, 0, time.UTC))
	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	cfg := DefaultConfig(fs, fetcher, clk)
	cfg.StreamingPolicy.LiveFromStart = true
	cfg.StreamingPolicy.LiveStallTimeout = 3 * time.Second
	eng := mustNewEngine(t, cfg)
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000309", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/disc/live.m3u8"})
	cb := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb); err != nil {
		t.Fatalf("Start: %v", err)
	}
	advanceUntilDone(t, clk, cb, 500*time.Millisecond)

	partDest := mustRootedDest(t, fs.LocalPathFlavor(), "live.mp4.part")
	assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), wantAll)
	assertStagingRemoved(t, fs, dir, tk.ID.String())

	// 验证已录 0 字节停更超时返回 ErrLiveStallTimeout。
	stallDir := mustLocalDir(t, t.TempDir())
	stallTask := makeHLSTask(t, "0000000000000310", stallDir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/empty-stall.m3u8"})
	stallCB := newTestCallbacks()
	if _, err := eng.Start(context.Background(), stallTask, defaultTestEffectiveOptions(), stallCB); err != nil {
		t.Fatalf("Start empty stall: %v", err)
	}
	gotErr := advanceUntilError(t, clk, stallCB, 500*time.Millisecond)
	if !errors.Is(gotErr, ErrLiveStallTimeout) {
		t.Fatalf("empty stall err = %v, want ErrLiveStallTimeout", gotErr)
	}

	// 验证直播 Cancel 彻底清理 staging 目录（含 live-t0.state）。
	cancelDir := mustLocalDir(t, t.TempDir())
	cancelTask := makeHLSTask(t, "0000000000000311", cancelDir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/empty-stall.m3u8"})
	cancelCB := newTestCallbacks()
	cancelSess, err := eng.Start(context.Background(), cancelTask, defaultTestEffectiveOptions(), cancelCB)
	if err != nil {
		t.Fatalf("Start cancel live: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		cancelCB.mu.Lock()
		ready := cancelCB.hasMeta
		cancelCB.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := cancelSess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel live: %v", err)
	}
	assertStagingRemoved(t, fs, cancelDir, cancelTask.ID.String())
}

func TestHLS_LiveDiscontinuityRolloutWithoutDiscSequenceContinues(t *testing.T) {
	defer goleak.VerifyNone(t)

	s10 := deterministicBytes(3610, 512)
	s11 := deterministicBytes(3611, 512)
	s12 := deterministicBytes(3612, 512)
	s13 := deterministicBytes(3613, 512)
	s14 := deterministicBytes(3614, 512)
	sReset0 := deterministicBytes(3620, 512)
	want := concatBytes(s10, s11, s12, s13, s14, sReset0)

	var poll atomic.Int32
	mux := nethttp.NewServeMux()
	mux.HandleFunc("/rollout/live.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		switch poll.Add(1) {
		case 1:
			// 无 #EXT-X-DISCONTINUITY-SEQUENCE：s12 带 #EXT-X-DISCONTINUITY -> {disc=1, seq=12}。
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:10\n"+
				"#EXTINF:1.0,\ns10.ts\n#EXTINF:1.0,\ns11.ts\n#EXT-X-DISCONTINUITY\n#EXTINF:1.0,\ns12.ts\n")
		case 2:
			// #EXT-X-DISCONTINUITY 滚出滑动窗口，s13 解析为 {disc=0, seq=13}，仍必须判定为新分片。
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:12\n"+
				"#EXTINF:1.0,\ns12.ts\n#EXTINF:1.0,\ns13.ts\n")
		case 3:
			// 继续推进 s14（{disc=0, seq=14}），且 lastDisc 保持 1 不回退。
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:13\n"+
				"#EXTINF:1.0,\ns13.ts\n#EXTINF:1.0,\ns14.ts\n")
		default:
			// 服务端显式递增 #EXT-X-DISCONTINUITY-SEQUENCE:2 并重置 MediaSequence=0，仍必须录得 sReset0。
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-DISCONTINUITY-SEQUENCE:2\n"+
				"#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\nreset0.ts\n#EXT-X-ENDLIST\n")
		}
	})
	mux.HandleFunc("/rollout/s10.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(s10) })
	mux.HandleFunc("/rollout/s11.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(s11) })
	mux.HandleFunc("/rollout/s12.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(s12) })
	mux.HandleFunc("/rollout/s13.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(s13) })
	mux.HandleFunc("/rollout/s14.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(s14) })
	mux.HandleFunc("/rollout/reset0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(sReset0) })

	srv := httptest.NewServer(mux)
	defer srv.Close()

	clk := newFakeLiveClock(time.Date(2026, 12, 25, 17, 0, 0, 0, time.UTC))
	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, clk))
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000313", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/rollout/live.m3u8"})
	cb := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb); err != nil {
		t.Fatalf("Start: %v", err)
	}
	advanceUntilDone(t, clk, cb, 500*time.Millisecond)

	partDest := mustRootedDest(t, fs.LocalPathFlavor(), "live.ts.part")
	assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), want)
}

func TestHLS_LiveZeroBytes404AndInFlightZeroByteStallRejectEmptyDelivery(t *testing.T) {
	defer goleak.VerifyNone(t)

	// 场景 A：首分片 0 字节后轮询遭遇 404，必须 fail-closed 报错而非交付 0 字节空文件。
	t.Run("ZeroBytesThen404Fails", func(t *testing.T) {
		var hits atomic.Int32
		mux := nethttp.NewServeMux()
		mux.HandleFunc("/zero404.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
			if hits.Add(1) == 1 {
				_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\nempty.ts\n")
				return
			}
			w.WriteHeader(nethttp.StatusNotFound)
		})
		mux.HandleFunc("/empty.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { w.WriteHeader(nethttp.StatusOK) })

		srv := httptest.NewServer(mux)
		defer srv.Close()

		clk := newFakeLiveClock(time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC))
		fs := osfs.NewScopedFS()
		fetcher := newLoopbackRangeFetcher(srv)
		defer fetcher.Close()

		eng := mustNewEngine(t, DefaultConfig(fs, fetcher, clk))
		defer func() { _ = eng.Close() }()

		dir := mustLocalDir(t, t.TempDir())
		tk := makeHLSTask(t, "0000000000000314", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/zero404.m3u8"})
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb); err != nil {
			t.Fatal(err)
		}
		errVal := advanceUntilError(t, clk, cb, 500*time.Millisecond)
		if !errors.Is(errVal, ports.ErrFatalRemote) {
			t.Fatalf("zero-byte 404 err = %v, want ports.ErrFatalRemote", errVal)
		}
	})

	// 场景 B：唯一在途分片阻塞期间触发停更超时，随后在途分片返回 0 字节，必须报错 ErrLiveStallTimeout。
	t.Run("InFlightZeroByteStallFails", func(t *testing.T) {
		inFlightStarted := make(chan struct{})
		releaseInFlight := make(chan struct{})
		var startOnce sync.Once
		var pollHits atomic.Int32

		mux := nethttp.NewServeMux()
		mux.HandleFunc("/inflight.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
			pollHits.Add(1)
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1.0,\nslow0.ts\n")
		})
		mux.HandleFunc("/slow0.ts", func(w nethttp.ResponseWriter, r *nethttp.Request) {
			startOnce.Do(func() { close(inFlightStarted) })
			select {
			case <-releaseInFlight:
				w.WriteHeader(nethttp.StatusOK)
			case <-r.Context().Done():
			}
		})

		srv := httptest.NewServer(mux)
		defer srv.Close()

		clk := newFakeLiveClock(time.Date(2026, 12, 25, 19, 0, 0, 0, time.UTC))
		fs := osfs.NewScopedFS()
		fetcher := newLoopbackRangeFetcher(srv)
		defer fetcher.Close()

		cfg := DefaultConfig(fs, fetcher, clk)
		cfg.StreamingPolicy.LiveStallTimeout = 2 * time.Second
		eng := mustNewEngine(t, cfg)
		defer func() { _ = eng.Close() }()

		dir := mustLocalDir(t, t.TempDir())
		tk := makeHLSTask(t, "0000000000000315", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/inflight.m3u8"})
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb); err != nil {
			t.Fatal(err)
		}
		<-inFlightStarted
		// 推进时钟触发停更超时进入 draining（此时 slow0.ts 仍在途）。
		clk.Advance(3 * time.Second)
		deadline := time.Now().Add(15 * time.Second)
		for pollHits.Load() < 2 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		// 放行在途分片并让其返回 0 字节，验证排空后 fail-closed 报错 ErrLiveStallTimeout。
		close(releaseInFlight)
		_, errVal := cb.waitError(t, 10*time.Second)
		if !errors.Is(errVal, ErrLiveStallTimeout) {
			t.Fatalf("in-flight zero-byte stall err = %v, want ErrLiveStallTimeout", errVal)
		}
	})
}

const (
	liveFakeClockWallTimeout = 20 * time.Second
	liveFakeClockTickWait    = 15 * time.Millisecond
)

func advanceUntilError(
	t *testing.T,
	clk *fakeLiveClock,
	cb *testCallbacks,
	step time.Duration,
) error {
	t.Helper()
	deadline := time.NewTimer(liveFakeClockWallTimeout)
	defer deadline.Stop()
	tick := time.NewTimer(0)
	defer tick.Stop()
	if !tick.Stop() {
		select {
		case <-tick.C:
		default:
		}
	}

	for {
		select {
		case <-cb.errCh:
			cb.mu.Lock()
			defer cb.mu.Unlock()
			return cb.errVal
		case <-cb.doneCh:
			t.Fatal("unexpected OnCompleted while waiting for OnError")
		case <-deadline.C:
			t.Fatalf("timed out after %s advancing fake clock waiting for OnError", liveFakeClockWallTimeout)
		default:
		}

		if clk.readyToAdvance() {
			clk.Advance(step)
			tick.Reset(liveFakeClockTickWait)
			select {
			case <-cb.errCh:
				cb.mu.Lock()
				defer cb.mu.Unlock()
				return cb.errVal
			case <-cb.doneCh:
				t.Fatal("unexpected OnCompleted while waiting for OnError")
			case <-deadline.C:
				t.Fatalf("timed out after %s advancing fake clock waiting for OnError", liveFakeClockWallTimeout)
			case <-tick.C:
			}
			continue
		}

		tick.Reset(liveFakeClockTickWait)
		select {
		case <-cb.errCh:
			cb.mu.Lock()
			defer cb.mu.Unlock()
			return cb.errVal
		case <-cb.doneCh:
			t.Fatal("unexpected OnCompleted while waiting for OnError")
		case <-deadline.C:
			t.Fatalf("timed out after %s advancing fake clock waiting for OnError", liveFakeClockWallTimeout)
		case <-clk.timerArmedCh():
			if !tick.Stop() {
				select {
				case <-tick.C:
				default:
				}
			}
		case <-tick.C:
		}
	}
}

func advanceUntilDone(
	t *testing.T,
	clk *fakeLiveClock,
	cb *testCallbacks,
	step time.Duration,
) {
	t.Helper()
	deadline := time.NewTimer(liveFakeClockWallTimeout)
	defer deadline.Stop()
	tick := time.NewTimer(0)
	defer tick.Stop()
	if !tick.Stop() {
		select {
		case <-tick.C:
		default:
		}
	}

	failOnErr := func() {
		cb.mu.Lock()
		errVal := cb.errVal
		cb.mu.Unlock()
		t.Fatalf("unexpected OnError while waiting for live completion: %v", errVal)
	}

	for {
		select {
		case <-cb.doneCh:
			return
		case <-cb.errCh:
			failOnErr()
		case <-deadline.C:
			t.Fatalf("timed out after %s advancing fake clock waiting for live completion", liveFakeClockWallTimeout)
		default:
		}

		if clk.readyToAdvance() {
			clk.Advance(step)
			tick.Reset(liveFakeClockTickWait)
			select {
			case <-cb.doneCh:
				return
			case <-cb.errCh:
				failOnErr()
			case <-deadline.C:
				t.Fatalf("timed out after %s advancing fake clock waiting for live completion", liveFakeClockWallTimeout)
			case <-tick.C:
			}
			continue
		}

		tick.Reset(liveFakeClockTickWait)
		select {
		case <-cb.doneCh:
			return
		case <-cb.errCh:
			failOnErr()
		case <-deadline.C:
			t.Fatalf("timed out after %s advancing fake clock waiting for live completion", liveFakeClockWallTimeout)
		case <-clk.timerArmedCh():
			if !tick.Stop() {
				select {
				case <-tick.C:
				default:
				}
			}
		case <-tick.C:
		}
	}
}
