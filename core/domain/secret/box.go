package secret

import "crypto/subtle"

const redactedSecretPlaceholder = "[REDACTED]"

//kakera:opaque
//kakera:failclosed
type Box struct {
	_     [0]func() // Non-comparable to block non-constant-time ==/!= and map keys; kept first because a trailing zero-size field adds padding (32B vs 24B).
	val   string
	valid bool
}

func New(s string) Box {
	return Box{
		val:   s,
		valid: true,
	}
}

func None() Box {
	return Box{}
}

func (b Box) IsValid() bool {
	return b.valid
}

func (b Box) Len() int {
	if !b.valid {
		return 0
	}
	return len(b.val)
}

func (b Box) Equal(other Box) bool {
	return b.valid && other.valid && subtle.ConstantTimeCompare([]byte(b.val), []byte(other.val)) == 1
}

func (b Box) EqualString(candidate string) bool {
	return b.valid && subtle.ConstantTimeCompare([]byte(b.val), []byte(candidate)) == 1
}

//kakera:secretuse
func (b Box) Reveal() (string, bool) {
	if !b.valid {
		return "", false
	}
	return b.val, true
}

func (b Box) String() string {
	return redactedSecretPlaceholder
}

func (b Box) GoString() string {
	return redactedSecretPlaceholder
}

func (b Box) MarshalText() ([]byte, error) {
	return nil, ErrSecretMarshalForbidden
}

func (b Box) MarshalJSON() ([]byte, error) {
	return nil, ErrSecretMarshalForbidden
}

func (b *Box) UnmarshalText([]byte) error {
	return ErrSecretMarshalForbidden
}

func (b *Box) UnmarshalJSON([]byte) error {
	return ErrSecretMarshalForbidden
}
