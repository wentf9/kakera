//go:build e2e && windows

package main

import "os"

func sendGracefulStop(proc *os.Process) error {
	return proc.Signal(os.Interrupt)
}
