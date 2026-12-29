package config_test

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/option"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/internal/host/config"
)

func TestFieldSpecs_ASTBijectionWithYAMLConfig(t *testing.T) {
	defer goleak.VerifyNone(t)

	structs := parseSchemaYAMLStructs(t)
	var schemaKeys []string
	collectYAMLLeafKeys(t, structs, "YAMLConfig", "", &schemaKeys)
	slices.Sort(schemaKeys)

	specs := config.AllFieldSpecs()
	if len(specs) != 163 {
		t.Fatalf("len(AllFieldSpecs()) = %d, want 163", len(specs))
	}

	summary := summarizeFieldSpecs(t, specs)
	if !slices.Equal(summary.keys, schemaKeys) {
		t.Fatalf("FieldSpec keys diverge from schema.go YAMLConfig:\nspecs (%d):  %v\nschema (%d): %v",
			len(summary.keys), summary.keys, len(schemaKeys), schemaKeys)
	}
	assertFieldSpecCountsAndSets(t, summary)
	assertDownloadKeysBijectionWithOptionGlobalKeys(t, summary.keys)
}

func assertDownloadKeysBijectionWithOptionGlobalKeys(t *testing.T, allSpecKeys []string) {
	t.Helper()
	var gotDownload []string
	for _, k := range allSpecKeys {
		if after, ok := strings.CutPrefix(k, "download."); ok {
			gotDownload = append(gotDownload, after)
		}
	}
	wantDownload := slices.Clone(option.GlobalKeys())
	slices.Sort(wantDownload)
	if !slices.Equal(gotDownload, wantDownload) {
		t.Fatalf("download.* FieldSpecs diverge from option.GlobalKeys():\ngot (%d):  %v\nwant (%d): %v",
			len(gotDownload), gotDownload, len(wantDownload), wantDownload)
	}
}

type fieldSpecSummary struct {
	keys            []string
	tier1           int
	tier2           int
	readOnly        []string
	startupOnly     []string
	privileged      []string
	deferred        []string
	hasSecret       []string
	scalarSecrets   []string
	compositeSecret []string
}

func summarizeFieldSpecs(t *testing.T, specs []config.FieldSpec) fieldSpecSummary {
	t.Helper()
	var s fieldSpecSummary
	s.keys = make([]string, 0, len(specs))
	seen := make(map[string]bool, len(specs))
	for i, spec := range specs {
		assertValidFieldSpecEntry(t, i, specs, seen, spec)
		if spec.Tier == config.FieldTier1Ops {
			s.tier1++
		} else {
			s.tier2++
		}
		s.readOnly = appendIf(s.readOnly, spec.ReadOnly, spec.Key)
		s.startupOnly = appendIf(s.startupOnly, spec.StartupOnly, spec.Key)
		s.privileged = appendIf(s.privileged, spec.Privileged, spec.Key)
		s.deferred = appendIf(s.deferred, spec.DeferredWhenBTActive, spec.Key)
		s.hasSecret = appendIf(s.hasSecret, spec.HasSecret, spec.Key)
		s.scalarSecrets = appendIf(s.scalarSecrets, spec.SecretKind == config.SecretScalar, spec.Key)
		s.compositeSecret = appendIf(s.compositeSecret, spec.SecretKind == config.SecretComposite, spec.Key)
		s.keys = append(s.keys, spec.Key)
	}
	return s
}

func assertValidFieldSpecEntry(t *testing.T, idx int, specs []config.FieldSpec, seen map[string]bool, spec config.FieldSpec) {
	t.Helper()
	if spec.Key == "" || strings.TrimSpace(spec.Key) != spec.Key {
		t.Fatalf("spec[%d] has malformed key %q", idx, spec.Key)
	}
	if seen[spec.Key] {
		t.Fatalf("duplicate FieldSpec key %q", spec.Key)
	}
	seen[spec.Key] = true
	if idx > 0 && specs[idx-1].Key >= spec.Key {
		t.Fatalf("AllFieldSpecs not strictly sorted at %d: %q >= %q", idx, specs[idx-1].Key, spec.Key)
	}
	if !spec.Tier.IsValid() {
		t.Fatalf("spec %q has invalid tier %v", spec.Key, spec.Tier)
	}
	if !spec.ValueKind.IsValid() || spec.ValueKind.WireKind() != spec.ValueKind.String() {
		t.Fatalf("spec %q has invalid value kind %v", spec.Key, spec.ValueKind)
	}
	wantSec, _, _ := strings.Cut(spec.Key, ".")
	if spec.Section() != wantSec {
		t.Fatalf("spec %q Section() = %q, want %q", spec.Key, spec.Section(), wantSec)
	}
	enums := spec.EnumValues()
	if (spec.ValueKind == config.FieldValueEnum) != (len(enums) > 0) {
		t.Fatalf("spec %q ValueKind=%v conflicts with EnumValues=%v", spec.Key, spec.ValueKind, enums)
	}
	if len(enums) > 0 {
		orig := enums[0]
		enums[0] = "MUTATED"
		if fresh := spec.EnumValues(); fresh[0] != orig {
			t.Fatalf("spec %q EnumValues() leaked mutable backing slice", spec.Key)
		}
	}
	if !spec.SecretKind.IsValid() {
		t.Fatalf("spec %q has invalid secret kind %v", spec.Key, spec.SecretKind)
	}
	if spec.HasSecret != (spec.SecretKind != config.SecretNone) {
		t.Fatalf("spec %q HasSecret=%v conflicts with SecretKind=%v", spec.Key, spec.HasSecret, spec.SecretKind)
	}
	if spec.StartupOnly && !spec.ReadOnly {
		t.Fatalf("spec %q is StartupOnly without ReadOnly", spec.Key)
	}
}

func appendIf(dst []string, cond bool, key string) []string {
	if cond {
		return append(dst, key)
	}
	return dst
}

func assertFieldSpecCountsAndSets(t *testing.T, s fieldSpecSummary) {
	t.Helper()
	if s.tier1 != 28 || s.tier2 != 135 {
		t.Fatalf("tier counts = (%d, %d), want (28, 135)", s.tier1, s.tier2)
	}
	assertKeySet(t, "readOnly", s.readOnly, 4, []string{
		"storage.auto_resume",
		"storage.db_name",
		"storage.part_suffix",
		"storage.state_dir",
	})
	assertKeySet(t, "startupOnly", s.startupOnly, 1, []string{"storage.auto_resume"})
	assertKeySet(t, "privileged", s.privileged, 27, []string{
		"api.enable_pprof",
		"automation.relocate.rules",
		"automation.watch.dirs",
		"compat.aria2.allow_shutdown",
		"compat.aria2.path_prefix",
		"compat.aria2.secret",
		"compat.qbittorrent.password",
		"compat.qbittorrent.path_prefix",
		"compat.transmission.password",
		"compat.transmission.path_prefix",
		"extproto.sftp.known_hosts_file",
		"extproto.sftp.private_key_file",
		"hooks.on_bt_download_complete",
		"hooks.on_download_complete",
		"hooks.on_download_error",
		"hooks.on_download_pause",
		"hooks.on_download_start",
		"hooks.on_download_stop",
		"log.file",
		"network.cookies_file",
		"network.netrc_path",
		"server.cors_allow_origin",
		"server.listen_addr",
		"server.secret",
		"server.tls_cert",
		"server.tls_key",
		"webui.dir",
	})
	assertKeySet(t, "deferred", s.deferred, 10, []string{
		"bt.anti_leech.strict_tit_for_tat",
		"bt.enable_dht",
		"bt.enable_lpd",
		"bt.enable_pex",
		"bt.enable_port_forwarding",
		"bt.enabled",
		"bt.listen_port",
		"bt.peer_id_prefix",
		"bt.user_agent",
		"network.ip_preference",
	})
	assertKeySet(t, "hasSecret", s.hasSecret, 13, []string{
		"automation.relocate.rules",
		"compat.aria2.secret",
		"compat.qbittorrent.password",
		"compat.transmission.password",
		"download.header",
		"download.referer",
		"extproto.s3.secret_access_key",
		"extproto.sftp.passphrase",
		"extproto.sftp.password",
		"hooks.webhooks",
		"proxy.all_proxy",
		"proxy.rules",
		"server.secret",
	})
	assertKeySet(t, "scalarSecrets", s.scalarSecrets, 7, []string{
		"compat.aria2.secret",
		"compat.qbittorrent.password",
		"compat.transmission.password",
		"extproto.s3.secret_access_key",
		"extproto.sftp.passphrase",
		"extproto.sftp.password",
		"server.secret",
	})
	assertKeySet(t, "compositeSecrets", s.compositeSecret, 6, []string{
		"automation.relocate.rules",
		"download.header",
		"download.referer",
		"hooks.webhooks",
		"proxy.all_proxy",
		"proxy.rules",
	})
}

func TestYAMLDownloadConfig_PointerOnlyFields(t *testing.T) {
	defer goleak.VerifyNone(t)

	structs := parseSchemaYAMLStructs(t)
	st, ok := structs["YAMLDownloadConfig"]
	if !ok {
		t.Fatal("missing YAMLDownloadConfig in schema.go")
	}
	pointerFields := 0
	for _, field := range st.Fields.List {
		for _, name := range field.Names {
			if _, isPtr := field.Type.(*ast.StarExpr); !isPtr {
				t.Errorf("YAMLDownloadConfig.%s has type %T, want pointer (*T)", name.Name, field.Type)
			}
			pointerFields++
		}
	}
	if pointerFields != 23 {
		t.Fatalf("YAMLDownloadConfig pointer field count = %d, want 23", pointerFields)
	}
}

func assertKeySet(t *testing.T, label string, got []string, wantCount int, want []string) {
	t.Helper()
	if len(want) != wantCount || !slices.Equal(got, want) {
		t.Fatalf("%s (%d) = %v, want %v", label, len(got), got, want)
	}
}

func TestNestedYAMLStructs_JSONTagsMatchYAMLAndRoundTrip(t *testing.T) {
	defer goleak.VerifyNone(t)

	structs := parseSchemaYAMLStructs(t)
	for _, typeName := range []string{"YAMLProxyRuleConfig", "YAMLRateWindowConfig", "YAMLWebhookConfig", "YAMLWatchDirConfig"} {
		assertJSONTagsMatchYAML(t, structs, typeName)
	}
	assertNestedRuleJSON(t)
	assertNestedWindowJSON(t)
	assertNestedWebhookJSON(t)
	assertNestedWatchDirJSON(t)
}

func assertNestedWatchDirJSON(t *testing.T) {
	t.Helper()
	disabled := false
	wd := config.YAMLWatchDirConfig{
		ID:        "main",
		Path:      "/watch/main",
		Enabled:   &disabled,
		Category:  "anime",
		Tags:      []string{"pt"},
		OnSuccess: "move",
		OnError:   "keep",
		Patterns:  []string{".torrent"},
	}
	raw, err := jsonv2.Marshal(wd)
	if err != nil {
		t.Fatalf("marshal watch dir: %v", err)
	}
	var got config.YAMLWatchDirConfig
	if err := jsonv2.Unmarshal(raw, &got, jsonv2.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("unmarshal watch dir: %v", err)
	}
	if got.ID != "main" || got.Path != "/watch/main" || got.Enabled == nil || *got.Enabled != false || got.Category != "anime" {
		t.Fatalf("watch dir round-trip mismatch: %+v (raw=%s)", got, raw)
	}
}

func assertJSONTagsMatchYAML(t *testing.T, structs map[string]*ast.StructType, typeName string) {
	t.Helper()
	st, ok := structs[typeName]
	if !ok {
		t.Fatalf("missing struct %s in schema.go", typeName)
	}
	for _, field := range st.Fields.List {
		if field.Tag == nil {
			t.Fatalf("%s field %v missing struct tag", typeName, field.Names)
		}
		yamlTag, hasYAML := extractStructTag(field.Tag.Value, "yaml")
		jsonTag, hasJSON := extractStructTag(field.Tag.Value, "json")
		if !hasYAML || !hasJSON || yamlTag != jsonTag {
			t.Fatalf("%s field %v: yaml=(%q,%v) json=(%q,%v), want equal", typeName, field.Names, yamlTag, hasYAML, jsonTag, hasJSON)
		}
	}
}

func assertNestedRuleJSON(t *testing.T) {
	t.Helper()
	rule := config.YAMLProxyRuleConfig{Kind: "domain_suffix", Pattern: ".example.com", Action: "proxy", ProxyURL: "http://127.0.0.1:8080"}
	rawRule, err := jsonv2.Marshal(rule)
	if err != nil {
		t.Fatalf("marshal rule: %v", err)
	}
	const want = `{"kind":"domain_suffix","pattern":".example.com","action":"proxy","proxy_url":"http://127.0.0.1:8080"}`
	if string(rawRule) != want {
		t.Fatalf("rule JSON = %s, want %s", rawRule, want)
	}
}

func assertNestedWindowJSON(t *testing.T) {
	t.Helper()
	zeroRate := option.UnlimitedByteRate()
	win := config.YAMLRateWindowConfig{Days: []string{"mon"}, Start: "09:00", End: "18:00", Limit: &zeroRate}
	rawWin, err := jsonv2.Marshal(win)
	if err != nil {
		t.Fatalf("marshal window: %v", err)
	}
	var gotWin config.YAMLRateWindowConfig
	if err := jsonv2.Unmarshal(rawWin, &gotWin, jsonv2.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("unmarshal window: %v", err)
	}
	if gotWin.Limit == nil || !gotWin.Limit.IsUnlimited() {
		t.Fatalf("window explicit zero limit lost: %+v (raw=%s)", gotWin, rawWin)
	}
}

func assertNestedWebhookJSON(t *testing.T) {
	t.Helper()
	zeroRetries := 0
	zeroDur := algebraic.FromStdDuration(0)
	dur := algebraic.FromStdDuration(5 * time.Second)
	hook := config.YAMLWebhookConfig{
		URL:           "https://hooks.example.com",
		Timeout:       &dur,
		MaxRetries:    &zeroRetries,
		RetryBaseWait: &zeroDur,
	}
	rawHook, err := jsonv2.Marshal(hook)
	if err != nil {
		t.Fatalf("marshal webhook: %v", err)
	}
	var gotHook config.YAMLWebhookConfig
	if err := jsonv2.Unmarshal(rawHook, &gotHook, jsonv2.RejectUnknownMembers(true)); err != nil {
		t.Fatalf("unmarshal webhook: %v", err)
	}
	if gotHook.MaxRetries == nil || *gotHook.MaxRetries != 0 ||
		gotHook.RetryBaseWait == nil || gotHook.RetryBaseWait.Std() != 0 ||
		gotHook.Timeout == nil || gotHook.Timeout.Std() != 5*time.Second {
		t.Fatalf("webhook explicit zero/duration mismatch: %+v (raw=%s)", gotHook, rawHook)
	}
	if strings.Contains(string(rawHook), "secret") || strings.Contains(string(rawHook), "headers") {
		t.Fatalf("webhook omitted fields unexpectedly emitted: %s", rawHook)
	}
}

func TestMetadataEnums_FailClosed(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zeroTier config.FieldTier
	if zeroTier.IsValid() || zeroTier.String() != "invalid" {
		t.Fatalf("zero FieldTier = (%v, %q), want (false, invalid)", zeroTier.IsValid(), zeroTier.String())
	}
	if config.FieldTier(99).IsValid() || config.FieldTier(99).String() != "invalid" {
		t.Fatal("out-of-range FieldTier should be invalid")
	}
	if !config.FieldTier1Ops.IsValid() || config.FieldTier1Ops.String() != "tier1" {
		t.Fatalf("FieldTier1Ops = %q", config.FieldTier1Ops)
	}
	if !config.FieldTier2App.IsValid() || config.FieldTier2App.String() != "tier2" {
		t.Fatalf("FieldTier2App = %q", config.FieldTier2App)
	}

	var zeroSource config.LayerSource
	if zeroSource.IsValid() || zeroSource.String() != "invalid" {
		t.Fatalf("zero LayerSource = (%v, %q), want (false, invalid)", zeroSource.IsValid(), zeroSource.String())
	}
	if config.LayerSource(99).IsValid() || config.LayerSource(99).String() != "invalid" {
		t.Fatal("out-of-range LayerSource should be invalid")
	}
	wantSources := map[config.LayerSource]string{
		config.SourceDefault: "default",
		config.SourceYAML:    "yaml",
		config.SourceDB:      "db",
		config.SourceEnv:     "env",
		config.SourceCLI:     "cli",
		config.SourceRuntime: "runtime",
	}
	for src, want := range wantSources {
		if !src.IsValid() || src.String() != want {
			t.Fatalf("LayerSource(%d) = (%v, %q), want (true, %q)", src, src.IsValid(), src.String(), want)
		}
	}

	if !errors.Is(config.ErrReadOnlyField, config.ErrInvalidConfig) {
		t.Fatalf("ErrReadOnlyField must wrap ErrInvalidConfig")
	}

	if !config.SecretNone.IsValid() || config.SecretNone.String() != "none" {
		t.Fatalf("SecretNone = (%v, %q)", config.SecretNone.IsValid(), config.SecretNone.String())
	}
	if !config.SecretScalar.IsValid() || config.SecretScalar.String() != "scalar" {
		t.Fatalf("SecretScalar = (%v, %q)", config.SecretScalar.IsValid(), config.SecretScalar.String())
	}
	if !config.SecretComposite.IsValid() || config.SecretComposite.String() != "composite" {
		t.Fatalf("SecretComposite = (%v, %q)", config.SecretComposite.IsValid(), config.SecretComposite.String())
	}
	if config.SecretKind(99).IsValid() || config.SecretKind(99).String() != "invalid" {
		t.Fatal("out-of-range SecretKind should be invalid")
	}
	assertFieldValueKindFailClosed(t)
}

func assertFieldValueKindFailClosed(t *testing.T) {
	t.Helper()
	var zeroKind config.FieldValueKind
	if zeroKind.IsValid() || zeroKind.String() != "invalid" || zeroKind.WireKind() != "" {
		t.Fatalf("zero FieldValueKind = (%v, %q, %q)", zeroKind.IsValid(), zeroKind.String(), zeroKind.WireKind())
	}
	if config.FieldValueKind(99).IsValid() || config.FieldValueKind(99).String() != "invalid" || config.FieldValueKind(99).WireKind() != "" {
		t.Fatal("out-of-range FieldValueKind should be invalid")
	}
	wantKinds := map[config.FieldValueKind]string{
		config.FieldValueString:      "string",
		config.FieldValueBool:        "bool",
		config.FieldValueInt:         "int",
		config.FieldValueFloat:       "float",
		config.FieldValueDuration:    "duration",
		config.FieldValueByteSize:    "byte_size",
		config.FieldValueByteRate:    "byte_rate",
		config.FieldValueSeedTime:    "seed_time",
		config.FieldValueEnum:        "enum",
		config.FieldValueStringSlice: "string_slice",
		config.FieldValueJSON:        "json",
	}
	for k, want := range wantKinds {
		if !k.IsValid() || k.String() != want || k.WireKind() != want {
			t.Fatalf("FieldValueKind(%d) = (%v, %q, %q), want (true, %q, %q)", k, k.IsValid(), k.String(), k.WireKind(), want, want)
		}
	}
}

func TestAllFieldSpecs_IsolationAndLookup(t *testing.T) {
	defer goleak.VerifyNone(t)

	first := config.AllFieldSpecs()
	origKey := first[0].Key
	first[0].Key = "mutated.key"
	first[0].Privileged = !first[0].Privileged

	second := config.AllFieldSpecs()
	if second[0].Key != origKey {
		t.Fatalf("AllFieldSpecs leaked mutable backing array: got %q, want %q", second[0].Key, origKey)
	}
	for _, spec := range second {
		got, ok := config.LookupFieldSpec(spec.Key)
		if !ok || got != spec {
			t.Fatalf("LookupFieldSpec(%q) = (%+v, %v), want (%+v, true)", spec.Key, got, ok, spec)
		}
	}
	for _, missing := range []string{"", "download.dir", "download.all_proxy", "server.rpc_secret", "server.allow_origin_all", "server.unknown", "server.listen_addr ", "api"} {
		if got, ok := config.LookupFieldSpec(missing); ok {
			t.Fatalf("LookupFieldSpec(%q) unexpectedly matched %+v", missing, got)
		}
	}
}

func TestSparseLayer_CRUDValidationAndIsolation(t *testing.T) {
	defer goleak.VerifyNone(t)

	var zero config.SparseLayer
	if zero.Len() != 0 || zero.Has("log.level") || len(zero.Keys()) != 0 {
		t.Fatalf("zero SparseLayer not empty: len=%d keys=%v", zero.Len(), zero.Keys())
	}
	if _, ok := zero.Get("log.level"); ok {
		t.Fatal("zero SparseLayer.Get returned ok=true")
	}
	zero.Delete("log.level")
	if zero.Clone().Len() != 0 {
		t.Fatal("zero SparseLayer.Clone should be empty")
	}

	var nilPtr *config.SparseLayer
	if err := nilPtr.Set("log.level", jsontext.Value(`"debug"`)); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil Set err = %v, want ErrInvalidConfig", err)
	}
	if err := nilPtr.SetSecret("server.secret", secret.New("tok")); !errors.Is(err, config.ErrInvalidConfig) {
		t.Fatalf("nil SetSecret err = %v, want ErrInvalidConfig", err)
	}
	nilPtr.Delete("log.level")

	inBytes := jsontext.Value(`"debug"`)
	if err := zero.Set("log.level", inBytes); err != nil {
		t.Fatalf("Set on zero SparseLayer: %v", err)
	}
	inBytes[1] = 'X'
	got, ok := zero.Get("log.level")
	if !ok || string(got) != `"debug"` {
		t.Fatalf("Get after input mutation = (%q, %v), want \"debug\"", got, ok)
	}
	got[1] = 'Y'
	got2, _ := zero.Get("log.level")
	if string(got2) != `"debug"` {
		t.Fatalf("Get after output mutation = %q, want \"debug\"", got2)
	}

	cloned := zero.Clone()
	if err := cloned.Set("api.enabled", jsontext.Value(`false`)); err != nil {
		t.Fatalf("cloned Set: %v", err)
	}
	if zero.Has("api.enabled") || cloned.Len() != 2 {
		t.Fatalf("Clone isolation broken: zero=%d cloned=%d", zero.Len(), cloned.Len())
	}
	if !slices.Equal(cloned.Keys(), []string{"api.enabled", "log.level"}) {
		t.Fatalf("Keys = %v", cloned.Keys())
	}
	cloned.Delete("log.level")
	if cloned.Has("log.level") || !zero.Has("log.level") {
		t.Fatal("Delete on clone leaked to original")
	}

	emptyFromMap, err := config.FromRawMap(nil)
	if err != nil || emptyFromMap.Len() != 0 {
		t.Fatalf("FromRawMap(nil) = (%v, %v)", emptyFromMap, err)
	}

	rawVal := jsontext.Value(`8080`)
	fromMap, err := config.FromRawMap(map[string]jsontext.Value{
		"server.listen_port": rawVal,
		"log.file":           jsontext.Value(`""`),
	})
	if err != nil {
		t.Fatalf("FromRawMap valid: %v", err)
	}
	rawVal[0] = '9'
	if v, _ := fromMap.Get("server.listen_port"); string(v) != `8080` {
		t.Fatalf("FromRawMap did not clone value: %s", v)
	}

	const sentinel = "TopSecretToken999"
	badCases := []struct {
		name string
		key  string
		val  jsontext.Value
	}{
		{"unknown key", "server.bogus", jsontext.Value(`"` + sentinel + `"`)},
		{"download key", "download.dir", jsontext.Value(`"/tmp"`)},
		{"empty bytes", "log.level", jsontext.Value(``)},
		{"invalid JSON", "log.level", jsontext.Value(`"` + sentinel)},
		{"null", "log.level", jsontext.Value(`null`)},
		{"padded null", "log.level", jsontext.Value(`  null  `)},
		{"trailing token", "server.listen_port", jsontext.Value(`1 2`)},
		{"duplicate object key", "hooks.webhooks", jsontext.Value(`{"a":1,"a":2}`)},
		{"invalid utf8", "log.level", jsontext.Value([]byte{'"', 0xff, '"'})},
	}
	for _, tc := range badCases {
		_, err := config.FromRawMap(map[string]jsontext.Value{tc.key: tc.val})
		if !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("%s: err = %v, want ErrInvalidConfig", tc.name, err)
			continue
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Errorf("%s: error leaked value: %v", tc.name, err)
		}
	}
}

func TestSparseLayer_SetSecretAndSafeFormatting(t *testing.T) {
	defer goleak.VerifyNone(t)

	layer := config.NewSparseLayer()
	const secretVal = "SuperSecretValue42!"
	scalarKeys := []string{
		"server.secret",
		"compat.aria2.secret",
		"compat.qbittorrent.password",
		"compat.transmission.password",
		"extproto.s3.secret_access_key",
		"extproto.sftp.password",
		"extproto.sftp.passphrase",
	}
	for _, key := range scalarKeys {
		if err := layer.SetSecret(key, secret.New(secretVal)); err != nil {
			t.Fatalf("SetSecret(%q): %v", key, err)
		}
		got, ok := layer.Get(key)
		if !ok || string(got) != `"`+secretVal+`"` {
			t.Fatalf("Get(%q) = (%s, %v)", key, got, ok)
		}
	}

	if err := layer.SetSecret("server.secret", secret.None()); err != nil {
		t.Fatalf("SetSecret(None): %v", err)
	}
	if got, ok := layer.Get("server.secret"); !ok || string(got) != `""` {
		t.Fatalf("SetSecret(None) stored (%s, %v), want \"\"", got, ok)
	}

	for _, badKey := range []string{"log.level", "automation.relocate.rules", "proxy.all_proxy", "proxy.rules", "hooks.webhooks", "download.header", "download.referer", "unknown.key"} {
		if err := layer.SetSecret(badKey, secret.New(secretVal)); !errors.Is(err, config.ErrInvalidConfig) {
			t.Errorf("SetSecret(%q) err = %v, want ErrInvalidConfig", badKey, err)
		}
	}

	for _, formatted := range []string{layer.String(), fmt.Sprintf("%#v", layer)} {
		if strings.Contains(formatted, secretVal) {
			t.Fatalf("formatted SparseLayer leaked secret: %s", formatted)
		}
		if !strings.Contains(formatted, "server.secret") {
			t.Fatalf("formatted SparseLayer missing key: %s", formatted)
		}
	}
	wantStr := "SparseLayer[compat.aria2.secret compat.qbittorrent.password compat.transmission.password extproto.s3.secret_access_key extproto.sftp.passphrase extproto.sftp.password server.secret]"
	if layer.String() != wantStr {
		t.Fatalf("String() = %q, want %q", layer.String(), wantStr)
	}
}

func parseSchemaYAMLStructs(t *testing.T) map[string]*ast.StructType {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "schema.go", nil, 0)
	if err != nil {
		t.Fatalf("ParseFile(schema.go): %v", err)
	}
	out := make(map[string]*ast.StructType)
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			if st, ok := ts.Type.(*ast.StructType); ok && strings.HasPrefix(ts.Name.Name, "YAML") {
				out[ts.Name.Name] = st
			}
		}
	}
	return out
}

func collectYAMLLeafKeys(t *testing.T, structs map[string]*ast.StructType, typeName, prefix string, out *[]string) {
	t.Helper()
	st, ok := structs[typeName]
	if !ok {
		t.Fatalf("missing struct %s", typeName)
	}
	for _, field := range st.Fields.List {
		if field.Tag == nil {
			continue
		}
		rawTag, ok := extractStructTag(field.Tag.Value, "yaml")
		if !ok {
			continue
		}
		name, _, _ := strings.Cut(rawTag, ",")
		if name == "" || name == "-" {
			continue
		}
		fullKey := name
		if prefix != "" {
			fullKey = prefix + "." + name
		}
		if ident, isIdent := field.Type.(*ast.Ident); isIdent && strings.HasPrefix(ident.Name, "YAML") {
			collectYAMLLeafKeys(t, structs, ident.Name, fullKey, out)
			continue
		}
		*out = append(*out, fullKey)
	}
}

func extractStructTag(rawLiteral, key string) (string, bool) {
	tag := strings.Trim(rawLiteral, "`")
	marker := key + `:"`
	idx := strings.Index(tag, marker)
	if idx < 0 {
		return "", false
	}
	rest := tag[idx+len(marker):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		return "", false
	}
	return rest[:end], true
}
