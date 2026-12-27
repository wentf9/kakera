package hls

import (
	"strings"
	"testing"

	"go.uber.org/goleak"
)

func TestWebVTTMerger_HeaderStylesBOMTimestampAndDedup(t *testing.T) {
	defer goleak.VerifyNone(t)

	seg1 := append([]byte{0xEF, 0xBB, 0xBF}, []byte(strings.Join([]string{
		"WEBVTT - Segment 1",
		"X-TIMESTAMP-MAP=MPEGTS:900000,LOCAL:00:00:00.000",
		"",
		"STYLE",
		"::cue { color: yellow; }",
		"",
		"REGION",
		"id:r1 width:40%",
		"",
		"NOTE comment should be stripped",
		"",
		"1",
		"00:00:01.000 --> 00:00:03.000",
		"Hello world",
		"",
		"2",
		"00:00:03.500 --> 00:00:06.000",
		"Boundary cue line 1",
		"Boundary cue line 2",
		"",
	}, "\r\n"))...)

	// 第二个分片重复携带 BOM、WEBVTT 头、X-TIMESTAMP-MAP、STYLE、以及边界重复的 Cue（序号不同但 timing+payload 相同）。
	seg2 := append([]byte{0xEF, 0xBB, 0xBF}, []byte(strings.Join([]string{
		"WEBVTT",
		"",
		"X-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:1440000",
		"",
		"STYLE",
		"::cue { color: yellow; }",
		"",
		"99",
		"00:00:03.500 --> 00:00:06.000",
		"Boundary cue line 1",
		"Boundary cue line 2",
		"",
		"00:00:03.500 --> 00:00:06.000",
		"Same timing different payload must stay",
		"",
		"00:00:06.500 --> 00:00:09.000",
		"Final cue",
		"",
	}, "\n"))...)

	merger := NewWebVTTMerger()
	out1 := merger.MergeSegment(seg1)
	out2 := merger.MergeSegment(seg2)
	tail := merger.Finalize()
	combined := string(out1) + string(out2) + string(tail)

	want := strings.Join([]string{
		"WEBVTT",
		"",
		"STYLE",
		"::cue { color: yellow; }",
		"",
		"REGION",
		"id:r1 width:40%",
		"",
		"1",
		"00:00:01.000 --> 00:00:03.000",
		"Hello world",
		"",
		"2",
		"00:00:03.500 --> 00:00:06.000",
		"Boundary cue line 1",
		"Boundary cue line 2",
		"",
		"00:00:03.500 --> 00:00:06.000",
		"Same timing different payload must stay",
		"",
		"00:00:06.500 --> 00:00:09.000",
		"Final cue",
		"",
		"",
	}, "\n")

	if combined != want {
		t.Fatalf("merged WebVTT mismatch:\n--- got ---\n%s\n--- want ---\n%s", combined, want)
	}
	if strings.Count(combined, "WEBVTT") != 1 {
		t.Fatalf("expected exactly one WEBVTT header, got %d", strings.Count(combined, "WEBVTT"))
	}
	if strings.Contains(combined, "X-TIMESTAMP-MAP") {
		t.Fatalf("X-TIMESTAMP-MAP must be stripped: %s", combined)
	}
	if strings.Contains(combined, "NOTE") {
		t.Fatalf("NOTE block must be stripped: %s", combined)
	}
}

func TestWebVTTMerger_EmptyAndResumeHeaderState(t *testing.T) {
	defer goleak.VerifyNone(t)

	emptyMerger := NewWebVTTMerger()
	if got := emptyMerger.MergeSegment([]byte("\xef\xbb\xbfWEBVTT\nX-TIMESTAMP-MAP=MPEGTS:0,LOCAL:00:00:00.000\n\n")); string(got) != "WEBVTT\n\n" {
		t.Fatalf("first header-only segment = %q, want WEBVTT\\n\\n", string(got))
	}
	if tail := emptyMerger.Finalize(); len(tail) != 0 {
		t.Fatalf("expected empty finalize after header written, got %q", string(tail))
	}

	blankMerger := NewWebVTTMerger()
	if got := blankMerger.MergeSegment([]byte("   \r\n\r\n")); len(got) != 0 {
		t.Fatalf("blank segment = %q, want empty", string(got))
	}
	if tail := blankMerger.Finalize(); string(tail) != "WEBVTT\n\n" {
		t.Fatalf("blank finalize = %q, want WEBVTT\\n\\n", string(tail))
	}

	// 断点续录恢复：已写过头时，续录分片不应再输出 WEBVTT 头。
	resumed := NewWebVTTMerger()
	resumed.SetHeaderWritten(true)
	got := string(resumed.MergeSegment([]byte("WEBVTT\n\n00:00:10.000 --> 00:00:12.000\nResumed cue\n")))
	want := "00:00:10.000 --> 00:00:12.000\nResumed cue\n\n"
	if got != want {
		t.Fatalf("resumed merge = %q, want %q", got, want)
	}
}

func TestWebVTTMerger_NotePrefixedCueIDAndNoStyleAfterCue(t *testing.T) {
	defer goleak.VerifyNone(t)

	seg1 := []byte("WEBVTT\n\nNOTE-1\n00:00:01.000 --> 00:00:02.000\nCue with NOTE-1 id\n")
	seg2 := []byte("WEBVTT\n\nSTYLE\n::cue { color: red; }\n\n00:00:02.000 --> 00:00:03.000\nSecond cue\n")

	m := NewWebVTTMerger()
	combined := string(m.MergeSegment(seg1)) + string(m.MergeSegment(seg2)) + string(m.Finalize())
	if !strings.Contains(combined, "NOTE-1\n00:00:01.000 --> 00:00:02.000\nCue with NOTE-1 id") {
		t.Fatalf("NOTE-1 cue ID was mistakenly stripped: %s", combined)
	}
	if strings.Contains(combined, "STYLE") {
		t.Fatalf("STYLE appearing after first cue must be stripped: %s", combined)
	}
}
