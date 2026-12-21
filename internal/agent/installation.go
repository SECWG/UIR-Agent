package agent

import (
	"strings"

	"github.com/SECWG/UIR-Agent/internal/management"
	"github.com/SECWG/UIR-Agent/internal/state"
)

func localInstallation(server string) (string, string) {
	hostname, err := management.Hostname()
	return installationHint(server, hostname, err)
}

func installationHint(server, hostname string, err error) (string, string) {
	hostname = strings.TrimSpace(hostname)
	if err != nil || hostname == "" {
		// 主机名占位符仅供展示，不能用于自动匹配设备。
		return "IR endpoint", ""
	}
	return hostname, state.InstallationKey(server)
}
