package dnsd

import (
	"net/netip"
	"slices"

	"github.com/miekg/dns"

	"gozar/internal/engine"
	"gozar/internal/model"
)

const (
	// maxUDP is the largest UDP answer. It fits every path without
	// fragmentation, and it caps amplification.
	maxUDP   = 1232
	maxChase = 8 // CNAMEs followed inside a zone
)

// ReplyFor answers one query. from is the source address of the packet.
func (s *Server) ReplyFor(req *dns.Msg, from netip.Addr, tcp bool) *dns.Msg {
	m := new(dns.Msg).SetReply(req)
	size := dns.MinMsgSize
	var opts []*dns.OPT
	for _, rr := range req.Extra {
		if o, ok := rr.(*dns.OPT); ok {
			opts = append(opts, o)
		}
	}
	if len(opts) > 0 {
		m.SetEdns0(maxUDP, opts[0].Do())
		size = min(max(int(opts[0].UDPSize()), dns.MinMsgSize), maxUDP)
	}
	if tcp {
		size = dns.MaxMsgSize
	}

	switch {
	case req.Opcode != dns.OpcodeQuery:
		m.Rcode = dns.RcodeNotImplemented
	case len(req.Question) != 1 || len(opts) > 1:
		m.Rcode = dns.RcodeFormatError
	case len(opts) == 1 && opts[0].Version() != 0:
		m.Rcode = dns.RcodeBadVers
	case req.Question[0].Qclass != dns.ClassINET ||
		req.Question[0].Qtype == dns.TypeAXFR || req.Question[0].Qtype == dns.TypeIXFR:
		m.Rcode = dns.RcodeRefused
	default:
		subnet, echo := clientSubnet(req.IsEdns0())
		client := from
		if subnet.IsValid() {
			client = subnet.Addr()
		}
		byCountry := s.resolve(m, client)
		if echo != nil {
			if byCountry && subnet.IsValid() {
				echo.SourceScope = scope(subnet)
			}
			o := m.IsEdns0()
			o.Option = append(o.Option, echo)
		}
	}

	m.Truncate(size)
	m.Compress = true
	return m
}

// clientSubnet reads the EDNS Client Subnet option (RFC 7871). echo is what to
// send back, nil when the query has no such option. subnet is invalid when the
// option says nothing about where the visitor is: a resolver sends /0 to keep
// it private, and forwarders leak addresses of private networks.
func clientSubnet(opt *dns.OPT) (subnet netip.Prefix, echo *dns.EDNS0_SUBNET) {
	if opt == nil {
		return netip.Prefix{}, nil
	}
	for _, o := range opt.Option {
		if e, ok := o.(*dns.EDNS0_SUBNET); ok {
			echo = &dns.EDNS0_SUBNET{Code: dns.EDNS0SUBNET, Family: e.Family, SourceNetmask: e.SourceNetmask, Address: e.Address}
			break
		}
	}
	if echo == nil {
		return netip.Prefix{}, nil
	}
	a, _ := netip.AddrFromSlice(echo.Address)
	if echo.Family == 1 {
		a = a.Unmap() // the dns package keeps IPv4 in 16 bytes
	}
	subnet, err := a.Prefix(int(echo.SourceNetmask))
	if err != nil || subnet.Bits() == 0 || !model.PublicAddr(subnet.Addr()) {
		return netip.Prefix{}, echo
	}
	return subnet, echo
}

// scope is how much of the client's network an answer chosen by country is
// valid for.
func scope(subnet netip.Prefix) uint8 {
	if subnet.Addr().Is4() {
		return uint8(min(subnet.Bits(), 24))
	}
	return uint8(min(subnet.Bits(), 48))
}

// resolve fills in the answer to the question of m. It reports whether another
// client could get a different one because of its country.
func (s *Server) resolve(m *dns.Msg, client netip.Addr) (byCountry bool) {
	v := s.view.Load()
	owner, qtype := m.Question[0].Name, m.Question[0].Qtype // owner keeps the case of the question
	name := dns.CanonicalName(owner)
	z := v.zoneOf(name)
	if z == nil {
		m.Rcode = dns.RcodeRefused
		return false
	}
	m.Authoritative = true

	for range maxChase {
		if cut := z.cut(name, qtype); cut != nil {
			if len(m.Answer) == 0 {
				m.Authoritative = false
				m.Ns = cut.rrset(dns.TypeNS)
				m.Extra = append(m.Extra, z.glue(m.Ns)...)
			}
			return false
		}
		n := z.find(name)
		if n == nil {
			m.Rcode = dns.RcodeNameError
			m.Ns = []dns.RR{withTTL(z.soa, negativeTTL)}
			return false
		}

		if qtype == dns.TypeANY && (n.route != nil || len(n.rrs) > 0) { // RFC 8482
			m.Answer = append(m.Answer, &dns.HINFO{Cpu: "RFC8482",
				Hdr: dns.RR_Header{Name: owner, Rrtype: dns.TypeHINFO, Class: dns.ClassINET, Ttl: infraTTL}})
			return false
		}
		if alias := n.rrset(dns.TypeCNAME); len(alias) > 0 && qtype != dns.TypeCNAME {
			m.Answer = append(m.Answer, withName(alias[0], owner))
			owner = alias[0].(*dns.CNAME).Target
			name = dns.CanonicalName(owner)
			loop := slices.ContainsFunc(m.Answer, func(rr dns.RR) bool { return dns.CanonicalName(rr.Header().Name) == name })
			if loop || v.zoneOf(name) != z {
				return false
			}
			continue
		}

		missingTTL := uint32(negativeTTL)
		if n.route != nil && isAddr(qtype) {
			var addrs []netip.Addr
			addrs, byCountry = s.policy(v, n.route, qtype, client)
			for _, a := range addrs {
				m.Answer = append(m.Answer, addrRR(owner, a, v.ttl))
			}
			if len(addrs) > 0 {
				return byCountry
			}
			missingTTL = min(missingTTL, v.ttl)
		} else if rrs := n.rrset(qtype); len(rrs) > 0 {
			for _, rr := range rrs {
				m.Answer = append(m.Answer, withName(rr, owner))
			}
			if qtype == dns.TypeNS {
				m.Extra = append(m.Extra, z.glue(rrs)...)
			}
			return false
		}
		m.Ns = []dns.RR{withTTL(z.soa, missingTTL)}
		return byCountry
	}
	return false
}

// policy picks the addresses of a route for one client: ours, or the origin's
// own.
func (s *Server) policy(v *view, r *engine.Route, qtype uint16, client netip.Addr) (addrs []netip.Addr, byCountry bool) {
	d := s.engine.DecideDNS(r.Domain, client)
	all := v.edge
	if !d.Edge {
		if direct := s.engine.DirectAddrs(r); len(direct) > 0 {
			all = direct
		} else {
			d.Edge = true // the origin's hostname has not been resolved yet
		}
	}
	// Browsers ask for A and AAAA together: count the visit once.
	if qtype == dns.TypeA {
		r.Domain.CountDNS(d)
	}
	for _, a := range all {
		a = a.Unmap()
		if a.Is4() == (qtype == dns.TypeA) && !slices.Contains(addrs, a) {
			addrs = append(addrs, a)
		}
	}
	return addrs, d.Reason == engine.ReasonGeo
}

// withName returns a copy of a shared record under another owner name.
func withName(rr dns.RR, name string) dns.RR {
	rr = dns.Copy(rr)
	rr.Header().Name = name
	return rr
}

func withTTL(rr dns.RR, ttl uint32) dns.RR {
	rr = dns.Copy(rr)
	rr.Header().Ttl = ttl
	return rr
}
