package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os/user"
	"runtime"
	"strings"
	"time"

	"github.com/SECWG/UIR-Agent/internal/execution"
	"github.com/SECWG/UIR-Agent/internal/management"
	"github.com/SECWG/UIR-Agent/internal/protocol"
	"github.com/SECWG/UIR-Agent/internal/state"
	"github.com/SECWG/UIR-Agent/internal/terminal"

	"github.com/coder/websocket"
)

type authFailure struct {
	status int
	code   string
}

func currentAccount() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}

// basicHostInfo 仅刷新展示字段，沿用上线时的系统接口，不重新计算设备身份或发送 hello。
func basicHostInfo() (any, error) {
	name, err := management.Hostname()
	if err != nil || strings.TrimSpace(name) == "" {
		return nil, errors.New("HOST_INFO_UNAVAILABLE")
	}
	info := map[string]any{
		"hostname": strings.TrimSpace(name), "os": runtime.GOOS, "arch": runtime.GOARCH,
		"account": currentAccount(), "version": Version,
	}
	if addresses, ok := localAddresses(); ok {
		info["ips"] = addresses
	}
	return info, nil
}

func (e *authFailure) Error() string {
	return fmt.Sprintf("device access refused (HTTP %d, %s): %s", e.status, e.code, accessFailureHint(e.code))
}

func session(ctx context.Context, client *http.Client, id state.Identity, e *execution.Engine, o Options) (bool, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	headers := http.Header{"Authorization": {"Bearer " + id.Credential}, "X-Device-Id": {id.DeviceID}}
	hostname, installationKey := localInstallation(id.Server)
	if installationKey != "" {
		headers.Set("X-Agent-Installation-Key", installationKey)
	}
	if o.instanceID != "" {
		headers.Set("X-Agent-Instance-Id", o.instanceID)
	}
	// 通过可选请求头协商能力，避免旧平台拒绝含未知字段的 hello。
	headers.Set("X-Agent-Basic-Info", "1")
	if o.CanRestart != nil {
		headers.Set("X-Agent-Restart", "1")
	}
	if addresses, ok := localAddresses(); ok {
		headers.Set("X-Agent-Local-IPs", strings.Join(addresses, ","))
	}
	c, res, err := websocket.Dial(dialCtx, strings.Replace(id.Server, "http", "ws", 1)+"/v1/agent/channel", &websocket.DialOptions{
		HTTPClient:   client,
		HTTPHeader:   headers,
		Subprotocols: []string{"uir.v1"},
	})
	cancel()
	if err != nil {
		return false, dialFailure(err, res, id.DeviceID)
	}
	defer c.CloseNow()
	if c.Subprotocol() != "uir.v1" {
		return false, errors.New("unsupported channel protocol")
	}
	c.SetReadLimit(protocol.MaxRunWireBytes)
	sessionCtx, end := context.WithCancel(e.Context())
	defer end()
	write := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		writeCtx, stop := context.WithTimeout(sessionCtx, 10*time.Second)
		defer stop()
		return c.Write(writeCtx, websocket.MessageText, b)
	}
	hello := map[string]any{
		"type":             "hello",
		"version":          Version,
		"os":               runtime.GOOS,
		"arch":             runtime.GOARCH,
		"shells":           terminal.Shells(),
		"hostname":         hostname,
		"user":             currentAccount(),
		"management":       true,
		"terminal":         terminal.Available(),
		"host_info":        true,
		"uninstall":        uninstallAvailable() && !o.Relay.Enabled(),
		"shutdown":         true,
		"relay":            !o.DisableRelay && !o.Relay.Enabled(),
		"agent_relay":      !o.DisableRelay && !o.Relay.Enabled(),
		"command_encoding": protocol.CommandEncoding,
	}
	if installationKey != "" {
		hello["installation_key"] = installationKey
	}
	if err = write(hello); err != nil {
		return false, err
	}
	if err = awaitConnectionReady(sessionCtx, c, o.instanceID); err != nil {
		return false, err
	}
	if o.OnReady != nil {
		if err = o.OnReady(sessionCtx, id.DeviceID, StartupConnected); err != nil {
			return false, err
		}
	}
	send, senderDone := protocol.QueuedControlSender(sessionCtx, write, func() {
		end()
		c.CloseNow()
	})
	defer func() {
		end()
		<-senderDone
	}()
	log.Print("control connected")
	pingDone := make(chan struct{})
	defer func() {
		end()
		<-pingDone
	}()
	go func() {
		defer close(pingDone)
		tick := time.NewTicker(30 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-tick.C:
				pingCtx, stop := context.WithTimeout(sessionCtx, 10*time.Second)
				err := c.Ping(pingCtx)
				stop()
				if err != nil {
					end()
					c.CloseNow()
					return
				}
			}
		}
	}()
	var clockOffset time.Duration
	if res != nil {
		if date, er := http.ParseTime(res.Header.Get("Date")); er == nil {
			clockOffset = time.Until(date)
		}
	}
	e.SetSender(send)
	defer e.SetSender(nil)
	manual := management.New(sessionCtx, management.Options{
		Client: client, Identity: id, PrivateDir: e.DataDir(),
		BasicInfo: basicHostInfo,
		Send:      send, FileSlots: e.ManagementReadSlots(), RelayEnabled: !o.DisableRelay && !o.Relay.Enabled(),
	})
	defer func() {
		end()
		manual.Wait()
	}()
	done := make(chan struct{})
	defer func() {
		end()
		<-done
	}()
	go func() {
		defer close(done)
		e.FlushLoop(sessionCtx, client, id)
	}()
	for {
		kind, raw, er := c.Read(sessionCtx)
		if er != nil {
			return true, er
		}
		if kind != websocket.MessageText {
			return true, errors.New("binary control message rejected")
		}
		var envelope struct {
			Type string `json:"type"`
			ID   string `json:"id"`
		}
		decoded := json.Unmarshal(raw, &envelope) == nil
		if decoded && (envelope.Type == "shutdown_request" || envelope.Type == "restart_request") {
			if err := validateExitRequest(raw, envelope.Type); err != nil {
				return true, err
			}
			response := "shutdown_response"
			exit := errShutdown
			if envelope.Type == "restart_request" {
				response = "restart_response"
				if envelope.ID == o.instanceID || !canRestart(o, id) {
					if err := write(map[string]any{"type": response, "id": envelope.ID, "error": "AGENT_RESTART_UNAVAILABLE"}); err != nil {
						return true, err
					}
					continue
				}
				exit = &RestartIntent{ID: envelope.ID}
			}
			// 先发送确认，再关闭控制连接。
			if err := write(map[string]any{"type": response, "id": envelope.ID, "result": map[string]any{"accepted": true}}); err != nil {
				return true, err
			}
			return true, exit
		}
		if decoded && envelope.Type == "uninstall_request" {
			intent, uninstallErr := prepareUninstall(e, raw, o, id)
			if uninstallErr != nil {
				if err = send(map[string]any{"type": "uninstall_response", "id": envelope.ID, "error": uninstallErr.Error()}); err != nil {
					return true, err
				}
				continue
			}
			// 卸载确认写入连接后才能清理会话和本地身份。
			if err = write(map[string]any{"type": "uninstall_response", "id": envelope.ID, "result": map[string]bool{"accepted": true}}); err != nil {
				intent.abort()
				e.CancelUninstall()
				return true, err
			}
			return true, intent
		}
		if handled, err := manual.Receive(raw); handled {
			if err != nil {
				return true, err
			}
			continue
		}
		if er = e.Receive(raw, clockOffset); er != nil {
			return true, er
		}
	}
}
