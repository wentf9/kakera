package hls

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	nethttp "net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/conc"
	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/core/osfs"
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
	"go.uber.org/goleak"
)

func TestHLS_MasterVariantSelectionAndLoopbackMerge(t *testing.T) {
	defer goleak.VerifyNone(t)

	seg0 := deterministicBytes(101, 4096)
	seg1 := deterministicBytes(102, 5555)
	seg2 := deterministicBytes(103, 3333)
	expected := concatBytes(seg0, seg1, seg2)

	var lowHits atomic.Int32
	var highHits atomic.Int32

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/live/master.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, strings.Join([]string{
			"#EXTM3U",
			"#EXT-X-VERSION:3",
			`#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS="avc1.42e01e,mp4a.40.2"`,
			"low/playlist.m3u8",
			`#EXT-X-STREAM-INF:BANDWIDTH=4500000,AVERAGE-BANDWIDTH=4000000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2"`,
			"high/playlist.m3u8",
			`#EXT-X-STREAM-INF:BANDWIDTH=1800000,RESOLUTION=1280x720`,
			"mid/playlist.m3u8",
		}, "\n"))
	})
	mux.HandleFunc("/live/low/playlist.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		lowHits.Add(1)
		w.WriteHeader(nethttp.StatusInternalServerError)
	})
	mux.HandleFunc("/live/mid/playlist.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		lowHits.Add(1)
		w.WriteHeader(nethttp.StatusInternalServerError)
	})
	mux.HandleFunc("/live/high/playlist.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		highHits.Add(1)
		_, _ = io.WriteString(w, strings.Join([]string{
			"#EXTM3U",
			"#EXT-X-VERSION:3",
			"#EXT-X-TARGETDURATION:6",
			"#EXT-X-MEDIA-SEQUENCE:0",
			"#EXTINF:6.0,seg0",
			"seg0.ts",
			"#EXTINF:6.0,seg1",
			"seg1.ts",
			"#EXTINF:4.5,seg2",
			"seg2.ts",
			"#EXT-X-ENDLIST",
		}, "\n"))
	})
	mux.HandleFunc("/live/high/seg0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg0) })
	mux.HandleFunc("/live/high/seg1.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg1) })
	mux.HandleFunc("/live/high/seg2.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg2) })

	srv := httptest.NewServer(mux)
	defer srv.Close()

	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, Config{
		FS:      fs,
		Fetcher: fetcher,
		Clock:   sys.NewRealClock(),
		Logger:  slog.New(slog.DiscardHandler),
	})
	defer func() { _ = eng.Close() }()

	workDir := mustLocalDir(t, t.TempDir())
	targetDir := mustLocalDir(t, t.TempDir())
	hlsURI := "hls+" + srv.URL + "/live/master.m3u8?token=secret-tok"
	if !eng.CanHandle(hlsURI) {
		t.Fatalf("CanHandle(%q) = false, want true", hlsURI)
	}

	tk := makeHLSTask(t, "0000000000000001", targetDir, algebraic.Some(workDir), []string{hlsURI})
	opts := defaultTestEffectiveOptions()
	cb := newTestCallbacks()

	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	cb.waitDone(t, 10*time.Second)

	if lowHits.Load() != 0 {
		t.Fatalf("lower-bandwidth variant requested %d times, want 0", lowHits.Load())
	}
	if highHits.Load() != 1 {
		t.Fatalf("highest-bandwidth variant requested %d times, want 1", highHits.Load())
	}

	meta := cb.resolvedMeta()
	if meta.Name != "master.ts" {
		t.Fatalf("resolved Name = %q, want %q", meta.Name, "master.ts")
	}
	if len(meta.Files) != 1 || meta.Files[0].RelPath.SlashPath() != "master.ts" {
		t.Fatalf("unexpected resolved files: %+v", meta.Files)
	}

	partDest, err := meta.Files[0].RelPath.WithSuffix(DefaultPartSuffix)
	if err != nil {
		t.Fatalf("WithSuffix: %v", err)
	}
	gotBytes := readScopedFile(t, fs, workDir, partDest)
	assertSHA256Equal(t, gotBytes, expected)

	snap, _ := sess.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("Snapshot.Validate: %v", err)
	}
	if snap.TotalLength != int64(len(expected)) || snap.CompletedLength != int64(len(expected)) {
		t.Fatalf("unexpected final lengths: total=%d completed=%d want=%d", snap.TotalLength, snap.CompletedLength, len(expected))
	}
	if snap.NumPieces != 3 || len(snap.Bitfield) != 1 || snap.Bitfield[0] != 0b1110_0000 {
		t.Fatalf("unexpected final bitfield: numPieces=%d bf=%08b", snap.NumPieces, snap.Bitfield)
	}
	assertStagingRemoved(t, fs, workDir, tk.ID.String())
}

func TestHLS_AES128ExplicitAndDefaultSequenceIVAndKeyCaching(t *testing.T) {
	defer goleak.VerifyNone(t)

	keySeq := []byte("0123456789abcdef")
	keyExp := []byte("fedcba9876543210")
	explicitIV := [16]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10}

	plain0 := deterministicBytes(201, 1000)
	plain1 := deterministicBytes(202, 1024)
	plain2 := deterministicBytes(203, 777)
	plain3 := deterministicBytes(204, 513)
	plain4 := deterministicBytes(205, 600)
	expected := concatBytes(plain0, plain1, plain2, plain3, plain4)

	const mediaSeq uint64 = 42
	enc0 := encryptAES128CBC(t, plain0, keySeq, sequenceIV(mediaSeq))
	enc1 := encryptAES128CBC(t, plain1, keySeq, sequenceIV(mediaSeq+1))
	enc2 := encryptAES128CBC(t, plain2, keyExp, explicitIV)
	enc3 := encryptAES128CBC(t, plain3, keyExp, explicitIV)

	var keySeqFetches atomic.Int32
	var keyExpFetches atomic.Int32
	var missingAuthHeader atomic.Int32

	checkAuth := func(r *nethttp.Request) {
		if r.Header.Get("X-HLS-Auth") != "allow-token" {
			missingAuthHeader.Add(1)
		}
	}

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/vod/encrypted.m3u8", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		checkAuth(r)
		_, _ = io.WriteString(w, strings.Join([]string{
			"#EXTM3U",
			"#EXT-X-VERSION:3",
			"#EXT-X-TARGETDURATION:6",
			"#EXT-X-MEDIA-SEQUENCE:42",
			`#EXT-X-KEY:METHOD=AES-128,URI="/keys/seq.key"`,
			"#EXTINF:6.0,",
			"seg0.ts",
			"#EXTINF:6.0,",
			"seg1.ts",
			fmt.Sprintf(`#EXT-X-KEY:METHOD=AES-128,URI="/keys/exp.key",IV=0x%s`, hex.EncodeToString(explicitIV[:])),
			"#EXTINF:6.0,",
			"seg2.ts",
			"#EXTINF:6.0,",
			"seg3.ts",
			"#EXT-X-KEY:METHOD=NONE",
			"#EXTINF:6.0,",
			"seg4.ts",
			"#EXT-X-ENDLIST",
		}, "\n"))
	})
	mux.HandleFunc("/keys/seq.key", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		checkAuth(r)
		keySeqFetches.Add(1)
		_, _ = w.Write(keySeq)
	})
	mux.HandleFunc("/keys/exp.key", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		checkAuth(r)
		keyExpFetches.Add(1)
		_, _ = w.Write(keyExp)
	})
	mux.HandleFunc("/vod/seg0.ts", func(w nethttp.ResponseWriter, r *nethttp.Request) { checkAuth(r); _, _ = w.Write(enc0) })
	mux.HandleFunc("/vod/seg1.ts", func(w nethttp.ResponseWriter, r *nethttp.Request) { checkAuth(r); _, _ = w.Write(enc1) })
	mux.HandleFunc("/vod/seg2.ts", func(w nethttp.ResponseWriter, r *nethttp.Request) { checkAuth(r); _, _ = w.Write(enc2) })
	mux.HandleFunc("/vod/seg3.ts", func(w nethttp.ResponseWriter, r *nethttp.Request) { checkAuth(r); _, _ = w.Write(enc3) })
	mux.HandleFunc("/vod/seg4.ts", func(w nethttp.ResponseWriter, r *nethttp.Request) { checkAuth(r); _, _ = w.Write(plain4) })

	srv := httptest.NewServer(mux)
	defer srv.Close()

	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000002", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/vod/encrypted.m3u8"})
	opts := defaultTestEffectiveOptions()
	opts.Header = []string{"X-HLS-Auth: allow-token"}
	opts.Split = 4
	opts.MaxConnectionPerServer = 4

	cb := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cb.waitDone(t, 10*time.Second)

	if missingAuthHeader.Load() != 0 {
		t.Fatalf("custom task header missing on %d requests", missingAuthHeader.Load())
	}
	if keySeqFetches.Load() != 1 || keyExpFetches.Load() != 1 {
		t.Fatalf("expected deduplicated single fetch per key URI, got seq=%d exp=%d", keySeqFetches.Load(), keyExpFetches.Load())
	}

	partDest := mustRootedDest(t, fs.LocalPathFlavor(), "encrypted.ts.part")
	got := readScopedFile(t, fs, dir, partDest)
	assertSHA256Equal(t, got, expected)
	assertStagingRemoved(t, fs, dir, tk.ID.String())
}

func TestHLS_FMP4InitMapAndByteRangeExplicitAndImplicit(t *testing.T) {
	defer goleak.VerifyNone(t)

	initBytes := deterministicBytes(301, 720)
	seg0 := deterministicBytes(302, 1024)
	seg1 := deterministicBytes(303, 2048)
	seg2 := deterministicBytes(304, 1536)
	seg3 := deterministicBytes(305, 512)
	combinedResource := concatBytes(initBytes, seg0, seg1, seg2, seg3)

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/fmp4/movie.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, strings.Join([]string{
			"#EXTM3U",
			"#EXT-X-VERSION:7",
			"#EXT-X-TARGETDURATION:6",
			`#EXT-X-MAP:URI="stream.m4s",BYTERANGE="720@0"`,
			"#EXTINF:6.0,",
			"#EXT-X-BYTERANGE:1024@720",
			"stream.m4s",
			"#EXTINF:6.0,",
			"#EXT-X-BYTERANGE:2048",
			"stream.m4s",
			"#EXTINF:6.0,",
			"#EXT-X-BYTERANGE:1536",
			"stream.m4s",
			"#EXTINF:3.0,",
			"#EXT-X-BYTERANGE:512",
			"stream.m4s",
			"#EXT-X-ENDLIST",
		}, "\n"))
	})
	mux.HandleFunc("/fmp4/stream.m4s", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		nethttp.ServeContent(w, r, "stream.m4s", time.Unix(0, 0), bytes.NewReader(combinedResource))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000003", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/fmp4/movie.m3u8"})
	cb := newTestCallbacks()

	if _, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cb.waitDone(t, 10*time.Second)

	meta := cb.resolvedMeta()
	if meta.Name != "movie.mp4" {
		t.Fatalf("fMP4 with #EXT-X-MAP resolved Name = %q, want %q", meta.Name, "movie.mp4")
	}
	partDest := mustRootedDest(t, fs.LocalPathFlavor(), "movie.mp4.part")
	got := readScopedFile(t, fs, dir, partDest)
	assertSHA256Equal(t, got, combinedResource)
	assertStagingRemoved(t, fs, dir, tk.ID.String())
}

func TestHLS_PauseAndResumeSkipsAlreadyDownloadedSegments(t *testing.T) {
	defer goleak.VerifyNone(t)

	const totalSegs = 6
	segs := make([][]byte, totalSegs)
	for i := range totalSegs {
		segs[i] = deterministicBytes(400+i, 2048+i*137)
	}
	expected := concatBytes(segs...)

	srv, reqCounts, gate, seg2Reached := newPauseResumeServer(segs)
	defer srv.Close()

	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000004", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/resume/index.m3u8"})
	opts := defaultTestEffectiveOptions()
	opts.Split = 1
	opts.MaxConnectionPerServer = 1
	opts.Continue = true

	cb1 := newTestCallbacks()
	sess1, err := eng.Start(context.Background(), tk, opts, cb1)
	if err != nil {
		t.Fatalf("first Start: %v", err)
	}

	select {
	case <-seg2Reached:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for worker to reach segment 2")
	}

	if err := sess1.Pause(context.Background()); err != nil {
		t.Fatalf("Pause: %v", err)
	}
	assertStagedSegmentsExist(t, fs, dir, tk.ID.String(), 2)

	close(gate)
	tkResumed := tk.Clone()
	tkResumed.Files = cb1.resolvedMeta().Files
	opts.Split = 4
	opts.MaxConnectionPerServer = 4

	cb2 := newTestCallbacks()
	if _, err := eng.Start(context.Background(), &tkResumed, opts, cb2); err != nil {
		t.Fatalf("resumed Start: %v", err)
	}
	cb2.waitDone(t, 10*time.Second)

	assertResumeRequestCounts(t, reqCounts, 2)
	partDest := mustRootedDest(t, fs.LocalPathFlavor(), "index.ts.part")
	assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), expected)
	assertStagingRemoved(t, fs, dir, tk.ID.String())
}

func newPauseResumeServer(segs [][]byte) (
	srv *httptest.Server,
	reqCounts []atomic.Int32,
	gate chan struct{},
	seg2Reached chan struct{},
) {
	reqCounts = make([]atomic.Int32, len(segs))
	gate = make(chan struct{})
	seg2Reached = make(chan struct{})
	var seg2Once sync.Once

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/resume/index.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		lines := []string{"#EXTM3U", "#EXT-X-VERSION:3", "#EXT-X-TARGETDURATION:6"}
		for i := range segs {
			lines = append(lines, "#EXTINF:6.0,", fmt.Sprintf("seg%d.ts", i))
		}
		lines = append(lines, "#EXT-X-ENDLIST")
		_, _ = io.WriteString(w, strings.Join(lines, "\n"))
	})
	for i := range segs {
		idx := i
		mux.HandleFunc(fmt.Sprintf("/resume/seg%d.ts", idx), func(w nethttp.ResponseWriter, r *nethttp.Request) {
			reqCounts[idx].Add(1)
			if idx >= 2 {
				if idx == 2 {
					seg2Once.Do(func() { close(seg2Reached) })
				}
				select {
				case <-gate:
				case <-r.Context().Done():
					return
				}
			}
			_, _ = w.Write(segs[idx])
		})
	}
	return httptest.NewServer(mux), reqCounts, gate, seg2Reached
}

func assertStagedSegmentsExist(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, gid string, count int) {
	t.Helper()
	for i := range count {
		dest, err := stageSegDest(gid, i, fs.LocalPathFlavor())
		if err != nil {
			t.Fatalf("stageSegDest: %v", err)
		}
		assertScopedExists(t, fs, dir, dest, true)
	}
}

func assertResumeRequestCounts(t *testing.T, counts []atomic.Int32, skippedCount int) {
	t.Helper()
	for i := range skippedCount {
		if got := counts[i].Load(); got != 1 {
			t.Fatalf("segment %d request count = %d, want exactly 1 (must skip on resume)", i, got)
		}
	}
	for i := skippedCount; i < len(counts); i++ {
		if got := counts[i].Load(); got < 1 {
			t.Fatalf("segment %d request count = %d, want >= 1", i, got)
		}
	}
}

func TestHLS_CancelCleansUpStagingFiles(t *testing.T) {
	defer goleak.VerifyNone(t)

	seg0 := deterministicBytes(501, 1024)
	gate := make(chan struct{})
	seg1Reached := make(chan struct{})
	var seg1Once sync.Once

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/cancel/stream.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n#EXTINF:6.0,\nseg1.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/cancel/seg0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(seg0) })
	mux.HandleFunc("/cancel/seg1.ts", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
		seg1Once.Do(func() { close(seg1Reached) })
		select {
		case <-gate:
		case <-r.Context().Done():
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer close(gate)

	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000005", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/cancel/stream.m3u8"})
	opts := defaultTestEffectiveOptions()
	opts.Split = 1
	opts.MaxConnectionPerServer = 1

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-seg1Reached:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for seg1")
	}

	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	assertStagingRemoved(t, fs, dir, tk.ID.String())
}

func TestHLS_UpdateOptionsHotSwapURIAndTransientRetry(t *testing.T) {
	defer goleak.VerifyNone(t)

	seg0 := deterministicBytes(601, 2048)
	seg1 := deterministicBytes(602, 2048)
	expected := concatBytes(seg0, seg1)

	seg1Blocked := make(chan struct{})
	var seg1Once sync.Once
	var seg1RetryCount atomic.Int32
	var seg0OldHits atomic.Int32
	var seg0NewHits atomic.Int32

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/old/playlist.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n#EXTINF:6.0,\nseg1.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/old/seg0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		seg0OldHits.Add(1)
		_, _ = w.Write(seg0)
	})
	mux.HandleFunc("/old/seg1.ts", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
		seg1Once.Do(func() { close(seg1Blocked) })
		<-r.Context().Done()
	})

	mux.HandleFunc("/new/playlist.m3u8", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Header.Get("X-Session-Header") != "updated-val" {
			w.WriteHeader(nethttp.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n#EXTINF:6.0,\nseg1.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/new/seg0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		seg0NewHits.Add(1)
		_, _ = w.Write(seg0)
	})
	mux.HandleFunc("/new/seg1.ts", func(w nethttp.ResponseWriter, r *nethttp.Request) {
		if r.Header.Get("X-Session-Header") != "updated-val" {
			w.WriteHeader(nethttp.StatusUnauthorized)
			return
		}
		if seg1RetryCount.Add(1) <= 2 {
			w.WriteHeader(nethttp.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(seg1)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000006", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/old/playlist.m3u8"})
	opts := defaultTestEffectiveOptions()
	opts.Split = 1
	opts.MaxConnectionPerServer = 1
	opts.MaxTries = 4
	opts.RetryWait = algebraic.FromStdDuration(5 * time.Millisecond)

	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-seg1Blocked:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for /old/seg1.ts")
	}

	nextOpts := opts.Clone()
	nextOpts.Header = []string{"X-Session-Header: updated-val"}
	if err := sess.UpdateOptions(ports.SessionUpdate{
		Options: nextOpts,
		URIs:    algebraic.Some([]string{srv.URL + "/new/playlist.m3u8"}),
	}); err != nil {
		t.Fatalf("UpdateOptions hot-swap: %v", err)
	}

	cb.waitDone(t, 10*time.Second)

	if seg0OldHits.Load() != 1 || seg0NewHits.Load() != 0 {
		t.Fatalf("expected seg0 staged from old URI and skipped after hot-swap: old=%d new=%d", seg0OldHits.Load(), seg0NewHits.Load())
	}
	if seg1RetryCount.Load() != 3 {
		t.Fatalf("expected seg1 to succeed on 3rd attempt after two 503s, got %d", seg1RetryCount.Load())
	}
	partDest := mustRootedDest(t, fs.LocalPathFlavor(), "playlist.ts.part")
	assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), expected)
}

func TestHLS_ParserErrorsCryptoPaddingAndUnsupportedSampleAES(t *testing.T) {
	defer goleak.VerifyNone(t)

	base := "http://127.0.0.1/dir/index.m3u8"

	sampleAES := "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"key.bin\"\n#EXTINF:6.0,\nseg0.ts\n"
	if _, err := ParsePlaylist(base, []byte(sampleAES)); !errors.Is(err, ErrUnsupportedEncryption) {
		t.Fatalf("SAMPLE-AES err = %v, want ErrUnsupportedEncryption", err)
	}
	badKeyFmt := "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\",KEYFORMAT=\"com.apple.streamingkeydelivery\"\n#EXTINF:6.0,\nseg0.ts\n"
	if _, err := ParsePlaylist(base, []byte(badKeyFmt)); !errors.Is(err, ErrUnsupportedEncryption) {
		t.Fatalf("unsupported KEYFORMAT err = %v, want ErrUnsupportedEncryption", err)
	}

	malformedCases := []struct {
		name string
		body string
	}{
		{"missing EXTM3U", "#EXTINF:6.0,\nseg0.ts\n"},
		{"empty manifest", "#EXTM3U\n#EXT-X-VERSION:3\n"},
		{"mixed master and media", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\na.m3u8\n#EXTINF:6.0,\nseg0.ts\n"},
		{"missing bandwidth", "#EXTM3U\n#EXT-X-STREAM-INF:RESOLUTION=1280x720\na.m3u8\n"},
		{"trailing extinf without uri", "#EXTM3U\n#EXTINF:6.0,\n"},
		{"implicit byterange on first segment", "#EXTM3U\n#EXTINF:6.0,\n#EXT-X-BYTERANGE:100\nseg0.ts\n"},
		{"implicit byterange on different uri", "#EXTM3U\n#EXTINF:6.0,\n#EXT-X-BYTERANGE:100@0\na.ts\n#EXTINF:6.0,\n#EXT-X-BYTERANGE:100\nb.ts\n"},
		{"forbidden file scheme", "#EXTM3U\n#EXTINF:6.0,\nfile:///etc/passwd\n"},
		{"aes128 missing uri", "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128\n#EXTINF:6.0,\nseg0.ts\n"},
		{"malformed hex iv", "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"k\",IV=0xZZZZ\n#EXTINF:6.0,\nseg0.ts\n"},
		{"duplicate attribute", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100,BANDWIDTH=200\na.m3u8\n"},
		{"unclosed quote", "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\n#EXTINF:6.0,\nseg0.ts\n"},
	}
	for _, tc := range malformedCases {
		if _, err := ParsePlaylist(base, []byte(tc.body)); !errors.Is(err, ErrInvalidPlaylist) {
			t.Errorf("case %q: err = %v, want ErrInvalidPlaylist", tc.name, err)
		}
	}

	if _, err := parsePlaylistBounded(base, []byte("#EXTM3U\n#EXTINF:1,\na.ts\n"), 8, 10, 10); !errors.Is(err, ErrPlaylistTooLarge) {
		t.Fatalf("oversized playlist err = %v, want ErrPlaylistTooLarge", err)
	}
	if _, err := parsePlaylistBounded(base, []byte("#EXTM3U\n#EXTINF:1,\na.ts\n#EXTINF:1,\nb.ts\n"), 4096, 1, 10); !errors.Is(err, ErrTooManySegments) {
		t.Fatalf("too many segments err = %v, want ErrTooManySegments", err)
	}

	key := []byte("0123456789abcdef")
	iv := sequenceIV(7)
	validCT := encryptAES128CBC(t, []byte("hello hls world!"), key, iv)
	badPadCT := append([]byte(nil), validCT...)
	badPadCT[len(badPadCT)-1] ^= 0x01
	if _, err := DecryptAES128CBC(badPadCT, key, iv); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("tampered PKCS#7 padding err = %v, want ErrDecryptFailed", err)
	}
	if _, err := DecryptAES128CBC(validCT[:15], key, iv); !errors.Is(err, ErrDecryptFailed) {
		t.Fatalf("non-block-multiple ciphertext err = %v, want ErrDecryptFailed", err)
	}
	if _, err := DecryptAES128CBC(validCT, key[:8], iv); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("short key err = %v, want ErrInvalidKey", err)
	}

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/badpad.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"/k.bin\"\n#EXTINF:6.0,\n/badseg.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/sampleaes.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, sampleAES)
	})
	mux.HandleFunc("/k.bin", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(key) })
	mux.HandleFunc("/badseg.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(badPadCT) })

	srv := httptest.NewServer(mux)
	defer srv.Close()

	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	for _, tc := range []struct {
		name    string
		gid     string
		path    string
		wantErr error
	}{
		{"bad PKCS7 padding", "0000000000000007", "/badpad.m3u8", ErrDecryptFailed},
		{"SAMPLE-AES rejected", "0000000000000008", "/sampleaes.m3u8", ErrUnsupportedEncryption},
	} {
		tk := makeHLSTask(t, tc.gid, dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + tc.path})
		cb := newTestCallbacks()
		if _, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb); err != nil {
			t.Fatalf("%s Start: %v", tc.name, err)
		}
		kind, gotErr := cb.waitError(t, 10*time.Second)
		if !kind.IsError() || !errors.Is(gotErr, tc.wantErr) {
			t.Fatalf("%s OnError = (%v, %v), want error kind and %v", tc.name, kind, gotErr, tc.wantErr)
		}
	}
}

func TestHLS_PathTraversalFilenameSanitizationAndOutRejection(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		cases := []struct {
			uri      string
			hasMap   bool
			wantBase string
		}{
			{"http://127.0.0.1/..%2F..%2Fetc%2Fpasswd.m3u8", false, "passwd.ts"},
			{"http://127.0.0.1/..%252F..%252Fevil.m3u8", true, "evil.mp4"},
			{"http://127.0.0.1/%2e%2e.m3u8", false, "stream.ts"},
			{"http://127.0.0.1/..%2F..%2F.m3u8", true, "stream.mp4"},
			{"hls+http://127.0.0.1/", false, "stream.ts"},
		}
		for _, tc := range cases {
			tk := &task.Task{}
			target, part, err := resolveTargetAndPartDest(tk, defaultTestEffectiveOptions(), []string{tc.uri}, tc.hasMap, DefaultPartSuffix, flavor)
			if err != nil {
				t.Fatalf("flavor=%s uri=%q: unexpected err: %v", flavor, tc.uri, err)
			}
			if target.Base() != tc.wantBase || len(target.DirSegments()) != 0 {
				t.Fatalf("flavor=%s uri=%q: got %q, want %q", flavor, tc.uri, target.SlashPath(), tc.wantBase)
			}
			if !part.IsValid() || !strings.HasSuffix(part.Base(), DefaultPartSuffix) {
				t.Fatalf("flavor=%s uri=%q: invalid part dest %q", flavor, tc.uri, part.SlashPath())
			}
		}

		longURI := "http://127.0.0.1/" + strings.Repeat("a", 300) + ".m3u8"
		target, part, err := resolveTargetAndPartDest(&task.Task{}, defaultTestEffectiveOptions(), []string{longURI}, false, DefaultPartSuffix, flavor)
		if err != nil || !target.IsValid() || !part.IsValid() || !strings.HasSuffix(target.Base(), ".ts") {
			t.Fatalf("long filename sanitization failed on %s: target=%q part=%q err=%v", flavor, target.SlashPath(), part.SlashPath(), err)
		}

		badOpts := defaultTestEffectiveOptions()
		badOpts.Out = algebraic.Some("../../escape.ts")
		if _, _, err := resolveTargetAndPartDest(&task.Task{}, badOpts, []string{"http://127.0.0.1/ok.m3u8"}, false, DefaultPartSuffix, flavor); !errors.Is(err, pathalg.ErrPathTraversal) {
			t.Fatalf("flavor=%s explicit traversal Out err = %v, want ErrPathTraversal", flavor, err)
		}
	}

	target, part, err := resolveTargetAndPartDest(&task.Task{}, defaultTestEffectiveOptions(), []string{"http://127.0.0.1/CON.m3u8"}, false, DefaultPartSuffix, pathalg.LocalPathFlavorWindows)
	if err != nil || !target.IsValid() || !part.IsValid() || target.Base() != "_CON.ts" {
		t.Fatalf("Windows reserved name sanitization: target=%q part=%q err=%v", target.SlashPath(), part.SlashPath(), err)
	}
}

func TestHLS_FailClosedZeroValuesCanHandleAndInvalidConfigs(t *testing.T) {
	defer goleak.VerifyNone(t)

	assertZeroValuesFailClosed(t)

	fs := osfs.NewScopedFS()
	srv := httptest.NewServer(nethttp.NotFoundHandler())
	defer srv.Close()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()
	clk := sys.NewRealClock()

	assertInvalidConfigsRejected(t, fs, fetcher, clk)

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, clk))
	if eng.Protocol() != task.ProtocolHLS {
		t.Fatalf("Protocol() = %v, want ProtocolHLS", eng.Protocol())
	}
	assertCanHandleMatrix(t, eng)

	if err := eng.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if eng.IsValid() {
		t.Fatal("closed Engine.IsValid() = true, want false")
	}
	if _, err := eng.Start(context.Background(), &task.Task{}, defaultTestEffectiveOptions(), newTestCallbacks()); !errors.Is(err, ErrEngineClosed) {
		t.Fatalf("closed Engine.Start err = %v, want ErrEngineClosed", err)
	}
}

func assertZeroValuesFailClosed(t *testing.T) {
	t.Helper()
	var zeroEng Engine
	if zeroEng.IsValid() || zeroEng.Protocol() != task.ProtocolInvalid || zeroEng.CanHandle("http://example.com/a.m3u8") {
		t.Fatal("zero Engine must fail closed on IsValid/Protocol/CanHandle")
	}
	if _, err := zeroEng.Start(context.Background(), &task.Task{}, defaultTestEffectiveOptions(), newTestCallbacks()); !errors.Is(err, ErrInvalidEngine) {
		t.Fatalf("zero Engine.Start err = %v, want ErrInvalidEngine", err)
	}
	if err := zeroEng.Close(); err != nil {
		t.Fatalf("zero Engine.Close err = %v, want nil", err)
	}

	var zeroSess Session
	if zeroSess.IsValid() {
		t.Fatal("zero Session.IsValid() = true, want false")
	}
	if err := zeroSess.Pause(context.Background()); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("zero Session.Pause err = %v, want ErrInvalidSession", err)
	}
	if err := zeroSess.Cancel(context.Background()); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("zero Session.Cancel err = %v, want ErrInvalidSession", err)
	}
	if err := zeroSess.UpdateOptions(ports.SessionUpdate{}); !errors.Is(err, ErrInvalidSession) {
		t.Fatalf("zero Session.UpdateOptions err = %v, want ErrInvalidSession", err)
	}
	if snap, metrics := zeroSess.Snapshot(); snap.CompletedLength != 0 || snap.TotalLength != 0 || metrics.DownloadSpeed != 0 {
		t.Fatalf("zero Session.Snapshot() = (%+v, %+v), want zero", snap, metrics)
	}
	if peers := zeroSess.Peers(); len(peers) != 0 {
		t.Fatalf("zero Session.Peers() = %v, want empty", peers)
	}
}

func assertInvalidConfigsRejected(t *testing.T, fs ports.ScopedRootFS, fetcher ports.RangeFetcher, clk ports.Clock) {
	t.Helper()
	badConfigs := []Config{
		{Fetcher: fetcher, Clock: clk},
		{FS: fs, Clock: clk},
		{FS: fs, Fetcher: fetcher},
		{FS: fs, Fetcher: fetcher, Clock: clk, MaxPlaylistBytes: -1},
		{FS: fs, Fetcher: fetcher, Clock: clk, MaxSegmentBytes: -1},
		{FS: fs, Fetcher: fetcher, Clock: clk, MaxSegments: -1},
		{FS: fs, Fetcher: fetcher, Clock: clk, MaxWorkersCap: -1},
		{FS: fs, Fetcher: fetcher, Clock: clk, ProgressInterval: -time.Second},
		{FS: fs, Fetcher: fetcher, Clock: clk, PartSuffix: "/bad"},
	}
	for i, cfg := range badConfigs {
		if _, err := NewEngine(cfg); !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("badConfigs[%d]: err = %v, want ErrInvalidConfig", i, err)
		}
	}
}

func assertCanHandleMatrix(t *testing.T, eng *Engine) {
	t.Helper()
	validURIs := []string{
		"hls+http://example.com/stream",
		"hls+https://example.com:8443/live?id=1",
		"HLS+HTTPS://example.com/manifest",
		"http://example.com/video/index.m3u8",
		"https://example.com/video/MASTER.M3U8?token=abc#frag",
		"http://[::1]:8080/live.m3u8",
	}
	for _, u := range validURIs {
		if !eng.CanHandle(u) {
			t.Errorf("CanHandle(%q) = false, want true", u)
		}
	}
	invalidURIs := []string{
		"",
		"http://example.com/video.mp4",
		"http://example.com/video.mp4?ref=index.m3u8",
		"http://example.com/video.mp4#index.m3u8",
		"http://example.com/index.m3u8/",
		"http://example.m3u8",
		"ftp://example.com/index.m3u8",
		"hls+ftp://example.com/index.m3u8",
		"hls+http://",
		"http://example.com/index.m3u8\n",
		" http://example.com/index.m3u8",
	}
	for _, u := range invalidURIs {
		if eng.CanHandle(u) {
			t.Errorf("CanHandle(%q) = true, want false", u)
		}
	}
}

func TestHLS_RateLimitPacingBitfieldProjectionAndBOMCRLF(t *testing.T) {
	defer goleak.VerifyNone(t)

	bomPlaylist := "\xEF\xBB\xBF#EXTM3U\r\n#EXT-X-VERSION:7\r\n#EXT-X-TARGETDURATION:6\r\n" +
		`#EXT-X-KEY:METHOD=AES-128,URI="k.bin",IV=0x1` + "\r\n" +
		`#EXT-X-MAP:URI="init.mp4",BYTERANGE="512"` + "\r\n" +
		"#EXTINF:6.0,\r\nseg0.m4s\r\n#EXT-X-ENDLIST\r\n"
	pl, err := ParsePlaylist("https://cdn.example.com/a/b.m3u8", []byte(bomPlaylist))
	if err != nil {
		t.Fatalf("ParsePlaylist(BOM+CRLF): %v", err)
	}
	if !pl.HasMap() || pl.Maps[0].ByteRange == nil || pl.Maps[0].ByteRange.Offset != 0 || pl.Maps[0].ByteRange.Length != 512 {
		t.Fatalf("unexpected map section: %+v", pl.Maps)
	}
	if !pl.Maps[0].Key.HasExplicitIV || pl.Maps[0].Key.IV[15] != 1 {
		t.Fatalf("unexpected short-hex IV on map key: %+v", pl.Maps[0].Key)
	}

	noIVMap := "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.bin\"\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.0,\nseg0.m4s\n"
	if _, err := ParsePlaylist("https://cdn.example.com/b.m3u8", []byte(noIVMap)); !errors.Is(err, ErrInvalidPlaylist) {
		t.Fatalf("encrypted map without explicit IV err = %v, want ErrInvalidPlaylist", err)
	}

	doneMask := make([]bool, 5000)
	for i := range 2500 {
		doneMask[i] = true
	}
	bf, numPieces := buildSegmentBitfield(doneMask)
	if numPieces != maxBitfieldPieces || len(bf) != maxBitfieldPieces/8 {
		t.Fatalf("projected bitfield geometry = (%d, %d), want (%d, %d)", numPieces, len(bf), maxBitfieldPieces, maxBitfieldPieces/8)
	}
	if bf[0] != 0xFF || bf[len(bf)-1] != 0x00 {
		t.Fatalf("unexpected projected bitfield endpoints: first=%08b last=%08b", bf[0], bf[len(bf)-1])
	}

	clk := &recordingClock{base: sys.NewRealClock()}
	segPayload := deterministicBytes(707, 96<<10)
	mux := nethttp.NewServeMux()
	mux.HandleFunc("/paced.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/seg0.ts", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(segPayload) })

	srv := httptest.NewServer(mux)
	defer srv.Close()

	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, clk))
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000009", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/paced.m3u8"})
	opts := defaultTestEffectiveOptions()
	rate, err := option.NewByteRate(32 << 10)
	if err != nil {
		t.Fatalf("NewByteRate: %v", err)
	}
	opts.MaxDownloadLimit = rate

	cb := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cb.waitDone(t, 10*time.Second)

	if clk.totalSlept.Load() <= 0 {
		t.Fatalf("expected rate limiter to pace via Clock.Sleep, totalSlept=%d", clk.totalSlept.Load())
	}
	partDest := mustRootedDest(t, fs.LocalPathFlavor(), "paced.ts.part")
	assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), segPayload)
}

type recordingClock struct {
	base       ports.Clock
	totalSlept atomic.Int64
}

func (c *recordingClock) Now() time.Time                       { return c.base.Now() }
func (c *recordingClock) Since(t time.Time) time.Duration      { return c.base.Since(t) }
func (c *recordingClock) NewTimer(d time.Duration) ports.Timer { return c.base.NewTimer(d) }
func (c *recordingClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.totalSlept.Add(int64(d))
	return nil
}

func TestHLS_CredentialOriginScopingAndHTTPSDowngrade(t *testing.T) {
	defer goleak.VerifyNone(t)

	keyBytes := []byte("0123456789abcdef")
	iv := sequenceIV(0)
	initData := deterministicBytes(810, 128)
	plainSeg := deterministicBytes(811, 256)
	encSeg := encryptAES128CBC(t, plainSeg, keyBytes, iv)
	expectedMerged := concatBytes(initData, plainSeg)

	credHeaders := []string{
		"Authorization: Bearer top-secret",
		"Proxy-Authorization: Basic cHJveHk6cGFzcw==",
		"Cookie: session=super-secret",
		"X-Custom: keep-me",
	}

	t.Run("SameOriginHTTPSAndNormalizedDefaultPort", func(t *testing.T) {
		masterURI := "https://origin.example.com/master.m3u8"
		variantURI := "https://origin.example.com:443/high/media.m3u8"
		keyURI := "https://origin.example.com/keys/k.bin"
		mapURI := "https://origin.example.com:443/high/init.mp4"
		segURI := "https://origin.example.com/high/seg0.m4s"

		routes := map[string][]byte{
			masterURI:  []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000\n" + variantURI + "\n"),
			variantURI: buildEncryptedFMP4MediaPlaylist(mapURI, keyURI, segURI),
			keyURI:     keyBytes,
			mapURI:     initData,
			segURI:     encSeg,
		}
		rec := runRecordedCredentialDownload(t, "0000000000000011", masterURI, credHeaders, routes, expectedMerged, "master.mp4.part")
		for _, uri := range []string{masterURI, variantURI, keyURI, mapURI, segURI} {
			assertRecordedCredentials(t, rec, uri, true)
		}
	})

	t.Run("SameOriginHTTPAndNormalizedDefaultPort", func(t *testing.T) {
		masterURI := "http://origin.example.com/master.m3u8"
		variantURI := "http://origin.example.com:80/high/media.m3u8"
		keyURI := "http://origin.example.com/keys/k.bin"
		mapURI := "http://origin.example.com:80/high/init.mp4"
		segURI := "http://origin.example.com/high/seg0.m4s"

		routes := map[string][]byte{
			masterURI:  []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000\n" + variantURI + "\n"),
			variantURI: buildEncryptedFMP4MediaPlaylist(mapURI, keyURI, segURI),
			keyURI:     keyBytes,
			mapURI:     initData,
			segURI:     encSeg,
		}
		rec := runRecordedCredentialDownload(t, "0000000000000012", masterURI, credHeaders, routes, expectedMerged, "master.mp4.part")
		for _, uri := range []string{masterURI, variantURI, keyURI, mapURI, segURI} {
			assertRecordedCredentials(t, rec, uri, true)
		}
	})

	t.Run("CrossOriginKeysMapsSegmentsStripCredentials", func(t *testing.T) {
		masterURI := "https://origin.example.com/master.m3u8"
		variantURI := "https://origin.example.com/high/media.m3u8"
		keyURI := "https://keys.other.example/k.bin"
		mapURI := "https://origin.example.com:8443/init.mp4"
		segURI := "https://cdn.other.example/seg0.m4s"

		routes := map[string][]byte{
			masterURI:  []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000\n" + variantURI + "\n"),
			variantURI: buildEncryptedFMP4MediaPlaylist(mapURI, keyURI, segURI),
			keyURI:     keyBytes,
			mapURI:     initData,
			segURI:     encSeg,
		}
		rec := runRecordedCredentialDownload(t, "0000000000000013", masterURI, credHeaders, routes, expectedMerged, "master.mp4.part")
		assertRecordedCredentials(t, rec, masterURI, true)
		assertRecordedCredentials(t, rec, variantURI, true)
		for _, uri := range []string{keyURI, mapURI, segURI} {
			assertRecordedCredentials(t, rec, uri, false)
		}
	})

	t.Run("HTTPSDowngradeToHTTPStripsCredentials", func(t *testing.T) {
		masterURI := "https://origin.example.com/master.m3u8"
		variantURI := "https://origin.example.com/high/media.m3u8"
		keyURI := "http://origin.example.com/keys/k.bin"
		mapURI := "http://origin.example.com:443/high/init.mp4"
		segURI := "http://origin.example.com/high/seg0.m4s"

		routes := map[string][]byte{
			masterURI:  []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000\n" + variantURI + "\n"),
			variantURI: buildEncryptedFMP4MediaPlaylist(mapURI, keyURI, segURI),
			keyURI:     keyBytes,
			mapURI:     initData,
			segURI:     encSeg,
		}
		rec := runRecordedCredentialDownload(t, "0000000000000014", masterURI, credHeaders, routes, expectedMerged, "master.mp4.part")
		assertRecordedCredentials(t, rec, masterURI, true)
		assertRecordedCredentials(t, rec, variantURI, true)
		for _, uri := range []string{keyURI, mapURI, segURI} {
			assertRecordedCredentials(t, rec, uri, false)
		}
	})

	t.Run("CrossOriginAndDowngradedVariantStripsVariantAndDerivedItems", func(t *testing.T) {
		cases := []struct {
			name       string
			gid        string
			variantURI string
		}{
			{"cross-origin variant", "0000000000000015", "https://cdn.other.example/high/media.m3u8"},
			{"downgraded variant", "0000000000000016", "http://origin.example.com/high/media.m3u8"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				masterURI := "https://origin.example.com/master.m3u8"
				keyURI := "https://origin.example.com/keys/k.bin"
				mapURI := "https://origin.example.com/high/init.mp4"
				segURI := "https://origin.example.com/high/seg0.m4s"

				routes := map[string][]byte{
					masterURI:     []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000\n" + tc.variantURI + "\n"),
					tc.variantURI: buildEncryptedFMP4MediaPlaylist(mapURI, keyURI, segURI),
					keyURI:        keyBytes,
					mapURI:        initData,
					segURI:        encSeg,
				}
				rec := runRecordedCredentialDownload(t, tc.gid, masterURI, credHeaders, routes, expectedMerged, "master.mp4.part")
				assertRecordedCredentials(t, rec, masterURI, true)
				for _, uri := range []string{tc.variantURI, keyURI, mapURI, segURI} {
					assertRecordedCredentials(t, rec, uri, false)
				}
			})
		}
	})
}

func buildEncryptedFMP4MediaPlaylist(mapURI, keyURI, segURI string) []byte {
	return []byte(strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-TARGETDURATION:6",
		fmt.Sprintf(`#EXT-X-MAP:URI=%q`, mapURI),
		fmt.Sprintf(`#EXT-X-KEY:METHOD=AES-128,URI=%q`, keyURI),
		"#EXTINF:6.0,",
		segURI,
		"#EXT-X-ENDLIST",
	}, "\n"))
}

func TestHLS_KeyCacheConcurrentClearWipesInFlightKey(t *testing.T) {
	defer goleak.VerifyNone(t)

	cache := newKeyCache()
	inFetch := make(chan struct{})
	releaseFetch := make(chan struct{})
	rawKey := [aesKeySize]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}

	var got1, got2 [aesKeySize]byte
	var err1, err2 error
	var entryRef *keyCacheEntry

	err := conc.RunWait(context.Background(), func(ctx context.Context, n *conc.Nursery) error {
		if gErr := n.Go(func(gCtx context.Context) error {
			got1, err1 = cache.GetOrFetch(gCtx, "https://origin.example.com/k.bin", func(_ context.Context, _ string) ([aesKeySize]byte, error) {
				close(inFetch)
				<-releaseFetch
				return rawKey, nil
			})
			return nil
		}); gErr != nil {
			return gErr
		}

		<-inFetch
		cache.mu.Lock()
		entryRef = cache.entries["https://origin.example.com/k.bin"]
		cache.mu.Unlock()

		if gErr := n.Go(func(gCtx context.Context) error {
			got2, err2 = cache.waitCachedKey(gCtx, entryRef)
			return nil
		}); gErr != nil {
			return gErr
		}

		cache.Clear()
		close(releaseFetch)
		return nil
	})
	if err != nil {
		t.Fatalf("conc.RunWait: %v", err)
	}

	var zero [aesKeySize]byte
	if !errors.Is(err1, context.Canceled) || got1 != zero {
		t.Fatalf("primary GetOrFetch after concurrent Clear = (%x, %v), want (zero, context.Canceled)", got1, err1)
	}
	if !errors.Is(err2, context.Canceled) || got2 != zero {
		t.Fatalf("waiter GetOrFetch after concurrent Clear = (%x, %v), want (zero, context.Canceled)", got2, err2)
	}
	if entryRef == nil {
		t.Fatal("expected non-nil in-flight cache entry reference")
	}
	cache.mu.Lock()
	storedKey := entryRef.key
	cache.mu.Unlock()
	if storedKey != zero {
		t.Fatalf("entry.key was not wiped after concurrent Clear: %x", storedKey)
	}
}

func TestHLS_ParserRejectsEmptyHostnameURLs(t *testing.T) {
	defer goleak.VerifyNone(t)

	validBody := []byte("#EXTM3U\n#EXTINF:6.0,\nseg0.ts\n#EXT-X-ENDLIST\n")
	for _, badBase := range []string{"http://:8080/index.m3u8", "https://:443/index.m3u8"} {
		if _, err := ParsePlaylist(badBase, validBody); !errors.Is(err, ErrInvalidPlaylist) {
			t.Errorf("ParsePlaylist(base=%q) err = %v, want ErrInvalidPlaylist", badBase, err)
		}
	}

	base := "https://origin.example.com/index.m3u8"
	badRefs := []struct {
		name string
		body string
	}{
		{"segment empty hostname", "#EXTM3U\n#EXTINF:6.0,\nhttp://:8080/seg.ts\n"},
		{"variant empty hostname", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nhttps://:443/v.m3u8\n"},
		{"map empty hostname", "#EXTM3U\n#EXT-X-MAP:URI=\"http://:80/init.mp4\"\n#EXTINF:6.0,\nseg0.m4s\n"},
		{"key empty hostname", "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"https://:443/k.bin\"\n#EXTINF:6.0,\nseg0.ts\n"},
	}
	for _, tc := range badRefs {
		if _, err := ParsePlaylist(base, []byte(tc.body)); !errors.Is(err, ErrInvalidPlaylist) {
			t.Errorf("case %q: err = %v, want ErrInvalidPlaylist", tc.name, err)
		}
	}
}

type recordingRangeFetcher struct {
	routes map[string][]byte

	mu      sync.Mutex
	headers map[string]map[string][]string
}

func newRecordingRangeFetcher(routes map[string][]byte) *recordingRangeFetcher {
	return &recordingRangeFetcher{
		routes:  routes,
		headers: make(map[string]map[string][]string),
	}
}

func (f *recordingRangeFetcher) Probe(_ context.Context, _ []string, _ ports.FetchOptions) (ports.ResourceMeta, error) {
	return ports.ResourceMeta{}, ports.ErrInvalidArgument
}

func (f *recordingRangeFetcher) FetchRange(_ context.Context, uri string, start, end int64, opts ports.FetchOptions) (io.ReadCloser, error) {
	f.mu.Lock()
	cloned := opts.Clone()
	f.headers[uri] = cloned.Headers
	f.mu.Unlock()

	data, ok := f.routes[uri]
	if !ok {
		return nil, &ports.RemoteError{Kind: ports.ErrFatalRemote, HTTPStatus: nethttp.StatusNotFound, Message: "not found"}
	}
	if start > 0 || end >= 0 {
		if end < 0 || end > int64(len(data)) {
			end = int64(len(data))
		}
		data = data[start:end]
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (f *recordingRangeFetcher) headersFor(uri string) (map[string][]string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.headers[uri]
	return h, ok
}

func runRecordedCredentialDownload(
	t *testing.T,
	gidHex string,
	masterURI string,
	headers []string,
	routes map[string][]byte,
	expectedMerged []byte,
	wantPartName string,
) *recordingRangeFetcher {
	t.Helper()
	fs := osfs.NewScopedFS()
	rec := newRecordingRangeFetcher(routes)
	eng := mustNewEngine(t, DefaultConfig(fs, rec, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, gidHex, dir, algebraic.None[pathalg.LocalDir](), []string{masterURI})
	opts := defaultTestEffectiveOptions()
	opts.Header = headers

	cb := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
		t.Fatalf("Start(%s): %v", masterURI, err)
	}
	cb.waitDone(t, 10*time.Second)

	partDest := mustRootedDest(t, fs.LocalPathFlavor(), wantPartName)
	assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), expectedMerged)
	return rec
}

func assertRecordedCredentials(t *testing.T, rec *recordingRangeFetcher, uri string, wantPresent bool) {
	t.Helper()
	hdrs, ok := rec.headersFor(uri)
	if !ok {
		t.Fatalf("URI %s was never fetched", uri)
	}
	if vals := hdrs["X-Custom"]; len(vals) != 1 || vals[0] != "keep-me" {
		t.Fatalf("URI %s lost non-credential header X-Custom: got %v", uri, vals)
	}
	for _, key := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
		has := len(hdrs[key]) > 0
		if has != wantPresent {
			t.Fatalf("URI %s header %s present=%v, want %v (headers=%v)", uri, key, has, wantPresent, hdrs)
		}
	}
}

type loopbackRangeFetcher struct {
	client *nethttp.Client
}

func newLoopbackRangeFetcher(srv *httptest.Server) *loopbackRangeFetcher {
	return &loopbackRangeFetcher{client: srv.Client()}
}

func (f *loopbackRangeFetcher) Close() {
	if f != nil && f.client != nil {
		f.client.CloseIdleConnections()
	}
}

func (f *loopbackRangeFetcher) Probe(ctx context.Context, uris []string, opts ports.FetchOptions) (ports.ResourceMeta, error) {
	if len(uris) == 0 {
		return ports.ResourceMeta{}, ports.ErrInvalidArgument
	}
	req, err := buildTestHTTPReq(ctx, nethttp.MethodHead, uris[0], opts)
	if err != nil {
		return ports.ResourceMeta{}, err
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return ports.ResourceMeta{}, classifyTestTransportErr(ctx, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 400 {
		return ports.ResourceMeta{}, &ports.RemoteError{
			Kind:       ports.ClassifyHTTPStatus(resp.StatusCode),
			HTTPStatus: resp.StatusCode,
			Message:    resp.Status,
		}
	}
	return ports.ResourceMeta{
		FinalURI:      resp.Request.URL.String(),
		ContentLength: resp.ContentLength,
		AcceptRanges:  strings.EqualFold(resp.Header.Get("Accept-Ranges"), "bytes"),
	}, nil
}

func (f *loopbackRangeFetcher) FetchRange(
	ctx context.Context,
	uri string,
	start, end int64,
	opts ports.FetchOptions,
) (io.ReadCloser, error) {
	if ctx == nil || uri == "" || start < 0 || (end >= 0 && end <= start) {
		return nil, ports.ErrInvalidArgument
	}
	req, err := buildTestHTTPReq(ctx, nethttp.MethodGet, uri, opts)
	if err != nil {
		return nil, err
	}
	if end > start {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end-1))
	} else if start > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, classifyTestTransportErr(ctx, err)
	}
	if resp.StatusCode >= 400 {
		_ = resp.Body.Close()
		return nil, &ports.RemoteError{
			Kind:       ports.ClassifyHTTPStatus(resp.StatusCode),
			HTTPStatus: resp.StatusCode,
			Message:    resp.Status,
		}
	}
	if end > start && resp.StatusCode != nethttp.StatusPartialContent {
		_ = resp.Body.Close()
		return nil, &ports.RemoteError{
			Kind:       ports.ErrUnsupportedRange,
			HTTPStatus: resp.StatusCode,
			Message:    "expected 206 Partial Content",
		}
	}
	return resp.Body, nil
}

func buildTestHTTPReq(ctx context.Context, method, uri string, opts ports.FetchOptions) (*nethttp.Request, error) {
	req, err := nethttp.NewRequestWithContext(ctx, method, uri, nil)
	if err != nil {
		return nil, err
	}
	for k, vals := range opts.Headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	if opts.UserAgent != "" && req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", opts.UserAgent)
	}
	if opts.Referer != "" && req.Header.Get("Referer") == "" {
		req.Header.Set("Referer", opts.Referer)
	}
	return req, nil
}

func classifyTestTransportErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &ports.RemoteError{
		Kind:  ports.ErrTransientRemote,
		Cause: err,
	}
}

type testCallbacks struct {
	mu         sync.Mutex
	meta       ports.ResolvedMetadata
	hasMeta    bool
	progresses []task.TaskProgress
	metrics    []task.TaskLiveMetrics
	stateHints []task.TaskStateKind
	completed  bool
	errKind    task.ErrorKind
	errVal     error
	doneCh     chan struct{}
	errCh      chan struct{}
	doneOnce   sync.Once
	errOnce    sync.Once
}

func newTestCallbacks() *testCallbacks {
	return &testCallbacks{
		doneCh: make(chan struct{}),
		errCh:  make(chan struct{}),
	}
}

func (c *testCallbacks) OnMetadataResolved(_ context.Context, meta ports.ResolvedMetadata) error {
	c.mu.Lock()
	c.meta = meta.Clone()
	c.hasMeta = true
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
	c.completed = true
	c.mu.Unlock()
	c.doneOnce.Do(func() { close(c.doneCh) })
}

func (c *testCallbacks) OnError(kind task.ErrorKind, err error) {
	c.mu.Lock()
	c.errKind = kind
	c.errVal = err
	c.mu.Unlock()
	c.errOnce.Do(func() { close(c.errCh) })
}

func (c *testCallbacks) resolvedMeta() ports.ResolvedMetadata {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.meta.Clone()
}

func (c *testCallbacks) waitDone(t *testing.T, timeout time.Duration) {
	t.Helper()
	select {
	case <-c.doneCh:
	case <-c.errCh:
		c.mu.Lock()
		kind, err := c.errKind, c.errVal
		c.mu.Unlock()
		t.Fatalf("unexpected OnError(%v, %v) while waiting for completion", kind, err)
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
		t.Fatal("unexpected OnCompleted while waiting for OnError")
		return task.ErrorNone, nil
	case <-time.After(timeout):
		t.Fatal("timed out waiting for OnError")
		return task.ErrorNone, nil
	}
}

func mustNewEngine(t *testing.T, cfg Config) *Engine {
	t.Helper()
	eng, err := NewEngine(cfg)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	return eng
}

func mustLocalDir(t *testing.T, raw string) pathalg.LocalDir {
	t.Helper()
	dir, err := osfs.ResolveLocalDir(raw)
	if err != nil {
		t.Fatalf("ResolveLocalDir(%q): %v", raw, err)
	}
	return dir
}

func mustRootedDest(t *testing.T, flavor pathalg.LocalPathFlavor, raw string) pathalg.LocalRootedDest {
	t.Helper()
	d, err := pathalg.ParseLocalRootedDestFor(raw, flavor)
	if err != nil {
		t.Fatalf("ParseLocalRootedDestFor(%q): %v", raw, err)
	}
	return d
}

func makeHLSTask(
	t *testing.T,
	idHex string,
	targetDir pathalg.LocalDir,
	tempDir algebraic.Option[pathalg.LocalDir],
	uris []string,
) *task.Task {
	t.Helper()
	id, err := task.ParseTaskID(idHex)
	if err != nil {
		t.Fatalf("ParseTaskID(%q): %v", idHex, err)
	}
	return &task.Task{
		ID:        id,
		Protocol:  task.ProtocolHLS,
		State:     task.StateResolving,
		URIs:      uris,
		TargetDir: targetDir,
		TempDir:   tempDir,
		Progress:  task.TaskProgress{TotalLength: task.UnknownLength},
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
	eff.RetryWait = algebraic.FromStdDuration(5 * time.Millisecond)
	return eff
}

func deterministicBytes(seed, n int) []byte {
	out := make([]byte, n)
	x := uint64(seed)*6364136223846793005 + 1442695040888963407
	for i := range n {
		x = x*6364136223846793005 + 1442695040888963407
		out[i] = byte(x >> 56)
	}
	return out
}

func concatBytes(parts ...[]byte) []byte {
	var total int
	for _, p := range parts {
		total += len(p)
	}
	out := make([]byte, 0, total)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func sequenceIV(seq uint64) [16]byte {
	var iv [16]byte
	binary.BigEndian.PutUint64(iv[8:], seq)
	return iv
}

func encryptAES128CBC(t *testing.T, plaintext, key []byte, iv [16]byte) []byte {
	t.Helper()
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("aes.NewCipher: %v", err)
	}
	padLen := aes.BlockSize - (len(plaintext) % aes.BlockSize)
	padded := make([]byte, len(plaintext)+padLen)
	copy(padded, plaintext)
	for i := len(plaintext); i < len(padded); i++ {
		padded[i] = byte(padLen)
	}
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(ct, padded)
	return ct
}

func readScopedFile(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest) []byte {
	t.Helper()
	var data []byte
	if err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		var err error
		data, err = root.ReadFile(dest)
		return err
	}); err != nil {
		t.Fatalf("ReadFile(%s): %v", dest.SlashPath(), err)
	}
	return data
}

func assertScopedExists(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, dest pathalg.LocalRootedDest, want bool) {
	t.Helper()
	var exists bool
	if err := fs.WithRoot(dir, func(root ports.RootHandle) error {
		_, err := root.Lstat(dest)
		if errors.Is(err, ports.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		exists = true
		return nil
	}); err != nil {
		t.Fatalf("Lstat(%s): %v", dest.SlashPath(), err)
	}
	if exists != want {
		t.Fatalf("path %s exists = %v, want %v", dest.SlashPath(), exists, want)
	}
}

func assertStagingRemoved(t *testing.T, fs ports.ScopedRootFS, dir pathalg.LocalDir, gid string) {
	t.Helper()
	stageDir, err := stageDirDest(gid, fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("stageDirDest: %v", err)
	}
	assertScopedExists(t, fs, dir, stageDir, false)
}

func assertSHA256Equal(t *testing.T, got, want []byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("merged length = %d, want %d", len(got), len(want))
	}
	gotSum := sha256.Sum256(got)
	wantSum := sha256.Sum256(want)
	if gotSum != wantSum {
		t.Fatalf("SHA-256 mismatch: got %x, want %x", gotSum, wantSum)
	}
}

func TestHLS_SelectBestVariant_EqualBandwidthFirstWins(t *testing.T) {
	defer goleak.VerifyNone(t)

	raw := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-STREAM-INF:BANDWIDTH=1000000",
		"low.m3u8",
		"#EXT-X-STREAM-INF:BANDWIDTH=2000000",
		"first-high.m3u8",
		"#EXT-X-STREAM-INF:BANDWIDTH=2000000",
		"second-high.m3u8",
	}, "\n")
	pl, err := ParsePlaylist("https://cdn.example.com/master.m3u8", []byte(raw))
	if err != nil {
		t.Fatalf("ParsePlaylist: %v", err)
	}
	best, ok := pl.SelectBestVariant()
	if !ok {
		t.Fatal("SelectBestVariant returned ok=false")
	}
	if best.URI != "https://cdn.example.com/first-high.m3u8" || best.Bandwidth != 2000000 {
		t.Fatalf("SelectBestVariant = %+v, want first-high.m3u8 (2000000)", best)
	}
}

type flavorOverrideHLSFS struct {
	ports.ScopedRootFS
	flavor pathalg.LocalPathFlavor
}

func (f flavorOverrideHLSFS) LocalPathFlavor() pathalg.LocalPathFlavor { return f.flavor }

func TestHLS_PartSuffixValidationRejectsUnsafeSuffixes(t *testing.T) {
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
	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		fs := flavorOverrideHLSFS{ScopedRootFS: baseFS, flavor: flavor}
		for _, suf := range badSuffixes {
			cfg := DefaultConfig(fs, &stubRangeFetcher{}, clk)
			cfg.PartSuffix = suf
			if _, err := NewEngine(cfg); !errors.Is(err, ErrInvalidConfig) || !errors.Is(err, ports.ErrInvalidArgument) {
				t.Fatalf("NewEngine(%s, %q) err = %v, want ErrInvalidConfig+ErrInvalidArgument", flavor, suf, err)
			}
			if _, _, err := resolveTargetAndPartDest(&task.Task{}, opts, []string{"https://example.com/co.m3u8"}, false, suf, flavor); !errors.Is(err, pathalg.ErrInvalidSuffix) {
				t.Fatalf("resolveTargetAndPartDest(%s, %q) err = %v, want ErrInvalidSuffix", flavor, suf, err)
			}
		}
	}
}

func TestHLS_SingleTrackSelectFileFetchOptionsAndZeroTransientMetrics(t *testing.T) {
	defer goleak.VerifyNone(t)

	flavor := pathalg.LocalPathFlavorPOSIX
	basePlan := resolvedTrackPlan{
		kind:     trackKindPrimary,
		playlist: &Playlist{Kind: PlaylistKindMedia},
	}
	sel0, err := option.ParseFileSelection("0")
	if err != nil {
		t.Fatalf("ParseFileSelection(0): %v", err)
	}
	opts0 := defaultTestEffectiveOptions()
	opts0.SelectFile = algebraic.Some(sel0)
	plans, _, err := buildTrackPlans(&task.Task{}, opts0, []string{"https://example.com/a.m3u8"}, []resolvedTrackPlan{basePlan}, DefaultPartSuffix, flavor)
	if err != nil || len(plans) != 1 || plans[0].index != 0 || !plans[0].selected {
		t.Fatalf("single-track SelectFile(0) = (%+v, %v), want 1 track index=0 selected", plans, err)
	}

	sel1, err := option.ParseFileSelection("1")
	if err != nil {
		t.Fatalf("ParseFileSelection(1): %v", err)
	}
	opts1 := defaultTestEffectiveOptions()
	opts1.SelectFile = algebraic.Some(sel1)
	if _, _, err := buildTrackPlans(&task.Task{}, opts1, []string{"https://example.com/a.m3u8"}, []resolvedTrackPlan{basePlan}, DefaultPartSuffix, flavor); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("single-track SelectFile(1) err = %v, want ports.ErrInvalidArgument", err)
	}

	optsFetch := defaultTestEffectiveOptions()
	optsFetch.Referer = "https://ref.example/page"
	optsFetch.ProxyOverride = algebraic.Some(option.DirectProxyOverride())
	fopts := buildFetchOptions(optsFetch)
	if fopts.Referer != "https://ref.example/page" {
		t.Fatalf("buildFetchOptions Referer = %q, want https://ref.example/page", fopts.Referer)
	}
	gotProxy, hasProxy := fopts.ProxyOverride.Get()
	if !hasProxy || !gotProxy.IsDirect() {
		t.Fatalf("buildFetchOptions ProxyOverride = (%+v, %v), want Direct", gotProxy, hasProxy)
	}

	sess := &Session{
		valid: true,
		metrics: task.TaskLiveMetrics{
			DownloadSpeed:        4096,
			UploadSpeed:          1024,
			Connections:          4,
			NumSeeders:           2,
			FileCompletedLengths: []int64{100, 200},
		},
	}
	sess.stopped.Store(true)
	sess.zeroTransientProgress()
	_, metrics := sess.Snapshot()
	if metrics.DownloadSpeed != 0 || metrics.UploadSpeed != 0 || metrics.Connections != 0 || metrics.NumSeeders != 0 {
		t.Fatalf("zeroTransientProgress leaked live stats: %+v", metrics)
	}
	if !slices.Equal(metrics.FileCompletedLengths, []int64{100, 200}) {
		t.Fatalf("zeroTransientProgress wiped FileCompletedLengths: %v, want [100 200]", metrics.FileCompletedLengths)
	}
}

func TestHLS_ErrorKindMapping(t *testing.T) {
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
		{name: "http_503", err: &ports.RemoteError{HTTPStatus: 503}, want: task.ErrorNetwork},
		{name: "http_418", err: &ports.RemoteError{HTTPStatus: 418}, want: task.ErrorRemoteFatal},
		{name: "live_stall", err: ErrLiveStallTimeout, want: task.ErrorTimeout},
		{name: "deadline", err: context.DeadlineExceeded, want: task.ErrorTimeout},
		{name: "disk_full", err: ports.ErrInsufficientSpace, want: task.ErrorInsufficientSpace},
		{name: "link_expired", err: ports.ErrLinkExpired, want: task.ErrorAuthFailed},
		{name: "source_changed", err: ports.ErrSourceChanged, want: task.ErrorSourceChanged},
		{name: "unsupported_range", err: ports.ErrUnsupportedRange, want: task.ErrorProtocol},
		{name: "fatal_remote", err: ports.ErrFatalRemote, want: task.ErrorNotFound},
		{name: "transient_remote", err: ports.ErrTransientRemote, want: task.ErrorNetwork},
		{name: "path_escape", err: ports.ErrPathEscape, want: task.ErrorDiskIO},
		{name: "invalid_playlist", err: ErrInvalidPlaylist, want: task.ErrorInvalidInput},
		{name: "unknown", err: errors.New("boom"), want: task.ErrorUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := errorKindForHLS(tc.err)
			if got != tc.want || !got.IsError() {
				t.Fatalf("errorKindForHLS(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
