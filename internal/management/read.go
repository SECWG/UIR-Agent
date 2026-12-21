package management

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// read 在超时或断线时停止等待响应。系统调用可能无法取消，须等它实际返回后才释放读取名额。
func (m *Session) read(id, kind string, timeout time.Duration, limit int, timeoutCode, invalidCode string, read func(context.Context) (any, error)) error {
	if err := m.ctx.Err(); err != nil {
		return err
	}
	select {
	case m.files <- struct{}{}:
	default:
		return m.send(map[string]any{"type": kind, "id": id, "error": "REMOTE_BUSY"})
	}
	ctx, cancel := context.WithTimeout(m.ctx, timeout)
	type outcome struct {
		value any
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		defer func() { <-m.files }()
		value, err := read(ctx)
		done <- outcome{value, err}
	}()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer cancel()
		var result outcome
		select {
		case result = <-done:
		case <-ctx.Done():
		}
		if m.ctx.Err() != nil {
			return // 丢弃属于旧会话的迟到结果。
		}
		if ctx.Err() != nil {
			result.err = errors.New(timeoutCode)
		}
		reply := map[string]any{"type": kind, "id": id}
		if result.err != nil {
			reply["error"] = result.err.Error()
		} else {
			reply["result"] = result.value
		}
		if encoded, err := json.Marshal(reply); err != nil || len(encoded) > limit {
			delete(reply, "result")
			reply["error"] = invalidCode
		}
		_ = m.send(reply)
	}()
	return nil
}
