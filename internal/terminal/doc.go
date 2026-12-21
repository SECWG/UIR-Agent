// Package terminal 对接 Unix PTY 和 Windows 的 ConPTY、WinPTY。
// 调用方负责关闭每个已打开的 Process，释放关联的终端资源。
package terminal
