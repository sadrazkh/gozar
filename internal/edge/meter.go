package edge

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"gozar/internal/engine"
)

// errCut ends a transfer because the quota is used up, or the domain was
// switched off or deleted.
var errCut = errors.New("the domain may not transfer any more")

// buffers are shared by all copies through the edge.
var buffers = bufferPool{sync.Pool{New: func() any { return new([maxChunk]byte) }}}

type bufferPool struct{ p sync.Pool }

func (b *bufferPool) Get() []byte  { return b.p.Get().(*[maxChunk]byte)[:] }
func (b *bufferPool) Put(v []byte) { b.p.Put((*[maxChunk]byte)(v)) }

// meter is the visitor's side of a request. Everything that goes through it is
// counted at once: Runtime.Count costs far less than the system call that moves
// the bytes, so there is nothing to gain from batching, and a quota can never
// be overrun by more than one chunk per transfer. It also applies the speed
// limit and ends transfers that must stop.
//
// It deliberately has no Unwrap method, which would let bytes slip past it.
type meter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	ctx     context.Context
	rt      *engine.Runtime
	speed   *pacer
	country string
	head    bool // a HEAD request: bodies are not sent
	free    bool // our own small pages are sent whatever the limits say
	stall   time.Duration
	idle    time.Duration

	status int
	failed bool         // a write failed, the response is incomplete
	out    atomic.Int64 // bytes sent
	cut    atomic.Bool  // stopped by proceed
}

func (m *meter) count(in, out int) {
	if in|out == 0 {
		return
	}
	m.out.Add(int64(out))
	m.rt.Count(m.country, int64(in), int64(out))
}

// proceed reports whether the transfer may go on.
func (m *meter) proceed() error {
	if m.rt.MustStop() {
		m.cut.Store(true)
		return errCut
	}
	return nil
}

// send moves p through write in chunks.
func (m *meter) send(p []byte, write func([]byte) (int, error)) (n int, err error) {
	for len(p) > 0 && err == nil {
		c := p
		if !m.free {
			if err = m.proceed(); err != nil {
				break
			}
			c = p[:min(len(p), chunk(m.rt.SpeedKbps()))]
			if err = m.speed.wait(m.ctx, len(c), m.rt.SpeedKbps); err != nil {
				break
			}
		}
		var k int
		k, err = write(c)
		m.count(0, k)
		n += k
		p = p[k:]
	}
	return n, err
}

// receive reads from the visitor through read.
func (m *meter) receive(p []byte, read func([]byte) (int, error)) (int, error) {
	if err := m.proceed(); err != nil {
		return 0, err
	}
	n, err := read(p[:min(len(p), chunk(m.rt.SpeedKbps()))])
	m.count(n, 0)
	if perr := m.speed.wait(m.ctx, n, m.rt.SpeedKbps); err == nil {
		err = perr
	}
	return n, err
}

// WriteHeader implements http.ResponseWriter.
func (m *meter) WriteHeader(status int) {
	if m.status != 0 {
		return
	}
	if status >= 200 {
		m.status = status
	}
	m.count(0, headerSize(m.Header())+len("HTTP/1.1 200 OK\r\nDate: Mon, 02 Jan 2006 15:04:05 GMT\r\n\r\n"))
	m.ResponseWriter.WriteHeader(status)
}

// Write implements http.ResponseWriter.
func (m *meter) Write(p []byte) (int, error) {
	if m.status == 0 {
		m.WriteHeader(http.StatusOK)
	}
	if m.head {
		return len(p), nil
	}
	n, err := m.send(p, func(c []byte) (n int, err error) {
		m.timed(func() { n, err = m.ResponseWriter.Write(c) })
		return n, err
	})
	if err != nil {
		m.failed = true
	}
	return n, err
}

// ReadFrom lets io.Copy use a pooled buffer.
func (m *meter) ReadFrom(r io.Reader) (int64, error) {
	buf := buffers.Get()
	defer buffers.Put(buf)
	return io.CopyBuffer(struct{ io.Writer }{m}, struct{ io.Reader }{r}, buf)
}

// FlushError is what http.ResponseController calls to flush.
func (m *meter) FlushError() (err error) {
	if m.status == 0 {
		m.WriteHeader(http.StatusOK)
	}
	m.timed(func() { err = m.rc.Flush() })
	return err
}

// timed runs a write that fails when the visitor takes nothing for too long.
// The deadline has to go again, because HTTP/2 enforces it between writes too.
func (m *meter) timed(write func()) {
	m.rc.SetWriteDeadline(time.Now().Add(m.stall))
	write()
	m.rc.SetWriteDeadline(time.Time{})
}

// Hijack hands a connection that switches protocols to the reverse proxy,
// still metered.
func (m *meter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	raw, rw, err := m.rc.Hijack()
	if err != nil {
		return nil, nil, err
	}
	m.status = http.StatusSwitchingProtocols
	early, _ := rw.Reader.Peek(rw.Reader.Buffered())
	c := &conn{Conn: raw, m: m, early: append([]byte(nil), early...)}
	c.touch()
	return c, bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c)), nil
}

// conn is a visitor's upgraded connection, e.g. a WebSocket.
type conn struct {
	net.Conn
	m     *meter
	early []byte // sent by the visitor before the switch
	last  atomic.Int64
}

func (c *conn) touch()               { c.last.Store(time.Now().UnixNano()) }
func (c *conn) idleSince() time.Time { return time.Unix(0, c.last.Load()) }

func (c *conn) Read(p []byte) (int, error) {
	return c.m.receive(p, func(p []byte) (int, error) {
		if len(c.early) > 0 {
			n := copy(p, c.early)
			c.early = c.early[n:]
			return n, nil
		}
		for {
			c.Conn.SetReadDeadline(c.idleSince().Add(c.m.idle))
			n, err := c.Conn.Read(p)
			if n == 0 && errors.Is(err, os.ErrDeadlineExceeded) && time.Since(c.idleSince()) < c.m.idle {
				continue // busy in the other direction
			}
			c.touch()
			return n, err
		}
	})
}

func (c *conn) Write(p []byte) (int, error) {
	return c.m.send(p, func(p []byte) (int, error) {
		c.Conn.SetWriteDeadline(time.Now().Add(c.m.stall))
		n, err := c.Conn.Write(p)
		c.touch()
		return n, err
	})
}

func (c *conn) CloseWrite() error { return closeWrite(c.Conn) }

// body reads a request body under a deadline that moves along while data keeps
// arriving. The caller sets the first deadline.
//
// Close does not wait for a visitor who has stopped sending, and nothing
// touches the ResponseController after it: the proxy's transport may still be
// reading when the handler has already returned.
type body struct {
	src   io.Reader
	rc    *http.ResponseController
	stall time.Duration

	mu      sync.Mutex
	until   time.Time
	reading bool
	closed  bool
}

func (b *body) Read(p []byte) (int, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return 0, http.ErrBodyReadAfterClose
	}
	b.reading = true
	if next := time.Now().Add(b.stall); next.Sub(b.until) > b.stall/8 {
		b.until = next
		b.rc.SetReadDeadline(next)
	}
	b.mu.Unlock()

	n, err := b.src.Read(p)

	b.mu.Lock()
	defer b.mu.Unlock()
	b.reading = false
	if err == io.EOF && !b.closed {
		// From here on net/http watches the connection for the visitor
		// leaving, and would take a timeout for that.
		b.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

func (b *body) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.closed && b.reading {
		b.rc.SetReadDeadline(time.Now().Add(-time.Second))
	}
	b.closed = true
	return nil
}

// upload is a metered request body.
type upload struct {
	*body
	m   *meter
	eof func() // called at the end, before the reader learns of it; may be nil
}

// visitorError marks a failure on the visitor's side of the proxy.
type visitorError struct{ error }

func (e visitorError) Unwrap() error { return e.error }

func (u *upload) Read(p []byte) (int, error) {
	n, err := u.m.receive(p, u.body.Read)
	switch {
	case err == io.EOF:
		if u.eof != nil {
			u.eof()
		}
	case err != nil:
		err = visitorError{err}
	}
	return n, err
}

// headerSize estimates the size of a header on the wire.
func headerSize(h http.Header) int {
	n := 0
	for k, vv := range h {
		for _, v := range vv {
			n += len(k) + len(v) + len(": \r\n")
		}
	}
	return n
}
