package main

import (
	"cmp"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/wentf9/kakera/internal/entry/cli"
	"github.com/wentf9/kakera/internal/host/config"
	"go.uber.org/goleak"
)

func TestConfigSurfaceContract_All86FieldSpecsAPIAndWebUIBijection(t *testing.T) {
	defer goleak.VerifyNone(t)

	specs := config.AllFieldSpecs()
	wantKeys := make([]string, 0, len(specs))
	for _, spec := range specs {
		wantKeys = append(wantKeys, spec.Key)
	}
	slices.Sort(wantKeys)
	if len(wantKeys) != 129 {
		t.Fatalf("config.AllFieldSpecs() count = %d, want 129", len(wantKeys))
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

	assertCLIRuntimeConfigSchemaBijection(t, specs, wantKeys, apiFieldKinds)

	excludedWebUI := []string{
		"proxy.rules",
		"storage.auto_resume",
		"storage.db_name",
		"storage.part_suffix",
		"storage.state_dir",
	}
	wantWebUI := make([]string, 0, len(wantKeys)-len(excludedWebUI))
	for _, key := range wantKeys {
		if !slices.Contains(excludedWebUI, key) {
			wantWebUI = append(wantWebUI, key)
		}
	}

	rtPath := filepath.Join("..", "..", "internal", "entry", "webui", "assets", "js", "runtime-config.js")
	raw, err := os.ReadFile(rtPath)
	if err != nil {
		t.Fatalf("read runtime-config.js: %v", err)
	}
	keyRE := regexp.MustCompile(`key:\s*"([a-z0-9_]+\.[a-z0-9_.]+)"`)
	matches := keyRE.FindAllStringSubmatch(string(raw), -1)
	seen := make(map[string]int, len(matches))
	gotWebUI := make([]string, 0, len(matches))
	for _, m := range matches {
		k := m[1]
		seen[k]++
		if seen[k] > 1 {
			t.Errorf("duplicate field key in runtime-config.js: %s", k)
		}
		gotWebUI = append(gotWebUI, k)
	}
	slices.Sort(gotWebUI)
	if !slices.Equal(gotWebUI, wantWebUI) {
		t.Fatalf("runtime-config.js keys diverge from mutable config.AllFieldSpecs():\nwebui (%d): %v\nwant (%d):  %v",
			len(gotWebUI), gotWebUI, len(wantWebUI), wantWebUI)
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
