package noimplicit_test

import (
	"strings"
	"testing"

	"github.com/wentf9/kakera/tools/kakeravet/analyzers/noimplicit"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestNoImplicitOptionReturn(t *testing.T) {
	files := map[string]string{
		"github.com/wentf9/kakera/core/domain/algebraic/option.go": strings.Join([]string{
			"package algebraic",
			"type Option[T any] struct { val T; ok bool }",
			"func Some[T any](v T) Option[T] { return Option[T]{val: v, ok: true} }",
			"func None[T any]() Option[T] { return Option[T]{} }",
			"func (o Option[T]) Or(other Option[T]) Option[T] {",
			"	if o.ok { return o }",
			"	return other",
			"}",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/domain/sample/sample.go": strings.Join([]string{
			"package sample",
			`import "github.com/wentf9/kakera/core/domain/algebraic"`,
			"type OptInt = algebraic.Option[int]",
			"type Config struct { Limit algebraic.Option[int] }",
			"type Service struct{}",
			"func BadFunc() algebraic.Option[int] { // want `noimplicit: 禁止导出函数或方法直接返回 algebraic\\.Option\\[T\\]`",
			"	return algebraic.None[int]()",
			"}",
			"func BadTuple() (algebraic.Option[string], error) { // want `noimplicit: 禁止导出函数或方法直接返回 algebraic\\.Option\\[T\\]`",
			"	return algebraic.None[string](), nil",
			"}",
			"func BadAlias() OptInt { // want `noimplicit: 禁止导出函数或方法直接返回 algebraic\\.Option\\[T\\]`",
			"	return algebraic.None[int]()",
			"}",
			"func (Service) BadMethod() algebraic.Option[int] { // want `noimplicit: 禁止导出函数或方法直接返回 algebraic\\.Option\\[T\\]`",
			"	return algebraic.None[int]()",
			"}",
			"type BadIface interface {",
			"	Lookup() algebraic.Option[int] // want `noimplicit: 禁止导出函数或方法直接返回 algebraic\\.Option\\[T\\]`",
			"	lookupPrivate() algebraic.Option[int]",
			"}",
			"func GoodStructReturn() Config { return Config{} }",
			"func GoodParam(v algebraic.Option[int]) int { _ = v; return 0 }",
			"func GoodCallbackParam(get func(Config) algebraic.Option[int]) { _ = get }",
			"func decodeInternal() (algebraic.Option[int], error) { return algebraic.None[int](), nil }",
			"func (Service) helperMethod() algebraic.Option[int] { return algebraic.None[int]() }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/domain/sample/sample_test.go": strings.Join([]string{
			"package sample",
			"import (",
			`	"testing"`,
			`	"github.com/wentf9/kakera/core/domain/algebraic"`,
			")",
			"func ExportedTestHelper() algebraic.Option[int] { return algebraic.None[int]() }",
			"func TestExempt(t *testing.T) { _ = ExportedTestHelper() }",
			"",
		}, "\n"),
		"github.com/wentf9/kakera/core/domain/sample/sample_ext_test.go": strings.Join([]string{
			"package sample_test",
			"import (",
			`	"testing"`,
			`	"github.com/wentf9/kakera/core/domain/algebraic"`,
			")",
			"func ExportedExtHelper() algebraic.Option[int] { return algebraic.None[int]() }",
			"func TestExtExempt(t *testing.T) { _ = ExportedExtHelper() }",
			"",
		}, "\n"),
	}

	dir, cleanup, err := analysistest.WriteFiles(files)
	if err != nil {
		t.Fatalf("WriteFiles failed: %v", err)
	}
	defer cleanup()

	analysistest.Run(
		t,
		dir,
		noimplicit.NewAnalyzer(),
		"github.com/wentf9/kakera/core/domain/algebraic",
		"github.com/wentf9/kakera/core/domain/sample",
	)
}
