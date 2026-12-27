//go:build windows

package sys

import "os"

func TerminationSignals() []os.Signal {
	return []os.Signal{os.Interrupt}
}

func ReloadSignals() []os.Signal {
	return nil
}
