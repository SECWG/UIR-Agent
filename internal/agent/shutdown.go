package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"

	"github.com/SECWG/UIR-Agent/internal/protocol"
	"github.com/SECWG/UIR-Agent/internal/state"
)

var errShutdown = errors.New("platform requested agent exit")

// RestartIntent 承载重启请求，Serve 释放任务库后才将它交给启动器。
type RestartIntent struct{ ID string }

func (*RestartIntent) Error() string { return "platform requested Agent restart" }

// canRestart 核对原程序和已保存的身份，检查失败时保持当前实例运行。
func canRestart(o Options, current state.Identity) bool {
	if o.CanRestart == nil || !o.CanRestart() {
		return false
	}
	saved, err := state.ReadIdentity(filepath.Join(o.DataDir, "identity.json"), current.Server)
	return err == nil && saved.Joined && saved.DeviceID == current.DeviceID && saved.Credential == current.Credential
}

func validateExitRequest(raw []byte, kind string) error {
	var request struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || request.Type != kind || !protocol.ValidID(request.ID) || decoder.Decode(new(any)) != io.EOF {
		return errors.New("invalid agent exit request")
	}
	return nil
}
