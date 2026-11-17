//go:build windows

package agent

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

func setShellProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x00000200}
}

func killShellProcessTree(p *os.Process) error {
	if p == nil {
		return os.ErrProcessDone
	}
	if err := exec.Command("taskkill.exe", "/T", "/F", "/PID", strconv.Itoa(p.Pid)).Run(); err != nil {
		return p.Kill()
	}
	return nil
}
