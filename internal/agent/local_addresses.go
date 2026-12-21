package agent

import "net"

// localAddresses 在上线和手动刷新时读取本机 IP，避免探测网络或查询公网服务。
func localAddresses() ([]string, bool) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, false
	}
	return interfaceAddresses(interfaces, (*net.Interface).Addrs)
}

func interfaceAddresses(interfaces []net.Interface, read func(*net.Interface) ([]net.Addr, error)) ([]string, bool) {
	ips := []string{}
	seen := make(map[string]bool)
	failed := false
	for _, nic := range interfaces {
		if nic.Flags&net.FlagUp == 0 || nic.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, err := read(&nic)
		if err != nil {
			failed = true
			continue
		}
		for _, address := range addresses {
			network, ok := address.(*net.IPNet)
			if !ok || !network.IP.IsGlobalUnicast() {
				continue
			}
			ip := network.IP.String()
			if seen[ip] {
				continue
			}
			seen[ip] = true
			ips = append(ips, ip)
			if len(ips) == 64 {
				return ips, true
			}
		}
	}
	// 网卡读取失败时保留平台上次的有效快照。
	return ips, len(ips) > 0 || !failed
}
