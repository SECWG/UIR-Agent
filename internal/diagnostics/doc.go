// Package diagnostics 管理后台实例的运行日志和崩溃报告。
// 实例接入后才打开日志，正常退出或卸载前关闭。发生 panic 时保留运行时的崩溃输出句柄。
package diagnostics
