package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/SECWG/UIR-Agent/internal/bridge"
	"github.com/SECWG/UIR-Agent/internal/protocol"
	"github.com/SECWG/UIR-Agent/internal/state"
)

// Session 对应一条控制连接。wg 只跟踪随连接结束的响应、终端和中继协程。
type Session struct {
	ctx          context.Context
	client       *http.Client
	id           state.Identity
	private      string
	send         func(any) error
	mu           sync.Mutex
	wg           sync.WaitGroup
	terminalID   string // 清理旧 PTY 时仍保留平台最近批准的会话 ID。
	files        chan struct{}
	basicInfo    func() (any, error)
	directories  directoryCache
	relayEnabled bool
	relays       map[string]struct{}
	agentRelays  map[string]*bridge.Listener
}

// Options 提供管理会话所需的依赖。FileSlots 由引擎跨连接共享，防止反复重连积累阻塞的读取任务。
type Options struct {
	Client       *http.Client
	Identity     state.Identity
	PrivateDir   string
	Send         func(any) error
	FileSlots    chan struct{}
	BasicInfo    func() (any, error)
	RelayEnabled bool
}

func New(ctx context.Context, o Options) *Session {
	return &Session{ctx: ctx, client: o.Client, id: o.Identity, private: o.PrivateDir,
		send: o.Send, files: o.FileSlots, basicInfo: o.BasicInfo, relayEnabled: o.RelayEnabled}
}

// Wait 在调用方取消会话后关闭中继监听器，并等待本连接的协程退出。
func (m *Session) Wait() {
	for _, listener := range m.agentRelays {
		_ = listener.Close()
	}
	m.wg.Wait()
}

func (m *Session) Receive(raw []byte) (bool, error) {
	var envelope struct {
		Type    string `json:"type"`
		Session string `json:"session_id"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return false, nil
	}
	switch envelope.Type {
	case "agent_relay_listen", "agent_relay_close":
		return true, m.configureAgentRelay(raw)
	case "relay_open":
		if !protocol.ValidID(envelope.Session) {
			return true, errors.New("invalid relay session")
		}
		return true, m.openRelay(envelope.Session)
	case "host_info_request":
		var request struct {
			ID    string `json:"id"`
			Scope string `json:"scope"`
		}
		if json.Unmarshal(raw, &request) != nil || !protocol.ValidID(request.ID) {
			return true, errors.New("invalid host information request")
		}
		if request.Scope != "" {
			if request.Scope != "basic" || m.basicInfo == nil {
				return true, m.send(map[string]any{"type": "host_info_response", "id": request.ID, "error": "HOST_INFO_UNAVAILABLE"})
			}
			return true, m.read(request.ID, "host_info_response", 5*time.Second, 8192, "HOST_INFO_TIMEOUT", "HOST_INFO_INVALID", func(context.Context) (any, error) {
				return m.basicInfo()
			})
		}
		return true, m.read(request.ID, "host_info_response", 12*time.Second, 192*1024, "HOST_INFO_TIMEOUT", "HOST_INFO_INVALID", func(ctx context.Context) (any, error) {
			return collectHostInformation(ctx)
		})
	case "fs_request":
		var request fileRequest
		if json.Unmarshal(raw, &request) != nil || !protocol.ValidID(request.ID) {
			return true, errors.New("invalid file request")
		}
		return true, m.read(request.ID, "fs_response", 15*time.Second, 240*1024, "REMOTE_READ_TIMEOUT", "REMOTE_READ_FAILED", func(ctx context.Context) (any, error) {
			return browseFiles(ctx, m.private, request, &m.directories)
		})
	case "terminal_open":
		if !protocol.ValidID(envelope.Session) {
			return true, errors.New("invalid terminal session")
		}
		m.openTerminal(envelope.Session)
		return true, nil
	}
	return false, nil
}
