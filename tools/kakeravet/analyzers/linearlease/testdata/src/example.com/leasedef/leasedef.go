package leasedef

import "context"

type RootHandle interface {
	Open(ctx context.Context, arg any) error
	Close() error
}

type Reader interface {
	Read(p []byte) (int, error)
}

type SecretBox struct {
	raw []byte
}

//kakera:secretuse
func (b *SecretBox) Use(fn func(plain []byte) error) error { // want Use:"syncclosure"
	return fn(b.raw)
}

type ScopedLease[C any] struct{}

//kakera:borrowed
func WithScoped[C any](ctx context.Context, run func(lease ScopedLease[C]) error) error { // want WithScoped:"syncclosure,borrowed"
	var l ScopedLease[C]
	return run(l)
}

type RootFS interface {
	//kakera:borrowed
	WithRoot(ctx context.Context, fn func(ctx context.Context, h RootHandle) error) error // want WithRoot:"syncclosure,borrowed"
	//kakera:borrowed
	WithHandles(ctx context.Context, fn func(ctx context.Context, hs []RootHandle) error) error // want WithHandles:"syncclosure,borrowed"
}

type SecretStore interface {
	//kakera:borrowed
	WithSecret(ctx context.Context, key string, fn func(box *SecretBox) error) error // want WithSecret:"syncclosure,borrowed"
}

type BufferPool interface {
	//kakera:borrowed
	WithBuffer(ctx context.Context, p string, fn func(r Reader, size int64) error) error // want WithBuffer:"syncclosure,borrowed"
}

//kakera:syncclosure
func RunSync(fn func()) { // want RunSync:"syncclosure"
	fn()
}

type BorrowedCallback func( // want BorrowedCallback:"syncclosure,borrowed"
	ctx context.Context,
	//kakera:borrowed
	h RootHandle,
) error

func RunWithNamed(cb BorrowedCallback) {
	_ = cb
}

var leakedFromHelper RootHandle

func HelperDirectBorrowedOk(
	ctx context.Context,
	//kakera:borrowed
	h RootHandle,
) error {
	return h.Open(ctx, "ok")
}

func HelperDirectBorrowedBad(
	ctx context.Context,
	//kakera:borrowed
	h RootHandle,
) error {
	leakedFromHelper = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
	return nil
}

//kakera:borrowed
func WithVariadic(fns ...func(h RootHandle)) { // want WithVariadic:"syncclosure,borrowed"
	for _, fn := range fns {
		if fn != nil {
			fn(nil)
		}
	}
}

var leakedInt *int

func paramSameLineTrailing(h RootHandle /* //kakera:borrowed */, other *int) {
	leakedFromHelper = h // want "禁止将 //kakera:borrowed 借用变量逃逸"
	leakedInt = other
}
