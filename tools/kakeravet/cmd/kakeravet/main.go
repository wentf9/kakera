package main

import (
	"github.com/wentf9/kakera/tools/kakeravet/analyzers/archbound"
	"github.com/wentf9/kakera/tools/kakeravet/analyzers/codebudget"
	"github.com/wentf9/kakera/tools/kakeravet/analyzers/failclosed"
	"github.com/wentf9/kakera/tools/kakeravet/analyzers/linearlease"
	"github.com/wentf9/kakera/tools/kakeravet/analyzers/noimplicit"
	"github.com/wentf9/kakera/tools/kakeravet/analyzers/osboundary"
	"github.com/wentf9/kakera/tools/kakeravet/analyzers/seamguard"
	"github.com/wentf9/kakera/tools/kakeravet/analyzers/secretguard"
	"github.com/wentf9/kakera/tools/kakeravet/analyzers/sumexhaust"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/multichecker"
)

func analyzers() []*analysis.Analyzer {
	return []*analysis.Analyzer{
		archbound.NewAnalyzer(),
		noimplicit.NewAnalyzer(),
		osboundary.NewAnalyzer(),
		linearlease.NewAnalyzer(),
		failclosed.NewAnalyzer(),
		sumexhaust.NewAnalyzer(),
		secretguard.NewAnalyzer(),
		seamguard.NewAnalyzer(),
		codebudget.NewAnalyzer(),
	}
}

func main() {
	multichecker.Main(analyzers()...)
}
