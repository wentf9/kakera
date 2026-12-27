package linearlease

import (
	"go/ast"
	"go/types"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetssa"
	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ssa"
)

type borrowedFuncFact struct {
	SyncClosure      bool
	CallbackBorrowed map[int][]int
	DirectBorrowed   []int
}

func (*borrowedFuncFact) AFact() {}

func (f *borrowedFuncFact) String() string {
	if f == nil {
		return ""
	}
	hasBorrowed := len(f.CallbackBorrowed) > 0 || len(f.DirectBorrowed) > 0
	switch {
	case f.SyncClosure && hasBorrowed:
		return "syncclosure,borrowed"
	case f.SyncClosure:
		return "syncclosure"
	case hasBorrowed:
		return "borrowed"
	default:
		return ""
	}
}

func NewAnalyzer() *analysis.Analyzer {
	return &analysis.Analyzer{
		Name:      "linearlease",
		Doc:       "检查白名单外裸 go / sync.WaitGroup.Go 语句及 //kakera:borrowed / //kakera:syncclosure 闭包形参零逃逸（SSA 级显式契约）",
		FactTypes: []analysis.Fact{(*borrowedFuncFact)(nil)},
		Requires:  []*analysis.Analyzer{inspect.Analyzer, buildssa.Analyzer},
		Run:       run,
	}
}

func run(pass *analysis.Pass) (any, error) {
	if vetutil.IsSyntheticTestMain(pass) || pass.TypesInfo == nil {
		return nil, nil
	}
	pkgInfo := vetutil.ClassifyPass(pass)
	ssaInfo := vetssa.PackageSSA(pass)
	if !vetutil.AllowBareGo(pkgInfo) {
		checkBareGoAndWaitGroupGo(pass, ssaInfo)
	}
	facts := collectAndExportFacts(pass)
	analyzePackageLeases(pass, ssaInfo, facts)
	return nil, nil
}

func checkBareGoAndWaitGroupGo(pass *analysis.Pass, s *buildssa.SSA) {
	vetutil.InspectorOf(pass).Preorder([]ast.Node{(*ast.GoStmt)(nil), (*ast.SelectorExpr)(nil)}, func(n ast.Node) {
		switch node := n.(type) {
		case *ast.GoStmt:
			pass.ReportRangef(node, "linearlease: 白名单包 core/conc 之外禁止使用裸 go 语句，请使用 core/conc.Nursery")
		case *ast.SelectorExpr:
			if isWaitGroupGoSelector(pass.TypesInfo, node) {
				pass.ReportRangef(node, "linearlease: 白名单包 core/conc 之外禁止使用 sync.WaitGroup.Go，请使用 core/conc.Nursery")
			}
		}
	})
	checkWaitGroupGoBoxingSSA(pass, s)
}

func isWaitGroupGoSelector(info *types.Info, sel *ast.SelectorExpr) bool {
	if info == nil || sel == nil || sel.Sel == nil || sel.Sel.Name != "Go" {
		return false
	}
	if s := info.Selections[sel]; s != nil {
		return isSyncWaitGroupGoMethod(s.Obj())
	}
	return isSyncWaitGroupGoMethod(info.Uses[sel.Sel])
}

func isSyncWaitGroupGoMethod(obj types.Object) bool {
	fn, ok := obj.(*types.Func)
	if !ok || fn == nil || fn.Name() != "Go" {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	named, ok := vetutil.UnwrapNamedType(sig.Recv().Type())
	return ok && vetutil.IsPkgSymbol(named.Obj(), "sync", "WaitGroup")
}

func checkWaitGroupGoBoxingSSA(pass *analysis.Pass, s *buildssa.SSA) {
	var diags []vetutil.Diag
	if s != nil {
		vetssa.ForEachFuncInst(vetssa.AllFuncs(s), func(fn *ssa.Function, inst ssa.Instruction) {
			mi, ok := inst.(*ssa.MakeInterface)
			if !ok || mi.X == nil {
				return
			}
			if typeHasWaitGroupGoMethod(mi.X.Type()) && ifaceExposesGoMethod(mi.Type()) {
				vetssa.AppendDiag(pass, &diags, fn, mi, "linearlease: 白名单包 core/conc 之外禁止将 sync.WaitGroup 擦除为含 Go 方法的接口以绕过 core/conc.Nursery")
			}
		})
	}
	checkWaitGroupGoGenericInstances(pass, &diags)
	vetutil.ReportSortedDedup(pass, diags, true)
}

func checkWaitGroupGoGenericInstances(pass *analysis.Pass, diags *[]vetutil.Diag) {
	if pass == nil || pass.TypesInfo == nil {
		return
	}
	for ident, inst := range pass.TypesInfo.Instances {
		tparams := genericTypeParamsOf(pass.TypesInfo.Uses[ident])
		if ident == nil || !ident.Pos().IsValid() || inst.TypeArgs == nil || tparams == nil {
			continue
		}
		n := min(tparams.Len(), inst.TypeArgs.Len())
		for i := range n {
			if ifaceExposesGoMethod(tparams.At(i).Constraint()) && typeHasWaitGroupGoMethod(inst.TypeArgs.At(i)) {
				*diags = append(*diags, vetutil.Diag{
					Pos: ident.Pos(),
					End: ident.End(),
					Msg: "linearlease: 白名单包 core/conc 之外禁止以 sync.WaitGroup 实例化含 Go 方法约束的泛型以绕过 core/conc.Nursery",
				})
				break
			}
		}
	}
}

func genericTypeParamsOf(obj types.Object) *types.TypeParamList {
	switch o := obj.(type) {
	case *types.Func:
		if sig, ok := o.Type().(*types.Signature); ok {
			return sig.TypeParams()
		}
	case *types.TypeName:
		if alias, ok := o.Type().(*types.Alias); ok {
			if tp := alias.TypeParams(); tp != nil && tp.Len() > 0 {
				return tp
			}
		}
		if named, ok := types.Unalias(o.Type()).(*types.Named); ok {
			return named.TypeParams()
		}
	}
	return nil
}

func typeHasWaitGroupGoMethod(t types.Type) bool {
	if t == nil {
		return false
	}
	sel := types.NewMethodSet(t).Lookup(nil, "Go")
	return sel != nil && isSyncWaitGroupGoMethod(sel.Obj())
}

func ifaceExposesGoMethod(t types.Type) bool {
	if t == nil {
		return false
	}
	iface, ok := types.Unalias(t).Underlying().(*types.Interface)
	if !ok {
		return false
	}
	for i := range iface.NumMethods() {
		if iface.Method(i).Name() == "Go" {
			return true
		}
	}
	return false
}
