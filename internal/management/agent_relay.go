package management

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/SECWG/UIR-Agent/internal/bridge"
	"github.com/SECWG/UIR-Agent/internal/protocol"
)

// configureAgentRelay 将监听器绑定到当前控制连接。重连时由平台重新下发配置，路由凭据不写入磁盘。
func (m *Session) configureAgentRelay(raw []byte) error {
	var request struct {
		Type  string `json:"type"`
		Route string `json:"route_id"`
		Host  string `json:"host"`
		Port  int    `json:"port"`
		Key   string `json:"key"`
	}
	if json.Unmarshal(raw, &request) != nil || !protocol.ValidID(request.Route) {
		return errors.New("invalid Agent relay route")
	}
	respond := func(status, code string) error {
		v := map[string]any{"type": "agent_relay_status", "route_id": request.Route, "status": status}
		if code != "" {
			v["error"] = code
		}
		return m.send(v)
	}
	if request.Type == "agent_relay_close" {
		if listener := m.agentRelays[request.Route]; listener != nil {
			_ = listener.Close()
			delete(m.agentRelays, request.Route)
		}
		return respond("closed", "")
	}
	if !m.relayEnabled {
		return respond("error", "RELAY_UNAVAILABLE")
	}
	if !validRelayAddress(request.Host, request.Port) || !bridge.ValidKey(request.Key) {
		return respond("error", "RELAY_INVALID_CONFIG")
	}
	if m.agentRelays[request.Route] != nil {
		return respond("listening", "")
	}
	if len(m.agentRelays) >= relayLimit {
		return respond("error", "RELAY_BUSY")
	}
	listener, err := bridge.Listen(m.ctx, net.JoinHostPort(request.Host, strconv.Itoa(request.Port)), request.Key, "/v1/agent/bridge/"+request.Route,
		func(ctx context.Context, c *websocket.Conn) { _ = m.forwardAgentRelay(ctx, request.Route, c) })
	if err != nil {
		return respond("error", "RELAY_LISTEN_FAILED")
	}
	if m.agentRelays == nil {
		m.agentRelays = make(map[string]*bridge.Listener)
	}
	m.agentRelays[request.Route] = listener
	return respond("listening", "")
}

func (m *Session) forwardAgentRelay(ctx context.Context, route string, downstream *websocket.Conn) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dial, stop := context.WithTimeout(ctx, 15*time.Second)
	upstream, _, err := websocket.Dial(dial, strings.Replace(m.id.Server, "http", "ws", 1)+"/v1/agent/bridge/"+route, &websocket.DialOptions{
		HTTPClient: m.client, HTTPHeader: http.Header{"Authorization": {"Bearer " + m.id.Credential}, "X-Device-Id": {m.id.DeviceID}}, Subprotocols: []string{bridge.Subprotocol},
	})
	stop()
	if err != nil {
		return err
	}
	defer upstream.CloseNow()
	if upstream.Subprotocol() != bridge.Subprotocol {
		return errors.New("unsupported Agent bridge protocol")
	}
	upstream.SetReadLimit(bridge.MaxData + 5)
	downstream.SetReadLimit(bridge.MaxData + 5)
	done := make(chan error, 2)
	copyFrames := func(dst, src *websocket.Conn) {
		for {
			kind, data, err := src.Read(ctx)
			if err == nil && (kind != websocket.MessageBinary || len(data) < 5) {
				err = errors.New("invalid Agent relay frame")
			}
			if err != nil {
				done <- err
				return
			}
			write, end := context.WithTimeout(ctx, 15*time.Second)
			err = dst.Write(write, kind, data)
			end()
			if err != nil {
				done <- err
				return
			}
		}
	}
	go copyFrames(upstream, downstream)
	go copyFrames(downstream, upstream)
	err = <-done
	cancel()
	_ = upstream.CloseNow()
	_ = downstream.CloseNow()
	<-done
	return err
}
