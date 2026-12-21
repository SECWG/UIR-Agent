// Package bridge 通过一条已认证的 WebSocket 连接承载多路平台 HTTP/1 连接。
// 重连时丢弃旧数据流，不重发其中的数据。
package bridge

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	Subprotocol      = "uir.bridge.v1"
	MaxData          = 32 * 1024
	Window           = 256 * 1024
	MaxStreams       = 32
	openFrame   byte = 1
	readyFrame  byte = 2
	dataFrame   byte = 3
	endFrame    byte = 4
	resetFrame  byte = 5
	windowFrame byte = 6
)

type Mux struct {
	ctx     context.Context
	cancel  context.CancelFunc
	ws      *websocket.Conn
	mu      sync.Mutex
	openMu  sync.Mutex
	streams map[uint32]*stream
	next    uint32
	err     error
	done    chan struct{}
	wg      sync.WaitGroup
}

func New(ctx context.Context, ws *websocket.Conn) *Mux {
	ctx, cancel := context.WithCancel(ctx)
	m := &Mux{ctx: ctx, cancel: cancel, ws: ws, streams: make(map[uint32]*stream), next: 1, done: make(chan struct{})}
	ws.SetReadLimit(MaxData + 5)
	m.wg.Add(2)
	go func() { defer m.wg.Done(); m.fail(m.readLoop()) }()
	go func() {
		defer m.wg.Done()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				m.fail(ctx.Err())
				return
			case <-ticker.C:
				ping, stop := context.WithTimeout(ctx, 10*time.Second)
				err := ws.Ping(ping)
				stop()
				if err != nil {
					m.fail(err)
					return
				}
			}
		}
	}()
	return m
}

func (m *Mux) Done() <-chan struct{} { return m.done }
func (m *Mux) Close() error          { m.fail(net.ErrClosed); m.wg.Wait(); return nil }

func (m *Mux) fail(err error) {
	if err == nil {
		err = io.EOF
	}
	m.mu.Lock()
	if m.err != nil {
		m.mu.Unlock()
		return
	}
	m.err = err
	close(m.done)
	for _, s := range m.streams {
		s.err = err
		s.notify()
	}
	m.mu.Unlock()
	m.cancel()
	_ = m.ws.CloseNow()
}

func (m *Mux) send(ctx context.Context, kind byte, id uint32, data []byte) error {
	frame := make([]byte, 5+len(data))
	frame[0] = kind
	binary.BigEndian.PutUint32(frame[1:5], id)
	copy(frame[5:], data)
	writeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := m.ws.Write(writeCtx, websocket.MessageBinary, frame); err != nil {
		m.fail(err)
		return err
	}
	return nil
}

func (m *Mux) Dial(ctx context.Context) (net.Conn, error) {
	// 并发建立连接时，流 ID 的分配顺序必须与 OPEN 帧的发送顺序一致。
	m.openMu.Lock()
	if err := ctx.Err(); err != nil {
		m.openMu.Unlock()
		return nil, err
	}
	m.mu.Lock()
	if m.err != nil {
		err := m.err
		m.mu.Unlock()
		m.openMu.Unlock()
		return nil, err
	}
	if len(m.streams) >= MaxStreams || m.next > ^uint32(0)-2 {
		m.mu.Unlock()
		m.openMu.Unlock()
		return nil, errors.New("relay stream capacity reached")
	}
	s := &stream{mux: m, id: m.next, changed: make(chan struct{}), sendCredit: Window, recvCredit: Window}
	m.next += 2
	m.streams[s.id] = s
	m.mu.Unlock()
	err := m.send(ctx, openFrame, s.id, nil)
	m.openMu.Unlock()
	if err != nil {
		s.Close()
		return nil, err
	}
	for {
		m.mu.Lock()
		ready, err, changed := s.ready, s.err, s.changed
		m.mu.Unlock()
		if err != nil {
			s.Close()
			return nil, err
		}
		if ready {
			return s, nil
		}
		select {
		case <-ctx.Done():
			s.Close()
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

func (m *Mux) readLoop() error {
	for {
		kind, frame, err := m.ws.Read(m.ctx)
		if err != nil {
			return err
		}
		if kind != websocket.MessageBinary || len(frame) < 5 {
			return errors.New("invalid relay frame")
		}
		id := binary.BigEndian.Uint32(frame[1:5])
		op, data := frame[0], frame[5:]
		if id == 0 || id%2 == 0 || op < readyFrame || op > windowFrame ||
			(op == dataFrame && (len(data) == 0 || len(data) > MaxData)) ||
			(op == windowFrame && len(data) != 4) ||
			(op != dataFrame && op != windowFrame && len(data) != 0) {
			return errors.New("invalid relay stream frame")
		}
		m.mu.Lock()
		s := m.streams[id]
		if s == nil {
			// 对端收到 RESET 前可能已经发出数据。
			valid := id < m.next
			m.mu.Unlock()
			if !valid {
				return errors.New("unknown relay stream")
			}
			continue
		}
		valid := true
		switch op {
		case readyFrame:
			valid = !s.ready
			s.ready = true
		case resetFrame:
			s.err = net.ErrClosed
			delete(m.streams, id)
		case endFrame:
			valid = s.ready && !s.eof
			s.eof = true
		case dataFrame:
			valid = s.ready && !s.eof && len(data) <= s.recvCredit
			if valid {
				s.recvCredit -= len(data)
				_, _ = s.buffer.Write(data)
			}
		case windowFrame:
			credit := binary.BigEndian.Uint32(data)
			valid = s.ready && credit > 0 && credit <= uint32(Window-s.sendCredit)
			if valid {
				s.sendCredit += int(credit)
			}
		}
		s.notify()
		m.mu.Unlock()
		if !valid {
			return errors.New("relay flow control violation")
		}
	}
}
