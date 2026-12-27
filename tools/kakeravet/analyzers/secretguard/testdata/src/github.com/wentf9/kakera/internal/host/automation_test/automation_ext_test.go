package automation_test

import (
	"testing"

	"github.com/wentf9/kakera/core/domain/secret"
)

func TestAutomationExternalCannotReveal(t *testing.T) {
	b := secret.New("pt-cookie")
	_ = b.IsValid()
	_ = b.String()
	_, _ = b.Reveal() // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
}
