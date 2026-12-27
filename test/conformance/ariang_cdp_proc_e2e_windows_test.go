//go:build e2e && windows

package conformance

import "os/exec"

func configureBrowserProcAttr(_ *exec.Cmd) {}

func terminateBrowserProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
}
