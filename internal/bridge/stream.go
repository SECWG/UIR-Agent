package bridge

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

type stream struct {
	mux                         *Mux
	id                          uint32
	writeMu                     sync.Mutex
	buffer                      bytes.Buffer
	changed                     chan struct{}
	sendCredit, recvCredit      int
	ready, eof                  bool
	err                         error
	readDeadline, writeDeadline time.Time
}

// notify 须在持有 mux.mu 时调用。除 writeMu 用于串行写入外，其余流状态均由 mux.mu 保护。
func (s *stream) notify() { close(s.changed); s.changed = make(chan struct{}) }
func (s *stream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		s.mux.mu.Lock()
		if !s.readDeadline.IsZero() && !time.Now().Before(s.readDeadline) {
			s.mux.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		if s.buffer.Len() > 0 {
			n, _ := s.buffer.Read(p)
			s.recvCredit += n
			s.mux.mu.Unlock()
			var credit [4]byte
			binary.BigEndian.PutUint32(credit[:], uint32(n))
			// 按已读取的字节数补充窗口，无需等待其他流的读取方。
			err := s.mux.send(s.mux.ctx, windowFrame, s.id, credit[:])
			return n, err
		}
		err, eof, changed, deadline := s.err, s.eof, s.changed, s.readDeadline
		s.mux.mu.Unlock()
		if err != nil {
			return 0, err
		}
		if eof {
			return 0, io.EOF
		}
		if err = waitStream(changed, s.mux.done, deadline); err != nil {
			return 0, err
		}
	}
}

func (s *stream) Write(p []byte) (int, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	written := 0
	for len(p) > 0 {
		s.mux.mu.Lock()
		err, deadline, changed := s.err, s.writeDeadline, s.changed
		if err != nil {
			s.mux.mu.Unlock()
			return written, err
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			s.mux.mu.Unlock()
			return written, os.ErrDeadlineExceeded
		}
		n := min(len(p), MaxData, s.sendCredit)
		if n == 0 {
			s.mux.mu.Unlock()
			if err = waitStream(changed, s.mux.done, deadline); err != nil {
				return written, err
			}
			continue
		}
		s.sendCredit -= n
		s.mux.mu.Unlock()
		ctx := s.mux.ctx
		cancel := func() {}
		if !deadline.IsZero() {
			ctx, cancel = context.WithDeadline(ctx, deadline)
		}
		err = s.mux.send(ctx, dataFrame, s.id, p[:n])
		cancel()
		if err != nil {
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

func (s *stream) Close() error {
	s.mux.mu.Lock()
	_, active := s.mux.streams[s.id]
	delete(s.mux.streams, s.id)
	s.err = net.ErrClosed
	s.notify()
	s.mux.mu.Unlock()
	if active {
		return s.mux.send(s.mux.ctx, resetFrame, s.id, nil)
	}
	return nil
}
func (s *stream) SetDeadline(t time.Time) error {
	s.mux.mu.Lock()
	s.readDeadline = t
	s.writeDeadline = t
	s.notify()
	s.mux.mu.Unlock()
	return nil
}
func (s *stream) SetReadDeadline(t time.Time) error {
	s.mux.mu.Lock()
	s.readDeadline = t
	s.notify()
	s.mux.mu.Unlock()
	return nil
}
func (s *stream) SetWriteDeadline(t time.Time) error {
	s.mux.mu.Lock()
	s.writeDeadline = t
	s.notify()
	s.mux.mu.Unlock()
	return nil
}

type bridgeAddr string

func (a bridgeAddr) Network() string   { return "agent-relay" }
func (a bridgeAddr) String() string    { return string(a) }
func (s *stream) LocalAddr() net.Addr  { return bridgeAddr("agent") }
func (s *stream) RemoteAddr() net.Addr { return bridgeAddr("platform") }
func waitStream(changed, done <-chan struct{}, deadline time.Time) error {
	var timer *time.Timer
	var timeout <-chan time.Time
	if !deadline.IsZero() {
		timer = time.NewTimer(time.Until(deadline))
		timeout = timer.C
		defer timer.Stop()
	}
	select {
	case <-changed:
		return nil
	case <-done:
		return net.ErrClosed
	case <-timeout:
		return os.ErrDeadlineExceeded
	}
}
