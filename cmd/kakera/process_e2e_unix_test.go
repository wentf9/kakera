//go:build e2e && !windows

package main

import (
	"os"
	"syscall"
)

func sendGracefulStop(proc *os.Process) error {
	return proc.Signal(syscall.SIGTERM)
}
