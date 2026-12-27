package config_test

import (
	"encoding/json/jsontext"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/internal/host/config"
)

func TestAutomation_Defaults(t *testing.T) {
	defer goleak.VerifyNone(t)

	cfg := config.DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate(): %v", err)
	}
	a := cfg.Automation
	if a.Enabled || a.Watch.Enabled || a.RSS.Enabled {
		t.Fatalf("automation toggles should default to false: %+v", a)
	}
	if a.Watch.PollInterval.Std() != 10*time.Second ||
		a.Watch.SettleDelay.Std() != 2*time.Second ||
		a.Watch.MaxFileSize.Bytes() != 10<<20 ||
		len(a.Watch.Dirs) != 0 {
		t.Fatalf("unexpected default WatchConfig: %+v", a.Watch)
	}
	if a.RSS.DefaultInterval.Std() != 15*time.Minute ||
		a.RSS.MinInterval.Std() != time.Minute ||
		a.RSS.FetchTimeout.Std() != 30*time.Second ||
		a.RSS.MaxFeedBytes.Bytes() != 4<<20 ||
		a.RSS.MaxConcurrentFetches != 3 ||
		a.RSS.MaxItemsPerFeed != 200 ||
		a.RSS.SeenRetentionDays != 90 {
		t.Fatalf("unexpected default RSSConfig: %+v", a.RSS)
	}
}

func TestAutomation_YAMLAndDefaultsForWatchDir(t *testing.T) {
	defer goleak.VerifyNone(t)

	const doc = `
automation:
  enabled: true
  watch:
    enabled: true
    poll_interval: "5s"
    settle_delay: "0s"
    max_file_size: "32M"
    dirs:
      - id: "minimal_1"
        path: "/watch/minimal"
      - id: "full-2.0"
        path: "/watch/full"
        enabled: false
        recursive: true
        map_subdirs_to_category: true
        auto_create_category: true
        category: "movies/4k"
        tags: ["pt", "4k", "pt"]
        save_dir: "/downloads/movies"
        paused: true
        on_success: "DELETE"
        on_error: "Move"
        patterns: [".TORRENT", ".magnet", ".torrent"]
  rss:
    enabled: true
    default_interval: "1m"
    min_interval: "30s"
    fetch_timeout: "1s"
    max_feed_bytes: "16M"
    max_concurrent_fetches: 16
    max_items_per_feed: 2000
    seen_retention_days: 3650
`
	cfg, err := config.LoadFromReader(strings.NewReader(doc), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}
	if !cfg.Automation.Enabled || !cfg.Automation.Watch.Enabled || !cfg.Automation.RSS.Enabled {
		t.Fatalf("enabled flags not applied: %+v", cfg.Automation)
	}
	if cfg.Automation.Watch.PollInterval.Std() != 5*time.Second ||
		cfg.Automation.Watch.SettleDelay.Std() != 0 ||
		cfg.Automation.Watch.MaxFileSize.Bytes() != 32<<20 {
		t.Fatalf("watch scalars mismatch: %+v", cfg.Automation.Watch)
	}
	if len(cfg.Automation.Watch.Dirs) != 2 {
		t.Fatalf("watch dirs len = %d, want 2", len(cfg.Automation.Watch.Dirs))
	}

	d0 := cfg.Automation.Watch.Dirs[0]
	if d0.ID != "minimal_1" || d0.Path != "/watch/minimal" || !d0.Enabled ||
		d0.OnSuccess != "rename" || d0.OnError != "rename" ||
		!slices.Equal(d0.Patterns, config.DefaultWatchDirPatterns()) {
		t.Fatalf("minimal watch dir defaults mismatch: %+v", d0)
	}

	d1 := cfg.Automation.Watch.Dirs[1]
	if d1.ID != "full-2.0" || d1.Path != "/watch/full" || d1.Enabled ||
		!d1.Recursive || !d1.MapSubdirsToCategory || !d1.AutoCreateCategory ||
		d1.Category != "movies/4k" || !slices.Equal(d1.Tags, []string{"pt", "4k"}) ||
		d1.SaveDir != "/downloads/movies" || !d1.Paused ||
		d1.OnSuccess != "delete" || d1.OnError != "move" ||
		!slices.Equal(d1.Patterns, []string{".torrent", ".magnet"}) {
		t.Fatalf("full watch dir mismatch: %+v", d1)
	}

	if cfg.Automation.RSS.DefaultInterval.Std() != time.Minute ||
		cfg.Automation.RSS.MinInterval.Std() != 30*time.Second ||
		cfg.Automation.RSS.FetchTimeout.Std() != time.Second ||
		cfg.Automation.RSS.MaxFeedBytes.Bytes() != 16<<20 ||
		cfg.Automation.RSS.MaxConcurrentFetches != 16 ||
		cfg.Automation.RSS.MaxItemsPerFeed != 2000 ||
		cfg.Automation.RSS.SeenRetentionDays != 3650 {
		t.Fatalf("rss boundary values mismatch: %+v", cfg.Automation.RSS)
	}
}

func TestAutomation_EnvOverridesAndSparseParity(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := fakeEnv{
		config.EnvAutomationEnabled:                 "true",
		config.EnvAutomationWatchEnabled:            "true",
		config.EnvAutomationWatchPollInterval:       "20s",
		config.EnvAutomationWatchSettleDelay:        "0s",
		config.EnvAutomationWatchMaxFileSize:        "24M",
		config.EnvAutomationRSSEnabled:              "true",
		config.EnvAutomationRSSDefaultInterval:      "30m",
		config.EnvAutomationRSSMinInterval:          "2m",
		config.EnvAutomationRSSFetchTimeout:         "15s",
		config.EnvAutomationRSSMaxFeedBytes:         "8M",
		config.EnvAutomationRSSMaxConcurrentFetches: "5",
		config.EnvAutomationRSSMaxItemsPerFeed:      "300",
		config.EnvAutomationRSSSeenRetentionDays:    "180",
	}

	directCfg, err := config.LoadFromEnv(env)
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	envLayer, envDL, err := config.ParseEnvToSparse(env)
	if err != nil {
		t.Fatalf("ParseEnvToSparse: %v", err)
	}
	if envLayer.Len() != 13 {
		t.Fatalf("envLayer.Len() = %d, want 13 (keys=%v)", envLayer.Len(), envLayer.Keys())
	}
	resolved, err := config.ResolveLayers(config.LayerStack{Env: envLayer, EnvDownload: envDL})
	if err != nil {
		t.Fatalf("ResolveLayers(env): %v", err)
	}

	for _, cfg := range []*config.Config{directCfg, resolved.Config} {
		a := cfg.Automation
		if !a.Enabled || !a.Watch.Enabled || !a.RSS.Enabled ||
			a.Watch.PollInterval.Std() != 20*time.Second ||
			a.Watch.SettleDelay.Std() != 0 ||
			a.Watch.MaxFileSize.Bytes() != 24<<20 ||
			a.RSS.DefaultInterval.Std() != 30*time.Minute ||
			a.RSS.MinInterval.Std() != 2*time.Minute ||
			a.RSS.FetchTimeout.Std() != 15*time.Second ||
			a.RSS.MaxFeedBytes.Bytes() != 8<<20 ||
			a.RSS.MaxConcurrentFetches != 5 ||
			a.RSS.MaxItemsPerFeed != 300 ||
			a.RSS.SeenRetentionDays != 180 {
			t.Fatalf("env config mismatch: %+v", a)
		}
	}

	for _, key := range envLayer.Keys() {
		if got := resolved.Sources[key]; got != config.SourceEnv {
			t.Errorf("source[%q] = %s, want env", key, got)
		}
	}
	if got := resolved.Sources["automation.watch.dirs"]; got != config.SourceDefault {
		t.Errorf("source[automation.watch.dirs] = %s, want default", got)
	}
}

func TestAutomation_EnvParseErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	badCases := []struct {
		key, val string
	}{
		{config.EnvAutomationEnabled, "notabool"},
		{config.EnvAutomationWatchPollInterval, "notadur"},
		{config.EnvAutomationWatchMaxFileSize, "notabytesize"},
		{config.EnvAutomationRSSMaxConcurrentFetches, "abc"},
		{config.EnvAutomationEnabled, "true\n"},
		{config.EnvAutomationRSSFetchTimeout, "5s\x00"},
	}
	for _, tc := range badCases {
		env := fakeEnv{tc.key: tc.val}
		if _, err := config.LoadFromEnv(env); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("LoadFromEnv(%s=%q) err = %v, want ErrInvalidConfig", tc.key, tc.val, err)
		}
		if _, _, err := config.ParseEnvToSparse(env); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("ParseEnvToSparse(%s=%q) err = %v, want ErrInvalidConfig", tc.key, tc.val, err)
		}
	}
}

func TestAutomation_SparseDBTierRestrictionsAndPatching(t *testing.T) {
	defer goleak.VerifyNone(t)

	// automation.watch.dirs is Tier 1 -> DB layer must reject it.
	if _, err := config.DecodeDBSparse(map[string]string{
		"automation.watch.dirs": `[{"id":"w1","path":"/watch/1"}]`,
	}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("DecodeDBSparse(automation.watch.dirs) err = %v, want ErrInvalidConfig", err)
	}

	// Tier 2 automation keys succeed in DB layer, and watch.dirs succeeds in Runtime layer.
	dbLayer, err := config.DecodeDBSparse(map[string]string{
		"automation.enabled":                    "true",
		"automation.watch.enabled":              "true",
		"automation.watch.poll_interval":        `"3s"`,
		"automation.watch.settle_delay":         `"0s"`,
		"automation.watch.max_file_size":        `"8M"`,
		"automation.rss.enabled":                "true",
		"automation.rss.default_interval":       `"5m"`,
		"automation.rss.min_interval":           `"45s"`,
		"automation.rss.fetch_timeout":          `"10s"`,
		"automation.rss.max_feed_bytes":         `"2M"`,
		"automation.rss.max_concurrent_fetches": "4",
		"automation.rss.max_items_per_feed":     "100",
		"automation.rss.seen_retention_days":    "30",
	})
	if err != nil {
		t.Fatalf("DecodeDBSparse(tier2 automation): %v", err)
	}
	rtLayer := config.NewSparseLayer()
	if err := rtLayer.Set("automation.watch.dirs", jsontext.Value(`[{"id":"nas","path":"/nas/watch","category":"anime","tags":["pt"]}]`)); err != nil {
		t.Fatalf("rtLayer.Set: %v", err)
	}
	resolved, err := config.ResolveLayers(config.LayerStack{DB: dbLayer, Runtime: rtLayer})
	if err != nil {
		t.Fatalf("ResolveLayers: %v", err)
	}
	if resolved.Sources["automation.enabled"] != config.SourceDB ||
		resolved.Sources["automation.watch.dirs"] != config.SourceRuntime {
		t.Fatalf("unexpected sources: enabled=%s dirs=%s", resolved.Sources["automation.enabled"], resolved.Sources["automation.watch.dirs"])
	}
	if len(resolved.Config.Automation.Watch.Dirs) != 1 || resolved.Config.Automation.Watch.Dirs[0].ID != "nas" {
		t.Fatalf("unexpected resolved dirs: %+v", resolved.Config.Automation.Watch.Dirs)
	}

	// Clearing dirs with [] works cleanly.
	clearLayer := config.NewSparseLayer()
	if err := clearLayer.Set("automation.watch.dirs", jsontext.Value(`[]`)); err != nil {
		t.Fatalf("clearLayer.Set: %v", err)
	}
	cleared, err := config.ResolveLayers(config.LayerStack{YAML: rtLayer, Runtime: clearLayer})
	if err != nil {
		t.Fatalf("ResolveLayers(clear dirs): %v", err)
	}
	if len(cleared.Config.Automation.Watch.Dirs) != 0 {
		t.Fatalf("expected cleared dirs, got %+v", cleared.Config.Automation.Watch.Dirs)
	}
}

func TestAutomation_ValidationRejectsInvalidConfigs(t *testing.T) {
	defer goleak.VerifyNone(t)

	makeValidWatchDir := func() config.WatchDirConfig {
		return config.WatchDirConfig{
			ID:        "main",
			Path:      "/watch/main",
			Enabled:   true,
			OnSuccess: "rename",
			OnError:   "rename",
			Patterns:  []string{".torrent"},
		}
	}

	cases := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{
			name: "watch poll_interval below 1s",
			mutate: func(c *config.Config) {
				c.Automation.Watch.PollInterval = algebraic.FromStdDuration(500 * time.Millisecond)
			},
		},
		{
			name: "watch settle_delay negative",
			mutate: func(c *config.Config) {
				c.Automation.Watch.SettleDelay = algebraic.FromStdDuration(-time.Second)
			},
		},
		{
			name: "watch max_file_size zero",
			mutate: func(c *config.Config) {
				sz, _ := option.NewByteSize(0)
				c.Automation.Watch.MaxFileSize = sz
			},
		},
		{
			name: "watch max_file_size exceeds 32MiB",
			mutate: func(c *config.Config) {
				sz, _ := option.NewByteSize(32<<20 + 1)
				c.Automation.Watch.MaxFileSize = sz
			},
		},
		{
			name: "watch dir empty id",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.ID = ""
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir invalid slug chars in id",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.ID = "bad/id"
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir reserved dotdot id",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.ID = ".."
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir duplicate id",
			mutate: func(c *config.Config) {
				d1 := makeValidWatchDir()
				d2 := makeValidWatchDir()
				d2.Path = "/watch/other"
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d1, d2}
			},
		},
		{
			name: "watch dir empty path",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.Path = "   "
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir control char in path",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.Path = "/watch/bad\npath"
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir duplicate normalized path",
			mutate: func(c *config.Config) {
				d1 := makeValidWatchDir()
				d1.Path = "/watch/main/"
				d2 := makeValidWatchDir()
				d2.ID = "second"
				d2.Path = "/watch//main/."
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d1, d2}
			},
		},
		{
			name: "watch dir invalid category",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.Category = "movies/../escape"
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir invalid tag with comma",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.Tags = []string{"bad,tag"}
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir invalid on_success",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.OnSuccess = "archive"
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir invalid on_error delete forbidden",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.OnError = "delete"
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir empty patterns",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.Patterns = nil
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir pattern without leading dot",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.Patterns = []string{"torrent"}
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir pattern bare dot",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.Patterns = []string{"."}
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir pattern with path separator",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.Patterns = []string{".a/b"}
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "watch dir whitespace save_dir",
			mutate: func(c *config.Config) {
				d := makeValidWatchDir()
				d.SaveDir = "   "
				c.Automation.Watch.Dirs = []config.WatchDirConfig{d}
			},
		},
		{
			name: "rss min_interval below 30s",
			mutate: func(c *config.Config) {
				c.Automation.RSS.MinInterval = algebraic.FromStdDuration(29 * time.Second)
			},
		},
		{
			name: "rss default_interval below 1m",
			mutate: func(c *config.Config) {
				c.Automation.RSS.DefaultInterval = algebraic.FromStdDuration(45 * time.Second)
				c.Automation.RSS.MinInterval = algebraic.FromStdDuration(30 * time.Second)
			},
		},
		{
			name: "rss default_interval less than min_interval",
			mutate: func(c *config.Config) {
				c.Automation.RSS.DefaultInterval = algebraic.FromStdDuration(2 * time.Minute)
				c.Automation.RSS.MinInterval = algebraic.FromStdDuration(5 * time.Minute)
			},
		},
		{
			name: "rss fetch_timeout below 1s",
			mutate: func(c *config.Config) {
				c.Automation.RSS.FetchTimeout = algebraic.FromStdDuration(500 * time.Millisecond)
			},
		},
		{
			name: "rss max_feed_bytes zero",
			mutate: func(c *config.Config) {
				sz, _ := option.NewByteSize(0)
				c.Automation.RSS.MaxFeedBytes = sz
			},
		},
		{
			name: "rss max_feed_bytes exceeds 16MiB",
			mutate: func(c *config.Config) {
				sz, _ := option.NewByteSize(16<<20 + 1)
				c.Automation.RSS.MaxFeedBytes = sz
			},
		},
		{
			name: "rss max_concurrent_fetches below 1",
			mutate: func(c *config.Config) {
				c.Automation.RSS.MaxConcurrentFetches = 0
			},
		},
		{
			name: "rss max_concurrent_fetches above 16",
			mutate: func(c *config.Config) {
				c.Automation.RSS.MaxConcurrentFetches = 17
			},
		},
		{
			name: "rss max_items_per_feed below 1",
			mutate: func(c *config.Config) {
				c.Automation.RSS.MaxItemsPerFeed = 0
			},
		},
		{
			name: "rss max_items_per_feed above 2000",
			mutate: func(c *config.Config) {
				c.Automation.RSS.MaxItemsPerFeed = 2001
			},
		},
		{
			name: "rss seen_retention_days below 1",
			mutate: func(c *config.Config) {
				c.Automation.RSS.SeenRetentionDays = 0
			},
		},
		{
			name: "rss seen_retention_days above 3650",
			mutate: func(c *config.Config) {
				c.Automation.RSS.SeenRetentionDays = 3651
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			tc.mutate(cfg)
			if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("Validate() err = %v, want ErrInvalidConfig", err)
			}
		})
	}
}

func TestAutomation_YAMLNonClearableByteSizeStrings(t *testing.T) {
	defer goleak.VerifyNone(t)

	const doc = `
automation:
  watch:
    max_file_size: ""
  rss:
    max_feed_bytes: ""
`
	layer, _, err := config.ParseYAMLBytesToSparse([]byte(doc))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse: %v", err)
	}
	if layer.Has("automation.watch.max_file_size") || layer.Has("automation.rss.max_feed_bytes") {
		t.Fatalf("empty ByteSize YAML strings should not be emitted into sparse layer: %v", layer.Keys())
	}
	resolved, err := config.ResolveLayers(config.LayerStack{YAML: layer})
	if err != nil {
		t.Fatalf("ResolveLayers: %v", err)
	}
	if resolved.Config.Automation.Watch.MaxFileSize.Bytes() != 10<<20 ||
		resolved.Config.Automation.RSS.MaxFeedBytes.Bytes() != 4<<20 {
		t.Fatalf("defaults lost on empty YAML ByteSize strings: %+v", resolved.Config.Automation)
	}
}
