package cli

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/termstyle"
)

func TestConfigValueAndActionEnumsFailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	assertEnumFailClosed(t, ConfigValueKind(0), ConfigValueKind(99), []enumCase[ConfigValueKind]{
		{ConfigValueString, "string"},
		{ConfigValueBool, "bool"},
		{ConfigValueInt, "int"},
		{ConfigValueFloat, "float"},
		{ConfigValueStringSlice, "string_slice"},
		{ConfigValueJSON, "json"},
	})
	assertEnumFailClosed(t, ConfigActionKind(0), ConfigActionKind(99), []enumCase[ConfigActionKind]{
		{ConfigActionGet, "get"},
		{ConfigActionSet, "set"},
		{ConfigActionReset, "reset"},
		{ConfigActionReload, "reload"},
	})
	assertEnumFailClosed(t, ConfigResetScope(0), ConfigResetScope(99), []enumCase[ConfigResetScope]{
		{ConfigResetScopeAll, "all"},
		{ConfigResetScopeDB, "db"},
		{ConfigResetScopeRuntime, "runtime"},
	})

	for _, tc := range []struct {
		kind ConfigSecretKind
		want string
	}{
		{ConfigSecretNone, "none"},
		{ConfigSecretScalar, "scalar"},
		{ConfigSecretComposite, "composite"},
	} {
		if !tc.kind.IsValid() || tc.kind.String() != tc.want {
			t.Fatalf("ConfigSecretKind(%v) = (valid=%v, str=%q), want (true, %q)", tc.kind, tc.kind.IsValid(), tc.kind.String(), tc.want)
		}
	}
	if ConfigSecretKind(99).IsValid() || ConfigSecretKind(99).String() != "invalid" {
		t.Fatalf("out-of-range ConfigSecretKind must be invalid")
	}

	for _, tc := range []struct {
		raw  string
		want ConfigResetScope
		str  string
	}{
		{"all", ConfigResetScopeAll, "all"},
		{" DB ", ConfigResetScopeDB, "db"},
		{"RUNTIME", ConfigResetScopeRuntime, "runtime"},
	} {
		got, err := ParseConfigResetScope(tc.raw)
		if err != nil || !got.IsValid() || got != tc.want || got.String() != tc.str {
			t.Fatalf("ParseConfigResetScope(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
		}
	}
	if got, err := ParseConfigResetScope("yaml"); err == nil || got.IsValid() {
		t.Fatalf("ParseConfigResetScope(yaml) = (%v, %v), want invalid error", got, err)
	}
}

type failClosedEnum interface {
	IsValid() bool
	String() string
}

type enumCase[T failClosedEnum] struct {
	val  T
	want string
}

func assertEnumFailClosed[T failClosedEnum](t *testing.T, zero, unknown T, valid []enumCase[T]) {
	t.Helper()
	if zero.IsValid() || zero.String() != "invalid" {
		t.Fatalf("zero %T = (valid=%v, str=%q)", zero, zero.IsValid(), zero.String())
	}
	if unknown.IsValid() || unknown.String() != "invalid" {
		t.Fatalf("unknown %T must be invalid", unknown)
	}
	for _, tc := range valid {
		if !tc.val.IsValid() || tc.val.String() != tc.want {
			t.Fatalf("%T(%v) = (valid=%v, str=%q), want (true, %q)", tc.val, tc.val, tc.val.IsValid(), tc.val.String(), tc.want)
		}
	}
}

func TestConfigSchema_EncodeRuntimeConfigPatchValue(t *testing.T) {
	defer goleak.VerifyNone(t)

	cases := []struct {
		name    string
		key     string
		raw     string
		rawJSON bool
		want    string
	}{
		{name: "byte size zero stays string", key: "storage.disk_space_min_free", raw: "0", want: `"0"`},
		{name: "byte size suffix stays string", key: "storage.disk_buffer_budget", raw: "64M", want: `"64M"`},
		{name: "byte rate stays string", key: "schedule.default_limit", raw: "10M", want: `"10M"`},
		{name: "duration stays string", key: "bt.anti_leech.ban_ttl", raw: "30m", want: `"30m"`},
		{name: "seed time unlimited stays string", key: "download.seed_time", raw: "unlimited", want: `"unlimited"`},
		{name: "numeric server secret stays string", key: "server.secret", raw: "123456", want: `"123456"`},
		{name: "empty server secret stays empty string", key: "server.secret", raw: "", want: `""`},
		{name: "compat aria2 secret stays string", key: "compat.aria2.secret", raw: "654321", want: `"654321"`},
		{name: "url string does not html escape ampersand", key: "network.doh_url", raw: "https://dns.example/query?a=1&b=2", want: `"https://dns.example/query?a=1&b=2"`},
		{name: "bool true", key: "bt.enabled", raw: "true", want: `true`},
		{name: "bool false from 0", key: "api.enable_metrics", raw: "0", want: `false`},
		{name: "int port", key: "bt.listen_port", raw: "6881", want: `6881`},
		{name: "int zero", key: "storage.history_max_items", raw: "0", want: `0`},
		{name: "float ratio", key: "bt.anti_leech.max_upload_ratio", raw: "2.5", want: `2.5`},
		{name: "float negative zero normalized", key: "bt.anti_leech.max_progress_diff", raw: "-0.0", want: `0`},
		{name: "string slice csv", key: "network.dns_servers", raw: "1.1.1.1, 8.8.8.8", want: `["1.1.1.1","8.8.8.8"]`},
		{name: "string slice empty clears", key: "proxy.no_proxy", raw: "", want: `[]`},
		{name: "string slice whitespace clears", key: "proxy.no_proxy", raw: "   ", want: `[]`},
		{name: "string slice json array", key: "bt.anti_leech.allowed_client_names", raw: `["qBittorrent","Transmission,v4"]`, want: `["qBittorrent","Transmission,v4"]`},
		{name: "download header preserves embedded comma", key: "download.header", raw: "Accept: text/html, application/xml", want: `["Accept: text/html, application/xml"]`},
		{name: "download header empty clears", key: "download.header", raw: "", want: `[]`},
		{name: "download header json array", key: "download.header", raw: `["A: 1, 2","B: 3"]`, want: `["A: 1, 2","B: 3"]`},
		{name: "json rules array", key: "proxy.rules", raw: `[{"kind":"default","action":"direct"}]`, want: `[{"kind":"default","action":"direct"}]`},
		{name: "raw json override", key: "log.level", raw: ` "debug" `, rawJSON: true, want: `"debug"`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := encodeRuntimeConfigPatchValue(tc.key, tc.raw, tc.rawJSON)
			if err != nil {
				t.Fatalf("encodeRuntimeConfigPatchValue(%q, %q, %v) error: %v", tc.key, tc.raw, tc.rawJSON, err)
			}
			if string(got) != tc.want {
				t.Fatalf("got %s, want %s", string(got), tc.want)
			}
		})
	}
}

func TestConfigSchema_EncodeErrorsAndSecretRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const canary = "SuperSecretValue98765"
	badCases := []struct {
		name    string
		key     string
		raw     string
		rawJSON bool
	}{
		{name: "empty key", key: "", raw: canary},
		{name: "control char key", key: "log.level\n", raw: canary},
		{name: "unknown key", key: "does.not.exist", raw: canary},
		{name: "removed server.rpc_secret key", key: "server.rpc_secret", raw: canary},
		{name: "removed server.allow_origin_all key", key: "server.allow_origin_all", raw: "true"},
		{name: "bad bool", key: "bt.enabled", raw: "maybe-" + canary},
		{name: "bad int", key: "bt.listen_port", raw: "abc-" + canary},
		{name: "float for int", key: "bt.listen_port", raw: "6881.5"},
		{name: "bad float", key: "bt.anti_leech.max_upload_ratio", raw: "nope-" + canary},
		{name: "nan float", key: "bt.anti_leech.max_upload_ratio", raw: "NaN"},
		{name: "inf float", key: "bt.anti_leech.max_upload_ratio", raw: "+Inf"},
		{name: "bad json slice", key: "network.dns_servers", raw: `["` + canary + `", 123]`},
		{name: "download header ctrl char", key: "download.header", raw: "Authorization: Bearer " + canary + "\n"},
		{name: "download header bad json array", key: "download.header", raw: `["` + canary + `", 123]`},
		{name: "non-array json field", key: "proxy.rules", raw: canary},
		{name: "null json field", key: "hooks.webhooks", raw: "null"},
		{name: "malformed webhook json", key: "hooks.webhooks", raw: `[{"secret":"` + canary + `"`},
		{name: "raw json malformed on server.secret", key: "server.secret", raw: canary, rawJSON: true},
		{name: "raw json null on server.secret", key: "server.secret", raw: "null", rawJSON: true},
		{name: "raw json malformed on compat aria2 secret", key: "compat.aria2.secret", raw: canary, rawJSON: true},
		{name: "raw json malformed on compat qb password", key: "compat.qbittorrent.password", raw: canary, rawJSON: true},
		{name: "raw json malformed on compat tr password", key: "compat.transmission.password", raw: canary, rawJSON: true},
		{name: "raw json malformed on s3 secret", key: "extproto.s3.secret_access_key", raw: canary, rawJSON: true},
		{name: "raw json malformed on sftp password", key: "extproto.sftp.password", raw: canary, rawJSON: true},
		{name: "raw json malformed on sftp passphrase", key: "extproto.sftp.passphrase", raw: canary, rawJSON: true},
		{name: "raw json malformed on proxy.all_proxy", key: "proxy.all_proxy", raw: "http://u:" + canary + "@p:8080", rawJSON: true},
		{name: "raw json malformed on download.referer", key: "download.referer", raw: "https://example.com/?token=" + canary, rawJSON: true},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := encodeRuntimeConfigPatchValue(tc.key, tc.raw, tc.rawJSON)
			if !errors.Is(err, ErrInvalidArgs) {
				t.Fatalf("error = %v, want ErrInvalidArgs", err)
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatalf("error leaked secret canary: %q", err.Error())
			}
		})
	}
}

func TestConfigSchema_DownloadHeaderRepeatableAndDisplayRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	patch := make(map[string]jsontext.Value)
	if err := applyRuntimeConfigPatchEntry(patch, "download.header", "Accept: text/html, application/xml", false); err != nil {
		t.Fatalf("download.header 1: %v", err)
	}
	if err := applyRuntimeConfigPatchEntry(patch, "download.header", "Authorization: Bearer tok-1", false); err != nil {
		t.Fatalf("download.header 2: %v", err)
	}
	assertPatchJSON(t, patch, "download.header", `["Accept: text/html, application/xml","Authorization: Bearer tok-1"]`)

	// Empty clears previously accumulated headers.
	if err := applyRuntimeConfigPatchEntry(patch, "download.header", "", false); err != nil {
		t.Fatalf("download.header clear: %v", err)
	}
	assertPatchJSON(t, patch, "download.header", `[]`)

	// Display redaction for download.header, download.referer, and scalar secrets.
	gotHdr := formatConfigDisplayValue("download.header", []any{"Authorization: Bearer SecretHdr99", "X-App: Kakera"})
	if strings.Contains(gotHdr, "SecretHdr99") || !strings.Contains(gotHdr, "X-App: Kakera") {
		t.Fatalf("formatConfigDisplayValue(download.header) = %q", gotHdr)
	}
	gotRef := formatConfigDisplayValue("download.referer", "https://ref.example/?token=SecretRef88")
	if strings.Contains(gotRef, "SecretRef88") || !strings.Contains(gotRef, redact.Placeholder) {
		t.Fatalf("formatConfigDisplayValue(download.referer) = %q", gotRef)
	}
	gotAria := formatConfigDisplayValue("compat.aria2.secret", "AriaSecret77")
	if gotAria != redact.Placeholder {
		t.Fatalf("formatConfigDisplayValue(compat.aria2.secret) = %q, want %q", gotAria, redact.Placeholder)
	}
}

func TestConfig_ParseArgsGetAndSetForms(t *testing.T) {
	defer goleak.VerifyNone(t)

	bare := mustParseConfigArgs(t, []string{"config"})
	if bare.Action != ConfigActionGet || bare.OverridesOnly || len(bare.Keys) != 0 {
		t.Fatalf("bare config = %+v", bare)
	}

	bareFlags := mustParseConfigArgs(t, []string{"config", "--overrides-only", "--json", "log", "bt.anti_leech", "bt.*"})
	if bareFlags.Action != ConfigActionGet || !bareFlags.OverridesOnly || !bareFlags.Client.JSON ||
		!slices.Equal(bareFlags.Keys, []string{"log", "bt.anti_leech", "bt.*"}) {
		t.Fatalf("bareFlags = %+v", bareFlags)
	}

	bareSection := mustParseConfigArgs(t, []string{"config", "extproto.s3", "--json"})
	if bareSection.Action != ConfigActionGet || !bareSection.Client.JSON || !slices.Equal(bareSection.Keys, []string{"extproto.s3"}) {
		t.Fatalf("bareSection = %+v", bareSection)
	}

	explicitGet := mustParseConfigArgs(t, []string{"config", "get", "log.level", "--overrides-only"})
	if explicitGet.Action != ConfigActionGet || !explicitGet.OverridesOnly || !slices.Equal(explicitGet.Keys, []string{"log.level"}) {
		t.Fatalf("explicitGet = %+v", explicitGet)
	}

	setMulti := mustParseConfigArgs(t, []string{
		"config", "set", "--temporary",
		"log.level=debug",
		"bt.listen_port=6881",
		"storage.disk_space_min_free=0",
		"server.secret=123456",
		"network.dns_servers=1.1.1.1,8.8.8.8",
		"download.header=Accept: text/html, application/xml",
		"download.header=X-App: Kakera",
	})
	if setMulti.Action != ConfigActionSet || !setMulti.Temporary || len(setMulti.Patch) != 6 {
		t.Fatalf("setMulti = %+v", setMulti)
	}
	assertPatchJSON(t, setMulti.Patch, "storage.disk_space_min_free", `"0"`)
	assertPatchJSON(t, setMulti.Patch, "bt.listen_port", `6881`)
	assertPatchJSON(t, setMulti.Patch, "server.secret", `"123456"`)
	assertPatchJSON(t, setMulti.Patch, "network.dns_servers", `["1.1.1.1","8.8.8.8"]`)
	assertPatchJSON(t, setMulti.Patch, "download.header", `["Accept: text/html, application/xml","X-App: Kakera"]`)

	setSingle := mustParseConfigArgs(t, []string{"config", "set", "proxy.all_proxy", "http://proxy.local:8080/?k=v"})
	assertPatchJSON(t, setSingle.Patch, "proxy.all_proxy", `"http://proxy.local:8080/?k=v"`)

	setRaw := mustParseConfigArgs(t, []string{
		"config", "set", "--raw-json", "schedule.windows",
		`[{"days":["mon"],"start":"00:00","end":"06:00","limit":"5M"}]`,
	})
	if !setRaw.RawJSON || len(setRaw.Patch) != 1 {
		t.Fatalf("setRaw = %+v", setRaw)
	}
}

func TestConfig_ParseArgsResetReloadAndErrors(t *testing.T) {
	defer goleak.VerifyNone(t)

	resetDef := mustParseConfigArgs(t, []string{"config", "reset", "log.level", "bt.*"})
	if resetDef.Action != ConfigActionReset || resetDef.ResetScope != ConfigResetScopeAll || !slices.Equal(resetDef.Keys, []string{"log.level", "bt.*"}) {
		t.Fatalf("resetDef = %+v", resetDef)
	}
	resetDB := mustParseConfigArgs(t, []string{"config", "reset", "--scope", "db", "*"})
	if resetDB.ResetScope != ConfigResetScopeDB || !slices.Equal(resetDB.Keys, []string{"*"}) {
		t.Fatalf("resetDB = %+v", resetDB)
	}

	reloadForce := mustParseConfigArgs(t, []string{"config", "reload", "-f", "--json"})
	if reloadForce.Action != ConfigActionReload || !reloadForce.Force || !reloadForce.Client.JSON {
		t.Fatalf("reloadForce = %+v", reloadForce)
	}

	assertConfigParseErrorsAndRedaction(t)
}

func mustParseConfigArgs(t *testing.T, args []string) ConfigFlags {
	t.Helper()
	cmd, err := ParseArgs(args)
	if err != nil {
		t.Fatalf("ParseArgs(%v) error: %v", args, err)
	}
	if cmd.Kind != CommandConfig {
		t.Fatalf("ParseArgs(%v) Kind = %v, want CommandConfig", args, cmd.Kind)
	}
	return cmd.Config
}

func assertPatchJSON(t *testing.T, patch map[string]jsontext.Value, key, want string) {
	t.Helper()
	if got := string(patch[key]); got != want {
		t.Fatalf("patch[%q] = %s, want %s", key, got, want)
	}
}

func assertConfigParseErrorsAndRedaction(t *testing.T) {
	t.Helper()
	const canary = "ParseConfigCanary4242"
	errCases := []struct {
		name    string
		args    []string
		wantErr error
	}{
		{name: "unknown action", args: []string{"config", "bogus"}, wantErr: ErrInvalidArgs},
		{name: "removed config options subcommand", args: []string{"config", "options"}, wantErr: ErrInvalidArgs},
		{name: "removed config options set", args: []string{"config", "options", "set", "split=8"}, wantErr: ErrInvalidArgs},
		{name: "forgot set with server.secret redacts", args: []string{"config", "server.secret=" + canary}, wantErr: ErrInvalidArgs},
		{name: "forgot set with compat.aria2.secret redacts", args: []string{"config", "compat.aria2.secret=" + canary}, wantErr: ErrInvalidArgs},
		{name: "forgot set with proxy.all_proxy redacts", args: []string{"config", "proxy.all_proxy=http://u:" + canary + "@h:8080"}, wantErr: ErrInvalidArgs},
		{name: "set missing args", args: []string{"config", "set"}, wantErr: ErrInvalidArgs},
		{name: "set single arg no equals", args: []string{"config", "set", "log.level"}, wantErr: ErrInvalidArgs},
		{name: "set three args no equals", args: []string{"config", "set", "server.secret", canary, "extra"}, wantErr: ErrInvalidArgs},
		{name: "set empty key", args: []string{"config", "set", "=" + canary}, wantErr: ErrInvalidArgs},
		{name: "set bad raw json redacts secret", args: []string{"config", "set", "--raw-json", "server.secret=" + canary}, wantErr: ErrInvalidArgs},
		{name: "reset missing args", args: []string{"config", "reset"}, wantErr: ErrInvalidArgs},
		{name: "reset invalid scope", args: []string{"config", "reset", "--scope", "env", "log.*"}, wantErr: ErrInvalidFlag},
		{name: "reload unexpected positional", args: []string{"config", "reload", "server.secret=" + canary}, wantErr: ErrInvalidArgs},
		{name: "dashed secret flag error redacts", args: []string{"config", "---secret=" + canary}, wantErr: ErrInvalidFlag},
		{name: "dashed proxy-override flag error redacts", args: []string{"config", "---proxy-override=http://u:" + canary + "@p:8080"}, wantErr: ErrInvalidFlag},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, parseErr := ParseArgs(tc.args)
			if !errors.Is(parseErr, tc.wantErr) {
				t.Fatalf("ParseArgs(%v) err = %v, want %v", tc.args, parseErr, tc.wantErr)
			}
			if cmd.Kind != CommandInvalid {
				t.Fatalf("cmd.Kind = %v, want CommandInvalid", cmd.Kind)
			}
			if strings.Contains(parseErr.Error(), canary) {
				t.Fatalf("ParseArgs(%v) leaked secret canary: %q", tc.args, parseErr.Error())
			}
		})
	}
}

func sampleConfigSnapshotDTO() RuntimeConfigSnapshotDTO {
	return RuntimeConfigSnapshotDTO{
		Values: map[string]any{
			"log": map[string]any{
				"level":       "debug",
				"format":      "text",
				"file":        "",
				"max_size":    "10485760",
				"max_backups": float64(5),
			},
			"download": map[string]any{
				"split":   float64(16),
				"header":  []any{"Authorization: Bearer dlhdrsecret", "X-App: Kakera"},
				"referer": "https://ref.example/?token=dlrefsecret",
			},
			"bt": map[string]any{
				"enabled":     true,
				"listen_port": float64(6881),
				"anti_leech": map[string]any{
					"enabled":          true,
					"max_upload_ratio": float64(2.5),
					"allowed_cidrs":    []any{"10.0.0.0/8"},
				},
			},
			"compat": map[string]any{
				"aria2": map[string]any{
					"enabled": true,
					"secret":  "raw-aria2-secret",
				},
			},
			"proxy": map[string]any{
				"all_proxy": "http://u:secretpass@proxy.local:8080",
				"no_proxy":  []any{"localhost", "127.0.0.1"},
				"rules": []any{
					map[string]any{
						"kind":      "default",
						"pattern":   "",
						"action":    "proxy",
						"proxy_url": "http://ruleuser:rulepass@proxy.local:8080",
					},
				},
			},
			"hooks": map[string]any{
				"shell_timeout": "30s",
				"webhooks": []any{
					map[string]any{
						"url":     "https://hook.example/notify?token=hooktok",
						"secret":  "plain-webhook-secret",
						"headers": map[string]any{"Authorization": "Bearer hdrsecret", "X-Tag": "ok"},
					},
				},
			},
			"server": map[string]any{
				"listen_addr": "127.0.0.1",
				"listen_port": float64(6800),
				"secret":      redact.Placeholder,
			},
			"extproto": map[string]any{
				"s3": map[string]any{
					"region":            "us-east-1",
					"secret_access_key": "raw-s3-secret",
				},
			},
		},
		Sources: map[string]string{
			"log.level":                      "db",
			"log.format":                     "default",
			"log.file":                       "default",
			"log.max_size":                   "default",
			"log.max_backups":                "default",
			"download.split":                 "db",
			"download.header":                "db",
			"download.referer":               "db",
			"bt.enabled":                     "runtime",
			"bt.listen_port":                 "default",
			"bt.anti_leech.enabled":          "yaml",
			"bt.anti_leech.max_upload_ratio": "default",
			"bt.anti_leech.allowed_cidrs":    "default",
			"compat.aria2.enabled":           "yaml",
			"compat.aria2.secret":            "db",
			"proxy.all_proxy":                "env",
			"proxy.no_proxy":                 "default",
			"proxy.rules":                    "default",
			"hooks.shell_timeout":            "default",
			"hooks.webhooks":                 "default",
			"server.listen_addr":             "cli",
			"server.listen_port":             "default",
			"server.secret":                  "cli",
			"extproto.s3.region":             "default",
			"extproto.s3.secret_access_key":  "db",
		},
		Schema: ConfigSchemaDTO{
			Version:  1,
			Sections: []string{"bt", "compat", "download", "extproto", "hooks", "log", "proxy", "server"},
			Fields: []ConfigFieldSchemaDTO{
				{Key: "bt.enabled", Section: "bt", Tier: "tier2", ValueKind: "bool"},
				{Key: "compat.aria2.secret", Section: "compat", Tier: "tier1", ValueKind: "string", Privileged: true, HasSecret: true, SecretKind: "scalar"},
				{Key: "download.header", Section: "download", Tier: "tier2", ValueKind: "string_slice", HasSecret: true, SecretKind: "composite"},
				{Key: "download.referer", Section: "download", Tier: "tier2", ValueKind: "string", HasSecret: true, SecretKind: "composite"},
				{Key: "extproto.s3.region", Section: "extproto", Tier: "tier2", ValueKind: "string", Default: jsontext.Value(`""`)},
				{Key: "extproto.s3.secret_access_key", Section: "extproto", Tier: "tier2", ValueKind: "string", Default: jsontext.Value(`""`), HasSecret: true, SecretKind: "scalar"},
				{Key: "log.level", Section: "log", Tier: "tier2", ValueKind: "enum", EnumValues: []string{"debug", "info", "warn", "error"}},
				{Key: "server.listen_addr", Section: "server", Tier: "tier1", ValueKind: "string", Privileged: true, ReadOnly: true},
				{Key: "server.listen_port", Section: "server", Tier: "tier1", ValueKind: "int"},
				{Key: "server.secret", Section: "server", Tier: "tier1", ValueKind: "string", Privileged: true, HasSecret: true, SecretKind: "scalar"},
			},
		},
		DBOverrides:      []string{"log.level", "download.split", "extproto.s3.secret_access_key"},
		RuntimeOverrides: []string{"bt.enabled"},
		PendingFields:    []string{"bt.enabled"},
		BoundAddr:        "127.0.0.1:6800",
		ConfigFile:       "/etc/kakera/config.yaml",
		HasSecret:        true,
	}
}

type configMockServer struct {
	server       *httptest.Server
	gotPatchReq  PatchConfigRequest
	gotResetReq  ResetConfigRequest
	gotReloadReq ReloadConfigRequest
}

func newConfigMockServer(t *testing.T) *configMockServer {
	t.Helper()
	snap := sampleConfigSnapshotDTO()
	m := &configMockServer{}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/kakera/api/v1/config":
			_ = jsonv2.MarshalWrite(w, snap)
		case r.Method == http.MethodPatch && r.URL.Path == "/kakera/api/v1/config":
			_ = jsonv2.UnmarshalRead(r.Body, &m.gotPatchReq)
			_ = jsonv2.MarshalWrite(w, RuntimeConfigMutationDTO{
				Result: ReloadResultDTO{
					Reloaded:          true,
					Applied:           []string{"log.level"},
					DeferredUntilIdle: []string{"bt.listen_port"},
				},
				Snapshot: snap,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/config/reset":
			_ = jsonv2.UnmarshalRead(r.Body, &m.gotResetReq)
			_ = jsonv2.MarshalWrite(w, RuntimeConfigMutationDTO{
				Result: ReloadResultDTO{
					Reloaded: true,
					Applied:  []string{"log.level"},
				},
				Snapshot: snap,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/kakera/api/v1/config/reload":
			_ = jsonv2.UnmarshalRead(r.Body, &m.gotReloadReq)
			_ = jsonv2.MarshalWrite(w, ReloadResultDTO{
				Reloaded:        true,
				Applied:         []string{"log.level"},
				RequiresRestart: []string{"storage.state_dir"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return m
}

func runConfigCLI(t *testing.T, args []string, isTTY bool) string {
	t.Helper()
	cmd, err := ParseArgs(args)
	if err != nil {
		t.Fatalf("ParseArgs(%v): %v", args, err)
	}
	var out bytes.Buffer
	if err := RunClientCommand(context.Background(), cmd, &out, nil, isTTY, nil); err != nil {
		t.Fatalf("RunClientCommand(%v): %v", args, err)
	}
	return out.String()
}

func TestConfig_RunGetHTTPAndRendering(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock := newConfigMockServer(t)
	defer mock.server.Close()

	text := runConfigCLI(t, []string{"config", "--api-url", mock.server.URL, "--color", "never"}, false)
	if strings.Contains(text, "\x1b[") {
		t.Fatalf("plain output contains ANSI: %q", text)
	}
	for _, secretCanary := range []string{
		"secretpass", "rulepass", "hooktok", "plain-webhook-secret", "hdrsecret",
		"raw-s3-secret", "raw-aria2-secret", "dlhdrsecret", "dlrefsecret",
	} {
		if strings.Contains(text, secretCanary) {
			t.Fatalf("config get output leaked %q:\n%s", secretCanary, text)
		}
	}
	wantTokens := []string{
		"/etc/kakera/config.yaml",
		"127.0.0.1:6800",
		"Secret:",
		"configured",
		"log.level",
		"download.header",
		"bt.anti_leech.enabled",
		"proxy.rules",
		"hooks.webhooks",
		"tier1",
		"privileged",
		"read-only",
		"db-override",
		"runtime-override",
		"pending",
	}
	for _, want := range wantTokens {
		if !strings.Contains(text, want) {
			t.Errorf("config get output missing %q:\n%s", want, text)
		}
	}

	styled := runConfigCLI(t, []string{
		"config", "get", "--api-url", mock.server.URL,
		"--overrides-only", "--color", "always", "bt.anti_leech", "log",
	}, true)
	if !strings.Contains(styled, "\x1b[") {
		t.Fatal("expected ANSI sequences with --color=always")
	}
	plainFiltered := termstyle.StripANSI(styled)
	if !strings.Contains(plainFiltered, "log.level") || !strings.Contains(plainFiltered, "bt.anti_leech.enabled") || strings.Contains(plainFiltered, "log.format") {
		t.Fatalf("unexpected filtered overrides output:\n%s", plainFiltered)
	}

	jsonOut := runConfigCLI(t, []string{"config", "get", "--api-url", mock.server.URL, "--json", "extproto.s3"}, false)
	var filteredSnap RuntimeConfigSnapshotDTO
	if err := jsonv2.Unmarshal([]byte(jsonOut), &filteredSnap); err != nil {
		t.Fatalf("decode filtered json: %v", err)
	}
	if len(filteredSnap.Sources) != 2 || filteredSnap.Sources["extproto.s3.region"] != "default" {
		t.Fatalf("unexpected filtered snapshot sources: %+v", filteredSnap.Sources)
	}
	if len(filteredSnap.Schema.Fields) != 2 || !slices.Equal(filteredSnap.Schema.Sections, []string{"extproto"}) {
		t.Fatalf("filtered schema mismatch: %+v", filteredSnap.Schema)
	}
	if string(filteredSnap.Schema.Fields[0].Default) != `""` {
		t.Fatalf("filtered schema Default = %q, want empty JSON string preserved", string(filteredSnap.Schema.Fields[0].Default))
	}

	cmd, err := ParseArgs([]string{"config", "get", "--api-url", mock.server.URL, "nonexistent.section"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunClientCommand(context.Background(), cmd, &out, nil, false, nil); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("unmatched filter err = %v, want ErrInvalidArgs", err)
	}
}

func TestConfig_RunSetResetReloadHTTP(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock := newConfigMockServer(t)
	defer mock.server.Close()

	setOut := runConfigCLI(t, []string{
		"config", "set", "--api-url", mock.server.URL,
		"--temporary", "--color", "never",
		"log.level=debug", "bt.listen_port=6882",
	}, false)
	if !mock.gotPatchReq.Temporary || string(mock.gotPatchReq.Patch["log.level"]) != `"debug"` || string(mock.gotPatchReq.Patch["bt.listen_port"]) != `6882` {
		t.Fatalf("unexpected PatchConfigRequest: %+v", mock.gotPatchReq)
	}
	if !strings.Contains(setOut, "Updated") || !strings.Contains(setOut, "Applied: log.level") || !strings.Contains(setOut, "Deferred until idle: bt.listen_port") {
		t.Fatalf("unexpected config set output:\n%s", setOut)
	}

	resetJSON := runConfigCLI(t, []string{
		"config", "reset", "--api-url", mock.server.URL,
		"--scope", "db", "--json", "log.level", "bt.*",
	}, false)
	if mock.gotResetReq.Scope != "db" || !slices.Equal(mock.gotResetReq.Keys, []string{"log.level", "bt.*"}) {
		t.Fatalf("unexpected ResetConfigRequest: %+v", mock.gotResetReq)
	}
	var resetResp RuntimeConfigMutationDTO
	if err := jsonv2.Unmarshal([]byte(resetJSON), &resetResp); err != nil || !resetResp.Result.Reloaded {
		t.Fatalf("unexpected config reset JSON: %q err=%v", resetJSON, err)
	}

	reloadOut := runConfigCLI(t, []string{"config", "reload", "--api-url", mock.server.URL, "-f", "--color", "never"}, false)
	if !mock.gotReloadReq.Force {
		t.Fatal("expected ReloadConfigRequest.Force == true")
	}
	if !strings.Contains(reloadOut, "Reloaded") || !strings.Contains(reloadOut, "Requires restart: storage.state_dir") {
		t.Fatalf("unexpected config reload output:\n%s", reloadOut)
	}
}

func TestConfig_UsageAndFailClosedClientGuards(t *testing.T) {
	defer goleak.VerifyNone(t)

	usage := FormatConfigUsage("")
	for _, want := range []string{
		"kakera config [get]",
		"kakera config set",
		"kakera config reset",
		"kakera config reload",
		"--overrides-only",
		"--temporary",
		"--raw-json",
		"--scope",
		"--force",
		"download.header",
	} {
		if !strings.Contains(usage, want) {
			t.Errorf("FormatConfigUsage missing %q:\n%s", want, usage)
		}
	}
	if strings.Contains(usage, "config options") {
		t.Errorf("FormatConfigUsage must not mention removed config options:\n%s", usage)
	}
	if strings.Contains(usage, "\x1b[") {
		t.Fatalf("FormatConfigUsage must not emit ANSI escapes: %q", usage)
	}

	var zeroClient APIClient
	ctx := context.Background()
	if _, err := zeroClient.GetConfig(ctx); !errors.Is(err, ErrInvalidAPIConfig) {
		t.Fatalf("zero.GetConfig err = %v, want ErrInvalidAPIConfig", err)
	}
	if _, err := zeroClient.PatchConfig(ctx, PatchConfigRequest{}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("empty PatchConfig err = %v, want ErrInvalidArgs", err)
	}
	if _, err := zeroClient.ResetConfig(ctx, ResetConfigRequest{}); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("empty ResetConfig err = %v, want ErrInvalidArgs", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c, err := NewAPIClient(APIClientConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	var buf bytes.Buffer
	if err := runConfigCommand(ctx, c, ConfigFlags{}, false, &buf, termstyle.NewStyler(false)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("zero ConfigActionKind err = %v, want ErrInvalidArgs", err)
	}
	if err := runConfigCommand(ctx, c, ConfigFlags{Action: ConfigActionReset, Keys: []string{"log.level"}}, false, &buf, termstyle.NewStyler(false)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("zero ConfigResetScope err = %v, want ErrInvalidArgs", err)
	}
}

func TestConfigSchema_All155FieldsEncodeAndSecretGuards(t *testing.T) {
	defer goleak.VerifyNone(t)

	fields := AllRuntimeConfigFieldMeta()
	if len(fields) != 155 {
		t.Fatalf("AllRuntimeConfigFieldMeta() count = %d, want 155", len(fields))
	}
	var scalarSecrets, compositeSecrets int
	for i, meta := range fields {
		if i > 0 && fields[i-1].Key >= meta.Key {
			t.Fatalf("AllRuntimeConfigFieldMeta() not strictly sorted at index %d: %q >= %q", i, fields[i-1].Key, meta.Key)
		}
		if _, found := LookupRuntimeConfigFieldMeta(meta.Key); !found {
			t.Fatalf("LookupRuntimeConfigFieldMeta(%q) returned false", meta.Key)
		}
		assertConfigFieldEncodeAndSecretGuard(t, meta)
		switch meta.SecretKind {
		case ConfigSecretScalar:
			scalarSecrets++
		case ConfigSecretComposite:
			compositeSecrets++
		}
	}
	if scalarSecrets != 7 || compositeSecrets != 5 {
		t.Fatalf("secret kind counts = (scalar=%d, composite=%d), want (7, 5)", scalarSecrets, compositeSecrets)
	}
}

func assertConfigFieldEncodeAndSecretGuard(t *testing.T, meta RuntimeConfigFieldMeta) {
	t.Helper()
	if meta.HasSecret != (meta.SecretKind != ConfigSecretNone) {
		t.Fatalf("field %s HasSecret=%v inconsistent with SecretKind=%s", meta.Key, meta.HasSecret, meta.SecretKind)
	}
	sampleRaw, wantJSON := sampleRawAndExpectedJSON(t, meta)
	got, err := encodeRuntimeConfigPatchValue(meta.Key, sampleRaw, false)
	if err != nil {
		t.Fatalf("encode %s (%s): %v", meta.Key, meta.Kind, err)
	}
	if string(got) != wantJSON {
		t.Fatalf("encode %s = %s, want %s", meta.Key, string(got), wantJSON)
	}
	if !meta.HasSecret {
		return
	}
	const secretCanary = "All155SecretCanaryXYZ"
	_, rawErr := encodeRuntimeConfigPatchValue(meta.Key, "{broken-"+secretCanary, true)
	if !errors.Is(rawErr, ErrInvalidArgs) {
		t.Fatalf("malformed raw-json for secret field %s err = %v, want ErrInvalidArgs", meta.Key, rawErr)
	}
	if strings.Contains(rawErr.Error(), secretCanary) {
		t.Fatalf("secret field %s leaked canary in error: %q", meta.Key, rawErr.Error())
	}
}

func sampleRawAndExpectedJSON(t *testing.T, meta RuntimeConfigFieldMeta) (string, string) {
	t.Helper()
	switch meta.Kind {
	case ConfigValueString:
		return "val-123", `"val-123"`
	case ConfigValueBool:
		return "true", `true`
	case ConfigValueInt:
		return "42", `42`
	case ConfigValueFloat:
		return "1.25", `1.25`
	case ConfigValueStringSlice:
		if meta.Key == downloadHeaderConfigKey {
			return "a,b", `["a,b"]`
		}
		return "a,b", `["a","b"]`
	case ConfigValueJSON:
		return `[]`, `[]`
	default:
		t.Fatalf("unexpected kind %v for %s", meta.Kind, meta.Key)
		return "", ""
	}
}

func TestConfig_EdgeCasesRenderingAndDoubleDash(t *testing.T) {
	defer goleak.VerifyNone(t)

	cmd, err := ParseArgs([]string{"config", "set", "--", "bt.peer_id_prefix", "-KK2000-"})
	if err != nil {
		t.Fatalf("ParseArgs double-dash: %v", err)
	}
	if string(cmd.Config.Patch["bt.peer_id_prefix"]) != `"-KK2000-"` {
		t.Fatalf("bt.peer_id_prefix patch = %s, want \"-KK2000-\"", string(cmd.Config.Patch["bt.peer_id_prefix"]))
	}

	if matchConfigFilter("log", "logger.level") {
		t.Fatal("section filter 'log' must not match 'logger.level'")
	}
	if !matchConfigFilter("bt.*", "bt.anti_leech.enabled") {
		t.Fatal("wildcard 'bt.*' must match 'bt.anti_leech.enabled'")
	}
	if !matchConfigFilter("*.enabled", "bt.anti_leech.enabled") || matchConfigFilter("*.enabled", "bt.listen_port") {
		t.Fatal("wildcard '*.enabled' mismatch")
	}

	styler := termstyle.NewStyler(false)
	var buf bytes.Buffer

	defaultSnap := RuntimeConfigSnapshotDTO{
		Values:  map[string]any{"log": map[string]any{"level": "info"}},
		Sources: map[string]string{"log.level": "default"},
	}
	if err := RenderConfigSnapshot(&buf, defaultSnap, []string{"log"}, true, styler); err != nil {
		t.Fatalf("RenderConfigSnapshot empty overrides: %v", err)
	}
	if !strings.Contains(buf.String(), "No active configuration overrides.") {
		t.Fatalf("expected empty overrides notice, got:\n%s", buf.String())
	}

	buf.Reset()
	if err := RenderConfigReloadResult(&buf, ReloadResultDTO{Unchanged: true}, styler); err != nil {
		t.Fatalf("RenderConfigReloadResult unchanged: %v", err)
	}
	if strings.TrimSpace(buf.String()) != "Unchanged" {
		t.Fatalf("unchanged reload output = %q, want %q", buf.String(), "Unchanged")
	}

	buf.Reset()
	if err := RenderConfigReloadResult(&buf, ReloadResultDTO{RequiresRestart: []string{"storage.db_name"}}, styler); err != nil {
		t.Fatalf("RenderConfigReloadResult restart: %v", err)
	}
	if !strings.Contains(buf.String(), "Restart required") || !strings.Contains(buf.String(), "Requires restart: storage.db_name") {
		t.Fatalf("restart-only reload output = %q", buf.String())
	}

	buf.Reset()
	ansiSnap := RuntimeConfigSnapshotDTO{
		Values:     map[string]any{"bt": map[string]any{"user_agent": "\x1b[31mEvilUA\x1b[0m"}},
		Sources:    map[string]string{"bt.user_agent": "db"},
		ConfigFile: "\x1b[32m/etc/cfg.yaml\x1b[0m",
	}
	if err := RenderConfigSnapshot(&buf, ansiSnap, nil, false, styler); err != nil {
		t.Fatalf("RenderConfigSnapshot ANSI: %v", err)
	}
	if strings.Contains(buf.String(), "\x1b[") || !strings.Contains(buf.String(), "EvilUA") {
		t.Fatalf("expected stripped ANSI in config snapshot output:\n%q", buf.String())
	}
}
