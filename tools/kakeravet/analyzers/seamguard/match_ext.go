package seamguard

import (
	"go/ast"
	"go/types"
	"slices"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
)

func checkMethodSelectorUse(sel *types.Selection, selExpr *ast.SelectorExpr, rules []SeamRule) []vetutil.Diag {
	fn, ok := sel.Obj().(*types.Func)
	if !ok || fn == nil {
		return nil
	}
	ref := resolveMethodRef(fn, sel)
	if ref.declRecv == "" && ref.siteRecv == "" {
		return nil
	}
	var diags []vetutil.Diag
	for _, r := range rules {
		if r.Kind == RuleKindSymbolUse && matchesMethodTargets(r.Targets, ref) {
			diags = append(diags, newRuleDiag(selExpr, r))
		}
	}
	return diags
}

func embeddedFieldName(expr ast.Expr) string {
	cur := ast.Unparen(expr)
	if star, ok := cur.(*ast.StarExpr); ok {
		cur = ast.Unparen(star.X)
	}
	if idx, ok := cur.(*ast.IndexExpr); ok {
		cur = ast.Unparen(idx.X)
	}
	if idxs, ok := cur.(*ast.IndexListExpr); ok {
		cur = ast.Unparen(idxs.X)
	}
	switch node := cur.(type) {
	case *ast.Ident:
		return node.Name
	case *ast.SelectorExpr:
		return node.Sel.Name
	default:
		return ""
	}
}

func checkInterfaceMethodDecl(info *types.Info, iface *ast.InterfaceType, rules []SeamRule) []vetutil.Diag {
	if iface == nil || iface.Methods == nil {
		return nil
	}
	var diags []vetutil.Diag
	for _, field := range iface.Methods.List {
		if len(field.Names) > 0 {
			for _, name := range field.Names {
				diags = append(diags, matchInterfaceMethodRules(name, name.Name, rules)...)
			}
			continue
		}
		diags = append(diags, checkEmbeddedInterfaceMethods(info, field.Type, rules)...)
	}
	return diags
}

func checkEmbeddedInterfaceMethods(info *types.Info, expr ast.Expr, rules []SeamRule) []vetutil.Diag {
	if info == nil || expr == nil {
		return nil
	}
	t := info.TypeOf(expr)
	if t == nil {
		return nil
	}
	iface, ok := types.Unalias(t).Underlying().(*types.Interface)
	if !ok {
		return nil
	}
	var diags []vetutil.Diag
	for i := range iface.NumMethods() {
		diags = append(diags, matchInterfaceMethodRules(expr, iface.Method(i).Name(), rules)...)
	}
	return diags
}

func matchInterfaceMethodRules(node ast.Node, methodName string, rules []SeamRule) []vetutil.Diag {
	var diags []vetutil.Diag
	for _, r := range rules {
		if r.Kind == RuleKindInterfaceMethod && slices.Contains(r.MethodNames, methodName) {
			diags = append(diags, newRuleDiag(node, r))
		}
	}
	return diags
}

func checkReturnStmtNode(info *types.Info, ret *ast.ReturnStmt, fnCtx funcContext, rules []SeamRule) []vetutil.Diag {
	if info == nil || ret == nil || len(ret.Results) == 0 {
		return nil
	}
	var retRules []SeamRule
	for _, r := range rules {
		if r.Kind != RuleKindReturnSymbol {
			continue
		}
		if matchesAllowedFunc(fnCtx, r.AllowFuncs) || !matchesEnclosingFunc(fnCtx.name, r.EnclosingFuncSuffixes) {
			continue
		}
		retRules = append(retRules, r)
	}
	if len(retRules) == 0 {
		return nil
	}
	var diags []vetutil.Diag
	for _, res := range ret.Results {
		diags = append(diags, inspectReturnExpr(info, res, retRules)...)
	}
	return diags
}

func inspectReturnExpr(info *types.Info, expr ast.Expr, rules []SeamRule) []vetutil.Diag {
	var diags []vetutil.Diag
	ast.Inspect(expr, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			if isErrorPredicateCall(info, node) {
				return false
			}
		case *ast.Ident:
			diags = append(diags, matchReturnIdent(info, node, rules)...)
		case *ast.SelectorExpr:
			diags = append(diags, matchReturnFieldSelector(info, node, rules)...)
		}
		return true
	})
	return diags
}

func isErrorPredicateCall(info *types.Info, call *ast.CallExpr) bool {
	fn, ok := vetutil.ResolveCalledObject(info, call).(*types.Func)
	if !ok || fn == nil || declaredRecvName(fn) != "" {
		return false
	}
	return vetutil.ObjectPkgPath(fn) == "errors" && (fn.Name() == "Is" || fn.Name() == "As")
}

func matchReturnIdent(info *types.Info, id *ast.Ident, rules []SeamRule) []vetutil.Diag {
	obj := info.Uses[id]
	if obj == nil {
		return nil
	}
	if v, ok := obj.(*types.Var); ok && v.IsField() {
		return nil
	}
	if fn, ok := obj.(*types.Func); ok && declaredRecvName(fn) != "" {
		return nil
	}
	pkgPath := vetutil.ObjectPkgPath(obj)
	var diags []vetutil.Diag
	for _, r := range rules {
		if matchesAnyTarget(r.Targets, pkgPath, ReceiverPackageLevel, obj.Name()) {
			diags = append(diags, newRuleDiag(id, r))
		}
	}
	return diags
}

func matchReturnFieldSelector(info *types.Info, selExpr *ast.SelectorExpr, rules []SeamRule) []vetutil.Diag {
	sel := info.Selections[selExpr]
	if sel == nil {
		return nil
	}
	v, ok := sel.Obj().(*types.Var)
	if !ok || !v.IsField() {
		return nil
	}
	ownerPkg, ownerType := fieldOwner(sel)
	if ownerPkg == "" {
		ownerPkg = vetutil.ObjectPkgPath(v)
	}
	var diags []vetutil.Diag
	for _, r := range rules {
		if matchesAnyTarget(r.Targets, ownerPkg, ownerType, v.Name()) {
			diags = append(diags, newRuleDiag(selExpr, r))
		}
	}
	return diags
}
