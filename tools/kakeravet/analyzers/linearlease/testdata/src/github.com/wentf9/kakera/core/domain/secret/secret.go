package secret

type SecretBox struct {
	raw   []byte
	valid bool
	wiped bool
}

//kakera:syncclosure
//kakera:borrowed
func WithBytes(raw []byte, fn func(box *SecretBox) error) error { // want WithBytes:"syncclosure,borrowed"
	cp := append([]byte(nil), raw...)
	clear(raw)
	b := &SecretBox{raw: cp, valid: true}
	defer func() {
		clear(b.raw)
		b.wiped = true
	}()
	return fn(b)
}

//kakera:syncclosure
//kakera:borrowed
//kakera:secretuse
func (b *SecretBox) Use(fn func(plain []byte) error) error { // want Use:"syncclosure,borrowed"
	if b == nil || !b.valid || b.wiped {
		return nil
	}
	return fn(b.raw)
}
