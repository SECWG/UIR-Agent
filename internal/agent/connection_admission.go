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

	"github.com/coder/websocket"
)

type alreadyOnline struct{ deviceID string }

func (*alreadyOnline) Error() string { return "AGENT_ALREADY_ONLINE" }

type controlRefused struct{ code string }

func (e *controlRefused) Error() string {
	if hint := accessFailureHint(e.code); hint != "" {
		return e.code + ": " + hint
	}
	return e.code
}

type connectionPending struct{ code string }

func (e *connectionPending) Error() string {
	return e.code + ": " + accessFailureHint(e.code)
}

type readinessFailure struct{ err error }

func (e *readinessFailure) Error() string { return e.err.Error() }
func (e *readinessFailure) Unwrap() error { return e.err }

// controlError 区分可重试的连接故障与实例或凭据失效，防止旧进程反复争抢连接。
func controlError(err error, deviceID string) error {
	var closed websocket.CloseError
	if !errors.As(err, &closed) {
		return err
	}
	switch closed.Code {
	case 4008:
		if closed.Reason == "AGENT_CONNECTING" || closed.Reason == "AGENT_CONNECTION_RELEASING" {
			return &connectionPending{code: closed.Reason}
		}
		return err
	case 4009:
		return &alreadyOnline{deviceID: deviceID}
	case 4001:
		if closed.Reason == "CONNECTION_REPLACED" {
			return &alreadyOnline{deviceID: deviceID}
		}
		if closed.Reason == "CREDENTIAL_CHANGED" || closed.Reason == "CREDENTIAL_EXPIRED" || closed.Reason == "DEVICE_IDENTITY_CONFLICT" {
			return &controlRefused{code: closed.Reason}
		}
		return &controlRefused{code: "CONTROL_ACCESS_REVOKED"}
	default:
		return err
	}
}

func dialFailure(err error, response *http.Response, deviceID string) error {
	if response == nil {
		return controlError(err, deviceID)
	}
	if response.StatusCode == 401 || response.StatusCode == 403 {
		code := "DEVICE_AUTH_FAILED"
		if response.Body != nil {
			defer response.Body.Close()
			var failure struct {
				Code string `json:"code"`
			}
			if json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&failure) == nil && accessFailureHint(failure.Code) != "" {
				code = failure.Code
			}
		}
		return &authFailure{status: response.StatusCode, code: code}
	}
	if response.StatusCode == 409 && response.Body != nil {
		defer response.Body.Close()
		var failure struct {
			Code string `json:"code"`
		}
		if json.NewDecoder(io.LimitReader(response.Body, 4096)).Decode(&failure) == nil {
			if failure.Code == "AGENT_ALREADY_ONLINE" {
				return &alreadyOnline{deviceID: deviceID}
			}
			if failure.Code == "DEVICE_IDENTITY_CONFLICT" {
				return &controlRefused{code: failure.Code}
			}
			if failure.Code == "AGENT_CONNECTING" || failure.Code == "AGENT_CONNECTION_RELEASING" {
				return &connectionPending{code: failure.Code}
			}
		}
	}
	return err
}

func awaitConnectionReady(ctx context.Context, c *websocket.Conn, instanceID string) error {
	if instanceID == "" {
		return nil
	}
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	kind, raw, err := c.Read(waitCtx)
	if err != nil {
		return err
	}
	var ready struct {
		Type       string `json:"type"`
		InstanceID string `json:"instance_id"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if kind != websocket.MessageText || decoder.Decode(&ready) != nil || decoder.Decode(new(any)) != io.EOF || ready.Type != "connection_ready" || ready.InstanceID != instanceID {
		return &controlRefused{code: "INVALID_CONNECTION_CONFIRMATION"}
	}
	return nil
}

func notifyReadyOnce(callback func(context.Context, string, StartupStatus) error) func(context.Context, string, StartupStatus) error {
	reported := false
	return func(ctx context.Context, deviceID string, status StartupStatus) error {
		if reported {
			return nil
		}
		reported = true
		if callback == nil {
			return nil
		}
		if err := callback(ctx, deviceID, status); err != nil {
			return &readinessFailure{err: fmt.Errorf("startup confirmation: %w", err)}
		}
		return nil
	}
}
