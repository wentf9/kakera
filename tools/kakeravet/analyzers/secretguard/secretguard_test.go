package secretguard

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestSecretGuard(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(
		t,
		testdata,
		NewAnalyzer(),
		"github.com/wentf9/kakera/core/domain/secret",
		"github.com/wentf9/kakera/core/domain/secret_test",
		"github.com/wentf9/kakera/core/events",
		"github.com/wentf9/kakera/core/internal/sim",
		"github.com/wentf9/kakera/internal/entry/api",
		"github.com/wentf9/kakera/internal/entry/aria2rpc",
		"github.com/wentf9/kakera/internal/entry/cli",
		"github.com/wentf9/kakera/internal/entry/httpserver",
		"github.com/wentf9/kakera/internal/host/config",
		"github.com/wentf9/kakera/internal/host/automation",
		"github.com/wentf9/kakera/internal/host/automation_test",
		"github.com/wentf9/kakera/internal/host/engine/http",
		"github.com/wentf9/kakera/internal/host/storage/sqlite",
	)
}

func TestCheckTypeSpecBoxDoesNotSkipOnMalformedTag(t *testing.T) {
	fset := token.NewFileSet()
	secretPkg := types.NewPackage(secretPkgPath, "secret")
	boxObj := types.NewTypeName(token.NoPos, secretPkg, boxTypeName, nil)
	types.NewNamed(boxObj, types.NewStruct(nil, nil), nil)
	secretPkg.Scope().Insert(boxObj)
	secretPkg.MarkComplete()

	src := `package sample
import "github.com/wentf9/kakera/core/domain/secret"

//kakera:dto
type ExplicitSecretDTO struct {
	Broken string
	Box    secret.Box
}

type TaggedSecretHolder struct {
	Broken string
	Box    secret.Box ` + "`json:\"box\"`" + `
}
`
	f, err := parser.ParseFile(fset, "sample.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Types: make(map[ast.Expr]types.TypeAndValue),
		Uses:  make(map[*ast.Ident]types.Object),
		Defs:  make(map[*ast.Ident]types.Object),
	}
	conf := types.Config{Importer: singlePkgImporter{pkg: secretPkg}}
	pkg, err := conf.Check("example.com/sample", fset, []*ast.File{f}, info)
	if err != nil {
		t.Fatal(err)
	}
	injectMalformedFirstTag(f)

	var msgs []string
	pass := &analysis.Pass{
		Fset:      fset,
		Files:     []*ast.File{f},
		Pkg:       pkg,
		TypesInfo: info,
		Report: func(d analysis.Diagnostic) {
			msgs = append(msgs, d.Message)
		},
	}
	checkTypeAndEmbeddingBan(pass, vetutil.ClassifyPackage(pkg.Path()))
	if len(msgs) != 2 {
		t.Fatalf("expected 2 Box diagnostics despite malformed tags, got %d: %v", len(msgs), msgs)
	}
	for _, m := range msgs {
		if !strings.Contains(m, "secret.Box is forbidden") {
			t.Fatalf("unexpected diagnostic: %s", m)
		}
	}
}

func injectMalformedFirstTag(f *ast.File) {
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts := spec.(*ast.TypeSpec)
			st := ts.Type.(*ast.StructType)
			st.Fields.List[0].Tag = &ast.BasicLit{
				ValuePos: st.Fields.List[0].End(),
				Kind:     token.STRING,
				Value:    `"unclosed`,
			}
		}
	}
}

type singlePkgImporter struct {
	pkg *types.Package
}

func (i singlePkgImporter) Import(path string) (*types.Package, error) {
	if path == i.pkg.Path() {
		return i.pkg, nil
	}
	return nil, errors.New("unexpected import: " + path)
}
