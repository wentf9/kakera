//go:build e2e && windows

package main

import "os"

func sendReloadSIGHUP(*os.Process) error {
	return errSIGHUPUnsupported
}
