package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// ResolveDataDir 优先使用显式指定的目录。未指定时，按平台地址查找已有身份和默认目录。
func ResolveDataDir(configured, server string) (string, error) {
	if configured != "" {
		return filepath.Abs(configured)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	preferred, homeErr := userDataDir(runtime.GOOS)
	dir, err := defaultDataDir(cache, server, preferred)
	if err != nil {
		return "", err
	}
	if homeErr != nil {
		// 没有主目录的账号仍可能在 XDG_CACHE_HOME 中保留旧身份。
		if entries, err := os.ReadDir(dir); err != nil || len(entries) == 0 {
			return "", homeErr
		}
	}
	if dir == preferred {
		if err := createDefaultDataDir(dir); err != nil {
			return "", err
		}
	}
	return filepath.Abs(dir)
}

func userDataDir(goos string) (string, error) {
	if goos != "linux" && goos != "darwin" {
		return "", nil
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", errors.New("cannot determine an absolute home directory; specify --data-dir")
	}
	if goos == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "uir-data"), nil
	}
	return filepath.Join(home, ".uir-data"), nil
}

// ManagedDirMarker 标记由 Agent 独占创建的默认数据目录。
const ManagedDirMarker = ".uir-agent-owned"

// createDefaultDataDir 只为本次新建的目录写入归属标记。已存在的空目录也归用户管理。
func createDefaultDataDir(dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	err := os.Mkdir(dir, 0700)
	created := err == nil
	if !created && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || !ownedByCurrentUser(info) {
		return fmt.Errorf("%s must be a directory owned by the current user; choose a separate --data-dir", dir)
	}
	if !created {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(opened, info) {
		return errors.New("agent data directory changed during creation")
	}
	f, err := root.OpenFile(ManagedDirMarker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return f.Close()
}

// OwnsDataDir 核对当前用户的默认路径、已打开的目录及归属标记。
// 仅将标记复制到其他目录不能授予整目录清理权限。
func OwnsDataDir(root *os.Root, opened os.FileInfo) bool {
	dir, err := userDataDir(runtime.GOOS)
	if err != nil || dir == "" || opened.Mode().Perm() != 0700 || !ownedByCurrentUser(opened) {
		return false
	}
	expected, err := os.Lstat(dir)
	if err != nil || !os.SameFile(opened, expected) {
		return false
	}
	marker, err := root.Lstat(ManagedDirMarker)
	return err == nil && marker.Mode().IsRegular() && marker.Mode().Perm() == 0600 &&
		marker.Size() == 0 && ownedByCurrentUser(marker)
}
