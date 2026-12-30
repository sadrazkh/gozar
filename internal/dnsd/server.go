// Package dnsd is the authoritative DNS server. It answers for the edge zone
// and for the zones customers delegate to it, sending each visitor to the edge
// or to the origin as the domain's policy decides. It never recurses.
package dnsd

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"

	"gozar/internal/engine"
)

const (
	headerSize = 12
	maxQuery   = 4096 // no sane query comes close

	udpWorkers  = 16 // per socket
	tcpConns    = 1024
	tcpPerNet   = 32
	tcpQueries  = 128 // per connection
	tcpIdle     = 8 * time.Second
	maxUDPFails = 100
)

// Server answers DNS queries from the engine's configuration.
type Server struct {
	engine *engine.Engine
	log    *slog.Logger
	view   atomic.Pointer[view]
	rrl    *rateLimiter
	conns  *connLimiter
	idle   time.Duration
}

// New compiles the current configuration and follows its changes.
func New(e *engine.Engine, log *slog.Logger) *Server {
	s := &Server{engine: e, log: log, idle: tcpIdle,
		rrl: newRateLimiter(rrlRate, rrlBurst), conns: newConnLimiter(tcpConns, tcpPerNet)}
	e.OnReload(func(snap *engine.Snapshot) {
		var previous uint32
		if v := s.view.Load(); v != nil {
			previous = v.serial
		}
		s.view.Store(compile(snap, previous, e.Now(), log))
	})
	// Unless a reload got in first.
	s.view.CompareAndSwap(nil, compile(e.Snapshot(), 0, e.Now(), log))
	return s
}

// ListenAddrs turns the configured listen address into a list for Serve. auto
// means port 53 of every address of this machine except loopback ones:
// systemd-resolved occupies 127.0.0.53:53, so binding the wildcard address
// fails on many distributions. Addresses where another DNS server already
// answers, like libvirt's on its bridge, are left out.
func ListenAddrs(spec string) ([]string, error) {
	if strings.TrimSpace(spec) == "auto" {
		all, err := machineAddrs()
		if err != nil {
			return nil, err
		}
		if free := slices.DeleteFunc(slices.Clone(all), taken); len(free) > 0 {
			return free, nil
		}
		return all, nil // Serve will say what is wrong
	}
	var out []string
	for _, a := range strings.Split(spec, ",") {
		a = strings.TrimSpace(a)
		_, port, err := net.SplitHostPort(a)
		if err != nil {
			return nil, fmt.Errorf("dns listen address %q: %w", a, err)
		}
		if _, err := strconv.ParseUint(port, 10, 16); err != nil {
			return nil, fmt.Errorf("dns listen address %q: bad port", a)
		}
		out = append(out, a)
	}
	return out, nil
}

func taken(addr string) bool {
	c, err := net.ListenPacket("udp", addr)
	if err != nil {
		return true
	}
	c.Close()
	return false
}

func machineAddrs() ([]string, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, i := range interfaces {
		if i.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue // it has just gone away
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.IsLoopback() || n.IP.IsLinkLocalUnicast() {
				continue
			}
			if hp := net.JoinHostPort(n.IP.String(), "53"); !slices.Contains(out, hp) {
				out = append(out, hp)
			}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no network address to serve DNS on")
	}
	return out, nil
}

// Serve answers on UDP and TCP on every address until ctx ends, then returns
// nil. When an address cannot be used it stops the others and returns why.
func (s *Server) Serve(ctx context.Context, addrs []string) error {
	socks, err := listen(addrs)
	if err != nil {
		return fmt.Errorf("dns server: %w", err)
	}
	s.log.Info("dns server listening", "addrs", addrs)
	return s.serve(ctx, socks)
}

type sockets struct {
	udp []*net.UDPConn
	tcp []net.Listener
}

func listen(addrs []string) (*sockets, error) {
	socks := &sockets{}
	for _, a := range addrs {
		u, err := net.ListenPacket("udp", a)
		if err != nil {
			socks.close()
			return nil, err
		}
		socks.udp = append(socks.udp, u.(*net.UDPConn))
		t, err := net.Listen("tcp", a)
		if err != nil {
			socks.close()
			return nil, err
		}
		socks.tcp = append(socks.tcp, t)
	}
	return socks, nil
}

func (s *sockets) close() {
	for _, u := range s.udp {
		u.Close()
	}
	for _, t := range s.tcp {
		t.Close()
	}
}

func (s *Server) serve(ctx context.Context, socks *sockets) error {
	defer socks.close()
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	var wg sync.WaitGroup
	failed := make(chan error, 1)
	run := func(loop func() error) {
		wg.Go(func() {
			if err := loop(); err != nil {
				select {
				case failed <- err:
				default:
				}
			}
		})
	}
	for _, u := range socks.udp {
		// Without the destination address an answer from a wildcard socket could
		// leave with another source address. Windows does not support it.
		_ = ipv4.NewPacketConn(u).SetControlMessage(ipv4.FlagDst, true)
		_ = ipv6.NewPacketConn(u).SetControlMessage(ipv6.FlagDst, true)
		for range udpWorkers {
			run(func() error { return s.serveUDP(ctx, u) })
		}
	}
	for _, t := range socks.tcp {
		run(func() error { return s.serveTCP(ctx, t) })
	}

	var err error
	select {
	case <-ctx.Done():
	case err = <-failed:
		stop()
	}
	for _, u := range socks.udp {
		u.SetReadDeadline(time.Now()) // answers in progress still go out
	}
	for _, t := range socks.tcp {
		t.Close()
	}
	wg.Wait()
	return err
}

// serveUDP is one worker of a socket. A fixed number of them, instead of a
// goroutine per packet, leaves a flood in the socket buffer, where the kernel
// drops it.
func (s *Server) serveUDP(ctx context.Context, conn *net.UDPConn) error {
	buf := make([]byte, maxQuery)
	fails := 0
	for {
		n, session, err := dns.ReadFromSessionUDP(conn, buf)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			// One bad packet or an ICMP error is no reason to stop, an endless
			// row of errors is.
			if fails++; fails >= maxUDPFails {
				return err
			}
			time.Sleep(time.Millisecond)
			continue
		}
		fails = 0
		if out := s.handle(buf[:n], addrOf(session.RemoteAddr()), false); out != nil {
			// Nobody to report a failure to: the client asks again.
			_, _ = dns.WriteToSessionUDP(conn, out, session)
		}
	}
}

func (s *Server) serveTCP(ctx context.Context, l net.Listener) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		conn, err := l.Accept()
		if ctx.Err() != nil {
			if err == nil {
				conn.Close()
			}
			return nil
		}
		if errors.Is(err, net.ErrClosed) {
			return err
		}
		if err != nil {
			// Usually out of file descriptors, which passes.
			s.log.Warn("dns: accepting a TCP connection failed", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		from := addrOf(conn.RemoteAddr())
		if !s.conns.acquire(from) {
			conn.Close()
			continue
		}
		wg.Go(func() {
			defer s.conns.release(from)
			defer conn.Close()
			s.serveConn(ctx, conn, from)
		})
	}
}

// serveConn answers the queries of one connection in order. The deadline covers
// reading a query and writing its answer, so slow clients lose the connection.
func (s *Server) serveConn(ctx context.Context, conn net.Conn, from netip.Addr) {
	defer context.AfterFunc(ctx, func() { conn.SetReadDeadline(time.Now()) })()
	buf := make([]byte, maxQuery)
	for range tcpQueries {
		conn.SetDeadline(time.Now().Add(s.idle))
		if ctx.Err() != nil { // the deadline set by AfterFunc was overwritten
			return
		}
		if _, err := io.ReadFull(conn, buf[:2]); err != nil {
			return
		}
		n := int(binary.BigEndian.Uint16(buf))
		if n > len(buf) {
			return
		}
		if _, err := io.ReadFull(conn, buf[:n]); err != nil {
			return
		}
		out := s.handle(buf[:n], from, true)
		if out == nil {
			return
		}
		out = append(binary.BigEndian.AppendUint16(make([]byte, 0, 2+len(out)), uint16(len(out))), out...)
		if _, err := conn.Write(out); err != nil {
			return
		}
	}
}

func addrOf(a net.Addr) netip.Addr {
	if ap, ok := a.(interface{ AddrPort() netip.AddrPort }); ok {
		return ap.AddrPort().Addr().Unmap().WithZone("")
	}
	return netip.Addr{}
}

// handle answers one packet; nil means stay silent.
func (s *Server) handle(raw []byte, from netip.Addr, tcp bool) (out []byte) {
	// Answering answers would let two servers talk to each other forever.
	if len(raw) < headerSize || raw[2]&0x80 != 0 {
		return nil
	}
	verdict := pass
	if !tcp { // TCP sources cannot be forged
		verdict = s.rrl.check(from)
	}
	if verdict == drop {
		return nil
	}
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("dns: panic while answering", "panic", p, "stack", string(debug.Stack()))
			out = failure(raw, dns.RcodeServerFailure)
		}
	}()

	req := new(dns.Msg)
	if err := req.Unpack(raw); err != nil {
		return failure(raw, dns.RcodeFormatError)
	}
	m := new(dns.Msg)
	if verdict == slip {
		m.SetReply(req).Truncated = true
		if req.IsEdns0() != nil {
			m.SetEdns0(maxUDP, false)
		}
	} else {
		m = s.ReplyFor(req, from, tcp)
	}
	out, err := m.Pack()
	if err != nil {
		s.log.Error("dns: answer cannot be encoded", "question", req.Question, "err", err)
		return failure(raw, dns.RcodeServerFailure)
	}
	return out
}

// failure is a bare header, for when there is nothing better to send.
func failure(raw []byte, rcode byte) []byte {
	out := make([]byte, headerSize)
	copy(out, raw[:2])
	out[2] = 0x80 | raw[2]&0x79 // QR, and the client's opcode and RD
	out[3] = rcode
	return out
}
