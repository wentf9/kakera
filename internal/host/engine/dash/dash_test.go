package dash

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	nethttp "net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type loopbackRangeFetcher struct {
	client *nethttp.Client
}

func newLoopbackRangeFetcher(srv *httptest.Server) *loopbackRangeFetcher {
	client := srv.Client()
	if tr, ok := client.Transport.(*nethttp.Transport); ok {
		trCopy := tr.Clone()
		trCopy.DisableKeepAlives = true
		client.Transport = trCopy
	}
	return &loopbackRangeFetcher{client: client}
}

func (f *loopbackRangeFetcher) Close() {
	if f != nil && f.client != nil {
		f.client.CloseIdleConnections()
	}
}

func (*loopbackRangeFetcher) Probe(context.Context, []string, ports.FetchOptions) (ports.ResourceMeta, error) {
	return ports.ResourceMeta{}, ports.ErrUnsupportedRange
}

func (f *loopbackRangeFetcher) FetchRange(
	ctx context.Context,
	rawURI string,
	start, end int64,
	opts ports.FetchOptions,
) (io.ReadCloser, error) {
	if start < 0 || (end >= 0 && end <= start) {
		return nil, fmt.Errorf("%w: invalid half-open range [%d, %d)", ports.ErrInvalidArgument, start, end)
	}
	req, err := nethttp.NewRequestWithContext(ctx, nethttp.MethodGet, rawURI, nil)
	if err != nil {
		return nil, err
	}
	for k, vals := range opts.Headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	if opts.UserAgent != "" {
		req.Header.Set("User-Agent", opts.UserAgent)
	}
	if end > start {
		// 严格遵守 ports.RangeFetcher 半开区间契约 [start, end) -> HTTP 闭区间 bytes=start-(end-1)。
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end-1))
	} else if start > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ports.ErrTransientRemote, err)
	}
	if resp.StatusCode == nethttp.StatusOK || resp.StatusCode == nethttp.StatusPartialContent {
		return resp.Body, nil
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 500 || resp.StatusCode == nethttp.StatusTooManyRequests {
		return nil, &ports.RemoteError{HTTPStatus: resp.StatusCode, Cause: ports.ErrTransientRemote}
	}
	return nil, &ports.RemoteError{HTTPStatus: resp.StatusCode, Cause: ports.ErrFatalRemote}
}

type testCallbacks struct {
	mu       sync.Mutex
	metas    []ports.ResolvedMetadata
	progress []task.TaskProgress
	metrics  []task.TaskLiveMetrics
	hints    []task.TaskStateKind
	errKind  task.ErrorKind
	errVal   error

	doneCh   chan struct{}
	errCh    chan struct{}
	doneOnce sync.Once
	errOnce  sync.Once
}

func newTestCallbacks() *testCallbacks {
	return &testCallbacks{
		doneCh: make(chan struct{}),
		errCh:  make(chan struct{}),
	}
}

func (c *testCallbacks) OnMetadataResolved(ctx context.Context, meta ports.ResolvedMetadata) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.metas = append(c.metas, meta.Clone())
	c.mu.Unlock()
	return nil
}

func (c *testCallbacks) OnProgress(snap task.TaskProgress, metrics task.TaskLiveMetrics) {
	c.mu.Lock()
	c.progress = append(c.progress, snap.Clone())
	c.metrics = append(c.metrics, metrics.Clone())
	c.mu.Unlock()
}

func (c *testCallbacks) OnStateHint(state task.TaskStateKind) {
	c.mu.Lock()
	c.hints = append(c.hints, state)
	c.mu.Unlock()
}

func (c *testCallbacks) OnCompleted() {
	c.doneOnce.Do(func() { close(c.doneCh) })
}

func (c *testCallbacks) OnError(kind task.ErrorKind, err error) {
	c.mu.Lock()
	c.errKind = kind
	c.errVal = err
	c.mu.Unlock()
	c.errOnce.Do(func() { close(c.errCh) })
}

func (c *testCallbacks) waitDone(t *testing.T, timeout time.Duration) {
	t.Helper()
	select {
	case <-c.doneCh:
	case <-c.errCh:
		c.mu.Lock()
		defer c.mu.Unlock()
		t.Fatalf("unexpected OnError(kind=%v, err=%v)", c.errKind, c.errVal)
	case <-time.After(timeout):
		t.Fatal("timed out waiting for OnCompleted")
	}
}

func (c *testCallbacks) waitError(t *testing.T, timeout time.Duration) (task.ErrorKind, error) {
	t.Helper()
	select {
	case <-c.errCh:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.errKind, c.errVal
	case <-c.doneCh:
		t.Fatal("unexpected OnCompleted, expected OnError")
		return task.ErrorNone, nil
	case <-time.After(timeout):
		t.Fatal("timed out waiting for OnError")
		return task.ErrorNone, nil
	}
}

func (c *testCallbacks) lastMeta() ports.ResolvedMetadata {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.metas) == 0 {
		return ports.ResolvedMetadata{}
	}
	return c.metas[len(c.metas)-1].Clone()
}

func deterministicBytes(seed byte, n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte((int(seed)*31 + i*17) & 0xff)
	}
	return out
}

func mustLocalDir(t *testing.T, raw string) pathalg.LocalDir {
	t.Helper()
	d, err := pathalg.ParseLocalDirFor(raw, osfs.NewScopedFS().LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalDirFor(%q): %v", raw, err)
	}
	return d
}

func makeDASHTask(t *testing.T, idHex string, targetDir pathalg.LocalDir, uris []string) *task.Task {
	t.Helper()
	id, err := task.ParseTaskID(idHex)
	if err != nil {
		t.Fatalf("ParseTaskID(%q): %v", idHex, err)
	}
	return &task.Task{
		ID:        id,
		Protocol:  task.ProtocolDASH,
		State:     task.StateResolving,
		URIs:      slices.Clone(uris),
		TargetDir: targetDir,
	}
}

func defaultTestEffectiveOptions() option.EffectiveTaskOptions {
	eff, err := option.Resolve(
		option.TaskOptions{},
		option.CategoryOptions{},
		option.DomainOptions{},
		option.DefaultGlobalOptions(),
	)
	if err != nil {
		panic(err)
	}
	eff.MaxTries = 2
	eff.RetryWait = algebraic.FromStdDuration(10 * time.Millisecond)
	return eff
}

func readScopedPart(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, relPath string) []byte {
	t.Helper()
	dest, err := pathalg.ParseLocalRootedDestFor(relPath, fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", relPath, err)
	}
	var out []byte
	if err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		var rErr error
		out, rErr = root.ReadFile(dest)
		return rErr
	}); err != nil {
		t.Fatalf("ReadFile(%s): %v", relPath, err)
	}
	return out
}

func serveBytesWithRange(w nethttp.ResponseWriter, r *nethttp.Request, data []byte) {
	rng := r.Header.Get("Range")
	if !strings.HasPrefix(rng, "bytes=") {
		_, _ = w.Write(data)
		return
	}
	loStr, hiStr, ok := strings.Cut(strings.TrimPrefix(rng, "bytes="), "-")
	if !ok {
		w.WriteHeader(nethttp.StatusRequestedRangeNotSatisfiable)
		return
	}
	lo, err1 := strconv.Atoi(loStr)
	hi, err2 := strconv.Atoi(hiStr)
	if err1 != nil || err2 != nil || lo < 0 || hi < lo || hi >= len(data) {
		w.WriteHeader(nethttp.StatusRequestedRangeNotSatisfiable)
		return
	}
	w.WriteHeader(nethttp.StatusPartialContent)
	_, _ = w.Write(data[lo : hi+1])
}

func TestDASH_FailClosedZeroValuesAndToggle(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroEng Engine
	if zeroEng.IsValid() || zeroEng.IsEnabled() || zeroEng.Protocol() != task.ProtocolInvalid || zeroEng.CanHandle("https://a.example/x.mpd") {
		t.Fatal("zero Engine must be fail-closed")
	}
	if err := zeroEng.SetGlobalDownloadLimiter(nil); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("zero SetGlobalDownloadLimiter = %v, want ErrEngineClosed", err)
	}
	if err := zeroEng.SetStreamingPolicy(DefaultStreamingPolicy()); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("zero SetStreamingPolicy = %v, want ErrEngineClosed", err)
	}

	var zeroSess Session
	if zeroSess.IsValid() {
		t.Fatal("zero Session must be invalid")
	}
	if err := zeroSess.Pause(context.Background()); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("zero Pause = %v, want ErrInvalidSession", err)
	}

	fs := osfs.NewScopedFS()
	srv := httptest.NewServer(nethttp.NotFoundHandler())
	defer srv.Close()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng, err := NewEngine(DefaultConfig(fs, fetcher, sys.NewRealClock()))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	if !eng.IsEnabled() || !eng.CanHandle("https://cdn.example/vod/movie.MPD?sig=1#top") || !eng.CanHandle("dash+https://cdn.example/stream") {
		t.Fatal("enabled DASH engine should accept .mpd and dash+https:// URIs")
	}
	if eng.CanHandle("https://cdn.example/vod/movie.mp4?ref=a.mpd") || eng.CanHandle("dash://cdn.example/stream") {
		t.Fatal("DASH engine must reject non-.mpd query match and invalid dash:// scheme")
	}

	eng.SetEnabled(false)
	if eng.IsEnabled() || eng.Protocol() != task.ProtocolDASH || eng.CanHandle("https://cdn.example/vod/movie.mpd") {
		t.Fatal("disabled DASH engine must report IsEnabled=false, CanHandle=false, Protocol=ProtocolDASH")
	}
	dir := mustLocalDir(t, t.TempDir())
	tk := makeDASHTask(t, "0000000000000201", dir, []string{"https://cdn.example/vod/movie.mpd"})
	if _, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), newTestCallbacks()); !errors.Is(err, ErrEngineDisabled) {
		t.Fatalf("disabled Start err = %v, want ErrEngineDisabled", err)
	}
}

func TestDASH_SegmentTemplateListAndBaseEndToEnd(t *testing.T) {
	defer goleak.VerifyNone(t)

	initV := deterministicBytes(1, 256)
	seg1 := deterministicBytes(2, 512)
	seg2 := deterministicBytes(3, 512)
	listFull := append(append(deterministicBytes(4, 128), deterministicBytes(5, 256)...), deterministicBytes(6, 256)...)
	baseFull := deterministicBytes(7, 1024)

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/tmpl.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static" mediaPresentationDuration="PT4S">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <SegmentTemplate initialization="init-$RepresentationID$.mp4" media="seg-$RepresentationID$-$Number%02d$.m4s" timescale="1" duration="2" startNumber="1"/>
      <Representation id="v1" bandwidth="2000000"/>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/init-v1.mp4", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(initV) })
	mux.HandleFunc("/seg-v1-01.m4s", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg1) })
	mux.HandleFunc("/seg-v1-02.m4s", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg2) })

	mux.HandleFunc("/list.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v1" bandwidth="2000000">
        <BaseURL>all.mp4</BaseURL>
        <SegmentList>
          <Initialization range="0-127"/>
          <SegmentURL mediaRange="128-383"/>
          <SegmentURL mediaRange="384-639"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/all.mp4", func(w nethttp.ResponseWriter, r *nethttp.Request) { serveBytesWithRange(w, r, listFull) })

	// 单字节范围回归（验证闭区间 "0-0"/"1-1" 正确转为 FetchRange 半开区间 [0,1)/[1,2)）。
	tinyPayload := []byte("ABCDE")
	var tinyRangesMu sync.Mutex
	var tinyRanges []string
	mux.HandleFunc("/tiny.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static"><Period><AdaptationSet contentType="video" mimeType="video/mp4">`+
			`<Representation id="v1" bandwidth="1000"><BaseURL>tiny.mp4</BaseURL><SegmentList>`+
			`<Initialization range="0-0"/><SegmentURL mediaRange="1-1"/><SegmentURL mediaRange="2-4"/>`+
			`</SegmentList></Representation></AdaptationSet></Period></MPD>`)
	})
	mux.HandleFunc("/tiny.mp4", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		tinyRangesMu.Lock()
		tinyRanges = append(tinyRanges, r.Header.Get("Range"))
		tinyRangesMu.Unlock()
		serveBytesWithRange(w, r, tinyPayload)
	})

	mux.HandleFunc("/base.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v1" bandwidth="2000000">
        <BaseURL>single.mp4</BaseURL>
        <SegmentBase indexRange="100-199"><Initialization range="0-99"/></SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/single.mp4", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(baseFull) })

	srv := httptest.NewServer(mux)
	defer srv.Close()
	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()
	eng, err := NewEngine(DefaultConfig(fs, fetcher, sys.NewRealClock()))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	wantTmpl := append(append(slices.Clone(initV), seg1...), seg2...)
	for _, tc := range []struct {
		name     string
		gid      string
		uri      string
		wantFile string
		wantBody []byte
	}{
		{"template", "0000000000000211", srv.URL + "/tmpl.mpd", "tmpl.mp4.part", wantTmpl},
		{"list", "0000000000000212", srv.URL + "/list.mpd", "list.mp4.part", listFull},
		{"single_byte_range", "0000000000000214", srv.URL + "/tiny.mpd", "tiny.mp4.part", tinyPayload},
		{"base", "0000000000000213", "dash+" + srv.URL + "/base.mpd", "base.mp4.part", baseFull},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := mustLocalDir(t, t.TempDir())
			tk := makeDASHTask(t, tc.gid, dir, []string{tc.uri})
			cb := newTestCallbacks()
			if _, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb); err != nil {
				t.Fatalf("Start: %v", err)
			}
			cb.waitDone(t, 10*time.Second)
			got := readScopedPart(t, fs, dir, tc.wantFile)
			if !bytes.Equal(got, tc.wantBody) {
				t.Fatalf("%s content len=%d, want %d", tc.name, len(got), len(tc.wantBody))
			}
		})
	}

	tinyRangesMu.Lock()
	slices.Sort(tinyRanges)
	gotTinyRanges := slices.Clone(tinyRanges)
	tinyRangesMu.Unlock()
	wantTinyRanges := []string{"bytes=0-0", "bytes=1-1", "bytes=2-4"}
	if !slices.Equal(gotTinyRanges, wantTinyRanges) {
		t.Fatalf("single-byte Range headers = %v, want %v", gotTinyRanges, wantTinyRanges)
	}
}

func TestDASH_MultiTrackSelectFileWebVTTAndChecksumGuard(t *testing.T) {
	defer goleak.VerifyNone(t)

	videoBytes := deterministicBytes(10, 400)
	audioEN := deterministicBytes(11, 200)
	audioZH := deterministicBytes(12, 220)
	subSeg1 := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nLine 1\n\n00:00:02.000 --> 00:00:03.000\nDup\n")
	subSeg2 := []byte("WEBVTT\n\n00:00:02.000 --> 00:00:03.000\nDup\n\n00:00:03.000 --> 00:00:04.000\nLine 2\n")

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/movie.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static" mediaPresentationDuration="PT4S">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v" bandwidth="2000000"><BaseURL>v.mp4</BaseURL></Representation>
    </AdaptationSet>
    <AdaptationSet contentType="audio" mimeType="audio/mp4" lang="en">
      <Role value="main"/>
      <Representation id="ae" bandwidth="128000"><BaseURL>a-en.m4a</BaseURL></Representation>
    </AdaptationSet>
    <AdaptationSet contentType="audio" mimeType="audio/mp4" lang="zh-CN">
      <Representation id="az" bandwidth="192000"><BaseURL>a-zh.m4a</BaseURL></Representation>
    </AdaptationSet>
    <AdaptationSet contentType="text" mimeType="text/vtt" lang="zh-CN">
      <SegmentTemplate media="sub-$Number$.vtt" timescale="1" duration="2" startNumber="1"/>
      <Representation id="sz" bandwidth="1000"/>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/v.mp4", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(videoBytes) })
	mux.HandleFunc("/a-en.m4a", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(audioEN) })
	mux.HandleFunc("/a-zh.m4a", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(audioZH) })
	mux.HandleFunc("/sub-1.vtt", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(subSeg1) })
	mux.HandleFunc("/sub-2.vtt", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(subSeg2) })

	srv := httptest.NewServer(mux)
	defer srv.Close()
	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	cfg := DefaultConfig(fs, fetcher, sys.NewRealClock())
	cfg.StreamingPolicy = StreamingPolicy{TrackSelection: TrackSelectionAll}
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// 1. 多轨道下显式 Checksum 必须 fail-closed 拒绝。
	sum := sha256.Sum256(videoBytes)
	cs, _ := option.ParseChecksum("sha-256=" + hex.EncodeToString(sum[:]))
	badOpts := defaultTestEffectiveOptions()
	badOpts.Checksum = algebraic.Some(cs)
	dirBad := mustLocalDir(t, t.TempDir())
	cbBad := newTestCallbacks()
	if _, err := eng.Start(context.Background(), makeDASHTask(t, "0000000000000221", dirBad, []string{srv.URL + "/movie.mpd"}), badOpts, cbBad); err != nil {
		t.Fatalf("Start bad checksum: %v", err)
	}
	if _, err := cbBad.waitError(t, 10*time.Second); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("multi-track checksum err = %v, want ErrInvalidArgument", err)
	}

	// 2. 使用 select-file=0,2,3（视频 + zh-CN 音轨 + zh-CN WebVTT 字幕，跳过 en 音轨）。
	sel, _ := option.ParseFileSelection("0,2,3")
	opts := defaultTestEffectiveOptions()
	opts.SelectFile = algebraic.Some(sel)
	dir := mustLocalDir(t, t.TempDir())
	cb := newTestCallbacks()
	tkMulti := makeDASHTask(t, "0000000000000222", dir, []string{srv.URL + "/movie.mpd"})
	sessMulti, err := eng.Start(context.Background(), tkMulti, opts, cb)
	if err != nil {
		t.Fatalf("Start multi-track: %v", err)
	}
	cb.waitDone(t, 10*time.Second)

	finalMeta := cb.lastMeta()
	if len(finalMeta.Files) != 4 || !finalMeta.Files[0].Selected || finalMeta.Files[1].Selected || !finalMeta.Files[2].Selected || !finalMeta.Files[3].Selected {
		t.Fatalf("unexpected selected mask: %+v", finalMeta.Files)
	}
	finalSnap, finalMetrics := sessMulti.Snapshot()
	tkValidated := tkMulti.Clone()
	tkValidated.Files = finalMeta.Files
	tkValidated.Progress = finalSnap
	if err := tkValidated.Validate(); err != nil {
		t.Fatalf("multi-track Task.Validate() failed: %v (files=%+v)", err, finalMeta.Files)
	}
	if len(finalMetrics.FileCompletedLengths) != 4 || finalMetrics.FileCompletedLengths[0] != int64(len(videoBytes)) ||
		finalMetrics.FileCompletedLengths[1] != 0 || finalMetrics.FileCompletedLengths[2] != int64(len(audioZH)) {
		t.Fatalf("unexpected final FileCompletedLengths: %v", finalMetrics.FileCompletedLengths)
	}
	if !bytes.Equal(readScopedPart(t, fs, dir, "movie/video.mp4.part"), videoBytes) {
		t.Fatal("video.mp4.part mismatch")
	}
	if !bytes.Equal(readScopedPart(t, fs, dir, "movie/audio-zh-CN.m4a.part"), audioZH) {
		t.Fatal("audio-zh-CN.m4a.part mismatch")
	}
	vtt := string(readScopedPart(t, fs, dir, "movie/sub-zh-CN.vtt.part"))
	if strings.Count(vtt, "WEBVTT") != 1 || strings.Count(vtt, "Dup") != 1 || !strings.Contains(vtt, "Line 2") {
		t.Fatalf("merged WebVTT unexpected:\n%s", vtt)
	}
}

func TestDASH_CrossOriginCredentialStripPauseResumeAndCleanup(t *testing.T) {
	defer goleak.VerifyNone(t)

	var crossGotAuth atomic.Bool
	var seg1Hits atomic.Int32
	seg2Block := make(chan struct{})
	seg2Entered := make(chan struct{})
	var seg2Once sync.Once

	seg1Bytes := deterministicBytes(21, 512)
	seg2Bytes := deterministicBytes(22, 512)

	// 跨域 CDN 服务器：绝不能收到来自主站点的 Authorization 或 Cookie 头。
	cdnSrv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			crossGotAuth.Store(true)
		}
		switch r.URL.Path {
		case "/seg1.m4s":
			seg1Hits.Add(1)
			_, _ = w.Write(seg1Bytes)
		case "/seg2.m4s":
			seg2Once.Do(func() { close(seg2Entered) })
			select {
			case <-seg2Block:
				_, _ = w.Write(seg2Bytes)
			case <-r.Context().Done():
			}
		default:
			w.WriteHeader(nethttp.StatusNotFound)
		}
	}))
	defer cdnSrv.Close()

	originSrv := httptest.NewServer(nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.URL.Path != "/resume.mpd" {
			w.WriteHeader(nethttp.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `<MPD type="static">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v1" bandwidth="1000000">
        <SegmentList>
          <SegmentURL media="%s/seg1.m4s"/>
          <SegmentURL media="%s/seg2.m4s"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`, cdnSrv.URL, cdnSrv.URL)
	}))
	defer originSrv.Close()

	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(originSrv)
	defer fetcher.Close()
	eng, err := NewEngine(DefaultConfig(fs, fetcher, sys.NewRealClock()))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	opts := defaultTestEffectiveOptions()
	opts.Split = 1
	opts.MaxConnectionPerServer = 1
	opts.Header = []string{"Authorization: Bearer topsecret", "Cookie: sid=secretval"}

	// 第一次启动：下载完 seg1 后在 seg2 处暂停。
	tk1 := makeDASHTask(t, "0000000000000231", dir, []string{originSrv.URL + "/resume.mpd"})
	cb1 := newTestCallbacks()
	sess1, err := eng.Start(context.Background(), tk1, opts, cb1)
	if err != nil {
		t.Fatalf("Start 1: %v", err)
	}
	<-seg2Entered
	if err := sess1.Pause(context.Background()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	if seg1Hits.Load() != 1 {
		t.Fatalf("seg1Hits after pause = %d, want 1", seg1Hits.Load())
	}

	// 第二次续传（Continue=true）：seg1 应复用暂存不重下，仅下载 seg2 后完成合并。
	close(seg2Block)
	cb2 := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk1, opts, cb2); err != nil {
		t.Fatalf("Start 2: %v", err)
	}
	cb2.waitDone(t, 10*time.Second)
	if seg1Hits.Load() != 1 {
		t.Fatalf("seg1Hits after resume = %d, want 1 (must reuse staged file)", seg1Hits.Load())
	}
	if crossGotAuth.Load() {
		t.Fatal("cross-origin CDN received credential headers from origin manifest")
	}
	got := readScopedPart(t, fs, dir, "resume.mp4.part")
	want := append(slices.Clone(seg1Bytes), seg2Bytes...)
	if !bytes.Equal(got, want) {
		t.Fatal("resumed merged content mismatch")
	}

	// 验证 CleanupTaskArtifacts 彻底清理多轨道暂存与合并临时文件。
	cleanDir := mustLocalDir(t, t.TempDir())
	cleanGID := "0000000000000232"
	cleanTask := makeDASHTask(t, cleanGID, cleanDir, []string{originSrv.URL + "/resume.mpd"})
	dest0, _ := pathalg.ParseLocalRootedDestFor("pack/video.mp4", fs.LocalPathFlavor())
	dest1, _ := pathalg.ParseLocalRootedDestFor("pack/audio.m4a", fs.LocalPathFlavor())
	cleanTask.Files = []task.TaskFile{
		{Index: 0, RelPath: dest0, Selected: true},
		{Index: 1, RelPath: dest1, Selected: true},
	}
	seedStageAndMergeArtifacts(t, fs, cleanDir, cleanGID, dest0, dest1)
	if err := eng.CleanupTaskArtifacts(context.Background(), cleanTask); err != nil {
		t.Fatalf("CleanupTaskArtifacts: %v", err)
	}
	assertStageDirRemoved(t, fs, cleanDir, cleanGID)
}

func seedStageAndMergeArtifacts(
	t *testing.T,
	fs ports.ScopedRootFS,
	dir pathalg.LocalDir,
	gid string,
	dest0, dest1 pathalg.LocalRootedDest,
) {
	t.Helper()
	flavor := fs.LocalPathFlavor()
	stageDir, _ := stageDirDest(gid, flavor)
	idxDest, _ := stageIndexDest(gid, flavor)
	seg0, _ := stageTrackSegDest(gid, 0, 0, flavor)
	seg1, _ := stageTrackSegDest(gid, 1, 0, flavor)
	tmp0, _ := mergeTrackTempDest(dest0, gid, 0)
	tmp1, _ := mergeTrackTempDest(dest1, gid, 1)

	if err := ensureParentDirs(fs, dir, tmp0); err != nil {
		t.Fatalf("ensureParentDirs: %v", err)
	}
	if err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		if err := root.MkdirAll(stageDir, defaultDirPerm); err != nil {
			return err
		}
		if err := root.AtomicReplace(idxDest, []byte("tracks=2\nt0_maps=0\nt0_segs=1\nt1_maps=0\nt1_segs=1\n"), defaultFilePerm); err != nil {
			return err
		}
		if err := root.AtomicReplace(seg0, []byte("s0"), defaultFilePerm); err != nil {
			return err
		}
		if err := root.AtomicReplace(seg1, []byte("s1"), defaultFilePerm); err != nil {
			return err
		}
		if err := root.AtomicReplace(tmp0, []byte("t0"), defaultFilePerm); err != nil {
			return err
		}
		return root.AtomicReplace(tmp1, []byte("t1"), defaultFilePerm)
	}); err != nil {
		t.Fatalf("seed artifacts: %v", err)
	}
}

func assertStageDirRemoved(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, gid string) {
	t.Helper()
	stageDir, _ := stageDirDest(gid, fs.LocalPathFlavor())
	err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		_, lErr := root.Lstat(stageDir)
		return lErr
	})
	if !errors.Is(err, ports.ErrNotFound) {
		t.Fatalf("stage dir should be removed, got Lstat err=%v", err)
	}
}

func TestDASH_RetrySegmentLimitPolicyReloadAndHotSwap(t *testing.T) {
	defer goleak.VerifyNone(t)

	var attempts atomic.Int32
	vPayload := deterministicBytes(44, 512)
	aPayload := deterministicBytes(45, 256)
	bigPayload := deterministicBytes(46, 2048)

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/retry.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v1" bandwidth="1000"><BaseURL>flaky.mp4</BaseURL></Representation>
    </AdaptationSet>
    <AdaptationSet contentType="audio" mimeType="audio/mp4" lang="en">
      <Representation id="a1" bandwidth="128"><BaseURL>audio.m4a</BaseURL></Representation>
    </AdaptationSet>
  </Period>
</MPD>`)
	})
	mux.HandleFunc("/flaky.mp4", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(nethttp.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(vPayload)
	})
	mux.HandleFunc("/audio.m4a", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(aPayload) })
	mux.HandleFunc("/oversize.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static"><Period>`+
			`<AdaptationSet contentType="video" mimeType="video/mp4">`+
			`<Representation id="v1" bandwidth="1000"><BaseURL>big.mp4</BaseURL></Representation>`+
			`</AdaptationSet></Period></MPD>`)
	})
	mux.HandleFunc("/big.mp4", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(bigPayload) })

	srv := httptest.NewServer(mux)
	defer srv.Close()
	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	cfg := DefaultConfig(fs, fetcher, sys.NewRealClock())
	cfg.MaxSegmentBytes = 1024
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	// 热更新策略为 video_only：新会话仅下载视频单轨且 503 后重试成功。
	if err := eng.SetStreamingPolicy(StreamingPolicy{TrackSelection: TrackSelectionVideoOnly}); err != nil {
		t.Fatalf("SetStreamingPolicy: %v", err)
	}
	dir1 := mustLocalDir(t, t.TempDir())
	cb1 := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeDASHTask(t, "0000000000000241", dir1, []string{srv.URL + "/retry.mpd"}), defaultTestEffectiveOptions(), cb1)
	if err != nil {
		t.Fatalf("Start retry: %v", err)
	}
	cb1.waitDone(t, 10*time.Second)
	if attempts.Load() < 2 {
		t.Fatalf("expected retry on 503, got attempts=%d", attempts.Load())
	}
	if len(cb1.lastMeta().Files) != 1 || len(sess.Peers()) != 0 {
		t.Fatalf("video_only should yield 1 file and 0 peers: files=%d", len(cb1.lastMeta().Files))
	}
	if !bytes.Equal(readScopedPart(t, fs, dir1, "retry.mp4.part"), vPayload) {
		t.Fatal("retried video payload mismatch")
	}

	// 单分片超限返回 ErrSegmentTooLarge。
	dir2 := mustLocalDir(t, t.TempDir())
	cb2 := newTestCallbacks()
	if _, err := eng.Start(context.Background(), makeDASHTask(t, "0000000000000242", dir2, []string{srv.URL + "/oversize.mpd"}), defaultTestEffectiveOptions(), cb2); err != nil {
		t.Fatalf("Start oversize: %v", err)
	}
	if _, err := cb2.waitError(t, 10*time.Second); !errors.Is(err, ErrSegmentTooLarge) {
		t.Fatalf("oversize segment err = %v, want ErrSegmentTooLarge", err)
	}

	// 热替换 MPD URI 时保持已解析的目标文件名稳定不变，且轨道数变化时 fail-closed 返回 ErrSourceChanged。
	assertHotSwapPreservesTargetFile(t, fs, vPayload)
	assertHotSwapRejectsTrackCountChange(t, fs)
}

func assertHotSwapRejectsTrackCountChange(t *testing.T, fs ports.ScopedRootFS) {
	t.Helper()
	entered := make(chan struct{})
	var enterOnce sync.Once
	blockCh := make(chan struct{})
	defer close(blockCh)

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/one.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static"><Period><AdaptationSet contentType="video" mimeType="video/mp4">`+
			`<Representation id="v1" bandwidth="1000"><BaseURL>hold.mp4</BaseURL></Representation>`+
			`</AdaptationSet></Period></MPD>`)
	})
	mux.HandleFunc("/hold.mp4", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
		enterOnce.Do(func() { close(entered) })
		select {
		case <-blockCh:
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/two.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static"><Period>`+
			`<AdaptationSet contentType="video" mimeType="video/mp4"><Representation id="v1" bandwidth="1000"><BaseURL>v.mp4</BaseURL></Representation></AdaptationSet>`+
			`<AdaptationSet contentType="audio" mimeType="audio/mp4" lang="en"><Representation id="a1" bandwidth="128"><BaseURL>a.m4a</BaseURL></Representation></AdaptationSet>`+
			`</Period></MPD>`)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng, err := NewEngine(DefaultConfig(fs, fetcher, sys.NewRealClock()))
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), makeDASHTask(t, "0000000000000244", dir, []string{srv.URL + "/one.mpd"}), defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-entered
	if err := sess.UpdateOptions(ports.SessionUpdate{
		Options: defaultTestEffectiveOptions(),
		URIs:    algebraic.Some([]string{srv.URL + "/two.mpd"}),
	}); err != nil {
		t.Fatalf("UpdateOptions: %v", err)
	}
	if _, err := cb.waitError(t, 10*time.Second); !errors.Is(err, ports.ErrSourceChanged) {
		t.Fatalf("track count change on hot-swap err = %v, want ports.ErrSourceChanged", err)
	}
}

func assertHotSwapPreservesTargetFile(t *testing.T, fs ports.ScopedRootFS, payload []byte) {
	t.Helper()
	entered := make(chan struct{})
	var enterOnce sync.Once
	blockCh := make(chan struct{})
	defer close(blockCh)

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/old.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static"><Period><AdaptationSet contentType="video" mimeType="video/mp4">`+
			`<Representation id="v1" bandwidth="1000"><BaseURL>slow.mp4</BaseURL></Representation>`+
			`</AdaptationSet></Period></MPD>`)
	})
	mux.HandleFunc("/slow.mp4", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
		enterOnce.Do(func() { close(entered) })
		select {
		case <-blockCh:
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/new.mpd", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, `<MPD type="static"><Period><AdaptationSet contentType="video" mimeType="video/mp4">`+
			`<Representation id="v1" bandwidth="1000"><BaseURL>fast.mp4</BaseURL></Representation>`+
			`</AdaptationSet></Period></MPD>`)
	})
	mux.HandleFunc("/fast.mp4", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(payload) })

	srv := httptest.NewServer(mux)
	defer srv.Close()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	hsEng, err := NewEngine(DefaultConfig(fs, fetcher, sys.NewRealClock()))
	if err != nil {
		t.Fatalf("NewEngine hot-swap: %v", err)
	}
	defer func() { _ = hsEng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	cb := newTestCallbacks()
	sess, err := hsEng.Start(context.Background(), makeDASHTask(t, "0000000000000243", dir, []string{srv.URL + "/old.mpd"}), defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Start hot-swap: %v", err)
	}
	<-entered
	if err := sess.UpdateOptions(ports.SessionUpdate{
		Options: defaultTestEffectiveOptions(),
		URIs:    algebraic.Some([]string{srv.URL + "/new.mpd"}),
	}); err != nil {
		t.Fatalf("UpdateOptions hot-swap: %v", err)
	}
	cb.waitDone(t, 10*time.Second)
	if !bytes.Equal(readScopedPart(t, fs, dir, "old.mp4.part"), payload) {
		t.Fatal("hot-swap should deliver to original old.mp4.part")
	}
}

type flavorOverrideDASHFS struct {
	ports.ScopedRootFS
	flavor pathalg.LocalPathFlavor
}

func (f flavorOverrideDASHFS) LocalPathFlavor() pathalg.LocalPathFlavor { return f.flavor }

func TestDASH_PartSuffixValidationRejectsUnsafeSuffixes(t *testing.T) {
	defer goleak.VerifyNone(t)
	badSuffixes := []string{
		"1.part",
		"n.part",
		"tmp",
		".",
		"." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom),
	}
	baseFS := osfs.NewScopedFS()
	clk := sys.NewRealClock()
	opts := defaultTestEffectiveOptions()
	srv := httptest.NewServer(nethttp.NotFoundHandler())
	defer srv.Close()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		fs := flavorOverrideDASHFS{ScopedRootFS: baseFS, flavor: flavor}
		for _, suf := range badSuffixes {
			cfg := DefaultConfig(fs, fetcher, clk)
			cfg.PartSuffix = suf
			if _, err := NewEngine(cfg); !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, ports.ErrInvalidArgument) {
				t.Fatalf("NewEngine(%s, %q) err = %v, want ErrInvalidConfig+ErrInvalidArgument", flavor, suf, err)
			}
			if _, _, err := resolveSingleTargetAndPartDest(&task.Task{}, opts, []string{"https://example.com/co.mpd"}, ".mp4", suf, flavor); !errors.Is(err, pathalg.ErrInvalidSuffix) {
				t.Fatalf("resolveSingleTargetAndPartDest(%s, %q) err = %v, want ErrInvalidSuffix", flavor, suf, err)
			}
			tracks := []*resolvedTrack{{role: trackRoleAudio, lang: "en", ext: ".m4a"}}
			if _, err := assignMultiTrackDests(&task.Task{}, opts, []string{"https://example.com/m.mpd"}, tracks, suf, flavor); !errors.Is(err, ports.ErrInvalidArgument) {
				t.Fatalf("assignMultiTrackDests(%s, %q) err = %v, want ErrInvalidArgument", flavor, suf, err)
			}
		}
	}
}

func TestDASH_Bug3LongLangExtremeBudgetAndTargetPartDisjointness(t *testing.T) {
	defer goleak.VerifyNone(t)

	longLangUS := strings.Repeat("a", 240) + "-us"
	longLangUK := strings.Repeat("a", 240) + "-uk"
	mpdXML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<MPD type="static" mediaPresentationDuration="PT2S">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v1" bandwidth="1000"><BaseURL>v.mp4</BaseURL></Representation>
    </AdaptationSet>
    <AdaptationSet contentType="audio" mimeType="audio/mp4" lang="%s">
      <Representation id="a1" bandwidth="128"><BaseURL>a-us.m4a</BaseURL></Representation>
    </AdaptationSet>
    <AdaptationSet contentType="audio" mimeType="audio/mp4" lang="%s">
      <Representation id="a2" bandwidth="128"><BaseURL>a-uk.m4a</BaseURL></Representation>
    </AdaptationSet>
  </Period>
</MPD>`, longLangUS, longLangUK)

	mpd, err := ParseMPD("https://example.com/movie.mpd", []byte(mpdXML))
	if err != nil {
		t.Fatalf("ParseMPD: %v", err)
	}
	if !langMatchesPreference(longLangUK, longLangUK) || langMatchesPreference(longLangUS, longLangUK) {
		t.Fatal("langMatchesPreference must match full untruncated lang")
	}

	maxSuffix := "." + strings.Repeat("p", pathalg.MaxComponentBytes-pathalg.MinPartSuffixHeadroom-1)
	opts := defaultTestEffectiveOptions()
	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		for _, suf := range []string{DefaultPartSuffix, maxSuffix} {
			tracks, rErr := resolveMPDTracks("https://example.com/movie.mpd", mpd, StreamingPolicy{TrackSelection: TrackSelectionAll}, DefaultMaxSegments)
			if rErr != nil {
				t.Fatalf("resolveMPDTracks(%s): %v", flavor, rErr)
			}
			assertDASHTracksDisjoint(t, opts, tracks, suf, flavor)
		}

		// Extreme 16B leaf budget with 3 identical-lang tracks + BUG-4A target/part disjointness.
		sameLangTracks := []*resolvedTrack{
			{role: trackRoleAudio, lang: longLangUS, ext: ".m4a"},
			{role: trackRoleAudio, lang: longLangUK, ext: ".m4a"},
			{role: trackRoleAudio, lang: longLangUS, ext: ".m4a"},
		}
		assertDASHTracksDisjoint(t, opts, sameLangTracks, maxSuffix, flavor)

		bug4aTracks := []*resolvedTrack{
			{role: trackRoleAudio, lang: "en", ext: ".m4a.m4a"},
			{role: trackRoleAudio, lang: "en", ext: ".m4a"},
		}
		assertDASHTracksDisjoint(t, opts, bug4aTracks, ".m4a", flavor)
	}
}

func assertDASHTracksDisjoint(
	t *testing.T,
	opts option.EffectiveTaskOptions,
	tracks []*resolvedTrack,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) {
	t.Helper()
	files, err := assignMultiTrackDests(&task.Task{}, opts, []string{"https://example.com/movie.mpd"}, tracks, partSuffix, flavor)
	if err != nil {
		t.Fatalf("assignMultiTrackDests(%s, sufLen=%d): %v", flavor, len(partSuffix), err)
	}
	if len(files) != len(tracks) {
		t.Fatalf("len(files) = %d, want %d", len(files), len(tracks))
	}
	occupied := make(map[string]struct{}, len(tracks)*2)
	for _, tr := range tracks {
		if !tr.targetDest.IsValid() || !tr.partDest.IsValid() || len(tr.partDest.Base()) > pathalg.MaxComponentBytes {
			t.Fatalf("%s sufLen=%d: invalid track dest=%q part=%q", flavor, len(partSuffix), tr.targetDest.SlashPath(), tr.partDest.SlashPath())
		}
		tk := strings.ToLower(tr.targetDest.SlashPath())
		pk := strings.ToLower(tr.partDest.SlashPath())
		if _, dup := occupied[tk]; dup {
			t.Fatalf("%s sufLen=%d: target %q collided", flavor, len(partSuffix), tr.targetDest.SlashPath())
		}
		occupied[tk] = struct{}{}
		if _, dup := occupied[pk]; dup {
			t.Fatalf("%s sufLen=%d: part %q collided", flavor, len(partSuffix), tr.partDest.SlashPath())
		}
		occupied[pk] = struct{}{}
	}
}

func TestDASH_SingleTrackSelectFileFetchOptionsAndZeroTransientMetrics(t *testing.T) {
	defer goleak.VerifyNone(t)

	flavor := pathalg.LocalPathFlavorPOSIX
	tr := &resolvedTrack{role: trackRoleVideo, ext: ".mp4"}

	sel0, err := option.ParseFileSelection("0")
	if err != nil {
		t.Fatalf("ParseFileSelection(0): %v", err)
	}
	opts0 := defaultTestEffectiveOptions()
	opts0.SelectFile = algebraic.Some(sel0)
	files, err := assignTrackDestinations(&task.Task{}, opts0, []string{"https://example.com/a.mpd"}, []*resolvedTrack{tr}, DefaultPartSuffix, flavor)
	if err != nil || len(files) != 1 || files[0].Index != 0 || !files[0].Selected {
		t.Fatalf("single-track SelectFile(0) = (%+v, %v), want 1 file index=0 selected", files, err)
	}

	sel1, err := option.ParseFileSelection("1")
	if err != nil {
		t.Fatalf("ParseFileSelection(1): %v", err)
	}
	opts1 := defaultTestEffectiveOptions()
	opts1.SelectFile = algebraic.Some(sel1)
	if _, err := assignTrackDestinations(&task.Task{}, opts1, []string{"https://example.com/a.mpd"}, []*resolvedTrack{tr}, DefaultPartSuffix, flavor); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("single-track SelectFile(1) err = %v, want ports.ErrInvalidArgument", err)
	}

	optsFetch := defaultTestEffectiveOptions()
	optsFetch.Referer = "https://ref.example/dash"
	optsFetch.ProxyOverride = algebraic.Some(option.DirectProxyOverride())
	fopts := buildFetchOptions(optsFetch)
	if fopts.Referer != "https://ref.example/dash" {
		t.Fatalf("buildFetchOptions Referer = %q, want https://ref.example/dash", fopts.Referer)
	}
	gotProxy, hasProxy := fopts.ProxyOverride.Get()
	if !hasProxy || !gotProxy.IsDirect() {
		t.Fatalf("buildFetchOptions ProxyOverride = (%+v, %v), want Direct", gotProxy, hasProxy)
	}

	sess := &Session{
		valid: true,
		metrics: task.TaskLiveMetrics{
			DownloadSpeed:        8192,
			UploadSpeed:          512,
			Connections:          3,
			NumSeeders:           1,
			FileCompletedLengths: []int64{256, 512},
		},
	}
	sess.stopped.Store(true)
	sess.zeroTransientProgress()
	_, metrics := sess.Snapshot()
	if metrics.DownloadSpeed != 0 || metrics.UploadSpeed != 0 || metrics.Connections != 0 || metrics.NumSeeders != 0 {
		t.Fatalf("zeroTransientProgress leaked live stats: %+v", metrics)
	}
	if !slices.Equal(metrics.FileCompletedLengths, []int64{256, 512}) {
		t.Fatalf("zeroTransientProgress wiped FileCompletedLengths: %v, want [256 512]", metrics.FileCompletedLengths)
	}
}

func TestDASH_ErrorKindMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want task.ErrorKind
	}{
		{name: "nil_unknown", err: nil, want: task.ErrorUnknown},
		{name: "http_401", err: &ports.RemoteError{HTTPStatus: 401}, want: task.ErrorAuthFailed},
		{name: "http_403", err: &ports.RemoteError{HTTPStatus: 403}, want: task.ErrorAuthFailed},
		{name: "http_404", err: &ports.RemoteError{HTTPStatus: 404}, want: task.ErrorNotFound},
		{name: "http_408", err: &ports.RemoteError{HTTPStatus: 408}, want: task.ErrorTimeout},
		{name: "http_410", err: &ports.RemoteError{HTTPStatus: 410}, want: task.ErrorAuthFailed},
		{name: "http_412", err: &ports.RemoteError{HTTPStatus: 412}, want: task.ErrorSourceChanged},
		{name: "http_416", err: &ports.RemoteError{HTTPStatus: 416}, want: task.ErrorProtocol},
		{name: "http_429", err: &ports.RemoteError{HTTPStatus: 429}, want: task.ErrorNetwork},
		{name: "http_502", err: &ports.RemoteError{HTTPStatus: 502}, want: task.ErrorNetwork},
		{name: "http_400", err: &ports.RemoteError{HTTPStatus: 400}, want: task.ErrorRemoteFatal},
		{name: "deadline", err: context.DeadlineExceeded, want: task.ErrorTimeout},
		{name: "disk_full", err: ports.ErrInsufficientSpace, want: task.ErrorInsufficientSpace},
		{name: "link_expired", err: ports.ErrLinkExpired, want: task.ErrorAuthFailed},
		{name: "source_changed", err: ports.ErrSourceChanged, want: task.ErrorSourceChanged},
		{name: "unsupported_range", err: ports.ErrUnsupportedRange, want: task.ErrorProtocol},
		{name: "fatal_remote", err: ports.ErrFatalRemote, want: task.ErrorNotFound},
		{name: "transient_remote", err: ports.ErrTransientRemote, want: task.ErrorNetwork},
		{name: "path_escape", err: ports.ErrPathEscape, want: task.ErrorDiskIO},
		{name: "invalid_mpd", err: ErrInvalidMPD, want: task.ErrorInvalidInput},
		{name: "unsupported_drm", err: ErrUnsupportedDRM, want: task.ErrorInvalidInput},
		{name: "unknown", err: errors.New("boom"), want: task.ErrorUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := errorKindForDASH(tc.err)
			if got != tc.want || !got.IsError() {
				t.Fatalf("errorKindForDASH(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
