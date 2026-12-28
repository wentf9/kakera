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
	"github.com/wentf9/kakera/internal/routeprefix"
)

func TestCompatConfig_Defaults(t *testing.T) {
	defer goleak.VerifyNone(t)

	cfg := config.DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate(): %v", err)
	}
	if cfg.Compat.Aria2.Enabled || cfg.Compat.Aria2.PathPrefix != config.DefaultCompatAria2PathPrefix ||
		cfg.Compat.Aria2.Secret.IsValid() || cfg.Compat.Aria2.AllowShutdown {
		t.Fatalf("unexpected default Aria2 compat config: %+v", cfg.Compat.Aria2)
	}
	if cfg.Compat.QBittorrent.Enabled || cfg.Compat.QBittorrent.PathPrefix != config.DefaultCompatQBittorrentPathPrefix ||
		cfg.Compat.QBittorrent.Username != config.DefaultCompatUsername || cfg.Compat.QBittorrent.Password.IsValid() {
		t.Fatalf("unexpected default QBittorrent compat config: %+v", cfg.Compat.QBittorrent)
	}
	if cfg.Compat.Transmission.Enabled || cfg.Compat.Transmission.PathPrefix != config.DefaultCompatTransmissionPathPrefix ||
		cfg.Compat.Transmission.Username != config.DefaultCompatUsername || cfg.Compat.Transmission.Password.IsValid() {
		t.Fatalf("unexpected default Transmission compat config: %+v", cfg.Compat.Transmission)
	}
}

func TestValidateCompatPathPrefix(t *testing.T) {
	defer goleak.VerifyNone(t)

	valid := []string{
		"",
		"/compat/aria2",
		"/compat/qbittorrent",
		"/compat/transmission",
		"/qb",
		"/tr",
		"/jsonrpc",
		"/api",
		"/api/v1",
		"/api/v2",
		"/transmission/rpc",
		"/arr/qb-v2",
		"/dl_1/v1.0/~user",
		"/kakerav2",
		"/kakera-compat",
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
		"/healthz",
		"/healthz/live",
		"/metrics",
		"/metrics/prom",
		"/debug",
		"/debug/pprof",
		"/kakera",
		"/kakera/api/v1",
		"/kakera/api/v1/tasks",
		"/KAKERA/api/v1",
		"/" + strings.Repeat("a", 128),
	}
	for _, p := range invalid {
		err := config.ValidateCompatPathPrefix(p)
		if !errors.Is(err, config.ErrInvalidConfig) || !errors.Is(err, routeprefix.ErrInvalidPrefix) {
			t.Errorf("ValidateCompatPathPrefix(%q) = %v, want ErrInvalidConfig+ErrInvalidPrefix", p, err)
		}
	}
}

func TestCompatConfig_DisjointPrefixesAndFieldValidation(t *testing.T) {
	defer goleak.VerifyNone(t)

	allowedTriples := [][3]string{
		{"", "", ""},
		{"", "/qb", "/tr"},
		{"/a2", "", "/tr"},
		{"/a2", "/qb", ""},
		{"/api/v1", "", ""},
		{"/compat/aria2", "/compat/qbittorrent", "/compat/transmission"},
		{"/a", "/b", "/c"},
		{"/compat/aria2", "/compat/aria2-extra", "/compat/tr"},
	}
	for _, triple := range allowedTriples {
		cfg := config.DefaultConfig()
		cfg.Compat.Aria2.PathPrefix = triple[0]
		cfg.Compat.QBittorrent.PathPrefix = triple[1]
		cfg.Compat.Transmission.PathPrefix = triple[2]
		if err := cfg.Validate(); err != nil {
			t.Errorf("allowed triple %v failed Validate(): %v", triple, err)
		}
	}

	// Colliding or sub-path prefixes (including collisions against unprefixed intrinsic routes)
	// must fail closed unconditionally (even when disabled).
	collidingTriples := [][3]string{
		{"/arr", "/arr", "/tr"},
		{"/arr", "/ARR/qb", "/tr"},
		{"/compat/aria2", "/qb", "/QB"},
		{"/compat/aria2", "/qb", "/qb/sub"},
		{"/sub/aria2", "/compat/qb", "/sub"},
		{"", "/jsonrpc", ""},
		{"", "/JSONRPC/sub", ""},
		{"/api", "", ""},
		{"/api/v2", "", ""},
		{"/api/v2/sub", "", ""},
		{"/transmission", "", ""},
		{"/transmission/rpc", "", ""},
		{"", "", "/jsonrpc"},
		{"", "", "/api/v2"},
	}
	for _, triple := range collidingTriples {
		cfg := config.DefaultConfig()
		cfg.Compat.Aria2.PathPrefix = triple[0]
		cfg.Compat.QBittorrent.PathPrefix = triple[1]
		cfg.Compat.Transmission.PathPrefix = triple[2]
		err := cfg.Validate()
		if !errors.Is(err, config.ErrInvalidConfig) || !errors.Is(err, routeprefix.ErrPrefixConflict) {
			t.Errorf("colliding triple %v err = %v, want ErrInvalidConfig+ErrPrefixConflict", triple, err)
		}
	}

	assertCompatUsernameAndSecretValidation(t)
}

func assertCompatUsernameAndSecretValidation(t *testing.T) {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Compat.QBittorrent.Username = ""
	if err := cfg.Validate(); err != nil {
		t.Fatalf("empty username when disabled should be allowed: %v", err)
	}
	cfg.Compat.QBittorrent.Enabled = true
	if err := cfg.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("empty username when enabled err = %v, want ErrInvalidConfig", err)
	}
	for _, badUser := range []string{"   ", strings.Repeat("u", 129), "bad\tuser", "user:colon"} {
		c := config.DefaultConfig()
		c.Compat.QBittorrent.Username = badUser
		if err := c.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("bad qb username %q err = %v, want ErrInvalidConfig", badUser, err)
		}
	}
	c := config.DefaultConfig()
	c.Compat.Transmission.Username = "tr:user"
	if err := c.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("colon transmission username err = %v, want ErrInvalidConfig", err)
	}

	const pwCanary = "COMPAT_SECRET_CANARY_42"
	for _, tc := range []struct {
		name   string
		mutate func(*config.Config)
	}{
		{"aria2", func(c *config.Config) { c.Compat.Aria2.Secret = secret.New(pwCanary + "\x1f") }},
		{"qbittorrent", func(c *config.Config) { c.Compat.QBittorrent.Password = secret.New(pwCanary + "\x1f") }},
		{"transmission", func(c *config.Config) { c.Compat.Transmission.Password = secret.New(pwCanary + "\x1f") }},
	} {
		cfg := config.DefaultConfig()
		tc.mutate(cfg)
		err := cfg.Validate()
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("%s control-char secret err = %v, want ErrInvalidConfig", tc.name, err)
		}
		if strings.Contains(err.Error(), pwCanary) {
			t.Fatalf("%s validation error leaked secret: %q", tc.name, err.Error())
		}
	}
}

func TestCompatConfig_YAMLAndEnvAndLayersParity(t *testing.T) {
	defer goleak.VerifyNone(t)

	const yamlDoc = `
compat:
  aria2:
    enabled: true
    path_prefix: "/rpc-a2"
    secret: "a2-yaml-secret"
    allow_shutdown: false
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
		config.EnvCompatAria2AllowShutdown:   "true",
		config.EnvCompatAria2Secret:          "",
		config.EnvCompatQBittorrentPassword:  "",
		config.EnvCompatTransmissionEnabled:  "true",
		config.EnvCompatTransmissionUsername: "  prowlarr  ",
		config.EnvCompatTransmissionPassword: "tr-env-password",
	}

	directCfg, err := config.LoadFromReader(strings.NewReader(yamlDoc), env)
	if err != nil {
		t.Fatalf("LoadFromReader: %v", err)
	}
	yamlLayer, err := config.ParseYAMLBytesToSparse([]byte(yamlDoc))
	if err != nil {
		t.Fatalf("ParseYAMLBytesToSparse: %v", err)
	}
	envLayer, err := config.ParseEnvToSparse(env)
	if err != nil {
		t.Fatalf("ParseEnvToSparse: %v", err)
	}
	if envLayer.Has("compat.aria2.secret") || envLayer.Has("compat.qbittorrent.password") {
		t.Fatal("empty compat secret/password env must be ignored")
	}
	resolved, err := config.ResolveLayers(config.LayerStack{YAML: yamlLayer, Env: envLayer})
	if err != nil {
		t.Fatalf("ResolveLayers: %v", err)
	}

	for name, cfg := range map[string]*config.Config{"direct": directCfg, "layered": resolved.Config} {
		if !cfg.Compat.Aria2.Enabled || cfg.Compat.Aria2.PathPrefix != "/rpc-a2" ||
			!cfg.Compat.Aria2.AllowShutdown || !cfg.Compat.Aria2.Secret.EqualString("a2-yaml-secret") {
			t.Errorf("%s Aria2 mismatch: %+v", name, cfg.Compat.Aria2)
		}
		if !cfg.Compat.QBittorrent.Enabled || cfg.Compat.QBittorrent.PathPrefix != "/qb" ||
			cfg.Compat.QBittorrent.Username != "sonarr" || !cfg.Compat.QBittorrent.Password.EqualString("qb-yaml-password") {
			t.Errorf("%s QBittorrent mismatch: %+v", name, cfg.Compat.QBittorrent)
		}
		if !cfg.Compat.Transmission.Enabled || cfg.Compat.Transmission.PathPrefix != "/tr" ||
			cfg.Compat.Transmission.Username != "prowlarr" || !cfg.Compat.Transmission.Password.EqualString("tr-env-password") {
			t.Errorf("%s Transmission mismatch: %+v", name, cfg.Compat.Transmission)
		}
	}

	redactedPatch, err := config.FromRawMap(map[string]jsontext.Value{
		"compat.aria2.secret":          jsontext.Value(`"` + redact.Placeholder + `"`),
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
		t.Fatalf("expected all 3 redacted compat secrets to be stripped, got keys=%v", cleaned.Keys())
	}
}

func TestCompatConfig_EmptyPrefixAllowedAndRootSlashFailClosedAndTier1Guards(t *testing.T) {
	defer goleak.VerifyNone(t)

	for _, tc := range []struct {
		yaml   string
		envKey string
		cfgKey string
		get    func(*config.Config) string
	}{
		{
			"compat:\n  aria2:\n    path_prefix: \"\"\n",
			config.EnvCompatAria2PathPrefix,
			"compat.aria2.path_prefix",
			func(c *config.Config) string { return c.Compat.Aria2.PathPrefix },
		},
		{
			"compat:\n  qbittorrent:\n    path_prefix: \"\"\n",
			config.EnvCompatQBittorrentPathPrefix,
			"compat.qbittorrent.path_prefix",
			func(c *config.Config) string { return c.Compat.QBittorrent.PathPrefix },
		},
		{
			"compat:\n  transmission:\n    path_prefix: \"\"\n",
			config.EnvCompatTransmissionPathPrefix,
			"compat.transmission.path_prefix",
			func(c *config.Config) string { return c.Compat.Transmission.PathPrefix },
		},
	} {
		cfg, err := config.LoadFromReader(strings.NewReader(tc.yaml), nil)
		if err != nil || tc.get(cfg) != "" {
			t.Errorf("YAML empty %s = (%q, %v), want (\"\", nil)", tc.cfgKey, tc.get(cfg), err)
		}
		yamlNonEmpty := strings.Replace(tc.yaml, `""`, `"/custom"`, 1)
		cfgEnv, err := config.LoadFromReader(strings.NewReader(yamlNonEmpty), fakeEnv{tc.envKey: ""})
		if err != nil || tc.get(cfgEnv) != "" {
			t.Errorf("Env empty override %s = (%q, %v), want (\"\", nil)", tc.envKey, tc.get(cfgEnv), err)
		}
		patch := mustSparse(t, map[string]string{tc.cfgKey: `""`})
		res, err := config.ResolveLayers(config.LayerStack{
			YAML:    mustSparse(t, map[string]string{tc.cfgKey: `"/custom"`}),
			Runtime: patch,
		})
		if err != nil || tc.get(res.Config) != "" {
			t.Errorf("Patch empty %s = (%q, %v), want (\"\", nil)", tc.cfgKey, tc.get(res.Config), err)
		}
	}

	for _, tc := range []struct {
		yaml   string
		envKey string
		cfgKey string
	}{
		{"compat:\n  aria2:\n    path_prefix: \"/\"\n", config.EnvCompatAria2PathPrefix, "compat.aria2.path_prefix"},
		{"compat:\n  qbittorrent:\n    path_prefix: \"/kakera\"\n", config.EnvCompatQBittorrentPathPrefix, "compat.qbittorrent.path_prefix"},
		{"compat:\n  transmission:\n    path_prefix: \"/\"\n", config.EnvCompatTransmissionPathPrefix, "compat.transmission.path_prefix"},
	} {
		if _, err := config.LoadFromReader(strings.NewReader(tc.yaml), nil); !errors.Is(err, config.ErrInvalidConfig) || !errors.Is(err, routeprefix.ErrInvalidPrefix) {
			t.Errorf("YAML invalid %s err = %v, want ErrInvalidConfig+ErrInvalidPrefix", tc.cfgKey, err)
		}
		if _, err := config.LoadFromEnv(fakeEnv{tc.envKey: "/"}); !errors.Is(err, config.ErrInvalidConfig) || !errors.Is(err, routeprefix.ErrInvalidPrefix) {
			t.Errorf("Env invalid %s err = %v, want ErrInvalidConfig+ErrInvalidPrefix", tc.envKey, err)
		}
		patch := mustSparse(t, map[string]string{tc.cfgKey: `"/"`})
		if _, err := config.ResolveLayers(config.LayerStack{Runtime: patch}); !errors.Is(err, config.ErrInvalidConfig) || !errors.Is(err, routeprefix.ErrInvalidPrefix) {
			t.Errorf("Patch invalid %s err = %v, want ErrInvalidConfig+ErrInvalidPrefix", tc.cfgKey, err)
		}
	}

	// Explicit empty username in YAML overrides default "admin" and fails when enabled.
	const emptyUserYAML = "compat:\n  qbittorrent:\n    enabled: true\n    username: \"\"\n"
	if _, err := config.LoadFromReader(strings.NewReader(emptyUserYAML), nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("LoadFromReader empty enabled username err = %v, want ErrInvalidConfig", err)
	}

	// All 12 compat keys are Tier1 and must be rejected by DB layer.
	for _, key := range []string{
		"compat.aria2.allow_shutdown", "compat.aria2.enabled", "compat.aria2.path_prefix", "compat.aria2.secret",
		"compat.qbittorrent.enabled", "compat.qbittorrent.password", "compat.qbittorrent.path_prefix", "compat.qbittorrent.username",
		"compat.transmission.enabled", "compat.transmission.password", "compat.transmission.path_prefix", "compat.transmission.username",
	} {
		if _, err := config.DecodeDBSparse(map[string]string{key: `""`}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("DecodeDBSparse(%q) err = %v, want ErrInvalidConfig (Tier1)", key, err)
		}
	}

	assertCompatColonAndRuntimeControlRejection(t)
}

func assertCompatColonAndRuntimeControlRejection(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		yaml   string
		envKey string
		cfgKey string
	}{
		{"compat:\n  qbittorrent:\n    username: \"qb:user\"\n", config.EnvCompatQBittorrentUsername, "compat.qbittorrent.username"},
		{"compat:\n  transmission:\n    username: \"tr:user\"\n", config.EnvCompatTransmissionUsername, "compat.transmission.username"},
	} {
		if _, err := config.LoadFromReader(strings.NewReader(tc.yaml), nil); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("LoadFromReader(%s) err = %v", tc.cfgKey, err)
		}
		if _, err := config.ParseEnvToSparse(fakeEnv{tc.envKey: "bad:name"}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("ParseEnvToSparse(%s) err = %v", tc.cfgKey, err)
		}
		if _, err := config.ResolveLayers(config.LayerStack{Runtime: mustSparse(t, map[string]string{tc.cfgKey: `"bad:name"`})}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("ResolveLayers(%s) err = %v", tc.cfgKey, err)
		}
	}

	const canary = "RUNTIME_COMPAT_SECRET_77"
	for _, key := range []string{"compat.aria2.secret", "compat.qbittorrent.password", "compat.transmission.password"} {
		badPatch := mustSparse(t, map[string]string{key: `"` + canary + `\u007f"`})
		if _, err := config.ResolveLayers(config.LayerStack{Runtime: badPatch}); !errors.Is(err, config.ErrInvalidConfig) {
			t.Fatalf("ResolveLayers(%s) err = %v, want ErrInvalidConfig", key, err)
		} else if strings.Contains(err.Error(), canary) {
			t.Fatalf("ResolveLayers(%s) leaked secret canary: %q", key, err.Error())
		}
	}
}

func TestIsLoopbackListenAddr(t *testing.T) {
	defer goleak.VerifyNone(t)

	loopback := []string{
		"127.0.0.1",
		"127.2.3.4",
		"::1",
		"[::1]",
		"::1%lo0",
		"[::1%lo0]",
		"::ffff:127.0.0.1",
		"[::ffff:127.0.0.1]",
		"localhost",
		"LOCALHOST",
	}
	for _, addr := range loopback {
		ok, err := config.IsLoopbackListenAddr(addr)
		if err != nil || !ok {
			t.Errorf("IsLoopbackListenAddr(%q) = (%v, %v), want (true, nil)", addr, ok, err)
		}
	}

	nonLoopbackIPs := []string{
		"0.0.0.0",
		"::",
		"[::]",
		"::ffff:0.0.0.0",
		"192.168.1.10",
		"10.0.0.1",
		"fe80::1",
	}
	for _, addr := range nonLoopbackIPs {
		ok, err := config.IsLoopbackListenAddr(addr)
		if err != nil || ok {
			t.Errorf("IsLoopbackListenAddr(%q) = (%v, %v), want (false, nil)", addr, ok, err)
		}
	}

	invalidOrAmbiguous := []string{
		"",
		"   ",
		":6800",
		"127.0.0.1:6800",
		"[::1]:6800",
		"[127.0.0.1]",
		"127.1",
		"localhost.evil.com",
		"[localhost]",
		"example.com",
	}
	for _, addr := range invalidOrAmbiguous {
		ok, err := config.IsLoopbackListenAddr(addr)
		if ok || !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("IsLoopbackListenAddr(%q) = (%v, %v), want (false, ErrInvalidConfig)", addr, ok, err)
		}
	}
}

func TestCompatConfig_NonLoopbackAuthFailClosedMatrix(t *testing.T) {
	defer goleak.VerifyNone(t)

	// Disabled compat plugins on non-loopback require no credentials.
	cfgDisabled := config.DefaultConfig()
	cfgDisabled.Server.ListenAddr = "0.0.0.0"
	if err := cfgDisabled.Validate(); err != nil {
		t.Fatalf("disabled compat on 0.0.0.0 failed Validate(): %v", err)
	}

	// Enabled compat plugins on loopback require no credentials.
	for _, loopbackAddr := range []string{"127.0.0.1", "::1", "localhost", "::ffff:127.0.0.1"} {
		c := config.DefaultConfig()
		c.Server.ListenAddr = loopbackAddr
		c.Compat.Aria2.Enabled = true
		c.Compat.QBittorrent.Enabled = true
		c.Compat.Transmission.Enabled = true
		if err := c.Validate(); err != nil {
			t.Errorf("enabled compat on loopback %q failed Validate(): %v", loopbackAddr, err)
		}
	}

	// On non-loopback, empty/None/whitespace credentials fail closed EVEN when server.secret is set.
	plugins := []struct {
		name string
		set  func(*config.Config, secret.Box)
	}{
		{"aria2", func(c *config.Config, b secret.Box) { c.Compat.Aria2.Enabled = true; c.Compat.Aria2.Secret = b }},
		{"qbittorrent", func(c *config.Config, b secret.Box) {
			c.Compat.QBittorrent.Enabled = true
			c.Compat.QBittorrent.Password = b
		}},
		{"transmission", func(c *config.Config, b secret.Box) {
			c.Compat.Transmission.Enabled = true
			c.Compat.Transmission.Password = b
		}},
	}
	for _, listenAddr := range []string{"0.0.0.0", "::", "192.168.1.10", "example.com", "[127.0.0.1]"} {
		for _, p := range plugins {
			for _, badCred := range []secret.Box{secret.None(), secret.New(""), secret.New("   ")} {
				c := config.DefaultConfig()
				c.Server.ListenAddr = listenAddr
				c.Server.Secret = secret.New("main-server-secret-must-not-fallback")
				p.set(c, badCred)
				if err := c.Validate(); !errors.Is(err, config.ErrInvalidConfig) {
					t.Errorf("non-loopback %s (%s) with bad cred err = %v, want ErrInvalidConfig", p.name, listenAddr, err)
				}
			}
			cOK := config.DefaultConfig()
			cOK.Server.ListenAddr = listenAddr
			p.set(cOK, secret.New("strong-plugin-cred"))
			if err := cOK.Validate(); err != nil {
				t.Errorf("non-loopback %s (%s) with valid cred failed: %v", p.name, listenAddr, err)
			}
		}
	}

	// Verify both startup LoadFromReader and hot-reload ResolveLayers reject non-loopback without plugin credential.
	const nonLoopbackYAML = `
server:
  listen_addr: "0.0.0.0"
  secret: "server-secret-only"
compat:
  aria2:
    enabled: true
`
	if _, err := config.LoadFromReader(strings.NewReader(nonLoopbackYAML), nil); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("LoadFromReader non-loopback aria2 without secret err = %v, want ErrInvalidConfig", err)
	}
	rtPatch := mustSparse(t, map[string]string{
		"server.listen_addr":          `"0.0.0.0"`,
		"server.secret":               `"server-secret-only"`,
		"compat.qbittorrent.enabled":  `true`,
		"compat.qbittorrent.password": `"   "`,
	})
	if _, err := config.ResolveLayers(config.LayerStack{Runtime: rtPatch}); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("ResolveLayers hot-reload non-loopback whitespace password err = %v, want ErrInvalidConfig", err)
	}
}
