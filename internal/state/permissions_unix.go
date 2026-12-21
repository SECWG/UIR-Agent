//go:build linux || darwin

package state

import (
	"os"
	"syscall"
)

func ProtectDirectory(path string) error { return os.Chmod(path, 0700) }

func ownedByCurrentUser(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid())
}
