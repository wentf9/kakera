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

type streamingStubEnv map[string]string

func (e streamingStubEnv) LookupEnv(key string) (string, bool) {
	v, ok := e[key]
	return v, ok
}

func (e streamingStubEnv) Environ() []string {
	out := make([]string, 0, len(e))
	for k, v := range e {
		out = append(out, k+"="+v)
	}
	return out
}

func TestStreamingAndNetworkAuth_Defaults(t *testing.T) {
	defer goleak.VerifyNone(t)

	cfg := config.DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate(): %v", err)
	}
	if cfg.Network.CookiesFile != "" || cfg.Network.NetrcEnabled || cfg.Network.NetrcPath != "" {
		t.Fatalf("unexpected network auth defaults: %+v", cfg.Network)
	}
	st := cfg.Streaming
	if !st.DASHEnabled || st.TrackSelection != "default" ||
		len(st.AudioLanguages) != 0 || len(st.SubtitleLanguages) != 0 ||
		st.HLSLiveMaxDuration.Std() != 0 || st.HLSLiveMaxBytes.Bytes() != 0 ||
		st.HLSLiveStallTimeout.Std() != 60*time.Second || st.HLSLiveFromStart {
		t.Fatalf("unexpected streaming defaults: %+v", st)
	}
}

func TestStreamingAndNetworkAuth_YAMLAndLayersResolution(t *testing.T) {
	defer goleak.VerifyNone(t)

	const yamlData = `
network:
  cookies_file: " /etc/kakera/cookies.txt "
  netrc_enabled: true
  netrc_path: "/etc/kakera/.netrc"
streaming:
  dash_enabled: false
  track_selection: "ALL"
  audio_languages: ["en", " ja "]
  subtitle_languages: ["zh-CN", "*"]
  hls_live_max_duration: "2h"
  hls_live_max_bytes: "4G"
  hls_live_stall_timeout: "15s"
  hls_live_from_start: true
`
	cfg, err := config.LoadFromReader(strings.NewReader(yamlData), nil)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}
	assertStreamingYAMLValues(t, cfg)

	yamlLayer, _, err := config.ParseYAMLBytesToSparse([]byte(yamlData))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse: %v", err)
	}
	dbLayer, err := config.FromRawMap(map[string]jsontext.Value{
		"streaming.track_selection":        jsontext.Value(`"video_only"`),
		"streaming.hls_live_max_duration":  jsontext.Value(`"0s"`),
		"streaming.hls_live_max_bytes":     jsontext.Value(`"0"`),
		"streaming.hls_live_stall_timeout": jsontext.Value(`"5s"`),
		"streaming.audio_languages":        jsontext.Value(`[]`),
		"network.cookies_file":             jsontext.Value(`""`),
	})
	if err != nil {
		t.Fatalf("FromRawMap(db): %v", err)
	}
	envLayer, _, err := config.ParseEnvToSparse(streamingStubEnv{
		config.EnvNetworkNetrcEnabled:          "false",
		config.EnvNetworkNetrcPath:             "/var/lib/kakera/.netrc",
		config.EnvStreamingDASHEnabled:         "true",
		config.EnvStreamingSubtitleLanguages:   "en, ja",
		config.EnvStreamingHLSLiveFromStart:    "false",
		config.EnvStreamingHLSLiveStallTimeout: "30s",
	})
	if err != nil {
		t.Fatalf("ParseEnvToSparse: %v", err)
	}

	res, err := config.ResolveLayers(config.LayerStack{
		YAML: yamlLayer,
		DB:   dbLayer,
		Env:  envLayer,
	})
	if err != nil {
		t.Fatalf("ResolveLayers: %v", err)
	}
	assertResolvedStreamingLayers(t, &res)
}

func assertStreamingYAMLValues(t *testing.T, cfg *config.Config) {
	t.Helper()
	if cfg.Network.CookiesFile != "/etc/kakera/cookies.txt" ||
		!cfg.Network.NetrcEnabled ||
		cfg.Network.NetrcPath != "/etc/kakera/.netrc" {
		t.Fatalf("network auth YAML mismatch: %+v", cfg.Network)
	}
	st := cfg.Streaming
	if st.DASHEnabled || st.TrackSelection != "all" ||
		!slices.Equal(st.AudioLanguages, []string{"en", "ja"}) ||
		!slices.Equal(st.SubtitleLanguages, []string{"zh-CN", "*"}) ||
		st.HLSLiveMaxDuration.Std() != 2*time.Hour ||
		st.HLSLiveMaxBytes.Bytes() != 4*(1<<30) ||
		st.HLSLiveStallTimeout.Std() != 15*time.Second ||
		!st.HLSLiveFromStart {
		t.Fatalf("streaming YAML mismatch: %+v", st)
	}
}

func assertResolvedStreamingLayers(t *testing.T, res *config.ResolvedConfig) {
	t.Helper()
	if res.Config.Network.CookiesFile != "" || res.Sources["network.cookies_file"] != config.SourceDB {
		t.Fatalf("cookies_file = (%q, %v)", res.Config.Network.CookiesFile, res.Sources["network.cookies_file"])
	}
	if res.Config.Network.NetrcEnabled || res.Sources["network.netrc_enabled"] != config.SourceEnv {
		t.Fatalf("netrc_enabled = (%v, %v)", res.Config.Network.NetrcEnabled, res.Sources["network.netrc_enabled"])
	}
	if res.Config.Network.NetrcPath != "/var/lib/kakera/.netrc" || res.Sources["network.netrc_path"] != config.SourceEnv {
		t.Fatalf("netrc_path = (%q, %v)", res.Config.Network.NetrcPath, res.Sources["network.netrc_path"])
	}
	st := res.Config.Streaming
	if !st.DASHEnabled || res.Sources["streaming.dash_enabled"] != config.SourceEnv {
		t.Fatalf("dash_enabled = (%v, %v)", st.DASHEnabled, res.Sources["streaming.dash_enabled"])
	}
	if st.TrackSelection != "video_only" || res.Sources["streaming.track_selection"] != config.SourceDB {
		t.Fatalf("track_selection = (%q, %v)", st.TrackSelection, res.Sources["streaming.track_selection"])
	}
	if len(st.AudioLanguages) != 0 || res.Sources["streaming.audio_languages"] != config.SourceDB {
		t.Fatalf("audio_languages = (%v, %v)", st.AudioLanguages, res.Sources["streaming.audio_languages"])
	}
	if !slices.Equal(st.SubtitleLanguages, []string{"en", "ja"}) || res.Sources["streaming.subtitle_languages"] != config.SourceEnv {
		t.Fatalf("subtitle_languages = (%v, %v)", st.SubtitleLanguages, res.Sources["streaming.subtitle_languages"])
	}
	if st.HLSLiveMaxDuration.Std() != 0 || st.HLSLiveMaxBytes.Bytes() != 0 ||
		st.HLSLiveStallTimeout.Std() != 30*time.Second || st.HLSLiveFromStart {
		t.Fatalf("streaming live limits mismatch: %+v", st)
	}
}

func TestStreamingAndNetworkAuth_ApplyEnvAndClearing(t *testing.T) {
	defer goleak.VerifyNone(t)

	cfg := config.DefaultConfig()
	cfg.Network.CookiesFile = "/old/cookies.txt"
	cfg.Network.NetrcPath = "/old/.netrc"
	cfg.Streaming.AudioLanguages = []string{"en"}

	env := streamingStubEnv{
		config.EnvNetworkCookiesFile:           "",
		config.EnvNetworkNetrcEnabled:          "true",
		config.EnvNetworkNetrcPath:             "",
		config.EnvStreamingDASHEnabled:         "false",
		config.EnvStreamingTrackSelection:      "video_only",
		config.EnvStreamingAudioLanguages:      "",
		config.EnvStreamingSubtitleLanguages:   "zh-Hans, en-US",
		config.EnvStreamingHLSLiveMaxDuration:  "45m",
		config.EnvStreamingHLSLiveMaxBytes:     "512M",
		config.EnvStreamingHLSLiveStallTimeout: "20s",
		config.EnvStreamingHLSLiveFromStart:    "true",
	}
	if err := config.ApplyEnv(cfg, env); err != nil {
		t.Fatalf("ApplyEnv: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate after ApplyEnv: %v", err)
	}
	if cfg.Network.CookiesFile != "" || !cfg.Network.NetrcEnabled || cfg.Network.NetrcPath != "" {
		t.Fatalf("network auth ApplyEnv mismatch: %+v", cfg.Network)
	}
	st := cfg.Streaming
	if st.DASHEnabled || st.TrackSelection != "video_only" || len(st.AudioLanguages) != 0 ||
		!slices.Equal(st.SubtitleLanguages, []string{"zh-Hans", "en-US"}) ||
		st.HLSLiveMaxDuration.Std() != 45*time.Minute ||
		st.HLSLiveMaxBytes.Bytes() != 512*(1<<20) ||
		st.HLSLiveStallTimeout.Std() != 20*time.Second || !st.HLSLiveFromStart {
		t.Fatalf("streaming ApplyEnv mismatch: %+v", st)
	}
}

func TestStreamingAndNetworkAuth_InvalidYAMLRejected(t *testing.T) {
	defer goleak.VerifyNone(t)

	longLang := strings.Repeat("a", 65)
	tooManyLangs := strings.Repeat(`"en",`, 65)
	cases := []struct {
		name string
		yaml string
	}{
		{"cookies_whitespace", "network:\n  cookies_file: \"   \"\n"},
		{"cookies_ctrl", "network:\n  cookies_file: \"/tmp/a\\nb\"\n"},
		{"netrc_path_whitespace", "network:\n  netrc_path: \"   \"\n"},
		{"netrc_path_nul", "network:\n  netrc_path: \"/tmp/a\\x00b\"\n"},
		{"track_selection_invalid", "streaming:\n  track_selection: \"audio_only\"\n"},
		{"track_selection_ctrl", "streaming:\n  track_selection: \"all\\t\"\n"},
		{"audio_lang_empty", "streaming:\n  audio_languages: [\"en\", \"  \"]\n"},
		{"audio_lang_ctrl", "streaming:\n  audio_languages: [\"en\\n\"]\n"},
		{"audio_lang_too_long", "streaming:\n  audio_languages: [\"" + longLang + "\"]\n"},
		{"audio_lang_too_many", "streaming:\n  audio_languages: [" + strings.TrimSuffix(tooManyLangs, ",") + "]\n"},
		{"sub_lang_empty", "streaming:\n  subtitle_languages: [\"\"]\n"},
		{"live_max_dur_negative", "streaming:\n  hls_live_max_duration: \"-1s\"\n"},
		{"live_max_bytes_negative", "streaming:\n  hls_live_max_bytes: \"-1\"\n"},
		{"live_max_bytes_bad_unit", "streaming:\n  hls_live_max_bytes: \"10TB\"\n"},
		{"live_max_bytes_ctrl", "streaming:\n  hls_live_max_bytes: \"10M\\t\"\n"},
		{"live_stall_too_small", "streaming:\n  hls_live_stall_timeout: \"4s\"\n"},
		{"live_stall_zero", "streaming:\n  hls_live_stall_timeout: \"0s\"\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := config.LoadFromReader(strings.NewReader(tc.yaml), nil); !errors.Is(err, config.ErrInvalidConfig) {
				t.Fatalf("LoadFromReader(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}
}

func TestStreamingAndNetworkAuth_InvalidEnvAndSparseRejected(t *testing.T) {
	defer goleak.VerifyNone(t)

	badEnvs := []struct {
		name string
		env  streamingStubEnv
	}{
		{"cookies_whitespace", streamingStubEnv{config.EnvNetworkCookiesFile: "   "}},
		{"cookies_newline", streamingStubEnv{config.EnvNetworkCookiesFile: "/etc/a\nb"}},
		{"netrc_enabled_bad_bool", streamingStubEnv{config.EnvNetworkNetrcEnabled: "yes"}},
		{"netrc_path_whitespace", streamingStubEnv{config.EnvNetworkNetrcPath: "\t "}},
		{"dash_enabled_bad_bool", streamingStubEnv{config.EnvStreamingDASHEnabled: "on"}},
		{"track_selection_invalid", streamingStubEnv{config.EnvStreamingTrackSelection: "best"}},
		{"audio_lang_ctrl", streamingStubEnv{config.EnvStreamingAudioLanguages: "en\tja"}},
		{"audio_lang_too_long", streamingStubEnv{config.EnvStreamingAudioLanguages: strings.Repeat("x", 65)}},
		{"sub_lang_ctrl", streamingStubEnv{config.EnvStreamingSubtitleLanguages: "zh\n"}},
		{"live_max_dur_bad", streamingStubEnv{config.EnvStreamingHLSLiveMaxDuration: "not-a-dur"}},
		{"live_max_dur_ctrl", streamingStubEnv{config.EnvStreamingHLSLiveMaxDuration: "10s\n"}},
		{"live_max_bytes_bad", streamingStubEnv{config.EnvStreamingHLSLiveMaxBytes: "xyz"}},
		{"live_max_bytes_ctrl", streamingStubEnv{config.EnvStreamingHLSLiveMaxBytes: "10M\n"}},
		{"live_stall_bad", streamingStubEnv{config.EnvStreamingHLSLiveStallTimeout: "bad"}},
		{"live_from_start_bad_bool", streamingStubEnv{config.EnvStreamingHLSLiveFromStart: "nope"}},
	}
	for _, tc := range badEnvs {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			if err := config.ApplyEnv(cfg, tc.env); !errors.Is(err, config.ErrInvalidConfig) {
				t.Errorf("ApplyEnv(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
			if _, _, err := config.ParseEnvToSparse(tc.env); !errors.Is(err, config.ErrInvalidConfig) {
				t.Errorf("ParseEnvToSparse(%s) err = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}

	assertStreamingRangeAndSparseRejections(t)
}

func assertStreamingRangeAndSparseRejections(t *testing.T) {
	t.Helper()
	// 验证 env 解析后经 Validate / ResolveLayers 拒收越界范围值。
	rangeEnvs := []streamingStubEnv{
		{config.EnvStreamingHLSLiveMaxDuration: "-5s"},
		{config.EnvStreamingHLSLiveStallTimeout: "4s"},
	}
	for _, env := range rangeEnvs {
		cfg := config.DefaultConfig()
		if err := config.ApplyEnv(cfg, env); err != nil {
			t.Fatalf("ApplyEnv(%v) unexpected parse error: %v", env, err)
		}
		if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("Validate(%v) err = %v, want ErrInvalidConfig", env, err)
		}
		layer, _, err := config.ParseEnvToSparse(env)
		if err != nil {
			t.Fatalf("ParseEnvToSparse(%v): %v", env, err)
		}
		if _, err := config.ResolveLayers(config.LayerStack{Env: layer}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("ResolveLayers(%v) err = %v, want ErrInvalidConfig", env, err)
		}
	}

	// 验证 SparseLayer 解码控制字符与非法字节数拒收。
	badSparse, err := config.FromRawMap(map[string]jsontext.Value{
		"streaming.hls_live_max_bytes": jsontext.Value(`"10M\t"`),
	})
	if err != nil {
		t.Fatalf("FromRawMap: %v", err)
	}
	if _, err := config.ResolveLayers(config.LayerStack{DB: badSparse}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveLayers(tab bytesize) err = %v, want ErrInvalidConfig", err)
	}

	// 验证直接构造的非法 StreamingConfig 被 Validate 拦截。
	negDur := config.DefaultConfig()
	negDur.Streaming.HLSLiveMaxDuration = algebraic.FromStdDuration(-time.Second)
	if err := negDur.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("Validate(neg duration) err = %v", err)
	}
	zeroSz := config.DefaultConfig()
	sz, err := option.NewByteSize(0)
	if err != nil {
		t.Fatalf("NewByteSize(0): %v", err)
	}
	zeroSz.Streaming.HLSLiveMaxBytes = sz
	if err := zeroSz.Validate(); err != nil {
		t.Fatalf("Validate(zero ByteSize) unexpected err = %v", err)
	}
}

func TestDefaultNetrcCandidatePaths(t *testing.T) {
	defer goleak.VerifyNone(t)

	if got := config.DefaultNetrcCandidatePaths(nil); got != nil {
		t.Fatalf("nil env = %v, want nil", got)
	}
	if got := config.DefaultNetrcCandidatePaths(streamingStubEnv{}); got != nil {
		t.Fatalf("empty env = %v, want nil", got)
	}
	if got := config.DefaultNetrcCandidatePaths(streamingStubEnv{"HOME": "/home/bad\nuser"}); got != nil {
		t.Fatalf("ctrl HOME = %v, want nil", got)
	}
	if got := config.DefaultNetrcCandidatePaths(streamingStubEnv{"HOME": "/home/alice/"}); !slices.Equal(got, []string{
		"/home/alice/.netrc",
		"/home/alice/_netrc",
	}) {
		t.Fatalf("Unix HOME = %v", got)
	}
	// 根目录（容器常见 HOME="/" 或多斜杠）与 Windows 根斜杠不得拼出双斜杠或 UNC 路径。
	for _, rootHome := range []string{"/", "///"} {
		if got := config.DefaultNetrcCandidatePaths(streamingStubEnv{"HOME": rootHome}); !slices.Equal(got, []string{
			"/.netrc",
			"/_netrc",
		}) {
			t.Fatalf("root HOME %q = %v", rootHome, got)
		}
	}
	if got := config.DefaultNetrcCandidatePaths(streamingStubEnv{"USERPROFILE": `\`}); !slices.Equal(got, []string{
		`\.netrc`,
		`\_netrc`,
	}) {
		t.Fatalf("backslash USERPROFILE = %v", got)
	}
	if got := config.DefaultNetrcCandidatePaths(streamingStubEnv{"USERPROFILE": `C:\Users\Alice\`}); !slices.Equal(got, []string{
		`C:\Users\Alice\.netrc`,
		`C:\Users\Alice\_netrc`,
	}) {
		t.Fatalf("Windows USERPROFILE = %v", got)
	}
	// HOME 优先于 USERPROFILE。
	if got := config.DefaultNetrcCandidatePaths(streamingStubEnv{
		"HOME":        "/home/bob",
		"USERPROFILE": `C:\Users\Bob`,
	}); !slices.Equal(got, []string{"/home/bob/.netrc", "/home/bob/_netrc"}) {
		t.Fatalf("HOME precedence = %v", got)
	}
}
