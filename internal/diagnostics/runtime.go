package diagnostics

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

const (
	runtimeLogLimit      = 15 << 20
	legacyRuntimeLogName = "agent.log.2"
)

var runtimeLogNames = []string{"agent.log", "agent.log.1"}

// RuntimeLog 由持有实例锁的进程写入，按容量轮转，与身份和任务数据分开保存。
type RuntimeLog struct {
	mu    sync.Mutex
	dir   string
	file  *os.File
	size  int64
	limit int64
}

func OpenRuntimeLog(dir string) (*RuntimeLog, error) {
	var hasPrevious bool
	for _, name := range runtimeLogNames {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err == nil && !info.Mode().IsRegular() {
			return nil, fmt.Errorf("runtime log is not a regular file: %s", name)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		if name == runtimeLogNames[1] && err == nil {
			hasPrevious = true
		}
	}
	l := &RuntimeLog{dir: dir, limit: runtimeLogLimit}
	if err := l.open(); err != nil {
		return nil, err
	}
	// 旧版可能留有第二份归档。仅有这一份时保留它，文件被占用时留待下次启动处理。
	legacy := filepath.Join(dir, legacyRuntimeLogName)
	if info, err := os.Lstat(legacy); err == nil && info.Mode().IsRegular() {
		if hasPrevious {
			_ = os.Remove(legacy)
		} else {
			_ = os.Rename(legacy, filepath.Join(dir, runtimeLogNames[1]))
		}
	}
	return l, nil
}

func (l *RuntimeLog) open() error {
	f, err := os.OpenFile(filepath.Join(l.dir, runtimeLogNames[0]), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.file, l.size = f, info.Size()
	return nil
}

func (l *RuntimeLog) rotate() error {
	if err := l.file.Close(); err != nil {
		return err
	}
	l.file = nil
	current := filepath.Join(l.dir, runtimeLogNames[0])
	previous := filepath.Join(l.dir, runtimeLogNames[1])
	if err := os.Rename(current, previous); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return l.open()
}

func (l *RuntimeLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return 0, os.ErrClosed
	}
	written := 0
	for len(p) > 0 {
		if l.size >= l.limit {
			if err := l.rotate(); err != nil {
				return written, err
			}
		}
		n := min(len(p), int(l.limit-l.size))
		count, err := l.file.Write(p[:n])
		written += count
		l.size += int64(count)
		if err != nil {
			return written, err
		}
		p = p[count:]
	}
	return written, nil
}

func (l *RuntimeLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}
