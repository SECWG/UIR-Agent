//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func restartForeground(path string, args []string) error {
	// 替换进程映像，沿用原前台终端和进程组。
	return syscall.Exec(path, append([]string{path}, args...), os.Environ())
}
