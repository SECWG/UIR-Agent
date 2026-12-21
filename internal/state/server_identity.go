package state

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func ParseServer(server string) (*url.URL, error) {
	u, err := url.Parse(server)
	if err != nil {
		return nil, errors.New("invalid server URL")
	}
	if u.User != nil ||
		u.RawQuery != "" ||
		u.ForceQuery ||
		u.Fragment != "" ||
		(u.Path != "" &&
			u.Path != "/") ||
		u.Hostname() == "" ||
		u.Opaque != "" {
		return nil, errors.New("server must be an origin without credentials, path or query")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("server must use HTTP or HTTPS")
	}
	if p := u.Port(); p != "" {
		port, err := strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return nil, errors.New("invalid server port")
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("invalid server port")
	}
	return u, nil
}

// ServerKey 按主机和有效端口区分设备身份。同一端口切换协议仍可复用身份。
// 省略端口时，HTTP 和 HTTPS 分别使用 80 和 443。
func ServerKey(server string) (string, error) {
	u, err := ParseServer(server)
	if err != nil {
		return "", err
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip := net.ParseIP(host); ip != nil {
		host = ip.String()
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	} else {
		n, _ := strconv.Atoi(port)
		port = strconv.Itoa(n)
	}
	return net.JoinHostPort(host, port), nil
}

func SameServer(a, b string) bool {
	left, err := ServerKey(a)
	if err != nil {
		return false
	}
	right, err := ServerKey(b)
	return err == nil && left == right
}

func directoryDigest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return fmt.Sprintf("%x", sum[:8])
}

// defaultDataDir 兼容只有任务库的旧目录。沿用原路径，避免破坏已有进程的锁和任务文件引用。
func defaultDataDir(cacheRoot, server, preferred string) (string, error) {
	key, err := ServerKey(server)
	if err != nil {
		return "", err
	}
	root := filepath.Join(cacheRoot, "uir-agent")
	name := directoryDigest(key)
	fallback := preferred
	if fallback == "" {
		fallback = filepath.Join(root, name)
	}
	known := map[string]bool{name: true, directoryDigest(strings.TrimRight(server, "/")): true}
	host, port, _ := net.SplitHostPort(key)
	for _, scheme := range []string{"http", "https"} {
		known[directoryDigest(scheme+"://"+key)] = true
		if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
			hostPart := host
			if strings.Contains(host, ":") {
				hostPart = "[" + host + "]"
			}
			known[directoryDigest(scheme+"://"+hostPart)] = true
		}
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return fallback, nil
	}
	if err != nil {
		return "", err
	}
	var candidates []string
	for _, entry := range entries {
		decoded, err := hex.DecodeString(entry.Name())
		if err != nil || len(decoded) != 8 {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if !entry.IsDir() {
			if known[entry.Name()] {
				return "", errors.New("Agent identity directory must be a regular directory")
			}
			continue
		}
		match := known[entry.Name()]
		if !match {
			id, readErr := readIdentityFile(filepath.Join(path, "identity.json"))
			match = readErr == nil && SameServer(id.Server, server)
		} else if preferred != "" {
			// 空目录没有需要保留的身份或待处理任务。
			files, err := os.ReadDir(path)
			if err != nil {
				return "", err
			}
			match = len(files) != 0
		}
		if match {
			candidates = append(candidates, path)
		}
	}
	if preferred != "" && len(candidates) != 0 {
		id, err := directoryIdentity(preferred)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("cannot identify the default Agent directory; choose the original --data-dir: %w", err)
		}
		if err == nil && SameServer(id.Server, server) {
			candidates = append(candidates, preferred)
		}
	}
	if len(candidates) > 1 {
		return "", errors.New("multiple saved Agent identities exist for this host and port; choose the original --data-dir")
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	return fallback, nil
}

func directoryIdentity(dir string) (Identity, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return Identity{}, err
	}
	if !info.IsDir() {
		return Identity{}, errors.New("expected a real Agent data directory")
	}
	id, err := readIdentityFile(filepath.Join(dir, "identity.json"))
	if errors.Is(err, os.ErrNotExist) {
		id, err = readDatabaseIdentity(dir)
	}
	if errors.Is(err, os.ErrNotExist) {
		id, err = readIdentityFile(filepath.Join(dir, "recovery.pending.json"))
	}
	if err == nil {
		err = validateIdentity(id, id.Server)
	}
	return id, err
}
