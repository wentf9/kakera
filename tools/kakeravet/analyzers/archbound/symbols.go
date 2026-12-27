package archbound

import (
	"go/types"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
)

func checkSymbolBoundaries(pass *analysis.Pass, pkgInfo vetutil.PkgInfo) {
	if pass.TypesInfo == nil || pkgInfo.IsExternalTest {
		return
	}
	if pkgInfo.Class == vetutil.ClassCoreDomain {
		checkDomainTimezoneSymbols(pass)
	}
}

func checkDomainTimezoneSymbols(pass *analysis.Pass) {
	var diags []vetutil.Diag
	for ident, obj := range pass.TypesInfo.Uses {
		if ident == nil || !ident.Pos().IsValid() || vetutil.IsPosInTestFile(pass, ident.Pos()) {
			continue
		}
		if fn, isFn := obj.(*types.Func); isFn {
			if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
				continue
			}
		}
		if vetutil.IsPkgSymbol(obj, "time", "LoadLocation", "Local") {
			diags = append(diags, vetutil.Diag{
				Pos: ident.Pos(),
				End: ident.End(),
				Msg: "archbound: core/domain/* must not depend on host timezone symbol time." + obj.Name(),
			})
		}
	}
	for selExpr, sel := range pass.TypesInfo.Selections {
		if selExpr == nil || sel == nil || sel.Obj() == nil || vetutil.IsPosInTestFile(pass, selExpr.Sel.Pos()) {
			continue
		}
		if sel.Obj().Name() == "Local" && vetutil.ContainsValueNamed(sel.Recv(), "time", "Time") {
			diags = append(diags, vetutil.Diag{
				Pos: selExpr.Sel.Pos(),
				End: selExpr.Sel.End(),
				Msg: "archbound: core/domain/* must not depend on host timezone method (time.Time).Local",
			})
		}
	}
	vetutil.ReportSortedDedup(pass, diags, false)
}
