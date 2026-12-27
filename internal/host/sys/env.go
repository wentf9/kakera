package sys

import (
	"os"

	"github.com/wentf9/kakera/core/ports"
)

var _ ports.EnvPort = (*SystemEnv)(nil)

type SystemEnv struct{}

func NewSystemEnv() *SystemEnv {
	return &SystemEnv{}
}

func (*SystemEnv) LookupEnv(key string) (string, bool) {
	return os.LookupEnv(key)
}

func (*SystemEnv) Environ() []string {
	return os.Environ()
}
