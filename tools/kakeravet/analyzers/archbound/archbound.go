package archbound

import (
	"strconv"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
)

func NewAnalyzer() *analysis.Analyzer {
	return &analysis.Analyzer{
		Name: "archbound",
		Doc:  "enforce Kakera 3-module hexagonal dependency matrix, pure domain stdlib allowlist, third-party scoping, zero-CGO rule, and Fail-Closed registration",
		Run:  run,
	}
}

func run(pass *analysis.Pass) (any, error) {
	if pass == nil || vetutil.IsSyntheticTestMain(pass) {
		return nil, nil
	}
	pkgInfo := vetutil.ClassifyPass(pass)
	if !pkgInfo.IsRepo {
		return nil, nil
	}
	if pkgInfo.Class == vetutil.ClassUnknown {
		if len(pass.Files) > 0 {
			pass.ReportRangef(
				pass.Files[0].Name,
				"archbound: unregistered repository package %q; register its layer in tools/kakeravet/internal/vetutil/pkgclass.go",
				pkgInfo.BasePath,
			)
		}
		return nil, nil
	}
	checkFileImports(pass, pkgInfo)
	checkSymbolBoundaries(pass, pkgInfo)
	return nil, nil
}

func checkFileImports(pass *analysis.Pass, pkgInfo vetutil.PkgInfo) {
	for _, file := range pass.Files {
		isTest := pkgInfo.IsExternalTest || vetutil.IsTestFile(pass, file)
		for _, impSpec := range file.Imports {
			impPath, err := strconv.Unquote(impSpec.Path.Value)
			if err != nil {
				continue
			}
			if reason, ok := checkImportAllowed(pkgInfo, isTest, impPath); !ok {
				pass.ReportRangef(impSpec, "archbound: %s", reason)
			}
		}
	}
}
