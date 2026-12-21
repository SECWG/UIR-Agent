package agent

import (
	"context"
	"time"

	"github.com/SECWG/UIR-Agent/internal/bridge"
)

type StartupStatus string

const (
	StartupConnected     StartupStatus = "connected"
	StartupAlreadyOnline StartupStatus = "already_online"
	StartupLocalBusy     StartupStatus = "local_busy"
)

// Options 定义平台连接和启动参数。
type Options struct {
	Server, JoinToken, DataDir, Proxy string
	DefaultDataDir                    bool
	Recover                           bool
	DisableRelay                      bool
	Background                        bool
	Relay                             bridge.Config
	// RestartID 仅供重启后的新进程使用，取自本次重启请求的 UUID。
	RestartID  string
	CanRestart func() bool
	// instanceID 在一次 Serve 调用中保持不变，断线重连时复用，不写入设备身份。
	instanceID     string
	startupTimeout time.Duration
	// OnReady 在接收任务前报告启动状态。取得本地锁并不代表平台已确认上线。
	OnReady func(context.Context, string, StartupStatus) error
}
