//go:build !windows

package sys

import (
	"os"
	"syscall"
)

func TerminationSignals() []os.Signal {
	return []os.Signal{syscall.SIGTERM, os.Interrupt}
}

func ReloadSignals() []os.Signal {
	return []os.Signal{syscall.SIGHUP}
}
