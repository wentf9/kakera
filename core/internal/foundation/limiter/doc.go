package limiter

import (
	"context"
	"errors"
	"time"
)

type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

var ErrNilClock = errors.New("limiter: clock must not be nil")

var ErrNilContext = errors.New("limiter: context must not be nil")

var ErrInvalidLimit = errors.New("limiter: limit must not be negative")

var ErrInvalidBurst = errors.New("limiter: burst must not be negative")

var ErrInvalidAmount = errors.New("limiter: requested bytes must not be negative")

var ErrBucketNotInitialized = errors.New("limiter: bucket is not initialized")

var ErrChainNotInitialized = errors.New("limiter: chain is not initialized")

var ErrNilBucket = errors.New("limiter: bucket must not be nil")
