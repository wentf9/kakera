package config_test

import (
	"bytes"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/host/config"
)

func TestDownloadOptions_SixLayerPrecedenceAndSources(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Default -> YAML -> DB -> Env -> CLI -> Runtime for download.max_overall_download_limit.
	yamlLayer, err := config.ParseYAMLBytesToSparse([]byte(`
download:
  max_overall_download_limit: "10M"
  max_overall_upload_limit: "5M"
  max_concurrent_downloads: 4
  max_connection_per_server: 8
  split: 8
  min_split_size: "2M"
  max_download_limit: "4M"
  max_upload_limit: "1M"
  header: ["X-Layer: yaml"]
  user_agent: "ua-yaml"
  referer: "https://yaml.example/"
  seed_ratio: 1.5
  seed_time: "30m"
  max_tries: 3
  retry_wait: "2s"
  timeout: "20s"
  connect_timeout: "10s"
  lowest_speed_limit: "8K"
  auto_file_renaming: false
  allow_overwrite: true
  continue: false
  check_certificate: false
  bt_sequential: true
`))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse: %v", err)
	}
	if yamlLayer.Len() != 23 {
		t.Fatalf("yamlLayer.Len() = %d, want 23 (keys=%v)", yamlLayer.Len(), yamlLayer.Keys())
	}

	// Default source check.
	resDef, err := config.ResolveLayers(config.LayerStack{})
	if err != nil {
		t.Fatalf("ResolveLayers(default): %v", err)
	}
	if resDef.Sources["download.max_overall_download_limit"] != config.SourceDefault {
		t.Fatalf("default source = %s", resDef.Sources["download.max_overall_download_limit"])
	}

	// YAML overrides Default.
	resYAML, err := config.ResolveLayers(config.LayerStack{YAML: yamlLayer})
	if err != nil {
		t.Fatalf("ResolveLayers(yaml): %v", err)
	}
	if resYAML.Sources["download.max_overall_download_limit"] != config.SourceYAML ||
		resYAML.Config.Download.MaxOverallDownloadLimit.BytesPerSec() != 10<<20 {
		t.Fatalf("yaml limit = (%v, %s)", resYAML.Config.Download.MaxOverallDownloadLimit, resYAML.Sources["download.max_overall_download_limit"])
	}

	// DB overrides YAML.
	dbLayer, err := config.DecodeDBSparse(map[string]string{
		"download.max_overall_download_limit": `"20M"`,
		"download.split":                      `12`,
	})
	if err != nil {
		t.Fatalf("DecodeDBSparse: %v", err)
	}
	resDB, err := config.ResolveLayers(config.LayerStack{YAML: yamlLayer, DB: dbLayer})
	if err != nil {
		t.Fatalf("ResolveLayers(db): %v", err)
	}
	if resDB.Sources["download.max_overall_download_limit"] != config.SourceDB ||
		resDB.Config.Download.MaxOverallDownloadLimit.BytesPerSec() != 20<<20 {
		t.Fatalf("db limit = (%v, %s)", resDB.Config.Download.MaxOverallDownloadLimit, resDB.Sources["download.max_overall_download_limit"])
	}

	// Env overrides DB.
	envLayer, err := config.ParseEnvToSparse(fakeEnv{
		config.EnvMaxOverallDownloadLimit: "30M",
		config.EnvSeedTime:                "60m",
	})
	if err != nil {
		t.Fatalf("ParseEnvToSparse: %v", err)
	}
	resEnv, err := config.ResolveLayers(config.LayerStack{YAML: yamlLayer, DB: dbLayer, Env: envLayer})
	if err != nil {
		t.Fatalf("ResolveLayers(env): %v", err)
	}
	if resEnv.Sources["download.max_overall_download_limit"] != config.SourceEnv ||
		resEnv.Config.Download.MaxOverallDownloadLimit.BytesPerSec() != 30<<20 {
		t.Fatalf("env limit = (%v, %s)", resEnv.Config.Download.MaxOverallDownloadLimit, resEnv.Sources["download.max_overall_download_limit"])
	}

	// CLI overrides Env; Runtime overrides CLI.
	cliLayer := mustSparse(t, map[string]string{"download.max_overall_download_limit": `"40M"`})
	resCLI, err := config.ResolveLayers(config.LayerStack{YAML: yamlLayer, DB: dbLayer, Env: envLayer, CLI: cliLayer})
	if err != nil {
		t.Fatalf("ResolveLayers(cli): %v", err)
	}
	if resCLI.Sources["download.max_overall_download_limit"] != config.SourceCLI ||
		resCLI.Config.Download.MaxOverallDownloadLimit.BytesPerSec() != 40<<20 {
		t.Fatalf("cli limit = (%v, %s)", resCLI.Config.Download.MaxOverallDownloadLimit, resCLI.Sources["download.max_overall_download_limit"])
	}

	rtLayer := mustSparse(t, map[string]string{"download.max_overall_download_limit": `"0"`})
	resRT, err := config.ResolveLayers(config.LayerStack{YAML: yamlLayer, DB: dbLayer, Env: envLayer, CLI: cliLayer, Runtime: rtLayer})
	if err != nil {
		t.Fatalf("ResolveLayers(runtime): %v", err)
	}
	if resRT.Sources["download.max_overall_download_limit"] != config.SourceRuntime ||
		!resRT.Config.Download.MaxOverallDownloadLimit.IsUnlimited() {
		t.Fatalf("runtime limit = (%v, %s)", resRT.Config.Download.MaxOverallDownloadLimit, resRT.Sources["download.max_overall_download_limit"])
	}
}

func TestDownloadOptions_SeedTimeAndGlobalOptionsCloneIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	var nilCfg *config.Config
	if !nilCfg.GlobalOptions().Equal(option.DefaultGlobalOptions()) {
		t.Fatal("nil.GlobalOptions() must return DefaultGlobalOptions()")
	}
	if !config.DefaultConfig().Download.SeedTime.IsUnlimited() {
		t.Fatalf("default SeedTime = %v, want unlimited", config.DefaultConfig().Download.SeedTime)
	}

	assertValidSeedTimeCases(t)
	assertInvalidSeedTimeCases(t)
	assertGlobalOptionsHeaderCloneAndEmptyYAML(t)
}

func assertValidSeedTimeCases(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		raw       string
		unlimited bool
		wantDur   time.Duration
	}{
		{"unlimited", true, 0},
		{"0s", false, 0},
		{"60m", false, 60 * time.Minute},
	} {
		yamlCfg, err := config.LoadFromReader(strings.NewReader("download:\n  seed_time: \""+tc.raw+"\"\n"), nil)
		if err != nil {
			t.Fatalf("YAML seed_time=%q: %v", tc.raw, err)
		}
		envCfg, err := config.LoadFromEnv(fakeEnv{config.EnvSeedTime: tc.raw})
		if err != nil {
			t.Fatalf("Env seed_time=%q: %v", tc.raw, err)
		}
		resPatch, err := config.ResolveLayers(config.LayerStack{
			Runtime: mustSparse(t, map[string]string{"download.seed_time": `"` + tc.raw + `"`}),
		})
		if err != nil {
			t.Fatalf("Patch seed_time=%q: %v", tc.raw, err)
		}
		assertSeedTimeMatches(t, "yaml", tc.raw, yamlCfg.Download.SeedTime, tc.unlimited, tc.wantDur)
		assertSeedTimeMatches(t, "env", tc.raw, envCfg.Download.SeedTime, tc.unlimited, tc.wantDur)
		assertSeedTimeMatches(t, "patch", tc.raw, resPatch.Config.Download.SeedTime, tc.unlimited, tc.wantDur)
	}
}

func assertSeedTimeMatches(t *testing.T, label, raw string, got option.SeedTime, unlimited bool, wantDur time.Duration) {
	t.Helper()
	if unlimited {
		if !got.IsUnlimited() {
			t.Errorf("%s seed_time=%q: got %v, want unlimited", label, raw, got)
		}
		return
	}
	if d, ok := got.Duration(); !ok || d.Std() != wantDur {
		t.Errorf("%s seed_time=%q: got (%v, %v), want %v", label, raw, d, ok, wantDur)
	}
}

func assertInvalidSeedTimeCases(t *testing.T) {
	t.Helper()
	for _, bad := range []string{"", "-5s", "bogus"} {
		if _, err := config.LoadFromReader(strings.NewReader("download:\n  seed_time: \""+bad+"\"\n"), nil); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("YAML bad seed_time=%q err = %v, want ErrInvalidConfig", bad, err)
		}
		if bad != "" {
			if _, err := config.LoadFromEnv(fakeEnv{config.EnvSeedTime: bad}); !errors.Is(err, config.ErrInvalidConfig) {
				t.Errorf("Env bad seed_time=%q err = %v, want ErrInvalidConfig", bad, err)
			}
		}
		if _, err := config.ResolveLayers(config.LayerStack{
			Runtime: mustSparse(t, map[string]string{"download.seed_time": `"` + bad + `"`}),
		}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("Patch bad seed_time=%q err = %v, want ErrInvalidConfig", bad, err)
		}
	}
}

func assertGlobalOptionsHeaderCloneAndEmptyYAML(t *testing.T) {
	t.Helper()
	cfg, err := config.LoadFromReader(strings.NewReader("download:\n  header: [\"X-One: 1\"]\n"), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(header): %v", err)
	}
	cloned := cfg.GlobalOptions()
	cloned.Header[0] = "X-Mutated: 9"
	if !slices.Equal(cfg.Download.Header, []string{"X-One: 1"}) {
		t.Fatalf("GlobalOptions() did not clone Header slice: %v", cfg.Download.Header)
	}

	cfgEmptyHdr, err := config.LoadFromReader(strings.NewReader("download:\n  header: []\n"), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(empty header): %v", err)
	}
	if cfgEmptyHdr.Download.Header == nil || len(cfgEmptyHdr.Download.Header) != 0 {
		t.Fatalf("empty YAML header = %#v, want non-nil empty []string{}", cfgEmptyHdr.Download.Header)
	}
}

func TestDownloadOptions_HeaderAndRefererRedactionRoundTrip(t *testing.T) {
	defer goleak.VerifyNone(t)

	cur := config.DefaultConfig()
	cur.Download.Header = []string{
		"Authorization: Bearer tok-alpha",
		"Cookie: sid=secret-cookie",
		"X-Keep: v1",
	}
	cur.Download.Referer = "https://alice:refpass@ref.example/dl?token=reftok"

	// 1. Exact echo of redacted values strips both keys from patch.
	exactPatch := mustSparse(t, map[string]string{
		"download.header":  mustMarshalJSON(t, redact.HeaderSlice(cur.Download.Header)),
		"download.referer": mustMarshalJSON(t, redact.URL(cur.Download.Referer)),
	})
	cleaned, err := config.ResolveRedactedPatch(cur, exactPatch)
	if err != nil {
		t.Fatalf("ResolveRedactedPatch(exact): %v", err)
	}
	if cleaned.Len() != 0 {
		t.Fatalf("expected exact redacted header+referer stripped, got %v", cleaned.Keys())
	}

	// 2. Exact echo succeeds even when current has duplicate redacted lines (e.g. two Authorization headers).
	dupCur := config.DefaultConfig()
	dupCur.Download.Header = []string{"Authorization: Bearer a", "Authorization: Bearer b"}
	dupEcho := mustSparse(t, map[string]string{
		"download.header": mustMarshalJSON(t, redact.HeaderSlice(dupCur.Download.Header)),
	})
	if res, err := config.ResolveRedactedPatch(dupCur, dupEcho); err != nil || res.Len() != 0 {
		t.Fatalf("duplicate-secret exact echo = (%v, %v), want empty nil", res.Keys(), err)
	}

	// 3. Partial edit preserves uniquely matched redacted headers while applying edits.
	partialPatch := mustSparse(t, map[string]string{
		"download.header": `["Authorization: ` + redact.Placeholder + `","X-Keep: v2","X-Added: new"]`,
	})
	partialResolved, err := config.ResolveRedactedPatch(cur, partialPatch)
	if err != nil {
		t.Fatalf("ResolveRedactedPatch(partial): %v", err)
	}
	resAfterPartial, err := config.ResolveLayers(config.LayerStack{Runtime: partialResolved})
	if err != nil {
		t.Fatalf("ResolveLayers(partial): %v", err)
	}
	wantHeaders := []string{"Authorization: Bearer tok-alpha", "X-Keep: v2", "X-Added: new"}
	if !slices.Equal(resAfterPartial.Config.Download.Header, wantHeaders) {
		t.Fatalf("partial headers = %v, want %v", resAfterPartial.Config.Download.Header, wantHeaders)
	}

	// 4. Plain non-placeholder header/referer updates and clears pass through cleanly.
	clearPatch := mustSparse(t, map[string]string{
		"download.header":  `[]`,
		"download.referer": `""`,
	})
	cleared, err := config.ResolveRedactedPatch(cur, clearPatch)
	if err != nil || !cleared.Has("download.header") || !cleared.Has("download.referer") {
		t.Fatalf("clear patch = (%v, %v)", cleared.Keys(), err)
	}

	assertDownloadRedactionFailClosed(t, cur, dupCur)
}

func assertDownloadRedactionFailClosed(t *testing.T, cur, dupCur *config.Config) {
	t.Helper()
	// Ambiguous partial edit (>1 matching active headers).
	if _, err := config.ResolveRedactedPatch(dupCur, mustSparse(t, map[string]string{
		"download.header": `["Authorization: ` + redact.Placeholder + `","X-New: 1"]`,
	})); !errors.Is(err, config.ErrInvalidConfig) {
		t.Errorf("ambiguous partial header err = %v, want ErrInvalidConfig", err)
	}

	// Duplicate placeholder line in partial edit (attempt to clone secret).
	if _, err := config.ResolveRedactedPatch(cur, mustSparse(t, map[string]string{
		"download.header": `["Authorization: ` + redact.Placeholder + `","Authorization: ` + redact.Placeholder + `"]`,
	})); !errors.Is(err, config.ErrInvalidConfig) {
		t.Errorf("duplicate placeholder header err = %v, want ErrInvalidConfig", err)
	}

	// Unmatched placeholder header (0 active matches).
	if _, err := config.ResolveRedactedPatch(cur, mustSparse(t, map[string]string{
		"download.header": `["X-Api-Key: ` + redact.Placeholder + `"]`,
	})); !errors.Is(err, config.ErrInvalidConfig) {
		t.Errorf("unmatched header placeholder err = %v, want ErrInvalidConfig", err)
	}

	// Tampered / unmatched referer placeholder fails closed.
	plainRefCur := config.DefaultConfig()
	plainRefCur.Download.Referer = "https://plain.example/no-secret"
	for _, tc := range []struct {
		name string
		base *config.Config
		val  string
	}{
		{"tampered-path", cur, `"https://` + redact.Placeholder + `@ref.example/other"`},
		{"empty-current", config.DefaultConfig(), `"https://` + redact.Placeholder + `@ref.example/"`},
		{"unredacted-current", plainRefCur, `"https://` + redact.Placeholder + `@plain.example/no-secret"`},
	} {
		if _, err := config.ResolveRedactedPatch(tc.base, mustSparse(t, map[string]string{
			"download.referer": tc.val,
		})); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("referer %s err = %v, want ErrInvalidConfig", tc.name, err)
		}
	}

	// Malformed JSON types for download.header / download.referer must not leak secret canary.
	const canary = "DOWNLOAD_SECRET_CANARY_99"
	for _, tc := range []struct {
		key string
		raw string
	}{
		{"download.header", `"` + canary + `"`},
		{"download.referer", `["` + canary + `"]`},
	} {
		bad := mustSparse(t, map[string]string{tc.key: tc.raw})
		if _, err := config.ResolveLayers(config.LayerStack{Runtime: bad}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("ResolveLayers(%s bad type) err = %v, want ErrInvalidConfig", tc.key, err)
		} else if strings.Contains(err.Error(), canary) {
			t.Errorf("ResolveLayers(%s bad type) leaked secret canary: %q", tc.key, err.Error())
		}
	}
}

func TestRemovedLegacyKeysRejectedAcrossAllPaths(t *testing.T) {
	defer goleak.VerifyNone(t)

	removed := []struct {
		yamlDoc string
		key     string
	}{
		{"download:\n  dir: /tmp\n", "download.dir"},
		{"download:\n  temp_dir: /tmp\n", "download.temp_dir"},
		{"download:\n  out: file.bin\n", "download.out"},
		{"download:\n  all_proxy: http://127.0.0.1:8080\n", "download.all_proxy"},
		{"download:\n  checksum: sha-256=deadbeef\n", "download.checksum"},
		{"download:\n  select_file: \"0\"\n", "download.select_file"},
		{"download:\n  legacy_passthrough:\n    x: y\n", "download.legacy_passthrough"},
		{"server:\n  rpc_secret: tok\n", "server.rpc_secret"},
		{"server:\n  allow_origin_all: true\n", "server.allow_origin_all"},
	}
	for _, tc := range removed {
		if _, err := config.LoadFromReader(strings.NewReader(tc.yamlDoc), nil); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("YAML removed %s err = %v, want ErrInvalidConfig", tc.key, err)
		}
		if _, err := config.FromRawMap(map[string]jsontext.Value{tc.key: jsontext.Value(`"x"`)}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("SparseLayer removed %s err = %v, want ErrInvalidConfig", tc.key, err)
		}
		if _, err := config.DecodeDBSparse(map[string]string{tc.key: `"x"`}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("DecodeDBSparse removed %s err = %v, want ErrInvalidConfig", tc.key, err)
		}
	}
}

func TestRootKakeraYAMLTemplateLoadsCleanly(t *testing.T) {
	defer goleak.VerifyNone(t)

	raw, err := os.ReadFile("../../../kakera.yaml")
	if err != nil {
		t.Fatalf("read ../../../kakera.yaml: %v", err)
	}
	cfg, err := config.LoadFromReader(bytes.NewReader(raw), nil)
	if err != nil {
		t.Fatalf("LoadFromReader(../../../kakera.yaml): %v", err)
	}
	if cfg.Server.ListenAddr != "127.0.0.1" || cfg.Server.ListenPort != 6800 || cfg.Server.CORSAllowOrigin != "*" {
		t.Fatalf("unexpected template server config: %+v", cfg.Server)
	}
	if cfg.Compat.Aria2.Enabled || cfg.Compat.Aria2.PathPrefix != "/compat/aria2" ||
		cfg.Compat.QBittorrent.Enabled || cfg.Compat.QBittorrent.PathPrefix != "/compat/qbittorrent" ||
		cfg.Compat.Transmission.Enabled || cfg.Compat.Transmission.PathPrefix != "/compat/transmission" {
		t.Fatalf("unexpected template compat config: %+v", cfg.Compat)
	}
	if !cfg.Download.SeedTime.IsUnlimited() || cfg.Download.Split != 16 || cfg.Download.MaxConcurrentDownloads != 5 {
		t.Fatalf("unexpected template download config: %+v", cfg.Download)
	}
}

func mustMarshalJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := jsonv2.Marshal(v, jsonv2.Deterministic(true))
	if err != nil {
		t.Fatalf("jsonv2.Marshal: %v", err)
	}
	return string(b)
}
