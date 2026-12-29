package automation

import (
	jsonv2 "encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
	"github.com/wentf9/kakera/core/domain/pathalg"
	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/task"
)

type fakeRelocateEnv map[string]string

func (e fakeRelocateEnv) LookupEnv(key string) (string, bool) {
	v, ok := e[key]
	return v, ok
}

func (e fakeRelocateEnv) Environ() []string {
	out := make([]string, 0, len(e))
	for k, v := range e {
		out = append(out, k+"="+v)
	}
	return out
}

func TestRelocateEnumsFailClosedAndRoundTrip(t *testing.T) {
	t.Run("RelocateLocatorKind", func(t *testing.T) {
		assertRelocateEnum(t, RelocateLocatorKindInvalid, RelocateLocatorKind(255), AllRelocateLocatorKinds(), ParseRelocateLocatorKind,
			func(p *RelocateLocatorKind, b []byte) error { return p.UnmarshalText(b) },
			func(v RelocateLocatorKind) ([]byte, error) { return v.MarshalText() },
			func(v RelocateLocatorKind, b []byte) ([]byte, error) { return v.AppendText(b) },
		)
	})
	t.Run("RelocateSourceCheck", func(t *testing.T) {
		assertRelocateEnum(t, RelocateSourceCheckInvalid, RelocateSourceCheck(255), AllRelocateSourceChecks(), ParseRelocateSourceCheck,
			func(p *RelocateSourceCheck, b []byte) error { return p.UnmarshalText(b) },
			func(v RelocateSourceCheck) ([]byte, error) { return v.MarshalText() },
			func(v RelocateSourceCheck, b []byte) ([]byte, error) { return v.AppendText(b) },
		)
	})
	t.Run("RelocateHTTPScope", func(t *testing.T) {
		assertRelocateEnum(t, RelocateHTTPScopeInvalid, RelocateHTTPScope(255), AllRelocateHTTPScopes(), ParseRelocateHTTPScope,
			func(p *RelocateHTTPScope, b []byte) error { return p.UnmarshalText(b) },
			func(v RelocateHTTPScope) ([]byte, error) { return v.MarshalText() },
			func(v RelocateHTTPScope, b []byte) ([]byte, error) { return v.AppendText(b) },
		)
	})
	t.Run("RelocateVerifyMode", func(t *testing.T) {
		assertRelocateEnum(t, RelocateVerifyModeInvalid, RelocateVerifyMode(255), AllRelocateVerifyModes(), ParseRelocateVerifyMode,
			func(p *RelocateVerifyMode, b []byte) error { return p.UnmarshalText(b) },
			func(v RelocateVerifyMode) ([]byte, error) { return v.MarshalText() },
			func(v RelocateVerifyMode, b []byte) ([]byte, error) { return v.AppendText(b) },
		)
	})
	t.Run("RelocateActionKind", func(t *testing.T) {
		assertRelocateEnum(t, RelocateActionKindInvalid, RelocateActionKind(255), AllRelocateActionKinds(), ParseRelocateActionKind,
			func(p *RelocateActionKind, b []byte) error { return p.UnmarshalText(b) },
			func(v RelocateActionKind) ([]byte, error) { return v.MarshalText() },
			func(v RelocateActionKind, b []byte) ([]byte, error) { return v.AppendText(b) },
		)
	})
	t.Run("RelocateMatchState", func(t *testing.T) {
		assertRelocateEnum(t, RelocateMatchStateInvalid, RelocateMatchState(255), AllRelocateMatchStates(), ParseRelocateMatchState,
			func(p *RelocateMatchState, b []byte) error { return p.UnmarshalText(b) },
			func(v RelocateMatchState) ([]byte, error) { return v.MarshalText() },
			func(v RelocateMatchState, b []byte) ([]byte, error) { return v.AppendText(b) },
		)
	})
	t.Run("RelocateFileFormat", func(t *testing.T) {
		assertRelocateEnum(t, RelocateFileFormatInvalid, RelocateFileFormat(255), AllRelocateFileFormats(), ParseRelocateFileFormat,
			func(p *RelocateFileFormat, b []byte) error { return p.UnmarshalText(b) },
			func(v RelocateFileFormat) ([]byte, error) { return v.MarshalText() },
			func(v RelocateFileFormat, b []byte) ([]byte, error) { return v.AppendText(b) },
		)
	})
}

func assertRelocateEnum[T relocateEnum](
	t *testing.T,
	invalid T,
	outOfRange T,
	all []T,
	parse func(string) (T, error),
	unmarshal func(*T, []byte) error,
	marshal func(T) ([]byte, error),
	appendText func(T, []byte) ([]byte, error),
) {
	t.Helper()
	assertRelocateEnumInvalid(t, invalid, outOfRange, unmarshal, marshal, appendText)
	for _, v := range all {
		assertRelocateEnumValidValue(t, v, parse, unmarshal, marshal, appendText)
	}
	dst := all[0]
	if err := unmarshal(&dst, []byte("definitely_unknown")); err == nil || dst != invalid {
		t.Fatalf("expected fail-closed reset to invalid on bad input, got %v, %v", dst, err)
	}
}

func assertRelocateEnumInvalid[T relocateEnum](
	t *testing.T,
	invalid T,
	outOfRange T,
	unmarshal func(*T, []byte) error,
	marshal func(T) ([]byte, error),
	appendText func(T, []byte) ([]byte, error),
) {
	t.Helper()
	for _, bad := range []T{invalid, outOfRange} {
		if bad.IsValid() || bad.String() != "invalid" {
			t.Fatalf("expected %v invalid, got valid=%v str=%q", bad, bad.IsValid(), bad.String())
		}
		if _, err := marshal(bad); err == nil {
			t.Fatalf("expected MarshalText error for invalid %v", bad)
		}
		if _, err := appendText(bad, []byte("x:")); err == nil {
			t.Fatalf("expected AppendText error for invalid %v", bad)
		}
	}
	if err := unmarshal(nil, []byte("x")); err == nil {
		t.Fatal("expected nil receiver error")
	}
}

func assertRelocateEnumValidValue[T relocateEnum](
	t *testing.T,
	v T,
	parse func(string) (T, error),
	unmarshal func(*T, []byte) error,
	marshal func(T) ([]byte, error),
	appendText func(T, []byte) ([]byte, error),
) {
	t.Helper()
	if !v.IsValid() {
		t.Fatalf("expected %v valid", v)
	}
	raw, err := marshal(v)
	if err != nil || string(raw) != v.String() {
		t.Fatalf("MarshalText(%v) = %q, %v", v, raw, err)
	}
	appended, err := appendText(v, []byte("p:"))
	if err != nil || string(appended) != "p:"+v.String() {
		t.Fatalf("AppendText(%v) = %q, %v", v, appended, err)
	}
	parsed, err := parse("  " + strings.ToUpper(v.String()) + " ")
	if err != nil || parsed != v {
		t.Fatalf("Parse(%q) = %v, %v", v.String(), parsed, err)
	}
	var dst T
	if err := unmarshal(&dst, raw); err != nil || dst != v {
		t.Fatalf("UnmarshalText(%q) = %v, %v", raw, dst, err)
	}
	encoded, err := jsonv2.Marshal(v)
	if err != nil {
		t.Fatalf("jsonv2.Marshal(%v): %v", v, err)
	}
	var jdst T
	if err := jsonv2.Unmarshal(encoded, &jdst); err != nil || jdst != v {
		t.Fatalf("jsonv2.Unmarshal(%s) = %v, %v", encoded, jdst, err)
	}
}

func TestRelocateMatchStateMatchesTask(t *testing.T) {
	if RelocateMatchStateSeeding.MatchesTask(nil) {
		t.Fatal("nil task must not match")
	}
	if RelocateMatchStateInvalid.MatchesTask(&task.Task{State: task.StateSeeding}) {
		t.Fatal("invalid state must fail closed")
	}
	cases := []struct {
		sel  RelocateMatchState
		tk   task.Task
		want bool
	}{
		{RelocateMatchStateSeeding, task.Task{State: task.StateSeeding}, true},
		{RelocateMatchStateSeeding, task.Task{State: task.StateActive}, false},
		{RelocateMatchStateCompleted, task.Task{State: task.StateCompleted}, true},
		{RelocateMatchStatePaused, task.Task{State: task.StatePaused}, true},
		{RelocateMatchStateErrorNotFound, task.Task{State: task.StateError, ErrorKind: task.ErrorNotFound}, true},
		{RelocateMatchStateErrorNotFound, task.Task{State: task.StateError, ErrorKind: task.ErrorTimeout}, false},
		{RelocateMatchStateErrorNotFound, task.Task{State: task.StateSeeding, ErrorKind: task.ErrorNotFound}, false},
	}
	for _, tc := range cases {
		if got := tc.sel.MatchesTask(&tc.tk); got != tc.want {
			t.Fatalf("%s.MatchesTask(%+v) = %v, want %v", tc.sel, tc.tk, got, tc.want)
		}
	}
}

func TestValidateRelocateSecretEnvNameAndRuleID(t *testing.T) {
	validEnv := []string{
		"KAKERA_RELOCATE_SECRET_A",
		"KAKERA_RELOCATE_SECRET_API_TOKEN_1",
		"KAKERA_RELOCATE_SECRET_" + strings.Repeat("A", MaxRelocateSecretEnvNameBytes-len(RelocateSecretEnvPrefix)),
	}
	for _, name := range validEnv {
		if err := ValidateRelocateSecretEnvName(name); err != nil {
			t.Fatalf("expected valid secret env name %q, got %v", name, err)
		}
	}
	invalidEnv := []string{
		"",
		"PATH",
		"KAKERA_RELOCATE_SECRET_",
		"KAKERA_RELOCATE_SECRET_lower",
		"KAKERA_RELOCATE_SECRET_BAD-CHAR",
		"KAKERA_RELOCATE_SECRET_BAD\nCHAR",
		"KAKERA_RELOCATE_SECRET_BAD SPACE",
		"KAKERA_RELOCATE_SECRET_" + strings.Repeat("A", MaxRelocateSecretEnvNameBytes-len(RelocateSecretEnvPrefix)+1),
	}
	for _, name := range invalidEnv {
		if err := ValidateRelocateSecretEnvName(name); err == nil {
			t.Fatalf("expected invalid secret env name %q to fail", name)
		}
	}

	for _, id := range []string{"rule-1", "media.import_01"} {
		if err := ValidateRelocateRuleID(id); err != nil {
			t.Fatalf("expected valid rule id %q, got %v", id, err)
		}
	}
	for _, id := range []string{"", ".", "..", "bad/id", "bad id", "bad\nid", strings.Repeat("a", MaxRelocateRuleIDBytes+1)} {
		if err := ValidateRelocateRuleID(id); err == nil {
			t.Fatalf("expected invalid rule id %q to fail", id)
		}
	}
}

func TestRelocateJSONExtractSpecOKEqualsRoundTrip(t *testing.T) {
	for _, val := range []any{float64(200), float64(0), false, "", nil} {
		in := RelocateJSONExtractSpec{
			OKPath:   "code",
			OKEquals: val,
			Extract:  []RelocateJSONExtractEntry{{Path: "dest"}},
		}
		raw, err := jsonv2.Marshal(in)
		if err != nil {
			t.Fatalf("marshal %#v: %v", val, err)
		}
		var out RelocateJSONExtractSpec
		if err := jsonv2.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal %s: %v", raw, err)
		}
		if out.OKEquals != val {
			t.Fatalf("OKEquals round-trip for %#v (%s): got %#v", val, raw, out.OKEquals)
		}
	}
}

func TestCompileRelocateRuleDefaultsSecretsAndValidation(t *testing.T) {
	env := fakeRelocateEnv{
		"KAKERA_RELOCATE_SECRET_API": "secret-hdr-val",
		"KAKERA_RELOCATE_SECRET_KEY": "secret-qry-val",
	}
	rule := RelocateRuleConfig{
		ID: "media-sync",
		Match: RelocateMatchConfig{
			SourcePrefixes: []string{"/tmp/downloads/"},
		},
		Locators: []RelocateLocatorConfig{
			{
				Type:       RelocateLocatorPathRewrite,
				FromPrefix: "/tmp/downloads",
				ToPrefix:   "/data/media",
			},
			{
				Type: RelocateLocatorHTTPJSON,
				URL:  "https://api.example.local/v1/history",
				Headers: map[string]string{
					"Accept":        "application/json",
					"Authorization": "Bearer inline-secret",
				},
				HeaderEnv: map[string]string{
					"X-Api-Key": "KAKERA_RELOCATE_SECRET_API",
				},
				QueryEnv: map[string]string{
					"apikey": "KAKERA_RELOCATE_SECRET_KEY",
				},
				ExtractSpec: &RelocateJSONExtractSpec{
					OKPath:    "code",
					OKEquals:  200,
					ItemsPath: "data",
					Extract:   []RelocateJSONExtractEntry{{Path: "dest"}},
				},
				PathMaps: []RelocatePathMap{{From: "/virtual", To: "/data/media"}},
			},
			{
				Type:   RelocateLocatorFileJSON,
				Path:   "/data/manifests/moves.jsonl",
				Format: RelocateFileFormatNDJSON,
				ExtractSpec: &RelocateJSONExtractSpec{
					Extract: []RelocateJSONExtractEntry{{Path: "dest"}},
				},
				AllowedRoots: []string{"/data/media"},
			},
			{
				Type:       RelocateLocatorLocalScan,
				Roots:      []string{"/data/media"},
				IgnoreDirs: []string{"@eaDir", ".git"},
			},
		},
	}

	compiled, err := CompileRelocateRule(rule, pathalg.LocalPathFlavorPOSIX, env)
	if err != nil {
		t.Fatalf("CompileRelocateRule failed: %v", err)
	}
	if !compiled.Enabled || !compiled.AutoResume || !compiled.Resume || compiled.DryRun {
		t.Fatalf("unexpected defaults: %+v", compiled)
	}
	if compiled.SourceCheck != RelocateSourceCheckAnyMissing || compiled.VerifyMode != RelocateVerifyModeAuto {
		t.Fatalf("unexpected check/verify defaults: %v %v", compiled.SourceCheck, compiled.VerifyMode)
	}
	if len(compiled.Match.Protocols) != 1 || compiled.Match.Protocols[0] != task.ProtocolBitTorrent {
		t.Fatalf("unexpected default protocols: %v", compiled.Match.Protocols)
	}
	if len(compiled.Match.States) != 2 || compiled.Match.States[0] != RelocateMatchStateSeeding || compiled.Match.States[1] != RelocateMatchStateErrorNotFound {
		t.Fatalf("unexpected default states: %v", compiled.Match.States)
	}
	if compiled.Locators[0].AllowedRoots[0] != "/data/media" {
		t.Fatalf("expected inherited allowed_roots from to_prefix, got %v", compiled.Locators[0].AllowedRoots)
	}
	httpLoc := &compiled.Locators[1]
	if httpLoc.Scope != RelocateHTTPScopePass || httpLoc.Method != http.MethodGet || !httpLoc.StripFileSuffixes {
		t.Fatalf("unexpected http defaults: %+v", httpLoc)
	}
	req, err := http.NewRequest(http.MethodGet, httpLoc.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := httpLoc.ApplyHTTPHeaders(req); err != nil {
		t.Fatalf("ApplyHTTPHeaders: %v", err)
	}
	if req.Header.Get("Accept") != "application/json" ||
		req.Header.Get("Authorization") != "Bearer inline-secret" ||
		req.Header.Get("X-Api-Key") != "secret-hdr-val" {
		t.Fatalf("unexpected applied headers: %v", req.Header)
	}
	qSecrets, err := httpLoc.ResolveSecretQuery()
	if err != nil || qSecrets["apikey"] != "secret-qry-val" {
		t.Fatalf("ResolveSecretQuery = %v, %v", qSecrets, err)
	}
	redacted := httpLoc.RedactedHeaders()
	if redacted["Authorization"] != redact.Placeholder || redacted["X-Api-Key"] != redact.Placeholder || redacted["Accept"] != "application/json" {
		t.Fatalf("unexpected redacted headers: %v", redacted)
	}
	if compiled.Locators[3].MaxDepth != DefaultRelocateScanDepth {
		t.Fatalf("expected default scan depth %d, got %d", DefaultRelocateScanDepth, compiled.Locators[3].MaxDepth)
	}
}

func TestCompiledRelocateLocatorSecretsFailClosed(t *testing.T) {
	rule := RelocateRuleConfig{
		ID:    "secret-check",
		Match: RelocateMatchConfig{Categories: []string{"media"}},
		Locators: []RelocateLocatorConfig{{
			Type:      RelocateLocatorHTTPJSON,
			URL:       "https://api.example.local/v1/history",
			HeaderEnv: map[string]string{"X-Api-Key": "KAKERA_RELOCATE_SECRET_API"},
			QueryEnv:  map[string]string{"apikey": "KAKERA_RELOCATE_SECRET_KEY"},
			ExtractSpec: &RelocateJSONExtractSpec{
				Extract: []RelocateJSONExtractEntry{{Path: "dest"}},
			},
			AllowedRoots: []string{"/data"},
		}},
	}
	req, err := http.NewRequest(http.MethodGet, "https://api.example.local/v1/history", nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string]fakeRelocateEnv{
		"missing": {},
		"crlf": {
			"KAKERA_RELOCATE_SECRET_API": "bad\r\nX-Injected: 1",
			"KAKERA_RELOCATE_SECRET_KEY": "bad\nval",
		},
	} {
		t.Run(name, func(t *testing.T) {
			compiled, err := CompileRelocateRule(rule, pathalg.LocalPathFlavorPOSIX, env)
			if err != nil {
				t.Fatalf("compile should defer secret env check to execution: %v", err)
			}
			if err := compiled.Locators[0].ApplyHTTPHeaders(req); err == nil {
				t.Fatalf("%s: expected ApplyHTTPHeaders to fail closed", name)
			}
			if _, err := compiled.Locators[0].ResolveSecretQuery(); err == nil {
				t.Fatalf("%s: expected ResolveSecretQuery to fail closed", name)
			}
		})
	}
}

func TestCompileRelocateRuleRejectsInvalidConfigs(t *testing.T) {
	validHTTP := RelocateLocatorConfig{
		Type:         RelocateLocatorHTTPJSON,
		URL:          "http://127.0.0.1:8080/api",
		ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
		AllowedRoots: []string{"/data"},
	}
	negDepth := -1
	tooDeep := MaxRelocateScanDepth + 1
	badTimeout := algebraic.FromStdDuration(100 * time.Millisecond)
	badSettle := algebraic.FromStdDuration(MaxRelocateSettleDelay + time.Second)
	cases := []struct {
		name string
		rule RelocateRuleConfig
	}{
		{
			name: "empty_match_unbounded",
			rule: RelocateRuleConfig{ID: "r1", Locators: []RelocateLocatorConfig{validHTTP}},
		},
		{
			name: "no_locators",
			rule: RelocateRuleConfig{ID: "r1", Match: RelocateMatchConfig{SourcePrefixes: []string{"/dl"}}},
		},
		{
			name: "settle_delay_out_of_range",
			rule: RelocateRuleConfig{ID: "r1", Match: RelocateMatchConfig{Categories: []string{"tv"}}, SettleDelay: &badSettle, Locators: []RelocateLocatorConfig{validHTTP}},
		},
		{
			name: "http_authority_placeholder_ssrf",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					URL:          "http://{{task.name}}.internal/api",
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "http_non_http_scheme",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					URL:          "file:///etc/passwd",
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "http_bad_method",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					Method:       "DELETE",
					URL:          "http://127.0.0.1/api",
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "http_bad_header_env",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					URL:          "http://127.0.0.1/api",
					HeaderEnv:    map[string]string{"Authorization": "HOME"},
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "http_missing_allowed_roots_and_path_maps",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:        RelocateLocatorHTTPJSON,
					URL:         "http://127.0.0.1/api",
					ExtractSpec: &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
				}},
			},
		},
		{
			name: "http_timeout_too_small",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					URL:          "http://127.0.0.1/api",
					Timeout:      &badTimeout,
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "path_rewrite_partial_prefix",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorPathRewrite,
					FromPrefix:   "/dl",
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "file_json_root_path",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorFileJSON,
					Path:         "/",
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "local_scan_negative_depth",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:     RelocateLocatorLocalScan,
					Roots:    []string{"/data"},
					MaxDepth: &negDepth,
				}},
			},
		},
		{
			name: "local_scan_depth_exceeds_max",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:     RelocateLocatorLocalScan,
					Roots:    []string{"/data"},
					MaxDepth: &tooDeep,
				}},
			},
		},
		{
			name: "http_get_with_body_json",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					Method:       "GET",
					URL:          "http://127.0.0.1/api",
					BodyJSON:     map[string]any{"k": "v"},
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "cross_flavor_source_prefix",
			rule: RelocateRuleConfig{
				ID:       "r1",
				Match:    RelocateMatchConfig{SourcePrefixes: []string{`C:\downloads`}},
				Locators: []RelocateLocatorConfig{validHTTP},
			},
		},
		{
			name: "reserved_hints_locator_rejected",
			rule: RelocateRuleConfig{
				ID:       "r1",
				Match:    RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{Type: RelocateLocatorHints}},
			},
		},
		{
			name: "url_userinfo_credentials_rejected",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					URL:          "https://user:pass@api.example.local/v1",
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "url_query_placeholder_rejected",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					Scope:        RelocateHTTPScopeTask,
					URL:          "https://api.example.local/v1?id={{task.id}}",
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "url_fragment_placeholder_rejected",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					Scope:        RelocateHTTPScopeTask,
					URL:          "https://api.example.local/v1#{{task.id}}",
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "duplicate_canonical_headers_rejected",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					URL:          "https://api.example.local/v1",
					Headers:      map[string]string{"authorization": "a", "Authorization": "b"},
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "duplicate_canonical_header_env_rejected",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					URL:          "https://api.example.local/v1",
					HeaderEnv:    map[string]string{"x-api-key": "KAKERA_RELOCATE_SECRET_A", "X-Api-Key": "KAKERA_RELOCATE_SECRET_B"},
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "header_and_header_env_overlap_rejected",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					URL:          "https://api.example.local/v1",
					Headers:      map[string]string{"authorization": "a"},
					HeaderEnv:    map[string]string{"Authorization": "KAKERA_RELOCATE_SECRET_A"},
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "query_and_query_env_overlap_rejected",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					URL:          "https://api.example.local/v1",
					Query:        map[string]string{"apikey": "plain"},
					QueryEnv:     map[string]string{"apikey": "KAKERA_RELOCATE_SECRET_A"},
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "pass_scope_url_task_placeholder_rejected",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					Scope:        RelocateHTTPScopePass,
					URL:          "https://api.example.local/v1/items/{{task.id}}",
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "pass_scope_query_task_placeholder_rejected",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					URL:          "https://api.example.local/v1/items",
					Query:        map[string]string{"hash": "{{task.info_hash}}"},
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "pass_scope_body_task_placeholder_rejected",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorHTTPJSON,
					Method:       "POST",
					URL:          "https://api.example.local/v1/items",
					BodyJSON:     map[string]any{"id": "{{task.id}}"},
					ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "path_rewrite_replace_without_match_regex_rejected",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:         RelocateLocatorPathRewrite,
					Dirs:         []string{"/data/a"},
					Replace:      "/data/b",
					AllowedRoots: []string{"/data"},
				}},
			},
		},
		{
			name: "local_scan_ignore_dir_with_sep",
			rule: RelocateRuleConfig{
				ID:    "r1",
				Match: RelocateMatchConfig{Categories: []string{"tv"}},
				Locators: []RelocateLocatorConfig{{
					Type:       RelocateLocatorLocalScan,
					Roots:      []string{"/data"},
					IgnoreDirs: []string{"sub/dir"},
				}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := CompileRelocateRule(tc.rule, pathalg.LocalPathFlavorPOSIX, nil); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestRelocateRuleConfigJSONV2RoundTripAndInvalidEnumFailClosed(t *testing.T) {
	parsedHints, err := ParseRelocateLocatorKind("hints")
	if err != nil || parsedHints != RelocateLocatorHints {
		t.Fatalf("ParseRelocateLocatorKind(hints) = %v, %v", parsedHints, err)
	}
	rule := RelocateRuleConfig{
		ID:    "roundtrip-rule",
		Match: RelocateMatchConfig{SourcePrefixes: []string{"/tmp/dl"}},
		Locators: []RelocateLocatorConfig{
			{Type: RelocateLocatorPathRewrite, FromPrefix: "/tmp/dl", ToPrefix: "/data/media"},
			{
				Type:         RelocateLocatorHTTPJSON,
				URL:          "https://api.example.local/v1/done",
				ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
				AllowedRoots: []string{"/data/media"},
			},
			{
				Type:         RelocateLocatorFileJSON,
				Path:         "/data/manifest.json",
				ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
				AllowedRoots: []string{"/data/media"},
			},
			{Type: RelocateLocatorLocalScan, Roots: []string{"/data/media"}},
		},
	}
	raw, err := jsonv2.Marshal(rule)
	if err != nil {
		t.Fatalf("jsonv2.Marshal(valid rule with omitted optional enums) failed: %v", err)
	}
	var decoded RelocateRuleConfig
	if err := jsonv2.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("jsonv2.Unmarshal(%s) failed: %v", raw, err)
	}
	if _, err := CompileRelocateRule(decoded, pathalg.LocalPathFlavorPOSIX, nil); err != nil {
		t.Fatalf("CompileRelocateRule after JSON round-trip failed: %v", err)
	}

	// Non-zero invalid enum values MUST still fail closed on jsonv2.Marshal.
	badRules := []struct {
		name string
		r    RelocateRuleConfig
	}{
		{"bad_source_check", RelocateRuleConfig{ID: "r", SourceCheck: RelocateSourceCheck(255)}},
		{"bad_verify_mode", RelocateRuleConfig{ID: "r", VerifyMode: RelocateVerifyMode(255)}},
		{"bad_http_scope", RelocateRuleConfig{ID: "r", Locators: []RelocateLocatorConfig{{Type: RelocateLocatorHTTPJSON, Scope: RelocateHTTPScope(255)}}}},
		{"bad_file_format", RelocateRuleConfig{ID: "r", Locators: []RelocateLocatorConfig{{Type: RelocateLocatorFileJSON, Format: RelocateFileFormat(255)}}}},
	}
	for _, tc := range badRules {
		if _, err := jsonv2.Marshal(tc.r); err == nil {
			t.Fatalf("%s: expected jsonv2.Marshal to fail closed on non-zero invalid enum", tc.name)
		}
	}
}

func TestCompileRelocateRuleTaskScopeAndMutationIsolation(t *testing.T) {
	protocols := []task.Protocol{task.ProtocolBitTorrent}
	states := []RelocateMatchState{RelocateMatchStateSeeding}
	bodyMap := map[string]any{"nested": []any{"{{task.id}}"}}
	rule := RelocateRuleConfig{
		ID: "task-scope-rule",
		Match: RelocateMatchConfig{
			Categories: []string{"media"},
			Protocols:  protocols,
			States:     states,
		},
		Locators: []RelocateLocatorConfig{{
			Type:         RelocateLocatorHTTPJSON,
			Scope:        RelocateHTTPScopeTask,
			Method:       "POST",
			URL:          "https://api.example.local/v1/tasks/{{task.id}}",
			Query:        map[string]string{"hash": "{{task.info_hash}}"},
			BodyJSON:     bodyMap,
			ExtractSpec:  &RelocateJSONExtractSpec{Extract: []RelocateJSONExtractEntry{{Path: "dest"}}},
			AllowedRoots: []string{"/data"},
		}},
	}
	compiled, err := CompileRelocateRule(rule, pathalg.LocalPathFlavorPOSIX, nil)
	if err != nil {
		t.Fatalf("CompileRelocateRule task scope failed: %v", err)
	}
	protocols[0] = task.ProtocolHTTP
	states[0] = RelocateMatchStatePaused
	bodyMap["nested"].([]any)[0] = "mutated"

	if compiled.Match.Protocols[0] != task.ProtocolBitTorrent || compiled.Match.States[0] != RelocateMatchStateSeeding {
		t.Fatalf("compiled match slices aliased caller mutation: %+v", compiled.Match)
	}
	compiledNested := compiled.Locators[0].BodyJSON.(map[string]any)["nested"].([]any)
	if compiledNested[0] != "{{task.id}}" {
		t.Fatalf("compiled BodyJSON aliased caller mutation: %#v", compiledNested)
	}
}
