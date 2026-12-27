package cli

import (
	"log/slog"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
)

func okRedactingTypeSwitch(val slog.Value) slog.Value {
	switch val.Any().(type) {
	case *secret.Box, secret.Box:
		return slog.StringValue(redact.Placeholder)
	default:
		return val
	}
}

func badProdCLIRevealAndLog(b secret.Box, p *secret.Box) {
	slog.Info("bad", "box", b)      // want "secretguard: passing secret\\.Box to logging sink is forbidden"
	slog.Info("bad", "ptr", p)      // want "secretguard: passing secret\\.Box to logging sink is forbidden"
	_, _ = b.Reveal()               // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
	_, _ = p.Reveal()               // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
	valRef := b.Reveal              // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
	ptrRef := p.Reveal              // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
	exprVal := secret.Box.Reveal    // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
	exprPtr := (*secret.Box).Reveal // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
	_, _, _, _ = valRef, ptrRef, exprVal, exprPtr
	_ = secret.AnnotatedCrossPkgConsumer("") // want "secretguard: calling or referencing Box\\.Reveal or //kakera:secretuse is forbidden outside allowlisted security boundary packages"
}
