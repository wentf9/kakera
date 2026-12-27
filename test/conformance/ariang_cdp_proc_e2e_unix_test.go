//go:build e2e && !windows

package conformance

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

const browserPGIDWaitTimeout = 3 * time.Second

func configureBrowserProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func terminateBrowserProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	if pid > 0 {
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			_ = cmd.Process.Kill()
		}
	} else {
		_ = cmd.Process.Kill()
	}
	_ = cmd.Wait()
	if pid <= 0 {
		return
	}
	deadline := time.Now().Add(browserPGIDWaitTimeout)
	for {
		if errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) || time.Now().After(deadline) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
}
