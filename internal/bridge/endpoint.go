package bridge

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/SECWG/UIR-Agent/internal/protocol"
)

type Config struct{ Connect, Listen, Key string }

func (c Config) Enabled() bool { return c.Connect != "" || c.Listen != "" }
func (c Config) Validate() error {
	if !c.Enabled() {
		if c.Key != "" {
			return errors.New("relay key requires a relay connection")
		}
		return nil
	}
	if c.Connect != "" && c.Listen != "" {
		return errors.New("relay-connect and relay-listen are mutually exclusive")
	}
	if !ValidKey(c.Key) {
		return errors.New("relay key must be 43 URL-safe characters")
	}
	if c.Listen != "" {
		if _, _, err := net.SplitHostPort(c.Listen); err != nil {
			return errors.New("relay-listen requires host:port")
		}
	}
	if c.Connect != "" {
		u, err := url.Parse(c.Connect)
		if err != nil || u.Scheme != "wss" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			len(u.Path) <= len("/v1/agent/bridge/") || u.Path[:len("/v1/agent/bridge/")] != "/v1/agent/bridge/" || !protocol.ValidID(u.Path[len("/v1/agent/bridge/"):]) {
			return errors.New("invalid relay-connect WSS route URL")
		}
	}
	return nil
}

type Endpoint struct {
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	mux      *Mux
	changed  chan struct{}
	listener *Listener
	done     chan struct{}
	address  string
}

func Start(ctx context.Context, c Config, client *http.Client, server string) (*Endpoint, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	u, err := url.Parse(server)
	if err != nil {
		return nil, err
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	e := &Endpoint{ctx: ctx, cancel: cancel, changed: make(chan struct{}), done: make(chan struct{}), address: net.JoinHostPort(u.Hostname(), port)}
	if c.Listen != "" {
		e.listener, err = Listen(ctx, c.Listen, c.Key, "/v1/agent/bridge", e.attach)
		if err != nil {
			cancel()
			return nil, err
		}
		log.Printf("waiting for platform relay on %s", e.listener.Addr())
		close(e.done)
	} else {
		go func() { defer close(e.done); e.connect(c, client) }()
	}
	return e, nil
}

func (e *Endpoint) attach(ctx context.Context, ws *websocket.Conn) {
	m := New(ctx, ws)
	e.mu.Lock()
	e.mux = m
	close(e.changed)
	e.changed = make(chan struct{})
	e.mu.Unlock()
	log.Print("platform relay connected")
	<-m.Done()
	_ = m.Close()
	e.mu.Lock()
	if e.mux == m {
		e.mux = nil
	}
	close(e.changed)
	e.changed = make(chan struct{})
	e.mu.Unlock()
}

func (e *Endpoint) connect(c Config, client *http.Client) {
	delay := time.Second
	for e.ctx.Err() == nil {
		ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
		ws, _, err := websocket.Dial(ctx, c.Connect, &websocket.DialOptions{HTTPClient: client, HTTPHeader: http.Header{"Authorization": {"Bearer " + c.Key}}, Subprotocols: []string{Subprotocol}})
		cancel()
		if err == nil && ws.Subprotocol() == Subprotocol {
			delay = time.Second
			e.attach(e.ctx, ws)
		} else if ws != nil {
			_ = ws.CloseNow()
		}
		timer := time.NewTimer(delay)
		select {
		case <-e.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, 15*time.Second)
	}
}

func (e *Endpoint) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" || address != e.address {
		return nil, errors.New("relay only connects to the configured platform origin")
	}
	for {
		e.mu.Lock()
		m, changed := e.mux, e.changed
		e.mu.Unlock()
		if m != nil {
			return m.Dial(ctx)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-e.ctx.Done():
			return nil, net.ErrClosed
		case <-changed:
		}
	}
}
func (e *Endpoint) Close() error {
	e.cancel()
	if e.listener != nil {
		_ = e.listener.Close()
	}
	<-e.done
	return nil
}
