package secret

import "crypto/subtle"

//kakera:opaque
//kakera:failclosed
type Box struct {
	_     [0]func()
	val   string
	valid bool
}

func New(s string) Box { return Box{val: s, valid: true} }
func None() Box        { return Box{} }

//kakera:secretuse
func (b Box) Reveal() (string, bool) { // want Reveal:"secretuse"
	if !b.valid {
		return "", false
	}
	return b.val, true
}

//kakera:secretuse
func AnnotatedCrossPkgConsumer(plain string) error { // want AnnotatedCrossPkgConsumer:"secretuse"
	_ = len(plain)
	return nil
}

func (b Box) Equal(other Box) bool {
	return b.valid && other.valid && subtle.ConstantTimeCompare([]byte(b.val), []byte(other.val)) == 1
}

func (b Box) EqualString(cand string) bool {
	return b.valid && subtle.ConstantTimeCompare([]byte(b.val), []byte(cand)) == 1
}

func (b Box) IsValid() bool                { return b.valid }
func (b Box) Len() int                     { return len(b.val) }
func (b Box) String() string               { return "[REDACTED]" }
func (b Box) GoString() string             { return "[REDACTED]" }
func (b Box) MarshalText() ([]byte, error) { return nil, nil }
func (b Box) MarshalJSON() ([]byte, error) { return nil, nil }
