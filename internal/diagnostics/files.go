package diagnostics

// OwnedFiles 返回供卸载清理使用的日志文件名副本，调用方可独立修改。
func OwnedFiles() []string {
	names := append([]string{}, runtimeLogNames...)
	return append(append(names, legacyRuntimeLogName), crashLogNames...)
}
