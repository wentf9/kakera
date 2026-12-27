package linearlease_test

import (
	"testing"

	"github.com/wentf9/kakera/tools/kakeravet/analyzers/linearlease"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestLinearLease(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(
		t,
		testdata,
		linearlease.NewAnalyzer(),
		"github.com/wentf9/kakera/core/conc",
		"github.com/wentf9/kakera/core/conc_test",
		"github.com/wentf9/kakera/core/domain/secret",
		"example.com/leasedef",
		"example.com/leaseuse",
	)
}
