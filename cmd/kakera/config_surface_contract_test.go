package main

import (
	"bytes"
	"cmp"
	"context"
	jsonv2 "encoding/json/v2"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wentf9/kakera/internal/entry/api"
	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"go.uber.org/goleak"
)

func TestConfigSurfaceContract_All163FieldSpecsAPISchemaCLIAndDiffBijection(t *testing.T) {
	defer goleak.VerifyNone(t)

	specs := config.AllFieldSpecs()
	wantKeys := make([]string, 0, len(specs))
	for _, spec := range specs {
		wantKeys = append(wantKeys, spec.Key)
	}
	slices.Sort(wantKeys)
	if len(wantKeys) != 163 {
		t.Fatalf("config.AllFieldSpecs() count = %d, want 163", len(wantKeys))
	}

	apiTypesPath := filepath.Join("..", "..", "internal", "entry", "api", "config_types.go")
	apiStructs := parseConfigSurfaceStructDefs(t, apiTypesPath)
	apiFieldKinds := make(map[string]cli.ConfigValueKind, len(wantKeys))
	collectConfigSurfaceJSONFieldKinds(t, apiStructs, "RuntimeConfigDTO", "", apiFieldKinds)
	apiKeys := slices.Sorted(maps.Keys(apiFieldKinds))
	if !slices.Equal(apiKeys, wantKeys) {
		t.Fatalf("api.RuntimeConfigDTO JSON keys diverge from config.AllFieldSpecs():\napi (%d):   %v\nspecs (%d): %v",
			len(apiKeys), apiKeys, len(wantKeys), wantKeys)
	}

	assertAPIConfigSchemaBijection(t, specs, wantKeys)
	assertCLIRuntimeConfigSchemaBijection(t, specs, wantKeys, apiFieldKinds)
	assertReloadDiffCoversAllFields(t, wantKeys)
	assertWebUISchemaDriverParity(t, specs)
}

func assertAPIConfigSchemaBijection(t *testing.T, specs []config.FieldSpec, wantKeys []string) {
	t.Helper()

	schema, err := buildConfigSchemaDTO()
	if err != nil {
		t.Fatalf("buildConfigSchemaDTO(): %v", err)
	}
	if schema.Version != 1 {
		t.Fatalf("ConfigSchemaDTO.Version = %d, want 1", schema.Version)
	}
	if len(schema.Sections) != 15 {
		t.Fatalf("ConfigSchemaDTO.Sections count = %d, want 15 (%v)", len(schema.Sections), schema.Sections)
	}
	if len(schema.Fields) != len(wantKeys) {
		t.Fatalf("ConfigSchemaDTO.Fields count = %d, want %d", len(schema.Fields), len(wantKeys))
	}

	seenWireKinds := make(map[string]bool, 11)
	specByKey := make(map[string]config.FieldSpec, len(specs))
	for _, spec := range specs {
		specByKey[spec.Key] = spec
	}

	gotKeys := make([]string, 0, len(schema.Fields))
	for _, field := range schema.Fields {
		gotKeys = append(gotKeys, field.Key)
		spec, ok := specByKey[field.Key]
		if !ok {
			t.Errorf("schema field %q missing from config.AllFieldSpecs()", field.Key)
			continue
		}
		seenWireKinds[field.ValueKind] = true
		assertAPIConfigSchemaFieldMatchesSpec(t, field, spec)
	}
	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("ConfigSchemaDTO.Fields keys diverge from config.AllFieldSpecs()")
	}
	for _, wantKind := range []string{
		"string", "bool", "int", "float", "duration",
		"byte_size", "byte_rate", "seed_time", "enum", "string_slice", "json",
	} {
		if !seenWireKinds[wantKind] {
			t.Errorf("ConfigSchemaDTO missing semantic WireKind %q", wantKind)
		}
	}
}

func assertAPIConfigSchemaFieldMatchesSpec(t *testing.T, field api.ConfigFieldSchemaDTO, spec config.FieldSpec) {
	t.Helper()
	if field.Section != spec.Section() || field.Tier != spec.Tier.String() || field.ValueKind != spec.ValueKind.WireKind() {
		t.Errorf("schema field %q metadata mismatch: got=(%q,%q,%q) want=(%q,%q,%q)",
			field.Key, field.Section, field.Tier, field.ValueKind, spec.Section(), spec.Tier.String(), spec.ValueKind.WireKind())
	}
	if len(field.Default) == 0 || !field.Default.IsValid() {
		t.Errorf("schema field %q has missing or invalid Default %q", field.Key, string(field.Default))
	}
	if spec.SecretKind == config.SecretScalar && string(field.Default) != `""` {
		t.Errorf("scalar secret schema field %q Default = %s, want empty string", field.Key, string(field.Default))
	}
	if field.EnvVar != spec.EnvVar ||
		field.ReadOnly != spec.ReadOnly ||
		field.StartupOnly != spec.StartupOnly ||
		field.Privileged != spec.Privileged ||
		field.DeferredWhenBTActive != spec.DeferredWhenBTActive ||
		field.HasSecret != spec.HasSecret {
		t.Errorf("schema field %q flags diverge from FieldSpec: got=%+v spec=%+v", field.Key, field, spec)
	}
	wantSecretKind := ""
	if spec.SecretKind != config.SecretNone {
		wantSecretKind = spec.SecretKind.String()
	}
	if field.SecretKind != wantSecretKind {
		t.Errorf("schema field %q SecretKind = %q, want %q", field.Key, field.SecretKind, wantSecretKind)
	}
	if !slices.Equal(field.EnumValues, spec.EnumValues()) {
		t.Errorf("schema field %q EnumValues = %v, want %v", field.Key, field.EnumValues, spec.EnumValues())
	}
	if spec.SecretKind == config.SecretNone {
		raw, mErr := jsonv2.Marshal(field)
		if mErr != nil {
			t.Fatalf("marshal schema field %q: %v", field.Key, mErr)
		}
		if strings.Contains(string(raw), `"secret_kind"`) {
			t.Errorf("non-secret schema field %q serialized secret_kind on wire: %s", field.Key, string(raw))
		}
	}
}

func assertReloadDiffCoversAllFields(t *testing.T, wantKeys []string) {
	t.Helper()
	defCfg := config.DefaultConfig()
	for _, key := range wantKeys {
		eq, handled := configFieldEqual(defCfg, defCfg, key)
		if !handled {
			t.Errorf("reload_diff.go:configFieldEqual does not handle %q", key)
		} else if !eq {
			t.Errorf("reload_diff.go:configFieldEqual(default, default, %q) = false, want true", key)
		}
	}
}

func parseConfigSurfaceStructDefs(t *testing.T, path string) map[string]*ast.StructType {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", path, err)
	}
	out := make(map[string]*ast.StructType)
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			if st, ok := ts.Type.(*ast.StructType); ok {
				out[ts.Name.Name] = st
			}
		}
	}
	return out
}

func assertCLIRuntimeConfigSchemaBijection(
	t *testing.T,
	specs []config.FieldSpec,
	wantKeys []string,
	apiFieldKinds map[string]cli.ConfigValueKind,
) {
	t.Helper()

	cliMeta := cli.AllRuntimeConfigFieldMeta()
	if len(cliMeta) != len(wantKeys) {
		t.Fatalf("cli.AllRuntimeConfigFieldMeta() count = %d, want %d", len(cliMeta), len(wantKeys))
	}
	if !slices.IsSortedFunc(cliMeta, func(a, b cli.RuntimeConfigFieldMeta) int {
		return cmp.Compare(a.Key, b.Key)
	}) {
		t.Fatal("cli.AllRuntimeConfigFieldMeta() must be sorted lexicographically by Key")
	}

	specByKey := make(map[string]config.FieldSpec, len(specs))
	for _, spec := range specs {
		specByKey[spec.Key] = spec
	}

	gotCLIKeys := make([]string, 0, len(cliMeta))
	for i, meta := range cliMeta {
		if i > 0 && cliMeta[i-1].Key == meta.Key {
			t.Fatalf("duplicate key in cli.AllRuntimeConfigFieldMeta(): %q", meta.Key)
		}
		if !meta.Kind.IsValid() {
			t.Fatalf("cli field %q has invalid ConfigValueKind %v", meta.Key, meta.Kind)
		}
		gotCLIKeys = append(gotCLIKeys, meta.Key)

		lookedUp, ok := cli.LookupRuntimeConfigFieldMeta(meta.Key)
		if !ok || lookedUp != meta {
			t.Fatalf("cli.LookupRuntimeConfigFieldMeta(%q) = (%+v, %v), want (%+v, true)", meta.Key, lookedUp, ok, meta)
		}
		wantKind, hasAPI := apiFieldKinds[meta.Key]
		if !hasAPI {
			t.Errorf("cli field %q missing from api.RuntimeConfigDTO", meta.Key)
			continue
		}
		if meta.Kind != wantKind {
			t.Errorf("cli field %q Kind = %s, want %s (from api.RuntimeConfigDTO)", meta.Key, meta.Kind, wantKind)
		}
		spec, hasSpec := specByKey[meta.Key]
		if !hasSpec {
			t.Errorf("cli field %q missing from config.AllFieldSpecs()", meta.Key)
			continue
		}
		if meta.HasSecret != spec.HasSecret {
			t.Errorf("cli field %q HasSecret = %v, want %v (from config.AllFieldSpecs())", meta.Key, meta.HasSecret, spec.HasSecret)
		}
		if meta.SecretKind.String() != spec.SecretKind.String() {
			t.Errorf("cli field %q SecretKind = %s, want %s (from config.AllFieldSpecs())", meta.Key, meta.SecretKind, spec.SecretKind)
		}
	}
	if !slices.Equal(gotCLIKeys, wantKeys) {
		t.Fatalf("cli.AllRuntimeConfigFieldMeta() keys diverge from config.AllFieldSpecs():\ncli (%d):   %v\nspecs (%d): %v",
			len(gotCLIKeys), gotCLIKeys, len(wantKeys), wantKeys)
	}

	cliMeta[0].Key = "mutated.key"
	fresh := cli.AllRuntimeConfigFieldMeta()
	if fresh[0].Key != wantKeys[0] {
		t.Fatalf("mutating returned AllRuntimeConfigFieldMeta() slice affected subsequent call: got %q, want %q", fresh[0].Key, wantKeys[0])
	}
}

func collectConfigSurfaceJSONFieldKinds(
	t *testing.T,
	structs map[string]*ast.StructType,
	structName, prefix string,
	out map[string]cli.ConfigValueKind,
) {
	t.Helper()
	st, ok := structs[structName]
	if !ok {
		t.Fatalf("struct %q not found in config_types.go", structName)
	}
	for _, f := range st.Fields.List {
		name := extractConfigSurfaceJSONTagName(f.Tag)
		if name == "" || name == "-" {
			continue
		}
		full := name
		if prefix != "" {
			full = prefix + "." + name
		}
		if id, ok := f.Type.(*ast.Ident); ok {
			if _, isNested := structs[id.Name]; isNested {
				collectConfigSurfaceJSONFieldKinds(t, structs, id.Name, full, out)
				continue
			}
		}
		kind := astExprToConfigValueKind(t, full, f.Type)
		if _, dup := out[full]; dup {
			t.Fatalf("duplicate JSON key %q in api.RuntimeConfigDTO", full)
		}
		out[full] = kind
	}
}

func astExprToConfigValueKind(t *testing.T, key string, expr ast.Expr) cli.ConfigValueKind {
	t.Helper()
	switch typ := expr.(type) {
	case *ast.Ident:
		switch typ.Name {
		case "string":
			return cli.ConfigValueString
		case "bool":
			return cli.ConfigValueBool
		case "int":
			return cli.ConfigValueInt
		case "float64":
			return cli.ConfigValueFloat
		default:
			t.Fatalf("unhandled Go field type %q for api.RuntimeConfigDTO key %q", typ.Name, key)
		}
	case *ast.ArrayType:
		if typ.Len != nil {
			t.Fatalf("unexpected fixed array type for api.RuntimeConfigDTO key %q", key)
		}
		elt, ok := typ.Elt.(*ast.Ident)
		if !ok {
			t.Fatalf("unexpected slice element AST type %T for api.RuntimeConfigDTO key %q", typ.Elt, key)
		}
		if elt.Name == "string" {
			return cli.ConfigValueStringSlice
		}
		if strings.HasSuffix(elt.Name, "DTO") {
			return cli.ConfigValueJSON
		}
		t.Fatalf("unhandled slice element type []%s for api.RuntimeConfigDTO key %q", elt.Name, key)
	default:
		t.Fatalf("unhandled AST type %T for api.RuntimeConfigDTO key %q", expr, key)
	}
	return cli.ConfigValueInvalid
}

func extractConfigSurfaceJSONTagName(lit *ast.BasicLit) string {
	if lit == nil {
		return ""
	}
	tag := strings.Trim(lit.Value, "`")
	idx := strings.Index(tag, `json:"`)
	if idx < 0 {
		return ""
	}
	rest := tag[idx+len(`json:"`):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		return ""
	}
	name, _, _ := strings.Cut(rest[:end], ",")
	return name
}

func assertWebUISchemaDriverParity(t *testing.T, specs []config.FieldSpec) {
	t.Helper()

	wantWireKinds := collectSortedUniqueWireKinds(specs)
	wantJSONKeys := collectSortedJSONFieldKeys(specs)

	assetsDir, err := filepath.Abs(filepath.Join("..", "..", "internal", "entry", "webui", "assets"))
	if err != nil {
		t.Fatalf("resolve webui assets dir: %v", err)
	}

	assertWebUILocaleBijectionForSpecs(t, assetsDir, specs)

	nodePath, err := exec.LookPath("node")
	if err != nil {
		if strings.TrimSpace(os.Getenv("KAKERA_REQUIRE_NODE")) == "1" {
			t.Fatalf("KAKERA_REQUIRE_NODE=1 but node was not found in PATH: %v", err)
		}
		t.Log("node not installed; skipping WebUI schema-driver Node VM render parity check")
		return
	}

	schemaDTO, err := buildConfigSchemaDTO()
	if err != nil {
		t.Fatalf("buildConfigSchemaDTO(): %v", err)
	}
	snapshot := api.RuntimeConfigSnapshotDTO{
		Values:           buildRuntimeConfigDTO(config.DefaultConfig()),
		Sources:          map[string]string{},
		Schema:           schemaDTO,
		DBOverrides:      []string{},
		RuntimeOverrides: []string{},
		PendingFields:    []string{},
		BoundAddr:        "127.0.0.1:6800",
		ConfigFile:       "/etc/kakera/kakera.yaml",
		HasSecret:        true,
	}
	payload := struct {
		WantWireKinds []string                     `json:"want_wire_kinds"`
		WantJSONKeys  []string                     `json:"want_json_keys"`
		Snapshot      api.RuntimeConfigSnapshotDTO `json:"snapshot"`
	}{
		WantWireKinds: wantWireKinds,
		WantJSONKeys:  wantJSONKeys,
		Snapshot:      snapshot,
	}
	payloadJSON, err := jsonv2.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal schema-driver payload: %v", err)
	}

	payloadFile := filepath.Join(t.TempDir(), "payload.json")
	if err := os.WriteFile(payloadFile, payloadJSON, 0o600); err != nil {
		t.Fatalf("write schema-driver payload file: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, nodePath, "-", assetsDir, payloadFile)
	cmd.Stdin = strings.NewReader(webuiSchemaDriverParityNodeScript)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("WebUI schema-driver Node parity test failed: %v (ctxErr=%v)\nstdout:\n%s\nstderr:\n%s", err, ctx.Err(), outBuf.String(), errBuf.String())
	}
}

func collectSortedUniqueWireKinds(specs []config.FieldSpec) []string {
	seen := make(map[string]bool, 11)
	out := make([]string, 0, 11)
	for _, spec := range specs {
		wk := spec.ValueKind.WireKind()
		if !seen[wk] {
			seen[wk] = true
			out = append(out, wk)
		}
	}
	slices.Sort(out)
	return out
}

func collectSortedJSONFieldKeys(specs []config.FieldSpec) []string {
	var out []string
	for _, spec := range specs {
		if spec.ValueKind == config.FieldValueJSON {
			out = append(out, spec.Key)
		}
	}
	slices.Sort(out)
	return out
}

func assertWebUILocaleBijectionForSpecs(t *testing.T, assetsDir string, specs []config.FieldSpec) {
	t.Helper()
	sections := make(map[string]bool, 15)
	for _, spec := range specs {
		sections[spec.Section()] = true
	}
	for _, loc := range []string{"en.json", "zh-CN.json", "zh-TW.json", "ja.json"} {
		raw, err := os.ReadFile(filepath.Join(assetsDir, "locales", loc))
		if err != nil {
			t.Fatalf("read locale %s: %v", loc, err)
		}
		var root map[string]any
		if err := jsonv2.Unmarshal(raw, &root); err != nil {
			t.Fatalf("unmarshal locale %s: %v", loc, err)
		}
		for sec := range sections {
			for _, leaf := range []string{"title", "desc"} {
				s, _ := lookupNestedJSON(root, "cfg.section."+sec+"."+leaf).(string)
				if strings.TrimSpace(s) == "" {
					t.Errorf("locale %s missing cfg.section.%s.%s", loc, sec, leaf)
				}
			}
		}
		for _, spec := range specs {
			for _, leaf := range []string{"label", "desc"} {
				s, _ := lookupNestedJSON(root, "cfg.field."+spec.Key+"."+leaf).(string)
				if strings.TrimSpace(s) == "" {
					t.Errorf("locale %s missing cfg.field.%s.%s", loc, spec.Key, leaf)
				}
			}
		}
	}
}

const webuiSchemaDriverParityNodeScript = `
"use strict";
const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const assetsDir = process.argv[2];
const payload = JSON.parse(fs.readFileSync(process.argv[3], "utf8"));

class FakeClassList {
  constructor(el) { this._el = el; }
  _parts() { return String(this._el.className || "").split(/\s+/).filter(Boolean); }
  contains(c) { return this._parts().includes(c); }
  add(...cs) { const s = new Set(this._parts()); cs.forEach((c) => c && s.add(c)); this._el.className = [...s].join(" "); }
  remove(...cs) { const s = new Set(this._parts()); cs.forEach((c) => s.delete(c)); this._el.className = [...s].join(" "); }
  toggle(c, force) { const next = force === undefined ? !this.contains(c) : Boolean(force); if (next) this.add(c); else this.remove(c); return next; }
}

class FakeElement {
  constructor(tag) {
    this.nodeType = 1;
    this.tagName = String(tag || "div").toUpperCase();
    this.className = "";
    this.classList = new FakeClassList(this);
    this.children = [];
    this.parentNode = null;
    this._attrs = new Map();
    this._listeners = new Map();
    this._text = "";
    this.value = "";
    this.checked = false;
    this.disabled = false;
    this.type = "";
    this.id = "";
    this.validity = { badInput: false };
  }
  get textContent() { return this.children.length === 0 ? this._text : this.children.map((c) => c.textContent).join(""); }
  set textContent(v) { this.children = []; this._text = v === undefined || v === null ? "" : String(v); }
  set innerHTML(_v) { throw new Error("forbidden innerHTML write"); }
  set outerHTML(_v) { throw new Error("forbidden outerHTML write"); }
  insertAdjacentHTML() { throw new Error("forbidden insertAdjacentHTML call"); }
  setAttribute(k, v) {
    if (String(k).toLowerCase() === "style") throw new Error("forbidden inline style attribute");
    const val = String(v);
    this._attrs.set(k, val);
    if (k === "id") this.id = val;
    if (k === "class") this.className = val;
  }
  getAttribute(k) { return this._attrs.has(k) ? this._attrs.get(k) : null; }
  removeAttribute(k) { this._attrs.delete(k); }
  appendChild(c) { if (!c) return c; c.parentNode = this; this.children.push(c); return c; }
  append(...ns) { for (const n of ns) if (n) this.appendChild(typeof n === "string" ? { nodeType: 3, textContent: n } : n); }
  addEventListener(type, fn) { if (!this._listeners.has(type)) this._listeners.set(type, []); this._listeners.get(type).push(fn); }
  dispatchEvent(ev) { for (const fn of (this._listeners.get(ev.type) || []).slice()) fn(ev); }
  click() { if (!this.disabled) this.dispatchEvent({ type: "click" }); }
  querySelectorAll(attr) {
    const out = [];
    const walk = (n) => {
      for (const c of n.children || []) {
        if (c.nodeType === 1) {
          if (c.getAttribute(attr) !== null) out.push(c);
          walk(c);
        }
      }
    };
    walk(this);
    return out;
  }
}

const doc = {
  activeElement: null,
  createElement: (tag) => new FakeElement(tag),
  createDocumentFragment: () => new FakeElement("fragment"),
  getElementById: () => null,
  write() { throw new Error("forbidden document.write"); },
};

const apiCalls = [];
const sandbox = {
  console, Date, Math, URL, TextEncoder, Intl, setTimeout, clearTimeout,
  document: doc,
  Element: FakeElement,
  kakera: {
    state: { capabilities: { apiV1: true, hasRuntimeConfig: true, hasConfigReload: true } },
    t: (_k, _p, fb) => (fb !== undefined ? String(fb) : ""),
    showToast() {},
    showError() {},
    confirm: async () => true,
    formatBytes: (n) => String(n) + " B",
    formatErrorDetail: (e) => String(e && e.message || ""),
    refreshCapabilities() {},
    register() {},
    apiFetch: async (url, init) => {
      apiCalls.push({ url, method: init.method });
      if (url === "/kakera/api/v1/config" && init.method === "GET") return payload.snapshot;
      if (url === "/kakera/api/v1/config/reload" && init.method === "POST") return { applied: [], unchanged: true };
      return {};
    },
  },
};
sandbox.globalThis = sandbox;
sandbox.window = sandbox;

const ctx = vm.createContext(sandbox);
for (const rel of ["js/config-validators.js", "js/task-options.js", "js/config-widgets.js", "js/config-panel.js", "js/settings.js"]) {
  vm.runInContext(fs.readFileSync(path.join(assetsDir, rel), "utf8"), ctx, { filename: rel });
}

const gotValidatorKinds = [...sandbox.kakeraConfigValidators.SUPPORTED_VALUE_KINDS].sort();
const gotWidgetKinds = [...sandbox.kakeraConfigWidgets.RENDERABLE_VALUE_KINDS].sort();
const gotJsonWidgets = Object.keys(sandbox.kakeraConfigWidgets.JSON_WIDGETS).sort();

assert.deepEqual(gotValidatorKinds, payload.want_wire_kinds, "SUPPORTED_VALUE_KINDS must cover every WireKind");
assert.deepEqual(gotWidgetKinds, payload.want_wire_kinds, "RENDERABLE_VALUE_KINDS must cover every WireKind");
assert.deepEqual(gotJsonWidgets, payload.want_json_keys, "JSON_WIDGETS must cover every FieldValueJSON field");

async function main() {
  const panel = sandbox.kakeraConfigPanel.create({
    kakera: sandbox.kakera,
    isActive: () => true,
    getActiveSection: () => "cfg-download",
    requestRender() {},
    requestChromeRender() {},
    navigateSection() {},
    suppressRemoteChange() {},
  });

  const ok = await panel.load();
  assert.equal(ok, true, "panel.load() must succeed with real Go snapshot");

  const sections = panel.getSections();
  assert.equal(sections.length, 15, "must render exactly 15 sections 1:1 with schema.sections");

  const renderedKeys = new Set();
  for (const sec of sections) {
    const dom = panel.renderSection(sec.id);
    for (const card of dom.querySelectorAll("data-cfg-key")) {
      renderedKeys.add(card.getAttribute("data-cfg-key"));
    }
  }
  assert.equal(renderedKeys.size, 163, "all 163 schema fields must render across the 15 sections");

  // Verify POST /kakera/api/v1/config/reload follows up with GET /kakera/api/v1/config.
  apiCalls.length = 0;
  const dom0 = panel.renderSection("cfg-server");
  const reloadBtn = dom0.querySelectorAll("data-cfg-action").find((el) => el.getAttribute("data-cfg-action") === "reload");
  assert.ok(reloadBtn, "reload button must render");
  reloadBtn.click();
  for (let i = 0; i < 6; i++) await new Promise((r) => setTimeout(r, 0));
  assert.equal(apiCalls[0].url, "/kakera/api/v1/config/reload");
  assert.equal(apiCalls[0].method, "POST");
  assert.equal(apiCalls[1].url, "/kakera/api/v1/config");
  assert.equal(apiCalls[1].method, "GET");
}

main().catch((err) => { console.error(err); process.exit(1); });
`
