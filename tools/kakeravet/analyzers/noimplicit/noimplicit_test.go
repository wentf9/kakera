package noimplicit_test

import (
	"testing"

	"github.com/wentf9/kakera/tools/kakeravet/analyzers/noimplicit"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestNoImplicit(t *testing.T) {
	testdata := analysistest.TestData()
	analysistest.Run(
		t,
		testdata,
		noimplicit.NewAnalyzer(),
		"github.com/wentf9/kakera/core/domain/algebraic",
		"github.com/wentf9/kakera/core/domain/secret",
		"github.com/wentf9/kakera/core/conc",
		"github.com/wentf9/kakera/core/osfs",
		"github.com/wentf9/kakera/core/events",
		"github.com/wentf9/kakera/internal/host/sys",
		"github.com/wentf9/kakera/internal/host/config",
		"github.com/wentf9/kakera/internal/host/storage/sqlite",
		"github.com/wentf9/kakera/internal/host/storage/sqlite/subpkg",
		"github.com/wentf9/kakera/internal/entry/aria2rpc",
		"github.com/wentf9/kakera/internal/entry/webui",
		"github.com/wentf9/kakera/internal/entry/webui/subpkg",
		"github.com/wentf9/kakera/cmd/kakera",
		"github.com/wentf9/kakera/cmd/kakera/subpkg",
		"example.com/sentinelpkg",
		"example.com/crosspkg",
		"example.com/violations",
	)
}
