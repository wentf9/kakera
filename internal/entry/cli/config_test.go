package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/internal/entry/api"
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
		{ConfigActionOptions, "options"},
	})
	assertEnumFailClosed(t, ConfigOptionsActionKind(0), ConfigOptionsActionKind(99), []enumCase[ConfigOptionsActionKind]{
		{ConfigOptionsActionGet, "get"},
		{ConfigOptionsActionSet, "set"},
	})
	assertEnumFailClosed(t, ConfigResetScope(0), ConfigResetScope(99), []enumCase[ConfigResetScope]{
		{ConfigResetScopeAll, "all"},
		{ConfigResetScopeDB, "db"},
		{ConfigResetScopeRuntime, "runtime"},
	})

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
		{name: "numeric rpc secret stays string", key: "server.rpc_secret", raw: "123456", want: `"123456"`},
		{name: "empty rpc secret stays empty string", key: "server.rpc_secret", raw: "", want: `""`},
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
		{name: "bad bool", key: "bt.enabled", raw: "maybe-" + canary},
		{name: "bad int", key: "bt.listen_port", raw: "abc-" + canary},
		{name: "float for int", key: "bt.listen_port", raw: "6881.5"},
		{name: "bad float", key: "bt.anti_leech.max_upload_ratio", raw: "nope-" + canary},
		{name: "nan float", key: "bt.anti_leech.max_upload_ratio", raw: "NaN"},
		{name: "inf float", key: "bt.anti_leech.max_upload_ratio", raw: "+Inf"},
		{name: "bad json slice", key: "network.dns_servers", raw: `["` + canary + `", 123]`},
		{name: "non-array json field", key: "proxy.rules", raw: canary},
		{name: "null json field", key: "hooks.webhooks", raw: "null"},
		{name: "malformed webhook json", key: "hooks.webhooks", raw: `[{"secret":"` + canary + `"`},
		{name: "raw json malformed on rpc_secret", key: "server.rpc_secret", raw: canary, rawJSON: true},
		{name: "raw json null on rpc_secret", key: "server.rpc_secret", raw: "null", rawJSON: true},
		{name: "raw json malformed on compat qb password", key: "compat.qbittorrent.password", raw: canary, rawJSON: true},
		{name: "raw json malformed on compat tr password", key: "compat.transmission.password", raw: canary, rawJSON: true},
		{name: "raw json malformed on s3 secret", key: "extproto.s3.secret_access_key", raw: canary, rawJSON: true},
		{name: "raw json malformed on sftp password", key: "extproto.sftp.password", raw: canary, rawJSON: true},
		{name: "raw json malformed on sftp passphrase", key: "extproto.sftp.passphrase", raw: canary, rawJSON: true},
		{name: "raw json malformed on proxy.all_proxy", key: "proxy.all_proxy", raw: "http://u:" + canary + "@p:8080", rawJSON: true},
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

func TestConfigSchema_EncodeGlobalOptionsAndRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	patch := make(map[string]any)
	if err := applyGlobalOptionPatchEntry(patch, "max_download_limit", "10M", false); err != nil {
		t.Fatalf("max_download_limit: %v", err)
	}
	if err := applyGlobalOptionPatchEntry(patch, "header", "X-One: 1", false); err != nil {
		t.Fatalf("header 1: %v", err)
	}
	if err := applyGlobalOptionPatchEntry(patch, "headers", "Authorization: Bearer tok", false); err != nil {
		t.Fatalf("headers 2: %v", err)
	}
	if err := applyGlobalOptionPatchEntry(patch, "split", "8", true); err != nil {
		t.Fatalf("split raw-json: %v", err)
	}
	if patch["max-download-limit"] != "10M" {
		t.Fatalf("max-download-limit = %#v, want 10M", patch["max-download-limit"])
	}
	gotHeaders, ok := patch["header"].([]string)
	if !ok || !slices.Equal(gotHeaders, []string{"X-One: 1", "Authorization: Bearer tok"}) {
		t.Fatalf("accumulated headers = %#v", patch["header"])
	}
	if rawSplit, ok := patch["split"].(json.RawMessage); !ok || string(rawSplit) != "8" {
		t.Fatalf("raw-json split = %#v", patch["split"])
	}

	arrPatch := make(map[string]any)
	if err := applyGlobalOptionPatchEntry(arrPatch, "headers", `["A: 1","B: 2"]`, false); err != nil {
		t.Fatalf("json array headers: %v", err)
	}
	if hdrs, ok := arrPatch["header"].([]string); !ok || !slices.Equal(hdrs, []string{"A: 1", "B: 2"}) {
		t.Fatalf("json array headers = %#v", arrPatch["header"])
	}
	if err := applyGlobalOptionPatchEntry(arrPatch, "header", "", false); err != nil {
		t.Fatalf("clear headers: %v", err)
	}
	if hdrs, ok := arrPatch["header"].([]string); !ok || len(hdrs) != 0 {
		t.Fatalf("cleared headers = %#v, want empty slice", arrPatch["header"])
	}

	const canary = "OptionSecretCanary777"
	for _, tc := range []struct {
		key     string
		raw     string
		rawJSON bool
	}{
		{"all-proxy", "http://u:" + canary + "@p:8080", true},
		{"all_proxy", "http://u:" + canary + "@p:8080\n", false},
		{"header", "[bad" + canary + "]", false},
		{"headers", "Authorization: Bearer " + canary + "\n", false},
		{"header", "123", true},
		{"referer", "https://example.com/?token=" + canary, true},
		{"referer", "https://example.com/?token=" + canary + "\r", false},
	} {
		_, err := encodeGlobalOptionPatchValue(tc.key, tc.raw, tc.rawJSON)
		if !errors.Is(err, ErrInvalidArgs) {
			t.Fatalf("encodeGlobalOptionPatchValue(%q, ...) err = %v, want ErrInvalidArgs", tc.key, err)
		}
		if strings.Contains(err.Error(), canary) {
			t.Fatalf("error leaked secret canary for %q: %q", tc.key, err.Error())
		}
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
		"server.rpc_secret=123456",
		"network.dns_servers=1.1.1.1,8.8.8.8",
	})
	if setMulti.Action != ConfigActionSet || !setMulti.Temporary || len(setMulti.Patch) != 5 {
		t.Fatalf("setMulti = %+v", setMulti)
	}
	assertPatchJSON(t, setMulti.Patch, "storage.disk_space_min_free", `"0"`)
	assertPatchJSON(t, setMulti.Patch, "bt.listen_port", `6881`)
	assertPatchJSON(t, setMulti.Patch, "server.rpc_secret", `"123456"`)
	assertPatchJSON(t, setMulti.Patch, "network.dns_servers", `["1.1.1.1","8.8.8.8"]`)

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

func TestConfig_ParseArgsResetReloadOptionsAndErrors(t *testing.T) {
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

	optBare := mustParseConfigArgs(t, []string{"config", "options", "--json"})
	if optBare.Action != ConfigActionOptions || optBare.OptionsAction != ConfigOptionsActionGet || !optBare.Client.JSON {
		t.Fatalf("optBare = %+v", optBare)
	}
	optKey := mustParseConfigArgs(t, []string{"config", "options", "max-download-limit", "split"})
	if optKey.OptionsAction != ConfigOptionsActionGet || !slices.Equal(optKey.Keys, []string{"max-download-limit", "split"}) {
		t.Fatalf("optKey = %+v", optKey)
	}
	optSet := mustParseConfigArgs(t, []string{"config", "options", "set", "header=X-A: 1", "headers=X-B: 2", "max_download_limit=5M"})
	if hdrs, ok := optSet.OptionPatch["header"].([]string); !ok || !slices.Equal(hdrs, []string{"X-A: 1", "X-B: 2"}) {
		t.Fatalf("optSet header = %#v", optSet.OptionPatch["header"])
	}
	optSingle := mustParseConfigArgs(t, []string{"config", "options", "set", "user-agent", "Kakera/2.0"})
	if optSingle.OptionPatch["user-agent"] != "Kakera/2.0" {
		t.Fatalf("optSingle = %+v", optSingle)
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

func assertPatchJSON(t *testing.T, patch map[string]json.RawMessage, key, want string) {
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
		{name: "forgot set with rpc secret redacts", args: []string{"config", "server.rpc_secret=" + canary}, wantErr: ErrInvalidArgs},
		{name: "forgot set with all-proxy redacts", args: []string{"config", "proxy.all_proxy=http://u:" + canary + "@h:8080"}, wantErr: ErrInvalidArgs},
		{name: "set missing args", args: []string{"config", "set"}, wantErr: ErrInvalidArgs},
		{name: "set single arg no equals", args: []string{"config", "set", "log.level"}, wantErr: ErrInvalidArgs},
		{name: "set three args no equals", args: []string{"config", "set", "server.rpc_secret", canary, "extra"}, wantErr: ErrInvalidArgs},
		{name: "set empty key", args: []string{"config", "set", "=" + canary}, wantErr: ErrInvalidArgs},
		{name: "set bad raw json redacts secret", args: []string{"config", "set", "--raw-json", "server.rpc_secret=" + canary}, wantErr: ErrInvalidArgs},
		{name: "reset missing args", args: []string{"config", "reset"}, wantErr: ErrInvalidArgs},
		{name: "reset invalid scope", args: []string{"config", "reset", "--scope", "env", "log.*"}, wantErr: ErrInvalidFlag},
		{name: "reload unexpected positional", args: []string{"config", "reload", "server.rpc_secret=" + canary}, wantErr: ErrInvalidArgs},
		{name: "options set missing args", args: []string{"config", "options", "set"}, wantErr: ErrInvalidArgs},
		{name: "options set bad raw json redacts proxy", args: []string{"config", "options", "set", "--raw-json", "all_proxy=http://u:" + canary + "@p:8080"}, wantErr: ErrInvalidArgs},
		{name: "dashed secret flag error redacts", args: []string{"config", "---all-proxy=http://u:" + canary + "@p:8080"}, wantErr: ErrInvalidFlag},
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
		Config: map[string]any{
			"log": map[string]any{
				"level":       "debug",
				"format":      "text",
				"file":        "",
				"max_size":    "10485760",
				"max_backups": float64(5),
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
				"rpc_secret":  redact.Placeholder,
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
			"bt.enabled":                     "runtime",
			"bt.listen_port":                 "default",
			"bt.anti_leech.enabled":          "yaml",
			"bt.anti_leech.max_upload_ratio": "default",
			"bt.anti_leech.allowed_cidrs":    "default",
			"proxy.all_proxy":                "env",
			"proxy.no_proxy":                 "default",
			"proxy.rules":                    "default",
			"hooks.shell_timeout":            "default",
			"hooks.webhooks":                 "default",
			"server.listen_addr":             "cli",
			"server.listen_port":             "default",
			"server.rpc_secret":              "cli",
			"extproto.s3.region":             "default",
			"extproto.s3.secret_access_key":  "db",
		},
		DBOverrides:      []string{"log.level", "extproto.s3.secret_access_key"},
		RuntimeOverrides: []string{"bt.enabled"},
		PendingFields:    []string{"bt.enabled"},
		BoundAddr:        "127.0.0.1:6800",
		ConfigFile:       "/etc/kakera/config.yaml",
		HasRPCSecret:     true,
		Tier1Fields:      []string{"server.listen_addr", "server.listen_port", "server.rpc_secret"},
		ReadOnlyFields:   []string{},
		PrivilegedFields: []string{"server.listen_addr", "server.rpc_secret"},
	}
}

type configMockServer struct {
	server       *httptest.Server
	gotPatchReq  PatchConfigRequest
	gotResetReq  ResetConfigRequest
	gotReloadReq ReloadConfigRequest
	gotOptPatch  map[string]any
}

func newConfigMockServer(t *testing.T) *configMockServer {
	t.Helper()
	snap := sampleConfigSnapshotDTO()
	m := &configMockServer{}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/config":
			_ = json.NewEncoder(w).Encode(snap)
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v2/config":
			_ = json.NewDecoder(r.Body).Decode(&m.gotPatchReq)
			_ = json.NewEncoder(w).Encode(RuntimeConfigMutationDTO{
				Result: ReloadResultDTO{
					Reloaded:          true,
					Applied:           []string{"log.level"},
					DeferredUntilIdle: []string{"bt.listen_port"},
				},
				Snapshot: snap,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/config/reset":
			_ = json.NewDecoder(r.Body).Decode(&m.gotResetReq)
			_ = json.NewEncoder(w).Encode(RuntimeConfigMutationDTO{
				Result: ReloadResultDTO{
					Reloaded: true,
					Applied:  []string{"log.level"},
				},
				Snapshot: snap,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v2/config/reload":
			_ = json.NewDecoder(r.Body).Decode(&m.gotReloadReq)
			_ = json.NewEncoder(w).Encode(ReloadResultDTO{
				Reloaded:        true,
				Applied:         []string{"log.level"},
				RequiresRestart: []string{"storage.state_dir"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v2/options":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"dir":                "/downloads",
				"split":              float64(16),
				"max-download-limit": "10485760",
				"all-proxy":          "http://u:optsecret@proxy.local:8080",
				"header":             []any{"Authorization: Bearer opttok", "X-App: Kakera"},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v2/options":
			_ = json.NewDecoder(r.Body).Decode(&m.gotOptPatch)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"dir":                "/downloads",
				"split":              float64(8),
				"max-download-limit": "5242880",
				"header":             []any{"X-One: 1", "X-Two: 2"},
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
	for _, secretCanary := range []string{"secretpass", "rulepass", "hooktok", "plain-webhook-secret", "hdrsecret", "raw-s3-secret"} {
		if strings.Contains(text, secretCanary) {
			t.Fatalf("config get output leaked %q:\n%s", secretCanary, text)
		}
	}
	wantTokens := []string{
		"/etc/kakera/config.yaml",
		"127.0.0.1:6800",
		"configured",
		"log.level",
		"bt.anti_leech.enabled",
		"proxy.rules",
		"hooks.webhooks",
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
	if err := json.Unmarshal([]byte(jsonOut), &filteredSnap); err != nil {
		t.Fatalf("decode filtered json: %v", err)
	}
	if len(filteredSnap.Sources) != 2 || filteredSnap.Sources["extproto.s3.region"] != "default" {
		t.Fatalf("unexpected filtered snapshot sources: %+v", filteredSnap.Sources)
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
	if err := json.Unmarshal([]byte(resetJSON), &resetResp); err != nil || !resetResp.Result.Reloaded {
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

func TestConfig_RunOptionsHTTP(t *testing.T) {
	defer goleak.VerifyNone(t)

	mock := newConfigMockServer(t)
	defer mock.server.Close()

	optOut := runConfigCLI(t, []string{"config", "options", "--api-url", mock.server.URL, "--color", "never"}, false)
	if strings.Contains(optOut, "optsecret") || strings.Contains(optOut, "opttok") {
		t.Fatalf("config options get leaked secret:\n%s", optOut)
	}
	if !strings.Contains(optOut, "max-download-limit") || !strings.Contains(optOut, "16") {
		t.Fatalf("unexpected config options get output:\n%s", optOut)
	}

	jsonOut := runConfigCLI(t, []string{"config", "options", "get", "--api-url", mock.server.URL, "--json", "max_download_limit"}, false)
	var filteredOpts map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &filteredOpts); err != nil || len(filteredOpts) != 1 || filteredOpts["max-download-limit"] != "10485760" {
		t.Fatalf("unexpected filtered options JSON: %+v err=%v", filteredOpts, err)
	}

	cmd, err := ParseArgs([]string{"config", "options", "get", "--api-url", mock.server.URL, "does-not-exist"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunClientCommand(context.Background(), cmd, &out, nil, false, nil); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("unmatched global option err = %v, want ErrInvalidArgs", err)
	}

	setOut := runConfigCLI(t, []string{
		"config", "options", "set", "--api-url", mock.server.URL, "--color", "never",
		"max_download_limit=5M", "header=X-One: 1", "headers=X-Two: 2",
	}, false)
	if mock.gotOptPatch["max-download-limit"] != "5M" {
		t.Fatalf("gotOptPatch = %#v", mock.gotOptPatch)
	}
	if !strings.Contains(setOut, "Updated global options") || !strings.Contains(setOut, "max-download-limit") {
		t.Fatalf("unexpected config options set output:\n%s", setOut)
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
		"kakera config options",
		"--overrides-only",
		"--temporary",
		"--raw-json",
		"--scope",
		"--force",
	} {
		if !strings.Contains(usage, want) {
			t.Errorf("FormatConfigUsage missing %q:\n%s", want, usage)
		}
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
	if _, err := zeroClient.PatchGlobalOptions(ctx, nil); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("empty PatchGlobalOptions err = %v, want ErrInvalidArgs", err)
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
	if err := runConfigCommand(ctx, c, ConfigFlags{Action: ConfigActionOptions}, false, &buf, termstyle.NewStyler(false)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("zero ConfigOptionsActionKind err = %v, want ErrInvalidArgs", err)
	}
	if err := runConfigCommand(ctx, c, ConfigFlags{Action: ConfigActionReset, Keys: []string{"log.level"}}, false, &buf, termstyle.NewStyler(false)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("zero ConfigResetScope err = %v, want ErrInvalidArgs", err)
	}
}

func TestConfigSchema_All95FieldsEncodeAndSecretGuards(t *testing.T) {
	defer goleak.VerifyNone(t)

	fields := AllRuntimeConfigFieldMeta()
	if len(fields) != 129 {
		t.Fatalf("AllRuntimeConfigFieldMeta() count = %d, want 129", len(fields))
	}
	const secretCanary = "All95SecretCanaryXYZ"
	for _, meta := range fields {
		var sampleRaw, wantJSON string
		switch meta.Kind {
		case ConfigValueString:
			sampleRaw = "val-123"
			wantJSON = `"val-123"`
		case ConfigValueBool:
			sampleRaw = "true"
			wantJSON = `true`
		case ConfigValueInt:
			sampleRaw = "42"
			wantJSON = `42`
		case ConfigValueFloat:
			sampleRaw = "1.25"
			wantJSON = `1.25`
		case ConfigValueStringSlice:
			sampleRaw = "a,b"
			wantJSON = `["a","b"]`
		case ConfigValueJSON:
			sampleRaw = `[]`
			wantJSON = `[]`
		default:
			t.Fatalf("unexpected kind %v for %s", meta.Kind, meta.Key)
		}
		got, err := encodeRuntimeConfigPatchValue(meta.Key, sampleRaw, false)
		if err != nil {
			t.Fatalf("encode %s (%s): %v", meta.Key, meta.Kind, err)
		}
		if string(got) != wantJSON {
			t.Fatalf("encode %s = %s, want %s", meta.Key, string(got), wantJSON)
		}
		if meta.HasSecret {
			_, rawErr := encodeRuntimeConfigPatchValue(meta.Key, "{broken-"+secretCanary, true)
			if !errors.Is(rawErr, ErrInvalidArgs) {
				t.Fatalf("malformed raw-json for secret field %s err = %v, want ErrInvalidArgs", meta.Key, rawErr)
			}
			if strings.Contains(rawErr.Error(), secretCanary) {
				t.Fatalf("secret field %s leaked canary in error: %q", meta.Key, rawErr.Error())
			}
		}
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
		Config:  map[string]any{"log": map[string]any{"level": "info"}},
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
	if err := RenderGlobalOptions(&buf, map[string]any{}, nil, styler); err != nil {
		t.Fatalf("RenderGlobalOptions empty: %v", err)
	}
	if !strings.Contains(buf.String(), "No global options configured.") {
		t.Fatalf("empty global options output = %q", buf.String())
	}

	buf.Reset()
	ansiSnap := RuntimeConfigSnapshotDTO{
		Config:     map[string]any{"bt": map[string]any{"user_agent": "\x1b[31mEvilUA\x1b[0m"}},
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

func TestConfig_OptionsGetAssignmentAndFilterRedaction(t *testing.T) {
	defer goleak.VerifyNone(t)

	const optSecretCanary = "OptSecretCanary7744"
	t.Run("options_get_rejects_assignment_and_redacts", func(t *testing.T) {
		for _, args := range [][]string{
			{"config", "options", "all-proxy=user:" + optSecretCanary + "@proxy:8080"},
			{"config", "options", "get", "header=X-Custom: " + optSecretCanary},
			{"config", "options", "referer=https://corp.example/" + optSecretCanary},
			{"config", "options", "split=8"},
		} {
			cmd, parseErr := ParseArgs(args)
			if !errors.Is(parseErr, ErrInvalidArgs) || cmd.Kind != CommandInvalid {
				t.Fatalf("ParseArgs(%v) = (%+v, %v), want ErrInvalidArgs", args, cmd, parseErr)
			}
			if strings.Contains(parseErr.Error(), optSecretCanary) {
				t.Fatalf("ParseArgs(%v) leaked secret canary: %q", args, parseErr.Error())
			}
			if !strings.Contains(parseErr.Error(), "config options set") {
				t.Fatalf("ParseArgs(%v) error missing hint to use config options set: %q", args, parseErr.Error())
			}
		}
	})

	t.Run("render_global_options_redacts_unmatched_filter", func(t *testing.T) {
		styler := termstyle.NewStyler(false)
		var buf bytes.Buffer
		for _, badFilter := range []string{
			"all-proxy=user:" + optSecretCanary + "@proxy:8080",
			"header=X-Custom: " + optSecretCanary,
			"referer=https://corp.example/" + optSecretCanary,
		} {
			buf.Reset()
			err := RenderGlobalOptions(&buf, map[string]any{"split": 8}, []string{badFilter}, styler)
			if !errors.Is(err, ErrInvalidArgs) {
				t.Fatalf("RenderGlobalOptions filter %q err = %v, want ErrInvalidArgs", badFilter, err)
			}
			if strings.Contains(err.Error(), optSecretCanary) {
				t.Fatalf("RenderGlobalOptions filter %q leaked secret canary: %q", badFilter, err.Error())
			}
		}
	})
}

func TestNormalizeGlobalOptionKey_ParityWithAPI(t *testing.T) {
	defer goleak.VerifyNone(t)

	candidates := []string{
		"", "  ", "headers", " header ", "unknown_key", "custom-key",
	}
	for _, k := range option.FirstClassKeys() {
		candidates = append(candidates, k, strings.ReplaceAll(k, "-", "_"), " "+strings.ReplaceAll(k, "-", "_")+" ")
	}
	for _, raw := range candidates {
		gotCLI := normalizeGlobalOptionKey(raw)
		gotAPI := api.NormalizeOptionKey(raw)
		if gotCLI != gotAPI {
			t.Errorf("normalize key mismatch for %q: cli=%q api=%q", raw, gotCLI, gotAPI)
		}
	}
}
