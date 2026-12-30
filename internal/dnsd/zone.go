package dnsd

import (
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"

	"gozar/internal/engine"
	"gozar/internal/model"
)

const (
	infraTTL    = 3600 // SOA, NS and the addresses of the name servers
	negativeTTL = 300  // how long resolvers remember that something is missing
)

// view is a snapshot of the configuration compiled into zones. It is immutable.
// All names in it are lower-case and end in a dot.
type view struct {
	serial uint32
	ttl    uint32 // of answers that depend on a policy
	edge   []netip.Addr
	zones  map[string]*zone
}

type zone struct {
	name  string
	soa   *dns.SOA
	nodes map[string]*node // every existing name, including empty non-terminals
}

// node is one name. When route is set the domain's policy decides its
// addresses, and stored A and AAAA records do not count.
type node struct {
	route *engine.Route
	rrs   []dns.RR
}

// compile builds the zones of a snapshot. previous is the last serial used.
func compile(snap *engine.Snapshot, previous uint32, now time.Time, log *slog.Logger) *view {
	s := &snap.Settings
	v := &view{
		serial: max(uint32(now.Unix()), previous+1),
		ttl:    uint32(s.DNSTTL),
		zones:  map[string]*zone{},
	}
	for _, ip := range []string{s.EdgeIPv4, s.EdgeIPv6} {
		if a, err := netip.ParseAddr(ip); err == nil {
			v.edge = append(v.edge, a)
		}
	}
	var servers []string
	ns1, ns2 := s.NameServers()
	for _, n := range []string{ns1, ns2} {
		if n = dns.Fqdn(n); n != "." && !slices.Contains(servers, n) {
			servers = append(servers, n)
		}
	}

	for _, d := range snap.Domains {
		if d.Mode != model.ModeNS {
			continue
		}
		z := v.add(d.Name, servers)
		for _, h := range d.Hosts() {
			z.node(dns.Fqdn(h)).route = snap.Route(h)
		}
		for _, r := range d.Records {
			name := r.FQDN(d.Name)
			if r.Proxied {
				z.node(dns.Fqdn(name)).route = snap.Route(name)
				continue
			}
			rr, err := toRR(r, dns.Fqdn(name))
			if err != nil {
				log.Error("skipping DNS record", "zone", d.Name, "name", r.Name, "type", r.Type, "err", err)
				continue
			}
			z.insert(rr)
		}
	}

	if s.EdgeZone != "" {
		z := v.add(s.EdgeZone, servers)
		z.pin(z.name, v.edge, v.ttl)
		for _, d := range snap.Domains {
			if d.Mode == model.ModeCNAME {
				z.node(d.Slug + "." + z.name).route = snap.SlugRoute(d.Slug)
			}
		}
		if panel := dns.Fqdn(s.PanelHost); v.zoneOf(panel) == z {
			z.pin(panel, v.edge, v.ttl)
		}
	}
	for _, n := range servers {
		if z := v.zoneOf(n); z != nil {
			z.pin(n, v.edge, infraTTL)
		}
	}
	return v
}

// add starts a zone with its SOA and NS records.
func (v *view) add(name string, servers []string) *zone {
	name = dns.Fqdn(name)
	primary := name
	if len(servers) > 0 {
		primary = servers[0]
	}
	z := &zone{name: name, nodes: map[string]*node{}}
	z.soa = &dns.SOA{
		Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: infraTTL},
		Ns:  primary, Mbox: "hostmaster." + name, Serial: v.serial,
		Refresh: 7200, Retry: 3600, Expire: 14 * 86400, Minttl: negativeTTL,
	}
	z.insert(z.soa)
	for _, n := range servers {
		z.insert(&dns.NS{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeNS, Class: dns.ClassINET, Ttl: infraTTL}, Ns: n})
	}
	v.zones[name] = z
	return z
}

// zoneOf returns the most specific zone that contains name, or nil.
func (v *view) zoneOf(name string) *zone {
	for ; name != ""; name = parent(name) {
		if z := v.zones[name]; z != nil {
			return z
		}
	}
	return nil
}

// parent cuts the first label off a name; the parent of a top-level name is "".
func parent(name string) string {
	i, _ := dns.NextLabel(name, 0)
	return name[i:]
}

// node returns the node of a name, creating it and the names above it.
func (z *zone) node(name string) *node {
	for up := name; up != "" && z.nodes[up] == nil; up = parent(up) {
		z.nodes[up] = &node{}
		if up == z.name {
			break
		}
	}
	return z.nodes[name]
}

func (z *zone) insert(rr dns.RR) {
	n := z.node(rr.Header().Name)
	// All records of one name and type must have the same TTL.
	for _, other := range n.rrs {
		if other.Header().Rrtype == rr.Header().Rrtype {
			ttl := min(other.Header().Ttl, rr.Header().Ttl)
			other.Header().Ttl, rr.Header().Ttl = ttl, ttl
		}
	}
	n.rrs = append(n.rrs, rr)
}

// pin gives a name fixed addresses instead of whatever else it had.
func (z *zone) pin(name string, addrs []netip.Addr, ttl uint32) {
	n := z.node(name)
	n.route = nil
	n.rrs = slices.DeleteFunc(n.rrs, func(rr dns.RR) bool {
		t := rr.Header().Rrtype
		return isAddr(t) || t == dns.TypeCNAME
	})
	for _, a := range addrs {
		z.insert(addrRR(name, a, ttl))
	}
}

// find returns the node that answers for name: its own, or the wildcard below
// the closest name that exists (RFC 4592). nil means NXDOMAIN.
func (z *zone) find(name string) *node {
	if n := z.nodes[name]; n != nil {
		return n
	}
	for name != z.name {
		name = parent(name)
		if z.nodes[name] != nil {
			return z.nodes["*."+name]
		}
	}
	return nil
}

// cut returns the delegation that name lies in, the topmost if there are
// several, or nil.
func (z *zone) cut(name string, qtype uint16) (cut *node) {
	if qtype == dns.TypeDS && name != z.name {
		name = parent(name) // DS records belong to the parent's side of a cut
	}
	for ; name != z.name; name = parent(name) {
		if n := z.nodes[name]; n != nil && len(n.rrset(dns.TypeNS)) > 0 {
			cut = n
		}
	}
	return cut
}

// glue returns the addresses this zone has for name servers.
func (z *zone) glue(servers []dns.RR) (out []dns.RR) {
	for _, rr := range servers {
		if n := z.nodes[dns.CanonicalName(rr.(*dns.NS).Ns)]; n != nil {
			out = append(out, n.rrset(dns.TypeA)...)
			out = append(out, n.rrset(dns.TypeAAAA)...)
		}
	}
	return out
}

func (n *node) rrset(rrtype uint16) (out []dns.RR) {
	for _, rr := range n.rrs {
		if rr.Header().Rrtype == rrtype {
			out = append(out, rr)
		}
	}
	return out
}

func isAddr(rrtype uint16) bool { return rrtype == dns.TypeA || rrtype == dns.TypeAAAA }

func addrRR(name string, a netip.Addr, ttl uint32) dns.RR {
	h := dns.RR_Header{Name: name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: ttl}
	if a.Is4() {
		return &dns.A{Hdr: h, A: a.AsSlice()}
	}
	h.Rrtype = dns.TypeAAAA
	return &dns.AAAA{Hdr: h, AAAA: a.AsSlice()}
}

// toRR converts a stored record, whose content model.Record.Normalize has
// brought into a fixed form.
func toRR(r model.Record, name string) (dns.RR, error) {
	h := dns.RR_Header{Name: name, Rrtype: dns.StringToType[r.Type], Class: dns.ClassINET, Ttl: uint32(r.TTL)}
	switch h.Rrtype {
	case dns.TypeA, dns.TypeAAAA:
		a, err := netip.ParseAddr(r.Content)
		return addrRR(name, a, h.Ttl), err
	case dns.TypeCNAME:
		return &dns.CNAME{Hdr: h, Target: dns.Fqdn(r.Content)}, nil
	case dns.TypeNS:
		return &dns.NS{Hdr: h, Ns: dns.Fqdn(r.Content)}, nil
	case dns.TypeMX:
		return &dns.MX{Hdr: h, Preference: uint16(r.Priority), Mx: dns.Fqdn(r.Content)}, nil
	case dns.TypeTXT:
		t := &dns.TXT{Hdr: h}
		for part := range slices.Chunk([]byte(r.Content), 255) {
			t.Txt = append(t.Txt, escape(string(part)))
		}
		return t, nil
	case dns.TypeSRV:
		srv := &dns.SRV{Hdr: h, Priority: uint16(r.Priority)}
		_, err := fmt.Sscanf(r.Content, "%d %d %s", &srv.Weight, &srv.Port, &srv.Target)
		srv.Target = dns.Fqdn(srv.Target)
		return srv, err
	case dns.TypeCAA:
		caa := &dns.CAA{Hdr: h}
		_, err := fmt.Sscanf(r.Content, "%d %s %q", &caa.Flag, &caa.Tag, &caa.Value)
		caa.Value = escape(caa.Value)
		return caa, err
	}
	return nil, fmt.Errorf("unsupported type %q", r.Type)
}

// escape protects backslashes: the dns package reads strings in zone file
// notation.
func escape(s string) string { return strings.ReplaceAll(s, `\`, `\\`) }
