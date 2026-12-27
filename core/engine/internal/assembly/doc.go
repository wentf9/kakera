package assembly

import "errors"

var (
	ErrNotInitialized = errors.New("assembly: lifecycle not initialized")
	ErrClosed         = errors.New("assembly: lifecycle closed")
	ErrNilContext     = errors.New("assembly: context must not be nil")
)
