package failclosed

import (
	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
)

type opaqueTypeFact struct{}

func (*opaqueTypeFact) AFact() {}

func (*opaqueTypeFact) String() string { return "opaque" }

func NewAnalyzer() *analysis.Analyzer {
	return &analysis.Analyzer{
		Name:      "failclosed",
		Doc:       "检查局部 error 吞噬转 bool、包外 //kakera:opaque 构造及 //kakera:failclosed 零值与枚举 switch 穷尽/极性不变量",
		Requires:  []*analysis.Analyzer{inspect.Analyzer},
		FactTypes: []analysis.Fact{(*opaqueTypeFact)(nil), (*failClosedEnumFact)(nil)},
		Run:       run,
	}
}

func run(pass *analysis.Pass) (any, error) {
	if vetutil.IsSyntheticTestMain(pass) {
		return nil, nil
	}
	if pass.TypesInfo == nil {
		return nil, nil
	}
	exportOpaqueFacts(pass)
	checkErrorSwallowing(pass)
	checkExternalOpaqueConstructions(pass)
	localEnums := checkFailClosedTypes(pass)
	checkFailClosedEnumSwitches(pass, localEnums)
	return nil, nil
}
