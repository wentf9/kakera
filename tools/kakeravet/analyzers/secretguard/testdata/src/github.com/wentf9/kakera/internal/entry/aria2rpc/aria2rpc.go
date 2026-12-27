package aria2rpc

import (
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"log/slog"

	"github.com/wentf9/kakera/core/domain/redact"
	"github.com/wentf9/kakera/core/domain/secret"
	"github.com/wentf9/kakera/core/events"
	"github.com/wentf9/kakera/internal/host/storage/sqlite"
	"go.yaml.in/yaml/v3"
)

// Untagged runtime Config may hold secret.Box.
type Config struct {
	Secret    secret.Box
	TLSKeyPEM secret.Box
}

// Bad containers and embedding; by-value fields and copies are allowed.
type BadEmbedVal struct {
	secret.Box // want "secretguard: embedding secret\\.Box in a struct is forbidden"
}

type BadEmbedPtr struct {
	*secret.Box // want "secretguard: embedding secret\\.Box in a struct is forbidden"
}

type OkValueField struct {
	Box secret.Box
}

//kakera:dto
type BadDTO struct {
	Box secret.Box // want "secretguard: secret\\.Box is forbidden in event, persistence, error, or serialized struct fields"
}

type BadTagged struct {
	Box secret.Box `json:"box"` // want "secretguard: secret\\.Box is forbidden in event, persistence, error, or serialized struct fields"
}

type BadError struct {
	Box secret.Box // want "secretguard: secret\\.Box is forbidden in event, persistence, error, or serialized struct fields"
}

func (BadError) Error() string { return "err" }

type BadRequest struct {
	Box secret.Box // want "secretguard: secret\\.Box is forbidden in event, persistence, error, or serialized struct fields"
}

func okValueParam(b secret.Box) secret.Box { return b }

func stealGeneric[T any](x T) T { return x }

func okAllowlistedBoundary(box, keyBox secret.Box, certPEM []byte, cand, rawURL string, err error) (bool, tls.Certificate, error) {
	plain, ok := box.Reveal()
	matched := ok && subtle.ConstantTimeCompare([]byte(plain), []byte(cand)) == 1

	var cert tls.Certificate
	if keyPEM, hasKey := keyBox.Reveal(); hasKey {
		var pairErr error
		cert, pairErr = tls.X509KeyPair(certPEM, []byte(keyPEM))
		if pairErr != nil {
			return false, tls.Certificate{}, pairErr
		}
	}

	slog.Info("request handled", "url", redact.URL(rawURL), "err", redact.Error(err))
	return matched, cert, nil
}

//kakera:secretuse
func okDirectSecretHelper(plain, expected string) bool { // want okDirectSecretHelper:"secretuse"
	return subtle.ConstantTimeCompare([]byte(plain), []byte(expected)) == 1
}

//kakera:secretuse
type secretHandler func(plain string) error // want secretHandler:"secretuse"

func okNamedSecretFuncType(box secret.Box, expected string) error {
	var fn secretHandler = func(plain string) error {
		_ = okDirectSecretHelper(plain, expected)
		return nil
	}
	if plain, ok := box.Reveal(); ok {
		return fn(plain)
	}
	return nil
}

type revealer interface {
	Reveal() (string, bool)
}

func badBoxSinksAndErasure(box secret.Box, ptr *secret.Box) {
	slog.Any("k", box)         // want "secretguard: passing secret\\.Box to logging sink is forbidden"
	_ = fmt.Errorf("%v", box)  // want "secretguard: passing secret\\.Box to error/formatting sink is forbidden"
	_, _ = json.Marshal(box)   // want "secretguard: passing secret\\.Box to serialization sink is forbidden"
	_, _ = jsonv2.Marshal(box) // want "secretguard: passing secret\\.Box to serialization sink is forbidden"
	_, _ = yaml.Marshal(box)   // want "secretguard: passing secret\\.Box to serialization sink is forbidden"
	events.Emit(box)           // want "secretguard: passing secret\\.Box to event/persistence sink is forbidden"
	sqlite.Save(box)           // want "secretguard: passing secret\\.Box to event/persistence sink is forbidden"
	_ = stealGeneric(box)      // want "secretguard: erasing secret\\.Box to an interface or generic type argument is forbidden"
	var erased any = box
	consumeAny(erased) // want "secretguard: erasing secret\\.Box to an interface or generic type argument is forbidden"
	var revVal interface{ Reveal() (string, bool) } = box
	_, _ = revVal.Reveal() // want "secretguard: erasing secret\\.Box to an interface or generic type argument is forbidden"
	var revPtr revealer = ptr
	_, _ = revPtr.Reveal() // want "secretguard: erasing secret\\.Box to an interface or generic type argument is forbidden"
	copied := box
	_ = copied
	_ = struct {
		secret.Box // want "secretguard: embedding secret\\.Box in a struct is forbidden"
	}{box}
	_ = struct {
		*secret.Box // want "secretguard: embedding secret\\.Box in a struct is forbidden"
	}{ptr}
	_ = struct {
		B secret.Box `json:"b"` // want "secretguard: secret\\.Box is forbidden in serialized anonymous struct fields"
	}{B: box}
}

func badRestrictedMapAndStore(box secret.Box) {
	type BadEnvelope map[string]any
	env := BadEnvelope{}
	env["k"] = box // want "secretguard: storing secret\\.Box into event, persistence, error, or serialized containers is forbidden"
	var req BadRequest
	req.Box = box // want "secretguard: storing secret\\.Box into event, persistence, error, or serialized containers is forbidden"
	_, _ = env, req
}

func consumeAny(v any) { _ = v }

type doerPort interface {
	Execute() error
}

type encapAdapter struct {
	label string
	box   secret.Box
}

func (a *encapAdapter) Execute() error { return nil }
func (a *encapAdapter) String() string { return a.label }

func newEncapAdapter(box secret.Box) (*encapAdapter, error) {
	return &encapAdapter{label: "ok", box: box}, nil
}

//kakera:dto
type CleanVersionDTO struct {
	Label string `json:"label"`
}

func okEncapsulatedAdapterAndTupleErr(box secret.Box) (doerPort, CleanVersionDTO, error) {
	a, err := newEncapAdapter(box)
	if err != nil {
		return nil, CleanVersionDTO{}, fmt.Errorf("init adapter: %w", err)
	}
	dto := CleanVersionDTO{Label: a.label}
	var p doerPort = a
	return p, dto, nil
}

func badEncapAdapterErasureToAnyOrStringer(a *encapAdapter) {
	var erased any = a
	consumeAny(erased) // want "secretguard: erasing secret\\.Box to an interface or generic type argument is forbidden"
	var str fmt.Stringer = a
	_ = str.String() // want "secretguard: erasing secret\\.Box to an interface or generic type argument is forbidden"
}
