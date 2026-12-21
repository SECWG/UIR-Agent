package execution

import (
	"time"

	"github.com/SECWG/UIR-Agent/internal/protocol"
)

// stopCheck 只跟踪本次运行中的进程，重启后不按 PID 恢复。
// 只有原 Wait 返回且进程组消失，才能补充确认任务已停止。
type stopCheck struct {
	done      <-chan error
	groupGone func() bool
	timedOut  bool
	watching  bool
}

func (c *stopCheck) stopped() bool {
	if c.done != nil {
		select {
		case <-c.done:
			c.done = nil
		default:
			return false
		}
	}
	return c.groupGone()
}

// checkStop 由持有 mu 的调用方在平台保存未知结果后触发。
// 本轮检查结束后，重连或主动查询仍可触发下一轮检查。
func (e *Engine) checkStop(id string) {
	c := e.stopChecks[id]
	if c == nil || e.ctx.Err() != nil {
		return
	}
	if c.stopped() {
		e.emitStop(id, c)
		return
	}
	if c.watching {
		return
	}
	c.watching = true
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		for _, seconds := range [...]int{1, 2, 4, 8, 15, 30, 60, 60, 60, 60} {
			select {
			case <-e.ctx.Done():
				return
			case <-time.After(time.Duration(seconds) * time.Second):
			}
			e.mu.Lock()
			if e.stopChecks[id] != c {
				e.mu.Unlock()
				return
			}
			if c.stopped() {
				e.emitStop(id, c)
				c.watching = false
				e.mu.Unlock()
				return
			}
			e.mu.Unlock()
		}
		e.mu.Lock()
		c.watching = false
		e.mu.Unlock()
	}()
}

func (e *Engine) emitStop(id string, c *stopCheck) {
	phase := "stopped_after_cancel"
	if c.timedOut {
		phase = "stopped_after_timeout"
	}
	e.emit(protocol.Status(id, phase, ""))
}
