//go:build linux || darwin

package execution

import (
	"errors"
	"os/exec"
	"syscall"
)

func newStopCheck(pid int, done <-chan error, timedOut bool) *stopCheck {
	return &stopCheck{done: done, timedOut: timedOut, groupGone: func() bool {
		// 信号 0 只检查进程组是否存在。EPERM 可能表示组内仍有其他用户的进程，只有 ESRCH 能确认组已消失。
		return pid > 0 && errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH)
	}}
}

func StartProcess(cmd *exec.Cmd) (func() error, func(), error) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	kill := func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	return kill, func() { _ = kill() }, nil
}
