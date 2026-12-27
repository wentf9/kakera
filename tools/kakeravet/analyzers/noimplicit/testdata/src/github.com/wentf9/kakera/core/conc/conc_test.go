package conc

import "testing"

func TestNolintForbiddenInWhiteboxTest(t *testing.T) {
	//nolint:govet // want "测试文件（含特权包白盒 \\*_test.go）禁止使用行内 //nolint 注解"
	_ = t
}
