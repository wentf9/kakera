package hls

import (
	"context"
	"errors"
	"fmt"
	"io"
	nethttp "net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func TestPlaylist_ExtXMediaStreamInfPlaylistTypeDiscontinuityAndIsLive(t *testing.T) {
	defer goleak.VerifyNone(t)

	masterRaw := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="English",LANGUAGE="en-US",ASSOC-LANGUAGE="en",` +
			`DEFAULT=YES,AUTOSELECT=YES,CHANNELS="2",CHARACTERISTICS="public.accessibility.describes-video",URI="audio/en.m3u8"`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Chinese",LANGUAGE="zh-CN",DEFAULT=NO,AUTOSELECT=YES,URI="audio/zh.m3u8"`,
		`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="Chinese",LANGUAGE="zh-CN",DEFAULT=YES,AUTOSELECT=YES,FORCED=NO,URI="subs/zh.m3u8"`,
		`#EXT-X-MEDIA:TYPE=CLOSED-CAPTIONS,GROUP-ID="cc",NAME="CC1",LANGUAGE="en",DEFAULT=NO,AUTOSELECT=NO`,
		`#EXT-X-MEDIA:TYPE=VIDEO,GROUP-ID="vid",NAME="AltAngle",URI="video/alt.m3u8"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=4200000,AVERAGE-BANDWIDTH=3800000,RESOLUTION=1920x1080,FRAME-RATE=59.940,` +
			`CODECS="avc1.640028,mp4a.40.2",AUDIO="aud",VIDEO="vid",SUBTITLES="subs",CLOSED-CAPTIONS="cc"`,
		"video/1080p.m3u8",
		`#EXT-X-STREAM-INF:BANDWIDTH=1200000,CLOSED-CAPTIONS=NONE`,
		"video/480p.m3u8",
	}, "\n")

	master, err := ParsePlaylist("https://cdn.example.com/hls/master.m3u8", []byte(masterRaw))
	if err != nil {
		t.Fatalf("ParsePlaylist(master): %v", err)
	}
	if master.Kind != PlaylistKindMaster || master.IsLive() {
		t.Fatalf("master kind=%v isLive=%v, want Master and false", master.Kind, master.IsLive())
	}
	if len(master.Media) != 5 {
		t.Fatalf("len(master.Media) = %d, want 5", len(master.Media))
	}
	aud0 := master.Media[0]
	if aud0.Type != MediaTypeAudio || aud0.GroupID != "aud" || aud0.Name != "English" ||
		aud0.Language != "en-US" || aud0.AssocLanguage != "en" || !aud0.Default || !aud0.AutoSelect ||
		aud0.Channels != "2" || aud0.Characteristics != "public.accessibility.describes-video" ||
		aud0.URI != "https://cdn.example.com/hls/audio/en.m3u8" {
		t.Fatalf("unexpected audio rendition[0]: %+v", aud0)
	}
	if master.Media[3].Type != MediaTypeClosedCaptions || master.Media[3].URI != "" {
		t.Fatalf("unexpected closed-captions rendition: %+v", master.Media[3])
	}
	best, ok := master.SelectBestVariant()
	if !ok || best.AudioGroup != "aud" || best.VideoGroup != "vid" || best.SubtitlesGroup != "subs" ||
		best.ClosedCaptions != "cc" || best.FrameRate != 59.94 {
		t.Fatalf("unexpected best variant: %+v", best)
	}
	if master.Variants[1].ClosedCaptions != "NONE" {
		t.Fatalf("variant[1] ClosedCaptions = %q, want NONE", master.Variants[1].ClosedCaptions)
	}

	// 验证 #EXT-X-PLAYLIST-TYPE、#EXT-X-DISCONTINUITY-SEQUENCE、#EXT-X-DISCONTINUITY 与 IsLive()。
	eventRaw := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:6",
		"#EXT-X-PLAYLIST-TYPE:EVENT",
		"#EXT-X-TARGETDURATION:4",
		"#EXT-X-MEDIA-SEQUENCE:10",
		"#EXT-X-DISCONTINUITY-SEQUENCE:3",
		"#EXTINF:4.0,",
		"s10.ts",
		"#EXT-X-DISCONTINUITY",
		"#EXTINF:4.0,",
		"s11.ts",
	}, "\n")
	evPL, err := ParsePlaylist("https://cdn.example.com/live/event.m3u8", []byte(eventRaw))
	if err != nil {
		t.Fatalf("ParsePlaylist(event): %v", err)
	}
	if evPL.PlaylistType != PlaylistTypeEVENT || !evPL.IsLive() {
		t.Fatalf("event playlistType=%v isLive=%v, want EVENT and true", evPL.PlaylistType, evPL.IsLive())
	}
	if evPL.DiscontinuitySequence != 3 || len(evPL.Segments) != 2 {
		t.Fatalf("unexpected event discSeq=%d segs=%d", evPL.DiscontinuitySequence, len(evPL.Segments))
	}
	if evPL.Segments[0].Discontinuity || evPL.Segments[0].DiscontinuitySeq != 3 {
		t.Fatalf("seg0 discontinuity=%v discSeq=%d, want false/3", evPL.Segments[0].Discontinuity, evPL.Segments[0].DiscontinuitySeq)
	}
	if !evPL.Segments[1].Discontinuity || evPL.Segments[1].DiscontinuitySeq != 4 {
		t.Fatalf("seg1 discontinuity=%v discSeq=%d, want true/4", evPL.Segments[1].Discontinuity, evPL.Segments[1].DiscontinuitySeq)
	}

	// VOD 即使缺省 ENDLIST 也不应判定为直播。
	vodNoEnd, err := ParsePlaylist("https://cdn.example.com/vod.m3u8", []byte("#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:5.0,\na.ts\n"))
	if err != nil {
		t.Fatalf("ParsePlaylist(vodNoEnd): %v", err)
	}
	if vodNoEnd.PlaylistType != PlaylistTypeVOD || vodNoEnd.IsLive() {
		t.Fatalf("vodNoEnd playlistType=%v isLive=%v, want VOD and false", vodNoEnd.PlaylistType, vodNoEnd.IsLive())
	}
	if PlaylistTypeInvalid.IsValid() || MediaTypeInvalid.IsValid() || TrackSelectionInvalid.IsValid() {
		t.Fatal("zero enum values must be invalid")
	}
	assertPlaylistRejectMatrix(t)
}

func assertPlaylistRejectMatrix(t *testing.T) {
	t.Helper()
	badCases := []struct {
		name string
		raw  string
	}{
		{"closed-captions with URI", "#EXTM3U\n#EXT-X-MEDIA:TYPE=CLOSED-CAPTIONS,GROUP-ID=\"cc\",NAME=\"CC\",URI=\"cc.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nv.m3u8\n"},
		{"media default yes autoselect no", "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"en\",DEFAULT=YES,AUTOSELECT=NO,URI=\"a.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nv.m3u8\n"},
		{"media mixes media tags", "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"en\",URI=\"a.m3u8\"\n#EXTINF:6.0,\nseg0.ts\n"},
		{"media without variants", "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"en\",URI=\"a.m3u8\"\n"},
		{"invalid playlist type", "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:LIVE\n#EXTINF:6.0,\ns.ts\n"},
		{"duplicate playlist type", "#EXTM3U\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:6.0,\ns.ts\n"},
		{"discontinuity sequence after segment", "#EXTM3U\n#EXTINF:6.0,\ns0.ts\n#EXT-X-DISCONTINUITY-SEQUENCE:1\n"},
		{"discontinuity sequence after discontinuity", "#EXTM3U\n#EXT-X-DISCONTINUITY\n#EXT-X-DISCONTINUITY-SEQUENCE:1\n#EXTINF:6.0,\ns0.ts\n"},
		{"invalid frame rate", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000,FRAME-RATE=-24\nv.m3u8\n"},
		{"invalid closed captions unquoted", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000,CLOSED-CAPTIONS=BAD\nv.m3u8\n"},
	}
	for _, tc := range badCases {
		if _, err := ParsePlaylist("https://cdn.example.com/test.m3u8", []byte(tc.raw)); !errors.Is(err, ErrInvalidPlaylist) {
			t.Errorf("case %q: err = %v, want ErrInvalidPlaylist", tc.name, err)
		}
	}
}

func TestSelectTracks_ModesLanguagesAndDedup(t *testing.T) {
	defer goleak.VerifyNone(t)

	masterRaw := strings.Join([]string{
		"#EXTM3U",
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a1",NAME="English",LANGUAGE="en-US",DEFAULT=YES,AUTOSELECT=YES,URI="aud-en.m3u8"`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a1",NAME="Chinese",LANGUAGE="zh-CN",DEFAULT=NO,AUTOSELECT=YES,URI="aud-zh.m3u8"`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a1",NAME="Chinese Dup",LANGUAGE="zh-TW",DEFAULT=NO,AUTOSELECT=NO,URI="aud-zh.m3u8"`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a1",NAME="Muxed",LANGUAGE="fr",DEFAULT=NO,AUTOSELECT=NO`,
		`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="s1",NAME="English",LANGUAGE="en",DEFAULT=NO,AUTOSELECT=YES,URI="sub-en.m3u8"`,
		`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="s1",NAME="Forced ZH",LANGUAGE="zh-Hans",DEFAULT=NO,FORCED=YES,URI="sub-zh.m3u8"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=5000000,AUDIO="a1",SUBTITLES="s1"`,
		"vid.m3u8",
	}, "\n")
	master, err := ParsePlaylist("https://cdn.example.com/m.m3u8", []byte(masterRaw))
	if err != nil {
		t.Fatalf("ParsePlaylist: %v", err)
	}

	// 1. default 无语言偏好：音轨选 Default(en-US)，字幕选 Forced(zh-Hans)。
	trDef, err := selectTracks(master, DefaultStreamingPolicy())
	if err != nil {
		t.Fatalf("selectTracks(default): %v", err)
	}
	if len(trDef) != 3 || trDef[1].language != "en-US" || trDef[2].language != "zh-Hans" {
		t.Fatalf("default tracks = %+v, want [vid, en-US, zh-Hans]", trDef)
	}

	// 2. default 带 BCP-47 前缀语言偏好。
	pLang := DefaultStreamingPolicy()
	pLang.AudioLanguages = []string{"zh"}
	pLang.SubtitleLanguages = []string{"EN"}
	trLang, err := selectTracks(master, pLang)
	if err != nil {
		t.Fatalf("selectTracks(lang): %v", err)
	}
	if len(trLang) != 3 || trLang[1].language != "zh-CN" || trLang[2].language != "en" {
		t.Fatalf("lang tracks = %+v, want [vid, zh-CN, en]", trLang)
	}

	// 3. all 模式 + URI 去重（aud-zh.m3u8 仅保留一次，无 URI 的 Muxed 不作为外部轨）。
	pAll := DefaultStreamingPolicy()
	pAll.TrackSelection = TrackSelectionAll
	trAll, err := selectTracks(master, pAll)
	if err != nil {
		t.Fatalf("selectTracks(all): %v", err)
	}
	if len(trAll) != 5 {
		t.Fatalf("all tracks len = %d (%+v), want 5 (1 vid + 2 unique audio + 2 subs)", len(trAll), trAll)
	}

	// 4. video_only 模式仅选主视频轨。
	pVid := DefaultStreamingPolicy()
	pVid.TrackSelection = TrackSelectionVideoOnly
	trVid, err := selectTracks(master, pVid)
	if err != nil {
		t.Fatalf("selectTracks(video_only): %v", err)
	}
	if len(trVid) != 1 || trVid[0].kind != trackKindPrimary {
		t.Fatalf("video_only tracks = %+v, want single primary", trVid)
	}

	// 5. ParseTrackSelectionMode 与 SetStreamingPolicy 校验。
	if m, pErr := ParseTrackSelectionMode("ALL"); pErr != nil || m != TrackSelectionAll {
		t.Fatalf("ParseTrackSelectionMode(ALL) = %v, %v", m, pErr)
	}
	if _, pErr := ParseTrackSelectionMode("bad"); !errors.Is(pErr, ErrInvalidStreamingPolicy) {
		t.Fatalf("ParseTrackSelectionMode(bad) err = %v, want ErrInvalidStreamingPolicy", pErr)
	}
}

type multiTrackFixture struct {
	srv       *httptest.Server
	audioHits *atomic.Int32
	wantVideo []byte
	wantAudio []byte
	wantSub   string
}

func newMultiTrackFixture(t *testing.T) multiTrackFixture {
	t.Helper()
	vidInit := deterministicBytes(1001, 256)
	vidSeg0 := deterministicBytes(1002, 1024)
	vidSeg1 := deterministicBytes(1003, 1024)
	wantVideo := concatBytes(vidInit, vidSeg0, vidSeg1)

	audKey := []byte("1234567890abcdef")
	audPlain0 := deterministicBytes(2001, 700)
	audPlain1 := deterministicBytes(2002, 850)
	audEnc0 := encryptAES128CBC(t, audPlain0, audKey, sequenceIV(5))
	audEnc1 := encryptAES128CBC(t, audPlain1, audKey, sequenceIV(6))
	wantAudio := concatBytes(audPlain0, audPlain1)

	vttSeg0 := "\xef\xbb\xbfWEBVTT\nX-TIMESTAMP-MAP=MPEGTS:90000,LOCAL:00:00:00.000\n\nSTYLE\n" +
		"::cue { color: cyan; }\n\n00:00:00.000 --> 00:00:02.000\nLine 1\n\n00:00:02.000 --> 00:00:04.000\nOverlap\n"
	vttSeg1 := "WEBVTT\n\n00:00:02.000 --> 00:00:04.000\nOverlap\n\n00:00:04.000 --> 00:00:06.000\nLine 2\n"
	wantSub := "WEBVTT\n\nSTYLE\n::cue { color: cyan; }\n\n00:00:00.000 --> 00:00:02.000\nLine 1\n\n" +
		"00:00:02.000 --> 00:00:04.000\nOverlap\n\n00:00:04.000 --> 00:00:06.000\nLine 2\n\n"

	audioHits := &atomic.Int32{}
	mux := nethttp.NewServeMux()
	mux.HandleFunc("/movie/master.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, strings.Join([]string{
			"#EXTM3U",
			"#EXT-X-VERSION:7",
			`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,URI="aud/index.m3u8"`,
			`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="sub",NAME="Chinese",LANGUAGE="zh-CN",DEFAULT=YES,AUTOSELECT=YES,URI="sub/index.m3u8"`,
			`#EXT-X-STREAM-INF:BANDWIDTH=3000000,AUDIO="aud",SUBTITLES="sub"`,
			"vid/index.m3u8",
		}, "\n"))
	})
	mux.HandleFunc("/movie/vid/index.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.0,\ns0.m4s\n#EXTINF:6.0,\ns1.m4s\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/movie/vid/init.mp4", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(vidInit) })
	mux.HandleFunc("/movie/vid/s0.m4s", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(vidSeg0) })
	mux.HandleFunc("/movie/vid/s1.m4s", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = w.Write(vidSeg1) })
	mux.HandleFunc("/movie/aud/index.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:5\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.bin\"\n#EXTINF:6.0,\na0.m4s\n#EXTINF:6.0,\na1.m4s\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/movie/aud/k.bin", func(w nethttp.ResponseWriter, _ *nethttp.Request) { audioHits.Add(1); _, _ = w.Write(audKey) })
	mux.HandleFunc("/movie/aud/a0.m4s", func(w nethttp.ResponseWriter, _ *nethttp.Request) { audioHits.Add(1); _, _ = w.Write(audEnc0) })
	mux.HandleFunc("/movie/aud/a1.m4s", func(w nethttp.ResponseWriter, _ *nethttp.Request) { audioHits.Add(1); _, _ = w.Write(audEnc1) })
	mux.HandleFunc("/movie/sub/index.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nc0.vtt\n#EXTINF:4.0,\nc1.vtt\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/movie/sub/c0.vtt", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = io.WriteString(w, vttSeg0) })
	mux.HandleFunc("/movie/sub/c1.vtt", func(w nethttp.ResponseWriter, _ *nethttp.Request) { _, _ = io.WriteString(w, vttSeg1) })

	return multiTrackFixture{
		srv:       httptest.NewServer(mux),
		audioHits: audioHits,
		wantVideo: wantVideo,
		wantAudio: wantAudio,
		wantSub:   wantSub,
	}
}

func TestHLS_MultiTrackAES128AudioAndWebVTTMerge(t *testing.T) {
	defer goleak.VerifyNone(t)

	fx := newMultiTrackFixture(t)
	defer fx.srv.Close()

	fs := osfs.NewScopedFS()
	fetcher := newLoopbackRangeFetcher(fx.srv)
	defer fetcher.Close()

	eng := mustNewEngine(t, DefaultConfig(fs, fetcher, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	// 子用例 1：完整多轨下载（视频 + AES-128 音轨 + WebVTT 字幕）。
	t.Run("AllSelectedTracksDownload", func(t *testing.T) {
		assertMultiTrackAllSelected(t, eng, fs, fx)
	})
	// 子用例 2：SelectFile 1-based 筛选（仅选 1 和 3，跳过音轨 2）。
	t.Run("SelectFileSkipsUnselectedTrack", func(t *testing.T) {
		assertMultiTrackSelectFile(t, eng, fs, fx)
	})
	// 子用例 3：多轨配置 Checksum 必须 fail-closed 拒收。
	t.Run("MultiTrackRejectsChecksumFailClosed", func(t *testing.T) {
		assertMultiTrackRejectsChecksum(t, eng, fx.srv.URL+"/movie/master.m3u8")
	})
	// 子用例 4：单轨（video_only）保留 Checksum 100% 向后兼容。
	t.Run("SingleTrackVideoOnlyAllowsChecksum", func(t *testing.T) {
		assertSingleTrackAllowsChecksum(t, fs, fetcher, fx)
	})
}

func assertMultiTrackAllSelected(t *testing.T, eng *Engine, fs ports.ScopedRootFS, fx multiTrackFixture) {
	t.Helper()
	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000201", dir, algebraic.None[pathalg.LocalDir](), []string{fx.srv.URL + "/movie/master.m3u8"})
	cb := newTestCallbacks()

	sess, err := eng.Start(context.Background(), tk, defaultTestEffectiveOptions(), cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	cb.waitDone(t, 10*time.Second)

	meta := cb.resolvedMeta()
	if meta.Name != "master" || len(meta.Files) != 3 {
		t.Fatalf("unexpected meta: name=%q files=%+v", meta.Name, meta.Files)
	}
	wantPaths := []string{"master/video.mp4", "master/audio-en.m4a", "master/sub-zh-CN.vtt"}
	wantSizes := []int64{int64(len(fx.wantVideo)), int64(len(fx.wantAudio)), int64(len(fx.wantSub))}
	for i := range wantPaths {
		if meta.Files[i].RelPath.SlashPath() != wantPaths[i] || meta.Files[i].Length != wantSizes[i] || !meta.Files[i].Selected {
			t.Fatalf("file[%d] = %+v, want path=%s len=%d selected=true", i, meta.Files[i], wantPaths[i], wantSizes[i])
		}
	}

	assertSHA256Equal(t, readScopedFile(t, fs, dir, mustRootedDest(t, fs.LocalPathFlavor(), "master/video.mp4.part")), fx.wantVideo)
	assertSHA256Equal(t, readScopedFile(t, fs, dir, mustRootedDest(t, fs.LocalPathFlavor(), "master/audio-en.m4a.part")), fx.wantAudio)
	if gotSub := string(readScopedFile(t, fs, dir, mustRootedDest(t, fs.LocalPathFlavor(), "master/sub-zh-CN.vtt.part"))); gotSub != fx.wantSub {
		t.Fatalf("subtitle mismatch:\n--- got ---\n%s\n--- want ---\n%s", gotSub, fx.wantSub)
	}

	snap, metrics := sess.Snapshot()
	if err := snap.Validate(); err != nil {
		t.Fatalf("Snapshot.Validate: %v", err)
	}
	tkValidated := tk.Clone()
	tkValidated.Files = meta.Files
	tkValidated.Progress = snap
	if err := tkValidated.Validate(); err != nil {
		t.Fatalf("multi-track Task.Validate() failed: %v (files=%+v)", err, meta.Files)
	}
	if len(metrics.FileCompletedLengths) != 3 || metrics.FileCompletedLengths[0] != wantSizes[0] ||
		metrics.FileCompletedLengths[1] != wantSizes[1] || metrics.FileCompletedLengths[2] != wantSizes[2] {
		t.Fatalf("unexpected FileCompletedLengths: %+v", metrics.FileCompletedLengths)
	}
	assertStagingRemoved(t, fs, dir, tk.ID.String())
}

func assertMultiTrackSelectFile(t *testing.T, eng *Engine, fs ports.ScopedRootFS, fx multiTrackFixture) {
	t.Helper()
	fx.audioHits.Store(0)
	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000202", dir, algebraic.None[pathalg.LocalDir](), []string{fx.srv.URL + "/movie/master.m3u8"})
	opts := defaultTestEffectiveOptions()
	sel, err := option.ParseFileSelection("0,2")
	if err != nil {
		t.Fatalf("ParseFileSelection: %v", err)
	}
	opts.SelectFile = algebraic.Some(sel)
	cb := newTestCallbacks()

	if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cb.waitDone(t, 10*time.Second)

	if fx.audioHits.Load() != 0 {
		t.Fatalf("unselected audio track segments requested %d times, want 0", fx.audioHits.Load())
	}
	meta := cb.resolvedMeta()
	if len(meta.Files) != 3 || !meta.Files[0].Selected || meta.Files[1].Selected || !meta.Files[2].Selected {
		t.Fatalf("unexpected selection flags: %+v", meta.Files)
	}
	assertScopedExists(t, fs, dir, mustRootedDest(t, fs.LocalPathFlavor(), "master/audio-en.m4a.part"), false)
	assertSHA256Equal(t, readScopedFile(t, fs, dir, mustRootedDest(t, fs.LocalPathFlavor(), "master/video.mp4.part")), fx.wantVideo)
}

func assertMultiTrackRejectsChecksum(t *testing.T, eng *Engine, masterURI string) {
	t.Helper()
	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000203", dir, algebraic.None[pathalg.LocalDir](), []string{masterURI})
	opts := defaultTestEffectiveOptions()
	cs, err := option.ParseChecksum("sha-256=" + strings.Repeat("a", 64))
	if err != nil {
		t.Fatalf("ParseChecksum: %v", err)
	}
	opts.Checksum = algebraic.Some(cs)
	cb := newTestCallbacks()

	if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
		t.Fatalf("Start: %v", err)
	}
	_, errVal := cb.waitError(t, 10*time.Second)
	if !errors.Is(errVal, ports.ErrInvalidArgument) {
		t.Fatalf("multi-track checksum err = %v, want ports.ErrInvalidArgument", errVal)
	}
}

func assertSingleTrackAllowsChecksum(t *testing.T, fs ports.ScopedRootFS, fetcher ports.RangeFetcher, fx multiTrackFixture) {
	t.Helper()
	cfg := DefaultConfig(fs, fetcher, sys.NewRealClock())
	cfg.StreamingPolicy.TrackSelection = TrackSelectionVideoOnly
	singleEng := mustNewEngine(t, cfg)
	defer func() { _ = singleEng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000204", dir, algebraic.None[pathalg.LocalDir](), []string{fx.srv.URL + "/movie/master.m3u8"})
	opts := defaultTestEffectiveOptions()
	cs, err := option.ParseChecksum("sha-256=" + strings.Repeat("b", 64))
	if err != nil {
		t.Fatalf("ParseChecksum: %v", err)
	}
	opts.Checksum = algebraic.Some(cs)
	cb := newTestCallbacks()

	if _, err := singleEng.Start(context.Background(), tk, opts, cb); err != nil {
		t.Fatalf("Start single-track with checksum: %v", err)
	}
	cb.waitDone(t, 10*time.Second)
	partDest := mustRootedDest(t, fs.LocalPathFlavor(), "master.mp4.part")
	assertSHA256Equal(t, readScopedFile(t, fs, dir, partDest), fx.wantVideo)
}

func TestHLS_MultiTrackCrossOriginCredentialIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	masterURI := "https://origin.example.com/show/master.m3u8"
	vidPlURI := "https://origin.example.com/show/vid.m3u8"
	vidSegURI := "https://origin.example.com/show/v0.ts"
	audPlURI := "https://cdn-audio.other.example/aud.m3u8"
	audSegURI := "https://cdn-audio.other.example/a0.aac"

	vidData := deterministicBytes(2401, 512)
	audData := deterministicBytes(2402, 384)
	routes := map[string][]byte{
		masterURI: []byte("#EXTM3U\n" +
			"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"EN\",LANGUAGE=\"en\",DEFAULT=YES,URI=\"" + audPlURI + "\"\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=2000000,AUDIO=\"a\"\n" + vidPlURI + "\n"),
		vidPlURI:  []byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\n" + vidSegURI + "\n#EXT-X-ENDLIST\n"),
		vidSegURI: vidData,
		audPlURI:  []byte("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\n" + audSegURI + "\n#EXT-X-ENDLIST\n"),
		audSegURI: audData,
	}

	fs := osfs.NewScopedFS()
	rec := newRecordingRangeFetcher(routes)
	eng := mustNewEngine(t, DefaultConfig(fs, rec, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000205", dir, algebraic.None[pathalg.LocalDir](), []string{masterURI})
	opts := defaultTestEffectiveOptions()
	opts.Header = []string{
		"Authorization: Bearer multi-secret",
		"Proxy-Authorization: Basic cHJveHk6cGFzcw==",
		"Cookie: sid=multi-cookie",
		"X-Custom: keep-me",
	}
	cb := newTestCallbacks()
	if _, err := eng.Start(context.Background(), tk, opts, cb); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cb.waitDone(t, 10*time.Second)

	assertRecordedCredentials(t, rec, masterURI, true)
	assertRecordedCredentials(t, rec, vidPlURI, true)
	assertRecordedCredentials(t, rec, vidSegURI, true)
	assertRecordedCredentials(t, rec, audPlURI, false)
	assertRecordedCredentials(t, rec, audSegURI, false)
}

func TestHLS_HotSwapRejectsTrackCountDriftFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	seg0Reached := make(chan struct{})
	var seg0Once sync.Once
	gate := make(chan struct{})

	mux := nethttp.NewServeMux()
	mux.HandleFunc("/v1/master.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, strings.Join([]string{
			"#EXTM3U",
			`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="a",NAME="EN",LANGUAGE="en",DEFAULT=YES,URI="aud.m3u8"`,
			`#EXT-X-STREAM-INF:BANDWIDTH=2000000,AUDIO="a"`,
			"vid.m3u8",
		}, "\n"))
	})
	mux.HandleFunc("/v1/vid.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\nv0.ts\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/v1/aud.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\na0.aac\n#EXT-X-ENDLIST\n")
	})
	mux.HandleFunc("/v1/v0.ts", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
		seg0Once.Do(func() { close(seg0Reached) })
		select {
		case <-gate:
		case <-r.Context().Done():
		}
	})
	mux.HandleFunc("/v1/a0.aac", func(_ nethttp.ResponseWriter, r *nethttp.Request) {
		select {
		case <-gate:
		case <-r.Context().Done():
		}
	})
	// 热替换后的列表突然变成仅 1 轨，必须 fail-closed 返回 ErrSourceChanged。
	mux.HandleFunc("/v2/single.m3u8", func(w nethttp.ResponseWriter, _ *nethttp.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:4.0,\ns0.ts\n#EXT-X-ENDLIST\n")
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
	tk := makeHLSTask(t, "0000000000000206", dir, algebraic.None[pathalg.LocalDir](), []string{srv.URL + "/v1/master.m3u8"})
	opts := defaultTestEffectiveOptions()
	cb := newTestCallbacks()
	sess, err := eng.Start(context.Background(), tk, opts, cb)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-seg0Reached

	if err := sess.UpdateOptions(ports.SessionUpdate{
		Options: opts,
		URIs:    algebraic.Some([]string{srv.URL + "/v2/single.m3u8"}),
	}); err != nil {
		t.Fatalf("UpdateOptions: %v", err)
	}
	_, errVal := cb.waitError(t, 10*time.Second)
	if !errors.Is(errVal, ports.ErrSourceChanged) {
		t.Fatalf("track-count drift err = %v, want ports.ErrSourceChanged", errVal)
	}
}

func TestHLS_SelectFileInvalidFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	fs := osfs.NewScopedFS()
	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000207", dir, algebraic.None[pathalg.LocalDir](), []string{"https://example.com/s.m3u8"})
	opts := defaultTestEffectiveOptions()
	var invalidSel option.FileSelection
	opts.SelectFile = algebraic.Some(invalidSel)

	pl := &Playlist{Kind: PlaylistKindMedia, Segments: []MediaSegment{{URI: "https://example.com/0.ts"}}}
	single := []resolvedTrackPlan{{kind: trackKindPrimary, playlist: pl}}
	if _, _, err := buildTrackPlans(tk, opts, tk.URIs, single, DefaultPartSuffix, fs.LocalPathFlavor()); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("single-track invalid SelectFile err = %v, want ports.ErrInvalidArgument", err)
	}

	multi := []resolvedTrackPlan{
		{kind: trackKindPrimary, playlist: pl},
		{kind: trackKindAudio, language: "en", playlist: pl},
	}
	if _, _, err := buildTrackPlans(tk, opts, tk.URIs, multi, DefaultPartSuffix, fs.LocalPathFlavor()); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("multi-track invalid SelectFile err = %v, want ports.ErrInvalidArgument", err)
	}
}

func TestHLS_MultiTrackCollisionNamingAndCleanupTaskArtifacts(t *testing.T) {
	defer goleak.VerifyNone(t)

	fs := osfs.NewScopedFS()
	eng := mustNewEngine(t, DefaultConfig(fs, &stubRangeFetcher{}, sys.NewRealClock()))
	defer func() { _ = eng.Close() }()

	// 测试 SetStreamingPolicy 热更新与非法值 fail-closed。
	if err := eng.SetStreamingPolicy(StreamingPolicy{}); !errors.Is(err, ErrInvalidStreamingPolicy) {
		t.Fatalf("zero policy err = %v, want ErrInvalidStreamingPolicy", err)
	}
	if err := eng.SetStreamingPolicy(StreamingPolicy{
		TrackSelection:  TrackSelectionAll,
		LiveMaxDuration: -time.Second,
	}); !errors.Is(err, ErrInvalidStreamingPolicy) {
		t.Fatalf("negative duration err = %v, want ErrInvalidStreamingPolicy", err)
	}
	if err := eng.SetStreamingPolicy(StreamingPolicy{
		TrackSelection: TrackSelectionAll,
		AudioLanguages: []string{"en"},
	}); err != nil {
		t.Fatalf("SetStreamingPolicy valid: %v", err)
	}

	// 验证同语言多轨防冲突命名。
	plAudio := &Playlist{Kind: PlaylistKindMedia, Segments: []MediaSegment{{URI: "https://example.com/a.m4s"}}}
	rawTracks := []resolvedTrackPlan{
		{kind: trackKindPrimary, playlist: plAudio},
		{kind: trackKindAudio, language: "en", playlist: plAudio},
		{kind: trackKindAudio, language: "en", playlist: plAudio},
	}
	opts := defaultTestEffectiveOptions()
	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000209", dir, algebraic.None[pathalg.LocalDir](), []string{"https://example.com/show.m3u8"})
	plans, name, err := buildTrackPlans(tk, opts, tk.URIs, rawTracks, DefaultPartSuffix, fs.LocalPathFlavor())
	if err != nil {
		t.Fatalf("buildTrackPlans: %v", err)
	}
	if name != "show" || plans[1].targetDest.SlashPath() == plans[2].targetDest.SlashPath() {
		t.Fatalf("expected unique track paths under show/, got name=%q paths=[%s, %s]",
			name, plans[1].targetDest.SlashPath(), plans[2].targetDest.SlashPath())
	}

	// 验证 CleanupTaskArtifacts 彻底清理多轨暂存文件、直播 state 与多轨合并临时文件。
	workRaw := t.TempDir()
	workDir := mustLocalDir(t, workRaw)
	gidStr := "0000000000000210"
	tkClean := makeHLSTask(t, gidStr, workDir, algebraic.None[pathalg.LocalDir](), []string{"https://example.com/show.m3u8"})
	for _, p := range plans {
		tkClean.Files = append(tkClean.Files, task.TaskFile{Index: p.index, RelPath: p.targetDest, Length: task.UnknownLength, Selected: true})
	}
	if _, err := prepareMultiTrackStagingDir(fs, workDir, gidStr, []*Playlist{plAudio, plAudio, plAudio}, true, true); err != nil {
		t.Fatalf("prepareMultiTrackStagingDir: %v", err)
	}
	for i := range 3 {
		sDest, _ := stageTrackSegDest(gidStr, i, 0, true, fs.LocalPathFlavor())
		if err := writeStagedItemAtomic(fs, workDir, sDest, []byte("seg")); err != nil {
			t.Fatal(err)
		}
		if err := writeLiveTrackState(fs, workDir, gidStr, i, liveTrackState{offset: 128, hasLast: true, lastSeq: uint64(i)}); err != nil {
			t.Fatal(err)
		}
		if err := ensureParentDirs(fs, workDir, plans[i].targetDest); err != nil {
			t.Fatal(err)
		}
		tmpDest, _ := mergeTempDestForTrack(plans[i].partDest, gidStr, i, true)
		if err := writeStagedItemAtomic(fs, workDir, tmpDest, []byte("merge-tmp")); err != nil {
			t.Fatal(err)
		}
	}

	if err := eng.CleanupTaskArtifacts(context.Background(), tkClean); err != nil {
		t.Fatalf("CleanupTaskArtifacts: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(workRaw, stageDirName(gidStr))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected staging dir removed, err = %v", err)
	}
	for i := range 3 {
		tmpPath := filepath.Join(workRaw, "show", fmt.Sprintf(".kakera-hls-merge-%s-t%d.tmp", gidStr, i))
		if _, err := os.Lstat(tmpPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected %s removed, err = %v", tmpPath, err)
		}
	}
}

func TestHLS_MultiTrackDisjointnessAndBug1D(t *testing.T) {
	defer goleak.VerifyNone(t)
	plAudio := &Playlist{Kind: PlaylistKindMedia, Segments: []MediaSegment{{URI: "https://example.com/a.m4s"}}}
	opts := defaultTestEffectiveOptions()
	dir := mustLocalDir(t, t.TempDir())
	tk := makeHLSTask(t, "0000000000000211", dir, algebraic.None[pathalg.LocalDir](), []string{"https://example.com/show.m3u8"})

	// BUG-2: buildMultiTrackPlans rejects non-dot suffix.
	badTracks := []resolvedTrackPlan{{kind: trackKindAudio, language: "en", playlist: plAudio}}
	if _, _, err := buildMultiTrackPlans(tk, opts, tk.URIs, badTracks, "1.part", pathalg.LocalPathFlavorWindows); !errors.Is(err, ports.ErrInvalidArgument) {
		t.Fatalf("buildMultiTrackPlans(1.part) err = %v, want ErrInvalidArgument", err)
	}

	// BUG-1D: 250B leaf collision + BUG-4A: custom media-extension partSuffix (".m4a") target/part cross-set collision.
	longLang := strings.Repeat("a", 236) + " (1)"
	for _, flavor := range []pathalg.LocalPathFlavor{pathalg.LocalPathFlavorPOSIX, pathalg.LocalPathFlavorWindows} {
		assertHLSMultiTrackDisjoint(t, tk, opts, []resolvedTrackPlan{
			{kind: trackKindAudio, language: longLang, playlist: plAudio},
			{kind: trackKindAudio, language: longLang, playlist: plAudio},
		}, DefaultPartSuffix, flavor)

		assertHLSMultiTrackDisjoint(t, tk, opts, []resolvedTrackPlan{
			{kind: trackKindAudio, name: "en.m4a", playlist: plAudio},
			{kind: trackKindAudio, name: "en", playlist: plAudio},
		}, ".m4a", flavor)
	}
}

func assertHLSMultiTrackDisjoint(
	t *testing.T,
	tk *task.Task,
	opts option.EffectiveTaskOptions,
	rawTracks []resolvedTrackPlan,
	partSuffix string,
	flavor pathalg.LocalPathFlavor,
) {
	t.Helper()
	plans, _, err := buildMultiTrackPlans(tk, opts, tk.URIs, rawTracks, partSuffix, flavor)
	if err != nil {
		t.Fatalf("buildMultiTrackPlans(%s, suf=%q): %v", flavor, partSuffix, err)
	}
	occupied := make(map[string]struct{}, len(plans)*2)
	for _, p := range plans {
		tkKey := canonicalTrackKey(p.targetDest, flavor)
		pkKey := canonicalTrackKey(p.partDest, flavor)
		if _, dup := occupied[tkKey]; dup {
			t.Fatalf("%s suf=%q: target %q collided", flavor, partSuffix, p.targetDest.SlashPath())
		}
		occupied[tkKey] = struct{}{}
		if _, dup := occupied[pkKey]; dup {
			t.Fatalf("%s suf=%q: part %q collided", flavor, partSuffix, p.partDest.SlashPath())
		}
		occupied[pkKey] = struct{}{}
	}
}
