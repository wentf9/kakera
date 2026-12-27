package termstyle

import "strings"

const (
	envNoColor       = "NO_COLOR"
	envCLIColor      = "CLICOLOR"
	envCLIColorForce = "CLICOLOR_FORCE"
	envTerm          = "TERM"
)

type Policy struct {
	Mode      ColorMode
	IsTTY     bool
	LookupEnv func(string) (string, bool)
}

func (p Policy) ResolveEnabled() bool {
	return ResolveColorEnabled(p.Mode, p.IsTTY, p.LookupEnv)
}

func (p Policy) Styler() Styler {
	return NewStylerFromPolicy(p)
}

func ResolveColorEnabled(mode ColorMode, isTTY bool, lookupEnv func(string) (string, bool)) bool {
	switch mode {
	case ColorModeNever:
		return false
	case ColorModeAlways:
		return true
	case ColorModeAuto:
		return resolveAutoColor(isTTY, lookupEnv)
	case ColorModeInvalid:
		return false
	default:
		return false
	}
}

func resolveAutoColor(isTTY bool, lookupEnv func(string) (string, bool)) bool {
	if lookupEnv == nil {
		return isTTY
	}
	if v, ok := lookupEnv(envNoColor); ok && v != "" {
		return false
	}
	if term, ok := lookupEnv(envTerm); ok && strings.EqualFold(strings.TrimSpace(term), "dumb") {
		return false
	}
	if force, ok := lookupEnv(envCLIColorForce); ok && isForceActive(force) {
		return true
	}
	if cliColor, ok := lookupEnv(envCLIColor); ok && strings.TrimSpace(cliColor) == "0" {
		return false
	}
	return isTTY
}

func isForceActive(raw string) bool {
	v := strings.TrimSpace(raw)
	return v != "" && v != "0"
}
