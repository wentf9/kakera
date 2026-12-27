package secretguard

import (
	"go/types"

	"github.com/wentf9/kakera/tools/kakeravet/internal/vetssa"
	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/analysis/passes/inspect"
)

const (
	secretPkgPath = vetutil.CoreModule + "/domain/secret"
	boxTypeName   = "Box"
)

func NewAnalyzer() *analysis.Analyzer {
	return &analysis.Analyzer{
		Name:      "secretguard",
		Doc:       "enforce secret.Box container/erasure/sink boundaries and //kakera:secretuse package allowlist",
		FactTypes: []analysis.Fact{(*secretUseFact)(nil)},
		Requires:  []*analysis.Analyzer{inspect.Analyzer, buildssa.Analyzer},
		Run:       run,
	}
}

func run(pass *analysis.Pass) (any, error) {
	if vetutil.IsSyntheticTestMain(pass) || pass.TypesInfo == nil {
		return nil, nil
	}
	pkgInfo := vetutil.ClassifyPass(pass)
	s := vetssa.PackageSSA(pass)
	facts := collectAndExportFacts(pass)

	restricted := checkTypeAndEmbeddingBan(pass, pkgInfo)
	handledMI := checkSSASinksAndRestrictedStores(pass, s, pkgInfo, restricted)
	checkBoxErasure(pass, s, handledMI)
	checkSecretUseWhitelist(pass, s, pkgInfo, facts)
	return nil, nil
}

func isBoxValueType(t types.Type) bool {
	return vetutil.ContainsValueNamed(t, secretPkgPath, boxTypeName)
}

func isExactBox(t types.Type) bool {
	named, ok := vetutil.UnwrapNamedType(t)
	return ok && vetutil.IsPkgSymbol(named.Obj(), secretPkgPath, boxTypeName)
}
