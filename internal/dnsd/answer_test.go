package dnsd

import (
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"gozar/internal/model"
	"gozar/internal/testkit"
)

const (
	edge4, edge6 = "198.51.100.1", "2001:db8::1"
	origin       = "9.9.9.9"
)

var (
	quiet    = slog.New(slog.DiscardHandler)
	iran     = netip.MustParseAddr("5.160.0.1")
	germany  = netip.MustParseAddr("88.198.0.1")
	resolver = netip.MustParseAddr("8.8.8.8") // no known country
)

type fixture struct {
	*testkit.Kit
	*Server
	t *testing.T
}

func setup(t *testing.T, edit func(*model.Settings)) *fixture {
	t.Helper()
	k := testkit.New(t, edit)
	// Client subnets reach the lookup as network addresses.
	k.Geo.Set("5.160.0.0", "IR")
	k.Geo.Set("88.198.0.0", "DE")
	k.Geo.Set("2a01:4f8::", "DE")
	return &fixture{Kit: k, Server: New(k.Engine, quiet), t: t}
}

func onlyIran(d *model.Domain) {
	d.Mode = model.ModeNS
	d.Geo = model.GeoPolicy{Mode: model.GeoOnly, Countries: []string{"IR"}, Unknown: model.UnknownEdge}
}

func query(name string, qtype uint16) *dns.Msg {
	return new(dns.Msg).SetQuestion(dns.Fqdn(name), qtype)
}

func withSubnet(m *dns.Msg, cidr string) *dns.Msg {
	p := netip.MustParsePrefix(cidr)
	e := &dns.EDNS0_SUBNET{Code: dns.EDNS0SUBNET, Family: 1, SourceNetmask: uint8(p.Bits()), Address: p.Addr().AsSlice()}
	if p.Addr().Is6() {
		e.Family = 2
	}
	m.SetEdns0(4096, false)
	m.IsEdns0().Option = []dns.EDNS0{e}
	return m
}

// send passes a query through the wire format in both directions.
func (f *fixture) send(m *dns.Msg, from netip.Addr) *dns.Msg {
	f.t.Helper()
	raw, err := m.Pack()
	if err != nil {
		f.t.Fatal(err)
	}
	out := f.handle(raw, from, false)
	r := new(dns.Msg)
	if err := r.Unpack(out); err != nil {
		f.t.Fatalf("unreadable answer: %v", err)
	}
	if r.Id != m.Id || !r.Response || r.RecursionAvailable {
		f.t.Fatalf("bad header: %+v", r.MsgHdr)
	}
	return r
}

func (f *fixture) ask(name string, qtype uint16, from netip.Addr) *dns.Msg {
	f.t.Helper()
	return f.send(query(name, qtype), from)
}

// data lists the record data of a section, without owner and TTL.
func data(rrs []dns.RR) []string {
	out := []string{}
	for _, rr := range rrs {
		if rr.Header().Rrtype != dns.TypeOPT {
			out = append(out, strings.TrimPrefix(rr.String(), rr.Header().String()))
		}
	}
	return out
}

func (f *fixture) wantAnswer(m *dns.Msg, want ...string) {
	f.t.Helper()
	if got := data(m.Answer); m.Rcode != dns.RcodeSuccess || !m.Authoritative || !slices.Equal(got, want) {
		f.t.Errorf("%s: %s aa=%v %q, want %q", m.Question[0].String(), dns.RcodeToString[m.Rcode], m.Authoritative, got, want)
	}
}

// wantNothing expects a negative answer that resolvers can cache.
func (f *fixture) wantNothing(m *dns.Msg, rcode int, zone string) {
	f.t.Helper()
	if m.Rcode != rcode || !m.Authoritative || len(m.Answer) > 0 || len(m.Ns) != 1 ||
		m.Ns[0].Header().Rrtype != dns.TypeSOA || m.Ns[0].Header().Name != dns.Fqdn(zone) {
		f.t.Errorf("want %s with the SOA of %s, got:\n%v", dns.RcodeToString[rcode], zone, m)
	}
}

func subnetOf(t *testing.T, m *dns.Msg) *dns.EDNS0_SUBNET {
	t.Helper()
	if opt := m.IsEdns0(); opt != nil {
		for _, o := range opt.Option {
			if e, ok := o.(*dns.EDNS0_SUBNET); ok {
				return e
			}
		}
	}
	t.Fatalf("no client subnet in the answer:\n%v", m)
	return nil
}

func TestVisitorsAreSplitByCountry(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(func(d *model.Domain) {
		onlyIran(d)
		d.Aliases = []string{"www.example.com"}
		d.Origins = append(d.Origins, model.Origin{Addr: "2001:db8:9::9"}, model.Origin{Addr: origin, Port: 8080})
	})
	f.Add(func(d *model.Domain) {
		onlyIran(d)
		d.Name, d.Mode, d.Slug = "shop.test", model.ModeCNAME, "abc123"
	})

	for _, name := range []string{"example.com", "www.example.com"} {
		f.wantAnswer(f.ask(name, dns.TypeA, iran), edge4)
		f.wantAnswer(f.ask(name, dns.TypeAAAA, iran), edge6)
		f.wantAnswer(f.ask(name, dns.TypeA, germany), origin)
		f.wantAnswer(f.ask(name, dns.TypeAAAA, germany), "2001:db8:9::9")
		f.wantAnswer(f.ask(name, dns.TypeA, resolver), edge4) // unknown country
	}
	f.wantAnswer(f.ask("abc123.cdn.test.net", dns.TypeA, iran), edge4)
	m := f.ask("abc123.cdn.test.net", dns.TypeA, germany)
	f.wantAnswer(m, origin)
	if ttl := m.Answer[0].Header().Ttl; ttl != 60 {
		t.Errorf("TTL %d, want Settings.DNSTTL", ttl)
	}
	// This origin has no IPv6 address: visitors must not be sent to the edge.
	m = f.ask("abc123.cdn.test.net", dns.TypeAAAA, germany)
	f.wantNothing(m, dns.RcodeSuccess, "cdn.test.net")
	if ttl := m.Ns[0].Header().Ttl; ttl != 60 {
		t.Errorf("negative TTL %d outlives the policy", ttl)
	}
}

func TestClientSubnetDecidesInsteadOfTheResolver(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(onlyIran)
	for _, c := range []struct {
		subnet, answer string
		from           netip.Addr
		scope          uint8
	}{
		{"5.160.0.0/24", edge4, germany, 24},
		{"88.198.0.0/24", origin, iran, 24},
		{"88.198.0.1/32", origin, iran, 24}, // good for the whole /24
		{"88.198.0.0/16", origin, iran, 16}, // never wider than what was asked
		{"2a01:4f8::/56", origin, iran, 48},
		{"0.0.0.0/0", origin, germany, 0}, // the visitor opted out: the resolver counts
		{"::/0", edge4, iran, 0},
		{"10.1.2.0/24", origin, germany, 0}, // leaked by a forwarder
	} {
		m := f.send(withSubnet(query("example.com", dns.TypeA), c.subnet), c.from)
		f.wantAnswer(m, c.answer)
		e, p := subnetOf(t, m), netip.MustParsePrefix(c.subnet)
		if e.SourceScope != c.scope || int(e.SourceNetmask) != p.Bits() || !e.Address.Equal(p.Addr().AsSlice()) {
			t.Errorf("%s came back as %s, want scope %d", c.subnet, e, c.scope)
		}
	}
	if m := f.ask("example.com", dns.TypeA, iran); m.IsEdns0() != nil {
		t.Error("OPT sent to a client that did not ask for it")
	}
}

// A resolver keeps an answer with scope 0 for all its clients, so only answers
// that are the same for everybody may carry it.
func TestScopeIsZeroOnlyWhenEverybodyGetsTheSame(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	d := f.Add(onlyIran)
	f.Record(d, model.Record{Name: "mail", Type: "A", Content: "7.7.7.7"})
	f.Add(func(d *model.Domain) { d.Name, d.Mode = "everywhere.test", model.ModeNS })

	scopeOf := func(name string, qtype uint16) uint8 {
		return subnetOf(t, f.send(withSubnet(query(name, qtype), "88.198.0.0/24"), resolver)).SourceScope
	}
	for _, c := range []struct {
		name  string
		qtype uint16
		want  uint8
	}{
		{"example.com", dns.TypeA, 24},
		{"example.com", dns.TypeAAAA, 24}, // missing here, present for Iran
		{"example.com", dns.TypeMX, 0},
		{"mail.example.com", dns.TypeA, 0},
		{"nope.example.com", dns.TypeA, 0},
		{"everywhere.test", dns.TypeA, 0},
		{"cdn.test.net", dns.TypeA, 0},
	} {
		if got := scopeOf(c.name, c.qtype); got != c.want {
			t.Errorf("%s %s: scope %d, want %d", c.name, dns.TypeToString[c.qtype], got, c.want)
		}
	}
	f.Update(d.ID, func(d *model.Domain) { d.Enabled = false })
	if got := scopeOf("example.com", dns.TypeA); got != 0 {
		t.Errorf("disabled domain: scope %d", got)
	}
}

func TestUnresolvedOriginFallsBackToTheEdge(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	d := f.Add(func(d *model.Domain) {
		onlyIran(d)
		d.Origins = []model.Origin{{Addr: "origin.shop.test"}}
	})
	f.wantAnswer(f.ask("example.com", dns.TypeA, germany), edge4)
	f.Health.Set(model.OriginHealth{Addr: "origin.shop.test", Port: d.OriginPort(d.Origins[0]), Up: true, IPs: []string{"7.7.7.7", "7.7.7.8"}})
	f.wantAnswer(f.ask("example.com", dns.TypeA, germany), "7.7.7.7", "7.7.7.8")
	f.wantNothing(f.ask("example.com", dns.TypeAAAA, germany), dns.RcodeSuccess, "example.com")
}

func TestCertificateChecksReachTheEdge(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	d := f.Add(onlyIran)
	f.BeginACME("example.com")
	f.wantAnswer(f.ask("example.com", dns.TypeA, germany), edge4)
	f.EndACME("example.com")
	f.wantAnswer(f.ask("example.com", dns.TypeA, germany), origin)

	// CAs ask for CAA everywhere and give up unless the answer is clean.
	f.wantNothing(f.ask("example.com", dns.TypeCAA, germany), dns.RcodeSuccess, "example.com")
	f.Add(func(d *model.Domain) { d.Name, d.Mode, d.Slug = "shop.test", model.ModeCNAME, "abc123" })
	for _, name := range []string{"abc123.cdn.test.net", "cdn.test.net", "ns1.cdn.test.net"} {
		f.wantNothing(f.ask(name, dns.TypeCAA, germany), dns.RcodeSuccess, "cdn.test.net")
	}
	f.Record(d, model.Record{Name: "@", Type: "CAA", Content: `0 issue "letsencrypt.org"`})
	f.wantAnswer(f.ask("example.com", dns.TypeCAA, germany), `0 issue "letsencrypt.org"`)
}

func TestEdgeZone(t *testing.T) {
	t.Parallel()
	f := setup(t, func(s *model.Settings) { s.PanelHost = "panel.cdn.test.net" })
	// A domain in proxy mode has no name here.
	f.Add(func(d *model.Domain) { d.Slug = "proxied" })

	for _, name := range []string{"cdn.test.net", "ns1.cdn.test.net", "ns2.cdn.test.net", "panel.cdn.test.net"} {
		f.wantAnswer(f.ask(name, dns.TypeA, germany), edge4)
		f.wantAnswer(f.ask(name, dns.TypeAAAA, germany), edge6)
	}
	m := f.ask("cdn.test.net", dns.TypeNS, resolver)
	f.wantAnswer(m, "ns1.cdn.test.net.", "ns2.cdn.test.net.")
	if got := data(m.Extra); !slices.Equal(got, []string{edge4, edge6, edge4, edge6}) {
		t.Errorf("glue: %v", got)
	}
	soa := f.ask("cdn.test.net", dns.TypeSOA, resolver)
	if len(soa.Answer) != 1 || soa.Answer[0].(*dns.SOA).Ns != "ns1.cdn.test.net." {
		t.Errorf("SOA: %v", soa.Answer)
	}
	for _, name := range []string{"nope.cdn.test.net", "proxied.cdn.test.net", "a.ns1.cdn.test.net"} {
		f.wantNothing(f.ask(name, dns.TypeA, germany), dns.RcodeNameError, "cdn.test.net")
	}
}

func TestStoredRecordsOfEveryType(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	d := f.Add(onlyIran)
	long := strings.Repeat("k", 300)
	for _, r := range []model.Record{
		{Name: "@", Type: "MX", Content: "mail.example.com", Priority: 10},
		{Name: "@", Type: "TXT", Content: `v=spf1 "x" \all`},
		{Name: "dkim._domainkey", Type: "TXT", Content: long},
		{Name: "_sip._tcp", Type: "SRV", Content: "5 5060 sip.example.com", Priority: 1},
		{Name: "mail", Type: "A", Content: "7.7.7.7", TTL: 600},
		{Name: "mail", Type: "A", Content: "7.7.7.8", TTL: 300},
		{Name: "mail", Type: "AAAA", Content: "2001:db8::7"},
		{Name: "app", Type: "A", Content: "7.7.7.9", Proxied: true},
	} {
		f.Record(d, r)
	}
	f.wantAnswer(f.ask("example.com", dns.TypeMX, iran), "10 mail.example.com.")
	f.wantAnswer(f.ask("_sip._tcp.example.com", dns.TypeSRV, iran), "1 5 5060 sip.example.com.")
	f.wantAnswer(f.ask("mail.example.com", dns.TypeAAAA, iran), "2001:db8::7")
	m := f.ask("mail.example.com", dns.TypeA, iran)
	f.wantAnswer(m, "7.7.7.7", "7.7.7.8")
	if a, b := m.Answer[0].Header().Ttl, m.Answer[1].Header().Ttl; a != 300 || b != 300 {
		t.Errorf("TTLs %d and %d differ within one set", a, b)
	}
	f.wantAnswer(f.ask("app.example.com", dns.TypeA, iran), edge4)
	f.wantAnswer(f.ask("app.example.com", dns.TypeA, germany), "7.7.7.9")

	raw := func(name string) string {
		rr := f.ask(name, dns.TypeTXT, iran).Answer[0].(*dns.TXT)
		s := strings.Join(rr.Txt, "")
		return strings.NewReplacer(`\\`, `\`, `\"`, `"`).Replace(s)
	}
	if got := raw("example.com"); got != `v=spf1 "x" \all` {
		t.Errorf("TXT arrived as %q", got)
	}
	if got := raw("dkim._domainkey.example.com"); got != long {
		t.Errorf("long TXT arrived as %q", got)
	}
}

func TestMissingNamesAndMissingTypes(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	d := f.Add(onlyIran)
	f.Record(d, model.Record{Name: "a.b.c", Type: "A", Content: "7.7.7.7"})
	f.wantNothing(f.ask("nope.example.com", dns.TypeA, iran), dns.RcodeNameError, "example.com")
	f.wantNothing(f.ask("x.a.b.c.example.com", dns.TypeA, iran), dns.RcodeNameError, "example.com")
	f.wantNothing(f.ask("a.b.c.example.com", dns.TypeTXT, iran), dns.RcodeSuccess, "example.com")
	// Names that only have something below them exist, too.
	f.wantNothing(f.ask("b.c.example.com", dns.TypeA, iran), dns.RcodeSuccess, "example.com")
	f.wantNothing(f.ask("c.example.com", dns.TypeANY, iran), dns.RcodeSuccess, "example.com")
	// A dot inside a label does not make it a subdomain of ours.
	if m := f.ask(`x\.example.com`, dns.TypeA, iran); m.Rcode != dns.RcodeRefused {
		t.Errorf("escaped dot: %v", m)
	}
}

func TestCNAMEIsChasedInsideTheZone(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	d := f.Add(onlyIran)
	for name, target := range map[string]string{
		"cdn": "blog.example.com", "blog": "example.com", "ext": "ghs.google.com", "dead": "nope.example.com",
		"loop1": "loop2.example.com", "loop2": "loop1.example.com",
	} {
		f.Record(d, model.Record{Name: name, Type: "CNAME", Content: target})
	}
	m := f.send(withSubnet(query("cdn.example.com", dns.TypeA), "88.198.0.0/24"), resolver)
	f.wantAnswer(m, "blog.example.com.", "example.com.", origin)
	if s := subnetOf(t, m).SourceScope; s != 24 {
		t.Errorf("scope %d for an alias of a geo-dependent name", s)
	}
	f.wantAnswer(f.ask("cdn.example.com", dns.TypeCNAME, iran), "blog.example.com.")
	f.wantAnswer(f.ask("ext.example.com", dns.TypeA, iran), "ghs.google.com.")
	f.wantAnswer(f.ask("loop1.example.com", dns.TypeA, iran), "loop2.example.com.", "loop1.example.com.")

	m = f.ask("dead.example.com", dns.TypeA, iran)
	if m.Rcode != dns.RcodeNameError || len(m.Answer) != 1 || len(m.Ns) != 1 {
		t.Errorf("alias of a missing name:\n%v", m)
	}
	m = f.ask("cdn.example.com", dns.TypeCAA, iran)
	if m.Rcode != dns.RcodeSuccess || len(m.Answer) != 2 || len(m.Ns) != 1 {
		t.Errorf("CAA behind aliases:\n%v", m)
	}
}

func TestWildcards(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	d := f.Add(onlyIran)
	f.Record(d, model.Record{Name: "*", Type: "A", Content: "7.7.7.7"})
	f.Record(d, model.Record{Name: "*.dev", Type: "CNAME", Content: "x.example.com"})
	f.Record(d, model.Record{Name: "mail", Type: "MX", Content: "mx.test.net"})

	m := f.ask("Any.Thing.example.com", dns.TypeA, iran)
	f.wantAnswer(m, "7.7.7.7")
	if n := m.Answer[0].Header().Name; n != "Any.Thing.example.com." {
		t.Errorf("owner is %s", n)
	}
	f.wantNothing(f.ask("thing.example.com", dns.TypeTXT, iran), dns.RcodeSuccess, "example.com")
	f.wantAnswer(f.ask("*.example.com", dns.TypeA, iran), "7.7.7.7")
	f.wantAnswer(f.ask("a.dev.example.com", dns.TypeA, iran), "x.example.com.", "7.7.7.7")
	// An existing name hides the wildcard for itself and for what is below it.
	f.wantNothing(f.ask("mail.example.com", dns.TypeA, iran), dns.RcodeSuccess, "example.com")
	f.wantNothing(f.ask("x.mail.example.com", dns.TypeA, iran), dns.RcodeNameError, "example.com")
	f.wantAnswer(f.ask("example.com", dns.TypeA, iran), edge4)
}

func TestDelegation(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	d := f.Add(onlyIran)
	f.Record(d, model.Record{Name: "sub", Type: "NS", Content: "ns.sub.example.com"})
	f.Record(d, model.Record{Name: "sub", Type: "NS", Content: "ns.other.net"})
	f.Record(d, model.Record{Name: "ns.sub", Type: "A", Content: "7.7.7.7"})
	f.Record(d, model.Record{Name: "to-sub", Type: "CNAME", Content: "www.sub.example.com"})

	for _, name := range []string{"sub.example.com", "www.sub.example.com", "ns.sub.example.com"} {
		m := f.ask(name, dns.TypeA, iran)
		if m.Rcode != dns.RcodeSuccess || m.Authoritative || len(m.Answer) != 0 ||
			!slices.Equal(data(m.Ns), []string{"ns.sub.example.com.", "ns.other.net."}) || !slices.Equal(data(m.Extra), []string{"7.7.7.7"}) {
			t.Errorf("%s: not a referral with glue:\n%v", name, m)
		}
	}
	f.wantNothing(f.ask("sub.example.com", dns.TypeDS, iran), dns.RcodeSuccess, "example.com")
	f.wantAnswer(f.ask("to-sub.example.com", dns.TypeA, iran), "www.sub.example.com.")
}

func TestNameServersInsideACustomerZone(t *testing.T) {
	t.Parallel()
	f := setup(t, func(s *model.Settings) { s.NS1, s.NS2 = "ns1.example.com", "ns2.example.com" })
	d := f.Add(func(d *model.Domain) {
		onlyIran(d)
		d.Aliases = []string{"ns1.example.com"} // must not follow the policy
	})
	f.Record(d, model.Record{Name: "ns2", Type: "A", Content: "7.7.7.7"})
	for _, ns := range []string{"ns1.example.com", "ns2.example.com"} {
		f.wantAnswer(f.ask(ns, dns.TypeA, germany), edge4)
	}
	m := f.ask("example.com", dns.TypeNS, germany)
	f.wantAnswer(m, "ns1.example.com.", "ns2.example.com.")
	if len(m.Extra) != 4 {
		t.Errorf("glue: %v", m.Extra)
	}
}

func TestRefusals(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(onlyIran)
	f.Add(func(d *model.Domain) { d.Name = "proxied.test" }) // not our zone
	chaos := query("version.bind", dns.TypeTXT)
	chaos.Question[0].Qclass = dns.ClassCHAOS
	inChaos := query("example.com", dns.TypeA)
	inChaos.Question[0].Qclass = dns.ClassCHAOS
	for _, m := range []*dns.Msg{
		query("google.com", dns.TypeA), query(".", dns.TypeNS), query("com", dns.TypeNS), query("proxied.test", dns.TypeA),
		query("notexample.com", dns.TypeA), chaos, inChaos,
		query("example.com", dns.TypeAXFR), query("example.com", dns.TypeIXFR),
	} {
		r := f.send(m, iran)
		if r.Rcode != dns.RcodeRefused || len(r.Answer)+len(r.Ns)+len(r.Extra) > 0 {
			t.Errorf("not refused:\n%v", r)
		}
	}
	m := f.ask("example.com", dns.TypeANY, iran)
	if len(m.Answer) != 1 || m.Answer[0].(*dns.HINFO).Cpu != "RFC8482" {
		t.Errorf("ANY:\n%v", m)
	}
	notify := query("example.com", dns.TypeSOA)
	notify.Opcode = dns.OpcodeNotify
	if r := f.send(notify, iran); r.Rcode != dns.RcodeNotImplemented {
		t.Errorf("NOTIFY:\n%v", r)
	}
}

func TestQuestionCaseIsEchoed(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(onlyIran)
	m := f.ask("eXamPLe.cOM", dns.TypeA, iran)
	f.wantAnswer(m, edge4)
	if q, a := m.Question[0].Name, m.Answer[0].Header().Name; q != "eXamPLe.cOM." || a != q {
		t.Errorf("question %s, answer %s", q, a)
	}
}

func TestEDNSNegotiation(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	f.Add(onlyIran)
	m := query("example.com", dns.TypeA)
	m.SetEdns0(4096, false)
	if opt := f.send(m, iran).IsEdns0(); opt == nil || opt.UDPSize() != maxUDP {
		t.Errorf("OPT: %v", opt)
	}
	m.IsEdns0().SetVersion(1)
	r := f.send(m, iran)
	if r.Rcode != dns.RcodeBadVers || len(r.Answer) != 0 || r.IsEdns0() == nil || r.IsEdns0().Version() != 0 {
		t.Errorf("version 1:\n%v", r)
	}
	m.IsEdns0().SetVersion(0)
	m.Extra = append(m.Extra, dns.Copy(m.Extra[0]))
	if r := f.send(m, iran); r.Rcode != dns.RcodeFormatError {
		t.Errorf("two OPT records:\n%v", r)
	}
}

func TestBigAnswersAreTruncatedOnUDPOnly(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	d := f.Add(onlyIran)
	for i := range 40 {
		f.Record(d, model.Record{Name: "big", Type: "TXT", Content: fmt.Sprintf("%03d%s", i, strings.Repeat("x", 50))})
	}
	size := func(udpSize uint16, tcp bool) (int, *dns.Msg) {
		m := query("big.example.com", dns.TypeTXT)
		if udpSize > 0 {
			m.SetEdns0(udpSize, false)
		}
		raw, _ := m.Pack()
		out := f.handle(raw, iran, tcp)
		r := new(dns.Msg)
		if err := r.Unpack(out); err != nil {
			t.Fatal(err)
		}
		return len(out), r
	}
	for udpSize, limit := range map[uint16]int{0: 512, 100: 512, 1000: 1000, 65535: maxUDP} {
		n, r := size(udpSize, false)
		if n > limit || !r.Truncated || (udpSize > 0) != (r.IsEdns0() != nil) {
			t.Errorf("advertised %d: %d bytes, tc=%v, opt=%v", udpSize, n, r.Truncated, r.IsEdns0())
		}
	}
	if _, r := size(0, true); r.Truncated || len(r.Answer) != 40 {
		t.Errorf("TCP: tc=%v with %d records", r.Truncated, len(r.Answer))
	}
}

func TestVisitsAreCountedOnce(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	d := f.Add(onlyIran)
	for _, q := range []uint16{dns.TypeA, dns.TypeAAAA, dns.TypeHTTPS} {
		f.ask("example.com", q, iran)
		f.ask("example.com", q, germany)
	}
	if err := f.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	got, err := f.Store.DNSAnswers(t.Context(), d.ID, now-86400*2, now+86400)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(got, func(a, b model.DNSPoint) int { return strings.Compare(a.Country, b.Country) })
	want := []model.DNSPoint{{Country: "DE", Direct: 1}, {Country: "IR", Edge: 1}}
	if !slices.Equal(got, want) {
		t.Errorf("counted %+v, want %+v", got, want)
	}
}

func TestSerialGrowsWithEveryChange(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	serial := func() uint32 { return f.ask("cdn.test.net", dns.TypeSOA, iran).Answer[0].(*dns.SOA).Serial }
	last := serial()
	for i := range 3 {
		f.Add(func(d *model.Domain) { d.Name, d.Slug = fmt.Sprintf("d%d.test", i), fmt.Sprintf("slug%d", i) })
		if next := serial(); next <= last {
			t.Errorf("serial went from %d to %d", last, next)
		} else {
			last = next
		}
	}
}

func TestGarbageGetsAShortAnswerOrNone(t *testing.T) {
	t.Parallel()
	f := setup(t, nil)
	raw, _ := query("example.com", dns.TypeA).Pack()
	for name, c := range map[string]struct {
		in   []byte
		want int // rcode, -1 for silence
	}{
		"too short":       {raw[:11], -1},
		"a response":      {append([]byte{raw[0], raw[1], raw[2] | 0x80}, raw[3:]...), -1},
		"cut-off":         {raw[:len(raw)-3], dns.RcodeFormatError},
		"header only":     {raw[:12], dns.RcodeFormatError},
		"pointer to self": {append(slices.Clone(raw[:12]), 0xc0, 12, 0, 1, 0, 1), dns.RcodeFormatError},
	} {
		out := f.handle(c.in, iran, false)
		if c.want == -1 {
			if out != nil {
				t.Errorf("%s: answered %x", name, out)
			}
			continue
		}
		r := new(dns.Msg)
		if err := r.Unpack(out); err != nil || r.Rcode != c.want || !r.Response || !slices.Equal(out[:2], raw[:2]) || len(out) > len(c.in)+1 {
			t.Errorf("%s: err %v, answer %x", name, err, out)
		}
	}
}

func FuzzHandle(f *testing.F) {
	k := testkit.New(f, nil)
	d := k.Add(onlyIran)
	k.Record(d, model.Record{Name: "*.w", Type: "CNAME", Content: "a.w.example.com"})
	k.Record(d, model.Record{Name: "sub", Type: "NS", Content: "ns.sub.example.com"})
	s := New(k.Engine, slog.New(slog.NewTextHandler(f.Output(), nil)))
	for _, m := range []*dns.Msg{
		query("example.com", dns.TypeA), query("x.w.example.com", dns.TypeAAAA), query("a.sub.example.com", dns.TypeDS),
		withSubnet(query("cdn.test.net", dns.TypeANY), "5.160.0.0/24"),
	} {
		raw, _ := m.Pack()
		f.Add(raw)
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		out := s.handle(raw, iran, true)
		if len(out) >= 4 && out[3]&0xf == dns.RcodeServerFailure {
			t.Errorf("SERVFAIL for %x", raw)
		}
	})
}
