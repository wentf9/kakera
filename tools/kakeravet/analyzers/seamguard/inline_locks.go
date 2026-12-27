package seamguard

import (
	"go/ast"
	"go/types"
	"maps"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
)

type lockOp uint8

const (
	lockOpNone lockOp = iota
	lockOpAcquire
	lockOpRelease
)

type lockState struct {
	held     map[string]bool
	deferred map[string]bool
}

func newLockState() lockState {
	return lockState{
		held:     make(map[string]bool),
		deferred: make(map[string]bool),
	}
}

func cloneLockState(st lockState) lockState {
	return lockState{
		held:     maps.Clone(st.held),
		deferred: maps.Clone(st.deferred),
	}
}

func unionLockState(a, b lockState) lockState {
	out := newLockState()
	maps.Copy(out.held, a.held)
	maps.Copy(out.held, b.held)
	maps.Copy(out.deferred, a.deferred)
	maps.Copy(out.deferred, b.deferred)
	return out
}

func inspectFuncInlineLocks(info *types.Info, fn *ast.FuncDecl, fnCtx funcContext, rules []SeamRule) []vetutil.Diag {
	if info == nil || fn == nil || fn.Body == nil {
		return nil
	}
	var diags []vetutil.Diag
	for _, r := range rules {
		if r.Kind != RuleKindCall || !r.InlineLockCheck {
			continue
		}
		if matchesAllowedFunc(fnCtx, r.AllowFuncs) {
			continue
		}
		if len(r.EnclosingFuncSuffixes) > 0 && matchesEnclosingFunc(fnCtx.name, r.EnclosingFuncSuffixes) {
			continue
		}
		w := &inlineLockWalker{info: info, rule: r}
		w.walkBlock(fn.Body, newLockState())
		diags = append(diags, w.diags...)
	}
	return diags
}

type inlineLockWalker struct {
	info  *types.Info
	rule  SeamRule
	diags []vetutil.Diag
}

func (w *inlineLockWalker) walkBlock(block *ast.BlockStmt, st lockState) (lockState, bool) {
	if block == nil {
		return st, false
	}
	for _, stmt := range block.List {
		var term bool
		st, term = w.walkStmt(stmt, st)
		if term {
			return st, true
		}
	}
	return st, false
}

func (w *inlineLockWalker) walkStmt(stmt ast.Stmt, st lockState) (lockState, bool) {
	if stmt == nil {
		return st, false
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		return w.walkBlock(s, st)
	case *ast.ExprStmt:
		return w.walkExprStmt(s, st)
	case *ast.DeferStmt:
		return w.walkDeferStmt(s, st), false
	case *ast.IfStmt:
		return w.walkIfStmt(s, st)
	case *ast.SwitchStmt:
		return w.walkSwitchStmt(s, st)
	case *ast.TypeSwitchStmt:
		return w.walkTypeSwitchStmt(s, st)
	case *ast.SelectStmt:
		return w.walkSelectStmt(s, st)
	case *ast.ForStmt:
		return w.walkForStmt(s, st), false
	case *ast.RangeStmt:
		return w.walkRangeStmt(s, st), false
	case *ast.LabeledStmt:
		return w.walkStmt(s.Stmt, st)
	case *ast.ReturnStmt:
		for _, res := range s.Results {
			w.inspectExpr(res, st)
		}
		return st, true
	case *ast.BranchStmt:
		return st, true
	default:
		w.inspectStmtExprs(s, st)
		return st, false
	}
}

func (w *inlineLockWalker) walkExprStmt(s *ast.ExprStmt, st lockState) (lockState, bool) {
	call, ok := ast.Unparen(s.X).(*ast.CallExpr)
	if !ok {
		w.inspectExpr(s.X, st)
		return st, false
	}
	if op, key := w.classifyLockCall(call); op != lockOpNone {
		switch op {
		case lockOpAcquire:
			st.held[key] = true
		case lockOpRelease:
			delete(st.held, key)
			delete(st.deferred, key)
		}
		return st, false
	}
	w.inspectExpr(s.X, st)
	return st, isBuiltinPanicCall(w.info, call)
}

func (w *inlineLockWalker) walkDeferStmt(s *ast.DeferStmt, st lockState) lockState {
	if s.Call == nil {
		return st
	}
	if op, key := w.classifyLockCall(s.Call); op == lockOpRelease {
		if st.held[key] {
			st.deferred[key] = true
		}
		return st
	}
	if lit, ok := ast.Unparen(s.Call.Fun).(*ast.FuncLit); ok {
		for _, arg := range s.Call.Args {
			w.inspectExpr(arg, st)
		}
		deferredSt := lockState{
			held:     maps.Clone(st.deferred),
			deferred: make(map[string]bool),
		}
		w.walkBlock(lit.Body, deferredSt)
		return st
	}
	w.inspectExpr(s.Call, st)
	return st
}

func (w *inlineLockWalker) walkIfStmt(s *ast.IfStmt, st lockState) (lockState, bool) {
	if s.Init != nil {
		st, _ = w.walkStmt(s.Init, st)
	}
	w.inspectExpr(s.Cond, st)
	thenSt, thenTerm := w.walkBlock(s.Body, cloneLockState(st))
	if s.Else == nil {
		if thenTerm {
			return st, false
		}
		return unionLockState(st, thenSt), false
	}
	elseSt, elseTerm := w.walkStmt(s.Else, cloneLockState(st))
	switch {
	case thenTerm && elseTerm:
		return st, true
	case thenTerm:
		return elseSt, false
	case elseTerm:
		return thenSt, false
	default:
		return unionLockState(thenSt, elseSt), false
	}
}

func (w *inlineLockWalker) walkSwitchStmt(s *ast.SwitchStmt, st lockState) (lockState, bool) {
	if s.Init != nil {
		st, _ = w.walkStmt(s.Init, st)
	}
	w.inspectExpr(s.Tag, st)
	return w.walkCaseBody(s.Body, st)
}

func (w *inlineLockWalker) walkTypeSwitchStmt(s *ast.TypeSwitchStmt, st lockState) (lockState, bool) {
	if s.Init != nil {
		st, _ = w.walkStmt(s.Init, st)
	}
	if s.Assign != nil {
		st, _ = w.walkStmt(s.Assign, st)
	}
	return w.walkCaseBody(s.Body, st)
}

func (w *inlineLockWalker) walkSelectStmt(s *ast.SelectStmt, st lockState) (lockState, bool) {
	if s.Body == nil {
		return st, false
	}
	var merged lockState
	hasSurviving := false
	for _, item := range s.Body.List {
		comm, ok := item.(*ast.CommClause)
		if !ok {
			continue
		}
		branchSt := cloneLockState(st)
		if comm.Comm != nil {
			branchSt, _ = w.walkStmt(comm.Comm, branchSt)
		}
		outSt, term := w.walkStmtList(comm.Body, branchSt)
		if !term {
			merged, hasSurviving = mergeBranchState(merged, outSt, hasSurviving)
		}
	}
	if !hasSurviving {
		return st, true
	}
	return merged, false
}

func (w *inlineLockWalker) walkCaseBody(body *ast.BlockStmt, st lockState) (lockState, bool) {
	if body == nil {
		return st, false
	}
	var merged lockState
	hasSurviving := false
	hasDefault := false
	for _, item := range body.List {
		cc, ok := item.(*ast.CaseClause)
		if !ok {
			continue
		}
		if cc.List == nil {
			hasDefault = true
		}
		for _, expr := range cc.List {
			w.inspectExpr(expr, st)
		}
		outSt, term := w.walkStmtList(cc.Body, cloneLockState(st))
		if !term {
			merged, hasSurviving = mergeBranchState(merged, outSt, hasSurviving)
		}
	}
	if !hasDefault {
		merged, hasSurviving = mergeBranchState(merged, st, hasSurviving)
	}
	if !hasSurviving {
		return st, true
	}
	return merged, false
}

func (w *inlineLockWalker) walkStmtList(list []ast.Stmt, st lockState) (lockState, bool) {
	for _, stmt := range list {
		var term bool
		st, term = w.walkStmt(stmt, st)
		if term {
			return st, true
		}
	}
	return st, false
}

func mergeBranchState(cur, next lockState, hasCur bool) (lockState, bool) {
	if !hasCur {
		return next, true
	}
	return unionLockState(cur, next), true
}

func (w *inlineLockWalker) walkForStmt(s *ast.ForStmt, st lockState) lockState {
	if s.Init != nil {
		st, _ = w.walkStmt(s.Init, st)
	}
	w.inspectExpr(s.Cond, st)
	w.walkBlock(s.Body, cloneLockState(st))
	if s.Post != nil {
		w.walkStmt(s.Post, cloneLockState(st))
	}
	return st
}

func (w *inlineLockWalker) walkRangeStmt(s *ast.RangeStmt, st lockState) lockState {
	w.inspectExpr(s.X, st)
	w.inspectExpr(s.Key, st)
	w.inspectExpr(s.Value, st)
	w.walkBlock(s.Body, cloneLockState(st))
	return st
}

func (w *inlineLockWalker) inspectStmtExprs(stmt ast.Stmt, st lockState) {
	switch s := stmt.(type) {
	case *ast.AssignStmt:
		for _, lhs := range s.Lhs {
			w.inspectExpr(lhs, st)
		}
		for _, rhs := range s.Rhs {
			w.inspectExpr(rhs, st)
		}
	case *ast.GoStmt:
		w.inspectExpr(s.Call, st)
	case *ast.SendStmt:
		w.inspectExpr(s.Chan, st)
		w.inspectExpr(s.Value, st)
	case *ast.IncDecStmt:
		w.inspectExpr(s.X, st)
	case *ast.DeclStmt:
		if gen, ok := s.Decl.(*ast.GenDecl); ok {
			for _, spec := range gen.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, val := range vs.Values {
						w.inspectExpr(val, st)
					}
				}
			}
		}
	}
}

func (w *inlineLockWalker) inspectExpr(expr ast.Expr, st lockState) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			return w.inspectCallExpr(node, st)
		case *ast.FuncLit:
			w.walkBlock(node.Body, newLockState())
			return false
		default:
			return true
		}
	})
}

func (w *inlineLockWalker) inspectCallExpr(call *ast.CallExpr, st lockState) bool {
	if len(st.held) > 0 {
		w.checkForbiddenCall(call)
	}
	if lit, ok := ast.Unparen(call.Fun).(*ast.FuncLit); ok {
		for _, arg := range call.Args {
			w.inspectExpr(arg, st)
		}
		w.walkBlock(lit.Body, cloneLockState(st))
		return false
	}
	if isSyncOnceDo(w.info, call) && len(call.Args) == 1 {
		if lit, ok := ast.Unparen(call.Args[0]).(*ast.FuncLit); ok {
			w.walkBlock(lit.Body, cloneLockState(st))
			return false
		}
	}
	return true
}

func (w *inlineLockWalker) checkForbiddenCall(call *ast.CallExpr) {
	obj := vetutil.ResolveCalledObject(w.info, call)
	fn, ok := obj.(*types.Func)
	if !ok || fn == nil {
		return
	}
	sel := callMethodSelection(w.info, call, fn)
	ref := resolveMethodRef(fn, sel)
	if matchesMethodTargets(w.rule.Targets, ref) {
		w.diags = append(w.diags, newRuleDiag(call, w.rule))
	}
}

func (w *inlineLockWalker) classifyLockCall(call *ast.CallExpr) (lockOp, string) {
	if w.info == nil || call == nil || len(call.Args) != 0 {
		return lockOpNone, ""
	}
	selExpr, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return lockOpNone, ""
	}
	sel := w.info.Selections[selExpr]
	if sel == nil || sel.Kind() != types.MethodVal {
		return lockOpNone, ""
	}
	fn, ok := sel.Obj().(*types.Func)
	if !ok || fn == nil {
		return lockOpNone, ""
	}
	if vetutil.ObjectPkgPath(fn) != "sync" {
		return lockOpNone, ""
	}
	recv := declaredRecvName(fn)
	if recv != "Mutex" && recv != "RWMutex" {
		return lockOpNone, ""
	}
	if isAllowedOuterLock(w.info, selExpr.X, w.rule.AllowedOuterLockFields) {
		return lockOpNone, ""
	}
	base := lockExprKey(selExpr.X)
	if base == "" {
		return lockOpNone, ""
	}
	switch fn.Name() {
	case "Lock":
		return lockOpAcquire, base + ":W"
	case "Unlock":
		return lockOpRelease, base + ":W"
	case "RLock":
		return lockOpAcquire, base + ":R"
	case "RUnlock":
		return lockOpRelease, base + ":R"
	default:
		return lockOpNone, ""
	}
}

func isAllowedOuterLock(info *types.Info, recvExpr ast.Expr, allow []SymbolTarget) bool {
	if info == nil || len(allow) == 0 {
		return false
	}
	selExpr, ok := ast.Unparen(recvExpr).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	sel := info.Selections[selExpr]
	if sel == nil {
		return false
	}
	v, ok := sel.Obj().(*types.Var)
	if !ok || !v.IsField() {
		return false
	}
	ownerPkg, ownerType := fieldOwner(sel)
	if ownerPkg == "" {
		ownerPkg = vetutil.ObjectPkgPath(v)
	}
	return matchesAnyTarget(allow, ownerPkg, ownerType, v.Name())
}

func lockExprKey(expr ast.Expr) string {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		left := lockExprKey(e.X)
		if left == "" {
			return ""
		}
		return left + "." + e.Sel.Name
	case *ast.UnaryExpr:
		return lockExprKey(e.X)
	case *ast.StarExpr:
		return lockExprKey(e.X)
	case *ast.IndexExpr:
		left := lockExprKey(e.X)
		idx := lockExprKey(e.Index)
		if left == "" || idx == "" {
			return ""
		}
		return left + "[" + idx + "]"
	default:
		return ""
	}
}

func isSyncOnceDo(info *types.Info, call *ast.CallExpr) bool {
	fn, ok := vetutil.ResolveCalledObject(info, call).(*types.Func)
	return ok && fn != nil && vetutil.ObjectPkgPath(fn) == "sync" && declaredRecvName(fn) == "Once" && fn.Name() == "Do"
}

func isBuiltinPanicCall(info *types.Info, call *ast.CallExpr) bool {
	b, ok := vetutil.ResolveCalledObject(info, call).(*types.Builtin)
	return ok && b != nil && b.Name() == "panic"
}
