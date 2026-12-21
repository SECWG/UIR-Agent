package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/SECWG/UIR-Agent/internal/protocol"
	"github.com/SECWG/UIR-Agent/internal/state"
)

func enroll(ctx context.Context, client *http.Client, id state.Identity, joinToken string) error {
	_, err := enrollIdentity(ctx, client, id, joinToken, false, "")
	return err
}

type joinReceipt struct {
	Action         string `json:"action"`
	MatchedBy      string `json:"matchedBy"`
	DeviceID       string `json:"deviceId"`
	ConversationID string `json:"conversationId"`
	ScopeAdded     bool   `json:"scopeAdded"`
	Recovered      bool   `json:"recovered"`
	Reenrolled     bool   `json:"reenrolled"`
	AdmissionError string `json:"admissionError"`
}

type joinFailure struct {
	code   string
	status int
}

func (e *joinFailure) Error() string {
	message := e.code
	if e.status != http.StatusOK {
		message = fmt.Sprintf("join HTTP %d (%s)", e.status, e.code)
	}
	if hint := accessFailureHint(e.code); hint != "" {
		message += ": " + hint
	}
	return message
}

func enrollIdentity(ctx context.Context, client *http.Client, id state.Identity, joinToken string, recover bool, instanceID string) (joinReceipt, error) {
	var ack joinReceipt
	hostname, installationKey := localInstallation(id.Server)
	body := map[string]any{"deviceId": id.DeviceID, "credential": id.Credential, "hostname": hostname}
	if instanceID != "" {
		if !protocol.ValidID(instanceID) {
			return ack, errors.New("invalid Agent instance ID")
		}
		body["instanceId"] = instanceID
	}
	if installationKey != "" {
		body["installationKey"] = installationKey
	}
	if id.Reenrolling {
		body["reenroll"] = true
	}
	if recover {
		body["recover"] = true
	}
	raw, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", id.Server+"/v1/agent/join", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+joinToken)
	req.Header.Set("Content-Type", "application/json")
	res, e := client.Do(req)
	if e != nil {
		return ack, fmt.Errorf("join connection failed: %w", e)
	}
	defer res.Body.Close()
	b, e := io.ReadAll(io.LimitReader(res.Body, 4096))
	if e != nil {
		return ack, e
	}
	if res.StatusCode != 200 {
		var failure struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(b, &failure) == nil && failure.Code != "" {
			return ack, &joinFailure{failure.Code, res.StatusCode}
		}
		return ack, &joinFailure{"JOIN_REQUEST_FAILED", res.StatusCode}
	}
	if json.Unmarshal(b, &ack) != nil || !protocol.ValidID(ack.DeviceID) ||
		(ack.Action != "" && ack.Action != "connect" && ack.Action != "already_online") ||
		(ack.MatchedBy != "" && ack.MatchedBy != "credential" && ack.MatchedBy != "installation") {
		return ack, errors.New("invalid join acknowledgment")
	}
	if ack.Action == "already_online" {
		// 平台返回的在线设备 ID 仅供展示，本次生成的凭据尚未获准保存。
		if ack.MatchedBy == "installation" {
			return ack, fmt.Errorf("%w (matched device %s)", &joinFailure{"DEVICE_INSTALLATION_IN_USE", res.StatusCode}, ack.DeviceID)
		}
		return ack, &alreadyOnline{deviceID: ack.DeviceID}
	}
	if (recover && (!ack.Recovered || ack.Reenrolled)) ||
		(!recover && (ack.Recovered || (ack.DeviceID != id.DeviceID && !(id.Reenrolling && ack.Reenrolled)))) ||
		(id.Reenrolling && !ack.Reenrolled) {
		return ack, errors.New("invalid join acknowledgment")
	}
	return ack, nil
}
