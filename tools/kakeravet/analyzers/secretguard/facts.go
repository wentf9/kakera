package secretguard

import (
	"go/ast"
	"go/types"
	"slices"
	"strings"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
)

const (
	eventsPkgPath = vetutil.CoreModule + "/events"
	sqlitePkgPath = vetutil.RootModule + "/internal/host/storage/sqlite"
)

type secretUseFact struct{}

func (*secretUseFact) AFact()         {}
func (*secretUseFact) String() string { return "secretuse" }

type factIndex struct {
	pass      *analysis.Pass
	funcFacts map[*types.Func]bool
	typeFacts map[*types.TypeName]bool
}

func collectAndExportFacts(pass *analysis.Pass) *factIndex {
	idx := &factIndex{
		pass:      pass,
		funcFacts: make(map[*types.Func]bool),
		typeFacts: make(map[*types.TypeName]bool),
	}
	for _, file := range pass.Files {
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name != nil && fn.Type != nil {
				if vetutil.FuncDeclHasDirective(fn, vetutil.DirectiveSecretUse) {
					recordFuncDeclFact(pass, fn.Name, idx)
				}
			}
		}
	}
	vetutil.ForEachTypeSpec(pass, func(_ *ast.File, gen *ast.GenDecl, ts *ast.TypeSpec) {
		collectTypeSpecFact(pass, gen, ts, idx)
	})
	return idx
}

func collectTypeSpecFact(pass *analysis.Pass, gen *ast.GenDecl, ts *ast.TypeSpec, idx *factIndex) {
	if iface, ok := ast.Unparen(ts.Type).(*ast.InterfaceType); ok {
		collectInterfaceFacts(pass, iface, idx)
		return
	}
	tn, ok := pass.TypesInfo.Defs[ts.Name].(*types.TypeName)
	if !ok || tn == nil {
		return
	}
	if _, isSig := types.Unalias(tn.Type()).Underlying().(*types.Signature); !isSig {
		return
	}
	if vetutil.TypeSpecHasDirective(gen, ts, vetutil.DirectiveSecretUse) {
		idx.typeFacts[tn] = true
		pass.ExportObjectFact(tn, &secretUseFact{})
	}
}

func collectInterfaceFacts(pass *analysis.Pass, iface *ast.InterfaceType, idx *factIndex) {
	if iface.Methods == nil {
		return
	}
	for _, m := range iface.Methods.List {
		if len(m.Names) > 0 && vetutil.FieldHasDirective(m, vetutil.DirectiveSecretUse) {
			recordFuncDeclFact(pass, m.Names[0], idx)
		}
	}
}

func recordFuncDeclFact(pass *analysis.Pass, ident *ast.Ident, idx *factIndex) {
	fnObj, ok := pass.TypesInfo.Defs[ident].(*types.Func)
	if !ok || fnObj == nil {
		return
	}
	orig := fnObj.Origin()
	idx.funcFacts[orig] = true
	pass.ExportObjectFact(orig, &secretUseFact{})
}

func (idx *factIndex) hasFuncFact(fn *types.Func) bool {
	if idx == nil || fn == nil {
		return false
	}
	orig := fn.Origin()
	if idx.funcFacts[orig] {
		return true
	}
	return idx.pass != nil && idx.pass.ImportObjectFact(orig, new(secretUseFact))
}

func (idx *factIndex) hasTypeFact(tn *types.TypeName) bool {
	if idx == nil || tn == nil {
		return false
	}
	if idx.typeFacts[tn] {
		return true
	}
	return idx.pass != nil && idx.pass.ImportObjectFact(tn, new(secretUseFact))
}

func (idx *factIndex) isSecretUseObject(obj types.Object) bool {
	if isBoxRevealMethod(obj) {
		return true
	}
	fn, ok := obj.(*types.Func)
	return ok && fn != nil && idx.hasFuncFact(fn)
}

func (idx *factIndex) hasSecretUseCallbackParam(obj types.Object) bool {
	fn, ok := obj.(*types.Func)
	if !ok || fn == nil {
		return false
	}
	sig, ok := fn.Type().Underlying().(*types.Signature)
	if !ok || sig.Params() == nil {
		return false
	}
	for i := range sig.Params().Len() {
		if idx.isSecretUseNamedFuncType(vetutil.ParamTypeAt(sig.Params(), sig.Variadic(), i)) {
			return true
		}
	}
	return false
}

func (idx *factIndex) isSecretUseNamedFuncType(t types.Type) bool {
	if idx == nil || t == nil {
		return false
	}
	if al, ok := t.(*types.Alias); ok && al != nil && al.Origin() != nil {
		if idx.hasTypeFact(al.Origin().Obj()) {
			return true
		}
	}
	if named, ok := types.Unalias(t).(*types.Named); ok && named != nil && named.Origin() != nil {
		return idx.hasTypeFact(named.Origin().Obj())
	}
	return false
}

func recvNamedType(fn *types.Func) (*types.Named, bool) {
	if fn == nil {
		return nil, false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return nil, false
	}
	return vetutil.UnwrapNamedType(sig.Recv().Type())
}

func isBoxRevealMethod(obj types.Object) bool {
	fn, ok := obj.(*types.Func)
	if !ok || fn == nil || fn.Name() != "Reveal" {
		return false
	}
	named, ok := recvNamedType(fn)
	return ok && vetutil.IsPkgSymbol(named.Obj(), secretPkgPath, boxTypeName)
}

//kakera:failclosed
type sinkKind uint8

const (
	sinkNone sinkKind = iota
	sinkLog
	sinkError
	sinkSerialize
	sinkEventPersist
)

func (k sinkKind) label() string {
	switch k {
	case sinkLog:
		return "logging"
	case sinkError:
		return "error/formatting"
	case sinkSerialize:
		return "serialization"
	case sinkEventPersist:
		return "event/persistence"
	default:
		return ""
	}
}

func classifyCommonSink(obj types.Object) sinkKind {
	pkgPath := vetutil.ObjectPkgPath(obj)
	if pkgPath == "" {
		return sinkNone
	}
	if kind := classifyLogOrErrorSink(pkgPath, obj.Name()); kind != sinkNone {
		return kind
	}
	if kind := classifySerializeSink(pkgPath, obj.Name()); kind != sinkNone {
		return kind
	}
	return classifyEventPersistSink(pkgPath)
}

func classifyLogOrErrorSink(pkgPath, name string) sinkKind {
	switch pkgPath {
	case "log/slog":
		return sinkLog
	case "log":
		if hasAnyPrefix(name, "Print", "Fatal", "Panic", "Output") {
			return sinkLog
		}
	case "errors":
		if name == "New" {
			return sinkError
		}
	case "fmt":
		if name == "Errorf" || hasAnyPrefix(name, "Print", "Fprint", "Sprint", "Append") {
			return sinkError
		}
	}
	return sinkNone
}

func classifySerializeSink(pkgPath, name string) sinkKind {
	switch pkgPath {
	case "encoding/json", "encoding/xml", "encoding/gob", "encoding/csv":
		if isMarshalOrEncodeSymbol(name) {
			return sinkSerialize
		}
	case "encoding/json/v2":
		if slices.Contains([]string{"Marshal", "MarshalWrite", "MarshalEncode"}, name) {
			return sinkSerialize
		}
	case "encoding/json/jsontext":
		if name == "WriteValue" || name == "WriteToken" {
			return sinkSerialize
		}
	}
	if isYAMLPackage(pkgPath) && isMarshalOrEncodeSymbol(name) {
		return sinkSerialize
	}
	return sinkNone
}

func classifyEventPersistSink(pkgPath string) sinkKind {
	if pkgPath == eventsPkgPath || strings.HasPrefix(pkgPath, eventsPkgPath+"/") ||
		pkgPath == sqlitePkgPath || strings.HasPrefix(pkgPath, sqlitePkgPath+"/") {
		return sinkEventPersist
	}
	return sinkNone
}

func isMarshalOrEncodeSymbol(name string) bool {
	return slices.Contains([]string{"Marshal", "MarshalIndent", "Encode", "Write", "WriteAll"}, name)
}

func isYAMLPackage(pkgPath string) bool {
	return pkgPath == "yaml" || strings.HasSuffix(pkgPath, "/yaml") ||
		strings.HasSuffix(pkgPath, "/yaml.v2") || strings.HasSuffix(pkgPath, "/yaml.v3") ||
		strings.HasSuffix(pkgPath, "/yaml/v3") || strings.HasSuffix(pkgPath, "/yaml/v4") ||
		strings.HasSuffix(pkgPath, "/go-yaml")
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(s, p) })
}
