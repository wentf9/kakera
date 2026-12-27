package noimplicit

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
)

func checkOptionReturns(pass *analysis.Pass, pkgInfo vetutil.PkgInfo) {
	if pass.TypesInfo == nil || pkgInfo.BasePath == algebraicPkgPath || pkgInfo.IsExternalTest {
		return
	}
	for _, file := range pass.Files {
		if vetutil.IsTestFile(pass, file) {
			continue
		}
		checkFileOptionReturns(pass, file)
	}
}

func checkFileOptionReturns(pass *analysis.Pass, file *ast.File) {
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name != nil && d.Name.IsExported() && d.Type != nil {
				checkResultListForOption(pass, d.Type.Results)
			}
		case *ast.GenDecl:
			if d.Tok == token.TYPE {
				checkTypeDeclInterfacesForOption(pass, d)
			}
		}
	}
}

func checkTypeDeclInterfacesForOption(pass *analysis.Pass, gen *ast.GenDecl) {
	for _, spec := range gen.Specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok || ts.Type == nil {
			continue
		}
		iface, ok := ts.Type.(*ast.InterfaceType)
		if !ok || iface.Methods == nil {
			continue
		}
		for _, m := range iface.Methods.List {
			ft, ok := m.Type.(*ast.FuncType)
			if !ok || !slices.ContainsFunc(m.Names, (*ast.Ident).IsExported) {
				continue
			}
			checkResultListForOption(pass, ft.Results)
		}
	}
}

func checkResultListForOption(pass *analysis.Pass, results *ast.FieldList) {
	if results == nil {
		return
	}
	for _, field := range results.List {
		if isDirectAlgebraicOption(pass.TypesInfo.TypeOf(field.Type)) {
			pass.ReportRangef(field.Type, "noimplicit: 禁止导出函数或方法直接返回 algebraic.Option[T]，请改用 (T, bool) 或 (T, error)")
		}
	}
}

func isDirectAlgebraicOption(t types.Type) bool {
	if t == nil {
		return false
	}
	named, ok := types.Unalias(t).(*types.Named)
	if !ok || named == nil || named.Origin() == nil || named.Origin().Obj() == nil {
		return false
	}
	return vetutil.IsPkgSymbol(named.Origin().Obj(), algebraicPkgPath, "Option")
}
