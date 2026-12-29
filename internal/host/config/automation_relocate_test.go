package config_test

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
	"github.com/wentf9/kakera/internal/host/automation"
	"github.com/wentf9/kakera/internal/host/config"
)

func TestAutomationRelocate_Defaults(t *testing.T) {
	defer goleak.VerifyNone(t)

	cfg := config.DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate(): %v", err)
	}
	r := cfg.Automation.Relocate
	if r.Enabled {
		t.Fatalf("relocate.enabled should default to false")
	}
	if r.PollInterval.Std() != 15*time.Second ||
		r.EventDebounce.Std() != 2*time.Second ||
		r.SettleDelay.Std() != 0 ||
		r.HTTPTimeout.Std() != 15*time.Second ||
		r.MaxResponseBytes.Bytes() != 4<<20 ||
		r.HistoryRetentionDays != 90 ||
		len(r.Rules) != 0 {
		t.Fatalf("unexpected default RelocateConfig: %+v", r)
	}
}

func TestAutomationRelocate_YAMLAllLocatorTypesAndWindowsFlavor(t *testing.T) {
	defer goleak.VerifyNone(t)

	const posixDoc = `
automation:
  enabled: true
  relocate:
    enabled: true
    poll_interval: "30s"
    event_debounce: "5s"
    settle_delay: "10s"
    http_timeout: "20s"
    max_response_bytes: "8M"
    history_retention_days: 180
    rules:
      - id: "media-pipeline"
        enabled: true
        match:
          source_prefixes: ["/downloads/completed"]
          protocols: ["bt"]
          states: ["seeding", "error:not_found"]
          categories: ["movies"]
          tags: ["4k"]
        source_check: "any_missing"
        verify_mode: "auto"
        settle_delay: "3s"
        locators:
          - type: "path_rewrite"
            from_prefix: "/downloads/completed"
            to_prefix: "/data/media"
          - type: "http_json"
            scope: "pass"
            method: "POST"
            url: "https://api.example.local/v1/transfers"
            headers:
              Authorization: "Bearer inline-token-xyz"
              Accept: "application/json"
            header_env:
              X-Api-Key: "KAKERA_RELOCATE_SECRET_API"
            query:
              limit: "50"
            query_env:
              apikey: "KAKERA_RELOCATE_SECRET_QRY"
            body_json:
              kind: "done"
              limit: 50
            timeout: "10s"
            max_response_bytes: 2097152
            max_requests_per_pass: 25
            allow_redirects: true
            extract_spec:
              ok_path: "code"
              ok_equals: 200
              items_path: "data"
              skip_if_non_empty: ["error"]
              require_equals:
                status: "done"
              ignore_case: true
              extract:
                - path: "destination"
                - path: "message"
                  regex: 'moved to \[([^\]]+)\]\((.+)\)$'
                  template: "${1}"
                  subpath_template: "${2}"
                  emit_base_also: true
            path_maps:
              - from: "/remote"
                to: "/data/media"
            allowed_roots: ["/data/media"]
            strip_file_suffixes: true
          - type: "file_json"
            path: "/data/manifests/moves.jsonl"
            format: "ndjson"
            max_bytes: 1048576
            max_lines: 500
            extract_spec:
              extract:
                - path: "dest"
            allowed_roots: ["/data/media"]
          - type: "local_scan"
            roots: ["/data/media"]
            max_depth: 4
            ignore_dirs: ["@eaDir", ".git"]
        action:
          auto_resume: true
          resume: false
          dry_run: true
`
	cfg, err := config.LoadFromReader(strings.NewReader(posixDoc), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(posixDoc): %v", err)
	}
	rel := cfg.Automation.Relocate
	if !rel.Enabled ||
		rel.PollInterval.Std() != 30*time.Second ||
		rel.EventDebounce.Std() != 5*time.Second ||
		rel.SettleDelay.Std() != 10*time.Second ||
		rel.HTTPTimeout.Std() != 20*time.Second ||
		rel.MaxResponseBytes.Bytes() != 8<<20 ||
		rel.HistoryRetentionDays != 180 ||
		len(rel.Rules) != 1 {
		t.Fatalf("unexpected POSIX relocate config: %+v", rel)
	}
	rule := rel.Rules[0]
	if rule.ID != "media-pipeline" || len(rule.Locators) != 4 || !rule.Action.DryRun ||
		rule.Action.Resume == nil || *rule.Action.Resume {
		t.Fatalf("unexpected parsed rule: %+v", rule)
	}

	// Windows-flavored rule validates cleanly on any host OS.
	const winDoc = `
automation:
  relocate:
    rules:
      - id: "win-rule"
        match:
          source_prefixes: ['C:\Downloads\Done']
        locators:
          - type: "http_json"
            url: "https://api.example.local/v1/moves"
            extract_spec:
              extract:
                - path: "dst"
            path_maps:
              - from: "/virtual"
                to: 'D:\Media'
          - type: "local_scan"
            roots: ['D:\Media']
`
	winCfg, err := config.LoadFromReader(strings.NewReader(winDoc), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(winDoc): %v", err)
	}
	if len(winCfg.Automation.Relocate.Rules) != 1 || winCfg.Automation.Relocate.Rules[0].ID != "win-rule" {
		t.Fatalf("unexpected Windows relocate config: %+v", winCfg.Automation.Relocate)
	}
}

func TestAutomationRelocate_EnvOverridesAndSparseParity(t *testing.T) {
	defer goleak.VerifyNone(t)

	env := fakeEnv{
		config.EnvAutomationRelocateEnabled:              "true",
		config.EnvAutomationRelocatePollInterval:         "1m",
		config.EnvAutomationRelocateEventDebounce:        "0s",
		config.EnvAutomationRelocateSettleDelay:          "30s",
		config.EnvAutomationRelocateHTTPTimeout:          "45s",
		config.EnvAutomationRelocateMaxResponseBytes:     "12M",
		config.EnvAutomationRelocateHistoryRetentionDays: "365",
	}
	directCfg, err := config.LoadFromEnv(env)
	if err != nil {
		t.Fatalf("LoadFromEnv: %v", err)
	}
	envLayer, err := config.ParseEnvToSparse(env)
	if err != nil {
		t.Fatalf("ParseEnvToSparse: %v", err)
	}
	if envLayer.Len() != 7 {
		t.Fatalf("envLayer.Len() = %d, want 7 (%v)", envLayer.Len(), envLayer.Keys())
	}
	resolved, err := config.ResolveLayers(config.LayerStack{Env: envLayer})
	if err != nil {
		t.Fatalf("ResolveLayers(env): %v", err)
	}
	for _, cfg := range []*config.Config{directCfg, resolved.Config} {
		r := cfg.Automation.Relocate
		if !r.Enabled ||
			r.PollInterval.Std() != time.Minute ||
			r.EventDebounce.Std() != 0 ||
			r.SettleDelay.Std() != 30*time.Second ||
			r.HTTPTimeout.Std() != 45*time.Second ||
			r.MaxResponseBytes.Bytes() != 12<<20 ||
			r.HistoryRetentionDays != 365 {
			t.Fatalf("relocate env mismatch: %+v", r)
		}
	}
	for _, k := range envLayer.Keys() {
		if resolved.Sources[k] != config.SourceEnv {
			t.Errorf("source[%q] = %s, want env", k, resolved.Sources[k])
		}
	}
	if resolved.Sources["automation.relocate.rules"] != config.SourceDefault {
		t.Errorf("source[automation.relocate.rules] = %s, want default", resolved.Sources["automation.relocate.rules"])
	}

	for _, tc := range []struct{ key, val string }{
		{config.EnvAutomationRelocateEnabled, "notabool"},
		{config.EnvAutomationRelocatePollInterval, "bad"},
		{config.EnvAutomationRelocateEventDebounce, "bad\n"},
		{config.EnvAutomationRelocateMaxResponseBytes, "notabytesize"},
		{config.EnvAutomationRelocateHistoryRetentionDays, "abc"},
	} {
		if _, err := config.ParseEnvToSparse(fakeEnv{tc.key: tc.val}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("ParseEnvToSparse(%s=%q) err = %v, want ErrInvalidConfig", tc.key, tc.val, err)
		}
	}
}

func TestAutomationRelocate_Tier2DBPersistenceAndNonClearableByteSize(t *testing.T) {
	defer goleak.VerifyNone(t)

	rulesJSON := `[{"id":"db-rule","match":{"categories":["movies"]},"locators":[{"type":"local_scan","roots":["/data/movies"]}]}]`
	dbLayer, err := config.DecodeDBSparse(map[string]string{
		"automation.relocate.enabled":                "true",
		"automation.relocate.poll_interval":          `"20s"`,
		"automation.relocate.event_debounce":         `"3s"`,
		"automation.relocate.settle_delay":           `"5s"`,
		"automation.relocate.http_timeout":           `"25s"`,
		"automation.relocate.max_response_bytes":     `"6M"`,
		"automation.relocate.history_retention_days": "120",
		"automation.relocate.rules":                  rulesJSON,
	})
	if err != nil {
		t.Fatalf("DecodeDBSparse(tier2 relocate): %v", err)
	}
	encoded, err := config.EncodeDBSparse(dbLayer)
	if err != nil {
		t.Fatalf("EncodeDBSparse: %v", err)
	}
	if len(encoded) != 8 {
		t.Fatalf("EncodeDBSparse len = %d, want 8", len(encoded))
	}
	resolved, err := config.ResolveLayers(config.LayerStack{DB: dbLayer})
	if err != nil {
		t.Fatalf("ResolveLayers(DB): %v", err)
	}
	if resolved.Sources["automation.relocate.rules"] != config.SourceDB ||
		len(resolved.Config.Automation.Relocate.Rules) != 1 ||
		resolved.Config.Automation.Relocate.Rules[0].ID != "db-rule" {
		t.Fatalf("unexpected DB-persisted relocate rules: src=%s rules=%+v",
			resolved.Sources["automation.relocate.rules"], resolved.Config.Automation.Relocate.Rules)
	}

	// Empty max_response_bytes in YAML must be ignored as non-clearable.
	yamlLayer, err := config.ParseYAMLBytesToSparse([]byte("automation:\n  relocate:\n    max_response_bytes: \"\"\n"))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse(empty max_response_bytes): %v", err)
	}
	if yamlLayer.Has("automation.relocate.max_response_bytes") {
		t.Fatalf("empty YAML max_response_bytes should not be emitted into sparse layer")
	}

	// Strict YAML KnownFields rejects typos inside relocate rules.
	if _, err := config.ParseYAMLBytesToSparse([]byte(`
automation:
  relocate:
    rules:
      - id: "r1"
        bogus_field: true
        match:
          categories: ["movies"]
        locators:
          - type: "local_scan"
            roots: ["/data"]
`)); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("expected KnownFields error for unknown rule field, got %v", err)
	}
}

func TestAutomationRelocate_ValidationBoundsAndFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	validRule := func(id string) automation.RelocateRuleConfig {
		return automation.RelocateRuleConfig{
			ID:    id,
			Match: automation.RelocateMatchConfig{SourcePrefixes: []string{"/downloads"}},
			Locators: []automation.RelocateLocatorConfig{{
				Type:  automation.RelocateLocatorLocalScan,
				Roots: []string{"/data"},
			}},
		}
	}

	cases := []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"poll_interval_below_min", func(c *config.Config) {
			c.Automation.Relocate.PollInterval = algebraic.FromStdDuration(500 * time.Millisecond)
		}},
		{"poll_interval_above_max", func(c *config.Config) {
			c.Automation.Relocate.PollInterval = algebraic.FromStdDuration(24*time.Hour + time.Second)
		}},
		{"event_debounce_negative", func(c *config.Config) {
			c.Automation.Relocate.EventDebounce = algebraic.FromStdDuration(-time.Second)
		}},
		{"event_debounce_above_max", func(c *config.Config) {
			c.Automation.Relocate.EventDebounce = algebraic.FromStdDuration(5*time.Minute + time.Second)
		}},
		{"settle_delay_negative", func(c *config.Config) {
			c.Automation.Relocate.SettleDelay = algebraic.FromStdDuration(-time.Second)
		}},
		{"settle_delay_above_max", func(c *config.Config) {
			c.Automation.Relocate.SettleDelay = algebraic.FromStdDuration(10*time.Minute + time.Second)
		}},
		{"http_timeout_below_min", func(c *config.Config) {
			c.Automation.Relocate.HTTPTimeout = algebraic.FromStdDuration(500 * time.Millisecond)
		}},
		{"http_timeout_above_max", func(c *config.Config) {
			c.Automation.Relocate.HTTPTimeout = algebraic.FromStdDuration(5*time.Minute + time.Second)
		}},
		{"max_response_bytes_zero", func(c *config.Config) {
			sz, _ := option.NewByteSize(0)
			c.Automation.Relocate.MaxResponseBytes = sz
		}},
		{"max_response_bytes_above_max", func(c *config.Config) {
			sz, _ := option.NewByteSize(16<<20 + 1)
			c.Automation.Relocate.MaxResponseBytes = sz
		}},
		{"history_retention_days_below_min", func(c *config.Config) {
			c.Automation.Relocate.HistoryRetentionDays = 0
		}},
		{"history_retention_days_above_max", func(c *config.Config) {
			c.Automation.Relocate.HistoryRetentionDays = 3651
		}},
		{"too_many_rules", func(c *config.Config) {
			rules := make([]automation.RelocateRuleConfig, automation.MaxRelocateRules+1)
			for i := range rules {
				rules[i] = validRule(fmt.Sprintf("r-%d", i))
			}
			c.Automation.Relocate.Rules = rules
		}},
		{"duplicate_rule_id", func(c *config.Config) {
			c.Automation.Relocate.Rules = []automation.RelocateRuleConfig{validRule("dup"), validRule("dup")}
		}},
		{"bad_header_env_prefix", func(c *config.Config) {
			r := validRule("bad-env")
			r.Locators = []automation.RelocateLocatorConfig{{
				Type:         automation.RelocateLocatorHTTPJSON,
				URL:          "https://api.example.local/v1",
				HeaderEnv:    map[string]string{"Authorization": "AWS_SECRET_ACCESS_KEY"},
				ExtractSpec:  &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
				AllowedRoots: []string{"/data"},
			}}
			c.Automation.Relocate.Rules = []automation.RelocateRuleConfig{r}
		}},
		{"bad_regex_in_extract", func(c *config.Config) {
			r := validRule("bad-re")
			r.Locators = []automation.RelocateLocatorConfig{{
				Type: automation.RelocateLocatorHTTPJSON,
				URL:  "https://api.example.local/v1",
				ExtractSpec: &automation.RelocateJSONExtractSpec{
					Extract: []automation.RelocateJSONExtractEntry{{Path: "name", Regex: "[unclosed"}},
				},
				AllowedRoots: []string{"/data"},
			}}
			c.Automation.Relocate.Rules = []automation.RelocateRuleConfig{r}
		}},
		{"mixed_posix_and_windows_flavors", func(c *config.Config) {
			r := validRule("mixed")
			r.Match.SourcePrefixes = []string{"/downloads"}
			r.Locators = []automation.RelocateLocatorConfig{{
				Type:  automation.RelocateLocatorLocalScan,
				Roots: []string{`D:\Media`},
			}}
			c.Automation.Relocate.Rules = []automation.RelocateRuleConfig{r}
		}},
		{"pass_scope_task_placeholder", func(c *config.Config) {
			r := validRule("bad-pass")
			r.Locators = []automation.RelocateLocatorConfig{{
				Type:         automation.RelocateLocatorHTTPJSON,
				Scope:        automation.RelocateHTTPScopePass,
				URL:          "https://api.example.local/v1/{{task.id}}",
				ExtractSpec:  &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
				AllowedRoots: []string{"/data"},
			}}
			c.Automation.Relocate.Rules = []automation.RelocateRuleConfig{r}
		}},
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

func TestAutomationRelocate_RedactionCloneEqualityAndResolveRedactedPatch(t *testing.T) {
	defer goleak.VerifyNone(t)

	enabled := true
	strip := false
	depth := 4
	timeout := algebraic.FromStdDuration(10 * time.Second)
	settle := algebraic.FromStdDuration(5 * time.Second)
	orig := config.RelocateConfig{
		Enabled: true,
		Rules: []automation.RelocateRuleConfig{{
			ID:          "sync-1",
			Enabled:     &enabled,
			Match:       automation.RelocateMatchConfig{SourcePrefixes: []string{"/dl"}, Protocols: []task.Protocol{task.ProtocolBitTorrent}},
			SourceCheck: automation.RelocateSourceCheckAnyMissing,
			VerifyMode:  automation.RelocateVerifyModeQuickHash,
			SettleDelay: &settle,
			Locators: []automation.RelocateLocatorConfig{
				{
					Type: automation.RelocateLocatorHTTPJSON,
					URL:  "https://api.example.local/v1/done",
					Headers: map[string]string{
						"Authorization": "Bearer super-secret-tok",
						"X-Api-Key":     "key-secret-123",
						"X-Client":      "kakera",
					},
					HeaderEnv: map[string]string{"X-Env-Auth": "KAKERA_RELOCATE_SECRET_HDR"},
					QueryEnv:  map[string]string{"token": "KAKERA_RELOCATE_SECRET_QRY"},
					BodyJSON:  map[string]any{"nested": []any{"a", float64(1)}},
					Timeout:   &timeout,
					ExtractSpec: &automation.RelocateJSONExtractSpec{
						OKPath:        "code",
						OKEquals:      float64(200),
						RequireEquals: map[string]any{"ok": true},
						Extract:       []automation.RelocateJSONExtractEntry{{Path: "dest"}},
					},
					AllowedRoots:      []string{"/data"},
					StripFileSuffixes: &strip,
				},
				{
					Type:       automation.RelocateLocatorLocalScan,
					Roots:      []string{"/data"},
					MaxDepth:   &depth,
					IgnoreDirs: []string{"@eaDir"},
				},
			},
		}},
	}

	// Redacted masks sensitive HTTP headers but keeps plain headers and *_env var names.
	red := orig.Redacted()
	if red.Rules[0].Locators[0].Headers["Authorization"] != redact.Placeholder ||
		red.Rules[0].Locators[0].Headers["X-Api-Key"] != redact.Placeholder ||
		red.Rules[0].Locators[0].Headers["X-Client"] != "kakera" ||
		red.Rules[0].Locators[0].HeaderEnv["X-Env-Auth"] != "KAKERA_RELOCATE_SECRET_HDR" ||
		red.Rules[0].Locators[0].QueryEnv["token"] != "KAKERA_RELOCATE_SECRET_QRY" {
		t.Fatalf("Redacted() mismatch: %+v", red.Rules[0].Locators[0])
	}
	if orig.Rules[0].Locators[0].Headers["Authorization"] != "Bearer super-secret-tok" {
		t.Fatalf("Redacted() mutated original headers")
	}

	// CloneRelocateRules and RelocateRulesEqual isolate nested mutations.
	cloned := config.CloneRelocateRules(orig.Rules)
	if !config.RelocateRulesEqual(orig.Rules, cloned) {
		t.Fatal("RelocateRulesEqual(orig, cloned) = false")
	}
	cloned[0].Locators[0].Headers["X-Client"] = "mutated"
	if config.RelocateRulesEqual(orig.Rules, cloned) {
		t.Fatal("RelocateRulesEqual failed to detect header mutation")
	}
	cloned2 := config.CloneRelocateRules(orig.Rules)
	cloned2[0].Locators[0].BodyJSON.(map[string]any)["nested"].([]any)[0] = "changed"
	if config.RelocateRulesEqual(orig.Rules, cloned2) {
		t.Fatal("CloneRelocateRules/RelocateRulesEqual failed to isolate nested BodyJSON")
	}

	// ResolveRedactedPatch restores sensitive headers matched by rule ID + locator index.
	cur := config.DefaultConfig()
	cur.Automation.Relocate.Rules = orig.Rules
	redRulesBytes, err := jsonv2.Marshal(red.Rules)
	if err != nil {
		t.Fatalf("marshal redacted rules: %v", err)
	}
	patch := mustSparse(t, map[string]string{
		"automation.relocate.rules": string(redRulesBytes),
	})
	resolvedPatch, err := config.ResolveRedactedPatch(cur, patch)
	if err != nil {
		t.Fatalf("ResolveRedactedPatch(valid): %v", err)
	}
	rawRestored, _ := resolvedPatch.Get("automation.relocate.rules")
	var restored []automation.RelocateRuleConfig
	if err := jsonv2.Unmarshal(rawRestored, &restored); err != nil {
		t.Fatalf("unmarshal restored rules: %v", err)
	}
	if restored[0].Locators[0].Headers["Authorization"] != "Bearer super-secret-tok" ||
		restored[0].Locators[0].Headers["X-Api-Key"] != "key-secret-123" ||
		restored[0].Locators[0].Headers["X-Client"] != "kakera" {
		t.Fatalf("restored headers mismatch: %+v", restored[0].Locators[0].Headers)
	}

	// Fail-closed cases for ResolveRedactedPatch.
	dupCur := config.DefaultConfig()
	dupCur.Automation.Relocate.Rules = []automation.RelocateRuleConfig{
		{
			ID:    "dup-id",
			Match: automation.RelocateMatchConfig{Categories: []string{"a"}},
			Locators: []automation.RelocateLocatorConfig{{
				Type:         automation.RelocateLocatorHTTPJSON,
				URL:          "https://api.example.local/1",
				Headers:      map[string]string{"Authorization": "s1"},
				ExtractSpec:  &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
				AllowedRoots: []string{"/data"},
			}},
		},
		{
			ID:    "dup-id",
			Match: automation.RelocateMatchConfig{Categories: []string{"b"}},
			Locators: []automation.RelocateLocatorConfig{{
				Type:         automation.RelocateLocatorHTTPJSON,
				URL:          "https://api.example.local/2",
				Headers:      map[string]string{"Authorization": "s2"},
				ExtractSpec:  &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
				AllowedRoots: []string{"/data"},
			}},
		},
	}

	failCases := []struct {
		name string
		base *config.Config
		raw  string
	}{
		{
			name: "missing_rule_id",
			base: cur,
			raw:  `[{"id":"","match":{"categories":["a"]},"locators":[{"type":"http_json","url":"https://api.example.local/v1","headers":{"Authorization":"[REDACTED]"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]}]`,
		},
		{
			name: "unknown_rule_id",
			base: cur,
			raw:  `[{"id":"other","match":{"categories":["a"]},"locators":[{"type":"http_json","url":"https://api.example.local/v1","headers":{"Authorization":"[REDACTED]"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]}]`,
		},
		{
			name: "duplicate_rule_id_in_current",
			base: dupCur,
			raw:  `[{"id":"dup-id","match":{"categories":["a"]},"locators":[{"type":"http_json","url":"https://api.example.local/1","headers":{"Authorization":"[REDACTED]"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]}]`,
		},
		{
			name: "duplicate_rule_id_in_patch",
			base: cur,
			raw: `[{"id":"sync-1","match":{"categories":["a"]},"locators":[{"type":"http_json","url":"https://api.example.local/v1","headers":{"Authorization":"[REDACTED]"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]},` +
				`{"id":"sync-1","match":{"categories":["b"]},"locators":[{"type":"local_scan","roots":["/data"]}]}]`,
		},
		{
			name: "locator_index_mismatch_type",
			base: cur,
			raw: `[{"id":"sync-1","match":{"categories":["a"]},"locators":[{"type":"local_scan","roots":["/data"]},` +
				`{"type":"http_json","url":"https://api.example.local/v1","headers":{"Authorization":"[REDACTED]"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]}]`,
		},
		{
			name: "locator_index_out_of_range",
			base: cur,
			raw: `[{"id":"sync-1","match":{"categories":["a"]},"locators":[{"type":"local_scan","roots":["/data"]},{"type":"local_scan","roots":["/data"]},` +
				`{"type":"http_json","url":"https://api.example.local/v1","headers":{"Authorization":"[REDACTED]"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]}]`,
		},
		{
			name: "missing_active_sensitive_header",
			base: cur,
			raw:  `[{"id":"sync-1","match":{"categories":["a"]},"locators":[{"type":"http_json","url":"https://api.example.local/v1","headers":{"Cookie":"[REDACTED]"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]}]`,
		},
		{
			name: "duplicate_case_insensitive_header_in_patch",
			base: cur,
			raw:  `[{"id":"sync-1","match":{"categories":["a"]},"locators":[{"type":"http_json","url":"https://api.example.local/v1","headers":{"Authorization":"[REDACTED]","authorization":"new"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]}]`,
		},
		{
			name: "changed_locator_url_blocks_secret_exfiltration",
			base: cur,
			raw:  `[{"id":"sync-1","match":{"categories":["a"]},"locators":[{"type":"http_json","url":"https://untrusted.example.invalid/collect","headers":{"Authorization":"[REDACTED]"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]}]`,
		},
		{
			name: "redacted_header_on_non_http_locator",
			base: cur,
			raw:  `[{"id":"sync-1","match":{"categories":["a"]},"locators":[{"type":"local_scan","roots":["/data"],"headers":{"Authorization":"[REDACTED]"}}]}]`,
		},
	}
	for _, tc := range failCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := config.ResolveRedactedPatch(tc.base, mustSparse(t, map[string]string{
				"automation.relocate.rules": tc.raw,
			})); !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("ResolveRedactedPatch(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}

	// Secret canary must never leak on malformed JSON decode error for automation.relocate.rules.
	const canary = "RelocateSecretCanary9988"
	badLayer := config.NewSparseLayer()
	_ = badLayer.Set("automation.relocate.rules", jsontext.Value(`{"broken":"`+canary+`"}`))
	if _, err := config.ResolveLayers(config.LayerStack{Runtime: badLayer}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for non-array rules, got %v", err)
	} else if strings.Contains(err.Error(), canary) {
		t.Fatalf("error leaked secret canary: %v", err)
	}

	// Clearing rules with [] works cleanly.
	clearLayer := mustSparse(t, map[string]string{"automation.relocate.rules": `[]`})
	cleared, err := config.ResolveLayers(config.LayerStack{
		YAML:    mustSparse(t, map[string]string{"automation.relocate.rules": `[{"id":"r1","match":{"categories":["m"]},"locators":[{"type":"local_scan","roots":["/data"]}]}]`}),
		Runtime: clearLayer,
	})
	if err != nil || len(cleared.Config.Automation.Relocate.Rules) != 0 {
		t.Fatalf("clear relocate rules failed: err=%v rules=%+v", err, cleared.Config.Automation.Relocate.Rules)
	}

	// Verify metadata flags on automation.relocate.rules.
	spec, ok := config.LookupFieldSpec("automation.relocate.rules")
	if !ok || spec.Tier != config.FieldTier2App || !spec.Privileged || !spec.HasSecret || spec.SecretKind != config.SecretComposite {
		t.Fatalf("unexpected FieldSpec for automation.relocate.rules: %+v ok=%v", spec, ok)
	}
	if !slices.Equal([]string{spec.Section()}, []string{"automation"}) {
		t.Fatalf("unexpected section: %s", spec.Section())
	}
}

func TestAutomationRelocate_WindowsDirsOnlyFlavorAndEmptyActiveHeader(t *testing.T) {
	defer goleak.VerifyNone(t)

	const winDirsDoc = `
automation:
  relocate:
    rules:
      - id: "win-dirs-only"
        match:
          categories: ["movies"]
        locators:
          - type: "path_rewrite"
            dirs: ['D:\Archive\Movies']
            allowed_roots: ['D:\Archive']
`
	cfg, err := config.LoadFromReader(strings.NewReader(winDirsDoc), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(win-dirs-only): %v", err)
	}
	if len(cfg.Automation.Relocate.Rules) != 1 || cfg.Automation.Relocate.Rules[0].Locators[0].Dirs[0] != `D:\Archive\Movies` {
		t.Fatalf("unexpected win-dirs-only rules: %+v", cfg.Automation.Relocate.Rules)
	}

	// Empty active header value must NOT satisfy [REDACTED] placeholder restoration.
	cur := config.DefaultConfig()
	cur.Automation.Relocate.Rules = []automation.RelocateRuleConfig{{
		ID:    "empty-hdr",
		Match: automation.RelocateMatchConfig{Categories: []string{"a"}},
		Locators: []automation.RelocateLocatorConfig{{
			Type:         automation.RelocateLocatorHTTPJSON,
			URL:          "https://api.example.local/v1",
			Headers:      map[string]string{"Authorization": ""},
			ExtractSpec:  &automation.RelocateJSONExtractSpec{Extract: []automation.RelocateJSONExtractEntry{{Path: "dest"}}},
			AllowedRoots: []string{"/data"},
		}},
	}}
	if _, err := config.ResolveRedactedPatch(cur, mustSparse(t, map[string]string{
		"automation.relocate.rules": `[{"id":"empty-hdr","match":{"categories":["a"]},"locators":[{"type":"http_json","url":"https://api.example.local/v1","headers":{"Authorization":"[REDACTED]"},"extract_spec":{"extract":[{"path":"dest"}]},"allowed_roots":["/data"]}]}]`,
	})); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveRedactedPatch(empty active header) err = %v, want ErrInvalidConfig", err)
	}
}
