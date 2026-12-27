package vetssa_test

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetssa"
	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"
	"golang.org/x/tools/go/ssa/ssautil"
)

func TestIsRuntimeSecretDoAndStdlibSyncIter(t *testing.T) {
	rtSecretPkg := types.NewPackage("runtime/secret", "secret")
	doFn := types.NewFunc(token.NoPos, rtSecretPkg, "Do", types.NewSignatureType(nil, nil, nil, nil, nil, false))
	if !vetssa.IsRuntimeSecretDo(doFn) {
		t.Fatal("expected runtime/secret.Do to be recognized as sync closure")
	}

	otherPkg := types.NewPackage("example.com/secret", "secret")
	otherDo := types.NewFunc(token.NoPos, otherPkg, "Do", types.NewSignatureType(nil, nil, nil, nil, nil, false))
	if vetssa.IsRuntimeSecretDo(otherDo) {
		t.Fatal("unexpected match for non-stdlib secret.Do")
	}

	slicesPkg := types.NewPackage("slices", "slices")
	valFn := types.NewFunc(token.NoPos, slicesPkg, "Values", types.NewSignatureType(nil, nil, nil, nil, nil, false))
	if !vetssa.IsStdlibSyncIter(valFn) {
		t.Fatal("expected slices.Values to be recognized as stdlib sync iterator")
	}

	bytesPkg := types.NewPackage("bytes", "bytes")
	splitSeq := types.NewFunc(token.NoPos, bytesPkg, "SplitSeq", types.NewSignatureType(nil, nil, nil, nil, nil, false))
	if !vetssa.IsStdlibSyncIter(splitSeq) {
		t.Fatal("expected bytes.SplitSeq to be recognized as stdlib sync iterator")
	}
	fieldsFuncSeq := types.NewFunc(token.NoPos, bytesPkg, "FieldsFuncSeq", types.NewSignatureType(nil, nil, nil, nil, nil, false))
	if vetssa.IsStdlibSyncIter(fieldsFuncSeq) {
		t.Fatal("bytes.FieldsFuncSeq passes runes to user callback and must not be blindly whitelisted")
	}
}

func TestAuditTrackerTopLevelAndScopeTighten(t *testing.T) {
	tr := vetssa.NewAuditTracker()
	if _, _, st := tr.Enter(nil, nil, nil, nil, 0, 8); st != vetssa.EnterSkip {
		t.Fatalf("expected EnterSkip for nil fn, got %v", st)
	}
	if (vetssa.ScopeRange{Start: 10, End: 5}).Valid() {
		t.Fatal("expected inverted ScopeRange to be invalid")
	}
	k1 := vetssa.MakeAuditKey(nil, map[int]bool{0: true}, nil, nil, true)
	if k1.Fn != nil {
		t.Fatal("expected zero key for nil fn")
	}
	sSecret := vetssa.ScopeRange{Start: 10, End: 50, SecretOnly: true}
	sPlain := vetssa.ScopeRange{Start: 5, End: 60, SecretOnly: false}
	if got := vetssa.TightenScope(sSecret, sPlain); got.SecretOnly || got.Start != 10 || got.End != 50 {
		t.Fatalf("TightenScope(secret, non-secret) = %+v, want [10,50] SecretOnly=false", got)
	}
	if got := vetssa.TightenScope(sSecret, vetssa.ScopeRange{Start: 12, End: 40, SecretOnly: true}); !got.SecretOnly || got.Start != 12 || got.End != 40 {
		t.Fatalf("TightenScope(secret, secret) = %+v, want [12,40] SecretOnly=true", got)
	}
	disjoint := vetssa.TightenScope(vetssa.ScopeRange{Start: 10, End: 20, SecretOnly: true}, vetssa.ScopeRange{Start: 30, End: 40, SecretOnly: true})
	if disjoint.Valid() || disjoint.SecretOnly {
		t.Fatalf("disjoint TightenScope = %+v, want invalid absorbing bottom", disjoint)
	}
	if again := vetssa.TightenScope(disjoint, vetssa.ScopeRange{Start: 10, End: 20, SecretOnly: true}); again != disjoint {
		t.Fatalf("absorbing bottom oscillated: got %+v, want %+v", again, disjoint)
	}

	pkg := buildTestSSAPkg(t, "package sample\nfunc f(x []byte) []byte { return x }\n")
	fn := pkg.Func("f")
	kA, leaveA, stA := tr.EnterWithExtra(fn, map[int]bool{0: true}, nil, nil, "ctxA", 1, 8)
	if stA != vetssa.EnterOK || leaveA == nil {
		t.Fatalf("first EnterWithExtra(ctxA) = %v, want EnterOK", stA)
	}
	leaveA()
	if _, _, stAgain := tr.EnterWithExtra(fn, map[int]bool{0: true}, nil, nil, "ctxA", 1, 8); stAgain != vetssa.EnterSkip {
		t.Fatalf("second EnterWithExtra(ctxA) = %v, want EnterSkip", stAgain)
	}
	kB, leaveB, stB := tr.EnterWithExtra(fn, map[int]bool{0: true}, nil, nil, "ctxB", 1, 8)
	if stB != vetssa.EnterOK || leaveB == nil || kA == kB {
		t.Fatalf("EnterWithExtra(ctxB) = %v (sameKey=%v), want EnterOK with distinct key", stB, kA == kB)
	}
	leaveB()
}

func buildTestSSAPkg(t *testing.T, src string) *ssa.Package {
	t.Helper()
	pkg, _, _ := buildTestSSAPkgWithPass(t, "sample.go", src)
	return pkg
}

func buildTestSSAPkgWithPass(t *testing.T, filename, src string) (*ssa.Package, *analysis.Pass, *buildssa.SSA) {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		t.Fatalf("parse %s failed: %v", filename, err)
	}
	typesInfo := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Instances:  make(map[*ast.Ident]types.Instance),
	}
	conf := types.Config{Importer: importer.Default()}
	tp, err := conf.Check("example.com/sample", fset, []*ast.File{file}, typesInfo)
	if err != nil {
		t.Fatalf("typecheck failed: %v", err)
	}
	prog := ssa.NewProgram(fset, ssa.SanityCheckFunctions)
	var createDeps func(*types.Package)
	created := map[*types.Package]bool{}
	createDeps = func(p *types.Package) {
		for _, imp := range p.Imports() {
			if created[imp] {
				continue
			}
			created[imp] = true
			createDeps(imp)
			prog.CreatePackage(imp, nil, nil, true)
		}
	}
	createDeps(tp)
	ssaPkg := prog.CreatePackage(tp, []*ast.File{file}, typesInfo, true)
	ssaPkg.Build()
	var srcFuncs []*ssa.Function
	for _, decl := range file.Decls {
		if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name != nil {
			if obj, ok := typesInfo.Defs[fd.Name].(*types.Func); ok {
				if fn := prog.FuncValue(obj); fn != nil {
					srcFuncs = append(srcFuncs, fn)
				}
			}
		}
	}
	bssa := &buildssa.SSA{Pkg: ssaPkg, SrcFuncs: srcFuncs}
	pass := &analysis.Pass{
		Fset:      fset,
		Pkg:       tp,
		Files:     []*ast.File{file},
		TypesInfo: typesInfo,
		ResultOf:  map[*analysis.Analyzer]any{buildssa.Analyzer: bssa},
	}
	return ssaPkg, pass, bssa
}

func findInnermostIndexAddrSlice(fn *ssa.Function) ssa.Value {
	var found ssa.Value
	var walk func(*ssa.Function)
	walk = func(cur *ssa.Function) {
		for _, anon := range cur.AnonFuncs {
			walk(anon)
		}
		if found != nil {
			return
		}
		vetssa.ForEachInst(cur, func(inst ssa.Instruction) {
			if st, ok := inst.(*ssa.Store); ok {
				if ia, isIA := st.Addr.(*ssa.IndexAddr); isIA {
					found = ia.X
				}
			}
		})
	}
	walk(fn)
	return found
}

func TestWriteTargetRootsMultiLevelClosures(t *testing.T) {
	const src = `package sample

var globalSlice []string
var escapedPtr *[]string

func sink(p *[]string) { escapedPtr = p }
func run(fn func())    { fn() }

func okTwoLevel() {
	answers := make([]string, 2)
	run(func() {
		run(func() {
			answers[0] = "ok"
		})
	})
}

func okThreeLevel() {
	answers := make([]string, 2)
	run(func() {
		run(func() {
			run(func() {
				answers[0] = "ok"
			})
		})
	})
}

func badTwoLevelMutateOuter() {
	answers := make([]string, 2)
	run(func() {
		run(func() {
			answers = globalSlice
			answers[0] = "bad"
		})
	})
}

func badTwoLevelEscapeCall() {
	answers := make([]string, 2)
	run(func() {
		run(func() {
			sink(&answers)
			answers[0] = "bad"
		})
	})
}

func badTwoLevelEscapePtrStore() {
	answers := make([]string, 2)
	run(func() {
		run(func() {
			escapedPtr = &answers
			answers[0] = "bad"
		})
	})
}
`
	pkg := buildTestSSAPkg(t, src)
	for _, tc := range []struct {
		name    string
		wantOK  bool
		wantOwn bool
	}{
		{"okTwoLevel", true, true},
		{"okThreeLevel", true, true},
		{"badTwoLevelMutateOuter", true, false},
		{"badTwoLevelEscapeCall", false, false},
		{"badTwoLevelEscapePtrStore", false, false},
	} {
		fn := pkg.Func(tc.name)
		if fn == nil {
			t.Fatalf("missing func %s", tc.name)
		}
		sliceVal := findInnermostIndexAddrSlice(fn)
		if sliceVal == nil {
			t.Fatalf("%s: missing IndexAddr store", tc.name)
		}
		_, ok := vetssa.WriteTargetRoots(sliceVal, true)
		if ok != tc.wantOK {
			t.Errorf("%s: WriteTargetRoots ok=%v, want %v", tc.name, ok, tc.wantOK)
		}
		own := vetssa.AllRootsOwnedInScope(sliceVal, vetssa.ScopeRangeOfFunc(fn), nil)
		if own != tc.wantOwn {
			t.Errorf("%s: AllRootsOwnedInScope=%v, want %v", tc.name, own, tc.wantOwn)
		}
	}
}

func TestRunScopedFixpointReRunsOnInPlaceTighten(t *testing.T) {
	const src = `package sample

func target(x string) string {
	y := x
	return y
}
`
	pkg := buildTestSSAPkg(t, src)
	fn := pkg.Func("target")
	if fn == nil || len(fn.Params) != 1 {
		t.Fatal("missing target function")
	}
	param := fn.Params[0]
	scoped := map[ssa.Value]vetssa.ScopeRange{
		param: {Start: 10, End: 100, SecretOnly: true},
	}
	nestedCalls := 0
	propCalls := 0
	vetssa.RunScopedFixpoint(fn, scoped, nil, func(_ ssa.Instruction) bool {
		propCalls++
		return false
	}, func(_ ssa.Instruction) {
		nestedCalls++
		if scoped[param].SecretOnly {
			vetssa.MarkValueScope(scoped, param, vetssa.ScopeRange{Start: 10, End: 100, SecretOnly: false})
		}
	})
	if scoped[param].SecretOnly {
		t.Fatal("expected param ScopeRange.SecretOnly to be tightened to false")
	}
	if propCalls <= 1 || nestedCalls < 2 {
		t.Fatalf("expected RunScopedFixpoint to re-run after in-place tighten, got propCalls=%d nestedCalls=%d", propCalls, nestedCalls)
	}
}

func TestResolveDirectStdlibIterCallbackWithBotScope(t *testing.T) {
	const src = `package sample

import "slices"

func run(xs []string) {
	it := slices.Values(xs)
	it(func(s string) bool {
		_ = s
		return true
	})
}
`
	pkg := buildTestSSAPkg(t, src)
	fn := pkg.Func("run")
	if fn == nil {
		t.Fatal("missing run function")
	}
	var iterCall ssa.CallInstruction
	vetssa.ForEachInst(fn, func(inst ssa.Instruction) {
		if ci, ok := inst.(ssa.CallInstruction); ok && ci.Common() != nil && vetssa.IsIterSeqSignature(ci.Common().Value.Type()) {
			iterCall = ci
		}
	})
	if iterCall == nil {
		t.Fatal("missing direct iter.Seq call")
	}
	bot := vetssa.TightenScope(vetssa.ScopeRange{Start: 10, End: 20}, vetssa.ScopeRange{Start: 30, End: 40})
	if bot.Valid() {
		t.Fatalf("expected disjoint meet to produce invalid absorbing bottom, got %+v", bot)
	}
	rc := vetssa.ResolveCall(nil, iterCall)
	targets, sc, ok := vetssa.ResolveDirectStdlibIterCallback(nil, rc, map[ssa.Value]vetssa.ScopeRange{
		rc.Common.Value: bot,
	})
	if !ok || len(targets) != 1 || sc != bot {
		t.Fatalf("ResolveDirectStdlibIterCallback with Bot = (len=%d, sc=%+v, ok=%v), want (1, %+v, true)", len(targets), sc, ok, bot)
	}
}

func TestResolveCallAndCheckNoErasure(t *testing.T) {
	const src = `package sample

type SecretBox struct{ raw []byte }
type Worker interface{ Do(int) }
type impl struct{}

func (impl) Do(x int) {}
func helper(n int) int { return n + 1 }
func identity[T any](v T) T { return v }

func exercise(w Worker, fn func(int), b *SecretBox) any {
	_ = helper(1)
	var imp impl
	imp.Do(2)
	bound := imp.Do
	bound(3)
	thunk := impl.Do
	thunk(imp, 4)
	w.Do(5)
	fn(6)
	_ = identity(b)
	var erased any = b
	return erased
}
`
	ssaPkg, pass, bssa := buildTestSSAPkgWithPass(t, "sample.go", src)
	if vetssa.PackageSSA(pass) != bssa {
		t.Fatal("PackageSSA did not return expected *buildssa.SSA")
	}

	fn := ssaPkg.Func("exercise")
	if fn == nil {
		t.Fatal("missing exercise func")
	}
	seenKinds := make(map[vetssa.CallKind]bool)
	vetssa.ForEachInst(fn, func(inst ssa.Instruction) {
		if ci, ok := inst.(ssa.CallInstruction); ok {
			rc := vetssa.ResolveCall(bssa, ci)
			seenKinds[rc.Kind] = true
		}
	})
	for _, wantKind := range []vetssa.CallKind{
		vetssa.CallStaticPkg,
		vetssa.CallMethodVal,
		vetssa.CallMethodBound,
		vetssa.CallMethodThunk,
		vetssa.CallInvoke,
		vetssa.CallDynamic,
	} {
		if !seenKinds[wantKind] {
			t.Errorf("ResolveCall did not observe CallKind %v (seen=%v)", wantKind, seenKinds)
		}
	}

	diags := vetssa.CheckNoErasure(pass, bssa, vetssa.ErasureConfig{
		MatchType: func(ty types.Type) bool {
			return vetutil.ContainsValueNamed(ty, "example.com/sample", "SecretBox")
		},
		CheckInstances: true,
		Message:        "secretbox erased",
	})
	if len(diags) < 2 {
		t.Fatalf("expected at least 2 erasure diagnostics (MakeInterface + generic instance), got %d: %+v", len(diags), diags)
	}
}

func TestIsFreshLocalSlice(t *testing.T) {
	const src = `package sample

func check(in []byte, s string, flag bool) ([]byte, []byte, []byte, []byte) {
	a := make([]byte, 4)
	b := []byte(s)
	var arr [4]byte
	c := arr[:]
	var d []byte
	if flag {
		d = a
	} else {
		d = in
	}
	return a, b, c, d
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "fresh.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	conf := types.Config{Importer: importer.Default()}
	ssaPkg, _, err := ssautil.BuildPackage(&conf, fset, types.NewPackage("example.com/fresh", "sample"), []*ast.File{file}, ssa.SanityCheckFunctions)
	if err != nil {
		t.Fatal(err)
	}
	fn := ssaPkg.Func("check")
	var ret *ssa.Return
	vetssa.ForEachInst(fn, func(inst ssa.Instruction) {
		if r, ok := inst.(*ssa.Return); ok {
			ret = r
		}
	})
	if ret == nil || len(ret.Results) != 4 {
		t.Fatalf("unexpected return: %v", ret)
	}
	want := []bool{true, true, true, false}
	for i, w := range want {
		if got := vetssa.IsFreshLocalSlice(ret.Results[i]); got != w {
			t.Errorf("IsFreshLocalSlice(result[%d]) = %v, want %v", i, got, w)
		}
	}
}
