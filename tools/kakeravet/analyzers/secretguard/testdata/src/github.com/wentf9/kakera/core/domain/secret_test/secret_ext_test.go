package secret_test

import (
	"testing"

	"github.com/wentf9/kakera/core/domain/secret"
)

func TestExternalNonAllowlisted(t *testing.T) {
	b := secret.New("ok")
	p := &b
	_ = b.IsValid()
	_ = b.String()
	_, _ = b.Reveal()        // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
	_, _ = p.Reveal()        // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
	_ = b.Reveal             // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
	_ = p.Reveal             // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
	_ = secret.Box.Reveal    // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
	_ = (*secret.Box).Reveal // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"

	var zeroBox secret.Box
	_ = zeroBox.IsValid()
	_ = zeroBox.String()
}
