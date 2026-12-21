package agent

import (
	"context"
	"errors"
	"sync"
	"time"
)

const StartupTimeout = 150 * time.Second

var ErrStartupTimeout = errors.New("initial connection timed out (STARTUP_TIMEOUT); this start has stopped; check the platform or relay and retry using the same data directory")

// startupDeadline 只限制首次接入时间。前后台实例上线后均解除时限，后续任务沿用各自的截止时间。
type startupDeadline struct {
	mu       sync.Mutex
	timer    *time.Timer
	ctx      context.Context
	cancel   context.CancelCauseFunc
	finished bool
}

func newStartupDeadline(parent context.Context, timeout time.Duration) *startupDeadline {
	if timeout <= 0 {
		timeout = StartupTimeout
	}
	ctx, cancel := context.WithCancelCause(parent)
	d := &startupDeadline{ctx: ctx, cancel: cancel}
	d.timer = time.AfterFunc(timeout, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if !d.finished {
			d.cancel(ErrStartupTimeout)
		}
	})
	return d
}

func (d *startupDeadline) ready() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := context.Cause(d.ctx); err != nil {
		return err
	}
	d.finished = true
	d.timer.Stop()
	return nil
}

func (d *startupDeadline) close(result *error) {
	d.mu.Lock()
	d.finished = true
	d.timer.Stop()
	d.mu.Unlock()
	if cause := context.Cause(d.ctx); cause != nil &&
		(errors.Is(cause, ErrStartupTimeout) || errors.Is(*result, context.Canceled)) {
		*result = cause
	}
	d.cancel(nil)
}
