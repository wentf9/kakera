package automation_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/wentf9/kakera/internal/host/automation"
)

func TestParseEpisode_FormatsAndFalsePositives(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		title    string
		wantKeys []string
	}{
		{name: "SxxExx", title: "Show.Name.S01E02.1080p.WEB-DL.x265", wantKeys: []string{"S01E02"}},
		{name: "SxxExxLowerAndVersion", title: "show_s2e09v2_720p", wantKeys: []string{"S02E09"}},
		{name: "SxxExxRange", title: "Show.S01E02-E04.1080p", wantKeys: []string{"S01E02", "S01E03", "S01E04"}},
		{name: "SxxExxAdjacentDouble", title: "Show.S01E01E02.1080p.WEB-DL", wantKeys: []string{"S01E01", "S01E02"}},
		{name: "SxxExxSameSeasonRange", title: "Show S01E05-S01E06 1080p", wantKeys: []string{"S01E05", "S01E06"}},
		{name: "SxxExxDashResolutionNotRange", title: "Show.S01E05-1080p.x264", wantKeys: []string{"S01E05"}},
		{name: "SeasonXEpisode", title: "Series 1x02 720p HDTV", wantKeys: []string{"S01E02"}},
		{name: "SeasonXEpisodeRange", title: "Series 2x03-04 x264", wantKeys: []string{"S02E03", "S02E04"}},
		{name: "DateDash", title: "Daily.Show.2026-12-25.1080p", wantKeys: []string{"2026-12-25"}},
		{name: "DateDot", title: "Late.Night.2026.01.09.720p", wantKeys: []string{"2026-01-09"}},
		{name: "InvalidDateIgnored", title: "Fake.2026-02-30.Release.1080p", wantKeys: nil},
		{name: "AnimeEP", title: "[Group] Frieren EP05 [1080p][x265][10bit]", wantKeys: []string{"E005"}},
		{name: "AnimeBracket", title: "[ANi] Solo Leveling [05][1080P][Baha][WEB-DL]", wantKeys: []string{"E005"}},
		{name: "AnimeBracketV2", title: "[ANi] Solo Leveling [05v2][1080p][A1B2C3D4]", wantKeys: []string{"E005"}},
		{name: "AnimeDash", title: "[SubsPlease] Frieren (2024) - 05 (1080p) [12345678].mkv", wantKeys: []string{"E005"}},
		{name: "AnimeDashV2", title: "[Erai-raws] Dungeon Meshi - 12v2 [1080p][HEVC][10bit]", wantKeys: []string{"E012"}},
		{name: "CJKSimplified", title: "葬送的芙莉莲 第05话 1080p", wantKeys: []string{"E005"}},
		{name: "CJKTraditional", title: "葬送的芙莉蓮 第12話 4K", wantKeys: []string{"E012"}},
		{name: "CJKJiRange", title: "动画番剧 第01-02集 2160p", wantKeys: []string{"E001", "E002"}},
		{name: "FalsePositivesOnly", title: "Movie.Title.2025.2160p.4K.1080p.720p.480p.x264.x265.h264.h.265.10bit.8bit.1920x1080.5.1.[12345678].mkv", wantKeys: nil},
		{name: "EmptyTitle", title: "   ", wantKeys: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := automation.ParseEpisode(tc.title)
			if !slices.Equal(got.Keys, tc.wantKeys) {
				t.Fatalf("ParseEpisode(%q).Keys = %v, want %v", tc.title, got.Keys, tc.wantKeys)
			}
		})
	}
}

func TestParseEpisodeFilter_RangesAndValidation(t *testing.T) {
	t.Parallel()
	seasonal, err := automation.ParseEpisodeFilter("S01E01-S01E24; S03E01-")
	if err != nil {
		t.Fatalf("ParseEpisodeFilter seasonal: %v", err)
	}
	if !seasonal.IsActive() {
		t.Fatal("expected active filter")
	}
	if !seasonal.Match(automation.ParseEpisode("Show.S01E01")) ||
		!seasonal.Match(automation.ParseEpisode("Show.S01E24")) ||
		seasonal.Match(automation.ParseEpisode("Show.S02E05")) ||
		!seasonal.Match(automation.ParseEpisode("Show.S03E01")) ||
		!seasonal.Match(automation.ParseEpisode("Show.S04E02")) ||
		seasonal.Match(automation.ParseEpisode("[Group] Anime - 05")) ||
		seasonal.Match(automation.ParseEpisode("Movie 2026 1080p")) {
		t.Fatal("seasonal filter match mismatch")
	}

	absFilter, err := automation.ParseEpisodeFilter("1-12;15;20-")
	if err != nil {
		t.Fatalf("ParseEpisodeFilter abs: %v", err)
	}
	if !absFilter.Match(automation.ParseEpisode("[Sub] Anime - 01")) ||
		!absFilter.Match(automation.ParseEpisode("[Sub] Anime [12]")) ||
		absFilter.Match(automation.ParseEpisode("[Sub] Anime - 13")) ||
		!absFilter.Match(automation.ParseEpisode("[Sub] Anime EP15")) ||
		absFilter.Match(automation.ParseEpisode("[Sub] Anime - 19")) ||
		!absFilter.Match(automation.ParseEpisode("[Sub] Anime 第20话")) ||
		!absFilter.Match(automation.ParseEpisode("[Sub] Anime - 99")) ||
		absFilter.Match(automation.ParseEpisode("Show.S01E05")) {
		t.Fatal("absolute filter match mismatch")
	}

	dateFilter, err := automation.ParseEpisodeFilter("2026-01-01-2026-06-30;2026-12-01-")
	if err != nil {
		t.Fatalf("ParseEpisodeFilter date: %v", err)
	}
	if !dateFilter.Match(automation.ParseEpisode("Show 2026-03-15")) ||
		dateFilter.Match(automation.ParseEpisode("Show 2026-08-01")) ||
		!dateFilter.Match(automation.ParseEpisode("Show 2026.12.25")) {
		t.Fatal("date filter match mismatch")
	}

	emptyFilter, err := automation.ParseEpisodeFilter("   ")
	if err != nil || emptyFilter.IsActive() || !emptyFilter.Match(automation.ParseEpisode("No Episode Movie")) {
		t.Fatalf("empty filter mismatch: active=%v err=%v", emptyFilter.IsActive(), err)
	}

	for _, bad := range []string{
		"12-5",
		"S02E05-S01E01",
		"1-12;;15",
		"1-12;",
		"badtoken",
		"2026-02-30",
		"2026-12-25-2026-01-01",
		"1-12\x00",
	} {
		if _, err := automation.ParseEpisodeFilter(bad); !errors.Is(err, automation.ErrInvalidArgument) {
			t.Fatalf("ParseEpisodeFilter(%q) err = %v, want ErrInvalidArgument", bad, err)
		}
	}
}

func FuzzParseEpisode(f *testing.F) {
	seeds := []string{
		"Show.S01E02-E05.1080p.WEB-DL",
		"Series 1x02 720p",
		"Daily.2026-12-25.x265",
		"[SubsPlease] Frieren - 05v2 (1080p) [12345678].mkv",
		"动画 第05-07话 [2160p][10bit]",
		"Movie (2026) 4K 2160p x265 10bit",
		"S01E01-E9999",
		"",
		"---[[[]]]第集",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, title string) {
		ep := automation.ParseEpisode(title)
		if len(ep.Keys) > 51 {
			t.Fatalf("excessive expanded episode keys: %d for %q", len(ep.Keys), title)
		}
		for _, k := range ep.Keys {
			if k == "" {
				t.Fatalf("empty episode key for %q", title)
			}
		}
	})
}
