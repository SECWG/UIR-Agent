package execution

import (
	"context"
	"errors"
	"io"
)

// DataDir 返回引擎持锁期间固定使用的任务目录。
func (e *Engine) DataDir() string { return e.store.Dir }

// cacheBytes 扫描时调用方可能持有 mu。清理方须先释放 cacheMu 再获取 mu，避免死锁。
// Windows 上待删除的目录可能暂时拒绝访问。
func (e *Engine) cacheBytes() (int64, error) {
	e.cacheMu.RLock()
	defer e.cacheMu.RUnlock()
	return e.store.CacheBytes()
}

// Err 返回引擎上下文的错误。持久化失败也会触发取消。
func (e *Engine) Err() error { return e.ctx.Err() }

// Context 供控制连接监听引擎停止，连接断开不会取消引擎。
func (e *Engine) Context() context.Context { return e.ctx }

// ManagementReadSlots 返回跨连接共享的读取名额，避免重连后继续累积阻塞的系统调用。
func (e *Engine) ManagementReadSlots() chan struct{} { return e.managementSlots }

// SetToolDownloader 须在引擎开始接收任务前设置下载函数。
func (e *Engine) SetToolDownloader(download func(context.Context, string) (io.ReadCloser, error)) {
	e.downloadTool = download
}

// PrepareUninstall 在准备清理进程期间暂停接收新任务。准备失败时保留原运行状态。
func (e *Engine) PrepareUninstall(prepare func(string) error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.uninstalling || len(e.active) != 0 || len(e.transferring) != 0 || len(e.managementSlots) != 0 {
		return errors.New("AGENT_TASKS_PENDING")
	}
	for _, record := range e.records {
		if record.Result == nil || !record.Ack || record.Unresolved() {
			return errors.New("AGENT_TASKS_PENDING")
		}
		for fileID := range record.Files {
			if !record.Uploaded[fileID] && !record.Abandoned {
				return errors.New("AGENT_TASKS_PENDING")
			}
		}
	}
	if err := prepare(e.store.Dir); err != nil {
		return err
	}
	e.uninstalling = true
	return nil
}

// CancelUninstall 在卸载确认发送失败时解除任务接收限制。
func (e *Engine) CancelUninstall() {
	e.mu.Lock()
	e.uninstalling = false
	e.mu.Unlock()
}
