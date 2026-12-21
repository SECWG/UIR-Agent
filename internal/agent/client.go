package agent

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"runtime"
	"strings"

	"github.com/SECWG/UIR-Agent/internal/bridge"
	"github.com/SECWG/UIR-Agent/internal/state"
)

func userAgent() string {
	return "UIR-Agent/" + Version + " (" + runtime.GOOS + "; " + runtime.GOARCH + ")"
}

// relayClient 通过已认证的 WSS 中继将 HTTP/1 请求送到平台内部入口。
// 保留原平台地址用于身份匹配和鉴权，桥内无需再次协商 TLS 或使用环境代理。
func relayClient(o Options, endpoint *bridge.Endpoint) (*http.Client, error) {
	client, _, err := Client(Options{Server: o.Server})
	if err != nil {
		return nil, err
	}
	tr := client.Transport.(*platformTransport).Transport
	tr.Proxy = nil
	tr.DialContext = endpoint.DialContext
	tr.DialTLSContext = endpoint.DialContext
	tr.ForceAttemptHTTP2 = false
	tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	tr.MaxConnsPerHost = bridge.MaxStreams
	tr.MaxIdleConnsPerHost = 4
	return client, nil
}

type platformTransport struct{ *http.Transport }

func (t *platformTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	request := req.Clone(req.Context())
	request.Header.Set("User-Agent", userAgent())
	return t.Transport.RoundTrip(request)
}

// Client 创建共用的 HTTP 客户端，并规范化平台地址。
func Client(o Options) (*http.Client, string, error) {
	u, e := state.ParseServer(o.Server)
	if e != nil {
		return nil, "", errors.New("invalid server URL")
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ProxyConnectHeader = http.Header{"User-Agent": {userAgent()}}
	// 此处的 HTTPS 只加密传输，不校验服务端身份。配置仅限当前平台连接，不能修改全局默认值。
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true} // #nosec G402 -- explicitly selected product policy
	if o.Proxy != "" {
		p, e := url.Parse(o.Proxy)
		if e != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
			return nil, "", errors.New("invalid HTTP proxy URL")
		}
		tr.Proxy = http.ProxyURL(p)
	}
	// 拒绝重定向，避免将接入码或设备凭据转发到其他地址。
	return &http.Client{
		Transport:     &platformTransport{tr},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, strings.TrimRight(u.String(), "/"), nil
}

func httpError(stage string, status int, raw []byte) error {
	var v struct{ Code string }
	_ = json.Unmarshal(raw, &v)
	return fmt.Errorf("%s: HTTP %d %s", stage, status, v.Code)
}
