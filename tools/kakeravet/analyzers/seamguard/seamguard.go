package seamguard

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
)

func NewAnalyzer() *analysis.Analyzer {
	return newAnalyzerWithRules(defaultRules())
}

func newAnalyzerWithRules(rules []SeamRule) *analysis.Analyzer {
	cloned := slices.Clone(rules)
	return &analysis.Analyzer{
		Name: "seamguard",
		Doc:  "enforce single canonical architectural seams by blocking bypass calls, forbidden symbols/fields, raw ANSI SGR escapes, and forbidden interface methods",
		Run: func(pass *analysis.Pass) (any, error) {
			return runWithRules(pass, cloned)
		},
	}
}

func runWithRules(pass *analysis.Pass, rules []SeamRule) (any, error) {
	if pass == nil || pass.TypesInfo == nil || vetutil.IsSyntheticTestMain(pass) {
		return nil, nil
	}
	pkgInfo := vetutil.ClassifyPass(pass)
	if !pkgInfo.IsRepo || pkgInfo.IsExternalTest || pkgInfo.Class == vetutil.ClassTool || pkgInfo.Class == vetutil.ClassScript {
		return nil, nil
	}
	active := filterApplicableRules(rules, pkgInfo.Subpath)
	if len(active) == 0 {
		return nil, nil
	}
	var diags []vetutil.Diag
	for _, file := range pass.Files {
		if vetutil.IsTestFile(pass, file) {
			continue
		}
		diags = append(diags, inspectFile(pass.TypesInfo, file, pkgInfo.BasePath, active)...)
	}
	vetutil.ReportSortedDedup(pass, diags, false)
	return nil, nil
}

func filterApplicableRules(rules []SeamRule, relPkg string) []SeamRule {
	var out []SeamRule
	for _, r := range rules {
		if !r.Active {
			continue
		}
		if len(r.CallerScope) > 0 && !matchesAnyPkgPrefix(relPkg, r.CallerScope) {
			continue
		}
		if matchesAnyPkgPrefix(relPkg, r.AllowPkgs) {
			continue
		}
		out = append(out, r)
	}
	return out
}

func matchesAnyPkgPrefix(relPkg string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if matchPkgPrefix(relPkg, prefix) {
			return true
		}
	}
	return false
}

func matchPkgPrefix(relPkg, prefix string) bool {
	p := strings.TrimSuffix(prefix, "/")
	if p == "" {
		return false
	}
	return relPkg == p || strings.HasPrefix(relPkg, p+"/")
}

type funcContext struct {
	name     string
	isMethod bool
}

func inspectFile(info *types.Info, file *ast.File, currentPkgPath string, rules []SeamRule) []vetutil.Diag {
	var diags []vetutil.Diag
	for _, decl := range file.Decls {
		var fnCtx funcContext
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name != nil {
			fnCtx = funcContext{
				name:     fn.Name.Name,
				isMethod: fn.Recv != nil && len(fn.Recv.List) > 0,
			}
			diags = append(diags, inspectFuncInlineLocks(info, fn, fnCtx, rules)...)
		}
		diags = append(diags, inspectDecl(info, decl, currentPkgPath, fnCtx, rules)...)
	}
	if sgrRules := filterRulesByKind(rules, RuleKindRawANSISGR); len(sgrRules) > 0 {
		diags = append(diags, inspectRawANSISGR(info, file, sgrRules)...)
	}
	return diags
}

func inspectDecl(info *types.Info, decl ast.Decl, currentPkgPath string, fnCtx funcContext, rules []SeamRule) []vetutil.Diag {
	var diags []vetutil.Diag
	ast.Inspect(decl, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.CallExpr:
			diags = append(diags, checkCallNode(info, node, fnCtx, rules)...)
		case *ast.Ident:
			diags = append(diags, checkIdentUseNode(info, node, rules)...)
		case *ast.SelectorExpr:
			diags = append(diags, checkFieldSelectorNode(info, node, rules)...)
		case *ast.CompositeLit:
			diags = append(diags, checkCompositeLitFields(info, node, rules)...)
		case *ast.TypeSpec:
			diags = append(diags, checkStructFieldDecl(node, currentPkgPath, rules)...)
		case *ast.InterfaceType:
			diags = append(diags, checkInterfaceMethodDecl(info, node, rules)...)
		case *ast.ReturnStmt:
			diags = append(diags, checkReturnStmtNode(info, node, fnCtx, rules)...)
		}
		return true
	})
	return diags
}

type methodRef struct {
	isMethod bool
	declPkg  string
	declRecv string
	sitePkg  string
	siteRecv string
	name     string
}

func resolveMethodRef(fn *types.Func, sel *types.Selection) methodRef {
	ref := methodRef{
		isMethod: sel != nil,
		declPkg:  vetutil.ObjectPkgPath(fn),
		declRecv: declaredRecvName(fn),
		name:     fn.Name(),
	}
	if sel != nil {
		ref.sitePkg, ref.siteRecv = unwrapNamedOwner(sel.Recv())
	}
	return ref
}

func matchesMethodTargets(targets []SymbolTarget, ref methodRef) bool {
	if (!ref.isMethod || ref.declRecv != "") && matchesAnyTarget(targets, ref.declPkg, ref.declRecv, ref.name) {
		return true
	}
	return ref.siteRecv != "" && matchesAnyTarget(targets, ref.sitePkg, ref.siteRecv, ref.name)
}

func callMethodSelection(info *types.Info, call *ast.CallExpr, fn *types.Func) *types.Selection {
	if info == nil || call == nil || fn == nil {
		return nil
	}
	expr := call.Fun
	for {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.SelectorExpr:
			sel := info.Selections[e]
			if sel == nil || (sel.Kind() != types.MethodVal && sel.Kind() != types.MethodExpr) {
				return nil
			}
			selFn, ok := sel.Obj().(*types.Func)
			if !ok || selFn == nil || selFn.Origin() != fn.Origin() {
				return nil
			}
			return sel
		default:
			return nil
		}
	}
}

func checkCallNode(info *types.Info, call *ast.CallExpr, fnCtx funcContext, rules []SeamRule) []vetutil.Diag {
	obj := vetutil.ResolveCalledObject(info, call)
	fn, ok := obj.(*types.Func)
	if !ok || fn == nil {
		return nil
	}
	sel := callMethodSelection(info, call, fn)
	ref := resolveMethodRef(fn, sel)
	argOffset := 0
	if sel != nil && sel.Kind() == types.MethodExpr {
		argOffset = 1
	}
	var diags []vetutil.Diag
	for _, r := range rules {
		if callMatchesRule(info, call, ref, argOffset, fnCtx, r) {
			diags = append(diags, newRuleDiag(call, r))
		}
	}
	return diags
}

func callMatchesRule(info *types.Info, call *ast.CallExpr, ref methodRef, argOffset int, fnCtx funcContext, r SeamRule) bool {
	if matchesAllowedFunc(fnCtx, r.AllowFuncs) {
		return false
	}
	if !matchesEnclosingFunc(fnCtx.name, r.EnclosingFuncSuffixes) {
		return false
	}
	switch r.Kind {
	case RuleKindCall:
		return matchesMethodTargets(r.Targets, ref)
	case RuleKindCallArgPrefix:
		return matchesMethodTargets(r.Targets, ref) &&
			callArgHasForbiddenPrefix(info, call, r.ArgIndex+argOffset, r.ArgPrefixes)
	case RuleKindCallArgExact:
		if matchesMethodTargets(r.Targets, ref) &&
			callArgMatchesExact(info, call, r.ArgIndex+argOffset, r.ArgExactValues) {
			return true
		}
		return len(r.KVTargets) > 0 && matchesMethodTargets(r.KVTargets, ref) &&
			callSlogKVMatchesExact(info, call, ref.name, argOffset, r.ArgExactValues)
	default:
		return false
	}
}

func matchesAllowedFunc(fnCtx funcContext, allowFuncs []string) bool {
	if len(allowFuncs) == 0 || fnCtx.name == "" || fnCtx.isMethod {
		return false
	}
	return slices.Contains(allowFuncs, fnCtx.name)
}

func matchesEnclosingFunc(funcName string, suffixes []string) bool {
	if len(suffixes) == 0 {
		return true
	}
	if funcName == "" {
		return false
	}
	for _, suf := range suffixes {
		if strings.HasSuffix(funcName, suf) {
			return true
		}
	}
	return false
}

func checkIdentUseNode(info *types.Info, id *ast.Ident, rules []SeamRule) []vetutil.Diag {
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
		if r.Kind == RuleKindSymbolUse && matchesAnyTarget(r.Targets, pkgPath, ReceiverPackageLevel, obj.Name()) {
			diags = append(diags, newRuleDiag(id, r))
		}
	}
	return diags
}

func checkFieldSelectorNode(info *types.Info, selExpr *ast.SelectorExpr, rules []SeamRule) []vetutil.Diag {
	sel := info.Selections[selExpr]
	if sel == nil {
		return nil
	}
	if _, ok := sel.Obj().(*types.Func); ok {
		return checkMethodSelectorUse(sel, selExpr, rules)
	}
	v, ok := sel.Obj().(*types.Var)
	if !ok || !v.IsField() {
		return nil
	}
	ownerPkg, ownerType := fieldOwner(sel)
	if ownerPkg == "" {
		ownerPkg = vetutil.ObjectPkgPath(v)
	}
	return matchFieldRules(selExpr, ownerPkg, ownerType, v.Name(), rules)
}

func fieldOwner(sel *types.Selection) (string, string) {
	cur := sel.Recv()
	idx := sel.Index()
	for i := 0; i < len(idx)-1; i++ {
		st := vetutil.UnwrapStructType(cur)
		if st == nil || idx[i] >= st.NumFields() {
			break
		}
		cur = st.Field(idx[i]).Type()
	}
	return unwrapNamedOwner(cur)
}

func checkCompositeLitFields(info *types.Info, lit *ast.CompositeLit, rules []SeamRule) []vetutil.Diag {
	ownerPkg, ownerType := unwrapNamedOwner(info.TypeOf(lit))
	if ownerType == "" {
		return nil
	}
	var diags []vetutil.Diag
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		keyID, ok := ast.Unparen(kv.Key).(*ast.Ident)
		if !ok {
			continue
		}
		v, ok := info.Uses[keyID].(*types.Var)
		if !ok || !v.IsField() {
			continue
		}
		diags = append(diags, matchFieldRules(kv, ownerPkg, ownerType, v.Name(), rules)...)
	}
	return diags
}

func checkStructFieldDecl(ts *ast.TypeSpec, currentPkgPath string, rules []SeamRule) []vetutil.Diag {
	st, ok := ts.Type.(*ast.StructType)
	if !ok || st.Fields == nil {
		return nil
	}
	var diags []vetutil.Diag
	for _, f := range st.Fields.List {
		if len(f.Names) == 0 {
			if embName := embeddedFieldName(f.Type); embName != "" {
				diags = append(diags, matchFieldRules(f.Type, currentPkgPath, ts.Name.Name, embName, rules)...)
			}
			continue
		}
		for _, name := range f.Names {
			diags = append(diags, matchFieldRules(name, currentPkgPath, ts.Name.Name, name.Name, rules)...)
		}
	}
	return diags
}

func matchFieldRules(node ast.Node, ownerPkg, ownerType, fieldName string, rules []SeamRule) []vetutil.Diag {
	var diags []vetutil.Diag
	for _, r := range rules {
		if r.Kind != RuleKindSymbolUse {
			continue
		}
		if matchesAnyTarget(r.Targets, ownerPkg, ownerType, fieldName) {
			diags = append(diags, newRuleDiag(node, r))
		}
	}
	return diags
}

func declaredRecvName(fn *types.Func) string {
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig == nil || sig.Recv() == nil {
		return ""
	}
	_, name := unwrapNamedOwner(sig.Recv().Type())
	return name
}

func unwrapNamedOwner(t types.Type) (pkgPath, typeName string) {
	named, ok := vetutil.UnwrapNamedType(t)
	if !ok || named.Origin() == nil || named.Origin().Obj() == nil {
		return "", ""
	}
	obj := named.Origin().Obj()
	return vetutil.ObjectPkgPath(obj), obj.Name()
}

func matchesAnyTarget(targets []SymbolTarget, pkgPath, recvName, symName string) bool {
	for _, t := range targets {
		if t.PkgPath != pkgPath {
			continue
		}
		if t.Receiver != ReceiverAny && t.Receiver != recvName {
			continue
		}
		if slices.Contains(t.Names, SymbolAny) || slices.Contains(t.Names, symName) {
			return true
		}
	}
	return false
}

func callArgHasForbiddenPrefix(info *types.Info, call *ast.CallExpr, argIdx int, prefixes []string) bool {
	if argIdx < 0 || argIdx >= len(call.Args) || len(prefixes) == 0 {
		return false
	}
	bin, ok := ast.Unparen(call.Args[argIdx]).(*ast.BinaryExpr)
	if !ok || bin.Op != token.ADD {
		return false
	}
	leftText, ok := leftmostConstString(info, bin)
	if !ok {
		return false
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(leftText, prefix) {
			return true
		}
	}
	return false
}

func leftmostConstString(info *types.Info, bin *ast.BinaryExpr) (string, bool) {
	cur := ast.Unparen(bin.X)
	for {
		sub, ok := cur.(*ast.BinaryExpr)
		if !ok || sub.Op != token.ADD {
			break
		}
		cur = ast.Unparen(sub.X)
	}
	return constStringValue(info, cur)
}

func callArgMatchesExact(info *types.Info, call *ast.CallExpr, argIdx int, exactValues []string) bool {
	if argIdx < 0 || argIdx >= len(call.Args) || len(exactValues) == 0 {
		return false
	}
	val, ok := constStringValue(info, call.Args[argIdx])
	if !ok {
		return false
	}
	for _, want := range exactValues {
		if strings.EqualFold(val, want) {
			return true
		}
	}
	return false
}

func slogKVStartIndex(fnName string) (int, bool) {
	switch fnName {
	case "With":
		return 0, true
	case "Debug", "Info", "Warn", "Error":
		return 1, true
	case "DebugContext", "InfoContext", "WarnContext", "ErrorContext":
		return 2, true
	case "Log":
		return 3, true
	default:
		return 0, false
	}
}

func isSlogAttrExpr(info *types.Info, expr ast.Expr) bool {
	if info == nil || expr == nil {
		return false
	}
	t := info.TypeOf(ast.Unparen(expr))
	if t == nil {
		return false
	}
	pkgPath, name := unwrapNamedOwner(t)
	return pkgPath == "log/slog" && name == "Attr"
}

func callSlogKVMatchesExact(info *types.Info, call *ast.CallExpr, fnName string, argOffset int, exactValues []string) bool {
	start, ok := slogKVStartIndex(fnName)
	if !ok || len(exactValues) == 0 {
		return false
	}
	limit := len(call.Args)
	if call.Ellipsis.IsValid() && limit > 0 {
		limit--
	}
	for i := start + argOffset; i < limit; {
		if isSlogAttrExpr(info, call.Args[i]) {
			i++
			continue
		}
		if i+1 >= limit {
			break
		}
		if val, ok := constStringValue(info, call.Args[i]); ok {
			for _, want := range exactValues {
				if strings.EqualFold(val, want) {
					return true
				}
			}
		}
		i += 2
	}
	return false
}

func constStringValue(info *types.Info, expr ast.Expr) (string, bool) {
	if info == nil || expr == nil {
		return "", false
	}
	tv, ok := info.Types[ast.Unparen(expr)]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}

func filterRulesByKind(rules []SeamRule, kind RuleKind) []SeamRule {
	var out []SeamRule
	for _, r := range rules {
		if r.Kind == kind {
			out = append(out, r)
		}
	}
	return out
}

func inspectRawANSISGR(info *types.Info, file *ast.File, rules []SeamRule) []vetutil.Diag {
	var diags []vetutil.Diag
	ast.Inspect(file, func(n ast.Node) bool {
		return visitRawANSISGRNode(info, n, rules, &diags)
	})
	return diags
}

func visitRawANSISGRNode(info *types.Info, n ast.Node, rules []SeamRule, diags *[]vetutil.Diag) bool {
	switch node := n.(type) {
	case *ast.ImportSpec:
		return false
	case *ast.ValueSpec:
		*diags = append(*diags, checkConstValueSpecSGR(info, node, rules)...)
	case *ast.BinaryExpr:
		return checkConstBinarySGR(info, node, rules, diags)
	case *ast.CallExpr:
		if hasConstANSISGR(info, node) {
			*diags = appendRuleDiags(*diags, node, rules)
			return false
		}
	case *ast.SelectorExpr:
		if hasConstANSISGR(info, node) {
			*diags = appendRuleDiags(*diags, node, rules)
			return false
		}
	case *ast.BasicLit:
		if node.Kind == token.STRING && hasConstANSISGR(info, node) {
			*diags = appendRuleDiags(*diags, node, rules)
		}
		return false
	}
	return true
}

func checkConstValueSpecSGR(info *types.Info, spec *ast.ValueSpec, rules []SeamRule) []vetutil.Diag {
	var diags []vetutil.Diag
	for _, valExpr := range spec.Values {
		unwrapped := ast.Unparen(valExpr)
		if _, ok := unwrapped.(*ast.Ident); ok && hasConstANSISGR(info, unwrapped) {
			diags = appendRuleDiags(diags, unwrapped, rules)
		}
	}
	return diags
}

func checkConstBinarySGR(info *types.Info, bin *ast.BinaryExpr, rules []SeamRule, diags *[]vetutil.Diag) bool {
	val, ok := constStringValue(info, bin)
	if !ok {
		return true
	}
	if containsANSISGR(val) {
		*diags = appendRuleDiags(*diags, bin, rules)
	}
	return false
}

func hasConstANSISGR(info *types.Info, expr ast.Expr) bool {
	val, ok := constStringValue(info, expr)
	return ok && containsANSISGR(val)
}

func appendRuleDiags(diags []vetutil.Diag, node ast.Node, rules []SeamRule) []vetutil.Diag {
	for _, r := range rules {
		diags = append(diags, newRuleDiag(node, r))
	}
	return diags
}

func containsANSISGR(s string) bool {
	for i := 0; i+2 < len(s); i++ {
		if s[i] != 0x1b || s[i+1] != '[' {
			continue
		}
		j := skipSGRParams(s, i+2)
		if j < len(s) && s[j] == 'm' {
			return true
		}
		i = j - 1
	}
	return false
}

func skipSGRParams(s string, start int) int {
	j := start
	for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == ';' || s[j] == ':') {
		j++
	}
	return j
}

func newRuleDiag(node ast.Node, rule SeamRule) vetutil.Diag {
	return vetutil.Diag{
		Pos: node.Pos(),
		End: node.End(),
		Msg: fmt.Sprintf("seamguard[%s]: %s (canonical seam: %s)", rule.ID, rule.Diagnostic, rule.CanonicalAPI),
	}
}
