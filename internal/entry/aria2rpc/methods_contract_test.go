package aria2rpc

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

func TestAria2RPCMethodsAndNotifications_ASTBijection(t *testing.T) {
	defer goleak.VerifyNone(t)

	var srv Handler

	rawMethods, rpcErr := srv.handleSystemListMethods(nil)
	if rpcErr != nil {
		t.Fatalf("handleSystemListMethods: %v", rpcErr)
	}
	listedMethods, ok := rawMethods.([]string)
	if !ok {
		t.Fatalf("handleSystemListMethods returned %T, want []string", rawMethods)
	}
	slices.Sort(listedMethods)

	dispatchedMethods := scanDispatchedRPCMethods(t, "methods.go")
	if !slices.Equal(dispatchedMethods, listedMethods) {
		t.Fatalf("methods.go dispatch cases diverge from system.listMethods():\ndispatched (%d): %v\nlisted (%d):     %v",
			len(dispatchedMethods), dispatchedMethods, len(listedMethods), listedMethods)
	}
	if len(listedMethods) != 34 {
		t.Fatalf("system.listMethods() count = %d, want 34", len(listedMethods))
	}

	rawNotifs, rpcErr := srv.handleSystemListNotifications(nil)
	if rpcErr != nil {
		t.Fatalf("handleSystemListNotifications: %v", rpcErr)
	}
	listedNotifs, ok := rawNotifs.([]string)
	if !ok {
		t.Fatalf("handleSystemListNotifications returned %T, want []string", rawNotifs)
	}
	slices.Sort(listedNotifs)

	declaredNotifs := scanWSNotificationConsts(t, "ws_notify.go")
	if !slices.Equal(declaredNotifs, listedNotifs) {
		t.Fatalf("ws_notify.go notify* constants diverge from system.listNotifications():\ndeclared (%d): %v\nlisted (%d):   %v",
			len(declaredNotifs), declaredNotifs, len(listedNotifs), listedNotifs)
	}
	if len(listedNotifs) != 6 {
		t.Fatalf("system.listNotifications() count = %d, want 6", len(listedNotifs))
	}
}

func scanDispatchedRPCMethods(t *testing.T, path string) []string {
	t.Helper()
	targets := map[string]bool{
		"dispatchMethod":              true,
		"dispatchAria2TaskLifecycle":  true,
		"dispatchAria2Inspection":     true,
		"dispatchAria2OptionsAndMeta": true,
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", path, err)
	}
	seen := make(map[string]bool)
	var lits []*ast.BasicLit
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || !targets[fd.Name.Name] || fd.Body == nil {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			cc, ok := n.(*ast.CaseClause)
			if !ok {
				return true
			}
			for _, expr := range cc.List {
				if lit, ok := expr.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					lits = append(lits, lit)
				}
			}
			return true
		})
	}
	var out []string
	for _, lit := range lits {
		val, err := strconv.Unquote(lit.Value)
		if err != nil {
			t.Fatalf("unquote %s: %v", lit.Value, err)
		}
		if !seen[val] {
			seen[val] = true
			out = append(out, val)
		}
	}
	slices.Sort(out)
	return out
}

func scanWSNotificationConsts(t *testing.T, path string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("ParseFile(%s): %v", path, err)
	}
	seen := make(map[string]bool)
	var out []string
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			if vs, ok := spec.(*ast.ValueSpec); ok {
				collectNotifyConstVals(t, vs, seen, &out)
			}
		}
	}
	slices.Sort(out)
	return out
}

func collectNotifyConstVals(t *testing.T, vs *ast.ValueSpec, seen map[string]bool, out *[]string) {
	t.Helper()
	if len(vs.Names) != len(vs.Values) {
		return
	}
	for i, name := range vs.Names {
		if !strings.HasPrefix(name.Name, "notify") {
			continue
		}
		lit, ok := vs.Values[i].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			t.Fatalf("notification const %s is not a string literal", name.Name)
		}
		val, err := strconv.Unquote(lit.Value)
		if err != nil {
			t.Fatalf("unquote %s: %v", lit.Value, err)
		}
		if !seen[val] {
			seen[val] = true
			*out = append(*out, val)
		}
	}
}
