package api

import "github.com/wentf9/kakera/core/domain/secret"

func okAPIEqualString(box secret.Box, candidate string) bool {
	return box.EqualString(candidate)
}

func badAPIReveal(box secret.Box) (string, bool) {
	return box.Reveal() // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
}
