package osboundary

import (
	"github.com/wentf9/kakera/tools/kakeravet/internal/vetutil"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
)

func NewAnalyzer() *analysis.Analyzer {
	return &analysis.Analyzer{
		Name:     "osboundary",
		Doc:      "forbid raw OS filesystem, env, os/exec, and non-deterministic core time APIs outside allowlisted boundary packages",
		Requires: []*analysis.Analyzer{inspect.Analyzer},
		Run:      run,
	}
}

func run(pass *analysis.Pass) (any, error) {
	if pass == nil || pass.TypesInfo == nil || vetutil.IsSyntheticTestMain(pass) {
		return nil, nil
	}
	pkgInfo := vetutil.ClassifyPass(pass)
	if isExemptPackage(pkgInfo) {
		return nil, nil
	}
	policy := boundaryPolicy{
		allowOSFS:     vetutil.AllowOSFSPrimitives(pkgInfo),
		allowEnv:      vetutil.AllowSysExecEnv(pkgInfo),
		allowExec:     vetutil.AllowSysExecEnv(pkgInfo) || vetutil.AllowHookExec(pkgInfo),
		checkCoreTime: pkgInfo.IsCore && pkgInfo.Class != vetutil.ClassCoreSim && pkgInfo.Class != vetutil.ClassCoreTCK,
	}
	if policy.allowOSFS && policy.allowEnv && policy.allowExec && !policy.checkCoreTime {
		return nil, nil
	}
	checkBoundarySymbols(pass, policy)
	return nil, nil
}

func isExemptPackage(info vetutil.PkgInfo) bool {
	if info.IsExternalTest {
		return true
	}
	switch info.Class {
	case vetutil.ClassCoreTCK, vetutil.ClassTest, vetutil.ClassTool, vetutil.ClassScript:
		return true
	default:
		return false
	}
}
