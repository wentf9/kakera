package sumuse

import (
	"errors"

	"example.com/sumalias"
	"example.com/sumdef"
)

func useValid(a sumdef.AuthMethod) int {
	switch a.(type) {
	case sumdef.AuthToken, *sumdef.AuthToken, *sumdef.AuthHeader:
		return 1
	default:
		return 0
	}
}

func useMissingCrossPkg(a sumdef.AuthMethod) int {
	switch a.(type) { // want "sumexhaust: 对封闭接口 sumdef.AuthMethod 的 type switch 缺少变体: \\*sumdef.AuthHeader"
	case sumdef.AuthToken, *sumdef.AuthToken:
		return 1
	default:
		return 0
	}
}

func useEmbeddedSealed(x interface{ sumdef.AuthMethod }) int {
	switch x.(type) { // want "sumexhaust: 对封闭接口 interface\\{sumdef.AuthMethod\\} 的 type switch 缺少变体: \\*sumdef.AuthHeader"
	case sumdef.AuthToken, *sumdef.AuthToken:
		return 1
	}
	return 0
}

func useFailClosedDirectiveMissingDefault(s sumdef.TaskAction) error {
	switch s.(type) { // want "sumexhaust: 安全决策封闭类型 sumdef.TaskAction 的 type switch 必须包含 fail-closed default 分支"
	case *sumdef.ActionStart, *sumdef.ActionPause:
		return nil
	}
	return errors.New("unreachable")
}

func useFailClosedDirectiveEmptyDefault(s sumdef.TaskAction) error {
	switch s.(type) {
	case *sumdef.ActionStart, *sumdef.ActionPause:
		return nil
	default: // want "sumexhaust: 安全决策 default 分支禁止为空，必须显式返回拒绝/错误或 panic"
	}
	return nil
}

func useFailClosedDirectiveValid(s sumdef.TaskAction) error {
	switch s.(type) {
	case *sumdef.ActionStart, *sumdef.ActionPause:
		return nil
	default:
		return errors.New("unknown action")
	}
}

func useRichTagBypassBlocked(r sumdef.RichSealed) string {
	switch r.(type) { // want "sumexhaust: 对封闭接口 sumdef.RichSealed 的 type switch 缺少变体: sumdef.RichA, \\*sumdef.RichA, sumdef.RichB, \\*sumdef.RichB"
	case interface{ Tag() string }:
		return "bypass"
	default:
		return "none"
	}
}

type tagOnlyIface interface {
	Tag() string
}

func useNamedSuperIfaceBypassBlocked(r sumdef.RichSealed) string {
	switch r.(type) { // want "sumexhaust: 对封闭接口 sumdef.RichSealed 的 type switch 缺少变体: sumdef.RichA, \\*sumdef.RichA, sumdef.RichB, \\*sumdef.RichB"
	case tagOnlyIface:
		return "bypass"
	default:
		return "none"
	}
}

func useMultiArityMissingCrossPkg(g sumdef.GenMultiBox[int]) int {
	switch g.(type) { // want "sumexhaust: 对封闭接口 sumdef.GenMultiBox\\[int\\] 的 type switch 缺少变体: \\*sumdef.MultiParam\\[A, B any\\], sumdef.MultiVal\\[A, B any\\], \\*sumdef.MultiVal\\[A, B any\\]"
	case *sumdef.SingleParam[int]:
		return 1
	default:
		return 0
	}
}

func useAliasFailClosedMissingDefault(s sumalias.ActionAlias) error {
	switch s.(type) { // want "sumexhaust: 安全决策封闭类型 sumdef.TaskAction 的 type switch 必须包含 fail-closed default 分支"
	case *sumdef.ActionStart, *sumdef.ActionPause:
		return nil
	}
	return errors.New("unreachable")
}
