package algebraic

// Zero exists so external callers can obtain zero values of //kakera:opaque types without forbidden struct literals.
func Zero[T any]() (z T) { return z }

func OrZero[T any](ok bool, v T) T {
	if ok {
		return v
	}
	return Zero[T]()
}
