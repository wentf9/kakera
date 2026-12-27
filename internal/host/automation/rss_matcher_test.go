package automation_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/internal/host/automation"
)

func TestCompileRSSRule_ValidationAndFields(t *testing.T) {
	t.Parallel()
	if f, err := automation.ParseRSSMatchFieldInput("categories"); err != nil || f != automation.RSSMatchFieldCategory {
		t.Fatalf("ParseRSSMatchFieldInput(categories) = (%v, %v)", f, err)
	}
	if _, err := automation.CompileRSSRule(automation.RSSRule{IncludeRegex: strings.Repeat("a", automation.MaxRSSRuleRegexBytes+1)}); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("overlong regex err = %v, want ErrInvalidArgument", err)
	}
	if _, err := automation.CompileRSSRule(automation.RSSRule{IncludeRegex: "[unclosed"}); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("invalid regex err = %v, want ErrInvalidArgument", err)
	}
	if _, err := automation.CompileRSSRule(automation.RSSRule{MinSizeBytes: 200, MaxSizeBytes: 100}); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("min > max err = %v, want ErrInvalidArgument", err)
	}
	if _, err := automation.CompileRSSRule(automation.RSSRule{EpisodeFilter: "12-5"}); !errors.Is(err, automation.ErrInvalidArgument) {
		t.Fatalf("bad episode_filter err = %v, want ErrInvalidArgument", err)
	}
}

func TestEvaluateFeedItems_PriorityStopOnMatchQuotaAndSmartEpisode(t *testing.T) {
	t.Parallel()
	rLowPrio, err := automation.CompileRSSRule(automation.RSSRule{
		ID: "r2", Name: "Fallback", Enabled: true, Priority: 20,
		IncludeRegex: "frieren|meshi", MatchFields: []automation.RSSMatchField{automation.RSSMatchFieldTitle},
		Category: "anime-fallback", Tags: []string{"fallback"}, StopOnMatch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	rHighPrio, err := automation.CompileRSSRule(automation.RSSRule{
		ID: "r1", Name: "Primary", Enabled: true, Priority: 10,
		IncludeRegex: "frieren", ExcludeRegex: "cam|ts",
		MatchFields:         []automation.RSSMatchField{automation.RSSMatchFieldTitle, automation.RSSMatchFieldDescription, automation.RSSMatchFieldCategory, automation.RSSMatchFieldLink},
		MinSizeBytes:        100,
		MaxSizeBytes:        1000,
		EpisodeFilter:       "1-12",
		SmartEpisode:        true,
		Category:            "",
		Tags:                []string{"1080p"},
		StopOnMatch:         true,
		MaxDownloadsPerPoll: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	rFallthrough, err := automation.CompileRSSRule(automation.RSSRule{
		ID: "r0", Name: "NonStopping", Enabled: true, Priority: 5,
		IncludeRegex: "meshi", SmartEpisode: true, StopOnMatch: false, MaxDownloadsPerPoll: 1,
		Category: "anime-first", Tags: []string{"sub"},
	})
	if err != nil {
		t.Fatal(err)
	}

	items := []automation.RSSFeedItem{
		{Title: "[SubsPlease] Frieren - 05 (1080p)", SizeBytes: 500, LinkHash: "h1"},
		{Title: "[OtherGroup] Frieren - 05 (1080p)", SizeBytes: 500, LinkHash: "h2"},  // smart_episode dup on r1 (stop_on_match=true)
		{Title: "[SubsPlease] Frieren - 06 CAM", SizeBytes: 500, LinkHash: "h3"},      // excluded by r1, matches r2
		{Title: "[SubsPlease] Frieren - 07 (1080p)", SizeBytes: 500, LinkHash: "h4"},  // quota_exceeded on r1 (stop_on_match=true)
		{Title: "[SubsPlease] Frieren - 20 (1080p)", SizeBytes: 500, LinkHash: "h5"},  // episode_mismatch on r1, matches r2
		{Title: "[SubA] Meshi - 01 (1080p)", SizeBytes: 500, LinkHash: "h6"},          // matches r0 (uses r0 quota=1)
		{Title: "[SubA] Meshi - 02 (1080p)", SizeBytes: 500, LinkHash: "h7"},          // r0 quota_exceeded but stop_on_match=false -> falls through to r2!
		{Title: "[SubsPlease] Frieren - 08 (1080p)", SizeBytes: 50, LinkHash: "h8"},   // below min size on r1 -> falls through to r2
		{Title: "[SubsPlease] Frieren - 09 (1080p)", SizeBytes: 2000, LinkHash: "h9"}, // above max size on r1 -> falls through to r2
	}

	decs, err := automation.EvaluateFeedItems(
		[]*automation.CompiledRSSRule{rLowPrio, rHighPrio, rFallthrough},
		items, "feed-1", "default-anime", []string{"pt"}, automation.RSSEvalOptions{},
	)
	if err != nil {
		t.Fatalf("EvaluateFeedItems: %v", err)
	}
	if !decs[0].Matched || decs[0].MatchedRule.Rule.ID != "r1" || decs[0].Category != "default-anime" || !slices.Equal(decs[0].Tags, []string{"1080p", "pt"}) {
		t.Fatalf("dec[0] mismatch: %+v", decs[0])
	}
	if decs[1].Matched || decs[1].DedupStatus != "episode_dup" || decs[1].MatchedRule.Rule.ID != "r1" {
		t.Fatalf("dec[1] expected episode_dup stopped at r1, got %+v", decs[1])
	}
	if !decs[2].Matched || decs[2].MatchedRule.Rule.ID != "r2" {
		t.Fatalf("dec[2] expected fallback to r2, got %+v", decs[2])
	}
	if decs[3].Matched || !decs[3].QuotaExceeded || decs[3].Reason != "quota_exceeded" {
		t.Fatalf("dec[3] expected quota_exceeded stopped at r1, got %+v", decs[3])
	}
	if !decs[4].Matched || decs[4].MatchedRule.Rule.ID != "r2" {
		t.Fatalf("dec[4] expected episode_mismatch on r1 -> fallback to r2, got %+v", decs[4])
	}
	if !decs[5].Matched || decs[5].MatchedRule.Rule.ID != "r0" {
		t.Fatalf("dec[5] expected r0, got %+v", decs[5])
	}
	if !decs[6].Matched || decs[6].MatchedRule.Rule.ID != "r2" {
		t.Fatalf("dec[6] expected stop_on_match=false fallthrough from r0 to r2, got %+v", decs[6])
	}
	if !decs[7].Matched || decs[7].MatchedRule.Rule.ID != "r2" || !decs[8].Matched || decs[8].MatchedRule.Rule.ID != "r2" {
		t.Fatalf("size-bound non-matches on r1 should fall through to r2: dec7=%+v dec8=%+v", decs[7], decs[8])
	}
}

func TestEvaluateFeedItems_TagMergeOverflowPrioritizesRuleTags(t *testing.T) {
	t.Parallel()
	ruleTags := make([]string, 0, 40)
	defaultTags := make([]string, 0, 40)
	for i := range 40 {
		ruleTags = append(ruleTags, "rule-"+string(rune('a'+i/26))+string(rune('a'+i%26)))
		defaultTags = append(defaultTags, "def-"+string(rune('a'+i/26))+string(rune('a'+i%26)))
	}
	compiled, err := automation.CompileRSSRule(automation.RSSRule{
		ID: "r-tags", Name: "TagOverflow", Enabled: true, IncludeRegex: "Item",
		Tags: ruleTags, StopOnMatch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	decs, err := automation.EvaluateFeedItems(
		[]*automation.CompiledRSSRule{compiled},
		[]automation.RSSFeedItem{{Title: "Item 1", LinkHash: "lh1"}},
		"f1", "", defaultTags, automation.RSSEvalOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if !decs[0].Matched || len(decs[0].Tags) != 64 {
		t.Fatalf("expected 64 capped tags, got matched=%v len=%d", decs[0].Matched, len(decs[0].Tags))
	}
	for _, rt := range ruleTags {
		if !slices.Contains(decs[0].Tags, rt) {
			t.Fatalf("rule tag %q dropped on merge overflow", rt)
		}
	}
}
