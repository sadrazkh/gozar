package checker

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"gozar/internal/engine"
	"gozar/internal/model"
	"gozar/internal/store"
	"gozar/internal/testkit"
)

// publicDNS is a resolver on loopback with fixed answers.
type publicDNS struct {
	addr string
	mu   sync.Mutex
	rrs  map[string][]string // "name TYPE" -> records; missing = NXDOMAIN, empty = no data
	refs map[string][]string // name -> the NS records it is referred to
	mode string              // "" | silent | servfail | truncate (over UDP)
	n    atomic.Int64
}

func newDNS(t *testing.T) *publicDNS {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &publicDNS{addr: pc.LocalAddr().String(), rrs: map[string][]string{}}
	l, err := net.Listen("tcp", p.addr)
	if err != nil {
		t.Skip("the TCP port is taken: ", err)
	}
	for _, s := range []*dns.Server{{PacketConn: pc, Handler: p}, {Listener: l, Handler: p}} {
		started := make(chan struct{})
		s.NotifyStartedFunc = func() { close(started) }
		go func() { _ = s.ActivateAndServe() }()
		<-started
		t.Cleanup(func() { _ = s.Shutdown() })
	}
	return p
}

func (p *publicDNS) ServeDNS(w dns.ResponseWriter, r *dns.Msg) {
	p.n.Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	m := new(dns.Msg).SetReply(r)
	q := r.Question[0]
	rrs, ok := p.rrs[strings.TrimSuffix(q.Name, ".")+" "+dns.TypeToString[q.Qtype]]
	if !ok {
		m.Rcode = dns.RcodeNameError
	}
	for _, s := range p.refs[strings.TrimSuffix(q.Name, ".")] {
		rr, err := dns.NewRR(s)
		if err != nil {
			panic(err)
		}
		m.Rcode, m.Ns = dns.RcodeSuccess, append(m.Ns, rr)
	}
	for _, s := range rrs {
		rr, err := dns.NewRR(s)
		if err != nil {
			panic(err)
		}
		m.Answer = append(m.Answer, rr)
	}
	_, udp := w.LocalAddr().(*net.UDPAddr)
	switch p.mode {
	case "silent":
		return
	case "servfail":
		m.Rcode, m.Answer = dns.RcodeServerFailure, nil
	case "truncate":
		if udp {
			m.Truncated, m.Answer = true, nil
		}
	}
	_ = w.WriteMsg(m)
}

func (p *publicDNS) set(mode string, rrs map[string][]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = mode
	for k, v := range rrs {
		if v == nil {
			delete(p.rrs, k)
			continue
		}
		p.rrs[k] = v
	}
}

type fixture struct {
	*testkit.Kit
	*Checker
	dns *publicDNS
}

func setup(t *testing.T, edit func(*model.Settings)) *fixture {
	t.Helper()
	t.Parallel()
	k := testkit.New(t, edit)
	f := &fixture{Kit: k, Checker: New(k.Engine, slog.New(slog.DiscardHandler)), dns: newDNS(t)}
	f.servers = []string{f.dns.addr}
	f.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
		return nil, &net.DNSError{Err: "no such host", IsNotFound: true}
	}
	f.dial = func(context.Context, []netip.Addr, int) error { return nil }
	return f
}

func (f *fixture) check(d *engine.DomainState) model.DNSStatus {
	f.T.Helper()
	st, err := f.CheckNow(context.Background(), d.ID)
	if err != nil {
		f.T.Fatal(err)
	}
	return st
}

func eventually(t testing.TB, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never happened: " + what)
		}
	}
}

func a(ip string) []string { return []string{"example.com. 60 IN A " + ip} }

// ---- what counts as pointing here

func TestAddressMode(t *testing.T) {
	const edge4, edge6 = "example.com. 60 IN A 198.51.100.1", "example.com. 60 IN AAAA 2001:db8::1"
	for _, c := range []struct {
		name          string
		v4, v6        []string
		state, reason string
	}{
		{"both edge addresses", []string{edge4}, []string{edge6}, "ok", ""},
		{"IPv4 only", []string{edge4}, []string{}, "ok", ""},
		{"origin", a("9.9.9.9"), []string{}, "wrong", ""},
		{"edge and origin", append(a("9.9.9.9"), edge4), []string{}, "partial", ""},
		{"IPv6 still at the origin", []string{edge4}, []string{"example.com. 60 IN AAAA 2a00::1"}, "partial", ""},
		{"no records", []string{}, []string{}, "wrong", errNoAnswer},
		{"unregistered", nil, nil, "wrong", errNXDomain},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := setup(t, nil)
			d := f.Add(nil)
			f.dns.set("", map[string][]string{"example.com A": c.v4, "example.com AAAA": c.v6})
			st := f.check(d)
			if st.State != c.state || st.Hosts[0].Error != c.reason || st.CheckedAt == 0 {
				t.Errorf("got %+v", st)
			}
			if ok := f.HostOK(d.ID, "example.com"); ok != (c.state == "ok") {
				t.Errorf("HostOK = %v", ok)
			}
		})
	}
}

func TestCNAMEModeLooksAtTheChainNotTheAddress(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(func(d *model.Domain) {
		d.Name, d.Mode, d.Slug, d.Aliases = "www.example.com", model.ModeCNAME, "abc", []string{"img.example.com", "old.example.com"}
	})
	f.dns.set("", map[string][]string{
		// The resolver is abroad, so our own DNS sent it to the origin.
		"www.example.com A": {"www.example.com. 60 IN CNAME ABC.cdn.test.net.", "abc.cdn.test.net. 60 IN A 9.9.9.9"},
		"img.example.com A": {"img.example.com. 60 IN CNAME www.example.com.", "www.example.com. 60 IN CNAME abc.cdn.test.net.", "abc.cdn.test.net. 60 IN A 198.51.100.1"},
		// The edge's address without our name in between is not steered by country.
		"old.example.com A": {"old.example.com. 60 IN A 198.51.100.1"},
	})
	st := f.check(d)
	if st.State != "partial" || !f.HostOK(d.ID, "www.example.com") || !f.HostOK(d.ID, "img.example.com") || f.HostOK(d.ID, "old.example.com") {
		t.Errorf("got %+v", st)
	}
}

func TestNSModeNeedsTheWholeDelegation(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(func(d *model.Domain) { d.Mode = model.ModeNS; d.Aliases = []string{"www.example.com"} })
	f.Record(d, model.Record{Name: "api", Type: "A", Content: "9.9.9.8", Proxied: true})
	ns := func(names ...string) map[string][]string {
		var rrs []string
		for _, n := range names {
			rrs = append(rrs, "example.com. 60 IN NS "+n+".")
		}
		return map[string][]string{"example.com NS": rrs}
	}
	for _, c := range []struct {
		names []string
		state string
	}{
		{[]string{"ns1.cdn.test.net", "NS2.cdn.test.net"}, "ok"},
		{[]string{"ns1.cdn.test.net", "ns.registrar.net"}, "partial"},
		{[]string{"ns.registrar.net"}, "wrong"},
	} {
		f.dns.set("", ns(c.names...))
		st := f.check(d)
		if st.State != c.state || len(st.Hosts) != 3 {
			t.Errorf("%v: %+v", c.names, st)
		}
		for _, h := range []string{"example.com", "www.example.com", "api.example.com"} {
			if f.HostOK(d.ID, h) != (c.state == "ok") {
				t.Errorf("%v: HostOK(%s) is wrong", c.names, h)
			}
		}
	}
}

// ---- resolvers

func TestResolverFailuresDoNotUnpointADomain(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(nil)
	changes := 0
	f.OnChange(func() { changes++ })
	f.dns.set("", map[string][]string{"example.com A": a("198.51.100.1"), "example.com AAAA": {}})
	f.check(d)
	f.dns.set("servfail", nil)
	st := f.check(d)
	if !f.HostOK(d.ID, "example.com") || st.State != "ok" || st.Hosts[0].Error != errServfail || len(st.Hosts[0].Found) != 1 {
		t.Errorf("got %+v", st)
	}
	if changes != 1 {
		t.Errorf("%d changes reported, want 1", changes)
	}
	f.dns.set("", map[string][]string{"example.com A": a("9.9.9.9")})
	if f.check(d); f.HostOK(d.ID, "example.com") || changes != 2 {
		t.Error("a real change was not noticed")
	}
}

func TestTheNextResolverIsAskedOnFailure(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(nil)
	broken, truncating := newDNS(t), f.dns
	broken.set("servfail", nil)
	truncating.set("truncate", map[string][]string{"example.com A": a("198.51.100.1"), "example.com AAAA": {}})
	f.servers = []string{broken.addr, truncating.addr}
	if st := f.check(d); st.State != "ok" {
		t.Errorf("got %+v", st)
	}
	// Where foreign resolvers are blocked, waiting for them once is enough.
	asked := broken.n.Load()
	if f.check(d); broken.n.Load() != asked {
		t.Error("the resolver that answered last must be asked first")
	}
}

func TestSilentResolversAreATimeout(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(nil)
	f.dns.set("silent", nil)
	if st := f.check(d); st.State != "error" || st.Hosts[0].Error != errTimeout {
		t.Errorf("got %+v", st)
	}
}

// ---- schedule

func TestRunPicksUpChangesAndReportsThem(t *testing.T) {
	f := setup(t, nil)
	f.tick, f.settled, f.unsettled = time.Hour, time.Hour, time.Hour // only reloads wake it
	var changes atomic.Int64
	f.OnChange(func() { changes.Add(1) })
	f.dns.set("", map[string][]string{
		"example.com A": a("198.51.100.1"), "example.com AAAA": {},
		"www.example.com A": {"www.example.com. 60 IN A 198.51.100.1"}, "www.example.com AAAA": {},
		"cdn.test.net A": {"cdn.test.net. 60 IN A 198.51.100.1"}, "cdn.test.net AAAA": {},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	d := f.Add(nil)
	eventually(t, "a new domain is checked", func() bool { return f.HostOK(d.ID, "example.com") })
	f.Update(d.ID, func(d *model.Domain) { d.Aliases = []string{"www.example.com"} })
	if !f.HostOK(d.ID, "example.com") {
		t.Error("adding an alias lost what was known")
	}
	eventually(t, "a new alias is checked", func() bool { return f.HostOK(d.ID, "www.example.com") })
	eventually(t, "the server's own zone is checked", func() bool { return f.HostOK(model.ServerID, "cdn.test.net") })

	n, asked := changes.Load(), f.dns.n.Load()
	f.Update(d.ID, func(d *model.Domain) { d.Note = "irrelevant" })
	time.Sleep(20 * time.Millisecond)
	if changes.Load() != n || f.dns.n.Load() != asked {
		t.Error("an unrelated change caused checks")
	}

	// Under the new mode the A record proves nothing.
	f.Update(d.ID, func(d *model.Domain) { d.Mode = model.ModeCNAME })
	eventually(t, "results of the old mode are dropped", func() bool {
		return !f.HostOK(d.ID, "example.com") && f.DNSStatus(d.ID).State == "wrong"
	})
	if changes.Load() == n {
		t.Error("the drop was not reported")
	}
}

func TestUnsettledDomainsAreRecheckedSoon(t *testing.T) {
	f := setup(t, nil)
	f.tick, f.unsettled = time.Millisecond, 10*time.Millisecond
	d := f.Add(nil)
	f.dns.set("", map[string][]string{"example.com A": a("9.9.9.9"), "example.com AAAA": {},
		"cdn.test.net A": {"cdn.test.net. 60 IN A 198.51.100.1"}, "cdn.test.net AAAA": {}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.Run(ctx)
	eventually(t, "the first check", func() bool { return f.DNSStatus(d.ID).State == "wrong" })
	f.dns.set("", map[string][]string{"example.com A": a("198.51.100.1")})
	eventually(t, "the customer's fix is noticed", func() bool { return f.HostOK(d.ID, "example.com") })
	time.Sleep(20 * time.Millisecond) // one that ran already may still be answered
	n := f.dns.n.Load()
	time.Sleep(50 * time.Millisecond)
	if f.dns.n.Load() != n {
		t.Error("a settled domain is still checked often")
	}
}

func TestTheServersOwnNames(t *testing.T) {
	f := setup(t, func(s *model.Settings) { s.PanelHost = "panel.test.net" })
	var changes atomic.Int64
	f.OnChange(func() { changes.Add(1) })
	check := func() model.DNSStatus {
		t.Helper()
		st, err := f.CheckNow(context.Background(), model.ServerID)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := check()
	if st.State != "wrong" || len(st.Hosts) != 2 || st.Hosts[0].Host != "panel.test.net" || st.Hosts[0].Error != errNXDomain ||
		st.Hosts[1].Host != "cdn.test.net" || f.HostOK(model.ServerID, "panel.test.net") || changes.Load() != 0 {
		t.Errorf("without records: %+v", st)
	}

	f.dns.set("", map[string][]string{"panel.test.net A": {"panel.test.net. 60 IN A 9.9.9.9"}, "panel.test.net AAAA": {}})
	if st = check(); st.Hosts[0].OK || !f.HostOK(model.ServerID, "panel.test.net") || changes.Load() != 1 {
		t.Errorf("behind a proxy the panel can still get a certificate: %+v", st)
	}
	f.dns.set("", map[string][]string{"panel.test.net A": {"panel.test.net. 60 IN A 198.51.100.1"}})
	if st = check(); !st.Hosts[0].OK || st.Hosts[1].OK {
		t.Errorf("with the panel's record: %+v", st)
	}
	f.dns.set("", map[string][]string{"cdn.test.net A": {"cdn.test.net. 60 IN A 198.51.100.1"}, "cdn.test.net AAAA": {}})
	if st = check(); st.State != "ok" || !st.Hosts[0].OK || !st.Hosts[1].OK {
		t.Errorf("with all records: %+v", st)
	}
}

func TestResolversAreNotAskedForANameThatDoesNotExistYet(t *testing.T) {
	f := setup(t, func(s *model.Settings) { s.PanelHost = "panel.edge.test.net" })
	owner := newDNS(t) // of test.net and edge.test.net
	_, f.nsPort, _ = net.SplitHostPort(owner.addr)
	f.dns.set("", map[string][]string{"test.net NS": {"test.net. 60 IN NS ns.registrar.net."},
		"ns.registrar.net A": {"ns.registrar.net. 60 IN A 127.0.0.1"}})
	check := func() (panel, zone model.DNSHost) {
		t.Helper()
		st, err := f.CheckNow(context.Background(), model.ServerID)
		if err != nil || len(st.Hosts) != 2 {
			t.Fatal(st, err)
		}
		return st.Hosts[0], st.Hosts[1]
	}
	if p, z := check(); p.Error != errNXDomain || z.Error != errNXDomain {
		t.Errorf("before: %+v, %+v", p, z)
	}
	if n := f.dns.n.Load(); n != 4 {
		t.Errorf("the resolvers got %d questions, want only those for the name servers", n)
	}

	// The glue is there but the delegation is not.
	owner.set("", map[string][]string{"cdn.test.net A": {}})
	if _, z := check(); z.Error != errNoAnswer {
		t.Errorf("half done: %+v", z)
	}

	// The zone is delegated here, and the panel's name lies in one that is
	// delegated elsewhere.
	owner.mu.Lock()
	owner.refs = map[string][]string{"cdn.test.net": {"cdn.test.net. 60 IN NS ns1.cdn.test.net."}}
	owner.mu.Unlock()
	f.dns.set("", map[string][]string{"cdn.test.net A": {"cdn.test.net. 60 IN A 198.51.100.1"}, "cdn.test.net AAAA": {}})
	if _, z := check(); !z.OK {
		t.Errorf("delegated: %+v", z)
	}
	owner.mu.Lock()
	owner.refs["panel.edge.test.net"] = []string{"edge.test.net. 60 IN NS ns.silent.net."}
	owner.mu.Unlock()
	f.dns.set("", map[string][]string{"panel.edge.test.net A": {"panel.edge.test.net. 60 IN A 198.51.100.1"}, "panel.edge.test.net AAAA": {}})
	if p, _ := check(); !p.OK {
		t.Errorf("when nobody in charge can be reached the resolvers decide: %+v", p)
	}
}

func TestUnknownDomain(t *testing.T) {
	f := setup(t, nil)
	if _, err := f.CheckNow(context.Background(), 42); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("err = %v", err)
	}
	if st := f.DNSStatus(42); st.State != "unknown" || st.Hosts == nil {
		t.Errorf("got %+v", st)
	}
}

// ---- origins

func (f *fixture) health(t *testing.T, addr string, port int) model.OriginHealth {
	t.Helper()
	h, ok := f.Health.Get(addr, port)
	if !ok {
		t.Fatalf("%s:%d was never checked", addr, port)
	}
	return h
}

func TestOneFailureIsNotYetDown(t *testing.T) {
	f := setup(t, nil)
	d := f.Add(nil)
	o := origins(f.Snapshot(), d)[0]
	var err error
	f.dial = func(context.Context, []netip.Addr, int) error { return err }
	refused := &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
	for i, c := range []struct {
		err error
		up  bool
	}{{refused, true}, {nil, true}, {refused, true}, {refused, false}, {refused, false}, {nil, true}} {
		err = c.err
		f.checkOrigin(context.Background(), o)
		h := f.health(t, "9.9.9.9", 80)
		if h.Up != c.up || (h.Error == "") != (c.err == nil) || h.CheckedAt == 0 || (h.LatencyMS > 0) != (c.err == nil) {
			t.Errorf("step %d: %+v", i, h)
		}
	}
	err = refused
	if f.check(d); f.health(t, "9.9.9.9", 80).Up {
		t.Error("CheckNow does not report a dead origin")
	}
}

func TestOnlyPublicAddressesOfOriginsAreKept(t *testing.T) {
	f := setup(t, func(s *model.Settings) { s.AllowPrivateOrigins = false })
	f.Add(func(d *model.Domain) { d.Origins = []model.Origin{{Addr: "origin.example.net", Port: 8080}} })
	o := origin{"origin.example.net", 8080}
	answer := func(ips ...string) {
		f.lookupIP = func(context.Context, string) ([]netip.Addr, error) {
			var out []netip.Addr
			for _, ip := range ips {
				out = append(out, netip.MustParseAddr(ip))
			}
			return out, nil
		}
	}
	answer("::ffff:9.9.9.9", "10.0.0.1", "198.51.100.1", "2a00::1", "169.254.169.254", "9.9.9.9")
	f.checkOrigin(context.Background(), o)
	if h := f.health(t, o.addr, o.port); !slices.Equal(h.IPs, []string{"9.9.9.9", "2a00::1"}) || !h.Up {
		t.Errorf("got %+v", h)
	}

	// The last good answer outlives a resolver outage ...
	f.lookupIP = func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("outage") }
	f.checkOrigin(context.Background(), o)
	if h := f.health(t, o.addr, o.port); len(h.IPs) != 2 || !h.Up || h.Error != errResolve {
		t.Errorf("after an outage: %+v", h)
	}

	// ... but not a new one, even if we may not use that.
	answer("127.0.0.1")
	f.dial = func(context.Context, []netip.Addr, int) error { t.Error("connected to a private address"); return nil }
	for range failuresToDown {
		f.checkOrigin(context.Background(), o)
	}
	if h := f.health(t, o.addr, o.port); len(h.IPs) != 0 || h.Up || h.Error != errPrivate {
		t.Errorf("private: %+v", h)
	}
	answer("198.51.100.1")
	f.checkOrigin(context.Background(), o)
	if h := f.health(t, o.addr, o.port); h.Up || h.Error != errEdge {
		t.Errorf("edge: %+v", h)
	}
}

func TestOriginsAreWatchedWhereTheyMatter(t *testing.T) {
	f := setup(t, nil)
	f.lookupIP = func(_ context.Context, h string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("9.9.9.7")}, nil
	}
	f.originEvery, f.tick = time.Hour, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go f.Run(ctx)

	zone := f.Add(func(d *model.Domain) {
		d.Mode, d.OriginScheme, d.Origins = model.ModeNS, "https", []model.Origin{{Addr: "origin.example.net"}}
	})
	f.Record(zone, model.Record{Name: "api", Type: "A", Content: "9.9.9.8", Proxied: true})
	gone := f.Add(func(d *model.Domain) { d.Name, d.Origins = "gone.org", []model.Origin{{Addr: "9.9.9.1", Port: 81}} })
	known := func(addr string, port int) bool { _, ok := f.Health.Get(addr, port); return ok }
	eventually(t, "new origins are checked at once", func() bool {
		return known("origin.example.net", 443) && known("9.9.9.8", 443) && known("9.9.9.1", 81)
	})

	// Our DNS keeps sending visitors of a disabled zone to its origin.
	f.Update(zone.ID, func(d *model.Domain) { d.Enabled = false })
	f.Update(gone.ID, func(d *model.Domain) { d.Enabled = false })
	f.forgetOrigins()
	if !known("origin.example.net", 443) || known("9.9.9.1", 81) {
		t.Error("wrong origins forgotten")
	}
}

func TestDialAny(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	dead := netip.MustParseAddr("127.0.0.2") // nobody listens there
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := dialAny(ctx, []netip.Addr{dead, netip.MustParseAddr("127.0.0.1")}, port); err != nil {
		t.Errorf("one live address is not enough: %v", err)
	}
	ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := dialAny(ctx, []netip.Addr{dead}, port); err == nil {
		t.Error("a dead address answered")
	}
}
