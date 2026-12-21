package main

import (
	"context"
	"errors"
	"os"

	"github.com/SECWG/UIR-Agent/internal/agent"
)

const restartMarker = "UIR_AGENT_RESTART_ID"

// restartCheck 记录原程序的文件信息。程序被删除或替换后拒绝重启。
func restartCheck() func() bool {
	path, err := os.Executable()
	if err != nil {
		return nil
	}
	original, err := os.Stat(path)
	if err != nil || !original.Mode().IsRegular() {
		return nil
	}
	return func() bool {
		current, err := os.Stat(path)
		return err == nil && os.SameFile(original, current) &&
			original.Size() == current.Size() && original.ModTime().Equal(current.ModTime())
	}
}

func restartAgent(ctx context.Context, o agent.Options, background bool, id string) error {
	if o.CanRestart == nil || !o.CanRestart() {
		return errors.New("Agent executable changed before restart")
	}
	// 沿用已保存的设备身份，避免再次提交接入码或重复恢复身份。
	o.JoinToken, o.Recover = "", false
	if err := os.Setenv(restartMarker, id); err != nil {
		return err
	}
	defer os.Unsetenv(restartMarker)
	if background {
		return startBackground(ctx, o)
	}
	path, err := os.Executable()
	if err != nil {
		return err
	}
	return restartForeground(path, agentArgs(o))
}
