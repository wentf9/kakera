package sumusealias

import "example.com/sumalias"

func checkTransitiveAliasMissingDefault(s sumalias.ActionAlias) int {
	switch s.(type) { // want "sumexhaust: 对封闭接口 sumdef.TaskAction 的 type switch 缺少变体: \\*sumdef.ActionPause, \\*sumdef.ActionStart" "sumexhaust: 安全决策封闭类型 sumdef.TaskAction 的 type switch 必须包含 fail-closed default 分支"
	}
	return 0
}
