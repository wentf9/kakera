package aria2rpc

import (
	"time"

	"github.com/wentf9/kakera/core/domain/algebraic"
)

type StatusResponse struct {
	Elapsed algebraic.Duration
}

type BadStatusResponse struct {
	Elapsed time.Duration // want "禁止裸用 time.Duration"
}
