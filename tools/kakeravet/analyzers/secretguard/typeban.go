package secretguard

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetssa"
	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/ssa"
)

const (
	erasureViolationMsg = "secretguard: erasing secret.Box to an interface or generic type argument is forbidden"
	cliPkgSubpath       = "internal/entry/cli"
)

func checkTypeAndEmbeddingBan(pass *analysis.Pass, pkgInfo vetutil.PkgInfo) map[*types.TypeName]bool {
	restricted := make(map[*types.TypeName]bool)
	namedStructs := make(map[*ast.StructType]bool)
	vetutil.InspectorOf(pass).Preorder([]ast.Node{(*ast.GenDecl)(nil), (*ast.StructType)(nil)}, func(n ast.Node) {
		switch node := n.(type) {
		case *ast.GenDecl:
			if node.Tok == token.TYPE {
				checkTypeGenDeclBox(pass, pkgInfo, node, namedStructs, restricted)
			}
		case *ast.StructType:
			checkStructEmbeddingAndAnonTags(pass, node, namedStructs[node])
		}
	})
	return restricted
}

func checkTypeGenDeclBox(
	pass *analysis.Pass,
	pkgInfo vetutil.PkgInfo,
	gen *ast.GenDecl,
	namedStructs map[*ast.StructType]bool,
	restricted map[*types.TypeName]bool,
) {
	for _, sp := range gen.Specs {
		if ts, ok := sp.(*ast.TypeSpec); ok {
			if st, isSt := ts.Type.(*ast.StructType); isSt {
				namedStructs[st] = true
			}
			checkTypeSpecBox(pass, pkgInfo, gen, ts, restricted)
		}
	}
}

func checkStructEmbeddingAndAnonTags(pass *analysis.Pass, st *ast.StructType, isNamed bool) {
	if st == nil || st.Fields == nil {
		return
	}
	hasAnonTags := false
	if !isNamed {
		if tags, err := vetutil.StructSerialTags(st); err == nil {
			hasAnonTags = tags.Any()
		}
	}
	for _, f := range st.Fields.List {
		ft := pass.TypesInfo.TypeOf(f.Type)
		if len(f.Names) == 0 && isBoxValueType(ft) {
			pass.ReportRangef(f.Type, "secretguard: embedding secret.Box in a struct is forbidden")
			continue
		}
		if hasAnonTags && len(f.Names) > 0 && isBoxValueType(ft) {
			pass.ReportRangef(f.Type, "secretguard: secret.Box is forbidden in serialized anonymous struct fields")
		}
	}
}

func checkTypeSpecBox(
	pass *analysis.Pass,
	pkgInfo vetutil.PkgInfo,
	gen *ast.GenDecl,
	ts *ast.TypeSpec,
	restricted map[*types.TypeName]bool,
) {
	obj := pass.TypesInfo.Defs[ts.Name]
	if obj == nil {
		return
	}
	isErr := vetutil.ImplementsError(obj.Type())
	isDTO := vetutil.TypeSpecHasDirective(gen, ts, vetutil.DirectiveDTO)
	st, isStruct := ts.Type.(*ast.StructType)
	hasTags := false
	if isStruct {
		if tags, err := vetutil.StructSerialTags(st); err == nil {
			hasTags = tags.Any()
		}
	}
	if !isRestrictedContainerStruct(pkgInfo, ts.Name.Name, isErr, isDTO, hasTags) {
		return
	}
	if tn, ok := obj.(*types.TypeName); ok && tn != nil {
		restricted[tn] = true
	}
	if isStruct {
		checkRestrictedStructFields(pass, st)
		return
	}
	if isBoxValueType(obj.Type()) {
		if isErr || isDTO {
			pass.ReportRangef(ts.Type, "secretguard: secret.Box is forbidden in error implementations and //kakera:dto types")
			return
		}
		pass.ReportRangef(ts.Type, "secretguard: secret.Box is forbidden in event, persistence, error, or serialized container types")
	}
}

func checkRestrictedStructFields(pass *analysis.Pass, st *ast.StructType) {
	if st.Fields == nil {
		return
	}
	for _, f := range st.Fields.List {
		if len(f.Names) > 0 && isBoxValueType(pass.TypesInfo.TypeOf(f.Type)) {
			pass.ReportRangef(f.Type, "secretguard: secret.Box is forbidden in event, persistence, error, or serialized struct fields")
		}
	}
}

func isRestrictedContainerStruct(pkgInfo vetutil.PkgInfo, typeName string, isErr, isDTO, hasTags bool) bool {
	return isErr || isDTO || hasTags || isRestrictedContainerPkg(pkgInfo) || hasRestrictedRoleName(typeName)
}

func isRestrictedContainerPkg(pkgInfo vetutil.PkgInfo) bool {
	if pkgInfo.Class == vetutil.ClassCoreEvents {
		return true
	}
	return slices.Contains([]string{sqlitePkgPath}, pkgInfo.BasePath)
}

func hasRestrictedRoleName(name string) bool {
	if strings.HasSuffix(name, "Err") {
		return true
	}
	for _, kw := range []string{
		"Event", "Audit", "Error", "DTO", "Dto", "Record",
		"Report", "Envelope", "Payload", "Message", "Notification", "Journal", "Request", "Response",
	} {
		if strings.Contains(name, kw) {
			return true
		}
	}
	return false
}

func isRestrictedNamedType(t types.Type, localRestricted map[*types.TypeName]bool) bool {
	named, ok := vetutil.UnwrapNamedType(t)
	if !ok || named == nil {
		return false
	}
	orig := named.Origin().Obj()
	if localRestricted[orig] || vetutil.ImplementsError(named) || hasRestrictedRoleName(orig.Name()) {
		return true
	}
	pkgPath := vetutil.ObjectPkgPath(orig)
	return pkgPath != "" && isRestrictedContainerPkg(vetutil.ClassifyPackage(pkgPath))
}

func checkBoxErasure(pass *analysis.Pass, s *buildssa.SSA, handledMI map[*ssa.MakeInterface]bool) {
	diags := vetssa.CheckNoErasure(pass, s, vetssa.ErasureConfig{
		MatchType:      isBoxValueType,
		CheckInstances: true,
		AllowMakeInterface: func(fn *ssa.Function, mi *ssa.MakeInterface) bool {
			return handledMI[mi] ||
				isEncapsulatedBehavioralIfaceConversion(mi) ||
				isAllowedTestingFormatMI(pass, s, fn, mi)
		},
		Message: erasureViolationMsg,
	})
	vetutil.ReportSortedDedup(pass, diags, true)
}

func isExportedBoxType(t types.Type) bool {
	return vetutil.ContainsExportedValueType(t, func(n *types.Named) bool {
		return vetutil.IsPkgSymbol(n.Obj(), secretPkgPath, boxTypeName)
	})
}

func isEncapsulatedBehavioralIfaceConversion(mi *ssa.MakeInterface) bool {
	if mi == nil || mi.X == nil || isExportedBoxType(mi.X.Type()) {
		return false
	}
	iface, ok := types.Unalias(mi.Type()).Underlying().(*types.Interface)
	if !ok || iface.NumMethods() == 0 {
		return false
	}
	return !isFormattingOrSerializationIface(mi.Type(), iface)
}

func isFormattingOrSerializationIface(t types.Type, iface *types.Interface) bool {
	if vetutil.IsErrorInterfaceType(t) {
		return true
	}
	if named, ok := types.Unalias(t).(*types.Named); ok && named != nil {
		obj := named.Obj()
		if vetutil.IsPkgSymbol(obj, "fmt", "Stringer", "GoStringer", "Formatter") ||
			vetutil.IsPkgSymbol(obj, "encoding", "TextMarshaler", "BinaryMarshaler") ||
			vetutil.IsPkgSymbol(obj, "encoding/json", "Marshaler") ||
			vetutil.IsPkgSymbol(obj, "encoding/json/v2", "MarshalerTo") ||
			vetutil.IsPkgSymbol(obj, "log/slog", "LogValuer") {
			return true
		}
	}
	for i := range iface.NumMethods() {
		switch iface.Method(i).Name() {
		case "Error", "String", "GoString", "Format", "MarshalText", "MarshalBinary", "MarshalJSON", "MarshalJSONTo", "LogValue":
		default:
			return false
		}
	}
	return true
}

func isAllowedTestingFormatMI(pass *analysis.Pass, s *buildssa.SSA, fn *ssa.Function, mi *ssa.MakeInterface) bool {
	if mi == nil || mi.X == nil || !vetssa.IsInstInTestFile(pass, fn, mi) {
		return false
	}
	sl := exclusiveVarargsSliceOfMI(mi)
	if sl == nil || sl.Referrers() == nil || len(*sl.Referrers()) != 1 {
		return false
	}
	callInst, ok := (*sl.Referrers())[0].(ssa.CallInstruction)
	if !ok {
		return false
	}
	rc := vetssa.ResolveCall(s, callInst)
	return vetutil.IsPkgSymbol(rc.FuncObj, "testing", "Error", "Errorf", "Fatal", "Fatalf", "Log", "Logf", "Skip", "Skipf")
}

func exclusiveVarargsSliceOfMI(mi *ssa.MakeInterface) *ssa.Slice {
	if mi.Referrers() == nil || len(*mi.Referrers()) != 1 {
		return nil
	}
	st, ok := (*mi.Referrers())[0].(*ssa.Store)
	if !ok || !vetssa.IsVarargsSliceStore(st.Addr) {
		return nil
	}
	ia, ok := st.Addr.(*ssa.IndexAddr)
	if !ok {
		return nil
	}
	alloc, ok := ia.X.(*ssa.Alloc)
	if !ok || alloc.Referrers() == nil {
		return nil
	}
	var sl *ssa.Slice
	for _, ref := range *alloc.Referrers() {
		switch r := ref.(type) {
		case *ssa.IndexAddr, *ssa.DebugRef:
		case *ssa.Slice:
			if sl != nil {
				return nil
			}
			sl = r
		default:
			return nil
		}
	}
	return sl
}

func isAllowedSecretTestCall(
	pass *analysis.Pass,
	pkgInfo vetutil.PkgInfo,
	fn *ssa.Function,
	callInst ssa.CallInstruction,
	rc vetssa.ResolvedCall,
	boxArg ssa.Value,
) bool {
	return isAllowedJSONSecretTestCall(pass, pkgInfo, fn, callInst, rc, boxArg) ||
		isAllowedCLILogRedactionTestCall(pass, pkgInfo, fn, callInst, rc, boxArg)
}

func isAllowedJSONSecretTestCall(
	pass *analysis.Pass,
	pkgInfo vetutil.PkgInfo,
	fn *ssa.Function,
	callInst ssa.CallInstruction,
	rc vetssa.ResolvedCall,
	boxArg ssa.Value,
) bool {
	if pkgInfo.IsExternalTest || pkgInfo.BasePath != secretPkgPath || !vetssa.IsInstInTestFile(pass, fn, callInst) {
		return false
	}
	inIdx := -1
	switch vetutil.ObjectPkgPath(rc.FuncObj) {
	case "encoding/json":
		if rc.FuncObj.Name() == "Marshal" {
			inIdx = 0
		}
	case "encoding/json/v2":
		switch rc.FuncObj.Name() {
		case "Marshal":
			inIdx = 0
		case "MarshalWrite", "MarshalEncode":
			inIdx = 1
		}
	}
	if inIdx < 0 || len(rc.UserArgs) <= inIdx || rc.UserArgs[inIdx] != boxArg {
		return false
	}
	if mi, ok := boxArg.(*ssa.MakeInterface); ok {
		return isExactBox(mi.X.Type())
	}
	return isExactBox(boxArg.Type())
}

func isAllowedCLILogRedactionTestCall(
	pass *analysis.Pass,
	pkgInfo vetutil.PkgInfo,
	fn *ssa.Function,
	callInst ssa.CallInstruction,
	rc vetssa.ResolvedCall,
	boxArg ssa.Value,
) bool {
	if pkgInfo.Subpath != cliPkgSubpath || !vetssa.IsInstInTestFile(pass, fn, callInst) ||
		vetutil.ObjectPkgPath(rc.FuncObj) != "log/slog" {
		return false
	}
	if mi, ok := boxArg.(*ssa.MakeInterface); ok {
		return isExactBox(mi.X.Type())
	}
	elems := vetssa.ExtractVarargsElements(boxArg)
	if len(elems) == 0 {
		return false
	}
	hasBox := false
	for _, elem := range elems {
		mi, ok := elem.(*ssa.MakeInterface)
		if !ok {
			if isBoxValueType(elem.Type()) {
				return false
			}
			continue
		}
		if isExactBox(mi.X.Type()) {
			hasBox = true
		} else if isBoxValueType(mi.X.Type()) {
			return false
		}
	}
	return hasBox
}
