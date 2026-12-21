package main

import (
	"errors"
	"runtime/debug"

	"github.com/SECWG/UIR-Agent/internal/diagnostics"
)

type backgroundLogs struct{ output *diagnostics.RuntimeLog }

func openBackgroundLogs(dir string) (*backgroundLogs, error) {
	output, err := diagnostics.OpenRuntimeLog(dir)
	if err != nil {
		return nil, err
	}
	crash, err := diagnostics.OpenCrashLog(dir)
	if err != nil {
		output.Close()
		return nil, err
	}
	// SetCrashOutput 会复制文件句柄，启动器退出或标准错误流关闭后仍可写入崩溃报告。
	err = debug.SetCrashOutput(crash, debug.CrashOptions{})
	crash.Close()
	if err != nil {
		output.Close()
		return nil, err
	}
	return &backgroundLogs{output: output}, nil
}

// Close 在正常返回时释放两个日志句柄，确保 Windows 上能删除日志文件。
// panic 的堆栈在 defer 执行完后才输出，提前关闭会丢失报告。
func (l *backgroundLogs) Close() error {
	return errors.Join(debug.SetCrashOutput(nil, debug.CrashOptions{}), l.output.Close())
}
