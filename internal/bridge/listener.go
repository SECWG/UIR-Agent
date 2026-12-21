package bridge

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/http"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

func ValidKey(key string) bool { return keyPattern.MatchString(key) }

// Listener 同时只接受一条通过认证的中继连接。TLS 证书临时生成，路由密钥只保存在内存中。
type Listener struct {
	server   *http.Server
	listener net.Listener
	cancel   context.CancelFunc
	done     chan struct{}
	wg       sync.WaitGroup
	mu       sync.Mutex
	closed   bool
}

func Listen(ctx context.Context, address, key, path string, handle func(context.Context, *websocket.Conn)) (*Listener, error) {
	if !ValidKey(key) {
		return nil, errors.New("relay key must be 43 URL-safe characters")
	}
	cert, err := ephemeralCertificate()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", address)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	l := &Listener{listener: ln, cancel: cancel, done: make(chan struct{})}
	var active atomic.Bool
	l.server = &http.Server{ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192,
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			l.mu.Lock()
			if l.closed {
				l.mu.Unlock()
				http.Error(w, "relay closed", 503)
				return
			}
			l.wg.Add(1)
			l.mu.Unlock()
			defer l.wg.Done()
			if r.Method != "GET" || r.URL.Path != path || r.URL.RawQuery != "" {
				http.NotFound(w, r)
				return
			}
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+key)) != 1 {
				http.Error(w, "unauthorized", 401)
				return
			}
			if ctx.Err() != nil || !active.CompareAndSwap(false, true) {
				http.Error(w, "relay already connected", 409)
				return
			}
			defer active.Store(false)
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{Subprotocol}})
			if err != nil {
				return
			}
			defer c.CloseNow()
			if c.Subprotocol() != Subprotocol {
				return
			}
			handle(ctx, c)
		})}
	go func() {
		defer cancel()
		defer close(l.done)
		_ = l.server.Serve(tls.NewListener(ln, l.server.TLSConfig))
	}()
	go func() { <-ctx.Done(); _ = l.server.Close() }()
	return l, nil
}

func (l *Listener) Addr() net.Addr { return l.listener.Addr() }
func (l *Listener) Close() error {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.cancel()
	err := l.server.Close()
	<-l.done
	l.wg.Wait()
	return err
}

func ephemeralCertificate() (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	template := x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "UIR Agent relay"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(1, 0, 0), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, err
}
