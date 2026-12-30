package dnsd

import (
	"context"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"gozar/internal/model"
)

// start serves on a free port of 127.0.0.1 and returns its address and a
// function that stops the server and waits for it.
func (f *fixture) start() (addr string, stop func()) {
	f.t.Helper()
	var socks *sockets
	for range 20 { // the port that is free on UDP may be taken on TCP
		u, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			f.t.Fatal(err)
		}
		addr = u.LocalAddr().String()
		u.Close()
		if socks, err = listen([]string{addr}); err == nil {
			break
		}
	}
	if socks == nil {
		f.t.Fatal("no free port")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.serve(ctx, socks) }()
	stop = func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				f.t.Errorf("Serve returned %v", err)
			}
		case <-time.After(5 * time.Second):
			f.t.Error("Serve did not stop")
		}
		done <- nil
	}
	f.t.Cleanup(stop)
	return addr, stop
}

func TestRealSockets(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	d := f.Add(func(d *model.Domain) { d.Mode = model.ModeNS })
	for _, c := range "abcdefghij" {
		f.Record(d, model.Record{Name: "big", Type: "TXT", Content: strings.Repeat(string(c), 200)})
	}
	addr, stop := f.start()

	udp := &dns.Client{Net: "udp", Timeout: 5 * time.Second}
	m, _, err := udp.Exchange(query("example.com", dns.TypeA), addr)
	if err != nil {
		t.Fatal(err)
	}
	f.wantAnswer(m, edge4)
	if m, _, err = udp.Exchange(query("big.example.com", dns.TypeTXT), addr); err != nil || !m.Truncated {
		t.Fatalf("big answer over UDP: %v\n%v", err, m)
	}

	conn, err := dns.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	for range 2 { // one connection serves several queries
		if err := conn.WriteMsg(query("big.example.com", dns.TypeTXT)); err != nil {
			t.Fatal(err)
		}
		if m, err := conn.ReadMsg(); err != nil || m.Truncated || len(m.Answer) != 10 {
			t.Fatalf("big answer over TCP: %v\n%v", err, m)
		}
	}

	stop() // must not wait for the idle connection to time out
	if _, err := conn.ReadMsg(); err == nil {
		t.Error("connection survived the server")
	}
	if err := func() error { _, err := listen([]string{addr}); return err }(); err != nil {
		t.Errorf("address still in use: %v", err)
	}
}

func TestIdleTCPClientsAreDisconnected(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.idle = 50 * time.Millisecond
	addr, _ := f.start()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte{0}) // half a length prefix
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("read: %v, want EOF", err)
	}
}

func TestTCPConnectionsPerNetworkAreCapped(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.conns = newConnLimiter(10, 2)
	addr, _ := f.start()
	works := func() (net.Conn, bool) {
		conn, err := dns.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		if err := conn.WriteMsg(query("cdn.test.net", dns.TypeA)); err != nil {
			return conn, false
		}
		_, err = conn.ReadMsg()
		return conn, err == nil
	}
	first, ok1 := works()
	second, ok2 := works()
	third, ok3 := works()
	defer second.Close()
	defer third.Close()
	if !ok1 || !ok2 || ok3 {
		t.Fatalf("connections 1-3 worked: %v %v %v", ok1, ok2, ok3)
	}
	first.Close()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		conn, ok := works()
		conn.Close()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("closing a connection did not make room")
		}
	}
}

func TestConnLimiterCapsTheTotal(t *testing.T) {
	t.Parallel()
	l := newConnLimiter(2, 2)
	if !l.acquire(iran) || !l.acquire(germany) || l.acquire(resolver) {
		t.Fatal("total not enforced")
	}
	l.release(iran)
	l.release(germany)
	if l.open != 0 || len(l.nets) != 0 {
		t.Errorf("leaks: %d open, %v", l.open, l.nets)
	}
}

func TestServeReportsAnAddressInUse(t *testing.T) {
	t.Parallel()
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	f := setup(t, nil)
	addr := taken.Addr().String()
	if err := f.Serve(t.Context(), []string{addr}); err == nil {
		t.Fatal("no error")
	}
	u, err := net.ListenPacket("udp", addr)
	if err != nil {
		t.Fatalf("the UDP socket was left open: %v", err)
	}
	u.Close()
}

func TestFloodsAreLimitedPerNetwork(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(func(d *model.Domain) { d.Mode = model.ModeNS })
	var clock time.Duration
	f.rrl = newRateLimiter(10, 20)
	f.rrl.now = func() time.Duration { return clock }

	raw, _ := query("example.com", dns.TypeA).Pack()
	burst := func(n int, net string, tcp bool) (full, truncated, silent int) {
		from := netip.MustParseAddr(net)
		for range n {
			out := f.handle(raw, from, tcp)
			r := new(dns.Msg)
			switch {
			case out == nil:
				silent++
			case r.Unpack(out) != nil:
				t.Fatalf("unreadable answer %x", out)
			case r.Truncated:
				if len(r.Answer) > 0 || len(out) > len(raw) {
					t.Errorf("a slipped answer amplifies: %d bytes for %d", len(out), len(raw))
				}
				truncated++
			default:
				full++
			}
			from = from.Next() // same network, another host
		}
		return
	}
	check := func(what string, n int, net string, tcp bool, want ...int) {
		t.Helper()
		full, truncated, silent := burst(n, net, tcp)
		if got := []int{full, truncated, silent}; !slices.Equal(got, want) {
			t.Errorf("%s: full, truncated, silent = %v, want %v", what, got, want)
		}
	}
	check("flood", 120, "203.0.113.0", false, 20, 50, 50)
	check("another network", 5, "192.0.2.0", false, 5, 0, 0)
	check("flood over IPv6", 40, "2001:db8:5::", false, 20, 10, 10)
	check("TCP from the flooding network", 40, "203.0.113.0", true, 40, 0, 0)
	clock += time.Second
	check("one second later", 20, "203.0.113.0", false, 10, 5, 5)
	clock += time.Hour
	check("an hour later", 30, "203.0.113.0", false, 20, 5, 5)
}

func TestPanicIsAnsweredWithSERVFAIL(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.view.Store(nil)
	if r := f.ask("example.com", dns.TypeA, iran); r.Rcode != dns.RcodeServerFailure {
		t.Errorf("got %v", r)
	}
}

func TestListenAddrs(t *testing.T) {
	t.Parallel()
	got, err := ListenAddrs(" 127.0.0.1:5353, [::1]:53,:53")
	if want := []string{"127.0.0.1:5353", "[::1]:53", ":53"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("got %v, %v", got, err)
	}
	for _, spec := range []string{"", "1.2.3.4", "1.2.3.4:dns", "1.2.3.4:53,", "1.2.3.4:70000"} {
		if got, err := ListenAddrs(spec); err == nil {
			t.Errorf("%q accepted as %v", spec, got)
		}
	}
	got, err = ListenAddrs("auto")
	if err != nil {
		t.Skip("this machine has no network: ", err)
	}
	for _, a := range got {
		ap, err := netip.ParseAddrPort(a)
		if err != nil || ap.Port() != 53 || ap.Addr().IsLoopback() || ap.Addr().IsLinkLocalUnicast() || ap.Addr().IsUnspecified() {
			t.Errorf("auto includes %s (%v)", a, err)
		}
	}
}
