package dash

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestParseISO8601Duration(t *testing.T) {
	defer goleak.VerifyNone(t)

	valid := []struct {
		raw  string
		want time.Duration
	}{
		{"PT0S", 0},
		{"PT10S", 10 * time.Second},
		{"PT1M30.5S", 90*time.Second + 500*time.Millisecond},
		{"PT1H2M3.25S", time.Hour + 2*time.Minute + 3*time.Second + 250*time.Millisecond},
		{"P1DT2H", 26 * time.Hour},
		{"P2D", 48 * time.Hour},
		{"PT0.001S", time.Millisecond},
	}
	for _, tc := range valid {
		got, err := ParseISO8601Duration(tc.raw)
		if err != nil || got != tc.want {
			t.Fatalf("ParseISO8601Duration(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
		}
	}

	for _, bad := range []string{"", "P", "PT", "10S", "PT-5S", "PT1.2.3S", "PT.5S", "PT5.S", "P1H", "PT1D", "PTT5S"} {
		if got, err := ParseISO8601Duration(bad); !errors.Is(err, ErrInvalidMPD) {
			t.Fatalf("ParseISO8601Duration(%q) = (%v, %v), want ErrInvalidMPD", bad, got, err)
		}
	}
}

func TestExpandSegmentTemplate(t *testing.T) {
	defer goleak.VerifyNone(t)

	vars := templateVars{
		representationID: "v1080p",
		bandwidth:        4500000,
		number:           7,
		time:             14000,
	}
	cases := []struct {
		tmpl string
		want string
	}{
		{"plain.m4s", "plain.m4s"},
		{"$$-$RepresentationID$-$Bandwidth$-$Number$-$Time$.m4s", "$-v1080p-4500000-7-14000.m4s"},
		{"chunk-$Number%05d$-$Time%08d$.m4s", "chunk-00007-00014000.m4s"},
		{"seg-$Number%d$.m4s", "seg-7.m4s"},
		{"bw-$Bandwidth%010d$.m4s", "bw-0004500000.m4s"},
	}
	for _, tc := range cases {
		got, err := expandSegmentTemplate(tc.tmpl, vars)
		if err != nil || got != tc.want {
			t.Fatalf("expandSegmentTemplate(%q) = (%q, %v), want (%q, nil)", tc.tmpl, got, err, tc.want)
		}
	}

	for _, bad := range []string{"$Number", "$Unknown$", "$Number%05x$", "$Number%099d$", "$Number%abc$"} {
		if got, err := expandSegmentTemplate(bad, vars); !errors.Is(err, ErrInvalidMPD) {
			t.Fatalf("expandSegmentTemplate(%q) = (%q, %v), want ErrInvalidMPD", bad, got, err)
		}
	}
}

func TestParseMPD_SecurityAndDynamicRejections(t *testing.T) {
	defer goleak.VerifyNone(t)

	manifestURI := "https://cdn.example/vod/manifest.mpd"
	xxe := `<?xml version="1.0"?><!DOCTYPE MPD [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><MPD><Period/></MPD>`
	dynamicMPD := `<?xml version="1.0"?><MPD type="dynamic"><Period/></MPD>`

	if _, err := ParseMPD(manifestURI, []byte(dynamicMPD)); !errors.Is(err, ErrDynamicMPDUnsupported) {
		t.Fatalf("dynamic MPD err = %v, want ErrDynamicMPDUnsupported", err)
	}
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"empty", nil},
		{"xxe_doctype", []byte(xxe)},
		{"wrong_root", []byte(`<rss/>`)},
		{"unknown_type", []byte(`<MPD type="live"><Period/></MPD>`)},
		{"no_periods", []byte(`<MPD type="static"/>`)},
		{"invalid_utf8", []byte{0xff, 0xfe}},
		{"trailing_xml", []byte(`<MPD><Period/></MPD><extra/>`)},
	} {
		if _, err := ParseMPD(manifestURI, tc.body); !errors.Is(err, ErrInvalidMPD) {
			t.Fatalf("ParseMPD(%s) err = %v, want ErrInvalidMPD", tc.name, err)
		}
	}
	if _, err := parseMPDBounded(manifestURI, []byte("<MPD><Period/></MPD>"), 8); !errors.Is(err, ErrManifestTooLarge) {
		t.Fatalf("oversized MPD err = %v, want ErrManifestTooLarge", err)
	}
}

func TestResolveMPDTracks_DRMFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	manifestURI := "https://cdn.example/drm/manifest.mpd"
	drmDocs := []struct {
		name string
		xml  string
	}{
		{
			name: "adaptation_cenc_and_widevine",
			xml: `<MPD type="static" mediaPresentationDuration="PT4S">
  <Period>
    <AdaptationSet mimeType="video/mp4">
      <ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc"/>
      <ContentProtection schemeIdUri="urn:uuid:edef8ba9-79d6-4ace-a3c8-27dcd51d21ed"/>
      <Representation id="v1" bandwidth="2000000">
        <BaseURL>video.mp4</BaseURL>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`,
		},
		{
			name: "representation_playready",
			xml: `<MPD type="static" mediaPresentationDuration="PT4S">
  <Period>
    <AdaptationSet mimeType="video/mp4">
      <Representation id="v1" bandwidth="2000000">
        <ContentProtection schemeIdUri="urn:uuid:9a04f079-9840-4286-ab92-e65be0885f95"/>
        <BaseURL>video.mp4</BaseURL>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`,
		},
	}

	for _, tc := range drmDocs {
		mpd, err := ParseMPD(manifestURI, []byte(tc.xml))
		if err != nil {
			t.Fatalf("ParseMPD(%s): %v", tc.name, err)
		}
		if _, err := resolveMPDTracks(manifestURI, mpd, DefaultStreamingPolicy(), DefaultMaxSegments); !errors.Is(err, ErrUnsupportedDRM) {
			t.Fatalf("resolveMPDTracks(%s) err = %v, want ErrUnsupportedDRM", tc.name, err)
		}
	}
}

func TestResolveMPDTracks_AddressingModesAndMultiPeriod(t *testing.T) {
	defer goleak.VerifyNone(t)

	manifestURI := "https://cdn.example/root/manifest.mpd"
	// 多 Period + BaseURL 逐级继承 + SegmentTimeline (含 r="-1") + 固定 duration。
	xmlDoc := `<MPD type="static" mediaPresentationDuration="PT12S">
  <BaseURL>media/</BaseURL>
  <Period id="p0" duration="PT6S">
    <BaseURL>p0/</BaseURL>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <SegmentTemplate initialization="init-$RepresentationID$.mp4" media="seg-$RepresentationID$-$Time$.m4s" timescale="1000">
        <SegmentTimeline>
          <S t="0" d="2000" r="-1"/>
        </SegmentTimeline>
      </SegmentTemplate>
      <Representation id="hd" bandwidth="3000000"/>
      <Representation id="sd" bandwidth="800000"/>
    </AdaptationSet>
  </Period>
  <Period id="p1" start="PT6S">
    <BaseURL>p1/</BaseURL>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <SegmentTemplate initialization="init-$RepresentationID$.mp4" media="seg-$RepresentationID$-$Number%03d$.m4s" timescale="1" duration="3" startNumber="1"/>
      <Representation id="hd" bandwidth="3000000"/>
    </AdaptationSet>
  </Period>
</MPD>`

	mpd, err := ParseMPD(manifestURI, []byte(xmlDoc))
	if err != nil {
		t.Fatalf("ParseMPD: %v", err)
	}
	tracks, err := resolveMPDTracks(manifestURI, mpd, DefaultStreamingPolicy(), DefaultMaxSegments)
	if err != nil {
		t.Fatalf("resolveMPDTracks: %v", err)
	}
	if len(tracks) != 1 {
		t.Fatalf("len(tracks) = %d, want 1", len(tracks))
	}
	tr := tracks[0]
	if len(tr.maps) != 2 {
		t.Fatalf("len(maps) = %d, want 2 (one per period)", len(tr.maps))
	}
	wantURIs := []string{
		"https://cdn.example/root/media/p0/seg-hd-0.m4s",
		"https://cdn.example/root/media/p0/seg-hd-2000.m4s",
		"https://cdn.example/root/media/p0/seg-hd-4000.m4s",
		"https://cdn.example/root/media/p1/seg-hd-001.m4s",
		"https://cdn.example/root/media/p1/seg-hd-002.m4s",
	}
	gotURIs := make([]string, len(tr.segments))
	for i, s := range tr.segments {
		gotURIs[i] = s.uri
	}
	if !slices.Equal(gotURIs, wantURIs) {
		t.Fatalf("segments = %v, want %v", gotURIs, wantURIs)
	}
	if tr.segments[0].mapIndex != 0 || tr.segments[3].mapIndex != 1 {
		t.Fatalf("mapIndex switching mismatch: seg0=%d seg3=%d", tr.segments[0].mapIndex, tr.segments[3].mapIndex)
	}
}

func TestResolveMPDTracks_SegmentListAndSegmentBase(t *testing.T) {
	defer goleak.VerifyNone(t)

	manifestURI := "https://cdn.example/vod/stream.mpd"
	listAndBaseXML := `<MPD type="static">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v1" bandwidth="2000000">
        <BaseURL>video.mp4</BaseURL>
        <SegmentList>
          <Initialization range="0-99"/>
          <SegmentURL mediaRange="100-199"/>
          <SegmentURL mediaRange="200-299"/>
        </SegmentList>
      </Representation>
    </AdaptationSet>
    <AdaptationSet contentType="audio" mimeType="audio/mp4" lang="en">
      <Representation id="a1" bandwidth="128000">
        <BaseURL>audio.m4a</BaseURL>
        <SegmentBase indexRange="100-200">
          <Initialization range="0-99"/>
        </SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`

	mpd, err := ParseMPD(manifestURI, []byte(listAndBaseXML))
	if err != nil {
		t.Fatalf("ParseMPD: %v", err)
	}
	tracks, err := resolveMPDTracks(manifestURI, mpd, DefaultStreamingPolicy(), DefaultMaxSegments)
	if err != nil || len(tracks) != 2 {
		t.Fatalf("resolveMPDTracks = (%d, %v), want 2 tracks", len(tracks), err)
	}

	// SegmentList 应保留初始化段范围及 2 个媒体字节范围。
	v := tracks[0]
	if len(v.maps) != 1 || v.maps[0].byteRange == nil || v.maps[0].byteRange.End != 99 {
		t.Fatalf("video init map = %+v, want range 0-99", v.maps)
	}
	if len(v.segments) != 2 || v.segments[0].byteRange.Start != 100 || v.segments[1].byteRange.End != 299 {
		t.Fatalf("video segments = %+v, want 2 byte ranges", v.segments)
	}

	// SegmentBase 同文件自包含模式不应额外拆分 init 段（避免重复拼接头部）。
	a := tracks[1]
	if len(a.maps) != 0 || len(a.segments) != 1 || a.segments[0].uri != "https://cdn.example/vod/audio.m4a" {
		t.Fatalf("audio SegmentBase = (maps=%d, segs=%+v), want single full-file segment", len(a.maps), a.segments)
	}
}

func TestResolveMPDTracks_TrackSelectionPolicies(t *testing.T) {
	defer goleak.VerifyNone(t)

	manifestURI := "https://cdn.example/multi/manifest.mpd"
	xmlDoc := `<MPD type="static">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v1" bandwidth="1500000"><BaseURL>v.mp4</BaseURL></Representation>
    </AdaptationSet>
    <AdaptationSet contentType="audio" mimeType="audio/mp4" lang="en">
      <Role value="main"/>
      <Representation id="ae" bandwidth="128000"><BaseURL>a-en.m4a</BaseURL></Representation>
    </AdaptationSet>
    <AdaptationSet contentType="audio" mimeType="audio/mp4" lang="zh-CN">
      <Representation id="az" bandwidth="192000"><BaseURL>a-zh.m4a</BaseURL></Representation>
    </AdaptationSet>
    <AdaptationSet contentType="text" mimeType="text/vtt" lang="en">
      <Representation id="se" bandwidth="1000"><BaseURL>s-en.vtt</BaseURL></Representation>
    </AdaptationSet>
    <AdaptationSet contentType="text" mimeType="text/vtt" lang="zh-Hans">
      <Representation id="sz" bandwidth="1000"><BaseURL>s-zh.vtt</BaseURL></Representation>
    </AdaptationSet>
  </Period>
</MPD>`

	mpd, err := ParseMPD(manifestURI, []byte(xmlDoc))
	if err != nil {
		t.Fatalf("ParseMPD: %v", err)
	}

	// video_only 仅选视频轨。
	onlyV, err := resolveMPDTracks(manifestURI, mpd, StreamingPolicy{TrackSelection: TrackSelectionVideoOnly}, DefaultMaxSegments)
	if err != nil || len(onlyV) != 1 || onlyV[0].role != trackRoleVideo {
		t.Fatalf("video_only = (%d, %v), want 1 video track", len(onlyV), err)
	}

	// default + BCP-47 主语言前缀 "zh" 命中 zh-CN 音轨与 zh-Hans 字幕轨。
	zhPref, err := resolveMPDTracks(manifestURI, mpd, StreamingPolicy{
		TrackSelection:    TrackSelectionDefault,
		AudioLanguages:    []string{"zh"},
		SubtitleLanguages: []string{"zh"},
	}, DefaultMaxSegments)
	if err != nil || len(zhPref) != 3 {
		t.Fatalf("default zh = (%d, %v), want 3 tracks", len(zhPref), err)
	}
	if zhPref[1].lang != "zh-CN" || zhPref[2].lang != "zh-Hans" || !zhPref[2].isWebVTT {
		t.Fatalf("unexpected zh tracks: audio=%q sub=%q vtt=%v", zhPref[1].lang, zhPref[2].lang, zhPref[2].isWebVTT)
	}

	// all 保留全部 5 条轨道。
	allTracks, err := resolveMPDTracks(manifestURI, mpd, StreamingPolicy{TrackSelection: TrackSelectionAll}, DefaultMaxSegments)
	if err != nil || len(allTracks) != 5 {
		t.Fatalf("all tracks = (%d, %v), want 5 tracks", len(allTracks), err)
	}

	// TrackSelectionMode fail-closed 枚举契约。
	var zeroMode TrackSelectionMode
	if zeroMode.IsValid() || zeroMode.String() != "invalid" {
		t.Fatalf("zero TrackSelectionMode must be fail-closed: %v", zeroMode)
	}
	if _, err := ParseTrackSelectionMode("bogus"); !errors.Is(err, ErrInvalidTrackMode) {
		t.Fatalf("ParseTrackSelectionMode(bogus) err = %v, want ErrInvalidTrackMode", err)
	}
}

func TestWebVTTMerger_DeduplicatesAndStripsDuplicateHeaders(t *testing.T) {
	defer goleak.VerifyNone(t)

	seg1 := "\xEF\xBB\xBFWEBVTT\r\nX-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000\r\n\r\n" +
		"STYLE\r\n::cue { color: white; }\r\n\r\n" +
		"NOTE comment to skip\r\n\r\n" +
		"1\r\n00:00:01.000 --> 00:00:03.000\r\nHello world\r\n\r\n" +
		"2\r\n00:00:03.000 --> 00:00:05.000\r\nBoundary cue\r\n"
	seg2 := "WEBVTT\n\n" +
		"STYLE\n::cue { color: yellow; }\n\n" +
		"00:00:03.000 --> 00:00:05.000\nBoundary cue\n\n" +
		"00:00:05.000 --> 00:00:07.000\nNext line\n"

	var buf bytes.Buffer
	m := NewWebVTTMerger(&buf)
	if err := m.WriteSegment([]byte(seg1)); err != nil {
		t.Fatalf("WriteSegment(1): %v", err)
	}
	if err := m.WriteSegment([]byte(seg2)); err != nil {
		t.Fatalf("WriteSegment(2): %v", err)
	}
	got := buf.String()
	if strings.Count(got, "WEBVTT") != 1 {
		t.Fatalf("expected single WEBVTT header, got:\n%s", got)
	}
	if strings.Contains(got, "X-TIMESTAMP-MAP") || strings.Contains(got, "NOTE") {
		t.Fatalf("header metadata/NOTE should be stripped, got:\n%s", got)
	}
	if !strings.Contains(got, "color: white") || strings.Contains(got, "color: yellow") {
		t.Fatalf("expected only initial STYLE block preserved, got:\n%s", got)
	}
	if strings.Count(got, "Boundary cue") != 1 {
		t.Fatalf("expected boundary cue deduplicated, got:\n%s", got)
	}
	if !strings.Contains(got, "Hello world") || !strings.Contains(got, "Next line") {
		t.Fatalf("missing expected cues:\n%s", got)
	}
	if m.Written() != int64(len(got)) {
		t.Fatalf("Written() = %d, want %d", m.Written(), len(got))
	}

	// 回归：首分片输出 Cue 后禁止后续分片再输出 STYLE；NOTE-1/WEBVTT-id 作为 Cue ID 不可被误判为注释/头部。
	var buf2 bytes.Buffer
	m2 := NewWebVTTMerger(&buf2)
	s1 := "WEBVTT\n\nNOTE-1\n00:00:01.000 --> 00:00:02.000\nKeep note id\n\n" +
		"WEBVTT-id\n00:00:02.000 --> 00:00:03.000\nKeep webvtt id\n\n" +
		"NOTE\nmultiline comment\n"
	s2 := "WEBVTT\n\nSTYLE\n::cue { color: red; }\n\n00:00:03.000 --> 00:00:04.000\nAfter cue\n"
	if err := m2.WriteSegment([]byte(s1)); err != nil {
		t.Fatalf("WriteSegment(s1): %v", err)
	}
	if err := m2.WriteSegment([]byte(s2)); err != nil {
		t.Fatalf("WriteSegment(s2): %v", err)
	}
	got2 := buf2.String()
	if !strings.Contains(got2, "NOTE-1") || !strings.Contains(got2, "Keep note id") {
		t.Fatalf("Cue ID NOTE-1 must be preserved, got:\n%s", got2)
	}
	if !strings.Contains(got2, "WEBVTT-id") || !strings.Contains(got2, "Keep webvtt id") {
		t.Fatalf("Cue ID WEBVTT-id must be preserved, got:\n%s", got2)
	}
	if strings.Contains(got2, "multiline comment") || strings.Contains(got2, "color: red") {
		t.Fatalf("late STYLE and NOTE comment must be stripped, got:\n%s", got2)
	}
}

func TestResolveMPDTracks_LimitsAndMissingBaseURL(t *testing.T) {
	defer goleak.VerifyNone(t)

	manifestURI := "https://cdn.example/vod/m.mpd"
	// 缺少 BaseURL 与任何分段元素，必须 fail-closed 拒绝（防止把 manifest.mpd 当成视频下载）。
	noSourceXML := `<MPD type="static"><Period><AdaptationSet contentType="video" mimeType="video/mp4"><Representation id="v1" bandwidth="1000"/></AdaptationSet></Period></MPD>`
	mpdNoSrc, err := ParseMPD(manifestURI, []byte(noSourceXML))
	if err != nil {
		t.Fatalf("ParseMPD: %v", err)
	}
	if _, err := resolveMPDTracks(manifestURI, mpdNoSrc, DefaultStreamingPolicy(), DefaultMaxSegments); !errors.Is(err, ErrInvalidMPD) {
		t.Fatalf("missing source err = %v, want ErrInvalidMPD", err)
	}

	// 超出最大分段数上限返回 ErrTooManySegments。
	manySegsXML := `<MPD type="static" mediaPresentationDuration="PT100S">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <SegmentTemplate media="seg-$Number$.m4s" timescale="1" duration="1" startNumber="1"/>
      <Representation id="v1" bandwidth="1000"/>
    </AdaptationSet>
  </Period>
</MPD>`
	mpdMany, err := ParseMPD(manifestURI, []byte(manySegsXML))
	if err != nil {
		t.Fatalf("ParseMPD many: %v", err)
	}
	if _, err := resolveMPDTracks(manifestURI, mpdMany, DefaultStreamingPolicy(), 10); !errors.Is(err, ErrTooManySegments) {
		t.Fatalf("too many segments err = %v, want ErrTooManySegments", err)
	}

	// 独立 Initialization sourceURL + range 的 SegmentBase 应拆分 init 与 media。
	sepInitXML := `<MPD type="static">
  <Period>
    <AdaptationSet contentType="video" mimeType="video/mp4">
      <Representation id="v1" bandwidth="1000">
        <BaseURL>media.m4s</BaseURL>
        <SegmentBase><Initialization sourceURL="init.mp4" range="0-63"/></SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`
	mpdSep, err := ParseMPD(manifestURI, []byte(sepInitXML))
	if err != nil {
		t.Fatalf("ParseMPD sep init: %v", err)
	}
	tracks, err := resolveMPDTracks(manifestURI, mpdSep, DefaultStreamingPolicy(), DefaultMaxSegments)
	if err != nil || len(tracks) != 1 || len(tracks[0].maps) != 1 {
		t.Fatalf("sep init tracks = (%+v, %v), want 1 track with 1 init map", tracks, err)
	}
	if tracks[0].maps[0].uri != "https://cdn.example/vod/init.mp4" || tracks[0].maps[0].byteRange.End != 63 {
		t.Fatalf("sep init map = %+v, want init.mp4 [0-63]", tracks[0].maps[0])
	}

	// 验证 HTTPS -> HTTP 降级不允许携带凭证。
	httpsOrigin, _ := parseURLOrigin("https://cdn.example/vod/m.mpd")
	httpTarget, _ := parseURLOrigin("http://cdn.example/vod/seg1.m4s")
	httpsSame, _ := parseURLOrigin("https://cdn.example:443/vod/seg1.m4s")
	if httpsOrigin.allowsCredentials(httpTarget) {
		t.Fatal("HTTPS->HTTP downgrade must not allow credentials")
	}
	if !httpsOrigin.allowsCredentials(httpsSame) {
		t.Fatal("same-origin HTTPS with default port 443 must allow credentials")
	}

	// BaseURL 非 http/https 协议（如 file://）必须 fail-closed 拒绝。
	badBaseXML := `<MPD type="static"><BaseURL>file:///etc/passwd</BaseURL><Period>` +
		`<AdaptationSet contentType="video" mimeType="video/mp4">` +
		`<Representation id="v1" bandwidth="1000"><BaseURL>x.mp4</BaseURL></Representation>` +
		`</AdaptationSet></Period></MPD>`
	mpdBadBase, err := ParseMPD(manifestURI, []byte(badBaseXML))
	if err != nil {
		t.Fatalf("ParseMPD bad base: %v", err)
	}
	if _, err := resolveMPDTracks(manifestURI, mpdBadBase, DefaultStreamingPolicy(), DefaultMaxSegments); !errors.Is(err, ErrInvalidMPD) {
		t.Fatalf("file:// BaseURL err = %v, want ErrInvalidMPD", err)
	}

	// ByteRange MaxInt64 边界（ExclusiveEnd 溢出）必须被拒绝。
	if _, err := parseByteRange("0-9223372036854775807"); !errors.Is(err, ErrInvalidMPD) {
		t.Fatalf("MaxInt64 byte range err = %v, want ErrInvalidMPD", err)
	}

	// 固定 duration 模板应叠加 presentationTimeOffset。
	ptoXML := `<MPD type="static" mediaPresentationDuration="PT4S"><Period>` +
		`<AdaptationSet contentType="video" mimeType="video/mp4">` +
		`<SegmentTemplate media="seg-$Time$.m4s" timescale="1000" duration="2000" presentationTimeOffset="500"/>` +
		`<Representation id="v1" bandwidth="1000"/></AdaptationSet></Period></MPD>`
	mpdPTO, err := ParseMPD(manifestURI, []byte(ptoXML))
	if err != nil {
		t.Fatalf("ParseMPD pto: %v", err)
	}
	ptoTracks, err := resolveMPDTracks(manifestURI, mpdPTO, DefaultStreamingPolicy(), DefaultMaxSegments)
	if err != nil || len(ptoTracks) != 1 || len(ptoTracks[0].segments) != 2 {
		t.Fatalf("pto tracks = (%+v, %v), want 2 segments", ptoTracks, err)
	}
	if ptoTracks[0].segments[0].uri != "https://cdn.example/vod/seg-500.m4s" ||
		ptoTracks[0].segments[1].uri != "https://cdn.example/vod/seg-2500.m4s" {
		t.Fatalf("pto segment URIs = [%s, %s], want seg-500 & seg-2500",
			ptoTracks[0].segments[0].uri, ptoTracks[0].segments[1].uri)
	}
}
