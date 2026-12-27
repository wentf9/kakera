package config_test

import (
	"encoding/json/jsontext"
	"errors"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/internal/host/config"
)

func TestCompatConfig_Defaults(t *testing.T) {
	defer goleak.VerifyNone(t)

	cfg := config.DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate(): %v", err)
	}
	if cfg.Compat.QBittorrent.Enabled || cfg.Compat.QBittorrent.PathPrefix != "" ||
		cfg.Compat.QBittorrent.Username != config.DefaultCompatUsername || cfg.Compat.QBittorrent.Password.IsValid() {
		t.Fatalf("unexpected default QBittorrent compat config: %+v", cfg.Compat.QBittorrent)
	}
	if cfg.Compat.Transmission.Enabled || cfg.Compat.Transmission.PathPrefix != "" ||
		cfg.Compat.Transmission.Username != config.DefaultCompatUsername || cfg.Compat.Transmission.Password.IsValid() {
		t.Fatalf("unexpected default Transmission compat config: %+v", cfg.Compat.Transmission)
	}
}

func TestValidateCompatPathPrefix(t *testing.T) {
	defer goleak.VerifyNone(t)

	valid := []string{
		"",
		"/qb",
		"/tr",
		"/arr/qb-v2",
		"/dl_1/v1.0/~user",
		"/API2",
		"/api2",
		"/jsonrpc-proxy",
		"/healthz2",
		"/metrics-custom",
		"/debug-tools",
		"/" + strings.Repeat("a", 127),
	}
	for _, p := range valid {
		if err := config.ValidateCompatPathPrefix(p); err != nil {
			t.Errorf("ValidateCompatPathPrefix(%q) = %v, want nil", p, err)
		}
	}

	invalid := []string{
		"/",
		"qb",
		"/qb/",
		"/a//b",
		"/.",
		"/..",
		"/a/./b",
		"/a/../b",
		" /qb",
		"/qb ",
		"/q b",
		"/qb\t",
		"/qb\n",
		"/qb\r",
		"/qb\x00",
		"/qb\x1f",
		"/qb\x7f",
		"/qb?x=1",
		"/qb#frag",
		`/qb\sub`,
		"/qb%2f..",
		"/jsonrpc",
		"/jsonrpc/v2",
		"/JSONRPC",
		"/healthz",
		"/healthz/live",
		"/metrics",
		"/metrics/prom",
		"/debug",
		"/debug/pprof",
		"/api",
		"/api/v2",
		"/api/v2/tasks",
		"/API/v2",
		"/" + strings.Repeat("a", 128),
	}
	for _, p := range invalid {
		if err := config.ValidateCompatPathPrefix(p); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("ValidateCompatPathPrefix(%q) = %v, want ErrInvalidConfig", p, err)
		}
	}
}

func TestCompatConfig_CrossProtocolRouteCollisionAndValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Allowed combinations when both protocols are enabled.
	allowedPairs := [][2]string{
		{"", ""},
		{"/qb", "/tr"},
		{"/arr", "/arr"},
		{"/qb", "/qb/api"},
		{"/transmission", ""},
	}
	for _, pair := range allowedPairs {
		cfg := config.DefaultConfig()
		cfg.Compat.QBittorrent.Enabled = true
		cfg.Compat.QBittorrent.PathPrefix = pair[0]
		cfg.Compat.Transmission.Enabled = true
		cfg.Compat.Transmission.PathPrefix = pair[1]
		if err := cfg.Validate(); err != nil {
			t.Errorf("allowed pair (%q, %q) failed Validate(): %v", pair[0], pair[1], err)
		}
	}

	// Colliding mount paths when both enabled must be rejected.
	collidingPairs := [][2]string{
		{"/transmission/rpc", ""},
		{"/transmission/rpc/sub", ""},
		{"/Transmission/RPC", ""},
		{"/qb", "/qb/api/v2"},
		{"/qb", "/qb/api/v2/torrents"},
		{"/QB", "/qb/api/v2"},
		{"/arr/transmission/rpc", "/arr"},
		{"/arr/transmission/rpc/extra", "/arr"},
	}
	for _, pair := range collidingPairs {
		cfg := config.DefaultConfig()
		cfg.Compat.QBittorrent.Enabled = true
		cfg.Compat.QBittorrent.PathPrefix = pair[0]
		cfg.Compat.Transmission.Enabled = true
		cfg.Compat.Transmission.PathPrefix = pair[1]
		if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("colliding pair (%q, %q) err = %v, want ErrInvalidConfig", pair[0], pair[1], err)
		}

		// When only one protocol is enabled, the same prefixes do not collide.
		cfg.Compat.Transmission.Enabled = false
		if err := cfg.Validate(); err != nil {
			t.Errorf("pair (%q, %q) with transmission disabled failed Validate(): %v", pair[0], pair[1], err)
		}
	}

	// Username validation rules.
	cfg := config.DefaultConfig()
	cfg.Compat.QBittorrent.Username = ""
	if err := cfg.Validate(); err != nil {
		t.Fatalf("empty username when disabled should be allowed: %v", err)
	}
	cfg.Compat.QBittorrent.Enabled = true
	if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("empty username when enabled err = %v, want ErrInvalidConfig", err)
	}
	cfg.Compat.QBittorrent.Username = "   "
	if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("whitespace-only username err = %v, want ErrInvalidConfig", err)
	}
	cfg.Compat.QBittorrent.Username = strings.Repeat("u", 129)
	if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("129-byte username err = %v, want ErrInvalidConfig", err)
	}
	cfg.Compat.QBittorrent.Username = "bad\tuser"
	if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("control-char username err = %v, want ErrInvalidConfig", err)
	}
	cfg.Compat.QBittorrent.Username = "user:colon"
	if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("colon qb username err = %v, want ErrInvalidConfig", err)
	}
	cfg.Compat.QBittorrent.Username = "admin"
	cfg.Compat.Transmission.Username = "tr:user"
	if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("colon transmission username err = %v, want ErrInvalidConfig", err)
	}

	// Password control char rejection without leaking secret.
	const pwCanary = "COMPAT_SECRET_CANARY_42"
	cfg = config.DefaultConfig()
	cfg.Compat.Transmission.Password = secret.New(pwCanary + "\x1f")
	err := cfg.Validate()
	if !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("control-char password err = %v, want ErrInvalidConfig", err)
	}
	if strings.Contains(err.Error(), pwCanary) {
		t.Fatalf("password validation error leaked secret: %q", err.Error())
	}
}

func TestCompatConfig_YAMLAndEnvAndLayersParity(t *testing.T) {
	defer goleak.VerifyNone(t)

	const yamlDoc = `
compat:
  qbittorrent:
    enabled: true
    path_prefix: "/qb"
    username: "sonarr"
    password: "qb-yaml-password"
  transmission:
    enabled: false
    path_prefix: "/tr"
    username: "radarr"
    password: "tr-yaml-password"
`
	env := fakeEnv{
		config.EnvCompatQBittorrentPathPrefix: "",
		config.EnvCompatQBittorrentPassword:   "", // empty password env must be ignored like EnvRPCSecret
		config.EnvCompatTransmissionEnabled:   "true",
		config.EnvCompatTransmissionUsername:  "  prowlarr  ",
		config.EnvCompatTransmissionPassword:  "tr-env-password",
	}

	directCfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), env)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}

	yamlLayer, yamlDL, err := config.ParseYAMLBytesToSparse([]byte(yamlDoc))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse: %v", err)
	}
	envLayer, envDL, err := config.ParseEnvToSparse(env)
	if err != nil {
		t.Fatalf("ParseEnvToSparse: %v", err)
	}
	if envLayer.Has("compat.qbittorrent.password") {
		t.Fatal("empty KAKERA_COMPAT_QBITTORRENT_PASSWORD must be ignored")
	}
	if !envLayer.Has("compat.qbittorrent.path_prefix") {
		t.Fatal("empty KAKERA_COMPAT_QBITTORRENT_PATH_PREFIX must override YAML path_prefix")
	}
	resolved, err := config.ResolveLayers(config.LayerStack{
		YAML:         yamlLayer,
		Env:          envLayer,
		YAMLDownload: yamlDL,
		EnvDownload:  envDL,
	})
	if err != nil {
		t.Fatalf("ResolveLayers: %v", err)
	}

	for name, cfg := range map[string]*config.Config{"direct": directCfg, "layered": resolved.Config} {
		if !cfg.Compat.QBittorrent.Enabled ||
			cfg.Compat.QBittorrent.PathPrefix != "" ||
			cfg.Compat.QBittorrent.Username != "sonarr" ||
			!cfg.Compat.QBittorrent.Password.EqualString("qb-yaml-password") {
			t.Errorf("%s QBittorrent mismatch: %+v", name, cfg.Compat.QBittorrent)
		}
		if !cfg.Compat.Transmission.Enabled ||
			cfg.Compat.Transmission.PathPrefix != "/tr" ||
			cfg.Compat.Transmission.Username != "prowlarr" ||
			!cfg.Compat.Transmission.Password.EqualString("tr-env-password") {
			t.Errorf("%s Transmission mismatch: %+v", name, cfg.Compat.Transmission)
		}
	}

	// Explicit empty username in YAML overrides default "admin" and fails when enabled.
	const emptyUserYAML = "compat:\n  qbittorrent:\n    enabled: true\n    username: \"\"\n"
	if _, err := config.LoadFromReader(strings.NewReader(emptyUserYAML), nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("LoadFromReader empty enabled username err = %v, want ErrInvalidConfig", err)
	}
	yl2, dl2, err := config.ParseYAMLBytesToSparse([]byte(emptyUserYAML))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse(emptyUserYAML): %v", err)
	}
	if _, err := config.ResolveLayers(config.LayerStack{YAML: yl2, YAMLDownload: dl2}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveLayers empty enabled username err = %v, want ErrInvalidConfig", err)
	}

	redactedPatch, err := config.FromRawMap(map[string]jsontext.Value{
		"compat.qbittorrent.password":  jsontext.Value(`"` + redact.Placeholder + `"`),
		"compat.transmission.password": jsontext.Value(`"` + redact.Placeholder + `"`),
	})
	if err != nil {
		t.Fatalf("FromRawMap(redacted): %v", err)
	}
	cleaned, err := config.ResolveRedactedPatch(resolved.Config, redactedPatch)
	if err != nil {
		t.Fatalf("ResolveRedactedPatch(compat): %v", err)
	}
	if cleaned.Len() != 0 {
		t.Fatalf("expected both redacted compat passwords to be stripped, got keys=%v", cleaned.Keys())
	}
}

func TestCompatConfig_ColonUsernameTier1AndControlPasswordRejection(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Colon in username is rejected across YAML, env, and sparse runtime layers for both protocols.
	for _, tc := range []struct {
		yaml   string
		envKey string
		cfgKey string
	}{
		{"compat:\n  qbittorrent:\n    username: \"qb:user\"\n", config.EnvCompatQBittorrentUsername, "compat.qbittorrent.username"},
		{"compat:\n  transmission:\n    username: \"tr:user\"\n", config.EnvCompatTransmissionUsername, "compat.transmission.username"},
	} {
		if _, err := config.LoadFromReader(strings.NewReader(tc.yaml), nil); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("LoadFromReader(%s) err = %v, want ErrInvalidConfig", tc.cfgKey, err)
		}
		if _, err := config.LoadFromEnv(fakeEnv{tc.envKey: "bad:name"}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("LoadFromEnv(%s) err = %v, want ErrInvalidConfig", tc.envKey, err)
		}
		if _, _, err := config.ParseEnvToSparse(fakeEnv{tc.envKey: "bad:name"}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("ParseEnvToSparse(%s) err = %v, want ErrInvalidConfig", tc.envKey, err)
		}
		colonPatch, err := config.FromRawMap(map[string]jsontext.Value{tc.cfgKey: jsontext.Value(`"bad:name"`)})
		if err != nil {
			t.Fatalf("FromRawMap(%s): %v", tc.cfgKey, err)
		}
		if _, err := config.ResolveLayers(config.LayerStack{Runtime: colonPatch}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("ResolveLayers(%s) err = %v, want ErrInvalidConfig", tc.cfgKey, err)
		}
	}

	// Tier1 keys must be rejected by DB layer.
	for _, key := range []string{
		"compat.qbittorrent.enabled",
		"compat.qbittorrent.password",
		"compat.qbittorrent.path_prefix",
		"compat.qbittorrent.username",
		"compat.transmission.enabled",
		"compat.transmission.password",
		"compat.transmission.path_prefix",
		"compat.transmission.username",
	} {
		if _, err := config.DecodeDBSparse(map[string]string{key: `""`}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("DecodeDBSparse(%q) err = %v, want ErrInvalidConfig (Tier1)", key, err)
		}
	}

	// Sparse runtime layer rejects control-char password without secret leakage.
	const canary = "RUNTIME_COMPAT_SECRET_77"
	badPatch, err := config.FromRawMap(map[string]jsontext.Value{
		"compat.qbittorrent.password": jsontext.Value(`"` + canary + `\u007f"`),
	})
	if err != nil {
		t.Fatalf("FromRawMap: %v", err)
	}
	if _, err := config.ResolveLayers(config.LayerStack{Runtime: badPatch}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveLayers control-char password err = %v, want ErrInvalidConfig", err)
	} else if strings.Contains(err.Error(), canary) {
		t.Fatalf("ResolveLayers leaked password canary: %q", err.Error())
	}
}
