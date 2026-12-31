package checker

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"

	"gozar/internal/engine"
	"gozar/internal/model"
)

const queryTimeout = 1500 * time.Millisecond

// Codes in DNSHost.Error.
const (
	errNXDomain = "nxdomain"
	errNoAnswer = "no_answer"
	errTimeout  = "timeout"
	errServfail = "servfail"
)

// expectation is what public DNS has to say for a domain to point here. It is
// comparable, so that a change invalidates earlier results.
type expectation struct {
	mode     model.Mode
	v4, v6   string // ModeProxy
	target   string // ModeCNAME
	ns1, ns2 string // ModeNS
}

func newJob(snap *engine.Snapshot, d *engine.DomainState) job {
	s := &snap.Settings
	j := job{id: d.ID, name: d.Name, want: expectation{mode: d.Mode}, hosts: d.Hosts()}
	switch d.Mode {
	case model.ModeCNAME:
		j.want.target = s.CNAMETarget(&d.Domain)
	case model.ModeNS:
		j.want.ns1, j.want.ns2 = s.NameServers()
		j.hosts = nil
		for _, r := range snap.Routes(d.ID) {
			j.hosts = append(j.hosts, r.Host)
		}
	default:
		j.want.v4, j.want.v6 = s.EdgeIPv4, s.EdgeIPv6
	}
	return j
}

// serverJob checks the names this server itself needs. The edge zone answers
// with our address only if it is delegated here and port 53 is open.
func serverJob(s *model.Settings) job {
	j := job{id: model.ServerID, want: expectation{mode: model.ModeProxy, v4: s.EdgeIPv4, v6: s.EdgeIPv6}}
	for _, h := range []string{s.PanelHost, s.EdgeZone} {
		if h != "" && !slices.Contains(j.hosts, h) {
			j.hosts = append(j.hosts, h)
		}
	}
	return j
}

// hostResult is the outcome for one hostname.
type hostResult struct {
	model.DNSHost
	partial bool // points here and elsewhere
}

// temporary reports whether the resolvers failed to answer.
func (r hostResult) temporary() bool {
	return !r.OK && len(r.Found) == 0 && (r.Error == errTimeout || r.Error == errServfail)
}

func summary(results []hostResult) string {
	var ok, some, failed int
	for _, r := range results {
		switch {
		case r.OK:
			ok++
		case r.partial:
			some++
		case r.temporary():
			failed++
		}
	}
	switch {
	case len(results) == 0:
		return "unknown"
	case ok == len(results):
		return "ok"
	case ok+some > 0:
		return "partial"
	case failed == len(results):
		return "error"
	}
	return "wrong"
}

// ask checks the hosts of a domain.
func (c *Checker) ask(ctx context.Context, j job) map[string]hostResult {
	out := make(map[string]hostResult, len(j.hosts))
	if j.want.mode == model.ModeNS {
		r := c.askNS(ctx, j.want, j.name)
		for _, h := range j.hosts {
			r.Host = h
			out[h] = r
		}
		return out
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, h := range j.hosts {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			check := c.askAddrs
			switch {
			case j.want.mode == model.ModeCNAME:
				check = c.askCNAME
			case j.id == model.ServerID:
				check = c.askOwn
			}
			r := check(ctx, j.want, h)
			r.Host = h
			mu.Lock()
			defer mu.Unlock()
			out[h] = r
		})
	}
	wg.Wait()
	return out
}

// askOwn is askAddrs for the server's own names. They are new, and public
// resolvers remember for up to hours that a name did not exist. So these are
// not asked before the name servers in charge know it.
func (c *Checker) askOwn(ctx context.Context, want expectation, host string) hostResult {
	if code := c.absent(ctx, host); code != "" {
		return failed(code)
	}
	return c.askAddrs(ctx, want, host)
}

// absent asks the name servers in charge of host for its address, starting at
// the registered domain and following delegations. It returns errNXDomain or
// errNoAnswer if there is none, and "" if there is or nobody could tell.
func (c *Checker) absent(ctx context.Context, host string) string {
	labels := dns.SplitDomainName(host)
	if len(labels) < 2 {
		return ""
	}
	zone := dns.Fqdn(strings.Join(labels[len(labels)-2:], "."))
	delegation, _ := c.query(ctx, zone, dns.TypeNS)
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(host), dns.TypeA)
	for range 6 { // more delegations than any real name has
		r := c.askThose(ctx, delegation, m)
		switch {
		case r == nil:
			return ""
		case r.Rcode == dns.RcodeNameError:
			return errNXDomain
		case r.Rcode != dns.RcodeSuccess || len(r.Answer) > 0:
			return ""
		}
		delegation = nil
		for _, rr := range r.Ns {
			if _, ok := rr.(*dns.NS); ok {
				delegation = append(delegation, rr)
			}
		}
		if len(delegation) == 0 {
			return errNoAnswer
		}
		if strings.EqualFold(delegation[0].Header().Name, m.Question[0].Name) {
			return "" // delegated itself; the resolvers find out whether that works
		}
	}
	return ""
}

// askThose sends m to the name servers of a delegation until one answers.
func (c *Checker) askThose(ctx context.Context, delegation []dns.RR, m *dns.Msg) *dns.Msg {
	for i, rr := range delegation {
		ns, ok := rr.(*dns.NS)
		if !ok || i >= 3 {
			continue
		}
		addrs, _ := c.query(ctx, ns.Ns, dns.TypeA)
		for _, rr := range addrs {
			a, ok := rr.(*dns.A)
			if !ok {
				continue
			}
			client := &dns.Client{Net: "udp", Timeout: queryTimeout}
			if r, _, err := client.ExchangeContext(ctx, m, net.JoinHostPort(a.A.String(), c.nsPort)); err == nil {
				return r
			}
			break // the next name server
		}
	}
	return nil
}

// askAddrs wants the edge's addresses and nothing else. IPv6 counts even when
// the edge has none: visitors and certificate authorities prefer it.
func (c *Checker) askAddrs(ctx context.Context, want expectation, host string) hostResult {
	answer, code := c.query(ctx, host, dns.TypeA)
	if code != "" {
		return failed(code)
	}
	// Some name servers never answer for AAAA. That is noted, but must not
	// keep the domain from working.
	v6, code := c.query(ctx, host, dns.TypeAAAA)
	var found []string
	for _, rr := range append(answer, v6...) {
		switch rr := rr.(type) {
		case *dns.A:
			found = append(found, address(rr.A))
		case *dns.AAAA:
			found = append(found, address(rr.AAAA))
		}
	}
	r := judge(found, want.v4, want.v6)
	if code != "" && len(found) > 0 {
		r.Error = code
	}
	return r
}

func address(ip net.IP) string {
	a, _ := netip.AddrFromSlice(ip)
	return a.Unmap().String()
}

// askCNAME wants the name we gave the customer somewhere in the chain. Where
// the chain ends depends on the resolver's country, so that says nothing.
func (c *Checker) askCNAME(ctx context.Context, want expectation, host string) hostResult {
	answer, code := c.query(ctx, host, dns.TypeA)
	var found []string
	for _, rr := range answer {
		switch rr := rr.(type) {
		case *dns.CNAME:
			found = append(found, model.NormalizeHost(rr.Target))
		case *dns.A:
			found = append(found, rr.A.String())
		}
	}
	r := hostResult{DNSHost: model.DNSHost{Found: clean(found), Error: code}}
	switch {
	case code != "":
	case len(found) == 0:
		r.Error = errNoAnswer
	default:
		r.OK = want.target != "" && slices.Contains(found, want.target)
	}
	return r
}

// askNS wants the zone delegated to our name servers only.
func (c *Checker) askNS(ctx context.Context, want expectation, zone string) hostResult {
	answer, code := c.query(ctx, zone, dns.TypeNS)
	if code != "" {
		return failed(code)
	}
	var found []string
	for _, rr := range answer {
		if ns, ok := rr.(*dns.NS); ok {
			found = append(found, model.NormalizeHost(ns.Ns))
		}
	}
	return judge(found, want.ns1, want.ns2)
}

// judge compares what was found with the one or two values that are ours.
func judge(found []string, ours ...string) hostResult {
	if len(found) == 0 {
		return failed(errNoAnswer)
	}
	good := 0
	for _, f := range found {
		if slices.Contains(ours, f) {
			good++
		}
	}
	return hostResult{DNSHost: model.DNSHost{OK: good == len(found), Found: clean(found)}, partial: good > 0 && good < len(found)}
}

func failed(code string) hostResult {
	return hostResult{DNSHost: model.DNSHost{Found: []string{}, Error: code}}
}

// clean sorts, removes duplicates and limits a list for the panel.
func clean(found []string) []string {
	out := append([]string{}, found...)
	slices.Sort(out)
	out = slices.Compact(out)
	return out[:min(len(out), 20)]
}

// resolvers returns the public resolvers followed by the ones this machine is
// configured with, for networks that block DNS to foreign servers.
func resolvers() []string {
	out := []string{"1.1.1.1:53", "8.8.8.8:53", "9.9.9.9:53"}
	conf, err := dns.ClientConfigFromFile("/etc/resolv.conf")
	if err != nil {
		return out // not a Unix system
	}
	for _, s := range conf.Servers {
		if a := net.JoinHostPort(s, conf.Port); !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// query asks the resolvers one after the other until one has an answer,
// starting with the one that answered last.
// On failure it returns one of the codes. With nxdomain there may still be a
// CNAME chain that led there.
func (c *Checker) query(ctx context.Context, name string, qtype uint16) ([]dns.RR, string) {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(name), qtype)
	m.SetEdns0(1232, false)
	udp := &dns.Client{Net: "udp", Timeout: queryTimeout, UDPSize: 1232}
	tcp := &dns.Client{Net: "tcp", Timeout: queryTimeout}
	code := errTimeout
	// TCP is for truncated answers and for networks that drop DNS over UDP.
	for _, client := range []*dns.Client{udp, tcp} {
		first := int(c.answered.Load())
		for i := range c.servers {
			n := (first + i) % len(c.servers)
			server := c.servers[n]
			r, _, err := client.ExchangeContext(ctx, m, server)
			if err == nil && r.Truncated && client == udp {
				r, _, err = tcp.ExchangeContext(ctx, m, server)
			}
			if err != nil {
				continue
			}
			switch r.Rcode {
			case dns.RcodeSuccess:
				c.answered.Store(int32(n))
				return r.Answer, ""
			case dns.RcodeNameError:
				c.answered.Store(int32(n))
				return r.Answer, errNXDomain
			}
			code = errServfail
		}
		if code == errServfail {
			break // asking the same servers over TCP will not help
		}
	}
	return nil, code
}
