package execution

import (
	"context"
	"errors"
	"time"
)

const processStopTimeout = 5 * time.Second

// waitProcess 在独立协程中等待进程退出，避免 Wait 阻塞取消或关闭流程。
// 仅凭信号发送成功无法确认进程已经退出。
func waitProcess(ctx context.Context, done <-chan error, stop func() error, timeout time.Duration) (waitErr, stopErr error, exited bool) {
	select {
	case err := <-done:
		return err, nil, true
	case <-ctx.Done():
	}
	stopErr = stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err, stopErr, true
	case <-timer.C:
		return nil, errors.Join(stopErr, errors.New("process exit could not be confirmed after cancellation")), false
	}
}
