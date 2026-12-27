package hls

import (
	"github.com/wentf9/kakera/core/ports"
	"github.com/wentf9/kakera/internal/host/sys"
)

type byteRateLimiter = sys.ByteRateLimiter

func newByteRateLimiter(clock ports.Clock, bps int64) *byteRateLimiter {
	return sys.NewByteRateLimiter(clock, bps, defaultRateBurstBytes)
}
