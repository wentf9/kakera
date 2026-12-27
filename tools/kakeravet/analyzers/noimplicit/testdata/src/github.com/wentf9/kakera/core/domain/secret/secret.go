package secret

func ForbiddenNolintInSecret() {
	//nolint:gosec // want "白名单包外禁止使用行内 //nolint"
	_ = 1
}
