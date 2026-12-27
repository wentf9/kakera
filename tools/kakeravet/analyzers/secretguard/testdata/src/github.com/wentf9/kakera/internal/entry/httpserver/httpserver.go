package httpserver

import (
	"crypto/tls"
	jsonv2 "encoding/json/v2"
	"fmt"
	"log/slog"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
)

// Untagged runtime Config may hold secret.Box for TLS private key PEM.
type Config struct {
	TLSKeyPEM secret.Box
}

type BadEmbed struct {
	secret.Box // want "secretguard: embedding secret\\.Box in a struct is forbidden"
}

type BadTagged struct {
	Box secret.Box `json:"box"` // want "secretguard: secret\\.Box is forbidden in event, persistence, error, or serialized struct fields"
}

func stealGeneric[T any](x T) T { return x }

func okTLSKeyReveal(certPEM []byte, keyBox secret.Box, err error) (tls.Certificate, error) {
	if keyPEM, ok := keyBox.Reveal(); ok {
		cert, pairErr := tls.X509KeyPair(certPEM, []byte(keyPEM))
		if pairErr != nil {
			return tls.Certificate{}, pairErr
		}
		slog.Info("tls loaded", "err", redact.Error(err))
		return cert, nil
	}
	return tls.Certificate{}, nil
}

func badSinksAndErasure(box secret.Box) {
	slog.Any("k", box)         // want "secretguard: passing secret\\.Box to logging sink is forbidden"
	_ = fmt.Errorf("%v", box)  // want "secretguard: passing secret\\.Box to error/formatting sink is forbidden"
	_, _ = jsonv2.Marshal(box) // want "secretguard: passing secret\\.Box to serialization sink is forbidden"
	_ = stealGeneric(box)      // want "secretguard: erasing secret\\.Box to an interface or generic type argument is forbidden"
}
