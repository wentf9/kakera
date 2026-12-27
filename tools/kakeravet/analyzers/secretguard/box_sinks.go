package secretguard

import (
	"go/ast"
	"go/types"
	"slices"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetssa"
	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"
)

const (
	whitelistViolationMsg = "secretguard: calling or referencing Box.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
	restrictedStoreMsg    = "secretguard: storing secret.Box into event, persistence, error, or serialized containers is forbidden"
)

func checkSSASinksAndRestrictedStores(
	pass *analysis.Pass,
	s *buildssa.SSA,
	pkgInfo vetutil.PkgInfo,
	restricted map[*types.TypeName]bool,
) map[*ssa.MakeInterface]bool {
	handledMI := make(map[*ssa.MakeInterface]bool)
	if s == nil {
		return handledMI
	}
	funcs := vetssa.AllFuncs(s)
	tainted := collectSSABoxValues(s, funcs)
	var diags []vetutil.Diag
	vetssa.ForEachFuncInst(funcs, func(fn *ssa.Function, inst ssa.Instruction) {
		switch ins := inst.(type) {
		case ssa.CallInstruction:
			checkBoxCallSink(pass, s, pkgInfo, fn, ins, tainted, handledMI, &diags)
		case *ssa.Store:
			if tainted[ins.Val] && addrTargetsRestrictedType(ins.Addr, restricted) {
				vetssa.AppendDiag(pass, &diags, fn, ins, restrictedStoreMsg)
				markSingleRefMIHandled(ins.Val, ins, handledMI)
			}
		case *ssa.MapUpdate:
			if (tainted[ins.Key] || tainted[ins.Value]) && isRestrictedNamedType(ins.Map.Type(), restricted) {
				vetssa.AppendDiag(pass, &diags, fn, ins, restrictedStoreMsg)
				markSingleRefMIHandled(ins.Key, ins, handledMI)
				markSingleRefMIHandled(ins.Value, ins, handledMI)
			}
		}
	})
	vetutil.ReportSortedDedup(pass, diags, false)
	return handledMI
}

func collectSSABoxValues(s *buildssa.SSA, funcs []*ssa.Function) map[ssa.Value]bool {
	tainted := make(map[ssa.Value]bool)
	vetssa.SeedTypedValues(funcs, isNonTupleBoxType, func(v ssa.Value) bool { tainted[v] = true; return true })
	for {
		changed := false
		vetssa.ForEachFuncInst(funcs, func(_ *ssa.Function, inst ssa.Instruction) {
			if propagateBoxInst(s, inst, tainted) {
				changed = true
			}
		})
		if !changed {
			return tainted
		}
	}
}

func isNonTupleBoxType(t types.Type) bool {
	if t == nil {
		return false
	}
	if _, isTuple := types.Unalias(t).(*types.Tuple); isTuple {
		return false
	}
	return isBoxValueType(t)
}

func propagateBoxInst(s *buildssa.SSA, inst ssa.Instruction, tainted map[ssa.Value]bool) bool {
	switch ins := inst.(type) {
	case *ssa.Field:
		if tainted[ins.X] && !tainted[ins] && canHoldBox(ins.Type()) {
			tainted[ins] = true
			return true
		}
		return false
	case *ssa.FieldAddr:
		if tainted[ins.X] && !tainted[ins] && canHoldBox(ins.Type()) {
			tainted[ins] = true
			return true
		}
		return false
	case *ssa.Extract:
		if !tainted[ins] && ins.Index == 0 && tainted[ins.Tuple] && isValueCommaOkTuple(ins.Tuple) {
			tainted[ins] = true
			return true
		}
		return false
	}
	if op, ok := vetssa.UnaryFlowOperand(inst, false); ok {
		val, isVal := inst.(ssa.Value)
		if isVal && tainted[op] && !tainted[val] {
			tainted[val] = true
			return true
		}
		return false
	}
	switch ins := inst.(type) {
	case *ssa.Phi:
		if !tainted[ins] && slices.ContainsFunc(ins.Edges, func(e ssa.Value) bool { return tainted[e] }) {
			tainted[ins] = true
			return true
		}
	case *ssa.Store:
		return tainted[ins.Val] && markBoxRoots(ins.Addr, tainted)
	case *ssa.MapUpdate:
		return (tainted[ins.Key] || tainted[ins.Value]) && markBoxRoots(ins.Map, tainted)
	case *ssa.MakeClosure:
		return vetssa.PropagateClosureFreeVars(ins, tainted)
	case *ssa.Call:
		return propagateBoxIIFE(s, ins, tainted)
	}
	return false
}

func isValueCommaOkTuple(tuple ssa.Value) bool {
	switch tuple.(type) {
	case *ssa.Lookup, *ssa.TypeAssert:
		return true
	default:
		return false
	}
}

func canHoldBox(t types.Type) bool {
	if t == nil {
		return false
	}
	if isBoxValueType(t) {
		return true
	}
	return typeMayContainAnyOrTypeParam(t, map[types.Type]bool{})
}

func typeMayContainAnyOrTypeParam(t types.Type, seen map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	u := types.Unalias(t)
	if seen[u] {
		return false
	}
	seen[u] = true
	switch v := u.(type) {
	case *types.Interface, *types.TypeParam:
		return true
	case *types.Pointer:
		return typeMayContainAnyOrTypeParam(v.Elem(), seen)
	case *types.Slice:
		return typeMayContainAnyOrTypeParam(v.Elem(), seen)
	case *types.Array:
		return typeMayContainAnyOrTypeParam(v.Elem(), seen)
	case *types.Map:
		return typeMayContainAnyOrTypeParam(v.Key(), seen) || typeMayContainAnyOrTypeParam(v.Elem(), seen)
	case *types.Named:
		if _, isIface := v.Underlying().(*types.Interface); isIface {
			return true
		}
		return typeMayContainAnyOrTypeParam(v.Underlying(), seen)
	case *types.Struct:
		for i := range v.NumFields() {
			if typeMayContainAnyOrTypeParam(v.Field(i).Type(), seen) {
				return true
			}
		}
	}
	return false
}

func markBoxRoots(addr ssa.Value, tainted map[ssa.Value]bool) bool {
	changed := false
	for _, root := range vetssa.RootStorageValues(addr, true) {
		if !tainted[root] {
			tainted[root], changed = true, true
		}
	}
	return changed
}

func propagateBoxIIFE(s *buildssa.SSA, call *ssa.Call, tainted map[ssa.Value]bool) bool {
	rc := vetssa.ResolveCall(s, call)
	if rc.Closure == nil || rc.TargetFn == nil {
		return false
	}
	changed := false
	for i, arg := range rc.UserArgs {
		if i < len(rc.TargetFn.Params) && tainted[arg] && !tainted[rc.TargetFn.Params[i]] {
			tainted[rc.TargetFn.Params[i]], changed = true, true
		}
	}
	mask := funcBoxReturnMask(rc.TargetFn, tainted)
	if mask == 0 {
		return changed
	}
	if tup, isTuple := call.Type().(*types.Tuple); isTuple && tup.Len() > 1 {
		if call.Referrers() != nil {
			for _, ref := range *call.Referrers() {
				if ext, ok := ref.(*ssa.Extract); ok && ext.Index < 64 && (mask&(1<<uint(ext.Index))) != 0 && !tainted[ext] {
					tainted[ext], changed = true, true
				}
			}
		}
		return changed
	}
	if mask&1 != 0 && !tainted[call] {
		tainted[call], changed = true, true
	}
	return changed
}

func funcBoxReturnMask(fn *ssa.Function, tainted map[ssa.Value]bool) uint64 {
	var mask uint64
	vetssa.ForEachInst(fn, func(inst ssa.Instruction) {
		if ret, ok := inst.(*ssa.Return); ok {
			for i, r := range ret.Results {
				if i < 64 && tainted[r] {
					mask |= 1 << uint(i)
				}
			}
		}
	})
	return mask
}

func checkBoxCallSink(
	pass *analysis.Pass,
	s *buildssa.SSA,
	pkgInfo vetutil.PkgInfo,
	fn *ssa.Function,
	callInst ssa.CallInstruction,
	tainted map[ssa.Value]bool,
	handledMI map[*ssa.MakeInterface]bool,
	diags *[]vetutil.Diag,
) {
	rc := vetssa.ResolveCall(s, callInst)
	kind := classifyCommonSink(rc.FuncObj)
	if vetutil.IsPkgSymbol(rc.FuncObj, "fmt", "Sprint", "Sprintf", "Sprintln") {
		kind = sinkError
	}
	if kind == sinkNone {
		return
	}
	for _, arg := range rc.UserArgs {
		if !tainted[arg] {
			continue
		}
		if isAllowedSecretTestCall(pass, pkgInfo, fn, callInst, rc, arg) {
			markAllowedTestArgMI(arg, callInst, handledMI)
			continue
		}
		vetssa.AppendDiag(pass, diags, fn, callInst, "secretguard: passing secret.Box to "+kind.label()+" sink is forbidden")
		markSingleRefMIHandled(arg, callInst, handledMI)
		markVarargsMIHandled(arg, callInst, handledMI)
		return
	}
}

func markAllowedTestArgMI(arg ssa.Value, callInst ssa.CallInstruction, handledMI map[*ssa.MakeInterface]bool) {
	markSingleRefMIHandled(arg, callInst, handledMI)
	markVarargsMIHandled(arg, callInst, handledMI)
}

func markVarargsMIHandled(arg ssa.Value, callInst ssa.CallInstruction, handledMI map[*ssa.MakeInterface]bool) {
	sl, ok := arg.(*ssa.Slice)
	if !ok {
		return
	}
	alloc, ok := sl.X.(*ssa.Alloc)
	if !ok || alloc.Comment != "varargs" || !isExclusiveVarargsCall(sl, alloc, callInst) {
		return
	}
	for _, elem := range vetssa.ExtractVarargsElements(arg) {
		mi, isMI := elem.(*ssa.MakeInterface)
		if !isMI || mi.Referrers() == nil || len(*mi.Referrers()) != 1 {
			continue
		}
		if st, isSt := (*mi.Referrers())[0].(*ssa.Store); isSt && vetssa.IsVarargsSliceStore(st.Addr) {
			handledMI[mi] = true
		}
	}
}

func isExclusiveVarargsCall(sl *ssa.Slice, alloc *ssa.Alloc, callInst ssa.CallInstruction) bool {
	if sl.Referrers() == nil || len(*sl.Referrers()) != 1 || (*sl.Referrers())[0] != callInst {
		return false
	}
	if alloc.Referrers() == nil {
		return false
	}
	for _, ref := range *alloc.Referrers() {
		switch ref.(type) {
		case *ssa.IndexAddr, *ssa.DebugRef:
		case *ssa.Slice:
			if ref != sl {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func addrTargetsRestrictedType(addr ssa.Value, restricted map[*types.TypeName]bool) bool {
	if isRestrictedNamedType(addr.Type(), restricted) {
		return true
	}
	return slices.ContainsFunc(vetssa.RootStorageValues(addr, true), func(root ssa.Value) bool {
		return isRestrictedNamedType(root.Type(), restricted) || rootRefersRestrictedType(root, restricted)
	})
}

func rootRefersRestrictedType(root ssa.Value, restricted map[*types.TypeName]bool) bool {
	if root.Referrers() == nil {
		return false
	}
	for _, ref := range *root.Referrers() {
		switch r := ref.(type) {
		case *ssa.Slice:
			if isRestrictedNamedType(r.Type(), restricted) {
				return true
			}
		case *ssa.ChangeType:
			if isRestrictedNamedType(r.Type(), restricted) {
				return true
			}
		}
	}
	return false
}

func markSingleRefMIHandled(v ssa.Value, owner ssa.Instruction, handledMI map[*ssa.MakeInterface]bool) {
	if mi, ok := v.(*ssa.MakeInterface); ok && mi.Referrers() != nil && len(*mi.Referrers()) == 1 && (*mi.Referrers())[0] == owner {
		handledMI[mi] = true
	}
}

func checkSecretUseWhitelist(pass *analysis.Pass, s *buildssa.SSA, pkgInfo vetutil.PkgInfo, facts *factIndex) {
	if vetutil.AllowSecretPlaintext(pkgInfo) || facts == nil {
		return
	}
	var diags []vetutil.Diag
	selIdents := make(map[*ast.Ident]bool)
	vetutil.InspectorOf(pass).Preorder([]ast.Node{(*ast.CallExpr)(nil), (*ast.SelectorExpr)(nil), (*ast.Ident)(nil)}, func(n ast.Node) {
		checkWhitelistNode(pass, facts, n, selIdents, &diags)
	})
	if s != nil {
		vetssa.ForEachFuncInst(vetssa.AllFuncs(s), func(fn *ssa.Function, inst ssa.Instruction) {
			if callInst, ok := inst.(ssa.CallInstruction); ok {
				rc := vetssa.ResolveCall(s, callInst)
				if rc.FuncObj != nil && (facts.isSecretUseObject(rc.FuncObj) || facts.hasSecretUseCallbackParam(rc.FuncObj)) {
					vetssa.AppendDiag(pass, &diags, fn, callInst, whitelistViolationMsg)
				}
			}
		})
	}
	vetutil.ReportSortedDedup(pass, diags, true)
}

func checkWhitelistNode(pass *analysis.Pass, facts *factIndex, n ast.Node, selIdents map[*ast.Ident]bool, diags *[]vetutil.Diag) {
	switch node := n.(type) {
	case *ast.CallExpr:
		obj := vetutil.ResolveCalledObject(pass.TypesInfo, node)
		if isWhitelistRestrictedObj(facts, obj) {
			*diags = append(*diags, vetutil.Diag{Pos: node.Fun.Pos(), End: node.Fun.End(), Msg: whitelistViolationMsg})
		}
	case *ast.SelectorExpr:
		selIdents[node.Sel] = true
		obj := pass.TypesInfo.Uses[node.Sel]
		if sel := pass.TypesInfo.Selections[node]; sel != nil {
			obj = sel.Obj()
		}
		if isWhitelistRestrictedObj(facts, obj) {
			*diags = append(*diags, vetutil.Diag{Pos: node.Pos(), End: node.End(), Msg: whitelistViolationMsg})
		}
	case *ast.Ident:
		if !selIdents[node] && isWhitelistRestrictedObj(facts, pass.TypesInfo.Uses[node]) {
			*diags = append(*diags, vetutil.Diag{Pos: node.Pos(), End: node.End(), Msg: whitelistViolationMsg})
		}
	}
}

func isWhitelistRestrictedObj(facts *factIndex, obj types.Object) bool {
	return facts.isSecretUseObject(obj) || facts.hasSecretUseCallbackParam(obj)
}
