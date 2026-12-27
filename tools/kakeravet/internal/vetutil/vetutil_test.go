package vetutil_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"reflect"
	"testing"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
)

func TestIsSyntheticTestMainAndStdlib(t *testing.T) {
	testPkg := types.NewPackage(vetutil.RootModule+"/core/domain/task.test", "main")
	if !vetutil.IsSyntheticTestMain(&analysis.Pass{Pkg: testPkg}) {
		t.Fatal("expected synthetic .test main package to be detected")
	}
	nonMain := types.NewPackage(vetutil.RootModule+"/core/domain/task_test", "task_test")
	if vetutil.IsSyntheticTestMain(&analysis.Pass{Pkg: nonMain}) {
		t.Fatal("unexpected match for external _test package")
	}

	if !vetutil.IsStdlibImport("encoding/json/v2") {
		t.Fatal("encoding/json/v2 should be recognized as stdlib")
	}
	if vetutil.IsStdlibImport("golang.org/x/tools/go/analysis") {
		t.Fatal("golang.org/x/tools should not be stdlib")
	}
	if vetutil.IsStdlibImport("C") || vetutil.IsStdlibImport("") || vetutil.IsStdlibImport("/abs") {
		t.Fatal("C, empty, and /abs should not be stdlib")
	}
}

func TestDirectivesAndNolintParsing(t *testing.T) {
	cg := &ast.CommentGroup{
		List: []*ast.Comment{
			{Slash: token.Pos(1), Text: "//kakera:opaque"},
			{Slash: token.Pos(20), Text: "//kakera:failclosed"},
			{Slash: token.Pos(40), Text: "//kakera:borrowed"},
			{Slash: token.Pos(60), Text: "//kakera:syncclosure"},
			{Slash: token.Pos(80), Text: "//kakera:secretuse"},
			{Slash: token.Pos(100), Text: "//kakera:dto"},
			{Slash: token.Pos(120), Text: "//kakera:buildvar"},
			{Slash: token.Pos(140), Text: "//kakera:unknown-ignored"},
			{Slash: token.Pos(160), Text: "// kakera:opaque prose should not match"},
		},
	}
	dirs := vetutil.ParseCommentGroup(cg)
	if len(dirs) != 7 {
		t.Fatalf("got %d directives (%+v), want 7", len(dirs), dirs)
	}
	assertDirectivesPresent(t, cg)
	assertNolintCases(t)
}

func assertDirectivesPresent(t *testing.T, cg *ast.CommentGroup) {
	t.Helper()
	wantKinds := []vetutil.DirectiveKind{
		vetutil.DirectiveOpaque,
		vetutil.DirectiveFailClosed,
		vetutil.DirectiveBorrowed,
		vetutil.DirectiveSyncClosure,
		vetutil.DirectiveSecretUse,
		vetutil.DirectiveDTO,
		vetutil.DirectiveBuildVar,
	}
	for _, k := range wantKinds {
		if !vetutil.HasDirective(cg, k) {
			t.Fatalf("HasDirective(%v) returned false", k)
		}
	}
	if _, ok := vetutil.FindDirective(cg, vetutil.DirectiveUnknown); ok {
		t.Fatal("FindDirective(unknown) should return false")
	}
	if dir, ok := vetutil.ParseLineDirective("kakera:opaque custom-note", token.Pos(1)); !ok || dir.Kind != vetutil.DirectiveOpaque || dir.Arg != "custom-note" {
		t.Fatalf("ParseLineDirective with arg got (%+v, %v)", dir, ok)
	}
}

func TestTypeSpecHasDirectiveAndTypeHelpers(t *testing.T) {
	fset := token.NewFileSet()
	src := `package sample
type ErrAlias = error
type Item struct{}
//kakera:opaque
type SingleDoc struct{}
type (
	//kakera:failclosed
	First int
	Second int
)
type Trailing int //kakera:failclosed
`
	f, err := parser.ParseFile(fset, "sample.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Types: make(map[ast.Expr]types.TypeAndValue),
		Defs:  make(map[*ast.Ident]types.Object),
	}
	conf := types.Config{Importer: importer.Default()}
	if _, err := conf.Check("example.com/sample", fset, []*ast.File{f}, info); err != nil {
		t.Fatal(err)
	}
	pass := &analysis.Pass{Fset: fset, Files: []*ast.File{f}, TypesInfo: info}
	if vetutil.IsPosInTestFile(pass, f.Package) {
		t.Fatal("sample.go should not be treated as a test file")
	}
	assertTypeSpecDirectives(t, f)
	assertUnwrapAndErrorHelpers(t, f, info)
}

func assertTypeSpecDirectives(t *testing.T, f *ast.File) {
	t.Helper()
	got := make(map[string]bool)
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts := spec.(*ast.TypeSpec)
			got[ts.Name.Name+":opaque"] = vetutil.TypeSpecHasDirective(gen, ts, vetutil.DirectiveOpaque)
			got[ts.Name.Name+":failclosed"] = vetutil.TypeSpecHasDirective(gen, ts, vetutil.DirectiveFailClosed)
		}
	}
	if !got["SingleDoc:opaque"] || !got["First:failclosed"] || got["Second:failclosed"] || !got["Trailing:failclosed"] {
		t.Fatalf("unexpected TypeSpecHasDirective results: %+v", got)
	}
}

func assertUnwrapAndErrorHelpers(t *testing.T, f *ast.File, info *types.Info) {
	t.Helper()
	defs := collectTypeDefsByName(f, info)
	if !vetutil.IsErrorInterfaceType(defs["ErrAlias"]) {
		t.Fatal("ErrAlias should satisfy IsErrorInterfaceType")
	}
	named, ok := vetutil.UnwrapNamedType(types.NewPointer(defs["Item"]))
	if !ok || named.Obj().Name() != "Item" {
		t.Fatalf("UnwrapNamedType(*Item) got (%v, %v)", named, ok)
	}
	if vetutil.UnwrapStructType(types.NewPointer(types.NewPointer(defs["Item"]))) == nil {
		t.Fatal("UnwrapStructType(**Item) should return struct")
	}
	if vetutil.IsErrorInterfaceType(types.Typ[types.Int]) {
		t.Fatal("int should not satisfy IsErrorInterfaceType")
	}
}

func collectTypeDefsByName(f *ast.File, info *types.Info) map[string]types.Type {
	out := make(map[string]types.Type)
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts := spec.(*ast.TypeSpec)
			out[ts.Name.Name] = info.Defs[ts.Name].Type()
		}
	}
	return out
}

func assertNolintCases(t *testing.T) {
	t.Helper()
	nolintTests := []struct {
		text string
		want bool
	}{
		{text: "//nolint:errcheck", want: true},
		{text: "// nolint:all", want: true},
		{text: "//nolint", want: true},
		{text: "/* nolint:govet */", want: true},
		{text: "/*\n * nolint:unused\n */", want: true},
		{text: "// disallow //nolint: comments outside whitelist", want: false},
		{text: "// nolinting allowed here", want: false},
	}
	for _, tc := range nolintTests {
		c := &ast.Comment{Text: tc.text}
		if got := vetutil.HasNolintComment(c); got != tc.want {
			t.Fatalf("HasNolintComment(%q) = %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestTypeContainsAndResolveCalledObject(t *testing.T) {
	fset := token.NewFileSet()
	src := `package sample
import "strings"
type Node struct { Next *Node }
func f(s string) string { return strings.TrimSpace(s) }
`
	f, err := parser.ParseFile(fset, "sample_test.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Uses:       make(map[*ast.Ident]types.Object),
		Defs:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	conf := types.Config{Importer: importer.Default()}
	if _, err := conf.Check("example.com/sample", fset, []*ast.File{f}, info); err != nil {
		t.Fatal(err)
	}
	pass := &analysis.Pass{Fset: fset, Files: []*ast.File{f}, TypesInfo: info}
	if !vetutil.IsTestFile(pass, f) {
		t.Fatal("expected IsTestFile=true for sample_test.go")
	}
	if vetutil.InspectorOf(pass) == nil {
		t.Fatal("expected non-nil InspectorOf")
	}
	assertTrimSpaceCall(t, f, info)
	assertNodeCycle(t)
}

func assertTrimSpaceCall(t *testing.T, f *ast.File, info *types.Info) {
	t.Helper()
	var found bool
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		obj := vetutil.ResolveCalledObject(info, call)
		if vetutil.IsPkgSymbol(obj, "strings", "TrimSpace") {
			found = true
		}
		return true
	})
	if !found {
		t.Fatal("ResolveCalledObject did not resolve strings.TrimSpace")
	}
}

func assertNodeCycle(t *testing.T) {
	t.Helper()
	pkg := types.NewPackage("example.com/p", "p")
	targetPkg := types.NewPackage("time", "time")
	durName := types.NewTypeName(token.NoPos, targetPkg, "Duration", nil)
	durType := types.NewNamed(durName, types.Typ[types.Int64], nil)

	nodeName := types.NewTypeName(token.NoPos, pkg, "Node", nil)
	nodeType := types.NewNamed(nodeName, nil, nil)
	nodeStruct := types.NewStruct([]*types.Var{
		types.NewField(token.NoPos, pkg, "Next", types.NewPointer(nodeType), false),
	}, nil)
	nodeType.SetUnderlying(nodeStruct)

	if vetutil.TypeContainsNamed(nodeType, "time", "Duration") {
		t.Fatal("recursive struct without time.Duration should return false")
	}
	wrapStruct := types.NewStruct([]*types.Var{
		types.NewField(token.NoPos, pkg, "Next", types.NewPointer(nodeType), false),
		types.NewField(token.NoPos, pkg, "TTL", durType, false),
	}, nil)
	if !vetutil.TypeContainsNamed(wrapStruct, "time", "Duration") {
		t.Fatal("struct containing time.Duration should return true")
	}
}

func TestHardeningRegressions(t *testing.T) {
	fset := token.NewFileSet()
	src := `package sample
type SecretBox struct{}
type Pair[A, B any] struct { Rev *Pair[B, A] }
type Holder struct { P Pair[int, string] }
type LeasePort[T any] interface { With(func(T) error) error }
type Svc struct { Lease LeasePort[*SecretBox] }
type GenericFn[T any] func(T)
type FnHolder struct { F GenericFn[*SecretBox] }
func indexCall(fns []func()) { fns[0]() }
`
	f, err := parser.ParseFile(fset, "sample.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Uses:       make(map[*ast.Ident]types.Object),
		Defs:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Instances:  make(map[*ast.Ident]types.Instance),
	}
	pkg, err := (&types.Config{}).Check("example.com/sample", fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatal(err)
	}
	assertPolyAndValueLayout(t, pkg)
	assertDirectivesAndIndexCall(t, f, info)
}

func assertPolyAndValueLayout(t *testing.T, pkg *types.Package) {
	t.Helper()
	if vetutil.TypeContainsNamed(pkg.Scope().Lookup("Holder").Type(), "example.com/sample", "SecretBox") ||
		vetutil.ContainsValueNamed(pkg.Scope().Lookup("Holder").Type(), "example.com/sample", "SecretBox") {
		t.Fatal("Holder(Pair[int,string]) must not match SecretBox")
	}
	polyPkg := types.NewPackage("example.com/poly", "poly")
	tParam := types.NewTypeParam(types.NewTypeName(token.NoPos, polyPkg, "T", nil), types.Universe.Lookup("any").Type())
	polyNamed := types.NewNamed(types.NewTypeName(token.NoPos, polyPkg, "Poly", nil), nil, nil)
	polyNamed.SetTypeParams([]*types.TypeParam{tParam})
	polySliceT, err := types.Instantiate(nil, polyNamed, []types.Type{types.NewSlice(tParam)}, false)
	if err != nil {
		t.Fatal(err)
	}
	polyNamed.SetUnderlying(types.NewStruct([]*types.Var{
		types.NewField(token.NoPos, polyPkg, "Next", types.NewPointer(polySliceT), false),
	}, nil))
	polyInt, err := types.Instantiate(nil, polyNamed, []types.Type{types.Typ[types.Int]}, false)
	if err != nil {
		t.Fatal(err)
	}
	if vetutil.TypeContainsNamed(polyInt, "example.com/sample", "SecretBox") ||
		vetutil.ContainsValueNamed(polyInt, "example.com/sample", "SecretBox") {
		t.Fatal("polymorphic recursive Poly[int] must terminate cleanly")
	}
	if vetutil.ContainsValueNamed(pkg.Scope().Lookup("Svc").Type(), "example.com/sample", "SecretBox") ||
		vetutil.ContainsValueNamed(pkg.Scope().Lookup("FnHolder").Type(), "example.com/sample", "SecretBox") {
		t.Fatal("ContainsValueType must not match generic interface/func type arg")
	}
}

func assertDirectivesAndIndexCall(t *testing.T, f *ast.File, info *types.Info) {
	t.Helper()
	extTestPkg := types.NewPackage(vetutil.RootModule+"/core/domain/secret_test", "secret_test")
	fakeObj := types.NewTypeName(token.NoPos, extTestPkg, "SecretBox", nil)
	if vetutil.ObjectPkgPath(fakeObj) != vetutil.RootModule+"/core/domain/secret_test" {
		t.Fatalf("ObjectPkgPath stripped _test suffix: %q", vetutil.ObjectPkgPath(fakeObj))
	}
	for _, txt := range []string{"//nolint//reason", "/* //nolint:errcheck */", "/** nolint */"} {
		if !vetutil.HasNolintComment(&ast.Comment{Text: txt}) {
			t.Fatalf("expected HasNolintComment=true for %q", txt)
		}
	}
	if vetutil.HasDirective(&ast.CommentGroup{List: []*ast.Comment{{Text: "// kakera:syncclosure is NOT safe"}}}, vetutil.DirectiveSyncClosure) {
		t.Fatal("prose comment with space after // must not activate //kakera:syncclosure")
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if obj := vetutil.ResolveCalledObject(info, call); obj != nil {
				t.Fatalf("expected nil called object for fns[0](), got %v", obj)
			}
		}
		return true
	})
}

func TestStructSerialTagsPureExprAndReportSortedDedup(t *testing.T) {
	fset := token.NewFileSet()
	src := `package tagtest
const k = 42
var dyn = 1
func f() int { return 2 }
type DTO struct {
	A int ` + "`json:\"a\" yaml:\"-\"`" + `
	B int ` + "`json:\"-\" yaml:\"-\"`" + `
}
var (
	p1 = 1 + k
	p2 = &DTO{A: k}
	p3 = new(DTO)
	np1 = f()
	np2 = dyn
)
`
	f, err := parser.ParseFile(fset, "tagtest.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Types: make(map[ast.Expr]types.TypeAndValue),
		Uses:  make(map[*ast.Ident]types.Object),
		Defs:  make(map[*ast.Ident]types.Object),
	}
	if _, err := (&types.Config{}).Check("example.com/tagtest", fset, []*ast.File{f}, info); err != nil {
		t.Fatal(err)
	}
	var got []analysis.Diagnostic
	pass := &analysis.Pass{
		Fset:      fset,
		Files:     []*ast.File{f},
		TypesInfo: info,
		Report:    func(d analysis.Diagnostic) { got = append(got, d) },
	}

	var dtoStruct *ast.StructType
	vetutil.ForEachTypeSpec(pass, func(_ *ast.File, _ *ast.GenDecl, ts *ast.TypeSpec) {
		if ts.Name.Name == "DTO" {
			dtoStruct = ts.Type.(*ast.StructType)
		}
	})
	flags, err := vetutil.StructSerialTags(dtoStruct)
	if err != nil || !flags.HasJSON || flags.HasYAML || !flags.Any() {
		t.Fatalf("StructSerialTags got (%+v, %v), want HasJSON=true HasYAML=false", flags, err)
	}
	if !vetutil.IsTagSkippedForFormat(reflect.StructTag(`json:"-" yaml:"-"`), true, true) ||
		vetutil.IsTagSkippedForFormat(reflect.StructTag(`json:"a" yaml:"-"`), true, true) {
		t.Fatal("IsTagSkippedForFormat mismatch")
	}

	wantPure := map[string]bool{"p1": true, "p2": true, "p3": true, "np1": false, "np2": false}
	checked := 0
	vetutil.ForEachPkgVarSpec(pass, true, func(_ *ast.GenDecl, vs *ast.ValueSpec) {
		for i, name := range vs.Names {
			if want, ok := wantPure[name.Name]; ok {
				checked++
				if got := vetutil.IsCompileTimePureExpr(info, vs.Values[i]); got != want {
					t.Fatalf("IsCompileTimePureExpr(%s) = %v, want %v", name.Name, got, want)
				}
			}
		}
	})
	if checked != len(wantPure) {
		t.Fatalf("checked %d vars, want %d", checked, len(wantPure))
	}

	vetutil.ReportSortedDedup(pass, []vetutil.Diag{
		{Pos: f.Decls[1].Pos(), End: f.Decls[1].Pos(), Msg: "second"},
		{Pos: f.Decls[0].Pos(), End: f.Decls[0].Pos(), Msg: "first"},
		{Pos: f.Decls[0].Pos(), End: f.Decls[0].Pos(), Msg: "first"},
	}, true)
	if len(got) != 2 || got[0].Message != "first" || got[1].Message != "second" {
		t.Fatalf("ReportSortedDedup got %+v", got)
	}
}
