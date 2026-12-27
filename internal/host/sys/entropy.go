package sys

import (
	"crypto/rand"

	"github.com/wentf9/kakera/core/ports"
)

var _ ports.Entropy = (*CryptoEntropy)(nil)

type CryptoEntropy struct{}

func NewCryptoEntropy() *CryptoEntropy {
	return &CryptoEntropy{}
}

func (*CryptoEntropy) Read(p []byte) (int, error) {
	return rand.Reader.Read(p)
}
