package sim

import "github.com/wentf9/kakera/core/domain/secret"

func badSimReveal(box secret.Box) (string, bool) {
	return box.Reveal() // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
}
